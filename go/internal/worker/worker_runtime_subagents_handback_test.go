// Port of mj-worker/src/worker_runtime/subagents/handback_tests.rs.

//go:build unix || windows

package worker

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/workermcp"
)

func handbackReport(id string) core.SubagentToolRequest {
	return core.SubagentToolRequest{
		RequestID:   id,
		CreatedAtMs: 1,
		Action:      core.SubagentToolActionHandback{Message: "Implementation is ready; validation remains."},
	}
}

// handbackCall sends request over a fresh socket pair served by endpoint and
// returns the decoded reply.
func handbackCall(t *testing.T, endpoint *SubagentEndpoint, request core.SubagentToolRequest) <-chan map[string]any {
	replies := make(chan map[string]any, 1)
	client, server := net.Pipe()
	handler := subagentsServeOnce(server, endpoint)
	go func() {
		defer client.Close()
		body, _ := json.Marshal(subagentsLiveRequest(request))
		if _, err := client.Write(append(body, '\n')); err != nil {
			t.Error(err)
		}
		line, err := bufio.NewReader(client).ReadString('\n')
		if err != nil {
			t.Error(err)
		}
		if err := <-handler; err != nil {
			t.Error(err)
		}
		var reply map[string]any
		if err := json.Unmarshal([]byte(line), &reply); err != nil {
			t.Error(err)
		}
		replies <- reply
	}()
	return replies
}

// handbackReadRequest reads one HTTP request's body.
func handbackReadRequest(reader *bufio.Reader) ([]byte, error) {
	length := 0
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return nil, err
		}
		if line == "\r\n" {
			break
		}
		if value, ok := strings.CutPrefix(strings.ToLower(line), "content-length:"); ok {
			length, _ = strconv.Atoi(strings.TrimSpace(value))
		}
	}
	body := make([]byte, length)
	_, err := io.ReadFull(reader, body)
	return body, err
}

// handbackRelay is a relay whose child assignment was delivered, with the
// handback classifier at listener.
func handbackRelay(t *testing.T, root string, listener net.Listener, log *core.DecisionLog) *RelayCell {
	t.Helper()
	client, err := newVerdictClient(VerdictSourceHosted{Endpoint: fmt.Sprintf("http://%s/", listener.Addr())})
	subagentsMust(t, err)
	return handbackRelayWithClient(t, root, client, log)
}

// handbackRelayWithClient is handbackRelay with the classifier client given.
func handbackRelayWithClient(t *testing.T, root string, client *VerdictClient, log *core.DecisionLog) *RelayCell {
	t.Helper()
	owner, err := openRelay(t, root, session, "test")
	subagentsMust(t, err)
	setVerdictHarness(t, owner, core.HarnessKindCodex)
	_, err = owner.RecordObservation(core.RelayObservationSessionConfigured{ConfigOptions: nil})
	subagentsMust(t, err)
	submitRelay(owner, "subagent-spawn-first", prompt("Implement and validate the requested change."))
	_, err = owner.ClaimPendingCommands(true)
	subagentsMust(t, err)
	if log != nil {
		logged := client.withLog(log)
		client = &logged
	}
	owner.verdictClient = client
	return NewRelayCell(owner)
}

// handbackWaitForReference waits until one more handback call holds the gate
// than before.
func handbackWaitForReference(endpoint *SubagentEndpoint, before int64) {
	for endpoint.handbackGate.references.Load() <= before {
		time.Sleep(time.Millisecond)
	}
}

func handbackQueued(endpoint *SubagentEndpoint, id string) bool {
	endpoint.state.mu.Lock()
	defer endpoint.state.mu.Unlock()
	_, ok := endpoint.state.state.requests[id]
	return ok
}

func handbackQueueEmpty(endpoint *SubagentEndpoint) bool {
	endpoint.state.mu.Lock()
	defer endpoint.state.mu.Unlock()
	return len(endpoint.state.state.requests) == 0
}

