package swarm

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"forcefield/internal/providers"
	"forcefield/internal/recovery"
	"forcefield/internal/runtime"
	"forcefield/internal/task"
	"forcefield/internal/tools"
)

type phase14ATeamBBlockingProvider struct {
	mu           sync.Mutex
	calls        int
	blockOnFirst bool
	startedCh    chan struct{}
	startOnce    sync.Once
}

func (p *phase14ATeamBBlockingProvider) StreamChat(ctx context.Context, _ []providers.Message, _ []tools.Definition) (<-chan providers.StreamEvent, error) {
	p.mu.Lock()
	p.calls++
	callNum := p.calls
	p.mu.Unlock()

	ch := make(chan providers.StreamEvent, 2)
	if p.blockOnFirst && callNum == 1 {
		p.startOnce.Do(func() {
			if p.startedCh != nil {
				close(p.startedCh)
			}
		})
		go func() {
			<-ctx.Done()
			close(ch)
		}()
		return ch, nil
	}

	ch <- providers.StreamEvent{Text: "step completed cleanly"}
	ch <- providers.StreamEvent{Done: true}
	close(ch)
	return ch, nil
}

func setupPhase14ATeamBWaitVerifyWorkspace(t *testing.T) string {
	t.Helper()
	wsDir := filepath.Join(t.TempDir(), "workspace")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatalf("mkdir workspace: %v", err)
	}

	goMod := "module phase14ateambverify\n\ngo 1.21\n"
	if err := os.WriteFile(filepath.Join(wsDir, "go.mod"), []byte(goMod), 0o600); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}

	program := `package main

import (
	"os"
	"time"
)

func main() {
	if _, err := os.Stat("pass.flag"); err == nil {
		return
	}
	_ = os.WriteFile("started.flag", []byte("started"), 0o600)
	time.Sleep(30 * time.Second)
}
`
	if err := os.WriteFile(filepath.Join(wsDir, "verify_wait.go"), []byte(program), 0o600); err != nil {
		t.Fatalf("write verify_wait.go: %v", err)
	}
	return wsDir
}

func waitForPhase14ATeamBFile(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for marker file %s", path)
}

func waitForPhase14ATeamBSignal(t *testing.T, ch <-chan struct{}, desc string, timeout time.Duration) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(timeout):
		t.Fatalf("timed out waiting for %s", desc)
	}
}

