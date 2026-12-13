package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestPhase15EHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_PHASE15E_HELPER") != "1" {
		return
	}
	err := RunStdio(context.Background(), StdioConfig{
		Stdin:  os.Stdin,
		Stdout: os.Stdout,
		Stderr: os.Stderr,
		PID:    os.Getpid(),
		Handler: func(ctx context.Context, _ FencingHeader, req ExecutePayload) ResultPayload {
			bc := BrokerCallerFromContext(ctx)
			if bc == nil {
				return ResultPayload{
					StepID:   req.StepID,
					Success:  false,
					Error:    "missing broker caller",
					ExitCode: 1,
				}
			}

			delay := parseDelayMS(req.Intent)

			callOp := func(op BrokerOp) (time.Duration, error) {
				payload, _ := json.Marshal(map[string]any{
					"step_id": req.StepID,
					"op":      string(op),
				})
				t0 := time.Now()
				resp, err := bc.CallBroker(ctx, BrokerRequestPayload{
					Op:   op,
					Data: payload,
				})
				elapsed := time.Since(t0)
				if err != nil {
					return elapsed, fmt.Errorf("%s: %w", op, err)
				}
				if !resp.OK {
					return elapsed, fmt.Errorf("%s: %s (%s)", op, resp.Error, resp.ErrorCode)
				}
				return elapsed, nil
			}

			dStart, err := callOp(BrokerOpStartRun)
			if err != nil {
				return ResultPayload{StepID: req.StepID, Success: false, Error: err.Error(), ExitCode: 2}
			}
			dReserve, err := callOp(BrokerOpReserveTurn)
			if err != nil {
				return ResultPayload{StepID: req.StepID, Success: false, Error: err.Error(), ExitCode: 3}
			}
			if delay > 0 {
				timer := time.NewTimer(delay)
				select {
				case <-timer.C:
				case <-ctx.Done():
					timer.Stop()
					return ResultPayload{StepID: req.StepID, Success: false, Error: ctx.Err().Error(), ExitCode: 4}
				}
			}
			dReconcile, err := callOp(BrokerOpReconcileUsage)
			if err != nil {
				return ResultPayload{StepID: req.StepID, Success: false, Error: err.Error(), ExitCode: 5}
			}
			dFinish, err := callOp(BrokerOpFinishRun)
			if err != nil {
				return ResultPayload{StepID: req.StepID, Success: false, Error: err.Error(), ExitCode: 6}
			}

			summary := fmt.Sprintf("start_run=%d,reserve_turn=%d,reconcile_usage=%d,finish_run=%d",
				dStart.Nanoseconds(), dReserve.Nanoseconds(), dReconcile.Nanoseconds(), dFinish.Nanoseconds())
			return ResultPayload{
				StepID:           req.StepID,
				Success:          true,
				Summary:          summary,
				ExitCode:         0,
				TurnsUsed:        1,
				PromptTokens:     80,
				CompletionTokens: 40,
				TotalTokens:      120,
			}
		},
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "phase15e helper exit error: %v\n", err)
		os.Exit(1)
	}
	os.Exit(0)
}

func parseDelayMS(intent string) time.Duration {
	const prefix = "delay_ms="
	for _, part := range strings.Split(intent, ",") {
		part = strings.TrimSpace(part)
		if strings.HasPrefix(part, prefix) {
			ms, err := strconv.Atoi(strings.TrimPrefix(part, prefix))
			if err == nil && ms > 0 {
				return time.Duration(ms) * time.Millisecond
			}
		}
	}
	return 0
}

func parseBrokerRTTs(summary string) []time.Duration {
	if summary == "" {
		return nil
	}
	parts := strings.Split(summary, ",")
	out := make([]time.Duration, 0, len(parts))
	for _, part := range parts {
		kv := strings.SplitN(part, "=", 2)
		if len(kv) != 2 {
			continue
		}
		ns, err := strconv.ParseInt(strings.TrimSpace(kv[1]), 10, 64)
		if err == nil && ns >= 0 {
			out = append(out, time.Duration(ns))
		}
	}
	return out
}

