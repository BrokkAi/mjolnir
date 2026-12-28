package daemon

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// A provider's reset is counted from the end of the turn on this host's clock,
// whatever the worker's clock says (#2277).
func TestAStatedQuotaResetIsReadOnThisHostsClock(t *testing.T) {
	if !isolatedTestStore(t, quotaTestsModule) {
		return
	}
	config := core.DefaultConfig()
	config.Profiles = map[string]core.HarnessProfile{"claude": core.NewHarnessProfile(core.HarnessKindClaude, t.TempDir())}
	session := runtimeTestSession("one", "workspace", core.SessionStateRunning)
	session.LastProfile = "claude"
	session.HarnessKind = core.HarnessKindClaude
	stateData := core.NewStateState()
	stateData.Sessions.Insert("one", session)
	state := testRuntimeStateWith(t, controller.Controller{Config: config, State: stateData})
	clockTime := func(ms int64) string { return time.UnixMilli(ms).UTC().Format("3:04pm") + " (UTC)" }
	const (
		exchange  = 200 * time.Millisecond
		wait      = 2 * time.Hour
		clockAway = 30 * time.Minute
	)
	for _, worker := range []struct {
		name       string
		skew       time.Duration
		sendsClock bool
	}{
		{"same clock", 0, true},
		{"worker ahead", time.Hour, true},
		{"worker behind", -time.Hour, true},
		{"older worker, same clock", 0, false},
		{"older worker, ahead", time.Hour, false},
	} {
		// Each view is of a turn that ended just now with the stated reset.
		for source, view := range map[string]func(reset string, endedMs int64) client.ManagedSessionView{
			"provider message": func(reset string, endedMs int64) client.ManagedSessionView {
				v := continuationTestView("one", true)
				turn := v.Snapshot.Materialized.LastTurnOutcome
				turn.CompletedAtMs = endedMs
				turn.Diagnostic = &core.TurnDiagnostic{Message: "Quota reached. Resets " + reset}
				return v
			},
			// The provider's message is read first and on its own (#3236): a
			// reply that says "reset", states another reset, or is too long to
			// read does not hide it.
			"provider message after a reply that says reset": func(reset string, endedMs int64) client.ManagedSessionView {
				v := quotaClockView(t, "I'll reset the test fixture first.", endedMs)
				v.Snapshot.Materialized.LastTurnOutcome.Diagnostic = &core.TurnDiagnostic{Message: "Quota reached. Resets " + reset}
				return v
			},
			"provider message after a reply that states a reset": func(reset string, endedMs int64) client.ManagedSessionView {
				v := quotaClockView(t, "The quota resets in 5m.", endedMs)
				v.Snapshot.Materialized.LastTurnOutcome.Diagnostic = &core.TurnDiagnostic{Message: "Quota reached. Resets " + reset}
				return v
			},
			"provider message after a long reply": func(reset string, endedMs int64) client.ManagedSessionView {
				v := quotaClockView(t, strings.Repeat("Checking the tests. ", core.AssistantBytes/10), endedMs)
				v.Snapshot.Materialized.LastTurnOutcome.Diagnostic = &core.TurnDiagnostic{Message: "Quota reached. Resets " + reset}
				return v
			},
			"provider reset value": func(reset string, endedMs int64) client.ManagedSessionView {
				v := continuationTestView("one", true)
				turn := v.Snapshot.Materialized.LastTurnOutcome
				turn.CompletedAtMs = endedMs
				turn.Diagnostic = &core.TurnDiagnostic{Message: "Quota reached.", ResetAt: &reset}
				return v
			},
			"self-started turn": func(reset string, endedMs int64) client.ManagedSessionView {
				v := continuationSelfStarted("one", "Quota reached. Resets "+reset)
				v.Snapshot.Operational.Mut().Continuation.HarnessTurn.SettledAtMs = endedMs
				return v
			},
		} {
			t.Run(worker.name+"/"+source, func(t *testing.T) {
				plan := func(reset func(nowMs int64) string) (recovery core.QuotaRecovery, before, after int64) {
					t.Helper()
					before = core.EpochMillis()
					workerMs := before + worker.skew.Milliseconds()
					v := view(reset(before), workerMs)
					continuationQuotaAssessed(&v)
					if worker.sendsClock {
						v.Snapshot.Clock = core.NewWorkerClock(before-exchange.Milliseconds(), workerMs, before)
					}
					planned, err := prepare(t.Context(), state, "one", &v, false)
					if err != nil {
						t.Fatal(err)
					}
					waiting, ok := planned.(planWait)
					if !ok {
						t.Fatalf("plan = %#v, want a Wait", planned)
					}
					return waiting.value, before, core.EpochMillis()
				}
				scheduled := func(what string, recovery core.QuotaRecovery, earliest, latest int64) {
					t.Helper()
					if recovery.ResetAtMs == nil || recovery.RetryAtMs == nil {
						t.Fatalf("%s scheduled no retry: %s", what, recovery.Notice)
					}
					if reset := *recovery.ResetAtMs; reset < earliest || reset > latest || *recovery.RetryAtMs != reset+60_000 {
						t.Fatalf("%s resets %d ms after the expected time and retries at %d", what, reset-earliest, *recovery.RetryAtMs)
					}
				}
				// A provider states a duration only in its message.
				if source != "provider reset value" {
					recovery, before, after := plan(func(int64) string { return "in 2h" })
					// The deadline is in whole seconds.
					scheduled("a duration", recovery, before-exchange.Milliseconds()-1000+wait.Milliseconds(), after+wait.Milliseconds())
				}
				// A time of day still ahead is today's, though a worker an hour
				// ahead is already past it.
				recovery, before, _ := plan(func(nowMs int64) string { return clockTime(nowMs + clockAway.Milliseconds()) })
				today := time.UnixMilli(before + clockAway.Milliseconds()).UTC().Truncate(time.Minute).UnixMilli()
				scheduled("a time of day ahead", recovery, today, today)
				// One already past is tomorrow's, too far off for a retry, though a
				// worker an hour behind has not reached it.
				recovery, _, _ = plan(func(nowMs int64) string { return clockTime(nowMs - clockAway.Milliseconds()) })
				if recovery.RetryAtMs != nil || !strings.Contains(recovery.Notice, "more than 16 hours away") {
					t.Fatalf("a time of day already past: %+v", recovery)
				}
			})
		}
	}
}

// quotaClockView is continuationTestView's turn, ended at endedMs, with reply
// as the agent's reply.
func quotaClockView(t *testing.T, reply string, endedMs int64) client.ManagedSessionView {
	t.Helper()
	v := continuationTestView("one", true)
	chunk, err := json.Marshal(map[string]any{"content": map[string]string{"type": "text", "text": reply}})
	if err != nil {
		t.Fatal(err)
	}
	v.Snapshot.Materialized.Transcript[1].Body = core.TranscriptBodyAgent{Chunks: []json.RawMessage{chunk}}
	v.Snapshot.Materialized.LastTurnOutcome.CompletedAtMs = endedMs
	return v
}
