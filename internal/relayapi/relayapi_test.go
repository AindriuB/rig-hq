package relayapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/auth"
	"github.com/AindriuB/rig-hq/internal/auth/builtin"
	"github.com/AindriuB/rig-hq/internal/relayapi"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
)

const (
	liveCode = "rhqi_AAAAAAAAAAAAAAAAAAAAAAAAAA"
	cloneID  = "c-abcdefghijklmnopqrstuvwxyz"
	repo     = "github.com/acme/app"
)

var t0 = time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

type fakeStore struct {
	mu         sync.Mutex
	redeemErrs map[string]error // by code hash; absent = live
	redeemed   []postgres.Token
	redeemCall int
	canWrite   bool
	mintErr    error
	minted     []postgres.Token
	tokens     map[string]postgres.Token
	revoked    []string
	gate       chan struct{} // if set, RedeemInvite waits for it, outside the lock
	enter      func()        // if set, called as a request enters RedeemInvite
}

func (f *fakeStore) RedeemInvite(_ context.Context, hash string, _ time.Time, dev postgres.Token) (postgres.Invite, error) {
	if f.enter != nil {
		f.enter()
	}
	if f.gate != nil {
		<-f.gate
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.redeemCall++
	if err, ok := f.redeemErrs[hash]; ok {
		return postgres.Invite{}, err
	}
	if hash != builtin.Hash(liveCode) {
		return postgres.Invite{}, postgres.ErrInviteNotFound
	}
	f.redeemed = append(f.redeemed, dev)
	return postgres.Invite{ID: "i1", Team: "core", Subject: "ann"}, nil
}
func (f *fakeStore) CanWriteRepo(context.Context, int64, string, string) (bool, error) {
	return f.canWrite, nil
}
func (f *fakeStore) MintRelayToken(_ context.Context, _ int64, t postgres.Token) error {
	if f.mintErr != nil {
		return f.mintErr
	}
	f.minted = append(f.minted, t)
	return nil
}
func (f *fakeStore) RelayToken(_ context.Context, _ int64, id string) (postgres.Token, error) {
	if t, ok := f.tokens[id]; ok {
		return t, nil
	}
	return postgres.Token{}, postgres.ErrNotFound
}
func (f *fakeStore) RevokeToken(_ context.Context, _ int64, id string, _ time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.revoked = append(f.revoked, id)
	return nil
}

type authn struct{}

func (authn) Authenticate(_ context.Context, tok string) (auth.Principal, error) {
	reg := []string{auth.ScopeReposRegister}
	switch tok {
	case "ann":
		return auth.Principal{Subject: "ann", RealmID: 1, Scopes: reg, TokenID: "dev1"}, nil
	case "ann2": // same subject, no register scope
		return auth.Principal{Subject: "ann", RealmID: 1, Scopes: []string{auth.ScopeRead}, TokenID: "dev2"}, nil
	case "bob":
		return auth.Principal{Subject: "bob", RealmID: 1, Scopes: reg, TokenID: "dev3"}, nil
	case "admin":
		return auth.Principal{Subject: "root", RealmID: 1, Scopes: []string{auth.ScopeAdmin}, TokenID: "adm"}, nil
	case "svc":
		return auth.Principal{Subject: "ann", RealmID: 1, Scopes: []string{auth.ScopeEventsWrite}, TokenID: "r1", RepoKey: repo}, nil
	case "readonly":
		return auth.Principal{Subject: "ann", RealmID: 1, Scopes: []string{auth.ScopeRead}, TokenID: "x"}, nil
	}
	return auth.Principal{}, auth.ErrInvalidToken
}

// clock is a fake clock safe for handlers to read while a test sets it.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) get() time.Time  { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) set(t time.Time) { c.mu.Lock(); c.t = t; c.mu.Unlock() }

type rig struct {
	h    http.Handler
	s    *fakeStore
	clk  *clock
	logs *bytes.Buffer
}

func setup(mode string) *rig {
	r := &rig{s: &fakeStore{canWrite: true, tokens: map[string]postgres.Token{
		"r1": {ID: "r1", Subject: "ann", Name: "relay:x:y", RepoKey: repo},
	}}, clk: &clock{t: t0}, logs: &bytes.Buffer{}}
	routes := relayapi.Routes(relayapi.Deps{
		Store: r.s, Log: slog.New(slog.NewTextHandler(r.logs, nil)), Mode: mode,
		PublicURL: "https://hq.example", Now: r.clk.get,
	})
	mux := http.NewServeMux()
	for _, rt := range routes {
		if rt.Public {
			mux.Handle(rt.Pattern, rt.Handler)
		} else {
			mux.Handle(rt.Pattern, auth.Middleware(authn{})(rt.Handler))
		}
	}
	r.h = mux
	return r
}

func (r *rig) do(method, path, tok, body string) (int, map[string]any, string) {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	rec := httptest.NewRecorder()
	r.h.ServeHTTP(rec, req)
	var m map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &m)
	return rec.Code, m, rec.Body.String()
}

