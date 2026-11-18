package cmd

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"forcefield/internal/providers"
	"forcefield/internal/recovery"
	"forcefield/internal/runtime"
	"forcefield/internal/session"
	"forcefield/internal/task"
)

func setupTestTaskStore(t *testing.T) (*task.Store, func()) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "tasks")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	store := task.NewStore(dir)
	oldResolver := taskStoreResolver
	taskStoreResolver = func() (*task.Store, error) {
		return store, nil
	}
	cleanup := func() {
		taskStoreResolver = oldResolver
	}
	return store, cleanup
}

func TestTaskStatus_List_Empty(t *testing.T) {
	_, cleanup := setupTestTaskStore(t)
	defer cleanup()

	var buf bytes.Buffer
	taskStatusCmd.SetOut(&buf)
	defer taskStatusCmd.SetOut(nil)

	if err := taskStatusCmd.RunE(taskStatusCmd, []string{}); err != nil {
		t.Fatalf("task status: %v", err)
	}
	if !strings.Contains(buf.String(), "No persistent tasks found.") {
		t.Errorf("expected empty task list message, got:\n%s", buf.String())
	}
}

func TestTaskStatus_List_MultipleTasks(t *testing.T) {
	store, cleanup := setupTestTaskStore(t)
	defer cleanup()

	t1 := task.NewTaskWithID("task-001", "Build Auth", "Implement oauth2")
	t1.Status = task.TaskPending
	if err := store.Save(t1); err != nil {
		t.Fatal(err)
	}

	t2 := task.NewTaskWithID("task-002", "Fix Bug", "Resolve memory leak")
	t2.Status = task.TaskRunning
	if err := store.Save(t2); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	taskStatusCmd.SetOut(&buf)
	defer taskStatusCmd.SetOut(nil)

	if err := taskStatusCmd.RunE(taskStatusCmd, []string{}); err != nil {
		t.Fatalf("task status: %v", err)
	}
	out := buf.String()
	for _, want := range []string{"task-001", "task-002", "pending", "running", "Build Auth", "Fix Bug"} {
		if !strings.Contains(out, want) {
			t.Errorf("task status list missing %q:\n%s", want, out)
		}
	}
}

func TestTaskStatus_Detail(t *testing.T) {
	store, cleanup := setupTestTaskStore(t)
	defer cleanup()

	pt := task.NewTaskWithID("task-detail-123", "Complex Architecture", "Refactor runtime pipeline")
	pt.Status = task.TaskRunning
	pt.ActiveStepID = "step-2"
	pt.ActiveRunID = "run-001"
	pt.Steps = []task.PlanStep{
		{
			ID:     "step-1",
			Title:  "Design interfaces",
			Intent: task.IntentResearch,
			Status: task.StepComplete,
		},
		{
			ID:          "step-2",
			Title:       "Implement engine",
			Intent:      task.IntentImplementation,
			Status:      task.StepRunning,
			TargetFiles: []string{"engine.go"},
			Progress: &task.StepProgress{
				StallStreak:       2,
				OscillationStreak: 0,
				CumulativeStalls:  4,
				LastVerdict:       task.VerdictStalled,
				LastReason:        "no target files modified",
			},
		},
	}
	pt.Budget = task.TaskBudget{
		MaxIterations:  100,
		MaxRuns:        10,
		MaxTurnsPerRun: 25,
		MaxStallStreak: 5,
		MaxMacroStalls: 15,
	}
	pt.Usage = task.TaskUsage{
		TotalIterations: 12,
		TotalRuns:       2,
		TotalTokens:     5432,
		TotalDuration:   45 * time.Second,
	}
	pt.Steering = []task.SteeringRecord{
		{
			ID:        "steer-1",
			TaskID:    pt.ID,
			Directive: "Ensure backward compatibility",
			Status:    task.SteeringPending,
			IssuedAt:  time.Now(),
		},
	}
	if err := store.Save(pt); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	taskStatusCmd.SetOut(&buf)
	defer taskStatusCmd.SetOut(nil)

	if err := taskStatusCmd.RunE(taskStatusCmd, []string{"task-detail-123"}); err != nil {
		t.Fatalf("task status <id>: %v", err)
	}
	out := buf.String()
	for _, want := range []string{
		"Task:        task-detail-123",
		"Title:       Complex Architecture",
		"Objective:   Refactor runtime pipeline",
		"Status:      running",
		"Active Run:  run-001",
		"Active Step: step-2",
		"Iterations:     12 / 100",
		"Runs:           2 / 10",
		"Turns / Run:    25 max",
		"Macro Ceiling:  15 max",
		"Tokens:         5432",
		"step-1 (research, complete)",
		"step-2 (implementation, running)",
		"Targets: engine.go",
		"stalls=2, oscillation=0, cumulative=4",
		"Steering (1 total: 1 pending",
		"Ensure backward compatibility",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("status details missing %q:\n%s", want, out)
		}
	}
}

