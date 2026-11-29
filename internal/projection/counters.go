package projection

import "strings"

// ReservedCounterPrefixes name the counters of the usage contract: rig records
// usage as usage.<source>.<metric> and money as cost.<currency>.<source>.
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
