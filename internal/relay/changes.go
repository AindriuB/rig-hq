package relay

// Change detection: a Loop with Stamps reads, checks and writes only when the
// files rig reads have changed, or when one of the time rules below says so.

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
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

// PrimeWorkflow associates the initial source with the settings it was read from.
func (l *Loop) PrimeWorkflow(stamp string) { l.wfRead, l.wfStamp = true, stamp }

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
	w, err := l.ReadWorkflow(ctx)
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

// SharedCheck is the checks and review heads of one repo, for the Loops of
// each of its servers: one read serves them all, under one cost limit. A read
// is recorded under the reading Loop's cycle stamps, never a later look. The
// Loops need Stamps that agree, and are given it before Run.
type SharedCheck struct {
	checks reading[workflowcheck.Observation]
	heads  reading[reviewhead.Observation]
}

// NewSharedCheck returns an empty SharedCheck.
func NewSharedCheck() *SharedCheck {
	s := &SharedCheck{}
	s.checks.lock, s.heads.lock = make(chan struct{}, 1), make(chan struct{}, 1)
	return s
}

// reading is the last read of the workflow checks or of the review heads.
type reading[T any] struct {
	lock chan struct{} // nil: one Loop's own

	n     uint64 // good reads so far
	kept  []T    // the last good result
	good  bool
	stamp Stamps // of the cycle that made kept
	at    moment

	failed    bool
	failStamp Stamps
	failAt    moment

	ran   bool
	ranAt moment // end of the last run, good or not
	cost  time.Duration
}

// feed is what one Loop has read and sent of either.
type feed[T any] struct {
	own    reading[T] // unused with a SharedCheck
	seen   uint64     // the read last sent
	sentAt moment     // last send attempt
}

type feedOps[T any] struct {
	read     func(context.Context) ([]T, error)
	send     func(context.Context, []T)
	restamp  func(*T, time.Time)
	failText string
}

func (l *Loop) feedCycle(ctx context.Context, r *reading[workflowcheck.Observation], f *feed[workflowcheck.Observation], st Stamps) {
	every := l.CheckEvery
	if every == 0 {
		every = retryEvery
	}
	runFeed(ctx, l, r, f, st, every, feedOps[workflowcheck.Observation]{
		read: l.WorkflowChecks, send: l.sendChecks, failText: "workflow check failed",
		restamp: func(o *workflowcheck.Observation, at time.Time) { o.ObservedAt = at },
	})
}

func runFeed[T any](ctx context.Context, l *Loop, r *reading[T], f *feed[T], st Stamps, every time.Duration, ops feedOps[T]) {
	unlock := func() {}
	if r.lock != nil {
		select {
		case r.lock <- struct{}{}:
		case <-ctx.Done():
			return
		}
		unlock = sync.OnceFunc(func() { <-r.lock })
		defer unlock()
	}
	due := !r.good || st != r.stamp || l.since(r.at) >= fullEvery
	if r.failed && st == r.failStamp && l.since(r.failAt) < every {
		due = false
	}
	if r.ran && l.since(r.ranAt) < min(costFactor*r.cost, fullEvery) {
		due = false
	}
	// Another Loop has read the repo as it is now, which this cycle has not
	// scanned: the next cycle sends that read, so do not read it twice.
	if r.lock != nil {
		if now := l.Stamps(); now != st && (r.good && now == r.stamp || r.failed && now == r.failStamp) {
			due = false
		}
	}
	if due {
		start := l.now()
		mctx, cpu := source.MeterCPU(ctx)
		out, err := ops.read(mctx)
		r.ran, r.ranAt, r.cost = true, l.now(), *cpu
		if err != nil {
			// A Loop that is stopping does not make the others wait to retry.
			if ctx.Err() == nil {
				r.failed, r.failStamp, r.failAt = true, st, start
				l.Log.Warn(ops.failText)
			}
			return
		}
		r.kept, r.good, r.failed, r.stamp, r.at = out, true, false, st, start
		r.n++
		f.seen, f.sentAt = r.n, l.now()
		unlock() // no other Loop waits for this one's server
		ops.send(ctx, out)
		return
	}
	good, kept, n, stamp, at := r.good, r.kept, r.n, r.stamp, r.at
	unlock()
	fresh := f.seen != n // another Loop's read, not yet sent here
	if !good || len(kept) == 0 || (!fresh && l.since(f.sentAt) < every) {
		return
	}
	// The kept result is only true while nothing has moved: look again.
	look := l.now()
	now := l.Stamps()
	current := now == stamp
	// A read goes out from a Loop only if that Loop's cycle covers it: the same
	// stamps, or a later state under the same settings (so workflow version),
	// with nothing moved since the cycle began. Else its events may be unsent.
	if st != stamp && (now != st || st.Settings != stamp.Settings) {
		return
	}
	// A new result goes out even if the repo moved since, as the reader's did.
	if !current && !(fresh && l.since(at) < every) {
		return
	}
	out := slices.Clone(kept)
	if current {
		for i := range out {
			ops.restamp(&out[i], look.wall.UTC())
		}
	}
	f.seen, f.sentAt = n, look
	ops.send(ctx, out)
}

// report sends checks and heads after a committed or idle cycle.
func (l *Loop) report(ctx context.Context, st Stamps) {
	if l.Stamps == nil {
		l.reportHeads(ctx)
		if l.err == nil {
			l.reportWorkflow(ctx)
		}
		return
	}
	checks, heads := &l.checks.own, &l.heads.own
	if l.Shared != nil {
		checks, heads = &l.Shared.checks, &l.Shared.heads
	}
	// No check is run or resent under a workflow that could not be read.
	if l.WorkflowChecks != nil && !l.wfStale {
		l.feedCycle(ctx, checks, &l.checks, st)
	}
	if l.ReviewHeads != nil && l.err == nil {
		runFeed(ctx, l, heads, &l.heads, st, retryEvery, feedOps[reviewhead.Observation]{
			read: l.ReviewHeads, send: l.sendHeads, failText: "review head scan failed",
			restamp: func(o *reviewhead.Observation, at time.Time) { o.ObservedAt = at },
		})
	}
}
