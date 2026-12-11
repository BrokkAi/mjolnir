//go:build unix || windows

package worker

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// No Rust counterpart: Rust drops an in-place reload's oneshot sender with
// whatever holds the reload, so its requester sees the channel close by
// construction. Go has no drop; these check that every holder that lets a
// reload go closes its acknowledgement, so the requester answers at once and
// discards the reload's Git setup instead of waiting for its own context.

// reloadDropRequest starts restartHarnessInPlaceResponse with ctx and
// returns its eventual response.
func reloadDropRequest(t *testing.T, ctx context.Context, root string, commands *commandChannel) (<-chan core.RelayResponseEnvelope, *RelayCell) {
	t.Helper()
	relay, launch, store := stagedReloadSetup(t, root)
	stagedReloadHold(t, relay, store)
	stagedReloadStage(t, root, launch, store)
	endpoint, endpointErr := credentialEndpoint(&launch)
	candidate := "candidate"
	responses := make(chan core.RelayResponseEnvelope, 1)
	go func() {
		responses <- restartHarnessInPlaceResponse(ctx, stagedReloadRequest(core.RelayRequestRestartHarnessInPlace{
			OperationID:     "move",
			ExpectedStoreID: store,
			CandidateID:     &candidate,
			LaunchConfig:    launch,
		}), commands, relay, newSharedCredentials(credentialEndpointResult{endpoint: endpoint, err: endpointErr}),
			root, &sharedSubagents{}, nil)
	}()
	return responses, relay
}

// reloadDropGitSetups lists the reload Git setups left in root.
func reloadDropGitSetups(t *testing.T, root string) []string {
	t.Helper()
	setups, err := filepath.Glob(filepath.Join(root, gitSetupPrefix+"*"))
	if err != nil {
		t.Fatal(err)
	}
	return setups
}

// reloadDropAwaitRefusal waits for the requester's answer, which must be
// the refusal Rust's requester gives when the sender is dropped.
func reloadDropAwaitRefusal(t *testing.T, root string, responses <-chan core.RelayResponseEnvelope) {
	t.Helper()
	var response core.RelayResponseEnvelope
	select {
	case response = <-responses:
	case <-time.After(30 * time.Second):
		t.Fatal("the requester still waits for a reload that was dropped")
	}
	failure, ok := response.Body.(core.RelayResponseBodyError)
	if !ok {
		t.Fatalf("expected a refused reload: %#v", response.Body)
	}
	if failure.Error.Code != core.RelayErrorCodeInvalidState ||
		failure.Error.Message != "ACP runtime stopped before completing in-place harness restart" {
		t.Fatalf("error = %#v", failure.Error)
	}
	if setups := reloadDropGitSetups(t, root); len(setups) != 0 {
		t.Fatalf("the dropped reload's Git setup is left: %v", setups)
	}
}

func TestAReloadDroppedAtShutdownAnswersItsRequesterAtOnce(t *testing.T) {
	skipOnWindows(t, windowsLacksInPlaceReload)
	root := t.TempDir()
	commands := newCommandChannel(1)
	responses, _ := reloadDropRequest(t, context.Background(), root, commands)
	var command CommandRequest
	select {
	case <-commands.rx.Ready():
		command, _, _ = commands.rx.TryRecv()
	case response := <-responses:
		t.Fatalf("the reload was not sent: %#v", response.Body)
	}
	reload, ok := command.(CommandRequestReloadLaunchConfig)
	if !ok {
		t.Fatalf("reload expected, got %#v", command)
	}
	if setups := reloadDropGitSetups(t, root); len(setups) != 1 {
		t.Fatalf("the reload holds no Git setup: %v", setups)
	}
	// The session turned the request into its restart, as serveSession
	// does, and the bridge then shut down before acting on it.
	releaseSessionRestart(SessionRestartReloadLaunchConfig{
		LaunchConfig: reload.LaunchConfig,
		Leases:       reload.Leases,
		OnRestart:    reload.OnRestart,
		Resolved:     reload.Resolved,
	})
	reloadDropAwaitRefusal(t, root, responses)
}

func TestAReloadStillQueuedWhenTheRuntimeEndsAnswersItsRequesterAtOnce(t *testing.T) {
	skipOnWindows(t, windowsLacksInPlaceReload)
	root := t.TempDir()
	commands := newCommandChannel(1)
	responses, _ := reloadDropRequest(t, context.Background(), root, commands)
	// Wait until the reload is queued, then end the ACP runtime's side
	// without receiving it.
	deadline := time.Now().Add(30 * time.Second)
	for commands.AvailableCapacity() != 0 {
		select {
		case response := <-responses:
			t.Fatalf("the reload was not sent: %#v", response.Body)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the reload was never queued")
		}
		time.Sleep(time.Millisecond)
	}
	if setups := reloadDropGitSetups(t, root); len(setups) != 1 {
		t.Fatalf("the reload holds no Git setup: %v", setups)
	}
	commands.rx.Drop()
	reloadDropAwaitRefusal(t, root, responses)
}

// The requester's context can end while the reload is in flight; the reload
// then stays the coordinator's, and its Git setup must go with the reload
// when the coordinator drops it, not with the requester.
func TestAReloadDroppedAfterItsRequesterGaveUpDiscardsItsGitSetup(t *testing.T) {
	skipOnWindows(t, windowsLacksInPlaceReload)
	root := t.TempDir()
	commands := newCommandChannel(1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	responses, _ := reloadDropRequest(t, ctx, root, commands)
	var command CommandRequest
	select {
	case <-commands.rx.Ready():
		command, _, _ = commands.rx.TryRecv()
	case response := <-responses:
		t.Fatalf("the reload was not sent: %#v", response.Body)
	}
	reload, ok := command.(CommandRequestReloadLaunchConfig)
	if !ok {
		t.Fatalf("reload expected, got %#v", command)
	}
	cancel()
	select {
	case response := <-responses:
		failure, ok := response.Body.(core.RelayResponseBodyError)
		if !ok || failure.Error.Message != "in-place harness restart aborted" {
			t.Fatalf("expected the aborted restart: %#v", response.Body)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the requester did not return after its context ended")
	}
	if setups := reloadDropGitSetups(t, root); len(setups) != 1 {
		t.Fatalf("the reload in flight lost its Git setup: %v", setups)
	}
	releaseSessionRestart(SessionRestartReloadLaunchConfig{
		LaunchConfig: reload.LaunchConfig,
		Leases:       reload.Leases,
		OnRestart:    reload.OnRestart,
		Resolved:     reload.Resolved,
	})
	if setups := reloadDropGitSetups(t, root); len(setups) != 0 {
		t.Fatalf("the dropped reload's Git setup is left: %v", setups)
	}
}
