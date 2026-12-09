package joinapi_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"

	"github.com/AindriuB/rig-hq/internal/auth"
	"github.com/AindriuB/rig-hq/internal/joinapi"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
)

var ctx = context.Background()

type authn struct{}

func (authn) Authenticate(_ context.Context, tok string) (auth.Principal, error) {
	j := []string{auth.ScopeTeamsJoin}
	switch tok {
	case "ann":
		return auth.Principal{Subject: "ann", RealmID: 1, Scopes: j, TokenID: "t1"}, nil
	case "mem":
		return auth.Principal{Subject: "mem", RealmID: 1, Scopes: j}, nil
	case "odd":
		return auth.Principal{Subject: "o'brien smith", RealmID: 1, Scopes: j}, nil
	case "read":
		return auth.Principal{Subject: "ann", RealmID: 1, Scopes: []string{auth.ScopeRead}}, nil
	case "admin":
		return auth.Principal{Subject: "ann", RealmID: 1, Scopes: []string{auth.ScopeAdmin}}, nil
	}
	return auth.Principal{}, auth.ErrInvalidToken
}

func server(t *testing.T) (*postgres.Store, http.Handler) {
	t.Helper()
	s := pgtest.New(t)
	if err := s.CreateTeam(ctx, 1, "core"); err != nil {
		t.Fatal(err)
	}
	if err := s.AddMember(ctx, 1, "core", "mem"); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	for _, r := range joinapi.Routes(joinapi.Deps{Store: s, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}) {
		mux.Handle(r.Pattern, r.Handler)
	}
	return s, auth.Middleware(authn{})(mux)
}

func post(h http.Handler, tok, body string) (int, map[string]any) {
	req := httptest.NewRequest("POST", "/v1/join-requests", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var m map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &m)
	return rec.Code, m
}

func TestNonMemberGetsPending(t *testing.T) {
	s, h := server(t)
	code, m := post(h, "ann", `{"team":"core"}`)
	if code != 202 || m["state"] != "pending" || m["id"] == nil ||
		m["approve_command"] != "rig-hq admin join approve core ann" ||
		m["reject_command"] != "rig-hq admin join reject core ann" {
		t.Fatalf("%d %v", code, m)
	}
	teams, err := s.TeamsOf(ctx, 1, "ann")
	if err != nil || len(teams) != 0 {
		t.Fatalf("membership changed: %v %v", teams, err)
	}
}

func TestRepeatSameIDAndMemberNoRow(t *testing.T) {
	s, h := server(t)
	_, a := post(h, "ann", `{"team":"core"}`)
	code, b := post(h, "ann", `{"team":"core"}`)
	if code != 202 || a["id"] != b["id"] {
		t.Fatalf("%d %v %v", code, a, b)
	}
	code, m := post(h, "mem", `{"team":"core"}`)
	if code != 200 || m["state"] != "member" || m["team"] != "core" {
		t.Fatalf("%d %v", code, m)
	}
	rows, err := s.PendingJoinRequests(ctx, 1, "mem")
	if err != nil || len(rows) != 0 {
		t.Fatalf("%v %v", rows, err)
	}
}

func TestScopeRequired(t *testing.T) {
	_, h := server(t)
	for _, tok := range []string{"read", "admin"} {
		code, m := post(h, tok, `{"team":"core"}`)
		if code != 403 || m["code"] != "INSUFFICIENT_SCOPE" {
			t.Fatalf("%s: %d %v", tok, code, m)
		}
	}
}

func TestInvalidAndUnknown(t *testing.T) {
	_, h := server(t)
	for _, b := range []string{`{`, `{"team":"core","x":1}`, `{"team":"Bad Name"}`, `{}`,
		`{"team":"core"}{"team":"core"}`, `{"team":"` + strings.Repeat("a", 5000) + `"}`,
		`{"team":"core"}` + strings.Repeat(" ", 5000)} {
		code, m := post(h, "ann", b)
		if code != 422 || m["code"] != "INVALID_JOIN_REQUEST" {
			t.Fatalf("%.30s: %d %v", b, code, m)
		}
	}
	code, m := post(h, "ann", `{"team":"nope"}`)
	if code != 404 || m["code"] != "TEAM_NOT_FOUND" {
		t.Fatalf("%d %v", code, m)
	}
}

func TestIdentityFieldsRejected(t *testing.T) {
	_, h := server(t)
	for _, f := range []string{"subject", "requested_by", "realm", "teams"} {
		code, m := post(h, "ann", `{"team":"core","`+f+`":"x"}`)
		if code != 422 || m["code"] != "INVALID_JOIN_REQUEST" {
			t.Fatalf("%s: %d %v", f, code, m)
		}
	}
}

func TestCommandShellSafe(t *testing.T) {
	_, h := server(t)
	_, m := post(h, "odd", `{"team":"core"}`)
	cmd, _ := m["approve_command"].(string)
	out, err := exec.Command("sh", "-c", `printf '%s\n' `+strings.TrimPrefix(cmd, "")).Output()
	if err != nil {
		t.Fatal(err)
	}
	words := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	if len(words) != 6 || words[5] != "o'brien smith" {
		t.Fatalf("%q from %q", words, cmd)
	}
}

func TestUnknownKeyField(t *testing.T) {
	_, h := server(t)
	code, m := post(h, "ann", `{"team":"core","subject":"x","other":1}`)
	if code != 422 || m["code"] != "INVALID_JOIN_REQUEST" || m["field"] != "subject" {
		t.Fatalf("%d %v", code, m)
	}
}
