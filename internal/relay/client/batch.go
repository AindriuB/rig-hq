package client

import (
	"bytes"
	"encoding/json"
	"errors"

	"github.com/AindriuB/rig-hq/internal/reviewhead"
	"github.com/AindriuB/rig-hq/internal/workflowcheck"
)

const (
	defaultMaxEvents = 1000
	defaultMaxBytes  = 4 << 20
)

// ErrItemTooLarge reports an item that would not fit even an empty batch.
var ErrItemTooLarge = errors.New("relay client: item exceeds the batch limits")

// Batch packs items into one request body within an event and byte limit.
type Batch struct {
	prefix    int
	maxEvents int
	maxBytes  int
	items     []Item
	size      int // exact encoded body size of the current items
}

// NewBatch returns an empty batch for src. A zero limit means 1000 events and 4 MiB.
func NewBatch(src Source, maxEvents, maxBytes int) *Batch {
	if maxEvents <= 0 {
		maxEvents = defaultMaxEvents
	}
	if maxBytes <= 0 {
		maxBytes = defaultMaxBytes
	}
	b := &Batch{prefix: len(bodyPrefix(src)), maxEvents: maxEvents, maxBytes: maxBytes}
	b.size = b.prefix + len(bodySuffix)
	return b
}

// TryAdd sizes the item once on the normal path. A full batch returns
// false without an error. An item too large even on its own returns an error.
func (b *Batch) TryAdd(it Item) (bool, error) {
	n := itemSize(it)
	if err := b.check(n); err != nil {
		return false, err
	}
	if !b.fits(n) {
		return false, nil
	}
	b.add(it, n)
	return true, nil
}

// Check returns ErrItemTooLarge if it cannot fit an empty batch, else nil.
func (b *Batch) Check(it Item) error { return b.check(itemSize(it)) }
func (b *Batch) check(n int) error {
	if b.maxEvents < 1 || b.prefix+len(bodySuffix)+n > b.maxBytes {
		return ErrItemTooLarge
	}
	return nil
}

// Fits reports whether it can be added without exceeding either limit.
func (b *Batch) Fits(it Item) bool { return b.fits(itemSize(it)) }
func (b *Batch) fits(n int) bool   { return len(b.items) < b.maxEvents && b.size+b.sep()+n <= b.maxBytes }

// Add appends an item already known to fit.
func (b *Batch) Add(it Item) { b.add(it, itemSize(it)) }
func (b *Batch) add(it Item, n int) {
	b.size += b.sep() + n
	b.items = append(b.items, it)
}

// Items returns the items added so far.
func (b *Batch) Items() []Item { return b.items }

// Len is the number of items.
func (b *Batch) Len() int { return len(b.items) }

// Reset empties the batch.
func (b *Batch) Reset() {
	b.items = nil
	b.size = b.prefix + len(bodySuffix)
}

func (b *Batch) sep() int {
	if len(b.items) > 0 {
		return 1
	}
	return 0
}

const bodySuffix = "]}"

func bodyPrefix(src Source) []byte {
	type wf struct {
		Name       string          `json:"name"`
		Version    int             `json:"version"`
		Definition json.RawMessage `json:"definition,omitempty"`
	}
	// HTML escaping is off so a raw definition keeps its canonical bytes:
	// json.Marshal would rewrite <, > and & inside it as 6-byte \u escapes.
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(struct {
		Repo           string                      `json:"repo"`
		Clone          string                      `json:"clone"`
		Environment    string                      `json:"environment,omitempty"`
		WorkflowChecks []workflowcheck.Observation `json:"workflowChecks,omitempty"`
		ReviewHeads    []reviewhead.Observation    `json:"reviewHeads,omitempty"`
		Workflow       wf                          `json:"workflow"`
	}{src.Repo, src.Clone, src.Environment, src.WorkflowChecks, src.ReviewHeads, wf{src.WorkflowName, src.WorkflowVersion, src.Definition}})
	s := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	return append(append([]byte(`{"source":`), s...), `,"events":[`...)
}

func appendItem(dst []byte, it Item) []byte {
	dst = append(dst, '{')
	if it.Task != "" {
		t, _ := json.Marshal(it.Task)
		dst = append(dst, `"task":`...)
		dst = append(dst, t...)
		dst = append(dst, ',')
	}
	dst = append(dst, `"event":`...)
	dst = append(dst, it.Event...)
	return append(dst, '}')
}

func itemSize(it Item) int {
	n := len(`{"event":}`) + len(it.Event)
	if it.Task != "" {
		task, _ := json.Marshal(it.Task)
		n += len(`"task":,`) + len(task)
	}
	return n
}

func encodeBody(src Source, items []Item) []byte {
	out := bodyPrefix(src)
	for i, it := range items {
		if i > 0 {
			out = append(out, ',')
		}
		out = appendItem(out, it)
	}
	return append(out, bodySuffix...)
}
