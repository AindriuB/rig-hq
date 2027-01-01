package migrate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/AindriuB/rig-hq/internal/relay/install"
	"github.com/AindriuB/rig-hq/internal/relay/machine"
	"github.com/AindriuB/rig-hq/internal/relay/relayconf"
	"github.com/AindriuB/rig-hq/internal/relay/state"
)

// maxFile bounds what is read of a service or config file.
const maxFile = 1 << 20

// readFile is replaced by a test that records what is opened.
var readFile = os.ReadFile

// entry is one service file as its platform reader saw it.
type entry struct {
	file, name string
	// argvs holds each command of the file; argv[0] is the program.
	argvs [][]string
	// A plist with Program may also name a relay in its original argv[0].
	possible bool
	// problems says what about the file is not as install writes it, or why the
	// service cannot be stopped and started. With any, the file is only reported.
	problems   []string
	timers     []string
	timerFiles []string
	// unread is set when the file, or its name, names rig-relay and it is not in
	// the plain form, so what it runs may not be what it seems.
	unread bool
	// mentions is set when what is in the file names rig-relay, its own name
	// aside.
	mentions bool
	// opaque is set when the file, or a line of it, could not be read or parsed;
	// inText when what could be read of it names rig-relay.
	opaque, inText bool
	scheduled      bool
	// hides is set where something is not read: the file, a line, a variable in
	// a command or a drop-in.
	hides bool
	// specifier is set where a command of a unit has a "%" that systemd expands.
	specifier bool
	// shared is set when another file has this one's label. The file may be
	// plain, so it is still resolved.
	shared bool
}

// Find reads the services of goos ("darwin" or "linux"). chosen is the login
// store machine.json already holds for each server.
//
// Known limit: a relay started from inside a script is not found.
func Find(ctx context.Context, goos string, env install.Env, chosen map[string]machine.Store) ([]Service, error) {
	out, _, err := find(ctx, goos, env, chosen)
	return out, err
}

// find is Find with what the commands of each service had.
func find(ctx context.Context, goos string, env install.Env, chosen map[string]machine.Store) (out []Service, had [][]Kept, err error) {
	var entries []entry
	switch goos {
	case "darwin":
		entries, err = launchdEntries(env)
	case "linux":
		entries, err = systemdEntries(env)
	default:
		return nil, nil, fmt.Errorf("there are no old services to read on %s", goos)
	}
	if err != nil {
		return nil, nil, err
	}
	stores := map[string]machine.Store{}
	for server, st := range chosen {
		stores[server] = canonicalStore(st)
	}
	for _, e := range entries {
		s, k, ok := describe(ctx, goos, env, e)
		if !ok {
			continue
		}
		if s.Server != "" && s.Store.Kind != "" {
			if first, ok := stores[s.Server]; ok {
				if first != s.Store {
					s.Problems = append(s.Problems, "its login store is not the one chosen for "+s.Server)
				}
			} else if s.Understood() {
				stores[s.Server] = s.Store
			}
		}
		out, had = append(out, s), append(had, k)
	}
	return out, had, nil
}

