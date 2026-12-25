//go:build unix

package sessionruntime

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// unverifiedFixtureEvent changes an observation after its digest was computed.
func unverifiedFixtureEvent(t *testing.T) core.RelayEvent {
	t.Helper()
	event := core.RelayEvent{Format: core.RelayEventFormatV2, Ordinal: 1, RecordedAtMs: 100, Observation: core.RelayObservationWarning{Message: "original"}}
	digest, err := core.RelayEventDigest(&event)
	if err != nil {
		t.Fatal(err)
	}
	event.Digest = digest
	encoded, err := core.SerdeJSON(&event)
	if err != nil {
		t.Fatal(err)
	}
	damaged := strings.Replace(string(encoded), `"original"`, `"corrupted"`, 1)
	if damaged == string(encoded) {
		t.Fatal("missing original message")
	}
	if err := json.Unmarshal([]byte(damaged), &event); err != nil {
		t.Fatal(err)
	}
	return event
}

func TestUnverifiedFixtureEventFailsDigestVerification(t *testing.T) {
	event := unverifiedFixtureEvent(t)
	err := core.ValidateRelayEventSelf(&event)
	if err == nil || !strings.Contains(err.Error(), "relay event 1 digest is invalid") {
		t.Fatalf("fixture must fail digest verification: %v", err)
	}
	good := event
	digest, err := core.RelayEventDigest(&good)
	if err != nil {
		t.Fatal(err)
	}
	good.Digest = digest
	if err := core.ValidateRelayEventSelf(&good); err != nil {
		t.Fatalf("the same event with a corrected digest must verify: %v", err)
	}
}

func TestDecodeAttachmentWrapsVerificationFailures(t *testing.T) {
	event := unverifiedFixtureEvent(t)
	relay := &RelayClient{protocolVersion: core.RelayProtocolVersion}
	state := core.RelayOperationalState{
		SessionID:     "session-1",
		LatestOrdinal: 1,
		LatestDigest:  event.Digest,
	}
	request := core.RelayRequestAttach{AfterOrdinal: 0, AfterDigest: core.RelayEventGenesisDigest}
	_, err := relay.decodeAttachment(request, smReply(core.RelayResponsePayloadAttached{
		State: state, Events: []core.RelayEvent{event}, ThroughOrdinal: 1, ThroughDigest: event.Digest,
	}))
	failure, ok := RelayEventVerificationFailure(err)
	if !ok {
		t.Fatalf("digest failure must classify as verification: %v", err)
	}
	if failure.Ordinal != 1 {
		t.Fatalf("ordinal = %d, want 1", failure.Ordinal)
	}
	if !strings.Contains(err.Error(), "verify relay attachment event chain: relay event 1 digest is invalid") {
		t.Fatalf("message text changed: %v", err)
	}

	good := event
	digest, err2 := core.RelayEventDigest(&good)
	if err2 != nil {
		t.Fatal(err2)
	}
	good.Digest = digest
	state.LatestDigest = digest
	_, err = relay.decodeAttachment(request, smReply(core.RelayResponsePayloadAttached{
		State: state, Events: []core.RelayEvent{good}, ThroughOrdinal: 1, ThroughDigest: strings.Repeat("0", 64),
	}))
	failure, ok = RelayEventVerificationFailure(err)
	if !ok || failure.Ordinal != 1 {
		t.Fatalf("frontier mismatch must classify as verification at the frontier: %v (%+v)", err, failure)
	}
	if !strings.Contains(err.Error(), "frontier does not match") {
		t.Fatalf("message text changed: %v", err)
	}
}

// unverifiedTestActor is a session actor that is not running: the test
// drives one handler at a time, as the pending-plan test does.
func unverifiedTestActor(t *testing.T, target sessiontypes.RelaySessionTarget) (*sessionActor, *async.WatchCellReader[client.ManagedSessionView], *async.Unbounded[ReturnedConnection]) {
	t.Helper()
	_, commandsRx := async.NewMpsc[ActorCommand](1)
	releases := async.NewUnbounded[ReturnedConnection]()
	_, retirementRx := async.NewWatch(false)
	viewTx := async.NewWatchCell(client.ManagedSessionView{})
	viewRx := viewTx.Reader()
	updates, _ := CoalescedUpdateChannel()
	_, recoveryRx := async.NewWatch(target.WorkerRecovery)
	actor := newSessionActor(context.Background(), target, NewActorCommandQueue(commandsRx, target.SessionID), releases, retirementRx, viewTx, updates, recoveryRx)
	t.Cleanup(actor.stopStorage)
	return actor, viewRx, releases
}

func minimalConnection(client *RelayClient, state core.RelayOperationalState) *StandaloneSession {
	lifetime, cancel := context.WithCancel(context.Background())
	return &StandaloneSession{
		Client:         client,
		Operational:    core.NewSharedSnapshot(state),
		historyJobs:    async.NewJoinSet[core.HistoryResult](),
		historyActive:  map[string]async.AbortHandle{},
		historyFailed:  map[string]struct{}{},
		guardianJobs:   async.NewJoinSet[core.GuardianReviewResult](),
		guardianActive: map[string]struct{}{},
		lifetime:       lifetime,
		cancelLifetime: cancel,
	}
}