func phase15eLaunchConfig() LaunchConfig {
	return LaunchConfig{
		BinaryPath: os.Args[0],
		Args:       []string{"-test.run=TestPhase15EHelperProcess"},
		Env: append(os.Environ(),
			"GO_WANT_PHASE15E_HELPER=1",
		),
		StderrLimit:   4096,
		ShutdownGrace: 2 * time.Second,
	}
}

func phase15eFencing(seq int64) FencingHeader {
	return FencingHeader{
		ProjectID:        "proj-phase15e",
		WorkerID:         fmt.Sprintf("worker-%d", seq),
		WorkerInstanceID: fmt.Sprintf("inst-%d", seq),
		WorkerEpoch:      seq,
		AssignmentID:     fmt.Sprintf("assign-%d", seq),
		RunID:            fmt.Sprintf("run-%d", seq),
	}
}

func phase15eBrokerHandler(opsCounter *atomic.Int64) BrokerHandler {
	return func(ctx context.Context, fencing FencingHeader, req BrokerRequestPayload) BrokerResponsePayload {
		if opsCounter != nil {
			opsCounter.Add(1)
		}
		if err := req.Validate(); err != nil {
			return BrokerResponsePayload{
				OK:        false,
				ErrorCode: "invalid_request",
				Error:     err.Error(),
			}
		}
		respData, _ := json.Marshal(map[string]any{
			"ok":     true,
			"op":     string(req.Op),
			"run_id": fencing.RunID,
		})
		return BrokerResponsePayload{
			OK:   true,
			Data: respData,
		}
	}
}

type phase15eTaskSample struct {
	startup   time.Duration
	ping      time.Duration
	execute   time.Duration
	teardown  time.Duration
	total     time.Duration
	brokerRTT []time.Duration
	class     string
	err       error
}

type phase15eMemSnapshot struct {
	alloc      uint64
	heapAlloc  uint64
	heapInuse  uint64
	totalAlloc uint64
	numGC      uint32
	goroutines int
}

func takePhase15EMemSnapshot(doGC bool) phase15eMemSnapshot {
	if doGC {
		runtime.GC()
		time.Sleep(15 * time.Millisecond)
		runtime.GC()
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return phase15eMemSnapshot{
		alloc:      ms.Alloc,
		heapAlloc:  ms.HeapAlloc,
		heapInuse:  ms.HeapInuse,
		totalAlloc: ms.TotalAlloc,
		numGC:      ms.NumGC,
		goroutines: runtime.NumGoroutine(),
	}
}

func formatBytesMiB(b uint64) string {
	return fmt.Sprintf("%.2f MiB", float64(b)/(1024*1024))
}

func calcPercentiles(samples []time.Duration) (p50, p95, p99 time.Duration) {
	if len(samples) == 0 {
		return 0, 0, 0
	}
	cp := make([]time.Duration, len(samples))
	copy(cp, samples)
	sort.Slice(cp, func(i, j int) bool { return cp[i] < cp[j] })
	rank := func(p float64) time.Duration {
		idx := int(math.Ceil(p*float64(len(cp)))) - 1
		if idx < 0 {
			idx = 0
		}
		if idx >= len(cp) {
			idx = len(cp) - 1
		}
		return cp[idx]
	}
	return rank(0.50), rank(0.95), rank(0.99)
}

func startPeakSampler(interval time.Duration) (stop func() (peakHeapAlloc, peakHeapInuse uint64, peakGoroutines int)) {
	done := make(chan struct{})
	var (
		mu             sync.Mutex
		peakHeapAlloc  uint64
		peakHeapInuse  uint64
		peakGoroutines int
		wg             sync.WaitGroup
	)
	sample := func() {
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		g := runtime.NumGoroutine()
		mu.Lock()
		if ms.HeapAlloc > peakHeapAlloc {
			peakHeapAlloc = ms.HeapAlloc
		}
		if ms.HeapInuse > peakHeapInuse {
			peakHeapInuse = ms.HeapInuse
		}
		if g > peakGoroutines {
			peakGoroutines = g
		}
		mu.Unlock()
	}
	sample()
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				sample()
			case <-done:
				sample()
				return
			}
		}
	}()
	return func() (uint64, uint64, int) {
		close(done)
		wg.Wait()
		mu.Lock()
		defer mu.Unlock()
		return peakHeapAlloc, peakHeapInuse, peakGoroutines
	}
}

