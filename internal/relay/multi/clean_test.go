package multi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/relay/login"
	"github.com/AindriuB/rig-hq/internal/relay/machine"
	"github.com/AindriuB/rig-hq/internal/relay/secret"
	"github.com/AindriuB/rig-hq/internal/relay/state"
)

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// capture sends the service's log and rig's stderr to one buffer.
func (h *harness) capture() *lockedBuffer {
	b := &lockedBuffer{}
	h.cfg.Log = slog.New(slog.NewTextHandler(b, nil))
	h.cfg.Stderr = b
	return b
}

// The password of badURL, in the pieces an error could show.
var badPieces = []string{"hunter", "ss-word", "bob:"}

const badURL = "https://bob:hunter/ss-word@github.com/acme/app"

func noPassword(t *testing.T, where, text string) {
	t.Helper()
	for _, p := range badPieces {
		if strings.Contains(text, p) {
			t.Fatalf("%s holds %q: %s", where, p, text)
		}
	}
}

func TestMachineCmdNoPasswordFromARuleEditedByHand(t *testing.T) {
	t.Parallel()
	for name, edit := range map[string]func(*machine.File){
		"server": func(f *machine.File) {
			f.Rules = append(f.Rules, machine.Rule{Action: "allow", Match: rule, Server: badURL, Team: "t1"})
		},
		"match": func(f *machine.File) {
			f.Rules = append(f.Rules, machine.Rule{Action: "allow", Match: badURL, Server: "https://hq.example", Team: "t1"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h, s := setup(t)
			logs := h.capture()
			r := h.repo("app", origin("app"))
			h.start()
			h.arrives(s, r.event(), 10*time.Second)
			// By hand: rig-relay refuses to write such a rule itself.
			f, err := machine.Load(h.machine)
			must(t, err)
			edit(&f)
			b, err := json.Marshal(f)
			must(t, err)
			write(t, h.machine, string(b), 0o600)
			r.event()
			t.Cleanup(func() {
				if t.Failed() {
					t.Log(h.dump(), logs.String())
				}
			})
			eventually(t, 10*time.Second, "the bad rule is reported", func() bool {
				d := h.dump()
				return strings.Contains(d, "https://github.com/acme/app") || strings.Contains(d, "hunter")
			})
			time.Sleep(time.Second)
			noPassword(t, "status.json", h.dump())
			noPassword(t, "the log", logs.String())
		})
	}
}

func TestMachineCmdNoPasswordFromTheLastLineOfAFailingRig(t *testing.T) {
	t.Parallel()
	h, s := setup(t)
	logs := h.capture()
	wrapper := filepath.Join(h.bin, "failing-rig")
	write(t, wrapper, "#!/bin/sh\nif [ \"$1\" = events ]; then echo 'rig: cannot reach "+badURL+"' >&2; exit 1; fi\nexec '"+h.rig+"' \"$@\"\n", 0o755)
	h.cfg.Rig = wrapper
	r := h.repo("app", origin("app"))
	h.start()
	r.event()
	p := h.state(r, s.url(), Retrying, 10*time.Second)
	eventually(t, 10*time.Second, "rig's line in the status; "+h.dump(), func() bool {
		p, _ = h.pair(r, s.url())
		return strings.Contains(p.Reason, "cannot reach")
	})
	h.stop()
	noPassword(t, "status.json", h.dump())
	noPassword(t, "the log", logs.String())
	if !strings.Contains(logs.String(), "rig: cannot reach https://github.com/acme/app") {
		t.Fatalf("rig's own line is not in the log: %s", logs)
	}
}

func TestMachineCmdNoPasswordFromCoreWorktree(t *testing.T) {
	t.Parallel()
	h, s := setup(t)
	logs := h.capture()
	r := h.repo("app", origin("app"))
	h.start()
	h.arrives(s, r.event(), 10*time.Second)
	r.git("config", "core.worktree", badURL)
	h.state(r, s.url(), Retrying, 15*time.Second)
	time.Sleep(time.Second)
	h.stop()
	t.Log(h.dump(), logs.String())
	noPassword(t, "status.json", h.dump())
	noPassword(t, "the log", logs.String())
}

func TestMachineCmdOneErrorWhileTheStatusFileCannotBeWritten(t *testing.T) {
	t.Parallel()
	h, s := setup(t)
	logs := h.capture()
	path := StatusPath(h.machine)
	// A directory there stops both the read and the rename.
	block := func() {
		_ = os.Remove(path)
		must(t, os.MkdirAll(filepath.Join(path, "x"), 0o700))
	}
	count := func() int { return strings.Count(logs.String(), "write the status file") }
	block()
	r := h.repo("app", origin("app"))
	h.start()
	eventually(t, 10*time.Second, "one error", func() bool { return count() > 0 })
	h.arrives(s, r.event(), 10*time.Second)
	time.Sleep(time.Second)
	if n := count(); n != 1 {
		t.Fatalf("%d errors: %s", n, logs)
	}
	must(t, os.RemoveAll(path))
	h.state(r, s.url(), Delivering, 10*time.Second)
	eventually(t, 10*time.Second, "written", func() bool { fi, err := os.Stat(path); return err == nil && !fi.IsDir() })
	block()
	eventually(t, 10*time.Second, "the next failure is logged; "+logs.String(), func() bool { return count() == 2 })
	time.Sleep(time.Second)
	if n := count(); n != 2 {
		t.Fatalf("%d errors: %s", n, logs)
	}
}

func TestMachineCmdAStoppedPairKeepsItsTimes(t *testing.T) {
	t.Parallel()
	for name, stop := range map[string]struct {
		state string
		edit  func(*machine.File)
	}{
		"held": {Held, func(f *machine.File) { must(t, f.Deny(owner+"/app")) }},
		"off":  {Off, func(f *machine.File) { f.Repos[0].On = false }},
		"old":  {Old, func(f *machine.File) { f.Repos[0].Move = "old" }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h, s := setup(t)
			r := h.repo("app", origin("app"))
			h.start()
			h.arrives(s, r.event(), 10*time.Second)
			eventually(t, 10*time.Second, "a delivery time", func() bool {
				p, _ := h.pair(r, s.url())
				return !p.LastDelivery.IsZero()
			})
			dir, err := state.Open(r.commonDir, s.url())
			must(t, err)
			must(t, dir.WriteLastFail(time.Now()))
			h.update(func(f *machine.File) error { stop.edit(f); return nil })
			p := h.state(r, s.url(), stop.state, 10*time.Second)
			if p.LastDelivery.IsZero() || p.LastFailure.IsZero() {
				t.Fatalf("times lost: %+v", p)
			}
		})
	}
}

