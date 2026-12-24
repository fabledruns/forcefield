package worker

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"strings"
	"testing"
)

func validFencing() FencingHeader {
	return FencingHeader{
		ProjectID:        "proj-15b",
		WorkerID:         "worker-1",
		WorkerInstanceID: "winst-1",
		WorkerEpoch:      3,
		AssignmentID:     "asgn-1",
		RunID:            "run-1",
		PID:              4242,
		BootNonce:        "worker-nonce-abc",
		ParentBootNonce:  "parent-nonce-xyz",
	}
}

func TestProtocolRoundTrip_AllMessageTypes(t *testing.T) {
	f := validFencing()
	cases := []struct {
		name    string
		msgType MessageType
		fencing *FencingHeader
		payload any
	}{
		{"hello", MsgHello, &f, HelloPayload{AgentType: "coding", WorkspaceDir: "/ws"}},
		{"ready", MsgReady, &f, ReadyPayload{Capabilities: []string{"stdio-v1"}}},
		{"ping", MsgPing, &f, PingPayload{TimestampUnix: 1700000000}},
		{"pong", MsgPong, &f, PongPayload{TimestampUnix: 1700000000}},
		{"execute", MsgExecute, &f, ExecutePayload{
			StepID:       "step-1",
			Title:        "Implement IPC",
			Description:  "Build typed framing",
			Intent:       "implementation",
			AgentType:    "coding",
			WorkspaceDir: "/ws",
			TargetFiles:  []string{"a.go", "b.go"},
		}},
		{"result", MsgResult, &f, ResultPayload{
			StepID:   "step-1",
			Success:  true,
			Summary:  "completed",
			ExitCode: 0,
		}},
		{"cancel", MsgCancel, nil, CancelPayload{TargetRequestID: "req-5", Reason: "timeout"}},
		{"shutdown", MsgShutdown, nil, ShutdownPayload{Reason: "done"}},
		{"shutdown_ack", MsgShutdownAck, &f, ShutdownAckPayload{Reason: "done"}},
		{"error", MsgError, nil, ErrorPayload{Code: "bad_frame", Message: "broken", Fatal: true}},
	}

	var buf bytes.Buffer
	fw := NewFrameWriter(&buf)
	for i, tc := range cases {
		env, err := NewEnvelope(tc.msgType, "req-"+tc.name, 0, tc.fencing, tc.payload)
		if err != nil {
			t.Fatalf("%s: NewEnvelope: %v", tc.name, err)
		}
		seq, err := fw.WriteEnvelope(env)
		if err != nil {
			t.Fatalf("%s: WriteEnvelope: %v", tc.name, err)
		}
		if seq != uint64(i+1) {
			t.Fatalf("%s: seq = %d, want %d", tc.name, seq, i+1)
		}
	}

	fr := NewFrameReader(&buf)
	for i, tc := range cases {
		got, err := fr.ReadEnvelope()
		if err != nil {
			t.Fatalf("%s: ReadEnvelope: %v", tc.name, err)
		}
		if got.Version != ProtocolVersion {
			t.Errorf("%s: version = %d, want %d", tc.name, got.Version, ProtocolVersion)
		}
		if got.Type != tc.msgType {
			t.Errorf("%s: type = %q, want %q", tc.name, got.Type, tc.msgType)
		}
		if got.RequestID != "req-"+tc.name {
			t.Errorf("%s: request_id = %q, want %q", tc.name, got.RequestID, "req-"+tc.name)
		}
		if got.Seq != uint64(i+1) {
			t.Errorf("%s: seq = %d, want %d", tc.name, got.Seq, i+1)
		}
		if tc.fencing != nil {
			if got.Fencing == nil || *got.Fencing != *tc.fencing {
				t.Errorf("%s: fencing = %+v, want %+v", tc.name, got.Fencing, tc.fencing)
			}
		}
		if _, err := got.DecodePayload(); err != nil {
			t.Errorf("%s: DecodePayload: %v", tc.name, err)
		}
	}

	if _, err := fr.ReadEnvelope(); !errors.Is(err, io.EOF) {
		t.Fatalf("expected io.EOF after all frames, got %v", err)
	}
}

