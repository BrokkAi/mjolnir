package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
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
	for _, alreadyApplied := range []bool{false, true} {
		t.Run(map[bool]string{false: "not-applied", true: "already-applied"}[alreadyApplied], func(t *testing.T) {
			id := "session-" + t.Name()[len("TestStartupConfigurationRetriesUnderTheSameCommandID/"):]
			manager := newTestRemoteManager(t, id)
			session := apiParentRecord(id, "parent")
			if err := store.SaveSession(&session); err != nil {
				t.Fatal(err)
			}
			state := durableRuntimeStateWithManager(t, manager)
			view := continuationTestView(id, false)
			view.Snapshot.Operational = core.NewSharedSnapshot(readyViewOperational(t, "gpt-5-codex"))
			if err := manager.publisher.Publish(t.Context(), id, view); err != nil {
				t.Fatal(err)
			}
			handle, err := manager.control.WaitForSession(t.Context(), id, 5*time.Second)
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
			group := "startup-group-" + id
			commandID := store.StartupStepID(group, "model")
			step := store.StartupStepConfigure{Key: "model", Value: "gpt-5-codex"}
			encoded, err := json.Marshal(step)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.EnqueueStartupDeliveries([]store.StartupDelivery{{SessionID: id, CommandID: commandID, StepJSON: string(encoded), Phase: "pending", GroupID: &group}}); err != nil {
				t.Fatal(err)
			}
			run := func() <-chan bool {
				done := make(chan bool, 1)
				go func() { done <- state.drainStartupStep(t.Context(), id, t.Context()) }()
				return done
			}
			await := func(done <-chan bool) bool {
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
			if await(firstDone) {
				t.Fatal("unconfirmed first attempt unexpectedly settled")
			}
			retained, err := store.LoadStartupDelivery(commandID)
			if err != nil || retained == nil || retained.Phase != "delivering" {
				t.Fatalf("retained=%#v, %v", retained, err)
			}
			conn, err := store.OpenConnection(store.DatabasePath())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			recordApplied := func() {
				t.Helper()
				if _, err := conn.Exec(`INSERT INTO api_config_results(session_id,command_id,error) VALUES (?1,?2,NULL)`, id, commandID); err != nil {
					t.Fatal(err)
				}
			}
			retryDone := run()
			receiveSync := func(beforeReply func()) {
				t.Helper()
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				request, ok := manager.requests.Recv(ctx)
				if !ok {
					t.Fatal("configuration did not request sync")
				}
				syncRequest, ok := request.(sessionruntime.RemoteSessionRequestSync)
				if !ok {
					t.Fatalf("expected configuration sync, got %T", request)
				}
				if beforeReply != nil {
					beforeReply()
				}
				if !syncRequest.Reply.Send(nil) {
					t.Fatal("configuration sync reply was not accepted")
				}
			}
			// The worker's journal is projected while the pre-retry sync runs.
			var onSync func()
			if alreadyApplied {
				onSync = recordApplied
			}
			receiveSync(onSync)
			if !alreadyApplied {
				retry := nextRawSubmit(t, manager)
				if retry.CommandID != first.CommandID || !reflect.DeepEqual(retry.Command, first.Command) {
					t.Fatalf("retry=%#v, first=%#v", retry, first)
				}
				recordApplied()
				answerStartupSubmit(t, retry.Reply, sessionruntime.ClientSubmitReply{Ordinal: 12})
				receiveSync(nil)
			}
			if !await(retryDone) {
				t.Fatal("retry did not settle")
			}
			final, err := store.LoadStartupDelivery(commandID)
			if err != nil || final == nil || final.Phase != "done" {
				t.Fatalf("final=%#v, %v", final, err)
			}
			if alreadyApplied {
				if final.AcceptedOrdinal != nil {
					t.Fatalf("unexpected ordinal = %v", *final.AcceptedOrdinal)
				}
			} else if final.AcceptedOrdinal == nil || *final.AcceptedOrdinal != 12 {
				t.Fatalf("ordinal = %v", final.AcceptedOrdinal)
			}
			if request, ok, _ := manager.requests.Requests.TryRecv(); ok {
				t.Fatalf("extra request = %#v", request)
			}
		})
	}
}

