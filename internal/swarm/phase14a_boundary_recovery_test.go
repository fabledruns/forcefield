package swarm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"forcefield/internal/providers"
	"forcefield/internal/recovery"
	"forcefield/internal/runtime"
	"forcefield/internal/task"
)

func TestPhase14A_CrashRecovery_PersistenceBoundariesAndIdempotency(t *testing.T) {
	t.Run("Boundary_R0_BeforeTaskSave_ReconcileIdempotent", func(t *testing.T) {
		swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
		defer cleanup()
		ctx := context.Background()

		projectID := "proj-crash-r0"
		pt := task.NewTaskWithID(projectID, "Crash R0", "Crash before task save")
		pt.Steps = []task.PlanStep{
			{
				ID:            "step-1",
				Title:         "Step 1",
				Intent:        task.IntentImplementation,
				Status:        task.StepReady,
				AssignedAgent: "coding",
				Evidence: task.StepEvidence{
					VerificationCmd:  []string{"go", "test", "./..."},
					ExecutedCmd:      "go test ./...",
					ExecutedArgs:     []string{"go", "test", "./..."},
					VerificationExit: 0,
				},
				MaxRetries: 2,
			},
		}
		sw := NewSwarmState(projectID, 2)
		if err := swarmStore.CreateProject(ctx, pt, sw); err != nil {
			t.Fatalf("CreateProject: %v", err)
		}

		lease, _, _, err := swarmStore.ClaimStep(ctx, projectID, "step-1", "worker-r0", "coding")
		if err != nil {
			t.Fatalf("ClaimStep: %v", err)
		}
		// Simulate process kill before taskStore.Save in release: OS releases worker lock.
		if err := lease.Release(); err != nil {
			t.Fatalf("lease.Release: %v", err)
		}

		reclaimed1, err := swarmStore.ReconcileAbandoned(ctx, projectID, 10*time.Second)
		if err != nil {
			t.Fatalf("ReconcileAbandoned #1: %v", err)
		}
		if len(reclaimed1) != 1 || reclaimed1[0] != "step-1" {
			t.Fatalf("reclaimed #1 = %v, want [step-1]", reclaimed1)
		}

		// Idempotent second call must be a clean no-op.
		reclaimed2, err := swarmStore.ReconcileAbandoned(ctx, projectID, 10*time.Second)
		if err != nil {
			t.Fatalf("ReconcileAbandoned #2: %v", err)
		}
		if len(reclaimed2) != 0 {
			t.Fatalf("reclaimed #2 = %v, want empty (idempotent)", reclaimed2)
		}

		loadedTask, err := taskStore.Load(projectID)
		if err != nil {
			t.Fatalf("Load task: %v", err)
		}
		st := loadedTask.FindStep("step-1")
		if st.Status != task.StepReady || st.RetryCount != 1 {
			t.Errorf("step = (status=%v, retry=%d), want (StepReady, 1)", st.Status, st.RetryCount)
		}
		if st.Evidence.ExecutedCmd != "" || st.Evidence.VerificationExit != -1 {
			t.Errorf("expected cleared evidence after reclaim, got cmd=%q exit=%d", st.Evidence.ExecutedCmd, st.Evidence.VerificationExit)
		}
	})

	t.Run("Boundary_R1_SplitBrainBetweenTaskSaveAndSwarmSave_ReconcileAndRepair", func(t *testing.T) {
		cases := []struct {
			name             string
			stepStatus       task.StepStatus
			stepError        string
			projectTaskStat  task.TaskStatus
			projectSwarmStat SwarmStatus
			retryCount       int
			wantAsgnStatus   AssignmentStatus
			wantCause        TerminationCause
			wantWorkerStatus WorkerStatus
		}{
			{
				name:             "completed_preserved_without_requeue",
				stepStatus:       task.StepComplete,
				projectTaskStat:  task.TaskRunning,
				projectSwarmStat: SwarmRunning,
				retryCount:       1,
				wantAsgnStatus:   AssignmentCompleted,
				wantCause:        CauseCompleted,
				wantWorkerStatus: WorkerIdle,
			},
			{
				name:             "paused_preserved_without_consuming_extra_retry",
				stepStatus:       task.StepReady,
				projectTaskStat:  task.TaskPaused,
				projectSwarmStat: SwarmPaused,
				retryCount:       0,
				wantAsgnStatus:   AssignmentPaused,
				wantCause:        CauseOperatorPause,
				wantWorkerStatus: WorkerIdle,
			},
			{
				name:             "cancelled_preserved",
				stepStatus:       task.StepCancelled,
				stepError:        "cancelled by operator",
				projectTaskStat:  task.TaskCancelled,
				projectSwarmStat: SwarmCancelled,
				retryCount:       1,
				wantAsgnStatus:   AssignmentCancelled,
				wantCause:        CauseOperatorCancel,
				wantWorkerStatus: WorkerStopped,
			},
			{
				name:             "blocked_preserved",
				stepStatus:       task.StepBlocked,
				stepError:        "max retries exceeded",
				projectTaskStat:  task.TaskRunning,
				projectSwarmStat: SwarmRunning,
				retryCount:       2,
				wantAsgnStatus:   AssignmentFailed,
				wantCause:        CauseRuntimeError,
				wantWorkerStatus: WorkerIdle,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				for _, mode := range []string{"reconcile", "repair"} {
					t.Run(mode, func(t *testing.T) {
						swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
						defer cleanup()
						ctx := context.Background()

						projectID := fmt.Sprintf("proj-r1-%s-%s", tc.name, mode)
						pt := task.NewTaskWithID(projectID, "Split Brain R1", "Recover split brain")
						pt.Steps = []task.PlanStep{
							{
								ID:            "step-1",
								Title:         "Step 1",
								Intent:        task.IntentResearch,
								Status:        task.StepReady,
								AssignedAgent: "research",
								MaxRetries:    2,
							},
						}
						sw := NewSwarmState(projectID, 2)
						if err := swarmStore.CreateProject(ctx, pt, sw); err != nil {
							t.Fatalf("CreateProject: %v", err)
						}

						lease, _, _, err := swarmStore.ClaimStep(ctx, projectID, "step-1", "worker-r1", "research")
						if err != nil {
							t.Fatalf("ClaimStep: %v", err)
						}
						_ = swarmStore.Heartbeat(ctx, projectID, "worker-r1")
						_ = lease.Release() // Simulate worker/orchestrator crash after taskStore.Save(pt)

						// Seed R1 split-brain: task.json committed post-release step state while swarm.json still has AssignmentActive.
						loadedTask, err := taskStore.Load(projectID)
						if err != nil {
							t.Fatalf("Load task: %v", err)
						}
						loadedTask.Status = tc.projectTaskStat
						s1 := loadedTask.FindStep("step-1")
						s1.Status = tc.stepStatus
						s1.AssignedWorker = ""
						s1.WorkerInstanceID = ""
						s1.WorkerEpoch = 0
						s1.ActiveAssignmentID = ""
						s1.AssignedRun = ""
						s1.RetryCount = tc.retryCount
						s1.Error = tc.stepError
						if err := taskStore.Save(loadedTask); err != nil {
							t.Fatalf("Save split task: %v", err)
						}

						loadedSwarm, err := swarmStore.LoadSwarm(projectID)
						if err != nil {
							t.Fatalf("LoadSwarm: %v", err)
						}
						loadedSwarm.Status = tc.projectSwarmStat
						if err := swarmStore.SaveSwarm(loadedSwarm); err != nil {
							t.Fatalf("Save split swarm: %v", err)
						}

						if mode == "reconcile" {
							reclaimed, err := swarmStore.ReconcileAbandoned(ctx, projectID, 10*time.Second)
							if err != nil {
								t.Fatalf("ReconcileAbandoned: %v", err)
							}
							if len(reclaimed) != 0 {
								t.Errorf("expected 0 reclaimedSteps (task already released), got %v", reclaimed)
							}
							// Idempotent repeat
							reclaimed2, err := swarmStore.ReconcileAbandoned(ctx, projectID, 10*time.Second)
							if err != nil || len(reclaimed2) != 0 {
								t.Fatalf("ReconcileAbandoned repeat: (%v, %v)", reclaimed2, err)
							}
						} else {
							dryReport, err := swarmStore.RepairSwarm(ctx, projectID, true)
							if err != nil {
								t.Fatalf("RepairSwarm dry-run: %v", err)
							}
							if dryReport.Repaired || len(dryReport.Findings) == 0 {
								t.Fatalf("expected dry-run findings without mutation, got %+v", dryReport)
							}

							rep1, err := swarmStore.RepairSwarm(ctx, projectID, false)
							if err != nil {
								t.Fatalf("RepairSwarm live #1: %v", err)
							}
							if !rep1.Repaired {
								t.Fatalf("expected Repaired=true, got %+v", rep1)
							}

							rep2, err := swarmStore.RepairSwarm(ctx, projectID, false)
							if err != nil {
								t.Fatalf("RepairSwarm live #2: %v", err)
							}
							if rep2.Repaired || len(rep2.Findings) != 0 {
								t.Fatalf("expected second RepairSwarm to be idempotent no-op, got %+v", rep2)
							}
						}

						afterTask, err := taskStore.Load(projectID)
						if err != nil {
							t.Fatalf("Load afterTask: %v", err)
						}
						afterStep := afterTask.FindStep("step-1")
						if afterStep.Status != tc.stepStatus {
							t.Errorf("step status mutated: got %v, want %v", afterStep.Status, tc.stepStatus)
						}
						if afterStep.RetryCount != tc.retryCount {
							t.Errorf("step RetryCount mutated: got %d, want %d", afterStep.RetryCount, tc.retryCount)
						}

						afterSwarm, err := swarmStore.LoadSwarm(projectID)
						if err != nil {
							t.Fatalf("Load afterSwarm: %v", err)
						}
						if len(afterSwarm.Assignments) != 1 || afterSwarm.Assignments[0].Status != tc.wantAsgnStatus {
							t.Fatalf("assignment = %+v, want status %v", afterSwarm.Assignments, tc.wantAsgnStatus)
						}
						if afterSwarm.Assignments[0].Cause != tc.wantCause {
							t.Errorf("assignment cause = %v, want %v", afterSwarm.Assignments[0].Cause, tc.wantCause)
						}
						w := afterSwarm.Workers["worker-r1"]
						validWorkerStatus := w.Status == tc.wantWorkerStatus ||
							(tc.wantAsgnStatus == AssignmentPaused && w.Status == WorkerStopped) ||
							(tc.wantAsgnStatus == AssignmentFailed && w.Status == WorkerFailed)
						if !validWorkerStatus || w.Status == WorkerBusy || w.CurrentStepID != "" || w.CurrentAssignmentID != "" {
							t.Errorf("worker = %+v, want non-busy status=%v (or stopped/failed) with cleared step/assignment", w, tc.wantWorkerStatus)
						}

						hbPath := filepath.Join(taskStore.Dir(), fmt.Sprintf("%s.worker-r1.hb", projectID))
						if _, err := os.Stat(hbPath); !os.IsNotExist(err) {
							t.Errorf("expected stale heartbeat %s to be removed, stat err=%v", hbPath, err)
						}
					})
				}
			})
		}
	})

	t.Run("Boundary_R2_AfterBothSavesBeforeHeartbeatCleanup", func(t *testing.T) {
		swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
		defer cleanup()
		ctx := context.Background()

		projectID := "proj-crash-r2"
		pt := task.NewTaskWithID(projectID, "Crash R2", "Orphan hb after both saves")
		pt.Steps = []task.PlanStep{
			{ID: "step-1", Title: "Step 1", Intent: task.IntentResearch, Status: task.StepReady, AssignedAgent: "research", MaxRetries: 2},
		}
		sw := NewSwarmState(projectID, 2)
		if err := swarmStore.CreateProject(ctx, pt, sw); err != nil {
			t.Fatalf("CreateProject: %v", err)
		}

		lease, _, _, err := swarmStore.ClaimStep(ctx, projectID, "step-1", "worker-r2", "research")
		if err != nil {
			t.Fatalf("ClaimStep: %v", err)
		}
		if _, _, err := swarmStore.ReleaseStep(ctx, lease, task.StepComplete, ""); err != nil {
			t.Fatalf("ReleaseStep: %v", err)
		}

		// Simulate crash right after saves before .hb removal by leaving an .hb for now-idle worker-r2.
		hbPath := filepath.Join(taskStore.Dir(), fmt.Sprintf("%s.worker-r2.hb", projectID))
		if err := os.WriteFile(hbPath, []byte(time.Now().Format(time.RFC3339Nano)), 0o600); err != nil {
			t.Fatalf("WriteFile hb: %v", err)
		}

		reclaimed, err := swarmStore.ReconcileAbandoned(ctx, projectID, 10*time.Second)
		if err != nil || len(reclaimed) != 0 {
			t.Fatalf("ReconcileAbandoned = (%v, %v), want empty nil", reclaimed, err)
		}

		rep, err := swarmStore.RepairSwarm(ctx, projectID, false)
		if err != nil {
			t.Fatalf("RepairSwarm: %v", err)
		}
		if !rep.Repaired {
			t.Fatalf("expected RepairSwarm to clean stale .hb, got %+v", rep)
		}
		if _, err := os.Stat(hbPath); !os.IsNotExist(err) {
			t.Errorf("expected stale .hb removed, stat err=%v", err)
		}

		rep2, err := swarmStore.RepairSwarm(ctx, projectID, false)
		if err != nil {
			t.Fatalf("RepairSwarm #2: %v", err)
		}
		if rep2.Repaired || len(rep2.Findings) != 0 {
			t.Errorf("expected RepairSwarm #2 idempotent no-op, got %+v", rep2)
		}
	})
}