// TestPhase14A_TeamB_ErrorContainingPauseWordConsumesRetry verifies that an unrelated error
// whose message merely contains the substring "pause" (e.g. "upstream API rate limit paused")
// is NOT misclassified as an operator pause and MUST still consume a retry attempt.
func TestPhase14A_TeamB_ErrorContainingPauseWordConsumesRetry(t *testing.T) {
	t.Run("ReleaseStepsBatch_StepReadyWithPauseSubstringDoesNotRefundRetry", func(t *testing.T) {
		swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
		defer cleanup()
		ctx := context.Background()

		projectID := "proj-pause-word-release"
		pt := task.NewTaskWithID(projectID, "Pause Word Release", "Verify error text containing pause does not refund retry")
		pt.Steps = []task.PlanStep{
			{
				ID:            "step-1",
				Title:         "API Call Step",
				Intent:        task.IntentImplementation,
				Status:        task.StepReady,
				AssignedAgent: "coding",
				MaxRetries:    2,
			},
		}
		sw := NewSwarmState(projectID, 1)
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
			t.Fatalf("expected 1 claimed step, got %d", claimSummary.ClaimedCount)
		}
		lease := claimSummary.Results[0].Lease

		// Release with Outcome=StepReady and an unrelated error containing "paused",
		// while neither SwarmState nor PersistentTask is paused.
		relSummary, err := swarmStore.ReleaseStepsBatch(ctx, projectID, []StepReleaseRequest{
			{
				Lease:     lease,
				Outcome:   task.StepReady,
				ErrReason: "upstream API rate limit paused",
			},
		})
		if err != nil {
			t.Fatalf("ReleaseStepsBatch failed: %v", err)
		}
		if relSummary.ReleasedCount != 1 {
			t.Fatalf("expected 1 released step, got %d", relSummary.ReleasedCount)
		}

		ptDisk, err := taskStore.Load(projectID)
		if err != nil {
			t.Fatalf("Load task failed: %v", err)
		}
		st := ptDisk.FindStep("step-1")
		if st == nil {
			t.Fatal("step-1 missing on disk")
		}
		if st.RetryCount != 1 {
			t.Errorf("RetryCount = %d, want 1 (error containing 'pause' must NOT refund retry)", st.RetryCount)
		}

		swDisk, err := swarmStore.LoadSwarm(projectID)
		if err != nil {
			t.Fatalf("LoadSwarm failed: %v", err)
		}
		if len(swDisk.Assignments) != 1 {
			t.Fatalf("expected 1 assignment, got %d", len(swDisk.Assignments))
		}
		if swDisk.Assignments[0].Status == AssignmentPaused {
			t.Errorf("assignment status = %v, want non-paused failure status (AssignmentFailed)", swDisk.Assignments[0].Status)
		}
	})

	t.Run("ReconcileAbandoned_ErrorContainingPauseWordDoesNotRefundRetry", func(t *testing.T) {
		swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
		defer cleanup()
		ctx := context.Background()

		projectID := "proj-pause-word-reconcile"
		pt := task.NewTaskWithID(projectID, "Pause Word Reconcile", "Verify abandoned error containing pause does not refund retry")
		pt.Steps = []task.PlanStep{
			{
				ID:            "step-1",
				Title:         "Rate-limited step",
				Intent:        task.IntentImplementation,
				Status:        task.StepReady,
				AssignedAgent: "coding",
				MaxRetries:    1,
			},
		}
		sw := NewSwarmState(projectID, 1)
		if err := swarmStore.CreateProject(ctx, pt, sw); err != nil {
			t.Fatalf("CreateProject failed: %v", err)
		}

		lease, _, _, err := swarmStore.ClaimStep(ctx, projectID, "step-1", "worker-1", "coding")
		if err != nil {
			t.Fatalf("ClaimStep failed: %v", err)
		}

		// Record an unrelated error mentioning "paused" on the active assignment while project is running.
		swActive, err := swarmStore.LoadSwarm(projectID)
		if err != nil {
			t.Fatalf("LoadSwarm failed: %v", err)
		}
		swActive.Assignments[0].Error = "upstream API rate limit paused"
		if err := swarmStore.SaveSwarm(swActive); err != nil {
			t.Fatalf("SaveSwarm failed: %v", err)
		}

		// Simulate worker crash by releasing OS lease without calling ReleaseStep.
		_ = lease.Release()

		reclaimed, err := swarmStore.ReconcileAbandoned(ctx, projectID, 10*time.Second)
		if err != nil {
			t.Fatalf("ReconcileAbandoned failed: %v", err)
		}
		if len(reclaimed) != 1 || reclaimed[0] != "step-1" {
			t.Fatalf("expected step-1 reclaimed, got %v", reclaimed)
		}

		ptDisk, err := taskStore.Load(projectID)
		if err != nil {
			t.Fatalf("Load task failed: %v", err)
		}
		st := ptDisk.FindStep("step-1")
		if st == nil {
			t.Fatal("step-1 missing on disk")
		}
		if st.RetryCount != 1 {
			t.Errorf("RetryCount = %d, want 1 (error containing 'pause' must NOT refund retry)", st.RetryCount)
		}
		if st.Status != task.StepBlocked {
			t.Errorf("step status = %v, want StepBlocked (MaxRetries=1 exhausted)", st.Status)
		}

		swDisk, err := swarmStore.LoadSwarm(projectID)
		if err != nil {
			t.Fatalf("LoadSwarm failed: %v", err)
		}
		if swDisk.Assignments[0].Status != AssignmentAbandoned {
			t.Errorf("assignment status = %v, want AssignmentAbandoned", swDisk.Assignments[0].Status)
		}
	})
}

