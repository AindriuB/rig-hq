package multi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/relay"
	"github.com/AindriuB/rig-hq/internal/relay/client"
	"github.com/AindriuB/rig-hq/internal/relay/join"
	"github.com/AindriuB/rig-hq/internal/relay/login"
	loginpkg "github.com/AindriuB/rig-hq/internal/relay/login"
	"github.com/AindriuB/rig-hq/internal/relay/machine"
	"github.com/AindriuB/rig-hq/internal/relay/oidcdev"
	"github.com/AindriuB/rig-hq/internal/relay/repos"
	"github.com/AindriuB/rig-hq/internal/relay/secret"
	"github.com/AindriuB/rig-hq/internal/relay/source"
	"github.com/AindriuB/rig-hq/internal/relay/state"
)

const (
	owner = "github.com/acme"
	rule  = owner + "/*"
)

func origin(name string) string { return "git@github.com:acme/" + name + ".git" }

// setup is a harness with one server, logged in, and the owner allowed.
func setup(t *testing.T) (*harness, *hq) {
	t.Helper()
	h, s := newHarness(t), newHQ(t)
	h.login(s, "dev-token")
	h.allow(rule, s, "t1")
	return h, s
}

// Every case is a repo of its own, held by one service.
func TestServeHeldRepoSendsNothingFromTheStart(t *testing.T) {
	t.Parallel()
	h, s := setup(t)
	// A rule of another server that covers no repo here.
	h.update(func(f *machine.File) error {
		f.Rules = append([]machine.Rule{{Action: "allow", Match: "github.com/nothing/*", Server: "https://nothing.example", Team: "t9"}}, f.Rules...)
		return nil
	})
	other := func(name string) string { return "git@github.com:other/" + name + ".git" }

	noRule := h.repo("hush-norule", other("hush-norule"))
	noRemote := h.repo("hush-noremote", "")
	changed := h.repo("hush-changed", origin("hush-changed"))
	changed.git("remote", "set-url", "origin", other("hush-changed"))
	second := h.repo("hush-second", origin("hush-second"))
	second.git("remote", "add", "upstream", other("hush-second"))
	h.update(func(f *machine.File) error { return f.Deny(owner + "/hush-deny") })
	denied := h.repo("hush-deny", origin("hush-deny"))
	h.update(func(f *machine.File) error { return f.Deny("GitHub.com/ACME/HUSH-CASE") })
	cased := h.repo("hush-case", origin("hush-case"))
	recorded := h.repo("hush-record", other("hush-record"))
	h.update(func(f *machine.File) error {
		f.Repos = []machine.Repo{{CommonDir: recorded.commonDir, Repo: "github.com/other/hush-record", Server: s.url(), On: true, Team: "t1", Account: s.url(), Move: "moved"}}
		return nil
	})
	held := []*testRepo{noRule, noRemote, changed, second, denied, cased, recorded}
	for _, r := range held {
		r.event()
	}
	// An open repo shows the service is past its first pass.
	ok := h.repo("open", origin("open"))
	id := ok.event()
	h.start()
	h.arrives(s, id, 20*time.Second)
	eventually(t, 20*time.Second, "every other repo is shown as held; status "+h.dump(), func() bool {
		st, _ := ReadStatus(StatusPath(h.machine))
		n := 0
		for _, p := range st.Pairs {
			if p.State == Held && p.Reason != "" {
				n++
			}
		}
		return n == len(held)
	})
	// The two rules name different servers, so neither is proposed.
	p := h.state(second, "", Held, time.Second)
	want := "rig-relay allow 'github.com/other/hush-second' --server 'URL' --team 'TEAM'"
	if p.Repo != "github.com/other/hush-second" || len(p.Commands) != 2 || p.Commands[0] != want {
		t.Fatalf("pair %+v", p)
	}
	if got := s.carrying("hush"); len(got) != 0 {
		t.Fatalf("requests carry a held repo: %v", got)
	}
	for _, r := range held {
		if _, err := os.Stat(filepath.Join(r.commonDir, "rig-relay")); err == nil {
			t.Fatalf("state was made in the held repo %s", r.name)
		}
	}
}

func TestServeStopsSendingWhenARepoBecomesHeld(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name   string
		change func(h *harness, r *testRepo)
	}{
		{"no rule", func(h *harness, r *testRepo) {
			h.update(func(f *machine.File) error { f.Rules = nil; return nil })
		}},
		{"no remote", func(h *harness, r *testRepo) { r.git("remote", "remove", "origin") }},
		{"changed remote", func(h *harness, r *testRepo) {
			r.git("remote", "set-url", "origin", "git@github.com:other/hush.git")
		}},
		{"second remote", func(h *harness, r *testRepo) {
			r.git("remote", "add", "fork", "git@github.com:other/hush.git")
		}},
		{"deny", func(h *harness, r *testRepo) {
			h.update(func(f *machine.File) error { return f.Deny(owner + "/hush") })
		}},
		{"deny in other case", func(h *harness, r *testRepo) {
			h.update(func(f *machine.File) error { return f.Deny("github.com/Acme/Hush") })
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, s := setup(t)
			r := h.repo("hush", origin("hush"))
			h.start()
			h.arrives(s, r.event(), 30*time.Second)
			c.change(h, r)
			// The change and the event are both there before the next send.
			id := r.event()
			h.state(r, s.url(), Held, 30*time.Second)
			if c.name == "no rule" {
				eventually(t, 30*time.Second, "the commands to settle it; "+h.dump(), func() bool {
					p, _ := h.pair(r, s.url())
					return len(p.Commands) == 2 && p.Commands[1] == "rig-relay deny 'github.com/acme/hush'"
				})
			}
			before := len(s.carrying("hush"))
			time.Sleep(time.Second)
			if s.has(id) {
				t.Fatal("an event written after the change was sent")
			}
			if n := len(s.carrying("hush")); n != before {
				t.Fatalf("%d requests after the repo was held", n-before)
			}
			for _, req := range s.carrying("other/hush") {
				t.Fatalf("the new key was sent: %s", req)
			}
		})
	}
}

// gateOf is the gate of a pair that starts on r now.
func (h *harness) gateOf(s *hq, r *testRepo) func(context.Context) (string, error) {
	h.t.Helper()
	read := func(ctx context.Context) (basis, error) {
		return look(ctx, h.machine, s.url(), r.commonDir, r.path, false)
	}
	start, err := read(context.Background())
	must(h.t, err)
	return gate(read, start, func() bool { return true })
}

func TestServeGateReadsEverythingEachTime(t *testing.T) {
	h, s := setup(t)
	h.shimGit()
	r := h.repo("hush", origin("hush"))
	record := func(move string, on bool) {
		h.update(func(f *machine.File) error {
			f.Repos = []machine.Repo{{CommonDir: r.commonDir, Repo: "github.com/acme/hush", Server: s.url(), On: on, Move: move}}
			return nil
		})
	}
	record("moving", true)
	ask := h.gateOf(s, r)
	ctx := context.Background()
	open := func(what string) {
		t.Helper()
		if key, err := ask(ctx); err != nil || key != "github.com/acme/hush" {
			t.Fatalf("%s: %q, %v", what, key, err)
		}
	}
	shut := func(what string) {
		t.Helper()
		if key, err := ask(ctx); err == nil || key != "" {
			t.Fatalf("%s: the gate gave %q, %v", what, key, err)
		}
	}
	open("at the start")

	r.git("remote", "set-url", "origin", origin("other"))
	shut("another key, although allowed")
	r.git("remote", "set-url", "origin", origin("hush"))
	open("the remote is back")

	record("old", true)
	shut("the pair is old")
	record("moved", false)
	shut("the pair is off")
	record("moving", true)
	open("the pair is moving")

	good, err := os.ReadFile(h.machine)
	must(t, err)
	write(t, h.machine, "{", 0o600)
	shut("machine.json is damaged")
	write(t, h.machine, string(good), 0o600)
	open("machine.json is back")

	h.breakGit("fail", r, " remote")
	shut("git fails")
	h.breakGit("fail", r, "")
	open("git works")

	// machine.json is read after the remotes: a deny written while git runs counts.
	good, err = os.ReadFile(h.machine)
	must(t, err)
	h.update(func(f *machine.File) error { return f.Deny(owner + "/hush") })
	denied, err := os.ReadFile(h.machine)
	must(t, err)
	write(t, h.machine+".denied", string(denied), 0o600)
	write(t, h.machine, string(good), 0o600)
	h.onGit(r, " remote -v", "cp '"+h.machine+".denied' '"+h.machine+"'")
	shut("denied while git ran")
	write(t, h.machine, string(good), 0o600)
	open("the deny is gone")

	// A push URL the rules do not cover holds the repo.
	r.git("remote", "set-url", "--push", "origin", "git@github.com:other/hush.git")
	shut("a push URL that is not covered")
}

func TestServeSendsNothingWhileSettingsOrGitCannotBeRead(t *testing.T) {
	for _, c := range []struct {
		name         string
		break_, mend func(h *harness, r *testRepo)
	}{
		{"machine.json", func(h *harness, _ *testRepo) {
			b, err := os.ReadFile(h.machine)
			must(h.t, err)
			write(h.t, h.machine+".good", string(b), 0o600)
			write(h.t, h.machine, "{", 0o600)
		}, func(h *harness, _ *testRepo) {
			b, err := os.ReadFile(h.machine + ".good")
			must(h.t, err)
			write(h.t, h.machine, string(b), 0o600)
		}},
		{"git", func(h *harness, r *testRepo) { h.breakGit("fail", r, " remote") },
			func(h *harness, r *testRepo) { h.breakGit("fail", r, "") }},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, s := setup(t)
			h.shimGit()
			h.cfg.After = func(time.Duration) <-chan time.Time { return time.After(100 * time.Millisecond) }
			r := h.repo("app", origin("app"))
			h.start()
			h.arrives(s, r.event(), 30*time.Second)
			h.state(r, s.url(), Delivering, 30*time.Second)
			c.break_(h, r)
			id := r.event()
			// A request already past the gate may still finish.
			time.Sleep(500 * time.Millisecond)
			before := s.count("")
			time.Sleep(1500 * time.Millisecond)
			if n := s.count(""); n != before || s.has(id) {
				t.Fatalf("%d requests while unreadable, event sent: %v", n-before, s.has(id))
			}
			eventually(t, 30*time.Second, "the status says why; "+h.dump(), func() bool {
				p, _ := h.pair(r, s.url())
				return p.State == Retrying && p.Reason != ""
			})
			c.mend(h, r)
			h.arrives(s, id, 30*time.Second)
		})
	}
}

func TestServeRegistersANewRepoAndSendsIt(t *testing.T) {
	t.Parallel()
	h, s := setup(t)
	h.allow(owner+"/fresh", s, "t2")
	h.start()
	time.Sleep(time.Second)
	if n := s.count(""); n != 0 {
		t.Fatalf("%d requests with no repo", n)
	}
	r := h.repo("fresh", origin("fresh"))
	h.arrives(s, r.event(), 30*time.Second)
	s.mu.Lock()
	team := s.registered["github.com/acme/fresh"]
	s.mu.Unlock()
	if team != "t2" {
		t.Fatalf("registered with %q", team)
	}
	f, err := machine.Load(h.machine)
	must(t, err)
	want := machine.Repo{CommonDir: r.commonDir, Repo: "github.com/acme/fresh", Server: s.url(), On: true, Path: r.path,
		Team: "t2", Move: "moved"}
	if len(f.Repos) != 1 {
		t.Fatalf("records %+v", f.Repos)
	}
	got := f.Repos[0]
	if !strings.HasPrefix(got.Account, "svc:c-") || !strings.HasSuffix(got.Account, "@"+s.url()) {
		t.Fatalf("account %q", got.Account)
	}
	got.Account = ""
	if got != want {
		t.Fatalf("record %+v, want %+v", got, want)
	}
	if data, _ := os.ReadFile(h.machine); strings.Contains(string(data), "svc-token") {
		t.Fatal("a token is in machine.json")
	}
}

func TestServeAllowStartsAndDenyStopsAHeldRepo(t *testing.T) {
	h, s := newHarness(t), newHQ(t)
	h.login(s, "dev-token")
	r := h.repo("app", origin("app"))
	first := r.event()
	h.realWatch()
	h.start()
	h.state(r, "", Held, 30*time.Second)
	if n := s.count(""); n != 0 {
		t.Fatalf("%d requests for a held repo", n)
	}
	h.allow(rule, s, "t1")
	h.arrives(s, first, 30*time.Second)
	h.update(func(f *machine.File) error { return f.Deny(owner + "/app") })
	// Stopped: the pair is gone from status without a send being tried.
	h.state(r, s.url(), Held, 5*time.Second)
	id := r.event()
	time.Sleep(time.Second)
	if s.has(id) {
		t.Fatal("sent after deny")
	}
	// The lock is let go.
	d, err := state.Open(r.commonDir, s.url())
	must(t, err)
	unlock, err := d.Lock()
	must(t, err)
	must(t, unlock())
}

func TestServeDeliversAnEventWithinFiveSeconds(t *testing.T) {
	h, s := setup(t)
	h.cfg.Interval = 2 * time.Second
	r := h.repo("app", origin("app"))
	h.realWatch()
	h.start()
	h.arrives(s, r.event(), 30*time.Second)
	for range 2 {
		h.arrives(s, r.event(), 5*time.Second)
	}
}

func TestServeKeepsChecksFreshThroughAFailedSend(t *testing.T) {
	h, s := setup(t)
	// The loops run on a clock 30 times as fast, so 90 s passes in 3 s.
	const speed = 15
	base := time.Now()
	clock := func() (time.Time, time.Duration) {
		d := time.Since(base) * speed
		return base.Add(d).Round(0), d
	}
	h.cfg.Interval = 100 * time.Millisecond
	h.cfg.CheckEvery = 30 * time.Second
	h.cfg.Tune = func(l *relay.Loop) { l.Clock = clock }
	var mu sync.Mutex
	// When each repo's check last arrived, and its observedAt. A first send
	// carries the time of the real clock, so ages are taken from arrivals.
	last, observed := map[string]time.Time{}, map[string]time.Time{}
	var worst time.Duration
	failed, sends := map[string]bool{}, map[string]int{}
	s.hook = func(w http.ResponseWriter, r *http.Request, body []byte) bool {
		var m struct {
			Source struct {
				Repo           string
				WorkflowChecks []struct{ ObservedAt time.Time }
			}
		}
		if r.URL.Path != "/v1/events" || json.Unmarshal(body, &m) != nil || len(m.Source.WorkflowChecks) == 0 {
			return false
		}
		mu.Lock()
		defer mu.Unlock()
		repo := m.Source.Repo
		sends[repo]++
		if sends[repo] == 3 && !failed[repo] {
			failed[repo] = true
			w.WriteHeader(500)
			return true
		}
		now, _ := clock()
		if prev, ok := last[repo]; ok {
			worst = max(worst, now.Sub(prev))
			if at := m.Source.WorkflowChecks[0].ObservedAt; sends[repo] > 2 && !at.After(observed[repo]) {
				t.Errorf("%s: a check was sent again with an old time", repo)
			}
		}
		last[repo], observed[repo] = now, m.Source.WorkflowChecks[0].ObservedAt
		return false
	}
	for i := range 12 {
		h.repo(fmt.Sprintf("r%02d", i), origin(fmt.Sprintf("r%02d", i)))
	}
	h.start()
	eventually(t, 60*time.Second, "every repo sent its checks four times", func() bool {
		mu.Lock()
		defer mu.Unlock()
		n := 0
		for _, c := range sends {
			if c >= 4 {
				n++
			}
		}
		return n == 12
	})
	mu.Lock()
	defer mu.Unlock()
	now, _ := clock()
	for _, at := range last {
		worst = max(worst, now.Sub(at))
	}
	if len(failed) != 12 || worst >= 90*time.Second {
		t.Fatalf("%d failed sends, a check got %s old", len(failed), worst)
	}
}

func TestServeAFaultStaysWithItsPair(t *testing.T) {
	h := newHarness(t)
	down, refusing, good := newHQ(t), newHQ(t), newHQ(t)
	downURL := down.url()
	down.srv.Close()
	refusing.refuse["*"] = true
	for _, s := range []*hq{refusing, good} {
		h.login(s, "dev-token")
	}
	b, _ := json.Marshal(login.Credential{Kind: "bearer", Token: "dev-token"})
	must(t, secret.File(h.creds).Set(context.Background(), downURL, string(b)))
	must(t, login.Record(h.machine, downURL, machine.Store{Kind: "file", File: h.creds}))
	h.update(func(f *machine.File) error {
		return f.Allow("github.com/down/*", downURL, "t1")
	})
	h.allow("github.com/refused/*", refusing, "t1")
	h.allow(rule, good, "t1")
	// one has two servers, one of them down
	h.allow(owner+"/both", refusing, "t1")

	h.repo("d", "git@github.com:down/d.git")
	h.repo("x", "git@github.com:refused/x.git")
	both := h.repo("both", origin("both"))
	ok := h.repo("ok", origin("ok"))
	gone := h.repo("gone", origin("gone"))
	stuck := h.repo("stuck", origin("stuck"))
	h.repo("panics", origin("panics"))
	h.cfg.Tune = func(l *relay.Loop) {
		if strings.HasSuffix(l.Source.Repo, "/panics") {
			panic("boom")
		}
	}
	h.cfg.Interval = 2 * time.Second
	h.shimGit()
	h.realWatch()
	h.start()
	for _, r := range []*testRepo{both, ok, gone, stuck} {
		h.arrives(good, r.event(), 15*time.Second)
	}
	must(t, os.RemoveAll(gone.path))
	h.breakGit("hang", stuck, " ")
	stuck.event()
	time.Sleep(time.Second)
	for range 2 {
		ids := []string{ok.event(), both.event()}
		for _, id := range ids {
			h.arrives(good, id, 5*time.Second)
		}
	}
	h.state(gone, good.url(), Retrying, 20*time.Second)
	eventually(t, 30*time.Second, "the panic is shown; "+h.dump(), func() bool {
		return strings.Contains(h.dump(), "internal error")
	})
}

