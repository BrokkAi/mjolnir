package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

type decisionTestBackend struct {
	DashboardBackend
	result store.RespondDecisionOutcome
	err    error
}

func (b *decisionTestBackend) RespondDecision(_ context.Context, _ store.RespondDecisionInput) (store.RespondDecisionOutcome, error) {
	return b.result, b.err
}

func (b *decisionTestBackend) AskDecisionQuestion(_ context.Context, _ store.AskDecisionQuestionInput) (store.AskDecisionQuestionOutcome, error) {
	return b.result, b.err
}
func (decisionStoreBackend) AskDecisionQuestion(_ context.Context, in store.AskDecisionQuestionInput) (store.AskDecisionQuestionOutcome, error) {
	return store.AskDecisionQuestion(in)
}

func TestDecisionRoutesResponseStatus(t *testing.T) {
	backend := &decisionTestBackend{}
	app, _ := apiApp(t, &FakeBackend{dashboardBackend: backend}, nil)
	for _, route := range []struct{ path, body string }{
		{"/api/v1/sessions/s/decisions/dec_a/ask", `{"request_id":"key","question":"why?"}`},
		{"/api/v1/actions", `{"action":"ask-decision-question","session_id":"s","decision_id":"dec_a","request_id":"key","question":"why?"}`},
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
			// The type decides, not the sentence: a reworded answer is still a bad request.
			{core.InvalidDecisionResponse("the note is empty"), 400, "the note is empty"},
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
		if action {
			send(`{"action":"ask-decision-question","session_id":"lead","decision_id":"dec_action","request_id":"ask","question":"Why?"}`, 200, `"duplicate":false`)
			card, err := store.LoadDecisionCard("lead", "dec_action")
			if err != nil || card.Status != core.DecisionCardStatusOpen || len(card.UserQuestions) != 1 || card.UserQuestions[0].Question != "Why?" {
				t.Fatalf("ordinary card after asking: %#v %v", card, err)
			}
		}
		send(body, 200, `"duplicate":false`)
		send(body, 200, `"duplicate":true`)
		conflict := strings.Replace(body, `"option_id":"a"`, `"option_id":"a","note":"different"`, 1)
		send(conflict, 409, "conflict")
	}
	checkin, err := makeReviewCheckinCard("lead", "review", "/repo", 3, "findings")
	if err != nil {
		t.Fatal(err)
	}
	askPath := "/api/v1/sessions/lead/decisions/" + checkin.DecisionID + "/ask"
	for _, tc := range []struct {
		path, body string
		status     int
		match      string
	}{
		{askPath, `{"request_id":"k","question":"Why?"}`, 200, `"duplicate":false`},
		{"/api/v1/actions", fmt.Sprintf(`{"action":"ask-decision-question","session_id":"lead","decision_id":%q,"request_id":"k","question":"Why?"}`, checkin.DecisionID), 200, `"duplicate":true`},
		{askPath, `{"request_id":"k","question":"Changed?"}`, 409, "conflict"},
		{askPath, `{"request_id":"empty","question":" "}`, 400, "question"},
		{"/api/v1/sessions/lead/decisions/dec_route/ask", `{"request_id":"k","question":"Why?"}`, 409, "conflict"},
	} {
		r := request(app, http.MethodPost, tc.path, jsonAPIHeaders, tc.body)
		if r.Code != tc.status || !strings.Contains(r.Body.String(), tc.match) {
			t.Fatalf("%s: %d %s", tc.path, r.Code, r.Body.String())
		}
	}
	response := request(app, http.MethodPost, "/api/v1/sessions/lead/decisions/"+checkin.DecisionID+"/respond", jsonAPIHeaders, `{"kind":"dismiss"}`)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("dismiss check-in: %d %s", response.Code, response.Body.String())
	}
	checkin, err = store.LoadDecisionCard("lead", checkin.DecisionID)
	if err != nil || checkin.Status != core.DecisionCardStatusOpen {
		t.Fatalf("check-in closed: %#v %v", checkin, err)
	}
	_, err = store.ProposeDecision(store.ProposeDecisionInput{SessionID: "lead", RequestID: "suspended", Proposal: proposal})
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
		{askPath, `{"request_id":"new","question":"Why?"}`, 409, "resume"},
		{"/api/v1/sessions/lead/decisions/dec_suspended/ask", `{"request_id":"q","question":"Why?"}`, 409, "resume"},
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

