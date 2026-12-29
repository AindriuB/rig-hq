package multi

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"regexp"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/AindriuB/rig-hq/internal/relay"
	"github.com/AindriuB/rig-hq/internal/relay/client"
	"github.com/AindriuB/rig-hq/internal/relay/join"
	"github.com/AindriuB/rig-hq/internal/relay/login"
	"github.com/AindriuB/rig-hq/internal/relay/machine"
	"github.com/AindriuB/rig-hq/internal/relay/oidcdev"
	"github.com/AindriuB/rig-hq/internal/relay/onboard"
	"github.com/AindriuB/rig-hq/internal/relay/repos"
	"github.com/AindriuB/rig-hq/internal/relay/secret"
	"github.com/AindriuB/rig-hq/internal/relay/source"
	"github.com/AindriuB/rig-hq/internal/relay/state"
)

const (
	minRetry  = time.Second
	maxRetry  = 5 * time.Minute
	lockEvery = 3 * time.Second
)

// pair sends one repo to one server.
type pair struct {
	w      *worker
	server string
	common string
	cancel context.CancelFunc
	done   chan struct{}
	kick   chan struct{} // start again now

	mu      sync.Mutex
	st      Pair
	sig     string // what the running attempt was started with
	watched string // the settings and remotes last seen
	abort   context.CancelFunc
	healthy bool // the attempt has delivered since it started
}

func (p *pair) stop() {
	p.cancel()
	<-p.done
}

func (p *pair) wake() {
	select {
	case p.kick <- struct{}{}:
	default:
	}
}

// update wakes a stopped pair when its settings or remotes changed, and ends an
// attempt that was started for another key.
func (p *pair) update(sig, watched string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.sig != "" && sig != "" && sig != p.sig && p.abort != nil {
		p.abort()
		p.sig = ""
		p.wake()
	}
	if watched != p.watched {
		p.watched = watched
		p.wake()
	}
}

// status is the pair's entry, with the times its cursor directory holds.
func (p *pair) status() Pair {
	p.mu.Lock()
	st := p.st
	st.Commands = slices.Clone(st.Commands)
	p.mu.Unlock()
	r := state.NewReader(st.CommonDir, st.Server)
	if t, ok := r.LastAck(); ok {
		st.LastDelivery = t
	}
	if t, ok := r.LastFail(); ok {
		st.LastFailure = t
	}
	return st
}

// set records the pair's state.
func (p *pair) set(state, reason string, commands ...string) {
	p.mu.Lock()
	changed := p.st.State != state || p.st.Reason != clean(reason) || !slices.Equal(p.st.Commands, commands)
	p.st.State, p.st.Reason, p.st.Commands = state, clean(reason), commands
	p.mu.Unlock()
	if changed {
		p.w.s.changed()
	}
}

func (p *pair) describe(fn func(*Pair)) {
	p.mu.Lock()
	fn(&p.st)
	p.mu.Unlock()
}

var urlLogin = regexp.MustCompile(`://[^\s'"/]*@`)

// clean drops the user name and password of any URL in a text.
func clean(s string) string { return urlLogin.ReplaceAllString(s, "://") }

func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// run attempts until ctx ends, waiting longer after each failure.
func (p *pair) run(ctx context.Context) {
	defer close(p.done)
	delay := minRetry
	for ctx.Err() == nil {
		select {
		case <-p.kick:
		default:
		}
		actx, abort := context.WithCancel(ctx)
		p.mu.Lock()
		p.abort, p.sig, p.healthy = abort, "", false
		p.mu.Unlock()
		locked := p.guarded(actx)
		aborted := actx.Err() != nil
		abort()
		if ctx.Err() != nil {
			return
		}
		p.mu.Lock()
		healthy := p.healthy
		p.mu.Unlock()
		if healthy {
			delay = minRetry
		}
		var after <-chan time.Time
		switch {
		case aborted && p.woken():
			delay = minRetry
			continue
		case locked:
			after = p.w.s.cfg.After(lockEvery)
		default:
			after = p.w.s.cfg.After(delay)
			delay = min(2*delay, maxRetry)
		}
		select {
		case <-ctx.Done():
			return
		case <-after:
		case <-p.kick:
			delay = minRetry
		}
	}
}

