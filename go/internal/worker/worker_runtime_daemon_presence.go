// Port of mj-worker/src/worker_runtime/daemon_presence.rs.

// One owner for "is the daemon collecting this session's requests?".
//
// The worker serves several long-lived relay connections owned by different
// daemon actors: the session actor attaches and asks for history, and the
// delegation queue observer polls the sub-agent queue and holds change
// waits. Readiness and recovery probes attach and wait too, but they drain
// nothing. Liveness therefore cannot be a per-connection property. This
// module keeps the two facts that matter - which connection last drained
// the sub-agent queue, and which one last drained history - in one mutex,
// together with the durable return notice. Every refusal, withdrawal, and
// wake reads that one state machine, so two callers can never disagree about
// the daemon.

package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// DaemonReturnNoticeFile is core.DaemonReturnNoticeFile.
const DaemonReturnNoticeFile = core.DaemonReturnNoticeFile

// DaemonUnavailableGrace is how long a daemon-only call keeps waiting before
// the worker tells the model the daemon is not collecting requests.
//
// Routine restarts on the live host spend 7.6 s to 29.1 s opening SQLite
// plus 2 s to 3.5 s in recovery before the relay actors and their SSH
// connections return (roughly 10-35 s), and the daemon's queue observer
// backs its reconnect retries off up to RECONNECT_BACKOFF_CEILING (30 s). A
// 45-second grace keeps those upgrades and their first reconnect
// transparent, while a half-open SSH proxy - which stays connected for hours
// because ServerAliveInterval only probes from the client - is detected
// within one grace period, since a healthy observer completes a change wait
// at least every 10 s.
const DaemonUnavailableGrace = 45 * time.Second

// DaemonReturnNotice is the coalesced record of what the daemon was not
// collecting, written under the presence mutex so arming and flushing cannot
// interleave across files. The tool sets are BTreeSets: sorted, without
// repeats.
type DaemonReturnNotice struct {
	IncidentID string `json:"incident_id"`
	ArmedAtMs  int64  `json:"armed_at_ms"`
	// BlockedTools are daemon-only calls refused before they were queued or
	// executed. They can be retried safely once the daemon collects
	// requests again.
	BlockedTools []string `json:"blocked_tools" serde:"default"`
	// UnknownOutcomeTools are calls the daemon claimed before it stopped
	// collecting. They stayed queued, so their outcome is unknown and a
	// mutating call must not be blindly retried.
	UnknownOutcomeTools []string `json:"unknown_outcome_tools" serde:"default"`
	NeedsSubagentQueue  bool     `json:"needs_subagent_queue" serde:"default"`
	NeedsHistoryQueue   bool     `json:"needs_history_queue" serde:"default"`
}

// MarshalJSON writes an empty tool set as [], as serde writes a BTreeSet.
func (n DaemonReturnNotice) MarshalJSON() ([]byte, error) {
	type plain DaemonReturnNotice
	if n.BlockedTools == nil {
		n.BlockedTools = []string{}
	}
	if n.UnknownOutcomeTools == nil {
		n.UnknownOutcomeTools = []string{}
	}
	return workerRuntimeMarshalJSON(plain(n))
}

// UnmarshalJSON decodes as serde does; a repeated tool collapses, as a
// BTreeSet does.
func (n *DaemonReturnNotice) UnmarshalJSON(data []byte) error {
	type plain DaemonReturnNotice
	var decoded plain
	if err := core.SerdeDecodeStruct(data, &decoded, false); err != nil {
		return err
	}
	decoded.BlockedTools = sortedUniqueTools(decoded.BlockedTools)
	decoded.UnknownOutcomeTools = sortedUniqueTools(decoded.UnknownOutcomeTools)
	*n = DaemonReturnNotice(decoded)
	return nil
}

// sortedUniqueTools is a list of tools as a BTreeSet holds it.
func sortedUniqueTools(tools []string) []string {
	if tools == nil {
		return nil
	}
	sorted := slices.Clone(tools)
	slices.Sort(sorted)
	return slices.Compact(sorted)
}

// insertTool adds tool to the set, keeping it sorted.
func insertTool(tools []string, tool string) []string {
	index, found := slices.BinarySearch(tools, tool)
	if found {
		return tools
	}
	return slices.Insert(tools, index, tool)
}

