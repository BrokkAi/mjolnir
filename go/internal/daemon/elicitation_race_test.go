//go:build unix

package daemon

import (
	"context"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// A web client and a terminal answer one question at the same time. Both
// answers passed their checks, so the worker decides, and the one that loses
// is neither a WARN nor a line in the conversation. An answer the worker
// refuses for any other reason is still both.
// Hard-won: #2186: the losing answer was logged at WARN and posted a failure notice.
func TestLosingASimultaneousElicitationAnswerIsNotAFailure(t *testing.T) {
	if !controllerTestsIsolatedStore(t, daemonTestsModule, "MJ_TEST_ELICITATION_RACE") {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	sessionruntime.RegisterLeasedRelaySession()
	root := sessionruntime.RelayRootForTest(t)
	manager := sessionruntime.SpawnSessionManagerForTest(t, ctx, nil, nil)
	manager.Targets.SendReplace([]sessiontypes.RelaySessionTarget{sessionruntime.LeasedRelayTarget(root)})
	upgrades := WorkerUpgradeCoordinatorSpawn(manager.Control, manager.Control.SessionGate)
	loaded, err := controller.ControllerLoad()
	requireNoError(t, err)
	state := runtimeStateNewWithControllerLoader(manager.Control, loaded, manager.Control.SessionGate, upgrades.Observer(), nil, controller.ControllerLoad)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	requireNoError(t, err)
	publishFakeDaemon(t, listener.Addr(), testHTTPAPIToken)
	api := startTestDashboardHTTPAPIOn(t, state, listener)
	defer api.Stop(t)
	handle, err := manager.Control.WaitForSession(ctx, core.LeasedRelaySession, 10*time.Second)
	requireNoError(t, err)
	requireNoError(t, handle.SyncNow(ctx))

	logs := &lockedBuffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	defer slog.SetDefault(previous)

	response := core.ElicitationResponse{Action: core.ElicitationResponseDecline}
	pending := filepath.Join(root, "pending-elicitation")
	ask := func(id string) { requireNoError(t, os.WriteFile(pending, []byte(id), 0o600)) }
	// terminal is a terminal's answer, sent through its remote session handle.
	terminal := func(id string) <-chan error {
		reply, result := async.NewOneshot[error]()
		go forwardRemoteSessionRequest(ctx, sessionruntime.RemoteSessionRequestRespondElicitation{
			SessionID: core.LeasedRelaySession, ElicitationID: id, Response: response, Reply: reply,
		})
		answered := make(chan error, 1)
		go func() {
			answer, err := result.Recv(ctx)
			if err != nil {
				answer = err
			}
			answered <- answer
		}()
		return answered
	}
	// web is an accepted web answer; it yields the failure it reports.
	web := func(id string) *async.Unbounded[phoneActionDone] {
		action := server.ControllerActionRespondElicitation{SessionID: core.LeasedRelaySession, ElicitationID: id, Response: response}
		session := core.LeasedRelaySession
		hold, err := core.UpgradeActivity("web action")
		requireNoError(t, err)
		done := async.NewUnbounded[phoneActionDone]()
		spawnPhoneAction(ctx, phoneActionSpawn{action: action, actionID: 1, control: phoneActionControlForAction(action), sessionID: &session,
			upgradeWork: hold, noticeAction: phoneNoticeAnswer, sessions: manager.Control, daemonRuntime: state, done: done})
		return done
	}
	webFailure := func(done *async.Unbounded[phoneActionDone]) *phoneActionFailure {
		t.Helper()
		result, ok := done.Recv(ctx)
		if !ok {
			t.Fatal("the web answer never finished")
		}
		return result.failure
	}
	requireQuiet := func(when string) {
		t.Helper()
		// The fixture has no harness failure handler and warns about that.
		for _, warning := range []string{"relay operation failed", "HTTP API internal error"} {
			if text := logs.String(); strings.Contains(text, warning) {
				t.Fatalf("%s: logged %s", when, text)
			}
		}
		notices, err := store.LoadSessionNotices(core.LeasedRelaySession)
		requireNoError(t, err)
		if len(notices) != 0 {
			t.Fatalf("%s: left the notice %q", when, notices[0].Text)
		}
	}

	ask("raced")
	webDone, terminalDone := web("raced"), terminal("raced")
	if failure := webFailure(webDone); failure != nil {
		t.Fatalf("the web answer failed: %s", failure.detail)
	}
	if err := <-terminalDone; err != nil && !client.IsElicitationNotPending(err) {
		t.Fatalf("the terminal's answer failed: %v", err)
	}
	if left, err := os.ReadFile(pending); err != nil || len(left) != 0 {
		t.Fatalf("no answer reached the worker: %q, %v", left, err)
	}
	requireQuiet("a simultaneous answer")

	// Each client in turn is certainly the loser.
	if err := <-terminal("raced"); !client.IsElicitationNotPending(err) {
		t.Fatalf("the terminal cannot tell that the question had ended: %v", err)
	}
	if failure := webFailure(web("raced")); failure != nil {
		t.Fatalf("a late web answer is a failure: %s", failure.detail)
	}
	requireQuiet("a late answer")
	requests, err := os.ReadFile(filepath.Join(root, core.RelayRequestLog))
	requireNoError(t, err)
	// The actor states the operator's presence once on each connection it opens.
	if connections := strings.Count(string(requests), "set_operator_away\n"); connections != 1 {
		t.Fatalf("losing an answer dropped the worker's connection: %d connections\n%s", connections, requests)
	}

	// Without the file the stand-in worker cannot serve an answer at all.
	requireNoError(t, os.Remove(pending))
	if err := <-terminal("broken"); err == nil || client.IsElicitationNotPending(err) {
		t.Fatalf("an unexpected refusal reads as %v", err)
	}
	if failure := webFailure(web("broken")); failure == nil {
		t.Fatal("an unexpected refusal of a web answer is not reported")
	}
	if text := logs.String(); !strings.Contains(text, "relay operation failed") || !strings.Contains(text, "HTTP API internal error") {
		t.Fatalf("an unexpected refusal is not logged: %s", text)
	}
	startupPollUntil(t, 10*time.Second, 20*time.Millisecond, "an unexpected refusal left no notice", func() bool {
		notices, err := store.LoadSessionNotices(core.LeasedRelaySession)
		requireNoError(t, err)
		if len(notices) != 0 {
			return strings.Contains(notices[0].Text, "Answer failed")
		}
		// Already delivered to the conversation.
		session, err := store.LoadMaterializedSession(core.LeasedRelaySession)
		requireNoError(t, err)
		if session == nil {
			return false
		}
		encoded, err := core.SerdeJSON(session.Transcript)
		requireNoError(t, err)
		return strings.Contains(string(encoded), "Answer failed")
	})
}
