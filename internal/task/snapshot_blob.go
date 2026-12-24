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
	"sort"
	"strings"
	"time"
)

var (
	// ErrSymlinkEscape indicates that a symlink or junction escaped the workspace boundary.
	ErrSymlinkEscape = errors.New("symlink or reparse point escapes workspace")
	// ErrBlobCorrupt indicates that an existing blob file on disk failed SHA-256 verification.
	ErrBlobCorrupt = errors.New("blob verification failed: corrupted bytes or hash mismatch")
	// ErrCaptureResourceLimit indicates that traversal exceeded configured capture bounds.
	ErrCaptureResourceLimit = errors.New("blob capture resource limit exceeded")
)

// CaptureLimits defines bounds for blob capture to prevent disk exhaustion,
// execution timeouts, or memory spikes.
type CaptureLimits struct {
	// MaxFileSizeBytes bounds the maximum individual regular file size permitted for capture.
	// Default: 100 MiB (100 << 20).
	MaxFileSizeBytes int64
	// MaxTotalBytes bounds the maximum aggregate size of regular files captured.
	// Default: 1 GiB (1 << 30).
	MaxTotalBytes int64
	// MaxFiles bounds the maximum number of captured regular files.
	// Default: 50,000 files.
	MaxFiles int
	// MaxDuration bounds the total allowed time for blob capture. Zero means unlimited.
	// Default: 5 minutes.
	MaxDuration time.Duration
}

// DefaultCaptureLimits returns standard default limits.
func DefaultCaptureLimits() CaptureLimits {
	return CaptureLimits{
		MaxFileSizeBytes: 100 << 20, // 100 MiB
		MaxTotalBytes:    1 << 30,   // 1 GiB
		MaxFiles:         50000,
		MaxDuration:      5 * time.Minute,
	}
}

// CaptureHooks provides testing hooks for deterministic concurrency and race condition verification.
type CaptureHooks struct {
	// BeforeOpen is called right before opening relPath for blob capture.
	BeforeOpen func(relPath string, fullPath string)
	// DuringRead is called after opening descriptor and before streaming bytes.
	DuringRead func(relPath string, fullPath string)
}

// CaptureOptions configures a content-addressed blob capture run.
type CaptureOptions struct {
	Limits CaptureLimits
	Hooks  CaptureHooks
	Git    GitBackupOptions
}

// DefaultCaptureOptions returns standard capture options.
func DefaultCaptureOptions() CaptureOptions {
	return CaptureOptions{
		Limits: DefaultCaptureLimits(),
	}
}

// CaptureResult records the outcome and metrics of a blob capture execution.
type CaptureResult struct {
	TotalFiles           int
	TotalBytes           int64
	BlobsWritten         int
	BlobsReused          int
	CorruptBlobsRepaired int
	HasFailures          bool
	FailureReason        string
	DurationMs           int64
}

// openPathBeneath opens path relative to workspaceRoot safely, ensuring that no
// intermediate directory or target component is a symlink or junction escaping the workspace.
func openPathBeneath(workspaceRoot, relPath string) (*os.File, error) {
	return openPathBeneathPlatform(workspaceRoot, relPath)
}

// verifyBlobIntegrity checks whether an existing blob file on disk matches expectedSHA256.
func verifyBlobIntegrity(blobPath string, expectedSHA256 string) bool {
	f, err := os.Open(blobPath)
	if err != nil {
		return false
	}
	defer f.Close()

	hasher := sha256.New()
	buf := make([]byte, 64*1024)
	if _, err := io.CopyBuffer(hasher, f, buf); err != nil {
		return false
	}
	digest := hex.EncodeToString(hasher.Sum(nil))
	return strings.EqualFold(digest, expectedSHA256)
}

