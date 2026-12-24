package cmd

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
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
	resumeRunner = func(ctx context.Context, sessionID string, maxTurns int, taskID ...string) (int, error) {
		capturedSessionID = sessionID
		capturedMaxTurns = maxTurns
		if len(taskID) > 0 {
			capturedTaskFlag = taskID[0]
		}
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
		t.Errorf("captured taskID = %q, want task-resume-sess", capturedTaskFlag)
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

	taskID := "task-persist-001"

	rt, err := runtime.New()
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}
	defer func() { _ = rt.Close() }()

	_, _, _, _ = runHeadlessSession(context.Background(), rt, []providers.Message{{Role: providers.UserRole, Content: "test prompt"}}, taskID)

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

func TestTaskCreate_Default_QuotedObjective(t *testing.T) {
	store, cleanup := setupTestTaskStore(t)
	defer cleanup()
	t.Cleanup(func() { resetTaskCreateFlags(taskCreateCmd) })

	var buf bytes.Buffer
	taskCreateCmd.SetOut(&buf)
	defer taskCreateCmd.SetOut(nil)

	if err := taskCreateCmd.RunE(taskCreateCmd, []string{"Build a small HTTP server"}); err != nil {
		t.Fatalf("taskCreateCmd failed: %v", err)
	}

	out := buf.String()
	if !strings.Contains(out, "Task created successfully") {
		t.Errorf("expected success message in output:\n%s", out)
	}
	if !strings.Contains(out, "Build a small HTTP server") {
		t.Errorf("missing title in output:\n%s", out)
	}
	if !strings.Contains(out, "step-1 (implementation, ready)") {
		t.Errorf("missing initial step in output:\n%s", out)
	}

	tasks, err := store.List()
	if err != nil {
		t.Fatalf("store.List: %v", err)
	}
	if len(tasks) != 1 {
		t.Fatalf("expected 1 task in store, got %d", len(tasks))
	}

	created := tasks[0]
	if created.Objective != "Build a small HTTP server" {
		t.Errorf("expected objective %q, got %q", "Build a small HTTP server", created.Objective)
	}
	if created.Title != "Build a small HTTP server" {
		t.Errorf("expected title %q, got %q", "Build a small HTTP server", created.Title)
	}
	if created.Status != task.TaskPending {
		t.Errorf("expected status pending, got %s", created.Status)
	}
	if len(created.Steps) != 1 {
		t.Fatalf("expected 1 step, got %d", len(created.Steps))
	}
	step := created.Steps[0]
	if step.ID != "step-1" || step.Intent != task.IntentImplementation || step.Status != task.StepReady {
		t.Errorf("unexpected initial step: %+v", step)
	}
	if created.ActiveStepID != "step-1" {
		t.Errorf("expected ActiveStepID step-1, got %s", created.ActiveStepID)
	}
	if created.Budget.MaxTurnsPerRun != 30 {
		t.Errorf("expected default MaxTurnsPerRun 30, got %d", created.Budget.MaxTurnsPerRun)
	}
	if created.Budget.MaxRuns != 10 {
		t.Errorf("expected default MaxRuns 10, got %d", created.Budget.MaxRuns)
	}
	if created.Budget.MaxIterations != 0 {
		t.Errorf("expected default MaxIterations 0, got %d", created.Budget.MaxIterations)
	}
}

func TestTaskCreate_UnquotedMultiArgs(t *testing.T) {
	store, cleanup := setupTestTaskStore(t)
	defer cleanup()
	t.Cleanup(func() { resetTaskCreateFlags(taskCreateCmd) })

	var buf bytes.Buffer
	taskCreateCmd.SetOut(&buf)
	defer taskCreateCmd.SetOut(nil)

	if err := taskCreateCmd.RunE(taskCreateCmd, []string{"Build", "a", "small", "Go", "server"}); err != nil {
		t.Fatalf("taskCreateCmd failed: %v", err)
	}

	tasks, err := store.List()
	if err != nil {
		t.Fatalf("store.List: %v", err)
	}
	if len(tasks) != 1 {
		t.Fatalf("expected 1 task, got %d", len(tasks))
	}
	if tasks[0].Objective != "Build a small Go server" {
		t.Errorf("expected objective %q, got %q", "Build a small Go server", tasks[0].Objective)
	}
	if tasks[0].Title != "Build a small Go server" {
		t.Errorf("expected title %q, got %q", "Build a small Go server", tasks[0].Title)
	}
}

