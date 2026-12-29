// Port of the tests in mj-cli/src/acp.rs.
//
// The fake daemon is hand-written over net/http, as the Rust one is over axum:
// the adapter's job is to say the right things over HTTP, so the tests assert
// the bytes that arrived, not that a method was called. The consumer is the
// far side of two io.Pipe pairs standing in for the adapter's standard input
// and output (Rust's channel-backed Lines transport).

package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/server"
)

// fakeTurn is how the fake daemon should answer one turn.
type fakeTurn struct {
	outcome      string
	finalMessage *string
	// pendingMessage is the question a turn is waiting for, when it is
	// waiting for one.
	pendingMessage *string
	// interruptFails is whether interrupting fails, which is what a cancel
	// racing a dead daemon looks like.
	interruptFails bool
	// runsUntilInterrupted is whether the turn runs until it is interrupted,
	// the way a real turn that outlasts the consumer's patience does. The
	// wait then answers `cancelled`.
	runsUntilInterrupted bool
	// refuses are the sessions whose suspension or destruction the daemon
	// refuses.
	refuses []string
	// startDelay is how long creating a session takes to answer.
	startDelay time.Duration
	// promptDelay is how long the daemon holds a prompt before it becomes a
	// turn, the way it does while a new session's worker attaches.
	promptDelay time.Duration
	// promptWithdrawnOnInterrupt is whether a held prompt is withdrawn by an
	// interrupt, the way the daemon answers an interrupt that arrives during
	// the hold.
	promptWithdrawnOnInterrupt bool
	// interruptsRefused is how many interrupts are refused because there is
	// no turn to stop yet, before one is taken.
	interruptsRefused int
}

// fakeLook is one answer to looking a session up.
type fakeLook struct {
	missing   bool
	lifecycle string
	state     string
	chatPhase string
	err       *string
	// errKind is the failure kind the daemon publishes beside err.
	errKind string
}

var (
	lookMissing    = fakeLook{missing: true}
	lookIdle       = fakeLook{lifecycle: "live", state: "running", chatPhase: "idle"}
	lookStarting   = fakeLook{lifecycle: "starting", state: "provisioning", chatPhase: "idle"}
	lookWorking    = fakeLook{lifecycle: "live", state: "running", chatPhase: "running"}
	lookSuspending = fakeLook{lifecycle: "suspending", state: "suspending", chatPhase: "idle"}
	lookSuspended  = fakeLook{lifecycle: "suspended", state: "suspended", chatPhase: "idle"}
)

// acpFakeDaemon is a daemon that answers one turn and records what it was asked.
type acpFakeDaemon struct {
	turn fakeTurn
	mu   sync.Mutex
	// start, prompt and wait are the bodies the daemon received.
	start  []map[string]any
	prompt []string
	wait   []string
	// interrupts are the sessions interrupted, one entry per request.
	interrupts []string
	// interrupted holds at most one pending interrupt, as tokio's Notify
	// keeps one permit for a notification nobody is waiting for yet.
	interrupted chan struct{}
	// calls is every lifecycle call and lookup, in the order they arrived.
	calls []string
	// looks is what each lookup of a session answers, in turn. The last
	// answer repeats, so a session stays where its script leaves it.
	looks map[string][]fakeLook
}

// startAcpFakeDaemon serves the fake over HTTP and returns a client for it.
func startAcpFakeDaemon(t *testing.T, turn fakeTurn) (*apiClient, *acpFakeDaemon) {
	t.Helper()
	daemon := &acpFakeDaemon{turn: turn, interrupted: make(chan struct{}, 1), looks: map[string][]fakeLook{}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/sessions", daemon.recordStart)
	mux.HandleFunc("GET /api/v1/workspaces", daemon.listWorkspaces)
	mux.HandleFunc("GET /api/v1/sessions/{session_id}", daemon.recordLook)
	mux.HandleFunc("POST /api/v1/sessions/{session_id}/prompt", daemon.recordPrompt)
	mux.HandleFunc("POST /api/v1/sessions/{session_id}/wait", daemon.recordWait)
	mux.HandleFunc("POST /api/v1/sessions/{session_id}/interrupt-turn", daemon.recordInterrupt)
	mux.HandleFunc("POST /api/v1/sessions/{session_id}/suspend", func(w http.ResponseWriter, r *http.Request) {
		daemon.recordLifecycle(w, r, "suspend")
	})
	mux.HandleFunc("POST /api/v1/sessions/{session_id}/destroy", func(w http.ResponseWriter, r *http.Request) {
		daemon.recordLifecycle(w, r, "destroy")
	})
	listening := httptest.NewServer(mux)
	t.Cleanup(listening.Close)
	client, err := newAPIClient(listening.URL, "test-token")
	if err != nil {
		t.Fatalf("build the client: %v", err)
	}
	return client, daemon
}

// script sets what looking sessionID up answers.
func (d *acpFakeDaemon) script(sessionID string, looks ...fakeLook) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.looks[sessionID] = slices.Clone(looks)
}

func (d *acpFakeDaemon) recorded() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.calls)
}

// lifecycleCalls is the lifecycle calls alone, without the lookups between
// them.
func (d *acpFakeDaemon) lifecycleCalls() []string {
	var calls []string
	for _, call := range d.recorded() {
		if !strings.HasPrefix(call, "look ") {
			calls = append(calls, call)
		}
	}
	return calls
}

func (d *acpFakeDaemon) interruptedSessions() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.interrupts)
}

func (d *acpFakeDaemon) prompted() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.prompt)
}

func (d *acpFakeDaemon) waited() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.wait)
}

func (d *acpFakeDaemon) started() []map[string]any {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.start)
}

// notify is Notify::notify_one: one waiter wakes, or one permit is kept.
func (d *acpFakeDaemon) notify() {
	select {
	case d.interrupted <- struct{}{}:
	default:
	}
}

