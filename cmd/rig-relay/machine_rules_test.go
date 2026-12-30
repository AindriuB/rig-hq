package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/relay/machine"
	"github.com/AindriuB/rig-hq/internal/relay/state"
)

func (e *ienv) added(extra ...string) {
	e.t.Helper()
	if code, out, errOut := e.add(e.repo, extra...); code != 0 {
		e.t.Fatalf("install: %d %s %s", code, out, errOut)
	}
}

func (e *ienv) editMachine(change func(*machine.File)) {
	e.t.Helper()
	err := machine.Update(filepath.Join(e.cfgDir, "machine.json"), func(f *machine.File) error {
		change(f)
		return nil
	})
	if err != nil {
		e.t.Fatal(err)
	}
}

func TestMachineCmdThePairIsOffWhileInstallSyncs(t *testing.T) { // step 3
	e := newIenv(t)
	e.login()
	e.added()
	var during []machine.Repo
	wait := e.duringScan(func() {
		f, err := machine.Load(filepath.Join(e.cfgDir, "machine.json"))
		if err != nil {
			e.t.Error(err)
		}
		during = f.Repos
	})
	e.added()
	wait()
	if len(during) != 1 || during[0].On || !e.record().On {
		t.Fatalf("during %+v, after %+v", during, e.record())
	}
}

// The record names the login entry, which new-id can make differ from the
// folder's clone id.
func TestMachineCmdTheRecordNamesTheLoginEntry(t *testing.T) { // f-wk8z
	e := newIenv(t)
	e.login()
	e.added()
	derived := e.svcAccount()
	named := svcAccount(e.server, "0123456789ab")
	k, err := e.cred(derived)
	if err != nil {
		t.Fatal(err)
	}
	e.setK(named, `{"kind":"bearer","token":"`+k.Token+`","id":"`+k.ID+`"}`)
	e.deleteK(derived)
	e.editMachine(func(f *machine.File) { f.Repos[0].Account = named })

	if code, r, _, errOut := e.statusJSON(); code != 0 || !r.ServiceToken.Present {
		t.Fatalf("status: %d %+v %s", code, r.ServiceToken, errOut)
	}
	e.added()
	if got := e.record().Account; got != named || e.hasK(derived) || !e.hasK(named) {
		t.Fatalf("install: record %q, derived entry %t", got, e.hasK(derived))
	}
	if code, _, errOut := e.cli("uninstall", "--repo", e.repo); code != 0 || e.hasK(named) || len(e.deletes()) == 0 {
		t.Fatalf("uninstall: %d entry kept %t %s", code, e.hasK(named), errOut)
	}
}

func TestMachineCmdUninstallSparesAnEntryAnotherFolderUses(t *testing.T) {
	e := newIenv(t)
	e.login()
	e.added()
	other := filepath.Join(e.newRepo(t.TempDir(), "Repo"), ".git")
	e.editMachine(func(f *machine.File) {
		two := f.Repos[0]
		two.CommonDir, two.Path = other, filepath.Dir(other)
		f.Repos = append(f.Repos, two)
	})
	code, _, errOut := e.cli("uninstall", "--repo", e.repo)
	if code != 0 || len(e.deletes()) != 0 || !e.hasK(e.svcAccount()) {
		t.Fatalf("exit %d, %d deletes: %s", code, len(e.deletes()), errOut)
	}
}

func TestMachineCmdUninstallWaitsForTheLock(t *testing.T) {
	e := newIenv(t)
	e.login()
	e.added()
	dir, err := state.Open(filepath.Join(e.repo, ".git"), e.server)
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := dir.Lock()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan int, 1)
	go func() {
		code, _, _ := e.cli("uninstall", "--repo", e.repo)
		done <- code
	}()
	time.Sleep(time.Second)
	early := len(e.deletes())
	if err := unlock(); err != nil {
		t.Fatal(err)
	}
	if code := <-done; code != 0 || early != 0 || len(e.deletes()) != 1 {
		t.Fatalf("exit %d, %d deletes under the lock, %d in all", code, early, len(e.deletes()))
	}
}

func TestMachineCmdUninstallRevokesAtEveryServer(t *testing.T) {
	e := newIenv(t)
	e.login()
	e.added()
	first, a, b := e.hq, e.server, newHQ(t)
	e.hq, e.server = b, b.url()
	e.login()
	e.added()
	e.hq, e.server = first, a
	code, _, errOut := e.cli("uninstall", "--repo", e.repo)
	if code != 0 || len(first.calls("DELETE", "/v1/relay-tokens/")) != 1 || len(b.calls("DELETE", "/v1/relay-tokens/")) != 1 {
		t.Fatalf("exit %d: %s / %s: %s", code, first.paths(), b.paths(), errOut)
	}
}

func TestMachineCmdTheRecordsServerNeedsNoFlag(t *testing.T) { // serverFor
	e := newIenv(t)
	e.login()
	e.added()
	// A second known server, so that only the record can choose.
	if code, _, errOut := e.run("", "allow", "github.com/Else/r", "--server", "https://other.invalid", "--team", "t1",
		"--config", filepath.Join(e.cfgDir, "config.json")); code != 0 {
		t.Fatalf("allow: %d %s", code, errOut)
	}
	rig := filepath.Join(e.bin, "rig")
	for _, args := range [][]string{{"status", "--repo", e.repo, "--rig", rig}, {"install", "--repo", e.repo, "--rig", rig}} {
		if code, out, errOut := e.run("", append(args, e.bareFlags("--server")...)...); code != 0 {
			t.Fatalf("%v: %d %s %s", args, code, out, errOut)
		}
	}
}