func runSinglePhase15ETask(
	ctx context.Context,
	pool *Pool,
	seq int64,
	intent string,
	class string,
	brokerOps *atomic.Int64,
) phase15eTaskSample {
	sample := phase15eTaskSample{class: class}
	key := fmt.Sprintf("task-%d", seq)
	fencing := phase15eFencing(seq)

	tTotal := time.Now()

	t0 := time.Now()
	mw, err := pool.Acquire(ctx, key, fencing, HelloPayload{AgentType: "coding"})
	sample.startup = time.Since(t0)
	if err != nil {
		sample.err = fmt.Errorf("acquire %s: %w", key, err)
		sample.total = time.Since(tTotal)
		return sample
	}

	mw.Client.SetBrokerHandler(phase15eBrokerHandler(brokerOps))

	tPing := time.Now()
	if err := pool.Ping(ctx, key); err != nil {
		sample.ping = time.Since(tPing)
		_ = pool.Retire(context.Background(), key, "ping failed")
		sample.err = fmt.Errorf("ping %s: %w", key, err)
		sample.total = time.Since(tTotal)
		return sample
	}
	sample.ping = time.Since(tPing)

	tExec := time.Now()
	res, err := mw.Client.Execute(ctx, ExecutePayload{
		StepID:    fmt.Sprintf("step-%d", seq),
		Intent:    intent,
		AgentType: "coding",
	})
	sample.execute = time.Since(tExec)
	if err != nil {
		_ = pool.Retire(context.Background(), key, "execute failed")
		sample.err = fmt.Errorf("execute %s: %w (stderr=%q)", key, err, mw.Stderr())
		sample.total = time.Since(tTotal)
		return sample
	}
	if !res.Success {
		_ = pool.Retire(context.Background(), key, "execute unsuccessful")
		sample.err = fmt.Errorf("execute %s unsuccessful: %s (exit=%d stderr=%q)", key, res.Error, res.ExitCode, mw.Stderr())
		sample.total = time.Since(tTotal)
		return sample
	}
	sample.brokerRTT = parseBrokerRTTs(res.Summary)

	tTeardown := time.Now()
	if err := pool.Retire(ctx, key, "done"); err != nil {
		sample.teardown = time.Since(tTeardown)
		sample.err = fmt.Errorf("retire %s: %w", key, err)
		sample.total = time.Since(tTotal)
		return sample
	}
	sample.teardown = time.Since(tTeardown)
	sample.total = time.Since(tTotal)
	return sample
}

