// Port of mj-daemon/src/server_runtime/projection.rs.

package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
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
	display uint64
}

// Rust: `ConversationProjectionKey::of`.
func conversationProjectionKeyOf(materialized *core.MaterializedSession) conversationProjectionKey {
	return conversationProjectionKey{ordinal: materialized.AppliedEventOrdinal, digest: materialized.AppliedEventDigest}
}

// Event ordinals are monotonic. A changed digest at one ordinal is also a
// new projection, which preserves the integrity-repair path without
// relying on string ordering for digests.
func (c *conversationProjectionKey) isNewerThan(other *conversationProjectionKey) bool {
	return c.ordinal > other.ordinal || (c.ordinal == other.ordinal && (c.digest != other.digest || c.display > other.display))
}

func (c conversationProjectionKey) satisfiedBy(published conversationProjectionKey) bool {
	return !c.isNewerThan(&published)
}

// conversationProjectionGate bounds concurrent transcript projections while
// letting interactive on-demand reads jump ahead of queued SSE warmup renders.
type conversationProjectionGate struct {
	mu       sync.Mutex
	inUse    int
	capacity int
	high     []chan struct{}
	low      []chan struct{}
}

func newConversationProjectionGate(capacity int) *conversationProjectionGate {
	return &conversationProjectionGate{capacity: capacity}
}

func (g *conversationProjectionGate) acquire(ctx context.Context, highPriority bool) (func(), error) {
	g.mu.Lock()
	if err := ctx.Err(); err != nil {
		g.mu.Unlock()
		return nil, err
	}
	if g.inUse < g.capacity {
		g.inUse++
		g.mu.Unlock()
		return sync.OnceFunc(g.release), nil
	}
	ch := make(chan struct{})
	queue := &g.low
	if highPriority {
		queue = &g.high
	}
	*queue = append(*queue, ch)
	g.mu.Unlock()

	select {
	case <-ch:
		if err := ctx.Err(); err != nil {
			g.release()
			return nil, err
		}
		return sync.OnceFunc(g.release), nil
	case <-ctx.Done():
		g.mu.Lock()
		removed := removeProjectionWaiter(queue, ch)
		g.mu.Unlock()
		if !removed {
			g.release()
		}
		return nil, ctx.Err()
	}
}

func (g *conversationProjectionGate) release() {
	g.mu.Lock()
	if ch, ok := popProjectionWaiter(&g.high); ok {
		g.mu.Unlock()
		close(ch)
		return
	}
	if ch, ok := popProjectionWaiter(&g.low); ok {
		g.mu.Unlock()
		close(ch)
		return
	}
	g.inUse--
	g.mu.Unlock()
}

func popProjectionWaiter(queue *[]chan struct{}) (chan struct{}, bool) {
	q := *queue
	if len(q) == 0 {
		return nil, false
	}
	ch := q[0]
	q[0] = nil
	q = q[1:]
	if len(q) == 0 {
		q = nil
	}
	*queue = q
	return ch, true
}

func removeProjectionWaiter(queue *[]chan struct{}, target chan struct{}) bool {
	q := *queue
	for i, ch := range q {
		if ch != target {
			continue
		}
		copy(q[i:], q[i+1:])
		q[len(q)-1] = nil
		q = q[:len(q)-1]
		if len(q) == 0 {
			q = nil
		}
		*queue = q
		return true
	}
	return false
}

type conversationProjectionRequest struct {
	demandGeneration uint64
	tail             *wiretypes.SessionTail
	key              conversationProjectionKey
	generation       uint64
	display          client.BrowserToolDisplay
}

type conversationProjectionResult struct {
	demandGeneration uint64
	sessionID        string
	key              conversationProjectionKey
	generation       uint64
	result           async.Result[client.WebBrowserTranscript]
}

// Owns the one-at-a-time/latest-state scheduling for each session. The
// control loop remains the sole owner of these maps; background tasks only
// return completed browser projections through `results`.
type conversationProjectionDispatcher struct {
	demandGeneration uint64
	projectors       map[string]*async.Mutex[client.BrowserTranscriptProjector]
	inFlight         map[string]struct {
		V0 conversationProjectionKey
		V1 uint64
	}
	pending         map[string]conversationProjectionRequest
	retryOnRevision map[string]struct{}
	completed       map[string]conversationProjectionKey
	generations     map[string]uint64
	permits         *conversationProjectionGate
	results         async.MpscSender[conversationProjectionResult]
	shutdown        context.Context
	demandCtx       context.Context
	demandCancel    context.CancelFunc
	display         client.BrowserToolDisplay
	displayRevision uint64
}

