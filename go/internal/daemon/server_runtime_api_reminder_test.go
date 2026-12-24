package daemon

import (
	"reflect"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func reminderBackend() (*ApiBackend, *parkingScript) {
	view := client.ManagedSessionView{}
	script := &parkingScript{submitted: async.NewUnbounded[parkingSubmission]()}
	session := &parkingScriptedSession{parkingViewSession: parkingViewSession{id: "child-1", view: view}, script: script, ordinal: 1}
	backend := NewApiBackend(client.NewSessionControl(parkingScriptedControl{session: session}), func(string) (core.SessionState, bool) { return core.SessionStateRunning, true }, apiNoExports{})
	return &backend, script
}

func TestAChildWithoutTheToolOrWithQueuedWorkIsNotReminded(t *testing.T) {
	backend, script := reminderBackend()
	turn := finishedTurnOutcome("task")
	liveness := core.Liveness{Known: true}
	for _, spec := range []struct {
		tool     bool
		inFlight []string
	}{{false, nil}, {true, []string{"api-next"}}} {
		nudge, err := backend.RemindSubagentToHandBack(t.Context(), "child-1", spec.tool, &turn, &liveness, spec.inFlight, false)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := nudge.(ReportNudgeNotOwed); !ok {
			t.Fatalf("nudge = %#v", nudge)
		}
	}
	if _, ok, _ := script.submitted.TryRecv(); ok {
		t.Fatal("prompt reached child")
	}
}

func TestAChildThatOwesItsReportIsRemindedOnce(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	backend, script := reminderBackend()
	turn := finishedTurnOutcome("task")
	liveness := core.Liveness{Known: true}
	nudge, err := backend.RemindSubagentToHandBack(t.Context(), "child-1", true, &turn, &liveness, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := nudge.(ReportNudgePending); !ok {
		t.Fatalf("nudge = %#v", nudge)
	}
	sent, ok, _ := script.submitted.TryRecv()
	if !ok {
		t.Fatal("reminder absent")
	}
	if !core.IsHandbackReminder(sent.commandID) {
		t.Fatalf("command id = %q", sent.commandID)
	}
	want := core.RelayCommandHandbackReminder{CompletedCommandID: "task", CompletedOrdinal: turn.CompletedOrdinal, Running: []string{}}
	if !reflect.DeepEqual(sent.command, want) {
		t.Fatalf("command = %#v, want %#v", sent.command, want)
	}
	report, err := store.LoadSubagentReport("child-1")
	if err != nil {
		t.Fatal(err)
	}
	if report.Reminder == nil || report.Reminder.CommandID != sent.commandID || report.Reminder.ForCommandID != "task" {
		t.Fatalf("report = %#v", report)
	}
	nudge, err = backend.RemindSubagentToHandBack(t.Context(), "child-1", true, &turn, &liveness, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := nudge.(ReportNudgePending); !ok {
		t.Fatalf("second nudge = %#v", nudge)
	}
	if _, ok, _ := script.submitted.TryRecv(); ok {
		t.Fatal("reminder submitted twice")
	}
}
