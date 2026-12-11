// Port of the inline test module of mj-daemon/src/daemon/mailbox_delivery.rs.

package daemon

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// retry is the tests' `Retry`: a blocked event waits for the existing
// periodic worker sweep.
type retry struct {
	eventKey string
}

func (r retry) ready(blockedPresent, sweep bool) bool {
	return core.RetryReady(blockedPresent, sweep)
}

// wake is `Notify::notify_one`.
func wake(notify chan struct{}) {
	select {
	case notify <- struct{}{}:
	default:
	}
}

// The retry clock is independent of ordinary delivery wakes.
func nextWake(ctx context.Context, notify <-chan struct{}, sweep *sweepInterval, stop context.Context) (bool, bool) {
	timer := time.NewTimer(max(time.Until(sweep.deadline), 0))
	defer timer.Stop()
	select {
	case <-stop.Done():
		return false, false
	case <-ctx.Done():
		return false, false
	case <-notify:
		return false, true
	case <-timer.C:
		sweep.fired()
		return true, true
	}
}

// nextWakeOf is `next_wake(..).await` as an option: the maintenance flag and
// whether the owner goes on.
type nextWakeOf struct {
	maintenance bool
	ok          bool
}

func awaitNextWake(notify chan struct{}, sweep *sweepInterval, stop context.Context) nextWakeOf {
	maintenance, ok := nextWake(context.Background(), notify, sweep, stop)
	return nextWakeOf{maintenance: maintenance, ok: ok}
}

// Hard-won: #1740: publication bursts retried one unavailable worker hundreds of times.
func TestPublicationBurstPacesBlockedDeliveryWithoutDelayingOtherTargets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		notify := make(chan struct{}, 1)
		stop := context.Background()
		sweep := newSweepInterval(workerSweep)
		if got := awaitNextWake(notify, sweep, stop); got != (nextWakeOf{maintenance: true, ok: true}) {
			t.Fatalf("the first wake is the sweep: %+v", got)
		}
		time.Sleep(100 * time.Millisecond)
		wake(notify)
		if got := awaitNextWake(notify, sweep, stop); got != (nextWakeOf{maintenance: false, ok: true}) {
			t.Fatalf("a publication wakes delivery: %+v", got)
		}
		blocked := retry{eventKey: "event"}
		attempts := 1 // First delivery fails.
		for range 100 {
			time.Sleep(40 * time.Millisecond)
			wake(notify)
			tick := awaitNextWake(notify, sweep, stop)
			if !tick.ok {
				t.Fatal("the owner stopped")
			}
			if blocked.ready(true, tick.maintenance) {
				attempts++
			}
			// A new event on another session has no retry entry and is ready.
			var healthy *retry
			if healthy != nil && !healthy.ready(true, tick.maintenance) {
				t.Fatal("a healthy target was delayed")
			}
		}
		if attempts != 1 {
			t.Fatalf("attempts %d", attempts)
		}
		time.Sleep(900 * time.Millisecond)
		tick := awaitNextWake(notify, sweep, stop)
		if !(tick.ok && tick.maintenance && blocked.ready(true, tick.maintenance)) {
			t.Fatalf("the sweep retries the blocked event: %+v", tick)
		}
		attempts++ // Worker still unavailable.
		// An earlier malformed row cannot hide the blocked event.
		keys := []string{"malformed", "event"}
		if blocked.ready(slices.Contains(keys, blocked.eventKey), false) {
			t.Fatal("a blocked event retried off the sweep")
		}
		if !blocked.ready(false, false) {
			t.Fatal("an unblocked event waited")
		}
		// Reconnection or a move release wakes delivery but does not bypass
		// the retry cadence. The next tick delivers the same event.
		wake(notify)
		tick = awaitNextWake(notify, sweep, stop)
		if !tick.ok || tick.maintenance || blocked.ready(true, tick.maintenance) {
			t.Fatalf("a wake bypassed the retry cadence: %+v", tick)
		}
		time.Sleep(workerSweep)
		tick = awaitNextWake(notify, sweep, stop)
		if !(tick.ok && tick.maintenance && blocked.ready(true, tick.maintenance)) {
			t.Fatalf("the next sweep delivers the same event: %+v", tick)
		}
		attempts++
		if attempts != 3 {
			t.Fatalf("attempts %d", attempts)
		}
	})
}

