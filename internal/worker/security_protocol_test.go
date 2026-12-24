package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

func validTestFencing() FencingHeader {
	return FencingHeader{
		ProjectID:        "proj-1",
		WorkerID:         "worker-1",
		WorkerInstanceID: "winst-1",
		WorkerEpoch:      1,
		AssignmentID:     "asgn-1",
		RunID:            "run-1",
		PID:              1234,
		BootNonce:        "child-nonce-1",
		ParentBootNonce:  "parent-nonce-1",
	}
}

func TestFencingHeaderValidateAllFields(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*FencingHeader)
	}{
		{"empty ProjectID", func(f *FencingHeader) { f.ProjectID = "" }},
		{"blank WorkerID", func(f *FencingHeader) { f.WorkerID = "   " }},
		{"empty WorkerInstanceID", func(f *FencingHeader) { f.WorkerInstanceID = "" }},
		{"zero WorkerEpoch", func(f *FencingHeader) { f.WorkerEpoch = 0 }},
		{"negative WorkerEpoch", func(f *FencingHeader) { f.WorkerEpoch = -1 }},
		{"empty AssignmentID", func(f *FencingHeader) { f.AssignmentID = "" }},
		{"empty RunID", func(f *FencingHeader) { f.RunID = "" }},
		{"zero PID", func(f *FencingHeader) { f.PID = 0 }},
		{"negative PID", func(f *FencingHeader) { f.PID = -42 }},
		{"empty BootNonce", func(f *FencingHeader) { f.BootNonce = "" }},
		{"blank ParentBootNonce", func(f *FencingHeader) { f.ParentBootNonce = " \t " }},
	}

	if err := validTestFencing().Validate(); err != nil {
		t.Fatalf("valid fencing failed Validate(): %v", err)
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := validTestFencing()
			tc.mutate(&f)
			err := f.Validate()
			if !errors.Is(err, ErrInvalidFencing) {
				t.Fatalf("got err=%v, want ErrInvalidFencing", err)
			}
		})
	}
}

func TestFencingHeaderMatchesAssignmentAllFields(t *testing.T) {
	base := validTestFencing()
	tests := []struct {
		name   string
		mutate func(*FencingHeader)
	}{
		{"ProjectID mismatch", func(f *FencingHeader) { f.ProjectID = "proj-2" }},
		{"WorkerID mismatch", func(f *FencingHeader) { f.WorkerID = "worker-2" }},
		{"WorkerInstanceID mismatch", func(f *FencingHeader) { f.WorkerInstanceID = "winst-2" }},
		{"WorkerEpoch mismatch", func(f *FencingHeader) { f.WorkerEpoch = 2 }},
		{"AssignmentID mismatch", func(f *FencingHeader) { f.AssignmentID = "asgn-2" }},
		{"RunID mismatch", func(f *FencingHeader) { f.RunID = "run-2" }},
		{"ParentBootNonce mismatch", func(f *FencingHeader) { f.ParentBootNonce = "parent-nonce-2" }},
	}

	if err := base.MatchesAssignment(base); err != nil {
		t.Fatalf("identical fencing failed MatchesAssignment: %v", err)
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			other := base
			tc.mutate(&other)
			err := other.MatchesAssignment(base)
			if !errors.Is(err, ErrFencingMismatch) {
				t.Fatalf("got err=%v, want ErrFencingMismatch", err)
			}
		})
	}
}

