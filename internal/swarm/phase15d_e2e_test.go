package swarm

import (
	"context"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"forcefield/internal/task"
	"forcefield/internal/worker"
)

func TestPhase15DHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_PHASE15D_HELPER") != "1" {
		return
	}
	handler := worker.NewRuntimeExecuteHandler(func(agentType string) (worker.RuntimeStreamer, error) {
		return worker.RuntimeStreamerFunc(func(ctx context.Context, req worker.ExecutePayload) (<-chan worker.RuntimeEvent, error) {
			if req.StepID == "step-crash" {
				os.Exit(99)
			}
			ch := make(chan worker.RuntimeEvent, 4)
			ch <- worker.RuntimeEvent{Kind: worker.RuntimeEventText, Text: "completed:" + req.StepID}
			ch <- worker.RuntimeEvent{Kind: worker.RuntimeEventUsage, PromptTokens: 40, CompletionTokens: 10}
			ch <- worker.RuntimeEvent{Kind: worker.RuntimeEventTurnEnd}
			close(ch)
			return ch, nil
		}), nil
	})
	err := worker.RunStdio(context.Background(), worker.StdioConfig{
		Stdin:   os.Stdin,
		Stdout:  os.Stdout,
		Stderr:  os.Stderr,
		PID:     os.Getpid(),
		Handler: handler,
	})
	if err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

func newPhase15DPool(t *testing.T) *worker.Pool {
	t.Helper()
	pool := worker.NewPool(worker.PoolConfig{
		MaxWorkers:    4,
		PingInterval:  50 * time.Millisecond,
		ShutdownGrace: 2 * time.Second,
		LaunchConfig: worker.LaunchConfig{
			BinaryPath:    os.Args[0],
			Args:          []string{"-test.run=TestPhase15DHelperProcess"},
			Env:           append(os.Environ(), "GO_WANT_PHASE15D_HELPER=1"),
			ShutdownGrace: 2 * time.Second,
		},
	})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = pool.CloseAll(ctx)
	})
	return pool
}

func TestSubprocessWorker_NilTaskAndStepWithNilLeaseNoPanic(t *testing.T) {
	pool := newPhase15DPool(t)
	sw := NewSubprocessWorker("w-nil", "coding", nil, pool, t.TempDir(), SubprocessWorkerConfig{})
	res, err := sw.ExecuteUnit(context.Background(), nil, nil, nil)
	if err == nil || res.StepOutcome != StepOutcomeFailed {
		t.Fatalf("expected clean error without panic, got res=%+v err=%v", res, err)
	}
}

func TestPhase15D_ConcurrentSubprocessWorkersWithBrokerPersistence(t *testing.T) {
	taskStore := task.NewStore(t.TempDir())
	store := NewStore(taskStore)
	pool := newPhase15DPool(t)

	pt := task.NewTaskWithID("proj-15d-e2e", "Phase 15D E2E", "Concurrent subprocess execution with broker persistence")
	pt.Budget = task.TaskBudget{MaxRuns: 10, MaxTokens: 1000, MaxTurnsPerRun: 5}
	pt.Steps = []task.PlanStep{
		{ID: "step-a", Title: "Step A", Intent: task.IntentImplementation, Status: task.StepReady, AssignedAgent: "coding", TargetFiles: []string{"a.go"}},
		{ID: "step-b", Title: "Step B", Intent: task.IntentImplementation, Status: task.StepReady, AssignedAgent: "coding", TargetFiles: []string{"b.go"}},
	}
	swState := NewSwarmState(pt.ID, 2)
	if err := store.CreateProject(context.Background(), pt, swState); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, spec := range []struct {
		stepID   string
		workerID string
	}{
		{"step-a", "worker-a"},
		{"step-b", "worker-b"},
	} {
		wg.Add(1)
		go func(stepID, workerID string) {
			defer wg.Done()
			lease, claimedTask, _, err := store.ClaimStep(context.Background(), pt.ID, stepID, workerID, "coding")
			if err != nil {
				errs <- err
				return
			}
			step := claimedTask.FindStep(stepID)
			sw := NewSubprocessWorker(workerID, "coding", store, pool, t.TempDir(), SubprocessWorkerConfig{
				HeartbeatInterval: 40 * time.Millisecond,
				CancelGrace:       2 * time.Second,
				ShutdownGrace:     2 * time.Second,
			})
			res, execErr := sw.ExecuteUnit(context.Background(), claimedTask, step, lease)
			if execErr != nil {
				_, _, _ = store.ReleaseStepWithResult(context.Background(), lease, res)
				errs <- execErr
				return
			}
			if _, _, relErr := store.ReleaseStepWithResult(context.Background(), lease, res); relErr != nil {
				errs <- relErr
				return
			}
		}(spec.stepID, spec.workerID)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent worker failed: %v", err)
		}
	}

	if pool.ActiveCount() != 0 {
		t.Fatalf("expected all workers retired, active=%d", pool.ActiveCount())
	}

	loaded, err := taskStore.Load(pt.ID)
	if err != nil {
		t.Fatalf("Load task: %v", err)
	}
	if loaded.Usage.TotalRuns != 2 {
		t.Fatalf("TotalRuns = %d, want 2", loaded.Usage.TotalRuns)
	}
	if loaded.Usage.TotalTokens != 100 {
		t.Fatalf("TotalTokens = %d, want 100 (50 per worker)", loaded.Usage.TotalTokens)
	}
	for _, id := range []string{"step-a", "step-b"} {
		st := loaded.FindStep(id)
		if st == nil || st.Status != task.StepComplete {
			t.Fatalf("step %s status = %+v, want complete", id, st)
		}
	}
}