// A verification failure on an established connection publishes the
// unverified-events view on the first failure (no unreachable threshold),
// carrying the connection's own snapshot (hello build and last synced
// operational state). No fresh Status is probed for: the next tick's
// reconnect carries a fresh one.
func TestTickFailedPublishesUnverifiedImmediately(t *testing.T) {
	if !isolatedProjectionChild(t, "MJ_TEST_TICK_UNVERIFIED_CHILD") {
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer func() { _ = writer.Shutdown() }()
	RegisterLeasedRelaySession()
	root := t.TempDir()
	durable, err := worker.DurableRelayOpen(root, core.LeasedRelaySession, "test")
	if err != nil {
		t.Fatal(err)
	}
	relayClient, peer := relayRecordingPeer(t, &lockedRelay{relay: durable}, nil, nil)
	defer func() { <-peer }()
	// The duplex fixture never exchanges hello; record the build a real
	// connect would have negotiated so the probe has one to carry.
	peerBuild := "peer-build"
	relayClient.workerBuild = &peerBuild

	target := LeasedRelayTarget(root)
	actor, viewRx, _ := unverifiedTestActor(t, target)
	actor.connection = minimalConnection(relayClient, durable.OperationalState())
	err = &RelayEventVerificationError{
		Ordinal: 7,
		Err:     errors.New("verify relay attachment event chain: relay event 7 digest is invalid"),
	}
	if stop := actor.tickFailed(err); stop {
		t.Fatal("an unverified worker is alive; its actor must not stop")
	}
	if actor.failures != 1 {
		t.Fatalf("failures = %d, want the first failure already published", actor.failures)
	}
	view := viewRx.BorrowAndUpdate()
	if view.Error == nil || view.Error.Kind != wiretypes.ViewErrorKindUnverifiedEvents {
		t.Fatalf("view error = %+v, want unverified_events", view.Error)
	}
	if !strings.Contains(view.Error.Message, "worker events failed verification") ||
		!strings.Contains(view.Error.Message, "relay event 7 digest is invalid") {
		t.Fatalf("view message = %q", view.Error.Message)
	}
	if view.Snapshot == nil || view.Snapshot.WorkerBuild == nil || *view.Snapshot.WorkerBuild != peerBuild {
		t.Fatalf("view snapshot build = %+v, want the hello build", view.Snapshot)
	}
	if got := view.Snapshot.Operational.Get(); got == nil || got.SessionID != core.LeasedRelaySession {
		t.Fatalf("view snapshot operational = %+v, want the connection's last synced state", got)
	}
}

// The failed connect path carries the snapshot it already built — the
// stored transcript, the hello build and the Status state — onto the
// verification error, instead of discarding them when the first sync
// rejects an event.
func TestConnectCarriesHelloAndStatusOnVerificationFailure(t *testing.T) {
	if !isolatedProjectionChild(t, "MJ_TEST_CONNECT_UNVERIFIED_CHILD") {
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer func() { _ = writer.Shutdown() }()
	RegisterLeasedRelaySession()
	root := t.TempDir()
	durable, err := worker.DurableRelayOpen(root, core.LeasedRelaySession, "test")
	if err != nil {
		t.Fatal(err)
	}
	oldBuild := "old-build"
	durable.SetWorkerBuild(&oldBuild)
	// Event 1 is good and already projected (the stored transcript); event
	// 2 is the one the peer rewrites below, so the connect fails on it
	// with the stored projection in hand.
	if _, err := durable.RecordObservation(core.RelayObservationWarning{Message: "first"}); err != nil {
		t.Fatal(err)
	}
	storedState := durable.OperationalState()
	stored := core.MaterializedSessionEmpty(core.LeasedRelaySession)
	stored.AppliedEventOrdinal = storedState.LatestOrdinal
	stored.AppliedEventDigest = storedState.LatestDigest
	stored.Transcript = append(stored.Transcript, &core.TranscriptItem{
		StableID:        "stored-1",
		Position:        1,
		CreatedAtMs:     1,
		LastChangedAtMs: 1,
		Body:            core.TranscriptBodySystem{Text: "stored transcript"},
	})
	if err := store.SaveMaterializedSession(&stored); err != nil {
		t.Fatal(err)
	}
	if _, err := durable.RecordObservation(core.RelayObservationWarning{Message: "quota probability 6.640116052643908e-6"}); err != nil {
		t.Fatal(err)
	}
	target := LeasedRelayTarget(root)
	controller, peerConn := bufferedDuplex(t)
	relayClient := duplexRelayClient(controller, core.LeasedRelaySession)
	// The duplex fixture skips the hello exchange; record the build a real
	// connect would have negotiated from it.
	relayClient.workerBuild = &oldBuild
	peerDone := make(chan struct{})
	go func() {
		defer close(peerDone)
		reader := bufio.NewReader(peerConn)
		for {
			line, err := reader.ReadBytes('\n')
			if err != nil {
				return
			}
			var request core.RelayRequestEnvelope
			if err := json.Unmarshal(line, &request); err != nil {
				t.Errorf("decode relay request: %v", err)
				return
			}
			var response core.RelayResponseEnvelope
			if _, away := request.Request.(core.RelayRequestSetOperatorAway); away {
				response = core.RelayResponseEnvelope{
					RequestID:       request.RequestID,
					ProtocolVersion: request.ProtocolVersion,
					Body:            core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadStatus{State: durable.OperationalState()}},
				}
			} else {
				response = durable.Handle(request)
			}
			if ok, isOk := response.Body.(core.RelayResponseBodyOk); isOk {
				if attached, isAttached := ok.Payload.(core.RelayResponsePayloadAttached); isAttached && len(attached.Events) > 0 {
					// Change the journaled observation without updating its digest.
					event := attached.Events[0]
					warning := event.Observation.(core.RelayObservationWarning)
					warning.Message += " (rewritten)"
					event.Observation = warning
					attached.Events[0] = event
					response.Body = core.RelayResponseBodyOk{Payload: attached}
				}
			}
			if err := core.WriteRelayFrame(peerConn, response); err != nil {
				return
			}
		}
	}()
	_, err = connectStandaloneInner(context.Background(), &target, relayClient, nil)
	<-peerDone
	failure, ok := RelayEventVerificationFailure(err)
	if !ok {
		t.Fatalf("connect must fail verification: %v", err)
	}
	if failure.Snapshot == nil {
		t.Fatal("the failure must carry the connect's snapshot, not an empty transcript")
	}
	if failure.Snapshot.WorkerBuild == nil || *failure.Snapshot.WorkerBuild != oldBuild {
		t.Fatalf("carried build = %+v, want the hello build", failure.Snapshot.WorkerBuild)
	}
	if got := failure.Snapshot.Operational.Get(); got == nil || got.SessionID != core.LeasedRelaySession {
		t.Fatalf("carried operational = %+v, want the Status state", got)
	}
	transcript := failure.Snapshot.Materialized.Transcript
	if len(transcript) != 1 || transcript[0].StableID != "stored-1" {
		t.Fatalf("carried transcript = %+v, want the stored item", transcript)
	}
}

// An older-build Go worker (before the unreadable_history flag existed)
// refuses Attach with an ordinary Desynchronized when its journal holds
// a row this build cannot verify. Repair replays from genesis and hits
// the same refusal, so sync fails after repair: for a non-current hello
// build that failure must classify as a verification failure carrying
// the connect's snapshot (so the unverified lease can replace the idle
// worker), while a current-build worker with the same refusal keeps
// today's ordinary error.
func TestRepairDesyncClassifiesAsVerificationForOlderBuild(t *testing.T) {
	if !isolatedProjectionChild(t, "MJ_TEST_DESYNC_REPAIR_UNVERIFIED_CHILD") {
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer func() { _ = writer.Shutdown() }()
	RegisterLeasedRelaySession()
	record := store.CheckpointTestSession(core.LeasedRelaySession)
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	durable, err := worker.DurableRelayOpen(root, core.LeasedRelaySession, "test")
	if err != nil {
		t.Fatal(err)
	}
	oldBuild := "old-build"
	durable.SetWorkerBuild(&oldBuild)
	if _, err := durable.RecordObservation(core.RelayObservationWarning{Message: "first"}); err != nil {
		t.Fatal(err)
	}
	storedState := durable.OperationalState()
	stored := core.MaterializedSessionEmpty(core.LeasedRelaySession)
	stored.AppliedEventOrdinal = storedState.LatestOrdinal
	stored.AppliedEventDigest = storedState.LatestDigest
	stored.Transcript = append(stored.Transcript, &core.TranscriptItem{
		StableID:        "stored-1",
		Position:        1,
		CreatedAtMs:     1,
		LastChangedAtMs: 1,
		Body:            core.TranscriptBodySystem{Text: "stored transcript"},
	})
	if err := store.SaveMaterializedSession(&stored); err != nil {
		t.Fatal(err)
	}
	if _, err := durable.RecordObservation(core.RelayObservationWarning{Message: "second"}); err != nil {
		t.Fatal(err)
	}
	latestDigest := durable.OperationalState().LatestDigest
	target := LeasedRelayTarget(root)

	// acknowledged, when set, is the worker's retained boundary in Status.
	// earliest is the refusal's EarliestAvailable: 2, past every cursor the
	// daemon asks for, is the shape of unreadable history; at or below the
	// requested cursor it is an ordinary cursor refusal.
	connect := func(build *string, acknowledged, earliest uint64) error {
		t.Helper()
		controller, peerConn := bufferedDuplex(t)
		relayClient := duplexRelayClient(controller, core.LeasedRelaySession)
		relayClient.workerBuild = build
		peerDone := make(chan struct{})
		go func() {
			defer close(peerDone)
			reader := bufio.NewReader(peerConn)
			for {
				line, err := reader.ReadBytes('\n')
				if err != nil {
					return
				}
				var request core.RelayRequestEnvelope
				if err := json.Unmarshal(line, &request); err != nil {
					t.Errorf("decode relay request: %v", err)
					return
				}
				var response core.RelayResponseEnvelope
				switch {
				case isAttachRequest(request):
					// The older worker's ordinary refusal: desynchronized,
					// with no unreadable_history flag.
					response = core.RelayResponseEnvelope{
						RequestID:       request.RequestID,
						ProtocolVersion: request.ProtocolVersion,
						Body: core.RelayResponseBodyError{Error: core.RelayProtocolError{
							Code:      core.RelayErrorCodeDesynchronized,
							Message:   "relay cursor is desynchronized",
							Retryable: false,
							Detail: core.RelayErrorDetailDesynchronized{
								RequestedAfter:    request.Request.(core.RelayRequestAttach).AfterOrdinal,
								EarliestAvailable: earliest,
								EarliestDigest:    latestDigest,
							},
						}},
					}
				case isAwayRequest(request):
					response = core.RelayResponseEnvelope{
						RequestID:       request.RequestID,
						ProtocolVersion: request.ProtocolVersion,
						Body:            core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadStatus{State: durable.OperationalState()}},
					}
				default:
					response = durable.Handle(request)
					if ok, isOk := response.Body.(core.RelayResponseBodyOk); isOk && acknowledged != 0 {
						if status, isStatus := ok.Payload.(core.RelayResponsePayloadStatus); isStatus {
							status.State.AcknowledgedThrough = acknowledged
							response.Body = core.RelayResponseBodyOk{Payload: status}
						}
					}
				}
				if err := core.WriteRelayFrame(peerConn, response); err != nil {
					return
				}
			}
		}()
		_, err := connectStandaloneInner(context.Background(), &target, relayClient, nil)
		<-peerDone
		return err
	}

	err = connect(&oldBuild, 0, 2)
	failure, ok := RelayEventVerificationFailure(err)
	if !ok {
		t.Fatalf("older-build desync surviving repair must classify as verification: %v", err)
	}
	if failure.Ordinal != 2 {
		t.Fatalf("failure ordinal = %d, want the first event the daemon could not get (2)", failure.Ordinal)
	}
	if !strings.Contains(err.Error(), "cannot catch up from ordinal 1") {
		t.Fatalf("descriptive error lost: %v", err)
	}
	if failure.Snapshot == nil {
		t.Fatal("the failure must carry the connect's snapshot")
	}
	if failure.Snapshot.WorkerBuild == nil || *failure.Snapshot.WorkerBuild != oldBuild {
		t.Fatalf("carried build = %+v, want the hello build", failure.Snapshot.WorkerBuild)
	}
	if got := failure.Snapshot.Operational.Get(); got == nil || got.SessionID != core.LeasedRelaySession {
		t.Fatalf("carried operational = %+v, want the Status state", got)
	}
	transcript := failure.Snapshot.Materialized.Transcript
	if len(transcript) != 1 || transcript[0].StableID != "stored-1" {
		t.Fatalf("carried transcript = %+v, want the stored item", transcript)
	}

	// The worker's refusal of the daemon's own cursor decides, not what a
	// repair said. A repair that fails locally (here its checkpoint archive
	// is missing) still leaves damage only a new worker can step past.
	withCheckpoint := record
	withCheckpoint.Checkpoint = &core.CheckpointMetadata{
		ArchivePath:   filepath.Join(t.TempDir(), "missing.hel.zip"),
		Sha256:        strings.Repeat("a", 64),
		CreatedAt:     "2026-12-10T00:00:00Z",
		EventFrontier: 1,
	}
	if err := store.SaveSession(&withCheckpoint); err != nil {
		t.Fatal(err)
	}
	err = connect(&oldBuild, 0, 2)
	if _, isVerification := RelayEventVerificationFailure(err); !isVerification {
		t.Fatalf("damage behind a local repair failure must still classify: %v", err)
	}
	if !strings.Contains(err.Error(), "verify projection repair checkpoint") {
		t.Fatalf("local repair error = %v, want the checkpoint verification failure kept", err)
	}
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}

	// Nor does a repair cursor (genesis) behind the worker's retained
	// history hide damage after the daemon's own cursor (1), which is still
	// retained: the new worker can resume from that cursor.
	err = connect(&oldBuild, 1, 2)
	if _, isVerification := RelayEventVerificationFailure(err); !isVerification {
		t.Fatalf("damage after a retained cursor must classify when only the repair cursor is pruned: %v", err)
	}

	// An ordinary cursor refusal names the retained boundary at or below
	// the requested cursor (a wrong digest, a cursor past the frontier). A
	// new worker inherits the same journal and refuses it the same way, so
	// even an older build keeps the ordinary error.
	err = connect(&oldBuild, 0, 1)
	if _, isVerification := RelayEventVerificationFailure(err); isVerification {
		t.Fatalf("an ordinary cursor refusal must keep the ordinary error: %v", err)
	}
	if err == nil || !strings.Contains(err.Error(), "cannot catch up from ordinal 1") {
		t.Fatalf("ordinary refusal error = %v, want the ordinary catch-up failure", err)
	}

	// A daemon cursor behind the worker's retained history is pruning.
	err = connect(&oldBuild, 2, 2)
	if _, isVerification := RelayEventVerificationFailure(err); isVerification {
		t.Fatalf("a pruned daemon cursor must keep the ordinary error: %v", err)
	}

	currentBuild := core.WorkerBuildID()
	err = connect(&currentBuild, 0, 2)
	if _, isVerification := RelayEventVerificationFailure(err); isVerification {
		t.Fatalf("current-build desync must keep the ordinary error: %v", err)
	}
	if err == nil || !strings.Contains(err.Error(), "cannot catch up from ordinal 1") {
		t.Fatalf("current-build error = %v, want the ordinary catch-up failure", err)
	}
}

