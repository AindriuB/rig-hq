package relay

// Change detection: a Loop with Stamps reads, checks and writes only when the
// files rig reads have changed, or when one of the time rules below says so.

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/AindriuB/rig-hq/internal/relay/source"
	"github.com/AindriuB/rig-hq/internal/reviewhead"
	"github.com/AindriuB/rig-hq/internal/workflowcheck"
)

// Stamps are the modified times and sizes of the files a read depends on. All
// three are taken before the read they stand for.
type Stamps struct{ Log, Heads, Settings string }

// Workflow is what a workflow read gives the loop to send.
type Workflow struct {
	Name       string
	Version    int
	Definition json.RawMessage
}

const (
	retryEvery = 30 * time.Second // resend, and retry of a failed read
	fullEvery  = 5 * time.Minute  // a read although nothing changed; also the cost limit's cap
	jumpLimit  = 30 * time.Second
	costFactor = 20
)

var processStart = time.Now()

type moment struct {
	wall time.Time
	mono time.Duration
}

func (l *Loop) now() moment {
	if l.Clock != nil {
		w, m := l.Clock()
		return moment{w, m}
	}
	// Round(0) drops the monotonic reading, so wall differences see a sleep.
	return moment{time.Now().Round(0), time.Since(processStart)}
}

// since is the longer of the wall and monotonic time passed: the monotonic
// clock stops while the machine sleeps, the wall clock can be set back.
func (l *Loop) since(m moment) time.Duration {
	n := l.now()
	return max(n.mono-m.mono, n.wall.Sub(m.wall))
}

// watch is what a Loop remembers about its last reads, in memory only.
type watch struct {
	seen moment // the previous cycle's start

	scanned bool // false: scan whatever the stamp says
	log     string
	scanAt  moment

	wfRead, wfFailed, wfStale bool
	wfStamp, wfFailStamp      string
	wfFailAt                  moment

	checks feed[workflowcheck.Observation]
	heads  feed[reviewhead.Observation]
}

// begin takes this cycle's stamps and notices a sleep.
func (l *Loop) begin(ctx context.Context) Stamps {
	if l.Stamps == nil {
		return Stamps{}
	}
	now := l.now()
	if !l.seen.wall.IsZero() {
		if jump := now.wall.Sub(l.seen.wall) - (now.mono - l.seen.mono); jump > jumpLimit || jump < -jumpLimit {
			l.scanned = false
		}
	}
	l.seen = now
	st := l.Stamps()
	l.readWorkflow(ctx, st)
	return st
}

func (l *Loop) readWorkflow(ctx context.Context, st Stamps) {
	if l.ReadWorkflow == nil {
		return
	}
	if l.wfRead && st.Settings == l.wfStamp {
		l.wfStale = false
		return
	}
	l.wfStale = true
	if l.wfFailed && st.Settings == l.wfFailStamp && l.since(l.wfFailAt) < retryEvery {
		return
	}
	rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	w, err := l.ReadWorkflow(rctx)
	if err != nil {
		l.wfFailed, l.wfFailStamp, l.wfFailAt = true, st.Settings, l.now()
		l.Log.Warn("workflow read failed", "err", err)
		return
	}
	l.Source.WorkflowName, l.Source.WorkflowVersion, l.Source.Definition = w.Name, w.Version, w.Definition
	l.wfRead, l.wfFailed, l.wfStale, l.wfStamp = true, false, false, st.Settings
}

// scanDue reports whether this cycle runs rig events. The first cycle, so also
// --once and --from-start, has not scanned yet.
func (l *Loop) scanDue(st Stamps) bool {
	if l.Stamps == nil || !l.scanned || st.Log != l.log || l.since(l.scanAt) >= fullEvery {
		return true
	}
	s, ok := l.State.(interface{ Saved() bool })
	return ok && !s.Saved()
}

// scanDone records the stamp of an acknowledged and committed scan; any other
// scan makes the next cycle scan again.
func (l *Loop) scanDone(st Stamps, ok bool) {
	l.scanned = ok
	if ok {
		l.log, l.scanAt = st.Log, l.now()
	}
}

// feed is the state of the workflow checks or of the review heads.
type feed[T any] struct {
	kept  []T // the last good result
	good  bool
	stamp Stamps // of the cycle that made kept
	at    moment

	failed    bool
	failStamp Stamps
	failAt    moment

	ran    bool
	ranAt  moment // end of the last run, good or not
	cost   time.Duration
	sentAt moment // last send attempt
}

type feedOps[T any] struct {
	read     func(context.Context) ([]T, error)
	send     func(context.Context, []T)
	restamp  func(*T, time.Time)
	failText string
}

func (l *Loop) feedCycle(ctx context.Context, f *feed[workflowcheck.Observation], st Stamps) {
	every := l.CheckEvery
	if every == 0 {
		every = retryEvery
	}
	runFeed(ctx, l, f, st, every, feedOps[workflowcheck.Observation]{
		read: l.WorkflowChecks, send: l.sendChecks, failText: "workflow check failed",
		restamp: func(o *workflowcheck.Observation, at time.Time) { o.ObservedAt = at },
	})
}

func runFeed[T any](ctx context.Context, l *Loop, f *feed[T], st Stamps, every time.Duration, ops feedOps[T]) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	due := !f.good || st != f.stamp || l.since(f.at) >= fullEvery
	if f.failed && st == f.failStamp && l.since(f.failAt) < every {
		due = false
	}
	if f.ran && l.since(f.ranAt) < min(costFactor*f.cost, fullEvery) {
		due = false
	}
	if due {
		start := l.now()
		mctx, cpu := source.MeterCPU(ctx)
		out, err := ops.read(mctx)
		f.ran, f.ranAt, f.cost = true, l.now(), *cpu
		if err != nil {
			f.failed, f.failStamp, f.failAt = true, st, start
			l.Log.Warn(ops.failText)
			return
		}
		f.kept, f.good, f.failed, f.stamp, f.at = out, true, false, st, start
		f.sentAt = l.now()
		ops.send(ctx, out)
		return
	}
	if !f.good || len(f.kept) == 0 || l.since(f.sentAt) < every {
		return
	}
	// The kept result is only true while nothing has moved: look again.
	look := l.now()
	if l.Stamps() != f.stamp {
		return
	}
	out := slices.Clone(f.kept)
	for i := range out {
		ops.restamp(&out[i], look.wall.UTC())
	}
	f.sentAt = look
	ops.send(ctx, out)
}

// report sends checks and heads after a committed or idle cycle.
func (l *Loop) report(ctx context.Context, st Stamps) {
	if l.Stamps == nil {
		l.reportHeads(ctx)
		l.reportWorkflow(ctx)
		return
	}
	// No check is run or resent under a workflow that could not be read.
	if l.WorkflowChecks != nil && !l.wfStale {
		l.feedCycle(ctx, &l.checks, st)
	}
	if l.ReviewHeads != nil {
		runFeed(ctx, l, &l.heads, st, retryEvery, feedOps[reviewhead.Observation]{
			read: l.ReviewHeads, send: l.sendHeads, failText: "review head scan failed",
			restamp: func(o *reviewhead.Observation, at time.Time) { o.ObservedAt = at },
		})
	}
}
