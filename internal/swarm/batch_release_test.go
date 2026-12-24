package swarm

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"forcefield/internal/task"
)

func TestBatchRelease_BasicAndEmpty(t *testing.T) {
	swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
	defer cleanup()
	ctx := context.Background()

	projectID := "proj-batch-release-basic"
	pt := task.NewTaskWithID(projectID, "Basic Release Test", "Test empty and single batch release")
	pt.Steps = []task.PlanStep{
		{ID: "step-1", Title: "Step 1", Status: task.StepReady, AssignedAgent: "coding", MaxRetries: 3},
	}
	sw := NewSwarmState(projectID, 3)
	if err := swarmStore.CreateProject(ctx, pt, sw); err != nil {
		t.Fatalf("CreateProject failed: %v", err)
	}

	// 1. Empty batch request
	summary, err := swarmStore.ReleaseStepsBatch(ctx, projectID, nil)
	if err != nil {
		t.Fatalf("ReleaseStepsBatch empty failed: %v", err)
	}
	if summary.ReleasedCount != 0 || summary.SkippedCount != 0 {
		t.Errorf("expected 0 released, 0 skipped; got released=%d, skipped=%d", summary.ReleasedCount, summary.SkippedCount)
	}

	// 2. Claim step-1 to get a valid lease
	claimSummary, err := swarmStore.ClaimStepsBatch(ctx, projectID, []StepClaimRequest{
		{StepID: "step-1", WorkerID: "worker-coding-step-1", AgentType: "coding"},
	})
	if err != nil {
		t.Fatalf("ClaimStepsBatch failed: %v", err)
	}
	if claimSummary.ClaimedCount != 1 {
		t.Fatalf("expected 1 claimed, got %d", claimSummary.ClaimedCount)
	}
	lease := claimSummary.Results[0].Lease

	// Verify heartbeat file was created
	hbPath := filepath.Join(taskStore.Dir(), fmt.Sprintf("%s.worker-coding-step-1.hb", projectID))
	_ = os.WriteFile(hbPath, []byte(time.Now().Format(time.RFC3339Nano)), 0600)

	// 3. Single-step batch release
	releaseReq := []StepReleaseRequest{
		{
			Lease:     lease,
			Outcome:   task.StepComplete,
			ErrReason: "",
		},
	}
	relSummary, err := swarmStore.ReleaseStepsBatch(ctx, projectID, releaseReq)
	if err != nil {
		t.Fatalf("ReleaseStepsBatch single failed: %v", err)
	}
	if relSummary.ReleasedCount != 1 || relSummary.SkippedCount != 0 {
		t.Fatalf("expected 1 released, 0 skipped; got released=%d, skipped=%d", relSummary.ReleasedCount, relSummary.SkippedCount)
	}

	// Verify step state on disk
	loadedTask, err := taskStore.Load(projectID)
	if err != nil {
		t.Fatalf("Load task failed: %v", err)
	}
	s1 := loadedTask.FindStep("step-1")
	if s1.Status != task.StepComplete || s1.AssignedWorker != "" {
		t.Errorf("unexpected step-1 state on disk: status=%v, worker=%q", s1.Status, s1.AssignedWorker)
	}

	// Verify swarm state on disk
	loadedSwarm, err := swarmStore.LoadSwarm(projectID)
	if err != nil {
		t.Fatalf("Load swarm failed: %v", err)
	}
	if len(loadedSwarm.Assignments) != 1 || loadedSwarm.Assignments[0].Status != AssignmentCompleted {
		t.Errorf("unexpected assignment state on disk: %+v", loadedSwarm.Assignments)
	}
	w1, ok := loadedSwarm.Workers["worker-coding-step-1"]
	if !ok || w1.Status != WorkerIdle || w1.CurrentStepID != "" {
		t.Errorf("unexpected worker state: %+v", w1)
	}

	// Verify heartbeat file was removed
	if _, err := os.Stat(hbPath); !os.IsNotExist(err) {
		t.Errorf("expected heartbeat file to be removed, but stat returned: %v", err)
	}
}

