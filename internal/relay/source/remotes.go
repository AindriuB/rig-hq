package source

import (
	"context"
	"fmt"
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
