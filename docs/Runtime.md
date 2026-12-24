# Runtime

Package: `internal/runtime`

The `runtime` package is the Forcefield harness. It coordinates configuration, agents, providers, tools, skills, and sessions to process a user request and return a response.

## Purpose

The runtime contains no product logic of its own beyond ordering steps. It connects the other packages and runs the agent loop until the model finishes or an error occurs.

## Construction

```go
func New() (*Runtime, error)
```

`New` builds a ready runtime:

1. Load configuration.
2. Resolve the Forcefield home directory.
3. Build the skill store.
4. Build the specialised agent registry (`agent.DefaultRegistry` + `agents:` overrides).
5. Create the agent with the active definition's prompt and skill catalog.
6. Create the model provider.
7. Create the full tool manager with built-in tools, then filter it to the active agent's tool set.
8. Register the `load_skill`, `update_task_state`, and `add_project_memory` tools (subject to the same filter).

## Public Methods

| Method              | Description                                                      |
| ------------------- | ---------------------------------------------------------------- |
| `CurrentModel`      | Returns the active model name.                                   |
| `CurrentProvider`   | Returns the active provider name.                                |
| `CurrentAgent`      | Returns the active specialised agent name.                       |
| `SetModel`          | Switches the model for the next request.                         |
| `SetProvider`       | Switches the provider for the next request.                      |
| `SetAgent`          | Switches the specialised agent (prompt + tool filter + hints).   |
| `AgentSummaries` / `ListAgents` | Lists every known agent with tools and hints.        |
| `ProviderSummaries` | Describes every selectable provider with capabilities and availability. |
| `StreamChat`        | Runs the agent loop and emits structured events as they happen.  |
| `StreamChatWithMode` | Same, under one `RunMode`: `ModeChat` (normal) or `ModePlan` (read-only tool subset + planning prompt overlay). |
| `UsageInfo`         | Estimates one history's token cost against the active budget (for `/usage`, `/context`). |
| `GitInspect`        | Runs a read-only git inspection through the full tool manager (for `/diff`, `/git`). |
| `JobSnapshots`      | Lists background shell job snapshots without affecting them (for `/jobs`). |
| `TreeSignature`     | Hashes the workspace status output as a plan-drift signal.      |
| `Stream`            | Compatibility alias for `StreamChat`.                            |
| `Run`               | Runs the agent loop and returns the final response.              |
| `RunContext`        | Same as `Run`, with caller-controlled cancellation.              |

## Specialised Agents

The runtime owns one shared agent loop. Specialised agents are data (`agent.Definition`) held in an instance-scoped `Registry`. `SetAgent` rebuilds the system prompt and swaps in a filtered tool manager (same `Tool` instances, subset registered) plus the scheduler reference. Provider/model hints declared by a definition are applied through the existing `SetProvider`/`SetModel` path; on any hint failure the previous agent, tools, provider, and model remain unchanged. See [Agents](Agents.md).

## Provider Selection

The runtime never constructs providers directly and never branches on which provider is active. Configuration resolves to a `Spec`; the providers factory registry builds the matching adapter; the loop runs against `providers.ModelProvider`. Switching provider or model takes effect on the next request without a restart, and streaming, tool calling, sessions, and cancellation behave identically across transports.

If the active provider requires an API key that is missing, startup still succeeds; the model turn fails with an error naming the variable to set.

## Events

`StreamChat` emits `Event` values on a channel.

| Event type        | Meaning                                              |
| ----------------- | ---------------------------------------------------- |
| `EventThinking`   | The model is thinking or a turn has started.         |
| `EventText`       | Incremental assistant text.                          |
| `EventToolStart`  | A tool call is about to run.                         |
| `EventToolProgress` | Live output chunk from a running tool.             |
| `EventToolFinish` | A tool call finished with a result or error.         |
| `EventToolFailed` | A tool call failed.                                  |
| `EventToolCancelled` | A tool call was cancelled.                        |
| `EventToolDenied` | A tool call was denied by permissions.               |
| `EventDone`       | The run completed with a final response.             |
| `EventCancelled`  | The run was cancelled by the caller (terminal, not an error). |
| `EventError`      | The run stopped because of an error.                 |
| `EventBlocked`    | The runtime stopped the run itself (a limit was hit). |

`EventToolCall` and `EventToolResult` are backwards-compatible aliases
for `EventToolStart` and `EventToolFinish`.

## Agent Loop

The runtime uses one loop for both streaming and non-streaming callers.

```text
build messages (system + history)
        │
        ▼
 stream one model turn
        │
        ├── text / thinking events
        │
        ├── no tool calls ──► EventDone
        │
        └── tool calls
                │
                ▼
        for each tool call
                │
                ├── EventToolStart
                ├── execute tool
                ├── EventToolFinish
                └── append tool result message
                │
                ▼
        start next model turn
```

Detailed steps:

1. Build the message list with the agent system prompt and conversation history.
2. Emit thinking, then stream one provider turn.
3. Collect text and tool calls from provider stream events.
4. If there are no tool calls, emit `EventDone` and stop.
5. If there are tool calls, append the assistant message.
6. Execute each tool through the tool manager.
7. Append each tool result as a tool message.
8. Repeat from step 2.

## Context Management

History is windowed to a per-turn context budget before every model
request, so long runs can never grow until the provider rejects them:

- The runtime estimates tokens at ~4 runes per token (deterministic,
  local — never billed or reported as usage).
- The model's window resolves from `agent.context_window`, then the
  provider capability table (`internal/providers/context_limits.go`),
  then falls back to message-count windowing for unknown models. No
  single model's window is hard-coded into the loop.
- Space for the next response is reserved (`agent.context_reserve`,
  defaulting to the model's approximate output limit).
- Selection always preserves the system prompt, the first user message
  (task goal), the most recent turns, and tool call/result pairing —
  an assistant `tool_calls` message is never split from its results.
- With `agent.context_summary: true`, evicted middle turns are replaced
  by a compact deterministic digest (turn excerpts + tools used);
  otherwise they are dropped, most-recent-first.
- A `finish_reason=length` turn emits `EventBlocked` (not `EventDone`)
  with guidance to narrow tool output or use a larger-window model.

## Skill Loading

The runtime registers a special tool named `load_skill` for the **global** skill store (`~/.forcefield/skills/`).

- At startup the runtime scans the global skills directory once (file skills `*.md` and directory skills `*/SKILL.md`) into an in-memory store. Supporting files are ignored and never scanned as skills.
- Each agent's system prompt includes only its assigned compact catalog (`id`, `name`, `description`), not full bodies.
- When the model needs full skill instructions, it calls `load_skill` with a skill ID.
- The tool reads the body from the in-memory store and returns it — only for IDs in the active agent's set. No disk scan happens during tool execution.
- The user inspects the same global catalog via `/skills list` and `/skills show <id>`; those commands never inject content into the model — they only print to the transcript.
- Skills are untrusted Markdown: tool permissions and the `sandbox` executor in `config.yaml` remain authoritative regardless of skill content.

## Entry Points

| Entry point              | Use                                              |
| ------------------------ | ------------------------------------------------ |
| `ff` or `ff chat`        | Interactive TUI, which streams runtime events.   |
| `ff run [task]`          | One-shot prompt through `runtime.Run`.           |
| `runtime.Run(messages)`  | Convenience helper that creates a runtime and runs once. |

## Local Execution Trace

When enabled, the runtime records a structured, append-oriented JSONL
trace per run under `.forcefield/traces/<runID>.jsonl`
(`internal/trace`). Each line carries a sequence number, timestamp,
turn, call ID, status, durations, and errors across: run start, model
turns (request size, stop reason, token usage), tool calls (scrubbed
arguments), tool outcomes, and the terminal event.

```yaml
tracing:
  enabled: false   # traces never leave the machine; enable to diagnose runs
  dir: ""          # "" = .forcefield/traces
```

Traces are disabled by default. All free text is capped and passed
through the centralized redaction before writing; per-run files are
byte-capped. Crash-abandoned files stay on disk for post-mortem use.
Text/thinking deltas are not recorded — turn boundaries plus tool
start/outcome pairs carry the signal.

Trace directory retention is deterministic and automatic: at most 64
trace files are kept per directory (worst case 64 × 4 MiB), oldest
first, enforced once per run start — never on the event hot path.
Files the tracer has open and files written within the last hour are
never deleted, so an active or sibling run cannot lose its trace; every
retention failure is skipped silently. Retention only unlinks closed
old files, so a crash can only leave fewer complete files behind.

## Scheduling, permissions, and idempotency

Each tool batch runs through one scheduler pass:

- The workspace boundary pre-flight (`BoundaryChecker`) runs first.
  Outside-workspace calls are denied without prompting; no one-shot
  approval or session `Always allow` can authorize them. `Execute`
  re-checks before touching the filesystem.
- Session `Always deny` stays per-tool-name (fail-closed).
  Session `Always allow` is operation-scoped: shell commands scope by
  normalized command text, cwd, and environment hash; other tools keep
  per-tool-name scope.
- Sensitive paths (`IsSensitivePath`) always force `Ask`, even under
  `Allow` or `Always allow`. Both raw and canonical paths are matched.
- Without an interactive asker (headless automation), `Ask` fails
  closed. Concurrent asks are serialized so the single TUI modal is
  never overwritten; cancellation during a prompt reports
  `EventToolCancelled`.
- Duplicate tool-call IDs reuse the recorded result and never append a
  second pair; batches execute with idempotency so replays converge.

## Loop detection

A per-run detector stops the agent when consecutive identical tool
batches repeat without progress (default: 3 in a row). Tool IDs are
excluded (providers mint fresh IDs per turn); requests normalize JSON
key order plus shell whitespace/CRLF, results ignore timing/attempts
and whitespace-only differences, and independent calls sort so order
alone can neither evade nor trigger the guard. Any differing tool,
argument, or result resets the count. It never changes scheduling or
execution; it only stops asking the model for another turn.

## Workspace resolution

The workspace root resolves once at startup from one place
(`ResolveWorkspace`): explicit `workspace.root` (absolute or
startup-relative, must exist), else Git top-level, else cwd. Shell and
filesystem tools share the same boundary pipeline (see
[Sandbox](Sandbox.md)).

## Model catalog and robustness

- `ModelCatalog` ordering is active model, configured defaults,
  cached discovery (sorted), then fallbacks, de-duplicated. Discovery
  fetches are single-flight, bounded, and never fatal; see
  [Providers](Providers.md).
- Multi-protocol routers fall back to an unconfigured router entry
  rather than failing construction; unknown models fail fast at use.
- Orchestration panics surface as run errors with bounded cleanup
  waits; a turn streaming past 8 MiB without terminating fails as a
  non-retryable runaway-stream error.

## Orchestration (multi-agent delegation)

Delegation is a per-run capability, implemented as an ordinary tool:

- With `orchestration.enabled`, one `Orchestrator` is owned by the
  Runtime and one orchestration scope is attached to each top-level run
  context at `StreamChatWithMode` entry. The scope carries the parent
  run's fixed snapshot (provider, limits, budget) and the run's shared
  spawn budget; delegate calls find it through the context — outside a
  run, delegate fails closed with "delegation is only available inside
  an agent run".
- Each child run is an ordinary bounded run loop (`Runtime.run`) on the
  orchestrator's child snapshot: fresh scheduler (MaxConcurrency 2),
  empty session approvals, definition-scoped tools/skills, chat mode, a
  user-role task message, and its own trace run id.
- The delegate tool call joins its child unconditionally (even under
  cancellation) and emits at most one throttled lifecycle line per child
  turn (≤ 32), with a scrubbed, size-capped final report in the result.
- Caps (depth, concurrency semaphore, cumulative per-run spawns, task
  size) are enforced in `ExecuteStream` before any child spawns; see
  [Agents](Agents.md#delegation-orchestration) for the bound table and
  child isolation rules.
- Duplicate tool call IDs replay recorded results like any other tool
  (which never re-runs a child). Interactive child asks share one ask
  serializer with the parent scheduler so the single approval surface is
  never overwritten.

## Design Notes

- The runtime owns the multi-turn tool loop. Providers stream only one turn.
- Programmatic model/provider switches (`SetModel`/`SetProvider`) take effect on the next request and are in-memory only until `SaveConfig` is called. The TUI `/model` and `/provider` commands persist via `SaveConfig`, so interactive picks survive restarts. Length-truncated (`finish_reason=length`) and incomplete turns (stream closed without a terminal marker) block or error instead of reporting success; truncated tool calls are never executed. A turn streaming past 8 MiB without terminating fails as a non-retryable runaway-stream error instead of growing without bound. See `docs/Config.md`.
- Cancellation through context stops emission and ends the run cleanly when possible.

## Dual-SIGINT Signal Coordination & Interruption Lifecycle

Forcefield implements a deterministic, cross-platform signal coordinator (`internal/signals`) to govern operator interruption (`SIGINT`, `SIGTERM`, Windows Console Events `CTRL_C_EVENT`, `CTRL_BREAK_EVENT`, `CTRL_CLOSE_EVENT`):

- **First Interrupt (Graceful Pause)**:
  - Transitions state to `StatePausing`.
  - Cancels execution context with `task.ErrPauseRequested`.
  - Runs a 5-second cooperative grace window (`DefaultGracePeriod`).
  - Active tool processes are requested to terminate cooperatively.
  - Active model streams and tool batches stop at the active turn/tool boundary.
  - The runtime settles the active task run as `RunInterrupted` with exit code `ExitPaused` (7).
  - Preserves Tier 1 data store consistency and releases Tier 2 execution lease (`.run.lock`), leaving the task cleanly resumable.
- **Debounce Window**:
  - A 250ms debounce window suppresses duplicate signal events caused by simultaneous OS console delivery and keystroke echoing.
- **Second Interrupt & Grace Timeout (Emergency Escalation)**:
  - If a second interrupt arrives after the debounce window, or if the 5-second grace window expires:
  - Transitions immediately to `StateAborting`.
  - Escalates to emergency teardown: forceful termination of child processes (`process.DefaultSupervisor().KillAll()`).
  - Releases lock descriptors, flushes minimal diagnostic error to stderr, and exits with `ExitTerminal` (2).
- **Process Supervision**:
  - `internal/process.Supervisor` centrally tracks active child processes spawned by shell tools, background jobs, and MCP servers.
  - Ensures clean teardown and prevents orphaned subprocesses on both Unix and Windows.