func TestBatchRelease_Full32Steps(t *testing.T) {
	swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
	defer cleanup()
	ctx := context.Background()

	projectID := "proj-batch-release-32"
	numSteps := 32
	pt := task.NewTaskWithID(projectID, "32 Batch Release", "Test 32 concurrent releases in 1 lock acquisition")
	steps := make([]task.PlanStep, numSteps)
	claimReqs := make([]StepClaimRequest, numSteps)

	for i := 0; i < numSteps; i++ {
		sID := fmt.Sprintf("step-%02d", i)
		wID := fmt.Sprintf("worker-coding-%02d", i)
		steps[i] = task.PlanStep{
			ID:            sID,
			Title:         fmt.Sprintf("Step %d", i),
			Status:        task.StepReady,
			AssignedAgent: "coding",
			TargetFiles:   []string{fmt.Sprintf("pkg/file_%02d.go", i)},
			MaxRetries:    3,
		}
		claimReqs[i] = StepClaimRequest{
			StepID:    sID,
			WorkerID:  wID,
			AgentType: "coding",
		}
	}
	pt.Steps = steps
	sw := NewSwarmState(projectID, numSteps)
	if err := swarmStore.CreateProject(ctx, pt, sw); err != nil {
		t.Fatalf("CreateProject failed: %v", err)
	}

	// Claim all 32 steps in one batch
	claimSummary, err := swarmStore.ClaimStepsBatch(ctx, projectID, claimReqs)
	if err != nil {
		t.Fatalf("ClaimStepsBatch failed: %v", err)
	}
	if claimSummary.ClaimedCount != numSteps {
		t.Fatalf("expected %d claimed, got %d", numSteps, claimSummary.ClaimedCount)
	}

	// Prepare release requests and heartbeat files
	releaseReqs := make([]StepReleaseRequest, numSteps)
	for i, res := range claimSummary.Results {
		if res.Lease == nil || !res.Lease.IsValid() {
			t.Fatalf("step %d missing valid lease", i)
		}
		hbPath := filepath.Join(taskStore.Dir(), fmt.Sprintf("%s.%s.hb", projectID, res.WorkerID))
		_ = os.WriteFile(hbPath, []byte(time.Now().Format(time.RFC3339Nano)), 0600)

		releaseReqs[i] = StepReleaseRequest{
			Lease:     res.Lease,
			Outcome:   task.StepComplete,
			ErrReason: "",
		}
	}

	// Release all 32 steps in a single batch
	relSummary, err := swarmStore.ReleaseStepsBatch(ctx, projectID, releaseReqs)
	if err != nil {
		t.Fatalf("ReleaseStepsBatch failed: %v", err)
	}
	if relSummary.ReleasedCount != numSteps || relSummary.SkippedCount != 0 {
		t.Fatalf("expected %d released, 0 skipped; got released=%d, skipped=%d", numSteps, relSummary.ReleasedCount, relSummary.SkippedCount)
	}

	// Verify all steps are complete on disk
	loadedTask, err := taskStore.Load(projectID)
	if err != nil {
		t.Fatalf("Load task failed: %v", err)
	}
	for i := 0; i < numSteps; i++ {
		sID := fmt.Sprintf("step-%02d", i)
		st := loadedTask.FindStep(sID)
		if st == nil {
			t.Fatalf("step %s not found on disk", sID)
		}
		if st.Status != task.StepComplete || st.AssignedWorker != "" {
			t.Errorf("step %s: expected complete with empty worker, got status=%v, worker=%q", sID, st.Status, st.AssignedWorker)
		}
	}

	// Verify all assignments are marked completed on disk
	loadedSwarm, err := swarmStore.LoadSwarm(projectID)
	if err != nil {
		t.Fatalf("Load swarm failed: %v", err)
	}
	if len(loadedSwarm.Assignments) != numSteps {
		t.Fatalf("expected %d assignments, got %d", numSteps, len(loadedSwarm.Assignments))
	}
	for _, asgn := range loadedSwarm.Assignments {
		if asgn.Status != AssignmentCompleted {
			t.Errorf("assignment for step %s: expected completed, got %v", asgn.StepID, asgn.Status)
		}
	}

	// Verify all heartbeat files are removed
	for i := 0; i < numSteps; i++ {
		wID := fmt.Sprintf("worker-coding-%02d", i)
		hbPath := filepath.Join(taskStore.Dir(), fmt.Sprintf("%s.%s.hb", projectID, wID))
		if _, err := os.Stat(hbPath); !os.IsNotExist(err) {
			t.Errorf("heartbeat file %s still exists", hbPath)
		}
	}
}

