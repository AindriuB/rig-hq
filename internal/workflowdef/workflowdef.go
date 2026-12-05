// Package workflowdef is the declared shape of a rig workflow as a relay
// sends it and rig-hq stores it: an initial state, transition rules and final
// states. One validation rule serves the relay, ingest and the API.
package workflowdef

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"
)

// Wildcard in a transition's From stands for every state.
const Wildcard = "*"

const (
	maxName        = 128
	maxTransitions = 256
	maxFrom        = 64
	maxStates      = 64
	maxFinal       = 64
	// MaxBytes bounds both the raw input of Parse and the encoding.
	MaxBytes = 16384
)

// MaxName is the byte limit on any name, including the workflow's own.
const MaxName = maxName

// Definition is a workflow's declared graph.
type Definition struct {
	Initial     string       `json:"initial"`
	Transitions []Transition `json:"transitions"`
	Final       []string     `json:"final"`
}

// Transition is one rule: any state in From may move to To.
type Transition struct {
	From []string `json:"from"`
	To   string   `json:"to"`
}

func checkName(field, s string, wildcardOK bool) error {
	switch {
	case s == "":
		return fmt.Errorf("%s: is empty", field)
	case len(s) > maxName:
		return fmt.Errorf("%s: is over %d bytes", field, maxName)
	case strings.ContainsRune(s, 0):
		return fmt.Errorf("%s: holds NUL", field)
	case !utf8.ValidString(s):
		return fmt.Errorf("%s: is not valid UTF-8", field)
	case s == Wildcard && !wildcardOK:
		return fmt.Errorf("%s: %q is not allowed here", field, Wildcard)
	}
	return nil
}

// Validate applies the name rule and the bounds. The error names the field.
func (d Definition) Validate() error {
	_, err := d.encode()
	return err
}

// Encode validates d and returns its canonical JSON: equal definitions give
// equal bytes.
func (d Definition) Encode() ([]byte, error) { return d.encode() }

func (d Definition) validateShape() error {
	if err := checkName("initial", d.Initial, false); err != nil {
		return err
	}
	if len(d.Transitions) > maxTransitions {
		return fmt.Errorf("transitions: more than %d", maxTransitions)
	}
	for i, t := range d.Transitions {
		if len(t.From) == 0 {
			return fmt.Errorf("transitions[%d].from: is empty", i)
		}
		if len(t.From) > maxFrom {
			return fmt.Errorf("transitions[%d].from: more than %d elements", i, maxFrom)
		}
		for j, f := range t.From {
			if err := checkName(fmt.Sprintf("transitions[%d].from[%d]", i, j), f, true); err != nil {
				return err
			}
		}
		if err := checkName(fmt.Sprintf("transitions[%d].to", i), t.To, false); err != nil {
			return err
		}
	}
	if len(d.Final) > maxFinal {
		return fmt.Errorf("final: more than %d elements", maxFinal)
	}
	for i, f := range d.Final {
		if err := checkName(fmt.Sprintf("final[%d]", i), f, false); err != nil {
			return err
		}
	}
	if n := len(d.States()); n > maxStates {
		return fmt.Errorf("transitions: %d distinct states, more than %d", n, maxStates)
	}
	return nil
}

func (d Definition) encode() ([]byte, error) {
	if err := d.validateShape(); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(d.canonical()); err != nil {
		return nil, err
	}
	out := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	if len(out) > MaxBytes {
		return nil, fmt.Errorf("size: encoding is %d bytes, more than %d", len(out), MaxBytes)
	}
	return out, nil
}

func sortedSet(in []string) []string {
	out := append([]string{}, in...)
	sort.Strings(out)
	n := 0
	for i, s := range out {
		if i == 0 || s != out[n-1] {
			out[n] = s
			n++
		}
	}
	return out[:n]
}

// canonical sorts and de-duplicates; slices are never nil. It assumes a
// valid definition.
func (d Definition) canonical() Definition {
	c := Definition{Initial: d.Initial, Transitions: make([]Transition, 0, len(d.Transitions)), Final: sortedSet(d.Final)}
	for _, t := range d.Transitions {
		c.Transitions = append(c.Transitions, Transition{From: sortedSet(t.From), To: t.To})
	}
	key := func(t Transition) string { return strings.Join(t.From, "\x00") }
	sort.SliceStable(c.Transitions, func(i, j int) bool {
		a, b := c.Transitions[i], c.Transitions[j]
		if a.To != b.To {
			return a.To < b.To
		}
		return key(a) < key(b)
	})
	n := 0
	for i, t := range c.Transitions {
		if i > 0 && t.To == c.Transitions[n-1].To && key(t) == key(c.Transitions[n-1]) {
			continue
		}
		c.Transitions[n] = t
		n++
	}
	c.Transitions = c.Transitions[:n]
	return c
}

// Parse decodes raw, validates it and returns the canonical form. Unknown
// members are ignored; a wrong JSON type is an error.
func Parse(raw []byte) (Definition, error) {
	if len(raw) > MaxBytes {
		return Definition{}, fmt.Errorf("size: input is %d bytes, more than %d", len(raw), MaxBytes)
	}
	var d Definition
	if err := json.Unmarshal(raw, &d); err != nil {
		return Definition{}, fmt.Errorf("decode: %w", err)
	}
	if _, err := d.encode(); err != nil {
		return Definition{}, err
	}
	return d.canonical(), nil
}

// States returns every declared state, sorted and distinct.
func (d Definition) States() []string {
	var all []string
	if d.Initial != "" {
		all = append(all, d.Initial)
	}
	for _, t := range d.Transitions {
		all = append(all, t.To)
		for _, f := range t.From {
			if f != Wildcard {
				all = append(all, f)
			}
		}
	}
	all = append(all, d.Final...)
	return sortedSet(all)
}

// Edges returns every declared (from, to) pair with Wildcard kept as from,
// distinct and sorted by from then to.
func (d Definition) Edges() [][2]string {
	seen := map[[2]string]bool{}
	out := [][2]string{}
	for _, t := range d.Transitions {
		for _, f := range t.From {
			e := [2]string{f, t.To}
			if !seen[e] {
				seen[e] = true
				out = append(out, e)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i][0] != out[j][0] {
			return out[i][0] < out[j][0]
		}
		return out[i][1] < out[j][1]
	})
	return out
}

// EdgeFrom finds the rule that declares from -> to. An explicit from beats
// the wildcard; without either, it returns (from, false).
func (d Definition) EdgeFrom(from, to string) (string, bool) {
	wild := false
	for _, t := range d.Transitions {
		if t.To != to {
			continue
		}
		for _, f := range t.From {
			if f == from {
				return from, true
			}
			if f == Wildcard {
				wild = true
			}
		}
	}
	if wild {
		return Wildcard, true
	}
	return from, false
}
