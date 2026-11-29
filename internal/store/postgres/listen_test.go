package postgres_test

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/store/postgres"
	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
	"github.com/jackc/pgx/v5"
)

type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

var listenSeq int

func appendOne(t *testing.T, s *postgres.Store) {
	t.Helper()
	listenSeq++
	if _, n, err := s.AppendEvents(ctx, 1, []postgres.EventRecord{rec(ev(fmt.Sprintf("L%04d", listenSeq), listenSeq))}); err != nil || n != 0 {
		t.Fatalf("append: dup=%d err=%v", n, err)
	}
}

func recvWake(t *testing.T, ch <-chan struct{}, within time.Duration) {
	t.Helper()
	select {
	case _, ok := <-ch:
		if !ok {
			t.Fatal("channel closed, want wake")
		}
	case <-time.After(within):
		t.Fatalf("no wake within %v", within)
	}
}

// ready waits for the listener's first wake (LISTEN is in place).
func ready(t *testing.T, chs ...<-chan struct{}) {
	t.Helper()
	for _, ch := range chs {
		recvWake(t, ch, 10*time.Second)
	}
}

func noWake(t *testing.T, ch <-chan struct{}, d time.Duration) {
	t.Helper()
	select {
	case _, ok := <-ch:
		if !ok {
			t.Fatal("channel closed")
		}
		t.Fatal("unexpected wake")
	case <-time.After(d):
	}
}

func TestAppendNotifies(t *testing.T) {
	dsn := pgtest.DSN(t)
	s := pgtest.Open(t, dsn)
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	if _, err := c.Exec(ctx, "listen "+postgres.NotifyChannel); err != nil {
		t.Fatal(err)
	}
	wait := func(d time.Duration) bool {
		wc, cancel := context.WithTimeout(ctx, d)
		defer cancel()
		_, err := c.WaitForNotification(wc)
		return err == nil
	}
	if _, _, err := s.AppendEvents(ctx, 1, []postgres.EventRecord{rec(ev("01A", 1))}); err != nil {
		t.Fatal(err)
	}
	if !wait(5 * time.Second) {
		t.Fatal("no notification after accepting append")
	}
	if wait(300 * time.Millisecond) {
		t.Fatal("more than one notification")
	}
	if _, _, err := s.AppendEvents(ctx, 1, []postgres.EventRecord{rec(ev("01A", 1))}); err != nil {
		t.Fatal(err)
	}
	if wait(300 * time.Millisecond) {
		t.Fatal("notified for duplicates")
	}
	bad := rec(ev("01B", 2))
	bad.Raw = []byte(`{`)
	if _, _, err := s.AppendEvents(ctx, 1, []postgres.EventRecord{rec(ev("01C", 3)), bad}); err == nil {
		t.Fatal("want invalid events error")
	}
	if wait(300 * time.Millisecond) {
		t.Fatal("notified for refused batch")
	}
}

func TestListenerWakesSubscribers(t *testing.T) {
	dsn := pgtest.DSN(t)
	a := pgtest.Open(t, dsn)
	if err := a.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	b := pgtest.Open(t, dsn)
	lctx, cancel := context.WithCancel(ctx)
	defer cancel()
	l := a.Listen(lctx, nil)
	c1, cancel1 := l.Subscribe()
	c2, cancel2 := l.Subscribe()
	defer cancel1()
	defer cancel2()
	ready(t, c1, c2)
	appendOne(t, b)
	recvWake(t, c1, 10*time.Second)
	recvWake(t, c2, 10*time.Second)
}

func TestListenerSlowSubscriber(t *testing.T) {
	dsn := pgtest.DSN(t)
	s := pgtest.Open(t, dsn)
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	lctx, cancel := context.WithCancel(ctx)
	defer cancel()
	l := s.Listen(lctx, nil)
	slow, c1 := l.Subscribe()
	fast, c2 := l.Subscribe()
	defer c1()
	defer c2()
	ready(t, fast)
	for i := 0; i < 3; i++ {
		appendOne(t, s)
		recvWake(t, fast, 10*time.Second)
	}
	if n := len(slow); n > 1 {
		t.Fatalf("slow channel holds %d", n)
	}
}

func TestListenerCancel(t *testing.T) {
	dsn := pgtest.DSN(t)
	s := pgtest.Open(t, dsn)
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	lctx, cancel := context.WithCancel(ctx)
	defer cancel()
	l := s.Listen(lctx, nil)
	gone, cancelGone := l.Subscribe()
	kept, cancelKept := l.Subscribe()
	defer cancelKept()
	ready(t, gone, kept)
	cancelGone()
	appendOne(t, s)
	recvWake(t, kept, 10*time.Second)
	noWake(t, gone, 200*time.Millisecond)
	cancelGone()
}

func listenBackends(t *testing.T, dsn string) int {
	t.Helper()
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	var n int
	if err := c.QueryRow(ctx, `select count(*) from pg_stat_activity
		where application_name = 'righq-listen' and datname = current_database()`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestListenerReconnect(t *testing.T) {
	dsn := pgtest.DSN(t)
	s := pgtest.Open(t, dsn)
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	buf := &lockedBuf{}
	lctx, cancel := context.WithCancel(ctx)
	defer cancel()
	l := s.Listen(lctx, slog.New(slog.NewTextHandler(buf, nil)))
	c1, cancel1 := l.Subscribe()
	c2, cancel2 := l.Subscribe()
	defer cancel1()
	defer cancel2()
	ready(t, c1, c2)

	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	if _, err := c.Exec(ctx, `select pg_terminate_backend(pid) from pg_stat_activity
		where application_name = 'righq-listen' and datname = current_database()`); err != nil {
		t.Fatal(err)
	}
	recvWake(t, c1, 10*time.Second)
	recvWake(t, c2, 10*time.Second)
	appendOne(t, s)
	recvWake(t, c1, 10*time.Second)
	recvWake(t, c2, 10*time.Second)

	out := buf.String()
	if !strings.Contains(out, "level=WARN") {
		t.Fatalf("no warn logged: %q", out)
	}
	if strings.Contains(out, dsn) || strings.Contains(out, "postgres://") || strings.Contains(strings.ToLower(out), "password") {
		t.Fatalf("log leaks connection details: %q", out)
	}
}

func TestListenerStop(t *testing.T) {
	dsn := pgtest.DSN(t)
	s := pgtest.Open(t, dsn)
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	lctx, cancel := context.WithCancel(ctx)
	l := s.Listen(lctx, nil)
	c1, _ := l.Subscribe()
	c2, _ := l.Subscribe()
	ready(t, c1, c2)
	if n := listenBackends(t, dsn); n != 1 {
		t.Fatalf("backends %d, want 1", n)
	}
	cancel()
	deadline := time.After(time.Second)
	for _, ch := range []<-chan struct{}{c1, c2} {
		for open := true; open; {
			select {
			case _, open = <-ch:
			case <-deadline:
				t.Fatal("subscriber channel not closed within 1s")
			}
		}
	}
	for end := time.Now().Add(time.Second); listenBackends(t, dsn) != 0; {
		if time.Now().After(end) {
			t.Fatal("listen backend remains")
		}
		time.Sleep(20 * time.Millisecond)
	}
	late, _ := l.Subscribe()
	if _, ok := <-late; ok {
		t.Fatal("late subscribe channel not closed")
	}
}
