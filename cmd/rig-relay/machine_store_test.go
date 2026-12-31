package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/relay/login"
	"github.com/AindriuB/rig-hq/internal/relay/machine"
	"github.com/AindriuB/rig-hq/internal/relay/multi"
	"github.com/AindriuB/rig-hq/internal/relay/relayconf"
	"github.com/AindriuB/rig-hq/internal/relay/repos"
	"github.com/AindriuB/rig-hq/internal/relay/state"
)

// onlyConfig is the flags of a command that names no server and no store.
func (e *ienv) onlyConfig() []string { return e.bareFlags("--server", "--store", "--store-file") }

func (e *ienv) recordedStore() machine.Store {
	e.t.Helper()
	return e.machineFile().Stores[e.server]
}

func TestMachineCmdLogoutRemovesFromTheRecordedStore(t *testing.T) { // f-ayyg
	e := newIenv(t)
	e.login()
	if code, _, errOut := e.run("", append([]string{"logout"}, e.onlyConfig()...)...); code != 0 {
		t.Fatalf("logout: %d %s", code, errOut)
	}
	if e.hasK(e.server) {
		t.Error("the login stays in the file")
	}
}

func TestMachineCmdRunAndLoginUseTheRecordedStore(t *testing.T) { // f-ayyg
	e := newIenv(t)
	code, _, errOut := e.run(e.invite("t1")+"\n", append([]string{"install", "--invite", "-", "--repo", e.repo,
		"--rig", filepath.Join(e.bin, "rig")}, e.bareFlags("--server")...)...)
	if code != 0 {
		t.Fatalf("install: %d %s", code, errOut)
	}
	run := []string{"run", "--once", "--repo", e.repo, "--rig", filepath.Join(e.bin, "rig")}
	if code, _, errOut := e.run("", append(run, e.onlyConfig()...)...); code != 0 {
		t.Fatalf("run: %d %s", code, errOut)
	}
	if code, _, errOut := e.run("tok2\n", append([]string{"login", "--token"}, e.onlyConfig()...)...); code != 0 {
		t.Fatalf("login: %d %s", code, errOut)
	}
	if got, err := e.cred(e.server); err != nil || got.Token != "tok2" {
		t.Errorf("login not stored in the file: %+v %v", got, err)
	}
	if got, want := e.recordedStore(), (machine.Store{Kind: "file", File: e.store}); got.Kind != want.Kind || filepath.Base(got.File) != filepath.Base(want.File) {
		t.Errorf("record %+v", got)
	}
}

// A store that is set today wins over the record.
func TestMachineCmdASetStoreWinsOverTheRecord(t *testing.T) { // f-ayyg
	for _, from := range []string{"config.json", "variable", "flag"} {
		t.Run(from, func(t *testing.T) {
			e := newIenv(t)
			e.login()
			recorded := e.store
			other := filepath.Join(e.cfgDir, "other.json")
			var flags []string
			switch from {
			case "config.json":
				cfg := filepath.Join(e.cfgDir, "config.json")
				e.write(cfg, `{"store":"file","storeFile":`+jsonString(other)+`}`)
				if err := os.Chmod(cfg, 0o600); err != nil {
					t.Fatal(err)
				}
			case "variable":
				t.Setenv("RIGHQ_RELAY_STORE", "file")
				t.Setenv("RIGHQ_RELAY_STORE_FILE", other)
			case "flag":
				flags = []string{"--store", "file", "--store-file", other}
			}
			args := append(append([]string{"login", "--token"}, e.onlyConfig()...), flags...)
			if code, _, errOut := e.run("tok2\n", args...); code != 0 {
				t.Fatalf("login: %d %s", code, errOut)
			}
			if got, err := e.cred(e.server); err != nil || got.Token != "tok" {
				t.Errorf("the recorded store changed: %+v %v", got, err)
			}
			e.store = other
			if got, err := e.cred(e.server); err != nil || got.Token != "tok2" || other == recorded {
				t.Errorf("not in the set store: %+v %v", got, err)
			}
		})
	}
}

// words is the command as sh splits it.
func words(t *testing.T, command string) []string {
	t.Helper()
	out, err := exec.Command("/bin/sh", "-c", "set -- "+command+`; for a; do printf '%s\000' "$a"; done`).CombinedOutput()
	if err != nil {
		t.Fatalf("sh cannot read %q: %v %s", command, err, out)
	}
	return strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
}

// shown runs a command that the relay printed, as it is.
func (e *ienv) shown(stdin, command string) (int, string, string) {
	e.t.Helper()
	w := words(e.t, command)
	switch {
	case len(w) > 1 && w[0] == "rig-relay":
		w = w[1:]
	case len(w) > 2 && w[0] == "rig" && w[1] == "relay":
		w = w[2:]
	default:
		e.t.Fatalf("not a relay command: %q", command)
	}
	return e.run(stdin, w...)
}

