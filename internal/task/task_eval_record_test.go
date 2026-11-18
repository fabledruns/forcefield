package task_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"forcefield/internal/task"
)

func newTestStore(t *testing.T) (*task.Store, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "tasks")
	return task.NewStore(dir), dir
}

func TestStore_EvaluateAndRecordAssessment_BasicProgressAndStreak(t *testing.T) {
	store, _ := newTestStore(t)
	pt := task.NewTask("test", "test objective")
	pt.Steps = append(pt.Steps, task.PlanStep{
		ID:          "s1",
		Title:       "implement feature",
		Intent:      task.IntentImplementation,
		Status:      task.StepRunning,
		TargetFiles: []string{"pkg/foo.go"},
	})
	if err := store.Save(pt); err != nil {
		t.Fatalf("save task: %v", err)
	}

	evidence := task.TurnEvidence{
		FilesModified: map[string]string{
			"pkg/foo.go": strings.Repeat("a", 64),
		},
	}
	now := time.Now()

	assessment, updated, applied, err := store.EvaluateAndRecordAssessment(
		context.Background(),
		pt.ID,
		"s1",
		"run-1:s1:turn:1",
		task.IntentImplementation,
		evidence,
		now,
	)
	if err != nil {
		t.Fatalf("EvaluateAndRecordAssessment failed: %v", err)
	}
	if !applied {
		t.Fatal("expected applied = true")
	}
	if assessment.Verdict != task.VerdictProgress {
		t.Fatalf("verdict = %v, want %v", assessment.Verdict, task.VerdictProgress)
	}

	step := updated.FindStep("s1")
	if step == nil || step.Progress == nil {
		t.Fatal("step or progress is nil")
	}
	if step.Progress.StallStreak != 0 {
		t.Errorf("stall streak = %d, want 0", step.Progress.StallStreak)
	}

	// Verify reload from disk
	loaded, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}
	loadedStep := loaded.FindStep("s1")
	if loadedStep.Progress.StallStreak != 0 {
		t.Errorf("persisted stall streak = %d, want 0", loadedStep.Progress.StallStreak)
	}
	if loadedStep.Progress.LastAssessmentID != "run-1:s1:turn:1" {
		t.Errorf("last assessment id = %q, want run-1:s1:turn:1", loadedStep.Progress.LastAssessmentID)
	}
}

func TestStore_EvaluateAndRecordAssessment_StallStreakAccumulation(t *testing.T) {
	store, _ := newTestStore(t)
	pt := task.NewTask("test", "test objective")
	pt.Steps = append(pt.Steps, task.PlanStep{
		ID:          "s1",
		Title:       "implement feature",
		Intent:      task.IntentImplementation,
		Status:      task.StepRunning,
		TargetFiles: []string{"pkg/foo.go"},
	})
	if err := store.Save(pt); err != nil {
		t.Fatalf("save task: %v", err)
	}

	// Turn 1: Stalled (visited file, but no file modifications in implementation)
	now := time.Now()
	assessment1, updated1, applied1, err := store.EvaluateAndRecordAssessment(
		context.Background(),
		pt.ID,
		"s1",
		"run-1:s1:turn:1",
		task.IntentImplementation,
		task.TurnEvidence{
			FilesVisited: []string{"pkg/foo.go"},
		},
		now,
	)
	if err != nil || !applied1 {
		t.Fatalf("turn 1 failed: err=%v, applied=%v", err, applied1)
	}
	if assessment1.Verdict != task.VerdictStalled {
		t.Fatalf("turn 1 verdict = %v, want %v", assessment1.Verdict, task.VerdictStalled)
	}
	if s := updated1.FindStep("s1"); s.Progress.StallStreak != 1 {
		t.Errorf("turn 1 stall streak = %d, want 1", s.Progress.StallStreak)
	}

	// Turn 2: Stalled again
	assessment2, updated2, applied2, err := store.EvaluateAndRecordAssessment(
		context.Background(),
		pt.ID,
		"s1",
		"run-1:s1:turn:2",
		task.IntentImplementation,
		task.TurnEvidence{
			FilesVisited: []string{"pkg/foo.go"},
		},
		now.Add(time.Second),
	)
	if err != nil || !applied2 {
		t.Fatalf("turn 2 failed: err=%v, applied=%v", err, applied2)
	}
	if assessment2.Verdict != task.VerdictStalled {
		t.Fatalf("turn 2 verdict = %v, want %v", assessment2.Verdict, task.VerdictStalled)
	}
	if s := updated2.FindStep("s1"); s.Progress.StallStreak != 2 {
		t.Errorf("turn 2 stall streak = %d, want 2", s.Progress.StallStreak)
	}

	// Turn 3: Progress resets streak
	assessment3, updated3, applied3, err := store.EvaluateAndRecordAssessment(
		context.Background(),
		pt.ID,
		"s1",
		"run-1:s1:turn:3",
		task.IntentImplementation,
		task.TurnEvidence{
			FilesModified: map[string]string{
				"pkg/foo.go": strings.Repeat("b", 64),
			},
		},
		now.Add(2*time.Second),
	)
	if err != nil || !applied3 {
		t.Fatalf("turn 3 failed: err=%v, applied=%v", err, applied3)
	}
	if assessment3.Verdict != task.VerdictProgress {
		t.Fatalf("turn 3 verdict = %v, want %v", assessment3.Verdict, task.VerdictProgress)
	}
	if s := updated3.FindStep("s1"); s.Progress.StallStreak != 0 {
		t.Errorf("turn 3 stall streak = %d, want 0 after progress", s.Progress.StallStreak)
	}
}

