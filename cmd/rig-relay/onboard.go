package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/AindriuB/rig-hq/internal/relay/client"
	"github.com/AindriuB/rig-hq/internal/relay/install"
	"github.com/AindriuB/rig-hq/internal/relay/oidcdev"
	"github.com/AindriuB/rig-hq/internal/relay/onboard"
	"github.com/AindriuB/rig-hq/internal/relay/relayconf"
	"github.com/AindriuB/rig-hq/internal/relay/secret"
	"github.com/AindriuB/rig-hq/internal/relay/source"
	"github.com/AindriuB/rig-hq/internal/relay/state"
)

// installGOOS and lingerDir are variables so tests can stand in for another
// platform and keep the real /var/lib/systemd/linger out of the result.
var (
	installGOOS = runtime.GOOS
	lingerDir   = "/var/lib/systemd/linger"
)

// configPath is the canonical config file path; "" when no default exists.
func configPath(c common) (string, error) {
	p := c.config
	if p == "" {
		if d, err := relayconf.DefaultPath(); err == nil {
			p = d
		}
	}
	return canonicalPath(p)
}

func svcAccount(server, cloneID string) string { return "svc:" + cloneID + "@" + server }

func hqClient(server string, tok func(context.Context) (string, error)) *onboard.Client {
	return &onboard.Client{Server: server, HTTP: &http.Client{Timeout: 30 * time.Second}, Token: tok}
}

func staticFn(t string) func(context.Context) (string, error) {
	return func(context.Context) (string, error) { return t, nil }
}

// redact hides each secret and its SHA-256 hex in msg.
func redact(msg string, secrets ...string) string {
	for _, s := range secrets {
		if s == "" {
			continue
		}
		sum := sha256.Sum256([]byte(s))
		h := hex.EncodeToString(sum[:])
		msg = strings.ReplaceAll(msg, s, "[redacted]")
		msg = strings.ReplaceAll(msg, h, "[redacted]")
		msg = strings.ReplaceAll(msg, strings.ToUpper(h), "[redacted]")
	}
	return msg
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func apiStatus(err error) (int, string) {
	var ae *onboard.APIError
	if errors.As(err, &ae) {
		return ae.Status, ae.Code
	}
	return 0, ""
}

// refreshOutcome records a failed OIDC token refresh in f and reports whether
// err was one: no refresh token, a rejected one, or an unreachable issuer.
func refreshOutcome(f *onboard.Facts, err error) bool {
	switch {
	case errors.Is(err, oidcdev.ErrNoRefreshToken):
		f.Cred = onboard.CredExpired
	case errors.Is(err, oidcdev.ErrRefreshRejected):
		f.Cred = onboard.CredRejected
	case errors.Is(err, oidcdev.ErrIssuerUnreachable):
		f.Unreachable = err
	default:
		return false
	}
	return true
}

// report prints the outcome of install or status and returns its exit code.
func report(f onboard.Facts, errMsg string, extraNext []string, asJSON bool, stdout io.Writer) int {
	r := onboard.NewReport(f)
	if errMsg != "" && r.Error == "" {
		r.Error = errMsg
	}
	if len(extraNext) > 0 { // the caller's hint replaces the derived action
		r.NextAction = extraNext
	}
	if asJSON {
		b, _ := json.Marshal(r)
		fmt.Fprintf(stdout, "%s\n", b)
	} else {
		fmt.Fprint(stdout, onboard.Text(r))
	}
	return onboard.Derive(f).Exit
}

// syncFailed prints a sync_failed report (exit 5) for a failure Derive cannot
// reach: the credential is not signed-in yet, but HQ gave no verdict on it.
func syncFailed(f onboard.Facts, msg string, asJSON bool, stdout io.Writer) int {
	r := onboard.NewReport(f)
	r.State, r.Error, r.NextAction = onboard.StateSyncFailed, msg, []string{"rig relay install"}
	if asJSON {
		b, _ := json.Marshal(r)
		fmt.Fprintf(stdout, "%s\n", b)
	} else {
		fmt.Fprint(stdout, onboard.Text(r))
	}
	return onboard.ExitSyncFailed
}

// errorReport prints the one --json document for a usage (2) or other (1) error.
func errorReport(stdout io.Writer, code int, msg string) {
	state := "error"
	if code == onboard.ExitUsage {
		state = "usage"
	}
	b, _ := json.Marshal(onboard.Report{State: state, Error: msg, Credential: onboard.Credential{State: "unknown"}})
	fmt.Fprintf(stdout, "%s\n", b)
}

// wantsJSON says whether args ask for --json, before the flags are parsed.
func wantsJSON(args []string) bool {
	for _, a := range args {
		if a == "--" {
			return false
		}
		switch a {
		case "-json", "--json", "-json=true", "--json=true":
			return true
		}
	}
	return false
}

// servicePath is the path the clone's service is keyed by. The record's path
// names it; install alone (moveFallback) drops a record path that is gone. A
// record path now in another clone (other) is never used: the top level
// serves. With no record, it is the main working tree. repo stays the path for
// git and rig commands.
func servicePath(ctx context.Context, repo, common string, rec relayconf.Clone, moveFallback bool) (path string, other bool) {
	if rec.Path != "" {
		if c, err := (source.Runner{Repo: rec.Path}).CommonDir(ctx); err == nil {
			if sameFile(c, common) {
				return rec.Path, false
			}
			other = true
		} else if !moveFallback {
			return rec.Path, false
		}
	}
	if out, err := exec.CommandContext(ctx, "git", "-C", repo, "worktree", "list", "--porcelain").Output(); err == nil {
		// The first entry is the main working tree; a bare main has none, so repo's own top level serves.
		// A submodule or --separate-git-dir clone lists its git dir there, which is no work tree.
		lines := strings.Split(string(out), "\n")
		if len(lines) > 1 && strings.HasPrefix(lines[0], "worktree ") && lines[1] != "bare" {
			first := strings.TrimPrefix(lines[0], "worktree ")
			top, terr := exec.CommandContext(ctx, "git", "-C", first, "rev-parse", "--show-toplevel").Output()
			if terr == nil && sameFile(strings.TrimSpace(string(top)), first) {
				if p, err := install.CanonicalRepo(first); err == nil {
					return p, other
				}
			}
		}
	}
	if out, err := exec.CommandContext(ctx, "git", "-C", repo, "rev-parse", "--show-toplevel").Output(); err == nil {
		if p, err := install.CanonicalRepo(strings.TrimSpace(string(out))); err == nil {
			return p, other
		}
	}
	return repo, other
}

// revokeOwn deletes a service token with itself. A token may always delete
// itself, so its 404 means the token is gone: a success.
func revokeOwn(ctx context.Context, server, tok, id string) error {
	err := hqClient(server, staticFn(tok)).RevokeServiceToken(ctx, id)
	if status, _ := apiStatus(err); status == http.StatusNotFound {
		return nil
	}
	return err
}

// removeOldServices stops and removes the services this clone had before the
// service path was recorded: keyed by a linked worktree or by repo itself, and
// named by no saved record. A path now in another clone is left alone, as is
// everything when saved is nil (the records could not be read).
func removeOldServices(ctx context.Context, plat install.Platform, repo, common, svc string, saved *relayconf.Saved, env install.Env) error {
	ctrl, ok := plat.(install.Controller)
	if !ok || saved == nil {
		return nil
	}
	seen := map[string]bool{svc: true}
	var paths []string
	add := func(p string) {
		if a, err := install.AbsRepo(p); err == nil && !seen[a] {
			seen[a] = true
			paths = append(paths, a)
		}
	}
	if out, err := exec.CommandContext(ctx, "git", "-C", repo, "worktree", "list", "--porcelain").Output(); err == nil {
		for _, l := range strings.Split(string(out), "\n") {
			if p, ok := strings.CutPrefix(l, "worktree "); ok {
				add(p)
			}
		}
	}
	add(repo)
	var errs []error
	for _, p := range paths {
		named := false
		for _, r := range saved.Clones {
			named = named || r.Path == p || r.ServiceID == install.ID(p)
		}
		if named {
			continue
		}
		if c, err := (source.Runner{Repo: p}).CommonDir(ctx); err == nil && !sameFile(c, common) {
			continue
		}
		s, err := ctrl.Status(ctx, p, env)
		if err == nil && s.Installed {
			err = plat.Uninstall(ctx, p, env)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("remove the old service at %s: %w", p, err))
		}
	}
	return errors.Join(errs...)
}

