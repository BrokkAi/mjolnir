// Port of the tests of mj-worker/src/worker_runtime/daemon_presence.rs.

//go:build unix || windows

package worker

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"
)

// pausedClock is tokio's paused clock for the daemon-presence tests: time
// moves only when the test advances it. As in tokio, a timer the advance
// reaches wakes its task, but the test body runs on until it next awaits;
// the Go test marks those awaits with settle, which hands the woken timers
// their firing.
type pausedClock struct {
	mu      sync.Mutex
	current time.Time
	waiters []*pausedClockWaiter
	due     []*pausedClockWaiter
}

type pausedClockWaiter struct {
	deadline time.Time
	fired    chan time.Time
}

func newPausedClock() *pausedClock {
	return &pausedClock{current: time.Unix(1_000_000, 0)}
}

func (c *pausedClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.current
}

func (c *pausedClock) at(deadline time.Time) (<-chan time.Time, func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	fired := make(chan time.Time, 1)
	if !deadline.After(c.current) {
		fired <- c.current
		return fired, func() {}
	}
	waiter := &pausedClockWaiter{deadline: deadline, fired: fired}
	c.waiters = append(c.waiters, waiter)
	return fired, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.waiters = slices.DeleteFunc(c.waiters, func(registered *pausedClockWaiter) bool { return registered == waiter })
		c.due = slices.DeleteFunc(c.due, func(registered *pausedClockWaiter) bool { return registered == waiter })
	}
}

// advance moves the clock; the timers it reaches fire at the next settle.
func (c *pausedClock) advance(duration time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.current = c.current.Add(duration)
	remaining := c.waiters[:0]
	for _, waiter := range c.waiters {
		if waiter.deadline.After(c.current) {
			remaining = append(remaining, waiter)
			continue
		}
		c.due = append(c.due, waiter)
	}
	c.waiters = remaining
}

// settle is the test's await: the timers an advance reached fire.
func (c *pausedClock) settle() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, waiter := range c.due {
		waiter.fired <- c.current
	}
	c.due = nil
}

func testPresence(root string, grace time.Duration, clock *pausedClock) *DaemonPresence {
	return openDaemonPresenceOn(root, grace, clock)
}

func readDaemonReturnNotice(t *testing.T, path string) DaemonReturnNotice {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var notice DaemonReturnNotice
	if err := json.Unmarshal(body, &notice); err != nil {
		t.Fatal(err)
	}
	return notice
}

func noticeExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func TestDaemonPresenceKeepsAThirtySecondRestartTransparent(t *testing.T) {
	root := t.TempDir()
	clock := newPausedClock()
	presence := testPresence(root, DaemonUnavailableGrace, clock)
	connection := presence.connect()
	if presence.queueDrained(connection.ConnectionID()) != nil {
		t.Fatal("nothing was armed")
	}
	if presence.isQueueUnavailableNow() {
		t.Fatal("a drained queue is available")
	}
	connection.Close()

	// Opening SQLite plus recovery plus SSH connect takes 10-35 s.
	clock.advance(30 * time.Second)
	if presence.isQueueUnavailableNow() {
		t.Fatal("a 30-second restart must stay transparent")
	}
	if _, unavailable := presence.checkOrArmQueueUnavailable("spawn_worker"); unavailable {
		t.Fatal("nothing may be refused within the grace")
	}
	if noticeExists(filepath.Join(root, DaemonReturnNoticeFile)) {
		t.Fatal("no notice is armed within the grace")
	}

	reconnected := presence.connect()
	if presence.queueDrained(reconnected.ConnectionID()) != nil {
		t.Fatal("nothing was armed")
	}
	if presence.isQueueUnavailableNow() {
		t.Fatal("a reconnected queue is available")
	}
}

func TestDaemonPresenceReportsUnavailableAfterTheGraceAndArmsOneIncident(t *testing.T) {
	root := t.TempDir()
	clock := newPausedClock()
	presence := testPresence(root, DaemonUnavailableGrace, clock)
	connection := presence.connect()
	presence.queueDrained(connection.ConnectionID())
	connection.Close()

	clock.advance(DaemonUnavailableGrace)
	if !presence.isQueueUnavailableNow() {
		t.Fatal("the queue is unavailable after the grace")
	}
	if seconds, unavailable := presence.checkOrArmQueueUnavailable("spawn_worker"); !unavailable || seconds != 45 {
		t.Fatalf("%d %v", seconds, unavailable)
	}
	if seconds, unavailable := presence.checkOrArmQueueUnavailable("list_agents"); !unavailable || seconds != 45 {
		t.Fatalf("%d %v", seconds, unavailable)
	}
	file := filepath.Join(root, DaemonReturnNoticeFile)
	notice := readDaemonReturnNotice(t, file)
	if !slices.Equal(notice.BlockedTools, []string{"list_agents", "spawn_worker"}) {
		t.Fatalf("%v", notice.BlockedTools)
	}
	if !notice.NeedsSubagentQueue {
		t.Fatal("the queue is needed")
	}
	if notice.NeedsHistoryQueue {
		t.Fatal("history is not needed")
	}

	// A worker restarted during the outage still knows what it owes.
	reopened := testPresence(root, DaemonUnavailableGrace, clock)
	reconnected := reopened.connect()
	flushed := reopened.queueDrained(reconnected.ConnectionID())
	if flushed == nil || flushed.IncidentID != notice.IncidentID {
		t.Fatalf("%+v", flushed)
	}
	reopened.noticeFlushed()
	if noticeExists(file) {
		t.Fatal("the flushed notice is removed")
	}
	if reopened.queueDrained(reconnected.ConnectionID()) != nil {
		t.Fatal("the incident was already flushed")
	}
}

