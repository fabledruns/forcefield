package swarm

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"forcefield/internal/task"
	"forcefield/internal/worker"
)

const (
	phase15ERecHelperEnv = "GO_WANT_PHASE15E_REC_HELPER"
	phase15ERecModeEnv   = "GO_PHASE15E_REC_MODE"
	phase15ERecSignalDir = "GO_PHASE15E_REC_SIGNAL_DIR"
)

// TestPhase15E_RecoveryHelperProcess is the real subprocess entrypoint used by
// all Phase 15E failure-recovery tests.
func TestPhase15E_RecoveryHelperProcess(t *testing.T) {
	if os.Getenv(phase15ERecHelperEnv) != "1" {
		return
	}
	mode := os.Getenv(phase15ERecModeEnv)
	signalDir := os.Getenv(phase15ERecSignalDir)

	err := worker.RunStdio(context.Background(), worker.StdioConfig{
		Stdin:  os.Stdin,
		Stdout: os.Stdout,
		Stderr: os.Stderr,
		PID:    os.Getpid(),
		Handler: func(ctx context.Context, f worker.FencingHeader, req worker.ExecutePayload) worker.ResultPayload {
			bc := worker.BrokerCallerFromContext(ctx)

			switch {
			case mode == "crash42" || strings.HasPrefix(req.StepID, "crash-"):
				if bc != nil {
					if resp, err := bc.CallBroker(ctx, worker.BrokerRequestPayload{Op: worker.BrokerOpStartRun}); err == nil && resp.OK {
						_, _ = bc.CallBroker(ctx, worker.BrokerRequestPayload{Op: worker.BrokerOpReserveTurn})
						evData, _ := json.Marshal(map[string]any{
							"step_id":     req.StepID,
							"discoveries": []string{fmt.Sprintf("pre-crash:%s:%s", f.WorkerID, f.RunID)},
						})
						_, _ = bc.CallBroker(ctx, worker.BrokerRequestPayload{Op: worker.BrokerOpRecordEvidence, Data: evData})
					}
				}
				fmt.Fprintf(os.Stderr, "PHASE15E_STDERR_MARKER:%s:%s:exit42\n", f.WorkerID, req.StepID)
				_ = os.Stderr.Sync()
				os.Exit(42)
				return worker.ResultPayload{}

			case mode == "active_ipc":
				if bc == nil {
					return worker.ResultPayload{StepID: req.StepID, Success: false, Error: "missing broker caller", ExitCode: 1}
				}
				if resp, err := bc.CallBroker(ctx, worker.BrokerRequestPayload{Op: worker.BrokerOpStartRun}); err != nil || !resp.OK {
					return worker.ResultPayload{StepID: req.StepID, Success: false, Error: "start_run failed", ExitCode: 2}
				}
				if resp, err := bc.CallBroker(ctx, worker.BrokerRequestPayload{Op: worker.BrokerOpReserveTurn}); err != nil || !resp.OK {
					return worker.ResultPayload{StepID: req.StepID, Success: false, Error: "reserve_turn failed", ExitCode: 3}
				}
				evData, _ := json.Marshal(map[string]any{
					"step_id":     req.StepID,
					"discoveries": []string{"ipc-active:" + req.StepID},
				})
				_, _ = bc.CallBroker(ctx, worker.BrokerRequestPayload{Op: worker.BrokerOpRecordEvidence, Data: evData})
				writeSignalFile(signalDir, "ready-"+req.StepID)

				// Keep issuing lightweight read-only broker RPCs until cancelled.
				for {
					select {
					case <-ctx.Done():
						return worker.ResultPayload{
							StepID:   req.StepID,
							Success:  false,
							Outcome:  string(StepOutcomePaused),
							Error:    "paused during active ipc",
							ExitCode: 0,
						}
					default:
						_, err := bc.CallBroker(ctx, worker.BrokerRequestPayload{Op: worker.BrokerOpLoadTask})
						if err != nil {
							return worker.ResultPayload{
								StepID:   req.StepID,
								Success:  false,
								Outcome:  string(StepOutcomePaused),
								Error:    "broker closed: " + err.Error(),
								ExitCode: 1,
							}
						}
					}
				}

			case mode == "kill_after_reserve":
				if bc == nil {
					return worker.ResultPayload{StepID: req.StepID, Success: false, Error: "missing broker caller", ExitCode: 1}
				}
				if resp, err := bc.CallBroker(ctx, worker.BrokerRequestPayload{Op: worker.BrokerOpStartRun}); err != nil || !resp.OK {
					return worker.ResultPayload{StepID: req.StepID, Success: false, Error: "start_run failed", ExitCode: 2}
				}
				rsvResp, err := bc.CallBroker(ctx, worker.BrokerRequestPayload{Op: worker.BrokerOpReserveTurn})
				if err != nil || !rsvResp.OK {
					return worker.ResultPayload{StepID: req.StepID, Success: false, Error: "reserve_turn failed", ExitCode: 3}
				}
				evData, _ := json.Marshal(map[string]any{
					"step_id":     req.StepID,
					"discoveries": []string{"reserved-before-kill"},
				})
				if resp, err := bc.CallBroker(ctx, worker.BrokerRequestPayload{Op: worker.BrokerOpRecordEvidence, Data: evData}); err != nil || !resp.OK {
					return worker.ResultPayload{StepID: req.StepID, Success: false, Error: "record_evidence failed", ExitCode: 4}
				}
				writeSignalFile(signalDir, "armed-"+req.StepID)
				// Block deterministically until parent kills this subprocess.
				<-ctx.Done()
				return worker.ResultPayload{StepID: req.StepID, Success: false, Error: "cancelled before kill", ExitCode: 1}

			case mode == "overload_retry":
				if bc == nil {
					return worker.ResultPayload{StepID: req.StepID, Success: false, Error: "missing broker caller", ExitCode: 1}
				}
				if resp, err := bc.CallBroker(ctx, worker.BrokerRequestPayload{Op: worker.BrokerOpLoadTask}); err != nil || !resp.OK {
					return worker.ResultPayload{StepID: req.StepID, Success: false, Error: "load_task failed: " + resp.Error, ExitCode: 2}
				}
				if resp, err := bc.CallBroker(ctx, worker.BrokerRequestPayload{Op: worker.BrokerOpStartRun}); err != nil || !resp.OK {
					return worker.ResultPayload{StepID: req.StepID, Success: false, Error: "start_run failed: " + resp.Error, ExitCode: 3}
				}
				rsvResp, err := bc.CallBroker(ctx, worker.BrokerRequestPayload{Op: worker.BrokerOpReserveTurn})
				if err != nil || !rsvResp.OK {
					return worker.ResultPayload{StepID: req.StepID, Success: false, Error: "reserve_turn failed: " + rsvResp.Error, ExitCode: 4}
				}
				var rsv struct {
					TurnIndex int `json:"turn_index"`
				}
				_ = json.Unmarshal(rsvResp.Data, &rsv)
				recData, _ := json.Marshal(map[string]any{
					"turn_index":        rsv.TurnIndex,
					"prompt_tokens":     10,
					"completion_tokens": 5,
					"duration_ms":       2,
				})
				if resp, err := bc.CallBroker(ctx, worker.BrokerRequestPayload{Op: worker.BrokerOpReconcileUsage, Data: recData}); err != nil || !resp.OK {
					return worker.ResultPayload{StepID: req.StepID, Success: false, Error: "reconcile_usage failed: " + resp.Error, ExitCode: 5}
				}
				finData, _ := json.Marshal(map[string]any{"outcome": "completed", "exit_code": 0, "summary": "overload-recovered"})
				if resp, err := bc.CallBroker(ctx, worker.BrokerRequestPayload{Op: worker.BrokerOpFinishRun, Data: finData}); err != nil || !resp.OK {
					return worker.ResultPayload{StepID: req.StepID, Success: false, Error: "finish_run failed: " + resp.Error, ExitCode: 6}
				}
				return worker.ResultPayload{StepID: req.StepID, Success: true, Summary: "overload-recovered", ExitCode: 0}

			default:
				if bc != nil {
					if resp, err := bc.CallBroker(ctx, worker.BrokerRequestPayload{Op: worker.BrokerOpLoadTask}); err != nil || !resp.OK {
						return worker.ResultPayload{StepID: req.StepID, Success: false, Error: "load_task failed: " + resp.Error, ExitCode: 2}
					}
					if resp, err := bc.CallBroker(ctx, worker.BrokerRequestPayload{Op: worker.BrokerOpStartRun}); err != nil || !resp.OK {
						return worker.ResultPayload{StepID: req.StepID, Success: false, Error: "start_run failed: " + resp.Error, ExitCode: 3}
					}
					rsvResp, err := bc.CallBroker(ctx, worker.BrokerRequestPayload{Op: worker.BrokerOpReserveTurn})
					if err != nil || !rsvResp.OK {
						return worker.ResultPayload{StepID: req.StepID, Success: false, Error: "reserve_turn failed: " + rsvResp.Error, ExitCode: 4}
					}
					var rsv struct {
						TurnIndex int `json:"turn_index"`
					}
					_ = json.Unmarshal(rsvResp.Data, &rsv)
					recData, _ := json.Marshal(map[string]any{
						"turn_index":        rsv.TurnIndex,
						"prompt_tokens":     15,
						"completion_tokens": 10,
						"duration_ms":       3,
					})
					if resp, err := bc.CallBroker(ctx, worker.BrokerRequestPayload{Op: worker.BrokerOpReconcileUsage, Data: recData}); err != nil || !resp.OK {
						return worker.ResultPayload{StepID: req.StepID, Success: false, Error: "reconcile_usage failed: " + resp.Error, ExitCode: 5}
					}
					evData, _ := json.Marshal(map[string]any{
						"step_id":     req.StepID,
						"discoveries": []string{fmt.Sprintf("completed:%s:%s", f.WorkerID, f.RunID)},
					})
					if resp, err := bc.CallBroker(ctx, worker.BrokerRequestPayload{Op: worker.BrokerOpRecordEvidence, Data: evData}); err != nil || !resp.OK {
						return worker.ResultPayload{StepID: req.StepID, Success: false, Error: "record_evidence failed: " + resp.Error, ExitCode: 6}
					}
					finData, _ := json.Marshal(map[string]any{"outcome": "completed", "exit_code": 0, "summary": "recovered-ok"})
					if resp, err := bc.CallBroker(ctx, worker.BrokerRequestPayload{Op: worker.BrokerOpFinishRun, Data: finData}); err != nil || !resp.OK {
						return worker.ResultPayload{StepID: req.StepID, Success: false, Error: "finish_run failed: " + resp.Error, ExitCode: 7}
					}
				}
				return worker.ResultPayload{StepID: req.StepID, Success: true, Summary: "ok", ExitCode: 0}
			}
		},
	})
	if err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

func writeSignalFile(dir, name string) {
	if dir == "" {
		return
	}
	_ = os.WriteFile(filepath.Join(dir, name), []byte("ready"), 0o600)
}

func waitForSignalFile(t *testing.T, dir, name string, timeout time.Duration) {
	t.Helper()
	path := filepath.Join(dir, name)
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		select {
		case <-ticker.C:
		case <-deadline.C:
			t.Fatalf("timed out after %v waiting for signal file %s", timeout, path)
		}
	}
}

