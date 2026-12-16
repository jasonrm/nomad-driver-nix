# State Machine Audit TODO (`nomad-driver-nix`)

Tracked findings from `state-machine-audit` (ranked by persistence impact).

## `nix`-Owned Findings (Priority Batch)

> Parallelization note: **#1** and **#4** both modify `nixBuildProfile` in `nix/nix.go` (combine into one track); **#2** (`nix/tmpfs*.go`, `nix/start.go`, `Driver` init in `nix/driver.go`) and **#7** (`nix/fingerprint.go`) are disjoint and safe to run in parallel.

- [ ] **#1 (`nix`) — Permanent deadlock in `nixBuildProfile` on >1 MiB stderr line**
  - Files: `nix/nix.go` (`nixBuildProfile`)
  - Issue: `bufio.Scanner` (1 MiB cap) stops early on `bufio.ErrTooLong` without checking `scanner.Err()` or draining `stderrPipe`, then `cmd.Wait()` deadlocks against `nix` blocked on stderr pipe write.
  - Fix: Replace `bufio.Scanner` with `bufio.Reader` (`ReadLine`/bounded accumulation + discard remainder) so `stderrPipe` always drains to EOF; check read errors.

- [ ] **#2 (`nix`) — Host tmpfs staging mounts & kernel RAM leak on crash or cleanup retry exhaustion**
  - Files: `nix/start.go`, `nix/tmpfs.go`, `nix/tmpfs_linux.go`, `nix/tmpfs_stub.go`, `nix/driver.go`
  - Issue: `/tmp/nomad-nix-tmpfs-*` staging mounts are tracked only in a stack-local `defer` with 3×50ms retry that logs and drops the closure on failure; plugin crash mid-`Launch` or retry exhaustion permanently leaks host mounts and pins container tmpfs RAM until reboot.
  - Fix: Stage under a driver-owned directory with owner-PID/lifecycle marker, sweep stale/unreferenced staging mounts on driver startup, and hand failed `cleanupTmpfs` closures to a bounded background reaper tied to `d.ctx`.

- [ ] **#4 (`nix`) — Uncancellable `nix` subprocesses survive plugin shutdown & race Nomad's `StartTask` retry**
  - Files: `nix/nix.go`, `nix/driver.go`
  - Issue: `nixBuildProfile` and `nixRequisites` use `exec.Command` without `d.ctx` or process-group teardown; on `ErrPluginShutdown`, Nomad immediately respawns the plugin and retries `StartTask` on the same `taskDir` while the old `nix` process still mutates `current-profile*`.
  - Fix: Use `exec.CommandContext(d.ctx, ...)` with process-group isolation (`Setpgid`, plus `Pdeathsig` on Linux), terminate the process group on cancellation/exit, build into a per-attempt profile path, and atomically swap symlinks after build completion.

- [ ] **#7 (`nix`) — `buildFingerprint` unconditionally overwrites `fingerprintLinux` failure state**
  - Files: `nix/fingerprint.go`
  - Issue: On non-root Linux, `fingerprintLinux` calls `d.setFingerprintFailure()` and returns, then `buildFingerprint` immediately calls `d.setFingerprintSuccess()`, leaving `d.fingerprintSuccess` stuck `true`.
  - Fix: Only call `d.setFingerprintSuccess()` when `fp.Health == drivers.HealthStateHealthy` (or have `fingerprintLinux` return success bool).

## Remaining Findings (`upstream-synced` / Mixed)

- [ ] **#3 (`nix` + `upstream-synced`) — Check-then-set TOCTOU & blind overwrite in `taskStore`**
  - Files: `nix/driver.go`, `nix/driver_upstream.go`, `nix/state.go`, `nix/pull-upstream.sh`
  - Issue: `StartTask` / `RecoverTask` check `d.tasks.Get(id)` before long I/O and later blindly overwrite `d.tasks.Set(id, h)`, permanently orphaning live executors on overlapping calls.
  - Fix: Atomic reservation (`starting`/`recovering` -> `running`, or `SetIfAbsent`) in `taskStore` with `defer` cleanup on failure; maintain override in `nix/pull-upstream.sh`.

- [ ] **#5 (`upstream-synced`) — `DestroyTask` deletes `taskID` and returns `nil` when `exec.Shutdown` fails**
  - Files: `nix/driver_upstream.go`, `nix/pull-upstream.sh`
  - Issue: Failed `handle.exec.Shutdown("", 0)` is only logged before `pluginClient.Kill()`, `d.tasks.Delete(taskID)`, and `return nil`, risking orphaned containers/cgroups with no Nomad retry.
  - Fix: Override `DestroyTask` (and prune in `nix/pull-upstream.sh`) to avoid silently forgetting handles when teardown fails and the executor has not cleanly exited.

- [ ] **#6 (`upstream-synced` + `nix`) — Blocking send & un-timeouted `nix --version` in `handleFingerprint`**
  - Files: `nix/driver_upstream.go`, `nix/fingerprint.go`, `nix/nix.go`, `nix/pull-upstream.sh`
  - Issue: Bare `ch <- d.buildFingerprint()` on unbuffered channel leaks goroutines if `ctx`/`d.ctx` cancels; `nixVersion()` has no timeout.
  - Fix: `select` on `ctx.Done()`/`d.ctx.Done()` for channel send, `defer ticker.Stop()`, and bound `nixVersion()` with a short `context.WithTimeout`.

- [ ] **#8 (`upstream-synced`) — `taskHandle.TaskStatus()` leaks live `*drivers.ExitResult` pointer**
  - Files: `nix/handle.go`, `nix/driver.go`, `nix/pull-upstream.sh`
  - Issue: `TaskStatus()` returns raw `h.exitResult` outside `stateLock` while `h.run()` mutates fields in place (data race on interface `Err`); inconsistent initial `nil` vs `&ExitResult{}` between `finishStartTask` and `RecoverTask`.
  - Fix: Return `h.exitResult.Copy()` under `RLock` and replace `h.exitResult` atomically on exit.

## Defensive Hardening & Skill Refinements

- [ ] **Defensive**: Clone slices in `Config.NixOptionsForNamespace` (`nix/config.go:57-83`) before `append` to prevent cross-namespace backing-array aliasing if `cap > len`.
- [ ] **Skill**: Update `.agents/skills/state-machine-audit/SKILL.md` with `bufio.Scanner` pipe-deadlock pattern and Nomad's `ErrPluginShutdown` -> `StartTask` retry contract on the same `taskDir`.
