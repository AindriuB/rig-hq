package multi

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AindriuB/rig-hq/internal/relay"
	"github.com/AindriuB/rig-hq/internal/relay/machine"
	"github.com/AindriuB/rig-hq/internal/relay/source"
)

// worker watches one repository and runs a pair for each server it may be sent
// to. Only its own goroutine reads the repository, so a stuck git stops no other.
type worker struct {
	s      *server
	dir    string // the git directory as rig or machine.json names it
	cancel context.CancelFunc
	kick   chan struct{}
	shared *relay.SharedCheck // the checks of the repo, for all its servers

	mu        sync.Mutex
	listed    bool // rig records it; a repo only in machine.json joins no new server
	temporary bool
	common    string
	static    []Pair // entries with no running pair
	pairs     map[string]*pair
	evaluated bool

	wg        sync.WaitGroup
	slotsOnce sync.Once
	slots     *source.Slots // the repo's share of the slots
	failed    bool          // the last read of the repo failed
}

// share is what the rig runs of every pair of the repo take.
func (w *worker) share() *source.Slots {
	w.slotsOnce.Do(func() { w.slots = w.s.slots.One() })
	return w.slots
}

// snapshot is the worker's status entries and whether the repo has been read.
func (w *worker) snapshot() (entries []Pair, common string, evaluated bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	entries = slices.Clone(w.static)
	// A running pair holds its lock, so new-id would refuse.
	busy := false
	for _, p := range w.pairs {
		p.mu.Lock()
		busy = busy || p.running
		p.mu.Unlock()
	}
	for _, p := range w.pairs {
		st := p.status()
		p.mu.Lock()
		if p.copied && busy {
			st.Reason, st.Commands = st.Reason+refusedText+lockHeld, nil
		}
		p.mu.Unlock()
		entries = append(entries, st)
	}
	slices.SortFunc(entries, func(a, b Pair) int { return strings.Compare(a.Server, b.Server) })
	return entries, w.common, w.evaluated
}

// wakeBlind starts at once the pairs whose last read failed, now that the repo
// can be read. Unless it had recovered, only once until a clean cycle, so that a
// failure only the pair sees still backs off.
func (w *worker) wakeBlind(recovered bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, p := range w.pairs {
		p.mu.Lock()
		if p.blind && (recovered || !p.retried) {
			p.blind, p.retried = false, true
			p.wake()
		}
		p.mu.Unlock()
	}
}

// servers are those with a pair, and own.
func (w *worker) servers(own string) []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append(slices.Collect(maps.Keys(w.pairs)), own)
}

func (w *worker) run(ctx context.Context) {
	defer w.wg.Wait()
	tick := time.NewTicker(watchEvery)
	defer tick.Stop()
	var seen string
	var at time.Time
	asked := false // a pair could not read
	for {
		stamp := w.stamp()
		if asked || stamp != seen || time.Since(at) >= fullEvery || (w.failed && time.Since(at) >= evalRetry) {
			seen, at = stamp, time.Now()
			recovered := w.failed
			w.evaluate(ctx)
			if !w.failed {
				w.wakeBlind(recovered)
			}
			w.s.changed()
		}
		asked = false
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-w.kick:
			asked = true
		}
	}
}

// stamp changes when what decides the pairs of the repo may have: machine.json,
// the remotes, git's own URL rewriting and whether rig records it.
func (w *worker) stamp() string {
	w.mu.Lock()
	common := w.common
	b := strings.Builder{}
	b.WriteString(strconv.FormatBool(w.listed) + strconv.FormatBool(w.temporary))
	w.mu.Unlock()
	if common == "" {
		common = w.dir
	}
	xdg := os.Getenv("XDG_CONFIG_HOME")
	if xdg == "" {
		xdg = filepath.Join(w.s.home, ".config")
	}
	for _, path := range []string{
		w.s.cfg.MachinePath,
		common,
		filepath.Join(common, "config"),
		filepath.Join(common, "config.worktree"),
		filepath.Join(w.s.home, ".gitconfig"),
		filepath.Join(xdg, "git", "config"),
		os.Getenv("GIT_CONFIG_GLOBAL"),
	} {
		b.WriteByte(';')
		fi, err := os.Stat(path)
		switch {
		case err != nil:
			b.WriteByte('-')
		case fi.IsDir(): // its time changes with every git write
			b.WriteByte('d')
		default:
			b.WriteString(strconv.FormatInt(fi.ModTime().UnixNano(), 10) + "." + strconv.FormatInt(fi.Size(), 10))
		}
	}
	return b.String()
}

