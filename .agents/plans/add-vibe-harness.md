# Add Mistral Vibe as a minimal managed harness

This ExecPlan follows `.agents/PLANS.md`. Keep Progress, Surprises & Discoveries, Decision Log and Outcomes & Retrospective current while the work proceeds.

## Purpose / Big Picture

After this change a person can evaluate Mistral 5 models in Mjolnir. They add a profile with `kind = "vibe"` and a Mistral API key, start a session, pick a model such as `mistral-5-0-flash` and a thinking level, and give it real coding work. Mistral Vibe is Mistral's terminal coding agent; its `vibe-acp` program speaks the Agent Client Protocol (ACP, JSON-RPC over the agent's standard input and output), which is how Mjolnir drives every agent ("harness").

To see it working: add this to `config.toml`, start a session on the profile, and prompt it.

    [profiles.vibe]
    kind = "vibe"
    home = "/home/me/.vibe"

    [profiles.vibe.environment]
    MISTRAL_API_KEY = { from_secret = "MISTRAL_API_KEY" }

The feature set is what an evaluation needs and nothing else:

- a pinned `vibe-acp`, installed by Mjolnir on bare targets and baked into session images, so every run uses the same agent version;
- model and thinking-level choice from Vibe's live list, in the wizard, the web viewer and `mj`;
- the same task conditions as other harnesses: the repository's `AGENTS.md`, Mjolnir's session instructions and the person's skills;
- unattended runs on targets without approvals, and Mjolnir's normal approvals elsewhere;
- streaming, cancellation, and suspend and resume with the conversation intact;
- per-turn token usage;
- repeatable behaviour: Vibe's server-side experiments and telemetry are off, because an experiment can change the system prompt from one session to the next.