func TestPendingHandbackCheckWithholdsPublicationAndRepeatIsForwardedWithoutHTTP(t *testing.T) {
	root := t.TempDir()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	subagentsMust(t, err)
	relay := handbackRelay(t, root, listener, nil)
	endpoint, err := SubagentEndpointOpen(root)
	subagentsMust(t, err)
	endpoint.relay = relay
	worker := core.SubagentKindWorker
	endpoint.subagentKind = &worker
	seen := make(chan any, 1)
	release := make(chan struct{})
	http := make(chan struct{})
	go func() {
		defer close(http)
		defer listener.Close()
		socket, err := listener.Accept()
		if err != nil {
			t.Error(err)
			return
		}
		defer socket.Close()
		body, err := handbackReadRequest(bufio.NewReader(socket))
		if err != nil {
			t.Error(err)
			return
		}
		var evidence any
		_ = json.Unmarshal(body, &evidence)
		seen <- evidence
		<-release
		response := `{"probabilities":{"unfinished":0.5,"needs_parent_input":0.1,"blocked":0.1,"permitted_stop":0.1,"finished":0.1,"unclear":0.1}}`
		if _, err := fmt.Fprintf(socket, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(response), response); err != nil {
			t.Error(err)
		}
	}()
	// Excluded identities do not consume the ordinary child's single attempt.
	for _, kind := range []*core.SubagentKind{nil, subagentsKind(core.SubagentKindReviewer), subagentsKind(core.SubagentKindOracle)} {
		excluded := endpoint.clone()
		excluded.subagentKind = kind
		report := handbackReport("excluded")
		result, err := excluded.checkHandback(context.Background(), &report, nil)
		subagentsMust(t, err)
		if result != nil {
			t.Fatalf("%v must not be checked", kind)
		}
	}
	first := handbackCall(t, endpoint.clone(), handbackReport("first"))
	evidence := <-seen
	encodedEvidence, _ := json.Marshal(evidence)
	fmt.Printf("HANDBACK_WORKER_BODY=%s\n", encodedEvidence)
	retryReferences := endpoint.handbackGate.references.Load()
	retry := handbackCall(t, endpoint.clone(), handbackReport("first"))
	handbackWaitForReference(endpoint, retryReferences)
	if !strings.Contains(string(encodedEvidence), "subagent-spawn-first") {
		t.Fatalf("evidence = %s", encodedEvidence)
	}
	if !handbackQueueEmpty(endpoint) {
		t.Fatal("daemon must not see the handback while HTTP waits")
	}
	// Both state owners remain available while classification is awaiting
	// HTTP.
	relay.Write(func(owner *DurableRelay) {
		_ = owner.OperationalState()
	})
	// Hard-won: 2afc06c9a: a concurrent handback with another request ID was delivered while the first check was pending
	differentReferences := endpoint.handbackGate.references.Load()
	different := handbackCall(t, endpoint.clone(), handbackReport("different"))
	handbackWaitForReference(endpoint, differentReferences)
	if !handbackQueueEmpty(endpoint) {
		t.Fatal("neither handback may publish while the first HTTP check waits")
	}
	close(release)
	bounced := <-first
	retried := <-retry
	bouncedJSON, _ := json.Marshal(bounced)
	retriedJSON, _ := json.Marshal(retried)
	if string(retriedJSON) != string(bouncedJSON) {
		t.Fatalf("same-ID retry must await and reuse the first decision:\n%s\n%s", bouncedJSON, retriedJSON)
	}
	for !handbackQueued(endpoint, "different") {
		time.Sleep(time.Millisecond)
	}
	<-http // Listener is gone: no second HTTP check.
	_, err = endpoint.Complete(core.SubagentToolResult{RequestID: "different", CompletedAtMs: 1, IsError: false, Message: "Report delivered"})
	subagentsMust(t, err)
	if reply := <-different; subagentsGet(reply, "result", "message") != "Report delivered" {
		t.Fatalf("reply = %v", reply)
	}
	if subagentsGet(bounced, "result", "is_error") != false {
		t.Fatalf("bounced = %v", bounced)
	}
	if message, _ := subagentsGet(bounced, "result", "message").(string); !strings.Contains(message, "Not delivered") {
		t.Fatalf("bounced = %v", bounced)
	}
	if handbackQueued(endpoint, "first") {
		t.Fatal("a bounced handback is never queued")
	}
	second := handbackCall(t, endpoint.clone(), handbackReport("second"))
	for {
		changed := endpoint.generations().Changed()
		if handbackQueued(endpoint, "second") {
			break
		}
		<-changed
	}
	_, err = endpoint.Complete(core.SubagentToolResult{RequestID: "second", CompletedAtMs: 1, IsError: false, Message: "Report delivered"})
	subagentsMust(t, err)
	if reply := <-second; subagentsGet(reply, "result", "message") != "Report delivered" {
		t.Fatalf("reply = %v", reply)
	}
}

