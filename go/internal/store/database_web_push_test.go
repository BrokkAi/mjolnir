// Port of the tests in mj-store/src/database/web_push.rs.

package store

import (
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func pushTestSubscription() Subscription {
	return Subscription{
		Endpoint: "https://push.example.com/device",
		Keys:     SubscriptionKeys{P256dh: "key", Auth: "auth"},
	}
}

func pushTestRuntime(away bool) wiretypes.RuntimeProjection {
	var runtime wiretypes.RuntimeProjection
	runtime.Metadata.OperatorPresence.Away = away
	cards := core.NewSnapshotMap[string, wiretypes.NotificationCard]()
	runtime.Metadata.NotificationCards = &cards
	runtime.Revision = 40
	return runtime
}

func pushTestShow(runtime *wiretypes.RuntimeProjection, sessionID string, entries []core.NotificationStackEntry) {
	runtime.Metadata.NotificationCards.Insert(sessionID, wiretypes.NotificationCard{
		SinceMs: 0,
		Badge:   core.NotificationKindNeedsInput,
		Entries: entries,
	})
}

func pushTestCompletion(ordinal uint64, message core.EntryMessage) core.NotificationStackEntry {
	return core.NotificationStackEntry{
		CompletedAtMs:    0,
		CompletedOrdinal: ordinal,
		Kind:             core.NotificationKindNeedsInput,
		Message:          message,
	}
}

func pushTestDecisions(runtime *wiretypes.RuntimeProjection, ids ...string) {
	runtime.DecisionCards.Clear()
	for _, id := range ids {
		runtime.DecisionCards.Insert(id, core.DecisionCard{DecisionID: id, SessionID: id, Headline: "Choose"})
	}
}

func pushTestResult(t *testing.T, db *Connection, delivery *PushDelivery, status *uint16, retryAt int64) {
	t.Helper()
	if err := applyPushResultWith(db, delivery.Subscription, delivery.Enrollment, delivery.Identity, status, retryAt, nil); err != nil {
		t.Fatal(err)
	}
}

func pushTestStatus(status uint16) *uint16 { return &status }

func pushTestClaim(t *testing.T, db *Connection, runtime *wiretypes.RuntimeProjection, now int64) []PushDelivery {
	t.Helper()
	due, _, err := pushReconcileWith(db, runtime, now, true)
	if err != nil {
		t.Fatal(err)
	}
	return due
}

func pushTestAddMessage(transcript *core.MaterializedSession, id string, ordinal uint64, text string) {
	chunk, _ := json.Marshal(map[string]any{"content": map[string]any{"type": "text", "text": text}})
	latest := ordinal
	transcript.Transcript = append(transcript.Transcript, &core.TranscriptItem{
		StableID:                  id,
		Position:                  ordinal,
		LatestContentEventOrdinal: &latest,
		CreatedAtMs:               int64(ordinal),
		LastChangedAtMs:           int64(ordinal),
		Body: core.TranscriptBodyAgent{
			Chunks:    []json.RawMessage{chunk},
			Streaming: false,
		},
	})
}

func pushTestFinishedTurn(start, completed uint64) core.MaterializedTurnOutcome {
	accepted, position := start, start
	return core.MaterializedTurnOutcome{
		CommandID:         fmt.Sprintf("turn-%d", completed),
		AcceptedOrdinal:   &accepted,
		TurnStartPosition: &position,
		CompletedOrdinal:  completed,
		CompletedAtMs:     int64(completed),
		Outcome:           core.TurnOutcomeKindCompleted{StopReason: "EndTurn"},
	}
}

func pushTestSaveTurnHistory(t *testing.T, db *Connection, sessionID string, turn *core.MaterializedTurnOutcome) {
	t.Helper()
	body, err := serializeTurnOutcome(turn)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO session_turn_usage(session_id,command_id,completed_ordinal,turn_start_position,body)
             VALUES(?1,?2,?3,?4,?5)`, sessionID, turn.CommandID, turn.CompletedOrdinal, turn.TurnStartPosition, body); err != nil {
		t.Fatal(err)
	}
}

func pushTestOpen(t *testing.T, path string) *Connection {
	t.Helper()
	db, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func pushTestNotice(t *testing.T, delivery *PushDelivery) Notice {
	t.Helper()
	var notice Notice
	if err := json.Unmarshal([]byte(delivery.Payload), &notice); err != nil {
		t.Fatal(err)
	}
	return notice
}

func pushTestAlerts(t *testing.T, db *Connection, after *uint64) (uint64, []wiretypes.AlertEvent) {
	t.Helper()
	high, events, err := alertEventsSinceWith(db, after)
	if err != nil {
		t.Fatal(err)
	}
	return high, events
}

func pushTestZero() *uint64 {
	zero := uint64(0)
	return &zero
}

func pushTestSaveSession(t *testing.T, path, id string) {
	t.Helper()
	record := session(id, "project")
	if err := SaveSessionTo(path, &record); err != nil {
		t.Fatal(err)
	}
}

func pushTestSaveMaterialized(t *testing.T, path string, transcript *core.MaterializedSession) {
	t.Helper()
	if err := SaveMaterializedSessionTo(path, transcript); err != nil {
		t.Fatal(err)
	}
}

// A completion without a message ID must read text only from its own turn.
func TestAlertIDLessEntryReadsOnlyItsOwnTurn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "push-test.sqlite3")
	db := pushTestOpen(t, path)
	if err := pushSubscribeWith(db, pushTestSubscription(), l10n.English); err != nil {
		t.Fatal(err)
	}
	pushTestSaveSession(t, path, "s")

	transcript := core.MaterializedSessionEmpty("s")
	transcript.AppliedEventOrdinal = 9
	transcript.AppliedEventDigest = fmt.Sprintf("%064x", 9)
	pushTestAddMessage(&transcript, "agent:previous", 4, "Earlier turn reply")
	finished := pushTestFinishedTurn(8, 9)
	transcript.LastTurnOutcome = &finished
	pushTestSaveMaterialized(t, path, &transcript)
	earlier := pushTestFinishedTurn(3, 5)
	pushTestSaveTurnHistory(t, db, "s", &earlier)

	runtime := pushTestRuntime(true)
	if due := pushTestClaim(t, db, &runtime, 0); len(due) != 0 { // Cutover.
		t.Fatalf("cutover admitted %d", len(due))
	}
	pushTestShow(&runtime, "s", []core.NotificationStackEntry{
		pushTestCompletion(5, core.EntryMessageNone{}),
		pushTestCompletion(9, core.EntryMessageNone{}),
	})
	if due := pushTestClaim(t, db, &runtime, 0); len(due) != 0 {
		t.Fatalf("Activity items admitted for phone delivery: %+v", due)
	}
	_, events := pushTestAlerts(t, db, pushTestZero())
	if len(events) != 2 || events[0].Text != "Earlier turn reply" || events[1].Text != "Needs your input" {
		t.Fatalf("alerts = %+v", events)
	}
}

func TestAlertLocatorSettlesOnceAcrossWorkingRestartAndReclassification(t *testing.T) {
	path := filepath.Join(t.TempDir(), "push-test.sqlite3")
	db, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := pushSubscribeWith(db, pushTestSubscription(), l10n.English); err != nil {
		t.Fatal(err)
	}
	runtime := pushTestRuntime(true)
	if due := pushTestClaim(t, db, &runtime, 0); len(due) != 0 { // Cutover.
		t.Fatalf("cutover admitted %d", len(due))
	}
	pushTestShow(&runtime, "s", []core.NotificationStackEntry{pushTestCompletion(10, core.EntryMessageLocating{})})
	runtime.Metadata.SessionAttention.Insert("child", core.SessionAttentionNeedsInput)
	if due := pushTestClaim(t, db, &runtime, 0); len(due) != 0 {
		t.Fatalf("a locator in flight admitted %d", len(due))
	}

	transcript := core.MaterializedSessionEmpty("s")
	pushTestAddMessage(&transcript, "agent:original", 9, "Keep the old format?")
	pushTestAddMessage(&transcript, "agent:latest", 20, "New unrelated reply")
	window := core.ProjectionWindowOf(&transcript)
	runtime.Transcripts.Insert("s", wiretypes.SessionTailOf(&transcript, &window, 10))
	entry := pushTestCompletion(10, core.EntryMessageFound{Value: "agent:original"})
	pushTestShow(&runtime, "s", []core.NotificationStackEntry{entry})
	if due := pushTestClaim(t, db, &runtime, 0); len(due) != 0 {
		t.Fatalf("a prose question admitted for phone delivery: %+v", due)
	}
	high, events := pushTestAlerts(t, db, pushTestZero())
	if len(events) != 1 || events[0].Destination != "s" || events[0].Text != "Keep the old format?" || events[0].Sequence != high {
		t.Fatalf("alerts = %+v (high %d)", events, high)
	}

	runtime.Metadata.SessionAttention.Insert("s", core.SessionAttentionWorking)
	runtime.Metadata.NotificationCards.Clear()
	if due := pushTestClaim(t, db, &runtime, 0); len(due) != 0 {
		t.Fatalf("working admitted %d", len(due))
	}
	runtime.Metadata.SessionAttention.Insert("s", core.SessionAttentionNeedsInput)
	pushTestShow(&runtime, "s", []core.NotificationStackEntry{entry})
	if due := pushTestClaim(t, db, &runtime, 0); len(due) != 0 {
		t.Fatalf("a settled locator admitted %d again", len(due))
	}

	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = pushTestOpen(t, path)
	if err := pushRecoverWith(db); err != nil {
		t.Fatal(err)
	}
	entry.Kind = core.NotificationKindImportant
	pushTestShow(&runtime, "s", []core.NotificationStackEntry{entry})
	if due := pushTestClaim(t, db, &runtime, 0); len(due) != 0 {
		t.Fatalf("reclassification admitted %d", len(due))
	}
	if _, events := pushTestAlerts(t, db, pushTestZero()); len(events) != 1 {
		t.Fatalf("alerts = %d", len(events))
	}
	if _, events := pushTestAlerts(t, db, nil); len(events) != 0 {
		t.Fatalf("alerts after the frontier = %d", len(events))
	}
	if _, events := pushTestAlerts(t, db, &high); len(events) != 0 {
		t.Fatalf("alerts after %d = %d", high, len(events))
	}
}

func TestPromotedQuestionPushUsesTheCardOwnerMutePreference(t *testing.T) {
	for _, c := range []struct {
		parentMuted, childMuted bool
		owner                   string
		expectAlert             bool
	}{
		{false, true, "parent", true},
		{true, true, "parent", false},
		{false, false, "child", true},
	} {
		db := pushTestOpen(t, filepath.Join(t.TempDir(), "push.sqlite3"))
		if err := pushSubscribeWith(db, pushTestSubscription(), l10n.English); err != nil {
			t.Fatal(err)
		}
		runtime := pushTestRuntime(true)
		if due := pushTestClaim(t, db, &runtime, 0); len(due) != 0 {
			t.Fatalf("cutover admitted %d", len(due))
		}
		for _, member := range []struct {
			id    string
			muted bool
		}{{"parent", c.parentMuted}, {"child", c.childMuted}} {
			record := session(member.id, "project")
			record.NotificationsIgnored = member.muted
			runtime.Records.Insert(member.id, record)
		}
		pushTestShow(&runtime, c.owner, nil)
		card := runtime.Metadata.NotificationCards.GetMut(c.owner)
		holder := "child"
		card.Holder = &holder
		card.Form = &wiretypes.CardForm{
			Source:     wiretypes.CardFormSourceElicitation,
			RaisedAtMs: 1,
			RequestID:  "approval",
			Message:    "Approve?",
		}
		due := pushTestClaim(t, db, &runtime, 1)
		if len(due) != 1 {
			t.Fatalf("%+v: due = %d, want 1", c, len(due))
		}
		notice := pushTestNotice(t, &due[0])
		if notice.SessionID == nil || *notice.SessionID != c.owner {
			t.Fatalf("%+v: notice session = %v, want %s", c, notice.SessionID, c.owner)
		}
		if notice.URL != "/#conversation/child" {
			t.Fatalf("%+v: url = %s", c, notice.URL)
		}
		_, events := pushTestAlerts(t, db, pushTestZero())
		expectedAlerts := 0
		if c.expectAlert {
			expectedAlerts = 1
		}
		if len(events) != expectedAlerts {
			t.Fatalf("%+v: alerts = %d, want %d", c, len(events), expectedAlerts)
		}
		if c.expectAlert && events[0].Destination != "child" {
			t.Fatalf("%+v: alert destination = %s", c, events[0].Destination)
		}
	}
}

func TestAlertDecisionIsIndependentOfPresenceDevicesAndReusedFormIDs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "alerts.sqlite3")
	db, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	runtime := pushTestRuntime(false)
	if due := pushTestClaim(t, db, &runtime, 0); len(due) != 0 {
		t.Fatalf("cutover admitted %d", len(due))
	}
	parent := session("parent", "project")
	title := "Branch review"
	parent.SessionTitleOverride = &title
	runtime.Records.Insert("parent", parent)
	pushTestShow(&runtime, "parent", nil)
	card := runtime.Metadata.NotificationCards.GetMut("parent")
	holderID := "child"
	card.Holder = &holderID
	card.Form = &wiretypes.CardForm{
		Source:     wiretypes.CardFormSourceElicitation,
		RaisedAtMs: 1,
		RequestID:  "elicitation-1",
		Message:    "Which branch?",
	}
	holder := session("child", "project")
	holder.NotificationsIgnored = true
	runtime.Records.Insert("child", holder)
	if due := pushTestClaim(t, db, &runtime, 1); len(due) != 0 {
		t.Fatalf("no device admitted %d", len(due))
	}
	high, events := pushTestAlerts(t, db, pushTestZero())
	if len(events) != 1 || events[0].Destination != "child" || events[0].Text != "Which branch?" || events[0].SessionTitle != "Branch review" {
		t.Fatalf("alerts = %+v", events)
	}
	removed, ok := runtime.Metadata.NotificationCards.Remove("parent")
	if !ok {
		t.Fatal("the parent card is missing")
	}
	pushTestClaim(t, db, &runtime, 2)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = pushTestOpen(t, path)
	runtime.Metadata.NotificationCards.Insert("parent", removed)
	pushTestClaim(t, db, &runtime, 3)
	if again, _ := pushTestAlerts(t, db, pushTestZero()); again != high {
		t.Fatalf("one live form remains one identity across a restart: %d != %d", again, high)
	}
	runtime.Metadata.NotificationCards.GetMut("parent").Form.RaisedAtMs = 4
	pushTestClaim(t, db, &runtime, 4)
	pushTestClaim(t, db, &runtime, 5)
	newHigh, events := pushTestAlerts(t, db, &high)
	if newHigh <= high {
		t.Fatalf("frontier did not advance: %d", newHigh)
	}
	if len(events) != 1 {
		t.Fatalf("a new incarnation of elicitation-1 alerts exactly once: %d", len(events))
	}
	pushTestSaveSession(t, path, "parent")
	if _, err := db.Exec("DELETE FROM sessions WHERE session_id='parent'"); err != nil {
		t.Fatal(err)
	}
	afterDestroy, remaining := pushTestAlerts(t, db, pushTestZero())
	if afterDestroy != newHigh {
		t.Fatalf("sqlite_sequence preserves the durable frontier after deleting the last event: %d", afterDestroy)
	}
	if len(remaining) != 0 {
		t.Fatal("destroyed session titles and text cannot replay")
	}
}

// Hard-won: c21e3b62b: delivery admitted a paused holder before observer reconciliation.
func TestPushOrdersOneDeviceTagAcrossRetryAndWorkerUnavailability(t *testing.T) {
	path := filepath.Join(t.TempDir(), "push-test.sqlite3")
	db := pushTestOpen(t, path)
	if err := pushSubscribeWith(db, pushTestSubscription(), l10n.English); err != nil {
		t.Fatal(err)
	}
	runtime := pushTestRuntime(false)
	if due := pushTestClaim(t, db, &runtime, 0); len(due) != 0 { // Cutover.
		t.Fatalf("cutover admitted %d", len(due))
	}
	runtime.DecisionCards.Insert("d1", core.DecisionCard{DecisionID: "d1", SessionID: "s", Headline: "Decide"})
	pushTestShow(&runtime, "s", nil)
	card := runtime.Metadata.NotificationCards.GetMut("s")
	holder := "child"
	card.Holder = &holder
	card.Form = &wiretypes.CardForm{
		Source:     wiretypes.CardFormSourceElicitation,
		RaisedAtMs: 1,
		RequestID:  "form:1",
		Message:    "Accept changes?",
	}
	if due := pushTestClaim(t, db, &runtime, 0); len(due) != 0 { // Presence.
		t.Fatalf("present operator admitted %d", len(due))
	}
	runtime.Metadata.OperatorPresence.Away = true
	ahead := runtime
	aheadCards := *runtime.Metadata.NotificationCards
	aheadCards.Clear()
	ahead.Metadata.NotificationCards = &aheadCards
	ahead.DecisionCards.Clear()
	deferred, next, err := pushReconcileWith(db, &ahead, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(deferred) != 0 {
		t.Fatalf("deferred = %d", len(deferred))
	}
	if next != nil {
		t.Fatalf("a delivery snapshot ahead of the observer waits for reconciliation, not an expired timer: %d", *next)
	}
	first := pushTestClaim(t, db, &runtime, 0)
	if len(first) != 1 || first[0].Identity != `["form","child","form:1",1]` {
		t.Fatalf("first = %+v", first)
	}
	if due := pushTestClaim(t, db, &runtime, 0); len(due) != 0 {
		t.Fatalf("an in-flight tag admitted %d", len(due))
	}
	pushTestResult(t, db, &first[0], pushTestStatus(429), 10)
	if due := pushTestClaim(t, db, &runtime, 9); len(due) != 0 {
		t.Fatalf("before the deadline admitted %d", len(due))
	}
	runtime.Metadata.SessionAttention.Insert("child", core.SessionAttentionUnreachable)
	paused, next, err := pushReconcileWith(db, &runtime, 10, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(paused) != 0 {
		t.Fatal("a paused holder cannot consume a still-visible ledger entry")
	}
	if next != nil {
		t.Fatal("availability recovery wakes deferred delivery")
	}
	var visible bool
	if err := db.QueryRow("SELECT visible FROM push_entries WHERE identity=?1", `["form","child","form:1",1]`).Scan(&visible); err != nil {
		t.Fatal(err)
	}
	if !visible {
		t.Fatal("the regression must exercise visibility ahead of reconciliation")
	}
	runtime.Metadata.SessionAttention.Remove("child")
	form := pushTestClaim(t, db, &runtime, 10)
	if len(form) != 1 || form[0].Identity != `["form","child","form:1",1]` {
		t.Fatalf("form = %+v", form)
	}
	notice := pushTestNotice(t, &form[0])
	if notice.Body != "Accept changes?" || notice.URL != "/#conversation/child" || notice.Tag != "s" {
		t.Fatalf("form notice = %+v", notice)
	}
	moved, _ := runtime.Metadata.NotificationCards.Remove("s")
	runtime.Metadata.NotificationCards.Insert("other", moved)
	if due := pushTestClaim(t, db, &runtime, 10); len(due) != 0 {
		t.Fatalf("the moved form still holds its tag: %d", len(due))
	}
	pushTestResult(t, db, &form[0], pushTestStatus(201), 10)
	afterForm := pushTestClaim(t, db, &runtime, 10)
	if len(afterForm) != 1 || afterForm[0].Identity != "decision:d1" {
		t.Fatalf("after form = %+v", afterForm)
	}
}

func TestPushUpgradeLeavesActivityRetriesOutOfDecisionsDelivery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "push.sqlite3")
	db := pushTestOpen(t, path)
	subscription := pushTestSubscription()
	if err := pushSubscribeWith(db, subscription, l10n.English); err != nil {
		t.Fatal(err)
	}
	runtime := pushTestRuntime(true)
	pushTestClaim(t, db, &runtime, 0)
	const proseIdentity = `["completion","s",3]`
	schemaTestExec(t, db, `ALTER TABLE push_entries DROP COLUMN phone_eligible;
		ALTER TABLE session_turn_selections DROP COLUMN harness_kind; ALTER TABLE session_turn_selections DROP COLUMN model_identity;
		UPDATE schema_compatibility SET minimum_compatible_version=193 WHERE singleton=1;
		DROP TABLE materialized_accepted_commands;
		DELETE FROM schema_migrations WHERE version>=199;
		PRAGMA user_version=198;`)
	_, err := db.Exec(`INSERT INTO push_entries(identity,session,completed_ordinal,visible,baseline,first_seen_at_ms)
		VALUES(?1,'s',3,1,0,1000);
		INSERT INTO push_entry_deliveries(endpoint,identity,retry_at) VALUES(?2,?1,10);`, proseIdentity, subscription.Endpoint)
	schemaTestMust(t, err)
	schemaTestMust(t, db.Close())
	forgetVerifiedSchema(path)
	db = pushTestOpen(t, path)
	schemaTestIncompatible(t, schemaTestState(t, db).ensureSupportedBy(oraclePoolRevision), minimumCompatibleVersion)

	pushTestShow(&runtime, "s", []core.NotificationStackEntry{pushTestCompletion(3, core.EntryMessageNone{})})
	runtime.Metadata.NotificationCards.GetMut("s").Form = &wiretypes.CardForm{
		Source: wiretypes.CardFormSourceElicitation, RaisedAtMs: 2, RequestID: "question", Message: "Choose?",
	}
	pushTestShow(&runtime, "native", nil)
	native := wiretypes.CardFormNative("agent", 1, "request", 2, "Native input")
	runtime.Metadata.NotificationCards.GetMut("native").Form = &native
	runtime.DecisionCards.Insert("d1", core.DecisionCard{DecisionID: "d1", SessionID: "decision-session", Headline: "Decide"})
	runtime.Records.Insert("muted", core.SessionRecord{NotificationsIgnored: true})
	runtime.Records.Insert("muted-ordinary", core.SessionRecord{NotificationsIgnored: true})
	runtime.DecisionCards.Insert("ordinary", core.DecisionCard{DecisionID: "ordinary", SessionID: "muted-ordinary", Headline: "Ordinary"})
	runtime.DecisionCards.Insert("checkin", core.DecisionCard{
		DecisionID: "checkin", SessionID: "muted", Kind: core.DecisionCardKindReviewCheckin, Headline: "Review check-in",
	})

	due, next, err := pushReconcileWith(db, &runtime, 2, true)
	schemaTestMust(t, err)
	if len(due) != 4 || next != nil {
		t.Fatalf("Decisions should send immediately, without scheduling an Activity retry: due=%+v next=%v", due, next)
	}
	expected := map[string]string{`["form","s","question",2]`: "Choose?", "decision:ordinary": "Ordinary", "decision:d1": "Decide", "decision:checkin": "Review check-in"}
	for _, delivery := range due {
		notice := pushTestNotice(t, &delivery)
		if body, ok := expected[delivery.Identity]; !ok || notice.Body != body || notice.ObservedRevision != runtime.Revision {
			t.Fatalf("unexpected delivery: %+v", notice)
		}
		delete(expected, delivery.Identity)
		pushTestResult(t, db, &delivery, pushTestStatus(201), 2)
	}
	if due := pushTestClaim(t, db, &runtime, 10); len(due) != 0 {
		t.Fatalf("Activity retry admitted: %+v", due)
	}
	_, alerts := pushTestAlerts(t, db, pushTestZero())
	if len(alerts) != 4 {
		t.Fatalf("Decisions and Activity should both retain their terminal alerts: %+v", alerts)
	}
}

func TestPushCompatibleMigrationBaselinesFirstAuthoritativeMap(t *testing.T) {
	path := filepath.Join(t.TempDir(), "push-test.sqlite3")
	db, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	subscription := pushTestSubscription()
	if err := pushSubscribeWith(db, subscription, l10n.English); err != nil {
		t.Fatal(err)
	}
	restoreGithubV166Schema(t, db)
	restorePre153TranscriptLayout(t, db)
	restorePre185MaterializedSessions(t, db)
	if _, err := db.Exec(`DROP TABLE push_entry_deliveries;
             DROP TABLE push_entries;
             DROP TABLE push_entry_cutover;
             DROP TABLE alert_events;
             DELETE FROM schema_migrations WHERE version>=138;
             UPDATE schema_compatibility SET minimum_compatible_version=137 WHERE singleton=1;
             PRAGMA user_version=137;
             INSERT INTO push_episodes VALUES('s','legacy','{}','[]',1);
             CREATE TRIGGER stop_before_alert_ledger BEFORE INSERT ON schema_migrations
                 WHEN NEW.version=139 BEGIN SELECT RAISE(ABORT,'fixture boundary after push ledger'); END;
             CREATE TRIGGER stop_before_mail_fence BEFORE INSERT ON schema_migrations
                 WHEN NEW.version=142 BEGIN SELECT RAISE(ABORT,'fixture boundary before mail fence'); END;`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO push_deliveries(endpoint,episode,payload,accepted) VALUES(?1,'legacy','{}',0)", subscription.Endpoint); err != nil {
		t.Fatal(err)
	}
	err = migrateSchema(db, nil)
	if err == nil || !strings.Contains(err.Error(), "fixture boundary after push ledger") {
		t.Fatalf("migration = %v", err)
	}
	if _, err := db.Exec("ROLLBACK; DROP TRIGGER stop_before_alert_ledger;"); err != nil {
		t.Fatal(err)
	}
	pushed, err := readSchemaState(db)
	if err != nil {
		t.Fatal(err)
	}
	if pushed.revision != 138 {
		t.Fatalf("revision = %d", pushed.revision)
	}
	if err := pushed.ensureSupportedBy(137); err != nil {
		t.Fatal(err)
	}

	// Test the remaining compatible revisions before the separate fence for
	// checkpoint mail.
	err = migrateSchema(db, nil)
	if err == nil || !strings.Contains(err.Error(), "fixture boundary before mail fence") {
		t.Fatalf("migration = %v", err)
	}
	if _, err := db.Exec("ROLLBACK; DROP TRIGGER stop_before_mail_fence;"); err != nil {
		t.Fatal(err)
	}
	beforeMail, err := readSchemaState(db)
	if err != nil {
		t.Fatal(err)
	}
	if beforeMail.revision != 141 {
		t.Fatalf("revision = %d", beforeMail.revision)
	}
	if err := beforeMail.ensureSupportedBy(137); err != nil {
		t.Fatal(err)
	}
	if err := migrateSchema(db, nil); err != nil {
		t.Fatal(err)
	}

	runtime := pushTestRuntime(true)
	runtime.Metadata.NotificationCards = nil
	if due := pushTestClaim(t, db, &runtime, 0); len(due) != 0 {
		t.Fatalf("an absent card map admitted %d", len(due))
	}
	cards := core.NewSnapshotMap[string, wiretypes.NotificationCard]()
	runtime.Metadata.NotificationCards = &cards
	pushTestDecisions(&runtime, "s")
	if due := pushTestClaim(t, db, &runtime, 0); len(due) != 0 {
		t.Fatalf("the first authoritative map admitted %d", len(due))
	}
	var baseline bool
	if err := db.QueryRow("SELECT baseline FROM push_entries WHERE session='s'").Scan(&baseline); err != nil {
		t.Fatal(err)
	}
	if !baseline {
		t.Fatal("the first authoritative map is the baseline")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = pushTestOpen(t, path)
	pushTestDecisions(&runtime)
	if due := pushTestClaim(t, db, &runtime, 0); len(due) != 0 {
		t.Fatalf("an empty map admitted %d", len(due))
	}
	pushTestDecisions(&runtime, "s", "new")
	due := pushTestClaim(t, db, &runtime, 0)
	if len(due) != 1 || due[0].Identity != "decision:new" {
		t.Fatalf("due = %+v", due)
	}
	var accepted uint32
	if err := db.QueryRow("SELECT q.accepted FROM push_deliveries q JOIN push_episodes e ON e.identity=q.episode WHERE q.episode='legacy'").Scan(&accepted); err != nil {
		t.Fatal(err)
	}
	if accepted != 0 {
		t.Fatalf("legacy delivery accepted = %d", accepted)
	}
}

// Hard-won: c146a8a89: worker recovery must retain the pending question's identity.
func TestPushRestartReceiptsEnrollmentAndExpiryAreDurable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "push-test.sqlite3")
	db, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	subscription := pushTestSubscription()
	if err := pushSubscribeWith(db, subscription, l10n.English); err != nil {
		t.Fatal(err)
	}
	runtime := pushTestRuntime(true)
	if due := pushTestClaim(t, db, &runtime, 0); len(due) != 0 {
		t.Fatalf("cutover admitted %d", len(due))
	}
	pushTestDecisions(&runtime, "a", "b")
	due := pushTestClaim(t, db, &runtime, 0)
	if len(due) != 2 {
		t.Fatalf("due = %d", len(due))
	}
	if again := pushTestClaim(t, db, &runtime, 0); len(again) != 0 {
		t.Fatalf("in-flight sends admitted %d again", len(again))
	}
	pushTestResult(t, db, &due[0], pushTestStatus(201), 0)
	// Only the uncertain request replays across restart.
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = pushTestOpen(t, path)
	if err := pushRecoverWith(db); err != nil {
		t.Fatal(err)
	}
	retry := pushTestClaim(t, db, &runtime, 0)
	if len(retry) != 1 || retry[0].Identity != due[1].Identity {
		t.Fatalf("retry = %+v", retry)
	}
	pushTestResult(t, db, &retry[0], pushTestStatus(201), 0)

	// Backpressure carries across a routine browser refresh and applies to
	// new intents too.
	pushTestDecisions(&runtime, "c")
	pending := pushTestClaim(t, db, &runtime, 0)[0]
	pushTestResult(t, db, &pending, pushTestStatus(429), 100)
	if err := pushSubscribeWith(db, subscription, l10n.English); err != nil {
		t.Fatal(err)
	}
	pushTestDecisions(&runtime, "c", "d")
	if early := pushTestClaim(t, db, &runtime, 99); len(early) != 0 {
		t.Fatalf("before Retry-After admitted %d", len(early))
	}
	ready := pushTestClaim(t, db, &runtime, 100)
	if len(ready) != 2 {
		t.Fatalf("ready = %d", len(ready))
	}
	for i := range ready {
		pushTestResult(t, db, &ready[i], pushTestStatus(413), math.MaxInt64)
	}
	if err := pushTestWith(db, subscription.Endpoint); err != nil {
		t.Fatal(err)
	}
	var defaultRuntime wiretypes.RuntimeProjection
	test := pushTestClaim(t, db, &defaultRuntime, 100)[0]
	pushTestResult(t, db, &test, pushTestStatus(201), 0)

	// Expiry refresh preserves the flight, encryption replacement and ABA
	// invalidate old results, and endpoint rotation recovers uncertainty.
	pushTestDecisions(&runtime, "e")
	old := pushTestClaim(t, db, &runtime, 100)[0]
	refreshed := subscription
	expiration := 123.0
	refreshed.ExpirationTime = &expiration
	if err := pushSubscribeWith(db, refreshed, l10n.English); err != nil {
		t.Fatal(err)
	}
	if again := pushTestClaim(t, db, &runtime, 100); len(again) != 0 {
		t.Fatalf("an expiry refresh admitted %d", len(again))
	}
	replaced := subscription
	replaced.Keys.Auth = "replacement"
	if err := pushSubscribeWith(db, replaced, l10n.English); err != nil {
		t.Fatal(err)
	}
	replacement := pushTestClaim(t, db, &runtime, 100)[0]
	pushTestResult(t, db, &old, pushTestStatus(410), 0)
	if err := pushSubscribeWith(db, subscription, l10n.English); err != nil {
		t.Fatal(err)
	}
	aba := pushTestClaim(t, db, &runtime, 100)[0]
	if aba.Enrollment == old.Enrollment {
		t.Fatal("a recreated enrollment must not reuse the old identifier")
	}
	pushTestResult(t, db, &replacement, pushTestStatus(410), 0)
	pushTestResult(t, db, &old, pushTestStatus(201), 0)
	pushTestResult(t, db, &aba, pushTestStatus(201), 0)

	pushTestDecisions(&runtime, "e", "f")
	uncertain := pushTestClaim(t, db, &runtime, 100)[0]
	rotated := subscription
	rotated.Endpoint = "https://push.example.com/rotated"
	if err := pushRenewWith(db, subscription.Endpoint, rotated, l10n.English); err != nil {
		t.Fatal(err)
	}
	if err := pushRenewWith(db, subscription.Endpoint, rotated, l10n.English); err != nil {
		t.Fatal(err)
	}
	pushTestResult(t, db, &uncertain, pushTestStatus(410), 0)
	rotatedDue := pushTestClaim(t, db, &runtime, 100)
	if len(rotatedDue) != 1 || rotatedDue[0].Identity != uncertain.Identity {
		t.Fatalf("rotated due = %+v", rotatedDue)
	}
	pushTestResult(t, db, &rotatedDue[0], pushTestStatus(410), 0)
	if last := pushTestClaim(t, db, &runtime, 100); len(last) != 0 {
		t.Fatalf("after rotation = %d", len(last))
	}
}

func TestPushReadyReportsActiveAndSnapshotLag(t *testing.T) {
	db := pushTestOpen(t, filepath.Join(t.TempDir(), "push.sqlite3"))
	runtime := pushTestRuntime(false)
	var active, lagged bool
	if _, _, err := pushReconcileStateWith(db, &runtime, 0, false, &active, &lagged); err != nil {
		t.Fatal(err)
	}
	if active || lagged {
		t.Fatalf("empty store reported active=%v lagged=%v", active, lagged)
	}
	if err := pushSubscribeWith(db, pushTestSubscription(), l10n.English); err != nil {
		t.Fatal(err)
	}
	if _, _, err := pushReconcileStateWith(db, &runtime, 0, false, &active, &lagged); err != nil {
		t.Fatal(err)
	}
	if !active || lagged {
		t.Fatalf("subscribed present store reported active=%v lagged=%v", active, lagged)
	}
	if _, err := db.Exec("INSERT INTO push_entries(identity,session,visible,baseline,first_seen_at_ms,phone_eligible) VALUES('decision:d1','s1',1,0,0,1)"); err != nil {
		t.Fatal(err)
	}
	awayNoCards := wiretypes.RuntimeProjection{}
	awayNoCards.Metadata.OperatorPresence.Away = true
	if _, _, err := pushReconcileStateWith(db, &awayNoCards, 0, false, nil, &lagged); err != nil {
		t.Fatal(err)
	}
	if !lagged {
		t.Fatal("missing card map with visible row did not report snapshotLagged")
	}
	awayEmpty := pushTestRuntime(true)
	if _, _, err := pushReconcileStateWith(db, &awayEmpty, 0, false, nil, &lagged); err != nil {
		t.Fatal(err)
	}
	if !lagged {
		t.Fatal("absent due entry did not report snapshotLagged")
	}
	awayPaused := pushTestRuntime(true)
	awayPaused.Metadata.SessionAttention.Insert("s1", core.SessionAttentionUnreachable)
	awayPaused.DecisionCards.Insert("d1", core.DecisionCard{DecisionID: "d1", SessionID: "s1", Headline: "choose"})
	if _, _, err := pushReconcileStateWith(db, &awayPaused, 0, false, nil, &lagged); err != nil {
		t.Fatal(err)
	}
	if !lagged {
		t.Fatal("paused due entry did not report snapshotLagged")
	}
	awayReady := pushTestRuntime(true)
	awayReady.DecisionCards.Insert("d1", core.DecisionCard{DecisionID: "d1", SessionID: "s1", Headline: "choose"})
	due, _, err := pushReconcileStateWith(db, &awayReady, 0, false, nil, &lagged)
	if err != nil {
		t.Fatal(err)
	}
	if len(due) != 1 || lagged {
		t.Fatalf("matching due entry reported len(due)=%d lagged=%v", len(due), lagged)
	}
	if err := pushUnsubscribeWith(db, pushTestSubscription().Endpoint); err != nil {
		t.Fatal(err)
	}
	if _, _, err := pushReconcileStateWith(db, &runtime, 0, false, &active, nil); err != nil {
		t.Fatal(err)
	}
	if active {
		t.Fatal("unsubscribed store reported active")
	}
}

func TestPushSubscribeAndOperatorAwayWakeAfterCommit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "push.sqlite3")
	db := pushTestOpen(t, path)
	owner, err := startDatabaseWriterAt(path, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := owner.Shutdown(); err != nil {
			t.Error(err)
		}
	})
	drain := func() bool {
		select {
		case <-WakeSignal():
			return true
		default:
			return false
		}
	}
	drain()
	if changed, err := SetOperatorAway(true, 0); err != nil || !changed {
		t.Fatalf("SetOperatorAway(true) without devices = (%v, %v)", changed, err)
	}
	if drain() {
		t.Fatal("operator away woke delivery with no enrolled devices")
	}
	subscription := pushTestSubscription()
	if err := PushSubscribe(subscription, l10n.English); err != nil {
		t.Fatal(err)
	}
	if !drain() {
		t.Fatal("subscription did not wake delivery")
	}
	var exists bool
	if err := db.QueryRow("SELECT EXISTS(SELECT 1 FROM push_devices WHERE endpoint=?1)", subscription.Endpoint).Scan(&exists); err != nil {
		t.Fatal(err)
	}
	if !exists {
		t.Fatal("subscription was not committed when wake arrived")
	}
	if changed, err := SetOperatorAway(false, 0); err != nil || !changed {
		t.Fatalf("SetOperatorAway(false) with device = (%v, %v)", changed, err)
	}
	if !drain() {
		t.Fatal("operator away transition did not wake delivery with an enrolled device")
	}
	if changed, err := SetOperatorAway(false, 0); err != nil || changed {
		t.Fatalf("repeated SetOperatorAway(false) = (%v, %v)", changed, err)
	}
	if drain() {
		t.Fatal("no-op operator away call woke delivery")
	}
}

// One item goes to devices and terminals of several languages, each in its own.
// A device and an alert from before the languages were recorded, or from an
// older daemon, read in English.
func TestPushesAndAlertsAreWordedForEachReader(t *testing.T) {
	path := filepath.Join(t.TempDir(), "push-test.sqlite3")
	previous := schemaTestWriter(t, path)
	pushTestSaveSession(t, path, "s")
	old := pushTestSubscription()
	old.Endpoint += "/old"
	schemaTestExec(t, previous, "ALTER TABLE push_devices DROP COLUMN language; ALTER TABLE alert_events DROP COLUMN words")
	rewindSchemaMetadata(t, previous, notificationWordsRevision-1)
	encoded, err := databaseMarshalJSON(old)
	schemaTestMust(t, err)
	schemaTestExec(t, previous, "INSERT INTO push_devices(endpoint,subscription,enrollment) VALUES(?1,?2,'old')", old.Endpoint, string(encoded))
	schemaTestExec(t, previous, "INSERT INTO push_entries(identity,session,visible,baseline,first_seen_at_ms) VALUES('earlier','s',0,0,0)")
	schemaTestExec(t, previous, `INSERT INTO alert_events(identity,destination,session_title,text,kind) VALUES('earlier','s','s','Needs your input','"needs_input"')`)
	schemaTestMust(t, previous.Close())

	db := schemaTestWriter(t, path)
	schemaTestExpectState(t, schemaTestState(t, db), schemaVersion, minimumCompatibleVersion)
	devices := map[string]l10n.Language{old.Endpoint: l10n.English}
	for _, language := range []l10n.Language{"fr", "es", "pt-BR"} {
		subscription := pushTestSubscription()
		subscription.Endpoint += "/" + string(language)
		devices[subscription.Endpoint] = language
		schemaTestMust(t, pushSubscribeWith(db, subscription, language))
	}
	// Two devices of one language share its payload.
	twin := pushTestSubscription()
	twin.Endpoint += "/fr-2"
	devices[twin.Endpoint] = "fr"
	schemaTestMust(t, pushSubscribeWith(db, twin, "fr"))
	// The browser replaces an endpoint, and later the person changes language.
	rotated := pushTestSubscription()
	rotated.Endpoint += "/es-2"
	delete(devices, pushTestSubscription().Endpoint+"/es")
	devices[rotated.Endpoint] = "es"
	schemaTestMust(t, pushRenewWith(db, pushTestSubscription().Endpoint+"/es", rotated, "es"))
	delete(devices, pushTestSubscription().Endpoint+"/pt-BR")
	changed := pushTestSubscription()
	changed.Endpoint += "/pt-BR"
	devices[changed.Endpoint] = "fr"
	schemaTestMust(t, pushSubscribeWith(db, changed, "fr"))

	runtime := pushTestRuntime(true)
	pushTestClaim(t, db, &runtime, 0) // Cutover.
	question := l10n.Msg("Resume this goal?")
	ask := func(session, message string, words *l10n.Message) {
		pushTestSaveSession(t, path, session)
		runtime.Metadata.NotificationCards.Insert(session, wiretypes.NotificationCard{
			Badge: core.NotificationKindNeedsInput,
			Form:  &wiretypes.CardForm{Source: wiretypes.CardFormSourceElicitation, RequestID: "q", RaisedAtMs: 1, Message: message, Words: words},
		})
	}
	ask("worded", question.English(), &question)
	ask("agent", "Which project?", nil)
	ask("blank", "", nil)
	needs := l10n.Msg("Needs your input")
	want := func(session string, language l10n.Language) string {
		switch session {
		case "worded":
			return question.In(l10n.For(language))
		case "blank":
			return needs.In(l10n.For(language))
		}
		return "Which project?"
	}
	if question.In(l10n.For("fr")) != "Reprendre cet objectif ?" || needs.In(l10n.For("fr")) == needs.English() {
		t.Fatal("the French catalog has no words for this test")
	}
	due := pushTestClaim(t, db, &runtime, 1)
	if len(due) != 3*len(devices) {
		t.Fatalf("%d pushes, want %d", len(due), 3*len(devices))
	}
	for i := range due {
		notice := pushTestNotice(t, &due[i])
		if language := devices[due[i].Subscription.Endpoint]; notice.Body != want(*notice.SessionID, language) {
			t.Errorf("%s reads %q about %s, want %q", due[i].Subscription.Endpoint, notice.Body, *notice.SessionID, want(*notice.SessionID, language))
		}
		pushTestResult(t, db, &due[i], pushTestStatus(201), 0)
	}

	_, alerts := pushTestAlerts(t, db, pushTestZero())
	if len(alerts) != 4 {
		t.Fatalf("alerts = %+v", alerts)
	}
	for _, language := range []l10n.Language{l10n.English, "fr", "es"} {
		for _, alert := range alerts {
			said := want(alert.Destination, language)
			if alert.Identity == "earlier" {
				said = "Needs your input"
			}
			if in := alert.In(l10n.For(language)); in.Text != said {
				t.Errorf("%s: the alert about %s reads %q, want %q", language, alert.Destination, in.Text, said)
			}
		}
	}

	for endpoint, language := range devices {
		schemaTestMust(t, pushTestWith(db, endpoint))
		tested := pushTestClaim(t, db, &runtime, 2)
		enabled := l10n.Msg("Notifications are enabled on this device")
		if len(tested) != 1 || pushTestNotice(t, &tested[0]).Body != enabled.In(l10n.For(language)) {
			t.Fatalf("%s: the test push is %+v", language, tested)
		}
		pushTestResult(t, db, &tested[0], pushTestStatus(201), 0)
	}
}

func TestMutedInputFormKeepsPushAndRetryAcrossMuteToggle(t *testing.T) {
	db := pushTestOpen(t, filepath.Join(t.TempDir(), "push.sqlite3"))
	if err := pushSubscribeWith(db, pushTestSubscription(), l10n.English); err != nil {
		t.Fatal(err)
	}
	runtime := pushTestRuntime(true)
	if due := pushTestClaim(t, db, &runtime, 0); len(due) != 0 {
		t.Fatalf("cutover admitted %d", len(due))
	}

	sRec := session("s", "project")
	sRec.State = core.SessionStateRunning
	runtime.Records.Insert("s", sRec)
	nativeRec := session("native-muted", "project")
	nativeRec.State = core.SessionStateRunning
	nativeRec.NotificationsIgnored = true
	runtime.Records.Insert("native-muted", nativeRec)

	holderS := "s"
	formQ2 := wiretypes.CardForm{
		Source:     wiretypes.CardFormSourceElicitation,
		RaisedAtMs: 200,
		RequestID:  "q2",
		Message:    "Approve deploy?",
	}
	cardS := wiretypes.NotificationCard{
		Badge:   core.NotificationKindNeedsInput,
		Entries: []core.NotificationStackEntry{pushTestCompletion(3, core.EntryMessageNone{})},
		Holder:  &holderS,
		Form:    &formQ2,
	}
	runtime.Metadata.NotificationCards.Insert("s", cardS)
	nativeForm := wiretypes.CardFormNative("agent", 1, "n1", 300, "Native prompt")
	runtime.ActivityMutedCards.Insert("native-muted", wiretypes.NotificationCard{
		Badge: core.NotificationKindNeedsInput,
		Form:  &nativeForm,
	})
	runtime.LiveFormSessions.Insert("s", struct{}{})
	runtime.LiveFormSessions.Insert("native-muted", struct{}{})

	// Unmuted: q2 sends once; completion + q2 both alert on terminal; muted native stays silent.
	due := pushTestClaim(t, db, &runtime, 1)
	if len(due) != 1 || due[0].Identity != `["form","s","q2",200]` {
		t.Fatalf("unmuted due = %+v", due)
	}
	_, alerts := pushTestAlerts(t, db, pushTestZero())
	if len(alerts) != 2 {
		t.Fatalf("unmuted alerts = %+v, want 2", alerts)
	}
	// Force a retry at t=20, then mute "s" (withholding its card into ActivityMutedCards).
	pushTestResult(t, db, &due[0], pushTestStatus(503), 20)
	sRec.NotificationsIgnored = true
	runtime.Records.Insert("s", sRec)
	runtime.Metadata.NotificationCards.Remove("s")
	runtime.ActivityMutedCards.Insert("s", cardS)

	due, next, err := pushReconcileWith(db, &runtime, 5, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(due) != 0 || next == nil || *next != 20 {
		t.Fatalf("muted retry before deadline: due=%+v next=%v, want retry at 20", due, next)
	}
	due, next, err = pushReconcileWith(db, &runtime, 20, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(due) != 1 || due[0].Identity != `["form","s","q2",200]` || next != nil {
		t.Fatalf("muted retry at deadline: due=%+v next=%v", due, next)
	}
	pushTestResult(t, db, &due[0], pushTestStatus(201), 0)
	if _, alerts := pushTestAlerts(t, db, pushTestZero()); len(alerts) != 2 {
		t.Fatalf("muting added terminal alerts: %+v", alerts)
	}

	// Unmuting again must not duplicate either delivery or alert.
	sRec.NotificationsIgnored = false
	runtime.Records.Insert("s", sRec)
	runtime.ActivityMutedCards.Remove("s")
	runtime.Metadata.NotificationCards.Insert("s", cardS)
	if due := pushTestClaim(t, db, &runtime, 25); len(due) != 0 {
		t.Fatalf("unmuting re-queued delivered form: %+v", due)
	}
	if _, alerts := pushTestAlerts(t, db, pushTestZero()); len(alerts) != 2 {
		t.Fatalf("unmuting duplicated terminal alert: %+v", alerts)
	}

	// Two muted siblings under one unmuted parent: the published representative
	// keeps the parent's tag and terminal alert, while the second sibling gets
	// its own tag and URL with terminal alerts suppressed. Both admit together
	// and keep delivery/retry state intact across a parent mute toggle.
	parentRec := session("p", "project")
	parentRec.State = core.SessionStateRunning
	runtime.Records.Insert("p", parentRec)
	for _, child := range []string{"c1", "c2"} {
		rec := session(child, "project")
		rec.State = core.SessionStateRunning
		rec.NotificationsIgnored = true
		runtime.Records.Insert(child, rec)
		runtime.LiveFormSessions.Insert(child, struct{}{})
	}
	holderC1, holderC2 := "c1", "c2"
	formC1 := wiretypes.CardForm{Source: wiretypes.CardFormSourceElicitation, RaisedAtMs: 400, RequestID: "perm1", Message: "Allow c1?"}
	formC2 := wiretypes.CardForm{Source: wiretypes.CardFormSourceElicitation, RaisedAtMs: 500, RequestID: "perm2", Message: "Allow c2?"}
	cardC1 := wiretypes.NotificationCard{Badge: core.NotificationKindNeedsInput, Holder: &holderC1, Form: &formC1}
	cardC2 := wiretypes.NotificationCard{Badge: core.NotificationKindNeedsInput, Holder: &holderC2, Form: &formC2}
	runtime.Metadata.NotificationCards.Insert("p", cardC1)
	runtime.ActivityMutedCards.Insert("c1", cardC1)
	runtime.ActivityMutedCards.Insert("c2", cardC2)

	due = pushTestClaim(t, db, &runtime, 30)
	if len(due) != 2 {
		t.Fatalf("two muted siblings due = %+v, want 2 simultaneous deliveries under distinct tags", due)
	}
	byID := map[string]PushDelivery{}
	for _, d := range due {
		byID[d.Identity] = d
	}
	d1, ok1 := byID[`["form","c1","perm1",400]`]
	d2, ok2 := byID[`["form","c2","perm2",500]`]
	if !ok1 || !ok2 {
		t.Fatalf("sibling deliveries = %+v", due)
	}
	n1, n2 := pushTestNotice(t, &d1), pushTestNotice(t, &d2)
	if n1.Tag != "p" || n1.URL != "/#conversation/c1" {
		t.Fatalf("promoted sibling notice = %+v", n1)
	}
	if n2.Tag != "c2" || n2.URL != "/#conversation/c2" {
		t.Fatalf("withheld sibling notice = %+v", n2)
	}
	if _, alerts := pushTestAlerts(t, db, pushTestZero()); len(alerts) != 3 || alerts[2].Destination != "c1" {
		t.Fatalf("sibling alerts = %+v, want only c1 added", alerts)
	}
	// Accept c1 and schedule a retry on c2 at t=50, then mute parent p.
	pushTestResult(t, db, &d1, pushTestStatus(201), 0)
	pushTestResult(t, db, &d2, pushTestStatus(503), 50)
	parentRec.NotificationsIgnored = true
	runtime.Records.Insert("p", parentRec)
	runtime.Metadata.NotificationCards.Remove("p")

	due, next, err = pushReconcileWith(db, &runtime, 40, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(due) != 0 || next == nil || *next != 50 {
		t.Fatalf("muted parent retry before deadline: due=%+v next=%v, want retry at 50", due, next)
	}
	due, next, err = pushReconcileWith(db, &runtime, 50, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(due) != 1 || due[0].Identity != `["form","c2","perm2",500]` || next != nil {
		t.Fatalf("muted parent retry at deadline: due=%+v next=%v", due, next)
	}
	if notice := pushTestNotice(t, &due[0]); notice.Tag != "c2" || notice.URL != "/#conversation/c2" {
		t.Fatalf("retried sibling notice = %+v", notice)
	}
	pushTestResult(t, db, &due[0], pushTestStatus(201), 0)
	if _, alerts := pushTestAlerts(t, db, pushTestZero()); len(alerts) != 3 {
		t.Fatalf("muting parent added terminal alerts: %+v", alerts)
	}

	// Unmuting parent does not duplicate either accepted delivery or the alert.
	parentRec.NotificationsIgnored = false
	runtime.Records.Insert("p", parentRec)
	runtime.Metadata.NotificationCards.Insert("p", cardC1)
	if due := pushTestClaim(t, db, &runtime, 55); len(due) != 0 {
		t.Fatalf("unmuting parent duplicated accepted sibling pushes: %+v", due)
	}
	if _, alerts := pushTestAlerts(t, db, pushTestZero()); len(alerts) != 3 {
		t.Fatalf("unmuting parent duplicated terminal alert: %+v", alerts)
	}
}
