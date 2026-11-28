package swarm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"forcefield/internal/providers"
	"forcefield/internal/recovery"
	sruntime "forcefield/internal/runtime"
	"forcefield/internal/task"
)

func TestBatchClaim_EmptyAndSingle(t *testing.T) {
	swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
	defer cleanup()
	ctx := context.Background()

	projectID := "proj-batch-empty-single"
	pt := task.NewTaskWithID(projectID, "Empty and Single Test", "Test batch basics")
	pt.Steps = []task.PlanStep{
		{ID: "step-1", Title: "Step 1", Status: task.StepReady, AssignedAgent: "coding", MaxRetries: 3},
	}
	sw := NewSwarmState(projectID, 3)
	if err := swarmStore.CreateProject(ctx, pt, sw); err != nil {
		t.Fatalf("CreateProject failed: %v", err)
	}

	// 1. Empty batch request
	summary, err := swarmStore.ClaimStepsBatch(ctx, projectID, nil)
	if err != nil {
		t.Fatalf("ClaimStepsBatch empty failed: %v", err)
	}
	if summary.ClaimedCount != 0 || summary.SkippedCount != 0 {
		t.Errorf("expected 0 claimed, 0 skipped; got claimed=%d, skipped=%d", summary.ClaimedCount, summary.SkippedCount)
	}

	// 2. Single-step batch request
	requests := []StepClaimRequest{
		{StepID: "step-1", WorkerID: "worker-coding-step-1", AgentType: "coding"},
	}
	summary, err = swarmStore.ClaimStepsBatch(ctx, projectID, requests)
	if err != nil {
		t.Fatalf("ClaimStepsBatch single failed: %v", err)
	}
	if summary.ClaimedCount != 1 || summary.SkippedCount != 0 {
		t.Fatalf("expected 1 claimed, 0 skipped; got claimed=%d, skipped=%d", summary.ClaimedCount, summary.SkippedCount)
	}
	if summary.Results[0].Lease == nil || !summary.Results[0].Lease.IsValid() {
		t.Fatal("expected valid worker lease for step-1")
	}
	defer summary.Results[0].Lease.Release()

	// Verify disk state
	loadedTask, err := taskStore.Load(projectID)
	if err != nil {
		t.Fatalf("Load task failed: %v", err)
	}
	st := loadedTask.FindStep("step-1")
	if st.Status != task.StepRunning || st.AssignedWorker != "worker-coding-step-1" {
		t.Errorf("step state on disk: status=%v, worker=%v", st.Status, st.AssignedWorker)
	}

	loadedSwarm, err := swarmStore.LoadSwarm(projectID)
	if err != nil {
		t.Fatalf("Load swarm failed: %v", err)
	}
	if len(loadedSwarm.Assignments) != 1 || loadedSwarm.Assignments[0].Status != AssignmentActive {
		t.Errorf("assignment state on disk: %+v", loadedSwarm.Assignments)
	}
}

func TestBatchClaim_Full32Steps(t *testing.T) {
	swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
	defer cleanup()
	ctx := context.Background()

	projectID := "proj-batch-32-steps"
	pt := task.NewTaskWithID(projectID, "Full 32 Batch", "Test 32 steps in one batch")
	numSteps := 32
	steps := make([]task.PlanStep, numSteps)
	requests := make([]StepClaimRequest, numSteps)

	for i := 0; i < numSteps; i++ {
		sID := fmt.Sprintf("step-%02d", i)
		wID := fmt.Sprintf("worker-coding-step-%02d", i)
		steps[i] = task.PlanStep{
			ID:            sID,
			Title:         fmt.Sprintf("Step %d", i),
			Status:        task.StepReady,
			AssignedAgent: "coding",
			TargetFiles:   []string{fmt.Sprintf("pkg/file_%02d.go", i)},
			MaxRetries:    3,
		}
		requests[i] = StepClaimRequest{
			StepID:    sID,
			WorkerID:  wID,
			AgentType: "coding",
		}
	}
	pt.Steps = steps
	sw := NewSwarmState(projectID, 32)
	if err := swarmStore.CreateProject(ctx, pt, sw); err != nil {
		t.Fatalf("CreateProject failed: %v", err)
	}

	summary, err := swarmStore.ClaimStepsBatch(ctx, projectID, requests)
	if err != nil {
		t.Fatalf("ClaimStepsBatch 32 steps failed: %v", err)
	}
	if summary.ClaimedCount != 32 || summary.SkippedCount != 0 {
		t.Fatalf("expected 32 claimed, 0 skipped; got claimed=%d, skipped=%d", summary.ClaimedCount, summary.SkippedCount)
	}

	// Release all leases
	for _, res := range summary.Results {
		if res.Lease == nil || !res.Lease.IsValid() {
			t.Fatalf("expected valid lease for %s", res.StepID)
		}
		_ = res.Lease.Release()
	}

	// Verify disk state
	loadedTask, err := taskStore.Load(projectID)
	if err != nil {
		t.Fatalf("Load task failed: %v", err)
	}
	for i, s := range loadedTask.Steps {
		if s.Status != task.StepRunning || s.AssignedWorker != requests[i].WorkerID {
			t.Errorf("step %s on disk status=%v, worker=%v", s.ID, s.Status, s.AssignedWorker)
		}
	}

	loadedSwarm, err := swarmStore.LoadSwarm(projectID)
	if err != nil {
		t.Fatalf("Load swarm failed: %v", err)
	}
	if len(loadedSwarm.Assignments) != 32 {
		t.Errorf("expected 32 assignments on disk, got %d", len(loadedSwarm.Assignments))
	}
}