func TestProtocolValidationErrors(t *testing.T) {
	f := validFencing()
	tests := []struct {
		name    string
		raw     string
		wantErr error
	}{
		{
			name:    "version zero",
			raw:     `{"version":0,"type":"ping","request_id":"r1","seq":1}` + "\n",
			wantErr: ErrUnsupportedVersion,
		},
		{
			name:    "version 2",
			raw:     `{"version":2,"type":"ping","request_id":"r1","seq":1}` + "\n",
			wantErr: ErrUnsupportedVersion,
		},
		{
			name:    "unknown message type",
			raw:     `{"version":1,"type":"mystery","request_id":"r1","seq":1}` + "\n",
			wantErr: ErrUnknownMessageType,
		},
		{
			name:    "empty request id",
			raw:     `{"version":1,"type":"ping","request_id":"   ","seq":1}` + "\n",
			wantErr: ErrInvalidRequestID,
		},
		{
			name:    "zero seq",
			raw:     `{"version":1,"type":"ping","request_id":"r1","seq":0}` + "\n",
			wantErr: ErrInvalidSequence,
		},
		{
			name:    "missing fencing on hello",
			raw:     `{"version":1,"type":"hello","request_id":"r1","seq":1}` + "\n",
			wantErr: ErrInvalidFencing,
		},
		{
			name:    "unknown top-level field",
			raw:     `{"version":1,"type":"ping","request_id":"r1","seq":1,"extra":true}` + "\n",
			wantErr: ErrMalformedMessage,
		},
		{
			name:    "unknown payload field",
			raw:     `{"version":1,"type":"ping","request_id":"r1","seq":1,"payload":{"unknown":1}}` + "\n",
			wantErr: ErrMalformedMessage,
		},
		{
			name:    "missing required execute payload",
			raw:     `{"version":1,"type":"execute","request_id":"r1","seq":1,"fencing":` + mustJSON(t, f) + `}` + "\n",
			wantErr: ErrMalformedMessage,
		},
		{
			name:    "null cancel payload",
			raw:     `{"version":1,"type":"cancel","request_id":"r1","seq":1,"payload":null}` + "\n",
			wantErr: ErrMalformedMessage,
		},
		{
			name:    "malformed json",
			raw:     `{"version":1,"type":"ping"` + "\n",
			wantErr: ErrMalformedMessage,
		},
		{
			name:    "trailing json on same line",
			raw:     `{"version":1,"type":"ping","request_id":"r1","seq":1}{"version":1}` + "\n",
			wantErr: ErrMalformedMessage,
		},
		{
			name:    "empty line",
			raw:     "\n",
			wantErr: ErrEmptyFrame,
		},
		{
			name:    "invalid utf8",
			raw:     string([]byte{0xff, 0xfe, '\n'}),
			wantErr: ErrMalformedMessage,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fr := NewFrameReader(strings.NewReader(tc.raw))
			_, err := fr.ReadEnvelope()
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("got err=%v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestSequenceValidation_Monotonic(t *testing.T) {
	stream := strings.Join([]string{
		`{"version":1,"type":"ping","request_id":"r1","seq":2}`,
		`{"version":1,"type":"ping","request_id":"r2","seq":2}`,
	}, "\n") + "\n"

	fr := NewFrameReader(strings.NewReader(stream))
	if _, err := fr.ReadEnvelope(); err != nil {
		t.Fatalf("first frame failed: %v", err)
	}
	if _, err := fr.ReadEnvelope(); !errors.Is(err, ErrInvalidSequence) {
		t.Fatalf("duplicate seq: got %v, want ErrInvalidSequence", err)
	}

	backwards := strings.Join([]string{
		`{"version":1,"type":"ping","request_id":"r1","seq":5}`,
		`{"version":1,"type":"ping","request_id":"r2","seq":4}`,
	}, "\n") + "\n"
	fr2 := NewFrameReader(strings.NewReader(backwards))
	if _, err := fr2.ReadEnvelope(); err != nil {
		t.Fatalf("first frame failed: %v", err)
	}
	if _, err := fr2.ReadEnvelope(); !errors.Is(err, ErrInvalidSequence) {
		t.Fatalf("backwards seq: got %v, want ErrInvalidSequence", err)
	}
}

func TestFrameBoundaries_ExactAndOversized(t *testing.T) {
	f := validFencing()
	baseEnv, err := NewEnvelope(MsgResult, "req-boundary", 1, &f, ResultPayload{
		StepID:   "step-1",
		Success:  true,
		Summary:  "x",
		ExitCode: 0,
	})
	if err != nil {
		t.Fatalf("NewEnvelope: %v", err)
	}
	baseBytes, err := json.Marshal(baseEnv)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}

	padLen := MaxFrameSize - len(baseBytes) + 1
	if padLen <= 0 {
		t.Fatalf("unexpected baseBytes length %d", len(baseBytes))
	}

	exactEnv, err := NewEnvelope(MsgResult, "req-boundary", 1, &f, ResultPayload{
		StepID:   "step-1",
		Success:  true,
		Summary:  strings.Repeat("a", padLen),
		ExitCode: 0,
	})
	if err != nil {
		t.Fatalf("NewEnvelope exact: %v", err)
	}

	var buf bytes.Buffer
	fw := NewFrameWriter(&buf)
	if _, err := fw.WriteEnvelope(exactEnv); err != nil {
		t.Fatalf("WriteEnvelope at exact MaxFrameSize failed: %v", err)
	}
	if gotLen := buf.Len() - 1; gotLen != MaxFrameSize {
		t.Fatalf("encoded frame len = %d, want %d", gotLen, MaxFrameSize)
	}

	fr := NewFrameReader(&buf)
	got, err := fr.ReadEnvelope()
	if err != nil {
		t.Fatalf("ReadEnvelope at exact MaxFrameSize failed: %v", err)
	}
	if got.RequestID != "req-boundary" {
		t.Fatalf("got RequestID=%q, want req-boundary", got.RequestID)
	}

	// Oversized by 1 byte: Writer rejects, and Reader rejects raw oversized line.
	overEnv, err := NewEnvelope(MsgResult, "req-boundary", 2, &f, ResultPayload{
		StepID:   "step-1",
		Success:  true,
		Summary:  strings.Repeat("a", padLen+1),
		ExitCode: 0,
	})
	if err != nil {
		t.Fatalf("NewEnvelope over: %v", err)
	}
	if _, err := fw.WriteEnvelope(overEnv); !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("WriteEnvelope oversized: got %v, want ErrFrameTooLarge", err)
	}

	overBytes, _ := json.Marshal(overEnv)
	if len(overBytes) != MaxFrameSize+1 {
		t.Fatalf("oversized test len = %d, want %d", len(overBytes), MaxFrameSize+1)
	}
	frOver := NewFrameReader(bytes.NewReader(append(overBytes, '\n')))
	if _, err := frOver.ReadEnvelope(); !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("ReadEnvelope oversized: got %v, want ErrFrameTooLarge", err)
	}

	// Oversized without trailing newline at EOF also returns ErrFrameTooLarge.
	frOverNoNL := NewFrameReader(bytes.NewReader(overBytes))
	if _, err := frOverNoNL.ReadEnvelope(); !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("ReadEnvelope oversized no-NL: got %v, want ErrFrameTooLarge", err)
	}
}

