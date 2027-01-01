// Port of the inline test module `tests` of mj-daemon/src/daemon/feed.rs,
// with the test-only items `RuntimeHistory::publish`, `RuntimeHistory::frame`
// and `RuntimeState::runtime_changes` that module uses (feedPublish,
// feedFrame and feedRuntimeChanges).

package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"weak"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// feedTestModule is `module_path!()` of the Rust test module.
const feedTestModule = "mj_daemon::daemon::feed::tests"

func TestConcurrentSurfaceNoticesKeepIDOrder(t *testing.T) {
	state := testRuntimeState(t)
	var wg sync.WaitGroup
	for range 128 {
		wg.Go(func() { state.pushNotice("", "refresh failed") })
	}
	wg.Wait()
	notices := state.notices.Lock()
	defer state.notices.Unlock()
	if len(*notices) != pushSurfaceNoticeRetainedNotices {
		t.Fatalf("retained %d notices", len(*notices))
	}
	for i := 1; i < len(*notices); i++ {
		if (*notices)[i-1].notice.ID >= (*notices)[i].notice.ID {
			t.Fatalf("notice IDs out of order: %d, %d", (*notices)[i-1].notice.ID, (*notices)[i].notice.ID)
		}
	}
}

// feedPublish is `RuntimeHistory::publish`.
func feedPublish(history *runtimeHistory, next wiretypes.RuntimeProjection) error {
	return history.retain(next, browserInputs{})
}

// feedMustPublish is `history.publish(next).unwrap()`.
func feedMustPublish(t *testing.T, history *runtimeHistory, next wiretypes.RuntimeProjection) {
	t.Helper()
	if err := feedPublish(history, next); err != nil {
		t.Fatalf("publish: %v", err)
	}
}

// feedFrame is `RuntimeHistory::frame`.
func feedFrame(history *runtimeHistory, requested *wiretypes.RuntimeCursor) wiretypes.RuntimeFrame {
	return history.frameForSubagentParents(requested, map[string]struct{}{})
}

// feedRuntimeChanges is `RuntimeState::runtime_changes`.
func feedRuntimeChanges(ctx context.Context, state *RuntimeState, cursor *wiretypes.RuntimeCursor, wait bool) (wiretypes.RuntimeFrame, error) {
	return state.runtimeChangesForSubagentParents(ctx, cursor, wait, map[string]struct{}{})
}

// feedMustChanges is `state.runtime_changes(cursor, wait).await.unwrap()`.
func feedMustChanges(t *testing.T, state *RuntimeState, cursor *wiretypes.RuntimeCursor, wait bool) wiretypes.RuntimeFrame {
	t.Helper()
	frame, err := feedRuntimeChanges(t.Context(), state, cursor, wait)
	if err != nil {
		t.Fatalf("runtime changes: %v", err)
	}
	return frame
}

// feedApply is `replica.apply(frame).unwrap()`.
func feedApply(t *testing.T, replica *wiretypes.RuntimeReplica, frame wiretypes.RuntimeFrame) {
	t.Helper()
	if _, err := replica.Apply(frame); err != nil {
		t.Fatalf("apply: %v", err)
	}
}

// feedCursor is `replica.cursor.clone()`.
func feedCursor(replica *wiretypes.RuntimeReplica) *wiretypes.RuntimeCursor {
	if replica.Cursor == nil {
		return nil
	}
	cursor := *replica.Cursor
	cursor.SubagentParents = maps.Clone(cursor.SubagentParents)
	return &cursor
}

// feedCloneFrame is `frame.clone()`: a snapshot's projection and its alert
// list are copied, because applying a frame filters the list in place.
func feedCloneFrame(frame wiretypes.RuntimeFrame) wiretypes.RuntimeFrame {
	if frame.Projection != nil {
		projection := *frame.Projection
		projection.Metadata.AlertEvents = slices.Clone(projection.Metadata.AlertEvents)
		frame.Projection = &projection
	}
	return frame
}

func feedRecord(id string, state core.SessionState) core.SessionRecord {
	return runtimeTestSession(id, "workspace", state)
}

// feedCapture is `capture`: one capture as `capture_runtime` makes it,
// followed by the default view.
func feedCapture(t *testing.T, history *runtimeHistory, full wiretypes.RuntimeProjection, native nativeOwners, operations []string) []string {
	t.Helper()
	full.Metadata.Lifecycles = nil
	for _, id := range operations {
		full.Metadata.Lifecycles = append(full.Metadata.Lifecycles, feedResumeLifecycle(id))
	}
	feedMustPublish(t, history, full)
	history.full = full
	history.nativeOwners = native
	frame := feedFrame(history, nil)
	if frame.Kind != wiretypes.RuntimeFrameSnapshot {
		t.Fatalf("expected a snapshot, got frame kind %d", frame.Kind)
	}
	return slices.Collect(frame.Projection.Records.Keys())
}

func feedResumeLifecycle(id string) wiretypes.RuntimeLifecycleView {
	return wiretypes.RuntimeLifecycleView{
		OperationID:           "resume-" + id,
		Cancellable:           true,
		SessionID:             id,
		Kind:                  wiretypes.RuntimeLifecycleKindResume,
		StartedAtEpochSeconds: 0,
		ActiveStages:          []wiretypes.DaemonPair[core.ProvisionStage, uint64]{},
	}
}

func feedPtr[T any](value T) *T { return &value }

// feedWithOwner is `state.owner()` for a write that returns nothing.
func feedWithOwner(state *RuntimeState, edit func(owner *runtimeStateOwner)) {
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		edit(owner)
		return struct{}{}
	})
}

// feedInstallConfig is `state.owner().install_config(config)`.
func feedInstallConfig(state *RuntimeState, config core.Config) {
	feedWithOwner(state, func(owner *runtimeStateOwner) { owner.installConfig(config) })
}

// feedEditSessions is `state.owner().edit_sessions(edit)`.
func feedEditSessions(state *RuntimeState, edit func(sessions *core.SnapshotMap[string, core.SessionRecord])) {
	feedWithOwner(state, func(owner *runtimeStateOwner) {
		owner.editSessions(func(sessions *core.SnapshotMap[string, core.SessionRecord]) any {
			edit(sessions)
			return nil
		})
	})
}

// feedBlocking is `mj_controller::web_push::blocking(work).await.unwrap()`.
func feedBlocking[T any](t *testing.T, work func() (T, error)) T {
	t.Helper()
	value, err := store.Blocking(t.Context(), work)
	if err != nil {
		t.Fatalf("storage task: %v", err)
	}
	return value
}

// feedAlertEventsSince is `alert_events_since(after)` on a blocking task.
func feedAlertEventsSince(t *testing.T, after *uint64) (uint64, []wiretypes.AlertEvent) {
	t.Helper()
	type read struct {
		high   uint64
		events []wiretypes.AlertEvent
	}
	result := feedBlocking(t, func() (read, error) {
		high, events, err := store.AlertEventsSince(after)
		return read{high, events}, err
	})
	return result.high, result.events
}

// feedExec serializes fixture writes with the notification observer.
func feedExec(t *testing.T, writer *store.DatabaseWriter, statements string) {
	t.Helper()
	feedBlocking(t, func() (struct{}, error) {
		return store.DatabaseWriterExecute(writer, "feed test fixture", func(connection *store.Connection) (struct{}, error) {
			_, err := connection.Exec(statements)
			return struct{}{}, err
		})
	})
}

// feedObserver is the `run_alerts` task the alert test spawns.
type feedObserver struct {
	handle *core.JoinHandle[error]
}

func feedSpawnObserver(state *RuntimeState, cancellation context.Context) *feedObserver {
	return &feedObserver{handle: core.Spawn(func() error {
		return runAlerts(context.Background(), state, cancellation)
	})}
}

func (o *feedObserver) finished() bool {
	select {
	case <-o.handle.Done():
		return true
	default:
		return false
	}
}

// result is the finished observer's `run_alerts` result and join error.
func (o *feedObserver) result() (error, error) {
	return o.handle.Join(context.Background())
}

// feedAwaitRevision is `revisions.changed().await.unwrap()` racing the
// observer, which must not stop: `stopped` is the panic text when it does.
func feedAwaitRevision(t *testing.T, revisions *async.WatchReceiver[uint64], observer *feedObserver, stopped string) {
	t.Helper()
	select {
	case <-revisions.ChangedReady():
		if err := revisions.Changed(t.Context()); err != nil {
			t.Fatalf("the revision feed ended: %v", err)
		}
	case <-observer.handle.Done():
		result, err := observer.result()
		t.Fatalf("%s: %v, %v", stopped, result, err)
	case <-time.After(2 * time.Minute):
		t.Fatal("no revision was published")
	}
}

// feedBumpFirstEntry is `cards.get_mut(id).entries[0].completed_ordinal += by`
// on a projection the test holds: the card map, the card and its entries are
// copied, so the retained publication it came from keeps its own.
func feedBumpFirstEntry(runtime *wiretypes.RuntimeProjection, id string, by uint64) {
	cards := *runtime.Metadata.NotificationCards
	card := cards.GetMut(id)
	entries := slices.Clone(card.Entries)
	entries[0].CompletedOrdinal += by
	card.Entries = entries
	runtime.Metadata.NotificationCards = &cards
}

// feedObservation is the notification observation's variant, for comparing
// with the unit variants Rust matches on.
func feedObservationIs[T notificationObservation](observation notificationObservation) bool {
	_, is := observation.(T)
	return is
}

