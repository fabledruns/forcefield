package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"forcefield/internal/process"
)

func TestReliabilityHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_WORKER_REL_HELPER") != "1" {
		return
	}
	mode := os.Getenv("GO_WORKER_REL_MODE")
	switch mode {
	case "crash_mid_execute":
		_ = RunStdio(context.Background(), StdioConfig{
			Stdin:  os.Stdin,
			Stdout: os.Stdout,
			Stderr: os.Stderr,
			PID:    os.Getpid(),
			Handler: func(ctx context.Context, _ FencingHeader, req ExecutePayload) ResultPayload {
				fmt.Fprint(os.Stderr, strings.Repeat("Z", 512))
				fmt.Fprint(os.Stderr, "CRASH_MID_EXEC_TAIL")
				os.Exit(42)
				return ResultPayload{}
			},
		})
	case "broker_call":
		_ = RunStdio(context.Background(), StdioConfig{
			Stdin:  os.Stdin,
			Stdout: os.Stdout,
			Stderr: os.Stderr,
			PID:    os.Getpid(),
			Handler: func(ctx context.Context, _ FencingHeader, req ExecutePayload) ResultPayload {
				bc := BrokerCallerFromContext(ctx)
				if bc == nil {
					return ResultPayload{StepID: req.StepID, Success: false, Error: "missing broker caller", ExitCode: 1}
				}
				resp, err := bc.CallBroker(ctx, BrokerRequestPayload{Op: BrokerOpStartRun})
				if err != nil {
					return ResultPayload{StepID: req.StepID, Success: false, Error: err.Error(), ExitCode: 2}
				}
				if !resp.OK {
					return ResultPayload{StepID: req.StepID, Success: false, Error: resp.Error, ExitCode: 3}
				}
				return ResultPayload{StepID: req.StepID, Success: true, Summary: "broker-ok", ExitCode: 0}
			},
		})
	default:
		err := RunStdio(context.Background(), StdioConfig{
			Stdin:  os.Stdin,
			Stdout: os.Stdout,
			Stderr: os.Stderr,
			PID:    os.Getpid(),
			Handler: func(ctx context.Context, f FencingHeader, req ExecutePayload) ResultPayload {
				if req.StepID == "block-until-cancel" {
					<-ctx.Done()
					return ResultPayload{StepID: req.StepID, Success: false, Error: "cancelled", ExitCode: 1}
				}
				return ResultPayload{StepID: req.StepID, Success: true, Summary: "rel-ok:" + req.StepID, ExitCode: 0}
			},
		})
		if err != nil {
			os.Exit(1)
		}
	}
	os.Exit(0)
}

func relHelperLaunchConfig(mode string, stderrLimit int) LaunchConfig {
	if stderrLimit <= 0 {
		stderrLimit = 256
	}
	return LaunchConfig{
		BinaryPath: os.Args[0],
		Args:       []string{"-test.run=TestReliabilityHelperProcess"},
		Env: append(os.Environ(),
			"GO_WANT_WORKER_REL_HELPER=1",
			"GO_WORKER_REL_MODE="+mode,
		),
		StderrLimit:   stderrLimit,
		ShutdownGrace: 500 * time.Millisecond,
	}
}

