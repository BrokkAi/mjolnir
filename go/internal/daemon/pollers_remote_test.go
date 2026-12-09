// Port of the inline test modules `expired_tail_cursor_tests` and `tests` of
// mj-daemon/src/pollers/remote.rs and of a_remote_handle_exists_exactly_while_the_daemon_publishes_its_view
// of mj-daemon/src/pollers/tests.rs.

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/daemonfeed"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// remoteTestModule is `module_path!()` of the Rust test module.
const remoteTestModule = "mj_daemon::pollers::remote::expired_tail_cursor_tests"

// startTestDashboardAPIOn is `crate::daemon::tests::start_test_dashboard_http_api_on`:
// the daemon's dashboard HTTP API over listener, answering for state
// (startTestDashboardHTTPAPIOn, in daemon_tests_fixtures_test.go).
func startTestDashboardAPIOn(t *testing.T, state *RuntimeState, listener net.Listener) (shutdown context.CancelFunc, stopped <-chan error) {
	t.Helper()
	api := startTestDashboardHTTPAPIOn(t, state, listener)
	return api.Shutdown, api.stopped
}

// answerIdentity is `answer_identity`: the reply a fake daemon gives the
// identity request every connection starts with.
func answerIdentity(t *testing.T, identity client.DaemonIdentity, request client.RequestEnvelope) client.ResponseEnvelope {
	t.Helper()
	if _, ok := request.Action.(client.DaemonActionIdentity); !ok {
		t.Fatalf("expected an identity request, got %T", request.Action)
	}
	return client.ResponseEnvelope{
		ProtocolVersion: request.ProtocolVersion,
		RequestID:       request.RequestID,
		Result:          client.DaemonOk[client.DaemonReply](client.DaemonReplyIdentity{Identity: identity}),
	}
}

// tailAPI is `tail_api`: the dashboard API for state, published as the
// instance's API endpoint, and the identity the fake daemon protocol endpoint
// answers with.
func tailAPI(t *testing.T, metadata client.DaemonMetadata, state *RuntimeState) (client.DaemonIdentity, context.CancelFunc, <-chan error) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := netip.MustParseAddrPort(listener.Addr().String())
	shutdown, stopped := startTestDashboardAPIOn(t, state, listener)
	if err := client.WriteAPIEndpoint(&client.APIEndpointMetadata{
		Address:         address,
		Token:           "direct-test-token",
		Pid:             metadata.Pid,
		InstanceID:      metadata.InstanceID,
		ProtocolVersion: metadata.ProtocolVersion,
	}); err != nil {
		t.Fatal(err)
	}
	return client.DaemonIdentity{
		InstanceID:   metadata.InstanceID,
		BuildVersion: metadata.BuildVersion,
		Placement:    metadata.Placement,
	}, shutdown, stopped
}

func writeDaemonMetadata(t *testing.T, metadata client.DaemonMetadata) {
	t.Helper()
	path := client.MetadataPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(metadata)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, encoded, 0o644); err != nil {
		t.Fatal(err)
	}
}

// Hard-won: 6b12ea8ea: acknowledged alert batches were copied into every later publication.
func TestBootstrapPollKeepsTailsAvailableAndCancelsTheOldFamilyScope(t *testing.T) {
	const child = "MJ_TEST_RUNTIME_BOOTSTRAP_SCOPE"
	if _, isChild := os.LookupEnv(child); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(remoteTestModule, t.Name())).
			Env(child, "1").
			Env("MJ_INSTANCE", "bootstrap-family-scope").
			IsolatedStore(t.TempDir()))
		return
	}
	skipWhenUnported(t, func() { bootstrapPollKeepsTails(t) })
}

