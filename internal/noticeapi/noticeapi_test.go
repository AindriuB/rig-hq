package noticeapi_test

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

	"github.com/AindriuB/rig-hq/internal/auth"
	"github.com/AindriuB/rig-hq/internal/noticeapi"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
	"github.com/jackc/pgx/v5"
)

var ctx = context.Background()

type authn struct{}

func (authn) Authenticate(_ context.Context, tok string) (auth.Principal, error) {
	w, r := auth.ScopeNoticesWrite, auth.ScopeRead
	switch tok {
	case "sdk": // publisher in sdk
		return auth.Principal{Subject: "sam", RealmID: 1, Scopes: []string{w}, TokenID: "t1"}, nil
	case "api": // reader+acker in api
		return auth.Principal{Subject: "ann", RealmID: 1, Scopes: []string{r, w}}, nil
	case "apiread": // rig.read only
		return auth.Principal{Subject: "ann", RealmID: 1, Scopes: []string{r}}, nil
	case "ui":
		return auth.Principal{Subject: "uma", RealmID: 1, Scopes: []string{r, w}}, nil
	case "loner": // in no team
		return auth.Principal{Subject: "lou", RealmID: 1, Scopes: []string{r, w}}, nil
	case "multi": // in sdk and ui
		return auth.Principal{Subject: "mia", RealmID: 1, Scopes: []string{r, w}}, nil
	case "pub": // publisher in api (posts to api)
		return auth.Principal{Subject: "pat", RealmID: 1, Scopes: []string{w}}, nil
	case "orgread": // org-wide reader, also in api
		return auth.Principal{Subject: "ann", RealmID: 1, Scopes: []string{r, w, auth.ScopeReadOrg}}, nil
	case "admin":
		return auth.Principal{Subject: "root", RealmID: 1, Scopes: []string{auth.ScopeAdmin}}, nil
	}
	return auth.Principal{}, auth.ErrInvalidToken
}

func mkTopic(t *testing.T, s *postgres.Store, name string) {
	t.Helper()
	sqlExec(t, `insert into topics (realm_id, name) values (1,$1)`, name)
}

// fixtureConn is a direct connection to the database setup created.
var fixtureConn *pgx.Conn

// sqlExec runs a fixture statement.
func sqlExec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := fixtureConn.Exec(ctx, sql, args...); err != nil {
		t.Fatal(err)
	}
}

func setup(t *testing.T) (*postgres.Store, http.Handler) {
	t.Helper()
	dsn := pgtest.DSN(t)
	s := pgtest.Open(t, dsn)
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	var err error
	if fixtureConn, err = pgx.Connect(ctx, dsn); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { fixtureConn.Close(ctx) })
	for _, tm := range []string{"sdk", "api", "ui"} {
		if err := s.CreateTeam(ctx, 1, tm); err != nil {
			t.Fatal(err)
		}
	}
	for tm, subs := range map[string][]string{"sdk": {"sam", "mia"}, "api": {"ann", "pat"}, "ui": {"uma", "mia"}} {
		for _, sub := range subs {
			if err := s.AddMember(ctx, 1, tm, sub); err != nil {
				t.Fatal(err)
			}
		}
	}
	mux := http.NewServeMux()
	for _, r := range noticeapi.Routes(noticeapi.Deps{Store: s, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}) {
		mux.Handle(r.Pattern, r.Handler)
	}
	return s, auth.Middleware(authn{})(mux)
}

func do(t *testing.T, h http.Handler, tok, method, path, body string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var m map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &m)
	return rec.Code, m
}

func publish(t *testing.T, h http.Handler, title string) string {
	t.Helper()
	code, m := do(t, h, "pub", "POST", "/v1/notices", `{"audience":["api"],"title":"`+title+`"}`)
	if code != 201 {
		t.Fatalf("publish: %d %v", code, m)
	}
	return m["id"].(string)
}

func ids(m map[string]any) []string {
	var out []string
	for _, it := range m["items"].([]any) {
		out = append(out, it.(map[string]any)["id"].(string))
	}
	return out
}

