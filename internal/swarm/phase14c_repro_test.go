package swarm

import (
	"context"
	"errors"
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

func TestPhase14C_D1_AbandonedTurnReservationAndOpenRunRecovery(t *testing.T) {
	t.Run("CrashPoints_1_to_6_ReservationAndRunRecovery", func(t *testing.T) {
		scenarios := []struct {
			name               string
			reserveTurn        bool
			reconcileUsage     bool
			finishRun          bool
			wantUnknownTokens  bool
			wantUnmeteredCount int
			wantTokens         int64
		}{
			{
				name:               "1_crash_before_turn_reservation",
				reserveTurn:        false,
				wantUnknownTokens:  false,
				wantUnmeteredCount: 0,
			},
			{
				name:               "2_crash_after_reservation_before_provider",
				reserveTurn:        true,
				wantUnknownTokens:  true,
				wantUnmeteredCount: 1,
			},
			{
				name:               "3_crash_during_provider_execution",
				reserveTurn:        true,
				wantUnknownTokens:  true,
				wantUnmeteredCount: 1,
			},
			{
				name:               "4_crash_after_provider_before_reconcile",
				reserveTurn:        true,
				wantUnknownTokens:  true,
				wantUnmeteredCount: 1,
			},
			{
				name:               "5_crash_after_reconcile_before_finish_run",
				reserveTurn:        true,
				reconcileUsage:     true,
				wantUnknownTokens:  false,
				wantUnmeteredCount: 0,
				wantTokens:         150,
			},
		}

		for _, sc := range scenarios {
			t.Run(sc.name, func(t *testing.T) {
				swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
				defer cleanup()
				ctx := context.Background()

				projectID := "proj-d1-" + sc.name
				pt := task.NewTaskWithID(projectID, "D1 Crash Recovery", "Verify turn reservation and run settlement")
				pt.Budget.MaxTokens = 1000
				pt.Steps = []task.PlanStep{
					{ID: "step-1", Title: "Step 1", Intent: task.IntentResearch, Status: task.StepReady, AssignedAgent: "research", MaxRetries: 3},
				}
				sw := NewSwarmState(projectID, 2)
				if err := swarmStore.CreateProject(ctx, pt, sw); err != nil {
					t.Fatalf("CreateProject: %v", err)
				}

				lease1, _, _, err := swarmStore.ClaimStep(ctx, projectID, "step-1", "worker-1", "research")
				if err != nil {
					t.Fatalf("ClaimStep: %v", err)
				}
				run1ID := lease1.RunID()

				if _, err := taskStore.StartWorkerRun(ctx, lease1, "", "step-1"); err != nil {
					t.Fatalf("StartWorkerRun: %v", err)
				}

				if sc.reserveTurn {
					res, err := taskStore.ReserveNextTurnIteration(ctx, lease1)
					if err != nil || res.Status != task.ReservationCreated {
						t.Fatalf("ReserveNextTurnIteration: (%+v, %v)", res, err)
					}
				}
				if sc.reconcileUsage {
					if _, err := taskStore.ReconcileTurnUsage(ctx, lease1, 1, 100, 50, 10*time.Millisecond, false); err != nil {
						t.Fatalf("ReconcileTurnUsage: %v", err)
					}
				}

				// Simulate worker crash: OS releases worker lock without FinishRun.
				if err := lease1.Release(); err != nil {
					t.Fatalf("lease1.Release: %v", err)
				}

				reclaimed, err := swarmStore.ReconcileAbandoned(ctx, projectID, 10*time.Second)
				if err != nil {
					t.Fatalf("ReconcileAbandoned #1: %v", err)
				}
				if len(reclaimed) != 1 || reclaimed[0] != "step-1" {
					t.Fatalf("reclaimed = %v, want [step-1]", reclaimed)
				}

				// Idempotent repeat must be a no-op and never double-count unmetered iterations.
				reclaimed2, err := swarmStore.ReconcileAbandoned(ctx, projectID, 10*time.Second)
				if err != nil || len(reclaimed2) != 0 {
					t.Fatalf("ReconcileAbandoned #2 = (%v, %v), want empty nil", reclaimed2, err)
				}

				loadedTask, err := taskStore.Load(projectID)
				if err != nil {
					t.Fatalf("Load task: %v", err)
				}
				if len(loadedTask.ActiveReservations) != 0 {
					t.Errorf("ActiveReservations leaked after ReconcileAbandoned: %+v", loadedTask.ActiveReservations)
				}
				if loadedTask.Usage.UnknownTokens != sc.wantUnknownTokens {
					t.Errorf("Usage.UnknownTokens = %v, want %v", loadedTask.Usage.UnknownTokens, sc.wantUnknownTokens)
				}
				if loadedTask.Usage.UnmeteredIterations != sc.wantUnmeteredCount {
					t.Errorf("Usage.UnmeteredIterations = %d, want %d", loadedTask.Usage.UnmeteredIterations, sc.wantUnmeteredCount)
				}
				if loadedTask.Usage.TotalTokens != sc.wantTokens {
					t.Errorf("Usage.TotalTokens = %d, want %d", loadedTask.Usage.TotalTokens, sc.wantTokens)
				}
				if len(loadedTask.Runs) != 1 {
					t.Fatalf("len(Runs) = %d, want 1", len(loadedTask.Runs))
				}
				r1 := loadedTask.Runs[0]
				if r1.RunID != run1ID {
					t.Errorf("Runs[0].RunID = %q, want %q", r1.RunID, run1ID)
				}
				if r1.CompletedAt.IsZero() {
					t.Errorf("Runs[0].CompletedAt is zero; abandoned run record remained open")
				}
				if r1.Outcome != task.RunInterrupted {
					t.Errorf("Runs[0].Outcome = %v, want RunInterrupted", r1.Outcome)
				}
				if r1.TokensUnknown != sc.wantUnknownTokens {
					t.Errorf("Runs[0].TokensUnknown = %v, want %v", r1.TokensUnknown, sc.wantUnknownTokens)
				}

				loadedSwarm, err := swarmStore.LoadSwarm(projectID)
				if err != nil {
					t.Fatalf("LoadSwarm: %v", err)
				}
				if len(loadedSwarm.Assignments) != 1 || loadedSwarm.Assignments[0].Status != AssignmentAbandoned {
					t.Errorf("Assignments = %+v, want AssignmentAbandoned", loadedSwarm.Assignments)
				}

				// On unknown-token crash under MaxTokens ceiling, Attempt 2 must be blocked by ErrUnknownTokenUsageUnderBudget.
				if sc.wantUnknownTokens {
					lease2, _, _, err := swarmStore.ClaimStep(ctx, projectID, "step-1", "worker-2", "research")
					if err != nil {
						t.Fatalf("ClaimStep Attempt 2: %v", err)
					}
					defer lease2.Release()
					if _, err := taskStore.StartWorkerRun(ctx, lease2, "", "step-1"); err != nil {
						t.Fatalf("StartWorkerRun Attempt 2: %v", err)
					}
					_, resErr := taskStore.ReserveNextTurnIteration(ctx, lease2)
					if !errors.Is(resErr, task.ErrUnknownTokenUsageUnderBudget) {
						t.Errorf("expected ErrUnknownTokenUsageUnderBudget on Attempt 2 after unmetered crash, got: %v", resErr)
					}
				}
			})
		}

		t.Run("6_crash_during_recovery_itself_idempotent", func(t *testing.T) {
			swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
			defer cleanup()
			ctx := context.Background()

			projectID := "proj-d1-crash-during-recovery"
			pt := task.NewTaskWithID(projectID, "Crash During Recovery", "Split recovery write")
			pt.Budget.MaxTokens = 1000
			pt.Steps = []task.PlanStep{
				{ID: "step-1", Title: "Step 1", Intent: task.IntentResearch, Status: task.StepReady, AssignedAgent: "research", MaxRetries: 3},
			}
			sw := NewSwarmState(projectID, 2)
			if err := swarmStore.CreateProject(ctx, pt, sw); err != nil {
				t.Fatalf("CreateProject: %v", err)
			}

			lease1, _, _, err := swarmStore.ClaimStep(ctx, projectID, "step-1", "worker-1", "research")
			if err != nil {
				t.Fatalf("ClaimStep: %v", err)
			}
			run1ID := lease1.RunID()
			if _, err := taskStore.StartWorkerRun(ctx, lease1, "", "step-1"); err != nil {
				t.Fatalf("StartWorkerRun: %v", err)
			}
			if _, err := taskStore.ReserveNextTurnIteration(ctx, lease1); err != nil {
				t.Fatalf("ReserveNextTurnIteration: %v", err)
			}
			_ = lease1.Release()

			// Simulate crash inside ReconcileAbandoned right after taskStore.Save(pt) before SaveSwarm(state)
			// by making swarm.json read-only during first ReconcileAbandoned? Note ReconcileAbandoned rolls back
			// origPt on SaveSwarm failure, so instead simulate exact boundary: task.json reconciled, swarm.json still active.
			loadedTask, _ := taskStore.Load(projectID)
			s1 := loadedTask.FindStep("step-1")
			s1.Status = task.StepReady
			s1.AssignedWorker = ""
			s1.ActiveAssignmentID = ""
			s1.AssignedRun = ""
			// Leave ActiveReservations[run1ID] dangling to also test RepairSwarm + ReconcileAbandoned convergence
			if err := taskStore.Save(loadedTask); err != nil {
				t.Fatalf("Save task: %v", err)
			}

			if _, err := swarmStore.ReconcileAbandoned(ctx, projectID, 10*time.Second); err != nil {
				t.Fatalf("ReconcileAbandoned: %v", err)
			}
			if _, err := swarmStore.RepairSwarm(ctx, projectID, false); err != nil {
				t.Fatalf("RepairSwarm: %v", err)
			}

			finalTask, err := taskStore.Load(projectID)
			if err != nil {
				t.Fatalf("Load finalTask: %v", err)
			}
			if len(finalTask.ActiveReservations) != 0 {
				t.Errorf("ActiveReservations leaked after split recovery: %+v", finalTask.ActiveReservations)
			}
			if finalTask.Runs[0].RunID != run1ID || finalTask.Runs[0].CompletedAt.IsZero() {
				t.Errorf("Runs[0] not closed on split recovery: %+v", finalTask.Runs[0])
			}
			if !finalTask.Usage.UnknownTokens || finalTask.Usage.UnmeteredIterations != 1 {
				t.Errorf("unexpected usage after split recovery: %+v", finalTask.Usage)
			}
		})
	})

	t.Run("StaleWorkerCannotSettleNewerAttemptReservation", func(t *testing.T) {
		swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
		defer cleanup()
		ctx := context.Background()

		projectID := "proj-d1-stale-res"
		pt := task.NewTaskWithID(projectID, "Stale Reservation", "Protect Attempt 2 reservation")
		pt.Steps = []task.PlanStep{
			{ID: "step-1", Title: "Step 1", Intent: task.IntentResearch, Status: task.StepReady, AssignedAgent: "research", MaxRetries: 3},
		}
		sw := NewSwarmState(projectID, 2)
		if err := swarmStore.CreateProject(ctx, pt, sw); err != nil {
			t.Fatalf("CreateProject: %v", err)
		}

		lease1, _, _, err := swarmStore.ClaimStep(ctx, projectID, "step-1", "worker-1", "research")
		if err != nil {
			t.Fatalf("ClaimStep 1: %v", err)
		}
		_, _ = taskStore.StartWorkerRun(ctx, lease1, "", "step-1")
		_, _ = taskStore.ReserveNextTurnIteration(ctx, lease1)
		_ = lease1.Release()

		if _, err := swarmStore.ReconcileAbandoned(ctx, projectID, 10*time.Second); err != nil {
			t.Fatalf("ReconcileAbandoned: %v", err)
		}

		// Attempt 2 starts and reserves a turn
		lease2, _, _, err := swarmStore.ClaimStep(ctx, projectID, "step-1", "worker-1", "research")
		if err != nil {
			t.Fatalf("ClaimStep 2: %v", err)
		}
		defer lease2.Release()
		if _, err := taskStore.StartWorkerRun(ctx, lease2, "", "step-1"); err != nil {
			t.Fatalf("StartWorkerRun 2: %v", err)
		}
		if _, err := taskStore.ReserveNextTurnIteration(ctx, lease2); err != nil {
			t.Fatalf("ReserveNextTurnIteration 2: %v", err)
		}

		// Stale Attempt 1 lease is invalid/rejected and ReconcileAbandoned leaves Attempt 2's reservation intact.
		if _, err := swarmStore.ReconcileAbandoned(ctx, projectID, 10*time.Second); err != nil {
			t.Fatalf("ReconcileAbandoned while Attempt 2 active: %v", err)
		}
		loaded, err := taskStore.Load(projectID)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if _, ok := loaded.ActiveReservations[lease2.RunID()]; !ok {
			t.Fatalf("Attempt 2 active reservation was incorrectly removed: %+v", loaded.ActiveReservations)
		}
	})
}

func TestPhase14C_B1_ContextCancelCausePropagation(t *testing.T) {
	causes := []struct {
		name  string
		cause error
	}{
		{"ErrCancelRequested", task.ErrCancelRequested},
		{"ErrSwarmCancelled", ErrSwarmCancelled},
	}

	for _, tc := range causes {
		t.Run(tc.name, func(t *testing.T) {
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
			pt, _, err := orch.CreateProject(context.Background(), "proj-b1-"+tc.name, "Cancel Cause", "Verify cancel cause persistence", steps)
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
			cancel(tc.cause)

			var res runRes
			select {
			case res = <-doneCh:
			case <-time.After(10 * time.Second):
				t.Fatal("orch.Run timed out")
			}

			if res.code != recovery.ExitTerminal {
				t.Errorf("exit code = %d, want ExitTerminal (%d)", res.code, recovery.ExitTerminal)
			}

			loadedTask, err := taskStore.Load(pt.ID)
			if err != nil {
				t.Fatalf("Load task: %v", err)
			}
			if loadedTask.Status != task.TaskCancelled {
				t.Errorf("task status = %v, want TaskCancelled", loadedTask.Status)
			}
			st := loadedTask.FindStep("step-1")
			if st.Status != task.StepCancelled {
				t.Errorf("step status = %v, want StepCancelled", st.Status)
			}

			loadedSwarm, err := swarmStore.LoadSwarm(pt.ID)
			if err != nil {
				t.Fatalf("LoadSwarm: %v", err)
			}
			if loadedSwarm.Status != SwarmCancelled {
				t.Errorf("swarm status = %v, want SwarmCancelled", loadedSwarm.Status)
			}
			if len(loadedSwarm.Assignments) == 0 || loadedSwarm.Assignments[0].Status != AssignmentCancelled || loadedSwarm.Assignments[0].Cause != CauseOperatorCancel {
				t.Errorf("assignment = %+v, want AssignmentCancelled/CauseOperatorCancel", loadedSwarm.Assignments)
			}

			// Resume must refuse to resurrect a cancelled task.
			resumeCode, resumeErr := orch.Resume(context.Background(), pt.ID)
			if resumeCode != recovery.ExitTerminal || resumeErr == nil {
				t.Errorf("Resume on cancelled project = (%d, %v), want (ExitTerminal, non-nil)", resumeCode, resumeErr)
			}
		})
	}
}

func TestPhase14C_E1_IntegrationEvidenceIdentityAndFreshness(t *testing.T) {
	t.Run("UnboundOrZeroEpochOrSameTickOrClockSkewRejected", func(t *testing.T) {
		swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
		defer cleanup()
		ctx := context.Background()

		projectID := "proj-e1-identity"
		pt := task.NewTaskWithID(projectID, "E1 Integration Identity", "Reject unbound and zero-epoch integration records")
		pt.Steps = []task.PlanStep{
			{
				ID:            "step-verify",
				Title:         "Verify",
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

		// Seed unbound / zero-epoch / future-skewed integration records directly (simulating RunIntegration or clock skew).
		wsDir := filepath.Join(t.TempDir(), "workspace")
		_ = os.MkdirAll(wsDir, 0o755)
		orch := NewOrchestrator(swarmStore, wsDir, nil, DefaultConfig())
		// Also test RunIntegration directly with a passing command:
		loadedPt, _ := taskStore.Load(projectID)
		loadedPt.Steps[0].Evidence.VerificationCmd = []string{"go", "version"}
		_ = taskStore.Save(loadedPt)

		if _, err := orch.RunIntegration(ctx, projectID); err != nil {
			t.Fatalf("RunIntegration: %v", err)
		}

		// Claim step-verify (Attempt 1)
		c1, err := swarmStore.ClaimStepsBatch(ctx, projectID, []StepClaimRequest{
			{StepID: "step-verify", WorkerID: "worker-devops", AgentType: "devops"},
		})
		if err != nil || c1.ClaimedCount != 1 {
			t.Fatalf("ClaimStepsBatch: (%+v, %v)", c1, err)
		}
		res1 := c1.Results[0]

		// Also inject a same-tick/future-timestamp record with empty AssignmentID and zero WorkerEpoch via RecordIntegration.
		if err := swarmStore.RecordIntegration(ctx, projectID, IntegrationCheckRecord{
			StepID:     "step-verify",
			Command:    []string{"go", "version"},
			ExitCode:   0,
			Passed:     true,
			VerifiedAt: time.Now().Add(1 * time.Hour),
		}); err != nil {
			t.Fatalf("RecordIntegration unbound: %v", err)
		}

		// Also inject a record with valid AssignmentID but WorkerEpoch == 0.
		if err := swarmStore.RecordIntegration(ctx, projectID, IntegrationCheckRecord{
			StepID:       "step-verify",
			AssignmentID: res1.AssignmentID,
			WorkerEpoch:  0,
			Command:      []string{"go", "version"},
			ExitCode:     0,
			Passed:       true,
			VerifiedAt:   time.Now(),
		}); err != nil {
			t.Fatalf("RecordIntegration zero epoch: %v", err)
		}

		// Attempt to complete step-verify MUST fail because none of those records are bound to (AssignmentID, WorkerEpoch) with assignment scope.
		rel, err := swarmStore.ReleaseStepsBatch(ctx, projectID, []StepReleaseRequest{
			{
				Lease:            res1.Lease,
				AssignmentID:     res1.AssignmentID,
				WorkerInstanceID: res1.WorkerInstanceID,
				WorkerEpoch:      res1.WorkerEpoch,
				StepOutcome:      StepOutcomeCompleted,
				Cause:            CauseCompleted,
				Outcome:          task.StepComplete,
			},
		})
		if err != nil {
			t.Fatalf("ReleaseStepsBatch: %v", err)
		}
		if rel.Results[0].Outcome != task.StepFailed || rel.Results[0].Cause != CauseVerificationFailed {
			t.Fatalf("expected (StepFailed, CauseVerificationFailed), got (%v, %v)", rel.Results[0].Outcome, rel.Results[0].Cause)
		}

		// Now claim Attempt 2 and record a properly bound assignment-scoped integration check: MUST succeed even if wall-clock stepped backward!
		c2, err := swarmStore.ClaimStepsBatch(ctx, projectID, []StepClaimRequest{
			{StepID: "step-verify", WorkerID: "worker-devops", AgentType: "devops"},
		})
		if err != nil || c2.ClaimedCount != 1 {
			t.Fatalf("Claim 2: (%+v, %v)", c2, err)
		}
		res2 := c2.Results[0]

		if err := swarmStore.RecordIntegration(ctx, projectID, IntegrationCheckRecord{
			StepID:           "step-verify",
			Scope:            IntegrationScopeAssignment,
			AssignmentID:     res2.AssignmentID,
			WorkerInstanceID: res2.WorkerInstanceID,
			WorkerEpoch:      res2.WorkerEpoch,
			Command:          []string{"go", "version"},
			ExitCode:         0,
			Passed:           true,
			VerifiedAt:       time.Now().Add(-10 * time.Minute), // Simulate backward NTP wall-clock jump!
		}); err != nil {
			t.Fatalf("RecordIntegration bound: %v", err)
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
			t.Fatalf("Release 2: %v", err)
		}
		if rel2.Results[0].Outcome != task.StepComplete {
			t.Fatalf("expected StepComplete for bound assignment check under clock skew, got %v (%v)", rel2.Results[0].Outcome, rel2.Results[0].Err)
		}
	})

	t.Run("ReassignmentDuringVerificationAndPostCancelIntegration", func(t *testing.T) {
		swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
		defer cleanup()
		ctx := context.Background()

		projectID := "proj-e1-reassign-cancel"
		pt := task.NewTaskWithID(projectID, "Reassign & Post-Cancel", "Reject reassigned/cancelled integration results")
		pt.Steps = []task.PlanStep{
			{
				ID:            "step-verify",
				Title:         "Verify",
				Intent:        task.IntentVerification,
				Status:        task.StepReady,
				AssignedAgent: "devops",
				Evidence: task.StepEvidence{
					VerificationCmd: []string{"go", "version"},
				},
				MaxRetries: 3,
			},
		}
		sw := NewSwarmState(projectID, 2)
		if err := swarmStore.CreateProject(ctx, pt, sw); err != nil {
			t.Fatalf("CreateProject: %v", err)
		}

		// Attempt 1 claims, loses lease (reclaimed), Attempt 2 claims while Attempt 1's integration check arrives late.
		c1, err := swarmStore.ClaimStepsBatch(ctx, projectID, []StepClaimRequest{
			{StepID: "step-verify", WorkerID: "worker-devops", AgentType: "devops"},
		})
		if err != nil || c1.ClaimedCount != 1 {
			t.Fatalf("Claim 1: (%+v, %v)", c1, err)
		}
		res1 := c1.Results[0]
		_ = res1.Lease.Release()

		if _, err := swarmStore.ReconcileAbandoned(ctx, projectID, 10*time.Second); err != nil {
			t.Fatalf("ReconcileAbandoned: %v", err)
		}

		c2, err := swarmStore.ClaimStepsBatch(ctx, projectID, []StepClaimRequest{
			{StepID: "step-verify", WorkerID: "worker-devops", AgentType: "devops"},
		})
		if err != nil || c2.ClaimedCount != 1 {
			t.Fatalf("Claim 2: (%+v, %v)", c2, err)
		}
		res2 := c2.Results[0]

		// Late integration result from Attempt 1 arrives after Attempt 2 claimed.
		if err := swarmStore.RecordIntegration(ctx, projectID, IntegrationCheckRecord{
			StepID:           "step-verify",
			Scope:            IntegrationScopeAssignment,
			AssignmentID:     res1.AssignmentID,
			WorkerInstanceID: res1.WorkerInstanceID,
			WorkerEpoch:      res1.WorkerEpoch,
			Command:          []string{"go", "version"},
			ExitCode:         0,
			Passed:           true,
			VerifiedAt:       time.Now(),
		}); err != nil {
			t.Fatalf("RecordIntegration late: %v", err)
		}

		// Attempt 2 must NOT complete on Attempt 1's integration result.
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
			t.Fatalf("Release 2: %v", err)
		}
		if rel2.Results[0].Outcome != task.StepFailed || rel2.Results[0].Cause != CauseVerificationFailed {
			t.Fatalf("expected (StepFailed, CauseVerificationFailed) on reassigned verification, got (%v, %v)",
				rel2.Results[0].Outcome, rel2.Results[0].Cause)
		}

		// Now claim Attempt 3, cancel project, and have integration result arrive after cancellation:
		// step must remain StepCancelled and project must remain SwarmCancelled/TaskCancelled.
		c3, err := swarmStore.ClaimStepsBatch(ctx, projectID, []StepClaimRequest{
			{StepID: "step-verify", WorkerID: "worker-devops", AgentType: "devops"},
		})
		if err != nil || c3.ClaimedCount != 1 {
			t.Fatalf("Claim 3: (%+v, %v)", c3, err)
		}
		res3 := c3.Results[0]

		wsDir := filepath.Join(t.TempDir(), "workspace")
		_ = os.MkdirAll(wsDir, 0o755)
		orch := NewOrchestrator(swarmStore, wsDir, nil, DefaultConfig())
		if err := orch.Cancel(ctx, projectID, "cancelled during verification"); err != nil {
			t.Fatalf("Cancel: %v", err)
		}

		if err := swarmStore.RecordIntegration(ctx, projectID, IntegrationCheckRecord{
			StepID:           "step-verify",
			Scope:            IntegrationScopeAssignment,
			AssignmentID:     res3.AssignmentID,
			WorkerInstanceID: res3.WorkerInstanceID,
			WorkerEpoch:      res3.WorkerEpoch,
			Command:          []string{"go", "version"},
			ExitCode:         0,
			Passed:           true,
			VerifiedAt:       time.Now(),
		}); err != nil {
			t.Fatalf("RecordIntegration post-cancel: %v", err)
		}

		rel3, err := swarmStore.ReleaseStepsBatch(ctx, projectID, []StepReleaseRequest{
			{
				Lease:            res3.Lease,
				AssignmentID:     res3.AssignmentID,
				WorkerInstanceID: res3.WorkerInstanceID,
				WorkerEpoch:      res3.WorkerEpoch,
				StepOutcome:      StepOutcomeCancelled,
				Cause:            CauseOperatorCancel,
				Outcome:          task.StepCancelled,
			},
		})
		if err != nil {
			t.Fatalf("Release 3: %v", err)
		}
		if rel3.Results[0].Outcome != task.StepCancelled {
			t.Fatalf("expected StepCancelled after cancel, got %v", rel3.Results[0].Outcome)
		}
		finalTask, _ := taskStore.Load(projectID)
		finalSwarm, _ := swarmStore.LoadSwarm(projectID)
		if finalTask.Status != task.TaskCancelled || finalSwarm.Status != SwarmCancelled || finalTask.FindStep("step-verify").Status != task.StepCancelled {
			t.Fatalf("cancel state not preserved: task=%v swarm=%v step=%v",
				finalTask.Status, finalSwarm.Status, finalTask.FindStep("step-verify").Status)
		}
	})
}

func TestPhase14C_L1_AtomicLifecycleAndResumeLeaseOrdering(t *testing.T) {
	t.Run("PauseAndCancelOnCompletedProjectDoNotCorruptState", func(t *testing.T) {
		wsDir := filepath.Join(t.TempDir(), "workspace")
		_ = os.MkdirAll(wsDir, 0o755)
		swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
		defer cleanup()

		rf := func(agentType string) (*runtime.Runtime, error) {
			return runtime.NewTestRuntime(&mockScriptedProvider{
				events: []providers.StreamEvent{{Text: "done"}},
			}), nil
		}
		orch := NewOrchestrator(swarmStore, wsDir, rf, DefaultConfig())
		pt, _, err := orch.CreateProject(context.Background(), "proj-l1-complete", "Complete", "Obj", []task.PlanStep{
			{ID: "step-1", Title: "S1", Intent: task.IntentResearch, Status: task.StepReady, AssignedAgent: "research"},
		})
		if err != nil {
			t.Fatalf("CreateProject: %v", err)
		}

		code, err := orch.Run(context.Background(), pt.ID)
		if err != nil || code != recovery.ExitOK {
			t.Fatalf("Run = (%d, %v)", code, err)
		}

		if err := orch.Pause(context.Background(), pt.ID, "late pause"); err == nil {
			t.Fatalf("expected Pause on completed project to fail")
		}
		if err := orch.Cancel(context.Background(), pt.ID, "late cancel"); err == nil {
			t.Fatalf("expected Cancel on completed project to fail")
		}

		loadedSwarm, _ := swarmStore.LoadSwarm(pt.ID)
		loadedTask, _ := taskStore.Load(pt.ID)
		if loadedSwarm.Status != SwarmComplete || loadedTask.Status != task.TaskComplete {
			t.Fatalf("completed project corrupted: swarm=%v, task=%v", loadedSwarm.Status, loadedTask.Status)
		}
	})

	t.Run("ResumeDoesNotMutateStateWhileTier2LeaseIsHeld", func(t *testing.T) {
		wsDir := filepath.Join(t.TempDir(), "workspace")
		_ = os.MkdirAll(wsDir, 0o755)
		swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
		defer cleanup()

		orch := NewOrchestrator(swarmStore, wsDir, nil, DefaultConfig())
		pt, _, err := orch.CreateProject(context.Background(), "proj-l1-resume-lease", "Resume Lease", "Obj", []task.PlanStep{
			{ID: "step-1", Title: "S1", Intent: task.IntentResearch, Status: task.StepReady, AssignedAgent: "research"},
		})
		if err != nil {
			t.Fatalf("CreateProject: %v", err)
		}
		if err := orch.Pause(context.Background(), pt.ID, "paused"); err != nil {
			t.Fatalf("Pause: %v", err)
		}

		// Hold Tier 2 Execution Lease externally (simulating active/draining orchestrator).
		heldLease, err := taskStore.TryAcquireExecutionLease(pt.ID, "active-orch")
		if err != nil {
			t.Fatalf("TryAcquireExecutionLease: %v", err)
		}
		defer heldLease.Release()

		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		_, resumeErr := orch.Resume(ctx, pt.ID)
		if resumeErr == nil {
			t.Fatalf("expected Resume to fail while Tier 2 lease is held")
		}

		loadedSwarm, _ := swarmStore.LoadSwarm(pt.ID)
		loadedTask, _ := taskStore.Load(pt.ID)
		if loadedSwarm.Status != SwarmPaused || loadedTask.Status != task.TaskPaused {
			t.Fatalf("Resume mutated paused state despite held Tier 2 lease: swarm=%v, task=%v", loadedSwarm.Status, loadedTask.Status)
		}
	})

	t.Run("ConcurrentResumeAttemptsSerializeViaTier2Lease", func(t *testing.T) {
		wsDir := filepath.Join(t.TempDir(), "workspace")
		_ = os.MkdirAll(wsDir, 0o755)
		swarmStore, _, cleanup := setupTestSwarmStore(t)
		defer cleanup()

		startedCh := make(chan struct{})
		var runs atomic.Int32
		rf := func(agentType string) (*runtime.Runtime, error) {
			if runs.Add(1) == 1 {
				return runtime.NewTestRuntime(&phase14ATeamBBlockingProvider{
					blockOnFirst: true,
					startedCh:    startedCh,
				}), nil
			}
			return runtime.NewTestRuntime(&mockScriptedProvider{
				events: []providers.StreamEvent{{Text: "done"}},
			}), nil
		}

		orch := NewOrchestrator(swarmStore, wsDir, rf, DefaultConfig())
		pt, _, err := orch.CreateProject(context.Background(), "proj-l1-concurrent-resume", "Concurrent Resume", "Obj", []task.PlanStep{
			{ID: "step-1", Title: "S1", Intent: task.IntentResearch, Status: task.StepReady, AssignedAgent: "research"},
		})
		if err != nil {
			t.Fatalf("CreateProject: %v", err)
		}
		if err := orch.Pause(context.Background(), pt.ID, "paused"); err != nil {
			t.Fatalf("Pause: %v", err)
		}

		var wg sync.WaitGroup
		errs := make([]error, 2)
		codes := make([]int, 2)

		ctx1, cancel1 := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel1()
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[0], errs[0] = orch.Resume(ctx1, pt.ID)
		}()

		waitForPhase14ATeamBSignal(t, startedCh, "first resume worker start", 5*time.Second)

		// Second concurrent Resume with short timeout must fail to acquire Tier 2 lease without corrupting state.
		ctx2, cancel2 := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel2()
		codes[1], errs[1] = orch.Resume(ctx2, pt.ID)
		if errs[1] == nil {
			t.Errorf("expected second concurrent Resume to fail while first is active, got code=%d, err=nil", codes[1])
		}

		// Pause first resume cleanly
		if err := orch.Pause(context.Background(), pt.ID, "clean pause"); err != nil {
			t.Errorf("Pause: %v", err)
		}
		wg.Wait()
		if codes[0] != recovery.ExitPaused || errs[0] != nil {
			t.Errorf("first Resume = (%d, %v), want (ExitPaused, nil)", codes[0], errs[0])
		}
	})
}
