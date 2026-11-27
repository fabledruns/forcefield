package swarm

import (
	"context"
	"testing"
	"time"

	"forcefield/internal/task"
)

func TestPhase14A_TeamE_StaleExecutionEvidenceInvalidatedOnRetry(t *testing.T) {
	t.Run("reclaimed_via_ReconcileAbandoned", func(t *testing.T) {
		swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
		defer cleanup()
		ctx := context.Background()

		projectID := "proj-team-e-stale-ev-reconcile"
		pt := task.NewTaskWithID(projectID, "Stale Evidence Reconcile", "Verify stale evidence is invalidated on abandoned retry")
		pt.Steps = []task.PlanStep{
			{
				ID:            "step-1",
				Title:         "Implementation step",
				Intent:        task.IntentImplementation,
				Status:        task.StepReady,
				AssignedAgent: "coding",
				MaxRetries:    3,
				Evidence: task.StepEvidence{
					VerificationCmd: []string{"go", "test", "./..."},
				},
			},
		}
		sw := NewSwarmState(projectID, 2)
		if err := swarmStore.CreateProject(ctx, pt, sw); err != nil {
			t.Fatalf("CreateProject failed: %v", err)
		}

		// Attempt 1 claims the step.
		claim1, err := swarmStore.ClaimStepsBatch(ctx, projectID, []StepClaimRequest{
			{StepID: "step-1", WorkerID: "worker-1", AgentType: "coding"},
		})
		if err != nil {
			t.Fatalf("Attempt 1 ClaimStepsBatch failed: %v", err)
		}
		if claim1.ClaimedCount != 1 {
			t.Fatalf("Attempt 1 ClaimedCount = %d, want 1", claim1.ClaimedCount)
		}
		lease1 := claim1.Results[0].Lease
		defer func() {
			if lease1 != nil && lease1.IsValid() {
				_ = lease1.Release()
			}
		}()

		// Attempt 1 records verification evidence on disk, then crashes/abandons before completing.
		ptMid, err := taskStore.Load(projectID)
		if err != nil {
			t.Fatalf("Load task failed: %v", err)
		}
		sMid := ptMid.FindStep("step-1")
		if sMid == nil {
			t.Fatal("step-1 not found")
		}
		if sMid.RetryCount != 1 {
			t.Fatalf("Attempt 1 RetryCount = %d, want 1", sMid.RetryCount)
		}
		sMid.Evidence.ExecutedCmd = "go"
		sMid.Evidence.ExecutedArgs = []string{"test", "./..."}
		sMid.Evidence.VerificationExit = 0
		sMid.Evidence.FileHashes = map[string]string{"a.go": "hash1"}
		sMid.Evidence.CompletedAt = time.Now()
		if err := taskStore.Save(ptMid); err != nil {
			t.Fatalf("Save task with Attempt 1 evidence failed: %v", err)
		}

		// Simulate worker crash (lease lost) and reclaim via ReconcileAbandoned.
		_ = lease1.Release()
		reclaimed, err := swarmStore.ReconcileAbandoned(ctx, projectID, 30*time.Second)
		if err != nil {
			t.Fatalf("ReconcileAbandoned failed: %v", err)
		}
		if len(reclaimed) != 1 || reclaimed[0] != "step-1" {
			t.Fatalf("ReconcileAbandoned reclaimed = %v, want [step-1]", reclaimed)
		}

		// Attempt 2 claims the step.
		claim2, err := swarmStore.ClaimStepsBatch(ctx, projectID, []StepClaimRequest{
			{StepID: "step-1", WorkerID: "worker-2", AgentType: "coding"},
		})
		if err != nil {
			t.Fatalf("Attempt 2 ClaimStepsBatch failed: %v", err)
		}
		if claim2.ClaimedCount != 1 {
			t.Fatalf("Attempt 2 ClaimedCount = %d, want 1", claim2.ClaimedCount)
		}
		lease2 := claim2.Results[0].Lease
		defer func() {
			if lease2 != nil && lease2.IsValid() {
				_ = lease2.Release()
			}
		}()

		ptAttempt2, err := taskStore.Load(projectID)
		if err != nil {
			t.Fatalf("Load task after Attempt 2 claim failed: %v", err)
		}
		sAttempt2 := ptAttempt2.FindStep("step-1")
		if sAttempt2 == nil {
			t.Fatal("step-1 not found on Attempt 2")
		}
		if sAttempt2.RetryCount != 2 {
			t.Fatalf("Attempt 2 RetryCount = %d, want 2", sAttempt2.RetryCount)
		}

		// Attempt 2 tries to complete WITHOUT running verification.
		relSummary, err := swarmStore.ReleaseStepsBatch(ctx, projectID, []StepReleaseRequest{
			{Lease: lease2, Outcome: task.StepComplete},
		})
		if err != nil {
			t.Fatalf("Attempt 2 ReleaseStepsBatch failed: %v", err)
		}
		if relSummary.ReleasedCount != 1 {
			t.Fatalf("Attempt 2 ReleasedCount = %d, want 1", relSummary.ReleasedCount)
		}

		if relSummary.Results[0].Outcome != task.StepFailed {
			t.Errorf("Attempt 2 outcome = %v, want StepFailed (stale Attempt 1 verification evidence must not authorize StepComplete)", relSummary.Results[0].Outcome)
		}

		ptFinal, err := taskStore.Load(projectID)
		if err != nil {
			t.Fatalf("Load task final failed: %v", err)
		}
		sFinal := ptFinal.FindStep("step-1")
		if sFinal.Status == task.StepComplete {
			t.Errorf("step-1 status = %v, must not be StepComplete without Attempt 2 verification", sFinal.Status)
		}
		if sFinal.Status != task.StepReady {
			t.Errorf("step-1 status = %v, want StepReady for retry", sFinal.Status)
		}
		if sFinal.Evidence.ExecutedCmd != "" {
			t.Errorf("stale ExecutedCmd = %q remained on step.Evidence after retry", sFinal.Evidence.ExecutedCmd)
		}
	})

	t.Run("failed_via_ReleaseStepsBatch", func(t *testing.T) {
		swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
		defer cleanup()
		ctx := context.Background()

		projectID := "proj-team-e-stale-ev-failed"
		pt := task.NewTaskWithID(projectID, "Stale Evidence Failed", "Verify stale evidence is invalidated on failed retry")
		pt.Steps = []task.PlanStep{
			{
				ID:            "step-1",
				Title:         "Implementation step",
				Intent:        task.IntentImplementation,
				Status:        task.StepReady,
				AssignedAgent: "coding",
				MaxRetries:    3,
				Evidence: task.StepEvidence{
					VerificationCmd: []string{"go", "test", "./..."},
				},
			},
		}
		sw := NewSwarmState(projectID, 2)
		if err := swarmStore.CreateProject(ctx, pt, sw); err != nil {
			t.Fatalf("CreateProject failed: %v", err)
		}

		// Attempt 1 claims the step.
		claim1, err := swarmStore.ClaimStepsBatch(ctx, projectID, []StepClaimRequest{
			{StepID: "step-1", WorkerID: "worker-1", AgentType: "coding"},
		})
		if err != nil {
			t.Fatalf("Attempt 1 ClaimStepsBatch failed: %v", err)
		}
		lease1 := claim1.Results[0].Lease
		defer func() {
			if lease1 != nil && lease1.IsValid() {
				_ = lease1.Release()
			}
		}()

		// Attempt 1 records verification evidence on disk, then fails.
		ptMid, err := taskStore.Load(projectID)
		if err != nil {
			t.Fatalf("Load task failed: %v", err)
		}
		sMid := ptMid.FindStep("step-1")
		sMid.Evidence.ExecutedCmd = "go"
		sMid.Evidence.ExecutedArgs = []string{"test", "./..."}
		sMid.Evidence.VerificationExit = 0
		sMid.Evidence.FileHashes = map[string]string{"a.go": "hash1"}
		sMid.Evidence.CompletedAt = time.Now()
		if err := taskStore.Save(ptMid); err != nil {
			t.Fatalf("Save task failed: %v", err)
		}

		failSummary, err := swarmStore.ReleaseStepsBatch(ctx, projectID, []StepReleaseRequest{
			{Lease: lease1, Outcome: task.StepFailed, ErrReason: "attempt 1 failed"},
		})
		if err != nil {
			t.Fatalf("Attempt 1 ReleaseStepsBatch(StepFailed) failed: %v", err)
		}
		if failSummary.ReleasedCount != 1 {
			t.Fatalf("Attempt 1 ReleasedCount = %d, want 1", failSummary.ReleasedCount)
		}

		// Attempt 2 claims the step.
		claim2, err := swarmStore.ClaimStepsBatch(ctx, projectID, []StepClaimRequest{
			{StepID: "step-1", WorkerID: "worker-2", AgentType: "coding"},
		})
		if err != nil {
			t.Fatalf("Attempt 2 ClaimStepsBatch failed: %v", err)
		}
		lease2 := claim2.Results[0].Lease
		defer func() {
			if lease2 != nil && lease2.IsValid() {
				_ = lease2.Release()
			}
		}()

		ptAttempt2, err := taskStore.Load(projectID)
		if err != nil {
			t.Fatalf("Load task after Attempt 2 claim failed: %v", err)
		}
		sAttempt2 := ptAttempt2.FindStep("step-1")
		if sAttempt2.RetryCount != 2 {
			t.Fatalf("Attempt 2 RetryCount = %d, want 2", sAttempt2.RetryCount)
		}

		// Attempt 2 completes WITHOUT running verification.
		relSummary, err := swarmStore.ReleaseStepsBatch(ctx, projectID, []StepReleaseRequest{
			{Lease: lease2, Outcome: task.StepComplete},
		})
		if err != nil {
			t.Fatalf("Attempt 2 ReleaseStepsBatch failed: %v", err)
		}
		if relSummary.Results[0].Outcome != task.StepFailed {
			t.Errorf("Attempt 2 outcome = %v, want StepFailed (stale Attempt 1 verification evidence must not authorize StepComplete)", relSummary.Results[0].Outcome)
		}

		ptFinal, err := taskStore.Load(projectID)
		if err != nil {
			t.Fatalf("Load task final failed: %v", err)
		}
		sFinal := ptFinal.FindStep("step-1")
		if sFinal.Status == task.StepComplete {
			t.Errorf("step-1 status = %v, must not be StepComplete without Attempt 2 verification", sFinal.Status)
		}
		if sFinal.Status != task.StepReady {
			t.Errorf("step-1 status = %v, want StepReady for retry", sFinal.Status)
		}
		if sFinal.Evidence.ExecutedCmd != "" {
			t.Errorf("stale ExecutedCmd = %q remained on step.Evidence after retry", sFinal.Evidence.ExecutedCmd)
		}
	})
}

