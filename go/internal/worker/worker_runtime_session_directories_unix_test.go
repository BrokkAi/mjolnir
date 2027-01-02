//go:build unix

package worker

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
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
			reads := launchPreparationReads()
			reads.sessionDirectories = stalled.lookup
			_, err := prepareHarnessPrivateWith(ctx, root, &launch, relay, nil, false, reads)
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

// A proposed launch can name a different policy while the current harness
// still reads its configuration from the same home.
func TestPrepareManagedHarnessPreservesLiveMbxLink(t *testing.T) {
	home, live, proposed := t.TempDir(), t.TempDir(), t.TempDir()
	for _, dir := range []string{live, proposed} {
		if err := core.AtomicWrite(filepath.Join(dir, "config.toml"), []byte("[target]\n")); err != nil {
			t.Fatal(err)
		}
	}
	cfg := launchConfig(home)
	cfg.Cwd = home
	cfg.Harness = core.HarnessKindKimi
	cfg.HarnessRuntime = core.HarnessRuntimePolicyImage
	cfg.BridgeCommand, cfg.BridgeArgs = core.FallbackLaunch(cfg.Harness, cfg.ExecutionPolicy)
	core.InstallFakeCommand(home, "kimi", "#!/bin/sh\nexit 0\n")
	cfg.Environment = map[string]string{"PATH": home, "XDG_CONFIG_HOME": home, "MJ_MBX_CONFIG_DIR": live}
	if err := linkBuildCacheConfiguration(t.Context(), cfg.Environment); err != nil {
		t.Fatal(err)
	}
	cfg.Environment["MJ_MBX_CONFIG_DIR"] = proposed
	if !cfg.RequiresHarnessPreparation() {
		t.Fatal("fixture must prepare a harness")
	}
	if err := PrepareManagedHarness(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	if got, err := os.Readlink(filepath.Join(home, "mbx", "config.toml")); err != nil || got != filepath.Join(live, "config.toml") {
		t.Fatalf("live mbx link after preflight = %q, %v, want original policy under %q", got, err, live)
	}
}

// SessionOpened alone can survive a failed launch. Only a configured
// session or an explicit resume rules out taking a fresh base on retry. A
// prompt queued before startup and an option update the harness reports
// before configuration finishes are not such proof (#2720).
func TestRetainedRootRetryRecordsRawLaunchBaseBeforeSessionReady(t *testing.T) {
	native := "native"
	// A step is one thing that reached the relay before the launch failed.
	type step func(*testing.T, *DurableRelay)
	observe := func(observation core.RelayObservation) step {
		return func(t *testing.T, relay *DurableRelay) { journalTestRecord(t, relay, observation) }
	}
	queuePrompt := func(t *testing.T, relay *DurableRelay) { submitRelay(relay, "queued-before-startup", prompt("first")) }
	updateOptions := func(t *testing.T, relay *DurableRelay) {
		journalTestSessionUpdate(t, relay, acpschema.SessionUpdate{
			Kind:               acpschema.SessionUpdateKindConfigOptionUpdate,
			ConfigOptionUpdate: &acpschema.ConfigOptionUpdate{ConfigOptions: []acpschema.SessionConfigOption{snapshotTestThinkingOption(t)}},
		})
	}
	opened := observe(core.RelayObservationSessionOpened{NativeSessionID: native})
	configured := observe(rtSessionConfigured())
	failedOpen := []step{opened, configured, opened}
	// A later failed reopen cannot undo the first configuration, even
	// when none of that first launch remains in the hot window.
	reopened := slices.Clone(failedOpen)
	for range core.RelayHotEventCapacity {
		reopened = append(reopened, observe(core.RelayObservationWarning{Message: "while reopening"}))
	}
	for _, tc := range []struct {
		name    string
		history []step
		// fresh prepares on the relay the history was written to, as the
		// first launch of a session does, instead of after a close and reopen.
		fresh   bool
		ack     bool
		config  bool
		capture bool
	}{
		{name: "no native session", capture: true},
		{name: "opened only", history: []step{opened}, capture: true},
		{name: "configured without options", history: []step{opened, configured}},
		{name: "configured and acknowledged", history: []step{opened, configured}, ack: true},
		{name: "configured before a failed reopen", history: reopened},
		{name: "failed open beyond hot window", history: reopened[2:], capture: true},
		{name: "native session in launch config", config: true},
		{name: "prompt queued before the first launch", history: []step{queuePrompt}, fresh: true, capture: true},
		{name: "prompt queued before a launch that failed after opening", history: []step{queuePrompt, opened}, capture: true},
		{name: "options updated before configuration", history: []step{opened, updateOptions}, capture: true},
		{name: "prompt queued and options updated before configuration", history: []step{queuePrompt, opened, updateOptions}, capture: true},
		{name: "prompt queued before a configured launch", history: []step{queuePrompt, opened, configured}},
		{name: "prompt queued before a retry that failed after configuration", history: []step{queuePrompt, opened, configured, opened}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, err := core.Canonicalize(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			launch := rawReviewLaunch(t, root)
			// The retained root holds the relay of an earlier worker; only
			// the reopened relay is closed by the test's cleanup.
			first, err := DurableRelayOpen(root, launch.SessionID, "1.0.0")
			if err != nil {
				t.Fatal(err)
			}
			for _, apply := range tc.history {
				apply(t, first)
			}
			relay := first
			if tc.fresh {
				t.Cleanup(first.Shutdown)
			} else {
				if tc.ack {
					acknowledgeRelay(first, "ack", first.LatestOrdinal())
					if err := first.flushForCleanShutdown(); err != nil {
						t.Fatal(err)
					}
				}
				first.Shutdown()
				relay, err = openRelay(t, root, launch.SessionID, "1.0.0")
				if err != nil {
					t.Fatal(err)
				}
				if tc.ack && len(retainedEvents(relay)) != 0 {
					t.Fatal("reopened relay still retains acknowledged events")
				}
			}
			if tc.config {
				launch.NativeSessionID = &native
			}
			testSupportGit(launch.Cwd, "commit", "--allow-empty", "-qm", "advance before retry")
			want := testSupportGit(launch.Cwd, "rev-parse", "HEAD")
			prepared, err := prepareHarnessPrivateWith(context.Background(), root, &launch, newTestRelayCell(t, relay), async.NewWatchCell(preparationSnapshot{}), true, launchPreparationReads())
			if err != nil {
				t.Fatal(err)
			}
			defer prepared.launch.Release()
			defer prepared.gitSetup.remove()
			requireNoRawLaunch(t, launch)
			if !tc.capture {
				if prepared.rawLaunch != nil {
					t.Fatal("retry captured a new base for an existing session")
				}
				return
			}
			if prepared.rawLaunch == nil {
				t.Fatal("retry did not capture a launch base")
			}
			if err := prepared.rawLaunch.WriteIfAbsent(t.Context()); err != nil {
				t.Fatal(err)
			}
			record, err := checkpoint.ReadLaunchRecord(checkpoint.SystemGit{}, launch.Cwd, launch.SessionID)
			if err != nil || record == nil || record.Base != want {
				t.Fatalf("record = %+v, %v, want base %s", record, err, want)
			}
		})
	}
}