// Hard-won: 751b46ebb: a partial text-read failure cached the observation and prevented retries.
// Hard-won: 78a59a943: one unreadable notification body stopped the observer and daemon.
// Hard-won: eb348fefb: deferred observations never resumed after a handoff lapsed without a revision.
// Hard-won: 6b12ea8ea: transcript-only revisions repeatedly submitted notification writes.
// Hard-won: eb00602a0: notification observations could queue writes after handoff drained.
func TestAlertEventsCrossTheProtocol109FeedAndResumeAfterRestart(t *testing.T) {
	const child = "MJ_TEST_ALERT_EVENTS_FEED"
	if _, isChild := os.LookupEnv(child); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(feedTestModule, t.Name())).
			Env(child, "1").
			Env("MJ_INSTANCE", "alert-events-109").
			IsolatedStore(t.TempDir()))
		return
	}
	skipWhenUnported(t, func() {
		if client.ProtocolVersion < client.AlertEventsProtocol {
			t.Fatalf("protocol %d is older than %d", client.ProtocolVersion, client.AlertEventsProtocol)
		}
		log := core.NewCapturedLog()
		previousLogger := slog.Default()
		slog.SetDefault(slog.New(log))
		t.Cleanup(func() { slog.SetDefault(previousLogger) })
		writer := store.InstallIsolatedTestWriter()
		state := testRuntimeState(t)
		config := runtimeTestConfig()
		config.Phone.Enabled = false
		feedInstallConfig(state, config)
		published, err := state.runtimePublication()
		if err != nil {
			t.Fatal(err)
		}
		if published.Metadata.Config.Get().Phone.Enabled {
			t.Fatal("the installed configuration did not reach the publication")
		}
		reconcile := func(publication wiretypes.RuntimeProjection) *store.NotificationReconcile {
			t.Helper()
			return feedBlocking(t, func() (*store.NotificationReconcile, error) {
				return store.ReconcileNotifications(&publication)
			})
		}
		publication := wiretypes.RuntimeProjection{}
		publication.Metadata.NotificationCards = &core.SnapshotMap[string, wiretypes.NotificationCard]{}
		reconcile(publication)
		var replica wiretypes.RuntimeReplica
		feedApply(t, &replica, feedMustChanges(t, state, nil, false))
		attached := feedCursor(&replica)
		publication = wiretypes.RuntimeProjection{}
		cards := core.SnapshotMap[string, wiretypes.NotificationCard]{}
		cards.Insert("parent", wiretypes.NotificationCard{
			SinceMs: 1,
			Badge:   core.NotificationKindNeedsInput,
			Entries: []core.NotificationStackEntry{},
			Holder:  feedPtr("child"),
			Form: &wiretypes.CardForm{
				Source:     wiretypes.CardFormSourceElicitation,
				RaisedAtMs: 1,
				RequestID:  "elicitation-1",
				Message:    "Choose a branch",
			},
		})
		publication.Metadata.NotificationCards = &cards
		reconcile(publication)
		// Alert publication may race the runtime snapshot: advancing the alert
		// frontier is valid even when the runtime sequence has not changed.
		// The existing server long-poll expires after 30 seconds. A committed
		// alert must return before that expiry, even without a runtime revision.
		waitCtx, cancelWait := context.WithTimeout(t.Context(), 30*time.Second)
		frame, err := feedRuntimeChanges(waitCtx, state, attached, true)
		cancelWait()
		if err != nil {
			t.Fatalf("a committed alert must not wait for long-poll expiry: %v", err)
		}
		wire, err := json.Marshal(frame)
		if err != nil {
			t.Fatal(err)
		}
		var decoded wiretypes.RuntimeFrame
		if err := json.Unmarshal(wire, &decoded); err != nil {
			t.Fatal(err)
		}
		feedApply(t, &replica, decoded)
		events := replica.Projection.Metadata.AlertEvents
		if len(events) != 1 {
			t.Fatalf("alert events = %v, want one", events)
		}
		if events[0].Destination != "child" || events[0].Text != "Choose a branch" {
			t.Fatalf("alert event = %+v", events[0])
		}
		high := replica.Projection.Metadata.AlertHighSequence
		// Publication excludes muted cards. An unmuted managed child can publish.
		hidden := wiretypes.RuntimeProjection{}
		hidden.Metadata.Config = core.NewSharedSnapshot(runtimeTestConfig())
		record := runtimeTestSession("hidden", "workspace", core.SessionStateRunning)
		record.NotificationsIgnored = true
		hidden.Records.Insert("hidden", record)
		worker := runtimeTestOperational("hidden")
		worker.RelayProtocolVersion = feedPtr(core.RelayNotificationStackProtocol)
		worker.NotificationStack = core.NotificationStack{
			Revision: 10,
			Entries: []core.NotificationStackEntry{{
				CompletedAtMs:    1,
				CompletedOrdinal: 10,
				Kind:             core.NotificationKindImportant,
				Message:          core.EntryMessageNone{},
			}},
		}
		view := operationalView("hidden", worker)
		view.Connected = true
		hidden.Sessions.Insert("hidden", view)
		hiddenRelation := runtimeTestSubagent("hidden", "parent")
		hidden.Subagents.Insert("hidden", core.SubagentMetadataFrom(&hiddenRelation))
		update(&wiretypes.RuntimeProjection{}, &hidden, nil)
		if hidden.Metadata.NotificationCards == nil || !hidden.Metadata.NotificationCards.IsEmpty() {
			t.Fatal("a muted card was published")
		}
		pushReconcile := func(runtime wiretypes.RuntimeProjection) {
			t.Helper()
			feedBlocking(t, func() (struct{}, error) {
				_, _, _, err := store.PushReconcile(&runtime)
				return struct{}{}, err
			})
		}
		pushReconcile(hidden)
		previous := hidden
		record.NotificationsIgnored = false
		hidden.Records.Insert("hidden", record)
		update(&previous, &hidden, nil)
		if hidden.Metadata.NotificationCards == nil || !hidden.Metadata.NotificationCards.ContainsKey("hidden") {
			t.Fatal("the same item is visible once the managed child is unmuted")
		}
		previous = hidden
		record.NotificationsIgnored = true
		hidden.Records.Insert("hidden", record)
		update(&previous, &hidden, nil)
		if hidden.Metadata.NotificationCards == nil || !hidden.Metadata.NotificationCards.IsEmpty() {
			t.Fatal("a muted card was published after muting again")
		}
		servedRecord := *hidden.Records.GetShared("hidden")
		servedRecord.NotificationsIgnored = false
		servedView := *hidden.Sessions.GetShared("hidden")
		pushReconcile(hidden)
		if sequence, _ := feedAlertEventsSince(t, nil); sequence != high {
			t.Fatalf("the alert frontier = %d, want %d", sequence, high)
		}
		feedApply(t, &replica, feedMustChanges(t, state, feedCursor(&replica), false))
		// The replacement daemon has no runtime history for the old cursor.
		replacement := testRuntimeState(t)
		resumed := feedMustChanges(t, replacement, feedCursor(&replica), false)
		feedApply(t, &replica, resumed)
		if replica.Projection.Metadata.AlertHighSequence != high {
			t.Fatalf("alert high sequence = %d, want %d", replica.Projection.Metadata.AlertHighSequence, high)
		}
		if len(replica.Projection.Metadata.AlertEvents) != 0 {
			t.Fatalf("alert events = %v, want none", replica.Projection.Metadata.AlertEvents)
		}
		// A client disconnected before the event catches up through a snapshot.
		resumed = feedMustChanges(t, replacement, attached, false)
		var disconnected wiretypes.RuntimeReplica
		feedApply(t, &disconnected, feedCloneFrame(resumed))
		if len(disconnected.Projection.Metadata.AlertEvents) != 1 {
			t.Fatalf("disconnected alert events = %v, want one", disconnected.Projection.Metadata.AlertEvents)
		}
		feedApply(t, &replica, feedCloneFrame(resumed))
		if len(replica.Projection.Metadata.AlertEvents) != 0 {
			t.Fatal("an acknowledged batch must not replay on replacement snapshots")
		}
		var fresh wiretypes.RuntimeReplica
		feedApply(t, &fresh, feedMustChanges(t, replacement, nil, false))
		if fresh.Projection.Metadata.AlertHighSequence != high {
			t.Fatalf("fresh alert high sequence = %d, want %d", fresh.Projection.Metadata.AlertHighSequence, high)
		}
		if len(fresh.Projection.Metadata.AlertEvents) != 0 {
			t.Fatalf("fresh alert events = %v, want none", fresh.Projection.Metadata.AlertEvents)
		}
		config = runtimeTestConfig()
		config.Phone.Enabled = false
		feedInstallConfig(state, config)
		storedRecord := servedRecord
		storedRecord.WorkspaceID = core.DefaultWorkspaceID
		feedBlocking(t, func() (struct{}, error) {
			if err := store.SaveSession(&storedRecord); err != nil {
				return struct{}{}, err
			}
			connection, err := store.OpenConnection(store.DatabasePath())
			if err != nil {
				return struct{}{}, err
			}
			defer connection.Close()
			_, err = connection.Exec(`INSERT OR IGNORE INTO materialized_sessions(session_id) VALUES('hidden');
                INSERT INTO materialized_transcript_items(session_id,stable_id,position,latest_content_event_ordinal,created_at_ms,last_changed_at_ms,body_json)
                VALUES('hidden','agent:corrupt',1,12,1,1,'not-json');`)
			return struct{}{}, err
		})
		servedWorker := *servedView.Operational.Get()
		stack := servedWorker.NotificationStack
		stack.Revision = 12
		stack.Entries = append(slices.Clone(stack.Entries), core.NotificationStackEntry{
			CompletedAtMs:    1,
			CompletedOrdinal: 12,
			Kind:             core.NotificationKindImportant,
			Message:          core.EntryMessageFound{Value: "agent:corrupt"},
		})
		servedWorker.NotificationStack = stack
		servedSnapshot := core.NewSharedSnapshot(servedWorker)
		servedView.Operational = &servedSnapshot
		feedEditSessions(state, func(sessions *core.SnapshotMap[string, core.SessionRecord]) {
			sessions.Insert("hidden", servedRecord)
		})
		feedWithOwner(state, func(owner *runtimeStateOwner) { owner.sessions.Insert("hidden", servedView) })
		revisions := state.Revisions()
		defer revisions.Close()
		revisions.BorrowAndUpdate()
		cancellation, cancel := context.WithCancel(t.Context())
		defer cancel()
		observer := feedSpawnObserver(state, cancellation)
		feedAwaitRevision(t, revisions, observer, "one unreadable item must not stop the notification observer")
		if _, events := feedAlertEventsSince(t, &high); len(events) != 1 {
			t.Fatalf("the standalone daemon service produces alerts with phone disabled: %v", events)
		}
		if observer.finished() {
			t.Fatal("the observer keeps running after the item read failure")
		}
		if !slices.ContainsFunc(log.At(slog.LevelWarn), func(line string) bool {
			return strings.Contains(line, "notification text") && strings.Contains(line, "session_id=") &&
				strings.Contains(line, "hidden") && strings.Contains(line, "identity=") &&
				strings.Contains(line, "agent:corrupt")
		}) {
			t.Fatalf("the warning names the failing item and session: %v", log.At(slog.LevelWarn))
		}
		undecided := feedBlocking(t, func() (bool, error) {
			connection, err := store.OpenConnection(store.DatabasePath())
			if err != nil {
				return false, err
			}
			defer connection.Close()
			var absent bool
			err = connection.QueryRow("SELECT NOT EXISTS(SELECT 1 FROM alert_events WHERE identity=?1)",
				`["message","hidden","agent:corrupt"]`).Scan(&absent)
			return absent, err
		})
		if !undecided {
			t.Fatal("a failed item remains eligible for a later observation")
		}
		// Mark revisions seen before the repair, so the observer's recovery
		// revision cannot be consumed before the ledger is checked.
		revisions.BorrowAndUpdate()
		beforeRepair, _ := feedAlertEventsSince(t, nil)
		feedBlocking(t, func() (struct{}, error) {
			return store.DatabaseWriterExecute(writer.Writer(), "repair feed test fixture", func(connection *store.Connection) (struct{}, error) {
				body, err := core.SerdeJSON(core.TranscriptBodyAgent{
					Chunks:    []json.RawMessage{json.RawMessage(`{"content":{"type":"text","text":"Recovered question?"}}`)},
					Streaming: false,
				})
				if err != nil {
					return struct{}{}, err
				}
				_, err = connection.Exec("UPDATE materialized_transcript_items SET body_json=?1 WHERE session_id='hidden' AND stable_id='agent:corrupt'", string(body))
				return struct{}{}, err
			})
		})
		// Hard-won: 4bf70672c: an observation with an unreadable item waited for an unrelated revision, so an idle daemon never retried it.
		// No revision is published here: the observer's own failure backoff must retry the repaired item.
		for {
			feedAwaitRevision(t, revisions, observer, "observer stopped before retrying repaired text")
			_, recovered := feedAlertEventsSince(t, &beforeRepair)
			if len(recovered) == 0 {
				continue
			}
			if len(recovered) != 1 {
				t.Fatalf("successful items must not alert again: %v", recovered)
			}
			if recovered[0].Text != "Recovered question?" {
				t.Fatalf("recovered text = %q", recovered[0].Text)
			}
			if recovered[0].Identity != `["message","hidden","agent:corrupt"]` {
				t.Fatalf("recovered identity = %q", recovered[0].Identity)
			}
			break
		}
		// A failed write retries on the backoff even when no revision follows.
		highBeforeFailure, _ := feedAlertEventsSince(t, nil)
		feedExec(t, writer.Writer(), "CREATE TRIGGER fail_retry_write BEFORE INSERT ON alert_events "+
			"BEGIN SELECT RAISE(ABORT, 'retry write failure'); END;")
		var retriedView wiretypes.RuntimeSessionView
		feedWithOwner(state, func(owner *runtimeStateOwner) { retriedView = *owner.sessions.GetShared("hidden") })
		retriedWorker := *retriedView.Operational.Get()
		retriedStack := retriedWorker.NotificationStack
		retriedStack.Revision = 13
		retriedStack.Entries = append(slices.Clone(retriedStack.Entries), core.NotificationStackEntry{
			CompletedAtMs:    2,
			CompletedOrdinal: 13,
			Kind:             core.NotificationKindImportant,
			Message:          core.EntryMessageNone{},
		})
		retriedWorker.NotificationStack = retriedStack
		retriedSnapshot := core.NewSharedSnapshot(retriedWorker)
		retriedView.Operational = &retriedSnapshot
		feedWithOwner(state, func(owner *runtimeStateOwner) { owner.sessions.Insert("hidden", retriedView) })
		revisions.BorrowAndUpdate()
		state.publishRevision()
		feedEventually(t, 10*time.Second, 20*time.Millisecond, "the failed write is logged", func() bool {
			return slices.ContainsFunc(log.At(slog.LevelWarn), func(line string) bool {
				return strings.Contains(line, "retry write failure")
			})
		})
		feedExec(t, writer.Writer(), "DROP TRIGGER fail_retry_write;")
		// No further revision: only the backoff can commit the alert.
		var committed []wiretypes.AlertEvent
		feedEventually(t, 10*time.Second, 50*time.Millisecond, "the backoff retry commits without a new revision", func() bool {
			_, committed = feedAlertEventsSince(t, &highBeforeFailure)
			return len(committed) != 0
		})
		if len(committed) != 1 {
			t.Fatalf("committed alerts = %v, want one", committed)
		}
		if observer.finished() {
			t.Fatal("the observer stopped")
		}
		cancel()
		if result, err := observer.result(); err != nil || result != nil {
			t.Fatalf("the observer ended with %v, %v", result, err)
		}
		var observerInputs notificationReconciler
		streaming, err := state.runtimePublication()
		if err != nil {
			t.Fatal(err)
		}
		observation, err := observerInputs.reconcile(t.Context(), streaming)
		if err != nil || !feedObservationIs[notificationObservationObserved](observation) {
			t.Fatalf("observation = %#v, %v; want Observed", observation, err)
		}
		feedBumpFirstEntry(&streaming, "hidden", 1)
		core.UpgradeGate().BeginDraining()
		deferredObservation, err := observerInputs.reconcile(t.Context(), streaming)
		if err != nil || !reflect.DeepEqual(deferredObservation, notificationObservation(notificationObservationDeferred{})) {
			t.Fatalf("observation = %#v, %v; want Deferred", deferredObservation, err)
		}
		cancellation, cancelResume := context.WithCancel(t.Context())
		defer cancelResume()
		revisions.BorrowAndUpdate()
		beforeResume := revisions.Borrow()
		resuming := core.Spawn(func() struct {
			resumed bool
			err     error
		} {
			resumed, err := waitForNotificationChange(t.Context(), deferredObservation, revisions, cancellation, time.Second)
			return struct {
				resumed bool
				err     error
			}{resumed, err}
		})
		select {
		case <-resuming.Done():
			t.Fatal("the deferred wait ended while the handoff was still draining")
		case <-time.After(100 * time.Millisecond):
		}
		core.UpgradeGate().ExpireDrainForTest()
		waited, err := resuming.Join(t.Context())
		if err != nil || waited.err != nil || !waited.resumed {
			t.Fatalf("the deferred wait = %+v, %v; want to resume", waited, err)
		}
		if got := revisions.Borrow(); got != beforeResume {
			t.Fatalf("gate lapse resumes reconciliation without a runtime revision: %d, was %d", got, beforeResume)
		}
		observation, err = observerInputs.reconcile(t.Context(), streaming)
		if err != nil || !reflect.DeepEqual(observation, notificationObservation(notificationObservationObserved{value: true})) {
			t.Fatalf("observation = %#v, %v; want Observed(true)", observation, err)
		}
		// A failed write is reported and retried by the next observation.
		failing := streaming
		feedBumpFirstEntry(&failing, "hidden", 3)
		feedExec(t, writer.Writer(), "CREATE TRIGGER fail_alert_write BEFORE INSERT ON alert_events "+
			"BEGIN SELECT RAISE(ABORT, 'injected write failure'); END;")
		observation, err = observerInputs.reconcile(t.Context(), failing)
		if err != nil || !feedObservationIs[notificationObservationFailed](observation) {
			t.Fatalf("observation = %#v, %v; want Failed", observation, err)
		}
		if !slices.ContainsFunc(log.At(slog.LevelWarn), func(line string) bool {
			return strings.Contains(line, "injected write failure")
		}) {
			t.Fatalf("the failed write is logged at WARN: %v", log.At(slog.LevelWarn))
		}
		feedExec(t, writer.Writer(), "DROP TRIGGER fail_alert_write;")
		observation, err = observerInputs.reconcile(t.Context(), failing)
		if err != nil || !reflect.DeepEqual(observation, notificationObservation(notificationObservationObserved{value: true})) {
			t.Fatalf("a failed observation is not recorded, so the retry commits it: %#v, %v", observation, err)
		}
		streaming = failing
		if err := writer.Shutdown(); err != nil {
			t.Fatal(err)
		}
		streaming.Revision++
		transcript := core.MaterializedSessionEmpty("hidden")
		transcript.AppliedEventOrdinal = 50
		streaming.Transcripts.Insert("hidden", wiretypes.SessionTailOf(&transcript, &core.ProjectionWindow{}, 1024))
		observation, err = observerInputs.reconcile(t.Context(), streaming)
		if err != nil || !feedObservationIs[notificationObservationUnchanged](observation) {
			t.Fatalf("streaming-only revisions must not submit work to the stopped writer: %#v, %v", observation, err)
		}
		beforeDrain, _ := feedAlertEventsSince(t, nil)
		deferred, err := state.runtimePublication()
		if err != nil {
			t.Fatal(err)
		}
		feedBumpFirstEntry(&deferred, "hidden", 2)
		core.UpgradeGate().BeginDraining()
		if refused := reconcile(deferred); refused != nil {
			t.Fatalf("draining refuses another disposable notification write: %+v", refused)
		}
		if afterDrain, _ := feedAlertEventsSince(t, nil); beforeDrain != afterDrain {
			t.Fatalf("the alert frontier moved from %d to %d while draining", beforeDrain, afterDrain)
		}
		if !core.UpgradeGate().TryClose() {
			t.Fatal("refused reconciliation leaves no admission hold")
		}
		finalCancellation, cancelFinal := context.WithCancel(t.Context())
		finalObserver := feedSpawnObserver(state, finalCancellation)
		cancelFinal()
		if result, err := finalObserver.result(); err != nil || result != nil {
			t.Fatalf("the final observer ended with %v, %v", result, err)
		}
	})
}

// feedEventually polls until check holds, or fails with message once timeout
// passes (`tokio::time::timeout(.., loop { .. sleep(interval) })`).
func feedEventually(t *testing.T, timeout time.Duration, interval time.Duration, message string, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !check() {
		if time.Now().After(deadline) {
			t.Fatal(message)
		}
		time.Sleep(interval)
	}
}

