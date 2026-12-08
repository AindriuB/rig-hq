// Package topicname validates topic names for the store, HTTP and CLI packages.
package topicname

import (
	"fmt"
	"strings"

	"github.com/AindriuB/rig-hq/internal/teamname"
)

const (
	maxLen      = 200
	maxSegments = 4
)

// Valid checks that name is one to four teamname-valid segments joined by '/',
// at most 200 bytes long.
func Valid(name string) error {
	segs := strings.Split(name, "/")
	if len(name) > maxLen || len(segs) > maxSegments {
		return fmt.Errorf("invalid topic name %q: want 1-%d segments, at most %d bytes", name, maxSegments, maxLen)
	}
	for _, s := range segs {
		if err := teamname.Valid(s); err != nil {
			return fmt.Errorf("invalid topic name %q: segment %q is not a valid name", name, s)
		}
	}
	return nil
}