// A response too large for the worker's mailbox is refused before the card
// is answered, so the card stays open for a response that fits.
func TestDecisionActionRefusesAResponseTooLargeForTheWorkerMailbox(t *testing.T) {
	if !inIsolatedStore(t, "TestDecisionActionRefusesAResponseTooLargeForTheWorkerMailbox") {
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
	app, _ := apiApp(t, &FakeBackend{dashboardBackend: decisionStoreBackend{}}, nil)
	proposal := core.DecisionProposalInput{Headline: "Choose", Options: []core.DecisionOption{{ID: "a", Label: "A"}}}
	if _, err := store.ProposeDecision(store.ProposeDecisionInput{SessionID: "lead", RequestID: "big", Proposal: proposal}); err != nil {
		t.Fatal(err)
	}
	note := strings.Repeat("a", core.RelayCommandByteBudget+1)
	for _, tc := range []struct{ kind, extra string }{{"note", ""}, {"option", `,"option_id":"a"`}} {
		body := `{"action":"respond-decision","session_id":"lead","decision_id":"dec_big","kind":"` + tc.kind + `"` + tc.extra + `,"note":"` + note + `"}`
		response := request(app, http.MethodPost, "/api/v1/actions", jsonAPIHeaders, body)
		if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "maximum 1048576") {
			t.Fatalf("%s: %d %.200s", tc.kind, response.Code, response.Body.String())
		}
		cards, err := store.LoadOpenDecisionCards()
		if err != nil || len(cards) != 1 || cards[0].Card.DecisionID != "dec_big" {
			t.Fatalf("%s: the refused response closed the card: %v %v", tc.kind, cards, err)
		}
	}
	ok := request(app, http.MethodPost, "/api/v1/actions", jsonAPIHeaders, `{"action":"respond-decision","session_id":"lead","decision_id":"dec_big","kind":"note","note":"fits"}`)
	if ok.Code != http.StatusOK {
		t.Fatalf("a response that fits: %d %s", ok.Code, ok.Body.String())
	}
}

// With a from cursor the stream is the changes between two cursors, a card
// line for each card that appeared or changed and a removed line for each that
// closed, and a from cursor the daemon dropped is one reset line.
func TestDecisionCardsStreamFromACursorSendsChangesAndRemovals(t *testing.T) {
	cards := decisionCardsOf(1, 8)
	changes := append(decisionCardChangesOf(cards), wiretypes.KeyChange[core.DecisionCard]{ID: "dec_closed"})
	var asked *wiretypes.RuntimeCursor
	for _, tc := range []struct {
		name string
		ok   bool
		want []string
	}{
		{"held", true, []string{`{"card":`, `{"removed":"dec_closed"}`, `{"done":true}`}},
		{"evicted", false, []string{`{"reset_required":true}`}},
	} {
		backend := &FakeBackend{dashboardBackend: decisionCardsBackend{changes: changes, ok: tc.ok, asked: &asked}}
		server := apiOptionsWithClientState(t, backend, nil, absentPreferencesPath(t), nil)
		server.options.SetLoopbackToken("terminal-token")
		app := serve(server.options)
		headers := map[string]string{"Authorization": "Bearer terminal-token", "Content-Type": "application/json"}
		response := request(app, http.MethodPost, "/api/v1/decision-cards/stream", headers, `{"from":{"incarnation":"test","sequence":2},"cursor":{"incarnation":"test","sequence":5}}`)
		lines := strings.Split(strings.TrimSuffix(response.Body.String(), "\n"), "\n")
		if response.Code != http.StatusOK || len(lines) != len(tc.want) || asked == nil || asked.Sequence != 2 {
			t.Fatalf("%s: %d %q from %v", tc.name, response.Code, lines, asked)
		}
		for i, want := range tc.want {
			if !strings.HasPrefix(lines[i], want) {
				t.Fatalf("%s line %d = %q, want prefix %q", tc.name, i, lines[i], want)
			}
		}
	}
}

func decisionCardsOf(count, bytes int) []core.DecisionCard {
	cards := make([]core.DecisionCard, count)
	for i := range cards {
		cards[i] = core.DecisionCard{
			DecisionID:  fmt.Sprintf("dec_%03d", i),
			SessionID:   "lead",
			Status:      core.DecisionCardStatusOpen,
			CreatedAtMs: int64(i),
			Headline:    "Choose",
			Options:     []core.DecisionOption{{ID: "a", Label: "A"}},
			Evidence:    []core.DecisionEvidenceBlock{core.DecisionEvidenceMarkdown{Text: strings.Repeat("x", bytes)}},
		}
	}
	return cards
}

