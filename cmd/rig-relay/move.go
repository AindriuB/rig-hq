package main

// The per-repo services that relays ran as before the one service. rig-relay
// never stops or changes one: it says which can run and how to stop it.

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/AindriuB/rig-hq/internal/relay/install"
	"github.com/AindriuB/rig-hq/internal/relay/machine"
	"github.com/AindriuB/rig-hq/internal/relay/migrate"
	"github.com/AindriuB/rig-hq/internal/relay/multi"
	"github.com/AindriuB/rig-hq/internal/relay/onboard"
	"github.com/AindriuB/rig-hq/internal/relay/source"
	"github.com/AindriuB/rig-hq/internal/relay/state"
)

// notFound is the limit of the search, said wherever install goes on or refuses.
const notFound = "A relay that was started from a script or a terminal is not found."

// oldServices reads the old services and asks the service manager about each.
func oldServices(ctx context.Context, svc install.Machine, env install.Env) ([]migrate.Old, error) {
	return migrate.Look(ctx, installGOOS, env, svc)
}

// commandLine is argv as it is typed in a POSIX shell.
func commandLine(argv []string) string {
	words := make([]string, len(argv))
	for i, w := range argv {
		words[i] = shellQuote(w)
	}
	return strings.Join(words, " ")
}

// describeOld writes the file of o and what it sends, as far as that is read.
func describeOld(w io.Writer, title string, o migrate.Old) {
	fmt.Fprintf(w, "%s: %s\n", title, o.File)
	for _, p := range o.Pairs {
		fmt.Fprintf(w, "  repo: %s\n  server: %s\n", cmp.Or(p.Repo, "not read"), cmp.Or(p.Server, "not read"))
	}
	if len(o.Pairs) == 0 {
		fmt.Fprintln(w, "  repo: not read")
	}
	if o.Unread {
		fmt.Fprintln(w, "  the file could not be read or parsed")
	}
	if o.MayHideRepos {
		fmt.Fprintln(w, "  its list of repos may be incomplete")
	}
	switch {
	case o.Err == nil:
	case o.Standing == migrate.CannotTell:
		fmt.Fprintf(w, "  not known whether it can run: %v\n", o.Err)
	default:
		fmt.Fprintf(w, "  not known whether it sends this repo: %v\n", o.Err)
	}
}

func describeStop(w io.Writer, o migrate.Old) {
	for _, c := range o.Stop {
		fmt.Fprintf(w, "  stop: %s\n", commandLine(c))
	}
}

// oldRelays is the first thing install does: it refuses while an old relay can
// still run. It writes, asks and sends nothing.
func (in *installer) oldRelays(ctx context.Context) (code int, ok bool) {
	old, err := oldServices(ctx, in.svc, in.env())
	if err != nil {
		return in.fail("install: nothing was changed: the old relay services cannot be read, so it is not known whether one can run: %v", err), false
	}
	var running bytes.Buffer
	for _, o := range old {
		switch o.Standing {
		case migrate.CanRun, migrate.CannotTell:
			describeOld(&running, "old relay", o)
			describeStop(&running, o)
		case migrate.CannotRun:
			in.stopped = append(in.stopped, o)
		case migrate.Mentions:
			fmt.Fprintf(in.stderr, "rig-relay: install: warning: %s names rig-relay, and no relay command was read in it\n", o.File)
		}
	}
	if running.Len() == 0 {
		return 0, true
	}
	return in.fail("install: nothing was changed: an old relay can still run, or it cannot be told. "+
		"Stop each one with its commands, then run install again.\n%s%s", running.String(), notFound), false
}