func TestPhase15D_WorkerCrashRecoveryAndBrokerFencingRejection(t *testing.T) {
	taskStore := task.NewStore(t.TempDir())
	store := NewStore(taskStore)
	pool := newPhase15DPool(t)

	pt := task.NewTaskWithID("proj-15d-crash", "Phase 15D Crash", "Verify crash leaves clean state")
	pt.Steps = []task.PlanStep{
		{ID: "step-crash", Title: "Crash Step", Intent: task.IntentImplementation, Status: task.StepReady, AssignedAgent: "coding", TargetFiles: []string{"c.go"}},
	}
	if err := store.CreateProject(context.Background(), pt, NewSwarmState(pt.ID, 1)); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	lease, claimedTask, _, err := store.ClaimStep(context.Background(), pt.ID, "step-crash", "worker-crash", "coding")
	if err != nil {
		t.Fatalf("ClaimStep: %v", err)
	}
	step := claimedTask.FindStep("step-crash")

	// Broker rejects stale fencing directly.
	broker := NewTaskBrokerHandler(taskStore, lease, pt.ID, step.ID)
	staleFencing := worker.FencingHeader{
		ProjectID:        pt.ID,
		WorkerID:         lease.WorkerID(),
		WorkerInstanceID: lease.WorkerInstanceID(),
		WorkerEpoch:      lease.WorkerEpoch() + 99,
		AssignmentID:     lease.AssignmentID(),
		RunID:            lease.RunID(),
		PID:              1,
		BootNonce:        "n1",
		ParentBootNonce:  "p1",
	}
	resp := broker(context.Background(), staleFencing, worker.BrokerRequestPayload{Op: worker.BrokerOpLoadTask})
	if resp.OK || resp.ErrorCode != "fencing_mismatch" {
		t.Fatalf("expected fencing_mismatch from broker, got %+v", resp)
	}

	sw := NewSubprocessWorker("worker-crash", "coding", store, pool, t.TempDir(), SubprocessWorkerConfig{
		HeartbeatInterval: 40 * time.Millisecond,
		CancelGrace:       2 * time.Second,
		ShutdownGrace:     2 * time.Second,
	})
	res, execErr := sw.ExecuteUnit(context.Background(), claimedTask, step, lease)
	if execErr == nil {
		t.Fatal("expected error when worker crashes")
	}
	if !strings.Contains(execErr.Error(), "closed") && !strings.Contains(execErr.Error(), "EOF") {
		t.Fatalf("unexpected crash error: %v", execErr)
	}
	if _, _, relErr := store.ReleaseStepWithResult(context.Background(), lease, res); relErr != nil {
		t.Fatalf("ReleaseStepWithResult after crash: %v", relErr)
	}

	if pool.ActiveCount() != 0 {
		t.Fatalf("expected crashed worker retired, active=%d", pool.ActiveCount())
	}
	loaded, err := taskStore.Load(pt.ID)
	if err != nil {
		t.Fatalf("Load task after crash: %v", err)
	}
	st := loaded.FindStep("step-crash")
	if st == nil || st.Status != task.StepReady || st.RetryCount != 1 || st.AssignedWorker != "" || st.ActiveAssignmentID != "" {
		t.Fatalf("expected step-crash cleanly reset to ready (retry 1) after crash release, got %+v", st)
	}
	if !strings.Contains(st.Error, "EOF") && !strings.Contains(st.Error, "closed") {
		t.Fatalf("expected crash error recorded on step, got %q", st.Error)
	}
}