func TestTaskCreate_CustomTitleAndID(t *testing.T) {
	store, cleanup := setupTestTaskStore(t)
	defer cleanup()
	t.Cleanup(func() { resetTaskCreateFlags(taskCreateCmd) })

	_ = taskCreateCmd.Flags().Set("title", "Custom Title")
	_ = taskCreateCmd.Flags().Set("id", "task-custom-99")
	taskCreateTitle = "Custom Title"
	taskCreateID = "task-custom-99"

	var buf bytes.Buffer
	taskCreateCmd.SetOut(&buf)
	defer taskCreateCmd.SetOut(nil)

	if err := taskCreateCmd.RunE(taskCreateCmd, []string{"Detailed objective description"}); err != nil {
		t.Fatalf("taskCreateCmd failed: %v", err)
	}

	loaded, err := store.Load("task-custom-99")
	if err != nil {
		t.Fatalf("store.Load: %v", err)
	}
	if loaded.ID != "task-custom-99" {
		t.Errorf("expected ID task-custom-99, got %s", loaded.ID)
	}
	if loaded.Title != "Custom Title" {
		t.Errorf("expected Title %q, got %q", "Custom Title", loaded.Title)
	}
	if loaded.Objective != "Detailed objective description" {
		t.Errorf("expected Objective %q, got %q", "Detailed objective description", loaded.Objective)
	}
	if loaded.Steps[0].Title != "Custom Title" {
		t.Errorf("expected step title to match custom title: %q", loaded.Steps[0].Title)
	}
}

func TestTaskCreate_Intents(t *testing.T) {
	intents := []task.StepIntent{
		task.IntentResearch,
		task.IntentImplementation,
		task.IntentDebugging,
		task.IntentVerification,
	}

	for _, intent := range intents {
		t.Run(string(intent), func(t *testing.T) {
			store, cleanup := setupTestTaskStore(t)
			defer cleanup()
			t.Cleanup(func() { resetTaskCreateFlags(taskCreateCmd) })

			taskCreateIntent = string(intent)
			_ = taskCreateCmd.Flags().Set("intent", string(intent))

			var buf bytes.Buffer
			taskCreateCmd.SetOut(&buf)
			defer taskCreateCmd.SetOut(nil)

			if err := taskCreateCmd.RunE(taskCreateCmd, []string{"Task for " + string(intent)}); err != nil {
				t.Fatalf("taskCreateCmd failed for intent %s: %v", intent, err)
			}

			tasks, err := store.List()
			if err != nil || len(tasks) != 1 {
				t.Fatalf("expected 1 task in store, got %d (err: %v)", len(tasks), err)
			}
			if tasks[0].Steps[0].Intent != intent {
				t.Errorf("expected step intent %s, got %s", intent, tasks[0].Steps[0].Intent)
			}
		})
	}
}

func TestTaskCreate_InvalidIntent(t *testing.T) {
	_, cleanup := setupTestTaskStore(t)
	defer cleanup()
	t.Cleanup(func() { resetTaskCreateFlags(taskCreateCmd) })

	taskCreateIntent = "invalid_intent"
	_ = taskCreateCmd.Flags().Set("intent", "invalid_intent")

	err := taskCreateCmd.RunE(taskCreateCmd, []string{"Some task"})
	if err == nil {
		t.Fatal("expected error for invalid intent, got nil")
	}
	if !strings.Contains(err.Error(), "invalid intent") {
		t.Errorf("expected error containing 'invalid intent', got: %v", err)
	}
}

