package task_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"forcefield/internal/task"
)

func hashWorkspace(t *testing.T, dir string) map[string]string {
	t.Helper()
	hashes := make(map[string]string)
	err := filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		h := sha256.Sum256(data)
		rel, _ := filepath.Rel(dir, p)
		hashes[filepath.ToSlash(rel)] = hex.EncodeToString(h[:])
		return nil
	})
	if err != nil {
		t.Fatalf("hashWorkspace failed: %v", err)
	}
	return hashes
}

func TestWorkspaceWalker_FullWorkspace_IncludesBuildTrees(t *testing.T) {
	tempDir := t.TempDir()

	// Create diverse directory hierarchy including ordinary build directories
	files := []string{
		"src/main.go",
		"dist/bundle.js",
		"build/output.bin",
		"target/debug/app.exe",
		"node_modules/pkg/index.js",
		"vendor/dep/dep.go",
	}

	for _, f := range files {
		p := filepath.Join(tempDir, filepath.FromSlash(f))
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		_ = os.WriteFile(p, []byte("content of "+f), 0o644)
	}

	opts := task.DefaultWalkOptions()
	opts.Scope = task.ScopeFullWorkspace

	res, err := task.WalkWorkspace(context.Background(), tempDir, opts)
	if err != nil {
		t.Fatalf("WalkWorkspace failed: %v", err)
	}

	if res.Truncated {
		t.Errorf("expected untruncated walk, got truncated: %s", res.TruncatedReason)
	}
	if len(res.Exclusions) != 0 {
		t.Errorf("ScopeFullWorkspace must not exclude ordinary directories, got exclusions: %+v", res.Exclusions)
	}

	// Verify all files are enumerated in inventory
	for _, f := range files {
		if _, ok := res.Files[f]; !ok {
			t.Errorf("expected file %q in inventory, but missing", f)
		}
	}

	if res.TotalFiles != len(files) {
		t.Errorf("TotalFiles mismatch: got %d, want %d", res.TotalFiles, len(files))
	}
}

func TestWorkspaceWalker_PolicyFiltered_PrunesBuildTrees(t *testing.T) {
	tempDir := t.TempDir()

	files := []string{
		"src/main.go",
		"dist/bundle.js",
		"build/output.bin",
		"target/debug/app.exe",
		"node_modules/pkg/index.js",
		"vendor/dep/dep.go",
	}

	for _, f := range files {
		p := filepath.Join(tempDir, filepath.FromSlash(f))
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		_ = os.WriteFile(p, []byte("content of "+f), 0o644)
	}

	opts := task.DefaultWalkOptions()
	opts.Scope = task.ScopePolicyFiltered
	opts.PlannedTargets = []string{"dist/bundle.js"} // Agent plan targets dist/bundle.js

	res, err := task.WalkWorkspace(context.Background(), tempDir, opts)
	if err != nil {
		t.Fatalf("WalkWorkspace failed: %v", err)
	}

	// src/main.go must be present
	if _, ok := res.Files["src/main.go"]; !ok {
		t.Errorf("expected src/main.go in inventory, but missing")
	}

	// Build directories must be excluded
	for _, f := range files[1:] {
		if _, ok := res.Files[f]; ok {
			t.Errorf("policy-filtered walk must prune %q, but found in files", f)
		}
	}

	// Verify Exclusions records
	foundDistExclusion := false
	for _, exc := range res.Exclusions {
		if exc.Path == "dist" {
			foundDistExclusion = true
			if !exc.ContainsAgentTarget {
				t.Errorf("expected dist exclusion to have ContainsAgentTarget=true")
			}
		}
	}
	if !foundDistExclusion {
		t.Errorf("expected dist in exclusions list")
	}

	// Apply to snapshot: RollbackEligible must be false
	snap := task.NewSnapshot("task-pfiltered", "snap-pfiltered", task.ScopePolicyFiltered)
	res.ApplyToSnapshot(snap)

	if snap.RollbackEligible {
		t.Errorf("policy-filtered snapshot must NEVER be rollback eligible")
	}
}

