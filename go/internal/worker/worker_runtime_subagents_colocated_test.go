// Port of the colocated_lifecycle_tests module of
// mj-worker/src/worker_runtime/subagents.rs.
//
// Real-time integration tests for the colocated lifecycle. Every side here
// is the production implementation over real Unix sockets: two relay cells,
// two SubagentEndpoints, two control.sock servers, and the staged
// peer.json/ownership.json identities. The daemon side is driven through its
// own protocol entry points, not a mock, so the test proves the pieces agree
// rather than that a stub was called.

//go:build unix

package worker

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func colocatedSendRequest(id, target, text string) core.SubagentToolRequest {
	return core.SubagentToolRequest{
		RequestID:   id,
		CreatedAtMs: 1,
		Action:      core.SubagentToolActionSendMessage{ChildSessionID: target, Message: text},
	}
}

func colocatedSpawnRequest(id string) core.SubagentToolRequest {
	return core.SubagentToolRequest{
		RequestID:   id,
		CreatedAtMs: 1,
		Action: core.SubagentToolActionSpawn{
			NoGithubCredentials: false,
			TaskName:            "colocated-probe",
			Instructions:        "do the work",
			TaskType:            core.SubagentTaskTypeStraightforward,
			WorkingDirectory:    "",
			Files:               []core.FileSourceRanges{},
		},
	}
}

func colocatedReviewRequest(id string) core.SubagentToolRequest {
	return core.SubagentToolRequest{
		RequestID:   id,
		CreatedAtMs: 1,
		Action:      core.SubagentToolActionRequestReview{Paths: []string{}},
	}
}

func colocatedFinishTurn(t *testing.T, relay *RelayCell, commandID string) ReportableLocalFinish {
	t.Helper()
	return RelayWriteValue(relay, func(owner *DurableRelay) ReportableLocalFinish {

		rtMust(owner.RecordCommandCompleted(commandID, core.RelayCommandOutcomePrompt{StopReason: "end_turn"}))
		finish := owner.takeReportableLocalFinish()
		if finish == nil {
			t.Fatal("a clean handback turn reports locally")
		}
		return *finish
	})
}

func colocatedFinishedReports(relay *RelayCell) []core.SubagentFinishedReport {
	return RelayWriteValue(relay, func(owner *DurableRelay) []core.SubagentFinishedReport {

		var reports []core.SubagentFinishedReport
		for _, event := range owner.pendingMailboxEvents() {
			if finished, ok := event.Body.(core.MailboxEventBodySubagentFinished); ok {
				reports = append(reports, core.DeepClone(*finished.Report))
			}
		}
		return reports
	})
}

func colocatedPendingKey(relay *RelayCell, key string) bool {
	return RelayWriteValue(relay, func(owner *DurableRelay) bool {

		return slices.ContainsFunc(owner.pendingMailboxEvents(), func(event core.MailboxEvent) bool { return event.Key == key })
	})
}