func TestTaskCreate_BudgetOverrides(t *testing.T) {
	store, cleanup := setupTestTaskStore(t)
	defer cleanup()
	t.Cleanup(func() { resetTaskCreateFlags(taskCreateCmd) })

	taskCreateMaxTurns = 15
	taskCreateMaxRuns = 5
	taskCreateMaxIterations = 50
	_ = taskCreateCmd.Flags().Set("max-turns", "15")
	_ = taskCreateCmd.Flags().Set("max-runs", "5")
	_ = taskCreateCmd.Flags().Set("max-iterations", "50")

	var buf bytes.Buffer
	taskCreateCmd.SetOut(&buf)
	defer taskCreateCmd.SetOut(nil)

	if err := taskCreateCmd.RunE(taskCreateCmd, []string{"Budget test"}); err != nil {
		t.Fatalf("taskCreateCmd failed: %v", err)
	}

	tasks, err := store.List()
	if err != nil || len(tasks) != 1 {
		t.Fatalf("store.List error: %v", err)
	}
	budget := tasks[0].Budget
	if budget.MaxTurnsPerRun != 15 {
		t.Errorf("expected MaxTurnsPerRun 15, got %d", budget.MaxTurnsPerRun)
	}
	if budget.MaxRuns != 5 {
		t.Errorf("expected MaxRuns 5, got %d", budget.MaxRuns)
	}
	if budget.MaxIterations != 50 {
		t.Errorf("expected MaxIterations 50, got %d", budget.MaxIterations)
	}
}

func TestTaskCreate_NegativeBudgets(t *testing.T) {
	tests := []struct {
		name       string
		turns      int
		runs       int
		iterations int
	}{
		{"negative turns", -1, 10, 0},
		{"negative runs", 30, -1, 0},
		{"negative iterations", 30, 10, -1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, cleanup := setupTestTaskStore(t)
			defer cleanup()
			t.Cleanup(func() { resetTaskCreateFlags(taskCreateCmd) })

			taskCreateMaxTurns = tt.turns
			taskCreateMaxRuns = tt.runs
			taskCreateMaxIterations = tt.iterations

			err := taskCreateCmd.RunE(taskCreateCmd, []string{"Objective"})
			if err == nil {
				t.Fatalf("expected error for %s, got nil", tt.name)
			}
			if !strings.Contains(err.Error(), "must be non-negative") {
				t.Errorf("expected error containing 'must be non-negative', got: %v", err)
			}
		})
	}
}

func TestTaskCreate_EmptyObjective(t *testing.T) {
	for _, emptyArg := range [][]string{{""}, {"   "}} {
		_, cleanup := setupTestTaskStore(t)
		defer cleanup()
		t.Cleanup(func() { resetTaskCreateFlags(taskCreateCmd) })

		err := taskCreateCmd.RunE(taskCreateCmd, emptyArg)
		if err == nil {
			t.Fatal("expected error for empty objective, got nil")
		}
		if !strings.Contains(err.Error(), "task objective cannot be empty") {
			t.Errorf("expected 'task objective cannot be empty', got: %v", err)
		}
	}
}

func TestTaskCreate_DuplicateID(t *testing.T) {
	store, cleanup := setupTestTaskStore(t)
	defer cleanup()
	t.Cleanup(func() { resetTaskCreateFlags(taskCreateCmd) })

	taskCreateID = "task-dup-cli"
	_ = taskCreateCmd.Flags().Set("id", "task-dup-cli")

	if err := taskCreateCmd.RunE(taskCreateCmd, []string{"Original objective"}); err != nil {
		t.Fatalf("first creation failed: %v", err)
	}

	// Re-run with the same ID
	taskCreateID = "task-dup-cli"
	_ = taskCreateCmd.Flags().Set("id", "task-dup-cli")

	err := taskCreateCmd.RunE(taskCreateCmd, []string{"Conflicting objective"})
	if err == nil {
		t.Fatal("expected duplicate creation to fail, got nil")
	}
	if !strings.Contains(err.Error(), "task already exists") {
		t.Errorf("expected error containing 'task already exists', got: %v", err)
	}

	// Verify original task is preserved
	loaded, err := store.Load("task-dup-cli")
	if err != nil {
		t.Fatalf("failed to load task: %v", err)
	}
	if loaded.Objective != "Original objective" {
		t.Errorf("original objective mutated: got %q, want %q", loaded.Objective, "Original objective")
	}
}

