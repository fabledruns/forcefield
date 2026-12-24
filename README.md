<p align="center">
  <img src="assets/hero.svg" alt="FORCEFIELD — A local-first runtime for AI agents" width="100%">
</p>

<p align="center">
  <a href="https://go.dev/"><img src="https://img.shields.io/badge/go-1.26.4+-0C0D12?style=flat-square&logo=go&logoColor=white" alt="Go Version"></a>
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-Apache--2.0-ED2663?style=flat-square" alt="License"></a>
  <a href="#supported-platforms"><img src="https://img.shields.io/badge/platform-linux%20%7C%20macos%20%7C%20windows-0C0D12?style=flat-square" alt="Supported Platforms"></a>
  <a href="#supported-platforms"><img src="https://img.shields.io/badge/arch-amd64%20%7C%20arm64-0C0D12?style=flat-square" alt="Supported Architectures"></a>
  <a href="#installation"><img src="https://img.shields.io/badge/binary-standalone-0C0D12?style=flat-square" alt="Single Binary"></a>
</p>

<p align="center">
  <a href="https://dodolaunch.com/p/superprime?ref=badge" target="_blank">
    <img
      src="https://dodolaunch.com/badge/superprime?theme=light&type=launched"
      alt="Forcefield on DodoLaunch"
      width="200"
      height="54"
    />
  </a>
  &nbsp;&nbsp;
  <a href="https://peerlist.io/jehoshuam/project/forcefield" target="_blank" rel="noreferrer">
    <img
      src="https://peerlist.io/api/v1/projects/embed/PRJH6A7OMP7DM9JK9CODMPQQKQQAJB?showUpvote=true&theme=light"
      alt="Forcefield on Peerlist"
      height="54"
    />
  </a>
</p>

---

## Overview

Forcefield is a local-first AI agent harness written in Go (`module forcefield`, Go `1.26.4`). It compiles to a single static binary (`ff`) with zero accounts, zero cloud sync, and zero telemetry.

It provides the host runtime around a language model: multi-turn agent loop, tool dispatch, permission gating, on-demand skills, project-scoped memory, atomic session recovery, MCP server integration, native multi-agent orchestration, and Babbage persistent task/swarm execution.

Forcefield works with local inference servers (**AMD Lemonade**, Ollama, LM Studio, llama.cpp) and remote API providers (**Nebius Token Factory**, Anthropic, OpenAI, Google Gemini, Vertex AI, AWS Bedrock, Azure AI, NVIDIA NIM, Groq, Mistral, Together, OpenRouter, and OpenCode). Running models locally is optional.

| Principle | Implementation |
| :--- | :--- |
| **Local-first** | Zero user accounts, zero cloud synchronization, zero telemetry; outbound traffic goes only to configured provider endpoints or explicitly requested web tools. |
| **Single binary** | Static Go build (`CGO_ENABLED=0`) with minimal dependencies and fast startup. |
| **Fail closed** | Interrupted turns, corrupt state, permission denials, headless `ask` decisions, and unavailable sandbox isolation never report false success. |
| **Provider independence** | Providers stream one model turn; `internal/runtime` owns the multi-turn loop, tools, budgets, and sessions. |

---

## Core Capabilities

- **Deterministic Runtime & Sessions**: Multi-turn loop with context guards, credential redaction (`internal/redact`), and atomic JSON persistence (`temp` + `fsync` + `rename`) under `.forcefield/sessions/`. Failed saves latch a sticky degraded state and stop further side-effecting tool calls.
- **Native Multi-Agent Orchestration**: Opt-in bounded in-process delegation (`delegate` when `orchestration.enabled: true`) enforcing depth, concurrency, spawn-count, task-size, and aggregate turn ceilings via a serialized `TurnBudgeter`.
- **Babbage Persistent Tasks & Swarms**: Long-running multi-run task controller (`internal/task`), multi-agent DAG swarm orchestrator (`internal/swarm`), and optional isolated subprocess worker pool (`internal/worker`) using strict NDJSON stdio IPC with a parent-owned broker, explicit `BuildWorkerEnv` allowlist, and three-tier advisory file locking (`<task-id>.lock`, `<task-id>.run.lock`, `<task-id>.<step-id>.worker.lock`).
- **Three-State Permission Model**: `allow` / `ask` / `deny` evaluated before side effects. Boundary denials outrank every allow rule; `ask` fails closed in headless runs. Sensitive credential paths (Unix and Windows extended-length/UNC prefixes) escalate even when a tool is broadly allowed.
- **Hardened Execution Backends**: `native` (default, no filesystem isolation), `wsl` (Windows WSL execution with pinned working directory and sanitized environment), and opt-in Linux `isolated` mode (Landlock + `no_new_privs`, fails closed when unavailable).
- **Specialised Agent Personas**: Built-in profiles (`coding`, `cyber`, `legal`, `docs`, `research`, `devops`, `general`) with isolated tool allowlists and scoped skill catalogs.
- **On-Demand Skills & MCP**: Only the skill catalog enters the system prompt; bodies load solely via `load_skill`. Local stdio MCP servers expose external tools through the same permission gate.
- **Headless Observability & Recovery**: `ff run` writes bounded, redacted `.events.jsonl` logs beside sessions and integrates a cross-platform dual-SIGINT coordinator (first Ctrl+C pauses gracefully with exit code `7`; second escalates with exit code `2`).

