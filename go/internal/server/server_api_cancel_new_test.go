package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func cancelNewRequest(app http.Handler, id string) *httptest.ResponseRecorder {
	headers := map[string]string{"Content-Type": "application/json"}
	for name, value := range apiBearer {
		headers[name] = value
	}
	return request(app, http.MethodPost, "/api/v1/sessions/cancel-new", headers, fmt.Sprintf(`{"command_id":%q}`, id))
}

// wantCancelNew checks the whole answer: unset members must be JSON null.
func wantCancelNew(t *testing.T, got *httptest.ResponseRecorder, id, outcome string, sessionID, status any) {
	t.Helper()
	if got.Code != http.StatusOK {
		t.Fatalf("cancel-new %s: %d %s", id, got.Code, got.Body.String())
	}
	body := jsonBody(t, got)
	if len(body) != 4 || body["command_id"] != id || body["outcome"] != outcome ||
		body["session_id"] != sessionID || body["session_status"] != status {
		t.Fatalf("cancel-new %s: want %s %v %v, got %s", id, outcome, sessionID, status, got.Body.String())
	}
}

func wantCancelledConflict(t *testing.T, got *httptest.ResponseRecorder) {
	t.Helper()
	if got.Code != http.StatusConflict || !strings.Contains(strings.ToLower(got.Body.String()), "cancel") {
		t.Fatalf("want a 409 naming the cancellation: %d %s", got.Code, got.Body.String())
	}
}

func wantReceiptStatus(t *testing.T, id string, want store.CreateStatus) {
	t.Helper()
	receipt, err := store.LookupCreateCommand(id)
	if err != nil || receipt == nil || receipt.Status != want {
		t.Fatalf("receipt of %s: %+v %v, want %s", id, receipt, err, want)
	}
}