func newPhase15ERecPool(t *testing.T, maxWorkers int, mode, signalDir string) *worker.Pool {
	t.Helper()
	env := append(os.Environ(),
		phase15ERecHelperEnv+"=1",
		phase15ERecModeEnv+"="+mode,
	)
	if signalDir != "" {
		env = append(env, phase15ERecSignalDir+"="+signalDir)
	}
	pool := worker.NewPool(worker.PoolConfig{
		MaxWorkers:    maxWorkers,
		PingInterval:  50 * time.Millisecond,
		ShutdownGrace: 500 * time.Millisecond,
		LaunchConfig: worker.LaunchConfig{
			BinaryPath:    os.Args[0],
			Args:          []string{"-test.run=TestPhase15E_RecoveryHelperProcess"},
			Env:           env,
			ShutdownGrace: 500 * time.Millisecond,
		},
	})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = pool.CloseAll(ctx)
	})
	return pool
}

func verifyPhase15ECleanup(t *testing.T, store *Store, projectID string, pool *worker.Pool, baselineGoroutines int) {
	t.Helper()
	if pool != nil && pool.ActiveCount() != 0 {
		t.Fatalf("cleanup failure: pool.ActiveCount() = %d, want 0", pool.ActiveCount())
	}
	if store != nil && store.TaskStore() != nil && projectID != "" {
		lockCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		dataLock, err := store.TaskStore().AcquireLock(lockCtx, projectID, task.LockOptions{Timeout: 2 * time.Second})
		if err != nil {
			t.Fatalf("cleanup failure: Tier 1 data lock appears stuck for %s: %v", projectID, err)
		}
		if err := dataLock.Release(); err != nil {
			t.Fatalf("cleanup failure: release Tier 1 data lock for %s: %v", projectID, err)
		}
	}
	if baselineGoroutines > 0 {
		after := waitForPhase15EGoroutines(baselineGoroutines, 3, 3*time.Second)
		if after > baselineGoroutines+3 {
			t.Fatalf("cleanup failure: goroutine leak baseline=%d after=%d delta=%d", baselineGoroutines, after, after-baselineGoroutines)
		}
	}
}