func TestRunStdioShutdownBeforeHello(t *testing.T) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()

	done := make(chan error, 1)
	go func() {
		done <- RunStdio(context.Background(), StdioConfig{
			Stdin:     inR,
			Stdout:    outW,
			Stderr:    io.Discard,
			PID:       1234,
			BootNonce: "child-nonce-1",
		})
		_ = outW.Close()
	}()

	fw := NewFrameWriter(inW)
	env, err := NewEnvelope(MsgShutdown, "shut-1", 0, nil, ShutdownPayload{Reason: "early"})
	if err != nil {
		t.Fatalf("NewEnvelope: %v", err)
	}
	if _, err := fw.WriteEnvelope(env); err != nil {
		t.Fatalf("WriteEnvelope: %v", err)
	}
	_ = inW.Close()

	fr := NewFrameReader(outR)
	resp, payload, err := fr.ReadEnvelopeDecoded()
	if err != nil {
		t.Fatalf("ReadEnvelopeDecoded: %v", err)
	}
	if resp.Type != MsgShutdownAck {
		t.Fatalf("got type %q, want %q", resp.Type, MsgShutdownAck)
	}
	if resp.Fencing != nil {
		t.Fatalf("expected nil fencing before hello, got %+v", resp.Fencing)
	}
	ack := payload.(ShutdownAckPayload)
	if ack.Reason != "early" {
		t.Fatalf("got reason %q, want %q", ack.Reason, "early")
	}

	if err := <-done; err != nil {
		t.Fatalf("RunStdio returned error: %v", err)
	}
}

func TestClientRejectsPostHandshakeFencingMismatch(t *testing.T) {
	tests := []struct {
		name     string
		msgType  MessageType
		payload  any
		mutateFn func(*FencingHeader)
		invokeFn func(context.Context, *Client) error
	}{
		{
			name:     "pong wrong PID",
			msgType:  MsgPong,
			payload:  PongPayload{TimestampUnix: 1},
			mutateFn: func(f *FencingHeader) { f.PID = 9999 },
			invokeFn: func(ctx context.Context, c *Client) error {
				_, err := c.Ping(ctx, 1)
				return err
			},
		},
		{
			name:     "pong wrong BootNonce",
			msgType:  MsgPong,
			payload:  PongPayload{TimestampUnix: 1},
			mutateFn: func(f *FencingHeader) { f.BootNonce = "spoofed-nonce" },
			invokeFn: func(ctx context.Context, c *Client) error {
				_, err := c.Ping(ctx, 1)
				return err
			},
		},
		{
			name:     "result wrong PID",
			msgType:  MsgResult,
			payload:  ResultPayload{StepID: "s1", Success: true},
			mutateFn: func(f *FencingHeader) { f.PID = 8888 },
			invokeFn: func(ctx context.Context, c *Client) error {
				_, err := c.Execute(ctx, ExecutePayload{StepID: "s1"})
				return err
			},
		},
		{
			name:     "result wrong BootNonce",
			msgType:  MsgResult,
			payload:  ResultPayload{StepID: "s1", Success: true},
			mutateFn: func(f *FencingHeader) { f.BootNonce = "wrong-nonce" },
			invokeFn: func(ctx context.Context, c *Client) error {
				_, err := c.Execute(ctx, ExecutePayload{StepID: "s1"})
				return err
			},
		},
		{
			name:     "result wrong WorkerEpoch",
			msgType:  MsgResult,
			payload:  ResultPayload{StepID: "s1", Success: true},
			mutateFn: func(f *FencingHeader) { f.WorkerEpoch = 99 },
			invokeFn: func(ctx context.Context, c *Client) error {
				_, err := c.Execute(ctx, ExecutePayload{StepID: "s1"})
				return err
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c2sR, c2sW := io.Pipe()
			s2cR, s2cW := io.Pipe()

			client, err := NewClient(ClientConfig{
				Reader:          s2cR,
				Writer:          c2sW,
				ExpectedPID:     1234,
				ParentBootNonce: "parent-nonce-1",
			})
			if err != nil {
				t.Fatalf("NewClient: %v", err)
			}
			defer client.Close()

			serverDone := make(chan struct{})
			go func() {
				defer close(serverDone)
				defer s2cW.Close()
				fr := NewFrameReader(c2sR)
				fw := NewFrameWriter(s2cW)

				helloEnv, err := fr.ReadEnvelope()
				if err != nil {
					return
				}
				bound := *helloEnv.Fencing
				bound.PID = 1234
				bound.BootNonce = "child-nonce-1"
				readyEnv, _ := NewEnvelope(MsgReady, helloEnv.RequestID, 0, &bound, ReadyPayload{})
				_, _ = fw.WriteEnvelope(readyEnv)

				reqEnv, err := fr.ReadEnvelope()
				if err != nil {
					return
				}
				bad := bound
				tc.mutateFn(&bad)
				respEnv, _ := NewEnvelope(tc.msgType, reqEnv.RequestID, 0, &bad, tc.payload)
				_, _ = fw.WriteEnvelope(respEnv)
				// Wait for the client to process respEnv and terminate before
				// closing s2cW so the client observes ErrFencingMismatch rather
				// than racing with pipe EOF.
				select {
				case <-client.Done():
				case <-time.After(3 * time.Second):
				}
			}()

			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()

			if _, _, err := client.Handshake(ctx, validTestFencing(), HelloPayload{}); err != nil {
				t.Fatalf("Handshake: %v", err)
			}
			err = tc.invokeFn(ctx, client)
			if !errors.Is(err, ErrFencingMismatch) {
				t.Fatalf("got err=%v, want ErrFencingMismatch", err)
			}
			<-serverDone
		})
	}
}

