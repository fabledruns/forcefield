package swarm

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"forcefield/internal/runtime"
	"forcefield/internal/task"
)

// Acceptance Test: 32 concurrent workers competing for 10 remaining iterations.
// Invariant: Turn reservations must be atomic and serialized under Tier 1 data lock;
// total iterations must NEVER exceed configured budget (10).
func TestAcceptance_BudgetAccounting_ConcurrentWorkersMaxIterations(t *testing.T) {
	_, taskStore, cleanup := setupTestSwarmStore(t)
	defer cleanup()

	projectID := "proj-concurrent-budget"
	pt := task.NewTaskWithID(projectID, "Concurrent Budget Test", "Test 32 workers competing for 10 iterations")
	pt.Budget.MaxIterations = 10
	pt.Budget.MaxRuns = 50
	_ = taskStore.CreateTask(context.Background(), pt)

	numWorkers := 32
	leases := make([]*task.WorkerLease, numWorkers)
	for i := 0; i < numWorkers; i++ {
		workerID := fmt.Sprintf("worker-%d", i)
		stepID := fmt.Sprintf("step-%d", i)
		l, err := taskStore.AcquireWorkerLease(context.Background(), projectID, stepID, workerID, task.LockOptions{Timeout: 5 * time.Second})
		if err != nil {
			t.Fatalf("failed acquiring worker lease for worker %d: %v", i, err)
		}
		defer l.Release()
		leases[i] = l

		_, err = taskStore.StartWorkerRun(context.Background(), l, "sess-1", stepID)
		if err != nil {
			t.Fatalf("StartWorkerRun failed: %v", err)
		}
	}

	var successfulReservations int64
	var budgetExhaustedErrors int64
	var wg sync.WaitGroup

	for i := 0; i < numWorkers; i++ {
		wg.Add(1)
		go func(workerIdx int) {
			defer wg.Done()
			l := leases[workerIdx]
			res, err := taskStore.ReserveNextTurnIteration(context.Background(), l)
			if err != nil {
				if err == task.ErrIterationBudgetExhausted {
					atomic.AddInt64(&budgetExhaustedErrors, 1)
					return
				}
				t.Errorf("worker %d unexpected error: %v", workerIdx, err)
				return
			}
			if res.Status == task.ReservationCreated {
				atomic.AddInt64(&successfulReservations, 1)
			}
		}(i)
	}

	wg.Wait()

	loadedTask, err := taskStore.Load(projectID)
	if err != nil {
		t.Fatalf("failed loading task: %v", err)
	}

	t.Logf("Successful reservations: %d, Budget exhausted rejections: %d, Total iterations: %d",
		successfulReservations, budgetExhaustedErrors, loadedTask.Usage.TotalIterations)

	if successfulReservations != 10 {
		t.Errorf("successful reservations = %d, want exactly 10", successfulReservations)
	}
	if loadedTask.Usage.TotalIterations != 10 {
		t.Errorf("task TotalIterations = %d, want exactly 10", loadedTask.Usage.TotalIterations)
	}
	if budgetExhaustedErrors != int64(numWorkers-10) {
		t.Errorf("budget exhausted rejections = %d, want %d", budgetExhaustedErrors, numWorkers-10)
	}
}