func TestMachineCmdARemovedOrDamagedStatusFileIsWrittenAgain(t *testing.T) {
	h, s := setup(t)
	h.realWatch()
	h.cfg.CheckEvery = time.Hour
	r := h.repo("app", origin("app"))
	h.start()
	h.arrives(s, r.event(), 10*time.Second)
	h.state(r, s.url(), Delivering, 10*time.Second)
	path := StatusPath(h.machine)
	quiet := func() []byte {
		t.Helper()
		var data []byte
		eventually(t, 20*time.Second, "the file is quiet", func() bool {
			before, err := os.Stat(path)
			if err != nil {
				return false
			}
			time.Sleep(2500 * time.Millisecond)
			after, err := os.Stat(path)
			data, _ = os.ReadFile(path)
			return err == nil && after.ModTime().Equal(before.ModTime())
		})
		return data
	}
	for name, damage := range map[string]func([]byte){
		"removed": func([]byte) { must(t, os.Remove(path)) },
		"cut":     func(b []byte) { must(t, os.WriteFile(path, b[:len(b)/2], 0o600)) },
	} {
		want := quiet()
		damage(want)
		eventually(t, 5*time.Second, name+" file is whole again", func() bool {
			got, err := os.ReadFile(path)
			return err == nil && bytes.Equal(got, want)
		})
	}
	quiet()
}

