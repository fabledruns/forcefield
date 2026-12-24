//go:build darwin

package task

import (
	"golang.org/x/sys/unix"
)

// pcCaseSensitive is _PC_CASE_SENSITIVE (11) from macOS sys/unistd.h.
const pcCaseSensitive = 11

// queryDarwinCaseSensitive queries the filesystem directly via pathconf(_PC_CASE_SENSITIVE).
// Returns (isSensitive, true) on success, or (false, false) on error / unsupported.
func queryDarwinCaseSensitive(path string) (bool, bool) {
	val, err := unix.Pathconf(path, pcCaseSensitive)
	if err != nil || val < 0 {
		return false, false
	}
	return val == 1, true
}