func summarizeSamples(t *testing.T, label string, samples []phase15eTaskSample, wall time.Duration, brokerOps int64, before, after phase15eMemSnapshot, peakHeapAlloc, peakHeapInuse uint64, peakGoroutines int) int {
	t.Helper()
	var (
		totals     []time.Duration
		startups   []time.Duration
		pings      []time.Duration
		execs      []time.Duration
		teardowns  []time.Duration
		brokerRTTs []time.Duration
		failures   int
	)
	for _, s := range samples {
		if s.err != nil {
			failures++
			t.Logf("[%s] failure: %v", label, s.err)
			continue
		}
		totals = append(totals, s.total)
		startups = append(startups, s.startup)
		pings = append(pings, s.ping)
		execs = append(execs, s.execute)
		teardowns = append(teardowns, s.teardown)
		brokerRTTs = append(brokerRTTs, s.brokerRTT...)
	}
	n := len(samples)
	okCount := n - failures
	failRate := 0.0
	if n > 0 {
		failRate = 100.0 * float64(failures) / float64(n)
	}
	wallSec := wall.Seconds()
	tasksPerSec := 0.0
	opsPerSec := 0.0
	if wallSec > 0 {
		tasksPerSec = float64(okCount) / wallSec
		opsPerSec = float64(brokerOps) / wallSec
	}

	tot50, tot95, tot99 := calcPercentiles(totals)
	st50, st95, st99 := calcPercentiles(startups)
	pg50, pg95, pg99 := calcPercentiles(pings)
	ex50, ex95, ex99 := calcPercentiles(execs)
	td50, td95, td99 := calcPercentiles(teardowns)
	br50, br95, br99 := calcPercentiles(brokerRTTs)

	t.Logf("=== %s ===", label)
	t.Logf("  tasks=%d ok=%d fail=%d (%.2f%%) wall=%v tasks/s=%.2f broker_ops=%d broker_ops/s=%.2f",
		n, okCount, failures, failRate, wall.Round(time.Millisecond), tasksPerSec, brokerOps, opsPerSec)
	t.Logf("  latency total:     p50=%v p95=%v p99=%v", tot50.Round(time.Microsecond), tot95.Round(time.Microsecond), tot99.Round(time.Microsecond))
	t.Logf("  latency startup:   p50=%v p95=%v p99=%v", st50.Round(time.Microsecond), st95.Round(time.Microsecond), st99.Round(time.Microsecond))
	t.Logf("  latency ping:      p50=%v p95=%v p99=%v", pg50.Round(time.Microsecond), pg95.Round(time.Microsecond), pg99.Round(time.Microsecond))
	t.Logf("  latency execute:   p50=%v p95=%v p99=%v", ex50.Round(time.Microsecond), ex95.Round(time.Microsecond), ex99.Round(time.Microsecond))
	t.Logf("  latency brokerRTT: p50=%v p95=%v p99=%v (n=%d)", br50.Round(time.Microsecond), br95.Round(time.Microsecond), br99.Round(time.Microsecond), len(brokerRTTs))
	t.Logf("  latency teardown:  p50=%v p95=%v p99=%v", td50.Round(time.Microsecond), td95.Round(time.Microsecond), td99.Round(time.Microsecond))
	t.Logf("  mem before: alloc=%s heap_alloc=%s heap_inuse=%s total_alloc=%s num_gc=%d",
		formatBytesMiB(before.alloc), formatBytesMiB(before.heapAlloc), formatBytesMiB(before.heapInuse), formatBytesMiB(before.totalAlloc), before.numGC)
	t.Logf("  mem peak:   heap_alloc=%s heap_inuse=%s", formatBytesMiB(peakHeapAlloc), formatBytesMiB(peakHeapInuse))
	t.Logf("  mem after:  alloc=%s heap_alloc=%s heap_inuse=%s total_alloc=%s num_gc=%d (delta_total_alloc=%s, delta_gc=%d)",
		formatBytesMiB(after.alloc), formatBytesMiB(after.heapAlloc), formatBytesMiB(after.heapInuse), formatBytesMiB(after.totalAlloc), after.numGC,
		formatBytesMiB(after.totalAlloc-before.totalAlloc), after.numGC-before.numGC)
	t.Logf("  goroutines: before=%d peak=%d after=%d", before.goroutines, peakGoroutines, after.goroutines)
	return failures
}

func TestPhase15E_Workload_ConcurrencySweep(t *testing.T) {
	type level struct {
		name        string
		concurrency int
		tasks       int
	}
	levels := []level{
		{name: "low_1", concurrency: 1, tasks: 8},
		{name: "medium_4", concurrency: 4, tasks: 16},
		{name: "high_8", concurrency: 8, tasks: 24},
		{name: "high_16", concurrency: 16, tasks: 32},
	}
	if testing.Short() {
		levels = []level{
			{name: "low_1", concurrency: 1, tasks: 4},
			{name: "medium_4", concurrency: 4, tasks: 8},
			{name: "high_8", concurrency: 8, tasks: 16},
			{name: "high_16", concurrency: 16, tasks: 16},
		}
	}

	var seq atomic.Int64
	for _, lv := range levels {
		t.Run(lv.name, func(t *testing.T) {
			pool := NewPool(PoolConfig{
				MaxWorkers:    lv.concurrency,
				ShutdownGrace: 2 * time.Second,
				LaunchConfig:  phase15eLaunchConfig(),
			})
			defer func() {
				shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = pool.CloseAll(shutCtx)
			}()

			before := takePhase15EMemSnapshot(true)
			stopSampler := startPeakSampler(10 * time.Millisecond)

			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()

			var brokerOps atomic.Int64
			samples := make([]phase15eTaskSample, lv.tasks)
			taskCh := make(chan int, lv.tasks)
			for i := 0; i < lv.tasks; i++ {
				taskCh <- i
			}
			close(taskCh)

			tWall := time.Now()
			var wg sync.WaitGroup
			for w := 0; w < lv.concurrency; w++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for idx := range taskCh {
						id := seq.Add(1)
						samples[idx] = runSinglePhase15ETask(ctx, pool, id, "delay_ms=0", lv.name, &brokerOps)
					}
				}()
			}
			wg.Wait()
			wall := time.Since(tWall)

			peakHeapAlloc, peakHeapInuse, peakGoroutines := stopSampler()
			settledG := waitForGoroutines(t, before.goroutines, 4, 2*time.Second)
			after := takePhase15EMemSnapshot(true)
			after.goroutines = settledG

			failures := summarizeSamples(t, "Sweep/"+lv.name, samples, wall, brokerOps.Load(), before, after, peakHeapAlloc, peakHeapInuse, peakGoroutines)
			if failures > 0 {
				t.Fatalf("%s: expected 0 failures, got %d", lv.name, failures)
			}
			if got := pool.ActiveCount(); got != 0 {
				t.Fatalf("%s: expected 0 active workers after sweep, got %d", lv.name, got)
			}
		})
	}
}