func TestStore_EvaluateAndRecordAssessment_TerminalStep_DoesNotAccumulateStreaks(t *testing.T) {
	store, _ := newTestStore(t)

	terminalStatuses := []task.StepStatus{
		task.StepComplete,
		task.StepDone,
		task.StepFailed,
		task.StepSkipped,
	}

	for _, status := range terminalStatuses {
		t.Run(string(status), func(t *testing.T) {
			pt := task.NewTask("test", "test objective")
			pt.Steps = append(pt.Steps, task.PlanStep{
				ID:     "s1",
				Title:  "terminal step",
				Intent: task.IntentImplementation,
				Status: status,
				Progress: &task.StepProgress{
					StallStreak:       0,
					OscillationStreak: 0,
					History:           task.NewStepEvaluationHistory(),
				},
			})
			if err := store.Save(pt); err != nil {
				t.Fatalf("save task: %v", err)
			}

			// Stalled evidence (visited file, but no file modification in implementation step)
			assessment, updated, applied, err := store.EvaluateAndRecordAssessment(
				context.Background(),
				pt.ID,
				"s1",
				"run-1:s1:turn:1",
				task.IntentImplementation,
				task.TurnEvidence{
					FilesVisited: []string{"pkg/foo.go"},
				},
				time.Now(),
			)
			if err != nil {
				t.Fatalf("evaluation failed: %v", err)
			}
			if !applied {
				t.Fatal("expected applied = true")
			}
			if assessment.Verdict != task.VerdictStalled {
				t.Fatalf("assessment verdict = %v, want stalled", assessment.Verdict)
			}

			step := updated.FindStep("s1")
			if step.Progress.StallStreak != 0 {
				t.Errorf("terminal step accumulated stall streak: got %d, want 0", step.Progress.StallStreak)
			}
			if !strings.Contains(step.Progress.LastReason, "terminal step") || !strings.Contains(step.Progress.LastReason, "streaks not accumulated") {
				t.Errorf("expected explicit terminal step audit reason, got: %q", step.Progress.LastReason)
			}

			// Verify disk persistence
			loaded, err := store.Load(pt.ID)
			if err != nil {
				t.Fatalf("load task: %v", err)
			}
			loadedStep := loaded.FindStep("s1")
			if loadedStep.Progress.StallStreak != 0 {
				t.Errorf("persisted stall streak on terminal step = %d, want 0", loadedStep.Progress.StallStreak)
			}
		})
	}
}

