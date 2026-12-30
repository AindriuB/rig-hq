package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/AindriuB/rig-hq/internal/relay/machine"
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
