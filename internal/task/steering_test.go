package task_test

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"forcefield/internal/task"
)

// 1. EnqueueSteering assigns UUID, timestamp, SteeringPending, and persists under Tier 1 data lock.
func TestStore_EnqueueSteering_Success(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	store := task.NewStore(tasksDir)

	pt := task.NewTask("task-steering-1", "Test steering enqueue")
	pt.Status = task.TaskRunning
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	before := time.Now().UTC().Add(-time.Second)
	rec, err := store.EnqueueSteering(context.Background(), pt.ID, "  focus on auth token expiry bug  ")
	if err != nil {
		t.Fatalf("EnqueueSteering failed: %v", err)
	}
	after := time.Now().UTC().Add(time.Second)

	if rec.ID == "" {
		t.Error("expected non-empty UUID for directive ID")
	}
	if rec.TaskID != pt.ID {
		t.Errorf("directive TaskID = %q, want %q", rec.TaskID, pt.ID)
	}
	if rec.Directive != "focus on bug in auth token expiry" && rec.Directive != "focus on auth token expiry bug" {
		t.Errorf("directive text = %q", rec.Directive)
	}
	if rec.Status != task.SteeringPending {
		t.Errorf("directive Status = %q, want %q", rec.Status, task.SteeringPending)
	}
	if rec.IssuedAt.Before(before) || rec.IssuedAt.After(after) {
		t.Errorf("IssuedAt %v out of expected range [%v, %v]", rec.IssuedAt, before, after)
	}
	if rec.InjectedAt != nil {
		t.Errorf("expected InjectedAt to be nil, got %v", rec.InjectedAt)
	}
	if rec.AcknowledgedAt != nil {
		t.Errorf("expected AcknowledgedAt to be nil, got %v", rec.AcknowledgedAt)
	}
	if rec.RunID != "" {
		t.Errorf("expected RunID to be empty, got %q", rec.RunID)
	}

	// Verify durability: reload from disk
	diskTask, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("load task from disk: %v", err)
	}
	if len(diskTask.Steering) != 1 {
		t.Fatalf("expected 1 steering record on disk, got %d", len(diskTask.Steering))
	}
	diskRec := diskTask.Steering[0]
	if diskRec.ID != rec.ID || diskRec.Directive != rec.Directive || diskRec.Status != task.SteeringPending {
		t.Errorf("persisted record mismatch: %+v vs %+v", diskRec, rec)
	}
}

// 2. EnqueueSteering requires only Tier 1 data lock and works while a runner holds Tier 2 execution lease.
func TestStore_EnqueueSteering_ConcurrentWithExecutionLease(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	store := task.NewStore(tasksDir)

	pt := task.NewTask("task-lease-steering", "Test steering while lease held")
	pt.Status = task.TaskRunning
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}

	// Acquire Tier 2 Execution Lease (as if a model turn is executing)
	lease, err := store.AcquireExecutionLease(context.Background(), pt.ID, "runner-turn-1", task.LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("AcquireExecutionLease failed: %v", err)
	}
	defer lease.Release()

	// Enqueue steering out-of-band: must succeed without lease contention
	rec, err := store.EnqueueSteering(context.Background(), pt.ID, "urgent: redirect to auth.go")
	if err != nil {
		t.Fatalf("EnqueueSteering while lease held failed: %v", err)
	}
	if rec.Directive != "urgent: redirect to auth.go" {
		t.Errorf("unexpected directive: %q", rec.Directive)
	}

	// Verify disk reflects the update while lease is still held
	diskTask, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}
	if len(diskTask.Steering) != 1 {
		t.Fatalf("expected 1 steering record on disk, got %d", len(diskTask.Steering))
	}
}

