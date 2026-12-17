# Configuration reference

Mjolnir keeps per-user configuration in `config.toml`. Workspaces, sessions,
prompt history, per-session resource choices, drafts, and read markers live in
Mjolnir's state database instead; they are not fields in this file.

Open **Settings** with **prefix+s** to add or edit agent profiles, SSH
machines, projects, runtime overrides, and interface options. The command
palette (**prefix+:**) also provides **Manage agent profiles**, **Add
machine**, **Manage machines**, and **Manage runtimes**. **Add machine** asks
for the SSH destination of another computer (`user@host`, or a `Host` from the
SSH configuration), names the machine after the host, asks it what it can run,
and adds the runtimes found there; its page shows why when it does not answer,
and **Test** asks again. No setup command or file editing is required. **Detect
profiles** on the **Agent Profiles** page can import existing agent accounts
for review.

Standard local targets are supplied automatically: localhost, Podman, Docker,
and Apple container on macOS. Saved entries override their defaults. The new,
resume, and move target pickers check every target in the background, including
SSH connectivity. Pending or failed
checks block Next and show the reason; press **prefix+shift+r** to recheck after fixing it.
Checks do not start stopped services, and launch performs a final preflight.

Settings refuses to remove or rewrite configuration used by an active session;
add an alternative entry or stop the session first. Global defaults and profile
enablement remain editable. **Detect profiles** and **Detect runtimes** in Settings rerun discovery. You can also edit `config.toml` directly.

If an active session references a missing profile, bundle, or target, Mjolnir
still opens and marks that session as needing configuration repair. Select it
and press Enter for repair details, its retained transcript, or Settings.
The web session menu also provides repair guidance. Restore the named entry in
Settings and retry. **Detect profiles** can rediscover installations, but cannot
reconstruct an arbitrary deleted bundle or custom target. Other
sessions remain accessible, and configuration diagnostics do not change the
affected session's stored lifecycle state.

See [Profiles and harnesses](/profiles/), [Workspaces and bundles](/workspaces-bundles/),
and [Targets](/targets/) for the concepts behind these fields.

## Location and version

The default paths follow the operating system's configuration and data directories:

| File | Linux (default XDG directories) | macOS |
| --- | --- | --- |
| Configuration | `~/.config/mjolnir/config.toml` | `~/Library/Application Support/mjolnir/config.toml` |
| State database | `~/.local/share/mjolnir/postgres/` | `~/Library/Application Support/mjolnir/postgres/` |

