# Port Mjolnir to Go, validated end to end at every step

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. It follows `.agents/PLANS.md`. It was restructured on 2026-11-24 after the owner's verdict that the earlier way of working was a fundamental error; read "How to work" before doing anything.


## Purpose / Big Picture

Mjolnir (`mj`) is a terminal dashboard and background service that runs coding agents (Claude Code, Codex, OpenCode and others) as persistent sessions. It is written in Rust: about 925,000 lines across 32 crates (Rust packages) in this repository. The team wants a Go build of the same product that replaces it feature for feature, with the same behaviour a user sees, built on Go's standard library or established Go packages, using `github.com/BrokkAi/acp-go` for the Agent Client Protocol (ACP: the JSON-RPC protocol over standard input and output that Mjolnir uses to drive each agent) and Charm's libraries (Bubble Tea, Lip Gloss, Bubbles, ultraviolet) in place of ratatui for the terminal interface.

When this plan is done, someone can build `go/bin/mj` and `go/bin/mj-worker` with `go/scripts/build.sh`, run them against an isolated instance (`mj --instance <name> ...`), and use every command, the dashboard, the daemon and remote workers exactly as they would use the Rust `mj`, proven by the same end-to-end scenarios passing on both builds.

The Go build lives in `go/` (Go module `github.com/BrokkAi/mjolnir/go`). Rust and Go share the configuration format, the SQLite store, the relay protocol between daemon and worker, the daemon's HTTP API and every persisted file format. That shared ground is what makes this plan work: any Go part can be swapped into a running Rust Mjolnir and judged by whether real sessions still work.


## How to work (read this first)

Two earlier efforts failed on basic mistakes. The first (2026-11-20, reverted in 7b78e794a) ported Rust's own libraries into Go and produced no Mjolnir. The second (2026-11-20 to 2026-11-24) translated 64% of the Rust code bottom-up, crate by crate, and validated it only with Rust tests ported by the same agents; nothing could run until the last crate, and the first live run of the Go worker under a real daemon failed at session start. The owner called the bottom-up order "a fatal and fundamental error": a lot of work, nothing functional, and no way to know how close it is. These rules exist to make those mistakes impossible to repeat.

1. Nothing counts until it runs against the real system. A Go part is done only when the end-to-end scenario suite (defined below under Validation and Acceptance) passes with that part swapped into a working Mjolnir. Passing Go unit tests is necessary, never sufficient.
2. Work in vertical slices from the user's side, in the milestone order below. Never port a layer that nothing runnable needs yet.
3. Use the swap-in method. Rust and Go speak the same protocols, so: the Go worker runs under a Rust daemon (`MJ_WORKER_BINARY`); the Go `mj` CLI and dashboard talk to a Rust daemon; the Rust CLI talks to a Go daemon. Every scenario also runs on the all-Rust control in a second isolated instance, which shows what correct means.
4. Every merge passes three gates, in order: (a) `go build ./...` and `go vet ./...`; (b) the scenario suite for every part that is already Go, plus the Go tests of the changed packages; (c) an independent reviewer agent, who did not write the change, compares every added or changed Go test with its Rust original and rejects weakened ones (see "Test fidelity rules" below). A change that fails a gate is not merged. During the replay (rule 6) the gates apply as follows, because the owner asked on 2026-12-02 for frequent pushes and the scenario suite needs a Rust reference built at the same commit as the Go code: each replayed commit is pushed as it is written, and the batch's result passes (a) and the tests of the packages it touched before the next batch starts (the whole-package runs of the slow packages follow on the pushed batch and are fixed forward); the scenario suite runs at checkpoints (the end of the replay, and any release on the way that is worth a reference build), never per commit; the reviewer of (c) reads each pushed batch and its findings are fixed in follow-up commits.
5. Small batches. Fan out agents only inside one slice, and only as much work as can be gated the same day. Before any fan-out, state what the owner will be able to run when it lands and roughly what it costs.
6. One Rust target, a fixed commit, recorded in `go/RUST_TARGET`. On 2026-12-02 the owner asked for the Go code to be brought in sync with current Rust, so the target is b8e8ee11276d005b42f09823b7fc899c9e22c93e (b8e8ee112: master that day, v2.79.0 plus later commits). It replaces 5b68df737 (v2.75.0 as tagged on 2026-11-24), which the replay never started towards. Before the replay the translated code followed commit 3dde0c11b plus five later commits teammates carried into `go/` (0fc96c573, b1200383e, e14e4a6fe, e818721b6, 8a8ea94d0). The gap is closed commit by commit. `go/scripts/rust-replay.py` lists the Rust commits between `replayed-through` and the target that touch something `go/` has (501 on 2026-12-02), grouped into steps that each end on one real Rust tree, so `go/` can be checked against one Rust revision after every step. Each commit is replayed in order as one Go commit titled `go port: <Rust subject> (rust <short sha>)`, by the rules in `.agents/docs/go-port/replay-brief.md`, gated as rule 4 says. The five carried commits are checked for completeness when the replay passes them, not ported twice. Crates not yet ported are ported from the target commit. When the target is reached it moves to the then-current master and the replay continues the same way; later releases are taken commit by commit, never piecemeal.
7. Report progress as the list of scenarios that pass on Go, never as lines or percentages ported.
8. Operating rules for agents and the coordinator:
   - Never `cd` out of the repository in a shell that later launches worktree agents; use absolute paths, `git -C` and `go -C`. A worktree workflow launched from outside the repository fails every agent.
   - After launching agents, confirm from the workflow journal that they started before saying they run.
   - Never delete a worktree or branch that holds commits; pin them first (`git update-ref refs/go-port/wip/<name> <sha>`).
   - The daemon deletes a session's worker directory, including `worker.log`, when its worker dies. Copy logs out continuously (`tail -F ... > file &`) before signalling a process for a goroutine dump.
   - Test only in isolated instances, with `env -u MJ_CONFIG_DIR -u MJ_DATA_DIR -u MJ_SESSION_ID -u MJ_SESSION_BASH_ENV -u MJ_INSTANCE -u MJ_NO_SPLASH` in front of every `mj` command (inside a Mjolnir session those variables otherwise point at the live default instance). Stop test daemons and kill leftover test workers when done.
   - Push merged, gated work promptly; the owner does not want intermediate work lost.

Translation rules (which Go package replaces which Rust library, naming, serde, tests) are in `.agents/docs/go-port/core-brief.md`. In short: translate Mjolnir's own code onto Go equivalents; never port a Rust library.

    Rust crate                  Go replacement
    tokio, futures              goroutines, channels, context.Context, sync
    serde, serde_json           encoding/json (custom MarshalJSON where serde attributes need it)
    toml, toml_edit             BurntSushi/toml; go-toml/v2 unstable parser with byte splicing for format-preserving edits
    clap                        github.com/spf13/cobra, help rendered in clap's layout by go/internal/cli/clapstyle.go
    ratatui, crossterm          charm.land/bubbletea/v2, lipgloss/v2, charmbracelet/ultraviolet cell buffers
    agent-client-protocol       github.com/BrokkAi/acp-go
    rusqlite                    database/sql with modernc.org/sqlite
    reqwest, axum, hyper        net/http
    anyhow / tracing            wrapped errors / log/slog


## Test fidelity rules