func TestFrameReaderSecurityValidation(t *testing.T) {
	t.Run("oversized frame", func(t *testing.T) {
		line := strings.Repeat("a", MaxFrameSize+1) + "\n"
		fr := NewFrameReader(strings.NewReader(line))
		_, err := fr.ReadEnvelope()
		if !errors.Is(err, ErrFrameTooLarge) {
			t.Fatalf("got err=%v, want ErrFrameTooLarge", err)
		}
	})

	t.Run("invalid UTF-8", func(t *testing.T) {
		fr := NewFrameReader(bytes.NewReader([]byte{0xff, 0xfe, '\n'}))
		_, err := fr.ReadEnvelope()
		if !errors.Is(err, ErrMalformedMessage) {
			t.Fatalf("got err=%v, want ErrMalformedMessage", err)
		}
	})

	t.Run("unknown JSON field", func(t *testing.T) {
		raw := `{"version":1,"type":"ping","request_id":"p1","seq":1,"extra":true}` + "\n"
		fr := NewFrameReader(strings.NewReader(raw))
		_, err := fr.ReadEnvelope()
		if !errors.Is(err, ErrMalformedMessage) {
			t.Fatalf("got err=%v, want ErrMalformedMessage", err)
		}
	})

	t.Run("trailing token", func(t *testing.T) {
		raw := `{"version":1,"type":"ping","request_id":"p1","seq":1} {}` + "\n"
		fr := NewFrameReader(strings.NewReader(raw))
		_, err := fr.ReadEnvelope()
		if !errors.Is(err, ErrMalformedMessage) {
			t.Fatalf("got err=%v, want ErrMalformedMessage", err)
		}
	})

	t.Run("zero seq", func(t *testing.T) {
		raw := `{"version":1,"type":"ping","request_id":"p1","seq":0}` + "\n"
		fr := NewFrameReader(strings.NewReader(raw))
		_, err := fr.ReadEnvelope()
		if !errors.Is(err, ErrInvalidSequence) {
			t.Fatalf("got err=%v, want ErrInvalidSequence", err)
		}
	})

	t.Run("regressing seq", func(t *testing.T) {
		raw := `{"version":1,"type":"ping","request_id":"p1","seq":2}` + "\n" +
			`{"version":1,"type":"ping","request_id":"p2","seq":2}` + "\n"
		fr := NewFrameReader(strings.NewReader(raw))
		if _, err := fr.ReadEnvelope(); err != nil {
			t.Fatalf("first ReadEnvelope: %v", err)
		}
		_, err := fr.ReadEnvelope()
		if !errors.Is(err, ErrInvalidSequence) {
			t.Fatalf("got err=%v, want ErrInvalidSequence", err)
		}
	})
}

