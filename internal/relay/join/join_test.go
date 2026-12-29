package join

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/relay/login"
	"github.com/AindriuB/rig-hq/internal/relay/oidcdev"
	"github.com/AindriuB/rig-hq/internal/relay/onboard"
	"github.com/AindriuB/rig-hq/internal/relay/secret"
)

const (
	devToken = "SECRET-dev"
	newTok   = "SECRET-new"
	oldTok   = "SECRET-old"
	key      = "github.com/org/repo"
	account  = "svc:clone1@server"
)

// hq is a fake rig-hq: the caller, one repo and its requests in order.
type hq struct {
	srv *httptest.Server
	mu  sync.Mutex

	mode, repo, pendingTo string
	scopes, teams         []string
	joins                 []string
	// approveJoin makes a join request take effect at once.
	approveJoin bool
	// status, per "METHOD path", answers with an error that repeats the bearer.
	status map[string]int
	code   string
	// echo is added to an error's text.
	echo   string
	mintID string
	// stuck keeps a registration from changing the repo.
	stuck bool
	log   []string
	// onMint and onDelete run before the answer.
	onMint, onDelete func()
}

func newHQ(t *testing.T) *hq {
	h := &hq{mode: "builtin", repo: "not_registered", scopes: []string{"rig.read"}, teams: []string{"t1"},
		status: map[string]int{}, mintID: "new-id"}
	h.srv = httptest.NewServer(http.HandlerFunc(h.serve))
	t.Cleanup(h.srv.Close)
	return h
}

func (h *hq) serve(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	var body map[string]string
	b, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(b, &body)
	path := r.URL.Path
	if strings.HasPrefix(path, "/v1/relay-tokens/") {
		path = "/v1/relay-tokens/"
	}
	bearer := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	line := r.Method + " " + r.URL.RequestURI()
	if len(body) > 0 {
		line += " " + string(b)
	}
	if r.Method == http.MethodDelete {
		line += " as " + bearer
	}
	h.log = append(h.log, line)
	if st := h.status[r.Method+" "+path]; st != 0 {
		w.WriteHeader(st)
		json.NewEncoder(w).Encode(map[string]string{"code": h.code,
			"detail": "refused " + bearer + h.echo})
		return
	}
	reply := func(st int, v any) {
		w.WriteHeader(st)
		json.NewEncoder(w).Encode(v)
	}
	switch r.Method + " " + path {
	case "GET /v1/me":
		var joins []map[string]string
		for _, j := range h.joins {
			joins = append(joins, map[string]string{"team": j})
		}
		reply(200, map[string]any{"subject": "ann", "mode": h.mode, "scopes": h.scopes, "teams": h.teams,
			"join_requests": joins, "repo": map[string]any{"state": h.repo, "pending_team": h.pendingTo}})
	case "POST /v1/repo-registrations":
		if h.stuck {
		} else if slices.Contains(h.teams, body["team"]) {
			h.repo, h.pendingTo = "registered_empty", ""
		} else {
			h.repo, h.pendingTo = "pending", body["team"]
		}
		reply(202, map[string]any{})
	case "POST /v1/join-requests":
		if h.approveJoin {
			h.teams = append(h.teams, body["team"])
			h.repo, h.pendingTo = "registered_empty", ""
		} else {
			h.joins = append(h.joins, body["team"])
		}
		reply(202, map[string]any{})
	case "POST /v1/relay-tokens":
		if h.onMint != nil {
			h.onMint()
		}
		reply(201, map[string]any{"id": h.mintID, "token": newTok, "expires_at": time.Now().Add(time.Hour)})
	case "DELETE /v1/relay-tokens/":
		if h.onDelete != nil {
			h.onDelete()
		}
		w.WriteHeader(204)
	default:
		w.WriteHeader(404)
	}
}

func (h *hq) requests() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.log)
}

// methods is each request's method and path, without the query.
func (h *hq) methods() []string {
	var out []string
	for _, l := range h.requests() {
		f := strings.Fields(l)
		path, _, _ := strings.Cut(f[1], "?")
		out = append(out, f[0]+" "+path)
	}
	return out
}

func (h *hq) sent(method, path string) int {
	n := 0
	for _, m := range h.methods() {
		if strings.HasPrefix(m, method+" "+path) {
			n++
		}
	}
	return n
}

const (
	me       = "GET /v1/me"
	register = "POST /v1/repo-registrations"
	joinReq  = "POST /v1/join-requests"
	mint     = "POST /v1/relay-tokens"
)

