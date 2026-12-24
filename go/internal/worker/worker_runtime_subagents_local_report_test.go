// Port of the local_report_tests and local_handback_retry_tests modules of
// mj-worker/src/worker_runtime/subagents.rs.

//go:build unix || windows

package worker

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func localReportHandbackRequest(id, message string) core.SubagentToolRequest {
	return core.SubagentToolRequest{
		RequestID:   id,
		CreatedAtMs: 1,
		Action:      core.SubagentToolActionHandback{Message: message},
	}
}

func localReportChildEndpoint(t *testing.T, pair workerPair) (*SubagentEndpoint, *RelayCell) {
	t.Helper()
	relay := NewRelayCell(rtMust(openRelay(t, pair.childRoot, peerTestChildID, "test")))
	endpoint, err := SubagentEndpointOpen(pair.childRoot)
	if err != nil {
		t.Fatal(err)
	}
	worker := core.SubagentKindWorker
	endpoint.relay = relay
	endpoint.subagentKind = &worker
	endpoint.handbackTool = true
	return endpoint, relay
}

func localReportStartTurn(t *testing.T, relay *RelayCell, commandID, text string) {
	t.Helper()
	relay.Write(func(owner *DurableRelay) {

		submitRelay(owner, commandID, prompt(text))
		rtMust(owner.ClaimPendingCommands(true))
		if origin, ok := owner.originatingCommandID(); !ok || origin != commandID {
			t.Fatalf("%s must be the running turn", commandID)
		}
	})
}

func localReportFinishTurn(t *testing.T, relay *RelayCell, commandID string) {
	t.Helper()
	relay.Write(func(owner *DurableRelay) {

		rtMust(owner.RecordCommandCompleted(commandID, core.RelayCommandOutcomePrompt{StopReason: "end_turn"}))
	})
}

func localReportSetReviewOpen(relay *RelayCell, commandID string, open bool) {
	relay.Write(func(owner *DurableRelay) {

		submitRelay(owner, commandID, core.RelayCommandSetReviewOpen{Open: open})
	})
}

// localReportCall is a socket call in flight: abort is Rust's task abort.
type localReportCall struct {
	served <-chan error
	abort  context.CancelFunc
	client net.Conn
}

func localReportStartCall(t *testing.T, endpoint *SubagentEndpoint, request core.SubagentToolRequest) localReportCall {
	t.Helper()
	client, server := subagentsSocketPair(t)
	ctx, abort := context.WithCancel(context.Background())
	served := make(chan error, 1)
	service := endpoint.clone()
	go func() { served <- subagentsServeOne(ctx, server, service) }()
	t.Cleanup(func() {
		abort()
		client.Close()
	})
	body, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Write(append(body, '\n')); err != nil {
		t.Fatal(err)
	}
	return localReportCall{served: served, abort: abort, client: client}
}

func localReportReadReply(t *testing.T, call localReportCall) map[string]any {
	t.Helper()
	if err := call.client.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(call.client).ReadString('\n')
	if err != nil {
		t.Fatalf("the worker answers: %v", err)
	}
	var reply map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(line)), &reply); err != nil {
		t.Fatal(err)
	}
	return reply
}

func localReportServed(t *testing.T, call localReportCall) {
	t.Helper()
	if err := <-call.served; err != nil {
		t.Fatal(err)
	}
}

// localReportCallOnce is a whole call: write, read the reply, join.
func localReportCallOnce(t *testing.T, endpoint *SubagentEndpoint, request core.SubagentToolRequest) map[string]any {
	t.Helper()
	call := localReportStartCall(t, endpoint, request)
	reply := localReportReadReply(t, call)
	localReportServed(t, call)
	return reply
}

func localReportReplyJSON(t *testing.T, reply map[string]any) map[string]any {
	t.Helper()
	result, _ := reply["result"].(map[string]any)
	message, ok := result["message"].(string)
	if !ok {
		t.Fatalf("the result carries a message: %v", reply)
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(message), &decoded); err != nil {
		t.Fatalf("handback replies are JSON: %v", err)
	}
	return decoded
}