// 3. EnqueueSteering rejects terminal tasks (TaskComplete, TaskFailed, TaskCancelled).
func TestStore_EnqueueSteering_RejectsTerminalTasks(t *testing.T) {
	terminalStatuses := []task.TaskStatus{
		task.TaskComplete,
		task.TaskFailed,
		task.TaskCancelled,
	}

	for _, status := range terminalStatuses {
		t.Run(string(status), func(t *testing.T) {
			tasksDir := filepath.Join(t.TempDir(), "tasks")
			store := task.NewStore(tasksDir)

			pt := task.NewTask("task-term-"+string(status), "Terminal task test")
			pt.Status = status
			if err := store.Save(pt); err != nil {
				t.Fatalf("save task: %v", err)
			}

			_, err := store.EnqueueSteering(context.Background(), pt.ID, "directive to terminal task")
			if err == nil {
				t.Fatalf("expected error enqueuing steering on %s task, got nil", status)
			}
			if !errors.Is(err, task.ErrTerminalTask) {
				t.Errorf("expected ErrTerminalTask, got: %v", err)
			}

			// Verify disk state unchanged
			diskTask, err := store.Load(pt.ID)
			if err != nil {
				t.Fatalf("load task: %v", err)
			}
			if len(diskTask.Steering) != 0 {
				t.Errorf("expected 0 steering records, got %d", len(diskTask.Steering))
			}
		})
	}
}

// 4. EnqueueSteering rejects empty directives and invalid task IDs.
func TestStore_EnqueueSteering_RejectsEmptyDirectiveAndInvalidID(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	store := task.NewStore(tasksDir)

	pt := task.NewTask("task-val", "Validation test")
	if err := store.Save(pt); err != nil {
		t.Fatalf("save task: %v", err)
	}

	// Empty / whitespace
	_, err := store.EnqueueSteering(context.Background(), pt.ID, "   ")
	if !errors.Is(err, task.ErrEmptyDirective) {
		t.Errorf("expected ErrEmptyDirective, got: %v", err)
	}

	// Invalid ID
	_, err = store.EnqueueSteering(context.Background(), "../invalid-id", "directive")
	if !errors.Is(err, task.ErrInvalidTaskID) {
		t.Errorf("expected ErrInvalidTaskID, got: %v", err)
	}
}

// 5. GetPendingSteering filters for SteeringPending directives.
func TestStore_GetPendingSteering(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	store := task.NewStore(tasksDir)

	pt := task.NewTask("task-pending-test", "Pending test")
	if err := store.Save(pt); err != nil {
		t.Fatalf("save task: %v", err)
	}

	d1, err := store.EnqueueSteering(context.Background(), pt.ID, "directive 1")
	if err != nil {
		t.Fatalf("enqueue d1: %v", err)
	}
	d2, err := store.EnqueueSteering(context.Background(), pt.ID, "directive 2")
	if err != nil {
		t.Fatalf("enqueue d2: %v", err)
	}
	d3, err := store.EnqueueSteering(context.Background(), pt.ID, "directive 3")
	if err != nil {
		t.Fatalf("enqueue d3: %v", err)
	}

	// Mark d2 as delivered manually to simulate mid-lifecycle
	loaded, _ := store.Load(pt.ID)
	for i := range loaded.Steering {
		if loaded.Steering[i].ID == d2.ID {
			loaded.Steering[i].Status = task.SteeringDelivered
		}
	}
	_ = store.Save(loaded)

	pending, err := store.GetPendingSteering(context.Background(), pt.ID)
	if err != nil {
		t.Fatalf("GetPendingSteering failed: %v", err)
	}
	if len(pending) != 2 {
		t.Fatalf("expected 2 pending directives, got %d", len(pending))
	}
	if pending[0].ID != d1.ID || pending[1].ID != d3.ID {
		t.Errorf("unexpected pending directives: %+v", pending)
	}
}

