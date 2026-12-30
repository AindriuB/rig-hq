//go:build relaybench

package relaybench

import (
	"testing"
	"time"
)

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
