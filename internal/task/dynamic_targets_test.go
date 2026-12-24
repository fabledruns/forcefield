package task_test

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"forcefield/internal/task"
)

func TestDynamicTargets_ExplorationDoesNotStall(t *testing.T) {
	store, _ := newTestStore(t)
	pt := task.NewTask("task-explore", "Build an HTTP service")
	pt.Steps = append(pt.Steps, task.PlanStep{
		ID:             "step-1",
		Title:          "Build an HTTP service",
		Intent:         task.IntentImplementation,
		Status:         task.StepReady,
		DynamicTargets: true,
	})
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	// Turn 1: Model reads an unread file
	ev1 := task.TurnEvidence{
		FilesVisited: []string{"go.mod"},
	}
	assessment1, updated1, applied1, err := store.EvaluateAndRecordAssessment(
		context.Background(),
		pt.ID,
		"step-1",
		"run-1:turn-1",
		task.IntentImplementation,
		ev1,
		time.Now(),
	)
	if err != nil || !applied1 {
		t.Fatalf("turn 1 failed: %v, applied: %v", err, applied1)
	}
	if assessment1.Verdict != task.VerdictInconclusive {
		t.Errorf("turn 1 verdict = %v, want VerdictInconclusive", assessment1.Verdict)
	}
	s1 := updated1.FindStep("step-1")
	if s1.Progress.StallStreak != 0 {
		t.Errorf("turn 1 stall streak = %d, want 0", s1.Progress.StallStreak)
	}
	if len(s1.TargetFiles) != 0 {
		t.Errorf("turn 1 target files = %v, want empty before write", s1.TargetFiles)
	}
	if !s1.DynamicTargets {
		t.Errorf("turn 1 DynamicTargets = false, want true awaiting writes")
	}

	// Turn 2: Model records a novel discovery
	ev2 := task.TurnEvidence{
		Discoveries: []string{"found existing router"},
	}
	assessment2, updated2, applied2, err := store.EvaluateAndRecordAssessment(
		context.Background(),
		pt.ID,
		"step-1",
		"run-1:turn-2",
		task.IntentImplementation,
		ev2,
		time.Now(),
	)
	if err != nil || !applied2 {
		t.Fatalf("turn 2 failed: %v, applied: %v", err, applied2)
	}
	if assessment2.Verdict != task.VerdictInconclusive {
		t.Errorf("turn 2 verdict = %v, want VerdictInconclusive", assessment2.Verdict)
	}
	s2 := updated2.FindStep("step-1")
	if s2.Progress.StallStreak != 0 {
		t.Errorf("turn 2 stall streak = %d, want 0", s2.Progress.StallStreak)
	}
}

func TestDynamicTargets_FirstValidModificationAdoptsAndPersists(t *testing.T) {
	store, _ := newTestStore(t)
	wsDir := t.TempDir()

	// Write file to workspace
	serverPath := filepath.Join(wsDir, "server.go")
	if err := os.WriteFile(serverPath, []byte("package main\n\nfunc Run() {}\n"), 0644); err != nil {
		t.Fatal(err)
	}

	pt := task.NewTask("task-adopt", "Build an HTTP service")
	pt.Steps = append(pt.Steps, task.PlanStep{
		ID:             "step-1",
		Title:          "Build an HTTP service",
		Intent:         task.IntentImplementation,
		Status:         task.StepReady,
		DynamicTargets: true,
	})
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	ev := task.TurnEvidence{
		FilesModified: map[string]string{
			"server.go": strings.Repeat("a", 64),
		},
	}

	assessment, updated, applied, err := store.EvaluateAndRecordAssessment(
		context.Background(),
		pt.ID,
		"step-1",
		"run-1:turn-1",
		task.IntentImplementation,
		ev,
		time.Now(),
		wsDir,
	)
	if err != nil || !applied {
		t.Fatalf("turn evaluation failed: %v, applied: %v", err, applied)
	}
	if assessment.Verdict != task.VerdictProgress {
		t.Fatalf("verdict = %v, want VerdictProgress", assessment.Verdict)
	}

	s := updated.FindStep("step-1")
	expectedTargets := []string{"server.go"}
	if !reflect.DeepEqual(s.TargetFiles, expectedTargets) {
		t.Errorf("updated TargetFiles = %v, want %v", s.TargetFiles, expectedTargets)
	}
	if s.DynamicTargets {
		t.Errorf("DynamicTargets = true, want false after adoption")
	}
	if s.Progress.StallStreak != 0 {
		t.Errorf("stall streak = %d, want 0", s.Progress.StallStreak)
	}

	// Verify persistence: re-load task from disk independently
	reloaded, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("reload task: %v", err)
	}
	sRel := reloaded.FindStep("step-1")
	if !reflect.DeepEqual(sRel.TargetFiles, expectedTargets) {
		t.Errorf("reloaded TargetFiles = %v, want %v", sRel.TargetFiles, expectedTargets)
	}
	if sRel.DynamicTargets {
		t.Errorf("reloaded DynamicTargets = true, want false")
	}
}