func subagentsKind(kind core.SubagentKind) *core.SubagentKind { return &kind }

// Hard-won: 8ad2f6a1d: a slow optional handback check delayed delivery to the parent.
func TestSlowHandbackGlideDeliversUncheckedAndConsumesCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		logs := t.TempDir()
		log, err := core.DecisionLogOpen(logs)
		subagentsMust(t, err)
		defer log.Close()
		accepted := make(chan net.Conn, 1)
		release := make(chan struct{})
		defer close(release)
		client, err := newVerdictClient(VerdictSourceHosted{Endpoint: "http://127.0.0.1/"})
		subagentsMust(t, err)
		transport := verdictPipeTransport(t, client, accepted, release)
		defer transport.CloseIdleConnections()
		relay := handbackRelayWithClient(t, root, client, &log)
		defer relay.Close()
		endpoint, err := SubagentEndpointOpen(root)
		subagentsMust(t, err)
		endpoint.relay = relay
		worker := core.SubagentKindWorker
		endpoint.subagentKind = &worker
		seen := make(chan struct{})
		releaseServer := make(chan struct{})
		http := make(chan struct{})
		go func() {
			defer close(http)
			var socket net.Conn
			select {
			case socket = <-accepted:
			case <-release:
				return
			}
			defer socket.Close()
			if _, err := handbackReadRequest(bufio.NewReader(socket)); err != nil {
				t.Error(err)
				return
			}
			close(seen)
			// Hold the response until the test has observed delivery and
			// consumption. The caller has already delivered unchecked.
			select {
			case <-releaseServer:
			case <-release:
			}
		}()
		first := handbackCall(t, endpoint.clone(), handbackReport("slow"))
		select {
		case <-seen:
		case <-time.After(30 * time.Second):
			t.Fatal("the classifier never received its request")
		}
		started := time.Now()
		// The check must not time out before five seconds.
		time.Sleep(time.Second)
		if handbackQueued(endpoint, "slow") {
			t.Fatal("the handback was queued before the check timed out")
		}
		deadline := started.Add(30 * time.Second)
		for !handbackQueued(endpoint, "slow") {
			if !time.Now().Before(deadline) {
				t.Fatal("timed out waiting for the handback to be queued at five seconds")
			}
			time.Sleep(time.Millisecond)
		}
		if elapsed := time.Since(started); elapsed < 3*time.Second {
			t.Fatalf("delivered %v after the classifier request", elapsed)
		}
		select {
		case <-http:
			t.Fatal("the report was queued after the server replied")
		default:
		}
		_, err = endpoint.Complete(core.SubagentToolResult{RequestID: "slow", CompletedAtMs: 1, IsError: false, Message: "Report delivered"})
		subagentsMust(t, err)
		if reply := <-first; subagentsGet(reply, "result", "message") != "Report delivered" {
			t.Fatalf("reply = %v", reply)
		}
		repeat := handbackReport("repeat")
		type checked struct {
			result *core.SubagentToolResult
			err    error
		}
		repeated := make(chan checked, 1)
		go func() {
			result, err := endpoint.checkHandback(context.Background(), &repeat, nil)
			repeated <- checked{result, err}
		}()
		select {
		case outcome := <-repeated:
			subagentsMust(t, outcome.err)
			if outcome.result != nil {
				t.Fatal("the spent check is not asked again")
			}
		case <-time.After(30 * time.Second):
			t.Fatal("the repeat must not wait for a classifier")
		}
		page, err := core.JevRead(logs, session, nil)
		subagentsMust(t, err)
		if len(page.Decisions) != 1 {
			t.Fatalf("%d decisions: the repeat started another check", len(page.Decisions))
		}
		page, err = core.JevRead(logs, session, &page.Decisions[0].ID)
		subagentsMust(t, err)
		var technical map[string]any
		subagentsMust(t, json.Unmarshal(page.Decisions[0].Technical, &technical))
		if technical["outcome"] != "delivered" || technical["reason"] != "timeout" {
			t.Fatalf("technical = %v", technical)
		}
		close(releaseServer)
		select {
		case <-http:
		case <-time.After(30 * time.Second):
			t.Fatal("the HTTP server never exited")
		}
	})
}