func waitForPhase15EGoroutines(baseline, maxDelta int, timeout time.Duration) int {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		cur := runtime.NumGoroutine()
		if cur <= baseline+maxDelta {
			return cur
		}
		select {
		case <-ticker.C:
			runtime.Gosched()
		case <-deadline.C:
			return cur
		}
	}
}

func verifyTaskJSONOnDisk(t *testing.T, store *Store, projectID string) *task.PersistentTask {
	t.Helper()
	path, err := store.TaskStore().TaskPath(projectID)
	if err != nil {
		t.Fatalf("TaskPath(%s): %v", projectID, err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", path, err)
	}
	if !json.Valid(raw) {
		t.Fatalf("%s is not valid JSON: %q", path, string(raw))
	}
	var parsed task.PersistentTask
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("unmarshal %s failed: %v", path, err)
	}
	if parsed.ID != projectID {
		t.Fatalf("task JSON ID = %q, want %q", parsed.ID, projectID)
	}
	return &parsed
}

// TestPhase15E_Recovery_CrashRestartStorm verifies repeated worker crashes
// (os.Exit(42)) across multiple steps and attempts:
//   - Parent detects exit cleanly without hanging.
//   - Stderr tail marker is captured (or reported if lost due to drain race).
//   - Tier 3 lease is NOT prematurely released by SubprocessWorker.ExecuteUnit.
//   - Replacement worker completes the step cleanly on retry.
//   - <projectID>.json stays valid JSON with accurate run records & evidence.
func TestPhase15E_Recovery_CrashRestartStorm(t *testing.T) {
	runtime.GC()
	baseline := runtime.NumGoroutine()

	taskStore := task.NewStore(t.TempDir())
	store := NewStore(taskStore)

	const projectID = "proj-15e-crash-storm"
	stepIDs := []string{"step-storm-1", "step-storm-2", "step-storm-3"}
	steps := make([]task.PlanStep, 0, len(stepIDs))
	for _, id := range stepIDs {
		steps = append(steps, task.PlanStep{
			ID:            id,
			Title:         "Storm step " + id,
			Intent:        task.IntentImplementation,
			Status:        task.StepReady,
			AssignedAgent: "coding",
			TargetFiles:   []string{id + ".go"},
		})
	}
	pt := task.NewTaskWithID(projectID, "Crash Restart Storm", "Verify recovery across repeated crashes")
	pt.Steps = steps
	swState := NewSwarmState(projectID, 2)
	if err := store.CreateProject(context.Background(), pt, swState); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	crashPool := newPhase15ERecPool(t, 2, "crash42", "")
	okPool := newPhase15ERecPool(t, 2, "ok", "")

	const crashesPerStep = 2
	var missingStderrCount int

	for _, stepID := range stepIDs {
		// Crash twice with separate replacement workers before succeeding on attempt 3.
		for attempt := 1; attempt <= crashesPerStep; attempt++ {
			workerID := fmt.Sprintf("worker-%s-crash-%d", stepID, attempt)
			lease, claimedTask, _, err := store.ClaimStep(context.Background(), projectID, stepID, workerID, "coding")
			if err != nil {
				t.Fatalf("ClaimStep(%s, %s): %v", stepID, workerID, err)
			}
			claimedStep := claimedTask.FindStep(stepID)
			sw := NewSubprocessWorker(workerID, "coding", store, crashPool, t.TempDir(), SubprocessWorkerConfig{
				HeartbeatInterval: 250 * time.Millisecond,
				CancelGrace:       300 * time.Millisecond,
				ShutdownGrace:     500 * time.Millisecond,
			})

			start := time.Now()
			res, execErr := sw.ExecuteUnit(context.Background(), claimedTask, claimedStep, lease)
			elapsed := time.Since(start)
			if elapsed > 5*time.Second {
				t.Fatalf("crash attempt hung: step=%s attempt=%d elapsed=%v", stepID, attempt, elapsed)
			}
			if execErr == nil {
				t.Fatalf("expected error on exit(42) crash: step=%s attempt=%d", stepID, attempt)
			}
			if res.StepOutcome != StepOutcomeFailed {
				t.Fatalf("expected StepOutcomeFailed, got %+v", res)
			}
			if !lease.IsValid() {
				t.Fatalf("commit-before-release violated: ExecuteUnit released lease on crash (step=%s attempt=%d)", stepID, attempt)
			}
			if crashPool.ActiveCount() != 0 {
				t.Fatalf("crashed worker not retired: active=%d", crashPool.ActiveCount())
			}

			marker := fmt.Sprintf("PHASE15E_STDERR_MARKER:%s:%s:exit42", workerID, stepID)
			if !strings.Contains(execErr.Error(), marker) {
				missingStderrCount++
				t.Logf("DIAGNOSTIC: stderr tail missing marker %q in error: %v", marker, execErr)
			}

			// Requeue step as StepReady so a replacement worker can retry it.
			if _, _, err := store.ReleaseStep(context.Background(), lease, task.StepReady, "worker exited 42; retrying"); err != nil {
				t.Fatalf("ReleaseStep(StepReady) after crash: %v", err)
			}
			if lease.IsValid() {
				t.Fatalf("lease still valid after ReleaseStep")
			}

			_ = verifyTaskJSONOnDisk(t, store, projectID)
		}

		// Now execute with a healthy replacement worker.
		retryWorkerID := fmt.Sprintf("worker-%s-ok", stepID)
		lease, claimedTask, _, err := store.ClaimStep(context.Background(), projectID, stepID, retryWorkerID, "coding")
		if err != nil {
			t.Fatalf("ClaimStep retry(%s): %v", stepID, err)
		}
		claimedStep := claimedTask.FindStep(stepID)
		sw := NewSubprocessWorker(retryWorkerID, "coding", store, okPool, t.TempDir(), SubprocessWorkerConfig{
			HeartbeatInterval: 250 * time.Millisecond,
			CancelGrace:       300 * time.Millisecond,
			ShutdownGrace:     500 * time.Millisecond,
		})
		res, execErr := sw.ExecuteUnit(context.Background(), claimedTask, claimedStep, lease)
		if execErr != nil {
			t.Fatalf("retry ExecuteUnit(%s): %v", stepID, execErr)
		}
		if res.StepOutcome != StepOutcomeCompleted {
			t.Fatalf("retry expected completed, got %+v", res)
		}
		if !lease.IsValid() {
			t.Fatalf("commit-before-release violated on healthy retry for %s", stepID)
		}
		if _, _, err := store.ReleaseStepWithResult(context.Background(), lease, res); err != nil {
			t.Fatalf("ReleaseStepWithResult(%s): %v", stepID, err)
		}
	}

	diskTask := verifyTaskJSONOnDisk(t, store, projectID)
	for _, stepID := range stepIDs {
		st := diskTask.FindStep(stepID)
		if st == nil {
			t.Fatalf("step %s missing from %s.json", stepID, projectID)
		}
		if st.Status != task.StepComplete {
			t.Fatalf("step %s status=%s, want %s", stepID, st.Status, task.StepComplete)
		}
		var preCrashCount, completedCount int
		for _, d := range st.Evidence.Discoveries {
			if strings.HasPrefix(d, "pre-crash:") {
				preCrashCount++
			}
			if strings.HasPrefix(d, "completed:") {
				completedCount++
			}
		}
		if preCrashCount != crashesPerStep {
			t.Fatalf("step %s pre-crash evidence count=%d, want %d (discoveries=%v)", stepID, preCrashCount, crashesPerStep, st.Evidence.Discoveries)
		}
		if completedCount != 1 {
			t.Fatalf("step %s completed evidence count=%d, want 1 (discoveries=%v)", stepID, completedCount, st.Evidence.Discoveries)
		}
	}
	if len(diskTask.Runs) != len(stepIDs)*(crashesPerStep+1) {
		t.Fatalf("diskTask.Runs count=%d, want %d", len(diskTask.Runs), len(stepIDs)*(crashesPerStep+1))
	}

	t.Logf("crash_storm summary: steps=%d crashes_per_step=%d total_runs=%d missing_stderr_markers=%d",
		len(stepIDs), crashesPerStep, len(diskTask.Runs), missingStderrCount)

	verifyPhase15ECleanup(t, store, projectID, crashPool, 0)
	verifyPhase15ECleanup(t, store, projectID, okPool, baseline)
}

