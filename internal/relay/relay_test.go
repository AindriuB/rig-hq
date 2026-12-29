package relay

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/relay/client"
	"github.com/AindriuB/rig-hq/internal/relay/source"
	"github.com/AindriuB/rig-hq/internal/relay/state"
	"github.com/AindriuB/rig-hq/internal/reviewhead"
	"github.com/AindriuB/rig-hq/internal/workflowcheck"
)

type fakeState struct {
	mu                      sync.Mutex
	begins, commits, aborts int
	resets                  int
	from                    bool
}

func (s *fakeState) Begin() (string, bool, error) { s.begins++; return "scratch", s.from, nil }
func (s *fakeState) Commit() error                { s.commits++; return nil }
func (s *fakeState) Abort() error                 { s.aborts++; return nil }
func (s *fakeState) Reset() error                 { s.resets++; return nil }

type fakeScanner struct {
	items []source.Item
	err   error // returned after the items, when the callback accepted them all
	calls int
	// onItem runs before each item is handed over.
	onItem func(i int)
}

func (f *fakeScanner) Scan(ctx context.Context, cursor string, from bool, fn func(source.Item) error) error {
	f.calls++
	for i, it := range f.items {
		if f.onItem != nil {
			f.onItem(i)
		}
		if err := fn(it); err != nil {
			return err
		}
	}
	return f.err
}

type fakePoster struct {
	replies []error // per call; nil = ack; beyond the end = ack
	res     []client.Result
	batches [][]client.Item
	srcs    []client.Source
}

func (p *fakePoster) Post(ctx context.Context, src client.Source, items []client.Item) (client.Result, error) {
	n := len(p.batches)
	p.srcs = append(p.srcs, src)
	p.batches = append(p.batches, append([]client.Item(nil), items...))
	var r client.Result
	if n < len(p.res) {
		r = p.res[n]
	}
	if n < len(p.replies) && p.replies[n] != nil {
		return client.Result{}, p.replies[n]
	}
	return r, nil
}

func items(n int) []source.Item {
	var out []source.Item
	for i := 1; i <= n; i++ {
		out = append(out, source.Item{Task: "t-1", EventID: fmt.Sprintf("e%d", i), Event: []byte(fmt.Sprintf(`{"id":"e%d"}`, i))})
	}
	return out
}

type rig struct {
	st    *fakeState
	sc    *fakeScanner
	po    *fakePoster
	loop  *Loop
	logs  *bytes.Buffer
	waits []time.Duration
}

func newRig(n int) *rig {
	r := &rig{st: &fakeState{}, sc: &fakeScanner{items: items(n)}, po: &fakePoster{}, logs: &bytes.Buffer{}}
	r.loop = &Loop{
		State: r.st, Scanner: r.sc, Poster: r.po, MaxEvents: 2, Once: true, Interval: time.Millisecond,
		Log: slog.New(slog.NewTextHandler(r.logs, nil)),
		Wait: func(ctx context.Context, d time.Duration) error {
			r.waits = append(r.waits, d)
			return ctx.Err()
		},
	}
	return r
}

func TestCyclePostsInOrderThenCommits(t *testing.T) {
	r := newRig(5)
	if code := r.loop.Run(context.Background()); code != 0 {
		t.Fatalf("exit %d: %s", code, r.logs)
	}
	var got []string
	for _, b := range r.po.batches {
		if len(b) > 2 {
			t.Fatalf("batch of %d exceeds MaxEvents", len(b))
		}
		for _, it := range b {
			got = append(got, string(it.Event))
		}
	}
	want := `{"id":"e1"} {"id":"e2"} {"id":"e3"} {"id":"e4"} {"id":"e5"}`
	if strings.Join(got, " ") != want || len(r.po.batches) != 3 {
		t.Fatalf("posted %v in %d batches", got, len(r.po.batches))
	}
	if r.st.commits != 1 || r.st.aborts != 0 {
		t.Fatalf("commits %d aborts %d", r.st.commits, r.st.aborts)
	}
}

func TestCommitOnlyAfterLastAck(t *testing.T) {
	r := newRig(3)
	r.sc.onItem = func(i int) {
		if r.st.commits != 0 {
			t.Fatal("committed before the scan ended")
		}
	}
	r.loop.Run(context.Background())
	if r.st.commits != 1 || len(r.po.batches) != 2 {
		t.Fatalf("commits %d batches %d", r.st.commits, len(r.po.batches))
	}
}