func TestTaskCreate_NoProviderOrExecutionCalls(t *testing.T) {
	store, cleanup := setupTestTaskStore(t)
	defer cleanup()
	t.Cleanup(func() { resetTaskCreateFlags(taskCreateCmd) })

	runnerCalled := false
	oldRunner := taskRunRunner
	taskRunRunner = func(ctx context.Context, taskID string, prompt string, maxTurns int) (int, error) {
		runnerCalled = true
		return 0, nil
	}
	defer func() { taskRunRunner = oldRunner }()

	if err := taskCreateCmd.RunE(taskCreateCmd, []string{"Pure task creation"}); err != nil {
		t.Fatalf("taskCreateCmd failed: %v", err)
	}

	if runnerCalled {
		t.Fatal("taskRunRunner unexpectedly invoked during task creation!")
	}

	tasks, err := store.List()
	if err != nil || len(tasks) != 1 {
		t.Fatalf("store.List error: %v", err)
	}
	if len(tasks[0].Runs) != 0 {
		t.Errorf("expected 0 runs on created task, got %d", len(tasks[0].Runs))
	}
	if tasks[0].ActiveRunID != "" {
		t.Errorf("expected empty ActiveRunID, got %s", tasks[0].ActiveRunID)
	}
}

func TestTaskCreate_FlagStateIsolation(t *testing.T) {
	store, cleanup := setupTestTaskStore(t)
	defer cleanup()
	t.Cleanup(func() { resetTaskCreateFlags(taskCreateCmd) })

	// Run Test A with customized flags
	taskCreateTitle = "Custom Leaked Title"
	taskCreateID = "task-leaked-id"
	taskCreateMaxTurns = 99
	taskCreateMaxRuns = 88
	taskCreateMaxIterations = 77
	taskCreateIntent = "debugging"
	_ = taskCreateCmd.Flags().Set("title", "Custom Leaked Title")
	_ = taskCreateCmd.Flags().Set("id", "task-leaked-id")
	_ = taskCreateCmd.Flags().Set("max-turns", "99")
	_ = taskCreateCmd.Flags().Set("max-runs", "88")
	_ = taskCreateCmd.Flags().Set("max-iterations", "77")
	_ = taskCreateCmd.Flags().Set("intent", "debugging")

	if err := taskCreateCmd.RunE(taskCreateCmd, []string{"First run with custom flags"}); err != nil {
		t.Fatalf("first run failed: %v", err)
	}

	// Run Test B immediately after, passing NO flags
	var buf bytes.Buffer
	taskCreateCmd.SetOut(&buf)
	defer taskCreateCmd.SetOut(nil)

	if err := taskCreateCmd.RunE(taskCreateCmd, []string{"Second run with default flags"}); err != nil {
		t.Fatalf("second run failed: %v", err)
	}

	tasks, err := store.List()
	if err != nil || len(tasks) != 2 {
		t.Fatalf("expected 2 tasks in store, got %d", len(tasks))
	}

	// Find the second task
	var taskB *task.PersistentTask
	for i := range tasks {
		if tasks[i].Objective == "Second run with default flags" {
			taskB = &tasks[i]
			break
		}
	}
	if taskB == nil {
		t.Fatal("second task not found")
	}

	if taskB.ID == "task-leaked-id" {
		t.Errorf("second task leaked ID from first task: %s", taskB.ID)
	}
	if taskB.Title != "Second run with default flags" {
		t.Errorf("second task leaked Title: %q", taskB.Title)
	}
	if taskB.Budget.MaxTurnsPerRun != 30 {
		t.Errorf("second task leaked MaxTurnsPerRun: %d, want 30", taskB.Budget.MaxTurnsPerRun)
	}
	if taskB.Budget.MaxRuns != 10 {
		t.Errorf("second task leaked MaxRuns: %d, want 10", taskB.Budget.MaxRuns)
	}
	if taskB.Budget.MaxIterations != 0 {
		t.Errorf("second task leaked MaxIterations: %d, want 0", taskB.Budget.MaxIterations)
	}
	if taskB.Steps[0].Intent != task.IntentImplementation {
		t.Errorf("second task leaked Intent: %s, want implementation", taskB.Steps[0].Intent)
	}
}

func TestTaskCreate_WithoutTarget_EnablesDynamicTargets(t *testing.T) {
	store, cleanup := setupTestTaskStore(t)
	defer cleanup()

	var buf bytes.Buffer
	taskCreateCmd.SetOut(&buf)
	defer taskCreateCmd.SetOut(nil)

	if err := taskCreateCmd.RunE(taskCreateCmd, []string{"Build a small Go HTTP server"}); err != nil {
		t.Fatalf("task create failed: %v", err)
	}

	tasks, err := store.List()
	if err != nil || len(tasks) != 1 {
		t.Fatalf("expected 1 task in store, got %d", len(tasks))
	}
	step := tasks[0].Steps[0]
	if len(step.TargetFiles) != 0 {
		t.Errorf("expected empty TargetFiles, got: %v", step.TargetFiles)
	}
	if !step.DynamicTargets {
		t.Errorf("expected DynamicTargets = true, got false")
	}
}

