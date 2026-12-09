package meapi_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/AindriuB/rig-eventlog"
	"github.com/AindriuB/rig-hq/internal/auth"
	"github.com/AindriuB/rig-hq/internal/meapi"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
)

var ctx = context.Background()

type authn struct{}

func (authn) Authenticate(_ context.Context, tok string) (auth.Principal, error) {
	rr := auth.ScopeReposRegister
	switch tok {
	case "ann": // member of team a
		return auth.Principal{Subject: "ann", RealmID: 1, Mode: "builtin", TokenID: "tok-ann",
			Scopes: []string{auth.ScopeRead, rr, auth.ScopeEventsWrite}}, nil
	case "bob": // member of nothing
		return auth.Principal{Subject: "bob", RealmID: 1, Mode: "builtin", Scopes: []string{auth.ScopeRead, rr}}, nil
	case "cat": // member of team b
		return auth.Principal{Subject: "cat", RealmID: 1, Scopes: []string{auth.ScopeRead, rr}}, nil
	case "reader":
		return auth.Principal{Subject: "ann", RealmID: 1, Scopes: []string{auth.ScopeRead, auth.ScopeEventsWrite}}, nil
	case "nosub":
		return auth.Principal{RealmID: 1, Scopes: []string{auth.ScopeRead, rr}}, nil
	case "admin":
		return auth.Principal{Subject: "ann", RealmID: 1, Scopes: []string{auth.ScopeAdmin}}, nil
	}
	return auth.Principal{}, auth.ErrInvalidToken
}

func server(t *testing.T) (*postgres.Store, http.Handler) {
	t.Helper()
	return serverUI(t, "")
}

func serverUI(t *testing.T, uiURL string) (*postgres.Store, http.Handler) {
	t.Helper()
	s := pgtest.New(t)
	for _, tm := range []string{"a", "b"} {
		if err := s.CreateTeam(ctx, 1, tm); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.AddMember(ctx, 1, "a", "ann"); err != nil {
		t.Fatal(err)
	}
	if err := s.AddMember(ctx, 1, "b", "cat"); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	for _, r := range meapi.Routes(meapi.Deps{Store: s, UIURL: uiURL, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}) {
		mux.Handle(r.Pattern, r.Handler)
	}
	return s, auth.Middleware(authn{})(mux)
}

func do(t *testing.T, h http.Handler, method, tok, path, body string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("%s: %v: %s", path, err, rec.Body)
	}
	return rec.Code, m
}

func reg(t *testing.T, h http.Handler, tok, body string) (int, map[string]any) {
	t.Helper()
	return do(t, h, "POST", tok, "/v1/repo-registrations", body)
}