func TestMachineCmdANewLoginStartsItsServerWhileAnotherRenewalHangs(t *testing.T) {
	t.Parallel()
	h, a := newHarness(t), newHQ(t)
	b := newHQ(t)
	a.mode = "oidc"
	release := make(chan struct{})
	var asked sync.Once
	hanging := make(chan struct{})
	issuer := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		asked.Do(func() { close(hanging) })
		<-release
	}))
	t.Cleanup(func() { close(release); issuer.Close() })
	store := secret.File(filepath.Join(h.cfgDir, "a.json"))
	cred, _ := json.Marshal(login.Credential{Kind: "oidc", Issuer: issuer.URL, ClientID: "relay",
		Access: "access-0", Refresh: "refresh-0", Expiry: time.Now().Add(-time.Hour)})
	must(t, store.Set(context.Background(), a.url(), string(cred)))
	must(t, login.Record(h.machine, a.url(), machine.Store{Kind: "file", File: filepath.Join(h.cfgDir, "a.json")}))
	h.allow(rule, a, "t1")
	// More such servers, since the logins are dropped in no fixed order.
	for _, org := range []string{"c", "d", "e"} {
		c := newHQ(t)
		c.mode = "oidc"
		must(t, store.Set(context.Background(), c.url(), string(cred)))
		must(t, login.Record(h.machine, c.url(), machine.Store{Kind: "file", File: filepath.Join(h.cfgDir, "a.json")}))
		h.allow("github.com/"+org+"/*", c, "t1")
		h.repo(org, "git@github.com:"+org+"/x.git").event()
	}
	b.refuse["old-token"] = true
	h.login(b, "old-token")
	h.allow("github.com/beta/*", b, "t1")
	for _, n := range []string{"a1", "a2", "a3", "a4"} {
		h.repo(n, origin(n)).event()
	}
	r := h.repo("b", "git@github.com:beta/b.git")
	id := r.event()
	// No pair starts again by itself: only the new login can start B's.
	h.cfg.After = func(time.Duration) <-chan time.Time { return nil }
	h.start()
	h.state(r, b.url(), SignInRequired, 30*time.Second)
	select {
	case <-hanging:
	case <-time.After(10 * time.Second):
		t.Fatal("the issuer was never asked")
	}
	time.Sleep(time.Second)
	h.login(b, "new-token")
	h.arrives(b, id, 5*time.Second)
}

func TestMachineCmdASecondServeExitsAndLeavesTheStatus(t *testing.T) {
	t.Parallel()
	h, s := setup(t)
	h.cfg.CheckEvery = time.Hour
	r := h.repo("app", origin("app"))
	h.start()
	h.arrives(s, r.event(), 10*time.Second)
	h.state(r, s.url(), Delivering, 10*time.Second)
	time.Sleep(time.Second)
	before, err := os.ReadFile(StatusPath(h.machine))
	must(t, err)
	second := h.cfg
	second.Version = "second"
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err = Run(ctx, second)
	if err == nil || !strings.Contains(err.Error(), "already running") {
		t.Fatalf("second serve: %v", err)
	}
	if after, _ := os.ReadFile(StatusPath(h.machine)); !bytes.Equal(before, after) {
		t.Fatalf("status.json changed: %s", after)
	}
}

func TestMachineCmdARewrittenRepoFileLeavesTheProblems(t *testing.T) {
	t.Parallel()
	h, _ := setup(t)
	r := h.unrecorded("app", origin("app"))
	sum := sha256.Sum256([]byte(r.commonDir))
	file := filepath.Join(h.home, ".rig", "repos", hex.EncodeToString(sum[:8]))
	write(t, file, "", 0o600)
	anHourAgo := time.Now().Add(-time.Hour)
	must(t, os.Chtimes(file, anHourAgo, anHourAgo))
	h.start()
	problems := func() []Problem {
		st, _ := ReadStatus(StatusPath(h.machine))
		return st.Problems
	}
	eventually(t, 10*time.Second, "the problem", func() bool { return len(problems()) == 1 })
	r.record(h.home)
	eventually(t, 10*time.Second, "the problem is gone; "+h.dump(), func() bool { return h.dump() != "" && len(problems()) == 0 })
}

func TestMachineCmdARepoHeldAgainHasANewNotice(t *testing.T) {
	t.Parallel()
	h, s := setup(t)
	r := h.repo("app", origin("app"))
	deny := func() {
		h.update(func(f *machine.File) error { return f.Deny(owner + "/app") })
		h.state(r, s.url(), Held, 10*time.Second)
	}
	h.start()
	h.arrives(s, r.event(), 10*time.Second)
	deny()
	eventually(t, 10*time.Second, "a notice", func() bool { return len(h.shown()) == 1 })
	h.update(func(f *machine.File) error { _, err := f.Remove("deny", owner+"/app", ""); return err })
	h.state(r, s.url(), Delivering, 10*time.Second)
	h.arrives(s, r.event(), 10*time.Second)
	deny()
	eventually(t, 10*time.Second, "a second notice", func() bool { return len(h.shown()) == 2 })
	h.stop()
	h.start()
	time.Sleep(2 * time.Second)
	if n := h.shown(); len(n) != 2 {
		t.Fatalf("after a restart: %v", n)
	}
}
