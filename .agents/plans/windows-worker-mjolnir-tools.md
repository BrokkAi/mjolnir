# Give Windows sessions Mjolnir's tools, mailbox, history and pre-push review gate

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. It is maintained in accordance with `.agents/PLANS.md` at the repository root. It implements GitHub issues #1798 and #1796.


## Purpose / Big Picture

A Mjolnir session's agent normally has Mjolnir's own tools: it can start and message child agents (`mj-agents`), ask for a code review (`mj-review`), send messages to other sessions, subscribe to GitHub notifications (`mj-util`), and search earlier sessions (`mj-memory`). Reports from children reach it through a mailbox hook between tool calls. A Git pre-push hook stops it from pushing code that has not been reviewed, and the harness's own settings stop it from editing Git's internal files or running unapproved `gh` commands.

A session on a Windows computer reached over SSH (an SSH target with `os = "windows"`) has none of this today: the worker turns every one of these features off for Windows. After this plan, a Windows session has the same Mjolnir tools, mailbox, history and review gate as a Linux one. The Git sandbox and `gh` rules apply wherever the pinned harness enforces them on Windows, and the session's notice names any harness that does not. Project tools (mise recipes) stay out of scope (issue #1964). To see it working: in a Windows session, ask the agent to list its tools and see the `mj-agents`, `mj-review` and `mj-memory` tools; have it spawn a child and receive the child's report; have it try to push an unreviewed commit to a test remote and see the push refused; call `request_review`, get a clean verdict, and see the push succeed.


## Progress

- [x] (2026-12-11) Reviewer close prepares the daemon-pinned Windows cleanup helper on the recorded host before entering child teardown; a native SSH fixture exercises publication after a daemon upgrade and removal of the reviewer worker and profile. The long-receipt hook fixture sizes its path from the actual Windows temp directory.

- [x] (2026-12-11) The pre-push hook uses the shared Git long-path setting for its own Git calls. A native Windows stacked-receipt push exercises a loose ref beyond MAX_PATH with the calling Git configured to disable long paths.

- [x] (2026-12-11) Windows SSH borrowed-worker cleanup uses the typed cleanup plan and the read-only pinned worker, targeting only the child worker and profile. On minastirith, an unreviewed push of e8caf682 was refused, request_review returned clean, and the same commit pushed to the disposable bare remote; the reviewer worker, profile and report paths were absent afterwards. The isolated daemon was stopped and its PID exited.

- [x] (2026-12-11) Windows review preparation uses the shared Git long-path arguments; native gate-startup tests cover long session-start refs.

- [ ] (2026-12-11) Windows-to-POSIX fetch translates the source path at the daemon boundary, retains the original in the response, and uses the existing worker arguments.

- [ ] (2026-12-11) Windows export of a missing installed worker fails visibly; the target-operations owner plan replaces that fallback. Before enabling Windows Move, port the parked Move rollback receipt inspection to Windows target operations.

- [ ] (2026-12-11) Review fixes leave Windows SSH file-fetch streams uncompressed, route same-host Windows transfers through the daemon, and use the installed control-worker name for fallback. Windows worker installation names every executable with `.exe`. Focused Windows-target and POSIX transfer tests cover both directions and the retry name.

- [ ] (2026-12-11) A native Windows fixture confirmed that Codex profile preparation generates its gh approval rule. Live `gh --version` reached the Mjolnir launcher without an approval request, but the test host has no `gh.exe` on PATH; gh execution and rule enforcement remain unverified. Do not install gh on that host or add anything to its PATH for this test.

- [ ] (2026-12-11) A live Claude candidate staged denyWrite entries for Git configuration and hooks, but the available login leaves `sandbox.enabled` unset and a test write succeeded. Linux also leaves that setting to the user's choice; the rules matter only when the person enables the sandbox. Enforcement by an enabled Claude sandbox on Windows remains unverified.

- [ ] (2026-12-11) Codex's generated Windows Git restrictions passed a native configuration fixture. Live enforcement remains unverified: the available login explicitly selects a custom permission profile that Mjolnir preserves, so the generated profile was not active during the probe. The Windows notice names the uncertainty and the held child-creation and wake gates.

- [ ] (2026-12-11) Windows report-bearing child creation and parked-child wake are gated while reviewers and brief writers remain available, as the user chose. Follow-up #2051 owns target-aware report cleanup, preparing the pinned helper on the parent's host before the first report step, and live spawn-then-destroy and busy-parent-after-daemon-upgrade proofs.

- [ ] (2026-12-11) Windows child report roots use the daemon-pinned, read-only host-store worker and the direct ensure-directory command; local Windows uses the same Go directory operation in process. Windows report reads use target path rules and direct worker argv. An isolated real Codex session spawned a normal child, received `WIN-CHILD-HANDBACK-82EA` and read `WIN-CHILD-REPORT-82EA` from its report; the test session was destroyed and the daemon stopped. Review remains pending.

- [ ] (2026-12-11) Review fixes prepare the Windows seed helper before a child wake acquires its permit; refresh and candidate seeds use a read-only prepared runner (or local in-process operation). Windows profile clearing and candidate manifest staging use direct worker commands. Native refresh/candidate tests pass. Windows SSH Move and resume still require their owners to prepare and pass the runner before the permit when those refusals lift.

- [ ] (2026-12-11) Prepared Windows MCP registration, Claude tool-boundary mailbox, Codex turn-end mailbox, monitor and project-memory gates after isolated live proofs. Review gate remains closed until Windows child cleanup lands and a clean review permits a push; Kimi history registration remains closed. Native endpoint and profile tests and cross-target staging tests pass.

- [ ] (2026-12-11) The target-aware join now applies only to borrowed-child folders; all existing exported path helpers retain their prior behavior. Review pending.

- [ ] (2026-12-11) Restored existing SSH project-path validation and used native absoluteness for child-folder validation; review pending.

- [ ] (2026-12-11) Windows child-path resolution shares the existing component walker and PathBuf rules across hosts. Native comparison, rooted and drive-relative fixtures, Linux tests, Windows vet and lint pass; existing project helpers retain their prior POSIX and drive-path behavior. Review and live child cleanup remain pending.

- [ ] (2026-12-11) Target-path validation and joining recognize Windows UNC and verbatim absolute paths; parent and prefix operations are covered alongside reviewer cwd staging.

- [ ] (2026-12-11) Borrowed-child working directories are joined with target OS rules; the live reviewer exposed a doubled Windows absolute path. Review and live child cleanup remain pending.

