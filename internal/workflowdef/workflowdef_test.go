package workflowdef

import (
	"bytes"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
)

func def(initial string, ts ...Transition) Definition {
	return Definition{Initial: initial, Transitions: ts}
}

func tr(to string, from ...string) Transition { return Transition{From: from, To: to} }

func TestValidateRefuses(t *testing.T) {
	many := func(n int) []Transition {
		var ts []Transition
		for i := 0; i < n; i++ {
			ts = append(ts, tr("b", "a"))
		}
		return ts
	}
	var states []Transition
	for i := 0; i < 64; i++ { // 64 to-states + initial = 65 distinct
		states = append(states, tr(fmt.Sprintf("s%d", i), "a"))
	}
	var from []string
	for j := 0; j < 60; j++ {
		from = append(from, fmt.Sprintf("%s%03d", strings.Repeat("x", 125), j))
	}
	wide := []Transition{tr("t1", from...), tr("t2", from...), tr("t3", from...)}
	cases := []struct {
		name  string
		d     Definition
		field string
	}{
		{"empty initial", def(""), "initial"},
		{"star initial", def("*"), "initial"},
		{"star to", def("a", tr("*", "a")), "transitions[0].to"},
		{"long name", def("a", tr("b", "a", strings.Repeat("x", 129))), "transitions[0].from[1]"},
		{"nul", def("a\x00"), "initial"},
		{"empty from", def("a", tr("b")), "transitions[0].from"},
		{"empty name in from", def("a", tr("b", "")), "transitions[0].from[0]"},
		{"257 transitions", def("a", many(257)...), "transitions"},
		{"65 states", def("a", states...), "transitions"},
		{"bad utf8", Definition{Initial: "a", Final: []string{"\xff"}}, "final[0]"},
		{"star final", Definition{Initial: "a", Final: []string{"*"}}, "final[0]"},
		{"size", def("a", wide...), "size"},
	}
	for _, c := range cases {
		err := c.d.Validate()
		if err == nil || !strings.HasPrefix(err.Error(), c.field) {
			t.Errorf("%s: err %v, want field %s", c.name, err, c.field)
		}
	}
}

func TestValidateAccepts(t *testing.T) {
	n := strings.Repeat("y", 128)
	if err := def(n, tr(n, "*")).Validate(); err != nil {
		t.Fatal(err)
	}
	if err := def("a").Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestEncodeCanonical(t *testing.T) {
	a := Definition{Initial: "p", Transitions: []Transition{tr("z", "b", "a", "a"), tr("c", "p"), tr("c", "p")}, Final: []string{"m", "k", "m"}}
	b := Definition{Initial: "p", Transitions: []Transition{tr("c", "p"), tr("z", "a", "b")}, Final: []string{"k", "m"}}
	ea, err := a.Encode()
	if err != nil {
		t.Fatal(err)
	}
	eb, _ := b.Encode()
	if !bytes.Equal(ea, eb) {
		t.Fatalf("%s != %s", ea, eb)
	}
	want := `{"initial":"p","transitions":[{"from":["p"],"to":"c"},{"from":["a","b"],"to":"z"}],"final":["k","m"]}`
	if string(ea) != want {
		t.Fatalf("got %s", ea)
	}
	got, err := Parse(ea)
	if err != nil || !reflect.DeepEqual(got, b.canonical()) {
		t.Fatalf("%v %+v", err, got)
	}
	e, _ := def("<a&b>").Encode()
	if string(e) != `{"initial":"<a&b>","transitions":[],"final":[]}` {
		t.Fatalf("got %s", e)
	}
}

func TestParse(t *testing.T) {
	if _, err := Parse([]byte("5")); err == nil {
		t.Error("number accepted")
	}
	if _, err := Parse([]byte(`{"initial":1}`)); err == nil {
		t.Error("wrong member type accepted")
	}
	pad := append([]byte(`{"initial":"a"}`), bytes.Repeat([]byte(" "), 16385-15)...)
	if len(pad) != 16385 {
		t.Fatal(len(pad))
	}
	if _, err := Parse(pad); err == nil {
		t.Error("16385 bytes accepted")
	}
	d, err := Parse([]byte(`{"initial":"a","gates":[1],"extra":{"x":1}}`))
	if err != nil || d.Initial != "a" {
		t.Fatalf("%v %+v", err, d)
	}
	if _, err := Parse([]byte(`null`)); err == nil {
		t.Error("null accepted")
	}
}

func TestKitLoop(t *testing.T) {
	raw, err := os.ReadFile("testdata/kit-loop.json")
	if err != nil {
		t.Fatal(err)
	}
	d, err := Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(d.States()); n != 12 {
		t.Fatalf("%d states", n)
	}
	for _, c := range []struct {
		from, to, key string
		ok            bool
	}{
		{"planned", "implementing", "planned", true},
		{"verified", "stopped", "*", true},
		{"implementing", "changes", "implementing", true},
		{"merged", "planned", "merged", false},
	} {
		k, ok := d.EdgeFrom(c.from, c.to)
		if k != c.key || ok != c.ok {
			t.Errorf("%s->%s: %q %v", c.from, c.to, k, ok)
		}
	}
	n := 0
	for _, e := range d.Edges() {
		if e == [2]string{"*", "stopped"} {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("wildcard edge %d times", n)
	}
}

func TestEdgeFromExplicitBeatsWildcard(t *testing.T) {
	d := def("a", tr("s", "*"), tr("s", "a"))
	if k, ok := d.EdgeFrom("a", "s"); k != "a" || !ok {
		t.Fatalf("%q %v", k, ok)
	}
	if k, ok := d.EdgeFrom("b", "s"); k != "*" || !ok {
		t.Fatalf("%q %v", k, ok)
	}
}
