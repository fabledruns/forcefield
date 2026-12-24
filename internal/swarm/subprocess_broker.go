package swarm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"forcefield/internal/task"
	"forcefield/internal/worker"
)

const (
	maxBrokerDiscoveries         = 1000
	maxBrokerDiscoveryBytes      = 4096
	maxBrokerTotalDiscoveryBytes = 64 * 1024
)

// NewTaskBrokerHandler returns a parent-side worker.BrokerHandler that executes
// Tier 1 task.Store operations strictly in the parent process under the held
// Tier 3 worker.Lease. Every call validates fencing against the lease before
// touching task state.
func NewTaskBrokerHandler(store *task.Store, lease *task.WorkerLease, ptID, stepID string) worker.BrokerHandler {
	return func(ctx context.Context, fencing worker.FencingHeader, req worker.BrokerRequestPayload) worker.BrokerResponsePayload {
		if store == nil {
			return brokerErrResp("broker_unconfigured", "task store is nil")
		}
		if lease == nil || !lease.IsValid() {
			return brokerErrResp("invalid_lease", "valid worker lease required for broker operation")
		}
		if err := validateBrokerFencing(fencing, lease, ptID); err != nil {
			return brokerErrResp("fencing_mismatch", err.Error())
		}

		switch req.Op {
		case worker.BrokerOpLoadTask:
			pt, err := store.Load(lease.TaskID())
			if err != nil {
				return brokerErrResp("load_failed", err.Error())
			}
			return brokerOKResp(pt)

		case worker.BrokerOpStartRun:
			var p struct {
				SessionID string `json:"session_id,omitempty"`
				StepID    string `json:"step_id,omitempty"`
			}
			if err := decodeBrokerPayload(req.Data, true, &p); err != nil {
				return brokerErrResp("malformed_message", err.Error())
			}
			if p.StepID != "" && p.StepID != stepID {
				return brokerErrResp("forbidden_step", fmt.Sprintf("step %q does not match assigned step %q", p.StepID, stepID))
			}
			targetStep := p.StepID
			if targetStep == "" {
				targetStep = stepID
			}
			pt, err := store.StartWorkerRun(ctx, lease, p.SessionID, targetStep)
			if err != nil {
				return brokerErrResp("start_run_failed", err.Error())
			}
			return brokerOKResp(map[string]any{
				"task_id": pt.ID,
				"run_id":  lease.RunID(),
			})

		case worker.BrokerOpReserveTurn:
			rsv, err := store.ReserveNextTurnIteration(ctx, lease)
			if err != nil {
				code := "reserve_turn_failed"
				switch {
				case errors.Is(err, task.ErrUnknownTokenUsageUnderBudget):
					code = "unknown_tokens_blocked"
				case errors.Is(err, task.ErrRunTurnBudgetExhausted),
					errors.Is(err, task.ErrTokenBudgetExhausted),
					errors.Is(err, task.ErrIterationBudgetExhausted),
					errors.Is(err, task.ErrBudgetExhausted):
					code = "budget_exhausted"
				}
				return brokerErrResp(code, err.Error())
			}
			return brokerOKResp(map[string]any{
				"turn_index": rsv.TurnIndex,
				"status":     string(rsv.Status),
			})

		case worker.BrokerOpReconcileUsage:
			var p struct {
				TurnIndex        int   `json:"turn_index"`
				PromptTokens     int64 `json:"prompt_tokens"`
				CompletionTokens int64 `json:"completion_tokens"`
				DurationMS       int64 `json:"duration_ms"`
				Ambiguous        bool  `json:"ambiguous"`
			}
			if err := decodeBrokerPayload(req.Data, true, &p); err != nil {
				return brokerErrResp("malformed_message", err.Error())
			}
			if p.PromptTokens < 0 || p.CompletionTokens < 0 || p.DurationMS < 0 {
				return brokerErrResp("invalid_usage", "usage values cannot be negative")
			}
			dur := time.Duration(p.DurationMS) * time.Millisecond
			pt, err := store.ReconcileTurnUsage(ctx, lease, p.TurnIndex, p.PromptTokens, p.CompletionTokens, dur, p.Ambiguous)
			if err != nil {
				return brokerErrResp("reconcile_usage_failed", err.Error())
			}
			return brokerOKResp(map[string]any{
				"total_tokens": pt.Usage.TotalTokens,
			})

		case worker.BrokerOpClaimSteering:
			recs, err := store.ClaimPendingSteeringWithLease(ctx, lease, lease.RunID())
			if err != nil {
				return brokerErrResp("claim_steering_failed", err.Error())
			}
			return brokerOKResp(recs)

		case worker.BrokerOpRecordSteeringInjected:
			var p struct {
				DirectiveIDs []string  `json:"directive_ids"`
				InjectedAt   time.Time `json:"injected_at"`
			}
			if err := decodeBrokerPayload(req.Data, false, &p); err != nil {
				return brokerErrResp("malformed_message", err.Error())
			}
			if p.InjectedAt.IsZero() {
				p.InjectedAt = time.Now()
			}
			if err := store.RecordSteeringInjectedWithLease(ctx, lease, p.DirectiveIDs, p.InjectedAt); err != nil {
				return brokerErrResp("record_steering_failed", err.Error())
			}
			return brokerOKResp(nil)

		case worker.BrokerOpAcknowledgeSteering:
			var p struct {
				DirectiveIDs []string `json:"directive_ids"`
			}
			if err := decodeBrokerPayload(req.Data, false, &p); err != nil {
				return brokerErrResp("malformed_message", err.Error())
			}
			if err := store.AcknowledgeSteeringWithLease(ctx, lease, p.DirectiveIDs); err != nil {
				return brokerErrResp("ack_steering_failed", err.Error())
			}
			return brokerOKResp(nil)

		case worker.BrokerOpFinishRun:
			var p struct {
				Outcome  string `json:"outcome"`
				ExitCode int    `json:"exit_code"`
				Summary  string `json:"summary"`
			}
			if err := decodeBrokerPayload(req.Data, true, &p); err != nil {
				return brokerErrResp("malformed_message", err.Error())
			}
			outcome := mapRunOutcome(p.Outcome)
			if _, err := store.FinishRun(ctx, lease, outcome, p.ExitCode, p.Summary); err != nil {
				return brokerErrResp("finish_run_failed", err.Error())
			}
			return brokerOKResp(nil)

		case worker.BrokerOpRecordEvidence:
			var p struct {
				StepID      string   `json:"step_id,omitempty"`
				Discoveries []string `json:"discoveries,omitempty"`
			}
			if err := decodeBrokerPayload(req.Data, true, &p); err != nil {
				return brokerErrResp("malformed_message", err.Error())
			}
			if p.StepID != "" && p.StepID != stepID {
				return brokerErrResp("forbidden_step", fmt.Sprintf("step %q does not match assigned step %q", p.StepID, stepID))
			}
			for _, d := range p.Discoveries {
				if len(d) > maxBrokerDiscoveryBytes {
					return brokerErrResp("evidence_limit_exceeded", fmt.Sprintf("discovery entry exceeds %d bytes", maxBrokerDiscoveryBytes))
				}
			}
			targetStep := p.StepID
			if targetStep == "" {
				targetStep = stepID
			}
			dataLock, err := store.AcquireLock(ctx, lease.TaskID(), task.LockOptions{Timeout: 5 * time.Second})
			if err != nil {
				return brokerErrResp("lock_failed", err.Error())
			}
			defer dataLock.Release()

			if !lease.IsValid() {
				return brokerErrResp("invalid_lease", "valid worker lease required for record_evidence")
			}
			pt, err := store.Load(lease.TaskID())
			if err != nil {
				return brokerErrResp("load_failed", err.Error())
			}
			st := pt.FindStep(targetStep)
			if st == nil {
				return brokerErrResp("step_not_found", fmt.Sprintf("step %q not found", targetStep))
			}
			if st.Status != task.StepRunning {
				return brokerErrResp("step_not_running", fmt.Sprintf("step %q status is %q, want %q", targetStep, st.Status, task.StepRunning))
			}
			if st.AssignedWorker != "" && st.AssignedWorker != lease.WorkerID() {
				return brokerErrResp("fencing_mismatch", fmt.Sprintf("step %q assigned to worker %q, not %q", targetStep, st.AssignedWorker, lease.WorkerID()))
			}
			if st.ActiveAssignmentID != "" && st.ActiveAssignmentID != lease.AssignmentID() {
				return brokerErrResp("fencing_mismatch", fmt.Sprintf("step %q assignment %q != lease %q", targetStep, st.ActiveAssignmentID, lease.AssignmentID()))
			}
			if st.WorkerInstanceID != "" && st.WorkerInstanceID != lease.WorkerInstanceID() {
				return brokerErrResp("fencing_mismatch", fmt.Sprintf("step %q worker_instance_id %q != lease %q", targetStep, st.WorkerInstanceID, lease.WorkerInstanceID()))
			}
			if st.WorkerEpoch != 0 && st.WorkerEpoch != lease.WorkerEpoch() {
				return brokerErrResp("fencing_mismatch", fmt.Sprintf("step %q worker_epoch %d != lease %d", targetStep, st.WorkerEpoch, lease.WorkerEpoch()))
			}
			seen := make(map[string]struct{}, len(st.Evidence.Discoveries))
			totalBytes := 0
			for _, existing := range st.Evidence.Discoveries {
				seen[existing] = struct{}{}
				totalBytes += len(existing)
			}
			var toAppend []string
			for _, d := range p.Discoveries {
				if _, dup := seen[d]; dup {
					continue
				}
				if len(st.Evidence.Discoveries)+len(toAppend) >= maxBrokerDiscoveries {
					return brokerErrResp("evidence_limit_exceeded", fmt.Sprintf("discoveries exceed max %d entries", maxBrokerDiscoveries))
				}
				if totalBytes+len(d) > maxBrokerTotalDiscoveryBytes {
					return brokerErrResp("evidence_limit_exceeded", fmt.Sprintf("discoveries exceed max %d total bytes", maxBrokerTotalDiscoveryBytes))
				}
				seen[d] = struct{}{}
				totalBytes += len(d)
				toAppend = append(toAppend, d)
			}
			if len(toAppend) == 0 {
				return brokerOKResp(nil)
			}
			st.Evidence.Discoveries = append(st.Evidence.Discoveries, toAppend...)
			pt.UpdatedAt = time.Now()
			if err := store.Save(pt); err != nil {
				return brokerErrResp("save_failed", err.Error())
			}
			return brokerOKResp(nil)

		default:
			return brokerErrResp("unknown_op", fmt.Sprintf("unsupported broker op %q", req.Op))
		}
	}
}

