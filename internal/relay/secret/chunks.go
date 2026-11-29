package secret

// The macOS keychain adapter stores a value as base64 chunks, each written by
// one "security -i" line. The sizing lives here, without a build tag, so every
// OS tests it.

// maxCommandLine is the longest security -i command line Set will send;
// security -i reads a line buffer of about 4095 bytes and runs the overflow as
// a separate command, so stay well under it.
const maxCommandLine = 2048

// maxChunks bounds a value and every sweep over chunk items.
const maxChunks = 64

// addPrefix and addMid are the fixed text of an add line around the quoted
// account and value; the line ends with a newline.
const (
	addPrefix = "add-generic-password -U -s " + Service + " -a "
	addMid    = " -w "
)

// chunkSuffixMax is the longest "#NN" suffix a chunk item name carries.
const chunkSuffixMax = len("#64")

// worstAccountQuoted is the longest quoted chunk account: every byte of a
// maxAccount-byte name is a quote or backslash and so is doubled.
const worstAccountQuoted = 2*maxAccount + 2 + chunkSuffixMax

// chunkSize is the most base64 characters one chunk holds: what is left of
// maxCommandLine after the fixed text, the worst-case account and the quotes
// around the chunk. Base64 needs no escaping.
const chunkSize = maxCommandLine - len(addPrefix) - worstAccountQuoted - len(addMid) - 2 - 1

// chunkCount is the number of chunks a value of n raw bytes needs.
func chunkCount(n int) int {
	text := (n + 2) / 3 * 4
	return (text + chunkSize - 1) / chunkSize
}
