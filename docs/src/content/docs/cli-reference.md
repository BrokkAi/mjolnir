---
title: CLI reference
description: Public mj commands for the dashboard, setup, diagnosis, login, import, checkpoints, daemon control, and recovery.
---

Running `mj` without a subcommand starts the per-user daemon when necessary and opens the terminal dashboard. If no workspace exists, it creates one using the current directory name and leaves it ready for an explicit new session. Otherwise it opens the requested workspace or the last saved workspace. The dashboard saves the active workspace when you quit. The terminal surface needs at least 60 columns, and 80 for the Sessions sidebar to sit beside the conversation.

```text
mj [--instance <name>] [--workspace <name>] [command]
```

`mj --workspace <name>` with no command opens the dashboard in that workspace. Given before a command that works in a workspace, it applies to that command. It is not a global option: the commands that work in a workspace (`mj new`, `mj acp`, `mj sessions`, `mj events`, `mj resume`, and `mj import`) take `--workspace <name>` after the command name too, and the other commands refuse it there. `mj new` and `mj acp` require it. `mj sessions` and `mj events` show only that workspace when it is given, and every workspace when it is not. `mj import`, and `mj resume --history` when it imports another tool's session, put the session in it and need it when the instance has more than one workspace.

`--instance` (`-i`, or `MJ_INSTANCE`) is global and runs a fully isolated copy — configuration, database, daemon, and logs under `instances/<name>` (for example `mj -i dev daemon status`). Hidden worker, broker, and daemon-run commands are internal implementation interfaces and are intentionally omitted here.

`--no-splash` (or `MJ_NO_SPLASH`) disables the startup splash.

`mj acp` is listed in `mj --help`. It is the ACP agent a program starts instead
of a coding harness, and is documented in [ACP agent](/acp-agent/).

## Open a surface

| Command | Purpose |
| --- | --- |
| `mj` | Open or attach to the terminal dashboard. |
| `mj --workspace <name>` | Open a particular workspace. |
| `mj app` | Open the [desktop app](/desktop/). When it is not installed, download its installer for this release, check it against the release's checksum, and open it. |
| `mj workspaces` | Open the workspace manager in the dashboard. |
| `mj workspaces list [--json]` | List workspaces without a terminal. |
| `mj workspaces create <name> [--json]` | Create a workspace, or select the one that already has the name. |
| `mj go [--setup] [--global-default] [--path <daemon-host-path> \| <folder>]` | Open the dashboard on a folder (default: the current directory) with its remembered account and target. `--setup` changes that folder's setup; `--global-default` also makes it the default for new projects. |
| `mj simple [<folder>]` | Open the folder's last running Simple session or start one immediately with the default enabled agent, the local `localhost` target, and an isolated checkout. A folder with no Git commit yet cannot have one, so the session works in the folder directly and says so. Commands are direct Ctrl-key chords with no prefix, so Ctrl+B remains available to tmux. |

`mj go --path` names a project path on the daemon host and conflicts with the folder argument.

Use `prefix+q` to detach from the dashboard without stopping the daemon or any session. The [terminal surface](/terminal-surface/) documents its keys; the [web viewer](/web-viewer/) covers browser access.

`mj simple` is intentionally narrower than `mj go`: it does not show the
profile, target, project, or review wizard, does not choose a remote or
container target, and does not write its fixed recipe into the folder's normal
`mj go` setup. In Simple mode, `ctrl+q` detaches, `ctrl+n` starts another
session, `ctrl+g` opens the session list, and `ctrl+f1` lists every command.
Ctrl+B is not a Mjolnir prefix or command.

## Daemon control

```text
mj daemon status
mj daemon stop [--force] [--suspend-sessions [--discard-untracked]]
mj daemon restart
mj daemon endpoint --json [--existing]
mj daemon afk on|off|status
mj daemon fence --to <destination> [--note <text>]
mj daemon unfence
```

- `status` prints the daemon PID, version, start time, connected-client count, viewer state, and telemetry decision (collection and upload, why either is off, spool path, and pending event count). When the viewer is ready it also prints the URL and six-digit access code; otherwise it reports disabled, starting, stopped, or error state.
- `stop` gracefully stops the controller daemon. Detached workers keep running.
- `endpoint --json` prints local control credentials; `--existing` refuses to start a daemon. `afk` sets or reports operator absence. `fence` stops the daemon and marks this instance store as moved; `unfence` clears that mark without starting it.
- `stop --force` handles an unresponsive daemon; when the daemon runs in a container, forcing a stop also stops the workers inside that container. `--suspend-sessions` first suspends active sessions, and `--discard-untracked` permits discarding their untracked state.
- `restart` gracefully replaces the daemon with the installed Mjolnir build and reconnects to existing workers. It refuses when the running daemon's build is newer than its own; to go back to an older build, run `mj daemon stop` first.

## Hosts and images

```text
mj hosts [--host <name>] [--json]
mj image base --base <digest-ref> --platform <platform> [--user <user>] [--workdir <path>]
mj image build [--path <path>] [--bundle <id>] [--target <id>] [--name <name>] [--print]
mj image status [--path <path>] [--bundle <id>] [--target <id>]
```

`hosts` shows daemon capacity readings, optionally filtered by host or target. `image base` prints a Containerfile; `build` builds, pushes and assigns a project image (`--print` only prints the recipe), and `status` compares published images with the current recipe.

## EC2 hosts and store migration

```text
mj ec2 create <instance-type> --cpus <n> --memory-gib <gib> --region <region>
mj ec2 list [--region <region>] [--aws-profile <profile>] [--json]
mj ec2 destroy <host> [--region <region>] [--aws-profile <profile>] [--force]
mj ec2 tune <host>
mj migrate <destination> [--dry-run]
```

EC2 create provisions a managed host; `--spot` requests a one-time Spot host, and `--spot-max-price <USD/h>` optionally sets a maximum price. Without a maximum the On-Demand price is the cap. Spot capacity refusals fall through to the next type and zone in preference order; a maximum price below the Spot price stops the search, because AWS keeps that request open. Spot hosts cannot be stopped or started; AWS can reclaim them with approximately two minutes of best-effort notice, and an IMDSv2 watcher flushes the live checkpoint and, when enabled, the S3 keep copy. `--auto-replace` with `--spot` also provisions a replacement and resumes interrupted sessions. List shows managed hosts and unfinished operations, destroy terminates one and removes its resources, and tune reapplies host tuning. Create also accepts `--type` and `--zone`; run `mj ec2 create --help` for its full options. `migrate` moves the instance store to an SSH destination; `--dry-run` inspects without changing hosts.

