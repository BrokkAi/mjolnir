//go:build unix

package worker

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// stalledDirectoryLookup is a directory lookup on a file system that answers
// only once unstall is closed. entered is closed when the lookup starts and
// returned when it ends.
type stalledDirectoryLookup struct {
	entered, unstall, returned chan struct{}
}

func newStalledDirectoryLookup() *stalledDirectoryLookup {
	return &stalledDirectoryLookup{make(chan struct{}), make(chan struct{}), make(chan struct{})}
}

func (s *stalledDirectoryLookup) lookup(*core.WorkerLaunchConfig, map[string]string) resolvedSessionDirectories {
	defer close(s.returned)
	close(s.entered)
	<-s.unstall
	return resolvedSessionDirectories{}
}

// finish checks that the worker's stop, which joins the preparation gate, does
// not wait for the lookup while it is still stalled, then ends the lookup.
func (s *stalledDirectoryLookup) finish(t *testing.T, gate *preparationGate) {
	t.Helper()
	select {
	case <-gate.close():
	case <-time.After(ioTimeout):
		t.Error("Suspend waits for the stalled lookup")
	}
	select {
	case <-s.returned:
		t.Error("the lookup ended before it was released")
	default:
	}
	close(s.unstall)
	<-s.returned
}

// A directory lookup that outlives its step only reads, so the launch goes on
// without the host's mbx directories, the next in-place reload is admitted,
// and Suspend does not wait for it (#2271).
func TestAStalledDirectoryLookupHoldsNeitherTheNextReloadNorSuspend(t *testing.T) {
	root := t.TempDir()
	relay := preparationTestRelay(t, root)
	launch := launchConfig(root)
	launch.Cwd = root
	cache := filepath.Join(root, "cache")
	first, refusal := tryAcquirePreparationWriter(relay.preparationWriter, "in-place harness restart move-a")
	if refusal != nil {
		t.Fatal(refusal.Message)
	}
	stalled := newStalledDirectoryLookup()
	var directories resolvedSessionDirectories
	err := preparationWriterTrack(context.Background(), first, func(ctx context.Context) error {
		budget := newPreparationStepBudget(ctx, "session-directories", 200*time.Millisecond)
		var err error
		directories, err = boundedSessionDirectories(ctx, &budget, &launch, map[string]string{"MJ_TOOL_CACHE_DIR": cache}, stalled.lookup)
		return err
	})
	first.release()
	if err != nil || !slices.Contains(directories.additional, cache) {
		t.Fatalf("directories = %q (%v), want the tool cache without a lookup", directories.additional, err)
	}

	var storeID string
	relay.Write(func(guard *DurableRelay) {
		storeID = *guard.OperationalState().StoreID
		_ = guard.Handle(core.RelayRequestEnvelope{
			RequestID:       "hold",
			ProtocolVersion: core.RelayProtocolVersion,
			Request:         core.RelayRequestHoldInPlaceMoveDispatch{OperationID: "move-b", ExpectedStoreID: storeID},
		})
	})
	endpoint, endpointErr := credentialEndpoint(&launch)
	credentials := newSharedCredentials(credentialEndpointResult{endpoint: endpoint, err: endpointErr})
	commands := newCommandChannel(1)
	response := make(chan core.RelayResponseEnvelope, 1)
	go func() {
		response <- restartHarnessInPlaceResponse(context.Background(), core.RelayRequestEnvelope{
			RequestID:       "restart-b",
			ProtocolVersion: 90,
			Request: core.RelayRequestRestartHarnessInPlace{
				OperationID: "move-b", ExpectedStoreID: storeID, LaunchConfig: launch,
			},
		}, commands, relay, credentials, root, &sharedSubagents{}, nil)
	}()
	select {
	case refused := <-response:
		t.Errorf("the next reload did not reach the ACP runtime: %#v", refused.Body)
	case <-commands.rx.Ready():
		command, _, _ := commands.rx.TryRecv()
		reload, ok := command.(CommandRequestReloadLaunchConfig)
		if !ok {
			t.Fatalf("expected the reload to reach the ACP runtime, got %#v", command)
		}
		reload.Resolved.answer(ReloadResolution{Kind: ReloadResolutionBusy, Message: "the test has no harness"})
		reload.Leases.Release()
		<-response
	}
	stalled.finish(t, relay.preparationWriter)
}

// Cancelling a preparation during a stalled lookup ends it at once, long
// before the step's own limit, and leaves nothing for the worker's stop to
// join.
func TestCancellingAStalledDirectoryLookupEndsThePreparation(t *testing.T) {
	root := t.TempDir()
	relay := preparationTestRelay(t, root)
	launch := launchConfig(root)
	launch.Cwd = root
	gate := relay.preparationWriter
	writer, refusal := tryAcquirePreparationWriter(gate, "worker startup")
	if refusal != nil {
		t.Fatal(refusal.Message)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stalled := newStalledDirectoryLookup()
	ended := make(chan error, 1)
	go func() {
		ended <- preparationWriterTrack(ctx, writer, func(ctx context.Context) error {
			_, err := prepareHarnessPrivateWith(ctx, root, &launch, relay, nil, false, harnessPreparationReads{
				loginTimeout: localPreparationStepTimeout, sessionDirectories: stalled.lookup,
			})
			return err
		})
	}()
	select {
	case <-stalled.entered:
	case err := <-ended:
		t.Fatalf("the preparation ended before its directory lookup: %v", err)
	}
	cancel()
	select {
	case err := <-ended:
		if err == nil || !strings.Contains(err.Error(), "session-directories cancelled") {
			t.Errorf("error = %v, want the step's cancellation", err)
		}
	case <-time.After(ioTimeout):
		t.Fatal("the cancelled preparation waits for the stalled lookup")
	}
	writer.release()
	stalled.finish(t, gate)
}
