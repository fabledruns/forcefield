package runtime

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"forcefield/internal/providers"
	"forcefield/internal/task"
	"forcefield/internal/tools"
)

// TestRecoveryLifecycle_BudgetYield verifies that when a run reaches MaxTurnsPerRun,
// runtime settles the run with RunYieldedBudget and ExitYieldedBudget (6), sets task status
// to TaskPaused, and cleanly releases the execution lease.
func TestRecoveryLifecycle_BudgetYield(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	wsDir := filepath.Join(t.TempDir(), "workspace")
	store := task.NewStore(tasksDir)

	pt := task.NewTask("task-recovery-budget", "Test budget yield")
	pt.Budget.MaxTurnsPerRun = 2 // Cap at 2 turns per run
	pt.Steps = []task.PlanStep{
		{
			ID:          "step-1",
			Title:       "long running step",
			Intent:      task.IntentImplementation,
			Status:      task.StepReady,
			TargetFiles: []string{"foo.go"},
		},
	}
	pt.ActiveStepID = "step-1"
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	makeTurn := func(id string) []providers.StreamEvent {
		return []providers.StreamEvent{
			{
				ToolCalls: []providers.ToolCall{
					{
						ID:        id,
						Name:      "read_file",
						Arguments: map[string]any{"path": "foo.go"},
					},
				},
			},
			{
				Done: true,
				Usage: &providers.Usage{
					PromptTokens:     10,
					CompletionTokens: 10,
					TotalTokens:      20,
				},
			},
		}
	}

	provider := &scriptedProvider{
		turns: [][]providers.StreamEvent{
			makeTurn("c-1"), // Turn 1
			makeTurn("c-2"), // Turn 2: reaches MaxTurnsPerRun (2) -> budget yield!
			makeTurn("c-3"), // Turn 3: should not execute
		},
	}

	rt := newTestRuntimeWithLimits(provider, Limits{}, mockReadFileTool{workspaceDir: wsDir})
	rt.workspaceRoot = wsDir

	binding := TaskBinding{
		TaskID:       pt.ID,
		StepID:       "step-1",
		Store:        store,
		WorkspaceDir: wsDir,
	}
	ctx := WithTaskBinding(context.Background(), binding)

	events, err := rt.StreamChat(ctx, []providers.Message{{Role: providers.UserRole, Content: "work"}})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}

	var blockedEvent *Event
	for ev := range events {
		if ev.Type == EventBlocked {
			evCopy := ev
			blockedEvent = &evCopy
		}
	}

	if blockedEvent == nil {
		t.Fatal("expected EventBlocked to be emitted upon reaching MaxTurnsPerRun")
	}

	loaded, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("store.Load: %v", err)
	}

	if loaded.Status != task.TaskPaused {
		t.Errorf("task Status = %v, want TaskPaused", loaded.Status)
	}
	if loaded.ActiveRunID != "" {
		t.Errorf("ActiveRunID = %q, want empty (lease released)", loaded.ActiveRunID)
	}
	if len(loaded.Runs) != 1 {
		t.Fatalf("expected 1 run, got %d", len(loaded.Runs))
	}

	run := loaded.Runs[0]
	if run.Outcome != task.RunYieldedBudget {
		t.Errorf("run outcome = %v, want RunYieldedBudget", run.Outcome)
	}
	if run.ExitCode != task.ExitYieldedBudget {
		t.Errorf("run exit code = %d, want ExitYieldedBudget (%d)", run.ExitCode, task.ExitYieldedBudget)
	}
}

