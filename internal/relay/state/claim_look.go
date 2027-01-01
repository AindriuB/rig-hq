package state

// What Rule reads is gathered here, and what it says to write is written.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/AindriuB/rig-hq/internal/relay/machine"
	"github.com/AindriuB/rig-hq/internal/relay/relayconf"
)

// lookLimit is how long another folder has to answer.
const lookLimit = 2 * time.Second

// statFile is os.Stat; tests make it hang.
var statFile = os.Stat

// flights holds the one stat running for each path, so that a folder that hangs
// keeps one goroutine, however often it is asked.
var flights sync.Map // path -> *flight

type flight struct {
	done chan struct{}
	info os.FileInfo
	err  error
}

// looker reads folders that may hang, each within lookLimit, and does not ask a
// second time about one that did not answer.
type looker struct {
	ctx  context.Context
	dead map[string]error // by path, or "git:" and path for what git was asked
	bad  map[string]bool  // the folders that do not count
}

func newLooker(ctx context.Context) looker {
	return looker{ctx: ctx, dead: map[string]error{}, bad: map[string]bool{}}
}

func (l looker) stat(path string) (os.FileInfo, error) {
	if err := l.dead[path]; err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(l.ctx, lookLimit)
	defer cancel()
	f := &flight{done: make(chan struct{})}
	if running, ok := flights.LoadOrStore(path, f); ok {
		f = running.(*flight)
	} else {
		stat := statFile
		go func() {
			f.info, f.err = stat(path)
			flights.Delete(path)
			close(f.done)
		}()
	}
	select {
	case <-f.done:
		return f.info, f.err
	case <-ctx.Done():
		l.dead[path] = fmt.Errorf("%s does not answer: %w", path, ctx.Err())
		return nil, l.dead[path]
	}
}

func (l looker) same(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	x, err := l.stat(a)
	if err != nil {
		return false
	}
	y, err := l.stat(b)
	return err == nil && os.SameFile(x, y)
}

// commonDir asks git through ask. A path it failed for is not asked again.
func (l looker) commonDir(ask func(context.Context, string) (string, error), path string) (string, error) {
	key := "git:" + path
	if err := l.dead[key]; err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(l.ctx, lookLimit)
	defer cancel()
	type answer struct {
		dir string
		err error
	}
	done := make(chan answer, 1)
	go func() {
		dir, err := ask(ctx, path)
		done <- answer{dir, err}
	}()
	var a answer
	select {
	case a = <-done:
	case <-ctx.Done():
		a.err = ctx.Err()
	}
	if a.err != nil {
		l.dead[key] = a.err
	}
	return a.dir, a.err
}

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
	return Rule(p.facts(newLooker(ctx), common, f, merr))
}

var errKeep = errors.New("machine.json stays as it is")

