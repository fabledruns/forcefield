package task_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"forcefield/internal/task"
)

// TestDynamicTargets_NovelExplorationResetsStallStreak verifies that when an implementation
// step in dynamic target bootstrap mode performs novel exploration, its StallStreak is reset
// to 0 while preserving monotonic CumulativeStalls.
func TestDynamicTargets_NovelExplorationResetsStallStreak(t *testing.T) {
	store, _ := newTestStore(t)
	pt := task.NewTask("task-bootstrap-reset", "Build HTTP Service")
	pt.Steps = []task.PlanStep{
		{
			ID:             "step-1",
			Title:          "Build HTTP Service",
			Intent:         task.IntentImplementation,
			Status:         task.StepReady,
			DynamicTargets: true,
			Progress: &task.StepProgress{
				StallStreak:      3,
				CumulativeStalls: 3,
				History:          task.NewStepEvaluationHistory(),
			},
		},
	}
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	// Turn 1: Novel directory exploration via list_files(".")
	ev := task.TurnEvidence{
		FilesVisited: []string{"."},
	}
	assessment, updated, applied, err := store.EvaluateAndRecordAssessment(
		context.Background(),
		pt.ID,
		"step-1",
		"run-1:turn-1",
		task.IntentImplementation,
		ev,
		time.Now(),
	)
	if err != nil || !applied {
		t.Fatalf("turn 1 failed: %v, applied: %v", err, applied)
	}

	if assessment.Verdict != task.VerdictInconclusive {
		t.Errorf("verdict = %v, want VerdictInconclusive", assessment.Verdict)
	}

	s := updated.FindStep("step-1")
	if s.Progress.StallStreak != 0 {
		t.Errorf("StallStreak = %d, want 0 after novel exploration", s.Progress.StallStreak)
	}
	if s.Progress.CumulativeStalls != 3 {
		t.Errorf("CumulativeStalls = %d, want preserved at 3", s.Progress.CumulativeStalls)
	}
}

// TestDynamicTargets_CumulativeStallsMonotonic verifies that CumulativeStalls
// never decrements and increases monotonically on stalled turns.
func TestDynamicTargets_CumulativeStallsMonotonic(t *testing.T) {
	store, _ := newTestStore(t)
	pt := task.NewTask("task-bootstrap-mono", "Build HTTP Service")
	pt.Steps = []task.PlanStep{
		{
			ID:             "step-1",
			Title:          "Build HTTP Service",
			Intent:         task.IntentImplementation,
			Status:         task.StepReady,
			DynamicTargets: true,
			Progress: &task.StepProgress{
				StallStreak:      2,
				CumulativeStalls: 4,
				History:          task.NewStepEvaluationHistory(),
			},
		},
	}
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	// Turn 1: Novel exploration (read a novel file) -> resets streak to 0, CumulativeStalls stays 4
	ev1 := task.TurnEvidence{FilesVisited: []string{"go.mod"}}
	_, u1, _, err := store.EvaluateAndRecordAssessment(
		context.Background(), pt.ID, "step-1", "run-1:turn-1", task.IntentImplementation, ev1, time.Now(),
	)
	if err != nil {
		t.Fatalf("turn 1: %v", err)
	}
	s1 := u1.FindStep("step-1")
	if s1.Progress.StallStreak != 0 {
		t.Errorf("turn 1 StallStreak = %d, want 0", s1.Progress.StallStreak)
	}
	if s1.Progress.CumulativeStalls != 4 {
		t.Errorf("turn 1 CumulativeStalls = %d, want 4", s1.Progress.CumulativeStalls)
	}

	// Turn 2: Repeated exploration (re-read go.mod) -> stalls, CumulativeStalls becomes 5, StallStreak becomes 1
	ev2 := task.TurnEvidence{FilesVisited: []string{"go.mod"}}
	_, u2, _, err := store.EvaluateAndRecordAssessment(
		context.Background(), pt.ID, "step-1", "run-1:turn-2", task.IntentImplementation, ev2, time.Now(),
	)
	if err != nil {
		t.Fatalf("turn 2: %v", err)
	}
	s2 := u2.FindStep("step-1")
	if s2.Progress.StallStreak != 1 {
		t.Errorf("turn 2 StallStreak = %d, want 1", s2.Progress.StallStreak)
	}
	if s2.Progress.CumulativeStalls != 5 {
		t.Errorf("turn 2 CumulativeStalls = %d, want 5", s2.Progress.CumulativeStalls)
	}
}

