// Command rig-relay forwards one clone's rig events to a rig-hq server.
package main

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/AindriuB/rig-hq/internal/relay"
	"github.com/AindriuB/rig-hq/internal/relay/client"
	"github.com/AindriuB/rig-hq/internal/relay/install"
	"github.com/AindriuB/rig-hq/internal/relay/login"
	"github.com/AindriuB/rig-hq/internal/relay/machine"
	"github.com/AindriuB/rig-hq/internal/relay/multi"
	"github.com/AindriuB/rig-hq/internal/relay/oidcdev"
	"github.com/AindriuB/rig-hq/internal/relay/relayconf"
	"github.com/AindriuB/rig-hq/internal/relay/secret"
	"github.com/AindriuB/rig-hq/internal/relay/source"
	"github.com/AindriuB/rig-hq/internal/relay/state"
)

var version = "dev"

const usage = `usage: rig-relay <command>

commands:
  run [--workflow-checks] [--review-heads] [--repo DIR] [--server URL] [--rig PATH] [--interval D] [--once] [--from-start]
      [--credential ACCOUNT] [--remote NAME] [--config FILE] [--store keychain|file] [--store-file PATH]
                         forward this clone's rig events to rig-hq
  serve [--rig PATH] [--interval D] [--config FILE]
                         forward every repo the allow rules cover, each to its server
  new-id [--repo DIR] [--config FILE]
                         give a moved or copied clone, which serve holds, a relay id of its own
  login [--server URL] (--token | --device --issuer URL --client-id ID [--scope S]...)
      [--config FILE] [--store keychain|file] [--store-file PATH]
                         store a credential; --token reads one line from stdin
  logout [--server URL] [--config FILE] [--store keychain|file] [--store-file PATH]
                         delete the stored credential
  install [--repo DIR] [--scan DIR] [--invite INVITE|-] [--remote NAME] [--team T] [--from-start] [--review-heads] [--json]
      [--interval D] [--rig PATH] [--server URL] [--config FILE] [--store keychain|file] [--store-file PATH]
                         set up the one service for this machine (a systemd user unit on Linux, a
                         LaunchAgent on macOS) and add the repo: sign in, allow it, register it with a team, sync it.
                         With no --repo, --invite, --remote, --team or --from-start it adds no repo.
                         --invite - reads the invite from stdin, as does RIGHQ_RELAY_INVITE=-. --scan
                         finds the repos under DIR that use rig. --interval is for all repos;
                         D is a duration such as 30s or 5m
  status [--repo DIR] [--rig PATH] [--json] [--server URL]
      [--config FILE] [--store keychain|file] [--store-file PATH]
                         show every repo; with --repo, where that one stands: exit 0 ready,
                         3 approval required, 4 sign-in required, 5 sync failed, 6 not visible,
                         7 not installed
  uninstall [--repo DIR] [--server URL] [--config FILE] [--store keychain|file] [--store-file PATH]
                         with --repo: turn that repo off and revoke its service token; the service,
                         the checkpoint and the developer credential stay. Without: remove the service
  allow PATTERN --server URL --team T [--remove] [--config FILE]
                         let repos that match PATTERN (host/owner/name, host/name or host/owner/*)
                         be sent to URL
  deny PATTERN [--remove] [--config FILE]
                         never send repos that match PATTERN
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
	case "serve":
		return serveCmd(ctx, args[1:], getenv, stderr)
	case "new-id":
		return newIDCmd(ctx, args[1:], stdout, stderr)
	case "login":
		return loginCmd(ctx, args[1:], getenv, stdin, stderr)
	case "logout":
		return logoutCmd(ctx, args[1:], getenv, stdout, stderr)
	case "install":
		return installCmd(ctx, args[1:], getenv, stdin, stdout, stderr)
	case "status":
		return statusCmd(ctx, args[1:], getenv, stdout, stderr)
	case "uninstall":
		return uninstallCmd(ctx, args[1:], getenv, stdout, stderr)
	case "allow":
		return ruleCmd(machine.ActionAllow, args[1:], stderr)
	case "deny":
		return ruleCmd(machine.ActionDeny, args[1:], stderr)
	default:
		fmt.Fprintf(stderr, "rig-relay: unknown command\n\n%s", usage)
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
	cfgPath, err := configPath(c)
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

// The stored credential, shared with the service: see the login package.
type (
	credential  = login.Credential
	staticToken = login.Static
)

var errUnreadableCredential = login.ErrUnreadable

func readCredential(ctx context.Context, st secret.Store, account string) (credential, error) {
	return login.Read(ctx, st, account)
}

// Waits of the relay, which tests shorten; 0 keeps the default.
var (
	refusedWait, warnWait, workflowCheckEvery time.Duration
	// scanIdleLimit is how long a scan may print nothing.
	scanIdleLimit time.Duration
	// tuneLoop lets a test replace the loop's clock and waits.
	tuneLoop func(*relay.Loop)
	// onboardLockWait is how long install and status wait for the renewal lock.
	onboardLockWait = 30 * time.Second
)

// limitLockWait keeps install and status from waiting on a stuck holder.
func limitLockWait(tokens client.TokenSource) {
	if s, ok := tokens.(*oidcdev.Source); ok {
		s.LockWait = onboardLockWait
	}
}

// tokenSource is login.TokenSource with the relay's waits.
func tokenSource(st secret.Store, account string, cred credential, log *slog.Logger) (client.TokenSource, func(context.Context) error, error) {
	return login.TokenSource(st, account, cred, login.Options{Log: log, RefusedWait: refusedWait, WarnAfter: warnWait})
}

func runCmd(ctx context.Context, args []string, getenv func(string) string, stderr io.Writer) int {
	fs := newFlags("run", stderr)
	var c common
	c.register(fs)
	repo := fs.String("repo", ".", "the clone to relay")
	rigBin := fs.String("rig", "", "path to the rig binary")
	interval := fs.String("interval", "", "time between scans")
	environment := fs.String("environment", "", "label for this machine (default: short hostname)")
	credAccount := fs.String("credential", "", "credential account to read (default: the server URL)")
	remote := fs.String("remote", "", "git remote for the repo key (default: the clone's saved remote, then origin)")
	watchWorkflow := fs.Bool("workflow-checks", false, "report workflow actions and failed gates from rig next")
	watchHeads := fs.Bool("review-heads", false, "report local branch tips for review requests")
	once := fs.Bool("once", false, "exit after one committed cycle")
	fromStart := fs.Bool("from-start", false, "forget the cursor and send the whole feed")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintln(stderr, "rig-relay: run: unexpected argument")
		return 2
	}
	absRepo, err := install.Abs(*repo)
	if err != nil {
		fmt.Fprintf(stderr, "rig-relay: %v\n", err)
		return 1
	}
	stated := c.server != "" || getenv("RIGHQ_RELAY_SERVER") != ""
	if !loginServer(&c, getenv, stderr) {
		return 2
	}
	// A server taken from machine.json brings its deny rules and off records.
	ruled := ""
	if !stated && c.server != "" {
		if ruled, err = machinePath(c); err != nil {
			fmt.Fprintf(stderr, "rig-relay: %v\n", err)
			return 1
		}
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

	account := *credAccount
	if account == "" {
		account = cfg.Server
	}
	st, err := openStore(cfg)
	if err != nil {
		return fail("%v", err)
	}
	cfgPath, _ := configPath(c)
	stored := machine.Store{Kind: cfg.Store}
	if cfg.Store == "file" {
		stored.File = cfg.StoreFile
	}
	signIn := "sign in with --token or --device: rig-relay login --server " + shellQuote(cfg.Server) + multi.StoreFlags(cfgPath, stored) + multi.ConfigFlag(cfgPath)
	cred, err := readCredential(ctx, st, account)
	switch {
	case errors.Is(err, secret.ErrNotFound):
		return fail("not logged in to %s; %s", account, signIn)
	case errors.Is(err, errUnreadableCredential):
		return fail("stored credential for %s is unreadable; %s", account, signIn)
	case err != nil:
		return fail("read credential: %v", err)
	}
	tokens, flush, err := tokenSource(st, account, cred, log)
	if err != nil {
		return fail("stored credential for %s has unknown kind; %s", account, signIn)
	}
	return runRelay(ctx, relayRun{
		cfg: cfg, cfgPath: cfgPath, repo: absRepo, remote: *remote, tokens: tokens, flush: flush, ruled: ruled,
		watchWorkflow: *watchWorkflow, watchHeads: *watchHeads, once: *once, fromStart: *fromStart, log: log, stderr: stderr,
	})
}

// relayRun is one pass of the relay loop for a clone: what run does after it
// has a credential, and what install's foreground sync reuses.
type relayRun struct {
	watchWorkflow bool
	watchHeads    bool
	cfg           relayconf.Config
	cfgPath       string
	repo          string
	remote        string // "" means the clone record's remote, then origin
	tokens        client.TokenSource
	flush         func(context.Context) error
	once          bool
	fromStart     bool
	failFast      bool // give up at the first retry instead of backing off
	log           *slog.Logger
	stderr        io.Writer
	// locked says the caller holds the clone's lock. gate is asked before each
	// request; nil sends as asked.
	locked bool
	gate   func(context.Context) (string, error)
	ruled  string // machine.json, whose deny rules and off records then hold
}

// runRelay holds the clone's lock and runs the loop; it returns run's exit code.
func runRelay(ctx context.Context, p relayRun) int {
	cfg, log := p.cfg, p.log
	fail := func(format string, a ...any) int {
		fmt.Fprintf(p.stderr, "rig-relay: "+format+"\n", a...)
		return 1
	}
	runner := source.Runner{Bin: cfg.Rig, Repo: p.repo, Stderr: p.stderr, IdleLimit: scanIdleLimit}
	common, err := runner.CommonDir(ctx)
	if err != nil {
		return fail("%v", err)
	}
	dir, err := state.Open(common, cfg.Server)
	if err != nil {
		return fail("%v", err)
	}
	if !p.locked {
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
	}
	cloneID, err := dir.CloneID()
	if err != nil {
		return fail("%v", err)
	}
	runner.Remote = p.remote
	// The remote install recorded for this server, else one an older relay saved.
	var unread error // why machine.json could not say
	if runner.Remote == "" && p.cfgPath != "" {
		f, err := machine.Load(filepath.Join(filepath.Dir(p.cfgPath), "machine.json"))
		if err != nil {
			unread = err
		} else {
			rec, _ := recordOf(f, common, cfg.Server)
			runner.Remote = rec.Remote
		}
	}
	if runner.Remote == "" && p.cfgPath != "" {
		if s, err := relayconf.ReadSaved(p.cfgPath, ""); err == nil {
			runner.Remote = s.Clones[cloneID].Remote
		}
	}
	// It may hold the chosen remote, which never falls back to another.
	if runner.Remote == "" && unread != nil {
		return fail("the remote chosen for this repo cannot be read: %v; repair the file or give --remote", unread)
	}
	repoKey, err := runner.RepoKey(ctx)
	if err != nil {
		return fail("%v", err)
	}
	if p.ruled != "" {
		p.gate = ruledGate(p.ruled, p.cfgPath, cfg.Server, common, runner)
	}
	retried := false
	loop, err := multi.NewLoop(ctx, multi.LoopSpec{
		Runner: runner, CommonDir: common, State: dir, CloneID: cloneID, RepoKey: repoKey, Server: cfg.Server,
		Tokens: p.tokens, Gate: p.gate, Environment: cfg.Environment, MaxEvents: cfg.MaxEvents, MaxBytes: cfg.MaxBytes,
		Interval: cfg.Interval, CheckEvery: workflowCheckEvery, UserAgent: "rig-relay/" + version,
		Once: p.once, FromStart: p.fromStart, WorkflowChecks: p.watchWorkflow, ReviewHeads: p.watchHeads, Log: log,
	})
	if err != nil {
		return fail("%v", err)
	}
	if p.failFast {
		// A retry means the sync did not finish; the loop would report a clean stop.
		loop.Wait = func(context.Context, time.Duration) error {
			retried = true
			return errors.New("sync not retried")
		}
	}
	if tuneLoop != nil {
		tuneLoop(loop)
	}
	code := loop.Run(ctx)
	if retried && code == 0 {
		code = 1
	}
	flushTokens(p.flush, log)
	return code
}

// ruledGate holds a repo that machine.json at path denies, or has turned off.
// A repo with no off record is not held for want of a rule: run sends what it
// is told to. It reads that file and this repo only.
func ruledGate(path, cfgPath, server, common string, runner source.Runner) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		f, err := machine.Load(path)
		if err != nil {
			return "", err
		}
		found, err := runner.Remotes(ctx)
		if err != nil {
			return "", err
		}
		if r, ok := recordOf(f, common, server); ok && !r.On {
			return "", errors.New(machine.Decision{Why: machine.TurnedOff}.Reason())
		}
		// Decide stops at an unusable remote before it reads the off records, so
		// one is left out: the off record of another server still holds.
		var remotes []machine.Remote
		for _, r := range machineRemotes(found) {
			if len(r.Keys) > 0 {
				r.Unusable = false
				remotes = append(remotes, r)
			}
		}
		d, err := f.Decide(common, server, remotes)
		if err != nil {
			return "", err
		}
		switch {
		case d.Why == machine.Denied:
			return "", errors.New(deniedReason(f, d, path))
		case !d.Allowed && f.Off(common):
			reason := cmp.Or(d.Reason(), "the repo was turned off")
			if c := machine.Commands(d.Key, server, f.RuleTeam(server, d.Key)); c != nil {
				reason = fmt.Sprintf("the repo was turned off, so it is not sent here without a rule for exactly %q: %s%s",
					d.Key, c[0], multi.ConfigFlag(cfgPath))
			}
			return "", errors.New(reason)
		}
		return runner.RepoKey(ctx)
	}
}

// flushTokens saves refreshed tokens with a fresh 5s context; a nil flush is a no-op.
func flushTokens(flush func(context.Context) error, log *slog.Logger) {
	if flush == nil {
		return
	}
	fctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := flush(fctx); err != nil {
		log.Error("could not save refreshed tokens; next start may need rig-relay login", "err", err)
	}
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
	if !loginServer(&c, getenv, stderr) {
		return 2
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
	stored := machine.Store{Kind: cfg.Store}
	if cfg.Store == "file" {
		stored.File = cfg.StoreFile
	}
	loginChanged(c, stderr, func(path string) error { return login.Record(path, cfg.Server, stored) })
	fmt.Fprintf(stderr, "rig-relay: logged in to %s\n", cfg.Server)
	return 0
}

// loginChanged tells the service that the store changed: it runs record, if
// any, on machine.json, then touches the login marker. A failure is only
// reported, since the store has already changed.
func loginChanged(c common, stderr io.Writer, record func(machinePath string) error) {
	warn := func(err error) {
		if err != nil {
			fmt.Fprintf(stderr, "rig-relay: the relay service was not told of the change: %v\n", err)
		}
	}
	path, err := machinePath(c)
	if err != nil {
		warn(err)
		return
	}
	if record != nil {
		warn(record(path))
	}
	warn(login.Touch(path))
}

func logoutCmd(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	fs := newFlags("logout", stderr)
	var c common
	c.register(fs)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintln(stderr, "rig-relay: logout: unexpected argument")
		return 2
	}
	if !loginServer(&c, getenv, stderr) {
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
	loginChanged(c, stderr, nil)
	fmt.Fprintf(stdout, "logged out of %s\n", cfg.Server)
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