// TestRecoveryLifecycle_ResumeWithFreshLease verifies that a paused task can be resumed
// with a new run, acquiring a fresh execution lease and persisting the second run record.
func TestRecoveryLifecycle_ResumeWithFreshLease(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	wsDir := filepath.Join(t.TempDir(), "workspace")
	store := task.NewStore(tasksDir)

	pt := task.NewTask("task-recovery-resume", "Test resume with fresh lease")
	pt.Budget.MaxTurnsPerRun = 1 // 1 turn per run
	pt.Steps = []task.PlanStep{
		{
			ID:          "step-1",
			Title:       "resumable step",
			Intent:      task.IntentImplementation,
			Status:      task.StepReady,
			TargetFiles: []string{"foo.go"},
		},
	}
	pt.ActiveStepID = "step-1"
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	makeTurn := func(id string) []providers.StreamEvent {
		return []providers.StreamEvent{
			{
				ToolCalls: []providers.ToolCall{
					{
						ID:        id,
						Name:      "read_file",
						Arguments: map[string]any{"path": "foo.go"},
					},
				},
			},
			{
				Done: true,
				Usage: &providers.Usage{
					PromptTokens:     10,
					CompletionTokens: 10,
					TotalTokens:      20,
				},
			},
		}
	}

	// Run 1: executes turn 1 and yields budget
	p1 := &scriptedProvider{turns: [][]providers.StreamEvent{makeTurn("run1-c1")}}
	rt1 := newTestRuntimeWithLimits(p1, Limits{}, mockReadFileTool{workspaceDir: wsDir})
	rt1.workspaceRoot = wsDir

	binding1 := TaskBinding{TaskID: pt.ID, StepID: "step-1", Store: store, WorkspaceDir: wsDir}
	ctx1 := WithTaskBinding(context.Background(), binding1)

	events1, err := rt1.StreamChat(ctx1, []providers.Message{{Role: providers.UserRole, Content: "run 1"}})
	if err != nil {
		t.Fatalf("run 1 StreamChat: %v", err)
	}
	for range events1 {
	}

	t1, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("load after run 1: %v", err)
	}
	if len(t1.Runs) != 1 || t1.Status != task.TaskPaused {
		t.Fatalf("after run 1: runs=%d, status=%v", len(t1.Runs), t1.Status)
	}
	run1ID := t1.Runs[0].RunID

	// Run 2 (Resume): executes turn 2 with a new provider and fresh runtime instance
	p2 := &scriptedProvider{turns: [][]providers.StreamEvent{makeTurn("run2-c1")}}
	rt2 := newTestRuntimeWithLimits(p2, Limits{}, mockReadFileTool{workspaceDir: wsDir})
	rt2.workspaceRoot = wsDir

	binding2 := TaskBinding{TaskID: pt.ID, StepID: "step-1", Store: store, WorkspaceDir: wsDir}
	ctx2 := WithTaskBinding(context.Background(), binding2)

	events2, err := rt2.StreamChat(ctx2, []providers.Message{{Role: providers.UserRole, Content: "run 2 resume"}})
	if err != nil {
		t.Fatalf("run 2 StreamChat: %v", err)
	}
	for range events2 {
	}

	t2, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("load after run 2: %v", err)
	}
	if len(t2.Runs) != 2 {
		t.Fatalf("expected 2 runs after resume, got %d", len(t2.Runs))
	}
	run2ID := t2.Runs[1].RunID
	if run1ID == run2ID {
		t.Errorf("second run should have a fresh run ID, got same %q", run1ID)
	}
	if t2.ActiveRunID != "" {
		t.Errorf("ActiveRunID = %q, want empty after run 2 settlement", t2.ActiveRunID)
	}
}

// TestRecoveryLifecycle_CrashRecovery verifies that an unclosed active run (e.g. process crash
// leaving ActiveRunID in PersistentTask without lease) is automatically reconciled by StartRunWithSession,
// marking the unclosed run as failed and allowing a fresh run to start cleanly.
func TestRecoveryLifecycle_CrashRecovery(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	store := task.NewStore(tasksDir)

	pt := task.NewTask("task-crash-recovery", "Test crash recovery")
	// Simulate an active run in progress that crashed
	pt.ActiveRunID = "crashed-run-1"
	pt.Runs = []task.TaskRunRecord{
		{
			RunID:       "crashed-run-1",
			StartedAt:   time.Now().Add(-10 * time.Minute),
			StartStepID: "step-1",
			// CompletedAt is zero (unsettled)
		},
	}
	if err := store.Save(pt); err != nil {
		t.Fatalf("save crashed task: %v", err)
	}

	// Next StartRunWithSession must detect the crashed unclosed run, reconcile it, and start run 2
	ctx := context.Background()
	lease, startedTask, err := store.StartRunWithSession(ctx, pt.ID, "fresh-run-2", "session-2", "step-1", task.LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("StartRunWithSession failed on crashed task: %v", err)
	}
	defer lease.Release()

	if startedTask.ActiveRunID != "fresh-run-2" {
		t.Errorf("ActiveRunID = %q, want fresh-run-2", startedTask.ActiveRunID)
	}
	if len(startedTask.Runs) != 2 {
		t.Fatalf("expected 2 runs, got %d", len(startedTask.Runs))
	}

	// Verify crashed run was reconciled
	crashedRun := startedTask.Runs[0]
	if crashedRun.CompletedAt.IsZero() {
		t.Error("crashed run CompletedAt must be non-zero after reconciliation")
	}
	if crashedRun.Outcome != task.RunInterrupted {
		t.Errorf("crashed run outcome = %v, want RunInterrupted", crashedRun.Outcome)
	}
	if crashedRun.ExitCode != task.ExitTerminal {
		t.Errorf("crashed run exit code = %d, want ExitTerminal (2)", crashedRun.ExitCode)
	}
}

