# Add user-configured MCP servers to every Mjolnir session

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. It is maintained in accordance with `.agents/PLANS.md`.

## Purpose / Big Picture

Today Mjolnir can offer its own MCP servers (`mj-agents`, `mj-memory`, `mj-review`, `mj-claude`) to a session, but a person who wants a third-party MCP server — Context7, a company code index, Playwright, Linear — must edit each harness profile by hand (`~/.claude.json`, Kimi `mcp.json`, Codex `config.toml`, …) for every profile they use. Nothing makes such a server available to Mjolnir's sub-agents or reviewers, and there is no single command or skill that explains the process.

After this change, a person can run:

    mj mcp add context7 -- npx -y @upstash/context7-mcp

and every session Mjolnir starts afterwards — primary sessions, Mjolnir sub-agents, and review children — receives that server in addition to Mjolnir's own servers. `mj mcp list` shows what is configured and `mj mcp remove context7` deletes it. The managed `mj` skill (installed into localhost sessions) teaches an agent to do this when someone asks "add the Context7 MCP server to Mjolnir". A running session picks the server up after `mj restart <session>`; a stopped one after `mj resume <session>`.

The servers are ordinary, person-configured MCP servers: Mjolnir does not auto-approve their tools, does not add them to Claude's allow list, and does not grant them in Antigravity's permission file. Their permission prompts follow the same paths as a server the person put in their profile.

## Progress

- [x] (2026-12-03 10:20Z) Add the `[mcp.servers.<name>]` configuration model, validation, and config version 25 migration.
- [x] (2026-12-03 10:20Z) Add `mj mcp add`, `mj mcp list`, and `mj mcp remove`.
- [x] (2026-12-03 10:20Z) Carry configured servers in `WorkerLaunchConfig` and deliver them over ACP.
- [x] (2026-12-03 10:20Z) Write configured servers into staged Claude and Kimi profiles, with removal tracking.
- [x] (2026-12-03 10:20Z) Include configured servers in reviewer launches.
- [x] (2026-12-03 10:20Z) Extend the managed `mj` skill and the configuration reference.
- [x] (2026-12-03 10:20Z) Add focused tests and run formatting, checks, and targeted tests.
  - `cargo test -p brokk-mj-core mcp`: 2 passed.
  - `cargo test -p brokk-mj-worker-runtime a_configured_mcp_server_travels_over_acp`: 1 passed.
  - `cargo test -p brokk-mj-worker-runtime configured_mcp_servers_replace_only_the_entries_mjolnir_wrote`: 1 passed.
  - `cargo test -p brokk-mjolnir --test mcp`: 1 passed.
  - `cargo clippy` on the changed crates: passed with `-D warnings`.
  - `daemon_api_exchange` golden updated for configuration version 25.
- [ ] (2026-12-03 10:20Z) Commit and push.

## Surprises & Discoveries

- Observation: ACP's `McpServerStdio` already supports an `env` list, so configured servers can carry secrets without a protocol change.
  Evidence: `agent-client-protocol-schema` 1.22 `McpServerStdio { name, command, args, env, meta }`.
- Observation: Reviewer MCP delivery already has a single decision point, `ReviewMcpDelivery`, that chooses ACP versus a staged profile for each harness. The new configuration can reuse it instead of adding a second mechanism.
  Evidence: `mj-core/src/worker_launch.rs` `ReviewMcpDelivery::for_harness`; `mj-worker/src/acp/launch.rs` `extra_mcp` and `session_mcp`.
- Observation: `Config` files older than the current schema load because `TryFrom<StoredConfig>` upgrades the version in memory and the next ordinary save writes it.
  Evidence: `mj-core/src/config.rs` around the `version: if matches!(version, 1..=23)` expression.

## Decision Log

- Decision: Store configured servers globally in `config.toml` under `[mcp.servers.<name>]` rather than per session or per profile.
  Rationale: The request is to make a server available to "our agents"; sub-agents and reviewers do not have a session configuration of their own, and a global list is the only place all three kinds of agent can read. Per-profile filters can be added later without changing the storage shape.
  Date/Author: 2026-12-03, lead.
- Decision: Support stdio servers only in this change.
  Rationale: Every harness Mjolnir supports already accepts stdio over ACP or its own profile file, while HTTP support differs per harness and needs its own delivery and trust work. Stdio is the form used by `npx`-installed servers and covers the requested use.
  Date/Author: 2026-12-03, lead.
