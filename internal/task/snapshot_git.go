package task

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

var (
	// ErrGitNotRepo indicates that the target directory is not a Git repository.
	ErrGitNotRepo = errors.New("not a git repository")
	// ErrGitUnsupportedLayout indicates an unsupported or unsafe Git layout (e.g. external gitdir).
	ErrGitUnsupportedLayout = errors.New("unsupported git repository layout")
	// ErrIndexLocked indicates that .git/index.lock is held by an active operation.
	ErrIndexLocked = errors.New("git index is locked")
	// ErrIndexCorrupt indicates that the index file fails format or checksum validation.
	ErrIndexCorrupt = errors.New("git index is corrupt")
	// ErrIndexPreconditionFailed indicates that the live index changed unexpectedly before restoration.
	ErrIndexPreconditionFailed = errors.New("git index precondition failed")
	// ErrIndexBackupMissing indicates that the snapshot record does not have a valid index backup blob.
	ErrIndexBackupMissing = errors.New("git index backup missing")
)

// GitRepoLocation captures the verified repository and index paths.
type GitRepoLocation struct {
	WorkspaceRoot     string
	GitDir            string
	IndexPath         string
	IsGitRepo         bool
	IsLinkedWorktree  bool
	UnsupportedReason string
}

// GitIndexInfo captures the parsed metadata and compatibility flags of a raw Git index.
type GitIndexInfo struct {
	Version           uint32
	EntryCount        uint32
	HasConflicts      bool
	HasIntentToAdd    bool
	HasSubmodules     bool
	HasSparseCheckout bool
	IsSplitIndex      bool
	Extensions        []string
}

// GitBackupHooks provides testing hooks for simulating race conditions during index backup.
type GitBackupHooks struct {
	BeforeReadIndex func(indexPath string)
}

// GitBackupOptions configures index backup execution.
type GitBackupOptions struct {
	Skip  bool
	Hooks GitBackupHooks
}

// GitBackupResult reports the outcome of a Git index backup.
type GitBackupResult struct {
	IndexSHA256     string
	BlobStorageRel  string
	Bytes           int64
	IsReused        bool
	HasFailures     bool
	FailureReason   string
}

// RestoreIndexHooks provides testing interception points for index restoration transactions.
type RestoreIndexHooks struct {
	BeforeLockAcquired func(indexPath, lockPath string)
	AfterLockAcquired  func(indexPath, lockPath string)
	BeforeReplacement  func(indexPath, lockPath string)
}

// RestoreIndexOptions configures guarded Git index restoration.
type RestoreIndexOptions struct {
	TaskLock       *TaskLock
	ExpectedSHA256 string
	Hooks          RestoreIndexHooks
}

// RestoreResult records metrics of a successful index restoration.
type RestoreResult struct {
	IndexSHA256   string
	BytesRestored int64
	DurationMs    int64
}