// TestRecoveryLifecycle_DuplicateRunPrevention verifies that when an execution lease
// is actively held on a task, any concurrent attempt to start another run on that task
// fails and is prevented from corrupting task state.
func TestRecoveryLifecycle_DuplicateRunPrevention(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	store := task.NewStore(tasksDir)

	pt := task.NewTask("task-dup-run", "Test duplicate run prevention")
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	ctx := context.Background()
	lease1, _, err := store.StartRunWithSession(ctx, pt.ID, "lease-run-1", "session-1", "step-1", task.LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("first StartRunWithSession: %v", err)
	}
	defer lease1.Release()

	// Attempt second concurrent StartRunWithSession while lease1 is active
	shortCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()

	_, _, err2 := store.StartRunWithSession(shortCtx, pt.ID, "lease-run-2", "session-2", "step-1", task.LockOptions{Timeout: 100 * time.Millisecond})
	if err2 == nil {
		t.Fatal("expected second concurrent StartRunWithSession to fail while lease is active, got nil")
	}
}

// TestRecoveryLifecycle_CooperativePause verifies that context cancellation with task.ErrPauseRequested
// settles the run as RunInterrupted / ExitPaused, leaves task in TaskPaused, and releases lease cleanly.
func TestRecoveryLifecycle_CooperativePause(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	wsDir := filepath.Join(t.TempDir(), "workspace")
	store := task.NewStore(tasksDir)

	pt := task.NewTask("task-cooperative-pause", "Test cooperative pause")
	pt.Steps = []task.PlanStep{
		{
			ID:          "step-1",
			Title:       "pausable step",
			Intent:      task.IntentImplementation,
			Status:      task.StepReady,
			TargetFiles: []string{"foo.go"},
		},
	}
	pt.ActiveStepID = "step-1"
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	startedCh := make(chan struct{})
	provider := &pauseBlockingProvider{started: startedCh}
	rt := newTestRuntimeWithLimits(provider, Limits{})
	rt.workspaceRoot = wsDir

	binding := TaskBinding{
		TaskID:       pt.ID,
		StepID:       "step-1",
		Store:        store,
		WorkspaceDir: wsDir,
	}

	streamCtx, cancel := context.WithCancelCause(context.Background())
	ctx := WithTaskBinding(streamCtx, binding)

	events, err := rt.StreamChat(ctx, []providers.Message{{Role: providers.UserRole, Content: "work"}})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}

	select {
	case <-startedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for provider to start")
	}

	// Cooperative pause requested
	cancel(task.ErrPauseRequested)

	for range events {
	}

	loaded, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("store.Load: %v", err)
	}

	if loaded.Status != task.TaskPaused {
		t.Errorf("task Status = %v, want TaskPaused", loaded.Status)
	}
	if loaded.ActiveRunID != "" {
		t.Errorf("ActiveRunID = %q, want empty", loaded.ActiveRunID)
	}
	if len(loaded.Runs) != 1 {
		t.Fatalf("expected 1 run, got %d", len(loaded.Runs))
	}
	run := loaded.Runs[0]
	if run.Outcome != task.RunInterrupted {
		t.Errorf("run outcome = %v, want RunInterrupted", run.Outcome)
	}
	if run.ExitCode != task.ExitPaused {
		t.Errorf("run exit code = %d, want ExitPaused (%d)", run.ExitCode, task.ExitPaused)
	}
}

type pauseBlockingProvider struct {
	started   chan struct{}
	startOnce sync.Once
}

func (p *pauseBlockingProvider) StreamChat(ctx context.Context, _ []providers.Message, _ []tools.Definition) (<-chan providers.StreamEvent, error) {
	ch := make(chan providers.StreamEvent)
	go func() {
		defer close(ch)
		p.startOnce.Do(func() {
			if p.started != nil {
				close(p.started)
			}
		})
		<-ctx.Done()
	}()
	return ch, nil
}
