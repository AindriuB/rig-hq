// Package reviewhead describes short-lived branch observations, separate
// from the immutable evaluation and review request events.
package reviewhead

import (
	"regexp"
	"strings"
	"time"
)

const TTL = 90 * time.Second
const BatchSize = 100

type Observation struct {
	Task        string    `json:"task"`
	RequestHash string    `json:"requestHash"`
	SHA         string    `json:"sha"` // empty when the local branch is missing
	ObservedAt  time.Time `json:"observedAt"`
}

var hash = regexp.MustCompile("^[0-9a-f]{64}$")
var commit = regexp.MustCompile("^[0-9a-f]{40}([0-9a-f]{24})?$")

func (o Observation) Valid(now time.Time) bool {
	return o.Task != "" && len(o.Task) <= 256 && !strings.ContainsRune(o.Task, 0) &&
		hash.MatchString(o.RequestHash) && (o.SHA == "" || commit.MatchString(o.SHA)) &&
		o.ObservedAt.After(now.Add(-TTL)) && !o.ObservedAt.After(now.Add(5*time.Second))
}
