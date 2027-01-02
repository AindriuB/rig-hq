package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AindriuB/rig-hq/internal/relay/client"
	"github.com/AindriuB/rig-hq/internal/relay/install"
	"github.com/AindriuB/rig-hq/internal/relay/join"
	"github.com/AindriuB/rig-hq/internal/relay/login"
	"github.com/AindriuB/rig-hq/internal/relay/machine"
	"github.com/AindriuB/rig-hq/internal/relay/migrate"
	"github.com/AindriuB/rig-hq/internal/relay/multi"
	"github.com/AindriuB/rig-hq/internal/relay/oidcdev"
	"github.com/AindriuB/rig-hq/internal/relay/onboard"
	"github.com/AindriuB/rig-hq/internal/relay/relayconf"
	"github.com/AindriuB/rig-hq/internal/relay/repos"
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

// updateClone reads the saved record of cloneID, lets set change it and writes it back.
func updateClone(cfgPath, cloneID string, set func(*relayconf.Clone)) error {
	return relayconf.UpdateSaved(cfgPath, "", func(s *relayconf.Saved) error {
		r := s.Clones[cloneID]
		set(&r)
		s.Clones[cloneID] = r
		return nil
	})
}

func contains(list []string, s string) bool { return slices.Contains(list, s) }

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

