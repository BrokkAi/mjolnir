// Port of mj-daemon/src/daemon/purge.rs.

// Purge legacy untracked checkpoint payloads.
//
// Each selected session takes its own lifecycle admission, and only for the
// rewrite of that one archive. The admission moves into the blocking task
// that rewrites the archive, so it is released when that task returns,
// panics, or is dropped. That admission is the recovery gate. It does not
// hold daemon-handoff admission. The blocking task's cancellation probe
// stops verification and rewriting when the client disconnects or the
// upgrade gate closes, and the commit step takes handoff admission only
// for the install, the checkpoint swap, and the removal of the old archive.
// A session another lifecycle operation already owns is skipped (`--all`)
// or refused (`--session`) without waiting. Reported bytes are the archive
// file's on-disk delta, or for a dry run the compressed size of the removed
// untracked ZIP entries.

package daemon

import (
	"context"
	"sync/atomic"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/server"
)

const lifecycleBusy = "lifecycle operation in progress"

const shuttingDown = "daemon is shutting down"

const handoffMessage = "the Mjolnir daemon is being replaced by an upgrade; ask again"

const cancelled = "purge untracked was cancelled"

func (r *RuntimeState) purgeUntracked(ctx context.Context, request server.PurgeUntrackedRequest, cancel *atomic.Bool) (server.PurgeUntrackedResponse, error) {
	panic("unported: mj-daemon/src/daemon/purge.rs RuntimeState::purge_untracked")
}

func purgeSessionIDs(ctx context.Context, request *server.PurgeUntrackedRequest) ([]string, error) {
	panic("unported: mj-daemon/src/daemon/purge.rs purge_session_ids")
}

func busyRow(single bool, sessionID string) (server.PurgeUntrackedSession, error) {
	panic("unported: mj-daemon/src/daemon/purge.rs busy_row")
}

func cancelledReport(sessions []server.PurgeUntrackedSession, dryRun bool) (server.PurgeUntrackedResponse, error) {
	panic("unported: mj-daemon/src/daemon/purge.rs cancelled_report")
}

func handoffReport(sessions []server.PurgeUntrackedSession, remaining []string, dryRun bool) (server.PurgeUntrackedResponse, error) {
	panic("unported: mj-daemon/src/daemon/purge.rs handoff_report")
}

func purgeReport(sessions []server.PurgeUntrackedSession, dryRun bool) server.PurgeUntrackedResponse {
	panic("unported: mj-daemon/src/daemon/purge.rs report")
}

func skipped(sessionID string, reason string) server.PurgeUntrackedSession {
	panic("unported: mj-daemon/src/daemon/purge.rs skipped")
}

func failed(sessionID string, reason string) server.PurgeUntrackedSession {
	panic("unported: mj-daemon/src/daemon/purge.rs failed")
}

func sessionRow(sessionID string, outcome controller.PurgeSessionOutcome) server.PurgeUntrackedSession {
	panic("unported: mj-daemon/src/daemon/purge.rs session_row")
}

func wireNotes(notes []checkpoint.StashUntrackedNote) []server.PurgeUntrackedStashNote {
	panic("unported: mj-daemon/src/daemon/purge.rs wire_notes")
}