func bootstrapPollKeepsTails(t *testing.T) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	metadata := client.DaemonMetadata{
		ProtocolVersion: client.ProtocolVersion,
		Pid:             uint32(os.Getpid()),
		Address:         netip.MustParseAddrPort(listener.Addr().String()),
		Token:           "bootstrap-scope",
		StartedAt:       "2026-11-04T00:00:00Z",
		BuildVersion:    "test",
		InstanceID:      "bootstrap-scope",
		Placement:       client.DaemonPlacement{Kind: client.DaemonPlacementKindHost},
	}
	writeDaemonMetadata(t, metadata)
	store.InstallIsolatedTestWriter()
	state := testRuntimeState(t)
	initial := client.RuntimeProjection{}
	initial.Metadata.NotificationCards = &core.SnapshotMap[string, client.NotificationCard]{}
	if _, err := store.ReconcileNotifications(&initial); err != nil {
		t.Fatal(err)
	}
	bootstrapFrame, err := state.runtimeChangesForSubagentParents(t.Context(), nil, false, map[string]struct{}{})
	if err != nil {
		t.Fatal(err)
	}
	if bootstrapFrame.Kind != client.RuntimeFrameSnapshot || bootstrapFrame.Projection == nil {
		t.Fatal("expected runtime bootstrap")
	}
	identity, shutdown, httpServer := tailAPI(t, metadata, state)
	held := client.RuntimeBootstrap{
		Cursor:     bootstrapFrame.Cursor,
		Projection: *bootstrapFrame.Projection,
	}.IntoReplica()
	// No card is open, so there is nothing to stream before the long poll.
	held.DecisionCardsSynced = true
	replica := controller.NewMutex(held)
	scopes := core.NewWatch(map[string]struct{}{})
	accepted := make(chan struct{}, 1)
	scopeRequested := make(chan struct{}, 1)
	releaseScope := make(chan struct{}, 1)
	served := make(chan struct{})
	go func() {
		defer close(served)
		// Long poll, transcript tail, changed scope, then its next poll.
		for index := range 4 {
			stream, err := listener.Accept()
			if err != nil {
				t.Error(err)
				return
			}
			request, err := client.ReadFrame[client.RequestEnvelope](stream)
			if err != nil {
				t.Error(err)
				stream.Close()
				return
			}
			if index == 2 {
				scopeRequested <- struct{}{}
				<-releaseScope
			}
			if err := client.WriteFrame(stream, answerIdentity(t, identity, request)); err != nil {
				t.Error(err)
			}
			stream.Close()
			select {
			case accepted <- struct{}{}:
			default:
			}
		}
	}()
	revision := replica.Lock().Projection.Revision
	replica.Unlock()
	type polled struct {
		projection client.RuntimeProjection
		err        error
	}
	poll := make(chan polled, 1)
	go func() {
		projection, err := pollDaemonRuntime(t.Context(), replica, revision, scopes)
		poll <- polled{projection: projection, err: err}
	}()
	select {
	case <-accepted:
	case <-time.After(2 * time.Second):
		t.Fatal("the first poll never reached the daemon")
	}
	tailCtx, cancelTail := context.WithTimeout(t.Context(), 2*time.Second)
	tail, err := loadSessionTail(tailCtx, replica, "session")
	cancelTail()
	if err != nil || tail != nil {
		t.Fatalf("pending poll must not hold the replica lock: %v %v", tail, err)
	}
	scopes.SendReplace(map[string]struct{}{"parent": {}})
	select {
	case <-scopeRequested:
	case <-time.After(2 * time.Second):
		t.Fatal("the changed scope was not requested")
	}
	publication := client.RuntimeProjection{}
	cards := core.SnapshotMap[string, client.NotificationCard]{}
	holder := "child"
	cards.Insert("parent", client.NotificationCard{
		SinceMs: 1,
		Badge:   core.NotificationKindNeedsInput,
		Holder:  &holder,
		Form: &client.CardForm{
			Source:     client.CardFormSourceElicitation,
			RaisedAtMs: 1,
			RequestID:  "test",
			Message:    "Caught up",
		},
	})
	publication.Metadata.NotificationCards = &cards
	if _, err := store.ReconcileNotifications(&publication); err != nil {
		t.Fatal(err)
	}
	releaseScope <- struct{}{}
	var result polled
	select {
	case result = <-poll:
	case <-time.After(2 * time.Second):
		t.Fatal("the poll did not finish after its scope changed")
	}
	if result.err != nil {
		t.Fatal(result.err)
	}
	if got := result.projection.SubagentParents; len(got) != 1 || !containsKey(got, "parent") {
		t.Fatalf("subagent parents = %v", got)
	}
	if got := len(result.projection.Metadata.AlertEvents); got != 1 {
		t.Fatalf("alert events = %d", got)
	}
	if got := len(replica.Lock().Projection.Metadata.AlertEvents); got != 0 {
		t.Fatalf("the delivered batch is moved out before cloning subsequent projections: %d", got)
	}
	replica.Unlock()
	nextCtx, cancelNext := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancelNext()
	next, err := pollDaemonRuntime(nextCtx, replica, 0, scopes)
	if err != nil {
		t.Fatal(err)
	}
	if len(next.Metadata.AlertEvents) != 0 {
		t.Fatalf("alert events = %v", next.Metadata.AlertEvents)
	}
	<-served
	shutdown()
	if err := <-httpServer; err != nil {
		t.Fatal(err)
	}
}

