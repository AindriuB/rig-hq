package state

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/relay/machine"
	"github.com/AindriuB/rig-hq/internal/relay/relayconf"
)

type claimEnv struct {
	t    *testing.T
	root string
	p    Places
}

func newClaimEnv(t *testing.T) *claimEnv {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	ok(t, err)
	e := &claimEnv{t: t, root: root}
	e.p = Places{Home: filepath.Join(root, "home"), MachinePath: filepath.Join(root, "cfg", "machine.json"),
		ConfigPath: filepath.Join(root, "cfg", "config.json")}
	ok(t, os.MkdirAll(filepath.Join(root, "cfg"), 0o700))
	return e
}

func ok(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// folder makes a git directory, with id in it unless "".
func (e *claimEnv) folder(name, id string) string {
	e.t.Helper()
	dir := filepath.Join(e.root, name, ".git")
	ok(e.t, os.MkdirAll(filepath.Join(dir, "rig-relay"), 0o700))
	if id != "" {
		ok(e.t, WriteCloneID(dir, id))
	}
	return dir
}

func (e *claimEnv) record(dir, account string, on bool) {
	e.t.Helper()
	ok(e.t, machine.Update(e.p.MachinePath, func(f *machine.File) error {
		f.Repos = append(f.Repos, machine.Repo{CommonDir: dir, Server: "https://hq.example", On: on, Account: account, Move: "moved"})
		return nil
	}))
}

func (e *claimEnv) claim(dir string) Claim {
	e.t.Helper()
	var c Claim
	b, err := os.ReadFile(ClaimPath(dir))
	ok(e.t, err)
	ok(e.t, json.Unmarshal(b, &c))
	return c
}

func (e *claimEnv) settle(dir string) Verdict { return Settle(context.Background(), e.p, dir) }

// want settles dir and checks the standing, the holder and the claim left.
func (e *claimEnv) want(dir string, standing Standing, holder, claimed string) Verdict {
	e.t.Helper()
	v := e.settle(dir)
	if v.Standing != standing || v.Holder != holder {
		e.t.Fatalf("%+v, want standing %d holder %q", v, standing, holder)
	}
	if got := e.claim(dir); got.Path != claimed || got.ID != v.ID {
		e.t.Fatalf("claim %+v, want id %q path %q", got, v.ID, claimed)
	}
	return v
}

const login = "svc:c-one@https://hq.example"

func TestClaimRow1OwnerByAnyPath(t *testing.T) {
	e := newClaimEnv(t)
	x := e.folder("x", "c-one")
	link := filepath.Join(e.root, "link")
	ok(t, os.Symlink(filepath.Dir(x), link))
	ok(t, WriteClaim(x, Claim{"c-one", filepath.Join(link, ".git")}))
	before, _ := os.ReadFile(ClaimPath(x))
	if v := e.settle(x); v.Standing != Owner || v.ID != "c-one" {
		t.Fatalf("%+v", v)
	}
	if after, _ := os.ReadFile(ClaimPath(x)); string(after) != string(before) {
		t.Fatalf("claim rewritten: %s", after)
	}
}

func TestClaimRow2ClaimedElsewhereOrGone(t *testing.T) {
	e := newClaimEnv(t)
	x, other := e.folder("x", "c-one"), e.folder("other", "c-one")
	for _, path := range []string{other, filepath.Join(e.root, "gone", ".git")} {
		ok(t, WriteClaim(x, Claim{"c-one", path}))
		e.want(x, Held, path, path)
	}
}

func TestClaimRow3CannotTell(t *testing.T) {
	for name, spoil := range map[string]func(e *claimEnv, x string){
		"the id file": func(e *claimEnv, x string) {
			p := filepath.Join(x, "rig-relay", "clone-id")
			ok(e.t, os.Remove(p))
			ok(e.t, os.Mkdir(p, 0o700))
		},
		"the claim": func(e *claimEnv, x string) { ok(e.t, os.Mkdir(ClaimPath(x), 0o700)) },
		"the claimed path": func(e *claimEnv, x string) {
			loop := filepath.Join(e.root, "loop")
			ok(e.t, os.Symlink(loop, loop))
			ok(e.t, WriteClaim(x, Claim{"c-one", loop}))
		},
		"machine.json": func(e *claimEnv, x string) {
			ok(e.t, os.MkdirAll(filepath.Dir(e.p.MachinePath), 0o700))
			ok(e.t, os.WriteFile(e.p.MachinePath, []byte("{bad"), 0o600))
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newClaimEnv(t)
			x := e.folder("x", "c-one")
			spoil(e, x)
			before, _ := os.ReadFile(ClaimPath(x))
			v := e.settle(x)
			if v.Standing != Unknown || v.Err == nil {
				t.Fatalf("%+v", v)
			}
			if after, _ := os.ReadFile(ClaimPath(x)); string(after) != string(before) {
				t.Fatalf("claim written: %s", after)
			}
			if err := Still(x, "c-one"); err == nil {
				t.Fatal("the gate would send")
			}
		})
	}
}

