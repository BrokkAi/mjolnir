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

	"github.com/BrokkAi/mjolnir/go/internal/core"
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
func TestDeliveryWakesDoNotRunOrPostponePeriodicReconciliation(t *testing.T) {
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
				t.Fatalf("a publication ran or postponed maintenance: %+v", got)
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

		// Slow maintenance coalesces missed sweeps instead of replaying them.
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
