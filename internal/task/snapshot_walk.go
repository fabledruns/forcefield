package task

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"forcefield/internal/tools/filesystem"
)

var (
	// ErrInvalidWorkspaceRoot indicates that the workspace root does not exist or is not a directory.
	ErrInvalidWorkspaceRoot = errors.New("invalid workspace root")
	// ErrTraversalTerminated indicates that traversal stopped early due to context cancellation.
	ErrTraversalTerminated = errors.New("traversal terminated")
)

// defaultFilteredDirs defines directories pruned under ScopePolicyFiltered.
// These are standard build outputs, dependency caches, and virtual environments.
var defaultFilteredDirs = map[string]struct{}{
	"node_modules": {},
	"dist":         {},
	"build":        {},
	"target":       {},
	"vendor":       {},
	".next":        {},
	"__pycache__":  {},
	".cache":       {},
	".venv":        {},
}

// WalkLimits defines resource bounds for workspace enumeration to prevent unbounded
// execution, memory exhaustion, or storage blowup from massive build trees.
type WalkLimits struct {
	// MaxEntries bounds the maximum total entries (files, directories, symlinks) visited.
	// Default: 50,000 entries.
	MaxEntries int
	// MaxFileSizeBytes bounds the maximum individual regular file size considered for normal capture.
	// Files exceeding this are flagged with an error in their record so subsequent stages do not blow up.
	// Default: 100 MiB (100 << 20).
	MaxFileSizeBytes int64
	// MaxTotalBytes bounds the maximum aggregate size of regular files in the inventory.
	// Default: 1 GiB (1 << 30).
	MaxTotalBytes int64
}

// DefaultWalkLimits returns standard default limits.
func DefaultWalkLimits() WalkLimits {
	return WalkLimits{
		MaxEntries:       50000,
		MaxFileSizeBytes: 100 << 20, // 100 MiB
		MaxTotalBytes:    1 << 30,   // 1 GiB
	}
}

// GitIgnoredChecker reports whether relPath is ignored by Git.
type GitIgnoredChecker func(relPath string) bool

// GitTrackedChecker reports whether relPath is tracked by Git.
type GitTrackedChecker func(relPath string) bool

// CaseSensitivity controls case-collision detection behavior.
type CaseSensitivity int

const (
	// CaseSensitivityAuto probes the workspace filesystem at runtime.
	// If probing is inconclusive, it uses the platform-specific conservative fallback.
	CaseSensitivityAuto CaseSensitivity = iota
	// CaseSensitivityForceSensitive explicitly treats the workspace as case-sensitive.
	// Distinct casing is allowed and never treated as a collision.
	CaseSensitivityForceSensitive
	// CaseSensitivityForceInsensitive explicitly treats the workspace as case-insensitive.
	// Case-variant paths are flagged as case collisions and mark the inventory unsafe.
	CaseSensitivityForceInsensitive
)

// WalkerHooks provides testing hooks for deterministic simulation of filesystem concurrency/instability.
type WalkerHooks struct {
	// BeforeInspect is called before inspecting a path via Lstat.
	BeforeInspect func(relPath string, fullPath string)
	// BeforeOpen is called after Lstat and before opening the file descriptor.
	BeforeOpen func(relPath string, fullPath string)
}

// WalkOptions configures a workspace traversal run.
type WalkOptions struct {
	// Scope selects either ScopeFullWorkspace or ScopePolicyFiltered.
	Scope ScopePolicy
	// Limits overrides traversal bounds. Zero values resolve to DefaultWalkLimits.
	Limits WalkLimits
	// PlannedTargets names paths the agent plans to modify (for policy-filtered overlap detection).
	PlannedTargets []string
	// CaseSensitivity controls case-collision detection. Defaults to CaseSensitivityAuto.
	CaseSensitivity CaseSensitivity
	// CaseSensitive is maintained for backward compatibility. If true, acts as CaseSensitivityForceSensitive.
	CaseSensitive bool
	// IsGitIgnored is an optional callback to populate Flags.IsIgnored.
	IsGitIgnored GitIgnoredChecker
	// IsGitTracked is an optional callback to populate Flags.IsTracked.
	IsGitTracked GitTrackedChecker
	// Hooks provides optional hooks for testing filesystem instability.
	Hooks WalkerHooks
}

