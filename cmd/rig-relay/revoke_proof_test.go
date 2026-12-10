package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/AindriuB/rig-hq/internal/relay/install"
	"github.com/AindriuB/rig-hq/internal/relay/relayconf"
	"github.com/AindriuB/rig-hq/internal/relay/secret"
)

// A proofRun is one command of a scenario and the exit code the spec gives it.
type proofRun struct {
	name         string
	code, want   int
	out, errText string
}

type proof struct {
	e    *ienv
	runs []proofRun
}

func (p *proof) run(t *testing.T, name string, want int, fn func() (int, string, string)) proofRun {
	t.Helper()
	code, out, errText := fn()
	r := proofRun{name, code, want, out, errText}
	p.runs = append(p.runs, r)
	return r
}

func (p *proof) last() proofRun { return p.runs[len(p.runs)-1] }

// check asserts every run exited as the spec says and printed no secret.
func (p *proof) check(t *testing.T) {
	t.Helper()
	secrets := p.e.allSecrets()
	for _, r := range p.runs {
		if r.code != r.want {
			t.Errorf("%s: exit %d, want %d\nstdout %s\nstderr %s", r.name, r.code, r.want, r.out, r.errText)
		}
		for _, s := range leaks(r.out+"\n"+r.errText, secrets) {
			t.Errorf("%s: output holds a secret or its hash: %q", r.name, s)
		}
	}
}

// leaks returns the secrets (and their SHA-256 hex) that appear as whole words in text.
func leaks(text string, secrets []string) []string {
	var found []string
	for _, s := range secrets {
		sum := sha256.Sum256([]byte(s))
		h := hex.EncodeToString(sum[:])
		for _, w := range []string{s, h, strings.ToUpper(h)} {
			if regexp.MustCompile(`(^|[^A-Za-z0-9_-])` + regexp.QuoteMeta(w) + `($|[^A-Za-z0-9_-])`).MatchString(text) {
				found = append(found, w)
			}
		}
	}
	return found
}

// allSecrets is every token the fake HQ has seen and the invite code.
func (e *ienv) allSecrets() []string {
	e.hq.mu.Lock()
	defer e.hq.mu.Unlock()
	out := []string{testInviteCode}
	for t := range e.hq.devTokens {
		out = append(out, t)
	}
	for t := range e.hq.svc {
		out = append(out, t)
	}
	return out
}

// intercept puts a proxy in front of the fake HQ; hook answers a request
// itself with the status it returns, or lets it through with 0. Call it before
// login. The returned slice lists the requests it answered.
func (e *ienv) intercept(hook func(method, path, tok string) int) *[]string {
	var mu sync.Mutex
	hits := &[]string{}
	px := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if code := hook(r.Method, r.URL.Path, tok); code != 0 {
			mu.Lock()
			*hits = append(*hits, r.Method+" "+r.URL.Path)
			mu.Unlock()
			hqErr(w, code, "BOOM", "intercepted")
			return
		}
		e.hq.srv.Config.Handler.ServeHTTP(w, r)
	}))
	e.t.Cleanup(px.Close)
	e.server = px.URL
	return hits
}

func (e *ienv) deleteK(account string) {
	e.t.Helper()
	if err := secret.File(e.store).Delete(context.Background(), account); err != nil {
		e.t.Fatal(err)
	}
}

func (e *ienv) setK(account, raw string) {
	e.t.Helper()
	if err := secret.File(e.store).Set(context.Background(), account, raw); err != nil {
		e.t.Fatal(err)
	}
}

func (e *ienv) install0() (int, string, string) { return e.install() }

func (e *ienv) deletes() []hqReq { return e.hq.calls("DELETE", "/v1/relay-tokens/") }

func (e *ienv) recordID(clone string) string { return e.saved().Clones[clone].ServiceTokenID }

func (e *ienv) hasK(account string) bool {
	_, err := secret.File(e.store).Get(context.Background(), account)
	return err == nil
}

func contain(t *testing.T, text string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(text, w) {
			t.Errorf("missing %q in %q", w, text)
		}
	}
}

const adminRevoke = "rig-hq admin token revoke tok-id-1"

// scenRecordOnly: K missing, R set, the developer token's DELETE answers code.
func scenRecordOnly(t *testing.T, code int) *proof {
	e := newIenv(t)
	e.installed()
	e.deleteK(e.svcAccount())
	e.hq.revokeCode = code
	p := &proof{e: e}
	p.run(t, "uninstall", 1, e.uninstall)
	return p
}

func TestRevokeProofRecordOnly(t *testing.T) { // AC2
	for _, code := range []int{404, 500} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			p := scenRecordOnly(t, code)
			p.check(t)
			e, r := p.e, p.last()
			contain(t, r.errText, "tok-id-1", adminRevoke)
			if strings.Contains(r.out, "service token revoked") {
				t.Errorf("claims a revocation: %q", r.out)
			}
			if got := e.recordID(e.cloneID()); got != "tok-id-1" {
				t.Errorf("R is %q, want it kept", got)
			}
			if d := e.deletes(); len(d) != 1 || d[0].Token != "tok" {
				t.Errorf("DELETEs %+v, want one with the developer token", d)
			}
		})
	}
	t.Run("204 but R cannot be cleared", func(t *testing.T) {
		e := newIenv(t)
		e.installed()
		e.deleteK(e.svcAccount())
		lock := filepath.Join(e.cfgDir, "config.json.lock")
		_ = os.Remove(lock)
		if err := os.Mkdir(lock, 0o700); err != nil {
			t.Fatal(err)
		}
		p := &proof{e: e}
		p.run(t, "uninstall", 1, e.uninstall)
		p.check(t)
		if d := e.deletes(); len(d) != 1 || d[0].Token != "tok" {
			t.Errorf("DELETEs %+v, want one with the developer token", d)
		}
		if strings.Contains(p.last().out, "service token revoked") {
			t.Errorf("claims a revocation: %q", p.last().out)
		}
		if e.recordID(e.cloneID()) != "tok-id-1" {
			t.Error("R was dropped")
		}
	})
	t.Run("204", func(t *testing.T) { // the row that does revoke
		e := newIenv(t)
		e.installed()
		e.deleteK(e.svcAccount())
		if code, out, errText := e.uninstall(); code != 0 || !strings.Contains(out, "service token revoked") {
			t.Fatalf("exit %d %q %q", code, out, errText)
		}
		if got := e.recordID(e.cloneID()); got != "" {
			t.Errorf("R is %q, want it cleared", got)
		}
	})
}

// scenFallback: K present; own answers ownCode (401 via denySvcAuth), the developer token devCode.
func scenFallback(t *testing.T, ownDeny bool, ownCode, devCode int) *proof {
	e := newIenv(t)
	if ownCode != 0 {
		// Only the service token's own DELETE gets this status.
		e.intercept(func(m, _, tok string) int {
			if m == "DELETE" && strings.HasPrefix(tok, "svc-secret-") {
				return ownCode
			}
			return 0
		})
	}
	e.installed()
	e.hq.denySvcAuth = ownDeny
	e.hq.revokeCode = devCode
	p := &proof{e: e}
	p.run(t, "uninstall", 1, e.uninstall)
	return p
}