func TestDynamicTargets_SubsequentOutOfScopeModificationStalls(t *testing.T) {
	store, _ := newTestStore(t)
	wsDir := t.TempDir()

	serverPath := filepath.Join(wsDir, "server.go")
	if err := os.WriteFile(serverPath, []byte("package main\n"), 0644); err != nil {
		t.Fatal(err)
	}
	unrelatedPath := filepath.Join(wsDir, "unrelated.go")
	if err := os.WriteFile(unrelatedPath, []byte("package other\n"), 0644); err != nil {
		t.Fatal(err)
	}

	pt := task.NewTask("task-scope", "Build an HTTP service")
	pt.Steps = append(pt.Steps, task.PlanStep{
		ID:             "step-1",
		Title:          "Build an HTTP service",
		Intent:         task.IntentImplementation,
		Status:         task.StepReady,
		DynamicTargets: true,
	})
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	// Turn 1: Adopts server.go
	ev1 := task.TurnEvidence{
		FilesModified: map[string]string{
			"server.go": strings.Repeat("1", 64),
		},
	}
	_, _, _, err := store.EvaluateAndRecordAssessment(
		context.Background(),
		pt.ID,
		"step-1",
		"run-1:turn-1",
		task.IntentImplementation,
		ev1,
		time.Now(),
		wsDir,
	)
	if err != nil {
		t.Fatalf("turn 1 adoption failed: %v", err)
	}

	// Turn 2: Attempt out-of-scope modification to unrelated.go only
	ev2 := task.TurnEvidence{
		FilesModified: map[string]string{
			"unrelated.go": strings.Repeat("2", 64),
		},
	}
	assessment2, updated2, applied2, err := store.EvaluateAndRecordAssessment(
		context.Background(),
		pt.ID,
		"step-1",
		"run-1:turn-2",
		task.IntentImplementation,
		ev2,
		time.Now(),
		wsDir,
	)
	if err != nil || !applied2 {
		t.Fatalf("turn 2 failed: %v, applied: %v", err, applied2)
	}
	if assessment2.Verdict != task.VerdictStalled {
		t.Fatalf("turn 2 verdict = %v, want VerdictStalled for out-of-scope edit", assessment2.Verdict)
	}
	if !strings.Contains(assessment2.Reason, "unrelated file modifications outside target scope") {
		t.Errorf("turn 2 unexpected reason: %q", assessment2.Reason)
	}
	s2 := updated2.FindStep("step-1")
	if s2.Progress.StallStreak != 1 {
		t.Errorf("turn 2 stall streak = %d, want 1", s2.Progress.StallStreak)
	}
}

func TestDynamicTargets_InvalidPathRejected_NoPartialMutation(t *testing.T) {
	store, _ := newTestStore(t)
	wsDir := t.TempDir()

	pt := task.NewTask("task-invalid", "Build an HTTP service")
	pt.Steps = append(pt.Steps, task.PlanStep{
		ID:             "step-1",
		Title:          "Build an HTTP service",
		Intent:         task.IntentImplementation,
		Status:         task.StepReady,
		DynamicTargets: true,
	})
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	// Attempt adoption with traversal path
	ev := task.TurnEvidence{
		FilesModified: map[string]string{
			"../escaped.go": strings.Repeat("e", 64),
		},
	}
	assessment, updated, applied, err := store.EvaluateAndRecordAssessment(
		context.Background(),
		pt.ID,
		"step-1",
		"run-1:turn-1",
		task.IntentImplementation,
		ev,
		time.Now(),
		wsDir,
	)
	if err != nil || !applied {
		t.Fatalf("eval failed: %v, applied: %v", err, applied)
	}
	if assessment.Verdict != task.VerdictStalled {
		t.Fatalf("verdict = %v, want VerdictStalled", assessment.Verdict)
	}
	if !strings.Contains(assessment.Reason, "target adoption failed") {
		t.Errorf("reason = %q, want mention of target adoption failed", assessment.Reason)
	}

	s := updated.FindStep("step-1")
	if len(s.TargetFiles) != 0 {
		t.Errorf("TargetFiles mutated to %v on invalid path!", s.TargetFiles)
	}
	if !s.DynamicTargets {
		t.Errorf("DynamicTargets prematurely flipped to false!")
	}
}

