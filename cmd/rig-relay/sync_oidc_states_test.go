package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// scanFailRig syncs as ienvRig does but fails the local-events scan, whose
// cursor lives in a scratch directory.
const scanFailRig = `#!/bin/sh
case "$1" in
workflow) echo '{"workflow":{"name":"kit-loop","version":3}}';;
events) while [ $# -gt 0 ]; do [ "$1" = --cursor-file ] && CF="$2"; shift; done
  case "$CF" in *rig-relay-scan*) exit 1;; esac
  [ -f "$CF" ] && exit 0
  echo c0 > "$CF"
  echo '{"format":1,"event":{"id":"e1","kind":"note"},"task":{"id":"t-1"}}';;
esac
exit 0
`

const syncFailRig = "#!/bin/sh\ncase \"$1\" in\nworkflow) echo '{\"workflow\":{\"name\":\"kit-loop\",\"version\":3}}';;\nevents) exit 1;;\nesac\nexit 0\n"

func TestInstallSyncFailedScan(t *testing.T) { // AC1
	cases := []struct {
		name     string
		rig      string
		code     int
		state    string
		wantUnit bool
	}{
		{"sync and scan fail", syncFailRig, 5, "sync_failed", true},
		{"sync ok, scan fails", scanFailRig, 1, "error", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newIenv(t)
			e.login()
			e.hq.repoState = "registered_empty"
			e.write(filepath.Join(e.bin, "rig"), c.rig)
			code, r, _, errOut := e.installJSON("")
			if code != c.code || r.State != c.state {
				t.Fatalf("exit %d state %q, want %d %s: %s", code, r.State, c.code, c.state, errOut)
			}
			if _, err := os.Stat(e.machineUnit()); (err == nil) != c.wantUnit {
				t.Errorf("unit written: %v", err)
			}
		})
	}
}

// oidcIssuer is an issuer whose token endpoint is token. A nil token answers
// discovery only.
func oidcIssuer(t *testing.T, token http.HandlerFunc) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"issuer": srv.URL, "authorization_endpoint": srv.URL + "/auth", "token_endpoint": srv.URL + "/token",
			"jwks_uri": srv.URL + "/jwks",
		})
	})
	if token != nil {
		mux.HandleFunc("/token", token)
	}
	return srv
}

func tokenErr(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		w.Write([]byte(body))
	}
}

func dropConn(w http.ResponseWriter, r *http.Request) {
	c, _, _ := w.(http.Hijacker).Hijack()
	c.Close()
}

// storeOIDC stores an OIDC developer credential whose access token has expired.
func (e *ienv) storeOIDC(issuer, refresh string) {
	e.t.Helper()
	b, _ := json.Marshal(credential{Kind: "oidc", Issuer: issuer, ClientID: "relay", Access: "old-access", Refresh: refresh, Expiry: time.Now().Add(-time.Hour)})
	e.setK(e.server, string(b))
}

func TestOIDCSignIn(t *testing.T) { // AC2
	closed := httptest.NewServer(http.NotFoundHandler())
	closedURL := closed.URL
	closed.Close()
	const refresh = "REFRESH-sentinel-1"
	type tc struct {
		name   string
		issuer func(t *testing.T) string
		refTok string
		code   int
		state  string
		cred   string
		// statusCode and statusState differ when nothing is installed
		statusCode  int
		statusState string
	}
	url := func(h http.HandlerFunc) func(*testing.T) string {
		return func(t *testing.T) string { return oidcIssuer(t, h).URL }
	}
	cases := []tc{
		{"no refresh token", url(nil), "", 4, "sign_in_required", "expired", 4, "sign_in_required"},
		{"invalid_grant", url(tokenErr(400, `{"error":"invalid_grant"}`)), refresh, 4, "sign_in_required", "rejected", 4, "sign_in_required"},
		{"discovery fails", func(*testing.T) string { return closedURL }, refresh, 5, "sync_failed", "present", 7, "not_installed"},
		{"token endpoint gives no answer", url(dropConn), refresh, 5, "sync_failed", "present", 7, "not_installed"},
		{"token endpoint 5xx", url(tokenErr(503, `{"error":"temporarily_unavailable"}`)), refresh, 5, "sync_failed", "present", 7, "not_installed"},
		{"token endpoint 5xx, no body", url(tokenErr(502, ``)), refresh, 5, "sync_failed", "present", 7, "not_installed"},
		{"invalid_client", url(tokenErr(401, `{"error":"invalid_client"}`)), refresh, 1, "error", "", 1, "error"},
	}
	for _, c := range cases {
		t.Run("install "+c.name, func(t *testing.T) {
			e := newIenv(t)
			e.hq.mode = "oidc"
			e.storeOIDC(c.issuer(t), c.refTok)
			code, r, out, errOut := e.installJSON("")
			if code != c.code || r.State != c.state || (c.cred != "" && r.Credential.State != c.cred) {
				t.Fatalf("exit %d state %q cred %q, want %d %s %s: %s", code, r.State, r.Credential.State, c.code, c.state, c.cred, errOut)
			}
			if n := len(e.hq.reqs); n != 0 {
				t.Errorf("HQ got %d requests: %s", n, e.hq.paths())
			}
			e.noUnits()
			if c.state == "sync_failed" && r.Error == "" {
				t.Errorf("error does not name the cause: %s", out)
			}
			notContain(t, "install output", out, errOut)
			for _, s := range []string{refresh, "old-access"} {
				if strings.Contains(out+errOut, s) {
					t.Errorf("output holds a token value")
				}
			}
		})
		t.Run("status "+c.name, func(t *testing.T) {
			e := newIenv(t)
			e.hq.mode = "oidc"
			e.storeOIDC(c.issuer(t), c.refTok)
			e.allowRepo()
			code, r, out, errOut := e.statusJSON()
			if code != c.statusCode || r.State != c.statusState || (c.cred != "" && r.Credential.State != c.cred) {
				t.Fatalf("exit %d state %q cred %q, want %d %s %s: %s", code, r.State, r.Credential.State, c.statusCode, c.statusState, c.cred, errOut)
			}
			if n := len(e.hq.reqs); n != 0 {
				t.Errorf("HQ got %d requests: %s", n, e.hq.paths())
			}
			if strings.Contains(out+errOut, refresh) {
				t.Errorf("output holds a token value")
			}
		})
	}
}

