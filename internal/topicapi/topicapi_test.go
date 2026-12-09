package topicapi_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/auth"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
	"github.com/AindriuB/rig-hq/internal/topicapi"
)

type fake struct {
	teams   []string
	topics  []postgres.Topic
	live    map[string]bool
	self    map[string]bool
	team    map[string]string // "team/topic" -> by
	writes  int
	gotSub  string
	gotTms  []string
	teamErr error // returned by SubscribeTeam/UnsubscribeTeam when set
}

func (f *fake) TeamsOf(_ context.Context, _ int64, _ string) ([]string, error) { return f.teams, nil }
func (f *fake) ListTopics(_ context.Context, _ int64, sub string, teams []string) ([]postgres.Topic, error) {
	f.gotSub, f.gotTms = sub, teams
	return f.topics, nil
}
func (f *fake) check(topic string) error {
	f.writes++
	if !f.live[topic] {
		return postgres.ErrUnknownTopic
	}
	return nil
}
func (f *fake) SubscribeSelf(_ context.Context, _ int64, topic, _ string) error {
	if err := f.check(topic); err != nil {
		return err
	}
	f.self[topic] = true
	return nil
}
func (f *fake) UnsubscribeSelf(_ context.Context, _ int64, topic, _ string) error {
	if err := f.check(topic); err != nil {
		return err
	}
	delete(f.self, topic)
	return nil
}
func (f *fake) SubscribeTeam(_ context.Context, _ int64, team, topic, by string) error {
	if f.teamErr != nil {
		return f.teamErr
	}
	if err := f.check(topic); err != nil {
		return err
	}
	if _, ok := f.team[team+"/"+topic]; !ok {
		f.team[team+"/"+topic] = by
	}
	return nil
}
func (f *fake) UnsubscribeTeam(_ context.Context, _ int64, team, topic string) error {
	if f.teamErr != nil {
		return f.teamErr
	}
	if err := f.check(topic); err != nil {
		return err
	}
	delete(f.team, team+"/"+topic)
	return nil
}

type authn struct{}

func (authn) Authenticate(_ context.Context, tok string) (auth.Principal, error) {
	switch tok {
	case "ro":
		return auth.Principal{Subject: "ann", RealmID: 1, Scopes: []string{auth.ScopeRead}}, nil
	case "wo":
		return auth.Principal{Subject: "ann", RealmID: 1, Scopes: []string{auth.ScopeNoticesWrite}}, nil
	case "t":
	default:
		return auth.Principal{}, auth.ErrInvalidToken
	}
	return auth.Principal{Subject: "ann", RealmID: 1, Scopes: []string{auth.ScopeRead, auth.ScopeNoticesWrite}}, nil
}

func newFake() *fake {
	return &fake{teams: []string{"api"}, live: map[string]bool{"a": true, "a/b": true},
		self: map[string]bool{}, team: map[string]string{}}
}

func handler(f *fake) http.Handler {
	mux := http.NewServeMux()
	for _, r := range topicapi.Routes(topicapi.Deps{Store: f, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}) {
		mux.Handle(r.Pattern, r.Handler)
	}
	return auth.Middleware(authn{})(mux)
}

func do(h http.Handler, method, path string) (int, string) {
	req := httptest.NewRequest(method, path, nil)
	req.Header.Set("Authorization", "Bearer t")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func TestRoutes(t *testing.T) {
	rs := topicapi.Routes(topicapi.Deps{Store: newFake()})
	var got []string
	for _, r := range rs {
		got = append(got, r.Pattern)
	}
	want := []string{"GET /v1/topics", "PUT /v1/me/topics/{name...}", "DELETE /v1/me/topics/{name...}",
		"PUT /v1/teams/{team}/topics/{name...}", "DELETE /v1/teams/{team}/topics/{name...}"}
	if !slices.Equal(got, want) {
		t.Fatalf("patterns %v", got)
	}
	h := handler(newFake())
	for _, c := range []struct{ tok, method, path string }{
		{"ro", "PUT", "/v1/me/topics/a"}, {"ro", "DELETE", "/v1/me/topics/a"},
		{"ro", "PUT", "/v1/teams/api/topics/a"}, {"ro", "DELETE", "/v1/teams/api/topics/a"},
		{"wo", "GET", "/v1/topics"},
	} {
		req := httptest.NewRequest(c.method, c.path, nil)
		req.Header.Set("Authorization", "Bearer "+c.tok)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%v: %d", c, rec.Code)
		}
	}
}