// DefaultWalkOptions returns standard options with ScopeFullWorkspace.
func DefaultWalkOptions() WalkOptions {
	return WalkOptions{
		Scope:  ScopeFullWorkspace,
		Limits: DefaultWalkLimits(),
	}
}

// WalkResult contains the inventory and metrics resulting from a workspace traversal.
type WalkResult struct {
	Scope                ScopePolicy
	Files                map[string]FileSnapshotRecord
	Exclusions           []SnapshotExclusion
	UnpreservedSensitive []string
	TotalFiles           int
	TotalBytes           int64
	Truncated            bool
	TruncatedReason      string
	HasUnsafeEntries     bool
	UnsafeReason         string
	DurationMs           int64
	CaseCollisions       []string
	UnicodeCollisions    []string
	IsCaseSensitive      bool
}

// WorkspaceWalker performs hardened, strictly read-only filesystem traversal.
//
// Task Lock Contract:
// WorkspaceWalker operates strictly read-only on the target workspaceRoot and does
// not acquire or manage task locks internally. The caller (e.g. SnapshotManager or Task Controller)
// MUST hold the exclusive task lock (.forcefield/tasks/<taskID>.lock) across the entire snapshot
// lifecycle (traversal, blob capture, and manifest persistence) to prevent concurrent writer races
// and accidental double-locking.
//
// Concurrency & Stability Notice:
// Metadata inspection during traversal does NOT claim or provide an atomic point-in-time
// filesystem snapshot. Entries modified or replaced during enumeration are detected and flagged
// as StateUnstable (marking the inventory unsafe). Phase 3.2B (blob capture) MUST independently
// revalidate file identity, size, and modtime via open-descriptor Fstat verification when opening
// each file for streaming.
type WorkspaceWalker struct {
	opts WalkOptions
}

// NewWorkspaceWalker creates a WorkspaceWalker configured with opts.
func NewWorkspaceWalker(opts WalkOptions) *WorkspaceWalker {
	if opts.Limits.MaxEntries <= 0 {
		opts.Limits.MaxEntries = DefaultWalkLimits().MaxEntries
	}
	if opts.Limits.MaxFileSizeBytes <= 0 {
		opts.Limits.MaxFileSizeBytes = DefaultWalkLimits().MaxFileSizeBytes
	}
	if opts.Limits.MaxTotalBytes <= 0 {
		opts.Limits.MaxTotalBytes = DefaultWalkLimits().MaxTotalBytes
	}
	if opts.Scope == "" {
		opts.Scope = ScopeFullWorkspace
	}
	return &WorkspaceWalker{opts: opts}
}

func containsTarget(excludedRelPath string, plannedTargets []string) bool {
	prefix := excludedRelPath + "/"
	for _, target := range plannedTargets {
		norm := filepath.ToSlash(target)
		if norm == excludedRelPath || strings.HasPrefix(norm, prefix) {
			return true
		}
	}
	return false
}

// probeCaseSensitivity performs a strictly read-only stat probe to determine
// whether the filesystem compares path names case-sensitively.
func probeCaseSensitivity(rootAbs string) (isSensitive bool, ok bool) {
	cleanRoot := filepath.Clean(rootAbs)
	base := filepath.Base(cleanRoot)
	flippedBase, hasAscii := flipFirstAsciiCase(base)
	if hasAscii && flippedBase != base {
		flippedPath := filepath.Join(filepath.Dir(cleanRoot), flippedBase)
		origInfo, err1 := os.Stat(cleanRoot)
		flippedInfo, err2 := os.Stat(flippedPath)
		if err1 == nil && err2 == nil && os.SameFile(origInfo, flippedInfo) {
			return false, true // Case-insensitive: different casing refers to same file
		}
		if err1 == nil && errors.Is(err2, os.ErrNotExist) {
			return true, true // Case-sensitive: different casing does not exist
		}
	}

	// If root itself was inconclusive, inspect immediate directory entries in rootAbs
	entries, err := os.ReadDir(cleanRoot)
	if err != nil {
		return false, false
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == ".git" || name == ".forcefield" {
			continue
		}
		flippedName, hasAscii := flipFirstAsciiCase(name)
		if !hasAscii || flippedName == name {
			continue
		}
		origPath := filepath.Join(cleanRoot, name)
		flippedPath := filepath.Join(cleanRoot, flippedName)
		origInfo, err1 := os.Stat(origPath)
		flippedInfo, err2 := os.Stat(flippedPath)
		if err1 == nil && err2 == nil && os.SameFile(origInfo, flippedInfo) {
			return false, true // Case-insensitive
		}
		if err1 == nil && errors.Is(err2, os.ErrNotExist) {
			return true, true // Case-sensitive
		}
	}

	return false, false // Inconclusive
}

