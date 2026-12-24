package worker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestStdioLifecycle_HelloPingExecuteCancelShutdown(t *testing.T) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	var stderr bytes.Buffer

	started := make(chan struct{})
	errCh := make(chan error, 1)
	go func() {
		errCh <- RunStdio(context.Background(), StdioConfig{
			Stdin:     inR,
			Stdout:    outW,
			Stderr:    &stderr,
			PID:       9876,
			BootNonce: "worker-boot-1",
			Handler: func(ctx context.Context, fencing FencingHeader, req ExecutePayload) ResultPayload {
				if req.StepID == "step-cancel" {
					close(started)
					<-ctx.Done()
					return ResultPayload{StepID: req.StepID, Success: false, Error: "cancelled", ExitCode: 1}
				}
				return ResultPayload{StepID: req.StepID, Success: true, Summary: "ok:" + fencing.BootNonce, ExitCode: 0}
			},
		})
		_ = outW.Close()
	}()

	fw := NewFrameWriter(inW)
	fr := NewFrameReader(outR)
	f := validFencing()

	// 1. Hello -> Ready
	hello, _ := NewEnvelope(MsgHello, "req-hello", 0, &f, HelloPayload{AgentType: "coding"})
	if _, err := fw.WriteEnvelope(hello); err != nil {
		t.Fatal(err)
	}
	ready, err := fr.ReadEnvelope()
	if err != nil {
		t.Fatalf("read ready: %v", err)
	}
	if ready.Type != MsgReady || ready.RequestID != "req-hello" {
		t.Fatalf("unexpected ready: %+v", ready)
	}
	if ready.Fencing == nil || ready.Fencing.PID != 9876 || ready.Fencing.BootNonce != "worker-boot-1" {
		t.Fatalf("unexpected worker fencing on ready: %+v", ready.Fencing)
	}
	if ready.Fencing.ParentBootNonce != f.ParentBootNonce {
		t.Fatalf("parent_boot_nonce = %q, want %q", ready.Fencing.ParentBootNonce, f.ParentBootNonce)
	}

	bound := *ready.Fencing

	// 2. Ping -> Pong
	ping, _ := NewEnvelope(MsgPing, "req-ping", 0, &bound, PingPayload{TimestampUnix: 12345})
	if _, err := fw.WriteEnvelope(ping); err != nil {
		t.Fatal(err)
	}
	pong, err := fr.ReadEnvelope()
	if err != nil {
		t.Fatalf("read pong: %v", err)
	}
	if pong.Type != MsgPong || pong.RequestID != "req-ping" {
		t.Fatalf("unexpected pong: %+v", pong)
	}

	// 3. Execute -> Result
	execEnv, _ := NewEnvelope(MsgExecute, "req-exec-1", 0, &bound, ExecutePayload{StepID: "step-1"})
	if _, err := fw.WriteEnvelope(execEnv); err != nil {
		t.Fatal(err)
	}
	resEnv, err := fr.ReadEnvelope()
	if err != nil {
		t.Fatalf("read result: %v", err)
	}
	if resEnv.Type != MsgResult || resEnv.RequestID != "req-exec-1" {
		t.Fatalf("unexpected result: %+v", resEnv)
	}
	p, err := resEnv.DecodePayload()
	if err != nil {
		t.Fatal(err)
	}
	rp := p.(ResultPayload)
	if !rp.Success || rp.Summary != "ok:worker-boot-1" {
		t.Fatalf("unexpected result payload: %+v", rp)
	}

	// 4. Execute + Cancel
	execCancel, _ := NewEnvelope(MsgExecute, "req-exec-2", 0, &bound, ExecutePayload{StepID: "step-cancel"})
	if _, err := fw.WriteEnvelope(execCancel); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for cancellable execute")
	}
	cancelEnv, _ := NewEnvelope(MsgCancel, "req-cancel", 0, nil, CancelPayload{TargetRequestID: "req-exec-2", Reason: "stop"})
	if _, err := fw.WriteEnvelope(cancelEnv); err != nil {
		t.Fatal(err)
	}
	cancelRes, err := fr.ReadEnvelope()
	if err != nil {
		t.Fatalf("read cancelled result: %v", err)
	}
	if cancelRes.RequestID != "req-exec-2" {
		t.Fatalf("expected cancelled result for req-exec-2, got %q", cancelRes.RequestID)
	}

	// 5. Shutdown -> ShutdownAck + clean exit
	shutEnv, _ := NewEnvelope(MsgShutdown, "req-shut", 0, nil, ShutdownPayload{Reason: "finished"})
	if _, err := fw.WriteEnvelope(shutEnv); err != nil {
		t.Fatal(err)
	}
	ackEnv, err := fr.ReadEnvelope()
	if err != nil {
		t.Fatalf("read shutdown_ack: %v", err)
	}
	if ackEnv.Type != MsgShutdownAck || ackEnv.RequestID != "req-shut" {
		t.Fatalf("unexpected shutdown_ack: %+v", ackEnv)
	}

	_ = inW.Close()
	if err := <-errCh; err != nil {
		t.Fatalf("RunStdio returned error on clean shutdown: %v", err)
	}
	if stderr.Len() != 0 {
		t.Fatalf("expected empty stderr on clean lifecycle, got: %s", stderr.String())
	}
}

