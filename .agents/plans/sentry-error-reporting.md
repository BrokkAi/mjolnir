# Report Mjolnir crashes and real failures to the developers through Sentry

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. It follows `.agents/PLANS.md` in the repository root and must be maintained in accordance with that file.


## Purpose / Big Picture

Today a Mjolnir crash or a failed session operation is visible only on the machine where it happened, in a log file nobody reads unless something is visibly broken. The developers learn about a defect only when a user notices it and files an issue. After this plan, the Mjolnir daemon reports two kinds of event to a Sentry project the developers watch: crashes of the daemon or of a session worker, and log records at level ERROR, which by project policy mean "a failure that needs a person". Sentry is a hosted error-tracking service: it receives small JSON events over HTTPS, groups repeats of the same failure into one issue, and shows how often each happens and in which release.

An event contains only facts that come from Mjolnir's own binary or from fixed lists in its source. For an ERROR record that is the function, file name and line of the log call, a failure class from a fixed list (such as "file not found", "permission denied", "no space left", "cancelled"), and a few named values checked against fixed lists (operation kind, harness kind, target kind). For a crash it is a category from a fixed list (such as "nil pointer dereference" or "concurrent map writes"). Both carry the release, operating system and processor architecture. An event never carries a log message, error text, file paths, host names, user names, repository names, prompts, transcripts, numbers from the user's data, the text of a panic or a stack trace. A developer learns "this call site failed this many times in this release, with this class of error", and asks the user for details through the bug-report skill when that is not enough; the full local log and crash file stay on the user's machine.

Every event is first written to a file in the user's data directory, so a user can read exactly what was or will be sent. Collection is off unless `[telemetry] enabled = true` is set in `config.toml` (whether that becomes the default is the owner's decision, see Decision Log), and is always off when the `DO_NOT_TRACK` or `CI` environment variable is set. Uploading additionally needs a release or checkout build running the default instance.

You can see it working at the end of Milestone 3: on a test instance with telemetry enabled, a crash file left by a previous daemon produces one JSON event under `<data dir>/telemetry/local/` that holds the crash category and none of the crash text. At the end of Milestone 5 a development build pointed at a local fake Sentry server sends such a file, and the file moves to `telemetry/sent/`.


## Progress

- [x] (2026-12-11 18:00Z) Research: crash capture paths, settings and build identity, the sentry-go SDK, lifecycle outcome ownership, and an audit of all ERROR log calls (`.agents/docs/error-audit-2026-12.md`).
- [x] (2026-12-11 19:30Z) Oracle review of the first draft (verdict: rework). Lifecycle outcome ownership moved to `.agents/plans/1989-lifecycle-outcome-owner.md`.
- [x] (2026-12-11 20:30Z) Oracle review of the second draft (telemetry: rework privacy and crash consumption); applied.
- [x] (2026-12-11 21:00Z) Oracle review of the third draft: approve with one required change (upload consent across an opt-out cycle); applied with a consent generation.
- [x] (2026-12-11 23:30Z) Milestone 1: every ERROR call that runs in the daemon follows the logging policy (d6ad51594, 3a11149b2). Decisions per site are in `.agents/docs/error-audit-2026-12.md`. Sites that repeat because of a retry or panic-restart loop keep their level; each loop has its own issue, #2070 through #2081, named in the audit row. Worker and dashboard sites are in #2069. Lifecycle outcome lines were settled by #1989.
- [x] (2026-12-12 11:28Z) Milestone 2: daemon and worker crashes are written to files with a Mjolnir header, found once, and logged once (aa45aea93 through the commit that records this). `-trimpath` moved to #2082 (see Decision Log). The daemon's crash file and scan are in `go/internal/daemon/daemon_crash.go`. Each worker attempt writes `worker-crash-<attempt>.txt` (`go/internal/worker/worker_crash.go`); the daemon reads, acknowledges and logs earlier attempts' crashes on every attachment through relay protocol 119 (`go/internal/worker/relay_crash_reports.go`, `reportWorkerCrashes` in `go/internal/sessionruntime/session_manager_standalone.go`), replacing the take in dead-worker recovery (Decision Log, 2026-12-12). The Windows and macOS runs wait for the nightly lanes.
- [x] (2026-12-12 23:23Z) Milestone 3: the daemon writes events in the fixed schema to a local spool (no network). Types in `go/internal/telemetry/event.go`; decision and consent in `decision.go`; log events in `handler.go`; crash events in `crash_event.go`; the spool in `spool.go`; wiring at daemon start in `go/internal/daemon/daemon_process_run.go` and in `go/internal/client/logging.go`. The `[telemetry]` setting defaults to off. See the Decision Log for changes from this plan's first text. Pushed to master on 2026-12-13 as 2583140c7 after 13 review rounds; the spool became a single writer in round 12 (Decision Log). ca8db1ab9 then regenerated the settings-root golden, which this milestone's Telemetry setting had changed and which no local run had covered.
- [x] (2026-12-29) #2039 Worker ERROR records reach the daemon spool on managed attachment.
- [ ] Milestone 4: pilot on the owner's install, local only, and count a day of events (needs the owner's approval).
- [ ] Milestone 5: the daemon uploads spooled events to Sentry (needs the DSN, the default decision and approval of the first upload).
- [x] (2026-12-11 21:15Z) Filed follow-up issues: worker ERROR records (#2039); TUI and CLI crashes (#2040); a status surface showing the telemetry decision (#2041); crash stack frames checked against the crashing build's own symbols (#2042).
- [x] (2026-12-29) #2040: dashboard and CLI crashes are captured and handed to the daemon (`go/internal/client/crash_capture.go`, `go/internal/telemetry/client_crash.go`, route `POST /api/v1/telemetry/client-crash`). See the Decision Log.


## Surprises & Discoveries

- Observation: the sentry-go SDK sends more than asked unless each default is turned off. An empty `Dsn` falls back to `SENTRY_DSN`; every event gets the host name as `server_name`; default integrations attach the module list and runtime details; with no release set it reads a dozen CI variables and runs `git describe`. Its `Flush` is not a per-event receipt, and its queue is memory only.
  Evidence: sentry-go v0.50.1 source, `client.go` `NewClient` and `prepareEvent`, `util.go` `defaultRelease`, `integrations.go`, `transport.go`.

- Observation: 124 of the roughly 141 production ERROR calls can carry private data, almost all through the `error` attribute. A value that merely looks like an identifier can still be a host name, account or token, and a number can be an ID or address.
  Evidence: `.agents/docs/error-audit-2026-12.md`; oracle review.

- Observation: a record's message is not guaranteed constant by the lint rule: `slog.NewRecord(t, slog.LevelError, text, pc)` passed straight to a handler is valid code that sloglint does not check, and `Record.PC` can be zero.
  Evidence: oracle review; `go/.golangci.yml:15-24` (sloglint checks recognised logging calls).

- Observation: a crash dump's function and file names are spelled by text the runtime printed, which can include a panic value written to look like frames, and a truncated or older-build dump cannot be checked against the build that crashed without its symbol table.
  Evidence: oracle review; Go 1.27.4 `runtime/panic.go` prints the panic value as-is.

- Observation: a detached or systemd-started daemon's standard error already goes to `<data dir>/daemon.log`, a file shared by every launch. Nothing calls `runtime/debug.SetCrashOutput` or sets `GOTRACEBACK`.
  Evidence: `go/internal/cli/daemon.go` (SpawnDetached opens `daemon.log`; the systemd unit sets `StandardError=append:`); `go/internal/cli/daemon_container.go:1054-1081`.

- Observation: a daemon releases store ownership when `RunDaemonProcess` returns, before its process exits, so the next owner can start while the previous process is still alive for a few milliseconds.
  Evidence: `go/internal/daemon/daemon_process_run.go:204,234-263`, `go/internal/cli/main.go:763-776`.

- Observation: `SetCrashOutput` duplicates the file descriptor close-on-exec, so a worker that re-executes itself for login must register again.
  Evidence: Go 1.27.4 `runtime/debug/stack.go:39-81`; `go/internal/workerbin/main_unix.go:24-57`.

- Observation: for an unrecovered panic, Go prints only the panicking goroutine by default; runtime throws and a scheduler deadlock print all goroutines; SIGQUIT and SIGABRT dumps also reach the crash file. The `fatal error: ...` heading is printed before the runtime starts copying output to the crash file, so it may be missing from the file. This needs confirming by test.
  Evidence: Go 1.27.4 `runtime/extern.go:246-256`, `runtime/panic.go:1235-1274,1436-1453,1583-1610`, `runtime/runtime.go:225-242`, `runtime/signal_unix.go:729-781`.

- Observation: log pruning considers only names starting `mj-` and ending `.log`, and runs in every process before store ownership (CLI, TUI and competing daemon candidates too). On Windows, files are created with the directory's inherited access rights; no helper sets owner-only rights.
  Evidence: `go/internal/client/logging.go:317-335,722-812`; `go/internal/core/confined_path_windows.go:58-65`.

- Observation: no per-attempt worker identity exists; session ID, PID and build ID do not tell retries apart. The existing Windows exit-record reader uses PowerShell, which new Windows target operations must not use; the Windows worker binary is `<worker root>\hel.exe`.
  Evidence: `go/internal/core/worker_launch.go:287-314`, `go/internal/targets/targets_windows_worker.go:165-182`, `go/internal/workerstaging/worker_binary_windows_host.go:10-11`.

- Observation (confirmed in Milestone 2): when the runtime itself stops the process (concurrent map writes, all goroutines asleep), the crash file holds no `fatal error: ...` heading. It starts with a blank line and then `goroutine `, so these crashes all get the category `fatal/no_heading`; the `fatal/<slug>` rows of the table match only if a later Go version writes the heading to the file. Panics keep their `panic: ` line, and SIGQUIT dumps keep their `SIGQUIT: quit` line.
  Evidence: `TestCrashFiles` in `go/internal/telemetry/crash_test.go`, Linux, Go 1.27.4: seen for both, then the map case was deleted because it may never crash with `GOMAXPROCS=1` (review round 3); the `deadlock` case kept the throw path covered until CI showed that under the race detector the runtime never reports the deadlock, so the helper hung (Go run 48975136117 on 426198429). A stack overflow (`debug.SetMaxStack`) now covers the throw path in both builds; its file starts at `runtime stack:`, which also maps to `fatal/no_heading`.

- Observation: a binary built with `-trimpath` records no `-ldflags` in its build information; `go version -m` lists `-trimpath=true` instead.
  Evidence: a two-line program built with and without `-trimpath -ldflags='-X main.v=hi'` (Go 1.27.4); `go/scripts/package-release.sh` `check_release_identity` reads that setting.

- Observation: a test binary has no version-control build data, so `NewCrashHeader` in a test gives an empty revision; the helper-program tests write their own header.
  Evidence: `go/internal/telemetry/crash_test.go`.


## Decision Log

- Decision: the daemon is the only process that uploads.
  Rationale: one owner for the opt-out and for the network connection; workers run on targets whose network and settings the daemon does not control, and the daemon already reads worker state during recovery.
  Date/Author: 2026-12-11, planning session.

- Decision: events use a closed schema whose every value comes from Mjolnir's own binary (function, file and line resolved from the record's program counter) or is checked against a fixed list in the telemetry package (failure classes, field values, crash categories, operating systems, architectures, version and revision formats). Anything else is dropped entirely, not replaced by a marker.
  Rationale: oracle reviews: identifier-shaped strings and numbers can carry private data; a withheld marker next to an arbitrary key can disclose the key; a lint rule cannot prove a record's message was constant; an open interface returning two strings is not a closed vocabulary.
  Date/Author: 2026-12-11, revised after the second oracle review.