// DiscoverGitRepo identifies and validates the Git repository layout for workspaceRoot.
// It supports normal repositories with a .git directory and repositories where .git is a file
// pointing to a gitdir strictly confined within the workspace boundary.
// It conservatively rejects external gitdirs, symlinks escaping the workspace, and linked worktrees.
func DiscoverGitRepo(workspaceRoot string) (*GitRepoLocation, error) {
	if strings.TrimSpace(workspaceRoot) == "" {
		return nil, fmt.Errorf("%w: empty workspace root", ErrInvalidWorkspaceRoot)
	}

	rootAbs, err := filepath.Abs(filepath.Clean(workspaceRoot))
	if err != nil {
		return nil, fmt.Errorf("canonicalize workspace root: %w", err)
	}
	wsResolved, err := filepath.EvalSymlinks(rootAbs)
	if err != nil {
		wsResolved = rootAbs
	}

	gitEntryPath := filepath.Join(wsResolved, ".git")
	fi, err := os.Lstat(gitEntryPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &GitRepoLocation{
				WorkspaceRoot: wsResolved,
				IsGitRepo:     false,
			}, nil
		}
		return nil, fmt.Errorf("inspect .git: %w", err)
	}

	// Reject symlinked .git if it resolves outside workspace or cannot be verified
	if fi.Mode()&os.ModeSymlink != 0 {
		target, err := filepath.EvalSymlinks(gitEntryPath)
		if err != nil {
			return &GitRepoLocation{
				WorkspaceRoot:     wsResolved,
				IsGitRepo:         true,
				UnsupportedReason: fmt.Sprintf(".git symlink cannot be resolved: %v", err),
			}, ErrGitUnsupportedLayout
		}
		rel, err := filepath.Rel(wsResolved, target)
		if err != nil || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
			return &GitRepoLocation{
				WorkspaceRoot:     wsResolved,
				IsGitRepo:         true,
				UnsupportedReason: fmt.Sprintf(".git symlink %s targets outside workspace %s", target, wsResolved),
			}, ErrGitUnsupportedLayout
		}
	}

	var gitDir string

	if fi.IsDir() {
		// Normal .git directory
		gitDir = gitEntryPath
	} else if fi.Mode().IsRegular() {
		// .git file (e.g. submodule or worktree indirection)
		if fi.Size() > 4096 {
			return &GitRepoLocation{
				WorkspaceRoot:     wsResolved,
				IsGitRepo:         true,
				UnsupportedReason: fmt.Sprintf(".git file size %d exceeds 4KB limit", fi.Size()),
			}, ErrGitUnsupportedLayout
		}

		data, readErr := os.ReadFile(gitEntryPath)
		if readErr != nil {
			return nil, fmt.Errorf("read .git file: %w", readErr)
		}

		line := strings.TrimSpace(string(data))
		if !strings.HasPrefix(line, "gitdir:") {
			return &GitRepoLocation{
				WorkspaceRoot:     wsResolved,
				IsGitRepo:         true,
				UnsupportedReason: "invalid .git file format (missing 'gitdir:' prefix)",
			}, ErrGitUnsupportedLayout
		}

		target := strings.TrimSpace(strings.TrimPrefix(line, "gitdir:"))
		if target == "" {
			return &GitRepoLocation{
				WorkspaceRoot:     wsResolved,
				IsGitRepo:         true,
				UnsupportedReason: "empty gitdir path in .git file",
			}, ErrGitUnsupportedLayout
		}

		var targetAbs string
		if filepath.IsAbs(target) {
			targetAbs = filepath.Clean(target)
		} else {
			targetAbs = filepath.Clean(filepath.Join(wsResolved, target))
		}

		targetResolved, err := filepath.EvalSymlinks(targetAbs)
		if err != nil {
			return &GitRepoLocation{
				WorkspaceRoot:     wsResolved,
				IsGitRepo:         true,
				UnsupportedReason: fmt.Sprintf("cannot resolve gitdir %s: %v", targetAbs, err),
			}, ErrGitUnsupportedLayout
		}

		// Boundary check: gitdir MUST be inside wsResolved
		rel, err := filepath.Rel(wsResolved, targetResolved)
		if err != nil || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
			return &GitRepoLocation{
				WorkspaceRoot:     wsResolved,
				IsGitRepo:         true,
				IsLinkedWorktree:  true,
				UnsupportedReason: fmt.Sprintf("linked worktree gitdir %s escapes workspace %s", targetResolved, wsResolved),
			}, ErrGitUnsupportedLayout
		}

		dirInfo, statErr := os.Stat(targetResolved)
		if statErr != nil || !dirInfo.IsDir() {
			return &GitRepoLocation{
				WorkspaceRoot:     wsResolved,
				IsGitRepo:         true,
				UnsupportedReason: fmt.Sprintf("resolved gitdir %s is not an accessible directory", targetResolved),
			}, ErrGitUnsupportedLayout
		}

		gitDir = targetResolved
	} else {
		return &GitRepoLocation{
			WorkspaceRoot:     wsResolved,
			IsGitRepo:         true,
			UnsupportedReason: fmt.Sprintf(".git entry has unsupported mode %v", fi.Mode()),
		}, ErrGitUnsupportedLayout
	}

	// Verify commondir indirection (common in linked worktrees)
	commonDirPath := filepath.Join(gitDir, "commondir")
	if cdata, cerr := os.ReadFile(commonDirPath); cerr == nil {
		cTarget := strings.TrimSpace(string(cdata))
		if cTarget != "" {
			var cAbs string
			if filepath.IsAbs(cTarget) {
				cAbs = filepath.Clean(cTarget)
			} else {
				cAbs = filepath.Clean(filepath.Join(gitDir, cTarget))
			}
			cResolved, err := filepath.EvalSymlinks(cAbs)
			if err != nil {
				cResolved = cAbs
			}
			cRel, err := filepath.Rel(wsResolved, cResolved)
			if err != nil || strings.HasPrefix(cRel, "..") || filepath.IsAbs(cRel) {
				return &GitRepoLocation{
					WorkspaceRoot:     wsResolved,
					GitDir:            gitDir,
					IsGitRepo:         true,
					IsLinkedWorktree:  true,
					UnsupportedReason: fmt.Sprintf("linked worktree commondir %s escapes workspace %s", cResolved, wsResolved),
				}, ErrGitUnsupportedLayout
			}
		}
	}

	indexPath := filepath.Join(gitDir, "index")
	if iInfo, err := os.Lstat(indexPath); err == nil {
		if iInfo.Mode()&os.ModeSymlink != 0 {
			return &GitRepoLocation{
				WorkspaceRoot:     wsResolved,
				GitDir:            gitDir,
				IndexPath:         indexPath,
				IsGitRepo:         true,
				UnsupportedReason: "git index is a symlink",
			}, ErrGitUnsupportedLayout
		}
		if !iInfo.Mode().IsRegular() {
			return &GitRepoLocation{
				WorkspaceRoot:     wsResolved,
				GitDir:            gitDir,
				IndexPath:         indexPath,
				IsGitRepo:         true,
				UnsupportedReason: fmt.Sprintf("git index is non-regular (mode %v)", iInfo.Mode()),
			}, ErrGitUnsupportedLayout
		}
	}

	return &GitRepoLocation{
		WorkspaceRoot: wsResolved,
		GitDir:        gitDir,
		IndexPath:     indexPath,
		IsGitRepo:     true,
	}, nil
}