// Mail syncs before it is sent. When that sync finds damaged events and the
// repair that follows then fails on the daemon's own store, the damage decides:
// the connection goes, and no outage of the store begins.
func TestMailAfterDamagedEventsAndAFailedRepairDropsTheConnection(t *testing.T) {
	if !isolatedProjectionChild(t, "MJ_TEST_UNVERIFIED_MAIL_CHILD") {
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer func() { _ = writer.Shutdown() }()
	RegisterLeasedRelaySession()
	root := t.TempDir()
	durable, err := worker.DurableRelayOpen(root, core.LeasedRelaySession, "test")
	if err != nil {
		t.Fatal(err)
	}
	oldBuild := "old-build"
	durable.SetWorkerBuild(&oldBuild)
	if _, err := durable.RecordObservation(core.RelayObservationWarning{Message: "first"}); err != nil {
		t.Fatal(err)
	}
	latestDigest := durable.OperationalState().LatestDigest

	controller, peerConn := bufferedDuplex(t)
	relayClient := duplexRelayClient(controller, core.LeasedRelaySession)
	relayClient.workerBuild = &oldBuild
	// Once damaged, the older worker refuses the daemon's cursor. It has kept
	// its whole history, so it still takes the cursor a repair starts from. The
	// store fails at that point: after the daemon has read its projection, and
	// before the repair replaces it.
	var damaged atomic.Bool
	breakProjection := func() error {
		database, err := sql.Open("sqlite", "file:"+store.DatabasePath()+"?mode=rw&_pragma=busy_timeout(5000)")
		if err != nil {
			return err
		}
		defer database.Close()
		_, err = database.Exec("ALTER TABLE materialized_sessions RENAME TO unreadable_materialized_sessions")
		return err
	}
	peerDone := make(chan struct{})
	go func() {
		defer close(peerDone)
		reader := bufio.NewReader(peerConn)
		for {
			line, err := reader.ReadBytes('\n')
			if err != nil {
				return
			}
			var request core.RelayRequestEnvelope
			if err := json.Unmarshal(line, &request); err != nil {
				t.Errorf("decode relay request: %v", err)
				return
			}
			response := core.RelayResponseEnvelope{RequestID: request.RequestID, ProtocolVersion: request.ProtocolVersion}
			attach, isAttach := request.Request.(core.RelayRequestAttach)
			acknowledge, isAcknowledge := request.Request.(core.RelayRequestAcknowledge)
			switch {
			case isAttach && attach.AfterOrdinal > 0 && damaged.Load():
				response.Body = core.RelayResponseBodyError{Error: core.RelayProtocolError{
					Code:    core.RelayErrorCodeDesynchronized,
					Message: "relay cursor is desynchronized",
					Detail: core.RelayErrorDetailDesynchronized{
						RequestedAfter:    attach.AfterOrdinal,
						EarliestAvailable: attach.AfterOrdinal + 1,
						EarliestDigest:    latestDigest,
					},
				}}
			case isAttach && damaged.Load():
				if err := breakProjection(); err != nil {
					t.Errorf("break the projection table: %v", err)
				}
				response = durable.Handle(request)
			case isAcknowledge:
				response.Body = core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadAcknowledged(acknowledge)}
			case isAwayRequest(request):
				response.Body = core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadStatus{State: durable.OperationalState()}}
			default:
				response = durable.Handle(request)
			}
			if err := core.WriteRelayFrame(peerConn, response); err != nil {
				return
			}
		}
	}()
	target := LeasedRelayTarget(root)
	connection, err := connectStandaloneInner(t.Context(), &target, relayClient, nil)
	if err != nil {
		t.Fatal(err)
	}
	actor, _, _ := unverifiedTestActor(t, target)
	actor.connection = connection
	event := smMailboxEvent(t, "mail-after-damage", "mail")
	damaged.Store(true)

	reply, response := async.NewOneshot[SubmitReply]()
	actor.handleCommand(ActorCommandSubmit{QueuedAt: time.Now(), CommandID: store.MailboxCommandID(event.Key), Command: core.RelayCommandDeliverMailboxEvent{Event: event}, Reply: reply})
	answer := smMustRecv(t, response, 30*time.Second, "the mail was answered")
	// Both failures have to be in the answer, or this test shows nothing.
	if answer.Failure == nil || !answer.Failure.localStore || !strings.Contains(answer.Failure.Failure.Message, "cannot catch up from ordinal") {
		t.Fatalf("answer = %+v, want a repair that failed on the store", answer.Failure)
	}
	if actor.connection != nil {
		t.Error("the connection with damaged events was kept")
		actor.dropConnection()
	}
	if actor.storeFailures != 0 {
		t.Error("damaged events began an outage of the store")
	}
	<-peerDone
}