// Hard-won: f499e3945: every streamed view reran global mailbox reconciliation.
func TestDeliveryWakesDoNotRunOrPostponeRetryTick(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		notify := make(chan struct{}, 1)
		stop, cancelStop := context.WithCancel(context.Background())
		defer cancelStop()
		sweep := newSweepInterval(workerSweep)
		if got := awaitNextWake(notify, sweep, stop); got != (nextWakeOf{maintenance: true, ok: true}) {
			t.Fatalf("the first wake is the sweep: %+v", got)
		}

		for range 100 {
			time.Sleep(40 * time.Millisecond)
			wake(notify)
			if got := awaitNextWake(notify, sweep, stop); got != (nextWakeOf{maintenance: false, ok: true}) {
				t.Fatalf("a publication ran or postponed a retry: %+v", got)
			}
		}
		// A delivery at the deadline must neither reset nor starve maintenance.
		time.Sleep(time.Second)
		wake(notify)
		first := awaitNextWake(notify, sweep, stop)
		second := awaitNextWake(notify, sweep, stop)
		if !(first == nextWakeOf{maintenance: true, ok: true} && second == nextWakeOf{maintenance: false, ok: true}) &&
			!(first == nextWakeOf{maintenance: false, ok: true} && second == nextWakeOf{maintenance: true, ok: true}) {
			t.Fatalf("the delivery and the sweep both fire: %+v then %+v", first, second)
		}

		// A slow retry coalesces missed ticks instead of replaying them.
		time.Sleep(workerSweep * 4)
		if got := awaitNextWake(notify, sweep, stop); got != (nextWakeOf{maintenance: true, ok: true}) {
			t.Fatalf("a late sweep fires once: %+v", got)
		}
		wake(notify)
		if got := awaitNextWake(notify, sweep, stop); got != (nextWakeOf{maintenance: false, ok: true}) {
			t.Fatalf("missed sweeps were replayed: %+v", got)
		}
		cancelStop()
		if got := awaitNextWake(notify, sweep, stop); got.ok {
			t.Fatalf("a stopped owner woke: %+v", got)
		}
	})
}

// wireOfMailboxEvent is `serde_json::to_value(&event)`.
func wireOfMailboxEvent(t *testing.T, event core.MailboxEvent) (map[string]any, []byte) {
	t.Helper()
	encoded, err := core.SerdeJSON(event)
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]any
	if err := json.Unmarshal(encoded, &wire); err != nil {
		t.Fatal(err)
	}
	return wire, encoded
}

// Hard-won: fdc559be0: older workers rendered final verdicts without the daemon's closeout.
func TestReviewVerdictReachesExistingWorkersWithTheDaemonCloseout(t *testing.T) {
	event := core.MailboxEvent{
		Key:         "review-1",
		Source:      "review",
		Wake:        true,
		CreatedAtMs: 1,
		Body: core.MailboxEventBodyReviewVerdict{
			ReviewID:   "review-1",
			Repository: "/repo",
			BaseCommit: "aaaaaaa1",
			HeadCommit: "bbbbbbb2",
			Tree:       "ccccccc3",
			Verdict:    core.ReviewVerdictClean{},
		},
	}
	for _, protocol := range []uint32{33, 42, 43, core.RelayProtocolVersion} {
		delivered := event
		prepareReviewOrReport(&delivered, protocol)
		wire, encoded := wireOfMailboxEvent(t, delivered)
		body := wire["body"].(map[string]any)
		if body["type"] != "plain_text" {
			t.Fatalf("protocol %d: body type %v", protocol, body["type"])
		}
		if body["text"] != "Review clean for commits aaaaaaa..bbbbbbb in /repo. Tree ccccccc is recorded as reviewed.\nReview finished; this is the final result. No reviewers are still running." {
			t.Fatalf("protocol %d: text %q", protocol, body["text"])
		}
		var decoded core.MailboxEvent
		if err := json.Unmarshal(encoded, &decoded); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(decoded, delivered) {
			t.Fatalf("protocol %d: the wire form did not round-trip: %#v", protocol, decoded)
		}
	}
}