// TestPhase14A_TeamB_ExternalOrchestratorPauseConservesRetries verifies that calling orch.Pause
// while a worker is actively running a step with MaxRetries=1 conserves the retry budget
// (RetryCount=0, Status=StepReady, AssignmentPaused) and allows Resume to complete cleanly.
func TestPhase14A_TeamB_ExternalOrchestratorPauseConservesRetries(t *testing.T) {
	wsDir := filepath.Join(t.TempDir(), "workspace")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatalf("mkdir workspace: %v", err)
	}

	swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
	defer cleanup()

	startedCh := make(chan struct{})
	prov := &phase14ATeamBBlockingProvider{
		blockOnFirst: true,
		startedCh:    startedCh,
	}
	rf := func(agentType string) (*runtime.Runtime, error) {
		return runtime.NewTestRuntime(prov), nil
	}

	cfg := DefaultConfig()
	cfg.MaxConcurrency = 1
	cfg.MaxRetriesPerStep = 1
	orch := NewOrchestrator(swarmStore, wsDir, rf, cfg)

	steps := []task.PlanStep{
		{
			ID:            "step-1",
			Title:         "Long-running research step",
			Intent:        task.IntentResearch,
			Status:        task.StepReady,
			AssignedAgent: "research",
			MaxRetries:    1,
		},
	}
	pt, _, err := orch.CreateProject(context.Background(), "proj-ext-pause-retry", "External Pause Retry", "Verify external pause preserves retries", steps)
	if err != nil {
		t.Fatalf("CreateProject failed: %v", err)
	}

	type runResult struct {
		code int
		err  error
	}
	runDone := make(chan runResult, 1)
	go func() {
		code, runErr := orch.Run(context.Background(), pt.ID)
		runDone <- runResult{code: code, err: runErr}
	}()

	waitForPhase14ATeamBSignal(t, startedCh, "worker StreamChat start", 5*time.Second)

	if err := orch.Pause(context.Background(), pt.ID, "operator pause"); err != nil {
		t.Fatalf("orch.Pause failed: %v", err)
	}

	var res runResult
	select {
	case res = <-runDone:
	case <-time.After(10 * time.Second):
		t.Fatal("orch.Run timed out after external pause")
	}

	if res.code != recovery.ExitPaused || res.err != nil {
		t.Fatalf("orch.Run after external pause = (code=%d, err=%v), want (ExitPaused=%d, nil)", res.code, res.err, recovery.ExitPaused)
	}

	pausedTask, err := taskStore.Load(pt.ID)
	if err != nil {
		t.Fatalf("Load task failed: %v", err)
	}
	st := pausedTask.FindStep("step-1")
	if st == nil {
		t.Fatal("step-1 missing after pause")
	}
	if st.RetryCount != 0 {
		t.Errorf("step RetryCount = %d, want 0 (external pause must conserve retry)", st.RetryCount)
	}
	if st.Status != task.StepReady {
		t.Errorf("step status = %v, want StepReady (external pause must not block step)", st.Status)
	}

	pausedSwarm, err := swarmStore.LoadSwarm(pt.ID)
	if err != nil {
		t.Fatalf("LoadSwarm failed: %v", err)
	}
	if len(pausedSwarm.Assignments) == 0 {
		t.Fatal("expected at least 1 assignment record")
	}
	lastAsgn := pausedSwarm.Assignments[len(pausedSwarm.Assignments)-1]
	if lastAsgn.Status != AssignmentPaused {
		t.Errorf("assignment status = %v, want AssignmentPaused", lastAsgn.Status)
	}

	// Resuming after external pause must succeed and complete the step.
	resumeCtx, resumeCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer resumeCancel()
	resumeCode, resumeErr := orch.Resume(resumeCtx, pt.ID)
	if resumeErr != nil || resumeCode != recovery.ExitOK {
		t.Fatalf("orch.Resume failed: code=%d, err=%v (want ExitOK=0, nil)", resumeCode, resumeErr)
	}

	finalTask, err := taskStore.Load(pt.ID)
	if err != nil {
		t.Fatalf("Load final task failed: %v", err)
	}
	if finalTask.Status != task.TaskComplete {
		t.Errorf("final task status = %v, want TaskComplete", finalTask.Status)
	}
	if finalStep := finalTask.FindStep("step-1"); finalStep == nil || finalStep.Status != task.StepComplete {
		t.Errorf("final step-1 = %+v, want StepComplete", finalStep)
	}
}