func TestBatchRelease_StaleWorkerAndInvalidLease(t *testing.T) {
	swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
	defer cleanup()
	ctx := context.Background()

	projectID := "proj-batch-release-stale"
	pt := task.NewTaskWithID(projectID, "Stale and Invalid Release", "Test error isolation in batch release")
	pt.Steps = []task.PlanStep{
		{ID: "step-1", Title: "Valid Step", Status: task.StepReady, AssignedAgent: "coding", MaxRetries: 3},
		{ID: "step-2", Title: "Invalid Lease Step", Status: task.StepReady, AssignedAgent: "coding", MaxRetries: 3},
		{ID: "step-3", Title: "Stale Worker Step", Status: task.StepReady, AssignedAgent: "coding", MaxRetries: 3},
	}
	sw := NewSwarmState(projectID, 3)
	if err := swarmStore.CreateProject(ctx, pt, sw); err != nil {
		t.Fatalf("CreateProject failed: %v", err)
	}

	// Claim step-1 and step-3
	claimSummary, err := swarmStore.ClaimStepsBatch(ctx, projectID, []StepClaimRequest{
		{StepID: "step-1", WorkerID: "worker-1", AgentType: "coding"},
		{StepID: "step-3", WorkerID: "worker-3", AgentType: "coding"},
	})
	if err != nil {
		t.Fatalf("ClaimStepsBatch failed: %v", err)
	}
	lease1 := claimSummary.Results[0].Lease
	lease3 := claimSummary.Results[1].Lease

	// Invalidate worker-3's active assignment by simulating an already-released / reassigned state
	loadedSwarm, err := swarmStore.LoadSwarm(projectID)
	if err != nil {
		t.Fatalf("LoadSwarm failed: %v", err)
	}
	for i := range loadedSwarm.Assignments {
		if loadedSwarm.Assignments[i].StepID == "step-3" {
			loadedSwarm.Assignments[i].Status = AssignmentCompleted
			loadedSwarm.Assignments[i].CompletedAt = time.Now()
		}
	}
	if err := swarmStore.SaveSwarm(loadedSwarm); err != nil {
		t.Fatalf("SaveSwarm failed: %v", err)
	}

	// Prepare mixed batch:
	// - req 0: step-1 with valid lease
	// - req 1: nil lease
	// - req 2: step-3 with stale assignment
	requests := []StepReleaseRequest{
		{Lease: lease1, Outcome: task.StepComplete, ErrReason: ""},
		{Lease: nil, Outcome: task.StepComplete, ErrReason: ""},
		{Lease: lease3, Outcome: task.StepComplete, ErrReason: ""},
	}

	summary, err := swarmStore.ReleaseStepsBatch(ctx, projectID, requests)
	if err != nil {
		t.Fatalf("ReleaseStepsBatch failed: %v", err)
	}

	if summary.ReleasedCount != 1 {
		t.Errorf("expected ReleasedCount=1, got %d", summary.ReleasedCount)
	}
	if summary.SkippedCount != 2 {
		t.Errorf("expected SkippedCount=2, got %d", summary.SkippedCount)
	}

	// Check individual results
	if summary.Results[0].Err != nil {
		t.Errorf("req 0 (valid) failed: %v", summary.Results[0].Err)
	}
	if summary.Results[1].Err == nil {
		t.Errorf("req 1 (nil lease) should have failed")
	}
	if summary.Results[2].Err == nil {
		t.Errorf("req 2 (stale worker) should have failed")
	}

	// Verify step-1 succeeded on disk
	ptDisk, err := taskStore.Load(projectID)
	if err != nil {
		t.Fatalf("Load task failed: %v", err)
	}
	s1 := ptDisk.FindStep("step-1")
	if s1.Status != task.StepComplete {
		t.Errorf("step-1 status: expected complete, got %v", s1.Status)
	}

	// Clean up lease3 file handle
	_ = lease3.Release()
}