// TestDynamicTargets_RepeatedObservationsNotNovel verifies that re-visiting the same
// directories or re-running searches with the same matches does not count as novel progress.
func TestDynamicTargets_RepeatedObservationsNotNovel(t *testing.T) {
	store, _ := newTestStore(t)
	pt := task.NewTask("task-bootstrap-repeat", "Build HTTP Service")
	pt.Steps = []task.PlanStep{
		{
			ID:             "step-1",
			Title:          "Build HTTP Service",
			Intent:         task.IntentImplementation,
			Status:         task.StepReady,
			DynamicTargets: true,
		},
	}
	if err := store.Save(pt); err != nil {
		t.Fatalf("save: %v", err)
	}

	// Turn 1: list_files on "pkg" (novel)
	ev1 := task.TurnEvidence{FilesVisited: []string{"pkg"}}
	a1, u1, _, _ := store.EvaluateAndRecordAssessment(
		context.Background(), pt.ID, "step-1", "turn-1", task.IntentImplementation, ev1, time.Now(),
	)
	if a1.Verdict != task.VerdictInconclusive {
		t.Errorf("turn 1 verdict = %v, want VerdictInconclusive", a1.Verdict)
	}
	if u1.FindStep("step-1").Progress.StallStreak != 0 {
		t.Errorf("turn 1 streak = %d, want 0", u1.FindStep("step-1").Progress.StallStreak)
	}

	// Turn 2: list_files on "pkg" again (repeated -> stalled)
	ev2 := task.TurnEvidence{FilesVisited: []string{"pkg"}}
	a2, u2, _, _ := store.EvaluateAndRecordAssessment(
		context.Background(), pt.ID, "step-1", "turn-2", task.IntentImplementation, ev2, time.Now(),
	)
	if a2.Verdict != task.VerdictStalled {
		t.Errorf("turn 2 verdict = %v, want VerdictStalled for repeated directory", a2.Verdict)
	}
	if u2.FindStep("step-1").Progress.StallStreak != 1 {
		t.Errorf("turn 2 streak = %d, want 1", u2.FindStep("step-1").Progress.StallStreak)
	}

	// Turn 3: search_code with matches in "pkg/foo.go:10" (novel)
	ev3 := task.TurnEvidence{
		FilesVisited:   []string{"pkg/foo.go"},
		SymbolsVisited: []string{"pkg/foo.go:10"},
	}
	a3, u3, _, _ := store.EvaluateAndRecordAssessment(
		context.Background(), pt.ID, "step-1", "turn-3", task.IntentImplementation, ev3, time.Now(),
	)
	if a3.Verdict != task.VerdictInconclusive {
		t.Errorf("turn 3 verdict = %v, want VerdictInconclusive", a3.Verdict)
	}
	if u3.FindStep("step-1").Progress.StallStreak != 0 {
		t.Errorf("turn 3 streak = %d, want 0 after novel search", u3.FindStep("step-1").Progress.StallStreak)
	}

	// Turn 4: search_code with same matches in "pkg/foo.go:10" (repeated -> stalled)
	ev4 := task.TurnEvidence{
		FilesVisited:   []string{"pkg/foo.go"},
		SymbolsVisited: []string{"pkg/foo.go:10"},
	}
	a4, u4, _, _ := store.EvaluateAndRecordAssessment(
		context.Background(), pt.ID, "step-1", "turn-4", task.IntentImplementation, ev4, time.Now(),
	)
	if a4.Verdict != task.VerdictStalled {
		t.Errorf("turn 4 verdict = %v, want VerdictStalled for repeated search matches", a4.Verdict)
	}
	if u4.FindStep("step-1").Progress.StallStreak != 1 {
		t.Errorf("turn 4 streak = %d, want 1", u4.FindStep("step-1").Progress.StallStreak)
	}
}