// delays records what each stopped pair asks to wait, and lets it go at once
// until hold is set.
type delays struct {
	mu   sync.Mutex
	got  []time.Duration
	hold bool
}

func (d *delays) after(w time.Duration) <-chan time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.got = append(d.got, w)
	if d.hold {
		return nil
	}
	return time.After(10 * time.Millisecond)
}

func (d *delays) all() []time.Duration {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.got)
}

func TestServeARefusedPairWaitsLongerUntilLogin(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		code int
	}{{"login refused", 401}, {"post refused", 422}, {"access refused", 403}} {
		t.Run(c.name, func(t *testing.T) {
			h, s := setup(t)
			bad := newHQ(t)
			h.login(bad, "bad-token")
			h.allow(owner+"/app", bad, "t1")
			bad.hook = func(w http.ResponseWriter, r *http.Request, _ []byte) bool {
				bad.mu.Lock()
				defer bad.mu.Unlock()
				if r.URL.Path != "/v1/events" || !bad.refuse["on"] {
					return false
				}
				w.WriteHeader(c.code)
				return true
			}
			bad.refuse["on"] = true
			// The server gives no repo tokens, so the developer login sends.
			bad.mode = "oidc"
			d := &delays{}
			h.cfg.After = d.after
			r := h.repo("app", origin("app"))
			h.start()
			id := r.event()
			h.arrives(s, id, 30*time.Second)
			eventually(t, 30*time.Second, "the delay reaches 5 minutes and stays", func() bool {
				got := d.all()
				return len(got) >= 12
			})
			got := d.all()
			want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second,
				32 * time.Second, 64 * time.Second, 128 * time.Second, 256 * time.Second, 5 * time.Minute, 5 * time.Minute, 5 * time.Minute}
			if !slices.Equal(got[:12], want) {
				t.Fatalf("delays %v", got[:12])
			}
			// The other pair of the same repo goes on.
			h.arrives(s, r.event(), 30*time.Second)

			d.mu.Lock()
			d.hold = true
			d.mu.Unlock()
			time.Sleep(500 * time.Millisecond)
			p, _ := h.pair(r, bad.url())
			if p.LastFailure.IsZero() {
				t.Fatalf("no last failure: %+v", p)
			}
			if c.code == 401 {
				if p.State != SignInRequired || !slices.Equal(p.Commands, []string{"rig-relay login --server '" + bad.url() + "' --token" + h.storeFlags()}) {
					t.Fatalf("pair %+v", p)
				}
			} else if p.State != Retrying {
				t.Fatalf("pair %+v", p)
			}
			bad.set(func() { bad.refuse["on"] = false })
			h.login(bad, "new-token")
			eventually(t, 30*time.Second, "sent at once with the new login", func() bool {
				return slices.ContainsFunc(bad.requests(), func(q hqReq) bool { return q.uri == "/v1/events" && q.token == "new-token" })
			})
			h.state(r, bad.url(), Delivering, 30*time.Second)
		})
	}
}

func TestServeARefusedRepoTokenPointsAtInstall(t *testing.T) {
	t.Parallel()
	h, s := setup(t)
	r := h.repo("app", origin("app"))
	h.start()
	h.arrives(s, r.event(), 30*time.Second)
	s.set(func() {
		for tok := range s.tokens {
			s.refuse[tok] = true
		}
	})
	r.event()
	p := h.state(r, s.url(), SignInRequired, 30*time.Second)
	if !slices.Equal(p.Commands, []string{"rig-relay install --repo '" + r.path + "' --server '" + s.url() + "'" + h.storeFlags()}) {
		t.Fatalf("commands %q", p.Commands)
	}
	if n := s.count("/v1/relay-tokens"); n != 1 {
		t.Fatalf("%d token requests", n)
	}
}

func TestServeSignInRequiredWithoutALoginSendsNothing(t *testing.T) {
	t.Parallel()
	h, s := newHarness(t), newHQ(t)
	h.allow(rule, s, "t1")
	r := h.repo("app", origin("app"))
	h.start()
	p := h.state(r, s.url(), SignInRequired, 30*time.Second)
	if n := s.count(""); n != 0 {
		t.Fatalf("%d requests without a login", n)
	}
	if !slices.Equal(p.Commands, []string{"rig-relay login --server '" + s.url() + "' --token"}) {
		t.Fatalf("commands %q", p.Commands)
	}
}

func TestServeWaitsForTheLockAndLeavesAnOldPair(t *testing.T) {
	t.Parallel()
	h, s := setup(t)
	locked := h.repo("locked", origin("locked"))
	old := h.repo("old", origin("old"))
	h.update(func(f *machine.File) error {
		f.Repos = []machine.Repo{{CommonDir: old.commonDir, Repo: "github.com/acme/old", Server: s.url(), On: true, Team: "t1", Account: s.url(), Move: "old"}}
		return nil
	})
	d, err := state.Open(locked.commonDir, s.url())
	must(t, err)
	unlock, err := d.Lock()
	must(t, err)
	first, oldID := locked.event(), old.event()
	open := h.repo("open", origin("open"))
	var mu sync.Mutex
	var waits []time.Duration
	h.cfg.After = func(w time.Duration) <-chan time.Time {
		mu.Lock()
		defer mu.Unlock()
		waits = append(waits, w)
		return time.After(100 * time.Millisecond)
	}
	h.start()
	h.state(locked, s.url(), WaitingForLock, 30*time.Second)
	h.state(old, s.url(), Old, 30*time.Second)
	h.arrives(s, open.event(), 30*time.Second)
	if got := s.carrying("acme/locked", "acme/old", first, oldID); len(got) != 0 {
		t.Fatalf("requests for a locked or old pair: %v", got)
	}
	eventually(t, 30*time.Second, "tried again and again", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(waits) >= 4
	})
	mu.Lock()
	for _, w := range waits {
		if w != 3*time.Second {
			t.Errorf("waited %s for a lock", w)
		}
	}
	mu.Unlock()
	// The join is held back, so that taking the lock is seen by itself.
	answer := make(chan struct{})
	release := sync.OnceFunc(func() { close(answer) })
	t.Cleanup(release)
	s.set(func() {
		s.hook = func(_ http.ResponseWriter, req *http.Request, _ []byte) bool {
			if req.URL.Query().Get("repo") == "github.com/acme/locked" {
				<-answer
			}
			return false
		}
	})
	must(t, unlock())
	eventually(t, 30*time.Second, "the lock is taken; "+h.dump(), func() bool {
		p, _ := h.pair(locked, s.url())
		return p.State != WaitingForLock
	})
	release()
	h.arrives(s, first, 20*time.Second)

	// The move takes the old pair over, and gives it back.
	move := func(m string) {
		h.update(func(f *machine.File) error {
			for i := range f.Repos {
				if f.Repos[i].CommonDir == old.commonDir {
					f.Repos[i].Move = m
				}
			}
			return nil
		})
	}
	move("moving")
	h.arrives(s, oldID, 30*time.Second)
	f, err := machine.Load(h.machine)
	must(t, err)
	for _, rec := range f.Repos {
		if rec.CommonDir == old.commonDir && (rec.Move != "moving" || rec.Account != s.url()) {
			t.Fatalf("record %+v", rec)
		}
	}
	move("old")
	h.state(old, s.url(), Old, 5*time.Second)
	od, err := state.Open(old.commonDir, s.url())
	must(t, err)
	eventually(t, 30*time.Second, "the lock of the old pair is free", func() bool {
		u, err := od.Lock()
		if err != nil {
			return false
		}
		return u() == nil
	})
}

func TestServeRunsAtMostTwoRigs(t *testing.T) {
	t.Parallel()
	h, s := setup(t)
	var all []*testRepo
	for i := range 12 {
		all = append(all, h.repo(fmt.Sprintf("r%02d", i), origin(fmt.Sprintf("r%02d", i))))
	}
	write(t, filepath.Join(h.bin, "slow"), "0.02", 0o600)
	h.start()
	eventually(t, 60*time.Second, "every repo is delivering", func() bool {
		return strings.Count(h.dump(), `"delivering"`) == len(all)
	})
	var ids []string
	for _, r := range all {
		ids = append(ids, r.event())
	}
	for _, id := range ids {
		h.arrives(s, id, 30*time.Second)
	}
	data, err := os.ReadFile(filepath.Join(h.bin, "peak"))
	must(t, err)
	peak := 0
	for _, f := range strings.Fields(string(data)) {
		n, err := strconv.Atoi(f)
		must(t, err)
		peak = max(peak, n)
	}
	if peak != 2 {
		t.Fatalf("%d rig processes at once", peak)
	}
}

func TestServeSendsATemporaryRepoOnlyWithARecord(t *testing.T) {
	h, s := setup(t)
	bare := h.repo("tmpnew", origin("tmpnew"))
	uncovered := h.repo("tmpother", "git@github.com:other/tmpother.git")
	kept := h.repo("tmpkept", origin("tmpkept"))
	second := newHQ(t)
	h.login(second, "dev-token")
	h.allow(rule, second, "t1")
	repos.TempRoots = []string{filepath.Join(filepath.Dir(h.home), "src")}
	h.update(func(f *machine.File) error {
		f.Repos = []machine.Repo{{CommonDir: kept.commonDir, Server: s.url(), On: true, Team: "t1", Move: "moved"}}
		return nil
	})
	id := kept.event()
	bare.event()
	h.start()
	h.arrives(s, id, 30*time.Second)
	time.Sleep(time.Second)
	for _, q := range []*hq{s, second} {
		if got := q.carrying("tmpnew", "tmpother"); len(got) != 0 {
			t.Fatalf("a temporary repo joined: %v", got)
		}
	}
	if n := second.count(""); n != 0 {
		t.Fatalf("%d requests to the server with no record", n)
	}
	if n := h.shown(); len(n) != 0 {
		t.Fatalf("notices %v", n)
	}
	for _, r := range []*testRepo{bare, uncovered} {
		if strings.Contains(h.dump(), r.commonDir) {
			t.Fatalf("status lists a temporary repo: %s", h.dump())
		}
	}
	// While machine.json cannot be read, the running pair is not forgotten.
	good, err := os.ReadFile(h.machine)
	must(t, err)
	write(t, h.machine, "{", 0o600)
	time.Sleep(time.Second)
	if _, ok := h.pair(kept, s.url()); !ok {
		t.Fatalf("forgotten while machine.json is damaged: %s", h.dump())
	}
	write(t, h.machine, string(good), 0o600)
	// Without its record it is skipped again, although a rule allows it.
	h.update(func(f *machine.File) error { f.Repos = nil; return nil })
	eventually(t, 30*time.Second, "the pair is gone; "+h.dump(), func() bool {
		return !strings.Contains(h.dump(), kept.commonDir)
	})
	id = kept.event()
	time.Sleep(time.Second)
	if s.has(id) || len(h.shown()) != 0 {
		t.Fatalf("sent %v, notices %v", s.has(id), h.shown())
	}
}

func TestServeAddsARecordedRepoRigDoesNotList(t *testing.T) {
	t.Parallel()
	h, s := setup(t)
	r := h.unrecorded("added", origin("added"))
	h.update(func(f *machine.File) error {
		f.Repos = []machine.Repo{{CommonDir: r.commonDir, Server: s.url(), On: true, Team: "t2", Move: "moved"}}
		return nil
	})
	second := newHQ(t)
	h.login(second, "dev-token")
	h.allow(rule, second, "t1")
	h.start()
	h.arrives(s, r.event(), 30*time.Second)
	s.mu.Lock()
	team := s.registered["github.com/acme/added"]
	s.mu.Unlock()
	if team != "t2" {
		t.Fatalf("registered with %q, not the record's team", team)
	}
	if n := second.count(""); n != 0 {
		t.Fatalf("%d requests to a server the repo has no record for", n)
	}
	write(t, h.machine, "{", 0o600)
	time.Sleep(time.Second)
	if _, ok := h.pair(r, s.url()); !ok {
		t.Fatalf("forgotten while machine.json is damaged: %s", h.dump())
	}
}

func TestServeShowsOneNoticeForReposFoundTogether(t *testing.T) {
	t.Parallel()
	h, _ := setup(t)
	var names []string
	for _, n := range []string{"a", "b", "c"} {
		r := h.repo("held-"+n, "git@github.com:other/held-"+n+".git")
		names = append(names, r.path)
	}
	h.start()
	eventually(t, 30*time.Second, "one notice", func() bool { return len(h.shown()) == 1 })
	text := strings.Join(h.shown()[0], "\n")
	for _, n := range names {
		if !strings.Contains(text, n) {
			t.Fatalf("notice %q does not name %s", text, n)
		}
	}
	h.stop()
	h.start()
	time.Sleep(2 * time.Second)
	if n := h.shown(); len(n) != 1 {
		t.Fatalf("after a restart: %v", n)
	}
	// A repo found later has its own.
	h.repo("held-d", "git@github.com:other/held-d.git")
	eventually(t, 30*time.Second, "a second notice", func() bool { return len(h.shown()) == 2 })
	if text := strings.Join(h.shown()[1], "\n"); strings.Contains(text, names[0]) {
		t.Fatalf("an old repo is named again: %q", text)
	}
}

func TestServeStatusFileNamesEveryPairAndNoSecret(t *testing.T) {
	t.Parallel()
	h, s := setup(t)
	h.cfg.CheckEvery = time.Hour
	sent := h.repo("sent", origin("sent"))
	held := h.repo("held", "https://bob:hunter2-password@github.com/other/held.git")
	off := h.repo("off", origin("off"))
	h.update(func(f *machine.File) error {
		f.Repos = append(f.Repos, machine.Repo{CommonDir: off.commonDir, Repo: "github.com/acme/off", Server: s.url(), Team: "t1", Move: "moved"})
		return nil
	})
	broken := filepath.Join(h.home, ".rig", "repos", "0123456789abcdef")
	write(t, broken, `{"v":9}`, 0o600)
	empty := filepath.Join(h.home, ".rig", "repos", "fedcba9876543210")
	write(t, empty, "", 0o600)
	anHourAgo := time.Now().Add(-time.Hour)
	must(t, os.Chtimes(empty, anHourAgo, anHourAgo))
	h.start()
	h.arrives(s, sent.event(), 30*time.Second)
	p := h.state(sent, s.url(), Delivering, 30*time.Second)
	if p.Repo != "github.com/acme/sent" || p.Team != "t1" || p.Path != sent.path || p.LastDelivery.IsZero() {
		t.Fatalf("sent pair %+v", p)
	}
	hp := h.state(held, "", Held, 30*time.Second)
	wantCmds := []string{
		"rig-relay allow 'github.com/other/held' --server '" + s.url() + "' --team 't1'",
		"rig-relay deny 'github.com/other/held'",
	}
	if hp.Reason == "" || !slices.Equal(hp.Commands, wantCmds) {
		t.Fatalf("held pair %+v", hp)
	}
	op := h.state(off, s.url(), Off, 30*time.Second)
	if len(op.Commands) != 1 || !strings.HasPrefix(op.Commands[0], "rig-relay allow 'github.com/acme/off'") {
		t.Fatalf("off pair %+v", op)
	}
	path := StatusPath(h.machine)
	fi, err := os.Stat(path)
	must(t, err)
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode())
	}
	st, err := ReadStatus(path)
	must(t, err)
	if st.V != 1 || st.Version != "test" || st.Started.IsZero() {
		t.Fatalf("header %+v", st)
	}
	if len(st.Problems) != 2 || st.Problems[0].File != broken || st.Problems[1].File != empty {
		t.Fatalf("problems %+v", st.Problems)
	}
	data := h.dump()
	secrets := []string{"dev-token", "svc-token", "hunter2", "bob:"}
	for _, secret := range secrets {
		if strings.Contains(data, secret) {
			t.Fatalf("status.json holds %q: %s", secret, data)
		}
	}
	time.Sleep(time.Second)
	before, err := os.Stat(path)
	must(t, err)
	time.Sleep(2 * time.Second)
	after, err := os.Stat(path)
	must(t, err)
	if !os.SameFile(before, after) {
		t.Fatal("rewritten although nothing changed")
	}
}

func TestServeRegistersARenamedRepoUnderItsNewKey(t *testing.T) {
	t.Parallel()
	h, s := setup(t)
	h.allow(owner+"/new-name", s, "t2")
	r := h.repo("app", origin("app"))
	// The loop can be held between two cycles, with no request on its way.
	var hold atomic.Bool
	held, release := make(chan struct{}, 1), make(chan time.Time)
	h.cfg.sleep = func(d time.Duration) <-chan time.Time {
		if !hold.Load() {
			return time.After(d)
		}
		select {
		case held <- struct{}{}:
		default:
		}
		return release
	}
	h.start()
	first := r.event()
	h.arrives(s, first, 30*time.Second)
	old := s.count("/v1/relay-tokens")
	hold.Store(true)
	select {
	case <-held:
	case <-time.After(30 * time.Second):
		t.Fatal("the loop did not wait")
	}
	r.git("remote", "set-url", "origin", origin("new-name"))
	// Nothing under the old key from here.
	at := len(s.requests())
	hold.Store(false)
	close(release)
	// Registered without waiting for an event to be refused.
	eventually(t, 5*time.Second, "the new key is registered", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.registered["github.com/acme/new-name"] != ""
	})
	id := r.event()
	h.arrives(s, id, 30*time.Second)
	s.mu.Lock()
	team, repo, mints := s.registered["github.com/acme/new-name"], s.repoOf[id], s.minted
	s.mu.Unlock()
	if team != "t2" || repo != "github.com/acme/new-name" || old != 1 || mints != 2 {
		t.Fatalf("team %q, event under %q, %d then %d tokens", team, repo, old, mints)
	}
	for _, q := range s.requests()[at:] {
		if strings.Contains(q.uri+q.body, "acme/app") {
			t.Fatalf("sent under the old key: %+v", q)
		}
		if q.uri == "/v1/events" && strings.HasPrefix(q.token, "svc-token-1-") {
			t.Fatalf("events sent with the old token: %+v", q)
		}
	}
	f, err := machine.Load(h.machine)
	must(t, err)
	if len(f.Repos) != 1 || f.Repos[0].Repo != "github.com/acme/new-name" || f.Repos[0].Team != "t2" {
		t.Fatalf("records %+v", f.Repos)
	}
	// The cursor went on.
	s.mu.Lock()
	again := s.repoOf[first]
	s.mu.Unlock()
	if again != "github.com/acme/app" {
		t.Fatalf("first event under %q", again)
	}
	h.stop()
	h.start()
	h.arrives(s, r.event(), 30*time.Second)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.minted != 2 {
		t.Fatalf("a restart asked for a token: %d", s.minted)
	}
}