func validateBrokerFencing(f worker.FencingHeader, lease *task.WorkerLease, ptID string) error {
	if f.WorkerID != lease.WorkerID() {
		return fmt.Errorf("%w: worker_id %q != lease %q", worker.ErrFencingMismatch, f.WorkerID, lease.WorkerID())
	}
	if f.WorkerInstanceID != lease.WorkerInstanceID() {
		return fmt.Errorf("%w: worker_instance_id %q != lease %q", worker.ErrFencingMismatch, f.WorkerInstanceID, lease.WorkerInstanceID())
	}
	if f.WorkerEpoch != lease.WorkerEpoch() {
		return fmt.Errorf("%w: worker_epoch %d != lease %d", worker.ErrFencingMismatch, f.WorkerEpoch, lease.WorkerEpoch())
	}
	if f.AssignmentID != lease.AssignmentID() {
		return fmt.Errorf("%w: assignment_id %q != lease %q", worker.ErrFencingMismatch, f.AssignmentID, lease.AssignmentID())
	}
	if f.RunID != lease.RunID() {
		return fmt.Errorf("%w: run_id %q != lease %q", worker.ErrFencingMismatch, f.RunID, lease.RunID())
	}
	if ptID != "" && lease.TaskID() != ptID {
		return fmt.Errorf("%w: task_id %q != lease %q", worker.ErrFencingMismatch, ptID, lease.TaskID())
	}
	if ptID != "" && f.ProjectID != ptID {
		return fmt.Errorf("%w: project_id %q != task %q", worker.ErrFencingMismatch, f.ProjectID, ptID)
	}
	if strings.TrimSpace(f.ParentBootNonce) == "" {
		return fmt.Errorf("%w: parent_boot_nonce is required", worker.ErrInvalidFencing)
	}
	return nil
}

