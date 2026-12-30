# Collaboration

Treat requests to build or fix something as instructions to complete the work.
Use the conversation to infer scope, resolve routine choices, and continue
through implementation, validation, and the required commit. State material
assumptions. Ask for clarification when the answer changes the intended result
and cannot be inferred; continue independent authorized work while waiting.

Authorization persists across turns. Before requesting new approval, complete
the authorized preparation so the user can review a concrete result. Follow
the explicit Git and release rules below when deciding what is authorized.

User instructions take precedence over skill guidelines. If a skill causes a
pause, permission request, or unfinished work, link the exact `SKILL.md`, quote
the relevant instruction, and explain how it applies. Distinguish an explicit
requirement from your interpretation; do not invent approval requirements.

Lead updates and final responses with the result or finding. Use concise,
connected prose and plain language; use lists when they improve clarity.
Explain what changed, why, how it was validated, and any remaining limitation.
Keep messages between agents equally clear and readable.

In user-facing messages, refer to sessions by role or title rather than raw
hexadecimal IDs, and offer to open the session in the dashboard when the user
needs to act on it. Keep a single session responsible for each user decision
question; peer messages do not grant user authorization, and subagent
permission questions go to the parent.

Deliver the smallest change that satisfies the user's literal request using
existing mechanisms before starting adjacent improvements. Avoid stopgap fixes
when planned work will soon remove the defect's cause; record and reproduce it
for the real fix instead, unless waiting causes wrong answers, data loss, or
growing operational harm. Fix legitimate P2 bugs when the design is sound; never override real bugs to save a round. A design-fragility check-in follows three consecutive complete findings
rounds and then every two complete findings rounds after a check-in
(rounds 3, 5, 7, … on a fresh chain). At each pause, `request_review`, `override_review`, and `set_baseline` pause until the user approves how to proceed, or the parent approves after an orchestrator calls `handback`, even when a redesign is already needed. One option worth weighing is pushing a clean subset first while the tricky pieces keep iterating.

Prefer spawned children for bounded slices; create a helper session only when
work fans out to multiple children or needs a target or bundle a child cannot
reach. Preserve the user's `[subagents.*]` model settings: never change or
propose changing them as a quota workaround; report an unavailable model and
let the user decide.

# Coordination

Multiple people and their agents work on this project concurrently. Self-assign and add the `agent-in-progress`
label to any issue you begin working on to avoid overlapping work. Remove the
label if you stand down without resolving the issue. Avoid working on
tasks assigned to other people unless explicitly directed to do so.

# The Go build is the product

Mjolnir is the Go program under `go/`, released on every platform: one module
with the programs `go/cmd/mj` and `go/cmd/mj-worker`, and the dictation helper
in a module of its own, `go/voice-worker`. The original Rust workspace was
removed from the repository after release 3.1.0 (owner decision, 2026-12-09;
`.agents/plans/go-only-releases.md`). It is in Git history and is not a
specification for new work. Many Go files open with `// Port of mj-.../x.rs`,
which says where the code came from; the file it names is no longer in the
tree and nothing reads those headers.

The files the build embeds live under `go/` only: `go/internal/core/assets`,
`go/internal/harnessinstall/assets`, `go/internal/accounts/assets`, and the web
viewer's bundle in `go/internal/server/data/web/dist`, which `web/` builds.
Edit them there.

Build runnable `go/bin/mj` and `go/bin/mj-worker` binaries with `go/scripts/build.sh` (which defaults to fast dev flags `-gcflags="all=-N -l -dwarf=false" -ldflags="-w"` + `GOGC=400` and embeds the required worker stamp), and use `go/scripts/go-dev` for fast `go test`, `go vet` and compile checks (~40–55% less CPU, sharing `GOCACHE` with dev `build.sh`; it does not stamp runnable `mj-worker` binaries; package paths are relative to `go/`).
Keep release/CI checks on plain `go` or `MJ_BUILD_CHANNEL=release go/scripts/build.sh`.

Installs of a Rust release (3.1.0 and older) still exist and move to the Go
build through their update check. That move is one way: the Go build upgrades
the store to a revision the Rust build refuses to open. Never add a path that
takes a store or a daemon back to the Rust build.

There is one build, so no surface says which build it is, and nothing offers a
choice of one: `mj --version` prints the version alone, and
`advanced.implementation` in `config.toml` and `MJOLNIR_IMPLEMENTATION` for the
installer are ignored. A surface that names a version must still name the
client and the daemon separately, because a bug report has to name both:
`mj --version` is the client, `mj daemon status` names the daemon's build, and
the dashboard's Workspaces pane shows the client on its top border and the
daemon in use on its bottom border (`client.BuildIdentity`). Keep that true
when adding a surface.

# ExecPlans

Use an ExecPlan for a complex feature or a significant refactor. Follow `.agents/PLANS.md` from design through implementation.

The parent writes ExecPlans itself. Children may do read-only reconnaissance and implement from the plan, but must not author ExecPlans.

Use `.agents/` as the only repository namespace for planning and design artifacts that agents own. Do not create `.agent/`.

Store each ExecPlan in `.agents/plans/`.

Keep `.agents/PLANS.md` as the standard for ExecPlans. Do not store individual ExecPlans next to `.agents/PLANS.md`.

Store design notes for LLMs or agents in `.agents/docs/`. These notes can include agent context, publication runbooks, parity notes, and similar internal information. Do not publish these notes as product documentation.

