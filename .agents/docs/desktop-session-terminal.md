# The desktop app's session terminal

Design note for agents. The user-facing description is
`docs/src/content/docs/desktop.mdx`.

## What it is

A shell in a session's working directory on the session's target, shown in a
drawer of the desktop app. The pieces, in the order a keystroke meets them:

- `desktop/src/terminal/main.ts` is the terminal frame: xterm.js in a document
  of its own (`desktop/terminal.html`). It is a separate document because
  xterm.js writes inline styles; `desktop/electron/main.ts` serves that one
  document with a looser `style-src`, and the window keeps the strict policy.
- `desktop/src/app/TerminalDrawer.tsx` keeps one frame per session whose
  terminal was opened, and keeps them mounted while hidden.
- `POST /api/v1/viewer/sessions/{id}/terminal` and
  `POST /api/v1/viewer/terminals/{terminal}/input`
  (`go/internal/server/server_api_terminal_operations_streams.go`), cookie-only.
- `RuntimeState.ViewerOpenSessionTerminal`
  (`go/internal/daemon/daemon_terminal_streams.go`) runs the command on the
  pseudo-terminal runner the login terminal already used
  (`accounts.LoginTerminalServeChannels`).
- `Controller.SessionTerminalProcess` and `core.LocatorTerminalCommand` build
  that command for each target kind: `sh` locally, `<engine> exec -i -t` for a
  container, `ssh -tt` for a host, and the two combined for a container on a
  host.

The transport is the login terminal's: output is an NDJSON response body, input
is one POST per batch. There is no WebSocket because the desktop renderer
reaches the daemon only through Electron's `mj://app` protocol handler, which
forwards `fetch`.

## Who owns the shell

The daemon, for the HTTP response that carries its output. Closing the
response, the session's target going away, or the daemon stopping ends the
shell. Nothing is stored, and a daemon handoff does not wait for it: an open
response does not hold upgrade admission.

This was chosen over a worker-owned shell deliberately, as the smallest thing
that works on every target with mechanisms that already existed. Its cost is
stated in the docs: the shell does not survive a daemon restart or upgrade.

## If the shell has to survive a daemon restart

Then the worker must own it, as it owns the turn. That needs relay requests to
open, write, resize, read from an offset, and close a pseudo-terminal in
`go/internal/worker`, a new `Relay…Protocol` constant with the minimum-protocol
cases in `go/internal/core/relay_protocol.go`, a bounded scrollback in the
worker for a viewer that reattaches, and a decision on whether an open shell
keeps an idle worker from being replaced. The HTTP routes and the frame would
not change shape: the daemon would relay instead of running the process.

## Known limits

- No terminal for a Windows host or target (`LocatorTerminalCommand` refuses
  with what to use instead).
- A dropped SSH connection to a container host can leave podman an exited exec
  record, because the terminal cannot use the output drain of
  `core.DrainedContainerExec`, which is a pipe.
- The shell gets the target's environment, not the worker's launch
  environment, so a profile's `environment` entries are absent from it.