func TestStdioLifecycle_CleanEOF(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := RunStdio(context.Background(), StdioConfig{
		Stdin:  strings.NewReader(""),
		Stdout: &stdout,
		Stderr: &stderr,
	})
	if err != nil {
		t.Fatalf("clean EOF returned error: %v", err)
	}
	if stdout.Len() != 0 {
		t.Fatalf("expected empty stdout on immediate EOF, got %q", stdout.String())
	}
}

func TestStdioLifecycle_MalformedInputWritesNDJSONErrorAndStderr(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := RunStdio(context.Background(), StdioConfig{
		Stdin:  strings.NewReader("{not-valid-json}\n"),
		Stdout: &stdout,
		Stderr: &stderr,
	})
	if !errors.Is(err, ErrMalformedMessage) {
		t.Fatalf("got err=%v, want ErrMalformedMessage", err)
	}
	if stderr.Len() == 0 {
		t.Fatal("expected diagnostic message on stderr")
	}

	fr := NewFrameReader(&stdout)
	env, readErr := fr.ReadEnvelope()
	if readErr != nil {
		t.Fatalf("stdout must contain valid NDJSON error frame, got: %v (raw=%q)", readErr, stdout.String())
	}
	if env.Type != MsgError {
		t.Fatalf("expected MsgError on stdout, got %q", env.Type)
	}
}

func TestStdioLifecycle_RejectsFencingMismatch(t *testing.T) {
	f := validFencing()
	fWrong := f
	fWrong.WorkerEpoch = f.WorkerEpoch + 1

	var in bytes.Buffer
	fw := NewFrameWriter(&in)
	hello, _ := NewEnvelope(MsgHello, "r1", 0, &f, HelloPayload{})
	execWrong, _ := NewEnvelope(MsgExecute, "r2", 0, &fWrong, ExecutePayload{StepID: "step-1"})
	_, _ = fw.WriteEnvelope(hello)
	_, _ = fw.WriteEnvelope(execWrong)

	var stdout, stderr bytes.Buffer
	err := RunStdio(context.Background(), StdioConfig{
		Stdin:     &in,
		Stdout:    &stdout,
		Stderr:    &stderr,
		PID:       111,
		BootNonce: "nonce-1",
	})
	if !errors.Is(err, ErrFencingMismatch) {
		t.Fatalf("got err=%v, want ErrFencingMismatch", err)
	}
}

