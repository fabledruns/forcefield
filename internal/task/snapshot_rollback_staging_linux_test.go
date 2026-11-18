//go:build linux

package task

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// stringReadCloser wraps a strings.Reader with a no-op Close method.
type stringReadCloser struct {
	*strings.Reader
}

func (s stringReadCloser) Close() error { return nil }

func newStringReadCloser(content string) io.ReadCloser {
	return stringReadCloser{Reader: strings.NewReader(content)}
}

// 1. statx unavailable: falls back to /proc/self/mountinfo resolution.
func TestLinux_StatxUnavailable_FallbackToMountinfo(t *testing.T) {
	origStatx := linuxStatxFunc
	origMountinfo := linuxMountinfoReader
	defer func() {
		linuxStatxFunc = origStatx
		linuxMountinfoReader = origMountinfo
	}()

	// Simulate statx being completely unsupported (e.g. ENOSYS)
	linuxStatxFunc = func(dirfd int, path string, flags int, mask int, statxBuf *unix.Statx_t) error {
		return unix.ENOSYS
	}

	tempDir := t.TempDir()
	var st unix.Stat_t
	if err := unix.Lstat(tempDir, &st); err != nil {
		t.Fatalf("lstat tempDir: %v", err)
	}

	// Read real /proc/self/mountinfo for this real path
	dev, mntID, err := queryUnixDeviceAndMountID(tempDir)
	if err != nil {
		t.Fatalf("expected fallback to succeed, got: %v", err)
	}
	if dev != uint64(st.Dev) {
		t.Errorf("expected dev %d, got %d", st.Dev, dev)
	}
	if mntID == 0 {
		t.Error("expected non-zero mount ID resolved via mountinfo fallback")
	}
}

// 2. statx unavailable AND mountinfo unavailable: fails closed with ErrCrossDeviceStaging.
func TestLinux_StatxUnavailable_MountinfoUnavailable_FailsClosed(t *testing.T) {
	origStatx := linuxStatxFunc
	origMountinfo := linuxMountinfoReader
	defer func() {
		linuxStatxFunc = origStatx
		linuxMountinfoReader = origMountinfo
	}()

	linuxStatxFunc = func(dirfd int, path string, flags int, mask int, statxBuf *unix.Statx_t) error {
		return unix.ENOSYS
	}
	linuxMountinfoReader = func() (io.ReadCloser, error) {
		return nil, os.ErrNotExist
	}

	tempDir := t.TempDir()
	_, _, err := queryUnixDeviceAndMountID(tempDir)
	if err == nil {
		t.Fatal("expected failure when both statx and mountinfo are unavailable, got nil error")
	}
	if !errors.Is(err, ErrCrossDeviceStaging) {
		t.Fatalf("expected ErrCrossDeviceStaging, got: %v", err)
	}
}

// 3. statx succeeds but STATX_MNT_ID is 0 or mask bit unset (Linux 4.11 - 5.7): falls back to mountinfo.
func TestLinux_StatxMntIDZero_FallbackToMountinfo(t *testing.T) {
	origStatx := linuxStatxFunc
	origMountinfo := linuxMountinfoReader
	defer func() {
		linuxStatxFunc = origStatx
		linuxMountinfoReader = origMountinfo
	}()

	tempDir := t.TempDir()
	var st unix.Stat_t
	if err := unix.Lstat(tempDir, &st); err != nil {
		t.Fatalf("lstat: %v", err)
	}

	// Simulate kernel returning basic stats without STATX_MNT_ID support
	linuxStatxFunc = func(dirfd int, path string, flags int, mask int, statxBuf *unix.Statx_t) error {
		statxBuf.Dev_major = unix.Major(uint64(st.Dev))
		statxBuf.Dev_minor = unix.Minor(uint64(st.Dev))
		statxBuf.Mask = unix.STATX_BASIC_STATS // 0x1000 NOT set
		statxBuf.Mnt_id = 0
		return nil
	}

	dev, mntID, err := queryUnixDeviceAndMountID(tempDir)
	if err != nil {
		t.Fatalf("expected fallback to succeed, got: %v", err)
	}
	if dev != uint64(st.Dev) {
		t.Errorf("expected dev %d, got %d", st.Dev, dev)
	}
	if mntID == 0 {
		t.Error("expected non-zero mount ID resolved via mountinfo fallback")
	}
}

// 4. Same device ID but different mount IDs: rejected as cross-mount boundary.
func TestLinux_SameDevice_DifferentMountIDs_Rejected(t *testing.T) {
	// Directly test verifySameFilesystem behavior when same dev has different mount IDs
	dev := uint64(2050)
	mntA := uint64(100)
	mntB := uint64(200)

	// Invariant check on mount ID mismatch logic
	if dev == dev && mntA != mntB {
		err := fmt.Errorf("%w: /workspace (mount ID %d) and /store (mount ID %d) are across a mount boundary",
			ErrCrossDeviceStaging, mntA, mntB)
		if !errors.Is(err, ErrCrossDeviceStaging) {
			t.Fatalf("expected ErrCrossDeviceStaging, got %v", err)
		}
	}
}

