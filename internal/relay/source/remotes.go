package source

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// Remote is one git remote and the repo keys of its URLs.
type Remote struct {
	Name     string
	Keys     []string
	Unusable bool // a URL gave no key
}

// Remotes returns every remote of the clone, with the keys of all its fetch and
// push URLs as git rewrites them.
func (r Runner) Remotes(ctx context.Context) ([]Remote, error) {
	remotes, _, err := r.RemotesIn(ctx, "")
	return remotes, err
}

// shownRemote is a remote as git remote -v prints it.
type shownRemote struct {
	name        string
	fetch, push []string
}

// RemotesIn is Remotes, and whether git at Repo finds the git directory
// commonDir, in two git runs while no remote has several URLs.
func (r Runner) RemotesIn(ctx context.Context, commonDir string) ([]Remote, bool, error) {
	out, err := r.run(ctx, "git", "-C", r.Repo, "remote", "-v")
	if err != nil {
		return nil, false, err
	}
	config, err := r.config(ctx)
	if err != nil {
		return nil, false, err
	}
	belongs := commonDir != "" && r.reads(config, commonDir)
	shown, ok := parseRemotes(string(out))
	// git remote -v gives one fetch URL: the config says whether there are more.
	urls, last := map[string]int{}, map[string]string{}
	for _, e := range config {
		if !strings.HasPrefix(e.key, "remote.") && !strings.HasPrefix(e.key, "url.") {
			continue
		}
		// Such a name or URL cannot be told apart in the lines of remote -v.
		ok = ok && !strings.ContainsAny(e.key+e.value, "\n\t")
		if name, is := strings.CutSuffix(strings.TrimPrefix(e.key, "remote."), ".url"); is && strings.HasPrefix(e.key, "remote.") {
			urls[name]++
			last[name] = e.value
		}
	}
	if !ok {
		// Read as if nothing were known: git remote, then two runs for each.
		names, err := r.run(ctx, "git", "-C", r.Repo, "remote")
		if err != nil {
			return nil, false, err
		}
		shown = nil
		for _, name := range strings.Split(string(names), "\n") {
			if name != "" {
				shown = append(shown, shownRemote{name: name})
			}
		}
		urls = nil
	}
	var remotes []Remote
	for _, v := range shown {
		// A remote can be named after its URL, so the name is redacted too.
		m := Remote{Name: redactURL(v.name)}
		all := append(slices.Clone(v.fetch), v.push...)
		if urls[v.name] != 1 || last[v.name] == "" || len(v.fetch) != 1 || len(v.push) == 0 {
			if all, err = r.urls(ctx, v.name); err != nil {
				return nil, false, fmt.Errorf("%s remote: %w", m.Name, err)
			}
		}
		for _, u := range all {
			key, ok := remoteKey(u)
			switch {
			case !ok:
				m.Unusable = true
			case !slices.Contains(m.Keys, key):
				m.Keys = append(m.Keys, key)
			}
		}
		remotes = append(remotes, m)
	}
	return remotes, belongs, nil
}

// urls is all fetch URLs of a remote, then all its push URLs.
func (r Runner) urls(ctx context.Context, name string) (all []string, err error) {
	for _, args := range [][]string{{"--all"}, {"--push", "--all"}} {
		urls, err := r.run(ctx, "git", append(append([]string{"-C", r.Repo, "remote", "get-url"}, args...), "--", name)...)
		if err != nil {
			return nil, err
		}
		all = append(all, strings.Split(strings.TrimSuffix(string(urls), "\n"), "\n")...)
	}
	return all, nil
}

// parseRemotes reads git remote -v; ok is false for a line it cannot be sure of.
func parseRemotes(out string) (remotes []shownRemote, ok bool) {
	for _, line := range strings.Split(out, "\n") {
		if line == "" {
			continue
		}
		name, rest, found := strings.Cut(line, "\t")
		if !found {
			return nil, false
		}
		if len(remotes) == 0 || remotes[len(remotes)-1].name != name {
			remotes = append(remotes, shownRemote{name: name})
		}
		last := &remotes[len(remotes)-1]
		// A partial clone's filter follows the fetch URL.
		if i := strings.LastIndex(rest, " (fetch) ["); i >= 0 && strings.HasSuffix(rest, "]") {
			rest = rest[:i+len(" (fetch)")]
		}
		if u, is := strings.CutSuffix(rest, " (fetch)"); is {
			last.fetch = append(last.fetch, u)
		} else if u, is := strings.CutSuffix(rest, " (push)"); is {
			last.push = append(last.push, u)
		} else if rest != "" {
			return nil, false
		}
	}
	return remotes, true
}

type configEntry struct{ scope, origin, key, value string }

// config is the settings of remotes and URL rewriting, and where each is from.
func (r Runner) config(ctx context.Context) ([]configEntry, error) {
	// GIT_CONFIG would point git config, and no other command, at one file.
	out, err := r.runEnv(ctx, slices.DeleteFunc(os.Environ(), func(v string) bool { return strings.HasPrefix(v, "GIT_CONFIG=") }),
		"git", "-C", r.Repo, "config", "--null", "--show-scope", "--show-origin", "--get-regexp", `^(core\.repositoryformatversion$|remote\.|url\.)`)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return nil, nil // nothing matches
	}
	if err != nil {
		return nil, err
	}
	var entries []configEntry
	fields := strings.Split(string(out), "\x00")
	for i := 0; i+2 < len(fields); i += 3 {
		key, value, _ := strings.Cut(fields[i+2], "\n")
		entries = append(entries, configEntry{fields[i], fields[i+1], key, value})
	}
	return entries, nil
}

// reads says whether the repository's own config, as git read it at Repo, is
// that of commonDir. Every such version setting must be: one of a config that
// only includes the other's is not.
func (r Runner) reads(config []configEntry, commonDir string) bool {
	want, err := os.Stat(filepath.Join(commonDir, "config"))
	if err != nil {
		return false
	}
	found := false
	for _, e := range config {
		if e.scope != "local" || e.key != "core.repositoryformatversion" {
			continue
		}
		path, ok := strings.CutPrefix(e.origin, "file:")
		if !filepath.IsAbs(path) {
			path = filepath.Join(r.Repo, path)
		}
		got, err := os.Stat(path)
		if !ok || err != nil || !os.SameFile(got, want) {
			return false
		}
		found = true
	}
	return found
}

// helperURL is git's <transport>::<address> form, which names no host.
var helperURL = regexp.MustCompile(`^[A-Za-z0-9+.-]+::`)

// remoteKey is RepoKey, refusing what RepoKey would read as a host but is not.
func remoteKey(u string) (string, bool) {
	u = strings.TrimSpace(u)
	if helperURL.MatchString(u) || strings.HasPrefix(strings.ToLower(u), "file:") {
		return "", false
	}
	key, err := RepoKey(u)
	return key, err == nil
}

// redactURL drops the user name and password from a remote URL. It cuts at the
// last '@', so an unencoded one in a password cannot leave part of it behind.
func redactURL(u string) string {
	at := strings.LastIndex(u, "@")
	if at < 0 {
		return u
	}
	start := 0
	if i := strings.Index(u, "://"); i >= 0 && i < at {
		start = i + 3
	}
	return u[:start] + u[at+1:]
}

var textCredentials = regexp.MustCompile(`://[^\s'"]*@`)

// redactText drops the credentials of any URL in a command's error output.
func redactText(s string) string { return textCredentials.ReplaceAllString(s, "://") }