// parseGitIndex parses raw Git index binary bytes (versions 2, 3, and 4) in pure Go.
func parseGitIndex(data []byte) (*GitIndexInfo, error) {
	// Minimum index size: 12-byte header + 20-byte SHA-1 checksum = 32 bytes
	if len(data) < 32 {
		return nil, fmt.Errorf("%w: index size %d too small for header and checksum", ErrIndexCorrupt, len(data))
	}

	// 1. Signature check: "DIRC" (Directory Cache)
	if string(data[0:4]) != "DIRC" {
		return nil, fmt.Errorf("%w: invalid header signature %q (expected 'DIRC')", ErrIndexCorrupt, string(data[0:4]))
	}

	// 2. Version check
	ver := binary.BigEndian.Uint32(data[4:8])
	if ver < 2 || ver > 4 {
		return nil, fmt.Errorf("%w: unsupported index version %d", ErrIndexCorrupt, ver)
	}

	// 3. Checksum verification
	// Try standard 20-byte SHA-1 checksum first
	checksumValid := false
	if len(data) >= 32 {
		sha1Sum := sha1.Sum(data[:len(data)-20])
		if bytes.Equal(sha1Sum[:], data[len(data)-20:]) {
			checksumValid = true
		}
	}
	// Try 32-byte SHA-256 checksum if SHA-1 did not match
	if !checksumValid && len(data) >= 44 {
		sha256Sum := sha256.Sum256(data[:len(data)-32])
		if bytes.Equal(sha256Sum[:], data[len(data)-32:]) {
			checksumValid = true
		}
	}
	if !checksumValid {
		return nil, fmt.Errorf("%w: checksum verification failed", ErrIndexCorrupt)
	}

	// 4. Entry count
	entryCount := binary.BigEndian.Uint32(data[8:12])
	info := &GitIndexInfo{
		Version:    ver,
		EntryCount: entryCount,
		Extensions: make([]string, 0),
	}

	offset := 12
	checksumSize := 20
	sha1Check := sha1.Sum(data[:len(data)-20])
	if !bytes.Equal(sha1Check[:], data[len(data)-20:]) {
		checksumSize = 32
	}
	contentLimit := len(data) - checksumSize

	// 5. Parse entries
	for i := uint32(0); i < entryCount; i++ {
		if offset+62 > contentLimit {
			return nil, fmt.Errorf("%w: truncated entry header at index %d (offset %d)", ErrIndexCorrupt, i, offset)
		}

		mode := binary.BigEndian.Uint32(data[offset+24 : offset+28])
		// Check for submodule gitlinks (mode octal 0160000)
		if (mode & 0170000) == 0160000 {
			info.HasSubmodules = true
		}

		flags := binary.BigEndian.Uint16(data[offset+60 : offset+62])
		// Bits 12-13: stage (0 = normal, 1 = base, 2 = ours, 3 = theirs)
		stage := (flags & 0x3000) >> 12
		if stage > 0 {
			info.HasConflicts = true
		}

		isExtended := (flags & 0x4000) != 0
		entryHdrLen := 62

		if isExtended {
			if ver < 3 {
				return nil, fmt.Errorf("%w: extended flag set in index version %d", ErrIndexCorrupt, ver)
			}
			if offset+64 > contentLimit {
				return nil, fmt.Errorf("%w: truncated extended entry header at index %d", ErrIndexCorrupt, i)
			}
			extFlags := binary.BigEndian.Uint16(data[offset+62 : offset+64])
			// Bit 13: intent-to-add (0x2000)
			if (extFlags & 0x2000) != 0 {
				info.HasIntentToAdd = true
			}
			// Bit 14: skip-worktree / sparse checkout (0x4000)
			if (extFlags & 0x4000) != 0 {
				info.HasSparseCheckout = true
			}
			entryHdrLen = 64
		}

		if ver == 2 || ver == 3 {
			pathStart := offset + entryHdrLen
			if pathStart >= contentLimit {
				return nil, fmt.Errorf("%w: truncated entry path at index %d", ErrIndexCorrupt, i)
			}
			nullIdx := bytes.IndexByte(data[pathStart:contentLimit], 0)
			if nullIdx < 0 {
				return nil, fmt.Errorf("%w: unterminated entry path at index %d", ErrIndexCorrupt, i)
			}
			// Entry length is padded with 1-8 null bytes to a multiple of 8 bytes
			totalLen := (entryHdrLen + nullIdx + 1 + 7) & ^7
			offset += totalLen
		} else if ver == 4 {
			// Version 4 uses prefix compression for paths
			cur := offset + entryHdrLen
			// Read varint strip count
			for {
				if cur >= contentLimit {
					return nil, fmt.Errorf("%w: truncated v4 path varint at index %d", ErrIndexCorrupt, i)
				}
				b := data[cur]
				cur++
				if b&0x80 == 0 {
					break
				}
			}
			// Read null-terminated suffix
			nullIdx := bytes.IndexByte(data[cur:contentLimit], 0)
			if nullIdx < 0 {
				return nil, fmt.Errorf("%w: unterminated v4 path suffix at index %d", ErrIndexCorrupt, i)
			}
			offset = cur + nullIdx + 1
		}
	}

	// 6. Parse optional extensions following entries
	for offset+8 <= contentLimit {
		sig := string(data[offset : offset+4])
		extSize := binary.BigEndian.Uint32(data[offset+4 : offset+8])
		info.Extensions = append(info.Extensions, sig)

		if sig == "link" {
			info.IsSplitIndex = true
		}
		if sig == "SPAR" || sig == "sdir" {
			info.HasSparseCheckout = true
		}

		offset += 8 + int(extSize)
	}

	return info, nil
}

