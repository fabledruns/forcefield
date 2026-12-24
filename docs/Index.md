# Documentation for Forcefield

Forcefield is an open source, lightweight, local-first agent harness for running specialized AI agents. It is written in Go. This is the documentation for Forcefield.
You can find the index of the contents in this file.

## Guides

| Name                                        | Description                                                         |
| ------------------------------------------- | ------------------------------------------------------------------- |
| [Getting Started](GettingStarted.md) | Install Forcefield, configure Ollama, and run your first session. |
| [CLI](CLI.md)                        | Command-line entry points: `ff`, `ff chat`, `ff run`, and resume. |
| [Events](Events.md)                  | JSONL run-evidence log for headless runs: schema, correlation, file semantics, exit codes. |
| [Audit](Audit.md)                    | Forensic hardening audit record: scope, confirmed findings and fixes, and intentionally unchanged areas. |
| [Recovery](Recovery.md)              | Run recovery, supervision, and process-tree lifecycle. |
| [Lemonade](Lemonade.md)              | AMD Lemonade local inference integration, `SlotGuard` concurrency coordinator, diagnostics, and benchmark demo. |
| [Benchmarks](Benchmarks.md)        | How to measure Forcefield with the standalone HPOV suite, and where its methodology lives. |
| [Orchestration Testing](OrchestrationTesting.md) | Adversarial test suite for the multi-agent orchestration layer: invariants, discovered defects, mutation evidence, and the current test inventory. |
| [Babbage Specification](../BABBAGE_SPECIFICATION.md) | Persistent task controller architecture: DAG lifecycle, tiered execution leases, failure recovery, and adaptive plan repair. |

## Packages

| Name                      | Package     | Description                                                                                                     |
| ------------------------- | ----------- | --------------------------------------------------------------------------------------------------------------- |
| [Agent](Agent.md)         | `agent`     | Defines the `Agent` type and builds the final system prompt from identity, operating contract, project memory, and skills. |
| [Agents](Agents.md)       | `agent`     | Specialised agents — registry, built-ins, tool isolation, delegation, and selection.                             |
| [Command](Command.md)     | `command`   | Implements slash command parsing and execution for interactive chat.                                            |
| [Config](Config.md)       | `config`    | Loads, validates, and manages Forcefield's global YAML configuration file.                                      |
| [Providers](Providers.md) | `providers` | Defines the model provider interface and its implementations for communicating with LLMs.                       |
| [Runtime](Runtime.md)     | `runtime`   | Coordinates agents, providers, tools, skills, and sessions to execute model interactions.                       |
| [Sandbox](Sandbox.md)     | `sandbox`   | Defines the execution boundary for shell commands: policies and the executors that enforce them.                 |
| [Session](Session.md)     | `session`   | Manages chat sessions, message history, persistence, and provider-specific message conversion.                  |
| [Skills](Skills.md)       | `skills`    | Discovers, indexes, and loads agent skills on demand from the local skill store.                                |
| [Tools](Tools.md)         | `tools`     | Defines the tool framework, including tool registration, execution, and built-in tool implementations.          |
| [MCP](MCP.md)             | `mcp`       | Exposes local MCP servers as ordinary tools: configuration, trust model, lifecycle, and doctor status.          |
| [TUI](TUI.md)             | `tui`       | Provides the interactive terminal interface built with Bubble Tea for chatting with Forcefield.                 |
| [Task](../BABBAGE_SPECIFICATION.md) | `internal/task` | Persistent task controller (Babbage): task persistence, DAG validation, tiered execution leases, and adaptive plan repair. |
| [Swarm](OrchestrationTesting.md) | `internal/swarm` | Native swarm orchestration layer: multi-agent DAG decomposition, 3-tier advisory locking, concurrent execution, heartbeat tracking, and crash recovery. |

## Installation

```bash
# Linux / macOS
curl -fsSL https://raw.githubusercontent.com/fabledruns/forcefield/main/scripts/install.sh | sh
# Windows (PowerShell)
irm https://raw.githubusercontent.com/fabledruns/forcefield/main/scripts/install.ps1 | iex
```

- Installs to `~/.local/bin` (user-local, no `sudo`/admin).
- Verifies `checksums.txt` from GitHub Releases.
- Safe to run again to upgrade in place; never touches `~/.forcefield`.

For pinning, manual download, building from source, and supported platforms, see [Getting Started](GettingStarted.md). Quick examples:

```bash
# Pin to a version
curl -fsSL https://raw.githubusercontent.com/fabledruns/forcefield/main/scripts/install.sh | sh -s -- --version v1.0.0
# Manual: download ff-<os>-<arch> (+ checksums.txt) from Releases, chmod +x, place on PATH
```

```powershell
# PowerShell pin
$env:FORCEFIELD_VERSION="v1.0.0"; irm https://raw.githubusercontent.com/fabledruns/forcefield/main/scripts/install.ps1 | iex
```

## Architecture

Forcefield follows a modular architecture where each package has a single responsibility. The runtime coordinates the other packages to process a user request, execute tools, and return a response.

```text
             User
               │
               ▼
        CLI / Interactive TUI
               │
               ▼
            Runtime
     ┌─────────┼─────────┐
     │         │         │
     ▼         ▼         ▼
   Agent    Session    Config
     │
     ▼
   Provider Registry
     │
     ├── Ollama (local)
     ├── OpenAI-compatible APIs (LM Studio, NIM, Groq, Mistral, Together, OpenRouter, xAI, OpenAI, self-hosted)
     ├── Anthropic Messages API
     └── Google Gemini API
     │
     ▼
  Tool Calls
     │
     ▼
    Tools
     │
     ▼
  Skill Loading
     │
     ▼
  Final Response
```

### Request Flow

1. The user submits a prompt through the CLI or interactive TUI.
2. The runtime loads the configuration and restores the current session.
3. The runtime builds the agent and its initial system prompt.
4. The selected model provider sends the request to the local language model.
5. If the model requests a tool, the runtime executes it and returns the result to the model.
6. If the model requests a skill, the skill is loaded from disk and provided to the model.
7. The model produces its final response.
8. The runtime saves the updated session and returns the response to the user.