func TestBatchClaim_DependencyValidation(t *testing.T) {
	swarmStore, _, cleanup := setupTestSwarmStore(t)
	defer cleanup()
	ctx := context.Background()

	projectID := "proj-batch-deps"
	pt := task.NewTaskWithID(projectID, "Dependency Batch Test", "Test dependency enforcement")
	pt.Steps = []task.PlanStep{
		{ID: "step-root", Title: "Root Step", Status: task.StepReady, AssignedAgent: "coding", MaxRetries: 3},
		{ID: "step-dependent", Title: "Dependent Step", Status: task.StepPending, Dependencies: []string{"step-root"}, AssignedAgent: "coding", MaxRetries: 3},
	}
	sw := NewSwarmState(projectID, 2)
	_ = swarmStore.CreateProject(ctx, pt, sw)

	requests := []StepClaimRequest{
		{StepID: "step-root", WorkerID: "worker-root", AgentType: "coding"},
		{StepID: "step-dependent", WorkerID: "worker-dep", AgentType: "coding"},
	}

	summary, err := swarmStore.ClaimStepsBatch(ctx, projectID, requests)
	if err != nil {
		t.Fatalf("ClaimStepsBatch failed: %v", err)
	}
	defer func() {
		for _, r := range summary.Results {
			if r.Lease != nil {
				_ = r.Lease.Release()
			}
		}
	}()

	if summary.ClaimedCount != 1 || summary.SkippedCount != 1 {
		t.Fatalf("expected 1 claimed, 1 skipped; got claimed=%d, skipped=%d", summary.ClaimedCount, summary.SkippedCount)
	}
	if summary.Results[0].Lease == nil {
		t.Errorf("expected root step claimed with valid lease")
	}
	if summary.Results[1].Err == nil {
		t.Errorf("expected dependent step to be rejected with dependency error")
	}
}

