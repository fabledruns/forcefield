package swarm

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	goruntime "runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"forcefield/internal/providers"
	"forcefield/internal/recovery"
	"forcefield/internal/runtime"
	"forcefield/internal/task"
	"forcefield/internal/tools"
)

type reproBlockingProvider struct {
	startedOnce sync.Once
	started     chan struct{}
	allowFinish <-chan struct{}
	finished    chan struct{}
}

func (p *reproBlockingProvider) StreamChat(ctx context.Context, _ []providers.Message, _ []tools.Definition) (<-chan providers.StreamEvent, error) {
	if p.started != nil {
		p.startedOnce.Do(func() {
			close(p.started)
		})
	}
	ch := make(chan providers.StreamEvent, 2)
	go func() {
		if p.finished != nil {
			defer close(p.finished)
		}
		defer close(ch)
		if p.allowFinish != nil {
			select {
			case <-p.allowFinish:
			case <-ctx.Done():
				return
			}
		}
		ch <- providers.StreamEvent{Text: "done"}
		ch <- providers.StreamEvent{Done: true}
	}()
	return ch, nil
}

// TestPhase14A_TeamA_NoFalseSwarmBlockedWithPendingRelease reproduces the race where
// Worker 1 completes and causes the orchestrator to enter ReleaseStepsBatch (holding
// or waiting on the Tier 1 lock), while Worker 2 pushes its release request to
// releaseChan and exits activeWorkers before the next loop iteration drains releaseChan.
// On unpatched code, the orchestrator observes busyCount == 0 && len(readySteps) == 0
// and falsely marks the project SwarmBlocked / returns ExitNeedsHuman even though
// Worker 2's completion in releaseChan would unlock step-3.
func TestPhase14A_TeamA_NoFalseSwarmBlockedWithPendingRelease(t *testing.T) {
	wsDir := filepath.Join(t.TempDir(), "workspace")
	if err := os.MkdirAll(wsDir, 0755); err != nil {
		t.Fatal(err)
	}

	swarmStore, taskStore, cleanup := setupTestSwarmStore(t)
	defer cleanup()

	w1Started := make(chan struct{})
	w1AllowFinish := make(chan struct{})
	w1StreamDone := make(chan struct{})

	w2Started := make(chan struct{})
	w2AllowFinish := make(chan struct{})
	var w2Attempts atomic.Int32

	var step3Executed atomic.Bool

	runtimeFactory := func(agentType string) (*runtime.Runtime, error) {
		switch agentType {
		case "agent-1":
			return runtime.NewTestRuntime(&reproBlockingProvider{
				started:     w1Started,
				allowFinish: w1AllowFinish,
				finished:    w1StreamDone,
			}), nil
		case "agent-2":
			attempt := w2Attempts.Add(1)
			if attempt == 1 {
				close(w2Started)
				<-w2AllowFinish
				// Fail RuntimeFactory on attempt 1 so Worker 2 exits without needing Tier 1 lock
				// while the orchestrator is blocked in ReleaseStepsBatch for step-1.
				return nil, fmt.Errorf("transient worker 2 init failure")
			}
			return runtime.NewTestRuntime(&mockScriptedProvider{
				events: []providers.StreamEvent{{Text: "done on retry"}},
			}), nil
		case "agent-3":
			step3Executed.Store(true)
			return runtime.NewTestRuntime(&mockScriptedProvider{
				events: []providers.StreamEvent{{Text: "done"}},
			}), nil
		default:
			return runtime.NewTestRuntime(&mockScriptedProvider{
				events: []providers.StreamEvent{{Text: "done"}},
			}), nil
		}
	}

	cfg := DefaultConfig()
	cfg.MaxConcurrency = 3
	orch := NewOrchestrator(swarmStore, wsDir, runtimeFactory, cfg)

	steps := []task.PlanStep{
		{
			ID:            "step-1",
			Title:         "First Independent Step",
			Intent:        task.IntentImplementation,
			Status:        task.StepReady,
			AssignedAgent: "agent-1",
			TargetFiles:   []string{"pkg/one/a.go"},
			MaxRetries:    2,
		},
		{
			ID:            "step-2",
			Title:         "Second Independent Step",
			Intent:        task.IntentImplementation,
			Status:        task.StepReady,
			AssignedAgent: "agent-2",
			TargetFiles:   []string{"pkg/two/b.go"},
			MaxRetries:    2,
		},
		{
			ID:            "step-3",
			Title:         "Dependent Downstream Step",
			Intent:        task.IntentImplementation,
			Status:        task.StepPending,
			Dependencies:  []string{"step-1", "step-2"},
			AssignedAgent: "agent-3",
			TargetFiles:   []string{"pkg/three/c.go"},
			MaxRetries:    2,
		},
	}

	pt, _, err := orch.CreateProject(
		context.Background(),
		"proj-repro-pending-release",
		"Pending Release Repro",
		"Verify no false SwarmBlocked when releaseChan has pending completions",
		steps,
	)
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	runCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	type runResult struct {
		code int
		err  error
	}
	resCh := make(chan runResult, 1)
	go func() {
		code, runErr := orch.Run(runCtx, pt.ID)
		resCh <- runResult{code: code, err: runErr}
	}()

	// Wait until both Worker 1 and Worker 2 are active inside StreamChat.
	select {
	case <-w1Started:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for worker 1 to start")
	}
	select {
	case <-w2Started:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for worker 2 to start")
	}

	// Complete Worker 1, wait for FinishRun without sleeping, and immediately grab Tier 1 lock
	// so Orchestrator.Run blocks on AcquireLock inside ReleaseStepsBatch(step-1).
	// Wait: run up to 25 fast rounds if needed so the lock is grabbed before ReleaseStepsBatch
	// completes, deterministically catching Worker 2 exiting activeWorkers while step-1 releases.
	close(w1AllowFinish)
	select {
	case <-w1StreamDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for worker 1 stream to finish")
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		loaded, loadErr := taskStore.Load(pt.ID)
		if loadErr == nil && len(loaded.Runs) > 0 && !loaded.Runs[0].CompletedAt.IsZero() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for worker 1 FinishRun to commit")
		}
		goruntime.Gosched()
	}

	// Acquire Tier 1 lock so the orchestrator blocks inside ReleaseStepsBatch(step-1).
	lock, err := taskStore.AcquireLock(runCtx, pt.ID, task.LockOptions{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("AcquireLock: %v", err)
	}
	time.Sleep(100 * time.Millisecond)

	// Allow Worker 2 attempt 1 to fail RuntimeFactory, push step-2 to releaseChan, and exit
	// activeWorkers (busyCount == 0) while the orchestrator is still inside ReleaseStepsBatch(step-1).
	close(w2AllowFinish)
	time.Sleep(100 * time.Millisecond)

	if err := lock.Release(); err != nil {
		t.Fatalf("lock.Release: %v", err)
	}

	var res runResult
	select {
	case res = <-resCh:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for orch.Run to finish")
	}

	if res.err != nil {
		t.Fatalf("orch.Run failed (false SwarmBlocked): exitCode=%d, err=%v", res.code, res.err)
	}
	if res.code != recovery.ExitOK {
		t.Fatalf("exit code = %d, want ExitOK (%d)", res.code, recovery.ExitOK)
	}
	if !step3Executed.Load() {
		t.Fatal("expected dependent step-3 to execute after step-1 and step-2 completed")
	}

	finalTask, err := taskStore.Load(pt.ID)
	if err != nil {
		t.Fatalf("taskStore.Load: %v", err)
	}
	if finalTask.Status != task.TaskComplete {
		t.Fatalf("finalTask.Status = %v, want TaskComplete", finalTask.Status)
	}

	finalSwarm, err := swarmStore.LoadSwarm(pt.ID)
	if err != nil {
		t.Fatalf("swarmStore.LoadSwarm: %v", err)
	}
	if finalSwarm.Status != SwarmComplete {
		t.Fatalf("finalSwarm.Status = %v, want SwarmComplete", finalSwarm.Status)
	}
}