func TestEmptyScanStillCommits(t *testing.T) {
	r := newRig(0)
	if r.loop.Run(context.Background()) != 0 || r.st.commits != 1 || len(r.po.batches) != 0 {
		t.Fatalf("commits %d batches %d", r.st.commits, len(r.po.batches))
	}
}

// AC2: a retryable failure on batch 2 of 3, then the context ends: no commit.
func TestRetryableThenCancelLeavesCursor(t *testing.T) {
	r := newRig(5)
	ctx, cancel := context.WithCancel(context.Background())
	retry := &client.Error{Class: client.Retryable, Status: 503}
	r.po.replies = []error{nil, retry, retry, retry}
	r.loop.Wait = func(ctx context.Context, d time.Duration) error {
		r.waits = append(r.waits, d)
		if len(r.waits) == 2 {
			cancel()
		}
		return ctx.Err()
	}
	if code := r.loop.Run(ctx); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if r.st.commits != 0 || r.st.aborts != 1 {
		t.Fatalf("commits %d aborts %d", r.st.commits, r.st.aborts)
	}
	if len(r.po.batches) != 3 { // batch 1 ack, batch 2 twice
		t.Fatalf("posts %d", len(r.po.batches))
	}
	if fmt.Sprint(r.po.batches[1]) != fmt.Sprint(r.po.batches[2]) {
		t.Fatal("retry sent a different batch")
	}
}

// AC4: Retry-After is honoured, and the backoff doubles up to 60 s.
func TestRetryAfterAndBackoff(t *testing.T) {
	r := newRig(1)
	r.po.replies = []error{
		&client.Error{Class: client.Retryable, Status: 503, RetryAfter: 5 * time.Second},
		&client.Error{Class: client.Retryable, Status: 503},
		&client.Error{Class: client.Retryable, Status: 503},
		&client.Error{Class: client.Retryable, Status: 503, RetryAfter: 90 * time.Second},
	}
	if r.loop.Run(context.Background()) != 0 || r.st.commits != 1 {
		t.Fatalf("commits %d: %s", r.st.commits, r.logs)
	}
	want := []time.Duration{5 * time.Second, 2 * time.Second, 4 * time.Second, 90 * time.Second}
	if fmt.Sprint(r.waits) != fmt.Sprint(want) {
		t.Fatalf("waits %v want %v", r.waits, want)
	}
}

func TestBackoffCapsAtSixtySeconds(t *testing.T) {
	r := newRig(1)
	for i := 0; i < 9; i++ {
		r.po.replies = append(r.po.replies, &client.Error{Class: client.Retryable})
	}
	r.loop.Run(context.Background())
	last := r.waits[len(r.waits)-1]
	if last != 60*time.Second {
		t.Fatalf("waits %v", r.waits)
	}
}

// AC3: a rejection aborts, logs the code and every event id, exits 1.
func TestRejectedAbortsAndLogsIDs(t *testing.T) {
	r := newRig(2)
	r.po.replies = []error{&client.Error{Class: client.Rejected, Status: 422, Code: "INVALID_EVENTS", Detail: "bad",
		Events: []client.EventError{{Index: 1, ID: "e2", Field: "x", Reason: "r"}}}}
	if code := r.loop.Run(context.Background()); code != 1 {
		t.Fatalf("exit %d", code)
	}
	if r.st.commits != 0 || r.st.aborts != 1 {
		t.Fatalf("commits %d aborts %d", r.st.commits, r.st.aborts)
	}
	for _, s := range []string{"INVALID_EVENTS", "e1,e2", "id=e2"} {
		if !strings.Contains(r.logs.String(), s) {
			t.Fatalf("log lacks %q: %s", s, r.logs)
		}
	}
	// f-z83t: a split rejection must not claim nothing was written.
	if strings.Contains(r.logs.String(), "nothing") || !strings.Contains(r.logs.String(), "may already be stored") {
		t.Fatalf("log: %s", r.logs)
	}
}