// linkState is one queue's link: active while the connection that drained
// it last is still open, or disconnected since an instant.
type linkState struct {
	// active: the connection that drained the queue last is still open.
	active       bool
	connectionID uint64
	// lastContact is the last instant an active link showed life, or the
	// instant a disconnected link was lost.
	lastContact time.Time
}

func linkDisconnected(since time.Time) linkState {
	return linkState{lastContact: since}
}

func linkActive(connectionID uint64, at time.Time) linkState {
	return linkState{active: true, connectionID: connectionID, lastContact: at}
}

func (l linkState) unavailableAt(now time.Time, grace time.Duration) bool {
	return now.Sub(l.lastContact) >= grace
}

// live: a link is live only while its owning connection is still open and
// it has not gone silent for a whole grace period.
func (l linkState) live(now time.Time, grace time.Duration) bool {
	return l.active && !l.unavailableAt(now, grace)
}

func (l linkState) nextUnavailableAt(grace time.Duration) time.Time {
	return l.lastContact.Add(grace)
}

// silentSeconds is how long the link has been silent, in whole seconds.
func (l linkState) silentSeconds(now time.Time) uint64 {
	return uint64(now.Sub(l.lastContact) / time.Second)
}

type presenceInner struct {
	queueLink        linkState
	historyLink      linkState
	armedNotice      *DaemonReturnNotice
	nextConnectionID uint64
}

// DaemonPresence is the shared daemon-presence state. Copies of the pointer
// share it, as Rust's Arc does.
type DaemonPresence struct {
	root  string
	grace time.Duration
	// clock is the system clock, or a test's paused clock.
	clock coordinatorClock
	mu    sync.Mutex
	inner presenceInner
	// changed is bumped on every state change so a waiter recomputes its
	// deadline.
	changed *async.WatchCell[uint64]
}

// ConnectionPresence is an open relay connection's registration in the
// presence state.
//
// Close (Rust's Drop) is the one place a link can become disconnected, so a
// connection that exits can never leave a stale active link behind.
type ConnectionPresence struct {
	presence     *DaemonPresence
	connectionID uint64
	closed       sync.Once
}

func (c *ConnectionPresence) ConnectionID() uint64 {
	return c.connectionID
}

// Close is Rust's Drop.
func (c *ConnectionPresence) Close() {
	c.closed.Do(func() { c.presence.connectionClosed(c.connectionID) })
}

// openDaemonPresence opens the presence for root, loading any notice left
// by an earlier process. A worker can be restarted (or replaced) during an
// outage, and the refused calls that armed the notice are still owed a wake.
func openDaemonPresence(root string) *DaemonPresence {
	return openDaemonPresenceWithGrace(root, DaemonUnavailableGrace)
}

func openDaemonPresenceWithGrace(root string, grace time.Duration) *DaemonPresence {
	return openDaemonPresenceOn(root, grace, systemCoordinatorClock{})
}

// openDaemonPresenceOn is openDaemonPresenceWithGrace on clock; tests pass
// the paused clock Rust's tests get from tokio.
func openDaemonPresenceOn(root string, grace time.Duration, clock coordinatorClock) *DaemonPresence {
	path := filepath.Join(root, DaemonReturnNoticeFile)
	var armedNotice *DaemonReturnNotice
	switch body, err := os.ReadFile(path); {
	case err == nil:
		var notice DaemonReturnNotice
		if err := json.Unmarshal(body, &notice); err != nil {
			slog.Warn("ignoring an unreadable daemon-return notice; a new outage will replace it",
				"path", path, "error", err.Error())
		} else {
			armedNotice = &notice
		}
	case errors.Is(err, fs.ErrNotExist):
	default:
		slog.Warn("could not read daemon-return notice", "path", path, "error", err.Error())
	}
	started := clock.now()
	return &DaemonPresence{
		root:  root,
		grace: grace,
		clock: clock,
		inner: presenceInner{
			queueLink:        linkDisconnected(started),
			historyLink:      linkDisconnected(started),
			armedNotice:      armedNotice,
			nextConnectionID: 1,
		},
		changed: async.NewWatchCell[uint64](0),
	}
}

