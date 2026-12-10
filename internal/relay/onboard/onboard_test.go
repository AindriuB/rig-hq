package onboard

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const goodCode = "rhqi_ABCDEFGHIJKLMNOPQRSTUVWXYZ234567"

func hexOf(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }

func TestParseInvite(t *testing.T) {
	srv, code, err := ParseInvite("https://Rig.Local/#" + goodCode)
	if err != nil || srv != "https://rig.local" || code != goodCode {
		t.Fatalf("got %q %q %v", srv, code, err)
	}
}

func TestParseInviteRejects(t *testing.T) {
	bad := []string{
		"https://rig.local",
		"https://rig.local#",
		"https://rig.local#xxxx_ABCDEFGHIJKLMNOPQRSTUVWXYZ234567",
		"https://rig.local#rhqi_SHORT",
		"https://rig.local#rhqi_abcdefghijklmnopqrstuvwxyz",
	}
	for _, in := range bad {
		_, _, err := ParseInvite(in)
		if err == nil {
			t.Errorf("%q: want error", in)
			continue
		}
		if i := strings.Index(in, "#"); i >= 0 && len(in[i+1:]) > 3 && strings.Contains(err.Error(), in[i+1:]) {
			t.Errorf("%q: error leaks the code: %v", in, err)
		}
	}
}

type seen struct {
	method, path, query, auth, body string
}

func server(t *testing.T, status int, resp string, got *seen) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		*got = seen{r.Method, r.URL.Path, r.URL.RawQuery, r.Header.Get("Authorization"), string(b)}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, resp)
	}))
}

func client(url string) *Client {
	return &Client{Server: url, Token: func(context.Context) (string, error) { return "tok-secret", nil }}
}

func TestClientRequests(t *testing.T) {
	ctx := context.Background()
	exp := "2030-01-02T03:04:05Z"
	var s seen

	ts := server(t, 200, `{"token":"dev","subject":"a","team":"t","server_url":"https://x","expires_at":"`+exp+`"}`, &s)
	r, err := client(ts.URL).Redeem(ctx, goodCode)
	ts.Close()
	if err != nil || r.Token != "dev" || r.Team != "t" || r.ExpiresAt.Year() != 2030 {
		t.Fatalf("redeem %+v %v", r, err)
	}
	if s.method != "POST" || s.path != "/v1/invites/redeem" || s.auth != "" || s.body != `{"code":"`+goodCode+`"}` {
		t.Fatalf("redeem sent %+v", s)
	}

	ts = server(t, 200, `{"subject":"a","mode":"builtin","scopes":["rig.read"],"teams":["t"],"join_requests":[{"team":"u"}],"repo":{"key":"h/r","state":"pending","teams":[],"pending_team":"u"},"ui_url":"https://ui"}`, &s)
	m, err := client(ts.URL).Me(ctx, "h/r")
	ts.Close()
	if err != nil || m.Repo == nil || m.Repo.PendingTeam != "u" || m.JoinRequests[0].Team != "u" || m.UIURL != "https://ui" {
		t.Fatalf("me %+v %v", m, err)
	}
	if s.method != "GET" || s.path != "/v1/me" || s.query != "repo=h%2Fr" || s.auth != "Bearer tok-secret" {
		t.Fatalf("me sent %+v", s)
	}

	ts = server(t, 202, `{"approve_command":"rig-hq admin repo approve 't' 'h/r'"}`, &s)
	o, err := client(ts.URL).Register(ctx, "t", "h/r")
	ts.Close()
	if err != nil || o.Status != 202 || !strings.Contains(o.ApproveCommand, "approve") {
		t.Fatalf("register %+v %v", o, err)
	}
	if s.method != "POST" || s.auth != "Bearer tok-secret" || s.path != "/v1/repo-registrations" || s.body != `{"repo":"h/r","team":"t"}` || s.auth == "" {
		t.Fatalf("register sent %+v", s)
	}

	ts = server(t, 200, `{"state":"member"}`, &s)
	o, err = client(ts.URL).Join(ctx, "t")
	ts.Close()
	if err != nil || o.Status != 200 || s.method != "POST" || s.auth != "Bearer tok-secret" || s.path != "/v1/join-requests" || s.body != `{"team":"t"}` {
		t.Fatalf("join %+v %v %+v", o, err, s)
	}

	ts = server(t, 201, `{"id":"i1","token":"svc","expires_at":"`+exp+`"}`, &s)
	st, err := client(ts.URL).MintServiceToken(ctx, "h/r", "c-1")
	ts.Close()
	if err != nil || st.ID != "i1" || st.Token != "svc" || s.method != "POST" || s.auth != "Bearer tok-secret" || s.path != "/v1/relay-tokens" || s.body != `{"clone_id":"c-1","repo":"h/r"}` {
		t.Fatalf("mint %+v %v %+v", st, err, s)
	}

	for _, code := range []int{204, 404} {
		ts = server(t, code, ``, &s)
		err = client(ts.URL).RevokeServiceToken(ctx, "i1")
		ts.Close()
		var ae *APIError
		if (code == 204) != (err == nil) || (code == 404 && (!errors.As(err, &ae) || ae.Status != 404)) || s.method != "DELETE" || s.path != "/v1/relay-tokens/i1" || s.auth == "" {
			t.Fatalf("revoke %d: %v %+v", code, err, s)
		}
	}
}