// A replica that took a snapshot, or whose cursor the daemon dropped, reads
// the open Decision Cards at its cursor before the poll publishes anything,
// so the surface never sees them vanish and return.
func TestPollingReadsTheOpenDecisionCardsAtTheReplicasCursorBeforePublishing(t *testing.T) {
	const child = "MJ_TEST_POLL_DECISION_CARDS"
	if _, isChild := os.LookupEnv(child); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(remoteTestModule, t.Name())).
			Env(child, "1").
			Env("MJ_INSTANCE", "poll-decision-cards").
			Env("MJ_JEV_DISABLED", "1").
			IsolatedStore(t.TempDir()))
		return
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	metadata := client.DaemonMetadata{
		ProtocolVersion: client.ProtocolVersion,
		Pid:             uint32(os.Getpid()),
		Address:         netip.MustParseAddrPort(listener.Addr().String()),
		Token:           "poll-cards",
		StartedAt:       "2026-12-09T00:00:00Z",
		BuildVersion:    "test",
		InstanceID:      "poll-cards",
		Placement:       client.DaemonPlacement{Kind: client.DaemonPlacementKindHost},
	}
	writeDaemonMetadata(t, metadata)
	installIsolatedWriter(t)
	workspace, err := store.CreateWorkspace("poll-cards")
	if err != nil {
		t.Fatal(err)
	}
	lead := runtimeTestSession("poll-cards", workspace.ID, core.SessionStateRunning)
	if err := store.SaveSession(&lead); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	proposal := core.DecisionProposalInput{Headline: "Choose", Options: []core.DecisionOption{{ID: "a", Label: "A"}}}
	for _, id := range []string{"first", "second"} {
		if _, err := state.ProposeDecision(t.Context(), store.ProposeDecisionInput{SessionID: lead.ID, RequestID: id, Proposal: proposal}); err != nil {
			t.Fatal(err)
		}
	}
	identity, shutdown, httpServer := tailAPI(t, metadata, state)
	go func() {
		for {
			stream, err := listener.Accept()
			if err != nil {
				return
			}
			if request, err := client.ReadFrame[client.RequestEnvelope](stream); err == nil {
				_ = client.WriteFrame(stream, answerIdentity(t, identity, request))
			}
			stream.Close()
		}
	}()
	defer listener.Close()

	frame, err := state.runtimeChangesForSubagentParents(t.Context(), nil, false, map[string]struct{}{})
	if err != nil {
		t.Fatal(err)
	}
	replica := controller.NewMutex(client.RuntimeBootstrap{Cursor: frame.Cursor, Projection: *frame.Projection}.IntoReplica())
	scopes := core.NewWatch(map[string]struct{}{})
	check := func(what string) {
		t.Helper()
		published, err := pollDaemonRuntime(t.Context(), replica, 0, scopes)
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if got := published.DecisionCards.Len(); got != 2 {
			t.Fatalf("%s: published %d open cards, want 2", what, got)
		}
		if held := replica.Lock(); !held.DecisionCardsSynced || held.Projection.DecisionCards.Len() != 2 {
			t.Fatalf("%s: the replica is not synced to its cards", what)
		}
		replica.Unlock()
	}
	check("bootstrap")

	// The daemon dropped this cursor: the snapshot that replaces it is
	// followed by its cards before the poll returns.
	held := replica.Lock()
	held.Cursor = &client.RuntimeCursor{Incarnation: "previous-daemon", Sequence: 42}
	held.DecisionCardsSynced = false
	held.Projection.DecisionCards = core.SnapshotMap[string, core.DecisionCard]{}
	replica.Unlock()
	check("reset")

	shutdown()
	if err := <-httpServer; err != nil {
		t.Fatal(err)
	}
}