The 2026-11-24 audit of the ported tests (below) found the same weakening habits in every agent group. A reviewer rejects a Go test that: discards an error that Rust `unwrap()`s (Rust's panic is an assertion); compares an "unchanged" value through a shallow copy that shares maps, slices or pointers; narrows a whole-value equality to an ID, length, prefix or JSON shape; replaces a paused clock with a short real sleep or overrides a production timeout; drops the positive half of a redaction or secret-stripping check; skips with `t.Skip` for any reason other than a missing ported dependency (named) or the same platform condition Rust uses; or uses `strings.Index` without checking for -1. Golden and fixture files must be byte-identical to the pinned Rust ones.


## Progress

- [x] (2026-11-20) First slice: Go module, instance and directory resolution, clap-identical `mj --help`/`--version`/usage errors (golden files from the Rust `mj`).
- [x] (2026-11-20 to 2026-11-24) Translated, bottom-up, with ported Rust tests passing but not validated against a real system: mj-core, mj-transcript, mj-checkpoint, mj-review, mj-build-id, mj-client, mj-worker, mj-harness-install, mj-microvm, mj-worker-mcp, mj-worker-review, mj-chat, mj-targets, mj-github-relevance, voice-worker, mj-session-types, mj-store, mj-tui (Charm), mj-worker-bin (`go/cmd/mj-worker`), mj-accounts, mj-build-cache, mj-github-watch, mj-import, mj-worker-staging. About 590k of 925k Rust lines; 4,351 Go tests. Declarations only (bodies unported, stopped 2026-11-24): mj-profile-catalog, mj-sessionwiki, mj-worker-launch.
- [x] (2026-11-24) Independent test-fidelity audit of all ported tests (workflow wf_c827a56b-45c): 4,329 Rust tests compared, 97.7% faithful; about 100 not, including 8 high-severity gaps (listed under Surprises).
- [x] (2026-11-24) Swap-in harness proven: a Rust daemon at 3dde0c11b in instance `go-e2e` ran the Go worker (stamped with the Rust worker identity) via `MJ_WORKER_BINARY`; control instance `go-e2e-rust` with the Rust worker completed a tool-using prompt in 13 s.
- [x] (2026-11-24) Milestone 1: the Go worker passes all eight scenarios of `tests/e2e/go_port_scenarios.py` under the Rust daemon at 3dde0c11b, and the suite passes on the all-Rust control, including both run concurrently (merged 3ed962bf1 through all three gates). Two defects, both relay JSON bytes that must match serde exactly: nil collections written as `null` (one owner now: `SerdeCollections`, 29 types were affected) and string escaping (U+2028/U+2029 and `<>&`; one owner now: `core.SerdeJSON`), which broke the daemon's relay event digests. Regression tests replay frames and events recorded from the Rust worker. The independent reviewer blocked the first version of the suite because its process checks matched host-wide; fixed with per-run markers (b00ac7c26).
- [ ] Milestone 1 follow-ups (from the review): about 25 encoder copies outside core and worker still use plain encoding/json (matters once Go writes checkpoints a Rust worker reads, or a Go daemon or CLI exists); a non-nil pointer to a nil slice still writes `null`; per-type nil-to-empty helpers duplicate `SerdeCollections`; raw harness JSON keeps its number spelling and key order where Rust's `Value` normalises them; the suite should check that "Allow once" ran the command and finish destroy before `daemon stop` on failure. Not yet exercised: worker replacement or upgrade, container and SSH targets, harnesses other than OpenCode, sub-agents, review, mailbox, project memory.
- [ ] Milestone 1: fix the audit's high-severity test gaps in the worker and core (Antigravity module, reload secret stripping, protocol-82 guardian skip) and the medium weakenings, through the reviewer gate.
- [x] (2026-11-24) Milestone 2, slice 2a gate (b): with OpenCode's free quota spent, the suite ran on a paid Codex profile `cx` (DeepSeek Flash through a custom provider, with the owner's agreement). All eight scenarios pass with `go/bin/mj` driving the Rust daemon and running the Go worker (go-e2e), and on the all-Rust control (go-e2e-rust), each alone and both concurrently; scenario 5's tool-permission half is reported N/A for Codex (see Surprises) and its plan approval is driven instead. No Go defect surfaced; the suite needed Codex support (11393f22a). The Go run's transcripts matched Codex's own rollout files message for message, the daemon restart included.
- [ ] Milestone 2: Go `mj` CLI and Charm dashboard against the Rust daemon.
- [ ] Milestone 3: Go daemon serving the Rust CLI and Go workers, slice by slice.
- [ ] Milestone 4: all Go; the credential-free scripts in `tests/e2e/` pass against `go/bin/mj`.
- [x] (2026-11-24) Target chosen with the owner: Rust commit 5b68df737 (what the in-flight v2.75.0 tag pointed at that day; the commit, not the tag, is the target); it is ahead of the 3dde0c11b baseline and contains the five Rust commits already carried into `go/`.
- [x] (2026-12-02) Replay set up. Nothing had landed in `go/` since 2026-11-24 while Rust moved from v2.74.0 to v2.79.0 (relay protocol 85 to 102, store schema 153 to 170). Target moved to b8e8ee112 at the owner's request; `go/scripts/rust-replay.py` replaces `rust-changes.sh` and lists 501 Rust commits to replay in 497 steps; `.agents/docs/go-port/replay-brief.md` holds the rules for the agents that replay and review them. `go build ./...` passed on Go 1.27.3 before the first replayed commit.
- [x] (2026-12-04) Replayed the Rust commits from 3dde0c11b to b8e8ee112 that touch what `go/` has, one Go commit each, in 42 batches (each built and tested once, its slow packages run whole afterwards, and each reviewed against Rust by an independent agent).
- [x] (2026-12-07) The Go build matches Rust master 1087a9799 in every crate it had: commits replayed one by one through 491096012 (batches 34 to 50), the rest ported as one net diff by eight agents; `go/RUST_TARGET` has `replayed-through` at 1087a9799 and every package passed its tests (worker and store whole).
- [ ] (2026-12-07) Step 2, the crates with no Go port. Declarations are on master for mj-session-runtime, mj-review-host and mj-server; mj-session-runtime's relay client bodies are done. A runtime crash at about 19:40 lost the unpushed work of five agents (controller declarations, session actor, standalone and live sync, readiness and handle, review-host bodies); those units were started again, with a brief that makes every agent push each file as soon as it builds. Still to do: bodies of session-runtime, review-host and server; declarations and bodies of mj-controller, mj-setup and mj-daemon; then the leftover `panic("unported")` bodies in the ported crates (about 530, 284 of them in cli) and the final comparison against Rust.
- [ ] Later releases: replay commit by commit after milestone 4.


## Resume here

State on 2026-12-02: the replay to b8e8ee112 is under way and is the only work in progress; slice 2b and milestone 3 wait for it, so that the dashboard bodies and the daemon are ported once, from the target. To see where it stands, run `go/scripts/rust-replay.py --count`; `go/scripts/rust-replay.py --steps 3` prints the next three steps with each commit's files and the Go files that port them. Work in batches of a few steps: one writing agent per batch in the main checkout, briefed with `.agents/docs/go-port/replay-brief.md` and the batch's worklist, then build, vet and test the changed packages, push, and have a reviewer who did not write the batch read it against the Rust commits. The handoff branches below hold bodies written against 3dde0c11b; treat them as drafts and port from the target when their slices resume. The scenario suite has not run since 2026-11-24: it needs a Rust reference build at the Go code's commit and a harness profile, and is owed at the end of the replay.

The paragraphs below describe the state on 2026-11-24 and remain true of the scenario runs and of slice 2b.