func request(t *testing.T, h *hq) Request {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	return Request{
		Client: &onboard.Client{
			Server: h.srv.URL,
			Token:  login.Static(devToken).Token,
			Gate:   func(context.Context) (string, error) { return key, nil },
		},
		Repo: "caller/key", CloneID: "clone1", Account: account,
		Store: secret.File(filepath.Join(t.TempDir(), "s", "creds.json")),
		Team:  func(string, onboard.Me) (string, error) { return "t1", nil },
	}
}

func put(t *testing.T, st secret.Store, c login.Credential) {
	t.Helper()
	b, _ := json.Marshal(c)
	if err := st.Set(context.Background(), account, string(b)); err != nil {
		t.Fatal(err)
	}
}

func stored(t *testing.T, st secret.Store) login.Credential {
	t.Helper()
	c, err := login.Read(context.Background(), st, account)
	if err != nil && !errors.Is(err, secret.ErrNotFound) {
		t.Fatal(err)
	}
	return c
}

// clean fails when a token is anywhere in what the caller got back.
func clean(t *testing.T, res Result, err error) {
	t.Helper()
	out := fmt.Sprintf("%+v %v %v %v", res, err, res.Unreachable, res.Refused)
	if res.Me != nil {
		out += fmt.Sprintf("%+v", *res.Me)
	}
	if strings.Contains(out, "SECRET") {
		t.Errorf("token in %s", out)
	}
}

func TestJoinRegistersWithRuleTeamThenMints(t *testing.T) {
	h := newHQ(t)
	r := request(t, h)
	var gotKey string
	r.Team = func(k string, _ onboard.Me) (string, error) { gotKey = k; return "t1", nil }
	res, err := Join(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"GET /v1/me?repo=github.com%2Forg%2Frepo",
		`POST /v1/repo-registrations {"repo":"github.com/org/repo","team":"t1"}`,
		"GET /v1/me?repo=github.com%2Forg%2Frepo",
		`POST /v1/relay-tokens {"clone_id":"clone1","repo":"github.com/org/repo"}`,
	}
	if got := h.requests(); !slices.Equal(got, want) {
		t.Fatalf("requests %q", got)
	}
	if res.Status != Ready || res.Account != account || !res.Minted || !res.TokenPresent || res.TokenID != "new-id" ||
		res.TokenExpires.IsZero() || !res.RegistrationAttempted || res.Team != "t1" || gotKey != key {
		t.Fatalf("result %+v key %q", res, gotKey)
	}
	if c := stored(t, r.Store); c.Kind != "bearer" || c.Token != newTok || c.ID != "new-id" || c.ExpiresAt.IsZero() {
		t.Fatalf("stored %+v", c)
	}
	clean(t, res, err)
}