func runnerFor(cfg Config, path string, slots *source.Slots) source.Runner {
	return source.Runner{Bin: cfg.Rig, Repo: path, Stderr: cfg.Stderr, Slots: slots}
}

func (w *worker) isTemporary() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.temporary
}

// isRecordOf compares as Decide does.
func isRecordOf(r machine.Repo, common, server string) bool {
	return r.Server == server && filepath.Clean(r.CommonDir) == filepath.Clean(common)
}

// recordAt is the index of the record of common and server, or -1. The last
// one counts, as Decide reads them.
func recordAt(f machine.File, common, server string) int {
	for i := len(f.Repos) - 1; i >= 0; i-- {
		if isRecordOf(f.Repos[i], common, server) {
			return i
		}
	}
	return -1
}

func recordOf(f machine.File, common, server string) (machine.Repo, bool) {
	if i := recordAt(f, common, server); i >= 0 {
		return f.Repos[i], true
	}
	return machine.Repo{}, false
}

func machineRemotes(in []source.Remote) []machine.Remote {
	out := make([]machine.Remote, len(in))
	for i, r := range in {
		out[i] = machine.Remote(r)
	}
	return out
}

// view is what one read of the repo gave.
type view struct {
	file     machine.File
	common   string
	resolved bool // common came from git
	path     string
	remotes  []machine.Remote
}

// read reads machine.json and the repo. common is set even on an error.
func (w *worker) read(ctx context.Context) (view, error) {
	v := view{common: filepath.Clean(w.dir)}
	var err error
	if v.file, err = machine.Load(w.s.cfg.MachinePath); err != nil {
		return v, err
	}
	common, err := source.Runner{Repo: w.dir}.CommonDir(ctx)
	if err != nil {
		return v, err
	}
	v.common, v.resolved = common, true
	w.adopt(&v.file, common)
	old := ""
	for _, rec := range v.file.Repos {
		if filepath.Clean(rec.CommonDir) == common && rec.Path != "" {
			old = rec.Path
			break
		}
	}
	var remotes []source.Remote
	if v.path, remotes, err = readRepo(ctx, common, old); err != nil {
		return v, err
	}
	v.remotes = machineRemotes(remotes)
	return v, nil
}

// adopt writes down the off records that are common's by its folder, so that
// every command finds them. f has them even if the write fails.
func (w *worker) adopt(f *machine.File, common string) bool {
	if !f.Adopt(common) {
		return false
	}
	err := machine.Update(w.s.cfg.MachinePath, func(now *machine.File) error {
		now.Adopt(common)
		return nil
	})
	if err != nil {
		w.s.cfg.Log.Warn("move the record of a repo", "repo", common, "err", err)
	}
	return true
}

// standsIn says whether w.dir is only a name that an off record gave a folder
// whose git directory is elsewhere, and hands the record to that one.
func (w *worker) standsIn(ctx context.Context, f machine.File) bool {
	for _, rec := range f.Repos {
		if rec.On || rec.Path == "" || filepath.Clean(rec.CommonDir) != filepath.Clean(w.dir) {
			continue
		}
		common, err := source.Runner{Repo: rec.Path}.CommonDir(ctx)
		if err == nil && w.adopt(&f, common) {
			return true
		}
	}
	return false
}

