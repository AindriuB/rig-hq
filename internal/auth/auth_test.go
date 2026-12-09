package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type fakeAuth struct {
	p   Principal
	err error
	got string
}

func (f *fakeAuth) Authenticate(_ context.Context, token string) (Principal, error) {
	f.got = token
	return f.p, f.err
}

func do(t *testing.T, a Authenticator, h http.Handler, target, authz string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest("GET", target, nil)
	if authz != "" {
		r.Header.Set("Authorization", authz)
	}
	w := httptest.NewRecorder()
	Middleware(a)(h).ServeHTTP(w, r)
	return w
}

var ok200 = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })

func code(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	if ct := w.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Fatalf("content type %q", ct)
	}
	var b map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &b); err != nil {
		t.Fatal(err)
	}
	if b["status"] != float64(w.Code) || b["detail"] == "" || b["detail"] == nil {
		t.Fatalf("problem body %s", w.Body)
	}
	c, _ := b["code"].(string)
	return c
}

func TestMissingOrWrongSchemeOrEmptyToken(t *testing.T) {
	for _, authz := range []string{"", "Basic abc", "Bearer", "Bearer   ", "Token abc"} {
		t.Run(authz, func(t *testing.T) {
			w := do(t, &fakeAuth{}, ok200, "/", authz)
			if w.Code != 401 || w.Header().Get("WWW-Authenticate") != `Bearer realm="righq"` || code(t, w) != "UNAUTHENTICATED" {
				t.Fatalf("got %d %q %s", w.Code, w.Header().Get("WWW-Authenticate"), w.Body)
			}
		})
	}
}

func TestSchemeCaseInsensitive(t *testing.T) {
	f := &fakeAuth{p: Principal{Subject: "s"}}
	w := do(t, f, ok200, "/", "bEaReR tok")
	if w.Code != 200 || f.got != "tok" {
		t.Fatalf("got %d token %q", w.Code, f.got)
	}
}

func TestInvalidToken(t *testing.T) {
	f := &fakeAuth{err: fmt.Errorf("lookup: %w", ErrInvalidToken)}
	w := do(t, f, ok200, "/", "Bearer secret-tok")
	if w.Code != 401 || w.Header().Get("WWW-Authenticate") != `Bearer realm="righq", error="invalid_token"` || code(t, w) != "INVALID_TOKEN" {
		t.Fatalf("got %d %q %s", w.Code, w.Header().Get("WWW-Authenticate"), w.Body)
	}
	if strings.Contains(w.Body.String(), "secret-tok") {
		t.Fatal("token leaked in body")
	}
}

func TestOtherErrorIsUnavailable(t *testing.T) {
	w := do(t, &fakeAuth{err: errors.New("db down")}, ok200, "/", "Bearer tok")
	if w.Code != 503 || w.Header().Get("WWW-Authenticate") != "" || code(t, w) != "AUTH_UNAVAILABLE" {
		t.Fatalf("got %d %q %s", w.Code, w.Header().Get("WWW-Authenticate"), w.Body)
	}
}

func TestQueryTokenIgnored(t *testing.T) {
	f := &fakeAuth{}
	w := do(t, f, ok200, "/?access_token=abc&token=abc", "")
	if w.Code != 401 || f.got != "" {
		t.Fatalf("got %d token %q", w.Code, f.got)
	}
}

func TestFromContextAfterMiddleware(t *testing.T) {
	want := Principal{Subject: "alice", RealmID: DefaultRealmID, Scopes: []string{ScopeRead}, Mode: "builtin", TokenID: "t1"}
	var got Principal
	var found bool
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got, found = FromContext(r.Context()) })
	do(t, &fakeAuth{p: want}, h, "/", "Bearer tok")
	if !found || got.Subject != "alice" || got.TokenID != "t1" || got.RealmID != 1 {
		t.Fatalf("got %+v %v", got, found)
	}
	if _, ok := FromContext(context.Background()); ok {
		t.Fatal("empty context has principal")
	}
}