// Acceptance Test: Stale worker attempts to release after reassignment.
// Invariant: A worker whose assignment was abandoned and reassigned must be rejected
// with an error and must NEVER mutate the active step's status or worker assignment.
func TestAcceptance_Recovery_StaleWorkerReleaseRejected(t *testing.T) {
	store, taskStore, cleanup := setupTestSwarmStore(t)
	defer cleanup()

	projectID := "proj-stale-worker"
	pt := task.NewTaskWithID(projectID, "Stale Worker Test", "Test stale release protection")
	step := task.PlanStep{
		ID:            "step-1",
		Title:         "Shared Step",
		Intent:        task.IntentResearch,
		Status:        task.StepReady,
		AssignedAgent: "research",
		MaxRetries:    3,
	}
	pt.Steps = []task.PlanStep{step}
	sw := NewSwarmState(projectID, 2)
	_ = store.CreateProject(context.Background(), pt, sw)

	// Worker 1 claims step-1
	w1Lease, pt, sw, err := store.ClaimStep(context.Background(), projectID, "step-1", "worker-1", "research")
	if err != nil {
		t.Fatalf("Worker 1 ClaimStep failed: %v", err)
	}

	// Worker 1 process crashes/terminates: OS advisory lock is closed
	_ = w1Lease.Release()

	// ReconcileAbandoned detects abandoned assignment and reclaims step
	reclaimed, err := store.ReconcileAbandoned(context.Background(), projectID, 0)
	if err != nil {
		t.Fatalf("ReconcileAbandoned failed: %v", err)
	}
	if len(reclaimed) != 1 || reclaimed[0] != "step-1" {
		t.Fatalf("expected step-1 reclaimed, got %v", reclaimed)
	}

	// Worker 2 claims step-1
	w2Lease, _, _, err := store.ClaimStep(context.Background(), projectID, "step-1", "worker-2", "research")
	if err != nil {
		t.Fatalf("Worker 2 ClaimStep failed: %v", err)
	}
	defer w2Lease.Release()

	// Worker 1 attempts to release the step as complete using its old lease
	_, _, staleErr := store.ReleaseStep(context.Background(), w1Lease, task.StepComplete, "")
	if staleErr == nil {
		t.Fatalf("expected stale worker release to be rejected with error, got nil!")
	}
	t.Logf("Stale worker release correctly rejected: %v", staleErr)

	// Verify step remains assigned to Worker 2 and running
	reloadedTask, _ := taskStore.Load(projectID)
	reloadedStep := reloadedTask.FindStep("step-1")
	if reloadedStep.Status != task.StepRunning {
		t.Errorf("step status = %v, want StepRunning", reloadedStep.Status)
	}
	if reloadedStep.AssignedWorker != "worker-2" {
		t.Errorf("assigned worker = %q, want worker-2", reloadedStep.AssignedWorker)
	}
}

// Acceptance Test: Operator pause directive always wins over simultaneous execution completion.
// Invariant: Once an operator directive (Pause or Cancel) is committed, orchestrator
// setTaskStatus / setSwarmStatus must NOT overwrite it with Complete.
func TestAcceptance_Lifecycle_OperatorPauseWinsOverCompletion(t *testing.T) {
	wsDir := filepath.Join(t.TempDir(), "workspace")
	_ = os.MkdirAll(wsDir, 0755)
	store, taskStore, cleanup := setupTestSwarmStore(t)
	defer cleanup()

	rf := func(agentType string) (*runtime.Runtime, error) {
		return runtime.NewTestRuntime(&mockScriptedProvider{}), nil
	}
	cfg := DefaultConfig()
	orch := NewOrchestrator(store, wsDir, rf, cfg)

	projectID := "proj-pause-wins"
	pt := task.NewTaskWithID(projectID, "Pause Precedence", "Test pause precedence")
	sw := NewSwarmState(projectID, 2)
	_ = store.CreateProject(context.Background(), pt, sw)

	// Operator pauses the project
	if err := orch.Pause(context.Background(), projectID, "operator paused"); err != nil {
		t.Fatalf("Pause failed: %v", err)
	}

	// Stale orchestrator attempts to mark complete
	err := orch.setSwarmStatus(projectID, SwarmComplete)
	if err == nil {
		t.Fatalf("expected setSwarmStatus on paused project to fail, got nil!")
	}
	t.Logf("setSwarmStatus correctly failed: %v", err)

	err = orch.setTaskStatus(projectID, task.TaskComplete)
	if err == nil {
		t.Fatalf("expected setTaskStatus on paused project to fail, got nil!")
	}
	t.Logf("setTaskStatus correctly failed: %v", err)

	// Verify state remains paused
	reloadedTask, _ := taskStore.Load(projectID)
	if reloadedTask.Status != task.TaskPaused {
		t.Errorf("task status = %v, want TaskPaused", reloadedTask.Status)
	}
	reloadedSwarm, _ := store.LoadSwarm(projectID)
	if reloadedSwarm.Status != SwarmPaused {
		t.Errorf("swarm status = %v, want SwarmPaused", reloadedSwarm.Status)
	}
}