func handbackExpiryEndpoint(t *testing.T) (*SubagentEndpoint, <-chan net.Conn, func()) {
	t.Helper()
	root := t.TempDir()
	client, err := newVerdictClient(VerdictSourceHosted{Endpoint: "http://127.0.0.1/"})
	subagentsMust(t, err)
	accepted := make(chan net.Conn, 1)
	release := make(chan struct{})
	transport := verdictPipeTransport(t, client, accepted, release)
	endpoint, err := SubagentEndpointOpen(root)
	subagentsMust(t, err)
	endpoint.relay = handbackRelayWithClient(t, root, client, nil)
	endpoint.subagentKind = subagentsKind(core.SubagentKindWorker)
	return endpoint, accepted, func() {
		close(release)
		transport.CloseIdleConnections()
		endpoint.relay.Close()
	}
}

func shortHandbackReport() core.SubagentToolRequest {
	report := handbackReport("short")
	ms := time.Now().Add(workermcp.WorkerReplyMargin + time.Second).UnixMilli()
	report.ReplyDeadlineMs = &ms
	return report
}

func TestHandbackExpiryAtGatePreservesCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		endpoint, accepted, cleanup := handbackExpiryEndpoint(t)
		defer cleanup()
		unlock, err := endpoint.handbackGate.lock(context.Background())
		subagentsMust(t, err)
		first := handbackCall(t, endpoint, shortHandbackReport())
		handbackWaitForReference(endpoint, 1)
		time.Sleep(2 * time.Second)
		unlock()
		reply := <-first
		if reply["accepted"] != false || subagentsGet(reply, "result", "is_error") != true || !handbackQueueEmpty(endpoint) {
			t.Fatalf("expired handback = %v", reply)
		}
		endpoint.relay.Write(func(owner *DurableRelay) {
			if len(owner.snapshot.HandbackChecks.Checked) != 0 {
				t.Error("expired handback spent the assignment's classifier check")
			}
		})
		select {
		case socket := <-accepted:
			socket.Close()
			t.Fatal("expired handback reached classifier")
		default:
		}
		fresh := handbackCall(t, endpoint, handbackReport("fresh"))
		select {
		case socket := <-accepted:
			_, err := handbackReadRequest(bufio.NewReader(socket))
			socket.Close()
			subagentsMust(t, err)
		case <-time.After(6 * time.Second):
			t.Fatal("fresh handback never reached classifier")
		}
		synctest.Wait()
		if !handbackQueued(endpoint, "fresh") {
			t.Fatal("fresh handback was not queued after classifier disconnect")
		}
		_, err = endpoint.Complete(core.SubagentToolResult{RequestID: "fresh", CompletedAtMs: 1, Message: "Report delivered"})
		subagentsMust(t, err)
		<-fresh
	})
}

func TestHandbackCheckAdmitsBeforeReplyMargin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		endpoint, accepted, cleanup := handbackExpiryEndpoint(t)
		defer cleanup()
		first := handbackCall(t, endpoint, shortHandbackReport())
		socket := <-accepted
		defer socket.Close()
		_, err := handbackReadRequest(bufio.NewReader(socket))
		subagentsMust(t, err)
		// Cross the admission deadline while the socket remains connected.
		time.Sleep(2 * time.Second)
		response := `{"probabilities":{"unfinished":0.1,"needs_parent_input":0.1,"blocked":0.1,"permitted_stop":0.1,"finished":0.5,"unclear":0.1}}`
		_, err = fmt.Fprintf(socket, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(response), response)
		subagentsMust(t, err)
		reply := <-first
		if reply["accepted"] != true || !handbackQueued(endpoint, "short") {
			t.Fatalf("handback allowed after the reply margin must remain queued: %v", reply)
		}
	})
}
