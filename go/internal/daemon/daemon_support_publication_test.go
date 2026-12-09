package daemon

import (
	"context"
	"errors"
	"net"
	"slices"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Hard-won: #1499: result publication awaited configuration ownership on the serving loop.
func TestResultPublicationDoesNotWaitForConfiguration(t *testing.T) {
	if !isolatedTestStore(t, "mj_daemon::daemon::support::publication_tests") {
		return
	}
	state := parityRuntimeState(t, controller.Controller{Config: core.DefaultConfig(), State: core.NewStateState()})
	committed, err := store.SubscribeCommittedState()
	if err != nil {
		t.Fatal(err)
	}
	state.committed = committed
	state.configMutation.Lock()
	defer state.configMutation.Unlock()
	listener, metadata := protocolTestListener(t, "right-token")
	cancellation := newCancellationToken(context.Background())
	defer cancelToken(cancellation)
	served := make(chan error, 1)
	go func() {
		failure := "durably failed"
		publishBackgroundResults(state, slices.Values([]WorkerUpgradeResult{{SessionID: "finished-upgrade", Outcome: async.Result[controller.WorkerUpgradeOutcome]{Err: errors.New("harness preparation failed")}, appliedPreparationFailure: &failure}}))
		stream, err := listener.Accept()
		if err != nil {
			served <- err
			return
		}
		served <- serveClient(context.Background(), stream, metadata, state, cancellation)
	}()
	stream, err := net.DialTimeout("tcp", listener.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	if err := stream.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	for i, action := range []client.DaemonAction{client.DaemonActionPing{}, client.DaemonActionStop{}} {
		if err := client.WriteFrame(stream, client.RequestEnvelope{ProtocolVersion: client.ProtocolVersion, RequestID: uint64(i + 1), Token: "right-token", Action: action}); err != nil {
			t.Fatal(err)
		}
		response, err := client.ReadFrame[client.ResponseEnvelope](stream)
		if err != nil {
			t.Fatal(err)
		}
		if response.Result.Err != nil {
			t.Fatal(*response.Result.Err)
		}
		if i == 0 {
			if _, ok := response.Result.Ok.(client.DaemonReplyPong); !ok {
				t.Fatalf("ping: %#v", response.Result.Ok)
			}
		} else if _, ok := response.Result.Ok.(client.DaemonReplyDone); !ok {
			t.Fatalf("stop: %#v", response.Result.Ok)
		}
	}
	// The stop takes effect once its reply is written, so it follows the
	// reply rather than preceding it.
	select {
	case <-cancellation.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("stop did not cancel")
	}
	if err := stream.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-served:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("server did not finish")
	}
}