// Steps 2 to 4: which requests each state of the repo and the caller makes.
func TestJoinStates(t *testing.T) {
	for _, c := range []struct {
		name, repo, pendingTo string
		member, pendingJoin   bool
		approve, stuck        bool
		posts                 []string
		status                Status
	}{
		{name: "new, member", repo: "not_registered", member: true, posts: []string{register, mint}, status: Ready},
		{name: "new, not member", repo: "not_registered", posts: []string{register, joinReq}, status: Waiting},
		{name: "new, join approved at once", repo: "not_registered", approve: true, posts: []string{register, joinReq, mint}, status: Ready},
		{name: "new, join pending", repo: "not_registered", pendingJoin: true, posts: []string{register}, status: Waiting},
		{name: "pending, not member", repo: "pending", pendingTo: "t1", posts: []string{joinReq}, status: Waiting},
		{name: "pending, member: repair", repo: "pending", pendingTo: "t1", member: true, posts: []string{register, mint}, status: Ready},
		{name: "pending elsewhere: repair", repo: "pending", pendingTo: "t2", pendingJoin: true, posts: []string{register}, status: Waiting},
		{name: "pending, team unknown", repo: "pending", pendingJoin: true, status: Waiting},
		{name: "pending, both asked", repo: "pending", pendingTo: "t1", pendingJoin: true, status: Waiting},
		{name: "repo pending only", repo: "pending", status: Waiting, posts: []string{joinReq}},
		{name: "still pending, team unnamed", repo: "pending", member: true, stuck: true, posts: []string{register}, status: Waiting},
		{name: "still pending elsewhere", repo: "pending", pendingTo: "t2", member: true, stuck: true, posts: []string{register, mint}, status: Ready},
		{name: "join pending, repo visible", repo: "visible", pendingJoin: true, posts: []string{mint}, status: Ready},
		{name: "join pending, repo empty", repo: "registered_empty", pendingJoin: true, posts: []string{mint}, status: Ready},
		{name: "join pending, repo still new", repo: "not_registered", pendingJoin: true, stuck: true, posts: []string{register}, status: Waiting},
		{name: "visible, member", repo: "visible", member: true, posts: []string{mint}, status: Ready},
		{name: "visible, not member", repo: "visible", posts: []string{mint}, status: Ready},
		{name: "empty", repo: "registered_empty", member: true, posts: []string{mint}, status: Ready},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHQ(t)
			h.repo, h.pendingTo, h.approveJoin, h.teams = c.repo, c.pendingTo, c.approve, nil
			h.stuck = c.stuck
			if c.member {
				h.teams = []string{"t1"}
			}
			if c.pendingJoin {
				h.joins = []string{"t1"}
			}
			before := 0
			r := request(t, h)
			r.BeforeToken = func(context.Context) error { before++; return nil }
			res, err := Join(context.Background(), r)
			if err != nil {
				t.Fatal(err)
			}
			var posts []string
			for _, m := range h.methods() {
				if m != me {
					posts = append(posts, m)
				}
			}
			if !slices.Equal(posts, c.posts) || res.Status != c.status {
				t.Fatalf("posts %q, status %q", posts, res.Status)
			}
			// /v1/me runs again only after a register or a join.
			wantMe := 1
			if slices.Contains(c.posts, register) || slices.Contains(c.posts, joinReq) {
				wantMe = 2
			}
			if n := h.sent("GET", "/v1/me"); n != wantMe {
				t.Errorf("%d /v1/me", n)
			}
			if wantReg := slices.Contains(c.posts, register); res.RegistrationAttempted != wantReg {
				t.Errorf("registration attempted %v", res.RegistrationAttempted)
			}
			wantBefore, wantAccount := 1, account
			if c.status == Waiting {
				wantBefore, wantAccount = 0, ""
			}
			if before != wantBefore || res.Account != wantAccount {
				t.Errorf("before %d, account %q", before, res.Account)
			}
		})
	}
}

// Step 5: when a token is asked for.
func TestJoinTokenOnlyWhenNeeded(t *testing.T) {
	valid := login.Credential{Kind: "bearer", Token: oldTok, ID: "old-id", ExpiresAt: time.Now().Add(time.Hour)}
	forever := login.Credential{Kind: "bearer", Token: oldTok, ID: "old-id"}
	expired := login.Credential{Kind: "bearer", Token: oldTok, ID: "old-id", ExpiresAt: time.Now().Add(-time.Second)}
	for _, c := range []struct {
		name            string
		stored          *login.Credential
		raw             string
		noToken, newOne bool
		mint, present   bool
	}{
		{name: "none", mint: true, present: true},
		{name: "valid", stored: &valid, present: true},
		{name: "no expiry", stored: &forever, present: true},
		{name: "expired", stored: &expired, mint: true, present: true},
		{name: "not a token", stored: &login.Credential{Kind: "oidc", Token: oldTok}, mint: true, present: true},
		{name: "empty token", stored: &login.Credential{Kind: "bearer"}, mint: true, present: true},
		{name: "unreadable", raw: "not json", mint: true, present: true},
		{name: "asked for a new one", stored: &valid, newOne: true, mint: true, present: true},
		{name: "forbidden, none", noToken: true},
		{name: "forbidden, valid", stored: &valid, noToken: true, present: true},
		{name: "forbidden, expired", stored: &expired, noToken: true},
		{name: "forbidden beats a new one", stored: &valid, noToken: true, newOne: true, present: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHQ(t)
			h.repo = "visible"
			r := request(t, h)
			r.NoToken, r.NewToken = c.noToken, c.newOne
			if c.stored != nil {
				put(t, r.Store, *c.stored)
			}
			if c.raw != "" {
				if err := r.Store.Set(context.Background(), account, c.raw); err != nil {
					t.Fatal(err)
				}
			}
			res, err := Join(context.Background(), r)
			if err != nil {
				t.Fatal(err)
			}
			want := 0
			if c.mint {
				want = 1
			}
			if n := h.sent("POST", "/v1/relay-tokens"); n != want || res.Minted != c.mint {
				t.Fatalf("%d token requests, minted %v", n, res.Minted)
			}
			if res.Status != Ready || res.Account != account || res.TokenPresent != c.present {
				t.Fatalf("result %+v", res)
			}
			if !c.mint && h.sent("DELETE", "") != 0 {
				t.Fatalf("revoked: %q", h.requests())
			}
			if c.present && !c.mint && (res.TokenID != "old-id" || !res.TokenExpires.Equal(c.stored.ExpiresAt)) {
				t.Fatalf("token %q %v", res.TokenID, res.TokenExpires)
			}
			clean(t, res, err)
		})
	}
}

