// Port of the viewer handler tests of mj-server/src/server/tests.rs: the
// routes of handlers.rs reached through the router with a capturing backend.

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func cookieHeader(cookie string) map[string]string { return map[string]string{"Cookie": cookie} }

func bearerHeader(token string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + token}
}

// jsonValue decodes a body as any JSON value.
func jsonValue(t *testing.T, text string) any {
	t.Helper()
	var value any
	if err := json.Unmarshal([]byte(text), &value); err != nil {
		t.Fatalf("%q is not JSON: %v", text, err)
	}
	return value
}

func TestBundleEndpointAuthenticatesAndForwardsTheSource(t *testing.T) {
	app := newBundleViewerApp(t)
	unauthorized := postJSON(app.handler, "/api/v1/bundles", nil, `{"source":"example/app"}`)
	if unauthorized.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", unauthorized.Code)
	}
	if !noCall(app.bundles) {
		t.Fatal("an unauthenticated request reached the controller")
	}

	cookie := loginCookie(t, app.handler)
	done := startViewerRequest(app.handler, http.MethodPost, "/api/v1/bundles",
		map[string]string{"Content-Type": "application/json", "Cookie": cookie}, `{"source":"example/app"}`)
	call := receiveCall(t, app.bundles, "the bundle request")
	if call.Source != "example/app" {
		t.Fatalf("source = %q, want example/app", call.Source)
	}
	call.Reply.Send(InnerOk[CreateBundleResponse, BundleFailure](CreateBundleResponse{BundleID: "app"}))
	response := awaitResponse(t, done)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", response.Code)
	}
	if got := response.Body.String(); got != `{"bundle_id":"app"}` {
		t.Fatalf("body = %s", got)
	}
}

func TestBundleEndpointRejectsEmptyAndOversizedSourcesBeforeDispatch(t *testing.T) {
	for _, source := range []string{"", strings.Repeat("x", maxBundleSourceChars+1)} {
		app := newBundleViewerApp(t)
		cookie := loginCookie(t, app.handler)
		encoded, err := json.Marshal(map[string]string{"source": source})
		if err != nil {
			t.Fatal(err)
		}
		response := postJSON(app.handler, "/api/v1/bundles", cookieHeader(cookie), string(encoded))
		if response.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", response.Code)
		}
		if !noCall(app.bundles) {
			t.Fatal("a refused source reached the controller")
		}
	}
}

func TestViewerSnapshotRejectsUnauthenticatedRequestsAndAcceptsACookie(t *testing.T) {
	app := newPlainViewerApp(t)
	unauthorized := request(app.handler, http.MethodGet, "/api/v1/snapshot", nil, "")
	if unauthorized.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", unauthorized.Code)
	}
	if got := unauthorized.Header().Get(APIVersionHeader); got != "1" {
		t.Fatalf("%s = %q, want 1", APIVersionHeader, got)
	}
	if got := unauthorized.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("cache-control = %q, want no-store", got)
	}
	if _, ok := jsonBody(t, unauthorized)["error"].(string); !ok {
		t.Fatalf("body %s has no error text", unauthorized.Body)
	}

	cookie := loginCookie(t, app.handler)
	authorized := request(app.handler, http.MethodGet, "/api/v1/snapshot", cookieHeader(cookie), "")
	if authorized.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", authorized.Code)
	}
}

// A question Mjolnir asks is worded for the browser wherever a card or Priority
// carries its text, and its words are not in the answer.
func TestACardsQuestionIsWordedForTheBrowser(t *testing.T) {
	message := l10n.Msg("Resume this goal?")
	holder := "session-1"
	items := []core.PriorityItem{{SessionID: holder, Kind: core.PriorityKindForm, Form: &core.PriorityFormRef{
		Holder: holder, RequestID: "listed", RaisedAtMs: 12, Message: message.English(), Words: &message,
	}}}
	app := newViewerApp(t, nil, func(snapshot *ViewerSnapshot) {
		snapshot.Sessions.Rows.GetMut(holder).NotificationCard = &wiretypes.NotificationCard{
			Badge: core.NotificationKindNeedsInput, Holder: &holder,
			Form: &wiretypes.CardForm{Source: wiretypes.CardFormSourceElicitation, RaisedAtMs: 42, RequestID: "carded", Message: message.English(), Words: &message},
		}
		snapshot.PriorityNotifications = &core.PriorityNotifications{Items: items}
		snapshot.PriorityActivity = &core.PriorityActivity{Items: items}
	}, nil)
	cookie := loginCookie(t, app.handler)
	for _, test := range []struct{ language, want string }{
		{"fr", "Reprendre cet objectif ?"}, {"es", "¿Reanudar este objetivo?"}, {"en", "Resume this goal?"},
	} {
		get := func(path string) any {
			t.Helper()
			response := request(app.handler, http.MethodGet, path, map[string]string{"Cookie": cookie, "Accept-Language": test.language}, "")
			if response.Code != http.StatusOK {
				t.Fatalf("%s: %s: status = %d: %s", test.language, path, response.Code, response.Body)
			}
			return jsonValue(t, response.Body.String())
		}
		snapshot := get("/api/v1/snapshot")
		form := func(path ...any) any {
			value := snapshot
			for _, step := range path {
				switch step := step.(type) {
				case string:
					object, _ := value.(map[string]any)
					value = object[step]
				case int:
					list, _ := value.([]any)
					if step >= len(list) {
						return nil
					}
					value = list[step]
				}
			}
			return value
		}
		var card any
		sessions, _ := form("sessions").([]any)
		for i := range sessions {
			if form("sessions", i, "id") == holder {
				card = form("sessions", i, "notification_card", "form")
			}
		}
		if want := map[string]any{"source": "elicitation", "raised_at_ms": 42.0, "request_id": "carded", "message": test.want}; !reflect.DeepEqual(card, want) {
			t.Errorf("%s: the card's form is %v, want %v", test.language, card, want)
		}
		listed := map[string]any{"holder": holder, "request_id": "listed", "raised_at_ms": 12.0, "message": test.want}
		for _, list := range []string{"priority_notifications", "priority_activity"} {
			if got := form(list, "items", 0, "form"); !reflect.DeepEqual(got, listed) {
				t.Errorf("%s: %s has the form %v, want %v", test.language, list, got, listed)
			}
		}
		for _, query := range []string{"request_id=carded&raised_at_ms=42", "request_id=listed&raised_at_ms=12"} {
			got := get("/api/v1/sessions/session-1/notification-message?holder=session-1&" + query)
			if want := map[string]any{"session_id": holder, "text": test.want}; !reflect.DeepEqual(got, want) {
				t.Errorf("%s: %s answers %v, want %v", test.language, query, got, want)
			}
		}
	}
	if items[0].Form.Message != message.English() {
		t.Errorf("wording Priority for a browser changed the shared item to %q", items[0].Form.Message)
	}
}

