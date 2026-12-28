// Port of the inline test modules `expired_tail_cursor_tests` and `tests` of
// mj-daemon/src/pollers/remote.rs and of a_remote_handle_exists_exactly_while_the_daemon_publishes_its_view
// of mj-daemon/src/pollers/tests.rs.

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/daemonfeed"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// remoteTestModule is `module_path!()` of the Rust test module.
const remoteTestModule = "mj_daemon::pollers::remote::expired_tail_cursor_tests"

func TestRemoteRuntimePriorityPublication(t *testing.T) {
	decisions := &core.PriorityNotifications{Revision: 1}
	activity := &core.PriorityActivity{Revision: 1}
	snapshot := wiretypes.RuntimeProjection{PriorityNotifications: decisions, PriorityActivity: activity}
	base := runtimeStateUpdate(snapshot, core.SnapshotMap[string, core.NativeAgentView]{})
	if base.PriorityNotifications != decisions || base.PriorityActivity != activity {
		t.Fatal("runtime update did not preserve priority projection pointers")
	}
	tests := []struct {
		name      string
		decisions *core.PriorityNotifications
		activity  *core.PriorityActivity
		equal     bool
	}{
		{"reused", decisions, activity, true},
		{"decisions changed", &core.PriorityNotifications{Revision: 2}, activity, false},
		{"activity changed", decisions, &core.PriorityActivity{Revision: 2}, false},
		{"decisions removed", nil, activity, false},
		{"activity removed", decisions, nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			other := base
			other.PriorityNotifications, other.PriorityActivity = tt.decisions, tt.activity
			if got := runtimeStateUpdateEqual(&base, &other); got != tt.equal {
				t.Fatalf("equal = %v, want %v", got, tt.equal)
			}
			if got := runtimeStateUpdateEqual(&other, &base); got != tt.equal {
				t.Fatalf("reverse equal = %v, want %v", got, tt.equal)
			}
		})
	}
	// The sizes the daemon remembers reach the dashboard only here, so a
	// change in them alone is a new publication, and a rebuilt map with the
	// same sizes is not.
	t.Run("container sizes", func(t *testing.T) {
		sizes := func(cpus uint64) core.SnapshotMap[string, core.HostContainerSize] {
			sizes := core.NewSnapshotMap[string, core.HostContainerSize]()
			sizes.Insert("local", core.HostContainerSize{Cpus: cpus, MemoryBytes: cpus << 30})
			return sizes
		}
		update := func(cpus uint64) daemonfeed.RuntimeStateUpdate {
			withSizes := snapshot
			withSizes.Metadata.ContainerSizes = sizes(cpus)
			return runtimeStateUpdate(withSizes, core.SnapshotMap[string, core.NativeAgentView]{})
		}
		first, same, other := update(4), update(4), update(8)
		if got, _ := first.ContainerSizes.Get("local"); got != (core.HostContainerSize{Cpus: 4, MemoryBytes: 4 << 30}) {
			t.Fatalf("the update carries %v", got)
		}
		if !runtimeStateUpdateEqual(&first, &same) || runtimeStateUpdateEqual(&first, &other) || runtimeStateUpdateEqual(&other, &first) || runtimeStateUpdateEqual(&base, &first) {
			t.Fatal("only a change in the sizes makes the updates differ")
		}
	})
}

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
	// Every check below waits for an event, so a slow machine only makes the
	// test slower. This limit only ends a wait whose event never comes, before
	// the default 10 minutes of go test kill the parent and strand this child.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	store.InstallIsolatedTestWriter()
	state := testRuntimeState(t)
	initial := wiretypes.RuntimeProjection{}
	initial.Metadata.NotificationCards = &core.SnapshotMap[string, wiretypes.NotificationCard]{}
	if _, err := store.ReconcileNotifications(&initial); err != nil {
		t.Fatal(err)
	}
	bootstrapFrame, err := state.runtimeChangesForSubagentParents(ctx, nil, false, map[string]struct{}{})
	if err != nil {
		t.Fatal(err)
	}
	if bootstrapFrame.Kind != wiretypes.RuntimeFrameSnapshot || bootstrapFrame.Projection == nil {
		t.Fatal("expected runtime bootstrap")
	}
	held := wiretypes.RuntimeBootstrap{
		Cursor:     bootstrapFrame.Cursor,
		Projection: *bootstrapFrame.Projection,
	}.IntoReplica()
	// No card is open, so there is nothing to stream before the long poll.
	held.DecisionCardsSynced = true
	replica := async.NewMutex(held)
	scopes := async.NewWatchCell(map[string]struct{}{})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	api := startTestDashboardHTTPAPIOn(t, state, listener)
	daemon := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) {
		r.SetURL(&url.URL{Scheme: "http", Host: listener.Addr().String()})
	}}
	// The daemon ends a long poll by itself after 30 seconds, and a tail that
	// waited for that would look like one that never waited. So the first
	// poll is held here until its client cancels it, and later ones until the
	// alert is published. The test's end or time limit also ends each hold,
	// because the server's cleanup waits for its handlers.
	pending := make(chan client.RuntimeChangesRequest, 1)
	cancelled, published := make(chan struct{}), make(chan struct{})
	var firstHeld atomic.Bool
	gate := http.NewServeMux()
	gate.Handle("/", daemon)
	gate.HandleFunc("/api/v1/runtime/changes", func(w http.ResponseWriter, r *http.Request) {
		if firstHeld.CompareAndSwap(false, true) {
			// The server notices a client that leaves only after the whole
			// body is read.
			body, err := io.ReadAll(r.Body)
			var request client.RuntimeChangesRequest
			if err := errors.Join(err, json.Unmarshal(body, &request)); err != nil {
				t.Errorf("read the first poll: %v", err)
			}
			pending <- request
			select {
			case <-r.Context().Done():
				if ctx.Err() == nil {
					close(cancelled)
				}
			case <-ctx.Done():
			}
			return
		}
		select {
		case <-published:
			daemon.ServeHTTP(w, r)
		case <-r.Context().Done():
		case <-ctx.Done():
		}
	})
	gateServer := httptest.NewServer(gate)
	t.Cleanup(gateServer.Close)
	publishFakeDaemon(t, gateServer.Listener.Addr(), testHTTPAPIToken)
	revision := replica.Lock().Projection.Revision
	replica.Unlock()
	type polled struct {
		projection wiretypes.RuntimeProjection
		err        error
	}
	poll := make(chan polled, 1)
	go func() {
		projection, err := new(runtimeSource).poll(ctx, replica, revision, scopes)
		poll <- polled{projection: projection, err: err}
	}()
	select {
	case request := <-pending:
		// The daemon answers any other request at once.
		if !request.Wait || request.Cursor == nil || !request.Cursor.Equal(bootstrapFrame.Cursor) || len(request.SubagentParents) != 0 {
			t.Fatalf("a poll with nothing new must ask the daemon to wait at the held cursor: %+v", request)
		}
	case result := <-poll:
		t.Fatalf("the first poll ended before it reached the daemon: %v", result.err)
	case <-ctx.Done():
		t.Fatal("the first poll never reached the daemon")
	}
	// Nothing else uses the replica now, so its lock is free at once or held
	// by the pending poll.
	if _, free := replica.TryLock(); !free {
		t.Fatal("pending poll must not hold the replica lock")
	}
	replica.Unlock()
	tail, err := testRuntimeSource(t).loadTail(ctx, replica, "session")
	if err != nil || tail != nil {
		t.Fatalf("a tail while a poll is pending: %v %v", tail, err)
	}
	scopes.SendReplace(map[string]struct{}{"parent": {}})
	select {
	case <-cancelled:
	case result := <-poll:
		t.Fatalf("the poll ended instead of following the changed scope: %v", result.err)
	case <-ctx.Done():
		t.Fatal("the poll of the old scope was not cancelled")
	}
	publication := wiretypes.RuntimeProjection{}
	cards := core.SnapshotMap[string, wiretypes.NotificationCard]{}
	holder := "child"
	cards.Insert("parent", wiretypes.NotificationCard{
		SinceMs: 1,
		Badge:   core.NotificationKindNeedsInput,
		Holder:  &holder,
		Form: &wiretypes.CardForm{
			Source:     wiretypes.CardFormSourceElicitation,
			RaisedAtMs: 1,
			RequestID:  "test",
			Message:    "Caught up",
		},
	})
	publication.Metadata.NotificationCards = &cards
	if _, err := store.ReconcileNotifications(&publication); err != nil {
		t.Fatal(err)
	}
	close(published)
	var result polled
	select {
	case result = <-poll:
	case <-ctx.Done():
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
	next, err := new(runtimeSource).poll(ctx, replica, 0, scopes)
	if err != nil {
		t.Fatal(err)
	}
	if len(next.Metadata.AlertEvents) != 0 {
		t.Fatalf("alert events = %v", next.Metadata.AlertEvents)
	}
	api.Shutdown()
	if err := <-api.stopped; err != nil {
		t.Fatal(err)
	}
}

