package swarm

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"forcefield/internal/providers"
	"forcefield/internal/recovery"
	"forcefield/internal/runtime"
	"forcefield/internal/task"
)

func TestPhase14A_TeamD_RetryDoesNotFailWithErrRunClosed(t *testing.T) {
	wsDir := filepath.Join(t.TempDir(), "workspace")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
	defer cleanup()

	var attempt atomic.Int32
	runtimeFactory := func(agentType string) (*runtime.Runtime, error) {
		cur := attempt.Add(1)
		if cur == 1 {
			// Attempt 1 emits partial output (executing >= 1 reserved turn) and then fails.
			p := &mockScriptedProvider{
				events: []providers.StreamEvent{
					{Text: "attempt 1 partial work"},
					{Err: errors.New("simulated transient failure on attempt 1")},
				},
			}
			return runtime.NewTestRuntime(p), nil
		}

		// Attempt 2 succeeds cleanly.
		p := &mockScriptedProvider{
			events: []providers.StreamEvent{
				{Text: "attempt 2 succeeded cleanly"},
			},
		}
		return runtime.NewTestRuntime(p), nil
	}

	cfg := DefaultConfig()
	cfg.MaxConcurrency = 1
	cfg.MaxRetriesPerStep = 3
	orch := NewOrchestrator(swarmStore, wsDir, runtimeFactory, cfg)

	projectID := "phase14a-teamd-retry"
	steps := []task.PlanStep{
		{
			ID:            "step-1",
			Title:         "Implement step 1",
			Intent:        task.IntentImplementation,
			Status:        task.StepReady,
			AssignedAgent: "coding",
			TargetFiles:   []string{"pkg/work.go"},
			MaxRetries:    3,
		},
	}

	pt, _, err := orch.CreateProject(context.Background(), projectID, "Team D Retry Repro", "Verify retry does not hit ErrRunClosed", steps)
	if err != nil {
		t.Fatalf("CreateProject failed: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	exitCode, runErr := orch.Run(ctx, pt.ID)

	finalTask, loadTaskErr := taskStore.Load(pt.ID)
	if loadTaskErr != nil {
		t.Fatalf("load final task: %v", loadTaskErr)
	}
	finalSwarm, loadSwarmErr := swarmStore.LoadSwarm(pt.ID)
	if loadSwarmErr != nil {
		t.Fatalf("load final swarm: %v", loadSwarmErr)
	}

	if runErr != nil || exitCode != recovery.ExitOK {
		var stepErr string
		if st := finalTask.FindStep("step-1"); st != nil {
			stepErr = st.Error
		}
		t.Fatalf("orch.Run failed on retry: exitCode=%d, err=%v, stepError=%q, runs=%+v",
			exitCode, runErr, stepErr, finalTask.Runs)
	}

	if got := attempt.Load(); got != 2 {
		t.Errorf("expected 2 worker runtime attempts, got %d", got)
	}

	if finalTask.Status != task.TaskComplete {
		t.Errorf("final task status = %v, want %v", finalTask.Status, task.TaskComplete)
	}
	step := finalTask.FindStep("step-1")
	if step == nil || step.Status != task.StepComplete {
		t.Fatalf("step-1 status = %+v, want StepComplete", step)
	}
	if step.RetryCount != 2 {
		t.Errorf("step-1 RetryCount = %d, want 2", step.RetryCount)
	}

	if len(finalTask.Runs) != 2 {
		t.Fatalf("expected 2 TaskRunRecord entries, got %d (%+v)", len(finalTask.Runs), finalTask.Runs)
	}
	if finalTask.Runs[0].Outcome != task.RunFailed {
		t.Errorf("attempt 1 run outcome = %v, want %v", finalTask.Runs[0].Outcome, task.RunFailed)
	}
	if finalTask.Runs[0].CompletedAt.IsZero() {
		t.Errorf("attempt 1 run CompletedAt should be non-zero")
	}
	if finalTask.Runs[0].TurnsUsed < 1 {
		t.Errorf("attempt 1 TurnsUsed = %d, want >= 1", finalTask.Runs[0].TurnsUsed)
	}
	if finalTask.Runs[0].RunID == "" || finalTask.Runs[1].RunID == "" {
		t.Errorf("expected non-empty RunIDs, got [%q, %q]", finalTask.Runs[0].RunID, finalTask.Runs[1].RunID)
	}
	if finalTask.Runs[0].RunID == finalTask.Runs[1].RunID {
		t.Errorf("expected distinct RunIDs per attempt, both were %q", finalTask.Runs[0].RunID)
	}
	if strings.Contains(finalTask.Runs[1].Summary, task.ErrRunClosed.Error()) {
		t.Errorf("attempt 2 summary unexpectedly mentions ErrRunClosed: %q", finalTask.Runs[1].Summary)
	}

	if finalSwarm.Status != SwarmComplete {
		t.Errorf("final swarm status = %v, want %v", finalSwarm.Status, SwarmComplete)
	}
	if len(finalSwarm.Assignments) != 2 {
		t.Fatalf("expected 2 assignment records, got %d", len(finalSwarm.Assignments))
	}
	if finalSwarm.Assignments[0].Status != AssignmentFailed {
		t.Errorf("assignment 0 status = %v, want %v", finalSwarm.Assignments[0].Status, AssignmentFailed)
	}
	if finalSwarm.Assignments[1].Status != AssignmentCompleted {
		t.Errorf("assignment 1 status = %v, want %v", finalSwarm.Assignments[1].Status, AssignmentCompleted)
	}
	if finalSwarm.Assignments[0].AssignmentID == "" || finalSwarm.Assignments[1].AssignmentID == "" {
		t.Errorf("expected non-empty AssignmentIDs, got [%q, %q]",
			finalSwarm.Assignments[0].AssignmentID, finalSwarm.Assignments[1].AssignmentID)
	}
	if finalSwarm.Assignments[0].AssignmentID == finalSwarm.Assignments[1].AssignmentID {
		t.Errorf("expected distinct AssignmentIDs per attempt, both were %q", finalSwarm.Assignments[0].AssignmentID)
	}
}

func TestPhase14A_TeamD_StaleCompletionRejectedAfterReassignment(t *testing.T) {
	cases := []struct {
		name    string
		worker1 string
		worker2 string
	}{
		{
			name:    "same_worker_id",
			worker1: "worker-coding-step-1",
			worker2: "worker-coding-step-1",
		},
		{
			name:    "different_worker_id",
			worker1: "worker-coding-step-1-a",
			worker2: "worker-coding-step-1-b",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
			defer cleanup()

			ctx := context.Background()
			projectID := "phase14a-teamd-stale-" + tc.name
			pt := task.NewTaskWithID(projectID, "Stale Completion Repro", "Verify stale lease release rejection and distinct identities")
			pt.Steps = []task.PlanStep{
				{
					ID:            "step-1",
					Title:         "Reassigned step",
					Intent:        task.IntentImplementation,
					Status:        task.StepReady,
					AssignedAgent: "coding",
					TargetFiles:   []string{"pkg/item.go"},
					MaxRetries:    3,
				},
			}
			sw := NewSwarmState(projectID, 2)
			if err := swarmStore.CreateProject(ctx, pt, sw); err != nil {
				t.Fatalf("CreateProject failed: %v", err)
			}

			// Attempt 1 claims step-1 and runs one turn before losing its lease.
			lease1, _, _, err := swarmStore.ClaimStep(ctx, projectID, "step-1", tc.worker1, "coding")
			if err != nil {
				t.Fatalf("Attempt 1 ClaimStep failed: %v", err)
			}
			if _, err := taskStore.StartWorkerRun(ctx, lease1, "sess-attempt-1", "step-1"); err != nil {
				t.Fatalf("Attempt 1 StartWorkerRun failed: %v", err)
			}
			res1, err := taskStore.ReserveNextTurnIteration(ctx, lease1)
			if err != nil {
				t.Fatalf("Attempt 1 ReserveNextTurnIteration failed: %v", err)
			}
			if _, err := taskStore.ReconcileTurnUsage(ctx, lease1, res1.TurnIndex, 10, 5, 5*time.Millisecond, false); err != nil {
				t.Fatalf("Attempt 1 ReconcileTurnUsage failed: %v", err)
			}
			if _, err := taskStore.FinishRun(ctx, lease1, task.RunInterrupted, task.ExitNeedsHuman, "attempt 1 lost lease"); err != nil {
				t.Fatalf("Attempt 1 FinishRun failed: %v", err)
			}

			// Simulate lease loss / worker termination and reclaim via ReconcileAbandoned.
			_ = lease1.Release()
			reclaimed, err := swarmStore.ReconcileAbandoned(ctx, projectID, 0)
			if err != nil {
				t.Fatalf("ReconcileAbandoned failed: %v", err)
			}
			if len(reclaimed) != 1 || reclaimed[0] != "step-1" {
				t.Fatalf("expected step-1 reclaimed, got %v", reclaimed)
			}

			// Attempt 2 claims step-1.
			lease2, _, _, err := swarmStore.ClaimStep(ctx, projectID, "step-1", tc.worker2, "coding")
			if err != nil {
				t.Fatalf("Attempt 2 ClaimStep failed: %v", err)
			}
			defer lease2.Release()

			// Attempt 1 attempts to release step-1 with its stale lease1.
			staleSummary, staleErr := swarmStore.ReleaseStepsBatch(ctx, projectID, []StepReleaseRequest{
				{
					Lease:   lease1,
					Outcome: task.StepComplete,
				},
			})
			rejected := staleErr != nil ||
				(staleSummary != nil && staleSummary.ReleasedCount == 0 && staleSummary.SkippedCount == 1 &&
					len(staleSummary.Results) == 1 && staleSummary.Results[0].Err != nil)
			if !rejected {
				t.Fatalf("expected stale Attempt 1 ReleaseStepsBatch to be rejected, got summary=%+v, err=%v", staleSummary, staleErr)
			}

			// Verify step-1 remained running under Attempt 2 and Attempt 2's assignment is still active.
			midTask, err := taskStore.Load(projectID)
			if err != nil {
				t.Fatalf("load task after stale release: %v", err)
			}
			midStep := midTask.FindStep("step-1")
			if midStep == nil || midStep.Status != task.StepRunning {
				t.Fatalf("step-1 after stale release = %+v, want StepRunning", midStep)
			}
			if midStep.AssignedWorker != tc.worker2 {
				t.Errorf("step-1 AssignedWorker = %q, want %q", midStep.AssignedWorker, tc.worker2)
			}
			midSwarm, err := swarmStore.LoadSwarm(projectID)
			if err != nil {
				t.Fatalf("load swarm after stale release: %v", err)
			}
			if len(midSwarm.Assignments) != 2 {
				t.Fatalf("expected 2 assignments after reclaim+reclaim, got %d", len(midSwarm.Assignments))
			}
			if midSwarm.Assignments[0].Status != AssignmentAbandoned {
				t.Errorf("assignment 0 status = %v, want %v", midSwarm.Assignments[0].Status, AssignmentAbandoned)
			}
			if midSwarm.Assignments[1].Status != AssignmentActive {
				t.Errorf("assignment 1 status = %v, want %v", midSwarm.Assignments[1].Status, AssignmentActive)
			}

			// Attempt 2 executes a turn and completes step-1 cleanly.
			if _, err := taskStore.StartWorkerRun(ctx, lease2, "sess-attempt-2", "step-1"); err != nil {
				t.Fatalf("Attempt 2 StartWorkerRun failed: %v", err)
			}
			res2, err := taskStore.ReserveNextTurnIteration(ctx, lease2)
			if err != nil {
				t.Fatalf("Attempt 2 ReserveNextTurnIteration failed: %v", err)
			}
			if _, err := taskStore.ReconcileTurnUsage(ctx, lease2, res2.TurnIndex, 15, 7, 5*time.Millisecond, false); err != nil {
				t.Fatalf("Attempt 2 ReconcileTurnUsage failed: %v", err)
			}
			if _, err := taskStore.FinishRun(ctx, lease2, task.RunCompleted, task.ExitOK, "attempt 2 succeeded"); err != nil {
				t.Fatalf("Attempt 2 FinishRun failed: %v", err)
			}

			relSummary, relErr := swarmStore.ReleaseStepsBatch(ctx, projectID, []StepReleaseRequest{
				{
					Lease:   lease2,
					Outcome: task.StepComplete,
				},
			})
			if relErr != nil {
				t.Fatalf("Attempt 2 ReleaseStepsBatch failed: %v", relErr)
			}
			if relSummary.ReleasedCount != 1 || relSummary.SkippedCount != 0 {
				t.Fatalf("Attempt 2 ReleaseStepsBatch summary = %+v, want ReleasedCount=1, SkippedCount=0", relSummary)
			}

			finalTask, err := taskStore.Load(projectID)
			if err != nil {
				t.Fatalf("load final task: %v", err)
			}
			if st := finalTask.FindStep("step-1"); st == nil || st.Status != task.StepComplete {
				t.Fatalf("final step-1 = %+v, want StepComplete", st)
			}

			// Check pt.Runs has distinct RunIDs per attempt.
			if len(finalTask.Runs) != 2 {
				t.Fatalf("expected 2 TaskRunRecord entries, got %d (%+v)", len(finalTask.Runs), finalTask.Runs)
			}
			seenRunIDs := make(map[string]struct{}, len(finalTask.Runs))
			for i, r := range finalTask.Runs {
				if r.RunID == "" {
					t.Errorf("pt.Runs[%d].RunID is empty", i)
				}
				if _, dup := seenRunIDs[r.RunID]; dup {
					t.Errorf("duplicate RunID %q in pt.Runs: %+v", r.RunID, finalTask.Runs)
				}
				seenRunIDs[r.RunID] = struct{}{}
			}

			// Check AssignmentIDs are distinct per attempt.
			finalSwarm, err := swarmStore.LoadSwarm(projectID)
			if err != nil {
				t.Fatalf("load final swarm: %v", err)
			}
			if len(finalSwarm.Assignments) != 2 {
				t.Fatalf("expected 2 assignment records, got %d", len(finalSwarm.Assignments))
			}
			if finalSwarm.Assignments[0].Status != AssignmentAbandoned {
				t.Errorf("assignment 0 status = %v, want %v", finalSwarm.Assignments[0].Status, AssignmentAbandoned)
			}
			if finalSwarm.Assignments[1].Status != AssignmentCompleted {
				t.Errorf("assignment 1 status = %v, want %v", finalSwarm.Assignments[1].Status, AssignmentCompleted)
			}
			seenAsgnIDs := make(map[string]struct{}, len(finalSwarm.Assignments))
			for i, a := range finalSwarm.Assignments {
				if a.AssignmentID == "" {
					t.Errorf("Assignments[%d].AssignmentID is empty", i)
				}
				if _, dup := seenAsgnIDs[a.AssignmentID]; dup {
					t.Errorf("duplicate AssignmentID %q in Assignments: %+v", a.AssignmentID, finalSwarm.Assignments)
				}
				seenAsgnIDs[a.AssignmentID] = struct{}{}
			}
		})
	}
}