// Rust: `ConversationProjectionDispatcher::new`.
func newConversationProjectionDispatcher(results async.MpscSender[conversationProjectionResult], shutdown context.Context) conversationProjectionDispatcher {
	return newConversationProjectionDispatcherWithGate(results, shutdown, newConversationProjectionGate(maxConcurrentConversationProjections))
}

func newConversationProjectionDispatcherWithGate(results async.MpscSender[conversationProjectionResult], shutdown context.Context, permits *conversationProjectionGate) conversationProjectionDispatcher {
	return conversationProjectionDispatcher{
		projectors: map[string]*async.Mutex[client.BrowserTranscriptProjector]{},
		inFlight: map[string]struct {
			V0 conversationProjectionKey
			V1 uint64
		}{},
		pending:         map[string]conversationProjectionRequest{},
		retryOnRevision: map[string]struct{}{},
		completed:       map[string]conversationProjectionKey{},
		generations:     map[string]uint64{},
		permits:         permits,
		results:         results,
		shutdown:        shutdown,
		display:         client.DefaultBrowserToolDisplay(),
	}
}

func (c *conversationProjectionDispatcher) setDisplay(display client.BrowserToolDisplay, revision uint64) {
	c.display = display
	c.displayRevision = revision
}

// A recipient rename can change an existing row without advancing the
// sender's journal. Retire the old projector and any outstanding render.
func (c *conversationProjectionDispatcher) enqueuePublication(old, tail *wiretypes.SessionTail) {
	if old != nil && conversationProjectionKeyOf(&old.Header) == conversationProjectionKeyOf(&tail.Header) && !wiretypes.SessionTailItemsEqual(*old, *tail) {
		c.forget(tail.Header.SessionID)
	}
	c.enqueue(tail)
}

// Queue a session's newest durable tail without materializing its items on the
// control loop. At most one request is running and one newer request is
// retained for any given session.
func (c *conversationProjectionDispatcher) enqueue(tail *wiretypes.SessionTail) {
	sessionID := tail.Header.SessionID
	delete(c.retryOnRevision, sessionID)
	key := conversationProjectionKeyOf(&tail.Header)
	key.display = c.displayRevision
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
					demandGeneration: c.demandGeneration,
					tail:             tail,
					key:              key,
					generation:       generation,
					display:          c.display,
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
		demandGeneration: c.demandGeneration,
		tail:             tail,
		key:              key,
		generation:       generation,
		display:          c.display,
	})
}

