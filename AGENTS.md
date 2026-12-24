# AGENTS.md

Forcefield is a lightweight, local-first AI agent harness written in Go (`module forcefield`, Go `1.26.4`). It compiles to a single static binary (`ff`) with zero accounts, zero cloud sync, and zero telemetry.

This file is the authoritative instruction manual for coding agents working in this repository.

## Core Principles

- **Local-first**: No accounts, no cloud synchronization, no telemetry, no outbound network traffic outside configured provider endpoints or explicitly requested web tools.
- **Single binary**: Static Go build (`CGO_ENABLED=0`), minimal external dependencies, fast startup.
- **Fail closed**: Never report false success on interrupted turns, corrupt state, permission failures, or missing sandbox isolation.
- **Deterministic state**: Atomic persistence (temp file, `fsync`, rename) and explicit error states.
- **Idiomatic Go**: Prefer the standard library, small packages, explicit control flow, early returns, and wrapped errors (`fmt.Errorf("...: %w", err)`).

## Architecture

Each package owns one responsibility. The runtime coordinates execution; packages must not couple to unrelated peers.

```text
cmd/ (Cobra CLI: ff, chat, run, doctor, provider, memory, task, swarm, worker, supervise, bench)
 └── internal/tui/ (Bubble Tea presentation only)
 └── internal/runtime/ (multi-turn conversation loop, tool dispatch, delegation, budget enforcement)
      ├── internal/agent/       (specialized agent profiles & capability isolation)
      ├── internal/providers/   (single-turn streaming adapters; Nebius, Ollama, OpenAI, Anthropic, Gemini, Bedrock, Azure, Vertex, Lemonade, etc.)
      ├── internal/session/     (local atomic session persistence & recovery)
      ├── internal/memory/      (project-scoped persistent memory)
      ├── internal/skills/      (on-demand skill catalog; bodies loaded via load_skill only)
      ├── internal/permissions/ (3-state allow/ask/deny gating & user-global approval store)
      ├── internal/sandbox/     (execution backends: native, WSL, opt-in Linux Landlock isolated mode)
      ├── internal/tools/       (builtin, filesystem, git, search, security, shell, web)
      ├── internal/mcp/         (MCP stdio client & server lifecycle)
      ├── internal/command/     (Bubble Tea-independent slash commands via command.Context)
      ├── internal/config/      (YAML config loading, validation, precedence, trust boundaries)
      ├── internal/redact/      (credential detection & masking across logs, output, sessions)
      ├── internal/process/     (cross-platform subprocess lifecycle & termination)
      ├── internal/signals/     (graceful shutdown coordinator & OS signal handling)
      ├── internal/trace/       (local-only execution tracing)
      ├── internal/terminal/    (terminal capability helpers)
      ├── internal/orchevents/  (headless JSONL orchestration event log & reader)
      ├── internal/recovery/    (interrupted-run recovery helpers)
      ├── internal/hardening/   (spawn-site & executor wiring invariants)
      ├── internal/perfmark/    (env-gated startup markers: FF_PERF_MARKERS)
      ├── internal/bench/       (local benchmark harness)
      ├── internal/task/        (Babbage persistent task controller, snapshots, steering, leases)
      ├── internal/worker/      (NDJSON stdio worker subprocess protocol, launcher, pool, broker client)
      └── internal/swarm/       (multi-worker Babbage orchestration, persistence, repair, broker)
```

Read the relevant reference under `docs/` before changing a subsystem (`Index.md`, `GettingStarted.md`, `Runtime.md`, `Providers.md`, `Lemonade.md`, `Tools.md`, `Skills.md`, `Session.md`, `TUI.md`, `Command.md`, `CLI.md`, `Config.md`, `Agent.md`, `Agents.md`, `Sandbox.md`, `MCP.md`, `Recovery.md`, `Events.md`, `OrchestrationTesting.md`, `StartupOptimization.md`, `Audit.md`, `Benchmarks.md`). For Babbage task/swarm/worker internals, consult `BABBAGE_SPECIFICATION.md`.

Note: `docs/Agents.md` documents specialized agent personas (`internal/agent`), not nested agent instructions. This root `AGENTS.md` is the only `AGENTS.md` instruction file.

## Multi-Agent Orchestration & Babbage

Forcefield treats native multi-agent orchestration as a core capability:

- **In-process delegation** (`internal/runtime`): `delegate` hands bounded subtasks to child runs when `orchestration.enabled: true`. Child runs inherit a serialized `TurnBudgeter` so concurrent children cannot collide on reservation or reconciliation state.
- **Babbage persistent tasks & swarms** (`internal/task`, `internal/swarm`, `internal/worker`):
  - **Three-tier locking hierarchy**:
    - Tier 1 (`<task-id>.lock`): Task-state mutation ownership (parent store).
    - Tier 2 (`<task-id>.run.lock`): Execution lease ownership (`*task.ExecutionLease`).
    - Tier 3 (`<task-id>.<step-id>.worker.lock`): Step worker lease ownership (`*task.WorkerLease`).
  - **Commit-before-release**: Persist state transitions before releasing leases.
  - **Lease fencing**: `verifyTaskLease` enforces `ActiveRunID`, open-run state, `WorkerEpoch`, `WorkerID`, `WorkerInstanceID`, and `AssignmentID` under the Tier 1 lock. Never bypass `*WithLease` APIs in broker handlers.
  - **Corruption handling**: `SaveSwarm` and `RepairSwarm` distinguish missing state from corrupt/malformed JSON and fail closed instead of silently overwriting corrupt state.
  - **Subprocess workers**: Parent owns the task store and broker (`internal/swarm/subprocess_broker.go`); workers communicate via strict NDJSON over stdio (`internal/worker`). Worker processes inherit only the explicit `BuildWorkerEnv` allowlist — never unrestricted parent environment secrets.

## Runtime, Provider, Tool, Skill & UI Boundaries

- **Runtime (`internal/runtime`)**: Owns the multi-turn loop, provider execution, tool dispatch, permission enforcement, budget reservation/reconciliation, skill loading, and session updates.
- **Providers (`internal/providers`)**: Translate Forcefield messages, stream **one model turn**, and report tool calls. Never execute tools, manage sessions, load skills, or orchestrate turns. Keep existing provider integrations (including Nebius) intact.
- **Tools (`internal/tools`)**: Deterministic local actions returning structured errors without panicking. Reuse hardened filesystem helpers (`internal/tools/filesystem`) for workspace resolution, no-follow opens, and descriptor checks.
- **Skills (`internal/skills`)**: On-demand only. System prompts receive only the skill catalog; full bodies load solely through `load_skill` scoped to the active agent.
- **Sessions (`internal/session`)**: Local-only and deterministic. Maintain backward compatibility and preserve atomic save + sticky degraded-state cancellation on save failure.
- **TUI (`internal/tui`) & Commands (`internal/command`)**: TUI is presentation only; slash commands stay independent of Bubble Tea and operate through `command.Context`.

## Permissions, Security & Workspace Boundaries