func TestServeKeepsTheRecordUntilARenameIsApproved(t *testing.T) {
	t.Parallel()
	h, s := setup(t)
	h.cfg.After = func(time.Duration) <-chan time.Time { return time.After(200 * time.Millisecond) }
	r := h.repo("app", origin("app"))
	h.start()
	h.arrives(s, r.event(), 30*time.Second)
	// The new key stays pending at the server.
	s.set(func() {
		s.hook = func(w http.ResponseWriter, req *http.Request, _ []byte) bool {
			if req.URL.Path != "/v1/me" || req.URL.Query().Get("repo") != "github.com/acme/new-name" {
				return false
			}
			io.WriteString(w, `{"mode":"builtin","scopes":["rig.read"],"teams":["t1"],"repo":{"state":"pending","pending_team":"t1"}}`)
			return true
		}
	})
	r.git("remote", "set-url", "origin", origin("new-name"))
	id := r.event()
	h.state(r, s.url(), ApprovalRequired, 30*time.Second)
	f, err := machine.Load(h.machine)
	must(t, err)
	if f.Repos[0].Repo != "github.com/acme/app" {
		t.Fatalf("record changed before the join was ready: %+v", f.Repos[0])
	}
	if s.has(id) {
		t.Fatal("events sent before approval")
	}
	s.set(func() { s.hook = nil })
	h.arrives(s, id, 30*time.Second)
}

func TestServeAsksForANewTokenAfterALostAnswer(t *testing.T) {
	t.Parallel()
	h, s := setup(t)
	h.cfg.After = func(time.Duration) <-chan time.Time { return time.After(100 * time.Millisecond) }
	r := h.repo("app", origin("app"))
	// A valid token is stored already, for a record with no account.
	d, err := state.Open(r.commonDir, s.url())
	must(t, err)
	clone, err := d.CloneID()
	must(t, err)
	account := "svc:" + clone + "@" + s.url()
	b, _ := json.Marshal(login.Credential{Kind: "bearer", Token: "stale-token", ID: "id-0"})
	must(t, secret.File(h.creds).Set(context.Background(), account, string(b)))
	// The first join asks for no token, so make it need one, and lose the answer.
	b, _ = json.Marshal(login.Credential{Kind: "bearer", Token: "stale-token", ID: "id-0", Repo: "github.com/acme/elsewhere"})
	must(t, secret.File(h.creds).Set(context.Background(), account, string(b)))
	lost := 0
	s.hook = func(w http.ResponseWriter, req *http.Request, _ []byte) bool {
		if req.Method != http.MethodPost || req.URL.Path != "/v1/relay-tokens" || lost > 0 {
			return false
		}
		lost++
		// The stored token now looks good again: only NewToken replaces it.
		b, _ := json.Marshal(login.Credential{Kind: "bearer", Token: "stale-token", ID: "id-0"})
		_ = secret.File(h.creds).Set(context.Background(), account, string(b))
		panic(http.ErrAbortHandler)
	}
	s.refuse["stale-token"] = true
	h.start()
	h.arrives(s, r.event(), 15*time.Second)
	if n := s.count("/v1/relay-tokens"); n < 2 {
		t.Fatalf("%d token requests", n)
	}
	if got := s.carrying("stale-token"); slices.ContainsFunc(got, func(q string) bool { return strings.HasPrefix(q, "POST /v1/events") }) {
		t.Fatal("events were sent with the ended token")
	}
}

func TestServeStopsQuicklyAndReleasesEveryLock(t *testing.T) {
	h, s := setup(t)
	r := h.repo("app", origin("app"))
	h.start()
	h.arrives(s, r.event(), 30*time.Second)
	start := time.Now()
	h.stop()
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("stop took %s", d)
	}
	d, err := state.Open(r.commonDir, s.url())
	must(t, err)
	unlock, err := d.Lock()
	must(t, err)
	must(t, unlock())
}

// A record with a login but no key, as the move may write: its token is kept.
func TestServeRecordsTheKeyWithoutAskingForAToken(t *testing.T) {
	t.Parallel()
	h, s := setup(t)
	r := h.repo("app", origin("app"))
	s.set(func() { s.mode = "oidc" })
	h.update(func(f *machine.File) error {
		f.Repos = []machine.Repo{{CommonDir: r.commonDir, Server: s.url(), On: true, Team: "t1", Account: s.url(), Move: "moving"}}
		return nil
	})
	h.start()
	h.arrives(s, r.event(), 30*time.Second)
	eventually(t, 30*time.Second, "the key is recorded", func() bool {
		f, err := machine.Load(h.machine)
		return err == nil && f.Repos[0].Repo == "github.com/acme/app" && f.Repos[0].Move == "moving"
	})
	if n := s.count("/v1/relay-tokens") + s.count("/v1/me") + s.count("/v1/repo-registrations"); n != 0 {
		t.Fatalf("%d join requests", n)
	}
}

func TestServeSkipsATemporaryRepoItCannotRead(t *testing.T) {
	h, s := setup(t)
	h.shimGit()
	r := h.repo("tmpbroken", origin("tmpbroken"))
	repos.TempRoots = []string{filepath.Dir(r.path)}
	t.Cleanup(func() { h.stop(); repos.TempRoots = nil })
	h.breakGit("fail", r, "/.git rev-parse")
	other := h.unrecorded("other", origin("other"))
	h.update(func(f *machine.File) error {
		f.Repos = []machine.Repo{{CommonDir: other.commonDir, Server: s.url(), On: true, Team: "t1", Move: "moved"}}
		return nil
	})
	h.start()
	h.arrives(s, other.event(), 30*time.Second)
	if strings.Contains(h.dump(), "tmpbroken") {
		t.Fatalf("status lists a temporary repo: %s", h.dump())
	}
}

func TestServeGateHoldsAJoinPartWay(t *testing.T) {
	t.Parallel()
	h, s := setup(t)
	r := h.repo("hush", origin("hush"))
	s.hook = func(w http.ResponseWriter, req *http.Request, _ []byte) bool {
		if req.URL.Path == "/v1/me" {
			// The rule changes while the server answers.
			h.update(func(f *machine.File) error { return f.Deny(owner + "/hush") })
		}
		return false
	}
	h.start()
	h.state(r, "", Held, 30*time.Second)
	if n := s.count("/v1/repo-registrations") + s.count("/v1/relay-tokens") + s.count("/v1/events"); n != 0 {
		t.Fatalf("%d requests after the repo was denied", n)
	}
}

// attemptOn runs one attempt of a pair, with no worker to hold it back.
func (h *harness) attemptOn(s *hq, r *testRepo) Pair {
	return h.attemptWith(s, r, func(_ *relay.Loop, end func()) { end() })
}

// attemptCycle runs one attempt up to the first wait of its loop, so after one
// cycle and its reports.
func (h *harness) attemptCycle(s *hq, r *testRepo) Pair {
	return h.attemptWith(s, r, func(l *relay.Loop, end func()) {
		wait := l.Wait
		l.Wait = func(ctx context.Context, d time.Duration) error {
			end()
			return wait(ctx, d)
		}
	})
}

func (h *harness) attemptWith(s *hq, r *testRepo, tune func(*relay.Loop, func())) Pair {
	cfg := h.cfg
	cfg.Log = slog.New(slog.DiscardHandler)
	cfg.After = time.After
	srv := &server{cfg: cfg, home: h.home, slots: source.NewSlots(1), dirty: make(chan struct{}, 1),
		logins: map[[2]string]machine.Store{}, lost: map[pairID]bool{},
		sources: &login.Sources{Store: login.MachineStores(h.machine), Options: login.Options{LockWait: h.lockWait}}}
	p := &pair{w: &worker{s: srv}, server: s.url(), common: r.commonDir, kick: make(chan struct{}, 1)}
	// The deadline only ends a hang; an attempt that reaches its loop is ended there.
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	srv.cfg.Tune = func(l *relay.Loop) { tune(l, cancel) }
	h.how = p.attempt(ctx)
	return p.status()
}

func TestServeAnAttemptTakesNoLockForAHeldOrOldPair(t *testing.T) {
	t.Parallel()
	h, s := setup(t)
	heldRepo := h.repo("hush", "git@github.com:other/hush.git")
	oldRepo := h.repo("old", origin("old"))
	h.update(func(f *machine.File) error {
		f.Repos = []machine.Repo{{CommonDir: oldRepo.commonDir, Repo: "github.com/acme/old", Server: s.url(), On: true, Move: "old"}}
		return nil
	})
	for r, want := range map[*testRepo]string{heldRepo: Held, oldRepo: Old} {
		if p := h.attemptOn(s, r); p.State != want {
			t.Errorf("%s: %+v", r.name, p)
		}
		if _, err := os.Stat(filepath.Join(r.commonDir, "rig-relay")); err == nil {
			t.Errorf("%s: state was made", r.name)
		}
	}
	if n := s.count(""); n != 0 {
		t.Errorf("%d requests", n)
	}
}

func TestServeNamesWhyALoopStopped(t *testing.T) {
	t.Parallel()
	h, s := setup(t)
	refused := &refusal{machine.Decision{Why: machine.NoRemote}.Reason()}
	command := "rig-relay login --server '" + s.url() + "' --token"
	for _, c := range []struct {
		name, account, state, command, reason string
		err                                   error
	}{
		{"held by the decision", "", Held, "", "no remote", &client.Error{Class: client.Held, Cause: refused}},
		{"held for want of a read", "", Retrying, "", "git broke", &client.Error{Class: client.Held, Cause: errors.New("git broke")}},
		{"login refused", s.url(), SignInRequired, command, "", &client.Error{Class: client.Unauthorized, Status: 401}},
		{"repo token refused", "svc:c@" + s.url(), SignInRequired, "rig-relay install --repo '/it'\\''s here' --server '" + s.url() + "'", "", &client.Error{Class: client.Unauthorized, Status: 401}},
		{"issuer down", s.url(), Retrying, "", "unreachable", &client.Error{Class: client.Unauthorized, Cause: oidcdev.ErrIssuerUnreachable}},
		{"access refused", "", Retrying, "", "refused access", &client.Error{Class: client.Forbidden, Status: 403}},
		{"batch rejected", "", Retrying, "", "422", &client.Error{Class: client.Rejected, Status: 422}},
		{"a local fault", "", Retrying, "", "disk full", errors.New("commit cursor: disk full")},
		{"a password in a URL", "", Retrying, "", "://host/x", errors.New("fetch https://bob:hunter2@host/x")},
		{"git failed after a renewal", "", Retrying, "", "git broke",
			&client.Error{Class: client.Unauthorized, Cause: &gateError{errors.New("git broke")}}},
	} {
		p := &pair{w: &worker{s: &server{cfg: Config{Log: slog.New(slog.DiscardHandler)}, dirty: make(chan struct{}, 1),
			sources: &loginpkg.Sources{}}}, server: s.url(), common: h.home}
		p.stopped(context.Background(), c.err, c.account, "/it's here")
		got := p.status()
		var commands []string
		if c.command != "" {
			commands = []string{c.command}
		}
		if got.State != c.state || !slices.Equal(got.Commands, commands) || !strings.Contains(got.Reason, c.reason) || strings.Contains(got.Reason, "hunter2") {
			t.Errorf("%s: %+v", c.name, got)
		}
	}
}

func TestServeSaysDeliveringOnlyAfterACleanCycle(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name    string
		o       observed
		state   string
		healthy bool
	}{
		{"nothing committed", observed{posted: true}, Retrying, false},
		{"post failed", observed{committed: true, posted: true, postFailed: true}, Retrying, false},
		{"nothing to send", observed{committed: true}, Delivering, false},
		{"sent", observed{committed: true, posted: true}, Delivering, true},
	} {
		p := &pair{w: &worker{s: &server{dirty: make(chan struct{}, 1)}}, st: Pair{State: Retrying}}
		o := c.o
		o.p = p
		o.waiting()
		if p.st.State != c.state || p.healthy != c.healthy {
			t.Errorf("%s: %s, healthy %v", c.name, p.st.State, p.healthy)
		}
	}
}

func TestServeProposesOnlyWhatTheRulesAgreeOn(t *testing.T) {
	t.Parallel()
	d := machine.Decision{Why: machine.NoRule, Key: "github.com/other/x", Remote: "origin"}
	rules := func(server, team string) machine.File {
		return machine.File{V: 1, Rules: []machine.Rule{
			{Action: "allow", Match: "github.com/a/*", Server: "https://one", Team: "t1"},
			{Action: "allow", Match: "github.com/b/*", Server: server, Team: team},
		}}
	}
	for _, c := range []struct {
		f            machine.File
		server, want string
	}{
		{rules("https://one", "t1"), "", "--server 'https://one' --team 't1'"},
		{rules("https://two", "t2"), "", "--server 'URL' --team 'TEAM'"},
		{rules("https://two", "t2"), "https://two", "--server 'https://two' --team 't2'"},
	} {
		e := Pair{Server: c.server}
		held(&e, c.f, d)
		if len(e.Commands) != 2 || !strings.HasSuffix(e.Commands[0], c.want) {
			t.Errorf("%q: %v", c.server, e.Commands)
		}
	}
}

func TestServeSaysWhyAJoinStopped(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, state, reason string
		code                int
	}{
		{"login refused", SignInRequired, "sign-in", 401},
		{"no access", Retrying, "no access", 403},
		{"server failing", Retrying, "me", 500},
		{"server down", Retrying, "cannot be reached", 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, s := setup(t)
			s.hook = func(w http.ResponseWriter, _ *http.Request, _ []byte) bool {
				w.WriteHeader(c.code)
				return true
			}
			if c.code == 0 {
				s.srv.Close()
			}
			r := h.repo("app", origin("app"))
			h.start()
			eventually(t, 30*time.Second, "the reason; "+h.dump(), func() bool {
				p, _ := h.pair(r, s.url())
				return p.State == c.state && strings.Contains(p.Reason, c.reason)
			})
			p, _ := h.pair(r, s.url())
			if (c.state == SignInRequired) != (len(p.Commands) == 1) {
				t.Fatalf("commands %v", p.Commands)
			}
			if p.LastFailure.IsZero() {
				t.Fatalf("no last failure: %+v", p)
			}
		})
	}
}

func TestServeARefusedCheckStopsThePair(t *testing.T) {
	t.Parallel()
	h, s := setup(t)
	s.hook = func(w http.ResponseWriter, _ *http.Request, body []byte) bool {
		if !strings.Contains(string(body), "workflowChecks") {
			return false
		}
		w.WriteHeader(401)
		return true
	}
	r := h.repo("app", origin("app"))
	h.start()
	if p := h.state(r, s.url(), SignInRequired, 30*time.Second); p.LastFailure.IsZero() {
		t.Fatalf("no last failure: %+v", p)
	}
}

func TestServeWaitsAreShortAgainAfterADelivery(t *testing.T) {
	t.Parallel()
	h, s := setup(t)
	s.mode = "oidc"
	var refuse atomic.Int32
	refuse.Store(3)
	s.hook = func(w http.ResponseWriter, _ *http.Request, body []byte) bool {
		if !strings.Contains(string(body), "ev-app") || refuse.Add(-1) < 0 {
			return false
		}
		w.WriteHeader(422)
		return true
	}
	d := &delays{}
	h.cfg.After = d.after
	r := h.repo("app", origin("app"))
	first := r.event()
	h.start()
	h.arrives(s, first, 30*time.Second)
	h.state(r, s.url(), Delivering, 30*time.Second)
	// Some cycles, so that the delivery is seen.
	time.Sleep(time.Second)
	refuse.Store(1)
	h.arrives(s, r.event(), 30*time.Second)
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, time.Second}
	if got := d.all(); !slices.Equal(got, want) {
		t.Fatalf("delays %v", got)
	}
}

func TestServeAChangeStartsAStoppedPairAtOnce(t *testing.T) {
	t.Parallel()
	h, s := setup(t)
	s.mode = "oidc"
	s.hook = func(w http.ResponseWriter, _ *http.Request, body []byte) bool {
		if !strings.Contains(string(body), "ev-app") {
			return false
		}
		w.WriteHeader(403)
		return true
	}
	d := &delays{hold: true}
	h.cfg.After = d.after
	r := h.repo("app", origin("app"))
	r.event()
	h.start()
	sends := func() (n int) {
		for _, q := range s.requests() {
			if strings.Contains(q.body, "ev-app") {
				n++
			}
		}
		return n
	}
	again := func(what string, change func()) {
		t.Helper()
		eventually(t, 30*time.Second, "stopped", func() bool { return len(d.all()) == sends() && sends() > 0 })
		before := sends()
		time.Sleep(500 * time.Millisecond)
		if sends() != before {
			t.Fatalf("sent again with nothing changed, before %s", what)
		}
		change()
		eventually(t, 30*time.Second, "sent again after "+what, func() bool { return sends() > before })
	}
	again("a rule", func() { h.allow("github.com/elsewhere/*", s, "t1") })
	again("a remote", func() { r.git("remote", "add", "up", "https://github.com/acme/app.git") })
}

func TestServeAChangedRecordIsUsedByTheRunningPair(t *testing.T) {
	t.Parallel()
	h, s := setup(t)
	r := h.repo("app", origin("app"))
	// A task that asks for a review, which the relay reports with its head.
	write(t, filepath.Join(r.commonDir, "fake", "tasks"),
		`[{"id":"t-1","recordedState":"implementing","headSha":"0123456789012345678901234567890123456789",`+
			`"fields":{"reviewRequest":"{\"v\":1,\"task\":\"t-1\",\"state\":\"implementing\"}"}}]`, 0o644)
	h.start()
	sent := func(text string) func() bool {
		return func() bool { return len(s.carrying(text)) > 0 }
	}
	h.arrives(s, r.event(), 30*time.Second)
	if !sent("test-box")() || sent("reviewHeads")() {
		t.Fatalf("requests %v", s.requests())
	}
	h.update(func(f *machine.File) error {
		f.Repos[0].Environment, f.Repos[0].ReviewHeads = "lab-bench", true
		return nil
	})
	eventually(t, 5*time.Second, "heads are reported", sent("reviewHeads"))
	eventually(t, 5*time.Second, "under the record's environment", sent("lab-bench"))
}

