//go:build relaybench

package relaybench

import (
	"fmt"
	"net/http/httptest"
	"os/exec"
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

func TestPriorityWatch(t *testing.T) {
	low, high := proc{1, 4, "git"}, proc{2, 46, "(git)"}
	short := func(pid int) []proc { return []proc{{pid, 31, "(git)"}} }
	for _, c := range []struct {
		name    string
		samples [][]proc
		want    bool
	}{
		{"all at low priority", [][]proc{{low}, {low}}, true},
		{"above it in one sample", [][]proc{{low}, {low, high}, {low}}, true},
		{"above it in two samples apart", [][]proc{{low, high}, {low}, {low, high}, {low}}, true},
		{"one child above it in two samples in a row", [][]proc{{low}, {low, high}, {low, high}, {low}, {low}}, false},
		{"short children at normal priority, each seen once", [][]proc{short(3), short(4), short(5)}, false},
		{"no child seen", [][]proc{{}}, false},
	} {
		var w priorityWatch
		for _, s := range c.samples {
			w.add(s)
		}
		if w.low() != c.want {
			t.Errorf("%s: low priority %v, want %v", c.name, w.low(), c.want)
		}
	}
}

// Real processes: the child of a shell, at normal and at low priority.
func TestPriorityWatchSeesARealChild(t *testing.T) {
	for _, c := range []struct {
		name   string
		prefix []string
		want   bool
	}{
		{"normal priority", nil, false},
		{"low priority", []string{"taskpolicy", "-b"}, true},
	} {
		args := append(c.prefix, "/bin/sh", "-c", "sleep 1; true")
		parent := exec.Command(args[0], args[1:]...)
		if err := parent.Start(); err != nil {
			t.Fatal(err)
		}
		var w priorityWatch
		for end := time.Now().Add(700 * time.Millisecond); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
			_, _, children := processes(t, parent.Process.Pid)
			w.add(children)
		}
		if err := parent.Wait(); err != nil {
			t.Fatal(err)
		}
		if w.low() != c.want {
			t.Errorf("%s: low priority %v, want %v; %d of %d samples above, highest %d", c.name, w.low(), c.want, w.above, w.seen, w.highest)
		}
	}
}

func TestOneProcessVerdict(t *testing.T) {
	within := oneRun{idle: 5.99, busy: 19.99, written: 1, slowest: 5 * time.Second, oldest: 90*time.Second - time.Millisecond}
	for _, c := range []struct {
		name          string
		change        func(*oneRun)
		cpu, delivery int
	}{
		{"within the limits", func(*oneRun) {}, 0, 0},
		{"idle CPU", func(r *oneRun) { r.idle = 6 }, 1, 0},
		{"busy CPU", func(r *oneRun) { r.busy = 20 }, 1, 0},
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
