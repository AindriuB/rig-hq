// Command rig-relay forwards one clone's rig events to a rig-hq server.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/AindriuB/rig-hq/internal/relay"
	"github.com/AindriuB/rig-hq/internal/relay/client"
	"github.com/AindriuB/rig-hq/internal/relay/install"
	"github.com/AindriuB/rig-hq/internal/relay/oidcdev"
	"github.com/AindriuB/rig-hq/internal/relay/relayconf"
	"github.com/AindriuB/rig-hq/internal/relay/secret"
	"github.com/AindriuB/rig-hq/internal/relay/source"
	"github.com/AindriuB/rig-hq/internal/relay/state"
)

var version = "dev"

const usage = `usage: rig-relay <command>

commands:
  run [--repo DIR] [--server URL] [--rig PATH] [--interval D] [--once] [--from-start]
      [--config FILE] [--store keychain|file] [--store-file PATH]
                         forward this clone's rig events to rig-hq
  login [--server URL] (--token | --device --issuer URL --client-id ID [--scope S]...)
      [--config FILE] [--store keychain|file] [--store-file PATH]
                         store a credential; --token reads one line from stdin
  logout [--server URL] [--config FILE] [--store keychain|file] [--store-file PATH]
                         delete the stored credential
  install --repo DIR [--interval D | --timer D] [--rig PATH] [--server URL]
      [--config FILE] [--store keychain|file] [--store-file PATH]
                         keep the relay running for DIR as a service (systemd user unit on Linux, LaunchAgent on macOS)
                         D is a duration such as 30s or 5m; --timer D (at least 1m) runs one
                         scan every D instead of a loop and cannot be combined with --interval
  uninstall --repo DIR   remove that service; credentials and cursors stay
  version                print the version
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	code := run(ctx, os.Args[1:], os.Getenv, os.Stdin, os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, getenv func(string) string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	switch args[0] {
	case "version":
		fmt.Fprintf(stdout, "rig-relay %s\n", version)
		return 0
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usage)
		return 0
	case "run":
		return runCmd(ctx, args[1:], getenv, stderr)
	case "login":
		return loginCmd(ctx, args[1:], getenv, stdin, stderr)
	case "logout":
		return logoutCmd(ctx, args[1:], getenv, stdout, stderr)
	case "install":
		return installCmd(ctx, args[1:], getenv, stdout, stderr)
	case "uninstall":
		return uninstallCmd(ctx, args[1:], getenv, stdout, stderr)
	default:
		fmt.Fprintf(stderr, "rig-relay: unknown command %q\n\n%s", args[0], usage)
		return 2
	}
}

// common holds the flags every command shares.
type common struct {
	server, config, store, storeFile string
}

func (c *common) register(fs *flag.FlagSet) {
	fs.StringVar(&c.server, "server", "", "rig-hq server URL")
	fs.StringVar(&c.config, "config", "", "config file")
	fs.StringVar(&c.store, "store", "", "credential store: keychain or file")
	fs.StringVar(&c.storeFile, "store-file", "", "credential file for --store file")
}

func newFlags(name string, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet("rig-relay "+name, flag.ContinueOnError)
	fs.SetOutput(&prefixOnce{w: stderr})
	return fs
}

// prefixOnce writes "rig-relay: " before the flag package's first output, so a
// flag error reads like every other usage error.
type prefixOnce struct {
	w    io.Writer
	done bool
}

func (p *prefixOnce) Write(b []byte) (int, error) {
	if !p.done {
		p.done = true
		if _, err := io.WriteString(p.w, "rig-relay: "); err != nil {
			return 0, err
		}
	}
	return p.w.Write(b)
}

// loadConf resolves settings; a missing server is a usage error (2).
//
// Every config and store path is canonicalised once (see canonicalPath) and
// only that path reaches relayconf.Load and the store, so the directory checked
// is the directory used. The check-then-write gap is accepted: the threat is an
// accidental commit of a credential (docs/design.md:38), not a racing attacker.
func loadConf(c common, o relayconf.Overrides, getenv func(string) string, stderr io.Writer) (relayconf.Config, int) {
	refuse := func(err error) (relayconf.Config, int) {
		fmt.Fprintf(stderr, "rig-relay: %v\n", err)
		return relayconf.Config{}, 2
	}
	cfgPath := c.config
	if cfgPath == "" {
		if d, err := relayconf.DefaultPath(); err == nil {
			cfgPath = d
		}
	}
	cfgPath, err := canonicalPath(cfgPath)
	if err != nil {
		return refuse(err)
	}
	o.Server, o.Store = c.server, c.store
	if o.StoreFile, err = canonicalPath(c.storeFile); err != nil {
		return refuse(err)
	}
	cfg, err := relayconf.Load(cfgPath, o, getenv, "")
	if err != nil {
		fmt.Fprintf(stderr, "rig-relay: %v\n", err)
		if errors.Is(err, relayconf.ErrServerNotSet) || errors.Is(err, relayconf.ErrBadEnvironment) {
			return cfg, 2
		}
		return cfg, 1
	}
	if cfg.Store == "file" {
		// Env or config may have set the store file; hand on the canonical path.
		if cfg.StoreFile, err = canonicalPath(cfg.StoreFile); err != nil {
			return refuse(err)
		}
	}
	return cfg, 0
}

// canonicalPath returns the path to read or write for p, computed by kernel
// rules, and refuses it when any directory involved is inside a git working
// tree (a .git entry of either kind at any level up to /). A relative p is
// joined to the physical cwd as a string, never Abs'd or Cleaned first, so
// "link/.." means the parent of link's target. The longest existing prefix is
// resolved; the missing tail must not contain "..". A symlink at the full path
// is followed (writes go through to its target) and both the named path's
// directory and the target's directory are checked. An empty p is accepted.
func canonicalPath(p string) (string, error) {
	if p == "" {
		return "", nil
	}
	cur, err := resolvePath(p)
	if err != nil {
		return "", err
	}
	dirs := []string{filepath.Dir(cur)}
	for hops := 0; ; hops++ {
		fi, err := os.Lstat(cur)
		if err != nil || fi.Mode()&os.ModeSymlink == 0 {
			break
		}
		if hops >= 40 {
			return "", fmt.Errorf("%s: too many levels of symbolic links", p)
		}
		t, err := os.Readlink(cur)
		if err != nil {
			return "", err
		}
		if !filepath.IsAbs(t) {
			t = filepath.Dir(cur) + "/" + t
		}
		if cur, err = resolvePath(t); err != nil {
			return "", fmt.Errorf("%s: %w", p, err)
		}
		dirs = append(dirs, filepath.Dir(cur))
	}
	for _, dir := range dirs {
		for d := dir; ; d = filepath.Dir(d) {
			if _, err := os.Lstat(filepath.Join(d, ".git")); err == nil {
				return "", fmt.Errorf("%s is inside a git working tree (%s); keep config and credentials outside any repository", p, d)
			}
			if d == filepath.Dir(d) {
				break
			}
		}
	}
	return cur, nil
}

// resolvePath makes p absolute against the physical cwd by string join and
// resolves its longest existing raw-component prefix.
func resolvePath(p string) (string, error) {
	full := p
	if !filepath.IsAbs(p) {
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		if wd, err = filepath.EvalSymlinks(wd); err != nil {
			return "", err
		}
		full = wd + "/" + p
	}
	comps := strings.Split(full, "/")
	// The final component is not followed here: canonicalPath handles a symlink
	// there itself, so it can check both directories.
	k, resolved := len(comps), ""
	if last := comps[k-1]; last != "" && last != "." && last != ".." {
		k--
	}
	for ; k >= 1; k-- {
		prefix := strings.Join(comps[:k], "/")
		if prefix == "" {
			prefix = "/"
		}
		if r, err := filepath.EvalSymlinks(prefix); err == nil {
			resolved = r
			break
		}
	}
	if k < 1 {
		return "", fmt.Errorf("%s: cannot resolve", p)
	}
	for _, c := range comps[k:] {
		switch c {
		case "", ".":
		case "..":
			return "", fmt.Errorf("%s: \"..\" after a path component that does not exist", p)
		default:
			resolved = filepath.Join(resolved, c)
		}
	}
	return resolved, nil
}

func openStore(cfg relayconf.Config) (secret.Store, error) {
	if cfg.Store == "file" {
		return secret.File(cfg.StoreFile), nil
	}
	return secret.Keychain()
}

// credential is the JSON stored under account = normalised server URL.
type credential struct {
	Kind     string    `json:"kind"`
	Token    string    `json:"token,omitempty"`
	Issuer   string    `json:"issuer,omitempty"`
	ClientID string    `json:"clientId,omitempty"`
	Scopes   []string  `json:"scopes,omitempty"`
	Access   string    `json:"access,omitempty"`
	Refresh  string    `json:"refresh,omitempty"`
	Expiry   time.Time `json:"expiry,omitzero"`
}

type staticToken string

func (s staticToken) Token(context.Context) (string, error) { return string(s), nil }

func runCmd(ctx context.Context, args []string, getenv func(string) string, stderr io.Writer) int {
	fs := newFlags("run", stderr)
	var c common
	c.register(fs)
	repo := fs.String("repo", ".", "the clone to relay")
	rigBin := fs.String("rig", "", "path to the rig binary")
	interval := fs.String("interval", "", "time between scans")
	environment := fs.String("environment", "", "label for this machine (default: short hostname)")
	once := fs.Bool("once", false, "exit after one committed cycle")
	fromStart := fs.Bool("from-start", false, "forget the cursor and send the whole feed")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "rig-relay: run: unexpected argument %q\n", fs.Arg(0))
		return 2
	}
	absRepo, err := filepath.Abs(*repo)
	if err != nil {
		fmt.Fprintf(stderr, "rig-relay: %v\n", err)
		return 1
	}
	cfg, code := loadConf(c, relayconf.Overrides{Rig: *rigBin, Interval: *interval, Environment: *environment}, getenv, stderr)
	if code != 0 {
		return code
	}
	log := slog.New(slog.NewTextHandler(stderr, nil))
	if cfg.Environment == "" {
		log.Info("environment", "environment_source", cfg.EnvironmentSource)
	} else {
		log.Info("environment", "environment", cfg.Environment, "environment_source", cfg.EnvironmentSource)
	}
	fail := func(format string, a ...any) int {
		fmt.Fprintf(stderr, "rig-relay: "+format+"\n", a...)
		return 1
	}

	st, err := openStore(cfg)
	if err != nil {
		return fail("%v", err)
	}
	raw, err := st.Get(ctx, cfg.Server)
	if errors.Is(err, secret.ErrNotFound) {
		return fail("not logged in to %s; run rig-relay login", cfg.Server)
	}
	if err != nil {
		return fail("read credential: %v", err)
	}
	var cred credential
	if json.Unmarshal([]byte(raw), &cred) != nil {
		return fail("stored credential for %s is unreadable; run rig-relay login", cfg.Server)
	}
	var tokens client.TokenSource
	var flush func(context.Context) error
	switch cred.Kind {
	case "bearer":
		tokens = staticToken(cred.Token)
	case "oidc":
		src := oidcdev.NewSource(
			oidcdev.Config{Issuer: cred.Issuer, ClientID: cred.ClientID, Scopes: cred.Scopes},
			oidcdev.Tokens{Access: cred.Access, Refresh: cred.Refresh, Expiry: cred.Expiry},
			func(ctx context.Context, t oidcdev.Tokens) error {
				n := cred
				n.Access, n.Refresh, n.Expiry = t.Access, t.Refresh, t.Expiry
				b, err := json.Marshal(n)
				if err != nil {
					return err
				}
				return st.Set(ctx, cfg.Server, string(b))
			})
		src.Log = log
		tokens, flush = src, src.Flush
	default:
		return fail("stored credential for %s has unknown kind; run rig-relay login", cfg.Server)
	}

	runner := source.Runner{Bin: cfg.Rig, Repo: absRepo, Stderr: stderr}
	common, err := runner.CommonDir(ctx)
	if err != nil {
		return fail("%v", err)
	}
	dir, err := state.Open(common, cfg.Server)
	if err != nil {
		return fail("%v", err)
	}
	unlock, err := dir.Lock()
	if errors.Is(err, state.ErrLocked) {
		return fail("another relay is running for this clone")
	}
	if err != nil {
		return fail("lock: %v", err)
	}
	// The lock is the open file the closure holds: if nothing references the
	// closure the file is finalised and the lock silently released. Keep it
	// reachable for the whole run.
	defer func() {
		if err := unlock(); err != nil {
			log.Error("release lock", "err", err)
		}
	}()
	cloneID, err := dir.CloneID()
	if err != nil {
		return fail("%v", err)
	}
	repoKey, err := runner.RepoKey(ctx)
	if err != nil {
		return fail("%v", err)
	}
	wfName, wfVersion, wfDef, wfReason, err := runner.Workflow(ctx)
	if err != nil {
		return fail("%v", err)
	}
	if wfDef != nil {
		log.Info("workflow", "workflow", wfName, "version", wfVersion, "definition", "sent")
	} else {
		log.Info("workflow", "workflow", wfName, "version", wfVersion, "definition", "none", "reason", wfReason)
	}

	loop := &relay.Loop{
		State:   dir,
		Scanner: runner,
		Poster: &client.Client{
			BaseURL:   cfg.Server,
			HTTP:      &http.Client{Timeout: 2 * time.Minute},
			Tokens:    tokens,
			UserAgent: "rig-relay/" + version,
		},
		Source:    client.Source{Repo: repoKey, Clone: cloneID, WorkflowName: wfName, WorkflowVersion: wfVersion, Definition: wfDef, Environment: cfg.Environment},
		MaxEvents: cfg.MaxEvents,
		MaxBytes:  cfg.MaxBytes,
		Interval:  cfg.Interval,
		Once:      *once,
		FromStart: *fromStart,
		Log:       log,
	}
	code = loop.Run(ctx)
	if flush != nil {
		fctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := flush(fctx); err != nil {
			log.Error("could not save refreshed tokens; next start may need rig-relay login", "err", err)
		}
	}
	return code
}

type scopeList []string

func (s *scopeList) String() string     { return strings.Join(*s, " ") }
func (s *scopeList) Set(v string) error { *s = append(*s, v); return nil }

func loginCmd(ctx context.Context, args []string, getenv func(string) string, stdin io.Reader, stderr io.Writer) int {
	fs := newFlags("login", io.Discard)
	var c common
	c.register(fs)
	tok := fs.Bool("token", false, "read a token from stdin")
	device := fs.Bool("device", false, "log in with the OIDC device flow")
	issuer := fs.String("issuer", "", "OIDC issuer URL")
	clientID := fs.String("client-id", "", "OIDC client id")
	var scopes scopeList
	fs.Var(&scopes, "scope", "OIDC scope (repeatable)")
	if err := fs.Parse(args); err != nil {
		// The flag package would echo the offending value, which may be a token.
		fmt.Fprintln(stderr, "rig-relay: login: invalid arguments; a token is read from stdin (--token takes no value), never given as an argument")
		return 2
	}
	usageErr := func(msg string) int {
		fmt.Fprintf(stderr, "rig-relay: login: %s\n", msg)
		return 2
	}
	switch {
	case fs.NArg() > 0:
		return usageErr("unexpected argument; a token is read from stdin, never given as an argument")
	case *tok == *device:
		return usageErr("give exactly one of --token or --device")
	case *device && (*issuer == "" || *clientID == ""):
		return usageErr("--device needs --issuer and --client-id")
	}
	cfg, code := loadConf(c, relayconf.Overrides{}, getenv, stderr)
	if code != 0 {
		return code
	}
	var cred credential
	if *tok {
		line, err := bufio.NewReader(io.LimitReader(stdin, 1<<20)).ReadString('\n')
		if err != nil && err != io.EOF {
			fmt.Fprintf(stderr, "rig-relay: login: read token: %v\n", err)
			return 1
		}
		t := strings.TrimSpace(line)
		if t == "" {
			return usageErr("no token on stdin")
		}
		cred = credential{Kind: "bearer", Token: t}
	} else {
		t, err := oidcdev.Login(ctx, oidcdev.Config{Issuer: *issuer, ClientID: *clientID, Scopes: scopes},
			func(uri, code, complete string) {
				fmt.Fprintf(stderr, "Open %s and enter the code %s\n", uri, code)
				if complete != "" {
					fmt.Fprintf(stderr, "or open %s\n", complete)
				}
			})
		if err != nil {
			fmt.Fprintf(stderr, "rig-relay: login: %v\n", err)
			return 1
		}
		cred = credential{Kind: "oidc", Issuer: *issuer, ClientID: *clientID, Scopes: scopes,
			Access: t.Access, Refresh: t.Refresh, Expiry: t.Expiry}
	}
	st, err := openStore(cfg)
	if err == nil {
		var b []byte
		if b, err = json.Marshal(cred); err == nil {
			err = st.Set(ctx, cfg.Server, string(b))
		}
	}
	if err != nil {
		fmt.Fprintf(stderr, "rig-relay: login: store credential: %v\n", err)
		return 1
	}
	fmt.Fprintf(stderr, "rig-relay: logged in to %s\n", cfg.Server)
	return 0
}

func logoutCmd(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	fs := newFlags("logout", stderr)
	var c common
	c.register(fs)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "rig-relay: logout: unexpected argument %q\n", fs.Arg(0))
		return 2
	}
	cfg, code := loadConf(c, relayconf.Overrides{}, getenv, stderr)
	if code != 0 {
		return code
	}
	st, err := openStore(cfg)
	if err == nil {
		err = st.Delete(ctx, cfg.Server)
	}
	if err != nil {
		fmt.Fprintf(stderr, "rig-relay: logout: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "logged out of %s\n", cfg.Server)
	return 0
}

// installGOOS and lingerDir are variables so tests can stand in for another
// platform and keep the real /var/lib/systemd/linger out of the result.
var (
	installGOOS = runtime.GOOS
	lingerDir   = "/var/lib/systemd/linger"
)

func installCmd(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	fs := newFlags("install", stderr)
	var c common
	c.register(fs)
	repo := fs.String("repo", "", "the clone to relay")
	rigBin := fs.String("rig", "", "path to the rig binary")
	interval := fs.String("interval", "", "time between scans (loop mode)")
	environment := fs.String("environment", "", "label for this machine (default: short hostname)")
	timer := fs.String("timer", "", "run once every D with a timer instead of a loop")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	usageErr := func(format string, a ...any) int {
		fmt.Fprintf(stderr, "rig-relay: install: "+format+"\n", a...)
		return 2
	}
	fail := func(format string, a ...any) int {
		fmt.Fprintf(stderr, "rig-relay: "+format+"\n", a...)
		return 1
	}
	switch {
	case fs.NArg() > 0:
		return usageErr("unexpected argument %q", fs.Arg(0))
	case *repo == "":
		return usageErr("--repo is required")
	case *timer != "" && *interval != "":
		return usageErr("give --timer or --interval, not both")
	}
	var timerD time.Duration
	if *timer != "" {
		d, err := time.ParseDuration(*timer)
		if err != nil {
			return usageErr("--timer: %v", err)
		}
		if d < time.Minute {
			return usageErr("--timer must be at least 1m")
		}
		timerD = d
	}
	plat, err := install.For(installGOOS)
	if err != nil {
		return fail("%v", err)
	}
	absRepo, err := install.CanonicalRepo(*repo)
	if err != nil {
		return fail("install: --repo: %v", err)
	}
	cfg, code := loadConf(c, relayconf.Overrides{Rig: *rigBin, Interval: *interval, Environment: *environment}, getenv, stderr)
	if code != 0 {
		return code
	}
	if cfg.EnvironmentSource == "none" {
		fmt.Fprintln(stdout, "environment: none")
	} else {
		from := map[string]string{"flag": "flag", "env": "RIGHQ_RELAY_ENVIRONMENT", "config": "config", "hostname": "hostname"}[cfg.EnvironmentSource]
		fmt.Fprintf(stdout, "environment: %s (from %s)\n", cfg.Environment, from)
	}
	st, err := openStore(cfg)
	if err != nil {
		if cfg.Store != "file" {
			return fail("install: open credential store: %v; use --store file", err)
		}
		return fail("install: open credential store: %v", err)
	}
	if _, err := st.Get(ctx, cfg.Server); errors.Is(err, secret.ErrNotFound) {
		return fail("install: not logged in to %s; run rig-relay login first", cfg.Server)
	} else if err != nil {
		if cfg.Store != "file" {
			return fail("install: read credential for %s: %v; use --store file", cfg.Server, err)
		}
		return fail("install: read credential for %s: %v", cfg.Server, err)
	}
	// The unit carries the resolved configuration as explicit flags, so it never
	// depends on this shell's environment or XDG directories.
	var rigPath string
	if *rigBin != "" {
		rigPath, err = filepath.Abs(*rigBin)
		if err != nil {
			return fail("install: --rig: %v", err)
		}
	} else if rigPath, err = exec.LookPath(cfg.Rig); err != nil {
		return fail("rig not found in PATH; pass --rig")
	} else if rigPath, err = filepath.Abs(rigPath); err != nil {
		return fail("install: %v", err)
	}
	self, err := os.Executable()
	if err == nil {
		self, err = filepath.EvalSymlinks(self)
	}
	if err != nil {
		return fail("install: locate rig-relay: %v", err)
	}
	cfgPath := c.config
	if cfgPath == "" {
		if d, derr := relayconf.DefaultPath(); derr == nil {
			cfgPath = d
		}
	}
	if cfgPath, err = canonicalPath(cfgPath); err != nil {
		return fail("install: --config: %v", err)
	}
	spec := install.Spec{
		Repo: absRepo, RigRelay: self, Rig: rigPath, Path: getenv("PATH"),
		Timer: timerD, Server: cfg.Server, Config: cfgPath, Store: cfg.Store,
	}
	spec.Environment = pinnedEnvironment(cfg)
	if timerD == 0 {
		spec.Interval = cfg.Interval.String()
	}
	if cfg.Store == "file" {
		spec.StoreFile = cfg.StoreFile
	}
	env := install.Env{Getenv: getenv, Stdout: stdout, Stderr: stderr, LingerDir: lingerDir}
	if err := plat.Install(ctx, spec, env); err != nil {
		return fail("install: %v", err)
	}
	return 0
}

func uninstallCmd(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	fs := newFlags("uninstall", stderr)
	repo := fs.String("repo", "", "the clone to stop relaying")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "rig-relay: uninstall: unexpected argument %q\n", fs.Arg(0))
		return 2
	}
	if *repo == "" {
		fmt.Fprintln(stderr, "rig-relay: uninstall: --repo is required")
		return 2
	}
	plat, err := install.For(installGOOS)
	if err != nil {
		fmt.Fprintf(stderr, "rig-relay: %v\n", err)
		return 1
	}
	absRepo, err := install.AbsRepo(*repo)
	if err != nil {
		fmt.Fprintf(stderr, "rig-relay: uninstall: --repo: %v\n", err)
		return 1
	}
	env := install.Env{Getenv: getenv, Stdout: stdout, Stderr: stderr, LingerDir: lingerDir}
	if err := plat.Uninstall(ctx, absRepo, env); err != nil {
		fmt.Fprintf(stderr, "rig-relay: uninstall: %v\n", err)
		return 1
	}
	return 0
}

// pinnedEnvironment is the label install writes into the unit as --environment:
// only a flag or variable label, so a config-file label stays editable in place.
func pinnedEnvironment(cfg relayconf.Config) string {
	if cfg.EnvironmentSource == "flag" || cfg.EnvironmentSource == "env" {
		return cfg.Environment
	}
	return ""
}
