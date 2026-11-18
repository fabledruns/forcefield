package task_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"forcefield/internal/task"
)

// -------------------------------------------------------------------------
// Streak Transition Tests
// -------------------------------------------------------------------------

func TestStepProgress_ResetOnProgress(t *testing.T) {
	step := &task.PlanStep{
		ID:     "step-1",
		Title:  "Test Step",
		Intent: task.IntentImplementation,
		Status: task.StepRunning,
		Progress: &task.StepProgress{
			StallStreak:       4,
			OscillationStreak: 2,
		},
	}

	assessment := task.ProgressAssessment{
		Verdict: task.VerdictProgress,
		Reason:  "novel edits applied",
	}
	evidence := task.TurnEvidence{
		FilesModified: map[string]string{"main.go": "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"},
	}
	now := time.Now()

	applied, err := step.RecordAssessment("turn-1", assessment, evidence, now)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !applied {
		t.Fatal("expected assessment to be applied")
	}

	if step.Progress.StallStreak != 0 {
		t.Fatalf("expected StallStreak = 0 on progress, got %d", step.Progress.StallStreak)
	}
	if step.Progress.OscillationStreak != 0 {
		t.Fatalf("expected OscillationStreak = 0 on progress, got %d", step.Progress.OscillationStreak)
	}
	if step.Progress.LastVerdict != task.VerdictProgress {
		t.Fatalf("expected LastVerdict = VerdictProgress, got %v", step.Progress.LastVerdict)
	}
	if step.Progress.LastReason != "novel edits applied" {
		t.Fatalf("expected LastReason to be set, got %q", step.Progress.LastReason)
	}
}

func TestStepProgress_IncrementOnStall(t *testing.T) {
	step := &task.PlanStep{
		ID:     "step-1",
		Title:  "Test Step",
		Intent: task.IntentImplementation,
		Status: task.StepRunning,
	}

	now := time.Now()
	for i := 1; i <= 3; i++ {
		assessment := task.ProgressAssessment{
			Verdict: task.VerdictStalled,
			Reason:  fmt.Sprintf("no edits turn %d", i),
		}
		applied, err := step.RecordAssessment(fmt.Sprintf("turn-%d", i), assessment, task.TurnEvidence{}, now)
		if err != nil {
			t.Fatalf("turn %d: unexpected error: %v", i, err)
		}
		if !applied {
			t.Fatalf("turn %d: expected applied = true", i)
		}
		if step.Progress.StallStreak != i {
			t.Fatalf("turn %d: expected StallStreak = %d, got %d", i, i, step.Progress.StallStreak)
		}
		if step.Progress.OscillationStreak != 0 {
			t.Fatalf("turn %d: expected OscillationStreak = 0, got %d", i, step.Progress.OscillationStreak)
		}
	}
}