func TestBatchClaim_IntraBatchTargetConflict(t *testing.T) {
	swarmStore, _, cleanup := setupTestSwarmStore(t)
	defer cleanup()
	ctx := context.Background()

	projectID := "proj-batch-conflicts"
	pt := task.NewTaskWithID(projectID, "Conflict Batch Test", "Test intra-batch target conflicts")
	pt.Steps = []task.PlanStep{
		{ID: "step-1", Title: "File Step", Intent: task.IntentImplementation, Status: task.StepReady, TargetFiles: []string{"pkg/auth/token.go"}, AssignedAgent: "coding", MaxRetries: 3},
		{ID: "step-2", Title: "Dir Conflict Step", Intent: task.IntentImplementation, Status: task.StepReady, TargetFiles: []string{"pkg/auth"}, AssignedAgent: "coding", MaxRetries: 3},
		{ID: "step-3", Title: "Disjoint Step", Intent: task.IntentImplementation, Status: task.StepReady, TargetFiles: []string{"pkg/server/server.go"}, AssignedAgent: "coding", MaxRetries: 3},
	}
	sw := NewSwarmState(projectID, 3)
	_ = swarmStore.CreateProject(ctx, pt, sw)

	requests := []StepClaimRequest{
		{StepID: "step-1", WorkerID: "worker-1", AgentType: "coding"},
		{StepID: "step-2", WorkerID: "worker-2", AgentType: "coding"},
		{StepID: "step-3", WorkerID: "worker-3", AgentType: "coding"},
	}

	summary, err := swarmStore.ClaimStepsBatch(ctx, projectID, requests)
	if err != nil {
		t.Fatalf("ClaimStepsBatch failed: %v", err)
	}
	defer func() {
		for _, r := range summary.Results {
			if r.Lease != nil {
				_ = r.Lease.Release()
			}
		}
	}()

	if summary.ClaimedCount != 2 || summary.SkippedCount != 1 {
		t.Fatalf("expected 2 claimed, 1 skipped; got claimed=%d, skipped=%d", summary.ClaimedCount, summary.SkippedCount)
	}
	if summary.Results[0].Lease == nil {
		t.Errorf("step-1 should be claimed")
	}
	if summary.Results[1].Err == nil {
		t.Errorf("step-2 should be skipped due to directory collision with step-1")
	}
	if summary.Results[2].Lease == nil {
		t.Errorf("step-3 should be claimed (disjoint)")
	}
}

func TestBatchClaim_PartialLeaseRollback(t *testing.T) {
	swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
	defer cleanup()
	ctx := context.Background()

	projectID := "proj-batch-rollback"
	pt := task.NewTaskWithID(projectID, "Rollback Test", "Test lease failure rollback")
	pt.Steps = []task.PlanStep{
		{ID: "step-1", Title: "Step 1", Status: task.StepReady, AssignedAgent: "coding", MaxRetries: 3},
		{ID: "step-2", Title: "Step 2", Status: task.StepReady, AssignedAgent: "coding", MaxRetries: 3},
	}
	sw := NewSwarmState(projectID, 2)
	_ = swarmStore.CreateProject(ctx, pt, sw)

	// Pre-lock step-2 externally to force lease acquisition failure
	externalLease, err := taskStore.TryAcquireWorkerLease(projectID, "step-2", "external-holder")
	if err != nil {
		t.Fatalf("external lease acquisition: %v", err)
	}
	defer externalLease.Release()

	requests := []StepClaimRequest{
		{StepID: "step-1", WorkerID: "worker-1", AgentType: "coding"},
		{StepID: "step-2", WorkerID: "worker-2", AgentType: "coding"},
	}

	// Attempt batch claim: step-1 lease succeeds, step-2 lease fails!
	summary, err := swarmStore.ClaimStepsBatch(ctx, projectID, requests)
	if err == nil {
		t.Fatal("expected ClaimStepsBatch to fail when step-2 lease is held, but got nil error")
	}
	if summary != nil {
		t.Errorf("expected nil summary on batch lease failure, got: %+v", summary)
	}

	// Verify Rollback Invariants:
	// 1. Step 1's worker lease must have been released!
	testLease, err := taskStore.TryAcquireWorkerLease(projectID, "step-1", "probe-rollback")
	if err != nil {
		t.Fatalf("expected step-1 lease to be released and re-acquirable after rollback, got error: %v", err)
	}
	_ = testLease.Release()

	// 2. Disk state must NOT have been updated (step-1 must still be StepReady)!
	reloadedTask, _ := taskStore.Load(projectID)
	st1 := reloadedTask.FindStep("step-1")
	if st1.Status != task.StepReady || st1.AssignedWorker != "" {
		t.Errorf("step-1 state corrupted on disk: status=%v, worker=%q", st1.Status, st1.AssignedWorker)
	}

	reloadedSwarm, _ := swarmStore.LoadSwarm(projectID)
	if len(reloadedSwarm.Assignments) != 0 {
		t.Errorf("swarm assignments should be empty after rollback, got: %d", len(reloadedSwarm.Assignments))
	}
}

