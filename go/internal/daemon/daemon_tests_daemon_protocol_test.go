// Port of mj-daemon/src/daemon/tests.rs, lines 1630 to 3000 (dmn-t2): the
// daemon's framing, management protocol and shutdown behaviour over real
// sockets, the missing-target and child-session state tests, and the lifecycle
// retry test.

package daemon

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func TestDaemonClientEOFDoesNotCancelASubmittedMutation(t *testing.T) {
	// The dashboard API subscribes to the browser views, which writes the
	// store.
	isolateTestStore(t)
	manager := newTestRemoteManager(t, "session-1")
	state := testRuntimeStateWithManager(t, manager)
	api := startTestDashboardHTTPAPI(t, state)
	callCtx, abort := context.WithCancel(t.Context())
	call := make(chan error, 1)
	go func() {
		_, err := api.HTTP.SubmitSessionCommand(callCtx, "session-1", client.SessionCommandRequest{
			CommandID:      "command-1",
			InheritedDraft: nil,
			Command:        core.RelayCommandClearQueuedPrompts{},
		})
		call <- err
	}()
	submit := startupTestRecvSubmit(t, manager, 5*time.Second, "submit request did not reach the manager")
	abort()
	if err := <-call; !errors.Is(err, context.Canceled) {
		t.Fatalf("the aborted call ended with %v, want a cancellation", err)
	}
	if !submit.Reply.Send(sessionruntime.ClientSubmitReply{Ordinal: 7}) {
		t.Fatal("daemon incorrectly cancelled a non-reviewer mutation")
	}
	api.Stop(t)
}

// Hard-won: 25abde37: force-stopping a parent failed on an already-stopped child.
func TestActiveChildSessionIdsSkipsChildrenThatAlreadyStopped(t *testing.T) {
	state := core.NewStateState()
	for _, session := range []core.SessionRecord{
		runtimeTestSession("parent", "workspace", core.SessionStateClosing),
		runtimeTestSession("running-child", "workspace", core.SessionStateRunning),
		runtimeTestSession("stopped-child", "workspace", core.SessionStateStopped),
		runtimeTestSession("unrelated", "workspace", core.SessionStateRunning),
	} {
		state.Sessions.Insert(session.ID, session)
	}
	for _, child := range []string{"running-child", "stopped-child"} {
		record := runtimeTestSubagent(child, "parent")
		state.Subagents.Insert(child, core.SubagentMetadataFrom(&record))
	}

	children := state.ActiveChildSessionIDs("parent")

	if want := []string{"running-child"}; !reflect.DeepEqual(children, want) {
		t.Fatalf("active children = %v, want %v", children, want)
	}
}

func TestTreeWideLifecycleFindsLiveDepthTwoWorkerUnderParkedOrchestrator(t *testing.T) {
	state := core.NewStateState()
	liveD2 := runtimeTestSession("live-d2", "workspace", core.SessionStateRunning)
	liveD2.Target = core.TargetLocatorLocalBare{WorkerRoot: "/tmp/live-d2"}
	for _, session := range []core.SessionRecord{
		runtimeTestSession("primary", "workspace", core.SessionStateRunning),
		runtimeTestSession("parked-sup", "workspace", core.SessionStateParked),
		liveD2,
	} {
		state.Sessions.Insert(session.ID, session)
	}
	supRecord := runtimeTestSubagent("parked-sup", "primary")
	supRecord.Orchestrator = true
	d2Record := runtimeTestSubagent("live-d2", "parked-sup")
	state.Subagents.Insert("parked-sup", core.SubagentMetadataFrom(&supRecord))
	state.Subagents.Insert("live-d2", core.SubagentMetadataFrom(&d2Record))
	for _, id := range []string{"primary", "parked-sup", "live-d2"} {
		state.EnvironmentOwners.Insert(id, "primary")
	}

	children := state.ActiveChildSessionIDs("primary")
	found := false
	for _, child := range children {
		found = found || child == "live-d2"
	}
	if !found {
		t.Fatalf("active_child_session_ids must include live depth-2 worker under parked orchestrator: %v", children)
	}
	if !state.SubagentsOccupyContainer("primary") {
		t.Fatal("live depth-2 worker under parked orchestrator occupies the primary's container")
	}
}

func TestDaemonRecordsDefinitiveMissingWorkspacesWithoutAnAttachedSurface(t *testing.T) {
	state := testRuntimeState(t)
	session := runtimeTestSession("missing", "workspace", core.SessionStateRunning)
	feedEditSessions(state, func(sessions *core.SnapshotMap[string, core.SessionRecord]) {
		sessions.Insert(session.ID, session)
	})
	attachments := state.attachments()
	if len(*attachments) != 0 {
		t.Fatalf("a surface is attached: %v", *attachments)
	}
	state.attachmentsField.Unlock()
	if !state.missingTargetEligible(session.ID, session.UpdatedAt) {
		t.Fatal("a running session without an attached surface should be eligible")
	}
	for _, closing := range []core.SessionState{core.SessionStateClosing, core.SessionStateError} {
		feedEditSessions(state, func(sessions *core.SnapshotMap[string, core.SessionRecord]) {
			sessions.GetMut(session.ID).State = closing
		})
		if state.missingTargetEligible(session.ID, session.UpdatedAt) {
			t.Fatalf("a %v session records a missing target", closing)
		}
	}
}

func (r *RuntimeState) persistMissingTarget(t *testing.T, id, detail, revision string) {
	t.Helper()
	r.persistMissingObservation(t, id, sessionruntime.MissingTargetObservation{Detail: detail, ObservedRevision: revision})
}

func (r *RuntimeState) persistMissingWorkspace(t *testing.T, id, revision string) {
	t.Helper()
	r.persistMissingObservation(t, id, sessionruntime.MissingTargetObservation{WorkspaceMissing: true, ObservedRevision: revision})
}

func (r *RuntimeState) persistMissingObservation(t *testing.T, id string, obs sessionruntime.MissingTargetObservation) {
	t.Helper()
	written, finish, err := r.recordMissingTarget(t.Context(), id, obs, func(task func(context.Context)) { task(t.Context()) })
	if err != nil || !written || finish == nil {
		t.Fatalf("record missing target %s: written=%v, err=%v", id, written, err)
	}
	finish()
}

