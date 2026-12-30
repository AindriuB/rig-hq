//go:build relaybench

package relaybench

import (
	"fmt"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"
)

// HQ drops a check 90 s after its observedAt, however lately it was sent.
func TestOneProcessResentCheckAges(t *testing.T) {
	hq := &server{seen: map[string]time.Time{}}
	hq.reset()
	body := fmt.Sprintf(`{"source":{"clone":"c","workflowChecks":[{"task":"t","observedAt":%q}]}}`,
		time.Now().Add(-10*time.Minute).Format(time.RFC3339Nano))
	for range 3 {
		hq.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/", strings.NewReader(body)))
	}
	_, _, _, oldest := hq.report()
	if misses := (oneRun{written: 1, oldest: oldest}).deliveryMisses(); len(misses) != 1 {
		t.Errorf("oldest check %s, delivery misses %q; want the old check", oldest, misses)
	}
}

// A load left running after a Fatalf writes once the scratch HOME is gone.
func TestLoadEndsWithItsWindow(t *testing.T) {
	ended, left := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(left)
		underLoad(func(stop <-chan struct{}) { <-stop; close(ended) }, runtime.Goexit) // as Fatalf does
	}()
	<-left
	select {
	case <-ended:
	default:
		t.Error("the load is still running")
	}
}

func TestOneProcessVerdict(t *testing.T) {
	within := oneRun{idle: 1.99, busy: 9.99, written: 1, slowest: 5 * time.Second, oldest: 90*time.Second - time.Millisecond}
	for _, c := range []struct {
		name          string
		change        func(*oneRun)
		cpu, delivery int
	}{
		{"within the limits", func(*oneRun) {}, 0, 0},
		{"idle CPU", func(r *oneRun) { r.idle = 2 }, 1, 0},
		{"busy CPU", func(r *oneRun) { r.busy = 10 }, 1, 0},
		{"a lost event", func(r *oneRun) { r.lost = 1 }, 0, 1},
		{"a slow event", func(r *oneRun) { r.slowest = 5*time.Second + time.Millisecond }, 0, 1},
		{"an old check", func(r *oneRun) { r.oldest = 90 * time.Second }, 0, 1},
		{"no event written", func(r *oneRun) { r.written = 0 }, 0, 1},
		{"another problem", func(r *oneRun) { r.problems = []string{"x"} }, 0, 1},
	} {
		r := within
		c.change(&r)
		if cpu, delivery := r.cpuMisses(), r.deliveryMisses(); len(cpu) != c.cpu || len(delivery) != c.delivery {
			t.Errorf("%s: CPU misses %q, delivery misses %q; want %d and %d", c.name, cpu, delivery, c.cpu, c.delivery)
		}
	}
}
