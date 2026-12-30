package machine

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
)

// Rule actions.
const (
	ActionAllow = "allow"
	ActionDeny  = "deny"
)

// Rule allows a pattern to one server and team, or denies it everywhere.
type Rule struct {
	Action string `json:"action"`
	Match  string `json:"match"`
	Server string `json:"server,omitempty"`
	Team   string `json:"team,omitempty"`
}

// Remote is one git remote: the keys of its URLs, and whether any URL has none.
type Remote struct {
	Name     string
	Keys     []string
	Unusable bool
}

// Why names the row of the decision that held a repo; "" means allowed.
type Why string

const (
	NoRemote  Why = "no remote"
	Denied    Why = "denied"
	Unusable  Why = "unusable remote"
	TurnedOff Why = "turned off"
	NoRule    Why = "no rule"
	// OffElsewhere holds a repo that was turned off from a server that only a
	// rule for its owner gives it.
	OffElsewhere Why = "turned off elsewhere"
)

// Decision says whether a repo may be sent to one server.
type Decision struct {
	Allowed bool
	// Teams is the team of each matched key, set when allowed. Ask for the team
	// of the key that is sent: two keys may belong to two teams.
	Teams map[string]string
	Why   Why
	// Remote and Key name what held the repo, where one did.
	Remote, Key string
}

// Reason describes why a repo is held; "" when it is allowed. Text from the
// repo is quoted.
func (d Decision) Reason() string {
	switch d.Why {
	case NoRemote:
		return "the repo has no remote"
	case Denied:
		return fmt.Sprintf("remote %q: %q is denied", d.Remote, d.Key)
	case Unusable:
		return fmt.Sprintf("remote %q has a URL that names no host and path", d.Remote)
	case TurnedOff:
		return "the repo is turned off for this server"
	case NoRule:
		return fmt.Sprintf("remote %q: no allow rule for %q", d.Remote, d.Key)
	case OffElsewhere:
		return fmt.Sprintf("the repo was turned off, so a rule for an owner does not send %q here; rig-relay allow for exactly this repo, or install --repo, does", d.Key)
	}
	return ""
}

// Allowance is one server that allows a repo, with the team of each key.
type Allowance struct {
	Server string
	Teams  map[string]string
}

// Pattern is a parsed rule match: host/name, host/owner/…/name or
// host/owner/…/*.
type Pattern struct {
	host  string
	path  []string
	owner bool // ends in *, which path does not hold
}

// ParsePattern parses a rule's match.
func ParsePattern(s string) (Pattern, error) {
	bad := func(why string) (Pattern, error) {
		return Pattern{}, fmt.Errorf("bad pattern %q: %s", s, why)
	}
	if strings.ContainsFunc(s, unicode.IsControl) {
		return bad("it holds a control character")
	}
	parts := strings.Split(s, "/")
	if len(parts) < 2 || len(parts) == 2 && parts[1] == "*" {
		return bad("want host/owner/name, host/name or host/owner/*")
	}
	if strings.ContainsAny(parts[0], "*:@ ") {
		return bad("the first part must be a host name")
	}
	p := Pattern{host: strings.ToLower(parts[0]), path: parts[1:]}
	if p.path[len(p.path)-1] == "*" {
		p.owner, p.path = true, p.path[:len(p.path)-1]
	}
	for _, part := range append([]string{p.host}, p.path...) {
		switch {
		case part == "" || part == "." || part == "..":
			return bad("it has an empty, \".\" or \"..\" part")
		case strings.Contains(part, "*"):
			return bad("* may only be the whole last part, after a host and an owner")
		}
	}
	if !p.owner && strings.HasSuffix(strings.ToLower(p.path[len(p.path)-1]), ".git") {
		return bad("leave off .git")
	}
	return p, nil
}

// String is the form kept in the file, with the host in lower case.
func (p Pattern) String() string {
	s := p.host + "/" + strings.Join(p.path, "/")
	if p.owner {
		s += "/*"
	}
	return s
}

// allows compares exactly, except the host; * stands for one part.
func (p Pattern) allows(key string) bool {
	host, rest, _ := strings.Cut(key, "/")
	parts := strings.Split(rest, "/")
	if strings.ToLower(host) != p.host {
		return false
	}
	if !p.owner {
		return slices.Equal(parts, p.path)
	}
	n := len(p.path)
	if len(parts) != n+1 || !slices.Equal(parts[:n], p.path) {
		return false
	}
	return parts[n] != "" && parts[n] != "." && parts[n] != ".."
}

// denies ignores letter case and spare slashes or .git; * also covers deeper
// paths.
func (p Pattern) denies(key string) bool {
	parts := slices.DeleteFunc(strings.Split(key, "/"), func(s string) bool { return s == "" || s == "." })
	if len(parts) == 0 || !strings.EqualFold(parts[0], p.host) {
		return false
	}
	parts = parts[1:]
	if n := len(parts) - 1; n >= 0 && strings.HasSuffix(strings.ToLower(parts[n]), ".git") {
		parts[n] = parts[n][:len(parts[n])-len(".git")]
	}
	if p.owner {
		return len(parts) > len(p.path) && slices.EqualFunc(parts[:len(p.path)], p.path, strings.EqualFold)
	}
	return slices.EqualFunc(parts, p.path, strings.EqualFold)
}

