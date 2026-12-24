package swarm

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"forcefield/internal/task"
)

func TestPhase15A_RepairAbandonedActiveAssignmentAndRunningStep(t *testing.T) {
	t.Run("Abandoned_AssignmentActive_And_StepRunning_ReclaimedByRepairSwarm", func(t *testing.T) {
		ctx := context.Background()
		swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
		defer cleanup()

		projectID := "proj-15a-abandoned-active"
		pt := task.NewTaskWithID(projectID, "15A Abandoned Active", "Verify RepairSwarm reclaims abandoned active assignment")
		pt.Steps = []task.PlanStep{
			{ID: "step-1", Title: "Step 1", Intent: task.IntentResearch, Status: task.StepReady, AssignedAgent: "research", MaxRetries: 2},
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
		if _, err := taskStore.StartWorkerRun(ctx, lease, "sess-15a", "step-1"); err != nil {
			t.Fatalf("StartWorkerRun: %v", err)
		}
		if _, err := taskStore.ReserveNextTurnIteration(ctx, lease); err != nil {
			t.Fatalf("ReserveNextTurnIteration: %v", err)
		}
		if err := lease.Release(); err != nil {
			t.Fatalf("lease.Release: %v", err)
		}

		report, err := swarmStore.RepairSwarm(ctx, projectID, false)
		if err != nil {
			t.Fatalf("RepairSwarm: %v", err)
		}

		foundAbandoned := false
		for _, f := range report.Findings {
			if f.Code == "ABANDONED_ACTIVE_ASSIGNMENT" && f.Fixed {
				foundAbandoned = true
				break
			}
		}
		if !foundAbandoned {
			t.Fatalf("RepairSwarm findings = %+v, want fixed ABANDONED_ACTIVE_ASSIGNMENT", report.Findings)
		}

		loadedTask, err := taskStore.Load(projectID)
		if err != nil {
			t.Fatalf("Load task: %v", err)
		}
		step := loadedTask.FindStep("step-1")
		if step.Status != task.StepReady {
			t.Fatalf("step-1 status = %s, want ready", step.Status)
		}
		if step.AssignedRun != "" || step.ActiveAssignmentID != "" || step.AssignedWorker != "" {
			t.Fatalf("step-1 assignment fields not cleared: %+v", step)
		}
		if len(loadedTask.ActiveReservations) != 0 {
			t.Fatalf("ActiveReservations = %+v, want empty", loadedTask.ActiveReservations)
		}
		if !loadedTask.Usage.UnknownTokens || loadedTask.Usage.UnmeteredIterations != 1 {
			t.Fatalf("Usage = (UnknownTokens=%v, UnmeteredIterations=%d), want (true, 1)",
				loadedTask.Usage.UnknownTokens, loadedTask.Usage.UnmeteredIterations)
		}

		loadedSwarm, err := swarmStore.LoadSwarm(projectID)
		if err != nil {
			t.Fatalf("LoadSwarm: %v", err)
		}
		if len(loadedSwarm.Assignments) != 1 || loadedSwarm.Assignments[0].Status != AssignmentAbandoned {
			t.Fatalf("Assignments = %+v, want single AssignmentAbandoned", loadedSwarm.Assignments)
		}

		// Idempotent on second RepairSwarm call and subsequent ReconcileAbandoned.
		if _, err := swarmStore.RepairSwarm(ctx, projectID, false); err != nil {
			t.Fatalf("RepairSwarm #2: %v", err)
		}
		if _, err := swarmStore.ReconcileAbandoned(ctx, projectID, 10*time.Second); err != nil {
			t.Fatalf("ReconcileAbandoned: %v", err)
		}
		loadedTask, _ = taskStore.Load(projectID)
		if loadedTask.Usage.UnmeteredIterations != 1 {
			t.Fatalf("UnmeteredIterations = %d after repeat recovery, want 1", loadedTask.Usage.UnmeteredIterations)
		}
		_ = runID
	})

	t.Run("Live_AssignmentActive_And_StepRunning_ProtectedByRepairSwarm", func(t *testing.T) {
		ctx := context.Background()
		swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
		defer cleanup()

		projectID := "proj-15a-live-active"
		pt := task.NewTaskWithID(projectID, "15A Live Active", "Verify live worker is untouched")
		pt.Steps = []task.PlanStep{
			{ID: "step-1", Title: "Step 1", Intent: task.IntentResearch, Status: task.StepReady, AssignedAgent: "research", MaxRetries: 2},
		}
		sw := NewSwarmState(projectID, 2)
		if err := swarmStore.CreateProject(ctx, pt, sw); err != nil {
			t.Fatalf("CreateProject: %v", err)
		}

		lease, _, _, err := swarmStore.ClaimStep(ctx, projectID, "step-1", "worker-1", "research")
		if err != nil {
			t.Fatalf("ClaimStep: %v", err)
		}
		defer func() { _ = lease.Release() }()

		runID := lease.RunID()
		if _, err := taskStore.StartWorkerRun(ctx, lease, "sess-15a-live", "step-1"); err != nil {
			t.Fatalf("StartWorkerRun: %v", err)
		}
		if _, err := taskStore.ReserveNextTurnIteration(ctx, lease); err != nil {
			t.Fatalf("ReserveNextTurnIteration: %v", err)
		}

		if _, err := swarmStore.RepairSwarm(ctx, projectID, false); err != nil {
			t.Fatalf("RepairSwarm: %v", err)
		}

		loadedTask, err := taskStore.Load(projectID)
		if err != nil {
			t.Fatalf("Load task: %v", err)
		}
		if loadedTask.FindStep("step-1").Status != task.StepRunning {
			t.Fatalf("step-1 status = %s, want running", loadedTask.FindStep("step-1").Status)
		}
		if _, ok := loadedTask.ActiveReservations[runID]; !ok {
			t.Fatalf("ActiveReservations[%s] lost while live lease held", runID)
		}
	})
}

func TestPhase15A_DuplicateActiveAssignmentsProbeAndDiagRunID(t *testing.T) {
	t.Run("DiagRunIDPreservedAndMatchesLiveAssignment", func(t *testing.T) {
		ctx := context.Background()
		swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
		defer cleanup()

		projectID := "proj-15a-dup-runid"
		pt := task.NewTaskWithID(projectID, "15A Dup RunID", "Verify diag.RunID identifies live assignment")
		pt.Steps = []task.PlanStep{
			{ID: "step-1", Title: "Step 1", Intent: task.IntentResearch, Status: task.StepReady, AssignedAgent: "research", MaxRetries: 2},
		}
		sw := NewSwarmState(projectID, 2)
		if err := swarmStore.CreateProject(ctx, pt, sw); err != nil {
			t.Fatalf("CreateProject: %v", err)
		}

		// Acquire worker lease directly with RunID set and no AssignmentID/WorkerID match
		// on the stale duplicate so diag.RunID is the discriminating field.
		liveRunID := "wrun-live-diag-15a"
		lease, err := taskStore.AcquireWorkerLease(ctx, projectID, "step-1", "worker-diag-x", task.LockOptions{
			Timeout: 0,
			RunID:   liveRunID,
		})
		if err != nil {
			t.Fatalf("AcquireWorkerLease: %v", err)
		}
		defer func() { _ = lease.Release() }()

		// Probe should report workerLeaseHeld with Diagnostic.RunID == liveRunID.
		leaseState, diag, probeErr := swarmStore.probeWorkerLeaseWithDiag(projectID, "step-1", "probe-test")
		if probeErr != nil || leaseState != workerLeaseHeld {
			t.Fatalf("probeWorkerLeaseWithDiag = (%v, %v), want (workerLeaseHeld, nil)", leaseState, probeErr)
		}
		if diag.RunID != liveRunID {
			t.Fatalf("diag.RunID = %q, want %q", diag.RunID, liveRunID)
		}

		// Inject two active assignments for step-1: an older/stale one with WorkerBusy
		// and a newer live one matching ONLY RunID == liveRunID.
		lock, err := taskStore.AcquireLock(ctx, projectID, task.LockOptions{Timeout: 5 * time.Second})
		if err != nil {
			t.Fatalf("AcquireLock: %v", err)
		}
		state, err := swarmStore.LoadSwarm(projectID)
		if err != nil {
			_ = lock.Release()
			t.Fatalf("LoadSwarm: %v", err)
		}
		state.Workers["worker-stale"] = WorkerRecord{
			WorkerID:      "worker-stale",
			Status:        WorkerBusy,
			CurrentStepID: "step-1",
			LastHeartbeat: time.Now(),
		}
		state.Workers["worker-other-name"] = WorkerRecord{
			WorkerID:      "worker-other-name",
			Status:        WorkerBusy,
			CurrentStepID: "step-1",
			LastHeartbeat: time.Now().Add(-time.Minute),
		}
		state.Assignments = []AssignmentRecord{
			{
				AssignmentID: "asgn-stale",
				WorkerID:     "worker-stale",
				StepID:       "step-1",
				RunID:        "wrun-stale",
				Status:       AssignmentActive,
				StartedAt:    time.Now(),
			},
			{
				AssignmentID: "asgn-live-by-runid",
				WorkerID:     "worker-other-name",
				StepID:       "step-1",
				RunID:        liveRunID,
				Status:       AssignmentActive,
				StartedAt:    time.Now().Add(-time.Minute),
			},
		}
		if err := swarmStore.SaveSwarm(state); err != nil {
			_ = lock.Release()
			t.Fatalf("SaveSwarm: %v", err)
		}
		_ = lock.Release()

		if _, err := swarmStore.RepairSwarm(ctx, projectID, false); err != nil {
			t.Fatalf("RepairSwarm: %v", err)
		}

		loadedSwarm, err := swarmStore.LoadSwarm(projectID)
		if err != nil {
			t.Fatalf("LoadSwarm: %v", err)
		}
		for _, a := range loadedSwarm.Assignments {
			if a.AssignmentID == "asgn-live-by-runid" && a.Status != AssignmentActive {
				t.Fatalf("live assignment matching diag.RunID was abandoned: %+v", a)
			}
			if a.AssignmentID == "asgn-stale" && a.Status != AssignmentAbandoned {
				t.Fatalf("stale duplicate assignment was not abandoned: %+v", a)
			}
		}
	})

	t.Run("AmbiguousProbePreservesDuplicateAssignmentsAndReportsError", func(t *testing.T) {
		ctx := context.Background()
		swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
		defer cleanup()

		projectID := "proj-15a-dup-ambig"
		pt := task.NewTaskWithID(projectID, "15A Dup Ambig", "Verify ambiguous probe fails safely")
		pt.Steps = []task.PlanStep{
			{ID: "step-1", Title: "Step 1", Intent: task.IntentResearch, Status: task.StepReady, AssignedAgent: "research", MaxRetries: 2},
		}
		sw := NewSwarmState(projectID, 2)
		if err := swarmStore.CreateProject(ctx, pt, sw); err != nil {
			t.Fatalf("CreateProject: %v", err)
		}

		lock, err := taskStore.AcquireLock(ctx, projectID, task.LockOptions{Timeout: 5 * time.Second})
		if err != nil {
			t.Fatalf("AcquireLock: %v", err)
		}
		state, _ := swarmStore.LoadSwarm(projectID)
		state.Workers["w-1"] = WorkerRecord{WorkerID: "w-1", Status: WorkerBusy, CurrentStepID: "step-1"}
		state.Workers["w-2"] = WorkerRecord{WorkerID: "w-2", Status: WorkerBusy, CurrentStepID: "step-1"}
		state.Assignments = []AssignmentRecord{
			{AssignmentID: "asgn-1", WorkerID: "w-1", StepID: "step-1", RunID: "r-1", Status: AssignmentActive, StartedAt: time.Now()},
			{AssignmentID: "asgn-2", WorkerID: "w-2", StepID: "step-1", RunID: "r-2", Status: AssignmentActive, StartedAt: time.Now()},
		}
		_ = swarmStore.SaveSwarm(state)
		_ = lock.Release()

		lockPath, err := taskStore.WorkerLockPath(projectID, "step-1")
		if err != nil {
			t.Fatalf("WorkerLockPath: %v", err)
		}
		if err := os.MkdirAll(lockPath, 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		defer func() { _ = os.RemoveAll(lockPath) }()

		report, err := swarmStore.RepairSwarm(ctx, projectID, false)
		if err != nil {
			t.Fatalf("RepairSwarm: %v", err)
		}
		sawProbeErr := false
		for _, f := range report.Findings {
			if f.Code == "WORKER_LEASE_PROBE_ERROR" && strings.Contains(f.Description, "step-1") {
				sawProbeErr = true
				break
			}
		}
		if !sawProbeErr {
			t.Fatalf("expected WORKER_LEASE_PROBE_ERROR finding, got %+v", report.Findings)
		}

		loadedSwarm, _ := swarmStore.LoadSwarm(projectID)
		for _, a := range loadedSwarm.Assignments {
			if a.Status != AssignmentActive {
				t.Fatalf("assignment %s modified despite ambiguous lease probe: %+v", a.AssignmentID, a)
			}
		}
	})
}

func TestPhase15A_IsSupersededAssignmentHardened(t *testing.T) {
	pt := task.NewTaskWithID("proj-15a-superseded", "15A Superseded", "Check assignment fencing")
	pt.Steps = []task.PlanStep{
		{
			ID:                 "step-running",
			Status:             task.StepRunning,
			AssignedWorker:     "worker-live",
			WorkerInstanceID:   "winst-live",
			WorkerEpoch:        5,
			ActiveAssignmentID: "asgn-live",
			AssignedRun:        "wrun-live",
		},
		{
			ID:     "step-complete",
			Status: task.StepComplete,
		},
	}

	cases := []struct {
		name string
		asgn AssignmentRecord
		want bool
	}{
		{
			name: "exact_live_match",
			asgn: AssignmentRecord{
				AssignmentID:     "asgn-live",
				WorkerID:         "worker-live",
				WorkerInstanceID: "winst-live",
				WorkerEpoch:      5,
				StepID:           "step-running",
				RunID:            "wrun-live",
			},
			want: false,
		},
		{
			name: "missing_step",
			asgn: AssignmentRecord{AssignmentID: "a1", StepID: "step-missing", RunID: "r1"},
			want: true,
		},
		{
			name: "non_running_step",
			asgn: AssignmentRecord{AssignmentID: "a2", StepID: "step-complete", RunID: "r2"},
			want: true,
		},
		{
			name: "worker_id_mismatch",
			asgn: AssignmentRecord{AssignmentID: "asgn-live", WorkerID: "worker-stale", StepID: "step-running", RunID: "wrun-live"},
			want: true,
		},
		{
			name: "worker_instance_mismatch",
			asgn: AssignmentRecord{AssignmentID: "asgn-live", WorkerID: "worker-live", WorkerInstanceID: "winst-old", StepID: "step-running", RunID: "wrun-live"},
			want: true,
		},
		{
			name: "older_epoch",
			asgn: AssignmentRecord{AssignmentID: "asgn-live", WorkerID: "worker-live", WorkerInstanceID: "winst-live", WorkerEpoch: 4, StepID: "step-running", RunID: "wrun-live"},
			want: true,
		},
		{
			name: "run_id_mismatch",
			asgn: AssignmentRecord{AssignmentID: "asgn-live", WorkerID: "worker-live", WorkerInstanceID: "winst-live", WorkerEpoch: 5, StepID: "step-running", RunID: "wrun-old"},
			want: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isSupersededAssignment(tc.asgn, pt); got != tc.want {
				t.Fatalf("isSupersededAssignment(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

func TestPhase15A_UnpersistedAssignedRunFallback(t *testing.T) {
	for _, holdLease := range []bool{true, false} {
		name := "live_worker_protected"
		if !holdLease {
			name = "abandoned_worker_settled"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			taskStore, swarmStore, projectID, runID, lease := setupPhase14EStrandedWorker(t, holdLease)
			defer func() {
				if lease != nil {
					_ = lease.Release()
				}
			}()

			// Clear step.AssignedRun to simulate partial persistence where TaskRunRecord
			// and ActiveReservations[runID] exist but step.AssignedRun was not persisted.
			lock, err := taskStore.AcquireLock(ctx, projectID, task.LockOptions{Timeout: 5 * time.Second})
			if err != nil {
				t.Fatalf("AcquireLock: %v", err)
			}
			pt, err := taskStore.Load(projectID)
			if err != nil {
				_ = lock.Release()
				t.Fatalf("Load: %v", err)
			}
			pt.FindStep("step-1").AssignedRun = ""
			if err := taskStore.Save(pt); err != nil {
				_ = lock.Release()
				t.Fatalf("Save: %v", err)
			}
			_ = lock.Release()

			if _, err := swarmStore.ReconcileAbandoned(ctx, projectID, 10*time.Second); err != nil {
				t.Fatalf("ReconcileAbandoned: %v", err)
			}
			if _, err := swarmStore.RepairSwarm(ctx, projectID, false); err != nil {
				t.Fatalf("RepairSwarm: %v", err)
			}

			loaded, err := taskStore.Load(projectID)
			if err != nil {
				t.Fatalf("Load after recovery: %v", err)
			}
			if holdLease {
				if _, ok := loaded.ActiveReservations[runID]; !ok {
					t.Fatalf("ActiveReservations[%s] lost despite live lease and open TaskRunRecord", runID)
				}
				if loaded.Usage.UnknownTokens || loaded.Usage.UnmeteredIterations != 0 {
					t.Fatalf("live worker accounting mutated: UnknownTokens=%v UnmeteredIterations=%d",
						loaded.Usage.UnknownTokens, loaded.Usage.UnmeteredIterations)
				}
			} else {
				if len(loaded.ActiveReservations) != 0 {
					t.Fatalf("abandoned reservation %+v not settled", loaded.ActiveReservations)
				}
				if !loaded.Usage.UnknownTokens || loaded.Usage.UnmeteredIterations != 1 {
					t.Fatalf("abandoned accounting = (UnknownTokens=%v, UnmeteredIterations=%d), want (true, 1)",
						loaded.Usage.UnknownTokens, loaded.Usage.UnmeteredIterations)
				}
			}
		})
	}
}