// 6. ClaimPendingSteering atomically transitions pending to delivered with active RunID and nil InjectedAt.
// InjectedAt is populated when RecordSteeringInjected is called upon context insertion.
// Subsequent runs can recover unacknowledged directives.
func TestStore_ClaimPendingSteering_AtomicLifecycle(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	store := task.NewStore(tasksDir)

	pt := task.NewTask("task-claim-test", "Claim test")
	if err := store.Save(pt); err != nil {
		t.Fatalf("save task: %v", err)
	}

	d1, _ := store.EnqueueSteering(context.Background(), pt.ID, "directive A")
	d2, _ := store.EnqueueSteering(context.Background(), pt.ID, "directive B")

	claimed, err := store.ClaimPendingSteering(context.Background(), pt.ID, "run-xyz-123")
	if err != nil {
		t.Fatalf("ClaimPendingSteering failed: %v", err)
	}

	if len(claimed) != 2 {
		t.Fatalf("expected 2 claimed directives, got %d", len(claimed))
	}

	for _, c := range claimed {
		if c.Status != task.SteeringDelivered {
			t.Errorf("record %s Status = %q, want %q", c.ID, c.Status, task.SteeringDelivered)
		}
		if c.RunID != "run-xyz-123" {
			t.Errorf("record %s RunID = %q, want run-xyz-123", c.ID, c.RunID)
		}
		if c.InjectedAt != nil {
			t.Errorf("record %s InjectedAt = %v, want nil at claim time", c.ID, c.InjectedAt)
		}
	}

	// Idempotent: second claim by the same run immediately returns 0 records
	claimedAgain, err := store.ClaimPendingSteering(context.Background(), pt.ID, "run-xyz-123")
	if err != nil {
		t.Fatalf("second ClaimPendingSteering failed: %v", err)
	}
	if len(claimedAgain) != 0 {
		t.Errorf("expected 0 claimed on second call by same run, got %d", len(claimedAgain))
	}

	// Now simulate context insertion: RecordSteeringInjected sets InjectedAt on disk
	before := time.Now().UTC().Add(-time.Second)
	injectedTime := time.Now().UTC()
	if err := store.RecordSteeringInjected(context.Background(), pt.ID, []string{d1.ID, d2.ID}, injectedTime); err != nil {
		t.Fatalf("RecordSteeringInjected failed: %v", err)
	}
	after := time.Now().UTC().Add(time.Second)

	// Verify disk persistence of InjectedAt
	diskTask, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}
	for _, rec := range diskTask.Steering {
		if rec.ID == d1.ID || rec.ID == d2.ID {
			if rec.Status != task.SteeringDelivered || rec.RunID != "run-xyz-123" {
				t.Errorf("disk record %s status/run mismatch: %+v", rec.ID, rec)
			}
			if rec.InjectedAt == nil || rec.InjectedAt.Before(before) || rec.InjectedAt.After(after) {
				t.Errorf("disk record %s InjectedAt %v out of range", rec.ID, rec.InjectedAt)
			}
		}
	}

	// Recovery by a subsequent valid run:
	// Suppose run-xyz-123 crashed or failed without acknowledging.
	// A subsequent run run-subsequent-456 recovers them.
	recovered, err := store.ClaimPendingSteering(context.Background(), pt.ID, "run-subsequent-456")
	if err != nil {
		t.Fatalf("subsequent ClaimPendingSteering recovery failed: %v", err)
	}
	if len(recovered) != 2 {
		t.Fatalf("expected 2 recovered unacknowledged directives, got %d", len(recovered))
	}
	for _, rec := range recovered {
		if rec.RunID != "run-subsequent-456" {
			t.Errorf("recovered record %s RunID = %q, want run-subsequent-456", rec.ID, rec.RunID)
		}
		if rec.InjectedAt != nil {
			t.Errorf("recovered record %s InjectedAt should be reset to nil until re-injected, got %v", rec.ID, rec.InjectedAt)
		}
	}

	// Acknowledge d1 and d2
	if err := store.AcknowledgeSteering(context.Background(), pt.ID, []string{d1.ID, d2.ID}); err != nil {
		t.Fatalf("AcknowledgeSteering failed: %v", err)
	}

	// Another subsequent run must NOT reclaim acknowledged directives
	thirdClaim, err := store.ClaimPendingSteering(context.Background(), pt.ID, "run-third-789")
	if err != nil {
		t.Fatalf("third ClaimPendingSteering failed: %v", err)
	}
	if len(thirdClaim) != 0 {
		t.Errorf("expected 0 claimed after acknowledgement, got %d", len(thirdClaim))
	}
}

