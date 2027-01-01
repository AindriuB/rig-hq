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
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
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

// recordOf is the last record of the git directory and server, as the decision
// reads them.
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
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	if set["repo"] && *repo == "" {
		fmt.Fprintln(stderr, "rig-relay: uninstall: --repo must not be empty")
		return 2
	}
	plat, err := install.For(installGOOS)
	if err != nil {
		fmt.Fprintf(stderr, "rig-relay: %v\n", err)
		return 1
	}
	env := install.Env{Getenv: getenv, Stdout: stdout, Stderr: stderr, LingerDir: lingerDir}
	if !set["repo"] {
		svc, ok := plat.(install.Machine)
		if !ok {
			fmt.Fprintf(stderr, "rig-relay: uninstall is not supported on %s\n", installGOOS)
			return 1
		}
		return removeService(ctx, svc, c, env, stdout, stderr)
	}
	svc, ok := plat.(install.Machine)
	if !ok {
		fmt.Fprintf(stderr, "rig-relay: uninstall is not supported on %s\n", installGOOS)
		return 1
	}
	return uninstallRepo(ctx, svc, c, *repo, getenv, stdout, stderr)
}

// removeService stops and removes the one service and says what stays.
func removeService(ctx context.Context, svc install.Machine, c common, env install.Env, stdout, stderr io.Writer) int {
	fail := func(err error) int {
		fmt.Fprintf(stderr, "rig-relay: uninstall: %v\n", err)
		return 1
	}
	s, err := svc.StatusMachine(ctx, env)
	if err != nil {
		return fail(err)
	}
	if s.Installed {
		if err := svc.DisableMachine(ctx, env); err != nil {
			return fail(err)
		}
	}
	if err := svc.RemoveMachine(ctx, env); err != nil {
		return fail(err)
	}
	mpath, err := machinePath(c)
	if err != nil {
		return fail(err)
	}
	f, err := machine.Load(mpath)
	if err != nil {
		return fail(err)
	}
	fmt.Fprintf(stdout, "kept: settings: %s\n", mpath)
	for _, server := range slices.Sorted(maps.Keys(f.Stores)) {
		where := "the keychain"
		if st := f.Stores[server]; st.Kind == "file" {
			where = st.File
		}
		fmt.Fprintf(stdout, "kept: tokens of %s: %s\n", server, where)
	}
	var cursors []string
	for _, r := range f.Repos {
		cursors = append(cursors, filepath.Join(r.CommonDir, "rig-relay"))
	}
	slices.Sort(cursors)
	for _, dir := range slices.Compact(cursors) {
		fmt.Fprintf(stdout, "kept: cursors: %s\n", dir)
	}
	return 0
}

// repoRecords are the records of a clone: by git directory, or for a clone that
// git no longer finds, by the path they name.
func repoRecords(f machine.File, gitDir, given string) []machine.Repo {
	var out []machine.Repo
	for _, r := range f.Repos {
		var is bool
		if gitDir != "" {
			is = sameDir(r.CommonDir, gitDir)
		} else {
			is = sameDir(r.Path, given) || sameDir(r.CommonDir, given) || sameDir(r.CommonDir, filepath.Join(given, ".git"))
		}
		if is {
			out = append(out, r)
		}
	}
	return out
}

// offDir is the git directory to record as off: the one git found. For a clone
// that is away and that only config.json knows, it is the usual one of its path,
// so that no rule sends it when the folder is back.
func offDir(gitDir, given string, id identity, records []machine.Repo, saved relayconf.Saved) string {
	if gitDir != "" || id.cause != nil || len(records) > 0 {
		return gitDir
	}
	for _, r := range saved.Clones {
		if sameDir(r.Path, given) {
			dir, ok := install.Resolve(given)
			if !ok {
				dir = given // Join would clean what is unresolved
			}
			return filepath.Join(dir, ".git")
		}
	}
	return ""
}

// target is a login entry that uninstall looks at.
type target struct{ server, cid, account string }

// settings are those of a server: without them nothing can be learnt about K.
type settings struct {
	cause error
	cfg   relayconf.Config
	st    secret.Store
}

// accountClone is the clone id in a repo token's account.
func accountClone(account string) string {
	cid, _, _ := strings.Cut(strings.TrimPrefix(account, "svc:"), "@")
	return cid
}

// entryState is what the store has under an account, against a saved id.
type entryState int

const (
	entryHolds entryState = iota
	entryAnother
	entryMissing
	entryUnreadable
)

// liveness says whether a repo uses a login.
type liveness int

const (
	liveNo liveness = iota
	liveYes
	liveUnknown
)

// fate is what becomes of a saved token id.
type fate int

const (
	fateWithEntry fate = iota // revoked, and cleared, with an entry of the folder
	fateAskHome
	fatePrint
	fateList // another folder's
	fateSilent
)

// fateOf decides it, the first case that holds. home is the entry at home,
// wEntryHolds that an entry of the folder being revoked holds the id, and
// holderLive whether a live entry does, which counts with no saved server.
func fateOf(ours, savedServer, wEntryHolds bool, home entryState, homeLive, holderLive liveness) fate {
	switch {
	case wEntryHolds:
		return fateWithEntry
	case savedServer && homeLive == liveYes, !savedServer && holderLive == liveYes:
		return fateSilent
	case !ours:
		return fateList
	case homeLive == liveUnknown, holderLive == liveUnknown, homeLive == liveYes:
		return fatePrint
	case savedServer && (home == entryHolds || home == entryAnother):
		return fateWithEntry
	}
	return fateAskHome
}

