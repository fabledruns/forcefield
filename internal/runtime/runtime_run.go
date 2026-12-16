package runtime

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"forcefield/internal/agent"
	"forcefield/internal/config"
	"forcefield/internal/providers"
	"forcefield/internal/session"
	"forcefield/internal/task"
	"forcefield/internal/tools"
	"forcefield/internal/trace"

	"github.com/google/uuid"
)

// runSnapshot is one consistent view of the switchable run state. It is
// captured under RLock at StreamChat entry so SetAgent / SetModel /
// SetProvider take effect on the next StreamChat, never mid-turn.
type runSnapshot struct {
	agent         *agent.Agent
	manager       *tools.Manager
	provider      providers.ModelProvider
	scheduler     *scheduler
	limits        Limits
	baseLimits    Limits
	contextBudget ContextBudget
	// caps holds the negotiated provider capabilities for this run
	// (transport features from the instance, limits from the model
	// table); capsReported distinguishes "known to lack" from
	// "too old to say" so unreported providers keep history.
	caps          providers.Capabilities
	capsReported  bool
	authRequired  bool
	authEnvVar    string
	providerName  string
	modelName     string
	activeAgent   string
	cfg           *config.Config
	workspaceRoot string
	// mode selects the tool and prompt policy for this run (see
	// planmode.go). It is fixed at StreamChat entry, like the rest of
	// the snapshot, so a run can never change policy mid-turn.
	mode RunMode
	// orch is the runtime's orchestrator (nil unless orchestration is
	// enabled). Copied under RLock with the rest of the snapshot; the
	// orchestrator itself is built once and never mutated.
	orch *Orchestrator
}

