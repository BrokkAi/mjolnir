# Move the session terminal into the worker so its shell survives a daemon restart

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. It is maintained in accordance with `.agents/PLANS.md`.

## Purpose / Big Picture

The desktop app has a terminal drawer: a shell in a session's working directory. Until this change the daemon ran that shell, so restarting or upgrading the daemon killed it, and a Windows session had no terminal at all. After this change the session's worker runs the shell. A person can leave `npm run dev` running in the drawer, restart the daemon (`mj daemon restart`), and find the same shell with the same process still running and its recent output on the screen. Quitting the desktop app and opening it again shows the same shell too. A session on Windows gets PowerShell.

To see it working: open a session's terminal, run `echo $$` and note the number, run `mj daemon restart` in another terminal, and run `echo $$` again in the drawer. The number is the same. `tests/e2e/viewer_session_terminal.py` checks exactly this without the desktop app.

## Progress

- [x] (2026-12-10 15:05Z) Reconnaissance of the relay protocol, the worker's connection handling, idle admission and teardown.
- [x] (2026-12-10 15:40Z) Milestone 1: `core.StartOnPTY` shared by the login terminal and the worker.
- [x] (2026-12-10 16:30Z) Milestone 2: the relay request and the worker's terminal registry, with idle admission.
- [x] (2026-12-10 17:00Z) Milestone 3: the daemon relays; the daemon-owned shell is removed.
- [x] (2026-12-10 17:20Z) Milestone 4: the desktop frame reattaches by offset.
- [ ] Milestone 5: end-to-end script and documentation done; the Windows lane has not run the Windows worker's test yet.

## Surprises & Discoveries

- Observation: closing the pseudo-terminal's master does not end a read that is blocked on it, so a job that ignores the hangup and holds the terminal open left the registry waiting forever.
  Evidence: the goroutine dump of `TestClosingSessionTerminalsEndsTheShellAndItsJobs` showed the reader in `syscall.Read` under `sessionTerminalFinishOutput`. Ending a shell now reads its process tree before the hangup and kills what is left of it, and a shell that exits by itself no longer waits for a reader a surviving job holds.
- Observation: a job runs in a process group of its own, so killing the shell's group does not reach it, and once the shell has exited nothing says the job belonged to the terminal.
  Evidence: the same test, whose job survived a group kill. The tree is therefore read while the shell is alive.
- Observation: `mj new --json` answers before the worker exists; attaching then answered 503 "relay proxy program ... is missing".
  Evidence: the end-to-end script's first run. It now waits for the session to be `running`.
- Observation: `reserve_idle` is sent only on the worker replacement path, for both an automatic upgrade and a replacement the person asked for.
  Evidence: `controller_checkpoint_workspace_lease.go`. The request gained `automatic_upgrade` so the worker refuses only the first for a live shell.

## Decision Log

- Decision: the worker owns the shell; the daemon keeps only connections.
  Rationale: the worker is the process that outlives a daemon restart and already owns the turn. `AGENTS.md` forbids daemon memory that a worker or the database cannot give back, and forbids an upgrade cancelling work that cannot start again from durable state. A shell is such work.
  Date/Author: 2026-12-10, Claude.
- Decision: one relay request type, `session_terminal`, with an `operation` field, instead of five request types.
  Rationale: every relay request type must be added to about ten exhaustive switches in the worker. The five operations share one admission class and one handler.
  Date/Author: 2026-12-10, Claude.
- Decision: a session has at most one live shell, and the worker decides that (`ensure` returns the live one or starts one).
  Rationale: a viewer that reconnects, or a second window, must find the shell that exists instead of starting another. Putting the rule in the worker means two viewers cannot race to create two.
  Date/Author: 2026-12-10, Claude.
- Decision: a live shell refuses a worker replacement nobody asked for; a suspend is refused only while a shell has a command in the foreground.
  Rationale: an automatic upgrade and the parking of an idle sub-agent lose nothing by waiting, and a shell cannot be started again. A suspend or a Move is asked for, so a forgotten shell at its prompt must not hold it up, but a command running in the terminal is work in the checkout, exactly as a `!` command is, and the checkpoint would catch it mid-write. The review of the first version found both gaps: parking reserved as an asked-for replacement, and suspend looked at nothing.
  Date/Author: 2026-12-10, Claude.
- Decision: the shell gets the worker process's environment, not the harness's session environment.
  Rationale: the session environment is rebuilt with each harness start and carries the profile's credentials; the terminal must exist when the harness is down and is the person's own shell. This matches what the daemon-owned terminal did.
  Date/Author: 2026-12-10, Claude.
- Decision: the registry hangs off `RelayCell`, not `connectionRuntime`.
  Rationale: the suspend path (`finishAcceptedSuspendOf`) must end the shells before it writes the receipt that says the checkout is quiet, and it has the relay cell but not the connection runtime.
  Date/Author: 2026-12-10, Claude.