// 6b. ClaimPendingSteering respects execution lease ownership:
// Rejects claim if another run is recorded as active owner.
func TestStore_ClaimPendingSteering_ExecutionOwnershipEnforced(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	store := task.NewStore(tasksDir)

	pt := task.NewTask("task-claim-ownership", "Ownership test")
	pt.ActiveRunID = "active-run-owner"
	if err := store.Save(pt); err != nil {
		t.Fatalf("save task: %v", err)
	}

	_, _ = store.EnqueueSteering(context.Background(), pt.ID, "directive X")

	// Rogue run attempts to claim
	_, err := store.ClaimPendingSteering(context.Background(), pt.ID, "rogue-run-intruder")
	if err == nil {
		t.Fatal("expected error claiming steering owned by another active run, got nil")
	}
	if !strings.Contains(err.Error(), "active run active-run-owner") {
		t.Errorf("unexpected error message: %v", err)
	}

	// Legitimate active run succeeds
	claimed, err := store.ClaimPendingSteering(context.Background(), pt.ID, "active-run-owner")
	if err != nil {
		t.Fatalf("expected active run owner to succeed: %v", err)
	}
	if len(claimed) != 1 {
		t.Fatalf("expected 1 claimed record, got %d", len(claimed))
	}
}

// 7. AcknowledgeSteering only modifies targeted IDs, safely handling duplicates and unknown IDs.
func TestStore_AcknowledgeSteering_SelectiveAndIdempotent(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	store := task.NewStore(tasksDir)

	pt := task.NewTask("task-ack-test", "Ack test")
	if err := store.Save(pt); err != nil {
		t.Fatalf("save task: %v", err)
	}

	d1, _ := store.EnqueueSteering(context.Background(), pt.ID, "directive 1")
	d2, _ := store.EnqueueSteering(context.Background(), pt.ID, "directive 2")
	d3, _ := store.EnqueueSteering(context.Background(), pt.ID, "directive 3")

	_, _ = store.ClaimPendingSteering(context.Background(), pt.ID, "run-1")

	before := time.Now().UTC().Add(-time.Second)
	// Acknowledge d1 and d3, with duplicate d1 and an unknown ID
	err := store.AcknowledgeSteering(context.Background(), pt.ID, []string{d1.ID, d1.ID, d3.ID, "unknown-directive-id", "  "})
	if err != nil {
		t.Fatalf("AcknowledgeSteering failed: %v", err)
	}
	after := time.Now().UTC().Add(time.Second)

	diskTask, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}

	for _, rec := range diskTask.Steering {
		switch rec.ID {
		case d1.ID:
			if rec.Status != task.SteeringAcknowledged {
				t.Errorf("d1 status = %q, want %q", rec.Status, task.SteeringAcknowledged)
			}
			if rec.AcknowledgedAt == nil || rec.AcknowledgedAt.Before(before) || rec.AcknowledgedAt.After(after) {
				t.Errorf("d1 AcknowledgedAt invalid: %v", rec.AcknowledgedAt)
			}
		case d2.ID:
			if rec.Status != task.SteeringDelivered {
				t.Errorf("d2 status = %q, want SteeringDelivered (must be untouched)", rec.Status)
			}
			if rec.AcknowledgedAt != nil {
				t.Errorf("d2 AcknowledgedAt = %v, want nil", rec.AcknowledgedAt)
			}
		case d3.ID:
			if rec.Status != task.SteeringAcknowledged {
				t.Errorf("d3 status = %q, want %q", rec.Status, task.SteeringAcknowledged)
			}
			if rec.AcknowledgedAt == nil || rec.AcknowledgedAt.Before(before) || rec.AcknowledgedAt.After(after) {
				t.Errorf("d3 AcknowledgedAt invalid: %v", rec.AcknowledgedAt)
			}
		}
	}
}

