package state

// What Rule reads is gathered here, and what it says to write is written.

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/AindriuB/rig-hq/internal/relay/machine"
	"github.com/AindriuB/rig-hq/internal/relay/relayconf"
)

// lookLimit is how long another folder has to answer.
const lookLimit = 2 * time.Second

// Places is where the known folders are listed.
type Places struct {
	Home, MachinePath string
	ConfigPath        string // config.json; "" means none
	// CommonDir is the git common directory of a folder config.json names.
	CommonDir func(ctx context.Context, path string) (string, error)
	// Skipped is told of a folder that does not count, as it cannot be read.
	Skipped func(dir string, err error)
}

// Look says whose the id of common is, and writes nothing.
func Look(ctx context.Context, p Places, common string) Verdict {
	f, merr := machine.Load(p.MachinePath)
	return Rule(p.facts(ctx, common, f, merr, map[string]bool{}))
}

var errKeep = errors.New("machine.json stays as it is")

// Settle is Look that writes what the rule says, under the lock of
// machine.json. Other folders are first read without the lock.
func Settle(ctx context.Context, p Places, common string) Verdict {
	bad := map[string]bool{}
	f, merr := machine.Load(p.MachinePath)
	v := Rule(p.facts(ctx, common, f, merr, bad))
	if v.Write == nil && !v.SetID {
		return v
	}
	err := machine.Update(p.MachinePath, func(f *machine.File) error {
		v = Rule(p.facts(ctx, common, *f, nil, bad))
		if err := apply(common, &v); err != nil {
			return err
		}
		return errKeep
	})
	if !errors.Is(err, errKeep) {
		return Verdict{ID: v.ID, Err: err}
	}
	return v
}

// apply writes the id, then the claim.
func apply(common string, v *Verdict) error {
	if v.Write != nil && v.Write.ID == "" {
		if err := os.MkdirAll(claimRoot(common), 0o700); err != nil {
			return err
		}
		id, err := (&Dir{root: claimRoot(common)}).CloneID()
		if err != nil {
			return err
		}
		v.ID, v.Write.ID = id, id
	}
	if v.SetID {
		if err := WriteCloneID(common, v.ID); err != nil {
			return err
		}
		v.SetID = false
	}
	if v.Write != nil {
		if err := WriteClaim(common, *v.Write); err != nil {
			return err
		}
		v.Write = nil
	}
	return nil
}

// facts gathers for Rule. bad are the folders that did not answer before.
func (p Places) facts(ctx context.Context, common string, f machine.File, merr error, bad map[string]bool) Facts {
	out := readOwn(common)
	out.MachineErr = merr
	if merr != nil || out.IDErr != nil || out.ClaimErr != nil || out.Claim != nil || out.Damaged || out.ID == "" {
		return out
	}
	var saved relayconf.Saved
	if p.ConfigPath != "" {
		// A config.json that cannot be read names no folder.
		saved, _ = relayconf.ReadSaved(p.ConfigPath, "")
	}
	named := saved.Clones[out.ID].Path
	out.On = isOn(f, common)
	out.Fits = namesLogin(f, common, out.ID) || p.isAt(ctx, named, common)
	out.Named = NamedElsewhere(f, common, out.ID, "")

	dirs := listed(p.Home)
	for _, r := range f.Repos {
		dirs = append(dirs, filepath.Clean(r.CommonDir))
	}
	for _, c := range saved.Clones {
		if c.Path == "" || p.CommonDir == nil || bad[c.Path] {
			continue
		}
		lctx, cancel := context.WithTimeout(ctx, lookLimit)
		if dir, err := p.CommonDir(lctx, c.Path); err == nil {
			dirs = append(dirs, dir)
		} else {
			bad[c.Path] = true // it is not asked a second time
		}
		cancel()
	}
	slices.Sort(dirs)
	here, err := os.Stat(common)
	if err != nil {
		out.ClaimedErr = err
		return out
	}
	seen := []os.FileInfo{here}
	for _, dir := range slices.Compact(dirs) {
		if bad[dir] {
			continue
		}
		o, info, err := p.other(ctx, dir, common, named, out.ID, f)
		if err != nil {
			bad[dir] = true
			if p.Skipped != nil {
				p.Skipped(dir, err)
			}
			continue
		}
		if info == nil || slices.ContainsFunc(seen, func(s os.FileInfo) bool { return os.SameFile(s, info) }) {
			continue
		}
		seen = append(seen, info)
		out.Others = append(out.Others, o)
	}
	return out
}