// A tail reads the daemon's history while another client's long poll waits, so
// the wait must not own the history.
func TestAWaitingRuntimePollLeavesTheRuntimeHistoryFree(t *testing.T) {
	if isolateRuntimeFeedTest(t, remoteTestModule) {
		return
	}
	synctest.Test(t, func(t *testing.T) {
		state, _, _ := bubbleStoreRuntime(t)
		cursor := feedMustChanges(t, state, nil, false).Cursor
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		answered := make(chan error, 1)
		go func() {
			_, err := feedRuntimeChanges(ctx, state, &cursor, true)
			answered <- err
		}()
		synctest.Wait()
		select {
		case err := <-answered:
			t.Fatalf("the long poll did not wait: %v", err)
		default:
		}
		if _, free := state.feed.TryLock(); !free {
			t.Fatal("a waiting poll holds the runtime history")
		}
		state.feed.Unlock()
		cancel()
		if err := <-answered; !errors.Is(err, context.Canceled) {
			t.Fatalf("the cancelled poll ended with %v", err)
		}
	})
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
	replica := async.NewMutex(wiretypes.RuntimeBootstrap{Cursor: frame.Cursor, Projection: *frame.Projection}.IntoReplica())
	scopes := async.NewWatchCell(map[string]struct{}{})
	check := func(what string) {
		t.Helper()
		published, err := new(runtimeSource).poll(t.Context(), replica, 0, scopes)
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
		// Counts that every daemon starts again are read with the daemon they
		// came from, also when a replacement's snapshot follows a dropped cursor.
		if published.Incarnation == "" || published.Incarnation != frame.Cursor.Incarnation {
			t.Fatalf("%s: published for daemon %q, want %q", what, published.Incarnation, frame.Cursor.Incarnation)
		}
	}
	check("bootstrap")

	// The daemon dropped this cursor: the snapshot that replaces it is
	// followed by its cards before the poll returns.
	held := replica.Lock()
	held.Cursor = &wiretypes.RuntimeCursor{Incarnation: "previous-daemon", Sequence: 42}
	held.DecisionCardsSynced = false
	held.Projection.DecisionCards = core.SnapshotMap[string, core.DecisionCard]{}
	replica.Unlock()
	check("reset")

	shutdown()
	if err := <-httpServer; err != nil {
		t.Fatal(err)
	}
}

