package server

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

type decisionTestBackend struct {
	DashboardBackend
	result store.RespondDecisionOutcome
	err    error
}

func (b *decisionTestBackend) RespondDecision(_ context.Context, _ store.RespondDecisionInput) (store.RespondDecisionOutcome, error) {
	return b.result, b.err
}

func TestDecisionRoutesResponseStatus(t *testing.T) {
	backend := &decisionTestBackend{}
	app, _ := apiApp(t, &FakeBackend{dashboardBackend: backend}, nil)
	for _, route := range []struct{ path, body string }{
		{"/api/v1/sessions/s/decisions/dec_a/respond", `{"kind":"note","note":"yes"}`},
		{"/api/v1/actions", `{"action":"respond-decision","session_id":"s","decision_id":"dec_a","kind":"note","note":"yes"}`},
	} {
		for _, tc := range []struct {
			err    error
			status int
			msg    string
		}{
			{nil, 200, "duplicate"}, {store.DecisionConflictError{}, 409, "conflicts"},
			{core.RefusalPrecondition("resume session"), 409, "resume"}, {sql.ErrNoRows, 404, "not found"},
			{errors.New("invalid note"), 400, "invalid"},
		} {
			backend.err = tc.err
			response := request(app, http.MethodPost, route.path, jsonAPIHeaders, route.body)
			if response.Code != tc.status || !strings.Contains(response.Body.String(), tc.msg) {
				t.Fatalf("%s: status %d body %s", route.path, response.Code, response.Body.String())
			}
		}
	}
}

type decisionStoreBackend struct{ DashboardBackend }

func (decisionStoreBackend) RespondDecision(_ context.Context, in store.RespondDecisionInput) (store.RespondDecisionOutcome, error) {
	return store.RespondDecision(in)
}

func TestDecisionRoutesDurableResponses(t *testing.T) {
	if !inIsolatedStore(t, "TestDecisionRoutesDurableResponses") {
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer func() {
		if err := writer.Shutdown(); err != nil {
			t.Error(err)
		}
	}()
	session := store.CheckpointTestSession("lead")
	session.State = core.SessionStateRunning
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	backend := decisionStoreBackend{}
	app, _ := apiApp(t, &FakeBackend{dashboardBackend: backend}, nil)
	proposal := core.DecisionProposalInput{Headline: "Choose", Options: []core.DecisionOption{{ID: "a", Label: "A"}}}
	for _, action := range []bool{false, true} {
		id := "route"
		if action {
			id = "action"
		}
		_, err := store.ProposeDecision(store.ProposeDecisionInput{SessionID: "lead", RequestID: id, Proposal: proposal})
		if err != nil {
			t.Fatal(err)
		}
		path := "/api/v1/sessions/lead/decisions/dec_" + id + "/respond"
		body := `{"kind":"option","option_id":"a"}`
		if action {
			path = "/api/v1/actions"
			body = `{"action":"respond-decision","session_id":"lead","decision_id":"dec_action","kind":"option","option_id":"a"}`
		}
		send := func(payload string, want int, match string) {
			t.Helper()
			r := request(app, http.MethodPost, path, jsonAPIHeaders, payload)
			if r.Code != want || !strings.Contains(r.Body.String(), match) {
				t.Fatalf("%s %d %s", path, r.Code, r.Body.String())
			}
		}
		send(body, 200, `"duplicate":false`)
		send(body, 200, `"duplicate":true`)
		conflict := strings.Replace(body, `"option_id":"a"`, `"option_id":"a","note":"different"`, 1)
		send(conflict, 409, "conflict")
	}
	_, err := store.ProposeDecision(store.ProposeDecisionInput{SessionID: "lead", RequestID: "suspended", Proposal: proposal})
	if err != nil {
		t.Fatal(err)
	}
	session.State = core.SessionStateStopped
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path, body string
		status     int
		text       string
	}{
		{"/api/v1/sessions/lead/decisions/dec_suspended/respond", `{"kind":"option","option_id":"a"}`, 409, "resume"},
		{"/api/v1/sessions/lead/decisions/dec_missing/respond", `{"kind":"dismiss"}`, 404, "not found"},
		{"/api/v1/sessions/lead/decisions/dec_suspended/respond", `{"kind":"note"}`, 400, "invalid"},
	} {
		r := request(app, http.MethodPost, tc.path, jsonAPIHeaders, tc.body)
		if r.Code != tc.status || !strings.Contains(r.Body.String(), tc.text) {
			t.Fatalf("%s: %d %s", tc.path, r.Code, r.Body.String())
		}
	}
}

func TestDecisionViewerEventStream(t *testing.T) {
	initial := ViewerSnapshot{Revision: 1, DecisionCards: []core.DecisionCard{{DecisionID: "dec_a", SessionID: "lead", Headline: "Choose"}}}
	next := initial
	next.Revision = 2
	next.DecisionCards = nil
	revisions, rx := sessionruntime.NewWatch(uint64(1))
	var mu sync.Mutex
	current := &initial
	server := newTestServer(t, initial)
	server.options.browser = BrowserSource{Revisions: rx, Views: func(cursor *client.RuntimeCursor) (BrowserViews, error) {
		mu.Lock()
		defer mu.Unlock()
		result := BrowserViews{Cursor: client.RuntimeCursor{Incarnation: "test", Sequence: current.Revision}, Current: current}
		if cursor != nil && cursor.Sequence == 1 {
			result.Base = &initial
		}
		return result, nil
	}}
	app := serve(server.options)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/viewer/events?format=changes", nil).WithContext(ctx)
	req.Header.Set("Cookie", loginCookie(t, app))
	recorder := newStreamRecorder()
	finished := make(chan struct{})
	go func() { defer close(finished); app.ServeHTTP(recorder, req) }()
	select {
	case <-recorder.firstWrite:
	case <-time.After(2 * time.Second):
		t.Fatal("snapshot not sent")
	}
	if !strings.Contains(recorder.text(), `"decision_cards":[`) {
		t.Fatalf("snapshot: %s", recorder.text())
	}
	mu.Lock()
	current = &next
	mu.Unlock()
	revisions.SendReplace(2)
	deadline := time.Now().Add(2 * time.Second)
	for !strings.Contains(recorder.text(), `"decision_cards":[]`) {
		if time.Now().After(deadline) {
			t.Fatalf("delta: %s", recorder.text())
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	<-finished
}