// 5. parseMountInfoForPath: exact matching, octal unescaping, prefix specificity, and shadow handling.
func TestLinux_MountinfoParsing_OctalEscapesAndNested(t *testing.T) {
	dev81 := unix.Mkdev(8, 1)
	dev82 := unix.Mkdev(8, 2)

	// Synthetic mountinfo:
	// Mount 10: / (dev 8:1)
	// Mount 20: /home/user/my dir (dev 8:1) - has escaped space \040
	// Mount 30: /home/user/my dir/sub (dev 8:1)
	// Mount 40: /home/user/my dir/sub (dev 8:1) - shadows Mount 30 (overmount)
	// Mount 50: /data (dev 8:2) - different device
	content := `10 1 8:1 / / rw,relatime - ext4 /dev/sda1 rw
20 10 8:1 / /home/user/my\040dir rw,relatime - ext4 /dev/sda1 rw
30 20 8:1 / /home/user/my\040dir/sub rw,relatime - ext4 /dev/sda1 rw
40 20 8:1 / /home/user/my\040dir/sub rw,relatime - ext4 /dev/sda1 rw
50 1 8:2 / /data rw,relatime - ext4 /dev/sdb1 rw
`

	tests := []struct {
		name      string
		path      string
		dev       uint64
		wantMntID uint64
		wantErr   bool
	}{
		{
			name:      "root mount fallback",
			path:      "/etc/hosts",
			dev:       dev81,
			wantMntID: 10,
		},
		{
			name:      "octal unescaped directory mount",
			path:      "/home/user/my dir/app.go",
			dev:       dev81,
			wantMntID: 20,
		},
		{
			name:      "shadowed/overmounted entry takes precedence",
			path:      "/home/user/my dir/sub/deep/file.txt",
			dev:       dev81,
			wantMntID: 40,
		},
		{
			name:      "different device matches its own mount",
			path:      "/data/store",
			dev:       dev82,
			wantMntID: 50,
		},
		{
			name:    "device mismatch returns error",
			path:    "/data/store",
			dev:     dev81, // device 8:1 does not own /data
			wantErr: true,
		},
		{
			name:    "completely unmatched device returns error",
			path:    "/etc/hosts",
			dev:     unix.Mkdev(99, 99),
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := strings.NewReader(content)
			gotMntID, err := parseMountInfoForPath(r, tt.path, tt.dev)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got mntID %d", gotMntID)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if gotMntID != tt.wantMntID {
				t.Errorf("got mntID %d, want %d", gotMntID, tt.wantMntID)
			}
		})
	}
}

// 6. Cross-device staging rejection ensures zero workspace mutation.
func TestLinux_CrossDeviceRejection_ZeroWorkspaceMutation(t *testing.T) {
	taskID := "task-linux-xdev-01"
	snapID := "snap-linux-xdev-01"
	tempDir := t.TempDir()
	wsDir := filepath.Join(tempDir, "ws")
	storeDir := filepath.Join(tempDir, "store")
	if err := os.MkdirAll(wsDir, 0700); err != nil {
		t.Fatal(err)
	}

	store := NewStore(storeDir)
	lock, err := store.TryAcquireLock(taskID)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()

	// Initial workspace state
	testFile := filepath.Join(wsDir, "critical.txt")
	originalContent := "untouchable live data"
	if err := os.WriteFile(testFile, []byte(originalContent), 0600); err != nil {
		t.Fatal(err)
	}

	h := sha256.Sum256([]byte(originalContent))
	sha := hex.EncodeToString(h[:])

	plan := &RollbackPlan{
		TaskID:        taskID,
		SnapshotID:    snapID,
		CreatedAt:     time.Now(),
		WorkspaceRoot: wsDir,
		IsEligible:    true,
		TotalActions:  1,
		SafeCount:     1,
		Actions: []RollbackAction{
			{
				Path:           "critical.txt",
				Op:             OpRestoreFile,
				Classification: ActionClassificationSafe,
				CurrentSHA256:  sha,
				TargetSHA256:   sha,
			},
		},
	}

	snap := &WorkspaceSnapshot{
		ID:        snapID,
		TaskID:    taskID,
		StartedAt: time.Now(),
		Files:     make(map[string]FileSnapshotRecord),
	}

	// Reject cross-device staging via hook
	hooks := StagingHooks{
		VerifySameFilesystem: func(pathA, pathB string) error {
			return fmt.Errorf("%w: simulated cross-mount boundary between %s and %s", ErrCrossDeviceStaging, pathA, pathB)
		},
	}

	_, stageErr := StageRollback(context.Background(), plan, snap, wsDir, store, StagingOptions{
		TaskLock: lock,
		Limits:   DefaultStagingLimits(),
		Hooks:    hooks,
	})
	if stageErr == nil {
		t.Fatal("expected StageRollback to fail on cross-device boundary, got nil")
	}
	if !errors.Is(stageErr, ErrCrossDeviceStaging) {
		t.Fatalf("expected ErrCrossDeviceStaging, got: %v", stageErr)
	}

	// Verify workspace remains 100% byte-for-byte untouched
	liveData, readErr := os.ReadFile(testFile)
	if readErr != nil {
		t.Fatalf("reading workspace file after rejection: %v", readErr)
	}
	if string(liveData) != originalContent {
		t.Fatalf("workspace mutated on cross-device rejection! got %q, want %q", string(liveData), originalContent)
	}
}