// 8. Steering never resets CumulativeStalls, TotalIterations, TotalTokens, or TotalRuns.
func TestStore_SteeringPreservesBudgetsAndStalls(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	store := task.NewStore(tasksDir)

	pt := task.NewTask("task-budget-preservation", "Budget preservation test")
	pt.Status = task.TaskRunning
	pt.Usage.TotalIterations = 14
	pt.Usage.TotalTokens = 45000
	pt.Usage.TotalRuns = 3
	pt.Steps = []task.PlanStep{
		{
			ID:     "step-1",
			Title:  "step 1",
			Intent: task.IntentImplementation,
			Status: task.StepRunning,
			Progress: &task.StepProgress{
				CumulativeStalls: 8,
				StallStreak:      4,
			},
		},
	}
	pt.ActiveStepID = "step-1"
	if err := store.Save(pt); err != nil {
		t.Fatalf("save task: %v", err)
	}

	d, err := store.EnqueueSteering(context.Background(), pt.ID, "check budget preservation")
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	_, err = store.ClaimPendingSteering(context.Background(), pt.ID, "run-1")
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	err = store.AcknowledgeSteering(context.Background(), pt.ID, []string{d.ID})
	if err != nil {
		t.Fatalf("ack: %v", err)
	}

	diskTask, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}

	if diskTask.Usage.TotalIterations != 14 {
		t.Errorf("TotalIterations changed: %d, want 14", diskTask.Usage.TotalIterations)
	}
	if diskTask.Usage.TotalTokens != 45000 {
		t.Errorf("TotalTokens changed: %d, want 45000", diskTask.Usage.TotalTokens)
	}
	if diskTask.Usage.TotalRuns != 3 {
		t.Errorf("TotalRuns changed: %d, want 3", diskTask.Usage.TotalRuns)
	}
	st := diskTask.FindStep("step-1")
	if st.Progress.CumulativeStalls != 8 {
		t.Errorf("CumulativeStalls changed: %d, want 8", st.Progress.CumulativeStalls)
	}
	if st.Progress.StallStreak != 4 {
		t.Errorf("StallStreak changed: %d, want 4", st.Progress.StallStreak)
	}
}

// 9. PauseTask transitions running to TaskPaused, settles open run as RunInterrupted with ExitPaused (7).
func TestStore_PauseTask_LifecycleAndSettleRun(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	store := task.NewStore(tasksDir)

	// Subtest 1: Pause running task with active run
	t.Run("running with active run", func(t *testing.T) {
		pt := task.NewTask("task-pause-1", "Pause test")
		pt.Status = task.TaskRunning
		pt.ActiveRunID = "run-active-1"
		pt.Runs = []task.TaskRunRecord{
			{
				RunID:     "run-active-1",
				StartedAt: time.Now().Add(-10 * time.Second),
			},
		}
		if err := store.Save(pt); err != nil {
			t.Fatalf("save task: %v", err)
		}

		err := store.PauseTask(context.Background(), pt.ID, "operator requested pause")
		if err != nil {
			t.Fatalf("PauseTask failed: %v", err)
		}

		diskTask, err := store.Load(pt.ID)
		if err != nil {
			t.Fatalf("load task: %v", err)
		}
		if diskTask.Status != task.TaskPaused {
			t.Errorf("task Status = %q, want TaskPaused", diskTask.Status)
		}
		if diskTask.ActiveRunID != "" {
			t.Errorf("ActiveRunID = %q, want empty", diskTask.ActiveRunID)
		}
		if len(diskTask.Runs) != 1 {
			t.Fatalf("expected 1 run record, got %d", len(diskTask.Runs))
		}
		r := diskTask.Runs[0]
		if r.Outcome != task.RunInterrupted {
			t.Errorf("run outcome = %q, want RunInterrupted", r.Outcome)
		}
		if r.ExitCode != task.ExitPaused {
			t.Errorf("run exit code = %d, want ExitPaused (%d)", r.ExitCode, task.ExitPaused)
		}
		if !strings.Contains(r.Summary, "operator requested pause") {
			t.Errorf("run summary = %q, want mention of reason", r.Summary)
		}
	})

	// Subtest 2: Idempotent if already paused
	t.Run("already paused is idempotent", func(t *testing.T) {
		pt := task.NewTask("task-pause-idem", "Already paused")
		pt.Status = task.TaskPaused
		_ = store.Save(pt)

		err := store.PauseTask(context.Background(), pt.ID, "second pause")
		if err != nil {
			t.Fatalf("expected nil for idempotent pause, got %v", err)
		}
	})

	// Subtest 3: Rejects blocked task
	t.Run("rejects blocked task", func(t *testing.T) {
		pt := task.NewTask("task-pause-blocked", "Blocked task")
		pt.Status = task.TaskBlocked
		_ = store.Save(pt)

		err := store.PauseTask(context.Background(), pt.ID, "pause blocked")
		if err == nil {
			t.Fatal("expected error pausing blocked task, got nil")
		}
	})

	// Subtest 4: Rejects terminal tasks
	t.Run("rejects terminal tasks", func(t *testing.T) {
		for _, st := range []task.TaskStatus{task.TaskComplete, task.TaskFailed, task.TaskCancelled} {
			pt := task.NewTask("task-pause-term-"+string(st), "Terminal task")
			pt.Status = st
			_ = store.Save(pt)

			err := store.PauseTask(context.Background(), pt.ID, "pause terminal")
			if !errors.Is(err, task.ErrTerminalTask) {
				t.Errorf("status %s: expected ErrTerminalTask, got %v", st, err)
			}
		}
	})
}