func (p *pair) woken() bool {
	select {
	case <-p.kick:
		return true
	default:
		return false
	}
}

// guarded keeps a panic in one pair from stopping the others.
func (p *pair) guarded(ctx context.Context) (locked bool) {
	defer func() {
		if v := recover(); v != nil {
			p.w.s.cfg.Log.Error("internal error", "repo", p.common, "server", p.server, "panic", v, "stack", string(debug.Stack()))
			p.set(Retrying, fmt.Sprintf("internal error: %v", v))
		}
	}()
	return p.attempt(ctx)
}

// refusal is a gate that held the repo by the decision, not for want of a read.
type refusal struct{ d machine.Decision }

func (r *refusal) Error() string { return r.d.Reason() }

var errKeyChanged = errors.New("the repo key changed")

// gate reads the remotes with git and machine.json from disk each time, and
// gives key only while it may be sent to server.
func gate(machinePath, server, common string, runner source.Runner, key string) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		remotes, err := runner.Remotes(ctx)
		if err != nil {
			return "", err
		}
		f, err := machine.Load(machinePath)
		if err != nil {
			return "", err
		}
		d, err := f.Decide(common, server, machineRemotes(remotes))
		if err != nil {
			return "", err
		}
		if !d.Allowed {
			return "", &refusal{d}
		}
		if rec, ok := recordOf(f, common, server); ok && rec.Move == "old" {
			return "", errors.New("its old service sends it again")
		}
		now, err := runner.RepoKey(ctx)
		if err != nil {
			return "", err
		}
		if now != key {
			return "", errKeyChanged
		}
		return key, nil
	}
}