func TestBatchRelease_VerificationEvidenceEnforcement(t *testing.T) {
	swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
	defer cleanup()
	ctx := context.Background()

	projectID := "proj-batch-release-evidence"
	pt := task.NewTaskWithID(projectID, "Evidence Enforcement", "Verify downgrade on missing evidence")
	pt.Steps = []task.PlanStep{
		{
			ID:            "step-impl-unverified",
			Title:         "Implementation step without evidence",
			Status:        task.StepReady,
			AssignedAgent: "coding",
			Intent:        task.IntentImplementation,
			Evidence: task.StepEvidence{
				VerificationCmd: []string{"go", "test", "./pkg/unverified"},
			},
			MaxRetries: 3,
		},
		{
			ID:            "step-impl-verified",
			Title:         "Implementation step with evidence",
			Status:        task.StepReady,
			AssignedAgent: "coding",
			Intent:        task.IntentImplementation,
			Evidence: task.StepEvidence{
				VerificationCmd:  []string{"go", "test", "./pkg/verified"},
				ExecutedCmd:      "go",
				ExecutedArgs:     []string{"test", "./pkg/verified"},
				VerificationExit: 0,
			},
			MaxRetries: 3,
		},
		{
			ID:            "step-verif-unverified",
			Title:         "Verification step without evidence",
			Status:        task.StepReady,
			AssignedAgent: "verifier",
			Intent:        task.IntentVerification,
			Evidence: task.StepEvidence{
				VerificationCmd: []string{"go", "test", "./pkg/check"},
			},
			MaxRetries: 3,
		},
	}
	sw := NewSwarmState(projectID, 3)
	if err := swarmStore.CreateProject(ctx, pt, sw); err != nil {
		t.Fatalf("CreateProject failed: %v", err)
	}

	// Claim all 3 steps
	claimSummary, err := swarmStore.ClaimStepsBatch(ctx, projectID, []StepClaimRequest{
		{StepID: "step-impl-unverified", WorkerID: "worker-1", AgentType: "coding"},
		{StepID: "step-impl-verified", WorkerID: "worker-2", AgentType: "coding"},
		{StepID: "step-verif-unverified", WorkerID: "worker-3", AgentType: "verifier"},
	})
	if err != nil {
		t.Fatalf("ClaimStepsBatch failed: %v", err)
	}
	if claimSummary.ClaimedCount != 3 {
		t.Fatalf("expected 3 claimed, got %d", claimSummary.ClaimedCount)
	}

	// Release all 3 as StepComplete
	releaseReqs := []StepReleaseRequest{
		{Lease: claimSummary.Results[0].Lease, Outcome: task.StepComplete},
		{Lease: claimSummary.Results[1].Lease, Outcome: task.StepComplete},
		{Lease: claimSummary.Results[2].Lease, Outcome: task.StepComplete},
	}

	summary, err := swarmStore.ReleaseStepsBatch(ctx, projectID, releaseReqs)
	if err != nil {
		t.Fatalf("ReleaseStepsBatch failed: %v", err)
	}
	if summary.ReleasedCount != 3 {
		t.Fatalf("expected 3 released, got %d", summary.ReleasedCount)
	}

	// Results should reflect downgrades
	if summary.Results[0].Outcome != task.StepFailed {
		t.Errorf("step-impl-unverified: expected outcome StepFailed, got %v", summary.Results[0].Outcome)
	}
	if summary.Results[1].Outcome != task.StepComplete {
		t.Errorf("step-impl-verified: expected outcome StepComplete, got %v", summary.Results[1].Outcome)
	}
	if summary.Results[2].Outcome != task.StepFailed {
		t.Errorf("step-verif-unverified: expected outcome StepFailed, got %v", summary.Results[2].Outcome)
	}

	// Verify disk state
	ptDisk, err := taskStore.Load(projectID)
	if err != nil {
		t.Fatalf("Load task failed: %v", err)
	}

	s1 := ptDisk.FindStep("step-impl-unverified")
	// Since RetryCount (1) < MaxRetries (3), failed step resets to StepReady for retry
	if s1.Status != task.StepReady {
		t.Errorf("step-impl-unverified status on disk: expected StepReady, got %v", s1.Status)
	}

	s2 := ptDisk.FindStep("step-impl-verified")
	if s2.Status != task.StepComplete {
		t.Errorf("step-impl-verified status on disk: expected StepComplete, got %v", s2.Status)
	}

	s3 := ptDisk.FindStep("step-verif-unverified")
	if s3.Status != task.StepReady {
		t.Errorf("step-verif-unverified status on disk: expected StepReady, got %v", s3.Status)
	}
}

