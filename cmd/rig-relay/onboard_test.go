package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/relay/install"
	"github.com/AindriuB/rig-hq/internal/relay/onboard"
	"github.com/AindriuB/rig-hq/internal/relay/relayconf"
	"github.com/AindriuB/rig-hq/internal/relay/secret"
)

const testInviteCode = "rhqi_ABCDEFGHIJKLMNOPQRSTUVWXYZ"

func (e *ienv) invite(team string) string {
	e.hq.mu.Lock()
	e.hq.redeem[testInviteCode] = team
	e.hq.mu.Unlock()
	return e.server + "#" + testInviteCode
}

func (e *ienv) installJSON(stdin string, extra ...string) (int, onboard.Report, string, string) {
	e.t.Helper()
	args := append([]string{"install", "--json", "--repo", e.repo, "--rig", filepath.Join(e.bin, "rig")}, e.flags()...)
	code, out, errOut := e.run(stdin, append(args, extra...)...)
	var r onboard.Report
	if err := json.Unmarshal([]byte(out), &r); err != nil {
		e.t.Fatalf("stdout is not one report: %v\n%q\nstderr %s", err, out, errOut)
	}
	return code, r, out, errOut
}

func (e *ienv) statusJSON() (int, onboard.Report, string, string) {
	e.t.Helper()
	args := append([]string{"status", "--json", "--repo", e.repo, "--rig", filepath.Join(e.bin, "rig")}, e.flags()...)
	code, out, errOut := e.run("", args...)
	var r onboard.Report
	if err := json.Unmarshal([]byte(out), &r); err != nil {
		e.t.Fatalf("stdout is not one report: %v\n%q\nstderr %s", err, out, errOut)
	}
	return code, r, out, errOut
}

func (e *ienv) saved() relayconf.Saved {
	e.t.Helper()
	s, err := relayconf.ReadSaved(filepath.Join(e.cfgDir, "config.json"), "")
	if err != nil {
		e.t.Fatal(err)
	}
	return s
}

// cloneID is the one clone record install saved.
func (e *ienv) cloneID() string {
	e.t.Helper()
	for id := range e.saved().Clones {
		return id
	}
	e.t.Fatal("no clone record")
	return ""
}

func (e *ienv) cred(account string) (credential, error) {
	return readCredential(context.Background(), secret.File(e.store), account)
}

func (e *ienv) svcAccount() string { return svcAccount(e.server, e.cloneID()) }

func TestOnboardInviteInstall(t *testing.T) { // AC1
	e := newIenv(t)
	code, r, _, errOut := e.installJSON(e.invite("t1")+"\n", "--invite", "-")
	if code != 0 || r.State != "ready" {
		t.Fatalf("exit %d state %q: %s", code, r.State, errOut)
	}
	dev, err := e.cred(e.server)
	if err != nil || dev.Token != "dev-from-invite" || dev.ExpiresAt.IsZero() {
		t.Errorf("developer credential %+v %v", dev, err)
	}
	s := e.saved()
	if s.Server != e.server || s.Team != "t1" {
		t.Errorf("saved server/team %q %q", s.Server, s.Team)
	}
	id := e.cloneID()
	svc, err := e.cred("svc:" + id + "@" + e.server)
	if err != nil || svc.Token != "svc-secret-1" || svc.ID != "tok-id-1" || svc.ExpiresAt.IsZero() {
		t.Errorf("service credential %+v %v", svc, err)
	}
	if s.Clones[id].ServiceTokenID != "tok-id-1" {
		t.Errorf("record %+v", s.Clones[id])
	}
	if p := e.hq.paths(); !strings.Contains(p, "POST /v1/invites/redeem") || !strings.Contains(p, "POST /v1/repo-registrations") || !strings.Contains(p, "POST /v1/relay-tokens") {
		t.Errorf("requests %s", p)
	}
	if len(e.hq.ingest) == 0 || e.hq.ingest[0] != "svc-secret-1" {
		t.Errorf("sync did not use the service token: %v", e.hq.ingest)
	}
	b, err := os.ReadFile(e.unit(".service"))
	if err != nil || !strings.Contains(string(b), `"--credential" "svc:`+id+`@`+e.server+`"`) {
		t.Errorf("unit %v:\n%s", err, b)
	}
}

func TestOnboardInviteFromEnv(t *testing.T) { // AC1
	e := newIenv(t)
	t.Setenv("RIGHQ_RELAY_INVITE", e.invite("t1"))
	if code, r, _, errOut := e.installJSON(""); code != 0 || r.State != "ready" {
		t.Fatalf("exit %d state %q: %s", code, r.State, errOut)
	}
}