func TestClaimRow4AnotherFoldersClaim(t *testing.T) {
	t.Run("leads there", func(t *testing.T) {
		e := newClaimEnv(t)
		x, y := e.folder("x", "c-one"), e.folder("y", "c-one")
		ok(t, WriteClaim(y, Claim{"c-one", y}))
		e.record(y, "", true)
		e.want(x, Held, y, y)
	})
	t.Run("leads here", func(t *testing.T) {
		e := newClaimEnv(t)
		x, y := e.folder("x", "c-one"), e.folder("y", "c-one")
		ok(t, WriteClaim(y, Claim{"c-one", x}))
		e.record(y, "", true)
		e.want(x, Owner, "", x)
	})
}

func TestClaimRow5OwnRecordOrConfig(t *testing.T) {
	t.Run("its record", func(t *testing.T) {
		e := newClaimEnv(t)
		x, y := e.folder("x", "c-one"), e.folder("y", "c-one")
		e.record(y, login, false)
		e.record(x, login, false)
		e.want(x, Owner, "", x)
	})
	t.Run("config.json", func(t *testing.T) {
		e := newClaimEnv(t)
		x, y := e.folder("x", "c-one"), e.folder("y", "c-one")
		e.record(y, "", true)
		ok(t, os.WriteFile(e.p.ConfigPath, []byte(`{"clones":{"c-one":{"path":`+quoted(filepath.Dir(x))+`}}}`), 0o600))
		e.want(x, Owner, "", x)
	})
	for name, first := range map[string]string{"the one that is on, looked at first": "on", "looked at after": "off"} {
		t.Run(name, func(t *testing.T) {
			e := newClaimEnv(t)
			on, off := e.folder("on", "c-one"), e.folder("off", "c-one")
			e.record(on, login, true)
			e.record(off, login, false)
			if first == "on" {
				e.want(on, Owner, "", on)
				e.want(off, Held, on, on)
			} else {
				e.want(off, Held, on, on)
				e.want(on, Owner, "", on)
			}
		})
	}
}