func isAttachRequest(request core.RelayRequestEnvelope) bool {
	_, ok := request.Request.(core.RelayRequestAttach)
	return ok
}

func isAwayRequest(request core.RelayRequestEnvelope) bool {
	_, ok := request.Request.(core.RelayRequestSetOperatorAway)
	return ok
}

// unverifiedFakeRelay plays an older-build worker for the unverified lease:
// hello with an old build, Status from the environment's state JSON, and
// reserve_idle answered from MJ_TEST_RESERVE_OK. Every method it sees is
// appended to the log file in its third argument.
const unverifiedFakeRelay = `
import json, os, sys, time
protocol, session, logpath = int(sys.argv[1]), sys.argv[2], sys.argv[3]
controlpath = sys.argv[4] if len(sys.argv) > 4 else ""
reserved_id = None
status_count = 0
def barrier_mode():
    if controlpath and os.path.exists(controlpath):
        with open(controlpath) as out:
            return out.read().strip()
    return os.environ.get("MJ_TEST_BARRIER", "")
for line in sys.stdin:
    req = json.loads(line)
    method = req["request"]["method"]
    with open(logpath, "a") as out:
        out.write(method + "\n")
    if method == "hello":
        payload = {"type": "hello", "data": {"negotiated": protocol, "relay_version": "fake-old", "session_id": session, "worker_build": os.environ.get("MJ_TEST_UNVERIFIED_BUILD", "old-build")}}
    elif method == "status":
        status_count += 1
        if barrier_mode() == "delay-status" and status_count == 1:
            # Never answer: block until the client closes the connection
            # (stdin EOF), then log the close and exit. The hold ends only
            # when the actor abandons this Status, however long that takes.
            sys.stdin.buffer.read()
            with open(logpath, "a") as out:
                out.write("closed\n")
            sys.exit(0)
        state = json.loads(os.environ["MJ_TEST_UNVERIFIED_STATE"])
        state["session_id"] = session
        mode = barrier_mode()
        if reserved_id is not None and mode in ("ready", "never-idle"):
            state["checkpoint_barrier"] = reserved_id
            state["checkpoint_ready"] = {"ordinal": state["latest_ordinal"], "digest": state["latest_digest"]}
            if mode == "never-idle":
                state["execution"] = "running"
        payload = {"type": "status", "data": state}
    elif method == "reserve_idle":
        ordinal = 1 if os.environ.get("MJ_TEST_RESERVE_OK") == "1" else None
        if ordinal is not None:
            reserved_id = req["request"]["params"].get("command_id")
        payload = {"type": "idle_reservation", "data": {"ordinal": ordinal}}
    elif method == "wait_for_change":
        time.sleep(0.02)
        with open(logpath, "a") as out:
            out.write("wait_digest:" + str(req["request"]["params"].get("state_digest")) + "\n")
        state = json.loads(os.environ["MJ_TEST_UNVERIFIED_STATE"])
        payload = {"type": "change_observed", "data": {"latest_ordinal": state["latest_ordinal"], "state_digest": "worker-digest-v1", "subagent_queue_changed": False, "guardian_queue_changed": False}}
    else:
        raise AssertionError(method)
    try:
        print(json.dumps({"request_id": req["request_id"], "protocol_version": protocol, "result": "ok", "payload": payload}), flush=True)
    except OSError: # Windows reports EINVAL, not a broken pipe
        pass
with open(logpath, "a") as out:
    out.write("closed\n")
`

