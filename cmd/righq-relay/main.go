// Command righq-relay forwards one clone's rig events to a righq server.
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
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/AindriuB/rig-hq/internal/relay"
	"github.com/AindriuB/rig-hq/internal/relay/client"
	"github.com/AindriuB/rig-hq/internal/relay/oidcdev"
	"github.com/AindriuB/rig-hq/internal/relay/relayconf"
	"github.com/AindriuB/rig-hq/internal/relay/secret"
	"github.com/AindriuB/rig-hq/internal/relay/source"
	"github.com/AindriuB/rig-hq/internal/relay/state"
)

var version = "dev"

const usage = `usage: righq-relay <command>

commands:
  run [--repo DIR] [--server URL] [--rig PATH] [--interval D] [--once] [--from-start]
      [--config FILE] [--store keychain|file] [--store-file PATH]
                         forward this clone's rig events to righq
  login [--server URL] (--token | --device --issuer URL --client-id ID [--scope S]...)
      [--config FILE] [--store keychain|file] [--store-file PATH]
                         store a credential; --token reads one line from stdin
  logout [--server URL] [--config FILE] [--store keychain|file] [--store-file PATH]
                         delete the stored credential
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
		fmt.Fprintf(stdout, "righq-relay %s\n", version)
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
	default:
		fmt.Fprintf(stderr, "righq-relay: unknown command %q\n\n%s", args[0], usage)
		return 2
	}
}

// common holds the flags every command shares.
type common struct {
	server, config, store, storeFile string
}

func (c *common) register(fs *flag.FlagSet) {
	fs.StringVar(&c.server, "server", "", "righq server URL")
	fs.StringVar(&c.config, "config", "", "config file")
	fs.StringVar(&c.store, "store", "", "credential store: keychain or file")
	fs.StringVar(&c.storeFile, "store-file", "", "credential file for --store file")
}

func newFlags(name string, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet("righq-relay "+name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	return fs
}

// loadConf resolves settings; a missing server is a usage error (2).
func loadConf(c common, o relayconf.Overrides, getenv func(string) string, stderr io.Writer) (relayconf.Config, int) {
	o.Server, o.Store, o.StoreFile = c.server, c.store, c.storeFile
	for _, p := range []string{c.config, c.storeFile} {
		if err := refuseInGitTree(p); err != nil {
			fmt.Fprintf(stderr, "righq-relay: %v\n", err)
			return relayconf.Config{}, 2
		}
	}
	cfg, err := relayconf.Load(c.config, o, getenv, "")
	if err != nil {
		fmt.Fprintf(stderr, "righq-relay: %v\n", err)
		if strings.HasPrefix(err.Error(), "server: not set") {
			return cfg, 2
		}
		return cfg, 1
	}
	if cfg.Store == "file" {
		if err := refuseInGitTree(cfg.StoreFile); err != nil {
			fmt.Fprintf(stderr, "righq-relay: %v\n", err)
			return cfg, 2
		}
	}
	return cfg, 0
}

// refuseInGitTree refuses a path whose directory chain holds a .git entry of
// either kind (directory, or file as in linked worktrees and submodules). The
// path is made absolute and symlinks on its deepest existing ancestor are
// resolved first. An empty path is accepted.
func refuseInGitTree(p string) error {
	if p == "" {
		return nil
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return err
	}
	// Resolve symlinks on the deepest existing ancestor of the parent
	// directory (where a store writes its temp file), not on the file itself.
	base := filepath.Base(abs)
	existing, rest := filepath.Dir(abs), ""
	for {
		if _, err := os.Lstat(existing); err == nil {
			break
		}
		parent := filepath.Dir(existing)
		if parent == existing {
			break
		}
		rest = filepath.Join(filepath.Base(existing), rest)
		existing = parent
	}
	if r, err := filepath.EvalSymlinks(existing); err == nil {
		existing = r
	}
	full := filepath.Join(existing, rest, base)
	for d := filepath.Dir(full); ; d = filepath.Dir(d) {
		if _, err := os.Lstat(filepath.Join(d, ".git")); err == nil {
			return fmt.Errorf("%s is inside a git working tree (%s); keep config and credentials outside any repository", p, d)
		}
		if d == filepath.Dir(d) {
			return nil
		}
	}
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
	once := fs.Bool("once", false, "exit after one committed cycle")
	fromStart := fs.Bool("from-start", false, "forget the cursor and send the whole feed")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "righq-relay run: unexpected argument %q\n", fs.Arg(0))
		return 2
	}
	absRepo, err := filepath.Abs(*repo)
	if err != nil {
		fmt.Fprintf(stderr, "righq-relay: %v\n", err)
		return 1
	}
	cfg, code := loadConf(c, relayconf.Overrides{Rig: *rigBin, Interval: *interval}, getenv, stderr)
	if code != 0 {
		return code
	}
	log := slog.New(slog.NewTextHandler(stderr, nil))
	fail := func(format string, a ...any) int {
		fmt.Fprintf(stderr, "righq-relay: "+format+"\n", a...)
		return 1
	}

	st, err := openStore(cfg)
	if err != nil {
		return fail("%v", err)
	}
	raw, err := st.Get(ctx, cfg.Server)
	if errors.Is(err, secret.ErrNotFound) {
		return fail("not logged in to %s; run righq-relay login", cfg.Server)
	}
	if err != nil {
		return fail("read credential: %v", err)
	}
	var cred credential
	if json.Unmarshal([]byte(raw), &cred) != nil {
		return fail("stored credential for %s is unreadable; run righq-relay login", cfg.Server)
	}
	var tokens client.TokenSource
	switch cred.Kind {
	case "bearer":
		tokens = staticToken(cred.Token)
	case "oidc":
		tokens = oidcdev.NewSource(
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
	default:
		return fail("stored credential for %s has unknown kind; run righq-relay login", cfg.Server)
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
	wfName, wfVersion, err := runner.Workflow(ctx)
	if err != nil {
		return fail("%v", err)
	}

	loop := &relay.Loop{
		State:   dir,
		Scanner: runner,
		Poster: &client.Client{
			BaseURL:   cfg.Server,
			HTTP:      &http.Client{Timeout: 2 * time.Minute},
			Tokens:    tokens,
			UserAgent: "righq-relay/" + version,
		},
		Source:    client.Source{Repo: repoKey, Clone: cloneID, WorkflowName: wfName, WorkflowVersion: wfVersion},
		MaxEvents: cfg.MaxEvents,
		MaxBytes:  cfg.MaxBytes,
		Interval:  cfg.Interval,
		Once:      *once,
		FromStart: *fromStart,
		Log:       log,
	}
	return loop.Run(ctx)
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
		fmt.Fprintln(stderr, "righq-relay login: invalid arguments; a token is read from stdin (--token takes no value), never given as an argument")
		return 2
	}
	usageErr := func(msg string) int {
		fmt.Fprintf(stderr, "righq-relay login: %s\n", msg)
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
			fmt.Fprintf(stderr, "righq-relay login: read token: %v\n", err)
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
			fmt.Fprintf(stderr, "righq-relay login: %v\n", err)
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
		fmt.Fprintf(stderr, "righq-relay login: store credential: %v\n", err)
		return 1
	}
	fmt.Fprintf(stderr, "righq-relay: logged in to %s\n", cfg.Server)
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
		fmt.Fprintf(stderr, "righq-relay logout: unexpected argument %q\n", fs.Arg(0))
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
		fmt.Fprintf(stderr, "righq-relay logout: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "logged out of %s\n", cfg.Server)
	return 0
}
