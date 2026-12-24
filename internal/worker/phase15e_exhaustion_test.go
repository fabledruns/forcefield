package worker

import (
	"bytes"
	"context"
	"encoding/json"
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
	"unicode/utf8"
)

func phase15eBaseFencing(workerID, instanceID, assignmentID, runID string, epoch int64, pid int) FencingHeader {
	return FencingHeader{
		ProjectID:        "proj-15e",
		WorkerID:         workerID,
		WorkerInstanceID: instanceID,
		WorkerEpoch:      epoch,
		AssignmentID:     assignmentID,
		RunID:            runID,
		PID:              pid,
		BootNonce:        "boot-" + instanceID,
		ParentBootNonce:  "parent-15e",
	}
}

// newPhase15EClientPair creates a raw Client wired to in-memory pipes, returning
// the Client along with worker-side writer/reader so tests can inject arbitrary
// frames directly into the parent Client.
func newPhase15EClientPair(t *testing.T, expectedPID int, parentNonce string) (*Client, io.WriteCloser, *FrameReader) {
	t.Helper()
	p2wR, p2wW := io.Pipe()
	w2pR, w2pW := io.Pipe()
	c, err := NewClient(ClientConfig{
		Reader:          w2pR,
		Writer:          p2wW,
		ExpectedPID:     expectedPID,
		ParentBootNonce: parentNonce,
	})
	if err != nil {
		_ = p2wR.Close()
		_ = p2wW.Close()
		_ = w2pR.Close()
		_ = w2pW.Close()
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() {
		_ = c.Close()
		_ = p2wR.Close()
		_ = w2pW.Close()
	})
	return c, w2pW, NewFrameReader(p2wR)
}

// handshakeRawWorker performs a hello/ready handshake between Client and a raw
// worker-side FrameWriter/FrameReader pair.
func handshakeRawWorker(t *testing.T, c *Client, w2pW io.Writer, p2wFR *FrameReader, f FencingHeader) FencingHeader {
	t.Helper()
	type hsResult struct {
		bound FencingHeader
		err   error
	}
	ch := make(chan hsResult, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		b, _, err := c.Handshake(ctx, f, HelloPayload{AgentType: "test"})
		ch <- hsResult{bound: b, err: err}
	}()

	helloEnv, err := p2wFR.ReadEnvelope()
	if err != nil {
		t.Fatalf("read hello: %v", err)
	}
	if helloEnv.Type != MsgHello {
		t.Fatalf("expected hello, got %s", helloEnv.Type)
	}

	readyFencing := f
	readyEnv, err := NewEnvelope(MsgReady, helloEnv.RequestID, 0, &readyFencing, ReadyPayload{Capabilities: []string{"stdio-v1"}})
	if err != nil {
		t.Fatalf("build ready: %v", err)
	}
	fw := NewFrameWriter(w2pW)
	if _, err := fw.WriteEnvelope(readyEnv); err != nil {
		t.Fatalf("write ready: %v", err)
	}

	res := <-ch
	if res.err != nil {
		t.Fatalf("Handshake failed: %v", res.err)
	}
	return res.bound
}

