---
title: Error reporting
description: Learn what Mjolnir collects in error reports and how to control it.
---

Mjolnir can collect structured reports about daemon errors and daemon or worker
crashes. Collection is off by default.
Uploading is not enabled yet; a later release will turn it on. Until then,
events stay on the machine where the daemon runs.

## Control collection

To turn collection on, set this in `config.toml` and restart the daemon:

```toml
[telemetry]
enabled = true
```

To turn it off, set `enabled = false` and restart the daemon. You can also set
`DO_NOT_TRACK=1` in the daemon's environment. `CI` also turns collection off
when it is set to a value other than empty or `false`. The daemon decides at
startup. When it starts with collection off, it discards unsent events in
`pending/`.

Crashes captured while collection was off or local-only are never uploaded,
even if you enable uploading later. Turning uploading off and restarting the
daemon also ends earlier upload consent. A crash from a worker started under
that earlier consent cannot be uploaded after you turn uploading on again.

`mj daemon status` reports the running daemon's decision: whether it collects
and uploads, why it does not when off, the spool path, and how many events are
waiting in `pending/`.

## What an event contains

Each event has an event ID, time, platform, severity, Mjolnir version, build
channel, a generated title and grouping key, and build and process details.
A log event identifies the source code location and may include fixed error
classes and approved operation, harness, or target kinds. A crash event names
a crash category. It may also identify Mjolnir functions, source files relative
to the Go module, and line numbers from the crashing goroutine. Mjolnir includes
only frames it can verify against the executable that crashed. A different
build or an incomplete trace can leave the event with just the category.

Events never contain log message text, panic values, function arguments,
local paths, raw stack traces, server or user names, IP addresses, module lists,
or environment data. They do not contain
conversation text or arbitrary log attributes. Local logs and crash files can
contain more detail than these events.

These examples use made-up values. A log event looks like this:

```json
{
  "event_id": "0123456789abcdef0123456789abcdef",
  "timestamp": "2026-01-02T03:04:05Z",
  "platform": "go",
  "level": "error",
  "release": "mjolnir@1.2.3",
  "environment": "release",
  "message": "internal/daemon.example",
  "fingerprint": ["log", "internal/daemon", "example"],
  "tags": {"schema": "1", "process": "daemon", "os": "linux", "arch": "amd64", "revision": "abcdef1"},
  "contexts": {"mj": {"file": "example.go", "line": 42, "error_classes": ["permission"], "fields": {}}}
}
```

A crash event looks like this:

```json
{
  "event_id": "fedcba9876543210fedcba9876543210",
  "timestamp": "2026-01-02T03:04:05Z",
  "platform": "go",
  "level": "fatal",
  "release": "mjolnir@1.2.3",
  "environment": "release",
  "message": "crash worker runtime_error/nil_pointer",
  "fingerprint": ["crash", "worker", "runtime_error/nil_pointer"],
  "tags": {"schema": "1", "process": "worker", "os": "linux", "arch": "amd64", "revision": "abcdef1"},
  "exception": {"values": [{"type": "runtime_error/nil_pointer", "mechanism": {"type": "go_crash", "handled": false}}]}
}
```

## Where events are stored and sent

You can read each event as a JSON file under `<data dir>/telemetry/` on the
machine where the daemon runs. The directory has four subdirectories:

- `local/`: events collected for local use only. These are never uploaded.
- `pending/`: events waiting to be sent when uploading is enabled.
- `sent/`: events accepted by Sentry.
- `rejected/`: events that cannot be sent or accepted.

Mjolnir removes old files from `local/`, `sent/`, and `rejected/` as it prunes
old daemon logs. When uploading is available, Sentry will see the sending IP
address as part of the network connection. The Sentry project is to be set up
not to store IP addresses; it will store the event data described above.

The [Jev classifier](/security/#what-leaves-this-machine-by-default) is a
separate feature that sends conversation and other text to a hosted service.
Its controls are separate from error reporting.

## What may be missed

Some failures do not produce an event:

- A daemon crash before it owns its store, or after it releases the store while exiting.
- A worker crash before it owns its root directory.
- A process killed with `SIGKILL`, a power loss, or another death without a Go crash trace.
- A worker crash when no later worker runs from the same root, such as when the target is gone or the session is destroyed, or when only lifecycle operations attach to it.
- An error still waiting in memory when the daemon stops or dies, before it is written to a file. The error that ends a daemon run is logged after collection has stopped, so it stays in the daemon's log only.

Worker log errors and terminal or command-line client crashes are not collected.
