package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"forcefield/internal/config"
	"forcefield/internal/providers"
	"forcefield/internal/runtime"
	"forcefield/internal/task"
	"forcefield/internal/worker"
)

var (
	workerStdio     bool
	workerRuntime   bool
	workerWorkspace string
	workerAgent     string
	workerProvider  string
	workerModel     string
)

var workerCmd = &cobra.Command{
	Use:   "worker",
	Short: "Run a standalone Babbage worker process",
	Args:  cobra.NoArgs,
	Long: `Run a standalone Babbage worker communicating over typed UTF-8 NDJSON on stdio.

Stdout is reserved exclusively for protocol frames; diagnostics are written to stderr.`,
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		if !workerStdio {
			return errors.New("worker: --stdio is required")
		}
		cfg := worker.StdioConfig{
			Stdin:  cmd.InOrStdin(),
			Stdout: cmd.OutOrStdout(),
			Stderr: cmd.ErrOrStderr(),
			PID:    os.Getpid(),
		}
		if workerRuntime {
			if ws := strings.TrimSpace(workerWorkspace); ws != "" {
				abs, err := filepath.Abs(ws)
				if err != nil {
					return fmt.Errorf("worker: resolve --workspace %q: %w", ws, err)
				}
				info, err := os.Stat(abs)
				if err != nil {
					return fmt.Errorf("worker: stat --workspace %q: %w", abs, err)
				}
				if !info.IsDir() {
					return fmt.Errorf("worker: --workspace %q is not a directory", abs)
				}
				if err := os.Chdir(abs); err != nil {
					return fmt.Errorf("worker: chdir --workspace %q: %w", abs, err)
				}
			}
			cfg.Handler = worker.NewRuntimeExecuteHandler(func(agentType string) (worker.RuntimeStreamer, error) {
				return newWorkerRuntimeStreamer(agentType, workerAgent, workerProvider, workerModel)
			})
		}
		return worker.RunStdio(cmd.Context(), cfg)
	},
}

func init() {
	workerCmd.Flags().BoolVar(&workerStdio, "stdio", false, "communicate over stdin/stdout using typed NDJSON")
	workerCmd.Flags().BoolVar(&workerRuntime, "runtime", false, "enable live provider-backed runtime execution")
	workerCmd.Flags().StringVar(&workerWorkspace, "workspace", "", "workspace directory to chdir into before constructing the runtime")
	workerCmd.Flags().StringVar(&workerAgent, "agent", "", "default agent override (falls back to request agent_type)")
	workerCmd.Flags().StringVar(&workerProvider, "provider", "", "optional provider override")
	workerCmd.Flags().StringVar(&workerModel, "model", "", "optional model override")
	rootCmd.AddCommand(workerCmd)
}

func newWorkerRuntimeStreamer(reqAgentType, agentOverride, providerOverride, modelOverride string) (worker.RuntimeStreamer, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}
	if p := strings.TrimSpace(providerOverride); p != "" {
		cfg.Model.Provider = p
	}
	if m := strings.TrimSpace(modelOverride); m != "" {
		cfg.Model.Name = m
	}

	rt, err := runtime.NewFromConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("create runtime: %w", err)
	}
	// CRITICAL (C1): fail closed on permission prompts so the runtime never
	// falls back to permissions.NewStdinAsker() and corrupts the NDJSON stdio pipe.
	rt.SetPermissionAsker(nil)

	effectiveAgent := strings.TrimSpace(agentOverride)
	if effectiveAgent == "" {
		effectiveAgent = strings.TrimSpace(reqAgentType)
	}
	if effectiveAgent != "" {
		if err := rt.SetAgent(effectiveAgent); err != nil {
			_ = rt.Close()
			return nil, fmt.Errorf("set agent %q: %w", effectiveAgent, err)
		}
	}
	if p := strings.TrimSpace(providerOverride); p != "" {
		if err := rt.SetProvider(p); err != nil {
			_ = rt.Close()
			return nil, fmt.Errorf("set provider %q: %w", p, err)
		}
	}
	if m := strings.TrimSpace(modelOverride); m != "" {
		if err := rt.SetModel(m); err != nil {
			_ = rt.Close()
			return nil, fmt.Errorf("set model %q: %w", m, err)
		}
	}
	return &runtimeStreamerAdapter{rt: rt}, nil
}

