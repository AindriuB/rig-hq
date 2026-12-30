package source

import "context"

// Slots limits how many rig processes run at once, across the Runners given it.
type Slots struct {
	ch  chan struct{}
	own chan struct{} // nil: no limit of its own
}

// NewSlots returns n slots; fewer than one gives one.
func NewSlots(n int) *Slots { return &Slots{ch: make(chan struct{}, max(n, 1))} }

// One shares these slots, and its users hold at most one of them at a time: a
// repo that hangs then leaves the others to the rest.
func (s *Slots) One() *Slots { return &Slots{ch: s.ch, own: make(chan struct{}, 1)} }

// acquire waits for a slot; the caller runs release once. Nil never waits.
func (s *Slots) acquire(ctx context.Context) (release func(), err error) {
	if s == nil {
		return func() {}, nil
	}
	// Its own first, so that waiting for it holds none of the shared ones.
	if s.own != nil {
		select {
		case s.own <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	free := func() {
		if s.own != nil {
			<-s.own
		}
	}
	select {
	case s.ch <- struct{}{}:
		return func() { <-s.ch; free() }, nil
	case <-ctx.Done():
		free()
		return nil, ctx.Err()
	}
}
