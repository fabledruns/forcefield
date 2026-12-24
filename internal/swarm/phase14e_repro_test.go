package swarm

import (
	"context"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"forcefield/internal/task"
)

// setupPhase14EStrandedWorker creates a project with step-1 in StepRunning,
// an open TaskRunRecord, an ActiveReservation, and NO AssignmentActive record
// in swarm.json. If holdLease is true, a live Tier 3 WorkerLease is acquired and returned.
func setupPhase14EStrandedWorker(t *testing.T, holdLease bool) (*task.Store, *Store, string, string, *task.WorkerLease) {
	t.Helper()
	ctx := context.Background()
	swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
	t.Cleanup(cleanup)

	projectID := "proj-14e-" + strings.ReplaceAll(t.Name(), "/", "-")
	pt := task.NewTaskWithID(projectID, "Phase 14E Stranded Worker", "Verify live worker reservation protection")
	pt.Budget.MaxTokens = 1000
	pt.Steps = []task.PlanStep{
		{ID: "step-1", Title: "Stranded live step", Intent: task.IntentResearch, Status: task.StepReady, AssignedAgent: "research", MaxRetries: 2},
	}
	sw := NewSwarmState(projectID, 2)
	if err := swarmStore.CreateProject(ctx, pt, sw); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	lease, _, _, err := swarmStore.ClaimStep(ctx, projectID, "step-1", "worker-1", "research")
	if err != nil {
		t.Fatalf("ClaimStep: %v", err)
	}
	runID := lease.RunID()

	if _, err := taskStore.StartWorkerRun(ctx, lease, "sess-14e", "step-1"); err != nil {
		t.Fatalf("StartWorkerRun: %v", err)
	}
	res, err := taskStore.ReserveNextTurnIteration(ctx, lease)
	if err != nil || res.Status != task.ReservationCreated {
		t.Fatalf("ReserveNextTurnIteration: (%+v, %v)", res, err)
	}

	// Simulate split-brain: remove AssignmentActive from swarm.json while step-1
	// remains StepRunning with AssignedRun == runID.
	lock, err := taskStore.AcquireLock(ctx, projectID, task.LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("AcquireLock: %v", err)
	}
	state, err := swarmStore.LoadSwarm(projectID)
	if err != nil {
		_ = lock.Release()
		t.Fatalf("LoadSwarm: %v", err)
	}
	state.Assignments = nil
	if err := swarmStore.SaveSwarm(state); err != nil {
		_ = lock.Release()
		t.Fatalf("SaveSwarm: %v", err)
	}
	_ = lock.Release()

	if !holdLease {
		if err := lease.Release(); err != nil {
			t.Fatalf("lease.Release: %v", err)
		}
		lease = nil
	}

	return taskStore, swarmStore, projectID, runID, lease
}

