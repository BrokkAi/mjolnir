// Port of mj-daemon/src/server_runtime/projection.rs.

package daemon

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// Transcript projection parses every stored ACP content chunk. Keep that work
// off the control task, and allow only a small number of projections to use
// the blocking pool at once so a burst of active sessions cannot turn the
// pool into an unbounded queue.
const maxConcurrentConversationProjections int = 2

const conversationProjectionChannelCapacity int = 16

type conversationProjectionKey struct {
	ordinal uint64
	digest  string
}

// Rust: `ConversationProjectionKey::of`.
func conversationProjectionKeyOf(materialized *core.MaterializedSession) conversationProjectionKey {
	panic("unported: mj-daemon/src/server_runtime/projection.rs ConversationProjectionKey::of")
}

// Event ordinals are monotonic. A changed digest at one ordinal is also a
// new projection, which preserves the integrity-repair path without
// relying on string ordering for digests.
func (c *conversationProjectionKey) isNewerThan(other *conversationProjectionKey) bool {
	panic("unported: mj-daemon/src/server_runtime/projection.rs ConversationProjectionKey::is_newer_than")
}

type conversationProjectionRequest struct {
	materialized core.MaterializedSession
	key          conversationProjectionKey
	generation   uint64
}

type conversationProjectionResult struct {
	sessionID  string
	key        conversationProjectionKey
	generation uint64
	result     sessionruntime.Result[client.WebBrowserTranscript]
}

// Owns the one-at-a-time/latest-state scheduling for each session. The
// control loop remains the sole owner of these maps; background tasks only
// return completed browser projections through `results`.
type conversationProjectionDispatcher struct {
	projectors map[string]*controller.Mutex[client.BrowserTranscriptProjector]
	inFlight   map[string]struct {
		V0 conversationProjectionKey
		V1 uint64
	}
	pending     map[string]conversationProjectionRequest
	completed   map[string]conversationProjectionKey
	generations map[string]uint64
	permits     *controller.Semaphore
	results     sessionruntime.MpscSender[conversationProjectionResult]
	shutdown    context.Context
}

// Rust: `ConversationProjectionDispatcher::new`.
func newConversationProjectionDispatcher(results sessionruntime.MpscSender[conversationProjectionResult], shutdown context.Context) conversationProjectionDispatcher {
	panic("unported: mj-daemon/src/server_runtime/projection.rs ConversationProjectionDispatcher::new")
}

// Queue a session's newest durable view. At most one request is running
// and one newer request is retained for any given session.
func (c *conversationProjectionDispatcher) enqueue(materialized core.MaterializedSession) {
	panic("unported: mj-daemon/src/server_runtime/projection.rs ConversationProjectionDispatcher::enqueue")
}

// Finish one task and, when the session is still active, immediately
// launch the newest coalesced request. Returning `None` means the task
// failed or no longer belongs to the current in-flight request.
func (c *conversationProjectionDispatcher) finish(result conversationProjectionResult, sessionActive bool) (string, conversationProjectionKey, client.WebBrowserTranscript, bool) {
	panic("unported: mj-daemon/src/server_runtime/projection.rs ConversationProjectionDispatcher::finish")
}

// Drop queued/completed state after a controller reload removes a
// session. An in-flight task is allowed to finish; `finish` receives the
// current active-state guard and discards its result.
func (c *conversationProjectionDispatcher) forget(sessionID string) {
	panic("unported: mj-daemon/src/server_runtime/projection.rs ConversationProjectionDispatcher::forget")
}

func (c *conversationProjectionDispatcher) start(request conversationProjectionRequest) {
	panic("unported: mj-daemon/src/server_runtime/projection.rs ConversationProjectionDispatcher::start")
}