func TestDaemonPresenceDetectsAHalfOpenConnectionWithoutAnExit(t *testing.T) {
	root := t.TempDir()
	clock := newPausedClock()
	presence := testPresence(root, DaemonUnavailableGrace, clock)
	connection := presence.connect()
	presence.queueDrained(connection.ConnectionID())
	// An SSH proxy whose host lost power stays open with no traffic.
	clock.advance(44 * time.Second)
	if presence.isQueueUnavailableNow() {
		t.Fatal("44 seconds is within the grace")
	}
	waiter := make(chan error, 1)
	go func() { waiter <- presence.waitUntilQueueUnavailable(context.Background()) }()
	clock.settle()
	select {
	case err := <-waiter:
		t.Fatalf("the wait ended within the grace: %v", err)
	default:
	}
	clock.advance(time.Second)
	clock.settle()
	select {
	case err := <-waiter:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(ioTimeout):
		t.Fatal("the wait did not end at the grace")
	}
	if !presence.isQueueUnavailableNow() {
		t.Fatal("the half-open queue is unavailable")
	}
	connection.Close()
}

func TestDaemonPresenceIgnoresReadinessProbesAndKeepsHistoryAliveAcrossPages(t *testing.T) {
	root := t.TempDir()
	clock := newPausedClock()
	presence := testPresence(root, DaemonUnavailableGrace, clock)
	history := presence.connect()
	presence.historyDrained(history.ConnectionID())
	probe := presence.connect()
	presence.requestSeen(probe.ConnectionID())
	presence.queueWaitSeen(probe.ConnectionID())
	if presence.isQueueUnavailableNow() {
		t.Fatal("the queue is still within its first grace")
	}
	if presence.isHistoryUnavailableNow() {
		t.Fatal("history was drained")
	}

	// A multi-page Attach replay sends no HistoryRequests, but every request
	// on the history connection keeps mj-memory available.
	for range 4 {
		clock.advance(30 * time.Second)
		presence.requestSeen(history.ConnectionID())
		if presence.isHistoryUnavailableNow() {
			t.Fatal("a request on the history connection keeps it available")
		}
	}
	if _, unavailable := presence.checkOrArmHistoryUnavailable("search_history"); unavailable {
		t.Fatal("history is available")
	}
	clock.advance(DaemonUnavailableGrace)
	if !presence.isHistoryUnavailableNow() {
		t.Fatal("history is unavailable after a silent grace")
	}
	if seconds, unavailable := presence.checkOrArmHistoryUnavailable("search_history"); !unavailable || seconds != 45 {
		t.Fatalf("%d %v", seconds, unavailable)
	}
}

func TestDaemonPresenceFlushesOneCoalescedNoticeAfterEveryRequiredQueueResumes(t *testing.T) {
	root := t.TempDir()
	clock := newPausedClock()
	presence := testPresence(root, DaemonUnavailableGrace, clock)
	connection := presence.connect()
	connection.Close()
	clock.advance(DaemonUnavailableGrace)
	presence.armBlockedTool("spawn_worker", true, false)
	presence.armBlockedTool("search_history", false, true)
	file := filepath.Join(root, DaemonReturnNoticeFile)
	if !noticeExists(file) {
		t.Fatal("the notice is armed")
	}

	queue := presence.connect()
	if presence.queueDrained(queue.ConnectionID()) != nil {
		t.Fatal("history is still not collecting")
	}
	if !noticeExists(file) {
		t.Fatal("history is still not collecting")
	}
	history := presence.connect()
	flushed := presence.historyDrained(history.ConnectionID())
	if flushed == nil {
		t.Fatal("both required queues are live")
	}
	if !slices.Equal(flushed.BlockedTools, []string{"search_history", "spawn_worker"}) {
		t.Fatalf("%v", flushed.BlockedTools)
	}
	presence.noticeFlushed()
	if noticeExists(file) {
		t.Fatal("the flushed notice is removed")
	}
}