// inspectGitRepoState probes filesystem and configuration indicators in gitDir.
func inspectGitRepoState(gitDir, wsRoot string, info *GitIndexInfo) {
	// 1. Split Index detection via sharedindex.* files
	sharedFiles, _ := filepath.Glob(filepath.Join(gitDir, "sharedindex.*"))
	if len(sharedFiles) > 0 {
		info.IsSplitIndex = true
	}

	// 2. Sparse checkout detection via info/sparse-checkout
	sparseFile := filepath.Join(gitDir, "info", "sparse-checkout")
	if sInfo, err := os.Stat(sparseFile); err == nil && sInfo.Size() > 0 {
		info.HasSparseCheckout = true
	}

	// 3. Merge/Rebase conflicts via marker files
	conflictMarkers := []string{"MERGE_HEAD", "REBASE_HEAD", "CHERRY_PICK_HEAD", "BISECT_LOG"}
	for _, marker := range conflictMarkers {
		if _, err := os.Stat(filepath.Join(gitDir, marker)); err == nil {
			info.HasConflicts = true
			break
		}
	}

	// 4. Submodules via .gitmodules
	modulesFile := filepath.Join(wsRoot, ".gitmodules")
	if mInfo, err := os.Stat(modulesFile); err == nil && mInfo.Size() > 0 {
		info.HasSubmodules = true
	}

	// 5. Config file inspection for splitIndex or sparseCheckout
	cfgPath := filepath.Join(gitDir, "config")
	if cfgData, err := os.ReadFile(cfgPath); err == nil {
		cfgLower := strings.ToLower(string(cfgData))
		if strings.Contains(cfgLower, "splitindex = true") {
			info.IsSplitIndex = true
		}
		if strings.Contains(cfgLower, "sparsecheckout = true") || strings.Contains(cfgLower, "sparsecheckoutcone = true") {
			info.HasSparseCheckout = true
		}
	}
}