`--keep-s3` enables `.mj/keep` S3 sync on non-Spot EC2 targets (it is enabled by default on Spot). `--keep-bucket s3://bucket[/prefix]` selects a bucket and prefix; `--keep-bucket off` disables sync. Resume after host loss restores and verifies the saved files before worker start. See [checkpoint contents and S3 recovery](/durability/#scratch-files-and-ec2-s3-recovery).

## Diagnose the installation

```text
mj doctor
mj doctor --json
mj doctor --smoke
mj doctor instructions --platform linux
mj doctor instructions --platform macos
```

Doctor checks configuration compatibility, harness authentication, worker binaries, container runtimes, SSH targets, AWS prerequisites, and Apple container support. Results are classified as ready, warning, fixable, or unsupported.

`doctor instructions` prints preparation steps for a Linux or macOS host. Existing agent skills can still use `mj setup instructions`.

`--json` emits a machine-readable array. `--smoke` adds real disposable pull/run probes where a target supports them; run it after resolving ordinary fixable checks because it can download an image and provision short-lived resources.

## Update Mjolnir

```text
mj update
mj update --to <version>
mj update --json
```

Installs the latest release of the channel this `mj` was installed from, without asking: the same upgrade the startup check offers. It restarts nothing; the next `mj` command that connects replaces the running daemon. `--to` installs that release instead of the latest, and changes nothing when this `mj` is already that release or a later one. `--json` prints one JSON object that says what happened. See [Keeping Mjolnir current](/install/#keeping-mjolnir-current).

## Authenticate a profile

```text
mj login
mj login --profile <profile-id>
mj login --profile <profile-id> --method <acp-method-id>
mj login --profile <profile-id> --cli
mj login --profile <claude-profile> --setup-token
```

The profile may be omitted only when exactly one is configured. Mjolnir installs
or reuses the same pinned harness a session uses, starts it as an ACP agent, and
asks it which authentication methods it advertises. It then runs a `terminal`
method's command, uses a known terminal action for a bridge that describes one
in text only (OpenCode), or completes an agent method through ACP
`authenticate` (Codex). Use `--method` to choose when several methods are
offered, or `--cli` to skip ACP and run the harness command found on `PATH`
exactly as earlier releases did. If the harness advertises no ACP login, Mjolnir
also falls back to that command-line login. A profile pointed at your own
OpenCode or Muse home signs in through that installed CLI, so the pinned binary
never runs against a login database it does not own. The same flow is available
from the dashboard: Settings → Agent Profiles, select a profile, then **Sign in**. A profile that authenticates with an
API key, such as a DSH profile or a Codex profile with a custom provider, has no
login, and `mj login` refuses it. Native Windows controllers take the CLI login
path; ACP sign-in is available on Unix (including WSL). `--setup-token` is
Claude-only: it mints and stores a long-lived subscription token so containers do
not race the controller for a rotating OAuth refresh token.

See [profiles and harnesses](/profiles/) for home directories, credential handling, and runtime limitations.

## GitHub App token

```text
mj github-token --owner <login>
mj github-token --repo <owner>/<repository> [--repo <owner>/<repository> ...]
```

Print a currently valid installation token for the configured GitHub App. The
daemon owns the shared token cache; this command does not need the private key
on the caller's host. `--owner` returns an installation-wide token. One or
more `--repo` options discover an installation and limit the token to those
repositories; all selected repositories must belong to the same installation.
The command fails clearly when no GitHub App is configured. Treat its output as
a secret. See [GitHub App credentials](/github-app/) for setup and CI usage.

## Import a native session

```text
mj import --all --history-only
mj import <harness> (--session <uuid> | --latest) [options]
```

Use `mj import --all --history-only` to make native sessions searchable with
`mj history search`. It scans enabled profiles on the daemon host once, or
joins a scan already in progress. It waits for completion and exits with an
error if the scan was incomplete. Successfully indexed sessions remain
searchable. This creates no managed sessions, workspaces or checkpoints.

To resume one native session in Mjolnir, use the harness form.
`<harness>` is one of `claude`, `codex`, `kimi`, `grok`, `muse`,
`opencode`, `dsh`, or `antigravity`. OpenCode imports sessions from its SQLite
database, and DSH imports dsh-acp session records.

| Option | Meaning |
| --- | --- |
| `--session <uuid>` | Import one native session by its harness ID. Mutually exclusive with `--latest`. |
| `--latest` | Import the most recently modified native session. |
| `--profile <id>` | Profile whose home holds the session. Needed only when several enabled profiles run this harness. |
| `--bundle <id>` | Associate an existing configured repository bundle. |
| `--title <text>` | Set the title displayed in the dashboard. |
| `--allow-dirty` | Proceed when the source Git checkouts have uncommitted changes. |
| `--allow-dirty-local` | Compatibility alias for `--allow-dirty`. |
| `--allow-omitted-non-git` | Acknowledge that modified non-Git directories, scratch repositories and other checkouts of an imported repository will be omitted. |
| `--review <off\|push>` | Set the imported session's review mode, overriding global reviewers. |
| `--reviewer [HARNESS:]MODEL[:EFFORT]` | Add a reviewer choice; repeat up to three times. The final colon is an effort separator only for `minimal`, `low`, `medium`, `high`, `xhigh`, or `max` (for example, `x:0:high` uses model `x:0` and effort `high`). A trailing colon means no effort and removes that colon, so `foo:high:` selects model `foo:high`. Prefix a literal model beginning with a harness name with `:`, for example `:claude:private`. Other suffixes, such as `:free` or `:latest`, remain part of the model ID. |
| `--workspace <name>` | Workspace to put the imported session in. Needed when the instance has more than one workspace. |

Import leaves the source checkout and the harness's source transcript unchanged. The imported session starts suspended and is available through `prefix+g`.

Examples:

```sh
mj import codex --latest --bundle product
mj import claude --session 018f2d00-0000-7000-8000-000000000000 \
  --bundle product --title "Finish migration"
```

## Move a live session

```text
mj move --session <id> [--target <target-id>] [--profile <profile-id>]
        [--cpus <n> --memory-gib <gib>] [--clear-resources]
        [--queue discard|start] [--yes] [--json]
        [--dry-run] [--discard-untracked] [--abort-operation] [--skip <path>]...
        [--subagents native|mjolnir|none] [--orchestrators]
        [--subagent-straightforward <model>] [--subagent-straightforward-effort <effort>]
        [--subagent-subtle <model>] [--subagent-subtle-effort <effort>]
        [--subagent-oracle <model>] [--subagent-oracle-effort <effort>]
mj move --from-profile <profile-id> --to-profile <profile-id>
        [--dry-run] [--yes] [--json]
mj move-sources --session <id> [--cleanup <operation-id> --yes]
```

Move keeps the logical session, workspace, transcript, and recoverable
repository state while rebuilding its execution environment. At least one of
`--target`, `--profile`, or the container size is required; an omitted selector
keeps its current value. The destination must satisfy the same compatibility
checks as resume.
Moving between harnesses creates a bounded transcript handoff rather than
copying harness-private process state.

A suspend, and a Move that rebuilds the environment, keep Git state only:
branches, tags, stashes, commits, staged and unstaged changes to tracked
files, and linked worktrees inside the checkout. Untracked files are lost
unless they are `git add`ed first. Git-ignored files are never kept.
`$MJ_KEEP_DIR` (`.mj/keep/<session-id>/` in the checkout) travels with a Move
to another machine and is not saved when the session is suspended. The Move
does not start while that directory holds a file it cannot read, a link or a
special file. Fix the path or leave it out with `--skip <path>`. An in-place
Move keeps the environment, so files stay on disk. Suspending a raw checkout
leaves that checkout on disk as well.

Move inherits the source resource sizing and attached directories by default.
Attached directories stay part of the fixed workspace selection, and
`--clear-resources` drops the inherited sizing instead of keeping it.

A destination container's size comes from, in order: `--cpus N --memory-gib G`
(both are required together), the source's size, or the destination host's
remembered size, else the same 4 CPUs and 8 GiB `mj new` starts from. A source
with no size — a bare session moved into a container — therefore gets a sized
container without any flags, and `--clear-resources` on a container
destination means that same default. The confirmation prints the destination
size, so a size the Move chose is readable before it runs. A fixed (bare) host
keeps its own CPU and memory, so the size flags are refused there, and
`--clear-resources` is what lets a sized session move onto one.

`mj move --from-profile A --to-profile B` moves every session on profile A
to profile B, one at a time, when the Move is in place and needs no choice:
the session is running or parked, its turn is not running, nothing is queued,
no sub-agent would stop, no setting would be dropped, and the harness stays
the same. A session whose earlier Move to B did not finish is finished by
this command, under the same checks as a new Move. A session listed as
`planned` is one the command will try to move, not one sure to move: for a
running session the daemon checks that B offers the session's model and
effort only when the Move runs, and skips the session if it does not; a
parked session's model and effort are not checked. Every other session on A is listed with the reason it
was skipped; move it on its own with `--session`. The command shows the list
and asks once before it moves anything; `--yes` skips the question and
`--dry-run` only shows the list. Without a terminal, the command needs
`--yes` only when there is something to move. A session whose state changes
after the list is shown is refused by the daemon and reported as skipped. B
must be an enabled profile; A may be disabled or removed while sessions still
use it. A session that the daemon could not check or move for another reason
is reported as `failed`, and the command fails, `--dry-run` included. If the
connection to the daemon ends during a Move, that session is reported as
`ambiguous` and is not tried again: check it before you run the command again.
Ctrl-C stops the batch: no further session is checked or moved. A Move in
progress is not cancelled; it is reported as `ambiguous` and may still
finish. To cancel it, run `mj move --cancel --session <id>`. With `--json`
the command prints one object with `from_profile`, `to_profile`, `dry_run`,
`sessions` (each with `session_id`, `title`, `status`, `reason` and
`operation_id`) and `totals`. It exits with an error when any Move failed or
ended `ambiguous`.

The size flags alone are a Move: `mj move --session <id> --cpus 8 --memory-gib
16` resizes the container on the target the session already names, without
naming a profile or a target again.

On Move, `--subagents native` switches to the harness's own delegation and
`--subagents none` turns off delegation. Both disable `ask_oracle`. Only
`--subagents mjolnir` enables the configured oracle. A saved oracle model
stays inactive until Mjolnir delegation is selected again.

`--subagent-straightforward M`, `--subagent-subtle M`, and `--subagent-oracle M`
each imply Mjolnir delegation and conflict with `native` and `none`. Each
`--subagent-*-effort` flag requires its model flag. Changing only the oracle
model on a Mjolnir session keeps its worker model overrides and orchestrator
setting. Passing `--subagents mjolnir` explicitly resets unspecified worker
models to the global choices. Mjolnir selects a worker profile at spawn time.
Without a delegation or role flag, Move keeps the recorded policy.

A session that works in a bare checkout on an SSH host cannot move to
another machine. Its working tree is the checkout itself, so `--target` is
refused with `this session's working tree lives on <host>; resume it there`.
Such a session can change profile in place, or move to another bare target on
the same host; that Move is the same in-place profile switch, keeping the
checkout and transferring no files. To continue elsewhere, push its branch and start a new session
from that branch. The same rule applies to `mj resume --target`.

When the move rebuilds the environment on another target, it transfers that
origin-relative Git snapshot and `$MJ_KEEP_DIR` directly from source to
destination (streaming through the daemon only when the two machines cannot
reach each other, without writing the snapshot to the daemon's disk). Untracked
files and Git-ignored files are not copied. These flags control cross-target
moves:

- `--dry-run` inspects the workspace, reports the transfer route, and prints
  any untracked files, in-progress Git operations, or `$MJ_KEEP_DIR` sizes
  without moving anything. It says whether untracked files would be lost (a
  managed checkout) or stay in a raw checkout, and how many working sub-agents
  the move would stop.
- `--discard-untracked` consents to dropping untracked files when moving a
  managed checkout.
- `--abort-operation` allows the move to continue with a Git operation in
  progress (merge, rebase, cherry-pick, revert, `am`, or bisect). The operation
  is not kept. Uncommitted changes to tracked files are saved, with conflicts
  as ordinary edits.
- `--skip <path>` omits a path inside `$MJ_KEEP_DIR` from the transfer. Repeat
  it for each path. Skipped paths are deleted when a managed source is retired
  and remain on disk in a raw checkout.

Legacy move sources retained by earlier releases remain inspectable via
`mj move-sources --session <id>` (JSON). To delete one, pass its operation ID
as `--cleanup <operation-id>` and confirm with `--yes`; `--cleanup` without
`--yes` is refused.

An interactive invocation prepares the destination and asks for confirmation.
Before that, it lists what the move would lose and asks about untracked files
and about in-progress Git operations separately, unless you passed the flag for
them. If something blocks the move, such as a submodule with uncommitted
changes, it lists the blockers with their fixes and stops. Neither happens with
`--yes`: pass `--discard-untracked` or `--abort-operation` yourself.

`--yes` confirms the interruption for unattended use, but it does not choose
what to do with queued work. If commands are pending, unattended use must pass
`--queue discard` or `--queue start`; discard is the default only in an
interactive confirmation. For `start`, commands are accepted in their
original order after destination readiness. The interrupted active prompt is
never replayed.

Human output reports the operation ID and phase progress. `--json` suppresses
progress on stdout and emits one final object containing the operation ID,
session ID, resolved profile and target, outcome, and any recovery guidance.
Failures return a nonzero status. Ctrl-C requests cancellation from the daemon;
disconnecting a client does not cancel a detached move.

## Upgrade a session container

```text
mj upgrade-container --session <id>
mj upgrade-container --session <id> --acknowledge-writable-layer-loss
mj upgrade-container --session <id> --cancel
```

The first command previews the inspected current image, selected target and
preservation warning. The acknowledgment queues a durable request; accepted work
finishes before replacement starts. Workspace and build-cache mounts are retained.
Writable-layer files, including manually installed packages, may be lost. A
checkpoint does not preserve the whole environment. Pending requests survive daemon
replacement and can be cancelled before replacement begins. Unsupported storage
layouts fail before the worker is stopped. Normal **Restart agent** keeps the
existing container and its filesystem.

## Recover untracked resources

```text
mj recover scan [--json] [--all-instances]
mj recover adopt --session <id> --target <id> [--resource <name>] [--profile <id>] [--bundle <id>] [--all-instances]
mj recover destroy --session <id> --target <id> [--resource <name>] --confirm <id> [--all-instances]
```

- `scan` lists Mjolnir-managed workers that exist on a target but are absent from controller state. By default it lists only workers this Mjolnir instance created (the `--instance` name, or a fingerprint of the data directory). `--all-instances` also lists workers created by other instances and workers from older builds that carry no instance stamp; the plain output shows which instance created each one. Its last column is the name of the container, or the ID of the EC2 instance, that the worker runs in. A worker whose ownership marker, or whose `peer.json` on a bare SSH host, could not be read is listed as one that cannot be adopted, with a warning that says why; a leftover of a session Mjolnir still tracks is listed as destroy only instead. Either can still be destroyed. Its `--json` entry has `unread`, which names the record (`ownership` or `workspace`) and the reason.
- `adopt` probes a worker and adds it back to state. `--profile` and `--bundle` are needed only for older current-v1 workers created before ownership markers were recorded. Adopting a worker from another or an unknown instance requires `--all-instances`.
- `destroy` deletes an untracked managed resource. `--confirm` must repeat the exact session ID to make accidental deletion harder, and a worker from another or an unknown instance is refused without `--all-instances`.
- `--resource` takes the name in the last column of `scan`. `destroy` needs it to remove a container or an EC2 instance; only a worker on a bare SSH host, which has neither, is destroyed without it. Without it, `destroy` changes nothing and prints the complete command for each container or instance it could remove, so an out-of-date `scan` list cannot make it remove one you did not name. `adopt` needs `--resource` when a session has more than one container or EC2 instance on the target, for example after a move was interrupted, or when the only one was created through another target, or may have been. Without it, `adopt` then stops, lists the names, and changes nothing. `adopt` looks at what exists when it runs: if `scan` listed two and one has gone since, an `adopt` without `--resource` acts on the other, so name the one you mean. `--resource` also lets you act on a worker through another target than the one that `scan` lists it under.
- `scan` leaves out the containers and instances that an unfinished move still needs, and says so. `adopt` and `destroy` do not act on them. Let the move finish, retry it, or remove the whole session with `mj destroy`.

Inspect `scan` output before adopting or destroying anything. See [session recovery](/sessions/#recover-an-orphaned-worker) and [durability](/durability/) for the surrounding guarantees.

## Drive a session from another agent

```text
mj workspaces list [--json]
mj workspaces create <name> [--json]
mj new (--workspace <name> | --workspace-id <id>) [--command-id <id>] [--profile <id>] [--target <id>] [--bundle <id>]
       [--project-directory <path>] [--at <sha> [--no-later-history]]
       [--branch <name>] [--base <revision>]
       [--title <text>]
       [--model <name>] [--harness <name>] [--effort <name>] [--subagents native|mjolnir|none] [--orchestrators]
       [--subagent-straightforward <model>] [--subagent-straightforward-effort <effort>]
       [--subagent-subtle <model>] [--subagent-subtle-effort <effort>]
       [--subagent-oracle <model>] [--subagent-oracle-effort <effort>]
       [--review <off|push>] [--reviewer [HARNESS:]MODEL[:EFFORT]]...
       [--ignore-notifications]
       [--no-project-memory] [--no-github-events] [--no-github-credentials] [--cpus <count>] [--memory-gib <GiB>]
       [--prompt-file <path>] [<prompt>|-] [--json]
mj cancel-new --command-id <id> [--json]
mj prompt --session <id> [<text>|-] [--prompt-file <path>] [--command-id <id>]
          [--timeout <seconds>] [--return-on-input] [--json]
mj event --session <id> [--key <key>] [--wake] <text>
mj clear-queue --session <id> [--command-id <id>] [--json]
mj notices --session <id> [--json]
mj trace --session <id> [--json]
mj message --session <id> [<text>|-] [--prompt-file <path>] [--command-id <id>] [--json]
mj wait --session <id> [--turn <turn-id>] [--timeout <seconds>] [--return-on-input] [--json]
mj transcript --session <id> [--after-seq <seq>] [--limit <count>]
             [--role <role>]... [--finished-only] [--json]
mj diff --session <id> [--base <revision>] [--json] [<path>...]
mj export --session <id> [--kind patch|branch|bundle] [--branch <name>]
           [--out <path>] [--json]
mj fetch --session <id> --path <path> [--encoded] [--stdout | --ls] [--json]
mj sessions [--session <id>] [--all] [--workspace <name>] [--target <id>] [--host <name>] [--json]
mj suspend --session <id> [--discard-untracked] [--abort-operation]
           [--history-only] [--fix-blockers] [--without-checkpoint] [--dry-run] [--yes] [--json]
mj restart --session <id> [--json]
mj purge-untracked (--session <id> | --all) [--dry-run] [--json]
mj destroy --session <id> [--json]
mj resume (--session <id> | --history <history-id>)
          [--profile <id>] [--target <id>] [--workspace-id <id>] [--workspace <name>]
          [--queue start|discard] [--json]
mj interrupt-turn --session <id> [--json]
mj review start --session <id> [--json]
mj review status --session <id> [--json]
mj review show --session <id> [--review <id>] [--json]
mj stop-task --session <id> (<task-id> | --all) [--json]
mj api-info [--json]
mj api-token
mj events [--session <id>] [--workspace-id <id>] [--workspace <name>] [--after-seq <seq>]
mj usage --session <id> [--after-seq <seq>] [--limit <count>] [--json]
mj put-file --session <id> --path <workspace-relative path> [--overwrite] [--json] <source>|-
mj elicitations --session <id> [--json]
mj respond --session <id> --elicitation <id> [<response JSON>|-] [--response-file <path>]
mj models [--profile <id>] [--model <name> | --unrestricted] [--with-disabled] [--json]
mj quota [--profile <id>] [--refresh] [--with-disabled] [--json]
mj set-config --session <id> [--key <key> --value <value>] [--json]
mj mcp add <name> [--env KEY=VALUE]... [--env-from-env KEY[=SOURCE]]...
         [--env-from-secret KEY[=SECRET]]... -- <command> [args]...
mj mcp list [--json]
mj mcp remove <name>
mj ui pane (sessions | targets | profiles) (minimized | standard | maximized) [--json]
mj ui show <session-id> [--right | --below] [--json]
mj ui settings <path>=<value>... [--json]
```

`mj sessions` prints each session's ID, STATE and TITLE, then an indented line with its target, host and profile. The host is the machine the session's target points at now. `--target <id>` lists only sessions on that target, and `--host <name>` only sessions on that machine; both use the names `mj hosts` shows. A fleet of EC2 instances appears as one host, so select a fleet's sessions with `--target`. A name that `mj hosts` does not list fails with the known names instead of printing an empty list.

`mj trace --session <id>` takes the full ID from `mj sessions` and prints a timeline in UTC order. It combines retained database events, transcript entries (including tools), pending notices, matching local diagnostic logs and any local worker logs. It reads the local instance without starting the daemon or fetching remote logs.

Each transcript entry appears at its creation time with its latest content. Text output shows previews. Use `--json` for one JSON object per line with full stored transcript bodies and a `detail_error` field for unavailable details. Local worker logs, including older files, appear in file order with one untimed record per line. They appear first, with `-` in text or no `time` field in JSON. Shared logs must have `# mj-log-v2` as their first line and contain exact session IDs supplied by the writer. The command skips older shared files and warns on standard error if they mention the requested ID. Shared log loss summaries also produce warnings on standard error. Review the output for private content before sharing it.

If a worker restarts during a trace, lines can repeat, go missing or mix output from two runs. When `mj trace` detects log rotation, it warns and omits the worker logs. Run the command again after the restart for a fresh view.

`mj new --at <sha>` starts the workspace checked out at that full commit ID
before the first prompt. Use `--bundle` for the bundle's primary repository.
Use `--project-directory <directory>` on a supported bare host for a managed
clone of that directory. The source checkout must have the commit.
With `--at`, `--branch <name>` creates a new branch at the commit.
Omit `--branch` for a detached HEAD. Without `--at`, `--branch <name>`
selects an existing branch to check out in a new isolated clone. Otherwise
the clone starts on the remote default branch.
`--base <revision>` records the diff base for `mj diff` when it should not be
`--at`. It defaults to `--at` and does not move the checkout. A local clone
resolves the base in the source repository. A network clone resolves it from
fetched Git history. A base cannot be combined with a session that runs
directly in the selected directory.

`mj new --at <sha> --no-later-history` gives the workspace the full history up
to that commit and the `--base` commit, and nothing later. Use it when the
agent must not see what happened after a commit, for example to review a pull
request as it stood. See
[Start without later history](/api-reference/#start-without-later-history) for
what the workspace holds and what the agent can still reach. `--base` must then
be a full commit ID. The project must have one repository. For a bundle
session, `mj resume` and `mj move` keep the limit. The workspace gets back
only that history and the session's own work. With `--project-directory`, the
workspace is a separate clone under `<source>/.mj/clones/<session-id>`. It has
no origin remote. Resume on the same target rebuilds it from the history in
the source repository. Keep the session on that host.

```text
mj new --workspace eval --bundle product --target builder \
  --at 0123456789abcdef0123456789abcdef01234567 --no-later-history \
  --base 89abcdef0123456789abcdef0123456789abcdef --branch review/pr-670
```

- `mj new` without `--profile` or `--target` uses the saved default for the
  missing one (the pair `GET /api/v1/options` reports as `default`).
  `mj new` never changes that default, the remembered sub-agent choice, or
  what the dashboard's next new-session form preselects. Only interactive
  launches (the dashboard, `mj go`, `mj simple`, and the web or phone form)
  do.
- `mj new` delivers session notifications by default, starting with answers and
  work completions ignored in Decisions (re-enable them from the session menu
  with **Show answers and work completions in Notifications**). Pass
  `--ignore-notifications` to hide Activity updates, answers, work completions
  and failures and silence terminal alerts. Decision Cards and input requests
  still appear in **Notifications**.
- `mj new --command-id <id>` lets you repeat the same launch after a lost
  reply. Choose a unique ID per launch within the instance, using 1–64 ASCII
  letters, digits, dots, hyphens or underscores. Repeating the same request
  returns the original session without resending its prompt. For automatic
  retries, specify `--workspace-id`, `--target`, `--profile` or `--model`, and
  either `--bundle` or an absolute `--project-directory`. If a changed default
  or current directory changes the request, the daemon returns 409 naming the
  original session. If the CLI refuses before sending, it cannot show that ID.
  Use a new command ID for a new launch, including after Destroy.
- If `mj new` timed out and you no longer want a late launch, run
  `mj cancel-new --command-id <id> --json` on the same instance.
  Exit 0 means the [outcome](/api-reference/#cancel-a-launch-by-id) is known.
  `cancelled` blocks that ID forever, even if the original request has yet
  to arrive. `created` returns the session ID and its current status and
  leaves the session alone. A nonzero exit leaves the outcome unknown.
  Retry cancellation with the same ID.
- `mj new --model <name>` chooses the enabled, usable profile offering that
  exact model with the strongest quota headroom relative to its reset times,
  then starts the session on it. `--harness` restricts the selection to that
  harness, requires `--model`, and conflicts with `--profile`. It conflicts with
  `--profile`; the saved default profile breaks quota ties. If `--effort` is
  supplied, the selected profile must offer that exact effort for the model or
  the request fails.
- `mj new --subagents native|mjolnir|none` selects delegation. When omitted,
  Mjolnir is the default. If Mjolnir delegation is unconfigured or unavailable,
  the session uses `native` on harnesses with native delegation and `none` on
  Antigravity. A notice on stderr reports the fallback when a sub-agent or
  oracle model is configured or Mjolnir was chosen; with nothing set up, the
  fallback is the ordinary default. An explicit `--subagents mjolnir`
  or `--orchestrators` requires Mjolnir delegation to be available.
  A named Antigravity profile refuses an explicit `native` choice.
  Every profile accepts `none`, which turns off delegation. Both `none` and
  `native` disable `ask_oracle` even when a global oracle model is configured.
  Mjolnir delegation supports Claude, Codex, DSH, OpenCode, and Antigravity
  parents and requires a choice in `[subagents.straightforward]` or a session
  override. The Subtle and Oracle choices are optional. Configure global choices in
  config.toml or TUI Settings → Sub-agents.
  On `mj new` and `mj move`, `--subagent-straightforward-harness`,
  `--subagent-subtle-harness`, and `--subagent-oracle-harness` pin their
  respective choices to a harness; each requires its matching model flag.
  `--subagent-straightforward M`, `--subagent-subtle M`, and `--subagent-oracle M`
  each override one role. Omitted roles use their global choices. Each flag implies
  `--subagents mjolnir` and cannot be combined with `native` or `none`. Each
  effort flag requires its matching model flag; omitted effort uses the harness
  default and `adaptive` is invalid. The retired `--subagent-model` and
  `--subagent-effort` flags fail with guidance to use the four per-type flags.
  `single-model` and `all-models` remain rejected.
  When both types are configured, each spawn selects `straightforward` or
  `subtle`. With only straightforward configured, the spawn tool omits the
  task type field and every child uses the straightforward choice. See the
  [sub-agent task types](/profiles/) for how parents route work.
  Mjolnir chooses an enabled profile offering its model and effort by quota.
- `--subagent-oracle M` selects the read-only advisor for `ask_oracle`
  separately from the Straightforward and Subtle worker models. It overrides
  `[subagents.oracle]` for this session. As with Subtle, you also need a
  Straightforward model in the configuration or on the command line.
- `mj new --review off|push` sets the session's review mode, overriding
  `[review]`. `mj import <harness>` takes the same option for the session it
  adopts. Repeat `--reviewer [HARNESS:]MODEL[:EFFORT]` up to three times to choose reviewers. See
  [per-session settings](/turn-review/#per-session-settings). An empty global reviewer list means no reviewers; choose rows or press **Autoconfigure** in Settings → Code Review.
- `mj new --no-project-memory` starts the session with no project memory:
  nothing from the workspace's project memory is put in the agent's startup
  context, and the harness is offered no memory directory to write to. Its
  sub-agents get none either. Use it when a session must see only its checkout
  and its prompt, as an evaluation run does. Without the flag the session loads
  the workspace's project memory as before. See
  [project memory](/workspaces-bundles/#what-the-agent-sees).
- `mj new --no-github-events` prevents the GitHub watcher from registering the session
  as a delivery target. Its sub-agents inherit the flag. This is the flag's only
  effect. `[github.watch] enabled` controls GitHub event production independently of `[jev]`.
- On a container target, `mj new` gives the session the default CPU and memory
  limit: the bundle's configured size, else the target's, else the size last
  chosen for that host, else 4 CPUs and 8 GiB, capped at the host's totals. New
  containers need at least 2 CPUs and 4 GiB. CPU overcommit produces a warning on stderr and the launch proceeds.
  RAM overcommit also proceeds with a warning for Docker and Podman, including
  on macOS. Only Apple `container` targets refuse RAM overcommit, because their
  VMs do not return freed memory to macOS. Resume and move share this policy.
  `--cpus <count>` and `--memory-gib <GiB>` override either one. Other targets
  refuse both options.
- `--return-on-input` makes `mj prompt` and `mj wait` return as soon as
  the agent asks for structured input, with the outcome `input_required`.
  Answer with `mj elicitations` and `mj respond`, then wait again.
- By default, `mj transcript` omits `tool` and `terminal` entries. Repeat
  `--role` to select several kinds of entry from `user`, `agent`, `thought`,
  `tool`, `terminal`, `plan`, `plan_proposal`, and `system`. To include every
  kind, list all eight roles; there is no `--all-roles` option. `--finished-only`
  selects closed agent messages and can be combined only with `--role agent`;
  it implies the `agent` role when no role is given.
- `mj events` prints durable session events as line-delimited JSON, following
  new events until you stop it. `--after-seq` replays from that sequence first.
- `mj usage` reads recorded token usage for a session.
- `mj put-file` uploads a file, or standard input with `-`, into an idle
  session's workspace. It refuses to replace a file unless you pass
  `--overwrite`.
- `mj fetch` copies a file, or a directory as a zip archive, from a session's
  target to this machine and prints where it landed. See below.
- `mj models` lists the models and efforts a profile offers, after the profile's
  `models` allow-list; `--unrestricted` lists everything the harness advertises.
  Without `--profile` it aggregates every enabled profile: one row per model and harness, displaying `<model> [<Harness>]` and naming
  the profiles that offer it; JSON includes `harness` and `harness_name`;
  `--with-disabled` includes disabled profiles in the aggregate.
  Usage-priced profiles
  include known per-million-token rates; subscription and unknown billing modes
  are labeled without per-token prices. JSON includes a `billing` field and a
  `price` object or `null` for each model.
- `mj hosts [--host <name>] [--json]` prints the daemon's latest reading of each
  host's CPU, memory, and disk: one row per physical host or EC2 fleet, with the
  targets that share it. Run it before creating a session on a busy machine, or
  from a script that picks a target. `--host` takes a host or one of its target
  names. It reads the daemon's last sample and does not contact the host itself,
  so the dashboard's numbers can differ by one refresh.
- `mj quota` prints the daemon's latest quota reading for every enabled profile,
  or one with `--profile`: billing mode, each reported window with what remains
  and its reset, and how long ago the value was fetched. A profile whose quota
  cannot be read says why. `--refresh` asks the daemon to probe again and waits
  for the fresh cycle before printing. `--with-disabled` includes disabled
  profiles, asking the daemon for a one-off probe of any that have no reading.
  JSON carries each profile's full report
  for scripts that back off before a profile runs out.
- `mj set-config` applies user-settable session settings the harness advertises,
  such as the model or effort. The target permission policy owns permission
  settings; use plan mode to enter or leave Plan.
  Without `--key` and `--value` it lists the settings the session's agent
  offers, with their choices.
- `mj mcp` adds, lists, or removes the stdio MCP servers every session
  receives in addition to Mjolnir's own. `add` takes the command and its
  arguments after `--`, and `--env-from-secret KEY` keeps a credential in
  `secrets.toml`. New sessions pick up a change automatically; apply it to a
  running session with `mj restart` or a stopped one with `mj resume`. A
  server must be installed on the session's target. See
  [MCP servers](/profiles/#mcp-servers).
- `mj ui` changes what an open dashboard shows, as if you had pressed the keys,
  so an agent you ask to "maximize the Profiles pane" or "turn the bell off" can
  do it for you. `pane` sets one support pane's size. `show` opens a session in
  the main conversation, or in a new pane to its right or below. `settings`
  opens Settings on the page of the first change with every change filled in
  but not saved: review it and press Save, or press Esc to discard it. Paths
  are the configuration file's keys joined with dots, such as
  `notify.bell=false`, `theme=dark` or `advanced.auto_afk_minutes=30`. A value
  that reads as JSON is used as JSON, anything else as text, and `null` clears
  a field. The whole request is checked first: an unknown setting or value is
  refused with the reason, and nothing changes. With no dashboard open the
  command fails and says so. A request that arrives while a dialog is open
  waits until the dialog closes.

`mj diff` prints a tracked diffstat and a separate list of untracked files.
Pass one or more checkout-root-relative paths to see a unified patch for those
tracked files. The patch includes committed, staged, and unstaged changes.
Use `--` before a path that starts with a dash. Use `mj fetch` to read untracked
files.

The comparison uses the recorded launch base. Pass `--base` to compare against
another Git commit or revision without changing the recorded base. An unknown
revision is refused. `--json` includes the resolved `base` and `head` commit
IDs. A summary also includes tracked files and their line counts, up to 500
untracked paths, and the full untracked count.

When `head_descends_from_base` is false, the session's HEAD is no longer a
descendant of the base, so the diff includes history changes as well as
session work. In text mode, `mj diff` reports this on standard error.

On a branch that has no commit, for example after `git switch --orphan`, `head`
is empty. The comparison still uses the base, so files that are only in the base
show as deleted. When the session also has no recorded base, the comparison is
with an empty tree, and `base` is empty too.

Every session lives in a workspace that the dashboard and the web viewer list,
so `mj new` needs `--workspace <name>` (or `--workspace-id <id>`). Without it,
`mj new` fails, lists the instance's workspaces with their session counts, and
says how to create one. A fresh instance has no workspace. Run `mj workspaces
create <name>` first. It selects the workspace when the name already exists, so
a script can run it every time:

```sh
mj workspaces create agents
mj new --workspace agents --project-directory . "Fix the failing test"
```

The terminal dashboard still names its first workspace after the directory it
was started in. A store from an earlier release that holds sessions made
without a workspace lists them in a workspace named `default`.

`mj sessions` lists top-level sessions by default. Add `--all` to include
Mjolnir sub-agents.

These commands run one Mjolnir session as a subagent: `mj new` starts it with a
first prompt and prints its id, `mj wait` blocks until the turn ends and prints
the outcome, the elapsed time, the number of tool calls, and the agent's final message,
and `mj prompt` does both for the next prompt. A prompt comes from the
positional argument, from `--prompt-file`, or from standard input when the
argument is `-`; `mj message` takes its text the same way.

Each command has one behavior: `mj prompt` always waits, and `mj message`
never does.

`mj prompt --session <id> <text>` sends the text as your prompt and waits for
that turn to end. Before it waits, it prints `turn N` on standard error, so if
the wait is cut off you can go on with `mj wait --session <id> --turn N`. With
`--json`, standard output holds only the wait's result. `--command-id <id>`
makes the send safe to retry: after an ambiguous reply, run the same command
with the same ID and you get the same turn, not a second prompt. The retired
`--wait` flag is still accepted and changes nothing. Because a prompt sent this
way reads exactly as your own, `mj prompt` refuses to run inside a session
(when `MJ_SESSION_ID` is set); an agent sends with `mj message` and follows
with `mj wait`.

`mj message --session <id> <text>` sends and returns. From your own shell
(`MJ_SESSION_ID` not set), it submits the text as your prompt, just as
`mj prompt` does: the session starts a turn with it, takes it into the running
turn, or queues it. It prints `turn N`; follow it with
`mj wait --session <id> --turn N` when you want the result. `--command-id <id>`
makes it safe to retry in the same way. Inside a session (`MJ_SESSION_ID`
set), `mj message` sends a message to another top-level session, or to one of
the caller's own sub-agents. Messages from sessions show the sender's title and
full ID, with a reply instruction, and `--command-id` identifies the message
across retries.

The first line of a wait says how the turn ended in the same words as
`mj sessions --session <id>`, for example
`turn finished (completed, end of turn) in 5.3s · 4 tool calls` or
`turn error (failed: harness inactive) in 30.3s`. The tool-call count appears
when the turn made any. The line carries no turn number: the number `mj prompt`
and `mj message` print is the handle `mj wait --turn` takes, not a count. With `--json`, the
`stop_reason` field keeps the harness's own spelling, such as `EndTurn`, and
`turn_id` and `tool_calls` are separate fields.

`mj wait` answers one of two questions:

- `mj wait --session <id> --turn <turn-id>` waits until that turn has ended and
  says how. The turn ID is the number `mj new` and `mj message` print. A server
  retry of the turn is part of it, but nothing that starts new work is: not a
  turn the agent starts on its own, and not background work it left running.
  When the session is still busy as the wait answers, the first line ends with what it is doing, in the dashboard's words,
  for example
  `turn finished (completed, end of turn) in 5.3s; the session is not idle: [BG 2m10s]`.
  `--json` carries it as `next`.
- `mj wait --session <id>` without `--turn` waits until the session settles:
  the agent is idle, nothing is queued, and the session can take a prompt. That
  includes turns the agent starts on its own, so it can keep waiting long after
  your prompt's turn ended. To learn when your prompt's turn ended, pass
  `--turn`, or use `mj prompt`.

`mj resume` continues a session that `mj suspend` suspended. The session keeps its
id, its transcript, and its work; Mjolnir provisions a fresh target and restores
the verified checkpoint. Every selector is optional: the session's own record
supplies the profile, the target, and the workspace, so `mj resume --session
<id>` is the whole command for continuing where you left off. `--profile` and
`--target` resume somewhere else, and `--queue` decides whether prompts queued
when the session was suspended are started or discarded (`start` by default).

`mj resume --history <history-id>` continues a session found in the
history index, whoever ran it, so an agent that searched for earlier work
does not have to decide what kind of row it found. Mjolnir takes one of three
branches and says which one it took. A Mjolnir session it still has a record of
is resumed exactly as `--session` resumes it. A Mjolnir session whose record the
archive job destroyed is restored: a new session starts with a compacted
hand-off from the indexed transcript, using `--profile` and `--target` when
given and the profile and target recorded in the index otherwise. Another tool's
session (Claude Code, Codex, Kimi Code, Grok Build, Muse) is imported from that
harness's own home and then resumed, which needs the session to still be there;
the error names the indexed path so you can import it by hand if it is not.
`--history` and `--session` are mutually exclusive, and `--json` answers with
`action` (`resume`, `restore` or `import`), `session_id` and `wiki_id`.

`mj sessions --session <id>` accepts a history ID too. An id that names no
Mjolnir session is looked up in the index and reported as `mine`, `archived` or
`native`, with the tool, the indexed path and the Mjolnir session id when there
is one, so an agent can explain what it found before it continues it.

The command answers as soon as the daemon has taken the session, because
restoring an archive takes minutes. Follow it with `mj wait --session <id>`,
which blocks while the resume runs and reports the reason if it fails, and then
`mj set-config`, `mj prompt` and `mj message` as for any live session. A session that is
already running is refused: suspend it first. `mj move` is the command for a live
session that should continue elsewhere.

`mj sessions --json` and `mj sessions --session <id> --json` include
`background_tasks`, with each task's opaque `id`, `command`, `started_at_ms`,
and `can_stop`. Use `mj stop-task --session <id> <task-id>` to stop one task,
or `--all` to request stops for every currently listed stoppable task.
Unsupported tasks are skipped and reported. With `--json`, the result contains
`session_id`, `accepted_task_ids`, `skipped_task_ids`, and a `failures` object
mapping task IDs to errors. All selected stops are attempted; any failure makes
the command exit nonzero. Acceptance does not establish that the task has exited:
inspect the session again to confirm it disappeared.

`mj suspend` saves a verified recovery copy and releases the environment. The
copy keeps Git state only: branches, tags, stashes, commits, staged and
unstaged changes to tracked files, and linked worktrees. Untracked files are
lost unless they are `git add`ed first. Git-ignored files are never kept.
`$MJ_KEEP_DIR` is not saved. A raw checkout stays on disk when its worker is
removed. Pass `--dry-run` to inspect untracked files, in-progress Git
operations, and estimated snapshot size without suspending; pass
`--discard-untracked` or `--abort-operation` to give explicit consent for those
losses on a managed checkout; pass `--without-checkpoint` (adding `--yes` when
no prior checkpoint exists) to stop a session and release its environment
without taking a new checkpoint. `mj suspend` reports acceptance; follow it with
`mj wait --session <id>` to observe completion or a reported failure. A
session's active Mjolnir sub-agents are stopped without a recovery copy of their
own, and only the session is suspended. When some of them have not handed back
their reports, `mj suspend` prints a warning on standard error, such as
`warning: 2 sub-agents have not handed back; suspending stops them`. With
`--json` the answer carries `stopped_subagents`, `subagents_not_handed_back`,
and `warning` (omitted when there is none). When the session resumes, its agent
is told which sub-agents were stopped. `mj interrupt-turn` interrupts only the
current turn and keeps the session available for another prompt. `mj restart
--session <id>` restarts the session's agent harness in place without moving or
rebuilding its checkout. A suspended or failed session has no running
agent; use `mj resume` for it.

`mj purge-untracked` rewrites legacy (pre-origin-delta) checkpoints of stopped
sessions to replace stored untracked-file payloads with empty archives while
keeping tracked Git history and transcript state intact. A file removed with
`git rm --cached` but left on disk counts as untracked, as it does in Git, so
the purge deletes its stored copy too. Select one session with
`--session <id>` or every stopped session with `--all`; pass `--dry-run` to
estimate reclaimed on-disk bytes without modifying archives. Sessions that are
running, already use origin-delta format, or whose archive is referenced by
durable recovery state are skipped and reported.

`mj review start` reviews the turn a session just finished with the session's
reviewer, as `/review` does in Prompt. It also works when review before push is
off for the session, using the configured reviewers. It answers once the review has opened,
which can take a few minutes while a reviewer is chosen and started, and fails
with the reason when the session is still working, has queued prompts, is a
sub-agent, or has no usable reviewer. `mj review status` prints the open
review's status, reviewer role, and verdict, or `no review is open`.
`mj review show` prints a finished review's per-reviewer output, including each
reviewer's profile, model, effort, full handback, verdict, and usage. It keeps
working after the reviewer sessions are destroyed, which happens when their role
ends. Without `--review` it shows the newest finished review; pass the review id
a verdict message names to read an earlier one. The conversation prompt stays
available while the review runs. See [Code review](/turn-review/).

`mj destroy` permanently removes the live session record, environment, and
recovery archive. Its conversation is indexed in the history index first:
`mj sessions --session <id>` can find the archived conversation, and
`mj resume --history <id>` starts a new session from it. That restores conversation
context, not the deleted checkout or unexported files.
New managed clones have no branch in the source repository. `mj close` was removed: use `mj suspend` to keep the session, or `mj destroy` to
remove it (this replaces `mj close --force`). `mj cancel-turn` was removed too;
use `mj interrupt-turn`. Both old names fail with a notice naming their
replacement and perform no lifecycle action.

`mj export` writes a patch or a bundle to `--out`, or to standard output when
no file is named. Patch exports include all tracked changes. Use `mj fetch` to
read untracked files. `--kind branch` pushes the session's work and reports the
branch and remote instead. With `--json` and `--out`, `mj export` prints one
object with the `path`, the `bytes` written, and the `format` (`patch` or
`bundle`); with `--json` and no `--out` the export itself is still the output.

`mj fetch` reads a path on a session's target, which may be another host or a
container, so one session can read evidence another session cites. A relative
`--path` resolves in the directory the session's agent runs in; an absolute
one is read as the target spells it. After symlinks are resolved, the path
must lie in the session's workspace, its sub-agent report directories, or the
target's temporary directory. A file is copied as it is. A directory arrives
as a zip archive; symlinks inside it are stored as links, not followed. Fetch
imposes no size limit. The
copy lands in `$TMPDIR/mjolnir/<session>/` followed by the path on the target,
with `.zip` after a directory's name, and `mj fetch` prints that local path.
For example, `mj fetch --session d8443f17… --path /tmp/rust-veto-cf` prints
`/tmp/mjolnir/d8443f17…/tmp/rust-veto-cf.zip`. With `--json` it prints the
local `path`, the `kind` (`file` or `directory`), the `source` path on the
target, and the `bytes` written. `--stdout` writes the file, or the zip
archive, to standard output instead. File and archive payloads pass through
temporary files and I/O chunks rather than whole-payload memory buffers. If
the daemon restarts during a download, the CLI reconnects and retries it
automatically; a partial download is never published or written to stdout.

`mj fetch --ls` lists the path on standard output instead of copying it: a
directory's entries in name order, or the file itself. Each line gives the size
in bytes (`-` for a directory), the modification time in UTC, and the name,
with `/` after a directory and `-> target` after a symlink. Symlinks are listed,
not followed. With `--json` it prints the resolved `path` and an `entries`
array; each entry has `name`, `kind` (`file`, `directory`, `symlink`, or
`other`), `size`, `modified` (RFC 3339, or null when the target records none),
and `target` for a symlink.

On Linux a file name can hold bytes that are not valid UTF-8. The listing then
shows `�` in the name and, after it, the options that fetch the entry, such as
`(--encoded --path /tmp/caf%E9)`; with `--json` the entry has that path as
`encoded_path`. `--encoded` says that `--path` is percent-encoded. In the local
copy's path, a digest that starts with `mj-fetch-` stands for such a name, and
for a name that itself starts with `mj-fetch-`.

In a directory's zip archive a digest stands only for a name that is not valid
UTF-8. The entry's comment, which `unzip -l` shows, is then the exact name,
percent-encoded; files inside a renamed directory do not repeat its name. The
digest also stands for such a name in a symlink's target, so that links between
the archive's files keep working. The link's comment is then its exact name,
` -> `, and its exact target.

`mj transcript` pages by `--after-seq`; use the response's `next_after_seq` for
the next page.
The selected roles are filtered before the page limit. The cursor advances
across entries outside that selection, so a page with no matching items can
still make progress. `latest_seq` is the newest sequence in the full transcript.
`--limit` sets a target number of matching items per page; tied entries with
the same sequence stay together, so a page can exceed the target.

With `--finished-only`, `next_after_seq` is an exclusive resume cursor for the
finished agent prefix: it never passes the sequence of the earliest currently
open agent message. If the page reaches that open message, the cursor stops at
the preceding sequence; poll again with that exact cursor, and the message is
returned after its body reports `streaming: false`. If the page limit is
reached first, the cursor is the last returned sequence. With no open agent
message remaining, it can advance across non-agent rows to `latest_seq`, even
when the page has no items. Here, "finished" means the stored stream was closed
at the time of the read. ACP can still append late chunks to the same
`stable_id`; a consumer that deduplicates only by `stable_id` may ignore that
later revision.

Each command in this section except `mj events` and `mj respond` takes
`--json` to print its JSON result. For `mj transcript`, the server applies the
default role selection or the repeated `--role` selection before paging, and
returns `next_after_seq` and `latest_seq` with the response. `--finished-only`
filters agent messages and uses the finished-prefix cursor described above.
`mj events` always prints JSON lines.
`mj login`, `mj go`, and the
`mj daemon` commands do not take `--json`. The commands in this section are
clients for the [HTTP API](/api-reference/), which documents the routes,
the wait outcomes, the export preconditions, and the bearer token these
commands read. `mj api-info` prints the base URL; `mj api-token` prints the bearer token.

`mj new --workspace-id` selects an existing workspace by ID; `--workspace` selects by name. `--project-directory` selects the project path, `--title`, `--model` and `--effort` set the initial session choices, and `--prompt-file` reads the initial prompt from a file. `--json` prints the result as JSON. `--no-github-credentials` withholds credentials from the session and its children. `--orchestrators` enables orchestrators for Mjolnir sub-agents on new or moved sessions.

`mj event` queues an external mailbox event with an optional idempotency key; `--wake` starts a turn if idle. `clear-queue` cancels queued prompts, and `notices` reads retained cleanup notices, including after destroy. `suspend --history-only` saves history for a fresh checkout; `--fix-blockers` resolves eligible Git blockers. `--without-checkpoint` skips a fresh checkpoint, with `--yes` confirming when no verified checkpoint exists. `--dry-run` inspects losses without changes, and `--json` emits the result.

See [notifications](/notifications/), [usage and quota](/usage-and-quota/), and [GitHub watch](/github-watch/).

## Operator environment variables

Most behavior belongs in [configuration](/configuration/). These environment variables select filesystem locations or companion binaries before configuration loads:

| Variable | Purpose |
| --- | --- |
| `MJ_CONFIG_DIR` | Directory containing `config.toml`; overrides the platform config directory. |
| `MJ_DATA_DIR` | Root for Mjolnir's database, logs, archives, and other local state. |
| `MJ_WORKER_BINARY` | Explicit target-compatible worker binary. |
| `MJ_WORKER_DIR` | Directory searched for bundled worker binaries. |
| `MJ_WORKER_URL` | Remote worker URL fallback; it may contain `{target}` and requires `MJ_WORKER_SHA256`. |
| `MJ_WORKER_SHA256` | Required 64-character hexadecimal digest when `MJ_WORKER_URL` is set. |
| `MJ_VOICE_WORKER` | Explicit local voice-worker executable. |
| `CODEX_HOME` | Codex home used by setup discovery and native import. |
| `CLAUDE_CONFIG_DIR` | Claude Code home used by setup discovery and native import. |
| `KIMI_CODE_HOME` | Kimi Code home used by setup discovery and native import. |
| `GROK_HOME` | Grok Build home used by setup discovery and native import. |
| `DSH_ACP_DATA_DIR` | DSH profile home used by setup discovery and sessions; native DSH state lives in its `dsh-home/` subdirectory. |
| `DEEPSEEK_API_KEY` | DSH's API key, passed to DSH sessions when DSH's own credentials hold none. It outranks the profile's `environment`. |
| `XDG_CONFIG_HOME`, `XDG_DATA_HOME` | Muse configuration and external native session storage roots, respectively. |
| `GH_TOKEN` / `GITHUB_TOKEN` | GitHub token synced into every live session that has GitHub credentials, when neither `[github] session_token_path` nor `[github.app]` is configured. |
| `SLOPCOP_TOKEN` / `SLOPCOP_SERVICE` | slopcop login synced into every live target except a bare runtime on this machine. They outrank the login `slopcop login` stored, as they do for slopcop itself. |
| `GIT_SSH_COMMAND`, `GIT_SSH` | Git uses `GIT_SSH_COMMAND`, then `core.sshCommand`, then `GIT_SSH` (an executable without arguments). Set these on each machine that runs Git. Mjolnir does not forward them to SSH hosts. With none set, the clone cache trusts a new host key on first use. |
| `RUST_LOG` | Controller logging filter. |

Setting `MJ_WORKER_URL` requires `MJ_WORKER_SHA256`; an unverified downloaded worker is not accepted. A digest set without a URL is ignored.

Run `mj <command> --help` for the installed version's exact spelling and option summary. Continue to [troubleshooting](/troubleshooting/) for logs, target diagnosis, and common command failures.