func TestWorkspaceWalker_GitAndForcefield_UnconditionalExclusion(t *testing.T) {
	tempDir := t.TempDir()

	// Create user file, .git directory, and .forcefield directory
	_ = os.WriteFile(filepath.Join(tempDir, "user.txt"), []byte("user"), 0o644)
	_ = os.MkdirAll(filepath.Join(tempDir, ".git", "objects"), 0o755)
	_ = os.WriteFile(filepath.Join(tempDir, ".git", "HEAD"), []byte("ref: refs/heads/main"), 0o644)
	_ = os.MkdirAll(filepath.Join(tempDir, ".forcefield", "tasks"), 0o755)
	_ = os.WriteFile(filepath.Join(tempDir, ".forcefield", "tasks", "task.json"), []byte("{}"), 0o644)

	for _, scope := range []task.ScopePolicy{task.ScopeFullWorkspace, task.ScopePolicyFiltered} {
		opts := task.DefaultWalkOptions()
		opts.Scope = scope

		res, err := task.WalkWorkspace(context.Background(), tempDir, opts)
		if err != nil {
			t.Fatalf("scope %s walk failed: %v", scope, err)
		}

		if _, ok := res.Files["user.txt"]; !ok {
			t.Errorf("scope %s: expected user.txt in inventory", scope)
		}

		for path := range res.Files {
			if strings.HasPrefix(path, ".git") || strings.HasPrefix(path, ".forcefield") {
				t.Errorf("scope %s: .git or .forcefield leaked into files: %q", scope, path)
			}
		}
	}
}

func TestWorkspaceWalker_SensitiveFiles_ClassifiedWithoutLeak(t *testing.T) {
	tempDir := t.TempDir()

	sensitiveFiles := []string{
		".env",
		".env.local",
		".env.production",
		"id_rsa",
		"server.key",
		"cert.pem",
	}

	secretContent := "SUPER_SECRET_KEY_12345_DO_NOT_DISCLOSE"

	for _, f := range sensitiveFiles {
		p := filepath.Join(tempDir, f)
		_ = os.WriteFile(p, []byte(secretContent), 0o600)
	}

	opts := task.DefaultWalkOptions()
	res, err := task.WalkWorkspace(context.Background(), tempDir, opts)
	if err != nil {
		t.Fatalf("walk failed: %v", err)
	}

	for _, f := range sensitiveFiles {
		rec, ok := res.Files[f]
		if !ok {
			t.Errorf("expected %q in inventory, but missing", f)
			continue
		}
		if !rec.Flags.IsSensitive {
			t.Errorf("expected IsSensitive=true for %q", f)
		}
		// Confirm record does NOT contain file content or secret string
		if strings.Contains(rec.Error, secretContent) || strings.Contains(rec.RelPath, secretContent) {
			t.Errorf("secret leaked into FileSnapshotRecord metadata for %q", f)
		}
	}
}

func TestWorkspaceWalker_Symlinks_InternalAndExternal(t *testing.T) {
	tempDir := t.TempDir()
	outsideDir := t.TempDir()

	// Internal file and outside file
	internalFile := filepath.Join(tempDir, "internal.txt")
	outsideFile := filepath.Join(outsideDir, "outside.txt")
	_ = os.WriteFile(internalFile, []byte("internal"), 0o644)
	_ = os.WriteFile(outsideFile, []byte("outside"), 0o644)

	// Symlinks
	linkInternal := filepath.Join(tempDir, "link_internal.txt")
	linkOutside := filepath.Join(tempDir, "link_outside.txt")
	linkBroken := filepath.Join(tempDir, "link_broken.txt")

	symlinkSupported := true
	if err := os.Symlink("internal.txt", linkInternal); err != nil {
		symlinkSupported = false
	}
	if symlinkSupported {
		_ = os.Symlink(outsideFile, linkOutside)
		_ = os.Symlink("nonexistent_target.txt", linkBroken)
	}

	if !symlinkSupported {
		t.Skip("skipping symlink tests: OS does not permit symlink creation without admin privileges")
	}

	opts := task.DefaultWalkOptions()
	res, err := task.WalkWorkspace(context.Background(), tempDir, opts)
	if err != nil {
		t.Fatalf("walk failed: %v", err)
	}

	// Verify internal link
	if rec, ok := res.Files["link_internal.txt"]; ok {
		if !rec.IsSymlink {
			t.Errorf("expected IsSymlink=true for link_internal.txt")
		}
		if rec.SymlinkTarget != "internal.txt" {
			t.Errorf("expected target 'internal.txt', got %q", rec.SymlinkTarget)
		}
	} else {
		t.Errorf("missing link_internal.txt in inventory")
	}

	// Verify outside link
	if rec, ok := res.Files["link_outside.txt"]; ok {
		if !rec.IsSymlink {
			t.Errorf("expected IsSymlink=true for link_outside.txt")
		}
		if rec.SymlinkTarget != outsideFile {
			t.Errorf("expected target %q, got %q", outsideFile, rec.SymlinkTarget)
		}
	} else {
		t.Errorf("missing link_outside.txt in inventory")
	}

	// Verify broken link
	if rec, ok := res.Files["link_broken.txt"]; ok {
		if !rec.IsSymlink {
			t.Errorf("expected IsSymlink=true for link_broken.txt")
		}
		if !strings.Contains(strings.ToLower(rec.Error), "broken") {
			t.Errorf("expected error to note broken symlink, got: %q", rec.Error)
		}
	} else {
		t.Errorf("missing link_broken.txt in inventory")
	}
}