// TestPhase14A_TeamB_PauseDuringVerificationConservesRetries verifies that pausing during an
// IntentVerification step (via ErrPauseRequested context cause or external orch.Pause) conserves
// retries, does not mark the verification step failed/blocked, and allows Resume to complete.
func TestPhase14A_TeamB_PauseDuringVerificationConservesRetries(t *testing.T) {
	cases := []struct {
		name     string
		external bool
	}{
		{name: "PauseCauseDuringVerification", external: false},
		{name: "ExternalOrchPauseDuringVerification", external: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wsDir := setupPhase14ATeamBWaitVerifyWorkspace(t)
			swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
			defer cleanup()

			rf := func(agentType string) (*runtime.Runtime, error) {
				return runtime.NewTestRuntime(&phase14ATeamBBlockingProvider{}), nil
			}

			cfg := DefaultConfig()
			cfg.MaxConcurrency = 1
			cfg.MaxRetriesPerStep = 1
			orch := NewOrchestrator(swarmStore, wsDir, rf, cfg)

			projectID := "proj-verify-pause"
			if tc.external {
				projectID = "proj-verify-ext-pause"
			}
			steps := []task.PlanStep{
				{
					ID:            "step-verify",
					Title:         "Integration Verification",
					Intent:        task.IntentVerification,
					Status:        task.StepReady,
					AssignedAgent: "devops",
					Evidence: task.StepEvidence{
						VerificationCmd: []string{"go", "run", "verify_wait.go"},
					},
					MaxRetries: 1,
				},
			}
			pt, _, err := orch.CreateProject(context.Background(), projectID, "Verify Pause", "Verify pause during IntentVerification", steps)
			if err != nil {
				t.Fatalf("CreateProject failed: %v", err)
			}

			runCtx, runCancelCause := context.WithCancelCause(context.Background())
			defer runCancelCause(nil)

			type runResult struct {
				code int
				err  error
			}
			runDone := make(chan runResult, 1)
			go func() {
				code, runErr := orch.Run(runCtx, pt.ID)
				runDone <- runResult{code: code, err: runErr}
			}()

			waitForPhase14ATeamBFile(t, filepath.Join(wsDir, "started.flag"), 15*time.Second)

			if tc.external {
				if err := orch.Pause(context.Background(), pt.ID, "operator pause during verification"); err != nil {
					t.Fatalf("orch.Pause failed: %v", err)
				}
			} else {
				runCancelCause(task.ErrPauseRequested)
			}

			var res runResult
			select {
			case res = <-runDone:
			case <-time.After(15 * time.Second):
				t.Fatal("orch.Run timed out after pause during verification")
			}

			if res.code != recovery.ExitPaused || res.err != nil {
				t.Fatalf("orch.Run after pause during verification = (code=%d, err=%v), want (ExitPaused=%d, nil)", res.code, res.err, recovery.ExitPaused)
			}

			pausedTask, err := taskStore.Load(pt.ID)
			if err != nil {
				t.Fatalf("Load task failed: %v", err)
			}
			st := pausedTask.FindStep("step-verify")
			if st == nil {
				t.Fatal("step-verify missing after pause")
			}
			if st.RetryCount != 0 {
				t.Errorf("step RetryCount = %d, want 0 (pause during verification must conserve retry)", st.RetryCount)
			}
			if st.Status != task.StepReady {
				t.Errorf("step status = %v, want StepReady (pause during verification must not mark failed/blocked)", st.Status)
			}

			pausedSwarm, err := swarmStore.LoadSwarm(pt.ID)
			if err != nil {
				t.Fatalf("LoadSwarm failed: %v", err)
			}
			if len(pausedSwarm.Assignments) == 0 {
				t.Fatal("expected at least 1 assignment record")
			}
			lastAsgn := pausedSwarm.Assignments[len(pausedSwarm.Assignments)-1]
			if lastAsgn.Status != AssignmentPaused {
				t.Errorf("assignment status = %v, want AssignmentPaused", lastAsgn.Status)
			}

			// Allow subsequent verification run on resume to pass immediately.
			if err := os.WriteFile(filepath.Join(wsDir, "pass.flag"), []byte("ok"), 0o600); err != nil {
				t.Fatalf("write pass.flag: %v", err)
			}

			resumeCtx, resumeCancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer resumeCancel()
			resumeCode, resumeErr := orch.Resume(resumeCtx, pt.ID)
			if resumeErr != nil || resumeCode != recovery.ExitOK {
				t.Fatalf("orch.Resume after verification pause failed: code=%d, err=%v", resumeCode, resumeErr)
			}

			finalTask, err := taskStore.Load(pt.ID)
			if err != nil {
				t.Fatalf("Load final task failed: %v", err)
			}
			if finalStep := finalTask.FindStep("step-verify"); finalStep == nil || finalStep.Status != task.StepComplete {
				t.Errorf("final step-verify = %+v, want StepComplete", finalStep)
			}
		})
	}
}

