# CLI

Package: `cmd`

The CLI is the user entry point for Forcefield. The binary name is `ff`.

## Purpose

The CLI starts interactive chat, resumes a session, or runs a one-shot prompt. It uses the Cobra command framework.

## Commands

### `ff`

Starts the interactive terminal interface with a new session.

```bash
ff
```

### `ff --resume <session-id>`

Starts the interactive terminal interface with an existing session.

```bash
ff --resume a1b2c3d4-e5f6-7890-abcd-ef1234567890
```

### `ff chat`

Starts the same interactive chat as bare `ff`.

```bash
ff chat
```

### `ff --agent <name>` / `ff chat --agent <name>`

Selects a specialised agent (`coding, cyber, legal, docs, research, devops, general`).

```bash
ff --agent coding
ff chat --agent cyber
ff --resume <id> --agent legal
```

Precedence: `CLI --agent` > resumed session agent > configured default > `general`. When the flag overrides a resumed session's stored agent, the session is updated to the flagged agent.

### `ff run [task]`

Runs one prompt through the runtime and prints the final response.

```bash
ff run explain this repository
ff run --agent legal "summarise this clause"
```

The command joins all task arguments into one prompt string.

### `ff doctor`

Checks the local pieces Forcefield depends on and reports problems with actionable messages:

- config.yaml exists, parses, and validates
- the configured provider is reachable and the configured model exists (Ollama), is loaded (LM Studio, llama.cpp), or the API key works (NVIDIA)
- session storage is readable; unreadable session files are named
- skills load from `~/.forcefield/skills`
- project memory parses
- the Bash execution backend (WSL on Windows) is usable
- the configured sandbox mode is actually deliverable; WSL mode that cannot run fails doctor with exit code 1
- MCP server configuration is valid, with last-known status from `.forcefield/mcp-status.json` (doctor never starts servers, so this does not prove reachability; see [MCP](MCP.md))

Doctor never prints secret values such as API keys. It exits non-zero when a `[FAIL]` item is found.

```bash
ff doctor
```

### `ff bench`

Runs the automated coding-agent benchmark suite against Forcefield's coding agent in isolated workspaces.

```bash
ff bench
ff bench run --category debugging
ff bench run --task MOD-001
ff bench run --keep-workspaces
ff bench list
ff bench report [run-id]
```

See [Benchmarks](Benchmarks.md) for full task definitions, scoring, and report specifications.

### `ff swarm`

Manages and executes multi-agent swarm projects under the Babbage task controller. Swarm decomposes large engineering objectives into multi-agent DAGs, schedules independent steps concurrently with collision-prevention locking, and persists project coordination state in `<project-id>.swarm.json`.

```bash
# Decompose and create a new multi-agent swarm project
ff swarm create "Build an authenticated Go HTTP server" --concurrency 4 --agent coding --heartbeat-timeout 30s --heartbeat-interval 2s

# Execute the swarm orchestrator loop (with optional heartbeat overrides)
ff swarm run <project-id> --heartbeat-timeout 30s --heartbeat-interval 2s

# Resume a paused or yielding swarm project
ff swarm resume <project-id> --heartbeat-timeout 30s --heartbeat-interval 2s

# Inspect project DAG status, worker assignments, and integration checks
ff swarm status <project-id>

# List all swarm projects in the local store
ff swarm status

# Inspect active workers and heartbeat health
ff swarm workers <project-id>

# Inspect and safely repair inconsistent or corrupted swarm persistence state
ff swarm repair <project-id> --dry-run   # Inspection only (no modifications)
ff swarm repair <project-id>             # Apply safe remediations

# Gracefully pause a running swarm project
ff swarm pause <project-id> "operator pause"

# Permanently cancel a swarm project
ff swarm cancel <project-id> "abandoned"

# Inspect integration verification history or run on-demand test suite
ff swarm integration <project-id>
ff swarm integration <project-id> --run
```

### `ff task create <objective>`

Initializes and persists a new Babbage persistent task in `.forcefield/tasks/<task-id>.json` without starting an execution run.

```bash
ff task create "Build a small Go HTTP server"
ff task create Build a small Go HTTP server --title "Go HTTP Server" --intent implementation
ff task create "Refactor Auth" --id auth-v2 --max-turns 15 --max-runs 5 --max-iterations 50
```

