// Port of the tests of mj-server/src/server/tests.rs that reach API handlers
// other units fill: the background task stop route, the retired quota
// preferences route and the recovery destroy route.

package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// viewerStopTaskCall is the `stop_background_task` request a test answers
// (`StopTaskCall`).
type viewerStopTaskCall struct {
	sessionID        string
	backgroundTaskID string
	reply            *oneshotSender[InnerResult[unit, BackgroundTaskStopFailure]]
}

// stopBackend answers `stop_background_task` through a channel.
type stopBackend struct {
	viewerTestBackend
	stops async.MpscSender[viewerStopTaskCall]
}

func (b *stopBackend) StopBackgroundTask(ctx context.Context, sessionID, backgroundTaskID string) (InnerResult[unit, BackgroundTaskStopFailure], error) {
	return captureViewerCall(ctx, b.stops, func(reply *oneshotSender[InnerResult[unit, BackgroundTaskStopFailure]]) viewerStopTaskCall {
		return viewerStopTaskCall{sessionID: sessionID, backgroundTaskID: backgroundTaskID, reply: reply}
	})
}

// newBackgroundStopApp is `app_with_background_stop_receiver`.
func newBackgroundStopApp(t *testing.T, canStop bool) (http.Handler, *async.MpscReceiver[viewerStopTaskCall]) {
	t.Helper()
	snapshot := sampleSnapshot()
	snapshot.Sessions.Rows.GetMut("session-1").BackgroundTasks = []ViewerBackgroundTask{{
		ID:          "terminal:background-1",
		Command:     "cargo test",
		StartedAtMs: 1_000,
		CanStop:     canStop,
	}}
	server := newTestServer(t, snapshot)
	stopTx, stops := async.NewMpsc[viewerStopTaskCall](8)
	server.options.SetSubagentBackend(&stopBackend{stops: stopTx})
	server.options.SetAPIToken("test-api-token")
	return serve(server.options), stops
}

// requireStopHandler skips the test while stopBackgroundTask is a stub. The
// request runs on a goroutine of its own, where a stub's panic cannot be
// recovered into a skip, so the handler is probed on the test's goroutine.
func requireStopHandler(t *testing.T) {
	t.Helper()
	defer skipIfUnported(t)
	probe := httptest.NewRequest(http.MethodPost, stopTaskPath, nil)
	func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				if text, ok := recovered.(string); ok && strings.HasPrefix(text, "unported:") {
					panic(recovered)
				}
			}
		}()
		_, _ = stopBackgroundTask(context.Background(), &serverState{}, probe)
	}()
}

const stopTaskPath = "/api/v1/sessions/session-1/background-tasks/stop"
const stopTaskBody = `{"background_task_id":"terminal:background-1"}`

func TestApiBackgroundTaskStopAuthenticatesAndReusesTaskAdmission(t *testing.T) {
	requireStopHandler(t)
	app, requests := newBackgroundStopApp(t, true)
	response := postJSON(app, stopTaskPath, nil, stopTaskBody)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", response.Code)
	}
	if got := response.Header().Get(APIVersionHeader); got != "1" {
		t.Fatalf("%s = %q, want 1", APIVersionHeader, got)
	}
	if !noCall(requests) {
		t.Fatal("an unauthenticated request reached the controller")
	}

	for _, route := range []string{"/api/v1/sessions", "/api/v1/sessions/session-1"} {
		response := request(app, http.MethodGet, route, bearerHeader("test-api-token"), "")
		session := jsonBody(t, response)
		if route == "/api/v1/sessions" {
			session = session["sessions"].([]any)[0].(map[string]any)
		}
		task := session["background_tasks"].([]any)[0].(map[string]any)
		if task["id"] != "terminal:background-1" || task["can_stop"] != true {
			t.Fatalf("%s: background task = %v", route, task)
		}
	}

	done := startViewerRequest(app, http.MethodPost, stopTaskPath,
		map[string]string{"Authorization": "Bearer test-api-token", "Content-Type": "application/json"}, stopTaskBody)
	call := receiveCall(t, requests, "the stop request")
	if call.sessionID != "session-1" || call.backgroundTaskID != "terminal:background-1" {
		t.Fatalf("call = %+v", call)
	}
	select {
	case <-done:
		t.Fatal("HTTP acknowledgement must wait for the actor")
	case <-time.After(100 * time.Millisecond):
	}
	call.reply.Send(InnerOk[unit, BackgroundTaskStopFailure](unit{}))
	if response := awaitResponse(t, done); response.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", response.Code)
	}

	app, requests = newBackgroundStopApp(t, false)
	response = postJSON(app, stopTaskPath, bearerHeader("test-api-token"), stopTaskBody)
	if response.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409", response.Code)
	}
	if !noCall(requests) {
		t.Fatal("a task that cannot stop reached the controller")
	}
}

func TestBackgroundTaskStopValidatesTheSnapshotAndWaitsForAcknowledgement(t *testing.T) {
	requireStopHandler(t)
	app, requests := newBackgroundStopApp(t, true)
	cookie := loginCookie(t, app)
	done := startViewerRequest(app, http.MethodPost, stopTaskPath,
		map[string]string{"Cookie": cookie, "Content-Type": "application/json"}, stopTaskBody)
	call := receiveCall(t, requests, "the stop request")
	if call.sessionID != "session-1" || call.backgroundTaskID != "terminal:background-1" {
		t.Fatalf("call = %+v", call)
	}
	call.reply.Send(InnerOk[unit, BackgroundTaskStopFailure](unit{}))
	if response := awaitResponse(t, done); response.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", response.Code)
	}

	app, requests = newBackgroundStopApp(t, false)
	cookie = loginCookie(t, app)
	response := postJSON(app, stopTaskPath, cookieHeader(cookie), stopTaskBody)
	if response.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409", response.Code)
	}
	if !noCall(requests) {
		t.Fatal("a task that cannot stop reached the controller")
	}
}