// hostileText is what an agent, an MCP server or the guardian may write into a
// question or a Decision Card: an OSC title, a CSI colour, DCS and APC payloads
// and a right-to-left override around the words a person should read.
func hostileText(words string) string {
	return "\x1b]0;OSC-PAYLOAD\x07\x1b[31m" + words + "\x1b[0m\x1bPDCS-PAYLOAD\x1b\\\x1b_APC-PAYLOAD\x1b\\\u202e"
}

// requireDrawn fails for any string in value that an escape payload or a
// bidirectional control survives in, except the answers listed: IDs and option
// values are answers, so they stay as written. It returns the answers it met.
func requireDrawn(t *testing.T, what string, value any, answers ...string) (met []string) {
	t.Helper()
	switch value := value.(type) {
	case string:
		if slices.Contains(answers, value) {
			return []string{value}
		}
		if strings.ContainsAny(value, "\x1b\u202e") || strings.Contains(value, "-PAYLOAD") {
			t.Errorf("%s draws %q", what, value)
		}
	case []any:
		for _, item := range value {
			met = append(met, requireDrawn(t, what, item, answers...)...)
		}
	case map[string]any:
		for _, item := range value {
			met = append(met, requireDrawn(t, what, item, answers...)...)
		}
	}
	return met
}