// Decide says whether the repo of commonDir may be sent to server. The first
// case that holds it wins. An error means: send nothing.
func (f File) Decide(commonDir, server string, remotes []Remote) (Decision, error) {
	if err := f.validate(); err != nil {
		return Decision{}, err
	}
	f.Adopt(commonDir)
	if len(remotes) == 0 {
		return Decision{Why: NoRemote}, nil
	}
	var allows, denies []Pattern
	var ruleTeams []string // of allows
	for _, r := range f.Rules {
		p, err := ParsePattern(r.Match)
		if err != nil {
			return Decision{}, err
		}
		switch {
		case r.Action == ActionDeny:
			denies = append(denies, p)
		case r.Server == server:
			allows, ruleTeams = append(allows, p), append(ruleTeams, r.Team)
		}
	}
	for _, r := range remotes {
		for _, key := range r.Keys {
			if slices.ContainsFunc(denies, func(p Pattern) bool { return p.denies(key) }) {
				return Decision{Why: Denied, Remote: r.Name, Key: key}, nil
			}
		}
	}
	for _, r := range remotes {
		if r.Unusable || len(r.Keys) == 0 {
			return Decision{Why: Unusable, Remote: r.Name}, nil
		}
	}
	recordTeam, here, on, off := "", false, false, false
	for _, rec := range f.Repos {
		if filepath.Clean(rec.CommonDir) != filepath.Clean(commonDir) {
			continue
		}
		on, off = on || rec.On, off || !rec.On
		if rec.Server != server {
			continue
		}
		if !rec.On {
			return Decision{Why: TurnedOff}, nil
		}
		here, recordTeam = true, rec.Team
	}
	// A repo that is off and nowhere on goes to a new server only when a rule
	// names it: for each key that a rule can name, and for one at least.
	named, exactly := off && !on && !here, false
	teams := map[string]string{}
	for _, r := range remotes {
		for _, key := range r.Keys {
			covered, isExact, exact, owner := false, false, "", "" // the first rule of each kind
			for i, p := range allows {
				if !p.allows(key) {
					continue
				}
				covered = true
				if p.owner {
					owner = cmp.Or(owner, ruleTeams[i])
				} else {
					isExact, exact = true, cmp.Or(exact, ruleTeams[i])
				}
			}
			if !covered {
				return Decision{Why: NoRule, Remote: r.Name, Key: key}, nil
			}
			exactly = exactly || isExact
			if named && !isExact && Commands(key, "", "") != nil {
				return Decision{Why: OffElsewhere, Remote: r.Name, Key: key}, nil
			}
			teams[key] = cmp.Or(recordTeam, exact, owner)
		}
	}
	if named && !exactly {
		return Decision{Why: OffElsewhere, Remote: remotes[0].Name, Key: remotes[0].Keys[0]}, nil
	}
	return Decision{Allowed: true, Teams: teams}, nil
}

// RuleTeam is the team that the rules alone give key at server, or "".
func (f File) RuleTeam(server, key string) string {
	f.Repos = nil
	d, err := f.Decide("", server, []Remote{{Keys: []string{key}}})
	if err != nil {
		return ""
	}
	return d.Teams[key]
}

// Adopt gives commonDir the off records that name its folder under another git
// directory, as uninstall of a clone that is away records one. A record whose
// own directory is still a repo stays off there, without the folder. It changes
// no slice that f shares, and reports whether it changed anything.
func (f *File) Adopt(commonDir string) bool {
	want, err := os.Stat(commonDir)
	if err != nil {
		return false
	}
	repos, changed := slices.Clone(f.Repos), false
	for i := 0; i < len(repos); i++ {
		r := repos[i]
		if r.On || r.Path == "" || filepath.Clean(r.CommonDir) == filepath.Clean(commonDir) {
			continue
		}
		// Only a record with no key can name a folder inside the repo.
		if !isDir(gitDir(r.Path, r.Repo == "" && filepath.Clean(r.CommonDir) == filepath.Join(r.Path, ".git")), want) {
			continue
		}
		changed = true
		at := slices.IndexFunc(repos, func(o Repo) bool {
			return o.Server == r.Server && filepath.Clean(o.CommonDir) == filepath.Clean(commonDir)
		})
		if at >= 0 {
			repos[at].On = false
		}
		switch {
		case isGitDir(r.CommonDir) && !isDir(r.CommonDir, want):
			repos[i].Path = ""
			if at < 0 {
				repos = append(repos, Repo{CommonDir: commonDir, Server: r.Server, Path: r.Path, Move: r.Move})
			}
		case at < 0:
			repos[i].CommonDir = commonDir
		default:
			repos[at].Account = cmp.Or(repos[at].Account, r.Account)
			repos = slices.Delete(repos, i, i+1)
			i--
		}
	}
	if changed {
		f.Repos = repos
	}
	return changed
}

