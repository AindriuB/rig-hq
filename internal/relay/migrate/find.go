package migrate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/AindriuB/rig-hq/internal/relay/install"
	"github.com/AindriuB/rig-hq/internal/relay/machine"
	"github.com/AindriuB/rig-hq/internal/relay/relayconf"
	"github.com/AindriuB/rig-hq/internal/relay/source"
	"github.com/AindriuB/rig-hq/internal/relay/state"
)

// maxFile bounds what is read of a service file or a wrapper script.
const maxFile = 1 << 20

// readFile is replaced by a test that records what is opened.
var readFile = os.ReadFile

// entry is one service file as its platform reader saw it.
type entry struct {
	file, name string
	// argvs holds each command that may run rig-relay; argv[0] is the program.
	argvs [][]string
	// hidden is set when systemd adds something that is not read.
	hidden      bool
	env         map[string]string
	wd          string // folder relative paths start from
	problems    []string
	timers      []string
	timerFiles  []string
	installable bool
	// names is set when the file names rig-relay where it cannot be followed, so
	// that it is returned even with no command to read.
	names     bool
	scheduled bool
}

// Find reads the services of goos ("darwin" or "linux"). chosen is the login
// store machine.json already holds for each server.
//
// Known limit: a script that is neither executable nor named like one is opened
// only straight after the name of a shell or interpreter. After options, "." or
// "source" it is not, so a relay that only it starts is not found.
func Find(ctx context.Context, goos string, env install.Env, chosen map[string]machine.Store) ([]Service, error) {
	var entries []entry
	var err error
	switch goos {
	case "darwin":
		entries, err = launchdEntries(env)
	case "linux":
		entries, err = systemdEntries(env)
	default:
		return nil, fmt.Errorf("there are no old services to read on %s", goos)
	}
	if err != nil {
		return nil, err
	}
	stores := map[string]machine.Store{}
	for server, st := range chosen {
		stores[server] = canonicalStore(st)
	}
	var out []Service
	for _, e := range entries {
		s, ok := describe(ctx, goos, env, e)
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
		out = append(out, s)
	}
	return out, nil
}

// describe turns an entry into a service; ok is false when it is not one.
func describe(ctx context.Context, goos string, env install.Env, e entry) (Service, bool) {
	s := Service{File: e.file, Name: e.name, Timers: e.timers, TimerFiles: e.timerFiles, installable: e.installable}
	var runs []invocation
	found, partial := false, e.hidden
	logins := loginFolders(goos, env, e.env)
	for _, argv := range e.argvs {
		r, ok := command(argv, e.wd, logins)
		runs, found = append(runs, r...), found || ok
		// A wrapper is read as text, not run, so it is never read in full.
		partial = partial || ok && (len(r) == 0 || r[0].wrapped)
	}
	if !found {
		if !e.names {
			return Service{}, false
		}
		s.Problems, s.Partial = []string{namesRig}, true
		return s, true
	}
	first := invocation{wrapped: true}
	if len(runs) > 0 {
		first = runs[0]
	}
	wrapped := first.wrapped
	f := parseArgs(first.args)
	if wrapped {
		s.Problems = append(s.Problems, "a wrapper script or shell is around the command")
	} else {
		s.Problems = append(s.Problems, f.problems...)
	}
	s.Problems = append(s.Problems, e.problems...)
	for name := range e.env {
		if strings.HasPrefix(name, "RIGHQ_RELAY_") {
			s.Problems = append(s.Problems, "it sets the variable "+name)
		}
	}
	slices.Sort(s.Problems)

	s.ReviewHeads, s.WorkflowChecks = f.set["review-heads"], f.set["workflow-checks"]
	if f.set["from-start"] {
		s.NotKept = append(s.NotKept, "--from-start")
	}
	if f.value["interval"] != "" {
		s.NotKept = append(s.NotKept, "--interval")
	}
	if f.set["once"] {
		s.NotKept = append(s.NotKept, "--once")
	}
	if len(e.timers) > 0 || e.scheduled {
		s.NotKept = append(s.NotKept, "timer mode")
	}

	lost := readPair(ctx, goos, env, e, first, f, &s)
	// The other runs are read only for their pairs.
	pairs := []Pair{}
	if len(runs) > 0 {
		pairs, partial = append(pairs, Pair{s.Repo, s.Server}), partial || lost
		for _, r := range runs[1:] {
			var o Service
			lost := readPair(ctx, goos, env, e, r, parseArgs(r.args), &o)
			pairs, partial = append(pairs, Pair{o.Repo, o.Server}), partial || lost
		}
	}
	for _, p := range pairs {
		partial = partial || p.Repo == "" || p.Server == ""
		if p != (Pair{}) && !slices.Contains(s.Pairs, p) {
			s.Pairs = append(s.Pairs, p)
		}
	}
	s.Partial = partial
	return s, true
}

// unreadMark ends a word systemd would change in a way that is not worked out.
// No real argument holds it.
const unreadMark = "\x00"