func TestServeARepoUnderTwoSpellingsIsOnePair(t *testing.T) {
	t.Parallel()
	h, s := setup(t)
	r := h.unrecorded("app", origin("app"))
	link := r.path + "-link"
	must(t, os.Symlink(r.path, link))
	(&testRepo{t: t, commonDir: filepath.Join(link, ".git")}).record(h.home)
	h.update(func(f *machine.File) error {
		f.Repos = []machine.Repo{{CommonDir: r.commonDir, Server: s.url(), On: true, Team: "t1", Move: "moved"}}
		return nil
	})
	h.start()
	h.arrives(s, r.event(), 30*time.Second)
	h.state(r, s.url(), Delivering, 30*time.Second)
	st, err := ReadStatus(StatusPath(h.machine))
	must(t, err)
	if len(st.Pairs) != 1 {
		t.Fatalf("pairs %+v", st.Pairs)
	}
}

func TestServeANewLoginIsUsedByARunningPair(t *testing.T) {
	t.Parallel()
	h, s := setup(t)
	s.mode = "oidc"
	r := h.repo("app", origin("app"))
	h.start()
	h.arrives(s, r.event(), 30*time.Second)
	h.login(s, "other-token")
	time.Sleep(time.Second)
	id := r.event()
	h.arrives(s, id, 30*time.Second)
	for _, q := range s.requests() {
		if strings.Contains(q.body, id) && q.token != "other-token" {
			t.Fatalf("sent with %q", q.token)
		}
	}
}

func TestServeARenameEndsATokenThatNamesNoRepoAndKeepsTheLogin(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, account string }{{"a repo token", "svc"}, {"the developer login", "server"}} {
		t.Run(c.name, func(t *testing.T) {
			h, s := setup(t)
			r := h.repo("app", origin("new-name"))
			h.allow(owner+"/new-name", s, "t2")
			account := s.url()
			if c.account == "svc" {
				account = "svc:c-1@" + s.url()
				b, _ := json.Marshal(login.Credential{Kind: "bearer", Token: "nameless-token", ID: "id-0"})
				must(t, secret.File(h.creds).Set(context.Background(), account, string(b)))
			}
			h.update(func(f *machine.File) error {
				// Written with a slash at the end: it is the same repo.
				f.Repos = []machine.Repo{{CommonDir: r.commonDir + "/", Repo: "github.com/acme/app", Server: s.url(), On: true, Team: "t1", Account: account, Move: "moved"}}
				return nil
			})
			h.start()
			h.arrives(s, r.event(), 30*time.Second)
			if n := s.count("/v1/relay-tokens"); n == 0 {
				t.Fatal("no new token")
			}
			s.set(func() {
				if team := s.registered["github.com/acme/new-name"]; team != "t2" {
					t.Errorf("registered with %q, not the new key's team", team)
				}
			})
			dev, err := login.Read(context.Background(), secret.File(h.creds), s.url())
			must(t, err)
			if dev.Token != "dev-token" {
				t.Fatal("the developer login was overwritten")
			}
		})
	}
}

func TestServeReadsAgainAfterAFailedRead(t *testing.T) {
	h, s := setup(t)
	h.shimGit()
	old := evalRetry
	evalRetry = 500 * time.Millisecond
	t.Cleanup(func() { h.stop(); evalRetry = old })
	r := h.repo("app", origin("app"))
	h.breakGit("fail", r, "/.git rev-parse")
	h.start()
	h.state(r, "", Retrying, 30*time.Second)
	h.breakGit("fail", r, "")
	h.arrives(s, r.event(), 30*time.Second)
}

func TestServeKeepsTheLastStatusOfARepoNotYetRead(t *testing.T) {
	h, _ := setup(t)
	h.shimGit()
	r := h.repo("hush", "git@github.com:other/hush.git")
	h.start()
	h.state(r, "", Held, 30*time.Second)
	h.stop()
	h.breakGit("hang", r, "/.git rev-parse")
	other := h.repo("other", "git@github.com:other/other.git")
	h.start()
	h.state(other, "", Held, 10*time.Second)
	if p, ok := h.pair(r, ""); !ok || p.State != Held {
		t.Fatalf("status %s", h.dump())
	}
}

func TestServeSaysRetryingWhileSendsFail(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, only string }{{"events", "ev-app"}, {"checks", "workflowChecks"}} {
		t.Run(c.name, func(t *testing.T) {
			h, s := setup(t)
			s.hook = func(w http.ResponseWriter, _ *http.Request, body []byte) bool {
				if !strings.Contains(string(body), c.only) {
					return false
				}
				w.WriteHeader(500)
				return true
			}
			r := h.repo("app", origin("app"))
			r.event()
			h.start()
			eventually(t, 30*time.Second, "the failure is shown; "+h.dump(), func() bool {
				p, _ := h.pair(r, s.url())
				return p.State == Retrying && strings.Contains(p.Reason, "500")
			})
			// Cycles go on, or the batch is tried again; neither is a delivery.
			time.Sleep(time.Second)
			if p, _ := h.pair(r, s.url()); p.State != Retrying {
				t.Fatalf("pair %+v", p)
			}
		})
	}
}

func TestServeSaysRetryingWhileRigFails(t *testing.T) {
	t.Parallel()
	h, s := setup(t)
	r := h.repo("app", origin("app"))
	h.start()
	h.arrives(s, r.event(), 30*time.Second)
	h.state(r, s.url(), Delivering, 30*time.Second)
	write(t, filepath.Join(r.commonDir, "fake", "broken"), "", 0o600)
	r.event()
	eventually(t, 30*time.Second, "the scan failure is shown; "+h.dump(), func() bool {
		p, _ := h.pair(r, s.url())
		return p.State == Retrying && strings.Contains(p.Reason, "scan failed")
	})
	time.Sleep(1500 * time.Millisecond)
	if p, _ := h.pair(r, s.url()); p.State != Retrying {
		t.Fatalf("pair %+v", p)
	}
}

func TestServeARetryReadsTheLoginAgain(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, path string }{{"refused while joining", "/v1/me"}, {"refused while sending", "/v1/events"}} {
		t.Run(c.name, func(t *testing.T) {
			h, s := setup(t)
			s.mode = "oidc"
			s.hook = func(w http.ResponseWriter, req *http.Request, _ []byte) bool {
				if req.URL.Path != c.path || req.Header.Get("Authorization") != "Bearer dev-token" {
					return false
				}
				w.WriteHeader(401)
				return true
			}
			h.cfg.After = func(time.Duration) <-chan time.Time { return time.After(200 * time.Millisecond) }
			r := h.repo("app", origin("app"))
			id := r.event()
			h.start()
			h.state(r, s.url(), SignInRequired, 30*time.Second)
			// The store changes and nothing says so.
			b, _ := json.Marshal(login.Credential{Kind: "bearer", Token: "new-token"})
			must(t, secret.File(h.creds).Set(context.Background(), s.url(), string(b)))
			h.arrives(s, id, 30*time.Second)
		})
	}
}

func TestServeHoldsARepoWithNoOriginAndTwoRemotes(t *testing.T) {
	t.Parallel()
	h, s := setup(t)
	r := h.repo("app", "")
	r.git("remote", "add", "one", origin("app"))
	r.git("remote", "add", "two", origin("app"))
	h.start()
	p := h.state(r, s.url(), Held, 30*time.Second)
	if !strings.Contains(p.Reason, "origin") || s.count("") != 0 {
		t.Fatalf("%d requests, pair %+v", s.count(""), p)
	}
}

func TestServeTwoServersShareOneCheck(t *testing.T) {
	t.Parallel()
	h, s := setup(t)
	second := newHQ(t)
	h.login(second, "dev-token")
	h.allow(rule, second, "t1")
	r := h.repo("app", origin("app"))
	h.start()
	for _, q := range []*hq{s, second} {
		eventually(t, 30*time.Second, "checks at both", func() bool { return len(q.carrying("workflowChecks")) > 0 })
	}
	time.Sleep(time.Second)
	data, err := os.ReadFile(filepath.Join(r.commonDir, "fake", "log"))
	must(t, err)
	if n := strings.Count(string(data), "next\n"); n != 1 {
		t.Fatalf("%d checks for one repo", n)
	}
}

func TestServeLoopsDoNotRunInStep(t *testing.T) {
	t.Parallel()
	h, s := setup(t)
	h.cfg.Interval = 100 * time.Millisecond
	var mu sync.Mutex
	var waits []time.Duration
	h.cfg.sleep = func(d time.Duration) <-chan time.Time {
		mu.Lock()
		defer mu.Unlock()
		waits = append(waits, d)
		return time.After(d)
	}
	r := h.repo("app", origin("app"))
	h.start()
	h.arrives(s, r.event(), 30*time.Second)
	eventually(t, 20*time.Second, "twenty waits of the loop", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(waits) >= 20
	})
	mu.Lock()
	defer mu.Unlock()
	least, most := slices.Min(waits), slices.Max(waits)
	if least < h.cfg.Interval || most > h.cfg.Interval*6/5 || least == most {
		t.Fatalf("waits from %s to %s", least, most)
	}
}

func TestServeStopsAPairThatIsNoLongerWanted(t *testing.T) {
	t.Parallel()
	done := make(chan struct{})
	p := &pair{done: done, cancel: func() { close(done) }}
	w := &worker{pairs: map[string]*pair{"https://hq": p}}
	w.apply(context.Background(), view{}, nil, nil)
	select {
	case <-done:
	default:
		t.Fatal("the pair still runs")
	}
}

func TestServeNamesADeletedRepoWithItsRecord(t *testing.T) {
	t.Parallel()
	h, s := setup(t)
	gone := filepath.Join(filepath.Dir(h.home), "src", "gone", ".git")
	h.update(func(f *machine.File) error {
		f.Repos = []machine.Repo{{CommonDir: gone, Repo: "github.com/acme/gone", Server: s.url(), On: true, Team: "t1", Move: "moved"}}
		return nil
	})
	h.start()
	eventually(t, 30*time.Second, "the pair is named; "+h.dump(), func() bool {
		st, _ := ReadStatus(StatusPath(h.machine))
		return len(st.Pairs) == 1 && st.Pairs[0].Server == s.url() && st.Pairs[0].State == Retrying && st.Pairs[0].Reason != ""
	})
}

func TestServeNoticeWaitsForReposStillBeingRead(t *testing.T) {
	t.Parallel()
	got := make(chan []string, 2)
	s := &server{cfg: Config{Log: slog.New(slog.DiscardHandler), Notify: func(_ context.Context, _ string, lines []string) error {
		got <- lines
		return nil
	}}, dirty: make(chan struct{}, 1)}
	held := func(name string, read bool) *worker {
		return &worker{common: name, evaluated: read, static: []Pair{{CommonDir: name, Path: name, State: Held, Reason: "r"}}}
	}
	slow := held("b", false)
	sv := &supervisor{server: s, noticed: map[string]bool{}, workers: map[string]*worker{"a": held("a", true), "b": slow}}
	path := filepath.Join(t.TempDir(), "status.json")
	sv.report(context.Background(), path, nil, true)
	select {
	case n := <-got:
		t.Fatalf("a notice while a repo is being read: %v", n)
	case <-time.After(200 * time.Millisecond):
	}
	slow.evaluated = true
	sv.report(context.Background(), path, nil, true)
	select {
	case n := <-got:
		if !slices.Equal(n, []string{"a: r", "b: r"}) {
			t.Fatalf("notice %v", n)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("no notice")
	}
	// A repo that is never read does not hold the notice back for good.
	sv.workers["c"], sv.workers["d"] = held("c", true), held("d", false)
	sv.report(context.Background(), path, nil, true)
	sv.pending = time.Now().Add(-firstPass)
	sv.report(context.Background(), path, nil, true)
	select {
	case <-got:
	case <-time.After(30 * time.Second):
		t.Fatal("no notice after the wait")
	}
}

func TestServeAnAttemptStopsAJoinPartWay(t *testing.T) {
	t.Parallel()
	h, s := setup(t)
	r := h.repo("hush", origin("hush"))
	s.hook = func(w http.ResponseWriter, req *http.Request, _ []byte) bool {
		if req.URL.Path == "/v1/repo-registrations" {
			h.update(func(f *machine.File) error { return f.Deny(owner + "/hush") })
		}
		return false
	}
	p := h.attemptOn(s, r)
	if p.State != Held {
		t.Fatalf("pair %+v", p)
	}
	got := s.requests()
	if last := got[len(got)-1]; last.uri != "/v1/repo-registrations" {
		t.Fatalf("a request after the repo was denied: %s %s", last.method, last.uri)
	}
}

// A new attempt looks for the repo again, and takes a new lock.
func TestServeStartsAgainAfterAFailedScan(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		// prepare returns what breaks the repo of the running pair.
		prepare func(h *harness, s *hq, r *testRepo) func()
	}{
		{"its worktree is removed", func(h *harness, s *hq, r *testRepo) func() {
			r.git("-c", "user.name=t", "-c", "user.email=t@example", "commit", "-q", "--allow-empty", "-m", "one")
			r.git("worktree", "add", "-q", r.path+"-wt")
			h.update(func(f *machine.File) error {
				f.Repos = []machine.Repo{{CommonDir: r.commonDir, Path: r.path + "-wt", Server: s.url(), On: true, Team: "t1", Move: "moved"}}
				return nil
			})
			return func() { r.git("worktree", "remove", "--force", r.path+"-wt") }
		}},
		{"it is made again", func(h *harness, s *hq, r *testRepo) func() {
			next := h.unrecorded("app-next", origin("app"))
			return func() {
				must(h.t, os.Rename(r.path, r.path+"-before"))
				must(h.t, os.Rename(next.path, r.path))
				r.n = 10 // other ids than before
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, s := setup(t)
			r := h.repo("app", origin("app"))
			breakIt := c.prepare(h, s, r)
			h.start()
			h.arrives(s, r.event(), 30*time.Second)
			breakIt()
			h.arrives(s, r.event(), 30*time.Second)
			d, err := state.Open(r.commonDir, s.url())
			must(t, err)
			if unlock, err := d.Lock(); err == nil {
				_ = unlock()
				t.Fatal("another relay could take the lock")
			}
		})
	}
}

func TestServeAFailedScanAfterACleanOneStartsAgainSoon(t *testing.T) {
	t.Parallel()
	h, s := setup(t)
	d := &delays{}
	h.cfg.After = d.after
	// Nothing is sent between events.
	h.cfg.Tune = func(l *relay.Loop) { l.WorkflowChecks = nil }
	r := h.repo("app", origin("app"))
	h.start()
	h.state(r, s.url(), Delivering, 30*time.Second)
	broken := filepath.Join(r.commonDir, "fake", "broken")
	// A change that brings no event.
	fail := func(ref string) (n int) {
		n = len(d.all())
		write(t, broken, "", 0o600)
		write(t, filepath.Join(r.commonDir, "refs", "rig", "tasks", ref), "x", 0o644)
		return n
	}
	fail("one")
	eventually(t, 20*time.Second, "three waits", func() bool { return len(d.all()) >= 3 })
	// Only the attempt that had worked starts the waits afresh.
	if got := d.all()[:3]; !slices.Equal(got, []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}) {
		t.Fatalf("waits %v", got)
	}
	must(t, os.Remove(broken))
	h.state(r, s.url(), Delivering, 30*time.Second)
	n := fail("two")
	eventually(t, 30*time.Second, "another wait", func() bool { return len(d.all()) > n })
	if got := d.all()[n]; got != time.Second {
		t.Fatalf("waited %s after a scan that had worked; %v", got, d.all())
	}
}

func TestServeFollowsARemoteNobodyChose(t *testing.T) {
	t.Parallel()
	h, s := setup(t)
	r := h.repo("app", origin("app"))
	h.start()
	h.arrives(s, r.event(), 30*time.Second)
	record := func() machine.Repo {
		f, err := machine.Load(h.machine)
		must(t, err)
		return f.Repos[0]
	}
	if got := record(); got.Remote != "" {
		t.Fatalf("a remote nobody chose was recorded: %+v", got)
	}
	r.git("remote", "rename", "origin", "upstream")
	h.arrives(s, r.event(), 30*time.Second)
	r.git("remote", "remove", "upstream")
	r.git("remote", "add", "hq", origin("new-name"))
	id := r.event()
	h.arrives(s, id, 30*time.Second)
	s.set(func() {
		if got := s.repoOf[id]; got != "github.com/acme/new-name" {
			t.Errorf("sent under %q", got)
		}
	})
	if got := record(); got.Remote != "" || got.Repo != "github.com/acme/new-name" {
		t.Fatalf("record %+v", got)
	}
}

func TestServeHoldsARepoWhoseChosenRemoteIsGone(t *testing.T) {
	t.Parallel()
	h, s := setup(t)
	// Shown without what precedes the "@", as git's other output is.
	const chosen = "me@hq"
	// Only a change starts a stopped pair.
	h.cfg.After = (&delays{hold: true}).after
	r := h.repo("app", origin("app"))
	r.git("remote", "rename", "origin", chosen)
	h.update(func(f *machine.File) error {
		f.Repos = []machine.Repo{{CommonDir: r.commonDir, Server: s.url(), Remote: chosen, On: true, Team: "t1", Move: "moved"}}
		return nil
	})
	h.start()
	h.arrives(s, r.event(), 30*time.Second)
	// The one remote that is left would do, had nobody chosen.
	gone := func() string {
		r.git("remote", "rename", chosen, "origin")
		id := r.event()
		p := h.state(r, s.url(), Held, 30*time.Second)
		if !strings.Contains(p.Reason, `"hq"`) || !strings.Contains(p.Reason, h.machine) {
			t.Fatalf("reason %q", p.Reason)
		}
		time.Sleep(time.Second)
		if s.has(id) {
			t.Fatal("sent through another remote")
		}
		return id
	}
	id := gone()
	r.git("remote", "rename", "origin", chosen)
	h.arrives(s, id, 30*time.Second)
	id = gone()
	h.update(func(f *machine.File) error { f.Repos[0].Remote = ""; return nil })
	h.arrives(s, id, 30*time.Second)
}