func TestStepProgress_OscillationTracking(t *testing.T) {
	step := &task.PlanStep{
		ID:     "step-1",
		Title:  "Oscillation Step",
		Intent: task.IntentImplementation,
		Status: task.StepRunning,
	}

	now := time.Now()

	// 1. Ordinary stall
	applied, err := step.RecordAssessment("turn-1", task.ProgressAssessment{Verdict: task.VerdictStalled}, task.TurnEvidence{}, now)
	if err != nil || !applied {
		t.Fatalf("turn 1 failed: %v", err)
	}
	if step.Progress.StallStreak != 1 || step.Progress.OscillationStreak != 0 {
		t.Fatalf("turn 1: expected stall=1 osc=0, got stall=%d osc=%d", step.Progress.StallStreak, step.Progress.OscillationStreak)
	}

	// 2. First oscillation: stall streak increments, oscillation streak increments
	applied, err = step.RecordAssessment("turn-2", task.ProgressAssessment{Verdict: task.VerdictOscillating}, task.TurnEvidence{}, now)
	if err != nil || !applied {
		t.Fatalf("turn 2 failed: %v", err)
	}
	if step.Progress.StallStreak != 2 || step.Progress.OscillationStreak != 1 {
		t.Fatalf("turn 2: expected stall=2 osc=1, got stall=%d osc=%d", step.Progress.StallStreak, step.Progress.OscillationStreak)
	}

	// 3. Second oscillation: both increment again
	applied, err = step.RecordAssessment("turn-3", task.ProgressAssessment{Verdict: task.VerdictOscillating}, task.TurnEvidence{}, now)
	if err != nil || !applied {
		t.Fatalf("turn 3 failed: %v", err)
	}
	if step.Progress.StallStreak != 3 || step.Progress.OscillationStreak != 2 {
		t.Fatalf("turn 3: expected stall=3 osc=2, got stall=%d osc=%d", step.Progress.StallStreak, step.Progress.OscillationStreak)
	}

	// 4. Ordinary stall: stall increments to 4, oscillation streak resets to 0
	applied, err = step.RecordAssessment("turn-4", task.ProgressAssessment{Verdict: task.VerdictStalled}, task.TurnEvidence{}, now)
	if err != nil || !applied {
		t.Fatalf("turn 4 failed: %v", err)
	}
	if step.Progress.StallStreak != 4 || step.Progress.OscillationStreak != 0 {
		t.Fatalf("turn 4: expected stall=4 osc=0, got stall=%d osc=%d", step.Progress.StallStreak, step.Progress.OscillationStreak)
	}
}

func TestStepProgress_InconclusiveLeavesStreaksUnchanged(t *testing.T) {
	step := &task.PlanStep{
		ID:     "step-1",
		Title:  "Step",
		Intent: task.IntentImplementation,
		Status: task.StepRunning,
		Progress: &task.StepProgress{
			StallStreak:       3,
			OscillationStreak: 1,
			LastVerdict:       task.VerdictOscillating,
			LastReason:        "previous oscillation",
		},
	}

	now := time.Now()
	assessment := task.ProgressAssessment{
		Verdict: task.VerdictInconclusive,
		Reason:  "missing evidence",
	}

	applied, err := step.RecordAssessment("turn-inconclusive", assessment, task.TurnEvidence{}, now)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !applied {
		t.Fatal("expected applied = true")
	}

	// Requirement 5: Inconclusive assessments must not count as progress or as a stall.
	if step.Progress.StallStreak != 3 {
		t.Fatalf("expected StallStreak = 3 unchanged, got %d", step.Progress.StallStreak)
	}
	if step.Progress.OscillationStreak != 1 {
		t.Fatalf("expected OscillationStreak = 1 unchanged, got %d", step.Progress.OscillationStreak)
	}
	if step.Progress.LastVerdict != task.VerdictInconclusive {
		t.Fatalf("expected LastVerdict = VerdictInconclusive, got %v", step.Progress.LastVerdict)
	}
	if step.Progress.LastReason != "missing evidence" {
		t.Fatalf("expected LastReason updated, got %q", step.Progress.LastReason)
	}
}

