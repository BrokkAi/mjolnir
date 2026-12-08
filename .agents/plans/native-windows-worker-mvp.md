# Native Windows worker MVP (`mj-worker.exe` over SSH bare targets)

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds.

This plan lives at `.agents/plans/native-windows-worker-mvp.md` and must be maintained in accordance with `.agents/PLANS.md` in the repository root.


## Purpose / Big Picture

Today Mjolnir supports a native Windows client (`mj.exe`) talking to a Linux daemon over SSH, and a Windows daemon talking to Linux or macOS workers over SSH, but it cannot run a session worker natively on Windows. Every remote bare-SSH target assumes a POSIX operating system, and `mj-worker-bin` bails with `"target workers require Unix"` whenever `worker run`, `worker proxy`, or `worker acp-supervisor` is invoked on Windows.

After this change, a Linux Mjolnir daemon can host sessions whose worker executable (`mj-worker.exe`, staged as `hel.exe`) and agent harness run natively on a Windows machine reached over SSH, with no WSL requirement and no Linux-quirk emulation. Specifically, an operator configures a Windows SSH machine (`os = "windows"`) and bare target pointing at `jbell@minastirith.lan`, starts a daemon in an isolated test instance on this Linux host (`minasmorgul`, `192.168.1.181`), creates a direct-checkout session against an existing Windows Git repository (`C:\...`), completes an Agent Client Protocol (ACP) turn over the existing stdio SSH relay proxy (`hel.exe worker proxy`), stops and restarts the Linux daemon while the detached Windows worker stays alive, observes the restarted daemon reattach and replay the durable transcript before running a second turn on the same worker PID, and destroys the session with verified zero leaked Windows processes while leaving the user's attached Windows repository intact.

**User-visible MVP product gap (announced in both the session-creation notice and final summary):** a native Windows MVP session runs directly in the selected checkout (no managed clone) with **no pre-push review gate, no git sandbox or `gh` rules, and no Mjolnir MCP tools** (no subagent delegation, utility MCP, history MCP, or mailbox hooks). In-place harness reload, profile switch, checkpoint, suspend/resume, live Move, managed harness installation, interactive terminal/PTY, CPU accounting, and background worker upgrades are also deferred and tracked in GitHub issues.

The governing rule of this MVP is radical simplification while preserving a single owner for every invariant. Instead of writing a second dispatcher, Windows compiles the **existing** worker runtime (`mj-worker/src/worker_runtime/unix.rs` and submodules) with mechanical OS swaps (shared `Local*` sockets across all four endpoints on both Unix and Windows, gated `SIGTERM`, and a Windows Job Object arm in `supervisor.rs`), one runtime `cfg!(...)` capability predicate disabling unsupported helper sockets and profile hooks, and four narrow leaf stubs (`harness_launch`, `review_capture`, `cpu_usage`, and `suspension`). Every core invariant stays shared on one code path: durable SQLite journal ownership (`DurableRelay`), frame admission, replay assembly, turn settlement ordering, bounded ordinal command claiming, steer/cancel mapping, native identity adoption, exclusive root lock (`worker.lock`), process-birth identity (`worker-startup.json`), authenticated local IPC with true write-half close, and synchronous descendant tree teardown (`ActiveProcesses == 0` via a named Windows Job Object).

Work lands in **two reviewed checkpoints** on `master`:
- **Checkpoint 1 (Milestones 0, 1, and 2):** no Unix behavior change; `Local*` transport, Windows Job Object / `worker_stop`, and the shared worker runtime compiling and passing tests on both Linux and Windows (`minastirith.lan`).
- **Checkpoint 2 (Milestones 3 and 4):** daemon Windows `SshBare` target support with breaking schema revision `187`, allowlist SSH command choke point, live end-to-end validation on `jbell@minastirith.lan`, and Windows CI workflow updates.


## Progress

- [x] (2026-12-07 00:05Z) Completed read-only reconnaissance of `mj-worker-bin`, `mj-worker`, `mj-worker-mcp`, `mj-worker-review`, `mj-core`, `mj-harness-install`, `mj-checkpoint`, and CI/release workflows on top of `#1776` (`0605f282c..08956a941`) and `#1777`.
- [x] (2026-12-07 00:01Z) Traced the full ordered bare-SSH daemon command inventory across `mj-targets`, `mj-worker-staging`, `mj-worker-launch`, `mj-controller`, `mj-session-runtime`, and `mj-daemon`.
- [x] (2026-12-07 00:12Z) Probed `jbell@minastirith.lan` (Windows 11 Pro x64 build 26300, OpenSSH 9.5p2, Rust 1.99.1 MSVC + VS 2022 Build Tools + `mbx`, Git 2.56, Python 3.15.2) and verified `ControlMaster` multiplexing, raw 100 KiB 0..255 binary SSH stdio, PowerShell `-EncodedCommand` cleanliness, and `cmd.exe` `%VAR%` expansion.
- [x] (2026-12-07 00:15Z) Drafted v1 ExecPlan and sent it to MJ Advisor for review.
- [x] (2026-12-07 00:25Z) Verified live on `jbell@minastirith.lan` that `CREATE_BREAKAWAY_FROM_JOB` escapes `sshd.exe`'s inner `0x2800` job into the outer persistent `0x1800` job and survives SSH exit (0.637 s return, alive after 4 s), and that nested `KILL_ON_JOB_CLOSE` kills grandchildren automatically.
- [x] (2026-12-07 14:37Z) Received MJ Advisor v1 review cutting `STOP <token>`, `probe_local_listener`, `windows_acl.rs`, and managed clones, directing shared runtime compilation, and requesting two verification spikes.
- [x] (2026-12-07 14:43Z) Completed live named Job Object + PowerShell 5.1 stderr + `DefaultShell` spike on `jbell@minastirith.lan`: cross-SSH `OpenJobObjectW` + `TerminateJobObject` reached `ActiveProcesses == 0` in 0.04 ms (both SSH sessions share Session ID 0); native stderr did not terminate PowerShell 5.1 under redirected SSH, while non-zero `$LASTEXITCODE` did not stop execution; `DefaultShell` registry key is empty (`cmd.exe`).
- [x] (2026-12-07 14:44Z) Completed first-pass scratch `cargo +1.99.1 check -p brokk-mj-worker-runtime` spike on `jbell@minastirith.lan` with `worker_runtime.rs` `#[cfg(unix)]` gates removed: baseline passed (0 errors); ungated check yielded 228 emitted diagnostics (229 in rustc summary) — treated as a **floor** because bodies behind `relay.rs`/`acp.rs` gates have not yet compiled on Windows.
- [x] (2026-12-07 14:55Z) Received MJ Advisor sign-off to start Milestones 0 and 1 immediately, with amendments A–G folded into v3 before Milestones 2 and 3.
- [x] (2026-12-07 14:57Z) Updated ExecPlan to v3 incorporating all MJ Advisor amendments (A–G, smaller items, two-checkpoint landing).
- [x] (2026-12-07 15:03Z) Milestone 0: Claimed `#1777` (`agent-in-progress`, assigned to `jbellis`), filed deferred issues `#1788`–`#1799`, and completed the Windows `cmd /c` quoted-program and PowerShell 5.1 empty/`"`/trailing-backslash native-arg probe on `jbell@minastirith.lan`.
- [x] (2026-12-07 15:07Z) Milestone 1: Implemented cross-platform `LocalListener` / `LocalStream` / `LocalReadHalf` / `LocalWriteHalf` in `mj_core::local_sockets`, Windows `process_birth_identity`, `OwnedJob` (no polling in `Drop`, explicit `terminate_and_wait`, named `Local\mj-worker-<pid>-<birth>`), `spawn_detached_worker_windows`, and synchronous Windows `worker_stop`; Linux clippy & tests green (`local_sockets` 1 passed, `worker_stop` 13 passed). (Minor polish folded into M2: move `ring` under `[target.'cfg(windows)'.dependencies]` and switch `LocalReadHalf`/`LocalWriteHalf` from `tokio::io::split` `BiLock` to native `into_split()`.)
- [x] (2026-12-07 15:57Z) Milestone 2: Compiled the existing `mj-worker` runtime natively on `x86_64-pc-windows-msvc` (`+1,484 / -484` lines + 2 small leaf stubs `project_tools_windows.rs` and `review_capture_windows.rs`); moved `ring` under `[target.'cfg(windows)'.dependencies]`; switched `LocalReadHalf`/`LocalWriteHalf` to lock-free native `into_split()`; adopted `Local*` across all four worker sockets on both Unix and Windows with per-connection `finish()` auth; added runtime `supports_worker_integrations()` (`cfg!(unix)`) suppressing helper sockets, `apply_profile_configuration` MCP/hook/gh-rule/git-sandbox entries, and ACP `mcpServers` entries on Windows; self-assigned `Local\mj-worker-<pid>-<birth>` strictly before `record_startup_step`; added `#[cfg(windows)] WorkerCommand::Launch`; added Windows `run_acp_supervisor` with exit-status propagation, 2 s stdin shutdown timeout, and anonymous nested `OwnedJob` explicit `terminate_and_wait`; added Windows `Ambient` `harness_launch` with case-insensitive `PATH`, `FASTINO_KEY_ENVIRONMENT`, and `excluded_environment` stripping. Validated on Linux (`brokk-mj-worker` 47 passed / 1 ignored, `brokk-mj-worker-runtime` 1,374 passed / 10 ignored / 1 pre-existing `538c97179` timeout filed as `#1800`, controller stand-in 1/1, clippy/fmt clean) and Windows on `jbell@minastirith.lan` (`brokk-mj-worker` build clean, worker clippy clean, `local_sockets` 2/2, `subprocess` 4/4, `worker_stop` 1/1, `worker_proxy_exit` 2/2, `harness_launch` 1/1; workspace clippy stopped only at pre-existing `#1310` errors in `mj-daemon/src/daemon/tests.rs`). Remote temp tree removed, zero stray processes.
- [x] (2026-12-07 19:22Z) Checkpoint 1a: Clean cross-platform subset reviewed clean and pushed to `origin/master` (`8eeaca01f`, 31 files).
- [x] (2026-12-07 21:07Z) Checkpoint 1b: Windows worker transport (mutual HMAC-SHA256 loopback), Job Object / `worker_stop` (no Toolhelp PPID walk, job-only unlocked lookup), unified ACP supervisor (shared 6 s shutdown budget, stdout-EOF hang error, detached Windows stdio with cloned stdout handle), and `mj-worker.exe` enablement reviewed (with `#1788` DACL and non-fenced `worker_stop` completion overrides recorded, baseline moved to `a65508230`) and pushed to `origin/master` (`045672346`).
- [x] (2026-12-07 22:33Z) Milestone 3: Added `SshHostOs` (`posix` default, `windows` opt-in) on `SshConnection`, `SshTarget`, and `Machine::Ssh`; single non-bare rejection choke point in `mj-core/src/targets/convert.rs`; breaking metadata-only `mj-store` schema revision `187` (`WINDOWS_SSH_TARGET_REVISION`, `MINIMUM_COMPATIBLE_VERSION = 187`, persisted in `environment_workers.runtime_json`); cross-platform `target_path` helpers (`is_windows_absolute`, `has_parent_dir_for_ssh`, `join_for_ssh`, `text_for_ssh`); allowlist SSH command choke point across `ProcessExecutor`, `CancellableProcessExecutor`, and `BoundedProcessExecutor` with empirically verified `windows_direct_command_line` and `powershell_encoded_command` (`mj-core/src/targets/windows_ssh.rs`); `TargetOs::Windows` + case-insensitive `normalize_architecture` (`AMD64`/`ARM64`) + `DefaultShell` check; `hel.exe` content-addressed staging via `tar.exe` (`mj-worker-staging/src/worker_binary/windows.rs`); Windows `launch.json` dialect + controller-side profile staging gates (`worker_launch.rs`, incl. suppressing `MJ_SESSION_MESSAGE_MCP` and `MJ_SESSION_RAW_LAUNCH_RECORD`, verified with Claude & Kimi test); direct attached checkout default with `direct_checkout_notice` delivered via `review_notice`; `windows_worker.rs` launch/control/proxy/probe and 20×250 ms visible-failure retrying cleanup; `worker_upgrade.rs` skip; and early `Refusal` gates on checkpoint, suspend, resume (after failed-launch retry), Move, and explicit managed clone.
- [x] (2026-12-08 00:49Z) Milestone 4: Measured full Windows worker suites (`brokk-mj-worker` 17/17 after adding 8 MiB PE stack reserve in `mj-worker-bin/build.rs` eliminating `0xC00000FD` stack overflow, verified 20/20 = 40/40 parallel `worker_proxy_exit` runs; `brokk-mj-worker-runtime --lib` 768 passed / 48 failed / 4 ignored -> filed `#1812`); updated `.github/workflows/windows.yml` (`-p brokk-mj-worker` + filtered Windows worker runtime step verified 8/8 under PowerShell 5.1); filed `#1815` for pre-existing Linux controller stand-in 120 s timeout flake; ran live E2E between isolated Linux daemon `--instance win-worker-mvp` and `jbell@minastirith.lan` (found & fixed 10 real Windows OpenSSH bugs, plus replaced handle-table scan with `PROC_THREAD_ATTRIBUTE_HANDLE_LIST`, fixed early `suspend`/`resume` refusals, and stripped leaked session env directives); verified both initial full E2E (doctor, 4-capability notice, `hel.exe` upload/SHA-256, fake ACP assertions, Turn 1 `?? hello.txt`, binary cache hit, 2 daemon restarts reattaching to same PID `38716` + Turn 2 `WIN_E2E_TURN2_OK`, explicit refusals, clean destroy leaving `README.md` + `hello.txt` intact) and post-polish re-run (852 ms detached launch return, Turn 1 `WIN_E2E_TURN1_OK`, 422 plain `suspend`/`resume`, clean destroy, zero stray processes, default daemon untouched).
- [ ] Checkpoint 2: Commit Milestones 3 and 4, pass `request_review`, push to `origin/master`, dispatch `nightly.yml`, and update `#1777`.