// CaptureWorkspaceBlobs streams physical working-tree files into content-addressed blobs
// under .forcefield/tasks/<taskID>/blobs/<sha256>.
//
// Concurrency & Locking Contract:
// CaptureWorkspaceBlobs does not manage or acquire task locks internally.
// The caller (Task Controller or SnapshotManager) MUST hold the exclusive task lock
// (.forcefield/tasks/<taskID>.lock) throughout traversal, blob capture, and snapshot persistence.
//
// Stability Notice:
// Metadata-based checks do NOT guarantee an atomic point-in-time filesystem snapshot.
// Files modified concurrently during reading are detected via post-read descriptor checks,
// marked StateUnstable, and cause the snapshot to fail rollback eligibility.
func CaptureWorkspaceBlobs(ctx context.Context, store *Store, snap *WorkspaceSnapshot, workspaceRoot string, opts CaptureOptions) (*CaptureResult, error) {
	started := time.Now()

	if snap == nil {
		return nil, fmt.Errorf("%w: nil snapshot", ErrSnapshotValidation)
	}
	if store == nil {
		return nil, fmt.Errorf("%w: nil store", ErrSnapshotValidation)
	}
	if !validID(snap.TaskID) {
		return nil, fmt.Errorf("%w: %q", ErrInvalidTaskID, snap.TaskID)
	}
	if !validSnapshotID(snap.ID) {
		return nil, fmt.Errorf("%w: %q", ErrInvalidSnapshotID, snap.ID)
	}
	if strings.TrimSpace(workspaceRoot) == "" {
		return nil, fmt.Errorf("%w: empty workspace root", ErrInvalidWorkspaceRoot)
	}

	rootAbs, err := filepath.Abs(filepath.Clean(workspaceRoot))
	if err != nil {
		return nil, fmt.Errorf("%w: %s (%v)", ErrInvalidWorkspaceRoot, workspaceRoot, err)
	}
	rootInfo, err := os.Stat(rootAbs)
	if err != nil || !rootInfo.IsDir() {
		return nil, fmt.Errorf("%w: %s is not an accessible directory", ErrInvalidWorkspaceRoot, rootAbs)
	}

	// Apply default limits if zero
	if opts.Limits.MaxFileSizeBytes <= 0 {
		opts.Limits.MaxFileSizeBytes = DefaultCaptureLimits().MaxFileSizeBytes
	}
	if opts.Limits.MaxTotalBytes <= 0 {
		opts.Limits.MaxTotalBytes = DefaultCaptureLimits().MaxTotalBytes
	}
	if opts.Limits.MaxFiles <= 0 {
		opts.Limits.MaxFiles = DefaultCaptureLimits().MaxFiles
	}

	blobsDir, err := store.BlobsDir(snap.TaskID)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(blobsDir, 0700); err != nil {
		return nil, fmt.Errorf("ensure blobs directory %s: %w", blobsDir, err)
	}

	// Sort relative paths for deterministic execution order
	paths := make([]string, 0, len(snap.Files))
	for relPath := range snap.Files {
		paths = append(paths, relPath)
	}
	sort.Strings(paths)

	result := &CaptureResult{}
	var (
		totalBytes int64
		totalFiles int
	)

	deadline := time.Time{}
	if opts.Limits.MaxDuration > 0 {
		deadline = started.Add(opts.Limits.MaxDuration)
	}

	// 0. Backup Git Index if repository is present
	if !opts.Git.Skip {
		gitRes, gitErr := BackupGitIndex(ctx, store, snap, rootAbs, opts.Git)
		if gitErr != nil {
			result.HasFailures = true
			if result.FailureReason == "" {
				result.FailureReason = fmt.Sprintf("git index backup failed: %v", gitErr)
			}
		} else if gitRes != nil && gitRes.HasFailures {
			result.HasFailures = true
			if result.FailureReason == "" {
				result.FailureReason = gitRes.FailureReason
			}
		}
	}

	for _, relPath := range paths {
		if ctxErr := ctx.Err(); ctxErr != nil {
			result.HasFailures = true
			result.FailureReason = fmt.Sprintf("capture canceled: %v", ctxErr)
			break
		}
		if !deadline.IsZero() && time.Now().After(deadline) {
			result.HasFailures = true
			result.FailureReason = fmt.Sprintf("capture exceeded maximum duration (%v)", opts.Limits.MaxDuration)
			snap.Manifest.Truncated = true
			snap.Manifest.TruncatedReason = result.FailureReason
			break
		}

		rec := snap.Files[relPath]

		// 1. Symlinks: preserve target strings and metadata only; NEVER follow to capture contents
		if rec.IsSymlink || rec.Mode&os.ModeSymlink != 0 {
			if strings.Contains(rec.Error, "escapes") {
				result.HasFailures = true
				if result.FailureReason == "" {
					result.FailureReason = fmt.Sprintf("external symlink %s escapes workspace", relPath)
				}
			}
			continue
		}

		// 2. Special Files (FIFOs, sockets, device nodes): NEVER open or read
		if rec.State == StateSpecial || !rec.Mode.IsRegular() {
			result.HasFailures = true
			if result.FailureReason == "" {
				result.FailureReason = fmt.Sprintf("special file at %s cannot be captured for rollback", relPath)
			}
			continue
		}

		// 3. Excluded entries (e.g. pruned build trees)
		if rec.State == StateExcluded {
			continue
		}

		// 4. Pre-existing walk failures
		if rec.State == StateUnreadable || rec.State == StateDisappeared || rec.State == StateUnstable {
			result.HasFailures = true
			if result.FailureReason == "" {
				result.FailureReason = fmt.Sprintf("file %s is %s: %s", relPath, rec.State, rec.Error)
			}
			continue
		}

		// 5. Regular file bounds check
		if totalFiles+1 > opts.Limits.MaxFiles {
			result.HasFailures = true
			result.FailureReason = fmt.Sprintf("exceeded maximum file count limit (%d files)", opts.Limits.MaxFiles)
			snap.Manifest.Truncated = true
			snap.Manifest.TruncatedReason = result.FailureReason
			break
		}
		if rec.Size > opts.Limits.MaxFileSizeBytes {
			rec.State = StateExcluded
			rec.Error = fmt.Sprintf("file size %d exceeds max limit %d bytes", rec.Size, opts.Limits.MaxFileSizeBytes)
			result.HasFailures = true
			if result.FailureReason == "" {
				result.FailureReason = fmt.Sprintf("file %s exceeds maximum file size limit", relPath)
			}
			if rec.Flags.IsSensitive {
				snap.Manifest.UnpreservedSensitive = append(snap.Manifest.UnpreservedSensitive, relPath)
			}
			snap.Files[relPath] = rec
			continue
		}
		if totalBytes+rec.Size > opts.Limits.MaxTotalBytes {
			result.HasFailures = true
			result.FailureReason = fmt.Sprintf("exceeded maximum aggregate bytes limit (%d bytes)", opts.Limits.MaxTotalBytes)
			snap.Manifest.Truncated = true
			snap.Manifest.TruncatedReason = result.FailureReason
			break
		}

		// 6. Test Hook: BeforeOpen
		fullPath := filepath.Join(rootAbs, relPath)
		if opts.Hooks.BeforeOpen != nil {
			opts.Hooks.BeforeOpen(relPath, fullPath)
		}

		// 7. Safe File Opening (Component-by-component walk with O_NOFOLLOW / reparse point caging)
		f, openErr := openPathBeneath(rootAbs, relPath)
		if openErr != nil {
			if errors.Is(openErr, os.ErrNotExist) {
				rec.State = StateDisappeared
				rec.Error = "file disappeared before blob capture open"
			} else if errors.Is(openErr, ErrSymlinkEscape) || isSymlinkOpenError(openErr) {
				rec.State = StateUnstable
				rec.Error = fmt.Sprintf("safe open blocked symlink escape: %v", openErr)
			} else {
				rec.State = StateUnreadable
				rec.Error = fmt.Sprintf("safe open failed: %v", openErr)
			}
			result.HasFailures = true
			if result.FailureReason == "" {
				result.FailureReason = rec.Error
			}
			snap.Files[relPath] = rec
			continue
		}

		// 8. Descriptor Pre-Read Verification
		fInfo, fErr := f.Stat()
		if fErr != nil {
			_ = f.Close()
			rec.State = StateUnstable
			rec.Error = fmt.Sprintf("pre-read descriptor fstat failed: %v", fErr)
			result.HasFailures = true
			if result.FailureReason == "" {
				result.FailureReason = rec.Error
			}
			snap.Files[relPath] = rec
			continue
		}
		if !fInfo.Mode().IsRegular() {
			_ = f.Close()
			rec.State = StateUnstable
			rec.Error = fmt.Sprintf("expected regular file, got mode %v", fInfo.Mode())
			result.HasFailures = true
			if result.FailureReason == "" {
				result.FailureReason = rec.Error
			}
			snap.Files[relPath] = rec
			continue
		}
		if fInfo.Size() != rec.Size || !fInfo.ModTime().Equal(rec.ModTime) {
			_ = f.Close()
			rec.State = StateUnstable
			rec.Error = fmt.Sprintf("file modified concurrently before capture (size %d->%d, modtime %v->%v)",
				rec.Size, fInfo.Size(), rec.ModTime, fInfo.ModTime())
			result.HasFailures = true
			if result.FailureReason == "" {
				result.FailureReason = rec.Error
			}
			snap.Files[relPath] = rec
			continue
		}

		// 9. Test Hook: DuringRead
		if opts.Hooks.DuringRead != nil {
			opts.Hooks.DuringRead(relPath, fullPath)
		}

		// 10. Streaming into Temporary Blob File while Hashing
		tempBlobPath := filepath.Join(blobsDir, fmt.Sprintf(".tmp-blob-%s-%d", snap.ID, time.Now().UnixNano()))
		tempFile, createErr := os.OpenFile(tempBlobPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if createErr != nil {
			_ = f.Close()
			rec.State = StateUnreadable
			rec.Error = fmt.Sprintf("create temporary blob failed: %v", createErr)
			result.HasFailures = true
			if result.FailureReason == "" {
				result.FailureReason = rec.Error
			}
			snap.Files[relPath] = rec
			continue
		}

		hasher := sha256.New()
		multiWriter := io.MultiWriter(tempFile, hasher)
		copyBuf := make([]byte, 64*1024)
		copiedBytes, copyErr := io.CopyBuffer(multiWriter, f, copyBuf)

		if copyErr != nil {
			_ = tempFile.Close()
			_ = os.Remove(tempBlobPath)
			_ = f.Close()
			rec.State = StateUnstable
			rec.Error = fmt.Sprintf("streaming read failed: %v", copyErr)
			result.HasFailures = true
			if result.FailureReason == "" {
				result.FailureReason = rec.Error
			}
			snap.Files[relPath] = rec
			continue
		}

		// 11. Post-Read Descriptor Verification
		postInfo, postStatErr := f.Stat()
		_ = f.Close()

		if postStatErr != nil {
			_ = tempFile.Close()
			_ = os.Remove(tempBlobPath)
			rec.State = StateUnstable
			rec.Error = fmt.Sprintf("post-read descriptor fstat failed: %v", postStatErr)
			result.HasFailures = true
			if result.FailureReason == "" {
				result.FailureReason = rec.Error
			}
			snap.Files[relPath] = rec
			continue
		}
		if postInfo.Size() != fInfo.Size() || !postInfo.ModTime().Equal(fInfo.ModTime()) {
			_ = tempFile.Close()
			_ = os.Remove(tempBlobPath)
			rec.State = StateUnstable
			rec.Error = fmt.Sprintf("file modified mid-read (size %d->%d, modtime %v->%v)",
				fInfo.Size(), postInfo.Size(), fInfo.ModTime(), postInfo.ModTime())
			result.HasFailures = true
			if result.FailureReason == "" {
				result.FailureReason = rec.Error
			}
			snap.Files[relPath] = rec
			continue
		}
		if copiedBytes != fInfo.Size() {
			_ = tempFile.Close()
			_ = os.Remove(tempBlobPath)
			rec.State = StateUnstable
			rec.Error = fmt.Sprintf("byte count mismatch (copied %d, expected %d)", copiedBytes, fInfo.Size())
			result.HasFailures = true
			if result.FailureReason == "" {
				result.FailureReason = rec.Error
			}
			snap.Files[relPath] = rec
			continue
		}

		// 12. Sync and Close Temporary Blob
		if syncErr := tempFile.Sync(); syncErr != nil {
			_ = tempFile.Close()
			_ = os.Remove(tempBlobPath)
			rec.State = StateUnreadable
			rec.Error = fmt.Sprintf("fsync temp blob failed: %v", syncErr)
			result.HasFailures = true
			if result.FailureReason == "" {
				result.FailureReason = rec.Error
			}
			snap.Files[relPath] = rec
			continue
		}
		_ = tempFile.Close()

		// 13. Atomic Publication and Content-Addressed Verification
		hexDigest := hex.EncodeToString(hasher.Sum(nil))
		targetBlobPath := filepath.Join(blobsDir, hexDigest)

		if _, statErr := os.Stat(targetBlobPath); statErr == nil {
			// Existing blob already present: verify its hash before reusing
			if verifyBlobIntegrity(targetBlobPath, hexDigest) {
				_ = os.Remove(tempBlobPath)
				result.BlobsReused++
			} else {
				// Corrupt existing blob on disk: atomically overwrite with verified content
				_ = os.Remove(targetBlobPath)
				if renameErr := os.Rename(tempBlobPath, targetBlobPath); renameErr != nil {
					_ = os.Remove(tempBlobPath)
					rec.State = StateUnreadable
					rec.Error = fmt.Sprintf("replace corrupt blob failed: %v", renameErr)
					result.HasFailures = true
					snap.Files[relPath] = rec
					continue
				}
				result.CorruptBlobsRepaired++
			}
		} else {
			// New blob: publish atomically
			if renameErr := os.Rename(tempBlobPath, targetBlobPath); renameErr != nil {
				_ = os.Remove(tempBlobPath)
				rec.State = StateUnreadable
				rec.Error = fmt.Sprintf("publish blob failed: %v", renameErr)
				result.HasFailures = true
				if result.FailureReason == "" {
					result.FailureReason = rec.Error
				}
				snap.Files[relPath] = rec
				continue
			}
			result.BlobsWritten++
		}

		// 14. Update Snapshot Record
		rec.SHA256 = hexDigest
		rec.BlobStorageRel = "blobs/" + hexDigest
		rec.State = StatePreserved
		rec.Error = ""
		snap.Files[relPath] = rec

		totalBytes += copiedBytes
		totalFiles++
	}

	result.TotalBytes = totalBytes
	result.TotalFiles = totalFiles
	result.DurationMs = time.Since(started).Milliseconds()

	// Update Snapshot Manifest
	snap.Manifest.TotalBytes = totalBytes
	snap.Manifest.TotalFiles = totalFiles

	// Final Rollback Eligibility and Status Assessment
	if result.HasFailures || snap.Manifest.Truncated || snap.Scope != ScopeFullWorkspace || len(snap.Manifest.UnpreservedSensitive) > 0 {
		snap.Status = SnapshotPartial
		snap.RollbackEligible = false
		if snap.IneligibleReason == "" {
			snap.IneligibleReason = result.FailureReason
		}
	} else {
		// All files captured cleanly without omissions or instability
		eligible, ineligibleReason := snap.EvaluateRollbackEligibility()
		snap.RollbackEligible = eligible
		snap.IneligibleReason = ineligibleReason
		if !eligible {
			snap.Status = SnapshotPartial
		} else {
			snap.Status = SnapshotComplete
			snap.Consistency = ConsistencyDescriptorValidated
		}
	}

	return result, nil
}