func TestPartialReadsAndWrites(t *testing.T) {
	f := validFencing()
	var raw bytes.Buffer
	fw := NewFrameWriter(&chunkedWriter{w: &raw, maxChunk: 7})

	env1, _ := NewEnvelope(MsgHello, "r1", 0, &f, HelloPayload{AgentType: "coding"})
	env2, _ := NewEnvelope(MsgPing, "r2", 0, &f, PingPayload{TimestampUnix: 99})
	if _, err := fw.WriteEnvelope(env1); err != nil {
		t.Fatalf("WriteEnvelope 1: %v", err)
	}
	if _, err := fw.WriteEnvelope(env2); err != nil {
		t.Fatalf("WriteEnvelope 2: %v", err)
	}

	fr := NewFrameReader(&chunkedReader{r: bytes.NewReader(raw.Bytes()), maxChunk: 3})
	got1, err := fr.ReadEnvelope()
	if err != nil {
		t.Fatalf("ReadEnvelope 1: %v", err)
	}
	got2, err := fr.ReadEnvelope()
	if err != nil {
		t.Fatalf("ReadEnvelope 2: %v", err)
	}
	if got1.Type != MsgHello || got2.Type != MsgPing {
		t.Fatalf("unexpected types: %v, %v", got1.Type, got2.Type)
	}
	if _, err := fr.ReadEnvelope(); !errors.Is(err, io.EOF) {
		t.Fatalf("expected io.EOF, got %v", err)
	}
}

