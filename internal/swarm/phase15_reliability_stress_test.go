package swarm

import (
	"context"
	"encoding/json"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"forcefield/internal/worker"
)

func TestPhase15ReliabilityHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_PHASE15_REL_HELPER") != "1" {
		return
	}
	if os.Getenv("GO_PHASE15_REL_MODE") == "ping_fail" {
		fr := worker.NewFrameReader(os.Stdin)
		fw := worker.NewFrameWriter(os.Stdout)
		var (
			bound     worker.FencingHeader
			execReqID string
			execStep  string
			pingCount int
		)
		for {
			env, err := fr.ReadEnvelope()
			if err != nil {
				os.Exit(0)
			}
			switch env.Type {
			case worker.MsgHello:
				bound = *env.Fencing
				bound.PID = os.Getpid()
				bound.BootNonce = "pingfail-nonce"
				f := bound
				resp, _ := worker.NewEnvelope(worker.MsgReady, env.RequestID, 0, &f, worker.ReadyPayload{Capabilities: []string{"stdio-v1"}})
				_, _ = fw.WriteEnvelope(resp)
			case worker.MsgExecute:
				p, err := env.DecodePayload()
				if err != nil {
					os.Exit(1)
				}
				execReqID = env.RequestID
				execStep = p.(worker.ExecutePayload).StepID
			case worker.MsgPing:
				pingCount++
				f := bound
				errResp, _ := worker.NewEnvelope(worker.MsgError, env.RequestID, 0, &f, worker.ErrorPayload{
					Code:    "ping_failed",
					Message: "simulated ping failure",
					Fatal:   false,
				})
				_, _ = fw.WriteEnvelope(errResp)
				if pingCount >= 3 && execReqID != "" {
					resResp, _ := worker.NewEnvelope(worker.MsgResult, execReqID, 0, &f, worker.ResultPayload{
						StepID:   execStep,
						Success:  true,
						Summary:  "completed-after-failed-pings",
						ExitCode: 0,
					})
					_, _ = fw.WriteEnvelope(resResp)
					execReqID = ""
				}
			case worker.MsgShutdown:
				f := bound
				ack, _ := worker.NewEnvelope(worker.MsgShutdownAck, env.RequestID, 0, &f, worker.ShutdownAckPayload{Reason: "shutdown"})
				_, _ = fw.WriteEnvelope(ack)
				os.Exit(0)
			}
		}
	}
	err := worker.RunStdio(context.Background(), worker.StdioConfig{
		Stdin:  os.Stdin,
		Stdout: os.Stdout,
		Stderr: os.Stderr,
		PID:    os.Getpid(),
		Handler: func(ctx context.Context, f worker.FencingHeader, req worker.ExecutePayload) worker.ResultPayload {
			bc := worker.BrokerCallerFromContext(ctx)
			switch req.StepID {
			case "step-ignore-cancel":
				// Intentionally ignore ctx.Done() until terminated by parent Shutdown/Kill.
				select {}
			case "step-broker-crash":
				if bc == nil {
					return worker.ResultPayload{StepID: req.StepID, Success: false, Error: "missing broker caller", ExitCode: 1}
				}
				if resp, err := bc.CallBroker(ctx, worker.BrokerRequestPayload{Op: worker.BrokerOpStartRun}); err != nil || !resp.OK {
					return worker.ResultPayload{StepID: req.StepID, Success: false, Error: "start_run failed", ExitCode: 2}
				}
				if resp, err := bc.CallBroker(ctx, worker.BrokerRequestPayload{Op: worker.BrokerOpReserveTurn}); err != nil || !resp.OK {
					return worker.ResultPayload{StepID: req.StepID, Success: false, Error: "reserve_turn failed", ExitCode: 3}
				}
				evData, _ := json.Marshal(map[string]any{"step_id": req.StepID, "discoveries": []string{"pre-crash-discovery"}})
				_, _ = bc.CallBroker(ctx, worker.BrokerRequestPayload{Op: worker.BrokerOpRecordEvidence, Data: evData})
				// Simulate sudden crash mid-step after partial broker persistence.
				os.Exit(73)
				return worker.ResultPayload{}
			case "step-broker-dup":
				if bc == nil {
					return worker.ResultPayload{StepID: req.StepID, Success: false, Error: "missing broker caller", ExitCode: 1}
				}
				if resp, err := bc.CallBroker(ctx, worker.BrokerRequestPayload{Op: worker.BrokerOpStartRun}); err != nil || !resp.OK {
					return worker.ResultPayload{StepID: req.StepID, Success: false, Error: "first start_run failed", ExitCode: 2}
				}
				// Second StartRun on same lease/run should fail gracefully or remain consistent without corrupting state.
				_, _ = bc.CallBroker(ctx, worker.BrokerRequestPayload{Op: worker.BrokerOpStartRun})
				finishData, _ := json.Marshal(map[string]any{"outcome": "completed", "exit_code": 0, "summary": "dup-ok"})
				if resp, err := bc.CallBroker(ctx, worker.BrokerRequestPayload{Op: worker.BrokerOpFinishRun, Data: finishData}); err != nil || !resp.OK {
					return worker.ResultPayload{StepID: req.StepID, Success: false, Error: "first finish_run failed", ExitCode: 4}
				}
				// Duplicate FinishRun should fail gracefully without corrupting state.
				_, _ = bc.CallBroker(ctx, worker.BrokerRequestPayload{Op: worker.BrokerOpFinishRun, Data: finishData})
				return worker.ResultPayload{StepID: req.StepID, Success: true, Summary: "dup-handled", ExitCode: 0}
			case "step-multi-op":
				if bc == nil {
					return worker.ResultPayload{StepID: req.StepID, Success: false, Error: "missing broker caller", ExitCode: 1}
				}
				if resp, err := bc.CallBroker(ctx, worker.BrokerRequestPayload{Op: worker.BrokerOpLoadTask}); err != nil || !resp.OK {
					return worker.ResultPayload{StepID: req.StepID, Success: false, Error: "load_task failed", ExitCode: 2}
				}
				if resp, err := bc.CallBroker(ctx, worker.BrokerRequestPayload{Op: worker.BrokerOpStartRun}); err != nil || !resp.OK {
					return worker.ResultPayload{StepID: req.StepID, Success: false, Error: "start_run failed", ExitCode: 3}
				}
				rsvResp, err := bc.CallBroker(ctx, worker.BrokerRequestPayload{Op: worker.BrokerOpReserveTurn})
				if err != nil || !rsvResp.OK {
					return worker.ResultPayload{StepID: req.StepID, Success: false, Error: "reserve_turn failed", ExitCode: 4}
				}
				var rsv struct {
					TurnIndex int `json:"turn_index"`
				}
				_ = json.Unmarshal(rsvResp.Data, &rsv)
				recData, _ := json.Marshal(map[string]any{
					"turn_index":        rsv.TurnIndex,
					"prompt_tokens":     12,
					"completion_tokens": 8,
					"duration_ms":       5,
				})
				if resp, err := bc.CallBroker(ctx, worker.BrokerRequestPayload{Op: worker.BrokerOpReconcileUsage, Data: recData}); err != nil || !resp.OK {
					return worker.ResultPayload{StepID: req.StepID, Success: false, Error: "reconcile_usage failed", ExitCode: 5}
				}
				evData, _ := json.Marshal(map[string]any{"step_id": req.StepID, "discoveries": []string{"multi-op-ok"}})
				if resp, err := bc.CallBroker(ctx, worker.BrokerRequestPayload{Op: worker.BrokerOpRecordEvidence, Data: evData}); err != nil || !resp.OK {
					return worker.ResultPayload{StepID: req.StepID, Success: false, Error: "record_evidence failed", ExitCode: 6}
				}
				finData, _ := json.Marshal(map[string]any{"outcome": "completed", "exit_code": 0, "summary": "multi-op-done"})
				if resp, err := bc.CallBroker(ctx, worker.BrokerRequestPayload{Op: worker.BrokerOpFinishRun, Data: finData}); err != nil || !resp.OK {
					return worker.ResultPayload{StepID: req.StepID, Success: false, Error: "finish_run failed", ExitCode: 7}
				}
				return worker.ResultPayload{StepID: req.StepID, Success: true, Summary: "multi-op-ok", ExitCode: 0}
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

func newPhase15RelPool(t *testing.T, maxWorkers int) *worker.Pool {
	t.Helper()
	pool := worker.NewPool(worker.PoolConfig{
		MaxWorkers:    maxWorkers,
		PingInterval:  30 * time.Millisecond,
		ShutdownGrace: 400 * time.Millisecond,
		LaunchConfig: worker.LaunchConfig{
			BinaryPath:    os.Args[0],
			Args:          []string{"-test.run=TestPhase15ReliabilityHelperProcess"},
			Env:           append(os.Environ(), "GO_WANT_PHASE15_REL_HELPER=1"),
			ShutdownGrace: 400 * time.Millisecond,
		},
	})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = pool.CloseAll(ctx)
	})
	return pool
}

func waitForSwarmGoroutines(t *testing.T, baseline, maxDelta int, timeout time.Duration) int {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		cur := runtime.NumGoroutine()
		if cur <= baseline+maxDelta {
			return cur
		}
		if time.Now().After(deadline) {
			return cur
		}
		runtime.Gosched()
		time.Sleep(5 * time.Millisecond)
	}
}

// TestPhase15_Reliability_WorkerFailingPingSkipsHeartbeat verifies that when
// a child worker responds with MsgError to MsgPing, SubprocessWorker never
// emits bogus store.Heartbeat updates.
func TestPhase15_Reliability_WorkerFailingPingSkipsHeartbeat(t *testing.T) {
	pool := worker.NewPool(worker.PoolConfig{
		MaxWorkers:    1,
		PingInterval:  30 * time.Millisecond,
		ShutdownGrace: 400 * time.Millisecond,
		LaunchConfig: worker.LaunchConfig{
			BinaryPath:    os.Args[0],
			Args:          []string{"-test.run=TestPhase15ReliabilityHelperProcess"},
			Env:           append(os.Environ(), "GO_WANT_PHASE15_REL_HELPER=1", "GO_PHASE15_REL_MODE=ping_fail"),
			ShutdownGrace: 400 * time.Millisecond,
		},
	})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = pool.CloseAll(ctx)
	})

	store, pt, step, lease := setupSwarmStepProject(t, "proj-rel-pingfail", "step-pingfail", "worker-pingfail")

	swBefore, err := store.LoadSwarm(pt.ID)
	if err != nil {
		t.Fatalf("LoadSwarm before: %v", err)
	}
	var hbBefore time.Time
	if rec, ok := swBefore.Workers["worker-pingfail"]; ok {
		hbBefore = rec.LastHeartbeat
	}

	sw := NewSubprocessWorker("worker-pingfail", "coding", store, pool, t.TempDir(), SubprocessWorkerConfig{
		HeartbeatInterval: 35 * time.Millisecond,
		CancelGrace:       300 * time.Millisecond,
		ShutdownGrace:     400 * time.Millisecond,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	res, err := sw.ExecuteUnit(ctx, pt, step, lease)
	if err != nil {
		t.Fatalf("ExecuteUnit: %v", err)
	}
	if res.StepOutcome != StepOutcomeCompleted {
		t.Fatalf("expected completed outcome after failed pings, got %+v", res)
	}
	if !lease.IsValid() {
		t.Fatal("ExecuteUnit prematurely released caller's lease")
	}
	if pool.ActiveCount() != 0 {
		t.Fatalf("expected worker retired after ExecuteUnit, active=%d", pool.ActiveCount())
	}

	swAfter, err := store.LoadSwarm(pt.ID)
	if err != nil {
		t.Fatalf("LoadSwarm after: %v", err)
	}
	var hbAfter time.Time
	if rec, ok := swAfter.Workers["worker-pingfail"]; ok {
		hbAfter = rec.LastHeartbeat
	}
	if !hbAfter.Equal(hbBefore) {
		t.Fatalf("store.Heartbeat was emitted despite failing pings: before=%v after=%v", hbBefore, hbAfter)
	}
	t.Logf("ping_fail verified: 3 failed pings emitted, LastHeartbeat unchanged (%v)", hbAfter)
}

// TestPhase15_Reliability_WorkerIgnoringCancelReturnsAfterGrace verifies that
// when a real worker subprocess ignores MsgCancel past CancelGrace,
// SubprocessWorker.ExecuteUnit returns cleanly without hanging, retires the
// unresponsive worker, and preserves the caller's lease.
func TestPhase15_Reliability_WorkerIgnoringCancelReturnsAfterGrace(t *testing.T) {
	pool := newPhase15RelPool(t, 2)
	store, pt, step, lease := setupSwarmStepProject(t, "proj-rel-nocancel", "step-ignore-cancel", "worker-nocancel")

	sw := NewSubprocessWorker("worker-nocancel", "coding", store, pool, t.TempDir(), SubprocessWorkerConfig{
		HeartbeatInterval: 200 * time.Millisecond,
		CancelGrace:       150 * time.Millisecond,
		ShutdownGrace:     300 * time.Millisecond,
	})

	ctx, cancel := context.WithCancel(context.Background())
	// Trigger cancellation shortly after ExecuteUnit begins.
	cancelTimer := time.AfterFunc(80*time.Millisecond, cancel)
	defer cancelTimer.Stop()

	start := time.Now()
	res, _ := sw.ExecuteUnit(ctx, pt, step, lease)
	elapsed := time.Since(start)

	if elapsed > 3*time.Second {
		t.Fatalf("ExecuteUnit hung past CancelGrace+ShutdownGrace: elapsed=%v", elapsed)
	}
	if pool.ActiveCount() != 0 {
		t.Fatalf("expected unresponsive worker retired, active=%d", pool.ActiveCount())
	}
	if !lease.IsValid() {
		t.Fatal("ExecuteUnit prematurely released caller's lease on cancel timeout")
	}
	if res.StepOutcome != StepOutcomeCancelled && res.StepOutcome != StepOutcomePaused && res.StepOutcome != StepOutcomeFailed {
		t.Fatalf("unexpected outcome for cancelled unresponsive worker: %+v", res)
	}
	t.Logf("ignore_cancel returned in %v, outcome=%s cause=%s active=%d lease_valid=%v",
		elapsed, res.StepOutcome, res.Cause, pool.ActiveCount(), lease.IsValid())
}

// TestPhase15_Reliability_BrokerTerminationAndCommitBeforeRelease verifies:
// 1. Worker crashing after partial broker persistence leaves Tier 1 state valid and loadable.
// 2. ExecuteUnit does NOT release the caller's Tier 3 lease (commit-before-release).
// 3. Duplicate StartRun/FinishRun broker calls are handled gracefully without state corruption.
func TestPhase15_Reliability_BrokerTerminationAndCommitBeforeRelease(t *testing.T) {
	t.Run("crash_after_partial_broker_persistence", func(t *testing.T) {
		pool := newPhase15RelPool(t, 2)
		store, pt, step, lease := setupSwarmStepProject(t, "proj-rel-brokercrash", "step-broker-crash", "worker-brokercrash")

		sw := NewSubprocessWorker("worker-brokercrash", "coding", store, pool, t.TempDir(), SubprocessWorkerConfig{
			HeartbeatInterval: 200 * time.Millisecond,
			CancelGrace:       300 * time.Millisecond,
			ShutdownGrace:     400 * time.Millisecond,
		})

		res, err := sw.ExecuteUnit(context.Background(), pt, step, lease)
		if err == nil {
			t.Fatal("expected error when worker crashed mid-step after broker persistence")
		}
		if res.StepOutcome != StepOutcomeFailed {
			t.Fatalf("expected failed outcome, got %+v", res)
		}
		if !lease.IsValid() {
			t.Fatal("commit-before-release violated: ExecuteUnit released caller's lease on crash")
		}
		if pool.ActiveCount() != 0 {
			t.Fatalf("expected crashed worker retired, active=%d", pool.ActiveCount())
		}

		// Verify Tier 1 task state is intact and loadable, with persisted evidence preserved.
		loaded, loadErr := store.TaskStore().Load(pt.ID)
		if loadErr != nil {
			t.Fatalf("Tier 1 task store corrupted after broker crash: %v", loadErr)
		}
		loadedStep := loaded.FindStep(step.ID)
		if loadedStep == nil {
			t.Fatalf("step %s missing after crash", step.ID)
		}
		foundDiscovery := false
		for _, d := range loadedStep.Evidence.Discoveries {
			if d == "pre-crash-discovery" {
				foundDiscovery = true
				break
			}
		}
		if !foundDiscovery {
			t.Fatalf("expected pre-crash-discovery in Tier 1 evidence, got %v", loadedStep.Evidence.Discoveries)
		}
	})

	t.Run("duplicate_broker_ops_stay_consistent", func(t *testing.T) {
		pool := newPhase15RelPool(t, 2)
		store, pt, step, lease := setupSwarmStepProject(t, "proj-rel-brokerdup", "step-broker-dup", "worker-brokerdup")

		sw := NewSubprocessWorker("worker-brokerdup", "coding", store, pool, t.TempDir(), SubprocessWorkerConfig{
			HeartbeatInterval: 200 * time.Millisecond,
			CancelGrace:       300 * time.Millisecond,
			ShutdownGrace:     400 * time.Millisecond,
		})

		res, err := sw.ExecuteUnit(context.Background(), pt, step, lease)
		if err != nil {
			t.Fatalf("ExecuteUnit dup: %v", err)
		}
		if res.StepOutcome != StepOutcomeCompleted {
			t.Fatalf("expected completed outcome, got %+v", res)
		}
		if !lease.IsValid() {
			t.Fatal("commit-before-release violated: ExecuteUnit released caller's lease")
		}

		loaded, loadErr := store.TaskStore().Load(pt.ID)
		if loadErr != nil {
			t.Fatalf("Tier 1 task store load failed after duplicate broker ops: %v", loadErr)
		}
		if loaded.ID != pt.ID || loaded.FindStep(step.ID) == nil {
			t.Fatalf("unexpected task state after duplicate broker ops: %+v", loaded)
		}
	})
}

// TestPhase15_Stress_RealisticMultiStepWorkload executes a realistic multi-step
// subprocess workload exercising full broker persistence sequences and records
// latency, throughput, and goroutine delta.
func TestPhase15_Stress_RealisticMultiStepWorkload(t *testing.T) {
	runtime.GC()
	baseline := runtime.NumGoroutine()

	const numSteps = 5
	const brokerOpsPerStep = 6 // load_task, start_run, reserve_turn, reconcile_usage, record_evidence, finish_run

	pool := newPhase15RelPool(t, 2)
	var totalLatency time.Duration
	startAll := time.Now()

	for i := 0; i < numSteps; i++ {
		projID := strings.Join([]string{"proj-rel-multi", string(rune('a' + i))}, "-")
		workerID := strings.Join([]string{"worker-multi", string(rune('a' + i))}, "-")
		store, pt, step, lease := setupSwarmStepProject(t, projID, "step-multi-op", workerID)

		sw := NewSubprocessWorker(workerID, "coding", store, pool, t.TempDir(), SubprocessWorkerConfig{
			HeartbeatInterval: 250 * time.Millisecond,
			CancelGrace:       400 * time.Millisecond,
			ShutdownGrace:     500 * time.Millisecond,
		})

		stepStart := time.Now()
		res, err := sw.ExecuteUnit(context.Background(), pt, step, lease)
		stepDur := time.Since(stepStart)
		totalLatency += stepDur

		if err != nil {
			t.Fatalf("step %d ExecuteUnit: %v", i, err)
		}
		if res.StepOutcome != StepOutcomeCompleted {
			t.Fatalf("step %d unexpected outcome: %+v", i, res)
		}
		if !lease.IsValid() {
			t.Fatalf("step %d ExecuteUnit prematurely released lease", i)
		}

		// Verify persisted usage and evidence.
		loaded, loadErr := store.TaskStore().Load(pt.ID)
		if loadErr != nil {
			t.Fatalf("step %d Load: %v", i, loadErr)
		}
		if loaded.Usage.TotalTokens != 20 {
			t.Fatalf("step %d total_tokens=%d, want 20", i, loaded.Usage.TotalTokens)
		}
		if err := lease.Release(); err != nil {
			t.Fatalf("step %d lease.Release: %v", i, err)
		}
	}

	wall := time.Since(startAll)
	avgLatency := totalLatency / numSteps
	stepsPerSec := float64(numSteps) / wall.Seconds()
	brokerOpsPerSec := float64(numSteps*brokerOpsPerStep) / wall.Seconds()

	if pool.ActiveCount() != 0 {
		t.Fatalf("expected zero lingering workers, active=%d", pool.ActiveCount())
	}

	after := waitForSwarmGoroutines(t, baseline, 2, 2*time.Second)
	t.Logf("steps=%d broker_ops=%d wall=%v avg_step_latency=%v throughput=%.2f steps/s (%.2f broker_ops/s) goroutines_before=%d goroutines_after=%d delta=%d",
		numSteps, numSteps*brokerOpsPerStep, wall, avgLatency, stepsPerSec, brokerOpsPerSec, baseline, after, after-baseline)

	if after > baseline+2 {
		t.Fatalf("goroutine leak detected: baseline=%d after=%d delta=%d", baseline, after, after-baseline)
	}
}