// 1. Sustained broker saturation & recovery.
func TestPhase15E_ExhaustionBrokerSaturationAndRecovery(t *testing.T) {
	const (
		totalRequests = 64
		maxAllowed    = maxConcurrentBrokerRequests // 16
	)

	f := phase15eBaseFencing("worker-sat", "inst-sat", "asgn-sat", "run-sat", 1, 4100)
	c, w2pW, p2wFR := newPhase15EClientPair(t, f.PID, f.ParentBootNonce)

	var (
		active     atomic.Int64
		peakActive atomic.Int64
		handled    atomic.Int64
		allFull    = make(chan struct{})
		fullOnce   sync.Once
		gate       = make(chan struct{})
	)

	c.SetBrokerHandler(func(ctx context.Context, fencing FencingHeader, req BrokerRequestPayload) BrokerResponsePayload {
		cur := active.Add(1)
		defer active.Add(-1)
		for {
			prev := peakActive.Load()
			if cur <= prev || peakActive.CompareAndSwap(prev, cur) {
				break
			}
		}
		if cur >= maxAllowed {
			fullOnce.Do(func() { close(allFull) })
		}
		handled.Add(1)

		select {
		case <-gate:
			return BrokerResponsePayload{OK: true, Data: json.RawMessage(`{"status":"ok"}`)}
		case <-ctx.Done():
			return BrokerResponsePayload{OK: false, ErrorCode: "canceled", Error: ctx.Err().Error()}
		}
	})

	bound := handshakeRawWorker(t, c, w2pW, p2wFR, f)
	workerFW := NewFrameWriter(w2pW)
	// Advance sequence past handshake ready frame (seq 1).
	_, _ = workerFW.WriteEnvelope(Envelope{
		Version:   ProtocolVersion,
		Type:      MsgPong,
		RequestID: "seq-sync",
		Seq:       2,
		Fencing:   &bound,
		Payload:   json.RawMessage(`{}`),
	})

	// Collect all broker_resp frames in the background so the pipe never blocks.
	type respRec struct {
		reqID   string
		payload BrokerResponsePayload
	}
	respsCh := make(chan respRec, totalRequests+4)
	readerErrCh := make(chan error, 1)
	go func() {
		for {
			env, p, err := p2wFR.ReadEnvelopeDecoded()
			if err != nil {
				readerErrCh <- err
				close(respsCh)
				return
			}
			if env.Type == MsgBrokerResponse {
				respsCh <- respRec{reqID: env.RequestID, payload: p.(BrokerResponsePayload)}
			}
		}
	}()

	baseGoroutines := runtime.NumGoroutine()

	// Fire the first 16 requests to saturate the semaphore completely.
	for i := 0; i < maxAllowed; i++ {
		env, err := NewEnvelope(MsgBrokerRequest, fmt.Sprintf("sat-req-%02d", i), uint64(3+i), &bound, BrokerRequestPayload{
			Op: BrokerOpLoadTask,
		})
		if err != nil {
			t.Fatalf("NewEnvelope[%d]: %v", i, err)
		}
		if _, err := workerFW.WriteEnvelope(env); err != nil {
			t.Fatalf("WriteEnvelope[%d]: %v", i, err)
		}
	}

	select {
	case <-allFull:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for broker saturation (active=%d, peak=%d)", active.Load(), peakActive.Load())
	}

	// Fire the remaining 48+ requests while all 16 slots are blocked on gate.
	for i := maxAllowed; i < totalRequests; i++ {
		env, err := NewEnvelope(MsgBrokerRequest, fmt.Sprintf("sat-req-%02d", i), uint64(3+i), &bound, BrokerRequestPayload{
			Op: BrokerOpLoadTask,
		})
		if err != nil {
			t.Fatalf("NewEnvelope[%d]: %v", i, err)
		}
		if _, err := workerFW.WriteEnvelope(env); err != nil {
			t.Fatalf("WriteEnvelope[%d]: %v", i, err)
		}
	}

	// Wait for all 48 excess broker_busy responses before opening gate.
	var busyCount, okCount int
	deadline := time.After(5 * time.Second)
	for busyCount < totalRequests-maxAllowed {
		select {
		case r, ok := <-respsCh:
			if !ok {
				t.Fatalf("response stream closed early (busy=%d, ok=%d)", busyCount, okCount)
			}
			if r.payload.OK {
				okCount++
			} else if r.payload.ErrorCode == "broker_busy" {
				busyCount++
			} else {
				t.Fatalf("unexpected error response for %s: code=%q err=%q", r.reqID, r.payload.ErrorCode, r.payload.Error)
			}
		case <-deadline:
			t.Fatalf("timed out waiting for broker_busy responses: got %d/%d", busyCount, totalRequests-maxAllowed)
		}
	}

	if peak := peakActive.Load(); peak > maxAllowed {
		t.Fatalf("broker concurrency limit violated: peak=%d > max=%d", peak, maxAllowed)
	}

	// Release the slow gate and verify all 16 in-flight requests succeed.
	close(gate)
	deadline = time.After(5 * time.Second)
	for okCount+busyCount < totalRequests {
		select {
		case r, ok := <-respsCh:
			if !ok {
				t.Fatalf("response stream closed early after gate release (busy=%d, ok=%d)", busyCount, okCount)
			}
			if r.payload.OK {
				okCount++
			} else if r.payload.ErrorCode == "broker_busy" {
				busyCount++
			} else {
				t.Fatalf("unexpected response after gate release for %s: code=%q err=%q", r.reqID, r.payload.ErrorCode, r.payload.Error)
			}
		case <-deadline:
			t.Fatalf("timed out draining in-flight broker responses: ok=%d busy=%d total=%d", okCount, busyCount, totalRequests)
		}
	}

	if okCount != maxAllowed || busyCount != totalRequests-maxAllowed {
		t.Fatalf("unexpected counts: ok=%d (want %d), busy=%d (want %d)", okCount, maxAllowed, busyCount, totalRequests-maxAllowed)
	}

	// Verify immediate recovery: a follow-up broker request must succeed.
	recovEnv, err := NewEnvelope(MsgBrokerRequest, "recovery-req", uint64(3+totalRequests), &bound, BrokerRequestPayload{
		Op: BrokerOpReserveTurn,
	})
	if err != nil {
		t.Fatalf("NewEnvelope recovery: %v", err)
	}
	if _, err := workerFW.WriteEnvelope(recovEnv); err != nil {
		t.Fatalf("WriteEnvelope recovery: %v", err)
	}

	select {
	case r := <-respsCh:
		if r.reqID != "recovery-req" || !r.payload.OK {
			t.Fatalf("recovery request failed: reqID=%q ok=%v code=%q err=%q", r.reqID, r.payload.OK, r.payload.ErrorCode, r.payload.Error)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for recovery broker response")
	}

	if err := c.Close(); err != nil {
		t.Fatalf("Client.Close: %v", err)
	}
	_ = w2pW.Close()

	// Check goroutine count does not grow unboundedly.
	time.Sleep(50 * time.Millisecond)
	if after := runtime.NumGoroutine(); after > baseGoroutines+8 {
		t.Errorf("possible goroutine leak after saturation recovery: before=%d after=%d", baseGoroutines, after)
	}
	t.Logf("broker saturation verified: total=%d ok=%d busy=%d peakActive=%d handled=%d",
		totalRequests, okCount, busyCount, peakActive.Load(), handled.Load())
}

// 2. Malformed, oversized, and invalid-UTF-8 flooding under concurrent load.
func TestPhase15E_ExhaustionMalformedAndOversizedFlood(t *testing.T) {
	oversizedFrame := append([]byte(`{"version":1,"type":"ping","request_id":"big","seq":1,"payload":{"pad":"`), bytes.Repeat([]byte("A"), MaxFrameSize+4096)...)
	oversizedFrame = append(oversizedFrame, []byte("\"}}\n")...)

	cases := []struct {
		name     string
		frame    []byte
		wantErr  error
		wantCode string
	}{
		{
			name:     "oversized_gt_1MiB",
			frame:    oversizedFrame,
			wantErr:  ErrFrameTooLarge,
			wantCode: "frame_too_large",
		},
		{
			name:     "invalid_utf8",
			frame:    []byte("{\"version\":1,\"type\":\"ping\",\"request_id\":\"\xff\xfe\",\"seq\":1}\n"),
			wantErr:  ErrMalformedMessage,
			wantCode: "malformed_message",
		},
		{
			name:     "unknown_json_field",
			frame:    []byte("{\"version\":1,\"type\":\"ping\",\"request_id\":\"u1\",\"seq\":1,\"evil\":true}\n"),
			wantErr:  ErrMalformedMessage,
			wantCode: "malformed_message",
		},
		{
			name:     "trailing_tokens",
			frame:    []byte("{\"version\":1,\"type\":\"ping\",\"request_id\":\"t1\",\"seq\":1} {\"extra\":1}\n"),
			wantErr:  ErrMalformedMessage,
			wantCode: "malformed_message",
		},
		{
			name:     "zero_seq",
			frame:    []byte("{\"version\":1,\"type\":\"ping\",\"request_id\":\"z1\",\"seq\":0}\n"),
			wantErr:  ErrInvalidSequence,
			wantCode: "invalid_sequence",
		},
		{
			name:     "regressing_seq",
			frame:    []byte("{\"version\":1,\"type\":\"ping\",\"request_id\":\"r1\",\"seq\":1}\n"),
			wantErr:  ErrInvalidSequence,
			wantCode: "invalid_sequence",
		},
	}

	const concurrency = 4
	const rounds = 2

	baseGoroutines := runtime.NumGoroutine()

	for _, tc := range cases {
		t.Run("RunStdio/"+tc.name, func(t *testing.T) {
			var wg sync.WaitGroup
			for g := 0; g < concurrency; g++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for r := 0; r < rounds; r++ {
						var stderr bytes.Buffer
						var stdout bytes.Buffer
						var input bytes.Buffer
						if tc.name == "regressing_seq" {
							f := phase15eBaseFencing("w-seq", "i-seq", "a-seq", "r-seq", 1, 5000)
							hello, _ := NewEnvelope(MsgHello, "h-1", 5, &f, HelloPayload{})
							b, _ := json.Marshal(hello)
							input.Write(b)
							input.WriteByte('\n')
						}
						// Flood repeated invalid frames; RunStdio must abort promptly on the first.
						for k := 0; k < 8; k++ {
							input.Write(tc.frame)
						}

						ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
						err := RunStdio(ctx, StdioConfig{
							Stdin:     &input,
							Stdout:    &stdout,
							Stderr:    &stderr,
							PID:       5000,
							BootNonce: "bn-seq",
						})
						cancel()

						if !errors.Is(err, tc.wantErr) {
							t.Errorf("RunStdio(%s): got err=%v, want %v", tc.name, err, tc.wantErr)
						}
						if stderr.Len() == 0 {
							t.Errorf("RunStdio(%s): expected stderr diagnostic", tc.name)
						}
						if !strings.Contains(stdout.String(), tc.wantCode) {
							t.Errorf("RunStdio(%s): expected stdout error code %q, got %q", tc.name, tc.wantCode, stdout.String())
						}
					}
				}()
			}
			wg.Wait()
		})

		t.Run("Client/"+tc.name, func(t *testing.T) {
			var wg sync.WaitGroup
			for g := 0; g < concurrency; g++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for r := 0; r < rounds; r++ {
						p2wR, p2wW := io.Pipe()
						w2pR, w2pW := io.Pipe()
						c, err := NewClient(ClientConfig{
							Reader:          w2pR,
							Writer:          p2wW,
							ExpectedPID:     5000,
							ParentBootNonce: "parent-15e",
						})
						if err != nil {
							t.Errorf("NewClient: %v", err)
							_ = p2wR.Close()
							_ = p2wW.Close()
							_ = w2pR.Close()
							_ = w2pW.Close()
							continue
						}
						go func() {
							defer p2wR.Close()
							_, _ = io.Copy(io.Discard, p2wR)
						}()
						go func() {
							defer w2pW.Close()
							if tc.name == "regressing_seq" {
								_, _ = w2pW.Write([]byte("{\"version\":1,\"type\":\"pong\",\"request_id\":\"p-hi\",\"seq\":5}\n"))
							}
							for k := 0; k < 8; k++ {
								if _, err := w2pW.Write(tc.frame); err != nil {
									return
								}
							}
						}()

						select {
						case <-c.Done():
						case <-time.After(5 * time.Second):
							t.Errorf("Client(%s): timed out waiting for fatal rejection", tc.name)
							_ = c.Close()
							continue
						}
						if !errors.Is(c.Err(), tc.wantErr) {
							t.Errorf("Client(%s): got err=%v, want %v", tc.name, c.Err(), tc.wantErr)
						}
						_ = c.Close()
					}
				}()
			}
			wg.Wait()
		})
	}

	time.Sleep(50 * time.Millisecond)
	if after := runtime.NumGoroutine(); after > baseGoroutines+12 {
		t.Errorf("possible goroutine leak after malformed flood: before=%d after=%d", baseGoroutines, after)
	}
}