func TestBatchClaim_DualWriteCrashBoundaries(t *testing.T) {
	swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
	defer cleanup()
	ctx := context.Background()

	projectID := "proj-batch-dualwrite"
	pt := task.NewTaskWithID(projectID, "Dual Write Test", "Test dual write failure rollback")
	pt.Steps = []task.PlanStep{
		{ID: "step-1", Title: "Step 1", Status: task.StepReady, AssignedAgent: "coding", MaxRetries: 3},
		{ID: "step-2", Title: "Step 2", Status: task.StepReady, AssignedAgent: "coding", MaxRetries: 3},
	}
	sw := NewSwarmState(projectID, 2)
	_ = swarmStore.CreateProject(ctx, pt, sw)

	// Inject a deterministic swarm-save failure for the second write of the
	// batch. This does not depend on filesystem rename/permission semantics.
	swarmStore.SetSaveFailureForTest(errors.New("injected swarm save failure"))
	t.Cleanup(func() { swarmStore.SetSaveFailureForTest(nil) })

	requests := []StepClaimRequest{
		{StepID: "step-1", WorkerID: "worker-1", AgentType: "coding"},
		{StepID: "step-2", WorkerID: "worker-2", AgentType: "coding"},
	}

	_, err := swarmStore.ClaimStepsBatch(ctx, projectID, requests)
	if err == nil {
		t.Fatal("expected ClaimStepsBatch to fail when SaveSwarm fails, got nil")
	}

	// Verify rollback on disk:
	// Steps in task.json must have been rolled back to StepReady!
	reloadedTask, _ := taskStore.Load(projectID)
	for _, s := range reloadedTask.Steps {
		if s.Status != task.StepReady || s.AssignedWorker != "" {
			t.Errorf("step %s was not rolled back to StepReady after dual-write failure: status=%v, worker=%q",
				s.ID, s.Status, s.AssignedWorker)
		}
	}

	// Verify leases were released and are re-acquirable
	l1, err := taskStore.TryAcquireWorkerLease(projectID, "step-1", "probe-l1")
	if err != nil {
		t.Fatalf("step-1 lease not released after dual-write failure: %v", err)
	}
	_ = l1.Release()

	l2, err := taskStore.TryAcquireWorkerLease(projectID, "step-2", "probe-l2")
	if err != nil {
		t.Fatalf("step-2 lease not released after dual-write failure: %v", err)
	}
	_ = l2.Release()
}

func TestBatchClaim_ConcurrentBatchClaims(t *testing.T) {
	swarmStore, _, cleanup := setupTestSwarmStore(t)
	defer cleanup()
	ctx := context.Background()

	projectID := "proj-batch-concurrent"
	pt := task.NewTaskWithID(projectID, "Concurrent Batches", "Test concurrent batch claims")
	numSteps := 16
	steps := make([]task.PlanStep, numSteps)
	for i := 0; i < numSteps; i++ {
		steps[i] = task.PlanStep{
			ID:            fmt.Sprintf("step-%02d", i),
			Title:         fmt.Sprintf("Step %d", i),
			Status:        task.StepReady,
			AssignedAgent: "coding",
			TargetFiles:   []string{fmt.Sprintf("pkg/file_%02d.go", i)},
			MaxRetries:    3,
		}
	}
	pt.Steps = steps
	sw := NewSwarmState(projectID, numSteps)
	_ = swarmStore.CreateProject(ctx, pt, sw)

	// Two competing batches attempting to claim overlapping subsets of the 16 steps
	var wg sync.WaitGroup
	var sumA, sumB *BatchClaimSummary
	var errA, errB error

	reqsA := make([]StepClaimRequest, 10)
	for i := 0; i < 10; i++ {
		reqsA[i] = StepClaimRequest{StepID: fmt.Sprintf("step-%02d", i), WorkerID: fmt.Sprintf("worker-A-%02d", i), AgentType: "coding"}
	}
	reqsB := make([]StepClaimRequest, 10)
	for i := 6; i < 16; i++ {
		reqsB[i-6] = StepClaimRequest{StepID: fmt.Sprintf("step-%02d", i), WorkerID: fmt.Sprintf("worker-B-%02d", i), AgentType: "coding"}
	}

	wg.Add(2)
	go func() {
		defer wg.Done()
		sumA, errA = swarmStore.ClaimStepsBatch(ctx, projectID, reqsA)
	}()
	go func() {
		defer wg.Done()
		sumB, errB = swarmStore.ClaimStepsBatch(ctx, projectID, reqsB)
	}()
	wg.Wait()

	if errA != nil {
		t.Fatalf("Batch A failed: %v", errA)
	}
	if errB != nil {
		t.Fatalf("Batch B failed: %v", errB)
	}

	totalClaimed := sumA.ClaimedCount + sumB.ClaimedCount
	if totalClaimed != 16 {
		t.Errorf("expected exactly 16 total unique claims across batches A and B, got %d (A=%d, B=%d)",
			totalClaimed, sumA.ClaimedCount, sumB.ClaimedCount)
	}

	// Clean up leases
	for _, r := range sumA.Results {
		if r.Lease != nil {
			_ = r.Lease.Release()
		}
	}
	for _, r := range sumB.Results {
		if r.Lease != nil {
			_ = r.Lease.Release()
		}
	}
}