// Reviewer-found race: a snapshot advanced the alert frontier before its
// cards were read, and a tail that found its cursor expired then dropped the
// cursor, so the replacement snapshot was requested from the advanced
// frontier and the alerts the first one carried were never published.
func TestAnExpiredTailCursorDuringCardCatchUpDoesNotDropPendingAlerts(t *testing.T) {
	const child = "MJ_TEST_CATCH_UP_KEEPS_ALERTS"
	if _, isChild := os.LookupEnv(child); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(remoteTestModule, t.Name())).
			Env(child, "1").
			Env("MJ_INSTANCE", "catch-up-keeps-alerts").
			IsolatedStore(t.TempDir()))
		return
	}
	alert := func(sequence uint64) client.AlertEvent {
		return client.AlertEvent{Sequence: sequence, Identity: fmt.Sprintf("alert-%d", sequence), Destination: "d", SessionTitle: "s", Text: "t", Kind: core.NotificationKindNeedsInput}
	}
	snapshotFrame := func(sequence uint64) client.RuntimeFrame {
		projection := client.RuntimeProjection{}
		projection.Metadata.AlertHighSequence = 10
		projection.Metadata.AlertEvents = []client.AlertEvent{alert(9), alert(10)}
		return client.RuntimeFrame{
			Kind:       client.RuntimeFrameSnapshot,
			Cursor:     client.RuntimeCursor{Incarnation: "daemon", Sequence: sequence, AlertSequence: 10},
			Projection: &projection,
		}
	}
	var mu sync.Mutex
	var requested []uint64
	streams := 0
	streaming := make(chan struct{})
	release := make(chan struct{})
	api := http.NewServeMux()
	api.HandleFunc("/api/v1/runtime/changes", func(w http.ResponseWriter, r *http.Request) {
		var request client.RuntimeChangesRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.Cursor == nil {
			t.Errorf("runtime changes request: %v", err)
			return
		}
		mu.Lock()
		requested = append(requested, request.Cursor.AlertSequence)
		sequence := uint64(len(requested))
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(snapshotFrame(sequence))
	})
	api.HandleFunc("/api/v1/decision-cards/stream", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		streams++
		first := streams == 1
		mu.Unlock()
		if first {
			close(streaming)
			<-release
		}
		_, _ = w.Write([]byte(`{"done":true}` + "\n"))
	})
	api.HandleFunc("/api/v1/sessions/session/tail", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(client.SessionTailReply{Kind: client.SessionTailReplyResetRequired})
	})
	httpServer := httptest.NewServer(api)
	defer httpServer.Close()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	metadata := client.DaemonMetadata{
		ProtocolVersion: client.ProtocolVersion,
		Pid:             uint32(os.Getpid()),
		Address:         netip.MustParseAddrPort(listener.Addr().String()),
		Token:           "catch-up-alerts",
		StartedAt:       "2026-12-09T00:00:00Z",
		BuildVersion:    "test",
		InstanceID:      "catch-up-alerts",
		Placement:       client.DaemonPlacement{Kind: client.DaemonPlacementKindHost},
	}
	writeDaemonMetadata(t, metadata)
	if err := client.WriteAPIEndpoint(&client.APIEndpointMetadata{
		Address:         netip.MustParseAddrPort(httpServer.Listener.Addr().String()),
		Token:           "catch-up-alerts",
		Pid:             metadata.Pid,
		InstanceID:      metadata.InstanceID,
		ProtocolVersion: metadata.ProtocolVersion,
	}); err != nil {
		t.Fatal(err)
	}
	identity := client.DaemonIdentity{InstanceID: metadata.InstanceID, BuildVersion: metadata.BuildVersion, Placement: metadata.Placement}
	go func() {
		for {
			stream, err := listener.Accept()
			if err != nil {
				return
			}
			if request, err := client.ReadFrame[client.RequestEnvelope](stream); err == nil {
				_ = client.WriteFrame(stream, answerIdentity(t, identity, request))
			}
			stream.Close()
		}
	}()

	// The consumer has been handed alerts through 8 and holds no cursor.
	held := client.RuntimeReplica{}
	held.Projection.Metadata.AlertHighSequence = 8
	replica := controller.NewMutex(held)
	scopes := core.NewWatch(map[string]struct{}{})
	type polled struct {
		projection client.RuntimeProjection
		err        error
	}
	poll := make(chan polled, 1)
	go func() {
		projection, err := pollDaemonRuntime(t.Context(), replica, 0, scopes)
		poll <- polled{projection, err}
	}()
	select {
	case <-streaming:
	case <-time.After(5 * time.Second):
		t.Fatal("the first snapshot's cards were never requested")
	}
	// While its cards are read, a tail finds the cursor expired.
	if _, err := loadSessionTail(t.Context(), replica, "session"); err == nil {
		t.Fatal("an expired cursor must fail the tail")
	}
	close(release)
	var result polled
	select {
	case result = <-poll:
	case <-time.After(5 * time.Second):
		t.Fatal("the poll did not finish")
	}
	if result.err != nil {
		t.Fatal(result.err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !reflect.DeepEqual(requested, []uint64{8, 8}) {
		t.Fatalf("snapshots were requested from alert frontiers %v, want 8 both times", requested)
	}
	var published []uint64
	for _, event := range result.projection.Metadata.AlertEvents {
		published = append(published, event.Sequence)
	}
	if !reflect.DeepEqual(published, []uint64{9, 10}) {
		t.Fatalf("published alerts %v, want [9 10]", published)
	}
}

func containsKey(set map[string]struct{}, key string) bool {
	_, found := set[key]
	return found
}

func TestExpiredSessionTailCursorClearsTheReplicaCursorBeforeRetry(t *testing.T) {
	const child = "MJ_TEST_EXPIRED_SESSION_TAIL_CURSOR"
	if _, isChild := os.LookupEnv(child); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(remoteTestModule, t.Name())).
			Env(child, "1").
			Env("MJ_INSTANCE", "expired-tail-cursor").
			IsolatedStore(t.TempDir()))
		return
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	metadata := client.DaemonMetadata{
		ProtocolVersion: client.ProtocolVersion,
		Pid:             uint32(os.Getpid()),
		Address:         netip.MustParseAddrPort(listener.Addr().String()),
		Token:           "tail-cursor-test-token",
		StartedAt:       "2026-10-05T00:00:00Z",
		BuildVersion:    "test",
		InstanceID:      "expired-tail-cursor",
		Placement:       client.DaemonPlacement{Kind: client.DaemonPlacementKindHost},
	}
	writeDaemonMetadata(t, metadata)
	store.InstallIsolatedTestWriter()
	identity, shutdown, httpServer := tailAPI(t, metadata, testRuntimeState(t))
	served := make(chan struct{})
	go func() {
		defer close(served)
		stream, err := listener.Accept()
		if err != nil {
			t.Error(err)
			return
		}
		defer stream.Close()
		request, err := client.ReadFrame[client.RequestEnvelope](stream)
		if err != nil {
			t.Error(err)
			return
		}
		if err := client.WriteFrame(stream, answerIdentity(t, identity, request)); err != nil {
			t.Error(err)
		}
	}()

	cursor := client.RuntimeCursor{Incarnation: "previous-daemon", Sequence: 42}
	replica := controller.NewMutex(client.RuntimeReplica{Cursor: &cursor})
	_, err = loadSessionTail(t.Context(), replica, "session-7")
	if err == nil {
		t.Fatal("an expired cursor requires a fresh runtime snapshot")
	}
	if got, want := err.Error(), "the daemon no longer holds this runtime cursor"; got != want {
		t.Fatalf("error = %q, want %q", got, want)
	}
	if replica.Lock().Cursor != nil {
		t.Fatal("the replica kept its expired cursor")
	}
	replica.Unlock()
	<-served
	shutdown()
	if err := <-httpServer; err != nil {
		t.Fatal(err)
	}
}