// connect registers an open connection. The caller keeps the returned
// registration for the connection's lifetime and closes it on exit.
func (p *DaemonPresence) connect() *ConnectionPresence {
	p.mu.Lock()
	id := p.inner.nextConnectionID
	p.inner.nextConnectionID = id + 1
	p.mu.Unlock()
	return &ConnectionPresence{presence: p, connectionID: id}
}

func (p *DaemonPresence) notify() {
	p.changed.SendModify(func(revision *uint64) { *revision++ })
}

func (p *DaemonPresence) noticePath() string {
	return filepath.Join(p.root, DaemonReturnNoticeFile)
}

// requestSeen refreshes history presence for every request on a connection,
// but only when that same connection established it. Multi-page Attach
// replay after an outage keeps mj-memory from being refused; a readiness
// probe's Attach refreshes nothing.
func (p *DaemonPresence) requestSeen(connectionID uint64) {
	p.mu.Lock()
	touched := false
	if link := &p.inner.historyLink; link.active && link.connectionID == connectionID {
		link.lastContact = p.clock.now()
		touched = true
	}
	p.mu.Unlock()
	if touched {
		p.notify()
	}
}

// queueWaitSeen refreshes queue presence when a change wait on the owning
// connection starts or finishes. A readiness probe's wait is ignored.
func (p *DaemonPresence) queueWaitSeen(connectionID uint64) {
	p.mu.Lock()
	touched := false
	if link := &p.inner.queueLink; link.active && link.connectionID == connectionID {
		link.lastContact = p.clock.now()
		touched = true
	}
	p.mu.Unlock()
	if touched {
		p.notify()
	}
}

// queuePollStarted marks a connection as the queue owner as soon as it
// starts polling, before feed.Poll takes the queue lock.
//
// A poll that is already reading the queue proves the daemon is collecting
// again, so a withdrawal decision serialized behind the queue lock must
// observe this connection instead of declaring the link lost. The notice is
// not flushed here: only a successful drain does that.
func (p *DaemonPresence) queuePollStarted(connectionID uint64) {
	p.mu.Lock()
	p.inner.queueLink = linkActive(connectionID, p.clock.now())
	p.mu.Unlock()
	p.notify()
}

// queueDrained records a successful queue drain. This - never Attach or
// WaitForChange - is what makes a connection the queue owner.
func (p *DaemonPresence) queueDrained(connectionID uint64) *DaemonReturnNotice {
	p.mu.Lock()
	p.inner.queueLink = linkActive(connectionID, p.clock.now())
	flushed := p.takeReadyNotice()
	p.mu.Unlock()
	p.notify()
	return flushed
}

// historyDrained records a successful history-queue drain. As with the
// queue, only a drain establishes presence.
func (p *DaemonPresence) historyDrained(connectionID uint64) *DaemonReturnNotice {
	p.mu.Lock()
	p.inner.historyLink = linkActive(connectionID, p.clock.now())
	flushed := p.takeReadyNotice()
	p.mu.Unlock()
	p.notify()
	return flushed
}

func (p *DaemonPresence) connectionClosed(connectionID uint64) {
	now := p.clock.now()
	changed := false
	p.mu.Lock()
	if link := p.inner.queueLink; link.active && link.connectionID == connectionID {
		p.inner.queueLink = linkDisconnected(p.sinceClose(now, link.lastContact))
		changed = true
	}
	if link := p.inner.historyLink; link.active && link.connectionID == connectionID {
		p.inner.historyLink = linkDisconnected(p.sinceClose(now, link.lastContact))
		changed = true
	}
	p.mu.Unlock()
	if changed {
		p.notify()
	}
}

// sinceClose is the instant a closing link was last heard from. A
// connection that was already silent for the whole grace keeps that silence
// (it is unavailable at once); a fresh one starts its grace at the close.
func (p *DaemonPresence) sinceClose(now, lastContact time.Time) time.Time {
	if now.Sub(lastContact) >= p.grace {
		return lastContact
	}
	return now
}

func (p *DaemonPresence) isQueueUnavailableNow() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.inner.queueLink.unavailableAt(p.clock.now(), p.grace)
}

func (p *DaemonPresence) isHistoryUnavailableNow() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.inner.historyLink.unavailableAt(p.clock.now(), p.grace)
}

