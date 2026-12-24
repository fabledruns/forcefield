//go:build !windows && !darwin

package task

// queryDarwinCaseSensitive is a stub on non-Darwin platforms.
func queryDarwinCaseSensitive(path string) (bool, bool) {
	return false, false
}
