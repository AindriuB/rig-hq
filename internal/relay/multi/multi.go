// Package multi runs every repo on this machine that the rules allow, in one
// process: one goroutine for each repo and server. It reads ~/.rig/repos and
// machine.json and writes what it knows to status.json.
package multi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/AindriuB/rig-hq/internal/relay"
	"github.com/AindriuB/rig-hq/internal/relay/client"
	"github.com/AindriuB/rig-hq/internal/relay/login"
	"github.com/AindriuB/rig-hq/internal/relay/machine"
	"github.com/AindriuB/rig-hq/internal/relay/notice"
	"github.com/AindriuB/rig-hq/internal/relay/repos"
	"github.com/AindriuB/rig-hq/internal/relay/source"
	"github.com/AindriuB/rig-hq/internal/relay/state"
)

// Config is what Run needs. Only MachinePath is required.
type Config struct {
	MachinePath string // machine.json; status.json is written beside it
	ConfigPath  string // config.json, which old relays read; "" means none
	Rig         string // the rig binary; "" means rig on PATH
	Environment string // for a pair whose record names none
	Version     string
	Interval    time.Duration // between scans; 0 means 2 s
	CheckEvery  time.Duration // between workflow checks; 0 means 30 s
	MaxEvents   int
	MaxBytes    int
	Log         *slog.Logger
	Stderr      io.Writer // rig's stderr

	// Notify shows a desktop notice; nil means notice.Show.
	Notify func(ctx context.Context, title string, lines []string) error
	// After times the delay before a stopped pair starts again; nil means time.After.
	After func(time.Duration) <-chan time.Time
	// Tune, if set, sees each pair's loop before it runs.
	Tune func(*relay.Loop)

	home string // where ~/.rig is, for tests; "" means the user's home
	// sleep times a loop's waits, for tests; nil means time.After.
	sleep func(time.Duration) <-chan time.Time
}

const (
	rigSlots  = 2
	fullEvery = 5 * time.Minute // remotes are read again although nothing changed
	// firstPass is how long the status file and a notice wait for repos that
	// are still being read.
	firstPass = 5 * time.Second
	// stopLimit is how long a stop waits for the pairs before it saves the logins.
	stopLimit = 8 * time.Second
	// loginWait limits the wait for another process to renew a login.
	loginWait = 30 * time.Second
)

// watchEvery is how often the watched files are looked at; tests shorten it.
var watchEvery = time.Second

// evalRetry is how soon a repo that could not be read is read again.
var evalRetry = 10 * time.Second

// pairID names one pair: the git common directory and the server.
type pairID struct{ commonDir, server string }

type server struct {
	cfg     Config
	home    string
	sources *login.Sources
	slots   *source.Slots
	dirty   chan struct{} // something in the status may have changed

	mu sync.Mutex
	// logins holds, by server and account, the store of every token source used.
	logins map[[2]string]machine.Store
	lost   map[pairID]bool // the last token request got no usable answer
	// devices holds, by server, the issuer, client id and scopes of the last
	// device login read, or none of them for a pasted token. No token is kept.
	devices map[string]login.Credential
}

func (s *server) places() state.Places {
	return Places(s.home, s.cfg.MachinePath, s.cfg.ConfigPath, func(dir string, err error) {
		s.cfg.Log.Warn("a folder cannot be read, so its clone id does not count for another", "repo", dir, "err", err)
	})
}