func TestTaskPause_TransitionsState(t *testing.T) {
	store, cleanup := setupTestTaskStore(t)
	defer cleanup()

	pt := task.NewTaskWithID("task-pause-1", "Test", "Test")
	pt.Status = task.TaskRunning
	if err := store.Save(pt); err != nil {
		t.Fatal(err)
	}

	if err := taskPauseCmd.RunE(taskPauseCmd, []string{"task-pause-1", "waiting for spec review"}); err != nil {
		t.Fatalf("pause: %v", err)
	}

	loaded, err := store.Load("task-pause-1")
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Status != task.TaskPaused {
		t.Fatalf("task status = %q, want paused", loaded.Status)
	}

	// Pausing terminal task fails
	loaded.Status = task.TaskCancelled
	if err := store.Save(loaded); err != nil {
		t.Fatal(err)
	}
	if err := taskPauseCmd.RunE(taskPauseCmd, []string{"task-pause-1"}); err == nil {
		t.Fatal("expected error pausing cancelled task")
	}
}

func TestTaskCancel_Terminal(t *testing.T) {
	store, cleanup := setupTestTaskStore(t)
	defer cleanup()

	pt := task.NewTaskWithID("task-cancel-1", "Test", "Test")
	pt.Status = task.TaskRunning
	if err := store.Save(pt); err != nil {
		t.Fatal(err)
	}

	if err := taskCancelCmd.RunE(taskCancelCmd, []string{"task-cancel-1", "operator cancelled"}); err != nil {
		t.Fatalf("cancel: %v", err)
	}

	loaded, err := store.Load("task-cancel-1")
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Status != task.TaskCancelled {
		t.Fatalf("task status = %q, want cancelled", loaded.Status)
	}

	// Idempotent cancel
	if err := taskCancelCmd.RunE(taskCancelCmd, []string{"task-cancel-1"}); err != nil {
		t.Fatalf("second cancel should be idempotent, got: %v", err)
	}

	// Cannot run cancelled task
	code, err := runTaskSession(context.Background(), "task-cancel-1", "", 0)
	if err == nil || code != recovery.ExitTerminal {
		t.Fatalf("running cancelled task should return ExitTerminal, got code %d, err %v", code, err)
	}

	// Cannot resume cancelled task
	code, err = resumeTaskSession(context.Background(), "task-cancel-1", 0)
	if err == nil || code != recovery.ExitTerminal {
		t.Fatalf("resuming cancelled task should return ExitTerminal, got code %d, err %v", code, err)
	}
}

func TestTaskSteer_EnqueuesPending(t *testing.T) {
	store, cleanup := setupTestTaskStore(t)
	defer cleanup()

	pt := task.NewTaskWithID("task-steer-1", "Test", "Test")
	pt.Status = task.TaskRunning
	if err := store.Save(pt); err != nil {
		t.Fatal(err)
	}

	if err := taskSteerCmd.RunE(taskSteerCmd, []string{"task-steer-1", "use", "standard", "library", "only"}); err != nil {
		t.Fatalf("steer: %v", err)
	}

	loaded, err := store.Load("task-steer-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.Steering) != 1 {
		t.Fatalf("expected 1 steering record, found %d", len(loaded.Steering))
	}
	rec := loaded.Steering[0]
	if rec.Directive != "use standard library only" {
		t.Errorf("directive = %q, want 'use standard library only'", rec.Directive)
	}
	if rec.Status != task.SteeringPending {
		t.Errorf("status = %q, want pending", rec.Status)
	}
	if rec.InjectedAt != nil || rec.AcknowledgedAt != nil {
		t.Errorf("injected_at and acknowledged_at must be nil at enqueue time")
	}
}

