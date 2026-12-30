package multi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/AindriuB/rig-hq/internal/relay/client"
	"github.com/AindriuB/rig-hq/internal/relay/machine"
	"github.com/AindriuB/rig-hq/internal/relay/repos"
	"github.com/AindriuB/rig-hq/internal/relay/source"
)

// basis is all that a running attempt relies on. It is compared with ==, so a
// field added to a record is compared too.
type basis struct {
	rec    machine.Repo
	exists bool // rec is in machine.json
	store  machine.Store
	path   string
	remote string // the name of the remote the key comes from
	key    string
	team   string
}

// refusal holds the repo by the decision, not for want of a read.
type refusal struct{ reason string }

func (r *refusal) Error() string { return r.reason }

var (
	errOld     = errors.New("its old service sends it again")
	errChanged = errors.New("what the pair started with changed; it starts again")
)

// basisOf decides from what was read. It runs nothing. path is set even on an
// error.
func basisOf(machinePath string, f machine.File, common, server, path string, remotes []machine.Remote, temporary bool) (basis, error) {
	b := basis{path: path, store: f.Stores[server]}
	b.rec, b.exists = recordOf(f, common, server)
	if temporary && !b.exists {
		return b, &refusal{"a temporary repo is sent only once it has a record"}
	}
	named := func(name string) int {
		return slices.IndexFunc(remotes, func(r machine.Remote) bool { return r.Name == name })
	}
	// The record's remote, else origin, else the only one. A chosen remote is
	// never replaced by another.
	i := -1
	if name := b.rec.Remote; name != "" {
		if i = named(redacted(name)); i < 0 {
			return b, &refusal{fmt.Sprintf("remote %q, chosen for this repo, is gone; add it again with git remote add, or remove \"remote\" from the repo's entry in %s",
				redacted(name), machinePath)}
		}
		b.remote = name
	} else if len(remotes) > 0 {
		if i = named("origin"); i < 0 && len(remotes) == 1 {
			i = 0
		}
		if i < 0 {
			names := make([]string, len(remotes))
			for n, r := range remotes {
				names[n] = r.Name
			}
			return b, &refusal{fmt.Sprintf("%v (remotes: %s)", source.ErrAmbiguousRemote, strings.Join(names, ", "))}
		}
		b.remote = remotes[i].Name
	}
	d, err := f.Decide(common, server, remotes)
	if err != nil {
		return b, err
	}
	if !d.Allowed {
		return b, &refusal{d.Reason()}
	}
	if b.rec.Move == "old" {
		return b, errOld
	}
	// The first URL, as git remote get-url gives it.
	b.key = remotes[i].Keys[0]
	// A renamed repo takes the rule's team: the record's is for its old key.
	if b.rec.Repo != "" && b.rec.Repo != b.key {
		f.Repos = slices.Clone(f.Repos)
		for n := range f.Repos {
			if isRecordOf(f.Repos[n], common, server) {
				f.Repos[n].Team = ""
			}
		}
		if d, err = f.Decide(common, server, remotes); err != nil {
			return b, err
		}
	}
	b.team = d.Teams[b.key]
	return b, nil
}

// redacted is a remote's name as source.Remotes gives it.
func redacted(name string) string {
	at := strings.LastIndex(name, "@")
	if at < 0 {
		return name
	}
	start := 0
	if i := strings.Index(name, "://"); i >= 0 && i < at {
		start = i + 3
	}
	return name[:start] + name[at+1:]
}

// look reads the repo and then machine.json, last, so that a change written
// during a slow git counts. held is the path to keep while it is the repo's.
func look(ctx context.Context, machinePath, server, common, held string, temporary bool) (basis, error) {
	path, remotes, err := readRepo(ctx, common, held)
	if err != nil {
		return basis{path: path}, err
	}
	f, err := machine.Load(machinePath)
	if err != nil {
		return basis{path: path}, err
	}
	return basisOf(machinePath, f, common, server, path, machineRemotes(remotes), temporary)
}

// readRepo gives the path of the repo common, held while it is still its own,
// and the remotes read there. path is set if only the remotes fail.
func readRepo(ctx context.Context, common, held string) (path string, remotes []source.Remote, err error) {
	// One read gives both while held is still the repo's.
	var belongs bool
	var heldErr error
	if held != "" {
		remotes, belongs, heldErr = source.Runner{Repo: held}.RemotesIn(ctx, common)
		if belongs && heldErr == nil {
			return held, remotes, nil
		}
	}
	if path, err = repos.PathFor(ctx, common, held); err != nil {
		return "", nil, err
	}
	if path == held {
		return path, remotes, heldErr
	}
	remotes, err = source.Runner{Repo: path}.Remotes(ctx)
	return path, remotes, err
}

// gate reads everything again and gives the key only while it is all as the
// attempt started with it and the lock file is still the one it locked.
func gate(read func(context.Context) (basis, error), start basis, locked func() bool) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		now, err := read(ctx)
		if err != nil {
			return "", err
		}
		if now != start || !locked() {
			return "", errChanged
		}
		return start.key, nil
	}
}

// signature is what ends a running attempt early: its basis without what the
// pair writes itself. It only saves time; the gate decides.
func signature(b basis, err error) string {
	if err != nil {
		return "error: " + err.Error()
	}
	s, _ := json.Marshal([]any{b.remote, b.key, !b.exists || b.rec.On, b.rec.Remote, b.rec.ReviewHeads, b.rec.Environment, b.store})
	return string(s)
}

// renewalWait is a token fetch slow enough to have waited for a renewal.
const renewalWait = 200 * time.Millisecond

// gateError is a gate that refused during a token fetch: the login was not.
type gateError struct{ err error }

func (e *gateError) Error() string { return e.err.Error() }
func (e *gateError) Unwrap() error { return e.err }

// askedTokens asks the gate again after a token fetch that renewed the login
// or waited, since the request's own question is by then old.
type askedTokens struct {
	client.TokenSource
	gate   func(context.Context) (string, error)
	last   string
	failed error // why the last fetch gave nothing, when the gate was why
}

func (a *askedTokens) Token(ctx context.Context) (string, error) {
	a.failed = nil
	began := time.Now()
	tok, err := a.TokenSource.Token(ctx)
	if err != nil || tok == a.last && time.Since(began) < renewalWait {
		return tok, err
	}
	if _, err := a.gate(ctx); err != nil {
		a.failed = &gateError{err}
		return "", a.failed
	}
	a.last = tok
	return tok, nil
}

func (a *askedTokens) Refresh(ctx context.Context) error {
	// The client takes a failed fetch for a refused login.
	if a.failed != nil {
		return a.failed
	}
	r, ok := a.TokenSource.(client.Refresher)
	if !ok {
		return errors.New("this token cannot be refreshed")
	}
	return r.Refresh(ctx)
}