// queueUnavailableSeconds is how long the queue link has been silent, for
// the refusal payload.
func (p *DaemonPresence) queueUnavailableSeconds() uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.inner.queueLink.silentSeconds(p.clock.now())
}

func (p *DaemonPresence) historyUnavailableSeconds() uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.inner.historyLink.silentSeconds(p.clock.now())
}

// noticeToolKind is which retry guidance a tool needs in the daemon-return
// wake.
type noticeToolKind int

const (
	// noticeToolBlocked: refused before the daemon could execute it; safe
	// to retry.
	noticeToolBlocked noticeToolKind = iota
	// noticeToolUnknownOutcome: claimed before the daemon stopped; its
	// outcome is unknown.
	noticeToolUnknownOutcome
)

// queueOrHistory names one of the two links.
type queueOrHistory int

const (
	presenceQueue queueOrHistory = iota
	presenceHistory
)

func (l queueOrHistory) state(inner *presenceInner) linkState {
	if l == presenceQueue {
		return inner.queueLink
	}
	return inner.historyLink
}

// waitUntilQueueUnavailable returns once the queue link has been
// unavailable for the whole grace period. It recomputes whenever any
// connection changes the state, so a reconnect during the wait postpones it
// instead of refusing later. It fails only when ctx ends.
func (p *DaemonPresence) waitUntilQueueUnavailable(ctx context.Context) error {
	return p.waitUntil(ctx, presenceQueue)
}

func (p *DaemonPresence) waitUntilHistoryUnavailable(ctx context.Context) error {
	return p.waitUntil(ctx, presenceHistory)
}

func (p *DaemonPresence) waitUntil(ctx context.Context, link queueOrHistory) error {
	for {
		// Take the wake-up before looking, so a change between the look and
		// the wait is not missed.
		changed := p.changed.Changed()
		p.mu.Lock()
		state := link.state(&p.inner)
		if state.unavailableAt(p.clock.now(), p.grace) {
			p.mu.Unlock()
			return nil
		}
		deadline := state.nextUnavailableAt(p.grace)
		p.mu.Unlock()
		fired, stop := p.clock.at(deadline)
		select {
		case <-fired:
		case <-changed:
		case <-ctx.Done():
			stop()
			return ctx.Err()
		}
		stop()
	}
}

// whenUnavailable runs the wait for link on its own goroutine, for a caller
// that selects on it with other events (Rust's select! over both futures).
// The returned channel is closed once the link is unavailable; stop ends the
// wait and joins its goroutine.
func (p *DaemonPresence) whenUnavailable(ctx context.Context, link queueOrHistory) (<-chan struct{}, func()) {
	ctx, cancel := context.WithCancel(ctx)
	unavailable := make(chan struct{})
	var waiting sync.WaitGroup
	waiting.Go(func() {
		if p.waitUntil(ctx, link) == nil {
			close(unavailable)
		}
	})
	return unavailable, func() {
		cancel()
		waiting.Wait()
	}
}

// checkOrArmQueueUnavailable confirms the queue is unavailable and arms the
// return notice in the same lock acquisition. It returns the silence in
// seconds for the refusal.
func (p *DaemonPresence) checkOrArmQueueUnavailable(toolName string) (uint64, bool) {
	return p.checkOrArm(toolName, presenceQueue)
}

func (p *DaemonPresence) checkOrArmHistoryUnavailable(toolName string) (uint64, bool) {
	return p.checkOrArm(toolName, presenceHistory)
}

func (p *DaemonPresence) checkOrArm(toolName string, link queueOrHistory) (uint64, bool) {
	p.mu.Lock()
	now := p.clock.now()
	state := link.state(&p.inner)
	if !state.unavailableAt(now, p.grace) {
		p.mu.Unlock()
		return 0, false
	}
	seconds := state.silentSeconds(now)
	p.armLocked(toolName, link)
	p.mu.Unlock()
	p.notify()
	return seconds, true
}

// armBlockedTool records one refused tool in the active incident, or starts
// a new incident. The notice is durable before the caller answers the
// model, so an unplanned worker restart during the outage still wakes it
// later.
func (p *DaemonPresence) armBlockedTool(toolName string, needsSubagentQueue, needsHistoryQueue bool) {
	p.mu.Lock()
	p.armLockedWithNeeds(toolName, noticeToolBlocked, needsSubagentQueue, needsHistoryQueue)
	p.mu.Unlock()
	p.notify()
}