- Decision: Treat configured servers as person-configured, never Mjolnir-owned.
  Rationale: Auto-approval rules exist for servers whose tools Mjolnir authored and can bound. A third-party server must go through the same approval path as one the person added to their harness profile.
  Date/Author: 2026-12-03, lead.
- Decision: Reuse `ReviewMcpServer` as the launch representation, adding an `env` map, and keep the serialized field name `mcp_servers`.
  Rationale: Reviewer launch records already serialize this type; adding a defaulted field is backward compatible and avoids a second near-identical type crossing the worker protocol.
  Date/Author: 2026-12-03, lead.
- Decision: Patch Claude and Kimi staged profiles in the worker on every start, and record the names Mjolnir owns in a sidecar file next to the staged profile.
  Rationale: The worker already repairs its own profile on every launch, which keeps upgrades and restarts correct. The sidecar lets a removed server disappear from the staged copy without guessing which entries are the person's.
  Date/Author: 2026-12-03, lead.
- Decision: Reviewers receive the global list through their `WorkerLaunchConfig`, not through `ReviewerLaunchConfig.mcp_servers`.
  Rationale: `ReviewerLaunchConfig` is persisted in the database and outlives rotated secrets, so resolved environment values must not enter it. The top-level launch record is written to the worker's private root and is the right place for resolved values.
  Date/Author: 2026-12-03, lead.

## Context and Orientation

Mjolnir is a control plane for coding-agent sessions. The daemon owns a store and configuration. A worker runs one session's harness. MCP servers are separate helper processes that expose tools; ACP is the protocol between Mjolnir's worker and the harness. Relevant existing pieces:

- `mj-core/src/config.rs` defines the versioned `config.toml` schema (`Config`, `StoredConfig`, `CONFIG_VERSION`, `Config::validate`, `Config::update`, `Config::load_from`, `Config::save_to`).
- `mj-core/src/config/secrets.rs` defines `Environment` and `EnvironmentValue`, which accept a literal string, `{ from_env = "NAME" }`, or `{ from_secret = "NAME" }`. The secrets file is `secrets.toml` beside `config.toml`.
- `mj-core/src/worker_launch.rs` defines `WorkerLaunchConfig`, `ReviewerLaunchConfig`, `ReviewMcpServer`, and `ReviewMcpDelivery`. `ReviewMcpServer` is the type that crosses to the worker and holds one stdio server's name, command, and arguments.
- `mj-worker-staging/src/worker_binary/launch.rs` builds a session's `WorkerLaunchConfig` in `worker_launch_config_with_checkout`.
- `mj-worker-launch/src/worker_launch.rs` stages the profile, builds launch records, and calls `configure_staged_review_mcp` for Claude and Kimi reviewer servers.
- `mj-worker/src/acp/launch.rs` assembles the ACP `mcp_servers` list (`session_mcp`, `extra_mcp`, `project_history_mcp`) and writes Antigravity's grant file.
- `mj-worker/src/worker_runtime/subagents.rs` writes Mjolnir's own servers into staged Claude (`.claude.json`), Kimi (`mcp.json`), and Codex (`config.toml`) profiles.
- `mj-worker/src/worker_runtime/unix.rs` `apply_profile_configuration` calls those profile configurators on every harness launch, including a harness replacement in a running worker.
- `mj-cli/src/main.rs` owns the clap command surface; `mj-cli/src/api_commands.rs` holds commands that need the daemon API. A new `mj mcp` command does not need the daemon: it edits the local configuration file, which the daemon reloads every 500 ms.
- `mj-core/assets/skills/mj/SKILL.md` and `mj-core/assets/skills/mj/references/configuration.md` are embedded into the managed `mj` skill installed into localhost sessions.

The configuration file is versioned. Adding a section bumps `CONFIG_VERSION` from 24 to 25. Files at versions 1 through 24 must load and be upgraded in memory; `Configured` values that an older build cannot read are protected by the existing newer-version check, which reads the file's `version` line before deserializing.

## Desired End State

A `config.toml` can contain:

    version = 25

    [mcp.servers.context7]
    command = "npx"
    args = ["-y", "@upstash/context7-mcp"]

    [mcp.servers.company]
    command = "/usr/local/bin/company-mcp"
    args = ["--read-only"]
    env = { COMPANY_TOKEN = { from_secret = "COMPANY_TOKEN" } }

`mj mcp list` prints one line per server with its name, command, and the number of environment entries. `mj mcp list --json` prints the same information as a JSON array. `mj mcp add` refuses a name already in use, a name Mjolnir reserves (`mj-agents`, `mj-memory`, `mj-review`, `mj-claude`), an empty command, or an invalid name. `mj mcp remove` refuses an unknown name and says which names exist.

