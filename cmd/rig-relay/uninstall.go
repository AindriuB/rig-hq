package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/AindriuB/rig-hq/internal/relay/install"
	"github.com/AindriuB/rig-hq/internal/relay/login"
	"github.com/AindriuB/rig-hq/internal/relay/machine"
	"github.com/AindriuB/rig-hq/internal/relay/multi"
	"github.com/AindriuB/rig-hq/internal/relay/onboard"
	"github.com/AindriuB/rig-hq/internal/relay/relayconf"
	"github.com/AindriuB/rig-hq/internal/relay/repos"
	"github.com/AindriuB/rig-hq/internal/relay/secret"
	"github.com/AindriuB/rig-hq/internal/relay/source"
	"github.com/AindriuB/rig-hq/internal/relay/state"
)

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
	// liveIn checks the supplied snapshot for use of the entry: a record other than those of but
	// names it, its git directory is there, and it is on or being installed. The
	// locks of the folder's own git directory are this uninstall's to take.
	liveIn := func(file machine.File, account string, but []machine.Repo) liveness {
		if account == "" {
			return liveNo
		}
		if merr != nil {
			return liveUnknown
		}
		out := liveNo
		for _, r := range file.Repos {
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
	live := func(account string, but []machine.Repo) liveness { return liveIn(mf, account, but) }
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
	entries := inspectEntries(targets, look, uses)
	evidence := map[string]savedLogin{}
	for _, cid := range cids {
		rec := saved.Clones[cid].ServiceTokenID
		if rec == "" {
			continue
		}
		account := svcAccount(home, cid)
		login := savedLogin{ours: ours(cid), state: stateOf(home, account, rec), homeLive: uses(account)}
		if saved.Server == "" {
			login.holderLive = holder(cid, rec)
		}
		evidence[cid] = login
	}
	fates := planSavedTokens(saved, home, evidence, entries)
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
		if reportSavedToken(stderr, saved, cid, id, unreadFolder[cid], again(saved.Clones[cid].Path)) {
			exit = 1
		}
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
	// A second repo may have adopted the login since planning. Serialize
	// the final check and DELETE with machine writers. Pair probes here
	// are nonblocking. Release the machine lock before updating records.
	revokeIfUnused := func(account, id string, legacy bool, revoke func() error) bool {
		attempted := false
		err := machine.WithLocked(mpath, func(current machine.File) error {
			if liveIn(current, account, nil) != liveNo {
				return errLoginInUse
			}
			if legacy {
				// A saved ID with no server can belong to another server's entry.
				for _, r := range current.Repos {
					other := tokenAccount(r)
					if other == "" || other == account || accountClone(other) != accountClone(account) || liveIn(current, other, nil) == liveNo {
						continue
					}
					switch stateOf(r.Server, other, id) {
					case entryHolds, entryUnreadable:
						return errLoginInUse
					}
				}
			}
			attempted = true
			return revoke()
		})
		if err == nil {
			return true
		}
		exit = 1
		if attempted {
			keep(id, err.Error())
		} else {
			fmt.Fprintf(stderr, "rig-relay: uninstall: %v. Kept the login. Retry with: %s\n", err, again(given))
		}
		return false
	}
	// forget drops the revoked entry from the records that name it.
	forget := func(account string) {
		if merr != nil || !slices.ContainsFunc(own, func(r machine.Repo) bool { return r.Account == account }) {
			return
		}
		err := machine.Update(mpath, func(f *machine.File) error {
			// A new install may have published the same account since DELETE.
			// An enabled record whose directory is gone still needs cleanup.
			if liveIn(*f, account, nil) != liveNo {
				return nil
			}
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
		k, account := e.k, tg.account
		switch {
		case e.live == liveUnknown:
			exit = 1
			if !printed[k.ID] {
				fmt.Fprintf(stderr, "rig-relay: uninstall: the service token %s may be live, as it cannot be told whether a repo uses it; revoke it with: rig-hq admin token revoke %s\n", k.ID, k.ID)
			}
		default:
			var clones []string
			for _, cid := range slices.Sorted(maps.Keys(fates)) {
				if fates[cid] == fateWithEntry && carriesSaved(saved, home, cid, account, k.ID) {
					clones = append(clones, cid)
				}
			}
			secrets = append(secrets, k.Token)
			if revokeIfUnused(account, k.ID, false, func() error { return revokeEntry(ctx, e, dev) }) {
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
			if s.cause != nil {
				keep(rec, s.cause.Error())
				exit = 1
				continue
			}
			if !revokeIfUnused(svcAccount(home, cid), rec, saved.Server == "", func() error { return dev(s, rec) }) {
				continue
			}
			// An entry that is there was not this token, or cannot be read.
			account := ""
			if evidence[cid].state == entryMissing {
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

var errLoginInUse = errors.New("another repo may now use this login")

type uninstallEntry struct {
	account string
	k       credential
	s       *settings
	err     error
	live    liveness
}

func inspectEntries(targets []target, look func(string, string) (credential, *settings, error), uses func(string) liveness) []uninstallEntry {
	entries := make([]uninstallEntry, len(targets))
	for i, tg := range targets {
		e := &entries[i]
		e.account = tg.account
		e.k, e.s, e.err = look(tg.server, tg.account)
		e.live = uses(tg.account)
	}
	return entries
}

// Each server has its own token namespace. Compare IDs across entries only
// when the old configuration did not identify a server.
func carriesSaved(saved relayconf.Saved, home, cid, account, held string) bool {
	if saved.Server != "" {
		return account == svcAccount(home, cid)
	}
	return held == saved.Clones[cid].ServiceTokenID
}

type savedLogin struct {
	ours                 bool
	state                entryState
	homeLive, holderLive liveness
}

// planSavedTokens uses only the gathered evidence. No credential lookup
// or network call may change the plan halfway through revocation.
func planSavedTokens(saved relayconf.Saved, home string, evidence map[string]savedLogin, entries []uninstallEntry) map[string]fate {
	fates := make(map[string]fate, len(evidence))
	for cid, login := range evidence {
		rec := saved.Clones[cid].ServiceTokenID
		held := slices.ContainsFunc(entries, func(e uninstallEntry) bool {
			return e.live == liveNo && e.k.ID == rec && carriesSaved(saved, home, cid, e.account, e.k.ID)
		})
		fates[cid] = fateOf(login.ours, saved.Server != "", held, login.state, login.homeLive, login.holderLive)
	}
	return fates
}

// Delete the local entry only after the server confirms the revocation.
// revokeOwn accepts a missing token. Only a 401 permits developer fallback.
func revokeEntry(ctx context.Context, e uninstallEntry, dev func(*settings, string) error) error {
	err := revokeOwn(ctx, e.s.cfg.Server, e.k.Token, e.k.ID)
	if code, _ := apiStatus(err); code == http.StatusUnauthorized {
		err = dev(e.s, e.k.ID)
	}
	if err != nil {
		return err
	}
	if err := e.s.st.Delete(ctx, e.account); err != nil {
		return fmt.Errorf("delete the keychain entry: %w", err)
	}
	return nil
}

func reportSavedToken(stderr io.Writer, saved relayconf.Saved, cid, id string, unread error, retry string) bool {
	if unread != nil {
		fmt.Fprintf(stderr, "rig-relay: uninstall: cannot tell who owns the token. Could not read %s: %v\nRetry when the saved folder is readable.\n", saved.Clones[cid].Path, unread)
	}
	what := "a service token of clone " + cid + " may still be live"
	if id != "" {
		what = "a service token " + id + " may still be live (clone " + cid + ")"
	}
	fmt.Fprintf(stderr, "%s; revoke it with: %s\n", what, retry)
	return unread != nil
}