// The stored token names its repo: one for another repo is not sent for this one.
func TestJoinTokenNamesItsRepo(t *testing.T) {
	for _, c := range []struct {
		name, repo    string
		noToken, mint bool
	}{
		{name: "no repo stored"},
		{name: "this repo", repo: key},
		{name: "another repo", repo: "github.com/org/other", mint: true},
		{name: "another repo, forbidden", repo: "github.com/org/other", noToken: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHQ(t)
			h.repo = "visible"
			r := request(t, h)
			r.NoToken = c.noToken
			put(t, r.Store, login.Credential{Kind: "bearer", Token: oldTok, ID: "old-id", Repo: c.repo})
			res, err := Join(context.Background(), r)
			if err != nil || res.Status != Ready || res.Account != account {
				t.Fatalf("%+v %v", res, err)
			}
			var writes []string
			for _, l := range h.requests() {
				if !strings.HasPrefix(l, "GET") {
					writes = append(writes, l)
				}
			}
			var want []string
			wantRepo := c.repo
			if c.mint {
				want = []string{
					`POST /v1/relay-tokens {"clone_id":"clone1","repo":"github.com/org/repo"}`,
					"DELETE /v1/relay-tokens/old-id as " + oldTok,
				}
				wantRepo = key
			}
			if !slices.Equal(writes, want) || res.TokenPresent == c.noToken {
				t.Fatalf("requests %q, present %v", writes, res.TokenPresent)
			}
			if got := stored(t, r.Store).Repo; got != wantRepo {
				t.Errorf("stored repo %q", got)
			}
		})
	}
}

// Relays at v0.11.2 read the same entry, into this struct.
func TestJoinStoredEntryIsReadByOlderRelays(t *testing.T) {
	h := newHQ(t)
	h.repo = "visible"
	r := request(t, h)
	if _, err := Join(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	raw, err := r.Store.Get(context.Background(), account)
	if err != nil {
		t.Fatal(err)
	}
	var old struct {
		Kind      string    `json:"kind"`
		Token     string    `json:"token,omitempty"`
		ID        string    `json:"id,omitempty"`
		ExpiresAt time.Time `json:"expires_at,omitzero"`
	}
	if err := json.Unmarshal([]byte(raw), &old); err != nil || old.Kind != "bearer" || old.Token != newTok ||
		old.ID != "new-id" || old.ExpiresAt.IsZero() || !strings.Contains(raw, `"repo":"`+key+`"`) {
		t.Fatalf("%v", err)
	}
}

// brokenStore fails one operation.
type brokenStore struct {
	secret.Store
	get error
	set func() error
}

func (b brokenStore) Get(ctx context.Context, a string) (string, error) {
	if b.get != nil {
		return "", b.get
	}
	return b.Store.Get(ctx, a)
}

func (b brokenStore) Set(ctx context.Context, a, v string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if b.set != nil {
		return b.set()
	}
	return b.Store.Set(ctx, a, v)
}

// A store that cannot be read may hold a valid token.
func TestJoinStoreReadFailureAsksForNoToken(t *testing.T) {
	for _, newOne := range []bool{false, true} {
		h := newHQ(t)
		h.repo = "visible"
		r := request(t, h)
		r.NewToken = newOne
		locked := errors.New("keychain is locked")
		r.Store = brokenStore{Store: r.Store, get: locked}
		res, err := Join(context.Background(), r)
		if !errors.Is(err, locked) || h.sent("POST", "") != 0 || res.Status != "" {
			t.Fatalf("new %v: %v, %q, %+v", newOne, err, h.requests(), res)
		}
	}
}

func TestJoinRevokesTheTokenItReplaces(t *testing.T) {
	for _, c := range []struct {
		name, oldID string
		status      int
		revoke      bool
		unrevoked   bool
	}{
		{name: "revoked", oldID: "old-id", revoke: true},
		{name: "gone", oldID: "old-id", status: 404, revoke: true},
		{name: "already revoked at the mint", oldID: "old-id", status: 401, revoke: true},
		{name: "server error", oldID: "old-id", status: 500, revoke: true, unrevoked: true},
		{name: "no id"},
		{name: "same id", oldID: "new-id"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHQ(t)
			h.repo = "visible"
			h.status["DELETE /v1/relay-tokens/"], h.echo = c.status, " "+newTok
			r := request(t, h)
			r.NewToken = true
			put(t, r.Store, login.Credential{Kind: "bearer", Token: oldTok, ID: c.oldID})
			var saved string
			r.Stored = func(_ context.Context, id string) error {
				saved = id
				if h.sent("DELETE", "") != 0 || stored(t, r.Store).Token != newTok {
					t.Error("Stored runs after the store and before the revoke")
				}
				return nil
			}
			res, err := Join(context.Background(), r)
			if err != nil || res.Status != Ready || saved != "new-id" {
				t.Fatalf("%+v %v %q", res, err, saved)
			}
			var deletes []string
			for _, l := range h.requests() {
				if strings.HasPrefix(l, "DELETE") {
					deletes = append(deletes, l)
				}
			}
			var want []string
			if c.revoke {
				want = []string{"DELETE /v1/relay-tokens/old-id as " + oldTok}
			}
			if !slices.Equal(deletes, want) {
				t.Fatalf("deletes %q", deletes)
			}
			if got := res.UnrevokedID != ""; got != c.unrevoked || got != (res.UnrevokedError != "") {
				t.Fatalf("unrevoked %q %q", res.UnrevokedID, res.UnrevokedError)
			}
			clean(t, res, err)
		})
	}
}

