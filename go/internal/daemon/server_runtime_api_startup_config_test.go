package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestStartupConfigurationRetriesUnderTheSameCommandID(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	manager := newTestRemoteManager(t, "session-1")
	session := apiParentRecord("session-1", "parent")
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	state := durableRuntimeStateWithManager(t, manager)
	view := continuationTestView("session-1", false)
	view.Snapshot.Operational = core.NewSharedSnapshot(readyViewOperational(t, "gpt-5-codex"))
	if err := manager.publisher.Publish(t.Context(), "session-1", view); err != nil {
		t.Fatal(err)
	}
	handle, err := manager.control.WaitForSession(t.Context(), "session-1", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	viewCtx, stopView := context.WithTimeout(t.Context(), 5*time.Second)
	defer stopView()
	for {
		current := handle.CurrentView()
		if current.Connected && current.Snapshot != nil && current.Snapshot.Operational.Get().NativeSessionIsReady() {
			break
		}
		if _, err := handle.Changed(viewCtx); err != nil {
			t.Fatal(err)
		}
	}
	group := "startup-group"
	commandID := store.StartupStepID(group, "model")
	step := store.StartupStepConfigure{Key: "model", Value: "gpt-5-codex"}
	encoded, err := json.Marshal(step)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.EnqueueStartupDeliveries([]store.StartupDelivery{{SessionID: "session-1", CommandID: commandID, StepJSON: string(encoded), Phase: "pending", GroupID: &group}}); err != nil {
		t.Fatal(err)
	}
	run := func() <-chan bool {
		done := make(chan bool, 1)
		go func() { done <- state.drainStartupStep(t.Context(), "session-1", t.Context()) }()
		return done
	}
	awaitDrain := func(done <-chan bool) bool {
		t.Helper()
		select {
		case result := <-done:
			return result
		case <-time.After(5 * time.Second):
			t.Fatal("startup drain did not settle")
			return false
		}
	}
	firstDone := run()
	first := nextRawSubmit(t, manager)
	want := core.RelayCommandSetConfig{Key: "model", Value: "gpt-5-codex"}
	if first.CommandID != commandID || !reflect.DeepEqual(first.Command, want) {
		t.Fatalf("first=%#v", first)
	}
	answerStartupSubmit(t, first.Reply, sessionruntime.ClientSubmitReply{Failure: &client.SubmitFailure{Message: "acknowledgement lost", Unconfirmed: true}})
	if awaitDrain(firstDone) {
		t.Fatal("unconfirmed first attempt unexpectedly settled")
	}
	retained, err := store.LoadStartupDelivery(commandID)
	if err != nil || retained == nil || retained.Phase != "delivering" {
		t.Fatalf("retained=%#v, %v", retained, err)
	}
	retryDone := run()
	retry := nextRawSubmit(t, manager)
	if retry.CommandID != first.CommandID || !reflect.DeepEqual(retry.Command, first.Command) {
		t.Fatalf("retry=%#v, first=%#v", retry, first)
	}
	// Simulate the worker's durable configuration completion before it
	// acknowledges the retry; the daemon then synchronizes its actor view.
	conn, err := store.OpenConnection(store.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Exec(`INSERT INTO api_config_results(session_id,command_id,error) VALUES (?1,?2,NULL)`, "session-1", commandID); err != nil {
		t.Fatal(err)
	}
	answerStartupSubmit(t, retry.Reply, sessionruntime.ClientSubmitReply{Ordinal: 12})
	syncCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	request, ok := manager.requests.Recv(syncCtx)
	if !ok {
		t.Fatal("configuration completion did not request sync")
	}
	syncRequest, ok := request.(sessionruntime.RemoteSessionRequestSync)
	if !ok {
		t.Fatalf("expected configuration sync, got %T", request)
	}
	if !syncRequest.Reply.Send(nil) {
		t.Fatal("configuration sync reply was not accepted")
	}
	if !awaitDrain(retryDone) {
		t.Fatal("retry did not settle")
	}
	final, err := store.LoadStartupDelivery(commandID)
	if err != nil || final == nil || final.Phase != "done" || final.AcceptedOrdinal == nil || *final.AcceptedOrdinal != 12 {
		t.Fatalf("final=%#v, %v", final, err)
	}
	if _, ok, _ := manager.requests.Requests.TryRecv(); ok {
		t.Fatal("extra submission")
	}
}

func TestOptionalStartupConfigurationRetainsUnconfirmedDelivery(t *testing.T) {
	view := continuationTestView("session-1", false)
	view.Snapshot.Operational = core.NewSharedSnapshot(readyViewOperational(t, "gpt-5-codex"))
	script := &parkingScript{failures: []bool{true}, submitted: core.NewUnbounded[parkingSubmission]()}
	handle := client.NewSessionHandle(&parkingScriptedSession{parkingViewSession: parkingViewSession{id: "session-1", view: view}, script: script, ordinal: 12})
	_, accepted, err := configureStartup(t.Context(), &handle, "startup:model", "model", "gpt-5-codex", true)
	var unconfirmed client.DeliveryUnconfirmed
	if accepted || !errors.As(err, &unconfirmed) {
		t.Fatalf("accepted = %v, error = %v", accepted, err)
	}
}

type refusedStartupConfigSession struct{ *parkingScriptedSession }

func (s *refusedStartupConfigSession) EnqueueSubmit(context.Context, string, core.RelayCommand) (client.PendingRelaySubmit, error) {
	return client.NewPendingRelaySubmit(func(context.Context) (uint64, error) {
		return 0, errors.Join(client.Refused{}, errors.New("worker refused config"))
	}), nil
}
func TestStartupConfigurationKeepsGenuineRefusalPolicy(t *testing.T) {
	for _, optional := range []bool{false, true} {
		view := continuationTestView("session-1", false)
		view.Snapshot.Operational = core.NewSharedSnapshot(readyViewOperational(t, "gpt-5-codex"))
		script := &parkingScript{submitted: core.NewUnbounded[parkingSubmission]()}
		session := &refusedStartupConfigSession{&parkingScriptedSession{parkingViewSession: parkingViewSession{id: "session-1", view: view}, script: script, ordinal: 12}}
		handle := client.NewSessionHandle(session)
		_, accepted, err := configureStartup(t.Context(), &handle, "startup:model", "model", "gpt-5-codex", optional)
		var rejected *startupRejected
		if accepted || (optional && err != nil) || (!optional && !errors.As(err, &rejected)) {
			t.Fatalf("optional=%v accepted=%v err=%v", optional, accepted, err)
		}
	}
}