// inspectGitHead reads HEAD commit hash and branch name in pure Go.
func inspectGitHead(gitDir string) (commit, branch string) {
	headPath := filepath.Join(gitDir, "HEAD")
	data, err := os.ReadFile(headPath)
	if err != nil {
		return "", ""
	}
	content := strings.TrimSpace(string(data))
	if strings.HasPrefix(content, "ref:") {
		refPathRel := strings.TrimSpace(strings.TrimPrefix(content, "ref:"))
		if strings.HasPrefix(refPathRel, "refs/heads/") {
			branch = strings.TrimPrefix(refPathRel, "refs/heads/")
		} else {
			branch = refPathRel
		}
		// Resolve commit from loose ref
		refFull := filepath.Join(gitDir, filepath.FromSlash(refPathRel))
		if refData, err := os.ReadFile(refFull); err == nil {
			commit = strings.TrimSpace(string(refData))
		} else {
			// Resolve from packed-refs
			packedPath := filepath.Join(gitDir, "packed-refs")
			if pData, err := os.ReadFile(packedPath); err == nil {
				lines := strings.Split(string(pData), "\n")
				for _, l := range lines {
					l = strings.TrimSpace(l)
					if strings.HasPrefix(l, "#") || l == "" {
						continue
					}
					parts := strings.Fields(l)
					if len(parts) >= 2 && parts[1] == refPathRel {
						commit = parts[0]
						break
					}
				}
			}
		}
	} else if len(content) == 40 || len(content) == 64 {
		commit = content
	}
	return commit, branch
}