func TestStepProgress_StepIsolation(t *testing.T) {
	tsk := task.NewTask("Two Steps", "Isolation Test")
	tsk.Steps = []task.PlanStep{
		{ID: "step-1", Title: "Step 1", Intent: task.IntentImplementation, Status: task.StepRunning},
		{ID: "step-2", Title: "Step 2", Intent: task.IntentVerification, Status: task.StepReady},
	}
	tsk.ActiveStepID = "step-1"

	now := time.Now()

	// Record 3 stalls on Step 1
	for i := 1; i <= 3; i++ {
		_, err := tsk.RecordStepAssessment("step-1", fmt.Sprintf("turn-%d", i), task.ProgressAssessment{Verdict: task.VerdictStalled}, task.TurnEvidence{}, now)
		if err != nil {
			t.Fatalf("record on step-1 failed: %v", err)
		}
	}

	s1 := tsk.FindStep("step-1")
	if s1.Progress.StallStreak != 3 {
		t.Fatalf("expected step-1 stall streak 3, got %d", s1.Progress.StallStreak)
	}

	// Transition active step to Step 2
	tsk.ActiveStepID = "step-2"
	s2 := tsk.FindStep("step-2")
	if s2.Progress != nil {
		t.Fatalf("expected step-2 progress to be nil before running, got %+v", s2.Progress)
	}

	// Record 1 stall on Step 2
	_, err := tsk.RecordStepAssessment("step-2", "turn-step2-1", task.ProgressAssessment{Verdict: task.VerdictStalled}, task.TurnEvidence{}, now)
	if err != nil {
		t.Fatalf("record on step-2 failed: %v", err)
	}

	// Requirement 6: Changing the active step must not inherit the previous step's stall streak.
	if s2.Progress.StallStreak != 1 {
		t.Fatalf("expected step-2 stall streak = 1, got %d", s2.Progress.StallStreak)
	}
	if s1.Progress.StallStreak != 3 {
		t.Fatalf("expected step-1 stall streak to remain 3, got %d", s1.Progress.StallStreak)
	}
}

// -------------------------------------------------------------------------
// Idempotency & Bounded Replay Tests
// -------------------------------------------------------------------------

func TestStepProgress_DuplicateAssessmentReplay(t *testing.T) {
	step := &task.PlanStep{
		ID:     "step-1",
		Title:  "Step",
		Intent: task.IntentImplementation,
		Status: task.StepRunning,
	}

	now := time.Now()
	assessment := task.ProgressAssessment{
		Verdict: task.VerdictStalled,
		Reason:  "stalled turn",
	}

	// 1. Initial application
	applied1, err := step.RecordAssessment("run-1:turn-1", assessment, task.TurnEvidence{}, now)
	if err != nil || !applied1 {
		t.Fatalf("initial apply failed: applied=%v, err=%v", applied1, err)
	}
	if step.Progress.StallStreak != 1 {
		t.Fatalf("expected StallStreak = 1, got %d", step.Progress.StallStreak)
	}

	// 2. Replay of same assessment ID
	applied2, err := step.RecordAssessment("run-1:turn-1", assessment, task.TurnEvidence{}, now)
	if err != nil {
		t.Fatalf("replay error: %v", err)
	}
	if applied2 {
		t.Fatal("expected duplicate replay to return applied = false")
	}

	// Streaks must NOT have incremented
	if step.Progress.StallStreak != 1 {
		t.Fatalf("replayed assessment must not increment StallStreak, got %d", step.Progress.StallStreak)
	}
}

