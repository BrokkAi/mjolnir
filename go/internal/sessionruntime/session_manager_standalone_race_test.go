// Port of the projection-race tests of
// mj-session-runtime/src/session_manager/tests.rs: a standalone connection
// whose projection another connection advanced or replaced.

//go:build unix

package sessionruntime

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// bufferedDuplex is two connected endpoints with kernel buffers, as tokio's
// `duplex` pipe has: a writer is not held up until its peer reads.
func bufferedDuplex(t *testing.T) (controller net.Conn, peer net.Conn) {
	t.Helper()
	listener, err := net.Listen("unix", filepath.Join(core.ShortTempDir(t), "relay.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			accepted <- nil
			return
		}
		accepted <- conn
	}()
	controller, err = net.Dial("unix", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	peer = <-accepted
	if peer == nil {
		t.Fatal("accept the peer end")
	}
	t.Cleanup(func() {
		controller.Close()
		peer.Close()
	})
	return controller, peer
}

// lockedRelay is a durable relay a test shares between the peer that serves a
// client and the test body.
type lockedRelay struct {
	mu    sync.Mutex
	relay *worker.DurableRelay
}

func (r *lockedRelay) record(t *testing.T, message string) uint64 {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	ordinal, err := r.relay.RecordObservation(core.RelayObservationWarning{Message: message})
	if err != nil {
		t.Fatal(err)
	}
	return ordinal
}

// delayedAck holds back the first acknowledgement response: waiting is sent
// when it arrives and the response goes out once release is closed.
type delayedAck struct {
	waiting chan struct{}
	release chan struct{}
}

// relayAckRacePeer connects a client to relay through a hand-played peer,
// which answers every request from the relay and records the cursors the
// client attached from. The returned channel delivers them when the client
// hangs up.
func relayAckRacePeer(t *testing.T, relay *lockedRelay, delay *delayedAck) (*RelayClient, <-chan []core.RelayCursor) {
	return relayRecordingPeer(t, relay, delay, nil)
}

// relayCallLog is the methods a recording peer saw, in order.
type relayCallLog struct {
	mu      sync.Mutex
	methods []string
}

func (l *relayCallLog) add(method string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.methods = append(l.methods, method)
}

func (l *relayCallLog) contains(method string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Contains(l.methods, method)
}

func (l *relayCallLog) clear() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.methods = nil
}

func (l *relayCallLog) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.methods)
}

// relayRecordingPeer is relayAckRacePeer that also logs each request's method
// in calls, when there is one.
func relayRecordingPeer(t *testing.T, relay *lockedRelay, delay *delayedAck, calls *relayCallLog) (*RelayClient, <-chan []core.RelayCursor) {
	t.Helper()
	controller, peerConn := bufferedDuplex(t)
	attachments := make(chan []core.RelayCursor, 1)
	go func() {
		var cursors []core.RelayCursor
		defer func() { attachments <- cursors }()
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
			if calls != nil {
				calls.add(core.RelayRequestMethodName(request.Request))
				if _, history := request.Request.(core.RelayRequestHistoryRequests); history {
					buffered, _ := reader.Peek(reader.Buffered())
					if !bytes.Contains(buffered, []byte(`"attach"`)) {
						t.Errorf("history and attach must arrive before either response")
					}
				}
			}
			relay.mu.Lock()
			if attach, ok := request.Request.(core.RelayRequestAttach); ok {
				cursors = append(cursors, core.RelayCursor{Ordinal: attach.AfterOrdinal, Digest: attach.AfterDigest})
			}
			var response core.RelayResponseEnvelope
			if _, away := request.Request.(core.RelayRequestSetOperatorAway); away {
				response = core.RelayResponseEnvelope{
					RequestID:       request.RequestID,
					ProtocolVersion: request.ProtocolVersion,
					Body:            core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadStatus{State: relay.relay.OperationalState()}},
				}
			} else {
				response = relay.relay.Handle(request)
			}
			relay.mu.Unlock()
			if ok, isOk := response.Body.(core.RelayResponseBodyOk); isOk && delay != nil {
				if acknowledged, isAck := ok.Payload.(core.RelayResponsePayloadAcknowledged); isAck {
					close(delay.waiting)
					<-delay.release
					// Model a worker returning its newer global watermark for
					// the already validated cursor. Current workers can prune
					// it first.
					relay.mu.Lock()
					if relay.relay.AcknowledgedThrough() <= acknowledged.ThroughOrdinal {
						relay.mu.Unlock()
						t.Errorf("the global watermark did not advance past %d", acknowledged.ThroughOrdinal)
						return
					}
					acknowledged.ThroughOrdinal = relay.relay.AcknowledgedThrough()
					acknowledged.ThroughDigest = relay.relay.AcknowledgedDigest()
					relay.mu.Unlock()
					response.Body = core.RelayResponseBodyOk{Payload: acknowledged}
					delay = nil
				}
			}
			if err := core.WriteRelayFrame(peerConn, response); err != nil {
				return
			}
		}
	}()
	return duplexRelayClient(controller, core.LeasedRelaySession), attachments
}