func TestInterestedLifecycleDowngradesOnlyForProtocol64Workers(t *testing.T) {
	repo := "acme/repo"
	event := core.MailboxEvent{
		Key:         "github:acme/repo#1:merged:session-1",
		Source:      "github",
		Wake:        false,
		CreatedAtMs: 1,
		Body: core.MailboxEventBodyGithubPullRequestLifecycle{
			Change:    core.MailboxPullRequestChangeMerged,
			Number:    1,
			Title:     "A feature",
			Actor:     "alice",
			Recipient: core.LifecycleRecipientInterested,
			Repo:      &repo,
		},
	}
	oldWorker := event
	prepareReviewOrReport(&oldWorker, 64)
	plain, ok := oldWorker.Body.(core.MailboxEventBodyPlainText)
	if !ok {
		t.Fatal("protocol 64 worker should receive a rendered plain-text event")
	}
	if plain.Text != "PR acme/repo#1 \"A feature\" was merged by alice." {
		t.Fatalf("text %q", plain.Text)
	}

	currentWorker := event
	prepareReviewOrReport(&currentWorker, 65)
	if !reflect.DeepEqual(currentWorker, event) {
		t.Fatalf("a current worker's event changed: %#v", currentWorker)
	}
}

// Hard-won: 60adf13fe: a worker before protocol 54 headed a report about a failed message to a running child "finished".
func TestAChildReportThatIsNotAFinishReachesOlderWorkersAsText(t *testing.T) {
	var report core.SubagentFinishedReport
	if err := json.Unmarshal([]byte(`{
		"child_session_id": "child-1",
		"task_name": "Run suites",
		"state": "running",
		"finished": false,
		"message_deliveries": [{
			"request_id": "message-1",
			"status": "failed",
			"error": "child was not ready for queued message within 30 minutes"
		}],
		"output": null,
		"report_dir": null
	}`), &report); err != nil {
		t.Fatal(err)
	}
	event := core.MailboxEvent{
		Key:         "report-1",
		Source:      "mjolnir",
		Wake:        true,
		CreatedAtMs: 1,
		Body:        core.MailboxEventBodySubagentFinished{Report: &report},
	}
	for _, protocol := range []uint32{53, 54} {
		delivered := event
		prepareReviewOrReport(&delivered, protocol)
		wire, _ := wireOfMailboxEvent(t, delivered)
		if protocol < 54 {
			body := wire["body"].(map[string]any)
			if body["type"] != "plain_text" {
				t.Fatalf("protocol %d: body type %v", protocol, body["type"])
			}
			text := body["text"].(string)
			if !strings.Contains(text, "was not delivered") {
				t.Fatalf("%s", text)
			}
			if strings.Contains(text, "finished") {
				t.Fatalf("%s", text)
			}
		} else if !reflect.DeepEqual(delivered, event) {
			t.Fatalf("protocol %d: the event changed: %#v", protocol, delivered)
		}
	}
}

func TestAReportWithObservedFactsReachesOlderWorkersAsTextWithTheSameFacts(t *testing.T) {
	var report core.SubagentFinishedReport
	if err := json.Unmarshal([]byte(`{
		"child_session_id": "child-1",
		"task_name": "Run suites",
		"state": "completed",
		"finished": true,
		"output": "Done.",
		"report_dir": null
	}`), &report); err != nil {
		t.Fatal(err)
	}
	report.Facts = &core.WorkFacts{
		ObservedAtMs: 1,
		Processes: core.ObservedKnown(core.ProcessFacts{
			Unattributed: 0,
			Running:      1,
			Shown: []core.RunningProcess{{
				Pid:         41301,
				ElapsedSecs: 250,
				Command:     "sleep 600",
				Detached:    true,
			}},
			Omitted:    0,
			Identities: []core.ProcessIdentity{{Pid: 41301, Start: "boot:1"}},
		}),
		Worktree: core.ObservedUnavailable[core.WorktreeFacts]("not a Git repository"),
	}
	event := core.MailboxEvent{
		Key:         "report-1",
		Source:      "mjolnir",
		Wake:        true,
		CreatedAtMs: 1,
		Body:        core.MailboxEventBodySubagentFinished{Report: &report},
	}
	current := core.RelayFinishFactsProtocol
	for _, protocol := range []uint32{current - 1, current} {
		delivered := event
		prepareReviewOrReport(&delivered, protocol)
		wire, _ := wireOfMailboxEvent(t, delivered)
		if protocol < current {
			// An older worker cannot read `facts`, so it receives what the
			// daemon rendered, observed lines included.
			body := wire["body"].(map[string]any)
			if body["type"] != "plain_text" {
				t.Fatalf("protocol %d: body type %v", protocol, body["type"])
			}
			text := body["text"].(string)
			if !strings.Contains(text, "pid 41301, up 4m10s, detached from the harness: sleep 600") {
				t.Fatalf("%s", text)
			}
			if !strings.Contains(text, "Working tree: unavailable (not a Git repository)") {
				t.Fatalf("%s", text)
			}
		} else if !reflect.DeepEqual(delivered, event) {
			t.Fatalf("protocol %d: the event changed: %#v", protocol, delivered)
		}
	}
}