// uninstallRepo turns the repo off for its servers and revokes its tokens.
func uninstallRepo(ctx context.Context, svc install.Machine, c common, repo string, getenv func(string) string, stdout, stderr io.Writer) int {
	absRepo, err := install.AbsRepo(repo)
	if err != nil {
		fmt.Fprintf(stderr, "rig-relay: uninstall: --repo: %v; nothing was changed\n", err)
		return 1
	}
	given := absRepo
	id := identify(ctx, absRepo)
	gitDir := id.common
	cfgPath, perr := configPath(c)
	var saved relayconf.Saved
	var serr error
	if perr == nil && cfgPath != "" {
		saved, serr = relayconf.ReadSaved(cfgPath, "")
	}
	// again is this uninstall for the repo at path, from any folder.
	again := func(path string) string {
		out := "rig-relay uninstall --repo " + shellQuote(path) + multi.ConfigFlag(cfgPath)
		file, err := canonicalPath(c.storeFile)
		if err != nil {
			file = c.storeFile
		}
		for _, f := range [][2]string{{"--server", c.server}, {"--store", c.store}, {"--store-file", file}} {
			if f[1] != "" {
				out += " " + f[0] + " " + shellQuote(f[1])
			}
		}
		return out
	}
	revoked := map[string]bool{} // by account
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

	// Step 1: off for good, before any token is revoked.
	var mf machine.File
	mpath, merr := machinePath(c)
	if merr == nil {
		mf, merr = machine.Load(mpath)
	}
	absRepo, unsure := asRecorded(absRepo, mf, saved)
	given = absRepo
	// While an old relay may still send the repo nothing is turned off and no
	// login ends.
	old, err := oldServices(ctx, svc, install.Env{Getenv: getenv, Stdout: io.Discard, Stderr: io.Discard})
	if err != nil {
		fmt.Fprintf(stderr, "rig-relay: uninstall: nothing was changed and no login was ended: the old relay services cannot be read, so it is not known whether one still sends %s: %v\n", given, err)
		return 1
	}
	ofPath := repoRecords(mf, gitDir, given)
	if running, unread := senders(ctx, old, gitDir, given, ofPath, id.cause); len(running)+len(unread) > 0 {
		what := "is still sent by an old relay"
		if len(running) == 0 {
			what = "may still be sent by an old relay"
		}
		fmt.Fprintf(stderr, "rig-relay: uninstall: nothing was changed and no login was ended: %s %s:\n%sStop it with its commands, then run again:\n%s\n",
			given, what, unsureText(sortedOld(running, unread)), again(given))
		return 1
	}
	// Whose the clone id of the folder is. No claim is written. A login ends only
	// for an owner; a folder that is gone has no id.
	var v state.Verdict
	switch {
	case gitDir == "":
		v.Standing = state.Owner
	case merr != nil:
		v.Err = merr
	default:
		v = state.Look(ctx, places(mpath, cfgPath, stderr), gitDir)
		id.cloneID = cmp.Or(id.cloneID, v.ID) // also with no id file
	}
	for _, p := range slices.Sorted(maps.Keys(unsure)) {
		fmt.Fprintf(stderr, "rig-relay: uninstall: it cannot be told whether %s is the recorded folder %s, as %s; nothing of %s was changed. If it is that folder, run:\n%s\n", given, p, unsure[p], p, again(p))
		exit = 1
	}
	// ownDir says whether r is of the folder's git directory, by any path.
	ownDir := func(r machine.Repo) bool { return sameDir(r.CommonDir, gitDir) }
	// live says whether a repo uses the entry: a record other than those of but
	// names it, its git directory is there, and it is on or being installed. The
	// locks of the folder's own git directory are this uninstall's to take.
	live := func(account string, but []machine.Repo) liveness {
		if account == "" {
			return liveNo
		}
		if merr != nil {
			return liveUnknown
		}
		out := liveNo
		for _, r := range mf.Repos {
			if r.Account != account || slices.Contains(but, r) {
				continue
			}
			switch _, err := os.Stat(r.CommonDir); {
			case errors.Is(err, fs.ErrNotExist):
			case err != nil:
				if r.On {
					out = liveUnknown
				}
			case r.On || !ownDir(r) && installing(mpath, r):
				return liveYes
			}
		}
		return out
	}
	// spared says whether r is of a git directory that is not found, with a login
	// that a repo still there names, one not of but.
	spared := func(r machine.Repo, but []machine.Repo) bool {
		_, err := os.Stat(r.CommonDir)
		return errors.Is(err, fs.ErrNotExist) && live(tokenAccount(r), but) == liveYes
	}
	// moved says whether nothing of r is revoked or named. Its git directory is
	// not found, so it never spares itself.
	moved := func(r machine.Repo) bool { return spared(r, nil) }
	// One whose login a repo of another folder names is not turned off either;
	// with that repo recorded here too, it is. The folder's own record always is.
	records := slices.DeleteFunc(slices.Clone(ofPath), func(r machine.Repo) bool {
		return !sameDir(r.CommonDir, given) && !sameDir(r.CommonDir, filepath.Join(given, ".git")) && spared(r, ofPath)
	})
	// The records of a clone that was at this path, its git directory now gone:
	// their tokens are revoked too.
	var gone []machine.Repo
	if gitDir != "" {
		for _, r := range repoRecords(mf, "", given) {
			if _, err := os.Stat(r.CommonDir); errors.Is(err, fs.ErrNotExist) && !moved(r) {
				gone = append(gone, r)
			}
		}
	}
	if len(gone) > 0 {
		// One of the repo that is here now, cloned again, is no other repo.
		keys := keysNow(ctx, absRepo, saved.Clones[id.cloneID].Remote, records)
		same := []string{keys[""]}
		for _, r := range records {
			same = append(same, cmp.Or(keys[r.Remote], r.Repo))
		}
		others := slices.DeleteFunc(slices.Clone(gone), func(r machine.Repo) bool { return r.Repo != "" && slices.Contains(same, r.Repo) })
		// Last, when it is known which tokens are revoked.
		defer func() { nameOthers(ctx, stdout, mf, cfgPath, "", others, nil, revoked, true) }()
	}
	named := c.server // what a flag or variable names
	if named == "" {
		named = getenv("RIGHQ_RELAY_SERVER")
	}
	normal := func(s string) string {
		if n, err := relayconf.NormaliseServer(s); err == nil {
			return n
		}
		return s
	}
	// Entries and records are named by the normal form, however it was typed.
	named, saved.Server = normal(named), normal(saved.Server)
	// The servers of the repo, the one first that a saved token id belongs to.
	var servers []string
	add := func(s string) {
		if s != "" && !slices.Contains(servers, s) {
			servers = append(servers, s)
		}
	}
	add(named)
	add(saved.Server)
	for _, r := range records {
		add(r.Server)
	}
	for _, r := range mf.Rules {
		if r.Action == machine.ActionAllow {
			add(r.Server)
		}
	}
	for _, s := range slices.Sorted(maps.Keys(mf.Stores)) {
		add(s)
	}
	primary := ""
	if len(servers) > 0 {
		primary = servers[0]
	}
	// A token that config.json saved lives at home, whatever --server names.
	home := cmp.Or(saved.Server, primary)
	// atRepo says whether config.json has r at this folder.
	atRepo := func(r relayconf.Clone) bool { return sameDir(r.Path, given) }
	if merr != nil {
		fmt.Fprintf(stderr, "rig-relay: uninstall: the repo could not be turned off: %v\n", merr)
		exit = 1
	} else if off := offDir(gitDir, given, id, records, saved); off != "" || len(records) > 0 {
		guess := guessed(gitDir, given, id, records, saved)
		if n, was, err := turnOff(ctx, mpath, off, absRepo, saved, id.cloneID, records, named, saved.Server); err != nil {
			fmt.Fprintf(stderr, "rig-relay: uninstall: the repo could not be turned off: %v\n", err)
			exit = 1
		} else if n == 0 {
			// A rule added later would send it.
			fmt.Fprintln(stderr, "rig-relay: uninstall: no server is known, so nothing was recorded and the repo is not turned off; give --server")
			exit = 1
		} else if guess {
			// The git directory may be elsewhere, so this is not "turned off".
			fmt.Fprintf(stderr, "rig-relay: uninstall: %s is away, so it is recorded as off only for a git directory at %s; if its git directory is elsewhere, it may still be sending. When the folder is back, run:\n%s\n",
				given, filepath.Join(given, ".git"), again(given))
			exit = 1
		} else {
			fmt.Fprintf(stdout, "turned off: %s\n", absRepo)
			if gitDir == "" {
				// Last, when it is known which tokens are revoked.
				defer func() {
					// Not a git directory whose every login moved on.
					left := func(w machine.Repo) bool {
						login := func(r machine.Repo) bool {
							return tokenAccount(r) != "" && filepath.Clean(r.CommonDir) == filepath.Clean(w.CommonDir)
						}
						return slices.ContainsFunc(records, login) &&
							!slices.ContainsFunc(records, func(r machine.Repo) bool { return login(r) && !moved(r) })
					}
					named := slices.DeleteFunc(slices.Clone(records), moved)
					nameOthers(ctx, stdout, mf, cfgPath, given, named, slices.DeleteFunc(was, left), revoked, false)
				}()
			}
		}
	}
	// A running service lets go of each pair; a join of its own then cannot make
	// a token after the revoke.
	if gitDir != "" {
		if _, err := os.Stat(filepath.Join(gitDir, "rig-relay")); err == nil {
			for _, server := range servers {
				dir, err := state.Open(gitDir, server)
				var unlock func() error
				if err == nil {
					unlock, err = lockPair(ctx, dir)
				}
				if err != nil {
					fmt.Fprintf(stderr, "rig-relay: uninstall: a relay may still run for this repo at %s: %v\n", server, err)
					continue
				}
				defer func() { _ = unlock() }()
			}
		}
	}

	// The Rule: exit stays 0 only when every token is revoked or positively
	// shown absent. Each path below that cannot tell sets exit to 1.
	resolved := map[string]*settings{}
	resolve := func(server string) *settings {
		if s := resolved[server]; s != nil {
			return s
		}
		s := &settings{}
		resolved[server] = s
		switch {
		case perr != nil:
			s.cause = fmt.Errorf("--config: %v", perr)
		case cfgPath == "":
			s.cause = errors.New("no config file location; give --config")
		default:
			var lerr bytes.Buffer
			var lcode int
			one := c
			if server != "" {
				one.server = server
			}
			if s.cfg, lcode = loadConf(one, relayconf.Overrides{}, getenv, &lerr); lcode != 0 {
				s.cause = errors.New(strings.TrimSpace(strings.TrimPrefix(lerr.String(), "rig-relay: ")))
				break
			}
			machineStore(&s.cfg, c, getenv, mf)
			var err error
			if s.st, err = openStore(s.cfg); err != nil {
				s.cause = fmt.Errorf("open credential store: %v", err)
			}
		}
		return s
	}
	// own are the records of the folder, which never count as another repo.
	own := slices.Concat(ofPath, gone)
	// cids are the clones of the folder: its own, those of the entries its
	// records name, and those config.json has at its path.
	var cids []string
	if id.cloneID != "" {
		cids = append(cids, id.cloneID)
	}
	// Its records, also one whose login a repo still there names.
	linked := slices.Concat(records, gone)
	recorded := map[string]bool{} // the accounts they name
	for _, r := range linked {
		if a := tokenAccount(r); a != "" {
			recorded[a] = true
			cids = append(cids, accountClone(a))
		}
	}
	for cid, r := range saved.Clones {
		if atRepo(r) {
			cids = append(cids, cid)
		}
	}
	slices.Sort(cids)
	cids = slices.Compact(cids)
	// Report an inaccessible saved folder only if a token is left to list.
	// A live entry or an entry named by this folder can settle it first.
	unreadFolder := map[string]error{}
	// whose says whether the saved clone cid, one of cids, is of this folder.
	whose := func(cid string) bool {
		path := saved.Clones[cid].Path
		switch {
		case v.Standing == state.Held && cid == id.cloneID:
			return false
		case atRepo(saved.Clones[cid]):
			return true
		case path == "":
			return true
		}
		z := identify(ctx, path)
		switch {
		case sameDir(z.common, gitDir): // a subdirectory or a linked worktree
			return true
		case z.cause != nil:
			// Once git found the directory, only the clone-id file failed (V3).
			if z.common == "" {
				unreadFolder[cid] = z.cause
			}
			return false
		case z.cloneID == cid:
			return false
		}
		atHome := svcAccount(home, cid)
		return cid == id.cloneID || slices.ContainsFunc(linked, func(r machine.Repo) bool { return r.Account == atHome })
	}
	mine := map[string]bool{}
	for _, cid := range cids {
		mine[cid] = whose(cid)
	}
	ours := func(cid string) bool { return mine[cid] }

	// uses is live for the folder, asked once for each entry, so that every
	// decision about it has the same answer.
	asked := map[string]liveness{}
	uses := func(account string) liveness {
		l, ok := asked[account]
		if !ok {
			l = live(account, own)
			asked[account] = l
		}
		return l
	}

	// targets are the entries of the folder that no live repo names. strays are
	// derived from a clone id that is another's: they are only listed.
	var targets, strays []target
	aimed := func(account string) bool {
		is := func(t target) bool { return t.account == account }
		return slices.ContainsFunc(targets, is) || slices.ContainsFunc(strays, is)
	}
	aim := func(server, account string) {
		// The entry's own clone id, which a record may keep after the folder has
		// another.
		cid := accountClone(account)
		// A copy that is there goes on using it.
		if aimed(account) || uses(account) == liveYes {
			return
		}
		another := v.Standing == state.Held && cid == id.cloneID
		if t := (target{server, cid, account}); !another && (recorded[account] || ours(cid)) {
			targets = append(targets, t)
		} else {
			strays = append(strays, t)
		}
	}
	if id.cloneID != "" {
		// Each server's entry is the one its record names, else this clone id's.
		candidates := servers
		if len(candidates) == 0 {
			candidates = []string{""}
		}
		for _, server := range candidates {
			account := svcAccount(server, id.cloneID)
			for _, r := range records {
				if r.Server == server && tokenAccount(r) != "" {
					account = r.Account
				}
			}
			aim(server, account)
		}
	}
	for _, r := range slices.Concat(records, gone) {
		// aim leaves out a login that is live, as one that moved on is.
		if a := tokenAccount(r); a != "" {
			aim(r.Server, a)
		}
	}
	for _, cid := range cids {
		// That of another's clone is a stray, unless a record here names it.
		if _, ok := saved.Clones[cid]; ok {
			aim(home, svcAccount(home, cid))
			aim(primary, svcAccount(primary, cid))
		}
	}
	sort.SliceStable(targets, func(i, j int) bool { return targets[i].cid < targets[j].cid })

	// look reads an entry. A server whose settings fail gives their cause.
	look := func(server, account string) (credential, *settings, error) {
		s := resolve(server)
		if s.cause != nil {
			return credential{}, s, s.cause
		}
		k, err := readCredential(ctx, s.st, account)
		if err == nil && k.ID == "" {
			err = errors.New("the entry has no token id")
		}
		return k, s, err
	}
	stateOf := func(server, account, id string) entryState {
		k, _, err := look(server, account)
		switch {
		case errors.Is(err, secret.ErrNotFound):
			return entryMissing
		case err != nil:
			return entryUnreadable
		case k.ID == id:
			return entryHolds
		}
		return entryAnother
	}
	// holder says whether a live entry of clone cid, at any server, holds the id.
	holder := func(cid, id string) liveness {
		out := liveNo
		for _, r := range mf.Repos {
			account := tokenAccount(r)
			if !strings.HasPrefix(account, "svc:"+cid+"@") {
				continue
			}
			l := uses(account)
			if l == liveNo {
				continue
			}
			switch stateOf(r.Server, account, id) {
			case entryUnreadable:
				out = liveUnknown
			case entryHolds:
				if l == liveYes {
					return liveYes
				}
				out = liveUnknown
			}
		}
		return out
	}

	// Every fate is decided before the first DELETE.
	entries := make([]struct {
		k    credential
		s    *settings
		err  error
		live liveness
	}, len(targets))
	for i, tg := range targets {
		e := &entries[i]
		e.k, e.s, e.err = look(tg.server, tg.account)
		e.live = uses(tg.account)
	}
	// carries says whether the saved id of clone cid goes with the entry at
	// account, which holds held. With a saved server, the entry at home replaced
	// the saved id, whatever it holds; no other server's does.
	carries := func(cid, account, held string) bool {
		if saved.Server != "" {
			return account == svcAccount(home, cid)
		}
		return held == saved.Clones[cid].ServiceTokenID
	}
	fates := map[string]fate{} // of the saved ids, by clone
	states := map[string]entryState{}
	for _, cid := range cids {
		rec := saved.Clones[cid].ServiceTokenID
		if rec == "" {
			continue
		}
		account := svcAccount(home, cid)
		states[cid] = stateOf(home, account, rec)
		wEntryHolds := false
		for i, tg := range targets {
			e := entries[i]
			// An entry that gives no token has no id, so it never holds rec.
			wEntryHolds = wEntryHolds || e.live == liveNo && e.k.ID == rec && carries(cid, tg.account, e.k.ID)
		}
		holderLive := liveNo // ids are not compared where a server is saved
		if saved.Server == "" {
			holderLive = holder(cid, rec)
		}
		fates[cid] = fateOf(ours(cid), saved.Server != "", wEntryHolds, states[cid], uses(account), holderLive)
	}
	// loginLive says whether the token that the saved clone speaks of is the
	// login of a repo that is there.
	loginLive := func(cid, rec string) bool {
		if saved.Server == "" && rec != "" {
			return holder(cid, rec) == liveYes
		}
		return uses(svcAccount(home, cid)) == liveYes
	}
	// listed keeps the retry command for the saved folder in either case.
	listed := func(cid, id string) {
		if err := unreadFolder[cid]; err != nil {
			fmt.Fprintf(stderr, "rig-relay: uninstall: cannot tell who owns the token. Could not read %s: %v\nRetry when the saved folder is readable.\n", saved.Clones[cid].Path, err)
			exit = 1
		}
		what := "a service token of clone " + cid + " may still be live"
		if id != "" {
			what = "a service token " + id + " may still be live (clone " + cid + ")"
		}
		fmt.Fprintf(stderr, "%s; revoke it with: %s\n", what, again(saved.Clones[cid].Path))
	}

	var secrets []string
	mayBeLive := func(id string) {
		fmt.Fprintf(stderr, "the service token %s may be live; revoke it with: rig-hq admin token revoke %s\n", id, id)
	}
	// unread prints an entry that gives no token to revoke, and says whether it
	// is one.
	unread := func(i int) bool {
		e, account := entries[i], targets[i].account
		switch {
		case e.s.cause != nil:
			fmt.Fprintf(stderr, "rig-relay: uninstall: the service token could not be checked: %v; a token may still be live (account %s)\n", e.s.cause, account)
			exit = 1
		case errors.Is(e.err, secret.ErrNotFound):
		case e.err != nil: // it may be live
			exit = 1
			fmt.Fprintf(stderr, "rig-relay: uninstall: the service token in the keychain (%s) could not be read: %s; it may still be live\n", account, onboard.Redact(e.err.Error(), secrets...))
		default:
			return false
		}
		return true
	}

	listStrays := func() {
		for _, tg := range strays {
			// An entry that gives no token has no id.
			k, _, err := look(tg.server, tg.account)
			// A saved id has its own fate.
			if errors.Is(err, secret.ErrNotFound) || err == nil && k.ID == saved.Clones[tg.cid].ServiceTokenID {
				continue
			}
			listed(tg.cid, k.ID)
		}
	}

	switch {
	case id.cause != nil || v.Standing == state.Unknown: // not known: no DELETE
		cause := id.cause
		if cause == nil {
			cause = v.Err
		}
		fmt.Fprintf(stderr, "rig-relay: uninstall: could not tell whether this clone has a service token: %v; a token may still be live\n", cause)
		if recordsErr != nil {
			fmt.Fprintf(stderr, "rig-relay: uninstall: the records could not be read: %v\n", recordsErr)
		}
		if id.cause != nil || v.Own {
			exit = 1
		}
		printed := map[string]bool{}
		for i := range targets {
			if !unread(i) {
				printed[entries[i].k.ID] = true
				mayBeLive(entries[i].k.ID)
				exit = 1
			}
		}
		listStrays()
		for _, cid := range slices.Sorted(maps.Keys(fates)) {
			switch rec := saved.Clones[cid].ServiceTokenID; {
			case fates[cid] == fateList:
				listed(cid, rec)
			case fates[cid] != fateSilent && !printed[rec]:
				mayBeLive(rec)
				exit = 1
			}
		}
		return exit
	case v.Standing == state.Held: // the id is another folder's: no DELETE
		claimed := ""
		if v.Holder != "" {
			claimed = v.Holder
			if filepath.Base(claimed) == ".git" && !sameDir(filepath.Dir(claimed), given) {
				claimed = filepath.Dir(claimed)
			}
		}
		printed := map[string]bool{}
		tell := func(cid, tokenID string) {
			path := saved.Clones[cid].Path
			if cid == id.cloneID {
				path = claimed
			}
			what := "a service token of clone " + cid + " may still be live"
			if tokenID != "" {
				printed[tokenID] = true
				what = "a service token " + tokenID + " may still be live (clone " + cid + ")"
			}
			switch {
			case path != "":
				fmt.Fprintf(stderr, "%s; revoke it with: %s\n", what, again(path))
			case tokenID != "":
				fmt.Fprintf(stderr, "%s; revoke it with: rig-hq admin token revoke %s\n", what, tokenID)
			default:
				fmt.Fprintln(stderr, what)
			}
		}
		// None of these is one that a live repo uses.
		for _, tg := range slices.Concat(targets, strays) {
			k, _, err := look(tg.server, tg.account)
			if !errors.Is(err, secret.ErrNotFound) && (k.ID == "" || !printed[k.ID]) {
				tell(tg.cid, k.ID)
			}
		}
		for _, cid := range slices.Sorted(maps.Keys(fates)) {
			if rec := saved.Clones[cid].ServiceTokenID; fates[cid] != fateSilent && !printed[rec] {
				tell(cid, rec)
			}
		}
		if recordsErr != nil {
			fmt.Fprintf(stderr, "rig-relay: uninstall: the records could not be read: %v\n", recordsErr)
			exit = 1
		}
		return exit
	case id.cloneID != "":
		if recordsErr != nil {
			if serr != nil {
				fmt.Fprintf(stderr, "rig-relay: uninstall: %v\n", serr)
			}
			exit = 1 // R counts as empty
		}
	default: // a deleted clone, or one with no clone-id
		if recordsErr != nil && len(targets) == 0 {
			fmt.Fprintf(stderr, "rig-relay: uninstall: could not tell whether this clone has a service token: %v; a token may still be live\n", recordsErr)
			return 1
		}
	}

	keep := func(id, why string) {
		fmt.Fprintf(stderr, "rig-relay: uninstall: the service token %s was not revoked: %s\n", id, onboard.Redact(why, secrets...))
		fmt.Fprintf(stderr, "revoke it with: rig-hq admin token revoke %s\nor when HQ is reachable, rerun: %s\n", id, again(given))
	}
	// forget drops the revoked entry from the records that name it.
	forget := func(account string) {
		if merr != nil || !slices.ContainsFunc(own, func(r machine.Repo) bool { return r.Account == account }) {
			return
		}
		err := machine.Update(mpath, func(f *machine.File) error {
			for i := range f.Repos {
				if f.Repos[i].Account == account {
					f.Repos[i].Account = ""
				}
			}
			return nil
		})
		if err != nil {
			fmt.Fprintf(stderr, "rig-relay: uninstall: %v\n", err)
		}
	}
	// done notes a revoked token: it clears the saved ids of the clones, and the
	// records that name account, if set.
	done := func(account string, clones ...string) {
		for _, cid := range clones {
			if err := updateClone(cfgPath, cid, func(r *relayconf.Clone) { r.ServiceTokenID = "" }); err != nil {
				fmt.Fprintf(stderr, "rig-relay: uninstall: %v\n", err)
				exit = 1
				return
			}
		}
		if account != "" {
			forget(account)
			revoked[account] = true
		}
		fmt.Fprintln(stdout, "service token revoked")
	}
	// dev revokes id with the developer token; only a 204 counts.
	dev := func(s *settings, id string) error {
		d, err := readCredential(ctx, s.st, s.cfg.Server)
		if err != nil {
			return err
		}
		secrets = append(secrets, d.Token)
		return hqClient(s.cfg.Server, staticFn(d.Token)).RevokeServiceToken(ctx, id)
	}
	printed := map[string]bool{} // saved ids that are printed below
	for cid, f := range fates {
		if f == fatePrint {
			printed[saved.Clones[cid].ServiceTokenID] = true
		}
	}
	for i, tg := range targets {
		if unread(i) {
			continue
		}
		e := entries[i]
		k, s, account := e.k, e.s, tg.account
		switch {
		case e.live == liveUnknown:
			exit = 1
			if !printed[k.ID] {
				fmt.Fprintf(stderr, "rig-relay: uninstall: the service token %s may be live, as it cannot be told whether a repo uses it; revoke it with: rig-hq admin token revoke %s\n", k.ID, k.ID)
			}
		default:
			var clones []string
			for _, cid := range slices.Sorted(maps.Keys(fates)) {
				if fates[cid] == fateWithEntry && carries(cid, account, k.ID) {
					clones = append(clones, cid)
				}
			}
			// Its own token revokes it: a 404 is a success, a 401 falls back to dev.
			secrets = append(secrets, k.Token)
			err := revokeOwn(ctx, s.cfg.Server, k.Token, k.ID)
			if code, _ := apiStatus(err); code == http.StatusUnauthorized {
				err = dev(s, k.ID)
			}
			if err != nil {
				keep(k.ID, err.Error())
				exit = 1
			} else if err := s.st.Delete(ctx, account); err != nil {
				keep(k.ID, "delete the keychain entry: "+err.Error())
				exit = 1
			} else {
				done(account, clones...)
			}
		}
	}
	listStrays()
	// A saved id that goes with no entry.
	for _, cid := range slices.Sorted(maps.Keys(fates)) {
		rec := saved.Clones[cid].ServiceTokenID
		switch fates[cid] {
		case fateList:
			listed(cid, rec)
		case fatePrint:
			mayBeLive(rec)
			exit = 1
		case fateAskHome:
			s := resolve(home)
			err := s.cause
			if err == nil {
				err = dev(s, rec)
			}
			if err != nil {
				keep(rec, err.Error())
				exit = 1
				continue
			}
			// An entry that is there was not this token, or cannot be read.
			account := ""
			if states[cid] == entryMissing {
				account = svcAccount(home, cid)
			}
			done(account, cid)
		}
	}
	if id.cloneID == "" && len(targets) == 0 && len(records) == 0 {
		// Not those of this folder, which are dealt with, nor one that moved on
		// with its login to a repo that is there.
		others := saved
		others.Clones = maps.Clone(saved.Clones)
		maps.DeleteFunc(others.Clones, func(cid string, r relayconf.Clone) bool {
			return atRepo(r) || r.Path != "" && identify(ctx, r.Path).cloneID != cid && loginLive(cid, r.ServiceTokenID)
		})
		s := resolve(home)
		listUnfound(ctx, stderr, given, others, s.cause, s.cfg, s.st, again)
	}
	if len(revoked) > 0 {
		if err := login.Touch(mpath); err != nil {
			fmt.Fprintf(stderr, "rig-relay: uninstall: the relay service was not told of the change: %v\n", err)
		}
	}
	return exit
}

