package runtime

import (
	"fmt"
	"regexp"
	"strings"

	"forcefield/internal/agent"
	"forcefield/internal/providers"
	"forcefield/internal/session"
	"forcefield/internal/task"
)

func (r *Runtime) buildMessages(history []providers.Message) []providers.Message {
	if r == nil {
		return append([]providers.Message{{Role: providers.SystemRole}}, history...)
	}
	r.mu.RLock()
	agent := r.agent
	cfg := r.cfg
	provider := r.provider
	activeAgent := r.activeAgent
	r.mu.RUnlock()
	budget := DefaultContextBudget()
	if cfg != nil {
		budget = contextBudgetFromConfig(cfg, cfg.Model.Name, activeAgent, providers.ResolveCapabilities(provider, cfg.Model.Name))
	}
	return buildMessagesWithBudget(history, agent, budget)
}

// buildMessagesWithAgent builds the bounded history window for an explicit
// agent snapshot so background runs never read live switchable state.
// It uses the default budget (message-count windowing, pair-aware); use
// buildMessagesWithBudget when a resolved per-model budget is available.
func buildMessagesWithAgent(history []providers.Message, agent *agent.Agent) []providers.Message {
	return buildMessagesWithBudget(history, agent, DefaultContextBudget())
}

// buildMessagesWithBudget is buildMessagesWithAgent with an explicit
// context budget: token-aware when the model's window is known, otherwise
// message-count windowing. It always preserves the system prompt, the
// first user message (task goal), recent turns, and tool call/result
// pairing, reserving space for the next model response.
func buildMessagesWithBudget(history []providers.Message, agent *agent.Agent, budget ContextBudget) []providers.Message {
	prompt := ""
	if agent != nil {
		prompt = agent.BuildSystemPrompt()
	}
	system := providers.Message{
		Role:    providers.SystemRole,
		Content: prompt,
	}
	out, _ := budget.SelectContext(system, history)
	return out
}

// windowForProvider splits a full run history (system at [0]) into the
// budgeted provider view for one turn. The full history is never mutated:
// callers keep appending to it while each model request stays within the
// snapshot's context budget.
func windowForProvider(messages []providers.Message, snap runSnapshot) []providers.Message {
	if len(messages) == 0 {
		return buildMessagesWithBudget(nil, snap.agent, snap.contextBudget)
	}
	if messages[0].Role != providers.SystemRole {
		return buildMessagesWithBudget(messages, snap.agent, snap.contextBudget)
	}
	out, _ := snap.contextBudget.SelectContext(messages[0], messages[1:])
	return out
}

// estimateMessagesTokens sums the context-budget token estimates for a
// provider-bound message window. Used for trace metadata only.
func estimateMessagesTokens(messages []providers.Message) int {
	total := 0
	for _, m := range messages {
		total += messageTokens(m)
	}
	return total
}

// buildPromptBase renders the run-fixed part of the system prompt: the
// agent's base prompt, the mode overlay (so plan-mode runs keep their
// constraint on every iteration), and — when the run has an orchestrator
// and the mode can actually delegate — the delegation fan-out contract
// (parents and delegatable children alike; the child snapshot copies the
// parent's orchestrator and always runs chat mode). The second result is
// false when there is no agent, in which case refreshSystemPrompt leaves
// the system message untouched, exactly as before.
//
// The delegation overlay is skipped in plan mode: planManager strips
// delegate from the tool universe there, and prompting the model to fan
// out calls it cannot make would contradict the read-only planning
// policy (Phase 6 audit). Children are exempt by construction — they
// always run chat mode regardless of the parent's mode.
func buildPromptBase(snap runSnapshot) (string, bool) {
	if snap.agent == nil {
		return "", false
	}
	prompt := snap.agent.BuildSystemPrompt() + snap.mode.planOverlay()
	if snap.orch != nil && snap.mode != ModePlan {
		prompt += orchestrationOverlay
	}
	return prompt, true
}

