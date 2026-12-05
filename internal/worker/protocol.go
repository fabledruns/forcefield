package worker

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

const (
	// ProtocolVersion is the current supported typed IPC protocol version.
	ProtocolVersion = 1

	// MaxFrameSize is the maximum allowed NDJSON frame size (1 MiB), excluding
	// the trailing newline delimiter.
	MaxFrameSize = 1 << 20
)

var (
	// ErrUnsupportedVersion indicates a frame carried a protocol version other than ProtocolVersion.
	ErrUnsupportedVersion = errors.New("worker ipc: unsupported protocol version")
	// ErrUnknownMessageType indicates an unrecognized message type.
	ErrUnknownMessageType = errors.New("worker ipc: unknown message type")
	// ErrInvalidRequestID indicates a missing or blank request_id.
	ErrInvalidRequestID = errors.New("worker ipc: invalid request_id")
	// ErrInvalidSequence indicates a zero or non-monotonic seq value.
	ErrInvalidSequence = errors.New("worker ipc: invalid sequence number")
	// ErrInvalidFencing indicates missing or invalid fencing metadata.
	ErrInvalidFencing = errors.New("worker ipc: invalid fencing header")
	// ErrFencingMismatch indicates fencing metadata did not match the bound session.
	ErrFencingMismatch = errors.New("worker ipc: fencing header mismatch")
	// ErrMalformedMessage indicates invalid UTF-8, invalid JSON, or invalid payload structure.
	ErrMalformedMessage = errors.New("worker ipc: malformed message")
	// ErrFrameTooLarge indicates a frame exceeded MaxFrameSize.
	ErrFrameTooLarge = errors.New("worker ipc: frame exceeds maximum size")
	// ErrIncompleteFrame indicates EOF was reached after partial frame bytes without a newline.
	ErrIncompleteFrame = errors.New("worker ipc: incomplete frame at EOF")
	// ErrEmptyFrame indicates a blank line was received instead of a JSON frame.
	ErrEmptyFrame = errors.New("worker ipc: empty frame")
)

// MessageType identifies the typed IPC message kind.
type MessageType string

const (
	MsgHello          MessageType = "hello"
	MsgReady          MessageType = "ready"
	MsgPing           MessageType = "ping"
	MsgPong           MessageType = "pong"
	MsgExecute        MessageType = "execute"
	MsgResult         MessageType = "result"
	MsgCancel         MessageType = "cancel"
	MsgShutdown       MessageType = "shutdown"
	MsgShutdownAck    MessageType = "shutdown_ack"
	MsgBrokerRequest  MessageType = "broker_req"
	MsgBrokerResponse MessageType = "broker_resp"
	MsgError          MessageType = "error"
)

// IsValid reports whether t is a recognized v1 MessageType.
func (t MessageType) IsValid() bool {
	switch t {
	case MsgHello, MsgReady, MsgPing, MsgPong, MsgExecute, MsgResult,
		MsgCancel, MsgShutdown, MsgShutdownAck, MsgBrokerRequest, MsgBrokerResponse, MsgError:
		return true
	default:
		return false
	}
}

// RequiresFencing reports whether t must carry a valid FencingHeader.
func (t MessageType) RequiresFencing() bool {
	switch t {
	case MsgHello, MsgReady, MsgExecute, MsgResult, MsgBrokerRequest, MsgBrokerResponse:
		return true
	default:
		return false
	}
}

// FencingHeader carries worker identity and assignment fencing metadata.
type FencingHeader struct {
	ProjectID        string `json:"project_id"`
	WorkerID         string `json:"worker_id"`
	WorkerInstanceID string `json:"worker_instance_id"`
	WorkerEpoch      int64  `json:"worker_epoch"`
	AssignmentID     string `json:"assignment_id"`
	RunID            string `json:"run_id"`
	PID              int    `json:"pid"`
	BootNonce        string `json:"boot_nonce"`
	ParentBootNonce  string `json:"parent_boot_nonce"`
}