func TestMailboxDeliveryReconcileWakeCoalescesAndSchedules(t *testing.T) {
	var wake mailboxReconcileWake
	now := time.Now()
	wake.wakeParents("one", "one")
	wake.wakeQuestions()
	wake.scheduleRetryAt(now.Add(time.Second), false, false, "later")
	questions, unchecked, parents, startup := drainWake(&wake, now)
	if !questions || unchecked || startup || !reflect.DeepEqual(parents, []string{"one"}) {
		t.Fatalf("immediate = %v %v %v", questions, unchecked, parents)
	}
	if deadline, ok := wake.nextDeadline(); !ok || !deadline.Equal(now.Add(time.Second)) {
		t.Fatalf("deadline = %v %v", deadline, ok)
	}
	questions, unchecked, parents, startup = drainWake(&wake, now.Add(time.Second))
	if questions || unchecked || startup || !reflect.DeepEqual(parents, []string{"later"}) {
		t.Fatalf("due = %v %v %v", questions, unchecked, parents)
	}
	if _, ok := wake.nextDeadline(); ok {
		t.Fatal("deadline survived consumption")
	}
	wake.scheduleStartupRetry(time.Second)
	deadline, _ := wake.nextDeadline()
	_, _, _, startup = drainWake(&wake, deadline)
	if !startup {
		t.Fatal("startup failure was not retried at its deadline")
	}
	if _, ok := wake.nextDeadline(); ok {
		t.Fatal("startup retry was not consumed")
	}
	wake.scheduleRetry(time.Second, true, true, "failed-parent")
	deadline, _ = wake.nextDeadline()
	questions, unchecked, parents, startup = drainWake(&wake, deadline.Add(-time.Nanosecond))
	if questions || unchecked || startup || len(parents) != 0 {
		t.Fatal("retry ran before its deadline")
	}
	questions, unchecked, parents, startup = drainWake(&wake, deadline)
	if !questions || !unchecked || startup || !reflect.DeepEqual(parents, []string{"failed-parent"}) {
		t.Fatalf("retry = %v %v %v %v", questions, unchecked, parents, startup)
	}

	// Staggered deadlines must release only the entry that expired.
	wake.scheduleRetryAt(now.Add(10*time.Second), false, false, "soon")
	wake.scheduleRetryAt(now.Add(20*time.Second), true, false, "later-parent")
	wake.scheduleRetryAt(now.Add(30*time.Second), false, true)
	questions, unchecked, parents, startup = drainWake(&wake, now.Add(10*time.Second))
	if questions || unchecked || startup || !slices.Equal(parents, []string{"soon"}) {
		t.Fatalf("at 10s = %v %v %v %v, want soon only", questions, unchecked, parents, startup)
	}
	if next, ok := wake.nextDeadline(); !ok || !next.Equal(now.Add(20*time.Second)) {
		t.Fatalf("next deadline after 10s = %v %v, want +20s", next, ok)
	}
	questions, unchecked, parents, startup = drainWake(&wake, now.Add(20*time.Second))
	if !questions || unchecked || startup || !slices.Equal(parents, []string{"later-parent"}) {
		t.Fatalf("at 20s = %v %v %v %v, want questions + later-parent", questions, unchecked, parents, startup)
	}
	if next, ok := wake.nextDeadline(); !ok || !next.Equal(now.Add(30*time.Second)) {
		t.Fatalf("next deadline after 20s = %v %v, want +30s", next, ok)
	}
	questions, unchecked, parents, startup = drainWake(&wake, now.Add(30*time.Second))
	if questions || !unchecked || startup || len(parents) != 0 {
		t.Fatalf("at 30s = %v %v %v %v, want unchecked only", questions, unchecked, parents, startup)
	}
	if _, ok := wake.nextDeadline(); ok {
		t.Fatal("expected all staggered deadlines cleared")
	}

	// RejectedLogins.OnChange notifies on verdict/delivery mutations but stays
	// silent when observedThrough advances for a healthy streaming worker.
	changes := 0
	logins := core.RejectedLogins{OnChange: func() { changes++ }}
	token := "tok-1"
	pub := core.NewWorkerPublication(&token, nil, 1)
	logins.ObserveWorker("prof", "healthy", &pub)
	if changes != 1 {
		t.Fatalf("initial ObserveWorker changes = %d, want 1", changes)
	}
	pub.ObservedThrough = 2
	logins.ObserveWorker("prof", "healthy", &pub)
	if changes != 1 {
		t.Fatalf("streaming ObserveWorker without failure bumped changes to %d", changes)
	}
	cause := &core.CredentialSyncCause{SessionID: "healthy", Ordinal: 3, Reason: core.CredentialSyncReasonAuthenticationFailure, LoginFingerprint: &token}
	logins.Accept("prof", cause)
	if changes != 2 {
		t.Fatalf("Accept changes = %d, want 2", changes)
	}
	pub.ObservedThrough = 3
	logins.ObserveWorker("prof", "healthy", &pub)
	if changes != 3 {
		t.Fatalf("ObserveWorker with active failure changes = %d, want 3", changes)
	}
	logins.Conclude(&core.CredentialSyncResult{ProfileID: "prof", Trigger: cause}, nil)
	if changes != 4 {
		t.Fatalf("Conclude changes = %d, want 4", changes)
	}
}

