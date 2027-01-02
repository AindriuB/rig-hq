package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/relay/client"
	"github.com/AindriuB/rig-hq/internal/relay/source"
	"github.com/AindriuB/rig-hq/internal/reviewhead"
	"github.com/AindriuB/rig-hq/internal/workflowcheck"
)

type staticToken struct{}

func (staticToken) Token(context.Context) (string, error) { return "t", nil }

// recording is a server that counts every request and answers status(n).
func recording(t *testing.T, status func(n int) int) (*client.Client, func() int) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	var mu sync.Mutex
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		s := status(n)
		n++
		mu.Unlock()
		w.WriteHeader(s)
		var body struct{ Events []json.RawMessage }
		_ = json.NewDecoder(req.Body).Decode(&body)
		fmt.Fprintf(w, `{"accepted":%d,"duplicates":0,"gaps":[]}`, len(body.Events))
	}))
	t.Cleanup(srv.Close)
	return &client.Client{BaseURL: srv.URL, Tokens: staticToken{}}, func() int { mu.Lock(); defer mu.Unlock(); return n }
}

func allowing(allow int) func(context.Context) (string, error) {
	n := 0
	return func(context.Context) (string, error) {
		if n++; n > allow {
			return "", errors.New("denied")
		}
		return "h/r", nil
	}
}

func errClass(l *Loop) (client.Class, bool) {
	var e *client.Error
	if !errors.As(l.Err(), &e) {
		return 0, false
	}
	return e.Class, true
}

func twoHeadBatches(context.Context) ([]reviewhead.Observation, error) {
	return make([]reviewhead.Observation, reviewhead.BatchSize+1), nil
}

func oneCheck(context.Context) ([]workflowcheck.Observation, error) {
	return make([]workflowcheck.Observation, 1), nil
}

// AC1
func TestGateEndsTheLoopAndNothingMoreIsSent(t *testing.T) {
	for name, tc := range map[string]struct {
		allow, want int
		status      int // of the first request
		setup       func(*Loop)
	}{
		"retry after a 5xx":     {allow: 1, want: 1, status: 503},
		"the next event batch":  {allow: 1, want: 1, status: 200},
		"a workflow check":      {allow: 2, want: 2, status: 200, setup: func(l *Loop) { l.WorkflowChecks = oneCheck }},
		"the next head batch":   {allow: 3, want: 3, status: 200, setup: func(l *Loop) { l.ReviewHeads = twoHeadBatches }},
		"heads with Stamps set": {allow: 3, want: 3, status: 200, setup: func(l *Loop) { l.ReviewHeads = twoHeadBatches; l.Stamps = func() Stamps { return Stamps{} } }},
	} {
		t.Run(name, func(t *testing.T) {
			c, requests := recording(t, func(n int) int {
				if n == 0 {
					return tc.status
				}
				return 200
			})
			c.Gate = allowing(tc.allow)
			r := newRig(3) // two event batches
			r.loop.Poster = c
			if tc.setup != nil {
				tc.setup(r.loop)
			}
			code := r.loop.Run(context.Background())
			class, ok := errClass(r.loop)
			if code != 1 || !ok || class != client.Held || requests() != tc.want {
				t.Fatalf("exit %d, %v, %d requests: %s", code, r.loop.Err(), requests(), r.logs)
			}
		})
	}
}

// AC10
func TestGateForbiddenEndsTheLoop(t *testing.T) {
	for name, events := range map[string]int{"on events": 1, "on a check": 0} {
		t.Run(name, func(t *testing.T) {
			c, requests := recording(t, func(int) int { return 403 })
			r := newRig(events)
			r.loop.Poster, r.loop.Once = c, false
			r.loop.WorkflowChecks = oneCheck
			r.loop.Wait = func(context.Context, time.Duration) error { return context.Canceled }
			code := r.loop.Run(context.Background())
			class, ok := errClass(r.loop)
			if code != 1 || !ok || class != client.Forbidden || requests() != 1 {
				t.Fatalf("exit %d, %v, %d requests: %s", code, r.loop.Err(), requests(), r.logs)
			}
			if !strings.Contains(r.logs.String(), "access to this repo") || strings.Contains(r.logs.String(), "login") {
				t.Fatalf("message: %s", r.logs)
			}
		})
	}
}