- **Permission precedence**: Boundary denials outrank every allow rule; `ask` fails closed in headless runs. Always evaluate permissions before side effects.
- **Workspace containment**: Use component-aware path checks (never raw `strings.HasPrefix(rel, "..")`) and resolve deepest existing ancestors for dangling symlinks.
- **Sensitive paths**: Protect credential files across Unix and Windows (including extended-length `\\?\` / `//?/` / `UNC/` prefixes) using whole-component matching.
- **Redaction**: Never log raw API keys, auth headers, or credential-bearing env values; pass diagnostics through `internal/redact` or report only env-var names.
- **Subprocess & IPC hygiene**:
  - Do not leak provider credentials into shell or worker child environments.
  - Preserve `internal/hardening` spawn-site allowlist invariants.
  - Reject malformed, oversized, or unauthenticated IPC frames.
  - On Linux, `sandbox.mode: isolated` enforces Landlock + `no_new_privs` and fails closed when unavailable.

## Configuration Rules

- Configuration is user-editable YAML validated by both Go (`internal/config`) and CUE schemas (`cue/`).
- **Precedence & trust**: User-global config (`~/.forcefield/config.yaml`) is authoritative. Untrusted workspace-local `.forcefield/config.yaml` is merged only through `mergeUntrustedWorkspaceConfig`, which **blocks** privileged fields:
  - `permissions`, `mcp.servers`, `sandbox`, `model.endpoint`, `project_dir`
  - New `providers.*` definitions and all credential/network/auth/cloud fields (`base_url`, `api_key_env`, `headers`, `api_path`, `auth_mode`, `auth_header`, `auth_scheme`, `credentials_file`, `allow_metadata_endpoint`, `region`, `profile`, `project`, `location`, `api_version`)
  - `agent.system_prompt`, `agents`, `tools`, `tracing.dir`, `orchestration.*`
  - `web.searxng_base_url`, `web.allowed_domains`, and clearing/shrinking `web.blocked_domains`
- Do not silently rewrite user configuration files. Use `LoadUser()` / `SaveUser()` for user-scoped permission persistence, synchronized via lock.
- Never serialize plaintext API keys in YAML (`yaml:"-"` on key fields; persist only `*_env` variable names).

## Concurrency, Lifecycle & Resource Invariants

- Bound every wait on child processes, pipes, and shutdown paths.
- In `worker.ManagedWorker.Shutdown`, always wait for process exit (`<-m.done`, with grace-timeout kill fallback) **before** closing `m.Client` so synchronous pipes (notably Windows `os.Pipe()`) cannot deadlock `<-readDone`.
- Bound `shell` pipe drains and `mcp` `WaitDelay` so grandchildren holding inherited handles cannot hang cleanup.
- Cap stderr/output ring buffers strictly without unbounded slice growth.
- Drain in-flight broker RPCs before closing waiters during shutdown.
- Avoid holding locks across blocking I/O or process spawns.
- Prefer deterministic synchronization (channels, barriers, manual deadline contexts) over arbitrary sleeps in tests.

## Coding Standards & Error Handling

- Never panic for expected failures.
- Wrap errors with actionable context (`fmt.Errorf("loading provider: %w", err)`).
- Avoid unnecessary interfaces, abstractions, global state, and reflection.
- Do not modify public interfaces or add external dependencies without demonstrated technical necessity; explain the reason before changing `go.mod` or `go.sum`.
- Keep changes incremental and scoped to the task. Avoid unrelated refactors.

## Validation, Build & Testing Commands

Before finishing code changes, run the relevant checks (and full suites for cross-cutting changes):

```bash
# Formatting (main.go has a pre-existing license-comment exception in CI)
gofmt -l .

# Build & static checks
go build ./...
go vet ./...

# Tests & race detection
go test ./...
go test -race ./...

# Fuzz smoke (orchevents reader)
go test ./internal/orchevents -run '^$' -fuzz '^FuzzReadEvents$' -fuzztime=30s

# Coverage gate (cmd >= 30%)
make coverage-gate

# CUE schema validation (when cue/ or config schema changes)
make cue-check

# Versioned build
make build VERSION=vX.Y.Z
```

Version is injected via `-ldflags "-X forcefield/cmd.Version=... -X main.Version=... -X forcefield/internal/tui.Version=..."` (see `Makefile` and `.github/workflows/release.yml`).

### Platform Notes

- **Windows**: Anonymous `os.Pipe()` reads are synchronous; close/kill order matters. Handle extended-length paths (`\\?\`), junctions (`\??\`), and case-insensitive path comparisons gated on `runtime.GOOS == "windows"`. Reuse a single `windows.NewCallback` slot for console ctrl handlers. If host MinGW/GCC fails to link `-race`, run `-race` in WSL Linux.
- **Linux**: `Pdeathsig` binds to the spawning OS thread; Landlock tests run under `sandbox-probe` with `FF_REQUIRE_BOUNDARY=landlock`.
- **macOS**: Verify symlink canonicalization (e.g., `/var` -> `/private/var`) and case sensitivity where applicable.

## Git Workflow & Preservation Rules

- **Never** inspect, read, print, diff, stage, modify, rename, or delete `.env`, `.env.*`, or `.env.example`.
- **Never** modify `internal/music/` or `~/.forcefield/config.yaml`.
- **Never** modify `go.mod` or `go.sum` without demonstrated technical necessity and prior disclosure.
- **Never** restore `temp_capabilities_roadmap.md` (intentionally deleted).
- **Never** use destructive Git commands (`git reset`, `git clean`, `git checkout`, `git stash`) or force-push.
- Stage files explicitly (`git add -- <paths>`); never use `git add .`.
- Preserve unrelated user-owned modifications and untracked files.
- Do not create tags, merge PRs, or publish releases unless explicitly instructed.

## Documentation & Repository Hygiene

- Do not create ad-hoc report files, campaign summaries, temporary markdown notes, or progress logs in the repository.
- Update existing docs in `docs/` only when behavior or interfaces change.
- Never commit compiled binaries, test executables, or temporary benchmark outputs.