func TestBatchClaim_ContextCancellation(t *testing.T) {
	swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
	defer cleanup()

	projectID := "proj-batch-cancel"
	pt := task.NewTaskWithID(projectID, "Cancel Test", "Test batch cancellation")
	pt.Steps = []task.PlanStep{
		{ID: "step-1", Title: "Step 1", Status: task.StepReady, AssignedAgent: "coding", MaxRetries: 3},
	}
	sw := NewSwarmState(projectID, 2)
	_ = swarmStore.CreateProject(context.Background(), pt, sw)

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // Cancel context immediately before calling

	requests := []StepClaimRequest{
		{StepID: "step-1", WorkerID: "worker-1", AgentType: "coding"},
	}

	_, err := swarmStore.ClaimStepsBatch(ctx, projectID, requests)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got: %v", err)
	}

	// Step remains StepReady
	reloaded, _ := taskStore.Load(projectID)
	if reloaded.FindStep("step-1").Status != task.StepReady {
		t.Errorf("step status should remain StepReady, got %v", reloaded.FindStep("step-1").Status)
	}
}

func TestBatchClaim_RecoveryAfterInterruptedBatch(t *testing.T) {
	swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
	defer cleanup()
	ctx := context.Background()

	projectID := "proj-batch-interrupted"
	pt := task.NewTaskWithID(projectID, "Interrupted Batch", "Test recovery after crash post-batch commit")
	numSteps := 5
	steps := make([]task.PlanStep, numSteps)
	requests := make([]StepClaimRequest, numSteps)
	for i := 0; i < numSteps; i++ {
		sID := fmt.Sprintf("step-%d", i)
		wID := fmt.Sprintf("worker-%d", i)
		steps[i] = task.PlanStep{
			ID:            sID,
			Title:         fmt.Sprintf("Step %d", i),
			Status:        task.StepReady,
			AssignedAgent: "coding",
			MaxRetries:    3,
		}
		requests[i] = StepClaimRequest{StepID: sID, WorkerID: wID, AgentType: "coding"}
	}
	pt.Steps = steps
	sw := NewSwarmState(projectID, numSteps)
	_ = swarmStore.CreateProject(ctx, pt, sw)

	// Claim batch of 5 steps
	summary, err := swarmStore.ClaimStepsBatch(ctx, projectID, requests)
	if err != nil {
		t.Fatalf("ClaimStepsBatch failed: %v", err)
	}
	if summary.ClaimedCount != 5 {
		t.Fatalf("expected 5 claimed, got %d", summary.ClaimedCount)
	}

	// Simulate orchestrator crash before workers run: all 5 leases are released (kernel closed)
	for _, r := range summary.Results {
		_ = r.Lease.Release()
	}

	// Run ReconcileAbandoned (as done on restart by orchestrator.Run)
	reclaimed, err := swarmStore.ReconcileAbandoned(ctx, projectID, 0)
	if err != nil {
		t.Fatalf("ReconcileAbandoned failed: %v", err)
	}
	if len(reclaimed) != 5 {
		t.Fatalf("expected 5 reclaimed steps, got %d", len(reclaimed))
	}

	// Verify all 5 steps are safely reverted to StepReady with RetryCount=1
	reloadedTask, _ := taskStore.Load(projectID)
	for _, s := range reloadedTask.Steps {
		if s.Status != task.StepReady || s.RetryCount != 1 || s.AssignedWorker != "" {
			t.Errorf("reclaimed step %s state: status=%v, retries=%d, worker=%q",
				s.ID, s.Status, s.RetryCount, s.AssignedWorker)
		}
	}
}