// listStopped names the old services that cannot run, and how to add each repo
// that no rule covers.
func (in *installer) listStopped(ctx context.Context) {
	// With a damaged file no rule is known, and each command is shown.
	mf, _ := machine.Load(in.machine)
	for _, o := range in.stopped {
		describeOld(in.text, "old relay, stopped", o)
		for i, p := range o.Pairs {
			if p.Repo != "" && !covered(ctx, mf, p) {
				fmt.Fprintf(in.text, "  add it: %s\n", installCommand(in.cfgPath, p.Repo, p.Server, o.Kept[i]))
				describeLost(in.text, in.cfgPath, o.Kept[i])
			}
		}
		if len(o.NotKept) > 0 {
			fmt.Fprintf(in.text, "  not kept: %s\n", strings.Join(o.NotKept, ", "))
		}
	}
	if len(in.stopped) > 0 {
		fmt.Fprintln(in.text, "The files of old services stay where they are.")
	}
	fmt.Fprintln(in.text, notFound+" While one runs, its repo shows as waiting and is not sent twice.")
}

// covered says whether a rule has the service send the repo to its server.
func covered(ctx context.Context, mf machine.File, p migrate.Pair) bool {
	if p.Server == "" {
		return false
	}
	dir, err := migrate.GitDir(ctx, p.Repo)
	if err != nil || dir == "" {
		return false
	}
	remotes, err := source.Runner{Repo: p.Repo}.Remotes(ctx)
	if err != nil {
		return false
	}
	d, err := state.CountOff(mf, dir).Decide(dir, p.Server, machineRemotes(remotes))
	return err == nil && d.Allowed
}

// installCommand is the install --repo of repo with what its command had.
func installCommand(cfgPath, repo, server string, k migrate.Kept) string {
	var cmd string
	if server != "" {
		cmd = multi.InstallCommand(cfgPath, repo, server, k.Environment, k.Store)
	} else {
		cmd = "rig-relay install --repo " + shellQuote(repo) + multi.StoreFlags(cfgPath, k.Store) + multi.EnvironmentFlag(k.Environment)
	}
	if k.Remote != "" {
		cmd += " --remote " + shellQuote(k.Remote)
	}
	if k.ReviewHeads {
		cmd += " --review-heads"
	}
	return cmd + multi.ConfigFlag(cfgPath)
}

// describeLost names what the command of installCommand does not give.
func describeLost(w io.Writer, cfgPath string, k migrate.Kept) {
	lost := slices.Clone(k.Lost)
	if k.Config != "" && !sameDir(k.Config, cfgPath) {
		lost = append(lost, "what its --config file sets")
	}
	if len(lost) > 0 {
		fmt.Fprintf(w, "  not kept: %s\n", strings.Join(lost, ", "))
	}
}

// sends says whether o sends the folder, whose git directory is gitDir, "" when
// it is gone; records are then those of the folder. When that is not known, why
// says so.
func sends(ctx context.Context, o migrate.Old, gitDir, given string, records []machine.Repo) (is liveness, why error) {
	for _, p := range o.Pairs {
		is, err := pairSends(ctx, p, gitDir, given, records)
		if is == liveYes {
			return liveYes, nil
		}
		why = cmp.Or(err, why)
	}
	if why == nil && (o.RepoUnread || len(o.Pairs) == 0) {
		why = errors.New("its repo cannot be read")
		if o.Unread {
			why = errors.New("its file could not be read or parsed")
		}
	}
	if why == nil && o.MayHideRepos {
		why = errors.New("its list of repos may be incomplete")
	}
	if why != nil {
		return liveUnknown, why
	}
	return liveNo, nil
}

// pairSends is sends for one pair; a repo that is not read is not the folder.
func pairSends(ctx context.Context, p migrate.Pair, gitDir, given string, records []machine.Repo) (liveness, error) {
	switch {
	case p.Repo == "":
	case gitDir != "":
		dir, err := migrate.GitDir(ctx, p.Repo)
		if err != nil {
			return liveUnknown, err
		} else if sameDir(dir, gitDir) {
			return liveYes, nil
		}
	case sameDir(p.Repo, given):
		return liveYes, nil
	default:
		if len(records) > 0 {
			dir, err := migrate.GitDir(ctx, p.Repo)
			if err != nil {
				return liveUnknown, err
			} else if slices.ContainsFunc(records, func(r machine.Repo) bool { return sameDir(r.CommonDir, dir) }) {
				return liveYes, nil
			}
		}
		// A folder that is gone, typed in another letter case.
		x, xok := install.Resolve(p.Repo)
		y, yok := install.Resolve(given)
		if !xok || !yok {
			break
		}
		if _, err := os.Stat(x); !errors.Is(err, fs.ErrNotExist) {
			break
		}
		switch install.SameGone(x, y) {
		case install.CaseIgnored:
			return liveYes, nil
		case install.CaseUnknown:
			return liveUnknown, errors.New("it is not known whether the disk ignores letter case")
		}
	}
	return liveNo, nil
}