---

## Installation

### Linux / macOS

```bash
curl -fsSL https://raw.githubusercontent.com/fabledruns/forcefield/main/scripts/install.sh | sh
```

Detects OS (`linux`, `darwin`) and architecture (`amd64`, `arm64`), verifies `checksums.txt`, and installs `ff` to `~/.local/bin` without `sudo`.

### Windows (PowerShell)

```powershell
irm https://raw.githubusercontent.com/fabledruns/forcefield/main/scripts/install.ps1 | iex
```

Installs `ff.exe` to `$HOME\.local\bin` and ensures it is on your user `PATH` without Administrator privileges.

### Version Pinning

```bash
# Linux / macOS
curl -fsSL https://raw.githubusercontent.com/fabledruns/forcefield/main/scripts/install.sh | sh -s -- --version v1.7.0

# Or via environment variable
FORCEFIELD_VERSION=v1.7.0 sh scripts/install.sh
```

```powershell
# Windows PowerShell
$env:FORCEFIELD_VERSION="v1.7.0"; irm https://raw.githubusercontent.com/fabledruns/forcefield/main/scripts/install.ps1 | iex

# Or from a cloned repository
powershell -ExecutionPolicy Bypass -File scripts/install.ps1 -Version v1.7.0
```

Re-running the installer upgrades in place without touching `~/.forcefield` or session data. To uninstall, run `scripts/uninstall.sh` or `scripts/uninstall.ps1` (pass `-RemovePath` on Windows to remove `~/.local/bin` from user `PATH`).

### Build from Source

Requires Go `1.26.4+`.

```bash
git clone https://github.com/fabledruns/forcefield.git
cd forcefield
make build VERSION=v1.8.0
./bin/ff --version
```

### Supported Platforms

Release binaries are built with `CGO_ENABLED=0` and `go build -trimpath -ldflags "-s -w ..."`:

| OS | Architecture | Artifact |
| :--- | :--- | :--- |
| Linux | `amd64`, `arm64` | `ff-linux-amd64`, `ff-linux-arm64` |
| macOS | `amd64`, `arm64` | `ff-darwin-amd64`, `ff-darwin-arm64` |
| Windows | `amd64`, `arm64` | `ff-windows-amd64.exe`, `ff-windows-arm64.exe` |

---

## CLI Examples

```bash
# Interactive TUI (default) and explicit chat mode
ff
ff chat
ff --resume <session-id>
ff --agent coding

# One-shot headless run (writes redacted JSONL event log)
ff run "inspect this repository and explain failing tests"
ff run --agent legal "summarise this clause"

# Diagnostics & provider management
ff doctor
ff provider list
ff provider test
ff provider add --name custom --type openai-compatible --base-url http://localhost:8000/v1 --model my-model

# Project memory
ff memory list
ff memory add "Always run go test -race in WSL"

# Babbage persistent tasks
ff task create "Refactor auth package" --intent implementation --max-turns 30 --max-runs 10
ff task run <task-id>
ff task status <task-id>
ff task steer <task-id> "preserve public API signatures"
ff task pause <task-id> "waiting for review"
ff task resume <task-id>
ff task cancel <task-id> "superseded"
ff task rearm <task-id>

# Native multi-agent swarm orchestration
ff swarm create "Build an authenticated Go HTTP server" --concurrency 3 --agent coding
ff swarm run <project-id> --subprocess
ff swarm status <project-id>
ff swarm workers <project-id>
ff swarm integration <project-id> --run
ff swarm repair <project-id> --dry-run
ff swarm resume <project-id>

# Benchmarks (local isolated workspaces)
ff bench list
ff bench run --category debugging
ff bench report [run-id]
```

Run `ff <command> --help` for full flag details. Exit codes for `ff run` / `ff task`: `0` verified, `1` error, `2` terminal/emergency abort, `3` retryable, `4` needs human, `5` unverified, `6` yielded budget, `7` paused.

---

## Configuration

User-global configuration lives at `~/.forcefield/config.yaml` and is authoritative. Untrusted workspace-local `.forcefield/config.yaml` files are merged only through `mergeUntrustedWorkspaceConfig`, which blocks privileged fields (`permissions`, `mcp.servers`, `sandbox`, `model.endpoint`, `project_dir`, new or credential/network/auth `providers.*` fields, `agent.system_prompt`, `agents`, `tools`, `tracing.dir`, `orchestration.*`, `web.searxng_base_url`, `web.allowed_domains`, and clearing/shrinking `web.blocked_domains`). Plaintext API keys are never written to YAML (`*_env` variable names only).

