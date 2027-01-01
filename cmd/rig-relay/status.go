package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/AindriuB/rig-hq/internal/relay/install"
	"github.com/AindriuB/rig-hq/internal/relay/machine"
	"github.com/AindriuB/rig-hq/internal/relay/multi"
	"github.com/AindriuB/rig-hq/internal/relay/onboard"
	"github.com/AindriuB/rig-hq/internal/relay/relayconf"
	"github.com/AindriuB/rig-hq/internal/relay/source"
	"github.com/AindriuB/rig-hq/internal/relay/state"
)

// allRepos is what status prints without --repo.
type allRepos struct {
	Service  onboard.ServiceState `json:"service"`
	Repos    []multi.Pair         `json:"repos"`
	Problems []multi.Problem      `json:"problems"`
}

func statusCmd(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	var perr bytes.Buffer
	fs := newFlags("status", &perr)
	var c common
	c.register(fs)
	repo := fs.String("repo", "", "the clone; without it, every repo")
	rigBin := fs.String("rig", "", "path to the rig binary")
	asJSON := fs.Bool("json", false, "print one JSON document")
	if err := fs.Parse(args); err != nil {
		return echoBuffered(stdout, stderr, &perr, 2, wantsJSON(args))
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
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
	if set["repo"] && *repo == "" {
		return exit(2, "--repo must not be empty")
	}
	plat, err := install.For(installGOOS)
	if err != nil {
		return fail("%v", err)
	}
	svc, ok := plat.(install.Machine)
	if !ok {
		return fail("status is not supported on %s", installGOOS)
	}
	env := install.Env{Getenv: getenv, Stdout: io.Discard, Stderr: io.Discard, LingerDir: lingerDir}
	mpath, err := machinePath(c)
	if err != nil {
		return fail("%v", err)
	}

	if !set["repo"] {
		s, err := svc.StatusMachine(ctx, env)
		if err != nil {
			return fail("service status: %v", err)
		}
		last, err := multi.ReadStatus(multi.StatusPath(mpath))
		if err != nil {
			return fail("%v", err)
		}
		all := allRepos{Service: onboard.ServiceState{Installed: s.Installed, Running: s.Running},
			Repos: append([]multi.Pair{}, last.Pairs...), Problems: append([]multi.Problem{}, last.Problems...)}
		if *asJSON {
			b, _ := json.Marshal(all)
			fmt.Fprintf(stdout, "%s\n", b)
		} else {
			cfgPath, _ := configPath(c) // machinePath has read it
			printAll(stdout, all, cfgPath)
		}
		return 0
	}

	absRepo, err := install.AbsRepo(*repo)
	if err != nil {
		return fail("--repo: %v", err)
	}
	mf, err := machine.Load(mpath)
	if err != nil {
		return fail("%v", err)
	}
	runner := source.Runner{Repo: absRepo, Stderr: io.Discard}
	gitDir, err := runner.CommonDir(ctx)
	if err != nil {
		return fail("%v", err)
	}
	old, err := oldServices(ctx, svc, env)
	if err != nil {
		return fail("the old relay services cannot be read, so it is not known whether one sends this repo: %v", err)
	}
	switch running, unsure := senders(ctx, old, gitDir, absRepo, nil, nil); {
	case len(running) > 0:
		cfgPath, err := configPath(c)
		if err != nil {
			return fail("--config: %v", err)
		}
		return oldStatus(ctx, svc, env, running, cfgPath, absRepo, gitDir, *asJSON, stdout, stderr)
	case len(unsure) > 0:
		return fail("it cannot be told whether an old relay sends %s:\n%s", absRepo, unsureText(unsure))
	}
	serverFor(&c, getenv, mf, gitDir)
	var lerr bytes.Buffer
	cfg, code := loadConf(c, relayconf.Overrides{Rig: *rigBin}, getenv, &lerr)
	if code != 0 {
		return echoBuffered(stdout, stderr, &lerr, code, *asJSON)
	}
	machineStore(&cfg, c, getenv, mf)
	runner.Bin = cfg.Rig
	st, err := openStore(cfg)
	if err != nil {
		return fail("open credential store: %v", err)
	}
	cfgPath, err := configPath(c)
	if err != nil {
		return fail("--config: %v", err)
	}
	ps := state.NewReader(gitDir, cfg.Server)
	cloneID, _ := ps.CloneID()
	rec, hasRec := recordOf(mf, gitDir, cfg.Server)
	// What an older relay saved for this clone is still read.
	var saved relayconf.Saved
	if cfgPath != "" && cloneID != "" {
		if saved, err = relayconf.ReadSaved(cfgPath, ""); err != nil {
			return fail("%v", err)
		}
	}
	legacy := saved.Clones[cloneID]
	remote, err := source.ResolveRemote(ctx, absRepo, cmp.Or(rec.Remote, legacy.Remote))
	if err != nil {
		return exit(2, "%v", err)
	}
	runner.Remote = remote
	repoKey, err := runner.RepoKey(ctx)
	if err != nil {
		return exit(2, "%v", err)
	}

	now := time.Now()
	// After a rename the rules say, as for install and serve.
	team := cmp.Or(savedTeam(rec, oldTeam(saved, cloneID, cfg.Server), repoKey), mf.RuleTeam(cfg.Server, repoKey))
	f := onboard.Facts{Command: onboard.CmdStatus, Now: now, Server: cfg.Server, Repo: repoKey, Dir: absRepo, Team: team}
	ack, hasAck := ps.LastAck()
	failed, hasFail := ps.LastFail()
	f.LastAck = ack

	// The repo must pass the rules before anything is asked of the server.
	found, err := runner.Remotes(ctx)
	if err != nil {
		return fail("%v", err)
	}
	d, err := state.CountOff(mf, gitDir).Decide(gitDir, cfg.Server, machineRemotes(found))
	if err != nil {
		return fail("%v", err)
	}
	cred, cs, err := devCredential(ctx, st, cfg.Server, now)
	if err != nil {
		return fail("read credential for %s: %v", cfg.Server, err)
	}
	f.Cred, f.CredExpires = cs, cred.ExpiresAt
	// What a command that install is shown in needs beside its repo.
	store, recorded := mf.Stores[cfg.Server]
	if !recorded {
		if store.Kind = cfg.Store; cfg.Store == "file" {
			store.File = cfg.StoreFile
		}
	}
	install := multi.InstallCommand(cfgPath, absRepo, cfg.Server, rec.Environment, store)
	if !d.Allowed {
		var commands []string
		switch d.Why {
		case machine.NoRule:
			commands = machine.Commands(d.Key, cfg.Server, f.Team)
		case machine.TurnedOff:
			// allow turns on a record of this key only, and needs a team.
			if c := machine.Commands(repoKey, cfg.Server, f.Team); c != nil && rec.Repo == repoKey && f.Team != "" {
				commands = c[:1]
			} else {
				commands = []string{install}
			}
		case machine.OffElsewhere:
			if c := machine.Commands(d.Key, cfg.Server, mf.RuleTeam(cfg.Server, d.Key)); c != nil {
				commands = c[:1]
			}
			commands = append(commands, install)
		}
		for i := range commands {
			commands[i] += multi.ConfigFlag(cfgPath)
		}
		return heldReport(f, d.Reason(), commands, *asJSON, stdout)
	}

	// Whose the clone id is. It writes no claim.
	if rec.Move != "old" {
		v := state.Look(ctx, places(mpath, cfgPath, stderr), gitDir)
		if v.Standing == state.Unknown {
			return fail("%v", v.Err)
		}
		// A join would write into the entry that another folder's record names.
		if rec.Account != svcAccount(cfg.Server, v.ID) {
			v = heldByName(mf, gitDir, cfg.Server, v)
		}
		if v.Standing == state.Held {
			reason, commands := heldClone(mpath, cfgPath, absRepo, gitDir, v)
			return heldReport(f, reason, commands, *asJSON, stdout)
		}
	}

	added := hasRec && rec.On
	if added {
		s, err := svc.StatusMachine(ctx, env)
		if err != nil {
			return fail("service status: %v", err)
		}
		f.ServiceInstalled, f.ServiceRunning = s.Installed, s.Running
	}
	account := tokenAccount(rec)
	if !hasRec && cloneID != "" {
		account = svcAccount(cfg.Server, cloneID)
	}
	if account != "" {
		if token, err := readCredential(ctx, st, account); err == nil {
			f.ServiceTokenPresent, f.ServiceTokenExpires = true, token.ExpiresAt
		}
	}
	f.SyncFailed = hasFail && (!hasAck || failed.After(ack))
	if f.SyncFailed {
		f.SyncError = "the last sync failed with nothing acknowledged since"
	}
	out := func(errMsg string) int {
		next := onboard.Derive(f).NextAction
		for i, c := range next {
			if strings.HasPrefix(c, "rig relay install") {
				next[i] = c + " --server " + shellQuote(cfg.Server) + multi.StoreFlags(cfgPath, store) +
					multi.EnvironmentFlag(rec.Environment) + multi.ConfigFlag(cfgPath)
			}
		}
		return report(f, errMsg, next, *asJSON, stdout)
	}

	if cs != onboard.CredOK {
		return out("")
	}
	log := slog.New(slog.NewTextHandler(stderr, nil))
	tokens, flush, err := tokenSource(st, cfg.Server, cred, log)
	if err != nil {
		f.Cred = onboard.CredRejected
		return out("")
	}
	limitLockWait(tokens)
	hq := hqClient(cfg.Server, tokens.Token)
	me, err := hq.Me(ctx, repoKey)
	flushTokens(flush, log)
	if err != nil {
		if status, _ := apiStatus(err); !hqFailure(&f, err) {
			if status != http.StatusForbidden {
				return fail("me: %v", err)
			}
			f.Cred = onboard.CredNoRead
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
	cursor := ps.CursorPath()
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

// printAll is status without --repo as text.
func printAll(w io.Writer, all allRepos, cfgPath string) {
	fmt.Fprintf(w, "service: installed=%t running=%t\n", all.Service.Installed, all.Service.Running)
	if len(all.Repos) == 0 {
		fmt.Fprintln(w, "no repo yet; add one with: rig relay install --repo DIR"+multi.ConfigFlag(cfgPath))
	}
	line := func(k, v string) {
		if v != "" {
			fmt.Fprintf(w, "  %s: %s\n", k, v)
		}
	}
	at := func(t time.Time) string {
		if t.IsZero() {
			return ""
		}
		return t.UTC().Format(time.RFC3339)
	}
	for _, p := range all.Repos {
		fmt.Fprintf(w, "repo: %s\n", cmp.Or(p.Path, p.CommonDir))
		line("name", p.Repo)
		line("server", p.Server)
		line("team", p.Team)
		line("state", p.State)
		line("reason", p.Reason)
		line("last delivery", at(p.LastDelivery))
		line("last failure", at(p.LastFailure))
		for _, c := range p.Commands {
			line("next", c)
		}
	}
	for _, p := range all.Problems {
		fmt.Fprintf(w, "problem: %s: %s\n", p.File, p.Reason)
	}
}
