# The session terminal

Design note for agents. The user-facing description is
`docs/src/content/docs/desktop.mdx`; the plan that built it is
`.agents/plans/worker-owned-session-terminal.md`.

## What it is

A shell in a session's working directory on the session's target, shown in a
drawer of the desktop app. The session's worker owns the shell and the last
megabyte of its output. The daemon only relays, so the shell outlives the
daemon and the app, and a viewer attaches again at the offset it had reached.

The pieces, from the shell outwards:

- `go/internal/worker/session_terminal.go` (`SessionTerminals`) starts the
  shell on a pseudo-terminal (`core.StartOnPTY`), reads it into a ring, and
  answers the relay request. `session_terminal_unix.go` and
  `session_terminal_windows.go` hold the shell command (a login shell;
  PowerShell on Windows) and how it is ended. The registry is created by the
  worker's daemon body and hangs off `RelayCell.terminals`, so it outlives
  harness restarts.
- `core.RelayRequestSessionTerminal` (protocol 115) carries five operations:
  `ensure`, `read`, `write`, `resize`, `close`. A `read` waits up to
  `core.RelayChangeWaitBound` for output and so occupies its connection.
- `go/internal/daemon/daemon_session_terminal.go` holds two relay connections
  per attached viewer stream: one reads, one carries input. They are
  connections only; the next daemon opens its own.
- Routes, cookie-only, in `go/internal/server/server_api_routes.go`:
  `POST /api/v1/viewer/sessions/{id}/terminal` (attach; NDJSON of
  `server.SessionTerminalFrame`), `POST .../terminal/{terminal}/input`,
  `DELETE .../terminal/{terminal}`.
- `desktop/src/terminal/main.ts` is the frame: xterm.js in a document of its
  own, because xterm.js writes inline styles and the window keeps a strict
  content policy. It reattaches by itself when its stream is cut.
  `desktop/src/app/TerminalDrawer.tsx` keeps one frame per session.

## Rules it relies on

- One live shell per session, decided by the worker (`ensure`), so two viewers
  share a shell instead of racing to start two.
- A live shell holds an admission on the relay writer
  (`sessionTerminalAdmission`). `reserve_idle` marked `unrequested` (an
  automatic upgrade, or the parking of an idle sub-agent:
  `core.WorkerReplacement.Unrequested`) is refused while one is held, and no
  shell is admitted under a barrier. A replacement the person asked for ends
  the shell.
- A suspend is refused while a shell has a command in the foreground
  (`SessionTerminals.ForegroundJobs`, read from the terminal's foreground
  process group), as it is for a `!` command. A shell at its prompt does not
  refuse it. A ConPTY cannot say, so Windows never refuses.
- The first frame of an attachment says how much the shell had printed
  (`live_from`). The frame draws output before that with its own replies
  switched off: xterm answers the terminal queries it is shown, and an answer
  to a query from history would arrive at the prompt as typed text.
- Ending a shell hangs it up, then kills what is left of the process tree
  that was read before the hangup. A job that outlives a shell that exited by
  itself (`nohup`) is left alone until the worker stops.
- A worker older than protocol 115 hosts no terminal. There is no
  daemon-owned fallback; the route answers 409 and says the worker is
  replaced when the session is idle.

## Known limits

- The shell gets the worker's environment, not the harness's session
  environment, so a profile's `environment` entries are absent from it.
- A shell's writes are not coordinated with checkpoints, like any editor
  outside the agent.
- The API file-write and child-close paths take a checkpoint barrier without
  `reserve_idle` and do not look at the terminal.