// Run serves until ctx ends. It then stops every pair and saves renewed logins.
func Run(ctx context.Context, cfg Config) error {
	if cfg.MachinePath == "" {
		return errors.New("no machine.json path")
	}
	if cfg.Interval == 0 {
		cfg.Interval = 2 * time.Second
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	// Every message and error of the service passes here.
	cfg.Log = slog.New(scrubHandler{cfg.Log.Handler()})
	if cfg.Stderr != nil {
		w := &scrubWriter{w: cfg.Stderr}
		cfg.Stderr = w
		defer w.flush()
	}
	if cfg.Notify == nil {
		cfg.Notify = notice.Show
	}
	if cfg.After == nil {
		cfg.After = time.After
	}
	home := cfg.home
	if home == "" {
		var err error
		if home, err = os.UserHomeDir(); err != nil {
			return err
		}
	}
	unlock, err := lockServe(cfg.MachinePath)
	if err != nil {
		return err
	}
	defer func() {
		if err := unlock(); err != nil {
			cfg.Log.Error("release lock", "err", err)
		}
	}()
	s := &server{
		cfg: cfg, home: home, slots: source.NewSlots(rigSlots), dirty: make(chan struct{}, 1),
		logins: map[[2]string]machine.Store{}, lost: map[pairID]bool{},
		sources: &login.Sources{Store: login.MachineStores(cfg.MachinePath), Options: login.Options{Log: cfg.Log, LockWait: loginWait}},
	}
	s.supervise(ctx)
	fctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.sources.Flush(fctx); err != nil {
		cfg.Log.Error("could not save refreshed tokens; next start may need rig-relay login", "err", err)
	}
	return nil
}

func (s *server) changed() {
	select {
	case s.dirty <- struct{}{}:
	default:
	}
}

// lockServe opens the state directory and marker before trying the lock.
// A second service cannot start pairs or publish status.
func lockServe(machinePath string) (func() error, error) {
	dir, err := state.Open(filepath.Dir(machinePath), "serve")
	if err != nil {
		return nil, err
	}
	unlock, err := dir.Lock()
	if errors.Is(err, state.ErrLocked) {
		return nil, errors.New("rig-relay serve is already running on this machine")
	}
	return unlock, err
}

// supervisor is what the one goroutine that watches the machine remembers.
type supervisor struct {
	*server
	workers map[string]*worker // by the directory as found
	status  Status
	noticed map[string]bool // held repos already named in a notice
	// unwritten is set from a failed write of the status file to the next that
	// works.
	unwritten bool
	// prior is the last status file of the run before, for repos not yet read.
	prior   map[string][]Pair
	deleted []Problem
	marker  string
	pending time.Time // since when a held repo waits for its notice
}

func (s *server) supervise(ctx context.Context) {
	sv := &supervisor{server: s, workers: map[string]*worker{}, noticed: map[string]bool{}, prior: map[string][]Pair{},
		status: Status{V: StatusVersion, Version: s.cfg.Version, Started: time.Now().UTC().Round(time.Second)},
		marker: readMarker(s.cfg.MachinePath)}
	path := StatusPath(s.cfg.MachinePath)
	last, err := ReadStatus(path)
	if err != nil {
		s.cfg.Log.Warn("read the last status file", "err", err)
	}
	for _, p := range last.Pairs {
		sv.prior[p.CommonDir] = append(sv.prior[p.CommonDir], p)
		if p.State == Held {
			sv.noticed[p.CommonDir] = true
		}
	}
	var wg sync.WaitGroup
	defer func() {
		done := make(chan struct{})
		go func() { wg.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(stopLimit):
			s.cfg.Log.Warn("some pairs did not stop in time")
		}
	}()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	started := time.Now()
	tick := time.NewTicker(watchEvery)
	defer tick.Stop()
	scan := true
	for ctx.Err() == nil {
		var problems []Problem
		if scan {
			problems = sv.find(ctx, &wg)
			sv.watchMarker(ctx)
		} else {
			problems = sv.status.Problems
		}
		sv.report(ctx, path, problems, time.Since(started) > firstPass)
		select {
		case <-ctx.Done():
		case <-tick.C:
			scan = true
		case <-s.dirty:
			scan = false
		}
	}
}

// find starts a worker for each repository rig or machine.json names, stops
// those neither names, and returns the problem files.
func (sv *supervisor) find(ctx context.Context, wg *sync.WaitGroup) []Problem {
	var problems []Problem
	dir := filepath.Join(sv.home, ".rig", "repos")
	list, err := repos.List(dir, time.Now())
	if err != nil {
		problems = append(problems, Problem{dir, err.Error()})
	}
	// One that rig has written again is a problem no more.
	sv.deleted = slices.DeleteFunc(sv.deleted, func(p Problem) bool {
		_, err := os.Lstat(p.File)
		return err == nil
	})
	for _, file := range list.Deleted {
		sv.cfg.Log.Warn("deleted a damaged repository file; rig writes it again", "file", file)
		sv.deleted = append(sv.deleted, Problem{file, "damaged and deleted; rig writes it again"})
	}
	for _, p := range list.Kept {
		problems = append(problems, Problem{p.File, clean(p.Reason)})
	}
	problems = append(problems, sv.deleted...)

	type found struct{ listed, temporary bool }
	want := map[string]found{}
	infos := list.Identities()
	add := func(dir string, f found) {
		info, err := os.Stat(dir)
		if err == nil && slices.ContainsFunc(infos, func(o os.FileInfo) bool { return os.SameFile(o, info) }) {
			return
		}
		if err == nil {
			infos = append(infos, info)
		}
		want[dir] = f
	}
	for _, r := range list.Repos {
		want[r.CommonDir] = found{listed: true, temporary: r.Temporary}
	}
	f, merr := machine.Load(sv.cfg.MachinePath)
	if merr != nil {
		problems = append(problems, Problem{sv.cfg.MachinePath, clean(merr.Error())})
	}
	for _, rec := range f.Repos {
		if dir := filepath.Clean(rec.CommonDir); !want[dir].listed {
			add(dir, found{})
		}
	}
	for dir, w := range sv.workers {
		// A damaged machine.json names no records: nothing is forgotten for it.
		if _, ok := want[dir]; !ok && merr == nil {
			w.cancel()
			delete(sv.workers, dir)
		}
	}
	for dir, f := range want {
		w := sv.workers[dir]
		if w == nil {
			wctx, cancel := context.WithCancel(ctx)
			w = &worker{s: sv.server, dir: dir, cancel: cancel, kick: make(chan struct{}, 1), shared: relay.NewSharedCheck(), pairs: map[string]*pair{}}
			w.listed, w.temporary = f.listed, f.temporary
			sv.workers[dir] = w
			wg.Add(1)
			go func() {
				defer wg.Done()
				w.run(wctx)
			}()
		}
		w.mu.Lock()
		w.listed, w.temporary = f.listed, f.temporary
		w.mu.Unlock()
	}
	return problems
}

func readMarker(machinePath string) string {
	b, _ := os.ReadFile(login.MarkerPath(machinePath))
	return string(b)
}

// watchMarker reads every login again when login or logout touched the marker.
func (sv *supervisor) watchMarker(ctx context.Context) {
	m := readMarker(sv.cfg.MachinePath)
	if m == sv.marker {
		return
	}
	sv.marker = m
	workers := make([]*worker, 0, len(sv.workers))
	for _, w := range sv.workers {
		workers = append(workers, w)
	}
	accounts := map[string][]string{} // server -> the accounts it has a source for
	for _, w := range workers {
		for _, server := range w.servers("") {
			accounts[server] = nil
		}
	}
	sv.mu.Lock()
	for k := range sv.logins {
		accounts[k[0]] = append(accounts[k[0]], k[1])
	}
	sv.mu.Unlock()
	// Each server by itself: the renewal of one login may hang.
	for server, names := range accounts {
		go func() {
			for _, account := range names {
				sv.drop(ctx, server, account)
			}
			for _, w := range workers {
				w.kickPair(server)
			}
		}()
	}
}

// kickPair starts the pair of server again now, if there is one.
func (w *worker) kickPair(server string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if p := w.pairs[server]; p != nil {
		p.wake()
	}
}

// token is a new handle on the shared token source of server and account. A
// source made from another store than the one now recorded is dropped first.
func (s *server) token(ctx context.Context, server, account string, store machine.Store) client.TokenSource {
	key := [2]string{server, account}
	s.mu.Lock()
	old := s.logins[key]
	s.mu.Unlock()
	// A key never used has no source, so its drop does nothing.
	if old != store {
		s.drop(ctx, server, account)
	}
	// Recorded after the drop, so that no other pair goes ahead of it.
	s.mu.Lock()
	s.logins[key] = store
	s.mu.Unlock()
	return s.sources.Source(server, account)
}

// drop makes the next use of the login read its store again.
func (s *server) drop(ctx context.Context, server, account string) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := s.sources.Drop(ctx, server, account); err != nil && ctx.Err() == nil {
		s.cfg.Log.Warn("could not save a renewed login", "server", server, "err", err)
	}
}