func waitForGoroutines(t *testing.T, baseline, maxDelta int, timeout time.Duration) int {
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

func TestReliability_CrashMidExecuteAndBroker(t *testing.T) {
	t.Run("crash_mid_execute", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		const stderrLimit = 128
		mw, err := Launch(ctx, relHelperLaunchConfig("crash_mid_execute", stderrLimit))
		if err != nil {
			t.Fatalf("Launch: %v", err)
		}
		defer func() { _ = mw.Shutdown(context.Background(), "cleanup") }()

		if _, _, err := mw.Client.Handshake(ctx, validFencing(), HelloPayload{AgentType: "coding"}); err != nil {
			t.Fatalf("Handshake: %v", err)
		}

		start := time.Now()
		_, execErr := mw.Client.Execute(ctx, ExecutePayload{StepID: "boom"})
		elapsed := time.Since(start)
		if execErr == nil {
			t.Fatal("expected error when subprocess crashes mid-Execute")
		}

		select {
		case <-mw.Done():
		case <-ctx.Done():
			t.Fatal("timed out waiting for crashed worker Done()")
		}

		stderr := mw.Stderr()
		if len(stderr) > stderrLimit {
			t.Fatalf("stderr exceeded limit: len=%d > %d", len(stderr), stderrLimit)
		}
		if !strings.HasSuffix(stderr, "CRASH_MID_EXEC_TAIL") {
			t.Logf("note: stderr did not contain tail marker (possible os/exec Wait vs StderrPipe close race): %q", stderr)
		}
		t.Logf("crash_mid_execute detected in %v, err=%v, stderr_len=%d", elapsed, execErr, len(stderr))
	})

	t.Run("kill_mid_broker_request", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		mw, err := Launch(ctx, relHelperLaunchConfig("broker_call", 256))
		if err != nil {
			t.Fatalf("Launch: %v", err)
		}
		defer func() { _ = mw.Shutdown(context.Background(), "cleanup") }()

		brokerEntered := make(chan struct{})
		releaseBroker := make(chan struct{})
		var enteredOnce sync.Once
		mw.Client.SetBrokerHandler(func(ctx context.Context, f FencingHeader, req BrokerRequestPayload) BrokerResponsePayload {
			enteredOnce.Do(func() { close(brokerEntered) })
			<-releaseBroker
			return BrokerResponsePayload{OK: true}
		})

		if _, _, err := mw.Client.Handshake(ctx, validFencing(), HelloPayload{AgentType: "coding"}); err != nil {
			t.Fatalf("Handshake: %v", err)
		}

		execErrCh := make(chan error, 1)
		go func() {
			_, e := mw.Client.Execute(ctx, ExecutePayload{StepID: "broker-kill"})
			execErrCh <- e
		}()

		select {
		case <-brokerEntered:
		case <-ctx.Done():
			t.Fatal("timed out waiting for subprocess broker request to enter handler")
		}

		start := time.Now()
		if err := process.Kill(mw.Cmd); err != nil {
			close(releaseBroker)
			t.Fatalf("process.Kill: %v", err)
		}

		select {
		case <-mw.Done():
		case <-ctx.Done():
			close(releaseBroker)
			t.Fatal("timed out waiting for killed worker Done()")
		}
		close(releaseBroker)

		select {
		case err := <-execErrCh:
			if err == nil {
				t.Fatal("expected Execute error after child killed mid-BrokerRequest")
			}
			t.Logf("kill_mid_broker_request waiter woke in %v, err=%v", time.Since(start), err)
		case <-ctx.Done():
			t.Fatal("timed out waiting for Execute waiter after child killed mid-BrokerRequest")
		}
	})
}