func TestServeSavesARenewedLoginWhenItStops(t *testing.T) {
	h, s := newHarness(t), newHQ(t)
	s.mode = "oidc"
	var issuer *httptest.Server
	issuer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/token" {
			_, _ = io.WriteString(w, `{"access_token":"access-1","refresh_token":"refresh-1","expires_in":3600}`)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"issuer": issuer.URL, "authorization_endpoint": issuer.URL + "/auth",
			"token_endpoint": issuer.URL + "/token", "jwks_uri": issuer.URL + "/jwks"})
	}))
	t.Cleanup(issuer.Close)
	dir := filepath.Join(h.cfgDir, "oidc")
	store := secret.File(filepath.Join(dir, "creds.json"))
	b, _ := json.Marshal(login.Credential{Kind: "oidc", Issuer: issuer.URL, ClientID: "relay",
		Access: "access-0", Refresh: "refresh-0", Expiry: time.Now().Add(-time.Hour)})
	must(t, store.Set(context.Background(), s.url(), string(b)))
	must(t, login.Record(h.machine, s.url(), machine.Store{Kind: "file", File: filepath.Join(dir, "creds.json")}))
	h.allow(rule, s, "t1")
	// The store can be read and not written.
	must(t, os.Chmod(dir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	saved := func() string {
		c, err := login.Read(context.Background(), store, s.url())
		must(t, err)
		return c.Refresh
	}
	r := h.repo("app", origin("app"))
	h.start()
	h.arrives(s, r.event(), 30*time.Second)
	if got := saved(); got != "refresh-0" {
		t.Fatalf("saved %q to a store that cannot be written", got)
	}
	must(t, os.Chmod(dir, 0o700))
	h.stop()
	if got := saved(); got != "refresh-1" {
		t.Fatalf("after the stop the store holds %q", got)
	}
}

// record writes r's only record at s, as the move would.
func (h *harness) record(s *hq, r *testRepo, change func(*machine.Repo)) {
	h.t.Helper()
	rec := machine.Repo{CommonDir: r.commonDir, Server: s.url(), On: true, Team: "t1", Move: "moved"}
	if change != nil {
		change(&rec)
	}
	h.update(func(f *machine.File) error { f.Repos = []machine.Repo{rec}; return nil })
}

// link points cur at r, in place of what it led to.
func link(t *testing.T, r *testRepo, cur string) {
	t.Helper()
	_ = os.Remove(cur)
	must(t, os.Symlink(r.path, cur))
}

func TestServeStopsReadingAPathThatLeadsToAnotherClone(t *testing.T) {
	t.Parallel()
	h, s := setup(t)
	a, b := h.repo("app", origin("app")), h.unrecorded("app-b", origin("app"))
	cur := a.path + "-cur"
	link(t, a, cur)
	h.record(s, a, func(r *machine.Repo) { r.Path = cur })
	h.start()
	h.arrives(s, a.event(), 30*time.Second)
	b.event()
	b.event()
	link(t, b, cur)
	h.arrives(s, a.event(), 30*time.Second)
	if got := s.carrying("ev-app-b"); len(got) != 0 {
		t.Fatalf("the other clone's events went out: %v", got)
	}
}

func TestServeAWorkerFollowsItsDirectoryToAnotherClone(t *testing.T) {
	t.Parallel()
	h, s := setup(t)
	a, b := h.unrecorded("app", origin("app")), h.unrecorded("app-b", origin("app"))
	cur := a.path + "-cur"
	link(t, a, cur)
	(&testRepo{t: t, commonDir: filepath.Join(cur, ".git")}).record(h.home)
	h.start()
	h.arrives(s, a.event(), 30*time.Second)
	link(t, b, cur)
	// Something changes, so the repo is read again.
	h.allow("github.com/elsewhere/*", s, "t1")
	h.arrives(s, b.event(), 30*time.Second)
}

func TestServeSendsNothingOnceItsLockFileIsReplaced(t *testing.T) {
	t.Parallel()
	h, s := setup(t)
	s.mode = "oidc"
	var down atomic.Bool
	s.hook = func(w http.ResponseWriter, req *http.Request, _ []byte) bool {
		if !down.Load() || req.URL.Path != "/v1/events" {
			return false
		}
		w.WriteHeader(500)
		return true
	}
	h.cfg.sleep = func(time.Duration) <-chan time.Time { return time.After(50 * time.Millisecond) }
	r := h.repo("app", origin("app"))
	h.start()
	h.arrives(s, r.event(), 30*time.Second)
	down.Store(true)
	id := r.event()
	eventually(t, 30*time.Second, "the batch is tried again", func() bool { return len(s.carrying(id)) >= 2 })
	// Cloned again at the same path, and an old relay locks it.
	next := h.unrecorded("app-next", origin("app"))
	d, err := state.Open(next.commonDir, s.url())
	must(t, err)
	unlock, err := d.Lock()
	must(t, err)
	t.Cleanup(func() { _ = unlock() })
	must(t, os.Rename(r.path, r.path+"-before"))
	must(t, os.Rename(next.path, r.path))
	time.Sleep(500 * time.Millisecond)
	down.Store(false)
	time.Sleep(time.Second)
	if s.has(id) {
		t.Fatal("sent beside the relay that holds the lock")
	}
	h.state(r, s.url(), WaitingForLock, 30*time.Second)
}

// A task that asks for a review, which the relay reports with its head.
const reviewTask = `[{"id":"t-1","recordedState":"implementing","headSha":"0123456789012345678901234567890123456789",` +
	`"fields":{"reviewRequest":"{\"v\":1,\"task\":\"t-1\",\"state\":\"implementing\"}"}}]`

func TestServeReportsNoHeadsTurnedOffWhileItStarts(t *testing.T) {
	h, s := setup(t)
	h.shimGit()
	s.mode = "oidc"
	r := h.repo("app", origin("app"))
	write(t, filepath.Join(r.commonDir, "fake", "tasks"), reviewTask, 0o644)
	sent := func(heads bool) {
		h.record(s, r, func(rec *machine.Repo) {
			rec.Repo, rec.Account, rec.ReviewHeads = "github.com/acme/app", s.url(), heads
		})
	}
	sent(false)
	off, err := os.ReadFile(h.machine)
	must(t, err)
	write(t, h.machine+".off", string(off), 0o600)
	sent(true)
	h.onGit(r, " remote -v", "cp '"+h.machine+".off' '"+h.machine+"'")
	r.event()
	h.attemptCycle(s, r)
	if got := s.carrying("reviewHeads"); len(got) != 0 {
		t.Fatalf("heads reported after they were turned off: %v", got)
	}
}

func TestServeSendsNothingUnderARemoteThatStoppedCounting(t *testing.T) {
	h, s := setup(t)
	h.shimGit()
	r := h.repo("app", "")
	r.git("remote", "add", "fork", origin("app"))
	h.onGit(r, " remote -v", "git -C '"+r.path+"' remote add origin "+origin("new-name"))
	r.event()
	h.attemptCycle(s, r)
	if got := s.carrying("acme/app"); len(got) != 0 {
		t.Fatalf("sent under the key of the remote chosen before origin came: %v", got)
	}
}

func TestServeSendsThroughAChosenRemoteNamedLikeAURL(t *testing.T) {
	t.Parallel()
	h, s := setup(t)
	const name = "https://bob@github.com/acme/app"
	r := h.repo("app", "")
	r.git("config", "remote."+name+".url", origin("app"))
	h.record(s, r, func(rec *machine.Repo) { rec.Remote = name })
	id := r.event()
	p := h.attemptCycle(s, r)
	if !s.has(id) {
		t.Fatalf("not sent: %+v", p)
	}
}

func TestServeAJoinLeavesARecordChangedUnderItAlone(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name   string
		change func(*machine.File)
	}{
		{"removed", func(f *machine.File) { f.Repos = nil }},
		{"edited", func(f *machine.File) { f.Repos[0].Environment = "lab" }},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, s := setup(t)
			r := h.repo("app", origin("app"))
			h.record(s, r, nil)
			var want machine.File
			s.hook = func(_ http.ResponseWriter, req *http.Request, _ []byte) bool {
				if req.URL.Path == "/v1/relay-tokens" {
					h.update(func(f *machine.File) error { c.change(f); want = *f; return nil })
				}
				return false
			}
			h.attemptOn(s, r)
			f, err := machine.Load(h.machine)
			must(t, err)
			if !slices.Equal(f.Repos, want.Repos) || h.how != changed {
				t.Fatalf("records %+v, ended %d", f.Repos, h.how)
			}
		})
	}
}

// The token for the new name ends the old one, and the repo is renamed back
// before the join is recorded.
func TestServeGetsANewTokenAfterARenameIsTakenBack(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		lost bool
	}{{"the answer is lost", true}, {"the record changes under the join", false}} {
		t.Run(c.name, func(t *testing.T) {
			h, s := setup(t)
			h.cfg.After = func(time.Duration) <-chan time.Time { return time.After(100 * time.Millisecond) }
			r := h.repo("app", origin("app"))
			h.start()
			h.arrives(s, r.event(), 30*time.Second)
			var once atomic.Bool
			s.set(func() {
				s.hook = func(_ http.ResponseWriter, req *http.Request, body []byte) bool {
					if req.URL.Path != "/v1/relay-tokens" || req.Method != http.MethodPost ||
						!strings.Contains(string(body), "new-name") || once.Swap(true) {
						return false
					}
					s.set(func() {
						for tok := range s.tokens {
							s.refuse[tok] = true
						}
					})
					if !c.lost {
						h.update(func(f *machine.File) error { f.Repos[0].Environment = "lab-bench"; return nil })
					}
					r.git("remote", "set-url", "origin", origin("app"))
					if c.lost {
						panic(http.ErrAbortHandler)
					}
					return false
				}
			})
			r.git("remote", "set-url", "origin", origin("new-name"))
			eventually(t, 10*time.Second, "a token is asked for the new name", once.Load)
			h.arrives(s, r.event(), 15*time.Second)
		})
	}
}

func TestServeWaitsLongerWhileDifferencesKeepComing(t *testing.T) {
	t.Parallel()
	h, s := setup(t)
	s.mode = "oidc"
	var refuse, differ atomic.Int32
	refuse.Store(2)
	differ.Store(3)
	// First plain refusals. Then a failed send, and by the next try the record's
	// team is another.
	s.hook = func(w http.ResponseWriter, _ *http.Request, body []byte) bool {
		if !strings.Contains(string(body), "ev-app") {
			return false
		}
		if refuse.Add(-1) >= 0 {
			w.WriteHeader(422)
			return true
		}
		if differ.Add(-1) < 0 {
			return false
		}
		h.update(func(f *machine.File) error {
			f.Repos[0].Team = map[string]string{"t1": "t2", "t2": "t1"}[f.Repos[0].Team]
			return nil
		})
		w.WriteHeader(500)
		return true
	}
	d := &delays{}
	h.cfg.After = d.after
	h.cfg.sleep = func(time.Duration) <-chan time.Time { return time.After(50 * time.Millisecond) }
	h.cfg.Tune = func(l *relay.Loop) { l.WorkflowChecks = nil }
	r := h.repo("app", origin("app"))
	first := r.event()
	h.start()
	h.arrives(s, first, 15*time.Second)
	h.state(r, s.url(), Delivering, 30*time.Second)
	// Some cycles, so that the delivery is seen.
	time.Sleep(time.Second)
	differ.Store(1)
	h.arrives(s, r.event(), 30*time.Second)
	want := []time.Duration{time.Second, 2 * time.Second, time.Second, 2 * time.Second, 4 * time.Second, time.Second}
	if got := d.all(); !slices.Equal(got, want) {
		t.Fatalf("delays %v", got)
	}
}

// The login is renewed after the gate was asked, and the repo is denied while
// the issuer answers.
func TestServeAsksTheGateAgainAfterALoginRenewal(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name           string
		joined, events bool
	}{{"while joining", false, true}, {"while sending", true, true}, {"while checking", true, false}} {
		t.Run(c.name, func(t *testing.T) {
			h, s := newHarness(t), newHQ(t)
			s.mode = "oidc"
			var issuer *httptest.Server
			issuer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/token" {
					h.update(func(f *machine.File) error { return f.Deny(owner + "/app") })
					_, _ = io.WriteString(w, `{"access_token":"access-1","refresh_token":"refresh-1","expires_in":3600}`)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"issuer": issuer.URL, "authorization_endpoint": issuer.URL + "/auth",
					"token_endpoint": issuer.URL + "/token", "jwks_uri": issuer.URL + "/jwks"})
			}))
			t.Cleanup(issuer.Close)
			b, _ := json.Marshal(login.Credential{Kind: "oidc", Issuer: issuer.URL, ClientID: "relay",
				Access: "access-0", Refresh: "refresh-0", Expiry: time.Now().Add(-time.Hour)})
			must(t, secret.File(h.creds).Set(context.Background(), s.url(), string(b)))
			must(t, login.Record(h.machine, s.url(), machine.Store{Kind: "file", File: h.creds}))
			h.allow(rule, s, "t1")
			r := h.repo("app", origin("app"))
			if c.joined {
				h.update(func(f *machine.File) error {
					f.Repos = []machine.Repo{{CommonDir: r.commonDir, Repo: "github.com/acme/app", Server: s.url(), On: true, Team: "t1", Account: s.url(), Move: "moved"}}
					return nil
				})
			}
			if c.events {
				r.event()
			}
			p := h.attemptCycle(s, r)
			if got := s.requests(); len(got) != 0 {
				t.Fatalf("sent after the repo was denied: %v", got)
			}
			// The login was not refused.
			if p.State != Held || len(p.Commands) != 0 {
				t.Fatalf("pair %+v", p)
			}
		})
	}
}

// One change at a time: each ends the attempt, and nothing is sent.
func TestServeGateEndsAnAttemptOnAnyChange(t *testing.T) {
	t.Parallel()
	record := func(change func(*machine.Repo)) func(*harness, *testRepo) {
		return func(h *harness, _ *testRepo) {
			h.update(func(f *machine.File) error { change(&f.Repos[0]); return nil })
		}
	}
	for _, c := range []struct {
		name   string
		change func(h *harness, r *testRepo)
	}{
		{"account", record(func(r *machine.Repo) { r.Account = "svc:other" })},
		{"environment", record(func(r *machine.Repo) { r.Environment = "lab" })},
		{"review heads", record(func(r *machine.Repo) { r.ReviewHeads = true })},
		{"record's team", record(func(r *machine.Repo) { r.Team = "t2" })},
		{"record's repo", record(func(r *machine.Repo) { r.Repo = "github.com/acme/app" })},
		{"record's path", record(func(r *machine.Repo) { r.Path = "/elsewhere" })},
		{"move", record(func(r *machine.Repo) { r.Move = "moving" })},
		{"record removed", func(h *harness, _ *testRepo) {
			h.update(func(f *machine.File) error { f.Repos = nil; return nil })
		}},
		{"store", func(h *harness, _ *testRepo) {
			h.update(func(f *machine.File) error { f.Stores = nil; return nil })
		}},
		{"rule's team", func(h *harness, _ *testRepo) {
			h.update(func(f *machine.File) error { f.Rules[0].Team = "t2"; return nil })
		}},
		{"remote's name", func(_ *harness, r *testRepo) { r.git("remote", "rename", "origin", "upstream") }},
		{"key", func(_ *harness, r *testRepo) { r.git("remote", "set-url", "origin", origin("other")) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, s := setup(t)
			r := h.repo("app", origin("app"))
			// The record names no team, so the rule's counts.
			h.record(s, r, func(rec *machine.Repo) { rec.Team = "" })
			ask := h.gateOf(s, r)
			if _, err := ask(context.Background()); err != nil {
				t.Fatal(err)
			}
			c.change(h, r)
			if key, err := ask(context.Background()); !errors.Is(err, errChanged) || key != "" {
				t.Fatalf("the gate gave %q, %v", key, err)
			}
		})
	}
}

func TestServeGateRefusesATemporaryRepoWithNoRecord(t *testing.T) {
	t.Parallel()
	h, s := setup(t)
	r := h.repo("app", origin("app"))
	var held *refusal
	_, err := look(context.Background(), h.machine, s.url(), r.commonDir, r.path, true)
	if !errors.As(err, &held) {
		t.Fatalf("err %v", err)
	}
}

// The cursor is touched only while the lock is the attempt's, and saved only if
// the gate still allows: a scan with no items sends nothing.
func TestServeTheCursorIsKeptToTheAttempt(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	common := h.unrecorded("app", "").commonDir
	dir, err := state.Open(common, "https://hq")
	must(t, err)
	scratch := filepath.Join(dir.Path(), "cursor.next")
	var refuse error
	locked := true
	cursor := observedState{dir, &observed{}, func() error { return refuse }, func() bool { return locked }}
	write(t, scratch, "theirs", 0o600)
	locked = false
	if _, _, err := cursor.Begin(); !errors.Is(err, errChanged) {
		t.Fatalf("begin: %v", err)
	}
	must(t, cursor.Abort())
	if got, _ := os.ReadFile(scratch); string(got) != "theirs" {
		t.Fatalf("scratch cursor %q", got)
	}
	locked, refuse = true, errChanged
	if err := cursor.Commit(); !errors.Is(err, errChanged) || cursor.o.committed || dir.Saved() {
		t.Fatalf("commit: %v, saved %v", err, dir.Saved())
	}
	refuse = nil
	must(t, cursor.Commit())
	if !dir.Saved() {
		t.Fatal("not saved")
	}
}

