package source

import (
	"context"
	"errors"
	"fmt"
	"maps"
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
	out, err := r.run(ctx, "git", "-C", r.Repo, "remote")
	if err != nil {
		return nil, err
	}
	var remotes []Remote
	for _, name := range strings.Split(string(out), "\n") {
		if name == "" {
			continue
		}
		// A remote can be named after its URL, so the name is redacted too.
		m := Remote{Name: redactURL(name)}
		for _, args := range [][]string{{"--all"}, {"--push", "--all"}} {
			urls, err := r.run(ctx, "git", append(append([]string{"-C", r.Repo, "remote", "get-url"}, args...), "--", name)...)
			if err != nil {
				return nil, fmt.Errorf("%s remote: %w", m.Name, err)
			}
			for _, u := range strings.Split(strings.TrimSuffix(string(urls), "\n"), "\n") {
				key, ok := remoteKey(u)
				switch {
				case !ok:
					m.Unusable = true
				case !slices.Contains(m.Keys, key):
					m.Keys = append(m.Keys, key)
				}
			}
		}
		remotes = append(remotes, m)
	}
	return remotes, nil
}

// RemotesIn says whether the repository at Repo is the one at commonDir, and if
// so gives what Remotes gives, in two git runs where they are known to tell it.
// On any error it is not, and nothing is given.
func (r Runner) RemotesIn(ctx context.Context, commonDir string) ([]Remote, bool, error) {
	config, err := r.config(ctx)
	if err != nil {
		return nil, false, err
	}
	if !r.reads(config, commonDir) {
		return nil, false, nil
	}
	if remotes, shown, ok := predict(config); ok {
		// The run also refuses what the config run does not, as a foreign owner.
		out, err := r.run(ctx, "git", "-C", r.Repo, "remote", "-v")
		if err != nil {
			return nil, false, err
		}
		if string(out) == shown {
			return remotes, true, nil
		}
	}
	remotes, err := r.Remotes(ctx)
	if err != nil {
		return nil, false, err
	}
	return remotes, true, nil
}

var (
	plainName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)
	plainURL  = regexp.MustCompile(`^[\x21-\x7e]+$`)
)

// predict gives the remotes of config, and what git remote -v prints for them.
// ok is false for any setting not known to leave them what Remotes would give.
func predict(config []configEntry) (remotes []Remote, shown string, ok bool) {
	urls := map[string][]string{}
	for _, e := range config {
		if strings.HasPrefix(e.key, "url.") || e.key == "transfer.credentialsinurl" {
			return nil, "", false
		}
		rest, is := strings.CutPrefix(e.key, "remote.")
		if !is {
			continue
		}
		dot := strings.LastIndex(rest, ".")
		if e.scope != "local" || dot < 0 || !plainName.MatchString(rest[:dot]) {
			return nil, "", false
		}
		name := rest[:dot]
		switch rest[dot+1:] {
		case "url":
			urls[name] = append(urls[name], e.value)
		case "fetch", "gh-resolved":
			if _, named := urls[name]; !named {
				urls[name] = nil
			}
		default:
			return nil, "", false
		}
	}
	for _, name := range slices.Sorted(maps.Keys(urls)) {
		if len(urls[name]) != 1 || !plainURL.MatchString(urls[name][0]) {
			return nil, "", false
		}
		u := urls[name][0]
		shown += name + "\t" + u + " (fetch)\n" + name + "\t" + u + " (push)\n"
		m := Remote{Name: name}
		if key, ok := remoteKey(u); ok {
			m.Keys = []string{key}
		} else {
			m.Unusable = true
		}
		remotes = append(remotes, m)
	}
	return remotes, shown, true
}

type configEntry struct{ scope, origin, key, value string }

// config is the settings that decide the remotes, as read for the git directory
// Repo/.git: GIT_DIR stops a search of the folders above.
func (r Runner) config(ctx context.Context) ([]configEntry, error) {
	// GIT_CONFIG would point git config, and no other command, at one file.
	env := slices.DeleteFunc(os.Environ(), func(v string) bool {
		k, _, _ := strings.Cut(v, "=")
		return k == "GIT_CONFIG" || k == "GIT_DIR" || k == "GIT_COMMON_DIR" || k == "GIT_WORK_TREE"
	})
	out, err := r.runEnv(ctx, append(env, "GIT_DIR=.git"), "git", "-C", r.Repo, "config", "--null", "--show-scope", "--show-origin", "--get-regexp",
		`^(core\.repositoryformatversion$|remote\.|url\.|include\.path$|includeif\.|transfer\.credentialsinurl$)`)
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

// reads says whether the common directory git read at Repo is commonDir. The
// first local entry is in that directory's own config: git prints an include
// line before what it includes. The directory is compared, never the file,
// which another repository can link to.
func (r Runner) reads(config []configEntry, commonDir string) bool {
	want, err := os.Stat(commonDir)
	if err != nil {
		return false
	}
	i := slices.IndexFunc(config, func(e configEntry) bool { return e.scope == "local" })
	if i < 0 {
		return false
	}
	path, ok := strings.CutPrefix(config[i].origin, "file:")
	if !filepath.IsAbs(path) {
		path = r.Repo + string(filepath.Separator) + path
	}
	// Split, unlike Dir, leaves ".." for the system to follow.
	dir, _ := filepath.Split(path)
	got, err := os.Stat(dir)
	return ok && err == nil && os.SameFile(got, want)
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