// 3. Cross-worker identity, epoch, PID, and BootNonce spoofing under load.
func TestPhase15E_SecurityCrossWorkerFencingSpoofing(t *testing.T) {
	mutations := []struct {
		name   string
		mutate func(*FencingHeader)
	}{
		{"WorkerID", func(f *FencingHeader) { f.WorkerID = "worker-evil" }},
		{"WorkerInstanceID", func(f *FencingHeader) { f.WorkerInstanceID = "inst-evil" }},
		{"WorkerEpoch", func(f *FencingHeader) { f.WorkerEpoch++ }},
		{"AssignmentID", func(f *FencingHeader) { f.AssignmentID = "asgn-evil" }},
		{"RunID", func(f *FencingHeader) { f.RunID = "run-evil" }},
		{"PID", func(f *FencingHeader) { f.PID += 999 }},
		{"BootNonce", func(f *FencingHeader) { f.BootNonce = "boot-evil" }},
		{"ParentBootNonce", func(f *FencingHeader) { f.ParentBootNonce = "parent-evil" }},
	}

	// Sibling healthy worker stays alive and responsive throughout all spoofing attacks.
	healthyF := phase15eBaseFencing("worker-healthy", "inst-healthy", "asgn-healthy", "run-healthy", 1, 6100)
	hInR, hInW := io.Pipe()
	hOutR, hOutW := io.Pipe()
	hStdioDone := make(chan error, 1)
	go func() {
		defer hOutW.Close()
		hStdioDone <- RunStdio(context.Background(), StdioConfig{
			Stdin:     hInR,
			Stdout:    hOutW,
			Stderr:    io.Discard,
			PID:       healthyF.PID,
			BootNonce: healthyF.BootNonce,
			Handler: func(ctx context.Context, f FencingHeader, req ExecutePayload) ResultPayload {
				return ResultPayload{StepID: req.StepID, Success: true, Summary: "ok"}
			},
		})
	}()
	hClient, err := NewClient(ClientConfig{
		Reader:          hOutR,
		Writer:          hInW,
		ExpectedPID:     healthyF.PID,
		ParentBootNonce: healthyF.ParentBootNonce,
	})
	if err != nil {
		t.Fatalf("healthy NewClient: %v", err)
	}
	defer func() {
		_, _ = hClient.Shutdown(context.Background(), "done")
		_ = hClient.Close()
		<-hStdioDone
	}()
	if _, _, err := hClient.Handshake(context.Background(), healthyF, HelloPayload{}); err != nil {
		t.Fatalf("healthy Handshake: %v", err)
	}

	// Run continuous healthy pings in the background while spoofed workers are attacked.
	stopHealthy := make(chan struct{})
	healthyErrCh := make(chan error, 1)
	go func() {
		for {
			select {
			case <-stopHealthy:
				healthyErrCh <- nil
				return
			default:
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				_, err := hClient.Ping(ctx, time.Now().Unix())
				cancel()
				if err != nil {
					healthyErrCh <- fmt.Errorf("sibling healthy ping failed: %w", err)
					return
				}
				time.Sleep(5 * time.Millisecond)
			}
		}
	}()

	// 3a. Worker -> Parent (Client) spoofing: all 8 fields must fail with ErrFencingMismatch.
	var wg sync.WaitGroup
	for idx, m := range mutations {
		idx, m := idx, m
		wg.Add(1)
		go func() {
			defer wg.Done()
			f := phase15eBaseFencing(
				fmt.Sprintf("worker-c-%d", idx),
				fmt.Sprintf("inst-c-%d", idx),
				fmt.Sprintf("asgn-c-%d", idx),
				fmt.Sprintf("run-c-%d", idx),
				int64(idx+1),
				6200+idx,
			)
			c, w2pW, p2wFR := newPhase15EClientPair(t, f.PID, f.ParentBootNonce)
			bound := handshakeRawWorker(t, c, w2pW, p2wFR, f)

			spoofed := bound
			m.mutate(&spoofed)

			fw := NewFrameWriter(w2pW)
			env, err := NewEnvelope(MsgBrokerRequest, "spoof-"+m.name, 2, &spoofed, BrokerRequestPayload{
				Op: BrokerOpLoadTask,
			})
			if err != nil {
				t.Errorf("Client spoof %s NewEnvelope: %v", m.name, err)
				return
			}
			if _, err := fw.WriteEnvelope(env); err != nil {
				t.Errorf("Client spoof %s WriteEnvelope: %v", m.name, err)
				return
			}

			select {
			case <-c.Done():
			case <-time.After(5 * time.Second):
				t.Errorf("Client spoof %s: timed out waiting for termination", m.name)
				return
			}
			if !errors.Is(c.Err(), ErrFencingMismatch) {
				t.Errorf("Client spoof %s: got err=%v, want ErrFencingMismatch", m.name, c.Err())
			}
		}()
	}

	// 3b. Parent -> Child (RunStdio) spoofing: test all 8 fields and report exact behavior.
	for idx, m := range mutations {
		idx, m := idx, m
		t.Run("RunStdio/"+m.name, func(t *testing.T) {
			f := phase15eBaseFencing(
				fmt.Sprintf("worker-s-%d", idx),
				fmt.Sprintf("inst-s-%d", idx),
				fmt.Sprintf("asgn-s-%d", idx),
				fmt.Sprintf("run-s-%d", idx),
				int64(idx+1),
				6300+idx,
			)
			inR, inW := io.Pipe()
			outR, outW := io.Pipe()
			var stderr bytes.Buffer
			done := make(chan error, 1)
			go func() {
				defer outW.Close()
				done <- RunStdio(context.Background(), StdioConfig{
					Stdin:     inR,
					Stdout:    outW,
					Stderr:    &stderr,
					PID:       f.PID,
					BootNonce: f.BootNonce,
					Handler: func(ctx context.Context, fh FencingHeader, req ExecutePayload) ResultPayload {
						return ResultPayload{StepID: req.StepID, Success: true}
					},
				})
			}()

			fw := NewFrameWriter(inW)
			fr := NewFrameReader(outR)
			hello, _ := NewEnvelope(MsgHello, "hs-1", 1, &f, HelloPayload{})
			if _, err := fw.WriteEnvelope(hello); err != nil {
				t.Fatalf("write hello: %v", err)
			}
			ready, err := fr.ReadEnvelope()
			if err != nil || ready.Type != MsgReady {
				t.Fatalf("read ready: env=%v err=%v", ready.Type, err)
			}

			spoofed := *ready.Fencing
			m.mutate(&spoofed)
			execEnv, _ := NewEnvelope(MsgExecute, "exec-spoof", 2, &spoofed, ExecutePayload{StepID: "step-spoof"})
			if _, err := fw.WriteEnvelope(execEnv); err != nil {
				t.Fatalf("write spoofed execute: %v", err)
			}
			_ = inW.Close()

			resp, err := fr.ReadEnvelope()
			stdioErr := <-done
			if err != nil {
				t.Fatalf("read response after spoofed %s: %v (stdioErr=%v)", m.name, err, stdioErr)
			}

			if !errors.Is(stdioErr, ErrFencingMismatch) || resp.Type != MsgError {
				t.Errorf("RunStdio spoof %s NOT rejected: resp.Type=%s stdioErr=%v (matches_assignment gap on PID/BootNonce?)",
					m.name, resp.Type, stdioErr)
			} else {
				p, _ := resp.DecodePayload()
				ep := p.(ErrorPayload)
				if ep.Code != "fencing_mismatch" {
					t.Errorf("RunStdio spoof %s: got code=%q, want fencing_mismatch", m.name, ep.Code)
				}
			}
		})
	}

	wg.Wait()
	close(stopHealthy)
	if err := <-healthyErrCh; err != nil {
		t.Fatal(err)
	}
}