// gitDir is the common git directory git would find from folder, or "". up
// looks above the folder too. It runs nothing.
func gitDir(folder string, up bool) string {
	if info, err := os.Stat(folder); err != nil || !info.IsDir() {
		return ""
	}
	// inside gives name as seen from dir.
	inside := func(dir, name string) string {
		if filepath.IsAbs(name) {
			return name
		}
		return filepath.Join(dir, name)
	}
	for dir := folder; ; dir = filepath.Dir(dir) {
		found := filepath.Join(dir, ".git")
		info, err := os.Stat(found)
		switch {
		case err == nil && !info.IsDir():
			b, err := os.ReadFile(found)
			name, ok := strings.CutPrefix(strings.TrimSpace(string(b)), "gitdir: ")
			if err != nil || !ok {
				return ""
			}
			found = inside(dir, name)
		case err != nil && isGitDir(dir): // bare
			found = dir
		case err != nil && up && filepath.Dir(dir) != dir:
			continue
		}
		if b, err := os.ReadFile(filepath.Join(found, "commondir")); err == nil {
			found = inside(found, strings.TrimSpace(string(b)))
		}
		real, err := filepath.EvalSymlinks(found)
		if err != nil {
			return ""
		}
		return real
	}
}

func isGitDir(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, "HEAD"))
	return err == nil
}

// isDir says whether path is the directory that want describes.
func isDir(path string, want os.FileInfo) bool {
	got, err := os.Stat(path)
	return err == nil && os.SameFile(got, want)
}

// Servers lists every server that allows the repo, in the order of the rules.
func (f File) Servers(commonDir string, remotes []Remote) ([]Allowance, error) {
	if err := f.validate(); err != nil {
		return nil, err
	}
	var out []Allowance
	seen := map[string]bool{}
	for _, r := range f.Rules {
		if r.Action != ActionAllow || seen[r.Server] {
			continue
		}
		seen[r.Server] = true
		d, err := f.Decide(commonDir, r.Server, remotes)
		if err != nil {
			return nil, err
		}
		if d.Allowed {
			out = append(out, Allowance{r.Server, d.Teams})
		}
	}
	return out, nil
}

// Allow adds the rule once; adding it again sets its team. A rule for exactly
// one repo also turns that repo on again for the server.
func (f *File) Allow(match, server, team string) error {
	p, err := ParsePattern(match)
	if err != nil {
		return err
	}
	if server == "" || team == "" {
		return errors.New("an allow rule needs a server and a team")
	}
	if i := f.find(ActionAllow, p, server); i >= 0 {
		f.Rules[i].Team = team
	} else {
		f.Rules = append(f.Rules, Rule{Action: ActionAllow, Match: p.String(), Server: server, Team: team})
	}
	if p.owner {
		return nil
	}
	// A record left at another directory of its folder moves first, so that
	// none is turned on where no repo is.
	for _, r := range slices.Clone(f.Repos) {
		if !r.On && r.Server == server && p.allows(r.Repo) {
			f.Adopt(gitDir(r.Path, false))
		}
	}
	for i := range f.Repos {
		if f.Repos[i].Server == server && p.allows(f.Repos[i].Repo) {
			f.Repos[i].On = true
		}
	}
	return nil
}

// Deny adds a deny rule once.
func (f *File) Deny(match string) error {
	p, err := ParsePattern(match)
	if err != nil {
		return err
	}
	if f.find(ActionDeny, p, "") < 0 {
		f.Rules = append(f.Rules, Rule{Action: ActionDeny, Match: p.String()})
	}
	return nil
}

// Remove deletes a rule and reports whether it was there. server is ignored for
// a deny rule.
func (f *File) Remove(action, match, server string) (bool, error) {
	p, err := ParsePattern(match)
	if err != nil {
		return false, err
	}
	found := false
	for i := f.find(action, p, server); i >= 0; i = f.find(action, p, server) {
		f.Rules, found = slices.Delete(f.Rules, i, i+1), true
	}
	return found, nil
}

func (f File) find(action string, p Pattern, server string) int {
	return slices.IndexFunc(f.Rules, func(r Rule) bool {
		have, err := ParsePattern(r.Match)
		return err == nil && r.Action == action && have.String() == p.String() &&
			(action == ActionDeny || r.Server == server)
	})
}

// Commands are the allow and deny command lines to show for a held repo, quoted
// for a POSIX shell. An unknown server or team shows as URL or TEAM. A key that
// is not one repo's pattern gets none: owner/* would widen the rule.
func Commands(key, server, team string) []string {
	p, err := ParsePattern(key)
	if err != nil || p.owner {
		return nil
	}
	if server == "" {
		server = "URL"
	}
	if team == "" {
		team = "TEAM"
	}
	return []string{
		"rig-relay allow " + quote(key) + " --server " + quote(server) + " --team " + quote(team),
		"rig-relay deny " + quote(key),
	}
}

func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
