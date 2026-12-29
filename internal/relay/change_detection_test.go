package relay

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/relay/client"
	"github.com/AindriuB/rig-hq/internal/relay/source"
	"github.com/AindriuB/rig-hq/internal/reviewhead"
	"github.com/AindriuB/rig-hq/internal/workflowcheck"
)

// changeRig drives a Loop one cycle at a time on a fake clock and fake stamps.
type changeRig struct {
	*rig
	st     Stamps
	wall   time.Time
	mono   time.Duration
	taken  int
	checks int
	heads  int
	cpu    time.Duration // CPU one check costs
	fail   error         // what the next checks return
	onRun  func()        // runs inside a check
}

func newChangeRig() *changeRig {
	c := &changeRig{rig: newRig(0), wall: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)}
	c.st = Stamps{Log: "l", Heads: "h", Settings: "s"}
	c.loop.Once = false
	c.loop.Stamps = func() Stamps { c.taken++; return c.st }
	c.loop.Clock = func() (time.Time, time.Duration) { return c.wall, c.mono }
	return c
}

func (c *changeRig) withChecks() {
	c.loop.WorkflowChecks = func(ctx context.Context) ([]workflowcheck.Observation, error) {
		c.checks++
		source.AddCPU(ctx, c.cpu)
		if c.onRun != nil {
			c.onRun()
		}
		if c.fail != nil {
			return nil, c.fail
		}
		return []workflowcheck.Observation{{Task: "T", ObservedAt: c.wall}}, nil
	}
}

func (c *changeRig) advance(d time.Duration) { c.wall = c.wall.Add(d); c.mono += d }

// run runs n cycles, every apart, calling before(i) ahead of cycle i.
func (c *changeRig) run(t *testing.T, n int, every time.Duration, before func(i int)) {
	t.Helper()
	i := 0
	if before != nil {
		before(0)
	}
	c.loop.Wait = func(context.Context, time.Duration) error {
		if i++; i == n {
			return context.Canceled
		}
		c.advance(every)
		if before != nil {
			before(i)
		}
		return nil
	}
	if code := c.loop.Run(context.Background()); code != 0 {
		t.Fatalf("exit %d: %s", code, c.logs)
	}
}

// sends is the observedAt of each workflow check post.
func (c *changeRig) sends() []time.Time {
	var out []time.Time
	for _, s := range c.po.srcs {
		if len(s.WorkflowChecks) > 0 {
			out = append(out, s.WorkflowChecks[0].ObservedAt)
		}
	}
	return out
}

func TestChangeScanOnlyWhenTheLogStampMoves(t *testing.T) {
	c := newChangeRig()
	c.run(t, 10, 2*time.Second, func(i int) {
		if i == 4 {
			c.st.Log = "l2"
		}
		if i == 6 {
			c.st.Heads, c.st.Settings = "h2", "s2" // no event source changed
		}
	})
	if c.sc.calls != 2 || c.rig.st.begins != 2 || c.rig.st.commits != 2 {
		t.Fatalf("scans %d, begins %d commits %d", c.sc.calls, c.rig.st.begins, c.rig.st.commits)
	}
}

func TestChangeFullScanAfterFiveMinutes(t *testing.T) {
	c := newChangeRig()
	c.run(t, 61, 10*time.Second, nil) // 600 s: cycles at 0, 300 and 600
	if c.sc.calls != 3 {
		t.Fatalf("%d scans", c.sc.calls)
	}
}

func TestChangeScanAfterAWallClockJump(t *testing.T) {
	for _, tc := range []struct {
		jump  time.Duration
		scans int
	}{{29 * time.Second, 1}, {31 * time.Second, 2}, {-31 * time.Second, 2}} {
		c := newChangeRig()
		c.run(t, 4, 2*time.Second, func(i int) {
			if i == 2 {
				c.wall = c.wall.Add(tc.jump) // the monotonic clock does not move
			}
		})
		if c.sc.calls != tc.scans {
			t.Errorf("jump %s: %d scans, want %d", tc.jump, c.sc.calls, tc.scans)
		}
	}
}