// isolatedProjectionChild reruns the calling test alone in a child of this
// binary with its own data directory, as Rust's run_in_isolated_child does,
// and reports whether the caller is that child.
func isolatedProjectionChild(t *testing.T, marker string) bool {
	t.Helper()
	if _, ok := os.LookupEnv(marker); ok {
		return true
	}
	targets.NewIsolatedTest(targets.TestName("session_manager::tests", t.Name())).
		Env(marker, "1").
		IsolatedStore(t.TempDir()).
		Run()
	return false
}

func TestConnectionRejectsGenerationAdvancedDuringStatus(t *testing.T) {
	if !isolatedProjectionChild(t, "MJ_TEST_CONNECT_GENERATION_RACE_CHILD") {
		return
	}
	ctx := context.Background()
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	empty := core.MaterializedSessionEmpty(core.LeasedRelaySession)
	if err := store.SaveMaterializedSession(&empty); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	relay, err := worker.DurableRelayOpen(root, core.LeasedRelaySession, "test")
	if err != nil {
		t.Fatal(err)
	}
	target := LeasedRelayTarget(root)
	controller, peerConn := bufferedDuplex(t)
	relayClient := duplexRelayClient(controller, core.LeasedRelaySession)
	waiting := make(chan struct{})
	proceed := make(chan struct{})
	peerDone := make(chan struct{})
	go func() {
		defer close(peerDone)
		reader := bufio.NewReader(peerConn)
		line, err := reader.ReadBytes('\n')
		if err != nil {
			t.Errorf("read the status request: %v", err)
			return
		}
		var request core.RelayRequestEnvelope
		if err := json.Unmarshal(line, &request); err != nil {
			t.Errorf("decode the status request: %v", err)
			return
		}
		response := relay.Handle(request)
		close(waiting)
		<-proceed
		if err := core.WriteRelayFrame(peerConn, response); err != nil {
			t.Errorf("write the status response: %v", err)
			return
		}
		if extra, err := reader.ReadBytes('\n'); err == nil {
			t.Errorf("superseded connection requested an event page: %s", extra)
		}
	}()
	type connected struct {
		session *StandaloneSession
		err     error
	}
	connecting := make(chan connected, 1)
	go func() {
		session, err := connectStandaloneInner(ctx, &target, relayClient, nil)
		connecting <- connected{session, err}
	}()
	<-waiting
	projection, err := store.LoadMaterializedSession(core.LeasedRelaySession)
	if err != nil || projection == nil {
		t.Fatalf("load the projection: %v, %v", projection, err)
	}
	if err := store.SaveMaterializedSession(projection); err != nil {
		t.Fatal(err)
	}
	close(proceed)
	result := <-connecting
	if result.err == nil {
		result.session.Close()
		t.Fatal("connection was accepted")
	}
	var superseded *store.ProjectionSupersededError
	if !errors.As(result.err, &superseded) {
		t.Fatalf("connection failed with %v, not a superseded projection", result.err)
	}
	relayClient.Close()
	<-peerDone
}

