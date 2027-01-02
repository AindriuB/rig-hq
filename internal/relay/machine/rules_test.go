package machine

import (
	"os"
	"os/exec"
	"reflect"
	"slices"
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
	for _, key := range []string{"github.com/me/a", "github.com/Me/a/b", "github.com/Me", "github.com/Me/..", "github.com/Me/.", "github.com/Me/", "gitlab.com/Me/a"} {
		if d := decide(t, f, home, rem("origin", key)); d.Allowed {
			t.Errorf("%s allowed", key)
		}
	}
	if d := decide(t, f, work, rem("origin", "github.com/Me/a")); d.Allowed {
		t.Errorf("another server allowed: %+v", d)
	}
	f = File{V: 1, Rules: []Rule{allow("github.com/me/a", home, "T")}}
	for _, key := range []string{"github.com/me/A", "github.com/me/a/b"} {
		if d := decide(t, f, home, rem("origin", key)); d.Allowed {
			t.Errorf("exact rule allowed %s", key)
		}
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
		{"github.com/me/notes", "GitHub.com/me/notes"},
		{"github.com/Me/*", "github.com/me/notes"},
	} {
		f := File{V: 1, Rules: append([]Rule{deny(c.deny)}, rules...)}
		d := decide(t, f, home, rem("other", c.key), rem("origin", "github.com/me/ok"))
		if d.Allowed || d.Why != Denied || d.Remote != "other" {
			t.Errorf("deny %s, key %s: %+v", c.deny, c.key, d)
		}
	}
	// A deny holds for every server, even one written by hand with a server.
	handDeny := Rule{Action: ActionDeny, Match: "github.com/me/notes", Server: work}
	if d := decide(t, File{V: 1, Rules: append([]Rule{handDeny}, rules...)}, home, rem("origin", "github.com/me/notes")); d.Why != Denied {
		t.Errorf("deny with a server: %+v", d)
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
	// Servers leaves out each server that holds the repo.
	mine, client := allow("github.com/me/*", home, "T"), allow("github.com/client/*", work, "W")
	for name, c := range map[string]struct {
		f    File
		want []string
	}{
		"not covered": {File{V: 1, Rules: []Rule{mine, client}}, []string{home}},
		"denied":      {File{V: 1, Rules: []Rule{mine, allow("github.com/me/*", work, "W"), deny("github.com/me/a")}}, nil},
		"turned off":  {File{V: 1, Rules: []Rule{mine, allow("github.com/me/*", work, "W")}, Repos: []Repo{{CommonDir: dir, Server: home}}}, nil}, // off: an owner's rule takes it nowhere new
	} {
		got, err := c.f.Servers(dir, []Remote{rem("origin", "github.com/me/a")})
		var servers []string
		for _, a := range got {
			servers = append(servers, a.Server)
		}
		if err != nil || !reflect.DeepEqual(servers, c.want) {
			t.Errorf("%s: %v %v, want %v", name, servers, err, c.want)
		}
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
		{CommonDir: dir, Repo: "github.com/me/a", Server: work, On: true, Team: "other-server"},
	}}
	d := decide(t, f, home, rem("origin", "github.com/me/a"))
	if !d.Allowed || d.Teams["github.com/me/a"] != "T" {
		t.Fatalf("another record applied: %+v", d)
	}
	// By hand, two records for one repo and server: an off one still holds.
	f.Repos = []Repo{{CommonDir: dir, Server: home, On: true}, {CommonDir: dir, Server: home}}
	if d := decide(t, f, home, rem("origin", "github.com/me/a")); d.Why != TurnedOff {
		t.Errorf("second record off: %+v", d)
	}
	// Either spelling of the directory finds the record.
	f.Repos = []Repo{{CommonDir: dir + "/", Server: home}}
	for _, commonDir := range []string{dir, dir + "/."} {
		if d, err := f.Decide(commonDir, home, []Remote{rem("origin", "github.com/me/a")}); err != nil || d.Why != TurnedOff {
			t.Errorf("%s: %+v %v", commonDir, d, err)
		}
	}
}