// Validate checks that all required fencing fields are present and well-formed.
func (f FencingHeader) Validate() error {
	if strings.TrimSpace(f.ProjectID) == "" {
		return fmt.Errorf("%w: project_id is required", ErrInvalidFencing)
	}
	if strings.TrimSpace(f.WorkerID) == "" {
		return fmt.Errorf("%w: worker_id is required", ErrInvalidFencing)
	}
	if strings.TrimSpace(f.WorkerInstanceID) == "" {
		return fmt.Errorf("%w: worker_instance_id is required", ErrInvalidFencing)
	}
	if f.WorkerEpoch <= 0 {
		return fmt.Errorf("%w: worker_epoch must be > 0", ErrInvalidFencing)
	}
	if strings.TrimSpace(f.AssignmentID) == "" {
		return fmt.Errorf("%w: assignment_id is required", ErrInvalidFencing)
	}
	if strings.TrimSpace(f.RunID) == "" {
		return fmt.Errorf("%w: run_id is required", ErrInvalidFencing)
	}
	if f.PID <= 0 {
		return fmt.Errorf("%w: pid must be > 0", ErrInvalidFencing)
	}
	if strings.TrimSpace(f.BootNonce) == "" {
		return fmt.Errorf("%w: boot_nonce is required", ErrInvalidFencing)
	}
	if strings.TrimSpace(f.ParentBootNonce) == "" {
		return fmt.Errorf("%w: parent_boot_nonce is required", ErrInvalidFencing)
	}
	return nil
}

// MatchesAssignment reports whether other shares the same project, worker,
// instance, epoch, assignment, run, and parent boot nonce.
func (f FencingHeader) MatchesAssignment(other FencingHeader) error {
	if f.ProjectID != other.ProjectID ||
		f.WorkerID != other.WorkerID ||
		f.WorkerInstanceID != other.WorkerInstanceID ||
		f.WorkerEpoch != other.WorkerEpoch ||
		f.AssignmentID != other.AssignmentID ||
		f.RunID != other.RunID ||
		f.ParentBootNonce != other.ParentBootNonce {
		return fmt.Errorf("%w: assignment/epoch/parent_nonce mismatch", ErrFencingMismatch)
	}
	return nil
}

// Envelope is the top-level typed NDJSON wire message.
type Envelope struct {
	Version   int             `json:"version"`
	Type      MessageType     `json:"type"`
	RequestID string          `json:"request_id"`
	Seq       uint64          `json:"seq"`
	Fencing   *FencingHeader  `json:"fencing,omitempty"`
	Payload   json.RawMessage `json:"payload,omitempty"`
}

// HelloPayload is sent by the parent to initialize a worker session.
type HelloPayload struct {
	AgentType    string `json:"agent_type,omitempty"`
	WorkspaceDir string `json:"workspace_dir,omitempty"`
}

// ReadyPayload is sent by the worker after accepting Hello.
type ReadyPayload struct {
	Capabilities []string `json:"capabilities,omitempty"`
}

// PingPayload is sent by the parent to check worker liveness.
type PingPayload struct {
	TimestampUnix int64 `json:"timestamp_unix,omitempty"`
}

// PongPayload is sent by the worker in response to Ping.
type PongPayload struct {
	TimestampUnix int64 `json:"timestamp_unix,omitempty"`
}

// ExecutePayload requests execution of an assigned step.
type ExecutePayload struct {
	StepID       string   `json:"step_id"`
	Title        string   `json:"title,omitempty"`
	Description  string   `json:"description,omitempty"`
	Intent       string   `json:"intent,omitempty"`
	Prompt       string   `json:"prompt,omitempty"`
	AgentType    string   `json:"agent_type,omitempty"`
	WorkspaceDir string   `json:"workspace_dir,omitempty"`
	TargetFiles  []string `json:"target_files,omitempty"`
}