func TestJoinRevokesATokenItCannotStore(t *testing.T) {
	for _, c := range []struct {
		name   string
		status int
		cancel bool
		want   string
	}{
		{name: "revoked", want: "the new token was revoked"},
		{name: "already gone", status: 404, want: "the new token was revoked"},
		{name: "context ended", cancel: true, want: "the new token was revoked"},
		{name: "not revoked", status: 500, want: "rig-hq admin token revoke new-id"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHQ(t)
			h.repo = "visible"
			h.status["DELETE /v1/relay-tokens/"] = c.status
			r := request(t, h)
			put(t, r.Store, login.Credential{Kind: "bearer", Token: oldTok, ID: "old-id", ExpiresAt: time.Now().Add(-time.Hour)})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			r.Store = brokenStore{Store: r.Store, set: func() error {
				if c.cancel {
					cancel()
				}
				return fmt.Errorf("disk full while writing %s", newTok)
			}}
			r.Stored = func(context.Context, string) error { t.Error("Stored ran"); return nil }
			res, err := Join(ctx, r)
			if err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "store service token: disk full") {
				t.Fatalf("err %v", err)
			}
			want := "DELETE /v1/relay-tokens/new-id as " + newTok
			if got := h.requests(); got[len(got)-1] != want || h.sent("DELETE", "") != 1 {
				t.Fatalf("requests %q", got)
			}
			if res.Status != "" || res.Minted || res.Account != "" {
				t.Errorf("result %+v", res)
			}
			clean(t, res, err)
		})
	}
}

// A mint that was sent is finished: the server has ended the old token.
func TestJoinStoresTheTokenWhenTheContextEnds(t *testing.T) {
	for _, when := range []string{"while HQ answers the mint", "at the store"} {
		t.Run(when, func(t *testing.T) {
			h := newHQ(t)
			h.repo = "visible"
			r := request(t, h)
			r.NewToken = true
			put(t, r.Store, login.Credential{Kind: "bearer", Token: oldTok, ID: "old-id"})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			inner := r.Store
			if when == "at the store" {
				r.Store = cancelOnSet{inner, cancel}
			} else {
				h.onMint = func() { cancel(); time.Sleep(50 * time.Millisecond) }
				r.Store = brokenStore{Store: inner}
			}
			res, err := Join(ctx, r)
			if err != nil || !res.Minted {
				t.Fatalf("%+v %v", res, err)
			}
			if stored(t, inner).Token != newTok {
				t.Fatal("not stored")
			}
			want := "DELETE /v1/relay-tokens/old-id as " + oldTok
			if got := h.requests(); got[len(got)-1] != want {
				t.Errorf("requests %q", got)
			}
		})
	}
}

// cancelOnSet ends the context as the token is stored, and refuses a write that
// still hangs on it.
type cancelOnSet struct {
	secret.Store
	cancel func()
}