Flags:
- `--title <string>`: Short descriptive title. Defaults to `<objective>`.
- `--id <string>`: Custom deterministic task identifier. Defaults to UUID v4. Must satisfy filesystem task ID validation (no slashes, colons, or traversal).
- `--intent <string>`: Initial plan step intent (`implementation`, `research`, `debugging`, `verification`). Defaults to `implementation`.
- `--target <path>`: Declared target file path (repeatable). Optional. When omitted on an implementation step, targets are dynamically adopted from the agent's first legitimate workspace file modification (bootstrap mode).
- `--max-turns <int>`: Cap on model-turn iterations per single run attempt. Defaults to `30`.
- `--max-runs <int>`: Cap on total execution runs across task lifetime. Defaults to `10`.
- `--max-iterations <int>`: Cap on cumulative iterations across all runs. Defaults to `0` (unlimited).

Task creation is strictly local, offline, and deterministic. It initializes the task with status `pending`, creates a single ready initial step (`step-1`, status `ready`, intent matching `--intent`), and sets `active_step_id: "step-1"`. If `--target` is omitted for an implementation step, `dynamic_targets: true` is enabled, permitting workspace exploration without premature stall and dynamically adopting declared targets upon the first verified workspace file write. It does not contact any model provider, generate additional DAG steps, or initiate task execution. To execute the task after creation, run `ff task run <task-id>`.

## Run evidence (v1.6)

`ff run` persists every headless run as a session (resumable via `--resume`) and writes a
structured JSONL orchestration event log beside the session JSON under
`.forcefield/sessions/` (`<session-id>.events.jsonl`). The log is append-only and
byte-bounded, and the writer scrubs every field for secrets. The schema is documented in
[Events](Events.md).

Exit codes reflect verification, not completion:

| Code | Meaning |
|---|---|
| 0 | verified completion (a plain answer that used no tools counts as verified) |
| 1 | errors: provider failure, session persistence failure |
| 2 | terminal failure / emergency abort (second interrupt or unrecoverable error) |
| 3 | retryable error |
| 4 | needs human intervention |
| 5 | unverified: the model finished without verification, the run was blocked (runtime-enforced stop), or a verified answer whose event log was unusable |
| 6 | yielded budget: run hit configured turn/iteration/token budget ceiling (`ExitYieldedBudget`); task remains resumable |
| 7 | paused: graceful pause on interrupt (SIGINT/CTRL_C); task remains resumable via `ff task resume` |

### Signal Handling & Interruption (Dual-SIGINT)

`ff run`, `ff task run`, and `ff task resume` integrate the cross-platform signal coordinator:
- **First Ctrl+C**: Triggers a cooperative graceful pause within a 5-second window. The active tool or model turn finishes cleanly, execution state is flushed, Tier 2 `.run.lock` is released, and the command exits with code `7` (`ExitPaused`).
- **Second Ctrl+C** (or 5s timeout expiry): Triggers immediate emergency escalation. All spawned child processes are killed forcefully via `process.DefaultSupervisor().KillAll()`, lock descriptors are closed, and the process exits with code `2` (`ExitTerminal`).

Telemetry can never upgrade an outcome. When the event log cannot be opened, written, or
flushed, `ff run` says so on stderr and a verified completion is demoted to unverified
(exit 5); failed runs keep failing:

```text
ff run: orchestration event log could not be opened (<error>): <path>
ff run: orchestration event log write failed (<error>); session evidence may be incomplete
ff run: result marked unverified: orchestration event log unusable
```

The log carries identity, counters, and durations only — no task text, no arguments, no
response content. Common queries:

```bash
# final exit code of a run
jq -s '.[-1].exit_code' .forcefield/sessions/<session-id>.events.jsonl

# budget exhaustion (aggregate child turns, depth, spawn, task chars)
grep budget_exhausted .forcefield/sessions/<session-id>.events.jsonl

# delegation lifecycle (requested / accepted / rejected) and child lifecycle
grep -E '"(delegation|child)_' .forcefield/sessions/<session-id>.events.jsonl

# tool denials
grep tool_denied .forcefield/sessions/<session-id>.events.jsonl

# per-child turn counts (one number per child progress line)
grep child_progress .forcefield/sessions/<session-id>.events.jsonl | jq '.turns'
```

`ff doctor` does not probe the events path; an unusable events location surfaces as the
stderr lines above during `ff run`, not at startup.

`ff run --resume <session-id>` keeps the recovery contract's exit codes instead: 0
verified, 2 terminal, 3 retryable, 4 needs a human, 5 unverified.

## Request Paths

### Interactive path

```text
ff / ff chat
    │
    ▼
session.New or session.Load
    │
    ▼
tui.Start
    │
    ▼
runtime.StreamChat
```

### One-shot path

```text
ff run [task]
    │
    ▼
runtime.Run
    │
    ▼
print response content
```

## Design Notes

- Bare `ff` opens chat so the common path needs no subcommand.
- `ff run` is useful for scripts and quick checks.
- Session resume is a root flag, not a separate subcommand, in the current prototype.