The state database is a PostgreSQL database. Mjolnir runs a private server for
it unless [`[database]`](#state-database-database) names one of yours.

Set `MJ_CONFIG_DIR` to replace the configuration directory; Mjolnir appends
`config.toml` to it. `MJ_DATA_DIR` replaces the data directory.

Pass `--instance <name>` (short `-i`, or `MJ_INSTANCE=<name>`) to run a fully
isolated copy: configuration, database, daemon, and logs move under
`instances/<name>` inside the default directories. For `--instance dev`:

| File | Linux | macOS |
| --- | --- | --- |
| Configuration | `~/.config/mjolnir/instances/dev/config.toml` | `~/Library/Application Support/mjolnir/instances/dev/config.toml` |
| State database | `~/.local/share/mjolnir/instances/dev/postgres/` | `~/Library/Application Support/mjolnir/instances/dev/postgres/` |

On macOS, configuration and data share the same instance directory under
`Application Support`. Quote paths containing spaces when using them in a shell.
Each instance runs its own daemon, so parallel instances never share sessions.
The name may only use ASCII
letters, digits, `.`, `-`, and `_`. Explicit `MJ_CONFIG_DIR`/`MJ_DATA_DIR`
still take precedence over the instance directories.

Every current file starts with the required schema version:

```toml
version = 25
```

The top-level keys are listed below. The legacy `[mailbox] enabled` switch is
also accepted when reading and is saved under `[github.watch] enabled`.

| Key | TOML type | Required | Default | Purpose |
| --- | --- | --- | --- | --- |
| `version` | integer | yes | none | Configuration schema version; use `25`. |
| `sidebar_size` | string enum | no | `"standard"` | Shared Sessions sidebar size: `minimized`, `standard`, or `maximized`. |
| `language` | string enum | no | `"auto"` | Language of the interface (terminal, web viewer and desktop app): `auto`, `en`, `fr`, `es`, or `pt-BR`. `auto` follows the locale of the computer or browser (`LC_ALL`, `LC_MESSAGES`, `LANG` or `LANGUAGE`, or the system's own language setting on Windows and macOS) when Mjolnir is translated into it, and shows English otherwise. |
| `sessions_side` | string enum | no | `"left"` | Place the Sessions sidebar on the `left` or `right`. |
| `show_stopped_sessions` | boolean | no | ignored | Retired. It is accepted when reading configuration files but has no effect and is omitted on the next save. Suspended sessions are listed in the resume dialog. A stopped session whose failure needs you also stays in Sessions until dismissed, resumed, or destroyed. |
| `spinner` | string enum | no | `"scan"` | Activity animation: `scan`, `pulse`, `wave`, `bars`, `shimmer`, or `globe`. |
| `theme` | string enum | no | `"midnight"` | Terminal color palette: `auto`, `midnight`, `light`, `darcula`, `high-contrast`, `high-contrast-light`, `colorblind-dark`, `colorblind-light`, `catppuccin-mocha`, `catppuccin-latte`, `campbell`, `one-half-dark`, `one-half-light`, `solarized-dark`, `solarized-light`, `terminal-dark`, `terminal-light`, or `mono` (no colors). `auto` asks the terminal for its background color at startup and uses `midnight` on a dark background and `light` on a light one, or `midnight` when the terminal does not answer. The colorblind palettes keep failures distinct from success and warnings with red-green or blue-yellow color blindness. The Campbell, One Half, and Solarized palettes match the Windows Terminal schemes of the same name; `terminal-dark` and `terminal-light` use the terminal's own background and 16 ANSI colors, with a neutral gray for secondary text. A non-empty `NO_COLOR` environment variable selects `mono` regardless of this setting. |
| `phone` | table | no | default `[phone]` values | Browser viewer settings. |
| `advanced` | table | no | default `[advanced]` values | Optional terminal display settings. |
| `notify` | table | no | default `[notify]` values | How the terminal dashboard reports sessions that need you. |
| `guardian` | table | no | default `[guardian]` values | Tool approval guardian settings. |
| `images` | table | no | empty | Published project image repository and bundle assignments. |
| `mcp` | table | no | empty | Stdio MCP servers every session receives. |
| `review` | table | no | default `[review]` values | Reviewer settings for push review. |
| `jev` | table | no | enabled | Hosted turn classification and the quota recovery that depends on it. |
| `daemon` | table | no | runs on the host | Where the daemon runs: on this computer, in a container, or on an SSH host. |
| `database` | table | no | a private server | The PostgreSQL database that holds sessions and workspaces. |
| `sessionwiki` | table | no | default `[sessionwiki]` values | Session History index and automatic archiving. |
| `keys` | table | no | default `[keys]` values | The prefix key and every command's key bindings. |
| `profiles` | table of named tables | no | empty | Named harness accounts and homes. |
| `bundles` | table of named tables | no | empty | Named repository sets for managed targets. |
| `github` | table | no | App absent; watcher enabled | GitHub App credentials and event watcher settings. |
| `machines` | table of named tables | no | empty | Named hosts sessions run on. `local` is implied even when it is absent. |
| `targets` | table of named tables | no | empty | Named runtimes, each naming the machine it runs on. |
| `subagents` | table | no | default `[subagents]` values | Global task choices and limits for Mjolnir-owned child agents. |
| `build_cache` | table | no | none | Legacy compatibility input. A global opt-out is migrated to the existing machines and omitted on save. |

The terminal Settings screen groups the prefix key, `language`,
`sessions_side`, `spinner`, and `theme` under **Interface**. This is a
presentation grouping: the prefix remains at `keys.prefix`, while the other
four fields remain at the top level in `config.toml`.

A missing or empty file is treated as the default configuration at version 25. Older
versions acquire defaults in memory and upgrade on the next ordinary save. Unknown
fields in the current top-level, viewer, review, profile, bundle, and repository
schemas are errors. If a file declares a version newer than this build
understands, Mjolnir salvages the sections it can read but treats the file as
read-only. `mj doctor` reports that state; update Mjolnir before changing it.

Profile, bundle, repository, machine, and runtime IDs all use the same rule: 1–64 ASCII
letters, digits, `.`, `-`, or `_`. The IDs `.` and `..` are not allowed. IDs are
the TOML table names, for example `work` in `[profiles.work]`.

Sessions are created explicitly through the New session wizard or the CLI/API.
Opening an empty workspace does not create a session. Older `[startup]` settings
are ignored and removed the next time configuration is saved.

## Advanced display options `[advanced]`

The optional `[advanced]` table controls detail that is useful while diagnosing
activity without changing how sessions run:

```toml
[advanced]
detailed_activity_clocks = false
session_order = "project"
# symbols = "ascii"
```

| Field | TOML type | Default | Behavior |
| --- | --- | --- | --- |
| `detailed_activity_clocks` | boolean | `false` | When enabled, normal session rows and the conversation header show separate turn, step, and background clocks. |
| `session_order` | `"project"` or `"priority"` | `"project"` | `project` groups sessions under a heading per project in creation order. `priority` lists sessions that need you first (waiting, failed, unread, working, idle) with no project headings. |
| `tool_output` | `"grouped"` or `"inline"` | `"grouped"` | Fold completed calls together or show calls inline. |
| `tool_output_lines` | integer | `5` | Inline output rows including the omission marker; zero hides output. |
| `auto_afk_minutes` | integer | `0` | Minutes without operator input before AFK; zero disables it. |
| `symbols` | `"unicode"` or `"ascii"` | unset | Which glyphs the dashboard draws status marks, borders, chart bars, and separators with. Unset follows the terminal: ASCII when `TERM` is `linux` or the locale (`LC_ALL`, `LC_CTYPE`, `LANG`) names no UTF-8 encoding, Unicode otherwise. |
| `implementation` | `"rust"` or `"go"` | unset | Left over from v3.1.0, which offered the Go build beside the Rust one; leave it unset. Mjolnir is released as the Go build only, and the move from a Rust install is one way: the Go build upgrades the store and the Rust build cannot open it afterwards. `"go"` changes nothing, and `"rust"` is ignored with a notice that says so. Settings shows the field only when the file already sets it, so it can be cleared. |

The terminal Settings screen edits these settings under **Advanced**. Detailed
clocks do not change how sessions run: the normal `Running` status continues
across the originating turn and its background work.

## Keys `[keys]`

The optional `[keys]` table rebinds the prefix key and every command it
drives. Mjolnir follows tmux's model, described in [Terminal
surface](/terminal-surface/#prefix-key): press the prefix, release it, then
press a second key. An edit here takes effect the next time the daemon reloads
the file, within about a second. The terminal Settings screen exposes the prefix
under **Interface**; edit the command bindings by hand.

```toml
[keys]
prefix = "ctrl+b"
new_session = "prefix+c"
refresh = ["prefix+shift+r", "f5"]
switch_workspace = "prefix+1..9"
pane_preset = ""
```

Each field takes one key string or a list of them; a list binds every string
in it to the same command. An empty string (`""`) unbinds a default. The
`1..9` range form, optionally with a leading modifier such as `ctrl+1..9`, is
accepted only for `switch_workspace`; it expands to nine bindings, one per
digit.

A key string is modifier tokens joined by `+`, then a key name. Modifiers are
`ctrl`/`control`, `alt`/`option`/`meta`, `shift`, and `cmd`/`command`/`super`.
Key names include `space`, `enter`/`return`, `esc`/`escape`, `tab`,
`backspace`/`bs`, `delete`, `insert`, `home`, `end`, `pageup`, `pagedown`, the
arrow keys, `f1`–`f12`, punctuation names such as `slash`, `semicolon`, and
`backtick`, and any single character. An uppercase letter is read as the
lowercase letter plus `shift`. A binding that should fire only after the
prefix key carries a `prefix+` marker, for example `prefix+shift+n`; a
binding written without that marker fires directly, with no prefix.

The default bindings:

| Field | Default | Action |
| --- | --- | --- |
| `prefix` | `ctrl+b` | The prefix key itself |
| `help` | `prefix+?` | Open the command palette (legacy alias) |
| `settings` | `prefix+s` | Open Settings |
| `detach` | `prefix+q` | Detach this terminal |
| `new_session` | `prefix+c` | Open the session creation wizard |
| `resume` | `prefix+g` | Open the session dialog on every running session, with the resume, import, and archive lists on its other tabs |
| `workspace_manager` | `prefix+shift+n` | Open workspace management |
| `focus_workspaces` | `prefix+w` | Focus the workspace tab row |
| `next_workspace` | `prefix+n` | Select the next workspace |
| `previous_workspace` | `prefix+p` | Select the previous workspace |
| `switch_workspace` | `prefix+1..9` | Select a workspace by number |
| `next_pane` | `prefix+tab` | Focus the next support pane |
| `previous_pane` | `prefix+shift+tab` | Focus the previous support pane |
| `pane_size` | `prefix+shift+z` | Cycle the focused support pane's size |
| `pane_preset` | `prefix+b` | Toggle the dashboard pane preset |
| `refresh` | `prefix+shift+r` | Refresh target capacity and profile quota |
| `palette` | `prefix+:` | Open the command palette |
| `cancel_operation` | `prefix+shift+c` | Cancel an in-flight launch, resume, or stop |
| `mark_all_read` | `prefix+a` | Mark unread session activity as read |
| `next_attention` | `prefix+o` | Visit the next session that needs you |
| `previous_attention` | `prefix+shift+o` | Visit the previous session that needs you |
| `web_viewer` | `prefix+u` | Show the web viewer address and access code |
| `rename_session` | `prefix+shift+t` | Rename the selected session |
| `toggle_transcript_rendering` | `prefix+t` | Toggle rendered/raw transcript |
| `toggle_dictation` | `prefix+m` | Start or stop dictation |
| `changed_files` | `prefix+d` | List the selected session's changed files |
| `open_subagents` | `prefix+shift+a` | Show the selected session's sub-agents |
| `session_actions` | `prefix+.` | Open the selected session's actions menu (also `.` on the Sessions pane) |
| `interrupt_turn` | `prefix+i` | Interrupt the selected session's running turn (Esc in the composer does the same) |
| `rename_workspace` | `prefix+shift+w` | Rename the current workspace in the workspace dialog |
| `close_workspace` | `prefix+shift+d` | Close the current workspace from the workspace dialog |
| `suspend_session` | `prefix+shift+x` | Suspend the selected session (asks first) |
| `restart_session` | unbound | Restart the selected session |
| `move_session` | unbound | Move the selected session to another target |
| `destroy_session` | unbound | Delete the selected session |
| `container_settings` | unbound | Edit container settings for the selected session |
| `manage_profiles` | unbound | Open profile management |
| `manage_targets` | unbound | Open target management |
| `manage_machines` | unbound | Open machine management |
| `restart_daemon` | unbound | Restart the Mjolnir daemon |
| `notice_log` | unbound | Show the last notices the footer reported |
| `change_go_setup` | unbound | Change the `mj go` fast-start setup |
| `cycle_spinner` | unbound | Cycle the activity spinner style |

The actions listed as unbound have no default key because they are
destructive or infrequent, so a mis-hit key should not run them; use the
command palette (`prefix+:`) instead, or bind them here.

The main area shows one view at a time (see [Priority and the session
viewport](/terminal-surface/#priority-and-the-session-viewport)), so the
conversation-pane commands of the former split grid are retired. Their fields
(`split_vertical`, `split_horizontal`, `close_pane`, `focus_pane_left`,
`focus_pane_down`, `focus_pane_up`, `focus_pane_right`, `zoom`, `last_pane`,
`resize_mode`, the four `swap_pane_*` and the four `resize_pane_*` fields) are
still accepted so existing files load; their keys only show a notice that the
command is retired.

Loading the configuration rejects an invalid `[keys]` table, the same as any
other configuration error, with one exception: a binding you write silently
displaces a default binding on the same key, because rebinding a command onto
a key another command defaults to is the normal way to move a key.

- The prefix must be a modified chord (carrying `ctrl`, `alt`, or `super`) or
  a function key; a bare letter or a `shift`-only combination is rejected.
- A direct binding (no `prefix+` marker) on an unmodified printable character
  is rejected, because the composer reads that key as text; write
  `"prefix+<key>"` instead.
- A direct binding on `ctrl+c` or `ctrl+v` is rejected: the dashboard and
  composer already treat them as cancel and paste.
- A direct binding whose key equals the prefix is rejected with `the prefix
  key cannot also be a direct binding`, because that key already arms the
  prefix and would never reach the command.
- A prefix binding whose key equals the prefix itself is rejected, because
  that combination is reserved for sending the literal prefix key through
  (see [Terminal surface](/terminal-surface/#prefix-key)).
- Two user-written bindings on the same key are rejected with an error naming
  both fields, for example `keys.pane_preset = "prefix+space": already bound
  by keys.help`.

This key-string syntax matches [herdr](https://github.com/herdrdev/herdr)'s
own `[keys]` table, so a line can be copied between the two configuration
files unchanged.

## Notifications `[notify]`

The optional `[notify]` table controls how the terminal dashboard reports a
session you are not looking at when it asks a question, fails, or finishes
with an answer you have not read. The session whose conversation is on
screen never notifies.

```toml
[notify]
mode = "terminal"
bell = true
delay_seconds = 2
title = true
```

| Field | TOML type | Default | Behavior |
| --- | --- | --- | --- |
| `mode` | `"off"`, `"terminal"`, or `"system"` | `"terminal"` | `terminal` rings the terminal bell, which reaches you through SSH and multiplexers. `system` also posts a desktop notification through `osascript` on macOS, `notify-send` on Linux, or a PowerShell toast on Windows. `off` reports nothing. |
| `bell` | boolean | `true` | Whether each notification rings the terminal bell. Turn it off with `mode = "system"` for silent desktop notifications. |
| `delay_seconds` | integer | `2` | How long a session must keep needing you before it is reported, so a question the agent answers itself stays quiet. |
| `title` | boolean | `true` | Keep the terminal window title showing the counts, for example `mj · 2 waiting · 1 unread`, independently of `mode`. |

The terminal Settings screen edits these settings under **Notifications**.

See [notifications](/notifications/) for the inbox and delivery surfaces.

## Web viewer `[phone]`

The historical section name remains `phone`, although it controls the web
viewer.

```toml
[phone]
enabled = true
bind = "127.0.0.1:3765"
tailscale_detect = true
# tls_cert = "/absolute/path/fullchain.pem"
# tls_key = "/absolute/path/private-key.pem"
```

| Field | TOML type | Required | Default | Validation and behavior |
| --- | --- | --- | --- | --- |
| `enabled` | boolean | no | `true` | Starts the viewer with the daemon. |
| `bind` | string | no | `"127.0.0.1:3765"`; a named instance uses a port in 38000–38999 | Must parse as a numeric socket address, including a port. |
| `tailscale_detect` | boolean | no | `true` | Allows automatic trusted `ts.net` certificate discovery and renewal. |
| `tls_cert` | path string | no | unset | Certificate-chain path. Must be paired with `tls_key`. |
| `tls_key` | path string | no | unset | Private-key path. Must be paired with `tls_cert`. |

A named instance (`MJ_INSTANCE=<name>` or `mj --instance <name>`) that does not
set `bind` listens on `127.0.0.1` at a port from 38000 to 38999 computed from
its name. The port stays the same across daemon restarts, so a bookmarked
login link keeps working, and it does not collide with the default instance's
port 3765. If the port is taken anyway, for example by another named instance
whose name maps to the same port, the viewer reports the conflict and gives the
exact `bind` line to add under `[phone]`. The `mj` commands that use the HTTP API,
such as `mj sessions`, `mj prompt` and `mj message`, need the viewer's listener and fail until
the conflict is resolved.

A non-loopback `bind` is rejected unless both explicit TLS paths are present.
When Tailscale detection succeeds, Mjolnir may advertise a secure non-loopback
listener without changing the configured loopback fallback. Explicit TLS takes
precedence. See [Web viewer](/web-viewer/) for access and login.

## Guardian `[guardian]`

```toml
[guardian]
enabled = true
local_classifier = true
use_gpu = true
```

| Field | TOML type | Required | Default | Validation and behavior |
| --- | --- | --- | --- | --- |
| `enabled` | boolean | no | `true` | Globally enables or disables Mjolnir's permission guardian across all profiles. `false` sends pending requests to you immediately for daemon reviews and new sessions, overriding per-profile `mjolnir_guardian = true`. |
| `local_classifier` | boolean | no | `true` | Runs the local zero-shot Wolf Defender Jev ONNX approve-only first stage before escalating to utility or ACP review. `false` skips Stage 1 immediately without loading the local model. |
| `use_gpu` | boolean | no | `true` | Allows the local Wolf classifier to use a GPU execution provider when available (`false` keeps Stage-1 inference on CPU). Takes effect when the background server next starts. |
| `gpu_device` | integer | no | default device | Legacy GPU device index for the local classifier. Clear it to allow automatic WebGPU selection; DirectML uses the default adapter. Takes effect on daemon restart. |
| `container_permissions` | string | no | `yolo` | Approval policy for newly created containers: `yolo` or `guardian`. |

On Linux, `use_gpu` uses WebGPU without a CUDA install. If the graphics driver
rejects all hardware adapters but offers software Vulkan, WebGPU may use
software emulation, which is correct but can be slower than CPU inference.

## Automatic review `[review]`

```toml
[review]
[[review.reviewers]]
model = "gpt-6.10-terra"
effort = "high"

[[review.reviewers]]
model = "gpt-6.1-sol"
effort = "medium"
```

| Field | TOML type | Required | Default | Validation and behavior |
| --- | --- | --- | --- | --- |
| `brief_writer` | table | no | unset | Optional relation brief writer: `enabled` (boolean, default `false`), `model` (string, required when enabled), `harness` (optional string), and `effort` (optional string). |
| `reviewers` | array of tables | no | empty | Up to three choices, each with a nonempty `model` and optional `harness` and `effort`. Each choice is served by an enabled profile offering that model and effort. |

An empty reviewer list means no reviewers are configured. Press **Autoconfigure** in Settings → Code Review to choose reviewers from enabled profiles' advertised models. The first available combination wins: Terra at high effort plus Sol at medium effort; two Sonnet reviewers at high effort; two DeepSeek Pro reviewers at high effort; two Grok reviewers at high effort; or two Kimi reviewers at high effort. Other providers, including Gemini, GLM, and Muse, use two copies of their best advertised full model at high effort. When Terra and Sol are available, Anthropic models are not added. Within a family, full models are preferred over reduced variants such as Flash or Mini, then subscription offerings win over usage-priced offerings, then models offered by more enabled profiles, then the newest advertised version. If no match exists, choose reviewers in **Settings → Code Review**. Reviewers run as hidden child sessions with independent conversations. See [Code review](/turn-review/).

Push review is available for Claude Code, Codex, DSH, Antigravity, and Kimi primaries. They receive `request_review` and a pre-push gate; other harnesses run without review and receive a transcript notice.

Older `enabled`, `count`, `profile`, `model`, `effort`, and `tier` settings remain readable. Saving writes the new reviewer list. An old explicit model becomes up to three reviewer choices. On daemon startup, an old Auto selection is upgraded once after capability discovery and saved as chosen reviewer rows, or as an empty list when no model qualifies.

`mj new` and `mj import <harness>` accept `--review off|push` and repeatable `--reviewer MODEL[:EFFORT]` (up to three). A session-level reviewer choice replaces `[review]` for that session and enables review unless the session uses `--review off`. `/review` starts a push review of committed work.

In the terminal, these review fields are edited inside **Settings** so one Save or
Cancel applies to the entire configuration draft. Settings can discover the
selected review profile's supported model and effort choices and filters the
profile list to compatible reviewer profiles.

## Where the daemon runs `[daemon]`

In the terminal or the web UI this is **Settings → Setup → Daemon**. Saving a
change moves the daemon at once; running sessions keep going.

```toml
[daemon]
runtime = "podman"
image = "ghcr.io/brokkai/mjolnir/daemon:latest"
mounts = ["/srv/projects"]
```

| Field | TOML type | Required | Default | Validation and behavior |
| --- | --- | --- | --- | --- |
| `runtime` | string | no | `"host"` | `"host"` runs `mj daemon-run` as a process on this computer. `"podman"` or `"docker"` runs it in a container of that engine; `"ssh"` connects to a remote daemon. Container runtimes need Linux; elsewhere the daemon runs on the host and says so. |
| `host` | string | no | unset | OpenSSH destination for runtime `ssh`. |
| `instance` | string | no | selected client instance | Remote instance for SSH. |
| `ssh_args` | array of strings | no | `[]` | Additional OpenSSH arguments. |
| `remote_command` | string | no | `"mj"` | Executable on the remote login shell PATH. |
| `image` | string | no | this build's daemon image | The daemon container's image. |
| `mounts` | array of absolute paths | no | `[]` | Further host directories the daemon container sees at the same path. |

The daemon in the container is the image's own `mj`, built in the image
from the same commit as your `mj`. Mjolnir uses an image only when its
`org.brokk.mjolnir.revision` label is your build's revision: the configured
`image`, or with none configured this build's daemon image or any local
image carrying that label. Release images always match their release. For a
development build, `scripts/build-daemon-image.sh docker` (or `podman`)
builds a matching image from the checkout. Without one the daemon runs on
this computer and says why.

The daemon container is one long-lived container per instance. It uses this
computer's network and process namespaces and runs as your own user, so
clients reach the daemon at the same loopback address and the same process ID
as a host daemon. It mounts your home directory, Mjolnir's data and settings
directories, `/tmp` and your runtime directory at their host paths, plus
`mounts`. Local sessions run in the container too, with the image's tools and
worker, and keep running when the daemon is replaced. Container sessions reach
the host's engine through its socket: Docker's `/var/run/docker.sock`, or your
Podman socket, which Mjolnir starts with `systemctl --user start podman.socket`
when it is not running. A change of image or mounts gets a new container. The
previous container is removed once no session runs in it.

## State database `[database]`

Sessions, workspaces, history and the rest of Mjolnir's state are in a
PostgreSQL database. Without this table Mjolnir runs a PostgreSQL server of its
own, and you need not know anything about it: the daemon downloads the server
programs once (40 to 90 MB, checked against a pinned digest) into Mjolnir's
cache, keeps the database under `postgres/` in the data directory, starts the
server and stops it when no Mjolnir process uses it. On Linux and macOS other
programs reach it only through a socket in a directory that is yours alone; on
Windows it listens on the loopback address and asks for a generated password.

To keep the state on a PostgreSQL server you run, let Mjolnir make the change:

```console
mj database move postgres://mjolnir@db.example.com:5432/mjolnir --password-stdin
```

The command copies what is there, checks the copy, writes this table and the
password's entry in `secrets.toml`, and leaves the old database as it was,
marked as moved. `mj database move private` goes back. Before the first
start there is nothing to copy, and the command only writes the settings.

```toml
[database]
url = "postgres://mjolnir@db.example.com:5432/mjolnir"
password = { from_secret = "MJ_DATABASE_PASSWORD" }
```

| Field | TOML type | Required | Default | Validation and behavior |
| --- | --- | --- | --- | --- |
| `url` | string | yes | none | A `postgres://` URL. It takes the usual parameters, such as `sslmode=verify-full` and `sslrootcert`. A password in it is refused. |
| `password` | reference | no | none | `{ from_secret = "NAME" }` or `{ from_env = "NAME" }`. Leave it out when the server identifies you another way, for example with a client certificate or `~/.pgpass`. |
| `schema` | string | no | `mj`, or `mj_<instance>` | The PostgreSQL schema to use. Instances on one server each have their own. |

The server must be PostgreSQL 16 or newer and offer the `pg_trgm` extension.
When the role may not create the schema or the extension, Mjolnir prints the
statements an administrator has to run. You keep the server up to date and
backed up; Mjolnir does that for its private one only as far as new versions
go.

One daemon uses a database at a time. A second one that is started on it
refuses and says which daemon has it.

`mj database status` shows which database is in use, and `mj database psql`
opens it, for reading, with `psql`. `MJ_DATABASE_URL`, or `MJ_DATABASE_URL_FILE`
naming a file that holds the URL, overrides this table, for containers and
other deployments that pass secrets that way. `MJ_DATABASE_SCHEMA` goes with
either.

## Hosted Jev service `[jev]`

```toml
[jev]
enabled = false
```

| Field | TOML type | Required | Default | Validation and behavior |
| --- | --- | --- | --- | --- |
| `enabled` | boolean | no | `true` | `false` stops every Jev request, to whichever provider: turn classification and quota recovery. |
| `provider` | string | no | `"hosted"` | Who answers the classifier's questions: `"hosted"` (the hosted proxy to Fastino's GLiDE), `"systemone"` (any server that speaks TypeSafe's System One format), or `"openai"` (OpenAI's Decisions API). The last two are experimental; see [Your own provider](#your-own-provider). |
| `fastino_key` | string or environment/secret reference | no | unset | Fastino key for the hosted proxy; accepts the same value forms as profile environment entries. Ignored with your own provider. |
| `endpoint` | string | for `"systemone"` | `https://api.openai.com/v1/decisions` for `"openai"` | The full `http://` or `https://` URL requests are posted to. |
| `model` | string | for `"systemone"` | `gpt-6-luna` for `"openai"` | The model each request names. |
| `api_key` | string or environment/secret reference | for `"openai"` at its default endpoint | unset | Sent as `Authorization: Bearer`; accepts the same value forms as `fastino_key`. |

By default GLiDE (Fastino), through the hosted proxy, classifies current
requests. The completed-turn verdict uses recent conversation and activity
evidence; other classifiers receive their task-specific evidence. [Security
boundaries](/security/#what-leaves-this-machine-by-default) lists exactly what
each request sends and where.

With `enabled = false`:

- Workers do not classify turns. A turn ends when the harness ends it. A
  turn that goes quiet while the agent waits for an answer stays **Working**
  until the harness reports the end of the turn, and after a reply the
  session's state follows the harness's own background-task reports.
- Quota recovery does not run: a session stopped by a quota limit is not
  resumed after the reset.

Workers read the switch when they start, so a running session follows the
new value after it is next resumed or restarted. In the terminal the switch
is **Settings → Privacy → Jev classifier**, which also holds the
provider settings.

### Your own provider

**Experimental.** Your own provider is new and has not yet been tested
against the live services. Requests and answers follow each provider's
published format, and Mjolnir's tests use servers built from those formats.
If something does not work, please
[open an issue](https://github.com/BrokkAi/mjolnir/issues) with the worker log
lines and the matching record from `jev-decisions/`.

With `provider` set to `"systemone"` or `"openai"`, sessions send the same
evidence to your provider instead of the hosted proxy, together with the
questions the proxy would have added
(`go/internal/core/data/activity/*_questions.json`,
`afk_question_glide.json` and `question_locator.json`). Nothing goes to the
hosted proxy.

```toml
# OpenAI's Decisions API
[jev]
provider = "openai"
api_key = { from_env = "OPENAI_API_KEY" }
```

```toml
# Cloudflare's Clef 2 on Workers AI
[jev]
provider = "systemone"
endpoint = "https://api.cloudflare.com/client/v4/accounts/<account-id>/ai/run/@cf/cloudflare/clef-2"
model = "clef-2"
api_key = { from_secret = "CLOUDFLARE_AI_TOKEN" }
```

```toml
# A decision model you serve yourself
[jev]
provider = "systemone"
endpoint = "http://192.168.1.20:8000/v1/systemone"
model = "Cloudflare/clef-2"
```

`"systemone"` posts `{"model", "state", "questions"}` and reads `answers`, as
TypeSafe's Jev (`https://api.typesafe.ai/v1/systemone`) and Cloudflare's Clef
models do; a Workers AI response wrapped in `result` is read as well. Clef 2's
open weights come with a `systemone()` function that takes and returns the
same bodies, so a small HTTP wrapper around it serves a local copy. `"openai"`
posts the evidence as JSON text in `input` and the questions as `choice`
questions.

For Fastino's GLiDE with your own Fastino key, keep `provider = "hosted"` and
set `fastino_key`: the proxy asks Fastino not to keep the request
(`"store": false`). Fastino keeps requests unless asked, and refuses fields it
does not know, so a direct `"systemone"` request to Fastino would be kept.

- **Where requests come from.** Each session's worker sends them, on the
  machine or container where the session runs. `localhost` there is that
  machine or container, so give a container session an address it can reach,
  such as the host's network address.
- **Keys.** `{ from_env = "NAME" }` is read from the daemon's environment
  and `{ from_secret = "NAME" }` from the secrets file. The worker receives
  the key privately; the agent and its tools never see it. In Settings,
  changing the provider clears the endpoint, model and key, and changing the
  endpoint clears the key, so a key never goes to a server it was not
  entered for.
- **Settings that cannot be used.** A missing endpoint or model, or a key
  that does not resolve, is refused when you save in Settings. If it still
  happens when a session starts (for example an unset environment variable),
  that session runs with Jev off, as with `enabled = false`, and the daemon
  logs a warning. It never falls back to the hosted proxy.
- **Accuracy.** The thresholds that turn answers into actions were fitted to
  GLiDE's probabilities. Another model can be calibrated differently, so it
  can mark turns finished or waiting less or more often. Each decision record
  in `jev-decisions/` names the model that answered.
- **Failures.** A refused or failed request leaves the session's status as it
  was and is retried with backoff, as with the hosted proxy. The worker log
  and the decision record show the provider's answer; the rate-limit notices
  about the shared proxy and Fastino are only for the hosted provider.

A session reads these settings when it starts, so a running session follows
a change after it is next resumed or restarted.

## GitHub events `[github.watch]`

`enabled` is a boolean that defaults to `true` and controls the GitHub watcher
independently of `[jev]`. The watcher automatically subscribes sessions to pull
requests and issues they create or comment on, and polls for subsequent activity.
Worker sub-agents attribute their activity to their owning session. The old
`[mailbox] enabled` key still loads silently; saving writes `[github.watch] enabled`.

`interval_seconds` controls the polling interval, and `api_base` selects the
GitHub API endpoint.

`mj new --no-github-events` prevents the GitHub watcher from registering the session
as a delivery target. Sub-agents inherit the flag. This is the flag's only effect.

The watcher detects issues and pull requests created, commented on, or reviewed
by top-level and orchestrator sessions (and by worker sub-agents on their
owner's behalf), including in repositories outside the session's checkout.
Watched items track independent timeline and pull-request review-comment
cursors saved per item in the state database, deduplicating repeated event IDs and
suppressing a session's own actions. Notices always include the repository
name.

See [GitHub watch](/github-watch/) for event delivery.

## Session history `[sessionwiki]`

Each daemon keeps session history in its state database. It imports older SessionWiki records once. Use `mj history sessions` to check the index. The setting below controls automatic archiving.

```toml
[sessionwiki]
archive_after_days = 30
```

| Field | TOML type | Required | Default | Validation and behavior |
| --- | --- | --- | --- | --- |
| `archive_after_days` | integer | no | unset (keep every session) | Suspended sessions older than this many days are removed from Mjolnir once the history index has indexed them. `0` is rejected. |

Indexing stays enabled even if an older configuration contains `enabled = false`. Results may be incomplete while the daemon imports history.

## Sub-agents `[subagents]`

A Claude, Codex, DSH, or OpenCode session can use Mjolnir's `spawn_worker` tool. Create and Move offer
Native, Mjolnir, or None. Native uses the harness's own delegation. OpenCode gets the tools
as `mj-agents_spawn` and so on, learns of finished children at the end of its turn (it has
no steering), and loses its own `subagent` tool unless the choice is Native. DSH's
runtime has sub-agents of its own: Mjolnir removes their plugins unless the
choice is Native, so a Mjolnir or None session has no second delegation tree. Mjolnir needs a
straightforward choice, configured in Settings → Sub-agents or config.toml, or a
session override. The subtle choice is optional, but cannot be configured
without straightforward. Each category holds one or more equal-peer `(model, effort)`
pairs (at most one model per provider, except for the oracle):

```toml
[subagents]
max_concurrent = 8

[[subagents.primary]]
model = "your-claude-model"
effort = "high"

[[subagents.straightforward]]
model = "your-codex-model"
effort = "high"

[[subagents.subtle]]
model = "your-claude-model"
effort = "high"

[[subagents.oracle]]
model = "your-strongest-model"
effort = "high"
```

When `[[subagents.primary]]` is configured, bare `mj new` (without `--profile`
or `--model`) automatically load-balances across the configured primary choices.
`[[subagents.oracle]]` selects a read-only advisor for `ask_oracle`.
The agent can consult it for a second opinion when before-push review pauses
at a check-in. Legacy singular `[subagents.<category>]` tables still load
as 1-element lists, and removed `[subagents.yolo.*]` / `use_same_on_all_targets`
keys are ignored on load and omitted on save.

Each choice can include an optional `harness` to pin the model to that harness.
Settings uses a combined model value, for example
`mj ui settings 'subagents.subtle.0.model={"harness":"dsh","model":"deepseek-flash"}'`;
the separate `.harness` settings path is hidden. `mj models` groups aggregate
models by harness and displays the harness name.

Each choice requires a non-empty model. Effort is optional and must be offered
by that model when specified; omitted effort uses the harness default. Adaptive
effort is no longer supported. Each configured choice must be offered by an enabled profile before Mjolnir can be selected. Legacy per-profile subagent
settings are ignored and dropped on save, with no migration to global choices.

With both types configured, set the `spawn_worker` tool's `task_type` to
`straightforward` for bounded work with a single clear path, such as locating
and mapping code, running exact build, test, or gate commands, and small
mechanical edits. Choose `subtle` for
multi-file implementation, including settled designs, multi-stage operational
runs or troubleshooting, ambiguous diagnosis, design choices, and work with a
high risk of subtle bugs. Choose by scope and branching. With only
straightforward configured, `spawn_worker` omits `task_type` and every child uses that
choice. The parent delegates bounded work and handles the more involved work
itself. Mjolnir chooses the enabled profile offering that task type's model
and effort with the strongest quota headroom paced against its reset times.
The agent cannot override the selection.
Children cannot delegate. `mj new --subagents native|mjolnir|none` defaults to
Mjolnir. If Mjolnir delegation is unconfigured or unavailable, Create uses
`native` where supported or `none` on Antigravity. It reports a notice when a
sub-agent or oracle model is configured or Mjolnir was chosen.
An explicit `--subagents mjolnir` or `--orchestrators` requires Mjolnir
delegation to be available. `mj move --subagents native|mjolnir|none` retains
the recorded policy when omitted, including any session override.
`--subagent-straightforward M`, `--subagent-subtle M`, and `--subagent-oracle M`
each override one role and imply Mjolnir. On Create, an unspecified role uses
its global choice. Each model and
optional effort must be offered by an enabled profile. Each effort flag requires
its matching model flag; `adaptive` and combining an override with `native` or
`none` are rejected. Omitted effort uses the harness default. The retired
`--subagent-model` and `--subagent-effort` flags fail with guidance to use the
per-role flags.

Only Mjolnir delegation enables `ask_oracle`, so the oracle requires a
Straightforward model. In `native` and `none` modes a saved oracle model
stays inactive until Mjolnir delegation is selected again.

| Field | TOML type | Required | Default | Validation and behavior |
| --- | --- | --- | --- | --- |
| `primary` | table or array of tables | no | empty | Model and optional effort choices for primary auto-launch and orchestrators. |
| `straightforward` | table or array of tables | no | empty | Model and optional effort choices for straightforward work. |
| `subtle` | table or array of tables | no | empty | Model and optional effort choices for subtle work. |
| `oracle` | table or array of tables | no | empty | Model and optional effort choices for the read-only oracle. |
| `oracle_mode` | string | no | `"balance"` | `"balance"` picks one oracle per session by remaining quota; `"pool"` sends every question to every configured oracle and returns their labelled answers together. |
| `max_concurrent` | integer | no | `8` | Between `1` and `64` slots. Live workers sharing an environment count against its owner. Each live orchestrator with its own environment uses one slot under its parent, and its workers count against its own limit. Idle live workers hold a slot. [Parked sub-agents](/sessions/#parked-sub-agents), reviewers, and oracles do not count. |

A configuration file written before the per-session choice existed may still
have an `enabled` key here. It is read and ignored, and a save drops it.

Mjolnir runs each child with the configured model and effort on an enabled
profile that supports that selection. Profiles with quota to spare are more
likely to be chosen. Each quota window (for example the 5-hour and weekly
ones) is compared with an even spend over the window: 5% left three minutes
before a 5-hour reset is plenty, while 5% left six days before a weekly reset
is not. The window furthest behind decides. A limit for one model, such as a
weekly Fable limit, counts only for that model. A pay-per-use profile counts as
exactly on pace, so a subscription with quota to spare comes first. A profile
with no quota left, then one with no quota report, comes last.
On a tie, the parent's own profile wins. `mj doctor` shows, for each profile, where its quota
comes from and that sub-agents may use it.

A sub-agent ends its task by handing its report back to the session that
started it. Suspending that session stops its sub-agents and removes them,
without a recovery copy of their own; only the parent session is saved.
Mjolnir warns when a sub-agent has not handed back yet, because the work it
has not reported is lost. Each stopped sub-agent's conversation stays
searchable through Session History (`mj sessions --session <id>`). When the parent
resumes, its agent is told which sub-agents were stopped and whether each had
handed back, so it can start them again if it still needs their work. See
[Sessions](/sessions/#sub-agents-and-suspend).

## Profiles `[profiles.<id>]`

Each profile names one harness installation or account on the controller:

```toml
[profiles.codex-work]
kind = "codex"
home = "/home/me/.codex-work"
# enabled = false
# context_window_bytes = 131072
# guardian_review_model = "newest-flash"
# models = ["openrouter/deepseek/deepseek-v4.1-flash-1017"]

[profiles.codex-work.environment]
# PATH = "/opt/node/bin:/usr/local/bin:/usr/bin:/bin"
# PROVIDER_SETTING = "value"
# PROVIDER_API_KEY = { from_secret = "PROVIDER_API_KEY" }
```

| Field | TOML type | Required | Default | Validation and behavior |
| --- | --- | --- | --- | --- |
| `enabled` | boolean | no | `true` | Disabled profiles stay configured but cannot be selected for new work, login, import, review, quota reporting, or utility-model inference. Existing running sessions continue. |
| `kind` | string enum | yes | none | `codex`, `claude`, `kimi`, `grok`, `muse`, `open-code` (OpenCode), `dsh`, or `antigravity`. `deepseek`, the removed DeepSeek harness, fails to load. A profile whose kind is `mimo`, the removed MiMo Code harness, is ignored with a warning when the configuration loads and is removed from the file on the next save. |
| `home` | path string | yes | none | Non-empty controller-side harness home. An absolute path is strongly recommended. |
| `environment` | table of strings or references | no | empty | Environment passed to harness/profile commands. Each value is a string, `{ from_env = "NAME" }`, or `{ from_secret = "NAME" }`; see [Secrets](#secrets-secretstoml). Keys cannot be blank or contain `=`. A Codex profile whose `config.toml` names a custom model provider with `env_key` reads that variable from the environment Mjolnir started with unless it is set here; when it is set in neither, the profile cannot start, the configuration still loads, and `mj doctor` says how to supply it. A DSH profile takes `DEEPSEEK_API_KEY` from the key saved in DSH (`.credentials.yaml` in its home) first, then the environment Mjolnir started with, then `.env` in its home, and only then from this table. |
| `context_window_bytes` | integer | no | unset (`262144`-byte fallback) | Conservative byte budget for cross-harness transcript compaction; when set, must be at least `32768`. |
| `guardian_review_model` | string | no | unset (`newest-flash`) | Which model reviews escalated actions in Codex's guardian mode: `newest-flash`, `session`, or a slug from the provider's model catalog. Only valid on a Codex profile whose `config.toml` names a custom model provider. See [Profiles](/profiles/#choose-the-guardian-review-model). |
| `mjolnir_guardian` | boolean | no | `true` | Whether the Mjolnir guardian reviews tool permission requests that reach Mjolnir under configured approvals (when `[guardian].enabled` is also `true`). It uses the local classifier when enabled, then a configured direct utility model, with ACP review on the session's harness and model when no utility model is configured. `false` sends pending requests to the person's permission form. Available on every profile and applies to new sessions. See [Profiles](/profiles/#turn-off-the-mjolnir-guardian). |
| `codex_profile` | string | no | unset | Codex profile overlay from the profile home. |
| `claude_permission_mode` | string enum | no | `"auto"` | Claude permission mode: `auto`, `accept-edits`, or `manual` on targets retaining approvals. |
| `load_balancing_may_consume_credits` | boolean | no | `false` | Allow an exhausted subscription profile to use paid credits in load balancing. |
| `third_party_models` | boolean | no | `true` | Antigravity third-party model and quota pool availability. |
| `aws` | table | no | unset | Bedrock role configuration; see below. |
| `models` | array of strings | no | empty (offer everything) | Exact model values, as `mj models --profile <id> --unrestricted` lists them, that Mjolnir offers from this profile in session model pickers, sub-agent choices, review slots and Autoconfigure. The profile's current model is always offered. Edits apply without rediscovery. `mj doctor` warns when a profile advertises more than 50 models without this list, and about entries the profile does not advertise. See [Profiles](/profiles/#limit-the-models-a-profile-offers). |

The optional `[profiles.<id>.aws]` table requires `role_arn` (string). It accepts `session_policy` (JSON string), `session_policy_arns` (array of strings, default empty), `duration_seconds` (integer, unset uses AWS default), and `source_identity` (boolean, default `false`). With no policies, the built-in Bedrock session policy applies.

The profile's harness-home variable cannot appear in `environment`; set `home`
instead. Those variables are `CODEX_HOME`, `CLAUDE_CONFIG_DIR`,
`KIMI_CODE_HOME`, `GROK_HOME`, DSH's
`DSH_ACP_DATA_DIR`, and `XDG_CONFIG_HOME` for Muse and OpenCode. Muse and
OpenCode also reserve `XDG_DATA_HOME`; their homes must end in `/muse` and `/opencode`,
respectively. A DSH profile also cannot set `DSH_ACP_DSH_HOME` (native DSH
state lives under the profile home), `DSH_ACP_SYSTEM_PROMPT` (put instructions
in `AGENTS.md` in the profile home), or `DSH_ACP_PERMISSION_MODE` (the target's
permission mode decides it); a profile that sets any of them fails to load.
Other
dsh-acp settings may go in
`environment`: `DEEPSEEK_BASE_URL` (default `https://api.deepseek.com`),
`DEEPSEEK_MODEL` (default `deepseek-flash`), and `DSH_ACP_MODELS` (default
`deepseek-flash,deepseek-v4-pro`).

Profiles do not select target-side executables. All bare workers, including
localhost, SSH, and EC2, resolve an exact pinned runtime from their managed
cache. Mjolnir manages `@brokkai/dsh-acp@0.8.4` there and bakes it into session
images; a compatible target `dsh-acp` on `PATH` may be reused. DSH needs Node.js
24.9 or newer, and Mjolnir supplies managed Node.js 24.24.0 when needed.
Containers use their image-provided runtime or the documented installer
fallback. The `mj login` command invokes the harness's canonical
controller-side command from `PATH`.

Profiles do not accept `model` or `reasoning_effort`. Use `/model` and `/effort`
or `/config` inside a session, or configure the harness's own defaults in its
home. For example, an OpenCode profile's default model and OpenRouter provider
routing go in `opencode.json` in its home, which sessions receive unchanged
except for `permission`. For
credential files, staging allowlists, skills, quotas, and harness limitations,
see [Profiles and harnesses](/profiles/).

## MCP servers `[mcp]`

`[mcp.servers.<name>]` adds a stdio MCP server to every session Mjolnir
starts, in addition to Mjolnir's own `mj-agents`, `mj-memory`, `mj-review`, and
`mj-util` servers. The name is how each harness namespaces the server's
tools, so it may use only ASCII letters, digits, `-`, and `_`, and may not
be one of those four reserved names.

```toml
[mcp.servers.context7]
command = "npx"
args = ["-y", "@upstash/context7-mcp"]

[mcp.servers.linear]
command = "npx"
args = ["-y", "mcp-remote", "https://mcp.linear.app/mcp"]
env = { LINEAR_API_KEY = { from_secret = "LINEAR_API_KEY" } }
```

`command` is required and is resolved on the session's target, not on the
machine editing the configuration. `args` is optional. `env` takes the same
literal, `{ from_env = "NAME" }`, and `{ from_secret = "NAME" }` forms as a
profile environment (see [Secrets](#secrets-secretstoml)).

The same server is delivered over ACP to Codex, DSH, OpenCode, Grok, Muse, and
Antigravity, and written into the staged `.claude.json` or Kimi `mcp.json` for
those two harnesses. Sub-agents and reviewer children receive it because their
launches use the same list. A configured server is not Mjolnir-owned: Mjolnir
adds no approval rule or Antigravity grant for it, so the harness's normal
prompts apply.

`mj mcp add`, `mj mcp list`, and `mj mcp remove` edit this section. New
sessions receive a server automatically; a running session needs
`mj restart <session>` and a stopped one needs `mj resume <session>`. A server
must be installed on the session's target: a container or SSH session does not
see a command that exists only on the host. HTTP and SSE transports are not
configured here yet.

## Secrets `secrets.toml`

`config.toml` is copied into isolated instances, pasted into bug reports, and
read by agents diagnosing a setup. A credential written into it as a plain
string travels with it. Keep credentials out of it by writing a reference
instead of a value in any `environment` table:

```toml
[profiles.dsh.environment]
DEEPSEEK_API_KEY = { from_secret = "DEEPSEEK_API_KEY" }
GITHUB_TOKEN = { from_env = "GITHUB_TOKEN" }
```

| Form | Value passed to the harness |
| --- | --- |
| `"text"` | The text as written. |
| `{ from_secret = "NAME" }` | The `NAME` entry of `secrets.toml` beside this `config.toml`. |
| `{ from_env = "NAME" }` | The variable `NAME` in the environment of the process that reads the configuration: the daemon for sessions, the CLI or TUI for their own commands. Start the daemon with the variable set, or use `from_secret`. |

`secrets.toml` is a flat table of string values, in the same directory as
`config.toml`, so each `--instance` has its own and copying a configuration
never copies a secret:

```toml
DEEPSEEK_API_KEY = "sk-..."
```

Make it readable only by you (`chmod 600 secrets.toml`). References are
resolved when the configuration is read. An entry that names a missing
variable or secret does not stop the configuration from loading: the profile or
target that holds it cannot start until the value exists, its sessions are
refused with the entry and file named, and `mj doctor` reports it. Saving a
setting writes the reference back as written, never the value it stood for.
`mj doctor` warns about a `secrets.toml` other users can read, and about any
environment value written as plain text under a name that suggests a
credential, such as `*_API_KEY` or `*_TOKEN`.

A configuration that uses a reference needs a Mjolnir that understands it;
an older build reports the entry as an invalid type. Plain strings keep
working everywhere.

## Session GitHub token `[github]`

Use `mj new --no-github-credentials` to withhold GitHub authentication from a
session and all its Mjolnir children, including oracles and reviewers. The API
creation payload and child `spawn_worker` tool accept `no_github_credentials: true`.
A child can also opt out individually; it cannot undo its parent's opt-out.
This choice is saved with the session and survives restart, resume and Move.
`--no-github-events` independently controls watcher delivery.

To withhold credentials by default from new sessions in this instance:

```toml
[github]
session_credentials = false
```

Changing this default does not change existing sessions. Opted-out workers
receive no GitHub token environment or token file, refuse token refreshes,
and use separate unauthenticated `gh` and Git configurations. Git author
name and email remain available. Public repositories and API data can still be
read anonymously. A bare target shares the Unix account's readable files; this
setting does not isolate the filesystem or prevent deliberate use of other
credentials on that account. A child also shares its parent's filesystem.
The daemon may still authenticate its own repository provisioning without
passing the credential to the worker.


Set a controller-side token file to give sessions a dedicated GitHub PAT instead
of the host GitHub CLI login:

```toml
[github]
session_token_path = "~/.secrets/gh_agents_pat"
```

The path must be absolute or start with `~/`; it is read on the daemon host.
The file contains just the token, optionally followed by a newline. The token
is never written into configuration or checkpoints. A configured file that
cannot be read or validated reports an error instead of falling back to a
broader credential.

This override takes precedence over GitHub App session tokens and the host
`GH_TOKEN`, `GITHUB_TOKEN`, or `gh auth token` lookup. It applies to local bare,
SSH, EC2, local container, remote container, and sub-agent sessions. Every
start, restart, and resume reads the latest file contents. Ordinary credential
sync can also update running sessions, normally within 60 seconds. Containers
continue receiving the selected credential as `GH_TOKEN` at creation.
Removing the setting restores the previous App/host credential selection.
The host's GitHub CLI login and explicit `mj github-token` App tokens are
unchanged.

## GitHub App `[github.app]`

An optional GitHub App can provide installation tokens for private bundle
repositories without putting a long-lived user token in the daemon environment.
The daemon reads the App's private PEM key from the controller host. The key
and installation tokens are not stored in the database or session checkpoints.
Without this section, Mjolnir keeps using `GH_TOKEN`, `GITHUB_TOKEN`, or
`gh auth token` as before.

```toml
[github.app]
app_id = 1234
private_key_path = "/home/me/.config/mjolnir/github-app.pem"

[github.app.installations]
acme = 987654
```

`app_id` is the GitHub App ID, and `private_key_path` names its RSA PEM private
key on the controller host. The optional `installations` table maps GitHub
owner logins (organizations or users) to installation IDs. Owners not listed
there are discovered through GitHub's API and cached by the daemon. Find the
installation ID on the installed App's settings page.

`session_permissions` and `token_permissions` are optional tables mapping GitHub permission names to `"read"` or `"write"`. They request the complete grant for session tokens and `mj github-token` respectively; when absent, the full installation grant is used.

Each managed session may use repositories from only one App installation. A
bundle that resolves to multiple installations is rejected when the session is
created. App tokens are refreshed before they approach expiry and are delivered
to running remote/container sessions during credential sync. Local bare
sessions also receive periodic refresh when session credentials are configured.

See [GitHub App credentials](/github-app/) for creating an App and setting up
its repository permissions.

## Published images `[images]`

`repository` is an optional registry namespace string. `bundles` is a table mapping bundle IDs to tables of platform-to-image-reference strings; `mj image build` writes these assignments.

Retired `[quota]` keys `runtime` and `prefer` are accepted and ignored, then dropped on save. See [usage and quota](/usage-and-quota/).

## Bundles `[bundles.<id>]`

A bundle is a non-empty repository set. The primary repository becomes the
agent's working directory; other repositories are additional workspace roots.

```toml
[bundles.bifrost-dev]
primary_repo = "app"
cpus = "16"
memory = "16g"

[bundles.product]
primary_repo = "app"

[[bundles.product.repositories]]
id = "app"
github = "acme/app"
destination = "app"

[[bundles.product.repositories]]
id = "shared"
local = "/home/me/src/shared"
destination = "shared"
```

Bundle fields:

| Field | TOML type | Required | Validation and behavior |
| --- | --- | --- | --- |
| `primary_repo` | string | yes | Must exactly match one repository `id` in this bundle. |
| `repositories` | array of tables | yes | Must contain at least one repository. |
| `cpus` | string | no | Unset. The default container CPU count for this bundle's sessions, for example `"16"`. Set both `cpus` and `memory`, or neither. |
| `memory` | string | no | Unset. The default container memory for this bundle's sessions, for example `"16g"`. Set both `cpus` and `memory`, or neither. |

Repository fields:

| Field | TOML type | Required | Validation and behavior |
| --- | --- | --- | --- |
| `id` | string | yes | Valid, unique ID within the bundle. |
| `github` | string | exactly one source | Network Git URL or GitHub shorthand; cannot be combined with `local`. |
| `local` | path string | exactly one source | Absolute controller-side Git path used to resolve its network remotes; cannot be combined with `github`. |
| `destination` | path string | yes | Non-empty relative path below the target workspace; no `.` or `..` components. |

The `github` key accepts HTTP(S), SSH, scp-style SSH, and `git://` URLs on any
host, plus GitHub `owner/repository` shorthand. Sources cannot contain whitespace
or begin with `-`. Mjolnir removes HTTP userinfo before saving, retains SSH
usernames, and uses the saved URL for fetch and push. Private repositories
outside GitHub have no credential path in containers yet. A `local` path is inspected for that configuration; its local
commits, staged changes, unstaged changes, and untracked files are excluded
from an isolated clone. Repository destinations may not be equal, ancestors,
or descendants of one another.

Bundles are used by container and EC2 sessions. New bare sessions select an
existing directory instead: a local bare directory may be a plain folder, while
an SSH bare directory must be a committed Git project. `git_ref` is no longer
accepted; remove it and use the source remote's default branch. See
[Workspaces and bundles](/workspaces-bundles/) for network remotes, isolated
clones, and project memory.

## Machines `[machines.<id>]`

A machine is a host sessions run on: this computer or an SSH host, including
an EC2 host made with `mj ec2 create`. It owns the connection details, the remote workspace
directory bare runtimes use, and the mbx build cache every runtime on it
shares.

The machine `local` is this computer. It always exists, so a file only names
it when it carries a setting of its own.

| Field | TOML type | Required | Default | Accepted values |
| --- | --- | --- | --- | --- |
| `kind` | string enum | yes | none | `local` or `ssh`. Only the id `local` may hold `kind = "local"`. |

### `local`

```toml
[machines.local]
kind = "local"

[machines.local.build_cache]
max_size = "50GiB"
```

The only setting is the shared build cache below. Omit the table entirely to
use this machine's own defaults.

### `ssh`

```toml
[machines.builder]
kind = "ssh"
host = "builder.example.com"
user = "ubuntu"
identity_file = "/home/me/.ssh/mjolnir"
extra_args = ["-o", "ServerAliveInterval=30"]
workspace_prefix = ".local/share/hel/workspaces"
```

| Field | TOML type | Required | Default | Validation and behavior |
| --- | --- | --- | --- | --- |
| `host` | string | yes | none | OpenSSH host or config alias; non-blank and contains no whitespace. |
| `user` | string | no | unset (SSH/config default) | Cannot be empty, contain whitespace, or contain `@`. |
| `identity_file` | path string | no | unset (SSH/config default) | Private-key path passed to SSH; it is not required to be absolute. |
| `extra_args` | array of strings | no | empty | Additional OpenSSH arguments, passed in order. |
| `os` | string | no | `"posix"` | `"windows"` marks a Windows host whose OpenSSH default shell is `cmd.exe`. Only a bare runtime may run on it, directly in a selected checkout (no managed clone, review gate, git sandbox, or Mjolnir MCP tools); every other runtime kind on the machine is refused. Checkpoint, suspend, resume, and Move are not yet supported there. |
| `workspace_prefix` | path string | no | `".local/share/hel/workspaces"` | Per-session lifecycle/cleanup path prefix for bare runtimes on this machine. It does not select or relocate the remote Git project. May be home-relative or safely absolute. |

`host` and `user` are combined as `user@host`; put only the host or alias in
`host`. `workspace_prefix` cannot be empty, `/`, `.`, bare `~`/`~/`, or contain
`..`. A leading `~/` on a longer path is interpreted relative to the remote
login home.

Two machines may not describe the same SSH connection; one machine is one
host.

### Persistent EC2 hosts

`mj ec2 create <instance-type> --zone <zone> --cpus <count> --memory-gib <GiB>` provisions an SSH machine with a
Podman target. `mj ec2 list --region <region>` lists hosts and
`mj ec2 destroy <name> --region <region>` removes one. Instances outlive sessions.
The former `aws-ec2` machine kind is read only for historical records and cannot
launch sessions. Use [AWS EC2](/aws/) for command and storage options.

Running sessions publish live-delta checkpoints to the daemon’s local `session-mirrors/` store on worker attach, turn completion, Git ref or commit changes, an EC2 Spot interruption notice, and explicit Suspend. Work after the latest published mirror can still be lost if the target disappears.

`$MJ_KEEP_DIR` (`.mj/keep/<session-id>/`) holds large scratch files, evidence, and receipts. It is excluded from Git and daemon checkpoint mirrors. Move to another machine transfers it directly; Suspend discards it after the keep-discard consent prompt.

On Spot EC2 targets, `.mj/keep` syncs to S3 by default; on non-Spot EC2 targets, opt in with `keep_s3 = true` (the EC2 target setting; Automatic enables it on Spot) or `mj ec2 create --keep-s3`. The default bucket, `mj-keep-<account-id>-<region>`, is created lazily with public access blocked, AES-256 default encryption, versioning off, and a one-day abort-incomplete-multipart rule. Override it with `keep_bucket = "s3://bucket[/prefix]"` or `--keep-bucket s3://bucket[/prefix]`; use `keep_bucket = "off"` or `--keep-bucket off` to disable sync, including on Spot.

The daemon presigns short-lived URLs with its AWS credentials and sends them over the SSH relay; no IAM instance role is required. The worker uploads changed files directly to S3 on attach, turn completion, Git ref or commit changes, and Spot interruption notices, using multipart uploads above 16 MiB; the daemon completes multipart uploads and deletes removed keys. After EC2 host loss, automatic replacement or `mj resume` onto any target downloads and SHA-256-verifies saved files before starting the worker. A failed download or verification aborts Resume before worker start, preventing an empty directory from overwriting S3. Spot loss fencing preserves the prefix; intentional Suspend, Destroy, or Move to a target without matching S3 keep deletes the session prefix and incomplete multipart uploads.

### Build cache `[machines.<id>.build_cache]`

Linux raw local/SSH sessions and Podman/Docker sessions share native Go,
Gradle, Turbo, Nx and Bazel build caches by default. Mjolnir detects the tools
from manifests in the checkout root; it does not adopt or install a build
system. Native caches do not require mbx. Set `enabled = false` to disable
Mjolnir's cache setup for new sessions on the machine. Existing containers keep
their recorded mounts until recreated.

Rust and C/C++ also use the machine's mbx 1.22.0 or newer. Container mbx needs
a Linux host and a local filesystem with reflinks; install or upgrade it from
**Settings › Setup › Machines**. Raw Rust builds keep the host's existing Cargo
configuration. In C/C++ projects, private `cmake`, `make`, `gmake` and `ninja`
launchers use `mbx exec`, including the CMake configuration step.
For Autoconf projects, run `mbx exec ./configure` so configuration records the
cached compiler launchers before running `make`.
Each session copies the host executable to `mbx` under its own worker directory
and the container takes a snapshot of the host's mbx configuration in its own
control directory; the shared cache mount holds neither. Mjolnir checks the copy in the container before adding its
marked Cargo and `mbx` launchers. Both are refreshed when the session's worker is
launched, upgraded or restored, without interrupting running processes.
In Settings, open **Machines → [machine] → Build caches**, or search for
**mbx**, **cache**, or **build cache**. The machine row shows its configured
state and total budget; opening it resolves the host's actual defaults and
reports any compatibility limitations. See [Container targets](/containers/)
for cache prerequisites.

| Field | TOML type | Required | Default | Validation and behavior |
| --- | --- | --- | --- | --- |
| `enabled` | boolean | no | enabled for supported tools and local filesystems | `false` runs sessions on this machine without the cache. |
| `tools_directory` | path string | no | `~/.cache/mjolnir/build` on the machine | Absolute path on a local filesystem for Go, Gradle, Turbo and Bazel. Independent of mbx's directory and budget. |
| `directory` | path string | no | the host's native mbx cache directory | Must be absolute. It is a path on that machine, not on the controller. New sessions use the directory reported by native mbx; a missing or too-old mbx does not get a fallback cache. |
| `max_size` | string | no | the host's native mbx configuration | An mbx size such as `100GiB`. Configure limits on the machine with mbx. |

Go shares `GOCACHE` and adds `-trimpath` to `GOFLAGS`, which makes package cache
keys independent of checkout paths. Explicit environment overrides, including
`-trimpath=false`, win. Gradle uses a private user home for each checkout and
shares only task outputs. Existing user properties and initialization scripts
are preserved; repository cache settings and `--no-build-cache` still apply.
Turbo uses a per-project `TURBO_CACHE_DIR`. Bazel/Bazelisk launchers add a private
rc file with `build --disk_cache=...`; explicit command-line flags take
precedence, and `--ignore_all_rc_files` disables this configuration too.

Nx 23.2 or newer owns coordinated artifact and database sharing under the host's
`~/.nx`. Mjolnir mounts that real directory at the container's `HOME/.nx`;
checkout-specific state remains private. The standard image uses
`HOME=/home/hel`; custom Docker images with another home must declare `HOME`
in their target environment. Existing Nx cache overrides remain untouched and
may opt out of Nx's automatic sharing. Older Nx versions need an upgrade for
sharing between independent clones. Mjolnir never disables Nx cache validation.

These caches reuse completed outputs. Each tool manages its own retention and
locking; mbx's size and scheduler settings do not limit native caches. Task
caches require correctly declared inputs and outputs in the repository. Cache
stores persist when a session is destroyed. Private Gradle dependency caches
are not shared across containers.

The optional `scheduler` table controls mbx's shared compiler scheduler:

```toml
[machines.builder.build_cache.scheduler]
cpus = 8
memory = "24GiB"
```

| Field | TOML type | Required | Default | Validation and behavior |
| --- | --- | --- | --- | --- |
| `scheduler.cpus` | integer | no | unset (mbx uses the logical CPUs visible to it) | Must be a positive integer. Sets the machine-wide compiler permit pool shared by all builds. |
| `scheduler.memory` | string | no | unset (mbx uses 85% of detected memory, constrained by a Linux cgroup limit) | An mbx size such as `24GiB`, `24GB`, or `1.5GiB`, or `none` to disable memory weighting. This is a shared admission budget for compiles, not a hard memory cap. |

mbx shares this pool across independent builds on the machine. Compiler work
uses permits according to its estimated memory demand, so a compile can use
more than one permit. Configure scheduler values in the host's mbx
configuration; Mjolnir does not install a private mbx or create a fallback
cache configuration.

A section with every field unset is the same as no section at all.

Version 14 removes the global build-cache switch. Older configurations with
`[build_cache] enabled = false` load with caching explicitly disabled on every
existing local and SSH machine, including implicit `local`. This preserves the
old global override even when a machine explicitly requested caching. The next
save writes those machine settings and removes the global section. Machines
added afterward use the normal enabled default.

#### Shared build cache on Nitro

Nitro sandboxes keep a guest-local mbx cache. Set `remote = "s3://bucket/prefix"`
in `[machines.<id>.build_cache]` to read trusted CI's cache. Optional
`remote_region` defaults to the Nitro host's region. New hosts can use
`mj ec2 create --runtime nitro --cpus <count> --memory-gib <GiB> --mbx-remote s3://bucket/prefix` with optional
`--mbx-remote-region` to create or reuse and attach the instance profile.
For an existing host, use `aws ec2 associate-iam-instance-profile` and set
the configuration keys. A manually attached role needs both
`s3:GetObject` scoped to the cache prefix and unconditional `s3:ListBucket`
on the cache bucket so missing objects can be distinguished from access
failures. The proxy serves no bucket listing requests. Use `mj doctor`
to check the remote.

The namespace defaults to GitHub `owner/repository`, preserving the case
from `github`. Set `mbx_namespace` on a bundle repository to override it or
enable a repository without a GitHub source. The primary repository's
namespace is the guest default, or the first available namespace if the
primary has none. The guest can read every namespace in its bundle. The
proxy uses the host instance role and serves only reads on the private
guest-to-host link. mbx warns that this plain-HTTP hop does not protect
traffic from reading or modification in transit.

Grant S3 writes only to trusted CI. For GitHub Actions, run the seed build only
on pushes to the protected default branch and scope the AWS OIDC trust
policy to the repository, branch ref and `event_name:push` using a customized
subject. The CI environment uses:

```yaml
env:
  MBX_REMOTE_URL: s3://bucket/prefix
  MBX_REMOTE_NAMESPACE: ${{ github.repository }}
```

See [Shared build cache on Nitro](/project-environments/#shared-build-cache-on-nitro)
for the job and IAM trust configuration.

## Runtimes `[targets.<id>]`

A runtime says how a session runs on a machine: a bare checkout, Podman,
Docker, or Apple `container`. Every runtime requires a `kind` and names the
machine it runs on; `machine` defaults to `local` and is omitted from the file
when it is `local`.

| Field | TOML type | Required | Default | Accepted values |
| --- | --- | --- | --- | --- |
| `kind` | string enum | yes | none | `bare`, `podman`, `docker`, `apple-container`, or `nitro`. |
| `machine` | string | no | `"local"` | The id of a `[machines.<id>]` entry, or `local`. |
| `enabled` | boolean | no | `true` | `false` keeps the runtime configured but out of every picker; launch, resume and move refuse it, and running sessions continue. Written only when `false`. Detection never adds a kind its machine already has configured, enabled or not. |

Mjolnir checks what is there when the dashboard starts and whenever the
new-session or resume picker opens: this computer directly, and each SSH
machine with one SSH call. It adds each runtime kind a machine newly runs and
leaves out of the pickers any runtime that is gone, naming it under the list.
Version 19 added `enabled`; older builds refuse a version 19 file.

`permissions` is valid only on `bare`; setting it on another runtime is an
error. Build cache settings are valid only on a machine; setting them on a
runtime is an error.

### `bare`

```toml
[targets.localhost]
kind = "bare"
```

```toml
[targets.builder]
kind = "bare"
machine = "builder"
permissions = "guardian"
```

| Field | TOML type | Required | Default | Validation and behavior |
| --- | --- | --- | --- | --- |
| `permissions` | string enum | no; accepted only on an SSH machine | `"guardian"` | `guardian` preserves harness approvals; `yolo` disables sandbox checks and approval checks. Muse runs without permission checks under `yolo` too. Setting it on `local`, where the harness keeps its configured approvals, is an error. |

The new-session wizard asks for an existing absolute project directory on the
runtime's machine. A local bare directory may be a plain folder and does not
require Git. On `local` supported harnesses retain configured approvals because
there is no container or instance boundary; Muse's guardian is muse-acp's
auto-review, see [Harness limitations](/profiles/#harness-limitations). On an
SSH machine the wizard separately asks for an existing absolute remote Git
directory; when **Create isolated checkout** is checked on the final review,
the new checkout is created below the repository's own `.mj/clones/` tree. For EC2 hosts, `mj ec2 create` configures a persistent Podman runtime. See
[SSH and SSH Podman](/ssh/) and [AWS EC2](/aws/).

Review needs a committed Git checkout to capture changes. A local directory
session without one is created with review off for that session, and `mj new`
prints a notice saying so; `/review` explains that it cannot capture changes.
Git 2.39.5 or later is required on the controller and on SSH bare targets.
`mj doctor` checks both locations. Before-push review cannot review merged
work when Git is older.

### Common container fields

`podman`, `docker`, `apple-container`, and `nitro` accept the same container fields.

| Field | TOML type | Required | Default | Validation and behavior |
| --- | --- | --- | --- | --- |
| `image` | string | no | the project image or `ghcr.io/brokkai/mjolnir/session-base:latest` | A non-blank reference pins the session image. |
| `pull_policy` | string enum | no | `"auto"` | `auto`, `always`, `newer`, `missing`, or `never`. |
| `platform` | string | no | unset (runtime selection) | Image platform such as `linux/amd64` or `linux/arm64`; it also determines the required worker architecture when recognizable. |
| `cpus` | string | no | unset (no template override) | Runtime CPU value, for example `"8"`. Per-session selection can override it. See the size precedence below. |
| `memory` | string | no | unset (no template override) | Runtime memory value, for example `"32g"`. Per-session selection can override it. See the size precedence below. |
| `memory_hard_limit` | boolean | no | false on Docker and Podman, true on Apple containers and Nitro | Require a known budget with sufficient RAM to start a container. Nitro uses a fixed memory pool and requires this setting to stay enabled. |
| `environment` | table of strings or references | no | empty | Environment placed inside the target container. Values take the same forms as a profile's; see [Secrets](#secrets-secretstoml). Keys cannot be blank or contain `=`. |
| `workspace_storage` | table | no | `{ kind = "podman-volume" }` | Podman accepts all variants. Docker and Apple container reject non-default variants. |

A session's container size comes from the first of these that applies: a size
given for that session (a flag or the size picker), the bundle's `cpus` and
`memory`, the target's `cpus` and `memory` above, the size last saved for the
host, then 4 CPUs and 8 GiB. The result is capped at what the host reports.
A bundle or target size needs both fields set; a size saved for the host never
overrides a size written in this file.

The schema checks that `image` is non-blank but leaves CPU, memory, and platform
syntax to the selected runtime. A key a target table does not use is ignored,
and the daemon log names it once. Profile `environment` and target `environment`
are different: profile values configure the harness and profile commands, while
target values become container environment variables.

Pull-policy behavior:

- `auto` starts from an existing image and pulls only when absent. The daemon
  refreshes eligible moving tags for Podman, Docker, and Apple container in the background.
  Versioned tags, digest references, and local images remain pinned or cached.
  Apple container resolves `auto` during provisioning.
- `always` and `newer` request a launch-time refresh; Docker treats `newer` like
  `always` because it has no distinct newer-only mode.
- `missing` pulls only when no local copy exists.
- `never` requires a local copy.

The Podman workspace-storage table can be written inline:

```toml
workspace_storage = { kind = "podman-volume" }
# workspace_storage = { kind = "container-layer" }
# workspace_storage = { kind = "host-helper", root = "/srv/mj-workspaces", helper = ["sudo", "-n", "/usr/local/libexec/mj-workspace-helper"] }
```

The inline table's `kind` is a required string enum:

| `kind` value | Additional fields and TOML types | Validation and behavior |
| --- | --- | --- |
| `podman-volume` | none | Default; a named Podman volume backs `/workspace`. |
| `container-layer` | none | Stores `/workspace` in the disposable container layer. |
| `host-helper` | `root` (path string), `helper` (array of strings) | Both fields are required. `root` must be absolute. `helper` must contain at least one non-empty argument. The helper owns host storage lifecycle. |

See [Container targets](/containers/) and [Custom images](/custom-images/) for
runtime behavior.

### `podman`

```toml
[targets.podman]
kind = "podman"
pull_policy = "auto"
platform = "linux/amd64"
cpus = "8"
memory = "32g"
workspace_storage = { kind = "podman-volume" }

[targets.podman.environment]
EXAMPLE = "value"
```

All common container fields are accepted, and `workspace_storage` supports all
three Podman variants. A local Podman target runs rootless Podman on Linux,
including WSL2, and on native Windows through a Podman machine's rootless
connection. On macOS, use Docker or Apple container. On a Linux SSH machine
the container and any workspace volume live on that host, so supplemental
directory sources are paths on it rather than on the controller. It always
runs the harness unconstrained inside the container boundary. See
[Podman](/podman/) and [SSH and SSH Podman](/ssh/).

```toml
[targets.remote-podman]
kind = "podman"
machine = "builder"
```

### `docker`

```toml
[targets.docker]
kind = "docker"
pull_policy = "auto"
platform = "linux/amd64"
cpus = "8"
memory = "32g"

[targets.docker.environment]
EXAMPLE = "value"
```

All common fields except a non-default `workspace_storage` are supported, on
this machine or on an SSH machine. See [Docker](/docker/).

### `apple-container`

```toml
[targets.apple]
kind = "apple-container"
pull_policy = "auto"
platform = "linux/arm64"
cpus = "8"
memory = "32g"

[targets.apple.environment]
EXAMPLE = "value"
```

All common fields except a non-default `workspace_storage` are supported. With
`machine = "local"` the container runs on this Mac; with an `ssh` machine it
runs on that remote Apple-silicon Mac, which must run macOS 26 or newer. See
[Apple container](/apple-container/).

### `nitro`

```toml
[machines.ec2]
kind = "ssh"
host = "ec2-host.example.com"

[targets.nitro]
kind = "nitro"
machine = "ec2"
cpus = "4"
memory = "8g"
```

A session runs in its own Firecracker microVM (an AWS Nitro Sandbox) on an EC2
host reached over SSH; `machine` must name an `ssh` machine, and
`mj ec2 create --runtime nitro` writes both tables. All common fields except a
non-default `workspace_storage` are supported, but a sandbox cannot attach host
directories or share the host's mbx build cache: a session that asks for them
starts without and says so. RAM is a hard limit, taken from the memory pool the
host reserved at boot.

Build Nitro images for the host's architecture. The session runs as root in
the guest. The host pulls with crane as root. For a private registry, sign in
with `ssh host sudo crane auth login <registry> -u <user> --password-stdin`, replacing
the host, registry, and credentials.

`mj ec2 create` warms the base image plus bundle images assigned for the
host's platform. After a successful refresh, the Nitro host reclaims obsolete
images and keeps disks used by retained sandboxes and staged root replacements.

### Files written before version 12

Before version 12 one `[targets.<id>]` table fused the machine and the runtime,
with kinds named `local-bare`, `local-podman`, `local-docker`,
`apple-container`, `ssh-bare`, `ssh-podman`, `ssh-docker`, and `aws-ec2`.
Mjolnir still reads such a file when its `version` is 11 or lower: it derives
the machines, moves each container's `build_cache` onto the machine that owns
it, and writes the new shape on the next save. A file that says
`version = 12` or later must use the new kinds; an old one is refused with the spelling
to write instead.

## Complete compact example

This example contains the sections most installations need. Add other machine
and runtime kinds from the examples above rather than mixing fields between
variants.

```toml
version = 25

[phone]
enabled = true
bind = "127.0.0.1:3765"
tailscale_detect = true

[[review.reviewers]]
model = "claude-haiku-4.5"
effort = "high"

[profiles.codex-work]
kind = "codex"
home = "/home/me/.codex"

[profiles.claude-review]
kind = "claude"
home = "/home/me/.claude"

[bundles.product]
primary_repo = "product"

[[bundles.product.repositories]]
id = "product"
github = "acme/product"
destination = "product"

[machines.local.build_cache]
max_size = "100GiB"

[targets.localhost]
kind = "bare"

[targets.podman]
kind = "podman"
pull_policy = "auto"
```

## Process and path overrides

These variables affect the running controller or its companion processes. Set
them in the environment that starts the daemon, then run `mj daemon restart`.

| Variable | Purpose |
| --- | --- |
| `MJ_CONFIG_DIR` | Directory containing `config.toml`. |
| `MJ_DATABASE_URL`, `MJ_DATABASE_URL_FILE` | Connection URL of the PostgreSQL database that holds the sessions, or a file that contains it. Either overrides `[database]`. |
| `MJ_DATABASE_SCHEMA` | PostgreSQL schema to use with either of those. |
| `MJ_DATA_DIR` | Directory containing the private state database, recovery archives, logs, viewer state, diagnostics, and project memory. |
| `MJ_WORKER_BINARY` | Exact worker binary; highest-priority worker override and must name a file. |
| `MJ_WORKER_DIR` | Directory containing architecture-named portable Linux workers. |
| `MJ_WORKER_URL` | Fallback worker URL template; `{target}` expands to the target triple. Requires `MJ_WORKER_SHA256`. |
| `MJ_WORKER_SHA256` | Required 64-character hexadecimal digest for `MJ_WORKER_URL`. |
| `MJ_VOICE_WORKER` | Path to the local dictation helper. |
| `MJ_INSTANCE` | Instance name; same effect as `--instance`. |
| `MJ_SSH_CONTROL_MASTER` | Set to `0` to disable SSH connection sharing (ControlMaster) for diagnosis. Mjolnir learns how many sessions each shared connection carries from the server's refusal and has no setting for it; see the [SSH guide](/ssh/#sharing-connections-per-host). |
| `MJ_DEV_RESTART_STALE_DAEMON` | When set to any value, a client restarts a running daemon whose executable was replaced, or whose development workers changed, since it started, unless the daemon's build is newer than the client's. For development checkouts. |
| `MJ_TURN_STALL_TIMEOUT_MS` | Milliseconds of harness silence, with no tool call open, after which the worker ends the turn with the reason `harness_inactive`. Off unless set to a positive value. |
| `MJ_TURN_TOOL_STALL_TIMEOUT_MS` | Milliseconds one tool call may run before the worker ends the turn the same way. Off unless set to a positive value. |
| `MJ_GITHUB_CLI_BIN` | Path or command name for the GitHub CLI used to read tokens. |
| `RUST_LOG` | Tracing/log filter for Mjolnir processes. |
| `GH_TOKEN`, `GITHUB_TOKEN` | GitHub token source, checked in that order before `gh auth token`, for private clones and live non-local session sync when no session token override or App is configured. |
| `GIT_SSH_COMMAND` | Overrides Mjolnir's non-interactive SSH command for the Git the daemon runs to reach a remote: the clone cache, checkpoint base checks, managed worktree and publication checks on this computer, and a Move's read of its source. Git that runs on a target follows that target's own SSH settings. |

Worker lookup checks `MJ_WORKER_BINARY`, `MJ_WORKER_DIR`, packaged or sibling
workers, the native `mj-worker` companion for a bare runtime on this machine,
and finally the verified URL fallback.
The normal release installer already supplies both supported portable Linux
worker architectures.

Harness-home variables influence automatic first-run discovery and Settings'
**Detect profiles**. Existing profiles retain their configured homes:

| Harness | Discovery variable | Conventional home |
| --- | --- | --- |
| Codex | `CODEX_HOME` | `~/.codex` |
| Claude Code | `CLAUDE_CONFIG_DIR` | `~/.claude` |
| Kimi Code | `KIMI_CODE_HOME` | `~/.kimi-code` |
| Grok Build | `GROK_HOME` | `~/.grok` |
| Muse Code | `XDG_CONFIG_HOME` (parent of home) | `~/.config/muse` |
| OpenCode | `XDG_CONFIG_HOME` (parent of home) | `~/.config/opencode` |
| DSH | `DSH_ACP_DATA_DIR` | `~/.dsh` |

The release installer separately accepts `MJOLNIR_INSTALL_DIR` (preferred over
`INSTALL_DIR`), `MJOLNIR_GITHUB_OWNER`, `MJOLNIR_VERSION`, `GITHUB_TOKEN`, and
`PROFILE`. See [Install Mjolnir](/install/).

## Data that is not in `config.toml`

The platform data directory, or `MJ_DATA_DIR`, contains operational state:

- `postgres/` for the private PostgreSQL server, which holds sessions,
  workspaces, drafts, read frontiers, remembered resource choices, and prompt
  history, unless `[database]` names another server;
- `store.json` for which database belongs to this directory;
- `sessions/` for recovery archives;
- `projects/<project-key>/memory/` for canonical project memory;
- `logs/` and `daemon.log` for logs;
- `daemon.json` for daemon discovery;
- `api-token`, `phone-cookie-key`, `phone-cookie-revocations.json`, and
  `web-push-vapid.pk8` for API, viewer and push notification credentials and
  logout records. These stay files here, also when the database is on another
  server; and
- `diagnostics/` for diagnostic reports.

Session replicas sync with canonical project memory at checkpoints using a
line-by-line three-way merge, including deletions. If sessions change the same
lines, an available utility model merges them; otherwise the session being
merged wins. Mjolnir does not create a conflicts folder.

Claude Code uses native project memory. Other harnesses read and write their
session replica directly with their own file tools; startup context gives them
its path and describes the `MEMORY.md` index convention.

Do not hand-edit the database or daemon files. Use the TUI, viewer, and commands
in the [CLI reference](/cli-reference/). See [Durability and recovery](/durability/)
before moving or deleting session archives.

## Telemetry `[telemetry]`

```toml
[telemetry]
enabled = false
```

Error report collection is off by default. Changes take effect when the daemon restarts. `DO_NOT_TRACK` and `CI` can also disable collection.