func TestEOF_CompleteAndIncompleteFrames(t *testing.T) {
	complete := `{"version":1,"type":"ping","request_id":"r1","seq":1}` + "\n"
	fr := NewFrameReader(strings.NewReader(complete))
	if _, err := fr.ReadEnvelope(); err != nil {
		t.Fatalf("complete frame failed: %v", err)
	}
	if _, err := fr.ReadEnvelope(); !errors.Is(err, io.EOF) {
		t.Fatalf("after complete frame: got %v, want io.EOF", err)
	}

	incompleteValidJSON := `{"version":1,"type":"ping","request_id":"r1","seq":1}`
	frInc := NewFrameReader(strings.NewReader(incompleteValidJSON))
	if _, err := frInc.ReadEnvelope(); !errors.Is(err, ErrIncompleteFrame) {
		t.Fatalf("incomplete frame without newline: got %v, want ErrIncompleteFrame", err)
	}
}

func TestFencingHeader_ValidationAndMismatch(t *testing.T) {
	base := validFencing()
	if err := base.Validate(); err != nil {
		t.Fatalf("valid fencing failed: %v", err)
	}

	bad := base
	bad.WorkerEpoch = 0
	if err := bad.Validate(); !errors.Is(err, ErrInvalidFencing) {
		t.Fatalf("epoch=0: got %v, want ErrInvalidFencing", err)
	}

	bad2 := base
	bad2.ParentBootNonce = ""
	if err := bad2.Validate(); !errors.Is(err, ErrInvalidFencing) {
		t.Fatalf("empty parent_boot_nonce: got %v, want ErrInvalidFencing", err)
	}

	other := base
	other.WorkerEpoch = base.WorkerEpoch + 1
	if err := base.MatchesAssignment(other); !errors.Is(err, ErrFencingMismatch) {
		t.Fatalf("epoch mismatch: got %v, want ErrFencingMismatch", err)
	}
}

func TestDecodeStrictJSON_RejectsTrailingGarbage(t *testing.T) {
	var p ExecutePayload
	err := decodeStrictJSON(json.RawMessage(`{"step_id":"s1"} garbage`), false, &p)
	if !errors.Is(err, ErrMalformedMessage) {
		t.Fatalf("trailing garbage: got %v, want ErrMalformedMessage", err)
	}
	err = decodeStrictJSON(json.RawMessage(`{"step_id":"s1"} {`), false, &p)
	if !errors.Is(err, ErrMalformedMessage) {
		t.Fatalf("trailing truncated brace: got %v, want ErrMalformedMessage", err)
	}
	err = decodeStrictJSON(json.RawMessage(`{"step_id":"s1"} 123`), false, &p)
	if !errors.Is(err, ErrMalformedMessage) {
		t.Fatalf("trailing token: got %v, want ErrMalformedMessage", err)
	}
}

