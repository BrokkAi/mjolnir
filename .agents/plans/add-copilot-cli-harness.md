# Add GitHub Copilot CLI as a managed ACP harness

This ExecPlan follows `.agents/PLANS.md`. Keep Progress, Surprises & Discoveries, Decision Log and Outcomes & Retrospective current while the work proceeds.

It ports the design Miguel Gasca (mgasca) wrote and tested for the Rust build in issue #1511 (fork branch `claude/copilot-cli-mj-integration-1a8c02`, commit `ffd85f3`) to the Go build, re-checked against Copilot CLI 1.0.128.

## Purpose / Big Picture

After this change a person can add a profile with `kind = "copilot"`, sign in with their GitHub account (or name a `COPILOT_GITHUB_TOKEN`), and run Mjolnir sessions on GitHub Copilot CLI, GitHub's terminal coding agent. Copilot CLI speaks the Agent Client Protocol (ACP, JSON-RPC over the agent's standard input and output) itself when started as `copilot --acp`. On a bare target or container the worker installs the exact pinned Copilot CLI release, verified by SHA-256, into Mjolnir's managed harness cache; no Node.js is needed. Sessions stream in the TUI and web viewer, the Plan toggle works, commands ask for approval on raw targets and run freely when the target is unconstrained, Mjolnir's sub-agent tools are available, and the session survives suspend and resume.

To see it working: add `[profiles.copilot] kind = "copilot" home = "<dir>"` and either run `mj login --profile copilot` or put `COPILOT_GITHUB_TOKEN = { from_secret = "COPILOT_GITHUB_TOKEN" }` under `[profiles.copilot.environment]`, start a session on `localhost`, and prompt it.

## Progress