type runtimeStreamerAdapter struct {
	rt *runtime.Runtime
}

func (*runtimeStreamerAdapter) ManagesPerTurnBroker() bool {
	return true
}

func (a *runtimeStreamerAdapter) Close() error {
	if a == nil || a.rt == nil {
		return nil
	}
	return a.rt.Close()
}

type brokerTurnBudgeter struct {
	broker worker.BrokerCaller
	stepID string

	mu               sync.Mutex
	turnsUsed        int
	promptTokens     int64
	completionTokens int64
	lastReserveErr   error
}

func (b *brokerTurnBudgeter) ReserveTurn(ctx context.Context) (runtime.TurnReservation, error) {
	raw, err := json.Marshal(map[string]any{
		"step_id": b.stepID,
	})
	if err != nil {
		return runtime.TurnReservation{}, err
	}
	bResp, err := b.broker.CallBroker(ctx, worker.BrokerRequestPayload{
		Op:   worker.BrokerOpReserveTurn,
		Data: raw,
	})
	if err != nil {
		b.mu.Lock()
		b.lastReserveErr = err
		b.mu.Unlock()
		return runtime.TurnReservation{}, fmt.Errorf("broker reserve_turn: %w", err)
	}
	if !bResp.OK {
		var rErr error
		switch bResp.ErrorCode {
		case "budget_exhausted":
			rErr = fmt.Errorf("%w: %s", task.ErrBudgetExhausted, bResp.Error)
		case "unknown_tokens_blocked":
			rErr = fmt.Errorf("%w: %s", task.ErrUnknownTokenUsageUnderBudget, bResp.Error)
		default:
			rErr = fmt.Errorf("broker reserve_turn [%s]: %s", bResp.ErrorCode, bResp.Error)
		}
		b.mu.Lock()
		b.lastReserveErr = rErr
		b.mu.Unlock()
		return runtime.TurnReservation{}, rErr
	}
	var rsv struct {
		TurnIndex int `json:"turn_index"`
	}
	if err := json.Unmarshal(bResp.Data, &rsv); err != nil {
		rErr := fmt.Errorf("broker reserve_turn: decode response: %w", err)
		b.mu.Lock()
		b.lastReserveErr = rErr
		b.mu.Unlock()
		return runtime.TurnReservation{}, rErr
	}
	return runtime.TurnReservation{TurnIndex: rsv.TurnIndex}, nil
}