func TestRevokeProofFallback(t *testing.T) { // AC3
	t.Run("401 then 404", func(t *testing.T) {
		p := scenFallback(t, true, 0, 404)
		p.check(t)
		e, r := p.e, p.last()
		contain(t, r.errText, "tok-id-1", adminRevoke)
		if d := e.deletes(); len(d) != 2 || d[0].Token != "svc-secret-1" || d[1].Token != "tok" {
			t.Errorf("DELETEs %+v", d)
		}
		if !e.hasK(e.svcAccount()) || e.recordID(e.cloneID()) != "tok-id-1" {
			t.Error("K or R was dropped")
		}
	})
	t.Run("own 500 does not fall back", func(t *testing.T) {
		p := scenFallback(t, false, 500, 0)
		p.check(t)
		e, r := p.e, p.last()
		contain(t, r.errText, "tok-id-1", adminRevoke)
		if len(e.deletes()) != 0 { // the proxy answered; nothing reached the fake, so no developer request either
			t.Errorf("DELETEs reached HQ: %+v", e.deletes())
		}
		if !e.hasK(e.svcAccount()) || e.recordID(e.cloneID()) != "tok-id-1" {
			t.Error("K or R was dropped")
		}
	})
}

func scenOwnToken(t *testing.T) *proof {
	e := newIenv(t)
	e.installed()
	e.hq.revokeCode = 404
	p := &proof{e: e}
	p.run(t, "uninstall", 0, e.uninstall)
	return p
}

func TestRevokeProofOwnToken(t *testing.T) { // AC4
	p := scenOwnToken(t)
	p.check(t)
	e := p.e
	if d := e.deletes(); len(d) != 1 || d[0].Token != "svc-secret-1" {
		t.Errorf("DELETEs %+v, want only the service token's own", d)
	}
	if e.hasK(e.svcAccount()) || e.recordID(e.cloneID()) != "" {
		t.Error("K or R remains")
	}
	contain(t, p.last().out, "service token revoked")

	t.Run("install rerun", func(t *testing.T) {
		e := newIenv(t)
		hits := e.intercept(func(m, _, tok string) int {
			if m == "DELETE" && tok == "svc-secret-1" {
				return 404
			}
			return 0
		})
		e.installed()
		q := &proof{e: e}
		q.run(t, "rerun", 0, e.install0)
		q.check(t)
		if len(*hits) != 1 {
			t.Fatalf("the old token's DELETE was not answered 404: %v", *hits)
		}
		if strings.Contains(q.last().errText, "not revoked") {
			t.Errorf("warns about a 404: %q", q.last().errText)
		}
	})
}

// scenDeletedClone: installed at P, P removed, uninstall --repo P.
func scenDeletedClone(t *testing.T, kMissing bool) (*proof, string) {
	e := newIenv(t)
	e.installed()
	unit := e.unit(".service")
	if kMissing {
		e.deleteK(e.svcAccount())
	}
	if err := os.RemoveAll(e.repo); err != nil {
		t.Fatal(err)
	}
	p := &proof{e: e}
	p.run(t, "uninstall deleted", 0, func() (int, string, string) { return e.at(e.repo, "uninstall") })
	return p, unit
}

func TestRevokeProofDeletedClone(t *testing.T) { // AC5
	for _, kMissing := range []bool{false, true} {
		name, tok := "K present", "svc-secret-1"
		if kMissing {
			name, tok = "K missing", "tok"
		}
		t.Run(name, func(t *testing.T) {
			p, unit := scenDeletedClone(t, kMissing)
			p.check(t)
			e := p.e
			if _, err := os.Stat(unit); err == nil {
				t.Error("unit remains")
			}
			if d := e.deletes(); len(d) != 1 || d[0].Path != "/v1/relay-tokens/tok-id-1" || d[0].Token != tok {
				t.Errorf("DELETEs %+v, want one of tok-id-1 with %s", d, tok)
			}
			id := e.cloneID()
			if e.hasK(svcAccount(e.server, id)) || e.recordID(id) != "" {
				t.Error("K or R remains")
			}
		})
	}
}

func TestRevokeProofNotARepository(t *testing.T) { // AC5, f-xf89: P exists, its .git is gone
	for _, fake := range []bool{false, true} {
		name := "git as installed"
		if fake {
			name = "git worded differently unless LC_ALL=C"
		}
		t.Run(name, func(t *testing.T) {
			e := newIenv(t)
			e.installed()
			id, unit := e.cloneID(), e.unit(".service")
			if err := os.RemoveAll(filepath.Join(e.repo, ".git")); err != nil {
				t.Fatal(err)
			}
			if fake {
				p := filepath.Join(e.bin, "git")
				_ = os.Remove(p)
				e.write(p, "#!/bin/sh\nif [ \"$LC_ALL\" = C ]; then echo 'fatal: not a git repository (or any of the parent directories): .git' >&2; else echo 'fatal: kein Git-Repository' >&2; fi\nexit 128\n")
			}
			p := &proof{e: e}
			p.run(t, "uninstall", 0, func() (int, string, string) { return e.at(e.repo, "uninstall") })
			p.check(t)
			if _, err := os.Stat(unit); err == nil {
				t.Error("unit remains")
			}
			if !e.hq.revoked["tok-id-1"] || e.hasK(svcAccount(e.server, id)) || e.recordID(id) != "" {
				t.Error("the token was not revoked and cleared")
			}
		})
	}
}

func TestRevokeProofGitfileDangling(t *testing.T) { // f-mekm: git 2.56 wording, any git version
	e := newIenv(t)
	e.installed()
	id, unit := e.cloneID(), e.unit(".service")
	if err := os.RemoveAll(filepath.Join(e.repo, ".git")); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(e.bin, "git")
	_ = os.Remove(p)
	e.write(p, "#!/bin/sh\necho 'fatal: gitfile does not point to a valid repository: "+e.repo+"/.git' >&2\nexit 128\n")
	pr := &proof{e: e}
	pr.run(t, "uninstall", 0, func() (int, string, string) { return e.at(e.repo, "uninstall") })
	pr.check(t)
	if _, err := os.Stat(unit); err == nil {
		t.Error("unit remains")
	}
	if !e.hq.revoked["tok-id-1"] || e.hasK(svcAccount(e.server, id)) || e.recordID(id) != "" {
		t.Error("the token was not revoked and cleared")
	}
}

func scenDeletedCloneDown(t *testing.T) *proof {
	e := newIenv(t)
	e.installed()
	if err := os.RemoveAll(e.repo); err != nil {
		t.Fatal(err)
	}
	e.hqDown(true)
	p := &proof{e: e}
	p.run(t, "uninstall, HQ down", 1, func() (int, string, string) { return e.at(e.repo, "uninstall") })
	e.hqDown(false)
	p.run(t, "rerun, HQ back", 0, func() (int, string, string) { return e.at(e.repo, "uninstall") })
	return p
}

func TestRevokeProofDeletedCloneRetry(t *testing.T) { // AC6
	e := newIenv(t)
	e.installed()
	unit, id := e.unit(".service"), e.cloneID()
	if err := os.RemoveAll(e.repo); err != nil {
		t.Fatal(err)
	}
	e.hqDown(true)
	p := &proof{e: e}
	r := p.run(t, "uninstall, HQ down", 1, func() (int, string, string) { return e.at(e.repo, "uninstall") })
	errText := r.errText
	contain(t, errText, "tok-id-1", adminRevoke)
	if _, err := os.Stat(unit); err == nil {
		t.Error("unit remains")
	}
	if !e.hasK(svcAccount(e.server, id)) || e.recordID(id) != "tok-id-1" {
		t.Fatal("K or R was dropped")
	}
	e.hqDown(false)
	p.run(t, "rerun, HQ back", 0, func() (int, string, string) { return e.at(e.repo, "uninstall") })
	p.check(t)
	if !e.hq.revoked["tok-id-1"] || e.hasK(svcAccount(e.server, id)) || e.recordID(id) != "" {
		t.Error("the rerun did not revoke and clear")
	}
}