func TestPhase14A_RepeatedExternalPauseResumeAndTimeoutDistinction(t *testing.T) {
	t.Run("RepeatedExternalPauseResumeCycles_ConserveRetries", func(t *testing.T) {
		wsDir := filepath.Join(t.TempDir(), "workspace")
		if err := os.MkdirAll(wsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
		defer cleanup()

		const pauseCycles = 3
		var attemptCounter atomic.Int32
		var mu sync.Mutex
		var startedCh chan struct{}

		rf := func(agentType string) (*runtime.Runtime, error) {
			n := attemptCounter.Add(1)
			if n <= pauseCycles {
				mu.Lock()
				ch := startedCh
				mu.Unlock()
				return runtime.NewTestRuntime(&phase14ATeamBBlockingProvider{
					blockOnFirst: true,
					startedCh:    ch,
				}), nil
			}
			return runtime.NewTestRuntime(&mockScriptedProvider{
				events: []providers.StreamEvent{{Text: "completed after 3 pause/resume cycles"}},
			}), nil
		}

		cfg := DefaultConfig()
		cfg.MaxConcurrency = 1
		cfg.MaxRetriesPerStep = 1
		orch := NewOrchestrator(swarmStore, wsDir, rf, cfg)

		steps := []task.PlanStep{
			{
				ID:            "step-1",
				Title:         "Repeated Pause Step",
				Intent:        task.IntentResearch,
				Status:        task.StepReady,
				AssignedAgent: "research",
				MaxRetries:    1,
			},
		}
		pt, _, err := orch.CreateProject(context.Background(), "proj-repeat-pause", "Repeat Pause", "3 pause/resume cycles", steps)
		if err != nil {
			t.Fatalf("CreateProject: %v", err)
		}

		for cycle := 1; cycle <= pauseCycles; cycle++ {
			mu.Lock()
			startedCh = make(chan struct{})
			ch := startedCh
			mu.Unlock()

			type runRes struct {
				code int
				err  error
			}
			doneCh := make(chan runRes, 1)
			go func(c int) {
				var code int
				var runErr error
				if c == 1 {
					code, runErr = orch.Run(context.Background(), pt.ID)
				} else {
					code, runErr = orch.Resume(context.Background(), pt.ID)
				}
				doneCh <- runRes{code: code, err: runErr}
			}(cycle)

			waitForPhase14ATeamBSignal(t, ch, fmt.Sprintf("cycle %d start", cycle), 5*time.Second)
			if err := orch.Pause(context.Background(), pt.ID, fmt.Sprintf("pause cycle %d", cycle)); err != nil {
				t.Fatalf("cycle %d Pause: %v", cycle, err)
			}

			var res runRes
			select {
			case res = <-doneCh:
			case <-time.After(10 * time.Second):
				t.Fatalf("cycle %d timed out waiting for Pause exit", cycle)
			}
			if res.err != nil || res.code != recovery.ExitPaused {
				t.Fatalf("cycle %d exit = (code=%d, err=%v), want (ExitPaused=%d, nil)", cycle, res.code, res.err, recovery.ExitPaused)
			}

			loaded, err := taskStore.Load(pt.ID)
			if err != nil {
				t.Fatalf("cycle %d Load: %v", cycle, err)
			}
			st := loaded.FindStep("step-1")
			if st.RetryCount != 0 || st.Status != task.StepReady {
				t.Fatalf("cycle %d step = (status=%v, retry=%d), want (StepReady, 0)", cycle, st.Status, st.RetryCount)
			}
		}

		// Final resume completes without hitting MaxRetries or ErrRunClosed.
		finalCode, finalErr := orch.Resume(context.Background(), pt.ID)
		if finalErr != nil || finalCode != recovery.ExitOK {
			t.Fatalf("final Resume = (code=%d, err=%v), want (ExitOK=0, nil)", finalCode, finalErr)
		}
		finalTask, err := taskStore.Load(pt.ID)
		if err != nil {
			t.Fatalf("Load finalTask: %v", err)
		}
		if finalTask.Status != task.TaskComplete || finalTask.FindStep("step-1").Status != task.StepComplete {
			t.Fatalf("expected complete after resume, got task=%v step=%v", finalTask.Status, finalTask.FindStep("step-1").Status)
		}
	})

	t.Run("TimeoutCauseDistinguishableFromPauseCancelAndFailure", func(t *testing.T) {
		wsDir := filepath.Join(t.TempDir(), "workspace")
		if err := os.MkdirAll(wsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
		defer cleanup()

		startedCh := make(chan struct{})
		rf := func(agentType string) (*runtime.Runtime, error) {
			return runtime.NewTestRuntime(&phase14ATeamBBlockingProvider{
				blockOnFirst: true,
				startedCh:    startedCh,
			}), nil
		}

		cfg := DefaultConfig()
		cfg.MaxConcurrency = 1
		cfg.MaxRetriesPerStep = 1
		orch := NewOrchestrator(swarmStore, wsDir, rf, cfg)

		steps := []task.PlanStep{
			{ID: "step-timeout", Title: "Timeout Step", Intent: task.IntentResearch, Status: task.StepReady, AssignedAgent: "research", MaxRetries: 1},
		}
		pt, _, err := orch.CreateProject(context.Background(), "proj-timeout-cause", "Timeout Cause", "DeadlineExceeded cause", steps)
		if err != nil {
			t.Fatalf("CreateProject: %v", err)
		}

		// Use a manually triggerable deadline context so the test never flakes
		// before the worker claims the step on slow CI runners.
		expireCh := make(chan struct{})
		var expireOnce sync.Once
		expire := func() { expireOnce.Do(func() { close(expireCh) }) }
		ctx := &manualDeadlineCtx{Context: context.Background(), done: expireCh}
		defer expire()

		type runResult struct {
			code int
			err  error
		}
		resCh := make(chan runResult, 1)
		go func() {
			c, e := orch.Run(ctx, pt.ID)
			resCh <- runResult{code: c, err: e}
		}()

		// Wait deterministically until the worker has claimed the step and entered
		// the blocking provider call before simulating a deadline timeout.
		select {
		case <-startedCh:
		case r := <-resCh:
			t.Fatalf("orch.Run exited before worker started: code=%d err=%v", r.code, r.err)
		case <-time.After(10 * time.Second):
			expire()
			t.Fatal("timed out waiting for worker to enter blocking provider")
		}
		expire()

		rr := <-resCh
		code, runErr := rr.code, rr.err
		if !errors.Is(runErr, context.DeadlineExceeded) {
			t.Fatalf("expected DeadlineExceeded error, got code=%d err=%v", code, runErr)
		}
		if code == recovery.ExitPaused {
			t.Fatalf("timeout must not return ExitPaused")
		}

		loadedSwarm, err := swarmStore.LoadSwarm(pt.ID)
		if err != nil {
			t.Fatalf("LoadSwarm: %v", err)
		}
		if len(loadedSwarm.Assignments) != 1 {
			t.Fatalf("expected 1 assignment, got %d", len(loadedSwarm.Assignments))
		}
		asgn := loadedSwarm.Assignments[0]
		if asgn.Status != AssignmentFailed || asgn.Cause != CauseTimeout {
			t.Errorf("assignment = (status=%v, cause=%v), want (AssignmentFailed, CauseTimeout)", asgn.Status, asgn.Cause)
		}

		loadedTask, err := taskStore.Load(pt.ID)
		if err != nil {
			t.Fatalf("Load task: %v", err)
		}
		st := loadedTask.FindStep("step-timeout")
		if st.RetryCount != 1 || st.Status != task.StepBlocked {
			t.Errorf("step = (status=%v, retry=%d), want (StepBlocked, 1)", st.Status, st.RetryCount)
		}
	})
}

func TestPhase14A_EpochFencingAndDelayedAttempt1IntegrationRejection(t *testing.T) {
	swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
	defer cleanup()
	ctx := context.Background()

	projectID := "proj-epoch-integ-fence"
	pt := task.NewTaskWithID(projectID, "Epoch & Integration Fence", "Verify epoch fencing and assignment-bound integration checks")
	pt.Steps = []task.PlanStep{
		{
			ID:            "step-verify",
			Title:         "Verify Step",
			Intent:        task.IntentVerification,
			Status:        task.StepReady,
			AssignedAgent: "devops",
			Evidence: task.StepEvidence{
				VerificationCmd: []string{"go", "test", "./..."},
			},
			MaxRetries: 3,
		},
	}
	sw := NewSwarmState(projectID, 2)
	if err := swarmStore.CreateProject(ctx, pt, sw); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	// Attempt 1 claims -> gets Epoch 1 & AssignmentID 1
	c1, err := swarmStore.ClaimStepsBatch(ctx, projectID, []StepClaimRequest{
		{StepID: "step-verify", WorkerID: "worker-devops", AgentType: "devops"},
	})
	if err != nil || c1.ClaimedCount != 1 {
		t.Fatalf("Claim 1 failed: (%+v, %v)", c1, err)
	}
	res1 := c1.Results[0]
	if res1.WorkerEpoch != 1 {
		t.Fatalf("Attempt 1 epoch = %d, want 1", res1.WorkerEpoch)
	}

	// Fail Attempt 1
	if _, err := swarmStore.ReleaseStepsBatch(ctx, projectID, []StepReleaseRequest{
		{
			Lease:            res1.Lease,
			AssignmentID:     res1.AssignmentID,
			WorkerInstanceID: res1.WorkerInstanceID,
			WorkerEpoch:      res1.WorkerEpoch,
			StepOutcome:      StepOutcomeFailed,
			Cause:            CauseVerificationFailed,
			Outcome:          task.StepFailed,
			ErrReason:        "attempt 1 failed",
		},
	}); err != nil {
		t.Fatalf("Release 1 failed: %v", err)
	}

	// Attempt 2 claims -> gets Epoch 2 & AssignmentID 2
	c2, err := swarmStore.ClaimStepsBatch(ctx, projectID, []StepClaimRequest{
		{StepID: "step-verify", WorkerID: "worker-devops", AgentType: "devops"},
	})
	if err != nil || c2.ClaimedCount != 1 {
		t.Fatalf("Claim 2 failed: (%+v, %v)", c2, err)
	}
	res2 := c2.Results[0]
	defer func() {
		if res2.Lease != nil && res2.Lease.IsValid() {
			_ = res2.Lease.Release()
		}
	}()
	if res2.WorkerEpoch <= res1.WorkerEpoch || res2.AssignmentID == res1.AssignmentID {
		t.Fatalf("Attempt 2 identity did not advance: epoch=%d (prev %d), asgn=%q (prev %q)",
			res2.WorkerEpoch, res1.WorkerEpoch, res2.AssignmentID, res1.AssignmentID)
	}

	// 1. Stale WorkerEpoch on release MUST be rejected.
	staleEpochSummary, err := swarmStore.ReleaseStepsBatch(ctx, projectID, []StepReleaseRequest{
		{
			Lease:            res2.Lease,
			AssignmentID:     res2.AssignmentID,
			WorkerInstanceID: res2.WorkerInstanceID,
			WorkerEpoch:      res1.WorkerEpoch, // stale epoch 1!
			StepOutcome:      StepOutcomeCompleted,
			Cause:            CauseCompleted,
			Outcome:          task.StepComplete,
		},
	})
	if err != nil {
		t.Fatalf("ReleaseStepsBatch stale epoch returned top-level error: %v", err)
	}
	if staleEpochSummary.ReleasedCount != 0 || staleEpochSummary.SkippedCount != 1 || staleEpochSummary.Results[0].Err == nil {
		t.Fatalf("expected stale epoch request to be rejected, got %+v", staleEpochSummary)
	}
	if !res2.Lease.IsValid() {
		t.Fatalf("skipped stale-epoch release must leave valid lease untouched")
	}

	// 2. Delayed Attempt 1 integration check stamped with Attempt 1 AssignmentID (even with current timestamp!)
	// must NOT authorize Attempt 2 completion.
	err = swarmStore.RecordIntegration(ctx, projectID, IntegrationCheckRecord{
		StepID:           "step-verify",
		AssignmentID:     res1.AssignmentID,
		WorkerInstanceID: res1.WorkerInstanceID,
		WorkerEpoch:      res1.WorkerEpoch,
		Command:          []string{"go", "test", "./..."},
		ExitCode:         0,
		Passed:           true,
		VerifiedAt:       time.Now(),
	})
	if err != nil {
		t.Fatalf("RecordIntegration: %v", err)
	}

	rel2, err := swarmStore.ReleaseStepsBatch(ctx, projectID, []StepReleaseRequest{
		{
			Lease:            res2.Lease,
			AssignmentID:     res2.AssignmentID,
			WorkerInstanceID: res2.WorkerInstanceID,
			WorkerEpoch:      res2.WorkerEpoch,
			StepOutcome:      StepOutcomeCompleted,
			Cause:            CauseCompleted,
			Outcome:          task.StepComplete,
		},
	})
	if err != nil {
		t.Fatalf("Release 2 failed: %v", err)
	}
	if rel2.Results[0].Outcome != task.StepFailed || rel2.Results[0].Cause != CauseVerificationFailed {
		t.Fatalf("expected Attempt 2 downgraded to (StepFailed, CauseVerificationFailed), got (%v, %v)",
			rel2.Results[0].Outcome, rel2.Results[0].Cause)
	}

	loaded, err := taskStore.Load(projectID)
	if err != nil {
		t.Fatalf("Load task: %v", err)
	}
	if loaded.FindStep("step-verify").Status != task.StepReady {
		t.Errorf("expected step-verify StepReady for retry, got %v", loaded.FindStep("step-verify").Status)
	}
}

func TestPhase14A_ShutdownDrainReleaseErrorNotDiscarded(t *testing.T) {
	wsDir := filepath.Join(t.TempDir(), "workspace")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
	defer cleanup()

	startedCh := make(chan struct{})
	rf := func(agentType string) (*runtime.Runtime, error) {
		return runtime.NewTestRuntime(&phase14ATeamBBlockingProvider{
			blockOnFirst: true,
			startedCh:    startedCh,
		}), nil
	}

	cfg := DefaultConfig()
	cfg.MaxConcurrency = 1
	orch := NewOrchestrator(swarmStore, wsDir, rf, cfg)

	steps := []task.PlanStep{
		{ID: "step-1", Title: "Step 1", Intent: task.IntentResearch, Status: task.StepReady, AssignedAgent: "research", MaxRetries: 2},
	}
	pt, _, err := orch.CreateProject(context.Background(), "proj-shutdown-drain-err", "Shutdown Drain Err", "Surface shutdown drain errors", steps)
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)

	type runRes struct {
		code int
		err  error
	}
	doneCh := make(chan runRes, 1)
	go func() {
		code, runErr := orch.Run(ctx, pt.ID)
		doneCh <- runRes{code: code, err: runErr}
	}()

	waitForPhase14ATeamBSignal(t, startedCh, "worker start", 5*time.Second)

	// Inject a deterministic task-save failure before triggering pause so the
	// shutdown drain's ReleaseStepsBatch fails. This does not depend on file
	// permission or rename semantics.
	taskStore.SetSaveFailureForTest(errors.New("injected task save failure"))
	t.Cleanup(func() { taskStore.SetSaveFailureForTest(nil) })

	cancel(task.ErrPauseRequested)

	var res runRes
	select {
	case res = <-doneCh:
	case <-time.After(10 * time.Second):
		t.Fatal("orch.Run timed out during shutdown drain")
	}

	if res.err == nil || res.code != recovery.ExitNeedsHuman {
		t.Fatalf("expected shutdown drain failure to return (ExitNeedsHuman=%d, non-nil err), got (code=%d, err=%v)",
			recovery.ExitNeedsHuman, res.code, res.err)
	}

	// Local lease FD must have been released on Run teardown so recovery is unblocked.
	probe, err := taskStore.TryAcquireWorkerLease(pt.ID, "step-1", "probe-after-shutdown")
	if err != nil {
		t.Fatalf("expected worker lease released on Run exit after drain failure, got: %v", err)
	}
	_ = probe.Release()
}

type manualDeadlineCtx struct {
	context.Context
	done chan struct{}
}

func (c *manualDeadlineCtx) Deadline() (time.Time, bool) {
	select {
	case <-c.done:
		return time.Now(), true
	default:
		return time.Time{}, false
	}
}

func (c *manualDeadlineCtx) Done() <-chan struct{} {
	return c.done
}

func (c *manualDeadlineCtx) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}