- Decision: ending a shell kills its process tree; a shell that exits by itself leaves a `nohup` job alone.
  Rationale: the first is what the person asked for and what a worker shutdown needs. The second is what closing a terminal window does, and the job still ends with the session's worker.
  Date/Author: 2026-12-10, Claude.
- Decision: no fallback to the daemon-owned shell for a worker older than protocol 115.
  Rationale: two mechanisms for one job. An older worker is replaced automatically when its session is idle; until then the drawer says so.
  Date/Author: 2026-12-10, Claude.

## Outcomes & Retrospective

The shell survives a daemon restart, a daemon outage and an app restart: `tests/e2e/viewer_session_terminal.py` shows the same process id and environment before and after `mj daemon restart`, with no output sent twice, and the desktop app driven against a real daemon shows the same. Not yet shown: the Windows worker's PowerShell terminal, which only the Windows CI lane can run, and the terminal on an SSH target, which now needs nothing target-specific because the worker starts the shell where it already runs.

## Context and Orientation

Mjolnir has two kinds of process. The daemon (`mj daemon-run`, code under `go/internal/daemon`, HTTP routes under `go/internal/server`) is the control plane. Each session has one worker (`mj-worker`, code under `go/internal/worker`), which runs on the session's target: the local machine, a container, or a machine reached over SSH. The daemon talks to a worker over the relay protocol: JSON frames on a connection the daemon opens by running `hel worker proxy` on the target, which connects to the worker's control socket. One connection carries one request at a time, in both directions. Opening more connections is routine: `controller.Controller.ReconnectCommand(sessionID)` gives the command and `sessionruntime.ConnectRelayClient(ctx, &spec, sessionID)` runs it and completes the handshake.

Relay requests are types in `go/internal/core/relay_protocol.go`. Each has a method name, a minimum protocol version (`RelayRequestMinimumProtocol`), and an entry in `relayRequestVariants`. Protocol version constants are in `go/internal/core/relay.go`; `RelayProtocolVersion` is the newest. A worker and a daemon negotiate the highest version both know, and `core.RelayRequestSupportedAt(request, version)` says whether a request may be sent.

A worker may be replaced by a newer build only when it is idle. The daemon asks with the relay request `reserve_idle`; the worker decides under its relay writer lock in `DurableRelay` (`go/internal/worker/relay_requests.go`, the `RelayRequestReserveIdle` case). Reviewers hold "admissions" (`go/internal/worker/relay_reviewer_admission.go`) that make that decision refuse; a live shell does the same here.

A pseudo-terminal (PTY) is what makes a program believe it is talking to a terminal: `go/internal/accounts/login_terminal_unix.go` and `login_terminal_windows.go` open one with `github.com/charmbracelet/x/xpty` for the `mj login` terminal.

Before this change the session terminal lived in: `core.LocatorTerminalCommand` (`go/internal/core/targets.go`), `Controller.SessionTerminalProcess` (`go/internal/controller/controller_backend.go`), `RuntimeState.ViewerOpenSessionTerminal` (`go/internal/daemon/daemon_terminal_streams.go`), routes in `go/internal/server/server_api_routes.go` and `server_api_terminal_operations_streams.go`, and the desktop frame `desktop/src/terminal/main.ts` with its drawer `desktop/src/app/TerminalDrawer.tsx`.

## Plan of Work

Milestone 1. Add `go/internal/core/pty_unix.go` and `pty_windows.go` with `StartOnPTY(command *exec.Cmd, cols, rows uint16) (PTY, error)` and `PTYReadEnded(err error) bool`, moved from the login terminal's `startLoginTerminal` and `loginReadEnded`, which then call them. The login terminal's tests in `go/internal/accounts` must still pass.

Milestone 2. In `go/internal/core/relay.go` add `RelaySessionTerminalProtocol uint32 = 115` and make it `RelayProtocolVersion`. In `relay_protocol.go` add `RelayRequestSessionTerminal` (method `session_terminal`) and `RelayResponsePayloadSessionTerminal` (type `session_terminal`). In `go/internal/worker/session_terminal.go` add `SessionTerminals`, a registry with its own lock that lives as long as the worker's `runDaemonBody`, held in `connectionRuntime`. A terminal reads its PTY into a ring of the last 1 MiB and never waits for a viewer. Creating a terminal takes an admission on the relay writer, modelled on `reviewerAdmissionAcquire`, which is refused while the worker is quiesced or reserved and which makes `reserve_idle` refuse until the shell has exited. The connection handler in `worker_runtime_unix.go` answers the request directly; a `read` waits up to `core.RelayChangeWaitBound` for output, as `wait_for_change` does.