func TestHasScopeExact(t *testing.T) {
	p := Principal{Scopes: []string{ScopeRead}}
	if !p.HasScope(ScopeRead) || p.HasScope("rig") || p.HasScope("rig.rea") || p.HasScope(ScopeAdmin) || (Principal{}).HasScope("") {
		t.Fatal("HasScope not exact")
	}
}

func TestRequireScope(t *testing.T) {
	h := RequireScope(ScopeAdmin, ok200)
	deny := do(t, &fakeAuth{p: Principal{Scopes: []string{ScopeRead}}}, h, "/", "Bearer t")
	want := `Bearer realm="righq", error="insufficient_scope", scope="rig.admin"`
	if deny.Code != 403 || deny.Header().Get("WWW-Authenticate") != want || code(t, deny) != "INSUFFICIENT_SCOPE" {
		t.Fatalf("got %d %q %s", deny.Code, deny.Header().Get("WWW-Authenticate"), deny.Body)
	}
	allow := do(t, &fakeAuth{p: Principal{Scopes: []string{ScopeAdmin}}}, h, "/", "Bearer t")
	if allow.Code != 200 {
		t.Fatalf("got %d", allow.Code)
	}
}

func TestUnavailableRetryAfter(t *testing.T) {
	w := do(t, &fakeAuth{err: errors.New("store down")}, ok200, "/x", "Bearer abc")
	if w.Code != 503 || code(t, w) != "AUTH_UNAVAILABLE" || w.Header().Get("Retry-After") != "5" {
		t.Fatalf("%d %v", w.Code, w.Header())
	}
	w = do(t, &fakeAuth{err: fmt.Errorf("x: %w", ErrInvalidToken)}, ok200, "/x", "Bearer abc")
	if w.Code != 401 || w.Header().Get("Retry-After") != "" {
		t.Fatalf("%d %v", w.Code, w.Header())
	}
}

func TestScopeNamesOrgCost(t *testing.T) {
	if ScopeReadOrg != "rig.read:org" || ScopeCostRead != "rig.cost:read" {
		t.Fatal(ScopeReadOrg, ScopeCostRead)
	}
}

func TestScopeNamesWrite(t *testing.T) {
	if ScopeReposRegister != "rig.repos:register" || ScopeTeamsJoin != "rig.teams:join" || ScopeNoticesWrite != "rig.notices:write" {
		t.Fatal(ScopeReposRegister, ScopeTeamsJoin, ScopeNoticesWrite)
	}
}

func guardCall(t *testing.T, pattern, id string, p *Principal) (int, string, bool) {
	called := false
	h := RepoGuard(pattern, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
	r := httptest.NewRequest("GET", "/x", nil)
	r.SetPathValue("id", id)
	if p != nil {
		r = r.WithContext(context.WithValue(r.Context(), ctxKey{}, *p))
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	c := ""
	if w.Code == http.StatusForbidden {
		c = code(t, w)
	}
	return w.Code, c, called
}

func TestRepoGuardBound(t *testing.T) {
	p := &Principal{RepoKey: "h/r", TokenID: "me", Scopes: []string{ScopeReposRegister}}
	for _, tc := range []struct {
		pattern, id string
		allow       bool
	}{
		{"GET /v1/me", "", false},
		{"POST /v1/repo-registrations", "", false},
		{"DELETE /v1/relay-tokens/{id}", "other", false},
		{"POST /v1/events", "", true},
		{"DELETE /v1/relay-tokens/{id}", "me", true},
	} {
		status, c, called := guardCall(t, tc.pattern, tc.id, p)
		if called != tc.allow || (!tc.allow && (status != 403 || c != "REPO_TOKEN_RESTRICTED")) {
			t.Errorf("%s id=%s: status=%d code=%s called=%v", tc.pattern, tc.id, status, c, called)
		}
	}
}

func TestRepoGuardUnboundAndAnonymous(t *testing.T) {
	for _, p := range []*Principal{{TokenID: "me"}, nil} {
		for _, pat := range []string{"GET /v1/me", "POST /v1/repo-registrations", "DELETE /v1/relay-tokens/{id}"} {
			if _, _, called := guardCall(t, pat, "other", p); !called {
				t.Errorf("%s: next not called for %+v", pat, p)
			}
		}
	}
}