// Acceptance Test: Case-insensitive and root workspace target collision checks.
func TestAcceptance_Filesystem_TargetCollisionEdgeCases(t *testing.T) {
	detector := NewConflictDetector()

	// 1. Case-insensitive path collision
	stepA := task.PlanStep{Intent: task.IntentImplementation, TargetFiles: []string{"PKG/AUTH/TOKEN.GO"}}
	stepB := task.PlanStep{Intent: task.IntentImplementation, TargetFiles: []string{"pkg/auth/token.go"}}
	if !detector.HasTargetConflict(stepA, stepB) {
		t.Errorf("expected case-insensitive collision between PKG/AUTH/TOKEN.GO and pkg/auth/token.go")
	}

	// 2. Root target conflict with subpath
	stepRoot := task.PlanStep{Intent: task.IntentImplementation, TargetFiles: []string{"."}}
	stepSub := task.PlanStep{Intent: task.IntentImplementation, TargetFiles: []string{"pkg/server.go"}}
	if !detector.HasTargetConflict(stepRoot, stepSub) {
		t.Errorf("expected root '.' target to collide with subpath 'pkg/server.go'")
	}

	// 3. Parent directory and deeply nested child
	stepDir := task.PlanStep{Intent: task.IntentImplementation, TargetFiles: []string{"internal/swarm"}}
	stepChild := task.PlanStep{Intent: task.IntentImplementation, TargetFiles: []string{"internal/swarm/store/state.go"}}
	if !detector.HasTargetConflict(stepDir, stepChild) {
		t.Errorf("expected directory 'internal/swarm' to collide with child 'internal/swarm/store/state.go'")
	}

	// 4. Sibling directories with shared prefix do NOT collide
	stepSibling1 := task.PlanStep{Intent: task.IntentImplementation, TargetFiles: []string{"pkg/auth"}}
	stepSibling2 := task.PlanStep{Intent: task.IntentImplementation, TargetFiles: []string{"pkg/author"}}
	if detector.HasTargetConflict(stepSibling1, stepSibling2) {
		t.Errorf("sibling directories 'pkg/auth' and 'pkg/author' should not collide")
	}
}

// Acceptance Test: Integration verification step without execution evidence fails.
func TestAcceptance_Verification_UnverifiedIntegrationStepFails(t *testing.T) {
	store, taskStore, cleanup := setupTestSwarmStore(t)
	defer cleanup()

	projectID := "proj-unverified-integ"
	pt := task.NewTaskWithID(projectID, "Integ Evidence Test", "Test verification enforcement")
	step := task.PlanStep{
		ID:            "step-verify",
		Title:         "Run Verification",
		Intent:        task.IntentVerification,
		Status:        task.StepReady,
		AssignedAgent: "devops",
		Evidence: task.StepEvidence{
			VerificationCmd: []string{"go", "test", "./..."},
		},
		MaxRetries: 2,
	}
	pt.Steps = []task.PlanStep{step}
	sw := NewSwarmState(projectID, 2)
	_ = store.CreateProject(context.Background(), pt, sw)

	lease, pt, sw, err := store.ClaimStep(context.Background(), projectID, "step-verify", "worker-devops-1", "devops")
	if err != nil {
		t.Fatalf("ClaimStep failed: %v", err)
	}

	// Worker attempts to mark StepComplete without running integration check or executing cmd
	ptAfter, _, err := store.ReleaseStep(context.Background(), lease, task.StepComplete, "")
	if err != nil {
		t.Fatalf("ReleaseStep failed: %v", err)
	}

	vStep := ptAfter.FindStep("step-verify")
	// Step must NOT be complete! Because max retries = 2 and this was attempt 1, it should revert to StepReady (failed attempt)
	if vStep.Status == task.StepComplete {
		t.Fatalf("DEFECT: Verification step was marked StepComplete without verification execution!")
	}
	t.Logf("Unverified integration step correctly rejected; current status: %v", vStep.Status)

	reloaded, _ := taskStore.Load(projectID)
	if reloaded.FindStep("step-verify").Status == task.StepComplete {
		t.Fatalf("persisted step was marked StepComplete!")
	}
}