func (c cancelOnSet) Set(ctx context.Context, a, v string) error {
	c.cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	return c.Store.Set(ctx, a, v)
}

// The gate and the login fetch keep the caller's context, and a context that
// has ended sends nothing.
func TestJoinSendsNoMintOnceTheContextEnds(t *testing.T) {
	for _, where := range []string{"gate", "gate that does not fail", "login"} {
		t.Run(where, func(t *testing.T) {
			h := newHQ(t)
			h.repo = "visible"
			r := request(t, h)
			r.NewToken = true
			put(t, r.Store, login.Credential{Kind: "bearer", Token: oldTok, ID: "old-id"})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			// The second call of each is the one for the mint.
			calls := 0
			end := func(got context.Context) error {
				if calls++; calls != 2 {
					return nil
				}
				cancel()
				if got.Err() == nil {
					t.Error("not the caller's context")
				}
				return got.Err()
			}
			switch where {
			case "gate":
				r.Client.Gate = func(c context.Context) (string, error) { return key, end(c) }
			case "gate that does not fail":
				r.Client.Gate = func(c context.Context) (string, error) { _ = end(c); return key, nil }
			case "login":
				r.Client.Token = func(c context.Context) (string, error) { _ = end(c); return devToken, nil }
			}
			res, err := Join(ctx, r)
			if !errors.Is(err, context.Canceled) || res.Status != "" || h.sent("POST", "") != 0 {
				t.Fatalf("%+v %v %q", res, err, h.requests())
			}
		})
	}
}

// Once the mint is sent the old token is not reported, whatever the answer.
func TestJoinReportsNoTokenAfterAFailedMint(t *testing.T) {
	h := newHQ(t)
	h.repo = "visible"
	h.status[mint] = 500
	r := request(t, h)
	r.NewToken = true
	put(t, r.Store, login.Credential{Kind: "bearer", Token: oldTok, ID: "old-id", ExpiresAt: time.Now().Add(time.Hour)})
	res, err := Join(context.Background(), r)
	if err == nil || res.TokenPresent || res.TokenID != "" || !res.TokenExpires.IsZero() {
		t.Fatalf("%+v %v", res, err)
	}
}

// The mint, the store write and the revoke each have a time limit of their own.
func TestJoinLimitsWhatOutlivesTheContext(t *testing.T) {
	short := func(t *testing.T, limit *time.Duration) {
		was := *limit
		t.Cleanup(func() { *limit = was })
		*limit = 100 * time.Millisecond
	}
	late := func() { time.Sleep(time.Second) }
	t.Run("mint", func(t *testing.T) {
		short(t, &mintTimeout)
		h := newHQ(t)
		h.repo, h.onMint = "visible", late
		res, err := Join(context.Background(), request(t, h))
		if err != nil || res.Status != Unreachable {
			t.Fatalf("%+v %v", res, err)
		}
	})
	t.Run("store, then revoke", func(t *testing.T) {
		short(t, &storeTimeout)
		h := newHQ(t)
		h.repo = "visible"
		r := request(t, h)
		r.Store = slowStore{r.Store}
		_, err := Join(context.Background(), r)
		if err == nil || !strings.Contains(err.Error(), "deadline exceeded; the new token was revoked") {
			t.Fatalf("%v", err)
		}
	})
	t.Run("revoke", func(t *testing.T) {
		short(t, &revokeTimeout)
		h := newHQ(t)
		h.repo, h.onDelete = "visible", late
		r := request(t, h)
		r.NewToken = true
		put(t, r.Store, login.Credential{Kind: "bearer", Token: oldTok, ID: "old-id"})
		res, err := Join(context.Background(), r)
		if err != nil || res.UnrevokedID != "old-id" {
			t.Fatalf("%+v %v", res, err)
		}
	})
}

// slowStore never finishes a write.
type slowStore struct{ secret.Store }

func (slowStore) Set(ctx context.Context, _, _ string) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(2 * time.Second):
		return errors.New("the write had no time limit")
	}
}

func TestJoinSharedLoginOnly(t *testing.T) {
	for mode, status := range map[string]Status{"oidc": Ready, "": NoAccess, "other": NoAccess} {
		h := newHQ(t)
		h.repo, h.mode = "visible", mode
		r := request(t, h)
		r.NewToken = true
		res, err := Join(context.Background(), r)
		if err != nil || res.Status != status || h.sent("POST", "") != 0 {
			t.Fatalf("%q: %+v %v %q", mode, res, err, h.requests())
		}
		want := ""
		if status == Ready {
			want = h.srv.URL
		}
		if res.Account != want || res.TokenPresent {
			t.Errorf("%q: account %q", mode, res.Account)
		}
	}
}