func unverifiedLeaseTarget(t *testing.T, state core.RelayOperationalState, reserveOK bool, barrier string, logPath string, controlPath ...string) sessiontypes.RelaySessionTarget {
	t.Helper()
	encoded, err := core.SerdeJSON(state)
	if err != nil {
		t.Fatal(err)
	}
	control := ""
	if len(controlPath) > 0 {
		control = controlPath[0]
	}
	spec := core.NewCommandSpec("python3", []string{
		"-c", unverifiedFakeRelay, strconv.FormatUint(uint64(core.RelayProtocolVersion), 10), "session-1", logPath, control,
	}).WithPurpose("unverified lease fixture")
	spec.Env["MJ_TEST_UNVERIFIED_STATE"] = string(encoded)
	if reserveOK {
		spec.Env["MJ_TEST_RESERVE_OK"] = "1"
	}
	if barrier != "" {
		spec.Env["MJ_TEST_BARRIER"] = barrier
	}
	return sessiontypes.RelaySessionTarget{SessionID: "session-1", Spec: spec}
}

func leaseUnverifiedOnce(t *testing.T, actor *sessionActor, releases *async.Unbounded[ReturnedConnection]) async.Result[*ManagedSessionLease] {
	t.Helper()
	reply, response := async.NewOneshot[async.Result[*ManagedSessionLease]]()
	actor.handleLease(ActorCommandLease{
		Admission: store.RelayAdmission(actor.target.SessionID),
		Returns:   releases,
		Reply:     reply,
		Mode:      LeaseModeIdleReplacementUnverified{Harness: core.HarnessKindGrok, Replacement: core.WorkerReplacementAutomaticUpgrade},
	})
	return smMustRecv(t, response, 30*time.Second, "the actor answered the unverified lease")
}