- Decision: log events carry no message. Their title and grouping key are the call site: package, function, file name and line.
  Rationale: the call site is resolved by the Go runtime from the program counter and cannot carry user data; developers read the message in the source of the reported release. This is simpler than a registry of reviewed titles, which can be added later if titles matter.
  Date/Author: 2026-12-11, after the second oracle review.

- Decision: crash events in version 1 carry only a category from a fixed list, no stack frames. Checking frames against the crashing build's symbols is a follow-up.
  Rationale: frame text cannot be trusted without that check (Surprises), and the owner can accept coarser grouping at first; the local crash file keeps the full trace for bug reports.
  Date/Author: 2026-12-11, after the second oracle review.

- Decision: crash files start with one header line Mjolnir writes before registering the file with the runtime: the crashing process's version, revision, channel, operating system, architecture and launch identity, and where its report may go (`capture`: off, local or upload) as decided when the file was created. A file whose only content is the header holds no crash. Every header field is checked against its fixed list or format before use.
  Rationale: a Windows worker can crash under an older build and be reported by a newer Linux daemon, so the event must describe the process that crashed; recording the permitted destination at capture means a crash captured during a local-only pilot can never be uploaded by a later build.
  Date/Author: 2026-12-11, revised after the second oracle review.

- Decision: an event's destination is the more restrictive of the capture-time destination and the current decision: off if either is off, local if either is local, upload only if both are upload.
  Rationale: consent to measure locally is not consent to upload, and turning collection off must not be undone by evidence collected earlier.
  Date/Author: 2026-12-11, after the second oracle review.

- Decision: upload consent has a generation: a random value the daemon keeps in `<data dir>/telemetry/consent` while uploading is on and deletes whenever it starts with uploading off, so the next opt-in creates a new one. Crash headers record the generation they were captured under, and a crash is uploaded only when its generation equals the current one; otherwise it goes at most to `local/`.
  Rationale: a worker outlives daemon restarts and keeps the consent it was launched with; without a generation, a worker launched while uploading was on could crash while it is off and be uploaded after the user opts in again (oracle, third review). The generation makes every opt-out invalidate earlier consent without the daemon having to reach workers.
  Date/Author: 2026-12-11, after the third oracle review.

- Decision: two gates. Collecting needs `[telemetry] enabled`, no `DO_NOT_TRACK`, no `CI`, and a readable configuration. Uploading needs collecting plus a destination: the compiled DSN for a release or checkout build on the default instance, or `MJ_TELEMETRY_DSN` for a development build. Events without upload go to `telemetry/local/`, which the sender never reads; with upload they go to `telemetry/pending/`. Starting with collection off deletes the files in `pending/`.
  Rationale: tests and the owner's pilot must be able to collect on development builds and named instances with no path to upload.
  Date/Author: 2026-12-11, after the first oracle review.

- Decision: only the daemon that owns the store handles crash files: it finds unhandled ones once, writes each one's event, marks the file handled by renaming it, and logs it after the rename; it prunes handled files. The shared log pruner never touches crash files.
  Rationale: the shared pruner runs before ownership in every process and cannot know whether a crash was handled; a rename after the event write makes repeated discovery safe across a daemon death and stops the same crash being logged at every restart.
  Date/Author: 2026-12-11, after the second oracle review.

- Decision: a small sender written for Mjolnir, not the sentry-go SDK.
  Rationale: Mjolnir builds each event itself and needs a per-event durable receipt (the spool file moves only after Sentry accepted it); the SDK's transport is memory-only, its `Flush` is not a receipt, and its defaults attach host names and environment data. The envelope protocol needed is one POST with three JSON lines; the plan specifies it and its rate-limit rules.
  Date/Author: 2026-12-11, confirmed by both oracle reviews.

- Decision: ERROR events reach the spool through an unbounded in-memory queue drained by one writer goroutine, and are best effort until written; crash events are written synchronously before the crash file is marked handled.
  Rationale: logging callers can hold daemon locks, so they must not wait on disk writes; the existing log writer already uses an unbounded queue (`go/internal/client/logging.go:113-125,178-190`). A lossy bounded queue would be a speculative cap.
  Date/Author: 2026-12-11, after the first oracle review.

- Decision: build in stages with no network until Milestone 5. Milestones 1 and 2 improve local logs and crash files on their own. Milestone 4 measures real volume locally.
  Rationale: the earlier volume estimate predates the logging policy; the real number decides between Sentry's free tier and a paid plan.
  Date/Author: 2026-12-11, planning session.