// Finish one task and, when the session is still active, immediately
// launch the newest coalesced request. Returning `None` means the task
// failed or no longer belongs to the current in-flight request.
func (c *conversationProjectionDispatcher) finish(result conversationProjectionResult, sessionActive bool) (string, conversationProjectionKey, client.WebBrowserTranscript, bool) {
	if result.demandGeneration != c.demandGeneration {
		slog.Debug("discarding superseded browser projection", "session_id", result.sessionID)
		return "", conversationProjectionKey{}, client.WebBrowserTranscript{}, false
	}
	expected, found := c.inFlight[result.sessionID]
	delete(c.inFlight, result.sessionID)
	if !found || expected.V0 != result.key || expected.V1 != result.generation {
		slog.Debug("discarding an out-of-date browser transcript projection", "session_id", result.sessionID)
		return "", conversationProjectionKey{}, client.WebBrowserTranscript{}, false
	}
	sessionID := result.sessionID
	key := result.key
	current := result.generation == c.generations[sessionID] && key.display == c.displayRevision
	var projected client.WebBrowserTranscript
	projectedOK := false
	switch {
	case result.result.Err == nil && sessionActive && current:
		c.completed[sessionID] = key
		projected, projectedOK = result.result.Value, true
		// Keep incremental cursors valid across ordinary sends and results,
		// but reset them when a rename retired this session's projector.
		projected.PresentationKey = fmt.Sprintf("s%d:%s", result.generation, projected.PresentationKey)
	case result.result.Err == nil:
		// An inactive session, or a result from an earlier lifecycle
		// generation, must not resurrect a conversation. Its next
		// active update gets a fresh generation.
		delete(c.projectors, sessionID)
		delete(c.completed, sessionID)
	default:
		delete(c.projectors, sessionID)
		slog.Warn("browser transcript projection failed", "session_id", sessionID, "error", result.result.Err)
	}
	if sessionActive {
		if pending, queued := c.pending[sessionID]; queued {
			delete(c.pending, sessionID)
			c.enqueue(pending.tail)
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

// A rollback can arrive during a warmup and be skipped as older. Retry it
// from the last named publication even if no further watch update arrives.
func (c *conversationProjectionDispatcher) retryAfterRejection(sessionID string, rejected conversationProjectionKey, latest *wiretypes.SessionTail) {
	if completed, ok := c.completed[sessionID]; ok && completed == rejected {
		delete(c.completed, sessionID)
	}
	if _, running := c.inFlight[sessionID]; running {
		return
	}
	// The rejected projector can carry entry cursors beyond a rollback.
	delete(c.projectors, sessionID)
	if latest == nil {
		return
	}
	latestKey := conversationProjectionKeyOf(&latest.Header)
	latestKey.display = c.displayRevision
	// If the owner is ahead of the publication, wait for its revision
	// instead of rendering the same rejected input in a loop.
	if latestKey != rejected {
		c.enqueue(latest)
	} else {
		c.retryOnRevision[sessionID] = struct{}{}
	}
}

// A repair and its rollback can coalesce into a publication identical to
// the rejected one. Retry once after processing the ordinary tail changes,
// which already remove any session they enqueue or forget.
func (c *conversationProjectionDispatcher) resumeRejected(published *wiretypes.RuntimeProjection) {
	for id := range c.retryOnRevision {
		delete(c.retryOnRevision, id)
		if tail := published.Transcripts.GetShared(id); tail != nil {
			c.enqueue(tail)
		}
	}
}

func (c *conversationProjectionDispatcher) clear(next uint64) {
	clear(c.retryOnRevision)
	if c.demandCancel != nil {
		c.demandCancel()
		c.demandCancel = nil
		c.demandCtx = nil
	}
	if len(c.inFlight) == 0 {
		c.generations = map[string]uint64{}
	} else {
		for id := range c.generations {
			if _, ok := c.inFlight[id]; ok {
				c.generations[id]++
			} else {
				delete(c.generations, id)
			}
		}
	}
	c.projectors = map[string]*async.Mutex[client.BrowserTranscriptProjector]{}
	c.pending = map[string]conversationProjectionRequest{}
	c.completed = map[string]conversationProjectionKey{}
	c.inFlight = map[string]struct {
		V0 conversationProjectionKey
		V1 uint64
	}{}
	c.demandGeneration = next
	if next != 0 {
		c.demandCtx, c.demandCancel = context.WithCancel(c.shutdown)
	}
}

// Drop queued/completed state after a controller reload removes a
// session. An in-flight task is allowed to finish; `finish` receives the
// current active-state guard and discards its result.
func (c *conversationProjectionDispatcher) forget(sessionID string) {
	delete(c.retryOnRevision, sessionID)
	delete(c.projectors, sessionID)
	delete(c.pending, sessionID)
	delete(c.completed, sessionID)
	// The generation wraps, as Rust's `wrapping_add` does.
	c.generations[sessionID]++
}

func (c *conversationProjectionDispatcher) start(request conversationProjectionRequest) {
	sessionID := request.tail.Header.SessionID
	projector, found := c.projectors[sessionID]
	if !found {
		projector = async.NewMutex(client.BrowserTranscriptProjector{})
		c.projectors[sessionID] = projector
	}
	queuedAt := time.Now()
	key := request.key
	generation := request.generation
	display := request.display
	permits := c.permits
	results := c.results
	demandCtx := c.demandCtx
	if demandCtx == nil {
		demandCtx = c.shutdown
	}
	goLogged("conversation projection", func() {
		releasePermit, err := permits.acquire(demandCtx, false)
		if err != nil {
			// Shutdown or ended browser demand canceled the wait for a permit.
			return
		}
		defer releasePermit()
		if demandCtx.Err() != nil {
			return
		}
		projection := core.SpawnBlockingIn(demandCtx, func() client.WebBrowserTranscript {
			started := time.Now()
			materialized := request.tail.Materialized()
			guard := projector.Lock()
			defer projector.Unlock()
			transcript := guard.ProjectWithDisplay(&materialized, display, browserToolDetailLoader(materialized.SessionID))
			slog.Debug("browser transcript projected",
				"target", "mj_controller::latency",
				"session_id", materialized.SessionID,
				"ordinal", materialized.AppliedEventOrdinal,
				"queue_ms", float64(started.Sub(queuedAt))/float64(time.Millisecond),
				"elapsed_ms", float64(time.Since(started))/float64(time.Millisecond))
			return transcript
		})
		// The blocking task is always awaited: it holds the projector, and
		// the permit is returned only once it has finished.
		transcript, joinErr := projection.Join(context.Background())
		releasePermit()
		var result async.Result[client.WebBrowserTranscript]
		if joinErr != nil {
			result.Err = fmt.Errorf("transcript projection task failed: %w", joinErr)
		} else {
			result.Value = transcript
		}
		message := conversationProjectionResult{demandGeneration: request.demandGeneration, sessionID: sessionID, key: key, generation: generation, result: result}
		if err := results.Send(demandCtx, message); err != nil && demandCtx.Err() == nil {
			slog.Debug("browser transcript projection result dropped after server shutdown", "error", err)
		}
	})
}