// attempt runs the steps of one pair until something stops it. It reads
// everything afresh. locked reports that another relay holds the lock.
func (p *pair) attempt(ctx context.Context) (locked bool) {
	s := p.w.s
	log := s.cfg.Log.With("repo", p.common, "server", p.server)
	fail := func(err error) {
		if ctx.Err() == nil {
			log.Warn("pair stopped; will retry", "err", err)
			p.set(Retrying, err.Error())
		}
	}
	// Step 1: the decision.
	f, err := machine.Load(s.cfg.MachinePath)
	if err != nil {
		fail(err)
		return
	}
	rec, _ := recordOf(f, p.common, p.server)
	common, err := source.Runner{Repo: p.common}.CommonDir(ctx)
	if err != nil {
		fail(errors.New(reasonOf(err)))
		return
	}
	path, err := repos.PathFor(ctx, common, rec.Path)
	if err != nil {
		fail(err)
		return
	}
	p.describe(func(st *Pair) { st.Path = path })
	name, err := remoteName(ctx, path, rec)
	if errors.Is(err, source.ErrNoRemote) || errors.Is(err, source.ErrAmbiguousRemote) {
		p.set(Held, err.Error())
		return
	}
	if err != nil {
		fail(err)
		return
	}
	runner := runnerFor(s.cfg, path, name, s.slots)
	remotes, err := runner.Remotes(ctx)
	if err != nil {
		fail(err)
		return
	}
	// A chosen remote is never replaced by another.
	if shown := name[strings.LastIndex(name, "@")+1:]; rec.Remote != "" &&
		!slices.ContainsFunc(remotes, func(r source.Remote) bool { return r.Name == shown }) {
		p.set(Held, fmt.Sprintf("remote %q, chosen for this repo, is gone; add it again with git remote add, or remove \"remote\" from the repo's entry in %s",
			shown, s.cfg.MachinePath))
		return
	}
	d, err := f.Decide(common, p.server, machineRemotes(remotes))
	if err != nil {
		fail(err)
		return
	}
	if !d.Allowed {
		p.set(Held, d.Reason())
		return
	}
	// Step 2: an old pair is left to its service.
	if rec.Move == "old" {
		p.set(Old, "its old service still sends it")
		return
	}
	key, err := runner.RepoKey(ctx)
	if err != nil {
		fail(err)
		return
	}
	p.mu.Lock()
	p.sig = signature(ctx, path, rec)
	p.mu.Unlock()
	p.describe(func(st *Pair) {
		st.Repo, st.Team = key, rec.Team
		if st.Team == "" || rec.Repo != "" && rec.Repo != key {
			st.Team = d.Teams[key]
		}
	})

	// Step 3: the lock, before the first request.
	dir, err := state.Open(common, p.server)
	if err != nil {
		fail(err)
		return
	}
	unlock, err := dir.Lock()
	if errors.Is(err, state.ErrLocked) {
		p.set(WaitingForLock, "another relay is sending this repo")
		return true
	}
	if err != nil {
		fail(err)
		return
	}
	defer func() {
		if err := unlock(); err != nil {
			log.Error("release lock", "err", err)
		}
	}()
	if p.status().State == WaitingForLock {
		p.set(Retrying, "starting")
	}
	cloneID, err := dir.CloneID()
	if err != nil {
		fail(err)
		return
	}
	signIn := func() string { return "rig-relay login --server " + quote(p.server) }
	m, ok := f.Stores[p.server]
	if !ok {
		p.set(SignInRequired, "not logged in to "+p.server, signIn())
		return
	}
	store, err := login.OpenStore(m)
	if err != nil {
		fail(err)
		return
	}
	ask := gate(s.cfg.MachinePath, p.server, common, runner, key)

	// Step 4: join.
	account := rec.Account
	renamed := rec.Repo != "" && rec.Repo != key
	if account == "" || renamed {
		if account, ok = p.join(ctx, joining{common: common, path: path, key: key, cloneID: cloneID, store: store,
			runner: runner, gate: ask, account: rec.Account, renamed: renamed, login: signIn()}); !ok {
			return
		}
	} else if rec.Repo == "" {
		// A record with a login and no key keeps its token; the key is noted, so
		// that a later rename is seen.
		if err := p.noteKey(common, key); err != nil {
			fail(err)
			return
		}
	}

	// Step 5: the loop.
	environment := rec.Environment
	if environment == "" {
		environment = s.cfg.Environment
	}
	loop, err := NewLoop(ctx, LoopSpec{
		Runner: runner, CommonDir: common, State: dir, CloneID: cloneID, RepoKey: key, Server: p.server,
		Tokens: s.token(p.server, account), Gate: ask, Environment: environment,
		MaxEvents: s.cfg.MaxEvents, MaxBytes: s.cfg.MaxBytes, Interval: s.cfg.Interval, CheckEvery: s.cfg.CheckEvery,
		UserAgent: "rig-relay/" + s.cfg.Version, WorkflowChecks: true, ReviewHeads: rec.ReviewHeads, Log: log,
	})
	if err != nil {
		fail(err)
		return
	}
	loop.Shared = p.w.shared
	watch := &observed{p: p}
	lctx, stop := context.WithCancel(ctx)
	defer stop()
	watch.stop = stop
	loop.Scanner = observedScanner{loop.Scanner, watch}
	loop.Poster = observedPoster{loop.Poster, watch}
	loop.State = observedState{dir, watch}
	loop.Wait = func(ctx context.Context, d time.Duration) error {
		watch.waiting()
		// Loops that share a check must not run in step.
		if d == loop.Interval {
			d = spread(d)
		}
		sleep := s.cfg.sleep
		if sleep == nil {
			sleep = time.After
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-sleep(d):
			return nil
		}
	}
	if s.cfg.Tune != nil {
		s.cfg.Tune(loop)
	}
	code := loop.Run(lctx)
	if ctx.Err() != nil {
		return
	}
	switch {
	case watch.refused != nil:
		p.stopped(ctx, watch.refused, account, path)
	case code != 0:
		p.stopped(ctx, loop.Err(), account, path)
	}
	return
}