// The browser draws agent text as it receives it, and a browser ignores ESC
// but shows an escape sequence's payload, and reorders text around a
// bidirectional control. The viewer's projections therefore draw the text of
// questions, notification forms, Priority items, turn reviews and Decision
// Cards the way the terminal does, and escape a launch error's controls in
// place, while IDs and option values stay as written because they are
// answers, and the daemon's own copies stay raw.
func TestTheBrowserDrawsAgentTextWithoutEscapeSequences(t *testing.T) {
	const rawValue = "matrix\u202e"
	// An option whose title is only controls is labelled with its value,
	// drawn; when the value is only controls too, the label stays empty.
	const controls = "\x1b]0;OSC-PAYLOAD\x07\u202e"
	untitledValue := hostileText("fallback")
	holder := "session-1"
	text := hostileText("Which?")
	params, err := json.Marshal(map[string]any{
		"sessionId": "session-1", "mode": "form", "message": text,
		"requestedSchema": map[string]any{"type": "object", "title": text, "properties": map[string]any{
			"question_0": map[string]any{"type": "string", "title": text, "description": text,
				"oneOf": []any{
					map[string]any{"const": rawValue, "title": text, "description": text},
					map[string]any{"const": untitledValue, "title": controls},
					map[string]any{"const": controls, "title": controls},
				}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	elicitation, err := core.ElicitationRequestFromACPParams("elicitation-1", params)
	if err != nil {
		t.Fatal(err)
	}
	form := hostileText("Approve?")
	// A launch error is a report whose exact characters matter, so the
	// browser gets its controls escaped (core.VisibleReport), line breaks kept.
	launchError := hostileText("Could not start") + "\nsecond line"
	rawLaunchError := launchError
	drawnError := core.VisibleReport(launchError)
	if strings.ContainsAny(drawnError, "\x1b\u202e") || !strings.Contains(drawnError, "\n") {
		t.Fatalf("VisibleReport(%q) = %q", launchError, drawnError)
	}
	items := []core.PriorityItem{
		{SessionID: holder, Kind: core.PriorityKindForm, Form: &core.PriorityFormRef{Holder: holder, RequestID: "listed", RaisedAtMs: 12, Message: form}},
		{SessionID: holder, Kind: core.PriorityKindResponse, Headline: hostileText("Chose"), Response: &core.ActivityResponseContent{Choice: hostileText("Yes"), Note: hostileText("Fine")}},
		{ID: "launch:launch-1", Kind: core.PriorityKindLaunch, Launch: &core.PriorityLaunchRef{LaunchID: "launch-1", WorkspaceID: "workspace-1", Error: launchError}},
	}
	launchFailures := []ViewerLaunchFailure{{ID: "launch-1", WorkspaceID: "workspace-1", Error: &launchError}}
	review := ViewerTurnReviewFromRuntime(&wiretypes.RuntimeReviewView{
		SessionID: holder, Status: hostileText("Reviewing"),
		Roles:   []core.RoleStatus{{Role: "reviewer", Label: hostileText("Reviewer"), State: core.RoleStateFindings}},
		Verdict: &wiretypes.VerdictView{Kind: wiretypes.VerdictKindFindings, Text: hostileText("Findings")},
	})
	card := core.DecisionCard{
		DecisionID: "dec_a", SessionID: holder, Headline: hostileText("Pick"), Summary: hostileText("Why"),
		ReviewRoot: "/work/review" + hostileText("dir"),
		Options:    []core.DecisionOption{{ID: "opt" + hostileText("id"), Label: hostileText("Left"), Consequence: hostileText("Slow")}},
	}
	app := newViewerApp(t, nil, func(snapshot *ViewerSnapshot) {
		row := snapshot.Sessions.Rows.GetMut(holder)
		row.PendingElicitations = []core.ElicitationRequest{elicitation}
		row.NotificationCard = &wiretypes.NotificationCard{
			Badge: core.NotificationKindNeedsInput, Holder: &holder,
			Form: &wiretypes.CardForm{Source: wiretypes.CardFormSourceElicitation, RaisedAtMs: 42, RequestID: "carded", Message: form},
		}
		row.TurnReview = &review
		row.LaunchError = &launchError
		row.MoveRecovery = &sessiontypes.ViewerMoveRecovery{FailureNotice: &launchError, OperationID: "move-1"}
		snapshot.PriorityNotifications = &core.PriorityNotifications{Items: items}
		snapshot.PriorityActivity = &core.PriorityActivity{Items: items}
		snapshot.LaunchFailures = launchFailures
	}, nil)
	cookie := loginCookie(t, app.handler)
	for _, path := range []string{
		"/api/v1/snapshot", "/api/v1/sessions/session-1/row",
		"/api/v1/sessions/session-1/notification-message?holder=session-1&request_id=carded&raised_at_ms=42",
		"/api/v1/sessions/session-1/notification-message?holder=session-1&request_id=listed&raised_at_ms=12",
	} {
		response := request(app.handler, http.MethodGet, path, cookieHeader(cookie), "")
		if response.Code != http.StatusOK {
			t.Errorf("%s: status = %d: %s", path, response.Code, response.Body)
			continue
		}
		body := response.Body.String()
		met := requireDrawn(t, path, jsonValue(t, body), "elicitation-1", rawValue, untitledValue, controls, drawnError)
		if want := 0; strings.HasSuffix(path, "/snapshot") || strings.HasSuffix(path, "/row") {
			// The snapshot has the error in both Priority lists and in
			// launch_failures; the row has it as launch_error and as the
			// Move's failure notice.
			if want = 2; strings.HasSuffix(path, "/snapshot") {
				want = 3
			}
			if got := len(slices.DeleteFunc(slices.Clone(met), func(value string) bool { return value != drawnError })); got < want {
				t.Errorf("%s: the launch error is drawn as %q %d times, want at least %d", path, drawnError, got, want)
			}
		}
		if !strings.HasSuffix(path, "/row") {
			continue
		}
		for _, value := range []string{rawValue, untitledValue, controls} {
			if !slices.Contains(met, value) {
				t.Errorf("%s: the option value %q was not kept as written", path, value)
			}
		}
		titles := optionTitles(jsonValue(t, body), map[string]string{})
		if titles[untitledValue] != "fallback" || titles[controls] != "" {
			t.Errorf("%s: untitled options are labelled %q, want their values drawn", path, titles)
		}
	}

	var feed testFeed
	snapshot := feedSnapshot(1, feedRow(t, "a", "live"))
	snapshot.DecisionCards = decisionSnapshotMap(card)
	frames, err := feed.start(snapshot, nil)
	frames = mustEncode(t, frames, err)
	sent := decodeFrame(t, frames[2])["card"].(map[string]any)
	// The review root's name is escaped rather than stripped, so its payload shows as inert text.
	name := core.VisiblePath("review" + hostileText("dir"))
	requireDrawn(t, "the decision frame", sent, "dec_a", card.ReviewRoot, card.Options[0].ID, name)
	if sent["review_root"] != card.ReviewRoot || sent["options"].([]any)[0].(map[string]any)["id"] != card.Options[0].ID {
		t.Errorf("the decision frame changed the review root or an option ID: %v", sent)
	}
	if sent["review_root_name"] != name || strings.ContainsAny(name, "\x1b\u202e") {
		t.Errorf("review_root_name = %q, want the escaped %q", sent["review_root_name"], name)
	}
	// The daemon's copies, which the guardian, the terminal and `mj api` read, stay raw.
	if got, _ := snapshot.DecisionCards.Get("dec_a"); got.Headline != card.Headline || elicitation.Message != text || items[0].Form.Message != form || items[1].Response.Note != hostileText("Fine") ||
		items[2].Launch.Error != rawLaunchError || launchError != rawLaunchError || *launchFailures[0].Error != rawLaunchError ||
		review.Status != hostileText("Reviewing") || review.Roles[0].Label != hostileText("Reviewer") || review.Verdict.Text != hostileText("Findings") {
		t.Error("drawing for the browser changed the shared copies")
	}
}

// optionTitles collects into titles the title of every option in value, by
// its value.
func optionTitles(value any, titles map[string]string) map[string]string {
	switch value := value.(type) {
	case []any:
		for _, item := range value {
			optionTitles(item, titles)
		}
	case map[string]any:
		if option, ok := value["value"].(string); ok {
			if title, ok := value["title"].(string); ok {
				titles[option] = title
			}
		}
		for _, item := range value {
			optionTitles(item, titles)
		}
	}
	return titles
}

// Hard-won: bbe5c1a01: retained questions intercepted live forms on the compatibility endpoint.
func TestNotificationMessageReadsOnlyTheCurrentFormIdentity(t *testing.T) {
	for _, form := range []struct{ holder, requestID string }{
		{"session-1", "elicitation-1"},
		{"session-2", "child-approval"},
		{"session-1", "review-verdict.reviewer.findings"},
	} {
		holder, requestID := form.holder, form.requestID
		app := newViewerApp(t, nil, func(snapshot *ViewerSnapshot) {
			session := snapshot.Sessions.Rows.GetMut("session-1")
			session.NotificationCard = &wiretypes.NotificationCard{
				Badge:  core.NotificationKindNeedsInput,
				Holder: &holder,
				Form: &wiretypes.CardForm{
					Source:     wiretypes.CardFormSourceElicitation,
					RaisedAtMs: 42,
					RequestID:  requestID,
					Message:    "Approve this action?",
				},
			}
		}, nil)
		cookie := loginCookie(t, app.handler)
		query := fmt.Sprintf("holder=%s&request_id=%s&raised_at_ms=42", holder, requestID)
		response := request(app.handler, http.MethodGet, "/api/v1/sessions/session-1/notification-message?"+query, cookieHeader(cookie), "")
		if response.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200: %s", response.Code, response.Body)
		}
		want := map[string]any{"session_id": holder, "text": "Approve this action?"}
		if got := jsonValue(t, response.Body.String()); !reflect.DeepEqual(got, want) {
			t.Fatalf("body = %v, want %v", got, want)
		}
		for _, stale := range []string{
			fmt.Sprintf("holder=wrong&request_id=%s&raised_at_ms=42", requestID),
			fmt.Sprintf("holder=%s&request_id=stale&raised_at_ms=42", holder),
			fmt.Sprintf("holder=%s&request_id=%s&raised_at_ms=41", holder, requestID),
		} {
			response := request(app.handler, http.MethodGet, "/api/v1/sessions/session-1/notification-message?"+stale, cookieHeader(cookie), "")
			if response.Code != http.StatusNotFound {
				t.Fatalf("%s: status = %d, want 404", stale, response.Code)
			}
		}
		missing := request(app.handler, http.MethodGet, "/api/v1/sessions/unknown-session/notification-message?"+query, cookieHeader(cookie), "")
		if missing.Code != http.StatusNotFound {
			t.Fatalf("an unknown session: status = %d, want 404", missing.Code)
		}
	}
}

func withPendingElicitation(t *testing.T) func(*ViewerSnapshot) {
	return func(snapshot *ViewerSnapshot) {
		snapshot.Sessions.Rows.GetMut("session-1").PendingElicitations = []core.ElicitationRequest{sampleElicitation(t)}
	}
}

func TestElicitationAnswerIsTypedAndForwarded(t *testing.T) {
	app := newViewerApp(t, nil, withPendingElicitation(t), nil)
	cookie := loginCookie(t, app.handler)
	done := startViewerRequest(app.handler, http.MethodPost, "/api/v1/actions",
		map[string]string{"Cookie": cookie, "Content-Type": "application/json"},
		`{"action":"respond-elicitation","session_id":"session-1","elicitation_id":"elicitation-1","response":{"action":"accept","content":{"question_0":"reusable"}}}`)
	action := receiveAction(t, app.actions)
	want := ControllerActionRespondElicitation{
		SessionID:     "session-1",
		ElicitationID: "elicitation-1",
		Response:      accept([2]string{"question_0", "reusable"}),
	}
	if got, ok := action.Action.(ControllerActionRespondElicitation); !ok || !reflect.DeepEqual(got, want) {
		t.Fatalf("action = %#v, want %#v", action.Action, want)
	}
	action.Reply.Send(AcceptedOutcome())
	if response := awaitResponse(t, done); response.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", response.Code)
	}
}

func TestElicitationAnswerForAnUnknownRequestIsRefusedWithoutReachingTheController(t *testing.T) {
	app := newViewerApp(t, nil, withPendingElicitation(t), nil)
	cookie := loginCookie(t, app.handler)
	response := postJSON(app.handler, "/api/v1/actions", cookieHeader(cookie),
		`{"action":"respond-elicitation","session_id":"session-1","elicitation_id":"elicitation-9","response":{"action":"cancel"}}`)
	if response.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", response.Code)
	}
	if !noAction(app.actions) {
		t.Fatal("the answer reached the controller")
	}
}

// The viewer renders a control because a capability says so. An action whose
// capability is false is refused at the boundary, so a forged request gets the
// same answer a well-behaved viewer would never ask for.
func TestActionsAreRefusedWhenTheirCapabilityIsFalse(t *testing.T) {
	// Refusing a Restart asks the store whether a container upgrade is held.
	if !inIsolatedStore(t, "TestActionsAreRefusedWhenTheirCapabilityIsFalse") {
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer func() {
		if err := writer.Shutdown(); err != nil {
			t.Error(err)
		}
	}()
	for _, test := range []struct{ body, capability string }{
		{`{"action":"destroy","session_id":"session-1"}`, "typed destroy route"},
		{`{"action":"interrupt-turn","session_id":"session-1"}`, "cancel_turn"},
		{`{"action":"set-plan-mode","session_id":"session-1","active":true}`, "set_plan_mode"},
		{`{"action":"set-config","session_id":"session-1","key":"model","value":"x"}`, "set_config"},
		{`{"action":"change-workspace","session_id":"session-1","workspace_id":"workspace-2"}`, "change_workspace"},
		{`{"action":"set-container-settings","session_id":"session-1","cpus":"2","memory":"4g","mounts":[{"source":"/srv/data","destination":"/data","read_only":true}]}`, "container_settings"},
		{`{"action":"restart","session_id":"session-1"}`, "restart"},
		{`{"action":"interrupt-all","session_id":"session-1"}`, "interrupt_all"},
	} {
		app := newPlainViewerApp(t)
		for _, credential := range []map[string]string{cookieHeader(testViewerCookie()), bearerHeader("test-api-token")} {
			response := postJSON(app.handler, "/api/v1/actions", credential, test.body)
			if response.Code < 400 || response.Code >= 500 {
				t.Fatalf("%s was accepted: %d", test.capability, response.Code)
			}
			if !noAction(app.actions) {
				t.Fatalf("%s reached the controller", test.capability)
			}
		}
	}
}

func TestOperatorAwayActionIsSessionlessAndReachesController(t *testing.T) {
	app := newViewerApp(t, nil, func(snapshot *ViewerSnapshot) { snapshot.Sessions = ViewerSessions{} }, nil)
	cookie := loginCookie(t, app.handler)
	done := startViewerRequest(app.handler, http.MethodPost, "/api/v1/actions",
		map[string]string{"Cookie": cookie, "Content-Type": "application/json"}, `{"action":"set-operator-away","away":true}`)
	action := receiveAction(t, app.actions)
	if got, ok := action.Action.(ControllerActionSetOperatorAway); !ok || !got.Away {
		t.Fatalf("action = %#v, want SetOperatorAway{Away: true}", action.Action)
	}
	action.Reply.Send(AcceptedOutcome())
	if response := awaitResponse(t, done); response.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", response.Code)
	}
}

func TestOperatorActivityActionIsSessionlessAndReachesController(t *testing.T) {
	app := newViewerApp(t, nil, func(snapshot *ViewerSnapshot) { snapshot.Sessions = ViewerSessions{} }, nil)
	cookie := loginCookie(t, app.handler)
	done := startViewerRequest(app.handler, http.MethodPost, "/api/v1/actions",
		map[string]string{"Cookie": cookie, "Content-Type": "application/json"}, `{"action":"record-operator-activity"}`)
	action := receiveAction(t, app.actions)
	if _, ok := action.Action.(ControllerActionRecordOperatorActivity); !ok {
		t.Fatalf("action = %#v, want RecordOperatorActivity", action.Action)
	}
	action.Reply.Send(AcceptedOutcome())
	if response := awaitResponse(t, done); response.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", response.Code)
	}
}

// selectConfigOption is `SessionConfigOption::select` as the schema reads it.
func selectConfigOption(t *testing.T, id, name, current, category string, values ...string) acpschema.SessionConfigOption {
	t.Helper()
	options := make([]map[string]any, len(values))
	for i, value := range values {
		options[i] = map[string]any{"value": value, "name": value}
	}
	wire := map[string]any{"id": id, "name": name, "type": "select", "currentValue": current, "options": options}
	if category != "" {
		wire["category"] = category
	}
	encoded, err := json.Marshal(wire)
	if err != nil {
		t.Fatal(err)
	}
	var option acpschema.SessionConfigOption
	if err := json.Unmarshal(encoded, &option); err != nil {
		t.Fatalf("the fixture describes a select the schema accepts: %v", err)
	}
	return option
}

func TestGuardianPermissionModeIsHiddenAndRefusedByApi(t *testing.T) {
	// Muse container images built before muse-acp 0.10 carry the approval
	// policy on `mode` instead of `approval_mode`; the worker enforces it
	// there, so that is the selector the policy owns.
	autoReview := func() acpschema.SessionConfigOption {
		return selectConfigOption(t, "auto_review", "Auto review", "on", "", "on", "off")
	}
	for _, test := range []struct {
		harness core.HarnessKind
		raw     []acpschema.SessionConfigOption
		value   string
	}{
		{core.HarnessKindClaude, []acpschema.SessionConfigOption{
			selectConfigOption(t, "mode", "Mode", "auto", "mode", "default", "auto", "bypassPermissions"),
		}, "bypassPermissions"},
		{core.HarnessKindMuse, []acpschema.SessionConfigOption{
			selectConfigOption(t, "mode", "Mode", "promptUnmatched", "mode", "promptUnmatched", "allowAll"),
			autoReview(),
		}, "allowAll"},
	} {
		enforcement, ok := test.harness.ResolveExecutionEnforcement(core.ExecutionPolicyConfiguredApprovals, core.ApprovalChoices{})
		var enforcementPointer *core.ExecutionEnforcement
		if ok {
			enforcementPointer = &enforcement
		}
		app := newViewerApp(t, nil, func(snapshot *ViewerSnapshot) {
			session := snapshot.Sessions.Rows.GetMut("session-1")
			session.HarnessKind = test.harness.ID()
			session.Capabilities.SetConfig = true
			session.ExecutionEnforcement = enforcementPointer
			facts := core.AcpSessionFactsFromOperational(test.harness, nil, test.raw, nil)
			session.ConfigOptions = ViewerConfigOptions(test.raw, &facts)
			session.PolicyConfigKeys = FilterPolicyConfigOptions(&session.ConfigOptions, enforcementPointer, test.raw)
			if len(session.ConfigOptions) != 0 {
				t.Fatalf("%v: config options = %v, want none", test.harness, session.ConfigOptions)
			}
		}, nil)
		response := request(app.handler, http.MethodGet, "/api/v1/sessions/session-1/row", cookieHeader(testViewerCookie()), "")
		if response.Code != http.StatusOK {
			t.Fatalf("%v: status = %d, want 200", test.harness, response.Code)
		}
		row := jsonBody(t, response)["row"].(map[string]any)
		if options, present := row["config_options"]; present && len(options.([]any)) != 0 {
			t.Fatalf("%v: the row publishes config options %v", test.harness, options)
		}
		response = postAction(app.handler, testViewerCookie(),
			fmt.Sprintf(`{"action":"set-config","session_id":"session-1","key":"mode","value":"%s"}`, test.value))
		if response.Code != http.StatusBadRequest {
			t.Fatalf("%v: status = %d, want 400", test.harness, response.Code)
		}
		if !strings.Contains(response.Body.String(), "permission policy") {
			t.Fatalf("%v: body %s does not name the permission policy", test.harness, response.Body)
		}
		if !noAction(app.actions) {
			t.Fatalf("%v: the action reached the controller", test.harness)
		}
	}
}

// A setting the harness never advertised is not a setting. Forwarding one asks
// the agent to refuse something the viewer should never have offered.
func TestAConfigKeyTheHarnessNeverAdvertisedIsRefused(t *testing.T) {
	capable := func(snapshot *ViewerSnapshot) {
		session := snapshot.Sessions.Rows.GetMut("session-1")
		session.Capabilities.SetConfig = true
		session.ConfigOptions = []ViewerConfigOption{{
			Key:     "model",
			Label:   "model",
			Choices: []ViewerConfigChoice{{Value: "sonnet", Name: "Sonnet"}},
		}}
	}
	for _, test := range []struct{ body, why string }{
		{`{"action":"set-config","session_id":"session-1","key":"effort","value":"high"}`, "an unadvertised key"},
		{`{"action":"set-config","session_id":"session-1","key":"model","value":"gpt-9"}`, "an unoffered value"},
	} {
		app := newViewerApp(t, nil, capable, nil)
		response := postAction(app.handler, testViewerCookie(), test.body)
		if response.Code != http.StatusBadRequest {
			t.Fatalf("%s was accepted: %d", test.why, response.Code)
		}
		if !noAction(app.actions) {
			t.Fatalf("%s reached the controller", test.why)
		}
	}

	// The value the harness did advertise is forwarded unchanged.
	app := newViewerApp(t, nil, capable, nil)
	done := startViewerRequest(app.handler, http.MethodPost, "/api/v1/actions",
		map[string]string{"Cookie": testViewerCookie(), "Content-Type": "application/json"},
		`{"action":"set-config","session_id":"session-1","key":"model","value":"sonnet"}`)
	action := receiveAction(t, app.actions)
	if got, ok := action.Action.(ControllerActionSetConfig); !ok || got.Key != "model" || got.Value != "sonnet" {
		t.Fatalf("the advertised value was not forwarded unchanged: %#v", action.Action)
	}
	action.Reply.Send(AcceptedOutcome())
	if response := awaitResponse(t, done); response.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", response.Code)
	}
}