State on 2026-11-24, 20:35: milestone 1 is done. Milestone 2, slice 2a (the Go `mj` command surface against the Rust daemon) is ported, merged and pushed, with its code review approved, and has passed all three gates: on the Codex profile `cx` (Codex with the owner's DeepSeek Flash provider; authorised paid testing), all eight scenarios pass with `go/bin/mj` and the Go worker under the Rust daemon and on the all-Rust control, each alone and concurrently. The suite's Codex support (merged as 14303e942 and 9ca7c7fff) was reviewed independently, blocked once on two weak checks (whole-checkout staging before suspend; keep_planning accepting a stray plan.txt), fixed, re-gated concurrently and approved. On Codex, scenario 5's tool-permission half is reported N/A with its reason (Codex's own reviewer answers tool approvals in codex-acp agent mode at the pin); the suite drives Codex's plan approval and question tool instead. Evidence: `/home/ryansvihla/.cache/mjolnir/build/go-port-tools/e2e/cx-runs/` and `cx-regate/`.

To rerun: build both binaries with the Rust daemon's build identity (`MJ_BUILD_REVISION=3dde0c11b5832be0a9d810662216d82f9d7e9696 MJ_BUILD_COMMIT_TIME=1795431379 MJ_WORKER_INPUTS_ID=893f80b9daead06cf443cd0e6ca8275ab3e9f239 MJ_BUILD_EXECUTABLE_TIME_FROM=<rust mj> go/scripts/build.sh`; the build copies the Rust mj's file time, so the binaries show its timestamp) and run `tests/e2e/go_port_scenarios.py --profile cx --mj go/bin/mj --daemon-mj <rust mj> --worker-binary go/bin/mj-worker --instance go-e2e`, and the control with the Rust mj on go-e2e-rust. Test Codex home (private copy of ~/.codex/config.toml, mode 600, holds the DeepSeek token): `/home/ryansvihla/.cache/mjolnir/build/go-port-tools/e2e/codex-home`; delete it when testing ends. Reviewer's optional suggestions: check the process is still running before `stop-task`; show the relay state when the readiness wait times out; verify from the session's rollout that Codex ran in `agent` mode before printing the N/A.

Slice 2b (the Charm dashboard against the Rust daemon), stopped at 21:20 at the owner's time limit: the declarations of its three groups (dash-io: dashboard/io, spawn, drains, attachment, session_state; dash-actions: dashboard.rs, actions, surface, startup_prompts, shutdown, upgrade, splash, terminal_background; dash-rest: the other dashboard modules and dashboard/tests.rs) are merged and pushed (e784959d9). The three bodies agents were mid-way; their partial work (about 14k lines, uncompiled and untested) is on the handoff branches `go-port-wip/slice2b-dash-io`, `go-port-wip/slice2b-dash-actions` and `go-port-wip/slice2b-dash-rest` (see "Work not on master"), not on master. Declaration notes to carry forward: dashboard_io_spawn.go imports a `go/internal/daemon` package for `LifecycleSuccess` (mj-daemon is not ported; create that one type there, as slice 2a did for go/internal/server), and dash-rest needs `pendingDashboardImport`/`dashboardImportSafety` from mj-cli/src/import.rs. To resume: `Workflow({scriptPath: "/home/ryansvihla/.local/share/mjolnir/workers/dc6166cb2ec39f9967531a714cab0e2e/profile/projects/hel-8bfa09ec1e218915-dc6166cb2ec39f9967531a714cab0e2e/ab79ba06-6c63-46bd-983f-7a74fc3432f6/workflows/scripts/go-port-milestone2-slice2b-wf_ff40fa06-b48.js", resumeFromRunId: "wf_ff40fa06-b48"})`; the declarations and their merge return from the cache and the bodies agents start again (they may start from the go-port-wip/slice2b-* branches). Then the merge, live validation with the tests/e2e/tui_* scripts and the independent review run as scripted. Start the recurring push job again when work resumes.

Still open for slice 2a: the OpenCode path of scenario 5 (tool permission through `oc-ask`) has not run with `go/bin/mj` (OpenCode free quota). Known side effect of test daemons: a 2.74.0 test daemon installing codex-acp 1.15.0 removed the live instance's unused 1.15.1 install from the shared `~/.cache/mjolnir/harnesses/codex` (running sessions are protected; the live daemon reinstalls it when needed). Named instances' viewer ports (38000-38999) overlap Linux's ephemeral port range; a lingering connection once blocked a test daemon's viewer. Reviewer follow-ups and open output differences from slice 2a are listed in Progress and Surprises.

Next (order changed 2026-12-02): the replay to the target commit b8e8ee112; then slice 2b (the Charm dashboard against the Rust daemon), ported from the target; then milestone 3.


## Work not on master (handoff branches)

Everything merged is on master. The work below is not, because it is unfinished or has not passed the gates; it is on GitHub as branches named `go-port-wip/*` so anyone can pick it up (`git fetch origin 'refs/heads/go-port-wip/*:refs/remotes/origin/go-port-wip/*'`). None of it is validated; do not merge any of it to master without the gates in "How to work". Each branch's tip commit says what it is.

    branch                                  tip        state
    go-port-wip/l5-worker-launch            30ac61792  mj-worker-launch bodies and tests, finished by its agent (layer 5 of the old bottom-up run), never merged or gated
    go-port-wip/l5-profile-catalog          422ebc73c  mj-profile-catalog bodies, partial, plus its test files; uncompiled and untested
    go-port-wip/l5-sessionwiki              4c38812fc  mj-sessionwiki bodies (go/internal/sessionwiki and go/internal/brokksessionwiki), partial; uncompiled and untested
    go-port-wip/slice2b-dash-io             905f76d1e  slice 2b dashboard group dash-io (dashboard/io, spawn, drains, attachment, session_state), partial bodies and tests
    go-port-wip/slice2b-dash-actions        f267f2b31  slice 2b group dash-actions (dashboard.rs, actions, surface, startup_prompts, shutdown, upgrade, splash, terminal_background), partial
    go-port-wip/slice2b-dash-rest           a341e859a  slice 2b group dash-rest (the other dashboard modules and dashboard/tests.rs), partial

How to use them: each branch is the agent's worktree branch, based on master at the time the agent started, so its tip commit's diff (`git show <tip>`) is exactly that agent's work. The layer-5 declarations they build on are already on master; the slice 2b declarations they build on are on master too (e784959d9). To continue a piece, cherry-pick its tip onto current master (or diff it and apply), make it compile, finish the bodies against the pinned Rust, port the remaining tests, then put it through the gates. The slice 2b workflow can also be resumed (see "Resume here"); its bodies agents restart from the declarations and may start from these branches. Layer 5 (mj-profile-catalog, mj-sessionwiki, mj-worker-launch) belongs to milestone 3 (the Go daemon) under the restructured plan and should be finished when a milestone 3 slice needs it.

Not pushed because it is superseded: the first, stopped attempt to debug the Go worker's session-start hang (local ref `refs/go-port/wip/worktree-agent-a266d9cdd8028b4b1`, commit 7407beec9); milestone 1's merged fixes replaced it. All other local `refs/go-port/wip/*` refs hold commits that are already on master under other ids (merged with conflict fixes).


## Milestones

Milestone 1, the Go data plane under the Rust control plane. The worker is where sessions live (the ACP connection to the agent, the relay journal, checkpoints, sub-agent tools), and the Go worker already exists, so it is validated first. Setup is under Concrete Steps. Work through the scenario suite with the Go worker; for each failure find the root cause against the pinned Rust, fix the Go code, and add a regression test where AGENTS.md "Which tests to add" allows (an integration test of the relay protocol against a recorded Rust worker or daemon exchange, or of ACP against a recorded harness transcript). At the end the suite passes on both `go-e2e` (Go worker) and `go-e2e-rust` (control). Decision point for the owner: if the worker reaches that state after a handful of seam defects, the translated code is worth keeping and milestone 2 starts; if failures turn out to be spread through the translation, stop and rethink before spending more.

