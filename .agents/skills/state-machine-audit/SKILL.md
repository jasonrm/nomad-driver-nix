---
name: state-machine-audit
description: >-
  Audit nomad-driver-nix (Go / Nomad driver plugin) for leaky state machines,
  unenforced lifecycle invariants, and implicit assumptions that cause persistent
  bugs across Nomad RPCs, task restarts, executor reattachment, Nix builds, or
  OS mounts. Use when asked to hunt for state-machine bugs, lifecycle leaks,
  recovery hazards, or pre-release / PR reliability audits in this repo.
---

# State Machine Audit (`nomad-driver-nix`)

Hunt for leaky state machines and implicit assumptions that produce **persistent bugs**: wedged tasks or executors, permanent driver/Nomad/OS desync, leaked mounts/PIDs/goroutines/symlinks, sticky bad health, or corruption surviving retries, reconnects, or restarts.

Exclude style nits, theoretical issues already prevented by locks/types/Nomad invariants, and transient failures that self-heal cleanly on retry.

## Repo State-Machine Surfaces

Inspect every surface in scope (or all six for a full-repo audit):

1. **Driver, Config & Fingerprint** (`nix/driver.go`, `nix/config.go`, `nix/fingerprint.go`, `nix/driver_upstream.go`)
   - `SetConfig` updates (`d.config`, `d.nomadConfig`, `d.compute`) vs. concurrent `StartTask`/`Fingerprint`, plus slice/map aliasing across `NixOptionsForNamespace`.
   - `fingerprintSuccess` (`*bool` tri-state) transitions across healthy/unhealthy/undetected branches and platform helpers.
   - `d.ctx`, `signalShutdown`, `eventer`, and `handleFingerprint` ticker/channel shutdown.
2. **Task Store & Handle Lifecycle** (`nix/state.go`, `nix/handle.go`, `nix/driver.go`, `nix/driver_upstream.go`)
   - `taskStore` check-then-act gaps across `StartTask`, `RecoverTask`, `StopTask`, `DestroyTask`, and `InspectTask`.
   - `taskHandle` state (`procState`, `exitResult`, `completedAt`) vs. `h.run()` and `WaitTask`/`handleWait` goroutines.
   - `TaskState` persistence (`SetDriverState`/`GetDriverState`, `taskHandleVersion`, `ReattachConfig`) and `DestroyTask` force vs. non-force guards.
3. **Executor Process & Signal/Shutdown Patch** (`nix/start.go`, `nix/driver_upstream.go`, `patches/signal_shutdown.go`, `patches/executor-signal-shutdown.patch`, `package.nix`)
   - `go-plugin` client/server lifecycle vs. orphaned executor survival across Nomad agent restart vs. host shutdown (`SIGTERM`/`SIGINT`).
   - Error-path cleanup between `CreateExecutor`, `Launch`, and `finishStartTask` (`exec.Shutdown` + `pluginClient.Kill()`).
   - Watchdog timer, best-effort logging, and `os.Exit` paths vs. normal `Shutdown` RPCs (note: `package.nix` applies `patches/` to the vendored executor during `nix build`; plain `go test` runs unpatched).
4. **Nix Build & Task-Dir Artifacts** (`nix/nix.go`, `nix/driver.go`)
   - `prepareNixPackages` / `nixBuildProfile` / `nixRequisites` subprocess lifecycle (cancellation on plugin shutdown or abandoned `StartTask`, orphaned `nix` child processes, `bufio.Scanner` error/line-limit handling, `pendingMsgs` flushing).
   - Stale `current-profile*` generation links and `local/nix-profile` symlinks across task restarts/retries; store-closure assumptions.
5. **OS Isolation, Mounts & Sandbox** (`nix/tmpfs.go`, `nix/tmpfs_linux.go`, `nix/start.go`, `nix/dns.go`, `nix/sandbox_darwin.go`)
   - Linux tmpfs staging root (`MS_BIND` + `MS_PRIVATE`), `stagedTmpfsDir` rollback/retry/detach cleanup (`MNT_DETACH`), and host mount/dir leaks if the driver crashes mid-mount or `cleanupWithRetry` exhausts attempts.
   - Mutation of `cfg.Mounts`/`cfg.Env` vs. what gets serialized into `TaskState.TaskConfig`; mount ordering/shadowing (`mergeExecMounts`); macOS `sandbox.sb` lifecycle.
