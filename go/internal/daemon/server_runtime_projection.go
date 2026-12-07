// Port of mj-daemon/src/server_runtime/projection.rs.

package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"time"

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
	return conversationProjectionKey{ordinal: materialized.AppliedEventOrdinal, digest: materialized.AppliedEventDigest}
}

// Event ordinals are monotonic. A changed digest at one ordinal is also a
// new projection, which preserves the integrity-repair path without
// relying on string ordering for digests.
func (c *conversationProjectionKey) isNewerThan(other *conversationProjectionKey) bool {
	return c.ordinal > other.ordinal || (c.ordinal == other.ordinal && c.digest != other.digest)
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
	return conversationProjectionDispatcher{
		projectors: map[string]*controller.Mutex[client.BrowserTranscriptProjector]{},
		inFlight: map[string]struct {
			V0 conversationProjectionKey
			V1 uint64
		}{},
		pending:     map[string]conversationProjectionRequest{},
		completed:   map[string]conversationProjectionKey{},
		generations: map[string]uint64{},
		permits:     controller.NewSemaphore(maxConcurrentConversationProjections),
		results:     results,
		shutdown:    shutdown,
	}
}

// Queue a session's newest durable view. At most one request is running
// and one newer request is retained for any given session.
func (c *conversationProjectionDispatcher) enqueue(materialized core.MaterializedSession) {
	sessionID := materialized.SessionID
	key := conversationProjectionKeyOf(&materialized)
	if completed, found := c.completed[sessionID]; found && !key.isNewerThan(&completed) {
		return
	}
	generation := c.generations[sessionID]
	// `entry().or_default()` leaves the entry behind.
	c.generations[sessionID] = generation
	if inFlight, running := c.inFlight[sessionID]; running {
		if generation != inFlight.V1 || key.isNewerThan(&inFlight.V0) {
			pending, queued := c.pending[sessionID]
			if !queued || pending.generation != generation || key.isNewerThan(&pending.key) {
				c.pending[sessionID] = conversationProjectionRequest{
					materialized: materialized,
					key:          key,
					generation:   generation,
				}
			}
		}
		return
	}
	c.inFlight[sessionID] = struct {
		V0 conversationProjectionKey
		V1 uint64
	}{key, generation}
	c.start(conversationProjectionRequest{
		materialized: materialized,
		key:          key,
		generation:   generation,
	})
}

// Finish one task and, when the session is still active, immediately
// launch the newest coalesced request. Returning `None` means the task
// failed or no longer belongs to the current in-flight request.
func (c *conversationProjectionDispatcher) finish(result conversationProjectionResult, sessionActive bool) (string, conversationProjectionKey, client.WebBrowserTranscript, bool) {
	expected, found := c.inFlight[result.sessionID]
	delete(c.inFlight, result.sessionID)
	if !found || expected.V0 != result.key || expected.V1 != result.generation {
		slog.Warn("discarding an out-of-date browser transcript projection", "session_id", result.sessionID)
		return "", conversationProjectionKey{}, client.WebBrowserTranscript{}, false
	}
	sessionID := result.sessionID
	key := result.key
	current := result.generation == c.generations[sessionID]
	var projected client.WebBrowserTranscript
	projectedOK := false
	switch {
	case result.result.Err == nil && sessionActive && current:
		c.completed[sessionID] = key
		projected, projectedOK = result.result.Value, true
	case result.result.Err == nil:
		// An inactive session, or a result from an earlier lifecycle
		// generation, must not resurrect a conversation. Its next
		// active update gets a fresh generation.
		delete(c.projectors, sessionID)
		delete(c.completed, sessionID)
	default:
		delete(c.projectors, sessionID)
		slog.Warn(fmt.Sprintf("browser transcript projection failed: %s", result.result.Err), "session_id", sessionID)
	}
	if sessionActive {
		if pending, queued := c.pending[sessionID]; queued {
			delete(c.pending, sessionID)
			c.enqueue(pending.materialized)
		}
	} else {
		delete(c.pending, sessionID)
		delete(c.completed, sessionID)
	}
	if !projectedOK {
		return "", conversationProjectionKey{}, client.WebBrowserTranscript{}, false
	}
	return sessionID, key, projected, true
}

// Drop queued/completed state after a controller reload removes a
// session. An in-flight task is allowed to finish; `finish` receives the
// current active-state guard and discards its result.
func (c *conversationProjectionDispatcher) forget(sessionID string) {
	delete(c.projectors, sessionID)
	delete(c.pending, sessionID)
	delete(c.completed, sessionID)
	// The generation wraps, as Rust's `wrapping_add` does.
	c.generations[sessionID]++
}

func (c *conversationProjectionDispatcher) start(request conversationProjectionRequest) {
	sessionID := request.materialized.SessionID
	projector, found := c.projectors[sessionID]
	if !found {
		projector = controller.NewMutex(client.BrowserTranscriptProjector{})
		c.projectors[sessionID] = projector
	}
	queuedAt := time.Now()
	key := request.key
	generation := request.generation
	permits := c.permits
	results := c.results
	shutdown := c.shutdown
	goLogged("conversation projection", func() {
		permit, err := permits.Acquire(shutdown)
		if err != nil {
			// Shutdown ended the wait for a permit.
			return
		}
		projection := core.SpawnBlockingIn(shutdown, func() client.WebBrowserTranscript {
			started := time.Now()
			guard := projector.Lock()
			defer projector.Unlock()
			transcript := guard.Project(&request.materialized)
			slog.Debug("browser transcript projected",
				"target", "mj_controller::latency",
				"session_id", request.materialized.SessionID,
				"ordinal", request.materialized.AppliedEventOrdinal,
				"queue_ms", float64(started.Sub(queuedAt))/float64(time.Millisecond),
				"elapsed_ms", float64(time.Since(started))/float64(time.Millisecond))
			return transcript
		})
		// The blocking task is always awaited: it holds the projector, and
		// the permit is returned only once it has finished.
		transcript, joinErr := projection.Join(context.Background())
		permit.Release()
		var result sessionruntime.Result[client.WebBrowserTranscript]
		if joinErr != nil {
			result.Err = fmt.Errorf("transcript projection task failed: %w", joinErr)
		} else {
			result.Value = transcript
		}
		message := conversationProjectionResult{sessionID: sessionID, key: key, generation: generation, result: result}
		if err := results.Send(shutdown, message); err != nil && shutdown.Err() == nil {
			slog.Debug("browser transcript projection result dropped after server shutdown", "error", err)
		}
	})
}