// 10. CancelTask transitions task to TaskCancelled, settles active run with ExitTerminal (2), and is irreversible.
func TestStore_CancelTask_Irreversible(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	store := task.NewStore(tasksDir)

	pt := task.NewTask("task-cancel-main", "Cancel test")
	pt.Status = task.TaskRunning
	pt.ActiveRunID = "run-cancel-1"
	pt.ActiveStepID = "step-1"
	pt.Steps = []task.PlanStep{
		{
			ID:     "step-1",
			Title:  "step 1",
			Status: task.StepRunning,
		},
	}
	pt.Runs = []task.TaskRunRecord{
		{
			RunID:     "run-cancel-1",
			StartedAt: time.Now().Add(-5 * time.Second),
		},
	}
	if err := store.Save(pt); err != nil {
		t.Fatalf("save task: %v", err)
	}

	err := store.CancelTask(context.Background(), pt.ID, "user aborted task")
	if err != nil {
		t.Fatalf("CancelTask failed: %v", err)
	}

	diskTask, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}

	// 1. Task status is TaskCancelled
	if diskTask.Status != task.TaskCancelled {
		t.Errorf("Status = %q, want TaskCancelled", diskTask.Status)
	}
	if diskTask.ActiveRunID != "" {
		t.Errorf("ActiveRunID = %q, want empty", diskTask.ActiveRunID)
	}
	// Active step marked StepSkipped
	st := diskTask.FindStep("step-1")
	if st.Status != task.StepSkipped {
		t.Errorf("step status = %q, want StepSkipped", st.Status)
	}
	// Run record settled as RunInterrupted with ExitTerminal (2)
	if len(diskTask.Runs) != 1 {
		t.Fatalf("expected 1 run record, got %d", len(diskTask.Runs))
	}
	r := diskTask.Runs[0]
	if r.Outcome != task.RunInterrupted || r.ExitCode != task.ExitTerminal {
		t.Errorf("run outcome/exit = %q/%d, want RunInterrupted/ExitTerminal", r.Outcome, r.ExitCode)
	}
	if !strings.Contains(r.Summary, "user aborted task") {
		t.Errorf("run summary = %q, expected mention of user aborted", r.Summary)
	}

	// 2. Cancellation is idempotent
	err = store.CancelTask(context.Background(), pt.ID, "cancel again")
	if err != nil {
		t.Errorf("expected idempotent nil, got: %v", err)
	}

	// 3. Cannot start a new run on cancelled task (irreversible)
	_, _, err = store.StartRun(context.Background(), pt.ID, "new-run-attempt", task.LockOptions{Timeout: 5 * time.Second})
	if err == nil {
		t.Fatal("expected StartRun on cancelled task to fail, got nil")
	}
	if !errors.Is(err, task.ErrTerminalTask) {
		t.Errorf("expected ErrTerminalTask starting run on cancelled task, got: %v", err)
	}

	// 4. Cannot rearm a cancelled task (irreversible)
	_, err = store.RearmTaskStep(context.Background(), pt.ID, "step-1", "operator", "try rearm cancelled")
	if err == nil {
		t.Fatal("expected RearmTaskStep on cancelled task to fail, got nil")
	}
	if !errors.Is(err, task.ErrTerminalTask) {
		t.Errorf("expected ErrTerminalTask rearming cancelled task, got: %v", err)
	}

	// 5. Cannot enqueue steering on cancelled task
	_, err = store.EnqueueSteering(context.Background(), pt.ID, "new steering")
	if err == nil {
		t.Fatal("expected EnqueueSteering on cancelled task to fail, got nil")
	}
	if !errors.Is(err, task.ErrTerminalTask) {
		t.Errorf("expected ErrTerminalTask enqueuing on cancelled task, got: %v", err)
	}
}