func TestTaskSteer_DoesNotUnblockMacroStall(t *testing.T) {
	store, cleanup := setupTestTaskStore(t)
	defer cleanup()

	pt := task.NewTaskWithID("task-blocked-steer", "Test", "Test")
	pt.Status = task.TaskBlocked
	if err := store.Save(pt); err != nil {
		t.Fatal(err)
	}

	if err := taskSteerCmd.RunE(taskSteerCmd, []string{"task-blocked-steer", "try different approach"}); err != nil {
		t.Fatalf("steer on blocked task: %v", err)
	}

	loaded, err := store.Load("task-blocked-steer")
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Status != task.TaskBlocked {
		t.Fatalf("task status = %q, must remain blocked (steering alone must not unblock)", loaded.Status)
	}
}

func TestTaskRun_BlockedRequiresRearm(t *testing.T) {
	store, cleanup := setupTestTaskStore(t)
	defer cleanup()

	pt := task.NewTaskWithID("task-blocked-run", "Test", "Test")
	pt.Status = task.TaskBlocked
	if err := store.Save(pt); err != nil {
		t.Fatal(err)
	}

	code, err := runTaskSession(context.Background(), "task-blocked-run", "", 0)
	if err == nil || code != recovery.ExitNeedsHuman {
		t.Fatalf("run on blocked task should return ExitNeedsHuman, got code %d, err %v", code, err)
	}

	code, err = resumeTaskSession(context.Background(), "task-blocked-run", 0)
	if err == nil || code != recovery.ExitNeedsHuman {
		t.Fatalf("resume on blocked task should return ExitNeedsHuman, got code %d, err %v", code, err)
	}
}

func TestTaskRearm_AuditedGrant(t *testing.T) {
	store, cleanup := setupTestTaskStore(t)
	defer cleanup()

	pt := task.NewTaskWithID("task-rearm-1", "Test", "Test")
	pt.Status = task.TaskBlocked
	pt.ActiveStepID = "step-1"
	pt.Steps = []task.PlanStep{
		{
			ID:     "step-1",
			Title:  "failing step",
			Intent: task.IntentImplementation,
			Status: task.StepBlocked,
			Progress: &task.StepProgress{
				StallStreak:       5,
				OscillationStreak: 2,
				CumulativeStalls:  15,
			},
		},
	}
	if err := store.Save(pt); err != nil {
		t.Fatal(err)
	}

	taskRearmStep = "step-1"
	taskRearmOperator = "alice"
	taskRearmReason = "approved additional attempt"
	defer func() {
		taskRearmStep = ""
		taskRearmOperator = ""
		taskRearmReason = ""
	}()

	if err := taskRearmCmd.RunE(taskRearmCmd, []string{"task-rearm-1"}); err != nil {
		t.Fatalf("rearm: %v", err)
	}

	loaded, err := store.Load("task-rearm-1")
	if err != nil {
		t.Fatal(err)
	}
	// Task unblocked -> paused (ready for resume)
	if loaded.Status != task.TaskPaused {
		t.Fatalf("task status = %q, want paused", loaded.Status)
	}

	step := loaded.FindStep("step-1")
	if step == nil || step.Progress == nil {
		t.Fatal("step or progress is nil")
	}
	if step.Progress.StallStreak != 0 || step.Progress.OscillationStreak != 0 {
		t.Errorf("streaks not reset: stall=%d, osc=%d", step.Progress.StallStreak, step.Progress.OscillationStreak)
	}
	// Cumulative stalls remain monotonic
	if step.Progress.CumulativeStalls != 15 {
		t.Errorf("cumulative stalls = %d, want 15 (must remain monotonic)", step.Progress.CumulativeStalls)
	}
	if len(step.Progress.RearmAudits) != 1 {
		t.Fatalf("rearm audits count = %d, want 1", len(step.Progress.RearmAudits))
	}
	audit := step.Progress.RearmAudits[0]
	if audit.Operator != "alice" || audit.Reason != "approved additional attempt" {
		t.Errorf("unexpected audit record: %+v", audit)
	}
	if audit.CumulativeStallsAtGrant != 15 {
		t.Errorf("CumulativeStallsAtGrant = %d, want 15", audit.CumulativeStallsAtGrant)
	}

	// Now stalls since last grant is 0, permitting resume
	stallsSince, err := step.Progress.StallsSinceLastGrant()
	if err != nil {
		t.Fatalf("StallsSinceLastGrant error: %v", err)
	}
	if stallsSince != 0 {
		t.Errorf("stallsSince = %d, want 0", stallsSince)
	}
}

