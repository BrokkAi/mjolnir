// Port of the tests in mj-worker-mcp/src/subagent_mcp.rs that serve a fake
// worker on a Unix socket (Rust's #[cfg(unix)] tests).

package workermcp

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// subagentSocket is a socket path in a short temporary directory: a Unix
// socket path must fit in about a hundred bytes, which a test's own
// temporary directory can exceed.
func subagentSocket(t *testing.T) string {
	t.Helper()
	directory, err := os.MkdirTemp("", "mj-subagents")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(directory) })
	return filepath.Join(directory, "subagents.sock")
}

func subagentListen(t *testing.T, socket string) *testLocalListener {
	t.Helper()
	listener := listenLocal(t, socket)
	t.Cleanup(func() { _ = listener.Close() })
	return listener
}

// subagentServeOne accepts one connection, reads its request line and hands
// both to serve, closing the connection afterwards. Its result arrives on
// the returned channel.
func subagentServeOne(listener net.Listener, serve func(conn net.Conn, reader *bufio.Reader, line []byte) error) <-chan error {
	done := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			done <- err
			return
		}
		defer conn.Close()
		reader := bufio.NewReader(conn)
		line, err := reader.ReadBytes('\n')
		if err != nil {
			done <- err
			return
		}
		done <- serve(conn, reader, line)
	}()
	return done
}

func subagentWriteLine(conn net.Conn, value any) error {
	encoded, err := jsonvalue.Marshal(value)
	if err != nil {
		return err
	}
	_, err = conn.Write(append(encoded, '\n'))
	return err
}

func subagentParseLine(line []byte) (any, error) {
	return jsonvalue.Parse([]byte(strings.TrimSpace(string(line))))
}

func TestSpawnWithOnlyStraightforwardSendsStraightforward(t *testing.T) {
	socket := subagentSocket(t)
	listener := subagentListen(t, socket)
	worker := subagentServeOne(listener, func(conn net.Conn, _ *bufio.Reader, line []byte) error {
		var request core.SubagentToolRequest
		if err := json.Unmarshal(line, &request); err != nil {
			return err
		}
		spawn, ok := request.Action.(core.SubagentToolActionSpawn)
		if !ok || spawn.SpawnWorktree == nil || spawn.TaskType != core.SubagentTaskTypeStraightforward || !spawn.NoGithubCredentials {
			return fmt.Errorf("sent %#v", request.Action)
		}
		_, err := conn.Write([]byte(`{"result":{"child_session_id":"child"}}` + "\n"))
		return err
	})
	value, isError, err := testCallWithOptions(socket, nil, core.SubagentMcpRoleParent,
		`{"name":"spawn_worker","arguments":{"task_name":"t","instructions":"i","no_github_credentials":true}}`,
		ProgressSilent(time.Second), 5*time.Second, subagentStraightforwardOnly)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-worker; err != nil {
		t.Fatal(err)
	}
	if isError || subagentText(value, "child_session_id") != "child" {
		t.Fatal(value)
	}
}

// Hard-won: 32d96d199: sessions without delegation could not request push reviews under their own role.
func TestReviewToolsSendDurableActionsThroughTheSameRequestPath(t *testing.T) {
	other := "/other"
	for _, check := range []struct {
		params string
		action core.SubagentToolAction
	}{
		{
			`{"name":"request_review","arguments":{"paths":["/workspace","/other"]}}`,
			core.SubagentToolActionRequestReview{Paths: []string{"/workspace", "/other"}},
		},
		{
			`{"name":"request_review","arguments":{}}`,
			core.SubagentToolActionRequestReview{},
		},
		{
			`{"name":"override_review","arguments":{"overrides":[
				{"finding":"  the parser accepts a bare tab ","reason":" it is a documented extension "},
				{"finding":"error text names the wrong file","reason":"the file is generated"}
			]}}`,
			core.SubagentToolActionOverrideReview{Overrides: []core.ReviewOverride{
				{Finding: "the parser accepts a bare tab", Reason: "it is a documented extension"},
				{Finding: "error text names the wrong file", Reason: "the file is generated"},
			}},
		},
		{
			`{"name":"set_baseline","arguments":{"commit":" abc1234 ","path":"/other"}}`,
			core.SubagentToolActionSetReviewBaseline{Commit: "abc1234", Path: &other},
		},
		{
			`{"name":"set_baseline","arguments":{"commit":"abc1234"}}`,
			core.SubagentToolActionSetReviewBaseline{Commit: "abc1234"},
		},
	} {
		socket := subagentSocket(t)
		listener := subagentListen(t, socket)
		worker := subagentServeOne(listener, func(conn net.Conn, _ *bufio.Reader, line []byte) error {
			var request core.SubagentToolRequest
			if err := json.Unmarshal(line, &request); err != nil {
				return err
			}
			if !reflect.DeepEqual(request.Action, check.action) {
				return fmt.Errorf("sent %#v, want %#v", request.Action, check.action)
			}
			_, err := conn.Write([]byte(`{"result":{"accepted":true}}` + "\n"))
			return err
		})
		value, isError, err := callReview(socket, json.RawMessage(check.params), ProgressSilent(time.Second),
			func(core.SubagentToolAction) time.Duration { return 5 * time.Second })
		if err != nil {
			t.Fatal(err)
		}
		if err := <-worker; err != nil {
			t.Fatal(err)
		}
		if isError || subagentValue(value, "accepted") != true {
			t.Fatal(value)
		}
	}
}

func TestSpawnOrchestratorDispatchesTheNewWireAction(t *testing.T) {
	target := "remote"
	repos := []string{"https://example.com/code.git"}
	directory, at, branch := "/srv/code", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "private"
	for _, tc := range []struct {
		name, fields string
		want         core.SubagentToolActionSpawnOrchestrator
	}{
		{"repos", `"repos":["https://example.com/code.git"]`, core.SubagentToolActionSpawnOrchestrator{Repos: &repos}},
		{"project_directory", `"project_directory":"/srv/code","at":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","branch":"private"`,
			core.SubagentToolActionSpawnOrchestrator{ProjectDirectory: &directory, At: &at, Branch: &branch}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			socket := subagentSocket(t)
			listener := subagentListen(t, socket)
			want := tc.want
			want.TaskName = "plan"
			want.Instructions = "coordinate"
			want.Target = &target
			want.NoGithubCredentials = true
			worker := subagentServeOne(listener, func(conn net.Conn, _ *bufio.Reader, line []byte) error {
				var request core.SubagentToolRequest
				if err := json.Unmarshal(line, &request); err != nil {
					return err
				}
				if !reflect.DeepEqual(request.Action, want) {
					return fmt.Errorf("sent %#v, want %#v", request.Action, want)
				}
				_, err := conn.Write([]byte(`{"result":{"child_session_id":"child"}}` + "\n"))
				return err
			})
			options := DefaultParentTools()
			options.OrchestratorsEnabled = true
			value, isError, err := testCallWithOptions(socket, nil, core.SubagentMcpRoleParent,
				`{"name":"spawn_orchestrator","arguments":{"task_name":"plan","instructions":"coordinate","target":"remote","no_github_credentials":true,`+tc.fields+`}}`,
				ProgressSilent(time.Second), 5*time.Second, options)
			if err != nil {
				t.Fatal(err)
			}
			if err := <-worker; err != nil {
				t.Fatal(err)
			}
			if isError || subagentText(value, "child_session_id") != "child" {
				t.Fatal(value)
			}
		})
	}
}