// TestDynamicTargets_FiveConsecutiveStallsYield verifies that five genuinely consecutive
// turns without novel exploration increment the stall streak to 5.
func TestDynamicTargets_FiveConsecutiveStallsYield(t *testing.T) {
	store, _ := newTestStore(t)
	pt := task.NewTask("task-bootstrap-5stalls", "Build HTTP Service")
	pt.Steps = []task.PlanStep{
		{
			ID:             "step-1",
			Title:          "Build HTTP Service",
			Intent:         task.IntentImplementation,
			Status:         task.StepReady,
			DynamicTargets: true,
		},
	}
	if err := store.Save(pt); err != nil {
		t.Fatalf("save: %v", err)
	}

	// Prime history with "pkg"
	ev0 := task.TurnEvidence{FilesVisited: []string{"pkg"}}
	_, _, _, _ = store.EvaluateAndRecordAssessment(
		context.Background(), pt.ID, "step-1", "turn-init", task.IntentImplementation, ev0, time.Now(),
	)

	// Execute 5 consecutive turns with repeated observations (no novel progress)
	for i := 1; i <= 5; i++ {
		ev := task.TurnEvidence{FilesVisited: []string{"pkg"}}
		a, updated, _, err := store.EvaluateAndRecordAssessment(
			context.Background(),
			pt.ID,
			"step-1",
			fmt.Sprintf("turn-%d", i),
			task.IntentImplementation,
			ev,
			time.Now(),
		)
		if err != nil {
			t.Fatalf("turn %d: %v", i, err)
		}
		if a.Verdict != task.VerdictStalled {
			t.Fatalf("turn %d: expected VerdictStalled, got %v", i, a.Verdict)
		}
		step := updated.FindStep("step-1")
		if step.Progress.StallStreak != i {
			t.Fatalf("turn %d: StallStreak = %d, want %d", i, step.Progress.StallStreak, i)
		}
	}

	finalTask, _ := store.Load(pt.ID)
	finalStep := finalTask.FindStep("step-1")
	if finalStep.Progress.StallStreak != 5 {
		t.Fatalf("final StallStreak = %d, want 5", finalStep.Progress.StallStreak)
	}
}