type savedState struct {
	*fakeState
	saved bool
}

func (s *savedState) Saved() bool { return s.saved }

func TestChangeScanWhenNoCursorIsSaved(t *testing.T) {
	c := newChangeRig()
	s := &savedState{fakeState: c.rig.st}
	c.loop.State = s
	c.run(t, 4, 2*time.Second, func(i int) { s.saved = i >= 2 })
	if c.sc.calls != 2 {
		t.Fatalf("%d scans", c.sc.calls)
	}
}

func TestChangeFailedScanIsRunAgain(t *testing.T) {
	c := newChangeRig()
	c.run(t, 5, 2*time.Second, func(i int) {
		switch i {
		case 1: // a change, and the scan of it fails
			c.st.Log, c.sc.err = "l2", errors.New("boom")
		case 2: // the stamp goes back to the recorded one
			c.st.Log, c.sc.err = "l", nil
		}
	})
	if c.sc.calls != 3 {
		t.Fatalf("%d scans", c.sc.calls)
	}
}

func TestChangeStampIsTakenBeforeTheScan(t *testing.T) {
	c := newChangeRig()
	c.sc.items = items(1)
	c.sc.onItem = func(int) { c.st.Log = "l2" } // a write while the scan runs
	c.run(t, 4, 2*time.Second, nil)
	if c.sc.calls != 2 {
		t.Fatalf("%d scans", c.sc.calls)
	}
}

func TestChangeChecksRunOnChangeAndEveryFiveMinutes(t *testing.T) {
	c := newChangeRig()
	c.withChecks()
	var at []time.Duration
	c.run(t, 100, 10*time.Second, func(i int) {
		switch i {
		case 2:
			c.st.Heads = "h2"
		case 4:
			c.st.Settings = "s2"
		case 6:
			c.st.Log = "l2"
		}
		if c.checks > len(at) {
			at = append(at, c.mono-10*time.Second)
		}
	})
	want := []time.Duration{0, 20 * time.Second, 40 * time.Second, 60 * time.Second, 360 * time.Second, 660 * time.Second, 960 * time.Second}
	if len(at) != len(want) {
		t.Fatalf("checks at %v, want %v", at, want)
	}
	for i := range want {
		if at[i] != want[i] {
			t.Fatalf("checks at %v, want %v", at, want)
		}
	}
}

// AC5: nothing changes for 10 minutes and one send fails.
func TestChangeKeptCheckNeverAges(t *testing.T) {
	c := newChangeRig()
	c.withChecks()
	c.po.replies = []error{nil, &client.Error{Class: client.Retryable, Status: 503}}
	var last time.Time
	var worst time.Duration
	seen := 0
	c.run(t, 301, 2*time.Second, func(int) {
		for i, s := range c.po.srcs[seen:] {
			if seen+i != 1 && len(s.WorkflowChecks) > 0 {
				last = s.WorkflowChecks[0].ObservedAt
			}
		}
		seen = len(c.po.srcs)
		if !last.IsZero() {
			worst = max(worst, c.wall.Sub(last))
		}
	})
	if worst >= 90*time.Second || len(c.sends()) < 15 || len(c.sends()) > 25 || c.checks > 3 {
		t.Fatalf("worst age %s, %d sends, %d checks", worst, len(c.sends()), c.checks)
	}
}

// AC6
func TestChangeOldCheckIsNotResentAfterAStampMoved(t *testing.T) {
	c := newChangeRig()
	c.withChecks()
	c.cpu = 4 * time.Second // the next check waits 80 s
	var held int
	c.run(t, 10, 10*time.Second, func(i int) {
		if i == 1 {
			c.st.Heads = "h2"
		}
		if i == 8 {
			held = len(c.sends())
		}
	})
	if held != 1 || c.checks != 2 || len(c.sends()) != 2 {
		t.Fatalf("sends while held %d, checks %d, sends %d", held, c.checks, len(c.sends()))
	}
}