// Hard-won: eb348fefb: empty unchanged alert updates woke the dashboard on every stream revision.
func TestARepublishedSnapshotWakesTheSurfaceOnlyForWhatChanged(t *testing.T) {
	skipWhenUnported(t, func() {
		stateWatch := core.NewWatch(daemonfeed.RuntimeStateUpdate{})
		noticesWatch := core.NewWatch([]client.RuntimeNotice{})
		state := daemonfeed.NewFeed[daemonfeed.RuntimeStateUpdate](daemonfeed.NewWatchSource(stateWatch))
		notices := daemonfeed.NewFeed[[]client.RuntimeNotice](daemonfeed.NewWatchSource(noticesWatch))
		first := daemonfeed.RuntimeStateUpdate{
			Revision:       1,
			WorkspaceNames: map[string]string{"w": "work"},
		}
		notice := client.RuntimeNotice{ID: 1, SessionID: "s", Text: "checkpoint saved"}
		publishRuntimeState(stateWatch, first)
		sendIfChanged(noticesWatch, []client.RuntimeNotice{notice})
		if got, ok := state.NextReady(); !ok || got.Revision != 1 {
			t.Fatalf("the first snapshot did not wake the surface: %v %v", got.Revision, ok)
		}
		if got, ok := notices.NextReady(); !ok || len(got) != 1 || got[0] != notice {
			t.Fatalf("the first notices did not wake the surface: %v %v", got, ok)
		}

		equal := first
		equal.Revision = 2
		publishRuntimeState(stateWatch, equal)
		sendIfChanged(noticesWatch, []client.RuntimeNotice{notice})
		if _, ok := state.NextReady(); ok {
			t.Fatal("an equal snapshot woke the surface")
		}
		if _, ok := notices.NextReady(); ok {
			t.Fatal("equal notices woke the surface")
		}
		if got := stateWatch.Borrow().Revision; got != 2 {
			t.Fatalf("the revision is still current: %d", got)
		}

		alerts := core.NewUnbounded[daemonfeed.AlertBatch]()
		previous := uint64(7)
		metadata := client.RuntimeMetadata{AlertHighSequence: 7}
		if err := publishAlerts(alerts, &previous, &metadata); err != nil {
			t.Fatal(err)
		}
		if _, ok, _ := alerts.TryRecv(); ok {
			t.Fatal("unchanged empty snapshots must not wake alert rendering")
		}
		metadata.AlertHighSequence = 8
		metadata.AlertEvents = append(metadata.AlertEvents, client.AlertEvent{
			Identity:     "test",
			Sequence:     8,
			Destination:  "s",
			SessionTitle: "Session",
			Text:         "Question",
			Kind:         core.NotificationKindNeedsInput,
		})
		if err := publishAlerts(alerts, &previous, &metadata); err != nil {
			t.Fatal(err)
		}
		batch, ok, _ := alerts.TryRecv()
		if !ok || batch.Sequence != 8 || len(batch.Events) != 1 {
			t.Fatalf("batch = %v %v", batch, ok)
		}
		metadata.AlertEvents = nil
		if err := publishAlerts(alerts, &previous, &metadata); err != nil {
			t.Fatal(err)
		}
		if _, ok, _ := alerts.TryRecv(); ok {
			t.Fatal("an unchanged frontier with no new events stays quiet")
		}
		metadata.AlertHighSequence = 9
		if err := publishAlerts(alerts, &previous, &metadata); err != nil {
			t.Fatal(err)
		}
		batch, ok, _ = alerts.TryRecv()
		if !ok || batch.Sequence != 9 || len(batch.Events) != 0 {
			t.Fatalf("a frontier advance is delivered even if its event was deleted: %v %v", batch, ok)
		}

		renamed := first
		renamed.Revision = 3
		renamed.WorkspaceNames = map[string]string{"w": "renamed"}
		publishRuntimeState(stateWatch, renamed)
		if got, ok := state.NextReady(); !ok || got.WorkspaceNames["w"] != "renamed" {
			t.Fatalf("a renamed workspace did not wake the surface: %v %v", got.WorkspaceNames, ok)
		}
	})
}