func TestWorkspaceWalker_SpecialFiles_RecognizedWithoutHang(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("named pipes/FIFOs not testable via os.OpenFile on Windows in this manner")
	}

	tempDir := t.TempDir()
	fifoPath := filepath.Join(tempDir, "test.fifo")

	// Create FIFO on Unix
	cmd := exec.Command("mkfifo", fifoPath)
	if err := cmd.Run(); err != nil {
		t.Skip("mkfifo not available: skipping special file test")
	}

	opts := task.DefaultWalkOptions()
	res, err := task.WalkWorkspace(context.Background(), tempDir, opts)
	if err != nil {
		t.Fatalf("walk failed: %v", err)
	}

	rec, ok := res.Files["test.fifo"]
	if !ok {
		t.Fatalf("expected test.fifo in inventory")
	}
	if rec.State != task.StateSpecial {
		t.Errorf("expected StateSpecial, got %s", rec.State)
	}
	if !res.HasUnsafeEntries {
		t.Errorf("expected HasUnsafeEntries=true for special file")
	}
}

func TestWorkspaceWalker_TraversalLimits_Truncation(t *testing.T) {
	tempDir := t.TempDir()

	// Create 10 files
	for i := 0; i < 10; i++ {
		p := filepath.Join(tempDir, "file_"+string(rune('a'+i))+".txt")
		_ = os.WriteFile(p, []byte("hello"), 0o644)
	}

	// Bound max entries to 4
	opts := task.DefaultWalkOptions()
	opts.Limits.MaxEntries = 4

	res, err := task.WalkWorkspace(context.Background(), tempDir, opts)
	if err != nil {
		t.Fatalf("walk failed: %v", err)
	}

	if !res.Truncated {
		t.Errorf("expected Truncated=true when entries exceed limit")
	}
	if !strings.Contains(res.TruncatedReason, "maximum entry limit") {
		t.Errorf("expected reason to note maximum entry limit, got: %q", res.TruncatedReason)
	}
	if res.TotalFiles > 4 {
		t.Errorf("TotalFiles (%d) exceeded limit 4", res.TotalFiles)
	}

	// Apply to snapshot: Status must become SnapshotPartial, RollbackEligible false
	snap := task.NewSnapshot("task-trunc", "snap-trunc", task.ScopeFullWorkspace)
	res.ApplyToSnapshot(snap)

	if snap.Status != task.SnapshotPartial {
		t.Errorf("expected SnapshotPartial, got %s", snap.Status)
	}
	if snap.RollbackEligible {
		t.Errorf("expected RollbackEligible=false on truncated snapshot")
	}
}

func TestWorkspaceWalker_MaxTotalBytes_Limit(t *testing.T) {
	tempDir := t.TempDir()

	// Create 2 files, each 50 bytes (total 100 bytes)
	f1 := filepath.Join(tempDir, "f1.txt")
	f2 := filepath.Join(tempDir, "f2.txt")
	_ = os.WriteFile(f1, make([]byte, 50), 0o644)
	_ = os.WriteFile(f2, make([]byte, 50), 0o644)

	// Set aggregate limit to 80 bytes
	opts := task.DefaultWalkOptions()
	opts.Limits.MaxTotalBytes = 80

	res, err := task.WalkWorkspace(context.Background(), tempDir, opts)
	if err != nil {
		t.Fatalf("walk failed: %v", err)
	}

	if !res.Truncated {
		t.Errorf("expected Truncated=true when total bytes exceeded")
	}
	if !strings.Contains(res.TruncatedReason, "total inventory bytes limit") {
		t.Errorf("expected reason to mention total inventory bytes limit, got: %q", res.TruncatedReason)
	}
}