- Decision: lifecycle outcome ownership (#1989) is a separate plan and does not gate this one.
  Rationale: it improves coverage (real lifecycle failures become ERROR) but the reporting machinery does not depend on it.
  Date/Author: 2026-12-11, after the first oracle review.

- Decision: crash files on Windows get the same treatment as log files there: created in the data or worker root and inheriting its access rights.
  Rationale: logs already hold the same kind of data and follow that policy; Windows follows the Linux policy and differs only in steps.
  Date/Author: 2026-12-11, planning session.

- Decision: accepted gaps, documented for users: crashes before a daemon has owned the store, finished any interrupted config rename and read its configuration at start (its crash header needs the telemetry decision, so the crash file is created after that), or before a worker owns its root and has read its launch configuration; a crash in the last moments of a daemon's exit after it released the store; SIGKILL, power loss and other deaths without a Go trace; worker crashes in a worker root that no later worker runs from (for example, the target is gone or the session is destroyed), or whose later workers the daemon attaches to only for lifecycle operations and never as the session's managed connection; ERROR events still in the in-memory queue when the daemon stops or dies, including the error that ends a daemon run, which is logged after the spool's writer has stopped and stays in the local log only (a flush at exit was tried in Milestone 3 review and removed: the replacement daemon waits for the old process, so a disk write there could delay a stop or an upgrade).
  Rationale: closing these needs machinery out of proportion to their frequency.
  Date/Author: 2026-12-11, after the oracle reviews.

- Decision: out of scope, each with a follow-up issue: ERROR records written by workers; TUI and CLI crashes; a status surface (`mj doctor` or `mj daemon status`) showing the daemon's telemetry decision; crash stack frames checked against the crashing build's symbols.
  Rationale: worker records need a relay protocol change; TUI and CLI crashes happen on the client's machine, which is not the daemon's when it runs over SSH or in a container; a status surface must query the daemon and is an API change (until then the daemon logs its decision at start).
  Date/Author: 2026-12-11, after the oracle reviews.

- Decision: release and install builds use `-trimpath`.
  Rationale: without it local crash files and logs carry the absolute path of the build checkout, under the user's home directory for `scripts/install.sh`. Nothing in an event depends on it.
  Date/Author: 2026-12-11, planning session.

- Decision: `-trimpath` leaves Milestone 2 and is tracked in #2082.
  Rationale: with `-trimpath`, Go leaves `-ldflags` out of the binary's build information, and release packaging's `check_release_identity` (`go/scripts/package-release.sh`) reads that setting to confirm the release channel and daemon image. Searching the binary for the stamped image instead could not confirm the channel on its own and ignored `MJ_DAEMON_IMAGE` (review rounds 2 and 3). The owner chose to ship the crash work first. Until #2082, crash files from checkout installs carry the build checkout's path; nothing sent anywhere depends on it.
  Date/Author: 2026-12-12, owner, at the Milestone 2 review check-in.

- Decision: `OpenCrashFile` has two modes, a new file (exclusive creation with a header) and append after a re-exec; there is no truncate mode. A worker at a fresh start renames a `worker-crash.txt` that holds a crash to `worker-crash.previous.txt` and deletes one that holds only a header, then creates a new file.
  Rationale: one creation rule for the daemon and the worker; a rename is simpler than copying and truncating and leaves the same evidence.
  Date/Author: 2026-12-11, Milestone 2.

- Decision: `telemetry.DoNotReport()`, and the worker's reading of `MJ_TELEMETRY_CAPTURE` and `MJ_TELEMETRY_CONSENT`, move to Milestone 3. Until then every crash header says `capture: off` with an empty consent.
  Rationale: each arrives with the code that uses it: the handler that skips marked records, and the daemon that sets the variables.
  Date/Author: 2026-12-11, Milestone 2.

- Decision: a crash is marked reported before it is logged. The daemon renames a previous daemon's crash file to `.crash.handled` and then logs it. Recovery reads a dead worker's crash file with a command that also retires it (a crash replaces `worker-crash.previous.txt`; a header-only file is deleted), and logs right after. A sample holds a crash when anything follows its header line; `telemetry.CrashCategory` and the Unix take command apply that one rule. This replaces "the daemon does not change the remote file" and "log once the dead worker's fate is decided".
  Rationale: code review found that logging first repeats the line whenever the mark fails or recovery runs again for the same death (full disk, a retried restart, a missing workspace after a daemon restart), and that logging only after a successful restart loses the crash when a replacement starts and the restart still reports an error. Taking the file first makes each crash logged at most once without daemon memory; the cost is a line lost if the daemon dies between the mark and the log, with the crash still on disk.
  Date/Author: 2026-12-12, Milestone 2 review.

- Decision: the worker that next runs on a root reports its predecessors' crashes when the daemon attaches to it. Each attempt writes `worker-crash-<attempt>.txt`, and no worker touches another attempt's file when it starts. The daemon reads and acknowledges through the relay request `crash_reports` (protocol 119), and logs only the attempts that the worker says this call acknowledged. The take in dead-worker recovery is removed, with the Unix take command, the Windows `take-crash-file` subcommand and `telemetry.TakeCrashFile`. This replaces what the decisions on the two `OpenCrashFile` modes and on marking a crash reported before logging it say about a worker's fresh start and about recovery.
  Rationale: review round 6 found that restarting an unresponsive worker starts a replacement without the take. The oracle confirmed five more paths that start a worker on the same root without passing through dead-worker recovery: pending restarts, resume repair, move recovery, idle upgrade and explicit replacement. All of them, and a daemon restart, end in an attachment through `connectStandaloneInner`, so one call site there covers them. The worker owns its root, so it handles the files in its own process on every platform, with no shell command and no Windows variant. A file name per attempt keys each crash by the attempt that wrote it, so Milestone 3 can derive the event ID from it. Because the worker's rename decides, two attachments at once cannot log one crash twice. Protocol 119 keeps the request away from older workers; an older daemon never asks, and the files wait for a newer one.
  Date/Author: 2026-12-12, owner, at the second Milestone 2 review check-in.

- Decision: the crash reports are read in pages with a cursor. Each page holds as many reports as fit in one relay frame, and the daemon moves the cursor past each page whether or not its acknowledgements succeeded.
  Rationale: review round 9 found that one reply holding every unreported crash exceeds the relay's 8 MiB frame after about 1,800 crashes with no successful attachment; the worker then drops the connection, the attachment fails, and every retry meets the same backlog, so the session could never attach. A cursor rather than stopping when a page acknowledges nothing (the oracle's condition) keeps a file that cannot be renamed from hiding the rest. The cost is that attaching waits while a large backlog drains.
  Date/Author: 2026-12-12, owner, at the third Milestone 2 review check-in.

- Decision: pending events live under their consent generation, `pending/<generation>/<event id>.json`, and the daemon deletes every other generation at start; the spool writer does not hold shutdown or upgrade admission.
  Rationale: log events carry no consent of their own, so an old daemon's writer finishing after its successor discarded pending (collection turned off) could leave an event that a later uploading daemon would send. Waiting for the writer at shutdown would let a stalled disk delay daemon handoff. With generations, a late write can only land in a generation that no consent will match again, because an opt-out deletes the consent file and the next opt-in creates a new one.
  Date/Author: 2026-12-13, Milestone 3 integration.

- Decision: telemetry never stops the daemon from starting. A consent file that cannot be written lowers the decision to collecting without upload; a spool that cannot be opened lowers it to no collection, and only a deliberate "off" discards unsent events.
  Rationale: AGENTS.md, never leave the user stuck; telemetry is optional and its failures are reported at WARN.
  Date/Author: 2026-12-13, Milestone 3 integration.

- Decision: the spool is pruned by the launch time of the oldest retained ordinary daemon log, which the shared log pruner's file names give, not by a log file's modification time. Archived crashed-daemon logs do not count: they have their own retention for diagnosis and can outlive many launches, so counting them would keep every newer event.
  Rationale: a retained log is modified after events are written, so its modification time deleted a fresh event on the next start (found by the integration test).
  Date/Author: 2026-12-13, Milestone 3 integration.

- Decision: the `operation` field list follows the exported lifecycle kinds (`wiretypes.RuntimeLifecycleKind`); the daemon's ERROR records that carry `operation` already use those names, and lifecycle failures carry `kind`, which is not reported. The settings reference is the embedded `go/internal/core/assets/skills/mj/references/configuration.md`; the docs page of that name is generated from it. Only the unnamed default instance can upload; an instance named `default` counts as named.
  Rationale: facts found while implementing; recorded so Milestone 5 does not rely on the first text.
  Date/Author: 2026-12-13, Milestone 3.

- Decision: two consent tests from the Tests paragraph are covered at unit level rather than with real processes: a daemon killed between WriteNow and the rename (`TestDaemonCrashScanAfterEventWritten`, the scan with real files and an event already written), and a worker recovered under a newer generation (`TestCrashEventBoundary/old_consent` and `TestConsentGeneration`). The end-to-end check uses a crash sample with a real nil-pointer trace in a real isolated daemon (`TestDaemonTelemetryCrashCollection`); `TestCrashFiles/nil` proves a real panic writes that format.
  Rationale: the process-level versions need failpoint and worker-restart harness work out of proportion to what they add over these.
  Date/Author: 2026-12-13, Milestone 3.

- Decision: the worker takes its capture level and consent from `MJ_TELEMETRY_CAPTURE` and `MJ_TELEMETRY_CONSENT` in its launch configuration's existing `target_environment` map, removes them from both environment maps before anything builds a harness, bridge or reload environment, and creates its crash file at the first read of that configuration after it owns its root. Neither value is ever set in the worker's process environment by the daemon.
  Rationale: review round 3 found that the worker wrote its header before it saw these values (production starts pass the configuration by path, and Windows never re-executes), so every worker header said `off`, and that values in the generic environment maps reached the harness. New top-level fields would fail older running workers, whose configuration decoding rejects unknown fields; the existing map is accepted by them. Older workers that are still running until their idle replacement pass the two values to their harness; they are not secrets, and those workers do not record them. Creating the crash file at the first configuration read moves the start of worker capture after root preparation and the startup record.
  Date/Author: 2026-12-13, owner (at the Milestone 3 round 3 check-in), Milestone 3.

- Decision: the config loader returns defaults only for a missing file and reports any other read error. The daemon then reports an unreadable configuration instead of starting with default settings, and its telemetry decision treats the error as 'collect nothing this run' while keeping the consent and the unsent events.
  Rationale: review round 6 found that every failure to inspect the file returned defaults, so an opted-in daemon read a temporarily inaccessible configuration as a deliberate opt-out, retired its consent and deleted unsent events. One read decides for the daemon and for telemetry, so the two cannot disagree; starting quietly with defaults also ignored the user's real settings, which the 'fail visibly' rule forbids.
  Date/Author: 2026-12-13, owner, at the second Milestone 3 review check-in.

- Decision: a crash's event is written before the crash is retired. When the write fails, the daemon leaves its crash file for the next scan and the worker report is not acknowledged for that attempt (it is reported at the next attachment); a crash that deliberately has no event (collection off, a signal, a header that fails its checks) is retired as before. This replaces the round 4 choice to retire after a failed write.
  Rationale: retiring after a failed write lost the event for good for an opted-in user. The round 4 reason, that crash logging should not depend on the spool, does not hold for the likely cause, a full disk, which also stops the daemon's log; and the spool's own warning reports the failed write.
  Date/Author: 2026-12-13, owner, at the second Milestone 3 review check-in.