// hqFailure records a refresh failure, an unreachable HQ or a 401 on f and
// says whether it did. A 403 and any other error are the caller's.
func hqFailure(f *onboard.Facts, err error) bool {
	switch status, _ := apiStatus(err); {
	case refreshOutcome(f, err):
	case errors.Is(err, onboard.ErrUnreachable):
		f.Unreachable = err
	case status == http.StatusUnauthorized:
		f.Cred = onboard.CredRejected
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
	printReport(stdout, r, asJSON)
	return onboard.Derive(f).Exit
}

// syncFailed prints a sync_failed report (exit 5) for a failure Derive cannot
// reach: the credential is not signed-in yet, but HQ gave no verdict on it.
// next runs the same install again.
func syncFailed(f onboard.Facts, msg, next string, asJSON bool, stdout io.Writer) int {
	r := onboard.NewReport(f)
	r.State, r.Error, r.NextAction = onboard.StateSyncFailed, msg, []string{next}
	printReport(stdout, r, asJSON)
	return onboard.ExitSyncFailed
}

// printReport writes r as one JSON document, or as text.
func printReport(stdout io.Writer, r onboard.Report, asJSON bool) {
	if asJSON {
		b, _ := json.Marshal(r)
		fmt.Fprintf(stdout, "%s\n", b)
	} else {
		fmt.Fprint(stdout, onboard.Text(r))
	}
}

// echoBuffered copies a buffered "rig-relay: ..." error to stderr, adds the
// --json error document when asJSON, and returns code.
func echoBuffered(stdout, stderr io.Writer, buf *bytes.Buffer, code int, asJSON bool) int {
	stderr.Write(buf.Bytes())
	if asJSON {
		errorReport(stdout, code, strings.TrimSpace(strings.TrimPrefix(buf.String(), "rig-relay: ")))
	}
	return code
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

// revokeOwn deletes a service token with itself. A token may always delete
// itself, so its 404 means the token is gone: a success.
func revokeOwn(ctx context.Context, server, tok, id string) error {
	err := hqClient(server, staticFn(tok)).RevokeServiceToken(ctx, id)
	if status, _ := apiStatus(err); status == http.StatusNotFound {
		return nil
	}
	return err
}

func sameFile(a, b string) bool {
	x, err1 := os.Stat(a)
	y, err2 := os.Stat(b)
	return err1 == nil && err2 == nil && os.SameFile(x, y)
}

// sameDir says whether a and b name one directory, whether it is there or gone.
// A path that cannot be resolved equals only one left unresolved in the same way.
func sameDir(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	x, _ := install.Resolve(a)
	y, _ := install.Resolve(b)
	return x == y || sameFile(a, b)
}

// asRecorded is given in the spelling of a record of it, for a gone folder typed
// in another letter case, and the recorded folders that may be it, by the reason
// none is taken for it. A record of the typed spelling wins over any other.
func asRecorded(given string, f machine.File, saved relayconf.Saved) (string, map[string]string) {
	var paths []string
	for _, r := range f.Repos {
		dir := filepath.Clean(r.CommonDir)
		if filepath.Base(dir) == ".git" {
			dir = filepath.Dir(dir)
		}
		paths = append(paths, r.Path, dir, filepath.Clean(r.CommonDir))
	}
	for _, r := range saved.Clones {
		paths = append(paths, r.Path)
	}
	x, ok := install.Resolve(given)
	exact := false
	var matches []string
	unsure := map[string]string{}
	for _, p := range paths {
		y, yok := install.Resolve(p)
		switch {
		case p == "" || !ok || !yok:
		case x == y:
			exact = true
		default:
			switch install.SameGone(x, y) {
			case install.CaseIgnored:
				matches = append(matches, y)
			case install.CaseUnknown:
				unsure[y] = "it is not known whether the disk ignores letter case"
			}
		}
	}
	slices.Sort(matches)
	matches = slices.Compact(matches)
	switch {
	case exact:
	case len(matches) == 1:
		return matches[0], unsure
	default:
		for _, y := range matches {
			unsure[y] = "more than one recorded folder differs from it in letter case only"
		}
	}
	return given, unsure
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

// installLockWait is how long install and uninstall wait for a running service
// to let go of a repo; tests shorten it.
var installLockWait = 20 * time.Second

// serverFor fills c.server from machine.json when neither a flag nor the
// variable names one: the server of the repo's record, else, when the config
// file names none, the only server machine.json knows.
func serverFor(c *common, getenv func(string) string, f machine.File, gitDir string) {
	if c.server != "" || getenv("RIGHQ_RELAY_SERVER") != "" {
		return
	}
	only := func(servers []string) bool {
		slices.Sort(servers)
		if servers = slices.Compact(servers); len(servers) != 1 {
			return false
		}
		c.server = servers[0]
		return true
	}
	var recorded []string
	for _, r := range f.Repos {
		if gitDir != "" && filepath.Clean(r.CommonDir) == gitDir {
			recorded = append(recorded, r.Server)
		}
	}
	if only(recorded) {
		return
	}
	if path, err := configPath(*c); err == nil && path != "" {
		if saved, err := relayconf.ReadSaved(path, ""); err == nil && saved.Server != "" {
			return
		}
	}
	only(knownServers(f))
}

// knownServers are the servers machine.json has a login store or an allow rule
// for, not sorted and with repeats.
func knownServers(f machine.File) []string {
	all := slices.Collect(maps.Keys(f.Stores))
	for _, r := range f.Rules {
		if r.Action == machine.ActionAllow {
			all = append(all, r.Server)
		}
	}
	return all
}

// loginServer fills c.server for run, login and logout when no flag, variable
// or config file names one: the only server machine.json knows, with the login
// store recorded for it. With several it says so and returns false; with none,
// loadConf's message stands.
func loginServer(c *common, getenv func(string) string, stderr io.Writer) bool {
	if c.server != "" || getenv("RIGHQ_RELAY_SERVER") != "" {
		return true
	}
	cfgPath, err := configPath(*c)
	if err != nil || cfgPath == "" {
		return true
	}
	if saved, err := relayconf.ReadSaved(cfgPath, ""); err != nil || saved.Server != "" {
		return true
	}
	mpath, err := machinePath(*c)
	if err != nil {
		return true
	}
	f, err := machine.Load(mpath)
	if err != nil {
		return true
	}
	servers := knownServers(f)
	slices.Sort(servers)
	switch servers = slices.Compact(servers); len(servers) {
	case 0:
	case 1:
		c.server = servers[0]
		// The login is in the store recorded with the server, unless one is set.
		if !namesStore(cfgPath) {
			recorded := relayconf.Config{Server: c.server}
			machineStore(&recorded, *c, getenv, f)
			if recorded.Store != "" {
				c.store, c.storeFile = recorded.Store, recorded.StoreFile
			}
		}
	default:
		fmt.Fprintf(stderr, "rig-relay: server: not set, and several are known; give --server with one of: %s\n", strings.Join(servers, ", "))
		return false
	}
	return true
}

// namesStore reports whether config.json names a login store.
func namesStore(path string) bool {
	var f struct{ Store, StoreFile *string }
	b, err := os.ReadFile(path)
	return err == nil && json.Unmarshal(b, &f) == nil && (f.Store != nil || f.StoreFile != nil)
}

// machineStore uses the login store machine.json records for the server, as the
// service does, unless a flag or variable names one.
func machineStore(cfg *relayconf.Config, c common, getenv func(string) string, f machine.File) {
	if c.store != "" || c.storeFile != "" || getenv("RIGHQ_RELAY_STORE") != "" || getenv("RIGHQ_RELAY_STORE_FILE") != "" {
		return
	}
	if m, ok := f.Stores[cfg.Server]; ok {
		cfg.Store, cfg.StoreFile = m.Kind, m.File
	}
}

// recordOf returns the last matching settings. Decide checks every matching
// record and an off record takes precedence.
func recordOf(f machine.File, gitDir, server string) (machine.Repo, bool) {
	for i := len(f.Repos) - 1; i >= 0; i-- {
		if r := f.Repos[i]; r.Server == server && filepath.Clean(r.CommonDir) == gitDir {
			return r, true
		}
	}
	return machine.Repo{}, false
}

// labelAt is the recorded --environment label of the git directory for server;
// with no server, the label its records agree on.
func labelAt(f machine.File, gitDir, server string) string {
	if server != "" {
		r, _ := recordOf(f, filepath.Clean(gitDir), server)
		return r.Environment
	}
	var labels []string
	for _, r := range f.Repos {
		if filepath.Clean(r.CommonDir) == filepath.Clean(gitDir) && r.Environment != "" {
			labels = append(labels, r.Environment)
		}
	}
	if slices.Sort(labels); len(slices.Compact(labels)) == 1 {
		return labels[0]
	}
	return ""
}

// setRecord changes the record of the git directory and server, making one that
// is off if there is none.
func setRecord(f *machine.File, gitDir, server string, change func(*machine.Repo)) {
	i := len(f.Repos) - 1
	for i >= 0 && !(f.Repos[i].Server == server && filepath.Clean(f.Repos[i].CommonDir) == gitDir) {
		i--
	}
	if i < 0 {
		f.Repos = append(f.Repos, machine.Repo{CommonDir: gitDir, Server: server, Move: "moved"})
		i = len(f.Repos) - 1
	}
	change(&f.Repos[i])
}

// turnOn turns the pair on. An off record that names the folder by another path
// goes, so that it holds the folder off no longer; a record with no login takes
// its token entry.
func turnOn(f *machine.File, gitDir, server string) {
	account := ""
	f.Repos = slices.DeleteFunc(f.Repos, func(r machine.Repo) bool {
		alias := !r.On && r.Server == server && filepath.Clean(r.CommonDir) != gitDir && state.SameDir(r.CommonDir, gitDir)
		if alias {
			account = cmp.Or(tokenAccount(r), account)
		}
		return alias
	})
	setRecord(f, gitDir, server, func(r *machine.Repo) { r.On, r.Account = true, cmp.Or(r.Account, account) })
}

// oldTeam is the team an older relay saved for the clone. It had one server, so
// the team counts only at the one that config.json names.
func oldTeam(saved relayconf.Saved, cloneID, server string) string {
	if s, err := relayconf.NormaliseServer(saved.Server); err != nil || s != server {
		return ""
	}
	return saved.Clones[cloneID].Team
}

// defaultTeam is an older relay's default team. It counts at the server
// config.json names; with none named, while no other server is known.
func defaultTeam(saved relayconf.Saved, f machine.File, server string) string {
	known := []string{saved.Server}
	if saved.Server == "" {
		known = knownServers(f)
	}
	for _, k := range known {
		if s, _ := relayconf.NormaliseServer(k); s != server {
			return ""
		}
	}
	return saved.Team
}

// savedTeam is the team known for key: the record's own if it is for that key.
// old, an older relay's, names no key, so it counts only where the record names
// none.
func savedTeam(rec machine.Repo, old, key string) string {
	switch rec.Repo {
	case "":
		return cmp.Or(rec.Team, old)
	case key:
		return rec.Team
	}
	return ""
}

// tokenAccount is the record's entry for a repo token, or "".
func tokenAccount(r machine.Repo) string {
	if strings.HasPrefix(r.Account, "svc:") {
		return r.Account
	}
	return ""
}

func machineRemotes(in []source.Remote) []machine.Remote {
	out := make([]machine.Remote, len(in))
	for i, r := range in {
		out[i] = machine.Remote(r)
	}
	return out
}

// unrecorded is f without the records of the git directory and server, for a
// question about the rules alone.
func unrecorded(f machine.File, gitDir, server string) machine.File {
	f.Repos = slices.DeleteFunc(slices.Clone(f.Repos), func(r machine.Repo) bool {
		return r.Server == server && filepath.Clean(r.CommonDir) == gitDir
	})
	return f
}

// denyRule is the pattern of the first deny rule that covers key.
func denyRule(f machine.File, key string) string {
	for _, r := range f.Rules {
		if r.Action != machine.ActionDeny {
			continue
		}
		one := machine.File{V: f.V, Rules: []machine.Rule{r}}
		if d, err := one.Decide("", "", []machine.Remote{{Keys: []string{key}}}); err == nil && d.Why == machine.Denied {
			return r.Match
		}
	}
	return ""
}

func deniedReason(f machine.File, d machine.Decision, path string) string {
	return fmt.Sprintf("%s by the rule %q in %s", d.Reason(), denyRule(f, d.Key), path)
}

// unrulable is the first remote with a key that no rule for one repo can name
// and no rule of server covers.
func unrulable(f machine.File, server string, remotes []machine.Remote) (name, key string, ok bool) {
	for _, r := range remotes {
		for _, k := range r.Keys {
			if machine.Commands(k, "", "") == nil && f.RuleTeam(server, k) == "" {
				return r.Name, k, true
			}
		}
	}
	return "", "", false
}

// heldReport prints a repo the rules hold as not installed, with why and what
// would settle it, and returns its exit code.
func heldReport(f onboard.Facts, reason string, commands []string, asJSON bool, stdout io.Writer) int {
	r := onboard.NewReport(f)
	r.State, r.Error, r.NextAction = onboard.StateNotInstalled, reason, commands
	printReport(stdout, r, asJSON)
	return onboard.ExitNotInstalled
}

// places is where the clone rule looks for folders.
func places(mpath, cfgPath string, stderr io.Writer) state.Places {
	home, err := os.UserHomeDir()
	if err != nil {
		home = "" // no folder that rig lists is looked at
	}
	return multi.Places(home, mpath, cfgPath, func(dir string, err error) {
		fmt.Fprintf(stderr, "rig-relay: %s cannot be read, so its clone id does not count for another: %v\n", dir, err)
	})
}

// heldByName is v, held if a record of another folder names the login of its id
// at server.
func heldByName(f machine.File, gitDir, server string, v state.Verdict) state.Verdict {
	if v.Standing == state.Owner {
		if other := state.NamedElsewhere(f, gitDir, v.ID, server); other != "" {
			v.Standing, v.Holder = state.Held, other
		}
	}
	return v
}

// heldClone is what is said of a held folder: why, and the command if there is
// one.
func heldClone(mpath, cfgPath, path, gitDir string, v state.Verdict) (string, []string) {
	reason, command := multi.HeldClone(mpath, cfgPath, path, gitDir, v, nil)
	if command == "" {
		return reason, nil
	}
	return reason, []string{command}
}

// lockPair takes the lock of the pair, waiting for a running service that has
// been told to let go.
func lockPair(ctx context.Context, dir *state.Dir) (func() error, error) {
	end := time.Now().Add(installLockWait)
	for {
		unlock, err := dir.Lock()
		if !errors.Is(err, state.ErrLocked) || time.Now().After(end) {
			return unlock, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// installer is what one run of install uses.
type installer struct {
	c              common
	cfg            relayconf.Config
	cfgPath        string
	machine        string // machine.json
	getenv         func(string) string
	stdin          *bufio.Reader
	stdout, stderr io.Writer
	text           io.Writer // stderr with --json, else stdout
	asJSON         bool
	log            *slog.Logger
	svc            install.Machine
	spec           install.MachineSpec
	noServer       bool // no server is known: cfg.Server is a stand-in
	// where is the flags that have a printed command act on the server, store and
	// files of this run.
	where   string
	stopped []migrate.Old // the old services that cannot run
}

func (in *installer) usageErr(format string, a ...any) int {
	return in.exit(2, "install: "+format, a...)
}

func (in *installer) fail(format string, a ...any) int { return in.exit(1, format, a...) }

func (in *installer) exit(code int, format string, a ...any) int {
	msg := fmt.Sprintf(format, a...)
	fmt.Fprintf(in.stderr, "rig-relay: %s\n", msg)
	if in.asJSON {
		errorReport(in.stdout, code, msg)
	}
	return code
}

func (in *installer) env() install.Env {
	return install.Env{Getenv: in.getenv, Stdout: in.text, Stderr: in.stderr, LingerDir: lingerDir}
}

// rules are the allow and deny commands for key, for the files of this run.
func (in *installer) rules(key, team string) []string {
	out := machine.Commands(key, in.cfg.Server, team)
	for i := range out {
		out[i] += multi.ConfigFlag(in.cfgPath)
	}
	return out
}

// repoFlags are what install was told about the repo.
type repoFlags struct {
	repo, invite, remote, team string
	environment                string // pinned by a flag or variable
	fromStart                  bool
	reviewHeads                *bool  // nil keeps what the record has
	again                      string // the flags not in installer.where, for a next step
}

func installCmd(ctx context.Context, args []string, getenv func(string) string, stdin io.Reader, stdout, stderr io.Writer) int {
	var perr bytes.Buffer
	fs := newFlags("install", &perr)
	var c common
	c.register(fs)
	repo := fs.String("repo", ".", "the clone to add")
	scan := fs.String("scan", "", "find the repos under DIR that use rig")
	rigBin := fs.String("rig", "", "path to the rig binary")
	interval := fs.String("interval", "", "time between scans, for every repo")
	environment := fs.String("environment", "", "label for this machine (default: short hostname)")
	fs.String("timer", "", "removed: one service sends every repo")
	inviteFlag := fs.String("invite", "", "an invite; - reads it from stdin")
	remoteFlag := fs.String("remote", "", "git remote for the repo key")
	teamFlag := fs.String("team", "", "team to register the repo with")
	fromStart := fs.Bool("from-start", false, "send the whole feed again")
	reviewHeads := fs.Bool("review-heads", false, "send the heads under review of this repo")
	asJSON := fs.Bool("json", false, "print one JSON document")
	if err := fs.Parse(args); err != nil {
		return echoBuffered(stdout, stderr, &perr, 2, wantsJSON(args))
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	in := &installer{getenv: getenv, stdin: bufio.NewReader(io.LimitReader(stdin, 1<<20)), stdout: stdout, stderr: stderr,
		text: stdout, asJSON: *asJSON, log: slog.New(slog.NewTextHandler(stderr, nil))}
	if *asJSON { // stdout carries exactly one JSON document
		in.text = stderr
	}
	switch {
	case set["timer"]:
		return in.usageErr("--timer is gone: one service sends every repo; --interval sets the time between scans for all of them")
	case fs.NArg() > 0:
		return in.usageErr("unexpected argument")
	case *repo == "":
		return in.usageErr("--repo must not be empty")
	}
	invite := *inviteFlag
	if invite == "" {
		invite = getenv("RIGHQ_RELAY_INVITE")
	}
	// With none of these, install sets up the service and adds no repo.
	withRepo := set["repo"] || set["remote"] || set["team"] || set["from-start"] || set["review-heads"] || invite != ""
	plat, err := install.For(installGOOS)
	if err != nil {
		return in.fail("%v", err)
	}
	var ok bool
	if in.svc, ok = plat.(install.Machine); !ok {
		return in.fail("install is not supported on %s", installGOOS)
	}
	// Before anything is read from the user, written, asked or sent.
	if code, ok := in.oldRelays(ctx); !ok {
		return code
	}
	var absRepo, common string
	if withRepo {
		if absRepo, err = install.CanonicalRepo(*repo); err != nil {
			return in.fail("install: --repo: %v", err)
		}
	}

	var inviteCode string
	if invite != "" {
		if invite == "-" {
			line, err := in.stdin.ReadString('\n')
			if err != nil && err != io.EOF {
				return in.fail("install: read invite: %v", err)
			}
			if invite = strings.TrimSpace(line); invite == "" {
				return in.usageErr("no invite on stdin")
			}
		}
		server, code, err := onboard.ParseInvite(invite)
		if err != nil {
			return in.usageErr("%v", err)
		}
		c.server, inviteCode = server, code
	}

	if in.cfgPath, err = configPath(c); err != nil {
		return in.fail("install: --config: %v", err)
	}
	if in.cfgPath == "" {
		return in.fail("install: no config file location; give --config")
	}
	if in.machine, err = machinePath(c); err != nil {
		return in.fail("install: %v", err)
	}
	mf, err := machine.Load(in.machine)
	if err != nil {
		return in.fail("install: %v", err)
	}
	if withRepo {
		if common, err = (source.Runner{Repo: absRepo}).CommonDir(ctx); err != nil {
			return in.fail("install: %v", err)
		}
	}
	serverFor(&c, getenv, mf, common)
	if !withRepo && c.server == "" {
		// The service takes each repo's server from the rules; loadConf needs one.
		if saved, err := relayconf.ReadSaved(in.cfgPath, ""); getenv("RIGHQ_RELAY_SERVER") == "" && (err != nil || saved.Server == "") {
			c.server, in.noServer = "http://localhost", true
		}
	}
	var lerr bytes.Buffer
	o := relayconf.Overrides{Rig: *rigBin, Interval: *interval, Environment: *environment}
	in.keepService(&o)
	cfg, code := loadConf(c, o, getenv, &lerr)
	if code != 0 {
		return echoBuffered(stdout, stderr, &lerr, code, *asJSON)
	}
	machineStore(&cfg, c, getenv, mf)
	in.c, in.cfg = c, cfg
	defer in.listStopped(ctx) // after the run, by the rules it leaves
	if !in.noServer {
		in.where = " --server " + shellQuote(cfg.Server)
	}
	store := machine.Store{Kind: cfg.Store}
	if cfg.Store == "file" {
		store.File = cfg.StoreFile
	}
	flags := multi.StoreFlags(in.cfgPath, store)
	// One that was named here may not be the one recorded for the server, which
	// a command with no store flag takes.
	if named := c.store + c.storeFile + getenv("RIGHQ_RELAY_STORE") + getenv("RIGHQ_RELAY_STORE_FILE"); flags == "" && named != "" {
		flags = " --store " + store.Kind
		if store.File != "" {
			flags += " --store-file " + shellQuote(store.File)
		}
	}
	in.where += flags + multi.ConfigFlag(in.cfgPath)
	if cfg.EnvironmentSource == "none" {
		fmt.Fprintln(in.text, "environment: none")
	} else {
		from := map[string]string{"flag": "flag", "env": "RIGHQ_RELAY_ENVIRONMENT", "config": "config", "hostname": "hostname"}[cfg.EnvironmentSource]
		fmt.Fprintf(in.text, "environment: %s (from %s)\n", cfg.Environment, from)
	}

	// The service carries the resolved settings, so it never depends on this
	// shell's environment or XDG directories.
	var rigPath string
	if o.Rig != "" { // the flag, or the installed service's
		if rigPath, err = filepath.Abs(o.Rig); err != nil {
			return in.fail("install: --rig: %v", err)
		}
	} else if rigPath, err = exec.LookPath(cfg.Rig); err != nil {
		return in.fail("rig not found in PATH; pass --rig")
	} else if rigPath, err = filepath.Abs(rigPath); err != nil {
		return in.fail("install: %v", err)
	}
	self, err := os.Executable()
	if err == nil {
		self, err = filepath.EvalSymlinks(self)
	}
	if err != nil {
		return in.fail("install: locate rig-relay: %v", err)
	}
	// It is recorded and sent with every event.
	if err := install.CheckPath(cfg.Environment); err != nil {
		return in.fail("install: --environment: %v", err)
	}
	in.spec = install.MachineSpec{RigRelay: self, Rig: rigPath, Config: in.cfgPath, Interval: cfg.Interval.String(), Path: getenv("PATH")}

	if *scan != "" {
		if err := in.scan(ctx, *scan); err != nil {
			return in.fail("install: --scan: %v", err)
		}
	}
	if !withRepo {
		return in.serviceOnly(ctx)
	}
	// The other flags a next step repeats, with a path as this run read it.
	again := ""
	fs.Visit(func(f *flag.Flag) {
		v := f.Value.String()
		switch f.Name {
		case "repo", "invite", "json", "scan", "from-start", "server", "config", "store", "store-file":
			return
		case "rig":
			v = rigPath
		case "review-heads":
			// A switch takes no second word.
			again += " --review-heads=" + v
			return
		}
		again += " --" + f.Name + " " + shellQuote(v)
	})
	var heads *bool
	if set["review-heads"] {
		heads = reviewHeads
	}
	return in.addRepo(ctx, common, repoFlags{
		reviewHeads: heads,
		repo:        absRepo, invite: inviteCode, remote: *remoteFlag, team: *teamFlag,
		environment: pinnedEnvironment(cfg), fromStart: *fromStart, again: again,
	})
}

// keepService fills o with the rig and interval of the installed service, for
// each that no flag, variable or config names: they are every repo's.
func (in *installer) keepService(o *relayconf.Overrides) {
	old, ok := in.svc.InstalledMachine(in.env())
	if !ok {
		return
	}
	var file struct{ Rig, Interval *string }
	if b, err := os.ReadFile(in.cfgPath); err == nil {
		_ = json.Unmarshal(b, &file) // loadConf reports a bad file
	}
	if o.Rig == "" && in.getenv("RIGHQ_RELAY_RIG") == "" && file.Rig == nil {
		if _, err := exec.LookPath(old.Rig); err == nil {
			o.Rig = old.Rig
		}
	}
	if o.Interval == "" && in.getenv("RIGHQ_RELAY_INTERVAL") == "" && file.Interval == nil {
		o.Interval = old.Interval
	}
}

// serviceOnly sets up and starts the service and adds no repo.
func (in *installer) serviceOnly(ctx context.Context) int {
	if err := in.svc.InstallMachine(ctx, in.spec, in.env()); err != nil {
		return in.fail("install: %v", err)
	}
	next := "rig relay install --repo DIR" + in.where
	if !in.asJSON {
		fmt.Fprintf(in.stdout, "no repo was added; add one with: %s\n", next)
		return 0
	}
	s, _ := in.svc.StatusMachine(ctx, in.env()) // just installed
	printReport(in.stdout, onboard.Report{State: onboard.StateReady, Credential: onboard.Credential{State: "unknown"},
		Service: onboard.ServiceState{Installed: true, Running: s.Running}, NextAction: []string{next}}, true)
	return 0
}

// scan records the repos under root that use rig, and says which the rules let
// the service send.
func (in *installer) scan(ctx context.Context, root string) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	found, err := repos.Scan(ctx, root, filepath.Join(home, ".rig", "repos"))
	if err != nil && len(found) == 0 {
		return err
	}
	if err != nil {
		fmt.Fprintf(in.stderr, "rig-relay: install: --scan: %v\n", err)
	}
	f, err := machine.Load(in.machine)
	if err != nil {
		return err
	}
	for _, r := range found {
		path, err := repos.PathFor(ctx, r.CommonDir, "")
		if err != nil {
			fmt.Fprintf(in.text, "held: %s: %v\n", r.CommonDir, err)
			continue
		}
		remotes, err := source.Runner{Repo: path}.Remotes(ctx)
		if err != nil {
			fmt.Fprintf(in.text, "held: %s: %v\n", path, err)
			continue
		}
		allowed, err := f.Servers(r.CommonDir, machineRemotes(remotes))
		if err != nil {
			return err
		}
		switch {
		case r.Temporary:
			// in.cfg.Server is a stand-in with no server: then the only label.
			server := in.cfg.Server
			if in.noServer {
				server = ""
			}
			fmt.Fprintf(in.text, "held: %s: a temporary repo is added only with: rig relay install --repo %s%s%s\n",
				path, shellQuote(path), in.where, multi.EnvironmentFlag(labelAt(f, r.CommonDir, server)))
		case len(allowed) == 0:
			d, err := f.Decide(r.CommonDir, "", machineRemotes(remotes))
			if err != nil {
				return err
			}
			// With no server, Decide cannot see that a rule's server is turned off.
			off, at, err := turnedOff(f, r.CommonDir, machineRemotes(remotes))
			if err != nil {
				return err
			}
			if d.Why == machine.NoRule && at != "" {
				d = off
			}
			fmt.Fprintf(in.text, "held: %s: %s\n", path, d.Reason())
			if at != "" && d.Why == off.Why {
				if off.Why == machine.OffElsewhere {
					if c := machine.Commands(off.Key, at, f.RuleTeam(at, off.Key)); c != nil {
						fmt.Fprintf(in.text, "next: %s%s\n", c[0], multi.ConfigFlag(in.cfgPath))
					}
				}
				fmt.Fprintf(in.text, "next: %s\n", multi.InstallCommand(in.cfgPath, path, at, labelAt(f, r.CommonDir, at), f.Stores[at])+multi.ConfigFlag(in.cfgPath))
			}
			if d.Why == machine.NoRule {
				server := in.cfg.Server
				if in.noServer {
					server = ""
				}
				for _, cmd := range machine.Commands(d.Key, server, "") {
					fmt.Fprintf(in.text, "next: %s%s\n", cmd, multi.ConfigFlag(in.cfgPath))
				}
			}
		default:
			for _, a := range allowed {
				fmt.Fprintf(in.text, "found: %s: the service sends it to %s\n", path, a.Server)
			}
		}
	}
	return nil
}

// turnedOff is the first server of an allow rule that the repo is held from
// because it was turned off, and why; at is "" if there is none.
func turnedOff(f machine.File, gitDir string, remotes []machine.Remote) (d machine.Decision, at string, err error) {
	for _, r := range f.Rules {
		if r.Action != machine.ActionAllow {
			continue
		}
		one, err := f.Decide(gitDir, r.Server, remotes)
		if err != nil {
			return d, "", err
		}
		if one.Why == machine.OffElsewhere {
			return one, r.Server, nil
		}
		if one.Why == machine.TurnedOff && at == "" {
			d, at = one, r.Server
		}
	}
	return d, at, nil
}

// addRepo adds one repo: sign in, rules, join, one sync, then the service.
func (in *installer) addRepo(ctx context.Context, common string, fl repoFlags) int {
	cfg, server, absRepo := in.cfg, in.cfg.Server, fl.repo
	st, err := openStore(cfg)
	if err != nil {
		if cfg.Store != "file" {
			return in.fail("install: open credential store: %v; use --store file", err)
		}
		return in.fail("install: open credential store: %v", err)
	}
	mf, err := machine.Load(in.machine)
	if err != nil {
		return in.fail("install: %v", err)
	}
	saved, err := relayconf.ReadSaved(in.cfgPath, "")
	if err != nil {
		return in.fail("install: %v", err)
	}
	prior, _ := recordOf(mf, common, server)
	// Whose the clone id is, before anything is asked or recorded. An owner's
	// claim is written.
	v := state.Settle(ctx, places(in.machine, in.cfgPath, in.stderr), common)
	if v.Standing == state.Unknown {
		return in.fail("install: %v", v.Err)
	}
	// What an older relay saved for this clone is still read.
	cloneID, _ := state.NewReader(common, server).CloneID()
	oldID := cloneID // before one is made
	legacy := saved.Clones[cloneID]
	runner := source.Runner{Repo: absRepo, Stderr: in.stderr}
	explicit := cmp.Or(fl.remote, prior.Remote, legacy.Remote)
	remote, err := source.ResolveRemote(ctx, absRepo, explicit)
	if err != nil {
		return in.usageErr("%v", err)
	}
	runner.Remote = remote
	repoKey, err := runner.RepoKey(ctx)
	if err != nil {
		return in.usageErr("%v", err)
	}

	f := onboard.Facts{Command: onboard.CmdInstall, Now: time.Now(), Server: server, Repo: repoKey, Dir: absRepo}
	// again completes an install step, so that it does what this run was told to.
	again := func(step string, fromStart bool) string {
		if fromStart && fl.fromStart && !strings.HasSuffix(step, " --from-start") {
			step += " --from-start"
		}
		return step + in.where + fl.again
	}
	finish := func(errMsg string, extra ...string) int {
		if lt, ok := state.NewReader(common, server).LastAck(); ok {
			f.LastAck = lt
		}
		if len(extra) == 0 {
			for _, step := range onboard.Derive(f).NextAction {
				if strings.HasPrefix(step, "rig relay install") {
					step = again(step, !f.CheckpointAtHead)
				}
				extra = append(extra, step)
			}
		}
		return report(f, errMsg, extra, in.asJSON, in.stdout)
	}

	found, err := runner.Remotes(ctx)
	if err != nil {
		return in.fail("install: %v", err)
	}
	remotes := machineRemotes(found)
	// A key that is no rule's pattern can never be allowed: held before the
	// sign-in. A deny rule still names itself, at step 2.
	if name, key, bad := unrulable(mf, server, remotes); bad {
		d, err := unrecorded(mf, common, server).Decide(common, server, remotes)
		if err != nil {
			return in.fail("install: %v", err)
		}
		_, f.Cred, _ = devCredential(ctx, st, server, f.Now)
		if d.Why != machine.Denied {
			return heldReport(f, fmt.Sprintf("remote %q: %q cannot have an allow rule: rules need host/owner/name or host/name", name, key), nil, in.asJSON, in.stdout)
		}
		return heldReport(f, deniedReason(mf, d, in.machine), nil, in.asJSON, in.stdout)
	}

	// Unless its own record names its login, the join would write into the one
	// that another folder's record names.
	if prior.Account != svcAccount(server, v.ID) {
		v = heldByName(mf, common, server, v)
	}
	if v.Standing == state.Held {
		d, err := unrecorded(mf, common, server).Decide(common, server, remotes)
		if err != nil {
			return in.fail("install: %v", err)
		}
		switch d.Why { // what the rules hold shows as ever
		case machine.Denied:
			return heldReport(f, deniedReason(mf, d, in.machine), nil, in.asJSON, in.stdout)
		case machine.Unusable:
			return heldReport(f, d.Reason(), nil, in.asJSON, in.stdout)
		}
		reason, commands := heldClone(in.machine, in.cfgPath, absRepo, common, v)
		return heldReport(f, reason, commands, in.asJSON, in.stdout)
	}

	// Step 1: sign in.
	var tokens client.TokenSource
	var flush func(context.Context) error
	var inviteTeam string
	stored := machine.Store{Kind: cfg.Store}
	if cfg.Store == "file" {
		stored.File = cfg.StoreFile
	}
	// record notes the store for the service and touches the marker.
	record := func() error {
		if err := login.Record(in.machine, server, stored); err != nil {
			return err
		}
		return login.Touch(in.machine)
	}
	if fl.invite != "" {
		rd, err := hqClient(server, nil).Redeem(ctx, fl.invite)
		if err != nil {
			if status, _ := apiStatus(err); errors.Is(err, onboard.ErrUnreachable) || status >= 500 {
				// HQ did not answer: report the stored developer credential as it stands.
				_, f.Cred, _ = devCredential(ctx, st, server, f.Now)
				next := again("rig relay install --repo "+shellQuote(absRepo)+" --invite -", true)
				return syncFailed(f, onboard.Redact(err.Error(), fl.invite), next, in.asJSON, in.stdout)
			}
			f.Cred = onboard.CredRejected
			if status, code := apiStatus(err); status == http.StatusConflict && code == "MODE_UNSUPPORTED" {
				return finish(onboard.Redact(err.Error(), fl.invite), "rig-relay login --device --issuer URL --client-id ID"+in.where)
			}
			return finish(onboard.Redact(err.Error(), fl.invite))
		}
		b, _ := json.Marshal(credential{Kind: "bearer", Token: rd.Token, ExpiresAt: rd.ExpiresAt})
		if err := st.Set(ctx, server, string(b)); err != nil {
			return in.fail("install: store credential: %s (the invite is used up; ask for a new one)", onboard.Redact(err.Error(), rd.Token, fl.invite))
		}
		inviteTeam, tokens = rd.Team, staticToken(rd.Token)
		f.Cred, f.CredExpires = onboard.CredOK, rd.ExpiresAt
	} else {
		cred, cs, err := devCredential(ctx, st, server, f.Now)
		if err != nil {
			if cfg.Store != "file" {
				return in.fail("install: read credential for %s: %v; use --store file", server, err)
			}
			return in.fail("install: read credential for %s: %v", server, err)
		}
		f.Cred, f.CredExpires = cs, cred.ExpiresAt
		if cs != onboard.CredOK {
			return finish("")
		}
		if tokens, flush, err = tokenSource(st, server, cred, in.log); err != nil {
			f.Cred = onboard.CredRejected
			return finish("")
		}
		limitLockWait(tokens)
	}
	defer func() { flushTokens(flush, in.log) }()
	if err := record(); err != nil {
		return in.fail("install: %v", err)
	}
	hq := hqClient(server, tokens.Token)
	// apiErr maps an HQ failure on the developer credential to a state, or exit 1.
	apiErr := func(what string, err error) int {
		if status, _ := apiStatus(err); hqFailure(&f, err) {
			return finish("")
		} else if status == http.StatusForbidden && what == "me" {
			f.Cred = onboard.CredNoRead
			return finish("")
		}
		return in.fail("install: %s: %v", what, err)
	}

	// Step 2: the rules.
	d, err := unrecorded(mf, common, server).Decide(common, server, remotes)
	if err != nil {
		return in.fail("install: %v", err)
	}
	switch d.Why {
	case machine.Denied:
		return heldReport(f, deniedReason(mf, d, in.machine), nil, in.asJSON, in.stdout)
	case machine.Unusable:
		return heldReport(f, d.Reason(), nil, in.asJSON, in.stdout)
	}
	// The team: the flag, the record, the invite, the rules, the saved default,
	// else the only one.
	team := cmp.Or(fl.team, savedTeam(prior, oldTeam(saved, oldID, server), repoKey), inviteTeam)
	if team == "" {
		team = mf.RuleTeam(server, repoKey)
	}
	if team == "" {
		team = defaultTeam(saved, mf, server)
	}
	if team == "" {
		me, err := hq.Me(ctx, "")
		if err != nil {
			return apiErr("me", err)
		}
		if !contains(me.Scopes, "rig.read") {
			f.Cred, f.Me = onboard.CredNoRead, &me
			return finish("")
		}
		switch len(me.Teams) {
		case 1:
			team = me.Teams[0]
		case 0:
			return in.usageErr("you are in no team; give --team")
		default:
			return in.usageErr("you are in several teams (%s); choose one with --team", strings.Join(me.Teams, ", "))
		}
	}
	f.Team = team

	// Each other remote that no rule covers is asked about.
	var others []string
	why := map[string]string{} // of each of others
	for _, r := range remotes {
		for _, key := range r.Keys {
			one, err := unrecorded(mf, common, server).Decide(common, server, []machine.Remote{{Name: r.Name, Keys: []string{key}}})
			if err != nil {
				return in.fail("install: %v", err)
			}
			// A key that no rule can name is allowed by its owner's, or not at all.
			covered := one.Allowed || machine.Commands(key, "", "") == nil && mf.RuleTeam(server, key) != ""
			if key != repoKey && !covered && !slices.Contains(others, key) {
				others = append(others, key)
				why[key] = fmt.Sprintf("no allow rule for %q", key)
				if one.Why == machine.OffElsewhere {
					why[key] = fmt.Sprintf("the repo was turned off, so a rule for an owner or for another clone does not send %q", key)
				}
				fmt.Fprintf(in.stderr, "rig-relay: install: remote %q: %s\n", r.Name, why[key])
			}
		}
	}
	yes := true
	if len(others) > 0 {
		quoted := make([]string, len(others))
		for i, k := range others {
			quoted[i] = strconv.Quote(k)
		}
		fmt.Fprintf(in.stderr, "allow %s for %s too, and send this repo? [y/N] ", strings.Join(quoted, ", "), server)
		line, _ := in.stdin.ReadString('\n')
		answer := strings.ToLower(strings.TrimSpace(line))
		yes = answer == "y" || answer == "yes"
	}
	dir, err := state.Open(common, server)
	if err != nil {
		return in.fail("install: %v", err)
	}
	if cloneID, err = dir.CloneID(); err != nil {
		return in.fail("install: %v", err)
	}
	path, err := repos.PathFor(ctx, common, prior.Path)
	if err == nil && sameFile(path, common) {
		// A bare repo, or one with no main worktree: the worktree given serves.
		path, err = repos.PathFor(ctx, common, absRepo)
	}
	if err != nil {
		return in.fail("install: %v", err)
	}
	// Step 3 is in the same write as the rules: a running service must not join
	// the repo by itself meanwhile.
	var had bool
	err = machine.Update(in.machine, func(m *machine.File) error {
		prior, had = recordOf(*m, common, server)
		// The rules are for this folder: no other one that is off may be sent by
		// them, and this one is turned on at step 5.
		if machine.Commands(repoKey, "", "") != nil || m.RuleTeam(server, repoKey) == "" {
			if err := m.AllowFolder(repoKey, server, team, common); err != nil {
				return err
			}
		}
		if !yes {
			return nil
		}
		for _, k := range others {
			if err := m.AllowFolder(k, server, team, common); err != nil {
				return err
			}
		}
		setRecord(m, common, server, func(r *machine.Repo) {
			r.On, r.Repo, r.Team = false, repoKey, team
			r.Path = cmp.Or(r.Path, path)
		})
		return nil
	})
	if err != nil {
		return in.fail("install: %v", err)
	}
	if !yes {
		var commands, reasons []string
		for _, k := range others {
			commands = append(commands, in.rules(k, team)...)
			reasons = append(reasons, why[k])
		}
		return heldReport(f, strings.Join(reasons, "; "), commands, in.asJSON, in.stdout)
	}

	// restore puts the pair back as it was. A token stored meanwhile stays
	// recorded, so that uninstall can revoke it.
	done, minted := false, ""
	restore := func() {
		err := machine.Update(in.machine, func(m *machine.File) error {
			if had || minted != "" {
				setRecord(m, common, server, func(r *machine.Repo) {
					if had {
						*r = prior
					}
					r.Account = cmp.Or(minted, r.Account)
				})
				return nil
			}
			m.Repos = unrecorded(*m, common, server).Repos
			return nil
		})
		if err != nil {
			fmt.Fprintf(in.stderr, "rig-relay: install: put the repo back as it was: %v\n", err)
		}
	}
	unlock, err := lockPair(ctx, dir)
	if err != nil {
		restore()
		if errors.Is(err, state.ErrLocked) {
			return in.fail("install: another relay is running for this clone")
		}
		return in.fail("install: lock: %v", err)
	}
	var once sync.Once
	release := func() {
		once.Do(func() {
			if err := unlock(); err != nil {
				in.log.Error("release lock", "err", err)
			}
		})
	}
	defer release()
	defer func() {
		if !done {
			restore()
		}
	}()

	// Step 4: join with a new token, and sync once.
	var held string // why the gate last refused
	var heldCommands []string
	gate := func(ctx context.Context) (string, error) {
		now, err := runner.Remotes(ctx)
		if err != nil {
			return "", err
		}
		m, err := machine.Load(in.machine)
		if err != nil {
			return "", err
		}
		// The record is off while install works, which must not hold it, nor may
		// another server's where no rule can name the repo.
		m = unrecorded(m, common, server)
		m.Repos = append(m.Repos, machine.Repo{CommonDir: common, Server: server, On: true})
		d, err := m.Decide(common, server, machineRemotes(now))
		if err != nil {
			return "", err
		}
		if !d.Allowed {
			held, heldCommands = d.Reason(), nil
			switch d.Why {
			case machine.Denied:
				held = fmt.Sprintf("%s by the rule %q in %s", held, denyRule(m, d.Key), in.machine)
			case machine.NoRule:
				heldCommands = in.rules(d.Key, team)
			}
			return "", errors.New(d.Reason())
		}
		key, err := runner.RepoKey(ctx)
		if err != nil {
			return "", err
		}
		return key, state.Still(common, cloneID)
	}
	res, err := join.Join(ctx, join.Request{
		Client: &onboard.Client{Server: server, HTTP: &http.Client{Timeout: 30 * time.Second}, Token: tokens.Token, Gate: gate},
		Repo:   repoKey, CloneID: cloneID, Store: st, Account: tokenAccount(prior), NewToken: true,
		Team: func(string, onboard.Me) (string, error) { return team, nil },
	})
	if res.Minted {
		if minted = res.Account; minted == "" {
			minted = cmp.Or(tokenAccount(prior), svcAccount(server, cloneID))
		}
	}
	if err != nil {
		if hqFailure(&f, err) {
			return finish("")
		}
		return in.fail("install: %v", err)
	}
	f.Me, f.RegistrationAttempted = res.Me, res.RegistrationAttempted
	switch res.Status {
	case join.SignIn:
		f.Cred = res.Cred
		return finish("")
	case join.Unreachable:
		f.Unreachable = res.Unreachable
		return finish("")
	case join.NoAccess:
		switch {
		case res.Cred == onboard.CredNoRead:
			f.Cred = res.Cred
		case res.MintRefused:
			f.MintRefused = true
		case res.Refused != nil:
			return in.fail("install: %v", res.Refused)
		default:
			return in.fail("install: the server gives no access to the repo (mode %q)", res.Me.Mode)
		}
		return finish("")
	}
	ready := res.Status == join.Ready
	account := ""
	if ready {
		account = res.Account
	}
	err = machine.Update(in.machine, func(m *machine.File) error {
		setRecord(m, common, server, func(r *machine.Repo) {
			r.Repo, r.Path, r.Team, r.Remote, r.Environment, r.Move = repoKey, path, team, explicit, fl.environment, "moved"
			r.Account = cmp.Or(account, r.Account)
			if fl.reviewHeads != nil {
				r.ReviewHeads = *fl.reviewHeads
			}
		})
		return nil
	})
	if err != nil {
		return in.fail("install: %v", err)
	}
	if res.UnrevokedID != "" {
		fmt.Fprintf(in.stderr, "rig-relay: install: the previous service token %s was not revoked: %s\nrevoke it with: rig-hq admin token revoke %s\n", res.UnrevokedID, res.UnrevokedError, res.UnrevokedID)
	}
	if strings.HasPrefix(account, "svc:") {
		f.ServiceTokenPresent, f.ServiceTokenExpires = res.TokenPresent, res.TokenExpires
	}
	if ready {
		sync := tokens
		if strings.HasPrefix(account, "svc:") {
			cred, err := readCredential(ctx, st, account)
			if err != nil {
				return in.fail("install: read service token: %v", err)
			}
			sync = staticToken(cred.Token)
		}
		rc := runRelay(ctx, relayRun{
			cfg: cfg, cfgPath: in.cfgPath, repo: absRepo, remote: remote, tokens: sync, gate: gate, locked: true,
			once: true, fromStart: fl.fromStart, failFast: true, log: in.log, stderr: in.stderr,
		})
		if rc != 0 {
			f.SyncFailed, f.SyncError = true, "the foreground sync did not finish; see the log above"
		} else {
			f.CheckpointAtHead = true
		}
	} else if fl.fromStart {
		if err := dir.Reset(); err != nil {
			return in.fail("install: %v", err)
		}
	}

	// Step 5: turn the pair on, let go of it and have the service run.
	err = machine.Update(in.machine, func(m *machine.File) error {
		turnOn(m, common, server)
		return nil
	})
	if err != nil {
		return in.fail("install: %v", err)
	}
	done = true
	release()
	// Before the service reads the login; the deferred one saves a later renewal.
	flushTokens(flush, in.log)
	if err := in.svc.InstallMachine(ctx, in.spec, in.env()); err != nil {
		return in.fail("install: %v", err)
	}
	f.ServiceInstalled = true
	// Just installed: Running stays false if the service manager is unreachable.
	if s, err := in.svc.StatusMachine(ctx, in.env()); err == nil {
		f.ServiceRunning = s.Running
	}

	hq.Gate = gate // this request names the repo too
	me, err := hq.Me(ctx, repoKey)
	if err != nil {
		if errors.Is(err, onboard.ErrHeld) {
			return heldReport(f, cmp.Or(held, err.Error()), heldCommands, in.asJSON, in.stdout)
		}
		if hqFailure(&f, err) {
			return finish("")
		}
		return in.fail("install: me: %v", err)
	}
	f.Me = &me
	if me.Repo != nil && me.Repo.State == "registered_empty" {
		n, err := localEvents(ctx, source.Runner{Bin: cfg.Rig, Repo: absRepo, Remote: remote}, state.NewReader(common, server).CursorPath(), true)
		switch {
		case err == nil:
			f.LocalEvents = n
		case !f.SyncFailed: // a failed sync outranks a failed scan
			return in.fail("install: count local events: %v", err)
		}
	}
	return finish("")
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
