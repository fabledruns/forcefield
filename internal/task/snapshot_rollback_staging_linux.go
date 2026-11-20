//go:build linux

package task

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

var (
	linuxStatxFunc = func(dirfd int, path string, flags int, mask int, statxBuf *unix.Statx_t) error {
		return unix.Statx(dirfd, path, flags, mask, statxBuf)
	}
	linuxMountinfoReader = func() (io.ReadCloser, error) {
		return os.Open("/proc/self/mountinfo")
	}
)

// queryUnixDeviceAndMountID queries the device number and mount ID on Linux.
//
// Invariants:
// 1. Never relies on st_dev alone to establish safe same-mount identity.
// 2. Uses statx(2) with STATX_MNT_ID when supported (Linux >= 5.8).
// 3. Falls back to /proc/self/mountinfo resolution when statx is unavailable or returns 0.
// 4. Fails closed with ErrCrossDeviceStaging if mount identity cannot be determined.
func queryUnixDeviceAndMountID(path string) (dev uint64, mntID uint64, err error) {
	// Try statx first with STATX_BASIC_STATS | STATX_MNT_ID (0x1000)
	var stx unix.Statx_t
	statxErr := linuxStatxFunc(unix.AT_FDCWD, path, unix.AT_SYMLINK_NOFOLLOW, unix.STATX_BASIC_STATS|0x1000, &stx)
	if statxErr == nil && (stx.Mask&0x1000 != 0) && stx.Mnt_id != 0 {
		dev = unix.Mkdev(stx.Dev_major, stx.Dev_minor)
		mntID = stx.Mnt_id
		return dev, mntID, nil
	}

	// statx failed or STATX_MNT_ID unsupported: stat path for device ID
	var st unix.Stat_t
	if statErr := unix.Lstat(path, &st); statErr != nil {
		return 0, 0, fmt.Errorf("stat failed for %s: %w", path, statErr)
	}
	dev = uint64(st.Dev)

	// Fallback to /proc/self/mountinfo resolution
	rc, miErr := linuxMountinfoReader()
	if miErr != nil {
		return 0, 0, fmt.Errorf("%w: mount ID unavailable for %s (statx unsupported and mountinfo unreadable: %v)",
			ErrCrossDeviceStaging, path, miErr)
	}
	defer rc.Close()

	mntID, parseErr := parseMountInfoForPath(rc, path, dev)
	if parseErr != nil {
		return 0, 0, fmt.Errorf("%w: cannot resolve mount ID for %s: %v", ErrCrossDeviceStaging, path, parseErr)
	}
	if mntID == 0 {
		return 0, 0, fmt.Errorf("%w: failed to resolve mount ID for %s (got 0)", ErrCrossDeviceStaging, path)
	}

	return dev, mntID, nil
}

// parseMountInfoForPath parses /proc/self/mountinfo to find the mount ID for targetPath on targetDev.
//
// Invariants:
// 1. Selects the mount point that is a valid prefix of canonical path with the longest match (innermost mount).
// 2. Resolves tie-breaks in favor of later mount entries (overmount / shadow semantics).
// 3. Verifies that the resolved innermost mount matches targetDev.
// 4. Unescapes octal sequences (e.g. \040 for spaces) in mount paths.
func parseMountInfoForPath(r io.Reader, targetPath string, targetDev uint64) (uint64, error) {
	canonicalPath := targetPath
	if abs, err := filepath.Abs(targetPath); err == nil {
		canonicalPath = filepath.Clean(abs)
	}
	if eval, err := filepath.EvalSymlinks(canonicalPath); err == nil {
		canonicalPath = filepath.Clean(eval)
	}

	scanner := bufio.NewScanner(r)
	var bestMntID uint64
	var bestDev uint64
	var bestLen int
	var found bool

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}

		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}

		// Field 0: mount ID
		mntID, err := strconv.ParseUint(fields[0], 10, 64)
		if err != nil || mntID == 0 {
			continue
		}

		// Field 2: major:minor
		majorMinor := strings.Split(fields[2], ":")
		if len(majorMinor) != 2 {
			continue
		}
		major, err1 := strconv.ParseUint(majorMinor[0], 10, 32)
		minor, err2 := strconv.ParseUint(majorMinor[1], 10, 32)
		if err1 != nil || err2 != nil {
			continue
		}
		dev := unix.Mkdev(uint32(major), uint32(minor))

		// Field 4: mount point
		mountPoint := filepath.Clean(unescapeMountPoint(fields[4]))

		if isPathUnderMount(canonicalPath, mountPoint) {
			mpLen := len(mountPoint)
			// Select the longest mount prefix. If identical, later entry takes precedence (shadow mount).
			if !found || mpLen >= bestLen {
				bestMntID = mntID
				bestDev = dev
				bestLen = mpLen
				found = true
			}
		}
	}

	if err := scanner.Err(); err != nil {
		return 0, fmt.Errorf("reading mountinfo: %w", err)
	}

	if !found {
		return 0, fmt.Errorf("no matching mount point found for path %s (target dev %d)", canonicalPath, targetDev)
	}

	if targetDev != 0 && bestDev != targetDev {
		return 0, fmt.Errorf("mount %d at path %s has device %d, expected %d", bestMntID, canonicalPath, bestDev, targetDev)
	}

	return bestMntID, nil
}

// unescapeMountPoint unescapes octal sequences (e.g. \040 for spaces) used by the Linux kernel in mountinfo.
func unescapeMountPoint(s string) string {
	if !strings.Contains(s, "\\") {
		return s
	}
	var buf strings.Builder
	buf.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) &&
			s[i+1] >= '0' && s[i+1] <= '7' &&
			s[i+2] >= '0' && s[i+2] <= '7' &&
			s[i+3] >= '0' && s[i+3] <= '7' {
			val := (s[i+1]-'0')<<6 | (s[i+2]-'0')<<3 | (s[i+3] - '0')
			buf.WriteByte(val)
			i += 3
		} else {
			buf.WriteByte(s[i])
		}
	}
	return buf.String()
}

// isPathUnderMount checks whether path resides under mountPoint.
func isPathUnderMount(path, mountPoint string) bool {
	if mountPoint == "/" {
		return true
	}
	if path == mountPoint {
		return true
	}
	if strings.HasPrefix(path, mountPoint+"/") {
		return true
	}
	return false
}