type brokenState struct{ fakeState }

func (*brokenState) Begin() (string, bool, error) { return "", false, errors.New("disk") }

func TestGateErrTellsTheFailuresApart(t *testing.T) {
	for status, want := range map[int]client.Class{401: client.Unauthorized, 422: client.Rejected} {
		c, _ := recording(t, func(int) int { return status })
		r := newRig(1)
		r.loop.Poster = c
		if code := r.loop.Run(context.Background()); code != 1 {
			t.Fatalf("exit %d", code)
		}
		if class, ok := errClass(r.loop); !ok || class != want {
			t.Errorf("status %d: %v", status, r.loop.Err())
		}
	}
	r := newRig(1)
	r.loop.State = &brokenState{}
	r.loop.Run(context.Background())
	if _, ok := errClass(r.loop); ok || r.loop.Err() == nil {
		t.Errorf("local fault: %v", r.loop.Err())
	}
}

// stuckPoster never gets an answer from its server.
type stuckPoster struct{ posting chan struct{} }

func (p stuckPoster) Post(ctx context.Context, _ client.Source, _ []client.Item) (client.Result, error) {
	select {
	case p.posting <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return client.Result{}, ctx.Err()
}

type failingPoster struct{}

func (failingPoster) Post(context.Context, client.Source, []client.Item) (client.Result, error) {
	return client.Result{}, &client.Error{Class: client.Retryable, Status: 503}
}

// AC6
func TestGateNoSlotIsHeldWhileSendingOrWaiting(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	bin := filepath.Join(t.TempDir(), "rig")
	script := "#!/bin/sh\nfor i in 1 2 3; do echo '{\"format\":1,\"event\":{\"id\":\"a\"}}'; done\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, waitsToRetry := range map[string]bool{"server does not answer": false, "waiting to retry": true} {
		t.Run(name, func(t *testing.T) {
			slots := source.NewSlots(1)
			runner := source.Runner{Bin: bin, Repo: "/r", Slots: slots}
			ctx, cancel := context.WithCancel(context.Background())
			sending := make(chan struct{}, 1)
			a := newRig(0)
			a.loop.Scanner, a.loop.Poster = runner, stuckPoster{sending}
			if waitsToRetry {
				a.loop.Poster = failingPoster{}
				a.loop.Wait = func(ctx context.Context, _ time.Duration) error {
					select {
					case sending <- struct{}{}:
					default:
					}
					<-ctx.Done()
					return ctx.Err()
				}
			}
			done := make(chan int)
			go func() { done <- a.loop.Run(ctx) }()
			defer func() { cancel(); <-done }()
			<-sending
			b := newRig(0)
			b.loop.Scanner = runner
			bctx, stop := context.WithTimeout(ctx, 5*time.Second)
			defer stop()
			b.loop.Run(bctx)
			if b.st.commits != 1 {
				t.Fatalf("the other repo did not scan: %s", b.logs)
			}
		})
	}
}

type deadlinePoster struct {
	fakePoster
	unlimited int
}

func (p *deadlinePoster) Post(ctx context.Context, src client.Source, items []client.Item) (client.Result, error) {
	if _, ok := ctx.Deadline(); !ok {
		p.unlimited++
	}
	return p.fakePoster.Post(ctx, src, items)
}