func TestServeAChangeEndsAnAttemptStillReading(t *testing.T) {
	t.Parallel()
	ends := 0
	p := &pair{kick: make(chan struct{}, 1), abort: func() { ends++ }, watched: "a"}
	p.update("new", "a")
	if ends != 0 {
		t.Fatalf("ended with nothing changed")
	}
	p.update("new", "b")
	if ends != 1 {
		t.Fatalf("%d ends", ends)
	}
}

// slowTokens gives the same token, after a wait.
type slowTokens struct{ wait time.Duration }

func (s *slowTokens) Token(context.Context) (string, error) {
	time.Sleep(s.wait)
	return "tok", nil
}

// A renewal that hangs and fails leaves the old token in use.
func TestServeAsksAgainAfterASlowTokenFetch(t *testing.T) {
	t.Parallel()
	asked := 0
	src := &slowTokens{}
	a := &askedTokens{TokenSource: src, gate: func(context.Context) (string, error) { asked++; return "k", nil }}
	for range 3 {
		_, err := a.Token(context.Background())
		must(t, err)
	}
	if asked != 1 {
		t.Fatalf("asked %d times for one token", asked)
	}
	src.wait = 2 * renewalWait
	_, err := a.Token(context.Background())
	must(t, err)
	if asked != 2 {
		t.Fatalf("asked %d times", asked)
	}
}

// The team is the one read before the join's first request.
func TestServeARuleChangedWhileJoiningRegistersNothing(t *testing.T) {
	t.Parallel()
	h, s := setup(t)
	r := h.repo("app", origin("app"))
	s.hook = func(_ http.ResponseWriter, req *http.Request, _ []byte) bool {
		if req.URL.Path == "/v1/me" {
			h.update(func(f *machine.File) error { f.Rules[0].Team = "t2"; return nil })
		}
		return false
	}
	p := h.attemptOn(s, r)
	if n := s.count("/v1/repo-registrations") + s.count("/v1/relay-tokens"); n != 0 || h.how != changed {
		t.Fatalf("%d requests, ended %d, pair %+v", n, h.how, p)
	}
}

type scanFunc func(context.Context, string, bool, func(source.Item) error) error

func (f scanFunc) Scan(ctx context.Context, cursor string, fromStart bool, fn func(source.Item) error) error {
	return f(ctx, cursor, fromStart, fn)
}

func TestServeNoCursorIsSavedForARepoDeniedDuringTheScan(t *testing.T) {
	t.Parallel()
	h, s := setup(t)
	r := h.repo("app", origin("app"))
	h.record(s, r, func(rec *machine.Repo) { rec.Repo, rec.Account = "github.com/acme/app", s.url() })
	p := h.attemptWith(s, r, func(l *relay.Loop, end func()) {
		scan, wait := l.Scanner, l.Wait
		l.Scanner = scanFunc(func(ctx context.Context, cursor string, fromStart bool, fn func(source.Item) error) error {
			err := scan.Scan(ctx, cursor, fromStart, fn)
			h.update(func(f *machine.File) error { return f.Deny(owner + "/app") })
			return err
		})
		l.Wait = func(ctx context.Context, d time.Duration) error { end(); return wait(ctx, d) }
	})
	d, err := state.Open(r.commonDir, s.url())
	must(t, err)
	if d.Saved() || p.State != Held {
		t.Fatalf("saved %v, pair %+v", d.Saved(), p)
	}
}

// A view that git did not resolve may only spell the directory another way.
func TestServeKeepsAPairWhileItsRepoCannotBeRead(t *testing.T) {
	t.Parallel()
	stopped, done := false, make(chan struct{})
	p := &pair{common: "/real", kick: make(chan struct{}, 1), done: done, cancel: func() { stopped = true; close(done) }}
	w := &worker{pairs: map[string]*pair{"https://hq": p}}
	w.apply(context.Background(), view{common: "/link"}, nil, map[string]string{"https://hq": ""})
	if stopped || w.pairs["https://hq"] != p {
		t.Fatal("the pair was replaced")
	}
}

type refreshable struct {
	slowTokens
	refreshed int
}

func (r *refreshable) Refresh(context.Context) error { r.refreshed++; return nil }

func TestServeAWrappedLoginIsStillRefreshed(t *testing.T) {
	t.Parallel()
	src := &refreshable{}
	var tokens client.TokenSource = &askedTokens{TokenSource: src}
	r, ok := tokens.(client.Refresher)
	if !ok {
		t.Fatal("no refresh")
	}
	must(t, r.Refresh(context.Background()))
	if src.refreshed != 1 {
		t.Fatalf("%d refreshes", src.refreshed)
	}
}

// The gate fails once, during a token fetch, and works when asked again.
func TestServeAGateFailureIsNotARefusedLogin(t *testing.T) {
	t.Parallel()
	s := newHQ(t)
	asked := 0
	gate := func(context.Context) (string, error) {
		if asked++; asked == 2 {
			return "", errors.New("git broke")
		}
		return "github.com/acme/app", nil
	}
	src := &refreshable{}
	common := t.TempDir()
	dir, err := state.Open(common, s.url())
	must(t, err)
	o := &observed{dir: dir, stop: func() {},
		p: &pair{w: &worker{s: &server{cfg: Config{Log: slog.New(slog.DiscardHandler)}}}}}
	c := &client.Client{BaseURL: s.url(), Tokens: &askedTokens{TokenSource: src, gate: gate}, Gate: gate}
	_, err = observedPoster{c, o}.Post(context.Background(), client.Source{}, nil)
	var failed *gateError
	if !errors.As(err, &failed) || src.refreshed != 0 || s.count("") != 0 {
		t.Fatalf("%d refreshes, %d requests, %v", src.refreshed, s.count(""), err)
	}
	if _, ok := state.NewReader(common, s.url()).LastFail(); ok || o.refused == nil {
		t.Fatalf("a failure was recorded: %v; the loop ends: %v", ok, o.refused)
	}
	// A later refusal by the server is met by a refresh again.
	_, err = c.Tokens.Token(context.Background())
	must(t, err)
	must(t, c.Tokens.(client.Refresher).Refresh(context.Background()))
	if src.refreshed != 1 {
		t.Fatalf("%d refreshes", src.refreshed)
	}
}

// used is whether the event went to s with the token.
func used(s *hq, id, token string) bool {
	return slices.ContainsFunc(s.requests(), func(q hqReq) bool { return strings.Contains(q.body, id) && q.token == token })
}

func TestServeANewAttemptReadsTheLoginAgain(t *testing.T) {
	t.Parallel()
	put := func(t *testing.T, file, account string, c login.Credential) {
		b, _ := json.Marshal(c)
		must(t, secret.File(file).Set(context.Background(), account, string(b)))
	}
	// restart changes what the running attempt was started with.
	restart := func(h *harness) {
		h.update(func(f *machine.File) error { f.Repos[0].Environment = "lab-bench"; return nil })
	}
	for _, c := range []struct {
		name, mode string
		change     func(t *testing.T, h *harness, s *hq)
	}{
		{"another store", "oidc", func(t *testing.T, h *harness, s *hq) {
			other := filepath.Join(h.cfgDir, "other.json")
			put(t, other, s.url(), login.Credential{Kind: "bearer", Token: "new-token"})
			// No login marker: only machine.json says so.
			must(t, login.Record(h.machine, s.url(), machine.Store{Kind: "file", File: other}))
		}},
		{"another repo token", "builtin", func(t *testing.T, h *harness, s *hq) {
			f, err := machine.Load(h.machine)
			must(t, err)
			put(t, h.creds, f.Repos[0].Account, login.Credential{Kind: "bearer", Token: "new-token"})
			restart(h)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, s := setup(t)
			s.mode = c.mode
			r := h.repo("app", origin("app"))
			h.start()
			h.arrives(s, r.event(), 30*time.Second)
			h.state(r, s.url(), Delivering, 30*time.Second)
			c.change(t, h, s)
			time.Sleep(time.Second)
			id := r.event()
			h.arrives(s, id, 30*time.Second)
			if !used(s, id, "new-token") {
				t.Fatalf("sent with the old login: %+v", s.requests())
			}
		})
	}
}

type postFunc func() error

func (f postFunc) Post(context.Context, client.Source, []client.Item) (client.Result, error) {
	return client.Result{}, f()
}

func TestServeRecordsWhichSendsFailed(t *testing.T) {
	t.Parallel()
	gated := &gateError{errChanged}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	late, done := context.WithDeadline(context.Background(), time.Now())
	defer done()
	for _, c := range []struct {
		name  string
		ctx   context.Context
		items int
		err   error
		want  bool
	}{
		{"transport", context.Background(), 0, &client.Error{Class: client.Retryable}, true},
		{"the send timed out", late, 0, &client.Error{Class: client.Retryable}, true},
		{"rejected", context.Background(), 0, &client.Error{Class: client.Rejected, Status: 422}, true},
		{"forbidden", context.Background(), 0, &client.Error{Class: client.Forbidden, Status: 403}, true},
		{"refused check", context.Background(), 0, &client.Error{Class: client.Unauthorized, Status: 401}, true},
		{"refused batch", context.Background(), 1, &client.Error{Class: client.Unauthorized, Status: 401}, true},
		{"gate in a token fetch", context.Background(), 0, &client.Error{Class: client.Unauthorized, Cause: gated}, false},
		{"held by the gate", context.Background(), 0, &client.Error{Class: client.Held, Cause: errChanged}, false},
		{"gate cut short", late, 0, &client.Error{Class: client.Retryable, Cause: context.DeadlineExceeded}, false},
		{"we stopped it", canceled, 0, &client.Error{Class: client.Retryable}, false},
		{"sent", context.Background(), 1, nil, false},
	} {
		common, hqURL := t.TempDir(), "https://hq.example"
		dir, err := state.Open(common, hqURL)
		must(t, err)
		p := &pair{w: &worker{s: &server{dirty: make(chan struct{}, 1)}}}
		o := &observed{p: p, dir: dir, stop: func() {}}
		_, _ = observedPoster{postFunc(func() error { return c.err }), o}.Post(c.ctx, client.Source{}, make([]client.Item, c.items))
		if _, ok := state.NewReader(common, hqURL).LastFail(); ok != c.want {
			t.Errorf("%s: recorded %v", c.name, ok)
		}
	}
}

func TestServeRecordsAFailedCheckOrHead(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, send, reason string
		code               int
	}{
		{"check forbidden", "workflowChecks", "refused access", 403},
		{"check rejected", "workflowChecks", "422", 422},
		{"check failing", "workflowChecks", "500", 500},
		{"head failing", "reviewHeads", "500", 500},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, s := setup(t)
			s.hook = func(w http.ResponseWriter, _ *http.Request, body []byte) bool {
				if !strings.Contains(string(body), c.send) {
					return false
				}
				w.WriteHeader(c.code)
				return true
			}
			h.cfg.After = (&delays{hold: true}).after
			r := h.repo("app", origin("app"))
			write(t, filepath.Join(r.commonDir, "fake", "tasks"),
				`[{"id":"t-1","recordedState":"implementing","headSha":"0123456789012345678901234567890123456789",`+
					`"fields":{"reviewRequest":"{\"v\":1,\"task\":\"t-1\",\"state\":\"implementing\"}"}}]`, 0o644)
			h.record(s, r, func(rec *machine.Repo) { rec.ReviewHeads = c.send == "reviewHeads" })
			h.start()
			eventually(t, 30*time.Second, "the failure; "+h.dump(), func() bool {
				p, _ := h.pair(r, s.url())
				return p.State != Delivering && strings.Contains(p.Reason, c.reason) && !p.LastFailure.IsZero()
			})
		})
	}
}

func TestServeRecordsAFailedJoinRequestOnly(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, state, path string
		code              int
		// before runs while the server answers path.
		before func(h *harness)
		want   bool
	}{
		{"registration rejected", Retrying, "/v1/repo-registrations", 422, nil, true},
		{"team join failing", Retrying, "/v1/join-requests", 500, nil, true},
		{"token failing", Retrying, "/v1/relay-tokens", 500, nil, true},
		{"denied part way", Held, "/v1/me", 0, func(h *harness) {
			_ = machine.Update(h.machine, func(f *machine.File) error { return f.Deny(owner + "/app") })
		}, false},
		{"the gate cannot read", Retrying, "/v1/me", 0, func(h *harness) {
			_ = os.WriteFile(h.machine, []byte("{"), 0o600)
		}, false},
		{"the store cannot be read", Retrying, "/v1/me", 0, func(h *harness) {
			_ = os.WriteFile(h.creds, []byte("{"), 0o600)
		}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, s := setup(t)
			if c.path == "/v1/join-requests" {
				s.teams = nil
			}
			if c.name == "the store cannot be read" {
				s.registered["github.com/acme/app"] = "t1"
			}
			s.hook = func(w http.ResponseWriter, req *http.Request, _ []byte) bool {
				if req.URL.Path != c.path {
					return false
				}
				if c.before != nil {
					c.before(h)
					return false
				}
				w.WriteHeader(c.code)
				return true
			}
			h.cfg.After = (&delays{hold: true}).after
			r := h.repo("app", origin("app"))
			h.start()
			server := s.url()
			if c.state == Held {
				server = ""
			}
			p := h.state(r, server, c.state, 30*time.Second)
			eventually(t, 30*time.Second, "the reason; "+h.dump(), func() bool {
				p, _ = h.pair(r, server)
				return p.Reason != "starting"
			})
			if c.state == Held {
				// The pair is gone; its failure time would be in the cursor directory.
				if _, ok := state.NewReader(r.commonDir, s.url()).LastFail(); ok {
					t.Fatal("recorded a failure")
				}
			} else if p.LastFailure.IsZero() == c.want {
				t.Fatalf("last failure: %+v", p)
			}
		})
	}
}

// steady gives git a config file that no other process writes, so that only the
// test changes what a worker watches.
func steady(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gitconfig")
	write(t, path, "", 0o600)
	t.Setenv("GIT_CONFIG_GLOBAL", path)
}

// shortRetry makes a repo that could not be read be read again soon. Such a test
// cannot run beside others.
func (h *harness) shortRetry() {
	old := evalRetry
	evalRetry = 300 * time.Millisecond
	h.t.Cleanup(func() { h.stop(); evalRetry = old })
}

// failedRuns is how many git runs the shim has failed.
func failedRuns() int {
	b, _ := os.ReadFile(filepath.Join(shimDir, "failed"))
	return strings.Count(string(b), "\n")
}

func TestServeStartsAWaitingPairOnceItsCauseIsGone(t *testing.T) {
	for _, cause := range []string{"machine.json", "git", "login"} {
		for _, recorded := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s record=%v", cause, recorded), func(t *testing.T) {
				h, s := setup(t)
				s.mode = "oidc"
				h.shimGit()
				steady(t)
				h.shortRetry()
				// No delay ever ends: only a wake starts a stopped pair.
				r := h.repo("app", origin("app"))
				var good []byte
				var refused atomic.Bool
				breakIt := func() {
					switch cause {
					case "machine.json":
						good, _ = os.ReadFile(h.machine)
						_ = os.WriteFile(h.machine, []byte("{"), 0o600)
					case "git":
						_ = os.WriteFile(filepath.Join(shimDir, "fail"), []byte(r.path+" remote\n"), 0o600)
					case "login":
						refused.Store(true)
					}
				}
				mend := func() {
					switch cause {
					case "machine.json":
						must(t, os.WriteFile(h.machine, good, 0o600))
					case "git":
						h.breakGit("fail", r, "")
					case "login":
						refused.Store(false)
						h.login(s, "new-token")
					}
				}
				t.Cleanup(func() { _ = os.Remove(filepath.Join(shimDir, "fail")) })
				// Without a record, the join is broken twice: once before the worker
				// has seen a failure and once after.
				rounds := 1
				if !recorded && cause != "login" {
					rounds = 2
				}
				var left atomic.Int32
				// stops is how often the pair had stopped when it was broken.
				broke := make(chan int, 4)
				delayed := &delays{hold: true}
				h.cfg.After = delayed.after
				s.hook = func(w http.ResponseWriter, req *http.Request, _ []byte) bool {
					if req.URL.Path == "/v1/me" && left.Add(-1) >= 0 {
						stops := len(delayed.all())
						breakIt()
						broke <- stops
					}
					if refused.Load() {
						w.WriteHeader(401)
						return true
					}
					return false
				}
				var id string
				var stops int
				if recorded {
					h.start()
					h.arrives(s, r.event(), 30*time.Second)
					h.state(r, s.url(), Delivering, 30*time.Second)
					stops = len(delayed.all())
					breakIt()
					id = r.event()
				} else {
					left.Store(int32(rounds))
					id = r.event()
					h.start()
				}
				for n := range rounds {
					if !recorded {
						select {
						case stops = <-broke:
						case <-time.After(30 * time.Second):
							t.Fatalf("round %d did not start; status %s", n, h.dump())
						}
					}
					// Mended only once the failure is seen, however slow the machine.
					eventually(t, 30*time.Second, "the pair to stop; "+h.dump(), func() bool { return len(delayed.all()) > stops })
					if cause == "git" {
						// With the pair stopped, a failed run is the worker's.
						seen := failedRuns()
						eventually(t, 30*time.Second, "the worker to see it", func() bool { return failedRuns() > seen })
					}
					if s.has(id) {
						t.Fatal("sent while broken")
					}
					mend()
				}
				// No delay ends, so this is a wake however long it takes.
				h.arrives(s, id, 30*time.Second)
			})
		}
	}
}

func TestServeRetriesAtOnceAReadThatOnlyThePairSawFail(t *testing.T) {
	h, s := setup(t)
	h.shimGit()
	steady(t)
	h.cfg.After = (&delays{hold: true}).after
	r := h.repo("app", origin("app"))
	var once sync.Once
	s.hook = func(_ http.ResponseWriter, req *http.Request, _ []byte) bool {
		if req.URL.Path == "/v1/me" {
			once.Do(func() { _ = os.WriteFile(filepath.Join(shimDir, "once"), []byte(r.path+" remote -v\n"), 0o600) })
		}
		return false
	}
	t.Cleanup(func() {
		_ = os.Remove(filepath.Join(shimDir, "once"))
		_ = os.Remove(filepath.Join(shimDir, "onced"))
	})
	id := r.event()
	h.start()
	h.arrives(s, id, 10*time.Second)
}