// readPair fills s from one run. lost means a word of it stands for something
// that is not known, so a value it does not give may be in there. A wrapped run
// gives only what is written out, and no file that it names is opened.
func readPair(ctx context.Context, goos string, env install.Env, e entry, r invocation, f flags, s *Service) (lost bool) {
	if r.wrapped {
		if repo := plain(f.value["repo"]); filepath.IsAbs(repo) {
			s.Repo = filepath.Clean(repo)
		}
		s.Server, _ = relayconf.NormaliseServer(plain(f.value["server"]))
		return true
	}
	unread := func(w string) bool { return strings.Contains(w, unreadMark) }
	lost = slices.ContainsFunc(r.args, unread)
	noRepo, noServer := unread(f.value["repo"]), unread(f.value["server"]) || lost && f.value["server"] == ""
	for k, v := range f.value {
		f.value[k] = strings.ReplaceAll(v, unreadMark, "")
	}
	// run takes "." without --repo, which is no more absolute than none.
	repo := f.value["repo"]
	if filepath.IsAbs(repo) {
		s.Repo = filepath.Clean(repo)
	} else {
		s.Problems = append(s.Problems, "--repo is not an absolute path")
	}
	resolve(ctx, goos, env, e, f, s)
	if noRepo {
		s.Repo = ""
	}
	if noServer {
		s.Server = ""
	}
	return lost
}

// resolve fills in what `rig-relay run` would take from its flags, its
// variables and its config file.
func resolve(ctx context.Context, goos string, env install.Env, e entry, f flags, s *Service) {
	getenv := func(k string) string { return e.env[k] }
	abs := func(p string) string {
		if p == "" || filepath.IsAbs(p) {
			return p
		}
		return filepath.Join(e.wd, p)
	}
	dir := configDir(goos, env, e.env)
	cfgPath := abs(f.value["config"])
	if cfgPath == "" && dir != "" {
		cfgPath = filepath.Join(dir, "config.json")
	}
	if cfgPath == "" {
		s.Problems = append(s.Problems, "no config folder can be worked out")
		return
	}
	cfgPath = canonical(cfgPath)

	o := relayconf.Overrides{
		Server: f.value["server"], Rig: f.value["rig"], Interval: f.value["interval"],
		Store: f.value["store"], StoreFile: abs(f.value["store-file"]), Environment: f.value["environment"],
	}
	// Load's default credential file is that of this process, not of the service.
	file := readConfig(cfgPath)
	if o.StoreFile == "" && getenv("RIGHQ_RELAY_STORE_FILE") == "" && file.StoreFile == nil && dir != "" {
		o.StoreFile = filepath.Join(dir, "credentials.json")
	}
	cfg, err := relayconf.Load(cfgPath, o, getenv, "")
	if err != nil {
		// A service already left alone needs no second reason.
		if s.Understood() {
			s.Problems = append(s.Problems, "its settings cannot be read: "+err.Error())
		}
		// The new service must be kept off the pair, so still give the server.
		for _, raw := range []string{o.Server, getenv("RIGHQ_RELAY_SERVER"), file.Server} {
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
	common, err := source.Runner{Repo: repo}.CommonDir(ctx)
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

// configDir is the folder of goos's default config.json for a service whose own
// variables are own.
func configDir(goos string, env install.Env, own map[string]string) string {
	get := func(k string) string {
		if v, ok := own[k]; ok {
			return v
		}
		return env.Getenv(k)
	}
	if goos == "linux" {
		if x := get("XDG_CONFIG_HOME"); filepath.IsAbs(x) {
			return filepath.Join(x, "rig-relay")
		}
	}
	h := get("HOME")
	if !filepath.IsAbs(h) {
		return ""
	}
	if goos == "darwin" {
		return filepath.Join(h, "Library", "Application Support", "rig-relay")
	}
	return filepath.Join(h, ".config", "rig-relay")
}

// loginFolders is where rig-relay keeps logins and keys, for a service whose
// own variables are own and for this process. No script is opened in them.
func loginFolders(goos string, env install.Env, own map[string]string) (out []string) {
	// The Linux keychain's lock ignores XDG_CONFIG_HOME.
	noXDG := maps.Clone(own)
	if noXDG == nil {
		noXDG = map[string]string{}
	}
	noXDG["XDG_CONFIG_HOME"] = ""
	out = []string{configDir(goos, env, own), configDir(goos, env, noXDG)}
	if p, err := relayconf.DefaultPath(); err == nil {
		out = append(out, filepath.Dir(p))
	}
	return out
}

// byVariable says that argv may leave what it runs to a variable, and that one
// of the service's variables names rig-relay.
func (e *entry) byVariable(argv []string) bool {
	if len(argv) == 0 || filepath.Base(argv[0]) == binary ||
		!slices.ContainsFunc(argv, func(w string) bool { return strings.Contains(w, "$") }) {
		return false
	}
	for _, v := range e.env {
		if strings.Contains(v, binary) {
			return true
		}
	}
	return false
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