func TestUnauthorizedAbortsWithLoginHint(t *testing.T) {
	r := newRig(1)
	r.po.replies = []error{&client.Error{Class: client.Unauthorized, Status: 401}}
	if r.loop.Run(context.Background()) != 1 || r.st.commits != 0 || r.st.aborts != 1 {
		t.Fatalf("commits %d aborts %d", r.st.commits, r.st.aborts)
	}
	if !strings.Contains(r.logs.String(), "token refused; run rig-relay login") {
		t.Fatal(r.logs.String())
	}
}

func TestItemTooLargeAborts(t *testing.T) {
	r := newRig(1)
	r.loop.MaxBytes = 10
	r.sc.items[0].Event = []byte(`{"id":"e1","pad":"` + strings.Repeat("x", 100) + `"}`)
	if r.loop.Run(context.Background()) != 1 || r.st.commits != 0 || r.st.aborts != 1 || len(r.po.batches) != 0 {
		t.Fatalf("commits %d aborts %d", r.st.commits, r.st.aborts)
	}
	if !strings.Contains(r.logs.String(), "e1") {
		t.Fatal(r.logs.String())
	}
}

func TestScanErrorAbortsAndRetriesCycle(t *testing.T) {
	r := newRig(1)
	r.sc.err = errors.New("rig events: exit status 1: upgrading")
	n := 0
	r.loop.Wait = func(ctx context.Context, d time.Duration) error {
		r.waits = append(r.waits, d)
		if n++; n == 2 {
			r.sc.err = nil
		}
		return nil
	}
	if r.loop.Run(context.Background()) != 0 {
		t.Fatal(r.logs.String())
	}
	if r.sc.calls != 3 || r.st.aborts != 2 || r.st.commits != 1 {
		t.Fatalf("scans %d aborts %d commits %d", r.sc.calls, r.st.aborts, r.st.commits)
	}
	if fmt.Sprint(r.waits) != fmt.Sprint([]time.Duration{time.Second, 2 * time.Second}) {
		t.Fatalf("waits %v", r.waits)
	}
}

// f-tm8d: cancelling mid-line makes rig's output a parse error, not ctx.Err();
// the cycle must still stop cleanly rather than retry.
func TestCancelDuringScanWithParseErrorStops(t *testing.T) {
	r := newRig(0)
	ctx, cancel := context.WithCancel(context.Background())
	r.sc.err = errors.New("rig events line 3: not a JSON object: unexpected end of JSON input")
	r.sc.onItem = nil
	r.loop.Scanner = scannerFunc(func(c context.Context, _ string, _ bool, _ func(source.Item) error) error {
		cancel()
		return r.sc.err
	})
	r.loop.Once = false
	if code := r.loop.Run(ctx); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if r.st.commits != 0 || r.st.aborts != 1 || len(r.waits) != 0 {
		t.Fatalf("commits %d aborts %d waits %v", r.st.commits, r.st.aborts, r.waits)
	}
}

type scannerFunc func(context.Context, string, bool, func(source.Item) error) error

func (f scannerFunc) Scan(ctx context.Context, c string, from bool, fn func(source.Item) error) error {
	return f(ctx, c, from, fn)
}

// AC6
func TestGapsLoggedOnceAndNeverStop(t *testing.T) {
	r := newRig(1)
	r.loop.Once = false
	gap := client.Gap{Repo: "h/o/r", Task: "t-1", Missing: []client.Range{{From: 2, To: 4}}}
	r.po.res = []client.Result{{Gaps: []client.Gap{gap}}, {Gaps: []client.Gap{gap}},
		{Gaps: []client.Gap{{Task: "t-1", Missing: []client.Range{{From: 6, To: 6}}}}}}
	cycles := 0
	r.loop.Wait = func(ctx context.Context, d time.Duration) error {
		if cycles++; cycles == 3 {
			return context.Canceled
		}
		return nil
	}
	if r.loop.Run(context.Background()) != 0 || r.st.commits != 3 {
		t.Fatalf("commits %d", r.st.commits)
	}
	if n := strings.Count(r.logs.String(), "level=WARN msg=\"server reports a gap\""); n != 2 {
		t.Fatalf("%d gap warnings: %s", n, r.logs)
	}
}