// snapshotRunState copies the switchable run state under RLock.
func (r *Runtime) snapshotRunState() runSnapshot {
	var snap runSnapshot
	if r == nil {
		return snap
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	snap.agent = r.agent
	snap.manager = r.manager
	snap.provider = r.provider
	snap.scheduler = r.scheduler
	snap.orch = r.orch
	snap.limits = r.limits
	if r.cfg != nil && snap.limits == (Limits{}) {
		snap.limits = limitsFromConfig(r.cfg)
	}
	snap.baseLimits = snap.limits
	snap.cfg = r.cfg
	snap.workspaceRoot = r.workspaceRoot
	snap.activeAgent = r.activeAgent
	snap.authRequired = r.authRequired
	snap.authEnvVar = r.authEnvVar
	// Capabilities negotiate independently of configuration: even a
	// config-less runtime reports what its provider can do.
	modelName := ""
	if r.cfg != nil {
		snap.providerName = r.cfg.Model.Provider
		snap.modelName = r.cfg.Model.Name
		modelName = r.cfg.Model.Name
	}
	snap.caps = providers.ResolveCapabilities(r.provider, modelName)
	snap.capsReported = providers.ReportsCapabilities(r.provider)
	if r.cfg != nil {
		snap.limits = limitsForAgent(r.cfg, r.activeAgent, snap.baseLimits)
		snap.contextBudget = contextBudgetFromConfig(r.cfg, modelName, r.activeAgent, snap.caps)
	} else {
		snap.contextBudget = DefaultContextBudget()
	}
	return snap
}

// StreamChat runs the agent loop and emits structured events.
func (r *Runtime) StreamChat(ctx context.Context, messages []providers.Message) (<-chan Event, error) {
	return r.StreamChatWithMode(ctx, messages, ModeChat)
}

// StreamChatWithMode runs the agent loop under one RunMode: ModeChat for
// normal turns, ModePlan for read-only /plan turns. Both modes share the
// same loop, scheduler, permissions, and cancellation; only the tool
// subset and the system-prompt overlay differ.
func (r *Runtime) StreamChatWithMode(ctx context.Context, messages []providers.Message, mode RunMode) (<-chan Event, error) {
	if ctx == nil {
		return nil, fmt.Errorf("stream context cannot be nil")
	}
	if r == nil {
		return nil, fmt.Errorf("runtime not available")
	}

	dereg, err := r.ensureTracker().registerOperation()
	if err != nil {
		return nil, err
	}
	registered := true
	defer func() {
		if registered {
			dereg()
		}
	}()

	snap := r.snapshotRunState()
	snap.mode = mode
	if refresher, ok := snap.provider.(interface{ RefreshContextWindow(context.Context) int }); ok && snap.modelName != "" {
		if ctxWindow := refresher.RefreshContextWindow(ctx); ctxWindow > 0 && ctxWindow != snap.caps.ContextWindow {
			snap.caps.ContextWindow = ctxWindow
			if snap.cfg != nil {
				snap.contextBudget = contextBudgetFromConfig(snap.cfg, snap.modelName, snap.activeAgent, snap.caps)
			} else if snap.contextBudget.Limit <= 0 {
				snap.contextBudget.Limit = ctxWindow
			}
		}
	}
	if mode == ModePlan {
		pm, err := planManager(snap.manager)
		if err != nil {
			return nil, fmt.Errorf("build plan tool set: %w", err)
		}
		snap.manager = pm
	}
	initial := buildMessagesWithBudget(messages, snap.agent, snap.contextBudget)
	// One orchestration scope per top-level run, attached before the loop
	// starts: delegate calls find the parent's fixed snapshot and this
	// run's shared spawn budget through it. Root chain is seeded with the
	// active agent's registry name for attribution. With orchestration
	// disabled the context is untouched and no delegate tool exists.
	if snap.orch != nil {
		ctx = withOrchestrationScope(ctx, snap.orch.rootScope(ctx, &snap))
	}
	if overlay := mode.planOverlay(); overlay != "" &&
		len(initial) > 0 && initial[0].Role == providers.SystemRole {
		initial[0].Content += overlay
	}
	// Local execution trace (P1.11): one run handle for the whole
	// StreamChat invocation. Nil when disabled or unopenable — every
	// trace call below is nil-safe, so tracing can never fail the run.
	var tr *trace.Run
	if r.tracer.Enabled() {
		tr = r.tracer.StartRun(uuid.NewString(), trace.RunMeta{
			Provider:     snap.providerName,
			Model:        snap.modelName,
			Agent:        r.CurrentAgent(),
			MessageCount: len(messages),
		})
	}
	// Buffer allows in-flight tool events and the terminal cancellation
	// event to land without blocking if an interactive consumer detached
	// on Ctrl+C, while ensuring active consumers never lose EventCancelled
	// due to a transiently full channel.
	events := make(chan Event, 64)
	registered = false
	go func() {
		defer dereg()
		defer close(events)
		if tr != nil {
			defer tr.Close()
		}
		r.runMu.Lock()
		defer r.runMu.Unlock()
		r.run(ctx, initial, func(event Event) bool {
			if event.Type == EventCancelled {
				// Cancellation is terminal and should not block teardown if the
				// TUI retired this stream already. Give an active draining consumer
				// a brief window before dropping so teardown never wedges if the
				// consumer detached.
				select {
				case events <- event:
					traceEvent(tr, event)
					return true
				default:
				}
				select {
				case events <- event:
					traceEvent(tr, event)
					return true
				case <-time.After(50 * time.Millisecond):
					return false
				}
			}
			select {
			case events <- event:
				// Record what the consumer observed: dropped
				// (cancelled) events never happened from its view.
				traceEvent(tr, event)
				return true
			case <-ctx.Done():
				return false
			}
		}, snap, tr)
	}()

	return events, nil
}

// traceEvent translates one observed runtime event into the local
// execution trace. Text, thinking, and progress deltas are deliberately
// skipped: turn boundaries plus tool start/outcome pairs carry the
// diagnostic signal without per-token volume.
func traceEvent(tr *trace.Run, e Event) {
	if tr == nil {
		return
	}
	switch e.Type {
	case EventToolStart:
		if e.ToolCall != nil {
			tr.ToolCall(e.ToolCall.ID, e.ToolCall.Name, e.ToolCall.Arguments)
		}
	case EventToolFinish, EventToolFailed, EventToolCancelled, EventToolDenied:
		if e.ToolResult == nil {
			return
		}
		res := e.ToolResult
		var exit *int
		if res.HasExitCode {
			v := res.ExitCode
			exit = &v
		}
		errText := ""
		if res.Err != nil {
			errText = res.Err.Error()
		}
		tr.ToolResult(res.ToolCallID, res.Name, traceToolStatus(e.Type), res.Success, res.Duration, res.Attempt, exit, res.Content, errText)
	case EventDone:
		finalLen := 0
		if e.Response != nil {
			finalLen = len(e.Response.Content)
		}
		tr.RunDone(string(e.Status), finalLen)
	case EventError:
		tr.RunError(e.Err)
	case EventCancelled:
		tr.RunError(e.Err)
	case EventBlocked:
		tr.RunBlocked(e.Err)
	}
}

func traceToolStatus(t EventType) string {
	switch t {
	case EventToolFinish:
		return "finish"
	case EventToolFailed:
		return "failed"
	case EventToolCancelled:
		return "cancelled"
	case EventToolDenied:
		return "denied"
	default:
		return "unknown"
	}
}

// Stream is kept as a compatibility alias for StreamChat.
func (r *Runtime) Stream(ctx context.Context, messages []providers.Message) (<-chan Event, error) {
	return r.StreamChat(ctx, messages)
}

// Run executes the agent loop and returns its final response.
func (r *Runtime) Run(messages []providers.Message) (providers.Response, error) {
	return r.RunContext(context.Background(), messages)
}

// RunContext executes Run with caller-controlled cancellation.
func (r *Runtime) RunContext(ctx context.Context, messages []providers.Message) (providers.Response, error) {
	resp, _, err := r.RunContextWithStatus(ctx, messages)
	return resp, err
}

// RunContextWithStatus executes the agent loop like RunContext and also
// reports the terminal verification outcome. Callers that turn completion
// into a process exit code (ff run, supervisors) must use the status:
// only StatusVerified counts as success; StatusPartial (or any other
// non-verified Done status) must exit non-zero even though a response
// was produced.
func (r *Runtime) RunContextWithStatus(ctx context.Context, messages []providers.Message) (providers.Response, Status, error) {
	events, err := r.StreamChat(ctx, messages)
	if err != nil {
		return providers.Response{}, "", err
	}

	for event := range events {
		switch event.Type {
		case EventDone:
			if event.Response == nil {
				return providers.Response{}, event.Status, fmt.Errorf("runtime completed without a response")
			}
			return *event.Response, event.Status, nil
		case EventError:
			return providers.Response{}, "", event.Err
		case EventCancelled:
			if event.Err != nil {
				return providers.Response{}, "", event.Err
			}
			return providers.Response{}, "", context.Canceled
		case EventBlocked:
			return providers.Response{}, event.Status, fmt.Errorf("task blocked: %w", event.Err)
		}
	}

	if err := ctx.Err(); err != nil {
		return providers.Response{}, "", err
	}
	return providers.Response{}, "", fmt.Errorf("runtime stopped without a completion event")
}

// maxToolResultChars keeps verbose tool output from dominating later turns.
// It mirrors session.MaxModelToolResultChars, which the session layer
// applies when replaying persisted history, so a resumed run sees the
// identical model-visible window as the originating run.
const maxToolResultChars = session.MaxModelToolResultChars

// run executes the persistent agent loop and enforces runtime limits.
func (r *Runtime) run(ctx context.Context, messages []providers.Message, emit func(Event) bool, snap runSnapshot, tr *trace.Run) {
	state := task.New(goalFrom(messages))
	ctx = task.WithState(ctx, state)
	cleanup := tools.NewRunControl(ctx)
	ctx = tools.WithRunControl(ctx, cleanup)

	runID := uuid.NewString()
	binding, hasBinding := TaskBindingFrom(ctx)
	budgeter, hasBudgeter := TurnBudgeterFrom(ctx)
	var taskStore *task.Store
	if hasBinding {
		taskStore = binding.ResolveStore()
	}

	var (
		lease      task.Lease
		ownsLease  bool
		settleOnce sync.Once
		runSettled bool
	)

	settleRun := func(outcome task.RunOutcome, exitCode int, summary string) {
		settleOnce.Do(func() {
			runSettled = true
			if lease == nil || !lease.IsValid() {
				return
			}
			settleCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			_, _ = taskStore.FinishRun(settleCtx, lease, outcome, exitCode, summary)
		})
	}

	if hasBinding && binding.TaskID != "" {
		if binding.Lease != nil && binding.Lease.IsValid() {
			lease = binding.Lease
			ownsLease = false
			runID = lease.RunID()
		} else if binding.WorkerLease != nil && binding.WorkerLease.IsValid() {
			lease = binding.WorkerLease
			ownsLease = false
			runID = binding.WorkerLease.RunID()
			if _, startErr := taskStore.StartWorkerRun(ctx, binding.WorkerLease, binding.SessionID, binding.StepID); startErr != nil {
				emit(Event{Type: EventError, Err: fmt.Errorf("starting worker run %s: %w", binding.TaskID, startErr), TaskState: snapshotPtr(state)})
				return
			}
		} else {
			var startErr error
			var execLease *task.ExecutionLease
			execLease, _, startErr = taskStore.StartRunWithSession(ctx, binding.TaskID, runID, binding.SessionID, binding.StepID, task.LockOptions{Timeout: 5 * time.Second})
			if startErr != nil {
				emit(Event{Type: EventError, Err: fmt.Errorf("starting task run %s: %w", binding.TaskID, startErr), TaskState: snapshotPtr(state)})
				return
			}
			lease = execLease
			ownsLease = true
		}
	}

	defer func() {
		if !runSettled && lease != nil && lease.IsValid() {
			if ctx.Err() != nil {
				if task.IsPauseRequested(ctx, nil) {
					settleRun(task.RunInterrupted, task.ExitPaused, "task paused by operator")
				} else {
					settleRun(task.RunInterrupted, task.ExitNeedsHuman, "run interrupted by cancellation")
				}
			} else {
				settleRun(task.RunFailed, task.ExitTerminal, "run exited without explicit completion")
			}
		}
		if ownsLease && lease != nil {
			if execLease, ok := lease.(*task.ExecutionLease); ok {
				_ = execLease.Release()
			}
		}
	}()

	cancelled := func(err error) {
		if task.IsPauseRequested(ctx, err) {
			settleRun(task.RunInterrupted, task.ExitPaused, "task paused by operator")
		} else {
			settleRun(task.RunInterrupted, task.ExitNeedsHuman, err.Error())
		}
		cleanup.Wait()
		r.emitCancelled(emit, state, cancellationCause(ctx, err))
	}
	// Orchestration panics surface as run errors with bounded cleanup
	// (see docs/Runtime.md).
	defer func() {
		if p := recover(); p != nil {
			settleRun(task.RunFailed, task.ExitTerminal, fmt.Sprintf("agent run panicked: %v", p))
			waitDone := make(chan struct{})
			go func() { cleanup.Wait(); close(waitDone) }()
			select {
			case <-waitDone:
			case <-time.After(5 * time.Second):
			}
			func() {
				defer func() { _ = recover() }()
				emit(Event{Type: EventError, Err: fmt.Errorf("agent run panicked: %v", p), TaskState: snapshotPtr(state)})
			}()
		}
	}()
	if err := ctx.Err(); err != nil {
		cancelled(err)
		return
	}

	limits := snap.limits
	// executed records every tool call ID that ran in this run, with
	// its terminal outcome. A repeated ID reuses the recorded result
	// instead of executing again, so a provider retry or a model echo
	// can never duplicate a side-effecting tool call.
	executed := make(map[string]executedCall)
	loops := newLoopDetector()
	var runInjectedSteering []task.SteeringRecord

	// The agent and plan overlay are fixed for the run: build the base
	// prompt (contract + catalog + memory, several KB) once instead of
	// rebuilding it on every iteration. Only the task-state suffix
	// changes per iteration; see refreshSystemPrompt.
	promptBase, hasPromptBase := buildPromptBase(snap)

	for {
		if err := ctx.Err(); err != nil {
			cancelled(err)
			return
		}
		iteration := state.BeginIteration()
		if limits.MaxIterations > 0 && iteration > limits.MaxIterations {
			reason := fmt.Sprintf("stopped after %d iterations (maximum reached)", limits.MaxIterations)
			settleRun(task.RunYieldedBudget, task.ExitYieldedBudget, reason)
			r.emitBlocked(emit, state, reason)
			return
		}

		var pinnedStepID string
		var pinnedStepIntent task.StepIntent
		if hasBinding && binding.TaskID != "" {
			pinnedStepID = binding.StepID
			if t, err := taskStore.Load(binding.TaskID); err == nil {
				if pinnedStepID == "" {
					pinnedStepID = t.ActiveStepID
				}
				if pinnedStepID == "" && lease != nil {
					if execLease, ok := lease.(*task.ExecutionLease); ok {
						if advTask, advErr := taskStore.AdvanceDAGWithLease(ctx, execLease); advErr == nil {
							t = advTask
							pinnedStepID = t.ActiveStepID
						}
					}
				}
				if step := t.FindStep(pinnedStepID); step != nil {
					pinnedStepIntent = step.Intent
					if step.Progress != nil {
						stallsSince, watermarkErr := step.Progress.StallsSinceLastGrant()
						if watermarkErr != nil {
							settleRun(task.RunNeedsHuman, task.ExitNeedsHuman, watermarkErr.Error())
							state.SetStatus(task.StatusBlocked)
							r.emitBlocked(emit, state, watermarkErr.Error())
							return
						}
						maxMacroStalls := t.Budget.EffectiveMaxMacroStalls()
						if stallsSince >= maxMacroStalls {
							reason := fmt.Sprintf("step %s macro-stall ceiling reached: %d stalls >= max %d", pinnedStepID, stallsSince, maxMacroStalls)
							if step.Progress.LastReason != "" {
								reason = fmt.Sprintf("step %s macro-stall ceiling reached: %d stalls >= max %d: %s", pinnedStepID, stallsSince, maxMacroStalls, step.Progress.LastReason)
							}
							settleRun(task.RunNeedsHuman, task.ExitNeedsHuman, reason)
							state.SetStatus(task.StatusBlocked)
							r.emitBlocked(emit, state, reason)
							return
						}
					}
				}
			}
		}

		refreshSystemPrompt(messages, promptBase, hasPromptBase, state)
		if len(runInjectedSteering) > 0 {
			messages = injectSteeringDirectives(messages, runInjectedSteering)
		}

		var (
			currentTurnIndex int
			reservedTurn     bool
		)
		if hasBudgeter {
			res, resErr := budgeter.ReserveTurn(ctx)
			if resErr != nil {
				if errors.Is(resErr, task.ErrUnknownTokenUsageUnderBudget) {
					settleRun(task.RunNeedsHuman, task.ExitNeedsHuman, resErr.Error())
					state.SetStatus(task.StatusBlocked)
					r.emitBlocked(emit, state, resErr.Error())
					return
				}
				if errors.Is(resErr, task.ErrIterationBudgetExhausted) ||
					errors.Is(resErr, task.ErrRunTurnBudgetExhausted) ||
					errors.Is(resErr, task.ErrTokenBudgetExhausted) ||
					errors.Is(resErr, task.ErrBudgetExhausted) {
					settleRun(task.RunYieldedBudget, task.ExitYieldedBudget, resErr.Error())
					state.SetStatus(task.StatusBlocked)
					r.emitBlocked(emit, state, resErr.Error())
					return
				}
				settleRun(task.RunFailed, task.ExitTerminal, resErr.Error())
				emit(Event{Type: EventError, Err: fmt.Errorf("reserving turn: %w", resErr), TaskState: snapshotPtr(state)})
				return
			}
			currentTurnIndex = res.TurnIndex
			reservedTurn = true
		} else if hasBinding && binding.TaskID != "" && lease != nil {
			res, resErr := taskStore.ReserveNextTurnIteration(ctx, lease)
			if resErr != nil {
				if errors.Is(resErr, task.ErrUnknownTokenUsageUnderBudget) {
					settleRun(task.RunNeedsHuman, task.ExitNeedsHuman, resErr.Error())
					state.SetStatus(task.StatusBlocked)
					r.emitBlocked(emit, state, resErr.Error())
					return
				}
				if errors.Is(resErr, task.ErrIterationBudgetExhausted) ||
					errors.Is(resErr, task.ErrRunTurnBudgetExhausted) ||
					errors.Is(resErr, task.ErrTokenBudgetExhausted) ||
					errors.Is(resErr, task.ErrBudgetExhausted) {
					settleRun(task.RunYieldedBudget, task.ExitYieldedBudget, resErr.Error())
					state.SetStatus(task.StatusBlocked)
					r.emitBlocked(emit, state, resErr.Error())
					return
				}
				settleRun(task.RunFailed, task.ExitTerminal, resErr.Error())
				emit(Event{Type: EventError, Err: fmt.Errorf("reserving turn: %w", resErr), TaskState: snapshotPtr(state)})
				return
			}
			if res.Status != task.ReservationCreated {
				msg := fmt.Sprintf("turn reservation returned unexpected status %q", res.Status)
				settleRun(task.RunFailed, task.ExitTerminal, msg)
				emit(Event{Type: EventError, Err: errors.New(msg), TaskState: snapshotPtr(state)})
				return
			}
			currentTurnIndex = res.TurnIndex
			reservedTurn = true
		}

		var turnInjectedIDs []string
		if hasBinding && binding.TaskID != "" && taskStore != nil {
			claimedSteering, claimErr := taskStore.ClaimPendingSteering(ctx, binding.TaskID, runID)
			if claimErr != nil {
				if ctx.Err() != nil {
					cancelled(ctx.Err())
					return
				}
				settleRun(task.RunFailed, task.ExitTerminal, claimErr.Error())
				emit(Event{Type: EventError, Err: fmt.Errorf("claiming pending steering for task %s: %w", binding.TaskID, claimErr), TaskState: snapshotPtr(state)})
				return
			}
			alreadyInjected := make(map[string]struct{}, len(runInjectedSteering))
			for _, rec := range runInjectedSteering {
				alreadyInjected[rec.ID] = struct{}{}
			}
			var newlyClaimed []task.SteeringRecord
			for _, rec := range claimedSteering {
				if _, exists := alreadyInjected[rec.ID]; exists {
					continue
				}
				newlyClaimed = append(newlyClaimed, rec)
				turnInjectedIDs = append(turnInjectedIDs, rec.ID)
			}
			if len(newlyClaimed) > 0 {
				runInjectedSteering = append(runInjectedSteering, newlyClaimed...)
				messages = injectSteeringDirectives(messages, newlyClaimed)
				injectedTime := time.Now().UTC()
				if injErr := taskStore.RecordSteeringInjected(ctx, binding.TaskID, turnInjectedIDs, injectedTime); injErr != nil {
					if ctx.Err() != nil {
						cancelled(ctx.Err())
						return
					}
					settleRun(task.RunFailed, task.ExitTerminal, injErr.Error())
					emit(Event{Type: EventError, Err: fmt.Errorf("recording steering injection for task %s: %w", binding.TaskID, injErr), TaskState: snapshotPtr(state)})
					return
				}
			}
		}

		// Window the provider view every turn so conversation/tool
		// history can never grow past the model's context budget. The
		// full messages slice is retained for future windows; only
		// this turn's request is bounded.
		windowed := windowForProvider(messages, snap)
		turnStart := time.Now()
		tr.TurnStart(int64(iteration), len(windowed), estimateMessagesTokens(windowed))
		response, hasAmbiguous, err := r.runModelTurn(ctx, windowed, emit, snap)
		turnDuration := time.Since(turnStart)
		if reservedTurn {
			reconcileCtx, cancelReconcile := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			if hasBudgeter {
				var recErr error
				if err != nil {
					recErr = budgeter.ReconcileUsage(reconcileCtx, currentTurnIndex, 0, 0, turnDuration, true)
				} else {
					promptTok := int64(response.Usage.PromptTokens)
					compTok := int64(response.Usage.CompletionTokens)
					recErr = budgeter.ReconcileUsage(reconcileCtx, currentTurnIndex, promptTok, compTok, turnDuration, hasAmbiguous)
				}
				if recErr != nil {
					wrappedRecErr := fmt.Errorf("reconciling turn usage: %w", recErr)
					if err == nil {
						err = wrappedRecErr
					} else {
						err = errors.Join(err, wrappedRecErr)
					}
				}
			} else if lease != nil {
				var recErr error
				if err != nil {
					_, recErr = taskStore.ReconcileTurnUsage(reconcileCtx, lease, currentTurnIndex, 0, 0, turnDuration, true)
				} else {
					promptTok := int64(response.Usage.PromptTokens)
					compTok := int64(response.Usage.CompletionTokens)
					_, recErr = taskStore.ReconcileTurnUsage(reconcileCtx, lease, currentTurnIndex, promptTok, compTok, turnDuration, hasAmbiguous)
				}
				if recErr != nil {
					wrappedRecErr := fmt.Errorf("reconciling turn usage: %w", recErr)
					if err == nil {
						err = wrappedRecErr
					} else {
						err = errors.Join(err, wrappedRecErr)
					}
				}
			}
			cancelReconcile()
		}
		if err != nil {
			tr.TurnError(int64(iteration), err, time.Since(turnStart))
			if cancellationErr(ctx, err) {
				cancelled(cancellationCause(ctx, err))
				return
			}
			settleRun(task.RunFailed, task.ExitTerminal, err.Error())
			emit(Event{Type: EventError, Err: err, TaskState: snapshotPtr(state)})
			return
		}
		if len(turnInjectedIDs) > 0 && hasBinding && binding.TaskID != "" && taskStore != nil {
			if ackErr := taskStore.AcknowledgeSteering(ctx, binding.TaskID, turnInjectedIDs); ackErr != nil {
				if ctx.Err() != nil {
					cancelled(ctx.Err())
					return
				}
				settleRun(task.RunFailed, task.ExitTerminal, fmt.Sprintf("acknowledging steering directives: %v", ackErr))
				emit(Event{Type: EventError, Err: fmt.Errorf("acknowledging steering directives for task %s: %w", binding.TaskID, ackErr), TaskState: snapshotPtr(state)})
				return
			}
		}
		tr.TurnEnd(int64(iteration), string(response.StopReason),
			response.Usage.PromptTokens, response.Usage.CompletionTokens,
			response.Usage.TotalTokens, len(response.ToolCalls), time.Since(turnStart))

		// Length exhaustion is incomplete, not success — with or without
		// tool calls. A length-truncated turn may carry partial argument
		// JSON; executing it would run an operation the model never
		// completed. Block without executing so partial output is never
		// confused with successful completion.
		if response.StopReason == providers.FinishLength {
			settleRun(task.RunFailed, task.ExitTerminal, "model output truncated due to length limit")
			r.emitBlocked(emit, state, "model output truncated due to length limit (finish_reason=length) - response incomplete; retry with narrower tool output, fewer turns in context, or a model with a larger context window")
			return
		}
		if len(response.ToolCalls) == 0 {
			if hasBinding && binding.TaskID != "" {
				isStepComplete := false
				var currentTask *task.PersistentTask
				t, loadErr := taskStore.Load(binding.TaskID)
				if loadErr != nil {
					msg := fmt.Sprintf("loading task %s to verify step completion: %v", binding.TaskID, loadErr)
					settleRun(task.RunFailed, task.ExitTerminal, msg)
					emit(Event{Type: EventError, Err: fmt.Errorf("loading task %s to verify step completion: %w", binding.TaskID, loadErr), TaskState: snapshotPtr(state)})
					return
				}
				currentTask = t
				if step := t.FindStep(pinnedStepID); step != nil {
					if step.Status == task.StepComplete {
						isStepComplete = true
					}
				}
				if !isStepComplete {
					// Incomplete task step: bounded run completed conversing without
					// verifying step completion. Emit StatusPartial so CLI exits with
					// ExitUnverified (5).
					settleRun(task.RunYieldedBudget, task.ExitUnverified, "step verification incomplete")
					state.SetStatus(task.StatusPartial)
					emit(Event{
						Type:      EventDone,
						Response:  &response,
						Status:    task.StatusPartial,
						TaskState: snapshotPtr(state),
					})
					return
				}

				// Step completed! Advance DAG to next ready step
				if execLease, ok := lease.(*task.ExecutionLease); ok {
					if advanced, advErr := taskStore.AdvanceDAGWithLease(ctx, execLease); advErr == nil {
						currentTask = advanced
					}
				}
				dagComplete := false
				if currentTask != nil {
					dagComplete, _ = task.IsDAGComplete(currentTask.Steps)
				}
				if dagComplete || (currentTask != nil && len(currentTask.Steps) == 0) {
					settleRun(task.RunCompleted, task.ExitOK, "all task steps complete")
					status := task.StatusVerified
					state.SetStatus(status)
					emit(Event{
						Type:      EventDone,
						Response:  &response,
						Status:    status,
						TaskState: snapshotPtr(state),
					})
					return
				}

				// More steps remain in DAG: yield cleanly so next run or step can proceed
				settleRun(task.RunYieldedBudget, task.ExitOK, "step verification complete; advancing to next step")
				status := task.StatusVerified
				state.SetStatus(status)
				emit(Event{
					Type:      EventDone,
					Response:  &response,
					Status:    status,
					TaskState: snapshotPtr(state),
				})
				return
			}

			status := state.FinalStatus()
			state.SetStatus(status)
			emit(Event{Type: EventDone, Response: &response, Status: status, TaskState: snapshotPtr(state)})
			return
		}

		if limits.MaxToolCalls > 0 && state.ToolCallCount()+len(response.ToolCalls) > limits.MaxToolCalls {
			reason := fmt.Sprintf("stopped after %d tool calls (maximum reached)", limits.MaxToolCalls)
			settleRun(task.RunYieldedBudget, task.ExitYieldedBudget, reason)
			r.emitBlocked(emit, state, reason)
			return
		}

		// Duplicate IDs reuse the recorded result without re-executing
		// (see executeCalls): they must not append a second
		// assistant/tool-result pair with the same ID to history,
		// which would bloat replay and risk strict-provider
		// rejection. The same non-empty ID twice in one batch keeps
		// only its first occurrence. Filter to not-yet-seen calls for
		// history; the full batch still goes to executeCalls so
		// idempotency and transcript events are unchanged. Empty IDs
		// carry no identity and always persist.
		skipHistory := make([]bool, len(response.ToolCalls))
		for i, tc := range response.ToolCalls {
			if tc.ID == "" {
				continue
			}
			if _, ok := executed[tc.ID]; ok {
				skipHistory[i] = true
				continue
			}
			for _, prev := range response.ToolCalls[:i] {
				if prev.ID == tc.ID {
					skipHistory[i] = true
					break
				}
			}
		}
		newCalls := make([]providers.ToolCall, 0, len(response.ToolCalls))
		for i, tc := range response.ToolCalls {
			if skipHistory[i] {
				continue
			}
			newCalls = append(newCalls, tc)
		}
		if len(newCalls) > 0 {
			messages = append(messages, providers.Message{
				Role:      providers.AssistantRole,
				Content:   response.Content,
				ToolCalls: newCalls,
			})
		}

		if snap.scheduler == nil || snap.manager == nil {
			emit(Event{Type: EventError, Err: fmt.Errorf("tool system not initialized"), TaskState: snapshotPtr(state)})
			return
		}
		loopCalls, loopIndexes := freshCallsForLoopDetection(response.ToolCalls, executed)
		results := r.executeCalls(ctx, response.ToolCalls, emit, snap, executed)

		if ctx.Err() != nil {
			cancelled(ctx.Err())
			return
		}

		var updatedTask *task.PersistentTask
		if hasBinding && binding.TaskID != "" && pinnedStepID != "" {
			wsRoot := binding.WorkspaceDir
			if wsRoot == "" {
				wsRoot = snap.workspaceRoot
			}
			evidence := ExtractTurnEvidence(wsRoot, response.ToolCalls, results)
			assessmentID := fmt.Sprintf("%s:%s:turn:%d", runID, pinnedStepID, iteration)
			var evalErr error
			_, updatedTask, _, evalErr = taskStore.EvaluateAndRecordAssessment(
				ctx,
				binding.TaskID,
				pinnedStepID,
				assessmentID,
				pinnedStepIntent,
				evidence,
				time.Now(),
				wsRoot,
			)
			if evalErr != nil {
				if ctx.Err() != nil {
					cancelled(ctx.Err())
					return
				}
				if errors.Is(evalErr, task.ErrIntentMismatch) || errors.Is(evalErr, task.ErrStepNotFound) {
					emit(Event{Type: EventError, Err: evalErr, TaskState: snapshotPtr(state)})
					return
				}
			}

			// Stage 6: Intent-Switching on Verification Failure
			if pinnedStepIntent == task.IntentImplementation &&
				((evidence.Verification.Executed && evidence.Verification.HasExitCode && evidence.Verification.ExitCode != 0) ||
					(evidence.Tests != nil && evidence.Tests.RanTests && evidence.Tests.FailingCount > 0)) {
				if execLease, ok := lease.(*task.ExecutionLease); ok {
					dec, repaired, repErr := taskStore.DiagnoseAndRepairStepWithLease(ctx, execLease, pinnedStepID, evidence, nil)
					if repErr == nil {
						updatedTask = repaired
						if dec.Strategy == task.StrategySwitchToDebug {
							pinnedStepIntent = task.IntentDebugging
						}
					}
				}
			}
		}

		for i, tc := range response.ToolCalls {
			result := results[i]
			state.RecordToolOutcome(tc.Name, result.Success, result.CommandFailure)
			if skipHistory[i] {
				continue
			}
			content := truncateToolResult(result.Content)
			content = session.ScrubContent(content)
			content = session.FenceToolResult(tc.Name, content)
			messages = append(messages, providers.Message{
				Role:       providers.ToolRole,
				Name:       tc.Name,
				Content:    content,
				ToolCallID: tc.ID,
			})
		}

		// Stage 7: Turn-Boundary Stall & Run Budget Yield
		if hasBinding && binding.TaskID != "" {
			if updatedTask == nil {
				if t, err := taskStore.Load(binding.TaskID); err == nil {
					updatedTask = t
				}
			}
			if updatedTask != nil {
				// Macro-stall & streak yield checks on active step
				if pinnedStepID != "" {
					if step := updatedTask.FindStep(pinnedStepID); step != nil && step.Progress != nil {
						// 1. Watermark integrity check
						stallsSince, watermarkErr := step.Progress.StallsSinceLastGrant()
						if watermarkErr != nil {
							settleRun(task.RunNeedsHuman, task.ExitNeedsHuman, watermarkErr.Error())
							state.SetStatus(task.StatusBlocked)
							r.emitBlocked(emit, state, watermarkErr.Error())
							return
						}

						// 2. Macro-stall ceiling check
						maxMacroStalls := updatedTask.Budget.EffectiveMaxMacroStalls()
						if stallsSince >= maxMacroStalls {
							reason := fmt.Sprintf("step %s macro-stall ceiling reached: %d stalls >= max %d", pinnedStepID, stallsSince, maxMacroStalls)
							if step.Progress.LastReason != "" {
								reason = fmt.Sprintf("step %s macro-stall ceiling reached: %d stalls >= max %d: %s", pinnedStepID, stallsSince, maxMacroStalls, step.Progress.LastReason)
							}
							settleRun(task.RunNeedsHuman, task.ExitNeedsHuman, reason)
							state.SetStatus(task.StatusBlocked)
							r.emitBlocked(emit, state, reason)
							return
						}

						// 3. Consecutive stall streak yield check
						maxStallStreak := updatedTask.Budget.MaxStallStreak
						if maxStallStreak <= 0 {
							maxStallStreak = 5
						}
						if step.Progress.StallStreak >= maxStallStreak {
							reason := fmt.Sprintf("step %s stalled: streak %d >= max %d", pinnedStepID, step.Progress.StallStreak, maxStallStreak)
							if step.Progress.LastReason != "" {
								reason = fmt.Sprintf("step %s stalled: streak %d >= max %d: %s", pinnedStepID, step.Progress.StallStreak, maxStallStreak, step.Progress.LastReason)
							}
							settleRun(task.RunYieldedStalled, task.ExitRetryable, reason)
							r.emitBlocked(emit, state, reason)
							return
						}
					}
				}

				// 4. Bounded run turn budget yield check
				if updatedTask.Budget.MaxTurnsPerRun > 0 {
					for i := range updatedTask.Runs {
						if updatedTask.Runs[i].RunID == runID {
							if updatedTask.Runs[i].TurnsUsed >= updatedTask.Budget.MaxTurnsPerRun {
								reason := fmt.Sprintf("run %s reached MaxTurnsPerRun limit (%d)", runID, updatedTask.Budget.MaxTurnsPerRun)
								settleRun(task.RunYieldedBudget, task.ExitYieldedBudget, reason)
								r.emitBlocked(emit, state, reason)
								return
							}
							break
						}
					}
				}
			}
		}

		loopResults := make([]ToolResult, len(loopIndexes))
		for i, index := range loopIndexes {
			loopResults[i] = results[index]
		}
		if loops.Observe(loopCalls, loopResults) {
			reason := "Agent stopped: repeated tool execution detected without meaningful progress."
			settleRun(task.RunNeedsHuman, task.ExitNeedsHuman, reason)
			state.SetStatus(task.StatusBlocked)
			r.emitBlocked(emit, state, reason)
			return
		}

		if limits.MaxConsecutiveFailures > 0 && state.ConsecutiveFailures() >= limits.MaxConsecutiveFailures {
			reason := fmt.Sprintf(
				"stopped after %d consecutive tool failures - the agent appears stuck", state.ConsecutiveFailures())
			settleRun(task.RunNeedsHuman, task.ExitNeedsHuman, reason)
			state.SetStatus(task.StatusBlocked)
			r.emitBlocked(emit, state, reason)
			return
		}
	}
}

// freshCallsForLoopDetection excludes a provider replay of an already-seen
// call ID. executeCalls reuses that result without invoking a tool, so it is
// not repeated execution and cannot cause side effects. Fresh IDs (and calls
// without IDs) remain visible to the progress guard.
func freshCallsForLoopDetection(calls []providers.ToolCall, executed map[string]executedCall) ([]providers.ToolCall, []int) {
	fresh := make([]providers.ToolCall, 0, len(calls))
	indexes := make([]int, 0, len(calls))
	for i, call := range calls {
		if call.ID != "" {
			if _, exists := executed[call.ID]; exists {
				continue
			}
		}
		fresh = append(fresh, call)
		indexes = append(indexes, i)
	}
	return fresh, indexes
}

// executedCall is the recorded outcome of one tool call ID within a
// run: the result plus the terminal event kind originally emitted, so
// a repeated ID replays the identical observable outcome.
type executedCall struct {
	result   ToolResult
	terminal EventType
}

// executeCalls runs one batch of tool calls with run-scoped idempotency.
// Calls whose non-empty ID already executed reuse the recorded result
// (marked explicitly, never silently) and emit the same Start/terminal
// event pair, keeping transcript and session pairing intact. Calls
// without IDs always execute — without identity there is nothing safe
// to key on. Fresh calls run concurrently through the scheduler; the
// returned slice aligns with calls.
func (r *Runtime) executeCalls(ctx context.Context, calls []providers.ToolCall, emit func(Event) bool, snap runSnapshot, executed map[string]executedCall) []ToolResult {
	results := make([]ToolResult, len(calls))
	var fresh []providers.ToolCall
	var freshIdx []int
	for i := range calls {
		tc := calls[i]
		if tc.ID != "" {
			if prev, ok := executed[tc.ID]; ok {
				dup := prev.result
				dup.Content += "\n\n[note: this tool call repeats call " + tc.ID +
					" from earlier in the same run; the recorded result is reused and the tool was not executed again]"
				results[i] = dup
				call := tc
				emit(Event{Type: EventToolStart, ToolCall: &call})
				emit(Event{Type: prev.terminal, ToolResult: &dup})
				continue
			}
		}
		fresh = append(fresh, tc)
		freshIdx = append(freshIdx, i)
	}
	if len(fresh) > 0 {
		// Concurrency follows negotiated capabilities: providers that
		// report no parallel tool support run batches sequentially.
		// Unreported providers keep the configured concurrency.
		maxConc := snap.scheduler.cfg.MaxConcurrency
		if snap.capsReported && !snap.caps.ParallelToolCalls {
			maxConc = 1
		}
		terminals := make(map[string]EventType, len(fresh))
		watchEmit := func(e Event) bool {
			if e.ToolResult != nil {
				switch e.Type {
				case EventToolFinish, EventToolFailed, EventToolCancelled, EventToolDenied:
					terminals[e.ToolResult.ToolCallID] = e.Type
				}
			}
			return emit(e)
		}
		freshResults := snap.scheduler.runWithConcurrency(ctx, fresh, watchEmit, snap.manager, maxConc)
		for j, res := range freshResults {
			results[freshIdx[j]] = res
			id := fresh[j].ID
			if id == "" {
				continue
			}
			terminal, ok := terminals[id]
			if !ok {
				// No terminal event (e.g. cancelled before start, which
				// is deliberately eventless): record as cancelled so a
				// repeat can never execute what this run skipped.
				terminal = EventToolCancelled
			}
			executed[id] = executedCall{result: res, terminal: terminal}
		}
	}
	return results
}

// toolCallingAllowed reports whether tool definitions are offered this
// turn. Definitions are withheld only when the provider explicitly
// reports no tool support; unreported providers keep the historical
// behavior of receiving them.
func toolCallingAllowed(snap runSnapshot) bool {
	return !snap.capsReported || snap.caps.ToolCalling
}

// emitBlocked reports a runtime-enforced stop with the final task snapshot.
func (r *Runtime) emitBlocked(emit func(Event) bool, state *task.State, reason string) {
	state.SetStatus(task.StatusBlocked)
	emit(Event{
		Type:      EventBlocked,
		Status:    task.StatusBlocked,
		TaskState: snapshotPtr(state),
		Err:       fmt.Errorf("%s", reason),
	})
}

// emitCancelled preserves cancellation as a first-class terminal result.
// Providers may return context.Canceled directly or the caller's context
// may have already been cancelled; both are a user/run-control outcome, not
// a model-provider failure.
func (r *Runtime) emitCancelled(emit func(Event) bool, state *task.State, err error) {
	if err == nil {
		err = context.Canceled
	}
	emit(Event{
		Type:      EventCancelled,
		TaskState: snapshotPtr(state),
		Err:       err,
	})
}

func cancellationErr(ctx context.Context, err error) bool {
	return ctx.Err() != nil || errors.Is(err, context.Canceled)
}

func cancellationCause(ctx context.Context, err error) error {
	if ctx != nil {
		if cause := context.Cause(ctx); cause != nil && !errors.Is(cause, context.Canceled) {
			return cause
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
	}
	return err
}

func snapshotPtr(state *task.State) *task.Snapshot {
	snap := state.Snapshot()
	return &snap
}