Left out on purpose: Mjolnir delegation tools (sub-agents), sign-in with a Mistral account, Plan mode (Vibe's ACP server has none), quota display, import of native Vibe sessions, and use of Vibe for Mjolnir's own utility work. Documentation marks the harness experimental and names these limits.

## Progress

- [x] (2026-12-22) Probe vibe-acp 3.2.7 over ACP in an isolated home, first with a fake key, then with a real key on `mistral-5-0-nano`.
- [x] (2026-12-22) Core identity, login, enforcement, pin, usage scope.
- [x] (2026-12-22) Managed install and session image.
- [x] (2026-12-22) Staging, workspace trust, checkpoint, remaining per-harness arms.
- [x] (2026-12-22) Docs, catalogs, goldens, and focused tests.
- [ ] Live check in an isolated instance.
- [ ] Review and push.

## Surprises & Discoveries

- Observation: `session/new` returns standard `mode`, `model` and `thinking` (category `thought_level`) select options. With a real key the models are `mistral-large-4-0`, `mistral-5-0-flash`, `mistral-5-0-nano` and hosted GLM and DeepSeek models. Mistral 5 offers thinking `low`, `high` and `max`; Large 4 offers `low`, `medium` and `high`. Changing the model replaces the thinking list. With an invalid key only `mistral-large-4-0` is listed.

- Observation: a workspace is untrusted until its path or an ancestor is in the `trusted` list of `VIBE_HOME/trusted_folders.toml`, and Vibe does not read an untrusted repository's `AGENTS.md`. There is no launch flag. With the path listed, `session/new` reports `_meta.workspace_trust.status = "trusted"` and the model quoted both the repository's `AGENTS.md` and `VIBE_HOME/AGENTS.md`.

- Observation: modes are `ask`, `accept-edits` (the default), `smart-approve` and `auto-approve`. `accept-edits` approves file edits without asking. `session/load` restores the saved mode.

- Observation: permission requests carry only the tool call's ID; the title, command and kind came earlier in the `tool_call` update. Options have the kinds `allow_once`, `allow_always` and `reject_once`. `allow_always_permanent` would write to the staged home only.

- Observation: the usage on the prompt response is for that turn: 21,443 tokens for a two-request turn, then 10,828 for the next one, after a restart. `inputTokens` includes `cachedReadTokens`. No cost is reported for Mistral 5 Nano.

- Observation: a session lives in `VIBE_HOME/logs/session/unified/<session ID>/` (`meta.json`, `CURRENT`, `journal/`, `generations/`, `chunks/`). `generations/.staging-*` directories are writes in progress, and `logs/session/active/` holds locks with process IDs.

- Observation: Vibe reads any setting from a `VIBE_`-prefixed variable. `VIBE_DISABLE_EXTERNAL_MONITORING=1` outranks every configuration layer and turns off experiments, telemetry and OpenTelemetry.

- Observation: the GitHub release archive `vibe-acp-<os>-<arch>-3.2.7.tar.gz` is a directory, not one file: `./vibe-acp` beside `./_internal/` (923 entries, 160 MB compressed, 473 MB unpacked on Linux). It is linked against glibc 2.17 or later, and carries its own Python, so no Python or Node.js is needed. macOS uses the same layout; Windows has only `.zip`.

## Decision Log

- Decision: identity `vibe`, display name "Mistral Vibe", home variable `VIBE_HOME`, conventional home `~/.vibe`, instruction file `AGENTS.md`, launch `vibe-acp` with no arguments, native sessions under `logs/session/unified`.
  Rationale: Vibe's own names.
  Date/Author: 2026-12-22 / agent.

- Decision: authenticate with `MISTRAL_API_KEY` only (`APIKeyVariable`, as DSH and MiniMax Code do), and pin `VIBE_AUTH_MECHANISM=api_key` on every launch.
  Rationale: the key reaches both Mistral 5 models. A Mistral account sign-in uses refresh tokens, and only the daemon may refresh a login, so supporting it means teaching the daemon Mistral's refresh protocol. That is a separate piece of work.
  Date/Author: 2026-12-22 / agent.

- Decision: `auto-approve` mode on unconstrained targets and `ask` mode under configured approvals. The policy owns the `mode` selector, so `smart-approve` and `accept-edits` cannot be chosen from outside.
  Rationale: `ask` sends each request to Mjolnir, which already has a reviewer; the other two modes approve things without Mjolnir seeing them.
  Date/Author: 2026-12-22 / agent.

- Decision: the worker writes `trusted_folders.toml` in the staged home at every launch, listing the session's workspace directories. Always, under both policies.
  Rationale: other harnesses read the repository's `AGENTS.md`, and native Muse Code is started with `--trust-workspace`. Without it Vibe silently works with less context, which would make a model comparison unfair. The worker knows the real paths on every operating system and after a move.
  Date/Author: 2026-12-22 / agent.

- Decision: set `VIBE_DISABLE_EXTERNAL_MONITORING=1` on every launch and make it launch-owned, so a profile cannot override it.
  Rationale: see Purpose; repeatable runs.
  Date/Author: 2026-12-22 / agent.

- Decision: `SupportsDelegationTools` is false. Vibe's own built-in tools are left alone.
  Rationale: the user does not need sub-agents, and an evaluation should see Vibe as Mistral ships it.
  Date/Author: 2026-12-22 / agent.

- Decision: a managed bare target always runs the pinned install. Unlike Copilot CLI, Kimi, Grok and OpenCode, an installed `vibe-acp` is not used.
  Rationale: an installed Vibe updates itself, so two evaluation runs could use different agent versions without anyone noticing.
  Date/Author: 2026-12-22 / agent.

- Decision: the guardian reviewer runs from an empty private `VIBE_HOME`, not from the session's home. This replaces the first version of this plan, which shared the home as DSH and MiniMax Code do.
  Rationale: the agent can write to its own home, so it could change the instructions and settings of the reviewer that judges it. Vibe takes its key from the environment, so the reviewer needs no file from the session.
  Date/Author: 2026-12-22 / agent, after code review.

- Decision: signing in with a Mistral account is tracked in issue #2211.
  Rationale: the daemon would have to refresh and deliver Mistral's ID and access tokens together.
  Date/Author: 2026-12-22 / agent.

## Outcomes & Retrospective

To be written.

## Context and Orientation

Everything is in the Go module under `go/`. `go/internal/core/config_harness.go` defines `HarnessKind`, the closed list of harnesses, and most per-harness facts; most switches over it panic on an unknown kind, so a missed one crashes at run time. The newest harness, GitHub Copilot CLI, was added in commit `82febd4aea` ("Add GitHub Copilot CLI as an experimental harness"), followed by fixes `16727073b9`, `a4b05f62d9`, `08917b92cc`, `932e6887fb`, `261a580586`. It is the template: `git show 82febd4aea` lists nearly every place that needs an arm. For API-key login the template is MiniMax Code (`HarnessKindMcode`) and DSH (`HarnessKindDsh`) instead. After those, search for every remaining `HarnessKindCopilot` and `HarnessKindMcode` in `go/`, `web/`, `docs/`, `scripts/`, `tests/` and `containers/`.

"Staging" is the copy of a profile's files that Mjolnir makes for each session (`go/internal/workerstaging/worker_binary_harness.go`). "Checkpoint" is what Suspend saves and Resume restores (`go/internal/checkpoint/`). The "worker" is the process beside the agent that launches it and speaks ACP to it (`go/internal/worker/`).

## Plan of Work

In core, add `HarnessKindVibe = "vibe"` at the end of `HarnessKindAll` with the facts from the Decision Log; the credential file name is only a marker, so use `.env`. `APIKeyVariable` returns `MISTRAL_API_KEY`. `LaunchOwnedEnvironment` names `VIBE_AUTH_MECHANISM`, `VIBE_DISABLE_EXTERNAL_MONITORING` and `VIBE_BYPASS_TOOL_PERMISSIONS`. Under configured approvals the launch sets `VIBE_BYPASS_TOOL_PERMISSIONS=false`, so a trusted repository's `.vibe/config.toml` cannot turn approvals off; check with the real program that this holds in `ask` mode, and record the evidence here. Usage scope is the turn. Quota provider is Mistral and quota is not reported. `SupportsDelegationTools`, `SupportsInternalUse` and native import are false or unsupported. Session instructions are delivered by staging.

In `go/internal/harnessinstall`, add `assets/vibe/runtime.json` with version 3.2.7 and the digests below, and an installer that downloads the archive with the existing verified download, extracts the whole tree with the existing safe tar and zip helpers, and removes the archive. Reuse the directory extraction that Node.js uses rather than writing a third one. The entrypoint is `vibe-acp` (`vibe-acp.exe` on Windows). Add the image programs, and the session image stage, following Copilot. Leave Vibe out of the detection of already installed programs (`targetNativeHarnessIsAvailable`), so the pinned install is always the one that runs.

    vibe-acp-linux-x86_64-3.2.7.tar.gz    514422c17fd7422e9fd1dc18d174dff5ddd7a01f1b798e786afb1f84aec0ab5a
    vibe-acp-linux-aarch64-3.2.7.tar.gz   102841b9a1849007af6ab5ea94e40ecd75d3cbcf9e3b50806e8c8aa5f195da43
    vibe-acp-darwin-x86_64-3.2.7.tar.gz   80ebf74dbb0a286e8711c149017ef4a3dd91d72edf7eaf601ca5548ae5c538dd
    vibe-acp-darwin-aarch64-3.2.7.tar.gz  b51e6448d7d1e4c836e79351ccb2cd7a77fc024f0af3a667d31fad2422028a6f
    vibe-acp-windows-x86_64-3.2.7.zip     fbb5020ae0ea96ff409fbd1997efc4263e125c608215525e27ae5a44a6ea9440
    vibe-acp-windows-aarch64-3.2.7.zip    72c7146f1ce035550fce391d9dbfe7c843b8ef88f51ce8008e197c8dc8bd332a

The download base is `https://github.com/mistralai/mistral-vibe/releases/download/v3.2.7/`.

In staging, copy `config.toml` from the profile home, plus `AGENTS.md` and `skills` through the existing shared handling. Never copy `.env`, `auth_mechanism.json`, `oidc_tokens.json` or any other login file. In the worker, write `trusted_folders.toml` in the session's home before each start of the bridge, with the working directory and any additional directories after resolving symbolic links, because Vibe compares resolved paths.

In checkpoint, capture `logs/session/unified/<session ID>/` without `generations/.staging-*` and lock files, and require `journal/` or `generations/` content before calling it a conversation. Check with the real program that a restored session loads, including under a different working directory.

The guardian reviewer (a second, short agent process that judges approval requests) gets an empty private home. Nothing is copied from the session's home, in particular not `.env`, which the agent could write. Confirm that a reviewed request works, and that a reviewer that cannot start falls back to asking the person.

Finish with `docs/src/content/docs/profiles.md` and the other pages Copilot's commit touched, the message catalogs, and goldens.

## Validation and Acceptance

From `go/`, run the focused tests of each changed package with `scripts/go-dev test ./internal/<pkg> -run <filter> -count=1`, then `gofmt -l`, `golangci-lint run ./...`, `scripts/go-dev vet ./...`, the cross-OS `GOOS=darwin` and `GOOS=windows` vets, and the `sumcheck` and `l10ncheck` tools. Add tests only of the kinds AGENTS.md allows: extend the existing tables and goldens that list harnesses, and cover archive extraction, checkpoint selection of in-progress files, and trust-file paths.

Then build with `go/scripts/build.sh` and use an isolated instance (`--instance vibe-live`, with `MJ_CONFIG_DIR`, `MJ_DATA_DIR` and `MJ_SESSION_ID` cleared). Acceptance is: the pinned program installs; a session on `mistral-5-0-nano` answers with a codeword from the repository's `AGENTS.md` and runs a shell command; model and thinking level can be changed; on a target without approvals nothing asks; with approvals a shell command and a file edit both ask; cancelling a turn works; Suspend then Resume keeps the conversation; and per-turn usage is recorded. Stop the instance's daemon afterwards.

## Idempotence and Recovery

Installs go to a versioned directory and are verified before use, so they can be repeated. The change adds a harness kind and alters no stored data. If the store turns out to restrict harness kinds in SQL, add a new migration as `AGENTS.md` describes.

## Interfaces and Dependencies

No new Go dependency. The external interface is `vibe-acp` 3.2.7 over ACP version 1 and the variables `VIBE_HOME`, `MISTRAL_API_KEY`, `VIBE_AUTH_MECHANISM`, `VIBE_DISABLE_EXTERNAL_MONITORING` and `VIBE_BYPASS_TOOL_PERMISSIONS`.
