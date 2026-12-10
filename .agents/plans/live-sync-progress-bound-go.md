# Progress-based bound on live-sync bulk calls (Go port, #1870)

This ExecPlan is a living document maintained under `.agents/PLANS.md`. It
covers the Go implementation under `go/` only.

## Purpose / Big Picture

Live-sync bulk calls (`PrepareSync`, `ReadSyncRange`, `ReleaseSync`) inherit
the fixed 15-second relay RPC deadline (`relayRPCTimeout`,
`go/internal/sessionruntime/worker_client.go`). A large Git capture or a 1 MiB
range read over a slow SSH link can take longer than that while it is
actively making progress. The controller then abandons the connection, and
the worker keeps its exclusive live-sync permit until the capture finishes on
its own (#1868), so the next sync is refused.

After this change, on a protocol-117 connection, a live-sync bulk call is
bounded by inactivity: it fails only when nothing advances for one RPC window
(15 s). Progress is either a `live_sync_progress` frame the worker writes
while the work advances, or bytes of the reply arriving. When the window
lapses or the caller cancels, the controller abandons the connection; the
worker sees the disconnect while it is still preparing, kills the Git
subprocesses, removes the staging and releases the permit exactly once, so the
next sync succeeds. Older workers keep the fixed deadline and never see the
new frame.

## Progress

- [x] Protocol 117 constant and `RelayResponsePayloadLiveSyncProgress`
  (commit c663694c5).
- [x] Slice A: controller exchange (inactivity window, progress frames, reply
  bytes, legacy deadline) and tests.
- [x] Slice B: worker (concurrent disconnect watch, progress frames,
  cancellable Git capture, permit release) and tests.
- [x] Slice C: session actor (cancelled final-sync requests leave no work or
  trigger behind) and tests.
- [ ] Review rounds until clean.

## Decision Log

- Progress evidence is real work only. The worker writes a frame when a file
  is staged, a phase starts, a Git command's output or CPU/IO counters grew
  (sampled while that process lives), or a range chunk was read. No
  free-running heartbeat. Rationale: a stalled-but-alive Git must still hit the
  stall bound.
- Reply bytes count as progress on the controller. Rationale: the slow part of
  a range read is moving one large frame over SSH; the worker cannot interleave
  frames inside it.
- The window is the client's `requestTimeout` (15 s `relayRPCTimeout` by
  default), reused as an inactivity window, not a total cap. Rationale: the
  ticket asks to reuse the existing constant; no new guessed number.
- Cancellation of queued waits comes from the caller: when a final-sync caller
  stops waiting, the actor drops its queued request (and the trigger it put
  into `livePending`) or cancels the running task. No new timeouts on queues.
- The worker serves only `RelayProtocolVersion` (see
  `core.RelayProtocolRejection`), so a new worker always talks 117; legacy is
  a new controller with an old worker, handled by the client gate.

## Interfaces (shared by all slices)

    // go/internal/core/relay.go
    RelayLiveSyncProgressProtocol uint32 = 117 // == RelayProtocolVersion

    // go/internal/core/relay_protocol.go, wire variant "live_sync_progress"
    type RelayResponsePayloadLiveSyncProgress struct {
        Step  uint64 `json:"step"`  // strictly increasing within a request
        Phase string `json:"phase"` // e.g. "fields", "native", "supplemental",
                                    // "git:<id>", "read"
    }

A worker writes zero or more progress envelopes (same request ID and protocol
version, `result: ok`) before the final reply, only for `PrepareSync` and
`ReadSyncRange`, and only when the envelope's protocol version is >= 117.
`ReleaseSync` keeps its single `sync_released` reply as its explicit
completion; the controller still applies the inactivity window to it.

## Plan of Work

Slice A (controller, `go/internal/sessionruntime/worker_client_exchange.go`,
`worker_client_transport.go`, `worker_client_connect.go`, client test
fixtures, `session_manager_live_sync_run.go` only if needed):
`RelayClient.Call` gives live-sync bulk requests an inactivity window when
`c.protocolVersion >= RelayLiveSyncProgressProtocol`, and the existing fixed
`requestTimeout` deadline otherwise. `exchange` resets the window on every
progress frame (consumed inside `runExchange` like `LiveBaselineWaiting`) and
on reply bytes read from the proxy. A progress frame on a request that may not
carry one, or on a protocol below 117, is a protocol error. On lapse:
abandon the connection with an error naming the operation and "no progress",
stop timers, and leave nothing running that `Close` does not end.

Slice B (worker, `go/internal/worker/worker_runtime_unix*.go`,
`worker_runtime_unix_live_sync.go`, new shared helper in
`go/internal/core/subprocess*.go`): the serving loop runs `PrepareSync` (and
`ReadSyncRange`) off the loop goroutine, writes progress frames as they come
(coalesced: work never blocks on the writer), and watches `frames` for a
disconnect concurrently, as `awaitLiveBaseline` does. A disconnect cancels a
context threaded through staging; Git runs through a context-aware
`GitCommandRunner` (implements `Run` and `RunToFile`) that starts each command
in its own process group and kills and reaps the group on cancel, through a
new shared subprocess helper. The loop waits for the work to end before
returning, so the staging is gone and the permit released once.

Slice C (actor, `go/internal/sessionruntime/session_manager_actor.go` and its
tests): a final-sync request whose reply receiver is closed is pruned from
`finalPending`; the `livePending` trigger it set is cleared; a running final
sync whose caller left is cancelled through `a.memory.cancel`. The actor wakes
on those closures (`OneshotSender.Closed()`), so a caller cancelled while
queued behind the sync slot or a worker connection leaves nothing behind.

## Validation and Acceptance

Run with `go/scripts/go-dev test ./internal/<pkg> -run '<filter>'` from `go/`.

1. Virtual-time (`testing/synctest`) exchange: PrepareSync and ReadSyncRange
   that last over 3x the window succeed while progress keeps arriving.
2. Virtual-time silence over 1x the window fails with a stall error,
   abandons the connection, and leaves no goroutine behind.
3. Real worker with a fake `git` on `PATH` that blocks: disconnect kills it,
   removes `sync-staging/<id>`, releases the permit once; the next
   PrepareSync succeeds.
4. Final-sync caller cancelled while queued (slot busy, no connection) or
   running: no leftover sync starts and the running one is cancelled.
5. Protocol-116 peer: no progress expected, fixed deadline kept, no decode
   errors; wire round-trip of `live_sync_progress`.

## Outcomes & Retrospective

All three slices landed in one commit after the protocol commit. Only
live-sync replies are inspected for progress frames, so other RPC replies
are still decoded once. Staging and range reads still run as
`core.SpawnBlocking` work (runtime shutdown accounting and panic
containment); the serving loop only watches the connection meanwhile.
`TestSystemGitChildrenCannotStopOnAPrompt` in `internal/checkpoint` fails at
the base commit too, from this host's environment, not this change.