var errDamaged = errors.New("its claim file is damaged")

// other reads another folder, within lookLimit. info is nil for one that is gone.
func (p Places) other(ctx context.Context, dir, common, named, id string, f machine.File) (Other, os.FileInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, lookLimit)
	defer cancel()
	type answer struct {
		o    Other
		info os.FileInfo
		err  error
	}
	done := make(chan answer, 1)
	go func() {
		info, err := os.Stat(dir)
		if errors.Is(err, fs.ErrNotExist) {
			done <- answer{}
			return
		}
		if err != nil {
			done <- answer{err: err}
			return
		}
		own := readOwn(dir)
		if err := errors.Join(own.IDErr, own.ClaimErr); err != nil || own.Damaged {
			done <- answer{err: errors.Join(err, errDamaged)}
			return
		}
		o := Other{Common: dir, ID: own.ID, Claim: own.Claim, On: isOn(f, dir),
			Fits: namesLogin(f, dir, id) || p.isAt(ctx, named, dir)}
		if own.Claim != nil {
			// A claimed path that cannot be read still holds the id.
			o.Leads, _ = leads(own.Claim.Path, common)
		}
		done <- answer{o: o, info: info}
	}()
	select {
	case a := <-done:
		return a.o, a.info, a.err
	case <-ctx.Done():
		return Other{}, nil, ctx.Err()
	}
}

// isAt says whether the folder path has the git directory common.
func (p Places) isAt(ctx context.Context, path, common string) bool {
	if path == "" {
		return false
	}
	if SameDir(path, common) || SameDir(filepath.Join(path, ".git"), common) {
		return true
	}
	if p.CommonDir == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, lookLimit)
	defer cancel()
	dir, err := p.CommonDir(ctx, path)
	return err == nil && SameDir(dir, common)
}

// listed are the git directories in the files rig writes. Unlike repos.List it
// deletes nothing.
func listed(home string) (out []string) {
	dir := filepath.Join(home, ".rig", "repos")
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		var f struct {
			V         int    `json:"v"`
			CommonDir string `json:"commonDir"`
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err == nil && json.Unmarshal(b, &f) == nil && f.V == 1 && filepath.IsAbs(f.CommonDir) {
			out = append(out, f.CommonDir)
		}
	}
	return out
}

// SameDir says whether a and b are one directory that is there, or one path.
func SameDir(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	x, err := os.Stat(a)
	if err != nil {
		return false
	}
	y, err := os.Stat(b)
	return err == nil && os.SameFile(x, y)
}

func isOn(f machine.File, common string) bool {
	return slices.ContainsFunc(f.Repos, func(r machine.Repo) bool { return r.On && SameDir(r.CommonDir, common) })
}

func loginOf(account, id string) bool { return strings.HasPrefix(account, "svc:"+id+"@") }

// namesLogin says whether a record of common names a login of id.
func namesLogin(f machine.File, common, id string) bool {
	return slices.ContainsFunc(f.Repos, func(r machine.Repo) bool { return loginOf(r.Account, id) && SameDir(r.CommonDir, common) })
}

// NamedElsewhere is the git directory of a record of another folder than common
// that names the login of id at server, or at any server with "".
func NamedElsewhere(f machine.File, common, id, server string) string {
	if id == "" {
		return ""
	}
	for _, r := range f.Repos {
		is := loginOf(r.Account, id)
		if server != "" {
			is = r.Account == "svc:"+id+"@"+server
		}
		if is && !SameDir(r.CommonDir, common) {
			return filepath.Clean(r.CommonDir)
		}
	}
	return ""
}

// CountOff is f with each off record that names common by another path counted
// for common, for the decision of what is sent.
func CountOff(f machine.File, common string) machine.File {
	var more []machine.Repo
	for _, r := range f.Repos {
		if !r.On && filepath.Clean(r.CommonDir) != filepath.Clean(common) && SameDir(r.CommonDir, common) {
			r.CommonDir = common
			more = append(more, r)
		}
	}
	if more != nil {
		f.Repos = append(slices.Clone(f.Repos), more...)
	}
	return f
}