// senders are the old services that can run and send the folder, and those of
// which that cannot be told. Services of other repos are in neither. gitErr is
// why git did not give the folder's git directory.
func senders(ctx context.Context, old []migrate.Old, gitDir, given string, records []machine.Repo, gitErr error) (running, unsure []migrate.Old) {
	for _, o := range old {
		if o.Standing != migrate.CanRun && o.Standing != migrate.CannotTell {
			continue
		}
		is, why := sends(ctx, o, gitDir, given, records)
		if is == liveNo && gitDir == "" && gitErr != nil {
			is, why = liveUnknown, gitErr
		}
		switch {
		case is == liveNo:
		case is == liveYes && o.Standing == migrate.CanRun:
			running = append(running, o)
		default:
			o.Err = cmp.Or(o.Err, why)
			unsure = append(unsure, o)
		}
	}
	return running, unsure
}

// oldStatus is status of a repo that old services send. It asks the server
// nothing: the times of the last delivery and failure say how it goes.
func oldStatus(ctx context.Context, svc install.Machine, env install.Env, running []migrate.Old, cfgPath, repo, gitDir string, asJSON bool, stdout, stderr io.Writer) int {
	text := stdout
	if asJSON {
		text = stderr
	}
	var next []string
	var last time.Time
	delivers := true
	// All that is said of the repo comes from its own pairs. A service in
	// running has one.
	var pair migrate.Pair
	var had migrate.Kept
	for _, o := range running {
		describeOld(text, "an old relay still sends this repo", o)
		for _, c := range o.Stop {
			next = append(next, commandLine(c))
		}
		for i, p := range o.Pairs {
			if is, _ := pairSends(ctx, p, gitDir, repo, nil); is != liveYes {
				continue
			}
			if pair.Server == "" {
				pair, had = p, o.Kept[i]
			}
			ps := state.NewReader(gitDir, p.Server)
			ack, acked := ps.LastAck()
			failed, hasFail := ps.LastFail()
			delivers = delivers && p.Server != "" && acked && (!hasFail || ack.After(failed))
			if ack.After(last) {
				last = ack
			}
		}
	}
	next = append(next, installCommand(cfgPath, repo, pair.Server, had))
	describeLost(text, cfgPath, had)
	r := onboard.Report{State: onboard.StateReady, Server: pair.Server, Credential: onboard.Credential{State: "unknown"}, NextAction: next}
	code := onboard.ExitOK
	if !delivers {
		r.State, r.Error, code = onboard.StateSyncFailed, "the old relay has delivered nothing since it last failed", onboard.ExitSyncFailed
	}
	if !last.IsZero() {
		r.LastAck = &last
	}
	// Only what is shown of the one service.
	if s, err := svc.StatusMachine(ctx, env); err == nil {
		r.Service = onboard.ServiceState{Installed: s.Installed, Running: s.Running}
	}
	printReport(stdout, r, asJSON)
	return code
}

// unsureText names the services of which it cannot be told, with their commands.
func unsureText(old []migrate.Old) string {
	var b bytes.Buffer
	for _, o := range old {
		describeOld(&b, "old relay", o)
		describeStop(&b, o)
	}
	return b.String()
}

// sortedOld keeps the services in the order of their files.
func sortedOld(a, b []migrate.Old) []migrate.Old {
	out := append(slices.Clone(a), b...)
	slices.SortFunc(out, func(x, y migrate.Old) int { return strings.Compare(x.File, y.File) })
	return out
}
