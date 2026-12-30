---
title: Troubleshooting
description: Diagnose Mjolnir setup, authentication, PATH, terminal keys, targets, web access, checkpoints, and recovery.
---

Start with Mjolnir's own diagnosis. Its checks share the same configuration and
target validation code used during setup and launch, so their remediation is
more useful than a generic package checklist.

## The doctor-first loop

Run the machine-readable report:

```console
mj doctor --json
```

Then:

1. Follow every check whose status is `fixable`.
2. Run `mj doctor --json` again.
3. Repeat until no check is `fixable`.
4. If you use containers, finish with an end-to-end disposable target test:

   ```console
   mj doctor --json --smoke
   ```

`--smoke` goes beyond static prerequisite checks for Podman, Docker, and Apple
container, on this machine or over SSH: it launches, executes in, and removes a
disposable container. It does not smoke-test a bare runtime on any machine. The Docker test also proves the writable OverlayFS attachment path
and cleanup.

For a self-contained handoff to another coding agent, generate the platform
instructions and include the latest JSON report:

```console
mj doctor instructions --platform linux
# or
mj doctor instructions --platform macos
```

The human-readable `mj doctor` output is convenient at a terminal; JSON is
better for exact check IDs, automation, and issue reports. A warning can still
matter, but only `fixable` means the doctor loop has not converged.

`mj doctor` reports a problem when Git on the controller or a configured SSH bare target
is older than 2.39.5. Upgrade Git on the named machine. Before-push review
cannot review merged work with an older version.

## Configuration is missing, invalid, or from a newer build

If `config.toml` does not exist, run `mj` and open **prefix+s Settings** to add or detect
an agent profile. Local target choices are supplied automatically.
Managed container sessions also need a bundle; a bare session selects
an existing directory instead. Only an SSH bare directory must be a committed
Git project.

For a TOML error, fix the exact path and type named by `mj doctor`. Mjolnir's
schema rejects unknown fields rather than silently ignoring a misspelling. See
the [Configuration reference](/configuration/) for every field.

An older Mjolnir refuses to load a configuration last written by a newer build.
Update Mjolnir, or use the newer build; do not lower the `version` value by
hand.

## A bare clone does not contain my local changes

When **Create isolated checkout** is checked for a new bare session, Mjolnir
creates an independent clone. Source changes do not enter that clone. If you
expected to see uncommitted files from the selected directory, inspect them
there, in the selected checkout on the local or remote target:

```console
git -C <project-directory> status --short --untracked-files=all
```