// TestPhase15E_Recovery_ConcurrentShutdownDuringActiveIPC runs 4 concurrent
// subprocess workers actively issuing broker RPCs, then triggers simultaneous
// ErrPauseRequested context cancellation and Pool.CloseAll.
func TestPhase15E_Recovery_ConcurrentShutdownDuringActiveIPC(t *testing.T) {
	runtime.GC()
	baseline := runtime.NumGoroutine()

	const numWorkers = 4
	const projectID = "proj-15e-shutdown-ipc"
	signalDir := t.TempDir()

	taskStore := task.NewStore(t.TempDir())
	store := NewStore(taskStore)
	steps := make([]task.PlanStep, 0, numWorkers)
	for i := 0; i < numWorkers; i++ {
		steps = append(steps, task.PlanStep{
			ID:            fmt.Sprintf("step-ipc-%d", i),
			Title:         fmt.Sprintf("Active IPC %d", i),
			Intent:        task.IntentImplementation,
			Status:        task.StepReady,
			AssignedAgent: "coding",
			TargetFiles:   []string{fmt.Sprintf("ipc_%d.go", i)},
		})
	}
	pt := task.NewTaskWithID(projectID, "Concurrent Shutdown During IPC", "Verify deadlock-free teardown")
	pt.Steps = steps
	swState := NewSwarmState(projectID, numWorkers)
	if err := store.CreateProject(context.Background(), pt, swState); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	pool := newPhase15ERecPool(t, numWorkers, "active_ipc", signalDir)

	type workerResult struct {
		stepID string
		res    ExecutionResult
		err    error
		lease  *task.WorkerLease
	}
	results := make([]workerResult, numWorkers)
	ctx, cancel := context.WithCancelCause(context.Background())

	var wg sync.WaitGroup
	for i := 0; i < numWorkers; i++ {
		stepID := fmt.Sprintf("step-ipc-%d", i)
		workerID := fmt.Sprintf("worker-ipc-%d", i)
		lease, claimedTask, _, err := store.ClaimStep(context.Background(), projectID, stepID, workerID, "coding")
		if err != nil {
			t.Fatalf("ClaimStep(%s): %v", stepID, err)
		}
		claimedStep := claimedTask.FindStep(stepID)
		sw := NewSubprocessWorker(workerID, "coding", store, pool, t.TempDir(), SubprocessWorkerConfig{
			HeartbeatInterval: 200 * time.Millisecond,
			CancelGrace:       300 * time.Millisecond,
			ShutdownGrace:     500 * time.Millisecond,
		})
		wg.Add(1)
		go func(idx int, sID string, tsk *task.PersistentTask, st *task.PlanStep, l *task.WorkerLease, w *SubprocessWorker) {
			defer wg.Done()
			res, execErr := w.ExecuteUnit(ctx, tsk, st, l)
			results[idx] = workerResult{stepID: sID, res: res, err: execErr, lease: l}
		}(i, stepID, claimedTask, claimedStep, lease, sw)
	}

	// Deterministically wait until all 4 workers are actively issuing broker RPCs.
	for i := 0; i < numWorkers; i++ {
		waitForSignalFile(t, signalDir, fmt.Sprintf("ready-step-ipc-%d", i), 10*time.Second)
	}

	// Simultaneously cancel context with ErrPauseRequested and call Pool.CloseAll.
	shutdownStart := time.Now()
	var closeErr error
	var closeWG sync.WaitGroup
	closeWG.Add(1)
	go func() {
		defer closeWG.Done()
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer closeCancel()
		closeErr = pool.CloseAll(closeCtx)
	}()
	cancel(task.ErrPauseRequested)

	done := make(chan struct{})
	go func() {
		wg.Wait()
		closeWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("deadlock/hang detected during simultaneous ErrPauseRequested + Pool.CloseAll")
	}
	teardownDur := time.Since(shutdownStart)

	if closeErr != nil {
		t.Logf("DIAGNOSTIC: Pool.CloseAll returned: %v", closeErr)
	}

	// Release leases cleanly after teardown.
	for _, r := range results {
		if r.lease == nil {
			continue
		}
		if !r.lease.IsValid() {
			t.Fatalf("commit-before-release violated for %s during shutdown", r.stepID)
		}
		if _, _, err := store.ReleaseStep(context.Background(), r.lease, task.StepReady, "paused on shutdown"); err != nil {
			t.Fatalf("ReleaseStep(%s) after shutdown: %v", r.stepID, err)
		}
	}

	diskTask := verifyTaskJSONOnDisk(t, store, projectID)
	for i := 0; i < numWorkers; i++ {
		stepID := fmt.Sprintf("step-ipc-%d", i)
		st := diskTask.FindStep(stepID)
		if st == nil {
			t.Fatalf("step %s missing after shutdown", stepID)
		}
		if st.Status != task.StepReady {
			t.Fatalf("step %s status=%s, want %s", stepID, st.Status, task.StepReady)
		}
	}

	t.Logf("concurrent_shutdown completed in %v: workers=%d active=%d", teardownDur, numWorkers, pool.ActiveCount())
	verifyPhase15ECleanup(t, store, projectID, pool, baseline)
}