func TestStepProgress_BoundedReplayEviction(t *testing.T) {
	step := &task.PlanStep{
		ID:     "step-1",
		Title:  "Step",
		Intent: task.IntentImplementation,
		Status: task.StepRunning,
	}

	now := time.Now()

	// Apply 1 initial assessment ("id-0")
	applied, err := step.RecordAssessment("id-0", task.ProgressAssessment{Verdict: task.VerdictStalled}, task.TurnEvidence{}, now)
	if err != nil || !applied {
		t.Fatalf("id-0 apply failed: %v", err)
	}
	if step.Progress.StallStreak != 1 {
		t.Fatalf("expected stall streak 1, got %d", step.Progress.StallStreak)
	}

	// Now record 16 distinct assessments ("id-1" .. "id-16")
	for i := 1; i <= task.MaxRecentAssessments; i++ {
		id := fmt.Sprintf("id-%d", i)
		applied, err := step.RecordAssessment(id, task.ProgressAssessment{Verdict: task.VerdictStalled}, task.TurnEvidence{}, now)
		if err != nil || !applied {
			t.Fatalf("%s apply failed: %v", id, err)
		}
	}

	// Total stall streak is now 17
	if step.Progress.StallStreak != 17 {
		t.Fatalf("expected stall streak 17, got %d", step.Progress.StallStreak)
	}

	// RecentAssessmentIDs has capacity 16; "id-0" was evicted!
	if len(step.Progress.RecentAssessmentIDs) != task.MaxRecentAssessments {
		t.Fatalf("expected RecentAssessmentIDs bounded to %d, got %d", task.MaxRecentAssessments, len(step.Progress.RecentAssessmentIDs))
	}

	// Replaying "id-16" (still in the 16-entry window) is rejected
	appliedReplayInWindow, err := step.RecordAssessment("id-16", task.ProgressAssessment{Verdict: task.VerdictStalled}, task.TurnEvidence{}, now)
	if err != nil || appliedReplayInWindow {
		t.Fatalf("expected id-16 replay to be rejected: applied=%v, err=%v", appliedReplayInWindow, err)
	}
	if step.Progress.StallStreak != 17 {
		t.Fatalf("stall streak must remain 17 after in-window replay, got %d", step.Progress.StallStreak)
	}

	// Replaying "id-0" (evicted beyond the 16-entry window) is accepted,
	// verifying the documented bounded replay guarantee
	appliedEvicted, err := step.RecordAssessment("id-0", task.ProgressAssessment{Verdict: task.VerdictStalled}, task.TurnEvidence{}, now)
	if err != nil || !appliedEvicted {
		t.Fatalf("expected evicted id-0 to be processed under bounded guarantee: applied=%v, err=%v", appliedEvicted, err)
	}
	if step.Progress.StallStreak != 18 {
		t.Fatalf("expected stall streak to increment to 18 after evicted ID re-run, got %d", step.Progress.StallStreak)
	}
}

// -------------------------------------------------------------------------
// Revision History Serialization & Unmarshal Tests
// -------------------------------------------------------------------------

