# Suspend attached checkouts without exclusive-holder refusal and fix Darwin `lsof` holder detection

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. Maintain this document in accordance with `.agents/PLANS.md`.

## Purpose / Big Picture

When a user runs two Mjolnir sessions against the same user-owned checkout (for example, two bare-SSH sessions on a Mac pointing at `/Users/jonathan/Projects/quicksilver`), or even leaves a terminal shell, editor, or language server open with its working directory inside that checkout, suspending either session fails today. On Linux and macOS, Mjolnir's suspend quiescence step kills the suspending session's own processes and then scans for any remaining process holding an open file or working directory inside the checkout, refusing to suspend if any unrelated process is found. That refusal protects checkouts Mjolnir creates and deletes (managed clones, worktrees, and container workspaces) and protects cross-target `mj move` snapshots, because deleting or moving a checkout under a live writer loses edits. It does not fit suspending an attached user-owned directory that Mjolnir neither owns exclusively nor deletes, and where same-target `mj resume` continues directly in place.

A second, independent defect hides this refusal on macOS. To list processes holding open files in a checkout, the macOS worker runs `/usr/sbin/lsof -nP -Fpc +D <checkout>`. In `lsof`, recursive directory search (`+D`) treats every file in the tree as a search target and exits with status 1 whenever any file in the tree has no open descriptor, even while printing every real holder on stdout with empty stderr. Today `go/internal/worker/worker_stop_suspension_darwin.go` treats exit status 1 with non-empty stdout as a tool failure, discards stdout, and reports empty stderr (`cannot check open files in <checkout>: `). Even on exit 0, it returns raw `-Fpc` tagged lines (`p<pid>`, `c<command>`, `f<fd>`) instead of formatted `<pid> <command>` entries matching Linux, and rejects the entire scan if any command name contains invalid UTF-8 bytes.

After this change, suspending a session bound to an attached user-owned checkout (`core.CheckoutAttached`) stops all of that session's own processes (its worker, harness, borrowed child sessions, descendants, and `MJ_SESSION_ID`-marked processes) without refusing over unrelated processes holding the shared directory. Suspending a managed checkout (`core.CheckoutManagedWorktree` or `core.CheckoutManagedWorkspace`), temporary stops (such as restart), and cross-target `mj move` continue to enforce outside-holder checks, and on macOS that check now reliably detects and names real holders as `<pid> <command>` while still failing closed on genuine `lsof` scan errors.

To observe the change working: start a session against a raw Git directory on localhost or a bare-SSH Mac host while an unrelated sibling process (or a second Mjolnir session) holds files or its working directory open in that directory, and run `mj suspend`. The suspending session stops its own processes, leaves the unrelated process and raw directory untouched, and reaches the `stopped` state; same-target `mj resume` resumes in place. On a managed clone or worktree (and in a real macOS multi-file directory with one open file held by a sibling process), `mj suspend` refuses with the holder's `<pid> <command>` and leaves that unrelated process alive.

## Progress

- [x] (2026-12-15) Reproduced the macOS `lsof +D` exit-status-1 behavior on `gondolin` against `/Users/jonathan/Projects/quicksilver` and mapped suspend wire, protocol, lifecycle, and platform call sites across `go/internal/core`, `go/internal/targets`, `go/internal/worker`, `go/internal/workerbin`, and `go/internal/controller`.
- [x] (2026-12-15) Authored initial ExecPlan at `.agents/plans/attached-checkout-suspend-and-darwin-lsof.md`.
- [x] (2026-12-15) Completed two-oracle adversarial review and revised the plan to use an acceptance-only wire design, add stale-acceptance fail-closed guards, drop unsafe Darwin `processTableLookup` re-filtering, fix build tags and E2E commands, and align test scope with `AGENTS.md`.
- [x] (2026-12-15) Milestone 1: Fix Darwin `checkoutHolders` exit-status handling and `-Fpc` parsing (`worker_stop_suspension_darwin_lsof.go`, `worker_stop_suspension_darwin.go`) with classifier tests and a real Darwin multi-file directory test.
- [x] (2026-12-15) Milestone 2: Add `SkipCheckoutHolders` to `core.SuspendCapture` (`suspend-operation.json` and `launch.json`), return the validated acceptance from `core.ValidateAcceptedScope` / `core.ValidateCaptureAcceptance`, enforce strict quota-Move rejection and worker `checkoutHolders` gating, and bump `RelayProtocolVersion` to `121` (`RelaySkipCheckoutHoldersProtocol`).
- [x] (2026-12-15) Milestone 3: Wire the ownership-based `owningSuspend && attached` policy at the two controller acceptance sites, add stale-acceptance reconciliation/fail-closed guards, gate live worker upgrade on protocol `121`, add targeted tricky-condition and capped-protocol upgrade tests, and extend the `raw` case in `tests/e2e/origin_delta_suspend.py`.
- [x] (2026-12-15) Built for Linux, Darwin and Windows, ran targeted Go suites, the real Darwin `lsof` test, Windows capped-worker suspend and Linux E2E suites.
- [x] (2026-12-15) Addressed review findings about releasing the connection during upgrade preparation and reserving the replacement. Repeated Linux upgrades completed with the new reservation.
- [x] (2026-12-15) Used the durable interrupt consent after handoff and rechecked the exact idle reservation before stopping the live worker. Confirmed that a busy protocol-120 worker defers recovery and remains running. Repeated the raw upgrade case twice with these checks.
- [x] (2026-12-15) Preserved direct child close behavior, documented the accepted macOS orphan limitation, and moved source preparation after acceptance reconciliation. The cross-target test now covers a pending request and a stale acceptance in the same checkout.
- [x] (2026-12-15) Reused final capture rollback for an unsealed refusal from the new Move worker. The cross-target test starts with an unready source, injects a refusal, verifies harness restoration and removal of the acceptance, then retries capture successfully.
- [x] (2026-12-15) After the second design check-in, routed idle-only Suspend through the worker's existing checked stop. Verified that a foreground job with no journal change and a spoiled checkpoint both prevent publication.

- [x] (2026-12-15) Serialized terminal input with idle admission on the relay writer and moved borrower stops after the idle decision. A checked idle stop with borrowers records `idle_suspend` in the durable request, drains the parent, and leaves the full child and holder check to the scoped checkpoint worker. The acceptance still owns the checkout policy. Verified that an external holder blocks managed capture after the borrower drains and that input and reservation exclude each other.

## Surprises & Discoveries

- Observation: On macOS (`gondolin`), `/usr/sbin/lsof -nP -Fpc .` exits 0 with 279 lines, `/usr/sbin/lsof -nP -Fpc .git/HEAD` exits 1 with 0 lines, `/usr/sbin/lsof -nP -Fpc . .git/HEAD` exits 1 with 279 lines and empty stderr, and `/usr/sbin/lsof -nP -Fpc +D "$PWD"` exits 1 with 283 lines and empty stderr.
  Evidence: Direct command reproduction on `gondolin` against `/Users/jonathan/Projects/quicksilver`, matching Apple `lsof` (`main.c` unmatched-search exit status 1). Because any real repository has unopened files, `lsof +D` exits 1 almost every time holders exist.

