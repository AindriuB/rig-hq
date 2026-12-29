package projection

import "strings"

// ReservedCounterPrefixes are reserved counter names. Token usage arrives as
// `usage` events; "usage." stays reserved as stored logs may hold such counters.
var ReservedCounterPrefixes = []string{"usage.", "cost."}

// IsReservedCounter reports whether name starts with a reserved prefix.
func IsReservedCounter(name string) bool {
	for _, p := range ReservedCounterPrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}