func (r *rig) redeem(code string) (int, map[string]any, string) {
	return r.do("POST", "/v1/invites/redeem", "", `{"code":"`+code+`"}`)
}

func TestRedeemLive(t *testing.T) {
	r := setup("builtin")
	code, m, _ := r.redeem(liveCode)
	if code != 200 || m["subject"] != "ann" || m["team"] != "core" || m["server_url"] != "https://hq.example" ||
		m["expires_at"] != t0.Add(90*24*time.Hour).Format(time.RFC3339Nano) {
		t.Fatalf("%d %v", code, m)
	}
	dev := r.s.redeemed[0]
	tok, _ := m["token"].(string)
	if dev.Hash != builtin.Hash(tok) {
		t.Fatal("stored hash does not match returned token")
	}
	want := []string{auth.ScopeRead, auth.ScopeReposRegister, auth.ScopeTeamsJoin}
	got := slices.Clone(dev.Scopes)
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("scopes %v", dev.Scopes)
	}
}

func TestRedeemFailures(t *testing.T) {
	r := setup("builtin")
	r.s.redeemErrs = map[string]error{
		builtin.Hash("rhqi_BBBBBBBBBBBBBBBBBBBBBBBBBB"): postgres.ErrInviteUsed,
		builtin.Hash("rhqi_CCCCCCCCCCCCCCCCCCCCCCCCCC"): postgres.ErrInviteExpired,
		builtin.Hash("rhqi_DDDDDDDDDDDDDDDDDDDDDDDDDD"): postgres.ErrInviteRevoked,
	}
	for code, want := range map[string][2]any{
		"rhqi_BBBBBBBBBBBBBBBBBBBBBBBBBB": {410, "INVITE_USED"},
		"rhqi_CCCCCCCCCCCCCCCCCCCCCCCCCC": {410, "INVITE_EXPIRED"},
		"rhqi_DDDDDDDDDDDDDDDDDDDDDDDDDD": {410, "INVITE_REVOKED"},
		"rhqi_EEEEEEEEEEEEEEEEEEEEEEEEEE": {404, "INVITE_NOT_FOUND"},
		"garbage":                         {404, "INVITE_NOT_FOUND"},
	} {
		c, m, _ := r.redeem(code)
		if c != want[0] || m["code"] != want[1] {
			t.Errorf("%s: %d %v", code, c, m)
		}
	}
}

func TestRedeemOIDC(t *testing.T) {
	r := setup("oidc")
	if c, m, _ := r.redeem(liveCode); c != 409 || m["code"] != "MODE_UNSUPPORTED" {
		t.Fatalf("%d %v", c, m)
	}
}

func TestLimiterBadCodes(t *testing.T) {
	r := setup("builtin")
	limited := 0
	for range 50 {
		if c, _, _ := r.redeem("rhqi_EEEEEEEEEEEEEEEEEEEEEEEEEE"); c == 429 {
			limited++
		}
	}
	if limited == 0 {
		t.Fatal("no 429")
	}
	calls := r.s.redeemCall
	if c, _, _ := r.redeem(liveCode); c != 429 || r.s.redeemCall != calls {
		t.Fatalf("429 must not reach the store: %d", c)
	}
	r.clk.set(t0.Add(2 * time.Second))
	if c, _, _ := r.redeem(liveCode); c != 200 {
		t.Fatalf("after recovery: %d", c)
	}
}

func TestLimiterSuccessNeverCharges(t *testing.T) {
	r := setup("builtin")
	for i := range 30 {
		if c, _, _ := r.redeem(liveCode); c != 200 {
			t.Fatalf("redeem %d: %d", i, c)
		}
	}
}