func TestOptionalStartupConfigurationDoesNotBlockStartupOnUnconfirmedDelivery(t *testing.T) {
	view := continuationTestView("session-1", false)
	view.Snapshot.Operational = core.NewSharedSnapshot(readyViewOperational(t, "gpt-5-codex"))
	script := &parkingScript{failures: []bool{true}, submitted: core.NewUnbounded[parkingSubmission]()}
	handle := client.NewSessionHandle(&parkingScriptedSession{parkingViewSession: parkingViewSession{id: "session-1", view: view}, script: script, ordinal: 12})
	_, accepted, err := configureStartup(t.Context(), &handle, "startup:model", "model", "gpt-5-codex", true)
	if accepted || err != nil {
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

func TestStartupConfigurationRetryHandlesRecordedRejectionAndSyncFailure(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	for _, tc := range []struct {
		name                                    string
		optional, syncFails, cancelled, applied bool
	}{{"required-rejection", false, false, false, false}, {"optional-rejection", true, false, false, false}, {"persisted-applied", false, false, false, true}, {"sync-failure", false, true, false, false}, {"optional-sync-failure", true, true, false, false}, {"optional-cancelled", true, true, true, false}} {
		t.Run(tc.name, func(t *testing.T) {
			id := "retry-" + tc.name
			manager := newTestRemoteManager(t, id)
			session := apiParentRecord(id, "parent")
			if err := store.SaveSession(&session); err != nil {
				t.Fatal(err)
			}
			state := durableRuntimeStateWithManager(t, manager)
			handle, err := manager.control.WaitForSession(t.Context(), id, 5*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			commandID := "startup-config-" + tc.name
			if !tc.syncFails {
				conn, err := store.OpenConnection(store.DatabasePath())
				if err != nil {
					t.Fatal(err)
				}
				var rejection any = "worker rejected config"
				if tc.applied {
					rejection = nil
				}
				if _, err := conn.Exec(`INSERT INTO api_config_results(session_id,command_id,error) VALUES (?1,?2,?3)`, id, commandID, rejection); err != nil {
					conn.Close()
					t.Fatal(err)
				}
				if err := conn.Close(); err != nil {
					t.Fatal(err)
				}
			}
			type result struct {
				ordinal  uint64
				accepted bool
				err      error
			}
			done := make(chan result, 1)
			callCtx, cancelCall := context.WithCancel(t.Context())
			defer cancelCall()
			go func() {
				ordinal, accepted, err := state.runStartupStep(callCtx, id, handle, store.StartupStepConfigure{Key: "model", Value: "gpt-5-codex", Optional: tc.optional}, commandID, true)
				done <- result{ordinal, accepted, err}
			}()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			var got result
			if tc.syncFails {
				request, ok := manager.requests.Recv(ctx)
				if !ok {
					t.Fatal("missing reconciliation sync")
				}
				syncRequest, ok := request.(sessionruntime.RemoteSessionRequestSync)
				if !ok {
					t.Fatalf("request = %T", request)
				}
				if tc.cancelled {
					cancelCall()
				} else if !syncRequest.Reply.Send(errors.New("worker sync unavailable")) {
					t.Fatal("sync reply was not accepted")
				}
				select {
				case got = <-done:
				case <-ctx.Done():
					t.Fatal("reconciliation did not finish")
				}
			} else {
				select {
				case got = <-done:
				case <-manager.requests.Requests.Ready():
					unexpected, _, _ := manager.requests.Requests.TryRecv()
					t.Fatalf("persisted result unexpectedly requested sync: %#v", unexpected)
				case <-ctx.Done():
					t.Fatal("persisted result did not settle")
				}
			}

			if got.ordinal != 0 || got.accepted {
				t.Fatalf("result = %#v", got)
			}
			var rejected *startupRejected
			switch {
			case tc.cancelled:
				if !errors.Is(got.err, context.Canceled) {
					t.Fatalf("cancelled reconciliation = %v", got.err)
				}
			case tc.syncFails && tc.optional:
				if got.err != nil {
					t.Fatalf("optional sync failure = %v", got.err)
				}
			case tc.syncFails:
				if got.err == nil || errors.As(got.err, &rejected) {
					t.Fatalf("sync failure = %v", got.err)
				}
			case tc.applied:
				if got.err != nil {
					t.Fatalf("persisted success = %v", got.err)
				}
			case tc.optional:
				if got.err != nil {
					t.Fatalf("optional rejection = %v", got.err)
				}
			default:
				if !errors.As(got.err, &rejected) || !strings.Contains(got.err.Error(), "worker rejected config") {
					t.Fatalf("required rejection = %v", got.err)
				}
			}
			if unexpected, ok, _ := manager.requests.Requests.TryRecv(); ok {
				t.Fatalf("unexpected replay = %#v", unexpected)
			}
		})
	}
}