- Observation: Apple's `lsof` (4.91-derived) emits odd line counts (279 and 283 lines) under `-Fpc` because legacy `lsof` releases 4.88 through 4.93.2 emit `f<fd>` lines even when `f` is not selected. A parser that expects strict alternating `p` and `c` lines would fail on macOS.
  Evidence: Line counts from the `gondolin` reproduction (`279` and `283`) and Apple `lsof` `proc.c`/`store.c` behavior.

- Observation: `processTableLookup` on Darwin (`go/internal/worker/worker_stop_process_table_darwin.go:52-75`) intentionally collapses `EPERM`, syscall errors, and zero-length `proc_pidinfo` replies into `(processEntry{}, false, nil)`. Using `!found` to drop a PID reported by `lsof` would therefore risk silently discarding a real holder, and referencing `processEntry` in an untagged file breaks Windows compilation because `go/internal/worker/worker_stop_process_table.go:5` is `//go:build linux || darwin`.
  Evidence: Inspection of `worker_stop_process_table_darwin.go:52-75` and `worker_stop_process_table.go:5`, flagged during Oracle review.

- Before implementation only quota Move used `request_quiesce`. Both kinds of capture already read `suspend-operation.json` before scanning for holders. An idle Suspend now uses the same RPC as quota Move, with its own admission requirement. Checkout sharing is still determined by the accepted operation on disk.
  Evidence: Call-graph verification across `controller_lifecycle.go`, `worker_stop_suspension_common.go`, and `worker_stop_suspension.go`, confirmed by both Oracle reviewers.

- Observation: A failed non-parked Suspend can leave `suspend-operation.json` on disk while returning the session to `Running` (for example, borrower-stop error at `go/internal/controller/controller_lifecycle.go:328-335`, or a non-fatal cleanup warning at `:520-522`). Because `suspendSessionControlledWithManager` reuses an existing acceptance at `:2184-2188`, a subsequent cross-target Move would silently inherit `skip_checkout_holders: true` unless the controller explicitly checks eligibility and either reconciles an unstarted stale acceptance or fails closed.
  Evidence: Control-flow inspection of `controller_lifecycle.go:319-335, 513-531, 2184-2188, 4784-4812`, flagged by both Oracle reviewers.

- Observation: `moveIntent == nil` in `suspendSessionControlledWithManager` also covers temporary stops for Restart (`SuspendSettlementTemporaryStop`) and non-retaining Move recovery fallbacks, not only user Suspend. The existing `owningSuspend` predicate at `go/internal/controller/controller_lifecycle.go:2070` (`settlement.IsSuspendLike() && moveIntent == nil && disposition == SourceTargetDispositionDestroy`) cleanly separates Suspend/permanent Close from Move and temporary Restart stops.
  Evidence: `controller_lifecycle.go:2070, 4606-4614`, `daemon/daemon_close.go:1770-1777, 1817-1829`.

- An unready Move source could start a checkpoint-only worker before checking the previous Suspend. That made a stale acceptance look active. Move now reconciles first and passes its strict capture to any new worker it starts for capture. A separate recovery probe can still start a worker without a scope, and existing checkpoint-only workers can still be reattached by run mode alone. This pre-existing limitation is outside this change.
  Evidence: Inspection of `controller_checkpoint_relay.go:37-85`, `controller_lifecycle_origin_delta.go:995-1089`, and `worker_runtime_unix.go:1921-1957`.

- Observation: Unstarted plan `.agents/plans/history-actions-slices-and-usage-rollup.md:25` also expects to allocate the next relay protocol version (it was written against 119 -> 120 before `RelayKeepS3Protocol = 120` landed). Whichever plan merges second must rebase its constant onto the next free protocol number.
  Evidence: `.agents/plans/history-actions-slices-and-usage-rollup.md:25` and `go/internal/core/relay.go:361-363`.

- A real worker capped at 120 exposed an existing collision. Suspend already held a ready checkpoint barrier. Returning its connection to the actor left the barrier active, so the upgrade's second idle reservation always failed. The actor now identifies the original barrier so Suspend can close it and return the connection before downloading artifacts. Replacement takes its normal atomic idle lease. Non-interrupting Suspend then holds live sync while reserving the new worker and stopping it. Without the sync guard the reconnect project-memory transfer spoiled the reservation in a real capped-worker run. With an outside writer active the capped Linux protocol sequence was 120 (original harness), 121 (replacement harness with accepted shared scope), then 121 (checkpoint-only with that scope). Suspend and Resume both succeeded.

- On local Windows, managed harness preparation attempted to run a controller pin named hel without an executable suffix. Reusing the private worker staging link gives it an executable name. The Windows test stand-in also needs a Kimi task journal to establish idle state before replacement.

- A Linux raw run with concurrent sibling commits completed Suspend and Resume with a sealed Git mirror. The checked-in regression keeps the sibling writing a separate file throughout to avoid racing Git index locks or leaving an orphaned Git child when the writer is stopped.

## Decision Log

- The owner chose atomic worker admission for all idle-only Suspends. A daemon idle check followed by a separate stop could interrupt new work. Pass the reserved barrier ID, ready cursor and `idle_suspend` on `request_quiesce`. The worker checks the cut and current idle predicate under its relay writer, drains outstanding work and fences admission before publication. Quota Move omits the new field and requires an exclusive scoped acceptance. Interrupting Suspend keeps the host command. Protocol 121 is required for idle-only Suspend on managed and attached checkouts, and for any live stop using the shared-checkout policy. This supersedes earlier guidance below on the RPC and the protocol floor.

- 2026-12-15. The user chose to allow editors and unrelated processes to keep writing during attached Suspend, including on macOS. The user accepted that a detached macOS process with no visible marker or live ancestry can survive and continue writing. See the macOS caveat below and in AGENTS.md.
- A direct parent request to close a child interrupts a busy child, including after handoff. An explicit Suspend of a child may also end in permanent close. Its stored interrupt choice takes precedence even when false.