func TestPhase14E_LiveWorkerReservationProtection(t *testing.T) {
	t.Run("ScenarioA_LiveStrandedWorkerProtected", func(t *testing.T) {
		ctx := context.Background()
		taskStore, swarmStore, projectID, runID, lease := setupPhase14EStrandedWorker(t, true)
		defer func() {
			if lease != nil {
				_ = lease.Release()
			}
		}()

		reclaimed, err := swarmStore.ReconcileAbandoned(ctx, projectID, 10*time.Second)
		if err != nil {
			t.Fatalf("ReconcileAbandoned: %v", err)
		}
		if len(reclaimed) != 0 {
			t.Fatalf("ReconcileAbandoned reclaimed = %v, want empty", reclaimed)
		}

		report, err := swarmStore.RepairSwarm(ctx, projectID, false)
		if err != nil {
			t.Fatalf("RepairSwarm: %v", err)
		}
		if report == nil {
			t.Fatal("RepairSwarm returned nil report")
		}

		pt, err := taskStore.Load(projectID)
		if err != nil {
			t.Fatalf("Load task: %v", err)
		}
		if _, ok := pt.ActiveReservations[runID]; !ok {
			t.Fatalf("ActiveReservations[%s] was settled/deleted while worker lease was held", runID)
		}
		if pt.Usage.UnknownTokens {
			t.Fatalf("UnknownTokens = true, want false while worker lease is held")
		}
		if pt.Usage.UnmeteredIterations != 0 {
			t.Fatalf("UnmeteredIterations = %d, want 0 while worker lease is held", pt.Usage.UnmeteredIterations)
		}

		var foundRun *task.TaskRunRecord
		for i := range pt.Runs {
			if pt.Runs[i].RunID == runID {
				foundRun = &pt.Runs[i]
				break
			}
		}
		if foundRun == nil {
			t.Fatalf("TaskRunRecord %s missing", runID)
		}
		if !foundRun.CompletedAt.IsZero() {
			t.Fatalf("TaskRunRecord %s prematurely closed at %v (outcome=%s) while worker lease held", runID, foundRun.CompletedAt, foundRun.Outcome)
		}

		// Live worker must still be able to complete turn accounting and FinishRun.
		if _, err := taskStore.ReconcileTurnUsage(ctx, lease, 1, 60, 40, 10*time.Millisecond, false); err != nil {
			t.Fatalf("ReconcileTurnUsage after ReconcileAbandoned+RepairSwarm: %v", err)
		}
		if _, err := taskStore.FinishRun(ctx, lease, task.RunCompleted, 0, "completed"); err != nil {
			t.Fatalf("FinishRun after ReconcileAbandoned+RepairSwarm: %v", err)
		}
	})

	t.Run("ScenarioB_AbandonedStrandedWorkerSettledOnce", func(t *testing.T) {
		ctx := context.Background()
		taskStore, swarmStore, projectID, runID, _ := setupPhase14EStrandedWorker(t, false)

		reclaimed, err := swarmStore.ReconcileAbandoned(ctx, projectID, 10*time.Second)
		if err != nil {
			t.Fatalf("ReconcileAbandoned: %v", err)
		}
		if len(reclaimed) != 1 || reclaimed[0] != "step-1" {
			t.Fatalf("ReconcileAbandoned reclaimed = %v, want [step-1]", reclaimed)
		}

		// Run RepairSwarm afterwards as well; reservation must remain settled once.
		if _, err := swarmStore.RepairSwarm(ctx, projectID, false); err != nil {
			t.Fatalf("RepairSwarm: %v", err)
		}

		pt, err := taskStore.Load(projectID)
		if err != nil {
			t.Fatalf("Load task: %v", err)
		}
		if len(pt.ActiveReservations) != 0 {
			t.Fatalf("ActiveReservations = %+v, want empty", pt.ActiveReservations)
		}
		if !pt.Usage.UnknownTokens {
			t.Fatalf("UnknownTokens = false, want true")
		}
		if pt.Usage.UnmeteredIterations != 1 {
			t.Fatalf("UnmeteredIterations = %d, want 1", pt.Usage.UnmeteredIterations)
		}

		var foundRun *task.TaskRunRecord
		for i := range pt.Runs {
			if pt.Runs[i].RunID == runID {
				foundRun = &pt.Runs[i]
				break
			}
		}
		if foundRun == nil || foundRun.CompletedAt.IsZero() || foundRun.Outcome != task.RunInterrupted || !foundRun.TokensUnknown {
			t.Fatalf("TaskRunRecord = %+v, want closed RunInterrupted with TokensUnknown=true", foundRun)
		}
	})

	t.Run("ScenarioC_AmbiguousLeaseProbeFailsSafelyAndIsObservable", func(t *testing.T) {
		ctx := context.Background()
		taskStore, swarmStore, projectID, runID, lease := setupPhase14EStrandedWorker(t, true)
		if err := lease.Release(); err != nil {
			t.Fatalf("lease.Release: %v", err)
		}

		// Replace the worker lease file with a directory so os.OpenFile fails with
		// an OS I/O error rather than ErrExecutionLeaseHeld or nil.
		lockPath, err := taskStore.WorkerLockPath(projectID, "step-1")
		if err != nil {
			t.Fatalf("WorkerLockPath: %v", err)
		}
		if err := os.Remove(lockPath); err != nil && !os.IsNotExist(err) {
			t.Fatalf("Remove lockPath: %v", err)
		}
		if err := os.MkdirAll(lockPath, 0o755); err != nil {
			t.Fatalf("MkdirAll lockPath: %v", err)
		}
		defer func() { _ = os.RemoveAll(lockPath) }()

		reclaimed, recErr := swarmStore.ReconcileAbandoned(ctx, projectID, 10*time.Second)
		if recErr == nil {
			t.Fatalf("ReconcileAbandoned err = nil, want observable probe error")
		}
		if len(reclaimed) != 0 {
			t.Fatalf("ReconcileAbandoned reclaimed = %v, want empty on ambiguous probe", reclaimed)
		}

		report, repErr := swarmStore.RepairSwarm(ctx, projectID, false)
		if repErr != nil {
			t.Fatalf("RepairSwarm: %v", repErr)
		}
		sawProbeFinding := false
		for _, f := range report.Findings {
			if f.Code == "WORKER_LEASE_PROBE_ERROR" && strings.Contains(f.Description, "step-1") {
				sawProbeFinding = true
				break
			}
		}
		if !sawProbeFinding {
			t.Fatalf("RepairSwarm findings = %+v, want WORKER_LEASE_PROBE_ERROR for step-1", report.Findings)
		}

		pt, err := taskStore.Load(projectID)
		if err != nil {
			t.Fatalf("Load task: %v", err)
		}
		if _, ok := pt.ActiveReservations[runID]; !ok {
			t.Fatalf("ActiveReservations[%s] settled despite ambiguous lease probe", runID)
		}
		if pt.Usage.UnknownTokens || pt.Usage.UnmeteredIterations != 0 {
			t.Fatalf("unexpected unmetered accounting on ambiguous probe: UnknownTokens=%v UnmeteredIterations=%d",
				pt.Usage.UnknownTokens, pt.Usage.UnmeteredIterations)
		}
	})

	t.Run("ScenarioD_RepeatedRecoveryIdempotent", func(t *testing.T) {
		ctx := context.Background()
		taskStore, swarmStore, projectID, runID, _ := setupPhase14EStrandedWorker(t, false)

		for i := 0; i < 4; i++ {
			if _, err := swarmStore.ReconcileAbandoned(ctx, projectID, 10*time.Second); err != nil {
				t.Fatalf("ReconcileAbandoned #%d: %v", i, err)
			}
			if _, err := swarmStore.RepairSwarm(ctx, projectID, false); err != nil {
				t.Fatalf("RepairSwarm #%d: %v", i, err)
			}
		}

		pt, err := taskStore.Load(projectID)
		if err != nil {
			t.Fatalf("Load task: %v", err)
		}
		if len(pt.ActiveReservations) != 0 {
			t.Fatalf("ActiveReservations = %+v, want empty", pt.ActiveReservations)
		}
		if pt.Usage.UnmeteredIterations != 1 {
			t.Fatalf("UnmeteredIterations = %d, want 1 after repeated recovery", pt.Usage.UnmeteredIterations)
		}
		if !pt.Usage.UnknownTokens {
			t.Fatalf("UnknownTokens = false, want true")
		}
		for _, r := range pt.Runs {
			if r.RunID == runID && (r.CompletedAt.IsZero() || r.Outcome != task.RunInterrupted) {
				t.Fatalf("Run %s = %+v, want closed RunInterrupted", runID, r)
			}
		}
	})

	t.Run("ScenarioE_ConcurrentRecoveryConsistent", func(t *testing.T) {
		for _, holdLease := range []bool{true, false} {
			name := "live_worker"
			if !holdLease {
				name = "abandoned_worker"
			}
			t.Run(name, func(t *testing.T) {
				ctx := context.Background()
				taskStore, swarmStore, projectID, runID, lease := setupPhase14EStrandedWorker(t, holdLease)
				defer func() {
					if lease != nil {
						_ = lease.Release()
					}
				}()

				const workers = 6
				var wg sync.WaitGroup
				wg.Add(workers)
				for i := 0; i < workers; i++ {
					go func(idx int) {
						defer wg.Done()
						if idx%2 == 0 {
							_, _ = swarmStore.ReconcileAbandoned(ctx, projectID, 10*time.Second)
						} else {
							_, _ = swarmStore.RepairSwarm(ctx, projectID, false)
						}
					}(i)
				}
				wg.Wait()

				pt, err := taskStore.Load(projectID)
				if err != nil {
					t.Fatalf("Load task: %v", err)
				}
				if holdLease {
					if _, ok := pt.ActiveReservations[runID]; !ok {
						t.Fatalf("live reservation %s lost under concurrent recovery", runID)
					}
					if pt.Usage.UnknownTokens || pt.Usage.UnmeteredIterations != 0 {
						t.Fatalf("live worker mutated under concurrent recovery: UnknownTokens=%v UnmeteredIterations=%d",
							pt.Usage.UnknownTokens, pt.Usage.UnmeteredIterations)
					}
				} else {
					if len(pt.ActiveReservations) != 0 {
						t.Fatalf("abandoned reservation %+v remained under concurrent recovery", pt.ActiveReservations)
					}
					if !pt.Usage.UnknownTokens || pt.Usage.UnmeteredIterations != 1 {
						t.Fatalf("abandoned worker accounting = (UnknownTokens=%v, UnmeteredIterations=%d), want (true, 1)",
							pt.Usage.UnknownTokens, pt.Usage.UnmeteredIterations)
					}
				}
			})
		}
	})

	t.Run("StaleAssignmentCannotProtectSupersededOrUnrelatedReservation", func(t *testing.T) {
		ctx := context.Background()
		taskStore, swarmStore, projectID, liveRunID, lease := setupPhase14EStrandedWorker(t, true)
		defer func() {
			if lease != nil {
				_ = lease.Release()
			}
		}()

		// Inject a stale AssignmentActive for step-1 pointing to an old abandoned runID,
		// plus an unrelated dangling reservation.
		staleRunID := "wrun-stale-old"
		unrelatedRunID := "wrun-unrelated-dangling"
		lock, err := taskStore.AcquireLock(ctx, projectID, task.LockOptions{Timeout: 5 * time.Second})
		if err != nil {
			t.Fatalf("AcquireLock: %v", err)
		}
		pt, err := taskStore.Load(projectID)
		if err != nil {
			_ = lock.Release()
			t.Fatalf("Load task: %v", err)
		}
		if pt.ActiveReservations == nil {
			pt.ActiveReservations = make(map[string]*task.TurnReservation)
		}
		pt.ActiveReservations[staleRunID] = &task.TurnReservation{
			TurnID: "turn-stale", RunID: staleRunID, TurnIndex: 1, ReservedAt: time.Now(),
		}
		pt.ActiveReservations[unrelatedRunID] = &task.TurnReservation{
			TurnID: "turn-unrelated", RunID: unrelatedRunID, TurnIndex: 1, ReservedAt: time.Now(),
		}
		if err := taskStore.Save(pt); err != nil {
			_ = lock.Release()
			t.Fatalf("Save task: %v", err)
		}

		state, err := swarmStore.LoadSwarm(projectID)
		if err != nil {
			_ = lock.Release()
			t.Fatalf("LoadSwarm: %v", err)
		}
		state.Assignments = append(state.Assignments, AssignmentRecord{
			AssignmentID: "asgn-stale-old",
			WorkerID:     "worker-old",
			StepID:       "step-1",
			RunID:        staleRunID,
			Status:       AssignmentActive,
			StartedAt:    time.Now(),
		})
		if err := swarmStore.SaveSwarm(state); err != nil {
			_ = lock.Release()
			t.Fatalf("SaveSwarm: %v", err)
		}
		_ = lock.Release()

		if _, err := swarmStore.ReconcileAbandoned(ctx, projectID, 10*time.Second); err != nil {
			t.Fatalf("ReconcileAbandoned: %v", err)
		}

		pt, err = taskStore.Load(projectID)
		if err != nil {
			t.Fatalf("Load task after ReconcileAbandoned: %v", err)
		}
		if _, ok := pt.ActiveReservations[liveRunID]; !ok {
			t.Fatalf("live reservation %s was settled", liveRunID)
		}
		if _, ok := pt.ActiveReservations[staleRunID]; ok {
			t.Fatalf("stale superseded reservation %s was protected by stale assignment", staleRunID)
		}
		if _, ok := pt.ActiveReservations[unrelatedRunID]; ok {
			t.Fatalf("unrelated reservation %s was protected", unrelatedRunID)
		}
	})
}