func TestJoinHeldByTheGateSendsNothingMore(t *testing.T) {
	all := []string{me, register, joinReq, me, mint}
	for n := range all {
		h := newHQ(t)
		h.teams, h.approveJoin = nil, true
		r := request(t, h)
		// The gate's own cause must not read as a missing login.
		calls, denied := 0, fmt.Errorf("denied: %w", secret.ErrNotFound)
		r.Client.Gate = func(context.Context) (string, error) {
			// Only the first refusal matters; later calls are allowed again.
			if calls++; calls == n+1 {
				return "", denied
			}
			return key, nil
		}
		res, err := Join(context.Background(), r)
		if !errors.Is(err, onboard.ErrHeld) || !errors.Is(err, denied) || res.Status != "" {
			t.Errorf("call %d: %+v %v", n+1, res, err)
		}
		if got := h.methods(); !slices.Equal(got, all[:n]) {
			t.Errorf("call %d: requests %q", n+1, got)
		}
	}
}

func TestJoinWithoutAGateSendsNothing(t *testing.T) {
	h := newHQ(t)
	r := request(t, h)
	r.Client.Gate = nil
	if _, err := Join(context.Background(), r); err == nil || len(h.requests()) != 0 {
		t.Fatalf("%v %q", err, h.requests())
	}
}

// The team belongs to the key: a key that changes part way stops the join.
func TestJoinStopsWhenTheKeyChanges(t *testing.T) {
	all := []string{me, register, joinReq, me, mint}
	for n := 1; n < len(all); n++ {
		h := newHQ(t)
		h.teams, h.approveJoin = nil, true
		r := request(t, h)
		calls := 0
		r.Client.Gate = func(context.Context) (string, error) {
			if calls++; calls > n {
				return "github.com/other/repo", nil
			}
			return key, nil
		}
		if _, err := Join(context.Background(), r); err == nil {
			t.Errorf("call %d: no error", n+1)
		}
		if got := h.methods(); !slices.Equal(got, all[:n]) {
			t.Errorf("call %d: requests %q", n+1, got)
		}
	}
}