func colocatedWaitUntil(t *testing.T, what string, condition func() bool) {
	t.Helper()
	// A hang detector, not a latency assertion: a loaded macOS CI runner
	// runs this whole package's tests in one process.
	deadline := time.Now().Add(15 * time.Second)
	for !condition() {
		if !time.Now().Before(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// colocatedServeRoot serves one worker root's production control.sock
// protocol until the returned abort runs, which also joins every connection.
func colocatedServeRoot(t *testing.T, root string, relay *RelayCell, endpoint *SubagentEndpoint, presence *DaemonPresence) func() {
	t.Helper()
	listener, err := core.BindUnixListener(filepath.Join(root, peerControlSocket))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	wake := newDispatchWakeChannel()
	fatal := make(chan error, 8)
	var served sync.WaitGroup
	stop := context.AfterFunc(ctx, func() { listener.Close() })
	served.Go(func() {
		defer stop()
		for {
			stream, err := listener.AcceptUnix()
			if err != nil {
				return
			}
			served.Go(func() {
				runtime := defaultConnectionRuntime()
				runtime.subagents = endpoint.clone()
				runtime.presence = presence
				// A peer or daemon connection ending is not this test's
				// subject; the caller observes its effects directly.
				_ = serveClientWithMemory(ctx, stream, relay, wake,
					credentialEndpointResult{err: errors.New("no credentials")}, runtime, fatal)
			})
		}
	})
	var once sync.Once
	abort := func() {
		once.Do(func() {
			cancel()
			served.Wait()
		})
	}
	t.Cleanup(abort)
	return abort
}

func colocatedChildTarget(t *testing.T, pair workerPair) peerTarget {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(pair.childRoot, core.WorkerPeerFile))
	if err != nil {
		t.Fatal(err)
	}
	var peer core.WorkerPeerInfo
	if err := json.Unmarshal(body, &peer); err != nil {
		t.Fatal(err)
	}
	return peerTarget{root: pair.childRoot, peer: peer, ownChild: true}
}

func colocatedReturnedEvents(relay *RelayCell) []core.MailboxEvent {
	return RelayWriteValue(relay, func(owner *DurableRelay) []core.MailboxEvent {

		var returned []core.MailboxEvent
		for _, event := range owner.pendingMailboxEvents() {
			if strings.HasPrefix(event.Key, "daemon-returned-") {
				returned = append(returned, event)
			}
		}
		return returned
	})
}

// Milestone 5 scenario 1: a parent and its own borrowed child keep working
// while the daemon is absent, then catch up when it returns.
func TestOfflineColocatedLifecycleReportsLocallyAndRecoversOnDaemonReturn(t *testing.T) {
	pair := newWorkerPair(t, peerTestInstance)
	parentRelay := NewRelayCell(rtMust(DurableRelayOpen(pair.parentRoot, peerTestParentID, "test")))
	childRelay := NewRelayCell(rtMust(DurableRelayOpen(pair.childRoot, peerTestChildID, "test")))
	clock := newPausedClock()
	parentPresence := openDaemonPresenceOn(pair.parentRoot, 80*time.Millisecond, clock)
	childPresence := openDaemonPresenceOn(pair.childRoot, 80*time.Millisecond, clock)
	parent, err := SubagentEndpointOpen(pair.parentRoot)
	if err != nil {
		t.Fatal(err)
	}
	parent.relay = parentRelay
	parent.presence = parentPresence
	child, err := SubagentEndpointOpen(pair.childRoot)
	if err != nil {
		t.Fatal(err)
	}
	worker := core.SubagentKindWorker
	child.relay = childRelay
	child.presence = childPresence
	child.subagentKind = &worker
	child.handbackTool = true
	abortParent := colocatedServeRoot(t, pair.parentRoot, parentRelay, parent, parentPresence)
	abortChild := colocatedServeRoot(t, pair.childRoot, childRelay, child, childPresence)

	// Turn 1: handback is handled locally, and the completed turn's
	// SubagentFinished crosses the real parent control socket.
	localReportStartTurn(t, childRelay, "turn-1-prompt", "do the work")
	reply := localReportCallOnce(t, child, localReportHandbackRequest("report-1", "turn one done"))
	if reply["accepted"] != true {
		t.Fatalf("%v", reply)
	}
	child.spawnLocalFinish(colocatedFinishTurn(t, childRelay, "turn-1-prompt"))
	colocatedWaitUntil(t, "the parent receives Turn 1's finish", func() bool {
		return len(colocatedFinishedReports(parentRelay)) == 1
	})
	reports := colocatedFinishedReports(parentRelay)
	if reports[0].Output == nil || *reports[0].Output != "turn one done" || reports[0].State != "completed" {
		t.Fatalf("report = %+v", reports[0])
	}
	colocatedWaitUntil(t, "the child records the parent's acceptance ordinal", func() bool {
		return RelayWriteValue(childRelay, func(owner *DurableRelay) bool {

			return slices.ContainsFunc(owner.locallyReportedFinishes(), func(receipt core.LocalFinishReceipt) bool {
				return receipt.ParentAcceptedOrdinal != nil
			})
		})
	})

	// Parent -> child message while no daemon drains either queue.
	reply = localReportCallOnce(t, parent, colocatedSendRequest("message-1", peerTestChildID, "keep going"))
	payload := localReportReplyJSON(t, reply)
	if status := payload["status"]; status != "accepted" && status != "queued" {
		t.Fatalf("%v", payload)
	}
	if payload["via"] != "mailbox" {
		t.Fatalf("%v", payload)
	}
	colocatedWaitUntil(t, "the child receives the parent's message", func() bool {
		return colocatedPendingKey(childRelay, "subagent-message-message-1")
	})

	// Turn 2: the child's next completed turn is reported locally too.
	localReportStartTurn(t, childRelay, "turn-2-prompt", "do the work")
	reply = localReportCallOnce(t, child, localReportHandbackRequest("report-2", "turn two done"))
	if reply["accepted"] != true {
		t.Fatalf("%v", reply)
	}
	child.spawnLocalFinish(colocatedFinishTurn(t, childRelay, "turn-2-prompt"))
	colocatedWaitUntil(t, "the parent receives Turn 2's finish", func() bool {
		return len(colocatedFinishedReports(parentRelay)) == 2
	})
	var outputs []string
	for _, report := range colocatedFinishedReports(parentRelay) {
		if report.Output == nil {
			outputs = append(outputs, "<none>")
		} else {
			outputs = append(outputs, *report.Output)
		}
	}
	if !slices.Equal(outputs, []string{"turn one done", "turn two done"}) {
		t.Fatalf("outputs = %q", outputs)
	}

	// Daemon-only calls fail cleanly once the 80 ms grace expires, and leave
	// no ghost requests behind.
	clock.advance(120 * time.Millisecond)
	clock.settle()
	for _, call := range []struct {
		id      string
		request core.SubagentToolRequest
		tool    string
	}{
		{"daemon-list", subagentsTestRequest("daemon-list"), "list_agents"},
		{"daemon-spawn", colocatedSpawnRequest("daemon-spawn"), "spawn_worker"},
		{"daemon-review", colocatedReviewRequest("daemon-review"), "request_review"},
	} {
		reply := localReportCallOnce(t, parent, call.request)
		payload := localReportReplyJSON(t, reply)
		if payload["status"] != "daemon_unavailable" || payload["tool"] != call.tool ||
			payload["accepted"] != false || payload["will_notify_on_return"] != true {
			t.Fatalf("%v", payload)
		}
		if localReportQueued(parent, call.id) {
			t.Fatalf("%s left a ghost request", call.tool)
		}
	}
	history := defaultHistoryEndpoint()
	history.setPresence(parentPresence)
	_, err = history.Query(context.Background(), core.HistoryQuerySearchHistory{
		Query:           "needle",
		Limit:           20,
		ContextMessages: 0,
		MaxChars:        16_000,
	})
	var unavailable *core.HistoryDaemonUnavailable
	if !errors.As(err, &unavailable) {
		t.Fatalf("%v", err)
	}
	if len(history.Requests()) != 0 {
		t.Fatal("no ghost history query")
	}

	// Reconnecting drains both queues and journals exactly one wake that
	// names every deferred tool; the notice file is removed with it.
	noticeFile := filepath.Join(pair.parentRoot, DaemonReturnNoticeFile)
	if !noticeExists(noticeFile) {
		t.Fatal("the incident is armed")
	}
	wake := newDispatchWakeChannel()
	connection := parentPresence.connect()
	daemonQueueResumed(parentPresence, connection.ConnectionID(), true, parentRelay, wake)
	daemonQueueResumed(parentPresence, connection.ConnectionID(), false, parentRelay, wake)
	if noticeExists(noticeFile) {
		t.Fatal("the flushed incident is removed")
	}
	if !subagentsWoken(wake) {
		t.Fatal("the dispatcher was poked")
	}
	returned := colocatedReturnedEvents(parentRelay)
	if len(returned) != 1 {
		t.Fatalf("one coalesced wake, got %d", len(returned))
	}
	plain, ok := returned[0].Body.(core.MailboxEventBodyPlainText)
	if !ok {
		t.Fatal("the return wake is plain text")
	}
	for _, tool := range []string{"list_agents", "spawn_worker", "request_review", "search_history"} {
		if !strings.Contains(plain.Text, tool) {
			t.Fatalf("the wake names %s: %s", tool, plain.Text)
		}
	}

	// A retried daemon-only call now reaches the daemon.
	call := localReportStartCall(t, parent, subagentsTestRequest("retry-list"))
	colocatedWaitUntil(t, "the retried call is queued", func() bool { return localReportQueued(parent, "retry-list") })
	if _, err := parent.Complete(subagentsTestDone("retry-list")); err != nil {
		t.Fatal(err)
	}
	reply = localReportReadReply(t, call)
	localReportServed(t, call)
	if subagentsGet(reply, "result", "request_id") != "retry-list" {
		t.Fatalf("%v", reply)
	}

	abortParent()
	abortChild()
}

// Milestone 5 scenario 2: the daemon claimed a mutating call and then
// vanished. The caller gets the unknown-outcome answer, the request stays
// durable, and the returning daemon completes it with no leaked slot.
func TestAClaimedSpawnRecoversWhenTheDaemonVanishes(t *testing.T) {
	pair := newWorkerPair(t, peerTestInstance)
	relay := NewRelayCell(rtMust(DurableRelayOpen(pair.parentRoot, peerTestParentID, "test")))
	clock := newPausedClock()
	presence := openDaemonPresenceOn(pair.parentRoot, 80*time.Millisecond, clock)
	endpoint, err := SubagentEndpointOpen(pair.parentRoot)
	if err != nil {
		t.Fatal(err)
	}
	endpoint.relay = relay
	endpoint.presence = presence
	if _, err := endpoint.enqueue(colocatedSpawnRequest("claimed-spawn")); err != nil {
		t.Fatal(err)
	}
	if _, err := endpoint.claimRequests([]string{"claimed-spawn"}); err != nil {
		t.Fatal(err)
	}

	clock.advance(120 * time.Millisecond)
	clock.settle()
	reply := localReportCallOnce(t, endpoint, colocatedSpawnRequest("claimed-spawn"))
	payload := localReportReplyJSON(t, reply)
	if payload["status"] != "daemon_unavailable_outcome_unknown" || payload["accepted"] != true || payload["claimed"] != true {
		t.Fatalf("%v", payload)
	}
	func() {
		endpoint.state.mu.Lock()
		defer endpoint.state.mu.Unlock()
		state := &endpoint.state.state
		_, requested := state.requests["claimed-spawn"]
		_, claimed := state.claimedRequests["claimed-spawn"]
		_, answered := state.answeredWithoutAck["claimed-spawn"]
		if !requested || !claimed || !answered {
			t.Fatalf("requested %v, claimed %v, answered %v", requested, claimed, answered)
		}
	}()
	noticeFile := filepath.Join(pair.parentRoot, DaemonReturnNoticeFile)
	notice := readDaemonReturnNotice(t, noticeFile)
	if !slices.Equal(notice.UnknownOutcomeTools, []string{"spawn_worker"}) {
		t.Fatalf("unknown-outcome tools = %q", notice.UnknownOutcomeTools)
	}

	wake := newDispatchWakeChannel()
	connection := presence.connect()
	daemonQueueResumed(presence, connection.ConnectionID(), true, relay, wake)
	if !subagentsWoken(wake) {
		t.Fatal("the dispatcher was poked")
	}
	if noticeExists(noticeFile) {
		t.Fatal("the flushed incident is removed")
	}

	if _, err := endpoint.Complete(subagentsTestDone("claimed-spawn")); err != nil {
		t.Fatal(err)
	}
	if err := endpoint.acknowledgeReplies([]string{"claimed-spawn"}, false); err != nil {
		t.Fatal(err)
	}
	func() {
		endpoint.state.mu.Lock()
		defer endpoint.state.mu.Unlock()
		state := &endpoint.state.state
		_, acknowledged := state.callerAcknowledged["claimed-spawn"]
		if len(state.requests) != 0 || len(state.claimedRequests) != 0 || len(state.answeredWithoutAck) != 0 || !acknowledged {
			t.Fatalf("%+v", *state)
		}
	}()
	if _, err := os.Stat(endpoint.resultPath("claimed-spawn")); err == nil {
		t.Fatal("the receipt retires and leaves no leaked slot")
	}
}

// Milestone 5 scenario 3: a message the daemon queued for a parked child
// must arrive before a peer message may overtake it, even across the two
// routes.
func TestAPeerMessageWaitsForTheDaemonQueuedPredecessor(t *testing.T) {
	pair := newWorkerPair(t, peerTestInstance)
	childRelay := NewRelayCell(rtMust(DurableRelayOpen(pair.childRoot, peerTestChildID, "test")))
	clock := newPausedClock()
	childPresence := openDaemonPresenceOn(pair.childRoot, 80*time.Millisecond, clock)
	child, err := SubagentEndpointOpen(pair.childRoot)
	if err != nil {
		t.Fatal(err)
	}
	worker := core.SubagentKindWorker
	child.relay = childRelay
	child.presence = childPresence
	child.subagentKind = &worker
	abortChild := colocatedServeRoot(t, pair.childRoot, childRelay, child, childPresence)
	presence := openDaemonPresenceOn(pair.parentRoot, 80*time.Millisecond, clock)
	parent, err := SubagentEndpointOpen(pair.parentRoot)
	if err != nil {
		t.Fatal(err)
	}
	parent.presence = presence

	// The daemon queued message-1 for the parked child and the parent has
	// not confirmed it: exactly what unconfirmedSendOrder records.
	parent.state.mu.Lock()
	parent.state.state.unconfirmedSendOrder[peerTestChildID] = [][2]string{{"message-1", "subagent-message-message-1"}}
	parent.state.mu.Unlock()
	clock.advance(120 * time.Millisecond)
	clock.settle()
	reply := localReportCallOnce(t, parent, colocatedSendRequest("message-2", peerTestChildID, "second"))
	payload := localReportReplyJSON(t, reply)
	if payload["status"] != "daemon_unavailable" {
		t.Fatalf("%v", payload)
	}
	if colocatedPendingKey(childRelay, "subagent-message-message-2") {
		t.Fatal("message-2 must not overtake message-1")
	}

	// The daemon's catch-up delivers message-1 over the same real socket.
	target := colocatedChildTarget(t, pair)
	first := core.MailboxEvent{
		Key:         "subagent-message-message-1",
		Source:      "mjolnir",
		Wake:        true,
		CreatedAtMs: 1,
		Body:        core.MailboxEventBodyParentMessage{Text: "first"},
	}
	if _, accepted := submitPeerMailboxTo(context.Background(), &target, &first, []string{}).(peerSubmitAccepted); !accepted {
		t.Fatal("the child accepts message-1")
	}
	colocatedWaitUntil(t, "message-1 reaches the child", func() bool {
		return colocatedPendingKey(childRelay, "subagent-message-message-1")
	})

	// The daemon confirmed its predecessor; a retry of the peer message now
	// carries it and the target accepts both in order.
	parent.state.mu.Lock()
	delete(parent.state.state.unconfirmedSendOrder, peerTestChildID)
	parent.state.mu.Unlock()
	reply = localReportCallOnce(t, parent, colocatedSendRequest("message-2", peerTestChildID, "second"))
	payload = localReportReplyJSON(t, reply)
	if payload["status"] != "accepted" || payload["event_key"] != "subagent-message-message-2" {
		t.Fatalf("%v", payload)
	}
	var keys []string
	childRelay.Read(func(owner *DurableRelay) {
		seen := false
		for _, event := range owner.pendingMailboxEvents() {
			seen = seen || event.Key == "subagent-message-message-1"
			if seen {
				keys = append(keys, event.Key)
			}
		}
	})
	if !slices.Equal(keys, []string{"subagent-message-message-1", "subagent-message-message-2"}) {
		t.Fatalf("message-2 is accepted strictly after its predecessor: %q", keys)
	}
	abortChild()
}