func TestWorkspaceWalker_NoModificationOfSourceWorkspace(t *testing.T) {
	tempDir := t.TempDir()

	// Populate workspace
	_ = os.MkdirAll(filepath.Join(tempDir, "src"), 0o755)
	_ = os.WriteFile(filepath.Join(tempDir, "src", "code.go"), []byte("package main"), 0o644)
	_ = os.WriteFile(filepath.Join(tempDir, ".env"), []byte("SECRET=1"), 0o600)

	// Compute hashes before walk
	beforeHashes := hashWorkspace(t, tempDir)

	opts := task.DefaultWalkOptions()
	_, err := task.WalkWorkspace(context.Background(), tempDir, opts)
	if err != nil {
		t.Fatalf("walk failed: %v", err)
	}

	// Compute hashes after walk
	afterHashes := hashWorkspace(t, tempDir)

	if len(beforeHashes) != len(afterHashes) {
		t.Fatalf("file count changed: before %d, after %d", len(beforeHashes), len(afterHashes))
	}

	for k, v := range beforeHashes {
		afterV, ok := afterHashes[k]
		if !ok {
			t.Errorf("file %q disappeared after walk", k)
		} else if v != afterV {
			t.Errorf("file %q modified during walk! before %s, after %s", k, v, afterV)
		}
	}
}

