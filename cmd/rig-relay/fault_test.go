package main

import (
	"testing"

	"github.com/AindriuB/rig-hq/internal/relay/machine"
)

// recordAt is the record of e.repo for server.
func (e *ienv) recordAt(server string) (machine.Repo, bool) {
	e.t.Helper()
	return recordOf(e.machineFile(), e.common(e.repo), server)
}

func TestMachineCmdFaultUninstallTurnsOffAServerOfALoginStore(t *testing.T) { // AC1
	e := newIenv(t)
	e.login()
	other := e.otherHQ() // known from its login store alone
	e.listed(e.repo)
	if code, out, errOut := e.cli("uninstall", "--repo", e.repo); code != 0 {
		t.Fatalf("uninstall: %d %s %s", code, out, errOut)
	}
	if r, ok := e.recordAt(other.url()); !ok || r.On {
		t.Fatalf("not off at the other server: %+v", e.machineFile().Repos)
	}
	e.allowAt("github.com/Org/*", other.url())
	e.service()
	e.waitPair(e.repo, other.url(), "off")
	if got := other.calls("POST", "/v1/events"); len(got) != 0 {
		t.Fatalf("sent %+v", got)
	}
}