func TestClientErrors(t *testing.T) {
	ctx := context.Background()
	var s seen
	ts := server(t, 410, `{"code":"INVITE_USED","detail":"used"}`, &s)
	_, err := client(ts.URL).Redeem(ctx, goodCode)
	var ae *APIError
	if !errors.As(err, &ae) || ae.Status != 410 || ae.Code != "INVITE_USED" {
		t.Fatalf("got %v", err)
	}
	ts.Close()

	if _, err := client(ts.URL).Me(ctx, ""); !errors.Is(err, ErrUnreachable) {
		t.Fatalf("closed server: %v", err)
	}
}

// Every failure path must hide the bearer, the invite code and their hashes,
// even when a hostile server echoes them.
func TestNoSecretsInErrorsOrReports(t *testing.T) {
	ctx := context.Background()
	secrets := []string{"tok-secret", goodCode}
	echo := strings.Join([]string{"tok-secret", goodCode, hexOf("tok-secret"), hexOf(goodCode)}, " ")
	body, _ := json.Marshal(map[string]string{"code": "X", "detail": echo})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(403)
		_, _ = w.Write(body)
	}))
	c := client(ts.URL)
	var errs []error
	_, e := c.Redeem(ctx, goodCode) // sends no bearer, so it cannot know the token
	errs = append(errs, e)
	_, e = c.Me(ctx, "h/r")
	errs = append(errs, e)
	_, e = c.Register(ctx, "t", "h/r")
	errs = append(errs, e)
	_, e = c.Join(ctx, "t")
	errs = append(errs, e)
	_, e = c.MintServiceToken(ctx, "h/r", "c-1")
	errs = append(errs, e)
	errs = append(errs, c.RevokeServiceToken(ctx, "i"))
	ts.Close()
	_, e = c.Redeem(ctx, goodCode)
	errs = append(errs, e)
	_, e = c.Me(ctx, "")
	errs = append(errs, e)

	check := func(what, s string) {
		for _, sec := range secrets {
			for _, bad := range []string{sec, hexOf(sec)} {
				if strings.Contains(s, bad) {
					t.Errorf("%s leaks %q: %s", what, bad[:6], s)
				}
			}
		}
	}
	for i, e := range errs {
		if e == nil {
			t.Fatalf("path %d: want error", i)
		}
		if i == 0 || i == 6 {
			secrets = []string{goodCode}
		} else {
			secrets = []string{"tok-secret", goodCode}
		}
		check("error", e.Error())
		rep := NewReport(Facts{Command: CmdInstall, Cred: CredOK, Unreachable: e, SyncError: e.Error()})
		j, _ := json.Marshal(rep)
		check("json", string(j))
		check("text", Text(rep))
	}
}

