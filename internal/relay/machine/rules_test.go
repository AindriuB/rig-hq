package machine

import (
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"
)

const (
	home = "https://rig.home.example"
	work = "https://rig.work.example"
	dir  = "/repos/x/.git"
)

func rem(name string, keys ...string) Remote { return Remote{Name: name, Keys: keys} }

func allow(match, server, team string) Rule {
	return Rule{Action: ActionAllow, Match: match, Server: server, Team: team}
}

func deny(match string) Rule { return Rule{Action: ActionDeny, Match: match} }

func decide(t *testing.T, f File, server string, remotes ...Remote) Decision {
	t.Helper()
	d, err := f.Decide(dir, server, remotes)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestRulesEveryKeyOfEveryRemoteMustBeAllowed(t *testing.T) {
	f := File{V: 1, Rules: []Rule{allow("github.com/me/*", home, "T"), allow("github.com/client/app", work, "W")}}
	if d := decide(t, f, home, rem("origin", "github.com/me/a", "github.com/me/b")); !d.Allowed || d.Teams["github.com/me/a"] != "T" || d.Teams["github.com/me/b"] != "T" {
		t.Fatalf("covered repo: %+v", d)
	}
	for name, remotes := range map[string][]Remote{
		"second remote":            {rem("origin", "github.com/me/a"), rem("up", "github.com/client/app")},
		"second key of one remote": {rem("up", "github.com/me/a", "github.com/client/app")},
	} {
		d := decide(t, f, home, remotes...)
		if d.Allowed || d.Why != NoRule || d.Remote != "up" || d.Key != "github.com/client/app" {
			t.Errorf("%s: %+v", name, d)
		}
		if r := d.Reason(); !strings.Contains(r, `"up"`) || !strings.Contains(r, "github.com/client/app") {
			t.Errorf("%s: reason %q", name, r)
		}
	}
}

func TestRulesAllowIsExactExceptTheHost(t *testing.T) {
	f := File{V: 1, Rules: []Rule{allow("GitHub.com/Me/*", home, "T")}}
	if d := decide(t, f, home, rem("origin", "github.com/Me/a")); !d.Allowed {
		t.Errorf("host case: %+v", d)
	}
	for _, key := range []string{"github.com/me/a", "github.com/Me/a/b", "github.com/Me", "github.com/Me/..", "gitlab.com/Me/a"} {
		if d := decide(t, f, home, rem("origin", key)); d.Allowed {
			t.Errorf("%s allowed", key)
		}
	}
	if d := decide(t, f, work, rem("origin", "github.com/Me/a")); d.Allowed {
		t.Errorf("another server allowed: %+v", d)
	}
}

func TestRulesNoRemoteOrNoUsableKeyIsHeld(t *testing.T) {
	f := File{V: 1, Rules: []Rule{allow("github.com/me/*", home, "T")}}
	if d := decide(t, f, home); d.Allowed || d.Why != NoRemote {
		t.Errorf("no remote: %+v", d)
	}
	for name, r := range map[string]Remote{
		"no key":           {Name: "disk", Unusable: true},
		"one url unusable": {Name: "disk", Keys: []string{"github.com/me/a"}, Unusable: true},
		"empty":            {Name: "disk"},
	} {
		d := decide(t, f, home, rem("origin", "github.com/me/a"), r)
		if d.Allowed || d.Why != Unusable || d.Remote != "disk" || !strings.Contains(d.Reason(), `"disk"`) {
			t.Errorf("%s: %+v %q", name, d, d.Reason())
		}
	}
}

func TestRulesDenyWins(t *testing.T) {
	rules := []Rule{allow("github.com/me/*", home, "T"), allow("github.com/me/notes", home, "T"), allow("github.com/me/g/h/i", home, "T")}
	for _, c := range []struct{ deny, key string }{
		{"github.com/me/notes", "github.com/me/notes"},
		{"github.com/Me/Notes", "github.com/me/notes"},
		{"github.com/me/notes", "github.com/ME/NOTES"},
		{"github.com/me/notes", "github.com/me/notes.GIT"},
		{"github.com/me/*", "github.com/me/notes"},
		{"github.com/me/g/*", "github.com/me/g/h/i"},
	} {
		f := File{V: 1, Rules: append([]Rule{deny(c.deny)}, rules...)}
		d := decide(t, f, home, rem("other", c.key), rem("origin", "github.com/me/ok"))
		if d.Allowed || d.Why != Denied || d.Remote != "other" {
			t.Errorf("deny %s, key %s: %+v", c.deny, c.key, d)
		}
	}
	f := File{V: 1, Rules: append([]Rule{deny("github.com/me/notes")}, rules...)}
	for name, remotes := range map[string][]Remote{
		"second remote":            {rem("origin", "github.com/me/ok"), rem("up", "github.com/me/notes")},
		"second key of one remote": {rem("up", "github.com/me/ok", "github.com/me/notes")},
	} {
		d := decide(t, f, home, remotes...)
		if d.Allowed || d.Why != Denied || d.Remote != "up" || d.Key != "github.com/me/notes" {
			t.Errorf("%s: %+v", name, d)
		}
	}
}

func TestRulesTwoServersEachWithItsTeam(t *testing.T) {
	f := File{V: 1, Rules: []Rule{
		allow("github.com/me/*", home, "owner-team"),
		allow("github.com/me/a", home, "exact-team"),
		allow("github.com/me/*", work, "work-team"),
	}}
	got, err := f.Servers(dir, []Remote{rem("origin", "github.com/me/a")})
	if err != nil {
		t.Fatal(err)
	}
	if want := []Allowance{
		{home, map[string]string{"github.com/me/a": "exact-team"}},
		{work, map[string]string{"github.com/me/a": "work-team"}},
	}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	f.Repos = []Repo{{CommonDir: dir, Server: home, On: true, Team: "record-team"}}
	if d := decide(t, f, home, rem("origin", "github.com/me/a")); d.Teams["github.com/me/a"] != "record-team" {
		t.Errorf("record team: %+v", d)
	}
}

func TestRulesEachKeyHasTheTeamOfItsOwnRule(t *testing.T) {
	mine, theirs := allow("github.com/me/*", home, "mine"), allow("github.com/them/*", home, "theirs")
	exact := allow("github.com/them/app", home, "app")
	remotes := []Remote{rem("origin", "github.com/me/a"), rem("upstream", "github.com/them/app")}
	for _, c := range []struct {
		rules    []Rule
		upstream string
	}{
		{[]Rule{mine, exact}, "app"},
		{[]Rule{exact, mine}, "app"},
		{[]Rule{mine, theirs}, "theirs"},
		{[]Rule{theirs, mine}, "theirs"},
	} {
		d := decide(t, File{V: 1, Rules: c.rules}, home, remotes...)
		want := map[string]string{"github.com/me/a": "mine", "github.com/them/app": c.upstream}
		if !d.Allowed || !reflect.DeepEqual(d.Teams, want) {
			t.Errorf("%+v: %+v, want %v", c.rules, d, want)
		}
	}
}

func TestRulesOnlyTheRecordOfThisRepoAndServerApplies(t *testing.T) {
	f := File{V: 1, Rules: []Rule{allow("github.com/me/*", home, "T")}, Repos: []Repo{
		{CommonDir: "/repos/y/.git", Repo: "github.com/me/b", Server: home, Team: "other-repo"},
		{CommonDir: dir, Repo: "github.com/me/a", Server: work, Team: "other-server"},
	}}
	d := decide(t, f, home, rem("origin", "github.com/me/a"))
	if !d.Allowed || d.Teams["github.com/me/a"] != "T" {
		t.Fatalf("another record applied: %+v", d)
	}
}

func TestRulesAllowTurnsOnOnlyItsOwnRepo(t *testing.T) {
	f := File{V: 1, Repos: []Repo{
		{CommonDir: dir, Repo: "github.com/me/a", Server: home},
		{CommonDir: "/repos/y/.git", Repo: "github.com/me/b", Server: home},
		{CommonDir: dir, Repo: "github.com/me/a", Server: work},
	}}
	if err := f.Allow("github.com/me/a", home, "T"); err != nil {
		t.Fatal(err)
	}
	if got := []bool{f.Repos[0].On, f.Repos[1].On, f.Repos[2].On}; !reflect.DeepEqual(got, []bool{true, false, false}) {
		t.Fatalf("on: %v", got)
	}
}

func TestRulesAllowAndRemoveTellServersApart(t *testing.T) {
	f := File{V: 1}
	for _, r := range []Rule{allow("github.com/me/*", home, "T"), allow("github.com/me/*", work, "W")} {
		if err := f.Allow(r.Match, r.Server, r.Team); err != nil {
			t.Fatal(err)
		}
	}
	want := []Rule{allow("github.com/me/*", home, "T"), allow("github.com/me/*", work, "W")}
	if !reflect.DeepEqual(f.Rules, want) {
		t.Fatalf("allow: %+v", f.Rules)
	}
	found, err := f.Remove(ActionAllow, "github.com/me/*", work)
	if err != nil || !found || !reflect.DeepEqual(f.Rules, want[:1]) {
		t.Fatalf("remove: %v %v %+v", found, err, f.Rules)
	}
}

func TestRulesOffRepoStaysHeldUntilItsExactAllow(t *testing.T) {
	f := File{V: 1, Repos: []Repo{{CommonDir: dir, Repo: "github.com/me/a", Server: home}}}
	remotes := rem("origin", "github.com/me/a")
	if err := f.Allow("github.com/me/*", home, "T"); err != nil {
		t.Fatal(err)
	}
	if d := decide(t, f, home, remotes); d.Allowed || d.Why != TurnedOff {
		t.Fatalf("owner rule: %+v", d)
	}
	if err := f.Allow("github.com/me/a", work, "T"); err != nil {
		t.Fatal(err)
	}
	if d := decide(t, f, home, remotes); d.Allowed {
		t.Fatalf("exact rule for another server: %+v", d)
	}
	if err := f.Allow("github.com/me/a", home, "T"); err != nil {
		t.Fatal(err)
	}
	if d := decide(t, f, home, remotes); !d.Allowed {
		t.Fatalf("exact rule: %+v", d)
	}
}

func TestRulesDecideRefusesAFileItCannotTrust(t *testing.T) {
	for name, f := range map[string]File{
		"version":    {V: 2},
		"bad deny":   {V: 1, Rules: []Rule{deny("notes")}},
		"bad action": {V: 1, Rules: []Rule{{Action: "Deny", Match: "github.com/me/a"}}},
		"no team":    {V: 1, Rules: []Rule{allow("github.com/me/a", home, "")}},
	} {
		if d, err := f.Decide(dir, home, []Remote{rem("origin", "github.com/me/a")}); err == nil || d.Allowed {
			t.Errorf("%s: %+v, %v", name, d, err)
		}
	}
}

func TestRulesCommandsAreQuotedForAShell(t *testing.T) {
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Fatal(err)
	}
	key, team := "github.com/me/a 'b' $(echo hi) `id`", `T" $(x)'`
	cmds := Commands(key, home, team)
	if len(cmds) != 2 {
		t.Fatalf("commands: %q", cmds)
	}
	for i, want := range [][]string{
		{"allow", key, "--server", home, "--team", team},
		{"deny", key},
	} {
		args, ok := strings.CutPrefix(cmds[i], "rig-relay ")
		if !ok {
			t.Fatalf("not a rig-relay command: %s", cmds[i])
		}
		out, err := exec.Command("/bin/sh", "-c", `printf '%s\0' `+args).Output()
		if err != nil {
			t.Fatalf("%s: %v", cmds[i], err)
		}
		if got := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00"); !reflect.DeepEqual(got, want) {
			t.Errorf("%s gave %q, want %q", cmds[i], got, want)
		}
	}
	// A key that would be read as an owner rule is never offered.
	if got := Commands("github.com/me/*", home, "T"); got != nil {
		t.Errorf("wildcard key: %q", got)
	}
}
