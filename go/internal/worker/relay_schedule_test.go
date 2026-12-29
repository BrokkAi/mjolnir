package worker

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestRelayScheduledWakesSurviveReopen(t *testing.T) {
	root := core.ShortTempDir(t)
	path := filepath.Join(root, UtilMCPSocket)
	const reason = "check deployment progress"
	withService := func(check func(*RelayCell)) {
		relay := utilMCPTestRelay(t, root)
		defer relay.Close()
		guard := utilMCPTestService(t, root, relay, newDispatchWakeChannel())
		defer guard.Shutdown()
		check(relay)
	}
	var id string
	withService(func(relay *RelayCell) {
		job := utilMCPTestRPC(t, path, "cron_create", map[string]any{"cron": "0 0 29 2 *", "prompt": "leap", "recurring": false})
		var ok bool
		id, ok = job["id"].(string)
		if !ok || id == "" {
			t.Fatalf("missing cron ID in %v", job)
		}
		utilMCPTestRPC(t, path, "schedule_wakeup", map[string]any{"delay_seconds": 3600, "reason": reason, "prompt": "report status"})
		operational := RelayReadValue(relay, (*DurableRelay).OperationalState)
		if len(operational.ScheduledWakes) != 2 || len(operational.BackgroundCommands) != 0 {
			t.Errorf("got %d scheduled wakes and %d running commands, want 2 and 0", len(operational.ScheduledWakes), len(operational.BackgroundCommands))
		}
		state, err := json.Marshal(operational)
		if err != nil {
			t.Fatal(err)
		}
		for _, label := range []string{id, reason} {
			if !bytes.Contains(state, []byte(label)) {
				t.Errorf("operational state missing scheduled wake %q", label)
			}
		}
	})
	withService(func(_ *RelayCell) {
		jobs, _ := utilMCPTestRPC(t, path, "cron_list", map[string]any{})["jobs"].([]any)
		if len(jobs) != 1 || jobs[0].(map[string]any)["id"] != id {
			t.Errorf("after reopen got jobs %v, want cron %q", jobs, id)
		}
		stop := utilMCPTestRPC(t, path, "schedule_wakeup", map[string]any{"stop": true})
		if got := stop["cancelled_wakeups"]; got != float64(1) {
			t.Errorf("after reopen cancelled %v timers, want 1", got)
		}

		utilMCPTestRPC(t, path, "cron_delete", map[string]any{"id": id})
	})
	withService(func(_ *RelayCell) {
		if jobs := utilMCPTestRPC(t, path, "cron_list", map[string]any{})["jobs"].([]any); len(jobs) != 0 {
			t.Errorf("deleted cron returned after reopen: %v", jobs)
		}
		if got := utilMCPTestRPC(t, path, "schedule_wakeup", map[string]any{"stop": true})["cancelled_wakeups"]; got != float64(0) {
			t.Errorf("after reopen cancelled %v timers, want 0", got)
		}
	})
}

// Interrupt a firing on either side of the SQLite commit. No dispatcher or
// service is running, so only the journal can carry the occurrence across.
func TestScheduledWakeCommitTransfersOwnershipToMailbox(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 35, 30, 0, time.Local)
	missed := now.Add(-3 * time.Hour).UnixMilli()
	expires := now.Add(time.Hour).UnixMilli()
	final := now.Truncate(time.Minute).Add(time.Minute).UnixMilli()
	for _, job := range []core.ScheduledWake{
		{ID: "wakeup-test", Reason: "timer", Prompt: "report", NextFireAtMs: missed},
		{ID: "once", Cron: "* * * * *", Prompt: "once", NextFireAtMs: missed},
		{ID: "recurring", Cron: "* * * * *", Prompt: "repeat", Recurring: true, NextFireAtMs: missed, ExpiresAtMs: &expires},
		{ID: "last-tick", Cron: "* * * * *", Prompt: "last", Recurring: true, NextFireAtMs: missed, ExpiresAtMs: &final},
	} {
		t.Run(job.ID, func(t *testing.T) {
			root := t.TempDir()
			open := func() *DurableRelay { return rtMust(openRelay(t, root, session, "test")) }
			r := open()
			next := r.snapshot.Clone()
			next.ScheduledWakes = []core.ScheduledWake{job}
			rtNoErr(r.commitSnapshot(next))
			r.injectCommitWriteFault()
			if sent, err := r.fireScheduledWake(job, now); err == nil || sent {
				t.Fatalf("failed write sent=%v err=%v", sent, err)
			}
			r.Shutdown()

			r = open()
			if len(r.snapshot.PendingMailboxEvents) != 0 || !reflect.DeepEqual(r.snapshot.ScheduledWakes, []core.ScheduledWake{job}) {
				t.Fatalf("rollback left mail=%v schedules=%v", r.snapshot.PendingMailboxEvents, r.snapshot.ScheduledWakes)
			}
			if !rtMust(r.fireScheduledWake(job, now)) {
				t.Fatal("restored job did not fire")
			}
			r.Shutdown()

			r = open()
			if rtMust(r.fireScheduledWake(job, now)) {
				t.Fatal("stale timer fired twice")
			}
			mail := r.snapshot.PendingMailboxEvents
			if len(mail) != 1 || !mail[0].Wake || mail[0].Source != core.UtilMCPServer {
				t.Fatalf("restored mail = %+v", mail)
			}
			jobs := r.snapshot.ScheduledWakes
			if job.ID == "recurring" {
				if len(jobs) != 1 || jobs[0].NextFireAtMs != now.Truncate(time.Minute).Add(time.Minute).UnixMilli() || *jobs[0].ExpiresAtMs != expires {
					t.Fatalf("missed ticks did not coalesce to the next minute: %+v", jobs)
				}
			} else if len(jobs) != 0 {
				t.Fatalf("finished job still scheduled: %+v", jobs)
			}
		})
	}
}