func TestTaskCreate_WithTargetFlags_SetsExplicitTargets(t *testing.T) {
	store, cleanup := setupTestTaskStore(t)
	defer cleanup()

	_ = taskCreateCmd.Flags().Set("target", "main.go,pkg/server.go")

	var buf bytes.Buffer
	taskCreateCmd.SetOut(&buf)
	defer taskCreateCmd.SetOut(nil)

	if err := taskCreateCmd.RunE(taskCreateCmd, []string{"Implement HTTP server with explicit targets"}); err != nil {
		t.Fatalf("task create failed: %v", err)
	}

	tasks, err := store.List()
	if err != nil || len(tasks) != 1 {
		t.Fatalf("expected 1 task in store, got %d", len(tasks))
	}
	step := tasks[0].Steps[0]
	expected := []string{"main.go", "pkg/server.go"}
	if !reflect.DeepEqual(step.TargetFiles, expected) {
		t.Errorf("TargetFiles = %v, want %v", step.TargetFiles, expected)
	}
	if step.DynamicTargets {
		t.Errorf("expected DynamicTargets = false when targets are explicitly declared")
	}
}

func TestTaskCreate_WithInvalidTarget_Fails(t *testing.T) {
	_, cleanup := setupTestTaskStore(t)
	defer cleanup()

	_ = taskCreateCmd.Flags().Set("target", "../outside.go")

	var buf bytes.Buffer
	taskCreateCmd.SetOut(&buf)
	defer taskCreateCmd.SetOut(nil)

	err := taskCreateCmd.RunE(taskCreateCmd, []string{"Should fail on traversal target"})
	if err == nil {
		t.Fatal("expected error for traversal target, got nil")
	}
	if !strings.Contains(err.Error(), "invalid target file declaration") {
		t.Errorf("unexpected error message: %v", err)
	}
}

func TestTaskCreate_WithVerifyFlag_SetsAuthorizedVerification(t *testing.T) {
	store, cleanup := setupTestTaskStore(t)
	defer cleanup()
	t.Cleanup(func() { resetTaskCreateFlags(taskCreateCmd) })

	_ = taskCreateCmd.Flags().Set("verify", "go test -v ./examples/httpserver/...")

	var buf bytes.Buffer
	taskCreateCmd.SetOut(&buf)
	defer taskCreateCmd.SetOut(nil)

	if err := taskCreateCmd.RunE(taskCreateCmd, []string{"Task with custom verification"}); err != nil {
		t.Fatalf("task create failed: %v", err)
	}

	tasks, err := store.List()
	if err != nil || len(tasks) != 1 {
		t.Fatalf("expected 1 task in store, got %d", len(tasks))
	}
	step := tasks[0].Steps[0]
	expected := []string{"go", "test", "-v", "./examples/httpserver/..."}
	if !reflect.DeepEqual(step.Evidence.VerificationCmd, expected) {
		t.Errorf("VerificationCmd = %v, want %v", step.Evidence.VerificationCmd, expected)
	}
}

func TestTaskCreate_AutoDetectsGoMod(t *testing.T) {
	store, cleanup := setupTestTaskStore(t)
	defer cleanup()
	t.Cleanup(func() { resetTaskCreateFlags(taskCreateCmd) })

	var buf bytes.Buffer
	taskCreateCmd.SetOut(&buf)
	defer taskCreateCmd.SetOut(nil)

	if err := taskCreateCmd.RunE(taskCreateCmd, []string{"Task with default go test auto-detection"}); err != nil {
		t.Fatalf("task create failed: %v", err)
	}

	tasks, err := store.List()
	if err != nil || len(tasks) != 1 {
		t.Fatalf("expected 1 task in store, got %d", len(tasks))
	}
	step := tasks[0].Steps[0]
	// Since go.mod exists in the workspace root of forcefield, auto-detection detects it
	expected := []string{"go", "test", "./..."}
	if !reflect.DeepEqual(step.Evidence.VerificationCmd, expected) {
		t.Errorf("VerificationCmd = %v, want %v", step.Evidence.VerificationCmd, expected)
	}
}