func TestBackgroundTaskStopReportsProviderFailureWithoutLeakingDetails(t *testing.T) {
	requireStopHandler(t)
	app, requests := newBackgroundStopApp(t, true)
	cookie := loginCookie(t, app)
	done := startViewerRequest(app, http.MethodPost, stopTaskPath,
		map[string]string{"Cookie": cookie, "Content-Type": "application/json"}, stopTaskBody)
	call := receiveCall(t, requests, "the stop request")
	call.reply.Send(InnerErr[unit, BackgroundTaskStopFailure](BackgroundTaskStopFailureProvider))
	response := awaitResponse(t, done)
	if response.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", response.Code)
	}
	if got := response.Body.String(); got != `{"error":"the provider could not stop this background task"}` {
		t.Fatalf("body = %s", got)
	}
}

func TestRetiredQuotaPreferencesEndpointAcceptsOldAndEmptyRequests(t *testing.T) {
	options := detachedOptions(t)
	options.SetLoopbackToken("terminal-test-token")
	app := serve(options)
	for _, body := range []string{`{"prefer":["codex"]}`, `{}`} {
		response := postJSON(app, "/api/v1/terminal/quota/preferences", bearerHeader("terminal-test-token"), body)
		if response.Code != http.StatusOK {
			t.Fatalf("%s: status = %d, want 200", body, response.Code)
		}
	}
}

func TestTerminalRecoveryDestroyRefusesDuringDrainBeforeDispatch(t *testing.T) {
	gate := core.NewGate()
	options := detachedOptions(t)
	options.SetLoopbackToken("terminal-test-token")
	options.upgradeGate = gate
	gate.BeginDraining()
	if !gate.IsOpen() {
		t.Fatal("draining closes the gate")
	}

	response := postJSON(serve(options), "/api/v1/recovery/destroy", bearerHeader("terminal-test-token"),
		`{"session_id":"orphan","target_id":"bare","confirmation":"orphan","all_instances":false}`)
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", response.Code)
	}
	if got := response.Header().Get(UpgradeHeader); got != "pending" {
		t.Fatalf("%s = %q, want pending", UpgradeHeader, got)
	}
	if got := jsonBody(t, response)["code"]; got != DaemonHandoffCode {
		t.Fatalf("code = %v, want %s", got, DaemonHandoffCode)
	}
	if labels := gate.ActiveLabels(); len(labels) != 0 {
		t.Fatalf("active labels = %v, want none", labels)
	}
}

type recoveryDestroyBackend struct{ *profileBackend }

func (*recoveryDestroyBackend) DestroyRecovery(context.Context, client.DestroyRecoveryRequest) (core.RecoveryDestroyOutcome, error) {
	return core.RecoveryDestroyOutcome{Retained: &core.RetainedRecoveryEnvironment{
		ContainerID: "leftover", WorkerRoot: "/worker",
		Storage: &core.RetainedRecoveryStorage{
			Mounts: []core.RecoveryMount{
				{Type: "volume", Name: "leftover-workspace", Source: "/v/ws", Destination: "/workspace/orphan", SessionStorage: core.RecoveryMountWorkspace},
				{Type: "bind", Source: "/home/me", Destination: "/data"},
			},
			Unread: &core.RecoveryStorageUnread{Cause: l10n.NewError("the engine did not answer")},
		},
	}}, nil
}

func TestTerminalRecoveryDestroyReportsRetainedContainer(t *testing.T) {
	server := apiOptionsWithClientState(t, &FakeBackend{dashboardBackend: &recoveryDestroyBackend{&profileBackend{}}}, nil, absentPreferencesPath(t), nil)
	server.options.SetLoopbackToken("terminal-token")
	listener := httptest.NewServer(serve(server.options))
	defer listener.Close()
	daemon, err := client.NewHttpDaemonClient(listener.URL, "terminal-token")
	if err != nil {
		t.Fatal(err)
	}
	outcome, err := daemon.DestroyRecovery(t.Context(), "orphan", "local", nil, "orphan", true)
	if err != nil {
		t.Fatal(err)
	}
	if outcome.Retained == nil || outcome.Retained.ContainerID != "leftover" || outcome.Retained.WorkerRoot != "/worker" {
		t.Fatalf("retained = %+v", outcome.Retained)
	}
	// The storage crosses the wire, and the daemon words the cause of the
	// unread storage, which the wire does not carry.
	storage := outcome.Retained.Storage
	if storage == nil || len(storage.Mounts) != 2 || storage.Mounts[0].SessionStorage != core.RecoveryMountWorkspace ||
		storage.Mounts[1].Source != "/home/me" || storage.Mounts[1].SessionStorage != "" ||
		storage.Unread == nil || storage.Unread.Reason != "the engine did not answer" || storage.Unread.Cause != nil {
		t.Fatalf("storage = %+v", storage)
	}
}
