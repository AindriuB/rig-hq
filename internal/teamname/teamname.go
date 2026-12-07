// Package teamname validates team names for both the CLI and HTTP packages.
package teamname

import (
	"fmt"
	"regexp"
)

var re = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// Valid checks name against ^[a-z0-9][a-z0-9-]{0,62}$.
func Valid(name string) error {
	if !re.MatchString(name) {
		return fmt.Errorf("invalid team name %q: want lower-case letters, digits and '-', 1-63 characters, not starting with '-'", name)
	}
	return nil
}