func rowCount(t *testing.T, s *postgres.Store, repo string) int {
	t.Helper()
	ts, err := s.ListTeams(ctx, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, tm := range ts {
		for _, r := range tm.Repos {
			if r == repo {
				n++
			}
		}
	}
	return n
}

func TestMeIdentity(t *testing.T) {
	_, h := server(t)
	code, m := do(t, h, "GET", "ann", "/v1/me", "")
	if code != 200 || m["subject"] != "ann" || m["realm"] != 1.0 || m["mode"] != "builtin" {
		t.Fatalf("%d %v", code, m)
	}
	if !reflect.DeepEqual(m["scopes"], []any{"rig.events:write", "rig.read", "rig.repos:register"}) ||
		!reflect.DeepEqual(m["teams"], []any{"a"}) || !reflect.DeepEqual(m["join_requests"], []any{}) {
		t.Fatalf("%v", m)
	}
	if code, m := do(t, h, "GET", "admin", "/v1/me", ""); code != 403 || m["code"] != "INSUFFICIENT_SCOPE" {
		t.Fatalf("%d %v", code, m)
	}
	if code, m := do(t, h, "GET", "ann", "/v1/me?repo=bad", ""); code != 400 || m["code"] != "INVALID_PARAMETER" {
		t.Fatalf("%d %v", code, m)
	}
	if code, m := do(t, h, "GET", "ann", "/v1/me?x=1", ""); code != 400 || m["code"] != "UNKNOWN_PARAMETER" {
		t.Fatalf("%d %v", code, m)
	}
}

func TestMeRepoStates(t *testing.T) {
	s, h := server(t)
	state := func(tok, repo string) (string, any, any) {
		code, m := do(t, h, "GET", tok, "/v1/me?repo="+repo, "")
		if code != 200 {
			t.Fatalf("%d %v", code, m)
		}
		r := m["repo"].(map[string]any)
		return r["state"].(string), r["teams"], r["pending_team"]
	}
	if st, _, _ := state("ann", "h/x"); st != "not_registered" {
		t.Fatal(st)
	}
	// bob is no member: his request is pending and visible to him.
	reg(t, h, "bob", `{"repo":"h/x","team":"a"}`)
	if st, _, pt := state("bob", "h/x"); st != "pending" || pt != "a" {
		t.Fatal(st, pt)
	}
	if err := s.MapRepo(ctx, 1, "a", "h/y"); err != nil {
		t.Fatal(err)
	}
	if st, tm, _ := state("ann", "h/y"); st != "registered_empty" || !reflect.DeepEqual(tm, []any{"a"}) {
		t.Fatal(st, tm)
	}
	e := eventlog.Event{V: 1, ID: "01A", Seq: 1, Time: time.Now().UTC(), Actor: "a", Kind: eventlog.KindNote, Data: json.RawMessage(`{"text":"hi"}`)}
	if _, _, err := s.AppendEvents(ctx, 1, []postgres.EventRecord{{RepoKey: "h/y", TaskID: "t", CloneID: "c", Developer: "d", Event: e}}); err != nil {
		t.Fatal(err)
	}
	if st, _, _ := state("ann", "h/y"); st != "visible" {
		t.Fatal(st)
	}
	// Mapped only to team a: cat (team b) sees nothing and no team.
	if st, tm, _ := state("cat", "h/y"); st != "not_registered" || !reflect.DeepEqual(tm, []any{}) {
		t.Fatal(st, tm)
	}
}

func TestRegisterMemberMapped(t *testing.T) {
	_, h := server(t)
	code, m := reg(t, h, "ann", `{"repo":"h/x","team":"a"}`)
	if code != 201 || m["state"] != "mapped" || m["id"] == nil {
		t.Fatalf("%d %v", code, m)
	}
	if _, me := do(t, h, "GET", "ann", "/v1/me?repo=h/x", ""); me["repo"].(map[string]any)["state"] != "registered_empty" {
		t.Fatalf("%v", me)
	}
	code, m = reg(t, h, "ann", `{"repo":"h/x","team":"a"}`)
	if code != 200 || m["state"] != "mapped" {
		t.Fatalf("%d %v", code, m)
	}
}

func TestRegisterNonMemberPending(t *testing.T) {
	s, h := server(t)
	code, m := reg(t, h, "bob", `{"repo":"h/x","team":"a"}`)
	if code != 202 || m["state"] != "pending" || m["id"] == nil || m["approve_command"] != "rig-hq admin repo approve 'a' 'h/x'" {
		t.Fatalf("%d %v", code, m)
	}
	if n := rowCount(t, s, "h/x"); n != 0 {
		t.Fatalf("mapped %d", n)
	}
}

func TestRegisterNeedsScope(t *testing.T) {
	_, h := server(t)
	for _, tok := range []string{"reader", "admin"} {
		if code, m := reg(t, h, tok, `{"repo":"h/x","team":"a"}`); code != 403 || m["code"] != "INSUFFICIENT_SCOPE" {
			t.Fatalf("%s %d %v", tok, code, m)
		}
	}
}

func TestRegisterInvalid(t *testing.T) {
	_, h := server(t)
	for name, body := range map[string]string{
		"bad json": `{`, "unknown field": `{"repo":"h/x","team":"a","x":1}`,
		"bad key": `{"repo":"nope","team":"a"}`, "bad team": `{"repo":"h/x","team":"A!"}`,
		"too big":        `{"repo":"h/x","team":"a"}` + strings.Repeat(" ", 5000),
		"trailing brace": `{"repo":"h/x","team":"a"}}`, "trailing bracket": `{"repo":"h/x","team":"a"}]`,
		"two objects": `{"repo":"h/x","team":"a"}{}`,
	} {
		if code, m := reg(t, h, "ann", body); code != 422 || m["code"] != "INVALID_REGISTRATION" {
			t.Fatalf("%s: %d %v", name, code, m)
		}
	}
	if code, m := reg(t, h, "ann", `{"repo":"h/x","team":"zzz"}`); code != 404 || m["code"] != "TEAM_NOT_FOUND" {
		t.Fatalf("%d %v", code, m)
	}
}

func TestRegisterIgnoresBodyIdentity(t *testing.T) {
	s, h := server(t)
	for _, f := range []string{"subject", "realm", "teams"} {
		body := `{"repo":"h/x","team":"a","` + f + `":"cat"}`
		if code, _ := reg(t, h, "bob", body); code != 422 {
			t.Fatalf("%s: %d", f, code)
		}
	}
	if n := rowCount(t, s, "h/x"); n != 0 {
		t.Fatalf("mapped %d", n)
	}
}

func TestMeJoinRequests(t *testing.T) {
	s, h := server(t)
	for _, in := range []postgres.JoinInput{{Team: "b", Subject: "bob"}, {Team: "a", Subject: "bob"}, {Team: "a", Subject: "dan"}} {
		if _, err := s.RequestJoin(ctx, 1, in); err != nil {
			t.Fatal(err)
		}
	}
	_, m := do(t, h, "GET", "bob", "/v1/me", "")
	jr := m["join_requests"].([]any)
	if len(jr) != 2 || jr[0].(map[string]any)["team"] != "a" || jr[1].(map[string]any)["team"] != "b" || jr[0].(map[string]any)["requested_at"] == nil {
		t.Fatalf("%v", m)
	}
	if !reflect.DeepEqual(m["teams"], []any{}) {
		t.Fatalf("teams %v", m["teams"])
	}
	if _, err := s.ApproveJoinRequest(ctx, 1, "a", "bob", "root"); err != nil {
		t.Fatal(err)
	}
	_, m = do(t, h, "GET", "bob", "/v1/me", "")
	jr = m["join_requests"].([]any)
	if len(jr) != 1 || jr[0].(map[string]any)["team"] != "b" || !reflect.DeepEqual(m["teams"], []any{"a"}) {
		t.Fatalf("%v", m)
	}
}

func TestRegisterApproveCommandQuoted(t *testing.T) {
	_, h := server(t)
	code, m := reg(t, h, "bob", `{"repo":"h/x;id|$(y)'z","team":"a"}`)
	want := `rig-hq admin repo approve 'a' 'h/x;id|$(y)'\''z'`
	if code != 202 || m["approve_command"] != want {
		t.Fatalf("%d %v", code, m)
	}
}

// capture records what the handler passes to RegisterRepo.
type capture struct {
	meapi.Store
	in postgres.RegisterInput
}

func (c *capture) RegisterRepo(ctx context.Context, realm int64, in postgres.RegisterInput) (postgres.Registration, error) {
	c.in = in
	return c.Store.RegisterRepo(ctx, realm, in)
}

func TestRegisterRecordsTokenIdentity(t *testing.T) {
	s, _ := server(t)
	c := &capture{Store: s}
	mux := http.NewServeMux()
	for _, r := range meapi.Routes(meapi.Deps{Store: c, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}) {
		mux.Handle(r.Pattern, r.Handler)
	}
	h := auth.Middleware(authn{})(mux)
	reg(t, h, "ann", `{"repo":"h/x","team":"a"}`)
	if c.in.Subject != "ann" || c.in.TokenID == nil || *c.in.TokenID != "tok-ann" {
		t.Fatalf("%+v", c.in)
	}
	reg(t, h, "cat", `{"repo":"h/y","team":"b"}`)
	if c.in.Subject != "cat" || c.in.TokenID != nil {
		t.Fatalf("%+v", c.in)
	}
}

// A non-member must not learn that a repo is already mapped to a team.
func TestRegisterNonMemberMappedRepoStaysPending(t *testing.T) {
	s, h := server(t)
	if code, m := reg(t, h, "ann", `{"repo":"h/y","team":"a"}`); code != 201 {
		t.Fatalf("%d %v", code, m)
	}
	code, m := reg(t, h, "cat", `{"repo":"h/y","team":"a"}`)
	if code != 202 || m["state"] != "pending" || m["approve_command"] == nil {
		t.Fatalf("%d %v", code, m)
	}
	if code, m = reg(t, h, "ann", `{"repo":"h/y","team":"a"}`); code != 200 || m["state"] != "mapped" {
		t.Fatalf("%d %v", code, m)
	}
	if n := rowCount(t, s, "h/y"); n != 1 {
		t.Fatalf("mapped %d", n)
	}
}

func TestRegisterUnknownKeyField(t *testing.T) {
	_, h := server(t)
	code, m := reg(t, h, "ann", `{"repo":"h/x","team":"a","subject":"x","other":1}`)
	if code != 422 || m["code"] != "INVALID_REGISTRATION" || m["field"] != "subject" ||
		m["detail"] != "body must be one JSON object with only repo and team" {
		t.Fatalf("%d %v", code, m)
	}
	code, m = reg(t, h, "ann", `{"repo":"bad","team":"a"}`)
	if code != 422 || m["field"] != nil {
		t.Fatalf("%d %v", code, m)
	}
}

// fake is a Store whose calls are counted and whose RegisterRepo answers out.
type fake struct {
	meapi.Store
	calls int
	out   string
}

func (f *fake) TeamsOf(context.Context, int64, string) ([]string, error) {
	f.calls++
	return nil, nil
}

func (f *fake) PendingJoinRequests(context.Context, int64, string) ([]postgres.JoinRequest, error) {
	f.calls++
	return nil, nil
}

func (f *fake) RegisterRepo(context.Context, int64, postgres.RegisterInput) (postgres.Registration, error) {
	f.calls++
	return postgres.Registration{Outcome: f.out}, nil
}

func fakeHandler(f *fake) http.Handler {
	mux := http.NewServeMux()
	for _, r := range meapi.Routes(meapi.Deps{Store: f, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}) {
		mux.Handle(r.Pattern, r.Handler)
	}
	return auth.Middleware(authn{})(mux)
}

func TestMeEmptySubject(t *testing.T) {
	f := &fake{}
	code, m := do(t, fakeHandler(f), "GET", "nosub", "/v1/me", "")
	if code != 403 || m["code"] != "INVALID_PRINCIPAL" || f.calls != 0 {
		t.Fatalf("%d %v calls=%d", code, m, f.calls)
	}
}

func TestRegisterUnknownOutcome(t *testing.T) {
	for _, out := range []string{postgres.OutcomeRejected, "", "bogus"} {
		code, m := reg(t, fakeHandler(&fake{out: out}), "ann", `{"repo":"h/x","team":"a"}`)
		if code != 500 || m["code"] != "INTERNAL" {
			t.Fatalf("%q: %d %v", out, code, m)
		}
	}
	code, m := reg(t, fakeHandler(&fake{out: postgres.OutcomeAlreadyMapped}), "ann", `{"repo":"h/x","team":"a"}`)
	if code != 200 || m["state"] != "mapped" {
		t.Fatalf("%d %v", code, m)
	}
}

func TestMeTeamsSorted(t *testing.T) {
	s, h := server(t)
	if err := s.AddMember(ctx, 1, "b", "ann"); err != nil {
		t.Fatal(err)
	}
	_, m := do(t, h, "GET", "ann", "/v1/me", "")
	if !reflect.DeepEqual(m["teams"], []any{"a", "b"}) {
		t.Fatalf("teams %v", m["teams"])
	}
}

func TestMeUIURL(t *testing.T) {
	_, h := serverUI(t, "https://ui.example/")
	_, m := do(t, h, "GET", "ann", "/v1/me?repo=github.com/o/r", "")
	if m["ui_url"] != "https://ui.example/?repo=github.com%2Fo%2Fr" {
		t.Fatalf("%v", m)
	}
	if _, m := do(t, h, "GET", "ann", "/v1/me", ""); m["ui_url"] != nil {
		t.Fatalf("no repo: %v", m)
	}
	_, h = server(t)
	if _, m := do(t, h, "GET", "ann", "/v1/me?repo=github.com/o/r", ""); m["ui_url"] != nil {
		t.Fatalf("no UIURL: %v", m)
	}
}