// The unverified lease takes the worker's ReserveIdle hold on a bare
// connection (hello, Status, reserve — never attach), defers while the
// worker is busy or refuses the hold, and owns the only connection while
// it is out.
func TestLeaseUnverifiedReservesIdleWithoutSyncing(t *testing.T) {
	root := t.TempDir()
	// The stand-in relay logs its methods into a temporary directory and can
	// still be writing when the test returns.
	smRemoveTempDirsAfterRelayProxies(t)
	durable, err := worker.DurableRelayOpen(root, core.LeasedRelaySession, "test")
	if err != nil {
		t.Fatal(err)
	}
	idleState := durable.OperationalState()
	acpReady := true
	idleState.ACPReady = &acpReady
	idleState.Execution = core.RelayExecutionStateIdle
	idleContext := core.NewIdleContext(core.HarnessKindGrok, core.WorkerReplacementAutomaticUpgrade)
	if verdict := idleState.IdleFor(&idleContext); !verdict.IsIdle() {
		t.Fatalf("fixture premise: the empty-journal state must be idle, blockers %v", verdict.Reasons())
	}
	encoded, err := core.SerdeJSON(idleState)
	if err != nil {
		t.Fatalf("fixture premise: state does not marshal: %v", err)
	}
	var decoded core.RelayOperationalState
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("fixture premise: state does not round-trip: %v", err)
	}
	if verdict := decoded.IdleFor(&idleContext); !verdict.IsIdle() {
		t.Fatalf("fixture premise: the round-tripped state must be idle, blockers %v (acp_ready=%v execution=%q)", verdict.Reasons(), decoded.ACPReady, decoded.Execution)
	}
	if _, err := durable.RecordObservation(core.RelayObservationHarnessTurnStarted{StartedAtMs: 1}); err != nil {
		t.Fatal(err)
	}
	busyState := durable.OperationalState()
	busyState.ACPReady = &acpReady
	busyState.Execution = core.RelayExecutionStateIdle
	if verdict := busyState.IdleFor(&idleContext); verdict.IsIdle() {
		t.Fatal("fixture premise: a started turn must not be idle")
	}

	readLog := func(path string) []string {
		encoded, err := os.ReadFile(path)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			t.Fatal(err)
		}
		var modes []string
		for _, line := range strings.Split(strings.TrimSpace(string(encoded)), "\n") {
			if line != "" && !strings.HasPrefix(line, "wait_digest:") {
				modes = append(modes, line)
			}
		}
		return modes
	}
	waitDigests := func(path string) []string {
		encoded, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var digests []string
		for _, line := range strings.Split(string(encoded), "\n") {
			if strings.HasPrefix(line, "wait_digest:") {
				digests = append(digests, strings.TrimPrefix(line, "wait_digest:"))
			}
		}
		return digests
	}
	// The digest the first wait must carry: the hash of the state as the
	// worker served it (session patched by the fake, no daemon stamp).
	seedState := idleState
	seedState.SessionID = "session-1"
	seedState.RelayProtocolVersion = nil
	expectedSeed, err := core.RelayStateDigest(&seedState)
	if err != nil {
		t.Fatal(err)
	}

	// Busy: deferred before ReserveIdle is even asked, so nothing may stop.
	busyLog := filepath.Join(smRelayRoot(t), "methods.log")
	busyActor, _, busyReleases := unverifiedTestActor(t, unverifiedLeaseTarget(t, busyState, true, "ready", busyLog))
	granted := leaseUnverifiedOnce(t, busyActor, busyReleases)
	var notIdle SessionNotIdle
	if granted.Value != nil || !errors.As(granted.Err, &notIdle) {
		t.Fatalf("busy worker lease = %+v, want a deferral", granted)
	}
	if modes := readLog(busyLog); len(modes) == 0 || modes[len(modes)-1] == "reserve_idle" {
		t.Fatalf("busy worker methods = %v, want no reservation attempt", modes)
	}

	// Idle but the reservation is refused: still deferred, still no attach.
	refusedLog := filepath.Join(smRelayRoot(t), "methods.log")
	refusedActor, _, refusedReleases := unverifiedTestActor(t, unverifiedLeaseTarget(t, idleState, false, "ready", refusedLog))
	granted = leaseUnverifiedOnce(t, refusedActor, refusedReleases)
	if granted.Value != nil || !errors.As(granted.Err, &notIdle) {
		t.Fatalf("refused reservation lease = %+v, want a deferral", granted)
	}
	for _, method := range readLog(refusedLog) {
		if method == "attach" {
			t.Fatalf("unverified lease attached: %v", readLog(refusedLog))
		}
	}

	// Idle and reserved: the lease owns the bare connection.
	okLog := filepath.Join(smRelayRoot(t), "methods.log")
	// Ready barrier published but work still in flight behind it: the
	// reservation is dropped (client closed, barrier released) and the
	// attempt defers. An accepted ReserveIdle alone never suffices.
	neverLog := filepath.Join(smRelayRoot(t), "methods.log")
	neverActor, _, neverReleases := unverifiedTestActor(t, unverifiedLeaseTarget(t, idleState, true, "never-idle", neverLog))
	granted = leaseUnverifiedOnce(t, neverActor, neverReleases)
	if granted.Value != nil || !errors.As(granted.Err, &notIdle) {
		t.Fatalf("never-idle barrier lease = %+v, want a deferral", granted)
	}
	neverModes := readLog(neverLog)
	sawReserve, sawWait := false, false
	for _, method := range neverModes {
		if method == "attach" {
			t.Fatalf("unverified lease attached: %v", neverModes)
		}
		sawReserve = sawReserve || method == "reserve_idle"
		sawWait = sawWait || method == "wait_for_change"
	}
	if !sawReserve || !sawWait {
		t.Fatalf("never-idle methods = %v, want reserve_idle then the barrier wait", neverModes)
	}

	actor, _, releases := unverifiedTestActor(t, unverifiedLeaseTarget(t, idleState, true, "ready", okLog))
	granted = leaseUnverifiedOnce(t, actor, releases)
	if granted.Err != nil || granted.Value == nil {
		t.Fatalf("idle unverified lease = %+v, want a grant", granted)
	}
	lease := granted.Value
	if !lease.Unverified {
		t.Fatal("the granted lease must be marked unverified (bare connection, no projection)")
	}
	if lease.BarrierCommandID == "" {
		t.Fatal("the granted lease must name its ReserveIdle barrier for the swap's revalidation")
	}
	if want := (core.RelayCursor{Ordinal: idleState.LatestOrdinal, Digest: idleState.LatestDigest}); lease.BarrierReadyCursor != want {
		t.Fatalf("lease ready cursor = %+v, want the barrier's published cursor %+v", lease.BarrierReadyCursor, want)
	}
	if build := lease.Connection.Client.WorkerBuild(); build == nil || *build != "old-build" {
		t.Fatalf("lease connection build = %+v, want the hello build", build)
	}
	want := []string{"hello", "status", "status", "reserve_idle", "wait_for_change", "status"}
	if modes := readLog(okLog); len(modes) != len(want) {
		t.Fatalf("methods = %v, want %v (no attach)", modes, want)
	} else {
		for i := range want {
			if modes[i] != want[i] {
				t.Fatalf("methods = %v, want %v (no attach)", modes, want)
			}
		}
	}
	// One blocking wait, seeded with the worker-state digest — not a burst
	// of immediate wakes from a recomputed-over-stamped-state digest.
	if digests := waitDigests(okLog); len(digests) != 1 || digests[0] != expectedSeed {
		t.Fatalf("wait digests = %v, want exactly the worker-state seed %q", digests, expectedSeed)
	}
	if !actor.lifecycle.IsLeased() {
		t.Fatal("the actor must stand down while the unverified lease is out")
	}
	// A second lease while the first is out is refused, never raced.
	second := leaseUnverifiedOnce(t, actor, releases)
	if second.Value != nil || second.Err == nil || !strings.Contains(second.Err.Error(), "lifecycle operation") {
		t.Fatalf("second lease while leased = %+v, want the conflicting-lease refusal", second)
	}
	lease.Close()
}