func TestPhase15E_Workload_Burst(t *testing.T) {
	const (
		maxWorkers = 8
		burstTasks = 32
	)
	pool := NewPool(PoolConfig{
		MaxWorkers:    maxWorkers,
		ShutdownGrace: 2 * time.Second,
		LaunchConfig:  phase15eLaunchConfig(),
	})
	defer func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = pool.CloseAll(shutCtx)
	}()

	before := takePhase15EMemSnapshot(true)
	stopSampler := startPeakSampler(10 * time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	var (
		seq          atomic.Int64
		brokerOps    atomic.Int64
		rejected     atomic.Int64
		retries      atomic.Int64
		peakActive   atomic.Int64
		samples      = make([]phase15eTaskSample, burstTasks)
		monitorDone  = make(chan struct{})
		monitorWG    sync.WaitGroup
		startBarrier = make(chan struct{})
	)

	monitorWG.Add(1)
	go func() {
		defer monitorWG.Done()
		ticker := time.NewTicker(2 * time.Millisecond)
		defer ticker.Stop()
		for {
			cur := int64(pool.ActiveCount())
			for {
				prev := peakActive.Load()
				if cur <= prev || peakActive.CompareAndSwap(prev, cur) {
					break
				}
			}
			select {
			case <-ticker.C:
			case <-monitorDone:
				return
			}
		}
	}()

	tWall := time.Now()
	var wg sync.WaitGroup
	for i := 0; i < burstTasks; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startBarrier
			id := seq.Add(1)
			key := fmt.Sprintf("burst-%d", id)
			fencing := phase15eFencing(id)

			tTotal := time.Now()
			var (
				mw      *ManagedWorker
				err     error
				startup time.Duration
			)
			for {
				t0 := time.Now()
				mw, err = pool.Acquire(ctx, key, fencing, HelloPayload{AgentType: "coding"})
				startup = time.Since(t0)
				if err == nil {
					break
				}
				if errors.Is(err, ErrPoolFull) {
					rejected.Add(1)
					retries.Add(1)
					select {
					case <-time.After(10 * time.Millisecond):
						continue
					case <-ctx.Done():
						samples[idx] = phase15eTaskSample{err: ctx.Err(), total: time.Since(tTotal)}
						return
					}
				}
				samples[idx] = phase15eTaskSample{err: fmt.Errorf("acquire %s: %w", key, err), total: time.Since(tTotal)}
				return
			}

			mw.Client.SetBrokerHandler(phase15eBrokerHandler(&brokerOps))
			sample := phase15eTaskSample{startup: startup, class: "burst"}

			tPing := time.Now()
			if err := pool.Ping(ctx, key); err != nil {
				sample.ping = time.Since(tPing)
				_ = pool.Retire(context.Background(), key, "ping failed")
				sample.err = err
				sample.total = time.Since(tTotal)
				samples[idx] = sample
				return
			}
			sample.ping = time.Since(tPing)

			tExec := time.Now()
			res, err := mw.Client.Execute(ctx, ExecutePayload{
				StepID:    fmt.Sprintf("step-burst-%d", id),
				Intent:    "delay_ms=10",
				AgentType: "coding",
			})
			sample.execute = time.Since(tExec)
			if err != nil || !res.Success {
				_ = pool.Retire(context.Background(), key, "exec failed")
				if err != nil {
					sample.err = err
				} else {
					sample.err = fmt.Errorf("unsuccessful: %s", res.Error)
				}
				sample.total = time.Since(tTotal)
				samples[idx] = sample
				return
			}
			sample.brokerRTT = parseBrokerRTTs(res.Summary)

			tTd := time.Now()
			if err := pool.Retire(ctx, key, "done"); err != nil {
				sample.err = err
			}
			sample.teardown = time.Since(tTd)
			sample.total = time.Since(tTotal)
			samples[idx] = sample
		}(i)
	}
	close(startBarrier)
	wg.Wait()
	wall := time.Since(tWall)

	close(monitorDone)
	monitorWG.Wait()
	peakHeapAlloc, peakHeapInuse, peakGoroutines := stopSampler()
	settledG := waitForGoroutines(t, before.goroutines, 4, 2*time.Second)
	after := takePhase15EMemSnapshot(true)
	after.goroutines = settledG

	t.Logf("[Burst] max_workers=%d burst_tasks=%d peak_active=%d pool_full_rejections=%d retries=%d",
		maxWorkers, burstTasks, peakActive.Load(), rejected.Load(), retries.Load())
	failures := summarizeSamples(t, "Burst/32_vs_8", samples, wall, brokerOps.Load(), before, after, peakHeapAlloc, peakHeapInuse, peakGoroutines)
	if failures > 0 {
		t.Fatalf("Burst: expected 0 failures, got %d", failures)
	}
	if peakActive.Load() > maxWorkers {
		t.Fatalf("Burst: peak active workers %d exceeded MaxWorkers %d", peakActive.Load(), maxWorkers)
	}
	if rejected.Load() == 0 {
		t.Fatalf("Burst: expected ErrPoolFull backpressure when submitting %d tasks to MaxWorkers=%d", burstTasks, maxWorkers)
	}
	if got := pool.ActiveCount(); got != 0 {
		t.Fatalf("Burst: expected 0 active workers after completion, got %d", got)
	}
}

