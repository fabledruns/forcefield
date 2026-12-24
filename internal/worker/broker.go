package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// BrokerOp identifies a typed persistence RPC issued by a worker subprocess
// to its owning parent process.
type BrokerOp string

const (
	BrokerOpLoadTask               BrokerOp = "load_task"
	BrokerOpStartRun               BrokerOp = "start_run"
	BrokerOpReserveTurn            BrokerOp = "reserve_turn"
	BrokerOpReconcileUsage         BrokerOp = "reconcile_usage"
	BrokerOpClaimSteering          BrokerOp = "claim_steering"
	BrokerOpRecordSteeringInjected BrokerOp = "record_steering_injected"
	BrokerOpAcknowledgeSteering    BrokerOp = "acknowledge_steering"
	BrokerOpFinishRun              BrokerOp = "finish_run"
	BrokerOpRecordEvidence         BrokerOp = "record_evidence"
)

// IsValid reports whether op is a recognized BrokerOp.
func (op BrokerOp) IsValid() bool {
	switch op {
	case BrokerOpLoadTask,
		BrokerOpStartRun,
		BrokerOpReserveTurn,
		BrokerOpReconcileUsage,
		BrokerOpClaimSteering,
		BrokerOpRecordSteeringInjected,
		BrokerOpAcknowledgeSteering,
		BrokerOpFinishRun,
		BrokerOpRecordEvidence:
		return true
	default:
		return false
	}
}

// BrokerRequestPayload carries a child->parent persistence RPC request.
type BrokerRequestPayload struct {
	Op   BrokerOp        `json:"op"`
	Data json.RawMessage `json:"data,omitempty"`
}

// Validate checks that BrokerRequestPayload carries a valid operation.
func (p BrokerRequestPayload) Validate() error {
	if !p.Op.IsValid() {
		return fmt.Errorf("%w: unknown broker op %q", ErrMalformedMessage, strings.TrimSpace(string(p.Op)))
	}
	return nil
}

// BrokerResponsePayload carries a parent->child persistence RPC response.
type BrokerResponsePayload struct {
	OK        bool            `json:"ok"`
	Error     string          `json:"error,omitempty"`
	ErrorCode string          `json:"error_code,omitempty"`
	Data      json.RawMessage `json:"data,omitempty"`
}

// BrokerCaller allows a child-side execute handler to issue correlated
// broker_req -> broker_resp RPCs back to the parent process.
type BrokerCaller interface {
	CallBroker(ctx context.Context, req BrokerRequestPayload) (BrokerResponsePayload, error)
}

// BrokerHandler handles inbound MsgBrokerRequest frames on the parent side.
type BrokerHandler func(ctx context.Context, fencing FencingHeader, req BrokerRequestPayload) BrokerResponsePayload

type brokerCallerContextKey struct{}

// WithBrokerCaller attaches a BrokerCaller to ctx for child-side execute handlers.
func WithBrokerCaller(ctx context.Context, caller BrokerCaller) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if caller == nil {
		return ctx
	}
	return context.WithValue(ctx, brokerCallerContextKey{}, caller)
}

// BrokerCallerFromContext retrieves the BrokerCaller attached by RunStdio, if any.
func BrokerCallerFromContext(ctx context.Context) BrokerCaller {
	if ctx == nil {
		return nil
	}
	c, _ := ctx.Value(brokerCallerContextKey{}).(BrokerCaller)
	return c
}