func TestVisibleToAudienceOnly(t *testing.T) { // AC1, AC6
	_, h := setup(t)
	code, m := do(t, h, "pub", "POST", "/v1/notices", `{"audience":["api"],"title":"bump","body":"b","subject":{"repo":"github.com/o/r","version":"2"}}`)
	if code != 201 {
		t.Fatalf("%d %v", code, m)
	}
	code, m = do(t, h, "api", "GET", "/v1/notices?since=0", "")
	items := m["items"].([]any)
	if code != 200 || len(items) != 1 {
		t.Fatalf("api: %d %v", code, m)
	}
	it := items[0].(map[string]any)
	if !reflect.DeepEqual(it["audience"], []any{"api"}) || it["sender"] != "pat" || !reflect.DeepEqual(it["to"], []any{"team/api"}) || !reflect.DeepEqual(it["via"], []any{"team/api"}) || it["acked_at"] != nil {
		t.Fatalf("item %v", it)
	}
	if _, has := it["subject"].(map[string]any)["dependency"]; has {
		t.Fatalf("empty subject field present: %v", it["subject"])
	}
	_, m = do(t, h, "ui", "GET", "/v1/notices", "")
	if len(m["items"].([]any)) != 0 {
		t.Fatalf("ui saw %v", m)
	}
	if !reflect.DeepEqual(m["addresses"], []any{"team/ui"}) {
		t.Fatalf("ui addresses: %v", m["addresses"])
	}
	for _, body := range []string{`{"title":"x","audience":["api"],"sender":"x"}`, `{"title":"x","audience":["api"],"realm":2}`, `{"title":"x","teams":["api"]}`} {
		if code, _ := do(t, h, "pub", "POST", "/v1/notices", body); code != 422 {
			t.Errorf("%s: %d", body, code)
		}
	}
}

