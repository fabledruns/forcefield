package task_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"forcefield/internal/task"
)

func TestVerificationFreshness_TargetModificationDrivesProgress(t *testing.T) {
	store, _ := newTestStore(t)
	pt := task.NewTask("test", "test objective")
	pt.Steps = append(pt.Steps, task.PlanStep{
		ID:          "s1",
		Title:       "implement feature",
		Intent:      task.IntentImplementation,
		Status:      task.StepRunning,
		TargetFiles: []string{"pkg/core.go"},
	})
	if err := store.Save(pt); err != nil {
		t.Fatalf("save task: %v", err)
	}

	evidence := task.TurnEvidence{
		FilesModified: map[string]string{
			"pkg/core.go": strings.Repeat("a", 64),
		},
	}
	now := time.Now()

	assessment, updated, applied, err := store.EvaluateAndRecordAssessment(
		context.Background(),
		pt.ID,
		"s1",
		"run-1:turn-1",
		task.IntentImplementation,
		evidence,
		now,
	)
	if err != nil || !applied {
		t.Fatalf("evaluation failed: %v, applied: %v", err, applied)
	}
	if assessment.Verdict != task.VerdictProgress {
		t.Fatalf("verdict = %v, want VerdictProgress", assessment.Verdict)
	}
	s := updated.FindStep("s1")
	if s.Progress.StallStreak != 0 {
		t.Errorf("stall streak = %d, want 0", s.Progress.StallStreak)
	}
}

func TestVerificationFreshness_UnrelatedModificationStallsWithDiagnosticFiles(t *testing.T) {
	store, _ := newTestStore(t)
	pt := task.NewTask("test", "test objective")
	pt.Steps = append(pt.Steps, task.PlanStep{
		ID:          "s1",
		Title:       "implement feature",
		Intent:      task.IntentImplementation,
		Status:      task.StepRunning,
		TargetFiles: []string{"pkg/core.go"},
	})
	if err := store.Save(pt); err != nil {
		t.Fatalf("save task: %v", err)
	}

	// Model modified unrelated file docs/readme.md, but NOT pkg/core.go
	evidence := task.TurnEvidence{
		FilesModified: map[string]string{
			"docs/readme.md": strings.Repeat("b", 64),
		},
	}
	now := time.Now()

	assessment, updated, applied, err := store.EvaluateAndRecordAssessment(
		context.Background(),
		pt.ID,
		"s1",
		"run-1:turn-1",
		task.IntentImplementation,
		evidence,
		now,
	)
	if err != nil || !applied {
		t.Fatalf("evaluation failed: %v, applied: %v", err, applied)
	}
	if assessment.Verdict != task.VerdictStalled {
		t.Fatalf("verdict = %v, want VerdictStalled", assessment.Verdict)
	}
	if len(assessment.DiagnosticFiles) != 1 || assessment.DiagnosticFiles[0] != "docs/readme.md" {
		t.Errorf("diagnostic files = %v, want [docs/readme.md]", assessment.DiagnosticFiles)
	}
	s := updated.FindStep("s1")
	if s.Progress.StallStreak != 1 {
		t.Errorf("stall streak = %d, want 1", s.Progress.StallStreak)
	}
}

func TestVerificationFreshness_MissingTargetDeclarations_Stalls(t *testing.T) {
	store, _ := newTestStore(t)
	pt := task.NewTask("test", "test objective")
	pt.Steps = append(pt.Steps, task.PlanStep{
		ID:     "s1",
		Title:  "implement feature without declared targets",
		Intent: task.IntentImplementation,
		Status: task.StepRunning,
		// TargetFiles is empty
	})
	if err := store.Save(pt); err != nil {
		t.Fatalf("save task: %v", err)
	}

	evidence := task.TurnEvidence{
		FilesModified: map[string]string{
			"pkg/core.go": strings.Repeat("c", 64),
		},
	}

	assessment, updated, applied, err := store.EvaluateAndRecordAssessment(
		context.Background(),
		pt.ID,
		"s1",
		"run-1:turn-1",
		task.IntentImplementation,
		evidence,
		time.Now(),
	)
	if err != nil || !applied {
		t.Fatalf("evaluation failed: %v, applied: %v", err, applied)
	}
	if assessment.Verdict != task.VerdictStalled {
		t.Fatalf("verdict = %v, want VerdictStalled", assessment.Verdict)
	}
	if !strings.Contains(assessment.Reason, "missing target declarations") {
		t.Errorf("expected reason to mention missing target declarations, got: %q", assessment.Reason)
	}
	s := updated.FindStep("s1")
	if s.Progress.StallStreak != 1 {
		t.Errorf("stall streak = %d, want 1", s.Progress.StallStreak)
	}
}

