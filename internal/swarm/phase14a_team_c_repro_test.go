package swarm

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"forcefield/internal/providers"
	"forcefield/internal/recovery"
	"forcefield/internal/runtime"
	"forcefield/internal/task"
)

// makeWritableDir is no longer needed: persistence failures use the Store
// fault-injection seams instead of read-only filesystem permissions.

func TestPhase14A_TeamC_ReleaseRetainsLeasesOnTaskSaveFailure(t *testing.T) {
	swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
	defer cleanup()

	ctx := context.Background()
	projectID := "proj-phase14a-release-task-fail"
	pt := task.NewTaskWithID(projectID, "Release Task Save Fail", "Verify leases remain valid when task save fails")
	pt.Steps = []task.PlanStep{
		{
			ID:            "step-1",
			Title:         "Step 1",
			Intent:        task.IntentImplementation,
			Status:        task.StepReady,
			AssignedAgent: "coding",
			TargetFiles:   []string{"a.go"},
			MaxRetries:    3,
		},
		{
			ID:            "step-2",
			Title:         "Step 2",
			Intent:        task.IntentImplementation,
			Status:        task.StepReady,
			AssignedAgent: "coding",
			TargetFiles:   []string{"b.go"},
			MaxRetries:    3,
		},
	}
	sw := NewSwarmState(projectID, 2)
	if err := swarmStore.CreateProject(ctx, pt, sw); err != nil {
		t.Fatalf("CreateProject failed: %v", err)
	}

	claimSummary, err := swarmStore.ClaimStepsBatch(ctx, projectID, []StepClaimRequest{
		{StepID: "step-1", WorkerID: "worker-1", AgentType: "coding"},
		{StepID: "step-2", WorkerID: "worker-2", AgentType: "coding"},
	})
	if err != nil {
		t.Fatalf("ClaimStepsBatch failed: %v", err)
	}
	if claimSummary.ClaimedCount != 2 {
		t.Fatalf("expected 2 claimed steps, got %d", claimSummary.ClaimedCount)
	}

	lease1 := claimSummary.Results[0].Lease
	lease2 := claimSummary.Results[1].Lease
	defer func() {
		if lease1 != nil && lease1.IsValid() {
			_ = lease1.Release()
		}
		if lease2 != nil && lease2.IsValid() {
			_ = lease2.Release()
		}
	}()

	// Inject a deterministic task-save failure during ReleaseStepsBatch.
	taskStore.SetSaveFailureForTest(errors.New("injected task save failure"))
	t.Cleanup(func() { taskStore.SetSaveFailureForTest(nil) })

	_, err = swarmStore.ReleaseStepsBatch(ctx, projectID, []StepReleaseRequest{
		{Lease: lease1, Outcome: task.StepComplete},
		{Lease: lease2, Outcome: task.StepComplete},
	})
	if err == nil {
		t.Fatal("expected ReleaseStepsBatch to fail on injected task save failure, got nil")
	}

	// Finding C: leases must NOT be released before durable persistence succeeds.
	if !lease1.IsValid() {
		t.Errorf("lease1 was prematurely released despite taskStore.Save failure")
	}
	if !lease2.IsValid() {
		t.Errorf("lease2 was prematurely released despite taskStore.Save failure")
	}

	// Underlying OS worker locks must still be held so no competing worker can claim the steps.
	if probe1, probeErr := taskStore.TryAcquireWorkerLease(projectID, "step-1", "probe-1"); probeErr == nil {
		_ = probe1.Release()
		t.Errorf("step-1 OS worker lease was released despite failed ReleaseStepsBatch")
	} else if !errors.Is(probeErr, task.ErrExecutionLeaseHeld) {
		t.Errorf("step-1 probe unexpected error: %v", probeErr)
	}

	if probe2, probeErr := taskStore.TryAcquireWorkerLease(projectID, "step-2", "probe-2"); probeErr == nil {
		_ = probe2.Release()
		t.Errorf("step-2 OS worker lease was released despite failed ReleaseStepsBatch")
	} else if !errors.Is(probeErr, task.ErrExecutionLeaseHeld) {
		t.Errorf("step-2 probe unexpected error: %v", probeErr)
	}
}