// service runs the serve command, as the unit does, until stop is called.
func (e *ienv) service() (stop func()) {
	e.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	args := []string{"serve", "--config", filepath.Join(e.cfgDir, "config.json"), "--rig", filepath.Join(e.bin, "rig"), "--interval", "200ms"}
	done := make(chan int, 1)
	go func() { done <- run(ctx, args, os.Getenv, strings.NewReader(""), io.Discard, io.Discard) }()
	stopped := false
	stop = func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		if code := <-done; code != 0 {
			e.t.Errorf("serve: %d", code)
		}
	}
	e.t.Cleanup(stop)
	return stop
}

// listed records the clone at dir as rig does, and lets the service join it
// although it is under a temporary folder.
func (e *ienv) listed(dir string) {
	e.t.Helper()
	old := repos.TempRoots
	repos.TempRoots = nil
	e.t.Cleanup(func() { repos.TempRoots = old })
	common := e.common(dir)
	sum := sha256.Sum256([]byte(common))
	if err := os.MkdirAll(filepath.Join(e.home, ".rig", "repos"), 0o700); err != nil {
		e.t.Fatal(err)
	}
	e.write(filepath.Join(e.home, ".rig", "repos", hex.EncodeToString(sum[:8])), `{"v":1,"commonDir":`+jsonString(common)+`}`)
}

func (e *ienv) common(dir string) string {
	e.t.Helper()
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		e.t.Fatal(err)
	}
	return filepath.Join(real, ".git")
}

// rescan removes the cursors, so that the next attempt sends again.
func (e *ienv) rescan(dirs ...string) {
	for _, dir := range dirs {
		_ = os.Remove(state.NewReader(e.common(dir), e.server).CursorPath())
	}
}

// waitPair waits for status.json to give dir's pair with server in state.
func (e *ienv) waitPair(dir, server, want string) (got multi.Pair) {
	e.t.Helper()
	common := e.common(dir)
	e.until(dir+" is "+want, func() bool {
		s, err := multi.ReadStatus(filepath.Join(e.cfgDir, "status.json"))
		if err != nil {
			return false
		}
		for _, p := range s.Pairs {
			if p.CommonDir == common && p.Server == server && p.State == want {
				got = p
				return true
			}
		}
		return false
	})
	return got
}

// devTokens are the developer logins the server still takes.
func (e *ienv) devTokens(tokens ...string) {
	e.hq.mu.Lock()
	defer e.hq.mu.Unlock()
	e.hq.devTokens = map[string]bool{}
	for _, t := range tokens {
		e.hq.devTokens[t] = true
	}
}

// One repo sends with a token in the recorded store; the login of the server
// ends and a second repo asks for it.
func TestMachineCmdLoginShownKeepsTheRecordedStore(t *testing.T) { // AC1
	for name, folder := range map[string]string{"a --store-file": "logins", "a space and a quote": `my "login's" store`} {
		t.Run(name, func(t *testing.T) {
			e := newIenv(t)
			e.store = filepath.Join(e.cfgDir, folder, "creds.json")
			e.login()
			two := e.newRepo(t.TempDir(), "Two")
			e.listed(e.repo)
			e.listed(two)
			if code, _, errOut := e.add(e.repo); code != 0 {
				t.Fatalf("install: %d %s", code, errOut)
			}
			e.allow("github.com/Org/Two")
			e.devTokens("tok2")
			stop := e.service()
			p := e.waitPair(two, e.server, multi.SignInRequired)
			if len(p.Commands) != 1 {
				t.Fatalf("commands %q", p.Commands)
			}
			before, sent := e.recordedStore(), len(e.sent())
			e.rescan(e.repo)
			if code, _, errOut := e.shown("tok2\n", p.Commands[0]); code != 0 {
				t.Fatalf("%q: %d %s", p.Commands[0], code, errOut)
			}
			both := func(from int) func() bool {
				return func() bool {
					got := e.sent()[from:]
					return slices.Contains(got, orgRepo) && slices.Contains(got, "github.com/Org/Two")
				}
			}
			e.until("both deliver", both(sent))
			e.waitPair(e.repo, e.server, multi.Delivering)
			e.waitPair(two, e.server, multi.Delivering)
			stop()
			e.rescan(e.repo, two)
			sent = len(e.sent())
			e.service()
			e.until("both deliver after a restart", both(sent))
			if got := e.recordedStore(); got != before {
				t.Errorf("the store is %+v, was %+v", got, before)
			}
		})
	}
}