func TestBatchClaim_MacroBudgetAccounting(t *testing.T) {
	wsDir := filepath.Join(t.TempDir(), "workspace")
	_ = os.MkdirAll(wsDir, 0755)

	swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
	defer cleanup()

	rf := func(agentType string) (*sruntime.Runtime, error) {
		p := &mockScriptedProvider{
			events: []providers.StreamEvent{
				{Text: "step done"},
			},
		}
		return sruntime.NewTestRuntime(p), nil
	}
	cfg := DefaultConfig()
	cfg.MaxConcurrency = 8
	orch := NewOrchestrator(swarmStore, wsDir, rf, cfg)

	numSteps := 24
	steps := make([]task.PlanStep, numSteps)
	for i := 0; i < numSteps; i++ {
		steps[i] = task.PlanStep{
			ID:            fmt.Sprintf("step-%02d", i),
			Title:         fmt.Sprintf("Step %d", i),
			Status:        task.StepReady,
			AssignedAgent: "coding",
			TargetFiles:   []string{fmt.Sprintf("pkg/file_%02d.go", i)},
			MaxRetries:    3,
		}
	}

	projectID := "proj-macro-budget-batch"
	pt, _, err := orch.CreateProject(context.Background(), projectID, "Macro Budget Test", "Verify 24 steps", steps)
	if err != nil {
		t.Fatalf("CreateProject failed: %v", err)
	}

	// Verify CreateProject dynamically calibrated pt.Budget.MaxRuns
	expectedMinRuns := numSteps * (cfg.MaxRetriesPerStep + 1)
	if pt.Budget.MaxRuns < expectedMinRuns {
		t.Fatalf("pt.Budget.MaxRuns = %d, expected at least %d", pt.Budget.MaxRuns, expectedMinRuns)
	}

	// Run orchestrator to completion
	exitCode, runErr := orch.Run(context.Background(), projectID)
	if runErr != nil || exitCode != recovery.ExitOK {
		t.Fatalf("orch.Run failed: code=%d, err=%v", exitCode, runErr)
	}

	finalTask, err := taskStore.Load(projectID)
	if err != nil {
		t.Fatalf("Load final task failed: %v", err)
	}
	if finalTask.Status != task.TaskComplete {
		t.Errorf("task status = %v, want Complete", finalTask.Status)
	}
	for _, s := range finalTask.Steps {
		if s.Status != task.StepComplete {
			t.Errorf("step %s status = %v, want Complete", s.ID, s.Status)
		}
	}
}

func TestBatchClaim_NoFalseTaskCompletion(t *testing.T) {
	wsDir := filepath.Join(t.TempDir(), "workspace")
	_ = os.MkdirAll(wsDir, 0755)

	swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
	defer cleanup()

	// Provider that fails on step-fail
	rf := func(agentType string) (*sruntime.Runtime, error) {
		p := &mockScriptedProvider{
			events: []providers.StreamEvent{
				{Text: "failed step"},
				{Err: errors.New("simulated fatal failure")},
			},
		}
		return sruntime.NewTestRuntime(p), nil
	}
	cfg := DefaultConfig()
	cfg.MaxConcurrency = 4
	orch := NewOrchestrator(swarmStore, wsDir, rf, cfg)

	steps := []task.PlanStep{
		{ID: "step-fail", Title: "Failing Step", Status: task.StepReady, AssignedAgent: "coding", MaxRetries: 1},
		{ID: "step-dependent", Title: "Dependent Step", Status: task.StepPending, Dependencies: []string{"step-fail"}, AssignedAgent: "coding", MaxRetries: 1},
	}

	projectID := "proj-no-false-complete"
	_, _, err := orch.CreateProject(context.Background(), projectID, "Integrity Test", "Ensure no false complete", steps)
	if err != nil {
		t.Fatalf("CreateProject failed: %v", err)
	}

	exitCode, _ := orch.Run(context.Background(), projectID)
	if exitCode == recovery.ExitOK {
		t.Fatal("expected non-zero exit code due to step failure")
	}

	finalTask, _ := taskStore.Load(projectID)
	if finalTask.Status == task.TaskComplete {
		t.Fatal("CRITICAL INVARIANT VIOLATION: task was marked Complete despite failed/unrun steps")
	}
	if finalTask.FindStep("step-dependent").Status == task.StepComplete {
		t.Fatal("CRITICAL INVARIANT VIOLATION: dependent unrun step marked Complete")
	}
}