var localReportDelivered = map[string]any{
	"delivered": true,
	"message":   "Report delivered to the session that started you.",
}

var localReportAlreadyDelivered = map[string]any{
	"delivered": false,
	"message":   "Nothing was sent: your report for this turn was already delivered. Stop now.",
}

func localReportRecordedHandbacks(relay *RelayCell) []core.SubagentHandback {
	return RelayWriteValue(relay, func(owner *DurableRelay) []core.SubagentHandback {

		return slices.Clone(owner.recordedHandbacks())
	})
}

func localReportQueued(endpoint *SubagentEndpoint, requestID string) bool {
	queued, _ := endpoint.snapshot()
	return slices.ContainsFunc(queued, func(request core.SubagentToolRequest) bool { return request.RequestID == requestID })
}

func localReportWaitForQueued(t *testing.T, endpoint *SubagentEndpoint, requestID string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if localReportQueued(endpoint, requestID) {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("%s never reached the daemon queue", requestID)
}

func TestAPlainBorrowedChildRecordsAHandbackLocallyWithTheDaemonShape(t *testing.T) {
	pair := newWorkerPair(t, peerTestInstance)
	endpoint, relay := localReportChildEndpoint(t, pair)
	localReportStartTurn(t, relay, "turn-1-prompt", "do the work")

	call := localReportStartCall(t, endpoint, localReportHandbackRequest("report-1", "done"))
	reply := localReportReadReply(t, call)
	localReportServed(t, call)
	if reply["accepted"] != true || reply["acknowledgment_required"] != true {
		t.Fatalf("%v", reply)
	}
	if got := localReportReplyJSON(t, reply); !reflect.DeepEqual(got, localReportDelivered) {
		t.Fatalf("reply = %v", got)
	}
	handbacks := localReportRecordedHandbacks(relay)
	if len(handbacks) != 1 || handbacks[0].CommandID != "turn-1-prompt" || handbacks[0].Message != "done" {
		t.Fatalf("recorded handbacks = %+v", handbacks)
	}
	if queued, _ := endpoint.snapshot(); len(queued) != 0 {
		t.Fatal("a local handback never reaches the daemon queue")
	}

	// A second report for the same carried turn is refused without
	// recording a second row.
	call = localReportStartCall(t, endpoint, localReportHandbackRequest("report-2", "again"))
	reply = localReportReadReply(t, call)
	localReportServed(t, call)
	if got := localReportReplyJSON(t, reply); !reflect.DeepEqual(got, localReportAlreadyDelivered) {
		t.Fatalf("reply = %v", got)
	}
	if got := len(localReportRecordedHandbacks(relay)); got != 1 {
		t.Fatalf("recorded handbacks = %d", got)
	}
}

func TestEachTurnKeepsItsOwnReport(t *testing.T) {
	pair := newWorkerPair(t, peerTestInstance)
	endpoint, relay := localReportChildEndpoint(t, pair)
	localReportStartTurn(t, relay, "turn-1-prompt", "first")
	localReportCallOnce(t, endpoint, localReportHandbackRequest("report-1", "one"))
	localReportFinishTurn(t, relay, "turn-1-prompt")

	localReportStartTurn(t, relay, "turn-2-prompt", "second")
	localReportCallOnce(t, endpoint, localReportHandbackRequest("report-2", "two"))
	var commands []string
	for _, handback := range localReportRecordedHandbacks(relay) {
		commands = append(commands, handback.CommandID)
	}
	if !slices.Equal(commands, []string{"turn-1-prompt", "turn-2-prompt"}) {
		t.Fatalf("Turn 2 must not clobber Turn 1: %q", commands)
	}
}

func TestAHandbackWithoutARunningTurnIsAnsweredHere(t *testing.T) {
	pair := newWorkerPair(t, peerTestInstance)
	endpoint, relay := localReportChildEndpoint(t, pair)
	reply := localReportCallOnce(t, endpoint, localReportHandbackRequest("report-1", "done"))
	result, _ := reply["result"].(map[string]any)
	if result["is_error"] != true {
		t.Fatalf("%v", reply)
	}
	if result["message"] != "no turn is running, so there is nothing to report on; hand back your report during the turn that did the work" {
		t.Fatalf("message = %v", result["message"])
	}
	if len(localReportRecordedHandbacks(relay)) != 0 {
		t.Fatal("nothing is recorded")
	}
	if queued, _ := endpoint.snapshot(); len(queued) != 0 {
		t.Fatal("nothing is queued")
	}
}

func TestAnInvalidHandbackIsRejectedHere(t *testing.T) {
	pair := newWorkerPair(t, peerTestInstance)
	endpoint, relay := localReportChildEndpoint(t, pair)
	localReportStartTurn(t, relay, "turn-1-prompt", "do the work")
	reply := localReportCallOnce(t, endpoint, localReportHandbackRequest("report-1", "   "))
	result, _ := reply["result"].(map[string]any)
	if result["is_error"] != true {
		t.Fatalf("%v", reply)
	}
	if message, ok := result["message"].(string); !ok || !strings.Contains(message, "a report cannot be empty") {
		t.Fatalf("%v", reply)
	}
	if len(localReportRecordedHandbacks(relay)) != 0 {
		t.Fatal("nothing is recorded")
	}
	if queued, _ := endpoint.snapshot(); len(queued) != 0 {
		t.Fatal("nothing is queued")
	}
}

func TestAnOpenReviewAndAPendingReviewRequestFallThroughToTheDaemon(t *testing.T) {
	pair := newWorkerPair(t, peerTestInstance)
	endpoint, relay := localReportChildEndpoint(t, pair)
	localReportStartTurn(t, relay, "turn-1-prompt", "do the work")
	localReportSetReviewOpen(relay, "review-open-turn", true)
	call := localReportStartCall(t, endpoint, localReportHandbackRequest("report-1", "done"))
	localReportWaitForQueued(t, endpoint, "report-1")
	call.abort()

	// Closing the review is not enough while a RequestReview of this worker
	// is still unfinished.
	localReportSetReviewOpen(relay, "review-closed-turn", false)
	if _, err := endpoint.enqueue(core.SubagentToolRequest{
		RequestID:   "review-request",
		CreatedAtMs: 2,
		Action:      core.SubagentToolActionRequestReview{Paths: []string{}},
	}); err != nil {
		t.Fatal(err)
	}
	if !endpoint.hasPendingLocalReviewRequests() {
		t.Fatal("the review request is pending")
	}

	call = localReportStartCall(t, endpoint, localReportHandbackRequest("report-2", "done"))
	localReportWaitForQueued(t, endpoint, "report-2")
	call.abort()

	if _, err := endpoint.Complete(core.SubagentToolResult{RequestID: "review-request", CompletedAtMs: 3, IsError: false, Message: "{}"}); err != nil {
		t.Fatal(err)
	}
	if endpoint.hasPendingLocalReviewRequests() {
		t.Fatal("the completed review request is no longer pending")
	}
}

func TestRequestReviewPendingIDsSurviveAReopenAndClearOnCompletion(t *testing.T) {
	directory := t.TempDir()
	endpoint, err := SubagentEndpointOpen(directory)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := endpoint.enqueue(core.SubagentToolRequest{
		RequestID:   "review-request",
		CreatedAtMs: 1,
		Action:      core.SubagentToolActionRequestReview{Paths: []string{}},
	}); err != nil {
		t.Fatal(err)
	}
	if !endpoint.hasPendingLocalReviewRequests() {
		t.Fatal("the review request is pending")
	}
	reopened, err := SubagentEndpointOpen(directory)
	if err != nil {
		t.Fatal(err)
	}
	if !reopened.hasPendingLocalReviewRequests() {
		t.Fatal("the pending review request is durable")
	}
	if _, err := reopened.Complete(core.SubagentToolResult{RequestID: "review-request", CompletedAtMs: 2, IsError: false, Message: "{}"}); err != nil {
		t.Fatal(err)
	}
	if reopened.hasPendingLocalReviewRequests() {
		t.Fatal("the completed review request is no longer pending")
	}
}

func localReportReportable() ReportableLocalFinish {
	message := "the report"
	return ReportableLocalFinish{
		StartPosition:    3,
		CompletedOrdinal: 7,
		CommandID:        "turn-1-prompt",
		HandbackMessage:  &message,
		WorkFacts:        core.WorkFactsUnavailable("test"),
	}
}

func localReportWaitForReceipt(t *testing.T, endpoint *SubagentEndpoint, ordinal uint64) {
	t.Helper()
	for range 200 {
		if endpoint.relay != nil {
			var recorded bool
			endpoint.relay.Write(func(owner *DurableRelay) {
				recorded = slices.ContainsFunc(owner.locallyReportedFinishes(), func(receipt core.LocalFinishReceipt) bool {
					return receipt.CompletedOrdinal == ordinal
				})
			})
			if recorded {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the local finish receipt was never recorded")
}

func TestAPlainChildDeliversACompletedReportAndRecordsTheReceipt(t *testing.T) {
	pair := newWorkerPair(t, peerTestInstance)
	endpoint, _ := localReportChildEndpoint(t, pair)
	parent := spawnTestPeer(t, pair.parentRoot, peerTestParentID)
	endpoint.spawnLocalFinish(localReportReportable())
	attempt := parent.nextAttempt(t)
	identity := core.SubagentFinishIdentity{
		Kind:             core.SubagentFinishIdentityTurn,
		StartPosition:    3,
		CompletedOrdinal: 7,
		State:            "completed",
	}
	if want := core.SubagentReportKey(peerTestParentID, peerTestChildID, &identity); attempt.eventKey != want {
		t.Fatalf("event key = %q, want %q", attempt.eventKey, want)
	}
	if attempt.event.Source != "mjolnir" || !attempt.event.Wake {
		t.Fatalf("event = %+v", attempt.event)
	}
	finished, ok := attempt.event.Body.(core.MailboxEventBodySubagentFinished)
	if !ok {
		t.Fatal("expected a SubagentFinished report")
	}
	report := finished.Report
	if report.ChildSessionID != peerTestChildID || report.State != "completed" || !report.Finished {
		t.Fatalf("report = %+v", report)
	}
	if report.Output == nil || *report.Output != "the report" {
		t.Fatalf("output = %v", report.Output)
	}
	if report.ReportSource == nil || *report.ReportSource != "handback" {
		t.Fatalf("report_source = %v", report.ReportSource)
	}
	if report.Facts == nil {
		t.Fatal("the report carries facts")
	}
	localReportWaitForReceipt(t, endpoint, 7)
	var receipt core.LocalFinishReceipt
	endpoint.relay.Write(func(owner *DurableRelay) {
		receipts := owner.locallyReportedFinishes()
		receipt = receipts[len(receipts)-1]
	})
	if receipt.ParentAcceptedOrdinal == nil || *receipt.ParentAcceptedOrdinal != 1 {
		t.Fatalf("the parent relay's acceptance ordinal becomes the parent-side receipt: %v", receipt.ParentAcceptedOrdinal)
	}
	if receipt.EventKey != attempt.eventKey {
		t.Fatalf("event key = %q, want %q", receipt.EventKey, attempt.eventKey)
	}
	parent.shutdown()
}

func TestAnUnconfirmedPredecessorIsPassedAndPrunedOnceAccepted(t *testing.T) {
	pair := newWorkerPair(t, peerTestInstance)
	endpoint, _ := localReportChildEndpoint(t, pair)
	parent := spawnTestPeer(t, pair.parentRoot, peerTestParentID)
	predecessor := "subagent-message-req-1"
	endpoint.state.mu.Lock()
	endpoint.state.state.unconfirmedSendOrder[peerTestParentID] = [][2]string{{"req-1", predecessor}}
	endpoint.state.mu.Unlock()

	// The parent has not received the earlier message, so it refuses; the
	// child must not record a receipt for a report that was not delivered.
	endpoint.spawnLocalFinish(localReportReportable())
	attempt := parent.nextAttempt(t)
	if !slices.Equal(attempt.afterEventKeys, []string{predecessor}) {
		t.Fatalf("after_event_keys = %q", attempt.afterEventKeys)
	}
	endpoint.state.mu.Lock()
	_, unconfirmed := endpoint.state.state.unconfirmedSendOrder[peerTestParentID]
	endpoint.state.mu.Unlock()
	if !unconfirmed {
		t.Fatal("a refused submit confirms nothing")
	}

	// Deliver the earlier message to the parent, then try again.
	earlier := core.MailboxEvent{
		Key:         predecessor,
		Source:      "session_message",
		Wake:        true,
		CreatedAtMs: 1,
		Body: core.MailboxEventBodySessionMessage{
			From: core.Sender{Type: core.SenderSession, ID: peerTestChildID, Title: "child"},
			Text: "earlier",
		},
	}
	parent.withRelay(func(relay *DurableRelay) {
		relay.Handle(core.RelayRequestEnvelope{
			RequestID:       "earlier",
			ProtocolVersion: core.RelayProtocolVersion,
			Request: core.RelayRequestSubmitPeerMailbox{
				CommandID:      core.MailboxCommandID(predecessor),
				Event:          earlier,
				AfterEventKeys: []string{},
			},
		})
	})
	endpoint.spawnLocalFinish(localReportReportable())
	attempt = parent.nextAttempt(t)
	if !slices.Equal(attempt.afterEventKeys, []string{predecessor}) {
		t.Fatalf("after_event_keys = %q", attempt.afterEventKeys)
	}
	localReportWaitForReceipt(t, endpoint, 7)
	endpoint.state.mu.Lock()
	remaining := len(endpoint.state.state.unconfirmedSendOrder)
	endpoint.state.mu.Unlock()
	if remaining != 0 {
		t.Fatal("acceptance confirms the predecessor")
	}
	parent.shutdown()
}

func TestAnOracleChildNeverDeliversALocalFinish(t *testing.T) {
	pair := newWorkerPair(t, peerTestInstance)
	oracleRoot := filepath.Join(filepath.Dir(pair.parentRoot), peerTestOracleID)
	parentID := peerTestParentID
	oracle := core.SubagentKindOracle
	writeWorkerIdentity(t, oracleRoot, peerTestOracleID, &parentID, &oracle, true, peerTestInstance)
	relay := NewRelayCell(rtMust(openRelay(t, oracleRoot, peerTestOracleID, "test")))
	endpoint, err := SubagentEndpointOpen(oracleRoot)
	if err != nil {
		t.Fatal(err)
	}
	endpoint.relay = relay
	endpoint.subagentKind = &oracle
	parent := spawnTestPeer(t, pair.parentRoot, peerTestParentID)
	endpoint.spawnLocalFinish(localReportReportable())
	parent.noAttempt(t)
	parent.shutdown()
}

// A retried request id returns the reply the caller already got, even after
// the turn ended; it never records a second handback or reports that no turn
// is running.
func TestRetryingACompletedHandbackReturnsTheOriginalReply(t *testing.T) {
	pair := newWorkerPair(t, peerTestInstance)
	endpoint, relay := localReportChildEndpoint(t, pair)
	localReportStartTurn(t, relay, "turn-1-prompt", "do the work")
	first := localReportCallOnce(t, endpoint, localReportHandbackRequest("report-1", "done"))
	if got := localReportReplyJSON(t, first); !reflect.DeepEqual(got, localReportDelivered) {
		t.Fatalf("reply = %v", got)
	}
	localReportFinishTurn(t, relay, "turn-1-prompt")
	retried := localReportCallOnce(t, endpoint, localReportHandbackRequest("report-1", "done"))
	if !reflect.DeepEqual(localReportReplyJSON(t, retried), localReportReplyJSON(t, first)) {
		t.Fatalf("retried = %v, first = %v", retried, first)
	}
	if got := len(localReportRecordedHandbacks(relay)); got != 1 {
		t.Fatalf("recorded handbacks = %d", got)
	}
}

// A handback that already fell through to the daemon queue keeps that
// binding: a retry must not answer it locally when the review closes.
// Hard-won: 47391324352: fixed yields let the test inspect the queue before insertion.
func TestAQueuedHandbackRetryStaysWithTheDaemonQueue(t *testing.T) {
	pair := newWorkerPair(t, peerTestInstance)
	endpoint, relay := localReportChildEndpoint(t, pair)
	localReportStartTurn(t, relay, "turn-1-prompt", "do the work")
	localReportSetReviewOpen(relay, "review-open-turn", true)
	call := localReportStartCall(t, endpoint, localReportHandbackRequest("report-1", "done"))
	localReportWaitForQueued(t, endpoint, "report-1")
	call.abort()
	localReportSetReviewOpen(relay, "review-closed-turn", false)
	// Run the retry through admission until it waits for the daemon. The gate
	// is held through the local decision and enqueue, so holding it until the
	// retry queues for it, then seeing it free again, establishes that boundary.
	openGate, err := endpoint.handbackGate.lock(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	type retried struct {
		reply socketReply
		err   error
	}
	retry := make(chan retried, 1)
	go func() {
		reply, err := subagentsExecuteRequest(t.Context(), localReportHandbackRequest("report-1", "done"), endpoint)
		retry <- retried{reply, err}
	}()
	colocatedWaitUntil(t, "the retry waits for the gate", func() bool { return endpoint.handbackGate.references.Load() == 2 })
	openGate()
	colocatedWaitUntil(t, "the retry is past the gate", func() bool { return endpoint.handbackGate.references.Load() == 0 })
	select {
	case outcome := <-retry:
		t.Fatalf("the retry must wait for the daemon: %#v, %v", outcome.reply, outcome.err)
	default:
	}
	queued, completions := endpoint.snapshot()
	if !slices.ContainsFunc(queued, func(request core.SubagentToolRequest) bool { return request.RequestID == "report-1" }) {
		t.Fatal("the retried request stays in the daemon queue")
	}
	if slices.ContainsFunc(completions, func(result core.SubagentToolResult) bool { return result.RequestID == "report-1" }) {
		t.Fatal("a queued handback retry must not be answered locally")
	}
	if len(localReportRecordedHandbacks(relay)) != 0 {
		t.Fatal("nothing is recorded locally")
	}
	if _, err := endpoint.Complete(core.SubagentToolResult{
		RequestID: "report-1", CompletedAtMs: 1, IsError: false, Message: "daemon reply",
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case outcome := <-retry:
		if outcome.err != nil {
			t.Fatal(outcome.err)
		}
		if outcome.reply.Result == nil || outcome.reply.Result.Message != "daemon reply" {
			t.Fatalf("the retry received %#v", outcome.reply)
		}
	case <-time.After(ioTimeout):
		t.Fatal("the retry never received the daemon reply")
	}
}

// The review-open decision and the journal submit happen under one relay
// lock, so no review can open between them.
func TestTheLocalHandbackRecordChecksReviewOpenUnderTheRelayLock(t *testing.T) {
	pair := newWorkerPair(t, peerTestInstance)
	_, relay := localReportChildEndpoint(t, pair)
	localReportStartTurn(t, relay, "turn-1-prompt", "do the work")
	handback := func() core.SubagentHandback {
		return core.SubagentHandback{CommandID: "turn-1-prompt", Message: "done", RecordedAtMs: 1}
	}
	record := func(commandID string, pending bool) LocalHandbackRecord {
		t.Helper()
		outcome, err := relay.recordLocalHandback(commandID, handback(), func() bool { return pending })
		if err != nil {
			t.Fatal(err)
		}
		return outcome
	}
	if record("local-handback-review", true) != LocalHandbackReviewOpen {
		t.Fatal("a pending review request prevents the record")
	}
	if len(localReportRecordedHandbacks(relay)) != 0 {
		t.Fatal("nothing is recorded")
	}
	localReportSetReviewOpen(relay, "review-open-turn", true)
	if record("local-handback-review", false) != LocalHandbackReviewOpen {
		t.Fatal("the relay's own review_open prevents the record")
	}
	localReportSetReviewOpen(relay, "review-closed-turn", false)
	if got := record("local-handback-review", false); got != LocalHandbackRecorded {
		t.Fatalf("record = %v", got)
	}
	if got := record("local-handback-review-2", false); got != LocalHandbackAlreadyDelivered {
		t.Fatalf("record = %v", got)
	}
	if got := len(localReportRecordedHandbacks(relay)); got != 1 {
		t.Fatalf("recorded handbacks = %d", got)
	}
}

// localReportAcknowledge acknowledges requestID over the socket, as a caller
// does.
func localReportAcknowledge(t *testing.T, endpoint *SubagentEndpoint, requestID string) {
	t.Helper()
	client, server := subagentsSocketPair(t)
	defer client.Close()
	served := make(chan error, 1)
	service := endpoint.clone()
	go func() { served <- subagentsServeOne(context.Background(), server, service) }()
	body, err := json.Marshal(map[string]string{"acknowledge_result": requestID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Write(append(body, '\n')); err != nil {
		t.Fatal(err)
	}
	if err := client.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := bufio.NewReader(client).ReadString('\n'); err != nil {
		t.Fatalf("the worker acknowledges: %v", err)
	}
	if err := <-served; err != nil {
		t.Fatal(err)
	}
}

// Local handbacks never reach the daemon, so the daemon never acknowledges
// them. Their receipts must still retire on the caller's acknowledgement, or
// a long outage fills the 512-slot admission bound and refuses later work.
func TestLocalHandbacksRetireWithoutDaemonAcknowledgements(t *testing.T) {
	pair := newWorkerPair(t, peerTestInstance)
	endpoint, relay := localReportChildEndpoint(t, pair)
	localReportStartTurn(t, relay, "turn-1-prompt", "do the work")
	count := core.RelayRetryIDRetention + 1
	for index := range count {
		requestID := fmt.Sprintf("local-report-%04d", index)
		reply := localReportCallOnce(t, endpoint, localReportHandbackRequest(requestID, "done"))
		if reply["accepted"] != true {
			t.Fatalf("%v", reply)
		}
		localReportAcknowledge(t, endpoint, requestID)
	}
	queued, completed := endpoint.snapshot()
	if len(queued) != 0 {
		t.Fatalf("queued = %d", len(queued))
	}
	if len(completed) > core.RelayRetryIDRetention {
		t.Fatalf("acknowledged local receipts are evictable, not stuck at %d", len(completed))
	}

	// A later send is still admitted: the admission bound no longer counts
	// receipts no daemon will ever acknowledge.
	parent := spawnTestPeer(t, pair.parentRoot, peerTestParentID)
	send := core.SubagentToolRequest{
		RequestID:   "send-after-outage",
		CreatedAtMs: 1,
		Action:      core.SubagentToolActionSendMessage{ChildSessionID: peerTestParentID, Message: "keep going"},
	}
	reply := localReportCallOnce(t, endpoint, send)
	if reply["accepted"] != true {
		t.Fatalf("%v", reply)
	}
	payload := localReportReplyJSON(t, reply)
	if payload["status"] != "accepted" {
		t.Fatalf("%v", reply)
	}
	parent.shutdown()
}

func TestDaemonAndLocalHandbacksShareRelayAdmission(t *testing.T) {
	pair := newWorkerPair(t, peerTestInstance)
	_, relay := localReportChildEndpoint(t, pair)
	for i := 0; i < 40; i++ {
		turn := fmt.Sprintf("race-turn-%d", i)
		daemon := core.SubagentHandback{CommandID: turn, Message: "daemon", RecordedAtMs: 1}
		local := core.SubagentHandback{CommandID: turn, Message: "local", RecordedAtMs: 2}
		start := make(chan struct{})
		daemonResult := make(chan error, 1)
		localResult := make(chan struct {
			outcome LocalHandbackRecord
			err     error
		}, 1)
		go func() {
			<-start
			_, err := RelayWriteResult(relay, func(r *DurableRelay) (struct{}, error) {
				_, refusal, err := r.submitCommand("daemon-"+turn, core.RelayCommandRecordLocalHandback{Handback: daemon})
				if err == nil && refusal != nil {
					err = fmt.Errorf("relay refused: %v", refusal)
				}
				return struct{}{}, err
			})
			daemonResult <- err
		}()
		go func() {
			<-start
			outcome, err := relay.recordLocalHandback("local-"+turn, local, func() bool { return false })
			localResult <- struct {
				outcome LocalHandbackRecord
				err     error
			}{outcome, err}
		}()
		close(start)
		if err := <-daemonResult; err != nil {
			t.Fatal(err)
		}
		result := <-localResult
		if result.err != nil {
			t.Fatal(result.err)
		}
		records := localReportRecordedHandbacks(relay)
		var matches []core.SubagentHandback
		for _, record := range records {
			if record.CommandID == turn {
				matches = append(matches, record)
			}
		}
		if len(matches) != 1 {
			t.Fatalf("turn %s: %#v", turn, matches)
		}
		if (result.outcome == LocalHandbackRecorded && matches[0] != local) || (result.outcome == LocalHandbackAlreadyDelivered && matches[0] != daemon) {
			t.Fatalf("outcome %v, winner %#v", result.outcome, matches[0])
		}
		if result.outcome != LocalHandbackRecorded && result.outcome != LocalHandbackAlreadyDelivered {
			t.Fatalf("unexpected outcome: %v", result.outcome)
		}
	}
}

func TestDaemonHandbackPrecedesLocalHandbackAndFinish(t *testing.T) {
	pair := newWorkerPair(t, peerTestInstance)
	endpoint, relay := localReportChildEndpoint(t, pair)
	localReportStartTurn(t, relay, "turn-1-prompt", "work")
	first := core.SubagentHandback{CommandID: "turn-1-prompt", Message: "daemon report", RecordedAtMs: 1}
	_, err := RelayWriteResult(relay, func(r *DurableRelay) (struct{}, error) {
		_, refusal, err := r.submitCommand("daemon-command", core.RelayCommandRecordLocalHandback{Handback: first})
		if err == nil && refusal != nil {
			err = fmt.Errorf("relay refused: %v", refusal)
		}
		return struct{}{}, err
	})
	if err != nil {
		t.Fatal(err)
	}
	reply := localReportCallOnce(t, endpoint, localReportHandbackRequest("local-request", "different report"))
	if got := localReportReplyJSON(t, reply); !reflect.DeepEqual(got, localReportAlreadyDelivered) {
		t.Fatalf("reply: %v", got)
	}
	records := localReportRecordedHandbacks(relay)
	if len(records) != 1 || records[0] != first {
		t.Fatalf("journal: %#v", records)
	}
	finish := colocatedFinishTurn(t, relay, "turn-1-prompt")
	if finish.HandbackMessage == nil || *finish.HandbackMessage != first.Message {
		t.Fatalf("finish: %#v", finish)
	}
}
