---
title: Profiles and harnesses
description: Configure Codex (including Amazon Bedrock and custom model providers), Claude Code, Kimi Code, Grok Build, Muse Code, OpenCode, DSH, Antigravity, MiniMax Code, Copilot CLI, River Pilot, and Mistral Vibe accounts, credentials, skills, runtimes, and quota reporting.
---

A profile connects Mjolnir to one installed coding-agent harness and one account.
Create multiple profiles for multiple accounts, even when they use the same
harness. Every new or resumed session chooses a profile; the profile ID is also
the row shown in the dashboard's Profiles pane.

Profiles point at controller-side harness homes. They do not pin a model or
reasoning effort. Choose those per session with `/model` and `/effort`, so the
available choices can come from the provider's current catalog.

Configure Mjolnir sub-agents in **Settings → Sub-agents**. Set a model and,
when offered, effort for **Straightforward** tasks. **Subtle** is optional; if
you set it, choose a smarter model or higher effort than Straightforward. Subtle
cannot be set without Straightforward. These choices apply to every target
unless you split YOLO targets below.

Parents use **Straightforward** for bounded tasks with a single clear path,
such as locating and mapping code, running exact build, test, or gate commands,
and small mechanical edits. They use **Subtle** for multi-file implementation
even from a settled design, multi-stage operational runs or troubleshooting,
ambiguous diagnosis, design choices, and work with a high risk of subtle bugs.
With only **Straightforward** configured, parents delegate bounded work and
handle the more involved work themselves.

**Oracle** is an optional read-only advisor. Choose its model separately in
**Settings → Sub-agents**. Only **Mjolnir** delegation enables `ask_oracle`,
so you also need a **Straightforward** model. Both **Native** and **None**
disable the oracle even when its model is configured.

Every target uses the same Straightforward, Subtle, and Oracle choices. The
separate choices for targets that run without approvals
(`[subagents.yolo.*]` and `use_same_on_all_targets`) were removed: older files
still load, those settings are ignored, and the next save drops them.