func TestStepProgress_FileRevisionHistory_JSONRoundTrip(t *testing.T) {
	hist := task.NewFileRevisionHistory(4)
	hist.Observe("src/main.go", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	hist.Observe("src/main.go", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	hist.Observe("pkg\\sub\\util.go", "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc")

	data, err := json.Marshal(hist)
	if err != nil {
		t.Fatalf("marshal error: %v", err)
	}

	var loaded task.FileRevisionHistory
	if err := json.Unmarshal(data, &loaded); err != nil {
		t.Fatalf("unmarshal error: %v", err)
	}

	if loaded.Capacity() != 4 {
		t.Fatalf("expected capacity 4, got %d", loaded.Capacity())
	}

	mainRevs := loaded.GetHistory("src/main.go")
	if len(mainRevs) != 2 || mainRevs[0] != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" || mainRevs[1] != "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb" {
		t.Fatalf("unexpected main.go history: %v", mainRevs)
	}

	utilRevs := loaded.GetHistory("pkg/sub/util.go")
	if len(utilRevs) != 1 || utilRevs[0] != "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc" {
		t.Fatalf("unexpected util.go history: %v", utilRevs)
	}
}

// -------------------------------------------------------------------------
// Store Persistence & Recovery Tests
// -------------------------------------------------------------------------

func TestStepProgress_PersistenceAcrossRestart(t *testing.T) {
	tempDir := t.TempDir()
	store1 := task.NewStore(tempDir)

	taskItem := task.NewTask("Persistence Test", "Test streak survival")
	taskItem.Steps = []task.PlanStep{
		{ID: "step-1", Title: "Implementation", Intent: task.IntentImplementation, Status: task.StepRunning, TargetFiles: []string{"pkg/calc.go"}},
	}
	taskItem.ActiveStepID = "step-1"
	if err := store1.Save(taskItem); err != nil {
		t.Fatalf("save initial task failed: %v", err)
	}

	now := time.Now()
	evidence := task.TurnEvidence{
		FilesModified: map[string]string{
			"pkg/calc.go": "1111111111111111111111111111111111111111111111111111111111111111",
		},
		FilesVisited: []string{"pkg/calc.go"},
	}

	// Record assessment via Store.RecordAssessment
	ctx := context.Background()
	_, err := store1.RecordAssessment(
		ctx,
		taskItem.ID,
		"step-1",
		"run-1:turn-1",
		task.ProgressAssessment{Verdict: task.VerdictProgress, Reason: "initial implementation"},
		evidence,
		now,
	)
	if err != nil {
		t.Fatalf("RecordAssessment failed: %v", err)
	}

	// Now simulate process restart: instantiate a completely new Store pointing at tempDir
	store2 := task.NewStore(tempDir)
	reloaded, err := store2.Load(taskItem.ID)
	if err != nil {
		t.Fatalf("reload failed: %v", err)
	}

	step := reloaded.FindStep("step-1")
	if step == nil || step.Progress == nil {
		t.Fatalf("expected step-1 with non-nil Progress after reload, got %+v", step)
	}

	if step.Progress.StallStreak != 0 {
		t.Fatalf("expected StallStreak = 0, got %d", step.Progress.StallStreak)
	}
	if step.Progress.LastVerdict != task.VerdictProgress {
		t.Fatalf("expected LastVerdict = VerdictProgress, got %v", step.Progress.LastVerdict)
	}
	if step.Progress.LastReason != "initial implementation" {
		t.Fatalf("expected LastReason preserved, got %q", step.Progress.LastReason)
	}
	if step.Progress.LastAssessmentID != "run-1:turn-1" {
		t.Fatalf("expected LastAssessmentID preserved, got %q", step.Progress.LastAssessmentID)
	}

	// Verify revision history survived persistence
	hash, ok := step.Progress.History.Revisions.LatestHash("pkg/calc.go")
	if !ok || hash != "1111111111111111111111111111111111111111111111111111111111111111" {
		t.Fatalf("expected calc.go hash preserved in history, got %s (ok=%v)", hash, ok)
	}

	// Verify evaluated turn progress on next turn uses the restored history correctly
	nextEvidence := task.TurnEvidence{
		FilesModified: map[string]string{
			"pkg/calc.go": "1111111111111111111111111111111111111111111111111111111111111111", // unchanged!
		},
	}
	eval := task.EvaluateTurnProgress(task.IntentImplementation, step.Progress.History, nextEvidence)
	if eval.Verdict != task.VerdictStalled {
		t.Fatalf("expected unchanged edit against restored history to be VerdictStalled, got %v", eval.Verdict)
	}
}

func TestStepProgress_ConcurrentLockSafety(t *testing.T) {
	tempDir := t.TempDir()
	store := task.NewStore(tempDir)

	taskItem := task.NewTask("Concurrency Test", "Lock safety")
	taskItem.Steps = []task.PlanStep{
		{ID: "step-1", Title: "Step 1", Intent: task.IntentImplementation, Status: task.StepRunning},
	}
	taskItem.ActiveStepID = "step-1"
	if err := store.Save(taskItem); err != nil {
		t.Fatalf("initial save failed: %v", err)
	}

	// Run 10 concurrent distinct assessments on step-1
	var wg sync.WaitGroup
	errCh := make(chan error, 10)

	for i := 1; i <= 10; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ctx := context.Background()
			assessmentID := fmt.Sprintf("turn-%02d", idx)
			_, err := store.RecordAssessment(
				ctx,
				taskItem.ID,
				"step-1",
				assessmentID,
				task.ProgressAssessment{Verdict: task.VerdictStalled, Reason: fmt.Sprintf("stall %d", idx)},
				task.TurnEvidence{},
				time.Now(),
			)
			if err != nil {
				errCh <- err
			}
		}(i)
	}

	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatalf("concurrent assessment failed: %v", err)
	}

	finalTask, err := store.Load(taskItem.ID)
	if err != nil {
		t.Fatalf("load after concurrent updates failed: %v", err)
	}

	step := finalTask.FindStep("step-1")
	if step == nil || step.Progress == nil {
		t.Fatal("step or progress is nil")
	}

	// Exactly 10 distinct assessments executed, stall streak must be 10!
	if step.Progress.StallStreak != 10 {
		t.Fatalf("expected StallStreak = 10 from serialized concurrent updates, got %d", step.Progress.StallStreak)
	}
	if len(step.Progress.RecentAssessmentIDs) != 10 {
		t.Fatalf("expected 10 recent assessment IDs, got %d", len(step.Progress.RecentAssessmentIDs))
	}
}