func TestPhase14A_TeamE_UnauthorizedVerificationRejectedAtRelease(t *testing.T) {
	intents := []struct {
		name   string
		intent task.StepIntent
	}{
		{name: "implementation_step", intent: task.IntentImplementation},
		{name: "verification_step", intent: task.IntentVerification},
	}

	for _, tc := range intents {
		t.Run(tc.name, func(t *testing.T) {
			swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
			defer cleanup()
			ctx := context.Background()

			projectID := "proj-team-e-unauth-" + tc.name
			pt := task.NewTaskWithID(projectID, "Unauthorized Verification Test", "Reject unauthorized command at ReleaseStepsBatch")
			pt.Steps = []task.PlanStep{
				{
					ID:            "step-1",
					Title:         "Auth gated step",
					Intent:        tc.intent,
					Status:        task.StepReady,
					AssignedAgent: "coding",
					MaxRetries:    3,
					Evidence: task.StepEvidence{
						VerificationCmd:  []string{"go", "test", "./pkg/auth"},
						ExecutedCmd:      "echo",
						ExecutedArgs:     []string{"ok"},
						VerificationExit: 0,
					},
				},
			}
			sw := NewSwarmState(projectID, 2)
			if err := swarmStore.CreateProject(ctx, pt, sw); err != nil {
				t.Fatalf("CreateProject failed: %v", err)
			}

			claimSummary, err := swarmStore.ClaimStepsBatch(ctx, projectID, []StepClaimRequest{
				{StepID: "step-1", WorkerID: "worker-1", AgentType: "coding"},
			})
			if err != nil {
				t.Fatalf("ClaimStepsBatch failed: %v", err)
			}
			if claimSummary.ClaimedCount != 1 {
				t.Fatalf("ClaimedCount = %d, want 1", claimSummary.ClaimedCount)
			}
			lease := claimSummary.Results[0].Lease
			defer func() {
				if lease != nil && lease.IsValid() {
					_ = lease.Release()
				}
			}()

			// Sanity check: the recorded command is unauthorized per PlanStep.IsVerificationAuthorized.
			if pt.Steps[0].IsVerificationAuthorized("echo", []string{"ok"}) {
				t.Fatal("expected IsVerificationAuthorized(\"echo\", [\"ok\"]) to be false")
			}

			relSummary, err := swarmStore.ReleaseStepsBatch(ctx, projectID, []StepReleaseRequest{
				{Lease: lease, Outcome: task.StepComplete},
			})
			if err != nil {
				t.Fatalf("ReleaseStepsBatch failed: %v", err)
			}
			if relSummary.ReleasedCount != 1 {
				t.Fatalf("ReleasedCount = %d, want 1", relSummary.ReleasedCount)
			}

			if relSummary.Results[0].Outcome != task.StepFailed {
				t.Errorf("outcome = %v, want StepFailed when IsVerificationAuthorized is false", relSummary.Results[0].Outcome)
			}

			ptDisk, err := taskStore.Load(projectID)
			if err != nil {
				t.Fatalf("Load task failed: %v", err)
			}
			sDisk := ptDisk.FindStep("step-1")
			if sDisk.Status == task.StepComplete {
				t.Errorf("step-1 status on disk = %v, must not be StepComplete for unauthorized verification command", sDisk.Status)
			}
			if sDisk.Status != task.StepReady {
				t.Errorf("step-1 status on disk = %v, want StepReady for retry", sDisk.Status)
			}
		})
	}
}