- [ ] (2026-12-11) Windows harness launch uses the account environment rather than the SSH process environment (#2043). Native and isolated Codex/Claude checks confirm Git Bash loads its hook, Git runs, and review-enabled launches retain MJ_REVIEW_GATE. The native fixture locates Git through the test process PATH but runs Bash with the account block; remaining integration gates await their live checks and review.

- [ ] (2026-12-11) The target-aware setter writes the overriding spelling, so the Windows launch environment has canonical BASH_ENV names. Native coverage checks those values; Git Bash sourcing with inherited SSH variables remains a separate issue, and live integration acceptance is pending.

- [ ] (2026-12-11) Audited environment-map writes after review: reviewer configuration, worker directives, Git setup and target references use the same OS-aware winner. Focused Linux tests, native Windows regressions, Linux and Windows vet and lint pass; live integration gates remain pending.

- [ ] (2026-12-11) Speculative review fix uses one environment-key winner for staging and worker merges, and sorts the direct and supervised child environments. Native PATH security retest of the reviewed checkpoint passes; the check-in decision and live acceptance remain pending.

- [ ] (2026-12-11) Target-aware environment access now covers execution-policy flags and credential exclusion as well as staging merges; Linux Windows-target security tests and Windows cross-vet pass, with native retest pending the test host.

- [ ] (2026-12-11) Staging merges environment keys using the target OS, so a Windows profile override replaces the matching target key deterministically; POSIX keeps distinct spellings.

- [ ] (2026-12-11) Windows Git launcher preserves an inherited mixed-case Path; native regression and a live isolated Codex git --version check cover the lost-PATH bug.

- [ ] (2026-12-11) Windows worker launch fixtures stage a store and root executable, so launcher preparation reaches the assertions; full native worker validation is recorded with the CI fix.

- [ ] (2026-12-11) Monitor discovery runs before mutation admission and is cancelled and joined during service shutdown; native tests cover blocked Git, checkpoint gate closure and process exit. Live acceptance remains pending.

- [ ] (2026-12-11) After managed-harness M2, the monitor uses the shared session-PATH resolver; native tests cover large output, job termination, missing Git, session-only PATH and blocked resolution. Live acceptance remains pending.

- [ ] (2026-12-11) Ported the real Git clone and linked-worktree sandbox target fixture to Windows; live harness enforcement remains pending.

- [ ] (2026-12-11) Speculative check-in option removes cross-operation recovery: an interrupted swap may leave no seed; abandoned trash is never restored and is swept best-effort. A failed in-process publication restores only its own aside immediately. Awaiting the user decision.

- [ ] (2026-12-11) Seed cleanup warnings are best effort before staging and after publication, and successful SSH helper warnings reach the daemon with session and destination. Live memory proof remains pending.

- [ ] (2026-12-11) Speculative review fix: completed seed publication is reported as success when later stage or local input cleanup fails; native handle-contention test confirms the warning. Awaiting the memory-seed check-in decision; cross-boot fencing remains #1863.

- [ ] (2026-12-11) Sequence publication is synced before the seed swap; native tests cover interruption after recording, moving aside, and renaming, with same-sequence retries, later attempts and torn-record recovery. Live memory proof remains pending.

- [ ] (2026-12-11) Review fix preserves the previous seed beside the destination during publication, restores it on a failed rename. The speculative follow-up removes cross-operation recovery. Native handle-contention tests pass. The earlier runner fixture now checks its stdout write error, as Windows-target lint requires.
- [ ] (2026-12-11) Prepared one native Windows seed operation for creation on local and SSH targets, with streaming, attempt ordering, truncation, cleanup and target-side locking tests. The SSH input is a private temporary file removed after the runner finishes; existing Windows memory opt-outs and integration gates remain in place. Live memory sync remains pending.
- [ ] (2026-12-11) Ported the existing utility HTTP fetch, redirect, decoding and cache tests to native Windows and fixed least-recently-used ordering when clock readings tie; live tool checks remain pending.

- [ ] (2026-12-11) Speculative launcher check-in option keeps Git configuration and identity under the login budget, then performs only recorded launcher store work in the cancellable deadline-free step. Awaiting the user’s decision.

- [ ] (2026-12-11) Launcher preparation reports its own step; Windows store-lock waits have no deadline and cancel with preparation. The live harness and enforcement checks remain pending.

- [ ] (2026-12-11) Review fixes pass staging’s selected Windows store to the worker for local and SSH targets, and reserve launcher delegation for hel.exe so Git aliases keep their arguments.

- [ ] (2026-12-11) Preparing store-pinned Windows launchers that delegate to the current root executable; native tests exercise bootstrap argv, promotion and pin cleanup. Live harness enforcement remains pending.
- [ ] (2026-12-11) Ported utility service lifecycle, local RPC, cron and subscription validation tests to Windows; live tool checks remain pending.

- [ ] (2026-12-11) Ported utility MCP advertisement and local-transport tests to native Windows using the shared local listener, and removed the stale Unix-only request guard; live utility-tool proof remains pending.

- [ ] (2026-12-11) Fixed the shared seed consumer (#2019) to build the baseline from the private replica copy, so replacing the live seed cannot make the initial trees differ. Live memory proof remains pending.

- [ ] (2026-12-11) Review fixes keep an empty Codex hook list as an array through repeated cleanup and update shared assertions for the Windows hook and worker forms. All 1,397 native worker tests were exercised in isolated groups after the full run hit existing Windows-lane failures; the changed mailbox and registration tests passed. Live harness proofs remain pending.
- [ ] (2026-12-11) Prepared target-aware Claude hooks and Claude, Codex and Kimi worker-root registrations, with native Windows tests. Codex removes a retained Mjolnir shell hook and keeps mailbox delivery at turn boundaries; relay tests cover a child report and a session message queued mid-turn. Windows integration gates stay closed; the unique-message proofs against pinned harnesses and live tool checks remain pending.
- [ ] (2026-12-11) Added local-file streaming input to the shared Windows store runner for the memory-seed subcommand; each confirmed-miss retry reopens the file. The Windows seed implementation and live memory proof remain pending.
- [x] (2026-12-11) Switched the Windows case-sensitive authorization fixture to the shared long-path, share-delete opener after it landed on master.
- [ ] (2026-12-11) Memory replica and baseline paths use target OS syntax; direct seeding and live memory checks remain pending.
- [ ] (2026-12-11) Ported review capture and hook tests to Windows and enabled the platform-neutral capture implementation; the live review gate and harness enforcement checks remain pending.
- [ ] (2026-12-11) Windows monitor now runs Git Bash in a Job Object; native output, child termination, missing Git and PATH lookup tests pass. Milestone 3 live acceptance remains pending.

- [x] (2026-12-10 22:30Z) Reconnaissance (report: `.mj/agents/9f349803de056c639c9da6c792711633/recon.md`, not checked in); plan written.
- [x] (2026-12-10 23:40Z) Plan revised after review by the MJ Advisor session (findings in `.mj/agents/dba2eb3b72e9353b7820ed909f8a6de9/windows-tools-review.md` of that session's clone).
- [ ] Milestone 1: transport clients and native path helpers updated; Windows integrations remain gated pending Milestone 2; Linux and Windows MCP, mailbox and path tests pass. Remaining: port applicable worker endpoint fixtures and finish milestone validation. One local transport on every platform for the MCP stdio client, the history client, the mailbox hook and the root-owner probe; `supportsWorkerIntegrations()` removed; endpoint and mailbox test fixtures ported so they run natively on Windows.
- [ ] Milestone 2: managed-harness M2 is on master; target-aware registrations and the Claude and Codex mailbox delivery paths passed isolated live checks. The pre-push review gate and Kimi history remain gated pending their separate live proofs.
- [ ] Milestone 3: children (create, park, wake, close and clean up), session messages, `mj-util` including its monitor, and mailbox delivery, end to end on `minastirith`.
- [ ] Milestone 4: implement Windows GitHub CLI credential handling for harnesses (#1796); reviewer capture, pre-push review gate, and our own Windows path matching for the Git sandbox and `gh` rules; enforcement checked against the pinned harnesses; hook tests ported to Windows.
- [ ] Milestone 5: project memory for new Windows sessions (the initial seed over Windows commands).


## Surprises & Discoveries

- Opening the integration path also reached Claude home exclusion and Unix-only tool-cache setup. The existing account-home selector preserves USERPROFILE on Windows, and the independent tool-cache predicate keeps its cache link disabled there; native tests cover both.

- Observation: Windows can give consecutive utility cache accesses equal clock readings, so timestamp-only eviction can remove the entry just used. One lock-owned sequence now orders cache accesses; wall time still determines expiry.
- Observation: Git for Windows passes a local drive-path push destination to a hook with doubled backslashes. The hook normalizes drive and UNC separators on Windows before comparing destinations, and hashes the configured fetch URL for existing stacked-review identity; different destinations remain distinct.

- Observation: Windows private profiles now pass ownership checks, so the whole harness integration profile phase and staged `gh` rules stay behind the same readiness predicate. Audit: `.mj/agents/79cc29417dfe786cd8d042d9b279e3b5/profile-gate-audit.md`.

- Observation: Windows local authentication timeouts must retain their underlying error so mailbox timing records identify them as timeouts; native transport tests cover authentication timeouts and the hook timing test covers response timeouts.

- Observation: Windows UNC, verbatim and device prefixes imply a root even without a trailing separator. The native path test covers both spellings. Symlink fixtures skip only when Windows reports the specific missing symlink privilege.

- Observation: root ownership locks protect current Windows workers, but the control endpoint probe also protects legacy workers without the lock; use the authenticated local transport on both platforms.

- Observation: the Windows local transport already exists and is tested; what is missing is its use by the clients.
  Evidence: `go/internal/core/local_sockets_windows.go:129-164,175-260` implements a loopback TCP listener on an ephemeral port with a descriptor file (port, 256-bit token, PID, birth time) and a mutual HMAC-SHA256 handshake; `go/internal/core/local_sockets_windows_test.go` covers wrong and reflected proofs, a rogue server, pipelining and half-close. The clients `go/internal/workermcp/mcp_stdio.go:410-420`, `go/internal/workermcp/memory_mcp_history.go:121` and `go/internal/worker/mailbox_hook.go:400-413` dial Unix sockets directly.
- Observation: registrations already pass the descriptor path, never a port or token (`go/internal/worker/acp_launch.go:390-406, 532-601`), and the Claude and Codex hook commands are rebuilt from `os.Executable()` (`go/internal/worker/worker_runtime_subagents.go:832, 1215`), which on Windows is `<worker-root>\hel.exe`.
- Observation: on Windows the worker still writes some profile configuration, because `prepareHarnessEnvironment` calls `applyProfileConfiguration` unconditionally (`go/internal/worker/worker_runtime_unix.go:3359-3385`), which runs the native rules, the Codex and Claude configurators and the Claude Git sandbox (around 3063-3186).
- Observation: our own path matching is wrong on Windows before any harness question. The prefix helper splits paths on `/` only and compares case-sensitively (`go/internal/worker/worker_runtime.go:595-605, 639-645`), so `C:\repo\.git` is one component and ancestor matching fails; the Git sandbox (`worker_runtime_git_sandbox.go:222-226`) and the `gh` rules (`worker_runtime_gh_rules.go:91-94`) use it.
- Observation: most tests this plan relies on are compiled out on Windows by Unix build constraints: `go/internal/workerreview/hook_test.go`, `capture_test.go`, `lib_test.go`; `go/internal/workermcp/mcp_stdio_test.go`, `memory_mcp_test.go`, `memory_mcp_history_unix_test.go`, `subagent_mcp_unix_test.go`; `go/internal/worker/mailbox_hook_unix_test.go`, `worker_runtime_util_mcp_test.go`, `worker_runtime_subagents_test.go`. Porting their fixtures is part of this plan's work.
- Observation: project memory's ongoing sync already goes over the relay (`go/internal/sessionruntime/session_manager_standalone.go:1781, 1852, 1917`); only the initial seed is POSIX scripts (`go/internal/workerstaging/worker_binary_project_memory.go:140-235, 265-286`: `tar`, a lock, staged publish).


## Decision Log

- Decision (2026-12-11): apply the shared core.longpaths Git configuration inside the self-contained review hook as well as the worker Git runner; a caller need not carry the worker’s setting into the hook. The hook keeps its own Git commands and does not change the environment of any earlier hook.

- Decision (parent, 2026-12-11): route Windows SSH borrowed-child cleanup through the existing typed cleanup plan and read-only pinned-store runner. Stop the child before deleting only its worker and profile roots; never touch the parent checkout or upload during cleanup. This extends the target-operations cleanup-plan owner.

- Decision (2026-12-11): review preparation uses checkpoint.HostGitArguments like other host Git operations. Native Windows startup tests found that Git cannot create the long session-start refs under an ordinary profile path unless core.longpaths is enabled. The shared helper owns that setting; checkpoint/archive_git.go and its test helper are supporting changes not assigned to another Windows track.

- Decision (parent, 2026-12-11): use the existing store-fetch protocol for Windows-to-POSIX transfers: map the Windows drive to the first POSIX component and retain the original source for the response; UNC is deferred to #2046. Record the source OS in the in-memory fetched path from the layout used to read it, so a later session move cannot change its interpretation. This adds the needed field to checkpoint/archive_fetch.go, which no parallel plan owns.

- Decision (parent, 2026-12-11): do not retry Windows exports on SSH status 1, which cannot distinguish a missing executable from a worker failure. A missing installed worker can result from an install crash or manual deletion, and the export fails visibly. `.agents/plans/target-operations-owner.md` replaces this fallback with operations using the root worker or pinned store build. The POSIX `InspectWorkerReceipts` path remains unreachable while Windows Move is refused; the work enabling Windows Move must port parked Move rollback receipt inspection to target-aware operations.

- Decision (parent, 2026-12-11): name every Windows worker program with `.exe` in the shared installation-name owner, including `hel-control.exe`, and have the transfer retry use that same name. Windows SSH file streams use direct commands without POSIX gzip or the same-host shell pipeline.

- Decision (parent, 2026-12-11): preserve Linux parity for Claude's sandbox. Mjolnir stages Git allow/deny rules but never enables the person's sandbox; do not change the user's settings or claim the Windows harness enforced rules while its sandbox was not enabled. Linux gives no sandbox notice.

- Decision (parent, 2026-12-11): do not alter the user's Codex configuration or create a profile alias to force a live sandbox test. The available login selects its own permission profile, and neither a per-session setting nor the available Codex overlay makes Mjolnir stage `mjolnir_workspace`. Keep Codex enforcement unverified in the Windows notice until a live proof uses that generated profile.

- Decision (user, 2026-12-11): land the tools change with Windows report-bearing child creation and parked-child wake closed until #2051 supplies target-aware report cleanup and pre-admission helper preparation. Verify both spawn followed by destroy and spawn by a busy parent after daemon upgrade before opening it. Reviewers and brief writers do not use report roots and remain available; a later plan will own shared target operations.

- Decision (parent, 2026-12-11): report preparation uses the existing ensure-directory command through the daemon's pinned read-only host-store runner, so it never depends on the parent worker's build or uploads while registering a child. On local Windows the same Go operation runs in process. A Windows orchestrator cannot select a different bare target today (`daemon_create.go` rejects a bare target other than the parent's), so its host already has the parent's pinned build.

- Decision (tools implementer, 2026-12-11): the report-read path also needs target-aware project splitting in `controller_checkpoint_layout.go` and direct Windows worker commands in `server_runtime_api.go`; neither file is assigned to another Windows track. Extract the existing pinned-digest selection from upgrade-owned `workerstaging/worker_binary_process.go` as approved by the parent. `pathHasRoot` itself is unchanged; its only caller now selects the Windows target rule.

- Decision (parent, 2026-12-11): POSIX parked-child refresh already installs the seed under the session permit (`controller_subagent_park.go` RunAdmitted and `worker_launch.go` refresh); Windows inherits that small seed transfer and lock. Prepare the helper with `workerstaging.PrepareWindowsMemorySeedRunner` before RunAdmitted and use its read-only runner inside. `controller_move_session_execute.go` candidate staging and `controller_resume_restore.go` refresh must prepare and pass the same runner before their permits when their Windows refusals lift; they fail visibly without it today.

- Decision (parent, 2026-12-11): Windows profile clearing uses one direct Go worker subcommand with protected native paths, shared with local Windows; candidate manifest staging uses the existing private-file writer. The supporting changes in `worker_binary_install.go`, `core/windows_profile_clear.go`, and workerbin dispatch were authorized for this review.

- Decision (tools implementer, 2026-12-11): keep Windows Git sandbox and gh approvals gated while opening verified tool, mailbox and memory integrations. Keep the independent Windows tool-cache gate, use the existing account-home choice for Claude instruction exclusion, and leave Kimi history staging closed pending target-aware direct registration and live proof (#2049).

- Decision (user, 2026-12-11): change only the sub-agent folder join, keeping JoinForSSH and all other exported path helper behavior on master.

- Decision (user, 2026-12-11): retain the existing Windows SSH project-path acceptance rules; the child-folder fold uses the target-aware component join and the worker checks its own path with filepath.IsAbs. Windows network-path project support is tracked in #2046.

- Decision (user, 2026-12-11): reuse the existing Windows component walker and PathBuf push for target-aware joins, with one cross-host Windows volume parser based on Go. Preserve textual `.` and `..`; spawn validation and staging share the resolver. Native Windows comparison protects the existing Windows-controller behavior, including drive-relative paths.

- Decision (parent, 2026-12-11): recognize UNC and verbatim Windows absolute paths in the shared target-path owner, so validation, joining and staging agree on every controller.

- Decision (tools implementer, 2026-12-11): apply the existing target-path join to borrowed-child cwd folding in worker_binary_launch.go. This line and its new staging test are not assigned to another plan; the parent was notified under the standing ownership rule.

- Decision (parent, 2026-12-11): align Windows harness launch with the Unix account environment, using the existing non-inheriting Windows account environment rather than filtering SSH variables individually (#2043).

- Decision (parent, 2026-12-11): the target-aware setter removes matching Windows spellings and writes the caller's spelling. Native Windows APIs compare names case-insensitively, while Git Bash and other exact-name readers need the canonical name Mjolnir writes.

- Decision (parent, 2026-12-11): preserve user-supplied MCP server environment maps as raw harness configuration; Mjolnir does not inject or remove variables in those maps. Apply the target-aware winner wherever Mjolnir does change a launch or worker environment.

- Decision (speculative parent recommendation, 2026-12-11): use the target-aware lookup to select each override layer's winner, including retained Windows supervisor environments. Apply base layers from empty to remove duplicates and sort child environment lists. This awaits the user check-in; the process-order correspondence here is for ASCII names such as PATH.

- Decision (parent, 2026-12-11): use one target-aware environment owner for staging and runtime policy, including Muse sandbox flags and credentials. Narrow environment-only changes to the managed-harness preparation and raw launch record were approved and their implementers notified; surrounding logic remains unchanged. Other touched environment files were unassigned under the standing ownership rule.

- Decision (parent, 2026-12-11): fold target-aware staging environment merging into the PATH fix; extend the managed-harness-owned core environment lookup with the target OS and notify that track.

- Decision (parent, 2026-12-11): fix Windows environment-key casing as a separate reviewed change after the live monitor found Git missing. The worker runtime environment, ACP, Git setup and associated test files are otherwise unassigned and are included under the standing ownership rule.

- Decision (speculative parent recommendation, 2026-12-11): never recover trash across seed operations; a crash can leave no live seed. A failed rename-in immediately restores only the current operation’s own aside, while abandoned trash cleanup is best effort. This awaits the user check-in.

- Decision (parent, 2026-12-11): keep the Windows memory-seed publication sequence in its lock file, not in the consumed and retired seed. Append and sync the sequence before the directory swap; a crash may leave the recorded sequence ahead of the live seed, so older attempts fail closed while an equal or newer attempt can retry. Complete lock-file records survive torn appends.


- Decision: use one core Windows seed operation directly on a local target and via an add-only hidden worker subcommand and the shared runner on an SSH target. Core avoids importing workerstaging into mj-worker, which the workerstore boundary now forbids. It retains the target lock, completion marker and boot/sequence ordering. The parent approved the shared workerbin dispatch additions.
  The new core/project_memory_windows_seed.go, workerbin/windows_memory_seed_test.go and workerstaging/windows_memory_seed* files, and the creation seed call in workerlaunch/worker_launch.go, were otherwise unassigned and are used under the standing ownership rule.
  Date/Author: 2026-12-11, tools implementer following parent instructions and the workerstore split.

- Decision: session creation and borrowed-child creation may take the seed lock under their new session's worker permit, matching POSIX creation (#1991). The independently scheduled create does not prolong registration admission if the seed waits. Move and resume seed wiring wait for the milestones that lift their Windows refusals.
  Date/Author: 2026-12-11, parent.
- Decision (speculative parent recommendation, 2026-12-11): retain the login budget and private setup inputs for the Git identity probe and configuration. Record native launcher destinations during setup and link them in a separate cancellable, deadline-free store step, retaining ownership across cancellation. Subject to the open user check-in.

- Decision (parent, 2026-12-11): launcher preparation has its own visible step. Windows store-lock queues have no deadline; cancelling preparation stops the store and Git identity subprocesses. POSIX launcher preparation retains its bounded step.

- Decision (parent, 2026-12-11): the daemon staging path is the owner of the worker store selection. Persist that target path in an optional Windows-only launch field; the worker resolves only a home-relative SSH path against its home. Released POSIX workers see no new field, and no Windows worker has shipped (#1799). If the field is absent, fail clearly; recovery refreshes the launch before restart. Local Windows recovery of a pre-field launch config depends on #2012. The launch config, staging and new test files are otherwise unassigned and included under the standing ownership rule.

- Decision (parent, 2026-12-11): use the existing native launcher policy with store-owned generation pins and a stable bootstrap to the current root worker. Worker-side preparation invokes the existing Windows store subcommands directly; rejected generations use lock-free remove-pin, while removal of an accepted worker root removes its links. The launcher, launcher tests and narrow workerbin dispatch additions are otherwise unassigned and are included under the standing ownership rule.
- Decision (parent, 2026-12-11): fix the shared POSIX and Windows seed consumer under #2019. The worker runtime memory files were otherwise unassigned and are changed under the standing ownership rule.

- Decision: on Windows, Claude uses a direct worker command and argument list. Codex does not install a per-thread mailbox hook; its messages arrive at the turn boundary until the codex-acp fork launches the worker directly. Codex-acp 1.15.1 forwards hooks as TOML; Codex 0.170.0 invokes command hooks through its selected Windows shell, PowerShell, while Claude 2.1.326's SDK accepts a command and args. The notice must explain the Codex timing.
  The shared worker_runtime_subagents_test.go assertions were otherwise unassigned and now verify both platform forms under the standing ownership rule.
  Date/Author: 2026-12-10, parent.

- Decision: defer mj-memory staging and its live tool check to Milestone 5. Milestone 2 checks mj-agents, mj-review and mj-util and proves unique Claude and Codex mailbox messages reach the pinned harnesses.
  Date/Author: 2026-12-10, parent.

- Decision: the Windows memory-seed subcommand uses the shared host-store runner over SSH, with a local file reopened for its confirmed-miss retry and the existing stderr framing. This excludes a stalled pipe producer from the runner. On local Windows, call the same seed operation in-process. The parent authorized this add-only input method in the upgrade track's windows_store_runner.go.
  Date/Author: 2026-12-11, parent.

- Decision: session creation and borrowed-child creation may take the memory-seed lock while owning their new session's worker permit, matching the existing POSIX path and tracked by #1991. The asynchronously scheduled create does not extend the registration admission scope when the seed blocks. Move and resume seed wiring wait for the milestones that lift their Windows refusals.
  Date/Author: 2026-12-11, parent.

- Decision: compute seed siblings and legacy profile-relative memory paths with the target OS; worker-local paths use the same target helpers with the native OS. Added target path helpers and their call sites in otherwise unassigned core/target_path.go and core/worker_launch.go, plus worker_launch_memory_paths_test.go, under the standing ownership rule.
  Date/Author: 2026-12-11, tools implementer after review.

- Decision: form memory replica and baseline paths with target OS path helpers, passing the OS through launch and synchronization. The relevant call sites in worker_binary_launch.go and worker_launch.go were otherwise unassigned and are included under the standing ownership rule.
  Date/Author: 2026-12-11, tools implementer.
- Proposed (pending user check-in): retain master's remote classifier, raw fetch/push equality and receipt hash. On Windows only, an additional comparison accepts unambiguous equivalent drive or UNC paths, while URL, device and verbatim paths stay exact. The receipt continues to hash the configured fetch spelling.
  Date/Author: 2026-12-11, parent recommendation; speculative scratch only.

- Decision: retain the independent Go capture and self-contained shell hook, with one documented destination-identity rule and a cross-implementation test. Normalize separators only in Windows drive and UNC paths; Unix paths keep their exact bytes. Exact destination strings match even when relative, while stacked receipt identities require non-relative destinations.
  Date/Author: 2026-12-11, parent after review.
- Decision: resolve the monitor Git through the session environment before registering a monitor or taking its lock. Extract the shared Git-to-shell lookup in the otherwise unassigned core/test_hooks.go to keep one interpretation of the Git layout.
  Date/Author: 2026-12-11, tools implementer after review.

- Decision: run the Windows agent monitor with Git for Windows Bash in a Job Object, resolving it through the existing Git shell lookup. Interactive user shells are out of scope; no PowerShell is run by the monitor.
  Date/Author: 2026-12-10, user and parent.

- Decision: fail closed on Windows path authorization by folding only the drive or volume prefix; compare all ordinary components by exact spelling and retain case-distinct additional directories. This supersedes the case-insensitive comparison choice. Two spellings of the same path on ordinary NTFS can consequently be denied; #1969 tracks comparison by filesystem identity.
  Date/Author: 2026-12-10, parent session as the safe default while the user is away.

- Decision: Mjolnir runs no PowerShell on Windows targets; target-side steps use direct programs. Interactive user shells are out of scope. The Windows `mj-util` monitor will use Git for Windows bash in a Job Object, resolved like `sessionruntime.POSIXShell`.
  Date/Author: 2026-12-10, user and parent session.

- Decision: gate mailbox requests on Windows until Milestone 2 proves a unique message reaches the pinned harness (Claude at a tool boundary and Codex at turn end). Hooks fail open, while mailbox-request reports the refusal.
  Date/Author: 2026-12-10, user after the round 6 check-in.

- Decision: ship the transport and path work as a clean subset with Windows integrations gated until Milestone 2 supplies Windows registrations. Windows path comparison is case-insensitive; per-directory Windows case sensitivity is a stated limitation tracked by #1969.
  Reconsideration pending: folded path comparisons also affect Git sandbox authorization in case-sensitive directories; do not ship them until the user decides.
  Date/Author: 2026-12-10, user after the round 3 design check-in.

- Decision: move the worker path-helper fix and its native Windows test into Milestone 1. Use filepath rules on the worker, with Windows-only case folding; retain backslash as a normal Unix filename character. The managed-harness track also depends on these helpers.
  The cross-platform regression lives in the previously unassigned `go/internal/worker/worker_runtime_paths_test.go`. Components preserve `..` and leading `.`, following Rust path semantics; they do not resolve parents. Windows comparisons fold case without changing stored components.
  Date/Author: 2026-12-10, parent session after advisor review.

- Decision: every helper connection uses `core.LocalListener` and `core.ConnectLocalStream` (Unix sockets on POSIX, authenticated loopback TCP on Windows). Convert the direct Unix dialers to that API; add no unauthenticated or second transport.
  Rationale: one transport with platform implementations is one mechanism; the Windows implementation is already tested against impersonation.
  Date/Author: 2026-12-10, parent session.
- Decision: remove `supportsWorkerIntegrations()` (`go/internal/worker/worker_runtime.go`) and all its callers' guards. The build-tool cache already has its own predicate, `supportsToolCache()`, landed by the parent in commit 604a5d68f; leave it alone (it stays false on Windows, issue #1293).
  Rationale: the old predicate conflated unrelated capabilities.
  Date/Author: 2026-12-10, parent session after advisor review.
- Decision: hooks and MCP registrations for a Windows target name the worker by its root path (`<worker-root>\hel.exe`), never the content-addressed store path, and start it directly. For Claude Code, use the hook form that runs a program with an argument list (no shell) if the pinned Claude Code supports it; otherwise use the shell form with Claude Code's documented shell selection and quote for that shell. Decide from the pinned package's own code or bundled documentation, not from current online documentation, and record what you found.
  Rationale: the root path survives an in-place worker upgrade (the upgrade track replaces the root name atomically, while store entries change with every build); `cmd.exe` and PowerShell quoting are error-prone (`.agents/plans/native-windows-worker-mvp.md`).
  Date/Author: 2026-12-10, parent session after advisor review.
- Decision: keep the existing pre-push hook, a shell script (`go/internal/workerreview/hook.go`), for Windows. Git for Windows runs repository hooks with its bundled shell. Fix any portability problem in the one script rather than writing a Windows variant.
  Rationale: one hook for every platform; Git for Windows guarantees a shell for hooks.
  Date/Author: 2026-12-10, parent session.
- Decision: our own path matching for the Git sandbox and `gh` rules is fixed for Windows paths (both separators, drive letters and UNC prefixes, case-insensitive comparison on Windows) as part of this plan. Separately, the protections count as working on Windows only after a test shows the pinned harness enforces them there; if a pinned harness emits the configuration but does not enforce it, the Windows notice names that harness and the missing protection, and an issue is filed. The rest of the plan proceeds.
  Rationale: a defect in our own matching is ours to fix and must not be absorbed by the "harness does not enforce" rule; a harness that silently ignores its configuration must be reported, not hidden.
  Date/Author: 2026-12-10, parent session after advisor review.
- Decision: new Windows sessions get project memory like any other session. Existing Windows sessions keep the `NoProjectMemory` value stored in their records; no migration.
  Rationale: the stored value cannot tell a forced opt-out from a user's choice, but no Windows worker has been released (the release bundle carries Linux workers only, `go/scripts/package-release.sh:114-119`; packaging is issue #1799), so only test sessions carry the forced value.
  Date/Author: 2026-12-10, parent session.
- Decision: this plan owns child lifecycle on Windows targets: closing a child and cleaning up after it, and parking and waking a child.
  Rationale: this is the only plan that creates children on Windows, and those paths have Windows refusals no other plan touches.
  Date/Author: 2026-12-10, parent session after advisor review.


## Outcomes & Retrospective

None yet.


## Context and Orientation

Read `AGENTS.md` at the repository root first.

Mjolnir's daemon (`go/internal/daemon`, `go/internal/controller`) owns session records and decisions (children, reviews, messages). Each session's worker (`mj-worker`, `go/internal/worker`) runs on the target computer and starts the harness (the agent program, for example Claude Code). On a Windows target the worker executable is `hel.exe`, run from `<worker-root>\hel.exe` under `%USERPROFILE%\.local\share\hel\workers\`. The worker serves several local helper endpoints, all bound with `core.BindOwnedLocalListener` inside the worker root and closed with the worker: the sub-agent endpoint (`go/internal/worker/worker_runtime_subagents.go` around 4076), the utility endpoint (`worker_runtime_util_mcp.go` around 475) and the project history endpoint (`worker_runtime_unix.go` around 1617). The harness reaches Mjolnir's tools through MCP (Model Context Protocol) servers that are really the worker executable started as a stdio process with a `worker ...` subcommand and an endpoint descriptor path (`go/internal/worker/acp_launch.go:532-601` for mj-util, mj-agents and mj-review; `:390-406` for memory); `go/internal/workermcp/mcp_stdio.go` forwards stdio requests to the endpoint. Some harnesses get these registrations through files staged into their profile home by the daemon (for Kimi, `mcp.json`, `go/internal/workerstaging/worker_binary_staging.go:102`).

The mailbox hook delivers child reports and messages between tool calls. For Claude Code it is a `PostToolBatch` hook staged as a POSIX shell command (`worker_binary_staging.go:164-173`) and completed by the worker (`worker_runtime_subagents.go` around 811); for Codex it is a per-thread `PostToolUse` hook configured through the Codex bridge (`worker_runtime_subagents.go:1205-1220`). The hook leases and acknowledges messages through the worker (`go/internal/worker/mailbox_hook.go:360-413`) so a failed delivery is retried, never lost.

The review gate: when a session that needs review starts, the worker records each repository's starting commit and installs a Git `pre-push` hook (`go/internal/worker/worker_runtime_harness_launch.go:564-615`; the hook is `go/internal/workerreview/hook.go:26-310`, which checks review and override records in Git refs, preserves any earlier hook and its standard input, and refuses unreviewed pushes). Reviews also capture the reviewed trees through the worker's reviewer capture, which is refused on Windows (`go/internal/worker/worker_runtime_review_capture_windows.go:26-28`; the implementation is Unix-only, `worker_runtime_review_capture.go`). The Git sandbox is harness filesystem policy, not a wrapper program: `go/internal/worker/worker_runtime_git_sandbox.go` computes the protected Git directories and the Codex and Claude configurators write deny rules into the harness's settings. The `gh` rules (`go/internal/worker/worker_runtime_gh_rules.go:39-86`) choose per harness where approval rules go.

Children: closing a child reaches a Windows refusal in borrowed-child cleanup (`go/internal/targets/targets_cleanup.go:259`, through `go/internal/controller/controller_environment.go:421` and `:551`). Parking and waking a child are separate paths (`go/internal/controller/controller_subagent_park.go:139, 630-705`; woken from `server_runtime_api_subagent_input.go:313`).

The Windows gates to remove: `go/internal/workerlaunch/worker_launch.go:413-440` (staged reviewer MCP, Claude mailbox hook and Kimi history MCP suppressed), `:1024-1037` (a Windows child's stored reviewer launch discarded), `:1071-1075` (the session-message grant removed), `:1091` (`AgentMailboxesEnabled` false); `go/internal/worker/worker_runtime_harness_launch.go:581-582` ("review gate is not yet supported on Windows workers"); `go/internal/worker/worker_runtime_review_capture_windows.go:26-28`; `go/internal/worker/mailbox_hook.go:400-413`; `supportsWorkerIntegrations()` and its callers (`worker_runtime_unix.go:493, 866, 894, 903, 1820`, `acp_launch_unix.go:15, 28`, `acp_launch.go:390`, and the tests at `acp_tests_requests_test.go:259, 741, 1177`); the root-owner startup probe skipped on Windows (`worker_runtime_unix.go:1862`); the `mj-util` monitor's `sh -c` (`worker_runtime_util_mcp_monitor.go:150`; its Windows variant has no process group, `worker_runtime_util_mcp_monitor_windows.go:20`); project memory forced off at `go/internal/controller/controller.go:1373` and `go/internal/workerstaging/worker_binary_launch.go:452`; and the Windows notice in `go/internal/controller/controller_worktree.go:30-33`. The raw launch record gate at `worker_launch.go:1080` belongs to the suspend/resume track. Project tools (`go/internal/worker/worker_runtime_project_tools_windows.go`) are out of scope (#1964).

The Windows notice currently says two things: the session works directly in the user's checkout instead of a managed clone (that sentence stays until #1791 is done), and Windows sessions have no review gate, Git sandbox, `gh` rules or MCP tools. This plan owns the notice and changes it as features ship.

The Windows test computer is `jbell@minastirith.lan` (Windows 11 x64, OpenSSH 9.5 with `cmd.exe` as default shell, Git for Windows, no Go). Windows facts are in `.agents/plans/native-windows-worker-mvp.md`.


## Parallel work and file ownership

This plan is one of four carried out at the same time by different implementers, each in its own Git worktree: `.agents/plans/windows-worker-suspend-resume-move.md` (#1795), this plan (#1798 and #1796), `.agents/plans/windows-worker-managed-harnesses.md` (#1792), and `.agents/plans/windows-worker-upgrade.md` (#1793).

This plan owns: `go/internal/core/local_sockets*.go`; `go/internal/workermcp/**`; `go/internal/worker/mailbox_hook*.go`; `go/internal/worker/worker_runtime_subagents.go`; `go/internal/worker/worker_runtime_util_mcp*.go`; `go/internal/worker/worker_runtime_root_owner.go`; `go/internal/worker/worker_runtime_review_capture*.go`; `go/internal/worker/worker_runtime_git_sandbox*.go`; `go/internal/worker/worker_runtime_gh_rules.go`; the path-prefix helpers in `go/internal/worker/worker_runtime.go`; `go/internal/worker/acp_launch*.go`; `go/internal/workerreview/**`; `go/internal/workerstaging/worker_binary_staging.go`; `go/internal/workerstaging/worker_binary_project_memory.go`; the integration gates in `go/internal/workerlaunch/worker_launch.go` listed above (not 1080); the project-memory lines in `go/internal/controller/controller.go` (1373) and `go/internal/workerstaging/worker_binary_launch.go` (452); the review-preparation section of `go/internal/worker/worker_runtime_harness_launch.go`; the integration and profile-configuration parts of `go/internal/worker/worker_runtime_unix.go`; borrowed-child cleanup in `go/internal/targets/targets_cleanup.go` (around 259) and `go/internal/controller/controller_environment.go`; `go/internal/controller/controller_subagent_park.go` and the waking path in `server_runtime_api_subagent_input.go`; and the Windows notice in `go/internal/controller/controller_worktree.go:30-33`.

The managed-harness track owns the harness preparation path in `worker_runtime_harness_launch.go` and the runtime policy in `worker_binary_launch.go`; it is replacing the host-`PATH` launch with a managed Node.js and bridge on Windows. No fake harness can stand in for it: the only Go fake bridge depends on the host-`PATH` launch that track deletes. So write code and native tests now, and run this plan's live checks (Milestones 2 to 5) once that track's Milestone 2 is on `master`. Never install a harness or bridge on `minastirith`'s `PATH`. The suspend/resume track owns the rest of `targets_cleanup.go`. Merge conflicts in shared files are resolved by whoever pushes second.


## Plan of Work

Milestone 1 makes the helper connections platform-neutral. Change `go/internal/workermcp/mcp_stdio.go`, `go/internal/workermcp/memory_mcp_history.go`, `go/internal/worker/mailbox_hook.go` and `go/internal/worker/worker_runtime_root_owner.go` to connect through `core.ConnectLocalStream` and use `net.Conn` (or the existing `Local*` stream types) instead of Unix socket types, keeping deadlines and half-close behavior. Check that every server accept loop finishes the authentication handshake before reading a request, drops a connection whose handshake fails, and removes its descriptor on shutdown. Decide whether the root-owner startup probe skipped at `worker_runtime_unix.go:1862` should run on Windows (read what it protects; the root lock may already cover it) and record the answer. Remove `supportsWorkerIntegrations()` and its guards. Port the endpoint and mailbox tests named in Surprises & Discoveries so they use the Local API and run on Windows (remove each Unix build constraint that exists only because of a fixture; keep it where the behavior is genuinely Unix-only), and drive the mailbox stream with more than 64 KiB (`AGENTS.md` "Subprocess Rules").

Milestone 2 makes staging target-aware and removes the launch gates. Everything the daemon stages for a Windows target must use Windows paths (the helpers in `go/internal/core/target_path.go`), the root executable `<worker-root>\hel.exe`, and no POSIX shell syntax. Rework the Claude mailbox hook and Kimi tool registrations to use the direct worker path and arguments chosen in the Decision Log. On Windows, Codex uses turn-boundary mailbox delivery rather than a per-thread shell hook. The Kimi memory registration and history support belong to Milestone 5. Then remove the gates in `worker_launch.go` (413-440, 1024-1037, 1071-1075, 1091), the MCP launch definitions' Unix-only guard (`acp_launch_unix.go`). Replace assertions in `go/internal/workerlaunch/worker_launch_unix_test.go` around line 869 that expect "no integration on Windows" with positive checks of the Windows launch file for Claude, Codex and Kimi. Change the Windows notice so it no longer says MCP tools are missing. Prove it live once the managed harness is on `master`: a Windows session's agent lists the Mjolnir tools.

Milestone 3 proves children, messages and utilities end to end on `minastirith`. Give `targets_cleanup.go:259` and the park and wake paths Windows forms (Windows paths, `hel.exe`, the Windows command builders in `go/internal/core/targets_windows_ssh.go`; never a composed POSIX script). Run the `mj-util` monitor through Git for Windows bash in a Job Object; resolve bash like `sessionruntime.POSIXShell` and report a missing binary. Then show live: the agent spawns a child (which runs on the same Windows target), the child finishes, and its report arrives through the mailbox hook; the child is parked, a message wakes it and it answers; closing the child cleans up its directories; a message sent to the session from another session arrives; `gh_subscribe` is accepted and a monitor command runs; the tools still work after the daemon restarts while the worker keeps running.

Milestone 4 enables review and the protections. Make reviewer capture work on Windows (move the implementation out of its Unix-only file if it has no POSIX dependency, otherwise add a Windows form) and remove the refusal at `worker_runtime_review_capture_windows.go:26-28`. Remove the refusal at `worker_runtime_harness_launch.go:581-582`. Port the hook tests in `go/internal/workerreview` (`hook_test.go`, `capture_test.go`, `lib_test.go`) so they run on Windows with Git for Windows, and fix the script where they fail (watch `mktemp`, `/tmp`, executable bits, `core.hooksPath`, linked worktrees and paths with spaces). Fix the path-prefix helpers in `worker_runtime.go` for Windows paths (Decision Log) and add a native test with drive letters, mixed separators, UNC paths and case differences against the Git sandbox's ancestor matching and the `gh` rules. Then check enforcement against the pinned harnesses on `minastirith`: an agent request to edit `.git/config` or a file under `.git/hooks` is denied, an ordinary source edit works, and a `gh` command outside the rules asks for approval. Where a harness does not enforce on Windows, follow the Decision Log (notice plus issue). Change the Windows notice to match.

Milestone 5 restores project memory for new Windows sessions. Remove the forced `NoProjectMemory` for Windows at `controller.go:1373` and the launch suppression at `worker_binary_launch.go:452`. Give the initial seed in `go/internal/workerstaging/worker_binary_project_memory.go` (140-235 and 265-286) a Windows form: the transfer with the existing `tar.exe` staging, the lock and the staged publish with worker subcommands or the Windows command builders; no POSIX shell. Ongoing sync already goes over the relay. Prove that a new Windows session's agent can read a memory written earlier on the host, and that a memory it writes appears on the host afterward.


## Concrete Steps

Work in your own worktree, created once from the repository root (no new branch; a detached worktree):

    cd /home/jonathan/Projects/mjolnir/.mj/clones/68dca3b00a2dc2768c9e8bf23a9c0eff
    git fetch origin
    git worktree add --detach .mj/worktrees/win-tools origin/master
    cd .mj/worktrees/win-tools

Run every `ssh`, `scp`, `curl`, `gh` and `go test` command outside the restricted sandbox (with escalated permissions). If you cannot escalate, stop and report that to the parent.

Fast checks on Linux, from `go/`:

    scripts/go-dev build ./...
    scripts/go-dev test ./internal/worker ./internal/workermcp ./internal/workerreview ./internal/workerlaunch -run '<filter>' -count=1
    scripts/go-dev vet ./internal/worker ./internal/workermcp ./internal/workerreview ./internal/workerlaunch ./internal/core ./internal/controller ./internal/targets
    GOOS=windows go vet ./internal/worker ./internal/workermcp ./internal/workerreview ./internal/workerlaunch ./internal/core ./internal/controller ./internal/targets
    GOOS=darwin go vet ./internal/worker ./internal/workermcp ./internal/workerreview ./internal/workerlaunch ./internal/core
    gofmt -l internal/
    mise exec -- golangci-lint run ./...

Native Windows tests (no Go on `minastirith`): from `go/`,

    GOOS=windows GOARCH=amd64 go test -c -o bin/wintest/workerreview.test.exe ./internal/workerreview
    ssh jbell@minastirith.lan "mkdir %TEMP%\mj-win-tools-1"
    scp -r bin/wintest/workerreview.test.exe internal/workerreview/testdata jbell@minastirith.lan:AppData/Local/Temp/mj-win-tools-1/
    ssh jbell@minastirith.lan "cd /d %TEMP%\mj-win-tools-1 && workerreview.test.exe -test.run \"<filter>\" -test.v -test.count=1"

(omit `testdata` when the package has none). Check that the filter ran tests. Delete the scratch directory afterward. `cmd.exe` limits a command line to 8,191 characters; copy long scripts as files.

A Windows worker for live tests:

    cd go
    scripts/build.sh
    GOOS=windows GOARCH=amd64 MJ_GO_PACKAGES=./cmd/mj-worker MJ_GO_OUTPUT="$PWD/bin/windows" scripts/build.sh
    cp bin/windows/mj-worker.exe bin/mj-worker-x86_64-pc-windows-msvc.exe

(the daemon looks for `mj-worker-<triple>.exe` beside `mj`; `go/internal/workerstaging/worker_binary_binary_source.go:163-170`). Use an isolated instance named `win-tools` for every live command, with the session shell's overrides cleared:

    env -u MJ_CONFIG_DIR -u MJ_DATA_DIR -u MJ_SESSION_ID go/bin/mj --instance win-tools ...

Add a bare SSH target for `jbell@minastirith.lan` with `os = "windows"` to that instance's `config.toml` (keys in `go/internal/core/config_targets.go`; `.agents/plans/native-windows-worker-mvp.md` Milestone 4 shows the target used before). For the review-gate test, create a local bare repository in a scratch directory on `minastirith` and use it as the session checkout's `origin`. Use the user's real profile names for any real harness; never create a second profile name pointing at an existing login. Stop the instance's daemon when done and confirm its process exited.

Other tracks use `minastirith` at the same time with their own instance names. Never delete anything under `%USERPROFILE%\.local\share\hel` by hand; remove your sessions with `mj destroy`.

Commit each milestone in the worktree when its checks pass, then call `request_review` for the worktree root. Fix findings you agree are real. If you believe a finding should be declined, send the parent your reason and wait for its decision before calling `override_review`. After a clean review, push with `git push origin HEAD:master`. If the push is rejected, run `git fetch origin && git merge origin/master`. A merge without conflicts may be pushed after you rebuild and rerun your focused tests; a merge in which you resolved conflicts or edited anything needs `request_review` again before the push hook accepts it. Never rebase and never skip hooks. After a push that changes Windows code, dispatch the native lane: `gh workflow run go-windows.yml --ref master -f isolate="./internal/worker ./internal/workermcp ./internal/workerreview"`. If three review rounds in a row are not clean, stop and report to the parent; do not request a fourth. Update this plan's living sections in the same commits as the work they describe.

Interface text: refusal and notice strings the daemon writes, including the Windows notice, stay plain English strings for now (daemon-written text is not yet translated; `.agents/plans/interface-languages.md` Milestone 6). Anything you add to the TUI, CLI or web viewer must use `l10n` as `AGENTS.md` "Interface text" describes, with every catalog filled in the same commit.


## Validation and Acceptance

Milestone 1 is accepted when the ported endpoint and mailbox tests pass on Linux and natively on `minastirith`, including the more-than-64-KiB mailbox case, and `rg -n 'net.Dial\("unix"|DialUnix|UnixConn' go/internal/workermcp go/internal/worker` shows no direct Unix dialing left outside `_unix` files.

Milestone 2 is accepted when, in a live Windows session in `win-tools` running the managed harness, the agent asked "List the names of your MCP tools" names tools from `mj-agents`, `mj-review` and `mj-util`, and the staged files name `<worker-root>\hel.exe`, not a store path. A unique message must reach Claude at a tool boundary and Codex at turn end. The `mj-memory` check is in Milestone 5.

Milestone 3 is accepted when the live Windows session spawns a child that answers "CHILD-OK"; the parent session receives that report between tool calls without being prompted again; a message to the parked child wakes it and it answers "WOKEN-OK"; closing the child removes its worker and profile directories; a message sent from another session in the same instance arrives; a monitor command runs; and the same calls work after `mj --instance win-tools daemon restart`.

Milestone 4 is accepted when, in a live Windows session, `git push` of an unreviewed commit to the scratch remote is refused with the gate's message; `request_review` followed by a clean verdict lets the same push through; an earlier `pre-push` hook still runs; the ported hook tests and the new path-matching test pass natively; and the enforcement results for each pinned harness are recorded in this plan, with issues filed for any harness that does not enforce.

Milestone 5 is accepted when `mj-memory` appears in the live Windows tool check, a new Windows session reads a project memory written on the host, and a memory the session writes reaches the host.


## Idempotence and Recovery

All changes are code; live tests use only the isolated instance and scratch directories, which can be deleted and recreated. If a live session breaks, destroy it with `mj --instance win-tools destroy <id>`. Stop the isolated daemon at the end.


## Artifacts and Notes

Record here the hook form chosen for Claude Code and Codex with the evidence from the pinned packages, the root-owner probe decision, the per-harness enforcement results, and short transcripts of the live acceptance runs.


## Interfaces and Dependencies

At the end of this plan `supportsWorkerIntegrations()` no longer exists; every helper client connects through `core.ConnectLocalStream`; `go/internal/workerlaunch/worker_launch.go` has no Windows integration gate; `go/internal/worker/worker_runtime_harness_launch.go` has no Windows review refusal; reviewer capture works on Windows; the path-prefix helpers handle Windows paths; and child close, park and wake work on Windows targets. No new Go package is created.


Revision note (2026-12-10, first version): written by the parent session from the Track B reconnaissance.

Revision note (2026-12-10, second version): folded in the MJ Advisor review. Removed the fake-harness option and tied live checks to the managed-harness track's Milestone 2; added reviewer capture, the `mj-util` monitor, the root-owner probe and the path-prefix defect; moved child close, park and wake into this plan; required the root `hel.exe` path in registrations; listed the tests that need porting; narrowed Milestone 5 to the initial seed; put project tools out of scope (#1964); gave this plan the Windows notice; noted the parent's `supportsToolCache()` commit; added the darwin vet and lint checks, the re-review rule for conflict merges, and the interface-text rule.