// AC5: --from-start resets once, not every cycle.
func TestFromStartResetsOnce(t *testing.T) {
	r := newRig(1)
	r.loop.FromStart = true
	r.loop.Once = false
	cycles := 0
	r.loop.Wait = func(ctx context.Context, d time.Duration) error {
		if cycles++; cycles == 2 {
			return context.Canceled
		}
		return nil
	}
	r.loop.Run(context.Background())
	if r.st.resets != 1 || r.st.begins != 2 {
		t.Fatalf("resets %d begins %d", r.st.resets, r.st.begins)
	}
}

func TestLoopSleepsIntervalBetweenCycles(t *testing.T) {
	r := newRig(0)
	r.loop.Once = false
	r.loop.Interval = 7 * time.Second
	r.loop.Wait = func(ctx context.Context, d time.Duration) error {
		r.waits = append(r.waits, d)
		if len(r.waits) == 2 {
			return context.Canceled
		}
		return nil
	}
	r.loop.Run(context.Background())
	if fmt.Sprint(r.waits) != fmt.Sprint([]time.Duration{7 * time.Second, 7 * time.Second}) || r.st.commits != 2 {
		t.Fatalf("waits %v commits %d", r.waits, r.st.commits)
	}
}

func bigItem(id string, n int) source.Item {
	return source.Item{Task: "t-1", EventID: id, Event: []byte(fmt.Sprintf(`{"id":%q,"pad":%q}`, id, strings.Repeat("x", n)))}
}

func defRig(items []source.Item) *rig {
	r := newRig(0)
	r.sc.items = items
	r.loop.MaxEvents = 100
	r.loop.MaxBytes = 65536
	r.loop.Source = client.Source{Repo: "r", Clone: "c", WorkflowName: "w", WorkflowVersion: 1,
		Definition: []byte(`{"pad":"` + strings.Repeat("d", 8192) + `"}`)}
	return r
}

func TestOversizeWithDefinitionGoesBare(t *testing.T) {
	r := defRig([]source.Item{bigItem("e1", 10), bigItem("e2", 60000), bigItem("e3", 10)})
	if code := r.loop.Run(context.Background()); code != 0 {
		t.Fatalf("exit %d: %s", code, r.logs)
	}
	if len(r.po.batches) != 3 || r.st.commits != 1 {
		t.Fatalf("%d batches, commits %d: %s", len(r.po.batches), r.st.commits, r.logs)
	}
	for i, b := range r.po.batches {
		if len(b) != 1 || !strings.Contains(string(b[0].Event), fmt.Sprintf(`"e%d"`, i+1)) {
			t.Fatalf("batch %d out of order: %v", i, b)
		}
		if bare := len(r.po.srcs[i].Definition) == 0; bare != (i == 1) {
			t.Fatalf("batch %d bare=%v", i, bare)
		}
	}
	var warns int
	for _, line := range strings.Split(r.logs.String(), "\n") {
		if strings.Contains(line, "level=WARN") && strings.Contains(line, "event=e2") && strings.Contains(line, "definition=none") && !strings.Contains(line, "reason=\"\"") && strings.Contains(line, "reason=") {
			warns++
		}
	}
	if warns != 1 {
		t.Fatalf("warn records %d: %s", warns, r.logs)
	}
}

func TestOversizeEvenBareStillFatal(t *testing.T) {
	r := defRig([]source.Item{bigItem("e1", 70000)})
	if code := r.loop.Run(context.Background()); code != 1 {
		t.Fatalf("exit %d", code)
	}
	if !strings.Contains(r.logs.String(), "event too large to send") || len(r.po.batches) != 0 {
		t.Fatalf("%s", r.logs)
	}
}

// recState adds the real sync-time files to the fake cursor state.
type recState struct {
	*fakeState
	d *state.Dir
}

func (s recState) WriteLastAck(t time.Time) error  { return s.d.WriteLastAck(t) }
func (s recState) WriteLastFail(t time.Time) error { return s.d.WriteLastFail(t) }

func newRecRig(t *testing.T) (*rig, *state.Dir) {
	d, err := state.Open(t.TempDir(), "https://hq.example")
	if err != nil {
		t.Fatal(err)
	}
	r := newRig(3)
	r.loop.State = recState{r.st, d}
	return r, d
}