func TestStdioLifecycle_RejectsFencingMismatchOnPingCancelShutdown(t *testing.T) {
	f := validFencing()
	fWrong := f
	fWrong.WorkerEpoch = f.WorkerEpoch + 1

	cases := []struct {
		name string
		send func(fw *FrameWriter) error
	}{
		{
			name: "ping",
			send: func(fw *FrameWriter) error {
				env, err := NewEnvelope(MsgPing, "r2", 0, &fWrong, PingPayload{TimestampUnix: 1})
				if err != nil {
					return err
				}
				_, err = fw.WriteEnvelope(env)
				return err
			},
		},
		{
			name: "cancel",
			send: func(fw *FrameWriter) error {
				env, err := NewEnvelope(MsgCancel, "r2", 0, &fWrong, CancelPayload{TargetRequestID: "r-x"})
				if err != nil {
					return err
				}
				_, err = fw.WriteEnvelope(env)
				return err
			},
		},
		{
			name: "shutdown",
			send: func(fw *FrameWriter) error {
				env, err := NewEnvelope(MsgShutdown, "r2", 0, &fWrong, ShutdownPayload{Reason: "bad"})
				if err != nil {
					return err
				}
				_, err = fw.WriteEnvelope(env)
				return err
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var in bytes.Buffer
			fw := NewFrameWriter(&in)
			hello, _ := NewEnvelope(MsgHello, "r1", 0, &f, HelloPayload{})
			if _, err := fw.WriteEnvelope(hello); err != nil {
				t.Fatal(err)
			}
			if err := tc.send(fw); err != nil {
				t.Fatal(err)
			}

			var stdout, stderr bytes.Buffer
			err := RunStdio(context.Background(), StdioConfig{
				Stdin:     &in,
				Stdout:    &stdout,
				Stderr:    &stderr,
				PID:       111,
				BootNonce: "nonce-1",
			})
			if !errors.Is(err, ErrFencingMismatch) {
				t.Fatalf("got err=%v, want ErrFencingMismatch", err)
			}
			if stderr.Len() == 0 {
				t.Fatal("expected stderr diagnostic on fencing mismatch")
			}

			fr := NewFrameReader(&stdout)
			// First frame is Ready for hello.
			ready, err := fr.ReadEnvelope()
			if err != nil || ready.Type != MsgReady {
				t.Fatalf("expected MsgReady, got %+v err=%v", ready, err)
			}
			errEnv, err := fr.ReadEnvelope()
			if err != nil || errEnv.Type != MsgError {
				t.Fatalf("expected MsgError, got %+v err=%v", errEnv, err)
			}
			ep := mustDecodeError(t, errEnv)
			if ep.Code != "fencing_mismatch" || !ep.Fatal {
				t.Fatalf("unexpected error payload: %+v", ep)
			}
		})
	}
}