// BackupGitIndex backs up the raw Git index bytes into the task content-addressed blob store.
// It verifies repository confinement, rejects unsupported layouts, and updates snap.Git.
// Snapshot creation never modifies the live Git index.
func BackupGitIndex(ctx context.Context, store *Store, snap *WorkspaceSnapshot, workspaceRoot string, opts GitBackupOptions) (*GitBackupResult, error) {
	if snap == nil {
		return nil, fmt.Errorf("%w: nil snapshot", ErrSnapshotValidation)
	}
	if store == nil {
		return nil, fmt.Errorf("%w: nil store", ErrSnapshotValidation)
	}
	if opts.Skip {
		return &GitBackupResult{}, nil
	}

	loc, err := DiscoverGitRepo(workspaceRoot)
	if err != nil {
		if errors.Is(err, ErrGitUnsupportedLayout) && loc != nil {
			snap.Git.IsGitRepo = true
			snap.Git.IsLinkedWorktree = loc.IsLinkedWorktree
			snap.Git.UnsupportedReason = loc.UnsupportedReason
			snap.RollbackEligible = false
			if snap.IneligibleReason == "" {
				snap.IneligibleReason = fmt.Sprintf("unsupported git layout: %s", loc.UnsupportedReason)
			}
			return &GitBackupResult{
				HasFailures:   true,
				FailureReason: snap.IneligibleReason,
			}, err
		}
		return nil, err
	}

	if !loc.IsGitRepo {
		snap.Git.IsGitRepo = false
		return &GitBackupResult{}, nil
	}

	snap.Git.IsGitRepo = true
	headCommit, branch := inspectGitHead(loc.GitDir)
	snap.Git.HeadCommit = headCommit
	snap.Git.Branch = branch

	// Check if live .git/index.lock exists during capture (indicates concurrent active operation)
	lockPath := filepath.Join(loc.GitDir, "index.lock")
	if _, err := os.Stat(lockPath); err == nil {
		snap.Consistency = ConsistencyUnstable
		snap.RollbackEligible = false
		snap.IneligibleReason = "git index.lock exists during capture"
		return &GitBackupResult{
			HasFailures:   true,
			FailureReason: snap.IneligibleReason,
		}, fmt.Errorf("%w: %s exists during capture", ErrIndexLocked, lockPath)
	}

	// Verify index exists
	preInfo, err := os.Lstat(loc.IndexPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			snap.Git.IndexSHA256 = ""
			snap.Git.IndexBackupRel = ""
			snap.RollbackEligible = false
			snap.IneligibleReason = "git index file does not exist"
			return &GitBackupResult{
				HasFailures:   true,
				FailureReason: snap.IneligibleReason,
			}, fmt.Errorf("%w: %s", ErrIndexBackupMissing, loc.IndexPath)
		}
		return nil, fmt.Errorf("stat git index %s: %w", loc.IndexPath, err)
	}

	if opts.Hooks.BeforeReadIndex != nil {
		opts.Hooks.BeforeReadIndex(loc.IndexPath)
	}

	// Stream index bytes safely
	f, err := os.Open(loc.IndexPath)
	if err != nil {
		snap.RollbackEligible = false
		snap.IneligibleReason = fmt.Sprintf("open git index failed: %v", err)
		return &GitBackupResult{
			HasFailures:   true,
			FailureReason: snap.IneligibleReason,
		}, err
	}

	var buf bytes.Buffer
	hasher := sha256.New()
	mw := io.MultiWriter(&buf, hasher)
	copied, copyErr := io.Copy(mw, f)
	_ = f.Close()

	if copyErr != nil {
		snap.RollbackEligible = false
		snap.IneligibleReason = fmt.Sprintf("read git index failed: %v", copyErr)
		return &GitBackupResult{
			HasFailures:   true,
			FailureReason: snap.IneligibleReason,
		}, copyErr
	}

	// Post-read descriptor / filesystem stability check
	postInfo, postErr := os.Lstat(loc.IndexPath)
	if postErr != nil || postInfo.Size() != preInfo.Size() || !postInfo.ModTime().Equal(preInfo.ModTime()) || copied != preInfo.Size() {
		snap.Consistency = ConsistencyUnstable
		snap.RollbackEligible = false
		snap.IneligibleReason = "git index modified concurrently during capture"
		return &GitBackupResult{
			HasFailures:   true,
			FailureReason: snap.IneligibleReason,
		}, fmt.Errorf("%w: index changed during read", ErrIndexPreconditionFailed)
	}

	rawBytes := buf.Bytes()
	indexDigest := hex.EncodeToString(hasher.Sum(nil))

	// Parse index binary contents
	indexInfo, parseErr := parseGitIndex(rawBytes)
	if parseErr != nil {
		snap.Git.UnsupportedReason = parseErr.Error()
		snap.RollbackEligible = false
		snap.IneligibleReason = fmt.Sprintf("corrupt or unparseable git index: %v", parseErr)
		return &GitBackupResult{
			HasFailures:   true,
			FailureReason: snap.IneligibleReason,
		}, parseErr
	}

	// Augment with repository state checks
	inspectGitRepoState(loc.GitDir, loc.WorkspaceRoot, indexInfo)

	snap.Git.HasConflicts = indexInfo.HasConflicts
	snap.Git.HasIntentToAdd = indexInfo.HasIntentToAdd
	snap.Git.HasSubmodules = indexInfo.HasSubmodules
	snap.Git.HasSparseCheckout = indexInfo.HasSparseCheckout
	snap.Git.IsSplitIndex = indexInfo.IsSplitIndex

	// Persist raw index blob into task blob storage
	blobsDir, err := store.BlobsDir(snap.TaskID)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(blobsDir, 0700); err != nil {
		return nil, fmt.Errorf("ensure blobs dir: %w", err)
	}

	targetBlobPath := filepath.Join(blobsDir, indexDigest)
	var isReused bool

	if _, statErr := os.Stat(targetBlobPath); statErr == nil {
		if verifyBlobIntegrity(targetBlobPath, indexDigest) {
			isReused = true
		} else {
			_ = os.Remove(targetBlobPath)
		}
	}

	if !isReused {
		tmpFile, err := os.CreateTemp(blobsDir, ".tmp-index-blob-*")
		if err != nil {
			return nil, fmt.Errorf("create temp index blob: %w", err)
		}
		tmpName := tmpFile.Name()

		var writeCommitted bool
		defer func() {
			if !writeCommitted {
				_ = tmpFile.Close()
				_ = os.Remove(tmpName)
			}
		}()

		if _, err := tmpFile.Write(rawBytes); err != nil {
			return nil, fmt.Errorf("write index blob %s: %w", tmpName, err)
		}
		if err := tmpFile.Sync(); err != nil {
			return nil, fmt.Errorf("sync index blob %s: %w", tmpName, err)
		}
		if err := tmpFile.Close(); err != nil {
			return nil, fmt.Errorf("close index blob %s: %w", tmpName, err)
		}
		_ = os.Chmod(tmpName, 0600)

		if err := os.Rename(tmpName, targetBlobPath); err != nil {
			return nil, fmt.Errorf("publish index blob %s: %w", targetBlobPath, err)
		}
		writeCommitted = true
	}

	// Verify published blob
	if !verifyBlobIntegrity(targetBlobPath, indexDigest) {
		return nil, fmt.Errorf("%w: published index blob failed verification", ErrBlobCorrupt)
	}

	snap.Git.IndexSHA256 = indexDigest
	snap.Git.IndexBackupRel = "blobs/" + indexDigest
	snap.Manifest.PreservedBlobBytes += int64(len(rawBytes))

	res := &GitBackupResult{
		IndexSHA256:    indexDigest,
		BlobStorageRel: snap.Git.IndexBackupRel,
		Bytes:          int64(len(rawBytes)),
		IsReused:       isReused,
	}

	// Check if any unsupported layout conditions prevent rollback
	if snap.Git.HasConflicts || snap.Git.HasIntentToAdd || snap.Git.HasSubmodules ||
		snap.Git.HasSparseCheckout || snap.Git.IsSplitIndex || snap.Git.IsLinkedWorktree {
		snap.RollbackEligible = false
		_, reason := snap.EvaluateRollbackEligibility()
		snap.IneligibleReason = reason
		res.HasFailures = true
		res.FailureReason = reason
	}

	return res, nil
}