**Create** and **Move…** offer **Native** (the harness's own sub-agents),
**Mjolnir** (children Mjolnir starts and tracks), and **None**. Mjolnir
requires a Claude, Codex, DSH, OpenCode, or Antigravity profile and a configured
Straightforward choice. Antigravity offers **Mjolnir** and **None**; the other
harnesses offer all three.

On a profile without a remembered choice, **Create** defaults to Mjolnir
when available. If Mjolnir is unavailable, it uses Native on harnesses with
their own sub-agents and None on Antigravity. **Move…** carries forward
the session's delegation choice by default.
OpenCode has no steering, so a child's report reaches an OpenCode parent when
its current turn ends, not between its tool calls. An OpenCode older than 2.2.6
(for example in a container built from an older image) loads its MCP tools
shortly after it connects, so the worker holds its first prompt for 250 ms.
Under configured approvals OpenCode asks before each `mj-agents` call, and the
[Mjolnir guardian](/security/#the-mjolnir-guardian) reviews it, as it reviews
every OpenCode tool call that can reach outside the workspace.
Existing sessions keep their recorded policy; leaving Move's choice unchanged
retains it.

See [Usage and quota](/usage-and-quota/) for the Usage Dashboard and quota scheduling.

## Usage by session

Open the dashboard's **Profiles** title menu and choose **Usage by session**,
or find it in the command palette. Each parent session shows its recorded
usage by model and estimated API cost, including its Mjolnir sub-agents. Rows
are sorted by total cost, highest first. Accounting retained for destroyed
sub-agents still contributes to their parent.

Claude's native sub-agent usage also contributes when the bridge reports a
per-model breakdown. These counts include internal calls such as compaction.
Earlier recorded turns that discarded this breakdown cannot be split by model
retroactively.

The profile dropdown starts on **All**. Choosing a profile counts only the
turns that ran on that profile, wherever they are in a parent's sub-agent
tree, and still shows them under the parent. For example, a Claude session
whose sub-agents ran on `codex2` appears under `codex2` with the cost of
those sub-agents' turns. Parents on the chosen profile appear even when they
have no usage in the period. Earlier versions did not record each turn's
profile, so their turns count under the session's profile at the time of the
upgrade, and usage from sub-agents destroyed before the upgrade appears only
under **All**. The graph shows the last 24 clock hours. Click a bar to select
one hour, Ctrl-click to toggle an hour, Shift-click to select a range from the
last clicked or Ctrl-clicked hour, or Ctrl+Shift-click to add a range.
Ctrl-clicking from the full graph removes that hour from the selection. The
arrow keys select one hour; Enter restores all 24. Check **Include suspended
sessions** to include inactive parents. The report refreshes every thirty
seconds, and **Refresh** reloads it immediately.

Costs assume standard base API token rates, including cache reads and default
cache writes, even for subscription profiles. They exclude tools and speed,
region, or long-context premiums. Only completed turns with complete usage
reports enter the estimates. A **+** marks partial accounting, and **unpriced**
marks models or counters that cannot be priced from the recorded information.

## Quota history

For the dashboard and quota selection, see [Usage and quota](/usage-and-quota/). The database details below are for advanced inspection.

While the daemon is running, it records each quota refresh result in the
`quota_history` table of its `mj.sqlite3` database. Profiles normally refresh
every ten minutes; provider rate limits can extend the interval. Manual and
other requested probes also contribute. History starts with the first refresh
after upgrading; earlier cached reports are not backfilled. Startup reuses of
the cache do not add samples. History has no automatic expiry and survives
session or profile removal.

Each row has an `id`, a `profile_id`, a `harness`, a
`sampled_at_epoch_seconds` timestamp (UTC Unix seconds, at refresh start), a
hashed configuration `identity`, and a JSON `body` containing the complete
quota report. The identity distinguishes changes to a profile's quota source;
it does not identify the subscription account. Profiles sharing an account
may report the same allowance. Multiple probes can share a timestamp; `id`
distinguishes them.

The report retains every window, including model-specific allowances, remaining
percentages, reported usage and limits, reset times, and banked resets when
available. These are the normalized quota readings, before filling missing
reset data from the cache or substituting previous windows after a failed
probe. Unchanged readings and failures are retained too. Missing values remain
unknown; API-billed and non-reporting profiles have no quota windows. A quota
reader may reuse its own recent provider response; sampling is not a guarantee
of a new provider measurement.

For example, open the database with `sqlite3 -readonly /path/to/mj.sqlite3`
and list windows for one profile:

```sql
SELECT h.id, datetime(h.sampled_at_epoch_seconds, 'unixepoch') AS sampled_utc,
       h.identity, w.value ->> '$.label' AS window,
       w.value ->> '$.model_scope' AS model_scope,
       w.value ->> '$.remaining_percent' AS remaining_percent,
       w.value ->> '$.used' AS used, w.value ->> '$.limit' AS allowance,
       w.value ->> '$.duration_seconds' AS duration_seconds,
       w.value ->> '$.resets_at_epoch_seconds' AS resets_at_epoch_seconds,
       h.body ->> '$.banked_resets' AS banked_resets,
       h.body ->> '$.error' AS error,
       h.body ->> '$.extra' AS note,
       h.body ->> '$.rate_limited_until_epoch_seconds' AS probe_held_until
FROM quota_history h
LEFT JOIN json_each(h.body, '$.windows') w ON true
WHERE h.profile_id = 'codex'
ORDER BY h.sampled_at_epoch_seconds, h.id, w.key;
```

The left join includes failed probes and reports without windows. For cost
analysis, compare decreases within the same configuration identity, window,
model scope, and reset period with the **Usage by session** API cost estimates
for that profile and period. Short and weekly allowances overlap; do not add
them together. Resets, banked-reset use, rounded percentages, gaps between
samples, incomplete token reports, and account usage outside Mjolnir limit
precision. A reset between probes can hide consumption. History does not record
the subscription price or plan changes, so supply those separately. Given a
comparable period, the effective discount is
`1 - subscription cost / estimated API cost` when the estimated API cost is
positive. Estimating a fully used plan from a partially used quota also assumes
the model mix and quota charging stay comparable.

## Supported harnesses

| Harness | `kind` | Home variable | Conventional home | Authentication marker | Guardian approvals on a raw target |
| --- | --- | --- | --- | --- | --- |
| Codex | `codex` | `CODEX_HOME` | `~/.codex` | `auth.json`, or `config.toml` for an API-key provider | yes |
| Claude Code | `claude` | `CLAUDE_CONFIG_DIR` | `~/.claude` | `.credentials.json` | yes |
| Kimi Code | `kimi` | `KIMI_CODE_HOME` | `~/.kimi-code` | `credentials/kimi-code.json` | yes (Mjolnir guardian) |
| Grok Build | `grok` | `GROK_HOME` | `~/.grok` | `auth.json` | yes |
| Muse Code | `muse` | `XDG_CONFIG_HOME` (parent of home) | `~/.config/muse` | `auth.json` | yes |
| Muse Code (native ACP) | `muse-native` | `XDG_CONFIG_HOME` (parent of home) | `~/.config/muse` | `auth.json` | yes (Muse's approval judge) |
| OpenCode | `open-code` | `XDG_CONFIG_HOME` (parent of home) | `~/.config/opencode` | a login in `opencode.db`, or a provider key in the environment | yes (Mjolnir guardian) |
| DSH | `dsh` | `DSH_ACP_DATA_DIR` | `~/.dsh` | `DEEPSEEK_API_KEY` saved in DSH, or in the environment | yes (Mjolnir guardian) |
| Antigravity | `antigravity` | `MJ_ANTIGRAVITY_HOME` | `~/.gemini` | `antigravity-cli/antigravity-oauth-token` | yes (Antigravity guardian) |
| MiniMax Code | `mcode` | `MINIMAX_DATA_DIR` | `~/.minimax` | `MINIMAX_API_KEY` in the profile environment | yes (Mjolnir guardian) |
| Copilot CLI (experimental) | `copilot` | `COPILOT_HOME` | `~/.copilot` | a login under `authTokens` in `config.json`, or `COPILOT_GITHUB_TOKEN` | yes (Mjolnir guardian) |
| [River Pilot](#river-pilot) (experimental) | `river` | `RIVER_PILOT_HOME` or a named volume | set explicitly | River Pilot daemon | only forwarded requests |
| Mistral Vibe (experimental) | `vibe` | `VIBE_HOME` | `~/.vibe` | `MISTRAL_API_KEY` | yes (Mjolnir approvals) |

`muse` and `muse-native` both drive the same
Muse Code installation, through the external `@brokkai/muse-acp` bridge and
through Muse's own `muse acp` subcommand respectively; they keep separate
profiles and separate sessions, and automatic detection adds only `muse`. A
profile whose `kind` is `mimo`, for the removed MiMo Code harness, is ignored
with a warning when the configuration loads and is removed from the file on
the next save. Codex can use its built-in Amazon Bedrock
providers; see [Codex on Amazon Bedrock](#codex-on-amazon-bedrock). It can also
authenticate with an API key against a custom provider; see
[Codex with a custom provider](#codex-with-a-custom-provider).

A session never runs from the profile home itself. Every session, on every
target including a bare runtime on this machine, runs from a staged copy of the
home that belongs to the session, and the harness's home variable points at
that copy. See [What a session's staged home holds](#what-a-sessions-staged-home-holds).

First-run setup and **Detect profiles** check the home variable first and then
look in the conventional location. Discovery also treats an API key in the environment Mjolnir
started with as an installation signal for a harness that authenticates with
no login, such as `DEEPSEEK_API_KEY` for DSH. A detected home becomes the
explicit `home` path in `config.toml`; subsequent sessions use that configured
path.

Kimi Code, OpenCode, and DSH have no guardian of their own. Kimi Code asks
before tools according to its permission rules, OpenCode asks before every
tool call that can reach outside the workspace (a hook Mjolnir adds under
configured approvals, since OpenCode's own default asks for nothing), and DSH
asks before every write, command, and MCP tool call other than Mjolnir's own,
but all three run commands on the host without a sandbox. On a raw target the
[Mjolnir guardian](/security/#the-mjolnir-guardian) answers permission requests
that reach Mjolnir from any harness. A local Wolf Defender Jev model can
approve short actions it scores as strongly aligned with your task. Other
actions go to the configured direct utility model, or to a separate review
on the session's harness and model when none is configured. These reviewers
receive bounded project instructions from `AGENTS.md` as context, not as your
authorization. Any profile can
[turn it off](#turn-off-the-mjolnir-guardian).
Muse's native guardian is
muse-acp's auto-review, or Muse's own approval judge on a `muse-native`
profile; see [Harness limitations](#harness-limitations).
Container runtimes and EC2
machines instead run every harness unconstrained inside the isolation
boundary. See
[Targets](/targets/) and [Security boundaries](/security/).

## Antigravity

Mjolnir pins Antigravity 1.6.1 for its managed runtime. The executable is
`agy`; an ambient installation must be on PATH or at `~/.local/bin/agy` on
the target. On Linux the managed runtime needs glibc 2.26 or newer, so musl
distributions such as Alpine cannot run it.
Profile discovery checks `MJ_ANTIGRAVITY_HOME` and `~/.gemini`;
use **Sign in** in Agent Profiles or `mj login --profile <profile>` to sign in.
Sessions use a staged home, not the profile home directly.

Antigravity reports Google quota pools for Gemini, Claude & GPT, and, when
reported separately, Argon. Mjolnir selects quota according to the model's
pool. Set `third_party_models = false` on an Antigravity profile to exclude
the Claude & GPT pool and its models. On configured-approval targets,
Antigravity's Auto mode uses its own reviewer for commands leaving its terminal
sandbox; unconstrained targets use its skip-permissions mode. See
[Security boundaries](/security/). Antigravity offers Mjolnir delegation or
None, not a Native sub-agent choice.

## River Pilot

Use one checkout with no attached directories on local bare Linux or a
[Podman or Docker target](#river-in-a-container). Each profile needs a
private River Pilot daemon and its own persistent storage.

### River on local Linux

Install River Pilot and a native build of `river-acp`
that supports `models --json` on that host. Add the profile manually to
`config.toml`. Replace the absolute paths below and reuse an existing local
machine and bare target if you have them.

```toml
[profiles.river]
kind = "river"
home = "/home/me/.local/share/mj-river/staging"

[profiles.river.environment]
MJ_RIVER_ACP = "/home/me/.cargo/bin/river-acp"
RIVER_ACP_BINARY = "/home/me/.local/share/river-pilot/daemon/current/river-pilot-daemon"
RIVER_PILOT_HOME = "/home/me/.local/share/mj-river/pilot"
RIVER_ACP_MODEL = "river/moonshotai/Kimi-K3.1-Pro"
RIVER_ACP_PROMOTION_ONLY = "1"

[machines.local]
kind = "local"

[targets.local]
kind = "bare"
machine = "local"
```

`MJ_RIVER_ACP` is optional if the adapter is on the daemon's and login
shell's `PATH`. Mjolnir sets private daemon mode. Keep the persistent
`RIVER_PILOT_HOME` outside the checkout, the staging home and Mjolnir's
configuration and data directories. River Pilot manages its own sign-in,
refresh and thread history there. Keep it outside every other profile home
too. Migration refuses overlapping paths. Never copy a live profile or its
grant.
Use one active worker per River home. Suspend it before starting another.
Resume on the same host with the same profile and checkout path.

From a trusted repository in a configured workspace (here `demo`), run

```sh
mj login --profile river
mj models --profile river
mj new --workspace demo --target local --profile river --project-directory "$PWD" "Summarize this repository"
```

### River in a container

Use a local or SSH Podman or Docker target. Create a dedicated named volume
**on the target machine** under the same account and engine context Mjolnir
uses. For Docker, substitute `docker` for `podman` in both commands and target
kind. For an SSH machine replace `local` with its machine ID. The label
must match the Mjolnir **target ID**, here `pilot`.

```sh
podman volume create --label dev.mj.river=pilot mj-river-demo
```

Use a fresh, unique volume name for each profile and instance. Names start
with `mj-river-`, contain only letters, digits, underscores and hyphens, and
have at most 52 characters. Use the default local driver without storage
options. Mjolnir checks the label before attaching storage. If the volume
goes missing, restore it before resuming. Creating an empty one loses access
to existing conversations.

For the stock Linux session image, supply paths to the two trusted, executable
Linux binaries **on the engine host**. They must match the image architecture
and libc. Mjolnir mounts just these files read-only. Profile `home` is a
separate staging directory on the controller. Create it with mode 0700.
Enter these settings as literal values under the profile.

```toml
[targets.pilot]
kind = "podman"
machine = "local"

[profiles.river-pod]
kind = "river"
home = "/home/me/.local/share/mj-river/pod-staging"

[profiles.river-pod.environment]
MJ_RIVER_TARGET = "pilot"
MJ_RIVER_VOLUME = "mj-river-demo"
MJ_RIVER_ACP = "/opt/river/bin/river-acp"
RIVER_ACP_BINARY = "/opt/river/bin/river-pilot-daemon"
RIVER_ACP_MODEL = "river/moonshotai/Kimi-K3.1-Pro"
RIVER_ACP_PROMOTION_ONLY = "1"
```

For an image with both programs on `PATH`, omit both binary paths. For
example, in an empty directory containing just the two executable binaries,
build a local image on that machine.

```dockerfile
FROM ghcr.io/brokkai/mjolnir/session-base:latest
COPY river-acp river-pilot-daemon /usr/local/bin/
```

Save this as `Dockerfile`, run `podman build -t localhost/mj-river:dev .`,
and set `image = "localhost/mj-river:dev"` and `pull_policy = "never"` under
`[targets.pilot]`. Keep the same binaries available in project-specific images.
Use only trusted images, repositories and tools. Processes inside this
container can access the River profile.

With an existing workspace and a single-repository bundle, run

```sh
mj login --profile river-pod
mj models --profile river-pod
mj new --workspace demo --target pilot --profile river-pod --bundle app "Summarize this repository"
```

Login runs River’s terminal flow on the engine. For SSH, the host must allow
a PTY and noninteractive key authentication. Login, status and model discovery
use temporary containers with the same private home as the session. Mjolnir
sets `RIVER_PILOT_HOME=/mnt/mj-river-demo/home` inside them. Omit that
variable from this profile. `RIVER_ACP_TARGET` selects a River endpoint,
so leave it unset for an Mjolnir container target.

Use one active worker per volume. Suspend before switching profiles. Resume
on the same engine with the same target, volume, profile and checkout path.
The volume survives container removal and stays outside checkpoints and
controller migration. Keep it out of volume pruning. Moving to another
machine or starting a fresh profile requires an independent River login.
Never distribute a rotating refresh grant. Apple container and Nitro targets
do not support this integration.

### River access and permissions

Read River's trace-sharing disclosure in the terminal before deciding.
Declining sharing can leave you signed in without promotional access.
The example requests promotion-only access. You can also select
`river/deepseek-ai/DeepSeek-V4.1-Flash-1214` if offered. The adapter checks
eligibility before each turn. Only the service can enforce a spending cap.
For a different provider configured in this River home, select its qualified
model and remove `RIVER_ACP_PROMOTION_ONLY`. Keep the profile default
available, since Mjolnir queries it before offering alternate models. A local provider can work
without River login. Ordinary routes may charge.

**River Pilot can run shell commands, edit files and delegate work automatically.**
Mjolnir sees only approval requests that River forwards. This integration
doesn't deliver Mjolnir instructions, project memory or MCP servers to River.
It has no managed installer, remote credential staging, quota reporting or
native history import. A model probe can run alongside a worker without
creating a conversation.

## Mistral Vibe

**Experimental.** Mjolnir manages `vibe-acp` 3.2.7, including the runtime
files beside the executable. On a bare target it installs the verified
release archive and ignores any separately installed `vibe-acp`. Session
images can include the same pin.

For a configured profile such as `vibe`, run `mj login --profile vibe`
and open the printed link in any browser. Approve the request in Mistral's
console to create an API key. Mjolnir saves it in the file `mjolnir-api-key`
in the profile home and changes no other file.

A profile uses the key from `mj login` first, then `MISTRAL_API_KEY` in its
`environment` table, then the variable in the environment the daemon started
with. To go back from the sign-in key to another one, delete
`mjolnir-api-key`. Mjolnir does not read Vibe's own `.env`. To supply a key in the profile, save it in `secrets.toml`
and reference it in `config.toml`:

```toml
[profiles.vibe]
kind = "vibe"
home = "~/.vibe"

[profiles.vibe.environment]
MISTRAL_API_KEY = { from_secret = "MISTRAL_API_KEY" }
```

Mjolnir stages `config.toml`, `AGENTS.md`, and skills, and trusts the
session's workspace directories so Vibe reads the repository's instructions.
Sessions receive the API key through the environment. Vibe's own login
files, `.env`, and `mjolnir-api-key` stay in the profile home.

Pick a model and thinking level from the choices Vibe reports. The target
sets Vibe's mode to Ask on targets with configured approvals and Auto-approve
on targets without them. Mjolnir disables Vibe's experiments and telemetry.

Mjolnir records per-turn usage and preserves the conversation on Suspend and
Resume. Plan mode, quota display, native session import, and Mjolnir
sub-agents are unavailable for this harness.

## Copilot CLI

**Experimental.** Copilot CLI support is new, and its ACP mode is still a
public preview on GitHub's side. It has been exercised on Linux bare targets;
containers, SSH hosts, macOS and Windows have not been tested yet. Please
report what you find in
[issue #1511](https://github.com/BrokkAi/mjolnir/issues/1511).

Mjolnir runs Copilot CLI as `copilot --acp`. An ambient installation on PATH
or at `~/.local/bin/copilot` on the target (where GitHub's install script puts
it) is used as it is. Otherwise Mjolnir uses its managed runtime, pinned to
GitHub Copilot CLI 1.0.128: the worker downloads the release archive for the
target's platform from GitHub, checks it against the SHA-256 digest Mjolnir
ships, and installs it in its own cache; it needs no Node.js. A managed launch
sets `COPILOT_AUTO_UPDATE=false`, so Copilot does not replace it. Mjolnir was
tested against 1.0.128; an older `copilot` may not start Mjolnir's MCP servers
(1.0.105 refused them).

A profile needs a GitHub account with a Copilot subscription. It can sign in
either way:

- Copilot's own login. `mj login --profile <profile>` runs `copilot login`
  against the profile home, with the same `copilot` a session would run
  (`--cli` uses the one on PATH). Mjolnir copies `config.json` into each session's
  home, so the login must be stored there in plain text rather than in an OS
  credential store such as the macOS Keychain. Before running `copilot
  login`, Mjolnir sets `"storeTokenPlaintext": true` in the profile's
  `settings.json` and says so. A token in the environment does not stand in
  for this login: `mj login` leaves `COPILOT_GITHUB_TOKEN`, `GH_TOKEN` and
  `GITHUB_TOKEN` out of the command's environment.
- A token in `COPILOT_GITHUB_TOKEN`: a GitHub CLI token (`gh auth token`), or
  a fine-grained personal access token with the "Copilot Requests"
  permission. Classic `ghp_` tokens do not work. Put it in `secrets.toml` and
  add `COPILOT_GITHUB_TOKEN = { from_secret = "COPILOT_GITHUB_TOKEN" }` under
  `[profiles.<profile>.environment]`, or export it before the daemon starts.

```toml
[profiles.copilot]
kind = "copilot"
home = "~/.copilot"

[profiles.copilot.environment]
COPILOT_GITHUB_TOKEN = { from_secret = "COPILOT_GITHUB_TOKEN" }
```

A session keeps the login it started with: Copilot's `config.json` records no
time Mjolnir could use to tell a newer login from an older one, so signing in
again reaches new sessions only.

Copilot also reads `GH_TOKEN` and `GITHUB_TOKEN`, but Mjolnir never passes
those to a harness: inside a session they belong to the session's own GitHub
access, which may be a token Copilot cannot use.

On configured-approval targets Mjolnir sets Copilot's `allow_all` option to
`off` and keeps the session in Copilot's Agent or Plan mode, so the tool, path
and URL requests Copilot would otherwise approve itself ask through Mjolnir,
where the [Mjolnir guardian](/security/#the-mjolnir-guardian) can review them. Copilot's
Autopilot mode, which approves everything itself, is refused there. Prompts
are sent as typed, so Copilot's own commands such as `/allow-all` or
`/autopilot` work as they do in Copilot. Unconstrained targets set `allow_all`
to `on`. Copilot's own `auto`
approval setting, an LLM review that GitHub says is not a security boundary,
is never used.

Mjolnir's MCP servers (messaging, decisions and the utility tools) reach
Copilot over ACP; the push review gate is not offered yet. Copilot reports no
model choices over ACP, so it cannot serve as a sub-agent model, and sessions
use Copilot's own sub-agents by default. Mjolnir delegation from a Copilot
session to children on other profiles has not been tested. Copilot's ACP mode accepts no additional directories,
so a session works in its working directory alone: Mjolnir's project memory
and tool caches outside it are withheld, and the session says so when it
starts. Token usage is recorded per turn. Copilot's premium
request allowance is not read, so the profile shows quota as unavailable.
Checkpoints carry the session's `session-state/<id>/` directory, without
Copilot's lock files. Native import of Copilot sessions made outside Mjolnir
is not supported yet.

## Codex on Amazon Bedrock

Codex 0.159.1 includes the built-in providers `amazon-bedrock` and
`amazon-bedrock-runtime`. Select one directly in the profile home's
`config.toml`; it does not need a `[model_providers.<id>]` table, `base_url`,
`wire_api`, or an API key. Codex signs requests with AWS SigV4 using its AWS
credential chain, which can use environment credentials, an AWS profile, or an
EC2 instance role.

For GPT-6 Luna through a Bedrock Runtime inference profile, put this in
`/home/ubuntu/.codex-bedrock/config.toml`:

```toml
model = "global.openai.gpt-6-luna"
model_provider = "amazon-bedrock-runtime"
model_reasoning_effort = "high"

[model_providers.amazon-bedrock-runtime.aws]
region = "us-east-1"
```

`aws.region` is an optional Codex override. Codex can also read
`AWS_REGION` or `AWS_DEFAULT_REGION`. Configure the Mjolnir profile like this:

```toml
[profiles.bedrock-luna]
kind = "codex"
home = "/home/ubuntu/.codex-bedrock"

[profiles.bedrock-luna.environment]
AWS_REGION = "us-east-1"
AWS_DEFAULT_REGION = "us-east-1"
```

Mjolnir passes profile environment entries to the harness on local, container,
and remote targets. Use `{ from_env = "AWS_PROFILE" }` for an AWS profile name
from the environment Mjolnir started with, or `{ from_secret = "NAME" }` for
AWS access keys or session tokens. The AWS config and credentials files named
by `AWS_CONFIG_FILE` and `AWS_SHARED_CREDENTIALS_FILE` must exist on the target
where Codex runs. An EC2 instance role needs no key variables or credential
files. For Podman sessions on EC2, set the host's instance-metadata response
hop limit to `2` so the container can reach IMDS, and leave
`AWS_EC2_METADATA_DISABLED` unset or false.

The AWS account must have access enabled for the requested Bedrock model and
inference profile. `mj models --profile bedrock-luna` asks Codex for its
built-in Bedrock catalog; Mjolnir does not try to fetch `/models` with an API
key. If Codex reports no models, the command says so and the `model` configured
in `config.toml` remains the profile's default.

### Limiting the AWS credentials sessions receive

By default, container and SSH sessions receive the controller host's AWS
credentials for Codex Bedrock and Claude Code profiles using
`CLAUDE_CODE_USE_BEDROCK`, `CLAUDE_CODE_USE_MANTLE` or
`CLAUDE_CODE_USE_ANTHROPIC_AWS`. This includes existing sessions on their
next sync after upgrade. Anything running in those sessions can use the
host's AWS permissions.

Claude Platform on AWS requires `ANTHROPIC_AWS_WORKSPACE_ID`, even with
`ANTHROPIC_AWS_API_KEY` or a signing gateway. Bedrock Invoke and Mantle use
`AWS_BEARER_TOKEN_BEDROCK`. Supplying the provider's key or enabling its
skip-auth switch (`CLAUDE_CODE_SKIP_BEDROCK_AUTH`, `CLAUDE_CODE_SKIP_MANTLE_AUTH`
or `CLAUDE_CODE_SKIP_ANTHROPIC_AWS_AUTH`) stops forwarding for Claude Code.

To limit the credentials each session receives, add an IAM role to the
profile. If you allow internal compaction, Claude print mode runs locally
with access to host AWS credentials and the SSO cache. The session role
does not limit that local process.

```toml
[profiles.bedrock-luna.aws]
role_arn = "arn:aws:iam::123456789012:role/mj-bedrock-session"
# session_policy = '{"Version":"2012-10-17","Statement":[...]}'
# session_policy_arns = ["arn:aws:iam::aws:policy/AmazonBedrockReadOnly"]
# duration_seconds = 3600
# source_identity = true
```

Mjolnir assumes the role (AWS `sts assume-role`) with the host's AWS login for
each session, names the role session `mj-<session id>` so CloudTrail shows
which session made each call, and installs the temporary credentials in the
session. It renews them when half of their lifetime has passed. The host's own
credentials stay on the controller.

`session_policy` (inline JSON) and `session_policy_arns` (managed policies)
narrow the role further for the session; they can only remove permissions,
never add them. With neither set, Mjolnir uses a built-in policy that allows
invoking and listing Bedrock models for Bedrock Invoke and Codex. Mantle and
Claude Platform on AWS get `CreateInference` and `CountTokens` under
`bedrock-mantle:` and `aws-external-anthropic:`, respectively. With both
Bedrock and Mantle switches set, Bedrock defaults apply. Supply a custom
session policy if the session needs both endpoints. `duration_seconds`
defaults to AWS's own default of 3600 and may be 900 up to the role's maximum
session duration; AWS rejects other values. `source_identity = true` also sets
AWS `SourceIdentity`, which the role's trust policy must allow with
`sts:SetSourceIdentity`.

The controller's AWS login (the profile's `AWS_PROFILE`, or the default) needs
`sts:AssumeRole` on the role, and the role's trust policy must name that login.
`mj doctor` assumes the role once to check this. If AWS refuses, a new session
fails to start with AWS's error and what to change. A running session keeps the
scoped credentials Mjolnir issued until they expire, and has any other AWS
credentials it holds (the host's own, from before you added the role) withdrawn;
the session's other synchronization continues and the failure is reported. You can also remove the table to return to
copying the host's credentials. A table that cannot apply to a session
has no effect there. The session starts with a notice explaining why, and
`mj doctor` warns per target. Raw local sessions read the host's own AWS files
and EC2 sessions use the instance role. A target that selects the provider
on its own, sets an AWS profile or supplies credentials gets no forwarded
credentials. A profile that supplies credentials also keeps its own identity.
The table is edited in
`config.toml`; Settings preserves it but does not yet offer a form for it.

## Codex with a custom provider

A Codex profile does not have to talk to OpenAI. Codex's own `config.toml`
decides which service it uses, and Mjolnir copies that file into the staged
profile home unchanged. Point it at another service that speaks the Responses
API and the profile runs through the same Codex bridge as any other, with no
`mj login` and no OAuth.

Write the provider into the profile home's `config.toml`. This example uses
Z.ai's GLM Coding Plan:

```toml
model = "glm-5.3"
model_provider = "zai"
model_reasoning_effort = "high"

[model_providers.zai]
name = "Z.ai coding plan"
base_url = "https://api.z.ai/api/v1"
env_key = "ZAI_API_KEY"
wire_api = "responses"
```

`wire_api` must be `responses`; Codex no longer supports the chat-completions
form. `env_key` names the environment variable that carries the API key. As
with Codex on its own, exporting that variable is enough: when the profile does
not set it, Mjolnir reads it from the environment it started with and passes it
to the session. The profile needs nothing beyond its home:

```toml
[profiles.glm]
kind = "codex"
home = "/home/me/.codex-glm"
```

The daemon only sees variables from the environment it was started in, so
export the key before running `mj`, and run `mj daemon restart` after exporting
it in a new shell. To keep the key in a file instead, put it in `secrets.toml`
beside `config.toml` and name it in the profile; an entry the profile sets
always wins over the environment:

```toml
[profiles.glm.environment]
ZAI_API_KEY = { from_secret = "ZAI_API_KEY" }
```

A profile whose key is set in neither place cannot start: its sessions are
refused with an error naming the profile, the variable and how to supply it,
and `mj doctor` reports the same. The rest of the configuration, the daemon and
every other profile keep working.

A provider may instead inline its key as `experimental_bearer_token`. Mjolnir
reads that key the same way it reads `env_key`: the profile is authenticated,
the provider's catalog is fetched with the inline key and staged, the Guardian
reviewer is stamped, and the provider can serve quota and utility work. Prefer
`env_key`, because the inline form writes the key into the profile's
`config.toml`, which is copied into every staged home and travels with the
configuration.

What changes for such a profile:

- **No login.** `mj login` reports that the profile authenticates with its API
  key and exits non-zero. The profile counts as set up as soon as its Codex
  `config.toml` exists, so `mj doctor` reports it authenticated with no
  remediation line. There is no credential file to expire, refresh, or sync into
  a running session.
- **Models come from the provider.** Before launching Codex, Mjolnir requests
  `{base_url}/models` from the session's computer or container and stages
  `models.json` beside `config.toml`. Custom CA certificate paths
  (`CODEX_CA_CERTIFICATE`, `SSL_CERT_FILE`, and `SSL_CERT_DIR`) must be
  absolute paths. During an outage the daemon can reuse a catalog fetched on
  that same target with the same profile, provider URL, API key and explicit
  proxy and CA settings. A new container starts without a cached catalog.
  Model and effort selection before launch still uses local discovery on the
  daemon host. If `config.toml` sets `model_catalog_json`, Mjolnir ignores the
  file it names and points the staged configuration at its own catalog. Your
  file is never modified. Use `models.json` to shape the catalog.
- **Guardian reviews run on the newest flash model** the catalog lists. Mjolnir
  stamps that choice on every catalog entry, so a heavyweight session model is
  not also its own reviewer. When the catalog lists no flash model, Codex reviews
  with the session model. Change the choice with
  [`guardian_review_model`](#choose-the-guardian-review-model).
- **The catalog stays in the staged home.** Like every session, the session
  runs from a staged copy of the profile home, so the generated catalog never
  lands in your own Codex directory.
- **Quota** is reported for Z.ai (`api.z.ai`) and Zhipu (`open.bigmodel.cn`)
  hosts, which publish the Coding Plan windows. A provider on any other host,
  such as DeepSeek, is usage-priced, so its profile shows `API` in the quota
  column and counts as fully available when ranking sub-agent profiles.
- **Utility inference depends on the provider.** Z.ai profiles cannot supply
  Mjolnir's own transcript compaction. DeepSeek profiles can, using their
  chat-completions endpoint; see [Durability and recovery](/durability/).

### Providers that serve a plain model list

Some providers answer `GET {base_url}/models` with Codex's own catalog format,
`{"models": [...]}`, which carries a full description of each model. Z.ai is one
of them. Most OpenAI-compatible providers instead answer with OpenAI's plain
list, `{"object": "list", "data": [{"id": "..."}]}`, which carries only model
ids. DeepSeek is one of those:

```toml
model = "deepseek-flash"
model_provider = "deepseek"
model_reasoning_effort = "high"

[model_providers.deepseek]
name = "DeepSeek"
base_url = "https://api.deepseek.com/v1"
env_key = "DEEPSEEK_API_KEY"
wire_api = "responses"
```

Mjolnir accepts both shapes. For a plain list it builds a catalog entry per id
with conservative defaults: a 128,000-token context window, the plain shell tool,
and no reasoning levels, so a session on such a model offers no effort choice
rather than offering one the provider would reject. DeepSeek V4 models
(`deepseek-v4-*`) instead get their 1,000,000-token window and compact
automatically at 800,000 tokens, the same point DeepSeek's own harness uses.

Quota reporting is separate from the catalog and covers Z.ai (`api.z.ai`) and
Zhipu (`open.bigmodel.cn`) hosts only. A profile on any other provider, such as
DeepSeek, shows `API` in the quota column, because it is usage-priced rather
than a subscription window. Sessions on it run normally.

A DeepSeek profile can also supply utility inference for Mjolnir's own work,
such as transcript compaction. It has the lowest precedence for that work and
uses the newest `deepseek-*flash*` model in the merged catalog. A Z.ai (GLM)
profile does not supply utility inference. See
[Durability and recovery](/durability/).

### Refine the catalog with your own `models.json`

Put a `models.json` in the profile home to correct or extend what the provider
advertises. It uses Codex's catalog format. Each entry is matched to the fetched
catalog by `slug`; the fields you write replace those on the fetched entry and
every other field survives. A `slug` the provider did not list is added to the
catalog. For example, to give DeepSeek's reasoning model its two effort levels:

```json
{
  "models": [
    {
      "slug": "deepseek-v4-pro",
      "supported_reasoning_levels": ["low", "high"]
    }
  ]
}
```

Mjolnir merges this file into the fetched catalog for every launch and writes
the merged result as the staged `models.json`. Your own file is never edited.
A `model_catalog_json` key in the Codex `config.toml` is ignored: the staged
configuration is pointed at Mjolnir's catalog instead, so the key never reaches
a target as a path into your own home.

### Choose the guardian review model

Set `guardian_review_model` on the profile to decide which model reviews an
escalated action:

```toml
[profiles.glm]
kind = "codex"
home = "/home/me/.codex-glm"
guardian_review_model = "glm-5.3"
```

The accepted values are:

- `newest-flash`, the default when the setting is absent: the newest flash model
  in the merged catalog reviews. Versions compare numerically, so `glm-5.10-flash`
  is newer than `glm-5.3-flash`.
- `session`: nothing is stamped, so Codex reviews with whichever model the
  session is running. This costs more and is the setting to reach for when a
  provider's small model reviews badly, for instance by denying benign actions.
- Any model slug from the merged catalog, such as `glm-5.3` above. A slug the
  catalog does not list fails the launch with an error naming the slug and the
  slugs the catalog does list, rather than quietly reviewing with something else.

The setting applies only to a Codex profile with a custom provider, because
Mjolnir generates a catalog only for those. Setting it on any other profile is a
configuration error.

## Control what Mjolnir may use your accounts for

Mjolnir also makes model calls for its own work: escalated permission reviews
(the Mjolnir guardian), handoff and compaction summaries, and project-memory
merges. Each profile opts in separately for each purpose, and every consent is
off by default:

```toml
[profiles.muse]
kind = "muse"
home = "/home/me/.config/muse"
allow_internal_guardian = true
allow_internal_compaction = true
allow_internal_utility = true
utility_model = "muse-ember-1.1"
```

- `allow_internal_guardian` lets the guardian use this profile's account for
  its escalated reviews.
- `allow_internal_compaction` lets handoff and compaction summaries use it.
  Claude profiles can opt in to CLI print-mode summaries with this flag.
- `allow_internal_utility` lets other utility work, such as project-memory
  merges, use it.

Only profiles opted in for a purpose are candidates for that purpose, and
failover stays inside that set. If no profile is opted in, the guardian uses the
session's own reviewer when available and otherwise asks you; handoff
summaries fall back to the bounded recent transcript. A profile's account is
never borrowed silently for another account's session. The first time a profile
is spent for internal work in a session, that session records a notice naming
the profile, model and purpose, and marks when the profile differs from the
session's profile. The Usage Dashboard lists those calls under **Mjolnir
internal work**, and the Quota page summarizes the last 24 hours for each
profile.

`utility_model` optionally names the exact model a profile offers to Mjolnir's
own inference. When unset, each profile family uses its newest regular small
model; for Muse this is the newest `muse-ember-*` model, never Spark or a
Contributor model unless named here. To use Spark deliberately, set for
example `utility_model = "muse-spark-1.3"`.

These settings are shown in Settings on each profile's page as **Use for
permission reviews**, **Use for handoff summaries**, **Use for other utility
work**, and **Utility model**.

## Limit the models a profile offers

Some harnesses advertise very large catalogues. OpenCode with an OpenRouter key
lists several hundred models, and they all appear in session model pickers,
sub-agent choices, review slots and Autoconfigure. OpenCode ignores its own
provider `whitelist` and `blacklist`, so Mjolnir has its own list. Set `models`
on the profile to the exact model values you want offered:

```toml
[profiles.ds8bit]
kind = "open-code"
home = "/home/me/.opencode-ds8bit"
models = ["openrouter/deepseek/deepseek-v4.1-flash-1017"]
```

`mj models --profile ds8bit --unrestricted` prints every value the profile
advertises, ignoring `models`. Without `--unrestricted`, `mj models` prints what
Mjolnir offers. A profile without `models`, or with an empty list, offers
everything it advertises. You can also edit the list in Settings, under the
profile's **Offered models**.

The profile's current model stays offered even when `models` omits it, so a
session never runs a model its picker hides. Edits to `models` take effect
without rediscovering the profile's catalogue. A Settings draft that changes
only `models` shows the saved list in its pickers until you save.

`mj doctor` warns when an enabled profile advertises more than 50 models and has
no `models` list, and gives the line to add. It also warns about entries the
profile does not advertise and about a current model outside the list. The check
reads the catalogue from a running daemon; without one, or while discovery is
still running, it reports "Not checked" and does not fail.

## Choose Claude's permission mode

On a runtime that keeps configured approvals (a bare runtime on this machine,
or on an SSH machine with `permissions = "guardian"`), Claude sessions run in
Claude Code's Auto mode by default: Claude's own classifier approves or denies
each action, without asking you. Set `claude_permission_mode` on a Claude
profile to choose another mode for its new sessions:

```toml
[profiles.claude]
kind = "claude"
home = "/home/me/.claude"
claude_permission_mode = "manual"
```

| Value | Claude Code mode | Behavior |
| --- | --- | --- |
| `auto` (default) | Auto | Claude's classifier decides each action. |
| `accept-edits` | Accept edits | File edits run; every other action asks you. |
| `manual` | Manual (`default`) | Every action that needs permission asks you. |

You can also set it in Settings, under the Claude profile's **Claude
permission mode**. Every session the profile launches selects the mode when it
opens, including when an existing session resumes, so a change applies from the
next launch on. Runtimes that allow all actions (containers, EC2 machines, and
SSH machines with `permissions = "yolo"`) always run Claude with
`bypassPermissions`, whatever this setting says. The setting applies only to a
Claude profile; setting it on any other profile is a configuration error.

## Turn off the Mjolnir guardian

On a runtime that keeps configured approvals, the
[Mjolnir guardian](/security/#the-mjolnir-guardian) answers the permission
requests that reach Mjolnir from any harness, and asks you when it cannot
decide. To answer pending requests yourself, set
`mjolnir_guardian = false` on the profile:

```toml
[profiles.opencode]
kind = "open-code"
home = "/home/me/.config/opencode"
mjolnir_guardian = false
```

The harness still asks before the same actions, and each request opens
Mjolnir's permission form. You can also turn off **Mjolnir guardian** in
Settings, on the profile's page. Every session the profile launches reads the
setting when it starts, including when an existing session resumes, so a
change applies from the next launch on. The setting is available on every
profile. The harness continues to apply its own approval rules and native
reviewer. Unconstrained runtimes bypass the Mjolnir guardian.

The top-level `[guardian].enabled` setting must also be enabled for profile
guardian reviews to run. Setting it to `false` disables the guardian globally.

## Codex profile files

Codex reads profile files beside its `config.toml`: `codex -p ds` layers
`$CODEX_HOME/ds.config.toml` over `config.toml`. Mjolnir offers each such file
as a profile of its own, so you choose it when you create a session, in the
**Profile** step or with `mj new --profile codex-ds`.

Launching `mj` detects the files. For every `<name>.config.toml` in a detected
Codex home it adds a profile named `codex-<name>` that uses the same home with
`codex_profile` set. You can also write one yourself:

```toml
[profiles.codex-ds]
kind = "codex"
home = "/home/me/.codex"
codex_profile = "ds"
```

The bridge Mjolnir runs Codex through starts `codex app-server`, which refuses
`--profile`. So Mjolnir layers the file itself the way Codex does. Tables merge
key by key at every depth, and any other value in the profile file replaces
the one in `config.toml`. The merged result is written into each session's
staged `config.toml`. Your own files are never edited.

Everything Mjolnir reads from Codex's configuration uses the merged result: the
model provider, how the profile authenticates, the provider's model catalog,
quota, and the default model. A `ds.config.toml` that switches
`model_provider` to a [custom provider](#codex-with-a-custom-provider) gets
that provider's catalog and key handling, while the plain `codex` profile keeps
its own.

The name must be ASCII letters, digits, `-` or `_`, as `codex -p` requires.
When the named file is missing or does not parse, the profile is unusable and
`mj doctor` and every launch say so. Codex itself would quietly run without the
file instead.

## Paths in a profile

A harness's own settings can allow paths beyond the project. Those paths belong
to the machine that holds the profile.

A session on a `bare` runtime on that same machine keeps them. For every other
runtime (containers, SSH machines and EC2) Mjolnir leaves them out of the
session's copy of the profile, because the same path there is missing or holds
something else. This includes paths that start with `~/` or with a variable,
such as `$HOME` or OpenCode's `{env:NAME}`. Your own file is not changed. When
the session asks for approvals, a notice names the paths that were left out;
the daemon log always lists them.

| Harness | Left out of the session's copy |
| --- | --- |
| Codex | paths in `[permissions.<name>.filesystem]`, `workspace_roots`, `writable_roots` and `unix_sockets` |
| Claude Code | `additionalDirectories`, `Read` and `Edit` rules under `allow`, and the sandbox's allowed paths and sockets |
| OpenCode | `allow` rules for `read`, `edit` and `external_directory` |
| Vibe | allowed paths of the file tools, and `vibe-path` entries of any tool |
| Antigravity | `read_file` and `write_file` rules under `allow` |
| Kimi Code | `allow` rules for its file tools |
| Grok Build | `allow` rules for its file and search tools |
| Copilot | `readwritePaths` and `enumeratePaths` of the sandbox |
| DSH | `additionalWritableRoots` of the sandbox policy, when written as plain paths |

These stay:

- Rules that deny access or ask first. Codex refuses a denial for a path the
  other machine cannot express, so Mjolnir leaves that one out.
- Paths relative to the project, `*`, and Codex's own names for places, such as
  `:workspace_roots`.
- Rules for commands, even when the command names a path.
- Copilot's `readonlyPaths`, because they also prevent writes.
- OpenCode rules whose effect comes from a variable, such as
  `"/data/*": "{env:ACCESS}"`, because they may deny access.
- Settings you pass in `[profiles.<id>.environment]`, such as
  `OPENCODE_CONFIG_CONTENT`. Every runtime gets those as you wrote them.
- Rules in a form Mjolnir does not recognize, such as a tool name written as a
  pattern, or rules inside Grok's `[[version_overrides]]`. Mjolnir recognizes
  the forms in the table, as each harness documents them, and changes nothing
  else.
- Every rule in a file Mjolnir cannot parse. The daemon log then has a warning.

A Muse or MiniMax Code profile has no setting known to allow a path.

To allow a directory on another machine, use the runtime's
[`writable_paths`](/targets/#writable-directories), if the harness supports
extra directories.

Mjolnir copies the profile when a session starts or resumes, when it moves or
switches profile, and when a parked sub-agent wakes. Restarting, upgrading or
recovering a session's worker keeps the copy it has. A session created by an
older version can therefore keep earlier path rules, next to `writable_paths`,
or folder trust, until its profile is copied again.

### Folder trust

A harness can remember that you trust a folder, so that the folder's own
settings, hooks and MCP servers take effect. That trust is also given to a path
on the machine that holds the profile, so Mjolnir leaves it out of the
session's copy in the same cases. The daemon log says how many entries were
left out.

| Harness | Left out of the session's copy |
| --- | --- |
| Codex | `trust_level = "trusted"` of each project in `config.toml` |
| Claude Code | `hasTrustDialogAccepted` and `hasClaudeMdExternalIncludesApproved` of each project in `.claude.json` |
| Copilot | `trustedFolders` in `config.json` |
| Muse | projects marked `trusted` in `trust.json` |
| Antigravity | `trustedWorkspaces` in `antigravity-cli/settings.json` |

A folder you marked `untrusted` in Codex or Muse stays so, and Claude Code's
other project data stays too, such as the MCP servers you added to a project.
Mjolnir does not copy the files where Grok Build, Kimi Code and Vibe keep trust.

No harness stops to ask whether you trust the session's project:

- Codex, Muse and Vibe treat the project as trusted. Codex does not if you
  marked that same path `untrusted`.
- Claude Code loads the project's `CLAUDE.md`, hooks and `.mcp.json`, but
  ignores the `allow` rules in the project's own settings, so it asks about
  those tools as it does about any other. It also does not read files outside
  the project that `CLAUDE.md` imports.
- Copilot loads the project's instructions and hooks, but does not start the
  MCP servers in the project's `.mcp.json`.

## Configure a profile

The minimal shape is:

```toml
[profiles.codex-work]
kind = "codex"
home = "/home/me/.codex-work"
```

Profiles are enabled by default. Set `enabled = false` to keep a profile's
configuration without allowing Mjolnir to select or probe it:

```toml
[profiles.codex-standby]
enabled = false
kind = "codex"
home = "/home/me/.codex-standby"
```

A disabled profile is omitted from new, resume, move, review, login, import,
Quota, and utility-model choices. Sessions already running under that profile
continue to operate. Re-enable it before starting new work with it.

The new-session and resume pickers also leave out a profile that is not there:
one a harness cannot start from (for example, its API key is not set), or one
whose agent is gone, meaning its home directory no longer exists and its
command is not on `PATH`. The picker names it under the list with the reason
and the fix. Mjolnir checks when the dashboard starts and each time a picker
opens, and the profile returns as soon as a check finds it again. Each check
also adds a profile for an agent installed since the configuration was
written.

Optional environment and compaction controls are useful for nonstandard target
installs:

```toml
[profiles.codex-work]
kind = "codex"
home = "/home/me/.codex-work"
context_window_bytes = 131072

[profiles.codex-work.environment]
PATH = "/opt/node/bin:/usr/local/bin:/usr/bin:/bin"
PROVIDER_SETTING = "value"
```

`home` must be non-empty; use an absolute controller-side path. Environment
keys cannot be blank or contain `=`, and the harness's own home variable cannot
be overridden there. `context_window_bytes`, when present, must be at least
32768. It is a conservative byte budget used when Mjolnir has to compact a
transcript across harnesses; it is not a model-token claim.

For the complete field and validation table, see the
[Configuration reference](/configuration/).

A Codex profile that signs in with ChatGPT never gets an API key. Mjolnir
removes `OPENAI_API_KEY`, `CODEX_API_KEY`, `CODEX_ACCESS_TOKEN` and
`OPENAI_BASE_URL` from its harness environment on every target, wherever they
were set: in the profile or target settings, in the target's shell profile, or
in a container image. Otherwise Codex could use the key in place of the login.
The worker log says when it removed one. A profile signs in with ChatGPT unless
its `config.toml` names a custom model provider or its `auth.json` records
`"auth_mode": "apikey"`. Those profiles keep the variables.

### PATH discovery

On every bare runtime, whether on this machine, an SSH machine, or an EC2
machine, each worker performs one bounded probe of the account's shell and
starts it the way a terminal does: as an interactive login shell (`zsh -l -i`
for zsh, `bash -l -i` for bash, and login `argv[0]` with `-i` for tcsh or csh).
The probe begins from a cleared environment, so
nothing the process that launched Mjolnir exported leaks into the session, but
it reads the same startup files a terminal reads. Tools that a version manager
adds to `PATH` — nvm, pyenv, asdf, mise, volta, sdkman, or Homebrew on Linux —
are therefore visible to sessions without extra configuration.

Shell aliases and shell functions are not environment variables, so they never
reach a session. An explicit `[profiles.<id>.environment]` `PATH` wins over the
probe. Agent-requested `!` shell commands are different: they intentionally run
through `bash -lc` in the session user's login environment.

Profile configuration changes take effect after the worker restarts or the
session resumes. Credential and skill reconciliation has its own live sync path
described below.

## Log in

The guided **Set up managed** flow creates a profile home under
`<config dir>/profiles/<profile-id>/<harness>`, where `<config dir>` is
`~/.config/mjolnir` on Linux or the path in `MJ_CONFIG_DIR`. These homes are
owned by Mjolnir, so its pinned harness can safely create or migrate the login
without touching an existing agent installation. The same flow is available
from first-run onboarding when no installed agent was found.

For Muse, configure `kind = "muse"` and a home ending in `muse`, for example
`home = "/home/me/.config/muse"` or `/home/me/accounts/work/muse`. Use
`kind = "muse-native"` with the same home to run Muse's own `muse acp` ACP
server instead of the external `muse-acp` bridge. Discovery
uses `$XDG_CONFIG_HOME/muse` when set. Mjolnir gives each session a private
configuration copy and stores native history under that copy's `.data/muse/`
tree, including on a bare runtime on this machine. Do not override `XDG_CONFIG_HOME` or
`XDG_DATA_HOME` in the profile environment.

For OpenCode, configure `kind = "open-code"` and a home ending in `opencode`,
for example `home = "/home/me/.config/opencode"` or
`/home/me/accounts/work/opencode`. Discovery uses `$XDG_CONFIG_HOME/opencode`
when set. OpenCode 2 keeps its logins in its database, `opencode.db`, in its
data directory: `$XDG_DATA_HOME/opencode` (or `~/.local/share/opencode`) for
your own `~/.config/opencode`, and `<home>/.data/opencode` for any other home.
That database also holds every OpenCode session, so Mjolnir reads only the
logins from it, read-only. An OpenCode 1 login in `auth.json`, in the data
directory or under `<home>/.data/opencode` where Mjolnir kept it for OpenCode
1, still reaches sessions until OpenCode 2 takes that directory over, the way
OpenCode 2's own upgrade carries it. Mjolnir gives each session a private configuration
copy with those logins, which the session imports when it starts, and keeps the
session's own database under that copy's `.data/opencode/` tree, including on
a bare runtime on this machine. A login you add, change or remove reaches
running sessions within about a minute: each one reloads its OpenCode session
once it is idle, never during a turn, and continues the same conversation.
Logins come only from the profile; one made inside a session lasts until that
session next reloads. Checkpoints keep the session database without its logins. Do
not override `XDG_CONFIG_HOME` or `XDG_DATA_HOME` in the profile environment.

OpenCode also signs in to a provider from a key in its environment, such as
`DEEPSEEK_API_KEY` or `OPENROUTER_API_KEY`, with no login at all. As with
OpenCode on its own, exporting the key is enough: when the profile does not set
it, Mjolnir reads every provider key the pinned OpenCode reads from the
environment it started with and passes it to the session, along with the
variables a provider in your `opencode.json` or `opencode.jsonc` lists under
`env` and any variable that file substitutes as `{env:NAME}`. A stored login
wins over a key for the same provider, as it does in OpenCode. Export the key
before running `mj`, and run `mj daemon restart` after exporting a new one;
`mj doctor` names the keys a profile is using.

Mjolnir copies the profile's `opencode.json` to each session unchanged and adds
its own permission rules on top, so any OpenCode setting in it applies; under
configured approvals the
[Mjolnir guardian's hook](/security/#execution-policy-is-selected-by-the-runtime)
also makes an action your rules allow ask, where it can reach outside the
workspace. For example, to set a
default model and send every OpenRouter request for it to one provider, with
no fallback to others:

```json
{
  "model": "openrouter/deepseek/deepseek-v4.1-flash-1017",
  "provider": {
    "openrouter": {
      "models": {
        "deepseek/deepseek-v4.1-flash-1017": {
          "options": {
            "provider": { "only": ["morph"], "allow_fallbacks": false }
          }
        }
      }
    }
  }
}
```

The `provider` object under `options` is OpenRouter's provider routing
preference, sent with each request. Provider names are the endpoint tags that
`https://openrouter.ai/api/v1/models/<model>/endpoints` lists, such as
`morph` for `morph/fp8`.

For DSH, configure `kind = "dsh"`, for example with
`home = "/home/me/.dsh"`. Detection accepts DeepSeek's own `dsh` CLI, its
`~/.dsh` home, or `DEEPSEEK_API_KEY` in the environment Mjolnir started with,
so a key alone is enough to be offered a profile. DSH runs BrokkAi's
[dsh-acp](https://github.com/BrokkAi/dsh-acp) 0.8.4, which serves the pinned
official DSH runtime over ACP. DSH owns model calls, the agent loop, tools,
permissions, MCP clients, session persistence, and plugins; dsh-acp owns the
ACP protocol and replay projection. It is not the DeepSeek harness earlier
releases offered as `kind = "deepseek"`; that kind still fails to load. The
profile home is DSH's own home and holds your optional `AGENTS.md` and
`skills/`. A session's staged home is `DSH_ACP_DATA_DIR`: it holds dsh-acp's
session records and, in its `dsh-home/` subdirectory, the DSH home that the
session runs with. Mjolnir stages `AGENTS.md` and `skills/` in `dsh-home/`,
where DSH reads them. An existing `AGENTS.md` must be a regular
UTF-8 file of at most 1 MiB. Mjolnir checks the staged file, including the
notes it adds for the session, and refuses to start a session whose file
breaks any of those rules. The refusal says which rule and by how much, and
`mj doctor` reports the same source file. If the profile has no `AGENTS.md`, Mjolnir looks for
`~/.dsh/AGENTS.md`. A session can start without either file. Create
`~/.dsh` when you want to keep instructions there or move
the profile; `mj doctor` reports it missing until you do. The staged file is
the selected `AGENTS.md` plus the guidance Mjolnir adds for the session, such
as notes about its environment, project memory, and sub-agent instructions.
dsh-acp does not pass a system prompt sent over ACP to the model, so this file
carries all of it. Mjolnir clears `DSH_ACP_SYSTEM_PROMPT` so a target login
shell cannot add another prompt. DSH shows the model at most 64 KiB of
instructions by default; Mjolnir raises that limit in the session's DSH home so
that the staged file arrives whole.

A session also uses your own patch of DSH's `sdk` profile, for example for a
custom model endpoint. Mjolnir reads it from `profiles/sdk/cordis.patch.yml` in
the profile home, where DSH itself keeps it. If that file does not exist or
holds only an empty list (`[]`), Mjolnir reads
`dsh-home/profiles/sdk/cordis.patch.yml` in the profile home, the only place
that releases through 3.15.0 read. DSH generates a file with an empty list when
it first runs that profile. To stop using a patch in the older place, delete it.
Mjolnir never combines the two files.
DSH requires the file to hold one YAML list, so Mjolnir refuses a profile whose
file does not, and names the file.

Some of the patch works differently in a session. Your own file is never
changed.

- DSH's `agent-instructions` plugin stays on, even if your patch sets
  `disabled: true`, because it delivers the session's instructions, project
  memory, and sub-agent roles. Your `projectRootMarkers`,
  `instructionFileCandidates`, and `localInstructionFileCandidates` apply when
  each is a plain list of names. Mjolnir sets the size limits itself and ignores
  the plugin's other settings.
- On a runtime other than a `bare` one on this machine, Mjolnir leaves out
  [paths written for this machine](#paths-in-a-profile).
- The Mjolnir guardian uses only the `llm-deepseek` and `llm-retry` entries. If
  one of them has a value that DSH computes (`!!js`), the guardian does not
  start and permission requests come to you. DSH would run that value as code,
  and a session can edit its copy of the patch.

A session does not use a `cordis.patch.yml` directly in the profile home, or
plugins that your patch adds from the profile's own files.

DSH authenticates with a DeepSeek API key, `DEEPSEEK_API_KEY`. Mjolnir uses
the first of these that holds one:

1. The key saved in DSH itself, under `refs` in `.credentials.yaml` in the
   profile home (DSH's own home, `~/.dsh` by default), as DSH's Models
   settings write it. DSH refuses that file when any other user can read it,
   so Mjolnir skips its key then, moves on to the next source, and names the
   file (`chmod 600` it) when no source has a key.
2. `DEEPSEEK_API_KEY` in the environment Mjolnir started with.
3. `DEEPSEEK_API_KEY` in `.env` in the profile home.
4. The profile's `environment`, for example from `secrets.toml`:

```toml
[profiles.dsh]
kind = "dsh"
home = "/home/me/.dsh"

[profiles.dsh.environment]
DEEPSEEK_API_KEY = { from_secret = "DEEPSEEK_API_KEY" }
```

When detection adds a DSH profile and `secrets.toml` beside `config.toml`
defines `DEEPSEEK_API_KEY`, it writes that `environment` entry for you. When no
key is exported, managed setup for DSH or MiniMax Code asks for the key, saves it
to `secrets.toml`, and writes this entry. Exporting the key is the other option
and needs no profile entry. The daemon reads it from the environment it was
started in, so export it before `mj`, or run `mj daemon restart` after exporting
it in a new shell.

The first three are the places DSH reads, so a session uses the key `dsh`
itself uses. A DeepSeek account sign-in is not an API key: dsh-acp cannot send
it, so a DSH that is signed in but holds no key is refused with that reason.

There is no interactive login, and `mj login` refuses the profile. A profile
without the key cannot start; the refused session and `mj doctor` say how to
supply it. Other dsh-acp settings can go in `environment`:
`DEEPSEEK_BASE_URL` (default `https://api.deepseek.com`), `DEEPSEEK_MODEL`
(default `deepseek-flash`), and `DSH_ACP_MODELS` (default
`deepseek-flash,deepseek-v4-pro`). Mjolnir owns `DSH_ACP_DATA_DIR` (set `home`
instead), `DSH_ACP_DSH_HOME` (native state lives under the profile home),
`DSH_ACP_SYSTEM_PROMPT` (put instructions in `AGENTS.md` in the profile home
instead), and `DSH_ACP_PERMISSION_MODE` (the target's permission mode decides
it). A profile that sets any of them in `environment` fails to load.

Run:

```console
mj login --profile codex-work
```

You can also sign in without leaving the dashboard: press `prefix+s` to open
Settings, choose **Agent Profiles**, select a profile, and choose **Sign in**. Mjolnir
hands the terminal to the same login flow and resumes the dashboard when it
finishes. The desktop app and the Web UI offer the same Agent Profiles controls:
**Detect profiles**, **Set up managed**, and **Sign in**, with the login
terminal drawn in the window. The Agent Profiles list shows each saved profile's
status beside it — `signed in`, `signed out`, `credential expired`, or the
API-key and no-login cases — so a signed-out profile is visible before a session
fails. When Mjolnir
cannot inspect a login, the row says why instead (for example, Claude Code's
macOS Keychain item). `credential expired` means the harness recorded an
access-token expiry that has passed;
some harnesses refresh it automatically on the next turn. The status is a local
credential probe, not a live provider check, so a token revoked by the provider
still reads `signed in` until a turn fails. The button is
available for profiles that already exist in the saved configuration and have no
unsaved edits; save a new or changed profile first.

When exactly one profile exists, `--profile` may be omitted. With several
profiles it is required. Mjolnir sets the selected home variable and profile
environment, installs managed harnesses under its own cache, and starts
that harness as an ACP agent. It reads the methods the bridge advertises:

| Harness | What `mj login` does |
| --- | --- |
| Codex | ACP `authenticate` for `chat-gpt` (browser) or `api-key` (environment key) |
| Claude Code | No ACP methods; runs `auth login` through the Claude CLI installed in Mjolnir's pinned harness |
| Kimi Code | Runs its advertised ACP method; falls back to `kimi login` only when the bridge cannot run |
| Grok Build | Runs `grok login` for its `grok.com` method; falls back to the CLI when the bridge cannot run |
| River Pilot | Runs the locally installed `river-acp login` through its ACP terminal method |
| Muse Code | Runs the ACP `terminal` method `muse-acp login` |
| OpenCode | Runs the pinned `opencode auth login --standalone` |
| DSH | none; `mj login` refuses the profile, which authenticates with `DEEPSEEK_API_KEY` |
| MiniMax Code | none; `mj login` refuses the profile, which authenticates with `MINIMAX_API_KEY` |
| Copilot CLI | Runs `copilot login` against the profile home; see [Copilot CLI](#copilot-cli) for where the login must be stored |

Use `--method <id>` when a bridge advertises several methods. Use `--cli` to
skip ACP and run the harness command found on `PATH`, which is the behavior of
earlier releases. A bridge that advertises no usable method falls back to the
CLI in the same pinned installation. A failure inside a chosen ACP method is
reported instead of silently trying a different flow.

For managed harnesses with an ACP login, signing in installs or reuses the
pinned harness. River Pilot uses the locally installed adapter for both ACP
login and `--cli`. Claude agent-acp advertises no login method, so Mjolnir runs
`auth login` through the Claude CLI in the pinned installation. A profile
pointed at your own OpenCode or Muse home signs in through that installed
harness's CLI instead: Mjolnir never runs the pinned binary against a login
database it does not own. A profile with its own Mjolnir-managed home gets the
pinned flow. API-key profiles, and profiles whose harness is configured for an
API key rather than a native login, have no interactive login.

On macOS, Claude Code keeps its login in one Keychain item rather than in the
home ([anthropics/claude-code#20553](https://github.com/anthropics/claude-code/issues/20553)),
so `mj login` for a Claude profile leaves `CLAUDE_CONFIG_DIR` unset there and
signs in to that one item. Every Claude profile on a Mac shares it.
Mjolnir copies the current login into a session's staged home when the session
runs in a container or on another machine, where the Keychain is unavailable.
The Keychain remains authoritative at each launch. A stored setup token takes
precedence. For a long-running container session, prefer the setup token because
the copied OAuth grant can rotate while both copies still hold the same refresh
token.

For file-backed logins, Mjolnir compares the authentication marker before
and after the command and reports whether it changed. A successful update is
reconciled into live sessions while the daemon is running. For River Pilot,
the adapter verifies sign-in against the private daemon. Mjolnir never reads
or copies the River grant.

### Claude long-lived setup token

Claude's normal OAuth grant rotates. A controller and a copied session can race
to spend the same refresh token when it expires. For long-running managed
sessions, create a non-rotating setup token:

```console
mj login --profile claude-work --setup-token
```

This runs `setup-token` through the Claude CLI in Mjolnir's pinned installation,
verifies it with `auth status`, and stores it under Mjolnir's configuration
directory at:

```text
profiles/<profile-id>/claude-oauth-token
```

New and resumed sessions receive it as `CLAUDE_CODE_OAUTH_TOKEN`. It covers
model requests, not Claude Remote Control or claude.ai connectors. Remove that
file to return the profile to its normal synced credentials. `--setup-token` is
valid only for Claude profiles; it conflicts with `--method` and `--cli`.

## What a session's staged home holds

Every session runs from a staged home that belongs to it alone. On a bare
runtime on this machine it is `workers/<session id>/profile` under Mjolnir's
data directory (`profiles/<session id>/muse` for Muse), in a container
`/var/lib/hel/profiles/<session id>`, and on an SSH machine or EC2 instance
`~/.local/share/hel/profiles/<session id>`. The harness's home variable, such as
`CODEX_HOME` or `CLAUDE_CONFIG_DIR`, points at it, on macOS as elsewhere.
Closing the session removes it.

Mjolnir does not copy an entire home directory. It copies only this allowlist
from the profile home:

| Harness | Staged home entries |
| --- | --- |
| Codex | `auth.json`, `config.toml`, `AGENTS.md`, `instructions.md`, `rules/`, `skills/` |
| Claude Code | `.claude.json`, `.credentials.json`, `settings.json`, `CLAUDE.md`, `skills/`, `plugins/` |
| Kimi Code | `credentials/`, `config.toml`, `device_id`, `AGENTS.md`, `SYSTEM.md`, `mcp.json`, `skills/`, `agents/`, `plugins/` |
| Grok Build | `auth.json`, `config.toml`, `AGENTS.md`, `agent_id`, `skills/`, `plugins/` |
| Muse Code | `auth.json`, `settings.json`, `trust.json`, `AGENTS.md`, `skills/`, `rules/` |
| OpenCode | `opencode.json`, `opencode.jsonc`, `AGENTS.md`, `skills/`, and the logins from `opencode.db`, as `.data/opencode/mjolnir-credentials.json` |
| Antigravity | `antigravity-cli/antigravity-oauth-token`, `AGENTS.md`, `skills/` |
| DSH | `AGENTS.md` and `skills/`, both under `dsh-home/` |
| MiniMax Code | `AGENTS.md`, `skills/`, and a generated `config.yaml` that reads `MINIMAX_API_KEY` |
| Copilot CLI | `config.json`, `settings.json`, `mcp-config.json`, `copilot-instructions.md`, `skills/`, `agents/` |

For personal instructions, Mjolnir first looks in the selected profile home.
If the file is missing, it copies the file from the harness's default home on
the controller. For example, a Codex profile at `~/.codex5` inherits
`~/.codex/AGENTS.md`. To opt out, create an empty `~/.codex5/AGENTS.md`.
Within each Codex home, a nonblank `AGENTS.override.md` takes precedence over
`AGENTS.md`. Mjolnir stages the winning file as `AGENTS.md`.

The filename is `CLAUDE.md` for Claude Code, `copilot-instructions.md` for
Copilot CLI, and `AGENTS.md` for other harnesses. Mjolnir adds session notes
only to the staged copy.

If a Codex profile has no `rules/` directory, Mjolnir copies the whole
`~/.codex/rules/` directory, including automatic command approvals and
restrictions. An existing profile directory takes precedence even when
empty. Muse uses the same directory policy for its user rules.
Mjolnir never merges the two rule sets. A broken profile link to a rules
directory blocks inheritance until you repair or remove the link.

The same whole-directory policy applies to custom agents (`agents/` for
Kimi and Copilot) and plugins (`plugins/` for Claude, Kimi, and Grok).
Inherited plugins can include executable code and installation state from
the default home. Create an empty directory in the selected profile to
opt out.

Credentials and settings stay specific to the selected profile. For example,
Claude uses the selected profile’s `enabledPlugins` setting to decide which
plugins to activate, even when it inherits the files.
System prompt replacements such as Kimi's `SYSTEM.md` and a Codex
`instructions.md` referenced by its configuration also stay profile-specific.

Staging follows symbolic links: a linked file or directory is copied with the
contents of its target, even when the target is outside the harness home. A link
whose target is missing is skipped with a warning, and a link back into a
directory already being copied is skipped, so a loop is copied once.

Claude Code's own `skills/synced/` and `skills/.trash/` directories, and
Codex's own `skills/.system/`, are not copied; see
[Skills synchronization](#skills-synchronization).

Mjolnir then adds its own files to the staged home:

- on localhost, the managed `mj` skill (see [Managed skills](#managed-skills));
- the session's replica of its project memory, under `projects/`;
- for a Claude session with Mjolnir sub-agents, or a Claude sub-agent, the
  `mj-agents` MCP server in `.claude.json`, and an allow rule in
  `settings.json` for each of its tools, so Claude never asks before a
  sub-agent hands back its report or a parent starts or waits for one;
- for a Codex profile with a [profile file](#codex-profile-files), that file
  merged into `config.toml`;
- for a Codex profile with a custom provider, the generated `models.json` and
  the `config.toml` line that points at it;
- for Kimi Code under configured approvals, one `permission.rules` entry in
  `config.toml` for each tool Mjolnir registers over ACP. The worker updates
  these grants when Kimi starts or restarts and removes obsolete grants;
- for Muse, the permission profile in its settings;
- for OpenCode under an unconstrained policy, the `"permission": "allow"`
  setting in `opencode.json`;
- for every OpenCode session, permission rules in `OPENCODE_CONFIG_CONTENT`
  that turn off OpenCode's `execute` tool, so the `mj-agents` tools are
  ordinary tools named `mj-agents_spawn` and so on instead of reachable only
  through scripts, and, unless the session uses OpenCode's own delegation
  (Native), its own `subagent` tool. Under configured approvals these rules
  also turn off OpenCode's tools that never
  consult its permissions. OpenCode names a tool `<server>_<tool>`, so another
  server can carry the same name as a Mjolnir tool; the worker therefore never
  approves OpenCode's requests for Mjolnir's tools itself. Under configured
  approvals the [Mjolnir guardian](/security/#the-mjolnir-guardian) reviews
  those calls by default;
- for OpenCode under configured approvals, the Mjolnir guardian's plugin in
  `OPENCODE_CONFIG_CONTENT`. Explicit OpenCode permission rules take
  precedence over the plugin's defaults, including allow rules from the
  project;
- the GitHub CLI approval in the harness's own configuration, under configured
  approvals: `rules/mj-gh.rules` for Codex, `config.toml` for Kimi Code and
  Grok Build, muse-acp's command prefixes for Muse Code, and agy's project
  grants for Antigravity. Claude Code takes `Bash(gh:*)` in the `allowedTools`
  of each session-open request, so the grant is scoped to the session and no
  settings file is edited. The worker answers OpenCode and DSH permission
  requests for a single literal `gh` invocation;
- for DSH, the staged `dsh-home/AGENTS.md` in the session's `DSH_ACP_DATA_DIR` (with
  `DSH_ACP_SYSTEM_PROMPT` cleared), and dsh-acp's `permission_mode` on every
  session open: `ask` under configured approvals, `allow` under an
  unconstrained policy;
- in a container or on an EC2 instance, a note in the instruction file
  (`AGENTS.md` or `CLAUDE.md`) that the environment is disposable.

History, caches, SSH and GPG keys, shell dotfiles, cloud configuration, editor
state, and package-registry credentials are not copied merely because they sit
under your user home. The profile home's own native history is not copied
either, and nothing Mjolnir adds is ever written to the profile home. A staged
home isolates agent state; it does not sandbox a raw local process, which runs
as your account and can read your whole home directory.

### Sessions from earlier releases

Earlier releases ran a local session of Codex, Kimi Code or Grok Build, and a
Claude Code session on macOS, from the profile home itself. Such a session that
is still open keeps running from there until it is suspended and resumed, or
moved, which stages it like any other. Until then its credentials and skills are
not synchronized.

Those sessions also left their project-memory replicas under `projects/hel-*` in
the profile home. Mjolnir does not remove them: several Mjolnir instances can
share a profile home, and one instance cannot tell another's stopped session
from an ended one. The project memory itself is kept in Mjolnir's data
directory, so you can delete a leftover `projects/hel-*` directory by hand once
its session is closed. In a Claude Code project directory, keep the session's
native transcripts.

Credential bytes travel only in direct controller-to-worker messages. They are
excluded from the durable event journal and recovery archives. Fingerprints and
freshness timestamps may appear in logs; credential contents do not.

## MCP servers

A stdio MCP server added with `mj mcp add` is available to every session, not
one harness profile. This is how a person adds a third-party server such as
Context7 or a company code index; entries put in a harness profile reach only
that harness and never Mjolnir's sub-agents or reviewers.

```sh
mj mcp add context7 -- npx -y @upstash/context7-mcp
mj mcp add linear --env-from-secret LINEAR_API_KEY -- npx -y mcp-remote https://mcp.linear.app/mcp
mj mcp list
mj mcp remove context7
```

The same list is in Settings under **Sessions › MCP Servers**, in the terminal
dashboard and the web viewer, where a server can be added, edited, or removed
and saved like any other setting. A value typed into a server's environment
variables there is stored as literal text, and the web viewer never shows a
literal value it already holds; use `mj mcp add --env-from-secret` or
`--env-from-env` to store a reference instead.

The configuration lives under `[mcp.servers.<name>]` in `config.toml`, with
`command`, optional `args`, and optional `env`. Environment entries take the
same literal, `{ from_env = "NAME" }`, and `{ from_secret = "NAME" }` forms as
a profile, so keys belong in `secrets.toml` rather than the configuration file.
Names are limited to ASCII letters, digits, `-`, and `_`; `mj-agents`,
`mj-memory`, `mj-review`, and `mj-util` are reserved for Mjolnir's servers.

Mjolnir passes a configured server to Codex, DSH, OpenCode, Grok, Muse, and
Antigravity over ACP, and writes it into the staged `.claude.json` or Kimi
`mcp.json` for those two harnesses. Sub-agents and reviewer children receive it
through the same launch configuration. New sessions pick it up automatically;
apply it to a running session with `mj restart <session>` and to a stopped one
with `mj resume <session>`. The command must exist on the session's target, so
a container or SSH session needs the server installed there.

A configured server is the person's, not Mjolnir's: Mjolnir adds no approval
rule for it. Claude and other harnesses prompt for its tools as they would for
a server in the profile, and Antigravity does not grant it. Only localhost
sessions receive the managed `mj` skill, so a container session cannot edit the
daemon's configuration; make the change from a localhost session or on the
daemon host.

## Native session history

A harness writes its own record of a session, such as a Codex rollout under
`sessions/` or a Claude Code transcript under `projects/`, into the home it runs
from. For a session Mjolnir runs, that is the session's staged home, not your
profile home, on this machine as on any other target. Mjolnir includes the
native record in the session's checkpoints and removes it with the session.

What this means:

- Your harness's own resume command, such as `codex resume` or
  `claude --resume`, does not list sessions that Mjolnir runs. Find and resume
  them through Mjolnir instead: the **Live**, **Suspended**, and **Archived**
  tabs of the session dialog (`prefix+g`), `mj resume`, or `mj history sessions`.
- The **Import** tab and `mj import` read your profile homes, so they list only
  sessions you ran outside Mjolnir.

## Credential reconciliation

The daemon reconciles every profile with its live sessions about once per
minute and may trigger an immediate pass after an authentication failure.
Every session, including one on this machine, has its own copy of the login in
its staged home. Normally the controller-side profile home is canonical and
replaces older session copies. If a rotating login becomes fresher inside a
session, that copy can become canonical and then propagate to sibling sessions.
Several sessions of one profile therefore hold copies of one rotating grant,
just as container sessions do.

Codex, Kimi Code, and Muse Code logins are refreshed ahead of expiry when
possible. For Claude, prefer the long-lived setup token above. A
reconciliation failure is surfaced rather than silently discarded.

GitHub authentication is separate from harness authentication. Mjolnir syncs
a GitHub token into live sessions on every target, including raw SSH and raw
sessions on this machine, so HTTPS Git and `gh` work without copying SSH keys.
See [Credential synchronization and
exclusion](/security/#credential-synchronization-and-exclusion) for where the
token comes from and which sessions receive one. The GitHub token is excluded
from checkpoints and archives.

## Skills synchronization

Every supported harness resolves Mjolnir-managed skills from `skills/` beneath
its home. Mjolnir treats the controller copy as authoritative and pushes it to
live sessions on the same reconciliation cycle. This direction is deliberate:
a session cannot overwrite the canonical skills tree on your machine. DSH also
loads skills from `.agents/skills` in the workspace and in the target account's
home, which Mjolnir does not manage.

For each skill name, launch and live sync use the first available entry in
this order.

1. The selected profile's `skills/` directory
2. The harness's default `skills/` directory, such as `~/.codex/skills/`
3. The shared `~/.agents/skills/` directory

Mjolnir compares skill names without regard to case. When one directory
contains several spellings, the first usable entry in filename order wins.
For example, `Review` wins over `review`. Run `mj doctor` to see which paths
conflict and which links Mjolnir cannot use. It checks each directory even
if a higher-priority entry supplies the active skill. A broken or looping
skill link leaves the next usable copy available.

A profile's copy replaces the entire skill. Other skills continue to inherit.
Removing a profile override restores the next available copy on the next sync.

Claude Code and Codex also keep skills of their own under `skills/`. Claude
Code provisions `skills/synced/` from your claude.ai account and moves skills it
removes into `skills/.trash/`. Codex writes its built-in skills into
`skills/.system/`. These names are reserved regardless of case. `mj doctor`
reports alternate spellings such as `.System` that Mjolnir skips. The harness writes them
in whatever home it runs from, including a session's home. Mjolnir does not
stage, compare, or push them, and it never replaces or removes them in a
session.

The sync reads the controller-side `skills/` the way launch staging copies it.
It follows symbolic links, leaves out a link whose target is missing, and reads
a directory that links back into itself once, so a linked skill is part of both
the staged and the synced tree. It writes only into the session's staged home,
never into your own `skills/` directory.

The whole tree travels as one gzip-compressed archive, base64-encoded, in a
single 8 MiB relay frame. The size limits apply to compressed sizes:

- **1 MiB per file, compressed** (`MAX_SKILLS_FILE_BYTES`). Mjolnir measures a
  file by compressing it on its own; a file of 1 MiB or less always fits. A
  larger file that is still over 1 MiB once compressed, or a file that cannot
  be read, is left out of the sync, and the rest of the tree still syncs. The
  daemon and each session's worker log a warning the first time they skip a
  file, with the file in its `path` field: `skills file is <size> bytes and
  compresses to <compressed> bytes, above the 1048576 byte limit; leaving it
  out of skills sync`. Later skips are logged only at debug level. Launch
  staging has no file size limit, so a new session starts with the file; the
  next push of a changed tree removes it from the session.
- **4 MiB per tree, compressed** (`MAX_SKILLS_ARCHIVE_BYTES`), counting file
  contents, paths, and a few bytes per file. Base64 makes 4 MiB about 5.3 MiB,
  which leaves room in the frame for the rest of the message.
- **64 MiB per tree, uncompressed** (`MAX_SKILLS_TREE_BYTES`). This limit
  keeps a small archive from expanding into more memory than a worker should
  use. Real skills reach the compressed limit long before it. A single file
  larger than this is left out without being read.
- **1024 files per tree** (`MAX_SKILLS_FILES`).

In practice, text compresses well, so skills with several megabytes of
Markdown, HTML, or scripts fit. For example, a 2.2 MB HTML demo page compresses
to about 300 KB. A checked-in binary, such as an image, an archive, or a model
file, hardly compresses at all, so one over 1 MiB is still left out.

Directories a harness keeps for itself do not count toward these limits. A
tree over either per-tree size limit, or with more than 1024 files, is not
trimmed: reconciliation fails for every session of that profile, credential
sync included, until the tree is back within the limits.

A session whose worker comes from a release before compressed archives (relay
protocol 23) reads only the uncompressed format. Until that worker is replaced
at the session's next quiet point after the upgrade, Mjolnir sends it the tree
uncompressed, with the limits counting raw sizes: 1 MiB per file and 4 MiB per
tree. A file over 1 MiB is left out of that session, and the daemon's warning
says it is `above the 1048576 byte limit of an uncompressed skills archive`.

### Managed skills

Mjolnir installs the `mj` skill into localhost sessions. You can ask the model
to "configure mj with ..."; the skill explains editing your Mjolnir
configuration and includes the [configuration reference](/configuration/).
It also teaches session orchestration through the `mj` CLI. Localhost agents
receive the owning daemon's configuration and data paths so their commands
address the same Mjolnir instance.

Container, SSH, and EC2 sessions do not receive this host CLI skill. Their
delegation and session-history MCP tools carry their own instructions. Launch
staging and ongoing skills reconciliation both enforce this distinction,
including removing an older copy from an isolated session. The `skills/mj/`
directory is reserved: localhost sessions receive the managed copy and isolated
sessions omit it, even if the profile contains a user copy. Your own `skills/`
directory is left alone.

Session recall is provided by the `mj-memory` MCP server:
`list_sessions`, `search_history`, `read_session`, `list_actions` and `summarize_actions`. They query the controller's
session index on local, container, and SSH targets without installing `sw` or
copying the index to the target. `read_session` returns the session's title,
tool, project, start and end times, and message count with each page. It reads
backward with `tail`, filters `role="dialogue"` (user and assistant
turns without tool summaries; `search_history` accepts it too), skims long
transcripts with `max_message_chars`, and accepts `"self"` for the calling
session. A sub-agent's `"self"` names its parent session and report directory,
because sub-agent transcripts are not indexed. Claude receives these history tools and keeps
native project notes. Other harnesses read and write their session's project
memory replica with their own file tools. Applicable history tools are
registered again when a session resumes.

History reads are bounded and include continuation information. The index can
lag active sessions, and older transcripts may lack timestamps or tool output.
Queries require a connected controller and time out after 60 seconds. Local
project-memory files remain usable while a history query waits. History tools
never resume or restore old sessions.
User-supplied `recall` and `provenance` skills are preserved.

The destination tree is replaced atomically. Removing the controller-side
`skills/` directory therefore removes the synced tree on the next successful
reconciliation. Other allowlisted directories such as harness plugins are
staged when a session is created but are not part of this continuous skills
sync.

## Harness runtimes

Mjolnir talks to harnesses through the Agent Client Protocol (ACP). The
published agent image already carries the supported bridge stack. Container
targets use that target-provided runtime.

Local-bare, raw SSH, and EC2 workers instead install the exact versions pinned by the
Mjolnir release into `$XDG_CACHE_HOME/mjolnir/harnesses`, or
`$HOME/.cache/mjolnir/harnesses` when `XDG_CACHE_HOME` is unset. They launch
only the resulting absolute path—never an arbitrary compatible executable from
`PATH`. DSH is the exception and is never installed; see below.

For Codex, Claude, and Muse, Mjolnir uses Node.js 22 or newer with npm and npx
when the session `PATH` already provides that stack. DSH's npx fallback needs
Node.js 24.9 or newer. Otherwise Mjolnir downloads the pinned Node.js 24.24.0
distribution with its internal HTTPS client, verifies its published SHA-256
checksum, and installs it under `$XDG_CACHE_HOME/mjolnir/node` (or
`$HOME/.cache/mjolnir/node`). The managed `bin` directory is prepended for the
harness and its child processes. A target that mirrors the Node.js distribution
can set `NODEJS_ORG_MIRROR` (or the compatible `NVM_NODEJS_ORG_MIRROR`) to an
HTTPS base URL; Mjolnir still checks the pinned digest.

Kimi Code and Grok Build install from their direct per-platform release
artifacts, with pinned SHA-256 checksums. Mjolnir launches the pinned
`muse-acp` adapter through npx and downloads the pinned native Muse binary,
verifying its SHA-256 checksum. Linux and macOS, on x86-64 and ARM64, are
supported. The native Muse binary retains its own upstream terms.
OpenCode downloads the pinned OpenCode 2 package for the platform from npm
(`@opencode/cli-<platform>`), the same package OpenCode's own installer fetches,
and verifies it in-process. Linux and macOS, on x86-64 and ARM64, are supported.
The pinned installation disables OpenCode's self-update so a running session
never replaces its own binary.
Mjolnir manages `@brokkai/dsh-acp@0.8.4` in its harness cache and bakes it into
session images. A compatible `dsh-acp` already on the target's `PATH` may be
reused; otherwise Mjolnir installs the pinned package. It needs Node.js 24.9 or
newer. Mjolnir reuses a compatible system Node.js or supplies its managed Node.js
24.24.0 when needed. The npm package bundles the native bridge and pinned DSH
runtime. Linux and macOS, on x86-64 and ARM64, are supported. Linux needs glibc
2.34 or newer, so musl distributions such as Alpine cannot run it.
Mjolnir reports a missing prerequisite and leaves the existing worker alone; it
does not invoke sudo or a system package manager.

Installs are content-addressed and shared across sessions for the same remote
user. A cache hit performs only local manifest and executable checks. Upgrades
prepare a new version before replacing a quiet worker. Old versions remain
leased for the complete ACP process lifetime—including busy turns that last
hours—and are garbage-collected only after the final user exits. For custom
container images, see [Custom images](/custom-images/).

## Profiles pane

The dashboard asks every configured profile for current capacity and refreshes
profiles independently, so a slow provider does not delay the others. Press
`prefix+shift+r` to refresh Targets and Profiles immediately.

The pane's title, `Profiles ▾`, opens a small menu. Click it, or press `.`
while the pane has focus. **Refresh** runs the same refresh as
`prefix+shift+r`, and **Settings…** opens the Agent Profiles page of Settings.

| Harness | Quota source shown by Mjolnir |
| --- | --- |
| Codex | Provider usage windows and reset times. For a custom provider, the provider's own windows when it publishes them. |
| Claude Code | Five-hour and weekly subscription windows when reported. |
| Kimi Code | Usage windows returned by the configured Kimi service. |
| Grok Build | The harness's ACP billing extension. |
| Muse Code | Native subscription usage windows and reset times, when reported. The daemon refreshes the Muse login itself, so the reading does not depend on Muse having run. |
| OpenCode | No published quota endpoint; the profile shows an unavailable reading. |
| DSH | No quota endpoint; DeepSeek bills by usage, so the profile shows `API`. |
| MiniMax Code | M Plan usage windows, read with the profile's `MINIMAX_API_KEY`. |
| Copilot CLI | Not read yet; the profile shows an unavailable reading. |

`mj quota` prints the same readings in the shell (`--refresh` probes again; `--json` for scripts). When a session stops because its profile ran out, Mjolnir works out the reset time and resumes the session then, unless Jev is off ([Sessions](/sessions/)). You can also move the session to another profile with quota left.

A Codex profile on a provider that publishes no quota endpoint, and a DSH
profile, show `API` instead of a window, because they are usage-priced. An
unavailable reading is displayed as an error for that profile; it does not make the profile
disappear. Quota is advisory rather than an admission-control scheduler. Session creation remains your decision.

Mjolnir may use a currently available non-Claude profile for internal utility
work such as transcript compaction when appropriate. It does not silently move
the primary coding session to another profile.

## Muse adapters

Muse Code can run through either ACP adapter, so the two can be compared on
the same account and machine:

```toml
[profiles.muse-bridge]
kind = "muse"
home = "/home/me/.config/muse"

[profiles.muse-native]
kind = "muse-native"
home = "/home/me/.config/muse"
```

Both kinds read the same `auth.json`, `settings.json`, `trust.json`,
`AGENTS.md`, skills, and `.data/muse` session history, so the same native
session files are available to either profile. Automatic detection adds only
the `muse` profile because both kinds run the same `muse` executable. Add a
`muse-native` profile explicitly.

A `muse-native` session starts `muse acp --trust-workspace`, so project
`AGENTS.md` and rules load. Mjolnir writes its own session instructions into
the staged home's `AGENTS.md`, which Muse reads as user rules. On a target that
keeps configured approvals the session uses Muse's own mode and approval
judge. On an isolated target Mjolnir selects the `allowAll` mode and starts
the host with `--disable-sandbox`, so no approval or sandbox remains; this
adapter takes additional workspace roots over ACP.

## Harness limitations

Muse supports streamed chat and tools, images, model and effort selectors,
approval questions, cancellation, and native resume. `/plan` and `/implement`
switch muse-acp's Plan mode, which moves the session to a Muse host that cannot
write files or run shell commands; plan approval arrives as chat text rather
than a choice dialog.

Muse decides a session's permission profile from its settings file, so
Mjolnir writes it into the staged Muse settings. With guardian approvals it
stages `:ask-me`, keeps Muse's sandbox on (removing `--disable-sandbox` from a
profile's `MUSE_SERVE_ARGS`), selects `promptUnmatched`
approvals, and turns on muse-acp's auto-review for every session: a second,
read-only Muse model reviews each approval request with a Codex-style safety
policy, and a failed or unusable review denies the action. Muse's own
`:auto-review` profile is never staged, because `muse serve` refuses it.
Unconstrained sessions stage `:ask-me` as well, but select `allowAll`
approvals with auto-review off and disable only the sandbox
(`--disable-sandbox`), so they run without permission checks like OpenCode.

The `muse` adapter accepts one workspace root, without attached directories.
`muse-native` takes additional workspace roots over ACP. Native import and
checkpoint restore can relocate the Muse workspace while retaining the session
identity. Archives include the selected session and its child streams, not
other sessions or credentials. External Muse sessions normally come from
`~/.local/share/muse/sessions` (`XDG_DATA_HOME/muse/sessions` when set); mj
restores them into the destination profile’s isolated data directory.

Unconstrained Muse reads and writes its session's project-memory files
directly because its sandbox is disabled; with guardian approvals, writes
outside the workspace go to auto-review. It receives Mjolnir's session-history and review MCP tools
through muse-acp 0.8.0 or newer with Muse Code 1.3.0 or newer. Mjolnir
prepares these tools on demand on managed targets and in daemon containers.
A session whose Muse runtime does not accept MCP servers, such as one in a
container created from an older image, continues without those tools and says
so; suspend and resume it once the image has updated. A Muse reviewer needs its review MCP tools, so it does not start
without them. Muse Spark can also supply utility inference for cross-harness
handoffs; see
[Durability and recovery](/durability/).

- Kimi Code, OpenCode, DSH, and Copilot CLI have no guardian approval mode
  of their own; on raw targets the
  [Mjolnir guardian](/security/#the-mjolnir-guardian) reviews their tool
  requests. It is not a sandbox, so prefer an isolated
  [container target](/containers/) or EC2 for untrusted work.
- OpenCode talks to third-party providers through its own gateway, so it
  publishes no quota endpoint and its profile shows quota as unavailable. It
  reads permission rules from `opencode.json`; under configured approvals the
  Mjolnir guardian's hook also applies. Mjolnir indexes and imports sessions
  from OpenCode's SQLite database; a legacy JSON session can be imported only
  after OpenCode migrates it to SQLite. OpenCode never serves Mjolnir's
  delegation or utility inference.
- DSH has no sandbox: commands run directly on the host, and only its file
  tools are confined to the workspace roots. Under configured approvals
  Mjolnir selects dsh-acp's `permission_mode` `ask` on every session open, so
  every write, command, and MCP tool call asks for permission, except calls to
  Mjolnir's own `mj-agents` and `mj-memory` tools, which the worker approves
  without asking, as Claude and Codex sessions do; an unconstrained policy
  selects `allow`. The Plan toggle switches dsh-acp to its
  `plan` mode and back to its `agent` mode. DSH accepts multiple workspace
  roots and attached directories. Checkpoints keep the session's
  `sessions/<id>.json`, and a restore at a different workspace path rewrites
  the record's working directory so the session resumes. DSH native histories
  and dsh-acp session records are searchable, and dsh-acp records can be
  imported. DSH CLI store records are not importable. A DSH session can use
  Mjolnir's sub-agents, and a DSH profile can run them: it reads the delegation policy
  from its staged `AGENTS.md` and receives the `mj-agents` tools over ACP.
  DSH also has sub-agents of its own, so Native is offered. Mjolnir stages a
  DSH home patch that omits DSH's native delegation plugins unless the session
  keeps Native, so a Mjolnir child cannot mistake itself for DSH's root agent.
  It serves DeepSeek-family
  utility inference with its flash model only when its base URL is DeepSeek's
  own `api.deepseek.com` and its key is set.
- A custom bridge must speak the ACP version and features Mjolnir expects.
- A profile home is account-scoped. Do not point two profiles at the same home
  and expect them to represent different accounts.
- Profile `environment` is stored as plain text in `config.toml`; do not use it
  as a general secret store.

Continue with [Session lifecycle](/sessions/) to see how profile, model, effort,
plan mode, and resume choices interact.

Aggregate `mj models` output groups choices by harness and displays `<model> [<Harness>]`; JSON includes `harness` and `harness_name`. Sub-agent and reviewer configuration choices can specify an optional `harness` to select that harness for the model.