func TestCancelNewSessionSettlesAKeyedLaunchOnce(t *testing.T) {
	if !inIsolatedStore(t, t.Name()) {
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer func() {
		if err := writer.Shutdown(); err != nil {
			t.Error(err)
		}
	}()
	backend := &FakeBackend{
		sessionModelCandidates: &accounts.SubagentCandidates{
			Offered: []accounts.SubagentCandidate{candidateOfferingWithEfforts("codex-1", 80, "gpt-6.6", nil)},
		},
	}
	app, server := apiApp(t, backend, nil)
	otherListener := serve(server.options)
	body := func(id string) string {
		return fmt.Sprintf(`{"bundle_id":"hel","target_id":"podman","model":"gpt-6.6","command_id":%q,"prompt":"do it"}`, id)
	}
	register := func(action ControllerActionNew, session *core.SessionRecord) error {
		rows, err := store.EncodeStartupDeliveries(session.ID, action.StartupGroup, action.InitialStartup)
		if err != nil {
			t.Fatal(err)
		}
		_, err = store.SaveNewSessionWithPreferences(session, nil, store.NewSessionPreferences{CreateCommand: action.CreateCommand, Startup: rows})
		return err
	}

	// An ID the daemon never saw is reserved for good, and no launch reaches the controller.
	wantCancelNew(t, cancelNewRequest(app, "unseen.1"), "unseen.1", "cancelled", nil, nil)
	wantCancelNew(t, cancelNewRequest(otherListener, "unseen.1"), "unseen.1", "cancelled", nil, nil)
	wantCancelledConflict(t, startRequest(app, body("unseen.1")))
	if !noAction(server.actions) {
		t.Fatal("a cancelled command reached the controller")
	}

	// A launch waiting for the controller is cancelled at once by the other
	// listener, and its later registration is refused.
	first, req := startSessionAwaitingAction(t, app, server, body("waiting.1"))
	action := requireNewAction(t, req)
	cancelled := spawnRequest(func() *httptest.ResponseRecorder { return cancelNewRequest(otherListener, "waiting.1") })
	wantCancelNew(t, cancelled.Await(t), "waiting.1", "cancelled", nil, nil)
	if first.Finished() {
		t.Fatal("cancelling answered the waiting launch")
	}
	// A duplicate is refused at once, without waiting for the held launch.
	wantCancelledConflict(t, spawnRequest(func() *httptest.ResponseRecorder { return startRequest(otherListener, body("waiting.1")) }).Await(t))
	late := store.TestSession("late", "hel")
	late.State = core.SessionStateProvisioning
	if err := register(action, &late); err == nil {
		t.Fatal("registration won a cancelled command")
	}
	if record, err := store.LoadSessionRecord("late"); err != nil || record != nil {
		t.Fatalf("a refused registration left a session: %+v %v", record, err)
	}
	req.Reply.Send(ActionOutcomeRefused{Refusal: core.RefusalPrecondition("registration refused")})
	wantCancelledConflict(t, first.Await(t))

	// Hold preparation until cancellation commits, then fail it.
	holdPreparation := func(id string) (*pending[*httptest.ResponseRecorder], func()) {
		started, release := make(chan struct{}), make(chan struct{})
		releaseHeld := sync.OnceFunc(func() { close(release) })
		t.Cleanup(releaseHeld)
		heldOptions := server.options
		heldOptions.prepareLaunch = func(context.Context, *serverState) (SessionLaunch, error) {
			close(started)
			<-release
			return SessionLaunch{}, errors.New("preparation failed")
		}
		held := spawnRequest(func() *httptest.ResponseRecorder { return startRequest(serve(heldOptions), body(id)) })
		select {
		case <-started:
		case <-contextWithin(t).Done():
			t.Fatal("timed out waiting for the held preparation")
		}
		return held, releaseHeld
	}
	// Both cancellation and a retry can answer while preparation is blocked.
	held, releaseHeld := holdPreparation("held.1")
	cancelHeld := spawnRequest(func() *httptest.ResponseRecorder { return cancelNewRequest(otherListener, "held.1") })
	wantCancelNew(t, cancelHeld.Await(t), "held.1", "cancelled", nil, nil)
	wantCancelledConflict(t, spawnRequest(func() *httptest.ResponseRecorder { return startRequest(app, body("held.1")) }).Await(t))
	releaseHeld()
	wantCancelledConflict(t, held.Await(t))
	// A cancellation committed before the HTTP handler can wake the launch
	// (here straight in the store) still wins over the preparation failure.
	held, releaseHeld = holdPreparation("held.2")
	if receipt, err := store.CancelCreateCommand("held.2"); err != nil || receipt.Status != store.CreateStatusCancelled {
		t.Fatalf("cancel in the store: %+v %v", receipt, err)
	}
	releaseHeld()
	wantCancelledConflict(t, held.Await(t))
	if !noAction(server.actions) {
		t.Fatal("a launch cancelled in preparation reached the controller")
	}

	// Registration that wins leaves the session alone, whether or not the
	// launch has been answered yet; a destroyed session reports so.
	first, req = startSessionAwaitingAction(t, app, server, body("won.1"))
	action = requireNewAction(t, req)
	winner := store.TestSession("winner", "hel")
	winner.State = core.SessionStateProvisioning
	if err := register(action, &winner); err != nil {
		t.Fatal(err)
	}
	wantCancelNew(t, cancelNewRequest(otherListener, "won.1"), "won.1", "created", "winner", "available")
	req.Reply.Send(acceptedSession("winner"))
	if got := first.Await(t); got.Code != http.StatusCreated || jsonBody(t, got)["session_id"] != "winner" {
		t.Fatalf("winning launch: %d %s", got.Code, got.Body.String())
	}
	wantCancelNew(t, cancelNewRequest(app, "won.1"), "won.1", "created", "winner", "available")
	if got := startRequest(app, body("won.1")); got.Code != http.StatusCreated || jsonBody(t, got)["session_id"] != "winner" {
		t.Fatalf("replay after a cancel that lost: %d %s", got.Code, got.Body.String())
	}
	if !noAction(server.actions) {
		t.Fatal("replay dispatched another action")
	}
	wantReceiptStatus(t, "won.1", store.CreateStatusAvailable)
	if err := store.DeleteSession("winner"); err != nil {
		t.Fatal(err)
	}
	wantCancelNew(t, cancelNewRequest(app, "won.1"), "won.1", "created", "winner", "destroyed")

	// Every settlement survives a daemon restart.
	if err := writer.Shutdown(); err != nil {
		t.Fatal(err)
	}
	writer = store.InstallIsolatedTestWriter()
	app, server = apiApp(t, backend, nil)
	for _, id := range []string{"unseen.1", "waiting.1", "held.1"} {
		wantReceiptStatus(t, id, store.CreateStatusCancelled)
		wantCancelNew(t, cancelNewRequest(app, id), id, "cancelled", nil, nil)
		wantCancelledConflict(t, startRequest(app, body(id)))
	}
	wantCancelNew(t, cancelNewRequest(app, "won.1"), "won.1", "created", "winner", "destroyed")
	if !noAction(server.actions) {
		t.Fatal("a cancelled command reached the controller after restart")
	}
}

// A cancellation racing a registration for the same ID has exactly one
// winner, and both sides and the stored receipt agree on it.
func TestCancelNewSessionRacingRegistrationHasOneWinner(t *testing.T) {
	if !inIsolatedStore(t, t.Name()) {
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer func() {
		if err := writer.Shutdown(); err != nil {
			t.Error(err)
		}
	}()
	app, server := apiApp(t, &FakeBackend{}, nil)
	listeners := []http.Handler{app, serve(server.options)}
	for round := range 24 {
		id := fmt.Sprintf("race.%d", round)
		session := store.TestSession(fmt.Sprintf("race-session-%d", round), "hel")
		session.State = core.SessionStateProvisioning
		var (
			ready, wg sync.WaitGroup
			start     = make(chan struct{})
			saveErr   error
			answers   = make([]*httptest.ResponseRecorder, 3)
		)
		ready.Add(4)
		wg.Add(4)
		go func() {
			defer wg.Done()
			ready.Done()
			<-start
			_, saveErr = store.SaveNewSessionWithPreferences(&session, nil, store.NewSessionPreferences{CreateCommand: &store.CreateCommand{ID: id, Digest: "d"}})
		}()
		for i := range answers {
			go func() {
				defer wg.Done()
				ready.Done()
				<-start
				answers[i] = cancelNewRequest(listeners[i%2], id)
			}()
		}
		ready.Wait()
		close(start)
		wg.Wait()
		if saveErr != nil && !errors.Is(saveErr, store.ErrCreateCommandTaken) {
			t.Fatalf("%s: the losing registration failed for another reason: %v", id, saveErr)
		}
		for _, got := range answers {
			if saveErr == nil {
				wantCancelNew(t, got, id, "created", session.ID, "available")
			} else {
				wantCancelNew(t, got, id, "cancelled", nil, nil)
			}
		}
		record, err := store.LoadSessionRecord(session.ID)
		if err != nil {
			t.Fatal(err)
		}
		if saveErr == nil {
			wantReceiptStatus(t, id, store.CreateStatusAvailable)
			if record == nil {
				t.Fatalf("%s: the registration won but left no session", id)
			}
		} else {
			wantReceiptStatus(t, id, store.CreateStatusCancelled)
			if record != nil {
				t.Fatalf("%s: the cancellation won but a session exists", id)
			}
		}
	}
}