// serveFakeDaemon publishes api as the dashboard HTTP API of the daemon that
// ConnectExisting finds, answering identity on its protocol endpoint.
func serveFakeDaemon(t *testing.T, api http.Handler) {
	t.Helper()
	httpServer := httptest.NewServer(api)
	t.Cleanup(httpServer.Close)
	publishFakeDaemon(t, httpServer.Listener.Addr(), "fake-daemon")
}

// publishFakeDaemon names the HTTP API at address, which takes token, as the
// API of the daemon that ConnectExisting finds.
func publishFakeDaemon(t *testing.T, address net.Addr, token string) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	metadata := client.DaemonMetadata{
		ProtocolVersion: client.ProtocolVersion,
		Pid:             uint32(os.Getpid()),
		Address:         netip.MustParseAddrPort(listener.Addr().String()),
		Token:           "fake-daemon",
		StartedAt:       "2026-12-09T00:00:00Z",
		BuildVersion:    "test",
		InstanceID:      "fake-daemon",
		Placement:       client.DaemonPlacement{Kind: client.DaemonPlacementKindHost},
	}
	writeDaemonMetadata(t, metadata)
	if err := client.WriteAPIEndpoint(&client.APIEndpointMetadata{
		Address:         netip.MustParseAddrPort(address.String()),
		Token:           token,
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
	alert := func(sequence uint64) wiretypes.AlertEvent {
		return wiretypes.AlertEvent{Sequence: sequence, Identity: fmt.Sprintf("alert-%d", sequence), Destination: "d", SessionTitle: "s", Text: "t", Kind: core.NotificationKindNeedsInput}
	}
	snapshotFrame := func(sequence uint64) wiretypes.RuntimeFrame {
		projection := wiretypes.RuntimeProjection{}
		projection.Metadata.AlertHighSequence = 10
		projection.Metadata.AlertEvents = []wiretypes.AlertEvent{alert(9), alert(10)}
		return wiretypes.RuntimeFrame{
			Kind:       wiretypes.RuntimeFrameSnapshot,
			Cursor:     wiretypes.RuntimeCursor{Incarnation: "daemon", Sequence: sequence, AlertSequence: 10},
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
		_ = json.NewEncoder(w).Encode(wiretypes.SessionTailReply{Kind: wiretypes.SessionTailReplyResetRequired})
	})
	serveFakeDaemon(t, api)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	// The server's cleanup waits for the held stream, so every exit frees it.
	releaseCards := sync.OnceFunc(func() { close(release) })
	defer releaseCards()

	// The consumer has been handed alerts through 8 and holds no cursor.
	held := wiretypes.RuntimeReplica{}
	held.Projection.Metadata.AlertHighSequence = 8
	replica := async.NewMutex(held)
	scopes := async.NewWatchCell(map[string]struct{}{})
	type polled struct {
		projection wiretypes.RuntimeProjection
		err        error
	}
	poll := make(chan polled, 1)
	go func() {
		projection, err := new(runtimeSource).poll(ctx, replica, 0, scopes)
		poll <- polled{projection, err}
	}()
	select {
	case <-streaming:
	case result := <-poll:
		t.Fatalf("the poll ended before it requested the first snapshot's cards: %v", result.err)
	case <-ctx.Done():
		t.Fatal("the first snapshot's cards were never requested")
	}
	// While its cards are read, a tail finds the cursor expired.
	if _, err := testRuntimeSource(t).loadTail(ctx, replica, "session"); err == nil {
		t.Fatal("an expired cursor must fail the tail")
	}
	releaseCards()
	var result polled
	select {
	case result = <-poll:
	case <-ctx.Done():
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

// fakeCardDaemon is a daemon whose runtime feed answers with the frames it is
// given, in order, and whose card stream answers with the bodies it is given,
// in order, recording what each asked.
type fakeCardDaemon struct {
	mu        sync.Mutex
	frames    []wiretypes.RuntimeFrame
	streams   []string
	frameAsk  []client.RuntimeChangesRequest
	streamAsk []struct {
		From   *wiretypes.RuntimeCursor `json:"from"`
		Cursor wiretypes.RuntimeCursor  `json:"cursor"`
	}
}

func (d *fakeCardDaemon) serve(t *testing.T) {
	api := http.NewServeMux()
	api.HandleFunc("/api/v1/runtime/changes", func(w http.ResponseWriter, r *http.Request) {
		var request client.RuntimeChangesRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("runtime changes request: %v", err)
			return
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		d.frameAsk = append(d.frameAsk, request)
		if len(d.frames) == 0 {
			t.Error("an unexpected runtime changes request")
			return
		}
		frame := d.frames[0]
		d.frames = d.frames[1:]
		if frame.Kind == wiretypes.RuntimeFrameDelta && request.Cursor != nil {
			frame.From = *request.Cursor
		}
		_ = json.NewEncoder(w).Encode(frame)
	})
	api.HandleFunc("/api/v1/decision-cards/stream", func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			From   *wiretypes.RuntimeCursor `json:"from"`
			Cursor wiretypes.RuntimeCursor  `json:"cursor"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("card stream request: %v", err)
			return
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		d.streamAsk = append(d.streamAsk, request)
		if len(d.streams) == 0 {
			t.Error("an unexpected card stream request")
			return
		}
		body := d.streams[0]
		d.streams = d.streams[1:]
		_, _ = w.Write([]byte(body))
	})
	serveFakeDaemon(t, api)
}

func cardLine(t *testing.T, id, headline string) string {
	t.Helper()
	card := core.DecisionCard{DecisionID: id, SessionID: "lead", Headline: headline}
	line, err := core.SerdeJSON(client.DecisionCardStreamEvent{Card: &card})
	if err != nil {
		t.Fatal(err)
	}
	return string(line) + "\n"
}

func heldDeck(replica *wiretypes.RuntimeReplica) map[string]string {
	deck := map[string]string{}
	for id, card := range replica.Projection.DecisionCards.All() {
		deck[id] = card.Headline
	}
	return deck
}

// A delta that defers its cards updates the deck the replica holds from the
// changes between the cursors: no snapshot, and no card that stayed is read
// again. A stream that breaks is read again from the same cursors.
func TestADeferredCardBurstUpdatesTheHeldDeckFromTheChangesBetweenTheCursors(t *testing.T) {
	const child = "MJ_TEST_DEFERRED_CARDS"
	if _, isChild := os.LookupEnv(child); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(remoteTestModule, t.Name())).
			Env(child, "1").
			Env("MJ_INSTANCE", "deferred-cards").
			IsolatedStore(t.TempDir()))
		return
	}
	base := wiretypes.RuntimeCursor{Incarnation: "daemon", Sequence: 1, AlertSequence: 8}
	next := wiretypes.RuntimeCursor{Incarnation: "daemon", Sequence: 2, AlertSequence: 8}
	daemon := &fakeCardDaemon{
		frames: []wiretypes.RuntimeFrame{{Kind: wiretypes.RuntimeFrameDelta, Cursor: next, Changes: &wiretypes.RuntimeDelta{DecisionCardsDeferred: true}}},
		streams: []string{
			cardLine(t, "dec_new", "added") + `{"card":`, // the connection breaks inside a line
			cardLine(t, "dec_new", "added") + cardLine(t, "dec_edit", "edited") + `{"removed":"dec_close"}` + "\n" + `{"done":true}` + "\n",
		},
	}
	daemon.serve(t)

	held := wiretypes.RuntimeReplica{Cursor: &base, DecisionCardsSynced: true}
	held.Projection.Metadata.AlertHighSequence = 8
	for id, headline := range map[string]string{"dec_stay": "stays", "dec_edit": "before", "dec_close": "closes"} {
		held.Projection.DecisionCards.Insert(id, core.DecisionCard{DecisionID: id, SessionID: "lead", Headline: headline})
	}
	stayed := held.Projection.DecisionCards.GetShared("dec_stay")
	replica := async.NewMutex(held)
	scopes := async.NewWatchCell(map[string]struct{}{})

	if _, err := new(runtimeSource).poll(t.Context(), replica, 0, scopes); err == nil {
		t.Fatal("a stream that broke inside a line published")
	}
	if now := replica.Lock(); now.DecisionCardsSynced || now.DecisionCardsDeltaFrom == nil || !now.DecisionCardsDeltaFrom.Equal(base) || len(heldDeck(now)) != 3 || heldDeck(now)["dec_edit"] != "before" {
		t.Fatalf("a failed stream changed the replica: synced %v, from %v, deck %v", now.DecisionCardsSynced, now.DecisionCardsDeltaFrom, heldDeck(now))
	}
	replica.Unlock()

	published, err := new(runtimeSource).poll(t.Context(), replica, 0, scopes)
	if err != nil {
		t.Fatal(err)
	}
	deck := map[string]string{}
	for id, card := range published.DecisionCards.All() {
		deck[id] = card.Headline
	}
	if want := map[string]string{"dec_stay": "stays", "dec_edit": "edited", "dec_new": "added"}; !reflect.DeepEqual(deck, want) {
		t.Fatalf("published deck %v, want %v", deck, want)
	}
	if published.DecisionCards.GetShared("dec_stay") != stayed {
		t.Fatal("a card that stayed was replaced")
	}
	daemon.mu.Lock()
	defer daemon.mu.Unlock()
	if len(daemon.frameAsk) != 1 {
		t.Fatalf("the runtime feed was asked %d times; the burst needed no snapshot", len(daemon.frameAsk))
	}
	if len(daemon.streamAsk) != 2 {
		t.Fatalf("the card stream was asked %d times, want the break and its retry", len(daemon.streamAsk))
	}
	for i, ask := range daemon.streamAsk {
		if ask.From == nil || !ask.From.Equal(base) || ask.Cursor.Sequence != 2 {
			t.Fatalf("stream %d asked from %v to %v, want the same changes both times", i, ask.From, ask.Cursor)
		}
	}
}

// A from cursor the daemon dropped is read as a whole: a snapshot, then every
// card, and the alerts the replica has not published are still owed.
func TestADroppedCardBaseFallsBackToASnapshotAndEveryCardKeepingAlerts(t *testing.T) {
	const child = "MJ_TEST_DROPPED_CARD_BASE"
	if _, isChild := os.LookupEnv(child); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(remoteTestModule, t.Name())).
			Env(child, "1").
			Env("MJ_INSTANCE", "dropped-card-base").
			IsolatedStore(t.TempDir()))
		return
	}
	base := wiretypes.RuntimeCursor{Incarnation: "daemon", Sequence: 1, AlertSequence: 8}
	snapshot := wiretypes.RuntimeProjection{}
	snapshot.Metadata.AlertHighSequence = 10
	snapshot.Metadata.AlertEvents = []wiretypes.AlertEvent{
		{Sequence: 9, Identity: "alert-9", Destination: "d", SessionTitle: "s", Text: "t", Kind: core.NotificationKindNeedsInput},
		{Sequence: 10, Identity: "alert-10", Destination: "d", SessionTitle: "s", Text: "t", Kind: core.NotificationKindNeedsInput},
	}
	daemon := &fakeCardDaemon{
		frames: []wiretypes.RuntimeFrame{
			{Kind: wiretypes.RuntimeFrameDelta, Cursor: wiretypes.RuntimeCursor{Incarnation: "daemon", Sequence: 2, AlertSequence: 8}, Changes: &wiretypes.RuntimeDelta{DecisionCardsDeferred: true}},
			{Kind: wiretypes.RuntimeFrameSnapshot, Cursor: wiretypes.RuntimeCursor{Incarnation: "daemon", Sequence: 3, AlertSequence: 10}, Projection: &snapshot},
		},
		streams: []string{
			`{"reset_required":true}` + "\n",
			cardLine(t, "dec_fresh", "fresh") + `{"done":true}` + "\n",
		},
	}
	daemon.serve(t)

	held := wiretypes.RuntimeReplica{Cursor: &base, DecisionCardsSynced: true}
	held.Projection.Metadata.AlertHighSequence = 8
	held.Projection.DecisionCards.Insert("dec_old", core.DecisionCard{DecisionID: "dec_old", SessionID: "lead", Headline: "old"})
	replica := async.NewMutex(held)
	published, err := new(runtimeSource).poll(t.Context(), replica, 0, async.NewWatchCell(map[string]struct{}{}))
	if err != nil {
		t.Fatal(err)
	}
	if got := published.DecisionCards.Len(); got != 1 || published.DecisionCards.GetShared("dec_fresh") == nil {
		t.Fatalf("published deck %v, want only the fresh card", core.SortedDecisionCards(published.DecisionCards))
	}
	var alerts []uint64
	for _, event := range published.Metadata.AlertEvents {
		alerts = append(alerts, event.Sequence)
	}
	if !reflect.DeepEqual(alerts, []uint64{9, 10}) {
		t.Fatalf("published alerts %v, want [9 10]", alerts)
	}
	daemon.mu.Lock()
	defer daemon.mu.Unlock()
	if len(daemon.frameAsk) != 2 || daemon.frameAsk[1].Cursor == nil || daemon.frameAsk[1].Cursor.Incarnation != "" || daemon.frameAsk[1].Cursor.AlertSequence != 8 {
		t.Fatalf("the snapshot was asked as %+v, want a new cursor from alert frontier 8", daemon.frameAsk)
	}
	if len(daemon.streamAsk) != 2 || daemon.streamAsk[0].From == nil || daemon.streamAsk[1].From != nil {
		t.Fatalf("card streams %+v, want one from the base then one of every card", daemon.streamAsk)
	}
}

// The open cards are the same in every scope, so a snapshot that changes the
// scope reads no card the replica already holds.
func TestAScopeChangeSnapshotAtTheSameCursorReadsNoCards(t *testing.T) {
	const child = "MJ_TEST_SCOPE_SNAPSHOT_SAME"
	if _, isChild := os.LookupEnv(child); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(remoteTestModule, t.Name())).
			Env(child, "1").
			Env("MJ_INSTANCE", "scope-snapshot-same").
			IsolatedStore(t.TempDir()))
		return
	}
	base := wiretypes.RuntimeCursor{Incarnation: "daemon", Sequence: 1, AlertSequence: 8}
	daemon := &fakeCardDaemon{frames: []wiretypes.RuntimeFrame{{Kind: wiretypes.RuntimeFrameSnapshot, Cursor: base, Projection: &wiretypes.RuntimeProjection{}}}}
	daemon.serve(t)
	held := wiretypes.RuntimeReplica{Cursor: &base, DecisionCardsSynced: true}
	held.Projection.Metadata.AlertHighSequence = 8
	held.Projection.DecisionCards.Insert("dec_held", core.DecisionCard{DecisionID: "dec_held", SessionID: "lead", Headline: "held"})
	replica := async.NewMutex(held)
	published, err := new(runtimeSource).poll(t.Context(), replica, 0, async.NewWatchCell(map[string]struct{}{"parent": {}}))
	if err != nil {
		t.Fatal(err)
	}
	if published.DecisionCards.Len() != 1 || published.DecisionCards.GetShared("dec_held") == nil {
		t.Fatalf("published deck %v", core.SortedDecisionCards(published.DecisionCards))
	}
	daemon.mu.Lock()
	defer daemon.mu.Unlock()
	if len(daemon.streamAsk) != 0 {
		t.Fatalf("the card stream was asked %d times for a scope change", len(daemon.streamAsk))
	}
}

func TestAScopeChangeSnapshotAtANewerCursorReadsOnlyTheChangesSince(t *testing.T) {
	const child = "MJ_TEST_SCOPE_SNAPSHOT_NEWER"
	if _, isChild := os.LookupEnv(child); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(remoteTestModule, t.Name())).
			Env(child, "1").
			Env("MJ_INSTANCE", "scope-snapshot-newer").
			IsolatedStore(t.TempDir()))
		return
	}
	base := wiretypes.RuntimeCursor{Incarnation: "daemon", Sequence: 1, AlertSequence: 8}
	newer := wiretypes.RuntimeCursor{Incarnation: "daemon", Sequence: 4, AlertSequence: 8}
	daemon := &fakeCardDaemon{
		frames:  []wiretypes.RuntimeFrame{{Kind: wiretypes.RuntimeFrameSnapshot, Cursor: newer, Projection: &wiretypes.RuntimeProjection{}}},
		streams: []string{cardLine(t, "dec_new", "new") + `{"done":true}` + "\n"},
	}
	daemon.serve(t)
	held := wiretypes.RuntimeReplica{Cursor: &base, DecisionCardsSynced: true}
	held.Projection.Metadata.AlertHighSequence = 8
	held.Projection.DecisionCards.Insert("dec_held", core.DecisionCard{DecisionID: "dec_held", SessionID: "lead", Headline: "held"})
	replica := async.NewMutex(held)
	published, err := new(runtimeSource).poll(t.Context(), replica, 0, async.NewWatchCell(map[string]struct{}{"parent": {}}))
	if err != nil {
		t.Fatal(err)
	}
	if published.DecisionCards.Len() != 2 || published.DecisionCards.GetShared("dec_held") == nil || published.DecisionCards.GetShared("dec_new") == nil {
		t.Fatalf("published deck %v", core.SortedDecisionCards(published.DecisionCards))
	}
	daemon.mu.Lock()
	defer daemon.mu.Unlock()
	if len(daemon.streamAsk) != 1 || daemon.streamAsk[0].From == nil || daemon.streamAsk[0].From.Sequence != 1 || daemon.streamAsk[0].Cursor.Sequence != 4 {
		t.Fatalf("card streams %+v, want one from sequence 1 to 4", daemon.streamAsk)
	}
}

// The deck the surface shows is copied and sorted only when it changed: an
// update that shares the held deck, or rebuilds the same one, wakes nothing,
// and one that changed it publishes once, in display order.
func TestPublishDecisionCardsWakesTheSurfaceOnlyForADeckThatChanged(t *testing.T) {
	card := func(id string, createdAtMs int64, headline string) core.DecisionCard {
		return core.DecisionCard{DecisionID: id, SessionID: "lead", CreatedAtMs: createdAtMs, Headline: headline}
	}
	deck := func(cards ...core.DecisionCard) core.SnapshotMap[string, core.DecisionCard] {
		var m core.SnapshotMap[string, core.DecisionCard]
		for _, c := range cards {
			m.Insert(c.DecisionID, c)
		}
		return m
	}
	original := func() core.SnapshotMap[string, core.DecisionCard] {
		return deck(card("dec_a", 1, "a"), card("dec_b", 2, "b"))
	}
	watched := func(held core.SnapshotMap[string, core.DecisionCard]) (*async.WatchCell[[]core.DecisionCard], func() bool) {
		target := async.NewWatchCell(core.SortedDecisionCards(held))
		woken, forget := target.Subscribe()
		t.Cleanup(forget)
		return target, func() bool {
			select {
			case <-woken:
				return true
			default:
				return false
			}
		}
	}

	// The same deck, and an equal one built again, wake nothing; the equal one
	// is adopted, so the update after it is equal at once.
	held := original()
	target, wokenNow := watched(held)
	if publishDecisionCards(&held, held, target) || wokenNow() {
		t.Fatal("the same deck woke the surface")
	}
	rebuilt := original()
	if publishDecisionCards(&held, rebuilt, target) || wokenNow() {
		t.Fatal("an equal deck woke the surface")
	}
	if publishDecisionCards(&held, rebuilt, target) || wokenNow() {
		t.Fatal("the adopted deck woke the surface")
	}

	for name, next := range map[string]core.SnapshotMap[string, core.DecisionCard]{
		"added":   deck(card("dec_a", 1, "a"), card("dec_b", 2, "b"), card("dec_c", 3, "c")),
		"updated": deck(card("dec_a", 1, "edited"), card("dec_b", 2, "b")),
		"removed": deck(card("dec_b", 2, "b")),
	} {
		held := original()
		target, wokenNow := watched(held)
		if !publishDecisionCards(&held, next, target) || !wokenNow() {
			t.Fatalf("%s: a changed deck did not wake the surface", name)
		}
		if got, want := target.Borrow(), core.SortedDecisionCards(next); !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: published %v, want the sorted deck %v", name, got, want)
		}
		if publishDecisionCards(&held, next, target) {
			t.Fatalf("%s: the adopted deck was published again", name)
		}
	}
}

func containsKey(set map[string]struct{}, key string) bool {
	_, found := set[key]
	return found
}

func testRuntimeSource(t *testing.T) *runtimeSource {
	t.Helper()
	api, err := connectRuntimeAPI(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return &runtimeSource{api: api}
}

// Hard-won: 658764d107b: a second session reported a transcript failure after the first invalidated their shared cursor.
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

	cursor := wiretypes.RuntimeCursor{Incarnation: "previous-daemon", Sequence: 42}
	replica := async.NewMutex(wiretypes.RuntimeReplica{Cursor: &cursor})
	source := testRuntimeSource(t)
	_, err = source.loadTail(t.Context(), replica, "session-7")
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
	// The next reader in the same batch starts before the feed can repoll.
	_, err = source.loadTail(t.Context(), replica, "session-8")
	var expired *tailCursorExpired
	if !errors.As(err, &expired) {
		t.Errorf("second session should retry with the first, got %v", err)
	}
	<-served
	shutdown()
	if err := <-httpServer; err != nil {
		t.Fatal(err)
	}
}

// Hard-won: eb348fefb: empty unchanged alert updates woke the dashboard on every stream revision.
func TestARepublishedSnapshotWakesTheSurfaceOnlyForWhatChanged(t *testing.T) {
	skipWhenUnported(t, func() {
		stateWatch := async.NewWatchCell(daemonfeed.RuntimeStateUpdate{})
		noticesWatch := async.NewWatchCell([]wiretypes.RuntimeNotice{})
		state := daemonfeed.NewFeed[daemonfeed.RuntimeStateUpdate](daemonfeed.NewWatchSource(stateWatch))
		notices := daemonfeed.NewFeed[[]wiretypes.RuntimeNotice](daemonfeed.NewWatchSource(noticesWatch))
		first := daemonfeed.RuntimeStateUpdate{
			Revision:       1,
			WorkspaceNames: map[string]string{"w": "work"},
		}
		notice := wiretypes.RuntimeNotice{ID: 1, SessionID: "s", Text: "checkpoint saved"}
		publishRuntimeState(stateWatch, first)
		sendIfChanged(noticesWatch, []wiretypes.RuntimeNotice{notice})
		if got, ok := state.NextReady(); !ok || got.Revision != 1 {
			t.Fatalf("the first snapshot did not wake the surface: %v %v", got.Revision, ok)
		}
		if got, ok := notices.NextReady(); !ok || len(got) != 1 || got[0] != notice {
			t.Fatalf("the first notices did not wake the surface: %v %v", got, ok)
		}

		equal := first
		equal.Revision = 2
		publishRuntimeState(stateWatch, equal)
		sendIfChanged(noticesWatch, []wiretypes.RuntimeNotice{notice})
		if _, ok := state.NextReady(); ok {
			t.Fatal("an equal snapshot woke the surface")
		}
		if _, ok := notices.NextReady(); ok {
			t.Fatal("equal notices woke the surface")
		}
		if got := stateWatch.Borrow().Revision; got != 2 {
			t.Fatalf("the revision is still current: %d", got)
		}

		alerts := async.NewUnbounded[daemonfeed.AlertBatch]()
		previous := uint64(7)
		metadata := wiretypes.RuntimeMetadata{AlertHighSequence: 7}
		if err := publishAlerts(alerts, &previous, &metadata); err != nil {
			t.Fatal(err)
		}
		if _, ok, _ := alerts.TryRecv(); ok {
			t.Fatal("unchanged empty snapshots must not wake alert rendering")
		}
		metadata.AlertHighSequence = 8
		metadata.AlertEvents = append(metadata.AlertEvents, wiretypes.AlertEvent{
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

		deletedDefault := renamed
		deletedDefault.Revision = 4
		deletedDefault.DefaultWorkspaceExists = true
		publishRuntimeState(stateWatch, deletedDefault)
		if got, ok := state.NextReady(); !ok || !got.DefaultWorkspaceExists {
			t.Fatalf("a default workspace existence change did not wake the surface: %v %v", got.DefaultWorkspaceExists, ok)
		}
		deletedDefault.Revision = 5
		deletedDefault.DefaultWorkspaceExists = false
		publishRuntimeState(stateWatch, deletedDefault)
		if got, ok := state.NextReady(); !ok || got.DefaultWorkspaceExists {
			t.Fatalf("a deleted default workspace did not wake the surface: %v %v", got.DefaultWorkspaceExists, ok)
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

	unconfirmed := remoteSubmitFailure(client.DaemonRefusal{Message: "the daemon lost track of the delivery: channel closed", Code: client.DeliveryUnconfirmedCode})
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
// authoritative. Only a parked root retains its handle without a view.
// Hard-won: 8b3a7286: a failed Move left the session unopenable until relay retry timed out
func TestRemoteHandleSurvivesParkAndWakeUntilTheSessionLosesItsActor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		channels, err := sessionruntime.SpawnRemoteSessionManager(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(channels.Shutdown.Close)
		wait := time.Second
		var projection wiretypes.RuntimeProjection
		sessions := &projection.Sessions
		var handles remoteSessionMirror
		mirror := func() {
			t.Helper()
			if err := handles.update(t.Context(), channels.Targets, channels.Publisher, &projection); err != nil {
				t.Fatal(err)
			}
		}
		sessions.Insert("session-1", runtimeFeedView("session-1", 1, "digest-1"))
		mirror()
		handle, err := channels.Control.WaitForSession(t.Context(), "session-1", wait)
		if err != nil {
			t.Fatal(err)
		}
		if v := handle.View.Borrow(); v.Connectivity() != client.RelayConnecting {
			t.Fatalf("expected a connecting handle before the transcript arrives, got %+v", v)
		}
		if err := channels.Publisher.Publish(t.Context(), "session-1", readyStartupView()); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), wait)
		defer cancel()
		if err := handle.View.Changed(ctx); err != nil || handle.View.Borrow().Snapshot == nil {
			t.Fatalf("connecting handle did not receive the transcript: %v", err)
		}
		sessions.Remove("session-1")
		record := core.SessionRecord{ID: "session-1", State: core.SessionStateParked}
		projection.Records.Insert(record.ID, record)
		mirror()
		if err := handle.View.Changed(ctx); err != nil || handle.View.Borrow().Snapshot != nil {
			t.Fatalf("park kept worker controls or closed handle: %v", err)
		}
		projection.Metadata.WakingSessions = wiretypes.SortedStringSet{record.ID: {}}
		record.State = core.SessionStateRunning
		projection.Records.Insert(record.ID, record)
		mirror()
		projection.Metadata.WakingSessions = nil
		mirror()
		sessions.Insert(record.ID, runtimeFeedView(record.ID, 2, "digest-2"))
		mirror()
		if err := channels.Publisher.Publish(ctx, record.ID, readyStartupView()); err != nil {
			t.Fatal(err)
		}
		if err := handle.View.Changed(ctx); err != nil || handle.View.Borrow().Snapshot == nil {
			t.Fatalf("original handle lost across wake: %v", err)
		}
		// Still Running, but no wake is under way.
		sessions.Remove(record.ID)
		mirror()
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

		sessions.Insert("session-1", runtimeFeedView("session-1", 1, "digest-1"))
		mirror()
		if _, err := channels.Control.WaitForSession(t.Context(), "session-1", wait); err != nil {
			t.Fatal(err)
		}
	})
}

func TestQueuedPromptEntriesHideMailboxWakes(t *testing.T) {
	entries := queuedPromptEntries([]core.MaterializedQueuedPrompt{
		{CommandID: "mailbox-wake-12345678", Kind: core.QueuedCommandKindPrompt{}, Content: []any{}, QueuedAtMs: 1},
		{CommandID: "user-prompt-1", Kind: core.QueuedCommandKindPrompt{}, Content: []any{map[string]any{"type": "text", "text": "hello"}}, QueuedAtMs: 2},
		{CommandID: core.RestartContinuationID("mailbox-wake-12345678"), Kind: core.QueuedCommandKindPrompt{}, Content: []any{}, QueuedAtMs: 3},
		{CommandID: "config-1", Kind: core.QueuedCommandKindSetConfig{Key: "model", Value: "opus"}, Content: []any{map[string]any{"type": "text", "text": "/model opus"}}, QueuedAtMs: 4},
	})
	if len(entries) != 2 || entries[0].ID != "user-prompt-1" || entries[0].Text != "hello" || entries[1].ID != "config-1" {
		t.Fatalf("entries = %#v", entries)
	}
}

func TestRuntimeLaunchConfigWatchAdvancesSilentlyOnlyForRevisionChanges(t *testing.T) {
	snapshot := wiretypes.RuntimeProjection{Incarnation: "first", Revision: 1}
	watch := async.NewWatchCell(RuntimeLaunchConfigFrom(&snapshot))
	feed := daemonfeed.NewFeed[daemonfeed.RuntimeLaunchConfig](daemonfeed.NewWatchSource(watch))
	snapshot.Revision++
	publishRuntimeLaunchConfig(watch, RuntimeLaunchConfigFrom(&snapshot))
	if _, ok := feed.NextReady(); ok {
		t.Fatal("revision alone woke the dashboard")
	}
	if got := feed.Latest(); got.Incarnation != "first" || got.Revision != 2 {
		t.Fatalf("latest publication = %q at %d", got.Incarnation, got.Revision)
	}

	snapshot.Revision++
	snapshot.Metadata.DefaultTargets = wiretypes.SortedStringSet{"host": {}}
	publishRuntimeLaunchConfig(watch, RuntimeLaunchConfigFrom(&snapshot))
	got, ok := feed.NextReady()
	if _, present := got.Config.DefaultTargets["host"]; !ok || got.Revision != 3 || !present {
		t.Fatal("changed config and its revision were not delivered together")
	}

	snapshot.Incarnation = "second"
	snapshot.Revision = 1
	publishRuntimeLaunchConfig(watch, RuntimeLaunchConfigFrom(&snapshot))
	if got, ok := feed.NextReady(); !ok || got.Incarnation != "second" || got.Revision != 1 {
		t.Fatalf("daemon replacement = %q at %d, delivered %v", got.Incarnation, got.Revision, ok)
	}
}