// Settle is Look that writes what the rule says, under the lock of
// machine.json. Other folders are first read without the lock.
func Settle(ctx context.Context, p Places, common string) Verdict {
	l := newLooker(ctx)
	f, merr := machine.Load(p.MachinePath)
	v := Rule(p.facts(l, common, f, merr))
	if v.Write == nil && !v.SetID {
		return v
	}
	err := machine.Update(p.MachinePath, func(f *machine.File) error {
		v = Rule(p.facts(l, common, *f, nil))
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

// facts gathers for Rule.
func (p Places) facts(l looker, common string, f machine.File, merr error) Facts {
	out := readOwn(l, common)
	out.MachineErr = merr
	if merr != nil || out.IDErr != nil || out.ClaimErr != nil || out.Claim != nil || out.Damaged || out.ID == "" {
		return out
	}
	var saved relayconf.Saved
	if p.ConfigPath != "" {
		// A config.json that cannot be read names no folder.
		saved, _ = relayconf.ReadSaved(p.ConfigPath, "")
	}
	// The git directory of every folder config.json names is asked for once,
	// outside the time of any other folder.
	named, namedDir := saved.Clones[out.ID].Path, ""
	dirs := listed(p.Home)
	for _, c := range saved.Clones {
		if c.Path == "" || p.CommonDir == nil {
			continue
		}
		asked := l.dead["git:"+c.Path] != nil
		dir, err := l.commonDir(p.CommonDir, c.Path)
		switch {
		case err == nil:
			dirs = append(dirs, dir)
			if c.Path == named {
				namedDir = dir
			}
		case !asked && errors.Is(err, context.DeadlineExceeded) && p.Skipped != nil:
			p.Skipped(c.Path, err)
		}
	}
	isNamed := func(dir string) bool {
		return named != "" && (l.same(named, dir) || l.same(filepath.Join(named, ".git"), dir) ||
			namedDir != "" && l.same(namedDir, dir))
	}
	out.On = l.isOn(f, common)
	out.Fits = l.namesLogin(f, common, out.ID) || isNamed(common)
	out.Named = l.namedElsewhere(f, common, out.ID, "")

	for _, r := range f.Repos {
		dirs = append(dirs, filepath.Clean(r.CommonDir))
	}
	slices.Sort(dirs)
	here, err := l.stat(common)
	if err != nil {
		out.ClaimedErr = err
		return out
	}
	seen := []os.FileInfo{here}
	for _, dir := range slices.Compact(dirs) {
		if l.bad[dir] {
			continue
		}
		own, info, err := l.other(dir)
		if err != nil {
			l.bad[dir] = true
			if p.Skipped != nil {
				p.Skipped(dir, err)
			}
			continue
		}
		if info == nil || slices.ContainsFunc(seen, func(s os.FileInfo) bool { return os.SameFile(s, info) }) {
			continue
		}
		seen = append(seen, info)
		o := Other{Common: dir, ID: own.ID, Claim: own.Claim, On: l.isOn(f, dir),
			Fits: l.namesLogin(f, dir, out.ID) || isNamed(dir)}
		if own.Claim != nil {
			// A claimed path that cannot be read still holds the id.
			o.Leads, _ = l.leads(own.Claim.Path, common)
		}
		out.Others = append(out.Others, o)
	}
	return out
}

var errDamaged = errors.New("its claim file is damaged")

// other reads the files of another folder, within lookLimit. info is nil for one
// that is gone.
func (l looker) other(dir string) (Facts, os.FileInfo, error) {
	if err := l.dead[dir]; err != nil {
		return Facts{}, nil, err
	}
	ctx, cancel := context.WithTimeout(l.ctx, lookLimit)
	defer cancel()
	type answer struct {
		own  Facts
		info os.FileInfo
		err  error
	}
	done := make(chan answer, 1)
	stat := statFile
	go func() {
		info, err := stat(dir)
		if errors.Is(err, fs.ErrNotExist) {
			done <- answer{}
			return
		}
		if err != nil {
			done <- answer{err: err}
			return
		}
		own := readFiles(dir)
		if err := errors.Join(own.IDErr, own.ClaimErr); err != nil || own.Damaged {
			done <- answer{err: errors.Join(err, errDamaged)}
			return
		}
		done <- answer{own: own, info: info}
	}()
	select {
	case a := <-done:
		return a.own, a.info, a.err
	case <-ctx.Done():
		l.dead[dir] = ctx.Err()
		return Facts{}, nil, ctx.Err()
	}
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
func SameDir(a, b string) bool { return newLooker(context.Background()).same(a, b) }

func (l looker) isOn(f machine.File, common string) bool {
	return slices.ContainsFunc(f.Repos, func(r machine.Repo) bool { return r.On && l.same(r.CommonDir, common) })
}

func loginOf(account, id string) bool { return strings.HasPrefix(account, "svc:"+id+"@") }

// namesLogin says whether a record of common names a login of id.
func (l looker) namesLogin(f machine.File, common, id string) bool {
	return slices.ContainsFunc(f.Repos, func(r machine.Repo) bool { return loginOf(r.Account, id) && l.same(r.CommonDir, common) })
}

// NamedElsewhere is the git directory of a record of another folder than common
// that names the login of id at server, or at any server with "".
func NamedElsewhere(f machine.File, common, id, server string) string {
	return newLooker(context.Background()).namedElsewhere(f, common, id, server)
}

func (l looker) namedElsewhere(f machine.File, common, id, server string) string {
	if id == "" {
		return ""
	}
	for _, r := range f.Repos {
		is := loginOf(r.Account, id)
		if server != "" {
			is = r.Account == "svc:"+id+"@"+server
		}
		if is && !l.same(r.CommonDir, common) {
			return filepath.Clean(r.CommonDir)
		}
	}
	return ""
}

// CountOff is f with each off record that names common by another path counted
// for common, for the decision of what is sent.
func CountOff(f machine.File, common string) machine.File {
	l := newLooker(context.Background())
	var more []machine.Repo
	for _, r := range f.Repos {
		if !r.On && filepath.Clean(r.CommonDir) != filepath.Clean(common) && l.same(r.CommonDir, common) {
			r.CommonDir = common
			more = append(more, r)
		}
	}
	if more != nil {
		f.Repos = append(slices.Clone(f.Repos), more...)
	}
	return f
}