// When the requester abandons a lease whose barrier never becomes ready,
// the actor must notice promptly: the bare connection closes (releasing
// the worker's barrier), no lease is granted to the departed requester,
// and the actor serves the next lease normally.
func TestLeaseUnverifiedAbandonedRequesterReleasesBarrier(t *testing.T) {
	root := t.TempDir()
	durable, err := worker.DurableRelayOpen(root, core.LeasedRelaySession, "test")
	if err != nil {
		t.Fatal(err)
	}
	idleState := durable.OperationalState()
	acpReady := true
	idleState.ACPReady = &acpReady
	idleState.Execution = core.RelayExecutionStateIdle

	scratch := smRelayRoot(t)
	logPath := filepath.Join(scratch, "methods.log")
	controlPath := filepath.Join(scratch, "barrier-mode")
	if err := os.WriteFile(controlPath, []byte("never-ready"), 0o644); err != nil {
		t.Fatal(err)
	}
	target := unverifiedLeaseTarget(t, idleState, true, "", logPath, controlPath)

	commandsTx, commandsRx := async.NewMpsc[ActorCommand](4)
	releases := async.NewUnbounded[ReturnedConnection]()
	_, retirementRx := async.NewWatch(false)
	viewTx := async.NewWatchCell(client.ManagedSessionView{})
	viewRx := viewTx.Reader()
	updates, _ := CoalescedUpdateChannel()
	_, recoveryRx := async.NewWatch(target.WorkerRecovery)
	actor := newSessionActor(context.Background(), target, NewActorCommandQueue(commandsRx, target.SessionID), releases, retirementRx, viewTx, updates, recoveryRx)
	defer actor.stopStorage()
	drainCtx, drainCancel := context.WithCancel(context.Background())
	defer drainCancel()
	go func() {
		for {
			command, ok := commandsRx.Recv(drainCtx)
			if !ok {
				return
			}
			if leaseCommand, isLease := command.(ActorCommandLease); isLease {
				actor.handleLease(leaseCommand)
			}
		}
	}()
	handle := &ManagedSessionHandle{SessionID: target.SessionID, Commands: commandsTx, Releases: releases, View: viewRx}

	waitForLog := func(want string) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for {
			encoded, err := os.ReadFile(logPath)
			if err == nil && strings.Contains(string(encoded), want) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %q in fake relay log %q", want, encoded)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	admission := store.SessionAdmission(target.SessionID)
	defer admission.Release()
	type leaseOutcome struct {
		lease *ManagedSessionLease
		err   error
	}
	outcome := make(chan leaseOutcome, 1)
	go func() {
		lease, err := handle.LeaseIdleConnectionUnverified(ctx, core.HarnessKindGrok, core.WorkerReplacementAutomaticUpgrade, admission.Admission())
		outcome <- leaseOutcome{lease, err}
	}()
	waitForLog("reserve_idle")
	// Let the wait loop turn over once: the second wait must carry the
	// digest the worker returned from the first, not a recomputed one.
	waitDigests := func() []string {
		encoded, err := os.ReadFile(logPath)
		if err != nil {
			return nil
		}
		var digests []string
		for _, line := range strings.Split(string(encoded), "\n") {
			if strings.HasPrefix(line, "wait_digest:") {
				digests = append(digests, strings.TrimPrefix(line, "wait_digest:"))
			}
		}
		return digests
	}
	deadline := time.Now().Add(10 * time.Second)
	for len(waitDigests()) < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for the second barrier wait; digests so far %v", waitDigests())
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case result := <-outcome:
		if result.lease != nil || result.err == nil {
			t.Fatalf("abandoned lease = %+v, want only the cancellation error", result)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the abandoned lease requester did not return after cancellation")
	}
	// The bare connection closed, which releases the worker's barrier.
	waitForLog("closed")
	seedState := idleState
	seedState.SessionID = "session-1"
	seedState.RelayProtocolVersion = nil
	expectedSeed, err := core.RelayStateDigest(&seedState)
	if err != nil {
		t.Fatal(err)
	}
	if digests := waitDigests(); len(digests) < 2 || digests[0] != expectedSeed || digests[1] != "worker-digest-v1" {
		t.Fatalf("wait digests = %v, want [%q worker-digest-v1 ...]", digests, expectedSeed)
	}

	// The actor is unleased and responsive: with the barrier now ready, a
	// fresh lease is granted on a new bare connection.
	if err := os.WriteFile(controlPath, []byte("ready"), 0o644); err != nil {
		t.Fatal(err)
	}
	lease, err := handle.LeaseIdleConnectionUnverified(context.Background(), core.HarnessKindGrok, core.WorkerReplacementAutomaticUpgrade, admission.Admission())
	if err != nil || lease == nil || !lease.Unverified {
		t.Fatalf("lease after abandonment = %+v, %v; want a granted unverified lease", lease, err)
	}
	lease.Close()
}

// When the requester leaves while the worker never answers Status —
// before any reservation exists — the exchange stops there: the bare
// connection closes, ReserveIdle is never sent, and the actor is free
// for a later lease. The fake's unanswered Status ends only at stdin
// EOF, so the test does not depend on cancellation beating a delay.
func TestLeaseUnverifiedRequesterGoneDuringStatusSkipsReserve(t *testing.T) {
	root := t.TempDir()
	durable, err := worker.DurableRelayOpen(root, core.LeasedRelaySession, "test")
	if err != nil {
		t.Fatal(err)
	}
	idleState := durable.OperationalState()
	acpReady := true
	idleState.ACPReady = &acpReady
	idleState.Execution = core.RelayExecutionStateIdle

	scratch := smRelayRoot(t)
	logPath := filepath.Join(scratch, "methods.log")
	controlPath := filepath.Join(scratch, "barrier-mode")
	if err := os.WriteFile(controlPath, []byte("delay-status"), 0o644); err != nil {
		t.Fatal(err)
	}
	target := unverifiedLeaseTarget(t, idleState, true, "", logPath, controlPath)

	commandsTx, commandsRx := async.NewMpsc[ActorCommand](4)
	releases := async.NewUnbounded[ReturnedConnection]()
	_, retirementRx := async.NewWatch(false)
	viewTx := async.NewWatchCell(client.ManagedSessionView{})
	viewRx := viewTx.Reader()
	updates, _ := CoalescedUpdateChannel()
	_, recoveryRx := async.NewWatch(target.WorkerRecovery)
	actor := newSessionActor(context.Background(), target, NewActorCommandQueue(commandsRx, target.SessionID), releases, retirementRx, viewTx, updates, recoveryRx)
	defer actor.stopStorage()
	drainCtx, drainCancel := context.WithCancel(context.Background())
	defer drainCancel()
	go func() {
		for {
			command, ok := commandsRx.Recv(drainCtx)
			if !ok {
				return
			}
			if leaseCommand, isLease := command.(ActorCommandLease); isLease {
				actor.handleLease(leaseCommand)
			}
		}
	}()
	handle := &ManagedSessionHandle{SessionID: target.SessionID, Commands: commandsTx, Releases: releases, View: viewRx}
	waitForLog := func(want string) {
		t.Helper()
		deadline := time.Now().Add(15 * time.Second)
		for {
			encoded, err := os.ReadFile(logPath)
			if err == nil && strings.Contains(string(encoded), want) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %q in fake relay log %q", want, encoded)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	admission := store.SessionAdmission(target.SessionID)
	defer admission.Release()
	type leaseOutcome struct {
		lease *ManagedSessionLease
		err   error
	}
	outcome := make(chan leaseOutcome, 1)
	go func() {
		lease, err := handle.LeaseIdleConnectionUnverified(ctx, core.HarnessKindGrok, core.WorkerReplacementAutomaticUpgrade, admission.Admission())
		outcome <- leaseOutcome{lease, err}
	}()
	// The fake has received its first Status and will never answer it.
	waitForLog("status")
	cancel()
	select {
	case result := <-outcome:
		if result.lease != nil || result.err == nil {
			t.Fatalf("abandoned lease = %+v, want only the cancellation error", result)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the abandoned lease requester did not return after cancellation")
	}
	// The bare connection closed (the fake saw stdin EOF) and no
	// reservation was ever sent on it.
	waitForLog("closed")
	encoded, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "reserve_idle") {
		t.Fatalf("reserve_idle was sent after the requester left: %q", encoded)
	}

	if err := os.WriteFile(controlPath, []byte("ready"), 0o644); err != nil {
		t.Fatal(err)
	}
	lease, err := handle.LeaseIdleConnectionUnverified(context.Background(), core.HarnessKindGrok, core.WorkerReplacementAutomaticUpgrade, admission.Admission())
	if err != nil || lease == nil || !lease.Unverified {
		t.Fatalf("lease after abandonment = %+v, %v; want a granted unverified lease", lease, err)
	}
	lease.Close()
}

func TestSessionActorUnreachableCallback(t *testing.T) {
	if !isolatedProjectionChild(t, "MJ_TEST_UNREACHABLE_CALLBACK_CHILD") {
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer func() { _ = writer.Shutdown() }()
	RegisterLeasedRelaySession()
	for _, tc := range []struct {
		name   string
		err    error
		kind   wiretypes.ViewErrorKind
		notify bool
	}{
		{"transport", errors.New("connection refused"), wiretypes.ViewErrorKindUnreachable, true},
		{"integrity", core.ProjectionIntegrityError("bad projection"), wiretypes.ViewErrorKindProjectionIntegrity, false},
		{"verification", &RelayEventVerificationError{Err: errors.New("bad event")}, wiretypes.ViewErrorKindUnverifiedEvents, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			actor, view, _ := unverifiedTestActor(t, LeasedRelayTarget(t.TempDir()))
			called := make(chan string, 1)
			actor.updates.SessionUnreachable.Set(func(id string) { called <- id })
			actor.failures = unreachableFailureThreshold - 1
			actor.tickFailed(tc.err)
			if got := view.Borrow().Error; got == nil || got.Kind != tc.kind {
				t.Fatalf("view error = %+v, want %v", got, tc.kind)
			}
			select {
			case id := <-called:
				if !tc.notify || id != core.LeasedRelaySession {
					t.Fatalf("unexpected notification %q", id)
				}
			case <-time.After(100 * time.Millisecond):
				if tc.notify {
					t.Fatal("missing notification")
				}
			}
		})
	}
}
