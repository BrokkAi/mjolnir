---
title: Run the daemon over SSH
description: Use a native Windows dashboard or a browser with a Mjolnir daemon on a Linux computer.
---

SSH placement lets you run the Mjolnir daemon on a separate Linux computer
and use the terminal dashboard on your desktop, including native `mj.exe` on
Windows. The Linux computer owns your sessions, workers, settings and harness
credentials. Your desktop connects to its control connection through SSH. The
browser connects directly to the Linux computer's web viewer.

## Connect your desktop

Install Mjolnir on both computers using their own [installation instructions](/install/).
The client and daemon must use the same protocol; different builds can connect
when their protocols match.

The first time you run `mj` on a computer that has never run a daemon, it
asks where the daemon should run. Choose the second answer and enter an SSH
destination (`user@host`, or a Host from your SSH configuration). Mjolnir
connects to it, starts its daemon if needed, and saves the `[daemon]` table
below only after that connection works. If it cannot connect, it shows the
SSH error and asks again; you can go back and start a daemon on this computer
instead. SSH must already work without a password prompt. Press Ctrl-C to cancel a connection attempt. At a question, Ctrl-C or Ctrl-D leaves without choosing. To pass options such
as `-i` or a port, set them in your SSH configuration or in `ssh_args` below.

To set the placement yourself, or to change it later, set this in your
desktop's Mjolnir configuration:

```toml
[daemon]
runtime = "ssh"
host = "linux-box"             # an SSH destination or ~/.ssh/config alias
instance = "remote-dev"        # optional; defaults to the client's instance (none: the remote's own)
ssh_args = []                  # for example ["-i", "C:/Users/me/.ssh/id_ed25519"]
remote_command = "mj"           # or the installed executable's absolute Linux path
```

Only this placement table belongs on the desktop. Every other setting lives
on the daemon's machine; use the dashboard to edit daemon settings. To keep a
separate configuration for development, select the same named instance on
every invocation:

```console
mj --instance remote-dev daemon status
mj --instance remote-dev
```

Status names the configured daemon host and remote instance, the client configuration
file, both builds and both protocol versions. It reports `same_source: true`
when the builds match. If the protocols differ, update the older side through
its own installation channel. The SSH client never installs or replaces the
remote daemon.

SSH must work with key authentication and a trusted host key before Mjolnir
connects. Connect with `ssh linux-box` first to verify access and host trust.
Use your SSH configuration or `ssh_args` for connection options. Mjolnir runs
`remote_command` through the remote user's login shell, so the shell's profile
must put the installed `mj` on PATH. If it does not, use an absolute path such
as `/home/me/.local/bin/mj`. The remote configuration must use host or container
placement, rather than forwarding to another SSH daemon.

## Projects and settings

Project paths refer to the daemon's machine. Give an explicit Linux path when
starting a session from the command line:

```console
mj --instance remote-dev go --path /home/me/Projects/my-project
```

Your Windows current directory is not a Linux project path. The terminal
dashboard and browser are the remote client surfaces. The dashboard uses SSH
for daemon control. `mj` CLI commands that use the HTTP API connect to the
viewer directly, so the viewer must be reachable from the client computer.

## Reach the web viewer

SSH carries the control connection, not the web viewer's HTTP traffic. Open
the daemon's advertised viewer URL in your browser. The desktop must be able
to reach that address directly.

On the Linux computer, use working Tailscale detection:

```toml
[phone]
tailscale_detect = true
```

Or configure a reachable address and TLS, with certificate files on Linux:

```toml
[phone]
bind = "192.168.1.50:8080"
tls_cert = "/home/me/certs/viewer.crt"
tls_key = "/home/me/certs/viewer.key"
```

See [Web viewer](/web-viewer/) for setup. An advertised loopback address such
as `127.0.0.1`, or a wildcard such as `0.0.0.0`, produces an error telling you
to configure the daemon's viewer address. Control connections can work while
the viewer remains unreachable. A remote container daemon does not publish its
viewer for this mode.

## Logins, import, voice and images

**Settings → Login** starts the harness login on the daemon's machine and shows
its terminal in a dashboard pane. Press **Ctrl+]** to close the pane. Browser
OAuth callbacks to `localhost` on the Linux computer may not complete from your
desktop. Paste-code and API-key methods avoid that callback; available methods
depend on the harness. When the daemon's machine has no desktop, the Codex
ChatGPT sign-in uses a device code: the pane shows a web address and a code,
and you finish signing in from a browser on any computer.

**Import** reads your harness history on the client computer and uploads it to
the daemon. Choose the project path on the daemon's machine in the import dialog,
or pass `--path` to `mj import`. You can cancel while the history is uploading.
After the daemon starts registering the import, cancellation is no longer
available. The web viewer does not provide import.

**Voice** records audio on the client and sends it to the daemon for
transcription with the daemon's credentials. **Image paste** uploads the image
to the daemon when you paste it into a message.

Dashboard work that reads machine state also runs on the daemon. This includes
path completion, project and settings discovery, target tests, and installation
of the `mbx` build cache. The dashboard does not need those paths or tools on the
client computer.

## Development builds

To try a Windows client built from source against a daemon built from the same
commit, build both in the Linux computer's checkout. `mj` is pure Go, so Linux
builds the Windows client too, and Windows needs no build tools:

```bash
scripts/install.sh
GOOS=windows GOARCH=amd64 MJ_GO_OPTIMIZE=1 MJ_GO_PACKAGES=./cmd/mj \
  MJ_GO_OUTPUT="$PWD/go/bin/windows" go/scripts/build.sh
```

The first command installs the Linux build (see `CONTRIBUTING.md`). The second
writes `go/bin/windows/mj.exe`. Copy that file to the Windows computer, over
the `mj.exe` of an existing installation
(`%LOCALAPPDATA%\Programs\Mjolnir\bin` by default) or into any directory on
PATH, configure the selected instance's SSH placement, and run
`mj --instance remote-dev daemon status`: it names the configured host and
both builds, and reports `same_source: true` when they match.