func TestRulesAllowTurnsOnOnlyItsOwnRepo(t *testing.T) {
	f := File{V: 1, Repos: []Repo{
		{CommonDir: dir, Repo: "github.com/me/a", Server: home},
		{CommonDir: "/repos/y/.git", Repo: "github.com/me/b", Server: home},
		{CommonDir: dir, Repo: "github.com/me/a", Server: work},
		{CommonDir: "/repos/z/.git", Repo: "github.com/me/A", Server: home},
	}}
	if err := f.Allow("github.com/me/a", home, "T"); err != nil {
		t.Fatal(err)
	}
	if got := []bool{f.Repos[0].On, f.Repos[1].On, f.Repos[2].On, f.Repos[3].On}; !reflect.DeepEqual(got, []bool{true, false, false, false}) {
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
	// Each of these is a rule of its own, beside the ones before it.
	for _, err := range []error{
		f.Allow("github.com/me/a", home, "T"),
		f.Deny("github.com/me/a"),
		f.Allow("github.com/me/A", home, "upper"),
		f.Deny("github.com/me/g/*"),
		f.Deny("github.com/me/g"),
		f.Allow("github.com/me/*", home, "new"),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	want = []Rule{
		allow("github.com/me/*", home, "new"),
		allow("github.com/me/a", home, "T"), deny("github.com/me/a"),
		allow("github.com/me/A", home, "upper"),
		deny("github.com/me/g/*"), deny("github.com/me/g"),
	}
	if !reflect.DeepEqual(f.Rules, want) {
		t.Fatalf("added: %+v", f.Rules)
	}
	for _, key := range []string{"github.com/me/a", "github.com/me/g"} {
		if d := decide(t, f, home, rem("origin", key)); d.Why != Denied {
			t.Errorf("%s: %+v", key, d)
		}
	}
	found, err = f.Remove(ActionDeny, "github.com/me/a", "")
	if want = slices.Delete(want, 2, 3); err != nil || !found || !reflect.DeepEqual(f.Rules, want) {
		t.Fatalf("remove deny: %v %v %+v", found, err, f.Rules)
	}
	// A rule written twice by hand is removed altogether.
	f.Rules = []Rule{allow("github.com/me/a", home, "T"), allow("github.com/me/a", home, "T")}
	if found, err = f.Remove(ActionAllow, "github.com/me/a", home); err != nil || !found || len(f.Rules) != 0 {
		t.Fatalf("remove twice: %v %v %+v", found, err, f.Rules)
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
		"bad action": {V: 1, Rules: []Rule{{Action: "Deny", Match: "github.com/me/a", Server: home, Team: "T"}}},
		"no team":    {V: 1, Rules: []Rule{allow("github.com/me/a", home, "")}},
		"no server":  {V: 1, Rules: []Rule{allow("github.com/me/a", "", "T")}},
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

// A key with one path part has an exact rule, which matches that key alone.
func TestOnePartKeyPattern(t *testing.T) {
	p, err := ParsePattern("git.example.com/notes")
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]bool{
		"git.example.com/notes": true, "git.example.com/notes/x": false, "git.example.com/other": false,
	} {
		if p.allows(key) != want || p.denies(key) != want {
			t.Errorf("%s: allows %t, denies %t", key, p.allows(key), p.denies(key))
		}
	}
	for _, bad := range []string{"git.example.com/*", "git.example.com", "git.example.com/notes.git"} {
		if _, err := ParsePattern(bad); err == nil {
			t.Errorf("%q is taken", bad)
		}
	}
}

func TestRulesAnExactRuleForEachKeyOfARepoTurnedOff(t *testing.T) { // f-gr7h (1)
	f := File{V: Version, Rules: []Rule{allow("h/o/a", "b", "t"), allow("h/p/*", "b", "t")},
		Repos: []Repo{{CommonDir: "/x", Server: "a"}}}
	d, err := f.Decide("/x", "b", []Remote{rem("origin", "h/o/a"), rem("up", "h/p/c")})
	if err != nil || d.Why != OffElsewhere || d.Key != "h/p/c" {
		t.Fatalf("%+v %v", d, err)
	}
}

func TestRulesARepoTurnedOffNeedsOneExactRule(t *testing.T) { // f-gr7h (2)
	f := File{V: Version, Rules: []Rule{allow("h/o/*", "b", "t")}, Repos: []Repo{{CommonDir: "/x", Server: "a"}}}
	d, err := f.Decide("/x", "b", []Remote{rem("origin", "h/o/a*b")})
	if err != nil || d.Why != OffElsewhere {
		t.Fatalf("%+v %v", d, err)
	}
}

// A rule that install wrote for one folder sends no other folder that is off
// everywhere; for the rest it is as any exact rule.
func TestRulesAnInstallRuleNamesAFolderThatIsOff(t *testing.T) { // off rule, 7
	const key, other = "github.com/me/a", "/repos/y/.git"
	for name, c := range map[string]struct {
		dirs    []string
		on, off bool // records of the folder at work
		want    Why
	}{
		"off, the rule lists another":  {dirs: []string{other}, off: true, want: OffElsewhere},
		"off, the rule lists it too":   {dirs: []string{other, dir + "/"}, off: true},
		"off, the rule has no list":    {off: true},
		"on, the rule lists another":   {dirs: []string{other}, on: true},
		"known nowhere, lists another": {dirs: []string{other}},
		"on and off, lists another":    {dirs: []string{other}, on: true, off: true},
	} {
		t.Run(name, func(t *testing.T) {
			rule := allow(key, home, "exact")
			rule.CommonDirs = c.dirs
			f := File{V: Version, Rules: []Rule{allow("github.com/me/*", home, "owner"), rule}}
			if c.on {
				f.Repos = append(f.Repos, Repo{CommonDir: dir, Server: work, On: true})
			}
			if c.off {
				f.Repos = append(f.Repos, Repo{CommonDir: dir, Server: "https://third.example"})
			}
			d := decide(t, f, home, rem("origin", key))
			if d.Why != c.want || d.Allowed != (c.want == "") {
				t.Fatalf("%+v", d)
			}
			if d.Allowed && d.Teams[key] != "exact" || !d.Allowed && d.Key != key || f.RuleTeam(home, key) != "exact" {
				t.Errorf("%+v, the rules' team %q", d, f.RuleTeam(home, key))
			}
		})
	}
}

func TestRulesInstallAddsItsFolderAndAllowClearsTheList(t *testing.T) { // off rule, 7
	const key, two = "github.com/me/a", "/repos/y/.git"
	f := File{V: Version, Repos: []Repo{{CommonDir: two, Repo: key, Server: home}}}
	step := func(what string, err error, team string, dirs ...string) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		want := []Rule{{Action: ActionAllow, Match: key, Server: home, Team: team, CommonDirs: dirs}}
		if !reflect.DeepEqual(f.Rules, want) {
			t.Fatalf("%s: %+v, want %+v", what, f.Rules, want)
		}
	}
	step("install", f.AllowFolder(key, home, "T", dir+"/"), "T", dir)
	step("again", f.AllowFolder(key, home, "T", dir), "T", dir)
	step("another folder", f.AllowFolder(key, home, "U", two), "U", dir, two)
	if f.Repos[0].On {
		t.Error("install's rule turned a record on")
	}
	step("allow", f.Allow(key, home, "V"), "V")
	if !f.Repos[0].On {
		t.Error("allow did not turn the record on")
	}
	step("install after allow", f.AllowFolder(key, home, "W", dir), "W")
	if err := f.AllowFolder("github.com/me/*", home, "T", dir); err == nil {
		t.Error("install wrote an owner rule")
	}
}

func TestRulesTheFoldersOfARuleAreKeptInTheFile(t *testing.T) { // off rule, 7
	const key = "github.com/me/a"
	path := scratch(t)
	if err := Update(path, func(f *File) error {
		f.Repos = []Repo{{CommonDir: dir, Server: work}}
		return f.AllowFolder(key, home, "T", "/repos/y/.git")
	}); err != nil {
		t.Fatal(err)
	}
	if err := Update(path, func(f *File) error { return f.Deny("github.com/me/b") }); err != nil {
		t.Fatal(err)
	}
	f, err := Load(path)
	if err != nil || len(f.Rules) != 2 || !slices.Equal(f.Rules[0].CommonDirs, []string{"/repos/y/.git"}) {
		t.Fatalf("%+v %v", f.Rules, err)
	}
	if d := decide(t, f, home, rem("origin", key)); d.Why != OffElsewhere {
		t.Errorf("another folder's rule: %+v", d)
	}
	// As every file until now: a rule with no such field is one of allow.
	if err := os.WriteFile(path, []byte(`{"v":1,"rules":[{"action":"allow","match":"`+key+`","server":"`+home+`","team":"T"}],
"repos":[{"commonDir":"`+dir+`","server":"`+work+`"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if f, err = Load(path); err != nil {
		t.Fatal(err)
	}
	if d := decide(t, f, home, rem("origin", key)); !d.Allowed {
		t.Errorf("a rule without the field: %+v", d)
	}
}

func TestOffRecordWinsInEitherOrder(t *testing.T) {
	for _, on := range []bool{false, true} {
		f := File{V: 1, Rules: []Rule{allow("github.com/me/*", home, "T")}, Repos: []Repo{
			{Server: home, CommonDir: dir, On: on}, {Server: home, CommonDir: dir, On: !on},
		}}
		if d := decide(t, f, home, rem("origin", "github.com/me/a")); d.Why != TurnedOff || d.Allowed {
			t.Fatal(d)
		}
	}
}