func TestDaemonPresenceKeepsANoticeArmedDuringAConcurrentFlush(t *testing.T) {
	root := t.TempDir()
	clock := newPausedClock()
	presence := testPresence(root, DaemonUnavailableGrace, clock)
	connection := presence.connect()
	connection.Close()
	clock.advance(DaemonUnavailableGrace)
	presence.armBlockedTool("spawn_worker", true, false)
	queue := presence.connect()
	flushed := presence.queueDrained(queue.ConnectionID())
	if flushed == nil {
		t.Fatal("queue resumed")
	}

	// A fresh outage starts a new incident while the first wake journals.
	clock.advance(DaemonUnavailableGrace)
	presence.armBlockedTool("list_agents", true, false)
	presence.noticeFlushed()
	file := filepath.Join(root, DaemonReturnNoticeFile)
	if !noticeExists(file) {
		t.Fatal("the newer incident keeps its notice")
	}
	notice := readDaemonReturnNotice(t, file)
	if notice.IncidentID == flushed.IncidentID {
		t.Fatal("the newer incident is its own")
	}
	if !slices.Equal(notice.BlockedTools, []string{"list_agents"}) {
		t.Fatalf("%v", notice.BlockedTools)
	}
}

func TestDaemonPresenceRestoresANoticeWhoseWakeFailed(t *testing.T) {
	root := t.TempDir()
	clock := newPausedClock()
	presence := testPresence(root, DaemonUnavailableGrace, clock)
	connection := presence.connect()
	connection.Close()
	clock.advance(DaemonUnavailableGrace)
	presence.armBlockedTool("spawn_worker", true, false)
	queue := presence.connect()
	flushed := presence.queueDrained(queue.ConnectionID())
	if flushed == nil {
		t.Fatal("queue resumed")
	}
	restored := *flushed
	presence.restoreNotice(&restored)
	file := filepath.Join(root, DaemonReturnNoticeFile)
	notice := readDaemonReturnNotice(t, file)
	if notice.IncidentID != flushed.IncidentID {
		t.Fatalf("%s != %s", notice.IncidentID, flushed.IncidentID)
	}

	// A later drain takes the restored incident again.
	next := presence.queueDrained(queue.ConnectionID())
	if next == nil {
		t.Fatal("a later drain flushes the restored incident")
	}
	if next.IncidentID != flushed.IncidentID {
		t.Fatalf("%s != %s", next.IncidentID, flushed.IncidentID)
	}
}

func TestDaemonPresenceSeparatesBlockedFromUnknownOutcomeTools(t *testing.T) {
	root := t.TempDir()
	presence := testPresence(root, DaemonUnavailableGrace, newPausedClock())
	presence.armBlockedTool("spawn_worker", true, false)
	presence.armUnknownOutcomeTool("send_message")
	notice := readDaemonReturnNotice(t, filepath.Join(root, DaemonReturnNoticeFile))
	if !slices.Equal(notice.BlockedTools, []string{"spawn_worker"}) {
		t.Fatalf("an unclaimed refusal is retryable: %v", notice.BlockedTools)
	}
	if !slices.Equal(notice.UnknownOutcomeTools, []string{"send_message"}) {
		t.Fatalf("a claimed call is not safe to blind-retry: %v", notice.UnknownOutcomeTools)
	}
	if !notice.NeedsSubagentQueue {
		t.Fatal("the queue is needed")
	}
	if notice.NeedsHistoryQueue {
		t.Fatal("history is not needed")
	}
}

// A half-open connection that closes only after its silence already
// outlived the grace must stay unavailable at once; a fresh connection still
// starts a full grace period when it closes.
func TestDaemonPresenceKeepsAStaleConnectionsSilenceWhenItCloses(t *testing.T) {
	root := t.TempDir()
	clock := newPausedClock()
	presence := testPresence(root, DaemonUnavailableGrace, clock)
	stale := presence.connect()
	presence.queueDrained(stale.ConnectionID())
	presence.historyDrained(stale.ConnectionID())
	clock.advance(DaemonUnavailableGrace)
	if !presence.isQueueUnavailableNow() || !presence.isHistoryUnavailableNow() {
		t.Fatal("both links are silent for the grace")
	}

	// EOF finally arrives after the whole grace: it must not restart the
	// clock, or a dead SSH proxy would hide for another 45 s.
	stale.Close()
	if !presence.isQueueUnavailableNow() || !presence.isHistoryUnavailableNow() {
		t.Fatal("a stale close keeps its silence")
	}
	if _, unavailable := presence.checkOrArmQueueUnavailable("spawn_worker"); !unavailable {
		t.Fatal("the stale queue refuses at once")
	}

	fresh := presence.connect()
	presence.queueDrained(fresh.ConnectionID())
	fresh.Close()
	clock.advance(DaemonUnavailableGrace - time.Second)
	if presence.isQueueUnavailableNow() {
		t.Fatal("a fresh close keeps the full grace")
	}
	clock.advance(time.Second)
	if !presence.isQueueUnavailableNow() {
		t.Fatal("the fresh close's grace ends")
	}
}