// AC7: a read's limit is the Runner's, from the slot; a send has its own.
func TestGateLoopLimitsSendsNotReads(t *testing.T) {
	for _, stamps := range []bool{false, true} {
		r := newRig(0)
		limited := func(ctx context.Context) {
			if _, ok := ctx.Deadline(); ok {
				t.Error("a read was given a time limit before it had a slot")
			}
		}
		r.loop.WorkflowChecks = func(ctx context.Context) ([]workflowcheck.Observation, error) {
			limited(ctx)
			return oneCheck(ctx)
		}
		r.loop.ReviewHeads = func(ctx context.Context) ([]reviewhead.Observation, error) {
			limited(ctx)
			return twoHeadBatches(ctx)
		}
		if stamps {
			r.loop.Stamps = func() Stamps { return Stamps{} }
			r.loop.ReadWorkflow = func(ctx context.Context) (Workflow, error) { limited(ctx); return Workflow{}, nil }
		}
		po := &deadlinePoster{}
		r.loop.Poster = po
		r.loop.Run(context.Background())
		if len(po.srcs) != 3 || po.unlimited != 0 {
			t.Fatalf("%d sends, %d without a limit", len(po.srcs), po.unlimited)
		}
	}
}

// pair is two Loops for one repo and two servers on one clock and one repo.
type pair struct {
	a, b  *changeRig
	st    Stamps
	wall  time.Time
	mono  time.Duration
	mu    sync.Mutex
	reads int
	lists int
}

func newPair(cpu time.Duration) *pair {
	p := &pair{a: newChangeRig(), b: newChangeRig(), st: Stamps{Log: "l", Heads: "h"}, wall: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)}
	shared := NewSharedCheck()
	for _, c := range []*changeRig{p.a, p.b} {
		c.loop.Shared, c.loop.Once = shared, true
		c.loop.Stamps = func() Stamps { p.mu.Lock(); defer p.mu.Unlock(); return p.st }
		c.loop.Clock = func() (time.Time, time.Duration) { return p.wall, p.mono }
		c.loop.WorkflowChecks = func(ctx context.Context) ([]workflowcheck.Observation, error) {
			p.mu.Lock()
			p.reads++
			p.mu.Unlock()
			time.Sleep(20 * time.Millisecond) // the other loop arrives meanwhile
			source.AddCPU(ctx, cpu)
			return []workflowcheck.Observation{{Task: "T", ObservedAt: p.wall}}, nil
		}
		c.loop.ReviewHeads = func(context.Context) ([]reviewhead.Observation, error) {
			p.mu.Lock()
			p.lists++
			p.mu.Unlock()
			return []reviewhead.Observation{{Task: "T", ObservedAt: p.wall}}, nil
		}
	}
	return p
}

func (p *pair) advance(d time.Duration) { p.wall = p.wall.Add(d); p.mono += d }

func sentHeads(c *changeRig) (n int) {
	for _, s := range c.po.srcs {
		if len(s.ReviewHeads) > 0 {
			n++
		}
	}
	return n
}

// AC9
func TestGateSharedCheckRunsOncePerChange(t *testing.T) {
	p := newPair(0)
	for i, st := range []Stamps{{Log: "l", Heads: "h"}, {Log: "l2", Heads: "h"}, {Log: "l2", Heads: "h2"}} {
		p.st = st
		var wg sync.WaitGroup
		for _, c := range []*changeRig{p.a, p.b} {
			wg.Add(1)
			go func() { defer wg.Done(); c.loop.Run(context.Background()) }()
		}
		wg.Wait()
		for _, c := range []*changeRig{p.a, p.b} {
			if len(c.sends()) != i+1 || sentHeads(c) != i+1 {
				t.Fatalf("change %d: %d checks, %d heads sent", i, len(c.sends()), sentHeads(c))
			}
		}
		p.advance(2 * time.Second)
	}
	if p.reads != 3 || p.lists != 3 {
		t.Fatalf("%d rig next, %d rig task list", p.reads, p.lists)
	}
	// Each cursor is its own: a log change scanned by one is still due in the other.
	if p.a.rig.st.commits != 2 || p.b.rig.st.commits != 2 {
		t.Fatalf("commits %d and %d", p.a.rig.st.commits, p.b.rig.st.commits)
	}
}