func TestPhase14A_TeamC_ReleaseRollbackOnSwarmSaveFailure(t *testing.T) {
	swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
	defer cleanup()

	ctx := context.Background()
	projectID := "proj-phase14a-release-swarm-fail"
	pt := task.NewTaskWithID(projectID, "Release Swarm Save Fail", "Verify task rollback and lease retention on swarm save failure")
	pt.Steps = []task.PlanStep{
		{
			ID:            "step-1",
			Title:         "Step 1",
			Intent:        task.IntentImplementation,
			Status:        task.StepReady,
			AssignedAgent: "coding",
			TargetFiles:   []string{"a.go"},
			MaxRetries:    3,
		},
		{
			ID:            "step-2",
			Title:         "Step 2",
			Intent:        task.IntentImplementation,
			Status:        task.StepReady,
			AssignedAgent: "coding",
			TargetFiles:   []string{"b.go"},
			MaxRetries:    3,
		},
	}
	sw := NewSwarmState(projectID, 2)
	if err := swarmStore.CreateProject(ctx, pt, sw); err != nil {
		t.Fatalf("CreateProject failed: %v", err)
	}

	claimSummary, err := swarmStore.ClaimStepsBatch(ctx, projectID, []StepClaimRequest{
		{StepID: "step-1", WorkerID: "worker-1", AgentType: "coding"},
		{StepID: "step-2", WorkerID: "worker-2", AgentType: "coding"},
	})
	if err != nil {
		t.Fatalf("ClaimStepsBatch failed: %v", err)
	}
	if claimSummary.ClaimedCount != 2 {
		t.Fatalf("expected 2 claimed steps, got %d", claimSummary.ClaimedCount)
	}

	lease1 := claimSummary.Results[0].Lease
	lease2 := claimSummary.Results[1].Lease
	defer func() {
		if lease1 != nil && lease1.IsValid() {
			_ = lease1.Release()
		}
		if lease2 != nil && lease2.IsValid() {
			_ = lease2.Release()
		}
	}()

	ptBefore, err := taskStore.Load(projectID)
	if err != nil {
		t.Fatalf("Load task before release failed: %v", err)
	}

	// Inject a deterministic swarm-save failure while the task file remains
	// writable, so ReleaseStepsBatch must roll the task back.
	swarmStore.SetSaveFailureForTest(errors.New("injected swarm save failure"))
	t.Cleanup(func() { swarmStore.SetSaveFailureForTest(nil) })

	_, err = swarmStore.ReleaseStepsBatch(ctx, projectID, []StepReleaseRequest{
		{Lease: lease1, Outcome: task.StepComplete},
		{Lease: lease2, Outcome: task.StepComplete},
	})
	if err == nil {
		t.Fatal("expected ReleaseStepsBatch to fail on injected swarm save failure, got nil")
	}

	// Verify <projectID>.json was rolled back and NOT left falsely marked StepComplete (split-brain).
	ptAfter, err := taskStore.Load(projectID)
	if err != nil {
		t.Fatalf("Load task after failed release: %v", err)
	}
	for _, stepID := range []string{"step-1", "step-2"} {
		beforeStep := ptBefore.FindStep(stepID)
		afterStep := ptAfter.FindStep(stepID)
		if afterStep == nil {
			t.Fatalf("step %s missing after rollback", stepID)
		}
		if afterStep.Status != task.StepRunning {
			t.Errorf("step %s split-brain: expected rolled back status %v, got %v", stepID, task.StepRunning, afterStep.Status)
		}
		if afterStep.AssignedWorker != beforeStep.AssignedWorker {
			t.Errorf("step %s AssignedWorker = %q, want restored %q", stepID, afterStep.AssignedWorker, beforeStep.AssignedWorker)
		}
		if afterStep.RetryCount != beforeStep.RetryCount {
			t.Errorf("step %s RetryCount = %d, want preserved %d", stepID, afterStep.RetryCount, beforeStep.RetryCount)
		}
	}

	// Verify <projectID>.swarm.json still has active assignments.
	swAfter, err := swarmStore.LoadSwarm(projectID)
	if err != nil {
		t.Fatalf("LoadSwarm after failed release: %v", err)
	}
	for _, asgn := range swAfter.Assignments {
		if asgn.Status != AssignmentActive {
			t.Errorf("assignment %s status = %v, want %v", asgn.AssignmentID, asgn.Status, AssignmentActive)
		}
	}

	// Verify leases remain valid and OS worker locks remain held.
	if !lease1.IsValid() {
		t.Errorf("lease1 was prematurely released despite SaveSwarm failure")
	}
	if !lease2.IsValid() {
		t.Errorf("lease2 was prematurely released despite SaveSwarm failure")
	}
	if probe1, probeErr := taskStore.TryAcquireWorkerLease(projectID, "step-1", "probe-1"); probeErr == nil {
		_ = probe1.Release()
		t.Errorf("step-1 OS worker lease was released despite SaveSwarm failure")
	} else if !errors.Is(probeErr, task.ErrExecutionLeaseHeld) {
		t.Errorf("step-1 probe unexpected error: %v", probeErr)
	}
	if probe2, probeErr := taskStore.TryAcquireWorkerLease(projectID, "step-2", "probe-2"); probeErr == nil {
		_ = probe2.Release()
		t.Errorf("step-2 OS worker lease was released despite SaveSwarm failure")
	} else if !errors.Is(probeErr, task.ErrExecutionLeaseHeld) {
		t.Errorf("step-2 probe unexpected error: %v", probeErr)
	}
}