func TestRetainedCursorsReplayAndSlowOrReplacedClientsReset(t *testing.T) {
	skipWhenUnported(t, func() {
		var history runtimeHistory
		feedMustPublish(t, &history, wiretypes.RuntimeProjection{})
		var replica wiretypes.RuntimeReplica
		feedApply(t, &replica, feedFrame(&history, nil))
		original := *replica.Cursor
		next := replica.Projection
		names := maps.Clone(next.Metadata.WorkspaceNames)
		if names == nil {
			names = map[string]string{}
		}
		names["workspace"] = "Renamed"
		next.Metadata.WorkspaceNames = names
		feedMustPublish(t, &history, next)
		feedApply(t, &replica, feedFrame(&history, &original))
		if !replica.Projection.Equal(&next) {
			t.Fatal("the replica did not follow the retained cursor to the published projection")
		}
		wrong := wiretypes.RuntimeCursor{
			AlertSequence: 0,
			Incarnation:   "previous-daemon",
			Sequence:      1,
		}
		if frame := feedFrame(&history, &wrong); frame.Kind != wiretypes.RuntimeFrameResetRequired {
			t.Fatalf("a replaced daemon's cursor got frame kind %d, want ResetRequired", frame.Kind)
		}
		for revision := uint64(1); revision <= 4096; revision++ {
			next.Revision = revision
			feedMustPublish(t, &history, next)
		}
		if len(history.snapshots) != 4096 {
			t.Fatalf("retained %d publications, want 4096", len(history.snapshots))
		}
		if frame := feedFrame(&history, &original); frame.Kind != wiretypes.RuntimeFrameResetRequired {
			t.Fatalf("a slow client's cursor got frame kind %d, want ResetRequired", frame.Kind)
		}
		if frame := feedFrame(&history, nil); frame.Kind != wiretypes.RuntimeFrameSnapshot {
			t.Fatalf("a new client got frame kind %d, want Snapshot", frame.Kind)
		}
	})
}

func TestBrowserCursorResumesFromRetainedRuntimeCaptureUntilEvictionOrReplacement(t *testing.T) {
	skipWhenUnported(t, func() {
		var history runtimeHistory
		live := wiretypes.RuntimeProjection{}
		live.Records.Insert("session", feedRecord("session", core.SessionStateRunning))
		live.EnvironmentOwners.Insert("session", "session")
		feedMustPublish(t, &history, live)
		first := history.browserViews(nil)
		if !first.Cursor.Equal(history.cursor()) {
			t.Fatalf("the first browser view's cursor %+v is not the history's %+v", first.Cursor, history.cursor())
		}

		live.Records.GetMut("session").SessionTitleOverride = feedPtr("New browser title")
		feedMustPublish(t, &history, live)
		resumed := history.browserViews(&first.Cursor)
		if resumed.Base == nil || !resumed.Base.Sessions.Rows.Equal(first.Current.Sessions.Rows, (*server.ViewerSession).Equal) {
			t.Fatal("the resumed base is not the rows previously served")
		}
		title := func(view *server.ViewerSnapshot) *string { return view.Sessions.Rows.GetShared("session").GivenTitle }
		if got := title(resumed.Current); got == nil || *got != "New browser title" {
			t.Fatalf("the current title = %v", got)
		}
		if resumed.Cursor.Sequence <= first.Cursor.Sequence {
			t.Fatalf("resumed cursor %d is not after %d", resumed.Cursor.Sequence, first.Cursor.Sequence)
		}

		var replacement runtimeHistory
		feedMustPublish(t, &replacement, live)
		replaced := replacement.browserViews(&first.Cursor)
		if replaced.Cursor.Incarnation == first.Cursor.Incarnation {
			t.Fatal("a replacement history reused the incarnation")
		}
		if replaced.Base != nil {
			t.Fatal("a replacement history served a base for another incarnation's cursor")
		}

		for revision := uint64(1); revision <= 4096; revision++ {
			live.Revision = revision
			feedMustPublish(t, &history, live)
		}
		evicted := history.browserViews(&first.Cursor)
		if evicted.Cursor.Incarnation != first.Cursor.Incarnation {
			t.Fatal("the evicting history changed its incarnation")
		}
		if evicted.Base != nil {
			t.Fatal("an evicted cursor still has a base")
		}
		if got := title(evicted.Current); got == nil || *got != "New browser title" {
			t.Fatalf("the evicted view's current title = %v", got)
		}
	})
}

func TestBrowserReconnectRebuildsTheExactRowsPreviouslyServed(t *testing.T) {
	skipWhenUnported(t, func() {
		var history runtimeHistory
		runtime := wiretypes.RuntimeProjection{}
		for _, id := range []string{"active", "unchanged"} {
			runtime.EnvironmentOwners.Insert(id, id)
			runtime.Records.Insert(id, feedRecord(id, core.SessionStateRunning))
		}
		worker := runtimeTestOperational("active")
		worker.Execution = core.RelayExecutionStateRunning
		worker.CurrentStepStartedAtMs = feedPtr(int64(1_000))
		view := operationalView("active", worker)
		view.Connected = true
		runtime.Sessions.Insert("active", view)
		feedMustPublish(t, &history, runtime)
		history.snapshots[len(history.snapshots)-1].capturedAt = 30
		first := history.browserViews(nil)

		// A clock change does not invalidate a session row. Serve a view
		// that already reused the previous capture's active row.
		runtime.Revision = 1
		feedMustPublish(t, &history, runtime)
		history.snapshots[len(history.snapshots)-1].capturedAt = 60
		served := history.browserViews(nil)
		if first.Current.Sessions.Rows.GetShared("active") != served.Current.Sessions.Rows.GetShared("active") {
			t.Fatal("the served view did not reuse the previous capture's active row")
		}
		if got := served.Current.Sessions.Rows.GetShared("active").Activity; !strings.HasPrefix(got, "Step") {
			t.Fatalf("activity = %q, want a step", got)
		}

		for _, step := range []struct {
			revision uint64
			now      uint64
		}{{2, 90}, {3, 120}, {4, 150}} {
			runtime.Revision = step.revision
			worker.CurrentStepStartedAtMs = feedPtr(int64(step.now) * 1_000)
			snapshot := core.NewSharedSnapshot(worker)
			runtime.Sessions.GetMut("active").Operational = &snapshot
			runtime.Records.GetMut("active").SessionTitleOverride = feedPtr(fmt.Sprintf("changed at %d", step.revision))
			feedMustPublish(t, &history, runtime)
			history.snapshots[len(history.snapshots)-1].capturedAt = step.now
			history.browserViews(nil)
		}

		replay := history.browserViews(&served.Cursor)
		rebuilt := replay.Base
		if rebuilt == nil {
			t.Fatal("the retained capture has no rebuilt base")
		}
		if !rebuilt.Sessions.Rows.Equal(served.Current.Sessions.Rows, (*server.ViewerSession).Equal) {
			t.Fatal("the rebuilt rows differ from the rows previously served")
		}
		if rebuilt.Revision != served.Cursor.Sequence {
			t.Fatalf("rebuilt revision %d, want %d", rebuilt.Revision, served.Cursor.Sequence)
		}
		if replay.Current.Sessions.Rows.GetShared("unchanged") != rebuilt.Sessions.Rows.GetShared("unchanged") {
			t.Fatal("the unchanged row was rebuilt instead of shared")
		}
	})
}

// Hard-won: 260a494d0: unrelated feed updates advanced the preview test's cursor.
func TestBrowserProjectionPublishesAPreviewWithoutOtherChangesAndRejectsStaleResults(t *testing.T) {
	if isolateRuntimeFeedTest(t, feedTestModule) {
		return
	}
	skipWhenUnported(t, func() {
		id := "session"
		stateRecords := core.NewStateState()
		stateRecords.EnvironmentOwners.Insert(id, id)
		stateRecords.Sessions.Insert(id, feedRecord(id, core.SessionStateRunning))
		state := testRuntimeStateHolding(t, stateRecords)
		tail := core.MaterializedSessionEmpty(id)
		tail.AppliedEventOrdinal = 2
		tail.AppliedEventDigest = "newer"
		feedWithOwner(state, func(owner *runtimeStateOwner) {
			owner.transcripts.Insert(id, wiretypes.SessionTailOf(&tail, &core.ProjectionWindow{}, 20))
		})

		initial, err := state.browserViews(nil)
		if err != nil {
			t.Fatal(err)
		}
		latestViews, err := state.subscribeBrowserViews()
		if err != nil {
			t.Fatal(err)
		}
		latestViews.BorrowAndUpdate()
		history := state.feed.Lock()
		terminalInitial := feedFrame(history, nil)
		state.feed.Unlock()
		revisions := state.Revisions()
		defer revisions.Close()
		revisions.BorrowAndUpdate()
		transcript := func(seq uint64, text string) client.WebBrowserTranscript {
			recordedAt := int64(seq)
			return client.WebBrowserTranscript{
				LatestSeq: seq,
				Entries: []*client.BrowserTranscriptEntry{{
					ID:           seq,
					UpdatedSeq:   seq,
					Role:         "agent",
					Label:        "Agent",
					RecordedAtMs: &recordedAt,
					Lines:        []string{text},
					Tone:         "agent",
				}},
			}
		}
		key := func(ordinal uint64, digest string) conversationProjectionKey {
			return conversationProjectionKey{ordinal: ordinal, digest: digest}
		}
		generation, release := state.acquireBrowserConversations()
		defer release()
		state.installBrowserConversation(id, key(2, "newer"), transcript(2, "newer-preview"), generation)
		if changed, err := revisions.HasChanged(); err != nil || !changed {
			t.Fatalf("installing a preview published no revision: %v, %v", changed, err)
		}
		previewed, err := state.browserViews(&initial.Cursor)
		if err != nil {
			t.Fatal(err)
		}
		if previewed.Cursor.Sequence <= initial.Cursor.Sequence {
			t.Fatalf("previewed cursor %d is not after %d", previewed.Cursor.Sequence, initial.Cursor.Sequence)
		}
		if changed, err := latestViews.HasChanged(); err != nil || !changed {
			t.Fatalf("the latest browser view did not change: %v, %v", changed, err)
		}
		if got := latestViews.BorrowAndUpdate().Revision; got != previewed.Cursor.Sequence {
			t.Fatalf("latest view revision %d, want %d", got, previewed.Cursor.Sequence)
		}
		if previewed.Base == nil || previewed.Base.Sessions.Rows.GetShared(id).ConversationAvailable {
			t.Fatal("the base stays at the served revision")
		}
		row := previewed.Current.Sessions.Rows.GetShared(id)
		if !slices.Equal(row.Preview, []string{"Agent: newer-preview"}) {
			t.Fatalf("preview = %v", row.Preview)
		}
		if row.LastMessageAtMs != nil {
			t.Fatalf("a preview set last message at = %v; only the materialized watermark owns it", *row.LastMessageAtMs)
		}

		revisions.BorrowAndUpdate()
		// An unrelated storage publication can advance the shared cursor.
		targets.ObserveNoSpace("concurrent-host", "", "disk full")
		for _, stale := range []struct {
			ordinal uint64
			digest  string
		}{{1, "older"}, {2, "obsolete-digest"}} {
			state.installBrowserConversation(id, key(stale.ordinal, stale.digest), transcript(stale.ordinal, "obsolete-preview"), generation)
		}
		if changed, err := revisions.HasChanged(); err != nil || changed {
			t.Fatalf("a stale preview published a revision: %v, %v", changed, err)
		}
		afterStale, err := state.browserViews(nil)
		if err != nil {
			t.Fatal(err)
		}
		if afterStale.Cursor.Sequence <= previewed.Cursor.Sequence {
			t.Fatalf("cursor %d did not advance past %d", afterStale.Cursor.Sequence, previewed.Cursor.Sequence)
		}
		if got := afterStale.Current.Sessions.Rows.GetShared(id).Preview; !slices.Equal(got, []string{"Agent: newer-preview"}) {
			t.Fatalf("preview after stale results = %v", got)
		}

		state.recordBrowserAction(feedPtr(id), feedPtr("browser-action-error"), &server.ViewerLaunchFailure{
			ID:          "launch-ref",
			SessionID:   &id,
			WorkspaceID: "workspace",
			Error:       feedPtr("browser-launch-error"),
		})
		errors, err := state.browserViews(nil)
		if err != nil {
			t.Fatal(err)
		}
		if !errors.Current.Sessions.Rows.GetShared(id).HasError {
			t.Fatal("the recorded action error did not reach the row")
		}
		if errors.Current.LaunchFailures[0].ID != "launch-ref" {
			t.Fatalf("launch failures = %+v", errors.Current.LaunchFailures)
		}
		history = state.feed.Lock()
		defer state.feed.Unlock()
		if launches := history.full.ActivityLaunches; len(launches) != 1 || launches[0].SessionID != id || launches[0].LaunchID != "launch-ref" {
			t.Fatalf("Activity lost the launch session: %+v", launches)
		}
		if terminalInitial.Kind != wiretypes.RuntimeFrameSnapshot {
			t.Fatalf("the initial terminal frame kind = %d, want Snapshot", terminalInitial.Kind)
		}
		base := terminalInitial.Cursor
		delta := feedFrame(history, &base)
		fresh := feedFrame(history, nil)
		for _, frame := range []wiretypes.RuntimeFrame{delta, fresh} {
			wire, err := json.Marshal(frame)
			if err != nil {
				t.Fatal(err)
			}
			for _, private := range []string{"newer-preview", "browser-action-error", "browser-launch-error", "launch-ref"} {
				if strings.Contains(string(wire), private) {
					t.Fatalf("the terminal feed carries %q", private)
				}
			}
		}
	})
}

func TestResolvedProjectIdentityExpiresWithItsCheckoutInputs(t *testing.T) {
	// Serving the browser views writes the store.
	isolateTestStore(t)
	skipWhenUnported(t, func() {
		id := "project-session"
		record := feedRecord(id, core.SessionStateRunning)
		record.ProjectDirectory = feedPtr("/first-checkout")
		record.TargetTemplateID = "local"
		config := runtimeTestConfig()
		records := core.NewStateState()
		records.EnvironmentOwners.Insert(id, id)
		records.Sessions.Insert(id, record)
		checkout, err := records.Checkout(id)
		if err != nil {
			t.Fatal(err)
		}
		key := projectSourceKeyOf(records.Sessions.GetShared(id), checkout, &config)
		state := testRuntimeStateWith(t, controller.Controller{Config: config, State: records})
		identity := core.ProjectSourceIdentityGitRemote("https://github.com/example/resolved-project.git", core.ShorthandRejected)
		if identity == nil {
			t.Fatal("the remote has no project identity")
		}
		result := resolvedProjectSource{key: key, source: *identity}
		state.installBrowserProjectSource(id, result)
		served, err := state.browserViews(nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := served.Current.Sessions.Rows.GetShared(id).ProjectLabel; got != "resolved-project" {
			t.Fatalf("project label = %q", got)
		}
		history := state.feed.Lock()
		terminal := feedFrame(history, nil)
		state.feed.Unlock()
		wire, err := json.Marshal(terminal)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(wire), "resolved-project") {
			t.Fatal("the terminal feed carries the resolved project")
		}

		records.Sessions.GetMut(id).ProjectDirectory = feedPtr("/second-checkout")
		feedWithOwner(state, func(owner *runtimeStateOwner) {
			owner.installController(controller.Controller{Config: config, State: records})
		})
		state.installBrowserProjectSource(id, result)
		changed, err := state.browserViews(&served.Cursor)
		if err != nil {
			t.Fatal(err)
		}
		if got := changed.Current.Sessions.Rows.GetShared(id).ProjectLabel; got != "second-checkout" {
			t.Fatalf("project label after the checkout changed = %q", got)
		}
		if changed.Base == nil || !changed.Base.Sessions.Rows.Equal(served.Current.Sessions.Rows, (*server.ViewerSession).Equal) {
			t.Fatal("the base is not the rows previously served")
		}
	})
}