func TestOnboardTeamPrecedence(t *testing.T) { // AC2
	e := newIenv(t)
	e.login()
	e.hq.teams = []string{"t1", "t2"}
	code, _, errOut := e.install()
	if code != 2 || !strings.Contains(errOut, "t1") || !strings.Contains(errOut, "t2") || !strings.Contains(errOut, "--team") {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	e.noUnits()
	// The invite's team beats the only team... here two teams, invite names t2.
	if err := os.Remove(e.store); err != nil {
		t.Fatal(err)
	}
	if code, _, errOut := e.installPlain(e.invite("t2"), "--invite", "-"); code != 0 {
		t.Fatalf("invite: exit %d: %s", code, errOut)
	}
	if got := e.saved().Clones[e.cloneID()].Team; got != "t2" {
		t.Fatalf("invite team: record has %q", got)
	}
	// The clone record (t2) beats a later invite that names t1.
	if code, _, errOut := e.installPlain(e.invite("t1"), "--invite", "-"); code != 0 {
		t.Fatalf("record: exit %d: %s", code, errOut)
	}
	if got := e.saved().Clones[e.cloneID()].Team; got != "t2" {
		t.Fatalf("record team: %q", got)
	}
	// --team beats the record.
	if code, _, errOut := e.install("--team", "t1"); code != 0 {
		t.Fatalf("flag: exit %d: %s", code, errOut)
	}
	if got := e.saved().Clones[e.cloneID()].Team; got != "t1" {
		t.Fatalf("flag team: %q", got)
	}
}

func (e *ienv) installPlain(stdin string, extra ...string) (int, string, string) {
	args := append([]string{"install", "--repo", e.repo, "--rig", filepath.Join(e.bin, "rig")}, e.flags()...)
	return e.run(stdin+"\n", append(args, extra...)...)
}

func TestOnboardOnlyTeam(t *testing.T) { // AC2
	e := newIenv(t)
	e.login()
	if code, _, errOut := e.install(); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if got := e.saved().Clones[e.cloneID()].Team; got != "t1" {
		t.Fatalf("team %q", got)
	}
}

func TestOnboardRemote(t *testing.T) { // AC3
	e := newIenv(t)
	e.login()
	gitBin, _ := exec.LookPath("git")
	for _, a := range [][]string{{"remote", "rename", "origin", "up"}, {"remote", "add", "other", "git@github.com:Org/Other.git"}} {
		if out, err := exec.Command(gitBin, append([]string{"-C", e.repo}, a...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", a, err, out)
		}
	}
	code, _, errOut := e.install()
	if code != 2 || !strings.Contains(errOut, "--remote") {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if code, _, errOut := e.install("--remote", "up"); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if got := e.saved().Clones[e.cloneID()].Remote; got != "up" {
		t.Fatalf("saved remote %q", got)
	}
	if code, _, errOut := e.install(); code != 0 {
		t.Fatalf("rerun without --remote: exit %d: %s", code, errOut)
	}
}

func TestOnboardRegistersAndJoins(t *testing.T) { // AC4
	e := newIenv(t)
	e.login()
	code, r, _, errOut := e.installJSON("", "--team", "other")
	if code != 3 || r.State != "approval_required" {
		t.Fatalf("exit %d state %q: %s", code, r.State, errOut)
	}
	if len(e.hq.calls("POST", "/v1/repo-registrations")) != 1 || len(e.hq.calls("POST", "/v1/join-requests")) != 1 {
		t.Errorf("requests %s", e.hq.paths())
	}
}

func TestOnboardMintRefused(t *testing.T) { // AC4
	e := newIenv(t)
	e.login()
	e.hq.mintRefused = true
	code, r, _, errOut := e.installJSON("")
	if code == 0 || r.State == "ready" {
		t.Fatalf("exit %d state %q: %s", code, r.State, errOut)
	}
	want := onboard.Derive(onboard.Facts{Cred: onboard.CredOK, MintRefused: true, Command: onboard.CmdInstall}).State
	if r.State != want {
		t.Errorf("state %q want %q", r.State, want)
	}
	e.noUnits()
}

func TestOnboardServiceTokenStoreFailure(t *testing.T) { // AC5
	e := newIenv(t)
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	e.store = filepath.Join(dir, "creds.json")
	e.login()
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o700)
	if f, err := os.CreateTemp(dir, "x"); err == nil {
		f.Close()
		t.Skip("store directory stays writable")
	}
	code, _, errOut := e.install()
	if code != 1 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	del := e.hq.calls("DELETE", "/v1/relay-tokens/tok-id-1")
	if len(del) != 1 || del[0].Token != "svc-secret-1" {
		t.Errorf("revoke calls %+v", del)
	}
	e.noUnits()
}

func TestOnboardSyncFailure(t *testing.T) { // AC5
	e := newIenv(t)
	e.login()
	e.write(filepath.Join(e.bin, "rig"), "#!/bin/sh\ncase \"$1\" in\nworkflow) echo '{\"workflow\":{\"name\":\"kit-loop\",\"version\":3}}';;\nevents) exit 1;;\nesac\nexit 0\n")
	code, r, _, _ := e.installJSON("")
	if code != 5 || r.State != "sync_failed" {
		t.Fatalf("exit %d state %q", code, r.State)
	}
	if _, err := os.Stat(e.unit(".service")); err != nil {
		t.Errorf("unit not written: %v", err)
	}
}

func TestOnboardRerunRenews(t *testing.T) { // AC6
	e := newIenv(t)
	e.login()
	if code, _, errOut := e.install(); code != 0 {
		t.Fatalf("%d %s", code, errOut)
	}
	if err := os.WriteFile(e.calls, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	e.hq.mintLog = e.calls
	if code, _, errOut := e.install(); code != 0 {
		t.Fatalf("%d %s", code, errOut)
	}
	b, _ := os.ReadFile(e.calls)
	log := string(b)
	stop := strings.Index(log, "systemctl --user stop rig-relay-"+e.id()+".service")
	mint := strings.Index(log, "MINT")
	if stop < 0 || mint < 0 || stop > mint {
		t.Errorf("stop must precede the mint:\n%s", log)
	}
	svc, err := e.cred(e.svcAccount())
	if err != nil || svc.ID != "tok-id-2" {
		t.Errorf("service token not renewed: %+v %v", svc, err)
	}
	dev, err := e.cred(e.server)
	if err != nil || dev.Token != "tok" {
		t.Errorf("developer credential changed: %+v %v", dev, err)
	}
}

func TestOnboardMovedClone(t *testing.T) { // AC6
	e := newIenv(t)
	e.login()
	if code, _, errOut := e.install(); code != 0 {
		t.Fatalf("%d %s", code, errOut)
	}
	old := filepath.Join(t.TempDir(), "old-clone")
	if err := os.MkdirAll(old, 0o755); err != nil {
		t.Fatal(err)
	}
	canon, _ := install.CanonicalRepo(old)
	id := e.cloneID()
	err := relayconf.UpdateSaved(filepath.Join(e.cfgDir, "config.json"), "", func(s *relayconf.Saved) error {
		r := s.Clones[id]
		r.Path, r.ServiceID = canon, install.ID(canon)
		s.Clones[id] = r
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	oldUnit := filepath.Join(e.home, ".config", "systemd", "user", "rig-relay-"+install.ID(canon)+".service")
	if err := os.WriteFile(oldUnit, []byte("[Service]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, _, errOut := e.install(); code != 0 {
		t.Fatalf("%d %s", code, errOut)
	}
	if _, err := os.Stat(oldUnit); err == nil {
		t.Error("old unit not uninstalled")
	}
	if got := e.saved().Clones[id]; got.Path == canon {
		t.Errorf("record still names the old path: %+v", got)
	}
}

func TestOnboardSignInRequired(t *testing.T) { // AC7
	expired, _ := json.Marshal(credential{Kind: "bearer", Token: "tok", ExpiresAt: time.Now().Add(-time.Hour)})
	cases := []struct {
		name  string
		setup func(e *ienv)
	}{
		{"missing", func(e *ienv) {}},
		{"expired", func(e *ienv) {
			if err := secret.File(e.store).Set(context.Background(), e.server, string(expired)); err != nil {
				t.Fatal(err)
			}
		}},
		{"rejected", func(e *ienv) { e.login(); delete(e.hq.devTokens, "tok") }},
		{"no rig.read", func(e *ienv) { e.login(); e.hq.scopes = []string{"rig.repos:register"} }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newIenv(t)
			c.setup(e)
			code, r, _, _ := e.installJSON("")
			if code != 4 || r.State != "sign_in_required" {
				t.Fatalf("exit %d state %q", code, r.State)
			}
			e.noUnits()
		})
	}
}

func TestOnboardStatusNotInstalled(t *testing.T) { // AC8
	e := newIenv(t)
	e.login()
	code, r, _, _ := e.statusJSON()
	if code != 7 || r.State != "not_installed" {
		t.Fatalf("exit %d state %q", code, r.State)
	}
	if r.Server != e.server || r.Repo == "" || r.Credential.State != "present" || r.Subject != "dev@example.com" || r.Team != "t1" {
		t.Errorf("report not filled: %+v", r)
	}
	e.noUnits()
	if _, err := os.Stat(filepath.Join(e.cfgDir, "config.json")); err == nil {
		t.Error("status wrote the config")
	}
	if len(e.hq.calls("POST", "/")) != 0 || len(e.hq.calls("DELETE", "/")) != 0 {
		t.Errorf("status changed HQ: %s", e.hq.paths())
	}
}

func TestOnboardStatusReady(t *testing.T) { // AC8
	e := newIenv(t)
	e.login()
	if code, _, _, errOut := e.installJSON(""); code != 0 {
		t.Fatalf("install %d %s", code, errOut)
	}
	before, _ := os.ReadFile(filepath.Join(e.cfgDir, "config.json"))
	ingests := len(e.hq.ingest)
	code, r, _, _ := e.statusJSON()
	if code != 0 || r.State != "ready" || !r.ServiceToken.Present || !r.Service.Installed || r.LastAck == nil {
		t.Fatalf("exit %d report %+v", code, r)
	}
	after, _ := os.ReadFile(filepath.Join(e.cfgDir, "config.json"))
	if string(before) != string(after) || len(e.hq.ingest) != ingests {
		t.Error("status wrote or synced")
	}
}

func TestOnboardUninstallRevokes(t *testing.T) { // AC9
	e := newIenv(t)
	e.login()
	if code, _, errOut := e.install(); code != 0 {
		t.Fatalf("%d %s", code, errOut)
	}
	id, acct := e.cloneID(), e.svcAccount()
	if code, _, errOut := e.run("", "uninstall", "--repo", e.repo, "--server", e.server, "--config", filepath.Join(e.cfgDir, "config.json"), "--store", "file", "--store-file", e.store); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	del := e.hq.calls("DELETE", "/v1/relay-tokens/tok-id-1")
	if len(del) != 1 || del[0].Token != "svc-secret-1" {
		t.Errorf("revoke %+v", del)
	}
	if _, err := e.cred(acct); err == nil {
		t.Error("service token entry remains")
	}
	if e.saved().Clones[id].ServiceTokenID != "" {
		t.Error("token id remains in the record")
	}
	if dev, err := e.cred(e.server); err != nil || dev.Token != "tok" {
		t.Errorf("developer credential: %+v %v", dev, err)
	}
	if _, err := os.Stat(e.unit(".service")); err == nil {
		t.Error("unit remains")
	}
}

func (e *ienv) uninstall() (int, string, string) {
	return e.run("", "uninstall", "--repo", e.repo, "--server", e.server, "--config", filepath.Join(e.cfgDir, "config.json"), "--store", "file", "--store-file", e.store)
}

func TestOnboardUninstallFallsBack(t *testing.T) { // AC9
	e := newIenv(t)
	e.login()
	if code, _, errOut := e.install(); code != 0 {
		t.Fatalf("%d %s", code, errOut)
	}
	e.hq.denySvcAuth = true
	if code, _, errOut := e.uninstall(); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	del := e.hq.calls("DELETE", "/v1/relay-tokens/tok-id-1")
	if len(del) != 2 || del[1].Token != "tok" {
		t.Errorf("revoke calls %+v", del)
	}
}

func TestOnboardUninstallUnreachable(t *testing.T) { // AC9
	e := newIenv(t)
	e.login()
	if code, _, errOut := e.install(); code != 0 {
		t.Fatalf("%d %s", code, errOut)
	}
	id, acct := e.cloneID(), e.svcAccount()
	e.hq.down = true
	code, _, errOut := e.uninstall()
	if code != 1 || !strings.Contains(errOut, "tok-id-1") || !strings.Contains(errOut, "rig-hq admin token revoke tok-id-1") {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if _, err := e.cred(acct); err != nil {
		t.Errorf("service token entry gone: %v", err)
	}
	if e.saved().Clones[id].ServiceTokenID != "tok-id-1" {
		t.Error("token id dropped")
	}
	if _, err := os.Stat(e.unit(".service")); err == nil {
		t.Error("unit remains")
	}
}

func TestOnboardNoSecretsInOutput(t *testing.T) { // AC10
	e := newIenv(t)
	secrets := []string{testInviteCode, "dev-from-invite", "svc-secret-1", "tok"}
	for _, s := range append([]string(nil), secrets...) {
		sum := sha256.Sum256([]byte(s))
		secrets = append(secrets, hex.EncodeToString(sum[:]))
	}
	var all []string
	collect := func(parts ...string) { all = append(all, parts...) }
	_, _, out, errOut := e.installJSON(e.invite("t1")+"\n", "--invite", "-")
	collect(out, errOut)
	_, out2, err2 := e.install()
	collect(out2, err2)
	_, _, out3, err3 := e.statusJSON()
	collect(out3, err3)
	_, out4, err4 := e.uninstall()
	collect(out4, err4)
	// A failed run and an unreachable uninstall.
	e2 := newIenv(t)
	e2.hq.mintErr = 500
	e2.hq.redeem[testInviteCode] = "t1"
	_, out5, err5 := e2.installPlain(e2.server+"#"+testInviteCode, "--invite", "-")
	collect(out5, err5)
	e3 := newIenv(t)
	e3.login()
	e3.hq.mintRefused = true
	_, _, out6, err6 := e3.installJSON("")
	collect(out6, err6)
	e.hq.down = true
	_, out7, err7 := e.uninstall()
	collect(out7, err7)
	// Sign-in required.
	e4 := newIenv(t)
	_, _, out8, err8 := e4.installJSON("")
	collect(out8, err8)
	joined := strings.Join(all, "\n")
	for _, s := range secrets {
		if strings.Contains(joined, s) && s != "tok" {
			t.Errorf("output contains %q", s)
		}
	}
	// "tok" is a substring of ordinary words, so check its quoted forms only.
	for _, f := range []string{`"tok"`, "Bearer tok", "token=tok"} {
		if strings.Contains(joined, f) {
			t.Errorf("output contains %q", f)
		}
	}
}

func TestOnboardRunCredential(t *testing.T) { // AC11
	e := newIenv(t)
	e.login()
	if code, _, errOut := e.install(); code != 0 {
		t.Fatalf("%d %s", code, errOut)
	}
	acct := e.svcAccount()
	before := len(e.hq.ingest)
	args := append([]string{"run", "--once", "--repo", e.repo, "--rig", filepath.Join(e.bin, "rig"), "--credential", acct, "--from-start"}, e.flags()...)
	if code, _, errOut := e.run("", args...); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if len(e.hq.ingest) <= before || e.hq.ingest[len(e.hq.ingest)-1] != "svc-secret-1" {
		t.Errorf("ingest tokens %v", e.hq.ingest)
	}
	// Without --credential the developer credential is used.
	args = append([]string{"run", "--once", "--repo", e.repo, "--rig", filepath.Join(e.bin, "rig"), "--from-start"}, e.flags()...)
	if code, _, errOut := e.run("", args...); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if got := e.hq.ingest[len(e.hq.ingest)-1]; got != "tok" {
		t.Errorf("default run used %q", got)
	}
}

func TestOnboardOIDCSkipsServiceToken(t *testing.T) { // spec "OIDC mode"
	e := newIenv(t)
	e.login()
	e.hq.mode = "oidc"
	code, r, _, errOut := e.installJSON("")
	if code != 0 || r.State != "ready" {
		t.Fatalf("exit %d state %q: %s", code, r.State, errOut)
	}
	if len(e.hq.calls("POST", "/v1/relay-tokens")) != 0 {
		t.Error("minted a service token in OIDC mode")
	}
	b, _ := os.ReadFile(e.unit(".service"))
	if strings.Contains(string(b), "--credential") {
		t.Errorf("unit names a credential:\n%s", b)
	}
}

func TestOnboardInviteAgainstOIDC(t *testing.T) { // spec "OIDC mode"
	e := newIenv(t)
	e.hq.redeemOIDC = true
	code, r, out, errOut := e.installJSON(e.invite("t1")+"\n", "--invite", "-")
	if code != 4 || !strings.Contains(r.Error, "MODE_UNSUPPORTED") {
		t.Fatalf("exit %d error %q: %s", code, r.Error, errOut)
	}
	if len(r.NextAction) != 1 || !strings.Contains(r.NextAction[0], "login --device") {
		t.Errorf("next action %v", r.NextAction)
	}
	if strings.Contains(out, testInviteCode) {
		t.Error("output holds the invite")
	}
}

func (e *ienv) oneReport(args ...string) (int, onboard.Report) {
	e.t.Helper()
	code, out, errOut := e.run("", args...)
	var r onboard.Report
	dec := json.NewDecoder(strings.NewReader(out))
	if err := dec.Decode(&r); err != nil || dec.More() {
		e.t.Fatalf("%v: stdout is not exactly one report: %q (stderr %s)", args, out, errOut)
	}
	return code, r
}

func TestOnboardJSONErrors(t *testing.T) { // AC13
	e := newIenv(t)
	e.login()
	rig := filepath.Join(e.bin, "rig")
	base := func(cmd string, extra ...string) []string {
		return append(append([]string{cmd, "--json", "--rig", rig}, e.flags()...), extra...)
	}
	gitBin, _ := exec.LookPath("git")
	for _, a := range [][]string{{"remote", "rename", "origin", "up"}, {"remote", "add", "other", "git@github.com:Org/Other.git"}} {
		if out, err := exec.Command(gitBin, append([]string{"-C", e.repo}, a...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", a, err, out)
		}
	}
	cases := []struct {
		name string
		args []string
		code int
		st   string
	}{
		{"timer too short", base("install", "--repo", e.repo, "--timer", "10s"), 2, "usage"},
		{"missing repo", base("install", "--repo", filepath.Join(e.cfgDir, "missing")), 1, "error"},
		{"bad flag", base("install", "--repo", e.repo, "--nope"), 2, "usage"},
		{"ambiguous remote", base("install", "--repo", e.repo), 2, "usage"},
		{"status extra", base("status", "--repo", e.repo, "extra"), 2, "usage"},
		{"status bad flag", base("status", "--nope"), 2, "usage"},
		{"status missing repo", base("status", "--repo", filepath.Join(e.cfgDir, "missing")), 1, "error"},
		{"status ambiguous remote", base("status", "--repo", e.repo), 2, "usage"},
	}
	for _, c := range cases {
		code, r := e.oneReport(c.args...)
		if code != c.code || r.State != c.st || r.Error == "" {
			t.Errorf("%s: exit %d state %q error %q", c.name, code, r.State, r.Error)
		}
	}
	// Ambiguous team.
	e2 := newIenv(t)
	e2.login()
	e2.hq.teams = []string{"t1", "t2"}
	args := append([]string{"install", "--json", "--repo", e2.repo, "--rig", filepath.Join(e2.bin, "rig")}, e2.flags()...)
	if code, r := e2.oneReport(args...); code != 2 || r.State != "usage" || r.Error == "" {
		t.Errorf("ambiguous team: exit %d state %q error %q", code, r.State, r.Error)
	}
}

func TestOnboardUninstallTokenIDFromCredential(t *testing.T) { // AC9
	// The record lacks the id: install used another --config, or recording failed.
	e := newIenv(t)
	e.login()
	if code, _, errOut := e.install(); code != 0 {
		t.Fatalf("%d %s", code, errOut)
	}
	id, acct := e.cloneID(), e.svcAccount()
	err := relayconf.UpdateSaved(filepath.Join(e.cfgDir, "config.json"), "", func(s *relayconf.Saved) error {
		r := s.Clones[id]
		r.ServiceTokenID = ""
		s.Clones[id] = r
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if code, _, errOut := e.uninstall(); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if del := e.hq.calls("DELETE", "/v1/relay-tokens/tok-id-1"); len(del) != 1 || del[0].Token != "svc-secret-1" {
		t.Errorf("revoke %+v", del)
	}
	if _, err := e.cred(acct); err == nil {
		t.Error("service token entry remains")
	}
}

func TestOnboardUninstallWithoutConfig(t *testing.T) { // AC9
	e := newIenv(t)
	e.login()
	if code, _, errOut := e.install(); code != 0 {
		t.Fatalf("%d %s", code, errOut)
	}
	acct := e.svcAccount()
	code, _, errOut := e.run("", "uninstall", "--repo", e.repo, "--server", e.server, "--store", "file", "--store-file", e.store)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if del := e.hq.calls("DELETE", "/v1/relay-tokens/tok-id-1"); len(del) != 1 {
		t.Errorf("revoke %+v", del)
	}
	if _, err := e.cred(acct); err == nil {
		t.Error("service token entry remains")
	}
}

func (e *ienv) setRecord(fn func(r *relayconf.Clone)) {
	e.t.Helper()
	id := e.cloneID()
	err := relayconf.UpdateSaved(filepath.Join(e.cfgDir, "config.json"), "", func(s *relayconf.Saved) error {
		r := s.Clones[id]
		fn(&r)
		s.Clones[id] = r
		return nil
	})
	if err != nil {
		e.t.Fatal(err)
	}
}

func (e *ienv) installed() {
	e.t.Helper()
	e.login()
	if code, _, errOut := e.install(); code != 0 {
		e.t.Fatalf("install %d %s", code, errOut)
	}
}

func TestOnboardUninstallStaleRecord(t *testing.T) { // AC9
	e := newIenv(t)
	e.installed()
	id, acct := e.cloneID(), e.svcAccount()
	e.setRecord(func(r *relayconf.Clone) { r.ServiceTokenID = "tok-id-stale" })
	if code, _, errOut := e.uninstall(); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if del := e.hq.calls("DELETE", "/v1/relay-tokens/"); len(del) != 1 || del[0].Path != "/v1/relay-tokens/tok-id-1" || del[0].Token != "svc-secret-1" {
		t.Errorf("revoke %+v", del)
	}
	if _, err := e.cred(acct); err == nil {
		t.Error("service token entry remains")
	}
	if e.saved().Clones[id].ServiceTokenID != "" {
		t.Error("record id remains")
	}
}

func TestOnboardUninstallRecordOnly(t *testing.T) { // AC9
	e := newIenv(t)
	e.installed()
	id := e.cloneID()
	if err := secret.File(e.store).Delete(context.Background(), e.svcAccount()); err != nil {
		t.Fatal(err)
	}
	if code, _, errOut := e.uninstall(); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if del := e.hq.calls("DELETE", "/v1/relay-tokens/"); len(del) != 1 || del[0].Path != "/v1/relay-tokens/tok-id-1" || del[0].Token != "tok" {
		t.Errorf("revoke %+v", del)
	}
	if e.saved().Clones[id].ServiceTokenID != "" {
		t.Error("record id remains")
	}
}

func (e *ienv) gitRemote(args ...string) {
	e.t.Helper()
	gitBin, _ := exec.LookPath("git")
	if out, err := exec.Command(gitBin, append([]string{"-C", e.repo}, args...)...).CombinedOutput(); err != nil {
		e.t.Fatalf("git %v: %v %s", args, err, out)
	}
}

func TestOnboardRerunRevokesPrevious(t *testing.T) { // AC6
	t.Run("same name, server already revoked it", func(t *testing.T) {
		e := newIenv(t)
		e.installed()
		code, _, errOut := e.install()
		if code != 0 || strings.Contains(errOut, "tok-id-1") {
			t.Fatalf("exit %d: %s", code, errOut)
		}
		del := e.hq.calls("DELETE", "/v1/relay-tokens/tok-id-1")
		if len(del) != 1 || del[0].Token != "svc-secret-1" {
			t.Errorf("old token revoke %+v", del)
		}
		// The fake revoked tok-id-1 at the mint, so the client's own revoke gets 401.
		if got := e.hq.delStatus["tok-id-1"]; len(got) != 1 || got[0] != 401 {
			t.Errorf("DELETE of tok-id-1 answered %v, want [401]", got)
		}
	})
	t.Run("remote change revokes the old token with itself", func(t *testing.T) {
		e := newIenv(t)
		e.installed()
		e.gitRemote("remote", "add", "other", "git@github.com:Org/Other.git")
		if code, _, errOut := e.install("--remote", "other"); code != 0 || strings.Contains(errOut, "tok-id-1") {
			t.Fatalf("exit %d: %s", code, errOut)
		}
		if !e.hq.revoked["tok-id-1"] {
			t.Errorf("old token not revoked: %s", e.hq.paths())
		}
		if svc, err := e.cred(e.svcAccount()); err != nil || svc.ID != "tok-id-2" {
			t.Errorf("K %+v %v", svc, err)
		}
	})
	t.Run("a failing revoke warns and exits 0", func(t *testing.T) {
		e := newIenv(t)
		e.installed()
		e.gitRemote("remote", "add", "other", "git@github.com:Org/Other.git")
		e.hq.revokeCode = 500
		code, _, errOut := e.install("--remote", "other")
		if code != 0 || !strings.Contains(errOut, "rig-hq admin token revoke tok-id-1") {
			t.Fatalf("exit %d: %s", code, errOut)
		}
	})
}

func TestOnboardServiceTokenStoreFailureRerun(t *testing.T) { // AC5
	e := newIenv(t)
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	e.store = filepath.Join(dir, "creds.json")
	e.installed()
	id := e.cloneID()
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o700)
	if f, err := os.CreateTemp(dir, "x"); err == nil {
		f.Close()
		t.Skip("store directory stays writable")
	}
	if code, _, errOut := e.install(); code != 1 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if del := e.hq.calls("DELETE", "/v1/relay-tokens/tok-id-2"); len(del) != 1 || del[0].Token != "svc-secret-2" {
		t.Errorf("new token revoke %+v", del)
	}
	if del := e.hq.calls("DELETE", "/v1/relay-tokens/tok-id-1"); len(del) != 0 {
		t.Errorf("old token revoked: %+v", del)
	}
	if svc, err := e.cred(e.svcAccount()); err != nil || svc.ID != "tok-id-1" {
		t.Errorf("K %+v %v", svc, err)
	}
	if got := e.saved().Clones[id].ServiceTokenID; got != "tok-id-1" {
		t.Errorf("R %q", got)
	}
}

func TestOnboardTeamSavedDefault(t *testing.T) { // AC2
	e := newIenv(t)
	e.login()
	e.hq.teams = []string{"t1", "t2"}
	err := relayconf.UpdateSaved(filepath.Join(e.cfgDir, "config.json"), "", func(s *relayconf.Saved) error {
		s.Team = "t1"
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if code, _, errOut := e.install(); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if got := e.saved().Clones[e.cloneID()].Team; got != "t1" {
		t.Errorf("team %q", got)
	}
}

func TestOnboardInviteHQUnreachable(t *testing.T) { // AC14
	for _, c := range []struct {
		name string
		set  func(h *hqFake)
	}{
		{"network", func(h *hqFake) { h.down = true }},
		{"5xx", func(h *hqFake) { h.redeemCode = 503 }},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newIenv(t)
			inv := e.invite("t1")
			c.set(e.hq)
			code, r, out, _ := e.installJSON(inv+"\n", "--invite", "-")
			if code != 5 || r.State != "sync_failed" || r.Error == "" {
				t.Fatalf("exit %d state %q error %q", code, r.State, r.Error)
			}
			if r.Credential.State != "missing" {
				t.Errorf("credential %q", r.Credential.State)
			}
			if strings.Contains(out, testInviteCode) {
				t.Error("output holds the invite")
			}
		})
	}
}

// at runs cmd against repo, with the flags every command here shares.
func (e *ienv) at(repo, cmd string, extra ...string) (int, string, string) {
	args := append([]string{cmd, "--repo", repo}, e.flags()...)
	if cmd != "uninstall" {
		args = append(args, "--rig", filepath.Join(e.bin, "rig"))
	}
	return e.run("", append(args, extra...)...)
}

func (e *ienv) units() []string {
	m, _ := filepath.Glob(filepath.Join(e.home, ".config", "systemd", "user", "rig-relay-*.service"))
	return m
}

// servicePathChecks runs status, a rerun and uninstall at other; the service
// installed at e.repo must stay the only one and be the one removed.
func (e *ienv) servicePathChecks(other string) {
	e.t.Helper()
	code, out, errOut := e.at(other, "status", "--json")
	var r onboard.Report
	if err := json.Unmarshal([]byte(out), &r); err != nil || code != 0 || r.State != "ready" || !r.Service.Installed {
		e.t.Fatalf("status at %s: exit %d %q %s", other, code, out, errOut)
	}
	if code, _, errOut := e.at(other, "install"); code != 0 {
		e.t.Fatalf("rerun at %s: %d %s", other, code, errOut)
	}
	if u := e.units(); len(u) != 1 || u[0] != e.unit(".service") {
		e.t.Errorf("units after the rerun: %v", u)
	}
	if code, _, errOut := e.at(other, "uninstall"); code != 0 {
		e.t.Fatalf("uninstall at %s: %d %s", other, code, errOut)
	}
	if u := e.units(); len(u) != 0 {
		e.t.Errorf("units after uninstall: %v", u)
	}
	if !e.hq.revoked["tok-id-2"] {
		e.t.Errorf("token not revoked: %s", e.hq.paths())
	}
}

func TestOnboardServicePathSubdirectory(t *testing.T) { // AC15
	e := newIenv(t)
	sub := filepath.Join(e.repo, "pkg", "deep")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	e.installed()
	e.servicePathChecks(sub)

	// No record: install from a subdirectory writes the top level's unit.
	f := newIenv(t)
	sub = filepath.Join(f.repo, "pkg")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	f.login()
	if code, _, errOut := f.at(sub, "install"); code != 0 {
		t.Fatalf("%d %s", code, errOut)
	}
	if u := f.units(); len(u) != 1 || u[0] != f.unit(".service") {
		t.Errorf("units: %v, want only %s", u, f.unit(".service"))
	}
}

func TestOnboardServicePathWorktree(t *testing.T) { // AC15
	e := newIenv(t)
	e.gitRemote("-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "x")
	wt := filepath.Join(t.TempDir(), "wt")
	e.gitRemote("worktree", "add", "-q", "-b", "wt", wt)
	e.installed()
	e.servicePathChecks(wt)
}

func TestOnboardPositionalNotEchoed(t *testing.T) { // AC10
	e := newIenv(t)
	inv := e.server + "#" + testInviteCode
	for _, cmd := range []string{"install", "status", "uninstall", "run", "login", "logout", inv} {
		for _, asJSON := range []bool{false, true} {
			args := []string{cmd}
			if asJSON {
				args = append(args, "--json")
			}
			args = append(args, e.flags()...)
			if cmd != inv {
				if cmd != "login" && cmd != "logout" { // those take no --repo
					args = append(args, "--repo", e.repo)
				}
				args = append(args, inv)
			}
			code, out, errOut := e.run("", args...)
			if code != 2 || strings.Contains(out+errOut, testInviteCode) {
				t.Errorf("%v: exit %d, output echoes the invite: %q %q", args[:2], code, out, errOut)
			}
		}
	}
}

// worktree commits in e.repo and adds a linked worktree of it.
func (e *ienv) worktree() string {
	e.t.Helper()
	e.gitRemote("-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "x")
	wt := filepath.Join(e.t.TempDir(), "wt")
	e.gitRemote("worktree", "add", "-q", "-b", "wt", wt)
	return wt
}

func TestOnboardServicePathWorktreeNoRecord(t *testing.T) { // AC15
	e := newIenv(t)
	wt := e.worktree()
	e.login()
	if code, _, errOut := e.at(wt, "install"); code != 0 {
		t.Fatalf("%d %s", code, errOut)
	}
	if u := e.units(); len(u) != 1 || u[0] != e.unit(".service") {
		t.Errorf("units %v, want only the main working tree's %s", u, e.unit(".service"))
	}
	canon, _ := install.CanonicalRepo(e.repo)
	if got := e.saved().Clones[e.cloneID()].Path; got != canon {
		t.Errorf("record path %q, want %q", got, canon)
	}
}

func TestOnboardMovedCloneStatusUninstall(t *testing.T) { // AC15
	e := newIenv(t)
	e.installed()
	oldUnit := e.unit(".service")
	moved := filepath.Join(t.TempDir(), "moved")
	if err := os.Rename(e.repo, moved); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := e.at(moved, "status", "--json")
	var r onboard.Report
	if err := json.Unmarshal([]byte(out), &r); err != nil || !r.Service.Installed {
		t.Fatalf("status at the moved clone: exit %d %q %s", code, out, errOut)
	}
	if code, _, errOut := e.at(moved, "uninstall"); code != 0 {
		t.Fatalf("uninstall: %d %s", code, errOut)
	}
	if _, err := os.Stat(oldUnit); err == nil {
		t.Error("uninstall left the unit at the recorded path")
	}
}

func TestOnboardUninstallUnreadableRecordFromSubdir(t *testing.T) { // AC9, AC15
	e := newIenv(t)
	sub := filepath.Join(e.repo, "pkg")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	e.installed()
	if err := os.WriteFile(filepath.Join(e.cfgDir, "config.json"), []byte("{bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := e.at(sub, "uninstall"); code != 1 {
		t.Errorf("exit %d, want 1 for the unreadable record", code)
	}
	if u := e.units(); len(u) != 0 {
		t.Errorf("service left behind: %v", u)
	}
}

func TestOnboardGitAndRigRunAtRepo(t *testing.T) { // AC15
	e := newIenv(t)
	wt := e.worktree()
	e.installed()
	log := filepath.Join(e.bin, "rig-log")
	e.write(filepath.Join(e.bin, "rig"), "#!/bin/sh\necho \"$*\" >> '"+log+"'\n"+strings.TrimPrefix(ienvRig, "#!/bin/sh\n"))
	canonWT, _ := install.CanonicalRepo(wt)
	for _, cmd := range []string{"install", "status"} {
		if code, _, errOut := e.at(wt, cmd); code != 0 {
			t.Fatalf("%s at the worktree: %d %s", cmd, code, errOut)
		}
	}
	b, _ := os.ReadFile(log)
	if len(b) == 0 {
		t.Fatal("rig was not called")
	}
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if !strings.Contains(line, "--repo "+canonWT) && !strings.Contains(line, "--repo "+wt) {
			t.Errorf("rig ran away from --repo: %s", line)
		}
	}
}

func (e *ienv) lastEventRepo() string {
	e.t.Helper()
	c := e.hq.calls("POST", "/v1/events")
	if len(c) == 0 {
		e.t.Fatal("no events posted")
	}
	b := c[len(c)-1].Body
	i := strings.Index(b, `"repo":"`)
	if i < 0 {
		e.t.Fatalf("no repo in %s", b)
	}
	b = b[i+len(`"repo":"`):]
	return b[:strings.Index(b, `"`)]
}

func TestOnboardRunUsesRecordRemote(t *testing.T) { // AC3
	e := newIenv(t)
	e.login()
	e.gitRemote("remote", "add", "other", "git@github.com:Org/Other.git")
	if code, _, errOut := e.install("--remote", "other"); code != 0 {
		t.Fatalf("%d %s", code, errOut)
	}
	runOnce := func(extra ...string) {
		args := append([]string{"run", "--once", "--from-start", "--repo", e.repo, "--rig", filepath.Join(e.bin, "rig")}, e.flags()...)
		if code, _, errOut := e.run("", append(args, extra...)...); code != 0 {
			t.Fatalf("run %v: %d %s", extra, code, errOut)
		}
	}
	for _, c := range []struct{ flag, want string }{{"", "github.com/Org/Other"}, {"origin", "github.com/Org/Repo"}} {
		if c.flag == "" {
			runOnce()
		} else {
			runOnce("--remote", c.flag)
		}
		if got := e.lastEventRepo(); got != c.want {
			t.Errorf("--remote %q: posted under %q, want %q", c.flag, got, c.want)
		}
	}
}

func TestOnboardTeamOrderSavedDefault(t *testing.T) { // AC2
	setDefault := func(e *ienv, team string) {
		err := relayconf.UpdateSaved(filepath.Join(e.cfgDir, "config.json"), "", func(s *relayconf.Saved) error {
			s.Team = team
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Run("invite beats the saved default", func(t *testing.T) {
		e := newIenv(t)
		setDefault(e, "t1")
		if code, _, errOut := e.installPlain(e.invite("t2"), "--invite", "-"); code != 0 {
			t.Fatalf("exit %d: %s", code, errOut)
		}
		if got := e.saved().Clones[e.cloneID()].Team; got != "t2" {
			t.Errorf("team %q, want the invite's t2", got)
		}
	})
	t.Run("saved default beats the only team", func(t *testing.T) {
		e := newIenv(t)
		e.login()
		setDefault(e, "t2")
		e.install()
		reg := e.hq.calls("POST", "/v1/repo-registrations")
		if len(reg) != 1 || !strings.Contains(reg[0].Body, `"t2"`) {
			t.Errorf("registration %+v, want team t2", reg)
		}
	})
}

func TestOnboardOIDCRerunStops(t *testing.T) { // spec "OIDC mode"
	e := newIenv(t)
	e.login()
	e.hq.mode = "oidc"
	if code, _, errOut := e.install(); code != 0 {
		t.Fatalf("%d %s", code, errOut)
	}
	if err := os.WriteFile(e.calls, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if code, _, errOut := e.install(); code != 0 {
		t.Fatalf("%d %s", code, errOut)
	}
	b, _ := os.ReadFile(e.calls)
	if !strings.Contains(string(b), "systemctl --user stop rig-relay-"+e.id()+".service") {
		t.Errorf("OIDC rerun did not stop the service:\n%s", b)
	}
}

func TestOnboardRecordPathHoldsAnotherClone(t *testing.T) { // AC6
	e := newIenv(t)
	e.installed()
	other := t.TempDir()
	if out, err := exec.Command("git", "-C", other, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	canon, _ := install.CanonicalRepo(other)
	e.setRecord(func(r *relayconf.Clone) { r.Path, r.ServiceID = canon, install.ID(canon) })
	if code, _, errOut := e.install(); code != 0 {
		t.Fatalf("%d %s", code, errOut)
	}
	if u := e.units(); len(u) != 1 || u[0] != e.unit(".service") {
		t.Errorf("units %v, want only this clone's %s", u, e.unit(".service"))
	}
}

func TestOnboardStatusHQDown(t *testing.T) { // AC8
	e := newIenv(t)
	e.installed()
	e.hq.down = true
	code, r, _, _ := e.statusJSON()
	if code != 5 || r.State != "sync_failed" {
		t.Errorf("exit %d state %q, want 5 sync_failed", code, r.State)
	}
}

// otherCloneAtOld installs at e.repo (R), moves it to R2 and puts another
// clone's service at R. It returns R2 and R's unit file.
func (e *ienv) otherCloneAtOld() (moved, oldUnit string) {
	e.t.Helper()
	e.installed()
	e.baseline = len(e.systemctlCalls())
	oldUnit = e.unit(".service")
	canon, _ := install.CanonicalRepo(e.repo)
	moved = filepath.Join(e.t.TempDir(), "moved")
	if err := os.Rename(e.repo, moved); err != nil {
		e.t.Fatal(err)
	}
	if err := os.MkdirAll(e.repo, 0o755); err != nil {
		e.t.Fatal(err)
	}
	e.gitRemote("init", "-q")
	if got := e.saved().Clones[e.cloneIDAt(moved)].Path; got != canon {
		e.t.Fatalf("record path %q, want %q", got, canon)
	}
	return moved, oldUnit
}

func (e *ienv) cloneIDAt(repo string) string {
	b, err := os.ReadFile(filepath.Join(repo, ".git", "rig-relay", "clone-id"))
	if err != nil {
		e.t.Fatal(err)
	}
	return strings.TrimSpace(string(b))
}

func TestOnboardOldPathHoldsAnotherClone(t *testing.T) { // AC15
	untouched := func(t *testing.T, e *ienv, oldUnit string) {
		t.Helper()
		if _, err := os.Stat(oldUnit); err != nil {
			t.Errorf("the other clone's unit is gone: %v", err)
		}
		canon, _ := install.CanonicalRepo(e.repo)
		for _, c := range e.systemctlCalls()[e.baseline:] {
			if strings.Contains(c, "rig-relay-"+install.ID(canon)+".") {
				t.Errorf("the other clone's service was touched: %s", c)
			}
		}
	}
	t.Run("install", func(t *testing.T) {
		e := newIenv(t)
		moved, oldUnit := e.otherCloneAtOld()
		if code, _, errOut := e.at(moved, "install"); code != 0 {
			t.Fatalf("%d %s", code, errOut)
		}
		untouched(t, e, oldUnit)
		canon, _ := install.CanonicalRepo(moved)
		if got := e.saved().Clones[e.cloneIDAt(moved)].Path; got != canon {
			t.Errorf("record path %q, want %q", got, canon)
		}
	})
	t.Run("status", func(t *testing.T) {
		e := newIenv(t)
		moved, oldUnit := e.otherCloneAtOld()
		code, out, errOut := e.at(moved, "status", "--json")
		var r onboard.Report
		if err := json.Unmarshal([]byte(out), &r); err != nil || r.Service.Installed {
			t.Fatalf("exit %d %q %s: want the service not installed", code, out, errOut)
		}
		untouched(t, e, oldUnit)
	})
	t.Run("uninstall", func(t *testing.T) {
		e := newIenv(t)
		moved, oldUnit := e.otherCloneAtOld()
		code, _, errOut := e.at(moved, "uninstall")
		if code != 0 || !strings.Contains(errOut, "belongs to another clone") {
			t.Fatalf("exit %d %s", code, errOut)
		}
		untouched(t, e, oldUnit)
		if !e.hq.revoked["tok-id-1"] {
			t.Errorf("token not revoked: %s", e.hq.paths())
		}
	})
}

func TestOnboardServicePathSeparateGitDir(t *testing.T) { // AC15
	e := newIenv(t)
	sep := filepath.Join(t.TempDir(), "sep.git")
	e.gitRemote("init", "-q", "--separate-git-dir", sep, e.repo)
	e.login()
	if code, _, errOut := e.at(e.repo, "install"); code != 0 {
		t.Fatalf("%d %s", code, errOut)
	}
	if u := e.units(); len(u) != 1 || u[0] != e.unit(".service") {
		t.Errorf("units %v, want only the working tree's %s", u, e.unit(".service"))
	}
}

func TestOnboardServicePathBareMain(t *testing.T) { // AC15
	e := newIenv(t)
	e.gitRemote("-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "x")
	dir := t.TempDir()
	bare, wt := filepath.Join(dir, "bare.git"), filepath.Join(dir, "wt")
	gitBin, _ := exec.LookPath("git")
	for _, a := range [][]string{
		{"clone", "-q", "--bare", e.repo, bare},
		{"-C", bare, "remote", "set-url", "origin", "git@github.com:Org/Repo.git"},
		{"-C", bare, "worktree", "add", "-q", wt},
	} {
		if out, err := exec.Command(gitBin, a...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", a, err, out)
		}
	}
	e.login()
	if code, _, errOut := e.at(wt, "install"); code != 0 {
		t.Fatalf("%d %s", code, errOut)
	}
	canon, _ := install.CanonicalRepo(wt)
	want := filepath.Join(e.home, ".config", "systemd", "user", "rig-relay-"+install.ID(canon)+".service")
	if u := e.units(); len(u) != 1 || u[0] != want {
		t.Errorf("units %v, want only the worktree's %s", u, want)
	}
}

// A probe that fails is an error report, not a guessed state.
func TestOnboardStatusProbeErrors(t *testing.T) { // AC8, AC13
	cases := []struct {
		name, want string
		break_     func(e *ienv)
	}{
		{"scan", "count local events", func(e *ienv) {
			e.write(filepath.Join(e.bin, "rig"), "#!/bin/sh\n[ \"$1\" = events ] && exit 1\nexit 0\n")
		}},
		{"controller", "service status", func(e *ienv) {
			e.write(filepath.Join(e.bin, "systemctl"), "#!/bin/sh\n[ \"$2\" = is-active ] && exit 1\nexit 0\n")
		}},
	}
	for _, c := range cases {
		for _, mode := range []string{"builtin", "oidc"} {
			t.Run(c.name+"/"+mode, func(t *testing.T) {
				e := newIenv(t)
				e.login()
				e.hq.mode = mode
				if code, _, _, errOut := e.installJSON(""); code != 0 {
					t.Fatalf("install %d %s", code, errOut)
				}
				c.break_(e)
				code, r, _, _ := e.statusJSON()
				if code != 1 || r.State != "error" || !strings.Contains(r.Error, c.want) {
					t.Errorf("exit %d state %q error %q, want 1 error %q", code, r.State, r.Error, c.want)
				}
			})
		}
	}
}

// repairEnv is a logged-in clone whose HQ state the test sets before install.
func repairEnv(t *testing.T, teams []string, state, pendingTo string, joins ...string) *ienv {
	e := newIenv(t)
	e.login()
	e.hq.teams, e.hq.repoState, e.hq.pendingTo, e.hq.joins = teams, state, pendingTo, joins
	return e
}

func registrationTeams(e *ienv) []string {
	var out []string
	for _, r := range e.hq.calls("POST", "/v1/repo-registrations") {
		out = append(out, r.Body)
	}
	return out
}

func TestOnboardRepairOtherTeam(t *testing.T) { // AC16 (1)
	e := repairEnv(t, []string{"t1"}, "pending", "other", "other")
	code, r, _, errOut := e.installJSON("", "--team", "t1")
	if code != 0 || r.State != "ready" {
		t.Fatalf("exit %d state %q: %s", code, r.State, errOut)
	}
	if got := registrationTeams(e); len(got) != 1 || !strings.Contains(got[0], `"t1"`) || len(e.hq.calls("POST", "/v1/join-requests")) != 0 {
		t.Errorf("requests %s %v", e.hq.paths(), got)
	}
}

func TestOnboardRepairMissingJoin(t *testing.T) { // AC16 (2)
	e := repairEnv(t, []string{"t1"}, "pending", "other")
	code, r, _, errOut := e.installJSON("", "--team", "other")
	if code != 3 || r.State != "approval_required" {
		t.Fatalf("exit %d state %q: %s", code, r.State, errOut)
	}
	next := strings.Join(r.NextAction, "\n")
	if len(e.hq.calls("POST", "/v1/join-requests")) != 1 || len(e.hq.calls("POST", "/v1/repo-registrations")) != 0 ||
		!strings.Contains(next, "join approve") || !strings.Contains(next, "repo approve") {
		t.Errorf("requests %s next %q", e.hq.paths(), next)
	}
}

func TestOnboardRepairTeammateRequest(t *testing.T) { // AC16 (3)
	e := repairEnv(t, []string{"t1"}, "pending", "t1")
	code, r, _, errOut := e.installJSON("", "--team", "t1")
	if code != 0 || r.State != "ready" {
		t.Fatalf("exit %d state %q: %s", code, r.State, errOut)
	}
	if got := registrationTeams(e); len(got) != 1 || !strings.Contains(got[0], `"t1"`) || len(e.hq.calls("POST", "/v1/join-requests")) != 0 {
		t.Errorf("requests %s %v", e.hq.paths(), got)
	}
}

func TestOnboardRerunPostsNothing(t *testing.T) { // AC16
	cases := []struct {
		name      string
		teams     []string
		state, to string
		joins     []string
	}{
		{"visible", []string{"t1"}, "visible", "", nil},
		{"both pending", []string{"t1"}, "pending", "other", []string{"other"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := repairEnv(t, c.teams, c.state, c.to, c.joins...)
			team := "t1"
			if c.state == "pending" {
				team = "other"
			}
			e.installJSON("", "--team", team)
			if p := e.hq.paths(); strings.Contains(p, "POST /v1/repo-registrations") || strings.Contains(p, "POST /v1/join-requests") {
				t.Errorf("requests %s", p)
			}
		})
	}
}

func TestOnboardStatusScanErrorIgnored(t *testing.T) { // AC8
	cases := []struct {
		name  string
		setup func(e *ienv)
		exit  int
		state string
	}{
		{"not installed", func(e *ienv) {}, 7, "not_installed"},
		{"pending", func(e *ienv) {
			e.install()
			e.hq.repoState, e.hq.pendingTo = "pending", ""
		}, 3, "approval_required"},
		{"stopped", func(e *ienv) {
			e.install()
			e.write(filepath.Join(e.bin, "systemctl"), "#!/bin/sh\n[ \"$2\" = is-active ] && { echo inactive; exit 3; }\nexit 0\n")
		}, 5, "sync_failed"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newIenv(t)
			e.login()
			c.setup(e)
			e.write(filepath.Join(e.bin, "rig"), "#!/bin/sh\n[ \"$1\" = events ] && exit 1\nexit 0\n")
			code, r, _, _ := e.statusJSON()
			if code != c.exit || r.State != c.state {
				t.Errorf("exit %d state %q error %q, want %d %s", code, r.State, r.Error, c.exit, c.state)
			}
		})
	}
}

// A non-member of both teams, with a request pending for another team, still
// registers for the chosen team.
func TestOnboardRepairNonMemberOtherTeam(t *testing.T) { // AC16 (1)
	e := repairEnv(t, []string{"t1"}, "pending", "a", "a")
	e.installJSON("", "--team", "b")
	if got := registrationTeams(e); len(got) != 1 || !strings.Contains(got[0], `"b"`) {
		t.Errorf("requests %s %v", e.hq.paths(), got)
	}
}

// The second /v1/me read feeds the mint: a refused mint after a first
// registration by a non-member is approval_required, not not_visible.
func TestOnboardFirstRegistrationRefusedMint(t *testing.T) { // AC3
	e := repairEnv(t, []string{"t1"}, "not_registered", "")
	e.hq.mintRefused = true
	code, r, _, errOut := e.installJSON("", "--team", "other")
	if code != 3 || r.State != "approval_required" {
		t.Errorf("exit %d state %q: %s", code, r.State, errOut)
	}
}

func TestOnboardNoJoinOnVisibleRepo(t *testing.T) { // AC16
	e := repairEnv(t, []string{"t1"}, "visible", "")
	e.installJSON("", "--team", "other")
	if n := len(e.hq.calls("POST", "/v1/join-requests")); n != 0 {
		t.Errorf("%d join requests, want none: %s", n, e.hq.paths())
	}
}

// A failing scan on a registered_empty repo is an error, not ready_empty.
func TestOnboardStatusScanErrorRegisteredEmpty(t *testing.T) { // AC8
	e := newIenv(t)
	e.login()
	e.install()
	e.hq.repoState = "registered_empty"
	e.write(filepath.Join(e.bin, "rig"), "#!/bin/sh\n[ \"$1\" = events ] && exit 1\nexit 0\n")
	code, r, _, _ := e.statusJSON()
	if code != 1 || r.State != "error" {
		t.Errorf("exit %d state %q error %q, want 1 error", code, r.State, r.Error)
	}
}