func TestStdioLifecycle_DuplicateHelloAndPreHandshake(t *testing.T) {
	f := validFencing()

	t.Run("duplicate hello", func(t *testing.T) {
		var in bytes.Buffer
		fw := NewFrameWriter(&in)
		h1, _ := NewEnvelope(MsgHello, "r1", 0, &f, HelloPayload{})
		h2, _ := NewEnvelope(MsgHello, "r2", 0, &f, HelloPayload{})
		_, _ = fw.WriteEnvelope(h1)
		_, _ = fw.WriteEnvelope(h2)

		var stdout, stderr bytes.Buffer
		err := RunStdio(context.Background(), StdioConfig{
			Stdin:     &in,
			Stdout:    &stdout,
			Stderr:    &stderr,
			PID:       111,
			BootNonce: "nonce-1",
		})
		if !errors.Is(err, ErrMalformedMessage) {
			t.Fatalf("got err=%v, want ErrMalformedMessage", err)
		}
		if stderr.Len() == 0 {
			t.Fatal("expected stderr log on duplicate hello")
		}
		fr := NewFrameReader(&stdout)
		if _, err := fr.ReadEnvelope(); err != nil {
			t.Fatalf("read ready: %v", err)
		}
		errEnv, err := fr.ReadEnvelope()
		if err != nil || errEnv.Type != MsgError {
			t.Fatalf("expected MsgError, got %+v err=%v", errEnv, err)
		}
		if ep := mustDecodeError(t, errEnv); ep.Code != "unexpected_hello" || !ep.Fatal {
			t.Fatalf("unexpected error payload: %+v", ep)
		}
	})

	preCases := []struct {
		name string
		env  func() Envelope
	}{
		{
			name: "ping before hello",
			env: func() Envelope {
				e, _ := NewEnvelope(MsgPing, "r1", 0, nil, PingPayload{TimestampUnix: 1})
				return e
			},
		},
		{
			name: "execute before hello",
			env: func() Envelope {
				e, _ := NewEnvelope(MsgExecute, "r1", 0, &f, ExecutePayload{StepID: "s1"})
				return e
			},
		},
		{
			name: "cancel before hello",
			env: func() Envelope {
				e, _ := NewEnvelope(MsgCancel, "r1", 0, nil, CancelPayload{TargetRequestID: "r0"})
				return e
			},
		},
	}

	for _, tc := range preCases {
		t.Run(tc.name, func(t *testing.T) {
			var in bytes.Buffer
			fw := NewFrameWriter(&in)
			_, _ = fw.WriteEnvelope(tc.env())

			var stdout, stderr bytes.Buffer
			err := RunStdio(context.Background(), StdioConfig{
				Stdin:     &in,
				Stdout:    &stdout,
				Stderr:    &stderr,
				PID:       111,
				BootNonce: "nonce-1",
			})
			if !errors.Is(err, ErrMalformedMessage) {
				t.Fatalf("got err=%v, want ErrMalformedMessage", err)
			}
			if stderr.Len() == 0 {
				t.Fatalf("expected stderr log for %s", tc.name)
			}
			fr := NewFrameReader(&stdout)
			errEnv, err := fr.ReadEnvelope()
			if err != nil || errEnv.Type != MsgError {
				t.Fatalf("expected MsgError, got %+v err=%v", errEnv, err)
			}
			if ep := mustDecodeError(t, errEnv); ep.Code != "handshake_required" || !ep.Fatal {
				t.Fatalf("unexpected error payload: %+v", ep)
			}
		})
	}
}

func TestStdioLifecycle_WorkerBusyOverlapRejection(t *testing.T) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	var stderr bytes.Buffer

	started := make(chan struct{})
	release := make(chan struct{})
	errCh := make(chan error, 1)
	go func() {
		errCh <- RunStdio(context.Background(), StdioConfig{
			Stdin:     inR,
			Stdout:    outW,
			Stderr:    &stderr,
			PID:       111,
			BootNonce: "nonce-busy",
			Handler: func(ctx context.Context, _ FencingHeader, req ExecutePayload) ResultPayload {
				close(started)
				<-release
				return ResultPayload{StepID: req.StepID, Success: true, Summary: "done", ExitCode: 0}
			},
		})
		_ = outW.Close()
	}()

	fw := NewFrameWriter(inW)
	fr := NewFrameReader(outR)
	f := validFencing()

	hello, _ := NewEnvelope(MsgHello, "r-hello", 0, &f, HelloPayload{})
	_, _ = fw.WriteEnvelope(hello)
	readyEnv, err := fr.ReadEnvelope()
	if err != nil {
		t.Fatal(err)
	}
	bound := *readyEnv.Fencing

	exec1, _ := NewEnvelope(MsgExecute, "r-exec-1", 0, &bound, ExecutePayload{StepID: "step-1"})
	_, _ = fw.WriteEnvelope(exec1)
	<-started

	exec2, _ := NewEnvelope(MsgExecute, "r-exec-2", 0, &bound, ExecutePayload{StepID: "step-2"})
	_, _ = fw.WriteEnvelope(exec2)

	busyEnv, err := fr.ReadEnvelope()
	if err != nil {
		t.Fatalf("read busy error: %v", err)
	}
	if busyEnv.Type != MsgError || busyEnv.RequestID != "r-exec-2" {
		t.Fatalf("expected non-fatal MsgError for r-exec-2, got %+v", busyEnv)
	}
	if ep := mustDecodeError(t, busyEnv); ep.Code != "worker_busy" || ep.Fatal {
		t.Fatalf("unexpected busy payload: %+v", ep)
	}

	close(release)
	resEnv, err := fr.ReadEnvelope()
	if err != nil || resEnv.Type != MsgResult || resEnv.RequestID != "r-exec-1" {
		t.Fatalf("expected MsgResult for r-exec-1, got %+v err=%v", resEnv, err)
	}

	shut, _ := NewEnvelope(MsgShutdown, "r-shut", 0, nil, ShutdownPayload{})
	_, _ = fw.WriteEnvelope(shut)
	if _, err := fr.ReadEnvelope(); err != nil {
		t.Fatal(err)
	}
	_ = inW.Close()
	if err := <-errCh; err != nil {
		t.Fatalf("RunStdio: %v", err)
	}
}