func TestTaskResume_SelectsLatestSession(t *testing.T) {
	store, cleanup := setupTestTaskStore(t)
	defer cleanup()

	pt := task.NewTaskWithID("task-resume-sess", "Test", "Test")
	pt.Status = task.TaskPaused
	pt.Runs = []task.TaskRunRecord{
		{RunID: "run-1", SessionID: "sess-old"},
		{RunID: "run-2", SessionID: "sess-latest"},
	}
	if err := store.Save(pt); err != nil {
		t.Fatal(err)
	}

	oldResumeRunner := resumeRunner
	var capturedSessionID string
	var capturedMaxTurns int
	var capturedTaskFlag string
	resumeRunner = func(ctx context.Context, sessionID string, maxTurns int) (int, error) {
		capturedSessionID = sessionID
		capturedMaxTurns = maxTurns
		capturedTaskFlag = runTaskFlag
		return 0, nil
	}
	defer func() { resumeRunner = oldResumeRunner }()

	code, err := resumeTaskSession(context.Background(), "task-resume-sess", 15)
	if err != nil {
		t.Fatalf("resumeTaskSession: %v", err)
	}
	if code != 0 {
		t.Errorf("exit code = %d, want 0", code)
	}
	if capturedSessionID != "sess-latest" {
		t.Errorf("captured session ID = %q, want sess-latest", capturedSessionID)
	}
	if capturedMaxTurns != 15 {
		t.Errorf("captured max turns = %d, want 15", capturedMaxTurns)
	}
	if capturedTaskFlag != "task-resume-sess" {
		t.Errorf("captured runTaskFlag = %q, want task-resume-sess", capturedTaskFlag)
	}
}

func TestRunHeadlessSession_TaskBinding_PersistsTaskID(t *testing.T) {
	origWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origWd) }()

	runTaskFlag = "task-persist-001"
	defer func() { runTaskFlag = "" }()

	rt, err := runtime.New()
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}
	defer func() { _ = rt.Close() }()

	_, _, _, _ = runHeadlessSession(context.Background(), rt, []providers.Message{{Role: providers.UserRole, Content: "test prompt"}})

	entries, err := os.ReadDir(".forcefield/sessions")
	if err != nil {
		t.Fatalf("read sessions dir: %v", err)
	}
	var sessID string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".json") {
			sessID = strings.TrimSuffix(e.Name(), ".json")
			break
		}
	}
	if sessID == "" {
		t.Fatal("no session file created")
	}

	sess, err := session.Load(sessID)
	if err != nil {
		t.Fatalf("load session: %v", err)
	}
	if sess.TaskID != "task-persist-001" {
		t.Fatalf("sess.TaskID = %q, want %q", sess.TaskID, "task-persist-001")
	}
}

func TestRunResumeSession_TaskBinding_RetainsTaskID(t *testing.T) {
	origWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origWd) }()

	sess := session.New()
	sess.TaskID = "task-retained-002"
	sess.AddProviderMessage(providers.Message{Role: providers.UserRole, Content: "initial prompt"})
	if err := sess.Save(); err != nil {
		t.Fatal(err)
	}

	loaded, err := session.Load(sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.TaskID != "task-retained-002" {
		t.Fatalf("loaded.TaskID = %q, want task-retained-002", loaded.TaskID)
	}
}

func TestTaskRun_InvokesRunner(t *testing.T) {
	store, cleanup := setupTestTaskStore(t)
	defer cleanup()

	pt := task.NewTaskWithID("task-run-cli", "CLI Run", "Execute unit test")
	pt.Status = task.TaskPending
	if err := store.Save(pt); err != nil {
		t.Fatal(err)
	}

	oldRunner := taskRunRunner
	var capturedTaskID, capturedPrompt string
	var capturedMaxTurns int
	taskRunRunner = func(ctx context.Context, taskID string, prompt string, maxTurns int) (int, error) {
		capturedTaskID = taskID
		capturedPrompt = prompt
		capturedMaxTurns = maxTurns
		return 0, nil
	}
	defer func() { taskRunRunner = oldRunner }()

	taskMaxTurns = 20
	defer func() { taskMaxTurns = 0 }()

	if err := taskRunCmd.RunE(taskRunCmd, []string{"task-run-cli", "custom", "prompt"}); err != nil {
		t.Fatalf("taskRunCmd.RunE: %v", err)
	}

	if capturedTaskID != "task-run-cli" {
		t.Errorf("capturedTaskID = %q, want task-run-cli", capturedTaskID)
	}
	if capturedPrompt != "custom prompt" {
		t.Errorf("capturedPrompt = %q, want 'custom prompt'", capturedPrompt)
	}
	if capturedMaxTurns != 20 {
		t.Errorf("capturedMaxTurns = %d, want 20", capturedMaxTurns)
	}
}