func sameFile(a, b string) bool {
	x, err1 := os.Stat(a)
	y, err2 := os.Stat(b)
	return err1 == nil && err2 == nil && os.SameFile(x, y)
}

// peek reads the clone's state without creating anything.
type peek struct{ root, dir string }

func peekState(common, server string) peek {
	sum := sha256.Sum256([]byte(server))
	root := filepath.Join(common, "rig-relay")
	return peek{root: root, dir: filepath.Join(root, hex.EncodeToString(sum[:])[:16])}
}

func (p peek) cloneID() string {
	b, _ := os.ReadFile(filepath.Join(p.root, "clone-id"))
	return strings.TrimSpace(string(b))
}

func (p peek) time(name string) (time.Time, bool) {
	b, err := os.ReadFile(filepath.Join(p.dir, name))
	if err != nil {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(string(b)))
	return t, err == nil
}

// localEvents counts the events rig would still send past the cursor (from the
// start when fromStart), scanning into a scratch copy of the cursor so no state
// changes.
func localEvents(ctx context.Context, r source.Runner, cursor string, fromStart bool) (int, error) {
	tmp, err := os.MkdirTemp("", "rig-relay-scan")
	if err != nil {
		return 0, err
	}
	defer os.RemoveAll(tmp)
	scratch := filepath.Join(tmp, "cursor")
	if b, err := os.ReadFile(cursor); err == nil && !fromStart {
		if err := os.WriteFile(scratch, b, 0o600); err != nil {
			return 0, err
		}
	} else {
		fromStart = true
	}
	n := 0
	err = r.Scan(ctx, scratch, fromStart, func(source.Item) error { n++; return nil })
	return n, err
}

func serviceFacts(ctx context.Context, plat install.Platform, repo string, env install.Env, f *onboard.Facts) error {
	if ctrl, ok := plat.(install.Controller); ok {
		s, err := ctrl.Status(ctx, repo, env)
		if err != nil {
			return err
		}
		f.ServiceInstalled, f.ServiceRunning = s.Installed, s.Running
	}
	return nil
}

// devCredential reads the developer credential and says how it stands before HQ
// is asked. A store error other than "absent" is returned.
func devCredential(ctx context.Context, st secret.Store, server string, now time.Time) (credential, onboard.CredState, error) {
	cred, err := readCredential(ctx, st, server)
	switch {
	case errors.Is(err, secret.ErrNotFound):
		return cred, onboard.CredMissing, nil
	case errors.Is(err, errUnreadableCredential):
		return cred, onboard.CredRejected, nil
	case err != nil:
		return cred, "", err
	}
	if !cred.ExpiresAt.IsZero() && !cred.ExpiresAt.After(now) {
		return cred, onboard.CredExpired, nil
	}
	return cred, onboard.CredOK, nil
}

