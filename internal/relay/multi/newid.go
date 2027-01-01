package multi

// A copied or moved folder has the clone id of its original, and the server
// ends the token of the same repo and clone id at each new one. state.Rule holds
// such a folder until NewID gives it an id of its own.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/AindriuB/rig-hq/internal/relay/machine"
	"github.com/AindriuB/rig-hq/internal/relay/relayconf"
	"github.com/AindriuB/rig-hq/internal/relay/repos"
	"github.com/AindriuB/rig-hq/internal/relay/source"
	"github.com/AindriuB/rig-hq/internal/relay/state"
)

const lockHeld = "a relay holds a lock of this folder; stop it first"

// folderOf is the folder a person knows the git directory by.
func folderOf(common string) string {
	if filepath.Base(common) == ".git" {
		return filepath.Dir(common)
	}
	return common
}

func sameDir(a, b string) bool {
	x, err := os.Stat(a)
	if err != nil {
		return false
	}
	y, err := os.Stat(b)
	return err == nil && os.SameFile(x, y)
}

// movedByHand says why a record of common keeps its id as it is, or "".
func movedByHand(f machine.File, common string) string {
	for _, r := range f.Repos {
		if (r.Move == "old" || r.Move == "moving") && sameDir(r.CommonDir, common) {
			return fmt.Sprintf("its record for %s is not moved to this service yet (move is %q)", r.Server, r.Move)
		}
	}
	return ""
}

// lockServers takes the lock of every server directory in common that is not
// skipped. A nil release means another process holds one.
func lockServers(common string, skip []string) (release func(), err error) {
	root := filepath.Join(common, "rig-relay")
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return func() {}, nil
	}
	if err != nil {
		return nil, err
	}
	var unlocks []func() error
	release = func() {
		for _, unlock := range unlocks {
			_ = unlock()
		}
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		url, err := os.ReadFile(filepath.Join(root, e.Name(), "server"))
		// An empty file is being rewritten by the relay that holds the lock.
		if errors.Is(err, os.ErrNotExist) || err == nil && (len(url) == 0 || slices.Contains(skip, string(url))) {
			continue
		}
		var dir *state.Dir
		var unlock func() error
		if err == nil {
			dir, err = state.Open(common, string(url))
		}
		if err == nil {
			unlock, err = dir.Lock()
		}
		if err != nil {
			release()
			if errors.Is(err, state.ErrLocked) {
				err = nil
			}
			return nil, err
		}
		unlocks = append(unlocks, unlock)
	}
	return release, nil
}

// refused says why NewID would refuse a folder that is held, or "". skip are
// the servers whose pairs run here.
func refused(f machine.File, common string, skip []string) string {
	if why := movedByHand(f, common); why != "" {
		return why
	}
	release, err := lockServers(common, skip)
	if err != nil {
		return err.Error()
	}
	if release == nil {
		return lockHeld
	}
	release()
	return ""
}

const refusedText = "; rig-relay new-id would refuse: "

// claimedFolder is how the holder of an id is named beside the folder at path.
func claimedFolder(holder, path string) string {
	if folder := folderOf(holder); !samePath(folder, path, filepath.Dir) {
		return folder
	}
	return holder
}

// HeldClone says why the folder at path, with the git directory common, is held
// by v, and the command that ends it: "" if new-id would refuse.
func HeldClone(machinePath, configPath, path, common string, v state.Verdict, skip []string) (reason, command string) {
	switch {
	case v.Holder != "":
		reason = fmt.Sprintf("%s has the relay clone id or the login entry of %s, as a copied or moved folder does", path, claimedFolder(v.Holder, path))
	default:
		reason = fmt.Sprintf("%s has a relay claim that is damaged, or that a rig-relay new-id did not finish", path)
	}
	f, err := machine.Load(machinePath)
	why := ""
	if err != nil {
		why = err.Error()
	} else {
		why = refused(f, common, skip)
	}
	if why != "" {
		return reason + refusedText + why, ""
	}
	return reason, "rig-relay new-id --repo " + quote(path) + ConfigFlag(configPath)
}

// Places is where the folders are listed that the clone rule looks at.
func Places(home, machinePath, configPath string, skipped func(dir string, err error)) state.Places {
	return state.Places{
		Home: home, MachinePath: machinePath, ConfigPath: configPath, Skipped: skipped,
		CommonDir: func(ctx context.Context, path string) (string, error) {
			return source.Runner{Repo: path}.CommonDir(ctx)
		},
	}
}

// afterNewIDWrite stands for a kill after the nth write of NewID; tests set it.
var afterNewIDWrite = func(int) error { return nil }

// NewIDResult is what NewID did.
type NewIDResult struct {
	Folder, ID string
	Notes      []string // what it carried, and what to run next
}