// A unit installed and the issuer unreachable: status is sync_failed, exit 5,
// and the credential still reads as present.
func TestOIDCSignInStatusWithUnit(t *testing.T) { // AC2
	e := newIenv(t)
	e.hq.mode = "oidc"
	e.hq.devTokens["good-access"] = true
	b, _ := json.Marshal(credential{Kind: "oidc", Issuer: "http://unused.invalid", ClientID: "relay", Access: "good-access", Refresh: "r", Expiry: time.Now().Add(time.Hour)})
	e.setK(e.server, string(b))
	if code, _, _, errOut := e.installJSON(""); code != 0 {
		t.Fatalf("install exit %d: %s", code, errOut)
	}
	closed := httptest.NewServer(http.NotFoundHandler())
	dead := closed.URL
	closed.Close()
	e.storeOIDC(dead, "r")
	code, r, _, errOut := e.statusJSON()
	if code != 5 || r.State != "sync_failed" || r.Credential.State != "present" {
		t.Fatalf("exit %d state %q cred %q: %s", code, r.State, r.Credential.State, errOut)
	}
	if !strings.Contains(r.Error, "issuer unreachable") {
		t.Errorf("error does not name the issuer: %q", r.Error)
	}
}

// The first refresh succeeds and gives a token that is stale at once; the rig
// fake then marks the sync as begun, and every later refresh gets the case answer. So
// the failure reaches step 8's own check on /v1/me, after the unit is written.
func TestOIDCSignInAtStep8(t *testing.T) { // AC2
	for _, c := range []struct {
		name   string
		answer http.HandlerFunc
		code   int
		state  string
		cred   string
	}{
		{"invalid_grant", tokenErr(400, `{"error":"invalid_grant"}`), 4, "sign_in_required", "rejected"},
		{"5xx", tokenErr(503, `{}`), 5, "sync_failed", "present"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newIenv(t)
			e.hq.mode = "oidc"
			e.hq.repoState = "visible"
			e.hq.devTokens["a2"] = true
			begun := filepath.Join(e.bin, "sync-begun")
			e.write(filepath.Join(e.bin, "rig"), strings.Replace(ienvRig, "events) ", "events) : > '"+begun+"'; ", 1))
			is := oidcIssuer(t, func(w http.ResponseWriter, r *http.Request) {
				if _, err := os.Stat(begun); err == nil {
					c.answer(w, r)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.Write([]byte(`{"access_token":"a2","expires_in":1}`))
			})
			e.storeOIDC(is.URL, "r")
			code, r, out, errOut := e.installJSON("")
			if code != c.code || r.State != c.state || r.Credential.State != c.cred {
				t.Fatalf("exit %d state %q cred %q, want %d %s %s: %s", code, r.State, r.Credential.State, c.code, c.state, c.cred, errOut)
			}
			if _, err := os.Stat(e.machineUnit()); err != nil {
				t.Errorf("unit not written: %v", err)
			}
			if c.state == "sync_failed" && !strings.Contains(r.Error, "issuer unreachable") {
				t.Errorf("error does not name the issuer: %q", r.Error)
			}
			if strings.Contains(out+errOut, "a2") && strings.Contains(out+errOut, "Bearer") {
				t.Errorf("output holds a token")
			}
		})
	}
}