func TestPhase15E_Workload_MixedDuration(t *testing.T) {
	const maxWorkers = 8
	type taskSpec struct {
		class  string
		intent string
	}
	var specs []taskSpec
	// Interleave fast (0ms), medium (25ms), and slow (150ms) tasks so all classes overlap.
	for i := 0; i < 4; i++ {
		specs = append(specs,
			taskSpec{class: "slow_150ms", intent: "delay_ms=150"},
			taskSpec{class: "fast_0ms", intent: "delay_ms=0"},
			taskSpec{class: "medium_25ms", intent: "delay_ms=25"},
			taskSpec{class: "fast_0ms", intent: "delay_ms=0"},
			taskSpec{class: "medium_25ms", intent: "delay_ms=25"},
		)
	}

	pool := NewPool(PoolConfig{
		MaxWorkers:    maxWorkers,
		ShutdownGrace: 2 * time.Second,
		LaunchConfig:  phase15eLaunchConfig(),
	})
	defer func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = pool.CloseAll(shutCtx)
	}()

	before := takePhase15EMemSnapshot(true)
	stopSampler := startPeakSampler(10 * time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	var (
		seq       atomic.Int64
		brokerOps atomic.Int64
		samples   = make([]phase15eTaskSample, len(specs))
		sem       = make(chan struct{}, maxWorkers)
	)

	tWall := time.Now()
	var wg sync.WaitGroup
	for i, sp := range specs {
		wg.Add(1)
		go func(idx int, spec taskSpec) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			id := seq.Add(1)
			samples[idx] = runSinglePhase15ETask(ctx, pool, id, spec.intent, spec.class, &brokerOps)
		}(i, sp)
	}
	wg.Wait()
	wall := time.Since(tWall)

	peakHeapAlloc, peakHeapInuse, peakGoroutines := stopSampler()
	settledG := waitForGoroutines(t, before.goroutines, 4, 2*time.Second)
	after := takePhase15EMemSnapshot(true)
	after.goroutines = settledG

	failures := summarizeSamples(t, "MixedDuration", samples, wall, brokerOps.Load(), before, after, peakHeapAlloc, peakHeapInuse, peakGoroutines)
	for _, className := range []string{"fast_0ms", "medium_25ms", "slow_150ms"} {
		var execs, totals []time.Duration
		for _, s := range samples {
			if s.class == className && s.err == nil {
				execs = append(execs, s.execute)
				totals = append(totals, s.total)
			}
		}
		ex50, ex95, ex99 := calcPercentiles(execs)
		t50, t95, t99 := calcPercentiles(totals)
		t.Logf("  class=%-12s n=%d exec(p50=%v p95=%v p99=%v) total(p50=%v p95=%v p99=%v)",
			className, len(execs),
			ex50.Round(time.Microsecond), ex95.Round(time.Microsecond), ex99.Round(time.Microsecond),
			t50.Round(time.Microsecond), t95.Round(time.Microsecond), t99.Round(time.Microsecond))
	}

	if failures > 0 {
		t.Fatalf("MixedDuration: expected 0 failures, got %d", failures)
	}
	if got := pool.ActiveCount(); got != 0 {
		t.Fatalf("MixedDuration: expected 0 active workers, got %d", got)
	}
}