// TestPhase15E_Recovery_InterruptedBrokerAfterReserve verifies that killing a
// child subprocess mid-sequence after start_run + reserve_turn (before
// finish_run) leaves the interrupted run inspectable and consistent without
// corrupting another completed step in the same task.
func TestPhase15E_Recovery_InterruptedBrokerAfterReserve(t *testing.T) {
	runtime.GC()
	baseline := runtime.NumGoroutine()

	const projectID = "proj-15e-interrupted-broker"
	signalDir := t.TempDir()

	taskStore := task.NewStore(t.TempDir())
	store := NewStore(taskStore)
	pt := task.NewTaskWithID(projectID, "Interrupted Broker Recovery", "Partial task completion isolation")
	pt.Steps = []task.PlanStep{
		{
			ID:            "step-good",
			Title:         "Completed sibling step",
			Intent:        task.IntentImplementation,
			Status:        task.StepReady,
			AssignedAgent: "coding",
			TargetFiles:   []string{"good.go"},
		},
		{
			ID:            "step-kill",
			Title:         "Killed mid-broker step",
			Intent:        task.IntentImplementation,
			Status:        task.StepReady,
			AssignedAgent: "coding",
			TargetFiles:   []string{"kill.go"},
		},
	}
	swState := NewSwarmState(projectID, 2)
	if err := store.CreateProject(context.Background(), pt, swState); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	// Step 1 completes cleanly first.
	okPool := newPhase15ERecPool(t, 1, "ok", "")
	goodLease, goodTask, _, err := store.ClaimStep(context.Background(), projectID, "step-good", "worker-good", "coding")
	if err != nil {
		t.Fatalf("ClaimStep(step-good): %v", err)
	}
	goodSW := NewSubprocessWorker("worker-good", "coding", store, okPool, t.TempDir(), SubprocessWorkerConfig{
		HeartbeatInterval: 250 * time.Millisecond,
		CancelGrace:       300 * time.Millisecond,
		ShutdownGrace:     500 * time.Millisecond,
	})
	goodRes, goodErr := goodSW.ExecuteUnit(context.Background(), goodTask, goodTask.FindStep("step-good"), goodLease)
	if goodErr != nil || goodRes.StepOutcome != StepOutcomeCompleted {
		t.Fatalf("step-good failed: res=%+v err=%v", goodRes, goodErr)
	}
	if _, _, err := store.ReleaseStepWithResult(context.Background(), goodLease, goodRes); err != nil {
		t.Fatalf("ReleaseStepWithResult(step-good): %v", err)
	}

	// Step 2 starts a run, reserves a turn, records evidence, then is abruptly killed by parent.
	killPool := newPhase15ERecPool(t, 1, "kill_after_reserve", signalDir)
	killLease, killTask, _, err := store.ClaimStep(context.Background(), projectID, "step-kill", "worker-kill", "coding")
	if err != nil {
		t.Fatalf("ClaimStep(step-kill): %v", err)
	}
	poolKey := fmt.Sprintf("%s:%s:%s", "worker-kill", killLease.AssignmentID(), "step-kill")
	killSW := NewSubprocessWorker("worker-kill", "coding", store, killPool, t.TempDir(), SubprocessWorkerConfig{
		HeartbeatInterval: 250 * time.Millisecond,
		CancelGrace:       300 * time.Millisecond,
		ShutdownGrace:     500 * time.Millisecond,
	})

	execDone := make(chan struct {
		res ExecutionResult
		err error
	}, 1)
	go func() {
		res, execErr := killSW.ExecuteUnit(context.Background(), killTask, killTask.FindStep("step-kill"), killLease)
		execDone <- struct {
			res ExecutionResult
			err error
		}{res: res, err: execErr}
	}()

	waitForSignalFile(t, signalDir, "armed-step-kill", 10*time.Second)

	mw, ok := killPool.Get(poolKey)
	if !ok || mw == nil || mw.Cmd == nil || mw.Cmd.Process == nil {
		t.Fatalf("expected active subprocess registered under poolKey %q", poolKey)
	}
	if err := mw.Cmd.Process.Kill(); err != nil {
		t.Fatalf("Process.Kill: %v", err)
	}

	var killedOut struct {
		res ExecutionResult
		err error
	}
	select {
	case killedOut = <-execDone:
	case <-time.After(10 * time.Second):
		t.Fatal("ExecuteUnit hung after abrupt Process.Kill")
	}
	if killedOut.err == nil {
		t.Fatal("expected error after abrupt Process.Kill")
	}
	if !killLease.IsValid() {
		t.Fatal("commit-before-release violated after abrupt Process.Kill")
	}

	// Verify run record is present and interrupted cleanly, and sibling step is untouched.
	midTask := verifyTaskJSONOnDisk(t, store, projectID)
	goodStep := midTask.FindStep("step-good")
	if goodStep == nil || goodStep.Status != task.StepComplete {
		t.Fatalf("sibling completed step corrupted after kill: %+v", goodStep)
	}
	killStep := midTask.FindStep("step-kill")
	if killStep == nil {
		t.Fatal("step-kill missing from task store")
	}
	foundReserved := false
	for _, d := range killStep.Evidence.Discoveries {
		if d == "reserved-before-kill" {
			foundReserved = true
			break
		}
	}
	if !foundReserved {
		t.Fatalf("expected reserved-before-kill evidence persisted, got %v", killStep.Evidence.Discoveries)
	}

	// Release killed step lease back to StepReady.
	if _, _, err := store.ReleaseStep(context.Background(), killLease, task.StepReady, "killed after reserve_turn"); err != nil {
		t.Fatalf("ReleaseStep after kill: %v", err)
	}

	finalTask := verifyTaskJSONOnDisk(t, store, projectID)
	if len(finalTask.Runs) != 2 {
		t.Fatalf("expected 2 run records (1 completed, 1 interrupted), got %d", len(finalTask.Runs))
	}
	var goodRuns, unfinishedRuns int
	for _, r := range finalTask.Runs {
		if r.StartStepID == "step-good" && r.Outcome == task.RunCompleted {
			goodRuns++
		}
		if r.StartStepID == "step-kill" {
			unfinishedRuns++
			if r.TurnsReserved != 1 && r.TurnsUsed != 1 {
				t.Fatalf("expected killed run to reflect reserved turn, got turns_reserved=%d turns_used=%d run=%+v", r.TurnsReserved, r.TurnsUsed, r)
			}
		}
	}
	if goodRuns != 1 || unfinishedRuns != 1 {
		t.Fatalf("unexpected run records: good=%d kill=%d runs=%+v", goodRuns, unfinishedRuns, finalTask.Runs)
	}

	verifyPhase15ECleanup(t, store, projectID, okPool, 0)
	verifyPhase15ECleanup(t, store, projectID, killPool, baseline)
}