// scenDeletedRecords: two records at the deleted path; the second token's DELETE fails when failSecond.
func scenDeletedRecords(t *testing.T, failSecond bool) *proof {
	e := newIenv(t)
	if failSecond {
		e.intercept(func(m, path, _ string) int {
			if m == "DELETE" && path == "/v1/relay-tokens/tok-id-2" {
				return 500
			}
			return 0
		})
	}
	e.installed()
	first := e.cloneID()
	path := e.saved().Clones[first].Path
	tk, err := hqClient(e.server, staticFn("tok")).MintServiceToken(context.Background(), "x/y", "c-second")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(credential{Kind: "bearer", Token: tk.Token, ID: tk.ID})
	e.setK(svcAccount(e.server, "c-second"), string(b))
	err = relayconf.UpdateSaved(filepath.Join(e.cfgDir, "config.json"), "", func(s *relayconf.Saved) error {
		s.Clones["c-second"] = relayconf.Clone{Path: path, ServiceTokenID: tk.ID}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(e.repo); err != nil {
		t.Fatal(err)
	}
	want := 0
	if failSecond {
		want = 1
	}
	p := &proof{e: e}
	p.run(t, "uninstall two records", want, func() (int, string, string) { return e.at(e.repo, "uninstall") })
	return p
}

func TestRevokeProofDeletedCloneRecords(t *testing.T) { // AC7
	t.Run("both revoked", func(t *testing.T) {
		p := scenDeletedRecords(t, false)
		p.check(t)
		e := p.e
		if !e.hq.revoked["tok-id-1"] || !e.hq.revoked["tok-id-2"] {
			t.Errorf("not both revoked: %v", e.hq.revoked)
		}
	})
	t.Run("one fails", func(t *testing.T) {
		p := scenDeletedRecords(t, true)
		p.check(t)
		e, r := p.e, p.last()
		contain(t, r.errText, "tok-id-2")
		if strings.Contains(r.errText, "tok-id-1") {
			t.Errorf("names the token that was revoked: %q", r.errText)
		}
		if !e.hq.revoked["tok-id-1"] {
			t.Error("the first token was not revoked after the second failed")
		}
		if !e.hasK(svcAccount(e.server, "c-second")) || e.recordID("c-second") != "tok-id-2" {
			t.Error("the failed token's K or R was dropped")
		}
	})
	t.Run("no record", func(t *testing.T) {
		e := newIenv(t)
		e.installed()
		gone := filepath.Join(t.TempDir(), "gone")
		before := e.hq.paths()
		p := &proof{e: e}
		r := p.run(t, "uninstall", 0, func() (int, string, string) { return e.at(gone, "uninstall") })
		p.check(t)
		errText := r.errText
		abs, _ := install.AbsRepo(gone)
		contain(t, errText, "no install found at "+abs)
		if e.hq.paths() != before {
			t.Errorf("HQ was sent %s", e.hq.paths())
		}
	})
}

func (e *ienv) bareFlags(skip ...string) []string {
	f := e.flags()
	var out []string
	for i := 0; i < len(f); i += 2 {
		drop := false
		for _, s := range skip {
			drop = drop || f[i] == s
		}
		if !drop {
			out = append(out, f[i], f[i+1])
		}
	}
	return out
}

func TestRevokeProofUnknownToken(t *testing.T) { // AC14
	t.Setenv("RIGHQ_RELAY_SERVER", "")
	type tc struct {
		name   string
		rEmpty bool
		setup  func(e *ienv)
		flags  func(e *ienv) []string
		// want
		deletes  int  // DELETEs sent
		devOnly  bool // the one DELETE is of R with the developer token
		wantErr  string
		cause    string // the reason, named on stderr
		kGone    bool
		contains []string
	}
	account := func(e *ienv) string { return e.svcAccount() }
	cases := []tc{
		{name: "no server", rEmpty: true, flags: func(e *ienv) []string { return e.bareFlags("--server") }, wantErr: "server", cause: "may still be live"},
		{name: "no server, R set", flags: func(e *ienv) []string { return e.bareFlags("--server") }, wantErr: "server", contains: []string{"tok-id-1", adminRevoke}},
		{name: "config refused", rEmpty: true, flags: func(e *ienv) []string {
			f := e.bareFlags("--config")
			return append(f, "--config", filepath.Join(e.repo, "config.json"))
		}, wantErr: "--config", cause: "may still be live"},
		{name: "K undecodable", rEmpty: true, setup: func(e *ienv) { e.setK(account(e), "{not json") }, wantErr: "may still be live", cause: "stored credential is unreadable"},
		{name: "K without id", rEmpty: true, setup: func(e *ienv) { e.setK(account(e), `{"kind":"bearer","token":"x"}`) }, wantErr: "may still be live", cause: "no token id"},
		{name: "K undecodable, R set", setup: func(e *ienv) { e.setK(account(e), "{not json") }, deletes: 1, devOnly: true, wantErr: "may still be live", cause: "stored credential is unreadable"},
		{name: "K without id, R set", setup: func(e *ienv) { e.setK(account(e), `{"kind":"bearer","token":"x"}`) }, deletes: 1, devOnly: true, wantErr: "may still be live"},
		{name: "K undecodable, R set, HQ refuses", setup: func(e *ienv) {
			e.setK(account(e), "{not json")
			e.hq.revokeCode = 500
		}, deletes: 1, devOnly: true, wantErr: "may still be live", contains: []string{"tok-id-1", adminRevoke}},
		{name: "store unreadable", rEmpty: true, wantErr: "may still be live", cause: "has mode 0644", setup: func(e *ienv) {
			if err := os.Chmod(e.store, 0o644); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "store unreadable, R set", wantErr: "may still be live", cause: "has mode 0644", setup: func(e *ienv) {
			if err := os.Chmod(e.store, 0o644); err != nil {
				t.Fatal(err)
			}
		}, contains: []string{"tok-id-1", adminRevoke}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newIenv(t)
			e.installed()
			id, acct := e.cloneID(), e.svcAccount()
			if c.rEmpty {
				e.setRecord(func(r *relayconf.Clone) { r.ServiceTokenID = "" })
			}
			if c.setup != nil {
				c.setup(e)
			}
			flags := e.flags()
			if c.flags != nil {
				flags = c.flags(e)
			}
			unit := e.unit(".service")
			p := &proof{e: e}
			p.run(t, c.name, 1, func() (int, string, string) {
				return e.run("", append([]string{"uninstall", "--repo", e.repo}, flags...)...)
			})
			p.check(t)
			r := p.last()
			if _, err := os.Stat(unit); err == nil {
				t.Error("the unit was not removed")
			}
			if strings.Contains(r.out, "service token revoked") && c.deletes == 0 {
				t.Errorf("claims a revocation: %q", r.out)
			}
			contain(t, r.errText, c.contains...)
			if c.wantErr != "" {
				contain(t, r.errText, c.wantErr)
			}
			if c.cause != "" {
				contain(t, r.errText, c.cause)
			}
			d := e.deletes()
			if len(d) != c.deletes {
				t.Fatalf("DELETEs %+v, want %d", d, c.deletes)
			}
			if c.devOnly && (d[0].Path != "/v1/relay-tokens/tok-id-1" || d[0].Token != "tok") {
				t.Errorf("DELETE %+v, want tok-id-1 with the developer token", d[0])
			}
			if c.devOnly && c.contains == nil && e.recordID(id) != "" { // 204: R is cleared
				t.Errorf("R is %q, want it cleared", e.recordID(id))
			}
			if c.contains != nil && e.recordID(id) != "tok-id-1" { // not revoked: R stays
				t.Errorf("R is %q, want it kept", e.recordID(id))
			}
			if c.name != "store unreadable" && c.name != "store unreadable, R set" && !e.hasK(acct) {
				t.Error("K was dropped")
			}
		})
	}

	t.Run("rerun after no server revokes K", func(t *testing.T) {
		e := newIenv(t)
		e.installed()
		e.setRecord(func(r *relayconf.Clone) { r.ServiceTokenID = "" })
		acct := e.svcAccount()
		if code, _, _ := e.run("", append([]string{"uninstall", "--repo", e.repo}, e.bareFlags("--server")...)...); code != 1 {
			t.Fatalf("first run exit %d", code)
		}
		if len(e.deletes()) != 0 || !e.hasK(acct) {
			t.Fatal("the first run sent a DELETE or dropped K")
		}
		p := &proof{e: e}
		p.run(t, "rerun", 0, e.uninstall)
		p.check(t)
		if d := e.deletes(); len(d) != 1 || d[0].Token != "svc-secret-1" || e.hasK(acct) {
			t.Errorf("rerun DELETEs %+v, K present %v", d, e.hasK(acct))
		}
	})

	t.Run("deleted clone, no server", func(t *testing.T) {
		e := newIenv(t)
		e.installed()
		id := e.cloneID()
		if err := os.RemoveAll(e.repo); err != nil {
			t.Fatal(err)
		}
		p := &proof{e: e}
		p.run(t, "no server", 1, func() (int, string, string) {
			return e.run("", append([]string{"uninstall", "--repo", e.repo}, e.bareFlags("--server")...)...)
		})
		contain(t, p.last().errText, "tok-id-1", adminRevoke)
		if len(e.deletes()) != 0 || e.recordID(id) != "tok-id-1" {
			t.Error("a DELETE was sent or R was dropped")
		}
		p.run(t, "rerun", 0, func() (int, string, string) { return e.at(e.repo, "uninstall") })
		p.check(t)
		if !e.hq.revoked["tok-id-1"] {
			t.Error("the rerun did not revoke")
		}
	})

	t.Run("K missing and R empty", func(t *testing.T) {
		e := newIenv(t)
		e.installed()
		e.deleteK(e.svcAccount())
		e.setRecord(func(r *relayconf.Clone) { r.ServiceTokenID = "" })
		before := e.hq.paths()
		p := &proof{e: e}
		p.run(t, "uninstall", 0, e.uninstall)
		p.check(t)
		if e.hq.paths() != before {
			t.Errorf("HQ was sent %s", e.hq.paths())
		}
	})

	t.Run("no clone-id", func(t *testing.T) {
		e := newIenv(t)
		e.installed()
		fresh := filepath.Join(t.TempDir(), "fresh")
		if err := os.MkdirAll(fresh, 0o755); err != nil {
			t.Fatal(err)
		}
		e.gitRemote("init", "-q", fresh)
		before := e.hq.paths()
		if code, _, errText := e.at(fresh, "uninstall"); code != 0 {
			t.Fatalf("exit %d: %s", code, errText)
		}
		if e.hq.paths() != before {
			t.Errorf("HQ was sent %s", e.hq.paths())
		}
	})
}

// --- AC13 -----------------------------------------------------------------

func scenInstallStoreFails(t *testing.T) *proof {
	e := newIenv(t)
	e.login()
	lock := e.store + ".lock"
	_ = os.Remove(lock)
	if err := os.Mkdir(lock, 0o700); err != nil {
		t.Fatal(err)
	}
	p := &proof{e: e}
	p.run(t, "install, keychain write fails", 1, e.install0)
	return p
}

func scenInstallSyncFails(t *testing.T) *proof {
	e := newIenv(t)
	e.write(filepath.Join(e.bin, "rig"), "#!/bin/sh\ncase \"$1\" in\nworkflow) echo '{\"workflow\":{\"name\":\"kit-loop\",\"version\":3}}';;\nevents) exit 1;;\nesac\nexit 0\n")
	p := &proof{e: e}
	p.run(t, "install with an invite, sync fails", 5, func() (int, string, string) {
		code, _, out, errText := e.installJSON(e.invite("t1")+"\n", "--invite", "-")
		return code, out, errText
	})
	return p
}

func scenUninstallAfterRerun(t *testing.T) *proof {
	e := newIenv(t)
	e.login()
	p := &proof{e: e}
	p.run(t, "install", 0, e.install0)
	p.run(t, "rerun", 0, e.install0)
	p.run(t, "uninstall", 0, e.uninstall)
	return p
}

func scenUninstallDownFresh(t *testing.T) *proof {
	e := newIenv(t)
	e.installed()
	e.hqDown(true)
	p := &proof{e: e}
	p.run(t, "uninstall, HQ down", 1, e.uninstall)
	return p
}

func TestRevokeProofNoSecrets(t *testing.T) { // AC13
	ps := []*proof{
		scenInstallStoreFails(t), scenInstallSyncFails(t), scenUninstallAfterRerun(t), scenUninstallDownFresh(t),
		scenRecordOnly(t, 404), scenFallback(t, true, 0, 404), scenDeletedRecordsRun(t), scenDeletedCloneDown(t),
		scenOldServiceUninstall(t), scenOldServiceInstall(t),
	}
	for _, kMissing := range []bool{false, true} {
		p, _ := scenDeletedClone(t, kMissing)
		ps = append(ps, p)
	}
	for _, p := range ps {
		p.check(t)
	}
	// The rotated token of the rerun scenario must be among the secrets checked.
	if s := ps[2].e.allSecrets(); !contains(s, "svc-secret-2") {
		t.Errorf("the rotated token is not in the secrets list: %v", s)
	}
}

func scenDeletedRecordsRun(t *testing.T) *proof { return scenDeletedRecords(t, true) }

// --- AC10 -----------------------------------------------------------------

// plant writes a unit file keyed by path, as an older rig-relay would have.
func (e *ienv) plant(path string) string {
	e.t.Helper()
	a, err := install.AbsRepo(path)
	if err != nil {
		e.t.Fatal(err)
	}
	f := filepath.Join(e.home, ".config", "systemd", "user", "rig-relay-"+install.ID(a)+".service")
	if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
		e.t.Fatal(err)
	}
	e.write(f, "[Unit]\n")
	return f
}

type oldEnv struct {
	e           *ienv
	wt, wt2, s  string
	synced, old string // file the rig stand-in writes when the old unit exists at sync time; the old unit
}

func newOldEnv(t *testing.T) *oldEnv {
	e := newIenv(t)
	wt := e.worktree()
	wt2 := filepath.Join(t.TempDir(), "wt2")
	e.gitRemote("worktree", "add", "-q", "-b", "wt2", wt2)
	s := filepath.Join(e.repo, "pkg", "deep")
	if err := os.MkdirAll(s, 0o755); err != nil {
		t.Fatal(err)
	}
	e.installed()
	return &oldEnv{e: e, wt: wt, wt2: wt2, s: s, synced: filepath.Join(e.bin, "synced")}
}

// watch makes the rig stand-in note whether the old unit still exists when a sync runs.
func (o *oldEnv) watch(old string) {
	o.old = old
	o.e.write(filepath.Join(o.e.bin, "rig"), "#!/bin/sh\nif [ \"$1\" = events ] && [ -f '"+old+"' ]; then echo present >> '"+o.synced+"'; fi\n"+strings.TrimPrefix(ienvRig, "#!/bin/sh\n"))
}

func scenOldServiceInstall(t *testing.T) *proof {
	o := newOldEnv(t)
	o.watch(o.e.plant(o.wt))
	p := &proof{e: o.e}
	p.run(t, "install from the main tree", 0, func() (int, string, string) { return o.e.at(o.e.repo, "install") })
	return p
}

func scenOldServiceUninstall(t *testing.T) *proof {
	o := newOldEnv(t)
	o.e.plant(o.wt)
	p := &proof{e: o.e}
	p.run(t, "uninstall from a worktree", 0, func() (int, string, string) { return o.e.at(o.wt, "uninstall") })
	return p
}

func TestUpgradeOldService(t *testing.T) { // AC10
	froms := func(o *oldEnv) map[string]string {
		return map[string]string{"M": o.e.repo, "L": o.wt, "other worktree": o.wt2}
	}
	for _, cmd := range []string{"install", "uninstall"} {
		for _, name := range []string{"M", "L", "other worktree", "subdirectory"} {
			t.Run(cmd+" from "+name, func(t *testing.T) {
				o := newOldEnv(t)
				e := o.e
				from, oldPath := froms(o)[name], o.wt
				if name == "subdirectory" {
					from, oldPath = o.s, o.s
				}
				old := e.plant(oldPath)
				o.watch(old)
				before := e.hq.minted
				p := &proof{e: e}
				p.run(t, cmd+" from "+name, 0, func() (int, string, string) { return e.at(from, cmd) })
				p.check(t)
				if _, err := os.Stat(old); err == nil {
					t.Error("the old unit remains")
				}
				if cmd == "install" {
					if u := e.units(); len(u) != 1 || u[0] != e.unit(".service") {
						t.Errorf("units %v, want only %s", u, e.unit(".service"))
					}
					if b, _ := os.ReadFile(o.synced); len(b) != 0 {
						t.Error("the old unit was still there when the foreground sync ran")
					}
					if e.hq.minted != before+1 {
						t.Errorf("minted %d times", e.hq.minted-before)
					}
				} else if u := e.units(); len(u) != 0 {
					t.Errorf("units after uninstall: %v", u)
				}
			})
		}
	}

	// The real pre-117 state: a unit keyed by L or S, no clone record, no
	// clone-id, no unit at M.
	for _, cmd := range []string{"install", "uninstall"} {
		for _, name := range []string{"M", "L", "other worktree", "subdirectory"} {
			t.Run("pre-117 "+cmd+" from "+name, func(t *testing.T) {
				e := newIenv(t)
				wt := e.worktree()
				wt2 := filepath.Join(t.TempDir(), "wt2")
				e.gitRemote("worktree", "add", "-q", "-b", "wt2", wt2)
				s := filepath.Join(e.repo, "pkg", "deep")
				if err := os.MkdirAll(s, 0o755); err != nil {
					t.Fatal(err)
				}
				e.login()
				from, oldPath := map[string]string{"M": e.repo, "L": wt, "other worktree": wt2}[name], wt
				if name == "subdirectory" {
					from, oldPath = s, s
				}
				old := e.plant(oldPath)
				p := &proof{e: e}
				p.run(t, cmd, 0, func() (int, string, string) { return e.at(from, cmd) })
				p.check(t)
				if _, err := os.Stat(old); err == nil {
					t.Error("the old unit remains")
				}
				if cmd == "uninstall" && len(e.units()) != 0 {
					t.Errorf("units after uninstall: %v", e.units())
				}
			})
		}
	}

	// Units that stay: the old path is named by another clone's record, is now
	// another clone, or the records cannot be read.
	stays := map[string]func(o *oldEnv){
		"named by another clone's record": func(o *oldEnv) {
			canon, _ := install.AbsRepo(o.wt)
			err := relayconf.UpdateSaved(filepath.Join(o.e.cfgDir, "config.json"), "", func(s *relayconf.Saved) error {
				s.Clones["other"] = relayconf.Clone{Path: canon}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		},
		"named by another clone's service id": func(o *oldEnv) {
			canon, _ := install.AbsRepo(o.wt)
			err := relayconf.UpdateSaved(filepath.Join(o.e.cfgDir, "config.json"), "", func(s *relayconf.Saved) error {
				s.Clones["other"] = relayconf.Clone{Path: "/elsewhere", ServiceID: install.ID(canon)}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		},
		"now in another clone": func(o *oldEnv) {
			if err := os.RemoveAll(o.wt); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(o.wt, 0o755); err != nil {
				t.Fatal(err)
			}
			o.e.gitRemote("init", "-q", o.wt)
		},
		"records unreadable": func(o *oldEnv) {
			if err := os.WriteFile(filepath.Join(o.e.cfgDir, "config.json"), []byte("{bad"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, setup := range stays {
		for _, cmd := range []string{"install", "uninstall"} {
			t.Run(cmd+" leaves a unit "+name, func(t *testing.T) {
				o := newOldEnv(t)
				e := o.e
				old := e.plant(o.wt)
				setup(o)
				base := len(e.systemctlCalls())
				e.at(e.repo, cmd)
				if _, err := os.Stat(old); err != nil {
					t.Errorf("the unit was removed: %v", err)
				}
				a, _ := install.AbsRepo(o.wt)
				for _, c := range e.systemctlCalls()[base:] {
					if strings.Contains(c, "rig-relay-"+install.ID(a)+".") {
						t.Errorf("the service was touched: %s", c)
					}
				}
			})
		}
	}

	// A removal that fails exits 1; install stops before the mint.
	for _, cmd := range []string{"install", "uninstall"} {
		t.Run(cmd+" exits 1 when the old service stays", func(t *testing.T) {
			o := newOldEnv(t)
			e := o.e
			canon, _ := install.AbsRepo(o.wt)
			e.plant(o.wt)
			e.write(filepath.Join(e.bin, "systemctl"), "#!/bin/sh\necho \"systemctl $*\" >> '"+e.calls+"'\n[ \"$2\" = is-active ] && echo active\ncase \"$*\" in *disable*rig-relay-"+install.ID(canon)+"*) echo boom >&2; exit 1;; esac\nexit 0\n")
			before := e.hq.minted
			code, _, errText := e.at(e.repo, cmd)
			if code != 1 || !strings.Contains(errText, "old service") {
				t.Fatalf("exit %d: %s", code, errText)
			}
			if cmd == "install" && e.hq.minted != before {
				t.Error("install went on to mint a token")
			}
			if cmd == "uninstall" {
				if _, err := os.Stat(e.unit(".service")); err == nil {
					t.Error("the clone's own unit was left")
				}
			}
		})
	}
}

// hqDown flips the fake HQ's outage under its lock; the handler reads it concurrently.
func (e *ienv) hqDown(down bool) {
	e.hq.mu.Lock()
	e.hq.down = down
	e.hq.mu.Unlock()
}

// brokenGit makes git on PATH fail with a message that is not "not a git
// repository". The returned func puts the real one back.
func (e *ienv) brokenGit() (restore func()) {
	e.t.Helper()
	p := filepath.Join(e.bin, "git")
	real, err := os.Readlink(p)
	if err != nil {
		e.t.Fatal(err)
	}
	if err := os.Remove(p); err != nil {
		e.t.Fatal(err)
	}
	e.write(p, "#!/bin/sh\necho 'fatal: unable to read the index' >&2\nexit 128\n")
	return func() {
		_ = os.Remove(p)
		if err := os.Symlink(real, p); err != nil {
			e.t.Fatal(err)
		}
	}
}

// --- AC8 (f-jwyk) gone worktree ---------------------------------------------

func TestUpgradeOldServiceGoneWorktree(t *testing.T) { // AC10: a worktree whose directory is gone
	for _, cmd := range []string{"install", "uninstall"} {
		t.Run(cmd, func(t *testing.T) {
			o := newOldEnv(t)
			e := o.e
			old := e.plant(o.wt)
			if err := os.RemoveAll(o.wt); err != nil {
				t.Fatal(err)
			}
			p := &proof{e: e}
			p.run(t, cmd, 0, func() (int, string, string) { return e.at(e.repo, cmd) })
			p.check(t)
			if _, err := os.Stat(old); err == nil {
				t.Error("the unit of the gone worktree remains")
			}
		})
	}
}

// --- AC15 -----------------------------------------------------------------

// couldNotCheck asserts the Rule's refusal: exit 1, unit removed, no DELETE, K kept, the words.
func couldNotCheck(t *testing.T, e *ienv, id0 string, p *proof, unit string, want ...string) proofRun {
	t.Helper()
	p.check(t)
	r := p.last()
	if _, err := os.Stat(unit); err == nil {
		t.Error("the unit was not removed")
	}
	if d := e.deletes(); len(d) != 0 {
		t.Errorf("DELETEs %+v, want none", d)
	}
	if !e.hasK(svcAccount(e.server, id0)) {
		t.Error("K was dropped")
	}
	contain(t, r.errText, append([]string{"may still be live"}, want...)...)
	return r
}

func TestRevokeProofCouldNotCheck(t *testing.T) { // AC15
	t.Run("git fails", func(t *testing.T) {
		e := newIenv(t)
		e.installed()
		id0 := e.cloneID()
		unit := e.unit(".service")
		restore := e.brokenGit()
		p := &proof{e: e}
		p.run(t, "uninstall", 1, func() (int, string, string) { return e.at(e.repo, "uninstall") })
		couldNotCheck(t, e, id0, p, unit, "unable to read the index", "tok-id-1", adminRevoke)
		if e.recordID(id0) != "tok-id-1" {
			t.Error("R was dropped")
		}
		restore()
		p.run(t, "rerun", 0, func() (int, string, string) { return e.at(e.repo, "uninstall") })
		p.check(t)
		if !e.hq.revoked["tok-id-1"] {
			t.Error("the rerun did not revoke")
		}
	})
	t.Run("a deleted P is deleted even when git cannot run", func(t *testing.T) {
		e := newIenv(t)
		e.installed()
		id0, unit := e.cloneID(), e.unit(".service")
		if err := os.RemoveAll(e.repo); err != nil {
			t.Fatal(err)
		}
		e.brokenGit()
		p := &proof{e: e}
		p.run(t, "uninstall", 0, func() (int, string, string) { return e.at(e.repo, "uninstall") })
		p.check(t)
		if _, err := os.Stat(unit); err == nil {
			t.Error("unit remains")
		}
		if !e.hq.revoked["tok-id-1"] || e.hasK(svcAccount(e.server, id0)) || e.recordID(id0) != "" {
			t.Error("the token was not revoked and cleared")
		}
	})
	t.Run("git fails at a linked worktree", func(t *testing.T) {
		e := newIenv(t)
		wt := e.worktree()
		e.installed()
		id0 := e.cloneID()
		e.brokenGit()
		p := &proof{e: e}
		p.run(t, "uninstall", 1, func() (int, string, string) { return e.at(wt, "uninstall") })
		p.check(t)
		contain(t, p.last().errText, "may still be live")
		if strings.Contains(p.last().errText, "tok-id-1") {
			t.Errorf("names an id: %q", p.last().errText)
		}
		if len(e.deletes()) != 0 || !e.hasK(svcAccount(e.server, id0)) || e.recordID(id0) != "tok-id-1" {
			t.Error("a DELETE was sent, or K or R was dropped")
		}
	})
	for _, bad := range []string{"directory", "empty"} {
		t.Run("clone-id "+bad, func(t *testing.T) {
			e := newIenv(t)
			e.installed()
			id0 := e.cloneID()
			unit := e.unit(".service")
			f := filepath.Join(e.repo, ".git", "rig-relay", "clone-id")
			if err := os.Remove(f); err != nil {
				t.Fatal(err)
			}
			if bad == "directory" {
				if err := os.Mkdir(f, 0o755); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(f, []byte("\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			p := &proof{e: e}
			p.run(t, "uninstall", 1, func() (int, string, string) { return e.at(e.repo, "uninstall") })
			couldNotCheck(t, e, id0, p, unit, "tok-id-1", adminRevoke)
			if e.recordID(id0) != "tok-id-1" {
				t.Error("R was dropped")
			}
		})
	}
	t.Run("git fails and the records cannot be read", func(t *testing.T) {
		e := newIenv(t)
		e.installed()
		id0 := e.cloneID()
		unit := e.unit(".service")
		e.brokenGit()
		if err := os.WriteFile(filepath.Join(e.cfgDir, "config.json"), []byte("{bad"), 0o600); err != nil {
			t.Fatal(err)
		}
		p := &proof{e: e}
		p.run(t, "uninstall", 1, func() (int, string, string) { return e.at(e.repo, "uninstall") })
		couldNotCheck(t, e, id0, p, unit, "unable to read the index", "the records could not be read")
	})
	// (c): the records cannot be read, for a deleted clone and one with no clone-id.
	for _, kind := range []string{"deleted", "no clone-id"} {
		for _, cause := range []string{"refused", "unparseable", "no config path"} {
			t.Run(kind+", config "+cause, func(t *testing.T) {
				e := newIenv(t)
				e.installed()
				id0 := e.cloneID()
				unit := e.unit(".service")
				if kind == "deleted" {
					if err := os.RemoveAll(e.repo); err != nil {
						t.Fatal(err)
					}
				} else if err := os.Remove(filepath.Join(e.repo, ".git", "rig-relay", "clone-id")); err != nil {
					t.Fatal(err)
				}
				flags, want := e.flags(), ""
				switch cause {
				case "refused":
					g := t.TempDir()
					if err := os.Mkdir(filepath.Join(g, ".git"), 0o755); err != nil {
						t.Fatal(err)
					}
					flags, want = append(e.bareFlags("--config"), "--config", filepath.Join(g, "config.json")), "--config"
				case "unparseable":
					if err := os.WriteFile(filepath.Join(e.cfgDir, "config.json"), []byte("{bad"), 0o600); err != nil {
						t.Fatal(err)
					}
					want = "config"
				case "no config path":
					flags = e.bareFlags("--config")
					t.Setenv("XDG_CONFIG_HOME", "relative") // Linux: UserConfigDir fails
					if runtime.GOOS != "linux" {
						t.Setenv("HOME", "") // elsewhere it fails without HOME
					}
				}
				p := &proof{e: e}
				p.run(t, "uninstall", 1, func() (int, string, string) {
					return e.run("", append([]string{"uninstall", "--repo", e.repo}, flags...)...)
				})
				p.check(t)
				r := p.last()
				if cause == "no config path" && runtime.GOOS != "linux" {
					return // without HOME the unit step stops first; the exit code is all that holds
				}
				contain(t, r.errText, "may still be live")
				if want != "" {
					contain(t, r.errText, want)
				}
				if len(e.deletes()) != 0 || !e.hasK(svcAccount(e.server, id0)) {
					t.Error("a DELETE was sent or K was dropped")
				}
				if cause != "no config path" || runtime.GOOS == "linux" {
					if _, err := os.Stat(unit); err == nil {
						t.Error("the unit was not removed")
					}
				}
			})
		}
	}
}

// --- AC16 -----------------------------------------------------------------

// reclone removes the clone at e.repo and makes a new one there.
func (e *ienv) reclone() {
	e.t.Helper()
	if err := os.RemoveAll(e.repo); err != nil {
		e.t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(e.repo, "sub"), 0o755); err != nil {
		e.t.Fatal(err)
	}
	e.gitRemote("init", "-q")
}

func TestRevokeProofClonedAgain(t *testing.T) { // AC16
	for _, from := range []string{"P", "subdirectory"} {
		t.Run(from, func(t *testing.T) {
			e := newIenv(t)
			e.installed()
			id, unit := e.cloneID(), e.unit(".service")
			e.reclone()
			repo := e.repo
			if from == "subdirectory" {
				repo = filepath.Join(e.repo, "sub")
			}
			p := &proof{e: e}
			p.run(t, "uninstall", 0, func() (int, string, string) { return e.at(repo, "uninstall") })
			p.check(t)
			if _, err := os.Stat(unit); err == nil {
				t.Error("unit remains")
			}
			if d := e.deletes(); len(d) != 1 || d[0].Path != "/v1/relay-tokens/tok-id-1" || d[0].Token != "svc-secret-1" {
				t.Errorf("DELETEs %+v", d)
			}
			if e.hasK(svcAccount(e.server, id)) || e.recordID(id) != "" {
				t.Error("K or R remains")
			}
		})
	}
	t.Run("service path differs from --repo", func(t *testing.T) {
		e := newIenv(t)
		e.login()
		pkg := filepath.Join(e.repo, "pkg")
		if err := os.Mkdir(pkg, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, a := range [][]string{{"init", "-q"}, {"remote", "add", "origin", "git@github.com:Org/Pkg.git"}} {
			if out, err := exec.Command("git", append([]string{"-C", pkg}, a...)...).CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v %s", a, err, out)
			}
		}
		if code, _, errText := e.at(pkg, "install"); code != 0 {
			t.Fatalf("install: %d %s", code, errText)
		}
		id := e.cloneIDAt(pkg)
		canon, _ := install.CanonicalRepo(pkg)
		if got := e.saved().Clones[id].Path; got != canon {
			t.Fatalf("record path %q, want %q", got, canon)
		}
		if err := os.RemoveAll(filepath.Join(pkg, ".git")); err != nil { // pkg is now a directory of the clone at P
			t.Fatal(err)
		}
		p := &proof{e: e}
		p.run(t, "uninstall", 0, func() (int, string, string) { return e.at(pkg, "uninstall") })
		p.check(t)
		if !e.hq.revoked["tok-id-1"] || e.hasK(svcAccount(e.server, id)) || e.recordID(id) != "" {
			t.Error("the token was not revoked and cleared")
		}
		pkgUnit := filepath.Join(e.home, ".config", "systemd", "user", "rig-relay-"+install.ID(canon)+".service")
		_, err := os.Stat(pkgUnit)
		t.Logf("unit at P/pkg remains: %v; units: %v", err == nil, e.units())
	})
	t.Run("HQ unreachable", func(t *testing.T) {
		e := newIenv(t)
		e.installed()
		id := e.cloneID()
		e.reclone()
		e.hqDown(true)
		p := &proof{e: e}
		p.run(t, "uninstall, HQ down", 1, func() (int, string, string) { return e.at(e.repo, "uninstall") })
		contain(t, p.last().errText, "tok-id-1", adminRevoke)
		if !e.hasK(svcAccount(e.server, id)) || e.recordID(id) != "tok-id-1" {
			t.Error("K or R was dropped")
		}
		e.hqDown(false)
		p.run(t, "rerun", 0, func() (int, string, string) { return e.at(e.repo, "uninstall") })
		p.check(t)
		if !e.hq.revoked["tok-id-1"] || e.hasK(svcAccount(e.server, id)) || e.recordID(id) != "" {
			t.Error("the rerun did not revoke and clear")
		}
	})
}

func TestRevokeProofOrdinary(t *testing.T) { // AC16
	states := map[string]func(e *ienv){
		"live":         func(e *ienv) {},
		"deleted":      func(e *ienv) { _ = os.RemoveAll(e.repo) },
		"cloned again": func(e *ienv) { e.reclone() },
	}
	for name, change := range states {
		t.Run("OIDC install, "+name, func(t *testing.T) {
			e := newIenv(t)
			e.login()
			e.hq.mode = "oidc"
			if code, _, errText := e.install(); code != 0 {
				t.Fatalf("install %d: %s", code, errText)
			}
			change(e)
			before := e.hq.paths()
			p := &proof{e: e}
			p.run(t, "uninstall", 0, func() (int, string, string) { return e.at(e.repo, "uninstall") })
			p.check(t)
			if e.hq.paths() != before {
				t.Errorf("HQ was sent %s", e.hq.paths())
			}
		})
		t.Run("second uninstall, "+name, func(t *testing.T) {
			e := newIenv(t)
			e.installed()
			p := &proof{e: e}
			p.run(t, "first", 0, e.uninstall)
			change(e)
			before := e.hq.paths()
			p.run(t, "second", 0, func() (int, string, string) { return e.at(e.repo, "uninstall") })
			p.check(t)
			if e.hq.paths() != before {
				t.Errorf("HQ was sent %s", e.hq.paths())
			}
		})
	}
	t.Run("no clone-id, no record, no server", func(t *testing.T) {
		t.Setenv("RIGHQ_RELAY_SERVER", "")
		e := newIenv(t)
		e.installed()
		fresh := filepath.Join(t.TempDir(), "fresh")
		if err := os.MkdirAll(fresh, 0o755); err != nil {
			t.Fatal(err)
		}
		e.gitRemote("init", "-q", fresh)
		before := e.hq.paths()
		p := &proof{e: e}
		p.run(t, "uninstall", 0, func() (int, string, string) {
			return e.run("", append([]string{"uninstall", "--repo", fresh}, e.bareFlags("--server")...)...)
		})
		p.check(t)
		abs, _ := install.AbsRepo(fresh)
		contain(t, p.last().errText, "no install found at "+abs)
		if e.hq.paths() != before {
			t.Errorf("HQ was sent %s", e.hq.paths())
		}
	})
}

// --- AC17 -----------------------------------------------------------------

func TestRevokeProofSavedPath(t *testing.T) { // AC17
	setup := func(t *testing.T) *ienv {
		e := newIenv(t)
		e.login()
		e.write(filepath.Join(e.bin, "systemctl"), "#!/bin/sh\necho \"systemctl $*\" >> '"+e.calls+"'\n[ \"$2\" = is-active ] && echo active\n[ \"$2\" = enable ] && [ -f '"+e.failFile+"' ] && { echo boom-stderr >&2; exit 1; }\nexit 0\n")
		e.write(e.failFile, "")
		if code, _, errText := e.install(); code != 1 {
			t.Fatalf("install exit %d, want 1: %s", code, errText)
		}
		canon, _ := install.CanonicalRepo(e.repo)
		r := e.saved().Clones[e.cloneID()]
		if r.Path != canon || r.ServiceID != install.ID(canon) || r.ServiceTokenID != "tok-id-1" {
			t.Fatalf("record %+v, want path %s, service id, token id", r, canon)
		}
		return e
	}
	t.Run("uninstall of the deleted clone", func(t *testing.T) {
		e := setup(t)
		id := e.cloneID()
		if err := os.RemoveAll(e.repo); err != nil {
			t.Fatal(err)
		}
		p := &proof{e: e}
		p.run(t, "uninstall", 0, func() (int, string, string) { return e.at(e.repo, "uninstall") })
		p.check(t)
		if !e.hq.revoked["tok-id-1"] || e.hasK(svcAccount(e.server, id)) || e.recordID(id) != "" {
			t.Error("the token was not revoked and cleared")
		}
	})
	t.Run("install rerun", func(t *testing.T) {
		e := setup(t)
		if err := os.Remove(e.failFile); err != nil {
			t.Fatal(err)
		}
		p := &proof{e: e}
		p.run(t, "rerun", 0, e.install0)
		p.check(t)
		if u := e.units(); len(u) != 1 || u[0] != e.unit(".service") {
			t.Errorf("units %v, want only %s", u, e.unit(".service"))
		}
	})
}

// --- AC18 -----------------------------------------------------------------

// noInstall is a scenario where `uninstall --repo gone` finds no install; the
// record names path, and K and the unit are keyed by it.
type noInstall struct {
	gone, path, id, unit string
}

func noInstallEnv(t *testing.T, kind string) (*ienv, noInstall) {
	e := newIenv(t)
	var n noInstall
	var at string
	switch kind {
	case "a", "c":
		at = e.worktree()
	case "b":
		at = filepath.Join(e.repo, "sub")
		if err := os.Mkdir(at, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	e.login()
	if code, _, errText := e.at(at, "install"); code != 0 {
		t.Fatalf("install: %d %s", code, errText)
	}
	gone, _ := install.AbsRepo(at)
	path, _ := install.CanonicalRepo(e.repo)
	n = noInstall{gone: gone, path: path, id: e.cloneID(), unit: e.unit(".service")}
	remove := at
	if kind != "a" { // (b) and (c): the clone at P goes
		remove = e.repo
	}
	if err := os.RemoveAll(remove); err != nil {
		t.Fatal(err)
	}
	if kind == "c" {
		if _, err := os.Stat(at); err != nil {
			t.Fatal(err)
		}
	}
	return e, n
}

func TestRevokeProofNoInstall(t *testing.T) { // AC18
	for _, kind := range []string{"a", "b", "c"} {
		t.Run("("+kind+")", func(t *testing.T) {
			e, n := noInstallEnv(t, kind)
			before := e.hq.paths()
			p := &proof{e: e}
			p.run(t, "uninstall", 0, func() (int, string, string) { return e.at(n.gone, "uninstall") })
			r := p.last()
			contain(t, r.errText, "no install found at "+n.gone, "tok-id-1", "rig-relay uninstall --repo "+shellQuote(n.path))
			if e.hq.paths() != before || len(e.deletes()) != 0 {
				t.Errorf("HQ was sent %s", e.hq.paths())
			}
			if _, err := os.Stat(n.unit); err != nil {
				t.Errorf("the unit was removed: %v", err)
			}
			if !e.hasK(svcAccount(e.server, n.id)) || e.recordID(n.id) != "tok-id-1" {
				t.Error("K or R was dropped")
			}
			// The listed command revokes.
			p.run(t, "listed command", 0, func() (int, string, string) { return e.at(n.path, "uninstall") })
			p.check(t)
			if !e.hq.revoked["tok-id-1"] || e.hasK(svcAccount(e.server, n.id)) || e.recordID(n.id) != "" {
				t.Error("the listed command did not revoke and clear")
			}
			if _, err := os.Stat(n.unit); err == nil {
				t.Error("the listed command left the unit")
			}
		})
	}
	t.Run("R empty, K live", func(t *testing.T) {
		e, n := noInstallEnv(t, "a")
		if err := relayconf.UpdateSaved(filepath.Join(e.cfgDir, "config.json"), "", func(s *relayconf.Saved) error {
			r := s.Clones[n.id]
			r.ServiceTokenID = ""
			s.Clones[n.id] = r
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		p := &proof{e: e}
		p.run(t, "uninstall", 0, func() (int, string, string) { return e.at(n.gone, "uninstall") })
		p.check(t)
		contain(t, p.last().errText, "tok-id-1", "rig-relay uninstall --repo "+shellQuote(n.path))
		if len(e.deletes()) != 0 || !e.hasK(svcAccount(e.server, n.id)) {
			t.Error("a DELETE was sent or K was dropped")
		}
	})
	t.Run("R empty, K live, no server", func(t *testing.T) {
		t.Setenv("RIGHQ_RELAY_SERVER", "")
		e, n := noInstallEnv(t, "a")
		if err := relayconf.UpdateSaved(filepath.Join(e.cfgDir, "config.json"), "", func(s *relayconf.Saved) error {
			r := s.Clones[n.id]
			r.ServiceTokenID = ""
			s.Clones[n.id] = r
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		p := &proof{e: e}
		p.run(t, "uninstall", 0, func() (int, string, string) {
			return e.run("", append([]string{"uninstall", "--repo", n.gone}, e.bareFlags("--server")...)...)
		})
		p.check(t)
		r := p.last()
		contain(t, r.errText, "rig-relay uninstall --repo "+shellQuote(n.path))
		if strings.Contains(r.errText, "tok-id-1") {
			t.Errorf("names an id with no server: %q", r.errText)
		}
		if len(e.deletes()) != 0 || !e.hasK(svcAccount(e.server, n.id)) {
			t.Error("a DELETE was sent or K was dropped")
		}
	})
	t.Run("R empty, K missing", func(t *testing.T) {
		e, n := noInstallEnv(t, "a")
		e.deleteK(svcAccount(e.server, n.id))
		if err := relayconf.UpdateSaved(filepath.Join(e.cfgDir, "config.json"), "", func(s *relayconf.Saved) error {
			r := s.Clones[n.id]
			r.ServiceTokenID = ""
			s.Clones[n.id] = r
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		p := &proof{e: e}
		p.run(t, "uninstall", 0, func() (int, string, string) { return e.at(n.gone, "uninstall") })
		p.check(t)
		r := p.last()
		contain(t, r.errText, "no install found at "+n.gone)
		if strings.Contains(r.errText, "may still be live") || strings.Contains(r.errText, n.path) {
			t.Errorf("lists a record with nothing to revoke: %q", r.errText)
		}
	})
}

// editRecord rewrites the saved record of clone id.
func (e *ienv) editRecord(id string, fn func(r *relayconf.Clone)) {
	e.t.Helper()
	if err := relayconf.UpdateSaved(filepath.Join(e.cfgDir, "config.json"), "", func(s *relayconf.Saved) error {
		r := s.Clones[id]
		fn(&r)
		s.Clones[id] = r
		return nil
	}); err != nil {
		e.t.Fatal(err)
	}
}

// f-r6j8: uninstall branches the Decisions specify that no other test reached.
func TestRevokeProofUncovered(t *testing.T) {
	t.Run("record with no path is listed by its id", func(t *testing.T) {
		e, n := noInstallEnv(t, "a")
		e.editRecord(n.id, func(r *relayconf.Clone) { r.Path = "" })
		p := &proof{e: e}
		p.run(t, "uninstall", 0, func() (int, string, string) { return e.at(n.gone, "uninstall") })
		p.check(t)
		contain(t, p.last().errText, "no install found at "+n.gone, "rig-hq admin token revoke tok-id-1")
		if len(e.deletes()) != 0 {
			t.Error("a DELETE was sent")
		}
	})
	t.Run("R empty, K unreadable is listed", func(t *testing.T) {
		e, n := noInstallEnv(t, "a")
		e.editRecord(n.id, func(r *relayconf.Clone) { r.ServiceTokenID = "" })
		e.setK(svcAccount(e.server, n.id), "{not json")
		p := &proof{e: e}
		p.run(t, "uninstall", 0, func() (int, string, string) { return e.at(n.gone, "uninstall") })
		p.check(t)
		contain(t, p.last().errText, "clone "+n.id+" may still be live", "rig-relay uninstall --repo "+shellQuote(n.path))
	})
	t.Run("keychain delete fails after a 204", func(t *testing.T) {
		e := newIenv(t)
		e.installed()
		lock := e.store + ".lock"
		_ = os.Remove(lock)
		if err := os.Mkdir(lock, 0o700); err != nil {
			t.Fatal(err)
		}
		p := &proof{e: e}
		p.run(t, "uninstall", 1, e.uninstall)
		p.check(t)
		if strings.Contains(p.last().out, "service token revoked") {
			t.Errorf("claims a revocation: %q", p.last().out)
		}
		contain(t, p.last().errText, "tok-id-1", "revoke it with")
	})
	t.Run("a path under a regular file is not known", func(t *testing.T) {
		e, n := noInstallEnv(t, "a")
		if err := os.WriteFile(n.gone, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		p := &proof{e: e}
		p.run(t, "uninstall", 1, func() (int, string, string) { return e.at(filepath.Join(n.gone, "sub"), "uninstall") })
		p.check(t)
		contain(t, p.last().errText, "could not tell whether this clone has a service token", "may still be live")
	})
}