func TestChangeResendLooksAgainAndIsStampedThen(t *testing.T) {
	c := newChangeRig()
	c.withChecks()
	moved := false
	c.run(t, 5, 30*time.Second, func(i int) {
		if i == 3 {
			// Moved after this cycle's stamp was taken: the look before the resend sees it.
			c.loop.Stamps = func() Stamps {
				st := c.st
				c.st.Heads = "h2"
				moved = true
				return st
			}
		}
	})
	var got []time.Duration
	for _, at := range c.sends() {
		got = append(got, at.Sub(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)))
	}
	// Nothing at 90 s; the next cycle sees the move and checks again.
	want := []time.Duration{0, 30 * time.Second, 60 * time.Second, 120 * time.Second}
	if !moved || !slices.Equal(got, want) || c.checks != 2 {
		t.Fatalf("moved %v, observedAt %v, %d checks", moved, got, c.checks)
	}
}

func TestChangeCheckCostLimit(t *testing.T) {
	for _, tc := range []struct {
		cpu    time.Duration
		failed bool
		want   time.Duration // when the second check runs
	}{{time.Second, false, 20 * time.Second}, {2 * time.Second, true, 40 * time.Second}, {time.Minute, false, 300 * time.Second}} {
		c := newChangeRig()
		c.withChecks()
		c.cpu = tc.cpu
		if tc.failed {
			c.fail = errors.New("boom")
		}
		var second time.Duration
		c.run(t, 200, 2*time.Second, func(i int) {
			if i >= 1 {
				c.st.Heads = time.Duration(i).String() // always changed
			}
			if c.checks == 2 && second == 0 {
				second = c.mono - 2*time.Second
			}
		})
		if second != tc.want {
			t.Errorf("cpu %s: second check at %s, want %s", tc.cpu, second, tc.want)
		}
	}
}

func TestChangeFailedCheckRetriesAfterThirtySecondsOrAChange(t *testing.T) {
	c := newChangeRig()
	c.withChecks()
	c.fail = errors.New("boom")
	var at []time.Duration
	c.run(t, 40, 2*time.Second, func(i int) {
		if c.checks > len(at) {
			at = append(at, c.mono-2*time.Second)
		}
		if i == 20 {
			c.st.Heads = "h2"
		}
	})
	if len(at) < 3 || at[1] != 30*time.Second || at[2] != 40*time.Second {
		t.Fatalf("checks at %v", at)
	}
}

func TestChangeHeadsFollowTheCheckRules(t *testing.T) {
	c := newChangeRig()
	runs := 0
	c.loop.ReviewHeads = func(context.Context) ([]reviewhead.Observation, error) {
		runs++
		return []reviewhead.Observation{{Task: "T", ObservedAt: c.wall}}, nil
	}
	c.run(t, 8, 30*time.Second, func(i int) {
		if i == 4 {
			c.st.Heads = "h2"
		}
	})
	var at []time.Time
	for _, s := range c.po.srcs {
		if len(s.ReviewHeads) > 0 {
			at = append(at, s.ReviewHeads[0].ObservedAt)
		}
	}
	if runs != 2 || len(at) != 8 || at[7].Sub(at[0]) != 210*time.Second {
		t.Fatalf("%d reads, sent at %v", runs, at)
	}
}

func TestChangeWorkflowReadAgainWhenSettingsMove(t *testing.T) {
	c := newChangeRig()
	c.withChecks()
	c.sc.items = items(1)
	reads, version, bad := 0, 1, false
	c.loop.ReadWorkflow = func(context.Context) (Workflow, error) {
		reads++
		if bad {
			return Workflow{}, errors.New("unreadable")
		}
		return Workflow{Name: "w", Version: version}, nil
	}
	var whileBad, sendsAtBad int
	c.run(t, 30, 5*time.Second, func(i int) {
		switch i {
		case 2: // the settings move and cannot be read; an event arrives
			bad, c.st.Settings, c.st.Log = true, "s2", "l2"
			sendsAtBad, whileBad = len(c.sends()), c.checks
		case 20:
			if len(c.sends()) != sendsAtBad || c.checks != whileBad {
				t.Errorf("checks ran or were sent under an unread workflow: %d sends, %d checks", len(c.sends())-sendsAtBad, c.checks-whileBad)
			}
			if reads < 3 || reads > 5 {
				t.Errorf("%d reads: want one retry each 30 s", reads)
			}
			if c.sc.calls != 2 || c.po.srcs[len(c.po.srcs)-1].WorkflowVersion != 1 {
				t.Errorf("events stopped: %d scans", c.sc.calls)
			}
			bad, version, c.st.Settings, c.st.Log = false, 2, "s3", "l3"
		}
	})
	last := c.po.srcs[len(c.po.srcs)-1]
	if last.WorkflowVersion != 2 || c.checks <= whileBad {
		t.Fatalf("version %d, %d checks", last.WorkflowVersion, c.checks)
	}
}