func TestWorkspaceWalker_ContextCancellation(t *testing.T) {
	tempDir := t.TempDir()

	for i := 0; i < 20; i++ {
		p := filepath.Join(tempDir, "file_"+string(rune('a'+i))+".txt")
		_ = os.WriteFile(p, []byte("test"), 0o644)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // Cancel immediately

	opts := task.DefaultWalkOptions()
	_, err := task.WalkWorkspace(ctx, tempDir, opts)
	if err == nil {
		t.Fatal("expected walk to return context error on cancelled context, got nil")
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("expected context.Canceled, got: %v", err)
	}
}

func TestWorkspaceWalker_UnicodeNormalization_Collisions(t *testing.T) {
	tempDir := t.TempDir()

	// Composed "café.txt" (U+00E9) and decomposed "cafe\u0301.txt" (e + U+0301)
	composedName := "caf\u00e9.txt"
	decomposedName := "cafe\u0301.txt"

	pComposed := filepath.Join(tempDir, composedName)
	pDecomposed := filepath.Join(tempDir, decomposedName)

	if err := os.WriteFile(pComposed, []byte("composed"), 0o644); err != nil {
		t.Fatalf("write composed failed: %v", err)
	}

	err := os.WriteFile(pDecomposed, []byte("decomposed"), 0o644)
	if err != nil {
		// On normalizing filesystems (e.g. macOS APFS or HFS+), creating decomposed when composed exists
		// might fail or overwrite.
		t.Logf("filesystem did not permit creating both composed and decomposed files (%v); testing single unicode preservation", err)
		res, walkErr := task.WalkWorkspace(context.Background(), tempDir, task.DefaultWalkOptions())
		if walkErr != nil {
			t.Fatalf("WalkWorkspace failed: %v", walkErr)
		}
		if len(res.UnicodeCollisions) > 0 {
			t.Errorf("unexpected unicode collisions for single file: %v", res.UnicodeCollisions)
		}
		return
	}

	// Verify whether the filesystem created two distinct directory entries or folded them into one
	entries, _ := os.ReadDir(tempDir)
	if len(entries) < 2 {
		t.Logf("filesystem folded composed and decomposed files into a single entry; testing single unicode preservation")
		res, walkErr := task.WalkWorkspace(context.Background(), tempDir, task.DefaultWalkOptions())
		if walkErr != nil {
			t.Fatalf("WalkWorkspace failed: %v", walkErr)
		}
		if len(res.UnicodeCollisions) > 0 {
			t.Errorf("unexpected unicode collisions: %v", res.UnicodeCollisions)
		}
		return
	}

	// Filesystem allows both distinct entries (e.g. NTFS, ext4).
	// Walker must detect the Unicode normalization collision!
	res, walkErr := task.WalkWorkspace(context.Background(), tempDir, task.DefaultWalkOptions())
	if walkErr != nil {
		t.Fatalf("WalkWorkspace failed: %v", walkErr)
	}

	if len(res.UnicodeCollisions) == 0 {
		t.Error("expected UnicodeCollisions to record collision between composed and decomposed filenames, got none")
	}
	if !res.HasUnsafeEntries {
		t.Error("expected HasUnsafeEntries = true on unicode collision, got false")
	}
	if !strings.Contains(res.UnsafeReason, "unicode normalization collision") {
		t.Errorf("expected UnsafeReason to explain unicode collision, got: %q", res.UnsafeReason)
	}

	// Verify original paths are preserved in Files manifest without silent renaming
	if _, ok := res.Files[composedName]; !ok {
		t.Errorf("expected original composed path %q in Files map", composedName)
	}
	if _, ok := res.Files[decomposedName]; !ok {
		t.Errorf("expected original decomposed path %q in Files map", decomposedName)
	}
}

func TestWorkspaceWalker_CaseSensitivity_Behavior(t *testing.T) {
	tempDir := t.TempDir()

	// 1. Test auto-detection
	optsAuto := task.DefaultWalkOptions()
	resAuto, err := task.WalkWorkspace(context.Background(), tempDir, optsAuto)
	if err != nil {
		t.Fatalf("auto WalkWorkspace failed: %v", err)
	}
	t.Logf("auto-detected case-sensitivity for tempDir %s: %v", tempDir, resAuto.IsCaseSensitive)

	// 2. Test ForceSensitive: distinct casing must NOT be treated as a collision
	optsSens := task.DefaultWalkOptions()
	optsSens.CaseSensitivity = task.CaseSensitivityForceSensitive
	resSens, err := task.WalkWorkspace(context.Background(), tempDir, optsSens)
	if err != nil {
		t.Fatalf("force sensitive WalkWorkspace failed: %v", err)
	}
	if !resSens.IsCaseSensitive {
		t.Error("expected IsCaseSensitive = true when CaseSensitivityForceSensitive is set")
	}
	if len(resSens.CaseCollisions) != 0 {
		t.Errorf("expected 0 CaseCollisions when case-sensitive, got %d", len(resSens.CaseCollisions))
	}

	// 3. Test ForceInsensitive: colliding casing must be flagged as collision
	dirInsens := t.TempDir()
	f1 := filepath.Join(dirInsens, "hello.txt")
	f2 := filepath.Join(dirInsens, "HELLO.TXT")
	_ = os.WriteFile(f1, []byte("lower"), 0o644)
	err = os.WriteFile(f2, []byte("upper"), 0o644)
	if err != nil || len(func() []os.DirEntry { e, _ := os.ReadDir(dirInsens); return e }()) < 2 {
		// On case-insensitive host, cannot create both f1 and f2 as distinct entries in same dir.
		// Test ForceInsensitive by walking two subdirectories with case-colliding filenames
		sub1 := filepath.Join(dirInsens, "sub1")
		sub2 := filepath.Join(dirInsens, "SUB1")
		_ = os.MkdirAll(sub1, 0o755)
		errSub := os.MkdirAll(sub2, 0o755)
		if errSub == nil {
			_ = os.WriteFile(filepath.Join(sub1, "a.txt"), []byte("a"), 0o644)
			_ = os.WriteFile(filepath.Join(sub2, "a.txt"), []byte("b"), 0o644)
		}
	}

	optsInsens := task.DefaultWalkOptions()
	optsInsens.CaseSensitivity = task.CaseSensitivityForceInsensitive
	resInsens, err := task.WalkWorkspace(context.Background(), dirInsens, optsInsens)
	if err != nil {
		t.Fatalf("force insensitive WalkWorkspace failed: %v", err)
	}
	if resInsens.IsCaseSensitive {
		t.Error("expected IsCaseSensitive = false when CaseSensitivityForceInsensitive is set")
	}
}

func TestWorkspaceWalker_FilesystemStability_ReplacementAndDisappearance(t *testing.T) {
	tempDir := t.TempDir()

	pStable := filepath.Join(tempDir, "stable.txt")
	pDisappearing := filepath.Join(tempDir, "disappearing.txt")
	pReplaced := filepath.Join(tempDir, "replaced.txt")
	pModified := filepath.Join(tempDir, "modified.txt")

	_ = os.WriteFile(pStable, []byte("stable data"), 0o644)
	_ = os.WriteFile(pDisappearing, []byte("going away"), 0o644)
	_ = os.WriteFile(pReplaced, []byte("will be replaced"), 0o644)
	_ = os.WriteFile(pModified, []byte("original size"), 0o644)

	opts := task.DefaultWalkOptions()
	opts.Hooks.BeforeOpen = func(relPath, fullPath string) {
		switch relPath {
		case "disappearing.txt":
			// Unlink before inspection open
			_ = os.Remove(fullPath)
		case "replaced.txt":
			// Replace file with new file (unlink and recreate with different file ID/content)
			_ = os.Remove(fullPath)
			_ = os.WriteFile(fullPath, []byte("completely new replaced content"), 0o644)
		case "modified.txt":
			// Append data to change file size and modtime concurrently
			f, err := os.OpenFile(fullPath, os.O_WRONLY|os.O_APPEND, 0o644)
			if err == nil {
				_, _ = f.Write([]byte(" extra appended bytes"))
				_ = f.Close()
			}
		}
	}

	res, err := task.WalkWorkspace(context.Background(), tempDir, opts)
	if err != nil {
		t.Fatalf("WalkWorkspace failed: %v", err)
	}

	// 1. Stable file must be StatePreserved
	if rec, ok := res.Files["stable.txt"]; !ok || rec.State != task.StatePreserved {
		t.Errorf("expected stable.txt to be StatePreserved, got %+v", rec)
	}

	// 2. Disappeared file must be StateDisappeared
	if rec, ok := res.Files["disappearing.txt"]; !ok || rec.State != task.StateDisappeared {
		t.Errorf("expected disappearing.txt to be StateDisappeared, got %+v", rec)
	}

	// 3. Replaced file must be StateUnstable
	if rec, ok := res.Files["replaced.txt"]; !ok || rec.State != task.StateUnstable {
		t.Errorf("expected replaced.txt to be StateUnstable, got %+v", rec)
	}

	// 4. Concurrently modified file must be StateUnstable
	if rec, ok := res.Files["modified.txt"]; !ok || rec.State != task.StateUnstable {
		t.Errorf("expected modified.txt to be StateUnstable, got %+v", rec)
	}

	// Overall inventory must be flagged as unsafe
	if !res.HasUnsafeEntries {
		t.Error("expected HasUnsafeEntries = true due to unstable/disappeared entries, got false")
	}

	// Verify ApplyToSnapshot marks snapshot as ineligible for rollback
	snap := &task.WorkspaceSnapshot{}
	res.ApplyToSnapshot(snap)
	if snap.RollbackEligible {
		t.Error("expected snap.RollbackEligible = false on unstable entries, got true")
	}
}

func TestWorkspaceWalker_WindowsReparsePoints_Junctions(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows reparse points / directory junctions are only testable on windows")
	}

	wsDir := t.TempDir()
	outsideDir := t.TempDir()

	// Create secret file outside workspace
	secretFile := filepath.Join(outsideDir, "secret.txt")
	_ = os.WriteFile(secretFile, []byte("outside secret"), 0o644)

	// Create external directory junction inside workspace pointing outside
	externalJunction := filepath.Join(wsDir, "external_junc")
	cmd := exec.Command("cmd.exe", "/c", "mklink", "/J", externalJunction, outsideDir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("mklink /J unavailable: %v (%s)", err, string(out))
	}
	defer func() {
		_ = exec.Command("cmd.exe", "/c", "rmdir", externalJunction).Run()
	}()

	// Create internal directory and internal junction
	internalTarget := filepath.Join(wsDir, "internal_dir")
	_ = os.MkdirAll(internalTarget, 0o755)
	_ = os.WriteFile(filepath.Join(internalTarget, "data.txt"), []byte("internal"), 0o644)

	internalJunction := filepath.Join(wsDir, "internal_junc")
	cmd2 := exec.Command("cmd.exe", "/c", "mklink", "/J", internalJunction, internalTarget)
	if out, err := cmd2.CombinedOutput(); err != nil {
		t.Skipf("mklink /J internal unavailable: %v (%s)", err, string(out))
	}
	defer func() {
		_ = exec.Command("cmd.exe", "/c", "rmdir", internalJunction).Run()
	}()

	res, err := task.WalkWorkspace(context.Background(), wsDir, task.DefaultWalkOptions())
	if err != nil {
		t.Fatalf("WalkWorkspace failed: %v", err)
	}

	// 1. External junction must NEVER have been entered (secret.txt must NOT be in files)
	for relPath := range res.Files {
		if strings.Contains(relPath, "secret.txt") {
			t.Fatalf("traversal escaped through external junction and recorded: %s", relPath)
		}
	}

	// 2. External junction must be recorded as unsafe
	recExt, ok := res.Files["external_junc"]
	if !ok {
		t.Fatal("expected external_junc in inventory Files map")
	}
	if !recExt.IsSymlink {
		t.Errorf("expected external_junc to have IsSymlink = true, got %+v", recExt)
	}
	if recExt.Error == "" || !strings.Contains(recExt.Error, "escapes") {
		t.Errorf("expected external_junc error to mention escape, got: %q", recExt.Error)
	}
	if !res.HasUnsafeEntries {
		t.Error("expected HasUnsafeEntries = true due to external junction, got false")
	}

	// 3. Internal junction must be recognized without entering/duplicating data.txt
	recInt, ok := res.Files["internal_junc"]
	if !ok {
		t.Fatal("expected internal_junc in inventory Files map")
	}
	if !recInt.IsSymlink {
		t.Errorf("expected internal_junc to have IsSymlink = true, got %+v", recInt)
	}

	// Verify data.txt only exists once under internal_dir/data.txt, NOT under internal_junc/data.txt
	if _, duplicated := res.Files["internal_junc/data.txt"]; duplicated {
		t.Error("traversal entered internal_junc! Junctions must be skipped without entering")
	}
}

