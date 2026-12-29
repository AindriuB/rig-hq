package source

import (
	"io"
	"sync"
	"time"
)

const defaultIdleLimit = time.Minute

// idle stops a command that prints nothing for limit while it is being waited
// for. It is disarmed while the caller handles a line, so sending is not timed.
type idle struct {
	mu       sync.Mutex
	limit    time.Duration
	deadline time.Time
	timer    *time.Timer // nil: disarmed
	fired    bool
	stop     func()
}

func (i *idle) arm() {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.deadline = time.Now().Add(i.limit)
	i.timer = time.AfterFunc(i.limit, i.expire)
}

func (i *idle) expire() {
	i.mu.Lock()
	// A callback already queued when the timer was disarmed or pushed back.
	if i.timer == nil || time.Now().Before(i.deadline) {
		i.mu.Unlock()
		return
	}
	i.fired = true
	i.mu.Unlock()
	i.stop()
}

// printed pushes the deadline back.
func (i *idle) printed() {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.timer != nil {
		i.deadline = time.Now().Add(i.limit)
		i.timer.Reset(i.limit)
	}
}

func (i *idle) disarm() {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.timer != nil {
		i.timer.Stop()
		i.timer = nil
	}
}

func (i *idle) hasFired() bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.fired
}

// idleReader times only the reads themselves.
type idleReader struct {
	r io.Reader
	i *idle
}

func (r idleReader) Read(p []byte) (int, error) {
	r.i.arm()
	defer r.i.disarm()
	return r.r.Read(p)
}

// idleWriter counts stderr output as printing.
type idleWriter struct {
	w io.Writer
	i *idle
}

func (w idleWriter) Write(p []byte) (int, error) {
	w.i.printed()
	return w.w.Write(p)
}