// evaluate reads the repo and starts, stops or wakes its pairs.
func (w *worker) evaluate(ctx context.Context) {
	w.mu.Lock()
	listed, temporary := w.listed, w.temporary
	w.mu.Unlock()
	v, err := w.read(ctx)
	if ctx.Err() != nil {
		return
	}
	w.failed = err != nil
	// Its worker goes with the record.
	if err != nil && w.standsIn(ctx, v.file) {
		w.apply(ctx, v, nil, nil)
		return
	}
	var records []string // the servers that have a record
	for _, rec := range v.file.Repos {
		if filepath.Clean(rec.CommonDir) == v.common && !slices.Contains(records, rec.Server) {
			records = append(records, rec.Server)
		}
	}
	// A temporary repo with no record is skipped, whether or not it can be read.
	// A running pair is kept only while nothing can be read.
	if temporary && len(records) == 0 && (err == nil || w.idle()) {
		w.apply(ctx, v, nil, nil)
		return
	}
	if err != nil {
		w.unreadable(ctx, v, records, err)
		return
	}
	// A temporary repo never joins by itself.
	servers := slices.Clone(records)
	if listed && !temporary {
		allowed, err := v.file.Servers(v.common, v.remotes)
		if err != nil {
			w.unreadable(ctx, v, records, err)
			return
		}
		for _, a := range allowed {
			if !slices.Contains(servers, a.Server) {
				servers = append(servers, a.Server)
			}
		}
		// A server that a repo turned off would go to is shown as held.
		for _, r := range v.file.Rules {
			if r.Action != machine.ActionAllow || slices.Contains(servers, r.Server) {
				continue
			}
			d, err := v.file.Decide(v.common, r.Server, v.remotes)
			if err != nil {
				w.unreadable(ctx, v, records, err)
				return
			}
			if d.Why == machine.OffElsewhere {
				servers = append(servers, r.Server)
			}
		}
	}
	var static []Pair
	run := map[string]string{} // server -> what a change of restarts the loop
	for _, server := range servers {
		rec, has := recordOf(v.file, v.common, server)
		d, err := v.file.Decide(v.common, server, v.remotes)
		if err != nil {
			w.unreadable(ctx, v, records, err)
			return
		}
		entry := Pair{CommonDir: v.common, Path: v.path, Repo: rec.Repo, Server: server, Team: rec.Team}
		install := func() string {
			return InstallCommand(w.s.cfg.ConfigPath, v.path, server, v.file.Stores[server])
		}
		switch {
		case has && rec.Move == "old":
			entry.State, entry.Reason = Old, "its old service still sends it"
		case d.Why == machine.TurnedOff:
			entry.State, entry.Reason = Off, d.Reason()
			// Without a key or a team, install finds both.
			team := cmp.Or(rec.Team, v.file.RuleTeam(server, rec.Repo))
			// allow turns on a record of the key of now only.
			if c := machine.Commands(rec.Repo, server, team); c != nil && team != "" && rec.Repo == keyNow(rec, v.remotes) {
				entry.Commands = c[:1]
			} else {
				entry.Commands = []string{install()}
			}
		case !d.Allowed:
			held(&entry, v.file, d)
			if d.Why == machine.OffElsewhere {
				entry.Commands = append(entry.Commands, install())
			}
		default:
			run[server] = signature(basisOf(w.s.cfg.MachinePath, v.file, v.common, server, v.path, v.remotes, temporary))
			continue
		}
		static = append(static, entry)
	}
	if len(servers) == 0 {
		entry := Pair{CommonDir: v.common, Path: v.path}
		d, err := v.file.Decide(v.common, "", v.remotes)
		if err != nil {
			w.unreadable(ctx, v, records, err)
			return
		}
		// A rule that covers one remote names the other one better.
		for _, r := range v.file.Rules {
			if r.Action != machine.ActionAllow || d.Why != machine.NoRule {
				continue
			}
			near, err := v.file.Decide(v.common, r.Server, v.remotes)
			if err == nil && near.Why == machine.NoRule && near.Key != d.Key {
				d = near
				break
			}
		}
		held(&entry, v.file, d)
		static = append(static, entry)
	}
	for _, p := range static {
		for i := range p.Commands {
			p.Commands[i] = w.s.command(p.Commands[i])
		}
	}
	w.apply(ctx, v, static, run)
}

// keyNow is the key the repo is sent under, by the remote basisOf takes.
func keyNow(rec machine.Repo, remotes []machine.Remote) string {
	name := cmp.Or(redacted(rec.Remote), "origin")
	i := slices.IndexFunc(remotes, func(r machine.Remote) bool { return r.Name == name })
	if i < 0 && rec.Remote == "" && len(remotes) == 1 {
		i = 0
	}
	if i < 0 || len(remotes[i].Keys) == 0 {
		return ""
	}
	return remotes[i].Keys[0]
}