func TestMailboxDeliveryDigestIgnoresTranscriptChunks(t *testing.T) {
	view := client.ManagedSessionView{Connected: true, Snapshot: &core.ManagedSessionSnapshot{}}
	before := mailboxDigest(view)
	view.Snapshot.Materialized.AppliedEventOrdinal = 42
	view.Snapshot.Materialized.AppliedEventDigest = "stream"
	if got := mailboxDigest(view); got != before {
		t.Fatalf("streaming changed mailbox digest: %+v", got)
	}
	view.Snapshot.Materialized.LastTurnOutcome = &core.MaterializedTurnOutcome{CompletedOrdinal: 43}
	if got := mailboxDigest(view); got == before {
		t.Fatal("turn completion did not change digest")
	}
}

func TestMailboxDeliveryStartupMaintenanceDoesNotRepeatWhenIdle(t *testing.T) {
	if !isolatedTestStore(t, "daemon::mailbox_delivery") {
		return
	}
	workspace, err := store.CreateWorkspace("mailbox startup")
	if err != nil {
		t.Fatal(err)
	}
	record := runtimeTestSession("archived-primary", workspace.ID, core.SessionStateStopped)
	record.Archived = true
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	conn, err := store.OpenConnection(store.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Exec("PRAGMA busy_timeout = 5000"); err != nil {
		t.Fatal(err)
	}
	insert := func(key string) {
		t.Helper()
		if _, err := conn.Exec(`INSERT INTO mailbox_outbox(event_key,target_session_id,event_json,wake,unpark,created_at) VALUES (?1,'archived-primary','{"body":{"type":"github_comment"}}',0,0,'now')`, key); err != nil {
			t.Fatal(err)
		}
	}
	count := func(key string) int {
		t.Helper()
		var n int
		if err := conn.QueryRow("SELECT count(*) FROM mailbox_outbox WHERE event_key=?1 AND accepted_at IS NULL", key).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	insert("legacy")
	state := testRuntimeStateLoadingTheStore(t)
	stop, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- mailboxDeliveryRun(t.Context(), state, state.sessionManager, stop) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	deadline := time.Now().Add(10 * time.Second)
	for count("legacy") != 0 {
		if time.Now().After(deadline) {
			t.Fatal("startup cleanup did not run")
		}
		time.Sleep(10 * time.Millisecond)
	}
	insert("after-startup")
	time.Sleep(workerSweep + 250*time.Millisecond)
	if count("after-startup") != 1 {
		t.Fatal("idle delivery repeated startup cleanup")
	}
}

func TestMailboxDeliveryWakeScopedToTargetsAndReadinessChanges(t *testing.T) {
	_ = store.DrainChangedMailboxTargets()
	_, _ = store.DrainMailboxDeliveryWake()
	_ = store.DrainSubagentQuestionsChanged()

	store.NotifySubagentQuestionsChanged()
	if targets, full := store.DrainMailboxDeliveryWake(); full || len(targets) != 0 {
		t.Fatalf("question wake unexpectedly requested delivery: targets=%v full=%v", targets, full)
	}
	if !store.DrainSubagentQuestionsChanged() {
		t.Fatal("expected pending subagent question wake")
	}

	store.NotifyMailboxTargetChanged("a")
	store.NotifyMailboxDeliveryTargetChanged("b")
	targets, full := store.DrainMailboxDeliveryWake()
	slices.Sort(targets)
	if full || !slices.Equal(targets, []string{"a", "b"}) {
		t.Fatalf("delivery wake = (%v, %v), want ([a b], false)", targets, full)
	}
	if reportTargets := store.DrainChangedMailboxTargets(); !slices.Equal(reportTargets, []string{"a"}) {
		t.Fatalf("report targets = %v, want [a]", reportTargets)
	}

	store.NotifyMailboxTargetChanged("a")
	store.NotifyMailboxOutboxChanged()
	if targets, full := store.DrainMailboxDeliveryWake(); !full || len(targets) != 0 {
		t.Fatalf("global wake = (%v, %v), want (nil, true)", targets, full)
	}

	var zero mailboxActorDigest
	disconnected := mailboxDigest(client.ManagedSessionView{Connected: false})
	if zero.deliveryChanged(disconnected) {
		t.Fatal("initial disconnected view without protocol should not wake delivery")
	}
	proto := uint32(core.RelayStructuredMailboxProtocol)
	connected := mailboxDigest(client.ManagedSessionView{
		Connected: true,
		Snapshot: &core.ManagedSessionSnapshot{
			Operational: core.NewSharedSnapshot(core.RelayOperationalState{RelayProtocolVersion: &proto}),
		},
	})
	if !disconnected.deliveryChanged(connected) {
		t.Fatal("connecting with protocol should wake delivery")
	}
	turnDone := connected
	turnDone.hasLast, turnDone.last = true, 42
	if connected.deliveryChanged(turnDone) {
		t.Fatal("non-readiness digest change should not wake delivery")
	}

	retries := map[string]core.RecipientDelivery{"stuck-b": {}, "stuck-a": {}}
	if got, full, run := nextDeliveryQuery(true, false, false, nil, retries); !run || full || !slices.Equal(got, []string{"stuck-a", "stuck-b"}) {
		t.Fatalf("retry timer query = (%v, %v, %v), want ([stuck-a stuck-b], false, true)", got, full, run)
	}
	if got, full, run := nextDeliveryQuery(true, false, true, nil, retries); !run || !full || got != nil {
		t.Fatalf("retry timer after error = (%v, %v, %v), want (nil, true, true)", got, full, run)
	}
	if got, full, run := nextDeliveryQuery(false, true, false, []string{"a"}, retries); !run || !full || got != nil {
		t.Fatalf("global wake query = (%v, %v, %v), want (nil, true, true)", got, full, run)
	}
	if got, full, run := nextDeliveryQuery(false, false, true, []string{"b", "a", "b"}, retries); !run || full || !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("targeted wake query = (%v, %v, %v), want ([a b], false, true)", got, full, run)
	}
	if got, full, run := nextDeliveryQuery(false, false, false, nil, retries); run || full || got != nil {
		t.Fatalf("idle query = (%v, %v, %v), want (nil, false, false)", got, full, run)
	}

	state := testRuntimeState(t)
	parent := runtimeTestSession("parent", "ws", core.SessionStateRunning)
	child := runtimeTestSession("child", "ws", core.SessionStateRunning)
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		relation := core.SubagentRecord{ParentSessionID: parent.ID, ChildSessionID: child.ID}
		owner.controller().State.Sessions.Insert(parent.ID, parent)
		owner.controller().State.Sessions.Insert(child.ID, child)
		owner.controller().State.Subagents.Insert(child.ID, core.SubagentMetadataFrom(&relation))
		return struct{}{}
	})
	withHandback := mailboxActorDigest{connected: true, hasSnapshot: true, requests: core.NewSharedSnapshot([]core.SubagentToolRequest{{RequestID: "hb-1"}})}
	clearedHandback := mailboxActorDigest{connected: true, hasSnapshot: true}
	state.wakeMailboxActorChange(child.ID, withHandback, clearedHandback)
	_, _, parents, _ := drainWake(&state.mailboxWake, time.Now())
	if !slices.Equal(parents, []string{parent.ID}) {
		t.Fatalf("clearing child handback queue woke parents %v, want [%s]", parents, parent.ID)
	}
}