var (
	now  = time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	team = "A"
)

func me(state, pending string, joins ...string) *Me {
	m := &Me{Subject: "dev", Repo: &RepoView{State: state, PendingTeam: pending}}
	for _, j := range joins {
		m.JoinRequests = append(m.JoinRequests, JoinRequest{Team: j})
	}
	return m
}

func base(cmd string, m *Me) Facts {
	return Facts{Command: cmd, Now: now, Repo: "h/r", Team: team, Cred: CredOK, Me: m, ServiceTokenPresent: true, ServiceInstalled: true, ServiceRunning: true, CheckpointAtHead: true}
}

func TestDeriveTable(t *testing.T) {
	cases := []struct {
		name  string
		f     Facts
		state string
		exit  int
	}{
		{"sign in missing", func() Facts { f := base(CmdInstall, nil); f.Cred = CredMissing; return f }(), StateSignInRequired, 4},
		{"sign in lacks read", func() Facts { f := base(CmdStatus, nil); f.Cred = CredNoRead; return f }(), StateSignInRequired, 4},
		{"approval repo", base(CmdInstall, me("pending", team)), StateApprovalRequired, 3},
		{"approval join", base(CmdInstall, me("not_registered", "", team)), StateApprovalRequired, 3},
		{"not installed", func() Facts {
			f := base(CmdStatus, me("visible", ""))
			f.ServiceTokenPresent, f.ServiceInstalled = false, false
			return f
		}(), StateNotInstalled, 7},
		{"sync failed install", func() Facts { f := base(CmdInstall, me("visible", "")); f.SyncFailed = true; return f }(), StateSyncFailed, 5},
		{"status not running", func() Facts { f := base(CmdStatus, me("visible", "")); f.ServiceRunning = false; return f }(), StateSyncFailed, 5},
		{"ready", base(CmdInstall, me("visible", "")), StateReady, 0},
		{"ready empty", base(CmdInstall, me("registered_empty", "")), StateReadyEmpty, 0},
		{"visible behind head", func() Facts { f := base(CmdStatus, me("visible", "")); f.CheckpointAtHead = false; return f }(), StateNotVisible, 6},
		{"not registered after attempt", func() Facts {
			f := base(CmdInstall, me("not_registered", ""))
			f.RegistrationAttempted = true
			return f
		}(), StateNotVisible, 6},
		{"mint refused", func() Facts {
			f := base(CmdInstall, me("not_registered", ""))
			f.ServiceTokenPresent, f.MintRefused = false, true
			return f
		}(), StateNotVisible, 6},
		{"mint refused on registered_empty", func() Facts {
			f := base(CmdInstall, me("registered_empty", ""))
			f.ServiceTokenPresent, f.MintRefused, f.LocalEvents = false, true, 0
			return f
		}(), StateNotVisible, 6},
		{"mint refused with old token, visible", func() Facts {
			f := base(CmdInstall, me("visible", ""))
			f.ServiceTokenPresent, f.MintRefused, f.CheckpointAtHead = true, true, true
			return f
		}(), StateNotVisible, 6},
		{"mint refused with old token, registered_empty", func() Facts {
			f := base(CmdInstall, me("registered_empty", ""))
			f.ServiceTokenPresent, f.MintRefused, f.LocalEvents = true, true, 0
			return f
		}(), StateNotVisible, 6},
	}
	for _, c := range cases {
		if r := Derive(c.f); r.State != c.state || r.Exit != c.exit {
			t.Errorf("%s: got %s/%d want %s/%d", c.name, r.State, r.Exit, c.state, c.exit)
		}
	}
}