func TestServeWakesAPairThatCouldNotReadOnlyWhenItMayNow(t *testing.T) {
	t.Parallel()
	w := &worker{s: &server{dirty: make(chan struct{}, 1)}, kick: make(chan struct{}, 1), pairs: map[string]*pair{}}
	p := &pair{w: w, kick: make(chan struct{}, 1)}
	w.pairs["s"] = p
	woke := func(recovered bool) bool {
		w.wakeBlind(recovered)
		return p.woken()
	}
	fail := func() { p.sawRead(context.Background(), errors.New("broken")) }
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	for _, quiet := range []error{nil, &refusal{"held"}, errOld} {
		p.sawRead(context.Background(), quiet)
	}
	p.sawRead(canceled, errors.New("broken"))
	if woke(true) {
		t.Fatal("woke a pair that could read")
	}
	fail()
	if len(w.kick) != 1 {
		t.Fatal("the worker was not asked to read")
	}
	if !woke(false) || woke(false) {
		t.Fatal("want one wake")
	}
	fail()
	if woke(false) {
		t.Fatal("woke again with nothing mended")
	}
	if !woke(true) {
		t.Fatal("not woken once the repo could be read again")
	}
	o := &observed{p: p, committed: true}
	o.waiting()
	fail()
	if !woke(false) {
		t.Fatal("not woken after a clean cycle")
	}
}

func TestServeNotesAReadThatFailedAsAnAttemptStarts(t *testing.T) {
	for _, c := range []struct {
		name   string
		break_ func(h *harness, r *testRepo)
	}{
		{"machine.json", func(h *harness, _ *testRepo) { write(h.t, h.machine, "{", 0o600) }},
		{"git", func(h *harness, r *testRepo) { h.breakGit("fail", r, "/.git rev-parse") }},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, s := setup(t)
			h.shimGit()
			r := h.repo("app", origin("app"))
			c.break_(h, r)
			cfg := h.cfg
			cfg.Log = slog.New(slog.DiscardHandler)
			p := &pair{w: &worker{s: &server{cfg: cfg, dirty: make(chan struct{}, 1)}}, server: s.url(), common: r.commonDir}
			p.attempt(context.Background())
			if !p.blind {
				t.Fatalf("not noted: %+v", p.st)
			}
		})
	}
}

func TestServeAJoinFailureIsTheServersOnlyAtARequest(t *testing.T) {
	t.Parallel()
	if !serverFailed(&join.StepError{Step: "service token", Err: errors.New("HQ answered 500")}) {
		t.Error("a failed request is not the server's")
	}
	// The token was minted and could not be saved here.
	if serverFailed(errors.New("store service token: read-only file system")) {
		t.Error("a local fault is the server's")
	}
}

type sendFunc func(context.Context, client.Source, []client.Item) (client.Result, error)

func (f sendFunc) Post(ctx context.Context, src client.Source, items []client.Item) (client.Result, error) {
	return f(ctx, src, items)
}

// expiring is a context whose time runs out when the test says, so that a busy
// machine cannot end it before the send is where it is to hang.
type expiring struct {
	context.Context
	done chan struct{}
	once sync.Once
}

func (e *expiring) expire()               { e.once.Do(func() { close(e.done) }) }
func (e *expiring) Done() <-chan struct{} { return e.done }
func (e *expiring) Err() error {
	select {
	case <-e.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

// fetching runs a function as a token fetch starts, after the gate.
type fetching struct {
	client.TokenSource
	began func()
}

func (f fetching) Token(ctx context.Context) (string, error) {
	f.began()
	return f.TokenSource.Token(ctx)
}

func (f fetching) Refresh(ctx context.Context) error {
	return f.TokenSource.(client.Refresher).Refresh(ctx)
}

// Each way a send can fail, through a real attempt: what the pair shows, whether
// the failure is recorded and whether the loop ends.
func TestServeShowsEachWayASendFails(t *testing.T) {
	t.Parallel()
	const check, batch = false, true
	type row struct {
		name   string
		events bool
		// answer serves /v1/events.
		answer func(w http.ResponseWriter, r *http.Request, end func())
		// issuer, if set, makes the login one that is due: "hangs", "gone", or
		// "held" for a renewal another process holds.
		issuer string
		// timesOut ends a check send's time where it hangs; late ends it
		// before the send starts.
		timesOut, late bool
		before         func(h *harness, r *testRepo) // runs just before the send
		state          string
		failed         bool
		ends           bool
	}
	code := func(n int) func(http.ResponseWriter, *http.Request, func()) {
		return func(w http.ResponseWriter, _ *http.Request, _ func()) { w.WriteHeader(n) }
	}
	hang := func(_ http.ResponseWriter, r *http.Request, _ func()) { <-r.Context().Done() }
	cancelled := func(_ http.ResponseWriter, r *http.Request, end func()) { end(); <-r.Context().Done() }
	broken := func(http.ResponseWriter, *http.Request, func()) { panic(http.ErrAbortHandler) }
	deny := func(h *harness, _ *testRepo) { h.update(func(f *machine.File) error { return f.Deny(owner + "/app") }) }
	damage := func(h *harness, _ *testRepo) { write(h.t, h.machine, "{", 0o600) }
	unreadable := func(h *harness, _ *testRepo) { write(h.t, h.creds, "{", 0o600) }
	var rows []row
	for _, events := range []bool{check, batch} {
		for _, r := range []row{
			{name: "refused", answer: code(401), state: SignInRequired, failed: true, ends: true},
			{name: "forbidden", answer: code(403), state: Retrying, failed: true, ends: true},
			// A batch is retried; a rejected one stops the loop.
			{name: "rejected", answer: code(422), state: Retrying, failed: true, ends: events},
			{name: "server error", answer: code(500), state: Retrying, failed: true},
			{name: "transport error", answer: broken, state: Retrying, failed: true},
			{name: "cancelled by the pair", answer: cancelled, ends: true},
			{name: "issuer unreachable", issuer: "gone", state: Retrying, failed: true, ends: true},
			{name: "held by the gate", before: deny, state: Held, ends: true},
			{name: "the gate cannot read", before: damage, state: Retrying, ends: true},
			{name: "the store cannot be read", before: unreadable, state: Retrying, failed: true, ends: true},
		} {
			r.events = events
			rows = append(rows, r)
		}
	}
	// Only a check or head send has a limit of its own.
	rows = append(rows,
		row{name: "timed out at the server", answer: hang, timesOut: true, state: Retrying, failed: true},
		row{name: "timed out in a renewal another process holds", issuer: "held", timesOut: true, state: Retrying, failed: true},
		row{name: "timed out at an issuer that hangs", issuer: "hangs", timesOut: true, state: Retrying, failed: true},
		row{name: "timed out in the gate", late: true, state: Retrying},
		row{name: "gave up waiting for a renewal", events: batch, issuer: "held", state: Retrying, failed: true, ends: true},
	)
	for _, c := range rows {
		kind := "check"
		if c.events {
			kind = "batch"
		}
		t.Run(kind+" "+c.name, func(t *testing.T) {
			h, s := setup(t)
			r := h.repo("app", origin("app"))
			h.record(s, r, func(rec *machine.Repo) { rec.Account = s.url() })
			if c.events {
				r.event()
			}
			// out ends the time of the check send under way.
			var out atomic.Pointer[expiring]
			runOut := func() {
				if e := out.Load(); e != nil {
					e.expire()
				}
			}
			if c.issuer != "" {
				quit := make(chan struct{})
				issuer := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
					runOut()
					select {
					case <-req.Context().Done():
					case <-quit:
					}
				}))
				t.Cleanup(issuer.Close)
				t.Cleanup(func() { close(quit) })
				if c.issuer == "gone" {
					issuer.Close()
				}
				b, _ := json.Marshal(login.Credential{Kind: "oidc", Issuer: issuer.URL, ClientID: "relay",
					Access: "access-0", Refresh: "refresh-0", Expiry: time.Now().Add(-time.Hour)})
				must(t, secret.File(h.creds).Set(context.Background(), s.url(), string(b)))
			}
			if c.issuer == "held" {
				release, err := secret.RenewLock(context.Background(), secret.File(h.creds), s.url())
				must(t, err)
				t.Cleanup(release)
				if c.events {
					h.lockWait = 500 * time.Millisecond
				}
			}
			var end func()
			if c.answer != nil {
				s.hook = func(w http.ResponseWriter, req *http.Request, _ []byte) bool {
					if req.URL.Path != "/v1/events" {
						return false
					}
					if c.timesOut {
						runOut()
					}
					c.answer(w, req, end)
					return true
				}
			}
			wentOn := false
			p := h.attemptWith(s, r, func(l *relay.Loop, cancel func()) {
				end = cancel
				send, wait := l.Poster, l.Wait
				if c.timesOut && c.issuer == "held" {
					// No request says the wait for the lock has begun: a moment
					// after the fetch starts, which the gate is no part of.
					tokens := send.(observedPoster).Poster.(*client.Client).Tokens.(*askedTokens)
					tokens.TokenSource = fetching{tokens.TokenSource, func() { time.AfterFunc(200*time.Millisecond, runOut) }}
				}
				l.Poster = sendFunc(func(ctx context.Context, src client.Source, items []client.Item) (client.Result, error) {
					if c.before != nil {
						c.before(h, r)
					}
					if (c.timesOut || c.late) && len(items) == 0 {
						e := &expiring{Context: ctx, done: make(chan struct{})}
						if c.late {
							e.expire()
						}
						out.Store(e)
						ctx = e
					}
					return send.Post(ctx, src, items)
				})
				l.Wait = func(ctx context.Context, d time.Duration) error {
					if ctx.Err() == nil { // the loop goes on: that is enough
						wentOn = true
						cancel()
					}
					return wait(ctx, d)
				}
			})
			_, failed := state.NewReader(r.commonDir, s.url()).LastFail()
			if p.State != c.state || failed != c.failed || wentOn == c.ends {
				t.Fatalf("state %q (%s), failure recorded %v, loop ended %v", p.State, p.Reason, failed, !wentOn)
			}
			if (p.State == SignInRequired) != (len(p.Commands) == 1) {
				t.Fatalf("commands %v", p.Commands)
			}
		})
	}
}

// oidcLogin saves a developer login whose access token is good for an hour. Its
// issuer is never asked.
func (h *harness) oidcLogin(s *hq, access string) {
	h.t.Helper()
	b, _ := json.Marshal(login.Credential{Kind: "oidc", Issuer: "http://127.0.0.1:1", ClientID: "relay",
		Access: access, Refresh: "refresh-of-" + access, Expiry: time.Now().Add(time.Hour)})
	must(h.t, secret.File(h.creds).Set(context.Background(), s.url(), string(b)))
}

// The pairs of a server share one login. One that waits for approval, or is
// refused access, and tries again leaves it to the others.
func TestServeAWaitingPairLeavesTheSharedLogin(t *testing.T) {
	t.Parallel()
	h, s := setup(t)
	s.mode = "oidc"
	var asked, refused atomic.Int32
	s.hook = func(w http.ResponseWriter, req *http.Request, body []byte) bool {
		if strings.Contains(string(body), "ev-shut") {
			refused.Add(1)
			w.WriteHeader(403)
			return true
		}
		if req.URL.Path != "/v1/me" || req.URL.Query().Get("repo") != owner+"/waits" {
			return false
		}
		asked.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"subject": "dev", "mode": "oidc", "scopes": []string{"rig.read"},
			"teams": []string{"t1"}, "repo": map[string]any{"state": "pending", "pendingTeam": "t1"}})
		return true
	}
	h.cfg.After = func(time.Duration) <-chan time.Time { return time.After(100 * time.Millisecond) }
	app, waits := h.repo("app", origin("app")), h.repo("waits", origin("waits"))
	h.start()
	h.arrives(s, app.event(), 30*time.Second)
	h.state(app, s.url(), Delivering, 30*time.Second)
	h.state(waits, s.url(), ApprovalRequired, 30*time.Second)
	shut := h.repo("shut", origin("shut"))
	shut.event()
	eventually(t, 30*time.Second, "a refused batch", func() bool { return refused.Load() > 0 })
	good, err := os.ReadFile(h.creds)
	must(t, err)
	write(t, h.creds, "{", 0o600) // the store cannot be read
	time.Sleep(3 * time.Second)   // several retries of the other two
	id := app.event()
	h.arrives(s, id, 30*time.Second)
	if p, _ := h.pair(app, s.url()); p.State != Delivering {
		t.Fatalf("pair %+v", p)
	}
	// The other one tried again meanwhile, and does so once the store is mended.
	before := asked.Load()
	write(t, h.creds, string(good), 0o600)
	eventually(t, 30*time.Second, "another try of the waiting pair", func() bool { return asked.Load() > before })
}

// An issuer that fails for a while refuses nothing: the login a pair renewed in
// memory, over a damaged store file, stays.
func TestServeAFailedRenewalLeavesTheSharedLogin(t *testing.T) {
	t.Parallel()
	h, s := setup(t)
	s.mode = "oidc"
	var down atomic.Bool
	var issued, failed atomic.Int32
	var issuer *httptest.Server
	issuer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" && down.Load() {
			failed.Add(1)
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(429)
			_, _ = io.WriteString(w, "<html>slow down</html>")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/token" {
			n := issued.Add(1)
			// Too short to be used twice, so every request renews.
			_, _ = fmt.Fprintf(w, `{"access_token":"access-%d","refresh_token":"refresh-%d","expires_in":10}`, n, n)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"issuer": issuer.URL, "authorization_endpoint": issuer.URL + "/auth",
			"token_endpoint": issuer.URL + "/token", "jwks_uri": issuer.URL + "/jwks"})
	}))
	t.Cleanup(issuer.Close)
	b, _ := json.Marshal(login.Credential{Kind: "oidc", Issuer: issuer.URL, ClientID: "relay",
		Access: "access-0", Refresh: "refresh-0", Expiry: time.Now().Add(-time.Hour)})
	must(t, secret.File(h.creds).Set(context.Background(), s.url(), string(b)))
	h.cfg.After = func(time.Duration) <-chan time.Time { return time.After(100 * time.Millisecond) }
	app, idle := h.repo("app", origin("app")), h.repo("idle", origin("idle"))
	h.start()
	h.arrives(s, app.event(), 30*time.Second)
	h.arrives(s, idle.event(), 30*time.Second)
	write(t, h.creds, "{", 0o600) // the store cannot be read or written
	h.arrives(s, app.event(), 30*time.Second)
	down.Store(true)
	during := app.event()
	h.state(app, s.url(), Retrying, 30*time.Second)
	if failed.Load() == 0 {
		t.Fatal("no renewal failed")
	}
	down.Store(false)
	h.arrives(s, during, 30*time.Second)
	h.arrives(s, idle.event(), 30*time.Second)
}

func TestServeALogoutTakesEffect(t *testing.T) {
	t.Parallel()
	h, s := setup(t)
	s.mode = "oidc"
	h.oidcLogin(s, "access-1")
	r := h.repo("app", origin("app"))
	h.start()
	h.arrives(s, r.event(), 30*time.Second)
	h.state(r, s.url(), Delivering, 30*time.Second)
	must(t, secret.File(h.creds).Delete(context.Background(), s.url()))
	must(t, login.Touch(h.machine))
	time.Sleep(time.Second) // the marker is seen
	id := r.event()
	h.state(r, s.url(), SignInRequired, 30*time.Second)
	if s.has(id) {
		t.Fatal("sent after the logout")
	}
}

// Another process renews the login, and the server refuses the token before it.
func TestServeARenewalByAnotherProcessTakesEffect(t *testing.T) {
	t.Parallel()
	h, s := setup(t)
	s.mode = "oidc"
	h.oidcLogin(s, "access-1")
	r := h.repo("app", origin("app"))
	h.start()
	h.arrives(s, r.event(), 30*time.Second)
	h.oidcLogin(s, "access-2")
	s.set(func() { s.refuse["access-1"] = true })
	id := r.event()
	h.arrives(s, id, 30*time.Second)
	if !used(s, id, "access-2") {
		t.Fatalf("sent with the old login: %+v", s.requests())
	}
}

