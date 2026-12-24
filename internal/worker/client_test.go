package worker

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"
)

func startInProcPair(t *testing.T, pid int, bootNonce string, handler ExecuteHandler) (*Client, <-chan error) {
	t.Helper()
	p2cR, p2cW := io.Pipe()
	c2pR, c2pW := io.Pipe()

	srvErr := make(chan error, 1)
	go func() {
		srvErr <- RunStdio(context.Background(), StdioConfig{
			Stdin:     p2cR,
			Stdout:    c2pW,
			Stderr:    io.Discard,
			PID:       pid,
			BootNonce: bootNonce,
			Handler:   handler,
		})
		_ = c2pW.Close()
		_ = p2cR.Close()
	}()

	client, err := NewClient(ClientConfig{
		Reader:      c2pR,
		Writer:      p2cW,
		ExpectedPID: pid,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	return client, srvErr
}

func TestClient_HandshakePingExecuteCancelShutdown(t *testing.T) {
	started := make(chan struct{})
	client, srvErr := startInProcPair(t, 4321, "worker-nonce-1", func(ctx context.Context, f FencingHeader, req ExecutePayload) ResultPayload {
		if req.StepID == "cancel-me" {
			close(started)
			<-ctx.Done()
			return ResultPayload{StepID: req.StepID, Success: false, Error: "cancelled", ExitCode: 1}
		}
		return ResultPayload{StepID: req.StepID, Success: true, Summary: "ok:" + req.StepID, ExitCode: 0}
	})
	defer func() { _ = client.Close() }()

	f := validFencing()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Handshake
	bound, ready, err := client.Handshake(ctx, f, HelloPayload{AgentType: "coding"})
	if err != nil {
		t.Fatalf("Handshake: %v", err)
	}
	if bound.PID != 4321 || bound.BootNonce != "worker-nonce-1" {
		t.Fatalf("unexpected bound fencing: %+v", bound)
	}
	if len(ready.Capabilities) == 0 {
		t.Fatalf("expected non-empty capabilities in ready: %+v", ready)
	}

	// Ping
	pong, err := client.Ping(ctx, 123456)
	if err != nil {
		t.Fatalf("Ping: %v", err)
	}
	if pong.TimestampUnix != 123456 {
		t.Fatalf("pong timestamp = %d, want 123456", pong.TimestampUnix)
	}

	// Back-to-back sequential executes
	res1, err := client.Execute(ctx, ExecutePayload{StepID: "step-1"})
	if err != nil || !res1.Success || res1.Summary != "ok:step-1" {
		t.Fatalf("Execute 1: res=%+v err=%v", res1, err)
	}
	res2, err := client.Execute(ctx, ExecutePayload{StepID: "step-2"})
	if err != nil || !res2.Success || res2.Summary != "ok:step-2" {
		t.Fatalf("Execute 2: res=%+v err=%v", res2, err)
	}

	// Execute + Cancel targeting explicit ID
	execDone := make(chan ResultPayload, 1)
	execErr := make(chan error, 1)
	go func() {
		r, e := client.ExecuteWithID(ctx, "req-cancel-target", ExecutePayload{StepID: "cancel-me"})
		execDone <- r
		execErr <- e
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("timed out waiting for cancellable execute to start")
	}
	if err := client.Cancel(ctx, "req-cancel-target", "operator cancel"); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if e := <-execErr; e != nil {
		t.Fatalf("ExecuteWithID after cancel returned error: %v", e)
	}
	r := <-execDone
	if r.Success || r.StepID != "cancel-me" {
		t.Fatalf("unexpected cancelled result: %+v", r)
	}

	// Shutdown
	ack, err := client.Shutdown(ctx, "done")
	if err != nil || ack.Reason != "done" {
		t.Fatalf("Shutdown: ack=%+v err=%v", ack, err)
	}
	_ = client.Close()
	if err := <-srvErr; err != nil {
		t.Fatalf("server returned error: %v", err)
	}
}

func TestClient_HandshakeRejectsPIDAndAssignmentAndBootNonceMismatch(t *testing.T) {
	t.Run("pid mismatch", func(t *testing.T) {
		p2cR, p2cW := io.Pipe()
		c2pR, c2pW := io.Pipe()
		go func() {
			_ = RunStdio(context.Background(), StdioConfig{
				Stdin:     p2cR,
				Stdout:    c2pW,
				Stderr:    io.Discard,
				PID:       9999,
				BootNonce: "nonce-ok",
			})
			_ = c2pW.Close()
			_ = p2cR.Close()
		}()
		client, err := NewClient(ClientConfig{
			Reader:      c2pR,
			Writer:      p2cW,
			ExpectedPID: 1234, // mismatch!
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = client.Close() }()

		_, _, err = client.Handshake(context.Background(), validFencing(), HelloPayload{})
		if !errors.Is(err, ErrFencingMismatch) {
			t.Fatalf("got err=%v, want ErrFencingMismatch", err)
		}
	})

	t.Run("assignment mismatch", func(t *testing.T) {
		p2cR, p2cW := io.Pipe()
		c2pR, c2pW := io.Pipe()
		go func() {
			fr := NewFrameReader(p2cR)
			fw := NewFrameWriter(c2pW)
			hello, err := fr.ReadEnvelope()
			if err != nil {
				return
			}
			bad := *hello.Fencing
			bad.AssignmentID = "wrong-assignment"
			bad.PID = 1234
			bad.BootNonce = "nonce-1"
			env, _ := NewEnvelope(MsgReady, hello.RequestID, 0, &bad, ReadyPayload{})
			_, _ = fw.WriteEnvelope(env)
			_ = c2pW.Close()
			_ = p2cR.Close()
		}()
		client, err := NewClient(ClientConfig{
			Reader:      c2pR,
			Writer:      p2cW,
			ExpectedPID: 1234,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = client.Close() }()

		_, _, err = client.Handshake(context.Background(), validFencing(), HelloPayload{})
		if !errors.Is(err, ErrFencingMismatch) {
			t.Fatalf("got err=%v, want ErrFencingMismatch", err)
		}
	})

	t.Run("empty boot nonce rejected", func(t *testing.T) {
		p2cR, p2cW := io.Pipe()
		c2pR, c2pW := io.Pipe()
		go func() {
			fr := NewFrameReader(p2cR)
			fw := NewFrameWriter(c2pW)
			hello, err := fr.ReadEnvelope()
			if err != nil {
				return
			}
			// Raw frame with empty boot_nonce fails FrameReader validation -> ErrInvalidFencing.
			bad := *hello.Fencing
			bad.BootNonce = ""
			raw := `{"version":1,"type":"ready","request_id":"` + hello.RequestID + `","seq":1,"fencing":{"project_id":"` + bad.ProjectID + `","worker_id":"` + bad.WorkerID + `","worker_instance_id":"` + bad.WorkerInstanceID + `","worker_epoch":3,"assignment_id":"` + bad.AssignmentID + `","run_id":"` + bad.RunID + `","pid":1234,"boot_nonce":"","parent_boot_nonce":"` + bad.ParentBootNonce + `"}}` + "\n"
			_, _ = io.WriteString(c2pW, raw)
			_ = fw
			_ = c2pW.Close()
			_ = p2cR.Close()
		}()
		client, err := NewClient(ClientConfig{
			Reader:      c2pR,
			Writer:      p2cW,
			ExpectedPID: 1234,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = client.Close() }()

		_, _, err = client.Handshake(context.Background(), validFencing(), HelloPayload{})
		if !errors.Is(err, ErrInvalidFencing) {
			t.Fatalf("got err=%v, want ErrInvalidFencing", err)
		}
	})
}

func TestClient_EOFAndCrashWakesPendingWaiters(t *testing.T) {
	p2cR, p2cW := io.Pipe()
	c2pR, c2pW := io.Pipe()

	client, err := NewClient(ClientConfig{
		Reader: c2pR,
		Writer: p2cW,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()

	// Drain hello and close stdout abruptly (simulating worker crash).
	go func() {
		fr := NewFrameReader(p2cR)
		_, _ = fr.ReadEnvelope()
		_ = c2pW.Close()
		_ = p2cR.Close()
	}()

	_, _, err = client.Handshake(context.Background(), validFencing(), HelloPayload{})
	if err == nil {
		t.Fatal("expected error when worker crashes during handshake")
	}
	select {
	case <-client.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("client.Done() not closed after EOF")
	}
}

type blockingWriteCloser struct {
	block   chan struct{}
	unblock chan struct{}
	io.WriteCloser
}

func (b *blockingWriteCloser) Write(p []byte) (int, error) {
	// Allow initial hello write; block subsequent broker_busy writes until unblocked.
	select {
	case <-b.block:
		<-b.unblock
	default:
	}
	return b.WriteCloser.Write(p)
}

func TestClient_BrokerBusyDoesNotBlockReadLoop(t *testing.T) {
	p2cR, p2cW := io.Pipe()
	c2pR, c2pW := io.Pipe()

	blockCh := make(chan struct{})
	unblockCh := make(chan struct{})
	bw := &blockingWriteCloser{
		block:       blockCh,
		unblock:     unblockCh,
		WriteCloser: p2cW,
	}

	client, err := NewClient(ClientConfig{
		Reader:      c2pR,
		Writer:      bw,
		ExpectedPID: 7777,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer func() {
		close(unblockCh)
		_ = client.Close()
	}()

	// Block broker handler slots so additional broker requests hit broker_busy.
	releaseHandlers := make(chan struct{})
	client.SetBrokerHandler(func(_ context.Context, _ FencingHeader, _ BrokerRequestPayload) BrokerResponsePayload {
		<-releaseHandlers
		return BrokerResponsePayload{OK: true}
	})

	// Simulate worker side: respond to hello, flood broker requests past maxConcurrentBrokerRequests,
	// then send MsgPong and close stdout.
	go func() {
		fr := NewFrameReader(p2cR)
		fw := NewFrameWriter(c2pW)
		hello, err := fr.ReadEnvelope()
		if err != nil {
			return
		}
		f := *hello.Fencing
		f.PID = 7777
		f.BootNonce = "busy-test-nonce"
		readyEnv, _ := NewEnvelope(MsgReady, hello.RequestID, 0, &f, ReadyPayload{Capabilities: []string{"stdio-v1"}})
		_, _ = fw.WriteEnvelope(readyEnv)

		// Arm writer blocking after handshake so broker_busy replies block on Write.
		close(blockCh)

		for i := 0; i < maxConcurrentBrokerRequests+brokerBusyQueueSize+4; i++ {
			reqEnv, _ := NewEnvelope(MsgBrokerRequest, "br-"+string(rune('a'+i%26))+"-"+itoa(i), 0, &f, BrokerRequestPayload{Op: BrokerOpLoadTask})
			_, _ = fw.WriteEnvelope(reqEnv)
		}
		_ = c2pW.Close()
		_ = p2cR.Close()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, _, err := client.Handshake(ctx, validFencing(), HelloPayload{AgentType: "coding"}); err != nil {
		t.Fatalf("Handshake: %v", err)
	}

	// readLoop MUST still observe EOF and close client.Done() promptly even while
	// outbound broker_busy writes are blocked.
	select {
	case <-client.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("readLoop stalled on broker_busy write and failed to observe EOF")
	}
	close(releaseHandlers)
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