func flipFirstAsciiCase(s string) (string, bool) {
	runes := []rune(s)
	for i, r := range runes {
		if r >= 'a' && r <= 'z' {
			runes[i] = r - ('a' - 'A')
			return string(runes), true
		}
		if r >= 'A' && r <= 'Z' {
			runes[i] = r + ('a' - 'A')
			return string(runes), true
		}
	}
	return s, false
}

// Walk traverses workspaceRoot and produces a complete WalkResult.
// It never mutates workspace files, never follows symlinks or junctions outside the workspace root,
// detects Unicode normalization and case collisions, verifies filesystem stability,
// and enforces configured resource bounds.
func (w *WorkspaceWalker) Walk(ctx context.Context, workspaceRoot string) (*WalkResult, error) {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, fmt.Errorf("%w: %w", ErrTraversalTerminated, ctxErr)
	}

	started := time.Now()

	if strings.TrimSpace(workspaceRoot) == "" {
		return nil, fmt.Errorf("%w: empty path", ErrInvalidWorkspaceRoot)
	}

	rootAbs, err := filepath.Abs(filepath.Clean(workspaceRoot))
	if err != nil {
		return nil, fmt.Errorf("%w: %s (%v)", ErrInvalidWorkspaceRoot, workspaceRoot, err)
	}

	rootInfo, err := os.Stat(rootAbs)
	if err != nil {
		return nil, fmt.Errorf("%w: stat %s failed: %v", ErrInvalidWorkspaceRoot, rootAbs, err)
	}
	if !rootInfo.IsDir() {
		return nil, fmt.Errorf("%w: %s is not a directory", ErrInvalidWorkspaceRoot, rootAbs)
	}

	// Canonicalize workspace root to resolve symlinks in root path itself
	rootResolved, err := filepath.EvalSymlinks(rootAbs)
	if err != nil {
		rootResolved = rootAbs
	}

	// Determine case sensitivity behavior
	var isCaseSensitive bool
	switch w.opts.CaseSensitivity {
	case CaseSensitivityForceSensitive:
		isCaseSensitive = true
	case CaseSensitivityForceInsensitive:
		isCaseSensitive = false
	default:
		if w.opts.CaseSensitive {
			isCaseSensitive = true
		} else {
			isCaseSensitive = detectFilesystemCaseSensitivity(rootAbs)
		}
	}

	res := &WalkResult{
		Scope:                w.opts.Scope,
		Files:                make(map[string]FileSnapshotRecord),
		Exclusions:           make([]SnapshotExclusion, 0),
		UnpreservedSensitive: make([]string, 0),
		CaseCollisions:       make([]string, 0),
		UnicodeCollisions:    make([]string, 0),
		IsCaseSensitive:      isCaseSensitive,
	}

	caseMap := make(map[string]string)
	unicodeMap := make(map[string]string)
	visitedEntries := 0

	walkFn := func(path string, d fs.DirEntry, walkErr error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}

		visitedEntries++
		if visitedEntries > w.opts.Limits.MaxEntries {
			res.Truncated = true
			res.TruncatedReason = fmt.Sprintf("exceeded maximum entry limit (%d entries)", w.opts.Limits.MaxEntries)
			return filepath.SkipAll
		}

		// Root itself is not an inventory file
		if path == rootAbs || path == rootResolved {
			return nil
		}

		// Calculate normalized relative path
		relPath, relErr := filepath.Rel(rootAbs, path)
		if relErr != nil || isParentEscape(relPath) {
			// Try relative to rootResolved
			relPath, relErr = filepath.Rel(rootResolved, path)
			if relErr != nil || isParentEscape(relPath) {
				res.HasUnsafeEntries = true
				res.UnsafeReason = fmt.Sprintf("path %s escapes workspace root %s", path, rootAbs)
				return nil
			}
		}

		relPath = filepath.ToSlash(relPath)
		if !validSnapshotRelPath(relPath) {
			res.HasUnsafeEntries = true
			res.UnsafeReason = fmt.Sprintf("invalid relative path %q", relPath)
			return nil
		}

		// Handle error encountered before accessing entry (e.g. permission denied)
		if walkErr != nil {
			state := StateUnreadable
			if errors.Is(walkErr, os.ErrNotExist) {
				state = StateDisappeared
			}
			res.Files[relPath] = FileSnapshotRecord{
				RelPath: relPath,
				State:   state,
				Error:   walkErr.Error(),
			}
			res.HasUnsafeEntries = true
			if res.UnsafeReason == "" {
				res.UnsafeReason = fmt.Sprintf("unreadable entry: %s (%v)", relPath, walkErr)
			}
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		// Unconditional Exclusion: .git and .forcefield are never snapshotted as user files
		baseName := d.Name()
		if baseName == ".git" || baseName == ".forcefield" {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		// Policy-Filtered Scope: skip vendor and build trees
		if w.opts.Scope == ScopePolicyFiltered {
			if _, isFiltered := defaultFilteredDirs[baseName]; isFiltered {
				if d.IsDir() {
					hasTarget := containsTarget(relPath, w.opts.PlannedTargets)
					res.Exclusions = append(res.Exclusions, SnapshotExclusion{
						Path:                relPath,
						Rule:                "policy_build_tree",
						ContainsAgentTarget: hasTarget,
					})
					return filepath.SkipDir
				}
			}
		}

		// Collision detection:
		// 1. Unicode canonical normalization collision (NFC)
		// We preserve original relPath in the manifest, but detect if two distinct paths
		// normalize to the same canonical Unicode representation.
		normNFC := norm.NFC.String(relPath)
		if prev, exists := unicodeMap[normNFC]; exists && prev != relPath {
			res.UnicodeCollisions = append(res.UnicodeCollisions, relPath)
			res.HasUnsafeEntries = true
			if res.UnsafeReason == "" {
				res.UnsafeReason = fmt.Sprintf("unicode normalization collision between %q and %q", relPath, prev)
			}
		} else {
			unicodeMap[normNFC] = relPath
		}

		// 2. Case sensitivity collision (only on case-insensitive filesystems)
		if !isCaseSensitive {
			caseFoldKey := strings.ToLower(normNFC)
			if prev, exists := caseMap[caseFoldKey]; exists && prev != relPath {
				// Only record case collision if not already recorded as unicode collision
				if norm.NFC.String(prev) != normNFC {
					res.CaseCollisions = append(res.CaseCollisions, relPath)
					res.HasUnsafeEntries = true
					if res.UnsafeReason == "" {
						res.UnsafeReason = fmt.Sprintf("case-insensitive collision between %q and %q", relPath, prev)
					}
				}
			} else {
				caseMap[caseFoldKey] = relPath
			}
		}

		// Check Unicode UTF-8 validity
		if !utf8.ValidString(relPath) {
			res.Files[relPath] = FileSnapshotRecord{
				RelPath: relPath,
				State:   StateUnreadable,
				Error:   "invalid UTF-8 path encoding",
			}
			res.HasUnsafeEntries = true
			return nil
		}

		// Optional testing hook for deterministic concurrency/instability simulation
		if w.opts.Hooks.BeforeInspect != nil {
			w.opts.Hooks.BeforeInspect(relPath, path)
		}

		// Inspect file info via Lstat to detect symlinks and avoid automatic dereferencing
		info, lstatErr := os.Lstat(path)
		if lstatErr != nil {
			state := StateUnreadable
			if errors.Is(lstatErr, os.ErrNotExist) {
				state = StateDisappeared
			}
			res.Files[relPath] = FileSnapshotRecord{
				RelPath: relPath,
				State:   state,
				Error:   lstatErr.Error(),
			}
			res.HasUnsafeEntries = true
			return nil
		}

		// Filesystem stability check 1:
		// Did the entry type change between directory enumeration and Lstat?
		if d != nil && d.Type() != info.Mode().Type() {
			rec := FileSnapshotRecord{
				RelPath: relPath,
				State:   StateUnstable,
				Mode:    info.Mode(),
				Size:    info.Size(),
				ModTime: info.ModTime(),
				Error:   fmt.Sprintf("entry type changed during enumeration from %v to %v", d.Type(), info.Mode().Type()),
			}
			res.Files[relPath] = rec
			res.HasUnsafeEntries = true
			if res.UnsafeReason == "" {
				res.UnsafeReason = fmt.Sprintf("unstable entry %s (type changed during traversal)", relPath)
			}
			if d.IsDir() || info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		// Classify flags
		flags := ClassificationFlags{
			IsSensitive: filesystem.IsSensitivePath(relPath),
		}
		if w.opts.IsGitTracked != nil {
			flags.IsTracked = w.opts.IsGitTracked(relPath)
		}
		if w.opts.IsGitIgnored != nil {
			flags.IsIgnored = w.opts.IsGitIgnored(relPath)
		}
		flags.IsUntracked = !flags.IsTracked && !flags.IsIgnored

		// Handle Symbolic Links, Directory Junctions, and Windows Reparse Points
		isReparse, isDirReparse, isLink, rawTarget, reparseErr := inspectReparsePoint(path, info)
		if isReparse {
			if !isLink {
				// Unsupported or unresolvable reparse point (e.g. OneDrive placeholder, AppExecLink)
				rec := FileSnapshotRecord{
					RelPath: relPath,
					State:   StateSpecial,
					Flags:   flags,
					Size:    info.Size(),
					Mode:    info.Mode(),
					ModTime: info.ModTime(),
					Error:   fmt.Sprintf("unsupported or unresolvable reparse point: %v", reparseErr),
				}
				res.Files[relPath] = rec
				res.HasUnsafeEntries = true
				if res.UnsafeReason == "" {
					res.UnsafeReason = fmt.Sprintf("unsupported reparse point at %s", relPath)
				}
				if isDirReparse {
					if d != nil && d.IsDir() {
						return filepath.SkipDir
					}
				}
				return nil
			}

			// Valid symlink or junction
			var isExternal bool
			if rawTarget != "" {
				var targetAbs string
				if filepath.IsAbs(rawTarget) {
					targetAbs = resolveDeepestPath(rawTarget)
				} else {
					parentDir := resolveDeepestPath(filepath.Dir(path))
					targetAbs = resolveDeepestPath(filepath.Join(parentDir, rawTarget))
				}
				targetRel, tErr := filepath.Rel(rootResolved, targetAbs)
				if tErr != nil || isParentEscape(targetRel) {
					isExternal = true
				}
			}

			// Post-inspection stability check on symlink/junction
			postInfo, postErr := os.Lstat(path)
			linkState := StatePreserved
			var linkErrStr string
			if postErr != nil {
				linkState = StateUnstable
				linkErrStr = fmt.Sprintf("symlink changed during inspection: %v", postErr)
				res.HasUnsafeEntries = true
			} else if !os.SameFile(info, postInfo) {
				linkState = StateUnstable
				linkErrStr = "symlink replaced during inspection"
				res.HasUnsafeEntries = true
			} else if isExternal {
				linkErrStr = "symlink/junction target escapes workspace root"
				res.HasUnsafeEntries = true
			} else {
				// Check for broken link
				if _, statErr := os.Stat(path); statErr != nil && errors.Is(statErr, os.ErrNotExist) {
					linkErrStr = "broken symlink target does not exist"
				}
			}

			rec := FileSnapshotRecord{
				RelPath:       relPath,
				State:         linkState,
				Flags:         flags,
				Size:          info.Size(),
				Mode:          info.Mode(),
				ModTime:       info.ModTime(),
				IsSymlink:     true,
				SymlinkTarget: rawTarget,
				Error:         linkErrStr,
			}
			res.Files[relPath] = rec

			// Traversal MUST NEVER enter directory symlinks or junctions
			if isDirReparse {
				if isExternal {
					if res.UnsafeReason == "" {
						res.UnsafeReason = fmt.Sprintf("directory symlink/junction %s targets outside workspace", relPath)
					}
				}
				if d != nil && d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			return nil
		}

		// Directory entry: continue descent
		if info.IsDir() {
			return nil
		}

		// Handle Special Files (FIFOs, Sockets, Character/Block Devices)
		// We NEVER open special files to prevent indefinite hangs.
		if !info.Mode().IsRegular() {
			rec := FileSnapshotRecord{
				RelPath: relPath,
				State:   StateSpecial,
				Flags:   flags,
				Size:    info.Size(),
				Mode:    info.Mode(),
				ModTime: info.ModTime(),
				Error:   fmt.Sprintf("special file (mode %s); content not readable", info.Mode().Type()),
			}
			res.Files[relPath] = rec
			res.HasUnsafeEntries = true
			return nil
		}

		// Regular File
		fileSize := info.Size()

		// Descriptor-based metadata inspection and filesystem stability verification
		var fileState FileState = StatePreserved
		var stabilityErr string

		if w.opts.Hooks.BeforeOpen != nil {
			w.opts.Hooks.BeforeOpen(relPath, path)
		}

		f, openErr := openFileForInspection(path)
		if openErr != nil {
			if errors.Is(openErr, os.ErrNotExist) {
				fileState = StateDisappeared
				stabilityErr = "file disappeared before open"
			} else if isSymlinkOpenError(openErr) {
				fileState = StateUnstable
				stabilityErr = fmt.Sprintf("file replaced with symlink during traversal: %v", openErr)
			} else {
				fileState = StateUnreadable
				stabilityErr = fmt.Sprintf("open failed: %v", openErr)
			}
			res.HasUnsafeEntries = true
		} else {
			fInfo, fErr := f.Stat()
			_ = f.Close()
			if fErr != nil {
				fileState = StateUnstable
				stabilityErr = fmt.Sprintf("descriptor fstat failed: %v", fErr)
				res.HasUnsafeEntries = true
			} else if !os.SameFile(info, fInfo) {
				fileState = StateUnstable
				stabilityErr = "file replaced during traversal (descriptor identity mismatch)"
				res.HasUnsafeEntries = true
			} else if !fInfo.Mode().IsRegular() {
				fileState = StateUnstable
				stabilityErr = fmt.Sprintf("file replaced with non-regular mode %v during traversal", fInfo.Mode())
				res.HasUnsafeEntries = true
			} else if fInfo.Size() != info.Size() || !fInfo.ModTime().Equal(info.ModTime()) {
				fileState = StateUnstable
				stabilityErr = fmt.Sprintf("file modified concurrently during traversal (size %d->%d, modtime %v->%v)", info.Size(), fInfo.Size(), info.ModTime(), fInfo.ModTime())
				res.HasUnsafeEntries = true
			} else {
				// Post-descriptor inspection Lstat check
				postInfo, postErr := os.Lstat(path)
				if postErr != nil {
					if errors.Is(postErr, os.ErrNotExist) {
						fileState = StateDisappeared
						stabilityErr = "file disappeared after descriptor inspection"
					} else {
						fileState = StateUnstable
						stabilityErr = fmt.Sprintf("post-stat failed: %v", postErr)
					}
					res.HasUnsafeEntries = true
				} else if !os.SameFile(fInfo, postInfo) || !postInfo.Mode().IsRegular() || postInfo.Size() != fInfo.Size() || !postInfo.ModTime().Equal(fInfo.ModTime()) {
					fileState = StateUnstable
					stabilityErr = "file modified during traversal metadata inspection"
					res.HasUnsafeEntries = true
				}
			}
		}

		if fileState == StateUnstable && res.UnsafeReason == "" {
			res.UnsafeReason = fmt.Sprintf("unstable file %s: %s", relPath, stabilityErr)
		}

		// Check individual file size limit
		if fileSize > w.opts.Limits.MaxFileSizeBytes {
			if stabilityErr == "" {
				stabilityErr = fmt.Sprintf("file size %d bytes exceeds max limit %d bytes", fileSize, w.opts.Limits.MaxFileSizeBytes)
			}
			res.HasUnsafeEntries = true
			if flags.IsSensitive {
				res.UnpreservedSensitive = append(res.UnpreservedSensitive, relPath)
			}
		}

		// Check aggregate inventory size limit
		if res.TotalBytes+fileSize > w.opts.Limits.MaxTotalBytes {
			res.Truncated = true
			res.TruncatedReason = fmt.Sprintf("exceeded total inventory bytes limit (%d bytes)", w.opts.Limits.MaxTotalBytes)
			return filepath.SkipAll
		}

		rec := FileSnapshotRecord{
			RelPath: relPath,
			State:   fileState,
			Flags:   flags,
			Size:    fileSize,
			Mode:    info.Mode(),
			ModTime: info.ModTime(),
			Error:   stabilityErr,
		}
		res.Files[relPath] = rec
		res.TotalFiles++
		res.TotalBytes += fileSize

		return nil
	}

	err = filepath.WalkDir(rootAbs, walkFn)
	res.DurationMs = time.Since(started).Milliseconds()

	if err != nil && !errors.Is(err, filepath.SkipAll) {
		return nil, fmt.Errorf("%w: walk %s failed: %w", ErrTraversalTerminated, rootAbs, err)
	}

	return res, nil
}

// WalkWorkspace is the convenience package function executing Walk on workspaceRoot.
func WalkWorkspace(ctx context.Context, workspaceRoot string, opts WalkOptions) (*WalkResult, error) {
	return NewWorkspaceWalker(opts).Walk(ctx, workspaceRoot)
}

// ApplyToSnapshot maps the WalkResult inventory and metrics onto a WorkspaceSnapshot.
func (res *WalkResult) ApplyToSnapshot(snap *WorkspaceSnapshot) {
	if snap == nil || res == nil {
		return
	}

	snap.Scope = res.Scope
	snap.DurationMs = res.DurationMs

	// Populate files map
	snap.Files = make(map[string]FileSnapshotRecord, len(res.Files))
	for k, v := range res.Files {
		snap.Files[k] = v
	}

	// Populate exclusions
	if len(res.Exclusions) > 0 {
		snap.Manifest.Exclusions = append(snap.Manifest.Exclusions, res.Exclusions...)
	}

	// Populate unpreserved sensitive files
	if len(res.UnpreservedSensitive) > 0 {
		snap.Manifest.UnpreservedSensitive = append(snap.Manifest.UnpreservedSensitive, res.UnpreservedSensitive...)
	}

	snap.Manifest.TotalFiles = res.TotalFiles
	snap.Manifest.TotalBytes = res.TotalBytes

	// Handle Truncation
	if res.Truncated {
		snap.Manifest.Truncated = true
		snap.Manifest.TruncatedReason = res.TruncatedReason
		snap.Status = SnapshotPartial
		snap.RollbackEligible = false
		snap.IneligibleReason = res.TruncatedReason
		return
	}

	// Handle Unsafe Entries
	if res.HasUnsafeEntries {
		snap.RollbackEligible = false
		snap.IneligibleReason = res.UnsafeReason
	}

	// Policy-filtered snapshots are strictly ineligible for automated rollback
	if res.Scope == ScopePolicyFiltered {
		snap.RollbackEligible = false
		if snap.IneligibleReason == "" {
			snap.IneligibleReason = "snapshot scope is policy_filtered; automated rollback requires full_workspace baseline"
		}
	} else if !res.HasUnsafeEntries && len(res.UnpreservedSensitive) == 0 {
		// Rollback remains false until Phase 3.2B/3.3 blob capture and verification completes.
		snap.RollbackEligible = false
		snap.IneligibleReason = "content blobs not yet captured (Phase 3.2B deferred)"
	}
}

func isParentEscape(rel string) bool {
	return rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// resolveDeepestPath resolves the deepest existing ancestor of p via
// filepath.EvalSymlinks and rejoins any missing trailing path components.
func resolveDeepestPath(p string) string {
	clean := filepath.Clean(p)
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return resolved
	}
	var suffix []string
	cur := clean
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return clean
		}
		suffix = append(suffix, filepath.Base(cur))
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			for i := len(suffix) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, suffix[i])
			}
			return resolved
		}
	}
}