// installing says whether an install of the record, which is off, is running:
// it holds the lock of the pair until it has turned the record on. A killed one
// holds none.
func installing(mpath string, r machine.Repo) bool {
	dir := filepath.Clean(r.CommonDir)
	if _, err := os.Stat(filepath.Join(dir, "rig-relay")); err != nil {
		return false
	}
	pair, err := state.Open(dir, r.Server)
	if err != nil {
		return false
	}
	unlock, err := pair.Lock()
	if err != nil {
		return errors.Is(err, state.ErrLocked)
	}
	_ = unlock()
	// It may have ended since machine.json was read.
	f, err := machine.Load(mpath)
	now, ok := recordOf(f, dir, r.Server)
	return err == nil && ok && now.On
}

// guessed says whether all that is known of a clone that is away came from
// config.json: then the git directory it is recorded under is a guess.
func guessed(gitDir, given string, id identity, records []machine.Repo, saved relayconf.Saved) bool {
	if gitDir != "" || id.cause != nil || slices.ContainsFunc(records, func(r machine.Repo) bool {
		return r.Repo != "" || r.Account != "" || !sameDir(r.CommonDir, filepath.Join(given, ".git"))
	}) {
		return false
	}
	for _, r := range saved.Clones {
		if sameDir(r.Path, given) {
			return true
		}
	}
	return false
}