func TestPaging(t *testing.T) { // AC2
	_, h := setup(t)
	var want []string
	for _, ti := range []string{"a", "b", "c"} {
		want = append(want, publish(t, h, ti))
	}
	var got []string
	since := "0"
	for i := 0; i < 5; i++ {
		_, m := do(t, h, "api", "GET", "/v1/notices?limit=2&since="+since, "")
		page := ids(m)
		_, again := do(t, h, "api", "GET", "/v1/notices?limit=2&since="+since, "")
		if !reflect.DeepEqual(page, ids(again)) {
			t.Fatal("replay differs")
		}
		got = append(got, page...)
		n := m["next_since"].(float64)
		if len(page) == 0 {
			if sc, _ := json.Marshal(n); string(sc) != since {
				t.Fatalf("empty next_since %v want %s", n, since)
			}
			break
		}
		b, _ := json.Marshal(n)
		since = string(b)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
	if code, _ := do(t, h, "api", "GET", "/v1/notices?since=-1", ""); code != 400 {
		t.Fatalf("since=-1: %d", code)
	}
}

func TestVisibilityPerRequest(t *testing.T) { // AC3
	s, h := setup(t)
	id := publish(t, h, "x")
	if err := s.RemoveMember(ctx, 1, "api", "ann"); err != nil {
		t.Fatal(err)
	}
	_, m := do(t, h, "api", "GET", "/v1/notices", "")
	if len(ids(m)) != 0 {
		t.Fatalf("still visible: %v", m)
	}
	if code, _ := do(t, h, "api", "POST", "/v1/notices/"+id+"/ack", ""); code != 404 {
		t.Fatalf("ack: %d", code)
	}
}

func TestAck(t *testing.T) { // AC4
	_, h := setup(t)
	id := publish(t, h, "x")
	code, first := do(t, h, "api", "POST", "/v1/notices/"+id+"/ack", `{"task":"t-1"}`)
	if code != 201 || first["task"] != "t-1" {
		t.Fatalf("first: %d %v", code, first)
	}
	code, again := do(t, h, "api", "POST", "/v1/notices/"+id+"/ack", "")
	if code != 200 || again["acked_at"] != first["acked_at"] {
		t.Fatalf("repeat: %d %v", code, again)
	}
	_, m := do(t, h, "api", "GET", "/v1/notices", "")
	if m["items"].([]any)[0].(map[string]any)["acked_at"] == nil {
		t.Fatal("acked_at not shown")
	}
	c1, outsider := do(t, h, "ui", "POST", "/v1/notices/"+id+"/ack", "")
	c2, unknown := do(t, h, "ui", "POST", "/v1/notices/nope/ack", "")
	if c1 != 404 || c2 != 404 || !reflect.DeepEqual(outsider, unknown) || outsider["code"] != "NOT_FOUND" {
		t.Fatalf("outsider %d %v unknown %d %v", c1, outsider, c2, unknown)
	}
	code, m = do(t, h, "apiread", "POST", "/v1/notices/"+id+"/ack", "")
	if code != 403 || m["code"] != "INSUFFICIENT_SCOPE" {
		t.Fatalf("read only: %d %v", code, m)
	}
}

func TestPublishRules(t *testing.T) { // AC5
	s, h := setup(t)
	mkTopic(t, s, "live")
	code, m := do(t, h, "apiread", "POST", "/v1/notices", `{"title":"x"}`)
	if code != 403 || m["code"] != "INSUFFICIENT_SCOPE" {
		t.Fatalf("read: %d %v", code, m)
	}
	if code, m = do(t, h, "admin", "POST", "/v1/notices", `{"title":"x"}`); code != 403 || m["code"] != "INSUFFICIENT_SCOPE" {
		t.Fatalf("admin: %d %v", code, m)
	}
	if code, m = do(t, h, "loner", "POST", "/v1/notices", `{"title":"x","audience":["api"]}`); code != 403 || m["code"] != "NOT_A_TEAM_MEMBER" {
		t.Fatalf("loner: %d %v", code, m)
	}
	// Non-member and missing team give byte-identical 403s.
	var bodies []string
	for _, aud := range []string{"api", "ghost"} {
		req := httptest.NewRequest("POST", "/v1/notices", strings.NewReader(`{"title":"x","to":["team/`+aud+`"]}`))
		req.Header.Set("Authorization", "Bearer sdk")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 403 {
			t.Fatalf("%s: %d", aud, rec.Code)
		}
		bodies = append(bodies, rec.Body.String())
	}
	if bodies[0] != bodies[1] {
		t.Fatalf("403 bodies differ: %q %q", bodies[0], bodies[1])
	}
	// "audience":[] with "to" is accepted; the 201 body carries to.
	if code, m = do(t, h, "sdk", "POST", "/v1/notices", `{"title":"x","audience":[],"to":["team/sdk"]}`); code != 201 || !reflect.DeepEqual(m["to"], []any{"team/sdk"}) {
		t.Fatalf("audience [] with to: %d %v", code, m)
	}
	if code, m = do(t, h, "loner", "POST", "/v1/notices", `{"title":"x","to":["topic/live"]}`); code != 201 {
		t.Fatalf("loner to topic: %d %v", code, m)
	}
	// Single-team sender: empty audience is their own team.
	if code, m = do(t, h, "sdk", "POST", "/v1/notices", `{"title":"self"}`); code != 201 {
		t.Fatalf("default audience: %d %v", code, m)
	}
	cases := []struct{ tok, body, code string }{
		{"multi", `{"title":"x"}`, "AUDIENCE_REQUIRED"},
		{"sdk", `{"title":"","audience":["api"]}`, "INVALID_NOTICE"},
		{"sdk", `{"title":"a\u0007b","audience":["api"]}`, "INVALID_NOTICE"},
		{"sdk", `{"title":"x","audience":["Bad Name"]}`, "INVALID_NOTICE"},
		{"sdk", `{"title":"x","audience":["api"],"subject":{"repo":"not a key"}}`, "INVALID_NOTICE"},
		{"sdk", `{"title":"x","body":"` + strings.Repeat("a", 8193) + `"}`, "INVALID_NOTICE"},
		{"sdk", `not json`, "INVALID_NOTICE"},
		{"sdk", `{"title":"` + strings.Repeat("a", 201) + `"}`, "INVALID_NOTICE"},
		{"sdk", `{"title":"x","audience":[` + strings.TrimSuffix(strings.Repeat(`"api",`, 21), ",") + `]}`, "INVALID_NOTICE"},
		{"sdk", `{"title":"x","to":[` + strings.TrimSuffix(strings.Repeat(`"team/sdk",`, 21), ",") + `]}`, "INVALID_NOTICE"},
		{"sdk", `{"title":"x","to":["team/sdk"],"audience":["sdk"]}`, "INVALID_NOTICE"},
		{"sdk", `{"title":"x","to":["team/sdk","nope"]}`, "INVALID_ADDRESS"},
		{"sdk", `{"title":"x","to":["topic/nope"]}`, "UNKNOWN_TOPIC"},
		{"sdk", `{"title":"x","subject":{"task":"` + strings.Repeat("a", 201) + `"}}`, "INVALID_NOTICE"},
		{"sdk", `{"title":"x"}` + strings.Repeat(" ", 64<<10), "INVALID_NOTICE"},
	}
	for _, c := range cases {
		code, m := do(t, h, c.tok, "POST", "/v1/notices", c.body)
		if code != 422 || m["code"] != c.code {
			t.Errorf("%.40s: %d %v want %s", c.body, code, m["code"], c.code)
		}
	}
	// INVALID_ADDRESS names the bad entry in field.
	if code, m := do(t, h, "sdk", "POST", "/v1/notices", `{"title":"x","to":["team/sdk","nope"]}`); code != 422 || m["field"] != "nope" {
		t.Errorf("invalid address field: %d %v", code, m)
	}
	// {"audience":[]} alone: own team for a single-team sender, required for a multi-team one.
	if code, m := do(t, h, "sdk", "POST", "/v1/notices", `{"title":"x","audience":[]}`); code != 201 || !reflect.DeepEqual(m["to"], []any{"team/sdk"}) {
		t.Errorf("empty audience single-team: %d %v", code, m)
	}
	if code, m := do(t, h, "multi", "POST", "/v1/notices", `{"title":"x","audience":[]}`); code != 422 || m["code"] != "AUDIENCE_REQUIRED" {
		t.Errorf("empty audience multi-team: %d %v", code, m)
	}
}

func TestInboxParamsAndAckBody(t *testing.T) {
	_, h := setup(t)
	id := publish(t, h, "x")
	for _, p := range []string{"limit=0", "limit=501", "since=abc", "bogus=1"} {
		if code, _ := do(t, h, "api", "GET", "/v1/notices?"+p, ""); code != 400 {
			t.Errorf("%s: %d", p, code)
		}
	}
	if code, m := do(t, h, "api", "POST", "/v1/notices/"+id+"/ack", `{"task":"t","extra":1}`); code != 422 {
		t.Errorf("ack unknown field: %d %v", code, m)
	}
	if code, m := do(t, h, "api", "POST", "/v1/notices/"+id+"/ack", `{"task":"a\u0007b"}`); code != 422 || m["code"] != "INVALID_ACK" {
		t.Errorf("ack control char: %d %v", code, m)
	}
}

func TestTimestampsAreUTC(t *testing.T) { // AC7
	old := time.Local
	time.Local = time.FixedZone("X", 5*3600)
	defer func() { time.Local = old }()
	_, h := setup(t)
	_, pub := do(t, h, "pub", "POST", "/v1/notices", `{"audience":["api"],"title":"t"}`)
	id := pub["id"].(string)
	_, ack := do(t, h, "api", "POST", "/v1/notices/"+id+"/ack", `{}`)
	_, inbox := do(t, h, "api", "GET", "/v1/notices", "")
	it := inbox["items"].([]any)[0].(map[string]any)
	for name, v := range map[string]any{"publish created_at": pub["created_at"], "ack acked_at": ack["acked_at"],
		"inbox created_at": it["created_at"], "inbox acked_at": it["acked_at"]} {
		s, _ := v.(string)
		if !strings.HasSuffix(s, "Z") {
			t.Errorf("%s not UTC: %q", name, s)
		}
	}
	if ack["acked_at"] != it["acked_at"] {
		t.Errorf("acked_at differs: %v vs %v", ack["acked_at"], it["acked_at"])
	}
}

func TestTopicsAddressesAndSingleRead(t *testing.T) { // AC5, AC6, AC7
	s, h := setup(t)
	mkTopic(t, s, "dep/sdk")
	sqlExec(t, `insert into topic_subscriptions (realm_id, topic, subject) values (1,'dep/sdk','uma')`)
	// Published by sdk to its own team and the topic.
	code, m := do(t, h, "sdk", "POST", "/v1/notices", `{"title":"t","to":["topic/dep/sdk","team/sdk"]}`)
	if code != 201 {
		t.Fatalf("publish: %d %v", code, m)
	}
	// ui subscriber sees it once, with only the topic in to/audience.
	_, m = do(t, h, "ui", "GET", "/v1/notices", "")
	it := m["items"].([]any)[0].(map[string]any)
	if len(m["items"].([]any)) != 1 || !reflect.DeepEqual(it["to"], []any{"topic/dep/sdk"}) ||
		!reflect.DeepEqual(it["via"], []any{"topic/dep/sdk"}) || !reflect.DeepEqual(it["audience"], []any{}) ||
		!reflect.DeepEqual(m["addresses"], []any{"team/ui", "topic/dep/sdk"}) {
		t.Fatalf("ui inbox: %v", m)
	}
}

func TestSingleAddressRead(t *testing.T) { // AC6
	s, h := setup(t)
	mkTopic(t, s, "dep/sdk")
	_, m := do(t, h, "sdk", "POST", "/v1/notices", `{"title":"t","to":["topic/dep/sdk","team/sdk"]}`)
	id := m["id"].(string)
	var code int
	// api is not subscribed: not in inbox, but reads the address and acks.
	_, m = do(t, h, "api", "GET", "/v1/notices", "")
	if len(m["items"].([]any)) != 0 {
		t.Fatalf("api inbox: %v", m)
	}
	code, m = do(t, h, "api", "GET", "/v1/notices?address=topic/dep/sdk&since=0", "")
	if code != 200 || len(m["items"].([]any)) != 1 || m["items"].([]any)[0].(map[string]any)["id"] != id ||
		!reflect.DeepEqual(m["items"].([]any)[0].(map[string]any)["via"], []any{"topic/dep/sdk"}) {
		t.Fatalf("topic read: %d %v", code, m)
	}
	if code, m = do(t, h, "api", "GET", "/v1/notices?address=topic/nope", ""); code != 404 || m["code"] != "UNKNOWN_TOPIC" {
		t.Fatalf("unknown topic read: %d %v", code, m)
	}
}

func TestTeamAddressReadAuthorization(t *testing.T) { // AC6, AC7
	s, h := setup(t)
	mkTopic(t, s, "dep/sdk")
	_, m := do(t, h, "sdk", "POST", "/v1/notices", `{"title":"t","to":["topic/dep/sdk","team/sdk"]}`)
	id := m["id"].(string)
	if code, _ := do(t, h, "api", "POST", "/v1/notices/"+id+"/ack", ""); code != 201 {
		t.Fatalf("topic ack: %d", code)
	}
	var code int
	// Team reads: member ok, non-member and missing team identical 403.
	if code, _ = do(t, h, "multi", "GET", "/v1/notices?address=team/sdk", ""); code != 200 {
		t.Fatalf("member read: %d", code)
	}
	c1, b1 := do(t, h, "api", "GET", "/v1/notices?address=team/sdk", "")
	c2, b2 := do(t, h, "api", "GET", "/v1/notices?address=team/ghost", "")
	if c1 != 403 || c2 != 403 || !reflect.DeepEqual(b1, b2) {
		t.Fatalf("403s: %d %v / %d %v", c1, b1, c2, b2)
	}
	// Org-wide reader: any team, 404 only for a never-seen name; inbox carries own addresses.
	if code, m = do(t, h, "orgread", "GET", "/v1/notices?address=team/sdk", ""); code != 200 || len(m["items"].([]any)) != 1 {
		t.Fatalf("org read: %d %v", code, m)
	}
	if code, m = do(t, h, "orgread", "GET", "/v1/notices?address=team/ghost", ""); code != 404 || m["code"] != "UNKNOWN_TEAM" {
		t.Fatalf("org ghost: %d %v", code, m)
	}
	_, m = do(t, h, "orgread", "GET", "/v1/notices", "")
	if !reflect.DeepEqual(m["addresses"], []any{"team/api"}) || len(m["items"].([]any)) != 1 ||
		!reflect.DeepEqual(m["items"].([]any)[0].(map[string]any)["via"], []any{}) {
		t.Fatalf("org inbox: %v", m)
	}
	if code, _ = do(t, h, "api", "GET", "/v1/notices?address=team/api&bogus=1", ""); code != 400 {
		t.Fatalf("extra param: %d", code)
	}
}

func TestOrgReaderReadsDeletedTeamAndAcks(t *testing.T) { // AC6, AC7
	_, h := setup(t)
	id := publish(t, h, "x")
	sqlExec(t, `delete from team_members where team='api'`)
	sqlExec(t, `delete from teams where name='api'`)
	code, m := do(t, h, "orgread", "GET", "/v1/notices?address=team/api&since=0", "")
	if code != 200 || len(m["items"].([]any)) != 1 {
		t.Fatalf("deleted team read: %d %v", code, m)
	}
	if code, _ = do(t, h, "orgread", "POST", "/v1/notices/"+id+"/ack", ""); code != 201 {
		t.Fatalf("org ack: %d", code)
	}
}