func TestClientBrokerConcurrencyCapAndContextCancel(t *testing.T) {
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()

	client, err := NewClient(ClientConfig{
		Reader:          s2cR,
		Writer:          c2sW,
		ExpectedPID:     1234,
		ParentBootNonce: "parent-nonce-1",
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	started := make(chan struct{}, maxConcurrentBrokerRequests)
	canceled := make(chan struct{}, maxConcurrentBrokerRequests)
	var canceledOnce sync.Once
	allCanceled := make(chan struct{})
	var canceledCount int
	var mu sync.Mutex

	client.SetBrokerHandler(func(ctx context.Context, _ FencingHeader, _ BrokerRequestPayload) BrokerResponsePayload {
		started <- struct{}{}
		<-ctx.Done()
		canceled <- struct{}{}
		mu.Lock()
		canceledCount++
		if canceledCount == maxConcurrentBrokerRequests {
			canceledOnce.Do(func() { close(allCanceled) })
		}
		mu.Unlock()
		return BrokerResponsePayload{OK: false, ErrorCode: "cancelled", Error: ctx.Err().Error()}
	})

	fr := NewFrameReader(c2sR)
	fw := NewFrameWriter(s2cW)

	// Perform handshake in background.
	hsErr := make(chan error, 1)
	go func() {
		_, _, err := client.Handshake(context.Background(), validTestFencing(), HelloPayload{})
		hsErr <- err
	}()

	helloEnv, err := fr.ReadEnvelope()
	if err != nil {
		t.Fatalf("read hello: %v", err)
	}
	bound := *helloEnv.Fencing
	bound.PID = 1234
	bound.BootNonce = "child-nonce-1"
	readyEnv, _ := NewEnvelope(MsgReady, helloEnv.RequestID, 0, &bound, ReadyPayload{})
	if _, err := fw.WriteEnvelope(readyEnv); err != nil {
		t.Fatalf("write ready: %v", err)
	}
	if err := <-hsErr; err != nil {
		t.Fatalf("Handshake: %v", err)
	}

	// Saturate all maxConcurrentBrokerRequests slots.
	for i := 0; i < maxConcurrentBrokerRequests; i++ {
		reqEnv, err := NewEnvelope(MsgBrokerRequest, "brk-"+string(rune('a'+i)), 0, &bound, BrokerRequestPayload{
			Op: BrokerOpLoadTask,
		})
		if err != nil {
			t.Fatalf("NewEnvelope: %v", err)
		}
		if _, err := fw.WriteEnvelope(reqEnv); err != nil {
			t.Fatalf("write broker req %d: %v", i, err)
		}
	}
	for i := 0; i < maxConcurrentBrokerRequests; i++ {
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for broker handler %d to start", i)
		}
	}

	// One more request must immediately receive broker_busy.
	overflowEnv, err := NewEnvelope(MsgBrokerRequest, "brk-overflow", 0, &bound, BrokerRequestPayload{
		Op: BrokerOpLoadTask,
	})
	if err != nil {
		t.Fatalf("NewEnvelope overflow: %v", err)
	}
	if _, err := fw.WriteEnvelope(overflowEnv); err != nil {
		t.Fatalf("write overflow: %v", err)
	}

	respEnv, payload, err := fr.ReadEnvelopeDecoded()
	if err != nil {
		t.Fatalf("read broker_busy response: %v", err)
	}
	if respEnv.RequestID != "brk-overflow" {
		t.Fatalf("got request_id %q, want brk-overflow", respEnv.RequestID)
	}
	bResp := payload.(BrokerResponsePayload)
	if bResp.OK || bResp.ErrorCode != "broker_busy" {
		raw, _ := json.Marshal(bResp)
		t.Fatalf("got response %s, want broker_busy", raw)
	}

	// Closing the client must cancel brokerCtx for all active handlers and wait for exit.
	closeDone := make(chan error, 1)
	go func() {
		closeDone <- client.Close()
	}()

	select {
	case <-allCanceled:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for all active broker handlers to observe ctx cancellation")
	}

	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Client.Close: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Client.Close to finish")
	}
	_ = s2cW.Close()
	_ = c2sR.Close()
}