// nameOthers says which repos uninstall turned off beside the one of the folder
// own, for a folder that is away: each with what turns it back on. The git
// directory of own is the folder itself, as for a bare repo, or its .git.
// was is each record that was on, and revoked the tokens that are gone. With
// there, the folder is there and now another repo's: the records are of git
// directories that are not found, and only their logins ended.
func nameOthers(ctx context.Context, stdout io.Writer, f machine.File, cfgPath, own string, records, was []machine.Repo, revoked map[string]bool, there bool) {
	// One that was off already is named if its login ended now.
	for _, r := range records {
		if revoked[r.Account] && !slices.ContainsFunc(was, func(w machine.Repo) bool { return w.CommonDir == r.CommonDir && w.Server == r.Server }) {
			was = append(was, r)
		}
	}
	var dirs []string
	for _, r := range was {
		dir := filepath.Clean(r.CommonDir)
		ownDir := sameDir(dir, own) || sameDir(dir, filepath.Join(own, ".git"))
		if !ownDir && !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
	}
	for _, dir := range dirs {
		var commands []string
		what, key, ended, when := "turned off", "", "", "to turn it back on"
		for _, r := range was {
			if filepath.Clean(r.CommonDir) != dir {
				continue
			}
			key = cmp.Or(key, r.Repo)
			if revoked[r.Account] {
				ended = " its login ended;"
			}
			// The recorded folder may be gone, or another repo's by now.
			path, err := repos.PathFor(ctx, dir, r.Path)
			if err == nil {
				_, err = source.Runner{Repo: path}.Remotes(ctx)
			}
			if err != nil {
				path, when = cmp.Or(r.Path, dir), "it cannot be read now; to turn it back on when it is back"
			}
			if there {
				// Not the recorded folder: that would name the repo there now.
				path, what, when = dir, "signed out", "its git directory is not found now; to sign it in again when it is back"
				if filepath.Base(dir) == ".git" {
					path = filepath.Dir(dir)
				}
			}
			commands = append(commands, multi.InstallCommand(cfgPath, path, r.Server, r.Environment, f.Stores[r.Server])+multi.ConfigFlag(cfgPath))
		}
		fmt.Fprintf(stdout, "also %s: %q with the git directory %s, which was recorded at that folder;%s %s, run:\n%s\n",
			what, key, dir, ended, when, strings.Join(commands, "\n"))
	}
}