// TestPhase15E_Recovery_TemporaryOverloadRecovery simulates transient broker
// saturation / repeated failures and verifies that once load drops, subsequent
// workers execute and complete cleanly with zero residual errors.
func TestPhase15E_Recovery_TemporaryOverloadRecovery(t *testing.T) {
	runtime.GC()
	baseline := runtime.NumGoroutine()

	const projectID = "proj-15e-overload"
	const stepID = "step-overload-1"
	taskStore := task.NewStore(t.TempDir())
	store := NewStore(taskStore)

	pt := task.NewTaskWithID(projectID, "Overload Recovery", "Verify recovery after transient broker failures")
	pt.Steps = []task.PlanStep{
		{
			ID:            stepID,
			Title:         "Overload recovery step",
			Intent:        task.IntentImplementation,
			Status:        task.StepReady,
			AssignedAgent: "coding",
			TargetFiles:   []string{"overload.go"},
			MaxRetries:    4,
		},
	}
	swState := NewSwarmState(projectID, 2)
	if err := store.CreateProject(context.Background(), pt, swState); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	pool := newPhase15ERecPool(t, 2, "overload_retry", "")

	// Simulate transient broker overload by returning errors on the first 3 broker calls
	// (causing 3 consecutive worker failures), then clearing overload on attempt 4.
	var remainingFailures atomic.Int32
	remainingFailures.Store(3)
	var rejectedCalls atomic.Int32

	const overloadedAttempts = 4
	for attempt := 1; attempt <= overloadedAttempts; attempt++ {
		workerID := fmt.Sprintf("worker-overload-fail-%d", attempt)
		lease, claimedTask, _, err := store.ClaimStep(context.Background(), projectID, stepID, workerID, "coding")
		if err != nil {
			t.Fatalf("ClaimStep(%s): %v", workerID, err)
		}

		// Acquire directly via pool to inject the transient overloaded broker wrapper.
		parentNonce, err := worker.NewBootNonce()
		if err != nil {
			t.Fatalf("NewBootNonce: %v", err)
		}
		fencing := worker.FencingHeader{
			ProjectID:        projectID,
			WorkerID:         workerID,
			WorkerInstanceID: lease.WorkerInstanceID(),
			WorkerEpoch:      lease.WorkerEpoch(),
			AssignmentID:     lease.AssignmentID(),
			RunID:            lease.RunID(),
			PID:              os.Getpid(),
			BootNonce:        parentNonce,
			ParentBootNonce:  parentNonce,
		}
		poolKey := fmt.Sprintf("%s:%s:%s", workerID, lease.AssignmentID(), stepID)
		mw, err := pool.Acquire(context.Background(), poolKey, fencing, worker.HelloPayload{
			AgentType:    "coding",
			WorkspaceDir: t.TempDir(),
		})
		if err != nil {
			t.Fatalf("pool.Acquire: %v", err)
		}

		realHandler := NewTaskBrokerHandler(store.TaskStore(), lease, projectID, stepID)
		mw.Client.SetBrokerHandler(func(ctx context.Context, f worker.FencingHeader, req worker.BrokerRequestPayload) worker.BrokerResponsePayload {
			if remainingFailures.Load() > 0 {
				remainingFailures.Add(-1)
				rejectedCalls.Add(1)
				return worker.BrokerResponsePayload{
					OK:        false,
					ErrorCode: "broker_overloaded",
					Error:     "transient saturation",
				}
			}
			return realHandler(ctx, f, req)
		})

		res, execErr := mw.Client.ExecuteWithID(context.Background(), "overload-"+workerID, worker.ExecutePayload{
			StepID:       stepID,
			Title:        "Overload test",
			AgentType:    "coding",
			WorkspaceDir: t.TempDir(),
		})
		mw.Client.SetBrokerHandler(nil)
		shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = pool.Retire(shutCtx, poolKey, "attempt complete")
		cancel()

		if attempt <= 3 {
			if execErr == nil && res.Success {
				t.Fatalf("attempt %d unexpectedly succeeded while broker overloaded", attempt)
			}
			if _, _, err := store.ReleaseStep(context.Background(), lease, task.StepReady, "transient overload"); err != nil {
				t.Fatalf("ReleaseStep after overload attempt %d: %v", attempt, err)
			}
		} else {
			if execErr != nil {
				t.Fatalf("attempt %d failed after overload cleared: %v", attempt, execErr)
			}
			if !res.Success {
				t.Fatalf("attempt %d expected success after overload cleared, got %+v", attempt, res)
			}
			if _, _, err := store.ReleaseStep(context.Background(), lease, task.StepComplete, ""); err != nil {
				t.Fatalf("ReleaseStep(StepComplete) after overload cleared: %v", err)
			}
		}
		_ = claimedTask
	}

	if rejectedCalls.Load() != 3 {
		t.Fatalf("expected 3 transient overload rejections, got %d", rejectedCalls.Load())
	}

	// Now verify a subsequent healthy task runs through SubprocessWorker.ExecuteUnit with zero errors.
	const healthyProj = "proj-15e-post-overload"
	hStore, hTask, hStep, hLease := setupSwarmStepProject(t, healthyProj, "step-healthy", "worker-healthy")
	hSW := NewSubprocessWorker("worker-healthy", "coding", hStore, pool, t.TempDir(), SubprocessWorkerConfig{
		HeartbeatInterval: 250 * time.Millisecond,
		CancelGrace:       300 * time.Millisecond,
		ShutdownGrace:     500 * time.Millisecond,
	})
	hRes, hErr := hSW.ExecuteUnit(context.Background(), hTask, hStep, hLease)
	if hErr != nil || hRes.StepOutcome != StepOutcomeCompleted {
		t.Fatalf("post-overload ExecuteUnit failed: res=%+v err=%v", hRes, hErr)
	}
	if _, _, err := hStore.ReleaseStepWithResult(context.Background(), hLease, hRes); err != nil {
		t.Fatalf("post-overload ReleaseStepWithResult: %v", err)
	}

	diskTask := verifyTaskJSONOnDisk(t, store, projectID)
	st := diskTask.FindStep(stepID)
	if st == nil || st.Status != task.StepComplete {
		t.Fatalf("overloaded step did not reach StepComplete: %+v", st)
	}
	healthyDisk := verifyTaskJSONOnDisk(t, hStore, healthyProj)
	if healthyDisk.Usage.TotalTokens != 15 {
		t.Fatalf("healthy post-overload total_tokens=%d, want 15", healthyDisk.Usage.TotalTokens)
	}

	verifyPhase15ECleanup(t, store, projectID, pool, 0)
	verifyPhase15ECleanup(t, hStore, healthyProj, pool, baseline)
}