func TestVerificationFreshness_InvalidTargetDeclaration_Stalls(t *testing.T) {
	store, _ := newTestStore(t)
	pt := task.NewTask("test", "test objective")
	pt.Steps = append(pt.Steps, task.PlanStep{
		ID:          "s1",
		Title:       "implement feature with invalid traversal target",
		Intent:      task.IntentImplementation,
		Status:      task.StepRunning,
		TargetFiles: []string{"../escape.go"},
	})
	if err := store.Save(pt); err != nil {
		t.Fatalf("save task: %v", err)
	}

	evidence := task.TurnEvidence{
		FilesModified: map[string]string{
			"pkg/core.go": strings.Repeat("d", 64),
		},
	}

	assessment, _, _, err := store.EvaluateAndRecordAssessment(
		context.Background(),
		pt.ID,
		"s1",
		"run-1:turn-1",
		task.IntentImplementation,
		evidence,
		time.Now(),
	)
	if err != nil {
		t.Fatalf("evaluation failed: %v", err)
	}
	if assessment.Verdict != task.VerdictStalled {
		t.Fatalf("verdict = %v, want VerdictStalled for invalid target", assessment.Verdict)
	}
	if !strings.Contains(assessment.Reason, "invalid declared target file") {
		t.Errorf("expected reason to mention invalid declared target file, got: %q", assessment.Reason)
	}
}