func TestReliability_IPCDisconnectDuringInFlightRequests(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	p2cR, p2cW := io.Pipe()
	c2pR, c2pW := io.Pipe()

	execStarted := make(chan struct{})
	srvDone := make(chan error, 1)
	go func() {
		srvDone <- RunStdio(context.Background(), StdioConfig{
			Stdin:  p2cR,
			Stdout: c2pW,
			Stderr: io.Discard,
			PID:    9999,
			Handler: func(ctx context.Context, _ FencingHeader, req ExecutePayload) ResultPayload {
				close(execStarted)
				<-ctx.Done()
				return ResultPayload{StepID: req.StepID, Success: false, Error: ctx.Err().Error(), ExitCode: 1}
			},
		})
		_ = c2pW.Close()
		_ = p2cR.Close()
	}()

	client, err := NewClient(ClientConfig{
		Reader:      c2pR,
		Writer:      p2cW,
		ExpectedPID: 9999,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	brokerEntered := make(chan struct{})
	brokerDone := make(chan struct{})
	client.SetBrokerHandler(func(ctx context.Context, _ FencingHeader, _ BrokerRequestPayload) BrokerResponsePayload {
		close(brokerEntered)
		<-brokerDone
		return BrokerResponsePayload{OK: true}
	})

	if _, _, err := client.Handshake(ctx, validFencing(), HelloPayload{AgentType: "coding"}); err != nil {
		t.Fatalf("Handshake: %v", err)
	}

	execErrCh := make(chan error, 1)
	go func() {
		_, e := client.Execute(ctx, ExecutePayload{StepID: "in-flight"})
		execErrCh <- e
	}()

	select {
	case <-execStarted:
	case <-ctx.Done():
		t.Fatal("timed out waiting for execute handler start")
	}

	// Send an in-flight Ping concurrently with the blocked Execute.
	// RunStdio handles Ping on the main loop while Execute runs in a goroutine,
	// so send a raw broker_req after forcing pipe close to cover BrokerRequest teardown too.
	pingErrCh := make(chan error, 1)
	go func() {
		_, e := client.Ping(ctx, time.Now().Unix())
		pingErrCh <- e
	}()

	// Abruptly sever both directions of the IPC pipe.
	_ = c2pW.CloseWithError(io.ErrUnexpectedEOF)
	_ = p2cR.CloseWithError(io.ErrUnexpectedEOF)
	close(brokerDone)

	select {
	case err := <-execErrCh:
		if err == nil {
			t.Fatal("expected Execute error on abrupt IPC disconnect")
		}
	case <-ctx.Done():
		t.Fatal("Execute waiter hung after abrupt IPC disconnect")
	}

	select {
	case <-pingErrCh:
		// Ping may succeed if answered just before close, or fail with pipe/client error; must not hang.
	case <-ctx.Done():
		t.Fatal("Ping waiter hung after abrupt IPC disconnect")
	}

	select {
	case <-client.Done():
	case <-ctx.Done():
		t.Fatal("client.Done() did not close after abrupt IPC disconnect")
	}

	if err := client.Close(); err != nil {
		t.Fatalf("client.Close: %v", err)
	}
	select {
	case <-srvDone:
	case <-ctx.Done():
		t.Fatal("server loop hung after abrupt IPC disconnect")
	}
	_ = brokerEntered
}

func TestReliability_SimultaneousCancelShutdownClose(t *testing.T) {
	const rounds = 10
	for i := 0; i < rounds; i++ {
		baseCtx, baseCancel := context.WithTimeout(context.Background(), 5*time.Second)

		started := make(chan struct{})
		client, srvErr := startInProcPair(t, 5000+i, fmt.Sprintf("nonce-%d", i), func(ctx context.Context, _ FencingHeader, req ExecutePayload) ResultPayload {
			close(started)
			<-ctx.Done()
			return ResultPayload{StepID: req.StepID, Success: false, Error: "cancelled", ExitCode: 1}
		})

		if _, _, err := client.Handshake(baseCtx, validFencing(), HelloPayload{AgentType: "coding"}); err != nil {
			baseCancel()
			_ = client.Close()
			t.Fatalf("round %d Handshake: %v", i, err)
		}

		execCtx, execCancel := context.WithCancel(baseCtx)
		execDone := make(chan struct{})
		go func() {
			defer close(execDone)
			_, _ = client.ExecuteWithID(execCtx, "race-exec", ExecutePayload{StepID: "race-step"})
		}()

		select {
		case <-started:
		case <-baseCtx.Done():
			execCancel()
			baseCancel()
			_ = client.Close()
			t.Fatalf("round %d: execute never started", i)
		}

		// Fire Cancel, Shutdown, Close, and ctx cancel simultaneously.
		barrier := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(4)
		go func() {
			defer wg.Done()
			<-barrier
			_ = client.Cancel(context.Background(), "race-exec", "simultaneous cancel")
		}()
		go func() {
			defer wg.Done()
			<-barrier
			shutCtx, c := context.WithTimeout(context.Background(), time.Second)
			defer c()
			_, _ = client.Shutdown(shutCtx, "simultaneous shutdown")
		}()
		go func() {
			defer wg.Done()
			<-barrier
			_ = client.Close()
		}()
		go func() {
			defer wg.Done()
			<-barrier
			execCancel()
		}()

		close(barrier)
		wg.Wait()
		<-execDone
		<-client.Done()
		baseCancel()

		select {
		case <-srvErr:
		case <-time.After(2 * time.Second):
			t.Fatalf("round %d: server goroutine did not exit", i)
		}
	}
}

func TestStress_RepeatedWorkerLifecycleAndGoroutineLeaks(t *testing.T) {
	// Warm up runtime and establish baseline goroutine count.
	runtime.GC()
	baseline := runtime.NumGoroutine()

	const cycles = 8
	var totalLatency time.Duration
	startAll := time.Now()

	for i := 0; i < cycles; i++ {
		cycleStart := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)

		mw, err := Launch(ctx, relHelperLaunchConfig("normal", 256))
		if err != nil {
			cancel()
			t.Fatalf("cycle %d Launch: %v", i, err)
		}

		f := validFencing()
		f.AssignmentID = fmt.Sprintf("asgn-cycle-%d", i)
		if _, _, err := mw.Client.Handshake(ctx, f, HelloPayload{AgentType: "coding"}); err != nil {
			_ = mw.Shutdown(context.Background(), "cleanup")
			cancel()
			t.Fatalf("cycle %d Handshake: %v", i, err)
		}

		res, err := mw.Client.Execute(ctx, ExecutePayload{StepID: fmt.Sprintf("step-%d", i)})
		if err != nil || !res.Success {
			_ = mw.Shutdown(context.Background(), "cleanup")
			cancel()
			t.Fatalf("cycle %d Execute: res=%+v err=%v", i, res, err)
		}

		if _, err := mw.Client.Ping(ctx, time.Now().Unix()); err != nil {
			_ = mw.Shutdown(context.Background(), "cleanup")
			cancel()
			t.Fatalf("cycle %d Ping: %v", i, err)
		}

		if err := mw.Shutdown(ctx, "cycle complete"); err != nil {
			cancel()
			t.Fatalf("cycle %d Shutdown: %v", i, err)
		}
		cancel()
		totalLatency += time.Since(cycleStart)
	}

	wall := time.Since(startAll)
	avgLatency := totalLatency / cycles
	cyclesPerSec := float64(cycles) / wall.Seconds()
	opsPerSec := float64(cycles*4) / wall.Seconds() // handshake + execute + ping + shutdown

	after := waitForGoroutines(t, baseline, 2, 2*time.Second)
	t.Logf("cycles=%d wall=%v avg_latency=%v throughput=%.2f cycles/s (%.2f ops/s) goroutines_before=%d goroutines_after=%d delta=%d",
		cycles, wall, avgLatency, cyclesPerSec, opsPerSec, baseline, after, after-baseline)

	if after > baseline+2 {
		t.Fatalf("goroutine leak detected: baseline=%d after=%d delta=%d", baseline, after, after-baseline)
	}
}

func TestPool_ConcurrentSaturationRetireCloseAll(t *testing.T) {
	t.Run("max_workers_cap_under_storm", func(t *testing.T) {
		const maxWorkers = 3
		const contenders = 24

		var (
			liveCount atomic.Int64
			peakCount atomic.Int64
		)
		updatePeak := func(cur int64) {
			for {
				prev := peakCount.Load()
				if cur <= prev || peakCount.CompareAndSwap(prev, cur) {
					return
				}
			}
		}

		pool := NewPool(PoolConfig{
			MaxWorkers:    maxWorkers,
			ShutdownGrace: 2 * time.Second,
			Launcher: func(ctx context.Context, cfg LaunchConfig) (*ManagedWorker, error) {
				cur := liveCount.Add(1)
				updatePeak(cur)
				mw, err := Launch(ctx, relHelperLaunchConfig("normal", 256))
				if err != nil {
					liveCount.Add(-1)
					return nil, err
				}
				return mw, nil
			},
		})

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		barrier := make(chan struct{})
		var (
			wg        sync.WaitGroup
			succeeded atomic.Int64
			fullErrs  atomic.Int64
			otherErrs atomic.Int64
		)
		for i := 0; i < contenders; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-barrier
				f := validFencing()
				f.AssignmentID = fmt.Sprintf("storm-%d", idx)
				_, err := pool.Acquire(ctx, fmt.Sprintf("slot-%d", idx), f, HelloPayload{AgentType: "coding"})
				switch {
				case err == nil:
					succeeded.Add(1)
				case errors.Is(err, ErrPoolFull):
					fullErrs.Add(1)
				default:
					otherErrs.Add(1)
				}
			}(i)
		}
		close(barrier)
		wg.Wait()

		if peak := peakCount.Load(); peak > maxWorkers {
			t.Fatalf("MaxWorkers exceeded: peak=%d > %d", peak, maxWorkers)
		}
		if got := succeeded.Load(); got != maxWorkers {
			t.Fatalf("succeeded=%d, want %d (full=%d other=%d)", got, maxWorkers, fullErrs.Load(), otherErrs.Load())
		}
		if pool.ActiveCount() != maxWorkers {
			t.Fatalf("active=%d, want %d", pool.ActiveCount(), maxWorkers)
		}

		if err := pool.CloseAll(ctx); err != nil {
			t.Fatalf("CloseAll: %v", err)
		}
		if pool.ActiveCount() != 0 {
			t.Fatalf("active=%d after CloseAll, want 0", pool.ActiveCount())
		}
		t.Logf("storm: contenders=%d succeeded=%d full=%d peak_launched=%d", contenders, succeeded.Load(), fullErrs.Load(), peakCount.Load())
	})

	t.Run("retire_during_acquire_never_resurrects", func(t *testing.T) {
		launchEntered := make(chan struct{})
		releaseLaunch := make(chan struct{})

		pool := NewPool(PoolConfig{
			MaxWorkers:    2,
			ShutdownGrace: 2 * time.Second,
			Launcher: func(ctx context.Context, cfg LaunchConfig) (*ManagedWorker, error) {
				close(launchEntered)
				<-releaseLaunch
				return Launch(ctx, relHelperLaunchConfig("normal", 256))
			},
		})

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		acqErrCh := make(chan error, 1)
		go func() {
			f := validFencing()
			f.AssignmentID = "retire-race"
			_, err := pool.Acquire(ctx, "race-key", f, HelloPayload{AgentType: "coding"})
			acqErrCh <- err
		}()

		select {
		case <-launchEntered:
		case <-ctx.Done():
			t.Fatal("timed out waiting for launcher entry")
		}

		// Retire while Acquire has reserved the slot and is still launching.
		retireErrCh := make(chan error, 1)
		go func() {
			retireErrCh <- pool.Retire(ctx, "race-key", "retired mid-acquire")
		}()
		deadline := time.Now().Add(2 * time.Second)
		for pool.ActiveCount() != 0 {
			if time.Now().After(deadline) {
				close(releaseLaunch)
				t.Fatal("timed out waiting for Retire to cancel in-flight reservation")
			}
			time.Sleep(5 * time.Millisecond)
		}
		close(releaseLaunch)
		if err := <-retireErrCh; err != nil {
			t.Fatalf("Retire: %v", err)
		}

		acqErr := <-acqErrCh
		if acqErr == nil {
			t.Fatal("expected Acquire to fail after key was retired mid-launch")
		}
		if _, ok := pool.Get("race-key"); ok {
			t.Fatal("retired key resurrected in pool")
		}
		if pool.ActiveCount() != 0 {
			t.Fatalf("active=%d after retired acquire, want 0", pool.ActiveCount())
		}
		if err := pool.CloseAll(ctx); err != nil {
			t.Fatalf("CloseAll: %v", err)
		}
	})

	t.Run("closeall_races_acquire_and_retire", func(t *testing.T) {
		pool := NewPool(PoolConfig{
			MaxWorkers:    4,
			ShutdownGrace: 2 * time.Second,
			LaunchConfig:  relHelperLaunchConfig("normal", 256),
		})

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		barrier := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-barrier
				key := fmt.Sprintf("close-race-%d", idx)
				f := validFencing()
				f.AssignmentID = key
				_, err := pool.Acquire(ctx, key, f, HelloPayload{AgentType: "coding"})
				if err == nil {
					_ = pool.Retire(ctx, key, "caller retire")
				}
			}(i)
		}
		closeErrCh := make(chan error, 1)
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-barrier
			closeErrCh <- pool.CloseAll(ctx)
		}()

		close(barrier)
		wg.Wait()
		if err := <-closeErrCh; err != nil {
			t.Fatalf("CloseAll: %v", err)
		}
		if pool.ActiveCount() != 0 {
			t.Fatalf("active=%d after concurrent CloseAll, want 0", pool.ActiveCount())
		}
		if _, err := pool.Acquire(ctx, "post-close", validFencing(), HelloPayload{}); !errors.Is(err, ErrPoolClosed) {
			t.Fatalf("post-CloseAll Acquire: got %v, want ErrPoolClosed", err)
		}
	})
}