// Hard-won: #1444: a committed missing-target write lost its notice when the following reload failed.
func TestMissingTargetRetryCompletesACommittedTransition(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	workspace, err := store.CreateWorkspace("Missing target retry")
	if err != nil {
		t.Fatal(err)
	}
	session := runtimeTestSession("missing", workspace.ID, core.SessionStateRunning)
	session.Checkpoint = &core.CheckpointMetadata{
		ArchivePath:   "/isolated/recovery.zip",
		Sha256:        strings.Repeat("a", 64),
		CreatedAt:     "2026-09-03T00:00:00Z",
		EventFrontier: 1,
	}
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	var reloads atomic.Int64
	failFirstReload := func() (controller.Controller, error) {
		if reloads.Add(1) == 1 {
			return controller.Controller{}, errors.New("simulated controller reload failure after commit")
		}
		return controller.ControllerLoad()
	}
	remote, err := sessionruntime.SpawnRemoteSessionManager(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(remote.Shutdown.Close)
	recovery := remote.Control.SessionGate
	upgrades := WorkerUpgradeCoordinatorSpawn(remote.Control, recovery)
	loaded, err := controller.ControllerLoad()
	if err != nil {
		t.Fatal(err)
	}
	state := runtimeStateNewWithControllerLoader(remote.Control, loaded, recovery, upgrades.Observer(), failFirstReload)
	const detail = "the worker working directory is missing"

	obs := sessionruntime.MissingTargetObservation{Detail: detail, ObservedRevision: session.UpdatedAt}
	written, finish, err := state.recordMissingTarget(t.Context(), session.ID, obs, func(task func(context.Context)) { task(t.Context()) })
	if err != nil || !written || finish == nil {
		t.Fatalf("record missing target: written=%v, err=%v", written, err)
	}
	if reloads.Load() != 0 || len(resumeNoticeTexts(state)) != 0 {
		t.Fatal("controller reload or notice ran before the actor released recovery")
	}
	finish()

	stored := withOwner(state, func(owner *runtimeStateOwner) core.SessionRecord {
		return *owner.controller().State.Sessions.GetShared(session.ID)
	})
	if stored.State != core.SessionStateError {
		t.Fatalf("session state = %v, want Error", stored.State)
	}
	if stored.LastError == nil || *stored.LastError != detail {
		t.Fatalf("last error = %v, want %q", stored.LastError, detail)
	}
	notices := state.notices.Lock()
	defer state.notices.Unlock()
	if len(*notices) != 2 {
		t.Fatalf("notices = %d, want 2", len(*notices))
	}
	if !strings.Contains((*notices)[0].notice.Text, "retrying") {
		t.Fatalf("first notice = %q, want one that says it is retrying", (*notices)[0].notice.Text)
	}
	if got := (*notices)[1].notice.Text; got != detail {
		t.Fatalf("last notice = %q, want %q", got, detail)
	}
}

func TestMissingWorkspaceObservationCannotFollowAMove(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	session := runtimeTestSession("moved", core.DefaultWorkspaceID, core.SessionStateRunning)
	resumeSaveSession(t, &session)
	state, _ := resumeStoreRuntimeWithManager(t)
	observed := session.UpdatedAt
	if !state.missingTargetEligible(session.ID, observed) {
		t.Fatal("current placement ineligible")
	}

	session.UpdatedAt = "2026-09-04T00:00:00Z"
	session.TargetTemplateID = "destination"
	resumeSaveSession(t, &session)
	resumeMust(t, state.ReloadController(t.Context()))
	if state.missingTargetEligible(session.ID, observed) {
		t.Fatal("old observation accepted after move")
	}
	assertStaleMissingWorkspace(t, state, session.ID, observed)
	if got := resumeDurableRecord(t, session.ID); got == nil || got.State != core.SessionStateRunning || got.UpdatedAt != session.UpdatedAt || got.LastError != nil {
		t.Fatalf("old observation changed the moved session: %+v", got)
	}
}

func assertStaleMissingWorkspace(t *testing.T, state *RuntimeState, id, revision string) {
	t.Helper()
	obs := sessionruntime.MissingTargetObservation{WorkspaceMissing: true, ObservedRevision: revision}
	written, finish, err := state.recordMissingTarget(t.Context(), id, obs, func(func(context.Context)) { t.Fatal("unexpected followup") })
	if err != nil || written || finish != nil {
		t.Fatalf("stale observation: written=%v, followup=%v, err=%v", written, finish != nil, err)
	}
}

func TestMissingWorkspaceObservationAfterRename(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	session := runtimeTestSession("renamed", core.DefaultWorkspaceID, core.SessionStateRunning)
	session.Checkpoint = &core.CheckpointMetadata{
		ArchivePath: "/isolated/recovery.zip", Sha256: strings.Repeat("a", 64), CreatedAt: session.CreatedAt, EventFrontier: 1,
	}
	resumeSaveSession(t, &session)
	state, _ := resumeStoreRuntimeWithManager(t)
	const renamed = "2026-09-04T00:00:00Z"
	resumeMust(t, store.SetSessionTitleOverride(session.ID, "new name", renamed))
	// A queued write still passes the owner check until reload. SQL must reject it.
	if !state.missingTargetEligible(session.ID, session.UpdatedAt) {
		t.Fatal("expected stale controller")
	}
	assertStaleMissingWorkspace(t, state, session.ID, session.UpdatedAt)
	resumeMust(t, state.ReloadController(t.Context()))
	assertStaleMissingWorkspace(t, state, session.ID, session.UpdatedAt)
	state.persistMissingWorkspace(t, session.ID, renamed)
	stored := resumeDurableRecord(t, session.ID)
	if notices := resumeNoticeTexts(state); stored.State != core.SessionStateError || stored.LastError == nil || len(notices) != 1 || notices[0] != *stored.LastError {
		t.Fatalf("renamed session = %+v, notices = %q", stored, notices)
	}
}

// A missing workspace's notice is the error the store words from the session's
// recovery copy, not the actor's text without a remedy.
func TestMissingWorkspaceNoticeIsTheRecordedError(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	workspace, err := store.CreateWorkspace("Missing workspace notice")
	if err != nil {
		t.Fatal(err)
	}
	session := runtimeTestSession("missing", workspace.ID, core.SessionStateRunning)
	session.Checkpoint = &core.CheckpointMetadata{
		ArchivePath:   "/isolated/recovery.zip",
		Sha256:        strings.Repeat("a", 64),
		CreatedAt:     "2026-12-27T00:00:00Z",
		EventFrontier: 1,
	}
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	remote, err := sessionruntime.SpawnRemoteSessionManager(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(remote.Shutdown.Close)
	recovery := remote.Control.SessionGate
	upgrades := WorkerUpgradeCoordinatorSpawn(remote.Control, recovery)
	loaded, err := controller.ControllerLoad()
	if err != nil {
		t.Fatal(err)
	}
	state := runtimeStateNewWithControllerLoader(remote.Control, loaded, recovery, upgrades.Observer(), controller.ControllerLoad)

	state.persistMissingWorkspace(t, session.ID, session.UpdatedAt)

	stored := withOwner(state, func(owner *runtimeStateOwner) core.SessionRecord {
		return *owner.controller().State.Sessions.GetShared(session.ID)
	})
	want := sessionruntime.RecordedWorkspaceMissingDetail(session.ID, store.WorkspaceFromCopy)
	if stored.State != core.SessionStateError || stored.LastError == nil || *stored.LastError != want {
		t.Fatalf("session = (%v, %v), want (Error, %q)", stored.State, stored.LastError, want)
	}
	notices := state.notices.Lock()
	defer state.notices.Unlock()
	if len(*notices) != 1 || (*notices)[0].notice.Text != want {
		t.Fatalf("notices = %+v, want one that says %q", *notices, want)
	}
}

// A sub-agent that works in its parent's checkout cannot be restored from a
// recovery copy of its own, so the error recorded when that checkout is
// missing must not offer one, even when the sub-agent has one (#3350).
func TestMissingWorkspaceOfABorrowedSubagentPointsToItsParentsCheckout(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	parent := runtimeTestSession("parent", core.DefaultWorkspaceID, core.SessionStateRunning)
	resumeSaveSession(t, &parent)
	child := runtimeTestSession("borrower", parent.WorkspaceID, core.SessionStateRunning)
	resumeRegisterSubagent(t, &child, runtimeTestSubagent(child.ID, parent.ID), false)
	_, err := store.PublishGeneration(child.ID, 1, 1, "build", store.MirrorManifestSHA256([]byte("{}")), false)
	resumeMust(t, err)
	if owner, err := store.SessionEnvironmentOwner(child.ID); err != nil || owner == nil || *owner != parent.ID {
		t.Fatalf("environment owner = %v, %v; want %s", owner, err, parent.ID)
	}
	state, _ := resumeStoreRuntimeWithManager(t)
	saved := resumeDurableRecord(t, child.ID)

	state.persistMissingWorkspace(t, child.ID, saved.UpdatedAt)

	// Error keeps the sub-agent for Resume to repair in place once the
	// parent's checkout is back.
	stored := resumeDurableRecord(t, child.ID)
	want := sessionruntime.RecordedWorkspaceMissingDetail(child.ID, store.WorkspaceBorrowed)
	if stored.State != core.SessionStateError || stored.LastError == nil || *stored.LastError != want {
		t.Fatalf("session = (%v, %v), want (Error, %q)", stored.State, stored.LastError, want)
	}
	if strings.Contains(want, "Resume can try to rebuild") || !strings.Contains(want, "parent's checkout") || !strings.Contains(want, core.MjCommand("trace --session "+child.ID)) {
		t.Fatalf("borrowed sub-agent is told %q", want)
	}
	if notices := resumeNoticeTexts(state); len(notices) != 1 || notices[0] != want {
		t.Fatalf("notices = %q, want one that says %q", notices, want)
	}
}

// A sub-agent that works in its parent's checkout is never restored from a
// copy of its own, so whether it has published one yet must not decide
// whether it is kept: without one it was marked Lost and its record was
// discarded as if its target no longer existed (#3365). Its parent, which has
// no copy either, is Lost but kept while the sub-agent is.
func TestMissingWorkspaceKeepsABorrowedSubagentWithoutACopyOfItsOwn(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	parent := runtimeTestSession("parent", core.DefaultWorkspaceID, core.SessionStateRunning)
	resumeSaveSession(t, &parent)
	child := runtimeTestSession("borrower", parent.WorkspaceID, core.SessionStateRunning)
	resumeRegisterSubagent(t, &child, runtimeTestSubagent(child.ID, parent.ID), false)
	state, _ := resumeStoreRuntimeWithManager(t)

	state.persistMissingWorkspace(t, child.ID, resumeDurableRecord(t, child.ID).UpdatedAt)
	state.persistMissingWorkspace(t, parent.ID, resumeDurableRecord(t, parent.ID).UpdatedAt)

	stored := resumeDurableRecord(t, child.ID)
	want := sessionruntime.RecordedWorkspaceMissingDetail(child.ID, store.WorkspaceBorrowed)
	if stored.State != core.SessionStateError || stored.LastError == nil || *stored.LastError != want {
		t.Fatalf("session = (%v, %v), want (Error, %q)", stored.State, stored.LastError, want)
	}
	if strings.Contains(want, "recovery copy") || !strings.Contains(want, "parent's checkout") {
		t.Fatalf("borrowed sub-agent is told %q", want)
	}
	if owner := resumeDurableRecord(t, parent.ID); owner.State != core.SessionStateLost {
		t.Fatalf("parent state = %v, want Lost", owner.State)
	}
	discards := withOwner(state, func(owner *runtimeStateOwner) []string {
		return append(slices.Collect(owner.pendingDiscards.Keys()), tombstoneSessionIDs(owner.controller())...)
	})
	if len(discards) != 0 {
		t.Fatalf("sessions to discard = %q, want none", discards)
	}
	if notices := resumeNoticeTexts(state); len(notices) != 1 || notices[0] != want {
		t.Fatalf("notices = %q, want one that says %q", notices, want)
	}
}

func TestLateRuntimeRevisionPublicationCannotMoveCursorBackwards(t *testing.T) {
	revisions := newRuntimeRevisions(40)
	subscriber := revisions.subscribe()

	revisions.publishAllocated(42)
	revisions.publishAllocated(41)

	if got := subscriber.Borrow(); got != 42 {
		t.Fatalf("cursor = %d, want 42", got)
	}
}

func TestFramingRoundTripsPayloadsLargerThanAPipeBuffer(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	sender := make(chan error, 1)
	go func() {
		stream, err := net.Dial("tcp", listener.Addr().String())
		if err != nil {
			sender <- err
			return
		}
		defer stream.Close()
		sender <- client.WriteFrame(stream, strings.Repeat("x", 512*1024))
	}()
	stream, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	received, err := client.ReadFrame[string](stream)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-sender; err != nil {
		t.Fatalf("send the frame: %v", err)
	}
	if len(received) != 512*1024 {
		t.Fatalf("received %d bytes, want %d", len(received), 512*1024)
	}
}

func TestFramingRejectsAnOversizedFrameBeforeAllocatingIt(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	sender := make(chan error, 1)
	go func() {
		stream, err := net.Dial("tcp", listener.Addr().String())
		if err != nil {
			sender <- err
			return
		}
		defer stream.Close()
		sender <- binary.Write(stream, binary.BigEndian, uint32(client.MaxFrameBytes+1))
	}()
	stream, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	if _, err := client.ReadFrame[string](stream); err == nil {
		t.Fatal("an oversized frame was accepted")
	}
	if err := <-sender; err != nil {
		t.Fatalf("send the length: %v", err)
	}
}

// protocolTestListener is the `TcpListener::bind((Ipv4Addr::LOCALHOST, 0))` of
// the protocol tests, with the metadata of a daemon listening on it.
func protocolTestListener(t *testing.T, token string) (net.Listener, client.DaemonMetadata) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	metadata := testMetadata(netip.MustParseAddrPort(listener.Addr().String()))
	metadata.Token = token
	return listener, metadata
}

// protocolTestServe is the spawned server task of the protocol tests: it
// accepts one connection and serves it, and reports what serve_client returned.
func protocolTestServe(listener net.Listener, metadata client.DaemonMetadata, state *RuntimeState, cancellation context.Context) <-chan error {
	served := make(chan error, 1)
	go func() {
		stream, err := listener.Accept()
		if err != nil {
			served <- err
			return
		}
		served <- serveClient(context.Background(), stream, metadata, state, cancellation)
	}()
	return served
}

// epilogueFirstConn is a served client stream on which the daemon's epilogue
// always wins a race with the reply: once the daemon is cancelled, a write
// waits until the stream is closed, as when the epilogue's abort closes it
// before the reply goes out.
type epilogueFirstConn struct {
	net.Conn
	cancellation context.Context
	closed       chan struct{}
	closeOnce    sync.Once
}

func (c *epilogueFirstConn) Write(p []byte) (int, error) {
	if c.cancellation.Err() != nil {
		<-c.closed
		return 0, net.ErrClosed
	}
	return c.Conn.Write(p)
}

func (c *epilogueFirstConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

// Hard-won: #1904: a fast daemon epilogue closed the client connection before the Stop reply was written.
func TestStopIsAcknowledgedBeforeTheEpilogueClosesTheConnection(t *testing.T) {
	// Stop drains the process's upgrade gate, so the test runs alone.
	if !isolatedTestStore(t, "mj_daemon::daemon::serve::tests") {
		return
	}
	state := testRuntimeState(t)
	listener, metadata := protocolTestListener(t, "right-token")
	cancellation := newCancellationToken(context.Background())
	// The epilogue at its fastest: the moment the daemon is cancelled, it
	// aborts the client task.
	task, abort := context.WithCancel(context.Background())
	defer abort()
	defer context.AfterFunc(cancellation, abort)()
	served := make(chan error, 1)
	go func() {
		stream, err := listener.Accept()
		if err != nil {
			served <- err
			return
		}
		racing := &epilogueFirstConn{Conn: stream, cancellation: cancellation, closed: make(chan struct{})}
		served <- serveClient(task, racing, metadata, state, cancellation)
	}()
	stream, err := net.DialTimeout("tcp", listener.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	if err := stream.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := client.WriteFrame(stream, client.RequestEnvelope{
		ProtocolVersion: client.ProtocolVersion,
		RequestID:       1,
		Token:           "right-token",
		Action:          client.DaemonActionStop{},
	}); err != nil {
		t.Fatal(err)
	}
	response, err := client.ReadFrame[client.ResponseEnvelope](stream)
	if err != nil {
		t.Fatalf("the stop was not acknowledged: %v", err)
	}
	if _, done := response.Result.Ok.(client.DaemonReplyDone); !done {
		t.Fatalf("stop result = %+v, want Done", response.Result)
	}
	select {
	case <-cancellation.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the acknowledged stop did not stop the daemon")
	}
	select {
	case <-served: //nolint:errcheck // the task was aborted; only that it ends matters
	case <-time.After(5 * time.Second):
		t.Fatal("the aborted client task did not finish")
	}
}

// A stopping daemon still holds a snapshot in memory, and used to serve
// it through the whole epilogue -- from a store it had stopped reading.
// Management stays answered so a client can still see it and stop it.
func TestDaemonStopsServingDataActionsOnceShutdownBegins(t *testing.T) {
	state := testRuntimeState(t)
	listener, metadata := protocolTestListener(t, "right-token")
	cancellation := newCancellationToken(context.Background())
	cancelToken(cancellation)
	server := protocolTestServe(listener, metadata, state, cancellation)
	stream, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()

	var requestID uint64
	ask := func(action client.DaemonAction) client.DaemonResult[client.DaemonReply] {
		t.Helper()
		requestID++
		if err := client.WriteFrame(stream, client.RequestEnvelope{
			ProtocolVersion: client.ProtocolVersion,
			RequestID:       requestID,
			Token:           "right-token",
			Action:          action,
		}); err != nil {
			t.Fatal(err)
		}
		response, err := client.ReadFrame[client.ResponseEnvelope](stream)
		if err != nil {
			t.Fatal(err)
		}
		return response.Result
	}

	refused := ask(client.DaemonActionIdentity{})
	if refused.Err == nil || *refused.Err != "daemon is shutting down; retry to reach a fresh daemon" {
		t.Fatalf("identity result = %+v, want the shutdown refusal", refused)
	}
	if _, ok := ask(client.DaemonActionPing{}).Ok.(client.DaemonReplyPong); !ok {
		t.Fatal("a ping was not answered with a pong")
	}
	if _, ok := ask(client.DaemonActionStatus{}).Ok.(client.DaemonReplyStatus); !ok {
		t.Fatal("a status request was not answered with a status")
	}
	if _, ok := ask(client.DaemonActionStop{}).Ok.(client.DaemonReplyDone); !ok {
		t.Fatal("a stop request was not answered with done")
	}

	_ = stream.Close()
	if err := <-server; err != nil {
		t.Fatalf("serve the client: %v", err)
	}
}

// The forced exit is the daemon's own bound, so it has to fire inside the
// window a client waiting on a stop is prepared to wait.
func TestShutdownForceExitFinishesBeforeTheStopDeadline(t *testing.T) {
	if 2*shutdownForceExitTimeout >= client.StopTimeout {
		t.Fatalf("even a stalled watchdog report must finish before the stop deadline (%v)", client.StopTimeout)
	}
}

// Rust pauses its clock and advances it by the stop deadline; here the whole
// deadline passes on the real clock. A synctest bubble cannot stand in for
// it, because its clock stands still while a goroutine waits on a socket.
func TestManagementStopIsBoundedWhenTheDaemonNeverAcknowledges(t *testing.T) {
	listener, metadata := protocolTestListener(t, "test-token")
	metadata.Pid = 1
	inner, err := client.DaemonClientConnect(t.Context(), metadata)
	if err != nil {
		t.Fatal(err)
	}
	management := client.NewManagementClient(inner)
	defer management.Close()
	peer, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	stop := make(chan error, 1)
	go func() { stop <- management.Stop(t.Context()) }()
	request, err := client.ReadFrame[client.RequestEnvelope](peer)
	if err != nil {
		t.Fatal(err)
	}
	if _, isStop := request.Action.(client.DaemonActionStop); !isStop {
		t.Fatalf("action = %#v, want a stop", request.Action)
	}
	err = <-stop
	if err == nil || !strings.Contains(err.Error(), "did not acknowledge") {
		t.Fatalf("stop error = %v, want one saying the daemon did not acknowledge", err)
	}
}

func TestDaemonRejectsARequestWithTheWrongOwnerToken(t *testing.T) {
	state := testRuntimeState(t)
	listener, metadata := protocolTestListener(t, "right-token")
	server := protocolTestServe(listener, metadata, state, newCancellationToken(context.Background()))
	stream, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	if err := client.WriteFrame(stream, client.RequestEnvelope{
		ProtocolVersion: client.ProtocolVersion,
		RequestID:       42,
		Token:           "wrong-token",
		Action:          client.DaemonActionPing{},
	}); err != nil {
		t.Fatal(err)
	}
	response, err := client.ReadFrame[client.ResponseEnvelope](stream)
	if err != nil {
		t.Fatal(err)
	}
	if response.RequestID != 42 {
		t.Fatalf("request id = %d, want 42", response.RequestID)
	}
	if response.Result.Err == nil || *response.Result.Err != "daemon authentication failed" {
		t.Fatalf("result = %+v, want the authentication refusal", response.Result)
	}
	_ = stream.Close()
	if err := <-server; err != nil {
		t.Fatalf("serve the client: %v", err)
	}
}

func TestTheDaemonRejectsAClientOneProtocolBehindBeforeDispatch(t *testing.T) {
	state := testRuntimeState(t)
	listener, metadata := protocolTestListener(t, "right-token")
	server := protocolTestServe(listener, metadata, state, newCancellationToken(context.Background()))
	stream, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	if err := client.WriteFrame(stream, client.RequestEnvelope{
		ProtocolVersion: client.ProtocolVersion - 1,
		RequestID:       43,
		Token:           metadata.Token,
		Action:          client.DaemonActionIdentity{},
	}); err != nil {
		t.Fatal(err)
	}
	response, err := client.ReadFrame[client.ResponseEnvelope](stream)
	if err != nil {
		t.Fatal(err)
	}
	if response.RequestID != 43 {
		t.Fatalf("request id = %d, want 43", response.RequestID)
	}
	want := "incompatible daemon protocol " + uintText(client.ProtocolVersion-1) + "; expected " + uintText(client.ProtocolVersion)
	if response.Result.Err == nil || !strings.Contains(*response.Result.Err, want) {
		t.Fatalf("result = %+v, want a refusal containing %q", response.Result, want)
	}
	_ = stream.Close()
	if err := <-server; err != nil {
		t.Fatalf("serve the client: %v", err)
	}
}

func uintText(value uint32) string { return strconv.FormatUint(uint64(value), 10) }

// Pins the frozen management subset to its literal protocol-3 wire form.
// If this test fails, the change breaks cross-version daemon management;
// version the new behavior some other way.
func TestManagementWireShapesStayFrozenAcrossProtocolVersions(t *testing.T) {
	for _, entry := range []struct {
		action   client.DaemonAction
		expected string
	}{
		{client.DaemonActionPing{}, `{"action": "ping"}`},
		{client.DaemonActionStatus{}, `{"action": "status"}`},
		{client.DaemonActionStop{}, `{"action": "stop"}`},
	} {
		request := client.RequestEnvelope{ProtocolVersion: 3, RequestID: 7, Token: "tok", Action: entry.action}
		encoded, err := json.Marshal(request)
		if err != nil {
			t.Fatal(err)
		}
		var got, want any
		if err := json.Unmarshal(encoded, &got); err != nil {
			t.Fatal(err)
		}
		expected := `{"protocol_version": 3, "request_id": 7, "token": "tok", "action": ` + entry.expected + `}`
		if err := json.Unmarshal([]byte(expected), &want); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%T encodes as %s, want %s", entry.action, encoded, expected)
		}
	}

	var response client.ResponseEnvelope
	if err := json.Unmarshal([]byte(`{
		"protocol_version": 3,
		"request_id": 7,
		"result": {"Ok": {"reply": "status", "value": {
			"pid": 4242,
			"started_at": "2026-09-01T07:48:14Z",
			"build_version": "0.3.1",
			"attached_clients": 1,
			"phone_status": {"state": "disabled"}
		}}}
	}`), &response); err != nil {
		t.Fatal(err)
	}
	status, ok := response.Result.Ok.(client.DaemonReplyStatus)
	if !ok {
		t.Fatalf("unexpected reply %#v", response.Result)
	}
	if status.Status.Pid != 4242 || status.Status.BuildVersion != "0.3.1" {
		t.Fatalf("status = %+v", status.Status)
	}
}

func TestDaemonServesManagementActionsForAnyProtocolVersion(t *testing.T) {
	// 3 is an older shipped client; 5 stands in for a future one. Both
	// directions must stay manageable.
	for _, version := range []uint32{3, 5} {
		state := testRuntimeState(t)
		listener, metadata := protocolTestListener(t, "right-token")
		server := protocolTestServe(listener, metadata, state, newCancellationToken(context.Background()))
		stream, err := net.Dial("tcp", listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		if err := client.WriteFrame(stream, client.RequestEnvelope{
			ProtocolVersion: version,
			RequestID:       44,
			Token:           "right-token",
			Action:          client.DaemonActionStatus{},
		}); err != nil {
			t.Fatal(err)
		}
		response, err := client.ReadFrame[client.ResponseEnvelope](stream)
		if err != nil {
			t.Fatal(err)
		}
		if response.ProtocolVersion != version {
			t.Fatalf("reply protocol = %d, want %d: the reply must use the caller's dialect", response.ProtocolVersion, version)
		}
		if response.RequestID != 44 {
			t.Fatalf("request id = %d, want 44", response.RequestID)
		}
		status, ok := response.Result.Ok.(client.DaemonReplyStatus)
		if !ok {
			t.Fatalf("unexpected reply %#v", response.Result)
		}
		if status.Status.BuildVersion != "test" {
			t.Fatalf("build version = %q, want test", status.Status.BuildVersion)
		}
		_ = stream.Close()
		if err := <-server; err != nil {
			t.Fatalf("serve the client: %v", err)
		}
	}
}

// protocolTranscript is one released daemon protocol version: the exact
// frame bodies that version's daemon replies with, as raw JSON so the fixture
// cannot drift along with this build's types.
type protocolTranscript struct {
	protocolVersion uint32
	daemonBuild     string
	responses       [2]string
}

// One transcript per released daemon protocol version, transcribed from
// the release tags (v0.3.x speaks 3, v0.4.x speaks 4; v0.1/v0.2 predate
// the daemon). When `PROTOCOL_VERSION` bumps, add the new version here —
// the frozen management subset means the entry differs only in its
// version number and build string. Do not edit existing entries: they are
// what shipped.
var releasedProtocolTranscripts = []protocolTranscript{
	{3, "0.3.1",
		[2]string{
			`{"protocol_version":3,"request_id":1,"result":{"Ok":{"reply":"status","value":{"pid":4242,"started_at":"2026-09-01T07:48:14Z","build_version":"0.3.1","attached_clients":1,"phone_status":{"state":"ready","viewer_url":"https://example.test:1","viewer_code":"690451","qr_login_url":null,"fallback_reason":null}}}}}`,
			`{"protocol_version":3,"request_id":2,"result":{"Ok":{"reply":"done"}}}`,
		}},
	{4, "0.4.1",
		[2]string{
			`{"protocol_version":4,"request_id":1,"result":{"Ok":{"reply":"status","value":{"pid":4242,"started_at":"2026-09-01T07:48:14Z","build_version":"0.4.1","attached_clients":1,"phone_status":{"state":"disabled"}}}}}`,
			`{"protocol_version":4,"request_id":2,"result":{"Ok":{"reply":"done"}}}`,
		}},
	{11, "2.1.0",
		[2]string{
			`{"protocol_version":11,"request_id":1,"result":{"Ok":{"reply":"status","value":{"pid":4242,"started_at":"2026-09-01T07:48:14Z","build_version":"2.1.0","attached_clients":1,"phone_status":{"state":"disabled"}}}}}`,
			`{"protocol_version":11,"request_id":2,"result":{"Ok":{"reply":"done"}}}`,
		}},
	{14, "2.1.4",
		[2]string{
			`{"protocol_version":14,"request_id":1,"result":{"Ok":{"reply":"status","value":{"pid":4242,"started_at":"2026-09-01T07:48:14Z","build_version":"2.1.4","attached_clients":1,"phone_status":{"state":"disabled"}}}}}`,
			`{"protocol_version":14,"request_id":2,"result":{"Ok":{"reply":"done"}}}`,
		}},
	{15, "2.2.0",
		[2]string{
			`{"protocol_version":15,"request_id":1,"result":{"Ok":{"reply":"status","value":{"pid":4242,"started_at":"2026-09-01T07:48:14Z","build_version":"2.2.0","attached_clients":1,"phone_status":{"state":"disabled"}}}}}`,
			`{"protocol_version":15,"request_id":2,"result":{"Ok":{"reply":"done"}}}`,
		}},
	{16, "2.4.0",
		[2]string{
			`{"protocol_version":16,"request_id":1,"result":{"Ok":{"reply":"status","value":{"pid":4242,"started_at":"2026-09-01T07:48:14Z","build_version":"2.4.0","attached_clients":1,"phone_status":{"state":"disabled"}}}}}`,
			`{"protocol_version":16,"request_id":2,"result":{"Ok":{"reply":"done"}}}`,
		}},
	{47, "2.24.0",
		[2]string{
			`{"protocol_version":47,"request_id":1,"result":{"Ok":{"reply":"status","value":{"pid":4242,"started_at":"2026-09-30T16:21:00Z","build_version":"2.24.0","attached_clients":1,"phone_status":{"state":"disabled"}}}}}`,
			`{"protocol_version":47,"request_id":2,"result":{"Ok":{"reply":"done"}}}`,
		}},
	{48, "2.24.0",
		[2]string{
			`{"protocol_version":48,"request_id":1,"result":{"Ok":{"reply":"status","value":{"pid":4242,"started_at":"2026-09-30T16:21:00Z","build_version":"2.24.0","attached_clients":1,"phone_status":{"state":"disabled"}}}}}`,
			`{"protocol_version":48,"request_id":2,"result":{"Ok":{"reply":"done"}}}`,
		}},
	{49, "2.24.0",
		[2]string{
			`{"protocol_version":49,"request_id":1,"result":{"Ok":{"reply":"status","value":{"pid":4242,"started_at":"2026-09-30T16:21:00Z","build_version":"2.24.0","attached_clients":1,"phone_status":{"state":"disabled"}}}}}`,
			`{"protocol_version":49,"request_id":2,"result":{"Ok":{"reply":"done"}}}`,
		}},
	{56, "2.34.0",
		[2]string{
			`{"protocol_version":56,"request_id":1,"result":{"Ok":{"reply":"status","value":{"pid":4242,"started_at":"2026-10-08T00:00:00Z","build_version":"2.34.0","attached_clients":1,"phone_status":{"state":"disabled"}}}}}`,
			`{"protocol_version":56,"request_id":2,"result":{"Ok":{"reply":"done"}}}`,
		}},
	{61, "2.55.0",
		[2]string{
			`{"protocol_version":61,"request_id":1,"result":{"Ok":{"reply":"status","value":{"pid":4242,"started_at":"2026-10-23T00:00:00Z","build_version":"2.55.0","attached_clients":1,"phone_status":{"state":"disabled"}}}}}`,
			`{"protocol_version":61,"request_id":2,"result":{"Ok":{"reply":"done"}}}`,
		}},
	{62, "2.55.0",
		[2]string{
			`{"protocol_version":62,"request_id":1,"result":{"Ok":{"reply":"status","value":{"pid":4242,"started_at":"2026-10-25T00:00:00Z","build_version":"2.55.0","attached_clients":1,"phone_status":{"state":"disabled"}}}}}`,
			`{"protocol_version":62,"request_id":2,"result":{"Ok":{"reply":"done"}}}`,
		}},
	{63, "2.58.0",
		[2]string{
			`{"protocol_version":63,"request_id":1,"result":{"Ok":{"reply":"status","value":{"pid":4242,"started_at":"2026-10-27T00:00:00Z","build_version":"2.58.0","attached_clients":1,"phone_status":{"state":"disabled"}}}}}`,
			`{"protocol_version":63,"request_id":2,"result":{"Ok":{"reply":"done"}}}`,
		}},
	{64, "2.59.1",
		[2]string{
			`{"protocol_version":64,"request_id":1,"result":{"Ok":{"reply":"status","value":{"pid":4242,"started_at":"2026-10-27T00:00:00Z","build_version":"2.59.1","attached_clients":1,"phone_status":{"state":"disabled"}}}}}`,
			`{"protocol_version":64,"request_id":2,"result":{"Ok":{"reply":"done"}}}`,
		}},
	{65, "2.59.1",
		[2]string{
			`{"protocol_version":65,"request_id":1,"result":{"Ok":{"reply":"status","value":{"pid":4242,"started_at":"2026-10-27T00:00:00Z","build_version":"2.59.1","attached_clients":1,"phone_status":{"state":"disabled"}}}}}`,
			`{"protocol_version":65,"request_id":2,"result":{"Ok":{"reply":"done"}}}`,
		}},
	{123, "2.74.0",
		[2]string{
			`{"protocol_version":123,"request_id":1,"result":{"Ok":{"reply":"status","value":{"pid":4242,"started_at":"2026-10-27T00:00:00Z","build_version":"2.74.0","attached_clients":1,"phone_status":{"state":"disabled"}}}}}`,
			`{"protocol_version":123,"request_id":2,"result":{"Ok":{"reply":"done"}}}`,
		}},
	{134, "3.5.0",
		[2]string{
			`{"protocol_version":134,"request_id":1,"result":{"Ok":{"reply":"status","value":{"pid":4242,"started_at":"2026-12-14T00:00:00Z","build_version":"3.5.0","attached_clients":1,"phone_status":{"state":"disabled"}}}}}`,
			`{"protocol_version":134,"request_id":2,"result":{"Ok":{"reply":"done"}}}`,
		}},
}

func TestManagementClientTalksToEveryReleasedProtocolVersion(t *testing.T) {
	requests := func(version uint32) [2]string {
		return [2]string{
			`{"protocol_version": ` + uintText(version) + `, "request_id": 1, "token": "tok", "action": {"action": "status"}}`,
			`{"protocol_version": ` + uintText(version) + `, "request_id": 2, "token": "tok", "action": {"action": "stop"}}`,
		}
	}
	for _, transcript := range releasedProtocolTranscripts {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		address := netip.MustParseAddrPort(listener.Addr().String())
		expectedRequests := requests(transcript.protocolVersion)
		server := make(chan error, 1)
		go func() {
			defer listener.Close()
			stream, err := listener.Accept()
			if err != nil {
				server <- err
				return
			}
			defer stream.Close()
			for index, response := range transcript.responses {
				request, err := client.ReadFrame[any](stream)
				if err != nil {
					server <- err
					return
				}
				var expected any
				if err := json.Unmarshal([]byte(expectedRequests[index]), &expected); err != nil {
					server <- err
					return
				}
				if !reflect.DeepEqual(request, expected) {
					server <- errors.New("protocol " + uintText(transcript.protocolVersion) + " daemon would reject this frame: " + expectedRequests[index])
					return
				}
				frame := binary.BigEndian.AppendUint32(nil, uint32(len(response)))
				if _, err := stream.Write(append(frame, response...)); err != nil {
					server <- err
					return
				}
			}
			server <- nil
		}()
		metadata := client.DaemonMetadata{
			ProtocolVersion: transcript.protocolVersion,
			Pid:             4242,
			Address:         address,
			Token:           "tok",
			StartedAt:       "2026-09-01T07:48:14Z",
			BuildVersion:    transcript.daemonBuild,
			InstanceID:      "",
			Placement:       client.DaemonPlacement{Kind: client.DaemonPlacementKindHost},
		}
		inner, err := client.DaemonClientConnect(t.Context(), metadata)
		if err != nil {
			t.Fatal(err)
		}
		management := client.NewManagementClient(inner)
		status, err := management.Status(t.Context())
		if err != nil {
			t.Fatalf("protocol %d status: %v", transcript.protocolVersion, err)
		}
		if status.BuildVersion != transcript.daemonBuild {
			t.Fatalf("protocol %d build = %q, want %q", transcript.protocolVersion, status.BuildVersion, transcript.daemonBuild)
		}
		if status.AttachedClients != 1 {
			t.Fatalf("protocol %d attached clients = %d, want 1", transcript.protocolVersion, status.AttachedClients)
		}
		if got := management.ProtocolVersion(); got != transcript.protocolVersion {
			t.Fatalf("protocol version = %d, want %d", got, transcript.protocolVersion)
		}
		if err := management.Stop(t.Context()); err != nil {
			t.Fatalf("protocol %d stop: %v", transcript.protocolVersion, err)
		}
		if err := <-server; err != nil {
			t.Fatalf("protocol %d: %v", transcript.protocolVersion, err)
		}
		management.Close()
	}
}

func TestLifecycleRetryWaitsForCancelledOperationThenStarts(t *testing.T) {
	// Admission reads the session's durable restart intent.
	if !startupPromptTestStore(t) {
		return
	}
	state := testRuntimeState(t)
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
	defer cancel()
	control := NewLifecycleControl()
	release := make(chan struct{}, 1)
	started := make(chan struct{})
	first, err := state.startOrJoinLifecycleControlled(ctx, "session-1", lifecycleKindSuspend, nil, nil, &control,
		func(_ context.Context, _ *RuntimeState, _ string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
			close(started)
			<-release
			return nil, errors.New("original cancelled")
		})
	if err != nil {
		t.Fatal(err)
	}
	<-started
	if !control.RequestCancel("test") {
		t.Fatal("the running lifecycle did not accept the cancellation")
	}
	type started2 struct {
		watch lifecycleWatch
		err   error
	}
	retried := make(chan started2, 1)
	go func() {
		watch, err := state.startOrJoinLifecycle(ctx, "session-1", lifecycleKindSuspend,
			func(_ context.Context, _ *RuntimeState, _ string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
				return daemonLifecycleResultDone{}, nil
			})
		retried <- started2{watch, err}
	}()
	// Rust polls the retry once and sees it pending.
	select {
	case <-retried:
		t.Fatal("the retry was admitted while the cancelled operation still ran")
	case <-time.After(200 * time.Millisecond):
	}
	notifyPermit(release)
	if _, err := runtimeStateWaitLifecycleResult(ctx, first); err == nil {
		t.Fatal("the cancelled operation reported success")
	}
	retry := <-retried
	if retry.err != nil {
		t.Fatalf("start the retry: %v", retry.err)
	}
	result, err := runtimeStateWaitLifecycleResult(ctx, retry.watch)
	if err != nil {
		t.Fatalf("the retry failed: %v", err)
	}
	if _, done := result.(daemonLifecycleResultDone); !done {
		t.Fatalf("the retry finished with %#v, want done", result)
	}
}

// Hard-won: 848b4781f: direct CLI removal saved config before failing without the daemon database writer.
func TestRemoveProjectHTTPRemovesMissingDirectoryFromConfigAndRuntimeFeed(t *testing.T) {
	const child = "MJ_TEST_REMOVE_MISSING_PROJECT_RPC"
	if os.Getenv(child) == "" {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
			Env(child, "1").
			IsolatedStore(t.TempDir()))
		return
	}

	writer := store.InstallIsolatedTestWriter()
	missing := filepath.Join(os.Getenv("MJ_DATA_DIR"), "missing-project-checkout")
	if _, err := os.Stat(missing); err == nil {
		t.Fatalf("%s exists", missing)
	}
	const bundleID = "missingpath"
	bundle := core.ProjectBundle{
		PrimaryRepo: bundleID,
		Repositories: []core.ProjectRepository{{
			ID:           bundleID,
			Github:       nil,
			Local:        &missing,
			Destination:  bundleID,
			GitRef:       nil,
			MbxNamespace: nil,
		}},
	}
	if _, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		config.Bundles[bundleID] = bundle
		return struct{}{}, config.Validate()
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreCatalogProject(bundleID, &core.ProjectBundleSnapshot{
		Bundle:           bundle,
		Identities:       map[string]core.RepositoryIdentity{bundleID: core.RepositoryIdentityLocal{Root: missing}},
		NetworkSources:   map[string]core.NetworkGitSource{},
		PlainDirectories: nil,
	}, true); err != nil {
		t.Fatal(err)
	}

	if err := writer.Shutdown(); err != nil {
		t.Fatal(err)
	}
	_, err := controller.RemoveBundle(bundleID)
	if err == nil || !strings.Contains(errorChainText(err), "database writer is not available") {
		t.Fatalf("unexpected removal failure: %v", err)
	}
	config, err := core.ConfigLoad()
	if err != nil {
		t.Fatal(err)
	}
	if _, kept := config.Bundles[bundleID]; !kept {
		t.Fatal("a removal that failed dropped the bundle from the configuration")
	}
	installIsolatedWriter(t)

	state := testRuntimeStateLoadingTheStore(t)
	var replica wiretypes.RuntimeReplica
	feedApply(t, &replica, feedMustChanges(t, state, nil, false))
	if _, listed := replica.Projection.Metadata.Config.Get().Bundles[bundleID]; !listed {
		t.Fatal("the runtime feed does not list the project")
	}

	api := startTestHTTPAPI(t, state)
	if err := api.HTTP.RemoveProject(t.Context(), bundleID); err != nil {
		t.Fatalf("remove the project: %v", err)
	}
	api.Stop(t)

	feedApply(t, &replica, feedMustChanges(t, state, feedCursor(&replica), false))
	if _, listed := replica.Projection.Metadata.Config.Get().Bundles[bundleID]; listed {
		t.Fatal("the runtime feed still lists the removed project")
	}
	config, err = core.ConfigLoad()
	if err != nil {
		t.Fatal(err)
	}
	if _, kept := config.Bundles[bundleID]; kept {
		t.Fatal("the configuration still has the removed project")
	}
	catalog, err := store.ReadProjectCatalog()
	if err != nil {
		t.Fatal(err)
	}
	for _, project := range catalog.Projects {
		if project.BundleID == bundleID {
			t.Fatal("the project catalog still has the removed project")
		}
	}
}

// forwardedListener is a listener behind a container engine's published port:
// its connections are real, and each reports the engine's address as its peer.
type forwardedListener struct {
	net.Listener
	peer net.Addr
}

type forwardedConn struct {
	net.Conn
	peer net.Addr
}

func (l forwardedListener) Accept() (net.Conn, error) {
	connection, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return forwardedConn{Conn: connection, peer: l.peer}, nil
}

func (c forwardedConn) RemoteAddr() net.Addr { return c.peer }

// Hard-won: #2586: a daemon in a container refused its own client, whose connections the engine forwards from a non-loopback address.
func TestOnlyADaemonAnEngineRunsServesNonLoopbackPeersAndStillRequiresTheToken(t *testing.T) {
	if !isolatedTestStore(t, "mj_daemon::daemon::serve::tests") {
		return
	}
	const refused = "connection closed"
	const unauthenticated = "daemon authentication failed"
	state := testRuntimeState(t)
	for _, test := range []struct {
		name string
		// container and runtime are what the launcher puts in the daemon's
		// environment.
		container, runtime string
		peer               string
		token              string
		want               string
	}{
		{"host, loopback", "", "", "127.0.0.1", "right-token", ""},
		{"host, IPv6 loopback", "", "", "::1", "right-token", ""},
		{"host, slirp4netns", "", "", "10.0.2.100", "right-token", refused},
		{"host, Docker bridge", "", "", "172.17.0.1", "right-token", refused},
		{"host, IPv6", "", "", "fd00::1", "right-token", refused},
		{"host with a stray runtime", "", "docker", "172.17.0.1", "right-token", refused},
		{"Podman, pasta", "mj-daemon-test", "podman", "127.0.0.1", "right-token", ""},
		{"Podman, slirp4netns", "mj-daemon-test", "podman", "10.0.2.100", "right-token", ""},
		{"Docker, bridge", "mj-daemon-test", "docker", "172.17.0.1", "right-token", ""},
		{"Docker, neighbour without the token", "mj-daemon-test", "docker", "172.17.0.3", "", unauthenticated},
		{"Docker, neighbour with a wrong token", "mj-daemon-test", "docker", "172.17.0.3", "wrong-token", unauthenticated},
		{"Kubernetes pod, loopback", "mjolnir-daemon-0", "", "127.0.0.1", "right-token", ""},
		{"Kubernetes pod, another pod", "mjolnir-daemon-0", "", "10.244.0.7", "right-token", refused},
		{"unknown engine, loopback", "mj-daemon-test", "containerd", "127.0.0.1", "right-token", ""},
		{"unknown engine, forwarded", "mj-daemon-test", "containerd", "172.17.0.1", "right-token", refused},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv(client.DaemonContainerEnv, test.container)
			t.Setenv(client.DaemonContainerRuntimeEnv, test.runtime)
			listener, metadata := protocolTestListener(t, "right-token")
			metadata.Placement = placement()
			cancellation := newCancellationToken(context.Background())
			defer cancelToken(cancellation)
			stopped := make(chan struct{})
			accepted := make(chan error, 1)
			var clients sync.WaitGroup
			go func() {
				forwarded := forwardedListener{Listener: listener, peer: &net.TCPAddr{IP: net.ParseIP(test.peer), Port: 34162}}
				accepted <- acceptClients(forwarded, metadata.Placement, stopped, func(connection net.Conn) {
					clients.Go(func() {
						_ = serveClient(context.Background(), connection, metadata, state, cancellation)
					})
				})
			}()

			stream, err := net.DialTimeout("tcp", listener.Addr().String(), 5*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			if err := stream.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
				t.Fatal(err)
			}
			// Ping is in the management subset, which is served whatever the
			// protocol version: the token is its only check. A refused
			// connection can fail the write or the read.
			err = client.WriteFrame(stream, client.RequestEnvelope{
				ProtocolVersion: client.ProtocolVersion,
				RequestID:       1,
				Token:           test.token,
				Action:          client.DaemonActionPing{},
			})
			var response client.ResponseEnvelope
			if err == nil {
				response, err = client.ReadFrame[client.ResponseEnvelope](stream)
			}
			got := ""
			switch {
			case errors.Is(err, os.ErrDeadlineExceeded):
				t.Fatal("the daemon neither answered nor closed the connection")
			case err != nil:
				got = refused
			case response.Result.Err != nil:
				got = *response.Result.Err
			}
			if got != test.want {
				t.Errorf("answer = %q, want %q", got, test.want)
			}
			_ = stream.Close()

			close(stopped)
			if err := listener.(*net.TCPListener).SetDeadline(time.Now()); err != nil {
				t.Fatal(err)
			}
			if err := <-accepted; err != nil {
				t.Errorf("accept loop: %v", err)
			}
			clients.Wait()
		})
	}
}

