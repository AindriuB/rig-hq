package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
)

// DefaultFinalStates are the final states of a workflow with no entry of its own.
var DefaultFinalStates = []string{"merged", "done"}

// FinalStates says which task states mean "finished". Default applies to every
// workflow without an entry in Workflows; an entry replaces Default for that
// workflow. The zero value behaves as DefaultFinalStates.
type FinalStates struct {
	Default   []string            `json:"default"`
	Workflows map[string][]string `json:"workflows"`
}

// IsFinal reports whether state is final for the named workflow.
func (f FinalStates) IsFinal(workflow, state string) bool {
	if l, ok := f.Workflows[workflow]; ok {
		return slices.Contains(l, state)
	}
	if f.Default == nil {
		return slices.Contains(DefaultFinalStates, state)
	}
	return slices.Contains(f.Default, state)
}

// UnmarshalJSON rejects unknown keys and bad lists with errors that name the
// key path and never the value.
func (f *FinalStates) UnmarshalJSON(b []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return errors.New("final_states: must be an object")
	}
	var out FinalStates
	for k, v := range raw {
		switch k {
		case "default":
			l, err := finalList(v, "final_states.default")
			if err != nil {
				return err
			}
			out.Default = l
		case "workflows":
			var ws map[string]json.RawMessage
			if err := json.Unmarshal(v, &ws); err != nil {
				return errors.New("final_states.workflows: must be an object")
			}
			out.Workflows = map[string][]string{}
			for name, wv := range ws {
				if name == "" {
					return errors.New("final_states.workflows: workflow name must not be empty")
				}
				l, err := finalList(wv, "final_states.workflows."+name)
				if err != nil {
					return err
				}
				out.Workflows[name] = l
			}
		default:
			return fmt.Errorf("final_states.%s: unknown key", k)
		}
	}
	*f = out
	return nil
}

func finalList(raw json.RawMessage, path string) ([]string, error) {
	var l []string
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(&l); err != nil {
		return nil, fmt.Errorf("%s: must be a list of strings", path)
	}
	if err := checkFinalList(l, path); err != nil {
		return nil, err
	}
	return l, nil
}

func checkFinalList(l []string, path string) error {
	if len(l) == 0 {
		return fmt.Errorf("%s: at least one state required", path)
	}
	seen := map[string]bool{}
	for _, s := range l {
		if s == "" {
			return fmt.Errorf("%s: state must not be empty", path)
		}
		if seen[s] {
			return fmt.Errorf("%s: duplicate state", path)
		}
		seen[s] = true
	}
	return nil
}