// Validate checks that ExecutePayload has required fields.
func (p ExecutePayload) Validate() error {
	if strings.TrimSpace(p.StepID) == "" {
		return fmt.Errorf("%w: execute step_id is required", ErrMalformedMessage)
	}
	return nil
}

// ResultPayload reports the outcome of an Execute request.
type ResultPayload struct {
	StepID           string `json:"step_id"`
	Success          bool   `json:"success"`
	Summary          string `json:"summary,omitempty"`
	Error            string `json:"error,omitempty"`
	ExitCode         int    `json:"exit_code"`
	Outcome          string `json:"outcome,omitempty"`
	Cause            string `json:"cause,omitempty"`
	StepStatus       string `json:"step_status,omitempty"`
	TurnsUsed        int    `json:"turns_used,omitempty"`
	PromptTokens     int64  `json:"prompt_tokens,omitempty"`
	CompletionTokens int64  `json:"completion_tokens,omitempty"`
	TotalTokens      int64  `json:"total_tokens,omitempty"`
}

// Validate checks that ResultPayload has required fields.
func (p ResultPayload) Validate() error {
	if strings.TrimSpace(p.StepID) == "" {
		return fmt.Errorf("%w: result step_id is required", ErrMalformedMessage)
	}
	return nil
}

// CancelPayload requests cancellation of an in-flight request.
type CancelPayload struct {
	TargetRequestID string `json:"target_request_id"`
	Reason          string `json:"reason,omitempty"`
}

// Validate checks that CancelPayload has required fields.
func (p CancelPayload) Validate() error {
	if strings.TrimSpace(p.TargetRequestID) == "" {
		return fmt.Errorf("%w: cancel target_request_id is required", ErrMalformedMessage)
	}
	return nil
}

// ShutdownPayload requests graceful worker termination.
type ShutdownPayload struct {
	Reason string `json:"reason,omitempty"`
}

// ShutdownAckPayload acknowledges a graceful shutdown request.
type ShutdownAckPayload struct {
	Reason string `json:"reason,omitempty"`
}

// ErrorPayload reports a structured protocol or execution error.
type ErrorPayload struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Fatal   bool   `json:"fatal,omitempty"`
}

// Validate checks that ErrorPayload has required fields.
func (p ErrorPayload) Validate() error {
	if strings.TrimSpace(p.Code) == "" || strings.TrimSpace(p.Message) == "" {
		return fmt.Errorf("%w: error code and message are required", ErrMalformedMessage)
	}
	return nil
}

// NewEnvelope constructs and validates a typed Envelope with an optional payload struct.
func NewEnvelope(msgType MessageType, requestID string, seq uint64, fencing *FencingHeader, payload any) (Envelope, error) {
	var raw json.RawMessage
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return Envelope{}, fmt.Errorf("%w: marshal payload: %v", ErrMalformedMessage, err)
		}
		raw = b
	}
	env := Envelope{
		Version:   ProtocolVersion,
		Type:      msgType,
		RequestID: requestID,
		Seq:       seq,
		Fencing:   fencing,
		Payload:   raw,
	}
	if err := env.validate(false); err != nil {
		return Envelope{}, err
	}
	return env, nil
}

// Validate verifies envelope version, message type, request ID, sequence, fencing, and payload structure.
func (e Envelope) Validate() error {
	return e.validate(true)
}

func (e Envelope) validate(requireSeq bool) error {
	if e.Version != ProtocolVersion {
		return fmt.Errorf("%w: got %d, want %d", ErrUnsupportedVersion, e.Version, ProtocolVersion)
	}
	if !e.Type.IsValid() {
		return fmt.Errorf("%w: %q", ErrUnknownMessageType, e.Type)
	}
	if strings.TrimSpace(e.RequestID) == "" {
		return ErrInvalidRequestID
	}
	if requireSeq && e.Seq == 0 {
		return fmt.Errorf("%w: seq must be > 0", ErrInvalidSequence)
	}
	if e.Fencing != nil {
		if err := e.Fencing.Validate(); err != nil {
			return err
		}
	} else if e.Type.RequiresFencing() {
		return fmt.Errorf("%w: %s requires fencing header", ErrInvalidFencing, e.Type)
	}
	_, err := e.DecodePayload()
	return err
}