// Another container on the daemon's network can connect without the token. Its
// connection must end on its own, while a client that has sent the token stays
// connected however long it is idle (#2606).
func TestDaemonGivesAPeerLimitedTimeToSendTheToken(t *testing.T) {
	if !isolatedTestStore(t, "mj_daemon::daemon::serve::tests") {
		return
	}
	state := testRuntimeState(t)
	metadata := testMetadata(netip.MustParseAddrPort("127.0.0.1:1"))
	metadata.Token = "right-token"
	proof := client.DaemonActionProveIdentity{Nonce: strings.Repeat("ab", 32)}
	exchange := func(t *testing.T, stream net.Conn, token string, action client.DaemonAction) client.ResponseEnvelope {
		t.Helper()
		if err := client.WriteFrame(stream, client.RequestEnvelope{
			ProtocolVersion: client.ProtocolVersion,
			RequestID:       1,
			Token:           token,
			Action:          action,
		}); err != nil {
			t.Fatal(err)
		}
		response, err := client.ReadFrame[client.ResponseEnvelope](stream)
		if err != nil {
			t.Fatal(err)
		}
		return response
	}
	for _, test := range []struct {
		name string
		// before runs for less than the time limit.
		before func(t *testing.T, stream net.Conn)
		stays  bool
	}{
		{name: "silent", before: func(*testing.T, net.Conn) {}},
		{name: "part of a request", before: func(t *testing.T, stream net.Conn) {
			if _, err := stream.Write([]byte{0, 0, 0, 100, '{'}); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "wrong token", before: func(t *testing.T, stream net.Conn) {
			if response := exchange(t, stream, "wrong", client.DaemonActionPing{}); response.Result.Err == nil {
				t.Fatal("the daemon accepted a wrong token")
			}
		}},
		{name: "one identity proof after another", before: func(t *testing.T, stream net.Conn) {
			for range 4 {
				exchange(t, stream, "", proof)
				time.Sleep(time.Second)
			}
		}},
		{name: "token", stays: true, before: func(t *testing.T, stream net.Conn) {
			exchange(t, stream, "right-token", client.DaemonActionPing{})
		}},
		// What a client behind an SSH tunnel does, over a slow link.
		{name: "identity proof and then the token", stays: true, before: func(t *testing.T, stream net.Conn) {
			time.Sleep(2 * time.Second)
			exchange(t, stream, "", proof)
			time.Sleep(2 * time.Second)
			exchange(t, stream, "right-token", client.DaemonActionPing{})
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				stream, theirs := net.Pipe()
				defer stream.Close()
				served := make(chan error, 1)
				began := time.Now()
				go func() {
					served <- serveClient(context.Background(), theirs, metadata, state, newCancellationToken(context.Background()))
				}()
				test.before(t, stream)
				if test.stays {
					time.Sleep(24 * time.Hour)
					if _, pong := exchange(t, stream, "right-token", client.DaemonActionPing{}).Result.Ok.(client.DaemonReplyPong); !pong {
						t.Error("the daemon did not answer after a day without requests")
					}
					_ = stream.Close()
					if err := <-served; err != nil {
						t.Errorf("serving ended with %v", err)
					}
					return
				}
				if err := <-served; !errors.Is(err, os.ErrDeadlineExceeded) {
					t.Errorf("serving ended with %v, want a passed deadline", err)
				}
				if held := time.Since(began); held != core.AuthHandshakeTimeout {
					t.Errorf("the daemon closed the connection after %v, want %v", held, core.AuthHandshakeTimeout)
				}
			})
		})
	}
}