func TestJoinContextEndedIsNotARefusal(t *testing.T) {
	h := newHQ(t)
	r := request(t, h)
	ctx, cancel := context.WithCancel(context.Background())
	r.Client.Gate = func(ctx context.Context) (string, error) { cancel(); return "", ctx.Err() }
	res, err := Join(ctx, r)
	if !errors.Is(err, context.Canceled) || errors.Is(err, onboard.ErrHeld) || res.Status != "" || len(h.requests()) != 0 {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestJoinHooksStopTheJoin(t *testing.T) {
	boom := errors.New("boom")
	for name, c := range map[string]struct {
		set  func(*Request)
		sent []string
	}{
		"team":   {func(r *Request) { r.Team = func(string, onboard.Me) (string, error) { return "", boom } }, []string{me}},
		"before": {func(r *Request) { r.BeforeToken = func(context.Context) error { return boom } }, []string{me, register, me}},
		"stored": {func(r *Request) {
			r.Stored = func(context.Context, string) error { return boom }
		}, []string{me, register, me, mint}},
	} {
		h := newHQ(t)
		r := request(t, h)
		c.set(&r)
		res, err := Join(context.Background(), r)
		if !errors.Is(err, boom) || res.Status != "" || !slices.Equal(h.methods(), c.sent) {
			t.Errorf("%s: %v %+v %q", name, err, res, h.methods())
		}
		clean(t, res, err)
	}
	h := newHQ(t)
	r := request(t, h)
	r.Team = func(string, onboard.Me) (string, error) { return "", nil }
	if _, err := Join(context.Background(), r); err == nil || !slices.Equal(h.methods(), []string{me}) {
		t.Errorf("empty team: %v %q", err, h.methods())
	}
}

func TestJoinOutcomes(t *testing.T) {
	failing := func(err error) func(*hq, *Request) {
		return func(_ *hq, r *Request) {
			r.Client.Token = func(context.Context) (string, error) { return "", err }
		}
	}
	answer := func(route string, st int, code string) func(*hq, *Request) {
		return func(h *hq, _ *Request) { h.status[route], h.code = st, code }
	}
	for name, c := range map[string]struct {
		set    func(*hq, *Request)
		status Status // "" means an error
		cred   onboard.CredState
		sent   []string
	}{
		"no login":           {failing(secret.ErrNotFound), SignIn, onboard.CredMissing, nil},
		"unreadable login":   {failing(login.ErrUnreadable), SignIn, onboard.CredRejected, nil},
		"unknown kind":       {failing(login.ErrUnknownKind), SignIn, onboard.CredRejected, nil},
		"replaced login":     {failing(oidcdev.ErrLoginReplaced), SignIn, onboard.CredRejected, nil},
		"expired login":      {failing(oidcdev.ErrNoRefreshToken), SignIn, onboard.CredExpired, nil},
		"refused login":      {failing(oidcdev.ErrRefreshRejected), SignIn, onboard.CredRejected, nil},
		"issuer unreachable": {failing(oidcdev.ErrIssuerUnreachable), Unreachable, onboard.CredOK, nil},
		"HQ unreachable":     {func(h *hq, _ *Request) { h.srv.Close() }, Unreachable, onboard.CredOK, nil},
		"401":                {answer(me, 401, ""), SignIn, onboard.CredRejected, []string{me}},
		"401 at the mint":    {answer(mint, 401, ""), SignIn, onboard.CredRejected, []string{me, register, me, mint}},
		"403 on me":          {answer(me, 403, ""), NoAccess, onboard.CredNoRead, []string{me}},
		"no read scope":      {func(h *hq, _ *Request) { h.scopes = []string{"rig.events:write"} }, NoAccess, onboard.CredNoRead, []string{me}},
		"mint refused":       {answer(mint, 403, "REPO_NOT_REGISTERED"), NoAccess, onboard.CredOK, []string{me, register, me, mint}},
		"mint forbidden":     {answer(mint, 403, "OTHER"), "", onboard.CredOK, []string{me, register, me, mint}},
		"register forbidden": {answer(register, 403, ""), "", onboard.CredOK, []string{me, register}},
		"register 403 code":  {answer(register, 403, "REPO_NOT_REGISTERED"), "", onboard.CredOK, []string{me, register}},
		"server error":       {answer(me, 500, ""), "", onboard.CredOK, []string{me}},
		"scope on me":        {answer(me, 403, "INSUFFICIENT_SCOPE"), NoAccess, onboard.CredNoRead, []string{me}},
		"scope at register":  {answer(register, 403, "INSUFFICIENT_SCOPE"), NoAccess, onboard.CredOK, []string{me, register}},
		"scope at join": {func(h *hq, r *Request) {
			h.teams = nil
			answer(joinReq, 403, "INSUFFICIENT_SCOPE")(h, r)
		}, NoAccess, onboard.CredOK, []string{me, register, joinReq}},
		"scope at the mint": {answer(mint, 403, "INSUFFICIENT_SCOPE"), NoAccess, onboard.CredOK, []string{me, register, me, mint}},
		"scope code, 500":   {answer(register, 500, "INSUFFICIENT_SCOPE"), "", onboard.CredOK, []string{me, register}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHQ(t)
			r := request(t, h)
			c.set(h, &r)
			res, err := Join(context.Background(), r)
			if (err != nil) != (c.status == "") || res.Status != c.status || res.Cred != c.cred {
				t.Fatalf("status %q cred %q err %v", res.Status, res.Cred, err)
			}
			if !slices.Equal(h.methods(), c.sent) {
				t.Errorf("requests %q", h.methods())
			}
			if (res.Unreachable != nil) != (c.status == Unreachable) || res.MintRefused != (name == "mint refused") || res.Account != "" {
				t.Errorf("result %+v", res)
			}
			// A missing scope keeps the step's error for install to print.
			refused := c.status == NoAccess && strings.HasPrefix(name, "scope at")
			if (res.Refused != nil) != refused || refused && !strings.Contains(res.Refused.Error(), ": HQ answered 403 INSUFFICIENT_SCOPE") {
				t.Errorf("refused %v", res.Refused)
			}
			if c.status == "" && !strings.Contains(err.Error(), "HQ answered") {
				t.Errorf("err %v", err)
			}
			clean(t, res, err)
		})
	}
}

func TestJoinDefaultAccount(t *testing.T) {
	h := newHQ(t)
	h.repo = "visible"
	r := request(t, h)
	r.Account = ""
	res, err := Join(context.Background(), r)
	if err != nil || res.Account != "svc:clone1@"+h.srv.URL {
		t.Fatalf("%q %v", res.Account, err)
	}
}