func TestRestoredProjectionFencesOldStandaloneConnection(t *testing.T) {
	if !isolatedProjectionChild(t, "MJ_TEST_SUPERSEDED_PROJECTION_CHILD") {
		return
	}
	ctx := context.Background()
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	root := t.TempDir()
	opened, err := worker.DurableRelayOpen(root, core.LeasedRelaySession, "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	relay := &lockedRelay{relay: opened}
	initial := core.MaterializedSessionEmpty(core.LeasedRelaySession)
	if err := store.SaveMaterializedSession(&initial); err != nil {
		t.Fatal(err)
	}
	target := LeasedRelayTarget(root)
	relayClient, peer := relayAckRacePeer(t, relay, nil)
	connection, err := connectStandaloneInner(ctx, &target, relayClient, nil)
	if err != nil {
		t.Fatal(err)
	}
	before, err := store.LoadMaterializedSession(core.LeasedRelaySession)
	if err != nil || before == nil {
		t.Fatalf("load the projection: %v, %v", before, err)
	}
	if err := store.SaveMaterializedSession(before); err != nil {
		t.Fatal(err)
	}
	// An idle relay returns an empty catch-up page at the same frontier; the
	// superseded connection must still be rejected before publishing or
	// ACKing.
	var superseded *store.ProjectionSupersededError
	if _, err := connection.SyncInPlace(ctx); !errors.As(err, &superseded) {
		t.Fatalf("empty catch-up: %v, not a superseded projection", err)
	}
	relay.record(t, "stale page")
	if _, err := connection.SyncInPlace(ctx); !errors.As(err, &superseded) {
		t.Fatalf("catch-up with a page: %v, not a superseded projection", err)
	}
	after, err := store.LoadMaterializedSession(core.LeasedRelaySession)
	if err != nil || after == nil {
		t.Fatalf("load the projection: %v, %v", after, err)
	}
	if !core.ValueEqual(*after, *before) {
		t.Fatal("the superseded connection changed the durable projection")
	}
	connection.Close()
	<-peer
}

func relayAckRace(t *testing.T, commitWinner bool) {
	ctx := context.Background()
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	root := t.TempDir()
	opened, err := worker.DurableRelayOpen(root, core.LeasedRelaySession, "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	relay := &lockedRelay{relay: opened}
	target := LeasedRelayTarget(root)
	delay := &delayedAck{waiting: make(chan struct{}), release: make(chan struct{})}
	relayClient, observerPeer := relayAckRacePeer(t, relay, delay)
	observer, err := connectStandaloneInner(ctx, &target, relayClient, nil)
	if err != nil {
		t.Fatal(err)
	}
	firstOrdinal := relay.record(t, "observer's frontier")

	type raced struct {
		cursor      core.RelayCursor
		expected    *core.MaterializedSession
		operational core.RelayOperationalState
	}
	race := make(chan raced, 1)
	go func() {
		<-delay.waiting
		winnerOrdinal := relay.record(t, "winner's later event")
		winnerClient, peer := relayAckRacePeer(t, relay, nil)
		var result raced
		if commitWinner {
			winner, err := connectStandaloneInner(ctx, &target, winnerClient, nil)
			if err != nil {
				t.Errorf("the winner could not connect: %v", err)
				close(delay.release)
				race <- result
				return
			}
			operational := winner.Operational.Get()
			result.cursor = core.RelayCursor{Ordinal: operational.AcknowledgedThrough, Digest: operational.AcknowledgedDigest}
			materialized := cloneMaterializedSession(&winner.Materialized)
			result.expected = &materialized
			// The winner's connection ends here, as dropping it does.
			winner.Close()
		} else {
			state, err := winnerClient.Status(ctx)
			if err != nil {
				t.Errorf("the winner's status: %v", err)
				close(delay.release)
				race <- result
				return
			}
			result.cursor, err = winnerClient.Acknowledge(ctx, state.LatestOrdinal, state.LatestDigest)
			if err != nil {
				t.Errorf("the winner's acknowledgement: %v", err)
			}
			winnerClient.Close()
		}
		if result.cursor.Ordinal != winnerOrdinal {
			t.Errorf("the winner acknowledged %d, want %d", result.cursor.Ordinal, winnerOrdinal)
		}
		close(delay.release)
		<-peer
		race <- result
	}()
	type synced struct {
		changed bool
		err     error
	}
	syncing := make(chan synced, 1)
	go func() {
		changed, err := observer.SyncInPlace(ctx)
		syncing <- synced{changed, err}
	}()
	var syncResult synced
	var raceResult raced
	timeout := time.After(10 * time.Second)
	for received := 0; received < 2; received++ {
		select {
		case syncResult = <-syncing:
		case raceResult = <-race:
		case <-timeout:
			t.Fatal("both attachments complete the ACK race")
		}
	}

	durable, err := store.LoadMaterializedSession(core.LeasedRelaySession)
	if err != nil || durable == nil {
		t.Fatalf("load the projection: %v, %v", durable, err)
	}
	if !core.ValueEqual(observer.Materialized, *durable) {
		t.Fatal("the observer's projection differs from the durable one")
	}
	if raceResult.expected != nil {
		if syncResult.err != nil || !syncResult.changed {
			t.Fatalf("sync = %v, %v; want a change", syncResult.changed, syncResult.err)
		}
		if !core.ValueEqual(observer.Materialized, *raceResult.expected) {
			t.Fatal("the observer did not reach the winner's projection")
		}
		operational := observer.Operational.Get()
		if operational.LatestOrdinal != raceResult.cursor.Ordinal ||
			operational.AcknowledgedThrough != raceResult.cursor.Ordinal ||
			operational.AcknowledgedDigest != raceResult.cursor.Digest {
			t.Fatalf("operational state %d/%d/%s, want the winner's cursor %v", operational.LatestOrdinal, operational.AcknowledgedThrough, operational.AcknowledgedDigest, raceResult.cursor)
		}
		var transcript []string
		for _, item := range durable.Transcript {
			system, ok := item.Body.(core.TranscriptBodySystem)
			if !ok {
				t.Fatalf("unexpected transcript item: %#v", item.Body)
			}
			transcript = append(transcript, system.Text)
		}
		want := []string{"warning: observer's frontier", "warning: winner's later event"}
		if strings.Join(transcript, "\n") != strings.Join(want, "\n") {
			t.Fatalf("transcript %q, want %q", transcript, want)
		}
	} else {
		if syncResult.err == nil {
			t.Fatal("an ACK ahead of the durable projection must fail")
		}
		if !ProjectionIntegrityFailure(syncResult.err) {
			t.Fatalf("%v is not a projection integrity failure", syncResult.err)
		}
		if !strings.Contains(syncResult.err.Error(), "does not support advancement") {
			t.Fatalf("%v", syncResult.err)
		}
		if observer.Materialized.AppliedEventOrdinal != firstOrdinal {
			t.Fatalf("observer ordinal %d, want %d", observer.Materialized.AppliedEventOrdinal, firstOrdinal)
		}
		if observer.Operational.Get().LatestOrdinal != 0 {
			t.Fatalf("observer latest ordinal %d, want 0", observer.Operational.Get().LatestOrdinal)
		}
	}

	observer.Close()
	attachments := <-observerPeer
	wantAttachments := 2
	if commitWinner {
		wantAttachments = 3
	}
	if len(attachments) != wantAttachments {
		t.Fatalf("the observer attached %d times, want %d: %v", len(attachments), wantAttachments, attachments)
	}
	if commitWinner && attachments[len(attachments)-1] != raceResult.cursor {
		t.Fatalf("last attachment %v, want %v", attachments[len(attachments)-1], raceResult.cursor)
	}
}

// Hard-won: #1407: another attachment's newer durable ACK failed a parked child's wake.
func TestAheadRelayAckReloadsTheWinningDurableProjection(t *testing.T) {
	if !isolatedProjectionChild(t, "MJ_TEST_DURABLE_RELAY_ACK_RACE") {
		return
	}
	relayAckRace(t, true)
}

// Hard-won: #1407: a newer ACK needs a durable projection behind it.
func TestAheadRelayAckFailsWithoutTheWinningDurableProjection(t *testing.T) {
	if !isolatedProjectionChild(t, "MJ_TEST_UNSUPPORTED_RELAY_ACK_RACE") {
		return
	}
	relayAckRace(t, false)
}
