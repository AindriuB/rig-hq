package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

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