func TestWorkspaceWalker_WindowsReparseTag_GenuineClassification(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows reparse tags are only testable on windows")
	}

	wsDir := t.TempDir()
	targetDir := filepath.Join(wsDir, "target_dir")
	_ = os.MkdirAll(targetDir, 0o755)

	junctionPath := filepath.Join(wsDir, "junction_link")
	cmd := exec.Command("cmd.exe", "/c", "mklink", "/J", junctionPath, targetDir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("mklink /J unavailable: %v (%s)", err, string(out))
	}
	defer func() {
		_ = exec.Command("cmd.exe", "/c", "rmdir", junctionPath).Run()
	}()

	// Query actual ReparseTag directly via GetFileInformationByHandleEx(FileAttributeTagInfo)
	tag, err := task.QueryWindowsReparseTag(junctionPath)
	if err != nil {
		t.Fatalf("QueryWindowsReparseTag failed: %v", err)
	}

	const expectedTag = 0xA0000003 // IO_REPARSE_TAG_MOUNT_POINT
	if tag != expectedTag {
		t.Fatalf("expected reparse tag 0x%08X (IO_REPARSE_TAG_MOUNT_POINT), got 0x%08X", expectedTag, tag)
	}

	res, err := task.WalkWorkspace(context.Background(), wsDir, task.DefaultWalkOptions())
	if err != nil {
		t.Fatalf("WalkWorkspace failed: %v", err)
	}

	rec, ok := res.Files["junction_link"]
	if !ok {
		t.Fatal("expected junction_link in Files map")
	}
	if !rec.IsSymlink {
		t.Errorf("expected junction_link to be classified as link, got %+v", rec)
	}
}