func TestStdioLifecycle_CleanEOFDuringActiveExecution(t *testing.T) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	var stderr bytes.Buffer

	started := make(chan struct{})
	cancelled := make(chan struct{})
	errCh := make(chan error, 1)
	go func() {
		errCh <- RunStdio(context.Background(), StdioConfig{
			Stdin:     inR,
			Stdout:    outW,
			Stderr:    &stderr,
			PID:       111,
			BootNonce: "nonce-eof",
			Handler: func(ctx context.Context, _ FencingHeader, req ExecutePayload) ResultPayload {
				close(started)
				<-ctx.Done()
				close(cancelled)
				return ResultPayload{StepID: req.StepID, Success: false, Error: "cancelled on eof", ExitCode: 1}
			},
		})
		_ = outW.Close()
	}()

	fw := NewFrameWriter(inW)
	fr := NewFrameReader(outR)
	f := validFencing()

	hello, _ := NewEnvelope(MsgHello, "r-hello", 0, &f, HelloPayload{})
	_, _ = fw.WriteEnvelope(hello)
	readyEnv, err := fr.ReadEnvelope()
	if err != nil {
		t.Fatal(err)
	}
	bound := *readyEnv.Fencing

	execEnv, _ := NewEnvelope(MsgExecute, "r-exec", 0, &bound, ExecutePayload{StepID: "step-eof"})
	_, _ = fw.WriteEnvelope(execEnv)
	<-started

	// Close stdin cleanly while execution is in-flight.
	_ = inW.Close()

	select {
	case <-cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for active execution to be cancelled on EOF")
	}

	// Drain stdout frames until outW closes after RunStdio finishes waiting.
	for {
		if _, err := fr.ReadEnvelope(); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatalf("unexpected read error draining stdout: %v", err)
		}
	}

	if err := <-errCh; err != nil {
		t.Fatalf("RunStdio returned error on clean EOF during active execution: %v", err)
	}
}

func TestStdioLifecycle_IncompleteFrameEndToEnd(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := RunStdio(context.Background(), StdioConfig{
		Stdin:  strings.NewReader(`{"version":1,"type":"ping","request_id":"r1","seq":1}`),
		Stdout: &stdout,
		Stderr: &stderr,
	})
	if !errors.Is(err, ErrIncompleteFrame) {
		t.Fatalf("got err=%v, want ErrIncompleteFrame", err)
	}
	if stderr.Len() == 0 {
		t.Fatal("expected stderr log on incomplete frame")
	}
	fr := NewFrameReader(&stdout)
	errEnv, readErr := fr.ReadEnvelope()
	if readErr != nil || errEnv.Type != MsgError {
		t.Fatalf("expected MsgError on stdout, got %+v err=%v", errEnv, readErr)
	}
	if ep := mustDecodeError(t, errEnv); ep.Code != "incomplete_frame" || !ep.Fatal {
		t.Fatalf("unexpected error payload: %+v", ep)
	}
}