func TestIdempotentWrites(t *testing.T) {
	f := newFake()
	h := handler(f)
	for _, c := range [][2]string{
		{"PUT", "/v1/me/topics/a/b"}, {"PUT", "/v1/me/topics/a/b"},
		{"DELETE", "/v1/me/topics/a/b"}, {"DELETE", "/v1/me/topics/a/b"},
		{"PUT", "/v1/teams/api/topics/a"}, {"PUT", "/v1/teams/api/topics/a"},
		{"DELETE", "/v1/teams/api/topics/a"}, {"DELETE", "/v1/teams/api/topics/a"},
	} {
		if code, body := do(h, c[0], c[1]); code != 204 || body != "" {
			t.Fatalf("%v: %d %q", c, code, body)
		}
	}
}

func TestInvalidNameNoWrite(t *testing.T) {
	f := newFake()
	h := handler(f)
	for _, n := range []string{"", "A", "a/", "a/b/c/d/e"} {
		for _, p := range []string{"/v1/me/topics/", "/v1/teams/api/topics/"} {
			for _, m := range []string{"PUT", "DELETE"} {
				code, body := do(h, m, p+n)
				if code != 404 || !strings.Contains(body, "UNKNOWN_TOPIC") {
					t.Fatalf("%s %s%q: %d %s", m, p, n, code, body)
				}
			}
		}
	}
	if f.writes != 0 {
		t.Fatalf("store writes: %d", f.writes)
	}
}

func TestTeamMembership(t *testing.T) {
	f := newFake()
	h := handler(f)
	c1, b1 := do(h, "PUT", "/v1/teams/other/topics/a")    // exists, not a member
	c2, b2 := do(h, "PUT", "/v1/teams/ghost/topics/a")    // missing team
	c3, b3 := do(h, "PUT", "/v1/teams/ghost/topics/nope") // missing team and topic
	if c1 != 403 || c2 != 403 || c3 != 403 || b1 != b2 || b2 != b3 || !strings.Contains(b1, "NOT_A_TEAM_MEMBER") {
		t.Fatalf("%d %s | %d %s | %d %s", c1, b1, c2, b2, c3, b3)
	}
	if code, body := do(h, "PUT", "/v1/teams/api/topics/nope"); code != 404 || !strings.Contains(body, "UNKNOWN_TOPIC") {
		t.Fatalf("%d %s", code, body)
	}
	if code, body := do(h, "DELETE", "/v1/me/topics/nope"); code != 404 || !strings.Contains(body, "UNKNOWN_TOPIC") {
		t.Fatalf("%d %s", code, body)
	}
}

func TestTeamVanishesMidRequest(t *testing.T) {
	f := newFake()
	h := handler(f)
	_, want := do(h, "PUT", "/v1/teams/other/topics/a") // the non-member 403
	f.teamErr = postgres.ErrNotFound
	for _, m := range []string{"PUT", "DELETE"} {
		if code, body := do(h, m, "/v1/teams/api/topics/a"); code != 403 || body != want {
			t.Fatalf("%s: %d %s, want 403 %s", m, code, body, want)
		}
	}
}

func TestTeamStoreUnknownTopic(t *testing.T) {
	f := newFake()
	h := handler(f)
	f.teamErr = postgres.ErrUnknownTopic
	for _, m := range []string{"PUT", "DELETE"} {
		if code, body := do(h, m, "/v1/teams/api/topics/a"); code != 404 || !strings.Contains(body, "UNKNOWN_TOPIC") {
			t.Fatalf("%s: %d %s", m, code, body)
		}
	}
}

func TestTeamSubscribeRecordsSubject(t *testing.T) {
	f := newFake()
	if code, _ := do(handler(f), "PUT", "/v1/teams/api/topics/a"); code != 204 {
		t.Fatal(code)
	}
	if f.team["api/a"] != "ann" {
		t.Fatalf("by = %q", f.team["api/a"])
	}
}

func TestList(t *testing.T) {
	f := newFake()
	f.topics = []postgres.Topic{
		{Name: "a", CreatedAt: time.Date(2026, 1, 2, 3, 4, 5, 600, time.FixedZone("x", 3600)), Self: true, Teams: []string{"api"}},
		{Name: "b", CreatedAt: time.Unix(0, 0)},
	}
	code, body := do(handler(f), "GET", "/v1/topics")
	if code != 200 {
		t.Fatal(code, body)
	}
	want := `{"items":[{"name":"a","created_at":"2026-01-02T02:04:05.0000006Z","subscribed":{"self":true,"teams":["api"]}},` +
		`{"name":"b","created_at":"1970-01-01T00:00:00Z","subscribed":{"self":false,"teams":[]}}]}`
	if !strings.Contains(body, want) {
		t.Fatalf("body %s", body)
	}
	if f.gotSub != "ann" || !slices.Equal(f.gotTms, []string{"api"}) {
		t.Fatalf("store got %q %v", f.gotSub, f.gotTms)
	}
}