// report writes the status file if it changed, and shows a notice for repos
// newly held. Until every repo has been read, or late, it does neither.
func (sv *supervisor) report(ctx context.Context, path string, problems []Problem, late bool) {
	st := sv.status
	st.Pairs, st.Problems = []Pair{}, problems
	sv.status.Problems = problems
	complete := true
	var held []string
	lines := map[string]string{}
	for dir, w := range sv.workers {
		entries, common, evaluated := w.snapshot()
		if !evaluated {
			complete = false
			st.Pairs = append(st.Pairs, sv.prior[dir]...)
			continue
		}
		st.Pairs = append(st.Pairs, entries...)
		// A repo that delivers again gets a notice when it is next held.
		if slices.ContainsFunc(entries, func(p Pair) bool { return p.State == Delivering }) {
			delete(sv.noticed, common)
		}
		if len(entries) > 0 && !slices.ContainsFunc(entries, func(p Pair) bool { return p.State != Held }) && !sv.noticed[common] {
			held = append(held, common)
			p := entries[0]
			lines[common] = fmt.Sprintf("%s: %s", p.Path, p.Reason)
		}
	}
	if !complete && !late {
		return
	}
	for i, p := range st.Pairs {
		// A pair with no loop keeps what its cursor directory holds.
		if p.Server != "" && (p.State == Held || p.State == Off || p.State == Old) {
			r := state.NewReader(p.CommonDir, p.Server)
			if t, ok := r.LastAck(); ok {
				p.LastDelivery = t
			}
			if t, ok := r.LastFail(); ok {
				p.LastFailure = t
			}
		}
		st.Pairs[i] = scrubbed(p)
	}
	st.Problems = slices.Clone(st.Problems)
	for i, p := range st.Problems {
		st.Problems[i] = Problem{scrub(p.File), scrub(p.Reason)}
	}
	slices.SortFunc(st.Pairs, func(a, b Pair) int {
		if c := strings.Compare(a.CommonDir, b.CommonDir); c != 0 {
			return c
		}
		return strings.Compare(a.Server, b.Server)
	})
	slices.SortFunc(st.Problems, func(a, b Problem) int { return strings.Compare(a.File, b.File) })
	data, err := encodeStatus(st)
	if err == nil {
		// Compared with the file, which may have been removed or damaged.
		if disk, rerr := os.ReadFile(path); rerr != nil || !bytes.Equal(disk, data) {
			if err = writeStatus(path, data); err == nil {
				sv.unwritten = false
			}
		}
	}
	if err != nil && !sv.unwritten {
		sv.unwritten = true
		sv.cfg.Log.Error("write the status file", "err", err)
	}
	if len(held) == 0 {
		sv.pending = time.Time{}
		return
	}
	if sv.pending.IsZero() {
		sv.pending = time.Now()
	}
	if !complete && time.Since(sv.pending) < firstPass {
		return
	}
	sv.pending = time.Time{}
	slices.Sort(held)
	var body []string
	for _, c := range held {
		sv.noticed[c] = true
		body = append(body, scrub(lines[c]))
	}
	title := fmt.Sprintf("rig-relay holds %d repo(s); see rig-relay status", len(held))
	go func() {
		nctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if err := sv.cfg.Notify(nctx, title, body); err != nil {
			sv.cfg.Log.Warn("show a notice", "err", err)
		}
	}()
}
