package worker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestBroker_RoundTripAndConcurrentPing(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})

	client, srvErr := startInProcPair(t, 5555, "worker-broker-1", func(ctx context.Context, f FencingHeader, req ExecutePayload) ResultPayload {
		broker := BrokerCallerFromContext(ctx)
		if broker == nil {
			return ResultPayload{StepID: req.StepID, Success: false, Error: "missing broker caller", ExitCode: 1}
		}

		// Issue broker call while execute is active.
		bResp, err := broker.CallBroker(ctx, BrokerRequestPayload{
			Op:   BrokerOpStartRun,
			Data: json.RawMessage(`{"step_id":"s1"}`),
		})
		if err != nil || !bResp.OK {
			return ResultPayload{StepID: req.StepID, Success: false, Error: "start_run failed", ExitCode: 1}
		}

		close(started)
		<-release

		bResp2, err := broker.CallBroker(ctx, BrokerRequestPayload{
			Op:   BrokerOpReconcileUsage,
			Data: json.RawMessage(`{"turn_index":1,"prompt_tokens":10,"completion_tokens":5}`),
		})
		if err != nil || !bResp2.OK {
			return ResultPayload{StepID: req.StepID, Success: false, Error: "reconcile failed", ExitCode: 1}
		}

		return ResultPayload{
			StepID:           req.StepID,
			Success:          true,
			Summary:          "broker-ok",
			Outcome:          "completed",
			Cause:            "completed",
			StepStatus:       "complete",
			TurnsUsed:        1,
			PromptTokens:     10,
			CompletionTokens: 5,
			TotalTokens:      15,
		}
	})
	defer func() { _ = client.Close() }()

	var brokerCalls atomic.Int32
	client.SetBrokerHandler(func(ctx context.Context, f FencingHeader, req BrokerRequestPayload) BrokerResponsePayload {
		brokerCalls.Add(1)
		return BrokerResponsePayload{OK: true, Data: json.RawMessage(`{"accepted":true}`)}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if _, _, err := client.Handshake(ctx, validFencing(), HelloPayload{AgentType: "coding"}); err != nil {
		t.Fatalf("Handshake: %v", err)
	}

	var execRes ResultPayload
	var execErr error
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		execRes, execErr = client.Execute(ctx, ExecutePayload{StepID: "s1"})
	}()

	<-started
	// Concurrent Ping while Execute + Broker are active must not block.
	if _, err := client.Ping(ctx, 42); err != nil {
		t.Fatalf("concurrent Ping failed: %v", err)
	}
	close(release)
	wg.Wait()

	if execErr != nil || !execRes.Success || execRes.TotalTokens != 15 {
		t.Fatalf("Execute: res=%+v err=%v", execRes, execErr)
	}
	if brokerCalls.Load() != 2 {
		t.Fatalf("brokerCalls = %d, want 2", brokerCalls.Load())
	}

	_, _ = client.Shutdown(ctx, "done")
	_ = client.Close()
	if err := <-srvErr; err != nil {
		t.Fatalf("server err: %v", err)
	}
}