// A dirty-worktree acknowledgement names the repositories the person was
// shown. A bare yes could be replayed against a set they never saw.
func TestADirtyAcknowledgementIsBoundedAndNamesRepositories(t *testing.T) {
	names := make([]string, 40)
	for i := range names {
		names[i] = fmt.Sprintf(`"repo-%d"`, i)
	}
	for _, test := range []struct{ ack, why string }{
		{strings.Join(names, ","), "an unbounded acknowledgement"},
		{`""`, "an empty repository name"},
	} {
		app := newPlainViewerApp(t)
		body := fmt.Sprintf(`{"action":"new","workspace_id":"default","profile_id":"codex-1","bundle_id":"hel","target_id":"podman","dirty_ack":[%s]}`, test.ack)
		response := postAction(app.handler, testViewerCookie(), body)
		if response.Code != http.StatusBadRequest {
			t.Fatalf("%s: status = %d, want 400", test.why, response.Code)
		}
		if !noAction(app.actions) {
			t.Fatalf("%s reached the controller", test.why)
		}
	}
}

// A composer is for a prompt. The bound exists so one viewer cannot fill the
// daemon's database with text it never sent.
func TestAnOversizedDraftIsRefusedWithAStableCode(t *testing.T) {
	stored := make(chan struct{}, 1)
	app := newViewerApp(t, nil, nil, &callBackend{stored: stored})
	encoded, err := json.Marshal(map[string]string{"draft": strings.Repeat("x", maxDraftBytes+1)})
	if err != nil {
		t.Fatal(err)
	}
	response := request(app.handler, http.MethodPut, "/api/v1/sessions/session-1/draft",
		map[string]string{"Cookie": testViewerCookie(), "Content-Type": "application/json"}, string(encoded))
	if response.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", response.Code)
	}
	if !noValue(stored) {
		t.Fatal("an oversized draft was stored")
	}
}

