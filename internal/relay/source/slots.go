package source

import "context"

// Slots limits how many rig processes run at once, across the Runners given it.
type Slots struct{ ch chan struct{} }

// NewSlots returns n slots; fewer than one gives one.
func NewSlots(n int) *Slots { return &Slots{make(chan struct{}, max(n, 1))} }

// acquire waits for a slot; the caller runs release once. Nil never waits.
func (s *Slots) acquire(ctx context.Context) (release func(), err error) {
	if s == nil {
		return func() {}, nil
	}
	select {
	case s.ch <- struct{}{}:
		return func() { <-s.ch }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
