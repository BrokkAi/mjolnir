# Run every harness on a Windows worker from Mjolnir's managed, pinned installation

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. It is maintained in accordance with `.agents/PLANS.md` at the repository root. It implements GitHub issue #1792.


## Purpose / Big Picture

Mjolnir runs coding agents ("harnesses" such as Claude Code, Codex and Kimi Code) inside sessions. A session can run on a Windows computer that the Mjolnir daemon reaches over SSH: an SSH target whose configuration says `os = "windows"`. Today such a session starts whatever harness program it finds on the Windows computer's `PATH`. The user must install Node.js and the exact agent bridge packages by hand, at versions Mjolnir never checks, and Mjolnir's guarantees about each harness (tested only against the pinned version) do not hold.

After this plan, a Windows session gets its harness the same way a Linux or macOS SSH session does: the session's worker downloads Mjolnir's pinned Node.js and pinned harness packages into a cache on the Windows computer, verifies their checksums, and starts them directly. Nothing has to be installed on the Windows computer except Git for Windows. To see it working: on a Windows computer that has no Node.js and no `claude` or `codex` program, create a session with a Claude profile on that Windows target, send a prompt, and get an answer; the worker log names the managed Node.js and bridge under the Windows cache directory; a second session starts without downloading again.

This plan is the critical path for three other plans running in parallel: their live tests need a real harness on Windows, which exists only after Milestone 2 of this plan is on `master`. Push Milestone 2 as soon as it is accepted.


## Progress

