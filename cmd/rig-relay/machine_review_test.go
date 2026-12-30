package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/relay/state"
)

// oldInstall is what an older relay left for the repo: the server and a clone
// record in config.json, its token in the store, and no machine.json. It
// returns the token's entry.
func (e *ienv) oldInstall(serverAsSaved, extraClone string) string {
	e.t.Helper()
	e.login()
	e.noMachineFile()
	dir, err := state.Open(filepath.Join(e.repo, ".git"), e.server)
	if err != nil {
		e.t.Fatal(err)
	}
	id, err := dir.CloneID()
	if err != nil {
		e.t.Fatal(err)
	}
	e.hq.mu.Lock()
	e.hq.svc["svc-old"] = "old-id"
	e.hq.mu.Unlock()
	account := svcAccount(e.server, id)
	e.setK(account, `{"kind":"bearer","token":"svc-old","id":"old-id"}`)
	cfg := filepath.Join(e.cfgDir, "config.json")
	e.write(cfg, `{"server":"`+serverAsSaved+`","clones":{"`+id+`":{"path":`+jsonString(e.repo)+extraClone+`}}}`)
	if err := os.Chmod(cfg, 0o600); err != nil {
		e.t.Fatal(err)
	}
	return account
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// uninstallSaved runs uninstall --repo with the server from config.json alone.
func (e *ienv) uninstallSaved() (int, string, string) {
	e.t.Helper()
	return e.run("", append([]string{"uninstall", "--repo", e.repo}, e.bareFlags("--server")...)...)
}

func TestMachineCmdUninstallReadsTheSavedServerInNormalForm(t *testing.T) { // f-3hj2
	for name, record := range map[string]string{"no saved id": "", "saved id": `,"service_token_id":"old-id"`} {
		t.Run(name, func(t *testing.T) {
			e := newIenv(t)
			account := e.oldInstall(e.server+"/", record)
			code, out, errOut := e.uninstallSaved()
			if code != 0 || len(e.deletes()) != 1 || e.hasK(account) {
				t.Fatalf("exit %d, %d deletes, entry kept %t: %s %s", code, len(e.deletes()), e.hasK(account), out, errOut)
			}
		})
	}
}

// duringScan runs do while the first scan of rig is under way.
func (e *ienv) duringScan(do func()) (wait func()) {
	e.t.Helper()
	started, goOn := filepath.Join(e.bin, "scan-started"), filepath.Join(e.bin, "scan-go")
	e.write(filepath.Join(e.bin, "rig"), strings.Replace(ienvRig, "events) ",
		"events) : > '"+started+"'; while [ ! -f '"+goOn+"' ]; do /bin/sleep 0.05; done; ", 1))
	done := make(chan struct{})
	quit := make(chan struct{})
	go func() {
		defer close(done)
		for {
			if _, err := os.Stat(started); err == nil {
				break
			}
			select {
			case <-quit:
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
		do()
		if err := os.WriteFile(goOn, nil, 0o600); err != nil {
			e.t.Error(err)
		}
	}()
	return func() { close(quit); <-done }
}

func TestMachineCmdARuleAddedDuringTheSyncStopsTheLastRequest(t *testing.T) { // f-r7yg
	e := newIenv(t)
	e.login()
	wait := e.duringScan(func() {
		var out, errOut bytes.Buffer
		if code := run(context.Background(), []string{"deny", orgRepo, "--config", filepath.Join(e.cfgDir, "config.json")},
			os.Getenv, strings.NewReader(""), &out, &errOut); code != 0 {
			e.t.Errorf("deny: %d %s", code, errOut.String())
		}
	})
	code, out, errOut := e.add(e.repo, "--json")
	wait()
	r := report1(t, out)
	if code != 7 || r.State != "not_installed" || !strings.Contains(r.Error, "is denied") {
		t.Fatalf("exit %d %s %s", code, out, errOut)
	}
	paths := e.hq.paths()
	if _, after, ok := strings.Cut(paths, "POST /v1/relay-tokens"); !ok || strings.Contains(after, "GET /v1/me") || strings.Contains(after, "/v1/events") {
		t.Errorf("requests after the token: %s", paths)
	}
}