func decisionSnapshotMap(cards ...core.DecisionCard) core.SnapshotMap[string, core.DecisionCard] {
	var m core.SnapshotMap[string, core.DecisionCard]
	for _, card := range cards {
		m.Insert(card.DecisionID, card)
	}
	return m
}

type decisionCardsBackend struct {
	DashboardBackend
	changes wiretypes.KeyChanges[core.DecisionCard]
	ok      bool
	// asked is the from cursor of the last request.
	asked **wiretypes.RuntimeCursor
}

func (b decisionCardsBackend) DecisionCardsAt(_ context.Context, from *wiretypes.RuntimeCursor, _ wiretypes.RuntimeCursor) (wiretypes.KeyChanges[core.DecisionCard], bool, error) {
	if b.asked != nil {
		*b.asked = from
	}
	return b.changes, b.ok, nil
}

func decisionCardChangesOf(cards []core.DecisionCard) wiretypes.KeyChanges[core.DecisionCard] {
	var changes wiretypes.KeyChanges[core.DecisionCard]
	for i := range cards {
		changes = append(changes, wiretypes.KeyChange[core.DecisionCard]{ID: cards[i].DecisionID, Value: &cards[i]})
	}
	return changes
}

// Every open card is its own line, however many there are: more cards than
// fit in one frame stream whole, and a cursor the daemon dropped is one line.
func TestDecisionCardsStreamSendsEachCardAsItsOwnLine(t *testing.T) {
	cards := decisionCardsOf(150, 60*1024)
	for _, tc := range []struct {
		name string
		ok   bool
	}{{"held", true}, {"evicted", false}} {
		backend := &FakeBackend{dashboardBackend: decisionCardsBackend{changes: decisionCardChangesOf(cards), ok: tc.ok}}
		server := apiOptionsWithClientState(t, backend, nil, absentPreferencesPath(t), nil)
		server.options.SetLoopbackToken("terminal-token")
		app := serve(server.options)
		headers := map[string]string{"Authorization": "Bearer terminal-token", "Content-Type": "application/json"}
		response := request(app, http.MethodPost, "/api/v1/decision-cards/stream", headers, `{"cursor":{"incarnation":"test","sequence":3}}`)
		if response.Code != http.StatusOK || response.Header().Get("Content-Type") != "application/x-ndjson" || response.Header().Get("Content-Encoding") != "identity" {
			t.Fatalf("%s: %d %v", tc.name, response.Code, response.Header())
		}
		lines := strings.Split(strings.TrimSuffix(response.Body.String(), "\n"), "\n")
		if !tc.ok {
			if len(lines) != 1 || lines[0] != `{"reset_required":true}` {
				t.Fatalf("evicted cursor answered %d lines", len(lines))
			}
			continue
		}
		if response.Body.Len() <= core.MaxFrameBytes || len(lines) != len(cards)+1 || lines[len(cards)] != `{"done":true}` {
			t.Fatalf("%d bytes in %d lines", response.Body.Len(), len(lines))
		}
		for i, line := range lines[:len(cards)] {
			var event client.DecisionCardStreamEvent
			if err := json.Unmarshal([]byte(line), &event); err != nil || event.Card == nil || event.Card.DecisionID != cards[i].DecisionID || len(line) > core.MaxFrameBytes {
				t.Fatalf("line %d is %d bytes: %v", i, len(line), err)
			}
		}
	}
}