// With the store a command takes by itself, none is named.
func TestMachineCmdLoginShownNamesNoDefaultStore(t *testing.T) { // AC2
	e := newIenv(t)
	path, err := relayconf.DefaultPath()
	if err != nil {
		t.Fatal(err)
	}
	e.cfgDir = filepath.Dir(path)
	if err := os.MkdirAll(e.cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	e.write(path, `{"store":"file"}`)
	e.store = filepath.Join(e.cfgDir, "credentials.json")
	e.login()
	e.listed(e.repo)
	e.allow(orgRepo)
	e.devTokens("tok2")
	e.service()
	p := e.waitPair(e.repo, e.server, multi.SignInRequired)
	if want := []string{"rig-relay login --server '" + e.server + "' --token"}; !slices.Equal(p.Commands, want) {
		t.Fatalf("commands %q, want %q", p.Commands, want)
	}
	if code, _, errOut := e.shown("tok2\n", p.Commands[0]); code != 0 {
		t.Fatalf("%q: %d %s", p.Commands[0], code, errOut)
	}
	e.waitPair(e.repo, e.server, multi.Delivering)
}

// The repo token is refused while config.json names no server, or another one.
func TestMachineCmdLoginShownInstallNamesItsServer(t *testing.T) { // AC9, 71-2
	for name, saved := range map[string]string{"config names none": "", "config names another": "https://other.invalid"} {
		t.Run(name, func(t *testing.T) {
			e := newIenv(t)
			e.login()
			e.listed(e.repo)
			if code, _, errOut := e.add(e.repo); code != 0 {
				t.Fatalf("install: %d %s", code, errOut)
			}
			if saved != "" {
				cfg := filepath.Join(e.cfgDir, "config.json")
				e.write(cfg, `{"server":"`+saved+`"}`)
				if err := os.Chmod(cfg, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			e.hq.mu.Lock()
			e.hq.revoked["tok-id-1"] = true
			e.hq.mu.Unlock()
			e.rescan(e.repo)
			e.service()
			p := e.waitPair(e.repo, e.server, multi.SignInRequired)
			if len(p.Commands) != 1 {
				t.Fatalf("commands %q", p.Commands)
			}
			sent := len(e.sent())
			e.rescan(e.repo)
			if code, out, errOut := e.shown("", p.Commands[0]); code != 0 {
				t.Fatalf("%q: %d %s %s", p.Commands[0], code, out, errOut)
			}
			e.until("it delivers again", func() bool { return len(e.sent()) > sent })
			e.waitPair(e.repo, e.server, multi.Delivering)
		})
	}
}

// A server whose login is a device login is signed in to by one, also once the
// login is gone.
func TestMachineCmdLoginShownUsesTheDeviceFlow(t *testing.T) { // 71-1
	e := newIenv(t)
	e.hq.mode = "oidc"
	is := oidcIssuer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(400)
		fmt.Fprint(w, `{"error":"invalid_grant"}`)
	})
	b, _ := json.Marshal(credential{Kind: "oidc", Issuer: is.URL, ClientID: "relay", Scopes: []string{"openid", "offline_access"},
		Access: "old", Refresh: "r0", Expiry: time.Now().Add(-time.Hour)})
	e.setK(e.server, string(b))
	mpath := filepath.Join(e.cfgDir, "machine.json")
	if err := login.Record(mpath, e.server, machine.Store{Kind: "file", File: e.real(e.store)}); err != nil {
		t.Fatal(err)
	}
	e.listed(e.repo)
	e.allow(orgRepo)
	e.service()
	want := "rig-relay login --server '" + e.server + "' --device --issuer '" + is.URL + "' --client-id 'relay' --scope 'openid' --scope 'offline_access' --store file"
	check := func() {
		t.Helper()
		p := e.waitPair(e.repo, e.server, multi.SignInRequired)
		if len(p.Commands) != 1 || !strings.HasPrefix(p.Commands[0], want) {
			t.Fatalf("commands %q, want %q", p.Commands, want)
		}
		// The issuer here has no device flow: it fails, and not for its words.
		if code, _, errOut := e.shown("", p.Commands[0]); code != 1 {
			t.Fatalf("%q: %d %s", p.Commands[0], code, errOut)
		}
	}
	check()
	if code, _, errOut := e.run("", append([]string{"logout"}, e.flags()...)...); code != 0 {
		t.Fatalf("logout: %d %s", code, errOut)
	}
	after := time.Now()
	e.until("the pair tries without the login", func() bool {
		return e.waitPair(e.repo, e.server, multi.SignInRequired).LastFailure.After(after)
	})
	check()
}

// real is path with its links resolved, as a store is recorded.
func (e *ienv) real(path string) string {
	e.t.Helper()
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		e.t.Fatal(err)
	}
	return real
}

// A token login ends what is remembered of the device login.
func TestMachineCmdLoginShownForgetsADeviceLogin(t *testing.T) { // f-1awc (5)
	e := newIenv(t)
	b, _ := json.Marshal(credential{Kind: "oidc", Issuer: "https://issuer.invalid", ClientID: "relay",
		Access: "refused", Expiry: time.Now().Add(-time.Hour)})
	e.setK(e.server, string(b))
	if err := login.Record(filepath.Join(e.cfgDir, "machine.json"), e.server, machine.Store{Kind: "file", File: e.real(e.store)}); err != nil {
		t.Fatal(err)
	}
	e.listed(e.repo)
	e.allow(orgRepo)
	e.service()
	how := func(want string) {
		t.Helper()
		e.until("the login shown is by "+want, func() bool {
			p := e.waitPair(e.repo, e.server, multi.SignInRequired)
			return len(p.Commands) == 1 && strings.HasPrefix(p.Commands[0], "rig-relay login --server '"+e.server+"' "+want+" ")
		})
	}
	how("--device")
	if code, _, errOut := e.run("refused\n", append([]string{"login", "--token"}, e.flags()...)...); code != 0 {
		t.Fatalf("login: %d %s", code, errOut)
	}
	how("--token")
}