// A pending join request for --team and the repo registered but empty. Whether
// the sync failed, not whether the scan matters, decides whether a failed scan
// ends the install: Derive owns the state when the sync failed.
func TestInstallScanFailureWithPendingJoin(t *testing.T) { // AC1
	for _, c := range []struct {
		name  string
		rig   string
		code  int
		state string
	}{
		{"sync ok, scan fails", scanFailRig, 1, "error"},
		{"sync and scan fail", syncFailRig, 3, "approval_required"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newIenv(t)
			e.login()
			e.hq.repoState = "registered_empty"
			e.hq.joins = []string{"t2"}
			e.write(filepath.Join(e.bin, "rig"), c.rig)
			code, r, _, errOut := e.installJSON("", "--team", "t2")
			if code != c.code || r.State != c.state {
				t.Fatalf("exit %d state %q, want %d %s: %s", code, r.State, c.code, c.state, errOut)
			}
		})
	}
}

// failOIDC stores an OIDC credential whose every refresh succeeds and goes
// stale at once, until after() holds: then each refresh gets answer.
func (e *ienv) failOIDC(answer http.HandlerFunc, after func() bool) {
	e.t.Helper()
	e.hq.devTokens["a2"] = true
	is := oidcIssuer(e.t, func(w http.ResponseWriter, r *http.Request) {
		if after() {
			answer(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"access_token":"a2","expires_in":1}`))
	})
	e.storeOIDC(is.URL, "r")
}

// A refresh that fails on each HQ call of install, not only the first and the
// check at step 8, ends it by the refresh's own state.
func TestOIDCSignInAtEachHQCall(t *testing.T) { // AC2
	answers := []struct {
		name   string
		answer http.HandlerFunc
		code   int
		state  string
		cred   string
	}{
		{"invalid_grant", tokenErr(400, `{"error":"invalid_grant"}`), 4, "sign_in_required", "rejected"},
		{"5xx", tokenErr(503, `{}`), 5, "sync_failed", "present"},
	}
	for _, step := range []struct {
		name string
		team string
		seen string // the HQ request after which the refresh fails
	}{
		{"register", "t1", "/v1/me"},
		{"join", "t2", "/v1/repo-registrations"},
		{"re-read of me", "t1", "/v1/repo-registrations"},
	} {
		for _, c := range answers {
			t.Run(step.name+" "+c.name, func(t *testing.T) {
				e := newIenv(t)
				e.hq.mode = "oidc"
				e.failOIDC(c.answer, func() bool { return strings.Contains(e.hq.paths(), step.seen) })
				code, r, out, errOut := e.installJSON("", "--team", step.team)
				if code != c.code || r.State != c.state || r.Credential.State != c.cred {
					t.Fatalf("exit %d state %q cred %q, want %d %s %s: %s %s", code, r.State, r.Credential.State, c.code, c.state, c.cred, out, errOut)
				}
				e.noUnits()
			})
		}
	}
}

// An issuer that cannot be reached is named in the error: install, status with
// no unit, and (below and in TestOIDCSignInAtStep8) status with one and step 8.
func TestOIDCSignInErrorNamesIssuer(t *testing.T) { // AC2
	closed := httptest.NewServer(http.NotFoundHandler())
	dead := closed.URL
	closed.Close()
	e := newIenv(t)
	e.hq.mode = "oidc"
	e.storeOIDC(dead, "r")
	code, r, out, _ := e.installJSON("")
	if code != 5 || !strings.Contains(r.Error, "issuer unreachable") {
		t.Fatalf("install: exit %d error %q: %s", code, r.Error, out)
	}
	e.allowRepo()
	code, r, out, _ = e.statusJSON()
	if code != 7 || !strings.Contains(r.Error, "issuer unreachable") {
		t.Fatalf("status, no unit: exit %d error %q: %s", code, r.Error, out)
	}
}

// At step 8 an issuer answer that is neither invalid_grant nor unreachable
// is exit 1 "error", as at the start.
func TestOIDCSignInAtStep8InvalidClient(t *testing.T) { // AC2
	e := newIenv(t)
	e.hq.mode = "oidc"
	e.hq.repoState = "visible"
	begun := filepath.Join(e.bin, "sync-begun")
	e.write(filepath.Join(e.bin, "rig"), strings.Replace(ienvRig, "events) ", "events) : > '"+begun+"'; ", 1))
	e.failOIDC(tokenErr(401, `{"error":"invalid_client"}`), func() bool { _, err := os.Stat(begun); return err == nil })
	code, r, _, errOut := e.installJSON("")
	if code != 1 || r.State != "error" {
		t.Fatalf("exit %d state %q, want 1 error: %s", code, r.State, errOut)
	}
	if _, err := os.Stat(e.machineUnit()); err != nil {
		t.Errorf("unit not written: %v", err)
	}
}
