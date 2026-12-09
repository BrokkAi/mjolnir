package daemon

import (
	"reflect"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestStartupConfigurationRetriesUnderTheSameCommandID(t *testing.T) {
	view := continuationTestView("session-1", false)
	op := readyViewOperational(t, "gpt-5-codex")
	view.Snapshot.Operational = core.NewSharedSnapshot(op)
	script := &parkingScript{submitted: core.NewUnbounded[parkingSubmission]()}
	session := &parkingScriptedSession{parkingViewSession: parkingViewSession{id: "session-1", view: view}, script: script, ordinal: 12}
	handle := client.NewSessionHandle(session)
	for range 2 {
		ordinal, accepted, err := configureStartup(t.Context(), &handle, "startup:model", "model", "gpt-5-codex", false)
		if err != nil || !accepted || ordinal != 12 {
			t.Fatalf("configure = %d, %v, %v", ordinal, accepted, err)
		}
	}
	want := parkingSubmission{commandID: "startup:model", command: core.RelayCommandSetConfig{Key: "model", Value: "gpt-5-codex"}}
	for range 2 {
		submission, ok, _ := script.submitted.TryRecv()
		if !ok || !reflect.DeepEqual(submission, want) {
			t.Fatalf("submission = %#v, want %#v", submission, want)
		}
	}
	if _, ok, _ := script.submitted.TryRecv(); ok {
		t.Fatal("extra submission")
	}
}