// stopped records why a loop ended.
func (p *pair) stopped(ctx context.Context, err error, account, path string) {
	s := p.w.s
	s.cfg.Log.Warn("pair stopped; will retry", "repo", p.common, "server", p.server, "err", err)
	var ce *client.Error
	if !errors.As(err, &ce) {
		p.set(Retrying, fmt.Sprint(err))
		return
	}
	text := ce.Error()
	if ce.Cause != nil {
		text += ": " + ce.Cause.Error()
	}
	var held *refusal
	switch {
	case ce.Class == client.Held && errors.As(ce.Cause, &held):
		p.set(Held, held.Error())
	case ce.Class == client.Unauthorized && !errors.Is(ce.Cause, oidcdev.ErrIssuerUnreachable):
		// The next attempt reads the login again.
		s.drop(ctx, p.server, account)
		command := "rig-relay login --server " + quote(p.server)
		if strings.HasPrefix(account, "svc:") {
			command = "rig-relay install --repo " + quote(path)
		}
		p.set(SignInRequired, text, command)
	case ce.Class == client.Forbidden:
		s.drop(ctx, p.server, account)
		p.set(Retrying, "the server refused access to this repo: "+text)
	default:
		p.set(Retrying, text)
	}
}

// joining is what the join of one attempt uses.
type joining struct {
	common, path, key, cloneID, account, login string
	store                                      secret.Store
	runner                                     source.Runner
	gate                                       func(context.Context) (string, error)
	renamed                                    bool
}

// join registers the repo, gets its token and records it. ok is false when the
// pair is to wait and try again.
func (p *pair) join(ctx context.Context, j joining) (account string, ok bool) {
	s := p.w.s
	id := pairID{j.common, p.server}
	s.mu.Lock()
	lost := s.lost[id]
	s.mu.Unlock()
	svc := ""
	if strings.HasPrefix(j.account, "svc:") {
		svc = j.account
	}
	asked := false
	res, err := join.Join(ctx, join.Request{
		Client: &onboard.Client{Server: p.server, HTTP: &http.Client{Timeout: 30 * time.Second},
			Token: s.token(p.server, p.server).Token, Gate: j.gate},
		Repo: j.key, CloneID: j.cloneID, Store: j.store, Account: svc,
		NewToken: j.renamed || lost,
		Team: func(key string, _ onboard.Me) (string, error) {
			return p.team(ctx, j, key)
		},
		BeforeToken: func(context.Context) error { asked = true; return nil },
	})
	// A request for a token may have ended the old one, although no answer came.
	s.mu.Lock()
	switch {
	case err == nil && res.Status == join.Ready:
		delete(s.lost, id)
	case asked:
		s.lost[id] = true
	}
	s.mu.Unlock()
	drop := func() { s.drop(ctx, p.server, p.server) }
	if ctx.Err() != nil && (err != nil || res.Status != join.Ready) {
		return "", false
	}
	var held *refusal
	switch {
	case errors.As(err, &held):
		p.set(Held, held.Error())
	case err != nil:
		drop()
		p.set(Retrying, err.Error())
	case res.Status == join.Waiting:
		p.set(ApprovalRequired, "waiting for approval for team "+res.Team)
	case res.Status == join.SignIn:
		drop()
		p.set(SignInRequired, "the server needs a new sign-in", j.login)
	case res.Status == join.NoAccess:
		drop()
		p.set(Retrying, "the server gives this login no access to the repo")
	case res.Status == join.Unreachable:
		p.set(Retrying, fmt.Sprintf("the server cannot be reached: %v", res.Unreachable))
	case res.Status == join.Ready:
		if res.Account != p.server {
			s.drop(ctx, p.server, res.Account)
		}
		if err := p.record(j, res); err != nil {
			p.set(Retrying, err.Error())
			return "", false
		}
		return res.Account, true
	default:
		p.set(Retrying, "the join did not finish")
	}
	return "", false
}