func TestReadBoundedLine_MaxFrameSizeCRLFMultiRead(t *testing.T) {
	// Test split right before '\r\n', split between '\r' and '\n', and single-read.
	const maxBytes = 10
	payload := []byte("0123456789") // len == maxBytes
	frame := append(append([]byte{}, payload...), '\r', '\n')

	// bufSize=16 fits the whole 12-byte frame in a single ReadSlice.
	rSingle := bufio.NewReaderSize(bytes.NewReader(frame), 16)
	got, err := readBoundedLine(rSingle, maxBytes)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("single-read CRLF: got=%q err=%v, want %q nil", got, err, payload)
	}

	// Chunked reader delivering "\r" and "\n" separately while exceeding bufio buffer.
	// Use min bufio size (16) and maxBytes = 16.
	payload16 := bytes.Repeat([]byte("a"), 16)
	frame16 := append(append([]byte{}, payload16...), '\r', '\n')
	for _, chunk := range []int{16, 17, 1, 5} {
		r := bufio.NewReaderSize(&chunkedReader{r: bytes.NewReader(frame16), maxChunk: chunk}, 16)
		got, err := readBoundedLine(r, 16)
		if err != nil || !bytes.Equal(got, payload16) {
			t.Fatalf("split CRLF (chunk=%d): got len=%d err=%v, want len=16 nil", chunk, len(got), err)
		}
	}

	// Exact MaxFrameSize + "\r\n" through FrameReader.
	f := validFencing()
	baseEnv, _ := NewEnvelope(MsgResult, "req-crlf", 1, &f, ResultPayload{
		StepID:   "step-1",
		Success:  true,
		Summary:  "x",
		ExitCode: 0,
	})
	baseBytes, _ := json.Marshal(baseEnv)
	padLen := MaxFrameSize - len(baseBytes) + 1
	exactEnv, _ := NewEnvelope(MsgResult, "req-crlf", 1, &f, ResultPayload{
		StepID:   "step-1",
		Success:  true,
		Summary:  strings.Repeat("b", padLen),
		ExitCode: 0,
	})
	rawExact, _ := json.Marshal(exactEnv)
	if len(rawExact) != MaxFrameSize {
		t.Fatalf("rawExact len = %d, want %d", len(rawExact), MaxFrameSize)
	}
	rawCRLF := append(append([]byte{}, rawExact...), '\r', '\n')
	fr := NewFrameReader(&chunkedReader{r: bytes.NewReader(rawCRLF), maxChunk: 64*1024 + 1})
	env, err := fr.ReadEnvelope()
	if err != nil {
		t.Fatalf("ReadEnvelope exact MaxFrameSize+CRLF failed: %v", err)
	}
	if env.RequestID != "req-crlf" {
		t.Fatalf("got RequestID=%q, want req-crlf", env.RequestID)
	}

	// Oversized by 1 byte even with '\r\n' must still fail.
	overCRLF := append(append([]byte{}, rawExact...), 'z', '\r', '\n')
	frOver := NewFrameReader(bytes.NewReader(overCRLF))
	if _, err := frOver.ReadEnvelope(); !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("ReadEnvelope MaxFrameSize+1+CRLF: got %v, want ErrFrameTooLarge", err)
	}
}

func TestFrameWriter_SequenceOverflow(t *testing.T) {
	var buf bytes.Buffer
	fw := NewFrameWriter(&buf)
	fw.lastSeq = math.MaxUint64

	env, err := NewEnvelope(MsgPing, "r-overflow", 0, nil, PingPayload{TimestampUnix: 1})
	if err != nil {
		t.Fatalf("NewEnvelope: %v", err)
	}
	if _, err := fw.WriteEnvelope(env); !errors.Is(err, ErrInvalidSequence) {
		t.Fatalf("WriteEnvelope at MaxUint64: got %v, want ErrInvalidSequence", err)
	}
}

type chunkedReader struct {
	r        io.Reader
	maxChunk int
}

func (c *chunkedReader) Read(p []byte) (int, error) {
	if len(p) > c.maxChunk {
		p = p[:c.maxChunk]
	}
	return c.r.Read(p)
}

type chunkedWriter struct {
	w        io.Writer
	maxChunk int
}

func (c *chunkedWriter) Write(p []byte) (int, error) {
	if len(p) > c.maxChunk {
		p = p[:c.maxChunk]
	}
	return c.w.Write(p)
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