- [x] (2026-12-11) Recovery preparation: the user dropped pre-start recovery preparation in [#2015](https://github.com/BrokkAi/mjolnir/issues/2015); restarted workers prepare their harness during startup on every platform. The Windows disk-full recognition and recovery gap is tracked in [#2038](https://github.com/BrokkAi/mjolnir/issues/2038).
- [x] (2026-12-11) M5 round 7: the Windows runner exits itself after the observer verifies and acknowledges its child identities. The native venv test passes; disabling the runner job makes the suspended-child case fail as expected. Full pinned checks pass on Windows and Linux.
- [x] (2026-12-11) M5 round 6: the Windows observer requires every recorded process to be verified and running before killing the runner; complete newline-terminated readiness records prevent partial reads. A deliberately early-exiting child is rejected natively.

- [x] (2026-12-11) M5 round 5: the runner-kill observer records and verifies each PID's creation time before retaining a process handle. A native mismatch regression, both runner-kill cases and the full Windows/Linux checks pass.

- [x] (2026-12-11) M5 round 4: the runner owns a non-inheritable kill-on-close Windows job before spawning children. A native observer confirms that killing only the runner stops both a suspended unassigned child and an already spawned grandchild.

- [x] (2026-12-11) M5 round 3: only a zero-status normal shutdown counts; Windows failure cleanup waits until its job is empty and reports any test home it cannot remove. Native timeout fixture, pinned Windows check and Linux check pass.

- [x] (2026-12-11) M5 review: CLI and bridge exit normally after stdin closes before refresh and credential assertions; the positive control follows the same shutdown. Native Windows and Linux checks pass.

- [x] (2026-12-11) Milestone 5: the stripped-credentials check passes against pinned managed Claude and its ACP bridge on minastirith and on Linux, including its refresh-token positive control.
- [x] (2026-12-11) M4 round 1: resume repair retains its Windows preparation skip; definite helper non-start cleans private staging, while transport loss and incomplete execution retain it.
- [x] (2026-12-11) M2 Windows CI follow-up: two home-mapping fixtures use native target paths, matching the target-aware home calculation on Windows and POSIX.
- [x] (2026-12-11) M4 upgrade preparation: Windows uses the prospective candidate to prepare its managed harness before replacement, and checkpoint-only launches skip preparation. The separate recovery preparation proposed in #2015 was subsequently dropped.

- [x] (2026-12-11) M2 round 6: target parent and join preserve textual dot components; shared memory-path tests, POSIX symlink resolution and native Windows Muse home coverage pass.

- [x] (2026-12-11) M2 round 5: Claude instruction exclusion uses the worker's home resolver over the merged launch environment, including Windows USERPROFILE precedence.

- [x] (2026-12-11) M2 round 4: merged native credential launchers and current master, including the worker store move and shared Node shebang parser. Windows managed bridges pass interpreter flags through the shared parser; native installer and credential tests pass.

- [x] (2026-12-11) M1 CI follow-up: Windows skips the two not-yet-available native artifact metadata checks and three Linux-image shell fixtures; the same five tests still run on Linux.

- [x] (2026-12-10 22:30Z) Reconnaissance (report: `.mj/agents/66414dddf1921dc29a7ef9093860ef1b/recon.md`, not checked in) and the parent's artifact checks; plan written.
- [x] (2026-12-10 23:40Z) Plan revised after review by the MJ Advisor session (findings in `.mj/agents/1285b37b007a2bf3321e0f89ee21c094/findings.md` of that session's clone).
- [x] (2026-12-11) Milestone 1: Windows Node zip installation, cache roots from the passed environment and npm through `node.exe`; Windows Node fixtures and zip rejection test passed on minastirith.
- [x] (2026-12-11) Round 7: shared Windows file opens preserve delete sharing and support extended-length paths; interrupted repair and opener tests pass natively with unprefixed paths over 260 characters.
- [x] (2026-12-11) Round 8: npm invokes the already-resolved managed Node path directly, independent of PATH and PATHEXT.
- [x] (2026-12-11) Round 9: Windows lease names mark published installs; missing-lease partial trees are removed and republished under the install lock.
- [x] (2026-12-11) Round 11: concurrency fixtures release paused extraction and installer locks and wait for their goroutines on every test exit, before temporary directories are removed.
- [x] (2026-12-11) Round 12: cached Node health checks run under the install lock; baked availability means a directory exists, and managed Node on POSIX PATH bypasses the ambient probe.
- [x] (2026-12-11) Round 13: Windows repair and collection release the exclusive lease before unlinking under the install lock; native legacy-disposition and POSIX executable-decoy regressions pass.
- [x] (2026-12-11) Round 14: a missing pinned cache entry uses a healthy baked runtime without creating a lock; a lockless read-only cache also falls back to baked content.
- [x] (2026-12-11) Round 15: one toolchain decision carries exact absolute executable paths and any cache lease through selection, installation, launch, login, quota and discovery. Relative PATH, inaccessible baked content, source ordering and image-only behavior pass on Linux; Windows repair, deletion and concurrent lease tests pass natively on minastirith.
- [x] (2026-12-11) Round 16: Node shims resolve once to the real interpreter for installation and bridge launch, native JavaScript entrypoints acquire an interpreter during preparation, and cached hits collect obsolete installs once their lease is released. Focused Linux and native Windows regressions pass.
- [x] (2026-12-11) Round 17: npm and npx probes use the same real-interpreter-first installation PATH as npm itself, including shell launchers that invoke `node` by name. Project tools are restored for the final harness launch.
- [x] (2026-12-11) Round 18: login and container fixtures answer the combined Node probe, image toolchain selection rejects symlinks into managed caches, and cache hits sweep abandoned staging under the install lock.
- [x] (2026-12-11) Round 19: image Node demand follows the resolved program, with bundled harness version bounds and no npm requirement; custom native and JavaScript launches retain their distinct requirements.
- [x] (2026-12-11) Round 20: provider inspection and freezing follow the selected bridge, and cache housekeeping errors warn without rejecting a healthy leased runtime.
- [x] Milestone 2: managed Windows bridges and session-creation preparation landed as bdae69479. Claude and Codex answered on `minastirith`, and a second Claude session reused the cache. Windows storage tracking is #1967.
- [ ] Milestone 3: native Kimi Code, Grok and Muse Windows artifact support was folded into Milestone 2 after review; their live answer proof remains pending usable account quota and login.
- [ ] Milestone 4: managed upgrade preparation landed as 56bbea098; the upgrade track's Milestone 3 joint live proof remains. Windows space measurements are deferred to #1967.
- [x] Milestone 5: Claude stripped-credentials check landed as b5bd902d7 and passed on Windows and Linux.
- [x] (2026-12-15) OpenCode launches on Windows: the pinned `windows-x64` artifact installs `opencode.exe`, the managed launch starts it directly with ACP args, and the worker runs `opencode auth import --standalone` before each bridge starts in place of the POSIX shell wrapper. The Windows refusal and the separate OpenCode reviewer refusal are removed.


## Surprises & Discoveries

- The pinned Windows Claude executable honors the proxy for its refresh endpoint: the synthetic refresh-token control reaches the local refusing proxy. No real credentials are used.
- On Windows SSH, loss of a helper's completion marker is ambiguous: the target process may still use its private files. The candidate and configuration remain registered for the daemon's lifetime so the existing sweep leaves them alone.

- Master gained native Windows credential launchers (#1994). The merge keeps those launchers with M2's inherited-variable exclusions and local managed-cache fixture. A native comparison found Git Bash can bypass the launcher through PATH; #2018 tracks it. The proposed pre-start cold-cache recovery work in #2015 was subsequently dropped.

- M2 review found Codex can select any named permissions profile and inherited Git environment variables can be reintroduced by launch composition. The staged filter now visits every permissions profile; the credential-free setup records removed names in the existing supervisor exclusion list, including inherited indexed Git config and GitHub tokens.

- A Linux controller previously calculated a nested Windows profile home using Linux path separators, so native Muse could not read its staged login. The controller now asks the single core environment calculation to use the target OS. Its first native retry authenticated and reached the same quota limit as the Linux control.

- Round 18 selection audit: a healthy cache hit retains the old install path's abandoned-staging sweep and obsolete-directory collection while holding its install lock. Fake Node scripts used by login and container preparation now answer the combined probe; the remaining version-only fakes are used by shell preflight, a deliberately blocked cancellation probe, cache health, or a freeze test with an already-selected runtime. Image selection excludes symlinked managed binaries before executing them.

- The baked-Node preflight used to execute the writable cache without its lock, even when no baked runtime existed. Cached health is now decided in the locked installer; only immutable baked metadata is checked before it. The other executable probes are for ambient/image programs, a managed Node held through its runtime lease, or a private staged install while its install lock is held. POSIX ambient Node probing also skips a selected path inside the managed cache (including symlinks to it).
- Interrupted collection can leave valid entrypoints in a partial tree. On Windows only staged publication creates a lease, and resolution, repair, collection and supervisors open an existing lease without recreating it. Under the install lock, a missing lease permits removal and retry. Baked installs and POSIX leases retain their existing rules. Native Node coverage removes a non-entrypoint file and the lease, then checks that resolution restores the file from the archive and publishes a fresh lease.
- A Windows PATHEXT without `.EXE` made the installer's redundant PATH lookup discard the managed Node path. npm installation and its script-status check now use the selected runtime's explicit path; ambient PATH lookups remain only for ambient programs.
- The installer's direct CreateFile calls bypassed Go's long-path handling. The shared opener converts to an extended-length path while preserving the original spelling in its file name and errors; the existing-only lease open still reports fs.ErrNotExist after removal.
- Windows lease and file-semantics audit: all installer lock/lease opens use one helper with READ|WRITE|DELETE sharing. Installation, Node resolution and supervisor lease acquisition take their shared leases under the install lock. Repair and collection acquire an exclusive lease, release it, then remove the marker and tree while retaining the install lock. A partial tree has no marker and cannot be leased; a later resolution removes it and republishes. Windows supervisors acquire both harness and Node leases before launch.
- Rename/removal audit: Node and harness publication rename a private staged directory to an absent install name under the install lock, and their lease file is closed before rename. POSIX repairs retain atomic set-aside; Windows deletes in place. Windows GC releases the exclusive lease and then removes its name while keeping the install lock. Speech has its own install lock and removes an invalid destination before staged publication; staging and npm-cache cleanup happens after their work exits. Mise is Linux-only. Windows Node zip rejects links; the tar symlink path, harness link rewriting, Grok agent symlink, execute-bit validation and worker cache symlinks must remain off the managed Windows path in Milestones 2/3. Native minastirith tests cover interrupted repair, competing resolution and supervisor leasing, obsolete GC and live leases; Windows CI must run the same tests after push.

- Review round 4 found speech shares the harness cache helper but must retain its shipped XDG/HOME location on Windows. Speech now uses the legacy base; harness and Node alone use LocalAppData. Other callers are harness preparation, quota prewarming (controller layering is #1966), Linux-only mise, and tests.
- Windows environment-read audit: harness installation now uses `core.LookupEnvironment` for HOME, PATH, GROK_HOME, mirror overrides, proxy/no-proxy and test artifact/baked-root overrides; program lookup does so for PATH and HOME. Worker harness launch uses it for temporary-directory selection, PATH, CODEX_PATH and cache settings. The two remaining literal PATH reads in `login_environment.go` are Unix-only shell discovery and its Unix shell-output parser. Direct map writes remain assignments; exact-key reads while iterating a map serialize or compare the specific key rather than select a variable. Manifest and script-status maps are JSON, not process environments. Managed Node PATH output keeps the selected spelling. A semicolon in the Node directory is quoted; inherited PATH is otherwise unchanged.

- Session creation and worker-file preparation run managed installation before starting the worker, so its 300-second native-session startup deadline does not cut off the cold install. npm has its own existing 15-minute install timeout; an installer error is returned by provisioning.
- Review round 2 found nondeterministic duplicate Windows environment keys. After the third review check-in, worker cache and PATH use deterministic lookup; existing controller quota layering remains in #1966.
- Review round 1: the Windows checksum fixture explicitly checks its zip and node.exe layout. Controller environment layering is deferred to #1966 after the third review check-in.
- The existing cache-root API accepted only XDG/HOME strings, so it could not honor the supplied Windows environment; all callers now pass their environment map, including the account quota lookup.

- Observation: every harness Mjolnir manages publishes a Windows x64 build at its pinned version, so no harness needs the host-installed launch.
  Evidence (parent, 2026-12-10, plain HTTPS requests): `https://storage.googleapis.com/grok-build-public-artifacts/cli/grok-1.0.89-windows-x86_64.exe.zst` returned 200 (`windows-x86_64` without `.exe` returned 404); `https://lookaside.facebook.com/lookaside/muse/download/?channel=muse&version=1.4.28-R10562.1&file=muse-x86-windows.exe` returned 206 (`x86-windows` without `.exe` returned 404); the Kimi Code 2.6.3, OpenCode 2.2.7 and Antigravity 1.5.16 GitHub releases list win32 x64 archives; `https://nodejs.org/dist/v24.22.1/SHASUMS256.txt` lists `d2046d28c2c3dcd211ac5145c0bf30e2047ef9dfb306693c8c6e2eccd8b95fa5  node-v24.22.1-win-x64.zip`.
- Observation: the Claude and Codex lockfiles already contain the win32 platform packages, and both bridges are plain JavaScript (`dist/index.js`), not platform binaries.
  Evidence: `go/internal/harnessinstall/assets/harnesses/claude/package-lock.json` (claude-code platform entries near lines 301-324, SDK near 162-185) and `.../codex/package-lock.json` (near 130-158 and 252-280).
- Observation: the installer tests that look like "real archive, real npm" tests are not. All of `TestMissingNodeIsDownloadedVerifiedAndPrependedOnce`, `TestManagedNodeChecksumFailureNeverPublishesAnInstall`, `TestConcurrentFirstUsePublishesOneManagedNodeInstall`, `TestConcurrentFirstUsePublishesOneCompleteInstall`, `TestCancellingAnInstallStopsNpmAndLeavesACacheTheNextInstallCompletes` and `TestDirectKimiArtifactInstallsThePinnedExecutable` skip Windows and use a fake tar, a local HTTP server, a shell-script npm, symlinks, `sleep` and `ps` (`go/internal/harnessinstall/harness_install_test.go` around 65-120, 295-303, 1124-1128, 1355-1383, 1486-1491, 1555-1563). Windows fixtures must be written.
- Observation: `PrepareManagedHarness`, which worker upgrade uses to prepare a harness before swapping, is a refusal stub on Windows (`go/internal/worker/worker_runtime_windows.go:21-24`; the implementation is `go/internal/worker/worker_runtime_managed_harness_unix.go`, Unix-only), and the pre-upgrade free-space check composes a POSIX cache path as text (`go/internal/targets/target_storage.go:441-448`, used at `go/internal/workerstaging/worker_binary_upgrade.go:313-315` and `485-487`).
- Observation: text such as `win-x64` in some runtime manifests is part of `darwin-x64`; no manifest except the speech runtime has a Windows entry today.


## Decision Log

- Decision: recovery prepares the managed harness during the restarted worker's startup on every platform, as on Linux; do not add a separate pre-start recovery preparation. The user dropped [#2015](https://github.com/BrokkAi/mjolnir/issues/2015) on 2026-12-11. [#2038](https://github.com/BrokkAi/mjolnir/issues/2038) tracks the Windows disk-full recognition and recovery gap.
- Decision: test runner death with a verified-child handshake followed by the runner's own immediate exit, avoiding a Windows venv redirector's PID. EOF releases the fixture if the observer fails; the grandchild records the actual interpreter identity. Repository owner via M5 review check-in, 2026-12-11.
- Decision: assign the Windows test runner itself to an unnamed kill-on-close job, with breakaway disabled, before the first child is created. Per-child jobs and explicit normal-shutdown checks remain in place. Repository owner via M5 review check-in, 2026-12-11.

- Decision: on Windows, the stripped-credentials test uses a local refusing HTTP proxy for the token endpoint and verifies it with a synthetic refresh-token positive control. Child processes start suspended and enter a Windows job before resuming, so cleanup stops their whole tree before removing test homes. Milestone 5 implementation, 2026-12-11.
- Decision: the caller distinguishes upgrade preparation from resume repair; Windows resume is currently refused before repair, and its preparation stays at baseline until resume work explicitly changes it. A Windows helper's definite non-start cleans its candidate and config; uncertain completion retains both. Parent, M4 round 1, 2026-12-11.
- Decision: keep the home-mapping tests platform-neutral by constructing native paths instead of expecting POSIX spellings from the local-platform helper. Windows CI run 48816447376, 2026-12-11.
- Decision: ship Windows upgrade preparation independently of the proposed #2015 recovery preparation, later dropped. Keep checkpoint-only launches free of harness installation and defer Windows free-space measurements to #1967. An ambiguous SSH completion retains the private `hel.prepared-*` and `.store-harness-config` registration for the daemon's lifetime; the Windows sweep preserves registered names. Repository owner via M4 review check-in, 2026-12-11.

- Decision: keep target paths textual through the shared SSH parent and join helpers so symlinks are resolved before `..` by the target filesystem. POSIX target text also keeps backslashes as filename characters on a Windows controller. Both Muse XDG roots derive from the same staged home. Parent, M2 round 5 review, 2026-12-11; the tools track's memory paths share these helpers.

- Decision: merge the native Windows credential launchers into M2, retaining inherited-variable exclusion and the local managed-cache fixture; the proposed cold-cache recovery preparation (#2015) was later dropped. Use master's single `ReadNodeEntrypoint` parser for Windows bridge interpreter flags (#1985). Repository owner via M2 review check-in, 2026-12-11.

- Decision: use the tools track's shared `core.ParentForSSH` for target profile homes. Credential-free launch carries its removed variable names through the existing `ExcludedEnvironment` mechanism in `worker_runtime.go` and its launch setup, including names inherited from the worker process and its resolved login environment. Parent, 2026-12-11, after M2 round 2.

- Decision: after M2 review, fold the native Kimi and Grok artifacts and native Muse executable layout into M2; keep local Windows on the managed policy. The local Windows integration fixture seeds a private managed cache using the production receipt and lease contracts, so it exercises the same selection. Retain the platform-neutral credential-free Git environment on Windows while the POSIX wrappers remain deferred to #1796. Translate the Windows Codex notice. Parent, 2026-12-11.
- Decision: compute staged harness home environment once with the target OS in core and pass that OS from the controller; retain OpenCode's worker-side recomputation only for older persisted launches that predate its config pin. Parent, 2026-12-11.

- Decision: use `targets.WindowsTargetOf` and `WindowsTarget.WorkerCommand` for the managed preparation and Windows profile filtering after the upgrade and local-session tracks landed; local Windows is not offered until #2012. Parent, 2026-12-11.

- Decision: when Windows profile integrations are not yet ready, keep Claude's global instruction exclusion and skip build-cache links through `supportsToolCache()`. A native Windows test covers both with `MJ_MBX_CONFIG_DIR` set. Parent, 2026-12-11; the tools track will merge its integration work around this branch.

- Decision: preserve master's newer target-registration and automatic-placement refusal when replacing the Windows ambient launcher. `core.TargetLaunchRefusal` owns the three unsupported harness decisions and Windows preflight reuses it, so those paths agree. M2 integration with master, 2026-12-11. After upgrade M2, both SSH and local Windows use targets.WindowsTargetOf and its direct worker-command wrapper; local Windows sessions remain unavailable until #2012.

- Decision: determine image Node demand from the resolved program. Bundled JavaScript harnesses require their declared Node version but no npm or npx; custom JavaScript needs an interpreter without an inferred harness floor; custom native programs need no Node. Select before bridge validation and carry the same selection through discovery and launch. Repository owner via review check-in, 2026-12-10.

- Decision: retain the existing project-tool PATH restoration before harness launch; #1985 tracks the unchanged `env -S` shebang limitation. Round 17 review override, parent, 2026-12-11.

- Decision: retain one Node selection while resolving version-manager shims to `process.execPath`, choosing npm and npx beside that interpreter, and acquiring any interpreter needed by a resolved JavaScript entrypoint during preparation. The prepared launch owns late leases; cache hits collect obsolete siblings under the installer lock. Repository owner via review check-in, 2026-12-10.
- Decision: move Muse's Windows manifest entry and `.exe` installation layout from Milestone 3 into Milestone 2: the npm Muse adapter requires that executable as `MUSE_CLI`. Native Muse ACP acceptance remains in Milestone 3. Parent, 2026-12-11.

- Decision: update only the obsolete Windows bridge and policy assertions in `workerlaunch/worker_launch_unix_test.go` for managed launch; the tools track owns the remaining integration assertions, and whoever pushes second resolves any overlap. Parent, 2026-12-11.

- Decision: one Node toolchain selection owns the source, absolute Node/npm/npx paths and managed lease. Selection prefers a usable locked cache, then healthy baked content, then compatible supplied-PATH tools, then installation; inaccessible optional sources do not prevent fallback. Image policy selects only its own PATH toolchain, without cache or installation. The worker launch and profile-discovery paths reuse the same selection, including `worker_runtime_discovery.go` as a supporting change. Standalone `Locate` callers retain and release the same selected lease in `accounts/harness_login_acp_login.go`, `accounts/quota_harness.go`, `accounts/antigravity_usage.go`, and `mjimport/claude_compaction.go`. Parent, 2026-12-11, after round 14.
- Decision: after round 12, Windows repair and collection acquire the exclusive lease, release and close it, remove its marker, then remove the tree while retaining the install lock; this replaces the earlier hold-through-publication decision. Ambient Node and companion probes resolve executable paths from the supplied PATH once and execute those paths. User, 2026-12-11.
- Decision: exercise Win32 delete-pending behavior on native NTFS by a test-only legacy FileDispositionInfo deletion seam; compare the old open-handle ordering and the new close-first repair and collection, alongside a filesystem unlink discriminator. User and parent, 2026-12-11.
- Decision: after the round 9 review check-in, fix the native concurrency test to report a repair that exits before extraction instead of waiting indefinitely; the production design remains unchanged. User, 2026-12-11.
- Decision: include the `mj_harness_install` INFO target in the worker's default diagnostics filter so cache hits and the selected managed Windows Node and bridge paths are visible in its log; this uses `go/internal/worker/lib.go` as a supporting change. Parent's standing ownership extension, 2026-12-10.
- Decision: Mjolnir runs no PowerShell on Windows targets; target-side operations run programs directly, including worker subcommands, tar.exe and git.exe. The user's interactive shell is outside this rule. User, 2026-12-10.
- Decision: generalize core's ordinary Windows file opener to apply `ExtendedLengthPath` and share deletion for every open; managed install locks and existing supervisor leases use it. Keep specialized reparse-point and pipe opens unchanged. User, 2026-12-10, after round 6 review.

- Decision: Windows repairs an unusable managed installation in place; POSIX retains its atomic set-aside. Windows refused to rename a directory with an open child even when the handle had FILE_SHARE_DELETE, both with and without a lock (native evidence: `windows-rename-review6.txt` in this worker's report directory). Lease names stay inside installations for compatibility with older POSIX workers. The later round-12 decision changes when the exclusive lease is released. Parent, 2026-12-10.
- Decision: when staging a Codex profile for a Windows target, remove only POSIX-absolute filesystem grants from the session-private config, preserving other grants and settings, and notify the user of each removed path. The original profile is unchanged. The pinned Codex 0.170.0 rejected the original with `failed to load workspace requirements: invalid input parameter`; the copied config loaded after removing those keys. The staging call in `workerlaunch/worker_launch.go` is a supporting change. The dashboard delivers the transient notice; `mj new` returns before staging and `mj notices` does not retain it. Lead with the count and reason and direct users to the daemon INFO log for the full list when the bar truncates it; no retention machinery. User and parent, 2026-12-10.
- Decision (supersedes the one above): a profile's path grants stay only for a bare session on this machine. Every other target, Windows or not, gets a staged profile without them, in every harness whose settings can grant a path; denials the target can express and symbolic `:` keys stay. Paths on a target come from `[targets.<id>].writable_paths`, for every harness. `OmitProfilePathGrants` replaces `FilterWindowsCodexFilesystemGrants`. User, 2026-12-24 (#1973).

- Decision: on Windows skip the POSIX GitHub CLI and slopcop credential wrappers, their BASH_ENV hook, mbx launcher restoration and Unix build-cache links; #1796 owns a Windows GitHub integration. The tools track subsequently removed its Windows integration gate on master, so M2 adopts that landed profile configuration instead of reintroducing the gate; Claude's default-instruction exclusion remains active. Parent, 2026-12-10.

- Decision: after the third review check-in, narrow Milestone 1 to worker-side environment handling. Keep the existing controller quota environment layering; issue #1966 tracks its Windows case-insensitive friction. Preserve the selected Windows PATH spelling and its contents verbatim while prepending Node. User, 2026-12-10.
- Decision: Windows SSH hosts have no daemon storage tracking. For Milestone 2, skip the unmeasured Windows free-space probe; managed installation errors must propagate as provisioning failures before worker startup. Windows host storage is tracked in #1967. User, 2026-12-10.

- Decision: extend ownership to all cache-root callers and their tests, including `accounts/quota_harness.go`; both cache-root functions take the passed environment map. The parent approved the caller signature changes on 2026-12-10; controller environment layering remains unchanged per the subsequent user decision.
- Decision: move the session-creation managed-preparation implementation, its Windows skip removal, from Milestone 4 to Milestone 2. The subsequent user decision defers the Windows free-space probe to #1967. Milestone 4 retains only the upgrade-path skip, after the upgrade track's Milestone 2; Windows storage tracking is deferred to #1967. Use the tools track's path helpers and the existing Windows worker command wrapper. The parent approved this advisor recommendation on 2026-12-10.

- Decision: on a Windows SSH target the managed installation is the only way a harness starts. Delete the host-`PATH` launch (`core.WindowsAmbientLaunch`, the Windows branch of `worker.prepareWindowsLaunch`) and add no "use the host's bridge if compatible" check.
  Rationale: the repository owner decided that supporting both host-installed and Mjolnir-owned bridges is not acceptable ("one mechanism per job" in `AGENTS.md`). The bridges are the programs the worker speaks the Agent Client Protocol with, and their behavior is verified only at the pinned versions.
  Date/Author: 2026-12-10, repository owner and parent session.
- Decision: Node.js on a Windows worker is always the managed, pinned Node.js. The installer's reuse of a compatible host Node.js (`go/internal/harnessinstall/harness_install.go` around 1970-1971) does not apply on Windows. POSIX behavior is unchanged.
  Rationale: the same reasoning as for bridges; Windows starts with no users relying on host Node.js, so there is nothing to keep compatible.
  Date/Author: 2026-12-10, parent session.
- Decision: OpenCode, Antigravity and DSH stay refused on Windows in this plan, with their existing messages, and are left to issue #1825.
  Rationale: each needs launcher work beyond installation (OpenCode imports its login before `opencode acp`; Antigravity takes an absolute home directory; DSH's launcher prepares its home and checks its version). Issue #1825 tracks exactly that.
  Date/Author: 2026-12-10, parent session.
- Decision: Windows ARM64 is out of scope. Add only x64 Windows entries.
  Rationale: releases build only the amd64 Windows worker (`go/scripts/package-release.sh:117`, `.github/workflows/release.yml:481-484`); an ARM64 worker exists only if someone places one by hand. The parent notes this on #1799.
  Date/Author: 2026-12-10, parent session after advisor review.
- Decision: start every Node program on Windows as `node.exe <script>` with the script path taken from the package's `package.json` `bin` field, and run npm as `node.exe <npm>\bin\npm-cli.js`. Never start `.cmd` or `.ps1` shims and never go through `cmd.exe` or PowerShell.
  Rationale: Windows has no shebang lines, npm's shims are batch files, and `cmd.exe` expands `%VAR%` even inside quotes and has no backslash escaping (verified in the Windows worker MVP). Go's `os/exec` quotes arguments correctly for `CreateProcess`.
  Date/Author: 2026-12-10, parent session.
- Decision: on a Windows worker, `core.ManagedHarnessCacheRoot` and `core.ManagedNodeCacheRoot` read `LocalAppData` (case-insensitively) from the environment map they are passed and use the same subdirectory layout the POSIX cache uses below its root. They do not call `os.UserCacheDir()`.
  Rationale: the callers pass an environment map on purpose (`go/internal/accounts/quota_harness.go:218`, `go/internal/harnessinstall/speech_runtime.go:136`, `harness_install.go:734, 1819, 1973`), which is how account isolation and tests point at a fresh cache; `os.UserCacheDir()` reads the process environment and would bypass that. `%LocalAppData%` is the per-user, non-roaming cache location and survives sessions, unlike a staged profile home.
  Date/Author: 2026-12-10, parent session after advisor review.


## Outcomes & Retrospective

None yet.


## Context and Orientation

Read `AGENTS.md` at the repository root first; its rules on testing, subprocesses, Git and review apply to every step here.

Mjolnir's product is the Go module under `go/`. The daemon (`mj daemon-run`, packages `go/internal/daemon` and `go/internal/controller`) runs on the user's main computer and owns session records. Each session has a worker (`mj-worker`, package `go/internal/worker`) running on the session's target computer. On a Windows target the worker executable is uploaded as `hel.exe` under `%USERPROFILE%\.local\share\hel\`. The worker starts the harness. For Claude, Codex, Muse, DSH and Mcode the harness is reached through a bridge: an npm package that speaks the Agent Client Protocol (ACP, JSON messages over the bridge's standard input and output) on one side and drives the real agent program on the other. Kimi Code and Grok speak ACP themselves.

A "harness runtime policy" (`core.HarnessRuntimePolicy`, `go/internal/core/worker_launch.go:84-127`) says where the worker gets the harness: `Managed` (Mjolnir downloads pinned versions into a cache on the target), `Ambient` (the target's own bridge when present and compatible, else the managed one), or `Image` (programs baked into a container image). `workerstaging.HarnessRuntimePolicy` in `go/internal/workerstaging/worker_binary_launch.go:606-619` returns `Managed` for every SSH target except a Windows one, which gets `Ambient`, and lines 293-305 of the same file choose the Windows launch command. On Windows, `Ambient` is narrower than on POSIX: `core.WindowsAmbientLaunch` (`go/internal/core/harness_runtime.go:612-643`) gives a bare program name, and `prepareWindowsLaunch` (`go/internal/worker/worker_runtime_harness_launch.go`, after `PrepareHarnessLaunch`) looks it up on `PATH` with no version check. `PrepareHarnessLaunch` in the same file refuses `Managed` on Windows near line 157 ("managed harness installation is not yet supported on Windows workers") and sends Windows to `prepareWindowsLaunch` near line 196. `PreflightHarness` (`go/internal/workerstaging/worker_binary_harness.go:65-84`) only checks Git on a Windows target. Worker upgrade preparation skips managed preparation on Windows at `go/internal/workerstaging/worker_binary_upgrade.go:303-307` and `:479-483`.

The tool-cache and build-cache steps in `PrepareHarnessLaunch` are guarded by `supportsToolCache()` (`go/internal/worker/worker_runtime.go`), which is false on Windows; the parent landed that guard (commit 604a5d68f) so that this plan can move Windows onto the common path without touching it. Leave those guards as they are.

The managed installer is `go/internal/harnessinstall`. It runs on the target, inside the worker. `harnessinstall.Locate` (`harness_install.go` around lines 280-620) resolves a harness for a policy; `resolveWithEnvironment` and `resolveAtAsync` (around 297-325 and 733-855) take a lock, stage an installation into the cache, verify the manifest, pins and download checksums, publish it atomically and hand out a lease so a running harness's install is never removed. `installInto` (around 1072-1162) runs `npm ci` from the embedded lockfile (`go/internal/harnessinstall/assets/harnesses/<harness>/package.json` and `package-lock.json`) or downloads a native artifact. `installNpm` (around 1235-1288) checks that npm reports no blocked install scripts (the `allowScripts` lists in those `package.json` files). Node.js has its own download, checksum, extraction, health check and lease (around 2010-2157), described by `assets/node/runtime.json`; `runtime_manifests.go:160-208` builds the artifact URLs and archive layouts (Node as `tar.gz` with `bin/node`), and extraction handles gzip tar only (around `harness_install.go:1510` and `:2531`). `buildManagedHarness` (around 878-965) sets `CODEX_PATH`, `CLAUDE_CODE_EXECUTABLE` and `MUSE_CLI` and resolves the final command; on POSIX it starts `node_modules/.bin/<name>`, which works through the script's shebang line. `freezeNodeEntrypoints` returns early on Windows (around `worker_runtime_harness_launch.go:369`). Other POSIX assumptions in the installer that Windows must not hit: the execute-bit check (around `harness_install.go:2788-2790`), the Grok `agent` symlink (around 2657-2661), symlink rewriting (around 1163-1203) and the `bin` directory layout (around 1934 and 2319). `harness_install_windows.go` already implements the installer's file locks with `LockFileEx`, and `program_path.go` already understands `PATHEXT`.

Credentials are staged separately from the harness install: the daemon builds a staged profile home and login marker (`worker_binary_launch.go` around 253, 362-407, 482-526) and the daemon is the only process that refreshes a login; session copies of a Claude login carry no refresh token. The managed launch must keep that flow unchanged.

Path length matters: with a short user name the deepest installed package directory is about 157 characters before file names, staging directories and npm's cache are added. Go handles long absolute paths itself; npm and Node mostly do; measure the longest installed path in Milestone 2 and record it.

The Windows test computer is `jbell@minastirith.lan`: Windows 11 x64, OpenSSH 9.5 with `cmd.exe` as its default shell, Git for Windows, and no Go or Node.js. Facts about Windows OpenSSH, `cmd.exe` and PowerShell 5.1 quoting are in `.agents/plans/native-windows-worker-mvp.md` ("Surprises & Discoveries" and "Decision Log"); that plan was written for the since-removed Rust build, but its Windows facts hold.


## Parallel work and file ownership

This plan is one of four carried out at the same time by different implementers, each in its own Git worktree: `.agents/plans/windows-worker-suspend-resume-move.md` (#1795), `.agents/plans/windows-worker-mjolnir-tools.md` (#1798 and #1796), this plan (#1792), and `.agents/plans/windows-worker-upgrade.md` (#1793).

This plan owns: `go/internal/harnessinstall/**`; `go/internal/core/harness_runtime.go`; `go/internal/workerstaging/worker_binary_harness.go`; the runtime-policy and launch-command code in `go/internal/workerstaging/worker_binary_launch.go` (around lines 293-305 and 606-619); the harness preparation path in `go/internal/worker/worker_runtime_harness_launch.go` (`PrepareHarnessLaunch`, `prepareWindowsLaunch`, `freezeNodeEntrypoints`), but not the `supportsToolCache()` guards or the review-preparation section; `PrepareManagedHarness` in `go/internal/worker/worker_runtime_windows.go` and `go/internal/worker/worker_runtime_managed_harness_unix.go`; the harness check in `go/internal/controller/controller.go` (around lines 1153-1158; 1160-1167 is the managed-clone refusal, not yours); the cache-path composition in `go/internal/targets/target_storage.go` (around 441-448); and the two managed-preparation skips in `go/internal/workerstaging/worker_binary_upgrade.go` (lines 303-307 and 479-483; the rest of that file belongs to the upgrade track). Do not edit the Windows notice in `go/internal/controller/controller_worktree.go`; the tools track owns it.

Ordering with the upgrade track: your Milestone 4 starts only after the upgrade track's Milestone 2 (Windows target command forms) is on `master`, and the upgrade track's Milestone 3 (turning Windows upgrade on) waits for your Milestone 4. Ask the parent for the upgrade implementer's session ID and agree on the function that builds a Windows target command running a worker subcommand. The upgrade track's Milestone 3 live run is the joint acceptance for both.

Merge conflicts in shared files are resolved by whoever pushes second.


## Plan of Work

Milestone 1 makes Node.js installable on a Windows worker. Add a `windows-x86_64` entry to `go/internal/harnessinstall/assets/node/runtime.json` with target `win-x64` and the SHA-256 recorded above. Teach `runtime_manifests.go` that a Windows Node artifact is `node-v<version>-win-x64.zip` whose top directory holds `node.exe` and `node_modules\npm\bin\npm-cli.js` (there is no `bin` directory). Add zip extraction to the installer beside the existing tar extraction, with the same safety rules: reject absolute names, drive letters, `..` components and links; extract into the staging directory; publish atomically; honor cancellation. Make the Node health check and the "prepend Node to `PATH`" step use the Windows layout (the environment variable is `Path` in any letter case on Windows; reuse the existing case-insensitive handling in `go/internal/worker/worker_runtime_harness_launch.go`). Make the cache roots follow the Decision Log. Make npm run as `node.exe npm-cli.js ...` everywhere the installer runs npm, and skip the host-Node reuse on Windows. Then write Windows fixtures for the Node tests named in Surprises & Discoveries: the local HTTP server works as is; replace the shell-script npm with the test binary itself in a helper mode (a `TestMain` that, when an environment variable is set, behaves as the fake npm and exits); replace `sleep` and `ps` with a helper-mode process and Go's own process handling; serve a real zip. Add a test that the zip extractor rejects traversal, absolute names and links (a security boundary, one of the kinds `AGENTS.md` allows).

Milestone 2 moves the bridge harnesses to the managed installation, including the verified Windows Muse executable needed by the npm Muse adapter. In `workerstaging.HarnessRuntimePolicy`, return `Managed` for Windows SSH targets, and remove the Windows launch-command branch at `worker_binary_launch.go:293-305`. Delete `core.WindowsAmbientLaunch` and `prepareWindowsLaunch`; Windows then goes through the same `PrepareHarnessLaunch` path as POSIX, with Windows-specific code only where the platform truly differs. Remove the refusal near `worker_runtime_harness_launch.go:157`. In `buildManagedHarness`, on Windows resolve each bridge's entry script from its `package.json` `bin` field and return `node.exe` as the command with the script as the first argument; the npx fallback for Muse must not exist on Windows. Find out what each provider variable must name on Windows (`CLAUDE_CODE_EXECUTABLE`, `CODEX_PATH`, `MUSE_CLI`): read the pinned bridge sources in the installed `node_modules` to see how they start the provider (a native `.exe` from a platform package, or a `.js` file started with Node), and set the variable to what that code accepts; record the answer in Artifacts and Notes. Check that Claude Code's approved install script (`allowScripts` in `assets/harnesses/claude/package.json`) succeeds on Windows and leaves a runnable program. Make the CLI version probe start the real program instead of a POSIX `.bin` path. Keep the installer's POSIX-only steps (execute bit, symlinks, `bin` layout) off the Windows path. Rewrite `PreflightHarness` for Windows so it keeps the Git check and refuses only OpenCode, Antigravity and DSH, moving their three messages from `core.WindowsAmbientLaunch` into it. Write Windows fixtures for `TestConcurrentFirstUsePublishesOneCompleteInstall` and `TestCancellingAnInstallStopsNpmAndLeavesACacheTheNextInstallCompletes` using the helper-mode npm. Prove the result live (Validation), measure the longest installed path, and push.

Milestone 3 adds the native harnesses. Add Windows entries to `assets/kimi/runtime.json` and `assets/grok/runtime.json` with targets and SHA-256 values taken from the upstream artifacts (download each once and hash it; Kimi's release lists digests). Extend the artifact layouts in `runtime_manifests.go`: Grok is `grok-<version>-windows-x86_64.exe.zst` (a zstd-compressed executable), native Muse uses the `muse-x86-windows.exe` layout added in Milestone 2, Kimi publishes `.zip` and `.tar.gz` (use the zip support from Milestone 1 or the format the Kimi path already handles). Each installed executable must end in `.exe`. Grok's `agent` symlink must not be created on Windows; find what it is for and give Windows an equivalent that is not a symlink, or show that Windows does not need it. Mcode and npm Muse are npm packages covered by Milestone 2.

Milestone 4 lets worker upgrade prepare the managed harness on Windows before the old worker stops. The implementation landed; the upgrade track's Milestone 3 live run remains the joint proof. Windows free-space measurements are deferred to #1967. Recovery continues to prepare the harness during worker startup, as on Linux; #2015 was dropped.

Milestone 5 ports the Claude stripped-credentials check. `tests/e2e/claude_stripped_credentials.py` cannot simply be adapted: it imports `fcntl` (line 40), requires `unshare` or `sandbox-exec` to isolate the network and refuses other systems (lines 70-78), assumes the POSIX cache and `.bin` paths (lines 100-113), and Python must run on the computer where Claude Code runs. Find out whether `minastirith` has Python (`where python py`); if not, ask the parent before installing anything. For network isolation on Windows without administrator rights, route Claude Code through a local proxy (`HTTPS_PROXY`) that refuses the token endpoint, first checking that the pinned Claude Code honors the proxy; if it does not, propose another method to the parent. The checks to reproduce are the script's: a session login without a refresh token is never refreshed or rewritten by Claude Code; a 401 leaves the file intact; Claude Code rereads a login file the daemon replaces; and a positive control with a refresh token does refresh (issues #1490 and #1491; `AGENTS.md` "Harness pins").


## Concrete Steps

Work in your own worktree, created once from the repository root (no new branch; a detached worktree):

    cd /home/jonathan/Projects/mjolnir/.mj/clones/68dca3b00a2dc2768c9e8bf23a9c0eff
    git fetch origin
    git worktree add --detach .mj/worktrees/win-harness origin/master
    cd .mj/worktrees/win-harness

Run every `ssh`, `scp`, `curl`, `gh` and `go test` command outside the restricted sandbox (with escalated permissions); the sandbox blocks the network and loopback sockets. If you cannot escalate, stop and report that to the parent.

Fast checks on Linux, from `go/`:

    scripts/go-dev build ./...
    scripts/go-dev test ./internal/harnessinstall -run '<filter>' -count=1
    scripts/go-dev vet ./internal/harnessinstall ./internal/worker ./internal/workerstaging ./internal/core
    GOOS=windows go vet ./internal/harnessinstall ./internal/worker ./internal/workerstaging ./internal/core
    GOOS=darwin go vet ./internal/harnessinstall ./internal/worker ./internal/workerstaging ./internal/core
    gofmt -l internal/
    mise exec -- golangci-lint run ./...

Native Windows tests: there is no Go on `minastirith`, so cross-compile a package's test binary, copy it with the package's `testdata` directory, and run it there. From `go/`:

    GOOS=windows GOARCH=amd64 go test -c -o bin/wintest/harnessinstall.test.exe ./internal/harnessinstall
    ssh jbell@minastirith.lan "mkdir %TEMP%\mj-win-harness-1"
    scp -r bin/wintest/harnessinstall.test.exe internal/harnessinstall/testdata jbell@minastirith.lan:AppData/Local/Temp/mj-win-harness-1/
    ssh jbell@minastirith.lan "cd /d %TEMP%\mj-win-harness-1 && harnessinstall.test.exe -test.run \"<filter>\" -test.v -test.count=1"

Check that the filter ran tests (Go prints `testing: warning: no tests to run` otherwise). Delete the scratch directory when done (`rmdir /s /q %TEMP%\mj-win-harness-1`). `cmd.exe` limits a command line to 8,191 characters; copy long scripts as files instead of passing them inline.

A Windows worker for live tests: build the Linux `mj` and the Windows worker, and put the worker beside `mj` under the name the daemon looks for (`go/internal/workerstaging/worker_binary_binary_source.go:163-170`):

    cd go
    scripts/build.sh
    GOOS=windows GOARCH=amd64 MJ_GO_PACKAGES=./cmd/mj-worker MJ_GO_OUTPUT="$PWD/bin/windows" scripts/build.sh
    cp bin/windows/mj-worker.exe bin/mj-worker-x86_64-pc-windows-msvc.exe

Then use an isolated daemon instance named `win-harness` for every live command, with the session shell's overrides cleared (`AGENTS.md` "Testing Guidelines"):

    env -u MJ_CONFIG_DIR -u MJ_DATA_DIR -u MJ_SESSION_ID go/bin/mj --instance win-harness doctor

Add a bare SSH target for `jbell@minastirith.lan` with `os = "windows"` to that instance's `config.toml` (the target keys are in `go/internal/core/config_targets.go`; `.agents/plans/native-windows-worker-mvp.md` Milestone 4 shows the target used before). Use the user's real profile names for Claude and Codex in the isolated instance; never create a second profile name that points at an existing login. Stop the daemon when done (`... mj --instance win-harness daemon stop`) and confirm its process exited.

Other tracks use the same Windows computer at the same time with their own instance names. The shared worker store under `%USERPROFILE%\.local\share\hel` belongs to all of them; never delete anything there by hand; remove your sessions with `mj destroy`. The managed cache under `%LocalAppData%` is shared too; to test a first download, give the test its own `LocalAppData` in the environment map instead of deleting the shared cache. Never install Node.js, a bridge or a harness on `minastirith`'s `PATH`: the other tracks rely on there being none.

Commit each milestone in the worktree when its checks pass, then call `request_review` for the worktree root. Fix findings you agree are real. If you believe a finding should be declined, send the parent your reason and wait for its decision before calling `override_review`. After a clean review, push with `git push origin HEAD:master`. If the push is rejected, run `git fetch origin && git merge origin/master`. A merge without conflicts may be pushed after you rebuild and rerun your focused tests; a merge in which you resolved conflicts or edited anything needs `request_review` again before the push hook accepts it. Never rebase and never skip hooks. After a push that changes Windows code, dispatch the native lane for your packages: `gh workflow run go-windows.yml --ref master -f isolate="./internal/harnessinstall ./internal/worker"`. If three review rounds in a row are not clean, stop and report to the parent; do not request a fourth. Update this plan's living sections in the same commits as the work they describe.

Interface text: refusal and notice strings the daemon writes stay plain English strings for now (daemon-written text is not yet translated; `.agents/plans/interface-languages.md` Milestone 6). Anything you add to the TUI, CLI or web viewer must use `l10n` as `AGENTS.md` "Interface text" describes, with every catalog filled in the same commit.


## Validation and Acceptance

Milestone 1 is accepted when the Windows fixtures of the three Node tests pass natively on `minastirith`, and the new zip-rejection test fails before the rejection code exists and passes after.

Milestone 2 is accepted with this live run in the `win-harness` instance against `minastirith`, which has no Node.js and no `claude`, `codex` or bridge programs on `PATH` (check with `where node claude claude-agent-acp codex-acp`; each must print "Could not find files"): create a Claude session in a scratch Git repository on the Windows target, send "Reply with the word WINDOWS-MANAGED-OK", and see that reply; the worker's log shows `node.exe` and the bridge script under `%LocalAppData%`; repeat with a Codex profile; create a second Claude session and see that no download happens (the log reports a cache hit). The Windows fixtures of the concurrent-first-use and cancellation tests pass natively, and the longest installed path is recorded.

Milestone 3 is accepted when a Kimi session and a Grok session each answer a prompt on `minastirith` from the managed artifacts, and a Windows fixture of `TestDirectKimiArtifactInstallsThePinnedExecutable` passes natively.

Milestone 4 is accepted by the upgrade track's Milestone 3 live run: an idle Windows session's worker is replaced and the managed harness is prepared before the old worker stops, with no download after the swap.

Milestone 5 is accepted when the ported stripped-credentials check passes against the managed Claude Code on `minastirith`, including the positive control, and `rg -n "WindowsAmbientLaunch|HarnessRuntimePolicyAmbient" go/internal` shows no Windows-specific use left.


## Idempotence and Recovery

The installer is designed to be rerun: a failed or cancelled install leaves no published entry, and the next run completes it. Live tests create sessions in the isolated instance only; destroy them with `mj --instance win-harness destroy <id>` and stop the daemon. Scratch directories on `minastirith` are uniquely named under `%TEMP%` and can be deleted at any time. Never edit the user's default instance or its live profiles.


## Artifacts and Notes

- The landed M5 Windows job test and full credential check passed again on minastirith after review (agent report: `m5-landed-job.log`, `m5-landed-windows.log`). Native Windows disk-full messages and the exit-record gap are documented in #2038 (`windows-disk-error-strings.log`).
- The full stripped-credentials test passed on minastirith using managed Claude Code 2.1.326, its pinned ACP bridge and managed Node, and on Linux using the private network namespace. It checked no-refresh-token preservation, synthetic 401 and replacement behavior through both the CLI and long-lived bridge, and the refresh-token positive control. Logs: `m5-final-windows.log` and `m5-final-linux.log` in the agent report directory.
- The upgrade-only split passed native Windows simulated no-space, checkpoint-only and lost-completion tests, plus the focused Linux checks, build and cross-platform vet. Logs are in the agent report directory under `m4-split-*`; the upgrade track's joint live proof follows after this change lands.

- Windows artifact SHA-256: Kimi Code 2.6.3 zip `8bde198845d238c32b5e682cf1dac881f766b1aa8cafa60154b329682bdfad1f`; Grok 1.0.89 compressed executable `abe852a2771ed2dc51ec4517897696a2db116f85b592e11274565c38f56a1082`.

- Native Windows Kimi and Grok archive fixtures, checksum metadata tests, unsafe Kimi archive rejection, credential-free Git launch, and synthetic native Muse auth-home test passed. Kimi installed and reached its provider but its weekly quota was exhausted. Grok installed and reached ACP but the real login returned auth_required on both Linux and Windows. Native Muse installed and, after the target-path fix, authenticated and reached the provider; both Windows and Linux controls returned subscription quota exhausted (reset 2026-12-14). An answering turn for each remains pending usable accounts.
- The local Windows integration test was cross-compiled. Minastirith has no Go installation and the test builds its real client and worker from source, so it could not be run there; its seeded cache selects the stand-in by its receipt and lease, and the test's distinctive response fails visibly if another executable runs.
- Windows credential-free setup isolates host global Git helpers and GitHub authentication environment variables. Repository-local and URL-scoped Git credentials and GitHub SSH enforcement remain the tools track's #1796.

- The pinned bridges take direct native provider paths: `CLAUDE_CODE_EXECUTABLE` is `node_modules/@anthropic-ai/claude-code/bin/claude.exe`, `CODEX_PATH` is `node_modules/@openai/codex-win32-x64/vendor/x86_64-pc-windows-msvc/bin/codex.exe`, and `MUSE_CLI` is `bin/muse.exe`. Mcode starts its JS package bin via managed Node. Pinned bridge source inspection is recorded in the agent's `windows-bridge-recon.md` report.
- After upgrade M2 landed, the PowerShell-free staging path was retested on minastirith: Claude `6068b28c`, Codex `47c78ded`, and second Claude `1af431cb` each answered `WINDOWS-MANAGED-OK`. Each worker logged a managed harness cache hit and its LocalAppData Node and bridge paths; `where` found none of the Node, Claude or bridge executables on PATH. The isolated dashboard displayed `Codex on Windows: omitted 4 Linux filesystem grants (full list: daemon log)` during creation, and the daemon INFO log recorded all four paths. The notice remains transient. Native installer concurrency, cancellation, lease recovery, Muse provider, supervisor lease, Claude exclusion, and pinned Codex config tests passed after the merge; Windows and macOS cross-vet and the Go build passed. The full workerstaging suite hit the unrelated pin-cache timestamp flake #2013; five focused repetitions passed.
- On minastirith `where` found Python 3.15 and neither Node, Claude nor the Claude/Codex bridge on PATH. Isolated Claude (`claude2`, session `4bdbd023`) and Codex (`codex2`, session `38ab23fb`) each returned `WINDOWS-MANAGED-OK`; their worker logs recorded managed cache hits plus Node and bridge paths under LocalAppData. The dashboard displayed the Codex filtered-path notice during staging, including count, reason, and the daemon-log pointer; the command-line creation response precedes staging and `mj notices` does not retain lifecycle notices. Repeat this proof after the upgrade track lands its PowerShell-free staging.
- Native Windows checks passed for concurrent first installation, cancellation and retry, republishing a harness with its lease removed, supervisor lease retention, PATHEXT without `.EXE`, and loading the filtered config in pinned Codex. Full Linux harnessinstall and workerstaging packages and Windows/macOS vet passed. The full Go linter found six unrelated upstream issues, recorded in this worker's `m2-golangci-lint.log` report.
- Windows live scratch preparation installed Claude and Node in 17.7 seconds before worker startup; the Claude install script produced `node_modules/@anthropic-ai/claude-code/bin/claude.exe`, which reports 2.1.326. The longest installed path across the Node and harness caches was 244 characters (a Codex dependency); the Node maximum was 167. The initial session then hit the POSIX gh wrapper, now gated pending #1796.

- Milestone 1: `TestMissingNodeIsDownloadedVerifiedAndPrependedOnce`, `TestManagedNodeChecksumFailureNeverPublishesAnInstall`, `TestConcurrentFirstUsePublishesOneManagedNodeInstall`, `TestNodeZipRejectsUnsafeEntries`, and `TestManagedCacheRootWindowsEnvironment` passed natively on minastirith. The unsafe zip cases all failed before rejection checks were added.

Record here the provider-variable values chosen in Milestone 2, the longest installed path, the Windows artifact SHA-256 values used in Milestone 3, the network-isolation method of Milestone 5, and short transcripts of the live acceptance runs.


## Interfaces and Dependencies

At the end of this plan, `core.WindowsAmbientLaunch` and `worker.prepareWindowsLaunch` no longer exist, `workerstaging.HarnessRuntimePolicy` returns `core.HarnessRuntimePolicyManaged` for every SSH bare target, `worker.PrepareHarnessLaunch` has no Windows refusal, `worker.PrepareManagedHarness` works on Windows, and `go/internal/harnessinstall/assets/{node,kimi,grok,muse}/runtime.json` have Windows x64 entries. The upgrade track (#1793) provides the Windows target command function used by Milestone 4. No new Go package is created.


Revision note (2026-12-10, first version): written by the parent session from the Track C reconnaissance and the parent's artifact checks.

Revision note (2026-12-10, second version): folded in the MJ Advisor review. Marked this plan as the critical path and told the implementer never to install anything on the test computer's `PATH`; added the host-Node rule; replaced `os.UserCacheDir()` with `LocalAppData` from the passed environment; dropped Windows ARM64; listed the installer's POSIX assumptions and the path-length concern; stated that the named tests need Windows fixtures and how to fake npm; split upgrade preparation into its own milestone with the un-stub, both skips and the space probe, ordered after the upgrade track's Milestone 2; made the stripped-credentials work a port with a network-isolation step; corrected the `controller.go` range; handed the Windows notice to the tools track; added the darwin vet and lint checks, the re-review rule for conflict merges, and the interface-text rule.