// AC9
func TestGateSharedCheckCostIsNotSpentTwice(t *testing.T) {
	run := func(both bool) (int, int) {
		p := newPair(time.Second) // at most one check each 20 s
		for i := range 50 {
			p.st.Heads = time.Duration(i).String()
			p.a.loop.Run(context.Background())
			p.st.Heads += "moved"
			if both {
				p.b.loop.Run(context.Background())
			}
			p.advance(2 * time.Second)
		}
		return p.reads, len(p.b.sends())
	}
	one, _ := run(false)
	two, toB := run(true)
	if two != one || toB != one {
		t.Fatalf("%d checks with one loop, %d with two, %d results reached the second server", one, two, toB)
	}
}

// A gate cut short by the stop signal held nothing: the loop stops cleanly.
func TestGateCutShortByAStopIsNotHeld(t *testing.T) {
	for name, setup := range map[string]func(*Loop){
		"a workflow check": func(l *Loop) { l.WorkflowChecks = oneCheck },
		"review heads":     func(l *Loop) { l.ReviewHeads = twoHeadBatches },
	} {
		t.Run(name, func(t *testing.T) {
			c, requests := recording(t, func(int) int { return 200 })
			ctx, stop := context.WithCancel(context.Background())
			defer stop()
			c.Gate = func(ctx context.Context) (string, error) {
				stop()
				return "", ctx.Err()
			}
			r := newRig(0)
			r.loop.Poster, r.loop.Once = c, false
			setup(r.loop)
			code := r.loop.Run(ctx)
			if code != 0 || r.loop.Err() != nil || requests() != 0 {
				t.Fatalf("exit %d, %v, %d requests: %s", code, r.loop.Err(), requests(), r.logs)
			}
		})
	}
}

// postFunc is a Poster made of a function.
type postFunc func(context.Context, client.Source, []client.Item) (client.Result, error)

func (f postFunc) Post(ctx context.Context, src client.Source, items []client.Item) (client.Result, error) {
	return f(ctx, src, items)
}

// stuckCheckPost makes c's next check send hang until release is called.
func stuckCheckPost(c *changeRig) (entered chan struct{}, release func()) {
	entered = make(chan struct{})
	gate := make(chan struct{})
	c.loop.Poster = postFunc(func(ctx context.Context, src client.Source, items []client.Item) (client.Result, error) {
		if len(src.WorkflowChecks) > 0 {
			close(entered)
			<-gate
		}
		return c.po.Post(ctx, src, items)
	})
	return entered, func() { close(gate) }
}

// runsWhile fails if l cannot finish a cycle while another Loop is stuck.
func runsWhile(t *testing.T, l *Loop) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() { done <- l.Run(ctx) }()
	select {
	case <-done:
		cancel()
	case <-time.After(5 * time.Second):
		cancel()
		<-done
		t.Fatal("waited for the other loop's server")
	}
}

// AC9
func TestGateSharedLockIsNotHeldWhileSending(t *testing.T) {
	for name, follower := range map[string]bool{"the reader sends": false, "a follower sends": true} {
		t.Run(name, func(t *testing.T) {
			p := newPair(0)
			stuck, other := p.a, p.b
			if follower {
				p.a.loop.Run(context.Background())
				stuck, other = p.b, p.a
			}
			entered, release := stuckCheckPost(stuck)
			done := make(chan int, 1)
			go func() { done <- stuck.loop.Run(context.Background()) }()
			defer func() { release(); <-done }()
			<-entered
			if follower {
				p.mu.Lock()
				p.st.Heads = "h2" // the other loop has to take the lock and read
				p.mu.Unlock()
			}
			runsWhile(t, other.loop)
		})
	}
}