// reply stamps the contract version every documented response carries, and
// the client refuses a server that does not.
func reply(w http.ResponseWriter, status int, body any) {
	w.Header().Set(server.APIVersionHeader, server.APIVersion)
	if body == nil {
		w.WriteHeader(status)
		return
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		panic(err)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(encoded)
}

// fakeSessionJSON is the session shape the API answers, which the fake has to
// honor in full: it is the daemon's contract, not something a test gets to
// simplify.
func fakeSessionJSON(sessionID, lifecycle, state, chatPhase string, err *string, errKind string) map[string]any {
	return map[string]any{
		"error_kind":   errKind,
		"id":           sessionID,
		"workspace_id": "default",
		"title":        "adapter session",
		"harness_kind": "codex",
		"profile_id":   "codex-work",
		"target_id":    "localhost",
		"bundle_id":    "",
		"state":        state,
		"lifecycle":    lifecycle,
		"chat_phase":   chatPhase,
		"is_idle":      lifecycle == "live" && state == "running" && chatPhase == "idle",
		"has_error":    err != nil,
		"error":        err,
		"created_at":   "now",
		"updated_at":   "now",
	}
}

func (d *acpFakeDaemon) recordLook(w http.ResponseWriter, r *http.Request) {
	sessionID := r.PathValue("session_id")
	d.mu.Lock()
	d.calls = append(d.calls, "look "+sessionID)
	script := d.looks[sessionID]
	look := lookMissing
	switch len(script) {
	case 0:
	case 1:
		look = script[0]
	default:
		look = script[0]
		d.looks[sessionID] = script[1:]
	}
	d.mu.Unlock()
	if look.missing {
		reply(w, http.StatusNotFound, map[string]any{"error": "unknown session"})
		return
	}
	reply(w, http.StatusOK, fakeSessionJSON(sessionID, look.lifecycle, look.state, look.chatPhase, look.err, look.errKind))
}

// recordLifecycle records a suspension or a destruction, with the body as it
// arrived, and refuses it for the sessions the turn names.
func (d *acpFakeDaemon) recordLifecycle(w http.ResponseWriter, r *http.Request, operation string) {
	sessionID := r.PathValue("session_id")
	body, err := io.ReadAll(r.Body)
	if err != nil {
		panic(err)
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, body); err != nil {
		panic(fmt.Sprintf("a JSON body: %v", err))
	}
	d.mu.Lock()
	d.calls = append(d.calls, fmt.Sprintf("%s %s %s", operation, sessionID, compact.String()))
	d.mu.Unlock()
	status := http.StatusAccepted
	if slices.Contains(d.turn.refuses, sessionID) {
		status = http.StatusConflict
	}
	reply(w, status, nil)
}

func (d *acpFakeDaemon) recordStart(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		panic(err)
	}
	time.Sleep(d.turn.startDelay)
	d.mu.Lock()
	d.start = append(d.start, body)
	sessionID := fmt.Sprintf("session-%d", len(d.start))
	if _, scripted := d.looks[sessionID]; !scripted {
		d.looks[sessionID] = []fakeLook{lookIdle}
	}
	d.mu.Unlock()
	reply(w, http.StatusOK, map[string]any{"session_id": sessionID, "turn_id": nil})
}

// listWorkspaces answers two workspaces, which is when the daemon refuses to
// pick one itself.
func (d *acpFakeDaemon) listWorkspaces(w http.ResponseWriter, _ *http.Request) {
	workspace := func(id, name string) map[string]any {
		return map[string]any{"id": id, "name": name, "created_at": "now", "last_opened_at": "now", "session_count": 0}
	}
	reply(w, http.StatusOK, map[string]any{"workspaces": []any{workspace("ws-1", "default"), workspace("ws-2", "Release")}})
}

func (d *acpFakeDaemon) recordPrompt(w http.ResponseWriter, r *http.Request) {
	sessionID := r.PathValue("session_id")
	d.mu.Lock()
	d.prompt = append(d.prompt, sessionID)
	d.mu.Unlock()
	if d.turn.promptWithdrawnOnInterrupt {
		select {
		case <-d.interrupted:
		case <-r.Context().Done():
			return
		}
		reply(w, http.StatusConflict, map[string]any{"error": "this prompt was withdrawn: its turn was interrupted before the session could take it"})
		return
	}
	select {
	case <-time.After(d.turn.promptDelay):
	case <-r.Context().Done():
		return
	}
	reply(w, http.StatusOK, map[string]any{"turn_id": 7})
}

func (d *acpFakeDaemon) recordWait(w http.ResponseWriter, r *http.Request) {
	sessionID := r.PathValue("session_id")
	d.mu.Lock()
	d.wait = append(d.wait, sessionID)
	d.mu.Unlock()
	outcome := d.turn.outcome
	if d.turn.runsUntilInterrupted {
		select {
		case <-d.interrupted:
		case <-r.Context().Done():
			return
		}
		outcome = "cancelled"
	}
	// A wait answers with the session's public view as well as the outcome.
	session := fakeSessionJSON(sessionID, "live", "running", "idle", nil, "")
	pending := []any{}
	if d.turn.pendingMessage != nil {
		pending = append(pending, map[string]any{"id": "q1", "message": *d.turn.pendingMessage, "fields": []any{}})
	}
	reply(w, http.StatusOK, map[string]any{
		"outcome":              outcome,
		"final_message":        d.turn.finalMessage,
		"pending_elicitations": pending,
		"session":              session,
	})
}