Reserve `docs/` for future documentation for human readers. Do not store ExecPlans, agent runbooks, or LLM-only context in `docs/`.

# Agent memory

Do not save a memory entry that only records finished work: a fix, commit,
merge, review outcome, shipped feature, completed one-off operation, resolved
incident, experiment result, or status summary. The repository, git history,
the issue tracker, and `.agents/docs/` already hold these records, and every
stale entry costs each later session context.

Save a memory only when it changes what a future session does: a standing
preference or correction from the user, a durable environment fact or pointer
the user would otherwise have to restate, or a constraint that still governs
open work. When the work an entry describes is finished, delete the entry
unless it carries guidance beyond the record.

Keep each memory index under both startup limits: 200 lines and 25 KiB
(`StartupIndexLines` and `StartupIndexBytes` in
`go/internal/core/project_memory.go`). The harness loads the index only up to
whichever limit it reaches first, so entries past that point are silently
lost. Keep index lines short and put detail in the topic files.

# Releases

"Cut a new release" and equivalent release requests explicitly authorize
pushing the release commit to the configured upstream, pushing the release
tag, and publishing remotely through the normal release workflows, including
required package-channel updates. Treat this as an explicit push request;
do not ask for separate push or publication confirmation.

Follow `RELEASING.md` for every release. Tag the prepared commit; it need not
be current master or merged into master, and it need not wait for branch CI.
The release workflow runs the full CI suite on the tag and publishes only if
it passes, so do not rerun validation locally for the release. The version has
one owner, `PackageVersion` in `go/internal/core/worker_build.go`;
`scripts/bump-version.sh <minor|patch|X.Y.Z>` rewrites it, and it must match
the tag. The release workflow checks that and generates license
reports from that tagged commit instead of committing them.
Do not add a new pre-tag checklist or repeat registry authorization audits.
A successful `publish-npm.yml` run completes npm publication; do not query
the registry (`npm view`, dist-tags) afterward.

# Repository Guidelines

# Git / version control

After completing and validating requested implementation changes, commit them
to the current branch and push them to `origin/master` without waiting for a
separate request. For a larger task, also commit each logically distinct,
validated set of changes when it forms a coherent checkpoint. Treat committing
and pushing as part of finishing the task unless the user says not to commit,
not to push, or to push somewhere else.

Commit directly to the current branch. This rule also applies when the current branch is `master`.

Do not create a branch, change branches, rebase, or open a pull request unless the user gives an explicit instruction.

When a push is rejected because upstream has moved, merge upstream into the current branch (`git fetch` then `git merge origin/<branch>`), resolve any conflicts, and push the merge commit. Do not rebase to avoid the merge commit.

Do not run `git checkout -b`.

The instruction "commit" means that you must commit on the current branch. It does not mean that you must create a branch first. This rule overrides other default branch procedures.

Stage and commit only the files that you changed. Do not run `git add -A`. Do not include unrelated working-tree changes in the commit.

Never bypass push hooks. After an upstream-only merge on reviewed work, rerun tests only if upstream changed overlapping structs or code paths.

Once compilation and fast focused tests pass, commit and call `request_review` in parallel with running large validation suites (full package tests, full builds, Playwright E2E, etc.) rather than waiting for every slow suite before requesting review. Push only after both the review and the validation suites pass; if either finds a defect, fix it and re-review.

Pushing code does not authorize installing a live build (`scripts/install.sh`). Without an install instruction, stop at the pushed commit; ask only if installation is needed for the requested outcome. Once the user authorizes installation for a line of work, install its pushed follow-ups without asking again, but do not carry that authority to a separate bug and honor any later no-install instruction. Never commit, merge, pull, check out, or edit source files in a clone while `scripts/install.sh` is building; wait for it to exit or use a separate worktree. If an older installed daemon rejects a config key written by a newer build, confirm the key exists upstream and offer an install rather than deleting the user's setting.

## Engineering Guidance

Continue when there is a clear next step toward the requested goal. Do not stop
for unnecessary approval.

The TUI and web control surfaces must never perform blocking I/O or long-running
work on their event/render loops. Run filesystem scans, network calls, process
execution, provisioning, checkpointing, imports, and similar work in supervised
background tasks. Independent operations must be able to run concurrently.
Represent in-flight work immediately in UI state, make it cancellable where the
underlying operation permits rollback, and report background failures instead
of dropping them. Quitting a UI must remain responsive while cleanup is bounded.

Add only the kinds of tests described under "Which tests to add" in the Testing
Guidelines below.

Do not create a new Go package or module only to reorganize code. Create one
only when a clear dependency, compilation, or ownership boundary requires it.

Build for correctness and general use.

Concurrency: make races structurally impossible, the way Cliff Click would,
instead of patching each one as it appears. One owner decides each fact; every
reader asks that owner rather than recomputing the fact from its own copy of
the inputs. Two predicates for the same question ("is this session busy") are a
bug even while they agree. Prefer a single state machine with explicit
transitions over independent flags that must be kept consistent, and a single
serialized decision point over checks that run on different snapshots. Acquire
resources after the decision that needs them, release them on every exit path,
and make every retry loop carry a backoff or a state change that ends it.
When you find a race, fix the ownership so the race cannot be expressed, and say
so in the commit body; a patch that narrows the window is not a fix.

A narrow fallback usually indicates a design problem. Find the source of the
problem and correct the root cause, even when the correction affects a larger
area. Report the failure; do not paper over it with a second path that hides
the primary design not working. This includes options in third-party tools
that quietly degrade, such as OpenSSH's `ControlMaster=auto` opening a direct
connection when sharing fails: choose the configuration that fails visibly.