// sharedRig is one Loop with its own SharedCheck, for the ordering rules.
func sharedRig() *changeRig {
	c := newChangeRig()
	c.withChecks()
	c.loop.Shared = NewSharedCheck()
	return c
}

// AC9
func TestGateStampsMovedDuringTheScanAreCheckedAgain(t *testing.T) {
	c := sharedRig()
	c.sc.items = items(1)
	c.sc.onItem = func(int) { c.st.Log = "l2" }
	c.run(t, 2, 2*time.Second, nil)
	if len(c.sends()) != 2 || c.checks != 2 {
		t.Fatalf("%d checks, sent at %v", c.checks, c.sends())
	}
}

// AC9
func TestGateCheckOfEventsNotScannedIsNotSent(t *testing.T) {
	p := newPair(0)
	p.b.rig.sc.items = items(1)
	p.b.rig.sc.onItem = func(int) { // a write, and the other loop's cycle, during the scan
		p.b.rig.sc.onItem = nil
		p.st.Log = "l2"
		p.a.loop.Run(context.Background())
	}
	p.b.loop.Run(context.Background())
	if len(p.b.sends()) != 0 || p.reads != 1 {
		t.Fatalf("before the scan: %d sends, %d reads", len(p.b.sends()), p.reads)
	}
	p.advance(2 * time.Second)
	p.b.loop.Run(context.Background())
	if len(p.b.sends()) != 1 || p.reads != 1 {
		t.Fatalf("after the scan: %d sends, %d reads", len(p.b.sends()), p.reads)
	}
}

// AC9
func TestGateCheckIsNotSentUnderAnotherWorkflow(t *testing.T) {
	p := newPair(time.Second)
	p.a.loop.Run(context.Background())
	p.st.Settings = "s2" // the cost limit keeps the old result
	p.b.loop.Run(context.Background())
	if len(p.b.sends()) != 0 {
		t.Fatalf("sent %v", p.b.sends())
	}
}

// AC9
func TestGateStoppingLoopDoesNotFailTheSharedRead(t *testing.T) {
	p := newPair(0)
	ctx, stop := context.WithCancel(context.Background())
	p.a.loop.WorkflowChecks = func(ctx context.Context) ([]workflowcheck.Observation, error) {
		stop()
		return nil, ctx.Err()
	}
	p.a.loop.Run(ctx)
	p.b.loop.Run(context.Background())
	if len(p.b.sends()) != 1 {
		t.Fatalf("%d sends: %s", len(p.b.sends()), p.b.logs)
	}
}

// AC9: a result from before a move is sent once, while young, with its own time.
func TestGateStaleResultIsSentOnlyWhileYoung(t *testing.T) {
	for _, tc := range []struct {
		age  time.Duration
		sent int
	}{{5 * time.Second, 1}, {retryEvery, 0}} {
		p := newPair(2 * time.Second) // no new read for 40 s
		read := p.wall
		p.a.loop.Run(context.Background())
		p.advance(tc.age)
		p.st.Heads = "h2"
		p.b.loop.Run(context.Background())
		got := p.b.sends()
		if len(got) != tc.sent || (tc.sent == 1 && !got[0].Equal(read)) {
			t.Errorf("age %s: sent %v, read at %v", tc.age, got, read)
		}
	}
}

// AC10
func TestGateNothingFollowsTheFirstForbiddenFeed(t *testing.T) {
	for _, stamps := range []bool{false, true} {
		c, requests := recording(t, func(int) int { return 403 })
		r := newRig(0)
		r.loop.Poster = c
		r.loop.WorkflowChecks, r.loop.ReviewHeads = oneCheck, twoHeadBatches
		if stamps {
			r.loop.Stamps = func() Stamps { return Stamps{} }
		}
		if code := r.loop.Run(context.Background()); code != 1 || requests() != 1 {
			t.Errorf("stamps %v: exit %d, %d requests: %s", stamps, code, requests(), r.logs)
		}
	}
}