func (d *acpFakeDaemon) recordInterrupt(w http.ResponseWriter, r *http.Request) {
	sessionID := r.PathValue("session_id")
	d.mu.Lock()
	d.calls = append(d.calls, "interrupt "+sessionID)
	d.interrupts = append(d.interrupts, sessionID)
	refused := len(d.interrupts) <= d.turn.interruptsRefused
	d.mu.Unlock()
	if refused {
		reply(w, http.StatusConflict, nil)
		return
	}
	d.notify()
	status := http.StatusOK
	if d.turn.interruptFails {
		status = http.StatusInternalServerError
	}
	reply(w, status, nil)
}

// acpConsumer is a consumer on the far side of the adapter's standard input
// and output.
type acpConsumer struct {
	t         *testing.T
	toAdapter *io.PipeWriter
	// fromAdapter is every line the adapter wrote, in order.
	fromAdapter chan string
	served      chan error
}

func defaultAcpArgs() acpArgs {
	return acpArgs{onExit: exitPolicyKeep}
}

func connectAcpConsumer(t *testing.T, adapter *acpAdapter) *acpConsumer {
	t.Helper()
	incoming, toAdapter := io.Pipe()
	outgoing, fromPipe := io.Pipe()
	consumer := &acpConsumer{
		t:           t,
		toAdapter:   toAdapter,
		fromAdapter: make(chan string, 1024),
		served:      make(chan error, 1),
	}
	go func() {
		lines := bufio.NewReader(outgoing)
		for {
			line, err := lines.ReadString('\n')
			if line != "" {
				consumer.fromAdapter <- line
			}
			if err != nil {
				return
			}
		}
	}()
	go func() {
		consumer.served <- acpServeOn(context.Background(), adapter, incoming, fromPipe)
	}()
	t.Cleanup(func() { _ = toAdapter.Close() })
	return consumer
}

func (c *acpConsumer) send(message map[string]any) {
	c.t.Helper()
	encoded, err := json.Marshal(message)
	if err != nil {
		c.t.Fatalf("encode a message: %v", err)
	}
	if _, err := c.toAdapter.Write(append(encoded, '\n')); err != nil {
		c.t.Fatalf("the adapter is reading: %v", err)
	}
}

func (c *acpConsumer) request(id uint64, method string, params map[string]any) {
	c.t.Helper()
	c.send(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
}

// response is the adapter's answer to one request, skipping notifications.
func (c *acpConsumer) response(id uint64) map[string]any {
	c.t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case line := <-c.fromAdapter:
			var message map[string]any
			if err := json.Unmarshal([]byte(line), &message); err != nil {
				c.t.Fatalf("a JSON-RPC line: %v: %q", err, line)
			}
			if got, ok := message["id"].(float64); ok && got == float64(id) {
				return message
			}
		case <-deadline:
			c.t.Fatalf("the adapter answers within ten seconds")
		}
	}
}

// initialize completes the handshake every consumer sends before any other
// request.
func (c *acpConsumer) initialize() {
	c.t.Helper()
	c.request(1, "initialize", map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}})
	c.response(1)
}

// openSession starts a session, the way every consumer does before its first
// prompt.
func (c *acpConsumer) openSession() {
	c.t.Helper()
	c.initialize()
	c.request(2, "session/new", map[string]any{"cwd": "/work/project", "mcpServers": []any{}})
	created := c.response(2)
	if got := resultField(created, "sessionId"); got != "session-1" {
		c.t.Fatalf("sessionId = %v, want session-1: %v", got, created)
	}
}

func (c *acpConsumer) prompt(id uint64) {
	c.t.Helper()
	c.request(id, "session/prompt", map[string]any{
		"sessionId": "session-1",
		"prompt":    []any{map[string]any{"type": "text", "text": "work"}},
	})
}

func (c *acpConsumer) cancel() {
	c.t.Helper()
	c.send(map[string]any{"jsonrpc": "2.0", "method": "session/cancel", "params": map[string]any{"sessionId": "session-1"}})
}

func resultField(message map[string]any, field string) any {
	result, _ := message["result"].(map[string]any)
	return result[field]
}

// await polls condition until it holds, for up to ten seconds.
func await(t *testing.T, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// untilPrompted waits until the fake has the prompt, which it may still be
// holding.
func untilPrompted(t *testing.T, daemon *acpFakeDaemon) {
	t.Helper()
	await(t, "the prompt to reach the daemon", func() bool { return len(daemon.prompted()) != 0 })
}

// untilWaiting waits until the fake has seen the turn's wait, so the turn is
// running.
func untilWaiting(t *testing.T, daemon *acpFakeDaemon) {
	t.Helper()
	await(t, "the turn to start waiting", func() bool { return len(daemon.waited()) != 0 })
}

func untilCreationIsObserved(t *testing.T, daemon *acpFakeDaemon) {
	t.Helper()
	await(t, "the adapter to observe the newly admitted session", func() bool {
		return slices.Contains(daemon.recorded(), "look session-1")
	})
}

func TestAcpCreationWaitsForReadinessWhileOtherSessionsCanStart(t *testing.T) {
	client, daemon := startAcpFakeDaemon(t, fakeTurn{outcome: "finished"})
	daemon.script("session-1", lookStarting)
	consumer := connectAcpConsumer(t, newAcpAdapter(context.Background(), defaultAcpArgs(), nil, client))
	consumer.request(1, "initialize", map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}})
	consumer.response(1)
	consumer.request(2, "session/new", map[string]any{"cwd": "/work/project", "mcpServers": []any{}})
	untilCreationIsObserved(t, daemon)
	select {
	case line := <-consumer.fromAdapter:
		t.Fatalf("creation must not answer while provisioning: %s", line)
	case <-time.After(50 * time.Millisecond):
	}
	if prompted := daemon.prompted(); len(prompted) != 0 {
		t.Fatalf("prompted = %v, want none", prompted)
	}

	consumer.request(3, "session/new", map[string]any{"cwd": "/work/another-project", "mcpServers": []any{}})
	if got := resultField(consumer.response(3), "sessionId"); got != "session-2" {
		t.Fatalf("sessionId = %v, want session-2", got)
	}

	daemon.script("session-1", lookIdle)
	if got := resultField(consumer.response(2), "sessionId"); got != "session-1" {
		t.Fatalf("sessionId = %v, want session-1", got)
	}
	consumer.prompt(4)
	if got := resultField(consumer.response(4), "stopReason"); got != "end_turn" {
		t.Fatalf("stopReason = %v, want end_turn", got)
	}
}