// -------------------------------------------------------------------------
// Schema Migration & Compatibility Tests
// -------------------------------------------------------------------------

func TestStepProgress_V1ToV2Migration(t *testing.T) {
	tempDir := t.TempDir()
	store := task.NewStore(tempDir)

	taskID := "task-v1"
	path, _ := store.TaskPath(taskID)

	// Authentic schema v1 file without progress field
	v1JSON := []byte(`{
		"version": 1,
		"id": "task-v1",
		"title": "V1 Task",
		"objective": "Test v1 migration",
		"status": "running",
		"created_at": "2026-11-16T12:00:00Z",
		"updated_at": "2026-11-16T12:00:00Z",
		"active_step_id": "s1",
		"budget": {
			"max_iterations": 0,
			"max_runs": 10,
			"max_turns_per_run": 30,
			"max_stall_streak": 5
		},
		"steps": [
			{
				"id": "s1",
				"title": "Step 1",
				"intent": "implementation",
				"status": "running"
			}
		],
		"runs": [],
		"steering": []
	}`)

	if err := os.WriteFile(path, v1JSON, 0600); err != nil {
		t.Fatalf("write v1 file failed: %v", err)
	}

	// Load via Store
	loaded, err := store.Load(taskID)
	if err != nil {
		t.Fatalf("failed to load v1 task: %v", err)
	}

	// 1. Version must be upgraded to CurrentSchemaVersion (2)
	if loaded.Version != task.CurrentSchemaVersion {
		t.Fatalf("expected version upgraded to %d, got %d", task.CurrentSchemaVersion, loaded.Version)
	}

	// 2. All v1 fields preserved
	if loaded.Title != "V1 Task" || loaded.Objective != "Test v1 migration" || loaded.Status != task.TaskRunning {
		t.Fatalf("v1 task fields corrupted: %+v", loaded)
	}

	// 3. Step loaded with Progress == nil until initialized
	s1 := loaded.FindStep("s1")
	if s1 == nil {
		t.Fatal("s1 not found")
	}
	if s1.Progress != nil {
		t.Fatalf("expected Progress == nil on fresh v1 load, got %+v", s1.Progress)
	}

	// 4. Record assessment on s1
	ctx := context.Background()
	_, err = store.RecordAssessment(
		ctx,
		taskID,
		"s1",
		"turn-1",
		task.ProgressAssessment{Verdict: task.VerdictStalled, Reason: "stall on v1"},
		task.TurnEvidence{},
		time.Now(),
	)
	if err != nil {
		t.Fatalf("RecordAssessment on migrated task failed: %v", err)
	}

	// 5. Verify file on disk now has version 2 and progress
	rawOnDisk, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read file on disk failed: %v", err)
	}
	var probe struct {
		Version int `json:"version"`
		Steps   []struct {
			Progress *task.StepProgress `json:"progress"`
		} `json:"steps"`
	}
	if err := json.Unmarshal(rawOnDisk, &probe); err != nil {
		t.Fatalf("unmarshal disk task failed: %v", err)
	}
	if probe.Version != 2 {
		t.Fatalf("expected disk version 2, got %d", probe.Version)
	}
	if len(probe.Steps) != 1 || probe.Steps[0].Progress == nil || probe.Steps[0].Progress.StallStreak != 1 {
		t.Fatalf("expected disk progress populated with stall=1, got %+v", probe.Steps[0].Progress)
	}
}