// describe turns an entry into a service; ok is false when it is not one.
func describe(ctx context.Context, goos string, env install.Env, e entry) (Service, []Kept, bool) {
	var had []Kept
	s := Service{File: e.file, Name: e.name, Timers: e.timers, TimerFiles: e.timerFiles}
	var runs []invocation
	var mention bool
	own := installName(goos, e.name)
	for _, argv := range e.argvs {
		r, mentioned, possible := command(argv, own)
		runs = append(runs, r...)
		mention = mention || mentioned
		e.possible = e.possible || possible
		// A separate Exec line can hide a repo even when we read another.
		e.hides = e.hides || possible || shellExpands(argv)
	}
	found := len(runs) > 0 || mention || e.possible
	// Row 12 applies only when we could not read any relay invocation.
	unreadPart := e.hides || e.specifier
	named := e.inText || strings.Contains(filepath.Base(e.file), binary)
	s.Unread = len(runs) == 0 && (e.possible || unreadPart && named) && !oneService(goos, e.name)
	// Look does not name the one service's file, or one that names rig-relay
	// only by what it links to.
	s.passedOver = oneService(goos, e.name) || e.opaque && !found && !s.Unread
	if !found && !s.Unread && (!e.unread || serves(e.argvs, own) || another(goos, e)) {
		return Service{}, nil, false
	}
	first := invocation{wrapped: true}
	if len(runs) > 0 {
		first = runs[0]
	}
	f := parseArgs(first.args)
	if found && first.wrapped {
		s.Problems = []string{"a wrapper script or shell is around the command"}
	} else if found {
		s.Problems = f.problems
	}
	s.Problems = append(s.Problems, e.problems...)
	if e.shared {
		s.Problems = append(s.Problems, "another service file has its label")
	}
	if slices.ContainsFunc(runs, func(r invocation) bool { return r.unseen }) {
		s.Problems = append(s.Problems, "the first two bytes of its program rig-relay cannot be read")
	}
	slices.Sort(s.Problems)
	s.Problems = slices.Compact(s.Problems)

	s.ReviewHeads, s.WorkflowChecks = f.set["review-heads"], f.set["workflow-checks"]
	s.MayHideRepos = e.hides || len(runs) == 0
	s.Mention = len(runs) == 0 && !s.Unread
	s.RepoUnread = s.Unread
	for i, r := range runs {
		o := &s
		if i > 0 {
			// The other runs are read only for their pairs.
			o, f = &Service{}, parseArgs(r.args)
		}
		if r.wrapped || len(e.problems) > 0 {
			writtenOut(f, o)
		} else {
			resolve(ctx, goos, env, f, o)
		}
		for _, n := range []struct {
			name string
			had  bool
		}{{"--from-start", f.set["from-start"]}, {"--interval", f.value["interval"] != ""}, {"--once", f.set["once"]}} {
			if n.had && !slices.Contains(s.NotKept, n.name) {
				s.NotKept = append(s.NotKept, n.name)
			}
		}
		p := Pair{o.Repo, o.Server}
		k := kept(f, r, o, e)
		s.RepoUnread = s.RepoUnread || p.Repo == ""
		// A program that is not there hides nothing; one that cannot be seen
		// may be a wrapper.
		s.MayHideRepos = s.MayHideRepos || r.wrapped || r.unseen && !r.absent || p.Repo == ""
		if p == (Pair{}) {
			continue
		}
		if at := slices.Index(s.Pairs, p); at >= 0 {
			had[at] = bothKept(had[at], k)
		} else {
			s.Pairs, had = append(s.Pairs, p), append(had, k)
		}
	}
	if len(e.timers) > 0 || e.scheduled {
		s.NotKept = append(s.NotKept, "timer mode")
	}
	return s, had, true
}

// kept is what the command r, read into o, had. Only a command that was
// resolved has more than what is written out in it.
func kept(f flags, r invocation, o *Service, e entry) (k Kept) {
	lose := func(what string) {
		if !slices.Contains(k.Lost, what) {
			k.Lost = append(k.Lost, what)
		}
	}
	value := func(name string) string {
		v, had := f.value[name]
		if had && plain(v) == "" {
			lose("--" + name)
		}
		return plain(v)
	}
	k.ReviewHeads = f.set["review-heads"]
	if o.Config != "" {
		k.Store, k.Remote = o.Store, o.Remote
		// A label from the host name is the default again.
		if src := o.EnvironmentSource; src == "flag" || src == "env" || src == "config" {
			k.Environment = o.Environment
		}
		if k.Remote == "" {
			lose("--remote")
		}
		return k
	}
	if !r.wrapped && len(e.problems) == 0 {
		lose("what its config file sets")
	}
	if _, had := f.value["server"]; had && o.Server == "" {
		lose("--server")
	}
	k.Environment, k.Remote, k.Config = value("environment"), value("remote"), value("config")
	_, hasStore := f.value["store"]
	_, hasFile := f.value["store-file"]
	switch kind, file := plain(f.value["store"]), plain(f.value["store-file"]); {
	case kind == "keychain":
		k.Store = machine.Store{Kind: kind}
	case kind == "file" && filepath.IsAbs(file):
		k.Store = machine.Store{Kind: kind, File: file}
	default:
		if hasStore {
			lose("--store")
		}
		if hasFile {
			lose("--store-file")
		}
	}
	if slices.Contains(f.problems, "the value of --review-heads is not true or false") {
		lose("--review-heads")
	}
	// A word that ends in "$" is where a "$(" cut the command off.
	if len(f.problems) > 0 || slices.ContainsFunc(r.args, func(w string) bool { return strings.HasSuffix(w, "$") }) {
		lose("other arguments")
	}
	for _, p := range e.problems {
		if name, ok := strings.CutPrefix(p, "it sets the variable "); ok && strings.HasPrefix(name, "RIGHQ_RELAY_") {
			lose("the variable " + name)
		}
		if p == "it has a drop-in" {
			lose("what its drop-in sets")
		}
		if strings.Contains(p, "EnvironmentFile") {
			lose("what its environment file sets")
		}
	}
	for _, argv := range e.argvs {
		if slices.ContainsFunc(argv, func(w string) bool { return strings.Contains(w, "RIGHQ_RELAY_") }) {
			lose("the RIGHQ_RELAY_ variables of its command")
		}
	}
	return k
}