- Decision: Skip the outside-checkout-holder scan (`checkoutHolders`) for `core.CheckoutAttached` only on owning Suspend/Close (`owningSuspend == true` in `suspendSessionControlledWithManager` and in `RecordOriginDeltaSuspendAcceptance`), while keeping outside-holder checks for managed checkouts (`core.CheckoutManagedWorktree`, `core.CheckoutManagedWorkspace`), temporary Restart stops (`SuspendSettlementTemporaryStop`), and cross-target Move (`moveIntent != nil`, including from `core.CheckoutAttached`).
  Rationale: For an attached user-owned directory during Suspend (both Git repositories and plain directories), Mjolnir never owns exclusive access, never deletes or resets the working tree, and same-target `mj resume` treats the existing directory as authoritative in place (`go/internal/controller/controller_resume_session.go:750-756, 1197-1198`). Requiring exclusive holders blocks Suspend whenever a second session shares the directory or even when the user's own shell has its working directory in the repo. Cross-target `mj move` restores a new workspace from the captured copy, so keeping its holder check matches `#2127` (note: cross-target Move from a local attached checkout will still refuse on an open shell; changing Move policy is out of scope here and belongs on `#2127`). Three explicit consequences of this policy are accepted:
  1. Unlike Windows (where cross-target resume and Move are refused at `controller.go:937-942`), on Linux and macOS a user can suspend a local attached Git checkout without a holder check and later run `mj resume --target <other>` (`ResumePlanRawToWorkspace`), which restores from the suspend-time `OriginDeltaRaw` mirror. This is acceptable because the original directory stays intact on the source host with every outside write preserved, and the cross-target resume preview already states `"The original checkout is not consulted"` and reports `"Tracked edits were not captured"` if capture degraded (`controller_resume.go:587-591`).
  2. If an outside process concurrently moves `HEAD` or refs during the final `OriginDeltaRaw` live sync, tracked working state can be omitted with a notice (`go/internal/checkpoint/snapshot.go:3880-3899`) or a transient capture error can occur; same-target resume is unaffected. This is not an atomic snapshot guarantee.
  3. macOS has no subreaper (`go/internal/worker/worker_stop_suspension_darwin.go:24`), so skipping `checkoutHolders` on attached checkouts removes the only backstop for a session process that both reparents to PID 1 and lacks a visible `MJ_SESSION_ID`. On Gondolin, `kern.procargs2` omitted the marker for test children running `/bin/sh` and `/bin/sleep` but exposed it for a user binary. The worker can still identify live descendants by ancestry and detached processes by an observable marker. The regression test uses the fake harness in the worker test binary and verifies that its marker is visible before capture.
  Date/Author: 2026-12-15, parent agent (revised after Oracle review; owner confirmation requested on consequence #1 if needed).

- Decision: Store `SkipCheckoutHolders bool` (`json:"skip_checkout_holders,omitempty"`) only in `core.SuspendCapture` (persisted in `suspend-operation.json` and carried in `WorkerLaunchConfig.SuspendCapture` for checkpoint-only `launch.json`), making `suspend-operation.json` the single owner of the skip bit. Do not add it to `SuspendRequest`, `RelayRequestRequestQuiesce`, `hel worker quiesce`, `Operations.RequestSuspendQuiescence`, or `originDeltaSuspendLoad`'s parameter list.
  Rationale: Both cooperative suspend (`worker_stop_suspension_common.go:220-223`) and checkpoint-only capture (`worker_stop_suspension.go:110-114`) already read and validate `suspend-operation.json` immediately before `checkoutHolders`. Returning the validated `core.AcceptedSuspend` from `ValidateAcceptedScope` / `ValidateCaptureAcceptance` gives the worker the authoritative skip bit from the same single read, eliminates four redundant copies that could disagree, keeps the daemon-to-worker CLI control interface (`hel worker quiesce` and `TestSuspendQuiescePOSIXCommandUnchanged`) untouched, avoids adding dead code to the quota-Move-only `request_quiesce` RPC, and avoids threading an ambiguous `isMove` flag through ten read-only `originDeltaSuspendLoad` callers. Legacy string acceptances (`AcceptedSuspend{Legacy: ...}`) always remain strict (`SkipCheckoutHolders == false`).
  Date/Author: 2026-12-15, parent agent (adopted from both Oracle reviewers).

- Decision: Enforce fail-closed scope eligibility wherever an existing acceptance is reused, and reject permissive acceptances on quota Move `request_quiesce` and managed checkouts.
  Rationale: A previously refused attached Suspend can leave `suspend-operation.json` (`skip_checkout_holders: true`) on disk without a `suspend-request.json` and return the session to `Running`. Loading a permissive acceptance for a managed checkout must fail closed in `originDeltaSuspendLoad`. Loading one for a Move or temporary stop (`allowSkipHolders == false`) must fail closed if a stop request was recorded, the session is `Closing`, or a live `CheckpointOnly` worker is running; if the session is settled with no recorded request and no live checkpoint-only worker, the controller clears the stale unstarted acceptance and mints a fresh strict acceptance with a new operation ID (never mutating a scope under the same operation ID). An already-accepted strict scope (`false`) is preserved when `allowSkipHolders` is true so recovery of a pre-upgrade `Closing` Suspend remains consistent. Both `quiescePrecheck` and `requestWithGate` (when `requireAcceptedScope == true`) reject any acceptance with `SkipCheckoutHolders == true`.
  Date/Author: 2026-12-15, parent agent (adopted from both Oracle reviewers).

- Decision: Add `RelaySkipCheckoutHoldersProtocol uint32 = 121` and advance `RelayProtocolVersion` from `120` (`RelayKeepS3Protocol`) to `121` in `go/internal/core/relay.go`, returning `121` from `SourceCutMachineRequiredProtocol` only when `skipCheckoutHolders` is true, and refusing in `prepareCheckpointStop` if `skipCheckoutHolders` is true with `manager == nil`.
  Rationale: An already-running worker at protocol 120 ignores the unknown `"skip_checkout_holders"` key in `suspend-operation.json` and still runs `checkoutHolders`. Requiring protocol 121 when `skipCheckoutHolders` is true makes `prepareCheckpointStop` (`go/internal/controller/controller_lifecycle.go:359-424`) run `upgradeSessionWorkerForSuspend` before publishing `suspend-request.json`, replacing `<worker-root>/hel` and restarting the worker at protocol 121. Leaving managed checkouts at their existing thresholds (106/107) avoids unnecessary worker-upgrade bounces on Linux; an already-running protocol-120 macOS worker on a managed checkout still refuses on holders with the old blank diagnostic until its next worker upgrade or restart. Because every Windows session is attached, pre-121 Windows workers will upgrade once on Suspend; this keeps one platform-independent gate and will be verified on the Windows test host.
  Date/Author: 2026-12-15, parent agent (refined after Oracle review).

- Decision: Keep `/usr/sbin/lsof -nP -Fpc +D <checkout>` in `go/internal/worker/worker_stop_suspension_darwin.go`, move parsing and exit-status classification into `worker_stop_suspension_darwin_lsof.go` (`//go:build linux || darwin`), and report every distinct valid PID parsed from `lsof` without re-querying `processTableLookup`.
  Rationale: `lsof +D` matches by device and inode (handling case-insensitive APFS and symlinks accurately) and avoids brittle cgo-free Darwin kernel struct bindings. Dropping the secondary `processTableLookup` check eliminates both the silent-drop risk when `proc_pidinfo` collapses `EPERM` into `false, nil` and the `processEntry` coupling; a transient process that exits just after `lsof` resolves cleanly on retry. Non-empty `stderr` when zero holders are parsed fails closed on both exit 0 and exit 1, and `bytes.Split` avoids `bufio.Scanner` token-length limits.
  Date/Author: 2026-12-15, parent agent (revised after Oracle review).

## Outcomes & Retrospective

The raw and both managed dead-worker E2E cases, cut-checked Move and the protocol-120 Linux upgrade passed. The real Darwin holder, empty directory scan and unreadable directory cases passed on Gondolin. Linux classifier and worker quiescence tests passed. A native Windows upgrade with an isolated Kimi fixture passed after staging the pinned worker with its executable extension. That fixture used interrupt consent and preceded the idle reservation revision. The revised code passed two Linux non-interrupting upgrade runs with real workers capped at 120 until replacement.

## Context and Orientation

Mjolnir is a Go program under `go/` with two binaries: `mj` (`go/cmd/mj`, running both the CLI and the control-plane daemon `mj daemon-run`) and `mj-worker` (`go/cmd/mj-worker`, staged on targets as `hel` or `hel.exe`, running one data-plane worker process per session). Build fast dev binaries with `go/scripts/build.sh` (or `GOFLAGS=-tags=mjtesthooks go/scripts/build.sh` for E2E tests that use test hooks) and run fast tests or cross-compile checks with `go/scripts/go-dev` (package paths relative to `go/`).

Key terms used in this plan:

- **Checkout** (`core.Checkout` in `go/internal/core/state.go:4435-4475`): the directory where a session's agent edits files. `CheckoutAttached` is a user-owned raw directory (for example `/Users/jonathan/Projects/quicksilver` on localhost or bare SSH) that Mjolnir never creates or deletes. `CheckoutManagedWorktree` is a Git worktree or local clone created and retired by Mjolnir. `CheckoutManagedWorkspace` is a bundle workspace cloned inside a target and retired with it. `CheckoutBorrowed` is a sub-agent borrowing its parent's checkout and cannot be suspended as an owner.
- **Quiescence** (`go/internal/worker/worker_stop_suspension*.go`, `go/internal/core/worker_suspend.go`): stopping a suspending session's processes before the final live-sync checkpoint. The daemon writes a durable acceptance file `suspend-operation.json` (`core.WorkerSuspendAccepted`, decoding to `core.AcceptedSuspend`) in the worker's root directory. For a live harness worker, the daemon then asks it to stop either through the installed target binary (`<worker-root>/hel worker quiesce`, which writes `suspend-request.json` and signals `SIGUSR1`) or, for idle-only Suspend and quota-triggered cross-target Move, through the cut-checked relay RPC `request_quiesce` (`core.RelayRequestRequestQuiesce`). If the original worker is dead or parked, the daemon launches a short-lived checkpoint-only worker (`core.WorkerRunModeCheckpointOnly`) with `SuspendCapture` embedded in `launch.json`, which calls `quiesceCheckpointCheckout` after opening the journal and before serving final sync.
- **Outside checkout holders** (`checkoutHolders` in `worker_stop_suspension_linux.go:56-103` and `worker_stop_suspension_darwin.go:50-71`): after `terminateSessionProcesses` (`worker_stop_suspension.go:109-205`) kills every process in the worker's tree and every process whose environment carries `MJ_SESSION_ID=<id>` for the session or any of its `ChildSessions`, it checks whether any remaining process holds an open file or working directory in the checkout path. If any exist, it returns `core.RefusalPrecondition("Mjolnir cannot prove these processes belong to this session; stop them, then retry: ...")`. On Windows (`worker_stop_suspension_windows.go:90-92`), `checkWindowsCheckoutHolders` is already a no-op for suspend.
- **Relay protocol version** (`go/internal/core/relay.go:324-363`): a monotonically increasing `uint32` negotiated on the daemon-to-worker control socket, currently `RelayProtocolVersion = RelayKeepS3Protocol = 120`. `core.SourceCutMachineRequiredProtocol` (`go/internal/core/state_source_cut_machine.go:132-141`) tells `prepareCheckpointStop` (`go/internal/controller/controller_lifecycle.go:359-424`) the minimum worker protocol required before quiescence; if the live worker reports a lower version, the daemon runs `upgradeSessionWorkerForSuspend` (`go/internal/controller/controller_worker_restart.go:716-787`), which stops the old worker via normal `worker stop`, stages and installs the current binary, and restarts the worker before quiescing.
- **Origin-delta suspend handle** (`originDeltaSuspend` in `go/internal/controller/controller_lifecycle_origin_delta.go:448-590`): loaded by `originDeltaSuspendLoad`, which resolves the session's checkout path, reads `suspend-operation.json` and `suspend-request.json` in one batch, checks scope consistency, and provides `accept`, `requestStop`, `requestCutCheckedStop`, `clearAfterRestart`, and checkpoint-only `startWorker`. Fresh acceptance is written at exactly two sites: `RecordOriginDeltaSuspendAcceptance` (`controller_lifecycle.go:1739`, used when suspending a `Parked` session or managed `OriginDelta` close) and `suspendSessionControlledWithManager` (`controller_lifecycle.go:2185`).

Build inventory note: `go/internal/logfmt/import_boundaries_test.go:206-258` checks Go *packages* listed in `go/worker-build-inputs.txt`, not individual `.go` filenames. Adding files inside existing packages (`go/internal/worker`, `go/internal/core`, `go/internal/controller`) requires no new package or `worker-build-inputs.txt` entry.

## Plan of Work

The change splits into three independently verifiable milestones. Milestone 1 fixes macOS `lsof` holder detection on its own. Milestone 2 adds `SkipCheckoutHolders` to `core.SuspendCapture`, updates worker validation and gating, and bumps the relay protocol to 121 while keeping default behavior unchanged (`false`). Milestone 3 enables the ownership-based policy at the controller acceptance sites with stale-acceptance guards and protocol-121 upgrade gating, and validates the complete behavior end-to-end.

### Milestone 1: Fix Darwin `checkoutHolders` exit-status handling and `-Fpc` parsing

Goal: Make macOS `checkoutHolders` detect and format holders (`"<pid> <comm>"`) reliably even when `lsof +D` exits 1, while failing closed on any scan error, diagnostic warning without holders, signal death, or malformed output.

Work:

1. Create `go/internal/worker/worker_stop_suspension_darwin_lsof.go` with `//go:build linux || darwin` (matching `worker_stop_suspension_darwin_environment.go:5`, so Linux CI builds and tests it while Windows stays clean). Implement two helpers:
   - `parseDarwinLsofHolders(stdout []byte) ([]string, error)`: splits `stdout` using `bytes.Split(stdout, []byte("\n"))` (never `bufio.Scanner`, avoiding 64 KiB token limits). For each line, trims a single trailing `\r` and skips empty lines. Checks that the first byte is an ASCII letter (`'a'..'z'` or `'A'..'Z'`); any non-letter prefix returns a parse error. Handles tags as follows:
     - `'p'`: requires strict base-10 digits parsing to `uint32` > 0 (rejecting empty text, signs, spaces, zero, or overflow). Starts or selects that PID's entry, deduplicating by PID while preserving first-seen order.
     - `'c'`: requires an active PID (an orphan `'c'` before any `'p'` returns a parse error). Sanitizes the remainder with `core.LossyUTF8` while preserving internal spaces (for example `Google Chrome Helper`), recording it if the PID's command is currently empty.
     - Any other ASCII letter tag (notably `'f'` emitted by Apple's 4.91-derived `lsof` for matched file descriptors): requires an active PID (rejecting an orphan non-`p` line before the first `'p'`), then ignores the line.
     - After scanning all lines, if `len(bytes.TrimSpace(stdout)) > 0` and zero PIDs were parsed, returns a parse error so garbled output is never treated as zero holders.
     - Formats each distinct entry as `fmt.Sprintf("%d %s", pid, command)` when `command != ""` and `fmt.Sprintf("%d", pid)` when `command == ""`.
   - `classifyDarwinLsofHolders(checkout string, exitCode int, stdout, stderr []byte) ([]string, error)`:
     - If `exitCode != 0 && exitCode != 1` (including `-1` for signal termination), returns `fmt.Errorf("cannot check open files in %s: %s", checkout, detail)` where `detail` is `strings.TrimSpace(core.LossyUTF8(stderr))` if non-empty, or `fmt.Sprintf("lsof exited with status %d", exitCode)` otherwise (never a blank trailing `: `).
     - Calls `parseDarwinLsofHolders(stdout)`. Any parse error returns `fmt.Errorf("cannot check open files in %s: %w", checkout, err)`.
     - If `len(holders) > 0`, returns `holders, nil` (failing closed with the actionable holder list even if `exitCode == 1` or `stderr` carried a non-fatal warning).
     - Otherwise (`len(holders) == 0`): if `len(bytes.TrimSpace(stderr)) > 0` (on *either* exit 0 or exit 1), returns `fmt.Errorf("cannot check open files in %s: %s", checkout, strings.TrimSpace(core.LossyUTF8(stderr)))`.
     - Otherwise (`exitCode == 0 || exitCode == 1`, zero holders, empty stderr), returns `nil, nil`.
2. Update `checkoutHolders` in `go/internal/worker/worker_stop_suspension_darwin.go:50-73` to call `classifyDarwinLsofHolders(checkout, output.Status.ExitCode(), output.Stdout, output.Stderr)` and remove the now-unused `utf8Valid` helper. Do not re-filter PIDs through `processTableLookup` and do not exclude `os.Getpid()` or capture ancestry (matching Linux and `worker_stop_suspension.go:118-120`).
3. Add `go/internal/worker/worker_stop_suspension_darwin_lsof_test.go` (`//go:build linux || darwin`) with a compact tricky-condition table testing `classifyDarwinLsofHolders` across: exit 1 with empty stdout/stderr (clean); exit 1 with Apple-style `p`/`c`/`f` lines, repeated FDs, spaces, and invalid UTF-8 bytes in `c` (deduped `<pid> <comm>` holders); exit 1 with holders plus stderr warning (returns holders); exit 0 and exit 1 with zero holders and non-empty stderr (both fail closed with stderr); exit 2 and `-1` with empty stderr (fail closed with non-blank status); orphan `c`/`f` line, non-letter tag, zero/bad PID, and non-empty unparseable stdout (fail closed with parse error).
4. Add `go/internal/worker/worker_stop_suspension_darwin_test.go` (`//go:build darwin`), an integration test against real `/usr/sbin/lsof` on macOS: create a temp directory containing an unopened file, a dangling symlink, and a spawned sibling `sleep` process whose `cwd` is the temp directory (ensuring the test process itself holds nothing open inside the temp directory); assert `checkoutHolders` returns `<pid> sleep` even though `lsof +D` exits 1; kill the sibling and assert `checkoutHolders` returns empty with no error; add a `0000`-mode unreadable subdirectory (when not running as root), assert `checkoutHolders` fails closed with an error, and restore permissions in `t.Cleanup`.

Result and proof: `go/scripts/go-dev test ./internal/worker -run TestDarwinLsof` passes on Linux; `GOOS=darwin GOARCH=arm64 go/scripts/go-dev test -c ./internal/worker -o /dev/null` and `GOOS=windows GOARCH=amd64 go/scripts/go-dev test -c ./internal/worker -o /dev/null` both compile cleanly; and running `go test ./internal/worker -v -run TestDarwinCheckoutHolders` from `go/` on a macOS host (`gondolin`) proves real `lsof +D` behavior.

### Milestone 2: Acceptance-only `SkipCheckoutHolders` wire type, worker gating, and protocol 121

Goal: Make `core.SuspendCapture` (`suspend-operation.json` and `launch.json`) the single owner of `SkipCheckoutHolders`, enforce strict scope matching and fail-closed quota-Move checks in the worker, and advance `RelayProtocolVersion` to `121` without changing the `hel worker quiesce` CLI or `request_quiesce` wire format.

Work:

1. `go/internal/core/worker_suspend.go`:
   - Add `SkipCheckoutHolders bool` (`json:"skip_checkout_holders,omitempty"`) to `SuspendCapture` (`:29-33`). Keep `SuspendRequest` (`:192-197`) unchanged.
   - Update `SuspendCapture.UnmarshalJSON` (`:48-82`) to decode optional `"skip_checkout_holders"`: default `false` when omitted, reject explicit `null` (`invalid type: null for field 'skip_checkout_holders'`), and preserve `true` when set. Verify `WorkerLaunchConfig` (`go/internal/core/worker_launch.go:359-361, 532, 722`) round-trips `SuspendCapture.SkipCheckoutHolders` without field loss.
   - Update `ValidateAcceptedScope(root, operation, checkout string, childSessions []string, requireScoped bool) (AcceptedSuspend, error)` (`:160-179`) to return the decoded `AcceptedSuspend` on success (one disk read, no second lookup).
   - Update `ValidateCaptureAcceptance(root string, capture *SuspendCapture) (AcceptedSuspend, error)` (`:150-152`) to call `ValidateAcceptedScope` and then verify policy agreement: compute `acceptedSkip := accepted.Scope() != nil && accepted.Scope().SkipCheckoutHolders`, and if `capture.SkipCheckoutHolders != acceptedSkip`, return `errors.New("suspend scope does not match acceptance")`. This guarantees that a checkpoint-only launch with `SkipCheckoutHolders: true` cannot validate against either a legacy string acceptance or a strict scoped acceptance, and vice versa.
2. `go/internal/core/relay.go` and `go/internal/core/state_source_cut_machine.go`:
   - In `go/internal/core/relay.go:361-363`, add `RelaySkipCheckoutHoldersProtocol uint32 = 121` and set `RelayProtocolVersion uint32 = RelaySkipCheckoutHoldersProtocol`. Leave `RelayRequestRequestQuiesce` and `RelayRequestMinimumProtocol` (`go/internal/core/relay_protocol.go`) untouched because quota Move never skips outside holders.
   - In `go/internal/core/state_source_cut_machine.go:132-141`, change `SourceCutMachineRequiredProtocol(quotaMove, mirrorSuspend, idleOnly, skipCheckoutHolders bool) (uint32, bool)`: return `(RelaySkipCheckoutHoldersProtocol, true)` when `skipCheckoutHolders` is true; otherwise preserve `quotaMove` (`107`) and `mirrorSuspend` (`106`).
3. Worker validation and gating:
   - `go/internal/worker/worker_stop_suspension_common.go`:
     - In `pollRequest` (`:32`), ignore the returned `AcceptedSuspend` (only error matters for polling).
     - In `requestWithGate` (`:62`), inspect the returned `accepted`: when `requireAcceptedScope` is true (the `requestQuiescenceOnHost` / cut-checked quota Move path), refuse if `accepted.Scope() != nil && accepted.Scope().SkipCheckoutHolders` (`errors.New("cut-checked quiescence requires exclusive checkout holders")`).
     - In `finishSuspend` (`:212-223`), read `accepted, outcome := core.ValidateAcceptedScope(root, capture.Operation, capture.Checkout, capture.ChildSessions, false)`. When `outcome == nil`, set `capture.SkipCheckoutHolders = accepted.Scope() != nil && accepted.Scope().SkipCheckoutHolders` before calling `terminateSessionProcesses(root, sessionID, &capture, true)`. Legacy string acceptances therefore always keep `SkipCheckoutHolders == false`.
   - `go/internal/worker/worker_runtime_unix.go:335-340` (`quiescePrecheck`): inspect the returned `accepted` from `core.ValidateAcceptedScope(..., true)` and return an internal/invalid-state error if `accepted.Scope() != nil && accepted.Scope().SkipCheckoutHolders`.
   - `go/internal/worker/worker_stop_suspension.go:109-204` (`terminateSessionProcesses`):
     - On `!cooperative`, keep `if _, err := core.ValidateCaptureAcceptance(root, capture); err != nil { return err }`.
     - Wrap lines `196-203` (`checkoutHolders(capture.Checkout)`) in `if !capture.SkipCheckoutHolders { ... }`. Every process-drain step above line 196 (sealing spawns, reaping children, killing the worker tree and all `MJ_SESSION_ID`-marked processes for the session and its `ChildSessions`) remains unconditional.
   - `go/internal/worker/worker_stop_suspension_windows.go:133`: adjust for the `(AcceptedSuspend, error)` return value of `ValidateCaptureAcceptance` (`if _, err := core.ValidateCaptureAcceptance(root, capture); err != nil { return err }`).
4. Update `go/internal/controller/controller_lifecycle.go:359` temporarily to pass `false` for `skipCheckoutHolders` so Milestone 2 compiles and passes all tests independently before Milestone 3 enables the policy.
5. Persisted-format and tricky-condition tests:
   - Update `go/internal/core/relay_protocol_test.go:1276-1279` (`TestRetireFinishedKeysProtocolBoundary`) for `RelayProtocolVersion == RelaySkipCheckoutHoldersProtocol == 121`.
   - Extend `go/internal/core/worker_suspend_test.go` and `go/internal/core/worker_launch_test.go` to check persisted-format compatibility: omitted `skip_checkout_holders` decodes `false` and marshals byte-identically to existing JSON; `true` round-trips through `SuspendCapture` and `WorkerLaunchConfig`; explicit `null` is rejected; `ValidateCaptureAcceptance` rejects a `SkipCheckoutHolders` mismatch or `true` against a legacy string acceptance.
   - Extend `go/internal/worker/worker_stop_suspension_test.go` (tricky conditions): verify that checkpoint-only (`!cooperative`) and cooperative `terminateSessionProcesses` with `SkipCheckoutHolders: true` still kill a `MJ_SESSION_ID`-marked writer inside the checkout while succeeding despite an unrelated sibling holder (not a child of the test process when testing cooperative mode), and verify `requestQuiescenceOnHost` / `quiescePrecheck` refuses a permissive acceptance.

Result and proof: `go/scripts/go-dev test ./internal/core ./internal/worker` targeted suites (including `TestRetireFinishedKeysProtocolBoundary`) pass, and `GOOS=darwin` and `GOOS=windows` build both binaries and `./internal/core` + `./internal/worker` test binaries cleanly.

### Milestone 3: Controller ownership policy, stale-acceptance guards, upgrade gating, and E2E validation

Goal: Mint `SkipCheckoutHolders: true` only for owning Suspends/Closes of `core.CheckoutAttached`, prevent stale permissive acceptances from leaking into Move or managed checkouts, automatically upgrade pre-121 live workers on attached Suspends, and prove the full flow end-to-end.

Work:

1. `go/internal/controller/controller_lifecycle_origin_delta.go`:
   - Add `attached bool` and `skipCheckoutHolders bool` fields to `originDeltaSuspend`.
   - Keep `originDeltaSuspendLoad(controller *Controller, sessionID string, executor core.CommandExecutor)` with its existing signature so none of the ten read-only callers need to invent an operation mode. Inside `originDeltaSuspendLoad`:
     - Set `attached = true` when `checkout` is `core.CheckoutAttached`.
     - If `scope != nil && scope.SkipCheckoutHolders && !attached`, fail closed with `errors.New("accepted suspend skips checkout holders for a managed checkout")`.
     - Set `skipCheckoutHolders = scope != nil && scope.SkipCheckoutHolders` (so legacy string acceptance and unaccepted loads start `false`).
   - Change `accept(executor core.CommandExecutor, parked bool, allowSkipHolders bool) error` (`:562-578`) to set `o.skipCheckoutHolders = o.attached && allowSkipHolders` and write `o.captureScope()` (which now copies `SkipCheckoutHolders: o.skipCheckoutHolders` at `:584-590`) to `core.WorkerSuspendAccepted`.
   - Add helper `o.reconcileAcceptancePolicy(executor core.CommandExecutor, previousState core.SessionState, allowSkipHolders bool) error` (or inline it cleanly at the single reuse site):
     - If `!o.accepted() || !o.skipCheckoutHolders || allowSkipHolders`, return `nil` (either unaccepted, already strict—which is preserved even when `allowSkipHolders` is true—or permissive and allowed).
     - Otherwise (an existing permissive acceptance on disk, but this operation requires exclusive holders):
       - If `o.requestRecorded()` or `previousState == core.SessionStateClosing`, fail closed (`errors.New("accepted suspend skips checkout holders, which is not allowed for this operation")`).
       - Check `mode, present, err := o.liveWorkerMode(executor)`: if `err != nil`, return `err`; if `present && mode == core.WorkerRunModeCheckpointOnly`, fail closed because a checkpoint-only worker may still be acting on that acceptance.
       - Otherwise (settled non-Closing session, no `suspend-request.json`, no live checkpoint-only worker), clear the stale unstarted acceptance via `o.clearAfterRestart(executor)`, reset `o.acceptedField = false` and `o.skipCheckoutHolders = false`, and return `nil` so the caller mints a fresh strict acceptance with a new operation ID.
2. `go/internal/controller/controller_lifecycle.go` and `go/internal/controller/controller_move_session_recover.go`:
   - At `RecordOriginDeltaSuspendAcceptance` (`controller_lifecycle.go:1739`): call `attempt.accept(executor, parked, true)` (if an existing acceptance is already on disk, `RecordOriginDeltaSuspendAcceptance` only writes when called on a fresh suspend acceptance; guard against overwriting if needed).
   - In `suspendSessionControlledWithManager` (`controller_lifecycle.go:2070, 2184-2188`):
     - Compute `allowSkipHolders := owningSuspend`.
     - Before `if !originDelta.accepted()` (after preflight passes), call `if err := originDelta.reconcileAcceptancePolicy(executor, previous.State, allowSkipHolders); err != nil { return false, err }` (handling rollback/error persistence identically to acceptance failure).
     - Call `originDelta.accept(executor, previous.State == core.SessionStateParked, allowSkipHolders)`.
   - In `recoverMoveFinalCapture` (`controller_lifecycle.go:3338`) and `probeUnsealedSourceStop` (`controller_move_session_recover.go:795, 871, 898`): if `attempt.skipCheckoutHolders` is true, fail closed immediately (`errors.New("move recovery encountered an accepted suspend that skips checkout holders")`).
   - In `prepareCheckpointStop` (`controller_lifecycle.go:359-456`):
     - Pass `attempt.skipCheckoutHolders` to `core.SourceCutMachineRequiredProtocol(quotaMove, mirrorSuspend, idleOnly, attempt.skipCheckoutHolders)`.
     - Before calling `requestStop` when `attempt.skipCheckoutHolders` is true and `manager == nil`, return an error (`errors.New("attached-checkout suspend requires a session manager to verify worker protocol")`) rather than silently sending a stop to an unverified worker.
     - At `:446-453`, when `requiredProtocol == core.RelaySkipCheckoutHoldersProtocol`, report `"upgraded worker does not support attached-checkout quiescence"`.
3. Targeted tricky-condition and integration tests:
   - Controller stale-acceptance & eligibility tests (in `go/internal/controller/controller_lifecycle_origin_delta_test.go` or `controller_lifecycle_tests_c3_test.go`):
     - A leftover permissive `suspend-operation.json` (simulating a borrower-stop failure before request publication) followed by a cross-target Move clears the stale acceptance and mints a fresh strict acceptance with a new operation ID; with a recorded `suspend-request.json` or `Closing` state, it fails closed.
     - A managed checkout with a permissive `suspend-operation.json` fails closed in `originDeltaSuspendLoad`.
     - A legacy string acceptance remains strict (`skipCheckoutHolders == false`) on an attached checkout.
   - Controller capped-protocol upgrade test (modeled on `controller_lifecycle_tests_c3_test.go:292`): launch an attached-checkout session with `core.LatchRelayMaxProtocol` capped at `120` (and an unrelated holder active in the checkout), run `Suspend`, and verify acceptance is written before the swap, `upgradeSessionWorkerForSuspend` replaces the worker with protocol `121`, and Suspend succeeds while leaving the holder alive. Also test cancellation/handoff rollback on the upgrade path if not already covered.
   - Grep all existing controller tests using `LatchRelayMaxProtocol` to ensure no attached-checkout fixture unexpectedly trips the new 121 upgrade gate.
4. End-to-end test in `tests/e2e/origin_delta_suspend.py`:
   - Extend the existing `--case raw` flow (`tests/e2e/origin_delta_suspend.py:164-229`) rather than creating a separate case: before `run("suspend", "--session", session)`, start both an unrelated sibling holder process (holding `cwd` in `lab.project` and writing/committing a non-conflicting file in a short loop during suspend to test `FinalLiveSync` under concurrent outside writes) AND a `MJ_SESSION_ID`-marked writer process. Verify that `mj suspend` terminates the marked writer, leaves the unrelated sibling alive, transitions the session to `"stopped"`, leaves untracked files intact, and succeeds on in-place `mj resume`. Record in `Surprises & Discoveries` whether concurrent `git commit` during `FinalLiveSync` succeeds cleanly or degrades with a notice (and adapt the concurrent loop if `git` index lock contention requires a clean file-write loop vs commit loop, documenting the exact observation).

Result and proof: Focused controller tests, `go/internal/logfmt`, cross-OS builds (Linux, Darwin, Windows binaries and test binaries), `cut_checked_quiesce.py`, and all three `origin_delta_suspend.py` cases (`raw`, `dead-worker-live`, `dead-worker-error`) pass.

## Concrete Steps

All commands run from the repository root (`/home/jonathan/Projects/mjolnir/.mj/clones/239ff64b75d36357d42b15082ca263a9`) unless noted otherwise.

After Milestone 1:

    go/scripts/go-dev test ./internal/worker -run "TestDarwinLsof|TestSuspension|TestQuiescence"
    GOOS=darwin GOARCH=arm64 go/scripts/go-dev test -c ./internal/worker -o /dev/null
    GOOS=windows GOARCH=amd64 go/scripts/go-dev test -c ./internal/worker -o /dev/null

On a macOS host (`gondolin`), from `go/` (or via `go/scripts/go-dev` from repo root):

    go/scripts/go-dev test -v ./internal/worker -run TestDarwinCheckoutHolders

Expect `PASS` confirming real `lsof +D` detects `<pid> sleep` on exit 1, returns empty after stopping `sleep`, and fails closed on an unreadable subdirectory.

After Milestone 2:

    go/scripts/go-dev test ./internal/core -run "TestSuspend|TestRelayRequest|TestProtocol|TestWorkerLaunch|TestRetireFinishedKeysProtocolBoundary"
    go/scripts/go-dev test ./internal/worker -run "TestSuspension|TestQuiescence|TestDarwinLsof|TestWindowsSuspend"
    GOOS=darwin GOARCH=arm64 go/scripts/go-dev build ./cmd/mj ./cmd/mj-worker
    GOOS=windows GOARCH=amd64 go/scripts/go-dev build ./cmd/mj ./cmd/mj-worker
    GOOS=windows GOARCH=amd64 go/scripts/go-dev test -c ./internal/core -o /dev/null

Expect zero failures and clean cross-compilation of binaries and test binaries across Linux, macOS, and Windows.

After Milestone 3:

    go/scripts/go-dev test ./internal/controller -run "TestOriginDelta|TestSuspend|TestSourceCut|TestManagedWorktree"
    go/scripts/go-dev test ./internal/logfmt
    GOFLAGS=-tags=mjtesthooks go/scripts/build.sh
    python3 tests/e2e/cut_checked_quiesce.py --instance cut-quiesce-121 --mj go/bin/mj --worker go/bin/mj-worker
    python3 tests/e2e/origin_delta_suspend.py --instance ods-raw-121 --case raw --mj go/bin/mj --worker go/bin/mj-worker
    python3 tests/e2e/origin_delta_suspend.py --instance ods-dwl-121 --case dead-worker-live --mj go/bin/mj --worker go/bin/mj-worker
    python3 tests/e2e/origin_delta_suspend.py --instance ods-dwe-121 --case dead-worker-error --mj go/bin/mj --worker go/bin/mj-worker

Run socket-binding Go or E2E suites outside the sandbox when sandbox socket permissions block them; never redirect `GOCACHE` into `/tmp`. Before pushing, also run one Windows suspend check against a capped (protocol-120) worker on the Windows test host (`minastirith`) or in a Windows test lane to verify the pre-121 attached-checkout worker upgrade path on Windows.

## Validation and Acceptance

Acceptance is behavioral and requires five demonstrations:

1. **Attached checkout suspend with outside holder succeeds**: In `tests/e2e/origin_delta_suspend.py --case raw` (an attached Git checkout with an active `MJ_SESSION_ID`-marked writer and an unrelated sibling process holding `cwd`/writing in the checkout), `mj suspend` kills the marked writer, leaves the unrelated sibling alive, leaves the raw directory and untracked files intact, reaches `"stopped"`, and resumes in place cleanly.
2. **Managed checkout suspend and Move still refuse unknown holders**: Existing `tests/e2e/origin_delta_suspend.py` `--case dead-worker-live` and `--case dead-worker-error` still refuse with `"Mjolnir cannot prove these processes belong to this session; stop them, then retry: ..."` while killing the marked writer and leaving the unknown holder alive. A stale permissive acceptance left by a failed attached Suspend cannot authorize a later Move to skip holders.
3. **Darwin `lsof +D` exit-1 holder detection works**: Both the cross-platform `TestDarwinLsof*` table and the real macOS `TestDarwinCheckoutHolders` test confirm that `lsof +D` exiting 1 with Apple `p`/`c`/`f` stdout returns `["<pid> <comm>"]` instead of failing with blank stderr, while genuine errors (non-empty stderr with zero holders on exit 0 or 1, exit codes other than 0/1, or malformed stdout) fail closed.
4. **Live protocol 120 -> 121 upgrade works**: In the instrumented raw E2E run with an outside holder, `prepareCheckpointStop` writes the acceptance, upgrades the live worker to protocol `121`, and completes Suspend cleanly. Managed-checkout wire records (`SkipCheckoutHolders == false`) remain byte-for-byte identical to existing fixtures, and `TestSuspendQuiescePOSIXCommandUnchanged` passes unchanged.
5. **Cross-platform builds stay green**: Linux, Darwin (`arm64`), and Windows (`amd64`) binaries and test binaries compile cleanly, `go/internal/logfmt` import-boundary checks pass, and Windows pre-121 attached suspend upgrade is verified.

## Idempotence and Recovery

All changes are code-only with no SQLite schema migration and no destructive repository changes. `skip_checkout_holders` uses `omitempty` and defaults to `false` when absent in `suspend-operation.json` and `launch.json`, so an in-flight `Closing` session accepted before an upgrade reloads its original strict scope cleanly on daemon restart. If an attached Suspend fails before settlement and leaves a settled `Running`/`Parked`/`Error` session with an unstarted permissive acceptance on disk, a subsequent Move safely clears that stale acceptance and mints a fresh strict acceptance with a new operation ID; if a stop request or checkpoint-only worker is still in flight, Move fails closed instead of mutating or overwriting an active operation. Note that cancellation, daemon handoff, or parked failures can legitimately leave a session in `Closing` (for recovery) or return it to `Parked` rather than immediately clearing records (`controller_lifecycle.go:537-605, 2283-2291, 2361-2374`).

## Artifacts and Notes

Reproduced macOS `lsof` behavior on `gondolin` against `/Users/jonathan/Projects/quicksilver` (2026-12-15):

    /usr/sbin/lsof -nP -Fpc .           -> 279 lines, exit status 0
    /usr/sbin/lsof -nP -Fpc .git/HEAD   ->   0 lines, exit status 1
    /usr/sbin/lsof -nP -Fpc . .git/HEAD -> 279 lines, exit status 1, empty stderr
    /usr/sbin/lsof -nP -Fpc +D "$PWD"   -> 283 lines (includes p53503), exit status 1, empty stderr

Wire JSON shapes for `suspend-operation.json` and `launch.json` (`SuspendCapture`):

    Managed checkout or Move (SkipCheckoutHolders == false, byte-identical to today):
      {"operation":"op","checkout":"/path/to/clone","child_sessions":[]}

    Attached checkout Suspend (SkipCheckoutHolders == true):
      {"operation":"op","checkout":"/path/to/raw","child_sessions":[],"skip_checkout_holders":true}

## Interfaces and Dependencies

No new external libraries or Go packages are introduced. `hel worker quiesce`, `Operations.RequestSuspendQuiescence`, `core.SuspendRequest`, and `core.RelayRequestRequestQuiesce` keep their existing interfaces unchanged.

In `go/internal/core/relay.go`:

    const (
        RelayKeepS3Protocol              uint32 = 120
        RelaySkipCheckoutHoldersProtocol uint32 = 121
        RelayProtocolVersion             uint32 = RelaySkipCheckoutHoldersProtocol
    )

In `go/internal/core/worker_suspend.go`:

    type SuspendCapture struct {
        Operation           string   `json:"operation"`
        Checkout            string   `json:"checkout"`
        ChildSessions       []string `json:"child_sessions"`
        SkipCheckoutHolders bool     `json:"skip_checkout_holders,omitempty"`
    }

    func ValidateCaptureAcceptance(root string, capture *SuspendCapture) (AcceptedSuspend, error)
    func ValidateAcceptedScope(root, operation, checkout string, childSessions []string, requireScoped bool) (AcceptedSuspend, error)

In `go/internal/core/state_source_cut_machine.go`:

    func SourceCutMachineRequiredProtocol(quotaMove, mirrorSuspend, idleOnly, skipCheckoutHolders bool) (uint32, bool)

In `go/internal/worker/worker_stop_suspension_darwin_lsof.go` (`//go:build linux || darwin`):

    func parseDarwinLsofHolders(stdout []byte) ([]string, error)
    func classifyDarwinLsofHolders(checkout string, exitCode int, stdout, stderr []byte) ([]string, error)

In `go/internal/controller/controller_lifecycle_origin_delta.go`:

    func originDeltaSuspendLoad(controller *Controller, sessionID string, executor core.CommandExecutor) (originDeltaSuspend, error)
    func (o *originDeltaSuspend) accept(executor core.CommandExecutor, parked bool, allowSkipHolders bool) error
    func (o *originDeltaSuspend) reconcileAcceptancePolicy(executor core.CommandExecutor, previousState core.SessionState, allowSkipHolders bool) error

## Revision Notes

- 2026-12-15 (post-Oracle review): Simplified wire design from four copies (`SuspendCapture`, `SuspendRequest`, `RelayRequestRequestQuiesce`, `--skip-checkout-holders` CLI flag) to acceptance-only (`core.SuspendCapture` read once via `ValidateAcceptedScope`/`ValidateCaptureAcceptance`), eliminating dead quota-Move RPC plumbing and keeping the daemon-to-worker CLI contract unchanged. Narrowed fresh permissive acceptance to `owningSuspend` (excluding temporary Restart stops and Move) and added fail-closed stale-acceptance reconciliation so a failed attached Suspend cannot authorize a later Move to skip holders. Removed `processTableLookup` re-filtering from Darwin `lsof` parsing (which risked dropping holders on `EPERM` and broke Windows builds via `processEntry`), added `//go:build linux || darwin`, used `bytes.Split` and `core.LossyUTF8`, and failed closed on non-empty stderr with zero holders for both exit 0 and exit 1. Documented cross-target resume, concurrent-writer degradation, macOS no-subreaper, and pre-existing unscoped `CheckpointOnly` Move-recovery caveats, fixed E2E CLI invocations (`--instance`, `--case`, `GOFLAGS=-tags=mjtesthooks`), and trimmed tests to match `AGENTS.md` ("Which tests to add").