func TestChangeStampsTakenOncePerIdleCycle(t *testing.T) {
	c := newChangeRig()
	c.run(t, 5, 2*time.Second, nil)
	if c.taken != 5 {
		t.Fatalf("stamps taken %d times in 5 cycles", c.taken)
	}
}

func TestChangeStampsFollowTheNamedPaths(t *testing.T) {
	c, home := t.TempDir(), t.TempDir()
	write := func(p, s string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	wf := filepath.Join(t.TempDir(), "real.json")
	link := filepath.Join(t.TempDir(), "wf.json")
	write(wf, "{}")
	if err := os.Symlink(wf, link); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(c, "refs/heads/task/a"), "1")
	p := &Paths{CommonDir: c, Home: home, Workflow: link}
	n := 0
	step := func(name, path string, log, heads, settings bool) {
		t.Helper()
		before := p.Stamps()
		n++
		write(path, strings.Repeat("x", n+2))
		after := p.Stamps()
		if got := [3]bool{before.Log != after.Log, before.Heads != after.Heads, before.Settings != after.Settings}; got != [3]bool{log, heads, settings} {
			t.Errorf("%s: log, heads, settings moved %v, want %v", name, got, [3]bool{log, heads, settings})
		}
	}
	step("refs/rig", filepath.Join(c, "refs/rig/note"), true, false, false)
	step("refs/rig/tasks", filepath.Join(c, "refs/rig/tasks/t"), true, false, false)
	step("packed-refs", filepath.Join(c, "packed-refs"), true, true, false)
	step("reftable", filepath.Join(c, "reftable/tables.list"), true, true, false)
	step("a nested branch folder", filepath.Join(c, "refs/heads/task/b"), false, true, false)
	step("the workflow behind a symlink", wf, false, false, true)
	step("config.json", filepath.Join(home, ".rig/config.json"), false, false, true)
	step("git config", filepath.Join(c, "config"), false, false, true)
}

func TestChangeStampIsTakenBeforeACheckAndAWorkflowRead(t *testing.T) {
	c := newChangeRig()
	c.withChecks()
	reads := 0
	c.loop.ReadWorkflow = func(context.Context) (Workflow, error) {
		if reads++; reads == 1 {
			c.st.Settings = "s2" // written while the read runs
		}
		return Workflow{Name: "w", Version: 1}, nil
	}
	c.onRun = func() {
		if c.checks == 1 {
			c.st.Heads = "h2" // moved while the check runs
		}
	}
	c.run(t, 4, 2*time.Second, nil)
	if reads != 2 || c.checks != 2 {
		t.Fatalf("%d workflow reads, %d checks", reads, c.checks)
	}
}

func TestChangeHeadsAndChecksCountCostApart(t *testing.T) {
	c := newChangeRig()
	c.withChecks()
	c.cpu = time.Minute
	runs := 0
	c.loop.ReviewHeads = func(context.Context) ([]reviewhead.Observation, error) { runs++; return nil, nil }
	c.run(t, 3, 2*time.Second, func(i int) { c.st.Heads = time.Duration(i).String() })
	if c.checks != 1 || runs != 3 {
		t.Fatalf("%d checks, %d head reads", c.checks, runs)
	}
}