Milestone 3. `RuntimeState.ViewerAttachSessionTerminal` opens two relay connections for the response that carries the output: one for the read loop, one for input. It keeps them in a registry keyed by terminal id so the input route can find the input connection; the registry holds connections only, which the next daemon rebuilds when the viewer attaches again. Remove `LocatorTerminalCommand` and `SessionTerminalProcess`.

Milestone 4. The frame sends `terminal_id` and `after` when it reconnects, writes each frame's bytes at its offset, and reconnects by itself when the stream is cut. Ending a shell is an explicit `DELETE`.

Milestone 5. Extend `tests/e2e/viewer_session_terminal.py`: the shell's process id is the same before and after `mj daemon restart`, and a viewer that attaches again is sent only what it lacks. `TestALiveSessionTerminalRefusesAnAutomaticUpgradeAndNoShellStartsUnderAReservation` in `go/internal/worker` covers the upgrade refusal. Update `docs/src/content/docs/desktop.mdx`, `security.md`, and `.agents/docs/desktop-session-terminal.md`. Dispatch `go-windows.yml` for the Windows worker's test.

## Concrete Steps

From `go/`:

    scripts/go-dev build ./...
    scripts/go-dev test ./internal/core -run 'SessionTerminal|PTY' -count=1
    scripts/go-dev test ./internal/worker -run SessionTerminal -count=1
    scripts/go-dev test ./internal/accounts ./internal/server -count=1
    GOOS=windows scripts/go-dev vet ./internal/core ./internal/worker ./internal/daemon ./internal/server ./internal/accounts
    GOOS=darwin scripts/go-dev vet ./internal/core ./internal/worker ./internal/daemon ./internal/server ./internal/accounts

From the repository root, after `go/scripts/build.sh`:

    cd tests/e2e && python3 viewer_session_terminal.py --mj ../../go/bin/mj --worker ../../go/bin/mj-worker

## Validation and Acceptance

The end-to-end script prints one JSON line and exits 0. It fails before milestone 3 at the step that compares the shell's process id across `mj daemon restart`. The desktop app, driven against a real daemon, shows the same shell after the daemon restarts, with no "press Enter" prompt.

## Idempotence and Recovery

Every step is an ordinary source edit. The relay protocol number 115 must not be reused for anything else once pushed. A daemon at protocol 115 still talks to an older worker at its own version; only the terminal is unavailable there.

## Artifacts and Notes

None yet.

## Interfaces and Dependencies

In `go/internal/core/relay_protocol.go`:

    type RelaySessionTerminalOperation string // "ensure", "read", "write", "resize", "close"

    type RelayRequestSessionTerminal struct {
        Operation  RelaySessionTerminalOperation `json:"operation"`
        TerminalID string                        `json:"terminal_id"`
        Cols       uint16                        `json:"cols"`
        Rows       uint16                        `json:"rows"`
        After      uint64                        `json:"after"`
        Data       string                        `json:"data"` // base64, for "write"
    }

    type RelayResponsePayloadSessionTerminal struct {
        TerminalID string  `json:"terminal_id"`
        Offset     uint64  `json:"offset"`   // of the first byte of Data
        Data       string  `json:"data"`     // base64
        Reset      bool    `json:"reset"`    // output before Offset was dropped from the ring
        Exited     bool    `json:"exited"`
        ExitCode   uint32  `json:"exit_code"`
        Failure    *string `json:"failure"`
    }

In `go/internal/worker/session_terminal.go`:

    func NewSessionTerminals(cwd string, admit sessionTerminalAdmit) *SessionTerminals
    func sessionTerminalAdmission(relay *RelayCell) sessionTerminalAdmit
    func (t *SessionTerminals) Serve(ctx context.Context, request core.RelayRequestSessionTerminal) (core.RelayResponsePayloadSessionTerminal, error)
    func (t *SessionTerminals) Close()

In `go/internal/server/server_api_terminal_operations_streams.go`, on `TerminalStreams`:

    ViewerAttachSessionTerminal(ctx context.Context, sessionID string, request SessionTerminalAttach, shutdown context.Context) (string, TerminalStream, error)
    ViewerSessionTerminalInput(ctx context.Context, sessionID, terminalID string, input client.TerminalInput) error
    ViewerEndSessionTerminal(ctx context.Context, sessionID, terminalID string) error

Revision 2026-12-10: recorded what implementation found (the blocked reader, process groups of jobs, the purpose of `reserve_idle`), the decisions that followed, and the outcome. The registry's constructor takes an admission function instead of the relay cell, so its tests need no relay.

Revision 2026-12-10 (review): `reserve_idle` carries `unrequested` instead of `automatic_upgrade` and parking uses the new `core.WorkerReplacementIdlePark`; a suspend is refused for a command in the terminal's foreground; a finished shell is never signalled after it is reaped; an attachment's first frame says where history ends so the viewer does not answer old terminal queries.