// Every cause of an Unauthorized send, on one side or the other: only a new
// sign-in repairs it, or the pair tries again and says why.
func TestServeAsksForASignInOnlyWhenOneHelps(t *testing.T) {
	t.Parallel()
	refusing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(401) }))
	t.Cleanup(refusing.Close)
	send := func(tokens client.TokenSource) error {
		c := &client.Client{BaseURL: refusing.URL, Tokens: tokens}
		_, err := c.Post(context.Background(), client.Source{}, nil)
		return err
	}
	// stored sends with the login of a file store that holds value.
	stored := func(value string, mode os.FileMode) func(*testing.T) error {
		return func(t *testing.T) error {
			file := filepath.Join(t.TempDir(), "private", "creds.json")
			write(t, file, value, mode)
			must(t, os.Chmod(file, mode))
			src := &login.Sources{Store: func(string) (secret.Store, error) { return secret.File(file), nil }}
			return send(src.Source(refusing.URL, "a"))
		}
	}
	recorded := func(machineJSON string) func(*testing.T) error {
		return func(t *testing.T) error {
			path := filepath.Join(t.TempDir(), "machine.json")
			write(t, path, machineJSON, 0o600)
			src := &login.Sources{Store: login.MachineStores(path)}
			return send(src.Source(refusing.URL, "a"))
		}
	}
	// noToken and afterRefusal are the errors the client makes of a cause.
	noToken := func(cause error) func(*testing.T) error {
		return func(*testing.T) error {
			return &client.Error{Class: client.Unauthorized, Detail: "no token available", Cause: cause}
		}
	}
	afterRefusal := func(cause error) func(*testing.T) error {
		return func(*testing.T) error {
			return &client.Error{Class: client.Unauthorized, Status: 401, Detail: "token refresh failed", Cause: cause}
		}
	}
	wrapped := func(err error) error { return fmt.Errorf("oidcdev: %w", err) }
	for _, c := range []struct {
		name  string
		err   func(*testing.T) error
		state string
	}{
		{"a 401 with nothing to renew", func(*testing.T) error { return send(login.Static("t")) }, SignInRequired},
		{"a 401 for a pasted token", stored(`{"a":"{\"kind\":\"bearer\",\"token\":\"t\"}"}`, 0o600), SignInRequired},
		{"no stored login", stored(`{}`, 0o600), SignInRequired},
		{"no store recorded", recorded(`{"v":1}`), SignInRequired},
		{"an unreadable credential", stored(`{"a":"nonsense"}`, 0o600), SignInRequired},
		{"an unknown credential", stored(`{"a":"{\"kind\":\"other\"}"}`, 0o600), SignInRequired},
		{"no refresh token", noToken(wrapped(oidcdev.ErrNoRefreshToken)), SignInRequired},
		{"a rejected refresh", afterRefusal(wrapped(oidcdev.ErrRefreshRejected)), SignInRequired},
		{"a replaced login", noToken(wrapped(oidcdev.ErrLoginReplaced)), SignInRequired},

		{"a damaged store file", stored(`{`, 0o600), Retrying},
		{"a store file others can read", stored(`{}`, 0o644), Retrying},
		{"a damaged machine.json", recorded(`{`), Retrying},
		{"an unknown store", recorded(fmt.Sprintf(`{"v":1,"stores":{%q:{"kind":"other"}}}`, refusing.URL)), Retrying},
		{"a locked keychain", noToken(errors.New("secret: keychain get: exit status 36")), Retrying},
		{"a store not read after a 401", afterRefusal(errors.New("oidcdev: read saved login: permission denied")), Retrying},
		{"a renewal not saved", afterRefusal(errors.New("oidcdev: persist refreshed tokens: disk full")), Retrying},
		{"an issuer that refuses otherwise", noToken(errors.New("oidcdev: refresh failed: invalid_client")), Retrying},
		{"an issuer unreachable", noToken(wrapped(oidcdev.ErrIssuerUnreachable)), Retrying},
		{"an issuer unreachable after a 401", afterRefusal(wrapped(oidcdev.ErrIssuerUnreachable)), Retrying},
		{"a renewal not done in time", noToken(wrapped(context.DeadlineExceeded)), Retrying},
		{"a cancelled fetch", noToken(wrapped(context.Canceled)), Retrying},
		{"a retired source", noToken(oidcdev.ErrRetired), Retrying},
		// The fetch failed and the refresh then found a pasted token: no 401.
		{"a pasted token not read at first", noToken(errors.New("a stored token cannot be refreshed")), Retrying},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := c.err(t)
			var ce *client.Error
			if !errors.As(err, &ce) || ce.Class != client.Unauthorized {
				t.Fatalf("not an unauthorized send: %v", err)
			}
			p := &pair{server: refusing.URL, w: &worker{s: &server{sources: &login.Sources{},
				cfg: Config{Log: slog.New(slog.DiscardHandler)}}}}
			p.stopped(context.Background(), err, refusing.URL, "/repo")
			st := p.status()
			if st.State != c.state || (st.State == SignInRequired) != (len(st.Commands) == 1) || st.Reason == "" {
				t.Fatalf("state %q (%s), commands %v", st.State, st.Reason, st.Commands)
			}
		})
	}
}

// The store changes and only machine.json says so: a join for the new name must
// read it, not use the source of the old one.
func TestServeAJoinUsesTheStoreNowRecorded(t *testing.T) {
	t.Parallel()
	h, s := setup(t)
	r := h.repo("app", origin("app"))
	h.start()
	h.arrives(s, r.event(), 30*time.Second)
	h.state(r, s.url(), Delivering, 30*time.Second)
	other := filepath.Join(h.cfgDir, "other.json")
	b, _ := json.Marshal(login.Credential{Kind: "bearer", Token: "new-token"})
	must(t, secret.File(other).Set(context.Background(), s.url(), string(b)))
	must(t, login.Record(h.machine, s.url(), machine.Store{Kind: "file", File: other}))
	time.Sleep(time.Second) // no join, so the new store is not yet used
	r.git("remote", "set-url", "origin", origin("new-name"))
	h.arrives(s, r.event(), 20*time.Second)
	named := 0
	for _, q := range s.requests() {
		uri, _ := url.QueryUnescape(q.uri)
		if uri == "/v1/events" || !strings.Contains(uri+q.body, owner+"/new-name") {
			continue
		}
		named++
		if q.token != "new-token" {
			t.Fatalf("%s %s with %q", q.method, q.uri, q.token)
		}
	}
	// Who am I, the registration and the token.
	if named < 3 {
		t.Fatalf("%d requests of a join: %+v", named, s.requests())
	}
}

// copyRepo is cp -R of r: the copy has r's clone id and cursor. Call it while
// nothing runs, and record the copy for the relay to find it.
func (h *harness) copyRepo(r *testRepo, name, origin string) *testRepo {
	h.t.Helper()
	dir := filepath.Join(filepath.Dir(r.path), name)
	if out, err := exec.Command("cp", "-R", r.path, dir).CombinedOutput(); err != nil {
		h.t.Fatalf("cp: %v %s", err, out)
	}
	c := &testRepo{t: h.t, name: name, path: dir, commonDir: filepath.Join(dir, ".git"), n: r.n + 100}
	c.git("remote", "set-url", "origin", origin)
	return c
}

func (h *harness) cloneID(r *testRepo, s *hq) string {
	h.t.Helper()
	d, err := state.Open(r.commonDir, s.url())
	must(h.t, err)
	id, err := d.CloneID()
	must(h.t, err)
	return id
}

func (h *harness) account(r *testRepo, s *hq) string {
	h.t.Helper()
	f, err := machine.Load(h.machine)
	must(h.t, err)
	rec, _ := recordOf(f, r.commonDir, s.url())
	return rec.Account
}

func (h *harness) entry(account string) string {
	h.t.Helper()
	v, err := secret.File(h.creds).Get(context.Background(), account)
	must(h.t, err)
	return v
}

// ended is how many tokens s has ended.
func (s *hq) ended() (n int) {
	s.set(func() { n = len(s.refuse) })
	return n
}

func (s *hq) mints() (n int) {
	s.set(func() { n = s.minted })
	return n
}

// bothArrive sends an event from each repo and waits for them.
func (h *harness) bothArrive(s *hq, a, b *testRepo) {
	h.t.Helper()
	x, y := a.event(), b.event()
	h.arrives(s, x, 15*time.Second)
	h.arrives(s, y, 15*time.Second)
}

// original is a repo that has delivered, on a harness that is then stopped.
func original(t *testing.T) (*harness, *hq, *testRepo) {
	t.Helper()
	h, s := setup(t)
	app := h.repo("app", origin("app"))
	h.start()
	h.arrives(s, app.event(), 30*time.Second)
	h.stop()
	return h, s, app
}

// A moved clone is held until new-id, which gives it an id of its own.
func TestServeAMovedCloneKeepsItsCloneID(t *testing.T) {
	t.Parallel()
	h, s, app := original(t)
	id, entry := h.cloneID(app, s), h.entry("svc:"+h.cloneID(app, s)+"@"+s.url())
	dir := filepath.Join(filepath.Dir(app.path), "moved")
	must(t, os.Rename(app.path, dir))
	moved := &testRepo{t: t, name: "moved", path: dir, commonDir: filepath.Join(dir, ".git"), n: 100}
	moved.record(h.home)
	h.start()
	queued := moved.event()
	h.state(moved, s.url(), Held, 30*time.Second)
	h.stop()
	must(t, h.newID(moved))
	h.start()
	h.arrives(s, queued, 30*time.Second)
	got := h.cloneID(moved, s)
	if got == id || h.account(moved, s) != "svc:"+got+"@"+s.url() || h.entry("svc:"+id+"@"+s.url()) != entry {
		t.Fatalf("id %q then %q, account %q", id, got, h.account(moved, s))
	}
	if n := s.ended(); n != 0 || s.mints() != 2 {
		t.Fatalf("%d tokens ended, %d asked for", n, s.mints())
	}
}

func TestServeKeepsTheEntryOfAnOldRelayToken(t *testing.T) {
	t.Parallel()
	h, s := setup(t)
	app := h.repo("app", origin("app"))
	id := h.cloneID(app, s)
	account := "svc:" + id + "@" + s.url()
	b, _ := json.Marshal(login.Credential{Kind: "bearer", Token: "old-relay-token", ID: "id-0", Repo: "github.com/acme/app"})
	must(t, secret.File(h.creds).Set(context.Background(), account, string(b)))
	// Neither a second path to this folder nor a folder whose id cannot be read
	// is a copy.
	link := filepath.Join(filepath.Dir(app.path), "link")
	must(t, os.Symlink(app.path, link))
	broken := filepath.Join(filepath.Dir(app.path), "broken", ".git")
	must(t, os.MkdirAll(filepath.Join(broken, "rig-relay", "clone-id"), 0o700))
	h.update(func(f *machine.File) error {
		for _, dir := range []string{filepath.Join(link, ".git"), broken} {
			f.Repos = append(f.Repos, machine.Repo{CommonDir: dir, Server: "https://nothing.example", On: true, Team: "t1", Move: "moved"})
		}
		return nil
	})
	h.start()
	h.arrives(s, app.event(), 30*time.Second)
	if s.mints() != 0 || h.cloneID(app, s) != id || h.account(app, s) != account || h.entry(account) != string(b) {
		t.Fatalf("%d tokens asked for, id %q then %q, entry %s", s.mints(), id, h.cloneID(app, s), h.entry(account))
	}
}

// storeFlags is what a printed command says of the harness's login store.
func (h *harness) storeFlags() string { return " --store file --store-file '" + h.creds + "'" }

func TestServeLoginCommandNamesNoDefaultStore(t *testing.T) { // AC2
	t.Parallel()
	config := filepath.Join(t.TempDir(), "config.json")
	keychain := machine.Store{Kind: "keychain"}
	if got := StoreFlags(config, keychain); got != "" {
		t.Errorf("the keychain with no config: %q", got)
	}
	write(t, config, `{"store":"file","storeFile":"/elsewhere/c.json"}`, 0o600)
	if got := StoreFlags(config, keychain); got != " --store keychain" {
		t.Errorf("the keychain over a file in the config: %q", got)
	}
	if got := StoreFlags(config, machine.Store{Kind: "file", File: "/elsewhere/c.json"}); got != "" {
		t.Errorf("the file of the config: %q", got)
	}
}

// oldToken stores what an older install left for r: a repo token for the repo
// key, which the entry does not name.
func (h *harness) oldToken(s *hq, r *testRepo, key string) (account string) {
	h.t.Helper()
	account = "svc:" + h.cloneID(r, s) + "@" + s.url()
	b, _ := json.Marshal(login.Credential{Kind: "bearer", Token: "old-token", ID: "id-0"})
	must(h.t, secret.File(h.creds).Set(context.Background(), account, string(b)))
	s.set(func() { s.tokens["old-token"] = key })
	return account
}

// The contract's first join: with no record, or one that names no repo, a token
// that names none is not used.
func TestServeLoginFirstJoinAsksForItsOwnToken(t *testing.T) { // AC3, AC4
	t.Parallel()
	for _, c := range []struct {
		name, origin, tokenFor string
		record                 bool // one that names no repo
	}{
		{"the origin changed since", "new-name", "github.com/acme/app", false},
		{"the same origin", "app", "github.com/acme/app", false},
		{"a record that names no repo", "new-name", "github.com/acme/app", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, s := setup(t)
			r := h.repo("app", origin(c.origin))
			account := h.oldToken(s, r, c.tokenFor)
			if c.record {
				h.update(func(f *machine.File) error {
					f.Repos = []machine.Repo{{CommonDir: r.commonDir, Server: s.url(), On: true, Team: "t1", Account: account, Move: "moved"}}
					return nil
				})
			}
			h.start()
			id := r.event()
			h.arrives(s, id, 30*time.Second)
			s.mu.Lock()
			repo, mints := s.repoOf[id], s.minted
			s.mu.Unlock()
			if repo != "github.com/acme/"+c.origin || mints != 1 {
				t.Fatalf("under %q after %d token requests", repo, mints)
			}
			h.stop()
			h.start()
			h.arrives(s, r.event(), 30*time.Second)
			if n := s.mints(); n != 1 {
				t.Fatalf("a restart asked for a token: %d", n)
			}
		})
	}
}

func TestServeLoginAJoinIsRecordedOnceTheFileIsMended(t *testing.T) { // AC6, f-5cwg
	t.Parallel()
	h, s := setup(t)
	s.mode = "oidc"
	s.registered["github.com/acme/app"] = "t1"
	h.cfg.After = (&delays{hold: true}).after
	r := h.repo("app", origin("app"))
	var damaged sync.Once
	var whole []byte
	mend := make(chan struct{})
	s.hook = func(_ http.ResponseWriter, req *http.Request, _ []byte) bool {
		if req.URL.Path == "/v1/me" {
			damaged.Do(func() {
				whole, _ = os.ReadFile(h.machine)
				_ = os.WriteFile(h.machine, []byte("{"), 0o600)
				close(mend)
			})
		}
		return false
	}
	h.start()
	id := r.event()
	<-mend
	time.Sleep(2 * time.Second)
	write(t, h.machine, string(whole), 0o600)
	h.arrives(s, id, 5*time.Second)
}

func TestServeLoginAPairStaysInTheStatusWhileGitFails(t *testing.T) { // AC7, f-mfxk
	h, s := setup(t)
	h.shimGit()
	h.shortRetry()
	other := newHQ(t)
	other.set(func() {
		other.hook = func(w http.ResponseWriter, _ *http.Request, _ []byte) bool {
			w.WriteHeader(503)
			return true
		}
	})
	h.login(other, "dev-token")
	h.allow(owner+"/*", other, "t1")
	r := h.repo("app", origin("app"))
	h.start()
	h.arrives(s, r.event(), 30*time.Second)
	h.state(r, other.url(), Retrying, 30*time.Second)
	both := func(when string) {
		t.Helper()
		for _, server := range []string{s.url(), other.url()} {
			if _, ok := h.pair(r, server); !ok {
				t.Fatalf("%s: no pair for %s; status %s", when, server, h.dump())
			}
		}
	}
	broken := func() {
		t.Helper()
		eventually(t, 10*time.Second, "git is seen to fail", func() bool {
			p, _ := h.pair(r, s.url())
			return p.State == Retrying
		})
		time.Sleep(time.Second)
	}
	h.breakGit("fail", r, " remote")
	h.update(func(f *machine.File) error { return f.Deny("github.com/elsewhere/x") })
	broken()
	both("running")
	h.stop()
	h.start()
	time.Sleep(2 * time.Second)
	both("after a restart")
}

func TestServeLoginAFailedCheckDoesNotStayShown(t *testing.T) { // AC8, f-3bsp
	t.Parallel()
	h, s := setup(t)
	// The loops run on a clock 15 times as fast: a minute is 4 s.
	const speed = 15
	base := time.Now()
	h.cfg.Tune = func(l *relay.Loop) {
		l.Clock = func() (time.Time, time.Duration) {
			d := time.Since(base) * speed
			return base.Add(d).Round(0), d
		}
	}
	r := h.repo("app", origin("app"))
	failed := make(chan struct{})
	var once sync.Once
	s.hook = func(w http.ResponseWriter, _ *http.Request, body []byte) (refused bool) {
		if strings.Contains(string(body), "workflowChecks") {
			once.Do(func() {
				// From here the repo has no open check and no new event.
				write(t, filepath.Join(r.commonDir, "fake", "next"), `{"items":[]}`, 0o644)
				write(t, filepath.Join(r.commonDir, "refs", "rig", "tasks", "done"), "x", 0o644)
				w.WriteHeader(500)
				refused = true
				close(failed)
			})
		}
		return refused
	}
	h.start()
	<-failed
	h.state(r, s.url(), Retrying, 30*time.Second)
	p := h.state(r, s.url(), Delivering, 60*time.Second/speed)
	if p.LastFailure.IsZero() {
		t.Error("the failure is forgotten")
	}
}

// The gate reads its own repo only: what the record of another names cannot
// hold it up.
func TestServeLoginAnOtherReposFolderIsNotRead(t *testing.T) { // off rule, gate
	t.Parallel()
	h, s := setup(t)
	s.mode = "oidc"
	odd := t.TempDir()
	if out, err := exec.Command("mkfifo", filepath.Join(odd, ".git")).CombinedOutput(); err != nil {
		t.Skipf("mkfifo: %v %s", err, out)
	}
	// Lets a reader that hangs go, so that the test ends.
	t.Cleanup(func() {
		if f, err := os.OpenFile(filepath.Join(odd, ".git"), os.O_RDWR, 0); err == nil {
			time.Sleep(100 * time.Millisecond)
			_ = f.Close()
		}
	})
	h.update(func(f *machine.File) error {
		f.Repos = []machine.Repo{{CommonDir: filepath.Join(odd, "gone.git"), Path: odd, Repo: "github.com/acme/odd", Server: s.url(), Move: "moved"}}
		return nil
	})
	r := h.repo("app", origin("app"))
	h.start()
	h.arrives(s, r.event(), 5*time.Second)
}

func TestServeLoginADeviceLoginIsShownAfterALogout(t *testing.T) { // f-amqx (3)
	t.Parallel()
	h, s := setup(t)
	s.mode = "oidc" // the developer login sends
	b, err := json.Marshal(login.Credential{Kind: "oidc", Issuer: "https://issuer.invalid", ClientID: "relay",
		Access: "access-1", Refresh: "refresh-1", Expiry: time.Now().Add(time.Hour)})
	must(t, err)
	must(t, secret.File(h.creds).Set(context.Background(), s.url(), string(b)))
	r := h.repo("app", origin("app"))
	h.start()
	h.arrives(s, r.event(), 30*time.Second)
	h.state(r, s.url(), Delivering, 30*time.Second)
	must(t, secret.File(h.creds).Delete(context.Background(), s.url()))
	s.set(func() { s.refuse["access-1"] = true })
	r.event()
	p := h.state(r, s.url(), SignInRequired, 30*time.Second)
	if len(p.Commands) != 1 || !strings.Contains(p.Commands[0], "--device --issuer 'https://issuer.invalid' --client-id 'relay'") {
		t.Fatalf("commands %q", p.Commands)
	}
}