func TestMachineCmdTheRecordedLoginStoreIsUsed(t *testing.T) { // machineStore
	e := newIenv(t)
	e.login()
	e.added()
	// config.json names an empty file store: the keychain is never reached.
	cfg := filepath.Join(e.cfgDir, "config.json")
	e.write(cfg, `{"store":"file","storeFile":`+jsonString(filepath.Join(e.cfgDir, "empty.json"))+`}`)
	if err := os.Chmod(cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	flags := e.bareFlags("--store", "--store-file")
	for _, args := range [][]string{
		{"status", "--repo", e.repo, "--rig", filepath.Join(e.bin, "rig")},
		{"install", "--repo", e.repo, "--rig", filepath.Join(e.bin, "rig")},
		{"uninstall", "--repo", e.repo},
	} {
		if code, out, errOut := e.run("", append(args, flags...)...); code != 0 {
			t.Fatalf("%v: %d %s %s", args, code, out, errOut)
		}
	}
	if e.hasK(e.svcAccount()) {
		t.Error("the entry stays")
	}
}

func TestMachineCmdStatusShowsNoServiceForARepoThatIsNotAdded(t *testing.T) {
	e := newIenv(t)
	e.login()
	e.allowRepo()
	if code, _, errOut := e.cli("install", "--rig", filepath.Join(e.bin, "rig")); code != 0 {
		t.Fatalf("install: %d %s", code, errOut)
	}
	if code, r, _, errOut := e.statusJSON(); code != 7 || r.Service.Installed {
		t.Fatalf("exit %d %+v %s", code, r.Service, errOut)
	}
}

func TestMachineCmdFromStartResetsAWaitingRepo(t *testing.T) { // AC4
	e := newIenv(t)
	e.login()
	if _, err := state.Open(filepath.Join(e.repo, ".git"), e.server); err != nil {
		t.Fatal(err)
	}
	cursor := state.NewReader(filepath.Join(e.repo, ".git"), e.server).CursorPath()
	e.write(cursor, "c9\n")
	for _, extra := range [][]string{nil, {"--from-start"}} {
		if code, _, errOut := e.add(e.repo, append([]string{"--team", "t2"}, extra...)...); code != 3 {
			t.Fatalf("%v: %d %s", extra, code, errOut)
		}
		if _, err := os.Stat(cursor); (err == nil) != (extra == nil) {
			t.Fatalf("%v: cursor there %t", extra, err == nil)
		}
	}
}

// The old token's revoke follows the new one's storing; the store then fails.
func TestMachineCmdATokenStoredBeforeAFailureIsRecorded(t *testing.T) {
	e := newIenv(t)
	t.Cleanup(func() { _ = os.Chmod(e.store, 0o600) })
	e.intercept(func(method, _, _ string) int {
		if method == "DELETE" {
			_ = os.Chmod(e.store, 0)
		}
		return 0
	})
	e.login()
	dir, err := state.Open(filepath.Join(e.repo, ".git"), e.server)
	if err != nil {
		t.Fatal(err)
	}
	id, err := dir.CloneID()
	if err != nil {
		t.Fatal(err)
	}
	account := svcAccount(e.server, id)
	e.setK(account, `{"kind":"bearer","token":"svc-old","id":"old-id"}`)
	code, _, errOut := e.add(e.repo)
	if code != 1 || e.hq.minted != 1 {
		t.Fatalf("exit %d, minted %d: %s", code, e.hq.minted, errOut)
	}
	if r := e.record(); r.Account != account || r.On {
		t.Fatalf("record %+v", r)
	}
}

func TestMachineCmdInstallAndUninstallBesideARunningService(t *testing.T) {
	e := newIenv(t)
	e.login()
	e.added()
	stop := e.serve()
	defer stop()
	e.until("the service delivers", func() bool { return len(e.sent()) > 0 && e.read("status.json") != "" })
	time.Sleep(500 * time.Millisecond)

	before := len(e.sent())
	if code, out, errOut := e.add(e.repo, "--from-start"); code != 0 {
		t.Fatalf("install beside serve: %d %s %s", code, out, errOut)
	}
	if len(e.sent()) <= before || !e.record().On {
		t.Fatalf("sent %d, was %d, record %+v", len(e.sent()), before, e.record())
	}

	if code, _, errOut := e.cli("uninstall", "--repo", e.repo); code != 0 {
		t.Fatalf("uninstall beside serve: %d %s", code, errOut)
	}
	before = len(e.sent())
	_ = os.Remove(state.NewReader(filepath.Join(e.repo, ".git"), e.server).CursorPath())
	time.Sleep(time.Second)
	if got := e.sent()[before:]; slices.Contains(got, orgRepo) || e.hasK(e.svcAccount()) {
		t.Fatalf("after uninstall: sent %v, entry kept %t", got, e.hasK(e.svcAccount()))
	}
	e.checkOff()
}