// held fills the entry of a held repo, with the commands that would settle it.
func held(entry *Pair, f machine.File, d machine.Decision) {
	entry.State, entry.Reason = Held, clean(d.Reason())
	if d.Why == machine.OffElsewhere {
		entry.Repo, entry.Team = d.Key, f.RuleTeam(entry.Server, d.Key)
		if c := machine.Commands(d.Key, entry.Server, entry.Team); c != nil {
			entry.Commands = c[:1] // not deny, which would turn it off everywhere
		}
		return
	}
	if d.Why != machine.NoRule {
		return
	}
	entry.Repo = d.Key
	server, team := entry.Server, ""
	// Only rules that agree give a server or team to propose.
	agree := func(of func(machine.Rule) string) string {
		var all []string
		for _, r := range f.Rules {
			if r.Action == machine.ActionAllow && (server == "" || r.Server == server) {
				all = append(all, of(r))
			}
		}
		if len(slices.Compact(all)) == 1 {
			return all[0]
		}
		return ""
	}
	team = agree(func(r machine.Rule) string { return r.Team })
	if server == "" {
		server = agree(func(r machine.Rule) string { return r.Server })
	}
	entry.Commands = machine.Commands(d.Key, server, team)
}

// idle says whether no pair runs.
func (w *worker) idle() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.pairs) == 0
}

// unreadable keeps the pairs there are, running or not: each asks its gate
// before it sends. Repos with records get a pair, which reports what is wrong.
func (w *worker) unreadable(ctx context.Context, v view, records []string, err error) {
	w.failed = true
	run := map[string]string{}
	for _, server := range records {
		run[server] = ""
	}
	w.mu.Lock()
	for server := range w.pairs {
		run[server] = ""
	}
	was, evaluated := slices.Clone(w.static), w.evaluated
	w.mu.Unlock()
	// Just started: the run before knew of pairs that have no record.
	if !evaluated {
		was = w.lastSeen(v.common, clean(reasonOf(err)))
	}
	static := slices.DeleteFunc(was, func(p Pair) bool {
		_, runs := run[p.Server]
		return p.Server == "" || runs
	})
	if len(run)+len(static) == 0 {
		static = []Pair{{CommonDir: v.common, Path: v.path, State: Retrying, Reason: clean(reasonOf(err))}}
	}
	w.apply(ctx, v, static, run)
}

// lastSeen is the pairs the last status file has for common, not yet read again.
func (w *worker) lastSeen(common, reason string) (out []Pair) {
	last, err := ReadStatus(StatusPath(w.s.cfg.MachinePath))
	if err != nil {
		return nil // the supervisor reports it
	}
	for _, p := range last.Pairs {
		if p.CommonDir == common {
			p.State, p.Reason, p.Commands = Retrying, reason, nil
			out = append(out, p)
		}
	}
	return out
}

func reasonOf(err error) string {
	if errors.Is(err, os.ErrNotExist) {
		return "the repo cannot be read: " + err.Error()
	}
	return err.Error()
}

// apply makes the running pairs those in run, and static the other entries.
func (w *worker) apply(ctx context.Context, v view, static []Pair, run map[string]string) {
	w.mu.Lock()
	var stop []*pair
	for server, p := range w.pairs {
		// A pair serves one common directory for life.
		if _, ok := run[server]; !ok || v.resolved && p.common != v.common {
			stop = append(stop, p)
			delete(w.pairs, server)
		}
	}
	w.mu.Unlock()
	// Stopped before the status says so: the lock is then free.
	for _, p := range stop {
		p.stop()
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.common, w.static, w.evaluated = v.common, static, true
	for server, sig := range run {
		rec, has := recordOf(v.file, v.common, server)
		// Not what the pair writes itself, so its own join does not wake it.
		watched, _ := json.Marshal([]any{v.file.Rules, v.file.Stores[server], !has || rec.On, rec.Move == "old", rec.Remote, rec.ReviewHeads, rec.Environment, v.remotes})
		if p := w.pairs[server]; p != nil {
			p.update(sig, string(watched))
			continue
		}
		pctx, cancel := context.WithCancel(ctx)
		p := &pair{w: w, server: server, common: v.common, cancel: cancel, done: make(chan struct{}), kick: make(chan struct{}, 1),
			watched: string(watched),
			st:      Pair{CommonDir: v.common, Path: v.path, Repo: rec.Repo, Server: server, Team: rec.Team, State: Retrying, Reason: "starting"}}
		w.pairs[server] = p
		w.wg.Add(1)
		go func() {
			defer w.wg.Done()
			p.run(pctx)
		}()
	}
}