## Surprises & Discoveries

- Observation: Windows OpenSSH Server 9.5p2 (`sshd.exe`) places every SSH command process inside an inner Job Object with `LimitFlags = 0x2800` (`JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE | JOB_OBJECT_LIMIT_BREAKAWAY_OK`), nested inside an outer persistent service job with `LimitFlags = 0x1800` (`JOB_OBJECT_LIMIT_SILENT_BREAKAWAY_OK | JOB_OBJECT_LIMIT_BREAKAWAY_OK`, no kill-on-close). Without `CREATE_BREAKAWAY_FROM_JOB`, a detached child dies immediately on SSH channel exit. With `CREATE_BREAKAWAY_FROM_JOB`, SSH returned in 0.637 s, child PID 41716 survived past 4 s and wrote `survived-ssh-exit`, and `IsProcessInJob` remained `True` because of the outer `0x1800` job.
  Evidence: `.mj/agents/b9ff2320f50bc352192c569b1ffbcaed/live-ssh-behavior.txt` and `breakaway-live-check.txt`. Because `QueryInformationJobObject(NULL)` sees only the innermost job, worker launch must pass `CREATE_BREAKAWAY_FROM_JOB` unconditionally and map `ERROR_ACCESS_DENIED` to an explicit error rather than pre-inspecting the job.

- Observation: A named Windows Job Object (`Local\mj-win-job-spike-...`) created by a detached worker launched in SSH session 1 can be opened and terminated synchronously from a separate SSH session 2. Both SSH sessions and the detached worker shared Windows Session ID `0`. `OpenJobObjectW(JOB_OBJECT_TERMINATE | JOB_OBJECT_QUERY, FALSE, name)` plus `TerminateJobObject(hjob, 1)` succeeded, `ActiveProcesses` reached `0` in **0.04 ms**, and both parent and sleeping grandchild (PID 39372) exited immediately.
  Evidence: `.mj/agents/b9ff2320f50bc352192c569b1ffbcaed/named-job-powershell-spike.txt`. (In an earlier un-named `KILL_ON_JOB_CLOSE` run, grandchild teardown was asynchronous after `TerminateProcess` — alive at 0 ms, gone at the first 20 ms poll — confirming that polling `ActiveProcesses == 0` is essential before `cleanup.rs` deletes files.)

- Observation: The first-pass scratch `cargo +1.99.1 check -p brokk-mj-worker-runtime` on `x86_64-pc-windows-msvc` passed at baseline (0 errors, 4 warnings) and produced 228 emitted diagnostics (229 in rustc summary) after un-gating `worker_runtime.rs` alone. Roughly 159 diagnostics came from gated pure-Rust definitions (`relay.rs:289-308`, `relay/commands.rs:1103`, `relay/background.rs:1244`, `acp.rs`, `runtime_event_channel.rs`, `reload_commit.rs`), 51 were mechanical OS API swaps, and 4 leaf modules needed stubs (`mj_harness_install::harness_install`, `mj_worker_review` in `review_capture.rs`, `cpu_usage`, `worker_stop::suspension`). Treat this count as a **floor**: the bodies behind those gated definitions in `relay.rs`/`acp.rs` have not yet been compiled on Windows, and `rustc` stops before later compilation phases (note the spike report initially labeled those missing relay symbols as semantic work before verifying they were `#[cfg(unix)]`-gated).
  Evidence: `.mj/agents/364acf469248bf5a8e953accb70f9d05/windows-error-breakdown.md` plus direct `rg "cfg\(unix\)"` and MJ Advisor verification.

- Observation: Worker-side code configures harness MCP servers, mailbox hooks, `gh` rules, and the git sandbox itself — omitting controller wiring alone does **not** disable them (`apply_profile_configuration` at `unix.rs:3702-4117` calls `subagents::configure_codex_profile`, and `acp::launch_subagent_mcp_socket` / `launch_util_mcp_socket` at `unix.rs:821/829/1661` and `dispatch.rs:1584/1608` populate ACP `mcpServers`).
  Evidence: MJ Advisor source audit of `unix.rs` and `dispatch.rs`.

- Observation: A denylist matching `sh -c` in the Windows SSH command builder would miss direct-argv POSIX commands such as `["mkdir", "-p", workspace]` (`recovery.rs:21`, `provision.rs:162`), which under `cmd.exe` creates a literal directory named `-p` and exits 0. There are ~108 `ssh_command` call sites, so the choke point must be an **allowlist** refusing every command sent through generic POSIX builders for a Windows target.
  Evidence: MJ Advisor audit.

- Observation: `cmd.exe` has **no** backslash escape for `"`. Inside `"a\"&calc&\"b"`, `\"` closes the double-quoted region and makes `&calc&` live command syntax. Double-quoting arguments on `cmd.exe` must therefore **reject** `"` (as well as `%`, `\r`, `\n`, `\0`) and quote **every** argument so `& | < > ^ ( )` never appear bare.
  Evidence: Windows `cmd.exe` parser rules noted by MJ Advisor; quoted-program + second-quoted-arg and PowerShell 5.1 empty-string/`"` native-arg behaviors are verified by a Milestone 0 probe before Milestone 3.

- Observation: In PowerShell 5.1 under redirected SSH with `$ErrorActionPreference = 'Stop'`, native command stderr did **not** become a terminating error, **but** non-zero native exit codes did **not** stop execution or fail SSH (`git -C $env:TEMP status --short` set `$LASTEXITCODE = 128`, printed `AFTER:128`, and SSH exited `0`).
  Evidence: `named-job-powershell-spike.txt`. Every native command run inside PowerShell must explicitly check `if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }`.

- Observation: Default PowerShell 5.1 `-EncodedCommand` over redirected SSH emits `#< CLIXML` progress noise on stderr, whereas `-NoProfile -NonInteractive -InputFormat None -OutputFormat Text -EncodedCommand` with `$ProgressPreference = 'SilentlyContinue'` yields exact plain stdout and zero bytes on stderr.
  Evidence: `live-ssh-behavior.txt`.

- Observation: Under Windows OpenSSH's default `cmd.exe` shell (`HKLM:\SOFTWARE\OpenSSH\DefaultShell` absent/empty; chain `powershell.exe <- cmd.exe <- sshd.exe`), `%VAR%` expands even inside double quotes. Linux `ControlMaster=yes` multiplexing works cleanly (0.050 s concurrent mux latency while a sibling holds stdout 3 s), and raw binary stdin/stdout over SSH is byte-exact across 102,400 bytes containing every byte value `0..255`.
  Evidence: `live-ssh-behavior.txt`, `named-job-powershell-spike.txt`, and `followup-probe-output.txt`.

- Observation: For an attached direct checkout (`create_managed_worktree: Some(false)` or Windows `None`), `TargetLocator::SshBare.workspace` is still the session's private managed workspace path `.local/share/hel/workspaces/<session-id>` (`mj-controller/src/controller/backend.rs:1077-1081`, enforced by `verify_session_workspace` at `mj-core/src/targets/ssh.rs:881`), never the user's attached project directory (`Checkout::Attached { path }`).
  Evidence: Direct source reads of `backend.rs:1077-1081`, `ssh.rs:869-885`, and `cleanup.rs:242-260`.

- Observation: On this Linux host (`minasmorgul`), plain `ssh` fails with `Bad owner or permissions on /etc/ssh/ssh_config.d/20-systemd-ssh-proxy.conf` (symlink target owned by uid 65534). `extra_args = ["-F", "/dev/null"]` on `[machines.<name>]` bypasses it without modifying host files.
  Evidence: `followup-probe-output.txt` and `mj-core/src/targets/convert.rs:106-117`.