// A tail is answered as it was at the asking client's cursor, not as it
// is now, so the deltas after that cursor apply to it. A cursor the
// history no longer holds asks the client to start over.
func TestATailIsServedAtTheRequestedCursor(t *testing.T) {
	skipWhenUnported(t, func() {
		item := func(position uint64, text string) *core.TranscriptItem {
			chunk, err := json.Marshal(map[string]any{"content": map[string]any{"type": "text", "text": text}})
			if err != nil {
				t.Fatal(err)
			}
			return &core.TranscriptItem{
				StableID:                  fmt.Sprintf("agent:%d", position),
				Position:                  position,
				LatestContentEventOrdinal: &position,
				Body:                      core.TranscriptBodyAgent{Chunks: []json.RawMessage{chunk}, Streaming: true},
			}
		}
		tailOf := func(items []*core.TranscriptItem) wiretypes.SessionTail {
			materialized := core.MaterializedSessionEmpty("s")
			materialized.AppliedEventOrdinal = uint64(len(items))
			materialized.Transcript = items
			return wiretypes.SessionTailOf(&materialized, &core.ProjectionWindow{}, 1_024)
		}
		var history runtimeHistory
		first := tailOf([]*core.TranscriptItem{item(1, "one")})
		projection := wiretypes.RuntimeProjection{}
		projection.Transcripts.Insert("s", first)
		feedMustPublish(t, &history, projection)
		held := history.cursor()
		projection.Transcripts.Insert("s", tailOf([]*core.TranscriptItem{item(1, "one, then more")}))
		feedMustPublish(t, &history, projection)

		if got, want := history.sessionTail(&held, "s"), wiretypes.SessionTailReplyOf(&first); !reflect.DeepEqual(got, want) {
			t.Fatalf("the tail at the held cursor, not the newer one: got %+v, want %+v", got, want)
		}
		if got := history.sessionTail(&held, "other"); got.Kind != wiretypes.SessionTailReplyNoTail {
			t.Fatalf("a session without a tail got kind %d, want NoTail", got.Kind)
		}
		replaced := wiretypes.RuntimeCursor{
			AlertSequence: 0,
			Incarnation:   "previous-daemon",
			Sequence:      held.Sequence,
		}
		if got := history.sessionTail(&replaced, "s"); got.Kind != wiretypes.SessionTailReplyResetRequired {
			t.Fatalf("a replaced daemon's cursor got kind %d, want ResetRequired", got.Kind)
		}
		pruned := held
		pruned.AlertSequence = 0
		pruned.Sequence = 0
		if got := history.sessionTail(&pruned, "s"); got.Kind != wiretypes.SessionTailReplyResetRequired {
			t.Fatalf("a pruned cursor got kind %d, want ResetRequired", got.Kind)
		}
	})
}

func TestAnOversizedBatchDropsHistoryButPreservesTheCurrentSnapshot(t *testing.T) {
	skipWhenUnported(t, func() {
		var history runtimeHistory
		feedMustPublish(t, &history, wiretypes.RuntimeProjection{})
		original := history.cursor()
		next := wiretypes.RuntimeProjection{}
		next.Metadata.Notices = append(next.Metadata.Notices, wiretypes.RuntimeNotice{
			ID:        1,
			SessionID: "",
			Text:      strings.Repeat("x", 16*1024*1024),
		})
		feedMustPublish(t, &history, next)
		if len(history.snapshots) != 1 {
			t.Fatalf("retained %d publications, want 1", len(history.snapshots))
		}
		if history.bytes != 0 {
			t.Fatalf("history bytes = %d, want 0", history.bytes)
		}
		if frame := feedFrame(&history, &original); frame.Kind != wiretypes.RuntimeFrameResetRequired {
			t.Fatalf("a cursor before the oversized batch got frame kind %d, want ResetRequired", frame.Kind)
		}
	})
}

// Hard-won: 70e0c821d: a fresh store converted to WAL while another connection migrated it failed with "database is locked".
// Hard-won: b39c0e69c: the settled capability feed read exceeded an arbitrary one-second deadline.
func TestDraftHydrationPublishesSharedCapabilitiesWithoutAdoptingTheDraft(t *testing.T) {
	if isolateRuntimeFeedTest(t, feedTestModule) {
		return
	}
	skipWhenUnported(t, func() {
		state := testRuntimeState(t)
		var calls atomic.Int64
		catalog := profilecatalog.NewProfileCatalogWithProbe(profilecatalog.CountingProbe(&calls))
		held := weak.Make(state)
		catalog.SetPublisher(func() {
			if live := held.Value(); live != nil {
				live.publishRevision()
			}
		})
		if !state.profileCatalog.Set(catalog) {
			t.Fatal("the profile catalog was already set")
		}
		config := profilecatalog.TestConfig([]profilecatalog.ProfileCandidate{{ID: "draft", Kind: core.HarnessKindCodex}})
		key := config.Profiles["draft"].CapabilitiesKey("draft")
		var replica wiretypes.RuntimeReplica
		feedApply(t, &replica, feedMustChanges(t, state, nil, false))
		cursor := feedCursor(&replica)
		for range 2 {
			if err := state.WarmProfileCapabilities(t.Context(), client.WarmProfileCapabilitiesRequest{Config: config}); err != nil {
				t.Fatal(err)
			}
			if _, err := catalog.OptionsFor(t.Context(), &config, "draft", profilecatalog.ModelSelectionKey{}); err != nil {
				t.Fatal(err)
			}
		}
		// The probe is settled above; this read need not long-poll, and its
		// alert-ledger I/O is not required to complete within one second.
		feedApply(t, &replica, feedMustChanges(t, state, cursor, false))
		capabilities, ok := replica.Projection.Metadata.ProfileCapabilities.Get().Profiles[key]
		if !ok || capabilities.Choices.Kind != core.CapabilityStateReady {
			t.Fatalf("capabilities for %s = %+v, %v; want ready", key, capabilities, ok)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("the probe ran %d times, want 1", got)
		}
		if !reflect.DeepEqual(*replica.Projection.Metadata.Config.Get(), core.DefaultConfig()) {
			t.Fatal("the draft configuration was adopted into the published configuration")
		}
	})
}

// Hard-won: c21e3b62b: transcript deltas unnecessarily resent all runtime metadata.
func TestAttachingAndThenChangingOwnerStateYieldsAnIncrementalFrame(t *testing.T) {
	if isolateRuntimeFeedTest(t, feedTestModule) {
		return
	}
	skipWhenUnported(t, func() {
		state := testRuntimeStateWith(t, controller.Controller{Config: runtimeTestConfig(), State: core.NewStateState()})
		initial := feedMustChanges(t, state, nil, false)
		var replica wiretypes.RuntimeReplica
		feedApply(t, &replica, initial)
		cursor := feedCursor(&replica)
		feedEditSessions(state, func(sessions *core.SnapshotMap[string, core.SessionRecord]) {
			sessions.Insert("new", runtimeTestSession("new", "workspace", core.SessionStateRunning))
		})
		feedWithOwner(state, func(owner *runtimeStateOwner) {
			owner.sessions.Insert("new", client.RuntimeSessionViewFromManaged("new", client.ManagedSessionView{}))
		})
		state.publishRevision()
		frame := feedMustChanges(t, state, cursor, true)
		if frame.Kind != wiretypes.RuntimeFrameDelta {
			t.Fatalf("expected delta, got frame kind %d", frame.Kind)
		}
		if len(frame.Changes.Records) != 1 {
			t.Fatalf("record changes = %d, want 1", len(frame.Changes.Records))
		}
		feedApply(t, &replica, frame)
		if !replica.Projection.Records.ContainsKey("new") {
			t.Fatal("the new record did not reach the replica")
		}
		if got := replica.Projection.Sessions.GetShared("new").Attention; got != core.SessionAttentionUnknown {
			t.Fatalf("attention before the first relay report = %q, want unknown", got)
		}
		streamed := core.MaterializedSessionEmpty("new")
		streamed.AppliedEventOrdinal = 1
		feedWithOwner(state, func(owner *runtimeStateOwner) {
			owner.transcripts.Insert("new", wiretypes.SessionTailOf(&streamed, &core.ProjectionWindow{}, 1024))
		})
		state.publishRevision()
		feedApply(t, &replica, feedMustChanges(t, state, feedCursor(&replica), false))
		streamed.AppliedEventOrdinal = 2
		ordinal := uint64(2)
		chunk := json.RawMessage(`{"content":{"type":"text","text":"streaming reply"}}`)
		streamed.Transcript = append(slices.Clone(streamed.Transcript), &core.TranscriptItem{
			StableID:                  "agent:stream",
			Position:                  1,
			LatestContentEventOrdinal: &ordinal,
			CreatedAtMs:               0,
			LastChangedAtMs:           1,
			Body:                      core.TranscriptBodyAgent{Chunks: []json.RawMessage{chunk}, Streaming: true},
		})
		feedWithOwner(state, func(owner *runtimeStateOwner) {
			owner.transcripts.Insert("new", wiretypes.SessionTailOf(&streamed, &core.ProjectionWindow{}, 1024))
		})
		state.publishRevision()
		frame = feedMustChanges(t, state, feedCursor(&replica), false)
		if frame.Kind != wiretypes.RuntimeFrameDelta {
			t.Fatalf("expected streaming delta, got frame kind %d", frame.Kind)
		}
		if len(frame.Changes.Transcripts) == 0 {
			t.Fatal("the streaming delta carries no transcript change")
		}
		if frame.Changes.Metadata != nil {
			t.Fatal("transcript-only deltas must not resend unchanged metadata")
		}
		if frame.Cursor.AlertSequence != replica.Cursor.AlertSequence {
			t.Fatalf("alert sequence %d, want %d", frame.Cursor.AlertSequence, replica.Cursor.AlertSequence)
		}
		feedApply(t, &replica, frame)
		cursor = feedCursor(&replica)
		config := replica.Projection.Metadata.Config.IntoInner()
		config.Profiles = maps.Clone(config.Profiles)
		delete(config.Profiles, "codex")
		feedInstallConfig(state, config)
		state.publishRevision()
		feedApply(t, &replica, feedMustChanges(t, state, cursor, false))
		if got := replica.Projection.Metadata.SessionAttention.GetShared("new"); got == nil || *got != core.SessionAttentionFailed {
			t.Fatalf("session attention = %v, want failed", got)
		}
		if got := replica.Projection.Sessions.GetShared("new").Attention; got != core.SessionAttentionFailed {
			t.Fatalf("view attention = %q, want failed", got)
		}
	})
}

// Hard-won: 8c88175f7: captures copied and compared unchanged metadata on every update.
func TestUnrelatedCapturesShareMetadataAndReplacementsPreserveHeldSnapshots(t *testing.T) {
	const child = "MJ_TEST_SHARED_RUNTIME_PUBLICATION"
	if _, isChild := os.LookupEnv(child); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(feedTestModule, t.Name())).
			Env(child, "1").
			Env("MJ_INSTANCE", "cpu-publication-regression").
			IsolatedStore(t.TempDir()))
		return
	}
	skipWhenUnported(t, func() {
		state := testRuntimeState(t)
		var calls atomic.Int64
		if !state.profileCatalog.Set(profilecatalog.NewProfileCatalogWithProbe(profilecatalog.CountingProbe(&calls))) {
			t.Fatal("the profile catalog was already set")
		}
		feedEditSessions(state, func(sessions *core.SnapshotMap[string, core.SessionRecord]) {
			for index := range 6_000 {
				id := fmt.Sprintf("history-%06d", index)
				sessions.Insert(id, feedRecord(id, core.SessionStateStopped))
			}
		})
		before, err := state.runtimePublication()
		if err != nil {
			t.Fatal(err)
		}
		for range 20 {
			state.publishRevision()
			after, err := state.runtimePublication()
			if err != nil {
				t.Fatal(err)
			}
			if !before.Metadata.Config.PtrEq(after.Metadata.Config) {
				t.Fatal("an unrelated capture copied the configuration")
			}
			if !before.Metadata.Quotas.PtrEq(after.Metadata.Quotas) {
				t.Fatal("an unrelated capture copied the quotas")
			}
			if !before.Metadata.Storage.PtrEq(after.Metadata.Storage) {
				t.Fatal("an unrelated capture copied the storage")
			}
			if !before.Metadata.ProfileCapabilities.PtrEq(after.Metadata.ProfileCapabilities) {
				t.Fatal("an unrelated capture copied the profile capabilities")
			}
			if !before.Metadata.ContainerCapacities.PtrEq(after.Metadata.ContainerCapacities) {
				t.Fatal("an unrelated capture copied the container capacities")
			}
		}
		config := before.Metadata.Config.IntoInner()
		config.Advanced.AutoAfkMinutes++
		feedInstallConfig(state, config)
		state.publishQuotasWithStamps(wiretypes.QuotaSnapshot{Cycles: 1}, nil)
		after, err := state.runtimePublication()
		if err != nil {
			t.Fatal(err)
		}
		if got := after.Metadata.Quotas.Get().Cycles; got != 1 {
			t.Fatalf("published quota cycles = %d, want 1", got)
		}
		if got := before.Metadata.Quotas.Get().Cycles; got != 0 {
			t.Fatalf("the held quotas changed to %d cycles", got)
		}
		if !reflect.DeepEqual(*after.Metadata.Config.Get(), config) {
			t.Fatal("the published configuration is not the installed one")
		}
		if reflect.DeepEqual(*before.Metadata.Config.Get(), config) {
			t.Fatal("the held configuration changed")
		}
		targets.RecordSamples([]core.HostStorageSample{targets.TestStorageSample("runtime-sharing", 20<<30, 30<<30)}, 100)
		measured, err := state.runtimePublication()
		if err != nil {
			t.Fatal(err)
		}
		if measured.Metadata.Storage.PtrEq(before.Metadata.Storage) {
			t.Fatal("a measurement did not replace the storage")
		}
		if len(*before.Metadata.Storage.Get()) != 0 {
			t.Fatal("the held storage changed")
		}
		if len(*measured.Metadata.Storage.Get()) == 0 {
			t.Fatal("the measurement did not reach the storage")
		}
		encoded, err := json.Marshal(after.Metadata)
		if err != nil {
			t.Fatal(err)
		}
		var wire map[string]any
		if err := json.Unmarshal(encoded, &wire); err != nil {
			t.Fatal(err)
		}
		if _, isObject := wire["config"].(map[string]any); !isObject {
			t.Fatalf("config on the wire = %T, want an object", wire["config"])
		}
		if _, isArray := wire["storage"].([]any); !isArray {
			t.Fatalf("storage on the wire = %T, want an array", wire["storage"])
		}
		var received wiretypes.RuntimeMetadata
		if err := json.Unmarshal(encoded, &received); err != nil {
			t.Fatal(err)
		}
		if !received.Equal(&after.Metadata) {
			t.Fatal("the metadata did not survive the wire")
		}
	})
}