- Decision: the spool warns about a failed write once per destination and cause (the error's kind, not its text, which names each event's file) until a write to that destination publishes again.
  Rationale: on a full disk every daemon ERROR added a second, identical warning.
  Date/Author: 2026-12-13, Milestone 3 review.

- Decision: a start whose configuration cannot be read or whose spool cannot be opened marks the decision Unavailable, and crash ingestion then keeps crashes (the daemon's file stays, a worker's report is not acknowledged) exactly as after a failed write; only a deliberate off (the setting, DO_NOT_TRACK, CI) retires a crash without an event. The daemon reads its configuration once at start, after any interrupted config rename is finished, and both the telemetry decision and the runtime use that one snapshot.
  Rationale: review round 7 found that an operational failure was treated as an opt-out, losing crashes, and that two reads of config.toml at start could disagree after a settings save between them.
  Date/Author: 2026-12-13, Milestone 3 review.

- Decision: the daemon prunes `.crash.handled` files to `client.RetainedLogs`, the count the shared log pruner keeps, exported for this; the daemon's crash file is named from the launch key it reads from its own log file name.
  Rationale: one owner for the retention count and for the launch key.
  Date/Author: 2026-12-11, Milestone 2.

- Decision: only the session actor's managed attachment reports worker crashes; the connections that lifecycle operations open for themselves (checkpoint barrier, Move, recovery scan, readiness) do not. The managed attachment reads only the first page of crash reports. When that page has reports, a background task that the actor runs and cancels takes them over with a relay connection of its own; it writes the events, acknowledges them, logs them and reads the later pages, and the attachment returns at once. A cancelled task leaves its reports for the next managed attachment. An attachment that finds reports while an earlier task is running cancels that task and starts its own, and nothing waits for a cancelled task, not even actor shutdown or daemon handoff: a spool write cannot be interrupted, so a cancelled task stops waiting for the spool writer and closes its connection, and the reports stay on the worker until acknowledged. Sending an acknowledgement is the point of no return: a task finishes that call, which the relay client's call timeout bounds, and logs what it acknowledged even when cancelled meanwhile. The overlap is safe because the spool publishes each event ID once and the worker's acknowledgement decides which call logs a crash (round 10 review). This replaces "reports its predecessors' crashes when the daemon attaches to it" in the protocol 119 decision.
  Rationale: neither the attach path nor a lifecycle operation may wait on a spool write, and the lifecycle callers have no per-session owner to run the task; write-before-acknowledge and paging are unchanged. The user chose this over declining the round 9 finding.
  Date/Author: 2026-12-13, Milestone 3 review round 9 check-in.

- Decision: after startup, the spool has one writer, the goroutine running `Spool.Run`, and no lock. Crash events reach it through an unbuffered channel with a one-slot reply, served between queued log events; `WriteActive(ctx, ...)` stops waiting when its caller is cancelled or the writer's lifetime ends, and the writer can still deliver its result after the caller has gone. `StartSpool` starts the writer and publishes the active spool in one step. `Prune` and `DiscardPending` run only at startup, before the writer starts. Milestone 5's sender moves files to `sent/` and `rejected/` through the same writer.
  Rationale: with a lock, every reconnect during a disk stall left one more goroutine waiting for it, and the crash-reporting task needed a goroutine per write to stay cancellable. With one writer, a stall leaves only the writer stuck, and a cancelled task leaves nothing behind. A cancellable lock would have kept both the per-write goroutine and two kinds of writer sharing a lock. Log events keep the queue; their IDs are random, so they need no merging. The oracle agreed, with two conditions that the design meets: crash requests are served between log events, and every wait also ends with the writer's lifetime.
  Date/Author: 2026-12-13, the user, Milestone 3 review round 12 check-in.


- Decision: a dashboard or CLI process registers a crash file with capture off at start, named `mj-<tui|cli>-<pid>-<start time>-<launch>.crash` in its logs directory, and keeps it open for the process. A policy belongs to one daemon start, so the process keeps one observation: the daemon start (per-start instance ID, plus the SSH forward) whose policy capture follows, pending while its attempt asks or applied once capture follows the answer. A successful typed `Identity` (after any upgrade refusal, so control-protocol commands count too, but discovery probes do not) for a start already applied, or pending through the same forward, does nothing. A new forward to a pending start replaces its attempt. A different start first returns the runtime to the off file under the owner's lock, so no crash is captured under the previous start's policy while the new one is asked, then cancels the old attempt and starts a new one. The attempt asks that daemon's HTTP API for its capture level and consent generation, registers a fresh file for local or upload, and hands over crash files of client processes proven dead (`WorkerIdentity.IsAlive`) in one best-effort pass. Only the current attempt of a running process can apply an answer; that check is made under the owner's lock. Only the daemon's own answer stands for its start: a 4xx (an older daemon without the route) or a decision unavailable at start leaves capture off for it, while a missing endpoint, a transport error, a 5xx (an SSH forward answers 502 when it cannot reach the daemon) or a file that could not be created or registered leaves the start unanswered, so the next `Identity` asks again; there is no retry loop or timer. Only a normal exit and `DO_NOT_TRACK`/`CI` end the observations for the process. The policy carries a digest of the daemon's stable store instance ID, which the header records; a crash is sent to, or declined by, only the daemon with that ID, so switching daemons leaves earlier files untouched. The telemetry requests omit the `SSH_AUTH_SOCK` path header, so no local path crosses to the daemon. A normal exit, including a command that ends with a nonzero status such as a failed login, stops capture and removes the process's files; the executable is hashed before a policy file is created, so an exit during the hash leaves no file. A forced exit, an exec handover, the Windows continuation of an upgraded build or `SIGKILL` can leave a header-only file, which the next connected run's scan removes. The client verifies frames against its own executable and sends only build fields, capture, consent, category and verified frames; the daemon checks every field, builds the event with the daemon and worker code and writes it with `WriteActive` before answering. The client retires a file only after the daemon recorded or deliberately discarded it.
  Rationale: the daemon stays the only owner of the decision, consent and spool, and in SSH and container placements the client's configuration is not the daemon's, so the client cannot decide for itself; the client's machine is the only one with its executable. A crash before the first connection, or in a command that never connects, had no daemon policy when it happened and stays a local diagnostic, as the capture-time rule requires. The task never starts or waits for a daemon and no exit waits for it, so delivery is best effort and a later connected run retries.
  Date/Author: 2026-12-29, #2040.

- Decision: #2039 stages closed worker log reports under the owned root with launch-time capture and consent. On every managed attachment of a protocol 134 worker, the background task that drains crashes reads log pages on its own connection and acknowledges durable or deliberately discarded reports; the attachment itself never reads them, so a slow read cannot fail it. The daemon validates syntax and vocabularies and trusts the worker's PC-derived site as it trusts client-verified crash frames. A forged but well-formed identifier cannot be detected.
  Rationale: the worker knows its own build and call site. Independent relay I/O keeps backlog reads off the writer and the daemon remains the sole owner of upload consent.
  Date/Author: 2026-12-29, #2039.

## Outcomes & Retrospective

Nothing implemented yet.


## Context and Orientation

Mjolnir is the Go program under `go/`. `mj` (`go/cmd/mj`) is the command-line client, the terminal dashboard (TUI) and, started as `mj daemon-run`, the daemon: the long-running control process in `go/internal/daemon` over `go/internal/controller`, which owns the SQLite store, sessions and their lifecycle operations, and serves the HTTP API and web viewer. `mj-worker` (`go/cmd/mj-worker`, `go/internal/worker`) runs one per session on the session's target and runs the coding agent. A target is where a session runs: the local machine, a local container, an SSH host, an EC2 host or a Windows host. A worker root is the directory on the target holding a worker's log, exit record and state. On Windows targets the worker binary is `<worker root>\hel.exe`.

An instance is an isolated Mjolnir installation chosen with `mj --instance <name>`; the default instance holds the user's real sessions, and tests always use a named one. A development build is one made by `go/scripts/build.sh`, which writes a `.mj-development-build` marker directory beside the binary; `core.IsDevelopmentBuild()` (`go/internal/core/config_loading.go:613-651`) detects it from the executable's location, and such builds refuse the default instance. `scripts/install.sh` builds from a checkout through `scripts/lib/build.sh` without the marker and without the release channel; the release workflow (`.github/workflows/release.yml`) sets `MJ_BUILD_CHANNEL=release`. `go/internal/buildid/buildid.go:31-47,156-198` holds the version, revision and channel stamped with `-ldflags -X`.

Logging. Every process logs through `log/slog` into the handler from `logfmt.NewTracingHandler` (`go/internal/logfmt/logging.go:43`). The daemon, CLI and TUI install it in `go/internal/client/logging.go` (around 330-360), which writes through an unbounded asynchronous queue (`reliableNonBlocking`, around 113-190); workers install theirs in `go/internal/workerbin/logging.go`. AGENTS.md "## Logging" says ERROR is a failure that needs a person, WARN is recovered or retried, expected conditions are never WARN or ERROR, messages are constant and keys snake_case. A slog record carries `PC`, the program counter of the log call (zero when unknown), from which `runtime.CallersFrames` gives the function, file and line from the running binary's own tables.

