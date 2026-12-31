package main

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AindriuB/rig-hq/internal/relay/machine"
	"github.com/AindriuB/rig-hq/internal/relay/multi"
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

// registered is the team of each repo registration that hq was asked for.
func registered(hq *hqFake) (teams []string) {
	for _, r := range hq.calls("POST", "/v1/repo-registrations") {
		_, after, _ := strings.Cut(r.Body, `team="`)
		team, _, _ := strings.Cut(after, `"`)
		teams = append(teams, team)
	}
	return teams
}

// The team that an older relay saved counts only at the server config.json
// names.
func TestMachineCmdFaultTheOldRelaysTeamCountsOnlyAtItsServer(t *testing.T) { // AC2
	// older is a clone of an older relay for server e.server and team alpha,
	// with a login at a second server.
	older := func(t *testing.T, saved string) (*ienv, *hqFake) {
		e := newIenv(t)
		e.hq.teams = []string{"alpha", "beta"}
		if saved == "A" {
			saved = e.server
		}
		e.oldInstall(saved, `,"team":"alpha"`)
		other := e.otherHQ()
		other.set(func() { other.teams = []string{"alpha", "beta"} })
		return e, other
	}
	status := func(e *ienv, server string) (string, []string) {
		_, out, _ := e.run("", "status", "--repo", e.repo, "--server", server, "--json",
			"--config", filepath.Join(e.cfgDir, "config.json"), "--rig", filepath.Join(e.bin, "rig"))
		r := report1(e.t, out)
		return r.Team, r.NextAction
	}
	forBeta := func(e *ienv, other *hqFake) {
		e.t.Helper()
		if got := registered(other); !slices.Equal(got, []string{"beta"}) {
			e.t.Errorf("registered for %q", got)
		}
		if r, _ := e.recordAt(other.url()); !r.On || r.Team != "beta" {
			e.t.Errorf("record %+v", r)
		}
	}
	for name, pattern := range map[string]string{"an owner rule": "github.com/Org/*", "a rule of the repo": orgRepo} {
		t.Run(name, func(t *testing.T) {
			e, other := older(t, "A")
			e.allowTeam(pattern, other.url(), "beta")
			if code, out, errOut := e.uninstallSaved(); code != 0 {
				t.Fatalf("uninstall: %d %s %s", code, out, errOut)
			}
			if r, ok := e.recordAt(other.url()); !ok || r.Team == "alpha" {
				t.Errorf("record %+v", r)
			}
			if r, _ := e.recordAt(e.server); r.Team != "alpha" {
				t.Errorf("record at the saved server %+v", r)
			}
			want := "rig-relay allow '" + orgRepo + "' --server '" + other.url() + "' --team 'beta'"
			team, next := status(e, other.url())
			if team != "beta" || len(next) != 1 || !strings.HasPrefix(next[0], want) {
				t.Errorf("status: team %q, next %q", team, next)
			}
			e.listed(e.repo)
			e.service()
			p := e.waitPair(e.repo, other.url(), multi.Off)
			if len(p.Commands) != 1 || !strings.HasPrefix(p.Commands[0], want) {
				t.Fatalf("status.json: %q", p.Commands)
			}
			if code, out, errOut := e.shown("", p.Commands[0]); code != 0 {
				t.Fatalf("%q: %d %s %s", p.Commands[0], code, out, errOut)
			}
			e.until("it is delivered", func() bool { return len(other.calls("POST", "/v1/events")) > 0 })
			forBeta(e, other)
		})
	}
	for name, off := range map[string]bool{"install": false, "install after uninstall": true} {
		t.Run(name, func(t *testing.T) {
			e, other := older(t, "A")
			e.allowTeam("github.com/Org/*", other.url(), "beta")
			if off {
				if code, out, errOut := e.uninstallSaved(); code != 0 {
					t.Fatalf("uninstall: %d %s %s", code, out, errOut)
				}
			}
			if team, _ := status(e, other.url()); team != "beta" {
				t.Errorf("status: team %q", team)
			}
			if code, out, errOut := e.installAt("", e.repo, other.url()); code != 0 {
				t.Fatalf("install: %d %s %s", code, out, errOut)
			}
			forBeta(e, other)
		})
	}
	for name, c := range map[string]struct {
		saved, want string
	}{"at the saved server": {"A", "alpha"}, "no saved server": {"", "beta"}} {
		t.Run(name, func(t *testing.T) {
			e, _ := older(t, c.saved)
			e.allowTeam("github.com/Org/*", e.server, "beta")
			if code, out, errOut := e.cli("uninstall", "--repo", e.repo); code != 0 {
				t.Fatalf("uninstall: %d %s %s", code, out, errOut)
			}
			if code, out, errOut := e.add(e.repo); code != 0 {
				t.Fatalf("install: %d %s %s", code, out, errOut)
			}
			if r, _ := e.recordAt(e.server); !r.On || r.Team != c.want {
				t.Errorf("record %+v", r)
			}
		})
	}
}
