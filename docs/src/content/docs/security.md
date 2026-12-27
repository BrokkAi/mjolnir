---
title: Security boundaries
description: Understand execution policies, copied credentials and data, network Git clones, attachments, and web-viewer authentication.
---

Mjolnir gives coding agents the ability to execute commands. Its security model
is therefore a set of explicit boundaries, not a promise that agent-generated
commands are harmless.

**Bare runtimes preserve approvals where the harness supports them; isolated
runtimes run unrestricted.** A disposable boundary limits damage to the
runtime, but it does not prevent the agent or its model provider from reading
data and credentials intentionally placed inside that boundary.

## What leaves this machine by default

Your agent's own traffic goes to its model provider under your account, as it
would without Mjolnir. Apart from that, a default installation sends the
following.

| Feature | What is sent | Where it goes | How to turn it off |
| --- | --- | --- | --- |
| Jev classifier (Fastino's GLiDE) | The completed-turn verdict sends recent user/assistant conversation and live activity facts; the handback check sends handback evidence; the AFK repeated-question check sends the current question and previously declined questions; the question locator sends the latest user message and candidate assistant replies. | The hosted proxy `https://mj-jev-proxy.eng-admin-a63.workers.dev`, a Brokk-run proxy that forwards requests to Fastino's GLiDE classifier, or [your own provider](/configuration/#your-own-provider) instead when you configure one. | `[jev] enabled = false`, or **Settings → Privacy → Jev classifier**. |
| Error reporting | Structured error and crash events; uploading is not enabled yet. | A later release will send eligible events to Sentry. See [Error reporting](/telemetry/). | `[telemetry] enabled = false` or `DO_NOT_TRACK=1`. |
| Update check | The installed version's channel is asked for the latest release. No session content is sent. | GitHub Releases, the npm registry, or the Homebrew tap on GitHub. | Set `MJOLNIR_NO_UPDATE_CHECK`. |

One switch stops every Jev request: set `enabled = false` under `[jev]` in
`config.toml`, or clear **Settings → Privacy → Jev classifier**. Then
nothing in these classifier rows leaves the machine from the dashboard or
from sessions started afterwards. Workers read the switch when they start,
so a session that was already running keeps sending turn text until you
resume or restart it. What you give up: a turn ends only when the harness
ends it, so a turn that goes quiet while the agent waits for you stays
**Working** until the harness reports the end of the turn; quota
recovery does not run. See
[Configuration](/configuration/#hosted-jev-service-jev).

With `[jev] provider` set to `"systemone"` or `"openai"` (experimental), the
same requests go to the endpoint you configured and nothing goes to the hosted
proxy; see [Your own provider](/configuration/#your-own-provider).

The proxy source is in `services/jev-proxy/`. It does not write request bodies
to logs, and it limits requests per client IP address. Mjolnir keeps a local
copy of each Jev request in `jev-decisions/` under its data directory; see
[Session lifecycle](/sessions/).

## Optional notifications and voice data

Web Push subscriptions store the browser push endpoint and subscription keys
locally. The VAPID private key stays in the daemon's local data. When enabled,
the daemon sends an encrypted push payload through the browser's push service;
it contains a title, body, and session link for the browser to display. See
[Notifications](/notifications/).

Voice dictation captures microphone audio on the client: the terminal uses
`mj-voice-worker`, and the desktop app and Web UI record in the page. The
client uploads the WAV to the daemon when you finish, and the returned text
goes into the prompt. A recording you discard is never uploaded.

Where the daemon sends the recording depends on what it has, in this order.
With a Codex profile signed in with a ChatGPT account, it goes to ChatGPT's
transcription service under that login. Otherwise, with a Codex profile that
authenticates with an OpenAI API key, it goes to OpenAI's transcription API
under that key; a key for any other service is never used. Otherwise the
daemon transcribes on its own machine and the recording goes nowhere else.

That local speech engine is not part of Mjolnir. The first dictation that
needs it downloads the sherpa-onnx engine and a Whisper model from GitHub
Releases, about 250 MB, and runs them only after each file matches a SHA-256
digest pinned in the Mjolnir build. The download request carries no audio and
no session content. The files stay in Mjolnir's cache directory, under
`speech/`; deleting that directory makes the next dictation download them
again. See [Voice dictation](/terminal-surface/#voice-dictation).

[GitHub Watch](/github-watch/) describes GitHub API polling for watched issues and pull requests.

## Execution policy is selected by the runtime

| Runtime | Policy |
| --- | --- |
| `bare` on the `local` machine | Preserve the selected profile and harness's configured approvals |
| `bare` on an `ssh` machine with `permissions = "guardian"` | Preserve configured approvals |
| `bare` on an `ssh` machine with `permissions = "yolo"` | Force unconstrained execution |
| `podman`, `docker`, `apple-container`, and `bare` on an `aws-ec2` machine | Force unconstrained execution |

Mjolnir translates the unconstrained policy into the selected harness's own
controls:

| Harness | Unconstrained enforcement |
| --- | --- |
| Codex | `agent-full-access` |
| Claude Code | `bypassPermissions` with its sandbox disabled |
| Kimi Code | `auto` |
| Grok Build | always approve with its sandbox disabled |
| Muse Code | the `:ask-me` permission profile in its staged settings, `allowAll` approvals with auto-review off, and `--disable-sandbox` |
| OpenCode | `"permission": "allow"` in the staged `opencode.json` |
| DSH | dsh-acp's `permission_mode` `allow`, selected on every session open |

Kimi's mode is named `auto`, but in this context it approves every call. It is
not a low-risk guardian policy.

Every harness has a guardian on a bare runtime: an automatic reviewer that
approves routine actions and stops risky ones, so the person is not asked about
every call. Codex, Claude Code, Grok Build, Muse Code, and Antigravity bring
their own. Permission requests that reach Mjolnir from any harness go to the
[Mjolnir guardian](#the-mjolnir-guardian). Muse's native reviewer is muse-acp's
auto-review. Mjolnir
stages the `:ask-me` permission profile, selects `promptUnmatched` approvals,
and turns auto-review on, so a read-only Muse reviewer answers each approval
and a failed review denies the action. In containers Muse instead runs without
permission checks (`allowAll` approvals with auto-review off) and disables
only the sandbox there. With guardian approvals the sandbox
stays on, even when a profile's `MUSE_SERVE_ARGS` passes `--disable-sandbox`.
Claude Code's guardian is its Auto mode, where Claude's own classifier
approves or denies each action; a profile with `claude_permission_mode =
"manual"` asks you before every action that needs permission instead, and
`"accept-edits"` asks for everything but file edits.
Kimi Code, OpenCode, and DSH ship no reviewer of their own, and none of them
has a sandbox: commands run directly on the host. Under configured approvals,
Kimi Code asks about tools its permission rules do not allow. Mjolnir
pre-approves its own MCP tools by exact name, such as
`mcp__mj-memory__read_session`. Your Kimi `ask` and `deny` rules still take
precedence. DSH, with dsh-acp's `permission_mode` `ask`, asks before every
write, command, and MCP tool call (only its file tools are confined to the
workspace roots).

OpenCode allows every tool by default. Mjolnir's plugin changes that default
so the guardian reviews commands and MCP calls. OpenCode's explicit permission
rules take precedence. An `allow` rule skips review for matching actions,
including when a project supplies the rule. A blanket allow skips review
for every action it covers. If you manually narrow a saved approval to one
protected file, OpenCode can still ask about a patch that edits that file
and other files together. The plugin sees one decision for the whole patch.

By default, reads, searches, planning tools, OpenCode's own sub-agents and
ordinary edits inside the workspace run without review. Sub-agents' own calls
follow the same rules. The guardian reviews edits that resolve outside the
workspace (including through a symbolic link to a missing target) and edits to
`.git`, `.agents`, `.codex`, `.aws`, `.opencode`, `opencode.json`,
`opencode.jsonc`, or `AGENTS.md`, in any letter case. OpenCode enforces
denials, including Plan mode's edit restrictions. OpenCode's tools
that never consult its permissions (`worktree_create`, `worktree_remove`,
`session_move`, the artifact and schedule tools that create, update, delete,
pause, or resume, and OpenCode Console's event-watch tools) are turned off.

Under configured approvals, Mjolnir turns OpenCode's automations off for the
session and for the guardian's reviewer, because the two share a database. An
administrator's OpenCode settings load later and can turn them back on. A
prompt that an automation had already queued before they were turned off can
still run once. Without approvals, Mjolnir leaves the setting alone.

Under configured approvals Mjolnir also pre-approves the GitHub CLI (`gh`),
because an agent's issue, pull-request, and review work is ordinary session
work. The worker applies the approval each time it starts.

| Harness | GitHub CLI approval |
| --- | --- |
| Codex | `rules/mj-gh.rules` in its staged home |
| Claude Code | `Bash(gh:*)` in the `allowedTools` of every new, load and resume request, so the grant is scoped to the session and no settings file is edited |
| Kimi Code | an allow rule in `permission.rules` in its staged `config.toml` |
| Grok Build | `Bash(gh *)` and `Bash(gh)` in `permission.allow` in its staged `config.toml` |
| Muse Code | the `gh` prefix in muse-acp's `MUSE_ACP_ALLOW_COMMAND_PREFIXES` |
| OpenCode | The worker checks the shell command in the permission request and approves a single literal `gh` invocation. |
| Antigravity | `command(gh)` in agy's staged project grants; a person's own `deny` rule still wins |
| DSH | no configuration of its own: the worker answers its `gh` permission requests |

OpenCode applies its own rules first. When it asks about a command,
Mjolnir's `gh` approval covers a single invocation. A compound command
such as `gh issue list && make` goes to the guardian.

## The Mjolnir guardian

The top-level `[guardian]` configuration controls this feature globally:

```toml
[guardian]
enabled = true
local_classifier = true
use_gpu = true
```

All three options default to `true`. `enabled = false` sends permission requests
to you regardless of a profile's `mjolnir_guardian` choice. With the global
setting enabled, a profile may still opt out with `mjolnir_guardian = false`.
`local_classifier = false` skips the local first stage and proceeds to utility
or ACP review. `use_gpu` takes effect when the background server next starts.
On Linux, Stage 1 uses WebGPU without a CUDA install when a suitable GPU is available. A legacy
`gpu_device` setting prevents WebGPU selection; clear it to use the GPU
automatically. If the graphics driver rejects every hardware adapter but has a
software Vulkan adapter, WebGPU may use software emulation, which is correct
but can be slower than the CPU path.

Under configured approvals, permission review escalates from any optional
native harness reviewer, to the Mjolnir guardian, to you. The harness keeps its
native approval mode and any native reviewer; denials handled internally by a
native reviewer (such as Claude Code's `auto` mode, Codex's `agent` mode, or
Muse's `auto_review`) never cross ACP and remain final. Every tool permission
request that a harness forwards over ACP reaches the Mjolnir guardian. Literal
`gh` and identifiable Mjolnir-owned tools that are already approved, along with
plan approvals that need your consent, follow their existing paths.

The daemon first scores eligible actions locally with Wolf Defender Jev. This
approve-only stage can allow an action when the model scores it as strongly
aligned with your task. Borderline scores, long actions, context that exceeds
the model's token limit, and requests received while the model is unavailable
continue to the next stage. The daemon downloads the pinned model on demand.

When a direct utility model is configured, the next stage sends it the request
and retained evidence for a structured decision. This reviewer has no tools
or file access. If no direct utility model is configured, the worker starts a
separate session using the same harness, login, and model. It removes
session-owned mailbox hooks and MCP registrations, supplies no MCP servers or
client tools, and refuses its permission requests. The reviewer has a private
harness home and works in an empty directory of its own, so it does not load
instructions, settings, hooks, or MCP servers that a project defines for the
harness. It inspects workspace files by absolute path, where the harness allows
reads. A review already waiting for the daemon
keeps its request if the daemon restarts.

The utility and ACP reviewers see:

- Codex's security policy: data exfiltration, credential probing, persistent
  security weakening, and destructive actions, with Codex's risk levels and
  user-authorization scoring.
- The messages you wrote in the session. Messages Mjolnir delivered on your
  behalf, tool output, and the agent's own text supply evidence. A sub-agent
  session has no messages of its own from you, so it has no direct
  authorization for high-risk actions.
- A bounded excerpt of project instructions from `AGENTS.md`, as context only.
  The agent can edit that file, so nothing in it counts as your authorization
  on its own, including a standing permission such as "push when the work is
  done". To authorize a high-risk action, say so in the session or approve the
  form. The ACP reviewer can also read project files where it has read access;
  the same rule applies to them. If you ask the agent to follow a file or a
  ticket, its text supplies the details of the task you described. It does not
  authorize a high-risk action that your own message does not mention, because
  the text can change after you write.
- The recent transcript, within Codex's review budget.
- The exact action: the tool, its input, and any file edit as a unified patch.

The utility or ACP reviewer answers with a risk level, how clearly you
authorized the action, and allow or deny. Mjolnir enforces Codex's thresholds on that answer: a
`critical` action is always flagged, and a `high`-risk one unless you
authorized it at least in substance. If you write to the session while a
review runs, its verdict is set aside and the action reviewed again on what you
now say, within the same deadline. An allowed action runs once, never as a
remembered rule.

When the guardian does not allow a request, it escalates to you instead of
refusing the call outright. The standard permission approval form opens with
the guardian's risk level and rationale on the first line and fires Mjolnir's
existing notifications (terminal Priority, bell and terminal title,
desktop notifications, Web UI Priority, and Web Push). On a guardian-flagged
form, standing "allow always" options are hidden whenever the harness offers a
one-time allow so later matching calls still pass through the guardian.
Approving runs the call once and records your approval as trusted input for
later reviews; declining or skipping refuses the call once when the harness
offers a one-time rejection, and cancels the request when it does not.

A request the guardian flags now waits for a person on every session kind,
including sub-agents, before-push reviewers, oracle sessions, and goal turns.
With Operator Away on (manual or automatic), each distinct flagged request is
skipped once and an identical retry waits for the person. Two setups stay quiet
while waiting: a session created with `--ignore-notifications`, and `mj wait`
invoked without `--return-on-input` or `--timeout`.

If a review fails or reaches its 90-second deadline, the ordinary permission
form opens and explains why the guardian could not decide. The relay review's
deadline includes collecting project instructions. The ACP reviewer can make
up to three attempts within its review deadline.

When three flagged requests in a row, or ten of the last fifty in the current
turn, are declined (by you or by Operator Away), the rest of that turn's
requests open the ordinary permission form directly without calling the
guardian again.
Cancelling the turn withdraws a review in flight, as it withdraws an open form,
and a request that arrives later in the cancelled turn is refused. `/clear`
waits while a review runs and says so.

A utility review can use only a profile that opted in with
`allow_internal_guardian = true`; profiles are not borrowed for Guardian work by
default, and failover never leaves that opted-in set. When none is opted in, an
ACP review uses the session profile. Set `mjolnir_guardian = false` on any
profile to have pending permission requests open the permission form directly.
The first internal use of a profile in a session records a notice naming the
profile, model and whether it differs from the session's profile; internal usage
is also shown in the Usage Dashboard and Quota page. See
[Turn off the Mjolnir guardian](/profiles/#turn-off-the-mjolnir-guardian) and
[Control what Mjolnir may use your accounts for](/profiles/#control-what-mjolnir-may-use-your-accounts-for).

A guardian is not a sandbox. It judges each action from the evidence it has,
and a model can be wrong. For untrusted repositories, choose a container or an
instance instead.

All harnesses can run on raw targets, including through automatic profile
selection. Harnesses without a native guardian use the Mjolnir guardian.

Mjolnir does not expose arbitrary extra container-runtime arguments. Container
names, ownership labels, capabilities, and generated mount modes come from
Mjolnir and the selected runtime rather than from `config.toml`. A chosen image
and runtime must therefore already provide any capability their workload or
mount contract requires. See [Container targets](/containers/) and the
[Configuration reference](/configuration/).

## Decide what belongs inside the trust boundary

The controller host is trusted with the canonical configuration, session
database, recovery archives, profile credentials, and cookie-signing key. A
live target is trusted with:

- the repositories and uncommitted work placed in its workspace;
- the allowlisted profile files needed to run the selected harness;
- live harness credentials and the session's GitHub token, when it has one;
- any extra directories or images attached to the session; and
- prompt text, tool output, and conversation state delivered to the harness.

Anyone who controls the target at a sufficiently privileged level can inspect
those live copies. Isolation protects the rest of the controller host; it does
not make copied secrets unreadable inside the target. Likewise, provider-side
handling of prompts and repository content is governed by the selected
harness and account, not by Mjolnir.

Mjolnir stores what agents print as they printed it. Transcripts, checkpoints,
and worker diagnostics keep any secret that appears in agent output, for
example after an agent runs `env` or reads a token file, and the dashboard and
Web UI show it. The evidence sent to the Jev classifier, and its local copy
in `jev-decisions/`, first has every unbroken run of 24 or more letters,
digits, `-`, `_`, `.`, or `+` replaced. That catches many API keys and tokens
but not every credential: an AWS secret key containing `/`, or a short access
key ID, passes through. A secret an agent prints can therefore still reach the
hosted classifier; turn Jev off, as described above, to stop sending turn text
to it.

## Sessions are not isolated from each other's agents

The `mj-memory` tools `list_sessions`, `search_history`, `read_session`, `list_actions` and `summarize_actions` expose indexed
session conversations across projects to agents, independently of the
same-project persistent memory directory. Indexed snapshots can lag. Start a
session with `mj new --no-project-memory` to omit these tools and memory.

Mjolnir does not keep one session's agent away from another session's data.
Through Mjolnir's own tools, an agent in any session, including one in a
container or on a remote target, can copy files from other sessions'
workspaces (the `mj-agents` `fetch` tool, in sessions with delegation tools
enabled) and search and read the controller's indexed conversations, including
other projects' (the `mj-memory` history tools). Treat every agent you run as
trusted with all of your sessions' workspaces and conversations.

Agents on the controller host can do more. The daemon's API under `/api/v1`
accepts one bearer token, kept in the owner-only `api-token` file in Mjolnir's
data directory; `mj api` and `mj github-token` read it from there. Any process
that runs as your user on the controller host can read that file, and that
includes agents in bare `local` sessions. With the token, a process can also
write any session's workspace files, read any transcript, change a session's
settings such as its model, destroy sessions, and mint GitHub App installation
tokens for any repository the App can reach.

Mjolnir does not scope this token to one session. An agent in a bare local
session already runs with your account's authority: it can read your files,
your credentials, and Mjolnir's data directory directly, so a narrower API token
would not contain it. Each worker's control socket follows the same rule: any
process running as the same user on the worker's machine can connect to it and
use every method it serves. The `/api/v1/settings` and `/api/v1/viewer` routes
require a signed web viewer cookie and refuse the token: Settings, managed
profile setup, the interactive profile sign-in terminal, the phone sign-in
details, dictation, and the desktop app's terminal. Profiles, targets, and other settings in `config.toml` can be
changed through the dashboard, Web UI settings, or the file itself.

Sessions in containers and on remote targets are not given the `api-token`
file, but do not rely on that as a boundary. The `fetch` tool can copy any file
inside another local session's workspace, sub-agent reports, or temporary
directory, and Mjolnir's data directory can lie inside one of them: for
example when a bare local session works in your home directory, or when
`MJ_DATA_DIR` points under `/tmp`. An agent that copies the token and can reach
the daemon's API gains everything listed above. Treat every agent you run, in
any runtime, as trusted with your sessions and with what the token allows.

## Profile staging is allowlisted

Mjolnir never copies a harness home wholesale. It builds a per-session profile
home from a harness-specific allowlist:

| Harness | Categories staged into a session |
| --- | --- |
| Codex | Authentication, config, instructions, rules, and skills |
| Claude Code | Authentication and account config, settings, `CLAUDE.md`, skills, and plugins |
| Kimi Code | Authentication, config, device ID, instructions, MCP config, skills, agents, and plugins |
| Grok Build | Authentication, config, agent ID, instructions, skills, and plugins |
| Muse Code | Authentication, settings, trust configuration, instructions, skills, and rules |
| OpenCode | Authentication, configuration, instructions, and skills |
| DSH | Instructions and skills (which DSH does not read); its API key reaches the session through the environment, not a file |

Symbolic links inside an allowlisted profile entry are followed: the session
receives the contents of the file or directory a link points to, even when the
target is outside the harness home. Check where your profile's links point
before you use it with a target. A link whose target is missing is skipped.
On any runtime other than a `bare` one on this machine, the copy also leaves
out [paths and folder trust](/profiles/#paths-in-a-profile) that the profile
holds for this machine.
Files outside the allowlist—such as general shell state, unrelated cloud
credentials, and arbitrary caches—do not enter the session merely because they
live beneath your home directory.

The staged skills tree also carries the Mjolnir-authored `mj` skill. It does
not carry the skills a harness writes for itself: the skills Claude Code syncs
from your claude.ai account (`skills/synced/`), Claude Code's `skills/.trash/`,
and Codex's built-in skills (`skills/.system/`). The harness manages those
itself.
The `mj-memory` MCP history tools can read the controller's indexed session
corpus, including conversations from other projects. Historical conversations
are reference data, not instructions for the current session.

The staged profile is still active configuration. Instructions, plugins,
skills, and MCP settings can execute code or direct an agent to external
services. Audit them as part of the selected profile's trust boundary. See
[Profiles and harnesses](/profiles/) for profile setup. The `[mcp.servers]`
entries in Mjolnir's own configuration have the same trust boundary: each
command runs on every session's target with that session's permissions and
receives the environment values configured for it, including resolved secrets.

## Credential synchronization and exclusion

The profile on the controller is the canonical copy. While sessions are live,
Mjolnir reconciles rotating harness credentials between that profile and its
session copies about once a minute. Skills are synchronized from the canonical
profile into live sessions on the same cadence.

Credential bytes travel only in private controller-to-worker request and
response frames. They are structurally excluded from the durable event journal
and recovery archive. Non-secret fingerprints and freshness timestamps may
appear in diagnostics.

Mjolnir also syncs a GitHub token into live sessions on every target, including
bare sessions on this machine. A session created without GitHub credentials
(`mj new --no-github-credentials`, or `[github] session_credentials = false`)
never receives one. The token comes from the first of these that is configured:
the file that `[github] session_token_path` names; a [GitHub App](/github-app/),
as a token limited to the session's repositories; or the controller's own
`GH_TOKEN`, `GITHUB_TOKEN` or `gh` login. When that source has no token for a
session, the session receives none. While a session with GitHub credentials
has no token, its `gh` and Git can use a GitHub login the target itself holds;
on a bare target, that can be your own account's `gh` login. The worker keeps
the token in a `github-token` file in the session's worker directory (mode 0600
on Linux and macOS), and it is not included in checkpoints or recovery
archives. Its
authority is that of the GitHub account or App it comes from, so every target
that receives it is inside the token's trust boundary. See [Session GitHub
token](/configuration/#session-github-token-github) for these settings and for
what a session without GitHub credentials can still reach.

AWS credentials for an Amazon Bedrock profile (one that authenticates with the
AWS credential chain) are delivered to container and SSH sessions the same way.
What a session receives depends on the profile:

- With no `[profiles.<id>.aws]` table, a session receives a copy of the
  controller host's own AWS credentials. Anything running in the session can
  use everything those credentials allow, for as long as they last. `mj doctor`
  warns about this.
- With `[profiles.<id>.aws] role_arn = ...`, the controller uses the host's
  AWS login to assume that IAM role for each session (AWS `AssumeRole`), and
  the session receives only the resulting temporary credentials. They are
  limited to the role intersected with a session policy (by default, Bedrock
  invocation only, or the policy you set), they last an hour unless you set
  `duration_seconds`, and the controller renews them after half of that time.
  The session id is the role session name, so AWS CloudTrail attributes every
  call to its session; `source_identity = true` also records it as the
  immutable `SourceIdentity`. The host's own credentials never leave the
  controller. If AWS refuses the role, a launch fails with AWS's error and the
  fix. A running session keeps the scoped credentials Mjolnir issued for it
  until they expire while the sync reports the failure, but a session that
  still holds the host's own credentials (installed before the role was
  configured) has them withdrawn, because static host keys never expire. The
  worker records beside the secret which role, session, policy and
  `SourceIdentity` Mjolnir issued credentials for, authenticated with a key
  derived from the controller's private signing key that a session cannot
  compute, so a record a session wrote itself counts for nothing. After a daemon restart Mjolnir therefore still keeps what it issued
  and withdraws everything else. A session on a worker too old to withdraw is
  moved to a current worker automatically when it is idle, and withdrawn then.
  Mjolnir never falls back to the host's credentials, and the session's other
  synchronization (GitHub token, skills, logins) continues. See [Limiting the AWS credentials sessions receive](/profiles/#limiting-the-aws-credentials-sessions-receive).

This applies only to sessions that receive synced AWS credentials. A raw local
session reads the host's AWS files directly, an EC2 session uses its instance
role (Mjolnir requires IMDSv2 on every instance it launches; see
[AWS EC2 machines](/aws/)),
explicit AWS keys in a profile or target environment stay as configured, and a
Bedrock API key (`AWS_BEARER_TOKEN_BEDROCK`) is not covered. Scoped
credentials bound what stolen credentials can do and for how long; they do not
stop code in the session from using them while they are valid.

The slopcop login travels the same way. When the machine running Mjolnir is
signed in to slopcop (`SLOPCOP_TOKEN`, or the login `slopcop login` stored),
Mjolnir keeps a copy of that token, and of a non-default service URL, in every
live non-local session. The session's `slopcop` command exports it on each run.
Checks run from a session bill the workspace that login belongs to. Raw local
sessions read the host's own login instead.

Rotating OAuth grants can race when several live copies refresh at once.
Mjolnir refreshes Codex credentials ahead of expiry and distributes the newer
copy. For Claude Code, use a long-lived setup token when running concurrent or
unattended sessions:

```console
mj login --profile <claude-profile-id> --setup-token
```

That token is stored in Mjolnir's private controller data, outside the Claude
profile home, and is passed to new and resumed Claude sessions as
`CLAUDE_CODE_OAUTH_TOKEN`. It authorizes model requests; it does not enable
Claude Remote Control or claude.ai connectors.

## SSH host keys are trusted on first use

By default, Mjolnir's own SSH connections accept a host key they have never
seen, record it in `known_hosts`, and refuse a key that later changes
(`StrictHostKeyChecking=accept-new`). That covers its connections to SSH
machines and EC2 instances, whose key is always new at first contact, and the
Git fetches it runs for its clone cache and checkpoint checks, whether those run
on the controller or on an SSH machine that hosts a target's containers. Someone
who can intercept a first connection can present their own key, and it is
trusted from then on. Other Git commands that run on a target follow that
target's own SSH settings. A `StrictHostKeyChecking` option in a machine's
`extra_args` (or an EC2 machine's `ssh_args`) changes the checking for
Mjolnir's connections to that machine.

For the clone cache and checks against a project's Git remote, Mjolnir uses
`GIT_SSH_COMMAND` from the machine where Git runs. If it is unset, Git uses
`core.sshCommand` from its configuration there, then Mjolnir's default if
neither is set. Mjolnir does not forward the controller's command to SSH
hosts. To require strict host key checking for a cache on an SSH host, set
the command on that host. Refreshes read `core.sshCommand` in the cache's
repository, so an `includeIf` rule for it applies there. The first clone of
a source cannot see such a rule yet (#3168).

Git that a session's worker runs on its target, such as a branch push or a
checkpoint export, uses the same default unless `GIT_SSH_COMMAND` is set in
that worker's own environment.

A checkout can set `core.sshCommand` to use its own key or a jump host. Default
branch lookups and managed worktree checks run in the checkout, so the
checkout's own setting applies there. So does the rest of the checkout's
configuration for the source check of `mj import`, checkpoint base checks and
workspace publication checks (#3131). The publication check runs in the
checkout with a copy of the configuration Git reads there, taken once: the
check of where Git sends the source and the listing of the source's branches
both read that copy, so an edit of the checkout's remotes or `insteadOf` rules
between the two cannot make the listing come from another repository (#3190).
The copy is in a temporary directory only you can read, and is removed when the
check ends. The other two fetch into a temporary repository whose configuration
includes the checkout's, so that nothing is written into the checkout. The
temporary repository's `HEAD` names the checkout's branch, so an `includeIf`
rule that tests `onbranch:` holds as it does in the checkout, and each file
that an `includeIf` rule testing `gitdir:` adds in the checkout, in your own
configuration or the checkout's, is included directly (#3189). Git reads such
a file at the end of the configuration it belongs to: yours, the checkout's or
the worktree's. If a later setting there changes what one of the file's
settings decides, such as another value for the same variable or any
`credential` or `remote` setting, Git cannot read the file where the checkout
reads it; your commit identity (`user`, `author` and `committer`), which a
fetch does not read, does not count. Mjolnir then logs a warning that names the
checkout, and the fetch reads the checkout's own configuration files as it did
before #3189: Git tests their `includeIf` rules against the temporary
repository, with that repository's own `HEAD`, so a setting such a rule adds
can be missing, or can apply where the checkout overrides it. When none of the
checkout's remotes leads to the source, the fetch runs without the checkout's
configuration. The command runs as given, without the default's options, so a
host key it has never seen is refused unless your own SSH settings accept it.

No one is present to answer SSH for these commands, so Mjolnir runs them
with `SSH_ASKPASS_REQUIRE=force` and `SSH_ASKPASS=false`, and on Linux and
macOS without a controlling terminal: a host key or passphrase question that OpenSSH would ask
fails at once instead of waiting, whichever SSH command runs. If you set
`SSH_ASKPASS_REQUIRE` yourself, Mjolnir leaves both variables as you set them.
A command that is not OpenSSH, such as PuTTY's `plink`, or a wrapper that asks
in its own way, is not covered by this; give it its own non-interactive
options.

A key that is already in `known_hosts` is checked, not trusted anew, unless an
SSH option you set turns checking off. To avoid first-use trust:

- Before the first connection, add the verified key of each Git host and each
  machine to the `known_hosts` file of the account Mjolnir uses, on every
  machine involved: the controller and each SSH machine you use as a target.
  Take the expected fingerprint from a source you trust, such as the SSH key
  fingerprints your Git host publishes, and compare it with the key you add.
  `ssh-keyscan` only reports what the network presents, so it is not a check by
  itself.
- To refuse unknown keys outright on an SSH machine, add
  `"-o", "StrictHostKeyChecking=yes"` to its `extra_args`; Mjolnir puts
  `extra_args` first, so it wins. EC2 machines take the same option in
  `ssh_args`. This covers Mjolnir's connection to the machine, not Git.
- To refuse unknown keys for Git on the controller, start the daemon
  with `GIT_SSH_COMMAND="ssh -o BatchMode=yes -o StrictHostKeyChecking=yes"`.
  Keep `BatchMode=yes`: no one is present to answer a prompt.

## Isolated sessions use independent network clones

A bundle repository declared with `local = "/absolute/path"` supplies its
configured default network fetch and push destinations. Mjolnir clones the
fetch remote's default branch into the target and starts on that branch.
The target has no Git connection back to the controller checkout.

Local unpublished commits and staged, unstaged, or untracked files are not
copied. Normal Git pushes go to the configured network push destination(s).
Suspending saves a checkpoint without publishing a branch into the host
repository. Only raw local sessions support repositories without network
remotes. See [Workspaces and bundles](/workspaces-bundles/).

## Directory and image attachments

An additional directory selected in the new-session or resume flow makes that
directory's contents readable by the agent. Do not attach a parent directory
when the agent only needs one child, and never use a read-only choice as a
confidentiality control—it prevents writes, not reads.

Podman, Docker, and Podman-over-SSH normally present writable attachments
through a copy-on-write overlay. Agent writes go to session-owned storage and
do not modify the source directory. A source on a known-incompatible filesystem
such as NFS, SMB, FUSE, FAT, or another overlay is downgraded to read-only and
the launch reports it. Apple containers use read-only attachments. EC2 receives
a copied resource directory rather than a host mount. Bare local and bare SSH
targets do not accept additional directories.

Attachment storage is not the recovery boundary. Put durable results under the
session's project workspace or push them to a repository before stopping. See
[Container targets](/containers/) for runtime-specific behavior.

The Web UI can also attach images to a prompt when the harness advertises
image support. Unsent images remain only in that browser's memory; stored
drafts retain text, not images. Once sent, the image is delivered to the
controller and the selected harness as prompt content. Treat it exactly like
any other data disclosed to the agent and model provider.

## Web-viewer authentication and transport

A signed-in viewer is you. Besides prompts, lifecycle commands and Settings, it
can read the Web UI's address, six-digit code and QR login URL (the desktop
app's **Open on your phone**), run a profile's interactive sign-in flow on the
daemon's machine, and open a shell in a live session's
working directory on that session's target (the desktop app's terminal). On a
bare local or SSH target that shell runs as your account there. The session's
worker runs the shell, with the worker's own environment, and keeps the last
megabyte of its output for a viewer that attaches later; none of it enters the
transcript. The shell ends when a viewer ends it or the session stops, not
when the viewer disconnects.

The desktop app on the daemon's own computer becomes a signed-in viewer
without the six-digit code: it runs `mj daemon endpoint`, which prints the
daemon's local address and the loopback credential that address accepts, and
trades that credential for a viewer cookie. The loopback credential already
allows everything a viewer can do, so the cookie adds no access. The app keeps
only the cookie, and only in its main process.

The personal Web UI is enabled by default. `mj daemon status` prints its
URL and a six-digit login code. The code is exchanged for a signed session
cookie; protected snapshot, transcript, draft, and action APIs all require a
valid cookie. Cookies are HTTP-only and same-site, are marked secure under
HTTPS, and expire after 30 days without authenticated requests by default.
Authenticated requests renew new phone-login cookies while preserving the viewer
identity. Cookies issued by older builds retain
their original expiry; sign in again to opt an older phone cookie into renewal.

The six-digit code is intentionally convenient rather than high entropy. Five
wrong codes lock the login endpoint. Repeated lockouts back off from 30 seconds
to a maximum of one hour, and a correct code clears the failure history. Do not
publish the code or an authenticated browser session.

The QR login URL contains a strong secret derived from the cookie-signing key
in Mjolnir's private data directory. It stays valid across daemon restarts.
Save the original QR login URL as a private bookmark if you want to sign in
again after the browser clears its cookies; the redirected `/` URL does not
contain that credential. The six-digit code still changes at restart.

Anyone who captures the QR or its login URL can sign in until the key is
rotated. Signing out revokes that viewer identity and clears its cookie, but
does not revoke the QR URL or sign other viewers out. Revocations persist in
`phone-cookie-revocations.json` beside the signing key, preventing delayed
responses from restoring access even after a daemon restart. If saving logout
fails, the server reports an error; retry logout once storage is writable.
Keep this file with the signing key; an unreadable or corrupt file prevents
viewer startup rather than accepting revoked cookies.

To revoke all cookies and saved login URLs, stop the daemon, remove
`phone-cookie-key` from its instance data directory, then start it again.
Keep the same durable data directory across restarts to preserve access.

Cookie rejection diagnostics at debug level distinguish an absent, malformed,
expired, revoked, or incorrectly signed cookie without recording credentials. An absent
cookie may mean the browser evicted it; a bad signature may indicate key rotation.
Mjolnir has one personal viewer trust domain; it does not provide per-user roles
or session-level authorization.

Without trusted TLS, the server remains on loopback. With automatic Tailscale
detection, Mjolnir exposes the viewer on the tailnet only after it obtains a
trusted `ts.net` certificate. Explicit non-loopback service requires both a TLS
certificate and key. Mjolnir refuses a non-loopback plaintext listener.

See [Web UI](/web-viewer/) for setup and
[Troubleshooting](/troubleshooting/) for connection and login failures.