// 4. Concurrent Cancel + Shutdown + Execute + Ping race torture.
func TestPhase15E_ExhaustionConcurrentLifecycleRaceTorture(t *testing.T) {
	const iterations = 10

	for iter := 0; iter < iterations; iter++ {
		f := phase15eBaseFencing(
			fmt.Sprintf("worker-race-%d", iter),
			fmt.Sprintf("inst-race-%d", iter),
			fmt.Sprintf("asgn-race-%d", iter),
			fmt.Sprintf("run-race-%d", iter),
			int64(iter+1),
			7000+iter,
		)
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		stdioDone := make(chan error, 1)

		go func() {
			defer outW.Close()
			stdioDone <- RunStdio(context.Background(), StdioConfig{
				Stdin:     inR,
				Stdout:    outW,
				Stderr:    io.Discard,
				PID:       f.PID,
				BootNonce: f.BootNonce,
				Handler: func(ctx context.Context, fh FencingHeader, req ExecutePayload) ResultPayload {
					if bc := BrokerCallerFromContext(ctx); bc != nil {
						_, _ = bc.CallBroker(ctx, BrokerRequestPayload{Op: BrokerOpLoadTask})
					}
					select {
					case <-ctx.Done():
						return ResultPayload{StepID: req.StepID, Success: false, Error: "canceled"}
					case <-time.After(10 * time.Millisecond):
						return ResultPayload{StepID: req.StepID, Success: true}
					}
				},
			})
		}()

		c, err := NewClient(ClientConfig{
			Reader:          outR,
			Writer:          inW,
			ExpectedPID:     f.PID,
			ParentBootNonce: f.ParentBootNonce,
		})
		if err != nil {
			t.Fatalf("iter %d NewClient: %v", iter, err)
		}
		c.SetBrokerHandler(func(ctx context.Context, fh FencingHeader, req BrokerRequestPayload) BrokerResponsePayload {
			select {
			case <-ctx.Done():
				return BrokerResponsePayload{OK: false, ErrorCode: "canceled"}
			case <-time.After(2 * time.Millisecond):
				return BrokerResponsePayload{OK: true}
			}
		})
		if _, _, err := c.Handshake(context.Background(), f, HelloPayload{}); err != nil {
			t.Fatalf("iter %d Handshake: %v", iter, err)
		}

		var wg sync.WaitGroup
		// Concurrent Pings
		for p := 0; p < 4; p++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for k := 0; k < 5; k++ {
					ctx, cancel := context.WithTimeout(context.Background(), time.Second)
					_, _ = c.Ping(ctx, time.Now().Unix())
					cancel()
				}
			}()
		}
		// Concurrent Execute + Cancel
		for e := 0; e < 3; e++ {
			e := e
			reqID := fmt.Sprintf("exec-race-%d-%d", iter, e)
			wg.Add(2)
			go func() {
				defer wg.Done()
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				_, _ = c.ExecuteWithID(ctx, reqID, ExecutePayload{StepID: "step-race"})
				cancel()
			}()
			go func() {
				defer wg.Done()
				time.Sleep(time.Duration(e+1) * time.Millisecond)
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				_ = c.Cancel(ctx, reqID, "torture cancel")
				cancel()
			}()
		}
		// Concurrent Shutdown
		wg.Add(1)
		go func() {
			defer wg.Done()
			time.Sleep(8 * time.Millisecond)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_, _ = c.Shutdown(ctx, "torture shutdown")
			cancel()
		}()

		done := make(chan struct{})
		go func() {
			wg.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("iter %d: deadlock waiting for concurrent lifecycle operations", iter)
		}

		_ = c.Close()
		select {
		case <-stdioDone:
		case <-time.After(5 * time.Second):
			t.Fatalf("iter %d: RunStdio did not exit after client close", iter)
		}
	}
}