```yaml
model:
  provider: ollama
  endpoint: http://localhost:11434
  name: ornith:9b

sandbox:
  mode: native # native | wsl (Windows) | isolated (Linux Landlock)

permissions:
  default: ask
  tools:
    read_file: allow
    shell: ask
    write_file: ask
    edit_file: ask

orchestration:
  enabled: false
  max_depth: 2
  max_concurrent_children: 3
```

Config schemas are validated in both Go (`internal/config`) and CUE (`cue/`). See [Config Reference](docs/Config.md).

---

## Built-In Tools

Tools are deterministic local actions bounded by timeouts, output caps, and permission checks:

- **Filesystem & Editing**: `read_file` (5 MiB cap), `write_file`, `edit_file` (atomic replace), `list_files` (500 entries).
- **Shell & Background Jobs**: `pwd`, `shell` (2 MiB cap, 30s default / 300s max), `shell_job` (max 4 concurrent jobs, bounded pipe drains).
- **Search & Git**: `search_files`, `search_code` (`rg` argv with built-in fallback), `find_files`, read-only `git` (`status`, `diff`, `log` with neutralized hooks/filters).
- **Security & Web**: `secret_scan`, native web search/retrieval (strict `http`/`https` URL scheme allowlist).
- **Runtime & Orchestration**: `load_skill`, `memory`, `delegate` (only when `orchestration.enabled: true`).

---

## Supported Providers

| Provider | Scope | Default Endpoint | Key Env / Auth |
| :--- | :--- | :--- | :--- |
| AMD Lemonade | Local | `http://localhost:13305/api/v1` | None (SlotGuard coordinator) |
| Ollama | Local | `http://localhost:11434` | None |
| llama.cpp | Local | `http://localhost:9931/v1` | None |
| LM Studio | Local | `http://localhost:1234/v1` | None |
| Nebius Token Factory | Cloud | `https://api.tokenfactory.nebius.com/v1` | `NEBIUS_API_KEY` |
| Anthropic | Cloud | `https://api.anthropic.com` | `ANTHROPIC_API_KEY` |
| OpenAI | Cloud | `https://api.openai.com/v1` | `OPENAI_API_KEY` |
| Google Gemini | Cloud | `https://generativelanguage.googleapis.com` | `GEMINI_API_KEY` |
| Google Vertex AI | Cloud | Deployment-scoped | Application Default Credentials |
| Amazon Bedrock | Cloud | AWS Region-scoped | Standard AWS credential chain |
| Azure AI | Cloud | Resource-scoped | `AZURE_OPENAI_API_KEY` |
| xAI | Cloud | `https://api.x.ai/v1` | `XAI_API_KEY` |
| NVIDIA NIM | Cloud | `https://integrate.api.nvidia.com/v1` | `NVIDIA_API_KEY` |
| Groq | Cloud | `https://api.groq.com/openai/v1` | `GROQ_API_KEY` |
| Mistral AI | Cloud | `https://api.mistral.ai/v1` | `MISTRAL_API_KEY` |
| Together AI | Cloud | `https://api.together.xyz/v1` | `TOGETHER_API_KEY` |
| OpenRouter | Cloud | `https://openrouter.ai/api/v1` | `OPENROUTER_API_KEY` |
| OpenCode Zen | Cloud | `https://opencode.ai/zen/v1` | `OPENCODE_API_KEY` |
| OpenCode Go | Cloud | `https://opencode.ai/zen/go/v1` | `OPENCODE_API_KEY` |

See [Providers Reference](docs/Providers.md) and [AMD Lemonade Integration](docs/Lemonade.md).

---

## Documentation

Browse all guides and architecture references in [`docs/`](docs/Index.md):

- **Guides**: [Getting Started](docs/GettingStarted.md) · [CLI](docs/CLI.md) · [Configuration](docs/Config.md) · [Commands](docs/Command.md) · [TUI](docs/TUI.md) · [Events](docs/Events.md) · [Recovery](docs/Recovery.md) · [Audit](docs/Audit.md) · [Benchmarks](docs/Benchmarks.md) · [Orchestration Testing](docs/OrchestrationTesting.md)
- **Architecture**: [Runtime](docs/Runtime.md) · [Providers](docs/Providers.md) · [Lemonade](docs/Lemonade.md) · [Tools](docs/Tools.md) · [Sandbox](docs/Sandbox.md) · [Session](docs/Session.md) · [Skills](docs/Skills.md) · [Agents](docs/Agents.md) · [MCP](docs/MCP.md) · [Startup Optimization](docs/StartupOptimization.md)

---

## Development & Verification

```bash
go build ./...
go vet ./...
go test ./...
go test -race ./...      # run in WSL Linux if host Windows GCC cannot link -race
make coverage-gate       # cmd coverage >= 30% (POSIX shell)
make cue-check           # validate CUE config schemas
```

See [CONTRIBUTING.md](CONTRIBUTING.md), [SECURITY.md](SECURITY.md), and [AGENTS.md](AGENTS.md) for architecture rules and repository conventions.

---

## License

Apache License 2.0 — see [LICENSE](LICENSE).

A project of superprime™. Some parts of the TUI are inspired by Crush by Charm™.