// I1-12: the daemon's refusal of `/clear` reached the chat as
// "Delivery unconfirmed" and stayed pinned as an unconfirmed row.
// Hard-won: 8bf21ad0: a final daemon relay refusal was incorrectly rendered as delivery unconfirmed and left the row stuck.
func TestADaemonRefusalIsARejectionAndALostExchangeIsUnconfirmed(t *testing.T) {
	refused := remoteSubmitFailure(client.DaemonRefusal{Message: "/clear requires an idle session"})
	if refused.Unconfirmed {
		t.Fatal("a daemon refusal was reported as unconfirmed")
	}
	if refused.Message != "/clear requires an idle session" {
		t.Fatalf("message = %q", refused.Message)
	}

	unconfirmed := remoteSubmitFailure(client.DaemonRefusal{Message: "delivery unconfirmed: channel closed"})
	if !unconfirmed.Unconfirmed {
		t.Fatal("a refusal that says delivery is unconfirmed was reported as rejected")
	}

	lost := remoteSubmitFailure(errors.New("daemon connection reset"))
	if !lost.Unconfirmed {
		t.Fatal("a lost exchange was reported as rejected")
	}
}

// A TUI handle used to need both a view from the daemon and the session in a
// target list the dashboard derived from its records minus its own lifecycle
// operations. A lifecycle that failed left an idle session in the list but
// without a view, so it could never be opened again. The daemon's views are
// now the only input: a handle exists exactly while one is published.
// Hard-won: 8b3a7286: a failed Move left the session unopenable until relay retry timed out
func TestARemoteHandleExistsExactlyWhileTheDaemonPublishesItsView(t *testing.T) {
	channels, err := sessionruntime.SpawnRemoteSessionManager(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(channels.Shutdown.Close)
	wait := time.Second
	view := func() client.ManagedSessionView {
		return client.ManagedSessionView{Connected: true, ConnectionGeneration: 1}
	}

	if err := mirrorDaemonView(t.Context(), channels.Targets, channels.Publisher, "session-1", view()); err != nil {
		t.Fatal(err)
	}
	if _, err := channels.Control.WaitForSession(t.Context(), "session-1", wait); err != nil {
		t.Fatal(err)
	}

	mirrorDaemonRemoval(channels.Targets, "session-1")
	deadline := time.Now().Add(wait)
	for {
		if _, err := channels.Control.Session(t.Context(), "session-1"); err != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("a session the daemon stopped publishing kept its handle")
		}
		time.Sleep(time.Millisecond)
	}

	if err := mirrorDaemonView(t.Context(), channels.Targets, channels.Publisher, "session-1", view()); err != nil {
		t.Fatal(err)
	}
	if _, err := channels.Control.WaitForSession(t.Context(), "session-1", wait); err != nil {
		t.Fatal(err)
	}
}
