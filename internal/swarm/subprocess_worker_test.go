package swarm

import (
	"context"
	"os"
	"testing"
	"time"

	"forcefield/internal/task"
	"forcefield/internal/worker"
)

func TestSwarmWorkerHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_SWARM_WORKER_HELPER") != "1" {
		return
	}
	err := worker.RunStdio(context.Background(), worker.StdioConfig{
		Stdin:  os.Stdin,
		Stdout: os.Stdout,
		Stderr: os.Stderr,
		PID:    os.Getpid(),
		Handler: func(ctx context.Context, f worker.FencingHeader, req worker.ExecutePayload) worker.ResultPayload {
			switch req.StepID {
			case "step-heartbeat":
				select {
				case <-time.After(180 * time.Millisecond):
					return worker.ResultPayload{StepID: req.StepID, Success: true, Summary: "hb-ok", ExitCode: 0}
				case <-ctx.Done():
					return worker.ResultPayload{StepID: req.StepID, Success: false, Error: "cancelled", ExitCode: 1}
				}
			case "step-cancel":
				if b := worker.BrokerCallerFromContext(ctx); b != nil {
					_, _ = b.CallBroker(ctx, worker.BrokerRequestPayload{Op: worker.BrokerOpStartRun})
				}
				<-ctx.Done()
				return worker.ResultPayload{StepID: req.StepID, Success: false, Error: "cancelled", ExitCode: 1}
			case "step-fail":
				return worker.ResultPayload{StepID: req.StepID, Success: false, Error: "intentional failure", ExitCode: 2}
			default:
				return worker.ResultPayload{StepID: req.StepID, Success: true, Summary: "ok", ExitCode: 0}
			}
		},
	})
	if err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