func TestPhase15E_Workload_Sustained(t *testing.T) {
	const workers = 4
	duration := 3 * time.Second
	if testing.Short() {
		duration = 1 * time.Second
	}

	pool := NewPool(PoolConfig{
		MaxWorkers:    workers,
		ShutdownGrace: 2 * time.Second,
		LaunchConfig:  phase15eLaunchConfig(),
	})
	defer func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = pool.CloseAll(shutCtx)
	}()

	before := takePhase15EMemSnapshot(true)
	stopSampler := startPeakSampler(20 * time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	var (
		seq       atomic.Int64
		brokerOps atomic.Int64
		mu        sync.Mutex
		samples   []phase15eTaskSample
		midMem    phase15eMemSnapshot
		midOnce   sync.Once
	)

	tWall := time.Now()
	deadline := tWall.Add(duration)
	midPoint := tWall.Add(duration / 2)

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for time.Now().Before(deadline) {
				if time.Now().After(midPoint) {
					midOnce.Do(func() {
						midMem = takePhase15EMemSnapshot(false)
					})
				}
				id := seq.Add(1)
				s := runSinglePhase15ETask(ctx, pool, id, "delay_ms=0", "sustained", &brokerOps)
				mu.Lock()
				samples = append(samples, s)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	wall := time.Since(tWall)

	peakHeapAlloc, peakHeapInuse, peakGoroutines := stopSampler()
	settledG := waitForGoroutines(t, before.goroutines, 4, 2*time.Second)
	after := takePhase15EMemSnapshot(true)
	after.goroutines = settledG

	failures := summarizeSamples(t, fmt.Sprintf("Sustained/%v_4w", duration), samples, wall, brokerOps.Load(), before, after, peakHeapAlloc, peakHeapInuse, peakGoroutines)

	mid := len(samples) / 2
	if mid > 0 {
		var h1, h2 []time.Duration
		for _, s := range samples[:mid] {
			if s.err == nil {
				h1 = append(h1, s.total)
			}
		}
		for _, s := range samples[mid:] {
			if s.err == nil {
				h2 = append(h2, s.total)
			}
		}
		h1p50, h1p95, _ := calcPercentiles(h1)
		h2p50, h2p95, _ := calcPercentiles(h2)
		driftPct := 0.0
		if h1p50 > 0 {
			driftPct = 100.0 * (float64(h2p50) - float64(h1p50)) / float64(h1p50)
		}
		t.Logf("  drift: half1(n=%d p50=%v p95=%v) half2(n=%d p50=%v p95=%v) p50_drift=%.1f%%",
			len(h1), h1p50.Round(time.Microsecond), h1p95.Round(time.Microsecond),
			len(h2), h2p50.Round(time.Microsecond), h2p95.Round(time.Microsecond),
			driftPct)
		t.Logf("  mem mid:    alloc=%s heap_alloc=%s heap_inuse=%s num_gc=%d goroutines=%d",
			formatBytesMiB(midMem.alloc), formatBytesMiB(midMem.heapAlloc), formatBytesMiB(midMem.heapInuse), midMem.numGC, midMem.goroutines)
	}

	if failures > 0 {
		t.Fatalf("Sustained: expected 0 failures, got %d", failures)
	}
	if got := pool.ActiveCount(); got != 0 {
		t.Fatalf("Sustained: expected 0 active workers, got %d", got)
	}
}