// 5. Stderr flood containment (real subprocess via Launch).
func TestPhase15E_SecurityStderrFloodHelper(t *testing.T) {
	if os.Getenv("FORCEFIELD_PHASE15E_STDERR_HELPER") != "1" {
		return
	}
	err := RunStdio(context.Background(), StdioConfig{
		Stdin:  os.Stdin,
		Stdout: os.Stdout,
		Stderr: os.Stderr,
		Handler: func(ctx context.Context, f FencingHeader, req ExecutePayload) ResultPayload {
			// Write > 256 KiB of mixed ASCII + multi-byte UTF-8 to stderr.
			chunk := []byte("stderr-flood-ASCII-0123456789-éàü-日本語-🚀\n")
			written := 0
			const target = 300 * 1024
			for written < target {
				n, _ := os.Stderr.Write(chunk)
				written += n
			}
			return ResultPayload{
				StepID:  req.StepID,
				Success: true,
				Summary: fmt.Sprintf("flooded-%d", written),
			}
		},
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "helper exit error: %v\n", err)
		os.Exit(1)
	}
	os.Exit(0)
}

func TestPhase15E_SecurityStderrFloodContainment(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	mw, err := Launch(ctx, LaunchConfig{
		BinaryPath:  os.Args[0],
		Args:        []string{"-test.run=^TestPhase15E_SecurityStderrFloodHelper$"},
		Env:         append(os.Environ(), "FORCEFIELD_PHASE15E_STDERR_HELPER=1"),
		StderrLimit: DefaultStderrCap,
	})
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	defer func() {
		_ = mw.Shutdown(context.Background(), "test cleanup")
	}()

	f := phase15eBaseFencing("worker-stderr", "inst-stderr", "asgn-stderr", "run-stderr", 1, mw.PID())
	if _, _, err := mw.Client.Handshake(ctx, f, HelloPayload{}); err != nil {
		t.Fatalf("Handshake: %v", err)
	}

	res, err := mw.Client.Execute(ctx, ExecutePayload{StepID: "step-stderr"})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !res.Success || !strings.HasPrefix(res.Summary, "flooded-") {
		t.Fatalf("unexpected Execute result: %+v", res)
	}

	// Verify IPC stdout remained completely uncorrupted with a follow-up Ping.
	pong, err := mw.Client.Ping(ctx, 123456789)
	if err != nil {
		t.Fatalf("post-flood Ping failed: %v", err)
	}
	if pong.TimestampUnix != 123456789 {
		t.Fatalf("post-flood pong timestamp mismatch: got %d", pong.TimestampUnix)
	}

	if err := mw.Shutdown(ctx, "done"); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	captured := mw.Stderr()
	if len(captured) == 0 {
		t.Fatal("expected non-empty captured stderr")
	}
	if len(captured) > DefaultStderrCap {
		t.Fatalf("captured stderr exceeded cap: got %d > %d", len(captured), DefaultStderrCap)
	}
	if !utf8.ValidString(captured) {
		t.Fatalf("captured stderr is not valid UTF-8 (len=%d, firstBytes=%x, lastBytes=%x)",
			len(captured), captured[:min(16, len(captured))], captured[max(0, len(captured)-16):])
	}
	t.Logf("stderr flood contained: captured=%d bytes (cap=%d), validUTF8=true, summary=%s",
		len(captured), DefaultStderrCap, res.Summary)
}