func TestDynamicTargets_SensitivePathRejected(t *testing.T) {
	store, _ := newTestStore(t)
	wsDir := t.TempDir()

	pt := task.NewTask("task-sensitive", "Build an HTTP service")
	pt.Steps = append(pt.Steps, task.PlanStep{
		ID:             "step-1",
		Title:          "Build an HTTP service",
		Intent:         task.IntentImplementation,
		Status:         task.StepReady,
		DynamicTargets: true,
	})
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	// Attempt adoption of sensitive .env
	ev := task.TurnEvidence{
		FilesModified: map[string]string{
			".env": strings.Repeat("s", 64),
		},
	}
	assessment, updated, applied, err := store.EvaluateAndRecordAssessment(
		context.Background(),
		pt.ID,
		"step-1",
		"run-1:turn-1",
		task.IntentImplementation,
		ev,
		time.Now(),
		wsDir,
	)
	if err != nil || !applied {
		t.Fatalf("eval failed: %v, applied: %v", err, applied)
	}
	if assessment.Verdict != task.VerdictStalled {
		t.Fatalf("verdict = %v, want VerdictStalled", assessment.Verdict)
	}
	if !strings.Contains(assessment.Reason, "sensitive path") {
		t.Errorf("reason = %q, want mention of sensitive path", assessment.Reason)
	}

	s := updated.FindStep("step-1")
	if len(s.TargetFiles) != 0 {
		t.Errorf("TargetFiles mutated to %v on sensitive path!", s.TargetFiles)
	}
	if !s.DynamicTargets {
		t.Errorf("DynamicTargets prematurely flipped to false!")
	}
}

func TestDynamicTargets_RepeatedNoOpAccumulatesStalls(t *testing.T) {
	store, _ := newTestStore(t)
	pt := task.NewTask("task-noop", "Build an HTTP service")
	pt.Steps = append(pt.Steps, task.PlanStep{
		ID:             "step-1",
		Title:          "Build an HTTP service",
		Intent:         task.IntentImplementation,
		Status:         task.StepReady,
		DynamicTargets: true,
	})
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	emptyEvidence := task.TurnEvidence{}

	// Turn 1 no-op
	a1, u1, _, err := store.EvaluateAndRecordAssessment(
		context.Background(),
		pt.ID,
		"step-1",
		"run-1:turn-1",
		task.IntentImplementation,
		emptyEvidence,
		time.Now(),
	)
	if err != nil {
		t.Fatalf("turn 1 failed: %v", err)
	}
	if a1.Verdict != task.VerdictStalled {
		t.Errorf("turn 1 verdict = %v, want VerdictStalled", a1.Verdict)
	}
	if u1.FindStep("step-1").Progress.StallStreak != 1 {
		t.Errorf("turn 1 streak = %d, want 1", u1.FindStep("step-1").Progress.StallStreak)
	}

	// Turn 2 repeated no-op
	a2, u2, _, err := store.EvaluateAndRecordAssessment(
		context.Background(),
		pt.ID,
		"step-1",
		"run-1:turn-2",
		task.IntentImplementation,
		emptyEvidence,
		time.Now(),
	)
	if err != nil {
		t.Fatalf("turn 2 failed: %v", err)
	}
	if a2.Verdict != task.VerdictStalled {
		t.Errorf("turn 2 verdict = %v, want VerdictStalled", a2.Verdict)
	}
	if u2.FindStep("step-1").Progress.StallStreak != 2 {
		t.Errorf("turn 2 streak = %d, want 2", u2.FindStep("step-1").Progress.StallStreak)
	}
}