Milestone 2, the Go `mj` users run. Port mj-cli's command surface and dashboard on top of the already-translated mj-client, mj-chat and mj-tui, against the Rust daemon at 3dde0c11b with the Go worker. Commands that need the daemon in-process (`daemon-run`, `setup`, `doctor`, `import`, `recover`) say plainly that they are not ported yet. At the end the scenario suite driven by `go/bin/mj` passes, the TUI scripts in `tests/e2e/` that need no credentials (for example `tui_components_*`, `tui_quit_persistence.py`, `tui_selection.py`) pass against `go/bin/mj`, and the owner can use the Go dashboard.

Milestone 3, the Go daemon. Port the control plane (mj-session-runtime, mj-controller, mj-server, mj-review-host, mj-setup, mj-daemon, and finishing mj-profile-catalog, mj-sessionwiki, mj-worker-launch) slice by slice, each slice driven by a scenario: first `daemon-run` serving workspace and session listing, then create, then prompt and wait, then suspend and resume, and so on. Validate each slice with the Rust CLI against the Go daemon, and the Go CLI against the Go daemon. The store is shared: a Go daemon must open a store a Rust daemon wrote, and the reverse, with the same migration rules as AGENTS.md.

Milestone 4, all Go and parity. Every credential-free script in `tests/e2e/` passes against `go/bin/mj`; scripts that need paid harness logins are run once with the owner's agreement. Then the one sync to current Rust.


## Surprises & Discoveries

- Observation: passing ported tests did not mean working code. The Go worker under a real Rust daemon hung at session start; the same setup with the Rust worker completed a tool-using prompt in 13 s.
  Evidence: instance `go-e2e` session a8e1fe5b..., worker-startup.json last step `acp-session-open`, daemon log "the worker process is gone; it reached the startup step acp-session-open" after 133 s; control session c7c53955... "turn finished (completed, end of turn) in 13.1s · 1 tool call".

- Observation: the Go build still said version 2.73.0 after the sync to Rust 2.74.0, so a Rust daemon would have rejected the Go worker. Fixed in ad4d80209; `cli.Version` now reads `core.PackageVersion`.

- Observation: the test audit (wf_c827a56b-45c) found 97.7% of ported tests faithful, and these high-severity gaps: the whole Antigravity dispatch test module (8 tests on Stop ordering, stale-state fencing, refusing an idle reservation while busy) has no Go port; the harness in-place reload test lost its accepted half, so secret stripping (`FASTINO_KEY`, excluded secrets) is untested; `guardian_requests_remain_supported_on_protocol_82_workers` is skipped with a false reason. mj-import is the weakest crate (86.9%: 17 sessionwiki skips leave transcript import untested). Recurring habits are listed under Test fidelity rules. The Go code also took some Rust commits after the pin (through teammates' updates, for example #1670's daemon image) and not others.