func installCmd(ctx context.Context, args []string, getenv func(string) string, stdin io.Reader, stdout, stderr io.Writer) int {
	var perr bytes.Buffer
	fs := newFlags("install", &perr)
	var c common
	c.register(fs)
	repo := fs.String("repo", ".", "the clone to relay")
	rigBin := fs.String("rig", "", "path to the rig binary")
	interval := fs.String("interval", "", "time between scans (loop mode)")
	environment := fs.String("environment", "", "label for this machine (default: short hostname)")
	timer := fs.String("timer", "", "run once every D with a timer instead of a loop")
	inviteFlag := fs.String("invite", "", "an invite; - reads it from stdin")
	remoteFlag := fs.String("remote", "", "git remote for the repo key")
	teamFlag := fs.String("team", "", "team to register the repo with")
	fromStart := fs.Bool("from-start", false, "send the whole feed again")
	asJSON := fs.Bool("json", false, "print one JSON document")
	if err := fs.Parse(args); err != nil {
		stderr.Write(perr.Bytes())
		if wantsJSON(args) {
			errorReport(stdout, 2, strings.TrimSpace(strings.TrimPrefix(perr.String(), "rig-relay: ")))
		}
		return 2
	}
	usageErr := func(format string, a ...any) int {
		msg := fmt.Sprintf("install: "+format, a...)
		fmt.Fprintf(stderr, "rig-relay: %s\n", msg)
		if *asJSON {
			errorReport(stdout, 2, msg)
		}
		return 2
	}
	fail := func(format string, a ...any) int {
		msg := fmt.Sprintf(format, a...)
		fmt.Fprintf(stderr, "rig-relay: %s\n", msg)
		if *asJSON {
			errorReport(stdout, 1, msg)
		}
		return 1
	}
	switch {
	case fs.NArg() > 0:
		return usageErr("unexpected argument")
	case *repo == "":
		return usageErr("--repo must not be empty")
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

	invite := *inviteFlag
	if invite == "" {
		invite = getenv("RIGHQ_RELAY_INVITE")
	}
	var inviteCode string
	if invite != "" {
		if invite == "-" {
			line, err := bufio.NewReader(io.LimitReader(stdin, 1<<20)).ReadString('\n')
			if err != nil && err != io.EOF {
				return fail("install: read invite: %v", err)
			}
			if invite = strings.TrimSpace(line); invite == "" {
				return usageErr("no invite on stdin")
			}
		}
		server, code, err := onboard.ParseInvite(invite)
		if err != nil {
			return usageErr("%v", err)
		}
		c.server, inviteCode = server, code
	}

	var lerr bytes.Buffer
	cfg, code := loadConf(c, relayconf.Overrides{Rig: *rigBin, Interval: *interval, Environment: *environment}, getenv, &lerr)
	if code != 0 {
		stderr.Write(lerr.Bytes())
		if *asJSON {
			errorReport(stdout, code, strings.TrimSpace(strings.TrimPrefix(lerr.String(), "rig-relay: ")))
		}
		return code
	}
	// stdout carries exactly one JSON document, so everything else moves to stderr.
	text := stdout
	if *asJSON {
		text = stderr
	}
	if cfg.EnvironmentSource == "none" {
		fmt.Fprintln(text, "environment: none")
	} else {
		from := map[string]string{"flag": "flag", "env": "RIGHQ_RELAY_ENVIRONMENT", "config": "config", "hostname": "hostname"}[cfg.EnvironmentSource]
		fmt.Fprintf(text, "environment: %s (from %s)\n", cfg.Environment, from)
	}
	st, err := openStore(cfg)
	if err != nil {
		if cfg.Store != "file" {
			return fail("install: open credential store: %v; use --store file", err)
		}
		return fail("install: open credential store: %v", err)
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
	cfgPath, err := configPath(c)
	if err != nil {
		return fail("install: --config: %v", err)
	}
	if cfgPath == "" {
		return fail("install: no config file location; give --config")
	}

	// Step 1: the repo key.
	runner := source.Runner{Repo: absRepo, Stderr: stderr}
	common, err := runner.CommonDir(ctx)
	if err != nil {
		return fail("install: %v", err)
	}
	dir, err := state.Open(common, cfg.Server)
	if err != nil {
		return fail("install: %v", err)
	}
	cloneID, err := dir.CloneID()
	if err != nil {
		return fail("install: %v", err)
	}
	saved, err := relayconf.ReadSaved(cfgPath, "")
	if err != nil {
		return fail("install: %v", err)
	}
	rec := saved.Clones[cloneID]
	svc, otherClone := servicePath(ctx, absRepo, common, rec, true)
	explicit := *remoteFlag
	if explicit == "" {
		explicit = rec.Remote
	}
	remote, err := source.ResolveRemote(ctx, absRepo, explicit)
	if err != nil {
		return usageErr("%v", err)
	}
	runner.Remote = remote
	repoKey, err := runner.RepoKey(ctx)
	if err != nil {
		return usageErr("%v", err)
	}

	now := time.Now()
	f := onboard.Facts{Command: onboard.CmdInstall, Now: now, Server: cfg.Server, Repo: repoKey}
	finish := func(errMsg string, extra ...string) int {
		if lt, ok, _ := dir.LastAck(); ok {
			f.LastAck = lt
		}
		return report(f, errMsg, extra, *asJSON, stdout)
	}
	log := slog.New(slog.NewTextHandler(stderr, nil))
	env := install.Env{Getenv: getenv, Stdout: text, Stderr: stderr, LingerDir: lingerDir}

	// Step 2: sign in.
	var tokens client.TokenSource
	var flush func(context.Context) error
	var inviteTeam string
	hq := hqClient(cfg.Server, nil)
	if inviteCode != "" {
		rd, err := hq.Redeem(ctx, inviteCode)
		if err != nil {
			if status, _ := apiStatus(err); errors.Is(err, onboard.ErrUnreachable) || status >= 500 {
				// HQ did not answer: report the stored developer credential as it stands.
				_, f.Cred, _ = devCredential(ctx, st, cfg.Server, now)
				return syncFailed(f, redact(err.Error(), inviteCode), *asJSON, stdout)
			}
			f.Cred = onboard.CredRejected
			if st, code := apiStatus(err); st == http.StatusConflict && code == "MODE_UNSUPPORTED" {
				return finish(redact(err.Error(), inviteCode), "rig-relay login --device --issuer URL --client-id ID")
			}
			return finish(redact(err.Error(), inviteCode))
		}
		cred := credential{Kind: "bearer", Token: rd.Token, ExpiresAt: rd.ExpiresAt}
		b, _ := json.Marshal(cred)
		if err := st.Set(ctx, cfg.Server, string(b)); err != nil {
			return fail("install: store credential: %s (the invite is used up; ask for a new one)", redact(err.Error(), rd.Token, inviteCode))
		}
		err = relayconf.UpdateSaved(cfgPath, "", func(s *relayconf.Saved) error {
			s.Server, s.Team = cfg.Server, rd.Team
			return nil
		})
		if err != nil {
			return fail("install: %v", err)
		}
		inviteTeam = rd.Team
		tokens = staticToken(rd.Token)
		f.Cred, f.CredExpires = onboard.CredOK, rd.ExpiresAt
	} else {
		cred, cs, err := devCredential(ctx, st, cfg.Server, now)
		if err != nil {
			if cfg.Store != "file" {
				return fail("install: read credential for %s: %v; use --store file", cfg.Server, err)
			}
			return fail("install: read credential for %s: %v", cfg.Server, err)
		}
		f.Cred, f.CredExpires = cs, cred.ExpiresAt
		if cs != onboard.CredOK {
			return finish("")
		}
		if tokens, flush, err = tokenSource(st, cfg.Server, cred, log); err != nil {
			f.Cred = onboard.CredRejected
			return finish("")
		}
	}
	if flush != nil {
		defer func() {
			fctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := flush(fctx); err != nil {
				log.Error("could not save refreshed tokens; next start may need rig-relay login", "err", err)
			}
		}()
	}
	hq = hqClient(cfg.Server, tokens.Token)

	// apiErr maps an HQ failure on the developer credential to a state, or exit 1.
	apiErr := func(what string, err error) (int, bool) {
		switch status, _ := apiStatus(err); {
		case refreshOutcome(&f, err):
			return finish(""), true
		case errors.Is(err, onboard.ErrUnreachable):
			f.Unreachable = err
			return finish(""), true
		case status == http.StatusUnauthorized:
			f.Cred = onboard.CredRejected
			return finish(""), true
		case status == http.StatusForbidden && what == "me":
			f.Cred = onboard.CredNoRead
			return finish(""), true
		}
		return fail("install: %s: %v", what, err), false
	}
	me, err := hq.Me(ctx, repoKey)
	if err != nil {
		code, _ := apiErr("me", err)
		return code
	}
	if !contains(me.Scopes, "rig.read") {
		f.Cred = onboard.CredNoRead
		f.Me = &me
		return finish("")
	}
	f.Me = &me

	// Team.
	team := *teamFlag
	if team == "" {
		team = rec.Team
	}
	if team == "" {
		team = inviteTeam
	}
	if team == "" {
		team = saved.Team
	}
	if team == "" {
		switch len(me.Teams) {
		case 1:
			team = me.Teams[0]
		case 0:
			return usageErr("you are in no team; give --team")
		default:
			return usageErr("you are in several teams (%s); choose one with --team", strings.Join(me.Teams, ", "))
		}
	}
	f.Team = team
	err = relayconf.UpdateSaved(cfgPath, "", func(s *relayconf.Saved) error {
		r := s.Clones[cloneID]
		r.Remote, r.Team = remote, team
		if s.Clones == nil {
			s.Clones = map[string]relayconf.Clone{}
		}
		s.Clones[cloneID] = r
		return nil
	})
	if err != nil {
		return fail("install: %v", err)
	}

	// Step 3: register, or repair a pending request.
	member := contains(me.Teams, team)
	joinPending := false
	for _, j := range me.JoinRequests {
		joinPending = joinPending || j.Team == team
	}
	repoState, pendingTeam := "not_registered", ""
	if me.Repo != nil && me.Repo.State != "" {
		repoState, pendingTeam = me.Repo.State, me.Repo.PendingTeam
	}
	doRegister := repoState == "not_registered" ||
		(repoState == "pending" && ((pendingTeam != "" && pendingTeam != team) || member))
	doJoin := (repoState == "not_registered" || repoState == "pending") && !member && !joinPending
	if doRegister || doJoin {
		if doRegister {
			f.RegistrationAttempted = true
			if _, err := hq.Register(ctx, team, repoKey); err != nil {
				code, _ := apiErr("register repo", err)
				return code
			}
		}
		if doJoin {
			if _, err := hq.Join(ctx, team); err != nil {
				code, _ := apiErr("join team", err)
				return code
			}
		}
		if me, err = hq.Me(ctx, repoKey); err != nil {
			code, _ := apiErr("me", err)
			return code
		}
		f.Me = &me
	}

	// Step 4: stop the old service, and remove one left at a previous path.
	ctrl, _ := plat.(install.Controller)
	if ctrl != nil {
		if err := ctrl.Stop(ctx, svc, env); err != nil {
			return fail("install: stop service: %v", err)
		}
	}
	if !otherClone && rec.ServiceID != "" && rec.Path != "" && rec.ServiceID != install.ID(svc) {
		if err := plat.Uninstall(ctx, rec.Path, env); err != nil {
			return fail("install: remove the service at %s: %v", rec.Path, err)
		}
	}
	if err := removeOldServices(ctx, plat, absRepo, common, svc, &saved, env); err != nil {
		return fail("install: %v", err)
	}

	// Step 5: service token (builtin mode).
	oidc := me.Mode == "oidc"
	account := svcAccount(cfg.Server, cloneID)
	syncTokens := tokens
	if !oidc {
		old, _ := readCredential(ctx, st, account) // K before the mint: its token revokes the one it replaces
		tok, err := hq.MintServiceToken(ctx, repoKey, cloneID)
		if status, code := apiStatus(err); err != nil && status == http.StatusForbidden && code == "REPO_NOT_REGISTERED" {
			f.MintRefused = true
			return finish("")
		} else if err != nil {
			code, _ := apiErr("service token", err)
			return code
		}
		b, _ := json.Marshal(credential{Kind: "bearer", Token: tok.Token, ID: tok.ID, ExpiresAt: tok.ExpiresAt})
		if err := st.Set(ctx, account, string(b)); err != nil {
			msg := redact(err.Error(), tok.Token)
			if rerr := revokeOwn(ctx, cfg.Server, tok.Token, tok.ID); rerr != nil {
				return fail("install: store service token: %s; the new token %s could not be revoked (%s); run rig-hq admin token revoke %s", msg, tok.ID, redact(rerr.Error(), tok.Token), tok.ID)
			}
			return fail("install: store service token: %s; the new token was revoked, rerun install", msg)
		}
		err = relayconf.UpdateSaved(cfgPath, "", func(s *relayconf.Saved) error {
			r := s.Clones[cloneID]
			// The path and service id go with the token id, so uninstall can find it by path.
			r.ServiceTokenID, r.Path, r.ServiceID = tok.ID, svc, install.ID(svc)
			s.Clones[cloneID] = r
			return nil
		})
		if err != nil {
			return fail("install: record service token %s: %v", tok.ID, err)
		}
		if old.ID != "" && old.ID != tok.ID {
			// 204, 404 and 401 (the server already revoked it at the mint) need no word.
			err := revokeOwn(ctx, cfg.Server, old.Token, old.ID)
			if status, _ := apiStatus(err); err != nil && status != http.StatusUnauthorized {
				fmt.Fprintf(stderr, "rig-relay: install: the previous service token %s was not revoked: %s\nrevoke it with: rig-hq admin token revoke %s\n", old.ID, redact(err.Error(), old.Token, tok.Token), old.ID)
			}
		}
		syncTokens = staticToken(tok.Token)
		f.ServiceTokenPresent, f.ServiceTokenExpires = true, tok.ExpiresAt
	}

	// Step 6: foreground sync, the code path and lock of run --once.
	rc := runRelay(ctx, relayRun{
		cfg: cfg, cfgPath: cfgPath, repo: absRepo, remote: remote, tokens: syncTokens,
		once: true, fromStart: *fromStart, failFast: true, log: log, stderr: stderr,
	})
	if rc != 0 {
		f.SyncFailed, f.SyncError = true, "the foreground sync did not finish; see the log above"
	} else {
		f.CheckpointAtHead = true
	}

	// Step 7: install and start the service.
	spec := install.Spec{
		Repo: svc, RigRelay: self, Rig: rigPath, Path: getenv("PATH"),
		Timer: timerD, Server: cfg.Server, Config: cfgPath, Store: cfg.Store,
	}
	spec.Environment = pinnedEnvironment(cfg)
	if timerD == 0 {
		spec.Interval = cfg.Interval.String()
	}
	if cfg.Store == "file" {
		spec.StoreFile = cfg.StoreFile
	}
	if !oidc {
		spec.CredentialAccount = account
	}
	if err := plat.Install(ctx, spec, env); err != nil {
		return fail("install: %v", err)
	}
	err = relayconf.UpdateSaved(cfgPath, "", func(s *relayconf.Saved) error {
		r := s.Clones[cloneID]
		r.Path, r.ServiceID = svc, install.ID(svc)
		s.Clones[cloneID] = r
		return nil
	})
	if err != nil {
		return fail("install: %v", err)
	}
	f.ServiceInstalled = true
	_ = serviceFacts(ctx, plat, svc, env, &f) // just installed: Running stays false if systemctl is unreachable

	// Step 8: check.
	if me, err = hq.Me(ctx, repoKey); err != nil {
		if refreshOutcome(&f, err) {
			return finish("")
		}
		if errors.Is(err, onboard.ErrUnreachable) {
			f.Unreachable = err
			return finish("")
		}
		if status, _ := apiStatus(err); status == http.StatusUnauthorized {
			f.Cred = onboard.CredRejected
			return finish("")
		}
		return fail("install: me: %v", err)
	}
	f.Me = &me
	if me.Repo != nil && me.Repo.State == "registered_empty" {
		n, err := localEvents(ctx, source.Runner{Bin: cfg.Rig, Repo: absRepo, Remote: remote}, filepath.Join(dir.Path(), "cursor"), true)
		switch {
		case err == nil:
			f.LocalEvents = n
		case !f.SyncFailed: // a failed sync outranks a failed scan
			return fail("install: count local events: %v", err)
		}
	}
	return finish("")
}

func statusCmd(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	var perr bytes.Buffer
	fs := newFlags("status", &perr)
	var c common
	c.register(fs)
	repo := fs.String("repo", ".", "the clone")
	rigBin := fs.String("rig", "", "path to the rig binary")
	asJSON := fs.Bool("json", false, "print one JSON document")
	if err := fs.Parse(args); err != nil {
		stderr.Write(perr.Bytes())
		if wantsJSON(args) {
			errorReport(stdout, 2, strings.TrimSpace(strings.TrimPrefix(perr.String(), "rig-relay: ")))
		}
		return 2
	}
	exit := func(code int, format string, a ...any) int {
		msg := fmt.Sprintf("status: "+format, a...)
		fmt.Fprintf(stderr, "rig-relay: %s\n", msg)
		if *asJSON {
			errorReport(stdout, code, msg)
		}
		return code
	}
	fail := func(format string, a ...any) int { return exit(1, format, a...) }
	if fs.NArg() > 0 {
		return exit(2, "unexpected argument")
	}
	if *repo == "" {
		return exit(2, "--repo must not be empty")
	}
	plat, err := install.For(installGOOS)
	if err != nil {
		return fail("%v", err)
	}
	absRepo, err := install.AbsRepo(*repo)
	if err != nil {
		return fail("--repo: %v", err)
	}
	var lerr bytes.Buffer
	cfg, code := loadConf(c, relayconf.Overrides{Rig: *rigBin}, getenv, &lerr)
	if code != 0 {
		stderr.Write(lerr.Bytes())
		if *asJSON {
			errorReport(stdout, code, strings.TrimSpace(strings.TrimPrefix(lerr.String(), "rig-relay: ")))
		}
		return code
	}
	st, err := openStore(cfg)
	if err != nil {
		return fail("open credential store: %v", err)
	}
	cfgPath, err := configPath(c)
	if err != nil {
		return fail("--config: %v", err)
	}
	runner := source.Runner{Bin: cfg.Rig, Repo: absRepo, Stderr: io.Discard}
	common, err := runner.CommonDir(ctx)
	if err != nil {
		return fail("%v", err)
	}
	ps := peekState(common, cfg.Server)
	cloneID := ps.cloneID()
	var rec relayconf.Clone
	if cfgPath != "" && cloneID != "" {
		saved, err := relayconf.ReadSaved(cfgPath, "")
		if err != nil {
			return fail("%v", err)
		}
		rec = saved.Clones[cloneID]
	}
	svc, _ := servicePath(ctx, absRepo, common, rec, false)
	remote, err := source.ResolveRemote(ctx, absRepo, rec.Remote)
	if err != nil {
		return exit(2, "%v", err)
	}
	runner.Remote = remote
	repoKey, err := runner.RepoKey(ctx)
	if err != nil {
		return exit(2, "%v", err)
	}

	now := time.Now()
	f := onboard.Facts{Command: onboard.CmdStatus, Now: now, Server: cfg.Server, Repo: repoKey, Team: rec.Team}
	env := install.Env{Getenv: getenv, Stdout: io.Discard, Stderr: io.Discard, LingerDir: lingerDir}
	if err := serviceFacts(ctx, plat, svc, env, &f); err != nil {
		return fail("service status: %v", err)
	}
	if cloneID != "" {
		if svc, err := readCredential(ctx, st, svcAccount(cfg.Server, cloneID)); err == nil {
			f.ServiceTokenPresent, f.ServiceTokenExpires = true, svc.ExpiresAt
		}
	}
	ack, hasAck := ps.time("last_ack")
	fail_, hasFail := ps.time("last_fail")
	f.LastAck = ack
	f.SyncFailed = hasFail && (!hasAck || fail_.After(ack))
	if f.SyncFailed {
		f.SyncError = "the last sync failed with nothing acknowledged since"
	}
	out := func(errMsg string) int { return report(f, errMsg, nil, *asJSON, stdout) }

	log := slog.New(slog.NewTextHandler(stderr, nil))
	cred, cs, err := devCredential(ctx, st, cfg.Server, now)
	if err != nil {
		return fail("read credential for %s: %v", cfg.Server, err)
	}
	f.Cred, f.CredExpires = cs, cred.ExpiresAt
	if cs != onboard.CredOK {
		return out("")
	}
	tokens, flush, err := tokenSource(st, cfg.Server, cred, log)
	if err != nil {
		f.Cred = onboard.CredRejected
		return out("")
	}
	hq := hqClient(cfg.Server, tokens.Token)
	me, err := hq.Me(ctx, repoKey)
	if flush != nil {
		fctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if ferr := flush(fctx); ferr != nil {
			log.Error("could not save refreshed tokens; next start may need rig-relay login", "err", ferr)
		}
	}
	if err != nil {
		switch status, _ := apiStatus(err); {
		case refreshOutcome(&f, err):
		case errors.Is(err, onboard.ErrUnreachable):
			f.Unreachable = err
		case status == http.StatusUnauthorized:
			f.Cred = onboard.CredRejected
		case status == http.StatusForbidden:
			f.Cred = onboard.CredNoRead
		default:
			return fail("me: %v", err)
		}
		return out("")
	}
	f.Me = &me
	if !contains(me.Scopes, "rig.read") {
		f.Cred = onboard.CredNoRead
		return out("")
	}
	if f.Team == "" && len(me.Teams) == 1 {
		f.Team = me.Teams[0]
	}
	cursor := filepath.Join(ps.dir, "cursor")
	n, err := localEvents(ctx, runner, cursor, false)
	if err == nil {
		f.CheckpointAtHead = n == 0
		if me.Repo != nil && me.Repo.State == "registered_empty" {
			f.LocalEvents, err = localEvents(ctx, runner, cursor, true)
		}
	}
	if err != nil && scanMatters(f) {
		return fail("count local events: %v", err)
	}
	return out("")
}

// scanMatters reports whether the local-events scan can change the derived
// state: it can when the best and worst scan outcomes derive differently.
func scanMatters(f onboard.Facts) bool {
	best, worst := f, f
	best.CheckpointAtHead, best.LocalEvents = true, 0
	worst.CheckpointAtHead, worst.LocalEvents = false, 1
	a, b := onboard.Derive(best), onboard.Derive(worst)
	return a.State != b.State || a.Exit != b.Exit
}

func uninstallCmd(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	fs := newFlags("uninstall", stderr)
	var c common
	c.register(fs)
	repo := fs.String("repo", "", "the clone to stop relaying")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintln(stderr, "rig-relay: uninstall: unexpected argument")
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
	given := absRepo
	id := identify(ctx, absRepo)
	common := id.common
	cfgPath, perr := configPath(c)
	var saved relayconf.Saved
	var serr error
	if perr == nil && cfgPath != "" {
		saved, serr = relayconf.ReadSaved(cfgPath, "")
	}
	// recordsErr is why the records could not be read, if they could not.
	var recordsErr error
	switch {
	case perr != nil:
		recordsErr = fmt.Errorf("--config: %v", perr)
	case cfgPath == "":
		recordsErr = errors.New("no config file location; give --config")
	case serr != nil:
		recordsErr = serr
	}
	exit := 0
	skipUnit := false
	if common != "" {
		// Act on the service at the recorded path; an unreadable record counts as none.
		var rec relayconf.Clone
		if recordsErr == nil && id.cloneID != "" {
			rec = saved.Clones[id.cloneID]
		}
		var other bool
		absRepo, other = servicePath(ctx, absRepo, common, rec, false)
		if other {
			fmt.Fprintf(stderr, "rig-relay: uninstall: the service at %s belongs to another clone; left in place\n", rec.Path)
			skipUnit = true
		}
	}
	// Step 1: stop and remove the service, and any left under an old path.
	if skipUnit {
	} else if err := plat.Uninstall(ctx, absRepo, env); err != nil {
		fmt.Fprintf(stderr, "rig-relay: uninstall: %v\n", err)
		return 1
	}
	if common != "" {
		var recs *relayconf.Saved
		if recordsErr == nil {
			recs = &saved
		}
		if err := removeOldServices(ctx, plat, given, common, absRepo, recs, env); err != nil {
			fmt.Fprintf(stderr, "rig-relay: uninstall: %v\n", err)
			exit = 1
		}
	}

	// The Rule: exit stays 0 only when every token is revoked or positively
	// shown absent. Each path below that cannot tell sets exit to 1.
	type target struct{ id, rec string } // clone-id, R
	byPath := func() []target {
		var ts []target
		for cid, r := range saved.Clones {
			if r.Path == given || (common != "" && r.Path == absRepo) {
				ts = append(ts, target{id: cid, rec: r.ServiceTokenID})
			}
		}
		sort.Slice(ts, func(i, j int) bool { return ts[i].id < ts[j].id })
		return ts
	}
	// The settings: without them nothing can be learnt about K.
	var cause error
	var cfg relayconf.Config
	var st secret.Store
	resolved := false
	resolve := func() {
		if resolved {
			return
		}
		resolved = true
		switch {
		case perr != nil:
			cause = fmt.Errorf("--config: %v", perr)
		case cfgPath == "":
			cause = errors.New("no config file location; give --config")
		default:
			var lerr bytes.Buffer
			var lcode int
			if cfg, lcode = loadConf(c, relayconf.Overrides{}, getenv, &lerr); lcode != 0 {
				cause = errors.New(strings.TrimSpace(strings.TrimPrefix(lerr.String(), "rig-relay: ")))
			} else if st, err = openStore(cfg); err != nil {
				cause = fmt.Errorf("open credential store: %v", err)
			}
		}
	}

	var targets []target
	switch {
	case id.cause != nil: // not known: no DELETE
		fmt.Fprintf(stderr, "rig-relay: uninstall: could not tell whether this clone has a service token: %v; a token may still be live\n", id.cause)
		if recordsErr != nil {
			fmt.Fprintf(stderr, "rig-relay: uninstall: the records could not be read: %v\n", recordsErr)
		} else {
			for _, tg := range byPath() {
				if tg.rec != "" {
					fmt.Fprintf(stderr, "the service token %s may be live; revoke it with: rig-hq admin token revoke %s\n", tg.rec, tg.rec)
				}
			}
		}
		return 1
	case id.cloneID != "":
		t := target{id: id.cloneID}
		if recordsErr != nil {
			if serr != nil {
				fmt.Fprintf(stderr, "rig-relay: uninstall: %v\n", serr)
			}
			exit = 1 // R counts as empty
		} else {
			t.rec = saved.Clones[id.cloneID].ServiceTokenID
		}
		targets = append(targets, t)
	default: // a deleted clone, or one with no clone-id: records are found by path
		if recordsErr != nil {
			fmt.Fprintf(stderr, "rig-relay: uninstall: could not tell whether this clone has a service token: %v; a token may still be live\n", recordsErr)
			return 1
		}
		if targets = byPath(); len(targets) == 0 {
			resolve()
			listUnfound(ctx, stderr, given, saved, cause, cfg, st)
			return exit
		}
	}
	resolve()

	var secrets []string
	keep := func(id, why string) {
		fmt.Fprintf(stderr, "rig-relay: uninstall: the service token %s was not revoked: %s\n", id, redact(why, secrets...))
		fmt.Fprintf(stderr, "revoke it with: rig-hq admin token revoke %s\nor rerun rig-relay uninstall when HQ is reachable\n", id)
	}
	// dev revokes id with the developer token; only a 204 counts.
	dev := func(id string) error {
		d, err := readCredential(ctx, st, cfg.Server)
		if err != nil {
			return err
		}
		secrets = append(secrets, d.Token)
		return hqClient(cfg.Server, staticFn(d.Token)).RevokeServiceToken(ctx, id)
	}
	// own revokes id with its own token: a 404 is a success, a 401 falls back to dev.
	own := func(tok, id string) error {
		secrets = append(secrets, tok)
		err := revokeOwn(ctx, cfg.Server, tok, id)
		if s, _ := apiStatus(err); s == http.StatusUnauthorized {
			return dev(id)
		}
		return err
	}
	clearRec := func(tg target) bool {
		if tg.rec == "" || serr != nil {
			return true
		}
		err := relayconf.UpdateSaved(cfgPath, "", func(s *relayconf.Saved) error {
			r := s.Clones[tg.id]
			r.ServiceTokenID = ""
			s.Clones[tg.id] = r
			return nil
		})
		if err != nil {
			fmt.Fprintf(stderr, "rig-relay: uninstall: %v\n", err)
		}
		return err == nil
	}
	for _, tg := range targets {
		if cause != nil {
			if tg.rec != "" {
				keep(tg.rec, cause.Error())
			}
			fmt.Fprintf(stderr, "rig-relay: uninstall: the service token could not be checked: %v; a token may still be live\n", cause)
			exit = 1
			continue
		}
		account := svcAccount(cfg.Server, tg.id)
		k, kerr := readCredential(ctx, st, account)
		if kerr == nil && k.ID == "" {
			kerr = errors.New("the entry has no token id")
		}
		switch {
		case errors.Is(kerr, secret.ErrNotFound): // K missing: R is all there is
			if tg.rec == "" {
				continue
			}
			if err := dev(tg.rec); err != nil {
				keep(tg.rec, err.Error())
				exit = 1
			} else if !clearRec(tg) {
				exit = 1
			} else {
				fmt.Fprintln(stdout, "service token revoked")
			}
		case kerr != nil: // K unreadable: it may be live; R can still be revoked
			exit = 1
			if tg.rec != "" {
				if err := dev(tg.rec); err != nil {
					keep(tg.rec, err.Error())
				} else if clearRec(tg) {
					fmt.Fprintln(stdout, "service token revoked")
				}
			}
			fmt.Fprintf(stderr, "rig-relay: uninstall: the service token in the keychain (%s) could not be read: %s; it may still be live\n", account, redact(kerr.Error(), secrets...))
		default:
			if err := own(k.Token, k.ID); err != nil {
				keep(k.ID, err.Error())
				exit = 1
			} else if err := st.Delete(ctx, account); err != nil {
				keep(k.ID, "delete the keychain entry: "+err.Error())
				exit = 1
			} else if !clearRec(tg) {
				exit = 1
			} else {
				fmt.Fprintln(stdout, "service token revoked")
			}
		}
	}
	return exit
}

// listUnfound is the "no install found" warning: it names every saved record
// that may still hold a live token, and revokes nothing.
func listUnfound(ctx context.Context, stderr io.Writer, given string, saved relayconf.Saved, cause error, cfg relayconf.Config, st secret.Store) {
	fmt.Fprintf(stderr, "rig-relay: uninstall: no install found at %s\n", given)
	ids := make([]string, 0, len(saved.Clones))
	for cid := range saved.Clones {
		ids = append(ids, cid)
	}
	sort.Strings(ids)
	for _, cid := range ids {
		r := saved.Clones[cid]
		tokID := r.ServiceTokenID
		if tokID == "" && cause == nil { // out of reach: K may be live, its id unknown
			k, err := readCredential(ctx, st, svcAccount(cfg.Server, cid))
			if errors.Is(err, secret.ErrNotFound) {
				continue
			}
			if err == nil {
				tokID = k.ID
			}
		}
		switch {
		case r.Path != "" && tokID != "":
			fmt.Fprintf(stderr, "a service token %s may still be live (clone %s); revoke it with: rig-relay uninstall --repo %s\n", tokID, cid, shellQuote(r.Path))
		case r.Path != "":
			fmt.Fprintf(stderr, "a service token of clone %s may still be live; revoke it with: rig-relay uninstall --repo %s\n", cid, shellQuote(r.Path))
		case tokID != "":
			fmt.Fprintf(stderr, "a service token %s may still be live (clone %s, no path); revoke it with: rig-hq admin token revoke %s\n", tokID, cid, tokID)
		default:
			fmt.Fprintf(stderr, "a service token of clone %s may still be live (no path, no id)\n", cid)
		}
	}
}

// shellQuote quotes s for a POSIX shell only when it needs it.
func shellQuote(s string) string {
	if s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789/._-+=:,@") == "" {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// identity is what uninstall knows of --repo. common is set when git found the
// clone; with neither common nor cause the clone is deleted; cause means not known.
type identity struct {
	common, cloneID string
	cause           error
}

func identify(ctx context.Context, repo string) identity {
	if _, err := os.Stat(repo); errors.Is(err, fs.ErrNotExist) {
		return identity{}
	} else if err != nil {
		return identity{cause: err}
	}
	cmd := exec.CommandContext(ctx, "git", "-C", repo, "rev-parse", "--path-format=absolute", "--git-common-dir")
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	var gerr bytes.Buffer
	cmd.Stderr = &gerr
	out, err := cmd.Output()
	if err != nil {
		// git 2.56 words a linked worktree whose main clone is gone differently.
		if msg := gerr.String(); strings.Contains(msg, "not a git repository") || strings.Contains(msg, "gitfile does not point to a valid repository") {
			return identity{}
		}
		return identity{cause: fmt.Errorf("git: %v: %s", err, strings.TrimSpace(gerr.String()))}
	}
	common := strings.TrimSpace(string(out))
	b, err := os.ReadFile(filepath.Join(peekState(common, "").root, "clone-id"))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return identity{common: common}
	case err != nil:
		return identity{common: common, cause: err}
	case strings.TrimSpace(string(b)) == "":
		return identity{common: common, cause: errors.New("the clone-id file is empty")}
	}
	return identity{common: common, cloneID: strings.TrimSpace(string(b))}
}