func (b *brokerTurnBudgeter) ReconcileUsage(ctx context.Context, turnIndex int, promptTokens, completionTokens int64, duration time.Duration, ambiguous bool) error {
	payload := map[string]any{
		"turn_index":        turnIndex,
		"prompt_tokens":     promptTokens,
		"completion_tokens": completionTokens,
		"duration_ms":       duration.Milliseconds(),
	}
	if ambiguous {
		payload["ambiguous"] = true
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	rCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	bResp, err := b.broker.CallBroker(rCtx, worker.BrokerRequestPayload{
		Op:   worker.BrokerOpReconcileUsage,
		Data: raw,
	})
	if err != nil {
		return fmt.Errorf("broker reconcile_usage: %w", err)
	}
	if !bResp.OK {
		return fmt.Errorf("broker reconcile_usage [%s]: %s", bResp.ErrorCode, bResp.Error)
	}

	b.mu.Lock()
	b.turnsUsed++
	b.promptTokens += promptTokens
	b.completionTokens += completionTokens
	b.mu.Unlock()
	return nil
}

func (b *brokerTurnBudgeter) snapshotTotals() (turns int, prompt, completion int64, reserveErr error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.turnsUsed, b.promptTokens, b.completionTokens, b.lastReserveErr
}

func (a *runtimeStreamerAdapter) StreamStep(ctx context.Context, req worker.ExecutePayload) (<-chan worker.RuntimeEvent, error) {
	prompt := buildWorkerPrompt(req)
	var budgeter *brokerTurnBudgeter
	if broker := worker.BrokerCallerFromContext(ctx); broker != nil {
		budgeter = &brokerTurnBudgeter{
			broker: broker,
			stepID: req.StepID,
		}
		ctx = runtime.WithTurnBudgeter(ctx, budgeter)
	}
	// Never attach TaskBinding here: the parent owns Tier 1/2/3 persistence via broker.
	events, err := a.rt.StreamChat(ctx, []providers.Message{
		{
			Role:    providers.UserRole,
			Content: prompt,
		},
	})
	if err != nil {
		return nil, err
	}

	out := make(chan worker.RuntimeEvent, 16)
	go func() {
		defer close(out)
		for ev := range events {
			switch ev.Type {
			case runtime.EventText:
				if ev.Text != "" {
					out <- worker.RuntimeEvent{
						Kind: worker.RuntimeEventText,
						Text: ev.Text,
					}
				}
			case runtime.EventDone:
				if budgeter == nil {
					if ev.Response != nil && (ev.Response.Usage.PromptTokens > 0 || ev.Response.Usage.CompletionTokens > 0) {
						out <- worker.RuntimeEvent{
							Kind:             worker.RuntimeEventUsage,
							PromptTokens:     int64(ev.Response.Usage.PromptTokens),
							CompletionTokens: int64(ev.Response.Usage.CompletionTokens),
						}
					}
					out <- worker.RuntimeEvent{Kind: worker.RuntimeEventTurnEnd}
				}
			case runtime.EventError:
				out <- worker.RuntimeEvent{
					Kind: worker.RuntimeEventError,
					Err:  ev.Err,
				}
			case runtime.EventCancelled:
				out <- worker.RuntimeEvent{
					Kind: worker.RuntimeEventCancelled,
					Err:  ev.Err,
				}
			case runtime.EventBlocked:
				err := ev.Err
				if budgeter != nil {
					if _, _, _, rErr := budgeter.snapshotTotals(); rErr != nil {
						err = rErr
					}
				}
				if err == nil {
					err = fmt.Errorf("runtime blocked (status=%s)", ev.Status)
				}
				out <- worker.RuntimeEvent{
					Kind: worker.RuntimeEventError,
					Err:  err,
				}
			}
		}
		if budgeter != nil {
			turns, promptTok, compTok, _ := budgeter.snapshotTotals()
			if promptTok > 0 || compTok > 0 {
				out <- worker.RuntimeEvent{
					Kind:             worker.RuntimeEventUsage,
					PromptTokens:     promptTok,
					CompletionTokens: compTok,
				}
			}
			for i := 0; i < turns; i++ {
				out <- worker.RuntimeEvent{Kind: worker.RuntimeEventTurnEnd}
			}
		}
	}()
	return out, nil
}

func buildWorkerPrompt(req worker.ExecutePayload) string {
	if p := strings.TrimSpace(req.Prompt); p != "" {
		return p
	}
	var parts []string
	if t := strings.TrimSpace(req.Title); t != "" {
		parts = append(parts, t)
	}
	if d := strings.TrimSpace(req.Description); d != "" {
		parts = append(parts, d)
	}
	if i := strings.TrimSpace(req.Intent); i != "" {
		parts = append(parts, "Intent: "+i)
	}
	if len(req.TargetFiles) > 0 {
		parts = append(parts, "Target files: "+strings.Join(req.TargetFiles, ", "))
	}
	if len(parts) == 0 {
		return "Execute step " + req.StepID
	}
	return strings.Join(parts, "\n")
}