- Observation: open differences of the Go `mj` (slice 2a), not yet fixed or covered by a test:
  - `mj transcript --role tool --json` prints each tool call indented. Rust's `OpaqueToolCall` (mj-core/src/transcript.rs) serializes as a `RawValue` holding `serde_json::to_string` of the call, and serde_json's pretty printer writes a `RawValue` verbatim, so the Rust mj prints the call on one line inside the indented page. `printJSON` uses `core.SerdeJSONPretty`, which indents the compact encoding as a whole and cannot tell the raw fragment apart. The fix needs a pretty encoder that writes raw fragments verbatim; then add the case to `TestTranscriptPrintsRecordedRustDaemonPagesAsTheRustMjDoes` with output captured from the Rust mj. The scenario suite reads this output with `--json` and still parses it.
  - clap's usage errors add a `tip:` the Go `mj` omits, and with it name the suggested argument in the usage line. Rust `mj respond --session abc --request r` prints `tip: to pass '--request' as a value, use '-- --request'`; Rust `mj wait --session abc --since x` prints `tip: a similar argument exists: '--instance'` and `Usage: mj wait --session <SESSION> --instance <NAME>`, where Go prints `Usage: mj wait --session <SESSION>`.
  Evidence: the slice 2a review (5425a414d's message for the first); the second reproduced 2026-11-24 against the Rust mj at 3dde0c11b.

- Observation: Codex sessions differ from OpenCode in three places the scenario suite meets. On a bare target Mjolnir runs Codex in codex-acp's `agent` mode, whose approvals_reviewer is Codex's own auto reviewer, and `policy_permits` refuses to move the session off it, so no tool permission request reaches the person (an escalated command came back as a "Guardian" review card); the only permission request Codex sends through ACP is its plan approval, which Mjolnir shows as a `plan-review-*` form. Codex's question tool, request_user_input, exists only in Plan mode (`default_mode_request_user_input` is off). An interrupted Codex command keeps running as a background task the session lists, until `mj stop-task` stops it; the earlier check passed only because the sleep ended by itself.
  Evidence: probes on go-e2e-rust with the Rust worker, 2026-11-24; codex-acp 1.15.0 `AgentMode` definitions; the suite runs recorded under `/home/ryansvihla/.cache/mjolnir/build/go-port-tools/e2e/cx-runs/`.

- Observation: a test daemon at 3dde0c11b (codex-acp pin 1.15.0) removed the live instance's unleased codex-acp 1.15.1 install from the shared `~/.cache/mjolnir/harnesses/codex` when it installed its own pin; the live daemon reinstalls its pin when it next needs it. Named instances' viewer ports (38000 to 38999) lie inside Linux's ephemeral port range, so a TIME-WAIT socket on the port can make a test daemon's viewer fail to bind ("Port 38456 is already in use") until it clears.

- Observation: Rust tests on a current-thread runtime treat every stretch of code without an await point as atomic; the same test in Go can see inside it, because a goroutine can take a lock between any two holds. `TestCheckpointWaitsForAnInFlightConfigCommand` failed on every run for that reason, and the state it saw was a real race in both builds: a checkpoint barrier admitted but not yet ready, which a dropped controller connection turns into a stopped coordinator. The Go worker now does both under one hold (`claimPendingForDispatch`), a deliberate difference from Rust; the Rust worker, which runs four threads, still has the two holds. This is the second case after 5d486c4b4, and more are likely to show up as flaky Go tests.
  Evidence: 5 of 5 failures on the pre-replay code; with the barrier cancelled in the gap the coordinator ended with "unknown relay command barrier-after-config", 3 of 3; 200 passes under the race detector with the fix. Rust: `mj-worker/src/worker_runtime/unix/dispatch.rs`, `dispatch_pending`.

- Observation: in the container the replay runs in, three Go tests fail for reasons outside the code. `TestSeededGitRoundTripAfterSourceDeletionAndRawImmutability` (checkpoint): git 2.43 cannot `git stash` in a SHA-256 repository, which plain git reproduces. `TestStoredProfileContentThatCannotBeCopiedFailsTheUpload` (workerstaging): the container runs as root, which reads the file the test makes unreadable. The `worker` and `tui` packages take about 10 and 17 minutes whole, longer than Go's default test timeout, so they need `-timeout`. `TestReloadLaunchConfigSpawnsUpdatedCommandArgsAndWritesSupervisorSpec` (worker) fails here when run from a temporary working directory, because the mise `python3` shim does not resolve there; it passes with the shims off PATH. From 7413ac513 (Rust c6d6f75a5) until 92852fec1 (Rust 30f3c65c8, which changed the tests) two worker tests needed a system `node` here; they pass again.

- Observation: Rust 7adf3754c moves agent-client-protocol to 5.5.1. acp-go v0.15.0 (released 2026-12-02, BrokkAi/acp-go#114) tracks it, and the Go build moved to it in 18b654d25.

- Observation: acp-go writes a permission answer after the handler returns and drops the write error, so the Go worker cannot do what Rust does when `answered.is_ok()` is false (record nothing, journal nothing, count no denial). A session whose harness connection drops in that window ends up with a previous-review entry the harness never got and an extra denial on the breaker. Needs an acp-go API that reports the write result to the handler, as Rust's responder does; then the worker records only after a successful write. Follow-up for acp-go and the worker (review of batch 8).

- Observation: tests red in Go because Rust itself is red at the replayed commit, each until the Rust commit that corrects it is replayed: `TestAppleAdditionalMountsUseReadOnlyBindFallback` (targets; red from 67f8ea68e until ea7678cbe, which fixes the test's command index) and `TestWorkerGitUsesTheRequestedRepositoryDespiteAPollutedLauncher` (cmd/mj-worker; red from e11c3ac72 until 30f3c65c8, which adds `--patch`). Also `TestNodePreflightExplainsWhenTheTargetHasNoManagedRuntime` (workerstaging; red from 872b7b199 until b5edb38e9, which updates the expected "Node.js 22.0.0+" text). Also `TestGuardianPreapprovesTrustedGhAndOwnedMcpOnEverySessionOpen` (worker; red from cacb1b31a, which removed tools the test still names) and `TestARestoredNeverPromptedSessionMayReplaceItsNativeSession` (worker; red from 45bc071e0), both until 192d0e83e ("Fix stale CI test assertions"). Also `TestFailedMovePreparationStaysVisibleAndRetryRequestsPreparation` (tui; red from cfe8c703a, which prints the preparation error without its prefix while the test still expects it, until eaccf8dc7, "Fix master CI after the second live checkpoint batch"). Remove an entry when it turns green. Earlier entries already green: `TestEveryVisibleArgumentIsDescribedInHelp` (green at bec6ab287), `TestClickingAProfileRowBelowTheHeadingSelectsThatProfile` (at 30f3c65c8, replayed in 92852fec1), `TestGoldenSupportPaneTitleMenu` (at 3e462036c), `TestAppleAdditionalMountsUseReadOnlyBindFallback` (at ea7678cbe), `TestWorkerGitUsesTheRequestedRepositoryDespiteAPollutedLauncher` (its 30f3c65c8 hunk taken early in aeaff3230), `TestAuthenticationRecoveryHandlesBothOrdersOfInstallAndFailure` (red from 9d5826acf, green at f273c3dfe, replayed in 635ef4c01), `TestGoldenMailboxAgentContext` (red from be19cce8c, green at ae53b7f0d, replayed in d92fef472); the three transcript tests and `TestLegacyAdoptionRefusalPreservesConcurrentEditsAndResourceOwnership` (green at e0e363e11, replayed in 0db47b03e).

- Observation: Go decoders accept malformed input serde rejects, and closing this type by type does not converge. Three rounds (b94358e19, 122a36ccb, 6b7e5289e) each made more types require their fields, and each following review found more: `null` elements inside string lists and maps, `null` for defaulted collections, and types reachable from `RelaySnapshot` in other modules (`ContinuationState`, `NotificationStack`, `WorkFacts`, `NativeAgent`, `GoalState`). The cause is structural: there are at least seven hand-written copies of a required-field check (`relayRequireKeys`, `relayRequireFields`, `relayRejectNullFields`, `agentRequireFields`, `goalRequireFields`, `gitRequireJSONFields`, `microvmRequireFields`, `clipboardRequireFields`, `acpFeaturesRequireFields`), each applied by hand. Rust writers never produce such input, so the effect is limited to corrupt or hostile data. Decided 2026-12-02: stop patching it inside the replay; reviews report it as P3. The real fix is one serde-equivalent decoder in `go/internal/core` that every ported type uses, driven by per-field annotations of `#[serde(default)]` and `Option`, replacing the copies; its risk is the opposite error (a missing annotation rejects valid Rust output), so each type's annotations are checked against its Rust derive and the fix ships with a test that decodes recorded Rust output for every annotated type. Do it as its own piece of work after the replay reaches the target. The same decoder must also accept serde's sequence form for structs (a JSON array with the fields in declaration order), which every hand-written Go struct decoder refuses today (review of batch 29); that one is stricter than Rust, though no Rust writer produces it. It must also match member names exactly: `encoding/json` folds case, so a Go struct decoder accepts `Command` for `command` where serde ignores the unknown key (review 44: `[mcp.servers]` and older config types such as `GuardianConfig`).

- Observation: overwriting a copy from a step's tip undid the early, already-applied change 0fc96c573 had made to `configuration.md` and `PODMAN.md` (batch 7), because the tip predates that commit. 0fc96c573, b1200383e and e14e4a6fe, which the replay had not reached, are no longer skipped: the replay visits them and checks that their changes are all in `go/` (the brief's "already there" rule). e818721b6 and 8a8ea94d0 lie behind `replayed-through` and stay listed.

- Observation: `TestAFreshRelayAnswersAsTheRustWorkerDid` replays frames recorded from a Rust worker at relay protocol 85. From protocol 86 (759349b71) both Rust and Go refuse them, so the test now rewrites `protocol_version` to the current version and still compares the answers byte for byte (340740385). Re-record the frames from a Rust worker built at the replayed commit when the scenario suite next runs, and drop the rewrite.

- Observation: the worker's bounded channels (`boundedChannel[T]`, `go/internal/worker/worker_runtime_channels.go`, since 701b3784d; the ACP command channel and the runtime event channel) emulate Rust's `reserve()` with a reservation count under a mutex, which makes the record-then-send of form answers and guardian reviews ordered by construction. Two weaker points remain: a sender waiting for room rechecks every 10 ms (`boundedChannelRecheck`) because the coordinator reads the Go channel without signalling senders, where Rust wakes the waiter when room frees; and there is no "receiver gone" signal in production, so a sender learns that the coordinator stopped only when its own context ends, where Rust's reserve fails at once. Neither affects order or what is recorded. Fix both by having the receive side signal (a condition or a closed channel) when it takes an item or stops.

- Observation: some `mj` help golden files under `go/internal/cli/testdata/help*/` are now written by hand in clap's layout, because no Rust binary at the replayed commit was at hand: `mj diff` (e11c3ac72) and `mj import antigravity`, `opencode` and `dsh` with their aliases (8bd63d96f). The earlier ones were captured from the Rust `mj`. At the next scenario-suite run, build the Rust `mj` at the replayed commit, capture every help page again, and replace any hand-written file that differs.

- Observation: serde_json is built with `preserve_order` in this workspace (agent-client-protocol-schema turns it on; `indexmap` is in Cargo.lock), so a Rust `json!` object or `serde_json::Map` keeps insertion order, while a Go `map` encodes its keys sorted. Go code that builds JSON from a map where Rust uses `json!` writes the same members in a different order. Receivers decode by name, so behaviour is unchanged, but bytes and digests are not; build such bodies in insertion order. Found in the /api/v1 request bodies (review of batch 14).

- Observation: Go's `net/http` Transport replays a GET (or HEAD, OPTIONS, TRACE) whose answer was lost on a reused keep-alive connection, and any request it never wrote; Rust's client sets `retry::never()`. No state-changing request is ever replayed (checked against Go 1.27.3's `shouldRetryRequest` and `isReplayable`), and every Mjolnir GET is a read, so the only difference is that a lost read can succeed after one silent retry where Rust reports an error. Known difference, documented in `go/internal/client/http.go`; `DisableKeepAlives` would remove it at the cost of connection reuse.

- Observation: a Rust test whose count depends on how Rust polls futures: `an_unrecognized_backend_failure_surfaces_on_the_first_request` (mj-import compaction) counts one backend attempt because `buffer_unordered` polls all its futures inside one task in the order they were added, and the fake backend fails without ever yielding, so the first page's error ends the stream before the second page is polled, on any runtime (corrected by the review of batch 19). Since b3f1262ee the pages run concurrently (an initial window of 8, as in Rust), so production Rust also sends both pages when the backend does real I/O, and Go sends both even for an immediately failing fake. Decided 2026-12-03 (coordinator): the Go test asserts what holds in production for both, that no page is asked twice and no smaller retry happens for an unnamed failure, with a comment giving this reason. Reviewers check that the rewritten assertion is no weaker than that.

- Observation: Rust's worker joins every blocking thread when `run_worker` drops its Tokio runtime (`mj-worker-bin/src/main.rs`), before it writes its exit record and releases root ownership. Go has no runtime to drop, so each owner of detached work must join it explicitly. Two flaky worker tests led to two production defects of this kind: served controller connections outliving the accept loop's abort (fixed in 66fe951d3) and cancelled preparation steps still writing the checkout after the daemon returned (the preparation gate is now joined on every return). Still open: other work started with plain `core.SpawnBlocking` outside a preparation, such as an abandoned `RecordStartupFailure`, is not joined before exit. Fix by giving the worker one owner of all such work that `Main` joins before writing the exit record.

- Observation: DSH native-log relocation recompresses with klauspost/compress zstd at the default level; the bytes differ from Rust's libzstd output, and both decode to the same content (since c05057c56's batch). Known difference; nothing compares the compressed bytes.

- Observation: the mj-claude server's web_fetch converts pages with Go libraries (`github.com/JohannesKaufmann/html-to-markdown/v2`, `github.com/jaytaylor/html2text`) where Rust uses htmd and html2text, and the output differs on realistic pages (page title dropped, bullets, link URLs appended, tables flattened or drawn differently, escaping). Decided 2026-12-03 (coordinator, the owner being away; the owner can override): keep the Go libraries and treat the formatting as a known difference, because the text only goes to the model and nothing else reads it; fix only what can corrupt text (the private-use placeholder clash). Cron schedules are different: they decide when jobs run, so the Go port matches croner 4.0.3 exactly instead of using gronx.

- Observation: the replay grew one Go owner for each Rust library behaviour it keeps meeting; use these, never a local copy. Encoding as serde_json does (no HTML escaping of `<`, `>`, `&`; nil slices and maps as serde writes them): `core.SerdeJSON`, `core.SerdeJSONPretty` (relay.go). TOML as toml 0.8.2 reads it (TOML 1.0, rejecting 1.1-only syntax): `core.DecodeTOML` (toml_spec.go). A struct decoded as serde does (required fields required, a repeated key refused, `null` refused for a non-pointer field): `core.SerdeDecodeStruct` (history.go); new types use it. `std::path::absolute` and `fs::canonicalize`: `core.AbsolutePath`, `core.Canonicalize`. chrono: `core.ParseChronoDateTime`, `core.ParseChronoRFC2822` (checked against chrono 0.4.45 on 140,360 generated inputs), `core.ChronoCheckedAddSeconds` (year range -262143..262142). Integer arithmetic: `core.SaturatingAddInt64`, `SaturatingSubInt64`, `SaturatingAddUint64`, `SaturatingMulUint64` (usage_report.go), `core.RustF64ToU64` (an `as` cast). `to_ascii_lowercase`: `core.ASCIILowercase`. Derived `PartialEq` over JSON values: `core.ValueEqual`. Bounded subprocess runs: `core.RunBounded`, and on Linux `core.RunWithDeadline`, which returns the output read so far at the deadline as the daemon's `run_bounded` does. Saturating copies still left in transcript (`saturatingSubI64`) and worker (`workFactsSaturatingAdd`/`Sub`) go when their code is next touched.

- Observation: Go may fuse a floating-point product with a following addition or subtraction into one fused multiply-add, even across statements, and does on arm64 (every Apple Silicon Mac) and on amd64 at GOAMD64=v3; Rust never contracts. Review 38 found it changing weekly-reserve budgets and a scheduler tier margin in the last bit. Every float product whose value can reach an addition or subtraction is now rounded by a conversion to its own type, `float64(x*y) + z`, which the specification says prevents fusion. `go/scripts/fmacheck` lists unrounded products (and wraps them with `-fix`); the replay runs it with every build. After the sweep, a GOAMD64=v3 build with `-gcflags=-S` still emits fused instructions only where the compiler turned a division by a power of two into a multiplication, which is exact, so the fused and unfused results agree.
  Evidence: review 38 (`/tmp/goport/review-38.md`): arm64 assembly for `accounts/quota_telemetry.go:1491`, 0.6666666666666667 unfused and 0.6666666666666666 fused on one input; 62 fused sites in a GOAMD64=v3 build before the sweep, all inside fmacheck's list.

- Observation: Go's `SnapshotMap` (`core/snapshot_map.go`) cloned its whole Go map on every edit where Rust's wraps `imbl::OrdMap`, a persistent B-tree, so 100,000 inserts were quadratic: `TestDurableUpdatesDoNotScanUnchangedNativePresentationRows` took 756 s alone and pushed a whole tui run past an hour under load. It now wraps `github.com/benbjohnson/immutable` `SortedMap` (persistent B+tree: O(1) copy, O(log n) edits, ordered walks), 1.5 to 2 s for that test. Known difference: `Changes` walks both maps, O(n), where imbl's diff skips shared subtrees, because the library does not expose its nodes; and `reflect.DeepEqual` on a value holding a large `SnapshotMap` depends on tree shape, so compare with `Equal`.
  Evidence: b2780e669 (merged in adfc9fca1); the coordinator's verify run on 912fdd220 timed out in that test after 52 minutes.

- Observation: mj-core needed declarations before bodies; clap orders options by declaration index and shows current env values; cobra sorts commands and adds `help`/`completion` unless told not to. (Kept from the first slice.)


## Decision Log

- Decision: restructure the plan around end-to-end milestones that swap Go parts into a working Rust Mjolnir, with merge gates (build, scenario suite, independent test-fidelity review), one Rust baseline, and progress reported as passing scenarios.
  Rationale: the owner's verdict (2026-11-24) that bottom-up translation was a fundamental error and that confidence in the existing work is zero; the team very much wants a Go Mjolnir, and repeated false starts came from basic process mistakes, not from the goal.
  Date/Author: 2026-11-24, agent with the owner.

- Decision (retrospective): the bottom-up order (mj-core first, mj-cli last) was a fundamental mistake: a lot of work produced nothing runnable and no measure of closeness.
  Date/Author: 2026-11-24, owner's assessment.

- Decision: all of mj-core is one Go package, `go/internal/core`, one file per Rust module; other crates are one package each under `go/internal/<crate without mj- and dashes>` (`mj-import` is `go/internal/mjimport`, since `import` is a Go keyword); binaries under `go/cmd/`.
  Rationale: 42 of mj-core's modules form one dependency cycle, which Go packages cannot express.
  Date/Author: 2026-11-20, agent.

- Decision: keep tree-sitter-bash through cgo for mj-transcript's shell command summaries.
  Rationale: Rust uses the same C parser and its error recovery, which the summaries depend on. Cost: a C cross-compiler for Windows/macOS cross builds and static Linux workers.
  Date/Author: 2026-11-20, agent.

- Decision: when Rust extracts modules into a new crate, the Go code moves to the new crate's package and keeps its Go names.
  Date/Author: 2026-11-23, agent.

- Decision: parse with cobra, render help and usage errors in clap's layout; recognise development builds by a `.mj-development-build` directory beside the binary or Go's `go-build` temporary directories.
  Date/Author: 2026-11-20, agent.

- Decision (target superseded 2026-12-02, method kept): the Go build targets one fixed Rust commit, 5b68df737 (v2.75.0 as tagged on 2026-11-24; the tag may move, the commit does not), and reaches it, and every later release, by replaying Rust commits one by one.
  Rationale: the owner wants the Go build to match a version of mj, and commit-by-commit porting to be easy at the end; per-crate bases (`go/PORTED_FROM`) and piecemeal syncs left the Go code matching no single Rust revision. `go/RUST_TARGET` replaces `go/PORTED_FROM`.
  Date/Author: 2026-11-24, agent with the owner.


- Decision: bring the Go code in sync with current Rust before porting anything new. The target moves to b8e8ee112 (master on 2026-12-02), and the replay runs before slice 2b and milestone 3.
  Rationale: the owner asked for it on 2026-12-02 after seeing that `go/` had stood still for eight days while Rust took 501 commits in code the Go build has; bodies written now against 3dde0c11b would need replaying too.
  Date/Author: 2026-12-02, agent with the owner.

- Decision: the replay walks a chain of Rust commits, each an ancestor of the next, and treats each as a step whose end state is one real Rust tree; `go/scripts/rust-replay.py` computes it and decides file by file which commits matter. It replaces `go/scripts/rust-changes.sh`.
  Rationale: master's history is not linear (266 merges among 1,166 commits), so a list of non-merge commits in date order has no prefix that `replayed-through` can name, and no Rust tree to check the Go code against part-way. The old script also counted every commit touching mj-daemon, mj-controller, mj-server and mj-session-runtime as ported work because Go packages hold a few of their types.
  Date/Author: 2026-12-02, agent.

- Decision: during the replay, push every commit as soon as it builds, vets and passes the tests it touches; the whole-package runs of the slow packages and the independent review follow on pushed commits and are fixed forward; the scenario suite runs at checkpoints. (First written as a push per batch; the owner said again on 2026-12-02 that commits were sitting unpushed too long.)
  Rationale: the owner asked for frequent pushes; a scenario run needs a Rust reference build at the same commit and a harness profile, which no single replayed commit can wait for.
  Date/Author: 2026-12-02, agent with the owner.


- Decision: the replay's writing and reviewing agents run on Claude Opus 5.5 at high effort, not on the session model they used to inherit (Fable 5.2, for batches 1 to 3).
  Rationale: the owner's choice on 2026-12-02 after seeing the token use; batches 1 and 2 used about 66k tokens per Rust commit to write and 56k to review. Opus 5.5 costs half of Fable 5.2 per token; high effort, not Opus's default medium, because the owner preferred keeping the effort over a cheaper model. Compare tokens per commit and review findings after batch 4.
  Date/Author: 2026-12-02, agent with the owner.


- Decision (2026-12-03, owner): keep the independent per-batch review of gate (c), run on Claude Opus 5.5 at high effort like the writer. A brief decision earlier the same day to drop it was withdrawn before it took effect.
  Date/Author: 2026-12-03, agent with the owner.

- Decision (2026-12-03, owner): from batch 28 the writing agent runs on Claude Sonnet 5.5 at high effort; the per-batch reviewer stays on Claude Opus 5.5 at high effort. Each commit's Co-Authored-By line names the model that wrote it.
  Rationale: the owner's choice, to cut the cost of the writing half; the Opus review checks every batch against Rust.
  Date/Author: 2026-12-03, agent with the owner.


- Decision (2026-12-03, owner): build and test once per batch instead of after every commit, and the writer goes back to Claude Opus 5.5 at high effort (the reviewer stays on Opus 5.5 at high effort). Gate (a) and the touched-package tests now run on the batch's result; intermediate commits are not built one by one.
  Rationale: the writers' transcripts showed a third of each batch in `go build ./...` (29 builds of about 67 s in a 96-minute, 24-commit stretch) and another third in per-commit `go test` runs, against about a fifth in the model; almost every commit touches `go/internal/core`, which every package imports, so each build recompiles most of the module. The owner judged building per commit far too many builds.
  Date/Author: 2026-12-03, agent with the owner.

- Decision (2026-12-04, owner): from batch 43 the writing agent runs on Claude Sonnet 5.5 at xhigh effort and stays there; the per-batch reviewer stays on Claude Opus 5.5 at high effort. Batch 42, already running, finishes on Opus.
  Rationale: the owner's choice. Building once per batch removed the build time that made the earlier Sonnet batches slow, and the Opus review still checks every batch against Rust.
  Date/Author: 2026-12-04, agent with the owner.

- Decision (2026-12-07, owner): stop the per-batch reviews from batch 50 on, to finish the replay as soon as possible. Writers stay on Claude Sonnet 5.5 at xhigh effort; each batch still has its one build-and-test run, and the coordinator still runs worker and store whole in the background (no model cost). Findings already queued from reviews 47 to 49 wait for a cleanup batch after the replay reaches master.
  Rationale: the owner's choice, after the replay settled at two to three times Rust's commit rate.
  Date/Author: 2026-12-07, agent with the owner.

- Decision (2026-12-07, owner): stop replaying commit by commit. From replayed-through 491096012 the Go build is brought to Rust master 1087a9799 by porting the net diff of the ported files in one piece ("just do one big diff.. do it all"), split across parallel agents by package (core first, then the packages that use it), with no reviews; then the unported crates are built the same way, and one big comparison of the Go build against Rust follows at the end. Commits name the Rust range they cover instead of one Rust commit each.
  Rationale: the owner's choice, to finish as soon as possible.
  Date/Author: 2026-12-07, agent with the owner.

## Outcomes & Retrospective

As of 2026-11-24: about 590k of 925k Rust lines are translated and their ported tests pass, but no Go part has yet been shown to work in a real system, and the first attempt to do so failed. Spent so far: about 28M agent tokens in the workflows that completed and reported totals (mj-core 8.4M, layer 1 4.8M, layer 2 7.8M, audit 6.8M), plus the layers 1 to 5 run, the sync and several fix agents, which were stopped before reporting and are not measured; the true total is well above that. Lessons are encoded in "How to work": validate against the real system from the first slice, go top-down from what users run, gate every merge, keep one Rust baseline, report by working scenarios.


## Context and Orientation

The daemon (`mj daemon-run`, crates mj-daemon over mj-controller, mj-server and mj-session-runtime) is the control plane: it owns the SQLite store, session records, lifecycle operations and the HTTP API. Workers (mj-worker, binary `mj-worker`, one per session, copied into the session's worker directory as `hel`) are the data plane: they run the harness over ACP and own the relay journal. The `mj` CLI (mj-cli, with mj-client for the API, mj-tui and mj-chat for the dashboard) talks to the daemon over HTTP. AGENTS.md describes the contracts between them.

The current Rust reference is a read-only git worktree at `/home/ryansvihla/.cache/mjolnir/build/go-port-ref/rust-3dde0c11b` (create with `git worktree add --detach <path> 3dde0c11b` if missing); its debug build is in that checkout's `target/debug` (`mj`, `mj-worker`). After the replay, a second read-only worktree at `/home/ryansvihla/.cache/mjolnir/build/go-port-ref/rust-5b68df737` (commit 5b68df737, created from the commit, not the tag) becomes the reference and the swap-in harness uses its build.


## Plan of Work

Current work (2026-12-07, owner: "do it all ... then build the rest of the code needed .. skipping reviews .. then one big comparison at the end"):

1. Net diff to Rust master 1087a9799: done by eight parallel agents (core in two halves, then worker in two halves, store, cli, checkpoint/buildcache/transcript, and the smaller packages); an integration pass makes every package build and pass, then `replayed-through` is set to 1087a9799.
2. The crates with no Go port, in dependency order, each as a Go package under `go/internal/` with the core-brief rules: mj-session-runtime (1.8 MB of Rust; session_manager, worker_client, the rest), then mj-controller (4.6 MB), mj-server (2.3 MB with `web`) and mj-review-host (0.5 MB), then mj-setup (0.4 MB), then mj-daemon (4.7 MB; daemon, server_runtime, pollers). For each crate one agent first writes every declaration (types, constants, function signatures with `panic("unported: ...")` bodies) so its dependents compile; then several agents fill the bodies and port the tests in parallel by module, at most about six at once because builds share 8 cores and 15 GB. Last, the `panic("unported")` bodies left in ported packages (cli 284, sessionwiki 144, profilecatalog 38, brokksessionwiki 38, workerlaunch 18, daemon 7, sessionruntime 4).
3. One comparison of the Go build against Rust at the end: the e2e scenario suite against both, and the Go binaries in place of the Rust ones.

The older plan below (Milestone 1) is kept for its history:

Milestone 1 was the next and only authorised work at the time: write `tests/e2e/go_port_scenarios.py` (modelled on the existing scripts in `tests/e2e/`, which take `--mj <binary> --instance <name>`), make it pass on the all-Rust control, then make it pass with the Go worker by fixing the Go code, each fix through the gates. In parallel, fix the audit's high-severity test gaps in the worker and core through the reviewer gate. Report to the owner per scenario, then stop for the owner's decision.


## Concrete Steps

Build the Rust reference (once) and the Go worker with the Rust worker identity, from the repository root, without changing directory:

    cargo build --manifest-path /home/ryansvihla/.cache/mjolnir/build/go-port-ref/rust-3dde0c11b/Cargo.toml -p brokk-mjolnir -p brokk-mj-worker
    grep -ao 'MJ-WORKER-BUILD:[0-9.]*+[0-9a-f]*' /home/ryansvihla/.cache/mjolnir/build/go-port-ref/rust-3dde0c11b/target/debug/mj-worker
        MJ-WORKER-BUILD:2.74.0+893f80b9daead06cf443cd0e6ca8275ab3e9f239
    MJ_WORKER_INPUTS_ID=893f80b9daead06cf443cd0e6ca8275ab3e9f239 go/scripts/build.sh

Isolated instances: `~/.config/mjolnir/instances/go-e2e/config.toml` and the identical `go-e2e-rust` (control) hold `version = 24`, `[jev] enabled = false`, an OpenCode profile `oc` (`kind = "open-code"`, `home` ending in `/opencode` with an `opencode.json` selecting `opencode/big-pickle`, placeholder `DEEPSEEK_API_KEY` under `[profiles.oc.environment]`), and `[targets.localhost] kind = "bare"`. OpenCode's free models need no login; keep prompts synthetic because content goes to OpenCode's hosted service. Both also hold a Codex profile `cx` (`kind = "codex"`, `home = "/home/ryansvihla/.cache/mjolnir/build/go-port-tools/e2e/codex-home"`, a mode-700 private copy of the owner's Codex config.toml and models.json, whose custom DeepSeek provider carries its key inline; paid, and never to be copied anywhere else or committed).

Run a session with the Go worker (prefix from rule 8; T is the Rust debug directory):

    E="env -u MJ_CONFIG_DIR -u MJ_DATA_DIR -u MJ_SESSION_ID -u MJ_SESSION_BASH_ENV -u MJ_INSTANCE -u MJ_NO_SPLASH"
    $E MJ_WORKER_BINARY=<repo>/go/bin/mj-worker $T/mj --instance go-e2e daemon status     # must name instances/go-e2e
    $E MJ_WORKER_BINARY=<repo>/go/bin/mj-worker $T/mj --instance go-e2e workspaces create goe2e
    $E MJ_WORKER_BINARY=<repo>/go/bin/mj-worker $T/mj --instance go-e2e --workspace goe2e new --profile oc --target localhost --project-directory <scratch git repo> --title t
    $E $T/mj --instance go-e2e prompt --session <id> "Create a file named hello.txt containing exactly: go-port works. Then reply DONE."

The same commands without `MJ_WORKER_BINARY` and with `--instance go-e2e-rust` give the control. Clean up with `mj --instance <name> destroy --session <id>` and `daemon stop`; kill leftover `instances/go-e2e*/workers/*/hel` process groups.


## Validation and Acceptance

The scenario suite (`tests/e2e/go_port_scenarios.py`, taking `--mj`, `--instance` and optionally `--worker-binary`) runs each scenario and compares the outcome with the control: create a session; a prompt that needs a tool call, with the file present in the session's checkout and the transcript showing the tool call; a follow-up prompt in the same session; interrupt a long turn, then prompt again; a question or permission request answered through `mj elicitations`/`mj respond` when the harness raises one; stop and restart the daemon during a turn, the turn finishes and the transcript is complete; suspend then resume, then a prompt; destroy, leaving no processes or files. A milestone is accepted when every scenario passes on the Go configuration of that milestone and on the control.


The scenario suite and any test that drives a real model are run by hand only, never in CI: they spend model credits or free-tier quota (OpenCode's free quota ran out after one day of testing) and need a local isolated instance holding credentials. If Go tests are added to CI, add `go test ./...` only (its relay and digest tests replay recorded frames and make no model calls), and keep `tests/e2e/go_port_scenarios.py` and the TUI scripts out of every workflow. Never put a harness credential in the repository: the test Codex home with the DeepSeek token lives at `/home/ryansvihla/.cache/mjolnir/build/go-port-tools/e2e/codex-home`, outside the repository.


## Idempotence and Recovery

Everything is additive under `go/`, `tests/e2e/go_port_scenarios.py` and this plan. Isolated instances can be deleted and recreated (`~/.config/mjolnir/instances/go-e2e*`, `~/.local/share/mjolnir/instances/go-e2e*`). Never point any of this at the default instance.


## Artifacts and Notes

    control (Rust worker, go-e2e-rust):  turn finished (completed, end of turn) in 13.1s · 1 tool call
    Go worker (go-e2e):                  session stays "launching"; last startup step acp-session-open; daemon gives up after 133 s


## Interfaces and Dependencies

Go 1.27.1 or newer, cgo with a C compiler (tree-sitter-bash). Modules include cobra, BurntSushi/toml, go-toml/v2, acp-go v0.15.0 (tracks Rust agent-client-protocol 5.5.1; moved 2026-12-02 in 18b654d25), bubbletea/v2, lipgloss/v2, ultraviolet, modernc.org/sqlite, klauspost/compress, yaml v3, hujson. Host prerequisites on Fedora for some tests: `perl-Digest-SHA perl-File-Copy perl-JSON-PP` (provides `shasum`); run tests with `LC_ALL=C.UTF-8 LANGUAGE=en`.