// orchestrationOverlay carries the fan-out contract the delegate tool
// schema cannot state fully: independent delegations belong in one
// response, where the scheduler executes them concurrently. Without it
// the model defaults to one delegation per response and the runtime's
// concurrency is never exercised (the Phase 5 sequential-delegation
// finding).
//
// It also states the native batch form: one delegate call carrying a
// tasks array launches every declared task as its own child run, so a
// parent can fan out without depending on the model emitting several
// parallel tool calls.
const orchestrationOverlay = `

### Delegation

The delegate tool runs child agent runs concurrently. When a request decomposes into independent subtasks, issue the delegate calls for them together in ONE response: they execute in parallel up to the configured child limit, and each child's report arrives as its own tool result. Wait for every result before synthesizing your answer.

You can also fan out with ONE delegate call that carries a "tasks" array: each task names its own agent and task description, and the runtime launches every admitted task as its own child run concurrently (still bounded by the child limit, the depth limit, and the per-run spawn budget). The result reports the tasks in the order you declared them, one section each, and says honestly how many completed, failed, or were not admitted. Use the batch form when the subtasks are independent and you already know which agent each one needs; one failed task never cancels its siblings.

Delegate one call per response only when the next task depends on the previous result, or after a rejection — read the rejection reason, which names the budget to respect (depth, per-run count, or concurrency).`

// refreshSystemPrompt adds the current task digest to the system message.
// base is the run-fixed prompt from buildPromptBase; only the digest
// suffix is recomputed per iteration.
func refreshSystemPrompt(messages []providers.Message, base string, ok bool, state *task.State) {
	if len(messages) == 0 || messages[0].Role != providers.SystemRole {
		return
	}
	if !ok {
		return
	}

	summary := state.Summary()
	if summary == "" {
		messages[0].Content = base
		return
	}

	messages[0].Content = base + "\n\n## Current Task State\n\n" + summary +
		"\n\nUpdate this via update_task_state as your understanding of the task evolves."
}

// truncateToolResult caps one tool result to the model-visible window.
// It delegates to the session layer so the run loop and session replay
// share one implementation (see session.TruncateModelToolResult).
func truncateToolResult(content string) string {
	return session.TruncateModelToolResult(content)
}

// steeringMarkerRe matches attribution markers in message content.
var steeringMarkerRe = regexp.MustCompile(`(?i)<!--\s*forcefield:steering:id=([^\s>]+)\s*-->`)

// extractSteeringIDs parses all unique steering directive IDs present in the given messages.
func extractSteeringIDs(messages []providers.Message) map[string]struct{} {
	ids := make(map[string]struct{})
	for _, m := range messages {
		matches := steeringMarkerRe.FindAllStringSubmatch(m.Content, -1)
		for _, match := range matches {
			if len(match) > 1 {
				id := strings.TrimSpace(match[1])
				if id != "" {
					ids[id] = struct{}{}
				}
			}
		}
	}
	return ids
}

// ExtractSteeringIDs is the exported version of extractSteeringIDs for test packages and tools.
func ExtractSteeringIDs(messages []providers.Message) map[string]struct{} {
	return extractSteeringIDs(messages)
}

// formatSteeringDirectives generates the attributed markdown section for operator steering.
func formatSteeringDirectives(directives []task.SteeringRecord) string {
	if len(directives) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("\n\n## Operator Steering Directives\n")
	for _, d := range directives {
		sb.WriteString(fmt.Sprintf("\n<!-- forcefield:steering:id=%s -->\n%s\n", d.ID, d.Directive))
	}
	return sb.String()
}

// injectSteeringDirectives incorporates steering directives into the model context,
// appending to the system message if present or appending a user message as fallback.
func injectSteeringDirectives(messages []providers.Message, directives []task.SteeringRecord) []providers.Message {
	if len(directives) == 0 {
		return messages
	}
	formatted := formatSteeringDirectives(directives)
	if len(messages) > 0 && messages[0].Role == providers.SystemRole {
		messages[0].Content += formatted
		return messages
	}
	return append(messages, providers.Message{
		Role:    providers.UserRole,
		Content: strings.TrimSpace(formatted),
	})
}

// goalFrom returns the first user message for task-state display.
func goalFrom(messages []providers.Message) string {
	for _, m := range messages {
		if m.Role == providers.UserRole && m.Content != "" {
			return m.Content
		}
	}
	return ""
}