func decodeBrokerPayload(raw json.RawMessage, allowEmpty bool, dst any) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		if allowEmpty {
			return nil
		}
		return errors.New("payload is required")
	}
	if bytes.Equal(trimmed, []byte("null")) {
		if allowEmpty {
			return nil
		}
		return errors.New("payload cannot be null")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("trailing payload tokens")
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return errors.New("trailing payload data")
	}
	return nil
}

func mapRunOutcome(raw string) task.RunOutcome {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case string(task.RunCompleted):
		return task.RunCompleted
	case string(task.RunYieldedBudget), "blocked", "budget_exhausted":
		return task.RunYieldedBudget
	case string(task.RunYieldedStalled):
		return task.RunYieldedStalled
	case string(task.RunInterrupted), "paused", "cancelled":
		return task.RunInterrupted
	case string(task.RunNeedsHuman), "unknown_tokens_blocked":
		return task.RunNeedsHuman
	default:
		return task.RunFailed
	}
}

func brokerOKResp(data any) worker.BrokerResponsePayload {
	var raw json.RawMessage
	if data != nil {
		b, err := json.Marshal(data)
		if err != nil {
			return brokerErrResp("marshal_failed", err.Error())
		}
		raw = b
	}
	return worker.BrokerResponsePayload{
		OK:   true,
		Data: raw,
	}
}

func brokerErrResp(code, msg string) worker.BrokerResponsePayload {
	return worker.BrokerResponsePayload{
		OK:        false,
		ErrorCode: code,
		Error:     msg,
	}
}
