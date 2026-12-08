// Package address parses notice addresses: team/<team> or topic/<name>.
package address

import (
	"fmt"
	"strings"

	"github.com/AindriuB/rig-hq/internal/teamname"
	"github.com/AindriuB/rig-hq/internal/topicname"
)

// Kind says what an address names.
type Kind string

const (
	KindTeam  Kind = "team"
	KindTopic Kind = "topic"
)

// Parse splits s into its kind and validated name.
func Parse(s string) (Kind, string, error) {
	if name, ok := strings.CutPrefix(s, "team/"); ok {
		if teamname.Valid(name) == nil {
			return KindTeam, name, nil
		}
	} else if name, ok := strings.CutPrefix(s, "topic/"); ok {
		if topicname.Valid(name) == nil {
			return KindTopic, name, nil
		}
	}
	return "", "", fmt.Errorf("invalid address %q: want team/<team> or topic/<name>", s)
}

// Team returns the address of a team.
func Team(name string) string { return "team/" + name }

// Topic returns the address of a topic.
func Topic(name string) string { return "topic/" + name }
