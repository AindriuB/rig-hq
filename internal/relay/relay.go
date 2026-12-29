// Package relay is the relay's acknowledge-then-advance loop: it scans rig's
// feed into a scratch cursor, posts every item, and commits the cursor only
// once the server has acknowledged every batch of the scan.
package relay

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/AindriuB/rig-hq/internal/relay/client"
	"github.com/AindriuB/rig-hq/internal/relay/source"
	"github.com/AindriuB/rig-hq/internal/reviewhead"
	"github.com/AindriuB/rig-hq/internal/workflowcheck"
)

// Poster sends one batch. *client.Client implements it.
type Poster interface {
	Post(ctx context.Context, src client.Source, items []client.Item) (client.Result, error)
}

// Scanner runs one rig scan. source.Runner implements it.
type Scanner interface {
	Scan(ctx context.Context, cursorFile string, fromStart bool, fn func(source.Item) error) error
}

// State is the durable cursor. *state.Dir implements it.
type State interface {
	Begin() (scratch string, fromStart bool, err error)
	Commit() error
	Abort() error
	Reset() error
}

// timeRecorder is the optional part of State that keeps sync times;
// *state.Dir implements it.
type timeRecorder interface {
	WriteLastAck(time.Time) error
	WriteLastFail(time.Time) error
}

const (
	minBackoff = time.Second
	maxBackoff = 60 * time.Second
)

// Loop is one relay: Run drives it until stopped, or after one committed cycle
// when Once is set.
type Loop struct {
	WorkflowChecks  func(context.Context) ([]workflowcheck.Observation, error)
	nextCheck       time.Time
	CheckEvery      time.Duration // between workflow checks; 0 = 30 s
	ReviewHeads     func(context.Context) ([]reviewhead.Observation, error)
	nextObservation time.Time
	State           State
	Scanner         Scanner
	Poster          Poster
	Source          client.Source
	MaxEvents       int // 0 = the client default
	MaxBytes        int // 0 = the client default
	Interval        time.Duration
	Once            bool
	FromStart       bool // discard the committed cursor before the first cycle
	Stamps          func() Stamps
	ReadWorkflow    func(context.Context) (Workflow, error)
	Clock           func() (wall time.Time, mono time.Duration)
	Log             *slog.Logger
	// Wait sleeps for d or until ctx ends, returning ctx.Err() in that case.
	// Nil means a real timer.
	Wait func(ctx context.Context, d time.Duration) error

	watch
	gaps map[gapKey]bool
}

type gapKey struct {
	task     string
	from, to int
}

