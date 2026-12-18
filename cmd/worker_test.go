package cmd

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"forcefield/internal/worker"
)

func TestWorkerCLI_RequiresStdio(t *testing.T) {
	workerStdio = false
	err := workerCmd.RunE(workerCmd, nil)
	if err == nil || !strings.Contains(err.Error(), "--stdio") {
		t.Fatalf("expected --stdio required error, got %v", err)
	}
}

func TestWorkerCLI_RejectsExtraArgs(t *testing.T) {
	if workerCmd.Args == nil {
		t.Fatal("workerCmd.Args must be set to reject positional args")
	}
	if err := workerCmd.Args(workerCmd, []string{"extra"}); err == nil {
		t.Fatal("expected error for unexpected positional argument")
	}
	if err := workerCmd.Args(workerCmd, nil); err != nil {
		t.Fatalf("expected nil error for no positional args, got %v", err)
	}
}

func TestWorkerCLI_StdioRoundTrip(t *testing.T) {
	f := worker.FencingHeader{
		ProjectID:        "proj-cli",
		WorkerID:         "worker-1",
		WorkerInstanceID: "winst-1",
		WorkerEpoch:      1,
		AssignmentID:     "asgn-1",
		RunID:            "run-1",
		PID:              100,
		BootNonce:        "parent-placeholder",
		ParentBootNonce:  "parent-nonce",
	}

	var in bytes.Buffer
	fw := worker.NewFrameWriter(&in)
	hello, _ := worker.NewEnvelope(worker.MsgHello, "r1", 0, &f, worker.HelloPayload{AgentType: "coding"})
	shut, _ := worker.NewEnvelope(worker.MsgShutdown, "r2", 0, nil, worker.ShutdownPayload{Reason: "test-done"})
	_, _ = fw.WriteEnvelope(hello)
	_, _ = fw.WriteEnvelope(shut)

	var stdout, stderr bytes.Buffer
	workerCmd.SetIn(&in)
	workerCmd.SetOut(&stdout)
	workerCmd.SetErr(&stderr)
	workerStdio = true
	defer func() {
		workerCmd.SetIn(nil)
		workerCmd.SetOut(nil)
		workerCmd.SetErr(nil)
		workerStdio = false
	}()

	if err := workerCmd.RunE(workerCmd, nil); err != nil {
		t.Fatalf("workerCmd.RunE: %v (stderr=%s)", err, stderr.String())
	}

	rawOut := stdout.String()
	fr := worker.NewFrameReader(strings.NewReader(rawOut))
	ready, err := fr.ReadEnvelope()
	if err != nil {
		t.Fatalf("read ready: %v", err)
	}
	if ready.Type != worker.MsgReady {
		t.Fatalf("expected ready, got %q", ready.Type)
	}
	ack, err := fr.ReadEnvelope()
	if err != nil {
		t.Fatalf("read shutdown_ack: %v", err)
	}
	if ack.Type != worker.MsgShutdownAck {
		t.Fatalf("expected shutdown_ack, got %q", ack.Type)
	}

	// Verify every stdout line is valid JSON (no stray diagnostics on stdout).
	for _, line := range strings.Split(strings.TrimSpace(rawOut), "\n") {
		if !json.Valid([]byte(line)) {
			t.Fatalf("non-JSON line on stdout: %q", line)
		}
	}
}