func TestPause_RepeatedPauseResumeDoesNotExhaustRetries(t *testing.T) {
	swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
	defer cleanup()
	ctx := context.Background()

	projectID := "proj-pause-retry-test"
	pt := task.NewTaskWithID(projectID, "Pause Retry Test", "Verify pause does not consume retries")
	pt.Steps = []task.PlanStep{
		{ID: "step-pause-1", Title: "Pauseable Step", Status: task.StepReady, AssignedAgent: "coding", MaxRetries: 3},
	}
	sw := NewSwarmState(projectID, 2)
	if err := swarmStore.CreateProject(ctx, pt, sw); err != nil {
		t.Fatalf("CreateProject failed: %v", err)
	}

	// Run 10 consecutive pause-resume cycles
	const cycles = 10
	for cycle := 1; cycle <= cycles; cycle++ {
		// 1. Claim step
		claimSummary, err := swarmStore.ClaimStepsBatch(ctx, projectID, []StepClaimRequest{
			{StepID: "step-pause-1", WorkerID: "worker-pause", AgentType: "coding"},
		})
		if err != nil {
			t.Fatalf("cycle %d: ClaimStepsBatch failed: %v", cycle, err)
		}
		if claimSummary.ClaimedCount != 1 {
			t.Fatalf("cycle %d: expected 1 claimed, got %d", cycle, claimSummary.ClaimedCount)
		}
		lease := claimSummary.Results[0].Lease

		// Verify that claiming incremented RetryCount to 1
		ptMid, err := taskStore.Load(projectID)
		if err != nil {
			t.Fatalf("cycle %d: Load task failed: %v", cycle, err)
		}
		stMid := ptMid.FindStep("step-pause-1")
		if stMid.RetryCount != 1 {
			t.Fatalf("cycle %d: expected RetryCount=1 while running, got %d", cycle, stMid.RetryCount)
		}

		// 2. Release with operator pause
		relSummary, err := swarmStore.ReleaseStepsBatch(ctx, projectID, []StepReleaseRequest{
			{
				Lease:       lease,
				Outcome:     task.StepReady,
				StepOutcome: StepOutcomePaused,
				Cause:       CauseOperatorPause,
				ErrReason:   "step execution paused by operator",
			},
		})
		if err != nil {
			t.Fatalf("cycle %d: ReleaseStepsBatch failed: %v", cycle, err)
		}
		if relSummary.ReleasedCount != 1 {
			t.Fatalf("cycle %d: expected 1 released, got %d", cycle, relSummary.ReleasedCount)
		}

		// 3. Verify step state on disk: RetryCount must be reset to 0 and Status must be StepReady
		ptDisk, err := taskStore.Load(projectID)
		if err != nil {
			t.Fatalf("cycle %d: Load task after release failed: %v", cycle, err)
		}
		stDisk := ptDisk.FindStep("step-pause-1")
		if stDisk.Status != task.StepReady {
			t.Fatalf("cycle %d: expected StepReady, got %v", cycle, stDisk.Status)
		}
		if stDisk.RetryCount != 0 {
			t.Fatalf("cycle %d: expected RetryCount=0 (preserved), got %d", cycle, stDisk.RetryCount)
		}

		// Verify assignment record marked AssignmentPaused
		swDisk, err := swarmStore.LoadSwarm(projectID)
		if err != nil {
			t.Fatalf("cycle %d: LoadSwarm failed: %v", cycle, err)
		}
		lastAsgn := swDisk.Assignments[len(swDisk.Assignments)-1]
		if lastAsgn.Status != AssignmentPaused {
			t.Fatalf("cycle %d: expected assignment status AssignmentPaused, got %v", cycle, lastAsgn.Status)
		}
	}

	// Now verify contrast: genuine crashes DO consume retries and eventually block
	for crash := 1; crash <= 3; crash++ {
		claimSummary, err := swarmStore.ClaimStepsBatch(ctx, projectID, []StepClaimRequest{
			{StepID: "step-pause-1", WorkerID: "worker-crash", AgentType: "coding"},
		})
		if err != nil {
			t.Fatalf("crash %d: ClaimStepsBatch failed: %v", crash, err)
		}
		lease := claimSummary.Results[0].Lease

		// Release with genuine failure
		_, err = swarmStore.ReleaseStepsBatch(ctx, projectID, []StepReleaseRequest{
			{
				Lease:     lease,
				Outcome:   task.StepFailed,
				ErrReason: "syntax error: compilation failed",
			},
		})
		if err != nil {
			t.Fatalf("crash %d: ReleaseStepsBatch failed: %v", crash, err)
		}
	}

	// After 3 genuine failures, step should now be StepBlocked
	ptFinal, err := taskStore.Load(projectID)
	if err != nil {
		t.Fatalf("Load task final failed: %v", err)
	}
	stFinal := ptFinal.FindStep("step-pause-1")
	if stFinal.Status != task.StepBlocked {
		t.Errorf("expected StepBlocked after 3 genuine crashes, got status=%v", stFinal.Status)
	}
	if stFinal.RetryCount != 3 {
		t.Errorf("expected RetryCount=3 after 3 crashes, got %d", stFinal.RetryCount)
	}
}