func TestVerificationFreshness_TargetChangeInvalidatesVerification(t *testing.T) {
	store, _ := newTestStore(t)
	wsDir := t.TempDir()

	targetRel := filepath.Join("pkg", "service.go")
	targetAbs := filepath.Join(wsDir, targetRel)
	if err := os.MkdirAll(filepath.Dir(targetAbs), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(targetAbs, []byte("package pkg\nv1\n"), 0644); err != nil {
		t.Fatal(err)
	}

	pt := task.NewTask("test", "test objective")
	pt.Steps = append(pt.Steps, task.PlanStep{
		ID:          "v1",
		Title:       "verify service",
		Intent:      task.IntentVerification,
		Status:      task.StepRunning,
		TargetFiles: []string{"pkg/service.go"},
		Evidence: task.StepEvidence{
			VerificationCmd: []string{"go", "test", "./pkg/..."},
		},
	})
	if err := store.Save(pt); err != nil {
		t.Fatalf("save task: %v", err)
	}

	// 1. Authorized verification succeeds and completes step
	evidence := task.TurnEvidence{
		Verification: task.VerificationExecution{
			Executed:    true,
			Command:     "go test ./pkg/...",
			Args:        []string{"go", "test", "./pkg/..."},
			HasExitCode: true,
			ExitCode:    0,
			Output:      "ok  \tpkg\t0.005s\nPASS",
		},
	}

	now := time.Now()
	assessment, updated, applied, err := store.EvaluateAndRecordAssessment(
		context.Background(),
		pt.ID,
		"v1",
		"run-1:v1:turn:1",
		task.IntentVerification,
		evidence,
		now,
		wsDir,
	)
	if err != nil || !applied {
		t.Fatalf("verification turn 1 failed: %v, applied: %v", err, applied)
	}
	if assessment.Verdict != task.VerdictProgress {
		t.Fatalf("turn 1 verdict = %v, want VerdictProgress", assessment.Verdict)
	}
	s := updated.FindStep("v1")
	if s.Status != task.StepComplete {
		t.Fatalf("step status = %v, want StepComplete", s.Status)
	}
	initialHash, ok := s.Evidence.FileHashes["pkg/service.go"]
	if !ok || initialHash == "" {
		t.Fatalf("expected hash for pkg/service.go, got: %v", s.Evidence.FileHashes)
	}

	// 2. Unrelated file modified -> verification must NOT be invalidated!
	unrelatedAbs := filepath.Join(wsDir, "docs", "notes.md")
	if err := os.MkdirAll(filepath.Dir(unrelatedAbs), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unrelatedAbs, []byte("some notes\n"), 0644); err != nil {
		t.Fatal(err)
	}

	_, updatedUnrelated, _, err := store.EvaluateAndRecordAssessment(
		context.Background(),
		pt.ID,
		"v1",
		"run-1:v1:turn:2",
		task.IntentVerification,
		task.TurnEvidence{
			FilesModified: map[string]string{"docs/notes.md": strings.Repeat("1", 64)},
		},
		now.Add(time.Second),
		wsDir,
	)
	if err != nil {
		t.Fatalf("turn 2 evaluation failed: %v", err)
	}
	sUnrelated := updatedUnrelated.FindStep("v1")
	if sUnrelated.Status != task.StepComplete {
		t.Errorf("step status = %v, want StepComplete (unrelated file must not invalidate)", sUnrelated.Status)
	}

	// 3. Relevant target file is modified on disk -> verification MUST be invalidated!
	if err := os.WriteFile(targetAbs, []byte("package pkg\nv2 changed!\n"), 0644); err != nil {
		t.Fatal(err)
	}

	_, updatedInvalidated, _, err := store.EvaluateAndRecordAssessment(
		context.Background(),
		pt.ID,
		"v1",
		"run-1:v1:turn:3",
		task.IntentVerification,
		task.TurnEvidence{
			FilesVisited: []string{"pkg/service.go"},
		},
		now.Add(2*time.Second),
		wsDir,
	)
	if err != nil {
		t.Fatalf("turn 3 evaluation failed: %v", err)
	}
	sInvalidated := updatedInvalidated.FindStep("v1")
	if sInvalidated.Status != task.StepRunning {
		t.Errorf("step status = %v, want StepRunning (invalidated)", sInvalidated.Status)
	}
	if len(sInvalidated.Evidence.FileHashes) != 0 {
		t.Errorf("file hashes should be cleared upon invalidation, got: %v", sInvalidated.Evidence.FileHashes)
	}
	if sInvalidated.Evidence.VerificationExit != -1 {
		t.Errorf("verification exit should be reset to -1, got: %d", sInvalidated.Evidence.VerificationExit)
	}
	if !strings.Contains(sInvalidated.Progress.LastReason, "verification invalidated") {
		t.Errorf("last reason should explain invalidation, got: %q", sInvalidated.Progress.LastReason)
	}

	// Verify historical verification record was preserved
	if len(sInvalidated.Evidence.HistoricalVerifications) != 1 {
		t.Fatalf("expected 1 historical verification record, got %d", len(sInvalidated.Evidence.HistoricalVerifications))
	}
	hist := sInvalidated.Evidence.HistoricalVerifications[0]
	if hist.CompletedAt.IsZero() {
		t.Errorf("expected non-zero CompletedAt in historical record")
	}
	if hist.InvalidatedAt.IsZero() {
		t.Errorf("expected non-zero InvalidatedAt in historical record")
	}
	if !strings.Contains(hist.InvalidReason, "relevant target file") {
		t.Errorf("unexpected historical InvalidReason: %q", hist.InvalidReason)
	}
	if hist.VerificationExit != 0 {
		t.Errorf("historical VerificationExit = %d, want 0", hist.VerificationExit)
	}
	if hist.VerificationOut != "ok  \tpkg\t0.005s\nPASS" {
		t.Errorf("historical VerificationOut = %q, want PASS output", hist.VerificationOut)
	}
	if hist.FileHashes["pkg/service.go"] != initialHash {
		t.Errorf("historical FileHashes = %v, want %s", hist.FileHashes, initialHash)
	}
	if hist.ExecutedCmd != "go test ./pkg/..." {
		t.Errorf("historical ExecutedCmd = %q, want go test ./pkg/...", hist.ExecutedCmd)
	}
}

func TestVerificationFreshness_MissingTargetFileFailsClosed(t *testing.T) {
	store, _ := newTestStore(t)
	wsDir := t.TempDir()

	// pkg/missing.go does NOT exist in wsDir
	pt := task.NewTask("test", "test objective")
	pt.Steps = append(pt.Steps, task.PlanStep{
		ID:          "v1",
		Title:       "verify missing target",
		Intent:      task.IntentVerification,
		Status:      task.StepRunning,
		TargetFiles: []string{"pkg/missing.go"},
		Evidence: task.StepEvidence{
			VerificationCmd: []string{"go", "test", "./..."},
		},
	})
	if err := store.Save(pt); err != nil {
		t.Fatalf("save task: %v", err)
	}

	evidence := task.TurnEvidence{
		Verification: task.VerificationExecution{
			Executed:    true,
			Command:     "go test ./...",
			Args:        []string{"go", "test", "./..."},
			HasExitCode: true,
			ExitCode:    0,
			Output:      "PASS",
		},
	}

	assessment, updated, applied, err := store.EvaluateAndRecordAssessment(
		context.Background(),
		pt.ID,
		"v1",
		"run-1:turn-1",
		task.IntentVerification,
		evidence,
		time.Now(),
		wsDir,
	)
	if err != nil || !applied {
		t.Fatalf("eval failed: %v, applied: %v", err, applied)
	}
	if assessment.Verdict != task.VerdictStalled {
		t.Errorf("verdict = %v, want VerdictStalled when target file is missing", assessment.Verdict)
	}
	s := updated.FindStep("v1")
	if s.Status == task.StepComplete {
		t.Errorf("step must not be complete when target file cannot be hashed")
	}
}

func TestVerificationFreshness_SensitiveTargetFileFailsClosed(t *testing.T) {
	store, _ := newTestStore(t)
	wsDir := t.TempDir()

	// .env exists, but is sensitive
	if err := os.WriteFile(filepath.Join(wsDir, ".env"), []byte("SECRET=foo\n"), 0600); err != nil {
		t.Fatal(err)
	}

	pt := task.NewTask("test", "test objective")
	pt.Steps = append(pt.Steps, task.PlanStep{
		ID:          "v1",
		Title:       "verify sensitive target",
		Intent:      task.IntentVerification,
		Status:      task.StepRunning,
		TargetFiles: []string{".env"},
		Evidence: task.StepEvidence{
			VerificationCmd: []string{"go", "test", "./..."},
		},
	})
	if err := store.Save(pt); err != nil {
		t.Fatalf("save task: %v", err)
	}

	evidence := task.TurnEvidence{
		Verification: task.VerificationExecution{
			Executed:    true,
			Command:     "go test ./...",
			Args:        []string{"go", "test", "./..."},
			HasExitCode: true,
			ExitCode:    0,
			Output:      "PASS",
		},
	}

	assessment, updated, applied, err := store.EvaluateAndRecordAssessment(
		context.Background(),
		pt.ID,
		"v1",
		"run-1:turn-1",
		task.IntentVerification,
		evidence,
		time.Now(),
		wsDir,
	)
	if err != nil || !applied {
		t.Fatalf("eval failed: %v, applied: %v", err, applied)
	}
	if assessment.Verdict != task.VerdictStalled {
		t.Errorf("verdict = %v, want VerdictStalled for sensitive target file", assessment.Verdict)
	}
	s := updated.FindStep("v1")
	if s.Status == task.StepComplete {
		t.Errorf("step must not be complete when target file is sensitive")
	}
}