// keysNow is the key of the repo at absRepo by each remote that a record names,
// and by chosen, an older relay's, for "".
func keysNow(ctx context.Context, absRepo, chosen string, records []machine.Repo) map[string]string {
	keys := map[string]string{}
	for _, r := range append([]machine.Repo{{}}, records...) {
		if remote, err := source.ResolveRemote(ctx, absRepo, cmp.Or(r.Remote, chosen)); err == nil {
			keys[r.Remote], _ = source.Runner{Repo: absRepo, Remote: remote}.RepoKey(ctx)
		}
	}
	return keys
}

// turnOff records the clone as off for the server of each of its records, of
// each allow rule and of each of named, or with none of those of each login
// store, and says how many records are off. For a clone that is away, was is
// each record that was on until now. saved is what an older relay saved,
// cloneID's clone among it.
func turnOff(ctx context.Context, mpath, gitDir, absRepo string, saved relayconf.Saved, cloneID string, records []machine.Repo, named ...string) (n int, was []machine.Repo, err error) {
	legacy := saved.Clones[cloneID]
	// The key lets the repo's own allow rule turn it on again. It is the one of
	// now, by the remote each record has chosen.
	keys, path := map[string]string{}, absRepo
	paths := map[string]string{} // of each recorded path, the clone's now
	if gitDir != "" {
		keys = keysNow(ctx, absRepo, legacy.Remote, records)
		if p, err := repos.PathFor(ctx, gitDir, ""); err == nil {
			path = p
		}
		for _, r := range records {
			// A recorded path may hold another clone by now.
			if p, err := repos.PathFor(ctx, gitDir, r.Path); err == nil {
				paths[r.Path] = p
			}
		}
	}
	// The older relay's team is for the key from before a rename.
	renamed := slices.ContainsFunc(records, func(r machine.Repo) bool {
		return r.Repo != "" && keys[r.Remote] != "" && r.Repo != keys[r.Remote]
	})
	err = machine.Update(mpath, func(f *machine.File) error {
		var servers []string
		for _, r := range records {
			servers = append(servers, r.Server)
		}
		for _, r := range f.Rules {
			if r.Action == machine.ActionAllow {
				servers = append(servers, r.Server)
			}
		}
		for _, s := range named {
			if s != "" {
				servers = append(servers, s)
			}
		}
		// The login stores count only when no other server is known.
		if len(servers) == 0 {
			servers = slices.Collect(maps.Keys(f.Stores))
		}
		slices.Sort(servers)
		servers = slices.Compact(servers)
		// A clone that is away is off at every server too, by its records: the
		// key and remote are theirs.
		if gitDir == "" {
			for _, r := range records {
				dir := filepath.Clean(r.CommonDir)
				off := f.Off(dir)
				for _, server := range servers {
					n++
					had := false
					for i, o := range f.Repos {
						if o.Server == server && filepath.Clean(o.CommonDir) == dir {
							if o.On {
								was = append(was, o)
							}
							f.Repos[i].On, had = false, true
						}
					}
					if !had {
						one := machine.Repo{CommonDir: dir, Server: server, Repo: r.Repo,
							Remote: r.Remote, Path: r.Path, Move: "moved"}
						// A rule alone sent it there.
						if !off && f.RuleTeam(server, r.Repo) != "" {
							was = append(was, one)
						}
						f.Repos = append(f.Repos, one)
					}
				}
			}
			return nil
		}
		// A record that names the git directory by another path goes off too.
		for i, o := range f.Repos {
			if sameDir(o.CommonDir, gitDir) {
				f.Repos[i].On = false
			}
		}
		for _, server := range servers {
			n++
			setRecord(f, gitDir, server, func(r *machine.Repo) {
				r.On = false
				if key := keys[r.Remote]; key != "" && key != r.Repo {
					// The old key's team goes with it.
					if r.Repo != "" {
						r.Team = ""
					} else if !renamed {
						// It counts only while the record names no repo.
						r.Team = cmp.Or(r.Team, oldTeam(saved, cloneID, server))
					}
					r.Repo = key
				}
				// The remote the key is of goes with it, as install records it.
				if keys[r.Remote] != "" {
					r.Remote = cmp.Or(r.Remote, legacy.Remote)
				}
				r.Path = cmp.Or(paths[r.Path], path)
			})
		}
		return nil
	})
	return n, was, err
}

// listUnfound is the "no install found" warning: it names every saved record
// that may still hold a live token, and revokes nothing. again gives the command
// for a folder.
func listUnfound(ctx context.Context, stderr io.Writer, given string, saved relayconf.Saved, cause error, cfg relayconf.Config, st secret.Store, again func(path string) string) {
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
			fmt.Fprintf(stderr, "a service token %s may still be live (clone %s); revoke it with: %s\n", tokID, cid, again(r.Path))
		case r.Path != "":
			fmt.Fprintf(stderr, "a service token of clone %s may still be live; revoke it with: %s\n", cid, again(r.Path))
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
	id, err := state.NewReader(common, "").CloneID()
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return identity{common: common}
	case err != nil:
		return identity{common: common, cause: err}
	case id == "":
		return identity{common: common, cause: errors.New("the clone-id file is empty")}
	}
	return identity{common: common, cloneID: id}
}