func TestPhase14A_TeamC_OrchestratorDoesNotDiscardReleaseError(t *testing.T) {
	wsDir := filepath.Join(t.TempDir(), "workspace")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
	defer cleanup()
	t.Cleanup(func() { swarmStore.SetSaveFailureForTest(nil) })

	projectID := "proj-phase14a-orch-release-err"

	// Inject swarm persistence failure right after ClaimStepsBatch succeeds and
	// the worker begins executing, before ReleaseStepsBatch runs. The factory is
	// called after the claim, so the claim itself still persists normally.
	runtimeFactory := func(agentType string) (*runtime.Runtime, error) {
		swarmStore.SetSaveFailureForTest(errors.New("injected swarm save failure"))
		p := &mockScriptedProvider{
			events: []providers.StreamEvent{
				{Text: "Step executed successfully"},
			},
		}
		return runtime.NewTestRuntime(p), nil
	}

	cfg := DefaultConfig()
	cfg.MaxConcurrency = 1
	orch := NewOrchestrator(swarmStore, wsDir, runtimeFactory, cfg)

	steps := []task.PlanStep{
		{
			ID:            "step-1",
			Title:         "Research Step",
			Intent:        task.IntentResearch,
			Status:        task.StepReady,
			AssignedAgent: "research",
			MaxRetries:    3,
		},
	}
	if _, _, err := orch.CreateProject(context.Background(), projectID, "Orch Release Error", "Verify orchestrator does not discard release error", steps); err != nil {
		t.Fatalf("CreateProject failed: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	code, runErr := orch.Run(ctx, projectID)

	// Orchestrator must NOT silently swallow ReleaseStepsBatch failure and report ExitOK.
	if runErr == nil || code == recovery.ExitOK {
		t.Fatalf("expected Orchestrator.Run to fail when release persistence fails, got code=%d err=%v", code, runErr)
	}

	// Neither task nor swarm may be marked complete after failed release persistence.
	ptFinal, err := taskStore.Load(projectID)
	if err != nil {
		t.Fatalf("Load final task failed: %v", err)
	}
	if ptFinal.Status == task.TaskComplete {
		t.Errorf("task was falsely marked TaskComplete despite release persistence failure")
	}
	if st := ptFinal.FindStep("step-1"); st != nil && st.Status == task.StepComplete {
		t.Errorf("step-1 was falsely marked StepComplete despite release persistence failure")
	}

	swFinal, err := swarmStore.LoadSwarm(projectID)
	if err != nil {
		t.Fatalf("LoadSwarm final failed: %v", err)
	}
	if swFinal.Status == SwarmComplete {
		t.Errorf("swarm was falsely marked SwarmComplete despite release persistence failure")
	}
}
