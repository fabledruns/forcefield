//go:build !windows && !linux

package task

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// queryUnixDeviceAndMountID queries the device number on macOS and other Unix systems.
func queryUnixDeviceAndMountID(path string) (dev uint64, mntID uint64, err error) {
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return 0, 0, fmt.Errorf("stat failed for %s: %w", path, err)
	}
	return uint64(st.Dev), 0, nil
}
