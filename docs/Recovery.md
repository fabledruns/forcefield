# Recovery

Packages: `internal/recovery`, `internal/process`, `internal/session` (Turn envelope)

Forcefield treats the session file as the only persistent run state.
The runtime loop is stateless across processes; both the interactive TUI
and headless resume (`ff run --resume`) persist the same event stream
through one shared driver, so crash semantics are identical.

## Run-recovery contract

1. Assistant batch + pending tool calls persist **before** tools run.
2. Tool results + pending-call resolution persist together.
3. Turn close (`EndTurn`) persists on every terminal event.
4. Adoption heals stranded turns via the existing session recovery.
5. Replay reads `ProviderMessages` from the persisted session.
6. Recorded calls are never re-executed.

Crash honesty is load-bearing: if the process dies after a tool side
effect but before its result persists, recovery marks the call
`interrupted` and synthesizes a cancelled result. It never claims to
know whether the side effect happened and offers no exactly-once
guarantee.

There is no supervisor in the recovery package: exit codes tell a
future supervisor what happened, and `Budget` bounds how often it may
retry.

## Exit codes

| Code | Name | Meaning |
| ---- | ---- | ------- |
| 0 | `ExitOK` | Ran to `EventDone` with verification established (`StatusVerified`, which includes plain chat with no tool calls). For persistent tasks, also returned when a DAG step progresses successfully and yields the run (`RunYieldedBudget`) because subsequent unblocked DAG steps remain. |
| 2 | `ExitTerminal` | Runtime-enforced stop (`EventBlocked`) or non-transient failure. Needs a human fix. |
| 3 | `ExitRetryable` | Transient interruption (rate limit, 5xx, timeout, connection). Safe for supervised restart. |
| 4 | `ExitNeedsHuman` | Cancelled or stalled on denials. Never auto-restarted. |
| 5 | `ExitUnverified` | Ran to `EventDone` without verification (`StatusPartial`, `StatusBlocked`, or `StatusFailed` on a finished turn). Output may be printed, but the process reports failure. Needs human review. Never auto-restarted. |
| 6 | `ExitYieldedBudget` | Bounded run yielded cleanly on turn, iteration, or token budget exhaustion (`RunYieldedBudget`). In supervised mode, continues immediately to the next bounded run without exponential backoff or consuming restart budget. Distinct from normal DAG-step progression yielding with `ExitOK` (0). |
| 7 | `ExitPaused` | Graceful pause requested by an operator (`/pause` command or SIGINT pause trap). Settles the active run as `RunInterrupted`. Releases execution leases cleanly; supervisor halts immediately and never auto-restarts. |
| 1 | Supervisor failure | Spawn/wait failure or unknown child code. Never a run outcome. |

### Yielding, Budget Exhaustion, and Operator Pause

The recovery contract enforces a strict distinction between three operational conditions:

1. **Successful DAG-step progression (`ExitOK = 0` / `RunYieldedBudget`):** When a run successfully completes the verification contract of an active DAG step and advances the plan, but subsequent unblocked steps remain, the run concludes cleanly with outcome `RunYieldedBudget` and exit code `ExitOK (0)`. The operating system and supervisor observe success while recognizing that execution has yielded until the next run.
2. **Turn, iteration, or token budget exhaustion (`ExitYieldedBudget = 6` / `RunYieldedBudget`):** When a run exhausts its per-run turn, iteration, or token ceilings before the active step completes, it yields with outcome `RunYieldedBudget` and exit code `ExitYieldedBudget (6)`. In supervised mode, this triggers an immediate continuation attempt without consuming the restart budget or applying exponential backoff.
3. **Operator-requested pause (`ExitPaused = 7` / `RunInterrupted`):** When an operator issues the `/pause` command or sends a SIGINT signal, execution is cancelled with `task.ErrPauseRequested`. The active run settles as `RunInterrupted` with exit code `ExitPaused (7)`, flushes the session checkpoint, and releases Tier 2 execution leases (`.run.lock`). It must never be described or recorded as `ExitOK (0)`, and supervisors must halt immediately without restarting.

Classification reuses `providers.IsTransient`; there is no second
retryability system. Done wins over earlier denials; denied-only
blocked/error runs report `ExitNeedsHuman`; unknown outcomes fail
closed to `ExitTerminal`. Quota/billing, auth, invalid requests, and
protocol errors are never transient. A finished-but-unverified run
reports `ExitUnverified`, never `ExitOK`: supervisors and pipelines
must treat output as unreviewed, not as success.

## Supervision

`Supervise` runs child attempts until one parks. Only `ExitRetryable`
restarts with exponential backoff while the restart budget allows;
`ExitYieldedBudget` (6) continues immediately to the next bounded run
without backoff and without consuming restart budget; verified success
(`ExitOK` 0), terminal failure (`ExitTerminal` 2), unverified completion
(`ExitUnverified` 5), cancellation/denial (`ExitNeedsHuman` 4), operator
pause (`ExitPaused` 7), spawn/wait failures, and unknown codes all stop
immediately. An exhausted budget stops with the last code.

The supervisor loop stays in-memory and exact. `NoteSupervisorRestart`,
`NoteSupervisorExhausted`, and `ClearSupervisor` mirror its counter
into `Session.SupervisorState` so the budget survives the supervisor
process being killed and restarted:

- Record a committed retry before the backoff wait, so a kill during
  backoff resumes with remaining budget.
- Latch exhaustion; a latched episode refuses further restarts.
- Clear on terminal child outcomes (0/2/4/5/7); terminal failures,
  clean completions, and operator pauses never accumulate retry state.

Helpers are nil-session safe and set values absolutely so replay
converges. They run synchronously between child exit and the next
spawn; a kill in that window leaves either the pre- or post-write
file, both valid. There is no locking: concurrent supervisors must
not share a session, and lifecycle writes never touch `Messages` or
`Turn`.

## Process-tree lifecycle

Package `internal/process` owns teardown for every external command
Forcefield spawns: cancellation or timeout must kill the whole tree,
not just the direct child, and a violent death of Forcefield itself
must still reap the Windows-side tree.

- `Kill` is the synchronous tree kill (taskkill `/T /F` on Windows,
  SIGKILL to the process group on Unix).
- `Track` is the Windows Job Object backstop (`KILL_ON_JOB_CLOSE`,
  released after `Wait`); on Unix it is a no-op because group
  membership is established before `Start` and inherited reliably.
  On Windows the child starts suspended and is resumed only after job
  assignment, so no descendant can predate membership; a child that
  calls `setsid` escapes the Unix group by platform design.
- `Run` isolates (`Configure`), tracks, and on cancellation
  terminates cooperatively first, then kills after a grace period.
- Quitting the TUI reaps shell jobs and MCP servers with a bounded
  wait; dying by OS signal (SIGKILL, SIGHUP on terminal close)
  bypasses teardown entirely — long sessions belong under
  tmux/nohup.

Scope: OS processes spawned directly (shell jobs, supervised
children). Linux-side processes inside the WSL distribution outlive
the `wsl.exe` relay by platform design; see [Sandbox](Sandbox.md).
Short-lived probers with no known descendants intentionally skip
`Track`.