// bothKept is what two commands of one pair agree on.
func bothKept(a, b Kept) Kept {
	lose := func(what string) {
		if !slices.Contains(a.Lost, what) {
			a.Lost = append(a.Lost, what)
		}
	}
	for _, what := range b.Lost {
		lose(what)
	}
	if a.Store != b.Store {
		a.Store = machine.Store{}
		lose("--store")
	}
	if a.Remote != b.Remote {
		a.Remote = ""
		lose("--remote")
	}
	if a.Environment != b.Environment {
		a.Environment = ""
		lose("--environment")
	}
	if a.Config != b.Config {
		a.Config = ""
		lose("--config")
	}
	if a.ReviewHeads != b.ReviewHeads {
		a.ReviewHeads = false
		lose("--review-heads")
	}
	return a
}

// serves reports whether every command is the new service's.
func serves(argvs [][]string, own bool) bool {
	for _, argv := range argvs {
		if len(argv) < 2 || argv[1] != "serve" || !startsRelay(argv, own) {
			return false
		}
	}
	return len(argvs) > 0
}

// writtenOut gives only the repo and server written out on a command line that
// is not run as it stands. No file it names is opened.
func writtenOut(f flags, s *Service) {
	if repo := plain(f.value["repo"]); filepath.IsAbs(repo) {
		s.Repo = absolute(repo)
	}
	s.Server, _ = relayconf.NormaliseServer(plain(f.value["server"]))
}

// resolve fills in what `rig-relay run` would take from its flags and its
// config file. A plain file sets no variable but PATH and no working folder.
func resolve(ctx context.Context, goos string, env install.Env, f flags, s *Service) {
	// run takes "." without --repo, which is no more absolute than none.
	if repo := f.value["repo"]; filepath.IsAbs(repo) {
		s.Repo = absolute(repo)
	} else {
		s.Problems = append(s.Problems, "--repo is not an absolute path")
	}
	// launchd starts a service in "/", systemd a user's in its home folder.
	wd := "/"
	if goos == "linux" {
		wd = env.Getenv("HOME")
	}
	abs := func(p string) string {
		if p == "" || filepath.IsAbs(p) {
			return p
		}
		return filepath.Join(wd, p)
	}
	dir := configDir(goos, env)
	cfgPath := abs(f.value["config"])
	if cfgPath == "" {
		cfgPath = filepath.Join(dir, "config.json")
	}
	cfgPath = canonical(cfgPath)

	o := relayconf.Overrides{
		Server: f.value["server"], Rig: f.value["rig"], Interval: f.value["interval"],
		Store: f.value["store"], StoreFile: abs(f.value["store-file"]), Environment: f.value["environment"],
	}
	// Load's default credential file is that of this process, not of the service.
	file := readConfig(cfgPath)
	if o.StoreFile == "" && file.StoreFile == nil {
		o.StoreFile = filepath.Join(dir, "credentials.json")
	}
	cfg, err := relayconf.Load(cfgPath, o, func(string) string { return "" }, "")
	if err != nil {
		// A service already left alone needs no second reason.
		if s.Understood() {
			s.Problems = append(s.Problems, "its settings cannot be read: "+err.Error())
		}
		// The new service must be kept off the pair, so still give the server.
		for _, raw := range []string{o.Server, file.Server} {
			if raw != "" {
				s.Server, _ = relayconf.NormaliseServer(raw)
				break
			}
		}
		return
	}
	s.Config, s.Server, s.Rig = cfgPath, cfg.Server, cfg.Rig
	s.Environment, s.EnvironmentSource = cfg.Environment, cfg.EnvironmentSource
	s.Store = canonicalStore(machine.Store{Kind: cfg.Store, File: abs(cfg.StoreFile)})
	s.Account = f.value["credential"]
	if s.Account == "" {
		s.Account = cfg.Server
	}
	s.Remote = f.value["remote"]
	if s.Remote == "" {
		s.Remote, err = savedRemote(ctx, cfgPath, s.Repo)
		if err != nil {
			s.Problems = append(s.Problems, "its saved remote cannot be read: "+err.Error())
		}
	}
}