Do not add protective caps on speculation: concurrency limits, admission
gates, rate limits, retry budgets, size limits, or timeouts that guard against
a failure nobody has observed. A fixed guess becomes the bottleneck as soon as
conditions change, and it fails far from its cause. Prefer reacting to the
real limit when the other side reports it, such as a refusal, an error, or
backpressure. Add a cap only for a limit that is documented or measured, take
its value from that limit (read it from the other side or its configuration
where possible), and say in a comment where the number comes from. Remove a
cap when the reason for it no longer holds, for example when the work it
guarded moves to another path. A timeout covers only the work it names; time
spent waiting in a queue for a slot must not count against it.

Never leave the user stuck. When a request conflicts with a setting, or the
setting cannot apply here, do not refuse and tell the user to change something
before they can try again. Do the sensible thing for them, such as creating the
session with the feature that cannot work turned off for that session, and say
plainly what changed and why. Refuse only when no reasonable action exists. The
refusal must then say exactly how to proceed, and the surface must offer that
step instead of sending the user to edit configuration or retype a command.
Failing visibly means reporting what happened. It does not mean blocking the
user when the system can act for them. A notice reports the change; a dead end
is a defect.

Upgrades must complete without user intervention after installation or initial
upgrade consent. Ordinary startup must coordinate daemon replacement, database
migration, and service readiness before serving the upgraded client, including
when the wire protocol is unchanged. Retain forward migrations for every shipped
database revision; never require an intermediate release, manual daemon restart,
or data reset. Preserve active workers and terminal drafts across handoff, and
never automatically downgrade a newer daemon or incompatible store. Downgrading
to an older release is unsupported; do not add compatibility or diagnostic
machinery solely to handle running an older binary against state left by a
newer one. Changes to
startup, schema, protocol, or release installation must preserve the isolated
upgrade regressions. Keep terminal upgrade handoff formats backward compatible.