// armUnknownOutcomeTool records a call the daemon claimed before it stopped
// collecting. Its outcome is unknown, so the return wake must tell the agent
// to inspect state before retrying a mutation.
func (p *DaemonPresence) armUnknownOutcomeTool(toolName string) {
	p.mu.Lock()
	p.armLockedWithNeeds(toolName, noticeToolUnknownOutcome, true, false)
	p.mu.Unlock()
	p.notify()
}

// armLocked arms the notice for link. The caller holds mu.
func (p *DaemonPresence) armLocked(toolName string, link queueOrHistory) {
	p.armLockedWithNeeds(toolName, noticeToolBlocked, link == presenceQueue, link == presenceHistory)
}

// armLockedWithNeeds arms the notice. The caller holds mu.
func (p *DaemonPresence) armLockedWithNeeds(toolName string, kind noticeToolKind, needsSubagentQueue, needsHistoryQueue bool) {
	if p.inner.armedNotice == nil {
		p.inner.armedNotice = &DaemonReturnNotice{
			IncidentID: incidentID(),
			ArmedAtMs:  core.EpochMillis(),
		}
	}
	notice := p.inner.armedNotice
	switch kind {
	case noticeToolBlocked:
		notice.BlockedTools = insertTool(notice.BlockedTools, toolName)
	case noticeToolUnknownOutcome:
		notice.UnknownOutcomeTools = insertTool(notice.UnknownOutcomeTools, toolName)
	}
	notice.NeedsSubagentQueue = notice.NeedsSubagentQueue || needsSubagentQueue
	notice.NeedsHistoryQueue = notice.NeedsHistoryQueue || needsHistoryQueue
	if err := p.persistNotice(notice); err != nil {
		slog.Warn("could not write the daemon-return notice", "error", err.Error())
	}
}

func (p *DaemonPresence) persistNotice(notice *DaemonReturnNotice) error {
	path := p.noticePath()
	body, err := core.SerdeJSONPretty(notice)
	if err != nil {
		return err
	}
	if err := core.AtomicWrite(path, body); err != nil {
		return fmt.Errorf("write daemon-return notice %s: %w", path, err)
	}
	return nil
}

// takeReadyNotice takes the armed incident once every queue it depends on
// is live again. Taking it here means one connection owns the wake; the
// caller releases this lock before journaling it. The caller holds mu.
func (p *DaemonPresence) takeReadyNotice() *DaemonReturnNotice {
	notice := p.inner.armedNotice
	if notice == nil {
		return nil
	}
	now := p.clock.now()
	ready := (!notice.NeedsSubagentQueue || p.inner.queueLink.live(now, p.grace)) &&
		(!notice.NeedsHistoryQueue || p.inner.historyLink.live(now, p.grace))
	if !ready {
		return nil
	}
	p.inner.armedNotice = nil
	return notice
}

// noticeFlushed removes the notice file after the wake was delivered, unless
// a new incident was armed while it journaled. The newer incident's file
// must stay for its own flush.
func (p *DaemonPresence) noticeFlushed() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.inner.armedNotice != nil {
		return
	}
	if err := os.Remove(p.noticePath()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		slog.Warn("could not remove the daemon-return notice", "error", err.Error())
	}
}

// restoreNotice puts back an incident whose wake could not be journaled. A
// newer incident that was armed meanwhile keeps its own place.
func (p *DaemonPresence) restoreNotice(notice *DaemonReturnNotice) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.inner.armedNotice != nil {
		return
	}
	if err := p.persistNotice(notice); err != nil {
		slog.Warn("could not rewrite the daemon-return notice", "error", err.Error())
	}
	p.inner.armedNotice = notice
}

// incidentID is a new incident's identity. A notice must still be armable
// when the OS entropy source fails; the incident only needs to be unique
// among this worker's own wakes.
func incidentID() string {
	id, err := core.NewSessionID()
	if err != nil {
		return fmt.Sprintf("incident-%d-%d", os.Getpid(), core.EpochMillis())
	}
	return id
}
