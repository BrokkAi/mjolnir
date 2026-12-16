// Port of the staged_reload_tests and reload_boot_tests modules of
// mj-worker/src/worker_runtime/unix/dispatch.rs.

//go:build unix || windows

package worker

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"weak"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func stagedReloadRequest(request core.RelayRequest) core.RelayRequestEnvelope {
	return core.RelayRequestEnvelope{
		RequestID:       "reload-test",
		ProtocolVersion: core.RelayProtocolVersion,
		Request:         request,
	}
}

func stagedReloadSetup(t *testing.T, root string) (*RelayCell, core.WorkerLaunchConfig, string) {
	t.Helper()
	durable, err := openRelay(t, root, "session-1", "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	relay := NewRelayCell(durable)
	var store string
	relay.Write(func(guard *DurableRelay) {
		if _, err := guard.RecordObservation(core.RelayObservationSessionOpened{NativeSessionID: "native"}); err != nil {

			t.Fatal(err)
		}
		if _, err := guard.RecordObservation(core.RelayObservationSessionConfigured{ConfigOptions: []acpschema.SessionConfigOption{}}); err != nil {

			t.Fatal(err)
		}
		guard.setAcpReady(true)
		store = *guard.OperationalState().StoreID
	})
	home := filepath.Join(root, "home")
	if err := os.Mkdir(home, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("source profile"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"launch.json", "ownership.json", "acp-supervisor.json", "current-git-setup"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("source "+name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	launch := launchConfig(home)
	launch.Cwd = root
	launch.SessionID = "session-1"
	operation := "move"
	launch.AcceptedReloadOperationID = &operation
	if err := launch.Write(filepath.Join(root, "launch.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "ownership.json"), []byte(`{"version":3,"session_id":"session-1","profile_id":"source","bundle_id":"bundle","target_template_id":"target"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	return relay, launch, store
}

func stagedReloadStage(t *testing.T, root string, launch core.WorkerLaunchConfig, store string) {
	t.Helper()
	candidate := filepath.Join(root, "reload-candidates/candidate")
	if err := os.MkdirAll(filepath.Join(candidate, "profile"), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(candidate, "profile/config.toml"), []byte("model = \"destination\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := launch.Write(filepath.Join(candidate, "launch.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(candidate, "ownership.json"), []byte(`{"version":3,"session_id":"session-1","profile_id":"destination","bundle_id":"bundle","target_template_id":"target"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	manifest, err := json.Marshal(core.ReloadCandidateManifest{
		OperationID:       "move",
		ExpectedStoreID:   store,
		CandidateID:       "candidate",
		Harness:           launch.Harness,
		TargetProfileHome: launch.HarnessHome,
		ClearPaths:        []string{"config.toml"},
		ProtectedPaths:    []string{},
		SharedLogin:       nil,
		ClearGithubToken:  false,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(candidate, "manifest.json"), manifest, 0o644); err != nil {
		t.Fatal(err)
	}
}

func stagedReloadHold(t *testing.T, relay *RelayCell, store string) {
	t.Helper()
	var response core.RelayResponseEnvelope
	relay.Write(func(guard *DurableRelay) {
		response = guard.Handle(stagedReloadRequest(core.RelayRequestHoldInPlaceMoveDispatch{
			OperationID: "move", ExpectedStoreID: store,
		}))
	})
	if _, ok := response.Body.(core.RelayResponseBodyOk); !ok {
		t.Fatalf("hold = %#v", response.Body)
	}
}

func stagedReloadLiveBytes(t *testing.T, root string) [][]byte {
	t.Helper()
	var live [][]byte
	for _, name := range []string{"launch.json", "ownership.json", "acp-supervisor.json", "current-git-setup", "home/config.toml"} {
		data, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Fatal(err)
		}
		live = append(live, data)
	}
	return live
}

func TestReloadAndMemoryRequestsShareTheReplicaPermit(t *testing.T) {
	skipOnWindows(t, windowsLacksInPlaceReload)
	root := t.TempDir()
	_, launch, store := stagedReloadSetup(t, root)
	memory := core.ProjectMemoryLaunchConfig{
		ProjectKey:   "test",
		Root:         filepath.Join(root, "home/projects/replica/memory"),
		BaselineRoot: filepath.Join(root, "home/projects/replica/.hel-memory-baseline"),
	}
	if err := os.MkdirAll(memory.Root, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(memory.Root, "note.md"), []byte("retained"), 0o644); err != nil {
		t.Fatal(err)
	}
	launchMemory := memory
	launch.ProjectMemory = &launchMemory
	stagedReloadStage(t, root, launch, store)
	pending := core.PendingInPlaceReload{
		OperationID:     "move",
		ExpectedStoreID: store,
		CandidateID:     "candidate",
	}
	if err := commitPendingReload(root, &pending); err != nil {
		t.Fatal(err)
	}
	// Queue reload first, then a relay request while the baseline is absent.
	// The request must resolve its endpoint only after reload publishes it.
	endpoint := newProjectMemoryEndpoint(nil)
	if err := endpoint.io.acquire(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	nextMemory := memory
	reload := core.SpawnBlocking(func() error {
		return applyReloadWithProjectMemory(context.Background(), endpoint, root, pending, &nextMemory, nil)
	})
	<-endpoint.reloadIoRequested
	requestEndpoint := endpoint
	response := core.SpawnBlocking(func() *core.RelayResponseEnvelope {
		head := core.ProjectMemorySnapshot{}
		return projectMemoryResponse(context.Background(), stagedReloadRequest(core.RelayRequestProjectMemoryTransfer{
			Action: core.ProjectMemoryTransferActionBeginTurnSnapshot{Absorbed: nil, HeadVersion: head.Version()},
		}), &requestEndpoint, &connectionProjectMemoryTransfer{}, "session-1", &core.ToolsInFlight{}, nil)
	})
	<-endpoint.ioRequested
	if _, err := os.Stat(memory.BaselineRoot); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the baseline exists before the reload: %v", err)
	}
	select {
	case <-reload.Done():
		t.Fatal("the reload finished without the permit")
	default:
	}
	select {
	case <-response.Done():
		t.Fatal("the request finished without the permit")
	default:
	}
	endpoint.io.release()
	applied, err := reload.Join(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if applied != nil {
		t.Fatal(applied)
	}
	answered, err := response.Join(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if answered == nil {
		t.Fatal("no response")
	}
	if _, ok := answered.Body.(core.RelayResponseBodyOk); !ok {
		t.Fatalf("%#v", answered)
	}
	if _, err := os.Stat(filepath.Join(memory.BaselineRoot, "note.md")); err != nil {
		t.Fatal(err)
	}
	retained, err := os.ReadFile(filepath.Join(memory.Root, "note.md"))
	if err != nil {
		t.Fatal(err)
	}
	if string(retained) != "retained" {
		t.Fatalf("%q", retained)
	}
}

func TestReloadCommitWalRenameIsPostcommitEvenWhenRelayPersistenceFails(t *testing.T) {
	root := t.TempDir()
	relay, launch, store := stagedReloadSetup(t, root)
	stagedReloadStage(t, root, launch, store)
	stagedReloadHold(t, relay, store)
	pending := core.PendingInPlaceReload{OperationID: "move", ExpectedStoreID: store, CandidateID: "candidate"}
	if err := commitPendingReload(root, &pending); err != nil {
		t.Fatal(err)
	}
	var committed bool
	relay.Write(func(guard *DurableRelay) {
		_, _, committed = guard.committedReloadOperation()
	})
	if committed {
		t.Fatal("the relay recorded the commit itself")
	}
	// Simulate failure persisting Committed, before the WAL directory sync.
	relay.Write(func(guard *DurableRelay) { guard.injectCommitWriteFault() })
	resolution, err := reloadFailureResolution(relay, "post-rename sync failure")
	if err != nil {
		t.Fatal(err)
	}
	if resolution.Kind != ReloadResolutionFailedAfterCommit {
		t.Fatalf("%+v", resolution)
	}
	if _, err := os.Stat(filepath.Join(root, core.PendingReloadFile)); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(filepath.Join(root, "reload-candidates/candidate")); err != nil || !info.IsDir() {
		t.Fatalf("the candidate is gone: %v", err)
	}
	// Rust's startup_failure is the typed failure the worker exits with.
	var failure error = core.WorkerHarnessStartupFailure{Message: "post-commit failure"}
	var startupFailure core.WorkerHarnessStartupFailure
	if !errors.As(failure, &startupFailure) {
		t.Fatal("not a worker startup failure")
	}
}

func TestReloadCommitRefusedBusyWrongStoreAndPrivatePreparationLeaveLiveFilesIntact(t *testing.T) {
	for _, reason := range []string{"busy", "store", "preparation"} {
		dir := t.TempDir()
		relay, launch, store := stagedReloadSetup(t, dir)
		if reason == "busy" {
			var submitted core.RelayResponseEnvelope
			relay.Write(func(guard *DurableRelay) {
				submitted = guard.Handle(stagedReloadRequest(core.RelayRequestSubmit{
					CommandID: "cmd-active",
					Command:   core.RelayCommandPrompt{Prompt: textPrompt("active turn")},
				}))
			})
			if _, ok := submitted.Body.(core.RelayResponseBodyOk); !ok {
				t.Fatalf("%#v", submitted)
			}
			var claimed []core.ClaimedRelayCommand
			var err error
			relay.Write(func(guard *DurableRelay) {
				claimed, err = guard.ClaimPendingCommands(true)
			})
			if err != nil {
				t.Fatal(err)
			}
			if len(claimed) != 1 {
				t.Fatalf("claimed %d", len(claimed))
			}
		}
		stagedReloadHold(t, relay, store)
		if reason == "preparation" {
			launch.BridgeCommand = filepath.Join(dir, "missing-bridge")
		}
		expected := store
		if reason == "store" {
			expected = "wrong-store"
		}
		stagedReloadStage(t, dir, launch, expected)
		before := stagedReloadLiveBytes(t, dir)
		commands := newCommandChannel(1)
		endpoint, endpointErr := credentialEndpoint(&launch)
		candidate := "candidate"
		response := restartHarnessInPlaceResponse(context.Background(), stagedReloadRequest(core.RelayRequestRestartHarnessInPlace{
			OperationID:     "move",
			ExpectedStoreID: expected,
			CandidateID:     &candidate,
			LaunchConfig:    launch,
		}), commands, relay, newSharedCredentials(credentialEndpointResult{endpoint: endpoint, err: endpointErr}),
			dir, &sharedSubagents{}, nil)
		if _, ok := response.Body.(core.RelayResponseBodyError); !ok {
			t.Fatalf("%s: %#v", reason, response)
		}
		select {
		case <-commands.rx.Ready():
			command, _, _ := commands.rx.TryRecv()
			t.Fatalf("%s: the refusal sent %#v", reason, command)
		default:
		}
		if after := stagedReloadLiveBytes(t, dir); !reflect.DeepEqual(after, before) {
			t.Fatalf("%s: live files changed", reason)
		}
	}
}

func TestIdleReloadRefusesWorkArrivingAfterStaging(t *testing.T) {
	skipOnWindows(t, windowsLacksInPlaceReload)
	root := t.TempDir()
	relay, launch, store := stagedReloadSetup(t, root)
	stagedReloadHold(t, relay, store)
	stagedReloadStage(t, root, launch, store)
	before := stagedReloadLiveBytes(t, root)
	commands := newCommandChannel(1)
	events, _ := newRuntimeEventChannel(1)
	owner := weak.Make(relay)
	session := servedSession{spec: &LaunchSpec{TerminalOwner: &owner, Harness: core.HarnessKindClaude}, events: events}
	for _, purpose := range []core.MovePurpose{core.MovePurposeManual, core.MovePurposeQuotaRetry} {
		candidate := "candidate"
		request := stagedReloadRequest(core.RelayRequestRestartHarnessInPlace{
			OperationID: "move", ExpectedStoreID: store, CandidateID: &candidate, LaunchConfig: launch, IdleFor: purpose,
		})
		response := make(chan core.RelayResponseEnvelope, 1)
		go func() {
			endpoint, err := credentialEndpoint(&launch)
			response <- restartHarnessInPlaceResponse(t.Context(), request, commands, relay,
				newSharedCredentials(credentialEndpointResult{endpoint: endpoint, err: err}), root, &sharedSubagents{}, nil)
		}()
		select {
		case early := <-response:
			t.Fatalf("refused before staging: %#v", early)
		case <-commands.rx.Ready():
		}
		reload := recvTest(commands.rx).(CommandRequestReloadLaunchConfig)
		if !session.canRetireBridge(purpose) {
			t.Fatal("idle bridge could not retire")
		}
		var permit *RuntimeEventPermit
		if purpose == core.MovePurposeManual {
			// The coordinator has not applied this event yet.
			var err error
			permit, err = events.Reserve(t.Context())
			if err != nil {
				t.Fatal(err)
			}
		} else {
			_, err := RelayWriteResult(relay, func(r *DurableRelay) (uint64, error) {
				return r.RecordObservation(core.RelayObservationNativeAgent{Event: core.NativeAgentEventSpawned{
					SessionID: "child", Name: "child", Task: "work",
				}})
			})
			if err != nil {
				t.Fatal(err)
			}
		}
		restart, done, err := session.command(reload)
		if permit != nil {
			permit.Release()
		}
		if err != nil || done || restart != nil {
			t.Fatalf("%s retired a busy bridge: %v %t %v", purpose, restart, done, err)
		}
		answer := <-response
		failure, ok := answer.Body.(core.RelayResponseBodyError)
		if !ok || failure.Error.Code != core.RelayErrorCodeInvalidState || !failure.Error.Retryable || failure.Error.Detail != nil {
			t.Fatalf("expected retryable refusal: %#v", answer)
		}
		if !reflect.DeepEqual(stagedReloadLiveBytes(t, root), before) {
			t.Fatal("refusal changed the live profile")
		}
	}
}

func TestReloadCommitRetryReportsInProgressAfterCandidateWasConsumed(t *testing.T) {
	skipOnWindows(t, windowsLacksInPlaceReload)
	root := t.TempDir()
	relay, launch, store := stagedReloadSetup(t, root)
	stagedReloadHold(t, relay, store)
	stagedReloadStage(t, root, launch, store)
	var refusal *core.RelayProtocolError
	relay.Write(func(guard *DurableRelay) {
		_, refusal = guard.admitInPlaceHarnessRestart("move", store)
	})
	if refusal != nil {
		t.Fatalf("%#v", refusal)
	}
	pending := core.PendingInPlaceReload{OperationID: "move", ExpectedStoreID: store, CandidateID: "candidate"}
	if err := commitPendingReload(root, &pending); err != nil {
		t.Fatal(err)
	}
	var err error
	relay.Write(func(guard *DurableRelay) {
		err = guard.markInPlaceHarnessCommitted("move", store)
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := applyCommittedReload(root, &pending); err != nil {
		t.Fatal(err)
	}
	writer, busy := tryAcquirePreparationWriter(relay.preparationWriter, "accepted reload")
	if busy != nil {
		t.Fatalf("%#v", busy)
	}
	defer writer.release()
	before := stagedReloadLiveBytes(t, root)
	commands := newCommandChannel(1)
	endpoint, endpointErr := credentialEndpoint(&launch)
	candidate := "candidate"
	for _, activeCommands := range []*commandChannel{commands, nil} {
		response := restartHarnessInPlaceResponse(context.Background(), stagedReloadRequest(core.RelayRequestRestartHarnessInPlace{
			OperationID:     "move",
			ExpectedStoreID: store,
			CandidateID:     &candidate,
			LaunchConfig:    launch,
		}), activeCommands, relay, newSharedCredentials(credentialEndpointResult{endpoint: endpoint, err: endpointErr}),
			root, &sharedSubagents{}, nil)
		failure, ok := response.Body.(core.RelayResponseBodyError)
		if !ok {
			t.Fatalf("expected in-progress reload: %#v", response.Body)
		}
		if failure.Error.Code != core.RelayErrorCodeInvalidState {
			t.Fatalf("code = %v", failure.Error.Code)
		}
		if detail, ok := failure.Error.Detail.(core.RelayErrorDetailReloadInProgress); !ok || detail.OperationID != "move" {
			t.Fatalf("detail = %#v", failure.Error.Detail)
		}
	}
	if after := stagedReloadLiveBytes(t, root); !reflect.DeepEqual(after, before) {
		t.Fatal("live files changed")
	}
	select {
	case <-commands.rx.Ready():
		command, _, _ := commands.rx.TryRecv()
		t.Fatalf("the retry sent %#v", command)
	default:
	}
}

func TestReloadCommitSessionFaultReturnsTypedFailureAndWorkerStartupExit(t *testing.T) {
	skipOnWindows(t, windowsLacksInPlaceReload)
	root := t.TempDir()
	relay, launch, store := stagedReloadSetup(t, root)
	stagedReloadHold(t, relay, store)
	stagedReloadStage(t, root, launch, store)
	commands := newCommandChannel(1)
	actor := core.Spawn(func() error {
		command := recvTest(commands.rx)
		reload, ok := command.(CommandRequestReloadLaunchConfig)
		if !ok || reload.OnRestart == nil {
			return errors.New("reload expected")
		}
		if reload.Leases != nil {
			defer reload.Leases.Release()
		}
		harnessReload, applied := newHarnessReload(reload.OnRestart)
		eventQueue := newRuntimeEventQueue(1)
		shells := NewUserShellRegistry(root, map[string]string{}, RuntimeEventSenderFrom(eventQueue))
		configuration := sessionConfigurationReady
		startup := newHarnessStartup()
		if _, err := observeAndRecord(context.Background(), relay, map[string]core.RelayCommand{},
			core.RuntimeEventHarnessRestarting{Message: "reload", Reload: harnessReload},
			runtimeEventReceiverFrom(eventQueue), &[]core.RuntimeEvent{}, &configuration, shells, &taskMonitors{}, nil, &startup, nil); err != nil {
			return err
		}
		outcome := <-applied
		if outcome.failure != nil || outcome.runtime == nil {
			return errors.New("the reload was not applied with a runtime")
		}
		if configuration != sessionConfigurationOpeningReload {
			return errors.New("the replacement is not opening as a reload")
		}
		_, failure := recordRuntimeEventWithStartup(relay, map[string]core.RelayCommand{},
			core.RuntimeEventSessionFault{Message: "replacement failed to open"}, &configuration, nil, &startup)
		var startupFailure core.WorkerHarnessStartupFailure
		if !errors.As(failure, &startupFailure) {
			return errors.New("the fault is not a worker startup failure")
		}
		resolution, err := reloadFailureResolution(relay, failure.Error())
		if err != nil {
			return err
		}
		reload.Resolved.answer(resolution)
		data, err := os.ReadFile(filepath.Join(root, "home/config.toml"))
		if err != nil {
			return err
		}
		if string(data) != "model = \"destination\"\n" {
			return errors.New("the destination profile was not applied: " + string(data))
		}
		return nil
	})
	endpoint, endpointErr := credentialEndpoint(&launch)
	candidate := "candidate"
	response := restartHarnessInPlaceResponse(context.Background(), stagedReloadRequest(core.RelayRequestRestartHarnessInPlace{
		OperationID:     "move",
		ExpectedStoreID: store,
		CandidateID:     &candidate,
		LaunchConfig:    launch,
	}), commands, relay, newSharedCredentials(credentialEndpointResult{endpoint: endpoint, err: endpointErr}),
		root, &sharedSubagents{}, nil)
	if err, joinErr := actor.Join(context.Background()); joinErr != nil || err != nil {
		t.Fatal(joinErr, err)
	}
	failure, ok := response.Body.(core.RelayResponseBodyError)
	if !ok {
		t.Fatalf("expected post-commit failure: %#v", response.Body)
	}
	if failure.Error.Code != core.RelayErrorCodeInternal {
		t.Fatalf("code = %v", failure.Error.Code)
	}
	if detail, ok := failure.Error.Detail.(core.RelayErrorDetailReloadFailedAfterCommit); !ok || detail.OperationID != "move" {
		t.Fatalf("detail = %#v", failure.Error.Detail)
	}
	var hold *core.InPlaceMoveHold
	relay.Write(func(guard *DurableRelay) {
		hold = guard.OperationalState().InPlaceMoveHold
	})
	if hold == nil || hold.ReloadPhase == nil || hold.ReloadPhase.Phase != core.InPlaceReloadPhaseFailedAfterCommit {
		t.Fatalf("hold = %#v", hold)
	}
}

// Hard-won: in-place Move: boot configuration promoted a terminal reload failure.
func TestFailedAfterCommitSurvivesBootAndLaterErrorResponse(t *testing.T) {
	root := t.TempDir()
	durable, err := openRelay(t, root, "session-1", "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	store := *durable.OperationalState().StoreID
	durable.Handle(core.RelayRequestEnvelope{
		RequestID:       "hold",
		ProtocolVersion: core.RelayProtocolVersion,
		Request:         core.RelayRequestHoldInPlaceMoveDispatch{OperationID: "move", ExpectedStoreID: store},
	})
	if err := durable.markInPlaceHarnessFailedAfterCommit("move", store, "original failure"); err != nil {
		t.Fatal(err)
	}
	durable.Shutdown()
	reopened, err := openRelay(t, root, "session-1", "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	relay := NewRelayCell(reopened)
	configuration := sessionConfigurationOpening
	startup := newHarnessStartup()
	if _, err := recordRuntimeEventWithStartup(relay, map[string]core.RelayCommand{},
		core.RuntimeEventSessionConfigured{ConfigOptions: []acpschema.SessionConfigOption{}}, &configuration, nil, &startup); err != nil {
		t.Fatal(err)
	}
	failedAfterCommit := func(hold *core.InPlaceMoveHold) bool {
		return hold.ReloadPhase != nil &&
			hold.ReloadPhase.Phase == core.InPlaceReloadPhaseFailedAfterCommit &&
			hold.ReloadPhase.Message == "original failure"
	}
	var hold *core.InPlaceMoveHold
	relay.Write(func(guard *DurableRelay) {
		hold = guard.OperationalState().InPlaceMoveHold
	})
	if hold == nil {
		t.Fatal("the hold is gone")
	}
	if hold.HarnessRestarted {
		t.Fatal("boot configuration recorded a restart")
	}
	if !failedAfterCommit(hold) {
		t.Fatalf("phase = %#v", hold.ReloadPhase)
	}
	response := reloadErrorResponse(relay, "move", "later error")
	body, ok := response.(core.RelayResponseBodyError)
	if !ok {
		t.Fatalf("expected error, got %#v", response)
	}
	if body.Error.Message != "original failure" {
		t.Fatalf("message = %q", body.Error.Message)
	}
	if _, ok := body.Error.Detail.(core.RelayErrorDetailReloadFailedAfterCommit); !ok {
		t.Fatalf("detail = %#v", body.Error.Detail)
	}
	relay.Write(func(guard *DurableRelay) {
		hold = guard.OperationalState().InPlaceMoveHold
	})
	if hold == nil {
		t.Fatal("the hold is gone")
	}
	if !failedAfterCommit(hold) {
		t.Fatalf("phase = %#v", hold.ReloadPhase)
	}
}

func TestReloadCommitReadyAfterBootSettlesTheDurableHold(t *testing.T) {
	root := t.TempDir()
	durable, err := openRelay(t, root, "session-1", "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	store := *durable.OperationalState().StoreID
	durable.Handle(core.RelayRequestEnvelope{
		RequestID:       "hold",
		ProtocolVersion: core.RelayProtocolVersion,
		Request:         core.RelayRequestHoldInPlaceMoveDispatch{OperationID: "move", ExpectedStoreID: store},
	})
	if err := durable.markInPlaceHarnessCommitted("move", store); err != nil {
		t.Fatal(err)
	}
	durable.Shutdown()
	reopened, err := openRelay(t, root, "session-1", "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	relay := NewRelayCell(reopened)
	configuration := sessionConfigurationOpening
	startup := newHarnessStartup()
	if _, err := recordRuntimeEventWithStartup(relay, map[string]core.RelayCommand{},
		core.RuntimeEventSessionConfigured{ConfigOptions: []acpschema.SessionConfigOption{}}, &configuration, nil, &startup); err != nil {
		t.Fatal(err)
	}
	var hold *core.InPlaceMoveHold
	relay.Write(func(guard *DurableRelay) {
		hold = guard.OperationalState().InPlaceMoveHold
	})
	if hold == nil {
		t.Fatal("the hold is gone")
	}
	if !hold.HarnessRestarted {
		t.Fatal("the hold does not record the restart")
	}
	if hold.ReloadPhase == nil || hold.ReloadPhase.Phase != core.InPlaceReloadPhaseStarted {
		t.Fatalf("phase = %#v", hold.ReloadPhase)
	}
}

func TestFencedLiveReloadAdvancesRevisionAndIncludesReload(t *testing.T) {
	skipOnWindows(t, windowsLacksInPlaceReload)
	root := t.TempDir()
	_, launch, store := stagedReloadSetup(t, root)
	stagedReloadStage(t, root, launch, store)
	if err := os.Rename(filepath.Join(root, "launch.json"), filepath.Join(root, core.FencedWorkerSettingsFile)); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(root, core.ReloadCandidatesDir), filepath.Join(root, core.FencedReloadCandidatesDir)); err != nil {
		t.Fatal(err)
	}
	candidate := filepath.Join(root, core.FencedReloadCandidatesDir, "candidate")
	if err := os.Rename(filepath.Join(candidate, "launch.json"), filepath.Join(candidate, core.FencedWorkerSettingsFile)); err != nil {
		t.Fatal(err)
	}
	seedPendingLaunch(t, root, LaunchRecord{OperationID: "worker-owner-live", BuildID: "build", BootInputs: "inputs"})
	owner, err := WorkerRootOwnerAcquire(root)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Release()
	if result, err := owner.AcceptLaunch(1, "worker-owner-live", "build", "inputs"); err != nil || result != LaunchDidAccept {
		t.Fatalf("accept: %s %v", result, err)
	}
	if err := SetWorkerRootLayout(root); err != nil {
		t.Fatal(err)
	}
	defer func() { workerRootLayout = core.WorkerRootLayouts(false) }()
	SetEvidenceLaunchID("worker-owner-live")
	defer SetEvidenceLaunchID("")
	before, err := ReadLaunchRecord(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := owner.AdvanceSettingsRevision(); err != nil {
		t.Fatal(err)
	}
	pending := core.PendingInPlaceReload{OperationID: "move", ExpectedStoreID: store, CandidateID: "candidate"}
	if err := commitPendingReload(root, &pending); err != nil {
		t.Fatal(err)
	}
	if err := applyReloadWithProjectMemory(context.Background(), newProjectMemoryEndpoint(nil), root, pending, nil, owner); err != nil {
		t.Fatal(err)
	}
	after, err := ReadLaunchRecord(root)
	if err != nil {
		t.Fatal(err)
	}
	if after.Revision <= before.Revision || after.IncludedReloadID != "move" {
		t.Fatalf("record: before=%+v after=%+v", before, after)
	}
	if _, err := os.Stat(filepath.Join(root, core.FencedPendingReloadFile)); !os.IsNotExist(err) {
		t.Fatalf("marker remains: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "launch.json")); !os.IsNotExist(err) {
		t.Fatalf("legacy settings recreated: %v", err)
	}
	settings, err := os.ReadFile(filepath.Join(root, core.FencedWorkerSettingsFile))
	if err != nil {
		t.Fatal(err)
	}
	owner.Release()
	result, err := publishFixture(root, before.Revision, LaunchAccepted, "worker-owner-next", "build", settings)
	if err != nil || result != LaunchUnexpectedRevision {
		t.Fatalf("stale publication: %s %v", result, err)
	}
}