A session started after the change receives the configured servers through the same path as a harness-native server: ACP for Codex, DSH, OpenCode, Grok, Muse, and Antigravity; a staged profile patch for Claude and Kimi. `mj restart` on a running session applies the change; `mj resume` applies it to a stopped session. Sub-agents get the servers because their launches use the same builder. Reviewer children get them because their launch is built by the same function, and the worker applies the same delivery choice. The guardian reviewer continues to get no MCP servers.

## Milestones

### Milestone 1: Configuration model and CLI

Define `McpConfig` and `McpServerConfig` in a new `mj-core/src/config/mcp.rs` module, re-export them from `mj-core/src/config.rs`, add `pub mcp: McpConfig` to `Config` and `StoredConfig`, and make the conversion and defaults carry it through. `McpServerConfig` holds `command: PathBuf`, `args: Vec<String>`, and `env: Environment`. `McpConfig` holds a `BTreeMap<String, McpServerConfig>` and is empty by default, so a file without `[mcp]` keeps its current shape.

Validate in `Config::validate`: each name is non-empty, at most 64 bytes, and consists only of ASCII letters, digits, `-`, and `_`; no name is one of `mj-agents`, `mj-memory`, `mj-review`, or `mj-claude`; `command` is non-empty. Bump `CONFIG_VERSION` to 25 and change the in-memory upgrade range to `1..=24`, with a one-line comment. Add `McpServerConfig::to_launch()` returning a `ReviewMcpServer` whose `env` is the resolved environment. Unresolved entries are omitted from the launch and logged at warn level by the caller; a missing secret must not prevent the session from starting.

Add `mj-cli/src/mcp.rs` with clap arguments and the three operations. The operations call `Config::update` so the configuration lock makes a concurrent edit safe. `mj mcp add NAME [-e KEY=VALUE]... [--env-from-env KEY[=NAME]]... [--env-from-secret KEY[=NAME]]... -- COMMAND [ARG]...` splits the trailing command vector into the executable and its arguments. `mj mcp list` reads a configuration without creating a daemon and prints a stable plain-text table; `--json` prints `[{ "name", "command", "args", "env": [names] }]`. `mj mcp remove NAME` deletes one server. Register the command in `mj-cli/src/main.rs` and dispatch it in the same match as the other local commands.

Acceptance: with a temporary `MJ_CONFIG_DIR`, `mj mcp add context7 -- npx -y @upstash/context7-mcp` exits 0, the file contains a `[mcp.servers.context7]` table, `mj mcp list` shows it, and `mj mcp remove context7` removes it.

### Milestone 2: Launch plumbing and ACP delivery

Add `pub mcp_servers: Vec<ReviewMcpServer>` to `WorkerLaunchConfig` with `#[serde(default, skip_serializing_if = "Vec::is_empty")]`. Add `env: BTreeMap<String, String>` to `ReviewMcpServer` with the same default/skip attributes. Populate the launch field in `worker_launch_config_with_checkout` from `config.mcp` via `to_launch()`, logging and skipping any server with unresolved environment values.

In `mj-worker/src/acp/launch.rs`, make `launch_extra_mcp_servers` return the union of `config.mcp_servers` and `config.reviewer_launch.mcp_servers`, deduplicated by name with the reviewer entry winning. In `extra_mcp`, build `McpServerStdio` with `EnvVariable::new(name, value)` for every env entry. The ACP path is already selected by `ReviewMcpDelivery::for_harness`; do not add configured servers to `owned_acp_mcp_tools`, `approve_owned_mcp`, or Antigravity's grant list.

Acceptance: a `new_session_request` for a Codex, OpenCode, or DSH launch carries the configured server and its environment; Claude and Kimi launch requests do not carry it over ACP because their delivery is the staged profile.

### Milestone 3: Claude and Kimi staged profiles

Add a worker-side function `configure_extra_mcp_profile(harness, home, servers)` in `mj-worker/src/worker_runtime/subagents.rs`. It requires a private staged home (the existing `private_staged_home` check) and edits the harness's MCP file: `.claude.json` for Claude with `{ "type": "stdio", "command", "args", "env" }`, and `mcp.json` for Kimi with `{ "transport": "stdio", "runtime_id": "local", "command", "args", "env" }`. It reads a sidecar `mj-managed-mcp-servers.json` in the staged home listing the names Mjolnir wrote last time; it removes those names from the harness file before inserting the current set, then writes the new sidecar. It never removes a name it did not record, so a person's entries in the staged copy survive.