// team is the team to register key with. A renamed repo takes the rule's team:
// the record's is for its old key.
func (p *pair) team(ctx context.Context, j joining, key string) (string, error) {
	f, err := machine.Load(p.w.s.cfg.MachinePath)
	if err != nil {
		return "", err
	}
	if j.renamed {
		f.Repos = slices.Clone(f.Repos)
		for i := range f.Repos {
			if isRecordOf(f.Repos[i], j.common, p.server) {
				f.Repos[i].Team = ""
			}
		}
	}
	remotes, err := j.runner.Remotes(ctx)
	if err != nil {
		return "", err
	}
	d, err := f.Decide(j.common, p.server, machineRemotes(remotes))
	if err != nil {
		return "", err
	}
	if !d.Allowed {
		return "", &refusal{d}
	}
	return d.Teams[key], nil
}

// record writes what the join learned. A new pair is recorded as moved.
func (p *pair) record(j joining, res join.Result) error {
	err := machine.Update(p.w.s.cfg.MachinePath, func(f *machine.File) error {
		i := recordAt(*f, j.common, p.server)
		if i < 0 {
			f.Repos = append(f.Repos, machine.Repo{CommonDir: j.common, Server: p.server, On: true, Move: "moved"})
			i = len(f.Repos) - 1
		}
		r := &f.Repos[i]
		// Remote is left as it is: only a chosen one is recorded.
		r.Repo, r.Path, r.Team, r.Account = j.key, j.path, res.Team, res.Account
		return nil
	})
	p.describe(func(st *Pair) { st.Team = res.Team })
	return err
}

// noteKey records the key of a record that names none.
func (p *pair) noteKey(common, key string) error {
	return machine.Update(p.w.s.cfg.MachinePath, func(f *machine.File) error {
		if i := recordAt(*f, common, p.server); i >= 0 && f.Repos[i].Repo == "" {
			f.Repos[i].Repo = key
		}
		return nil
	})
}

// spread is d and up to a fifth more, at random.
func spread(d time.Duration) time.Duration { return d + rand.N(d/5+1) }

// delivered makes the next wait after a stop the shortest one.
func (p *pair) delivered() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.healthy = true
}

// observed follows what a loop does, for the status.
type observed struct {
	p    *pair
	stop context.CancelFunc

	committed, postFailed, posted bool
	refused                       error
}

// waiting is called between cycles: after one with no failure, the pair is
// delivering.
func (o *observed) waiting() {
	if !o.committed || o.postFailed {
		return
	}
	if o.posted {
		o.p.delivered()
	}
	o.p.set(Delivering, "")
}

type observedScanner struct {
	relay.Scanner
	o *observed
}

func (s observedScanner) Scan(ctx context.Context, cursor string, fromStart bool, fn func(source.Item) error) error {
	err := s.Scanner.Scan(ctx, cursor, fromStart, fn)
	if err != nil && ctx.Err() == nil {
		p := s.o.p
		p.w.s.cfg.Log.Warn("scan failed; the pair starts again", "repo", p.common, "server", p.server, "err", err)
		p.set(Retrying, "scan failed: "+err.Error())
		if s.o.committed { // it had worked: try again soon
			p.delivered()
		}
		// The next attempt looks for the repo and takes its lock again.
		s.o.stop()
	}
	return err
}

type observedPoster struct {
	relay.Poster
	o *observed
}

func (s observedPoster) Post(ctx context.Context, src client.Source, items []client.Item) (client.Result, error) {
	res, err := s.Poster.Post(ctx, src, items)
	s.o.postFailed = err != nil
	if err == nil {
		s.o.posted = true
		return res, nil
	}
	var ce *client.Error
	if !errors.As(err, &ce) || ctx.Err() != nil {
		return res, err
	}
	switch ce.Class {
	case client.Unauthorized:
		// A check or head send only warns of this: end the loop. A refused
		// batch ends it anyway, after the loop has recorded the failure.
		if len(items) == 0 {
			s.o.refused = err
			s.o.stop()
		}
	case client.Retryable:
		s.o.p.set(Retrying, ce.Error())
	case client.Rejected:
		s.o.p.set(Retrying, ce.Error())
	}
	return res, err
}

type observedState struct {
	*state.Dir
	o *observed
}

func (s observedState) Commit() error {
	err := s.Dir.Commit()
	s.o.committed = err == nil
	return err
}