func realWait(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

type outcome int

const (
	committed outcome = iota
	retryScan         // the scan failed; try again after the backoff
	fatal             // exit 1
	stopped           // the context ended; exit 0
)

// Run returns the process exit code: 0 after a clean stop or a --once commit,
// 1 on a failure the operator must act on.
func (l *Loop) Run(ctx context.Context) int {
	if l.Wait == nil {
		l.Wait = realWait
	}
	if l.Log == nil {
		l.Log = slog.New(slog.DiscardHandler)
	}
	l.gaps = map[gapKey]bool{}
	if l.FromStart {
		if err := l.State.Reset(); err != nil {
			l.Log.Error("reset cursor", "err", err)
			return 1
		}
	}
	backoff := minBackoff
	for {
		st := l.begin(ctx)
		out := committed
		if l.scanDue(st) {
			out = l.cycle(ctx)
			l.scanDone(st, out == committed)
		}
		switch out {
		case fatal:
			return 1
		case stopped:
			return 0
		case retryScan:
			if l.Wait(ctx, backoff) != nil {
				return 0
			}
			if backoff *= 2; backoff > maxBackoff {
				backoff = maxBackoff
			}
			continue
		case committed:
			l.report(ctx, st)
			backoff = minBackoff
		}
		if l.Once {
			return 0
		}
		if l.Wait(ctx, l.Interval) != nil {
			return 0
		}
	}
}

// pending is the batch under construction and the ids it holds.
type pending struct {
	b   *client.Batch
	ids []string
}

// cycle runs one scan. state.Commit is called on exactly one path, after the
// last ack; every other path calls state.Abort.
func (l *Loop) cycle(ctx context.Context) outcome {
	scratch, fromStart, err := l.State.Begin()
	if err != nil {
		l.Log.Error("begin cycle", "err", err)
		return fatal
	}
	fail := func(o outcome) outcome {
		if err := l.State.Abort(); err != nil {
			l.Log.Error("abort cycle", "err", err)
		}
		return o
	}
	p := &pending{b: client.NewBatch(l.Source, l.MaxEvents, l.MaxBytes)}
	var bad outcome = committed // set when a post ends the cycle
	serr := l.Scanner.Scan(ctx, scratch, fromStart, func(it source.Item) error {
		ci := client.Item{Task: it.Task, Event: it.Event}
		if err := p.b.Check(ci); err != nil {
			// The definition shrinks the room for one event. An event that
			// fits only without it goes alone in a bare batch.
			bare := l.Source
			bare.Definition = nil
			bb := client.NewBatch(bare, l.MaxEvents, l.MaxBytes)
			if len(l.Source.Definition) == 0 || bb.Check(ci) != nil {
				l.Log.Error("event too large to send", "event", it.EventID, "err", err)
				bad = fatal
				return err
			}
			if o := l.flush(ctx, p, l.Source); o != committed {
				bad = o
				return errEnd
			}
			l.Log.Warn("sending event without the workflow definition", "event", it.EventID, "definition", "none",
				"reason", fmt.Sprintf("event does not fit a batch with the %d-byte definition within max bytes %d", len(l.Source.Definition), l.MaxBytes))
			bb.Add(ci)
			bp := &pending{b: bb, ids: []string{it.EventID}}
			if o := l.flush(ctx, bp, bare); o != committed {
				bad = o
				return errEnd
			}
			return nil
		}
		if !p.b.Fits(ci) {
			if o := l.flush(ctx, p, l.Source); o != committed {
				bad = o
				return errEnd
			}
		}
		p.b.Add(ci)
		p.ids = append(p.ids, it.EventID)
		return nil
	})
	// A cancelled context decides the outcome whatever shape the scan error
	// has: killing rig mid-line surfaces as a parse error, not ctx.Err().
	if ctx.Err() != nil {
		return fail(stopped)
	}
	if bad != committed {
		return fail(bad)
	}
	if serr != nil {
		l.Log.Error("scan failed; will retry", "err", serr)
		return fail(retryScan)
	}
	if o := l.flush(ctx, p, l.Source); o != committed {
		return fail(o)
	}
	if err := l.State.Commit(); err != nil {
		l.Log.Error("commit cursor", "err", err)
		return fail(fatal)
	}
	return committed
}

var errEnd = errors.New("relay: cycle ended")

// flush posts the batch (if any) until it is acknowledged or fails for good.
func (l *Loop) flush(ctx context.Context, p *pending, src client.Source) outcome {
	if p.b.Len() == 0 {
		return committed
	}
	items := append([]client.Item(nil), p.b.Items()...)
	backoff := minBackoff
	for {
		res, err := l.Poster.Post(ctx, src, items)
		if err == nil {
			l.logGaps(res)
			l.record(true)
			p.b.Reset()
			p.ids = p.ids[:0]
			return committed
		}
		if ctx.Err() != nil {
			return stopped
		}
		l.record(false)
		var ce *client.Error
		if !errors.As(err, &ce) {
			ce = &client.Error{Class: client.Retryable, Detail: err.Error()}
		}
		switch ce.Class {
		case client.Retryable:
			d := backoff
			if ce.RetryAfter > d {
				d = ce.RetryAfter
			}
			l.Log.Warn("post failed; will retry the same batch", "err", ce, "wait", d)
			if l.Wait(ctx, d) != nil {
				return stopped
			}
			if backoff *= 2; backoff > maxBackoff {
				backoff = maxBackoff
			}
		case client.Unauthorized:
			l.Log.Error("token refused; run rig-relay login", "err", ce)
			return fatal
		default:
			l.logRejected(ce, p.ids)
			return fatal
		}
	}
}

// record stamps last_ack or last_fail; a write error is logged, never fatal.
func (l *Loop) record(ack bool) {
	r, ok := l.State.(timeRecorder)
	if !ok {
		return
	}
	var err error
	if ack {
		err = r.WriteLastAck(time.Now())
	} else {
		err = r.WriteLastFail(time.Now())
	}
	if err != nil {
		l.Log.Warn("record sync time", "err", err)
	}
}

// logRejected reports a batch the server will never accept. A 413 split may
// have stored part of the batch before a later part failed, so the log says
// the cursor did not move, not that nothing was written.
func (l *Loop) logRejected(ce *client.Error, ids []string) {
	attrs := []any{"status", ce.Status, "code", ce.Code, "detail", ce.Detail, "event_ids", strings.Join(ids, ",")}
	for _, e := range ce.Events {
		attrs = append(attrs, fmt.Sprintf("invalid_%d", e.Index), fmt.Sprintf("id=%s field=%s reason=%s", e.ID, e.Field, e.Reason))
	}
	l.Log.Error("batch rejected; cursor not advanced (parts of the batch may already be stored)", attrs...)
}

func (l *Loop) logGaps(r client.Result) {
	for _, g := range r.Gaps {
		for _, m := range g.Missing {
			k := gapKey{g.Task, m.From, m.To}
			if l.gaps[k] {
				continue
			}
			l.gaps[k] = true
			l.Log.Warn("server reports a gap", "repo", g.Repo, "task", g.Task, "from", m.From, "to", m.To)
		}
	}
}

// A failed heartbeat must never prevent event cursor advancement or cause
// an event replay. HQ expires observations independently of the relay.
func (l *Loop) reportHeads(ctx context.Context) {
	if l.ReviewHeads == nil || time.Now().Before(l.nextObservation) {
		return
	}
	l.nextObservation = time.Now().Add(30 * time.Second)
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	heads, err := l.ReviewHeads(ctx)
	if err != nil {
		l.Log.Warn("review head scan failed")
		return
	}
	l.sendHeads(ctx, heads)
}

func (l *Loop) sendHeads(ctx context.Context, heads []reviewhead.Observation) {
	src := l.Source
	src.Definition = nil
	for len(heads) > 0 {
		n := min(len(heads), reviewhead.BatchSize)
		src.ReviewHeads = heads[:n]
		if _, err := l.Poster.Post(ctx, src, nil); err != nil {
			l.Log.Warn("review head report failed")
			return
		}
		heads = heads[n:]
	}
}

func (l *Loop) reportWorkflow(ctx context.Context) {
	if l.WorkflowChecks == nil || time.Now().Before(l.nextCheck) {
		return
	}
	every := l.CheckEvery
	if every == 0 {
		every = 30 * time.Second
	}
	l.nextCheck = time.Now().Add(every)
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	checks, err := l.WorkflowChecks(ctx)
	if err != nil {
		l.Log.Warn("workflow check failed")
		return
	}
	l.sendChecks(ctx, checks)
}

func (l *Loop) sendChecks(ctx context.Context, checks []workflowcheck.Observation) {
	src := l.Source
	src.Definition = nil
	for len(checks) > 0 {
		n := min(len(checks), workflowcheck.BatchSize)
		src.WorkflowChecks = checks[:n]
		if _, err := l.Poster.Post(ctx, src, nil); err != nil {
			attrs := []any{"err", err}
			if cause := errors.Unwrap(err); cause != nil {
				attrs = append(attrs, "cause", cause)
			}
			l.Log.Warn("workflow report failed", attrs...)
			return
		}
		checks = checks[n:]
	}
}