func TestStartCommitIsForwardedAndFailurePreventsPromptingWithoutLosingOwnership(t *testing.T) {
	client, daemon := startAcpFakeDaemon(t, fakeTurn{})
	failure := "exact checkout commit is unavailable from origin"
	daemon.script("session-1", fakeLook{lifecycle: "failed", state: "error", chatPhase: "closed", err: &failure})
	args := defaultAcpArgs()
	args.bundle = pointer("product")
	args.at = pointer(strings.Repeat("a", 40))
	args.branch = pointer("town/run-123")
	adapter := newAcpAdapter(context.Background(), args, nil, client)
	_, err := adapter.newSession(context.Background(), "/work/project")
	if err == nil {
		t.Fatal("a failed session started")
	}
	if !strings.Contains(err.Error(), "unavailable") {
		t.Fatalf("error = %v, want it to say the commit is unavailable", err)
	}
	start := daemon.started()[0]
	if start["at"] != strings.Repeat("a", 40) {
		t.Fatalf("at = %v", start["at"])
	}
	if start["branch"] != "town/run-123" {
		t.Fatalf("branch = %v", start["branch"])
	}
	if _, present := start["base"]; present {
		t.Fatalf("base was sent: %v", start)
	}
	if owned := adapter.ownedSessions(); !slices.Equal(owned, []string{"session-1"}) {
		t.Fatalf("owned = %v, want [session-1]", owned)
	}
	if prompted := daemon.prompted(); len(prompted) != 0 {
		t.Fatalf("prompted = %v, want none", prompted)
	}
	check(t, adapter.applyExitPolicy(context.Background()))
}