Call the function from `apply_profile_configuration` after the existing Claude and Kimi profile configuration, using `launch_extra_mcp_servers(config)`. For Claude, the call must be inside the same bounded preparation step as the other profile edits. For Kimi, the existing `private_staged_home` guard already covers the call site.

Acceptance: a staged Claude home gains `.claude.json` entries and a sidecar; a second call with a different server set removes the first entry and leaves an unrelated person entry; the same holds for Kimi's `mcp.json`.

### Milestone 4: Reviewers

No controller change is needed: a reviewer's `WorkerLaunchConfig` is built by the same `worker_launch_config_with_checkout`, so it already carries the global `mcp_servers`. The worker's `launch_extra_mcp_servers` unions them with any reviewer-specific entries, and `apply_profile_configuration` writes them into staged Claude and Kimi homes. Do not copy the global list into `ReviewerLaunchConfig.mcp_servers`: that record is stored in the database and may outlive a rotated secret, which is why its environment values are deliberately not recorded. The guardian reviewer remains unchanged and gets no MCP servers.

Acceptance: a reviewer launch record contains only reviewer-specific servers; its worker launch carries the global servers; the reviewer's harness receives them over ACP or through its staged profile.

### Milestone 5: Skill, reference, and human documentation

Update `mj-core/assets/skills/mj/SKILL.md` so its description mentions MCP servers and its configuration section contains an "Add an MCP server" workflow: check `command -v mj`, run `mj mcp add`, use `--env-from-secret` for credentials, use `mj mcp list` to verify, and tell the person that new sessions pick it up automatically while a running session needs `mj restart` and a stopped one needs `mj resume`. Mention that stdio servers run on the session's target, so a container or SSH session must have the command installed there, and that Mjolnir-level servers are not auto-approved.

Add a `## MCP servers [mcp]` section to `mj-core/assets/skills/mj/references/configuration.md` with the schema, the reserved names, the environment reference forms, and a TOML example. Add a short "MCP servers" section to `docs/src/content/docs/profiles.md` for human readers, describing the same behavior and pointing at `mj mcp`.

Acceptance: the skill text answers "add so and so MCP server to Mjolnir" without requiring the reader to infer the schema.

### Milestone 6: Validation, tests, and landing

Add tests only where they protect behavior that could break unnoticed:

- In `mj-core/src/config/tests.rs`, one test loads a version-24 file, confirms it upgrades to 25, round-trips a `[mcp.servers]` entry with a `from_secret` reference, and rejects a reserved name. This protects a persisted format and a migration boundary.
- In `mj-worker/src/acp/tests.rs`, one test builds a launch with a configured server and checks the ACP `session/new` request contains its command, arguments, and environment.
- In `mj-worker/src/worker_runtime/subagents.rs` tests, one test writes two sets of extra servers into a staged Claude home and a staged Kimi home, checking insertion, removal, and preservation of a person's entry.
- In `mj-cli/tests/mcp.rs`, one end-to-end test with temporary `MJ_CONFIG_DIR` and `MJ_DATA_DIR` runs the real `mj` binary: add, list, remove, and an invalid reserved name. It must not start a daemon.

Run `cargo fmt --all --check`, `cargo check -p brokk-mj-core -p brokk-mj-worker-runtime -p brokk-mj-worker-staging -p brokk-mj-worker-launch -p brokk-mj-controller -p brokk-mjolnir`, and the focused test filters. Run the build on the dev profile with the default `mbx` cache and target directory. Do not run the full workspace suite; this change does not alter the store schema or relay protocol.

Then stage only the changed files, commit on `master`, and push to `origin/master`. Check `gh run list --branch master --workflow CI --limit 3` after the push.

## Concrete Steps

All commands run from the repository root, `/workspace/1589c81aca144e1ca1d71c5cdcc5b6a2/mjolnir`.