func TestStdioLifecycle_HandlerPanicRecovery(t *testing.T) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	var stderr bytes.Buffer

	errCh := make(chan error, 1)
	go func() {
		errCh <- RunStdio(context.Background(), StdioConfig{
			Stdin:     inR,
			Stdout:    outW,
			Stderr:    &stderr,
			PID:       111,
			BootNonce: "nonce-panic",
			Handler: func(ctx context.Context, _ FencingHeader, req ExecutePayload) ResultPayload {
				if req.StepID == "step-panic" {
					panic("boom")
				}
				return ResultPayload{StepID: req.StepID, Success: true, Summary: "recovered", ExitCode: 0}
			},
		})
		_ = outW.Close()
	}()

	fw := NewFrameWriter(inW)
	fr := NewFrameReader(outR)
	f := validFencing()

	hello, _ := NewEnvelope(MsgHello, "r-hello", 0, &f, HelloPayload{})
	_, _ = fw.WriteEnvelope(hello)
	readyEnv, err := fr.ReadEnvelope()
	if err != nil {
		t.Fatal(err)
	}
	bound := *readyEnv.Fencing

	execPanic, _ := NewEnvelope(MsgExecute, "r-panic", 0, &bound, ExecutePayload{StepID: "step-panic"})
	_, _ = fw.WriteEnvelope(execPanic)

	panicRes, err := fr.ReadEnvelope()
	if err != nil {
		t.Fatalf("read panic result: %v", err)
	}
	if panicRes.Type != MsgResult || panicRes.RequestID != "r-panic" {
		t.Fatalf("expected MsgResult for r-panic, got %+v", panicRes)
	}
	p, err := panicRes.DecodePayload()
	if err != nil {
		t.Fatal(err)
	}
	rp := p.(ResultPayload)
	if rp.Success || rp.ExitCode != 1 || !strings.Contains(rp.Error, "boom") {
		t.Fatalf("unexpected panic result payload: %+v", rp)
	}

	// Worker must remain usable after panic recovery (activeReqID cleared before MsgResult).
	execNext, _ := NewEnvelope(MsgExecute, "r-next", 0, &bound, ExecutePayload{StepID: "step-ok"})
	_, _ = fw.WriteEnvelope(execNext)
	nextRes, err := fr.ReadEnvelope()
	if err != nil || nextRes.Type != MsgResult || nextRes.RequestID != "r-next" {
		t.Fatalf("expected MsgResult for r-next, got %+v err=%v", nextRes, err)
	}

	shut, _ := NewEnvelope(MsgShutdown, "r-shut", 0, nil, ShutdownPayload{})
	_, _ = fw.WriteEnvelope(shut)
	if _, err := fr.ReadEnvelope(); err != nil {
		t.Fatal(err)
	}
	_ = inW.Close()
	if err := <-errCh; err != nil {
		t.Fatalf("RunStdio: %v", err)
	}
	if !strings.Contains(stderr.String(), "boom") {
		t.Fatalf("expected panic logged to stderr, got: %q", stderr.String())
	}
}

func mustDecodeError(t *testing.T, env Envelope) ErrorPayload {
	t.Helper()
	p, err := env.DecodePayload()
	if err != nil {
		t.Fatalf("DecodePayload: %v", err)
	}
	ep, ok := p.(ErrorPayload)
	if !ok {
		t.Fatalf("expected ErrorPayload, got %T", p)
	}
	return ep
}