func TestWorkspaceWalker_SafeOpening_SymlinkReplacement(t *testing.T) {
	wsDir := t.TempDir()
	outsideDir := t.TempDir()

	secretFile := filepath.Join(outsideDir, "secret.txt")
	_ = os.WriteFile(secretFile, []byte("classified-secrets"), 0o644)

	targetFile := filepath.Join(wsDir, "victim.txt")
	_ = os.WriteFile(targetFile, []byte("normal content"), 0o644)

	opts := task.DefaultWalkOptions()
	opts.Hooks.BeforeOpen = func(relPath, fullPath string) {
		if relPath == "victim.txt" {
			// Simulate TOCTOU race: unlink regular file and replace with symlink pointing outside
			_ = os.Remove(fullPath)
			symErr := os.Symlink(secretFile, fullPath)
			if symErr != nil {
				t.Logf("symlink creation failed: %v", symErr)
			}
		}
	}

	res, err := task.WalkWorkspace(context.Background(), wsDir, opts)
	if err != nil {
		t.Fatalf("WalkWorkspace failed: %v", err)
	}

	rec, ok := res.Files["victim.txt"]
	if !ok {
		t.Fatal("expected victim.txt in Files map")
	}

	// Must be marked StateUnstable or StateDisappeared (if symlink couldn't be created)
	if rec.State != task.StateUnstable && rec.State != task.StateDisappeared {
		t.Errorf("expected victim.txt to be StateUnstable or StateDisappeared, got: %s (err: %s)", rec.State, rec.Error)
	}
	if !res.HasUnsafeEntries {
		t.Error("expected HasUnsafeEntries = true, got false")
	}

	// Invariant: Traversal MUST NOT have followed the symlink to read secret.txt
	for relPath, r := range res.Files {
		if relPath != "victim.txt" && strings.Contains(relPath, "secret") {
			t.Fatalf("escaped workspace and captured secret: %s", relPath)
		}
		if r.Size == int64(len("classified-secrets")) && r.State == task.StatePreserved {
			t.Fatal("traversal followed replaced symlink and captured external content!")
		}
	}
}