// savedRemote is the remote run takes without --remote: the clone record's,
// then origin.
func savedRemote(ctx context.Context, cfgPath, repo string) (string, error) {
	saved, err := relayconf.ReadSaved(cfgPath, "")
	if err != nil || len(saved.Clones) == 0 || repo == "" {
		return "origin", nil
	}
	common, err := commonDir(ctx, repo)
	if err != nil {
		return "", err
	}
	id, err := state.NewReader(common, "").CloneID()
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if r := saved.Clones[id].Remote; r != "" {
		return r, nil
	}
	return "origin", nil
}

// absolute is repo as the service's system reads it: ".." after a link is not
// cleaned away. One that cannot be resolved stays as written.
func absolute(repo string) string {
	if r, err := install.Abs(repo); err == nil {
		return r
	}
	return repo
}

// GitDir is the git folder of a repo that a service names; "" with no error
// means that there is none there.
func GitDir(ctx context.Context, repo string) (string, error) {
	if _, err := os.Stat(repo); errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	dir, err := commonDir(ctx, repo)
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		// git 2.56 words a linked worktree whose main clone is gone differently.
		msg := string(ee.Stderr)
		if strings.Contains(msg, "not a git repository") || strings.Contains(msg, "gitfile does not point to a valid repository") {
			return "", nil
		}
		return "", fmt.Errorf("git: %v: %s", err, strings.TrimSpace(msg))
	}
	return dir, err
}

// commonDir is the git folder of repo, as the service sees it: it runs without
// the caller's GIT_ variables, which may point git at another repository.
func commonDir(ctx context.Context, repo string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "-C", repo, "rev-parse", "--path-format=absolute", "--git-common-dir")
	cmd.Env = append(slices.DeleteFunc(os.Environ(), func(v string) bool { return strings.HasPrefix(v, "GIT_") }), "LC_ALL=C")
	cmd.WaitDelay = time.Second // a child may hold the output after the kill
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

// readConfig picks out of the config file what relayconf.Load does not tell.
func readConfig(cfgPath string) (f struct {
	Server    string  `json:"server"`
	StoreFile *string `json:"storeFile"`
}) {
	if data, err := readRegular(cfgPath); err == nil {
		// Load reports a damaged file.
		_ = json.Unmarshal(data, &f)
	}
	return f
}

// configDir is the folder of goos's default config.json.
func configDir(goos string, env install.Env) string {
	if goos == "linux" {
		if x := env.Getenv("XDG_CONFIG_HOME"); filepath.IsAbs(x) {
			return filepath.Join(x, "rig-relay")
		}
		return filepath.Join(env.Getenv("HOME"), ".config", "rig-relay")
	}
	return filepath.Join(env.Getenv("HOME"), "Library", "Application Support", "rig-relay")
}

// canonical resolves the symlinks of the longest existing part of p.
func canonical(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	parent := filepath.Dir(p)
	if parent == p {
		return p
	}
	return filepath.Join(canonical(parent), filepath.Base(p))
}

// canonicalStore makes two spellings of one store compare equal.
func canonicalStore(st machine.Store) machine.Store {
	if st.Kind != "file" {
		return machine.Store{Kind: st.Kind}
	}
	return machine.Store{Kind: st.Kind, File: canonical(st.File)}
}

// readRegular reads a regular file, following symlinks. Anything else, such as
// a pipe that would block, is an error.
func readRegular(path string) ([]byte, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() || st.Size() > maxFile {
		return nil, errors.New("not a regular file of a readable size")
	}
	return readFile(path)
}