- Observation: `minastirith.lan` has Rust `1.99.1-x86_64-pc-windows-msvc` (matching `rust-toolchain.toml`), VS 2022 Build Tools (MSVC 14.44.35207, SDK 10.0.26100.0), and `mbx` (`%LOCALAPPDATA%\mbx\bin\cargo.exe`), while `minasmorgul` lacks Windows linkers. No Node/npm or AI harness CLIs are installed on `minastirith.lan` (only Git 2.56.0, Python 3.15.2, bsdtar 3.8.9, curl 8.21.0, and `.codex\auth.json`).
  Evidence: `followup-probe-output.txt`.

- Observation: `mj_core::subprocess::process_birth_identity(pid)` (`mj-core/src/subprocess.rs:454`) shells out to `sh -c`, which fails on Windows; `mj-core` has no Windows DACL helper today.
  Evidence: Direct source read of `subprocess.rs:454-470` and `windows-worker-targeted-check.md`.

- Observation: Debug `mj-worker.exe` overflowed MSVC's default 1 MiB main-thread PE stack (`0xC00000FD`) in 29/100 parallel `worker_proxy_exit` runs (and 25/100 sibling runs) because `runtime.block_on(run_command(...))` polls the root future on the main thread despite 8 MiB Tokio worker thread stacks. Adding `mj-worker-bin/build.rs` (`/STACK:8388608` on `msvc`, `-Wl,--stack,8388608` on `gnu`, matching `mj-cli/build.rs`) gave 50/50 remote relink passes and 20/20 (40/40 starts) final passes.
  Evidence: `.mj/agents/10b866c6d68b5291da090b92d734def5/proxy-diag-report.md` and `.mj/agents/2e8aa357e0ce3c33123a68120d3143fd/win-*.log`.

- Observation: During live E2E over Windows OpenSSH 9.5p2, PowerShell 5.1 `[Console]::OpenStandardInput()` stalls after ~4 KiB, built-in PowerShell aliases `h` (`Get-History`) and `r` (`Invoke-History`) shadow single-letter function definitions `H` and `R`, `cmd.exe /c "exit 0"` failed under quoted direct args (switched probe to `hostname`), and `std::process::Command::spawn` passes `bInheritHandles = TRUE` without `PROC_THREAD_ATTRIBUTE_HANDLE_LIST`, causing detached `mj-worker.exe` to inherit an extra SSH session pipe handle and keep `ssh` open indefinitely. Streaming binary uploads and private JSON files via `C:\WINDOWS\system32\tar.exe -xzf -`, renaming helpers to `Sha256Of`/`ReadRecord`, and spawning via `CreateProcessW` with `STARTUPINFOEXW` + `PROC_THREAD_ATTRIBUTE_HANDLE_LIST` (`[NUL, log]`) resolved all four cleanly (SSH launch returned in 852 ms).
  Evidence: `.mj/agents/2e8aa357e0ce3c33123a68120d3143fd/REPORT.md` and `e2e2-*.log`.


## Decision Log

- Decision: Reuse Mjolnir's existing daemon-initiates-SSH `SshBare` topology (`ssh` -> `hel.exe worker proxy --root <root>` over stdin/stdout) rather than inventing a reverse-connect daemon listener. State this interpretation clearly in the summary to the user.
  Rationale: `jbell@minastirith.lan` is an SSH destination, and daemon-initiated `SshBare` tests a native Windows worker using existing auth, encryption, `ControlMaster` multiplexing, `RelayClient`, `DurableRelay`, restart reattachment, and `mj new`/`mj destroy`.
  Date/Author: 2026-12-07 / parent session (approved by MJ Advisor).

- Decision: Land Checkpoint 1 in **two reviewed slices** (1a: clean cross-platform runtime un-gating, Unix `Local*` wrappers, and shared `harness_launch`/`supervisor`/`root_owner`/`credentials`/`program_path` fixes; 1b: Windows loopback mutual-auth `Local*`, Windows Job Object / `worker_stop`, and `mj-worker.exe` enablement), followed by Checkpoint 2 (Milestones 3 and 4 — daemon Windows `SshBare` support with schema revision `187`, live E2E, and Windows CI updates).
  Rationale: Splitting keeps each code review bounded and avoids re-reviewing clean cross-platform changes alongside Windows transport and teardown primitives (user chose `C+B` after round 6).
  Date/Author: 2026-12-07 / parent session (approved by user).

- Decision: On Windows, back `mj_core::local_sockets` (`LocalListener`, `LocalStream`, `LocalReadHalf`, `LocalWriteHalf`) with `tokio::net::TcpListener` / `TcpStream` bound strictly to `127.0.0.1:0` plus a 256-bit random lowercase-hex secret, `pid`, and `birth` stored atomically (temp file + rename after bind) at the existing socket path (`<root>\control.sock`), with a fixed-length mutual HMAC-SHA256 nonce challenge-response (`ring::hmac`, 32-byte random client/server nonces + 32-byte tags, read directly via `AsyncReadExt::read_exact` with no `BufReader` and bounded by a 5-second handshake timeout on both server and client, while leaving authenticated idle streams unbounded). Wrap Unix `tokio::net::UnixListener` / `UnixStream` in the same `Local*` types and adopt `Local*` across all four worker sockets on both Unix and Windows.
  Rationale: Tokio lacks Windows `AF_UNIX`, Windows named pipes lack write-half close (`SHUT_WR`, required by `forward_proxy_streams`), and `mj-daemon` already uses loopback TCP plus token (`mj-daemon/src/daemon/process.rs:579-590`). Mutual HMAC-SHA256 prevents a local process bound to a reused port from a stale `control.sock` from either capturing the shared secret or impersonating the worker to `worker proxy`. Fixed-size `read_exact` never swallows pipelined relay bytes and avoids unbounded buffering.
  Date/Author: 2026-12-07 / parent session (updated after round 6).

- Decision: Cut `STOP <token>`, `probe_local_listener`, and `windows_acl.rs` / `icacls` fragments from the MVP (superseding v1).
  Rationale: A lifecycle verb inside the transport is the wrong owner; both `stop` and `stop --kill` terminate the worker's Job Object in the MVP (graceful stop only matters for suspend/checkpoint/reload, all deferred). `worker_stop::liveness` keeps **one** cross-platform predicate (`worker.lock` held and `control.sock` exists). `<root>` is home-relative under `%USERPROFILE%`, whose inherited Windows ACL restricts access to the current user, `SYSTEM`, and `Administrators`, matching `mj-daemon`'s own loopback token file today; this trades defense in depth outside `%USERPROFILE%`, so record the assumption and file one shared GitHub issue covering both daemon and worker DACLs, plus one issue for graceful Windows stop.
  Date/Author: 2026-12-07 / parent session (approved by MJ Advisor).

- Decision: Compile the **existing** `mj-worker` runtime (`mj-worker/src/worker_runtime/unix.rs` and submodules, filename unchanged) on Windows rather than writing a separate `worker_runtime/windows.rs` dispatcher (superseding v1). Gate unsupported worker-side helper features with **one runtime `cfg!(...)` capability predicate** (not attribute gates, so the code stays type-checked on both platforms without new dead-code warnings), and do not bind the three helper sockets (`subagents.sock`, `util-mcp.sock`, memory history) on Windows. Retain the round-two compile decision rule: if un-gating `relay.rs`/`acp.rs` bodies reveals non-mechanical core semantic errors on Windows, bring the exact numbers back to MJ Advisor before redesigning.
  Rationale: Keeps one semantic owner for admission, replay, settlement ordering, bounded ordinal claiming, steer/cancel, and native identity adoption (`#1767`). The runtime capability predicate stops `apply_profile_configuration` (`unix.rs:3702-4117`) and `launch_subagent_mcp_socket` / `launch_util_mcp_socket` (`unix.rs:821/829/1661`, `dispatch.rs:1584/1608`) from injecting non-working Mjolnir MCP servers, mailbox hooks, `gh` rules, or git sandbox entries into Windows harness configs.
  Date/Author: 2026-12-07 / parent session (approved + amended by MJ Advisor).

- Decision: Skip POSIX login-shell re-exec on Windows in `mj-worker-bin/src/main.rs`, and gate `WorkerCommand::Launch` under `#[cfg(windows)]` (rather than adding a Unix subcommand that errors). Back it with a separate `spawn_detached_worker_windows` helper (leaving `spawn_detached` untouched; `spawn_detached` uses `CREATE_NO_WINDOW | CREATE_NEW_PROCESS_GROUP`) unconditionally passing `CREATE_NO_WINDOW | CREATE_NEW_PROCESS_GROUP | CREATE_BREAKAWAY_FROM_JOB` without pre-inspecting the job, mapping `ERROR_ACCESS_DENIED` to an explicit error.
  Rationale: Pre-inspecting `QueryInformationJobObject(NULL)` only reads the innermost job (a broken-away child remains in the outer `0x1800` job).
  Date/Author: 2026-12-07 / parent session (approved + amended by MJ Advisor).

- Decision: Name each Windows worker's non-inheritable Job Object `Local\mj-worker-<pid>-<birth>` (sanitizing non-alphanumeric chars in `birth`, e.g. `:` -> `-`; dropping the root path and SHA-256) with **only** `JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE` (no `BREAKAWAY_OK`), created and self-assigned immediately after acquiring `worker.lock` and **before** calling `record_startup_step`. `OwnedJob::drop` ONLY closes the handle (no polling inside `Drop`); synchronous teardown uses an explicit `terminate_and_wait` method (`TerminateJobObject` + polling `ActiveProcesses == 0`). `worker_stop::stop` reads `(pid, process_birth)` from frozen `worker-startup.json`, opens `Local\mj-worker-<pid>-<birth>`, calls `terminate_and_wait`, and waits for `!WorkerRootOwner::is_held(root)`. Implement native Windows `process_birth_identity(pid)` via `OpenProcess(PROCESS_QUERY_LIMITED_INFORMATION)` + `GetProcessTimes` (`win:<u64>`). Give `acp-supervisor` its own anonymous nested `OwnedJob` around `bridge_command`, calling explicit `terminate_and_wait` on teardown.
  Rationale: `(pid, process_birth)` is already unique machine-wide and eliminates any path canonicalization mismatch between `worker run` and `worker stop`, prevents a stale `stop` from hitting a restarted worker, and creating the job **before** `record_startup_step` guarantees the job exists whenever `worker-startup.json` is visible. Verified 0.04 ms cross-SSH teardown in our live spike.
  Date/Author: 2026-12-07 / parent session (amended per MJ Advisor sign-off).

- Decision: Carry `#[serde(default, skip_serializing_if = "SshHostOs::is_posix")] pub os: SshHostOs` (`Posix` default, `Windows`) on `SshConnection` (`mj-core/src/config/targets.rs:654`) and `SshTarget` (`mj-core/src/targets.rs:4121`). Reject `os = "windows"` on every non-bare target kind (`AwsEc2`, `SshHostBare`, `SshPodman`, `SshDocker`, `SshAppleContainer`, `SshNitro`) at **one** choke point — config conversion (`mj-core/src/config/targets.rs` / `targets/convert.rs`). Bump `mj-store` to breaking metadata-only schema revision `187` (`MINIMUM_COMPATIBLE_VERSION = 187`; `186` is already the floor at `schema.rs:10`).
  Rationale: Single validation owner and single OS owner without the 65-file churn of a new `TargetLocator` variant.
  Date/Author: 2026-12-07 / parent session (amended per MJ Advisor sign-off).