// carried is what the new id takes over from the claimed folder.
type carried struct {
	remote string                  // for config.json and for a record with none
	found  bool                    // a record of the original
	off    map[string]machine.Repo // by server, the original's record
	on     []string                // servers that get a record for the remote
}

func carry(ctx context.Context, f machine.File, saved relayconf.Saved, p state.Places, common, id, holder string, remotes []machine.Remote) (carried, error) {
	c := carried{off: map[string]machine.Repo{}}
	old := map[string]machine.Repo{} // the last record of each server counts
	own := map[string]bool{}         // the remotes the folder chose itself
	for _, r := range f.Repos {
		if r.Remote != "" && state.SameDir(r.CommonDir, common) {
			own[r.Remote] = true
		}
		if holder != "" && !state.SameDir(r.CommonDir, common) && state.SameDir(r.CommonDir, holder) {
			old[r.Server] = r
		}
	}
	c.found = len(old) > 0
	servers := slices.Sorted(maps.Keys(old))
	if entry := saved.Clones[id]; entry.Remote != "" && entry.Path != "" {
		if dir, err := p.CommonDir(ctx, entry.Path); err == nil && state.SameDir(dir, common) {
			c.remote = entry.Remote
		}
	}
	if c.remote == "" && len(own) == 1 {
		c.remote = slices.Collect(maps.Keys(own))[0]
	}
	for _, s := range servers {
		c.remote = cmp.Or(c.remote, old[s].Remote)
		if !old[s].On {
			c.off[s] = old[s]
		}
	}
	c.remote = cmp.Or(c.remote, saved.Clones[id].Remote)
	offHere := slices.ContainsFunc(f.Repos, func(r machine.Repo) bool { return !r.On && state.SameDir(r.CommonDir, common) })
	if c.remote == "" && len(own) == 0 {
		// An off record holds the folder from each server with no record of its
		// own, so those the original is on at get one.
		if len(c.off) > 0 && !offHere {
			c.on = slices.DeleteFunc(servers, func(s string) bool { return !old[s].On })
		}
		return c, nil
	}
	// A server with no record of the original counts only if its rules allow
	// the repo.
	rules := f
	rules.Repos = slices.DeleteFunc(slices.Clone(f.Repos), func(r machine.Repo) bool { return state.SameDir(r.CommonDir, common) })
	for _, r := range f.Rules {
		if r.Action != machine.ActionAllow || slices.Contains(servers, r.Server) {
			continue
		}
		d, err := rules.Decide(common, r.Server, remotes)
		if err != nil {
			return c, err
		}
		if d.Allowed {
			servers = append(servers, r.Server)
		}
	}
	// Off at one server with a chosen remote is off at all of them.
	if len(c.off) > 0 {
		for _, s := range servers {
			if _, ok := c.off[s]; !ok {
				c.off[s] = old[s]
			}
		}
		return c, nil
	}
	// An on record is added only to give it the remote.
	if !offHere && c.remote != "" {
		c.on = servers
	}
	return c, nil
}

// apply writes c into the records of common, which then name no login.
func (c carried) apply(f *machine.File, common, folder string) {
	has := map[string]bool{}
	for i := range f.Repos {
		r := &f.Repos[i]
		if !state.SameDir(r.CommonDir, common) {
			continue
		}
		has[r.Server] = true
		r.Account, r.Remote = "", cmp.Or(r.Remote, c.remote)
		if _, off := c.off[r.Server]; off {
			r.On = false
		}
	}
	add := func(server string, on bool, key string) {
		if !has[server] {
			has[server] = true
			f.Repos = append(f.Repos, machine.Repo{CommonDir: common, Server: server, Repo: key, On: on,
				Path: folder, Remote: c.remote, Move: "moved"})
		}
	}
	for _, s := range slices.Sorted(maps.Keys(c.off)) {
		add(s, false, c.off[s].Repo)
	}
	for _, s := range c.on {
		add(s, true, "")
	}
}