func TestCpuMeasurementsFollowLiveMembershipAndReplayByKey(t *testing.T) {
	skipWhenUnported(t, func() {
		full := wiretypes.RuntimeProjection{}
		var history runtimeHistory
		value := wiretypes.SessionCpuView{
			State: wiretypes.SessionCpuViewMeasured,
			Usage: core.SessionCpuUsage{
				Scope:             core.CpuSampleScopeProcessTree,
				RecentPermille:    230,
				HourlyPermille:    100,
				HourlyCoveredSecs: 30,
				OnlineCpus:        8,
			},
		}
		for _, entry := range []struct {
			id    string
			state core.SessionState
		}{{"live", core.SessionStateRunning}, {"stopped", core.SessionStateStopped}} {
			full.Records.Insert(entry.id, feedRecord(entry.id, entry.state))
			full.SessionCPU.Insert(entry.id, value)
		}
		feedCapture(t, &history, full, nativeOwners{}, nil)
		var replica wiretypes.RuntimeReplica
		feedApply(t, &replica, feedFrame(&history, nil))
		if replica.Projection.SessionCPU.Len() != 1 {
			t.Fatalf("CPU rows = %d, want 1", replica.Projection.SessionCPU.Len())
		}
		if got := replica.Projection.SessionCPU.GetShared("live"); got == nil || !reflect.DeepEqual(*got, value) {
			t.Fatalf("live CPU = %v, want %+v", got, value)
		}
		cursor := feedCursor(&replica)
		full.Records.GetMut("live").State = core.SessionStateStopped
		feedCapture(t, &history, full, nativeOwners{}, nil)
		feedApply(t, &replica, feedFrame(&history, cursor))
		if !replica.Projection.SessionCPU.IsEmpty() {
			t.Fatal("a stopped session's CPU stayed in the replica")
		}
		cursor = feedCursor(&replica)
		feedCapture(t, &history, full, nativeOwners{}, []string{"live"})
		feedApply(t, &replica, feedFrame(&history, cursor))
		if got := replica.Projection.SessionCPU.GetShared("live"); got == nil || !reflect.DeepEqual(*got, value) {
			t.Fatalf("live CPU after the lifecycle = %v, want %+v", got, value)
		}
	})
}

// Hard-won: archived reviewers lost their parent link while suspend retained their rows.
func TestArchivedReviewerKeepsItsParentDuringSuspend(t *testing.T) {
	skipWhenUnported(t, func() {
		full := wiretypes.RuntimeProjection{}
		child := feedRecord("review", core.SessionStateClosing)
		child.Archived = true
		full.Records.Insert("review", child)
		relation := runtimeTestSubagent("review", "parent")
		relation.Kind = core.SubagentKindReviewer
		full.Subagents.Insert("review", core.SubagentMetadataFrom(&relation))
		full.Metadata.Lifecycles = append(full.Metadata.Lifecycles, wiretypes.RuntimeLifecycleView{
			OperationID:           "suspend-review",
			Cancellable:           false,
			SessionID:             "review",
			Kind:                  wiretypes.RuntimeLifecycleKindSuspend,
			StartedAtEpochSeconds: 0,
			ActiveStages:          []wiretypes.DaemonPair[core.ProvisionStage, uint64]{},
		})
		var history runtimeHistory
		feedMustPublish(t, &history, full)
		var replica wiretypes.RuntimeReplica
		feedApply(t, &replica, feedFrame(&history, nil))
		if !replica.Projection.Records.ContainsKey("review") {
			t.Fatal("the suspending reviewer's record is not in the replica")
		}
		if got := replica.Projection.Subagents.GetShared("review"); got == nil || got.ParentSessionID != "parent" {
			t.Fatalf("the reviewer's relation = %+v, want parent", got)
		}
		full.Metadata.Lifecycles = nil
		feedMustPublish(t, &history, full)
		feedApply(t, &replica, feedFrame(&history, replica.Cursor))
		if replica.Projection.Records.ContainsKey("review") {
			t.Fatal("the reviewer's record stayed after the suspend ended")
		}
		if replica.Projection.Subagents.ContainsKey("review") {
			t.Fatal("the reviewer's relation stayed after the suspend ended")
		}
	})
}

func TestHistoricalFamilyScopeBoundsBootstrapAndReplaysFromTheSameSnapshot(t *testing.T) {
	skipWhenUnported(t, func() {
		full := wiretypes.RuntimeProjection{}
		full.Records.Insert("parent", feedRecord("parent", core.SessionStateRunning))
		full.Records.Insert("other", feedRecord("other", core.SessionStateRunning))
		durableLaunchBytes := 0
		for i := range 1200 {
			id := fmt.Sprintf("child-%04d", i)
			state := core.SessionStateParked
			if i%2 == 0 {
				state = core.SessionStateStopped
			}
			session := feedRecord(id, state)
			session.DraftInput = strings.Repeat("historical draft 🙂", 100)
			parent := "parent"
			if i == 1199 {
				parent = "other"
			}
			launch := runtimeTestSubagent(id, parent)
			launch.InitialPrompt = strings.Repeat("private durable launch 🙂", 1000)
			encoded, err := core.SerdeJSON(launch)
			if err != nil {
				t.Fatal(err)
			}
			durableLaunchBytes += len(encoded)
			full.Records.Insert(id, session)
			full.Subagents.Insert(id, core.SubagentMetadataFrom(&launch))
		}
		full.Records.GetMut("child-0000").Archived = true
		var history runtimeHistory
		feedMustPublish(t, &history, full)
		snapshot := feedFrame(&history, nil)
		if snapshot.Kind != wiretypes.RuntimeFrameSnapshot {
			t.Fatalf("expected a snapshot, got frame kind %d", snapshot.Kind)
		}
		bootstrap := wiretypes.RuntimeBootstrap{Cursor: snapshot.Cursor, Projection: *snapshot.Projection}
		encoded, err := core.SerdeJSON(bootstrap)
		if err != nil {
			t.Fatal(err)
		}
		bootstrapBytes := len(encoded)
		if bootstrapBytes >= durableLaunchBytes/10 {
			t.Fatalf("compact bootstrap %d must exclude durable launch history %d", bootstrapBytes, durableLaunchBytes)
		}
		t.Logf("1200-child fixture: %d launch JSON bytes, %d bootstrap JSON bytes", durableLaunchBytes, bootstrapBytes)
		if got := slices.Collect(bootstrap.Projection.Records.Keys()); !slices.Equal(got, []string{"other", "parent"}) {
			t.Fatalf("bootstrap records = %v", got)
		}
		if got := bootstrap.Projection.Subagents.Len(); got != 1199 {
			t.Fatalf("counts retain unarchived relationships: %d, want 1199", got)
		}
		var wire map[string]any
		if err := json.Unmarshal(encoded, &wire); err != nil {
			t.Fatal(err)
		}
		subagents := wire["projection"].(map[string]any)["subagents"].(map[string]any)
		if _, leaked := subagents["child-0001"].(map[string]any)["initial_prompt"]; leaked {
			t.Fatal("the bootstrap carries a launch prompt")
		}
		replica := bootstrap.IntoReplica()
		if frame := feedFrame(&history, replica.Cursor); frame.Kind != wiretypes.RuntimeFrameDelta || !frame.Changes.IsEmpty() {
			t.Fatalf("bootstrap continues with a delta, not another snapshot: kind %d", frame.Kind)
		}

		parents := map[string]struct{}{"parent": {}}
		frame := history.frameForSubagentParents(replica.Cursor, parents)
		if frame.Kind != wiretypes.RuntimeFrameSnapshot {
			t.Fatalf("a scope change must replace the base: frame kind %d", frame.Kind)
		}
		feedApply(t, &replica, frame)
		if got := replica.Projection.Records.Len(); got != 1200 {
			t.Fatalf("records = %d, want 1200", got)
		}
		if replica.Projection.Records.ContainsKey("child-0000") {
			t.Fatal("the archived child is in the family scope")
		}
		if replica.Projection.Records.ContainsKey("child-1199") {
			t.Fatal("another parent's child is in the family scope")
		}
		full.Records.GetMut("child-0001").DraftInput = "updated historical row"
		// Even a stopped parent remains readable in an opened family.
		full.Records.GetMut("parent").State = core.SessionStateStopped
		feedMustPublish(t, &history, full)
		frame = history.frameForSubagentParents(replica.Cursor, parents)
		if frame.Kind != wiretypes.RuntimeFrameDelta {
			t.Fatalf("expected a delta, got frame kind %d", frame.Kind)
		}
		feedApply(t, &replica, frame)
		if got := replica.Projection.Records.GetShared("child-0001").DraftInput; got != "updated historical row" {
			t.Fatalf("child-0001 draft = %q", got)
		}
		if !replica.Projection.Records.ContainsKey("parent") {
			t.Fatal("the stopped parent left its opened family")
		}
		feedApply(t, &replica, feedFrame(&history, replica.Cursor))
		if got := slices.Collect(replica.Projection.Records.Keys()); !slices.Equal(got, []string{"other"}) {
			t.Fatalf("records after closing the family = %v", got)
		}
		if got := replica.Projection.Subagents.Len(); got != 1199 {
			t.Fatalf("subagents = %d, want 1199", got)
		}
	})
}

// Evicting a publication from history also drops the scoped views of it,
// so the view cache never holds more than the history budget allows.
func TestEvictedPublicationsTakeTheirScopedViewsWithThem(t *testing.T) {
	skipWhenUnported(t, func() {
		var history runtimeHistory
		next := wiretypes.RuntimeProjection{}
		feedMustPublish(t, &history, next)
		served := history.cursor()
		feedFrame(&history, nil)
		if !slices.ContainsFunc(history.scopedField, func(held struct {
			V0 uint64
			V1 *wiretypes.ScopedProjection
		}) bool {
			return held.V0 == served.Sequence
		}) {
			t.Fatal("the served publication has no scoped view")
		}
		for revision := uint64(1); revision <= 4096; revision++ {
			next.Revision = revision
			feedMustPublish(t, &history, next)
		}
		if history.snapshot(served.Sequence) != nil {
			t.Fatal("the served publication was not evicted")
		}
		if len(history.scopedField) != 0 {
			t.Fatal("no view outlives its publication")
		}
	})
}

// A terminal following its family scope through deltas holds exactly
// what scoping each publication from scratch gives, while the daemon
// scopes only what changed between polls.
func TestAdvancingAScopedViewMatchesScopingFromScratch(t *testing.T) {
	skipWhenUnported(t, func() {
		agentOf := func(owner string) (string, core.NativeAgentSummary) {
			agent := core.NativeAgent{
				OwnerSessionID: owner,
				SessionID:      "explore",
				Name:           "Explore",
				Task:           "Map the code",
				State:          core.NativeAgentStateCompleted,
			}
			return agent.ViewID(), core.NativeAgentSummary{GenerationOrdinal: 1, Agent: agent}
		}
		cpu := func(reason string) wiretypes.SessionCpuView {
			return wiretypes.SessionCpuView{State: wiretypes.SessionCpuViewUnavailable, Reason: reason}
		}
		lifecycle := func(id string) wiretypes.RuntimeLifecycleView { return feedResumeLifecycle(id) }
		full := wiretypes.RuntimeProjection{}
		for _, entry := range []struct {
			id    string
			state core.SessionState
		}{
			{"grandparent", core.SessionStateStopped},
			{"parent", core.SessionStateRunning},
			{"stopped", core.SessionStateStopped},
			{"child", core.SessionStateStopped},
			{"other", core.SessionStateRunning},
		} {
			full.Records.Insert(entry.id, feedRecord(entry.id, entry.state))
			full.SessionCPU.Insert(entry.id, cpu(entry.id))
		}
		childRelation := runtimeTestSubagent("child", "parent")
		full.Subagents.Insert("child", core.SubagentMetadataFrom(&childRelation))
		stoppedAgent, summary := agentOf("stopped")
		full.NativeAgents.Insert(stoppedAgent, summary)

		relation := func(child string, parent string) core.SubagentMetadata {
			record := runtimeTestSubagent(child, parent)
			return core.SubagentMetadataFrom(&record)
		}
		steps := []struct {
			label string
			apply func(full *wiretypes.RuntimeProjection)
		}{
			{"unrelated revision", func(full *wiretypes.RuntimeProjection) { full.Revision++ }},
			{"an out-of-scope row changes", func(full *wiretypes.RuntimeProjection) {
				full.SessionCPU.Insert("stopped", cpu("still stopped"))
			}},
			{"a stopped session resumes", func(full *wiretypes.RuntimeProjection) {
				full.Records.GetMut("stopped").State = core.SessionStateRunning
			}},
			{"a lifecycle holds a stopped session in view", func(full *wiretypes.RuntimeProjection) {
				full.Records.GetMut("stopped").State = core.SessionStateStopped
				full.Metadata.Lifecycles = []wiretypes.RuntimeLifecycleView{lifecycle("stopped")}
			}},
			{"the lifecycle ends", func(full *wiretypes.RuntimeProjection) { full.Metadata.Lifecycles = nil }},
			{"the opened parent gains a parent", func(full *wiretypes.RuntimeProjection) {
				full.Subagents.Insert("parent", relation("parent", "grandparent"))
			}},
			{"a child joins the opened family", func(full *wiretypes.RuntimeProjection) {
				full.Subagents.Insert("stopped", relation("stopped", "parent"))
			}},
			{"a child is archived", func(full *wiretypes.RuntimeProjection) { full.Records.GetMut("child").Archived = true }},
			{"a session is deleted", func(full *wiretypes.RuntimeProjection) {
				full.Records.Remove("other")
				full.SessionCPU.Remove("other")
			}},
			{"a live session's row changes", func(full *wiretypes.RuntimeProjection) {
				full.SessionCPU.Insert("parent", cpu("busy"))
			}},
		}

		scopes := []map[string]struct{}{{}, {"parent": {}}}
		var history runtimeHistory
		feedMustPublish(t, &history, full)
		replicas := make([]wiretypes.RuntimeReplica, len(scopes))
		views := make([]wiretypes.ScopedProjection, len(scopes))
		for i, parents := range scopes {
			views[i] = wiretypes.NewScopedProjection(&full, maps.Clone(parents))
		}
		for _, step := range steps {
			before := full
			step.apply(&full)
			feedMustPublish(t, &history, full)
			for i, parents := range scopes {
				expected := full.ForSubagentParents(parents)
				views[i] = views[i].Advance(&before, &full)
				if !views[i].Projection.Equal(&expected) {
					t.Fatalf("%s: advanced view, scope %v differs from scoping from scratch", step.label, slices.Sorted(maps.Keys(parents)))
				}
				frame := history.frameForSubagentParents(replicas[i].Cursor, parents)
				feedApply(t, &replicas[i], frame)
				if !replicas[i].Projection.Equal(&expected) {
					t.Fatalf("%s: client replica, scope %v differs from scoping from scratch", step.label, slices.Sorted(maps.Keys(parents)))
				}
			}
		}
		family := &replicas[1].Projection
		if !family.Records.ContainsKey("grandparent") {
			t.Fatal("the opened family lost its grandparent")
		}
		if !family.Records.ContainsKey("stopped") {
			t.Fatal("the opened family lost its stopped child")
		}
		if !family.NativeAgents.ContainsKey(stoppedAgent) {
			t.Fatal("the opened family lost the stopped child's native agent")
		}
		if family.Subagents.ContainsKey("child") {
			t.Fatal("the opened family kept the archived child")
		}
		if replicas[0].Projection.Records.ContainsKey("stopped") {
			t.Fatal("the terminal feed kept a stopped session")
		}
		if !replicas[0].Projection.NativeAgents.IsEmpty() {
			t.Fatal("the terminal feed kept a stopped session's native agents")
		}
	})
}