func TestRunStdio_ShutdownServesFinalBrokerRPCs(t *testing.T) {
	p2cR, p2cW := io.Pipe()
	c2pR, c2pW := io.Pipe()

	execStarted := make(chan struct{})
	var rpcOps []BrokerOp
	var rpcMu sync.Mutex
	var handlerErr error

	srvErr := make(chan error, 1)
	go func() {
		srvErr <- RunStdio(context.Background(), StdioConfig{
			Stdin:         p2cR,
			Stdout:        c2pW,
			Stderr:        io.Discard,
			PID:           5555,
			BootNonce:     "shutdown-broker-nonce",
			ShutdownGrace: 3 * time.Second,
			Handler: func(ctx context.Context, _ FencingHeader, req ExecutePayload) ResultPayload {
				close(execStarted)
				<-ctx.Done()
				caller := BrokerCallerFromContext(ctx)
				if caller == nil {
					handlerErr = errors.New("missing broker caller")
					return ResultPayload{StepID: req.StepID, Success: false, Error: handlerErr.Error()}
				}
				bg := context.Background()
				r1, err := caller.CallBroker(bg, BrokerRequestPayload{Op: BrokerOpReconcileUsage})
				if err != nil || !r1.OK {
					handlerErr = fmt.Errorf("reconcile_usage failed: resp=%+v err=%v", r1, err)
					return ResultPayload{StepID: req.StepID, Success: false, Error: handlerErr.Error()}
				}
				r2, err := caller.CallBroker(bg, BrokerRequestPayload{Op: BrokerOpFinishRun})
				if err != nil || !r2.OK {
					handlerErr = fmt.Errorf("finish_run failed: resp=%+v err=%v", r2, err)
					return ResultPayload{StepID: req.StepID, Success: false, Error: handlerErr.Error()}
				}
				return ResultPayload{StepID: req.StepID, Success: true, Summary: "unwound-cleanly"}
			},
		})
		_ = c2pW.Close()
		_ = p2cR.Close()
	}()

	client, err := NewClient(ClientConfig{
		Reader:      c2pR,
		Writer:      p2cW,
		ExpectedPID: 5555,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer func() { _ = client.Close() }()

	client.SetBrokerHandler(func(_ context.Context, _ FencingHeader, req BrokerRequestPayload) BrokerResponsePayload {
		rpcMu.Lock()
		rpcOps = append(rpcOps, req.Op)
		rpcMu.Unlock()
		return BrokerResponsePayload{OK: true}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if _, _, err := client.Handshake(ctx, validFencing(), HelloPayload{AgentType: "coding"}); err != nil {
		t.Fatalf("Handshake: %v", err)
	}

	execErrCh := make(chan error, 1)
	go func() {
		_, err := client.Execute(ctx, ExecutePayload{StepID: "final-rpcs"})
		execErrCh <- err
	}()

	select {
	case <-execStarted:
	case <-ctx.Done():
		t.Fatal("timed out waiting for execute handler to start")
	}

	ack, err := client.Shutdown(ctx, "graceful stop")
	if err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if ack.Reason != "graceful stop" {
		t.Fatalf("Shutdown ack reason = %q, want %q", ack.Reason, "graceful stop")
	}
	if err := <-execErrCh; err != nil {
		t.Fatalf("Execute returned error: %v", err)
	}
	if handlerErr != nil {
		t.Fatalf("handler final broker RPC error: %v", handlerErr)
	}
	rpcMu.Lock()
	gotOps := append([]BrokerOp(nil), rpcOps...)
	rpcMu.Unlock()
	if len(gotOps) != 2 || gotOps[0] != BrokerOpReconcileUsage || gotOps[1] != BrokerOpFinishRun {
		t.Fatalf("expected final broker RPCs [reconcile_usage finish_run], got %v", gotOps)
	}
	_ = client.Close()
	if err := <-srvErr; err != nil {
		t.Fatalf("RunStdio returned error: %v", err)
	}
}