The audit of ERROR calls, `.agents/docs/error-audit-2026-12.md`, lists every production ERROR call with its process, a class (A fits the policy; B should be lower; C needs tracing) and flags for private data and repetition.

Daemon start. `runMain` (`go/internal/cli/main.go:739-768`) opens the structured log, named `mj-daemon-<UTC launch timestamp>-<pid>.<segment>.log` under `<data dir>/logs/`; the part before the segment is the launch key. `RunDaemonProcess` (`go/internal/daemon/daemon_process_run.go:180-217`) takes the store fence, checks launch admission, acquires the controller store guard (ownership), checks admission again at 205-216 and drops the fence at 217; ownership is held until the function returns. At 218-235 it reads the previous launch's sidecar and calls `reportUncleanPreviousDaemon` (`go/internal/daemon/daemon_previous_daemon.go:200`), which logs at WARN that the previous daemon ended uncleanly and renames its log to `.crashed.log`. The daemon's own standard error goes to `<data dir>/daemon.log` when detached or under systemd, to `/var/lib/mjolnir/daemon.log` in the daemon container, and to the terminal in the foreground.

Workers. On Unix targets a worker, after it owns its root, copies the old `worker.log` to `worker.previous.log`, truncates `worker.log` and points standard error at it (`go/internal/worker/worker_runtime_root_owner_unix.go` `PrepareStartup`, called from `go/internal/workerbin/main_unix.go:24-40`); a login bootstrap can re-execute the worker, which calls `PrepareStartup(true)` and appends (`main_unix.go:43-57`, `go/internal/workerbin/main.go:628-650,785-800`). Windows workers write `worker-launch-<id>.log` per start (`go/internal/workerbin/main_windows.go:60-100`). When the daemon finds a worker dead, recovery (`go/internal/sessionruntime/session_manager_recovery.go:77-105,318-365`, plan built in `go/internal/workerlaunch/worker_launch.go:834-894`) reads `worker-exit.json` with `WorkerExitRecordCommand` (`go/internal/workerstaging/worker_binary_process.go` around 344), a read-only shell command run on the target through `core.LocatorCommand`, before restarting. Other readers of the exit record (subagent park, `go/internal/controller/controller_subagent_park.go:864-874`; move settlement, `controller_move_session_settle.go:174`; startup probes) are not touched by this plan. The daemon passes settings to workers as environment variables at launch, as `workerstaging.ApplyJevSettings` (`go/internal/workerstaging/worker_binary_launch.go:143-165`) does with `MJ_JEV_DISABLED`.

Settings. `config.toml` sections are typed in `go/internal/core/config.go`: runtime `Config` (around 1594-1640), stored `storedConfig` (1679-1805), defaults in `DefaultConfig` (2266-2291), validation in `Config.Validate` (2601 onward). `JevConfig` (around 1022-1069) is the model for a new section. Settings screens read `go/internal/client/settings_schema.go`; the web settings page uses `go/internal/server/server_settings.go:308-361`; references are `go/internal/core/assets/skills/mj/references/configuration.md` and `docs/src/content/docs/configuration.md`. The daemon reads settings at start. `docs/src/content/docs/security.md:15-39` lists what leaves the machine today (update checks; Jev classifier requests, token-redacted by `core.RedactSecrets` in `go/internal/core/redact.go`).

Go crash output. `runtime/debug.SetCrashOutput(f, debug.CrashOptions{})` (Go 1.23 and later; this module uses Go 1.27.4) makes the runtime also write any fatal crash report to `f`. A typical file starts:

    panic: runtime error: invalid memory address or nil pointer dereference
    [signal SIGSEGV: segmentation violation code=0x1 addr=0x0 pc=0x4a1b2c]

    goroutine 42 [running]:
    github.com/BrokkAi/mjolnir/go/internal/daemon.(*RuntimeState).execute(0xc000123456, ...)

The text after `panic: ` is the panic value, arbitrary and possibly many lines long.

Sentry. A DSN looks like `https://<public key>@<host>/<project id>`; the key is public. Events are POSTed to `https://<host>/api/<project id>/envelope/`. Sentry sees the sending machine's IP address at the network level; a Sentry project can be set not to store IP addresses.


## Plan of Work

### Milestone 1: the daemon's ERROR records follow the policy

At the end of this milestone every ERROR call that runs in the daemon process has been checked against AGENTS.md "## Logging" and either kept or changed, and `.agents/docs/error-audit-2026-12.md` records the decision for each daemon site. Lifecycle sites are owned by `.agents/plans/1989-lifecycle-outcome-owner.md` and only marked here.

For each daemon, server and shared-library site in the audit with class B or C: find whether its error can be an expected cancellation (log at DEBUG when `errors.Is(err, core.ErrOperationCancelled)` or `errors.Is(err, context.Canceled)` and the cancellation was caused by shutdown, handoff or close), whether something retries it (WARN, saying what happens next), or whether it is a real failure nothing will retry (ERROR; a failure returned to a caller can still be ERROR when it needs a person). Known change: the optional profiler configuration (`go/internal/daemon/daemon_pprof.go:27,32`, WARN). For the possibly repeating sites (`daemon_mailbox_delivery.go:835`, `daemon_process_refresher.go:301`, `server_handlers.go:1493`, `daemon_state.go:1738`, `go/internal/store/database_startup.go:484`), read the scheduling code; if a site repeats for the same object, fix the retry (a backoff or a state change that ends it) rather than lowering the level. Where a kept ERROR would be more useful with an operation, harness or target kind, log it under the key `operation`, `harness` or `target_kind`; Milestone 3 reports those keys when their values are on its fixed lists.