// TestPhase14A_TeamA_UnvalidatedMaxConcurrencyExceedingChannelCap reproduces the
// deadlock when NewOrchestrator accepts an unvalidated MaxConcurrency > 64 (exceeding
// the fixed releaseChan buffer capacity of 64) and Run's deferred cleanup calls
// workersWg.Wait() before draining releaseChan.
func TestPhase14A_TeamA_UnvalidatedMaxConcurrencyExceedingChannelCap(t *testing.T) {
	wsDir := filepath.Join(t.TempDir(), "workspace")
	if err := os.MkdirAll(wsDir, 0755); err != nil {
		t.Fatal(err)
	}

	swarmStore, _, cleanup := setupTestSwarmStore(t)
	defer cleanup()

	const numSteps = 80
	startedCh := make(chan struct{}, numSteps)
	allowFinish := make(chan struct{})

	runtimeFactory := func(agentType string) (*runtime.Runtime, error) {
		p := &reproBlockingProvider{
			allowFinish: allowFinish,
		}
		// Signal once per worker invocation when StreamChat runs.
		startedCh <- struct{}{}
		return runtime.NewTestRuntime(p), nil
	}

	cfg := DefaultConfig()
	cfg.MaxConcurrency = numSteps // Exceeds both SwarmConfig.Validate() (32) and releaseChan cap (64)
	orch := NewOrchestrator(swarmStore, wsDir, runtimeFactory, cfg)

	steps := make([]task.PlanStep, numSteps)
	for i := 0; i < numSteps; i++ {
		steps[i] = task.PlanStep{
			ID:            fmt.Sprintf("step-%d", i),
			Title:         fmt.Sprintf("Step %d", i),
			Intent:        task.IntentImplementation,
			Status:        task.StepReady,
			AssignedAgent: "coding",
			TargetFiles:   []string{fmt.Sprintf("pkg/file_%d.go", i)},
			MaxRetries:    2,
		}
	}

	pt, _, err := orch.CreateProject(
		context.Background(),
		"proj-repro-maxconc",
		"MaxConcurrency Repro",
		"Verify no deadlock when MaxConcurrency exceeds releaseChan capacity",
		steps,
	)
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	baselineGoroutines := goruntime.NumGoroutine()

	doneCh := make(chan struct{})
	go func() {
		_, _ = orch.Run(ctx, pt.ID)
		close(doneCh)
	}()

	// Wait for the first worker to start, then collect the concurrent dispatch wave
	// until either all numSteps start or the concurrency cap quiesces.
	started := 0
	select {
	case <-startedCh:
		started++
	case <-time.After(5 * time.Second):
		cancel()
		close(allowFinish)
		t.Fatal("timed out waiting for first worker to start")
	}

	idleTimer := time.NewTimer(250 * time.Millisecond)
	defer idleTimer.Stop()
	for started < numSteps {
		select {
		case <-startedCh:
			started++
			if !idleTimer.Stop() {
				select {
				case <-idleTimer.C:
				default:
				}
			}
			idleTimer.Reset(250 * time.Millisecond)
		case <-idleTimer.C:
			goto waveReady
		}
	}

waveReady:
	cancel()
	close(allowFinish)

	select {
	case <-doneCh:
	case <-time.After(3 * time.Second):
		t.Fatalf("orchestrator.Run deadlocked on shutdown with %d active workers (MaxConcurrency=%d exceeding releaseChan cap)", started, cfg.MaxConcurrency)
	}

	// Give goroutines a brief moment to finish unwinding.
	time.Sleep(100 * time.Millisecond)
	leakedGoroutines := goruntime.NumGoroutine() - baselineGoroutines
	if leakedGoroutines >= 8 {
		t.Fatalf("goroutine leak after shutdown: %d excess goroutines remaining", leakedGoroutines)
	}
}
