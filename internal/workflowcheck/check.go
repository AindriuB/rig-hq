// Package workflowcheck carries a bounded subset of rig next. Gate messages
// can include local paths, command arguments and claim tokens. Never relay them.
package workflowcheck

import (
	"encoding/json"
	"regexp"
	"strings"
	"time"
)

const TTL = 90 * time.Second
const BatchSize = 50

type Observation struct {
	Task       string    `json:"task"`
	State      string    `json:"state"`
	Action     string    `json:"action"`
	Who        string    `json:"who"`
	ObservedAt time.Time `json:"observedAt"`
	Partial    bool      `json:"partial"`
	Failures   []Failure `json:"failures,omitempty"`
}
type Failure struct {
	To    string `json:"to"`
	Gate  string `json:"gate"`
	Stage string `json:"stage,omitempty"`
}

var stageName = regexp.MustCompile("^[a-zA-Z0-9._-]{1,64}$")
var evalMessage = regexp.MustCompile("^([a-zA-Z0-9._-]{1,64}): (no record at any commit|newest record is at |record at head )")

// The CLI can check a transition without running its commands. A failed
// claim only means this read did not supply the current holder's claim.
func Parse(data []byte, at time.Time) ([]Observation, error) {
	var response struct {
		Items []struct {
			Task, State, Action, Who string
			Transitions              []struct {
				To    string
				OK    *bool
				Gates []struct {
					Gate, Message string
					OK            *bool
				}
			}
		}
	}
	if err := json.Unmarshal(data, &response); err != nil {
		return nil, err
	}
	var out []Observation
tasks:
	for _, item := range response.Items {
		o := Observation{Task: item.Task, State: item.State, Action: item.Action, Who: item.Who, ObservedAt: at, Partial: len(item.Transitions) == 0}
		if strings.TrimSpace(o.Action) == "" {
			o.Action = "Action unspecified"
			o.Partial = true
		}
		for _, tr := range item.Transitions {
			if tr.OK == nil || tr.Gates == nil {
				o.Partial = true
			}
			if tr.OK != nil && *tr.OK {
				continue
			}
			before := len(o.Failures)
			for _, g := range tr.Gates {
				if g.OK == nil {
					o.Partial = true
					continue
				}
				if *g.OK {
					continue
				}
				f := Failure{To: tr.To, Gate: g.Gate}
				switch g.Gate {
				case "history", "workflow":
					continue tasks
				case "evals":
					if g.Message == "the task's branch does not exist" {
						f.Gate = "missingBranch"
					} else if m := evalMessage.FindStringSubmatch(g.Message); m != nil {
						f.Stage = m[1]
					}
				case "shaIs", "shaIsHead":
					switch {
					case g.Message == "the task's branch does not exist":
						f.Gate = "missingBranch"
					case !strings.HasPrefix(g.Message, "sha "):
						f.Gate = "unverifiedRevision"
						o.Partial = true
					}
				case "budget", "counterBelow", "fieldSet", "dependsIn", "noOpenFindings":
				default:
					o.Partial = true
					continue
				}
				if len(o.Failures) < 16 {
					o.Failures = append(o.Failures, f)
				} else {
					o.Partial = true
				}
			}
			if len(o.Failures) == before {
				o.Partial = true
			}
		}
		if o.Valid(at) {
			out = append(out, o)
		}
	}
	return out, nil
}

func label(s string) bool {
	return len(s) <= 128 && strings.TrimSpace(s) != "" && !strings.ContainsAny(s, "\x00\n\r")
}
func (o Observation) Valid(now time.Time) bool {
	if !label(o.Task) || !label(o.State) || !label(o.Action) || o.Action == "unknown-state" || (o.Who != "human" && o.Who != "agent") || len(o.Failures) > 16 || !o.ObservedAt.After(now.Add(-TTL)) || o.ObservedAt.After(now.Add(5*time.Second)) {
		return false
	}
	for _, f := range o.Failures {
		if !label(f.To) || (f.Stage != "" && (f.Gate != "evals" || !stageName.MatchString(f.Stage))) {
			return false
		}
		if _, ok := remedies[f.Gate]; !ok {
			return false
		}
	}
	return true
}

var remedies = map[string][2]string{
	"evals":              {"Required checks have not passed", "Run the required checks on the task branch"},
	"missingBranch":      {"Task branch missing", "Create the task branch before running checks"},
	"noOpenFindings":     {"Open findings prevent this move", "Resolve the findings required by this step"},
	"dependsIn":          {"Dependencies are not ready", "Check the prerequisite tasks"},
	"fieldSet":           {"Required task information missing", "Complete the required task fields"},
	"counterBelow":       {"Retry limit reached", "Review the retry limit before continuing"},
	"budget":             {"Workflow budget exhausted", "Review the budget before retrying"},
	"unverifiedRevision": {"Revision unavailable", "Check the task branch and recorded revision"},
	"shaIs":              {"Revision does not match the recorded step", "Verify the expected revision"},
	"shaIsHead":          {"Branch tip has changed", "Recheck the current branch tip"},
}

type Blocker struct {
	To     string `json:"to"`
	Reason string `json:"reason"`
	Next   string `json:"next"`
}
type Guidance struct {
	State     string    `json:"state"`
	Who       string    `json:"who"`
	Action    string    `json:"action"`
	Partial   bool      `json:"partial"`
	Blockers  []Blocker `json:"blockers"`
	ExpiresAt time.Time `json:"expiresAt"`
}

func (o Observation) Guidance() Guidance {
	g := Guidance{State: o.State, Who: o.Who, Action: o.Action, Partial: o.Partial, ExpiresAt: o.ObservedAt.Add(TTL), Blockers: []Blocker{}}
	for _, f := range o.Failures {
		r := remedies[f.Gate]
		if f.Stage != "" {
			r = [2]string{f.Stage + " has no passing result", "Run " + f.Stage + " on the current revision"}
		}
		g.Blockers = append(g.Blockers, Blocker{f.To, r[0], r[1]})
	}
	return g
}