func TestMailboxScopedWakesAndRetries(t *testing.T) {
	var wake mailboxReconcileWake
	now := time.Now()
	wake.scheduleChildAt(now.Add(time.Second), "parent", "a")
	wake.scheduleChildAt(now.Add(2*time.Second), "parent", "b")
	_, _, targets, _ := wake.drainScopes(now.Add(time.Second))
	if _, ok := targets["parent"].children["a"]; !ok || len(targets["parent"].children) != 1 {
		t.Fatalf("first retry: %#v", targets)
	}
	if at, ok := wake.nextDeadline(); !ok || !at.Equal(now.Add(2*time.Second)) {
		t.Fatalf("second deadline: %v %v", at, ok)
	}
	wake.wakeChild("parent", "c")
	wake.wakeParents("parent")
	wake.wakeChild("parent", "d")
	_, _, targets, _ = wake.drainScopes(now.Add(time.Second))
	if target := targets["parent"]; !target.full || len(target.children) != 0 {
		t.Fatalf("full wake: %#v", target)
	}
	if at, ok := wake.nextDeadline(); !ok || !at.Equal(now.Add(2*time.Second)) {
		t.Fatal("full wake lost a later child retry")
	}
}

// A parent whose reports keep failing is retried further apart each time, up
// to the ceiling, and starts over at the sweep once a reconcile works.
func TestParentReportRetryBacksOffAndRestartsAfterSuccess(t *testing.T) {
	var wake mailboxReconcileWake
	var waits []time.Duration
	for range 6 {
		waits = append(waits, wake.parentBackoff("parent"))
	}
	want := []time.Duration{5 * time.Second, 10 * time.Second, 20 * time.Second, 30 * time.Second, 30 * time.Second, 30 * time.Second}
	if !slices.Equal(waits, want) {
		t.Fatalf("waits = %v, want %v", waits, want)
	}
	if other := wake.parentBackoff("other"); other != workerSweep {
		t.Fatalf("another parent's first failure waits %v, want %v", other, workerSweep)
	}
	wake.parentReconciled("parent")
	if again := wake.parentBackoff("parent"); again != workerSweep {
		t.Fatalf("first failure after a success waits %v, want %v", again, workerSweep)
	}
}

