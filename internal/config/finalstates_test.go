package config

import (
	"reflect"
	"strings"
	"testing"
)

func TestFinalStatesDefault(t *testing.T) {
	c, err := Load("", env(nil))
	if err != nil {
		t.Fatal(err)
	}
	if !c.FinalStates.IsFinal("x", "merged") || !c.FinalStates.IsFinal("x", "done") || c.FinalStates.IsFinal("x", "stopped") {
		t.Fatalf("%+v", c.FinalStates)
	}
}

func TestFinalStatesPerWorkflow(t *testing.T) {
	p := write(t, `{"final_states":{"default":["merged"],"workflows":{"basic":["done"]}}}`)
	c, err := Load(p, env(nil))
	if err != nil {
		t.Fatal(err)
	}
	f := c.FinalStates
	if f.IsFinal("kit-loop", "done") || !f.IsFinal("basic", "done") || f.IsFinal("basic", "merged") || !f.IsFinal("kit-loop", "merged") {
		t.Fatalf("%+v", f)
	}
}

func TestFinalStatesInvalid(t *testing.T) {
	for _, c := range []struct{ body, path string }{
		{`{"final_states":{"default":[]}}`, "final_states.default"},
		{`{"final_states":{"default":["merged",""]}}`, "final_states.default"},
		{`{"final_states":{"default":["secretdup","secretdup"]}}`, "final_states.default"},
		{`{"final_states":{"workflows":{"":["x"]}}}`, "final_states.workflows"},
		{`{"final_states":{"workflows":{"basic":[]}}}`, "final_states.workflows.basic"},
		{`{"final_states":{"bogus":1}}`, "final_states.bogus"},
	} {
		_, err := Load(write(t, c.body), env(nil))
		if err == nil || !strings.Contains(err.Error(), c.path) || strings.Contains(err.Error(), "secretdup") {
			t.Errorf("%s: %v", c.body, err)
		}
	}
}

func TestFinalStatesEnv(t *testing.T) {
	p := write(t, `{"final_states":{"default":["done"]}}`)
	c, err := Load(p, env(map[string]string{"RIGHQ_FINAL_STATES": "merged, closed"}))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(c.FinalStates.Default, []string{"merged", "closed"}) {
		t.Fatalf("%v", c.FinalStates.Default)
	}
	_, err = Load("", env(map[string]string{"RIGHQ_FINAL_STATES": " , "}))
	if err == nil || !strings.Contains(err.Error(), "RIGHQ_FINAL_STATES") {
		t.Fatal(err)
	}
}