- [x] (2026-12-17 08:20Z) Probe Copilot CLI 1.0.128 over ACP in an isolated `COPILOT_HOME` with the session's GitHub OAuth token: initialize, session/new, config options, modes, a `-p` turn.
- [x] (2026-12-17 08:32Z) Check whether 1.0.128 still refuses stdio MCP servers over ACP: it starts them.
- [x] (2026-12-17) core: identity, home, login, token scheme, enforcement, plan surface, usage scope, pin, credential parsing.
- [x] (2026-12-17) harnessinstall: `assets/copilot/runtime.json` (digests checked against GitHub's release asset digests), `installCopilot`, ambient detection.
- [x] (2026-12-17) checkpoint, accounts, workerstaging, worker, mjimport, history, cli, client, tui, setup, telemetry: per-harness arms.
- [x] (2026-12-17) Docs, catalogs, goldens, tests that enumerate harnesses.
- [x] (2026-12-17) Focused tests (Plan exit on Copilot's URL modes, Autopilot and `allow_all` refusal, checkpoint capture without locks), lint, sumcheck, cross-OS vet.
- [x] (2026-12-17 09:20Z) Live check in an isolated instance (`--instance copilot-live`) on a local bare target with a `COPILOT_GITHUB_TOKEN` secret: managed install, a turn whose shell request the guardian reviewed with a Copilot reviewer, staged instructions read, `mj-agents` tools listed, Autopilot and `allow_all` on/auto refused, Plan entered and left, suspend and resume with the conversation intact, per-turn usage recorded.

## Surprises & Discoveries

- Observation: Copilot CLI 1.0.128 starts a stdio MCP server it receives in `session/new`, although its `initialize` advertises only `http` and `sse` MCP. mgasca's 1.0.105 probe saw them refused and wrote Mjolnir's servers into `COPILOT_HOME/mcp-config.json` instead.
  Evidence: a probe passing `{"name":"probe-stdio","command":"/bin/sh","args":["-c","date > …/mcp-started; sleep 5"]}` created the marker file, and Copilot's log recorded `MCP server connection failed {"server_name":"probe-stdio", … exited before completing the MCP initialize handshake}`.
  Consequence: Copilot takes Mjolnir's servers over ACP like Codex, DSH and OpenCode; no staged MCP file is written.

- Observation: modes and the `mode` config option use the ACP documentation's URLs as ids (`https://agentclientprotocol.com/protocol/session-modes#agent`, `#plan`, `#autopilot`). The `allow_all` option (category `permissions`) offers `off`, `auto` ("LLM review … Not a security boundary.") and `on`. No `model` option is offered on the test account (`models: null`).

- Observation: Copilot resolves credentials in this order: `COPILOT_GITHUB_TOKEN`, `GH_TOKEN`, `GITHUB_TOKEN`, a stored login (the OS credential store, or plaintext `COPILOT_HOME/config.json` when none exists or `storeTokenPlaintext` is set), then `gh auth token`. Classic `ghp_` tokens are refused; `gho_` (gh's OAuth), `ghu_` and fine-grained `github_pat_` with "Copilot Requests" are accepted.

- Observation: `config.json` starts with two `//` comment lines before its JSON object and exists, with only `firstLaunchAt`, from the first launch. A stored login adds `authTokens` keyed `https://github.com:<login>` (mgasca, 1.0.105).

- Observation: Copilot's Autopilot mode "enables allow-all and runs until task completion without user interaction". Selecting it would bypass `allow_all=off`.
  Evidence: the mode's description in `session/new` and `config_option_update` from 1.0.128.
  Consequence: under configured approvals the policy also owns the Mode selector (see the Decision Log).

- Observation: the first live turn crashed the worker. The guardian reviewer runs a second process of the session's harness from a private home, and `reviewerProfileStage` had no Copilot arm (its `default` panics, which the exhaustiveness checks accept).
  Evidence: `panic: unreachable: OpenCode, DSH and MiniMax Code stage no reviewer home` in the worker crash report.
  Consequence: the reviewer home now takes `config.json` and `settings.json` without `hooks`, `allowedUrls`, `extraKnownMarketplaces`, `enabledPlugins` and `sessionManagementTools`; `TestGuardianProfilesKeepLoginMaterialWithoutSessionHooksAndMCP` has a Copilot row.

- Observation: Copilot's `initialize` offers no `additionalDirectories`, so the worker withholds the session's project memory and tool caches and says so at every start, as it does for Grok Build. `mj models` reports no models for the profile, so Copilot cannot be a sub-agent model for Mjolnir delegation.

- Observation: Copilot advertises `/allow-all`, `/permissions` and `/autopilot` as ACP commands, and accepts the unadvertised `/yolo`. A prompt starting with any of them (after leading white space, in any case) turns on approval of every tool without a `config_option_update` until the next prompt, and `permissions.disableBypassPermissionsMode` in `settings.json` blocks `set_config_option` but not these commands; a later shell command then ran with no permission request.
  Evidence: ACP probes against 1.0.128 with the session's token (2026-12-17).

- Observation: `session/load` with a different cwd works and Copilot rewrites `workspace.yaml`'s `cwd` and `git_root` itself, so restore needs no relocation for Copilot. Copilot accepts comments and trailing commas in `settings.json`. A plaintext login writes `authTokens`, `loggedInUsers` and `lastLoggedInUser` to `config.json`, with no timestamp.

- Observation: the Linux release binary is glibc-linked (`/lib64/ld-linux-x86-64.so.2`); every archive holds one file, `copilot` (tar.gz) or `copilot.exe` (Windows zip), about 150 MB compressed.

## Decision Log

- Decision: identity `copilot`, display name "Copilot CLI", home variable `COPILOT_HOME`, conventional home `~/.copilot`, credential file `config.json`, instruction file `copilot-instructions.md`, native sessions under `session-state`, launch `copilot --acp`.
  Rationale: Copilot's own names (mgasca's design, unchanged in 1.0.128).
  Date/Author: 2026-12-17 / agent.

- Decision: authentication is the person's Copilot login stored in the profile home's `config.json` (`authTokens`), or a `COPILOT_GITHUB_TOKEN` named in the profile environment, which selects `AuthSchemeApiKey`. The variable is also inherited from the environment Mjolnir started with. `GH_TOKEN` and `GITHUB_TOKEN` never reach Copilot: the worker already strips them from every harness.
  Rationale: mgasca's design. Inside a session `gh` serves the session's own GitHub token, which on a container may be an installation token Copilot cannot use, so Copilot's `gh auth token` fallback is not a supported credential.
  Date/Author: 2026-12-17 / agent.

- Decision: Copilot keeps its login in the home on every host, including macOS. mgasca's Rust port marked macOS Keychain logins (service `copilot-cli`) as outside the home, but the Go build's `HarnessLoginStoreMacKeychain` reads Claude Code's Keychain item and cannot serve Copilot. On macOS a person signs in with `storeTokenPlaintext` set, or names `COPILOT_GITHUB_TOKEN`; the docs say so.
  Rationale: a Keychain reader for Copilot is new, untestable here, and the harness is experimental.
  Date/Author: 2026-12-17 / agent.

- Decision: execution policy uses Copilot's `allow_all` option on every session open: `off` under configured approvals (every tool, path and URL asks through Mjolnir) and `on` when unconstrained. `auto` is never used: Copilot itself says it is not a security boundary. `COPILOT_ALLOW_ALL` and `COPILOT_AUTO_UPDATE` are launch-owned; every launch sets `COPILOT_AUTO_UPDATE=false` so the pinned binary is not replaced.
  Rationale: `session/load` keeps the option, so a resumed or moved session must be told its policy again (the DSH pattern).
  Date/Author: 2026-12-17 / agent.

- Decision: under configured approvals the policy owns Copilot's Mode selector as well as `allow_all`: the worker selects the Agent mode on every open and refuses any outside change to a mode other than Agent or Plan, so Autopilot cannot be chosen. Plan entry and exit use Copilot's own ids through `HarnessKind.PlanModeID`, which every place that used the literal `plan` now asks.
  Rationale: Autopilot turns allow-all on by itself; owning only `allow_all` would leave a one-step bypass.
  Date/Author: 2026-12-17 / agent.

- Decision: Copilot's standing instructions are delivered by staging (`DeliveredByStaging`): the worker writes `copilot-instructions.md` into the session home, which Copilot reads from `COPILOT_HOME`. Copilot's `initialize` offers no `systemPrompt` capability.
  Date/Author: 2026-12-17 / agent.

- Decision: under configured approvals the worker refuses a prompt (and a steering prompt) that starts with a Copilot command outside an allowlist of harmless ones (`core.PolicyRefusedCommand`), at the one place prompts are sent. An allowlist, because Copilot accepts unadvertised aliases.
  Rationale: the commands change approval without any message the worker could refuse or reassert against; the Copilot setting that blocks bypass does not cover them.
  Date/Author: 2026-12-17 / agent (code review).

- Observation (1.0.128): Copilot trims white space and a byte order mark before reading a slash command, so `\ufeff/allow-all` turns allow-all on; it does not join separate text blocks into a command, and `!cmd` asks for permission like a tool call. The command guard trims white space and every Unicode format character.
- Decision: the token comes only from the profile's `environment`: no inheritance from the daemon's environment, and `COPILOT_ALLOW_ALL` (always) and `COPILOT_GITHUB_TOKEN` (unless the profile names it) are excluded harness variables, so a target's login shell cannot supply them. Like the other native harnesses, an ambient `copilot` (PATH or `~/.local/bin`) is used when present and the managed pinned install otherwise; the user asked for this after a review briefly made Copilot managed-only. The command guard is an allowlist, so an ambient newer version's new commands are refused by default. `mj login` sets `storeTokenPlaintext` in the profile's `settings.json` (preserving comments) and removes token variables from `copilot login`'s environment. It skips the ACP sign-in for Copilot: Copilot's one ACP method runs the same `copilot login` with the environment it was given, which would skip both steps, so `mj login` runs `copilot login` itself with the CLI a session would run, falling back to PATH as the other harnesses' logins do (`--cli` uses PATH).
  Rationale: one owner per fact: the profile decides the credential, and the pin decides the version whose commands and options the policy was checked against.
  Date/Author: 2026-12-17 / agent (code review).

- Decision: a login refreshed with `mj login` reaches new sessions only. Copilot rewrites its session `config.json` and records no login time, so `Reconcile` cannot tell which copy is newer; a profile-owned "always push" login needs a change to the credential custody machines and their receipts, left for follow-up. The container base image bakes Copilot like every other harness (`HarnessKindAll`); the earlier "no image layer" note was wrong.
  Date/Author: 2026-12-17 / agent (code review).

- Decision: Mjolnir's MCP servers go over ACP; `MCPConfigFile` stays empty for Copilot. Delegation tools are offered; the push review gate and the guardian reviewer are not (no gate integration has been tested). Copilot has native sub-agents.
  Date/Author: 2026-12-17 / agent.

- Decision: token usage on the prompt response is per turn (`UsageScopeTurn`); quota is not reported; native import, SessionWiki indexing and the utility LLM do not support Copilot yet.
  Date/Author: 2026-12-17 / agent.

- Decision: the harness is documented as experimental.
  Rationale: Copilot's ACP mode is a public preview, and only Linux bare targets are exercised live.
  Date/Author: 2026-12-17 / agent.

## Outcomes & Retrospective

Copilot CLI 1.0.128 runs as an experimental Mjolnir harness. On a Linux bare target it installs from the pinned GitHub archive, signs in with a token or a plaintext login, asks through Mjolnir for every tool under configured approvals (the guardian reviewing with a Copilot reviewer), cannot be switched into Autopilot or allow-all from outside, enters and leaves Plan with its own mode ids, and survives suspend and resume. Not exercised: containers, SSH hosts, macOS, Windows, `copilot login` through `mj login`, Mjolnir delegation to other profiles, and the push review gate (not offered). The live check found the reviewer-home crash, which no unit fixture had reached; the per-harness test tables now include Copilot where they decide behavior.

## Context and Orientation

`go/internal/core/config_harness.go` defines `HarnessKind` (a string type; `go/scripts/sumcheck` and golangci-lint's `exhaustive` check that every switch over it names every kind, and every per-harness method ends in a panic for an unknown kind) and `HarnessKindAll`. Each per-harness fact is a method there: `HomeEnv`, `DefaultHomeLeaf`, `CredentialFileName`, `GhApproval`, `APIKeyVariable`, `LaunchOwnedEnvironment`, `CatalogInputPaths`, `CLIBinaryName`, `AgentInstructionsFile`, `HarnessOwnedSkillPaths`, `DisplayName`, `InstallAdvice`, `ExecutionEnforcement`, `MCPConfigFile`, `SupportsDelegationTools`, `SupportsReviewGate`, `NativeSessionDirs`, `BridgeArgs`. `HarnessProfile` there decides authentication (`AuthSchemeWithResolver`), readiness (`ready`) and inherited variables (`InheritProviderKey`).

`go/internal/core/harness_runtime.go` holds version pins and `Pin`. `go/internal/core/acp_surface.go` maps the Plan toggle onto each harness's controls. `go/internal/core/credentials.go` reads credential files. `go/internal/core/usage.go` decides usage scope. `go/internal/harnessinstall/harness_install.go` installs pinned runtimes into the managed cache (`installKimi`, `installGrok`, `extractArchiveFile`), with manifests in `runtime_manifests.go` and `assets/<kind>/runtime.json`. `go/internal/workerstaging/worker_binary_harness.go` lists the profile files staged into a session home. `go/internal/checkpoint/checkpoint_native_scan.go` selects native session files. The store dropped its harness-kind CHECK constraints at revision 126, so a new kind needs no migration.

## Plan of Work

Add `HarnessKindCopilot` and give it an arm in every per-harness method, following the decisions above. Add `HarnessKind.OptionalTokenVariable` (Copilot: `COPILOT_GITHUB_TOKEN`) and use it in `AuthSchemeWithResolver`, `AuthenticationMarkerWithResolver`, `InheritProviderKey` and `ready`. Teach credential parsing to drop Copilot's `//` lines, and add `CopilotConfigHasLogin`. Map Plan onto the URL mode ids in `acp_surface.go`.

Pin 1.0.128 with `assets/copilot/runtime.json` (filename and SHA-256 per platform, from the release's own digests), and install it like Grok: download the archive with the progress-bounded large download, extract the one binary to `bin/copilot`, delete the archive.

Then walk the remaining per-harness switches the compiler cannot find (found by searching for `HarnessKindMcode`), and update docs, catalogs, goldens and the tests that enumerate harnesses.

## Concrete Steps

From `go/`: `scripts/go-dev build ./...`; `scripts/go-dev test ./internal/<pkg> -run <filter> -count=1` for each touched package; `golangci-lint run ./...`; `go run ./scripts/sumcheck ./...`; `GOOS=darwin go vet ./...` and `GOOS=windows go vet ./...`; `gofmt -l`. Catalogs: `go -C go/scripts/l10ncheck run . -update ../..`.

Live: build with `go/scripts/build.sh`, then in an isolated instance (`env -u MJ_CONFIG_DIR -u MJ_DATA_DIR -u MJ_SESSION_ID go/bin/mj --instance copilot-live …`) configure a Copilot profile whose environment takes `COPILOT_GITHUB_TOKEN` from a secret, start a session on `localhost`, prompt, check a permission request, suspend, resume, destroy, and stop the daemon.

## Validation and Acceptance

A Copilot `config.json` with comment lines and `authTokens` reads as signed in, and one without as signed out; a profile setting `COPILOT_ALLOW_ALL` or `COPILOT_AUTO_UPDATE` fails to load; a checkpoint keeps `session-state/<id>/events.jsonl` and `workspace.yaml` and drops lock and `inuse.*` files; the Plan toggle maps onto Copilot's URL mode ids. Live, a managed local bare session installs the verified binary, streams a reply, asks for permission before a command under configured approvals, offers Mjolnir's sub-agent tools, and resumes after suspend with its history.

## Idempotence and Recovery

Installs publish atomically into the managed cache and are safe to repeat. No migration. Test instances are stopped after use.

## Interfaces and Dependencies

    // core
    const HarnessKindCopilot HarnessKind = "copilot"
    func (k HarnessKind) OptionalTokenVariable() (string, bool)
    func CopilotConfigHasLogin(bytes []byte) bool
    const CopilotVersion = "1.0.128"