func drainWake(wake *mailboxReconcileWake, now time.Time) (bool, bool, []string, bool) {
	questions, unchecked, targets, startup := wake.drainScopes(now)
	var parents []string
	for parent := range targets {
		parents = append(parents, parent)
	}
	slices.Sort(parents)
	return questions, unchecked, parents, startup
}

func TestReviewCheckinCardProtocolFallsBackToRenderedText(t *testing.T) {
	target := core.ReviewCheckinTargetCard
	round := uint32(3)
	event := core.MailboxEvent{Body: core.MailboxEventBodyReviewVerdict{Repository: "/repo", Verdict: core.ReviewVerdictFindings{Synthesis: "finding", Evidence: core.ReviewPassEvidence{ChainRound: &round, Checkin: &target}}}}
	old := event
	prepareReviewOrReport(&old, core.RelayReviewCheckinCardProtocol-1)
	plain, ok := old.Body.(core.MailboxEventBodyPlainText)
	if !ok || !strings.Contains(plain.Text, "propose_decision") {
		t.Fatalf("legacy delivery: %#v", old.Body)
	}
	current := event
	prepareReviewOrReport(&current, core.RelayReviewCheckinCardProtocol)
	if plain, ok := current.Body.(core.MailboxEventBodyPlainText); !ok || !strings.Contains(plain.Text, "propose_decision") {
		t.Fatalf("current delivery: %#v", current.Body)
	}
}