func TestStepProgress_CorruptAndFutureVersionSafety(t *testing.T) {
	tempDir := t.TempDir()
	store := task.NewStore(tempDir)

	// 1. Corrupt task file
	corruptID := "corrupt-task"
	corruptPath, _ := store.TaskPath(corruptID)
	corruptData := []byte(`{"version": 2, "id": "corrupt-task", "title": "Truncated`)
	if err := os.WriteFile(corruptPath, corruptData, 0600); err != nil {
		t.Fatalf("failed to write corrupt file: %v", err)
	}

	_, err := store.Load(corruptID)
	if !errors.Is(err, task.ErrCorruptTask) {
		t.Fatalf("expected ErrCorruptTask, got: %v", err)
	}

	// RecordAssessment on corrupt file must fail closed and leave file intact
	_, err = store.RecordAssessment(context.Background(), corruptID, "s1", "a1", task.ProgressAssessment{Verdict: task.VerdictProgress}, task.TurnEvidence{}, time.Now())
	if err == nil {
		t.Fatal("expected RecordAssessment to fail on corrupt task")
	}
	contentAfter, _ := os.ReadFile(corruptPath)
	if string(contentAfter) != string(corruptData) {
		t.Fatal("corrupt file must not be modified or overwritten")
	}

	// 2. Future unsupported version (version 99)
	futureID := "future-task"
	futurePath, _ := store.TaskPath(futureID)
	futureData := []byte(`{"version": 99, "id": "future-task", "title": "Future", "objective": "Obj", "status": "pending"}`)
	if err := os.WriteFile(futurePath, futureData, 0600); err != nil {
		t.Fatalf("failed to write future file: %v", err)
	}

	_, err = store.Load(futureID)
	if !errors.Is(err, task.ErrUnsupportedVersion) {
		t.Fatalf("expected ErrUnsupportedVersion, got: %v", err)
	}

	// Save or RecordAssessment must refuse to overwrite future version
	futureTask := task.NewTaskWithID(futureID, "Future Overwrite", "Obj")
	err = store.Save(futureTask)
	if !errors.Is(err, task.ErrUnsupportedVersion) {
		t.Fatalf("expected ErrUnsupportedVersion on save refusal, got: %v", err)
	}
	contentFutureAfter, _ := os.ReadFile(futurePath)
	if string(contentFutureAfter) != string(futureData) {
		t.Fatal("future version file must remain untouched")
	}
}

func TestStepProgress_InvalidPersistedProgressFailsSafely(t *testing.T) {
	// 1. Negative stall streak
	p1 := &task.StepProgress{
		StallStreak: -1,
	}
	if err := p1.Validate(); err == nil {
		t.Fatal("expected error on negative stall streak")
	}

	// 2. Negative oscillation streak
	p2 := &task.StepProgress{
		OscillationStreak: -2,
	}
	if err := p2.Validate(); err == nil {
		t.Fatal("expected error on negative oscillation streak")
	}

	// 3. Invalid verdict string
	p3 := &task.StepProgress{
		LastVerdict: "totally_invalid_verdict",
	}
	if err := p3.Validate(); err == nil {
		t.Fatal("expected error on invalid last verdict")
	}

	// 4. Task validation failure
	tsk := task.NewTask("Invalid Progress", "Objective")
	tsk.Steps = []task.PlanStep{
		{
			ID:     "s1",
			Title:  "Step 1",
			Intent: task.IntentImplementation,
			Status: task.StepRunning,
			Progress: &task.StepProgress{
				StallStreak: -5,
			},
		},
	}
	if err := tsk.Validate(); err == nil {
		t.Fatal("expected tsk.Validate() to fail on step with invalid progress")
	}
}