// Closed family history stays on the daemon; lifecycle ownership and
// native agent membership still reach clients together.
func TestTheTerminalFeedFollowsLiveSessionsAndDropsStoppedOnes(t *testing.T) {
	skipWhenUnported(t, func() {
		full := wiretypes.RuntimeProjection{}
		for _, entry := range []struct {
			id    string
			state core.SessionState
		}{
			{"parent", core.SessionStateRunning},
			{"stopped", core.SessionStateStopped},
			{"lost", core.SessionStateLost},
			{"child", core.SessionStateStopped},
		} {
			full.Records.Insert(entry.id, feedRecord(entry.id, entry.state))
		}
		childRelation := runtimeTestSubagent("child", "parent")
		full.Subagents.Insert("child", core.SubagentMetadataFrom(&childRelation))
		agent := core.NativeAgent{
			OwnerSessionID: "stopped",
			SessionID:      "explore",
			Name:           "Explore",
			Task:           "Map the code",
			State:          core.NativeAgentStateCompleted,
		}
		viewID := agent.ViewID()
		summary := core.NativeAgentSummary{GenerationOrdinal: 1, Agent: agent}
		full.NativeAgents.Insert(viewID, summary)
		native := nativeOwners{}
		owned := core.SnapshotMap[string, core.NativeAgentSummary]{}
		owned.Insert(viewID, summary)
		native.Insert("stopped", owned)
		var history runtimeHistory
		noScope := map[string]struct{}{}
		current := func() wiretypes.RuntimeProjection {
			return history.snapshots[len(history.snapshots)-1].runtime.ForSubagentParents(noScope)
		}

		if got := feedCapture(t, &history, full, native, nil); !slices.Equal(got, []string{"lost", "parent"}) {
			t.Fatalf("records after the first capture = %v", got)
		}
		first := history.cursor()
		scoped := current()
		if !scoped.NativeAgents.IsEmpty() {
			t.Fatal("a stopped session's native agents reached the terminal feed")
		}
		if !scoped.Subagents.ContainsKey("child") {
			t.Fatal("the terminal feed lost the child's relation")
		}

		// A resume runs on a stopped record until it provisions.
		if got := feedCapture(t, &history, full, native, []string{"stopped"}); !slices.Equal(got, []string{"lost", "parent", "stopped"}) {
			t.Fatalf("records during the resume = %v", got)
		}
		if scoped := current(); !scoped.NativeAgents.ContainsKey(viewID) {
			t.Fatal("the resuming session's native agent is missing")
		}

		// The parent stops; its stopped sub-agent leaves with it.
		full.Records.Insert("parent", feedRecord("parent", core.SessionStateStopped))
		if got := feedCapture(t, &history, full, native, []string{"stopped"}); !slices.Equal(got, []string{"lost", "stopped"}) {
			t.Fatalf("records after the parent stopped = %v", got)
		}
		if got := feedCapture(t, &history, full, native, nil); !slices.Equal(got, []string{"lost"}) {
			t.Fatalf("records after the lifecycle ended = %v", got)
		}
		scoped = current()
		if !scoped.NativeAgents.IsEmpty() {
			t.Fatal("a stopped session's native agents reached the terminal feed after the parent stopped")
		}
		if !scoped.Subagents.ContainsKey("child") {
			t.Fatal("the terminal feed lost the child's relation after the parent stopped")
		}

		frame := feedFrame(&history, &first)
		if frame.Kind != wiretypes.RuntimeFrameDelta {
			t.Fatalf("expected a delta from the first capture, got frame kind %d", frame.Kind)
		}
		removed := map[string]struct{}{}
		for _, change := range frame.Changes.Records {
			if change.Value == nil {
				removed[change.ID] = struct{}{}
			}
		}
		if !maps.Equal(removed, map[string]struct{}{"parent": {}}) {
			t.Fatalf("removed records = %v, want only parent", removed)
		}
		if got := history.full.Records.Len(); got != 4 {
			t.Fatalf("the web server keeps every record: %d, want 4", got)
		}

		// A stopped failure enters through attention alone and leaves after
		// dismissal, even when the record itself never changes.
		before := full
		scopedView := wiretypes.NewScopedProjection(&before, map[string]struct{}{})
		full.Metadata.SessionAttention.Insert("stopped", core.SessionAttentionFailed)
		alerted := scopedView.Advance(&before, &full)
		if !alerted.Projection.Records.ContainsKey("stopped") {
			t.Fatal("a failed stopped session did not enter the terminal feed")
		}
		if expected := full.ForSubagentParents(noScope); !alerted.Projection.Equal(&expected) {
			t.Fatal("the alerted view differs from scoping from scratch")
		}
		before = full
		full.Metadata.SessionAttention.Insert("stopped", core.SessionAttentionInactive)
		dismissed := alerted.Advance(&before, &full)
		if dismissed.Projection.Records.ContainsKey("stopped") {
			t.Fatal("a dismissed stopped session stayed in the terminal feed")
		}
		if expected := full.ForSubagentParents(noScope); !dismissed.Projection.Equal(&expected) {
			t.Fatal("the dismissed view differs from scoping from scratch")
		}
	})
}