1. Create `mj-core/src/config/mcp.rs`, declare `mod mcp;` and `pub use mcp::*;` in `mj-core/src/config.rs`, and add the `mcp` field to `Config` and `StoredConfig`.
2. Bump `CONFIG_VERSION` to 25 and update the `TryFrom<StoredConfig>` version expression and comment.
3. Implement `Config::validate` checks and `McpServerConfig::to_launch`.
4. Add the CLI module and command variants; run `cargo check -p mj-core -p mj-cli`.
5. Add `WorkerLaunchConfig.mcp_servers`, `ReviewMcpServer.env`, and populate the launch field.
6. Update `launch_extra_mcp_servers` and `extra_mcp` in `mj-worker`.
7. Add `configure_extra_mcp_profile` and call it from `apply_profile_configuration`.
8. Update `reviewer_launch_config`.
9. Update the skill files and docs.
10. Add the tests, then run formatting, compile-checking, and the focused tests.
11. Commit and push.

## Validation and Acceptance

A person can verify the feature without reading code:

    export MJ_CONFIG_DIR=/tmp/mj-mcp-demo/config
    export MJ_DATA_DIR=/tmp/mj-mcp-demo/data

    mj mcp add context7 -- npx -y @upstash/context7-mcp
    mj mcp list
    # context7  npx -y @upstash/context7-mcp  env 0

    mj mcp remove context7
    mj mcp list
    # no configured MCP servers

    mj mcp add mj-agents -- false
    # exits non-zero: "mj-agents is reserved by Mjolnir"

To verify delivery, start an isolated instance with `--instance mcp-demo`, add a server, start a session, and inspect the worker launch file or the harness's MCP tool list. A Claude session's staged home must contain the entry in `.claude.json`; a Codex or OpenCode session's `session/new` request must list it. A sub-agent and a review child must show the same server.

The focused test commands are `cargo test -p mj-core mcp`, `cargo test -p brokk-mj-worker-runtime extra_mcp`, and `cargo test -p mj-cli --test mcp`. Verify each filter ran tests rather than matching zero.

## Idempotence and Recovery

`mj mcp add` refuses an existing name instead of overwriting it, so a repeated command cannot duplicate a server; `mj mcp remove` is idempotent at the file level only when the name exists, and reports the names it did see otherwise. All configuration edits go through `Config::update`, which holds the configuration lock and writes atomically. Removing the `[mcp]` section from a file is equivalent to an empty configuration; existing sessions keep their already-staged copies until they restart or resume.

If a profile patch fails because the staged home is not private, the worker keeps running without the extra server and logs the refusal; it never edits a person's real harness home.

## Artifacts and Notes

The CLI text should be stable enough for a golden test later:

    $ mj mcp list
    context7	npx -y @upstash/context7-mcp	env 0

The JSON form is the script-facing contract:

    [{"name":"context7","command":"npx","args":["-y","@upstash/context7-mcp"],"env":[]}]

## Outcomes & Retrospective

Implemented on 2026-12-03. A person can run `mj mcp add context7 -- npx -y @upstash/context7-mcp`; the server then reaches new primary sessions, Mjolnir sub-agents, and reviewer children over ACP or through their staged `.claude.json`/`mcp.json`, with values from `secrets.toml` when the environment entry names a secret. `mj mcp list --json` and `mj mcp remove` manage the same list, and the managed `mj` skill carries the workflow so an ordinary prompt can make the change.

Validation produced these results:

- `cargo test -p brokk-mj-core mcp`: 2 passed (the new version-24 upgrade and reference round trip, plus one existing match).
- `cargo test -p brokk-mj-worker-runtime a_configured_mcp_server_travels_over_acp_with_its_environment`: 1 passed.
- `cargo test -p brokk-mj-worker-runtime configured_mcp_servers_replace_only_the_entries_mjolnir_wrote`: 1 passed.
- `cargo test -p brokk-mjolnir --test mcp`: 1 passed.
- `cargo test -p brokk-mj-daemon daemon_api_exchange`: 1 passed after updating the configuration version in the goldens.
- `cargo clippy` on `brokk-mj-core`, `brokk-mj-worker-runtime`, `brokk-mj-worker-staging`, `brokk-mj-worker-launch`, `brokk-mj-controller`, and `brokk-mjolnir` with `--all-targets -- -D warnings`: passed.
- `cargo check --tests` on `brokk-mj-server`, `brokk-mj-daemon`, `brokk-mj-setup`, and `brokk-mj-import`: passed.
- Manual smoke in a temporary `MJ_CONFIG_DIR`: `add` wrote version 25 and the `[mcp.servers.context7]` table, `list` and `list --json` showed the server and its environment names, a reserved name was refused, and removing an absent name reported the configured names.

Remaining limitations: only stdio servers; the list is global rather than per profile or project; a running session must be restarted; and only localhost sessions receive the managed `mj` skill. HTTP/SSE transports and per-profile filters are follow-up work, not part of this change.