func quoted(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestClaimRow6RecordOfAnotherPath(t *testing.T) {
	e := newClaimEnv(t)
	x := e.folder("x", "c-one")
	gone := filepath.Join(e.root, "gone", ".git")
	e.record(gone, login, true)
	e.want(x, Held, gone, gone)
}

func TestClaimRow7Otherwise(t *testing.T) {
	t.Run("the first looked at", func(t *testing.T) {
		e := newClaimEnv(t)
		x, y := e.folder("x", "c-one"), e.folder("y", "c-one")
		e.record(x, "", true)
		e.record(y, "", true)
		e.want(y, Owner, "", y)
		e.want(x, Held, y, y)
	})
	t.Run("another fits row 5", func(t *testing.T) {
		e := newClaimEnv(t)
		x, y := e.folder("x", "c-one"), e.folder("y", "c-one")
		ok(t, os.WriteFile(e.p.ConfigPath, []byte(`{"clones":{"c-one":{"path":`+quoted(filepath.Dir(y))+`}}}`), 0o600))
		e.p.CommonDir = func(_ context.Context, p string) (string, error) { return filepath.Join(p, ".git"), nil }
		e.want(x, Held, y, y)
		e.want(y, Owner, "", y)
	})
	t.Run("no id and no claim", func(t *testing.T) {
		e := newClaimEnv(t)
		x := e.folder("x", "")
		v := e.want(x, Owner, "", x)
		if id, err := NewReader(x, "").CloneID(); err != nil || id != v.ID || id == "" {
			t.Fatalf("id %q, %v", id, err)
		}
	})
}

func TestClaimRow7TheOneThatIsOn(t *testing.T) {
	const account = "https://hq.example" // an oidc server: no record names the id
	for _, first := range []string{"off", "on"} {
		t.Run("one is on, looked at first: "+first, func(t *testing.T) {
			e := newClaimEnv(t)
			off, on := e.folder("off", "c-one"), e.folder("on", "c-one")
			e.record(on, account, true)
			if first == "on" {
				e.want(on, Owner, "", on)
			}
			e.want(off, Held, on, on)
			e.want(on, Owner, "", on)
		})
		t.Run("another fits row 5, looked at first: "+first, func(t *testing.T) {
			e := newClaimEnv(t)
			off, on := e.folder("off", "c-one"), e.folder("on", "c-one")
			e.record(off, account, true)
			e.record(on, login, false)
			if first == "on" {
				e.want(on, Owner, "", on)
			}
			e.want(off, Held, on, on)
			e.want(on, Owner, "", on)
		})
	}
	t.Run("of several, the first by path", func(t *testing.T) {
		e := newClaimEnv(t)
		x, b, a := e.folder("x", "c-one"), e.folder("b", "c-one"), e.folder("a", "c-one")
		e.record(b, account, true)
		e.record(a, account, true)
		e.want(x, Held, a, a)
	})
	for name, on := range map[string]bool{"both are on": true, "neither is on": false} {
		for _, first := range []string{"x", "y"} {
			t.Run(name+", looked at first: "+first, func(t *testing.T) {
				e := newClaimEnv(t)
				dirs := map[string]string{"x": e.folder("x", "c-one"), "y": e.folder("y", "c-one")}
				e.record(dirs["x"], account, on)
				e.record(dirs["y"], account, on)
				mine, other := dirs[first], dirs[map[string]string{"x": "y", "y": "x"}[first]]
				e.want(mine, Owner, "", mine)
				e.want(other, Held, mine, mine)
			})
		}
	}
	t.Run("one that is gone holds nothing", func(t *testing.T) {
		e := newClaimEnv(t)
		x := e.folder("x", "c-one")
		e.record(filepath.Join(e.root, "gone", ".git"), account, true)
		e.want(x, Owner, "", x)
	})
}

func TestClaimRow8Unfinished(t *testing.T) {
	e := newClaimEnv(t)
	x, y := e.folder("x", "c-new"), e.folder("y", "c-one")
	for name, claim := range map[string]string{
		"another id": `{"id":"c-one","commonDir":` + quoted(y) + `}`,
		"damaged":    `{"id":`,
	} {
		ok(t, os.WriteFile(ClaimPath(x), []byte(claim), 0o600))
		if v := e.settle(x); v.Standing != Held || !v.Unfinished {
			t.Fatalf("%s: %+v", name, v)
		}
		if after, _ := os.ReadFile(ClaimPath(x)); string(after) != claim {
			t.Fatalf("%s: claim written: %s", name, after)
		}
	}
}

func TestClaimRow9NoIDFile(t *testing.T) {
	e := newClaimEnv(t)
	x, y := e.folder("x", ""), e.folder("y", "")
	ok(t, WriteClaim(x, Claim{"c-one", x}))
	ok(t, WriteClaim(y, Claim{"c-one", x}))
	if v := e.settle(x); v.Standing != Owner || v.ID != "c-one" {
		t.Fatalf("%+v", v)
	}
	if id, _ := NewReader(x, "").CloneID(); id != "c-one" {
		t.Fatalf("id %q", id)
	}
	if v := e.settle(y); v.Standing != Held {
		t.Fatalf("%+v", v)
	}
	if _, err := NewReader(y, "").CloneID(); !os.IsNotExist(err) {
		t.Fatalf("a held folder got an id: %v", err)
	}
}

func TestClaimRuleEveryCombination(t *testing.T) {
	bad := os.ErrPermission
	errs := []error{nil, bad}
	bools := []bool{false, true}
	const here, there = "/f", "/o"
	claims := []*Claim{nil, {"c-one", there}, {"c-two", there}}
	others := [][]Other{
		nil,
		{{Common: there, ID: "c-one", Claim: &Claim{"c-one", here}, Leads: true}},
		{{Common: there, ID: "c-one", Claim: &Claim{"c-one", there}}},
		{{Common: there, ID: "c-one", Fits: true}},
		{{Common: there, ID: "c-one", Fits: true, On: true}},
		{{Common: there, ID: "c-one", On: true}},
		{{Common: there, ID: "c-two", On: true}},
	}
	n := 0
	for _, idErr := range errs {
		for _, claimErr := range errs {
			for _, claimedErr := range errs {
				for _, machineErr := range errs {
					for _, id := range []string{"", "c-one"} {
						for _, claim := range claims {
							for _, damaged := range bools {
								for _, leads := range bools {
									for _, fits := range bools {
										for _, on := range bools {
											for _, named := range []string{"", there} {
												for _, o := range others {
													n++
													f := Facts{Common: here, ID: id, IDErr: idErr, Claim: claim, ClaimErr: claimErr, Damaged: damaged,
														Leads: leads, ClaimedErr: claimedErr, MachineErr: machineErr, Fits: fits, On: on, Named: named, Others: o}
													checkVerdict(t, f, Rule(f))
												}
											}
										}
									}
								}
							}
						}
					}
				}
			}
		}
	}
	if n != 16*2*3*16*2*7 {
		t.Fatalf("%d combinations", n)
	}
}

func checkVerdict(t *testing.T, f Facts, v Verdict) {
	t.Helper()
	unread := f.IDErr != nil || f.ClaimErr != nil || f.ClaimedErr != nil || f.MachineErr != nil
	fail := func(why string) { t.Fatalf("%s: %+v gives %+v", why, f, v) }
	switch {
	case unread:
		if v.Standing != Unknown || v.Write != nil || v.SetID || v.Err == nil || v.Err.Error() == "" {
			fail("something cannot be read")
		}
		return
	case v.Standing == Unknown || v.Err != nil:
		fail("all was read")
	}
	if v.Standing == Held && v.Holder == "" && !v.Unfinished {
		fail("held with nothing to show")
	}
	if v.Standing == Owner && (f.Damaged || f.Claim != nil && (!f.Leads || f.ID != "" && f.ID != f.Claim.ID)) {
		fail("owner against its claim")
	}
	if (f.Claim != nil || f.Damaged) && v.Write != nil {
		fail("a claim is replaced")
	}
	if f.Claim == nil && !f.Damaged && (v.Write == nil || v.Standing == Owner && v.Write.Path != f.Common) {
		fail("no claim is written")
	}
	// Row 7 beside a folder that does not fit row 5: the one that is on.
	if f.ID == "" || f.Claim != nil || f.Damaged || f.Fits || f.Named != "" ||
		len(f.Others) != 1 || f.Others[0].Claim != nil || f.Others[0].Fits {
		return
	}
	o := f.Others[0]
	if !f.On && o.ID == f.ID && o.On {
		if v.Standing != Held || v.Holder != o.Common || v.Write.Path != o.Common {
			fail("the one that is on does not hold it")
		}
	} else if v.Standing != Owner {
		fail("held by a folder that holds nothing")
	}
}

func TestClaimDamagedFolderDoesNotCount(t *testing.T) {
	for name, spoil := range map[string]func(t *testing.T, y string){
		"damaged":    func(t *testing.T, y string) { ok(t, os.WriteFile(ClaimPath(y), []byte("{"), 0o600)) },
		"unreadable": func(t *testing.T, y string) { ok(t, os.Mkdir(ClaimPath(y), 0o700)) },
		"no answer": func(t *testing.T, y string) {
			if out, err := exec.Command("mkfifo", ClaimPath(y)).CombinedOutput(); err != nil {
				t.Fatalf("mkfifo: %v %s", err, out)
			}
			// Lets the read that is left behind end.
			t.Cleanup(func() {
				if w, err := os.OpenFile(ClaimPath(y), os.O_RDWR, 0); err == nil {
					_ = w.Close()
				}
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newClaimEnv(t)
			x, y := e.folder("x", "c-one"), e.folder("y", "c-one")
			spoil(t, y)
			e.record(y, "", true)
			var skipped []string
			e.p.Skipped = func(dir string, _ error) { skipped = append(skipped, dir) }
			e.want(x, Owner, "", x)
			if len(skipped) != 1 || skipped[0] != y {
				t.Fatalf("skipped %v", skipped)
			}
		})
	}
}

// A config.json path that git does not answer for must not make another folder
// run out of its time.
func TestClaimSlowNamedFolderDoesNotHideOthers(t *testing.T) {
	e := newClaimEnv(t)
	x, y := e.folder("x", "c-one"), e.folder("y", "c-one")
	ok(t, WriteClaim(x, Claim{ID: "c-one", Path: x}))
	e.record(x, "", true)
	slow := filepath.Join(e.root, "slow")
	ok(t, relayconf.UpdateSaved(e.p.ConfigPath, "", func(s *relayconf.Saved) error {
		s.Clones["c-one"] = relayconf.Clone{Path: slow}
		return nil
	}))
	e.p.CommonDir = func(ctx context.Context, path string) (string, error) {
		<-ctx.Done()
		return "", ctx.Err()
	}
	var skipped []string
	e.p.Skipped = func(dir string, _ error) { skipped = append(skipped, dir) }
	e.want(y, Held, x, x)
	if !slices.Equal(skipped, []string{slow}) {
		t.Fatalf("skipped %v", skipped)
	}
}

// hang makes every stat at or under dir block, as on a dead mount.
func hang(t *testing.T, dir string) {
	t.Helper()
	release := make(chan struct{})
	var left sync.RWMutex // held while a stat hangs
	statFile = func(path string) (os.FileInfo, error) {
		if path == dir || strings.HasPrefix(path, dir+string(filepath.Separator)) {
			left.RLock()
			defer left.RUnlock()
			select {
			case <-release:
			case <-time.After(6 * time.Second):
			}
			return nil, errors.New("no answer")
		}
		return os.Stat(path)
	}
	t.Cleanup(func() {
		close(release)
		left.Lock()
		defer left.Unlock()
		statFile = os.Stat
	})
}

func TestClaimSlowPathIsBounded(t *testing.T) {
	for name, c := range map[string]struct {
		setup    func(e *claimEnv, x, y, slow string)
		standing Standing
		holder   string // "x" or "slow"
	}{
		"the folder of another record": {func(e *claimEnv, x, y, slow string) {
			ok(e.t, WriteClaim(x, Claim{ID: "c-one", Path: x}))
			e.record(x, "", true)
			e.record(slow, "", true)
		}, Held, "x"},
		"the claimed path of another folder": {func(e *claimEnv, x, y, slow string) {
			ok(e.t, WriteClaim(x, Claim{ID: "c-one", Path: slow}))
			e.record(x, "", true)
		}, Held, "slow"},
		"the folder's own claimed path": {func(e *claimEnv, x, y, slow string) {
			ok(e.t, WriteClaim(y, Claim{ID: "c-one", Path: slow}))
		}, Unknown, ""},
	} {
		t.Run(name, func(t *testing.T) {
			e := newClaimEnv(t)
			x, y := e.folder("x", "c-one"), e.folder("y", "c-one")
			slow := filepath.Join(e.root, "slow", ".git")
			c.setup(e, x, y, slow)
			hang(t, slow)
			start := time.Now()
			v := e.settle(y)
			if took := time.Since(start); took > 4*time.Second {
				t.Errorf("took %v", took)
			}
			holder := map[string]string{"x": x, "slow": slow}[c.holder]
			if v.Standing != c.standing || v.Holder != holder || v.Standing == Unknown && v.Err == nil {
				t.Fatalf("%+v, want standing %d holder %q", v, c.standing, holder)
			}
		})
	}
}