// NewID gives the clone at repo an id of its own, if it is held. It makes no
// request and keeps the cursors. It writes config.json, the record, the id and
// the claim, in that order, after the claim of a held folder that has none.
func NewID(ctx context.Context, machinePath, configPath, repo string) (NewIDResult, error) {
	var none NewIDResult
	common, err := source.Runner{Repo: repo}.CommonDir(ctx)
	if err != nil {
		return none, err
	}
	f, err := machine.Load(machinePath)
	if err != nil {
		return none, err
	}
	if why := movedByHand(f, common); why != "" {
		return none, errors.New(why)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return none, err
	}
	places := Places(home, machinePath, configPath, nil)
	v := state.Look(ctx, places, common)
	if v.Standing == state.Unknown {
		return none, v.Err
	}
	// An owner whose login another record names is held too.
	holder := cmp.Or(v.Holder, state.NamedElsewhere(f, common, v.ID, ""))
	if v.Standing == state.Owner && holder == "" {
		return none, fmt.Errorf("no other folder has the clone id or login entry of %s; nothing to do", folderOf(common))
	}
	var saved relayconf.Saved
	if configPath != "" {
		if saved, err = relayconf.ReadSaved(configPath, ""); err != nil {
			return none, err
		}
	}
	release, err := lockBriefly(ctx, common)
	if err != nil {
		return none, err
	}
	defer release()

	id, err := state.NewCloneID()
	if err != nil {
		return none, err
	}
	folder, err := repos.PathFor(ctx, common, "")
	if err != nil {
		return none, err
	}
	if sameDir(folder, common) {
		folder = folderOf(common)
	}
	found, err := source.Runner{Repo: repo}.Remotes(ctx)
	if err != nil {
		return none, err
	}
	c, err := carry(ctx, f, saved, places, common, v.ID, holder, machineRemotes(found))
	if err != nil {
		return none, err
	}
	if err := claimHeld(ctx, places, common); err != nil {
		return none, err
	}
	step := 0
	if err := afterNewIDWrite(step); err != nil {
		return none, err
	}
	for _, write := range []func() error{
		func() error {
			// An entry is only for the remote: uninstall lists each one.
			if configPath == "" || c.remote == "" {
				return nil
			}
			return relayconf.UpdateSaved(configPath, "", func(s *relayconf.Saved) error {
				s.Clones[id] = relayconf.Clone{Path: folder, Remote: c.remote}
				return nil
			})
		},
		func() error {
			return machine.Update(machinePath, func(f *machine.File) error {
				c.apply(f, common, folder)
				return nil
			})
		},
		func() error { return state.WriteCloneID(common, id) },
		func() error { return state.WriteClaim(common, state.Claim{ID: id, Path: common}) },
	} {
		if err := write(); err != nil {
			return none, err
		}
		step++
		if err := afterNewIDWrite(step); err != nil {
			return none, err
		}
	}

	out := NewIDResult{Folder: folder, ID: id}
	note := func(format string, a ...any) { out.Notes = append(out.Notes, fmt.Sprintf(format, a...)) }
	if c.remote != "" {
		note("the chosen remote %q is kept", redacted(c.remote))
	}
	differs := map[string]string{} // by server, a record's remote unlike config.json's
	for _, r := range f.Repos {
		if r.Remote != "" && r.Remote != c.remote && state.SameDir(r.CommonDir, common) {
			differs[r.Server] = r.Remote
		}
	}
	for _, s := range slices.Sorted(maps.Keys(differs)) {
		note("at %s the record keeps its own remote %q", s, redacted(differs[s]))
	}
	for _, s := range slices.Sorted(maps.Keys(c.off)) {
		note("off at %s, as the original is; turn it on with:\n%s", s,
			InstallCommand(configPath, folder, s, c.off[s].Environment, f.Stores[s])+ConfigFlag(configPath))
	}
	if !c.found {
		note("no record of the original was found, so it goes on as not off")
	}
	if holder != "" {
		if _, err := os.Stat(holder); errors.Is(err, os.ErrNotExist) {
			gone := claimedFolder(holder, folder)
			note("%s is gone; if it is gone for good, end its login with:\nrig-relay uninstall --repo %s", gone, quote(gone)+ConfigFlag(configPath))
		}
	}
	return out, nil
}

var errUnwritten = errors.New("machine.json stays as it is")

// claimHeld writes the claim of a held folder that has none, so that a kill
// after the record names no login cannot leave it the owner. It asks the rule
// again, under the lock of machine.json as state.Settle does.
func claimHeld(ctx context.Context, p state.Places, common string) error {
	err := machine.Update(p.MachinePath, func(*machine.File) error {
		v := state.Look(ctx, p, common)
		if v.Standing == state.Unknown {
			return v.Err
		}
		if v.Standing == state.Held && v.Write != nil {
			if err := state.WriteClaim(common, *v.Write); err != nil {
				return err
			}
		}
		return errUnwritten
	})
	if errors.Is(err, errUnwritten) {
		return nil
	}
	return err
}

// lockBriefly takes every lock, waiting out a serve that holds one while it
// looks at the folder.
func lockBriefly(ctx context.Context, common string) (func(), error) {
	for end := time.Now().Add(2 * time.Second); ; {
		release, err := lockServers(common, nil)
		if err != nil || release != nil {
			return release, err
		}
		if time.Now().After(end) {
			return nil, errors.New(lockHeld)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}