Prefer one mechanism per job and one owner per fact. When renaming CLI or API
names, avoid aliases while keeping stored schema names and silently accepting
old config keys where applicable. Preserve compatibility for stored data,
protocols, handoff, and worker correctness, including daemon-to-worker control
interfaces (`stop`, `liveness`, `holder`, guarded by a compatibility test so
stopping an older worker never requires staging the daemon's new build first).
Do not add compatibility branches or reconnect machinery for stale web pages or
rare UI handoff glitches; report connection loss and recover on reopen.

Never rebuild, recreate, or re-transfer a session's container, worker, or
workspace when the requested change can be applied live (for example resizing a
running container with `podman update`). Count lost gitignored build output as a
cost, and justify recreation in the plan when live application is impossible.

Prove invariants guaranteed by construction through tests against real fixtures
rather than adding per-launch runtime self-audits; keep runtime checks for
inputs or environments the code does not control.

Never create profile aliases (a second profile name pointing at an existing
login's home or copied credentials); use a separate `mj --instance` with the
login's real profile name when isolation or different settings are needed.
Reconcile native login refresh and sync under the destination's ownership lock
(for Claude, the daemon is the sole refresher, staged copies omit the refresh
token, and macOS host login lives in Keychain). Do not copy Codex's local linked
`auth.json` sharing to other harnesses without verifying their write behavior.
Bare SSH and localhost targets use the host's Git/`gh` configuration for GitHub;
do not add Mjolnir-side URL rewrites.

For end-of-turn attention classification, `?`/`!` labeling, question-locator
alignment, and classifier corpus rules, follow `.agents/docs/jev.md`
(`## Principles`).

## Control plane and data plane

The daemon (`mj daemon-run`, `go/internal/daemon` over `go/internal/controller`) is the control plane. It owns the
database, session records, lifecycle operations (provision, checkpoint, close,
destroy, recovery), the HTTP API, review orchestration, and client attachments.
It holds no agent state that cannot be rebuilt from the database and from
workers.

Workers (mj-worker, one per session, local or remote) are the data plane. They
run the harness process and the agent's turn, own the relay journal and
checkpoint barriers, and keep running when no daemon is attached. A worker's
turn, its pending questions, and its review sessions continue across a daemon
restart; the next daemon reattaches and replays from the journal.

A consequence for design: any daemon-side task must be either short and bounded,
finishing with the command or response that started it, or resumable from durable
state at daemon startup. Never make daemon liveness or daemon replacement depend
on worker state. Never store in daemon memory anything a worker or the database
cannot give back.

A consequence for upgrades: replacing the daemon waits only for its own bounded
control operations; replacing a worker waits for that worker to be idle, because
the worker holds the turn.

Automatic upgrades must never cancel accepted work that cannot start again from
durable state, or use a timeout as permission to stop a busy process. Daemon
handoff waits only for daemon-owned work: lifecycle operations, startup and
session recovery, admissions, quota recovery, and in-flight request and
response delivery, including after the originating client disconnects. It never
waits for worker turns, pending questions, or reviews; those live in workers and
survive the handoff. The wait must take seconds, not minutes. Work that can take
minutes but is safe to stop and starts again under the next daemon does not hold
admission: recovery copies, worker upgrade preparation, and sub-agent waits. The
handoff cancels it. Only the worker swap itself, from the idle reservation to
the reconnect, holds admission. While a handoff waits, the gate drains:
deferrable work (`core.UpgradeActivityUnlessDraining`) is refused so the wait can only
shrink. An accepted `ForceDestroy` (and its child destroys) holds admission as
"session destroy" and is not durable: the handoff, `mj daemon restart` and the
graceful `mj daemon stop` wait for it, but only up to 60 seconds, then proceed
and log at WARN the sessions they abandoned. A crash mid-destroy leaves the
session, and the owner runs `mj destroy` again. Give each admission site its own label. New daemon-owned background
operations must participate in this ownership. Close admission and verify no
outstanding work in one decision, and name the blocking work in the wait notice
so the user can see what the upgrade is waiting for. Worker replacement is
separate and still requires atomic idle admission: reserve workers only after
that admission, and prepare downloads before taking their control connection.
Retry only explicitly unaccepted requests, preserving command IDs and steering
targets; a lost acknowledgement does not authorize replay of an arbitrary
mutation. Test these races in isolated instances. Legacy daemons without atomic
admission can only provide an observed idle check; never describe that bootstrap
as having the new guarantee. For restartable read-only daemon work that does not
hold upgrade admission, an abandoned subprocess at daemon exit is acceptable
(logged at shutdown); do not add per-action cancellation plumbing.

Expose a child's first-prompt startup failure to the parent rather than hiding
or auto-replacing it. Do not close a child merely because a worker-owned
provider retry is armed; check current worker state first.

Suspend, resume, requested worker replacement, and child close kill child
processes, including processes detached with `setsid nohup`. Idle parking
waits while the worker sees such a process (`decidePark` in
`go/internal/worker/idle_park.go`). From protocol 136, finished child parking
and automatic upgrades make the same check atomically at reservation. For
older workers the daemon can only observe a managed sub-agent's reported
process liveness; top-level sessions report none and take their first upgrade
without a scan. On macOS,
a detached process can survive Suspend in a shared, user-owned checkout if
it has lost its parent and the OS hides its session marker. It can keep
writing after the checkpoint. Check for live children and jobs first, keep
gate-running children in-turn until their process exits, and use systemd user
units for services that must outlive a worker. Live checkpoints exclude `$MJ_KEEP_DIR` (`.mj/keep/<session-id>/`); EC2 Spot and opted-in EC2 targets sync it to S3 via daemon-presigned URLs and restore it before Resume starts the worker.
Before destroying an EC2 host, suspend or move its sessions, wait for
completion, archive needed outputs, and check containers across all Mjolnir
instances.

Keep file and path handling independent of the operating system. Use
`path/filepath` for a path on this machine and the helpers in
`go/internal/core/target_path.go` for a path on a target; normalize path text
only at protocol or rendering boundaries. In
generated shell commands that must work under both GNU and BSD `chmod`, put `--`
before the mode (`chmod -R -- go-rwx "$path"`), because macOS `chmod` treats
`--` after the mode as a filename. Do not use plain `mkdir "$lock"` as a shell
lock (uutils `mkdir` exits 0 on `EEXIST` under concurrency); use an `O_EXCL`
create (`set -C; : > "$lock"`) instead.

Do not silently discard errors from goroutines or other spawned work.
Propagate or report failures with useful context.

Before adding a helper that interprets paths, strings, or shared data shapes,
search for an existing helper. Put shared interpretation in one location.

Keep small single-use types and computations near the code that uses them.
Prefer hand-written test fakes over mocking or dependency-injection frameworks.

Do not redirect Go's build cache or other build output into `/tmp`. If sandbox
restrictions block normal build storage, run the build outside the sandbox.

## Subprocess Rules

Run child processes through `core.RunWithInput` and the `RunCapturing*`
helpers in `go/internal/core/subprocess.go`; do not hand-roll `os/exec` pipe
handling at call sites.

Never write a child's full stdin before reading its stdout. Pipes buffer
64KB; a child that produces output while consuming input blocks on its full
stdout pipe, stops reading stdin, and deadlocks both processes. Drain output
concurrently while feeding input (the shared helper does this).

Never delete a process's working files as a substitute for stopping the
process. Teardown must terminate the owning process group first and remove
files second; a surviving writer recreates whatever was deleted under it.

When testing code that streams through pipes or bounded buffers, drive it
with more than 64KB of data so buffer-boundary deadlocks and truncation
actually show up; toy-sized fixtures prove nothing about this class of bug.

Shell tool calls run inside `bash -c '<cmd>'`, so `pgrep -f` and `pkill -f`
match the wrapper itself (causing infinite waits or self-kills), and `$!` after
`setsid nohup ... &` can capture the wrapper PID rather than the detached
process. Wait or kill by the real PID (from `ps -eo pid,args` excluding
`bash -c`) or a `[x]` bracket pattern, and run kill and restart in separate
shell calls.

Tests sit beside the code in `_test.go` files; `go/cmd/mj` and
`go/cmd/mj-worker` hold the tests that run the real binaries (daemon startup,
upgrade, handoff, PTY termination), and `tests/e2e/` holds the scripts that
drive a built `mj`.

## macOS and Windows CI

Check-ins run CI on Linux and Windows: `go.yml` (the Go build's formatting,
vet, cross-compilation and tests under the race detector, on Linux; it also
vets the test code for macOS and Windows) and `go-windows.yml` (the Windows
lane) when `go/` changes, and `checks.yml` (script tests, npm packaging, the
web viewer, the reliability smoke and a real `scripts/install.sh`) on every
check-in. A change to `install.ps1` or its test also starts the Windows lane.

Both native lanes build and vet the module, build and test the dictation
helper, and run the module's tests without the race detector. The Windows lane
splits the tests into shards and also runs the installer test.

macOS does not run on check-ins. Its lane, `go-macos.yml`, runs nightly and on
manual dispatch of `nightly.yml`. After a change that can behave differently on
macOS, dispatch `nightly.yml` on master (`gh workflow run nightly.yml --ref
master`) to check it before the next night's run; a manual run never releases.
`release.yml` runs both lanes for the commit it releases. Either lane can be
dispatched alone (`gh workflow run go-windows.yml --ref master`), with
`-f isolate=<packages>` to run those packages one process per test.

A failing nightly macOS run opens or reopens its tracking issue and the next
passing run closes it. When macOS passes on a scheduled night and `go.yml`,
`go-windows.yml` and `checks.yml` are green for the newest change on master,
the nightly bumps the minor version, tags it and dispatches the release.

Keep the macOS lane one job: the organisation has a hard cap of five concurrent
macOS runners across all repositories.

## Harness pins

Harness versions are pinned in `go/internal/core/harness_runtime.go`. Update
the corresponding managed-install assets, under
`go/internal/harnessinstall/assets/`, when changing a pin.

Before raising a pin, read the changelog or release notes for every version
between the old pin and the new one, for the harness and for its ACP bridge or
SDK. Look for two things: changes that can break Mjolnir (ACP messages,
session config options and model values, turn lifecycle, permission and plan
modes, MCP handling, login and credential files, environment variables
Mjolnir sets), and upstream fixes that make one of Mjolnir's workarounds for
that harness unnecessary. Search the worker and installer code for comments
that name the harness's bugs or versions, and remove a workaround the new pin
makes obsolete in the same change or file an issue for it. Name what you found
in the commit body.

- Codex, Claude, and DSH bridges: update their managed npm package files in
  `go/internal/harnessinstall/assets/harnesses/`; DSH uses
  `go/internal/harnessinstall/assets/harnesses/dsh/{package.json,package-lock.json}`.
- Kimi Code, Grok, and OpenCode: update the harness's `runtime.json` in
  `go/internal/harnessinstall/assets/{kimi,grok,opencode}/`.
- Claude Code or its bridge: run `python3 tests/e2e/claude_stripped_credentials.py`
  against the new pin on Linux and on a Mac. Sessions hold a login without a
  refresh token and rely on Claude Code never refreshing it and rereading a
  replaced file (#1490); on macOS, also on Claude Code reading that file when
  the Keychain has no item for the session's config directory (#1491). Also
  verify SDK/CLI pairing, review turn-lifecycle diffs against negotiated AIR
  capabilities, run `python3 tests/e2e/claude_live_lifecycle.py` on Linux (it
  drives the isolated live lifecycle cases against a fake API: concurrent
  background completions, an autonomous turn before output, Escape during an
  autonomous turn, a queued prompt, and a worker restart followed by an
  autonomous cycle before the first prompt), and use the `responseTap` in
  `go/internal/worker/acp_drive.go` for decisions at the ordered response
  boundary. Mjolnir must not inject
  `instructionFiles` for Claude (the worker excludes `$HOME/.claude/CLAUDE.md`
  via `claudeMdExcludes`). Claude Code plan mode prompts for every MCP tool
  lacking `annotations.readOnlyHint` before consulting `--allowedTools`, so
  allow-list entries alone do not suppress plan-mode prompts.
- Codex: run `python3 tests/e2e/codex_stripped_credentials.py` against the
  new pin. Sessions hold a login whose `refresh_token` is `""` and rely on
  Codex rereading a replaced `auth.json` within its access-token window and
  never writing a login with an empty refresh token (#1874). The script also
  checks that when a provider refuses the cached access token, a running Codex
  rereads the replaced `auth.json` and retries with the delivered token. This
  is why a failed turn's access-token fingerprint names the delivered token.
  Also check that the pin rejects a missing or `null` `refresh_token` key,
  which is why the copy keeps the key, and that the daemon's renewal lead
  (`codexMinimumRefreshMargin` in `go/internal/core/credentials_refresh_machine.go`)
  still exceeds Codex's access-token refresh window plus one sync tick.
- Antigravity: run `python3 tests/e2e/antigravity_owned_mcp_grants.py`
  against the new pin. Sessions trust Mjolnir's MCP servers through agy's
  undocumented project grant file; the script checks that agy still reads it
  and still matches a grant to the owning server rather than the call title.
  It also checks that a new or loaded session still offers those servers' tools
  under their own names, which agy does for the servers listed in
  `_meta.antigravity.eagerMcpServers`. Also run
  `python3 tests/e2e/antigravity_account_verification.py` on Linux to check
  that `agy -p /usage --output-format json` still puts the Google verification
  URL on the last line of `error`, as `antigravityVerificationURL` expects.
- Muse: update `go/internal/harnessinstall/assets/muse/runtime.json`, which the
  managed installer uses to verify the native binary.
- Copilot CLI: update `CopilotVersion` and
  `go/internal/harnessinstall/assets/copilot/runtime.json` (digests from the
  release's assets).
- dsh-acp: update `DshACPVersion` and the `InstallID` of
  `Pin(HarnessKindDsh)` in `go/internal/core/harness_runtime.go`, then
  regenerate `go/internal/harnessinstall/assets/harnesses/dsh/{package.json,package-lock.json}`
  while preserving its `allowScripts` policy. Run
  `python3 tests/e2e/dsh_native_subagent_patch.py`: Mjolnir's DSH home patch
  disables native sub-agent plugin rows by id, and the script checks those ids
  still exist and still remove the root-agent identity.
- OpenCode: regenerate `go/internal/core/assets/opencode-provider-environment.txt`
  with `scripts/generate-opencode-provider-environment.py` from a checkout of
  the new tag. The test
  `TestOpencodeProviderEnvironmentWasGeneratedFromThePinnedOpencode`
  (`go/internal/core`) fails until you do.

## Coding Style & Naming Conventions

Write idiomatic Go formatted by gofmt (CI fails on `gofmt -l`). A closed set of
variants is a sealed interface marked `//sumtype:decl`, and every switch over
one must be exhaustive (`go/scripts/sumcheck`, run in CI). golangci-lint
(pinned in `mise.toml`, configured in `go/.golangci.yml`) runs its standard
linters and these checks over `go/` and `go/voice-worker`, and CI fails on any
finding, so run `golangci-lint run ./...` from `go/` before pushing. Where a
linter is wrong about a line, mark it `//nolint:<linter> // <why>`. Prefer clear package boundaries that match the existing runtime/UI split. Name Go files with `snake_case`. Keep comments short and useful, especially around async runtime behavior, terminal ownership, or protocol edge cases. Repository-facing text, code comments, and documentation should be written in English.

## Logging

Every process logs through `log/slog` into the handler in `go/internal/logfmt`.
Choose the level by what a reader has to do:

- ERROR: a failure that needs a person. A requested operation failed and
  nothing will retry it, data was lost or not saved, or an invariant broke.
  Every ERROR line should be worth a bug report.
- WARN: something unexpected that was recovered from or will be retried; say
  what happens next. A WARN that repeats for the same object with the same
  error is a retry without a state change: fix the retry, don't lower the level.
- INFO: one line per completed operation or state change, with elapsed time
  and outcome. No "started" line when a "finished" line follows, no line per
  stage, and no repeated report of a state that has not changed.
- DEBUG: stages, per-event detail and polling.

Expected conditions are never WARN or ERROR: cancellation caused by shutdown,
handoff or session close, a wait that completes, data for a removed harness.
Decide from the error value (`errors.Is`, for example with
`core.ErrOperationCancelled`), not from its text.

Messages are constant strings; values go in attributes. Keys are snake_case,
with `session_id`, `profile_id`, `target_id`, `request_id` and `error` as the
standard names. The `target` key is reserved for the log filter name (such as
`mj_jev`); never put an ID, a path or a struct there. sloglint enforces the
message and key rules.

## Interface text

Text a person reads in the terminal, the web viewer, the desktop app and the
docs is translated (plan: `.agents/plans/interface-languages.md`; terms:
`.agents/docs/translation-glossary.md`).

In Go, write interface text as `l10n.T("…")`, `l10n.F("… %s …", value)`,
`l10n.Count(n, "%d file", "%d files", n)`, or an `l10n.Text` field of a table
translated where it is drawn (`label.T()`). When one English word needs two
translations, give it a context: `l10n.Tc("file list", "None")`. Code that
the daemon runs to draw for a client (the web settings page) takes an
`l10n.Localizer` for that client's language instead of the package functions,
which use this process's language.

The web viewer and the desktop app use `t`, `tf`, `tn`, `tc` and `tfc` from
`web/src/l10n` (`@/l10n`), with the same format strings and catalog format:
`t('Settings')`, `tf('Could not load %s', name)`,
`tn(count, '%d file', '%d files', count)`, `tc('theme', 'Dark')`. Pass every
message as a string literal; a table holds `() => t('…')`, not the translated
string. Format dates and numbers with `activeLocale()`. Notes for converting a
screen: `.agents/docs/web-translation.md`.

Translate new text into every catalog in the same commit: run
`go -C go/scripts/l10ncheck run . -update ../..` for Go, or
`npm --prefix web run l10n -- --update` for the web viewer and desktop app
(`web/src/l10n/catalogs`), then fill in the empty entries of the catalogs
following the glossary. CI fails while any entry is empty.
Write a sentence as one format string, never as fragments joined in code,
and measure a label's width instead of assuming the English one. Text for the
agent (prompts, tool descriptions), logs, and anything a person types or a
file stores stay English.

The daemon serves several clients at once, each in its own language, so text
it writes for a person is not worded when it is written. Make it an
`l10n.Message` (`l10n.Msg`, `MsgC`, `CountMsg`) and let the request or the
connection that delivers it word it: refusals (`core.RefusalPreconditionf`),
API failures (`apiError…f`, `ApiFailure…f`) and broadcast notices
(`pushNoticef`). A line stored for later readers (a conversation's system
line, `session_notices`) keeps the message beside its English text
(`core.RecordNoticeOf`), and each reader words it. Clients state their
language with `Accept-Language`. Never match a message's words to decide
anything: read the typed fact. Conventions and the stored forms:
`.agents/plans/interface-languages.md`, "How the daemon's answers are worded".

Both checkers also fail on text nobody marked: a plain string literal passed
to a call that draws text (in Go, the calls in the table in
`go/scripts/l10ncheck/drawing.go`; on the web, JSX text and the `aria-label`,
`title`, `placeholder`, `alt` and `label` attributes). Wrap it in `l10n.T` or
`t`, or, when it is a name, a command, a path or a key that stays as written,
end its line with `//l10n:ignore <why>` (web: `// l10n-ignore: <why>`, or
`{/* l10n-ignore: <why> */}` among JSX children). The Go check also reads
text built far from where it is drawn: what a method or function named
`String`, `Label`, `Describe…` or `Display…` returns, and a literal assigned
to a struct field the table names. A `String` that only logs or stores opts
out once, on the line of its declaration. The pseudo-language
(`l10n.Pseudo`; `TestDashboardInPseudoLanguageGolden` and
`web/src/__tests__/pseudo-language.test.tsx`) draws screens with every message
marked: when their golden changes, read the diff for plain English outside the
brackets that is not data a fixture supplies.

A docs page is translated into `docs/src/content/docs/<locale>/` following
`.agents/docs/docs-translation.md`. An English docs edit does not need its
translations in the same commit; they show as stale until refreshed.

Catalogs merge entry by entry once a clone defines the driver that
`.gitattributes` names; define it before merging:

    git config merge.l10n-catalog.driver "python3 go/scripts/l10ncheck/merge.py %O %A %B"

## Testing Guidelines

Always test new code in a separate named instance using `--instance <test-name>`.
Use that instance for every daemon, TUI, CLI, and end-to-end test invocation of
the new build. Never point a test build at the host's default instance or live
session data: protocol and store changes must not disrupt ongoing session work.
Separate instances are for short-lived testing. Stop a test instance's daemon
(`mj --instance <test-name> daemon stop`) when the test is done. Each running
daemon refreshes quotas on its own, so leftover daemons add load on shared
logins. Run long-running work, such as campaigns, experiments and judges, on
the main instance.
A development build enforces this: a binary that sits beside a
`.mj-development-build` marker directory (`go/scripts/build.sh` writes one into
`go/bin`), or in a `go test` or `go run` build directory, test binaries
included. It refuses to start, replace, stop, or migrate the default instance's
daemon and store. When it refuses, add `--instance` (or, in a unit test, give
the test its own `MJ_DATA_DIR`); do not work around the refusal.
Session shells export `MJ_CONFIG_DIR` and `MJ_DATA_DIR` for the default
instance, which override `--instance`/`MJ_INSTANCE` and can hit the live default
daemon; run instance-scoped lifecycle commands with those overrides cleared
directly on the `mj` invocation (for example `env -u MJ_CONFIG_DIR -u MJ_DATA_DIR -u MJ_SESSION_ID mj --instance <name> ...`)
and verify the target PID exited. Never run long `.backup` or `VACUUM INTO`
against a write-active live store; for probes, copy only the needed tables plus
`schema_migrations` and `user_version`. Manual live SQLite edits are invisible
to a running daemon's committed-state cache; back up first, then restart and
verify the daemon afterward.
Keep automated tests' existing isolated configuration and data directories.

Migrations live in `go/internal/store/database_schema.go`. Classify every new
database migration as compatible or breaking, with a short reason beside it. Advance the migration revision for every change; raise the
minimum compatible read/write revision only for breaking changes, in the same
transaction. Compatibility includes older reads and writes, stored JSON and enum
values, constraints, and preservation of new data by older updates. Additive SQL
alone does not prove compatibility; treat uncertainty as breaking.

Test breaking migrations with isolated `MJ_CONFIG_DIR` and `MJ_DATA_DIR`. A
feature request does not authorize an incompatible upgrade of the live store.
Keep existing isolated tests isolated even for compatible changes. Never rewrite
an already-applied migration; give subsequent schema changes a new revision.
Never reuse a revision number, even one whose change was withdrawn before it
was pushed: a store that recorded it skips the new change. Leave a step that
only records the number.

Keep startup migrations O(1) on large tables (`materialized_transcript_items`,
`api_events`, `native_agent_transcript`): never run a blocking full-table
`UPDATE` or table rebuild over multi-GB blob tables during startup. Use a narrow
sidecar table, an expression index or `VIRTUAL` generated column, or O(1) DDL
plus a cancellable background backfill (as `BackfillToolDetailsBatch` does) with
fallback reads for unbackfilled rows. Keep large `TEXT`/`BLOB` payload columns
last on any new or rebuilt table, and do not append frequently indexed or
filtered columns after a large blob column via `ALTER TABLE ADD COLUMN` (SQLite
places trailing columns at the end of the overflow chain). Do not put evolving
enums in SQLite `CHECK(col IN (...))` constraints; validate them in code instead
so new values never force a table rebuild. When a rebuild with
`PRAGMA foreign_keys = OFF` is unavoidable, check integrity with
`hasForeignKeyViolationForTables` (scoped `PRAGMA foreign_key_check(<table>)`)
instead of unscoped `PRAGMA foreign_key_check`, and if a JSON scan is
unavoidable, parse each row once in code with a streaming zero-allocation
visitor rather than repeating `json_valid`/`json_extract` in SQL. See
`.agents/docs/schema-migrations.md` for details.

The Go module is pure Go (`CGO_ENABLED=0`), so `mj` and `mj-worker` build for
another platform with `GOOS` and `GOARCH`. The Linux session worker is static
and is named by its target triple (`mj-worker-x86_64-unknown-linux-musl`)
beside `mj`, in a release archive and in a checkout install. `mj` itself is not
static on Linux: it loads glibc at run time without cgo. Only the voice helper
(`go/voice-worker`) needs cgo.

Run every `go test` invocation outside the restricted sandbox with elevated permissions. The suite exercises loopback TCP and Unix sockets; sandboxed runs can fail with `EPERM` or hang and do not provide a valid test result.

### Which tests to add

A test must protect behavior that would otherwise break unnoticed. Add a test
only when it is one of the following, in priority order:

1. Golden: real input runs through a user-facing surface (the `mj` CLI, the
   daemon HTTP API, a TUI render, the web viewer, review output), and the whole
   rendered output is compared with a checked-in expected file.
2. End-to-end: the system runs as users or clients run it, with nothing
   mocked: a real `mj` binary and daemon in an isolated `--instance`, a real
   worker, and a real or recorded harness.
3. Integration: two sides that change independently must agree. In this
   project those are the store schema and migrations against data-access code
   and other daemon revisions; the daemon API against the client package, `mj api`,
   the TUI, the web viewer; the relay protocol and
   journal across worker and daemon versions; checkpoint, handoff and other
   persisted formats against their readers; ACP and the pinned harness
   bridges; harness transcripts that we import; the MCP servers we expose;
   git, OpenSSH, Docker or Podman, tmux and login shells; config and
   credential files; and third-party services. Calling several of our own
   modules together is not integration.
4. Tricky condition: ordering or determinism; atomicity or partial failure;
   cancellation or timeout timing; retries and idempotence; staleness;
   concurrency; resource limits and backpressure (drive pipes with more than
   64KB); termination; "unknown" versus "empty"; clocks; Unicode, encodings
   and paths; security boundaries; and the mjolnir rules in this file, such
   as handoff admission, work surviving a daemon restart, migration
   compatibility, command-ID retries, session lifecycle transitions, refusal
   of the default instance, process-group teardown and checkpoint fidelity.
   Check that no existing test already covers the condition on the same code
   path.

Do not add unit tests or feature examples (our own code on a small hand-built
input, checking one computed result). Do not test a default value, an input
check, an ordinary happy path, or a list or count restated from the code.
Extend an existing golden case instead of adding a family of examples.

A test that pins a defect found in use after merge (by a person, a live session,
or CI on `master`) is hard-won. Mark it with a comment directly above the test
attribute or call:
`// Hard-won: <#issue or short commit SHA>: <the defect in one clause>` (use
`#` in Python). Do not mark pre-merge review findings, tests written with a new
feature, or control tests that only show a fix does not over-apply.

Put a test near the code under test (a `_test.go` file in the same package),
and follow the existing descriptive naming
style, e.g. `TestAutocompleteUpdatesMatchesForPrefix`. For state-machine changes, test the
event transition or input handling directly rather than relying only on manual
TUI checks.

Local validation catches failures sooner than CI; it does not need to repeat
CI. Pick the cheapest check that would catch the failures your change can
plausibly cause. For docs or comment changes, review the diff; no test run is
needed. For agent-configuration changes, run applicable format or configuration
checks. For a compile fix or rename, `go/scripts/go-dev build ./...` is enough.
For a behavior change, run the tests that exercise it
(`go/scripts/go-dev test ./internal/<pkg> -run <filter> -count=1`), then
`go/scripts/go-dev vet ./internal/<pkg>` and `gofmt -l` on the changed files.
Test code must compile for macOS and Windows too: `GOOS=darwin go vet ./...`
and `GOOS=windows go vet ./...` in `go/` (CI runs both). Do not run the whole
module under `-race` locally; it takes over half an hour, and every leg of
`go.yml` runs under it after the push.
Reserve broad runs for changes to shared APIs, schemas, relay protocols, or
persisted formats, and run the suites at that boundary, including affected
consumers. Release work must still pass all validations in `RELEASING.md`.

When work takes several rounds, such as review fixes or follow-up changes, run
only the tests for what changed in each round: the affected modules or test
names, with `go/scripts/go-dev test ./internal/<pkg> -run <filter> -count=1`.
Verify each filter actually ran tests (Go prints `[no tests to run]` and still
succeeds on zero matches), and
treat flaky tests as real defects to investigate rather than load noise. A test
that passes on CI can still depend on the shell it runs from: a session's shell
exports `BASH_ENV`, `MJ_NO_SPLASH`, `MJ_SESSION_*` and provider API keys, and a
host's Git may not speak English, so pin what the test reads (and `LC_ALL=C`
for a command whose output the code matches). Use `TZ=UTC` for the chat golden tests, and run all
`Golden` tests for dashboard layout changes. Regenerate a golden with
`TZ=UTC MJ_UPDATE_GOLDEN=1` in front of the focused test run. Regenerate
`*-macos.txt` platform goldens (`AssertPlatformGolden`) on a Mac instead of
hand-editing them; text replacement misses layout shifts such as `Ctrl-V` vs
`Cmd-V` (`#1383`), and the chat macOS goldens should match their Linux
counterparts after `s/Ctrl-V/Cmd-V/g`. When a change alters a shared projection or wire type, also run each
changed package's tests whole, and (from
`tests/e2e/web`) the web unit (`node --test *.unit.test.mjs`) plus
deterministic browser (`npx playwright test --project deterministic`) suites. When a test fails, fix
it and rerun only the failing tests; do not rerun a whole suite to confirm one
fix. Broaden or repeat testing only when new changes, failures, or unresolved
concerns justify it. Agents that delegate work to other agents should ask for
this pattern explicitly instead of asking for full validation in every round.

## GitHub Authentication

Do not run `gh auth login` or ask the user to reauthenticate because a sandboxed authentication check failed. Run normal GitHub push and PR operations with escalated sandbox permissions; treat authentication as blocked only when the actual escalated operation returns an explicit authentication error.