func TestChangedMailboxTargetsSkipParentFullWake(t *testing.T) {
	state := testRuntimeState(t)
	parent := runtimeTestSession("parent", "ws", core.SessionStateRunning)
	child := runtimeTestSession("child", "ws", core.SessionStateRunning)
	grandchild := runtimeTestSession("grandchild", "ws", core.SessionStateRunning)
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		childRel := core.SubagentRecord{ParentSessionID: parent.ID, ChildSessionID: child.ID}
		grandRel := core.SubagentRecord{ParentSessionID: child.ID, ChildSessionID: grandchild.ID}
		owner.controller().State.Sessions.Insert(parent.ID, parent)
		owner.controller().State.Sessions.Insert(child.ID, child)
		owner.controller().State.Sessions.Insert(grandchild.ID, grandchild)
		owner.controller().State.Subagents.Insert(child.ID, core.SubagentMetadataFrom(&childRel))
		owner.controller().State.Subagents.Insert(grandchild.ID, core.SubagentMetadataFrom(&grandRel))
		owner.indexes = recordIndexesBootstrap(&owner.controller().State)
		return struct{}{}
	})

	if got := addChangedMailboxReportTargets(state, nil, []string{parent.ID}); len(got) != 0 {
		t.Fatalf("parent own target woke %#v, want empty", got)
	}
	gotChild := addChangedMailboxReportTargets(state, nil, []string{child.ID})
	if len(gotChild) != 1 || gotChild[parent.ID].full || len(gotChild[parent.ID].children) != 1 {
		t.Fatalf("orchestrator child target woke %#v, want only parent->child", gotChild)
	}
	if _, ok := gotChild[parent.ID].children[child.ID]; !ok {
		t.Fatalf("orchestrator child target missing child entry: %#v", gotChild)
	}
	gotGrand := addChangedMailboxReportTargets(state, nil, []string{grandchild.ID})
	if gotGrand[child.ID].full || gotGrand[parent.ID].full {
		t.Fatalf("grandchild target promoted to full wake: %#v", gotGrand)
	}
	if _, ok := gotGrand[child.ID].children[grandchild.ID]; !ok {
		t.Fatalf("grandchild target missing child->grandchild: %#v", gotGrand)
	}
	if _, ok := gotGrand[parent.ID].children[child.ID]; !ok {
		t.Fatalf("grandchild target missing parent->child: %#v", gotGrand)
	}

	existing := reportTargets{parent.ID: {full: true}}
	merged := addChangedMailboxReportTargets(state, existing, []string{child.ID})
	if !merged[parent.ID].full {
		t.Fatalf("merging child wake cleared full wake: %#v", merged)
	}

	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		state.wakeMailboxSessionLocked(owner, child.ID)
		return struct{}{}
	})
	_, _, woke, _ := state.mailboxWake.drainScopes(time.Now())
	if !woke[child.ID].full {
		t.Fatalf("session lifecycle wake should keep full scope for target parent: %#v", woke)
	}
	if woke[parent.ID].full || len(woke[parent.ID].children) != 1 {
		t.Fatalf("session lifecycle wake should scope enclosing parent to child: %#v", woke)
	}
	if _, ok := woke[parent.ID].children[child.ID]; !ok {
		t.Fatalf("session lifecycle wake missing parent->child: %#v", woke)
	}
}

func TestFinishedKeyRetirementSingleFlightDoesNotBlockOtherParents(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tasks := &finishedKeyRetirements{inFlight: map[string]struct{}{}}
		release := make(chan struct{})
		started := make(chan string, 3)
		tasks.start(context.Background(), "slow", func(context.Context) error { started <- "slow"; <-release; return nil })
		tasks.start(context.Background(), "slow", func(context.Context) error { started <- "duplicate"; return nil })
		tasks.start(context.Background(), "other", func(context.Context) error { started <- "other"; return nil })
		synctest.Wait()
		close(started)
		got := map[string]bool{}
		for id := range started {
			got[id] = true
		}
		if len(got) != 2 || !got["slow"] || !got["other"] {
			t.Fatalf("started %v", got)
		}
		close(release)
		synctest.Wait()
		tasks.mu.Lock()
		remaining := len(tasks.inFlight)
		tasks.mu.Unlock()
		if remaining != 0 {
			t.Fatalf("%d slots remain", remaining)
		}
	})
}

type finishedPinPageFake struct {
	calls   []string
	retired []core.FinishedKeyPin
}

func (f *finishedPinPageFake) ListPinnedFinishedKeys(_ context.Context, after string) (core.RelayResponsePayloadPinnedFinishedKeys, error) {
	f.calls = append(f.calls, after)
	switch after {
	case "":
		return core.RelayResponsePayloadPinnedFinishedKeys{Pins: []core.FinishedKeyPin{{EventKey: "a", PinID: "p1"}}, NextAfter: "a"}, nil
	case "a":
		return core.RelayResponsePayloadPinnedFinishedKeys{Pins: []core.FinishedKeyPin{{EventKey: "b", PinID: "p2"}}, NextAfter: "b"}, nil
	default:
		return core.RelayResponsePayloadPinnedFinishedKeys{}, nil
	}
}
func (f *finishedPinPageFake) RetireFinishedKeys(_ context.Context, pins []core.FinishedKeyPin) error {
	f.retired = append(f.retired, pins...)
	return nil
}
func TestFinishedPinPagingPassesUnsettledFront(t *testing.T) {
	pager := &finishedPinPageFake{}
	err := retireFinishedPages(context.Background(), pager, func(pins []core.FinishedKeyPin) ([]core.FinishedKeyPin, error) {
		if pins[0].EventKey == "a" {
			return nil, nil
		}
		return pins, nil
	})
	if err != nil || !slices.Equal(pager.calls, []string{"", "a", "b"}) || !slices.Equal(pager.retired, []core.FinishedKeyPin{{EventKey: "b", PinID: "p2"}}) {
		t.Fatalf("calls=%v retired=%v err=%v", pager.calls, pager.retired, err)
	}
}