func newSwarmTestPool(t *testing.T) *worker.Pool {
	t.Helper()
	pool := worker.NewPool(worker.PoolConfig{
		MaxWorkers:    2,
		PingInterval:  40 * time.Millisecond,
		ShutdownGrace: 2 * time.Second,
		LaunchConfig: worker.LaunchConfig{
			BinaryPath:    os.Args[0],
			Args:          []string{"-test.run=TestSwarmWorkerHelperProcess"},
			Env:           append(os.Environ(), "GO_WANT_SWARM_WORKER_HELPER=1"),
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

func setupSwarmStepProject(t *testing.T, projID, stepID, workerID string) (*Store, *task.PersistentTask, *task.PlanStep, *task.WorkerLease) {
	t.Helper()
	taskStore := task.NewStore(t.TempDir())
	store := NewStore(taskStore)

	step := task.PlanStep{
		ID:            stepID,
		Title:         "Subprocess step",
		Intent:        task.IntentImplementation,
		Status:        task.StepReady,
		AssignedAgent: "coding",
		TargetFiles:   []string{"main.go"},
	}
	pt := task.NewTaskWithID(projID, "Subprocess Test", "Verify Phase 15C adapter")
	pt.Steps = []task.PlanStep{step}
	sw := NewSwarmState(pt.ID, 1)
	if err := store.CreateProject(context.Background(), pt, sw); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	lease, claimedTask, _, err := store.ClaimStep(context.Background(), pt.ID, step.ID, workerID, "coding")
	if err != nil {
		t.Fatalf("ClaimStep: %v", err)
	}
	t.Cleanup(func() {
		if lease.IsValid() {
			_ = lease.Release()
		}
	})
	claimedStep := claimedTask.FindStep(step.ID)
	return store, claimedTask, claimedStep, lease
}

func TestSubprocessWorker_RequiresValidLease(t *testing.T) {
	pool := newSwarmTestPool(t)
	sw := NewSubprocessWorker("worker-1", "coding", nil, pool, t.TempDir(), SubprocessWorkerConfig{})

	res, err := sw.ExecuteUnit(context.Background(), &task.PersistentTask{ID: "p1"}, &task.PlanStep{ID: "s1"}, nil)
	if err == nil {
		t.Fatal("expected error when lease is nil")
	}
	if res.Cause != CauseInvalidLease || res.StepOutcome != StepOutcomeFailed {
		t.Fatalf("unexpected result for nil lease: %+v", res)
	}
	if pool.ActiveCount() != 0 {
		t.Fatalf("pool must not launch worker on invalid lease, active=%d", pool.ActiveCount())
	}
}

func TestSubprocessWorker_ExecutePingHeartbeatAndNoPrematureRelease(t *testing.T) {
	pool := newSwarmTestPool(t)
	store, pt, step, lease := setupSwarmStepProject(t, "proj-sub-hb", "step-heartbeat", "worker-hb")

	swBefore, err := store.LoadSwarm(pt.ID)
	if err != nil {
		t.Fatalf("LoadSwarm before: %v", err)
	}
	var hbBefore time.Time
	if rec, ok := swBefore.Workers["worker-hb"]; ok {
		hbBefore = rec.LastHeartbeat
	}

	// Small delay so a successful ping-backed heartbeat strictly advances LastHeartbeat.
	time.Sleep(25 * time.Millisecond)

	sw := NewSubprocessWorker("worker-hb", "coding", store, pool, t.TempDir(), SubprocessWorkerConfig{
		HeartbeatInterval: 40 * time.Millisecond,
		CancelGrace:       2 * time.Second,
		ShutdownGrace:     2 * time.Second,
	})

	res, err := sw.ExecuteUnit(context.Background(), pt, step, lease)
	if err != nil {
		t.Fatalf("ExecuteUnit: %v", err)
	}
	if res.StepOutcome != StepOutcomeCompleted || res.Cause != CauseCompleted || res.StepStatus != task.StepComplete {
		t.Fatalf("unexpected result: %+v", res)
	}
	if pool.ActiveCount() != 0 {
		t.Fatalf("expected worker retired after ExecuteUnit, active=%d", pool.ActiveCount())
	}

	// Commit-before-release: ExecuteUnit must NOT release the worker lease.
	if !lease.IsValid() {
		t.Fatal("ExecuteUnit prematurely invalidated/released caller's lease")
	}

	swAfter, err := store.LoadSwarm(pt.ID)
	if err != nil {
		t.Fatalf("LoadSwarm after: %v", err)
	}
	recAfter, ok := swAfter.Workers["worker-hb"]
	if !ok {
		t.Fatal("expected worker record in swarm state")
	}
	if !recAfter.LastHeartbeat.After(hbBefore) {
		t.Fatalf("expected ping-backed heartbeat to advance LastHeartbeat (before=%v, after=%v)", hbBefore, recAfter.LastHeartbeat)
	}
}

func TestSubprocessWorker_PauseAndCancelClassification(t *testing.T) {
	t.Run("pause", func(t *testing.T) {
		pool := newSwarmTestPool(t)
		store, pt, step, lease := setupSwarmStepProject(t, "proj-sub-pause", "step-cancel", "worker-p")

		sw := NewSubprocessWorker("worker-p", "coding", store, pool, t.TempDir(), SubprocessWorkerConfig{
			HeartbeatInterval: 50 * time.Millisecond,
			CancelGrace:       2 * time.Second,
			ShutdownGrace:     2 * time.Second,
		})

		ctx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)
		go func() {
			waitForStartedRun(t, store.TaskStore(), pt.ID, 5*time.Second)
			cancel(task.ErrPauseRequested)
		}()

		res, err := sw.ExecuteUnit(ctx, pt, step, lease)
		if err != nil {
			t.Fatalf("ExecuteUnit pause returned error: %v", err)
		}
		if res.StepOutcome != StepOutcomePaused || res.Cause != CauseOperatorPause || res.StepStatus != task.StepReady {
			t.Fatalf("unexpected pause result: %+v", res)
		}
		if !lease.IsValid() {
			t.Fatal("ExecuteUnit prematurely released lease on pause")
		}
	})

	t.Run("swarm cancel", func(t *testing.T) {
		pool := newSwarmTestPool(t)
		store, pt, step, lease := setupSwarmStepProject(t, "proj-sub-cancel", "step-cancel", "worker-c")

		sw := NewSubprocessWorker("worker-c", "coding", store, pool, t.TempDir(), SubprocessWorkerConfig{
			HeartbeatInterval: 50 * time.Millisecond,
			CancelGrace:       2 * time.Second,
			ShutdownGrace:     2 * time.Second,
		})

		ctx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)
		go func() {
			waitForStartedRun(t, store.TaskStore(), pt.ID, 5*time.Second)
			cancel(ErrSwarmCancelled)
		}()

		res, err := sw.ExecuteUnit(ctx, pt, step, lease)
		if err != nil {
			t.Fatalf("ExecuteUnit cancel returned error: %v", err)
		}
		if res.StepOutcome != StepOutcomeCancelled || res.Cause != CauseOperatorCancel || res.StepStatus != task.StepCancelled {
			t.Fatalf("unexpected cancel result: %+v", res)
		}
		if !lease.IsValid() {
			t.Fatal("ExecuteUnit prematurely released lease on cancel")
		}
	})
}

func waitForStartedRun(t *testing.T, ts *task.Store, taskID string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		pt, err := ts.Load(taskID)
		if err == nil && len(pt.Runs) > 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Errorf("timed out waiting for subprocess run to start for task %s", taskID)
}