func TestPhase14A_TeamE_StaleHistoricalIntegrationRecordRejected(t *testing.T) {
	swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
	defer cleanup()
	ctx := context.Background()

	projectID := "proj-team-e-stale-integ"
	pt := task.NewTaskWithID(projectID, "Stale Integration Record Test", "Reject historical integration check from earlier attempt")
	pt.Steps = []task.PlanStep{
		{
			ID:            "step-verify",
			Title:         "Integration verification",
			Intent:        task.IntentVerification,
			Status:        task.StepReady,
			AssignedAgent: "devops",
			MaxRetries:    3,
			Evidence: task.StepEvidence{
				VerificationCmd: []string{"go", "test", "./..."},
			},
		},
	}
	sw := NewSwarmState(projectID, 2)
	if err := swarmStore.CreateProject(ctx, pt, sw); err != nil {
		t.Fatalf("CreateProject failed: %v", err)
	}

	// Attempt 1 claims the verification step and records a passing integration check in an earlier window,
	// then Attempt 1 fails.
	claim1, err := swarmStore.ClaimStepsBatch(ctx, projectID, []StepClaimRequest{
		{StepID: "step-verify", WorkerID: "worker-1", AgentType: "devops"},
	})
	if err != nil {
		t.Fatalf("Attempt 1 ClaimStepsBatch failed: %v", err)
	}
	if claim1.ClaimedCount != 1 {
		t.Fatalf("Attempt 1 ClaimedCount = %d, want 1", claim1.ClaimedCount)
	}
	lease1 := claim1.Results[0].Lease
	defer func() {
		if lease1 != nil && lease1.IsValid() {
			_ = lease1.Release()
		}
	}()

	staleVerifiedAt := time.Now().Add(-5 * time.Minute)
	if err := swarmStore.RecordIntegration(ctx, projectID, IntegrationCheckRecord{
		StepID:     "step-verify",
		Command:    []string{"go", "test", "./..."},
		ExitCode:   0,
		Output:     "ok",
		Passed:     true,
		VerifiedAt: staleVerifiedAt,
	}); err != nil {
		t.Fatalf("RecordIntegration failed: %v", err)
	}

	// Backdate Attempt 1's StartedAt so its entire lifecycle strictly precedes Attempt 2.
	swLoaded, err := swarmStore.LoadSwarm(projectID)
	if err != nil {
		t.Fatalf("LoadSwarm failed: %v", err)
	}
	if len(swLoaded.Assignments) != 1 {
		t.Fatalf("expected 1 assignment, got %d", len(swLoaded.Assignments))
	}
	swLoaded.Assignments[0].StartedAt = staleVerifiedAt.Add(-1 * time.Minute)
	if err := swarmStore.SaveSwarm(swLoaded); err != nil {
		t.Fatalf("SaveSwarm failed: %v", err)
	}

	// Attempt 1 fails.
	if _, err := swarmStore.ReleaseStepsBatch(ctx, projectID, []StepReleaseRequest{
		{Lease: lease1, Outcome: task.StepFailed, ErrReason: "attempt 1 failed"},
	}); err != nil {
		t.Fatalf("Attempt 1 ReleaseStepsBatch(StepFailed) failed: %v", err)
	}

	// Attempt 2 claims the verification step.
	claim2, err := swarmStore.ClaimStepsBatch(ctx, projectID, []StepClaimRequest{
		{StepID: "step-verify", WorkerID: "worker-2", AgentType: "devops"},
	})
	if err != nil {
		t.Fatalf("Attempt 2 ClaimStepsBatch failed: %v", err)
	}
	if claim2.ClaimedCount != 1 {
		t.Fatalf("Attempt 2 ClaimedCount = %d, want 1", claim2.ClaimedCount)
	}
	lease2 := claim2.Results[0].Lease
	defer func() {
		if lease2 != nil && lease2.IsValid() {
			_ = lease2.Release()
		}
	}()

	// Attempt 2 has ExecutedCmd == "" and NO integration check for Attempt 2.
	// Attempting to complete must NOT accept the stale historical integration record.
	relSummary, err := swarmStore.ReleaseStepsBatch(ctx, projectID, []StepReleaseRequest{
		{Lease: lease2, Outcome: task.StepComplete},
	})
	if err != nil {
		t.Fatalf("Attempt 2 ReleaseStepsBatch failed: %v", err)
	}
	if relSummary.ReleasedCount != 1 {
		t.Fatalf("Attempt 2 ReleasedCount = %d, want 1", relSummary.ReleasedCount)
	}

	if relSummary.Results[0].Outcome != task.StepFailed {
		t.Errorf("Attempt 2 outcome = %v, want StepFailed (stale historical IntegrationCheckRecord must not authorize StepComplete)", relSummary.Results[0].Outcome)
	}

	ptFinal, err := taskStore.Load(projectID)
	if err != nil {
		t.Fatalf("Load task final failed: %v", err)
	}
	sFinal := ptFinal.FindStep("step-verify")
	if sFinal.Status == task.StepComplete {
		t.Errorf("step-verify status = %v, must not be StepComplete from stale historical integration record", sFinal.Status)
	}
	if sFinal.Status != task.StepReady {
		t.Errorf("step-verify status = %v, want StepReady for retry", sFinal.Status)
	}
}
