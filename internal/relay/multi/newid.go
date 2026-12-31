package multi

// A copied folder (cp -R) has the clone id of its original, and the server ends
// the token of the same repo and clone id at each new one. Such a folder is held
// until NewID gives it an id of its own; serve never changes one.

import (
	"context"
	"errors"
	"fmt"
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

// clashWith is the folder, not common, whose clone id or login entry common
// would join key with, or "". joining are the folders that join now.
func clashWith(f machine.File, joining []string, common, id, key string) string {
	mine, err := os.Stat(common)
	if err != nil {
		return ""
	}
	another := func(other string) (there, is bool) {
		theirs, err := os.Stat(other)
		if errors.Is(err, os.ErrNotExist) {
			return false, filepath.Clean(other) != filepath.Clean(common)
		}
		return err == nil, err != nil || !os.SameFile(mine, theirs)
	}
	has := func(other string) bool {
		got, err := state.NewReader(other, "").CloneID()
		return err == nil && got == id
	}
	for _, other := range joining {
		if there, is := another(other); there && is && has(other) {
			return other
		}
	}
	for _, r := range f.Repos {
		there, is := another(r.CommonDir)
		if !is {
			continue
		}
		named := r.Account == "svc:"+id+"@"+r.Server
		// A folder that is gone, whose record has this key, is where common
		// was before a move.
		if there && has(r.CommonDir) || named && (there || r.Repo != key) {
			return r.CommonDir
		}
	}
	return ""
}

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

// chosenByOldRelay says why an old relay may still use id in common, or "": it
// finds the remote it was told to send in config.json by the clone id.
func chosenByOldRelay(ctx context.Context, configPath, common, id string) (string, error) {
	if configPath == "" {
		return "", nil
	}
	saved, err := relayconf.ReadSaved(configPath, "")
	if err != nil {
		return "", err
	}
	entry := saved.Clones[id]
	if entry.Remote == "" || entry.Path == "" {
		return "", nil
	}
	if _, err := os.Stat(entry.Path); errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	theirs, err := source.Runner{Repo: entry.Path}.CommonDir(ctx)
	if err != nil {
		return "", fmt.Errorf("read %s, which %s names: %w", entry.Path, configPath, err)
	}
	if !sameDir(theirs, common) {
		return "", nil
	}
	return fmt.Sprintf("%s names remote %q for this id, which an old relay of this folder may still use; remove it once no old relay does",
		configPath, redacted(entry.Remote)), nil
}

// lockServers takes the lock of every server directory in common that is not
// skipped. A nil release means another process holds one.
func lockServers(common string, skip []string) (release func(), err error) {
	root := filepath.Join(common, "rig-relay")
	entries, err := os.ReadDir(root)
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

// refused says why NewID would refuse a folder that clashes, or "". skip are
// the servers whose pairs run here.
func refused(ctx context.Context, f machine.File, configPath, common, id string, skip []string) string {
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
	why, err := chosenByOldRelay(ctx, configPath, common, id)
	if err != nil {
		return err.Error()
	}
	return why
}

// NewID gives the clone at repo an id of its own, if it clashes with another
// folder and nothing may still use the id it has. It makes no request, keeps
// the cursors and writes no login entry, machine.json or config.json. It
// returns the folder.
func NewID(ctx context.Context, machinePath, configPath, repo string) (NewIDResult, error) {
	folder, err := newID(ctx, machinePath, configPath, repo)
	return NewIDResult{Folder: folder}, err
}

// NewIDResult is what NewID did.
type NewIDResult struct {
	Folder, ID string
	Notes      []string // what it carried, and what to run next
}

func newID(ctx context.Context, machinePath, configPath, repo string) (string, error) {
	common, err := source.Runner{Repo: repo}.CommonDir(ctx)
	if err != nil {
		return "", err
	}
	f, err := machine.Load(machinePath)
	if err != nil {
		return "", err
	}
	if why := movedByHand(f, common); why != "" {
		return "", errors.New(why)
	}
	id, err := state.NewReader(common, "").CloneID()
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	server, err := clashingServer(ctx, machinePath, f, common, id)
	if err != nil {
		return "", err
	}
	if server == "" {
		return "", fmt.Errorf("no other folder has the clone id or login entry of %s; nothing to do", folderOf(common))
	}
	release, err := lockBriefly(ctx, common)
	if err != nil {
		return "", err
	}
	defer release()
	why, err := chosenByOldRelay(ctx, configPath, common, id)
	if err != nil {
		return "", err
	}
	if why != "" {
		return "", errors.New(why)
	}
	dir, err := state.Open(common, server)
	if err != nil {
		return "", err
	}
	if err := os.Remove(filepath.Join(common, "rig-relay", "clone-id")); err != nil {
		return "", err
	}
	if _, err := dir.CloneID(); err != nil {
		return "", err
	}
	return folderOf(common), nil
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

// clashingServer is a server whose join by common would clash, or "".
func clashingServer(ctx context.Context, machinePath string, f machine.File, common, id string) (string, error) {
	if id == "" {
		return "", nil
	}
	old := ""
	var servers []string
	for _, r := range f.Repos {
		if !sameDir(r.CommonDir, common) {
			continue
		}
		servers = append(servers, r.Server)
		if r.Path != "" {
			old = r.Path
		}
	}
	path, err := repos.PathFor(ctx, common, old)
	if err != nil {
		return "", err
	}
	found, err := source.Runner{Repo: path}.Remotes(ctx)
	if err != nil {
		return "", err
	}
	remotes := machineRemotes(found)
	allowed, err := f.Servers(common, remotes)
	if err != nil {
		return "", err
	}
	for _, a := range allowed {
		servers = append(servers, a.Server)
	}
	for _, server := range servers {
		b, err := basisOf(machinePath, f, common, server, path, remotes, false)
		var held *refusal
		if errors.As(err, &held) || errors.Is(err, errOld) {
			continue // no join for this server
		}
		if err != nil {
			return "", err
		}
		if clashWith(f, nil, common, id, b.key) != "" {
			return server, nil
		}
	}
	return "", nil
}

// afterNewIDWrite stands for a kill after the nth write of NewID; tests set it.
var afterNewIDWrite = func(int) error { return nil }