func TestStore_SteeringWithLease_RejectsStaleAndWrongRunLease(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	store := task.NewStore(tasksDir)

	pt := task.NewTask("task-steering-lease", "Lease-bound steering test")
	if err := store.Save(pt); err != nil {
		t.Fatalf("save task: %v", err)
	}

	d, err := store.EnqueueSteering(context.Background(), pt.ID, "stay focused")
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}

	// Nil lease rejected on all three methods.
	if _, err := store.ClaimPendingSteeringWithLease(context.Background(), nil, "run-1"); err == nil {
		t.Error("expected ClaimPendingSteeringWithLease(nil) to fail")
	}
	if err := store.RecordSteeringInjectedWithLease(context.Background(), nil, []string{d.ID}, time.Now()); err == nil {
		t.Error("expected RecordSteeringInjectedWithLease(nil) to fail")
	}
	if err := store.AcknowledgeSteeringWithLease(context.Background(), nil, []string{d.ID}); err == nil {
		t.Error("expected AcknowledgeSteeringWithLease(nil) to fail")
	}

	// Acquire valid lease for run-owner-1 and claim directive.
	lease1, _, err := store.StartRun(context.Background(), pt.ID, "run-owner-1", task.LockOptions{Timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("StartRun 1: %v", err)
	}
	claimed, err := store.ClaimPendingSteeringWithLease(context.Background(), lease1, "run-wrong")
	if err == nil {
		t.Fatal("expected mismatched runID on ClaimPendingSteeringWithLease to fail")
	}
	claimed, err = store.ClaimPendingSteeringWithLease(context.Background(), lease1, "run-owner-1")
	if err != nil {
		t.Fatalf("ClaimPendingSteeringWithLease(lease1): %v", err)
	}
	if len(claimed) != 1 || claimed[0].ID != d.ID {
		t.Fatalf("expected 1 claimed directive %s, got %+v", d.ID, claimed)
	}

	// Record injected and ack succeed with owning lease.
	now := time.Now().UTC()
	if err := store.RecordSteeringInjectedWithLease(context.Background(), lease1, []string{d.ID}, now); err != nil {
		t.Fatalf("RecordSteeringInjectedWithLease(lease1): %v", err)
	}
	if err := store.AcknowledgeSteeringWithLease(context.Background(), lease1, []string{d.ID}); err != nil {
		t.Fatalf("AcknowledgeSteeringWithLease(lease1): %v", err)
	}

	// Release lease1; stale lease must be rejected.
	if err := lease1.Release(); err != nil {
		t.Fatalf("release lease1: %v", err)
	}
	if _, err := store.ClaimPendingSteeringWithLease(context.Background(), lease1, "run-owner-1"); err == nil {
		t.Error("expected stale lease claim to fail")
	}
	if err := store.RecordSteeringInjectedWithLease(context.Background(), lease1, []string{d.ID}, now); err == nil {
		t.Error("expected stale lease RecordSteeringInjected to fail")
	}
	if err := store.AcknowledgeSteeringWithLease(context.Background(), lease1, []string{d.ID}); err == nil {
		t.Error("expected stale lease AcknowledgeSteering to fail")
	}

	// Second run must NOT be able to record injected or ack directive owned by run-owner-1.
	lease2, _, err := store.StartRun(context.Background(), pt.ID, "run-owner-2", task.LockOptions{Timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("StartRun 2: %v", err)
	}
	defer lease2.Release()

	if err := store.RecordSteeringInjectedWithLease(context.Background(), lease2, []string{d.ID}, now); err == nil {
		t.Error("expected wrong-run lease RecordSteeringInjectedWithLease to fail")
	}
	if err := store.AcknowledgeSteeringWithLease(context.Background(), lease2, []string{d.ID}); err == nil {
		t.Error("expected wrong-run lease AcknowledgeSteeringWithLease to fail")
	}
}

func TestStore_SteeringWithLease_RejectsStaleWorkerEpochOnDisk(t *testing.T) {
	tasksDir := filepath.Join(t.TempDir(), "tasks")
	store := task.NewStore(tasksDir)

	pt := task.NewTask("task-steering-epoch", "Test worker lease epoch fencing")
	pt.Status = task.TaskRunning
	if err := store.Save(pt); err != nil {
		t.Fatalf("save initial task: %v", err)
	}
	d, err := store.EnqueueSteering(context.Background(), pt.ID, "keep fencing tight")
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}

	wl, err := store.AcquireWorkerLease(context.Background(), pt.ID, "step-1", "w-1", task.LockOptions{
		Timeout:          2 * time.Second,
		RunID:            "run-w-1",
		WorkerInstanceID: "wi-1",
		AssignmentID:     "assign-1",
		WorkerEpoch:      1,
	})
	if err != nil {
		t.Fatalf("AcquireWorkerLease: %v", err)
	}
	defer wl.Release()

	if _, err := store.StartWorkerRun(context.Background(), wl, "sess-1", "step-1"); err != nil {
		t.Fatalf("StartWorkerRun: %v", err)
	}

	// Simulate on-disk epoch advancement (superseded worker epoch).
	loaded, err := store.Load(pt.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	loaded.Runs[0].WorkerEpoch = 2
	if err := store.Save(loaded); err != nil {
		t.Fatalf("Save bumped epoch: %v", err)
	}

	now := time.Now().UTC()
	if _, err := store.ClaimPendingSteeringWithLease(context.Background(), wl, "run-w-1"); err == nil {
		t.Error("expected stale worker epoch ClaimPendingSteeringWithLease to fail")
	}
	if err := store.RecordSteeringInjectedWithLease(context.Background(), wl, []string{d.ID}, now); err == nil {
		t.Error("expected stale worker epoch RecordSteeringInjectedWithLease to fail")
	}
	if err := store.AcknowledgeSteeringWithLease(context.Background(), wl, []string{d.ID}); err == nil {
		t.Error("expected stale worker epoch AcknowledgeSteeringWithLease to fail")
	}

	// Restore epoch but move ActiveRunID to a different run while run-w-1 remains unclosed.
	loaded, err = store.Load(pt.ID)
	if err != nil {
		t.Fatalf("Load for ActiveRunID move: %v", err)
	}
	loaded.Runs[0].WorkerEpoch = 1
	loaded.ActiveRunID = "run-w-2"
	loaded.Steering[0].Status = task.SteeringDelivered
	loaded.Steering[0].RunID = "run-w-1"
	if err := store.Save(loaded); err != nil {
		t.Fatalf("Save moved ActiveRunID: %v", err)
	}
	if _, err := store.ClaimPendingSteeringWithLease(context.Background(), wl, "run-w-1"); err == nil {
		t.Error("expected superseded ActiveRunID ClaimPendingSteeringWithLease to fail")
	}
	if err := store.RecordSteeringInjectedWithLease(context.Background(), wl, []string{d.ID}, now); err == nil {
		t.Error("expected superseded ActiveRunID RecordSteeringInjectedWithLease to fail")
	}
	if err := store.AcknowledgeSteeringWithLease(context.Background(), wl, []string{d.ID}); err == nil {
		t.Error("expected superseded ActiveRunID AcknowledgeSteeringWithLease to fail")
	}
}