- Decision: Invert the Windows SSH command choke point to an **allowlist** (superseding v2's `sh -c` denylist). Generic POSIX command builders (`ssh_command`, `ssh_command_owned`, `locator_command` for non-Windows-tagged commands) refuse **every** command addressed to `SshHostOs::Windows` with `"not supported on Windows targets: <purpose>"`; only explicit Windows command constructors produce commands that reach `ssh`.
  Rationale: Prevents unported direct-argv POSIX commands like `["mkdir", "-p", workspace]` (`recovery.rs:21`, `provision.rs:162`) from reaching `cmd.exe` and silently creating a `-p` directory. Keep explicit user-facing gates where wording matters (suspend, checkpoint, Move).
  Date/Author: 2026-12-07 / parent session (amended per MJ Advisor sign-off).

- Decision: Harden Windows SSH quoting as a strict security boundary (superseding v2's embedded-quote preservation): `windows_direct_command_line` quotes **every** argument with `"..."`, **rejects** `"` (because `cmd.exe` has no backslash escape), **rejects** `%`, `\r`, `\n`, `\0`, and commands > 8,191 characters (plus any trailing-backslash / quoted-program rule confirmed by the Milestone 0 quoting probe). On the PowerShell `-EncodedCommand` native-command route, reject empty-string arguments and arguments containing `"` (confirmed by the same probe), enforce <= 8,191 total command characters, and append `if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }` after every native invocation.
  Rationale: Prevents `cmd.exe` injection via `a"&calc&"b` or `%ENV%` expansion, and prevents PowerShell 5.1 native argument mangling.
  Date/Author: 2026-12-07 / parent session (amended per MJ Advisor sign-off).

- Decision: Skip Windows `SshBare` sessions cleanly in `mj-daemon/src/worker_upgrade.rs` with a tracing notice, never holding handoff admission. Select `HarnessRuntimePolicy::Ambient` for Windows `SshBare` targets, resolve `bridge_command` via `mj_harness_install::program_path`, and spawn resolved `.exe`/`.cmd`/`.bat` directly with `Command::new(resolved)` (never hand-rolling `cmd.exe /d /c`). Defer managed clones (`create_managed_worktree: None` -> direct attached checkout with one daemon notice listing all disabled MVP features; `Some(true)` -> explicit unsupported error). Make Windows cleanup fail visibly with a bounded retry loop (no `-ErrorAction SilentlyContinue`).
  Rationale: Smallest safe MVP with no silent degradation and visible failures.
  Date/Author: 2026-12-07 / parent session (approved by MJ Advisor).

- Decision: Measure existing `brokk-mj-worker-runtime` and `brokk-mj-worker` test suites once on `minastirith.lan` before editing `.github/workflows/windows.yml`. Add full packages only if clean; if unrelated pre-existing tests fail on Windows, add a filtered step running the new Windows worker tests and file a GitHub issue for the rest.
  Rationale: Avoids breaking nightly Windows CI on pre-existing Unix-assuming unit tests that have never run on Windows.
  Date/Author: 2026-12-07 / parent session (per MJ Advisor sign-off).

- Decision: Explicitly defer and file GitHub issues (Milestone 0, linked to `#1777` and `#1652`) for all 11 deferred areas:
  1. Owner-only Windows DACLs covering **both** `mj-daemon` and `mj-worker` token/root files (one shared issue).
  2. Graceful external Windows `worker stop` (flush before termination).
  3. Automatic Windows OS detection at session/machine creation (replacing manual `os = "windows"` edit).
  4. Windows `SshBare` managed clones (`worktree.rs`).
  5. Managed Windows harness installation (`mj-harness-install`).
  6. Background Windows worker replacement/upgrade (`mj-daemon/src/worker_upgrade.rs`).
  7. In-place harness reload and profile switch on Windows workers.
  8. Windows checkpoint, suspend/resume, and live Move (`mj-checkpoint`, `authorized_keys`, `quiesce`).
  9. Windows pre-push review gate (`mj-worker-review`), git sandbox, and `gh` rules.
  10. Windows interactive terminal/PTY (`terminal.rs`), CPU accounting (`cpu_usage.rs`), process-table work facts (`work_facts.rs`), and host capacity sampling (`resources.rs`).
  11. Enabling Windows helper sockets & Mjolnir MCP tools (subagents `subagents.sock`, utility MCP `util-mcp.sock`, history MCP, mailbox hooks) and `release.yml` packaging of `mj-worker.exe`.
  Date/Author: 2026-12-07 / parent session (updated with item 7 per MJ Advisor sign-off).


## Outcomes & Retrospective

Native Windows worker MVP is complete across Checkpoint 1a (`8eeaca01f`), Checkpoint 1b (`045672346`), and Checkpoint 2 (Milestones 3 and 4, pending final review and push). Topology uses existing daemon-initiated `SshBare` (`ssh` → `hel.exe worker proxy --root <root>` over stdio). Real hardware E2E on `minasmorgul` ↔ `jbell@minastirith.lan` validated `mj doctor`, direct-checkout notice, content-addressed `hel.exe` upload/cache hit, fake ACP Windows dialect/empty-`mcpServers`/clean-`CODEX_HOME` checks, Windows Git worktree status (`?? hello.txt`), same-PID (`38716`) survival and replay across two daemon restarts + Turn 2, explicit `Refusal` gates on plain `suspend`, `suspend --interrupt`, `resume`, `move`, and managed clone, and clean `mj destroy` preserving the attached repository intact.

Deferred scope and unrelated pre-existing defects are tracked in `#1788`–`#1799`, `#1804` (post-crash job completion without a Toolhelp PPID heuristic), `#1812` (48 pre-existing Unix-fixture test failures in `brokk-mj-worker-runtime --lib` on Windows), and `#1815` (pre-existing Linux controller stand-in 120 s timeout flake). Remaining MVP boundary: Windows sessions run in an attached direct checkout (no managed clone), with no pre-push review gate, no git sandbox or `gh` rules, no Mjolnir MCP tools, inherited `%USERPROFILE%` ACLs (`#1788`), no Windows checkpoint/suspend/resume/Move, and Python fake ACP verification (no real harness binary installed on `minastirith.lan`).


## Context and Orientation

Mjolnir splits execution into two planes. The **control plane** is the **daemon** (`mj daemon-run`, built from `mj-daemon` over `mj-controller`, `mj-session-runtime`, `mj-store`, `mj-targets`, `mj-worker-staging`, and `mj-worker-launch`). It owns the SQLite database, session records, lifecycle operations, HTTP API, and client attachments. The **data plane** is the **worker** (`mj-worker`, built from `mj-worker-bin` over `mj-worker` whose Cargo package name is `brokk-mj-worker-runtime`). One worker process runs per active session on the session's target machine, supervises the agent harness subprocess via the **Agent Client Protocol (ACP)** (newline-delimited JSON-RPC over stdio), owns the durable per-session SQLite relay journal (`DurableRelay`), and stays alive across daemon restarts.

For a remote **bare SSH target** (`TargetLocator::SshBare` in `mj-core/src/targets.rs:4219`), the daemon connects over `ssh`. It stages the worker binary under a home-relative content-addressed store (`.local/share/hel/worker-binaries/<sha256>/hel` on POSIX; `.local\share\hel\worker-binaries\<sha256>\hel.exe` on Windows) and hard-links or copies it into the session's **worker root** (`.local/share/hel/workers/<id>`). It writes `launch.json` (`WorkerLaunchConfig`), `ownership.json`, and `peer.json` plus a staged profile home, launches the worker detached, and attaches over a long-lived `ssh` session executing `worker proxy --root <root>`. The proxy pumps stdin and stdout against `<root>/control.sock` and shuts down its write half on stdin EOF so an in-flight reply drains for up to 500 ms (`mj-worker/src/worker_runtime/unix/supervisor.rs:74-187`).

The **frozen worker control contract** (`mj-worker/src/worker_stop.rs:16-40`) exposes `worker liveness --root <dir>` (`dead`, `starting`, or `alive`), `worker holder --root <dir>` (PID verified against `process_birth` in `worker-startup.json`, or empty), and `worker stop [--kill] --root <dir>` (prints nothing; exits 0 only once stopped). Liveness is decided by taking a non-blocking exclusive lock on `<root>/worker.lock` via `WorkerRootOwner` (`mj-worker/src/worker_runtime/root_owner.rs:18-82`, portable `std::fs::File::lock()`) and checking whether `<root>/control.sock` exists.

Key repository paths:

    mj-core/src/local_sockets.rs                       — Single owner of worker local socket bind, mode, cleanup, diagnostics (#1776).
    mj-core/src/subprocess.rs                          — Windows `ChildJob` (:195-242), `process_birth_identity` (:454), `spawn_detached` (:966).
    mj-core/src/target_path.rs                         — Target path parsing, normalization, joining.
    mj-core/src/config/targets.rs                      — `SshConnection` (:654) and target template validation.
    mj-core/src/targets.rs                             — `SshTarget` (:4121), `TargetTemplate` (:4129), `TargetLocator` (:4178), `worker_root` (:4617).
    mj-core/src/targets/convert.rs                     — `From<&SshConnection> for SshTarget` (:106) and single non-bare OS rejection point.
    mj-core/src/targets/ssh.rs                         — SSH invocation, allowlist choke point, `ControlMaster` leasing, path validation (:680-748), `verify_session_workspace` (:881).
    mj-core/src/worker_launch.rs                       — `HarnessRuntimePolicy` (:53), `WorkerLaunchConfig` (:316).
    mj-core/src/remove_tree.rs                         — `open_dir_nofollow` (called at `unix.rs:1500`).
    mj-harness-install/src/program_path.rs             — Windows-aware `PATH`/`PATHEXT` executable resolver (:8-39).
    mj-store/src/database.rs                           — Current schema revision `COMMAND_RESULTS_REVISION = 185` (:43).
    mj-store/src/database/schema.rs                    — Forward migrations and `MINIMUM_COMPATIBLE_VERSION` (:10, currently 185).
    mj-targets/src/targets/platform.rs                 — `TargetOs`, `TargetPlatform::parse`, `platform_probe`.
    mj-targets/src/targets/worker_daemon.rs            — Control subcommand execution (`liveness`, `holder`, `stop`).
    mj-targets/src/targets/recovery.rs                 — `worker proxy` command builder (:62-109).
    mj-targets/src/targets/cleanup.rs                  — Post-stop directory removal (:242-267).
    mj-targets/src/targets/resources.rs                — Periodic host capacity sampler (`df`/`/proc`).
    mj-worker-staging/src/worker_binary/binary_source.rs — `WorkerBinaryRequirement` (:150), `MJ_WORKER_BINARY`.
    mj-worker-staging/src/worker_binary/binary_select.rs — Remote platform probe and binary selection.
    mj-worker-staging/src/worker_binary/store.rs         — Content-addressed target worker upload/hash/publish.
    mj-worker-staging/src/worker_binary/install.rs       — Staging `launch.json`, `ownership.json`, `peer.json`, and profile home.
    mj-worker-staging/src/worker_binary/harness.rs       — Bare-SSH Git and harness preflight.
    mj-worker-staging/src/worker_binary/launch.rs        — Building `WorkerLaunchConfig` (`launch.json` dialect, `HarnessRuntimePolicy`).
    mj-worker-staging/src/worker_binary/process.rs       — Detached launch (:568-618) and failure probe (:826-915).
    mj-worker-launch/src/worker_launch.rs                — Launch payload assembly.
    mj-controller/src/controller/worktree.rs             — `plan_managed_raw_worktree` (:429).
    mj-controller/src/controller/backend.rs              — `TargetLocator::SshBare` construction (:1077).
    mj-daemon/src/worker_upgrade.rs                      — Background idle worker replacement coordinator.
    mj-worker/src/relay.rs, acp.rs, runtime_event_channel.rs — Pure-Rust runtime state with `#[cfg(unix)]` attrs to un-gate.
    mj-worker/src/worker_runtime.rs                      — `record_startup_step` (:31), `#[cfg(unix)]` module gates (:388-438).
    mj-worker/src/worker_runtime/unix.rs & unix/*        — Shared worker runtime (`apply_profile_configuration` :3702-4117, `requests.rs`, `dispatch.rs`, `supervisor.rs`, `git_env.rs`, `kimi.rs`, `antigravity.rs`, `live_sync.rs`).
    mj-worker/src/worker_runtime/root_owner.rs           — Exclusive `worker.lock`.
    mj-worker/src/worker_runtime/harness_launch.rs       — Harness launch prep (Windows `Ambient` stub).
    mj-worker/src/worker_runtime/review_capture.rs       — Pre-push review capture (Windows stub).
    mj-worker/src/cpu_usage.rs                           — `CpuRead` / `sample_cpu` (Windows `None` stub).
    mj-worker/src/worker_stop.rs                         — `liveness`, `holder`, `stop` implementations.
    mj-worker-bin/src/main.rs                            — CLI enum (:86), login bootstrap (:469-616), dispatch (:766-925).
    mj-worker-bin/tests/worker_proxy_exit.rs             — Real-process proxy half-close (>64 KiB reply) test.
    .github/workflows/windows.yml                        — Windows CI lane (`x86_64-pc-windows-msvc`, workspace clippy at :58).

Environment constraints: isolated test daemons run with `--instance win-worker-mvp` and `MJ_CONFIG_DIR`, `MJ_DATA_DIR`, and `MJ_SESSION_ID` unset on the invocation; every `cargo test` runs outside the restricted sandbox (`BypassSandbox: true`); run checks on the dev profile (`debug_assert!` and overflow checks active); verify every `cargo test` filter reports nonzero tests run; and configure `extra_args = ["-F", "/dev/null"]` on `minasmorgul` SSH commands to bypass the uid-65534 `/etc/ssh/ssh_config.d/20-systemd-ssh-proxy.conf` ownership check.


## Milestones

### Milestone 0: Issue tracking and quoting edge-case probe

Claim `#1777` (self-assign and add `agent-in-progress`) and file concise GitHub issues for the 11 deferred Windows worker areas in the Decision Log (linking `#1777` and `#1652`, using one shared issue for owner-only Windows DACLs covering both `mj-daemon` and `mj-worker`). In parallel, run a brief self-cleaning probe on `jbell@minastirith.lan` testing two quoting edge cases under OpenSSH 9.5p2 before Milestone 3: (a) a `cmd.exe` line starting with a quoted executable path (`"C:\...\python.exe"`) plus a second quoted argument (verifying `cmd /c` quote-stripping rules!), and (b) PowerShell 5.1 passing an empty-string argument `""` and an argument containing `"` to a native executable.

### Milestone 1: Cross-platform `local_sockets`, Windows `process_birth_identity`, named `OwnedJob`, `spawn_detached_worker_windows`, and synchronous Windows `worker_stop`

1. **`mj-core/src/local_sockets.rs`**: Make `SocketGuard(PathBuf)` and `log_socket_operation` cross-platform. Add `LocalListener`, `LocalPendingConn`, `LocalStream`, `LocalReadHalf`, `LocalWriteHalf`, `bind_owned_local_listener`, and `connect_local_stream`.
   - Unix wraps `tokio::net::UnixListener`/`UnixStream` via the existing `bind_owned_unix_listener` (0600 mode, long-path cwd switch) and `connect_unix_stream`, keeping all existing functions and behaviors unchanged.
   - Windows binds `127.0.0.1:0` (`TCP_NODELAY`), generates 32 random bytes (`getrandom`) formatted as 64 lowercase hex ASCII bytes, atomically writes `{"port":<u16>,"token":"<64-hex>","pid":<u32>,"birth":"<win:filetime>"}` to `path` (`atomic_write`) after bind succeeds, and returns `(LocalListener, SocketGuard)`. Both `LocalPendingConn::finish` (inside the caller's per-connection task, never inside `accept`) and `connect_local_stream` perform a fixed-length mutual HMAC-SHA256 handshake (`ring::hmac::HMAC_SHA256`, domain-separated tags over 32-byte client and server nonces, read directly via `AsyncReadExt::read_exact` with no `BufReader` and bounded by a 5-second handshake timeout; authenticated idle streams remain unbounded). `LocalWriteHalf::poll_shutdown` performs true TCP FIN half-close. Document the inherited `%USERPROFILE%` ACL assumption (`#1788`).

2. **`mj-core/src/subprocess.rs`**:
   - Add `#[cfg(windows)]` arm to `process_birth_identity(pid: u32)`: `OpenProcess(PROCESS_QUERY_LIMITED_INFORMATION, 0, pid)` + `GetProcessTimes` (handle closed on every exit path), returning `format!("win:{creation_u64}")`.
   - Replace private `ChildJob` with public `#[cfg(windows)] pub struct OwnedJob(usize)` (non-inheritable `HANDLE`, **only** `JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE`, no `BREAKAWAY_OK`). `Drop` ONLY closes the handle (no polling inside `Drop`!). Provide `assign_current_process_named(name: &str)`, `attach_child(child: &tokio::process::Child)`, and explicit `terminate_and_wait(&self, exit_code: u32, timeout: Duration) -> Result<()>` (captures observed member `SYNCHRONIZE` handles via `JobObjectBasicProcessIdList` verified with `IsProcessInJob` before and during polling without letting a capture error abort `TerminateJobObject`, polls `JobObjectBasicAccountingInformation.ActiveProcesses == 0`, then waits via `WaitForSingleObject` on every captured handle up to `timeout` before returning any deferred error).
   - Add `#[cfg(windows)] pub fn worker_job_name(pid: u32, process_birth: &str) -> String` returning `Local\mj-worker-<pid>-<sanitized-birth>` (no root path, no SHA-256).
   - Add `#[cfg(windows)] pub fn terminate_and_wait_named_job(name: &str, timeout: Duration) -> Result<bool>` (`OpenJobObjectW(JOB_OBJECT_TERMINATE | JOB_OBJECT_QUERY, 0, ...)`, returning `Ok(false)` on `ERROR_FILE_NOT_FOUND`, otherwise calling `job.terminate_and_wait(1, timeout)?`).
   - Add `#[cfg(windows)] pub fn spawn_detached_worker_windows(command: &mut Command, log_path: &Path) -> Result<u32>` (leaving existing `spawn_detached` untouched). Unconditionally sets `CREATE_NO_WINDOW | CREATE_NEW_PROCESS_GROUP | CREATE_BREAKAWAY_FROM_JOB`, disinherits standard handles, and maps `ERROR_ACCESS_DENIED` to an explicit breakaway-denied error.

3. **`mj-worker/src/worker_stop.rs`**:
   - Keep `control_socket_exists(root)` on one predicate: Unix `is_socket()`, Windows verifying `descriptor_owner(&socket) == recorded_worker_with_birth(root)` (single reader/validator in `mj_core::local_sockets`).
   - Share `raw_startup_record(root)` (reads `pid` and `process_birth` from `worker-startup.json` even after leader exit) and `recorded_worker_with_birth(root)` (verifies live process birth) with `recorded_worker(root)`.
   - Implement `#[cfg(windows)] pub fn stop(root: &Path, _term_grace: Duration) -> Result<()>` (both `stop` and `stop --kill` execute synchronous termination):
     - Probe `worker.lock` via `WorkerRootOwner::probe_unlocked(root, || raw_startup_record(root))?`: if `Missing`, return `Ok(())`; if `Unlocked(record)`, drain only that captured `(pid, birth)` generation; if `Held`, wait up to `RECORD_WAIT` for `recorded_worker_with_birth(root)` (same non-generation-fenced contract as Unix `holder_within`, since the controller serializes stop vs. launch per root).
     - Call `terminate_and_wait_named_job(&worker_job_name(pid, &birth), KILL_WAIT)?` (covering the entire job tree — including captured member `SYNCHRONIZE` handles — whenever a handle still keeps the named job open, even after `worker.lock` dropped). Do **not** call `wait_for_process_exit_by_birth` once the named job is gone (`ERROR_FILE_NOT_FOUND`) on an unlocked root, so a recycled PID (e.g. reused by a `SYSTEM`/elevated process) never causes `OpenProcess` `ERROR_ACCESS_DENIED` to block cleanup. Known Windows Object Manager MVP boundary (user declined adding a second persistent external holder process; tracked in `#1804`): do **not** keep a partial Toolhelp PPID walk; if an external crash killed the worker and closed the last job handle before `stop` ran (`ERROR_FILE_NOT_FOUND`), `KILL_ON_JOB_CLOSE` is already terminating the job asynchronously in the kernel, and Milestone 3's retrying `cleanup.rs` (20 × 250 ms) fails visibly with the exact locked path if any file is still held. If `worker.lock` is still held and `OpenJobObjectW` returned `ERROR_FILE_NOT_FOUND`, fail visibly naming `pid` and the job name.
     - Finally poll until `!WorkerRootOwner::is_held(root)?` within `remaining`, failing visibly if still held.

### Milestone 2: Compile the existing `mj-worker` runtime on Windows (Checkpoint 1)

1. Remove `#[cfg(unix)]` gates on pure-Rust definitions across `mj-worker/src/relay.rs` (and submodules inside `relay/`), `mj-worker/src/acp.rs`, `mj-worker/src/runtime_event_channel.rs`, `mj-worker/src/worker_runtime/reload_commit.rs`, and `mj-worker/src/worker_runtime.rs`. If compiling the un-gated bodies on Windows reveals any non-mechanical core semantic redesign errors, **stop and report exact numbers to MJ Advisor** before continuing.
2. Adopt `Local*` across all four worker sockets on **both** Unix and Windows (`unix.rs`, `unix/requests.rs`, `unix/supervisor.rs`, `subagents.rs`, `util_mcp/mod.rs`, `peer_client.rs`, `stand_in_relay.rs`). In `unix.rs`'s accept loop, spawn `pending.finish().await` inside each per-connection task so slow/unauthenticated Windows connections never block `accept`.
3. In `mj-worker-bin/src/main.rs` on Windows (for `WorkerCommand::Run`), immediately after acquiring `worker.lock` (`WorkerRootOwner::acquire`) and **before** the first `record_startup_step(root, ...)`, compute `process_birth_identity(std::process::id())?` and assign the process to `OwnedJob::assign_current_process_named(&worker_job_name(pid, &birth))?`. Keep that `OwnedJob` guard alive in `main()` across `write_worker_exit_record_details` and stderr flush, then `std::mem::forget` it right before exiting so closing the self-assigned `KILL_ON_JOB_CLOSE` handle cannot terminate `worker run` early (which would drop `worker-exit.json` and force exit code `0`); the Windows kernel still closes the non-inheritable handle at process teardown and terminates all surviving descendants atomically.
4. Add **one runtime capability predicate** `fn supports_worker_integrations() -> bool { cfg!(unix) }` consulted by:
   - helper socket binding (`subagents.sock`, `util-mcp.sock`, memory history — **do not bind** those three helper sockets on Windows),
   - `apply_profile_configuration` (`unix.rs:3702-4117` — skip registering Mjolnir MCP servers, mailbox hooks, `gh` rules, and the git sandbox on Windows),
   - `acp::launch_subagent_mcp_socket` and `launch_util_mcp_socket` (`unix.rs:821/829/1661`, `dispatch.rs:1584/1608` — emit no Mjolnir `mcpServers` entries on Windows).
   Using a runtime `cfg!(...)` check keeps the branches type-checked on both platforms with no dead-code warnings.
5. Apply the mechanical OS swaps (`SIGTERM` gated in `unix.rs:2865`, in-place reload refusal + `#[cfg(unix)]` on `remove_tree` reload-candidate GC in `unix.rs` per `#1794` so no un-anchored Windows recursive delete is introduced, `terminate_process_group` gated in `unix.rs:42`, `PermissionsExt::from_mode` gated in `git_env.rs` / `shell_environment.rs` / `tool_cache.rs`, `process_group(0)` gated in `util_mcp/monitor.rs`, raw-FD re-exec/`dup2` gated in `root_owner.rs`, and Windows stdio + `spawn_async_child_in_job` (`CREATE_SUSPENDED` -> `AssignProcessToJobObject` -> `ResumeThread`) with pinned output-copy drain, drain/flush timeout error propagation, and explicit `terminate_and_wait` arm in `unix/supervisor.rs`).
6. Add the 4 narrow Windows leaf stubs: `harness_launch.rs` (plus `project_tools.rs`, `unix.rs:3582`, `worker_runtime.rs:382-383`: `Ambient` merges `config.environment` with case-insensitive `PATH`/`Path` `;`-joining, resolves `bridge_command` via `mj_harness_install::program_path`, and spawns directly via `Command::new(resolved)` without hand-rolling `cmd.exe /d /c`; `Managed` bails explicitly), `review_capture.rs`, `cpu_usage.rs` (`CpuRead` + `sample_cpu` returns `None`), and `worker_stop::suspension` (`wait_for_suspend_signal` returns `std::future::pending()`).
7. In `mj-worker-bin/src/main.rs`, skip Unix `CommandExt::exec` login-shell re-exec on Windows, and add `#[cfg(windows)] Launch { #[arg(long)] root: PathBuf, #[arg(long)] config: PathBuf }` using `spawn_detached_worker_windows` redirected to `<root>\worker-launch-<rand>.log` and printing the child PID.
8. Enable `mj-worker-bin/tests/worker_proxy_exit.rs` on Windows via `mj_core::local_sockets`.
9. **Checkpoint 1 validation gate (must pass before commit + `request_review` + push):**
   - On Linux (`minasmorgul`): `cargo test -p brokk-mj-worker-runtime -p brokk-mj-worker` and `cargo test -p brokk-mj-core local_sockets` and `cargo clippy -p brokk-mj-core -p brokk-mj-worker-runtime -p brokk-mj-worker --all-targets -- -D warnings`.
   - On Windows (`minastirith.lan` via `git archive` scratch copy): the Windows CI lane's exact workspace clippy command **`cargo +1.99.1 clippy --all-targets --features brokk-mjolnir/test-hooks -- -D warnings`**, plus `cargo +1.99.1 build -p brokk-mj-worker`, plus the new Windows tests (`local_sockets`, `subprocess`, `worker_stop`, `worker_proxy_exit`).

### Milestone 3: Linux daemon Windows `SshBare` target support

1. **`SshHostOs` & single validation choke point**: add `SshHostOs` (`Posix` default, `Windows`) on `SshConnection` (`mj-core/src/config/targets.rs:654`) and `SshTarget` (`mj-core/src/targets.rs:4121`), forwarded in `mj-core/src/targets/convert.rs`. Reject `os = "windows"` on every non-bare target kind (`AwsEc2`, `SshHostBare`, `SshPodman`, `SshDocker`, `SshAppleContainer`, `SshNitro`) at **one** choke point during config conversion.
2. **Database schema revision `187`**: add `WINDOWS_SSH_TARGET_REVISION = 187` in `mj-store/src/database.rs` and an O(1) metadata-only forward migration in `mj-store/src/database/schema.rs`, raising `MINIMUM_COMPATIBLE_VERSION` from `186` to `187` (breaking because older daemons updating a Windows session's serialized runtime connection metadata in `environment_workers.runtime_json` at `mj-store/src/database/environments.rs:247-266, 331, 349` would drop `"os": "windows"`). Existing POSIX rows omit `"os"`.
3. **Target paths (`mj-core/src/target_path.rs`, `mj-core/src/path_input.rs`)**: add cross-platform `is_windows_absolute` (`[A-Za-z]:\` or `[A-Za-z]:/`), `has_parent_dir_for_ssh` (checks `..` across both `/` and `\`), `join_for_ssh`, and `text_for_ssh`. Update `validate_bare_project_path` (`ssh.rs:740-748`) so Windows targets accept drive-absolute paths and reject `/...`, while POSIX targets keep rejecting Windows drive paths.
4. **Allowlist SSH command choke point & safe quoting (`mj-core/src/targets/ssh.rs`)**:
   - Generic POSIX command builders (`ssh_command`, `ssh_command_owned`, `locator_command` for default POSIX callers) **refuse every command** targeting `SshHostOs::Windows`, returning `"not supported on Windows targets: <purpose>"` formatted at execution time from the final `command.purpose` (across `ProcessExecutor`, `CancellableProcessExecutor`, `BoundedProcessExecutor`, and streaming/to-file paths) so no unported direct-argv POSIX command (`mkdir -p`, `uname`, `sh -c`, etc.) can ever reach `cmd.exe`.
   - Expose explicit Windows-only command constructors (`ssh_windows_direct_command`, `ssh_windows_powershell_command`) that callers opt into explicitly.
   - `windows_direct_command_line(args: &[String]) -> Result<String>`: quotes **every** argument with `"..."` (no extra outer `""...""` wrapper, per Milestone 0 probe 1b), doubles all trailing backslashes before each closing `"` (per probe 1c; rejects trailing `\` on `args[0]`), rejects empty argv, `"`, `%`, `\r`, `\n`, `\0`, and total length > 8,191 chars.
   - `powershell_encoded_command(script: &str) -> Result<String>`: prepends `$ProgressPreference = 'SilentlyContinue'; $ErrorActionPreference = 'Stop'; `, UTF-16LE base64 encodes, emits `powershell.exe -NoProfile -NonInteractive -InputFormat None -OutputFormat Text -EncodedCommand <b64>`, rejects total length > 8,191 chars. Any helper building PowerShell native-command invocations rejects empty-string arguments, `"`, `\r`, `\n`, `\0`, and trailing `\` (per Milestone 0 probes 2a, 2b, 2d) and appends `if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }`.
5. **Platform probe & `DefaultShell` check (`mj-targets/src/targets/platform.rs`)**: add `TargetOs::Windows` to `TargetPlatform::parse` (accepting `"Windows"`), and update `normalize_architecture` to fold ASCII case (`"amd64"` / `"AMD64"` / `"x86_64"` -> `"x86_64"`, `"arm64"` / `"ARM64"` / `"aarch64"` -> `"aarch64"`). For `SshHostOs::Windows`, run a PowerShell probe checking `HKLM:\SOFTWARE\OpenSSH\DefaultShell` is empty/absent or ends with `cmd.exe` (failing with exact mismatch message otherwise) and printing `"Windows $env:PROCESSOR_ARCHITECTURE"` (e.g. `Windows AMD64` on x64 Windows 11, which `TargetPlatform::parse` normalizes to `TargetPlatform { os: TargetOs::Windows, architecture: "x86_64" }`; pin `Windows AMD64` -> `x86_64` and `Windows ARM64` -> `aarch64` in the platform probe integration test). For `SshHostOs::Posix` on `SshBare`, if `uname -sm` fails, run the PowerShell probe once and if it answers `Windows`, fail with an actionable error naming `os = "windows"` and `config.toml`.
6. **Binary selection & staging (`mj-worker-staging/src/worker_binary/`)**: add `WorkerBinaryRequirement::Windows` (`mj-worker.exe` local, `hel.exe` remote). In `windows.rs` / `store.rs`, store at `.local\share\hel\worker-binaries\<sha256>\hel.exe`; cache hit hard-links/copies without upload; cache miss streams a gzipped tar archive into `C:\WINDOWS\system32\tar.exe -xzf - -C $up` (invoked from PowerShell because PowerShell's own `[Console]::OpenStandardInput()` stalls after ~4 KiB over Windows OpenSSH), verifies `Get-FileHash -Algorithm SHA256`, atomically moves into the content-addressed dir, and hard-links (falling back to copy) into `<worker-root>\hel.exe` (no `icacls`). In `install.rs` / `windows.rs`, write `launch.json`, `ownership.json`, and `peer.json` via the same `tar.exe` stream into a temp dir + atomic move, and unpack staged profile `.tar.gz` via direct `C:\WINDOWS\system32\tar.exe -xzf - -C <profile-home>`.
7. **`launch.json` Windows dialect and controller-side profile staging gate (`launch.rs`, `mj-worker-launch/src/worker_launch.rs`, `harness.rs`)**: preflight `git --version` directly (skip Node/npm login-shell check); select `HarnessRuntimePolicy::Ambient`; format `cwd`, `harness_home`, `additional_directories`, `writable_directories`, and `worker_root` with `\` (`text_for_ssh`); join `PATH` in `environment` with `;` (never `:`); emit no Unix helper sockets or hook entries. **Explicitly gate controller-side staged profile writes in `mj-worker-launch/src/worker_launch.rs` off when targeting `SshHostOs::Windows`** so it does NOT call `configure_staged_review_mcp` (`:377-381`), `configure_claude_mailbox_hook` (`:387`), or `configure_kimi_history_mcp` (`:410-413`), leaves `launch.reviewer_launch = None` (`:970`) and `launch.agent_mailboxes_enabled = false` (`:1051`), and clears `project_memory.history_socket` (`launch.rs:468-515`). Verify with a Linux staging integration test exercising **Claude and Kimi** (not just Codex!) staged profiles against `SshHostOs::Windows`, confirming zero mailbox-hook, review-MCP, or Kimi history-MCP entries are written.
8. **Direct checkout default & session notice (`worktree.rs`, `ssh.rs`, `provisioning.rs`)**: validate project directory (`Test-Path -LiteralPath` + `git -C <dir> rev-parse --verify HEAD` with `$LASTEXITCODE` check). On Windows `SshBare`, `create_managed_worktree: Some(true)` bails explicitly; `None` or `Some(false)` returns `Ok(None)` (direct attached checkout) and emits **one plain daemon notice** at session creation stating: Windows bare session runs directly in the selected checkout (no managed clone) with no pre-push review gate, no git sandbox or `gh` rules, and no Mjolnir MCP tools (subagents, utility/history MCP, mailbox hooks).
9. **Detached launch, control, proxy, cleanup (`process.rs`, `worker_daemon.rs`, `recovery.rs`, `cleanup.rs`)**: invoke each subcommand via explicit `ssh_windows_direct_command` (no `sh -c`, no `nohup`, no legacy-worker shim):
   - detached start (`process.rs`): `<worker-root>\hel.exe worker launch --root <worker-root> --config <worker-root>\launch.json` (passing the staged `launch.json` required by `WorkerCommand::Launch`);
   - control probes (`worker_daemon.rs`): `<worker-root>\hel.exe worker liveness --root <worker-root>`, `<worker-root>\hel.exe worker holder --root <worker-root>`, and `<worker-root>\hel.exe worker stop [--kill] --root <worker-root>`;
   - stdio relay (`recovery.rs`): `<worker-root>\hel.exe worker proxy --root <worker-root>`.
   On readiness failure, read `worker-startup.json` and `worker-exit.json` via PowerShell. In `cleanup.rs`, stop worker if no `StoppedWorkerProof`, then run PowerShell `Remove-Item -LiteralPath $p -Recurse -Force` (guarded by `if (Test-Path -LiteralPath $p)`, **no** `-ErrorAction SilentlyContinue`!) over `<workspace>`, `<worker-root>`, and `<profile-home>` with a bounded retry loop (20 × 250 ms = 5 s) for exiting `hel.exe worker proxy`, failing non-zero with the exact locked path/error if still held.
10. **Doctor, pollers, worker upgrade, and explicit unsupported gates**: `doctor.rs` uses clean Windows probe; `resources.rs` skips Windows capacity polling; `mj-daemon/src/worker_upgrade.rs` skips Windows `SshBare` sessions with a notice and never holds handoff admission; checkpoint, suspend, resume, and Move return explicit `"<op> is not yet supported on Windows targets"` errors.

### Milestone 4: Live end-to-end verification on `jbell@minastirith.lan`, CI update, and Checkpoint 2 push

Sync HEAD via `git archive` to `%TEMP%\mj-win-worker-build` on `jbell@minastirith.lan`, set `set "MJ_BUILD_REVISION=<full-40-char-head-sha>"` (required by `mj-build-id/build.rs` when building from a `.git`-less archive; quote the `set` in `cmd.exe` so no trailing space is captured), run `cargo +1.99.1 build -p brokk-mj-worker`, copy `mj-worker.exe` back to `/tmp/mj-win-worker-e2e/mj-worker.exe`, and start the isolated Linux test daemon (`--instance win-worker-mvp` with `MJ_CONFIG_DIR`, `MJ_DATA_DIR`, `MJ_SESSION_ID` unset, `MJ_WORKER_BINARY=/tmp/mj-win-worker-e2e/mj-worker.exe`).

Configure `%TEMP%\mj-win-e2e\bin\codex-acp.cmd` -> `python.exe fake_acp.py`. `fake_acp.py` must fail the turn if ANY of these assertions fail:
- `cwd` is not a valid Windows drive-absolute path matching `%TEMP%\mj-win-e2e\repo` (`\` separators, no leading `/`).
- `CODEX_HOME` is not a valid Windows path under the staged session profile directory (`\` separators).
- `PATH` does not use `;` separators (detects POSIX `:` corruption).
- `session/new` contains **any** `mcpServers` entries (must be empty!).
- the staged harness home (`CODEX_HOME`) contains **any** Mjolnir MCP server or hook entries (e.g. `config.toml` / `settings.json` referencing `subagent-mcp`, `util-mcp`, `mailbox-hook`, or `history-mcp`).

Exercise and capture evidence for: `mj doctor` (`DefaultShell == cmd.exe`, `Windows x86_64`), `mj new` (notice printed, `hel.exe` uploaded & SHA-256 verified, turn 1 reply + `hello.txt` created + Windows `git status` facts), remote binary cache hit, `daemon stop` + worker still `alive`, `daemon start` + reattach to same PID + replay of turn 1 + turn 2, explicit unsupported errors on checkpoint/suspend/Move, `destroy` with zero leaked `hel.exe`/`fake_acp.py`/test `cmd.exe` processes and `<workspace>`/`<worker-root>`/`<profile-home>` removed while attached `%TEMP%\mj-win-e2e\repo` survives intact. If the user approves a temporary user-local install, run one real-harness turn (e.g. `codex-acp` reusing `.codex\auth.json`) and remove it afterward.

Run `cargo +1.99.1 test -p brokk-mj-worker-runtime -p brokk-mj-worker` once on `minastirith.lan` to measure existing tests: add full packages to `.github/workflows/windows.yml` only if clean, otherwise add a filtered step covering the new Windows worker tests and file a GitHub issue for unrelated pre-existing Windows test failures. Run `cargo +1.99.1 clippy --all-targets --features brokk-mjolnir/test-hooks -- -D warnings` on `minastirith.lan`, clean up all temporary files and stop `--instance win-worker-mvp` (verifying PID exit and untouched default daemon), commit Checkpoint 2, run `request_review`, fix any findings, push to `origin/master`, and dispatch `nightly.yml`.


## Validation and Acceptance

Only integration, tricky-condition, and end-to-end tests are added (`AGENTS.md` compliance). Every `cargo test` filter must report nonzero executed tests:

- **Checkpoint 1 (Windows on `minastirith.lan`):**
  - `local_sockets`: 70-byte `read_exact` `AUTH` preface preserves pipelined bytes immediately after `\n`; rejects wrong/truncated/malformed tokens without stalling `accept`; write-half close delivers a **256 KiB** reply (>64 KiB buffer); `SocketGuard::drop` removes only its own descriptor file.
  - `subprocess`: `OwnedJob::terminate_and_wait` kills a child and its sleeping grandchild and reaches `ActiveProcesses == 0`; `spawn_detached_worker_windows` breaks out of a `KILL_ON_JOB_CLOSE | BREAKAWAY_OK` job and maps `ERROR_ACCESS_DENIED` inside a non-breakaway job.
  - `worker_stop`: `liveness` reports `Dead` (even with stale `control.sock`), `Starting`, and `Alive`; `holder` returns birth-verified PID; `stop` terminates a worker + sleeping grandchild via `Local\mj-worker-<pid>-<birth>` and returns only after `ActiveProcesses == 0`, leader exit, and `worker.lock` unlock — **including** when `worker.lock` is already unlocked while the recorded named job is still live, and immediately after an external `TerminateProcess` on the leader while descendants are tearing down.
  - `windows_worker_lifecycle`: failed `mj-worker.exe worker run` writes `worker-exit.json` and returns non-zero; `acp-supervisor` drains 256 KiB after bridge exit, propagates non-zero bridge exit, and returns non-zero when a descendant holds stdout past the 2 s drain deadline (still killing the descendant via job cleanup).
  - `worker_proxy_exit`: real `mj-worker.exe worker proxy --root <dir>` delivers a complete **256 KiB** reply after stdin EOF (all fake-worker reads/writes bounded with timeouts).
  - Workspace clippy: `cargo +1.99.1 clippy --all-targets --features brokk-mjolnir/test-hooks -- -D warnings` (noting pre-existing `#1310` baseline errors in `mj-daemon/src/daemon/tests.rs`).
- **Checkpoint 1 (Linux on `minasmorgul`):**
  - `cargo test -p brokk-mj-worker-runtime -p brokk-mj-worker` and `cargo test -p brokk-mj-core local_sockets` and targeted `cargo clippy --all-targets -- -D warnings`.
- **Checkpoint 2 (Linux on `minasmorgul`):**
  - Config conversion rejects `SshHostOs::Windows` on every non-bare target kind (`AwsEc2`, `SshHostBare`, `SshPodman`, `SshDocker`, `SshAppleContainer`, `SshNitro`).
  - Generic POSIX SSH command builders refuse every command for `SshHostOs::Windows` with `"not supported on Windows targets: <purpose>"` (including direct-argv `["mkdir", "-p", ...]`).
  - `windows_direct_command_line` quotes every arg (no outer wrapper), doubles trailing backslashes, rejects `"`, `%`, `\r`, `\n`, `\0`, trailing `\` on `args[0]`, and > 8,191 chars; `powershell_encoded_command` rejects > 8,191 chars, and PowerShell native-arg helper rejects empty strings, `"`, `\r`, `\n`, `\0`, and trailing `\`.
  - Controller-side profile staging test for `SshHostOs::Windows` exercising **Claude and Kimi** profiles verifies zero mailbox-hook (`settings.json`), reviewer-MCP, or Kimi history-MCP entries are written (`mj-worker-launch/src/worker_launch.rs`).
  - `target_path` rejects `..` traversal across both `/` and `\` on Windows paths when running on Linux; `TargetPlatform::parse` / `normalize_architecture` maps `Windows AMD64` -> `x86_64` and `Windows ARM64` -> `aarch64`.
  - `mj-store` forward migration reaches revision `187` and rejects older daemons (`MINIMUM_COMPATIBLE_VERSION = 187`).
- **Checkpoint 2 (Live E2E `minasmorgul` <-> `minastirith.lan`):**
  - Full lifecycle listed in Milestone 4, including `fake_acp.py` dialect + empty `mcpServers` + clean staged harness home assertions, daemon restart survival & replay, zero leaked processes, and intact attached repository after `destroy`.


## Idempotence and Recovery

All Windows changes are additive and leave POSIX paths unchanged. On interrupted runs on `minastirith.lan`, always stop the worker tree and wait for teardown **before** deleting any files (`AGENTS.md`): run `hel.exe worker stop --kill --root <root>` (which proves `ActiveProcesses == 0` while the named job is open, waits on the birth-verified leader and snapshot-reachable descendants, and confirms `worker.lock` is unlocked). If `hel.exe` itself is missing or unusable, terminate the full tree with `taskkill /T /F /PID <pid>`, then verify zero matching `hel.exe` / child processes remain via `Get-Process` (and run `hel.exe worker stop --kill --root <root>` if available) before deleting `%TEMP%\mj-win-worker-build`, `%TEMP%\mj-win-e2e`, or any session root. Stop `mj --instance win-worker-mvp daemon stop` and confirm its PID exited before retrying. Every daemon command clears `MJ_CONFIG_DIR`, `MJ_DATA_DIR`, and `MJ_SESSION_ID` so the live default daemon and store on `minasmorgul` are never touched. No PATH entries, registry keys, scheduled tasks, or global packages are modified on `minastirith.lan`.


## Artifacts and Notes

Measured spike facts on `jbell@minastirith.lan` (HEAD `bfd2881fb`):

    Local host:        minasmorgul (LAN 192.168.1.181, Tailscale 100.73.108.9), rustc 1.99.1, mbx 1.32.0, OpenSSH 10.2p1
    Local ssh quirk:   /etc/ssh/ssh_config.d/20-systemd-ssh-proxy.conf owned by uid 65534 -> use extra_args = ["-F", "/dev/null"]
    Remote host:       Windows 11 Pro x64 (10.0.26300 Build 26300), 16C/24T, 63.7 GiB RAM, OpenSSH_for_Windows_9.5p2
    DefaultShell:      registry value empty (cmd.exe); chain powershell.exe <- cmd.exe <- sshd.exe
    Session ID:        SSH session 1, detached child, and SSH session 2 all run in Session ID 0
    sshd inner job:    LimitFlags = 0x2800 (KILL_ON_JOB_CLOSE | BREAKAWAY_OK)
    Outer svc job:     LimitFlags = 0x1800 (SILENT_BREAKAWAY_OK | BREAKAWAY_OK, no kill-on-close)
    Breakaway probe:   first ssh exited in 0.637 s; child PID 41716 alive at 4 s, wrote survived-ssh-exit
    Named job stop:    cross-SSH OpenJobObjectW + TerminateJobObject -> ActiveProcesses == 0 in 0.04 ms (grandchild PID 39372 dead)
    PowerShell 5.1:    -InputFormat None -OutputFormat Text -EncodedCommand + $ProgressPreference='SilentlyContinue' -> clean stdout, empty stderr; native stderr non-terminating; non-zero $LASTEXITCODE does NOT stop
    Binary stdio:      102,400 bytes (all 0..255) exact SHA-256 roundtrip; ControlMaster concurrent mux latency 0.050 s
    Compile floor:     cargo +1.99.1 check -p brokk-mj-worker-runtime -> baseline 0 errors; ungated 228 emitted diagnostics (229 summary)
    Remote toolchain:  rustup 1.99.1-x86_64-pc-windows-msvc, VS 2022 Build Tools (MSVC 14.44.35207, SDK 10.0.26100.0), mbx, git 2.56.0, python 3.15.2, bsdtar 3.8.9

Deferred GitHub issues filed on 2026-12-07 (all linking `#1777` and `#1652`; `#1777` claimed with `agent-in-progress`):

    #1788  Windows owner-only DACLs for both mj-daemon and mj-worker token/root files (shared issue)
    #1789  Windows worker graceful external worker stop (flush before termination)
    #1790  Windows SSH target auto-detect OS at session/machine creation
    #1791  Windows SSH bare target managed clones (worktree.rs)
    #1792  Windows worker managed harness installation (mj-harness-install)
    #1793  Windows worker background idle worker replacement/upgrade (worker_upgrade.rs)
    #1794  Windows worker in-place harness reload and profile switch
    #1795  Windows worker checkpoint, suspend/resume, and live Move
    #1796  Windows worker pre-push review gate, git sandbox, and gh rules
    #1797  Windows worker interactive terminal/PTY, CPU accounting, process work facts, host capacity
    #1798  Windows worker helper sockets and Mjolnir MCP tools (subagents, util-mcp, history, mailbox)
    #1799  Windows worker release packaging for mj-worker.exe (separate from controller-only #1241)
    #1804  Windows worker post-crash job completion without a Toolhelp PPID heuristic
    #1812  48 pre-existing Unix-fixture test failures in brokk-mj-worker-runtime --lib on Windows
    #1815  Pre-existing flaky Linux controller test closing_a_child_recovers_a_turn_that_never_settles_after_cancellation

Quoting probe results on `jbell@minastirith.lan` (OpenSSH_for_Windows 9.5p2, `cmd.exe` default shell):

    cmd.exe 1a (quoted program + quoted args, NO outer quotes):  exit 0, ['hello world', 'C:\\foo bar\\baz']
    cmd.exe 1b (extra outer ""..."" wrapper):                    exit 1, '""C:\Program' not recognized -> DO NOT wrap
    cmd.exe 1c (trailing \\ before closing "):                   exit 0, ['C:\\foo bar\\'] -> double trailing backslashes
    cmd.exe 1c (single trailing \ before closing "):             exit 0, ['C:\\foo bar"'] -> mangled into quote
    cmd.exe 1d (quoted & | < > ^ ( )):                           exit 0, ['a&b|c<d>e^f(g)'] -> literal preserved
    PS 5.1  2a (empty string '' to native exe):                  exit 0, ['before', 'after'] -> DROPPED (reject empty)
    PS 5.1  2b (embedded " in 'say "hi"' to native exe):         exit 0, ['say hi'] -> STRIPPED (reject ")
    PS 5.1  2c ('%TEMP% & | < > ^ ( )' to native exe):           exit 0, ['%TEMP% & | < > ^ ( )'] -> literal preserved
    PS 5.1  2d (trailing \ in 'C:\foo bar\' to native exe):      exit 0, ['C:\\foo bar"'] -> MANGLED (reject trailing \)


## Interfaces and Dependencies

No new external crates are added to `Cargo.toml`. Existing workspace crates used: `windows-sys = "0.61"`, `getrandom = "0.3"`, `ring = "0.17"`, `tokio = "1"`.

In `mj-core/src/local_sockets.rs`:

    pub struct SocketGuard(PathBuf);
    pub struct LocalListener { /* cfg(unix) UnixListener | cfg(windows) TcpListener + [u8; 64] hex token */ }
    pub struct LocalPendingConn { /* cfg(unix) UnixStream | cfg(windows) TcpStream + [u8; 64] hex token */ }
    pub struct LocalStream { /* cfg(unix) UnixStream | cfg(windows) TcpStream */ }
    pub struct LocalReadHalf { /* AsyncRead */ }
    pub struct LocalWriteHalf { /* AsyncWrite with real poll_shutdown write-half close */ }

    pub fn log_socket_operation(path: &Path, operation: &str, error: Option<&anyhow::Error>);
    pub fn bind_owned_local_listener(path: &Path) -> anyhow::Result<(LocalListener, SocketGuard)>;
    impl LocalListener {
        pub async fn accept_pending(&self) -> std::io::Result<LocalPendingConn>;
    }
    impl LocalPendingConn {
        pub async fn finish(self) -> anyhow::Result<LocalStream>; // Windows: read_exact([u8; 70])
    }
    impl LocalStream {
        pub fn into_split(self) -> (LocalReadHalf, LocalWriteHalf);
    }
    pub async fn connect_local_stream(path: &Path) -> anyhow::Result<LocalStream>;

In `mj-core/src/subprocess.rs`:

    pub fn process_birth_identity(pid: u32) -> anyhow::Result<String>; // Windows: "win:<u64 FILETIME>"
    #[cfg(windows)]
    pub struct OwnedJob(usize); // Drop ONLY closes handle; no polling in Drop
    #[cfg(windows)]
    impl OwnedJob {
        pub fn assign_current_process_named(name: &str) -> anyhow::Result<Self>;
        pub fn attach_child(child: &tokio::process::Child) -> anyhow::Result<Self>;
        pub fn terminate_and_wait(&self, exit_code: u32, timeout: std::time::Duration) -> anyhow::Result<()>;
    }
    #[cfg(windows)]
    pub fn worker_job_name(pid: u32, process_birth: &str) -> String; // Local\mj-worker-<pid>-<sanitized-birth>
    #[cfg(windows)]
    pub fn terminate_and_wait_named_job(name: &str, timeout: std::time::Duration) -> anyhow::Result<bool>;
    #[cfg(windows)]
    pub fn spawn_detached_worker_windows(command: &mut std::process::Command, log_path: &Path) -> anyhow::Result<u32>;

In `mj-worker-bin/src/main.rs` (`WorkerCommand`):

    #[cfg(windows)]
    Launch {
        #[arg(long)]
        root: PathBuf,
        #[arg(long)]
        config: PathBuf,
    }

In `mj-core/src/targets.rs`, `mj-core/src/config/targets.rs`, `mj-core/src/target_path.rs`, `mj-core/src/targets/ssh.rs`, and `mj-targets/src/targets/platform.rs`:

    pub enum SshHostOs { Posix, Windows } // default Posix; skipped when serializing if Posix
    pub const WINDOWS_CMD_MAX_CHARS: usize = 8191;
    pub fn powershell_encoded_command(script: &str) -> anyhow::Result<String>;
    pub fn windows_direct_command_line(args: &[String]) -> anyhow::Result<String>;
    pub fn ssh_windows_direct_command(...) -> CommandSpec;
    pub fn ssh_windows_powershell_command(...) -> CommandSpec;
    pub enum TargetOs { Linux, Darwin, Windows }


## Revision History

- 2026-12-07 00:15Z (v1): Initial draft from read-only recon and initial `minastirith.lan` probe.
- 2026-12-07 14:46Z (v2): Revised after MJ Advisor review and live breakaway, named-job, PowerShell stderr, and Windows compile spikes.
- 2026-12-07 14:57Z (v3): Folded in MJ Advisor sign-off amendments A–G and smaller items: worker-side runtime `cfg!(...)` capability predicate + no helper socket binds + fake ACP assertions for empty `mcpServers` and clean staged harness home; compile spike marked as floor (dropped "~15 lines" and `9f36d0f53` attribution); Windows workspace `cargo clippy --all-targets --features brokk-mjolnir/test-hooks -- -D warnings` exit gate; full Linux `cargo test -p brokk-mj-worker-runtime -p brokk-mj-worker` validation for Milestone 2; measure existing worker tests on Windows before editing `windows.yml`; inverted Windows SSH command choke point to an allowlist; hardened `cmd.exe` quoting (quote every arg, reject `"` and `%`, plus quoting probe for quoted program + PowerShell 5.1 empty/`"` args); plain MVP product-gap notice & deferred in-place reload/profile switch; simplified job name to `Local\mj-worker-<pid>-<birth>` created strictly before `record_startup_step`; no polling in `OwnedJob::drop`; `#[cfg(windows)]` gate on `WorkerCommand::Launch`; single OS validation at config conversion; split landing into two reviewed checkpoints (M1–M2, then M3–M4).