func TestPathsCollide_Semantics(t *testing.T) {
	tests := []struct {
		name     string
		pathA    string
		pathB    string
		expected bool
	}{
		// Root and empty matches
		{"empty pathA", "", "pkg/auth/token.go", true},
		{"empty pathB", "pkg/auth/token.go", "", true},
		{"dot root pathA", ".", "pkg/auth/token.go", true},
		{"dot root pathB", "pkg/auth/token.go", ".", true},

		// Exact matches
		{"exact match file", "pkg/auth/token.go", "pkg/auth/token.go", true},
		{"exact match dir", "pkg/auth", "pkg/auth", true},

		// Parent-child directory containment
		{"parent dir vs file", "pkg/auth", "pkg/auth/token.go", true},
		{"file vs parent dir", "pkg/auth/token.go", "pkg/auth", true},
		{"root dir vs deep file", "pkg", "pkg/auth/token.go", true},
		{"deep file vs root dir", "pkg/auth/token.go", "pkg", true},

		// Disjoint siblings
		{"sibling files same dir", "pkg/auth/token.go", "pkg/auth/user.go", false},
		{"sibling directories", "pkg/auth", "pkg/billing", false},
		{"sibling files different dirs", "pkg/auth/token.go", "pkg/billing/invoice.go", false},

		// File prefix vs directory (intentional scope semantics)
		// token.go is a file; token/ is a directory. Modifying token.go does not collide with token/v2.go.
		{"file prefix of directory", "pkg/auth/token.go", "pkg/auth/token/v2.go", false},
		{"directory of file prefix", "pkg/auth/token/v2.go", "pkg/auth/token.go", false},

		// Sibling file with common prefix
		{"common prefix sibling files", "pkg/auth/token.go", "pkg/auth/tokens.go", false},
		{"common prefix directories", "pkg/auth", "pkg/authentication", false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := pathsCollide(tc.pathA, tc.pathB)
			if got != tc.expected {
				t.Errorf("pathsCollide(%q, %q) = %v; expected %v", tc.pathA, tc.pathB, got, tc.expected)
			}
		})
	}
}