// The body of a request is buffered before its token is checked, so a peer
// without the token must not decide how much memory that takes. The token
// itself can be of any length: a person writes it for the Kubernetes manifest.
func TestDaemonRefusesAnOversizedRequestWithoutWaitingForItsBody(t *testing.T) {
	if !isolatedTestStore(t, "mj_daemon::daemon::serve::tests") {
		return
	}
	state := testRuntimeState(t)
	for name, token := range map[string]string{
		"short token": "right-token",
		// Longer than 4 KiB, and JSON writes each byte as six.
		"long token that JSON escapes": strings.Repeat("\x01", 5000),
	} {
		t.Run(name, func(t *testing.T) {
			listener, metadata := protocolTestListener(t, token)
			cancellation := newCancellationToken(context.Background())
			defer cancelToken(cancellation)
			served := protocolTestServe(listener, metadata, state, cancellation)
			stream, err := net.DialTimeout("tcp", listener.Addr().String(), 5*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer stream.Close()
			if err := stream.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
				t.Fatal(err)
			}

			// The client's own request fits, and so does the largest one the
			// limit allows.
			request := client.RequestEnvelope{
				ProtocolVersion: client.ProtocolVersion,
				RequestID:       1,
				Token:           token,
				Action:          client.DaemonActionPing{},
			}
			encoded, err := marshalFrameBody(request)
			if err != nil {
				t.Fatal(err)
			}
			limit := client.MaxRequestFrameBytes(token)
			padding := strings.Repeat(" ", int(limit)-len(encoded))
			for _, write := range []func() error{
				func() error { return client.WriteFrame(stream, request) },
				func() error { return client.WriteEncodedFrame(stream, append(encoded, padding...)) },
			} {
				if err := write(); err != nil {
					t.Fatal(err)
				}
				response, err := client.ReadFrame[client.ResponseEnvelope](stream)
				if err != nil {
					t.Fatal(err)
				}
				if _, pong := response.Result.Ok.(client.DaemonReplyPong); !pong {
					t.Fatalf("ping result = %+v, want Pong", response.Result)
				}
			}

			// One byte more is refused from its length alone: the body never
			// comes.
			if err := binary.Write(stream, binary.BigEndian, limit+1); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-served:
				if err == nil || !strings.Contains(err.Error(), "daemon frame exceeds") {
					t.Fatalf("serving ended with %v, want the frame limit", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the daemon waited for the body of an oversized request")
			}
		})
	}
}

// acceptScript is a listener whose Accept is a function.
type acceptScript struct {
	net.Listener
	accept func() (net.Conn, error)
}

func (l acceptScript) Accept() (net.Conn, error) { return l.accept() }

func acceptError(cause error) error {
	return &net.OpError{Op: "accept", Net: "tcp", Err: os.NewSyscallError("accept4", cause)}
}

// Idle connections can use up the daemon's file descriptors. That ended the
// daemon, because any accept error does.
func TestAcceptingClientsResumesAfterFileDescriptorsRunOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		loopback := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 34162}
		results := []error{
			acceptError(syscall.EMFILE), acceptError(syscall.ENFILE), acceptError(syscall.EMFILE), nil,
			acceptError(syscall.EMFILE), nil,
			acceptError(syscall.EINVAL),
		}
		next := 0
		began := time.Now()
		var servedAt []time.Duration
		err := acceptClients(acceptScript{accept: func() (net.Conn, error) {
			result := results[next]
			next++
			if result != nil {
				return nil, result
			}
			ours, theirs := net.Pipe()
			t.Cleanup(func() { _ = ours.Close(); _ = theirs.Close() })
			return forwardedConn{Conn: ours, peer: loopback}, nil
		}}, client.DaemonPlacement{Kind: client.DaemonPlacementKindHost}, make(chan struct{}), func(net.Conn) {
			servedAt = append(servedAt, time.Since(began))
		})
		// 5, 10 and 20 ms, and then 5 ms again: an accepted client ends the
		// episode.
		if want := []time.Duration{35 * time.Millisecond, 40 * time.Millisecond}; !slices.Equal(servedAt, want) {
			t.Errorf("clients were served after %v, want %v", servedAt, want)
		}
		if !errors.Is(err, syscall.EINVAL) || next != len(results) {
			t.Errorf("accepting ended with %v after %d results, want EINVAL after %d", err, next, len(results))
		}
	})
}

func TestStoppingEndsTheWaitForFileDescriptorsAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		attempts := 0
		stopped := make(chan struct{})
		ended := make(chan error, 1)
		go func() {
			ended <- acceptClients(acceptScript{accept: func() (net.Conn, error) {
				attempts++
				return nil, acceptError(syscall.EMFILE)
			}}, client.DaemonPlacement{Kind: client.DaemonPlacementKindHost}, stopped, func(net.Conn) {
				t.Error("a client was served")
			})
		}()
		// Long enough for the delay to have reached its one-second cap.
		time.Sleep(10*time.Second + 500*time.Millisecond)
		synctest.Wait()
		before := attempts
		if before > 20 {
			t.Errorf("%d attempts in ten seconds: accepting does not back off", before)
		}
		stoppedAt := time.Now()
		close(stopped)
		if err := <-ended; err != nil {
			t.Errorf("accepting ended with %v", err)
		}
		if waited := time.Since(stoppedAt); waited != 0 || attempts != before {
			t.Errorf("accepting ended %v after the stop, with %d more attempts", waited, attempts-before)
		}
	})
}