func TestDynamicTargets_ExplicitTargetsRetainStrictBehavior(t *testing.T) {
	store, _ := newTestStore(t)
	pt := task.NewTask("task-explicit", "Build an HTTP service")
	pt.Steps = append(pt.Steps, task.PlanStep{
		ID:             "step-1",
		Title:          "Build an HTTP service",
		Intent:         task.IntentImplementation,
		Status:         task.StepReady,
		TargetFiles:    []string{"declared.go"},
		DynamicTargets: false,
	})
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	// Modification to declared target
	ev1 := task.TurnEvidence{
		FilesModified: map[string]string{
			"declared.go": strings.Repeat("d", 64),
		},
	}
	a1, u1, _, err := store.EvaluateAndRecordAssessment(
		context.Background(),
		pt.ID,
		"step-1",
		"run-1:turn-1",
		task.IntentImplementation,
		ev1,
		time.Now(),
	)
	if err != nil {
		t.Fatalf("turn 1 failed: %v", err)
	}
	if a1.Verdict != task.VerdictProgress {
		t.Errorf("turn 1 verdict = %v, want VerdictProgress", a1.Verdict)
	}
	if u1.FindStep("step-1").Progress.StallStreak != 0 {
		t.Errorf("turn 1 streak = %d, want 0", u1.FindStep("step-1").Progress.StallStreak)
	}
}

func TestDynamicTargets_RestartAndResumePreservesTargets(t *testing.T) {
	tasksDir := t.TempDir()
	store1 := task.NewStore(tasksDir)
	wsDir := t.TempDir()

	file1 := filepath.Join(wsDir, "app.go")
	if err := os.WriteFile(file1, []byte("package app\n"), 0644); err != nil {
		t.Fatal(err)
	}

	pt := task.NewTask("task-restart", "Test restart persistence")
	pt.Steps = append(pt.Steps, task.PlanStep{
		ID:             "step-1",
		Title:          "Build app",
		Intent:         task.IntentImplementation,
		Status:         task.StepReady,
		DynamicTargets: true,
	})
	if err := store1.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	// Turn 1 adopts app.go
	ev1 := task.TurnEvidence{
		FilesModified: map[string]string{
			"app.go": strings.Repeat("1", 64),
		},
	}
	_, _, _, err := store1.EvaluateAndRecordAssessment(
		context.Background(),
		pt.ID,
		"step-1",
		"run-1:turn-1",
		task.IntentImplementation,
		ev1,
		time.Now(),
		wsDir,
	)
	if err != nil {
		t.Fatalf("adoption turn failed: %v", err)
	}

	// Restart store
	store2 := task.NewStore(tasksDir)
	loaded, err := store2.Load(pt.ID)
	if err != nil {
		t.Fatalf("store2 load failed: %v", err)
	}
	s := loaded.FindStep("step-1")
	if !reflect.DeepEqual(s.TargetFiles, []string{"app.go"}) {
		t.Fatalf("restarted TargetFiles = %v, want [app.go]", s.TargetFiles)
	}
	if s.DynamicTargets {
		t.Fatalf("restarted DynamicTargets = true, want false")
	}

	// Turn 2 resume with another edit to adopted app.go
	ev2 := task.TurnEvidence{
		FilesModified: map[string]string{
			"app.go": strings.Repeat("2", 64),
		},
	}
	a2, _, _, err := store2.EvaluateAndRecordAssessment(
		context.Background(),
		pt.ID,
		"step-1",
		"run-1:turn-2",
		task.IntentImplementation,
		ev2,
		time.Now(),
		wsDir,
	)
	if err != nil {
		t.Fatalf("turn 2 resume failed: %v", err)
	}
	if a2.Verdict != task.VerdictProgress {
		t.Errorf("turn 2 verdict = %v, want VerdictProgress", a2.Verdict)
	}
}

func TestDynamicTargets_BackwardCompatibilityLegacyTask(t *testing.T) {
	store, _ := newTestStore(t)

	// Simulate an existing task created by Phase 6.6 CLI that previously stalled
	// on missing target declarations.
	pt := task.NewTask("task-legacy", "Legacy HTTP server")
	pt.Steps = append(pt.Steps, task.PlanStep{
		ID:          "step-1",
		Title:       "Legacy step",
		Intent:      task.IntentImplementation,
		Status:      task.StepReady,
		TargetFiles: nil,
		// DynamicTargets is false (omitted from legacy JSON)
		DynamicTargets: false,
		Progress: &task.StepProgress{
			StallStreak:      5,
			CumulativeStalls: 5,
			LastVerdict:      task.VerdictStalled,
			LastReason:       "missing target declarations: no target files declared for implementation step",
			History:          task.NewStepEvaluationHistory(),
		},
	})
	if err := store.Save(pt); err != nil {
		t.Fatalf("save legacy task: %v", err)
	}

	// Load via Store.Load: backward compatibility enables DynamicTargets
	loaded, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("load legacy task: %v", err)
	}
	st := loaded.FindStep("step-1")
	if !st.DynamicTargets {
		t.Errorf("expected legacy task step to have DynamicTargets enabled on load")
	}
}