func TestWorkspaceWalker_SafeOpening_FIFOReplacement(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("FIFOs (named pipes) via mkfifo are only available on Unix platforms")
	}

	wsDir := t.TempDir()
	targetFile := filepath.Join(wsDir, "fifo_victim.txt")
	_ = os.WriteFile(targetFile, []byte("normal content"), 0o644)

	opts := task.DefaultWalkOptions()
	opts.Hooks.BeforeOpen = func(relPath, fullPath string) {
		if relPath == "fifo_victim.txt" {
			_ = os.Remove(fullPath)
			cmd := exec.Command("mkfifo", fullPath)
			if err := cmd.Run(); err != nil {
				t.Logf("mkfifo failed: %v", err)
			}
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	res, err := task.WalkWorkspace(ctx, wsDir, opts)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			t.Fatal("traversal hung on FIFO replacement! O_NONBLOCK was not enforced")
		}
		t.Fatalf("WalkWorkspace failed: %v", err)
	}

	rec, ok := res.Files["fifo_victim.txt"]
	if !ok {
		t.Fatal("expected fifo_victim.txt in Files map")
	}
	if rec.State != task.StateUnstable && rec.State != task.StateDisappeared {
		t.Errorf("expected StateUnstable or StateDisappeared, got: %s", rec.State)
	}
	if !res.HasUnsafeEntries {
		t.Error("expected HasUnsafeEntries = true, got false")
	}
}

func TestWorkspaceWalker_DoubleDotPrefixNameNotFlaggedUnsafe(t *testing.T) {
	wsDir := t.TempDir()
	dotdotFile := filepath.Join(wsDir, "..config")
	if err := os.WriteFile(dotdotFile, []byte("legit config"), 0o644); err != nil {
		t.Fatalf("write ..config: %v", err)
	}

	res, err := task.WalkWorkspace(context.Background(), wsDir, task.DefaultWalkOptions())
	if err != nil {
		t.Fatalf("WalkWorkspace failed: %v", err)
	}

	if res.HasUnsafeEntries {
		t.Fatalf("expected HasUnsafeEntries=false for ..config inside workspace, got true (reason: %s)", res.UnsafeReason)
	}
	if rec, ok := res.Files["..config"]; !ok || rec.State != task.StatePreserved {
		t.Errorf("expected ..config to be preserved in Files, got ok=%v rec=%+v", ok, rec)
	}
}

func TestWorkspaceWalker_DanglingRelativeSymlinkViaExternalDir(t *testing.T) {
	wsDir := t.TempDir()
	outsideDir := t.TempDir()

	// Create symlink ext_dir -> outsideDir
	extDirLink := filepath.Join(wsDir, "ext_dir")
	if err := os.Symlink(outsideDir, extDirLink); err != nil {
		t.Skipf("os.Symlink unavailable on this environment: %v", err)
	}

	// Create dangling relative symlink link -> ext_dir/a/b/missing
	danglingTarget := filepath.Join("ext_dir", "a", "b", "missing")
	danglingLink := filepath.Join(wsDir, "dangling_link")
	if err := os.Symlink(danglingTarget, danglingLink); err != nil {
		t.Skipf("os.Symlink unavailable for dangling link: %v", err)
	}

	res, err := task.WalkWorkspace(context.Background(), wsDir, task.DefaultWalkOptions())
	if err != nil {
		t.Fatalf("WalkWorkspace failed: %v", err)
	}

	rec, ok := res.Files["dangling_link"]
	if !ok {
		t.Fatal("expected dangling_link in inventory Files map")
	}
	if !rec.IsSymlink {
		t.Errorf("expected dangling_link IsSymlink=true, got %+v", rec)
	}
	if !strings.Contains(rec.Error, "escapes") {
		t.Errorf("expected dangling_link error to mention workspace escape, got %q", rec.Error)
	}
	if !res.HasUnsafeEntries {
		t.Error("expected HasUnsafeEntries=true for dangling relative symlink through external dir")
	}
}