func TestLimiterConcurrentBadCodes(t *testing.T) {
	const n, burst = 200, 20
	r := setup("builtin")
	// Every request is accounted for once it enters the store or gets its 429;
	// the store holds its callers until all n are, so none finishes early.
	var accounted atomic.Int64
	gate := make(chan struct{})
	account := func() {
		if accounted.Add(1) == n {
			close(gate)
		}
	}
	r.s.gate, r.s.enter = gate, account
	var wg sync.WaitGroup
	var limited atomic.Int64
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if c, _, _ := r.redeem("rhqi_EEEEEEEEEEEEEEEEEEEEEEEEEE"); c == 429 {
				limited.Add(1)
				account()
			}
		}()
	}
	wg.Wait()
	if r.s.redeemCall > burst || limited.Load() != int64(n-r.s.redeemCall) {
		t.Fatalf("store calls %d, 429s %d", r.s.redeemCall, limited.Load())
	}
}

func TestLimiterClockMovedBack(t *testing.T) {
	r := setup("builtin")
	bad := func() int { c, _, _ := r.redeem("rhqi_EEEEEEEEEEEEEEEEEEEEEEEEEE"); return c }
	for range 20 {
		bad()
	}
	r.clk.set(t0.Add(time.Second)) // 10 tokens back
	for range 10 {
		if c := bad(); c != 404 {
			t.Fatalf("want 404, got %d", c)
		}
	}
	r.clk.set(t0)
	if c := bad(); c != 429 {
		t.Fatalf("clock moved back: %d", c)
	}
	r.clk.set(t0.Add(time.Second)) // already credited once
	if c := bad(); c != 429 {
		t.Fatalf("extra refill: %d", c)
	}
}

func TestLimiterSuccessLeavesBucketUnchanged(t *testing.T) {
	r := setup("builtin")
	for range 20 {
		r.redeem("rhqi_EEEEEEEEEEEEEEEEEEEEEEEEEE")
	}
	r.clk.set(t0.Add(time.Second)) // 10 tokens back
	for range 10 {
		if c, _, _ := r.redeem(liveCode); c != 200 {
			t.Fatalf("good redeem: %d", c)
		}
	}
	for i := range 10 {
		if c, _, _ := r.redeem("rhqi_EEEEEEEEEEEEEEEEEEEEEEEEEE"); c != 404 {
			t.Fatalf("bad %d: %d", i, c)
		}
	}
	if c, _, _ := r.redeem("rhqi_EEEEEEEEEEEEEEEEEEEEEEEEEE"); c != 429 {
		t.Fatalf("want 429, got %d", c)
	}
}

func body() string { return `{"repo":"` + repo + `","clone_id":"` + cloneID + `"}` }

func TestMintOK(t *testing.T) {
	r := setup("builtin")
	c, m, _ := r.do("POST", "/v1/relay-tokens", "ann", body())
	if c != 201 || m["id"] == nil || m["token"] == nil {
		t.Fatalf("%d %v", c, m)
	}
	s := r.s.minted[0]
	if s.RepoKey != repo || s.ParentTokenID != "dev1" || s.Subject != "ann" ||
		s.Name != "relay:"+repo+":"+cloneID || !s.ExpiresAt.Equal(t0.Add(366*24*time.Hour)) ||
		!slices.Equal(s.Scopes, []string{auth.ScopeEventsWrite}) || s.Hash != builtin.Hash(m["token"].(string)) {
		t.Fatalf("stored %+v", s)
	}
}

func TestMintRefusals(t *testing.T) {
	r := setup("builtin")
	r.s.canWrite = false
	if c, m, _ := r.do("POST", "/v1/relay-tokens", "ann", body()); c != 403 || m["code"] != "REPO_NOT_REGISTERED" {
		t.Errorf("not registered: %d %v", c, m)
	}
	r.s.canWrite = true
	for _, b := range []string{
		`{"repo":"nope","clone_id":"` + cloneID + `"}`,
		`{"repo":"` + repo + `","clone_id":"c-short"}`,
		`{"repo":"` + repo + `"}`,
	} {
		if c, _, _ := r.do("POST", "/v1/relay-tokens", "ann", b); c != 422 {
			t.Errorf("%s: %d", b, c)
		}
	}
	if c, m, _ := r.do("POST", "/v1/relay-tokens", "readonly", body()); c != 403 || m["code"] != "INSUFFICIENT_SCOPE" {
		t.Errorf("scope: %d %v", c, m)
	}
	if c, _, _ := r.do("POST", "/v1/relay-tokens", "svc", body()); c != 403 {
		t.Errorf("repo-bound: %d", c)
	}
	if len(r.s.minted) != 0 {
		t.Error("nothing should be minted")
	}
}