6. **Upstream Sync Boundary** (`nix/driver_upstream.go`, `nix/handle.go`, `nix/state.go`, `nix/pull-upstream.sh`, `patches/`, `package.nix`)
   - Note whether each finding lives in `nix`-owned code, upstream-synced Nomad `exec` code, or `patches/`. Fixes in upstream-synced files must either override in `nix/`, update `nix/pull-upstream.sh`, or live in `patches/` and be wired into `package.nix` (and confirmed to land in the vendored executor) so upstream syncs do not revert them.

## Failure Modes to Stress-Test

For each state machine, trace these concrete faults against actual code:

- **Implicit / split state**: Lifecycle encoded across multiple fields (booleans, nullable pointers, maps, PIDs, host mounts, symlinks) without a single authoritative transition guard; edge-triggered sync where one dropped event causes permanent drift.
- **Non-atomic / partial transitions**: Mutating in-memory state before fallible I/O or RPC, or committing an OS side effect (spawned executor, host mount, symlink) without rollback/cleanup on every downstream error, panic, or cancellation. Keep handle serialization (`SetDriverState`), in-memory publication (`d.tasks.Set`), RPC return, and Nomad's external state persistence distinct—do not assume `RecoverTask` will ever be called for an executor launched before Nomad persists the returned handle.
- **TOCTOU & concurrent/retried Nomad RPCs**: Duplicate or overlapping `StartTask` (especially during slow `nix profile add`), `RecoverTask`, `StopTask`, `DestroyTask`, `WaitTask`, `SignalTask`, `ExecTask`, or `SetConfig`.
- **Stale incarnation & goroutine leaks (ABA)**: A goroutine, timer, `exec.Wait`, or `nix` subprocess from a previous attempt firing late and mutating or holding resources of a newer attempt, or blocking forever on an unbuffered channel when `ctx` cancels.
- **Crash, restart & rehydration blind spots**: `RecoverTask` after plugin crash or Nomad agent restart when the executor is still running, exiting, already dead, or its PID was reused; orphaned host tmpfs mounts or staging dirs left by a prior driver process.
- **Platform skew (`linux` vs. `darwin`)**: Shared-code assumptions that hold on only one OS (`FSIsolationChroot` vs. `FSIsolationNone`, `sandbox=false`, `tmpfs`, `cfg.Env`/`cfg.Mounts` mutation).

## Audit Procedure

Audits are read-only unless the user explicitly asks to apply fixes.

1. Read the files in scope (default: all non-test files in `nix/` and `patches/`, plus `main.go` and `package.nix`) and relevant tests (`nix/*_test.go`, `patches/*_test.go`).
2. Inventory each state machine: authoritative source of truth, legal states/transitions, locks/goroutines, and persistence/OS boundaries.
3. Walk each transition through the failure modes above, verifying every hypothesis directly in the source.
4. Discard anything prevented by existing guards, locks, or Nomad driver-manager contracts. Do not speculate without a code-backed trace.

## Output Format

Rank findings by persistence impact (permanent wedge, leaked host mount/process, permanent desync, sticky bad health first). For each finding:

- **Location**: `path:line`, symbol(s), and ownership layer (`nix`, `upstream-synced`, or `patch`)
- **Assumption**: Exact invariant assumed without enforcement
- **Failure Trace**: Step-by-step sequence (`State A` -> trigger/fault -> `Corrupted State B`)
- **Why It Persists**: Why retries, subsequent RPCs, or restarts fail to self-heal
- **Structural Fix**: Minimal Go/Nomad design change that closes the leak (note `pull-upstream.sh` or `patches/` handling if upstream-synced)

Finish with **Audited & Sound**: list the highest-risk state machines inspected that held up and why, so audit coverage is explicit.

## Refining This Skill

When an audit or production bug uncovers a new class of persistent state leak (or a Nomad/Go/Nix invariant that eliminates a false positive), recommend concrete additions to the surfaces or failure modes above and corresponding regression tests in `nix/` or `patches/`—apply edits to the skill or codebase only when explicitly requested.
