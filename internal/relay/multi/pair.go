package multi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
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
	"github.com/AindriuB/rig-hq/internal/relay/relayconf"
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
	blind   bool // the attempt could not read the repo or machine.json
	running bool // the loop runs, so the lock is held
	copied  bool // held as a copy, and new-id would not refuse
	retried bool // woken for that since the last clean cycle

	// store is the recorded store the attempt started with, and label the
	// record's --environment. Only the pair's goroutine uses them.
	store machine.Store
	label string

	// lockFree tries the lock of the last attempt that found it taken. Only
	// the pair's goroutine uses it.
	lockFree func() bool
}

// sawRead notes a read of the repo or machine.json that failed, not one that
// held the pair, and asks the worker to read too.
func (p *pair) sawRead(ctx context.Context, err error) {
	var held *refusal
	if err == nil || ctx.Err() != nil || errors.As(err, &held) || errors.Is(err, errOld) || errors.Is(err, errChanged) {
		return
	}
	p.mu.Lock()
	p.blind = true
	p.mu.Unlock()
	select {
	case p.w.kick <- struct{}{}:
	default:
	}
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
// attempt that was started with other ones, or that is still reading them.
func (p *pair) update(sig, watched string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	stale := p.sig != "" && sig != "" && sig != p.sig
	if watched != p.watched {
		p.watched = watched
		stale = stale || p.sig == ""
		p.wake()
	}
	if stale && p.abort != nil {
		p.abort()
		p.sig = ""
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

// ConfigFlag is what a printed command needs to read the files that the config
// file at path stands for: nothing for the default one, or none.
func ConfigFlag(path string) string {
	if path == "" {
		return ""
	}
	if d, err := relayconf.DefaultPath(); err == nil && samePath(path, d, filepath.Dir) {
		return ""
	}
	return " --config " + quote(path)
}

// samePath says whether a and b name one file; of gives the part that has to
// exist for that to be seen.
func samePath(a, b string, of func(string) string) bool {
	return a == b || filepath.Base(a) == filepath.Base(b) && sameDir(of(a), of(b))
}

// StoreFlags names the store recorded for a server, unless a command with no
// store flag takes it anyway.
func StoreFlags(configPath string, store machine.Store) string {
	if store == (machine.Store{}) || isDefaultStore(configPath, store) {
		return ""
	}
	out := " --store " + store.Kind
	if store.Kind == "file" {
		out += " --store-file " + quote(store.File)
	}
	return out
}

// isDefaultStore reads what the config file says of the store, as a command
// with no flag and no variable does.
func isDefaultStore(configPath string, store machine.Store) bool {
	def, err := relayconf.DefaultPath()
	if configPath == "" {
		configPath = def
	}
	var f struct{ Store, StoreFile string }
	if b, rerr := os.ReadFile(configPath); rerr == nil {
		_ = json.Unmarshal(b, &f) // a bad file fails the command with its own words
	}
	if f.Store != "file" {
		return store.Kind == "keychain"
	}
	if f.StoreFile == "" && err == nil {
		f.StoreFile = filepath.Join(filepath.Dir(def), "credentials.json")
	}
	return store.Kind == "file" && samePath(store.File, f.StoreFile, filepath.Dir)
}

// InstallCommand adds the repo at path for server, or gets it a new token.
// config.json may name another server, or none. environment is the record's
// label. Add ConfigFlag to it.
func InstallCommand(configPath, path, server, environment string, store machine.Store) string {
	return "rig-relay install --repo " + quote(path) + " --server " + quote(server) + StoreFlags(configPath, store) +
		EnvironmentFlag(environment)
}

// EnvironmentFlag keeps a recorded label, which install drops without it.
func EnvironmentFlag(label string) string {
	if label == "" {
		return ""
	}
	return " --environment " + quote(label)
}

// command is cmd, to act on the files this service reads.
func (s *server) command(cmd string) string { return cmd + ConfigFlag(s.cfg.ConfigPath) }

// deviceLogin reads how server's developer login was made, or was when last
// read, which a removed login no longer tells. known is false if neither says;
// the Issuer is "" for a pasted token.
func (s *server) deviceLogin(ctx context.Context, server string, store machine.Store) (c login.Credential, known bool) {
	var read login.Credential
	err := secret.ErrNotFound // with no store there is no login
	if store != (machine.Store{}) {
		var st secret.Store
		if st, err = login.OpenStore(store); err == nil {
			read, err = login.Read(ctx, st, server)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil {
		switch {
		case read.Kind == "oidc" && read.Issuer != "" && read.ClientID != "":
			s.remember(server, login.Credential{Issuer: read.Issuer, ClientID: read.ClientID, Scopes: read.Scopes})
		case read.Kind == "bearer":
			s.remember(server, login.Credential{})
		default:
			delete(s.devices, server)
		}
	}
	c, known = s.devices[server]
	return c, known
}

// remember is called with mu held.
func (s *server) remember(server string, c login.Credential) {
	if s.devices == nil {
		s.devices = map[string]login.Credential{}
	}
	s.devices[server] = c
}

// signInRequired shows reason with the command that signs in to the pair's
// server, by the device flow where its login is one, into the store recorded
// for it. With nothing known of the login, the reason names both ways.
func (p *pair) signInRequired(ctx context.Context, reason string) {
	s := p.w.s
	c, known := s.deviceLogin(ctx, p.server, p.store)
	how := " --token"
	if c.Issuer != "" {
		how = " --device --issuer " + quote(c.Issuer) + " --client-id " + quote(c.ClientID)
		for _, scope := range c.Scopes {
			how += " --scope " + quote(scope)
		}
	}
	if !known {
		reason += "; sign in with --token or --device"
	}
	p.set(SignInRequired, reason, s.command("rig-relay login --server "+quote(p.server)+how+StoreFlags(s.cfg.ConfigPath, p.store)))
}

// ending is how an attempt ended.
type ending int

const (
	ended     ending = iota // something stopped it
	lockedOut               // another relay holds the lock
	changed                 // what it started with is no longer so
)

// run attempts until ctx ends, waiting longer after each failure. After a
// change it starts again soon, and later the longer changes keep coming with no
// delivery between them.
func (p *pair) run(ctx context.Context) {
	defer close(p.done)
	delay, again := minRetry, minRetry // after a failure, after a change
	for ctx.Err() == nil {
		select {
		case <-p.kick:
		default:
		}
		actx, abort := context.WithCancel(ctx)
		p.mu.Lock()
		p.abort, p.sig, p.healthy, p.blind, p.copied = abort, "", false, false, false
		p.mu.Unlock()
		how := p.guarded(actx)
		aborted := actx.Err() != nil
		abort()
		if ctx.Err() != nil {
			return
		}
		p.mu.Lock()
		healthy := p.healthy
		p.mu.Unlock()
		if healthy {
			delay, again = minRetry, minRetry
		}
		var after <-chan time.Time
		switch {
		case aborted && p.woken():
			delay, again = minRetry, minRetry
			continue
		case how == lockedOut:
			if p.awaitLock(ctx) {
				delay, again = minRetry, minRetry
			}
			continue
		case how == changed:
			after = p.w.s.cfg.After(again)
			again = min(2*again, maxRetry)
		default:
			after = p.w.s.cfg.After(delay)
			delay = min(2*delay, maxRetry)
		}
		select {
		case <-ctx.Done():
			return
		case <-after:
		case <-p.kick:
			delay, again = minRetry, minRetry
		}
	}
}

// awaitLock waits for a wake, or for a try of the lock that does not find it
// taken. A try starts no process, writes no file and makes no folder. It says
// whether a wake ended the wait.
func (p *pair) awaitLock(ctx context.Context) (woken bool) {
	for {
		select {
		case <-ctx.Done():
			return false
		case <-p.kick:
			return true
		case <-p.w.s.cfg.After(lockEvery):
			if p.lockFree() {
				return false
			}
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
func (p *pair) guarded(ctx context.Context) (how ending) {
	defer func() {
		if v := recover(); v != nil {
			p.w.s.cfg.Log.Error("internal error", "repo", p.common, "server", p.server, "panic", v, "stack", string(debug.Stack()))
			p.set(Retrying, fmt.Sprintf("internal error: %v", v))
		}
	}()
	return p.attempt(ctx)
}

// attempt runs the steps of one pair until something stops it. It reads
// everything afresh.
func (p *pair) attempt(ctx context.Context) (how ending) {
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
		p.sawRead(ctx, err)
		fail(err)
		return
	}
	rec, _ := recordOf(f, p.common, p.server)
	common, err := source.Runner{Repo: p.common}.CommonDir(ctx)
	if err != nil {
		p.sawRead(ctx, err)
		fail(errors.New(reasonOf(err)))
		return
	}
	read := func(held string) func(context.Context) (basis, error) {
		return func(ctx context.Context) (basis, error) {
			b, err := look(ctx, s.cfg.MachinePath, p.server, common, held, p.w.isTemporary())
			p.sawRead(ctx, err)
			return b, err
		}
	}
	start, err := read(rec.Path)(ctx)
	if start.path != "" {
		p.describe(func(st *Pair) { st.Path = start.path })
	}
	var held *refusal
	switch {
	case errors.As(err, &held):
		p.set(Held, held.Error())
		return
	// Step 2: an old pair is left to its service.
	case errors.Is(err, errOld):
		p.set(Old, "its old service still sends it")
		return
	case err != nil:
		fail(err)
		return
	}
	p.mu.Lock()
	p.sig = signature(start, nil)
	p.mu.Unlock()
	p.describe(func(st *Pair) { st.Repo, st.Team = start.key, start.team })
	// An off record that names this folder by another path counts too.
	if offByAnotherPath(s.cfg.MachinePath, common, p.server) {
		p.set(Off, "it was turned off")
		return
	}
	// Whose the clone id is, before the folder's state or a login is used.
	v := state.Settle(ctx, s.places(), common)
	switch v.Standing {
	case state.Unknown:
		fail(v.Err)
		return
	case state.Held:
		p.holdCopy(common, start.path, v)
		return
	}

	// Step 3: the lock, before the first request.
	dir, err := state.Open(common, p.server)
	if err != nil {
		fail(err)
		return
	}
	unlock, err := dir.Lock()
	if errors.Is(err, state.ErrLocked) {
		p.set(WaitingForLock, "another relay is sending this repo")
		p.lockFree = func() bool {
			unlock, err := dir.Lock()
			if errors.Is(err, state.ErrLocked) {
				return false
			}
			if err == nil {
				_ = unlock() // the next attempt takes it, having read the repo again
			}
			return true
		}
		return lockedOut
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
	lockFile := filepath.Join(dir.Path(), "lock")
	taken, err := os.Stat(lockFile)
	if err != nil {
		fail(err)
		return
	}
	// A repo made again at the same path has another lock file.
	locked := func() bool {
		now, err := os.Stat(lockFile)
		return err == nil && os.SameFile(taken, now)
	}
	if p.status().State == WaitingForLock {
		p.set(Retrying, "starting")
	}
	cloneID, err := dir.CloneID()
	if err != nil {
		fail(err)
		return
	}
	p.store, p.label = start.store, start.rec.Environment
	signIn := func(reason string) { p.signInRequired(ctx, reason) }
	if start.store == (machine.Store{}) {
		signIn("not logged in to " + p.server)
		return
	}
	store, err := login.OpenStore(start.store)
	if err != nil {
		fail(err)
		return
	}

	// Step 4: join.
	account := start.rec.Account
	renamed := start.rec.Repo != "" && start.rec.Repo != start.key
	// No record, or one that names no repo: the first join.
	unnamed := start.rec.Repo == ""
	s.mu.Lock()
	lost := s.lost[pairID{common, p.server}]
	s.mu.Unlock()
	// A record with a key and no team is one uninstall renamed: the repo is not
	// registered under the key, and a stored token may be for the old one. So may
	// one that no record names: uninstall gives a first record a key and a team.
	retargeted := !unnamed && (start.rec.Team == "" || account == "")
	if account == "" || renamed || lost || retargeted || unnamed && strings.HasPrefix(account, "svc:") {
		f, err := machine.Load(s.cfg.MachinePath)
		if err != nil {
			p.sawRead(ctx, err)
			fail(err)
			return
		}
		// A join would write into the entry that another folder's record names.
		if other := state.NamedElsewhere(f, common, cloneID, p.server); other != "" {
			p.holdCopy(common, start.path, state.Verdict{Standing: state.Held, ID: cloneID, Holder: other})
			return
		}
		written, err := p.join(ctx, joining{common: common, cloneID: cloneID, start: start, store: store, dir: dir,
			gate: p.mine(gate(read(start.path), start, locked), common, cloneID), renamed: renamed, lost: lost, unnamed: unnamed || retargeted, signIn: signIn})
		if errors.Is(err, errChanged) {
			return changed
		}
		if err != nil {
			return
		}
		start.rec, start.exists, account = written, true, written.Account
	} else if unnamed {
		// A record with the developer login and no key: the key is noted, so
		// that a later rename is seen.
		written, err := p.write(common, start, func(r *machine.Repo) { r.Repo = start.key })
		if err != nil {
			p.sawRead(ctx, err)
			return p.stopped(ctx, err, account, start.path)
		}
		start.rec = written
	}
	ask := p.mine(gate(read(start.path), start, locked), common, cloneID)
	// A repo token is this pair's alone: a new one, of a join or an install, is
	// read. The developer login is shared and stays.
	if account != p.server {
		s.drop(ctx, p.server, account)
	} else {
		s.deviceLogin(ctx, p.server, p.store) // for a login command after a logout
	}

	// Step 5: the loop.
	environment := start.rec.Environment
	if environment == "" {
		environment = s.cfg.Environment
	}
	runner := runnerFor(s.cfg, start.path, p.w.share())
	loop, err := NewLoop(ctx, LoopSpec{
		Runner: runner, CommonDir: common, State: dir, CloneID: cloneID, RepoKey: start.key, Server: p.server,
		Tokens: &askedTokens{TokenSource: s.token(ctx, p.server, account, start.store), gate: ask}, Gate: ask, Environment: environment,
		MaxEvents: s.cfg.MaxEvents, MaxBytes: s.cfg.MaxBytes, Interval: s.cfg.Interval, CheckEvery: s.cfg.CheckEvery,
		UserAgent: "rig-relay/" + s.cfg.Version, WorkflowChecks: true, ReviewHeads: start.rec.ReviewHeads, Log: log,
	})
	if err != nil {
		fail(err)
		return
	}
	loop.Shared = p.w.shared
	watch := &observed{p: p, dir: dir, every: max(s.cfg.CheckEvery, checkResend)}
	lctx, stop := context.WithCancel(ctx)
	defer stop()
	watch.stop = stop
	loop.Scanner = observedScanner{loop.Scanner, watch}
	loop.Poster = observedPoster{loop.Poster, watch}
	loop.State = observedState{dir, watch, func() error { _, err := ask(lctx); return err }, locked}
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
	watch.clock = clockOf(loop)
	p.setRunning(true)
	code := loop.Run(lctx)
	p.setRunning(false)
	if ctx.Err() != nil {
		return
	}
	switch {
	case watch.refused != nil:
		return p.stopped(ctx, watch.refused, account, start.path)
	case code != 0:
		return p.stopped(ctx, loop.Err(), account, start.path)
	}
	return
}

func (p *pair) setRunning(running bool) {
	p.mu.Lock()
	p.running = running
	p.mu.Unlock()
}

// stopped records why a loop ended.
func (p *pair) stopped(ctx context.Context, err error, account, path string) ending {
	s := p.w.s
	s.cfg.Log.Warn("pair stopped; will retry", "repo", p.common, "server", p.server, "err", err)
	var held *refusal
	var asked *gateError
	var ce *client.Error
	switch {
	case errors.Is(err, errChanged):
		p.set(Retrying, errChanged.Error())
		return changed
	case errors.As(err, &held):
		p.set(Held, held.Error())
		return ended
	case errors.As(err, &asked):
		p.set(Retrying, asked.Error())
		return ended
	case !errors.As(err, &ce):
		p.set(Retrying, fmt.Sprint(err))
		return ended
	}
	text := ce.Error()
	if ce.Cause != nil {
		text += ": " + ce.Cause.Error()
	}
	switch {
	// A token that could not be had in time was not refused.
	case ce.Class == client.Unauthorized && !errors.Is(ce.Cause, oidcdev.ErrIssuerUnreachable) && !errors.Is(ce.Cause, context.DeadlineExceeded):
		// Only a refused login is dropped, for the next attempt to read it again:
		// one renewed in memory cannot be had back from a damaged store.
		if needsSignIn(ce) || ce.Status == http.StatusUnauthorized {
			s.drop(ctx, p.server, account)
		}
		if !needsSignIn(ce) {
			p.set(Retrying, text)
			break
		}
		if strings.HasPrefix(account, "svc:") {
			p.set(SignInRequired, text, p.w.s.command(InstallCommand(p.w.s.cfg.ConfigPath, path, p.server, p.label, p.store)))
			break
		}
		p.signInRequired(ctx, text)
	case ce.Class == client.Forbidden:
		p.set(Retrying, "the server refused access to this repo: "+text)
	default:
		p.set(Retrying, text)
	}
	return ended
}

// needsSignIn says whether only a new sign-in repairs an Unauthorized error.
// The causes are those of join.classify, which join does not export; any other,
// such as a store that cannot be read, is tried again.
func needsSignIn(e *client.Error) bool {
	// No cause: the server answered 401 and there was nothing to renew.
	if e.Cause == nil {
		return true
	}
	for _, cause := range []error{secret.ErrNotFound, login.ErrUnreadable, login.ErrUnknownKind,
		oidcdev.ErrNoRefreshToken, oidcdev.ErrRefreshRejected, oidcdev.ErrLoginReplaced} {
		if errors.Is(e.Cause, cause) {
			return true
		}
	}
	// A pasted token the server answered 401. login has no sentinel for this.
	return e.Status == http.StatusUnauthorized && e.Cause.Error() == "a stored token cannot be refreshed"
}

// failed records when the pair last failed, for the status.
func (p *pair) failed(dir *state.Dir) {
	if err := dir.WriteLastFail(time.Now()); err != nil {
		p.w.s.cfg.Log.Warn("record sync time", "err", err)
	}
}

// joining is what the join of one attempt uses.
type joining struct {
	common, cloneID        string
	signIn                 func(reason string) // shows that only a sign-in helps
	start                  basis
	store                  secret.Store
	dir                    *state.Dir
	gate                   func(context.Context) (string, error)
	renamed, lost, unnamed bool
}

// holdCopy holds a folder whose clone id is another's, and names the command
// that ends it, or why that command would refuse.
func (p *pair) holdCopy(common, path string, v state.Verdict) {
	s := p.w.s
	reason, command := HeldClone(s.cfg.MachinePath, s.cfg.ConfigPath, path, common, v, p.w.servers(p.server))
	p.mu.Lock()
	p.copied = command != ""
	p.mu.Unlock()
	if command == "" {
		p.set(Held, reason)
		return
	}
	p.set(Held, reason, command)
}

// mine asks gate, then reads the claim again: it runs no process.
func (p *pair) mine(gate func(context.Context) (string, error), common, cloneID string) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		key, err := gate(ctx)
		if err != nil {
			return "", err
		}
		err = state.Still(common, cloneID)
		if errors.Is(err, state.ErrNotOwner) || offByAnotherPath(p.w.s.cfg.MachinePath, common, p.server) {
			return "", errChanged
		}
		if err != nil {
			return "", err
		}
		return key, nil
	}
}

// offByAnotherPath says whether a record that names common by another path
// turned it off for server.
func offByAnotherPath(machinePath, common, server string) bool {
	f, err := machine.Load(machinePath)
	if err != nil {
		return false // the basis fails on it
	}
	return slices.ContainsFunc(state.CountOff(f, common).Repos[len(f.Repos):], func(r machine.Repo) bool { return r.Server == server })
}

// errNotJoined says the status tells why the pair waits.
var errNotJoined = errors.New("not joined")

// join registers the repo, gets its token and records it. It returns the record
// as written. On an error the status tells why the pair waits.
func (p *pair) join(ctx context.Context, j joining) (machine.Repo, error) {
	s := p.w.s
	id := pairID{j.common, p.server}
	asked := false
	res, err := join.Join(ctx, join.Request{
		Client: &onboard.Client{Server: p.server, HTTP: &http.Client{Timeout: 30 * time.Second},
			Token: (&askedTokens{TokenSource: s.token(ctx, p.server, p.server, j.start.store), gate: j.gate}).Token, Gate: j.gate},
		// No Account: the entry is this clone id's, not the one the record names,
		// which may be another folder's.
		Repo: j.start.key, CloneID: j.cloneID, Store: j.store,
		NewToken: j.renamed || j.lost, NamedOnly: j.unnamed,
		// The team the gate compares with.
		Team:        func(string, onboard.Me) (string, error) { return j.start.team, nil },
		BeforeToken: func(context.Context) error { asked = true; return nil },
	})
	// A request for a token may have ended the old one. Until the join is
	// recorded, the next one asks for another.
	if asked {
		s.mu.Lock()
		s.lost[id] = true
		s.mu.Unlock()
	}
	if ctx.Err() != nil && (err != nil || res.Status != join.Ready) {
		return machine.Repo{}, errNotJoined
	}
	var held *refusal
	switch {
	case errors.Is(err, errChanged):
		p.set(Retrying, errChanged.Error())
		return machine.Repo{}, errChanged
	case errors.As(err, &held):
		p.set(Held, held.Error())
	case err != nil:
		if serverFailed(err) {
			p.failed(j.dir)
		}
		p.set(Retrying, err.Error())
	case res.Status == join.Waiting:
		p.set(ApprovalRequired, "waiting for approval for team "+res.Team)
	case res.Status == join.SignIn:
		s.drop(ctx, p.server, p.server)
		p.failed(j.dir)
		j.signIn("the server needs a new sign-in")
	case res.Status == join.NoAccess:
		p.failed(j.dir)
		p.set(Retrying, "the server gives this login no access to the repo")
	case res.Status == join.Unreachable:
		p.failed(j.dir)
		p.set(Retrying, fmt.Sprintf("the server cannot be reached: %v", res.Unreachable))
	case res.Status == join.Ready:
		// A new pair is recorded as moved. Remote is left as it is: only a chosen
		// one is recorded.
		written, err := p.write(j.common, j.start, func(r *machine.Repo) {
			r.Repo, r.Path, r.Team, r.Account = j.start.key, j.start.path, res.Team, res.Account
		})
		if err != nil {
			p.sawRead(ctx, err) // a repair of machine.json then starts the pair
			p.set(Retrying, err.Error())
			return machine.Repo{}, err
		}
		s.mu.Lock()
		delete(s.lost, id)
		s.mu.Unlock()
		p.describe(func(st *Pair) { st.Team = res.Team })
		return written, nil
	default:
		p.set(Retrying, "the join did not finish")
	}
	return machine.Repo{}, errNotJoined
}

// serverFailed says whether a join ended at a request to the server, not at the
// gate or the store.
func serverFailed(err error) bool {
	var step *join.StepError
	return errors.As(err, &step) && step.Step != "read the stored token" && !errors.Is(err, onboard.ErrHeld)
}

// write changes the record the attempt started from and returns it. A record
// that has changed or gone since is left alone, and none is made again.
func (p *pair) write(common string, start basis, change func(*machine.Repo)) (machine.Repo, error) {
	var written machine.Repo
	err := machine.Update(p.w.s.cfg.MachinePath, func(f *machine.File) error {
		i := recordAt(*f, common, p.server)
		if (i >= 0) != start.exists || i >= 0 && f.Repos[i] != start.rec {
			return errChanged
		}
		if i < 0 {
			f.Repos = append(f.Repos, machine.Repo{CommonDir: common, Server: p.server, On: true, Move: "moved"})
			i = len(f.Repos) - 1
		}
		change(&f.Repos[i])
		written = f.Repos[i]
		return nil
	})
	return written, err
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
	dir  *state.Dir
	stop context.CancelFunc

	committed, postFailed, posted bool
	refused                       error

	// A failed check or head send is sent again within every, unless there is
	// nothing left to send. failedAt is when the last one failed, by clock; 0
	// after a batch, which is tried until it is taken.
	every, failedAt time.Duration
	clock           func() time.Duration
}

// checkResend is how often the loop sends a kept check or head again.
const checkResend = 30 * time.Second

// clockOf is the time as the loop counts it, from an arbitrary start.
func clockOf(l *relay.Loop) func() time.Duration {
	if l.Clock != nil {
		return func() time.Duration { _, mono := l.Clock(); return mono }
	}
	start := time.Now()
	return func() time.Duration { return time.Since(start) }
}

// waiting is called between cycles: after one with no failure, the pair is
// delivering.
func (o *observed) waiting() {
	// Past the time it would have been sent again, with some to spare.
	if o.failedAt != 0 && o.clock()-o.failedAt > o.every+o.every/3 {
		o.postFailed, o.failedAt = false, 0
	}
	if !o.committed || o.postFailed {
		return
	}
	if o.posted {
		o.p.delivered()
	}
	o.p.mu.Lock()
	o.p.retried = false
	o.p.mu.Unlock()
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
	s.o.postFailed, s.o.failedAt = err != nil, 0
	if err != nil && len(items) == 0 && s.o.clock != nil {
		s.o.failedAt = max(s.o.clock(), 1)
	}
	if err == nil {
		s.o.posted = true
		return res, nil
	}
	var ce *client.Error
	// A send that timed out failed; one this pair stopped did not.
	if !errors.As(err, &ce) || errors.Is(ctx.Err(), context.Canceled) {
		return res, err
	}
	// Recorded unless the gate held it, or was cut short.
	var asked *gateError
	if !errors.As(err, &asked) && ce.Class != client.Held && (ce.Class != client.Retryable || ce.Cause == nil) {
		s.o.p.failed(s.o.dir)
	}
	// Cut by its own time limit, a send was not refused: the loop goes on.
	if ctx.Err() != nil {
		s.o.p.set(Retrying, "the send did not finish in time")
		return res, err
	}
	switch ce.Class {
	case client.Unauthorized:
		// A check or head send only warns of this: end the loop. A refused
		// batch ends it anyway.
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

// observedState keeps the cursor to the attempt that holds the lock.
type observedState struct {
	*state.Dir
	o      *observed
	ask    func() error
	locked func() bool
}

func (s observedState) Begin() (string, bool, error) {
	if !s.locked() {
		return "", false, errChanged
	}
	return s.Dir.Begin()
}

// Commit asks the gate: a scan with no items commits without a request.
func (s observedState) Commit() error {
	err := s.ask()
	if err == nil {
		err = s.Dir.Commit()
	}
	s.o.committed = err == nil
	return err
}

// WriteLastFail records nothing: the poster does, and knows what failed.
func (s observedState) WriteLastFail(time.Time) error { return nil }

// Abort leaves the scratch cursor of another relay alone.
func (s observedState) Abort() error {
	if !s.locked() {
		return nil
	}
	return s.Dir.Abort()
}