For a network-backed clone, commit and push the work and select the branch
that contains it; the default is the remote's default branch. To work directly in the selected
directory with its current changes, uncheck **Create isolated checkout** on the
final review. See [Targets](/targets/#bare-runtimes)
and [Workspaces and bundles](/workspaces-bundles/).

## A harness profile is not authenticated

Run the login through Mjolnir so it uses the configured profile home:

```console
mj login --profile <profile-id>
```

If exactly one profile exists, `--profile` is optional, but naming it removes
ambiguity. Then rerun `mj doctor --json`. If doctor still reports no usable
authentication:

- confirm that `[profiles.<id>].home` points to the home used by that harness
  account;
- make sure the harness login completed and wrote its normal authentication
  marker beneath that home;
- check that the profile kind matches the files in the home; and
- resolve any executable or `PATH` failure before repeating login.

A DSH profile has no login, and `mj login` refuses it. It authenticates with
`DEEPSEEK_API_KEY`: the key saved in DSH's own `.credentials.yaml`, then the
environment Mjolnir started with, then `.env` in the DSH home, then the
profile's `environment`; `mj doctor` and the refused session say how to
supply it. Export the key before running `mj`, or run `mj daemon restart` after
exporting it in a new shell.

For unattended or concurrent Claude Code sessions, prefer a long-lived setup
token:

```console
mj login --profile <claude-profile-id> --setup-token
```

It avoids competing session copies trying to rotate the same single-use OAuth
refresh grant. Credential behavior and its limits are explained in [Security
boundaries](/security/); profile fields are in [Profiles and
harnesses](/profiles/).

### GitHub authentication fails inside a target

GitHub token sync covers live sessions on every target, including raw sessions
on this machine. A session created without GitHub credentials receives no
token. For any other session, the token comes from the first of these that is
configured on the daemon host:

- `[github] session_token_path`: check that the daemon can read the file and
  that its token can reach the repository.
- `[github.app]`: check that the [App](/github-app/) is installed on the
  repository with the permissions the session needs.
- Neither: the daemon uses `GH_TOKEN`, then `GITHUB_TOKEN`, from the
  environment that started it, then its `gh` login (check it with
  `gh auth status`). A variable outranks `gh auth login`, so correct or unset a
  stale one in the environment that starts the daemon, then run
  `mj daemon restart`.

A corrected token reaches running sessions at the next synchronization.
Mjolnir does not copy SSH keys, so use HTTPS Git URLs in isolated targets.

For a repository configured with `local`, isolated sessions resolve its default
network fetch and push remotes. Check those URLs and the fetch remote's
advertised default branch. Local unpublished commits and dirty files are not
copied, so cleaning the host working tree does not fix a remote-authentication
failure. Repositories without network remotes require a raw local session.
Legacy host-bridge checkpoints cannot resume; start a new network-backed
session. See [Workspaces and bundles](/workspaces-bundles/).

## The harness exists in a shell but Mjolnir cannot launch it

Mjolnir starts the account's shell once per worker to learn the environment a
session should have, and it starts it the way a terminal does: as an interactive
login shell. The startup files a terminal reads — `~/.zprofile` and `~/.zshrc`
for zsh; `~/.bash_profile` and `~/.bashrc` for bash; or `~/.tcshrc`/`~/.cshrc`
and `~/.login` for tcsh/csh — are read too, so a tool
that a version manager such as nvm, pyenv, asdf or mise puts on `PATH` is
visible to sessions.

Two things still differ from your terminal. A shell alias or shell function is
not part of the environment, so a tool that exists only as an alias or function
cannot be launched by a session. And a worker keeps the environment it discovered
when it started, so after changing a startup file, stop and resume the session
rather than expecting a running worker to reread it.

`mj doctor` reports which shell sessions start, how long that startup took, and
the `node`, `npm` and `npx` a session will find. Use it when a tool works in your
terminal but a session cannot launch it.

An explicit profile setting wins over discovery:

```toml
[profiles.my-profile.environment]
PATH = "/opt/my-tools/bin:/usr/local/bin:/usr/bin:/bin"
```

After changing a profile's environment, restart the worker or stop and resume
the session; an already running worker does not continuously reread shell
startup files. Bare sessions on this machine and SSH do not launch an
ambient harness from this path: they use the exact Mjolnir-managed version,
Node-based harnesses reuse compatible Node.js from the host. DSH manages
`@brokkai/dsh-acp@0.8.4` in its harness cache and needs Node.js 24.9 or newer;
Mjolnir supplies managed Node.js 24.24.0 when needed. A compatible `dsh-acp`
already on `PATH` may be reused. Kimi, Grok, Muse, and OpenCode likewise
download and verify their pinned artifacts without requiring `curl`, `tar`, or
a vendor shell installer. Mjolnir never invokes sudo for harness setup.

Container images must expose required tools on their ordinary image `PATH`.
Agent-requested `!` shell commands use `bash -lc`, so their environment can
differ from the worker and bridge environment. That distinction explains the
common case where `!which tool` succeeds but session launch says the tool is
missing. See [Custom container images](/custom-images/) and the profile fields
in [Configuration reference](/configuration/).

## The prefix key does nothing

Mjolnir's global commands run from a tmux-style prefix key (`ctrl+b` by
default): press it, release it, then press the command letter. If pressing it
does nothing, something between your keyboard and Mjolnir is intercepting it:

- **tmux or GNU screen**, run with their own default prefix (`ctrl+b` for
  tmux, `ctrl+a` for screen), consumes the key before Mjolnir sees it. Press
  it twice to send the literal key through, the same way you would reach any
  other application's own binding on that key from inside the multiplexer; or
  set a different `prefix` in `[keys]` so the two tools stop colliding.
- A terminal emulator or desktop environment can also bind the same key
  globally; check its keyboard shortcut settings if the multiplexer
  explanation does not apply.

Plain `?` still opens help while focus is outside Prompt, independent of the
prefix. See [Terminal surface](/terminal-surface/#prefix-key) for the full
default table and [Configuration reference](/configuration/#keys-keys) for
rebinding the prefix.

## A `[keys]` edit did not take effect

An invalid `[keys]` entry is a configuration error like any other, and it
names the exact field. At startup this is fatal: Mjolnir refuses to run until
the file is fixed. While Mjolnir is already running, the daemon reloads
`config.toml` continuously but keeps the last good configuration and only
logs a warning when a reload fails, so a broken edit can look like nothing
happened rather than like an error. Run `mj doctor` to see the current
validation error, or restart Mjolnir to have it reported at startup.

## A container target will not start

Run the smoke test before changing the Mjolnir configuration:

```console
mj doctor --json --smoke
```

Then follow the target-specific result:

- **Podman:** it must be rootless and have a valid subordinate UID/GID mapping.
  Run `podman info --format json` as the same user that runs Mjolnir and check
  that `host.security.rootless` is true and `host.idMappings.uidmap` covers
  container IDs 0 and 1, then follow [Podman for Mjolnir](/podman/). For
  container sessions on macOS, use Docker or Apple container.
- **Docker:** the CLI must reach a Linux daemon. Copy-on-write attachments need
  working OverlayFS support on the daemon's filesystem host. Run `docker info`
  and follow [Docker for Mjolnir](/docker/).
- **Apple container:** the controller must be Apple silicon on macOS 26 or
  newer. Mjolnir starts a stopped service automatically when launching a
  session and installs the default kernel if needed. See
  [Apple container](/apple-container/).
- **Apple container over SSH:** run
  `ssh <destination> /usr/local/bin/container --version` and
  `ssh <destination> /usr/local/bin/container system status --format json`
  as the configured user. Install the signed package on Apple silicon with
  macOS 26 or newer. Mjolnir starts a stopped service at launch. Mjolnir finds `container` through the Mac's system
  `PATH`, so no shell configuration is needed. See
  [Apple container](/apple-container/).
- **SSH Podman:** run the Podman prerequisite and image checks on the remote
  host as the same user selected by SSH. See [SSH and SSH Podman](/ssh/).
- **EC2:** check the host with `mj ec2 list --region <region>`, then verify its SSH
  connection and Podman runtime. See [AWS EC2](/aws/).

If the runtime works but the harness bridge does not, the image likely lacks a
required binary, Node version, writable Mjolnir directories, or ordinary
process `PATH`. Compare it with the contract in [Custom container
images](/custom-images/).

### An attached directory became read-only

This is expected when Mjolnir detects a filesystem that cannot safely host its
copy-on-write overlay, including NFS, SMB, FUSE, FAT-family filesystems, and an
already layered OverlayFS. The launch notice names the detected filesystem.

Move the source to a compatible local Linux filesystem if writes are required,
or keep it read-only and write results into the session workspace. A writable
copy-on-write attachment never writes back to the original source. See
[Container targets](/containers/).

## The web viewer is unavailable

Start with:

```console
mj daemon status
```

The status includes daemon version and PID, viewer state, URL, login code, and
the reason for any loopback fallback. Then check these cases:

- If the viewer is disabled, set `phone.enabled = true` and run
  `mj daemon restart`.
- Without trusted TLS, the viewer intentionally serves only on
  `http://127.0.0.1:3765` by default. It is not reachable from another device.
- Automatic tailnet access requires Tailscale MagicDNS and HTTPS Certificates.
  Enable them, then run `mj daemon restart`. First certificate issuance can
  take about 30 seconds.
- Explicit TLS requires both `phone.tls_cert` and `phone.tls_key`. Mjolnir
  refuses a non-loopback plaintext bind and a half-configured key pair.
- Five incorrect six-digit codes trigger a 30-second lockout; repeated
  lockouts grow to one hour. Wait for the reported lockout rather than retrying
  continuously.

See [Web UI](/web-viewer/) for setup,
[Security boundaries](/security/) for its authentication model, and
[Configuration reference](/configuration/) for `[phone]`.

## Bundle exports or upgrades keep waiting

Live bundle exports and worker replacement require a quiet boundary. A
session is not quiet while any of these remain:

- an active user prompt or autonomous harness turn;
- a queued prompt or configuration change;
- a user shell command;
- an agent-owned terminal or background command; or
- a checkpoint barrier already in progress.

Inspect the selected session and its queue. Cancel only work you are willing to
interrupt; a background command can be real agent work even after the last
visible response. Once all work ends, worker upgrades
observe the idle state automatically; retry a deferred bundle export. Read
[Durability and recovery](/durability/) for the exact guarantees.

## Suspension failed or a session needs recovery

A normal suspension will not destroy a target unless its recovery archive
passes the checksum and frontier gates. A suspension failure is therefore normally
non-destructive: read the exact checkpoint or target error, repair the storage
or connection problem, then choose **Retry suspension** in the failure dialog,
or run **Suspend session…** again from the command palette. If a fresh checkpoint remains
impossible but an older verified archive exists, the failure dialog also offers
**Discard changes since checkpoint…**. That removes the live target without a new archive and can lose every
change after the older checkpoint, but leaves the session resumable. **Destroy session…** is different: it removes the target, archive, and record
permanently.

If a managed target is still running but has disappeared from controller
state, scan without changing it:

```console
mj recover scan --json
```

Adopt the exact resource you recognize:

```console
mj recover adopt --session <session-id> --target <target-id>
```

Resources created before current ownership markers may also need `--profile`
and `--bundle`. Adoption reconnects to the existing worker and its newer
on-target journal; resuming only from an archive may be older.

A session can have more than one container on a target, for example when a move
was interrupted. `scan` then lists each one, with the container's name in the
last column. `adopt` does not choose between them: it lists the names and
changes nothing. Run the command again with the one you want:

```console
mj recover adopt --session <session-id> --target <target-id> --resource <name>
```

If Mjolnir already has the session, for example because an earlier `adopt`
finished after you lost the connection, `adopt` changes nothing and names the
session's state. It suggests a `mj recover destroy` command only when it finds a
worker that the session left behind on that target.

A worker is listed under the target that created it. If that target was renamed
or removed, or the worker does not say which one it was, `scan` lists the worker
under the first target that reaches it and names the others. Adopt it with the
`--target` whose settings match the ones it was created with.

`scan` does not read where a Podman worker keeps its workspace, so `scan --json`
always shows `container-layer` as its `workspace_storage`. `adopt` reads the
container's mounts and records the volume or host directory it finds, whatever
the target's current `workspace_storage` is. If it cannot read the mounts, it
stops before it saves anything.

A host directory made by a `host-helper` also needs its helper, which only the
target's settings name. If `adopt` says that the target does not manage the
workspace directory, run it again with a `--target` whose `workspace_storage` is
a `host-helper` with the root the message names. Add the `--resource` that the
message gives, which lets you use another target than the one that created the
worker.

Some workers on a bare SSH target do not record where their workspace is.
`scan` and `adopt` then warn that Mjolnir assumes a path from the target's
current `workspace_prefix`. If that setting has changed since the session was
created, put the old value back before you adopt the worker. Otherwise, closing
the session later leaves its real workspace behind.

Destroy an untracked resource only after confirming it is the right one and
that no newer work needs recovery:

```console
mj recover destroy \
  --session <session-id> \
  --target <target-id> \
  --resource <name> \
  --confirm <session-id>
```

The confirmation value must repeat the full session ID. `--resource` takes the
container's name or the EC2 instance's ID from the last column of `scan`, and
only a worker on a bare SSH target, which has neither, is destroyed without it.
Without it, `destroy` changes nothing and prints the complete command for each
container or instance it could remove. If this Mjolnir instance
has no ownership record for the environment, it stops only the worker and
reports the storage it can read. Before removing anything manually, check
whether other sessions share the environment. Sub-agents use their parent's
container, and Mjolnir does not check.

- For a Docker, Podman or Nitro container, the report lists the mounts that the
  engine shows, in two groups. The first holds the storage Mjolnir made for the
  container: the `<container>-tmp` volume, the `<container>-workspace` volume of
  a Podman or Nitro container, and the workspace directory of a Podman
  container when the target's `host-helper` gives it that path. Docker makes no
  workspace storage. The second group holds every other mount, which can be
  your attachments or directories, even one with a Mjolnir-like name. Leave those unless you
  know nothing else uses them. If the engine cannot be read, the stop still
  succeeds and the report says why.
- Remove the container first, then the storage Mjolnir made for it. The
  workspace storage holds the session's files, and removing it is permanent. A
  workspace directory that a storage helper made is removed with that helper's
  `destroy` command, and a volume with the engine.
- If the report lists no workspace storage, the session's files may be inside
  the container. Removing the container can then delete them permanently, so
  save the files you need first.
- Mounts are not everything. When Mjolnir owns an environment, closing it also
  removes storage that no mount shows: the `-backing` volumes behind Docker's
  `<container>-mount-<n>` overlay volumes,
  `~/.cache/mjolnir/docker-overlays/<container>` and
  `~/.cache/mjolnir/git/sessions/<session>` on the container host. A stop-only
  destroy leaves these too.
- For an EC2 instance, the report lists the disks as the scan found them, and
  whether each is deleted when the instance is terminated. AWS can leave this
  unsaid. Disks can change after the scan, so check them again before
  terminating the instance.
- On bare SSH targets and Apple containers, the report does not read storage. On
  bare SSH targets it names the worker directory and includes the workspace path
  only if the worker recorded a usable one.

For stopped, lost, or retryable sessions already present in the dashboard, use
the resume and recover actions described in [Session lifecycle](/sessions/).

## Native history is missing, but the checkout survived

When a session's provider-native history is lost (for example after a container
writable-layer loss or a deleted harness home) and no matching recovery
checkpoint exists, Mjolnir refuses to start a blank conversation under the old
session ID. It leaves the session in `Error`, keeps the surviving checkout, and
keeps the canonical Mjolnir transcript. Retrying `mj resume` will not recreate
the missing native history.

Keep the failed session intact until the work is rescued. Do not run
`mj destroy` first.

Read the surviving transcript from the controller store:

```console
mj transcript --session <old-id>
```

A replacement session can also read the earlier conversation with the
`mj-memory` `read_session` tool.

Find the session ID with `mj history sessions`. Inspect failed calls with `mj history actions --session <old-id> --failed`.

Inspect changes with `mj diff --session <old-id>`.

When the session's Git setup survived, push a recovery branch and start a fresh
session on it:

```console
mj export --session <old-id> --kind branch --branch recovery/<old-id>
mj new --workspace <workspace> --bundle <bundle> --branch recovery/<old-id> "Continue from session <old-id>..."
```

When the work is uncommitted, you have no push access, or the worker root was
wiped (for example the container writable layer was lost), export a patch, or a
Git bundle for committed history, and fetch any untracked files. Bring them
into a fresh session:

```console
mj export --session <old-id> --kind patch --out recovery.patch
mj fetch --session <old-id> --path <untracked-path>
mj new --workspace <workspace> --bundle <bundle>
mj put-file --session <new-id> --path recovery.patch recovery.patch
```

Apply `recovery.patch` inside the new session. On a bare target, start a fresh
session directly on the surviving directory with
`mj new --workspace <workspace> --project-directory <path>`.

`mj diff`, `mj export --kind patch`, `mj export --kind bundle`, and `mj fetch`
stage the control worker automatically when the old worker binary was wiped
with the container layer. `mj export --kind branch` requires the session's Git
setup to still be present on the target.

After you verify the replacement, remove the failed session:

```console
mj destroy --session <old-id>
```

Destroy indexes the conversation in the history index before it removes the failed
session's resources. See [What survives a failure](/durability/#what-survives-a-failure)
for the surrounding guarantees.

## Notifications and Web Push

Check OS notification permission and the browser's notification permission for
the site. Web Push requires a secure context: use HTTPS, or loopback HTTP on
the local machine. On iOS, add the Web UI to the Home Screen and open it there.
Check the device's push status and test delivery in the Web UI; see
[Notifications](/notifications/).

## Voice dictation

If dictation is unavailable, install `mj-voice-worker` beside `mj` or set
`MJ_VOICE_WORKER` to its executable. Allow microphone access and check the
selected input device; WSL may need a reachable WSLg Pulse server. For
transcription failures, check the reported error, which names what the daemon
transcribed with. Without a Codex profile signed in with ChatGPT or holding an
OpenAI API key, the daemon's own speech engine transcribes, and the first
dictation waits while about 250 MB downloads from GitHub: a failed download is
reported and the next dictation tries again. That engine needs the C++
standard library (`libstdc++`) on a Linux daemon host. See
[Voice dictation](/terminal-surface/#voice-dictation).

## Which build is running

The client you type commands into and the daemon it talks to are separate
programs and can be different releases, so a bug report should name both.

- **The client:** `mj --version` prints the release, for example `mj 3.2.0`.
- **The daemon:** `mj daemon status` prints the daemon's build on its first
  line, for example `(version 3.2.0+3c17f6cd, committed ..., built ...)`.
  The next line says `This daemon runs this build.` when the client is that
  same build; otherwise it describes the client's build beside the daemon's.
- **In the dashboard:** the Workspaces pane shows both. Its top border names
  the client (`MJOLNIR v3.2.0`) and its bottom border names the daemon the
  dashboard is attached to (`daemon 3.2.0+3c17f6cd`). The dashboard asks
  the daemon every two seconds, so the bottom border follows a daemon that is
  replaced while the dashboard stays open and is empty while none answers. A
  narrow sidebar shortens it to `daemon 3.2.0`.
- **In the web viewer and the desktop client:** both are served by the daemon,
  so the version they show (`Mjolnir v3.2.0`) is the daemon's.

Releases up to 3.1.0 were built from Mjolnir's original Rust source; see
[Moving from a Rust release](/install/#moving-from-a-rust-release).

## Collect useful diagnostics

When the built-in remediation is not enough, collect:

- `mj --version` and the first line of `mj daemon status`, operating system,
  architecture, harness profile ID, and target ID (see
  [Which build is running](#which-build-is-running));
- the latest `mj doctor --json` output;
- the exact launch, checkpoint, resume, or viewer error; and
- the newest `mj-daemon-*.log` under Mjolnir's platform data directory
  `logs/` subdirectory, which is the long-running daemon's own log;
  `mj-tui-*.log` and `mj-cli-*.log` files there are shorter-lived dashboard
  and one-shot command runs, retained separately.

Set `MJ_DATA_DIR` only when you intentionally override that platform data
directory. Worker connection failures include the worker exit record and the
tail of `worker.log` when Mjolnir can still reach the target, so preserve the
complete error chain. On Linux and macOS, a fresh worker start keeps the
previous run's log as `worker.previous.log` next to the current `worker.log`;
on Windows, each start writes its own `worker-launch-<id>.log`.

Do not attach raw harness authentication files, GitHub tokens, TLS private
keys, recovery archives, or a full profile home to an issue. Paths and
non-secret credential fingerprints can still be identifying; review diagnostic
output before sharing it.
