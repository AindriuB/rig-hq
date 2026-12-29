package source

import (
	"context"
	"time"
)

type cpuKey struct{}

// MeterCPU returns a context that collects the CPU time of the commands run
// under it, their reaped children included.
func MeterCPU(ctx context.Context) (context.Context, *time.Duration) {
	d := new(time.Duration)
	return context.WithValue(ctx, cpuKey{}, d), d
}

// AddCPU adds CPU time to ctx's meter, if it has one.
func AddCPU(ctx context.Context, d time.Duration) {
	if m, ok := ctx.Value(cpuKey{}).(*time.Duration); ok {
		*m += d
	}
}