func TestDeriveOrdering(t *testing.T) {
	f := base(CmdInstall, me("not_registered", "", team))
	f.SyncFailed = true
	if r := Derive(f); r.State != StateApprovalRequired {
		t.Errorf("join request vs sync_failed: %s", r.State)
	}
	for _, m := range []*Me{nil, me("visible", ""), me("registered_empty", "")} {
		f := base(CmdInstall, m)
		f.ServiceTokenPresent, f.ServiceInstalled = false, false
		if r := Derive(f); r.State == StateNotInstalled {
			t.Errorf("install returned not_installed")
		}
	}
	f = base(CmdInstall, me("registered_empty", ""))
	f.LocalEvents = 4
	r := Derive(f)
	if r.State != StateNotVisible || len(r.NextAction) != 1 || r.NextAction[0] != "rig relay install --from-start" {
		t.Errorf("registered_empty with events: %+v", r)
	}
	f = base(CmdInstall, nil)
	f.Unreachable = errors.New("HQ unreachable: boom")
	r = Derive(f)
	rep := NewReport(f)
	if r.State != StateSyncFailed || r.Exit != 5 || rep.Error != "HQ unreachable: boom" {
		t.Errorf("unreachable: %+v %q", r, rep.Error)
	}
}

func TestDeriveApprovalCommands(t *testing.T) {
	f := base(CmdInstall, me("pending", team, team))
	f.Me.Subject = "o'neil"
	f.Repo = "h/r'x"
	r := Derive(f)
	want := []string{
		`rig-hq admin join approve A 'o'\''neil'`,
		`rig-hq admin repo approve 'A' 'h/r'\''x'`,
	}
	if len(r.NextAction) != 2 || r.NextAction[0] != want[0] || r.NextAction[1] != want[1] {
		t.Errorf("both: %q", r.NextAction)
	}
	if r := Derive(base(CmdInstall, me("pending", team))); len(r.NextAction) != 1 || !strings.Contains(r.NextAction[0], "repo approve") {
		t.Errorf("repo only: %q", r.NextAction)
	}
	if r := Derive(base(CmdInstall, me("not_registered", "", team))); len(r.NextAction) != 1 || !strings.Contains(r.NextAction[0], "join approve") {
		t.Errorf("join only: %q", r.NextAction)
	}
}

func TestReportShape(t *testing.T) {
	f := base(CmdStatus, me("visible", ""))
	f.Server = "https://rig.local"
	f.CredExpires = now.Add(3 * 24 * time.Hour)
	f.ServiceTokenExpires = now.Add(10 * 24 * time.Hour)
	f.LastAck = now
	b, _ := json.Marshal(NewReport(f))
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	for _, k := range []string{"state", "repo", "server", "subject", "team", "credential", "service_token", "service", "last_ack"} {
		if _, ok := m[k]; !ok {
			t.Errorf("missing %s in %s", k, b)
		}
	}
	for _, k := range []string{"join_request", "ui_url", "error"} {
		if _, ok := m[k]; ok {
			t.Errorf("%s should be omitted: %s", k, b)
		}
	}
	if m["credential"].(map[string]any)["state"] != "expiring" {
		t.Errorf("credential: %s", b)
	}
	if na, _ := m["next_action"].([]any); len(na) != 1 || na[0] != "rig relay install" {
		t.Errorf("expiring token should warn: %s", b)
	}

}

func TestReportNoWarningWhenFar(t *testing.T) {
	f := base(CmdStatus, me("visible", ""))
	f.ServiceTokenExpires = now.Add(200 * 24 * time.Hour)
	b, _ := json.Marshal(NewReport(f))
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	if _, ok := m["next_action"]; ok {
		t.Errorf("next_action should be omitted: %s", b)
	}
}

// A failed token fetch keeps its cause in the chain and its message scrubbed.
func TestCredentialErrorKeepsCause(t *testing.T) {
	cause := errors.New("refresh failed for " + hexOf("x"))
	c := &Client{Server: "http://127.0.0.1:1", Token: func(context.Context) (string, error) { return "", cause }}
	_, err := c.Me(context.Background(), "")
	if !errors.Is(err, cause) {
		t.Fatalf("cause lost: %v", err)
	}
	if strings.Contains(err.Error(), hexOf("x")) {
		t.Fatalf("message not scrubbed: %v", err)
	}
}