func TestLastAckWrittenAfterAcknowledgedCycle(t *testing.T) {
	r, d := newRecRig(t)
	before := time.Now().Add(-time.Second)
	if code := r.loop.Run(context.Background()); code != 0 {
		t.Fatalf("exit %d: %s", code, r.logs)
	}
	got, ok, err := d.LastAck()
	if err != nil || !ok || got.Before(before) || got.After(time.Now().Add(time.Second)) {
		t.Fatalf("last_ack %v %v %v", got, ok, err)
	}
	if _, ok, _ := d.LastFail(); ok {
		t.Fatal("last_fail written on success")
	}
}

func TestLastFailWrittenOnServerFailure(t *testing.T) {
	r, d := newRecRig(t)
	r.po.replies = []error{&client.Error{Class: client.Retryable, Status: 503}}
	r.loop.Wait = func(ctx context.Context, _ time.Duration) error { return context.Canceled }
	if code := r.loop.Run(context.Background()); code != 0 {
		t.Fatalf("exit %d: %s", code, r.logs)
	}
	if _, ok, err := d.LastFail(); err != nil || !ok {
		t.Fatalf("last_fail %v %v", ok, err)
	}
	if _, ok, _ := d.LastAck(); ok {
		t.Fatal("last_ack written without an ack")
	}
}

func TestLastFailWrittenOnTransportError(t *testing.T) {
	r, d := newRecRig(t)
	r.po.replies = []error{errors.New("dial tcp: connection refused")}
	r.loop.Wait = func(ctx context.Context, _ time.Duration) error { return context.Canceled }
	before := time.Now().Add(-time.Second)
	if code := r.loop.Run(context.Background()); code != 0 {
		t.Fatalf("exit %d: %s", code, r.logs)
	}
	got, ok, err := d.LastFail()
	if err != nil || !ok || got.Before(before) || got.After(time.Now().Add(time.Second)) {
		t.Fatalf("last_fail %v %v %v", got, ok, err)
	}
	if _, ok, _ := d.LastAck(); ok {
		t.Fatal("last_ack written without an ack")
	}
}

func TestReviewReportFailureLeavesEventCursorCommitted(t *testing.T) {
	r := newRig(0)
	r.loop.ReviewHeads = func(context.Context) ([]reviewhead.Observation, error) {
		return []reviewhead.Observation{{Task: "T"}}, nil
	}
	r.po.replies = []error{errors.New("old server")}
	if code := r.loop.Run(context.Background()); code != 0 || r.st.commits != 1 || r.st.aborts != 0 || len(r.po.srcs) != 1 || len(r.po.srcs[0].ReviewHeads) != 1 {
		t.Fatalf("exit %d: %s", code, r.logs)
	}
	r.loop.reportHeads(context.Background())
	if len(r.po.srcs) != 1 {
		t.Fatal("unthrottled heartbeat")
	}
}

func TestSharedLoginWorkflowReportFailureSaysWhy(t *testing.T) {
	r := newRig(0)
	r.loop.WorkflowChecks = func(context.Context) ([]workflowcheck.Observation, error) {
		return []workflowcheck.Observation{{Task: "T"}}, nil
	}
	cause := errors.New("oidcdev: refresh token rejected (invalid_grant)")
	r.po.replies = []error{&client.Error{Class: client.Unauthorized, Detail: "no token available", Cause: cause}}
	if code := r.loop.Run(context.Background()); code != 0 {
		t.Fatalf("exit %d: %s", code, r.logs)
	}
	for _, want := range []string{"workflow report failed", "no token available", "invalid_grant"} {
		if !strings.Contains(r.logs.String(), want) {
			t.Errorf("log lacks %q: %s", want, r.logs)
		}
	}
}

func TestSharedLoginCheckInterval(t *testing.T) {
	r := newRig(0)
	r.loop.Once = false
	r.loop.CheckEvery = time.Nanosecond
	cycles := 0
	r.loop.Wait = func(context.Context, time.Duration) error {
		if cycles++; cycles == 3 {
			return context.Canceled
		}
		time.Sleep(time.Millisecond)
		return nil
	}
	checks := 0
	r.loop.WorkflowChecks = func(context.Context) ([]workflowcheck.Observation, error) { checks++; return nil, nil }
	if code := r.loop.Run(context.Background()); code != 0 || checks != 3 {
		t.Fatalf("exit %d, %d checks", code, checks)
	}
}