// 6. Unauthorized / unexpected state transitions under load + mid-flood disconnect drain.
func TestPhase15E_SecurityUnauthorizedStateTransitions(t *testing.T) {
	f := phase15eBaseFencing("worker-st", "inst-st", "asgn-st", "run-st", 1, 8000)
	preHandshakeCases := []struct {
		name     string
		env      Envelope
		wantCode string
	}{
		{
			name:     "broker_req",
			env:      mustNewEnv(t, MsgBrokerRequest, "pre-br", 1, &f, BrokerRequestPayload{Op: BrokerOpLoadTask}),
			wantCode: "unexpected_message",
		},
		{
			name:     "broker_resp",
			env:      mustNewEnv(t, MsgBrokerResponse, "pre-brsp", 1, &f, BrokerResponsePayload{OK: true}),
			wantCode: "handshake_required",
		},
		{
			name:     "execute",
			env:      mustNewEnv(t, MsgExecute, "pre-exec", 1, &f, ExecutePayload{StepID: "s1"}),
			wantCode: "handshake_required",
		},
		{
			name:     "ping",
			env:      mustNewEnv(t, MsgPing, "pre-ping", 1, nil, PingPayload{}),
			wantCode: "handshake_required",
		},
		{
			name:     "cancel",
			env:      mustNewEnv(t, MsgCancel, "pre-cancel", 1, nil, CancelPayload{TargetRequestID: "x"}),
			wantCode: "handshake_required",
		},
	}

	for _, tc := range preHandshakeCases {
		t.Run("RunStdio/pre_handshake_"+tc.name, func(t *testing.T) {
			var input bytes.Buffer
			b, _ := json.Marshal(tc.env)
			input.Write(b)
			input.WriteByte('\n')

			var stdout, stderr bytes.Buffer
			err := RunStdio(context.Background(), StdioConfig{
				Stdin:     &input,
				Stdout:    &stdout,
				Stderr:    &stderr,
				PID:       f.PID,
				BootNonce: f.BootNonce,
			})
			if !errors.Is(err, ErrMalformedMessage) {
				t.Fatalf("got err=%v, want ErrMalformedMessage", err)
			}
			fr := NewFrameReader(&stdout)
			resp, p, rerr := fr.ReadEnvelopeDecoded()
			if rerr != nil {
				t.Fatalf("read error frame: %v", rerr)
			}
			if resp.Type != MsgError {
				t.Fatalf("got %s, want error frame", resp.Type)
			}
			ep := p.(ErrorPayload)
			if !ep.Fatal || ep.Code != tc.wantCode {
				t.Fatalf("got fatal=%v code=%q, want fatal=true code=%q", ep.Fatal, ep.Code, tc.wantCode)
			}
		})
	}

	t.Run("RunStdio/duplicate_hello", func(t *testing.T) {
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		done := make(chan error, 1)
		go func() {
			defer outW.Close()
			done <- RunStdio(context.Background(), StdioConfig{
				Stdin:     inR,
				Stdout:    outW,
				Stderr:    io.Discard,
				PID:       f.PID,
				BootNonce: f.BootNonce,
			})
		}()

		fw := NewFrameWriter(inW)
		fr := NewFrameReader(outR)
		if _, err := fw.WriteEnvelope(mustNewEnv(t, MsgHello, "h1", 1, &f, HelloPayload{})); err != nil {
			t.Fatalf("write hello1: %v", err)
		}
		if resp, err := fr.ReadEnvelope(); err != nil || resp.Type != MsgReady {
			t.Fatalf("read ready: %v %v", resp.Type, err)
		}
		if _, err := fw.WriteEnvelope(mustNewEnv(t, MsgHello, "h2", 2, &f, HelloPayload{})); err != nil {
			t.Fatalf("write hello2: %v", err)
		}
		_ = inW.Close()

		resp, p, err := fr.ReadEnvelopeDecoded()
		stdioErr := <-done
		if !errors.Is(stdioErr, ErrMalformedMessage) {
			t.Fatalf("got err=%v, want ErrMalformedMessage", stdioErr)
		}
		if err != nil || resp.Type != MsgError {
			t.Fatalf("read duplicate hello error: type=%s err=%v", resp.Type, err)
		}
		ep := p.(ErrorPayload)
		if !ep.Fatal || ep.Code != "unexpected_hello" {
			t.Fatalf("got fatal=%v code=%q, want fatal=true code=unexpected_hello", ep.Fatal, ep.Code)
		}
	})

	t.Run("Client/pre_handshake_broker_req_not_dispatched", func(t *testing.T) {
		c, w2pW, p2wFR := newPhase15EClientPair(t, f.PID, f.ParentBootNonce)
		var handlerCalled atomic.Bool
		c.SetBrokerHandler(func(ctx context.Context, fh FencingHeader, req BrokerRequestPayload) BrokerResponsePayload {
			handlerCalled.Store(true)
			return BrokerResponsePayload{OK: true}
		})
		go func() {
			for {
				if _, err := p2wFR.ReadEnvelope(); err != nil {
					return
				}
			}
		}()

		fw := NewFrameWriter(w2pW)
		if _, err := fw.WriteEnvelope(mustNewEnv(t, MsgBrokerRequest, "pre-br-c", 1, &f, BrokerRequestPayload{Op: BrokerOpLoadTask})); err != nil {
			t.Fatalf("write pre-handshake broker_req: %v", err)
		}
		time.Sleep(30 * time.Millisecond)
		if handlerCalled.Load() {
			t.Fatal("broker handler must not be called before handshake completes")
		}
		if err := c.Close(); err != nil {
			t.Fatalf("Client.Close: %v", err)
		}
	})

	t.Run("Client/disconnect_mid_broker_flood_cancels_and_drains", func(t *testing.T) {
		c, w2pW, p2wFR := newPhase15EClientPair(t, f.PID, f.ParentBootNonce)

		var (
			started  atomic.Int64
			canceled atomic.Int64
			exited   atomic.Int64
			allUp    = make(chan struct{})
			upOnce   sync.Once
		)
		c.SetBrokerHandler(func(ctx context.Context, fh FencingHeader, req BrokerRequestPayload) BrokerResponsePayload {
			if started.Add(1) >= maxConcurrentBrokerRequests {
				upOnce.Do(func() { close(allUp) })
			}
			<-ctx.Done()
			canceled.Add(1)
			exited.Add(1)
			return BrokerResponsePayload{OK: false, ErrorCode: "canceled", Error: ctx.Err().Error()}
		})

		bound := handshakeRawWorker(t, c, w2pW, p2wFR, f)
		go func() {
			for {
				if _, err := p2wFR.ReadEnvelope(); err != nil {
					return
				}
			}
		}()

		fw := NewFrameWriter(w2pW)
		for i := 0; i < 24; i++ {
			env := mustNewEnv(t, MsgBrokerRequest, fmt.Sprintf("flood-dc-%d", i), uint64(2+i), &bound, BrokerRequestPayload{Op: BrokerOpLoadTask})
			if _, err := fw.WriteEnvelope(env); err != nil {
				t.Fatalf("WriteEnvelope[%d]: %v", i, err)
			}
		}

		select {
		case <-allUp:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for broker handlers to saturate: started=%d", started.Load())
		}

		// Abruptly disconnect the worker side mid-flood.
		_ = w2pW.Close()

		select {
		case <-c.Done():
		case <-time.After(5 * time.Second):
			t.Fatal("Client.Done did not close after worker disconnect")
		}

		closeDone := make(chan struct{})
		go func() {
			_ = c.Close()
			close(closeDone)
		}()
		select {
		case <-closeDone:
		case <-time.After(5 * time.Second):
			t.Fatal("Client.Close deadlocked waiting for brokerWG drain")
		}

		if s, can, ex := started.Load(), canceled.Load(), exited.Load(); can != s || ex != s {
			t.Fatalf("incomplete broker cancellation/drain: started=%d canceled=%d exited=%d", s, can, ex)
		}
		t.Logf("mid-flood disconnect cleanly canceled and drained all %d active broker handlers", started.Load())
	})
}

func mustNewEnv(t *testing.T, msgType MessageType, reqID string, seq uint64, fencing *FencingHeader, payload any) Envelope {
	t.Helper()
	env, err := NewEnvelope(msgType, reqID, seq, fencing, payload)
	if err != nil {
		t.Fatalf("NewEnvelope(%s): %v", msgType, err)
	}
	return env
}