func TestALargeWorkerReplyArrivesWhole(t *testing.T) {
	socket := subagentSocket(t)
	listener := subagentListen(t, socket)
	report := strings.Repeat("large report λ", 10_000)
	worker := make(chan error, 1)
	go func() {
		worker <- func() error {
			conn, err := listener.Accept()
			if err != nil {
				return err
			}
			defer conn.Close()
			line, err := bufio.NewReader(conn).ReadBytes('\n')
			if err != nil {
				return err
			}
			request, err := subagentParseLine(line)
			if err != nil {
				return err
			}
			message, err := jsonvalue.Marshal(subagentObject("report", report))
			if err != nil {
				return err
			}
			return subagentWriteLine(conn, subagentObject(
				"accepted", true,
				"result", subagentObject(
					"request_id", subagentValue(request, "request_id"),
					"completed_at_ms", 2,
					"is_error", false,
					"message", string(message),
				),
			))
		}()
	}()
	reply, isError, err := subagentCallWithBudget(socket, nil, core.SubagentMcpRoleParent,
		`{"name":"list_agents"}`, ProgressSilent(50*time.Millisecond), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-worker; err != nil {
		t.Fatal(err)
	}
	if isError || subagentText(reply, "report") != report {
		t.Fatal("the large report did not arrive whole")
	}
}

func TestReportBudgetDoesNotFollowFileOrDirectorySymlinks(t *testing.T) {
	directory := t.TempDir()
	reports := filepath.Join(directory, "reports")
	outside := filepath.Join(directory, "outside")
	for _, path := range []string{reports, outside} {
		if err := os.Mkdir(path, 0o777); err != nil {
			t.Fatal(err)
		}
	}
	large, err := os.Create(filepath.Join(outside, "large"))
	if err != nil {
		t.Fatal(err)
	}
	if err := large.Truncate(1_000_000); err != nil {
		t.Fatal(err)
	}
	_ = large.Close()
	for link, target := range map[string]string{
		"directory-link": outside,
		"broken-link":    filepath.Join(outside, "missing"),
	} {
		if err := core.InstallDirectoryLink(target, filepath.Join(reports, link)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := core.InstallObstructingLink(filepath.Join(outside, "large"), filepath.Join(reports, "file-link")); err != nil {
		t.Fatal(err)
	}
	if err := (&childReportBudget{directory: reports, limit: 0}).check(); err != nil {
		t.Fatal(err)
	}
}

// spawnAnsweredByWorker answers one spawn the way a worker does when the
// daemon has not finished it: accepted, no result, and what the worker
// knows about the daemon.
func spawnAnsweredByWorker(t *testing.T, daemon string) (any, bool) {
	t.Helper()
	socket := subagentSocket(t)
	listener := subagentListen(t, socket)
	worker := subagentServeOne(listener, func(conn net.Conn, _ *bufio.Reader, _ []byte) error {
		_, err := conn.Write([]byte(`{"accepted":true,"daemon":` + daemon + "}\n"))
		return err
	})
	value, isError, err := subagentCallWithBudget(socket, nil, core.SubagentMcpRoleParent,
		`{"name":"spawn_worker","arguments":{"task_name":"t","instructions":"i","task_type":"straightforward"}}`,
		ProgressSilent(50*time.Millisecond), 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-worker; err != nil {
		t.Fatal(err)
	}
	return value, isError
}

// answeredByWorker answers one spawn with an arbitrary worker reply,
// shaped like the worker's socketReply.
func answeredByWorker(t *testing.T, reply string) (any, bool) {
	t.Helper()
	socket := subagentSocket(t)
	listener := subagentListen(t, socket)
	worker := subagentServeOne(listener, func(conn net.Conn, _ *bufio.Reader, _ []byte) error {
		_, err := conn.Write([]byte(reply + "\n"))
		return err
	})
	value, isError, err := subagentCallWithBudget(socket, nil, core.SubagentMcpRoleParent,
		`{"name":"spawn_worker","arguments":{"task_name":"t","instructions":"i","task_type":"straightforward"}}`,
		ProgressSilent(50*time.Millisecond), 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-worker; err != nil {
		t.Fatal(err)
	}
	return value, isError
}

// workerReplyWithMessage is a worker reply whose result message is payload,
// encoded as a JSON string.
func workerReplyWithMessage(t *testing.T, accepted bool, payload string) string {
	t.Helper()
	message, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf(`{"accepted":%t,"result":{"is_error":true,"message":%s}}`, accepted, message)
}

// The worker answers a refused daemon-only call with the structured
// daemon_unavailable payload in place of a result; the model must read it
// as a tool error, not as a queued request.
func TestADaemonUnavailableRefusalReachesTheModelAsAToolError(t *testing.T) {
	payload := `{"status":"daemon_unavailable","accepted":false,"tool":"spawn_worker","daemon_disconnected_seconds":45,"will_notify_on_return":true,"error":"Mjolnir is not collecting this session's requests (for 45s), so spawn_worker returned no result and changed nothing. Continue with local work or wait; Mjolnir will notify you via mailbox as soon as the daemon resumes collecting requests so you can retry."}`
	value, isError := answeredByWorker(t, workerReplyWithMessage(t, false, payload))
	if !isError {
		t.Fatal(value)
	}
	if subagentText(value, "status") != "daemon_unavailable" {
		t.Fatal(value)
	}
	if subagentValue(value, "accepted") != false {
		t.Fatal(value)
	}
	if subagentText(value, "tool") != "spawn_worker" {
		t.Fatal(value)
	}
	if !subagentEqualJSON(subagentValue(value, "daemon_disconnected_seconds"), "45") {
		t.Fatal(value)
	}
	if subagentValue(value, "will_notify_on_return") != true {
		t.Fatal(value)
	}
	if !strings.Contains(subagentText(value, "error"), "returned no result and changed nothing") {
		t.Fatal(value)
	}
}

func TestSendMessageToEachRunsConcurrentlyAndPreservesOrderedResults(t *testing.T) {
	socket := subagentSocket(t)
	listener := subagentListen(t, socket)
	type received struct {
		conn    net.Conn
		reader  *bufio.Reader
		request core.SubagentToolRequest
	}
	served := make(chan error, 1)
	go func() {
		requests := make([]received, 0, 3)
		for range 3 {
			conn, err := listener.Accept()
			if err != nil {
				served <- err
				return
			}
			reader := bufio.NewReader(conn)
			line, err := reader.ReadBytes('\n')
			if err != nil {
				_ = conn.Close()
				served <- err
				return
			}
			var request core.SubagentToolRequest
			if err := json.Unmarshal(line, &request); err != nil {
				_ = conn.Close()
				served <- err
				return
			}
			requests = append(requests, received{conn, reader, request})
		}
		// Do not answer any recipient until all three requests have arrived.
		// A serial dispatcher times out its first request before it can reach
		// this point, and the caller below then observes that failed outcome.
		requestIDs := make(map[string]bool, len(requests))
		for _, item := range requests {
			if item.request.RequestID == "" || requestIDs[item.request.RequestID] {
				served <- fmt.Errorf("request IDs must be distinct and non-empty: %q", item.request.RequestID)
				return
			}
			requestIDs[item.request.RequestID] = true
		}
		for i := len(requests) - 1; i >= 0; i-- {
			item := requests[i]
			action, ok := item.request.Action.(core.SubagentToolActionSendMessage)
			if !ok || action.Message != "same message" {
				served <- fmt.Errorf("unexpected action: %#v", item.request.Action)
				return
			}
			var payload string
			switch action.ChildSessionID {
			case "first-recipient":
				reply := fmt.Sprintf(`{"accepted":false,"result":{"request_id":%q,"completed_at_ms":123,"is_error":true,"message":"Sub-agent request was not accepted: this operation's queue is full; retry later."}}`, item.request.RequestID)
				if _, err := item.conn.Write([]byte(reply + "\n")); err != nil {
					served <- err
					return
				}
				_ = item.conn.Close()
				continue
			case "second-recipient":
				payload = fmt.Sprintf(`{"status":"accepted","via":"mailbox","event_key":"subagent-message-%s","child_session_id":"full-second-id","mailbox_delivery":"wake"}`, item.request.RequestID)
			case "third-recipient":
				payload = fmt.Sprintf(`{"status":"accepted","via":"turn","child_session_id":"full-third-id","request_id":"daemon-request-%s"}`, item.request.RequestID)
			default:
				served <- fmt.Errorf("unexpected recipient %q", action.ChildSessionID)
				return
			}
			isError := action.ChildSessionID == "first-recipient"
			message, _ := json.Marshal(payload)
			reply := fmt.Sprintf(`{"accepted":true,"result":{"is_error":%t,"message":%s}}`, isError, message)
			if _, err := item.conn.Write([]byte(reply + "\n")); err != nil {
				served <- err
				return
			}
			_ = item.conn.Close()
		}
		served <- nil
	}()

	params := `{"name":"send_message","arguments":{"session_ids":["first-recipient","second-recipient","third-recipient"],"message":"same message"}}`
	type callResult struct {
		value   any
		isError bool
		err     error
	}
	called := make(chan callResult, 1)
	go func() {
		value, isError, err := subagentCallWithBudget(socket, nil, core.SubagentMcpRoleParent,
			params, ProgressSilent(20*time.Millisecond), 700*time.Millisecond)
		called <- callResult{value, isError, err}
	}()
	var result callResult
	select {
	case result = <-called:
	case <-time.After(2 * time.Second):
		t.Fatal("multi-recipient call did not finish within the concurrency bound")
	}
	if result.err != nil || result.isError {
		t.Fatalf("partial success must not be a tool error: value=%v isError=%t err=%v", result.value, result.isError, result.err)
	}
	select {
	case err := <-served:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the fake worker did not receive every recipient's request")
	}
	results, ok := subagentValue(result.value, "results").([]any)
	if !ok || len(results) != 3 {
		t.Fatalf("unexpected results: %#v", result.value)
	}
	wantRecipients := []string{"first-recipient", "second-recipient", "third-recipient"}
	for _, delivered := range results[1:] {
		if subagentHas(delivered, "accepted") {
			t.Fatalf("a delivered entry must not be marked unaccepted: %#v", delivered)
		}
	}
	for i, want := range wantRecipients {
		if got := subagentText(results[i], "recipient"); got != want {
			t.Fatalf("result %d recipient=%q, want %q", i, got, want)
		}
	}
	if got := subagentText(results[0], "error"); got != "Sub-agent request was not accepted: this operation's queue is full; retry later." ||
		subagentValue(results[0], "accepted") != false {
		t.Fatalf("failure result lost its error: %#v", results[0])
	}
	if subagentText(results[1], "status") != "accepted" || subagentText(results[1], "via") != "mailbox" ||
		subagentText(results[1], "child_session_id") != "full-second-id" || subagentText(results[1], "mailbox_delivery") != "wake" ||
		subagentText(results[1], "event_key") != "subagent-message-"+subagentText(results[1], "request_id") {
		t.Fatalf("mailbox answer fields changed: %#v", results[1])
	}
	if subagentText(results[2], "status") != "accepted" || subagentText(results[2], "via") != "turn" ||
		subagentText(results[2], "child_session_id") != "full-third-id" || !strings.HasPrefix(subagentText(results[2], "request_id"), "daemon-request-") {
		t.Fatalf("turn answer fields changed: %#v", results[2])
	}
}

func TestSendMessageAllFailedBatchAndSingleRecipientShape(t *testing.T) {
	// With no listener nothing is written, so every recipient may be resent.
	socket := filepath.Join(t.TempDir(), "missing.sock")
	value, isError, err := subagentCallWithBudget(socket, nil, core.SubagentMcpRoleParent,
		`{"name":"send_message","arguments":{"session_ids":["one","two"],"message":"hello"}}`,
		ProgressSilent(20*time.Millisecond), 100*time.Millisecond)
	if err != nil || isError {
		t.Fatalf("a batch must not be a tool error: value=%v isError=%t err=%v", value, isError, err)
	}
	results, ok := subagentValue(value, "results").([]any)
	if !ok || len(results) != 2 {
		t.Fatalf("unexpected all-failed result: %#v", value)
	}
	for _, result := range results {
		if subagentValue(result, "accepted") != false ||
			!strings.HasPrefix(subagentText(result, "error"), "Mjolnir was not reached, so this message was not sent; it is safe to resend: connect to the sub-agent socket") {
			t.Fatalf("a connect failure must say the message was not sent: %#v", result)
		}
	}

	// A worker that read the request and closed without a reply may have
	// delivered it: the outcome is unknown and the batch is still not a
	// tool error, which would invite a retry that delivers twice.
	lost := subagentSocket(t)
	lostListener := subagentListen(t, lost)
	closeUnanswered := func(net.Conn, *bufio.Reader, []byte) error { return nil }
	first, second := subagentServeOne(lostListener, closeUnanswered), subagentServeOne(lostListener, closeUnanswered)
	value, isError, err = subagentCallWithBudget(lost, nil, core.SubagentMcpRoleParent,
		`{"name":"send_message","arguments":{"session_ids":["one","two"],"message":"hello"}}`,
		ProgressSilent(20*time.Millisecond), time.Second)
	if err != nil || isError {
		t.Fatalf("a batch must not be a tool error: value=%v isError=%t err=%v", value, isError, err)
	}
	for _, done := range []<-chan error{first, second} {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	results, ok = subagentValue(value, "results").([]any)
	if !ok || len(results) != 2 {
		t.Fatalf("unexpected lost-reply result: %#v", value)
	}
	for _, result := range results {
		if subagentHas(result, "accepted") ||
			!strings.HasPrefix(subagentText(result, "error"), "The exchange with Mjolnir failed, so whether this message went out is unknown; do not resend it automatically: ") {
			t.Fatalf("a lost reply must say its outcome is unknown: %#v", result)
		}
	}

	socket = subagentSocket(t)
	listener := subagentListen(t, socket)
	worker := subagentServeOne(listener, func(conn net.Conn, _ *bufio.Reader, line []byte) error {
		var request core.SubagentToolRequest
		if err := json.Unmarshal(line, &request); err != nil {
			return err
		}
		action, ok := request.Action.(core.SubagentToolActionSendMessage)
		if !ok || action.ChildSessionID != "one" || action.Message != "hello" {
			return fmt.Errorf("unexpected action: %#v", request.Action)
		}
		payload := fmt.Sprintf(`{"status":"accepted","via":"turn","request_id":"%s"}`, request.RequestID)
		message, _ := json.Marshal(payload)
		_, err := fmt.Fprintf(conn, `{"accepted":true,"result":{"is_error":false,"message":%s}}`+"\n", message)
		return err
	})
	value, isError, err = subagentCallWithBudget(socket, nil, core.SubagentMcpRoleParent,
		`{"name":"send_message","arguments":{"session_id":"one","message":"hello"}}`,
		ProgressSilent(20*time.Millisecond), time.Second)
	if err != nil || isError {
		t.Fatalf("single recipient failed: value=%v isError=%t err=%v", value, isError, err)
	}
	if err := <-worker; err != nil {
		t.Fatal(err)
	}
	if subagentHas(value, "results") || subagentText(value, "status") != "accepted" || subagentText(value, "via") != "turn" || !subagentHas(value, "request_id") {
		t.Fatalf("single-recipient answer must stay a plain answer object: %#v", value)
	}
}

func TestSendMessageToEachRespectsWorkerControlSlots(t *testing.T) {
	socket := subagentSocket(t)
	listener := subagentListen(t, socket)
	type openedRequest struct {
		conn    net.Conn
		request core.SubagentToolRequest
	}
	served := make(chan error, 1)
	go func() {
		opened := make([]openedRequest, 0, core.SubagentControlRequestSlots)
		for range core.SubagentControlRequestSlots {
			conn, err := listener.Accept()
			if err != nil {
				served <- err
				return
			}
			line, err := bufio.NewReader(conn).ReadBytes('\n')
			if err != nil {
				_ = conn.Close()
				served <- err
				return
			}
			var request core.SubagentToolRequest
			if err := json.Unmarshal(line, &request); err != nil {
				_ = conn.Close()
				served <- err
				return
			}
			opened = append(opened, openedRequest{conn, request})
		}

		// Keep all slots occupied briefly and reject any attempt to open the
		// extra connection before one of these requests has completed.
		_ = listener.SetDeadline(time.Now().Add(60 * time.Millisecond))
		if extra, err := listener.Accept(); err == nil {
			_ = extra.Close()
			for _, item := range opened {
				_ = item.conn.Close()
			}
			served <- fmt.Errorf("accepted more than %d requests before replying", core.SubagentControlRequestSlots)
			return
		} else if netErr, ok := err.(net.Error); !ok || !netErr.Timeout() {
			for _, item := range opened {
				_ = item.conn.Close()
			}
			served <- fmt.Errorf("slot-bound probe failed: %w", err)
			return
		}
		_ = listener.SetDeadline(time.Time{})
		active := len(opened)
		if active != core.SubagentControlRequestSlots {
			served <- fmt.Errorf("active requests=%d, want %d", active, core.SubagentControlRequestSlots)
			return
		}
		for _, item := range opened {
			action, ok := item.request.Action.(core.SubagentToolActionSendMessage)
			if !ok || action.Message != "bounded batch" || action.ChildSessionID == "" {
				served <- fmt.Errorf("unexpected action: %#v", item.request.Action)
				return
			}
			if err := subagentWriteLine(item.conn, map[string]any{
				"accepted": true,
				"result":   map[string]any{"is_error": false, "message": `{"status":"accepted"}`},
			}); err != nil {
				served <- err
				return
			}
			_ = item.conn.Close()
			active--
		}
		if active != 0 {
			served <- fmt.Errorf("%d requests remained in flight after replies", active)
			return
		}

		// The one request beyond capacity must arrive only after the first
		// batch has been answered and released its slots.
		conn, err := listener.Accept()
		if err != nil {
			served <- err
			return
		}
		line, err := bufio.NewReader(conn).ReadBytes('\n')
		if err != nil {
			_ = conn.Close()
			served <- err
			return
		}
		var request core.SubagentToolRequest
		if err := json.Unmarshal(line, &request); err != nil {
			_ = conn.Close()
			served <- err
			return
		}
		if action, ok := request.Action.(core.SubagentToolActionSendMessage); !ok || action.Message != "bounded batch" || action.ChildSessionID == "" {
			_ = conn.Close()
			served <- fmt.Errorf("unexpected trailing action: %#v", request.Action)
			return
		}
		if err := subagentWriteLine(conn, map[string]any{
			"accepted": true,
			"result":   map[string]any{"is_error": false, "message": `{"status":"accepted"}`},
		}); err != nil {
			_ = conn.Close()
			served <- err
			return
		}
		_ = conn.Close()
		served <- nil
	}()

	recipients := make([]string, core.SubagentControlRequestSlots+1)
	for i := range recipients {
		recipients[i] = fmt.Sprintf("recipient-%02d", i)
	}
	recipientJSON, err := json.Marshal(recipients)
	if err != nil {
		t.Fatal(err)
	}
	params := fmt.Sprintf(`{"name":"send_message","arguments":{"session_ids":%s,"message":"bounded batch"}}`, recipientJSON)
	value, isError, err := subagentCallWithBudget(socket, nil, core.SubagentMcpRoleParent,
		params, ProgressSilent(20*time.Millisecond), time.Second)
	if err != nil || isError {
		t.Fatalf("bounded batch failed: value=%v isError=%t err=%v", value, isError, err)
	}
	// Check the results before waiting for the fake worker: a batch that
	// never sent one recipient leaves it blocked in Accept until cleanup.
	results, ok := subagentValue(value, "results").([]any)
	if !ok || len(results) != len(recipients) {
		t.Fatalf("got %d results, want %d: %#v", len(results), len(recipients), value)
	}
	for i, result := range results {
		if subagentText(result, "recipient") != recipients[i] || subagentText(result, "status") != "accepted" || subagentHas(result, "error") {
			t.Fatalf("recipient %q did not succeed: %#v", recipients[i], result)
		}
	}
	select {
	case err := <-served:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the fake worker did not finish serving the batch")
	}
}

// A request the daemon claimed before it stopped has an unknown outcome.
// The model must see that it was accepted and must not blindly retry it.
func TestADaemonUnavailableOutcomeUnknownReachesTheModelAsAToolError(t *testing.T) {
	payload := `{"status":"daemon_unavailable_outcome_unknown","accepted":true,"claimed":true,"request_id":"claimed-request","tool":"spawn_worker","daemon_disconnected_seconds":45,"will_notify_on_return":true,"error":"The Mjolnir daemon claimed this spawn_worker request before stopping collection, so its outcome is unknown. Do not retry a mutating call; wait for the daemon-return mailbox notification and then inspect state with list_agents."}`
	value, isError := answeredByWorker(t, workerReplyWithMessage(t, true, payload))
	if !isError {
		t.Fatal(value)
	}
	if subagentText(value, "status") != "daemon_unavailable_outcome_unknown" {
		t.Fatal(value)
	}
	if subagentValue(value, "accepted") != true {
		t.Fatal(value)
	}
	if subagentValue(value, "claimed") != true {
		t.Fatal(value)
	}
	if subagentValue(value, "will_notify_on_return") != true {
		t.Fatal(value)
	}
	if !strings.Contains(subagentText(value, "error"), "Do not retry a mutating call") {
		t.Fatal(value)
	}
}

func TestASpawnTheDaemonPickedUpButDidNotFinishIsStillPending(t *testing.T) {
	value, isError := spawnAnsweredByWorker(t, `{"picked_up":true,"last_collected_seconds_ago":2}`)
	if isError || subagentValue(value, "accepted") != true {
		t.Fatal(value)
	}
	if status := subagentValue(value, "status"); status != "pending" {
		t.Fatalf("status = %v", status)
	}
	if subagentText(value, "request_id") == "" {
		t.Fatal(value)
	}
	note := subagentText(value, "note")
	if !strings.Contains(note, "pending_spawns[].request_id") || !strings.Contains(note, "agents[].spawn_request_id") {
		t.Fatal(note)
	}
	if !strings.Contains(note, "picked up this request but has not finished it") || !strings.Contains(note, "list_agents") {
		t.Fatal(note)
	}
}

// subagentSilentWorker takes one request and never answers it.
func subagentSilentWorker(t *testing.T, socket string) {
	t.Helper()
	listener := subagentListen(t, socket)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		reader := bufio.NewReader(conn)
		_, _ = reader.ReadBytes('\n')
		time.Sleep(2 * time.Second)
		_, _ = reader.Read(make([]byte, 1))
	}()
}

// Hard-won: #1037: the shim blocked forever after a lost worker reply.
func TestAnUnansweredCallBecomesAToolErrorInsteadOfHanging(t *testing.T) {
	socket := subagentSocket(t)
	// Fake worker: consume the request, then hold the connection open
	// without ever answering.
	subagentSilentWorker(t, socket)
	options := DefaultParentTools()
	options.OrchestratorsEnabled = true
	started := time.Now()
	value, isError, err := callWithBudgetAndOptions(socket, core.SubagentMcpRoleParent,
		json.RawMessage(`{"name":"spawn_orchestrator","arguments":{"task_name":"audit","instructions":"audit deps"}}`),
		ProgressSilent(50*time.Millisecond),
		func(core.SubagentToolAction) time.Duration { return 200 * time.Millisecond },
		options, nil)
	if err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(started); elapsed >= 1500*time.Millisecond {
		t.Fatalf("the call must give up at its budget, took %v", elapsed)
	}
	if !isError {
		t.Fatal(value)
	}
	if status := subagentValue(value, "status"); status != "confirmation_timed_out" {
		t.Fatalf("status = %v", status)
	}
	if lookup := subagentText(value, "error"); !strings.Contains(lookup, "pending_spawns[].request_id") ||
		!strings.Contains(lookup, "agents[].spawn_request_id") {
		t.Fatal(lookup)
	}
	if subagentText(value, "request_id") == "" {
		t.Fatal(value)
	}
	if refusal := subagentText(value, "error"); !strings.Contains(refusal, "did not answer") ||
		!strings.Contains(refusal, "list_agents") || strings.Contains(refusal, "request_key") {
		t.Fatal(refusal)
	}
}

func TestAChildSendsItsReportAsAHandbackRequest(t *testing.T) {
	for _, configured := range []bool{false, true} {
		childSendsItsReport(t, configured)
	}
}

func childSendsItsReport(t *testing.T, configured bool) {
	t.Helper()
	socket := subagentSocket(t)
	directory := filepath.Dir(socket)
	if configured {
		reports := filepath.Join(directory, "reports")
		if err := os.Mkdir(reports, 0o777); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(reports, "evidence.log"), []byte("evidence"), 0o666); err != nil {
			t.Fatal(err)
		}
		subagentWriteLaunch(t, directory, subagentObject("environment", subagentObject(
			core.ChildReportDirEnv, reports,
			core.ChildReportLimitEnv, "8",
		)))
	}
	listener := subagentListen(t, socket)
	received := make(chan any, 1)
	worker := subagentServeOne(listener, func(conn net.Conn, reader *bufio.Reader, line []byte) error {
		request, err := subagentParseLine(line)
		if err != nil {
			return err
		}
		received <- request
		if err := subagentWriteLine(conn, subagentObject("accepted", true, "result", subagentObject(
			"request_id", subagentValue(request, "request_id"),
			"completed_at_ms", 1,
			"is_error", false,
			"message", `{"delivered":true}`,
		))); err != nil {
			return err
		}
		_, _ = reader.Read(make([]byte, 1))
		return nil
	})
	value, isError, err := subagentCallWithBudget(socket, nil, core.SubagentMcpRoleChild,
		`{"name":"handback","arguments":{"message":"the report"}}`, ProgressSilent(50*time.Millisecond), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if isError || subagentValue(value, "delivered") != true {
		t.Fatal(value)
	}
	request := <-received
	if !subagentEqualJSON(subagentValue(request, "action"), `{"action":"handback","params":{"message":"the report"}}`) {
		t.Fatal(subagentValue(request, "action"))
	}
	if err := <-worker; err != nil {
		t.Fatal(err)
	}
}

// answerAnnouncingWriter observes output after the server owns the
// writer, and announces the response the fake worker is waiting for. The
// writer is the one place that knows a response has been written, so
// releasing the slow call from here orders the two responses by events: no
// sleep, and no assumption about how fast either goroutine runs.
type answerAnnouncingWriter struct {
	mu                sync.Mutex
	written           []byte
	cheapCallAnswered chan struct{}
	announced         bool
}

func (w *answerAnnouncingWriter) Write(data []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.written = append(w.written, data...)
	// The server writes one whole response per call.
	if strings.Contains(string(data), `"id":2`) && !w.announced {
		w.announced = true
		close(w.cheapCallAnswered)
	}
	return len(data), nil
}

func TestASlowToolCallDoesNotBlockALaterOne(t *testing.T) {
	socket := subagentSocket(t)
	cheapCallAnswered := make(chan struct{})
	// Fake worker: reply to any non-spawn call at once, and hold the spawn
	// reply until the cheap call has been answered. Each accepted
	// connection is served on its own goroutine so the held reply cannot
	// serialize the two calls at the socket layer.
	listener := subagentListen(t, socket)
	var served sync.WaitGroup
	for range 2 {
		served.Add(1)
		go func() {
			defer served.Done()
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			reader := bufio.NewReader(conn)
			line, err := reader.ReadBytes('\n')
			if err != nil {
				return
			}
			request, err := subagentParseLine(line)
			if err != nil {
				return
			}
			action := subagentText(request, "action", "action")
			if action == "spawn" {
				select {
				case <-cheapCallAnswered:
				case <-time.After(30 * time.Second):
					t.Error("the cheap call must be answered while the spawn is open")
				}
			}
			if err := subagentWriteLine(conn, subagentObject("accepted", true, "result", subagentObject("action", action))); err != nil {
				return
			}
			// Hold the connection open until the client has read the reply,
			// mirroring the real worker's serve_one.
			_, _ = reader.Read(make([]byte, 1))
		}()
	}
	// The slow spawn is sent first, the cheap list_agents second. Only
	// concurrent dispatch can answer the cheap call first, because the
	// spawn's reply is released by that answer being written. A dispatcher
	// that ran the calls in order would answer the spawn first - nothing
	// releases it, so it would fall back to its own budget - and the two
	// responses would come back the other way round.
	input := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"spawn_worker","arguments":{"task_name":"slow","instructions":"work","task_type":"straightforward"}}}` + "\n" +
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list_agents"}}` + "\n"
	writer := &answerAnnouncingWriter{cheapCallAnswered: cheapCallAnswered}
	if err := subagentRun(strings.NewReader(input), writer, socket, nil, core.SubagentMcpRoleParent); err != nil {
		t.Fatal(err)
	}
	// The server has answered both calls, so every connection it made has
	// been accepted. Rust never joins its fake worker; closing the listener
	// ends an Accept no call will satisfy, so a call refused before it
	// connects fails the order check below instead of hanging here.
	_ = listener.Close()
	served.Wait()
	writer.mu.Lock()
	text := string(writer.written)
	writer.mu.Unlock()
	// Progress notifications carry no id; only the two responses do.
	var answered []int64
	for _, line := range subagentLines(text) {
		response, err := jsonvalue.Parse([]byte(line))
		if err != nil {
			continue
		}
		if id, ok := subagentValue(response, "id").(int64); ok {
			answered = append(answered, id)
		}
	}
	if len(answered) != 2 || answered[0] != 2 || answered[1] != 1 {
		t.Fatalf("the cheap list_agents response must be written before the slow spawn: %s", text)
	}
}

// A close is not finished when it is taken: the child is checkpointed, its
// transcript sealed and its process tree torn down, and until that ends
// the child still holds its share of the target's processes. Answering
// "accepted" let a parent spawn the replacement child on top of the one
// leaving, which exhausted a container's process slots (#1087). An
// unconfirmed close must say it is still closing and name the tool that can
// observe the child being gone.
// Hard-won: #1087: premature close completion let replacement process trees overlap.
func TestAnUnconfirmedCloseSaysItIsStillClosingRatherThanAccepted(t *testing.T) {
	socket := subagentSocket(t)
	// Fake worker: take the close and never confirm it.
	subagentSilentWorker(t, socket)
	value, isError, err := subagentCallWithBudget(socket, nil, core.SubagentMcpRoleParent,
		`{"name":"close","arguments":{"child_session_id":"c1"}}`, ProgressSilent(50*time.Millisecond), 200*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if isError {
		t.Fatalf("an unconfirmed close is an answer with a next step, not a tool error: %v", value)
	}
	if subagentText(value, "status") != "still_closing" || subagentValue(value, "closed") != false || subagentText(value, "child_session_id") != "c1" {
		t.Fatal(value)
	}
	next := subagentText(value, "next_action")
	if !strings.Contains(next, "list_agents") || !strings.Contains(next, "stopped") || !strings.Contains(next, "replacement") {
		t.Fatal(next)
	}
}

// A dry-run close parses and reaches the worker like any other close; a
// non-boolean dry_run is refused before anything is sent. An unanswered
// preview must not borrow the still_closing reply: a dry run never stops
// the child, so wait-for-stop guidance would leave the parent waiting
// forever. It answers dry_run_unanswered instead, on both the timeout
// and the acknowledged-but-unanswered paths.
func TestCloseDryRunArgumentsAreAcceptedAndValidated(t *testing.T) {
	checkUnanswered := func(value any, isError bool) {
		t.Helper()
		if !isError {
			t.Fatalf("an unanswered dry-run preview is a tool error: %v", value)
		}
		if subagentText(value, "status") != "dry_run_unanswered" || subagentValue(value, "closed") != false || subagentValue(value, "dry_run") != true || subagentText(value, "child_session_id") != "c1" {
			t.Fatal(value)
		}
		note := subagentText(value, "note")
		if !strings.Contains(note, "Nothing was changed") || !strings.Contains(note, "dry_run again") {
			t.Fatalf("note = %q, want nothing-changed plus a safe retry", note)
		}
		if next := subagentText(value, "next_action"); strings.Contains(next, "stopping") || strings.Contains(next, "replacement") {
			t.Fatalf("next_action %q carries wait-for-stop guidance for a dry run", next)
		}
	}

	socket := subagentSocket(t)
	// Fake worker: take the close and never confirm it.
	subagentSilentWorker(t, socket)
	value, isError, err := subagentCallWithBudget(socket, nil, core.SubagentMcpRoleParent,
		`{"name":"close","arguments":{"child_session_id":"c1","dry_run":true}}`, ProgressSilent(50*time.Millisecond), 200*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	checkUnanswered(value, isError)

	// Fake worker: acknowledge the preview without ever answering it.
	ackSocket := subagentSocket(t)
	listener := subagentListen(t, ackSocket)
	worker := subagentServeOne(listener, func(conn net.Conn, reader *bufio.Reader, _ []byte) error {
		if _, err := conn.Write([]byte(`{"accepted":true}` + "\n")); err != nil {
			return err
		}
		_, _ = reader.Read(make([]byte, 1))
		return nil
	})
	value, isError, err = subagentCallWithBudget(ackSocket, nil, core.SubagentMcpRoleParent,
		`{"name":"close","arguments":{"child_session_id":"c1","dry_run":true}}`, ProgressSilent(50*time.Millisecond), 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	checkUnanswered(value, isError)
	if err := <-worker; err != nil && err != io.EOF {
		t.Fatal(err)
	}

	if _, _, err := subagentCallWithBudget(socket, nil, core.SubagentMcpRoleParent,
		`{"name":"close","arguments":{"child_session_id":"c1","dry_run":"yes"}}`, ProgressSilent(50*time.Millisecond), 200*time.Millisecond); err == nil {
		t.Fatal("a non-boolean dry_run was accepted")
	}
}

// A close only answers once Mjolnir has confirmed it, so the confirmed
// answer is the one a parent may act on. Nothing may manufacture an
// "accepted" answer while the close is still outstanding.
// Hard-won: #1087: close was reported finished while teardown was still running.
func TestACloseAnswersOnlyOnceMjolnirConfirmsTheChildIsGone(t *testing.T) {
	socket := subagentSocket(t)
	childIsGone := make(chan struct{})
	// Fake worker: hold the close until the test says the child is gone.
	listener := subagentListen(t, socket)
	worker := subagentServeOne(listener, func(conn net.Conn, reader *bufio.Reader, _ []byte) error {
		<-childIsGone
		if _, err := conn.Write([]byte(`{"accepted":true,"result":{"is_error":false,"message":"{\"child_session_id\":\"c1\",\"closed\":true}"}}` + "\n")); err != nil {
			return err
		}
		_, _ = reader.Read(make([]byte, 1))
		return nil
	})
	type answer struct {
		value   any
		isError bool
		err     error
	}
	answered := make(chan answer, 1)
	go func() {
		value, isError, err := subagentCallWithBudget(socket, nil, core.SubagentMcpRoleParent,
			`{"name":"close","arguments":{"child_session_id":"c1"}}`, ProgressSilent(50*time.Millisecond), 30*time.Second)
		answered <- answer{value, isError, err}
	}()
	// The close cannot have been answered yet: the only reply it can get is
	// the one the fake worker is still holding.
	select {
	case <-answered:
		t.Fatal("the close answered before the child was gone")
	default:
	}
	close(childIsGone)
	result := <-answered
	if result.err != nil {
		t.Fatal(result.err)
	}
	if result.isError || subagentValue(result.value, "closed") != true {
		t.Fatal(result.value)
	}
	if err := <-worker; err != nil && err != io.EOF {
		t.Fatal(err)
	}
}

// Only an explicit control-lane refusal makes replay safe.
func TestSubagentRetryRequiresExplicitControlLaneRefusal(t *testing.T) {
	const refusal = `"result":{"is_error":true,"message":"Sub-agent request was not accepted: this operation's queue is full; retry later."}`
	for _, tc := range []struct {
		name  string
		reply string
		retry bool
	}{
		{"full", `{"accepted":false,"control_lane_full":true,` + refusal + `}`, true},
		{"margin exhausted", `{"accepted":false,"control_lane_full":true,` + refusal + `}`, false},
		{"same message", `{"accepted":false,` + refusal + `}`, false},
		{"other refusal", `{"accepted":false,"control_lane_full":false}`, false},
		{"nested", `{"accepted":false,"result":{"control_lane_full":true}}`, false},
		{"string marker", `{"accepted":false,"control_lane_full":"true"}`, false},
		{"missing acceptance", `{"control_lane_full":true}`, false},
		{"string acceptance", `{"accepted":"false","control_lane_full":true}`, false},
		{"accepted", `{"accepted":true,"control_lane_full":true}`, false},
		{"lost answer", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			socket := subagentSocket(t)
			listener := subagentListen(t, socket)
			var first, second core.SubagentToolRequest
			var retry <-chan error
			worker := subagentServeOne(listener, func(conn net.Conn, _ *bufio.Reader, line []byte) error {
				if err := json.Unmarshal(line, &first); err != nil {
					return err
				}
				// Answer even an unexpected replay so the test never waits out ReplyTimeout.
				retry = subagentServeOne(listener, func(conn net.Conn, _ *bufio.Reader, line []byte) error {
					if err := json.Unmarshal(line, &second); err != nil {
						return err
					}
					_, err := io.WriteString(conn, `{"accepted":true,"result":"retried"}`+"\n")
					return err
				})
				if tc.reply == "" {
					return nil
				}
				_, err := io.WriteString(conn, tc.reply+"\n")
				return err
			})
			created := core.EpochMillis()
			request := core.SubagentToolRequest{
				RequestID:   "original",
				CreatedAtMs: created,
				Action:      core.SubagentToolActionSetReviewBaseline{Commit: "abc1234"},
			}
			timeout := ReplyTimeout
			if tc.name == "margin exhausted" {
				timeout = WorkerReplyMargin
			}
			deadline := created + timeout.Milliseconds()
			reply, answered, err := send(socket, &request, timeout, ProgressSilent(time.Second))
			if workerErr := <-worker; workerErr != nil {
				t.Fatal(workerErr)
			}
			_ = listener.listener.Close()
			retryErr := <-retry
			if !tc.retry {
				if retryErr == nil || second.RequestID != "" {
					t.Fatalf("unexpected replay: %+v", second)
				}
				if tc.reply == "" {
					if err == nil || answered {
						t.Fatalf("lost answer: reply=%v err=%v", reply, err)
					}
				} else if err != nil || !answered {
					t.Fatalf("reply=%v answered=%v err=%v", reply, answered, err)
				}
				return
			}
			if retryErr != nil || err != nil || !answered || subagentText(reply, "result") != "retried" {
				t.Fatalf("retry=%v reply=%v answered=%v err=%v", retryErr, reply, answered, err)
			}
			if first.RequestID != "original" || first.CreatedAtMs != created || first.ReplyDeadlineMs != nil ||
				second.RequestID != first.RequestID || second.CreatedAtMs != first.CreatedAtMs ||
				second.ReplyDeadlineMs == nil || *second.ReplyDeadlineMs != deadline {
				t.Fatalf("first=%+v retry=%+v want deadline=%d", first, second, deadline)
			}
		})
	}
}

type subagentEOFReader struct {
	*io.PipeReader
	closed chan struct{}
}

func (r subagentEOFReader) Close() error {
	close(r.closed)
	return r.PipeReader.Close()
}

func TestSendMessageEOFDrainsFirstAttemptsAndClosesWrittenRetries(t *testing.T) {
	t.Run("single", func(t *testing.T) { testSendMessageEOF(t, false) })
	t.Run("batch", func(t *testing.T) { testSendMessageEOF(t, true) })
}

func testSendMessageEOF(t *testing.T, batch bool) {
	socket := subagentSocket(t)
	listener := subagentListen(t, socket)
	deadline := time.Now().Add(10 * time.Second)
	if err := listener.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	reader, input := io.Pipe()
	defer input.Close()
	stdin := subagentEOFReader{reader, make(chan struct{})}
	var output subagentContractWriter
	done := make(chan error, 1)
	go func() {
		done <- subagentRun(stdin, &output, socket, nil, core.SubagentMcpRoleParent)
	}()
	recipient := `"session_id":"retry"`
	frames := 2
	if batch {
		recipient = `"session_ids":["first","retry"]`
		frames++
	}
	if _, err := fmt.Fprintf(input, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"send_message","arguments":{%s,"message":"hello"}}}`+"\n", recipient); err != nil {
		t.Fatal(err)
	}

	// In the batch, hold one first attempt open while the other recipient retries.
	const full = `{"accepted":false,"control_lane_full":true,"result":{"is_error":true,"message":"queue full"}}`
	var first net.Conn
	var retry *bufio.Reader
	var requestID string
	for range frames {
		conn, err := listener.Accept()
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if err := conn.SetDeadline(deadline); err != nil {
			t.Fatal(err)
		}
		r := bufio.NewReader(conn)
		line, err := r.ReadBytes('\n')
		if err != nil {
			t.Fatal(err)
		}
		var request core.SubagentToolRequest
		if err := json.Unmarshal(line, &request); err != nil {
			t.Fatal(err)
		}
		switch request.Action.(core.SubagentToolActionSendMessage).ChildSessionID {
		case "first":
			first = conn
		case "retry":
			if request.ReplyDeadlineMs != nil {
				if requestID == "" || request.RequestID != requestID {
					t.Fatalf("retry request id %q, original %q", request.RequestID, requestID)
				}
				retry = r
			} else {
				requestID = request.RequestID
				if _, err := fmt.Fprintln(conn, full); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	if (batch && first == nil) || retry == nil {
		t.Fatal("expected a first attempt and a written retry")
	}
	if err := input.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-stdin.closed:
	case <-time.After(time.Until(deadline)):
		t.Fatal("Serve did not close stdin on EOF")
	}
	replay := subagentServeOne(listener, func(net.Conn, *bufio.Reader, []byte) error {
		return nil
	})
	if batch {
		if _, err := fmt.Fprintln(first, full); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := retry.ReadByte(); err != io.EOF {
		t.Fatalf("expected the unanswered retry to close on EOF, got %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Until(deadline)):
		t.Fatal("send_message did not finish on EOF")
	}
	_ = listener.listener.Close()
	if <-replay == nil {
		t.Fatal("replayed a refused message after EOF")
	}
	reply := subagentReplyByID(t, subagentReplies(t, output.String()), 1)
	result := subagentValue(reply, "result", "structuredContent")
	if batch {
		results, _ := subagentValue(result, "results").([]any)
		if len(results) != 2 || subagentValue(results[0], "accepted") != false || subagentText(results[0], "error") != "queue full" {
			t.Fatalf("lost the known refusal: %s", output.String())
		}
		result = results[1]
	} else if subagentValue(reply, "result", "isError") != true {
		t.Fatalf("expected a tool error: %s", output.String())
	}
	message := subagentText(result, "error")
	if subagentHas(result, "accepted") || subagentText(result, "request_id") != requestID ||
		!strings.Contains(message, "unknown") || !strings.Contains(strings.ToLower(message), "do not resend") ||
		(!strings.Contains(message, "read the sub-agent reply:") && !strings.Contains(message, "sub-agent socket closed without a reply")) {
		t.Fatalf("expected unknown delivery, warning and socket cause for %q: %s", requestID, output.String())
	}
}

func TestSubagentRetryPreservesLastRefusalOnlyBeforeWrite(t *testing.T) {
	for _, tc := range []struct {
		name    string
		replies []string
	}{
		{"unsent", []string{"first"}},
		{"unsent after two refusals", []string{"first", "latest"}},
		{"lost after write", []string{"first", ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			socket := subagentSocket(t)
			listener := subagentListen(t, socket)
			done := make(chan error, 1)
			go func() {
				for i, message := range tc.replies {
					err := <-subagentServeOne(listener, func(conn net.Conn, _ *bufio.Reader, _ []byte) error {
						// Close before answering so the next dial must fail.
						if i == len(tc.replies)-1 {
							if err := listener.listener.Close(); err != nil {
								return err
							}
						}
						if message == "" {
							return nil
						}
						_, err := fmt.Fprintf(conn, `{"accepted":false,"control_lane_full":true,"result":%q}`+"\n", message)
						return err
					})
					if err != nil {
						done <- err
						return
					}
				}
				done <- nil
			}()
			request := core.SubagentToolRequest{RequestID: "original", CreatedAtMs: core.EpochMillis(), Action: core.SubagentToolActionSetReviewBaseline{Commit: "abc1234"}}
			reply, answered, err := send(socket, &request, WorkerReplyMargin+5*time.Second, ProgressSilent(time.Second))
			_ = listener.listener.Close()
			if workerErr := <-done; workerErr != nil {
				t.Fatal(workerErr)
			}
			want := tc.replies[len(tc.replies)-1]
			if want == "" {
				var unsent requestNotSentError
				if answered || err == nil || errors.As(err, &unsent) {
					t.Fatalf("expected unknown outcome, reply=%v err=%v", reply, err)
				}
			} else if err != nil || !answered || subagentText(reply, "result") != want {
				t.Fatalf("want %q refusal, reply=%v answered=%v err=%v", want, reply, answered, err)
			}
		})
	}
}

func TestSubagentLostReplyGuidance(t *testing.T) {
	for _, tc := range []struct {
		name, field, advice string
		action              core.SubagentToolAction
		isError             bool
	}{
		{"close", "next_action", "list_agents", core.SubagentToolActionCloseAgent{ChildSessionID: "child"}, false},
		{"preview", "note", "dry_run again", core.SubagentToolActionCloseAgent{ChildSessionID: "child", DryRun: true}, true},
		{"handback", "error", "same report", core.SubagentToolActionHandback{Message: "done"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			socket := subagentSocket(t)
			var request core.SubagentToolRequest
			worker := subagentServeOne(subagentListen(t, socket), func(_ net.Conn, _ *bufio.Reader, line []byte) error {
				return json.Unmarshal(line, &request)
			})
			reply, isError, refused, err := subagentMCPExecuteNoting(socket, tc.action, ProgressSilent(time.Second), func(core.SubagentToolAction) time.Duration { return 5 * time.Second })
			if err != nil {
				t.Fatal(err)
			}
			if err := <-worker; err != nil {
				t.Fatal(err)
			}
			if refused || isError != tc.isError || subagentHas(reply, "accepted") ||
				subagentText(reply, "request_id") != request.RequestID || !strings.Contains(subagentText(reply, tc.field), tc.advice) {
				t.Fatalf("lost reply: %#v, isError=%v refused=%v", reply, isError, refused)
			}
		})
	}
}