Worker and CLI/TUI sites are not reported by this plan; their B items (for example the MCP monitor's one-second retries at `go/internal/worker/worker_runtime_util_mcp_monitor.go:293,425`, and import failures the dashboard shows, `go/internal/cli/dashboard_drains.go:812`) go into the worker and CLI follow-up issues.

Tests: one test per behavior change that is a tricky condition (a cancellation now at DEBUG, a retry now ending), driving the real code path; no tests for plain level changes.

### Milestone 2: crashes are written to files, found once and logged once

At the end of this milestone a daemon crash leaves `<data dir>/logs/mj-daemon-<launch key>.crash`; the next daemon start logs "previous daemon crashed" at ERROR once, naming the file and the crash category, and renames the file to `mj-daemon-<launch key>.crash.handled`. A worker crash leaves `worker-crash-<attempt>.txt` in the worker root, and the next time the daemon attaches to a worker on that root, it logs "session worker crashed" at ERROR with the category, whichever path started the new worker. Nothing is sent anywhere, and every header says `capture: off` until Milestone 3 supplies the decision.

Create package `go/internal/telemetry` now, with the crash-file pieces: the header type, `OpenCrashFile`, and `CrashCategory`. It is a new package because it is the single owner of everything that may leave the machine, a boundary that should be reviewable on its own; Milestone 3 adds the rest.

Header. Before registering a crash file with the runtime, the owning process writes one line: `mj-crash ` followed by compact JSON with `schema` (1), `process` (`daemon` or `worker`), `version`, `revision`, `channel` (`release`, `checkout` or `development`), `os`, `arch`, `launch` (the daemon's launch key, or the worker's attempt ID), `capture` (`off`, `local` or `upload`) and `consent` (the upload consent generation, 32 hex characters, empty unless `capture` is `upload`).

Categories. `CrashCategory(sample)` reads the header and the first line after it from at most the first 4 KiB of a file, and returns a category from this fixed table, or `unknown` when the sample has no complete first line or the line matches nothing: `panic: runtime error: ` followed by one of the runtime's messages (index out of range, slice bounds out of range, invalid memory address or nil pointer dereference, integer divide by zero, hash of unhashable type, makeslice: len out of range, makeslice: cap out of range, makechan: size out of range, negative shift amount, comparing uncomparable type) gives `runtime_error/<slug>`, any other runtime error `runtime_error/other`; any other `panic: ` line gives `panic`; `fatal error: ` followed by concurrent map writes, concurrent map read and map write, all goroutines are asleep, out of memory, stack overflow or unexpected signal gives `fatal/<slug>`, otherwise `fatal/other`; a first line starting `goroutine ` or `runtime stack:` (no heading) gives `fatal/no_heading`; a signal line such as `SIGQUIT: quit` or `SIGABRT: abort` gives `signal/<name>`. It also reports whether the file holds anything after the header.

Daemon. In `RunDaemonProcess`, right after the second admission check succeeds (`daemon_process_run.go` around 216, while ownership is held), create `<data dir>/logs/mj-daemon-<launch key>.crash` with exclusive creation (`O_CREATE|O_EXCL`, mode 0600), write the header, call `debug.SetCrashOutput(f, debug.CrashOptions{})`, and close `f` (the runtime keeps its own duplicate). If any step fails, log WARN and continue without crash capture. Then, still holding ownership and before `reportUncleanPreviousDaemon`, scan `logs/` for `mj-daemon-*.crash` files other than the current one. Delete those that hold only a header. This is safe because a daemon releases the store only when its run returns, never while a panic unwinds (Go writes the crash file after deferred calls run), so no successor scans before a crashed predecessor has exited; the worker keeps its root the same way. For each with content, take its category, rename it to `.crash.handled`, and only when the rename succeeded log "previous daemon crashed" at ERROR with `file`, `category` and `telemetry.DoNotReport()` (the crash event, added in Milestone 3, is its report); a failed rename is a WARN, and the next start tries again. Then delete the oldest `.crash.handled` files beyond the number of daemon logs the log pruner keeps. The shared log pruner in `go/internal/client/logging.go` is not changed; it already ignores these names.

Workers. At first root ownership (not on re-exec), the worker creates a random attempt ID and passes it to a login re-exec as the hidden argument `--worker-attempt`, not in the environment, which the harness and tools inherit (#2213). A process that is given no attempt ID creates `worker-crash-<attempt>.txt` in its root with `OpenCrashFile` (exclusive creation, then the header) and registers it with `SetCrashOutput`; a process given one by a login re-exec opens that attempt's file for append without a new header and registers it again. A worker launched with `--login-environment-ready` but no attempt, as some e2e scripts launch it, starts an attempt of its own. It does not touch other attempts' files when it starts. If any step fails, the worker logs WARN and runs without crash capture. From Milestone 3, the worker takes `capture` and `consent` from `MJ_TELEMETRY_CAPTURE` and `MJ_TELEMETRY_CONSENT`, which the daemon sets at worker launch the same way `ApplyJevSettings` sets `MJ_JEV_DISABLED`; when they are absent the worker writes `off` and an empty generation. On Windows the worker does the same in its startup (`main_windows.go`).

Report on attach. The daemon reports a worker's crash the next time it attaches to a worker on the same root, whichever path started that worker (dead-worker recovery, a restart of an unresponsive worker, a pending restart, resume repair, move recovery, idle upgrade or explicit replacement), and also after a daemon restart. Relay protocol 119 (`core.RelayCrashReportsProtocol`) adds the request `crash_reports`, which carries a list `acknowledge` of attempt IDs and a cursor `after`, the attempt of the last report the caller has seen. Its response holds `reports` (each an `attempt` and the first 4 KiB of that attempt's file as `sample`) and `acknowledged`. The worker handles the request in its own process on every platform. A call that acknowledges does only that: it renames each acknowledged attempt's file to `worker-crash.previous.txt`, replacing that file, and lists in `acknowledged` each attempt whose rename it performed; a file that is already gone is skipped, so nothing after a rename can fail the call. A call with an empty list looks, in name order, at the `worker-crash-*.txt` files of other attempts whose names sort after the cursor's: it deletes one that holds only a header (a clean exit) and returns one that holds a crash in `reports`, as many as fit in one relay frame (`core.MaxFrameBytes`, measured as the checkpoint pager measures its pages) and always at least one when any remain. 4 KiB is the sample `CrashCategory` reads; a dump with all goroutines can be megabytes. Every attachment of a session worker passes through `connectStandaloneInner` (`go/internal/sessionruntime/session_manager_standalone.go`). There, once the connection has succeeded and the worker negotiated protocol 119 or later, the daemon reads a page with the cursor empty. For each page that holds reports, it sends the request again acknowledging the page's attempts, logs "session worker crashed" at ERROR with `session_id` and `category` for each attempt the worker acknowledged, and moves the cursor to the page's last attempt; an empty page ends the loop. The cursor moves on even when no acknowledgement in a page succeeded, so a file that cannot be renamed never hides later ones, and it is read again at the next attachment. A failure the worker reports is logged at WARN and leaves the attachment as it was. When the connection can no longer be used (a call timed out, was cancelled or lost its transport), the attachment fails as it does when `Status` fails, and the next attachment reads again. The worker logs a file it cannot read or delete at WARN and skips it, so one bad file never hides the others. Because the worker's rename decides, two attachments at once cannot log one crash twice, and a lost response only repeats the read at the next attachment. A daemon that dies between the acknowledgement and the log, or a connection lost before the acknowledgement's response arrives, loses the line; the crash stays on the target as `worker-crash.previous.txt` until a later crash replaces it. This is the at-most-once rule of "marked reported before it is logged"; from Milestone 3 the event is written before the acknowledgement, so only the local line can be lost.

Builds. Moved to #2082 (Decision Log): `-trimpath` hides `-ldflags` from the build information that release packaging checks.

Tests (AGENTS.md "Which tests to add", category 4: termination and partial failure; they exercise the product's own setup function, not Go's alone). A test that builds and runs small helper programs that call `telemetry.OpenCrashFile` and then panic in a background goroutine, dereference nil, or overflow the stack; it checks each file's header, that content follows it, the category, and records in Surprises whether the `fatal error:` heading appears. On Linux and macOS only, the same test sends SIGQUIT to a helper and has a helper re-execute itself and then panic. A test in `go/cmd/mj` (Linux and macOS only) that runs the real daemon binary on an isolated data directory, sends it SIGQUIT, starts it again, and finds exactly one "previous daemon crashed" record with category `signal/SIGQUIT` and the file renamed; a third start logs nothing for it; a header-only file from a clean stop is deleted. A test (AGENTS.md category 3, the relay protocol between daemon and worker, and category 4, concurrency) that runs the real worker in the test process, as the project-memory delta tests do, with crash files of earlier attempts in its root (one with a crash, one with only a header). Two daemon clients both read the crash and both acknowledge it, and exactly one of the acknowledgements succeeds; crashes whose escaped samples need more than one page are all logged once, also after an attachment in which every rename failed; the file becomes `worker-crash.previous.txt`, the header-only file is deleted and the current attempt's file is untouched. The daemon's report on attach logs exactly one "session worker crashed" record with category `signal/SIGQUIT` for a later crash, and nothing when it runs again. Running two real worker processes one after the other on the same root would need a new harness (launch configuration, isolated session state and two supervised processes); the helper-program tests already show real crashes produce the file. On the Windows lane (`gh workflow run go-windows.yml --ref <branch> -f isolate=./internal/telemetry`): the panic helpers. The worker's side of `crash_reports` is the same code on every platform. A test in `go/cmd/mj-worker` (Linux and macOS) runs a real worker through its login re-exec and finds one crash file for the attempt, then one launched with its login environment ready and finds a second attempt's file.

### Milestone 3: events in a fixed schema, written to a local spool

At the end of this milestone, with collection on, the daemon writes one JSON file per reportable ERROR record and per reportable crash into `telemetry/local/` (or `telemetry/pending/` when uploading is possible, from Milestone 5). Nothing is sent over the network.

Decision. `Decide(cfg, configErr, getenv, development, instance, compiledDSN)` returns `Decision{Collect, Upload bool; Destination string; Reason string}`. Collect is true only when `[telemetry] enabled` is true, `DO_NOT_TRACK` is empty or `0`, `CI` is empty or `false`, and the configuration was read without error. Upload is true only when Collect is true and either (a) the build is not a development build, the instance is the default one and a compiled DSN exists, or (b) the build is a development build and `MJ_TELEMETRY_DSN` is set; any other build ignores that variable, and it never overrides `enabled = false`, `DO_NOT_TRACK` or `CI`. `Capture()` maps the decision to `off`, `local` or `upload`. The daemon decides once at start and then manages the consent generation: when Upload is true it reads `<data dir>/telemetry/consent`, creating it with 32 random hex characters if it is missing; when Upload is false it deletes that file, so consent given before any opt-out can never be matched again. The decision carries the current generation (empty when not uploading). The daemon logs "telemetry decided" at INFO with `collect`, `upload` and `reason`, writes `Capture()` and the generation into its crash header (replacing Milestone 2's `off`) and passes both to workers as `MJ_TELEMETRY_CAPTURE` and `MJ_TELEMETRY_CONSENT`. The client that launches the daemon forwards `DO_NOT_TRACK` and `CI` with the variables it already forwards (`go/internal/cli/daemon.go` around 1178; also the systemd unit and the daemon container), and a test covers each launch mode. When Collect is false at start, the daemon deletes the files in `telemetry/pending/`.

Add `[telemetry] enabled` following `JevConfig` exactly: runtime and stored types, a default from one constant (false until the owner decides), marshalling, `settings_schema.go`, the web settings document, both configuration references. Its label says the change takes effect when the daemon restarts. Run `go -C go/scripts/l10ncheck run . -update ../..` and fill the new catalog entries.

Schema version 1. Every event is a JSON object with exactly these fields: `event_id` (32 lowercase hex), `timestamp` (RFC 3339 UTC), `platform` (`go`), `level`, `release` (`mjolnir@<version>`), `environment` (`release`, `checkout` or `development`), `message`, `fingerprint`, `tags` with `schema` (`1`), `process`, `os`, `arch` and `revision`, and the kind-specific fields below. Nothing else: no server name, user, IP field, module list, environment data or stack trace.

Log events. `telemetry.Handler` wraps the daemon's handler (installed only in `daemon-run`, where `go/internal/client/logging.go` builds it), passes every record on unchanged, and for records at ERROR and above builds an event, unless the record's `PC` is zero, its function is not in module `github.com/BrokkAi/mjolnir/go`, or it carries `telemetry.DoNotReport()`. The event uses the reporting daemon's build identity for release, environment, revision, os and arch; `process` is `daemon`; `level` is `error`; `message` is `<package>.<function>`, where package is the call site's package path below the module (for example `internal/daemon`) and function the name the runtime gives without the package path; `fingerprint` is `["log", <package>, <function>]`; and `contexts.mj` holds `file` (the base file name), `line`, `error_classes` and `fields`. The record's message, its `target` attribute and every other attribute are not used, except:

`error_classes` is the sorted set of names from this fixed table, tested with `errors.Is` or `errors.As` against every `error` value among the record's attributes (including those added with `WithAttrs` and inside groups): `cancelled` (`context.Canceled`, `core.ErrOperationCancelled`), `deadline` (`context.DeadlineExceeded`, `os.ErrDeadlineExceeded`, a `net.Error` whose `Timeout()` is true), `not_exist`, `exist`, `permission` (the `fs` sentinels), `closed` (`net.ErrClosed`, `os.ErrClosed`), `eof` (`io.EOF`, `io.ErrUnexpectedEOF`), and for a `syscall.Errno` in the chain its name when it is one of `ENOSPC`, `EDQUOT`, `EROFS`, `EACCES`, `EPERM`, `ENOENT`, `EEXIST`, `EBUSY`, `EMFILE`, `ENFILE`, `EPIPE`, `ECONNREFUSED`, `ECONNRESET`, `ETIMEDOUT`, `EHOSTUNREACH`, `ENETUNREACH`; an error matching none adds `other`.

`fields` holds an entry for an attribute only when its key is `operation`, `harness` or `target_kind` and its value, as a string (or through `String()`), is exactly one of the values listed for that key in the telemetry package. The lists are literal in the telemetry package: lifecycle operation kinds, harness kinds and target kinds. A test compares each list with the product's own enumeration where one exists, so a new kind is reported only after it is added. A value not on the list is dropped with its key.

Crash events. `telemetry.CrashEvent(sample, process, current Decision)` reads the header from the sample and checks each field: `schema` is 1; `os` and `arch` are on fixed lists (linux, darwin, windows; amd64, arm64); `version` matches `^[0-9]+\.[0-9]+\.[0-9]+(\+[0-9a-f]{7,40})?$`; `revision` matches `^[0-9a-f]{7,40}$`; `channel` and `capture` are on their lists; `consent` is empty or 32 lowercase hex; `launch` and `consent` are never copied into the event (`launch` is used only inside the event ID hash). If any check fails, there is no event (a local WARN says so). `process` comes from where the file was found, not from the header. The destination is the more restrictive of the header's `capture` and the current decision, and it is `upload` only when the header's `consent` also equals the current generation; a crash captured under an older generation goes to `local/` at most. When the destination is off there is no event. Otherwise the event uses the header's version, revision, channel, os and arch; `level` is `fatal`; `message` is `crash <process> <category>`; `fingerprint` is `["crash", <process>, <category>]`; `exception.values[0]` is `{"type": <category>, "mechanism": {"type": "go_crash", "handled": false}}`. Signal categories produce no event (an external signal is not a defect). The event ID is the first 32 hex characters of SHA-256 of `crash:` plus the header's `launch`, so rediscovering the same crash produces the same event.

Ingestion points. The daemon's crash scan (Milestone 2) calls `CrashEvent` for each unhandled file with content and writes the event with `WriteActive` before it renames the file, and logs after the rename; when there is no event it still renames and logs. The daemon's report on attach writes the event for each crash the worker reports, with an event ID derived from the attempt, before it acknowledges, and logs after the acknowledgement; a lost acknowledgement repeats only a write that is a no-op.

Spool. `telemetry.Spool` owns `<data dir>/telemetry/` with subdirectories `local`, `pending`, `sent` and `rejected`, created owner-only like the logs directory. Each event is the file `<event id>.json` (in `pending/`, under `pending/<consent generation>/`), written atomically with mode 0600 through the existing confined atomic-write helper (`core.ConfinedDirOpenRoot(...).WriteAtomically...`). Writing an event whose file already exists in any subdirectory is a no-op. One supervised writer goroutine, which the daemon starts after it owns the store, is the only code that writes spool files. Log events reach it through an unbounded queue; crash events are handed to it by `WriteActive`, which waits for the result unless the caller or the writer stops first. A failure to write (full disk, permissions) is logged at WARN with the directory; WARN records are never reported, so this cannot recurse. At daemon start, files in `local`, `sent` and `rejected` older than the launch time of the oldest retained daemon log are deleted, and every `pending/<generation>` other than the current one is deleted (all of them when not uploading). Milestone 5's sender reads only `pending/<current generation>`.

Docs: a new page `docs/src/content/docs/telemetry.md`, listed under Security in `docs/astro.config.mjs`, and a row in `security.md`'s table. They say what an event contains and never contains (with an example of each kind), where the spool is and that users can read it, how to turn collection off (`[telemetry] enabled = false`, `DO_NOT_TRACK=1`), that turning it off discards unsent events at the next daemon start, that crashes captured while it was off or local-only are never uploaded, that Sentry sees the sending IP address and what the project stores, the accepted gaps from the Decision Log, and that the Jev classifier is the other path that sends text.

Tests (AGENTS.md category 4, security boundaries; category 3 for the spool and crash header as persisted formats). A leakage test with canaries in every input the schema must not carry, asserting that no canary appears anywhere in the serialized event bytes and that the expected call site, classes, fields and category do: a real ERROR record whose error text holds a home-directory path, a host name and an identifier-shaped token; a record built with `slog.NewRecord` using a real product program counter and a canary message; a record with `PC` zero; a record logged from outside the module; a number and a canary string under arbitrary keys, in a nested group and through `WithAttrs`; an `operation` attribute whose value is a valid-looking kind not on the list; a crash sample whose panic value holds a canary and a forged frame block, and whose header holds a canary in `version`, `revision`, `os` and `launch`. A test of `Decide` for every reason collection or upload is off, including that `MJ_TELEMETRY_DSN` cannot override `enabled = false`, `DO_NOT_TRACK` or `CI`. Consent tests: a crash captured with `capture: local` and first found by a daemon that can upload lands in `local/`; a crash captured with `upload`, collection turned off and the daemon restarted, then collection turned on again, produces no event anywhere; a daemon killed after `WriteNow` and before the rename writes nothing new on the next start and logs the crash once; a worker launched while uploading was on, whose daemon is then restarted with collection off, crashes while collection is off, and is first recovered after the daemon is restarted with uploading on again, produces its event in `local/`, not `pending/`, because its generation no longer matches. An end-to-end check (Concrete Steps).

### Milestone 4: pilot on the owner's install

Needs the owner's approval to install this build on the owner's machine and to set `[telemetry] enabled = true` in the owner's configuration. The build has no compiled DSN, so every event goes to `telemetry/local/` and every crash header says `capture: local`; none of them can ever be uploaded. After 24 hours, count the events by fingerprint, count duplicates of the same site, and read the daemon log for spool write failures. Record the counts and the period in Surprises. They decide between Sentry's free plan and a paid plan and show any site repeating often enough to fix first (under Milestone 1's rules). One busy installation is a sample; say so when using the numbers.

### Milestone 5: upload to Sentry

Needs, from the owner: the DSN; the default for `[telemetry] enabled`; the Sentry project set not to store IP addresses; and approval before the first upload from the owner's install. Compile the DSN as a constant in `go/internal/telemetry` for release and checkout builds.

The sender is one supervised goroutine that the daemon starts after it owns the store, only when Upload is true. It takes the oldest file in `pending/` (at start, and when the writer reports a new file) and POSTs it to `https://<host>/api/<project id>/envelope/` from the DSN, with headers `Content-Type: application/x-sentry-envelope`, `User-Agent: mjolnir/<version>` and `X-Sentry-Auth: Sentry sentry_version=7, sentry_key=<public key>, sentry_client=mjolnir/<version>`, and a body of three lines: `{"event_id":"<id>","sent_at":"<RFC 3339>","dsn":"<dsn>"}`, `{"type":"event","length":<bytes of the event>}`, and the event JSON. The HTTP client refuses redirects. Each request has a 30-second timeout, the sentry-go SDK's default, because a connection that hangs would otherwise stop the sender forever; it is cancelled when the daemon stops or hands off, and the daemon never waits for it.

Responses. On every response, including success, read `X-Sentry-Rate-Limits`: comma-separated entries `<seconds>:<categories>:...`, where categories are separated by `;` and an empty list means all; when an entry covers `error`, send nothing until the longest such time has passed. A 2xx moves the file to `sent/`; if that move fails, log WARN and wait before the next attempt, as below. A 429 without an applicable rate limit waits for `Retry-After` seconds, or 60 seconds if absent. A 400 or 413 moves the file to `rejected/` and logs WARN with the status, because that event can never be accepted; a pending file that is not valid JSON goes there too. A 401, 403 or 404 means the project or key is wrong: log WARN once, keep every file in `pending/`, and wait. Every other outcome (network error, timeout, refused redirect, 5xx, any other status) keeps the file and waits. Waiting uses `core.BackoffDelay` from one minute up to two hours (the bounds the background worker upgrade uses), reset after a success, so no file can cause a tight loop. Delivery is at least once: a crash between Sentry's answer and the move resends the same event ID on the next start; whether Sentry then shows it once is not relied on.

Tests (category 3, a third-party service): an integration test against an `httptest.Server` that checks the headers, the three-line envelope and the byte length, and answers in turn 500, 429 with `Retry-After: 1`, 200 with `X-Sentry-Rate-Limits: 2::organization`, 401, a redirect, 400 and 200, checking which files end in `sent/`, `pending/` and `rejected/`, that nothing in `pending/` is lost, and the waits chosen. An end-to-end check on a test instance with a development build and `MJ_TELEMETRY_DSN` pointing at a local fake server: the event arrives and its file moves to `sent/`; stopping the daemon after the fake server received the request but before the file moved, then starting it again, resends the same event ID once. If the owner wants proof against real Sentry, send one synthetic event to a test project with the owner's approval and check grouping, release and that no IP address is stored.


## Concrete Steps

Work from the repository root or a worktree of it. Build and test with the fast development wrapper; package paths are relative to `go/`:

    go/scripts/go-dev build ./...
    go/scripts/go-dev test ./internal/telemetry -count=1
    go/scripts/go-dev test ./internal/daemon -run 'Crash|Telemetry|PreviousDaemon' -count=1
    go/scripts/go-dev test ./internal/sessionruntime -run 'Crash' -count=1
    go/scripts/go-dev vet ./internal/telemetry ./internal/daemon
    gofmt -l go/internal/telemetry go/internal/daemon
    (cd go && golangci-lint run ./...)
    (cd go && GOOS=darwin go vet ./internal/telemetry ./internal/daemon ./internal/workerbin && GOOS=windows go vet ./internal/telemetry ./internal/daemon ./internal/workerbin)

Check each `-run` filter ran tests (`[no tests to run]` means it matched nothing). Run `go test` outside any restricted sandbox; daemon tests use loopback sockets.

End-to-end check for Milestone 3, independent of other plans, with a development build and a named instance (development builds collect when enabled and never upload without `MJ_TELEMETRY_DSN`):

    go/scripts/build.sh
    env -u MJ_CONFIG_DIR -u MJ_DATA_DIR -u MJ_SESSION_ID go/bin/mj --instance telemetry-test daemon status

Stop the instance's daemon. Add `[telemetry]` with `enabled = true` to the instance's `config.toml`. Run one of Milestone 2's helper programs with header `capture: local` and the instance's logs directory as output so it writes `mj-daemon-20261211T000000Z-1.crash` there with a real nil-pointer panic. Start the daemon. Expect in its log `telemetry decided collect=true upload=false` and one `previous daemon crashed ... category=runtime_error/nil_pointer`; the crash file renamed to `.crash.handled`; and one new file in the instance's `telemetry/local/`, equal after replacing the timestamp to:

    {"event_id":"<first 32 hex of sha256("crash:20261211T000000Z-1")>","timestamp":"…","platform":"go","level":"fatal",
     "release":"mjolnir@<helper's version>","environment":"development",
     "message":"crash daemon runtime_error/nil_pointer",
     "fingerprint":["crash","daemon","runtime_error/nil_pointer"],
     "tags":{"schema":"1","process":"daemon","os":"linux","arch":"amd64","revision":"<helper's revision>"},
     "exception":{"values":[{"type":"runtime_error/nil_pointer","mechanism":{"type":"go_crash","handled":false}}]}}

Restart the daemon: no new event and no new "previous daemon crashed" line. Then start it with `DO_NOT_TRACK=1`, repeat with a new crash file, and expect `collect=false reason=do_not_track`, the crash logged locally, and no new event. Stop the daemon with `env -u MJ_CONFIG_DIR -u MJ_DATA_DIR -u MJ_SESSION_ID go/bin/mj --instance telemetry-test daemon stop` and confirm its PID exited. Once `.agents/plans/1989-lifecycle-outcome-owner.md` has landed, a session create on an SSH target at `127.0.0.1` with a closed port also produces a log event whose `message` is the lifecycle run function.


## Validation and Acceptance

Milestone 1: every daemon-process row of `.agents/docs/error-audit-2026-12.md` has a recorded decision; the changed cancellation and retry paths have tests that fail before and pass after.

Milestone 2: the helper-program tests pass on Linux, macOS (CI's nightly lane) and the Windows lane for the parts that run there; the real-daemon SIGQUIT test finds the crash once and renames it; a header-only file is deleted at the next start; a worker crash is reported once by the next attachment to a worker on the same root, also when two attachments race.

Milestone 3: the leakage test passes with every canary absent from the serialized events; the `Decide` and consent tests pass; the end-to-end check produces the file above, nothing on restart, and nothing with `DO_NOT_TRACK=1`.

Milestone 4: the counts are recorded with the period they cover.

Milestone 5: the fake-server test passes; the end-to-end upload moves the file to `sent/` and the restart check resends the same event ID once.


## Idempotence and Recovery

Every milestone is additive. Spool writes are idempotent by event ID, and crash files are renamed only after their event is written, so a daemon that dies at any point repeats at most a no-op write. Deleting `telemetry/` at any time loses only unsent events. Turning collection off takes effect at the next daemon start and deletes unsent events then; crash evidence found while it is off is marked handled without an event. Crash files stay on disk under their own retention whatever the telemetry setting, because they are local diagnostics.


## Artifacts and Notes

`.agents/docs/error-audit-2026-12.md` is the per-site work list for Milestone 1. Measured before this plan, on the owner's install with the earlier log levels: about 3,100 sessions created on a busy day, and an estimated 100 to 150 would-be error events a day under a broader design; Milestone 4 replaces this estimate.

Owner decisions this plan needs, in order: approval of the Milestone 4 pilot install; the DSN; the default for `[telemetry] enabled`; the Sentry project's IP-address setting; approval of the first upload.


## Interfaces and Dependencies

No new third-party dependency; the sender uses `net/http`.

In `go/internal/telemetry`:

    type Decision struct { Collect, Upload bool; Destination, Reason, Consent string }
    func Decide(cfg core.TelemetryConfig, configErr error, getenv func(string) string, development bool, instance string, compiledDSN string) Decision
    func (d Decision) Capture() string // "off", "local" or "upload"
    func DoNotReport() slog.Attr       // marks a record the handler must skip
    type Handler struct{ /* wraps an slog.Handler */ }
    func NewHandler(inner slog.Handler, sink func(Event), identity core.BuildIdentity) *Handler
    type CrashHeader struct { Schema int; Process, Version, Revision, Channel, OS, Arch, Launch, Capture, Consent string }
    func OpenCrashFile(path string, header CrashHeader, appendOnly bool) error // writes the header unless appending, registers SetCrashOutput, closes
    func CrashCategory(sample []byte) (category string, hasCrash bool)
    func CrashEvent(sample []byte, process string, current Decision) (event Event, destination string, ok bool)
    type Event struct{ /* schema version 1 */ }
    type Spool struct{ /* owns <data dir>/telemetry */ }
    func OpenSpool(dataDir string, consent string) (*Spool, error) // consent: the current generation, for pending/<generation>
    func (s *Spool) Queue(e Event, destination string)          // unbounded queue, for log events
    func (s *Spool) Run(ctx context.Context) error                // the only writer after startup
    func StartSpool(ctx context.Context, s *Spool, destination string) context.CancelFunc // starts Run and publishes the active spool
    func WriteActive(ctx context.Context, e Event, destination string) error // hands a crash event to the writer and waits
    func RunSender(ctx context.Context, s *Spool, dsn string, version string) error

In `go/internal/core/config.go`: `TelemetryConfig{ Enabled bool }`, wired like `JevConfig`.

In `go/internal/core`: `RelayCrashReportsProtocol uint32 = 119`; `RelayRequestCrashReports{ Acknowledge []string; After string }`; `RelayResponsePayloadCrashReports{ Reports []RelayCrashReport; Acknowledged []string }`; `RelayCrashReport{ Attempt, Sample string }`. In `go/internal/sessionruntime`: `(*RelayClient).CrashReports(ctx context.Context, acknowledge []string, after string) (core.RelayResponsePayloadCrashReports, error)`.


Revision notes (2026-12-11). First revision, after the first oracle review: lifecycle ownership moved to its own plan; a closed schema replaced the allowlist; crash files gained a header; separate collect and upload gates with a local-only directory; an unbounded queue for log events and synchronous writes for crashes; a specified sender contract; Milestone 1 acceptance from the checked-in audit. Second revision, after the second oracle review: log events carry no message (title and grouping from the call site) and records with a zero or foreign program counter are dropped; fields are a fixed key list with fixed value lists instead of an open interface; crash events carry a category only, no frames; crash headers record the permitted destination and every header field is validated; the destination is the more restrictive of capture-time and current consent; the store-owning daemon logs each crash once and marks it handled by renaming after the event is written, and prunes handled files itself; `local/` gets retention; the sender waits after every unsuccessful outcome; the worker crash read is a 4 KiB sample; POSIX-only tests are marked; the end-to-end check no longer depends on #1989. Third revision, after the third oracle review (approve with one change): an upload consent generation, deleted whenever the daemon starts with uploading off and recorded in every crash header, so a worker launched under earlier consent can never upload a crash captured or found after an opt-out; with a test for that cycle.