// TestDynamicTargets_TargetAdoptionRequiresValidModifications verifies that target adoption
// requires valid file modifications and ignores read-only exploration turns.
func TestDynamicTargets_TargetAdoptionRequiresValidModifications(t *testing.T) {
	store, _ := newTestStore(t)
	wsDir := t.TempDir()

	pt := task.NewTask("task-bootstrap-adopt", "Build HTTP Service")
	pt.Steps = []task.PlanStep{
		{
			ID:             "step-1",
			Title:          "Build HTTP Service",
			Intent:         task.IntentImplementation,
			Status:         task.StepReady,
			DynamicTargets: true,
		},
	}
	if err := store.Save(pt); err != nil {
		t.Fatalf("save: %v", err)
	}

	// Turn 1: list_files -> no adoption
	ev1 := task.TurnEvidence{FilesVisited: []string{"."}}
	_, u1, _, _ := store.EvaluateAndRecordAssessment(
		context.Background(), pt.ID, "step-1", "turn-1", task.IntentImplementation, ev1, time.Now(), wsDir,
	)
	s1 := u1.FindStep("step-1")
	if !s1.DynamicTargets || len(s1.TargetFiles) != 0 {
		t.Errorf("turn 1 adopted targets prematurely: dynamic=%v, targets=%v", s1.DynamicTargets, s1.TargetFiles)
	}

	// Create server.go on disk before Turn 2 modification
	if err := os.WriteFile(filepath.Join(wsDir, "server.go"), []byte("package main\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// Turn 2: write_file to server.go -> adopts server.go
	ev2 := task.TurnEvidence{
		FilesModified: map[string]string{
			"server.go": "1111222233334444555566667777888899990000aaaabbbbccccddddeeeeffff",
		},
	}
	_, u2, _, _ := store.EvaluateAndRecordAssessment(
		context.Background(), pt.ID, "step-1", "turn-2", task.IntentImplementation, ev2, time.Now(), wsDir,
	)
	s2 := u2.FindStep("step-1")
	if s2.DynamicTargets {
		t.Errorf("turn 2 DynamicTargets = true, want false after adoption")
	}
	if len(s2.TargetFiles) != 1 || s2.TargetFiles[0] != "server.go" {
		t.Errorf("turn 2 TargetFiles = %v, want [server.go]", s2.TargetFiles)
	}
}

// TestDynamicTargets_StrictTargetEnforcementActiveAfterAdoption verifies that after targets
// are adopted, modifying unrelated files outside target scope triggers a stall.
func TestDynamicTargets_StrictTargetEnforcementActiveAfterAdoption(t *testing.T) {
	store, _ := newTestStore(t)
	wsDir := t.TempDir()

	// Write files to workspace
	if err := os.WriteFile(filepath.Join(wsDir, "server.go"), []byte("package main\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "unrelated.go"), []byte("package other\n"), 0644); err != nil {
		t.Fatal(err)
	}

	pt := task.NewTask("task-bootstrap-strict", "Build HTTP Service")
	pt.Steps = []task.PlanStep{
		{
			ID:             "step-1",
			Title:          "Build HTTP Service",
			Intent:         task.IntentImplementation,
			Status:         task.StepReady,
			DynamicTargets: true,
		},
	}
	if err := store.Save(pt); err != nil {
		t.Fatalf("save: %v", err)
	}

	// Turn 1: Adopt server.go
	ev1 := task.TurnEvidence{
		FilesModified: map[string]string{
			"server.go": "1111222233334444555566667777888899990000aaaabbbbccccddddeeeeffff",
		},
	}
	_, _, _, _ = store.EvaluateAndRecordAssessment(
		context.Background(), pt.ID, "step-1", "turn-1", task.IntentImplementation, ev1, time.Now(), wsDir,
	)

	// Turn 2: Modify unrelated.go outside target scope -> must stall
	ev2 := task.TurnEvidence{
		FilesModified: map[string]string{
			"unrelated.go": "aaaabbbbccccddddeeeeffff1111222233334444555566667777888899990000",
		},
	}
	a2, u2, _, err := store.EvaluateAndRecordAssessment(
		context.Background(), pt.ID, "step-1", "turn-2", task.IntentImplementation, ev2, time.Now(), wsDir,
	)
	if err != nil {
		t.Fatalf("turn 2: %v", err)
	}
	if a2.Verdict != task.VerdictStalled {
		t.Errorf("turn 2 verdict = %v, want VerdictStalled for out-of-scope edit", a2.Verdict)
	}
	if !strings.Contains(a2.Reason, "unrelated file modifications outside target scope") {
		t.Errorf("turn 2 reason = %q, want mention of unrelated modifications", a2.Reason)
	}
	s2 := u2.FindStep("step-1")
	if s2.Progress.StallStreak != 1 {
		t.Errorf("turn 2 StallStreak = %d, want 1", s2.Progress.StallStreak)
	}
}

// TestDynamicTargets_NonBootstrapInconclusiveUnchanged verifies that VerdictInconclusive
// outside of bootstrap exploration does NOT reset the stall streak.
func TestDynamicTargets_NonBootstrapInconclusiveUnchanged(t *testing.T) {
	store, _ := newTestStore(t)
	pt := task.NewTask("task-non-bootstrap", "Debugging task")
	pt.Steps = []task.PlanStep{
		{
			ID:             "step-1",
			Title:          "Debug issue",
			Intent:         task.IntentDebugging,
			Status:         task.StepReady,
			DynamicTargets: false,
			TargetFiles:    []string{"pkg/fix.go"},
			Progress: &task.StepProgress{
				StallStreak:      2,
				CumulativeStalls: 2,
				History:          task.NewStepEvaluationHistory(),
			},
		},
	}
	if err := store.Save(pt); err != nil {
		t.Fatalf("save: %v", err)
	}

	// Turn 1: Inconclusive debugging turn (modified code without running tests)
	ev := task.TurnEvidence{
		FilesModified: map[string]string{
			"pkg/fix.go": "1111222233334444555566667777888899990000aaaabbbbccccddddeeeeffff",
		},
	}
	assessment, updated, _, err := store.EvaluateAndRecordAssessment(
		context.Background(),
		pt.ID,
		"step-1",
		"turn-1",
		task.IntentDebugging,
		ev,
		time.Now(),
	)
	if err != nil {
		t.Fatalf("turn 1: %v", err)
	}

	if assessment.Verdict != task.VerdictInconclusive {
		t.Fatalf("expected VerdictInconclusive, got %v", assessment.Verdict)
	}

	// Non-bootstrap inconclusive MUST NOT reset StallStreak
	step := updated.FindStep("step-1")
	if step.Progress.StallStreak != 2 {
		t.Fatalf("StallStreak = %d, want 2 (non-bootstrap inconclusive must not reset streak)", step.Progress.StallStreak)
	}
	if step.Progress.CumulativeStalls != 2 {
		t.Fatalf("CumulativeStalls = %d, want 2", step.Progress.CumulativeStalls)
	}
}