func TestStore_EvaluateAndRecordAssessment_VerificationAuthorization_ExactMatch(t *testing.T) {
	store, _ := newTestStore(t)
	wsDir := t.TempDir()
	fooPath := filepath.Join(wsDir, "pkg", "foo.go")
	if err := os.MkdirAll(filepath.Dir(fooPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fooPath, []byte("package pkg\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	pt := task.NewTask("test", "test objective")
	pt.Steps = append(pt.Steps, task.PlanStep{
		ID:          "s1",
		Title:       "verify changes",
		Intent:      task.IntentVerification,
		Status:      task.StepRunning,
		TargetFiles: []string{"pkg/foo.go"},
		Evidence: task.StepEvidence{
			VerificationCmd: []string{"go", "test", "./..."},
		},
	})
	if err := store.Save(pt); err != nil {
		t.Fatalf("save task: %v", err)
	}

	// Exact matching verification command with exit 0
	evidence := task.TurnEvidence{
		Verification: task.VerificationExecution{
			Executed:    true,
			Command:     "go test ./...",
			Args:        []string{"go", "test", "./..."},
			HasExitCode: true,
			ExitCode:    0,
			Output:      "ok  \tfoo\t0.001s\nPASS",
		},
	}

	assessment, updated, applied, err := store.EvaluateAndRecordAssessment(
		context.Background(),
		pt.ID,
		"s1",
		"run-1:s1:turn:1",
		task.IntentVerification,
		evidence,
		time.Now(),
		wsDir,
	)
	if err != nil {
		t.Fatalf("evaluation failed: %v", err)
	}
	if !applied {
		t.Fatal("expected applied = true")
	}
	if assessment.Verdict != task.VerdictProgress {
		t.Fatalf("assessment verdict = %v, want %v", assessment.Verdict, task.VerdictProgress)
	}

	step := updated.FindStep("s1")
	if step.Status != task.StepComplete {
		t.Errorf("step status = %v, want %v", step.Status, task.StepComplete)
	}
	if step.Evidence.VerificationExit != 0 {
		t.Errorf("verification exit = %d, want 0", step.Evidence.VerificationExit)
	}

	// Re-load and verify
	loaded, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}
	if s := loaded.FindStep("s1"); s.Status != task.StepComplete {
		t.Errorf("persisted step status = %v, want %v", s.Status, task.StepComplete)
	}
}

func TestStore_EvaluateAndRecordAssessment_VerificationAuthorization_UnauthorizedStripped(t *testing.T) {
	store, _ := newTestStore(t)
	pt := task.NewTask("test", "test objective")
	pt.Steps = append(pt.Steps, task.PlanStep{
		ID:     "s1",
		Title:  "verify changes",
		Intent: task.IntentVerification,
		Status: task.StepRunning,
		Evidence: task.StepEvidence{
			VerificationCmd: []string{"go", "test", "./..."},
		},
	})
	if err := store.Save(pt); err != nil {
		t.Fatalf("save task: %v", err)
	}

	// Arbitrary shell command (echo hello) claims verification success exit 0
	evidence := task.TurnEvidence{
		FilesVisited: []string{"main.go"},
		Verification: task.VerificationExecution{
			Executed:    true,
			Command:     "echo hello",
			Args:        []string{"echo", "hello"},
			HasExitCode: true,
			ExitCode:    0,
			Output:      "hello",
		},
	}

	assessment, updated, applied, err := store.EvaluateAndRecordAssessment(
		context.Background(),
		pt.ID,
		"s1",
		"run-1:s1:turn:1",
		task.IntentVerification,
		evidence,
		time.Now(),
	)
	if err != nil {
		t.Fatalf("evaluation failed: %v", err)
	}
	if !applied {
		t.Fatal("expected applied = true")
	}

	// Unauthorized verification stripped -> evaluate step stalls
	if assessment.Verdict != task.VerdictStalled {
		t.Fatalf("assessment verdict = %v, want stalled (unauthorized command stripped)", assessment.Verdict)
	}

	step := updated.FindStep("s1")
	if step.Status == task.StepComplete {
		t.Errorf("step status became StepComplete despite unauthorized command!")
	}
	if step.Progress.StallStreak != 1 {
		t.Errorf("stall streak = %d, want 1", step.Progress.StallStreak)
	}
}

func TestStore_EvaluateAndRecordAssessment_EmptyVerificationCmd_Unauthorized(t *testing.T) {
	store, _ := newTestStore(t)
	pt := task.NewTask("test", "test objective")
	pt.Steps = append(pt.Steps, task.PlanStep{
		ID:     "s1",
		Title:  "verify changes",
		Intent: task.IntentVerification,
		Status: task.StepRunning,
		// No VerificationCmd configured
	})
	if err := store.Save(pt); err != nil {
		t.Fatalf("save task: %v", err)
	}

	evidence := task.TurnEvidence{
		FilesVisited: []string{"main.go"},
		Verification: task.VerificationExecution{
			Executed:    true,
			Command:     "go test ./...",
			Args:        []string{"go", "test", "./..."},
			HasExitCode: true,
			ExitCode:    0,
			Output:      "PASS",
		},
	}

	assessment, updated, _, err := store.EvaluateAndRecordAssessment(
		context.Background(),
		pt.ID,
		"s1",
		"run-1:s1:turn:1",
		task.IntentVerification,
		evidence,
		time.Now(),
	)
	if err != nil {
		t.Fatalf("evaluation failed: %v", err)
	}
	if assessment.Verdict != task.VerdictStalled {
		t.Fatalf("expected stalled verdict without configured verification command, got %v", assessment.Verdict)
	}
	if s := updated.FindStep("s1"); s.Status == task.StepComplete {
		t.Error("step became complete without authorized verification command configured")
	}
}

func TestStore_EvaluateAndRecordAssessment_PinnedIntentMismatch_FailsClosed(t *testing.T) {
	store, _ := newTestStore(t)
	pt := task.NewTask("test", "test objective")
	pt.Steps = append(pt.Steps, task.PlanStep{
		ID:     "s1",
		Title:  "implement",
		Intent: task.IntentImplementation,
		Status: task.StepRunning,
	})
	if err := store.Save(pt); err != nil {
		t.Fatalf("save task: %v", err)
	}

	// Pinned intent is Verification, but step on disk is Implementation
	_, _, applied, err := store.EvaluateAndRecordAssessment(
		context.Background(),
		pt.ID,
		"s1",
		"run-1:s1:turn:1",
		task.IntentVerification,
		task.TurnEvidence{},
		time.Now(),
	)
	if err == nil {
		t.Fatal("expected error on pinned intent mismatch")
	}
	if !errors.Is(err, task.ErrIntentMismatch) {
		t.Errorf("error = %v, want ErrIntentMismatch", err)
	}
	if applied {
		t.Error("applied must be false on failure")
	}
}

func TestStore_EvaluateAndRecordAssessment_StepNotFound_FailsClosed(t *testing.T) {
	store, _ := newTestStore(t)
	pt := task.NewTask("test", "test objective")
	if err := store.Save(pt); err != nil {
		t.Fatalf("save task: %v", err)
	}

	_, _, applied, err := store.EvaluateAndRecordAssessment(
		context.Background(),
		pt.ID,
		"non-existent-step",
		"run-1:s1:turn:1",
		task.IntentImplementation,
		task.TurnEvidence{},
		time.Now(),
	)
	if err == nil {
		t.Fatal("expected error for non-existent step")
	}
	if !errors.Is(err, task.ErrStepNotFound) {
		t.Errorf("error = %v, want ErrStepNotFound", err)
	}
	if applied {
		t.Error("applied must be false on failure")
	}
}

func TestStore_EvaluateAndRecordAssessment_BoundedIdempotency(t *testing.T) {
	store, _ := newTestStore(t)
	pt := task.NewTask("test", "test objective")
	pt.Steps = append(pt.Steps, task.PlanStep{
		ID:          "s1",
		Title:       "implement",
		Intent:      task.IntentImplementation,
		Status:      task.StepRunning,
		TargetFiles: []string{"foo.go"},
	})
	if err := store.Save(pt); err != nil {
		t.Fatalf("save task: %v", err)
	}

	evidence := task.TurnEvidence{
		FilesModified: map[string]string{
			"foo.go": strings.Repeat("c", 64),
		},
	}
	now := time.Now()

	// First execution
	a1, _, applied1, err := store.EvaluateAndRecordAssessment(
		context.Background(),
		pt.ID,
		"s1",
		"id-replay-1",
		task.IntentImplementation,
		evidence,
		now,
	)
	if err != nil || !applied1 {
		t.Fatalf("first execution failed: err=%v, applied=%v", err, applied1)
	}
	if a1.Verdict != task.VerdictProgress {
		t.Fatalf("verdict = %v, want progress", a1.Verdict)
	}

	// Second execution with identical assessment ID
	a2, _, applied2, err := store.EvaluateAndRecordAssessment(
		context.Background(),
		pt.ID,
		"s1",
		"id-replay-1",
		task.IntentImplementation,
		evidence,
		now.Add(time.Second),
	)
	if err != nil {
		t.Fatalf("second execution error: %v", err)
	}
	if applied2 {
		t.Fatal("expected applied2 = false for duplicate replay")
	}
	if a2.Verdict != a1.Verdict {
		t.Errorf("cached verdict = %v, want %v", a2.Verdict, a1.Verdict)
	}
}

func TestStore_EvaluateAndRecordAssessment_MultiTurnHistoryProgression(t *testing.T) {
	store, _ := newTestStore(t)
	pt := task.NewTask("test", "test objective")
	pt.Steps = append(pt.Steps, task.PlanStep{
		ID:          "s1",
		Title:       "implement",
		Intent:      task.IntentImplementation,
		Status:      task.StepRunning,
		TargetFiles: []string{"foo.go"},
	})
	if err := store.Save(pt); err != nil {
		t.Fatalf("save task: %v", err)
	}

	hashA := strings.Repeat("a", 64)
	hashB := strings.Repeat("b", 64)
	now := time.Now()

	// Turn 1: novel modification hashA -> Progress
	a1, _, _, err := store.EvaluateAndRecordAssessment(
		context.Background(), pt.ID, "s1", "turn-1", task.IntentImplementation,
		task.TurnEvidence{FilesModified: map[string]string{"foo.go": hashA}},
		now,
	)
	if err != nil || a1.Verdict != task.VerdictProgress {
		t.Fatalf("turn 1: err=%v, verdict=%v", err, a1.Verdict)
	}

	// Turn 2: novel modification hashB -> Progress
	a2, _, _, err := store.EvaluateAndRecordAssessment(
		context.Background(), pt.ID, "s1", "turn-2", task.IntentImplementation,
		task.TurnEvidence{FilesModified: map[string]string{"foo.go": hashB}},
		now.Add(time.Second),
	)
	if err != nil || a2.Verdict != task.VerdictProgress {
		t.Fatalf("turn 2: err=%v, verdict=%v", err, a2.Verdict)
	}

	// Turn 3: revert to hashA without verified improvement -> VerdictOscillating!
	a3, updated3, _, err := store.EvaluateAndRecordAssessment(
		context.Background(), pt.ID, "s1", "turn-3", task.IntentImplementation,
		task.TurnEvidence{FilesModified: map[string]string{"foo.go": hashA}},
		now.Add(2*time.Second),
	)
	if err != nil {
		t.Fatalf("turn 3: err=%v", err)
	}
	if a3.Verdict != task.VerdictOscillating {
		t.Fatalf("turn 3 verdict = %v, want %v (reversion detected)", a3.Verdict, task.VerdictOscillating)
	}
	s := updated3.FindStep("s1")
	if s.Progress.OscillationStreak != 1 {
		t.Errorf("oscillation streak = %d, want 1", s.Progress.OscillationStreak)
	}
	if s.Progress.StallStreak != 1 {
		t.Errorf("stall streak = %d, want 1", s.Progress.StallStreak)
	}
}
