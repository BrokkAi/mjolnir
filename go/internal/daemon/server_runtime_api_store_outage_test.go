package daemon

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

type countingParkExports struct {
	*parkingTestExports
	rounds atomic.Int64
}

func (e *countingParkExports) ChildParkSnapshot(id string) (core.SessionRecord, core.ChildLife, bool, bool) {
	e.rounds.Add(1)
	return e.parkingTestExports.ChildParkSnapshot(id)
}

// Queued input for a child waits out an outage of the daemon's store without
// asking the child's actor again and again, and is then delivered once.
func TestChildInputWaitsOutAStoreOutage(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	manager := newTestRemoteManager(t, "child-1")
	live := readyStartupView()
	operational := *live.Snapshot.Operational.Get()
	protocol := core.RelayLegacyMailboxProtocol
	operational.RelayProtocolVersion = &protocol
	live.Snapshot.Operational = core.NewSharedSnapshot(operational)
	outage := live
	outage.Connected, outage.ConnectionGeneration = false, 0
	outage.Error = &wiretypes.ViewError{Kind: wiretypes.ViewErrorKindStoreFailed, Message: "disk I/O error"}
	startupTestPublish(t, manager, "child-1", live)

	exports := &countingParkExports{parkingTestExports: newParkingTestExports(core.SessionStateRunning, nil, false)}
	backend := NewApiBackend(manager.control.Client(), func(string) (core.SessionState, bool) { return core.SessionStateRunning, true }, exports)
	type outcome struct {
		delivery subagentInputDelivery
		err      error
	}
	ended := make(chan outcome, 1)
	go func() {
		request := core.SubagentToolRequest{RequestID: "during-outage", CreatedAtMs: 1, Action: core.SubagentToolActionSendMessage{ChildSessionID: "child-1", Message: "queued"}}
		delivery, err := backend.deliverSubagentInput(t.Context(), "child-1", "queued", &request, core.PeerEvidenceFromMailbox(false))
		ended <- outcome{delivery, err}
	}()
	requests := make(chan sessionruntime.RemoteSessionRequest)
	go func() {
		for {
			request, ok := manager.requests.Recv(t.Context())
			if !ok {
				return
			}
			select {
			case requests <- request:
			case <-t.Context().Done():
				return
			}
		}
	}()
	next := func(what string) sessionruntime.RemoteSessionRequest {
		t.Helper()
		select {
		case request := <-requests:
			return request
		case result := <-ended:
			t.Fatalf("the delivery ended with %+v before %s", result, what)
		case <-time.After(30 * time.Second):
			t.Fatalf("no request: %s", what)
		}
		return nil
	}
	nextSync := func() sessionruntime.RemoteSessionRequestSync {
		t.Helper()
		request := next("a sync")
		asked, ok := request.(sessionruntime.RemoteSessionRequestSync)
		if !ok {
			t.Fatalf("request = %T, want a sync", request)
		}
		return asked
	}

	// The outage begins with this sync.
	asked := nextSync()
	startupTestPublish(t, manager, "child-1", outage)
	asked.Reply.Send(&store.LocalFailure{Cause: errors.New("disk I/O error")})
	const window = 5 * inputPoll
	before, started := exports.rounds.Load(), time.Now()
	select {
	case request := <-requests:
		t.Fatalf("the child's actor got a %T during the outage", request)
	case result := <-ended:
		t.Fatalf("the delivery ended during the outage: %+v", result)
	case <-time.After(window):
	}
	// Every round pauses, so only the time that really passed allows more.
	if rounds, most := exports.rounds.Load()-before, int64(time.Since(started)/inputPoll)+2; rounds > most {
		t.Fatalf("%d rounds during the outage, want at most %d", rounds, most)
	}

	startupTestPublish(t, manager, "child-1", live)
	nextSync().Reply.Send(nil)
	request := next("the prompt")
	submit, ok := request.(sessionruntime.RemoteSessionRequestSubmit)
	if !ok {
		t.Fatalf("request = %T, want the prompt", request)
	}
	if prompt, isPrompt := submit.Command.(core.RelayCommandPrompt); !isPrompt || prompt.Prompt[0].Text.Text != "queued" {
		t.Fatalf("submitted %#v", submit.Command)
	}
	startupTestAccept(submit.Reply, 9)
	select {
	case result := <-ended:
		if turn, isTurn := result.delivery.(subagentInputDeliveryTurn); result.err != nil || !isTurn || turn.ordinal != 9 {
			t.Fatalf("delivery = %+v", result)
		}
	case request := <-requests:
		t.Fatalf("the delivered input was followed by a %T", request)
	case <-time.After(30 * time.Second):
		t.Fatal("the delivery did not end")
	}
}