func TestDecisionViewerEventStream(t *testing.T) {
	initial := ViewerSnapshot{Revision: 1, DecisionCards: decisionSnapshotMap(core.DecisionCard{DecisionID: "dec_a", SessionID: "lead", Headline: "Choose"})}
	next := initial
	next.Revision = 2
	next.DecisionCards = core.SnapshotMap[string, core.DecisionCard]{}
	revisions, rx := async.NewWatch(uint64(1))
	var mu sync.Mutex
	current := &initial
	server := newTestServer(t, initial)
	server.options.browser = BrowserSource{Revisions: rx, Views: func(cursor *wiretypes.RuntimeCursor) (BrowserViews, error) {
		mu.Lock()
		defer mu.Unlock()
		result := BrowserViews{Cursor: wiretypes.RuntimeCursor{Incarnation: "test", Sequence: current.Revision}, Current: current}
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
	deadline := time.Now().Add(2 * time.Second)
	for !strings.Contains(recorder.text(), `"kind":"decision_cards_synced"`) {
		if time.Now().After(deadline) {
			t.Fatalf("catch-up: %s", recorder.text())
		}
		time.Sleep(time.Millisecond)
	}
	if text := recorder.text(); strings.Contains(text, `"decision_cards":`) || !strings.Contains(text, `"kind":"decision_card"`) {
		t.Fatalf("snapshot: %s", text)
	}
	mu.Lock()
	current = &next
	mu.Unlock()
	revisions.SendReplace(2)
	for !strings.Contains(recorder.text(), `"kind":"decision_card_removed","decision_id":"dec_a"`) {
		if time.Now().After(deadline) {
			t.Fatalf("delta: %s", recorder.text())
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	<-finished
}

// A browser that resumes at a cursor with cards_since naming that same cursor
// has every card through it and is sent only what changed; one that omits
// cards_since, or names another cursor (a batch that never ended), is caught
// up on the whole deck.
func TestDecisionViewerEventsResumeCardsOnlyFromTheCursorTheClientCompleted(t *testing.T) {
	for _, tc := range []struct {
		name, query string
		resumes     bool
	}{
		{"matching", "since=test:1&cards_since=test:1", true},
		{"omitted", "since=test:1", false},
		{"mismatched", "since=test:1&cards_since=test:0", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			initial := ViewerSnapshot{Revision: 1, DecisionCards: decisionSnapshotMap(core.DecisionCard{DecisionID: "dec_a", SessionID: "lead", Headline: "Choose"})}
			next := initial
			next.Revision = 2
			next.DecisionCards = decisionSnapshotMap(core.DecisionCard{DecisionID: "dec_b", SessionID: "lead", Headline: "Then"})
			revisions, rx := async.NewWatch(uint64(1))
			var mu sync.Mutex
			current := &initial
			server := newTestServer(t, initial)
			server.options.browser = BrowserSource{Revisions: rx, Views: func(cursor *wiretypes.RuntimeCursor) (BrowserViews, error) {
				mu.Lock()
				defer mu.Unlock()
				result := BrowserViews{Cursor: wiretypes.RuntimeCursor{Incarnation: "test", Sequence: current.Revision}, Current: current}
				if cursor != nil && cursor.Sequence == 1 {
					result.Base = &initial
				}
				return result, nil
			}}
			app := serve(server.options)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			req := httptest.NewRequest(http.MethodGet, "/api/v1/viewer/events?format=changes&"+tc.query, nil).WithContext(ctx)
			req.Header.Set("Cookie", loginCookie(t, app))
			recorder := newStreamRecorder()
			finished := make(chan struct{})
			go func() { defer close(finished); app.ServeHTTP(recorder, req) }()

			wait := func(marker string) {
				t.Helper()
				deadline := time.Now().Add(2 * time.Second)
				for !strings.Contains(recorder.text(), marker) {
					if time.Now().After(deadline) {
						t.Fatalf("no %s: %s", marker, recorder.text())
					}
					time.Sleep(time.Millisecond)
				}
			}
			if !tc.resumes {
				wait(`"kind":"decision_cards_synced"`)
			}
			mu.Lock()
			current = &next
			mu.Unlock()
			revisions.SendReplace(2)
			wait(`"decision_cards_changed":true`)
			if tc.resumes {
				wait(`"kind":"decision_card_removed","decision_id":"dec_a"`)
			}
			cancel()
			<-finished
			text := recorder.text()
			if got := strings.Contains(text, `"kind":"decision_cards_reset"`); got == tc.resumes {
				t.Fatalf("whole deck sent %v, resuming %v: %s", got, tc.resumes, text)
			}
			if tc.resumes && (!strings.Contains(text, `"kind":"decision_cards_batch"`) || strings.Contains(text, `"kind":"snapshot"`)) {
				t.Fatalf("a resumed client was not sent just the batch: %s", text)
			}
		})
	}
}

func makeReviewCheckinCard(sessionID, requestID, root string, round uint32, synthesis string) (core.DecisionCard, error) {
	out, err := store.ProposeReviewCheckinDecision(store.ProposeDecisionInput{SessionID: sessionID, RequestID: requestID, Proposal: core.DecisionProposalInput{Headline: "Review the design", Options: []core.DecisionOption{{ID: "continue", Label: "Continue"}}, Evidence: []core.DecisionEvidenceBlock{core.DecisionEvidenceMarkdown{Text: synthesis}}}}, root, round, nil)
	return out.Card, err
}

type decisionArtifactBackend struct{ DashboardBackend }

func (decisionArtifactBackend) DecisionArtifact(_ context.Context, sessionID, decisionID, artifactID string) ([]byte, string, error) {
	return store.LoadDecisionArtifact(sessionID, decisionID, artifactID)
}

// The route serves the stored bytes of a ready image under its stored type,
// with the headers every response carries, through the client helper a
// viewer uses. A pending image, another session's, an unknown one and one of
// a card that closed are all the same 404.
func TestDecisionArtifactRouteServesOnlyReadyImagesOfOpenCards(t *testing.T) {
	if !inIsolatedStore(t, "TestDecisionArtifactRouteServesOnlyReadyImagesOfOpenCards") {
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer func() {
		if err := writer.Shutdown(); err != nil {
			t.Error(err)
		}
	}()
	for _, id := range []string{"lead", "other"} {
		session := store.CheckpointTestSession(id)
		session.State = core.SessionStateRunning
		if err := store.SaveSession(&session); err != nil {
			t.Fatal(err)
		}
	}
	proposal := core.DecisionProposalInput{Headline: "Choose", Options: []core.DecisionOption{{ID: "a", Label: "A"}}, Evidence: []core.DecisionEvidenceBlock{
		core.DecisionEvidenceImagePair{Left: core.DecisionImageRef{Path: "before.png"}, Right: core.DecisionImageRef{Path: "after.png"}},
	}}
	out, err := store.ProposeDecision(store.ProposeDecisionInput{SessionID: "lead", RequestID: "img", Proposal: proposal})
	if err != nil || !out.NewArtifacts || len(out.Card.Artifacts) != 2 {
		t.Fatalf("%+v %v", out, err)
	}
	png := append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 100*1024)...) // more than one buffer, and not text
	if changed, err := store.CompleteDecisionArtifact("dec_img-a1", "image/png", 4, 4, png); err != nil || !changed {
		t.Fatalf("%v %v", changed, err)
	}

	server := apiOptionsWithClientState(t, &FakeBackend{dashboardBackend: decisionArtifactBackend{}}, nil, absentPreferencesPath(t), nil)
	server.options.SetLoopbackToken("terminal-token")
	app := serve(server.options)
	listener := httptest.NewServer(app)
	defer listener.Close()
	api, err := client.NewHttpDaemonClient(listener.URL, "terminal-token")
	if err != nil {
		t.Fatal(err)
	}

	got, mimeType, err := api.DecisionArtifact(t.Context(), "lead", "dec_img", "dec_img-a1")
	if err != nil || mimeType != "image/png" || !bytes.Equal(got, png) {
		t.Fatalf("%d bytes of %q: %v", len(got), mimeType, err)
	}
	headers := map[string]string{"Authorization": "Bearer terminal-token"}
	ready := request(app, http.MethodGet, "/api/v1/sessions/lead/decisions/dec_img/artifacts/dec_img-a1", headers, "")
	for name, want := range map[string]string{"Content-Type": "image/png", "X-Content-Type-Options": "nosniff", "Cache-Control": "no-store"} {
		if ready.Header().Get(name) != want {
			t.Errorf("%s = %q, want %q", name, ready.Header().Get(name), want)
		}
	}
	if ready.Header().Get("Content-Security-Policy") == "" {
		t.Error("no content security policy")
	}

	for name, path := range map[string]string{
		"pending":        "/api/v1/sessions/lead/decisions/dec_img/artifacts/dec_img-a2",
		"other session":  "/api/v1/sessions/other/decisions/dec_img/artifacts/dec_img-a1",
		"other decision": "/api/v1/sessions/lead/decisions/dec_x/artifacts/dec_img-a1",
		"unknown":        "/api/v1/sessions/lead/decisions/dec_img/artifacts/dec_img-a9",
	} {
		if response := request(app, http.MethodGet, path, headers, ""); response.Code != http.StatusNotFound {
			t.Errorf("%s: %d %s", name, response.Code, response.Body.String())
		}
	}
	if response := request(app, http.MethodGet, "/api/v1/sessions/lead/decisions/dec_img/artifacts/dec_img-a1", nil, ""); response.Code != http.StatusUnauthorized && response.Code != http.StatusForbidden {
		t.Errorf("without credentials: %d", response.Code)
	}
	if _, _, err := api.DecisionArtifact(t.Context(), "lead", "dec_img", "dec_img-a2"); err == nil {
		t.Error("the client read a pending image")
	}

	if _, err := store.RespondDecision(store.RespondDecisionInput{SessionID: "lead", DecisionID: "dec_img", Kind: core.DecisionResponseKindOption, OptionID: "a"}); err != nil {
		t.Fatal(err)
	}
	if response := request(app, http.MethodGet, "/api/v1/sessions/lead/decisions/dec_img/artifacts/dec_img-a1", headers, ""); response.Code != http.StatusNotFound {
		t.Errorf("answered card: %d", response.Code)
	}
}