// A recurring cron with no next occurrence is retired by its last wake. The
// ERROR that says so is logged once, when that retirement is durable, not at
// each attempt of a wake that is refused or fails to commit and is retried.
func TestCronWithoutNextOccurrenceLogsErrorOnceAfterRetirement(t *testing.T) {
	logs := newRuntimeRelayCapturedLog()
	t.Cleanup(testSupportUseSlog(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))))
	const message = `msg="cron has no next occurrence; retiring after this wake"`
	now := time.Now()
	job := core.ScheduledWake{ID: "never", Cron: "0 0 31 2 *", Recurring: true, Prompt: "never", NextFireAtMs: now.Add(-time.Minute).UnixMilli()}
	r := rtMust(openRelay(t, t.TempDir(), session, "test"))
	defer r.Shutdown()
	next := r.snapshot.Clone()
	next.ScheduledWakes = []core.ScheduledWake{job}
	rtNoErr(r.commitSnapshot(next))

	r.injectCommitWriteFault()
	if sent, err := r.fireScheduledWake(job, now); err == nil || sent {
		t.Fatalf("failed write sent=%v err=%v", sent, err)
	}
	if output, _ := logs.current(); strings.Contains(output, message) || len(r.snapshot.ScheduledWakes) != 1 {
		t.Fatalf("a wake that did not commit reported a retirement: schedules=%v log=%s", r.snapshot.ScheduledWakes, output)
	}
	if !rtMust(r.fireScheduledWake(job, now)) {
		t.Fatal("the retried wake did not fire")
	}
	output, _ := logs.current()
	if got := strings.Count(output, message); got != 1 || !strings.Contains(output, "level=ERROR "+message) {
		t.Errorf("logged the retirement %d times, want one ERROR: %s", got, output)
	}
	if len(r.snapshot.ScheduledWakes) != 0 || len(r.snapshot.PendingMailboxEvents) != 1 {
		t.Errorf("after the retry schedules=%v mail=%v", r.snapshot.ScheduledWakes, r.snapshot.PendingMailboxEvents)
	}
}

func TestScheduledWakeAlreadyInMailboxRetiresOnReopen(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	job := core.ScheduledWake{ID: "wakeup-test", Reason: "timer", Prompt: "report", NextFireAtMs: now.UnixMilli()}
	r := rtMust(openRelay(t, root, session, "test"))
	next := r.snapshot.Clone()
	next.ScheduledWakes = []core.ScheduledWake{job}
	next.PendingMailboxEvents = []core.MailboxEvent{{
		Key: job.ID, Source: core.UtilMCPServer, Wake: true,
		Body: core.MailboxEventBodyPlainText{Text: scheduledWakeText(job.Reason, job.Prompt)},
	}}
	rtNoErr(r.commitSnapshot(next))
	if rtMust(r.fireScheduledWake(job, now)) {
		t.Fatal("duplicate wake was sent again")
	}
	r.Shutdown()
	r = rtMust(openRelay(t, root, session, "test"))
	if len(r.snapshot.ScheduledWakes) != 0 || len(r.snapshot.PendingMailboxEvents) != 1 {
		t.Fatalf("duplicate acceptance left schedules=%+v mail=%+v", r.snapshot.ScheduledWakes, r.snapshot.PendingMailboxEvents)
	}
}

func TestScheduledWakeExpiryAndServiceRecovery(t *testing.T) {
	root := core.ShortTempDir(t)
	now := time.Now()
	expired := now.Add(-time.Hour).UnixMilli()
	missed := now.Add(-2 * time.Hour).UnixMilli()
	r := rtMust(openRelay(t, root, "test-session", "test"))
	next := r.snapshot.Clone()
	next.ScheduledWakes = []core.ScheduledWake{
		{ID: "expired", Cron: "* * * * *", Recurring: true, Prompt: "expired", NextFireAtMs: missed, ExpiresAtMs: &expired},
		{ID: "expired-once", Cron: "* * * * *", Prompt: "expired", NextFireAtMs: missed, ExpiresAtMs: &expired},
		{ID: "wakeup-due", Reason: "check", Prompt: "due", NextFireAtMs: missed},
	}
	rtNoErr(r.commitSnapshot(next))
	r.Shutdown()
	cell := utilMCPTestRelay(t, root)
	wake := newDispatchWakeChannel()
	guard := utilMCPTestService(t, root, cell, wake)
	select {
	case <-wake.wakes:
	case <-time.After(5 * time.Second):
		t.Error("service did not arm a restored wake")
	}
	guard.Shutdown()
	cell.Close()
	r = rtMust(openRelay(t, root, "test-session", "test"))
	if len(r.snapshot.ScheduledWakes) != 0 || len(r.snapshot.PendingMailboxEvents) != 1 || r.snapshot.PendingMailboxEvents[0].Key != "wakeup-due" {
		t.Fatalf("after restart schedules=%+v mail=%+v", r.snapshot.ScheduledWakes, r.snapshot.PendingMailboxEvents)
	}
}