func TestConsumerDisconnectDuringStartupKeepsTheAdmittedSession(t *testing.T) {
	client, daemon := startAcpFakeDaemon(t, fakeTurn{})
	daemon.script("session-1", lookStarting)
	adapter := newAcpAdapter(context.Background(), defaultAcpArgs(), nil, client)
	consumer := connectAcpConsumer(t, adapter)
	consumer.initialize()
	consumer.request(2, "session/new", map[string]any{"cwd": "/work/project", "mcpServers": []any{}})
	untilCreationIsObserved(t, daemon)
	check(t, consumer.toAdapter.Close())
	select {
	case err := <-consumer.served:
		check(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("disconnect does not wait for provisioning")
	}
	if owned := adapter.ownedSessions(); !slices.Equal(owned, []string{"session-1"}) {
		t.Fatalf("owned = %v, want [session-1]", owned)
	}
	if prompted := daemon.prompted(); len(prompted) != 0 {
		t.Fatalf("prompted = %v, want none", prompted)
	}
}

func TestStartupFailureIsReportedAndTheSessionRemainsOwnedForCleanup(t *testing.T) {
	client, daemon := startAcpFakeDaemon(t, fakeTurn{})
	failure := "container could not start"
	daemon.script("session-1", fakeLook{lifecycle: "failed", state: "error", chatPhase: "closed", err: &failure})
	adapter := newAcpAdapter(context.Background(), defaultAcpArgs(), nil, client)
	_, err := adapter.newSession(context.Background(), "/work/project")
	if err == nil || !strings.Contains(err.Error(), "container could not start") {
		t.Fatalf("error = %v, want the startup failure", err)
	}
	if owned := adapter.ownedSessions(); !slices.Equal(owned, []string{"session-1"}) {
		t.Fatalf("owned = %v, want [session-1]", owned)
	}
	if prompted := daemon.prompted(); len(prompted) != 0 {
		t.Fatalf("prompted = %v, want none", prompted)
	}
}

func TestStartupWaitReportsMissingSessionsAndItsDeadline(t *testing.T) {
	client, daemon := startAcpFakeDaemon(t, fakeTurn{})
	missing := acpWaitForSessionStart(context.Background(), client, "missing", 5*time.Second, 0)
	if missing == nil || !strings.Contains(missing.Error(), "disappeared while starting") {
		t.Fatalf("missing session: %v", missing)
	}
	daemon.script("session-1", lookStarting)
	for _, tc := range []struct{ instance, prefix string }{{"", "mj"}, {"-work", "mj --instance=-work"}} {
		t.Setenv("MJ_INSTANCE", tc.instance)
		timeout := acpWaitForSessionStart(context.Background(), client, "session-1", 50*time.Millisecond, 5*time.Millisecond)
		if timeout == nil || !strings.Contains(timeout.Error(), "did not become ready") ||
			!strings.Contains(timeout.Error(), "`"+tc.prefix+" sessions --session session-1`") {
			t.Fatalf("deadline: %v", timeout)
		}
	}
	if prompted := daemon.prompted(); len(prompted) != 0 {
		t.Fatalf("prompted = %v, want none", prompted)
	}
}

// Hard-won: b4c94833: the inline ACP prompt handler missed cancels until the turn ended.
func TestACancelSentDuringATurnStopsItAndAnswersCancelled(t *testing.T) {
	// The prompt's answer used to be computed inside the message handler, and
	// the connection handles one message at a time, so the cancel was read
	// only after the turn had ended on its own as `end_turn` (F-2).
	client, daemon := startAcpFakeDaemon(t, fakeTurn{runsUntilInterrupted: true})
	consumer := connectAcpConsumer(t, newAcpAdapter(context.Background(), defaultAcpArgs(), nil, client))
	consumer.openSession()
	consumer.prompt(3)
	untilWaiting(t, daemon)

	consumer.cancel()
	answer := consumer.response(3)

	if got := resultField(answer, "stopReason"); got != "cancelled" {
		t.Fatalf("stopReason = %v, want cancelled: %v", got, answer)
	}
	if interrupts := daemon.interruptedSessions(); !slices.Equal(interrupts, []string{"session-1"}) {
		t.Fatalf("interrupts = %v, want [session-1]", interrupts)
	}
}

// Hard-won: 5dafd135: a cancel during a held prompt was reported although the prompt still ran.
func TestACancelSentWhileThePromptIsHeldWithdrawsItAndAnswersCancelled(t *testing.T) {
	// R2-1: a new session's prompt is held until its worker attaches. A
	// cancel in that window withdraws the prompt, so no turn ever runs.
	client, daemon := startAcpFakeDaemon(t, fakeTurn{promptWithdrawnOnInterrupt: true})
	consumer := connectAcpConsumer(t, newAcpAdapter(context.Background(), defaultAcpArgs(), nil, client))
	consumer.openSession()
	consumer.prompt(3)
	untilPrompted(t, daemon)

	consumer.cancel()
	answer := consumer.response(3)

	if got := resultField(answer, "stopReason"); got != "cancelled" {
		t.Fatalf("stopReason = %v, want cancelled: %v", got, answer)
	}
	if waited := daemon.waited(); len(waited) != 0 {
		t.Fatalf("a withdrawn prompt has no turn to wait for: %v", waited)
	}
}

// Hard-won: 5dafd135: the retry stopped before the newly accepted turn became visible.
func TestACancelThatArrivesBeforeItsTurnExistsIsRetriedUntilItStopsTheTurn(t *testing.T) {
	// R2-1: the cancel sent during the hold, and the one sent as the prompt
	// became a turn, both found no turn to stop. The turn then ran to the
	// end, its reply was stored, and the consumer was told `cancelled`.
	client, daemon := startAcpFakeDaemon(t, fakeTurn{
		runsUntilInterrupted: true,
		promptDelay:          300 * time.Millisecond,
		interruptsRefused:    2,
	})
	consumer := connectAcpConsumer(t, newAcpAdapter(context.Background(), defaultAcpArgs(), nil, client))
	consumer.openSession()
	consumer.prompt(3)
	untilPrompted(t, daemon)

	consumer.cancel()
	answer := consumer.response(3)

	if got := resultField(answer, "stopReason"); got != "cancelled" {
		t.Fatalf("stopReason = %v, want cancelled: %v", got, answer)
	}
	if interrupts := daemon.interruptedSessions(); len(interrupts) <= 2 {
		t.Fatalf("the interrupt is sent again until the daemon takes one: %v", interrupts)
	}
}

// Hard-won: b4c94833: disconnect was noticed only after the turn had already completed.
func TestAConsumerThatGoesAwayMidTurnHasItsTurnStopped(t *testing.T) {
	// Closing the pipe used to wait for the running prompt handler, so by the
	// time the adapter looked for turns to stop there were none (F-3).
	client, daemon := startAcpFakeDaemon(t, fakeTurn{runsUntilInterrupted: true})
	consumer := connectAcpConsumer(t, newAcpAdapter(context.Background(), defaultAcpArgs(), nil, client))
	consumer.openSession()
	consumer.prompt(3)
	untilWaiting(t, daemon)

	check(t, consumer.toAdapter.Close())
	select {
	case err := <-consumer.served:
		if err != nil {
			t.Fatalf("a closed pipe is a clean exit: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the adapter exits once its consumer is gone")
	}

	if interrupts := daemon.interruptedSessions(); !slices.Equal(interrupts, []string{"session-1"}) {
		t.Fatalf("interrupts = %v, want [session-1]", interrupts)
	}
}

// Hard-won: b4c94833: ACP ignored --workspace and created against the wrong or ambiguous workspace.
func TestANamedWorkspaceIsTheOneTheSessionIsCreatedIn(t *testing.T) {
	// With two workspaces the daemon will not pick one, so a name the
	// consumer gave on the command line has to reach it (F-1).
	client, daemon := startAcpFakeDaemon(t, fakeTurn{})
	consumer := connectAcpConsumer(t, newAcpAdapter(context.Background(), defaultAcpArgs(), pointer("release"), client))
	consumer.openSession()

	if got := daemon.started()[0]["workspace_id"]; got != "ws-2" {
		t.Fatalf("workspace_id = %v, want ws-2", got)
	}
}

func TestWithoutAWorkspaceTheDaemonChoosesAsItDoesForMjNew(t *testing.T) {
	client, daemon := startAcpFakeDaemon(t, fakeTurn{})
	consumer := connectAcpConsumer(t, newAcpAdapter(context.Background(), defaultAcpArgs(), nil, client))
	consumer.openSession()

	if got := daemon.started()[0]["workspace_id"]; got != nil {
		t.Fatalf("workspace_id = %v, want null", got)
	}
}

func TestAnUnknownWorkspaceIsNamedInTheRefusal(t *testing.T) {
	client, daemon := startAcpFakeDaemon(t, fakeTurn{})
	consumer := connectAcpConsumer(t, newAcpAdapter(context.Background(), defaultAcpArgs(), pointer("nowhere"), client))
	consumer.initialize()
	consumer.request(2, "session/new", map[string]any{"cwd": "/work/project", "mcpServers": []any{}})
	refused := consumer.response(2)

	// Launch finding R5-9: the refusal came as "Internal error" with the text
	// only in `data`, which clients do not show.
	errorObject, _ := refused["error"].(map[string]any)
	message, _ := errorObject["message"].(string)
	if !strings.Contains(message, `unknown workspace "nowhere"`) {
		t.Fatalf("message = %q, want the unknown workspace: %v", message, refused)
	}
	if !strings.Contains(message, "mj workspaces create NAME") {
		t.Fatalf("message = %q, want how to create one: %v", message, refused)
	}
	if started := daemon.started(); len(started) != 0 {
		t.Fatalf("started = %v, want none", started)
	}
}

// Launch finding R5-9: an adapter whose sessions were all refused exited 0
// with nothing on standard error. It now ends with the refusal, which `mj acp`
// prints and turns into exit status 1.
//
// Hard-won: 28f47288: an unknown-workspace refusal was lost when the ACP consumer closed stdin.
func TestAnAdapterThatCreatedNothingEndsWithTheRefusal(t *testing.T) {
	client, _ := startAcpFakeDaemon(t, fakeTurn{})
	consumer := connectAcpConsumer(t, newAcpAdapter(context.Background(), defaultAcpArgs(), pointer("nowhere"), client))
	consumer.initialize()
	consumer.request(2, "session/new", map[string]any{"cwd": "/work/project", "mcpServers": []any{}})
	consumer.response(2)

	check(t, consumer.toAdapter.Close())
	select {
	case err := <-consumer.served:
		if err == nil {
			t.Fatal("an adapter that created nothing reports the refusal")
		}
		if !strings.Contains(err.Error(), `unknown workspace "nowhere"`) {
			t.Fatalf("error = %v, want the unknown workspace", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the adapter leaves when its input closes")
	}
}

// adapterOwning is an adapter that already knows one session, without a
// daemon to create it.
func adapterOwning(sessionID string, client *apiClient) *acpAdapter {
	adapter := newAcpAdapter(context.Background(), defaultAcpArgs(), nil, client)
	adapter.sessions[sessionID] = struct{}{}
	return adapter
}

// adapterWith is an adapter with an exit policy that already knows its
// sessions, and deadlines short enough for a test to run out of.
func adapterWith(client *apiClient, onExit exitPolicy, sessions ...string) *acpAdapter {
	args := defaultAcpArgs()
	args.onExit = onExit
	adapter := newAcpAdapter(context.Background(), args, nil, client)
	adapter.timing = acpExitTiming{
		poll:   5 * time.Millisecond,
		settle: 300 * time.Millisecond,
		finish: 300 * time.Millisecond,
	}
	for _, id := range sessions {
		adapter.sessions[id] = struct{}{}
	}
	return adapter
}

// leave leaves as a consumer that is gone: stop its turns, then apply the
// policy.
func leave(adapter *acpAdapter) error {
	adapter.stopActiveTurns(context.Background())
	return adapter.applyExitPolicy(context.Background())
}

func working(adapter *acpAdapter, sessionID string) {
	adapter.active[sessionID] = struct{}{}
}

func equalCalls(t *testing.T, got, want []string, message string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("%s\n got: %q\nwant: %q", message, got, want)
	}
}

func TestSuspendingStopsTheTurnThenWaitsForTheSuspensionToFinish(t *testing.T) {
	client, daemon := startAcpFakeDaemon(t, fakeTurn{})
	// The daemon answers a suspension when it admits it, so the session is
	// still live on the first look after, and suspended only later.
	daemon.script("session-1", lookIdle, lookIdle, lookSuspending, lookSuspended)
	adapter := adapterWith(client, exitPolicySuspend, "session-1")
	working(adapter, "session-1")

	if err := leave(adapter); err != nil {
		t.Fatalf("the session suspends: %v", err)
	}

	equalCalls(t, daemon.recorded(), []string{
		"interrupt session-1",
		"look session-1",
		`suspend session-1 {"discard_untracked":"None","abort_operations":"None","without_checkpoint":false,"history_only":false}`,
		"look session-1",
		"look session-1",
		"look session-1",
	}, "calls")
}

func TestDestroyingWaitsForTheTurnToStopAndThenForTheSessionToGo(t *testing.T) {
	client, daemon := startAcpFakeDaemon(t, fakeTurn{})
	daemon.script("session-1", lookWorking, lookWorking, lookIdle, lookIdle, lookIdle, lookMissing)
	adapter := adapterWith(client, exitPolicyDestroy, "session-1")
	working(adapter, "session-1")

	if err := leave(adapter); err != nil {
		t.Fatalf("the session is destroyed: %v", err)
	}

	equalCalls(t, daemon.recorded(), []string{
		"interrupt session-1",
		"look session-1",
		"look session-1",
		"look session-1",
		// The look that confirms the session still exists.
		"look session-1",
		`destroy session-1 {}`,
		"look session-1",
		"look session-1",
	}, "destruction waits until the turn is no longer running, and keeps the branch")
}

func TestOnlyARepeatedSignalEndsTheWaitForTheExitPolicy(t *testing.T) {
	for _, test := range []struct {
		signals []string
		// repeat is how long the same signal counts as a duplicate: none of
		// it, so that every repeat is late enough, or longer than the test.
		repeat time.Duration
		forced bool
	}{
		// Ctrl-C reaches the consumer and the adapter together, and the
		// consumer then terminates its agent.
		{signals: []string{"interrupt", "terminate"}},
		// The npm launcher forwards a signal its child got as well.
		{signals: []string{"interrupt", "interrupt"}, repeat: time.Hour},
		{signals: []string{"interrupt", "interrupt", "terminate", "terminate"}, repeat: time.Hour},
		{signals: []string{"interrupt", "interrupt"}, forced: true},
		{signals: []string{"terminate", "terminate"}, forced: true},
		{signals: []string{"interrupt", "terminate", "interrupt"}, forced: true},
	} {
		t.Run(fmt.Sprintf("%s within %s", strings.Join(test.signals, " then "), test.repeat), func(t *testing.T) {
			client, daemon := startAcpFakeDaemon(t, fakeTurn{})
			// The suspension does not end until the script says so.
			daemon.script("session-1", lookIdle, lookSuspending)
			adapter := adapterWith(client, exitPolicySuspend, "session-1")
			adapter.timing.finish = time.Minute
			adapter.timing.repeat = test.repeat
			signals := make(chan string, len(test.signals))
			adapter.termination = func() <-chan string { return signals }
			consumer := connectAcpConsumer(t, adapter)
			consumer.initialize()

			signals <- test.signals[0]
			await(t, "the adapter to ask for the suspension", func() bool { return len(daemon.lifecycleCalls()) == 1 })
			for _, signal := range test.signals[1:] {
				signals <- signal
			}
			if !test.forced {
				await(t, "the adapter to take every signal", func() bool { return len(signals) == 0 })
				watched := len(daemon.recorded())
				await(t, "the adapter to go on watching the suspension", func() bool { return len(daemon.recorded()) >= watched+3 })
				daemon.script("session-1", lookSuspended)
			}

			var err error
			select {
			case err = <-consumer.served:
			case <-time.After(10 * time.Second):
				t.Fatal("the adapter did not leave")
			}
			if !test.forced {
				check(t, err)
				return
			}
			var forced *forcedExit
			if !errors.As(err, &forced) {
				t.Fatalf("error = %v, want a forced exit", err)
			}
			if !strings.Contains(err.Error(), "session-1") {
				t.Fatalf("the session that was left is named: %v", err)
			}
		})
	}
}

func TestATurnThatWillNotStopIsNotDestroyed(t *testing.T) {
	// The suggested retry names the instance the adapter runs in.
	for _, tc := range []struct{ instance, prefix string }{{"", "mj"}, {"-work", "mj --instance=-work"}} {
		t.Setenv("MJ_INSTANCE", tc.instance)
		client, daemon := startAcpFakeDaemon(t, fakeTurn{})
		daemon.script("session-1", lookWorking)
		adapter := adapterWith(client, exitPolicyDestroy, "session-1")
		working(adapter, "session-1")

		err := leave(adapter)
		if err == nil {
			t.Fatal("a running turn is not destroyed")
		}

		message := err.Error()
		if !strings.Contains(message, "session-1") || !strings.Contains(message, "was not destroyed") {
			t.Fatalf("the consumer is told which session was left and why: %s", message)
		}
		if want := "`" + tc.prefix + " destroy --session session-1` removes it"; !strings.Contains(message, want) {
			t.Fatalf("message %q lacks %q", message, want)
		}
		equalCalls(t, daemon.lifecycleCalls(), []string{"interrupt session-1"}, "lifecycle calls")
	}
}

func TestAFailedSuspensionIsReportedRatherThanClaimed(t *testing.T) {
	client, daemon := startAcpFakeDaemon(t, fakeTurn{})
	failure := "the suspension did not finish: the checkpoint failed"
	daemon.script("session-1",
		lookIdle,
		lookSuspending,
		fakeLook{lifecycle: "live", state: "running", chatPhase: "idle", err: &failure, errKind: "close"},
	)
	adapter := adapterWith(client, exitPolicySuspend, "session-1")

	err := leave(adapter)
	if err == nil {
		t.Fatal("a failed suspension is a failure")
	}

	message := err.Error()
	if !strings.Contains(message, "the checkpoint failed") || !strings.Contains(message, "still running") {
		t.Fatalf("the reason and the state the session was left in are both named: %s", message)
	}
}

func TestASuspensionTheDaemonRefusesIsReported(t *testing.T) {
	client, daemon := startAcpFakeDaemon(t, fakeTurn{refuses: []string{"session-1"}})
	daemon.script("session-1", lookIdle)
	adapter := adapterWith(client, exitPolicySuspend, "session-1")

	err := leave(adapter)
	if err == nil {
		t.Fatal("a refused suspension is a failure")
	}

	if !strings.Contains(err.Error(), "suspend session session-1") {
		t.Fatalf("error = %v", err)
	}
}

func TestASuspensionThatDoesNotFinishInTimeIsNotReportedAsDone(t *testing.T) {
	client, daemon := startAcpFakeDaemon(t, fakeTurn{})
	daemon.script("session-1", lookIdle, lookSuspending)
	adapter := adapterWith(client, exitPolicySuspend, "session-1")

	err := leave(adapter)
	if err == nil {
		t.Fatal("an unconfirmed suspension is not a success")
	}

	message := err.Error()
	if !strings.Contains(message, "within") || !strings.Contains(message, "last suspending") {
		t.Fatalf("the consumer learns the outcome is unknown and where it was: %s", message)
	}
}

func TestEverySessionIsRetiredEvenWhenOneFails(t *testing.T) {
	client, daemon := startAcpFakeDaemon(t, fakeTurn{refuses: []string{"session-2"}})
	daemon.script("session-1", lookIdle, lookIdle, lookMissing)
	daemon.script("session-2", lookIdle)
	adapter := adapterWith(client, exitPolicyDestroy, "session-1", "session-2")

	err := leave(adapter)
	if err == nil {
		t.Fatal("one session could not be destroyed")
	}

	message := err.Error()
	if !strings.Contains(message, "session-2") {
		t.Fatalf("the failed session is named: %s", message)
	}
	if strings.Contains(message, "session-1") {
		t.Fatalf("a session that was destroyed is not reported as failed: %s", message)
	}
	var destroyed []string
	for _, call := range daemon.lifecycleCalls() {
		if strings.HasPrefix(call, "destroy ") {
			destroyed = append(destroyed, call)
		}
	}
	slices.Sort(destroyed)
	equalCalls(t, destroyed, []string{`destroy session-1 {}`, `destroy session-2 {}`}, "destroyed")
}

// Hard-won: dd2fb6e5: a pre-admission failed state was mistaken for the outcome of a new exit operation.
func TestAFailedSessionIsNotReportedBeforeItsDestructionIsTakenUp(t *testing.T) {
	// The daemon admits the destruction before it touches the session, so the
	// looks right after still show the failure it was asked to remove.
	client, daemon := startAcpFakeDaemon(t, fakeTurn{})
	failure := "the provision failed"
	failed := fakeLook{lifecycle: "failed", state: "error", chatPhase: "idle", err: &failure}
	daemon.script("session-1", failed, failed, failed, failed, lookMissing)
	adapter := adapterWith(client, exitPolicyDestroy, "session-1")

	if err := leave(adapter); err != nil {
		t.Fatalf("the failed session is destroyed: %v", err)
	}

	equalCalls(t, daemon.lifecycleCalls(), []string{`destroy session-1 {}`}, "lifecycle calls")
}

func TestASessionCreatedAsTheConsumerLeftIsStillRetired(t *testing.T) {
	// The consumer asked for a session and left before the daemon answered.
	// The daemon still created it, so the policy must still reach it.
	client, daemon := startAcpFakeDaemon(t, fakeTurn{startDelay: 100 * time.Millisecond})
	daemon.script("session-1", lookIdle, lookIdle, lookMissing)
	adapter := adapterWith(client, exitPolicyDestroy)
	leaving, leavingNow := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer leavingNow()
	if _, err := adapter.newSession(leaving, "/work/project"); err == nil {
		t.Fatal("the consumer leaves while the creation is still in flight")
	}

	if err := leave(adapter); err != nil {
		t.Fatalf("the session is destroyed: %v", err)
	}

	equalCalls(t, daemon.lifecycleCalls(), []string{`destroy session-1 {}`}, "lifecycle calls")
}

// Hard-won: 5dafd135: the adapter reported cancelled even after the turn had already completed.
func TestATurnThatFinishesBeforeACancelCanStopItReportsEndTurn(t *testing.T) {
	// R2-1: the adapter answered `cancelled` for a turn whose reply had been
	// streamed and stored. A consumer that believes it would discard work
	// that was in fact done. Here the turn finishes normally and every
	// interrupt fails, so nothing stopped it.
	client, daemon := startAcpFakeDaemon(t, fakeTurn{
		outcome:        "finished",
		finalMessage:   pointer("the work finished anyway"),
		interruptFails: true,
	})
	adapter := adapterOwning("session-1", client)
	var sent []string
	notify := func(_ string, message string) error {
		sent = append(sent, message)
		return nil
	}

	adapter.cancel(context.Background(), "session-1")
	stop, err := adapter.turn(context.Background(), "session-1", "hello", notify)
	if err != nil {
		t.Fatalf("the turn runs: %v", err)
	}

	if stop != schema.StopReasonEndTurn {
		t.Fatalf("stop = %v, want end_turn", stop)
	}
	equalCalls(t, sent, []string{"the work finished anyway"}, "sent")
	if interrupts := daemon.interruptedSessions(); len(interrupts) < 2 {
		t.Fatalf("the daemon was asked to stop, and asked again once the prompt became a turn: %v", interrupts)
	}
}

func TestACancelledTurnThatFailsIsStillAnsweredCancelled(t *testing.T) {
	// The specification requires `Cancelled` for a turn the consumer
	// cancelled even when the work underneath fails as it stops.
	client, _ := startAcpFakeDaemon(t, fakeTurn{outcome: "error", finalMessage: pointer("the harness stopped mid-call")})
	adapter := adapterOwning("session-1", client)
	notify := func(string, string) error { return nil }

	adapter.cancel(context.Background(), "session-1")
	stop, err := adapter.turn(context.Background(), "session-1", "hello", notify)
	if err != nil {
		t.Fatalf("the turn runs: %v", err)
	}

	if stop != schema.StopReasonCancelled {
		t.Fatalf("stop = %v, want cancelled", stop)
	}
}

func TestAnInputRequestEndsTheTurnAndNamesWhatItWaitsFor(t *testing.T) {
	client, daemon := startAcpFakeDaemon(t, fakeTurn{
		outcome:        "input_required",
		pendingMessage: pointer("Which branch should I target?"),
	})
	adapter := adapterOwning("session-1", client)
	notify := func(string, string) error { return nil }

	_, err := adapter.turn(context.Background(), "session-1", "hello", notify)
	if err == nil {
		t.Fatal("a program cannot answer a question")
	}

	if !strings.Contains(err.Error(), "Which branch should I target?") {
		t.Fatalf("the consumer is told what the session is waiting for: %v", err)
	}
	equalCalls(t, daemon.interruptedSessions(), []string{"session-1"}, "a turn nobody can answer is ended rather than left waiting")
}

func TestKeepingLeavesEverySessionAsItWas(t *testing.T) {
	client, daemon := startAcpFakeDaemon(t, fakeTurn{})
	adapter := adapterWith(client, exitPolicyKeep, "session-1")
	working(adapter, "session-1")

	if err := leave(adapter); err != nil {
		t.Fatalf("keeping cannot fail: %v", err)
	}

	equalCalls(t, daemon.recorded(), []string{"interrupt session-1"}, "the turn stops, and nothing else happens to the session")
}

func TestLeavingStopsTheTurnsTheConsumerCanNoLongerSee(t *testing.T) {
	client, daemon := startAcpFakeDaemon(t, fakeTurn{})
	adapter := adapterOwning("session-1", client)
	adapter.active["session-1"] = struct{}{}

	adapter.stopActiveTurns(context.Background())

	equalCalls(t, daemon.interruptedSessions(), []string{"session-1"}, "interrupts")
	if !adapter.owns("session-1") {
		t.Fatal("a durable session outlives the consumer that asked for it")
	}
}