// RestoreGitIndex restores a previously captured Git index blob to .git/index.
//
// Concurrency & Safety Contract:
// 1. Caller MUST hold the exclusive task lock (.forcefield/tasks/<taskID>.lock).
// 2. Re-resolves and verifies repository confinement.
// 3. Verifies backup blob SHA-256 before touching Git state.
// 4. Acquires .git/index.lock exclusively; aborts if already locked.
// 5. Compares current live index against opts.ExpectedSHA256 (precondition).
// 6. Writes restored bytes to lock file, flushes, and atomically replaces live index.
// 7. Never unlinks existing index prior to replacement.
// 8. Cleans up only operation-owned lock files on failure.
func RestoreGitIndex(ctx context.Context, store *Store, snap *WorkspaceSnapshot, workspaceRoot string, opts RestoreIndexOptions) (*RestoreResult, error) {
	started := time.Now()

	if snap == nil {
		return nil, fmt.Errorf("%w: nil snapshot", ErrSnapshotValidation)
	}
	if store == nil {
		return nil, fmt.Errorf("%w: nil store", ErrSnapshotValidation)
	}

	// 1. Validate Caller-Owned Task Lock
	if opts.TaskLock == nil {
		return nil, fmt.Errorf("%w: caller must hold exclusive task lock for index restoration", ErrTaskLocked)
	}
	if opts.TaskLock.TaskID() != snap.TaskID {
		return nil, fmt.Errorf("%w: task lock belongs to %s, expected %s", ErrTaskLocked, opts.TaskLock.TaskID(), snap.TaskID)
	}

	// 2. Validate Mandatory Live Index Precondition Digest
	if opts.ExpectedSHA256 == "" {
		return nil, fmt.Errorf("%w: missing mandatory expected index SHA-256", ErrIndexPreconditionFailed)
	}
	if !isValidSHA256(opts.ExpectedSHA256) {
		return nil, fmt.Errorf("%w: malformed expected index SHA-256 %q", ErrIndexPreconditionFailed, opts.ExpectedSHA256)
	}

	// 3. Verify Snapshot Git State
	if !snap.Git.IsGitRepo {
		return nil, fmt.Errorf("%w: snapshot is not from a git repository", ErrGitNotRepo)
	}
	if snap.Git.IndexSHA256 == "" || snap.Git.IndexBackupRel == "" {
		return nil, fmt.Errorf("%w: snapshot does not contain an index backup", ErrIndexBackupMissing)
	}

	// 4. Re-Discover and Validate Repository Confinement
	loc, err := DiscoverGitRepo(workspaceRoot)
	if err != nil {
		return nil, err
	}
	if !loc.IsGitRepo {
		return nil, fmt.Errorf("%w: %s is no longer a git repository", ErrGitNotRepo, workspaceRoot)
	}

	// 5. Verify Backup Blob Integrity in Store
	blobsDir, err := store.BlobsDir(snap.TaskID)
	if err != nil {
		return nil, err
	}
	blobPath := filepath.Join(blobsDir, snap.Git.IndexSHA256)
	blobBytes, err := os.ReadFile(blobPath)
	if err != nil {
		return nil, fmt.Errorf("%w: cannot read backup blob %s: %v", ErrIndexBackupMissing, blobPath, err)
	}
	hasher := sha256.New()
	hasher.Write(blobBytes)
	actualSHA := hex.EncodeToString(hasher.Sum(nil))
	if !strings.EqualFold(actualSHA, snap.Git.IndexSHA256) {
		return nil, fmt.Errorf("%w: backup blob SHA mismatch (got %s, expected %s)", ErrBlobCorrupt, actualSHA, snap.Git.IndexSHA256)
	}

	// 6. Acquire .git/index.lock exclusively
	lockPath := filepath.Join(loc.GitDir, "index.lock")
	if opts.Hooks.BeforeLockAcquired != nil {
		opts.Hooks.BeforeLockAcquired(loc.IndexPath, lockPath)
	}

	lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("%w: %s exists", ErrIndexLocked, lockPath)
		}
		return nil, fmt.Errorf("acquire index.lock %s: %w", lockPath, err)
	}

	lockAcquired := true
	var committed bool

	defer func() {
		if lockAcquired && !committed {
			_ = lockFile.Close()
			_ = os.Remove(lockPath)
		}
	}()

	if opts.Hooks.AfterLockAcquired != nil {
		opts.Hooks.AfterLockAcquired(loc.IndexPath, lockPath)
	}

	// 7. Precondition Comparison on Current Live Index
	currentData, err := os.ReadFile(loc.IndexPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: live index missing (expected %s)", ErrIndexPreconditionFailed, opts.ExpectedSHA256)
		}
		return nil, fmt.Errorf("read live index for precondition check: %w", err)
	}
	cSum := sha256.Sum256(currentData)
	currentSHA := hex.EncodeToString(cSum[:])
	if !strings.EqualFold(currentSHA, opts.ExpectedSHA256) {
		return nil, fmt.Errorf("%w: live index changed (current %s != expected %s)", ErrIndexPreconditionFailed, currentSHA, opts.ExpectedSHA256)
	}

	// 8. Write Restored Bytes to Lock File
	if _, err := lockFile.Write(blobBytes); err != nil {
		return nil, fmt.Errorf("write restored index to %s: %w", lockPath, err)
	}
	if err := lockFile.Sync(); err != nil {
		return nil, fmt.Errorf("sync restored index: %w", err)
	}
	if err := lockFile.Close(); err != nil {
		return nil, fmt.Errorf("close lock file: %w", err)
	}

	// 9. Atomic Replacement
	if opts.Hooks.BeforeReplacement != nil {
		opts.Hooks.BeforeReplacement(loc.IndexPath, lockPath)
	}

	// replaceFile performs atomic rename with bounded retry without unlinking destination first
	if err := replaceFile(lockPath, loc.IndexPath); err != nil {
		return nil, fmt.Errorf("atomic index replacement failed: %w", err)
	}

	committed = true

	return &RestoreResult{
		IndexSHA256:   snap.Git.IndexSHA256,
		BytesRestored: int64(len(blobBytes)),
		DurationMs:    time.Since(started).Milliseconds(),
	}, nil
}