// A search that is not a search is refused before it reaches a database.
func TestPromptHistoryRefusesAnUnknownScope(t *testing.T) {
	stored := make(chan struct{}, 1)
	app := newViewerApp(t, nil, nil, &callBackend{stored: stored})
	response := request(app.handler, http.MethodGet, "/api/v1/sessions/session-1/prompt-history?q=ship&scope=everything",
		cookieHeader(testViewerCookie()), "")
	if response.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", response.Code)
	}
	if !noValue(stored) {
		t.Fatal("the search reached the controller")
	}
}

// newPreflight is `new_preflight`: every preflight test in this module asks
// about a new session.
func newPreflight(t *testing.T, call viewerPreflightCall) *viewerNewPreflightCall {
	t.Helper()
	if call.newSession == nil {
		t.Fatalf("expected a new-session preflight, got %+v", call)
	}
	return call.newSession
}

// The browser's mount JSON must survive both HTTP boundaries unchanged,
// including the legacy read_only representation for copy-on-write.
func TestNewSessionMountsCrossPreflightAndCreationBoundaries(t *testing.T) {
	const mounts = `[
		{"source": "/srv/reference", "destination": "/reference", "read_only": true},
		{"source": "/srv/cache", "destination": "/cache", "read_only": false},
		{"source": "/srv/work", "destination": "/work", "read_only": false, "access": "rw"}
	]`
	var expected []core.AdditionalMount
	if err := json.Unmarshal([]byte(mounts), &expected); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"profile_id":"codex-1","bundle_id":"hel","target_id":"podman","additional_mounts":%s}`, mounts)
	app := newPlainViewerApp(t)
	done := startViewerRequest(app.handler, http.MethodPost, "/api/v1/preflight/new",
		map[string]string{"Authorization": "Bearer test-api-token", "Content-Type": "application/json"}, body)
	call := newPreflight(t, receiveCall(t, app.preflights, "the preflight"))
	if !reflect.DeepEqual(call.additionalMounts, expected) {
		t.Fatalf("mounts = %#v, want %#v", call.additionalMounts, expected)
	}
	call.reply.Send(InnerErr[client.PreflightNew, PreflightFailure](PreflightFailureInvalidMount{}))
	response := awaitResponse(t, done)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", response.Code)
	}
	want := map[string]any{"error": "attached directory validation failed; check that each host directory exists and is accessible on the selected target's host"}
	if got := jsonValue(t, response.Body.String()); !reflect.DeepEqual(got, want) {
		t.Fatalf("body = %v, want %v", got, want)
	}

	app = newPlainViewerApp(t)
	actionBody := strings.Replace(body, `{"profile_id"`, `{"action":"new","profile_id"`, 1)
	done = startViewerRequest(app.handler, http.MethodPost, "/api/v1/actions",
		map[string]string{"Cookie": testViewerCookie(), "Content-Type": "application/json"}, actionBody)
	action := receiveAction(t, app.actions)
	created, ok := action.Action.(ControllerActionNew)
	if !ok {
		t.Fatalf("action = %#v, want New", action.Action)
	}
	if !reflect.DeepEqual(created.AdditionalMounts, expected) {
		t.Fatalf("mounts = %#v, want %#v", created.AdditionalMounts, expected)
	}
	if !created.RememberLaunchChoices {
		t.Fatal("the viewer's new session does not remember its launch choices")
	}
	created2 := "created"
	action.Reply.Send(ActionOutcomeAccepted{ID: &created2})
	if response := awaitResponse(t, done); response.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", response.Code)
	}
}

// Refuse unsafe or unsupported mounts before either endpoint asks the daemon
// to inspect a host or launch a session.
func TestNewSessionMountBoundariesRefuseUnsafeAndUnsupportedPaths(t *testing.T) {
	for _, endpoint := range []string{"/api/v1/preflight/new", "/api/v1/actions"} {
		for _, test := range []struct {
			target, directory, mounts string
		}{
			{"raw", `"/project"`, `[{"source": "/srv/data", "destination": "/data", "read_only": true}]`},
			{"podman", `null`, `[{"source": "relative", "destination": "/data", "read_only": true}]`},
			{"podman", `null`, `[{"source": "/srv/data", "destination": "/data/../private", "read_only": true}]`},
			{"podman", `null`, `[{"source": "/srv/one", "destination": "/data", "read_only": true}, {"source": "/srv/two", "destination": "/data", "read_only": false}]`},
		} {
			app := newPlainViewerApp(t)
			action := ""
			if endpoint == "/api/v1/actions" {
				action = `"action":"new",`
			}
			body := fmt.Sprintf(`{%s"profile_id":"codex-1","bundle_id":"hel","target_id":%q,"project_directory":%s,"additional_mounts":%s}`,
				action, test.target, test.directory, test.mounts)
			response := postJSON(app.handler, endpoint, cookieHeader(testViewerCookie()), body)
			if response.Code != http.StatusBadRequest {
				t.Fatalf("%s: %s: status = %d, want 400", endpoint, body, response.Code)
			}
			if !noAction(app.actions) {
				t.Fatalf("%s: the action reached the controller", endpoint)
			}
			if !noCall(app.preflights) {
				t.Fatalf("%s: the preflight reached the controller", endpoint)
			}
		}
	}
}

// A session the projection does not have never reaches the controller.
func TestAResumePreflightForAnUnknownSessionIsRefusedWithoutTheController(t *testing.T) {
	app := newPlainViewerApp(t)
	response := postJSON(app.handler, "/api/v1/preflight/resume", cookieHeader(testViewerCookie()),
		`{"session_id":"missing","target_id":"podman"}`)
	if response.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", response.Code)
	}
	if !noCall(app.preflights) {
		t.Fatal("the preflight reached the controller")
	}
}

// The web Resume action refuses a restore's placement before the controller
// decides anything, so the preflight a browser runs first must answer that
// refusal in the same words, in the caller's language, rather than call the
// session ready (#3242).
func TestAResumePreflightAnswersTheResumeActionsRefusalForARestoreWithoutTheController(t *testing.T) {
	app := newPlainViewerApp(t)
	snapshot := app.server.snapshotTx.Borrow()
	session := snapshot.Sessions.Rows.GetShared("session-1")
	refusal := validationRefusal(t, validateAction(ControllerActionResume{
		SessionID: session.ID, WorkspaceID: session.WorkspaceID, ProfileID: "deleted",
		TargetID: "podman", Queue: core.ResumeQueueDispositionStart,
	}, &snapshot))
	if refusal.status != http.StatusBadRequest || refusal.words.IsZero() {
		t.Fatalf("the Resume action answered %d %q, want a worded 400", refusal.status, refusal.message)
	}
	for _, language := range []string{"en", "fr"} {
		done := startViewerRequest(app.handler, http.MethodPost, "/api/v1/preflight/resume",
			map[string]string{"Cookie": testViewerCookie(), "Content-Type": "application/json", "Accept-Language": language},
			`{"session_id":"session-1","profile_id":"deleted","target_id":"podman"}`)
		response := awaitResponse(t, done)
		want := map[string]any{"kind": "unavailable", "detail": refusal.words.In(l10n.For(l10n.Language(language)))}
		if response.Code != http.StatusOK || !reflect.DeepEqual(jsonValue(t, response.Body.String()), want) {
			t.Fatalf("%s preflight = %d %s, want 200 %v", language, response.Code, response.Body, want)
		}
	}
	if !noCall(app.preflights) {
		t.Fatal("the preflight reached the controller")
	}
}

// A parked wake and a failed-launch retry restore nothing, and the daemon
// alone decides their placement (#3400): the web Resume action passes them
// through, and the preflight asks the daemon, whatever the snapshot says
// about the target or the profile.
func TestResumePreflightDefersWakesAndLaunchRetriesToTheDaemon(t *testing.T) {
	for _, test := range []struct {
		name, request string
		adjust        func(*core.Config, *core.StateState)
		session       func(*ViewerSnapshot, *ViewerSession)
	}{
		{
			name:    "failed launch retried on a turned-off runtime",
			request: `{"session_id":"session-1","target_id":"off"}`,
			adjust: func(config *core.Config, state *core.StateState) {
				config.Targets["off"] = config.Targets["podman"]
				config.DisabledTargets = map[string]struct{}{"off": {}}
				record, _ := state.Sessions.Get("session-1")
				record.State = core.SessionStateError
				state.Sessions.Insert("session-1", record)
			},
			session: func(_ *ViewerSnapshot, session *ViewerSession) {
				session.FailedLaunchRetry, session.TargetID = true, "off"
			},
		},
		{
			name:    "parked session on a target its checkout cannot resume on",
			request: `{"session_id":"session-1","profile_id":"codex-1","target_id":"raw"}`,
			adjust:  parkSessionOne,
			session: func(_ *ViewerSnapshot, session *ViewerSession) {
				session.IncompatibleResumeTargets = []string{"raw"}
				session.ResumeRefusals = map[string]l10n.Message{
					"raw": l10n.Msg("this session opens %s on %s; resume it on a bare target on that host", "/srv/project", "dev@builder"),
				}
			},
		},
		{
			name:    "parked session on a runtime that is not installed",
			request: `{"session_id":"session-1","target_id":"podman"}`,
			adjust:  parkSessionOne,
			session: func(snapshot *ViewerSnapshot, _ *ViewerSession) {
				for i := range snapshot.Targets {
					if snapshot.Targets[i].ID == "podman" {
						snapshot.Targets[i].RuntimeMissing = true
					}
				}
			},
		},
		{
			name:    "parked session whose profile was deleted",
			request: `{"session_id":"session-1","target_id":"podman"}`,
			adjust:  parkSessionOne,
			session: func(_ *ViewerSnapshot, session *ViewerSession) { session.ProfileID = "deleted" },
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			app := newViewerApp(t, nil, func(snapshot *ViewerSnapshot) {
				config, state := sampleConfigState()
				test.adjust(&config, &state)
				*snapshot = ViewerSnapshotFromConfigState(&config, &state, 1)
				test.session(snapshot, snapshot.Sessions.Rows.GetMut("session-1"))
			}, nil)
			snapshot := app.server.snapshotTx.Borrow()
			session := snapshot.Sessions.Rows.GetShared("session-1")
			var request preflightResumeRequest
			if err := json.Unmarshal([]byte(test.request), &request); err != nil {
				t.Fatal(err)
			}
			profile := session.ProfileID
			if request.ProfileID != nil {
				profile = *request.ProfileID
			}
			err := validateAction(ControllerActionResume{
				SessionID: session.ID, WorkspaceID: session.WorkspaceID, ProfileID: profile,
				TargetID: request.TargetID, Queue: core.ResumeQueueDispositionStart,
			}, &snapshot)
			if err != nil {
				t.Fatal(err)
			}
			done := startViewerRequest(app.handler, http.MethodPost, "/api/v1/preflight/resume", map[string]string{"Cookie": testViewerCookie(), "Content-Type": "application/json"}, test.request)
			call := receiveCall(t, app.preflights, "the controller to be asked")
			call.resume.reply.Send(InnerOk[PreflightResume, PreflightFailure](PreflightResumeReady{}))
			response := awaitResponse(t, done)
			if response.Code != http.StatusOK || !reflect.DeepEqual(jsonValue(t, response.Body.String()), map[string]any{"kind": "ready"}) {
				t.Fatalf("preflight = %d %s", response.Code, response.Body)
			}
		})
	}
}

func parkSessionOne(_ *core.Config, state *core.StateState) {
	record, _ := state.Sessions.Get("session-1")
	record.State = core.SessionStateParked
	state.Sessions.Insert("session-1", record)
}

// A browser reads why a session cannot resume there in its own language, and
// a check the controller could not finish as just that, without the details
// of why: a host path, Git's output or an SSH diagnostic.
func TestAResumePreflightWordsItsRefusalAndHidesWhyItCouldNotCheck(t *testing.T) {
	const diagnostic = "fatal: could not read /home/private/project: ssh: connect to host unreachable.invalid port 22: Connection refused"
	for _, test := range []struct {
		name   string
		answer InnerResult[PreflightResume, PreflightFailure]
		status int
		want   map[string]any
	}{
		{
			name: "refused",
			answer: InnerOk[PreflightResume, PreflightFailure](PreflightResumeUnavailable{
				Detail: diagnostic,
				Words:  l10n.Msg("this session opens %s on %s; resume it on a bare target on that host", "/srv/project", "dev@builder"),
			}),
			status: http.StatusOK,
			want:   map[string]any{"kind": "unavailable", "detail": "cette session ouvre /srv/project sur dev@builder ; reprenez-la sur une cible bare de cet hôte"},
		},
		{
			name:   "could not check",
			answer: InnerErr[PreflightResume, PreflightFailure](PreflightFailureController{Message: diagnostic}),
			status: http.StatusServiceUnavailable,
			want:   map[string]any{"error": "le contrôleur n'a pas pu vérifier cette copie de travail"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			app := newPlainViewerApp(t)
			done := startViewerRequest(app.handler, http.MethodPost, "/api/v1/preflight/resume",
				map[string]string{"Cookie": testViewerCookie(), "Content-Type": "application/json", "Accept-Language": "fr"},
				`{"session_id":"session-1","target_id":"podman"}`)
			call := receiveCall(t, app.preflights, "the controller to be asked")
			if call.resume == nil {
				t.Fatalf("expected a resume preflight, got %+v", call)
			}
			call.resume.reply.Send(test.answer)
			response := awaitResponse(t, done)
			if response.Code != test.status {
				t.Fatalf("status = %d, want %d: %s", response.Code, test.status, response.Body.String())
			}
			if got := jsonValue(t, response.Body.String()); !reflect.DeepEqual(got, test.want) {
				t.Fatalf("body = %v, want %v", got, test.want)
			}
		})
	}
}

func TestABarePreflightValidationFailureIsActionableWithoutItsDetails(t *testing.T) {
	app := newPlainViewerApp(t)
	done := startViewerRequest(app.handler, http.MethodPost, "/api/v1/preflight/new",
		map[string]string{"Cookie": testViewerCookie(), "Content-Type": "application/json"},
		`{"profile_id":"codex-1","bundle_id":"hel","target_id":"raw","project_directory":"/private/project"}`)
	call := newPreflight(t, receiveCall(t, app.preflights, "the controller to be asked"))
	call.reply.Send(InnerErr[client.PreflightNew, PreflightFailure](PreflightFailureValidation{}))
	response := awaitResponse(t, done)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", response.Code)
	}
	want := map[string]any{"error": "project validation failed; check that the directory exists and is accessible, and that Git can inspect it if it is a Git project"}
	if got := jsonValue(t, response.Body.String()); !reflect.DeepEqual(got, want) {
		t.Fatalf("body = %v, want %v", got, want)
	}
	if strings.Contains(response.Body.String(), "/private/project") {
		t.Fatalf("the answer names the project: %s", response.Body)
	}

	for path, message := range map[string]string{
		"relative":            "Saisissez un chemin absolu ou un chemin commençant par ~/.",
		"/private/../project": "Le chemin ne doit pas contenir '..'.",
	} {
		done := startViewerRequest(app.handler, http.MethodPost, "/api/v1/preflight/new",
			map[string]string{"Cookie": testViewerCookie(), "Content-Type": "application/json", "Accept-Language": "fr"},
			fmt.Sprintf(`{"profile_id":"codex-1","bundle_id":"hel","target_id":"raw","project_directory":%q}`, path))
		response := awaitResponse(t, done)
		want := map[string]any{"error": message}
		if response.Code != http.StatusBadRequest || !reflect.DeepEqual(jsonValue(t, response.Body.String()), want) {
			t.Fatalf("%s: localized refusal = %d %s", path, response.Code, response.Body)
		}
	}
}

// A terminal's preflight answers a failure the daemon could not check with
// 500, and a refusal with the status of its kind.
func TestALoopbackPreflightAnswersAnInfrastructureFailureAsAServerError(t *testing.T) {
	app := newPlainViewerApp(t)
	app.server.options.SetLoopbackToken("terminal-token")
	handler := serve(app.server.options)
	for _, tc := range []struct {
		err    error
		status int
	}{
		{errors.New("ssh: connect to host build.example port 22: Connection refused"), http.StatusInternalServerError},
		{core.RefusalPrecondition("host key changed"), http.StatusConflict},
		{core.RefusalUnusable("missing directory"), http.StatusBadRequest},
	} {
		done := startViewerRequest(handler, http.MethodPost, "/api/v1/preflight/new",
			map[string]string{"Authorization": "Bearer terminal-token", "Content-Type": "application/json"},
			`{"profile_id":"codex-1","bundle_id":"hel","target_id":"podman"}`)
		call := newPreflight(t, receiveCall(t, app.preflights, "the controller to be asked"))
		call.reply.Send(InnerErr[client.PreflightNew, PreflightFailure](PreflightFailureTerminal{Err: tc.err}))
		response := awaitResponse(t, done)
		if response.Code != tc.status || !strings.Contains(response.Body.String(), tc.err.Error()) {
			t.Errorf("got %d %s, want %d with %q", response.Code, response.Body, tc.status, tc.err)
		}
	}
}

type preflightHandoffBackend struct{ viewerTestBackend }

func (*preflightHandoffBackend) PreflightNew(_ context.Context, _ client.NewSessionPreflightRequest, _ bool, admission *core.UpgradeWork, _ context.Context) (InnerResult[client.PreflightNew, PreflightFailure], error) {
	admission.Release()
	return InnerResult[client.PreflightNew, PreflightFailure]{}, core.UpgradeHandoffWaitingRefusal()
}

func TestPreflightNewAnswersAnUpgradeHandoffAs503(t *testing.T) {
	app := newPlainViewerApp(t)
	app.server.options.SetLoopbackToken("terminal-token")
	app.server.options.SetSubagentBackend(&preflightHandoffBackend{})
	handler := serve(app.server.options)
	for name, headers := range map[string]map[string]string{
		"web":      {"Cookie": testViewerCookie()},
		"terminal": {"Authorization": "Bearer terminal-token"},
	} {
		t.Run(name, func(t *testing.T) {
			headers["Content-Type"] = "application/json"
			done := startViewerRequest(handler, http.MethodPost, "/api/v1/preflight/new", headers,
				`{"profile_id":"codex-1","bundle_id":"hel","target_id":"podman"}`)
			response := awaitResponse(t, done)
			if response.Code != http.StatusServiceUnavailable {
				t.Fatalf("status = %d, want 503: %s", response.Code, response.Body)
			}
			got, _ := jsonValue(t, response.Body.String()).(map[string]any)
			if got["code"] != core.HandoffRefusalCode {
				t.Fatalf("body = %v, want code %q", got, core.HandoffRefusalCode)
			}
			if response.Header().Get("Retry-After") != "1" || response.Header().Get(UpgradeHeader) != "pending" {
				t.Fatalf("headers = %v, want the handoff retry marks", response.Header())
			}
		})
	}
}

func TestABundlePreflightControllerFailureKeepsTheGenericServiceError(t *testing.T) {
	app := newPlainViewerApp(t)
	done := startViewerRequest(app.handler, http.MethodPost, "/api/v1/preflight/new",
		map[string]string{"Cookie": testViewerCookie(), "Content-Type": "application/json"},
		`{"profile_id":"codex-1","bundle_id":"hel","target_id":"podman"}`)
	call := newPreflight(t, receiveCall(t, app.preflights, "the controller to be asked"))
	call.reply.Send(InnerErr[client.PreflightNew, PreflightFailure](PreflightFailureController{Message: "private /source/hel details"}))
	response := awaitResponse(t, done)
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", response.Code)
	}
	want := map[string]any{"error": "the controller could not check this project"}
	if got := jsonValue(t, response.Body.String()); !reflect.DeepEqual(got, want) {
		t.Fatalf("body = %v, want %v", got, want)
	}
	if strings.Contains(response.Body.String(), "/source/hel") {
		t.Fatalf("the answer names the source: %s", response.Body)
	}
}

// Neither an unknown target nor an implausible prefix is worth a shell.
func TestAPathCompletionRejectsUnknownTargetsAndOversizedPrefixes(t *testing.T) {
	encoded, err := json.Marshal(map[string]string{"prefix": strings.Repeat("/", 4097)})
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct{ body, why string }{
		{`{"target_id":"missing","prefix":"/srv/"}`, "an unknown target"},
		{string(encoded), "an oversized prefix"},
	} {
		app := newPlainViewerApp(t)
		response := postJSON(app.handler, "/api/v1/paths/complete", cookieHeader(testViewerCookie()), test.body)
		if response.Code != http.StatusBadRequest {
			t.Fatalf("%s: status = %d, want 400", test.why, response.Code)
		}
		if !noCall(app.preflights) {
			t.Fatalf("%s reached the controller", test.why)
		}
	}
}

// Directory completion must authenticate the caller before asking the
// controller.
func TestAPathCompletionRequiresAuthenticationBeforeDispatch(t *testing.T) {
	app := newPlainViewerApp(t)
	const body = `{"prefix":"/srv/"}`
	response := postJSON(app.handler, "/api/v1/paths/complete", nil, body)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", response.Code)
	}
	if !noCall(app.preflights) {
		t.Fatal("an unauthenticated request reached the controller")
	}

	done := startViewerRequest(app.handler, http.MethodPost, "/api/v1/paths/complete",
		map[string]string{"Authorization": "Bearer test-api-token", "Content-Type": "application/json"}, body)
	call := receiveCall(t, app.preflights, "the path completion")
	if call.completePath == nil {
		t.Fatalf("expected path completion, got %+v", call)
	}
	if call.completePath.prefix != "/srv/" {
		t.Fatalf("prefix = %q, want /srv/", call.completePath.prefix)
	}
	call.completePath.reply.Send(InnerOk[core.PathCompletion, string](core.PathCompletion{}))
	if response := awaitResponse(t, done); response.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", response.Code)
	}
}

// An invalid Git identity reaches validation only after authentication.
func TestSavingTheGitIdentityValidatesAfterAuthentication(t *testing.T) {
	app := newPlainViewerApp(t)
	const body = `{"name":"","email":""}`
	response := postJSON(app.handler, "/api/v1/git-identity", nil, body)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", response.Code)
	}
	response = postJSON(app.handler, "/api/v1/git-identity", bearerHeader("test-api-token"), body)
	if response.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422", response.Code)
	}
}

func TestPriorityControllerActionValidatesAndDispatches(t *testing.T) {
	app := newPlainViewerApp(t)
	app.server.options.SetSubagentBackend(&FakeBackend{dashboardBackend: &profileBackend{}})
	app.handler = serve(app.server.options)
	cookie := loginCookie(t, app.handler)
	body := `{"action":"priority-action","priority_action":{"session_id":"session-1","item_id":"reply:session-1:r","action":"dismiss"}}`
	response := postAction(app.handler, cookie, body)
	if response.Code != http.StatusOK || response.Body.String() != `{"incarnation":"test","notifications_revision":2,"activity_revision":3}` {
		t.Fatalf("result: %d %s", response.Code, response.Body)
	}
	bad := strings.Replace(body, `"session_id":"session-1"`, `"session_id":"missing"`, 1)
	if response := postAction(app.handler, cookie, bad); response.Code != http.StatusBadRequest && response.Code != http.StatusNotFound {
		t.Fatalf("unknown session: %d", response.Code)
	}
}