func TestBrowserDemandAndOnDemandProjection(t *testing.T) {
	id := "session"
	records := core.NewStateState()
	records.EnvironmentOwners.Insert(id, id)
	records.Sessions.Insert(id, feedRecord(id, core.SessionStateRunning))
	records.EnvironmentOwners.Insert("stopped", "stopped")
	records.Sessions.Insert("stopped", feedRecord("stopped", core.SessionStateStopped))
	state := testRuntimeStateHolding(t, records)
	tail := core.MaterializedSessionEmpty(id)
	feedWithOwner(state, func(owner *runtimeStateOwner) {
		owner.transcripts.Insert(id, wiretypes.SessionTailOf(&tail, &core.ProjectionWindow{}, 20))
		stoppedTail := core.MaterializedSessionEmpty("stopped")
		owner.transcripts.Insert("stopped", wiretypes.SessionTailOf(&stoppedTail, &core.ProjectionWindow{}, 20))
	})
	stopped, err := state.projectBrowserConversation(t.Context(), t.Context(), "stopped")
	if err != nil || stopped != nil {
		t.Fatalf("inactive projection: %v %v", stopped, err)
	}
	projected, err := state.projectBrowserConversation(t.Context(), t.Context(), id)
	if err != nil || projected == nil {
		t.Fatalf("projection: %v %v", projected, err)
	}
	if other := defaultBrowserState(); other.incarnation == "" || other.incarnation == defaultBrowserState().incarnation {
		t.Fatalf("expected distinct browser incarnation per state, got %q", other.incarnation)
	}
	state.browser.With(func(b *browserState) {
		if b.inputs.conversations.Len() != 0 || b.transcripts.Borrow().Len() != 0 {
			t.Error("on-demand read populated cache")
		}
	})
	revisions := state.Revisions()
	defer revisions.Close()
	revisions.BorrowAndUpdate()
	gen, release := state.acquireBrowserConversations()
	raw := client.WebBrowserTranscript{LatestSeq: 5, PresentationKey: "raw"}
	state.installBrowserConversation(id, conversationProjectionKeyOf(&tail), raw, gen)
	var firstKey string
	state.browser.With(func(b *browserState) {
		first := b.transcripts.Borrow().GetShared(id)
		firstKey = first.PresentationKey
		if first.ResetThroughSeq != 5 {
			t.Fatalf("first ResetThroughSeq = %d, want 5", first.ResetThroughSeq)
		}
	})
	revisions.BorrowAndUpdate()
	release()
	release()
	if changed, _ := revisions.HasChanged(); !changed {
		t.Fatal("clearing cache did not publish")
	}
	state.browser.With(func(b *browserState) {
		if b.inputs.conversations.Len() != 0 || b.transcripts.Borrow().Len() != 0 {
			t.Error("release retained cache")
		}
	})
	gen2, release2 := state.acquireBrowserConversations()
	if gen2 == gen || gen2 == 0 {
		t.Fatal("generation did not advance")
	}
	if _, err := state.projectBrowserConversation(t.Context(), t.Context(), id); err != nil {
		t.Fatal(err)
	}
	state.installBrowserConversation(id, conversationProjectionKeyOf(&tail), raw, gen)
	state.browser.With(func(b *browserState) {
		if b.transcripts.Borrow().Len() != 0 {
			t.Error("stale or one-shot projection installed")
		}
	})
	state.installBrowserConversation(id, conversationProjectionKeyOf(&tail), raw, gen2)
	state.browser.With(func(b *browserState) {
		second := b.transcripts.Borrow().GetShared(id)
		if second == nil || second.PresentationKey == firstKey || second.PresentationKey == projected.PresentationKey {
			t.Fatalf("gen2 PresentationKey = %v, first = %q, oneshot = %q", second, firstKey, projected.PresentationKey)
		}
	})
	release2()
	gen3, release3 := state.acquireBrowserConversations()
	if gen3 == gen2 {
		t.Fatal("third generation did not advance")
	}
	revisions.BorrowAndUpdate()
	release3()
	if changed, _ := revisions.HasChanged(); changed {
		t.Fatal("empty release published revision")
	}
	permits := state.browserProjectionPermits()
	held := make([]func(), maxConcurrentConversationProjections)
	for i := range held {
		releaseSlot, err := permits.acquire(t.Context(), false)
		if err != nil {
			t.Fatal(err)
		}
		held[i] = releaseSlot
	}
	waitForGateQueues := func(wantHigh, wantLow int) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			permits.mu.Lock()
			gotHigh, gotLow := len(permits.high), len(permits.low)
			permits.mu.Unlock()
			if gotHigh == wantHigh && gotLow == wantLow {
				return
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatalf("timed out waiting for gate queues high=%d low=%d", wantHigh, wantLow)
	}
	ctx1, cancel1 := context.WithCancel(t.Context())
	defer cancel1()
	errCh1 := make(chan error, 1)
	errCh2 := make(chan error, 1)
	go func() {
		_, err := state.projectBrowserConversation(ctx1, t.Context(), id)
		errCh1 <- err
	}()
	go func() {
		_, err := state.projectBrowserConversation(t.Context(), t.Context(), id)
		errCh2 <- err
	}()
	waitForOneShots := func(wantFlights, wantWaiters int) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			flights, waiters := 0, 0
			state.browser.With(func(b *browserState) {
				flights = len(b.oneShots)
				for _, f := range b.oneShots {
					waiters += f.waiters
				}
			})
			if flights == wantFlights && waiters == wantWaiters {
				return
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatalf("timed out waiting for flights=%d waiters=%d", wantFlights, wantWaiters)
	}
	waitForOneShots(1, 2)
	cancel1()
	if err := <-errCh1; err != context.Canceled {
		t.Fatalf("canceled waiter err = %v", err)
	}
	waitForOneShots(1, 1)
	held[0]()
	if err := <-errCh2; err != nil {
		t.Fatalf("surviving waiter err = %v", err)
	}
	release0, err := permits.acquire(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { release0() }()
	defer func() { held[1]() }()
	ctx3, cancel3 := context.WithCancel(t.Context())
	errCh3 := make(chan error, 1)
	go func() {
		_, err := state.projectBrowserConversation(ctx3, t.Context(), id)
		errCh3 <- err
	}()
	waitForOneShots(1, 1)
	cancel3()
	if err := <-errCh3; err != context.Canceled {
		t.Fatalf("sole canceled waiter err = %v", err)
	}
	waitForOneShots(0, 0)
	waitForGateQueues(0, 0)

	// Publishing a satisfying dispatcher projection unblocks queued reads even
	// while every projection slot remains occupied.
	gen4, release4 := state.acquireBrowserConversations()
	defer release4()
	type projResult struct {
		transcript *client.WebBrowserTranscript
		err        error
	}
	pubCh := make(chan projResult, 1)
	go func() {
		tr, err := state.projectBrowserConversation(t.Context(), t.Context(), id)
		pubCh <- projResult{tr, err}
	}()
	waitForOneShots(1, 1)
	waitForGateQueues(1, 0)
	state.installBrowserConversation(id, conversationProjectionKeyOf(&tail), raw, gen4)
	pubRes := <-pubCh
	var installedKey string
	state.browser.With(func(b *browserState) {
		installedKey = b.transcripts.Borrow().GetShared(id).PresentationKey
	})
	if pubRes.err != nil || pubRes.transcript == nil || pubRes.transcript.PresentationKey != installedKey {
		t.Fatalf("publish wakeup got (%v, %v), want key %q", pubRes.transcript, pubRes.err, installedKey)
	}
	waitForOneShots(0, 0)
	waitForGateQueues(0, 0)

	// High-priority interactive acquires bypass queued low-priority warmup.
	lowCtx, cancelLow := context.WithCancel(t.Context())
	defer cancelLow()
	lowGot := make(chan func(), 1)
	highGot := make(chan func(), 1)
	go func() {
		rel, err := permits.acquire(lowCtx, false)
		if err == nil {
			lowGot <- rel
		}
	}()
	waitForGateQueues(0, 1)
	go func() {
		rel, err := permits.acquire(t.Context(), true)
		if err == nil {
			highGot <- rel
		}
	}()
	waitForGateQueues(1, 1)
	release0()
	releaseHigh := <-highGot
	defer releaseHigh()
	select {
	case rel := <-lowGot:
		rel()
		t.Fatal("low-priority waiter acquired slot ahead of high-priority waiter")
	default:
	}
	cancelLow()
	waitForGateQueues(0, 0)

	// Capturing the shared SessionTail stays isolated when a newer snapshot is
	// published through GetMut copy-on-write before deferred materialization.
	v1 := core.MaterializedSessionEmpty(id)
	v1.AppliedEventOrdinal = 1
	v1.AppliedEventDigest = "d1"
	v1.Transcript = []*core.TranscriptItem{{StableID: "item-1", Position: 1}}
	v2 := core.MaterializedSessionEmpty(id)
	v2.AppliedEventOrdinal = 2
	v2.AppliedEventDigest = "d2"
	v2.Transcript = []*core.TranscriptItem{
		{StableID: "item-1", Position: 1},
		{StableID: "item-2", Position: 2},
	}
	feedWithOwner(state, func(owner *runtimeStateOwner) {
		owner.transcripts.GetMut(id).Publish(&v1, &core.ProjectionWindow{}, 20)
	})
	var captured browserProjectionCapture
	feedWithOwner(state, func(owner *runtimeStateOwner) {
		captured = captureBrowserProjectionLocked(owner, id)
	})
	if !captured.found || captured.key != (conversationProjectionKey{ordinal: 1, digest: "d1"}) {
		t.Fatalf("captured = %+v, want ordinal 1 digest d1", captured)
	}
	feedWithOwner(state, func(owner *runtimeStateOwner) {
		owner.transcripts.GetMut(id).Publish(&v2, &core.ProjectionWindow{}, 20)
	})
	materialized := captured.tail.Materialized()
	if materialized.AppliedEventOrdinal != 1 || materialized.AppliedEventDigest != "d1" ||
		len(materialized.Transcript) != 1 || materialized.Transcript[0].StableID != "item-1" {
		t.Fatalf("materialized captured tail mutated: ordinal=%d digest=%q len=%d",
			materialized.AppliedEventOrdinal, materialized.AppliedEventDigest, len(materialized.Transcript))
	}

	// Superseded warmup snapshots must not install behind a returned or active
	// one-shot projection while the owner tail is already newer, but matching
	// the floor or matching latest after a rollback installs and clears the floor.
	release4()
	releaseHigh()
	held[1]()
	v1Key := conversationProjectionKeyOf(&v1)
	v2Key := conversationProjectionKeyOf(&v2)
	rawV1 := client.WebBrowserTranscript{LatestSeq: 1, PresentationKey: "raw-1"}
	rawV2 := client.WebBrowserTranscript{LatestSeq: 2, PresentationKey: "raw-2"}
	gen5, release5 := state.acquireBrowserConversations()
	defer release5()
	if _, err := state.projectBrowserConversation(t.Context(), t.Context(), id); err != nil {
		t.Fatal(err)
	}
	state.installBrowserConversation(id, v1Key, rawV1, gen5)
	state.browser.With(func(b *browserState) {
		if got := b.transcripts.Borrow().GetShared(id); got != nil {
			t.Fatalf("stale warmup installed after newer one-shot: %+v", got)
		}
	})
	state.installBrowserConversation(id, v2Key, rawV2, gen5)
	state.browser.With(func(b *browserState) {
		got := b.transcripts.Borrow().GetShared(id)
		if got == nil || got.LatestSeq != 2 || b.oneShotFloor != nil {
			t.Fatalf("caught-up warmup = %+v, floor = %+v", got, b.oneShotFloor)
		}
	})
	release5()
	gen6, release6 := state.acquireBrowserConversations()
	defer release6()
	for i := range held {
		rel, err := permits.acquire(t.Context(), false)
		if err != nil {
			t.Fatal(err)
		}
		held[i] = rel
		defer rel()
	}
	rollbackCh := make(chan projResult, 1)
	go func() {
		tr, err := state.projectBrowserConversation(t.Context(), t.Context(), id)
		rollbackCh <- projResult{tr, err}
	}()
	waitForOneShots(1, 1)
	state.installBrowserConversation(id, v1Key, rawV1, gen6)
	state.browser.With(func(b *browserState) {
		if got := b.transcripts.Borrow().GetShared(id); got != nil {
			t.Fatalf("stale warmup installed during newer one-shot flight: %+v", got)
		}
	})
	feedWithOwner(state, func(owner *runtimeStateOwner) {
		owner.transcripts.GetMut(id).Publish(&v1, &core.ProjectionWindow{}, 20)
	})
	state.installBrowserConversation(id, v1Key, rawV1, gen6)
	rollbackRes := <-rollbackCh
	if rollbackRes.err != nil || rollbackRes.transcript == nil || rollbackRes.transcript.LatestSeq != 1 {
		t.Fatalf("rollback wakeup = (%+v, %v), want seq 1", rollbackRes.transcript, rollbackRes.err)
	}
	state.browser.With(func(b *browserState) {
		if b.oneShotFloor != nil {
			t.Fatalf("oneShotFloor retained after rollback install: %+v", b.oneShotFloor)
		}
	})

	// Equal-ordinal digest repairs follow owner capture order even when renders
	// finish in reverse or a later capture (A -> B -> A) joins an active flight.
	release6()
	repairA := core.MaterializedSessionEmpty(id)
	repairA.AppliedEventOrdinal = 5
	repairA.AppliedEventDigest = "a"
	repairB := core.MaterializedSessionEmpty(id)
	repairB.AppliedEventOrdinal = 5
	repairB.AppliedEventDigest = "b"
	afterRepair := core.MaterializedSessionEmpty(id)
	afterRepair.AppliedEventOrdinal = 6
	afterRepair.AppliedEventDigest = "c"
	keyA := conversationProjectionKeyOf(&repairA)
	keyB := conversationProjectionKeyOf(&repairB)
	fkA := browserOneShotKey{sessionID: id, key: keyA}
	fkB := browserOneShotKey{sessionID: id, key: keyB}
	rawA := client.WebBrowserTranscript{LatestSeq: 5, PresentationKey: "raw-a"}
	rawB := client.WebBrowserTranscript{LatestSeq: 5, PresentationKey: "raw-b"}

	gen7, release7 := state.acquireBrowserConversations()
	defer release7()
	feedWithOwner(state, func(owner *runtimeStateOwner) {
		owner.transcripts.GetMut(id).Publish(&repairA, &core.ProjectionWindow{}, 20)
	})
	resA := make(chan projResult, 1)
	go func() {
		tr, err := state.projectBrowserConversation(t.Context(), t.Context(), id)
		resA <- projResult{tr, err}
	}()
	waitForOneShots(1, 1)
	feedWithOwner(state, func(owner *runtimeStateOwner) {
		owner.transcripts.GetMut(id).Publish(&repairB, &core.ProjectionWindow{}, 20)
	})
	resB := make(chan projResult, 1)
	go func() {
		tr, err := state.projectBrowserConversation(t.Context(), t.Context(), id)
		resB <- projResult{tr, err}
	}()
	waitForOneShots(2, 2)
	state.browser.With(func(b *browserState) {
		b.finishOneShot(fkB, b.oneShots[fkB], rawB, nil)
		b.finishOneShot(fkA, b.oneShots[fkA], rawA, nil)
	})
	<-resB
	<-resA
	feedWithOwner(state, func(owner *runtimeStateOwner) {
		owner.transcripts.GetMut(id).Publish(&afterRepair, &core.ProjectionWindow{}, 20)
	})
	if !state.installBrowserConversation(id, keyA, rawA, gen7) {
		t.Fatal("rejected warmup A did not request a retry")
	}
	state.browser.With(func(b *browserState) {
		if got := b.transcripts.Borrow().GetShared(id); got != nil {
			t.Fatalf("pre-repair warmup A overwrote post-repair floor B: %+v", got)
		}
	})
	if state.installBrowserConversation(id, keyB, rawB, gen7) {
		t.Fatal("accepted warmup B requested a retry")
	}
	state.browser.With(func(b *browserState) {
		if got := b.transcripts.Borrow().GetShared(id); got == nil || b.oneShotFloor != nil {
			t.Fatalf("post-repair warmup B = %+v, floor = %+v", got, b.oneShotFloor)
		}
	})
	release7()

	gen8, release8 := state.acquireBrowserConversations()
	defer release8()
	feedWithOwner(state, func(owner *runtimeStateOwner) {
		owner.transcripts.GetMut(id).Publish(&repairA, &core.ProjectionWindow{}, 20)
	})
	resA1 := make(chan projResult, 1)
	go func() {
		tr, err := state.projectBrowserConversation(t.Context(), t.Context(), id)
		resA1 <- projResult{tr, err}
	}()
	waitForOneShots(1, 1)
	feedWithOwner(state, func(owner *runtimeStateOwner) {
		owner.transcripts.GetMut(id).Publish(&repairB, &core.ProjectionWindow{}, 20)
	})
	resB2 := make(chan projResult, 1)
	go func() {
		tr, err := state.projectBrowserConversation(t.Context(), t.Context(), id)
		resB2 <- projResult{tr, err}
	}()
	waitForOneShots(2, 2)
	feedWithOwner(state, func(owner *runtimeStateOwner) {
		owner.transcripts.GetMut(id).Publish(&repairA, &core.ProjectionWindow{}, 20)
	})
	resA2 := make(chan projResult, 1)
	go func() {
		tr, err := state.projectBrowserConversation(t.Context(), t.Context(), id)
		resA2 <- projResult{tr, err}
	}()
	waitForOneShots(2, 3)
	state.browser.With(func(b *browserState) {
		b.finishOneShot(fkA, b.oneShots[fkA], rawA, nil)
		b.finishOneShot(fkB, b.oneShots[fkB], rawB, nil)
	})
	<-resA1
	<-resA2
	<-resB2
	feedWithOwner(state, func(owner *runtimeStateOwner) {
		owner.transcripts.GetMut(id).Publish(&afterRepair, &core.ProjectionWindow{}, 20)
	})
	state.installBrowserConversation(id, keyB, rawB, gen8)
	state.browser.With(func(b *browserState) {
		if got := b.transcripts.Borrow().GetShared(id); got != nil {
			t.Fatalf("superseded warmup B installed after A -> B -> A rejoin: %+v", got)
		}
	})
	state.installBrowserConversation(id, keyA, rawA, gen8)
	state.browser.With(func(b *browserState) {
		if got := b.transcripts.Borrow().GetShared(id); got == nil || b.oneShotFloor != nil {
			t.Fatalf("latest warmup A = %+v, floor = %+v", got, b.oneShotFloor)
		}
	})
	waitForGateQueues(0, 0)
}

// The terminal draft route mints keys from the daemon's resolved environment.
func TestDraftCapabilityKeysResolveDaemonEnvironment(t *testing.T) {
	if isolateRuntimeFeedTest(t, feedTestModule) {
		return
	}
	t.Setenv("MJ_DRAFT_GATEWAY_KEY", "daemon-secret")
	home := filepath.Join(t.TempDir(), "opencode")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "opencode.json"), []byte(`{"provider":{"custom":{"env":["MJ_DRAFT_GATEWAY_KEY"]}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	config := core.DefaultConfig()
	profile := core.NewHarnessProfile(core.HarnessKindOpenCode, home)
	profile.InheritProviderKey()
	config.Profiles["draft"] = profile
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	_, draft := client.DraftOpen(&config)
	projected, err := client.ConfigFromDraft(draft)
	if err != nil {
		t.Fatal(err)
	}
	if projected.Profiles["draft"].CapabilitiesKey("draft") == profile.CapabilitiesKey("draft") {
		t.Fatal("draft unexpectedly inherited daemon environment")
	}
	raw, err := json.Marshal(draft)
	if err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateWith(t, controller.Controller{Config: config, State: core.NewStateState()})
	var calls atomic.Int64
	catalog := profilecatalog.NewProfileCatalogWithProbe(profilecatalog.CountingProbe(&calls))
	if !state.profileCatalog.Set(catalog) {
		t.Fatal("profile catalog already installed")
	}
	held := weak.Make(state)
	catalog.SetPublisher(func() {
		if live := held.Value(); live != nil {
			live.publishRevision()
		}
	})
	var replica wiretypes.RuntimeReplica
	feedApply(t, &replica, feedMustChanges(t, state, nil, false))
	metadata := &replica.Projection.Metadata
	view := core.ProfileCapabilitiesView{Snapshot: metadata.ProfileCapabilities.Get(), Config: metadata.Config.Get(), Keys: metadata.ProfileCapabilityKeys}
	if view.Options(nil, nil) != nil {
		t.Fatal("unsynced catalog should be pending")
	}
	cursor := feedCursor(&replica)
	api := startTestDashboardHTTPAPI(t, state)
	defer api.Stop(t)
	// A draft that is not an object is a client error, never a panic.
	for invalid, status := range map[string]int{"[]": 400, "null": 422} {
		_, err := api.HTTP.DraftProfileCapabilities(t.Context(), json.RawMessage(invalid))
		requireHTTPStatus(t, err, status)
	}
	// A hand edit that breaks config.toml leaves the daemon on its last good
	// configuration; a draft without hidden values still resolves.
	if err := os.WriteFile(core.ConfigPath(), []byte("profiles = [unterminated"), 0o600); err != nil {
		t.Fatal(err)
	}
	response, err := api.HTTP.DraftProfileCapabilities(t.Context(), raw)
	if err != nil {
		t.Fatal(err)
	}
	key := response.Keys["draft"]
	if key != profile.CapabilitiesKey("draft") {
		t.Fatalf("key %q did not match daemon config", key)
	}
	if _, ok := catalog.Snapshot().Get().Profiles[key]; !ok {
		t.Fatalf("returned key %q did not find catalog entry", key)
	}
	if _, err := catalog.OptionsFor(t.Context(), &config, "draft", profilecatalog.ModelSelectionKey{}); err != nil {
		t.Fatal(err)
	}
	feedApply(t, &replica, feedMustChanges(t, state, cursor, false))
	metadata = &replica.Projection.Metadata
	view = core.ProfileCapabilitiesView{Snapshot: metadata.ProfileCapabilities.Get(), Config: metadata.Config.Get(), Keys: metadata.ProfileCapabilityKeys}
	if view.Options(nil, nil) == nil {
		t.Fatal("catalog catch-up did not fill captured config keys")
	}
}

// The worker's word is the only thing that ends the window: the daemon keeps
// no timer for it.
func TestTheRowFollowsTheWorkersImminentTurn(t *testing.T) {
	isolateTestStore(t)
	state := testRuntimeState(t)
	record := runtimeTestSession("session-1", core.DefaultWorkspaceID, core.SessionStateRunning)
	insertTestSession(state, record)
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		owner.installRelaySessions(map[string]struct{}{record.ID: {}})
		return struct{}{}
	})
	for _, imminent := range []bool{true, false} {
		view := readyStartupView()
		live := view.Snapshot.Operational.Mut()
		live.Goal = core.GoalState{Known: true, Execution: &core.GoalExecution{Status: "idle"}}
		live.TurnImminent = imminent
		if err := state.publishSession(t.Context(), record.ID, view); err != nil {
			t.Fatal(err)
		}
		current, err := state.runtimePublication()
		if err != nil {
			t.Fatal(err)
		}
		if verdict := current.Verdicts.GetShared(record.ID); verdict == nil || verdict.OwnIdle == imminent || verdict.SubtreeIdle == imminent {
			t.Fatalf("imminent %v: %+v", imminent, verdict)
		}
	}
}

func TestFailedRetainPreservesMessageDependencies(t *testing.T) {
	if isolateRuntimeFeedTest(t, feedTestModule) {
		return
	}
	const sender = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const recipient = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	state := testRuntimeState(t)
	cpu, receiver := async.NewWatch(core.SnapshotMap[string, wiretypes.SessionCpuView]{})
	state.sessionManager.SessionCPU = receiver
	insertTestSession(state, runtimeTestSession(sender, "workspace", core.SessionStateRunning))
	record := runtimeTestSession(recipient, "workspace", core.SessionStateRunning)
	record.Title = "Original"
	insertTestSession(state, record)
	tail := messageTailForTest(sender, `{"session_id":"`+recipient+`"}`)
	check := func() {
		t.Helper()
		feedWithOwner(state, func(owner *runtimeStateOwner) { owner.transcripts.Insert(sender, tail) })
		full, err := state.runtimePublication()
		if err != nil {
			t.Fatal(err)
		}
		got := full.Transcripts.Index(sender).Materialized()
		if summary := got.Transcript[0].Body.(core.TranscriptBodyTool).Presentation.Summary; summary != "mj_send_message "+record.Title {
			t.Fatalf("summary = %q, want recipient %q", summary, record.Title)
		}
	}
	check()

	// Dropping the tail would forget the recipient, but encoding the delta fails.
	feedWithOwner(state, func(owner *runtimeStateOwner) { owner.transcripts.Remove(sender) })
	bad := cpu.Borrow()
	bad.Insert(sender, wiretypes.SessionCpuView{State: -1})
	previous := cpu.SendReplace(bad)
	if _, err := state.captureRuntime(); err == nil || !strings.Contains(err.Error(), "unknown session CPU view state") {
		t.Fatalf("expected retain to fail encoding the CPU delta, got %v", err)
	}
	cpu.SendReplace(previous)
	record.Title = "Renamed"
	insertTestSession(state, record)
	check()
}

func messageTailForTest(sender, input string) wiretypes.SessionTail {
	call := core.OpaqueToolCallFromValue(json.RawMessage(`{"toolCallId":"send","title":"mj-agents.send_message","status":"completed","rawInput":` + input + `,"rawOutput":{"status":"accepted","via":"mailbox"}}`))
	presentation := &core.ToolCallPresentation{Summary: "mj_send_message recorded", SummaryVersion: 18, SourceKind: core.ToolSummarySourceKindRawInput}
	m := core.MaterializedSessionEmpty(sender)
	m.Transcript = []*core.TranscriptItem{{StableID: "tool:send", Position: 1, Body: core.TranscriptBodyTool{Call: call, Presentation: presentation}}}
	return wiretypes.SessionTailOf(&m, &core.ProjectionWindow{}, 1)
}

func publishMessageTails(history *runtimeHistory, raw wiretypes.RuntimeProjection) {
	full := raw
	history.messageDeps = history.nameMessages(&full)
	history.full = full
	history.lastInputs = &runtimeCaptureInputs{}
	history.lastInputs.capture.full = raw
}

func TestMessageNamesPreserveShortIDsWithinRecipientLimits(t *testing.T) {
	const first = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	const second = "cccccccccccccccccccccccccccccccc"
	var raw wiretypes.RuntimeProjection
	for _, id := range []string{first, second} {
		record := feedRecord(id, core.SessionStateRunning)
		record.Title = strings.Repeat("界", 90)
		raw.Records.Insert(id, record)
	}
	raw.Transcripts.Insert("single", messageTailForTest("single", `{"session_id":"bbbbbbbb"}`))
	raw.Transcripts.Insert("batch", messageTailForTest("batch", `{"session_ids":["bbbbbbbb","cccccccc"]}`))
	var history runtimeHistory
	publishMessageTails(&history, raw)
	check := func(sender, want string) {
		t.Helper()
		item := history.full.Transcripts.Index(sender).Materialized().Transcript[0]
		if got := item.Body.(core.TranscriptBodyTool).Presentation.Summary; got != "mj_send_message "+want {
			t.Errorf("%s summary = %q, want recipient %q", sender, got, want)
		}
	}
	check("single", strings.Repeat("界", 52)+"… · bbbbbbbb")
	short := strings.Repeat("界", 36) + "… · "
	check("batch", short+"bbbbbbbb, "+short+"cccccccc")

	// A batch cut would leave only part of the token, defeating detection.
	for _, id := range []string{first, second} {
		record := feedRecord(id, core.SessionStateRunning)
		record.Title = "Review ghp_123456789012345678901234567890123456"
		raw.Records.Insert(id, record)
	}
	publishMessageTails(&history, raw)
	check("batch", "recorded")
}

func TestMessageNamesScreenTitlesBeforeReservingShortIDs(t *testing.T) {
	// This synthetic JWT's third segment starts at character 75. The
	// 80-character screen sees it only before reserving the 11-character ID.
	const recipient = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	const peer = "cccccccccccccccccccccccccccccccc"
	secret := "eyJ.eyJ" + strings.Repeat("A", 66) + ".test"
	var raw wiretypes.RuntimeProjection
	add := func(id, title string) {
		record := feedRecord(id, core.SessionStateRunning)
		record.Title = title
		raw.Records.Insert(id, record)
	}
	add(recipient, secret)
	add("dddddddddddddddddddddddddddddddd", "東京")
	raw.Transcripts.Insert("single", messageTailForTest("single", `{"session_id":"bbbbbbbb"}`))
	raw.Transcripts.Insert("batch", messageTailForTest("batch", `{"session_ids":["bbbbbbbb","cccccccc"]}`))
	raw.Transcripts.Insert("mixed", messageTailForTest("mixed", `{"session_ids":["bbbbbbbb","dddddddd"]}`))

	var history runtimeHistory
	check := func() {
		t.Helper()
		publishMessageTails(&history, raw)
		for sender, want := range map[string]string{
			"single": "recorded",
			"batch":  "recorded",
			"mixed":  "bbbbbbbb, 東京",
		} {
			item := history.full.Transcripts.Index(sender).Materialized().Transcript[0]
			if got := item.Body.(core.TranscriptBodyTool).Presentation.Summary; got != "mj_send_message "+want {
				t.Errorf("%s summary = %q, want recipient %q", sender, got, want)
			}
		}
	}
	check()
	add(peer, secret)
	check()
	raw.Records.Remove(peer)
	check()
}

func TestMessageNamesInvalidateOnlyDependentTails(t *testing.T) {
	const first = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	const second = "cccccccccccccccccccccccccccccccc"
	const collision = "bbbbbbbbcccccccccccccccccccccccc"
	const unrelated = "dddddddddddddddddddddddddddddddd"
	var raw wiretypes.RuntimeProjection
	var history runtimeHistory
	title := func(id, name string) {
		record := feedRecord(id, core.SessionStateRunning)
		record.Title = name
		raw.Records.Insert(id, record)
	}
	title(first, "First")
	title(second, "Second")
	raw.Transcripts.Insert("sender", messageTailForTest("sender", `{"session_id":"BBBBBBBB"}`))
	raw.Transcripts.Insert("other", messageTailForTest("other", `{"session_id":"`+second+`"}`))
	publish := func() { publishMessageTails(&history, raw) }
	publish()
	other := history.full.Transcripts.Index("other")
	sender := history.full.Transcripts.Index("sender")
	check := func(want string, reuse bool) {
		t.Helper()
		publish()
		if history.full.Transcripts.Index("other") != other {
			t.Error("replaced unrelated sender tail")
		}
		got := history.full.Transcripts.Index("sender")
		item := got.Materialized().Transcript[0]
		if reuse && (got != sender || item != sender.Materialized().Transcript[0]) {
			t.Error("unrelated change replaced the published tail or send row")
		}
		if summary := item.Body.(core.TranscriptBodyTool).Presentation.Summary; summary != "mj_send_message "+want {
			t.Errorf("summary = %q, want recipient %q", summary, want)
		}
	}
	title(unrelated, "New")
	check("First", true)
	title(unrelated, "Renamed")
	check("First", true)
	raw.Records.Remove(unrelated)
	check("First", true)

	// A peer can change the displayed name of an unchanged recipient.
	title(unrelated, "First")
	disambiguated := "First · " + core.ShortID(first)
	check(disambiguated, false)
	title(unrelated, "Different")
	check("First", false)
	title(unrelated, "First")
	check(disambiguated, false)
	raw.Subagents.Insert(unrelated, core.SubagentMetadata{ParentSessionID: first, Kind: core.SubagentKindWorker})
	check("First", false)
	raw.Subagents.Remove(unrelated)
	check(disambiguated, false)
	raw.Records.Remove(unrelated)
	check("First", false)

	// Ambiguous and hidden recipients must remain dependencies.
	title(collision, "Collision")
	check("recorded", false)
	raw.Subagents.Insert(collision, core.SubagentMetadata{Kind: core.SubagentKindReviewer})
	check("First", false)
	raw.Subagents.Remove(collision)
	check("recorded", false)
	raw.Records.Remove(collision)
	check("First", false)

	// One publication changes both the input and the recipient.
	title(first, "Renamed")
	raw.Transcripts.Insert("sender", messageTailForTest("sender", `{"session_ids":["cccccccc","bbbbbbbb"]}`))
	check("Second, Renamed", false)
	raw.Transcripts.Remove("sender")
	publish()
	if history.full.Transcripts.ContainsKey("sender") || history.messageDeps.ContainsKey("sender") {
		t.Error("kept an evicted tail or its dependencies")
	}
	raw.Transcripts.Insert("other", *tailAt(2))
	publish()
	if history.messageDeps.Len() != 0 {
		t.Error("kept dependencies after the last send left the tail")
	}
}

func TestMessageNamesReuseUnchangedRows(t *testing.T) {
	const first = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	const second = "cccccccccccccccccccccccccccccccc"
	send := func(id, stable string, pos uint64) *core.TranscriptItem {
		tail := messageTailForTest("sender", `{"session_id":"`+id+`"}`)
		row := *tail.Materialized().Transcript[0]
		row.StableID, row.Position = stable, pos
		return &row
	}
	stream := func(text string) *core.TranscriptItem {
		return &core.TranscriptItem{StableID: "agent", Position: 3, Body: core.TranscriptBodyAgent{
			Streaming: true, Chunks: []json.RawMessage{json.RawMessage(`{"content":{"type":"text","text":"` + text + `"}}`)},
		}}
	}
	for _, change := range []string{"stream", "queue", "rename", "replace", "remove"} {
		t.Run(change, func(t *testing.T) {
			var raw wiretypes.RuntimeProjection
			var history runtimeHistory
			title := func(id, name string) {
				record := feedRecord(id, core.SessionStateRunning)
				record.Title = name
				raw.Records.Insert(id, record)
			}
			title(first, "First")
			title(second, "Second")
			m := core.MaterializedSessionEmpty("sender")
			m.Transcript = []*core.TranscriptItem{send(first, "tool:1", 1), send(second, "tool:2", 2), stream("a")}
			publish := func() *wiretypes.SessionTail {
				publishMessageTails(&history, raw)
				return history.full.Transcripts.Index("sender")
			}
			raw.Transcripts.Insert("sender", wiretypes.SessionTailOf(&m, &core.ProjectionWindow{}, 3))
			before := publish().Materialized().Transcript
			deps := history.messageDeps
			for i, name := range []string{"First", "Second"} {
				if before[i] == m.Transcript[i] || before[i].Body.(core.TranscriptBodyTool).Presentation.Summary != "mj_send_message "+name {
					t.Fatalf("send %d did not resolve to %s", i, name)
				}
			}
			switch change {
			case "stream":
				m.Transcript[2] = stream("ab")
				m.AppliedEventOrdinal++
			case "queue":
				m.QueuedPrompts = []core.MaterializedQueuedPrompt{{CommandID: "queued"}}
			case "rename":
				title(first, "Renamed")
			case "replace":
				m.Transcript[0] = send(second, "tool:1", 1)
			case "remove":
				m.Transcript = m.Transcript[1:]
			}
			if change != "rename" {
				raw.Transcripts.Insert("sender", wiretypes.SessionTailOf(&m, &core.ProjectionWindow{}, 3))
			}
			tail := publish()
			got := tail.Materialized()
			rows := got.Transcript
			if len(rows) != len(m.Transcript) || rows[len(rows)-1] != m.Transcript[len(m.Transcript)-1] {
				t.Fatal("lost transcript update")
			}
			if got.AppliedEventOrdinal != m.AppliedEventOrdinal || !reflect.DeepEqual(got.QueuedPrompts, m.QueuedPrompts) {
				t.Fatal("lost header update")
			}
			if rows[len(rows)-2] != before[1] {
				t.Error("replaced unchanged second send")
			}
			switch change {
			case "stream", "queue":
				// Each lookup records the requested ID in a new dependency entry.
				if history.messageDeps != deps {
					t.Error("repeated recipient lookup for unchanged sends")
				}
				if rows[0] != before[0] {
					t.Error("replaced unchanged first send")
				}
			case "rename":
				if rows[0] == before[0] || rows[0].Body.(core.TranscriptBodyTool).Presentation.Summary != "mj_send_message Renamed" {
					t.Error("did not refresh renamed recipient")
				}
			case "replace", "remove":
				if rows[0].Body.(core.TranscriptBodyTool).Presentation.Summary != "mj_send_message Second" {
					t.Error("retained obsolete recipient")
				}
				title(first, "Former")
				if publish() != tail {
					t.Error("former recipient still invalidated tail")
				}
			}
		})
	}
}

func TestStagingWarningSurvivesNoticeEvictionAndClears(t *testing.T) {
	const child = "MJ_TEST_STAGING_WARNING_FEED"
	if _, ok := os.LookupEnv(child); !ok {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(feedTestModule, t.Name())).Env(child, "1").IsolatedStore(t.TempDir()))
		return
	}
	state := testRuntimeState(t)
	const path = "private-staging-directory"
	state.publishStagingWarning(path, nil)
	for range pushSurfaceNoticeRetainedNotices + 1 {
		state.pushNotice("", "background")
	}
	french := l10n.For("fr")
	initial := feedMustChanges(t, state, nil, false)
	english := initial.Projection.Metadata.StagingWarning
	translated := initial.In(french).Projection.Metadata.StagingWarning
	if !strings.Contains(english, path) || !strings.Contains(translated, path) || translated == english {
		t.Fatalf("warning after notice eviction: English %q, French %q", english, translated)
	}
	views, err := state.browserViews(nil)
	if err != nil {
		t.Fatal(err)
	}
	public, err := json.Marshal(views.Current)
	if err != nil {
		t.Fatal(err)
	}
	if !views.Current.HasStagingWarning || strings.Contains(string(public), path) {
		t.Fatal("browser projection must expose only the presence of the warning")
	}
	state.publishStagingWarning(path+"-next", nil)
	changed := feedMustChanges(t, state, &initial.Cursor, false).In(french)
	if changed.Changes == nil || changed.Changes.Metadata == nil || changed.Changes.Metadata.StagingWarning != strings.Replace(translated, path, path+"-next", 1) {
		t.Fatal("missing translated warning delta")
	}
	state.publishStagingWarning("", nil)
	cleared := feedMustChanges(t, state, &changed.Cursor, false).In(french)
	if cleared.Changes == nil || cleared.Changes.Metadata == nil || cleared.Changes.Metadata.StagingWarning != "" {
		t.Fatal("missing warning clear delta")
	}
	views, err = state.browserViews(nil)
	if err != nil {
		t.Fatal(err)
	}
	if views.Current.HasStagingWarning {
		t.Fatal("browser retained cleared warning")
	}
}

func TestMetadataSizeCacheSharedFields(t *testing.T) {
	var c metadataSizeCache
	var d wiretypes.RuntimeDelta
	check := func() {
		t.Helper()
		data, err := core.SerdeJSON(d)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := c.deltaSize(d); err != nil || n != len(data) {
			t.Fatalf("size=%d err=%v want %d", n, err, len(data))
		}
	}
	check()
	m := &wiretypes.RuntimeMetadata{}
	d.Metadata = m
	check()
	m.Config = core.NewSharedSnapshot(core.DefaultConfig())
	m.Quotas = core.NewSharedSnapshot(wiretypes.QuotaSnapshot{Probing: wiretypes.SortedStringSet{"test": {}}})
	m.Storage = core.NewSharedSnapshot([]core.TargetStorageView{{}})
	m.HostCapacities = core.NewSharedSnapshot([]wiretypes.RuntimeHostCapacity{{}})
	m.ContainerCapacities = core.NewSharedSnapshot(map[string]wiretypes.RuntimeContainerCapacity{"a": {}})
	m.ProfileCapabilities = core.NewSharedSnapshot(core.ProfileCapabilitiesSnapshot{Profiles: map[string]core.ProfileCapabilities{"p": {}}})
	m.Availability = core.NewSharedSnapshot(wiretypes.RuntimeAvailability{MachinesWithoutRuntime: map[string]string{"a": "b"}})
	m.LaunchRecency = core.NewSharedSnapshot([]wiretypes.LaunchRecency{{BundleID: "abc<&"}})
	check()
	m.ContainerSizes.Insert("x", core.HostContainerSize{Cpus: 2})
	m.MountHistory.Insert("x", []string{"not serialized"})
	check()
	check()
	m.ContainerSizes.Remove("x")
	m.Storage = core.NewSharedSnapshot([]core.TargetStorageView(nil))
	check()
	m.ContainerSizes.Insert("y", core.HostContainerSize{Cpus: 4})
	check()
}