func TestMintOIDC(t *testing.T) {
	r := setup("oidc")
	if c, m, _ := r.do("POST", "/v1/relay-tokens", "ann", body()); c != 409 || m["code"] != "MODE_UNSUPPORTED" {
		t.Fatalf("%d %v", c, m)
	}
}

func TestMintParentRevoked(t *testing.T) {
	r := setup("builtin")
	r.s.mintErr = postgres.ErrParentRevoked
	c, m, raw := r.do("POST", "/v1/relay-tokens", "ann", body())
	if c != 401 || m["code"] != "INVALID_TOKEN" || m["token"] != nil || strings.Contains(raw, "righq_pat_") {
		t.Fatalf("%d %s", c, raw)
	}
}

func TestDelete(t *testing.T) {
	for _, tc := range []struct {
		tok, id string
		want    int
	}{
		{"svc", "r1", 204},
		{"ann", "r1", 204},
		{"admin", "r1", 204},
		{"bob", "r1", 404},
		{"ann2", "r1", 404}, // same subject but no register scope
		{"admin", "adm-made", 404},
	} {
		r := setup("builtin")
		c, _, _ := r.do("DELETE", "/v1/relay-tokens/"+tc.id, tc.tok, "")
		if c != tc.want {
			t.Errorf("%s %s: %d want %d", tc.tok, tc.id, c, tc.want)
		}
		wantRevoked := []string{}
		if tc.want == 204 {
			wantRevoked = []string{tc.id}
		}
		if got := append([]string{}, r.s.revoked...); !slices.Equal(got, wantRevoked) {
			t.Errorf("%s %s: revoked %v want %v", tc.tok, tc.id, got, wantRevoked)
		}
	}
	r := setup("builtin")
	for range 2 {
		if c, _, _ := r.do("DELETE", "/v1/relay-tokens/r1", "ann", ""); c != 204 {
			t.Fatalf("repeat delete: %d", c)
		}
	}
}

func TestNoSecretsInResponsesOrLogs(t *testing.T) {
	const used, boom, dead = "rhqi_BBBBBBBBBBBBBBBBBBBBBBBBBB", "rhqi_EEEEEEEEEEEEEEEEEEEEEEEEEE", "rhqi_DDDDDDDDDDDDDDDDDDDDDDDDDD"
	r := setup("builtin")
	r.s.redeemErrs = map[string]error{
		builtin.Hash(used): postgres.ErrInviteUsed,
		builtin.Hash(boom): errors.New("db down"), // reaches httpx.StoreError, the log path
	}
	var out []string
	_, m, raw := r.redeem(liveCode)
	out = append(out, raw)
	secrets := []string{used, boom, dead, liveCode, builtin.Hash(liveCode)}
	if tok, _ := m["token"].(string); tok != "" {
		secrets = append(secrets, tok, builtin.Hash(tok))
	} else {
		t.Fatalf("no token in redeem response: %s", raw)
	}
	_, m, raw = r.do("POST", "/v1/relay-tokens", "ann", body())
	out = append(out, raw)
	if tok, _ := m["token"].(string); tok != "" {
		secrets = append(secrets, tok, builtin.Hash(tok))
	} else {
		t.Fatalf("no token in mint response: %s", raw)
	}
	for _, c := range []string{used, boom, dead} {
		_, _, raw := r.redeem(c)
		out = append(out, raw)
	}
	r.s.mintErr = errors.New("db down")
	_, _, raw = r.do("POST", "/v1/relay-tokens", "ann", body())
	out = append(out, raw)
	logs := r.logs.String()
	if n := strings.Count(logs, "store error"); n != 2 {
		t.Fatalf("want 2 store error log lines, got %d: %s", n, logs)
	}
	for _, c := range []string{used, boom, dead} {
		secrets = append(secrets, builtin.Hash(c))
	}
	// Issued tokens belong in their own response, so only hashes are checked there.
	var inResp []string
	for _, s := range secrets {
		if !strings.HasPrefix(s, "righq_pat_") && s != liveCode {
			inResp = append(inResp, s)
		}
	}
	for _, s := range secrets {
		if strings.Contains(logs, s) {
			t.Fatalf("leak of %s in logs: %s", s, logs)
		}
	}
	for _, s := range inResp {
		for _, o := range out {
			if strings.Contains(o, s) {
				t.Fatalf("leak of %s in %s", s, o)
			}
		}
	}
}