// TestPhase14A_TeamB_OperatorCancelDuringExecutionAndVerification verifies that non-pause
// cancellation (plain ctx cancel or orch.Cancel) during execution or verification preserves
// distinct cancelled/non-pause semantics rather than pausing or refunding retries.
func TestPhase14A_TeamB_OperatorCancelDuringExecutionAndVerification(t *testing.T) {
	t.Run("Execution_NonPauseContextCancel", func(t *testing.T) {
		wsDir := filepath.Join(t.TempDir(), "workspace")
		if err := os.MkdirAll(wsDir, 0o755); err != nil {
			t.Fatalf("mkdir workspace: %v", err)
		}
		swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
		defer cleanup()

		startedCh := make(chan struct{})
		prov := &phase14ATeamBBlockingProvider{
			blockOnFirst: true,
			startedCh:    startedCh,
		}
		rf := func(agentType string) (*runtime.Runtime, error) {
			return runtime.NewTestRuntime(prov), nil
		}

		cfg := DefaultConfig()
		cfg.MaxConcurrency = 1
		cfg.MaxRetriesPerStep = 1
		orch := NewOrchestrator(swarmStore, wsDir, rf, cfg)

		steps := []task.PlanStep{
			{
				ID:            "step-exec",
				Title:         "Execution Step",
				Intent:        task.IntentResearch,
				Status:        task.StepReady,
				AssignedAgent: "research",
				MaxRetries:    1,
			},
		}
		pt, _, err := orch.CreateProject(context.Background(), "proj-cancel-exec-ctx", "Cancel Exec Ctx", "Non-pause ctx cancel during execution", steps)
		if err != nil {
			t.Fatalf("CreateProject failed: %v", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		type runResult struct {
			code int
			err  error
		}
		runDone := make(chan runResult, 1)
		go func() {
			code, runErr := orch.Run(ctx, pt.ID)
			runDone <- runResult{code: code, err: runErr}
		}()

		waitForPhase14ATeamBSignal(t, startedCh, "worker StreamChat start", 5*time.Second)
		cancel()

		var res runResult
		select {
		case res = <-runDone:
		case <-time.After(10 * time.Second):
			t.Fatal("orch.Run timed out after context cancel")
		}

		if res.code == recovery.ExitPaused {
			t.Fatalf("non-pause context cancel must not return ExitPaused")
		}
		if res.code != recovery.ExitNeedsHuman {
			t.Errorf("exit code = %d, want ExitNeedsHuman (%d)", res.code, recovery.ExitNeedsHuman)
		}
		if !errors.Is(res.err, context.Canceled) {
			t.Errorf("err = %v, want context.Canceled", res.err)
		}

		loadedTask, err := taskStore.Load(pt.ID)
		if err != nil {
			t.Fatalf("Load task failed: %v", err)
		}
		if loadedTask.Status == task.TaskPaused {
			t.Errorf("task status must not be TaskPaused on non-pause cancel")
		}
		st := loadedTask.FindStep("step-exec")
		if st == nil {
			t.Fatal("step-exec missing")
		}
		if st.RetryCount != 1 {
			t.Errorf("RetryCount = %d, want 1 (non-pause cancel must not refund retry)", st.RetryCount)
		}

		loadedSwarm, err := swarmStore.LoadSwarm(pt.ID)
		if err != nil {
			t.Fatalf("LoadSwarm failed: %v", err)
		}
		if loadedSwarm.Status == SwarmPaused {
			t.Errorf("swarm status must not be SwarmPaused on non-pause cancel")
		}
		if len(loadedSwarm.Assignments) == 0 || loadedSwarm.Assignments[0].Status != AssignmentFailed {
			t.Errorf("assignment = %+v, want AssignmentFailed", loadedSwarm.Assignments)
		}
	})

	t.Run("Verification_NonPauseContextCancel", func(t *testing.T) {
		wsDir := setupPhase14ATeamBWaitVerifyWorkspace(t)
		swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
		defer cleanup()

		rf := func(agentType string) (*runtime.Runtime, error) {
			return runtime.NewTestRuntime(&phase14ATeamBBlockingProvider{}), nil
		}

		cfg := DefaultConfig()
		cfg.MaxConcurrency = 1
		cfg.MaxRetriesPerStep = 1
		orch := NewOrchestrator(swarmStore, wsDir, rf, cfg)

		steps := []task.PlanStep{
			{
				ID:            "step-verify",
				Title:         "Verification Step",
				Intent:        task.IntentVerification,
				Status:        task.StepReady,
				AssignedAgent: "devops",
				Evidence: task.StepEvidence{
					VerificationCmd: []string{"go", "run", "verify_wait.go"},
				},
				MaxRetries: 1,
			},
		}
		pt, _, err := orch.CreateProject(context.Background(), "proj-cancel-verify-ctx", "Cancel Verify Ctx", "Non-pause ctx cancel during verification", steps)
		if err != nil {
			t.Fatalf("CreateProject failed: %v", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		type runResult struct {
			code int
			err  error
		}
		runDone := make(chan runResult, 1)
		go func() {
			code, runErr := orch.Run(ctx, pt.ID)
			runDone <- runResult{code: code, err: runErr}
		}()

		waitForPhase14ATeamBFile(t, filepath.Join(wsDir, "started.flag"), 15*time.Second)
		cancel()

		var res runResult
		select {
		case res = <-runDone:
		case <-time.After(15 * time.Second):
			t.Fatal("orch.Run timed out after verification context cancel")
		}

		if res.code == recovery.ExitPaused {
			t.Fatalf("non-pause verification cancel must not return ExitPaused")
		}
		if res.code != recovery.ExitNeedsHuman {
			t.Errorf("exit code = %d, want ExitNeedsHuman (%d)", res.code, recovery.ExitNeedsHuman)
		}

		loadedTask, err := taskStore.Load(pt.ID)
		if err != nil {
			t.Fatalf("Load task failed: %v", err)
		}
		if loadedTask.Status == task.TaskPaused {
			t.Errorf("task status must not be TaskPaused")
		}
		st := loadedTask.FindStep("step-verify")
		if st == nil {
			t.Fatal("step-verify missing")
		}
		if st.RetryCount != 1 {
			t.Errorf("RetryCount = %d, want 1 (non-pause cancel must not refund retry)", st.RetryCount)
		}

		loadedSwarm, err := swarmStore.LoadSwarm(pt.ID)
		if err != nil {
			t.Fatalf("LoadSwarm failed: %v", err)
		}
		if loadedSwarm.Status == SwarmPaused {
			t.Errorf("swarm status must not be SwarmPaused")
		}
		if len(loadedSwarm.Assignments) == 0 || loadedSwarm.Assignments[0].Status != AssignmentFailed {
			t.Errorf("assignment = %+v, want AssignmentFailed", loadedSwarm.Assignments)
		}
	})

	t.Run("Execution_OrchCancel", func(t *testing.T) {
		wsDir := filepath.Join(t.TempDir(), "workspace")
		if err := os.MkdirAll(wsDir, 0o755); err != nil {
			t.Fatalf("mkdir workspace: %v", err)
		}
		swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
		defer cleanup()

		startedCh := make(chan struct{})
		prov := &phase14ATeamBBlockingProvider{
			blockOnFirst: true,
			startedCh:    startedCh,
		}
		rf := func(agentType string) (*runtime.Runtime, error) {
			return runtime.NewTestRuntime(prov), nil
		}

		cfg := DefaultConfig()
		cfg.MaxConcurrency = 1
		cfg.MaxRetriesPerStep = 1
		orch := NewOrchestrator(swarmStore, wsDir, rf, cfg)

		steps := []task.PlanStep{
			{
				ID:            "step-exec",
				Title:         "Execution Step",
				Intent:        task.IntentResearch,
				Status:        task.StepReady,
				AssignedAgent: "research",
				MaxRetries:    1,
			},
		}
		pt, _, err := orch.CreateProject(context.Background(), "proj-orch-cancel-exec", "Orch Cancel Exec", "orch.Cancel during execution", steps)
		if err != nil {
			t.Fatalf("CreateProject failed: %v", err)
		}

		type runResult struct {
			code int
			err  error
		}
		runDone := make(chan runResult, 1)
		go func() {
			code, runErr := orch.Run(context.Background(), pt.ID)
			runDone <- runResult{code: code, err: runErr}
		}()

		waitForPhase14ATeamBSignal(t, startedCh, "worker StreamChat start", 5*time.Second)
		if err := orch.Cancel(context.Background(), pt.ID, "operator cancelled execution"); err != nil {
			t.Fatalf("orch.Cancel failed: %v", err)
		}

		var res runResult
		select {
		case res = <-runDone:
		case <-time.After(10 * time.Second):
			t.Fatal("orch.Run timed out after orch.Cancel")
		}

		if res.code != recovery.ExitTerminal || res.err == nil {
			t.Fatalf("orch.Run after orch.Cancel = (code=%d, err=%v), want (ExitTerminal=%d, non-nil)", res.code, res.err, recovery.ExitTerminal)
		}

		loadedTask, err := taskStore.Load(pt.ID)
		if err != nil {
			t.Fatalf("Load task failed: %v", err)
		}
		if loadedTask.Status != task.TaskCancelled {
			t.Errorf("task status = %v, want TaskCancelled", loadedTask.Status)
		}
		st := loadedTask.FindStep("step-exec")
		if st == nil {
			t.Fatal("step-exec missing")
		}
		if st.RetryCount != 1 {
			t.Errorf("RetryCount = %d, want 1 (orch.Cancel must not refund retry)", st.RetryCount)
		}

		loadedSwarm, err := swarmStore.LoadSwarm(pt.ID)
		if err != nil {
			t.Fatalf("LoadSwarm failed: %v", err)
		}
		if loadedSwarm.Status != SwarmCancelled {
			t.Errorf("swarm status = %v, want SwarmCancelled", loadedSwarm.Status)
		}
		if len(loadedSwarm.Assignments) == 0 || loadedSwarm.Assignments[0].Status != AssignmentCancelled || loadedSwarm.Assignments[0].Cause != CauseOperatorCancel {
			t.Errorf("assignment = %+v, want AssignmentCancelled with CauseOperatorCancel", loadedSwarm.Assignments)
		}

		resumeCode, resumeErr := orch.Resume(context.Background(), pt.ID)
		if resumeCode != recovery.ExitTerminal || resumeErr == nil {
			t.Errorf("orch.Resume on cancelled project = (code=%d, err=%v), want (ExitTerminal=%d, non-nil)", resumeCode, resumeErr, recovery.ExitTerminal)
		}
	})

	t.Run("Verification_OrchCancel", func(t *testing.T) {
		wsDir := setupPhase14ATeamBWaitVerifyWorkspace(t)
		swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
		defer cleanup()

		rf := func(agentType string) (*runtime.Runtime, error) {
			return runtime.NewTestRuntime(&phase14ATeamBBlockingProvider{}), nil
		}

		cfg := DefaultConfig()
		cfg.MaxConcurrency = 1
		cfg.MaxRetriesPerStep = 1
		orch := NewOrchestrator(swarmStore, wsDir, rf, cfg)

		steps := []task.PlanStep{
			{
				ID:            "step-verify",
				Title:         "Verification Step",
				Intent:        task.IntentVerification,
				Status:        task.StepReady,
				AssignedAgent: "devops",
				Evidence: task.StepEvidence{
					VerificationCmd: []string{"go", "run", "verify_wait.go"},
				},
				MaxRetries: 1,
			},
		}
		pt, _, err := orch.CreateProject(context.Background(), "proj-orch-cancel-verify", "Orch Cancel Verify", "orch.Cancel during verification", steps)
		if err != nil {
			t.Fatalf("CreateProject failed: %v", err)
		}

		type runResult struct {
			code int
			err  error
		}
		runDone := make(chan runResult, 1)
		go func() {
			code, runErr := orch.Run(context.Background(), pt.ID)
			runDone <- runResult{code: code, err: runErr}
		}()

		waitForPhase14ATeamBFile(t, filepath.Join(wsDir, "started.flag"), 15*time.Second)
		if err := orch.Cancel(context.Background(), pt.ID, "operator cancelled verification"); err != nil {
			t.Fatalf("orch.Cancel failed: %v", err)
		}

		var res runResult
		select {
		case res = <-runDone:
		case <-time.After(15 * time.Second):
			t.Fatal("orch.Run timed out after orch.Cancel during verification")
		}

		if res.code != recovery.ExitTerminal || res.err == nil {
			t.Fatalf("orch.Run after orch.Cancel during verification = (code=%d, err=%v), want (ExitTerminal=%d, non-nil)", res.code, res.err, recovery.ExitTerminal)
		}

		loadedTask, err := taskStore.Load(pt.ID)
		if err != nil {
			t.Fatalf("Load task failed: %v", err)
		}
		if loadedTask.Status != task.TaskCancelled {
			t.Errorf("task status = %v, want TaskCancelled", loadedTask.Status)
		}
		st := loadedTask.FindStep("step-verify")
		if st == nil {
			t.Fatal("step-verify missing")
		}
		if st.RetryCount != 1 {
			t.Errorf("RetryCount = %d, want 1 (orch.Cancel must not refund retry)", st.RetryCount)
		}

		loadedSwarm, err := swarmStore.LoadSwarm(pt.ID)
		if err != nil {
			t.Fatalf("LoadSwarm failed: %v", err)
		}
		if loadedSwarm.Status != SwarmCancelled {
			t.Errorf("swarm status = %v, want SwarmCancelled", loadedSwarm.Status)
		}
		if len(loadedSwarm.Assignments) == 0 || loadedSwarm.Assignments[0].Status != AssignmentCancelled || loadedSwarm.Assignments[0].Cause != CauseOperatorCancel {
			t.Errorf("assignment = %+v, want AssignmentCancelled with CauseOperatorCancel", loadedSwarm.Assignments)
		}
	})
}