// DecodePayload unmarshals and validates the typed payload matching e.Type.
func (e Envelope) DecodePayload() (any, error) {
	switch e.Type {
	case MsgHello:
		var p HelloPayload
		if err := decodeStrictJSON(e.Payload, true, &p); err != nil {
			return nil, err
		}
		return p, nil
	case MsgReady:
		var p ReadyPayload
		if err := decodeStrictJSON(e.Payload, true, &p); err != nil {
			return nil, err
		}
		return p, nil
	case MsgPing:
		var p PingPayload
		if err := decodeStrictJSON(e.Payload, true, &p); err != nil {
			return nil, err
		}
		return p, nil
	case MsgPong:
		var p PongPayload
		if err := decodeStrictJSON(e.Payload, true, &p); err != nil {
			return nil, err
		}
		return p, nil
	case MsgExecute:
		var p ExecutePayload
		if err := decodeStrictJSON(e.Payload, false, &p); err != nil {
			return nil, err
		}
		if err := p.Validate(); err != nil {
			return nil, err
		}
		return p, nil
	case MsgResult:
		var p ResultPayload
		if err := decodeStrictJSON(e.Payload, false, &p); err != nil {
			return nil, err
		}
		if err := p.Validate(); err != nil {
			return nil, err
		}
		return p, nil
	case MsgCancel:
		var p CancelPayload
		if err := decodeStrictJSON(e.Payload, false, &p); err != nil {
			return nil, err
		}
		if err := p.Validate(); err != nil {
			return nil, err
		}
		return p, nil
	case MsgShutdown:
		var p ShutdownPayload
		if err := decodeStrictJSON(e.Payload, true, &p); err != nil {
			return nil, err
		}
		return p, nil
	case MsgShutdownAck:
		var p ShutdownAckPayload
		if err := decodeStrictJSON(e.Payload, true, &p); err != nil {
			return nil, err
		}
		return p, nil
	case MsgBrokerRequest:
		var p BrokerRequestPayload
		if err := decodeStrictJSON(e.Payload, false, &p); err != nil {
			return nil, err
		}
		if err := p.Validate(); err != nil {
			return nil, err
		}
		return p, nil
	case MsgBrokerResponse:
		var p BrokerResponsePayload
		if err := decodeStrictJSON(e.Payload, false, &p); err != nil {
			return nil, err
		}
		return p, nil
	case MsgError:
		var p ErrorPayload
		if err := decodeStrictJSON(e.Payload, false, &p); err != nil {
			return nil, err
		}
		if err := p.Validate(); err != nil {
			return nil, err
		}
		return p, nil
	default:
		return nil, fmt.Errorf("%w: %q", ErrUnknownMessageType, e.Type)
	}
}

func decodeStrictJSON(raw json.RawMessage, allowEmpty bool, dst any) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		if allowEmpty {
			return nil
		}
		return fmt.Errorf("%w: missing required payload", ErrMalformedMessage)
	}
	if bytes.Equal(trimmed, []byte("null")) {
		if allowEmpty {
			return nil
		}
		return fmt.Errorf("%w: payload cannot be null", ErrMalformedMessage)
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("%w: %v", ErrMalformedMessage, err)
	}
	if dec.More() {
		return fmt.Errorf("%w: trailing payload tokens", ErrMalformedMessage)
	}
	// Ensure no trailing non-whitespace tokens remain after the first JSON value.
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return fmt.Errorf("%w: trailing payload data", ErrMalformedMessage)
	}
	return nil
}