func TestBroker_FencingMismatchRejected(t *testing.T) {
	p2cR, p2cW := io.Pipe()
	c2pR, c2pW := io.Pipe()

	client, err := NewClient(ClientConfig{
		Reader:      c2pR,
		Writer:      p2cW,
		ExpectedPID: 7777,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = c2pW.Close()
		_ = client.Close()
	}()

	var called atomic.Bool
	client.SetBrokerHandler(func(ctx context.Context, f FencingHeader, req BrokerRequestPayload) BrokerResponsePayload {
		called.Store(true)
		return BrokerResponsePayload{OK: true}
	})

	go func() {
		fr := NewFrameReader(p2cR)
		fw := NewFrameWriter(c2pW)
		hello, err := fr.ReadEnvelope()
		if err != nil {
			return
		}
		good := *hello.Fencing
		good.PID = 7777
		good.BootNonce = "worker-nonce"
		ready, _ := NewEnvelope(MsgReady, hello.RequestID, 0, &good, ReadyPayload{})
		_, _ = fw.WriteEnvelope(ready)

		// Send broker_req with mismatched epoch.
		stale := good
		stale.WorkerEpoch++
		badReq, _ := NewEnvelope(MsgBrokerRequest, "b1", 0, &stale, BrokerRequestPayload{Op: BrokerOpLoadTask})
		_, _ = fw.WriteEnvelope(badReq)
		_ = c2pW.Close()
		_ = p2cR.Close()
	}()

	if _, _, err := client.Handshake(context.Background(), validFencing(), HelloPayload{}); err != nil {
		t.Fatalf("Handshake: %v", err)
	}
	<-client.Done()
	if !errors.Is(client.Err(), ErrFencingMismatch) {
		t.Fatalf("expected ErrFencingMismatch on stale broker_req, got %v", client.Err())
	}
	if called.Load() {
		t.Fatal("broker handler must NOT be called on fencing mismatch")
	}
}

func TestClient_RejectsDuplicateActiveRequestID(t *testing.T) {
	p2cR, p2cW := io.Pipe()
	c2pR, c2pW := io.Pipe()

	client, err := NewClient(ClientConfig{
		Reader: c2pR,
		Writer: p2cW,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = c2pW.Close()
		_ = client.Close()
	}()

	// Drain outbound frames without replying so the first request stays pending.
	go func() {
		_, _ = io.Copy(io.Discard, p2cR)
	}()

	f := validFencing()
	client.mu.Lock()
	client.handshakeDone = true
	client.boundFencing = f
	client.mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = client.ExecuteWithID(ctx, "dup-id", ExecutePayload{StepID: "s1"})
	}()

	// Wait until dup-id is registered in pending.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		client.mu.Lock()
		_, exists := client.pending["dup-id"]
		client.mu.Unlock()
		if exists {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	_, err = client.ExecuteWithID(ctx, "dup-id", ExecutePayload{StepID: "s2"})
	if !errors.Is(err, ErrInvalidRequestID) {
		t.Fatalf("duplicate active request_id: got %v, want ErrInvalidRequestID", err)
	}
	cancel()
	wg.Wait()
}

func TestPool_RetireDuringAcquireDoesNotResurrect(t *testing.T) {
	started := make(chan struct{})
	proceed := make(chan struct{})

	pool := NewPool(PoolConfig{
		MaxWorkers:    2,
		ShutdownGrace: 2 * time.Second,
		LaunchConfig:  helperLaunchConfig("normal"),
		Launcher: func(ctx context.Context, cfg LaunchConfig) (*ManagedWorker, error) {
			close(started)
			<-proceed
			return Launch(ctx, cfg)
		},
	})
	defer func() { _ = pool.CloseAll(context.Background()) }()

	acquireErrCh := make(chan error, 1)
	go func() {
		_, err := pool.Acquire(context.Background(), "slot-race", validFencing(), HelloPayload{})
		acquireErrCh <- err
	}()

	<-started
	retireErrCh := make(chan error, 1)
	go func() {
		retireErrCh <- pool.Retire(context.Background(), "slot-race", "retired early")
	}()
	// Wait until Retire removes the active reservation before allowing launch to continue.
	deadline := time.Now().Add(2 * time.Second)
	for pool.ActiveCount() != 0 {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for Retire to cancel in-flight reservation")
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(proceed)

	if err := <-retireErrCh; err != nil {
		t.Fatalf("Retire: %v", err)
	}
	err := <-acquireErrCh
	if err == nil {
		t.Fatal("expected Acquire to fail when retired during launch")
	}
	if pool.ActiveCount() != 0 {
		t.Fatalf("key was resurrected after Retire during Acquire: active=%d", pool.ActiveCount())
	}
}
