// Port of the route tests of mj-server/src/server/tests.rs: actions that reach
// the controller, the snapshot, row and conversation reads, the security
// headers and the embedded web application.

package server

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

const confirmedMoveBody = `{"action":"move","request":{"preparation":{"selection":{"session_id":"session-1","profile_id":"codex-1","target_template_id":"podman","clear_resource_allocation":false,"additional_mounts":null,"resource_allocation":null},"source_profile_id":"codex-1","source_target_template_id":"podman","cross_harness":false,"active":false,"queued_commands":[],"fingerprint":"fingerprint","operation_id":"move-1"},"queue":null,"acknowledge_interruption":false}}`

func TestConfirmedMoveActionForwardsTheFingerprintedRequest(t *testing.T) {
	app := newViewerApp(t, nil, func(snapshot *ViewerSnapshot) {
		snapshot.Sessions.Rows.GetMut("session-1").Capabilities.MoveSession = true
	}, nil)
	cookie := loginCookie(t, app.handler)
	done := startViewerRequest(app.handler, http.MethodPost, "/api/v1/actions",
		map[string]string{"Cookie": cookie, "Content-Type": "application/json"},
		confirmedMoveBody)
	action := receiveAction(t, app.actions)
	if _, ok := action.Action.(ControllerActionMove); !ok {
		t.Fatalf("action = %#v, want Move", action.Action)
	}
	action.Reply.Send(AcceptedOutcome())
	if response := awaitResponse(t, done); response.Code != http.StatusAccepted || response.Body.Len() != 0 {
		t.Fatalf("want empty 202, got %d %s", response.Code, response.Body)
	}
}

func TestMoveResizeNoticeUsesTheViewerLanguage(t *testing.T) {
	app := newViewerApp(t, nil, func(snapshot *ViewerSnapshot) {
		snapshot.Sessions.Rows.GetMut("session-1").Capabilities.MoveSession = true
	}, nil)
	headers := map[string]string{"Cookie": loginCookie(t, app.handler), "Content-Type": "application/json", "Accept-Language": "fr"}
	body := strings.Replace(confirmedMoveBody, `"active":false`, `"active":false,"container_resize":true`, 1)
	for _, notice := range []l10n.Message{l10n.Msg(core.MoveResizeDeferredNotice), l10n.Msg(core.MoveResizeInterruptedNotice)} {
		done := startViewerRequest(app.handler, http.MethodPost, "/api/v1/actions", headers, body)
		action := receiveAction(t, app.actions)
		action.Reply.Send(ActionOutcomeAccepted{Notices: []l10n.Message{notice}})
		response := awaitResponse(t, done)
		if response.Code != http.StatusAccepted || response.Body.Len() == 0 || jsonBody(t, response)["notice"] != notice.In(l10n.For("fr")) {
			t.Errorf("expected localized resize notice %q, got %d %s", notice, response.Code, response.Body)
		}
	}
}

func TestMoveProviderChangedRefusalReachesBrowser(t *testing.T) {
	app := newViewerApp(t, nil, func(snapshot *ViewerSnapshot) {
		snapshot.Sessions.Rows.GetMut("session-1").Capabilities.MoveSession = true
	}, nil)
	cookie := loginCookie(t, app.handler)
	done := startViewerRequest(app.handler, http.MethodPost, "/api/v1/actions",
		map[string]string{"Cookie": cookie, "Content-Type": "application/json"},
		`{"action":"move","request":{"preparation":{"selection":{"session_id":"session-1","profile_id":"codex-1","target_template_id":"podman","clear_resource_allocation":false,"additional_mounts":null,"resource_allocation":null},"source_profile_id":"codex-1","source_target_template_id":"podman","cross_harness":false,"active":false,"queued_commands":[],"fingerprint":"fingerprint","operation_id":"move-1"},"queue":null,"acknowledge_interruption":false,"expected_provider":{"Other":"proxy"}}}`)
	request := receiveAction(t, app.actions)
	move, ok := request.Action.(ControllerActionMove)
	if !ok || move.Request.ExpectedProvider != (core.QuotaProviderOther{Value: "proxy"}) {
		t.Fatalf("action = %#v", request.Action)
	}
	request.Reply.Send(ActionOutcomeRefused{Refusal: core.RefusalPreconditionf("Selected profile %s is no longer available. Choose a profile again.", "codex-1").WithCode(core.MoveProviderChangedCode)})
	response := awaitResponse(t, done)
	if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), `"code":"move_provider_changed"`) {
		t.Fatalf("response = %d %s", response.Code, response.Body.String())
	}
}

// A review reaches the phone with the single reviewer status and findings.
func TestARunningReviewProjectsToThePhone(t *testing.T) {
	const findings = "[P1] src/lib.rs:1 -- unbounded retry"
	firstChild, secondChild := "reviewer-child", "second-child"
	review := wiretypes.RuntimeReviewView{
		SessionID: "session-1",
		Phase: core.TurnReviewPhaseVerdict{Verdict: core.ReviewVerdictFindings{
			Synthesis: findings,
		}},
		Roles: []core.RoleStatus{
			{Role: "reviewer", Label: "Reviewer", State: core.RoleStateFindings, ChildSessionID: &firstChild},
			{Role: "reviewer-2", Label: "Reviewer 2", State: core.RoleStateFailed, ChildSessionID: &secondChild},
		},
		Status:  "Enter to act",
		Verdict: &wiretypes.VerdictView{Kind: wiretypes.VerdictKindFindings, Text: findings},
	}

	projected := ViewerTurnReviewFromRuntime(&review)

	type row struct{ label, state, child string }
	var got []row
	for _, role := range projected.Roles {
		got = append(got, row{role.Label, role.State, *role.ChildSessionID})
	}
	want := []row{{"Reviewer", "findings", "reviewer-child"}, {"Reviewer 2", "failed", "second-child"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("roles = %v, want %v", got, want)
	}
	if strings.Contains(marshalToString(t, projected), `"tier"`) {
		t.Fatal("a review publishes its tier")
	}
	if projected.Verdict == nil {
		t.Fatal("a findings verdict travels")
	}
	if projected.Verdict.Kind != "findings" {
		t.Fatalf("verdict kind = %q, want findings", projected.Verdict.Kind)
	}
	if !strings.Contains(projected.Verdict.Text, "unbounded retry") {
		t.Fatalf("verdict text = %q", projected.Verdict.Text)
	}
}

func TestSessionStatusAnswersSignedOutWithoutAnErrorStatus(t *testing.T) {
	app := newPlainViewerApp(t)
	status := func(cookie string) any {
		var headers map[string]string
		if cookie != "" {
			headers = cookieHeader(cookie)
		}
		response := request(app.handler, http.MethodGet, "/auth/session", headers, "")
		if response.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", response.Code)
		}
		if got := response.Header().Get("Cache-Control"); got != "no-store" {
			t.Fatalf("cache-control = %q, want no-store", got)
		}
		return jsonValue(t, response.Body.String())
	}
	if got := status(""); !reflect.DeepEqual(got, map[string]any{"signed_in": false}) {
		t.Fatalf("status without a cookie = %v", got)
	}
	if got := status("mj_viewer=forged"); !reflect.DeepEqual(got, map[string]any{"signed_in": false}) {
		t.Fatalf("status with a forged cookie = %v", got)
	}
	cookie := loginCookie(t, app.handler)
	if got := status(cookie); !reflect.DeepEqual(got, map[string]any{"signed_in": true}) {
		t.Fatalf("status with the login cookie = %v", got)
	}
}

func TestSnapshotClockAnchorIsFreshEvenWhenTheProjectionHasNotChanged(t *testing.T) {
	app := newViewerApp(t, nil, func(snapshot *ViewerSnapshot) { snapshot.ServerTimeMs = 1 }, nil)
	cookie := loginCookie(t, app.handler)
	for range 2 {
		before := core.EpochMillis()
		response := request(app.handler, http.MethodGet, "/api/v1/snapshot", cookieHeader(cookie), "")
		serverTime, ok := jsonBody(t, response)["server_time_ms"].(float64)
		if !ok {
			t.Fatalf("body %s has no server_time_ms", response.Body)
		}
		if int64(serverTime) < before {
			t.Fatalf("server_time_ms = %v, want at least %d", serverTime, before)
		}
		if int64(serverTime) > core.EpochMillis() {
			t.Fatalf("server_time_ms = %v is in the future", serverTime)
		}
	}
}

func TestSnapshotWireCursorAndDetailRouteShareRevisionAndResolveInternedFields(t *testing.T) {
	app := newViewerApp(t, nil, func(snapshot *ViewerSnapshot) {
		snapshot.Notices = append(snapshot.Notices, wiretypes.RuntimeNotice{
			ID:        1,
			SessionID: "removed-session",
			Text:      "Cleanup failed; resources may remain.",
		})
	}, nil)
	cookie := loginCookie(t, app.handler)
	response := request(app.handler, http.MethodGet, "/api/v1/snapshot", cookieHeader(cookie), "")
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", response.Code)
	}
	if got := response.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("cache-control = %q, want no-store", got)
	}
	snapshot := jsonBody(t, response)
	if snapshot["operator_away"] != false {
		t.Fatalf("operator_away = %v, want false", snapshot["operator_away"])
	}
	notice := snapshot["notices"].([]any)[0].(map[string]any)
	if notice["session_id"] != "removed-session" || notice["text"] != "Cleanup failed; resources may remain." {
		t.Fatalf("notice = %v", notice)
	}
	cursor := snapshot["cursor"].(map[string]any)
	if cursor["sequence"] != float64(1) {
		t.Fatalf("cursor sequence = %v, want 1", cursor["sequence"])
	}
	if _, ok := cursor["incarnation"].(string); !ok {
		t.Fatalf("cursor %v has no incarnation", cursor)
	}
	snapshotRow := snapshot["sessions"].([]any)[0].(map[string]any)
	capabilitiesKey := snapshotRow["capabilities_ref"].(string)
	if _, ok := snapshot["interned"].(map[string]any)[capabilitiesKey]; !ok {
		t.Fatalf("interned table has no %s", capabilitiesKey)
	}

	detailResponse := request(app.handler, http.MethodGet, "/api/v1/sessions/session-1/row", cookieHeader(cookie), "")
	if detailResponse.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", detailResponse.Code)
	}
	if got := detailResponse.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("cache-control = %q, want no-store", got)
	}
	detail := jsonBody(t, detailResponse)
	if detail["revision"] != cursor["sequence"] {
		t.Fatalf("detail revision = %v, want %v", detail["revision"], cursor["sequence"])
	}
	row := detail["row"].(map[string]any)
	if row["id"] != "session-1" {
		t.Fatalf("row id = %v", row["id"])
	}
	if _, ok := row["capabilities"].(map[string]any); !ok {
		t.Fatalf("row capabilities = %v, want an object", row["capabilities"])
	}
	if _, present := row["capabilities_ref"]; present {
		t.Fatal("the detail row keeps its capabilities reference")
	}
	if _, present := row["detail"]; present {
		t.Fatal("the detail row is marked as a summary")
	}

	missing := request(app.handler, http.MethodGet, "/api/v1/sessions/unknown-session/row", cookieHeader(cookie), "")
	if missing.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", missing.Code)
	}
	if got := missing.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("missing Cache-Control = %q, want no-store", got)
	}
}

func conversationEntry(id, updatedSeq uint64, role, label, line, glyph, tone string) *client.BrowserTranscriptEntry {
	return &client.BrowserTranscriptEntry{
		ID:         id,
		UpdatedSeq: updatedSeq,
		Role:       role,
		Label:      label,
		Lines:      []string{line},
		Glyph:      glyph,
		Tone:       tone,
	}
}

func TestConversationEndpointReturnsAuthenticatedBoundedDeltas(t *testing.T) {
	transcript := client.WebBrowserTranscript{
		LatestSeq:       8,
		PresentationKey: "key-1",
		WindowStartSeq:  3,
		Entries: []*client.BrowserTranscriptEntry{
			conversationEntry(3, 3, "user", "You", strings.Repeat("retained history ", 10_000), "❯", "user"),
			conversationEntry(7, 8, "agent", "Agent", "live", "●", "agent"),
		},
	}
	app := newViewerApp(t, map[string]client.WebBrowserTranscript{"session-1": transcript}, nil, nil)
	cookie := loginCookie(t, app.handler)
	response := request(app.handler, http.MethodGet, "/api/v1/conversations/session-1?after_seq=3", cookieHeader(cookie), "")
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", response.Code)
	}
	body := jsonBody(t, response)
	if body["latest_seq"] != float64(8) || body["reset"] != false {
		t.Fatalf("body = %v, want latest_seq 8 and no reset", body)
	}
	entries := body["entries"].([]any)
	if len(entries) != 1 || entries[0].(map[string]any)["lines"].([]any)[0] != "live" {
		t.Fatalf("entries = %v, want only the live entry", entries)
	}

	response = request(app.handler, http.MethodGet, "/api/v1/conversations/session-1?after_seq=8&presentation_key=key-1", cookieHeader(cookie), "")
	if response.Body.Len() >= 1024 {
		t.Fatalf("an unchanged large conversation returns %d bytes, want only metadata", response.Body.Len())
	}
	body = jsonBody(t, response)
	if body["reset"] != false || len(body["entries"].([]any)) != 0 {
		t.Fatalf("body = %v, want no reset and no entries", body)
	}

	response = request(app.handler, http.MethodGet, "/api/v1/conversations/session-1?after_seq=8&presentation_key=stale-key", cookieHeader(cookie), "")
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", response.Code)
	}
	body = jsonBody(t, response)
	if body["reset"] != true || body["presentation_key"] != "key-1" || len(body["entries"].([]any)) != 2 {
		t.Fatalf("body = %v, want a reset with both entries and the current key", body)
	}
}

// The conversation is projected once for every viewer, so a line the daemon
// recorded with its message is worded again for each request's language.
func TestConversationEndpointWordsRecordedLinesInTheLanguageOfTheRequest(t *testing.T) {
	recorded := conversationEntry(5, 5, "system", "Mjolnir", "Settings", "!", "notice")
	words := l10n.Msg("Settings")
	recorded.Words = &words
	terminal := client.MaterializedChatEntry(&core.TranscriptItem{Position: 8, Body: core.TranscriptBodyTerminalOutputOf(core.TerminalOutputRecord{TerminalID: "t", Signal: new("TERM")})}, 5)
	row := client.BrowserEntry(&terminal)
	answered := conversationEntry(6, 5, "user", "You", "Skipped", "❯", "user")
	reply := l10n.MsgC("question reply", "Skipped")
	answered.Words = &reply
	transcript := client.WebBrowserTranscript{
		LatestSeq:       5,
		PresentationKey: "key-1",
		WindowStartSeq:  5,
		Entries: []*client.BrowserTranscriptEntry{
			recorded,
			answered,
			conversationEntry(7, 5, "system", "Mjolnir", "Settings", "!", "notice"), &row,
		},
	}
	app := newViewerApp(t, map[string]client.WebBrowserTranscript{"session-1": transcript}, nil, nil)
	cookie := loginCookie(t, app.handler)
	lines := func(language string) []string {
		header := cookieHeader(cookie)
		if language != "" {
			header["Accept-Language"] = language
		}
		response := request(app.handler, http.MethodGet, "/api/v1/conversations/session-1", header, "")
		if response.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", response.Code)
		}
		var got []string
		for _, entry := range jsonBody(t, response)["entries"].([]any) {
			got = append(got, entry.(map[string]any)["lines"].([]any)[0].(string))
		}
		return got
	}
	if got := lines(""); !reflect.DeepEqual(got, []string{"Settings", "Skipped", "Settings", "killed by TERM"}) {
		t.Errorf("without a language the lines are %q, want English", got)
	}
	// The line recorded with its words is French; the one recorded before the
	// words were kept stays as it was written.
	if got := lines("fr"); !reflect.DeepEqual(got, []string{"Paramètres", "Ignoré", "Settings", "arrêté par TERM"}) {
		t.Errorf("for a French reader the lines are %q", got)
	}
	if recorded.Lines[0] != "Settings" {
		t.Errorf("wording a response changed the projected entry to %q: it is shared by every viewer", recorded.Lines[0])
	}
}

// A tool row's label is generated by the daemon for the terminal and the web
// viewer alike, so each request receives it in its own language while the
// shared projected entry keeps its English label.
// Hard-won: b6b4f5d764: localized web and desktop tool labels were shadowed by the daemon's English title.
func TestConversationEndpointWordsToolLabelsInTheLanguageOfTheRequest(t *testing.T) {
	done := client.ToolStatusName(core.ToolStatusCompleted)
	failed := client.ToolStatusName(core.ToolStatusFailed)
	running := client.ToolStatusName(core.ToolStatusPending)
	entries := []*client.BrowserTranscriptEntry{
		conversationEntry(5, 5, "tool", "Tool · done", "first", "✓", "tool"),
		conversationEntry(6, 5, "tool", "Tool · failed", "second", "×", "tool"),
		conversationEntry(7, 5, "tool", "Tool · running", "third", "●", "tool"),
	}
	entries[0].ToolStatus = &done
	entries[1].ToolStatus = &failed
	entries[2].ToolStatus = &running
	transcript := client.WebBrowserTranscript{
		LatestSeq:       7,
		PresentationKey: "key-1",
		WindowStartSeq:  5,
		Entries:         entries,
	}
	app := newViewerApp(t, map[string]client.WebBrowserTranscript{"session-1": transcript}, nil, nil)
	cookie := loginCookie(t, app.handler)
	labels := func(language string) []string {
		header := cookieHeader(cookie)
		if language != "" {
			header["Accept-Language"] = language
		}
		response := request(app.handler, http.MethodGet, "/api/v1/conversations/session-1", header, "")
		if response.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", response.Code)
		}
		var got []string
		for _, entry := range jsonBody(t, response)["entries"].([]any) {
			got = append(got, entry.(map[string]any)["label"].(string))
		}
		return got
	}
	for language, want := range map[string][]string{
		"":      {"Tool · done", "Tool · failed", "Tool · running"},
		"fr":    {"Outil · terminé", "Outil · échoué", "Outil · en cours"},
		"es":    {"Herramienta · listo", "Herramienta · fallido", "Herramienta · en ejecución"},
		"pt-BR": {"Ferramenta · concluído", "Ferramenta · falhou", "Ferramenta · em execução"},
	} {
		if got := labels(language); !reflect.DeepEqual(got, want) {
			t.Errorf("%q labels = %q, want %q", language, got, want)
		}
	}
	if entries[0].Label != "Tool · done" {
		t.Errorf("wording a response changed the projected entry to %q: it is shared by every viewer", entries[0].Label)
	}
}

// Every other row's label is made by the daemon too, and is worded the same way
// from the pieces the projection keeps.
func TestConversationEndpointWordsRoleLabelsInTheLanguageOfTheRequest(t *testing.T) {
	card := core.DecisionCard{DecisionID: "dec_ship", Headline: "Ship it?", Options: []core.DecisionOption{{ID: "ship", Label: "Ship now"}}}
	decision := core.DecisionResponseMailboxEvent(card, core.DecisionResponseKindOption, "ship", "note text", 900)
	peer := core.MailboxEvent{Key: "peer-1", Source: "session_message", Body: core.MailboxEventBodySessionMessage{
		From: core.Sender{Type: core.SenderSession, ID: "peer-id", Title: "Peer"}, Text: "peer text",
	}}
	transcript := client.BrowserTranscript([]core.ChatEntry{
		core.ChatEntryPlain(1, core.ChatRoleUser, "prompt"),
		core.ChatEntryDecisionResponse(2, &decision),
		core.ChatEntryReceivedMessage(3, &peer),
		core.ChatEntryPlain(4, core.ChatRoleThought, "thought"),
		core.ChatEntryPlain(5, core.ChatRolePlanProposal, "proposal"),
		core.ChatEntryPlain(6, core.ChatRoleAgent, "reply"),
		core.ChatEntryPlain(7, core.ChatRoleSystem, "notice"),
	}, 7, 0, nil)
	app := newViewerApp(t, map[string]client.WebBrowserTranscript{"session-1": transcript}, nil, nil)
	header := cookieHeader(loginCookie(t, app.handler))
	english := []string{"You", "You · Decision", "Message from Peer", "Thinking", "Proposed plan", "Agent", "Mjolnir"}
	for language, want := range map[string][]string{
		"en":    english,
		"fr":    {"Vous", "Vous · Décision", "Message de Peer", "Réflexion", "Plan proposé", "Agent", "Mjolnir"},
		"es":    {"Tú", "Tú · Decisión", "Mensaje de Peer", "Razonamiento", "Plan propuesto", "Agente", "Mjolnir"},
		"pt-BR": {"Você", "Você · Decisão", "Mensagem de Peer", "Raciocínio", "Plano proposto", "Agente", "Mjolnir"},
	} {
		// The answer to a Decision Card is worded too; what people and agents
		// wrote is not.
		answer := map[string][]any{
			"en":    {"Decision: Ship it?", "Selected: Ship now (ship)", "", "note text"},
			"fr":    {"Décision : Ship it?", "Option choisie : Ship now (ship)", "", "note text"},
			"es":    {"Decisión: Ship it?", "Opción elegida: Ship now (ship)", "", "note text"},
			"pt-BR": {"Decisão: Ship it?", "Opção escolhida: Ship now (ship)", "", "note text"},
		}[language]
		header["Accept-Language"] = language
		response := request(app.handler, http.MethodGet, "/api/v1/conversations/session-1", header, "")
		if response.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", response.Code)
		}
		var got []string
		for _, entry := range jsonBody(t, response)["entries"].([]any) {
			got = append(got, entry.(map[string]any)["label"].(string))
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s labels = %q, want %q", language, got, want)
		}
		if lines := jsonBody(t, response)["entries"].([]any)[1].(map[string]any)["lines"]; !reflect.DeepEqual(lines, answer) {
			t.Errorf("%s: the answer reads %q, want %q", language, lines, answer)
		}
	}
	for i, entry := range transcript.Entries {
		if entry.Label != english[i] {
			t.Errorf("wording a response changed the projected label to %q: it is shared by every viewer", entry.Label)
		}
	}
	if lines := transcript.Entries[1].Lines; lines[0] != "Decision: Ship it?" {
		t.Errorf("wording a response changed the projected answer to %q: it is shared by every viewer", lines)
	}
}

func TestConversationEndpointRejectsCachedTranscriptDuringTransition(t *testing.T) {
	transcript := client.WebBrowserTranscript{
		LatestSeq:       1,
		PresentationKey: "key-1",
		WindowStartSeq:  1,
		Entries:         []*client.BrowserTranscriptEntry{conversationEntry(1, 1, "agent", "Agent", "stale", "●", "agent")},
	}
	app := newViewerApp(t, map[string]client.WebBrowserTranscript{"session-1": transcript}, func(snapshot *ViewerSnapshot) {
		snapshot.Sessions.Rows.GetMut("session-1").Transitioning = true
	}, nil)
	cookie := loginCookie(t, app.handler)
	response := request(app.handler, http.MethodGet, "/api/v1/conversations/session-1", cookieHeader(cookie), "")
	if response.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409", response.Code)
	}
}

func TestViewerSuspendDispatchesInterruptAndDiscardAll(t *testing.T) {
	app := newPlainViewerApp(t)
	cookie := loginCookie(t, app.handler)
	done := startViewerRequest(app.handler, http.MethodPost, "/api/v1/actions",
		map[string]string{"Cookie": cookie, "Content-Type": "application/json"},
		`{"action":"suspend","session_id":"session-1","interrupt":true,"discard_untracked":"Any"}`)
	action := receiveAction(t, app.actions)
	suspend, ok := action.Action.(ControllerActionSuspend)
	if !ok || !suspend.Interrupt || !bool(suspend.DiscardUntracked) {
		t.Fatalf("action = %#v, want an interrupting suspend that discards everything", action.Action)
	}
	action.Reply.Send(AcceptedOutcome())
	if response := awaitResponse(t, done); response.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", response.Code)
	}
}

func TestViewerTurnControlPreservesAnExactRestartTarget(t *testing.T) {
	app := newPlainViewerApp(t)
	cookie := loginCookie(t, app.handler)
	want := ControllerActionTurnControl{
		SessionID: "session-1",
		Command: core.RelayCommandCancelTurnTarget{
			Target: core.TurnInterruptTargetQueuedRestart{CommandID: "auto-continue-restart-1-prompt-1"},
		},
	}
	done := startViewerRequest(app.handler, http.MethodPost, "/api/v1/actions",
		map[string]string{"Cookie": cookie, "Content-Type": "application/json"}, marshalToString(t, want))
	action := receiveAction(t, app.actions)
	if !reflect.DeepEqual(action.Action, want) {
		t.Fatalf("action = %#v, want %#v", action.Action, want)
	}
	action.Reply.Send(AcceptedOutcome())
	if response := awaitResponse(t, done); response.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", response.Code)
	}
}

// Hard-won: feddc733: receipt feedback loop consumed action slots and rejected real actions.
func TestConversationReadReceiptNeverContendsWithARunningAction(t *testing.T) {
	app := newPlainViewerApp(t)
	cookie := loginCookie(t, app.handler)
	// A prompt for the same session stays in flight for the whole test, so a
	// receipt that still travelled the action pipeline would either queue
	// behind it or be rejected for the occupied session slot.
	prompt := startViewerRequest(app.handler, http.MethodPost, "/api/v1/actions",
		map[string]string{"Cookie": cookie, "Content-Type": "application/json"},
		`{"action":"prompt","session_id":"session-1","text":"ship it"}`)
	action := receiveAction(t, app.actions)

	response := startViewerRequest(app.handler, http.MethodPost, "/api/v1/conversations/session-1/read",
		map[string]string{"Cookie": cookie, "Content-Type": "application/json"}, `{"through":42}`)
	receipt := receiveCall(t, app.receipts, "the read receipt")
	if receipt.sessionID != "session-1" || receipt.through != 42 {
		t.Fatalf("receipt = %+v, want session-1 through 42", receipt)
	}
	receipt.reply.Send(InnerOk[unit, string](unit{}))
	if got := awaitResponse(t, response); got.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", got.Code)
	}
	if !noAction(app.actions) {
		t.Fatal("a read receipt must not queue a controller action")
	}

	action.Reply.Send(AcceptedOutcome())
	if got := awaitResponse(t, prompt); got.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", got.Code)
	}
}

// Hard-won: bff62757: phone requests timed out during long actions and showed failure while the action kept running.
func TestEachRejectedActionKeepsItsOwnStatusAndGuidance(t *testing.T) {
	code, handoff := core.ChoiceUnavailableCode, core.HandoffRefusalCode
	for _, test := range []struct {
		name     string
		outcome  ActionOutcome
		status   int
		guidance string
		code     *string
	}{
		{"unavailable", ActionOutcomeUnavailable{Words: l10n.Msg("the daemon's quota service is not running")}, http.StatusServiceUnavailable, "the daemon's quota service is not running", nil},
		{"busy", ActionOutcomeSessionBusy{}, http.StatusConflict, "another operation is already running", nil},
		{"not cancellable", ActionOutcomeNotCancellable{}, http.StatusConflict, "no cancellable operation", nil},
		{
			"failed", ActionOutcomeFailed{Reference: "4321-9"}, http.StatusInternalServerError,
			"the controller could not start this action: The lifecycle operation could not finish. Retry the action; if the runtime is unavailable, Resume the session to repair it first. Reference 4321-9.",
			nil,
		},
		{
			"precondition",
			ActionOutcomeRefused{Refusal: core.RefusalPrecondition("this instance has no workspace yet; create one before starting a session")},
			http.StatusConflict, "no workspace yet", nil,
		},
		{
			"unusable",
			ActionOutcomeRefused{Refusal: core.RefusalUnusable("no target named laptop is configured")},
			http.StatusUnprocessableEntity, "no target named laptop", nil,
		},
		{
			"coded",
			ActionOutcomeRefused{Refusal: core.RefusalUnusable("Selected subagent model \"x\" is unavailable.").WithCode(code)},
			http.StatusUnprocessableEntity, "is unavailable", &code,
		},
		{
			// A handoff is not a conflict: the viewer asks the next daemon.
			"handoff",
			ActionOutcomeRefused{Refusal: core.RefusalPreconditionf("a daemon upgrade handoff is waiting").WithCode(core.HandoffRefusalCode)},
			http.StatusServiceUnavailable, "being replaced by an upgrade", &handoff,
		},
	} {
		app := newPlainViewerApp(t)
		cookie := loginCookie(t, app.handler)
		done := startViewerRequest(app.handler, http.MethodPost, "/api/v1/actions",
			map[string]string{"Cookie": cookie, "Content-Type": "application/json"},
			`{"action":"suspend","session_id":"session-1"}`)
		action := receiveAction(t, app.actions)
		action.Reply.Send(test.outcome)

		response := awaitResponse(t, done)
		if response.Code != test.status {
			t.Fatalf("%s: status = %d, want %d", test.name, response.Code, test.status)
		}
		body := jsonBody(t, response)
		message, _ := body["error"].(string)
		if !strings.Contains(message, test.guidance) {
			t.Fatalf("%s answered %q, want %q", test.name, message, test.guidance)
		}
		// A refusal's code reaches the viewer, so it can add its own remedy.
		var got *string
		if text, ok := body["code"].(string); ok {
			got = &text
		}
		if (got == nil) != (test.code == nil) || (got != nil && *got != *test.code) {
			t.Fatalf("%s: code = %v, want %v (%v)", test.name, got, test.code, body)
		}
		// Only a handoff carries the marks a client retries on.
		wantRetry, wantUpgrade := "", ""
		if test.code != nil && *test.code == handoff {
			wantRetry, wantUpgrade = "1", "pending"
		}
		if got := response.Header().Get("Retry-After"); got != wantRetry {
			t.Fatalf("%s: Retry-After = %q, want %q", test.name, got, wantRetry)
		}
		if got := response.Header().Get(UpgradeHeader); got != wantUpgrade {
			t.Fatalf("%s: %s = %q, want %q", test.name, UpgradeHeader, got, wantUpgrade)
		}
	}
}

// Every response, not only the page, carries the policy. A header that
// depends on which handler answered is a header somebody will forget.
func TestEveryResponseCarriesTheSecurityHeaders(t *testing.T) {
	bundle := hashedAssetPath(t, ".js")
	for _, path := range []string{"/", "/login", bundle, "/icon.svg", "/manifest.webmanifest", "/api/v1/snapshot"} {
		app := newPlainViewerApp(t)
		response := request(app.handler, http.MethodGet, path, nil, "")
		headers := response.Header()
		policy := headers.Get("Content-Security-Policy")
		if policy == "" {
			t.Fatalf("%s carries no content-security policy", path)
		}
		if !strings.HasPrefix(policy, "default-src 'none';") {
			t.Fatalf("%s does not refuse unlisted sources: %s", path, policy)
		}
		if !strings.Contains(policy, "script-src 'self'") || strings.Contains(policy, "unsafe-inline") {
			t.Fatalf("%s permits inline script: %s", path, policy)
		}
		if !strings.Contains(policy, "frame-ancestors 'none'") {
			t.Fatalf("%s can be framed: %s", path, policy)
		}
		if got := headers.Get("X-Content-Type-Options"); got != "nosniff" {
			t.Fatalf("%s permits content sniffing: %q", path, got)
		}
		if got := headers.Get("Referrer-Policy"); got != "no-referrer" {
			t.Fatalf("%s leaks a referrer: %q", path, got)
		}
	}
	for _, path := range []string{"/login-terminal", "/login-terminal.html"} {
		app := newPlainViewerApp(t)
		response := request(app.handler, http.MethodGet, path, nil, "")
		if response.Code != http.StatusOK {
			t.Fatalf("%s: status = %d", path, response.Code)
		}
		policy := response.Header().Get("Content-Security-Policy")
		if !strings.HasPrefix(policy, "default-src 'none';") ||
			!strings.Contains(policy, "script-src 'self';") ||
			!strings.Contains(policy, "style-src 'self' 'unsafe-inline'") ||
			!strings.Contains(policy, "base-uri 'none'") ||
			!strings.Contains(policy, "form-action 'none'") ||
			!strings.Contains(policy, "frame-ancestors 'self'") {
			t.Fatalf("%s has the wrong policy for its terminal frame: %s", path, policy)
		}
		if response.Header().Get("X-Content-Type-Options") != "nosniff" || response.Header().Get("Referrer-Policy") != "no-referrer" {
			t.Fatalf("%s lacks the security headers", path)
		}
	}
}

// The policy forbids inline script and style, so the page must contain
// neither. A page that did would simply fail to run in a browser, which no
// Rust test would otherwise notice. A page that declares no icon makes every
// browser request `/favicon.ico`, which this server does not have, so the page
// also has to name one.
func TestThePageCarriesNoInlineScriptOrStyle(t *testing.T) {
	app := newPlainViewerApp(t)
	for _, path := range []string{"/", "/login"} {
		page := fetchText(t, app.handler, path)
		if strings.Contains(page, "<script>") || strings.Contains(page, "<style>") {
			t.Fatalf("%s inlines script or style, which the policy blocks", path)
		}
		if !strings.Contains(page, `src="/assets/`) || !strings.Contains(page, `href="/assets/`) {
			t.Fatalf("%s does not load its script and style as hashed assets", path)
		}
		if !strings.Contains(page, `href="/icon.svg"`) {
			t.Fatalf("%s names no icon, so browsers fall back to /favicon.ico", path)
		}
	}
	for _, path := range []string{"/login-terminal", "/login-terminal.html"} {
		page := fetchText(t, app.handler, path)
		if strings.Contains(page, "<script>") || strings.Contains(page, "<style>") {
			t.Fatalf("%s inlines script or style", path)
		}
		if !strings.Contains(page, `src="/assets/`) {
			t.Fatalf("%s does not load its script as a hashed asset", path)
		}
	}
}

// A cached API answer is a lie about live session state, and a cached service
// worker is what keeps a phone on a superseded application.
func TestLiveStateAndTheServiceWorkerAreNeverStored(t *testing.T) {
	for _, path := range []string{"/service-worker.js", "/api/v1/snapshot"} {
		app := newPlainViewerApp(t)
		response := request(app.handler, http.MethodGet, path, nil, "")
		if got := response.Header().Get("Cache-Control"); got != "no-store" {
			t.Fatalf("%s may be stored: %q", path, got)
		}
	}
}

func strongContentETag(body []byte) string {
	digest := sha256.Sum256(body)
	return `"` + hex.EncodeToString(digest[:]) + `"`
}

// Every static asset carries a strong content ETag, answers a matching
// conditional request with 304, and follows the cache contract of its class:
// the HTML shell and root files revalidate, the service worker is never
// stored, and content-hashed bundles are immutable forever.
func TestShellAssetsRevalidateWithStrongContentEtags(t *testing.T) {
	app := newPlainViewerApp(t)
	page := fetchText(t, app.handler, "/")
	hashed := hashedAssetPaths(page)
	if !slices.ContainsFunc(hashed, func(path string) bool { return strings.HasSuffix(path, ".js") }) {
		t.Fatal("the page names no hashed script")
	}
	if !slices.ContainsFunc(hashed, func(path string) bool { return strings.HasSuffix(path, ".css") }) {
		t.Fatal("the page names no hashed stylesheet")
	}

	type expectation struct{ path, cacheControl string }
	var expectations []expectation
	for _, path := range []string{
		"/", "/login", "/login-terminal", "/login-terminal.html", "/push-sync.js", "/manifest.webmanifest", "/icon.svg",
		"/icon-192.png", "/icon-512.png", "/maskable-512.png", "/apple-touch-icon.png",
	} {
		expectations = append(expectations, expectation{path, "no-cache"})
	}
	expectations = append(expectations, expectation{"/service-worker.js", "no-store"})
	for _, path := range hashed {
		expectations = append(expectations, expectation{path, "public, max-age=31536000, immutable"})
	}

	for _, expected := range expectations {
		path := expected.path
		response := request(app.handler, http.MethodGet, path, nil, "")
		if response.Code != http.StatusOK {
			t.Fatalf("%s: status = %d", path, response.Code)
		}
		if got := response.Header().Get("Cache-Control"); got != expected.cacheControl {
			t.Fatalf("%s has the wrong cache contract: %q, want %q", path, got, expected.cacheControl)
		}
		if (path == "/" || path == "/login" || path == "/login-terminal" || path == "/login-terminal.html") && response.Header().Get("Content-Type") != "text/html; charset=utf-8" {
			t.Fatalf("%s: content type = %q", path, response.Header().Get("Content-Type"))
		}
		if strings.HasSuffix(path, ".js") && response.Header().Get("Content-Type") != "text/javascript; charset=utf-8" {
			t.Fatalf("%s: content type = %q", path, response.Header().Get("Content-Type"))
		}
		if strings.HasSuffix(path, ".css") && response.Header().Get("Content-Type") != "text/css; charset=utf-8" {
			t.Fatalf("%s: content type = %q", path, response.Header().Get("Content-Type"))
		}
		etag := response.Header().Get("Etag")
		if want := strongContentETag(response.Body.Bytes()); etag != want {
			t.Fatalf("%s has a non-content ETag: %q, want %q", path, etag, want)
		}

		response = request(app.handler, http.MethodGet, path, map[string]string{"If-None-Match": etag}, "")
		if response.Code != http.StatusNotModified {
			t.Fatalf("%s: status = %d, want 304", path, response.Code)
		}
		if response.Body.Len() != 0 {
			t.Fatalf("%s: a 304 carries %d body bytes", path, response.Body.Len())
		}
	}
}

// A bundle this binary did not ship is a miss, not a fallback: serving a
// stale or wrong file under a content-hashed name would corrupt the cache.
func TestAnUnknownHashedAssetIsNotFound(t *testing.T) {
	app := newPlainViewerApp(t)
	response := request(app.handler, http.MethodGet, "/assets/does-not-exist.js", nil, "")
	if response.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", response.Code)
	}
}

func TestViewerResponsesNegotiateFastCompression(t *testing.T) {
	app := newPlainViewerApp(t)
	bundle := hashedAssetPath(t, ".js")
	raw := request(app.handler, http.MethodGet, bundle, nil, "").Body.Bytes()
	for _, encoding := range []string{"gzip", "br"} {
		response := request(app.handler, http.MethodGet, bundle, map[string]string{"Accept-Encoding": encoding}, "")
		if response.Code != http.StatusOK {
			t.Fatalf("%s: status = %d, want 200", encoding, response.Code)
		}
		if got := response.Header().Get("Content-Encoding"); got != encoding {
			t.Fatalf("content-encoding = %q, want %q", got, encoding)
		}
		if got := response.Header().Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
			t.Fatalf("cache-control = %q", got)
		}
		if !strings.Contains(strings.ToLower(response.Header().Get("Vary")), "accept-encoding") {
			t.Fatalf("vary = %q, want accept-encoding", response.Header().Get("Vary"))
		}
		body := response.Body.Bytes()
		if len(body) >= len(raw) {
			t.Fatalf("%s did not reduce the asset", encoding)
		}
		etag := strongContentETag(body)
		response = request(app.handler, http.MethodGet, bundle, map[string]string{"Accept-Encoding": encoding, "If-None-Match": etag}, "")
		if response.Code != http.StatusNotModified {
			t.Fatalf("%s: status = %d, want 304", encoding, response.Code)
		}
		if got := response.Header().Get("Etag"); got != etag {
			t.Fatalf("etag = %q, want %q", got, etag)
		}
		if _, present := response.Header()["Content-Encoding"]; present {
			t.Fatal("a 304 keeps its content encoding")
		}
		if response.Body.Len() != 0 {
			t.Fatalf("a 304 carries %d body bytes", response.Body.Len())
		}
	}

	cookie := loginCookie(t, app.handler)
	rawSnapshot := request(app.handler, http.MethodGet, "/api/v1/snapshot", cookieHeader(cookie), "").Body.Bytes()
	compressed := request(app.handler, http.MethodGet, "/api/v1/snapshot", map[string]string{"Cookie": cookie, "Accept-Encoding": "br"}, "")
	if got := compressed.Header().Get("Content-Encoding"); got != "br" {
		t.Fatalf("content-encoding = %q, want br", got)
	}
	if compressed.Body.Len() >= len(rawSnapshot) {
		t.Fatal("the compressed snapshot is not smaller")
	}
}

func TestServerSentEventsStayUncompressedAndYieldTheFirstEvent(t *testing.T) {
	app := newPlainViewerApp(t)
	cookie := loginCookie(t, app.handler)
	server := httptest.NewServer(app.handler)
	defer server.Close()
	httpRequest, err := http.NewRequest(http.MethodGet, server.URL+"/api/v1/viewer/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	httpRequest.Header.Set("Cookie", cookie)
	httpRequest.Header.Set("Accept-Encoding", "gzip, br")
	response, err := server.Client().Do(httpRequest)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if got := response.Header.Get("Content-Type"); got != "text/event-stream" {
		t.Fatalf("content-type = %q, want text/event-stream", got)
	}
	if got := response.Header.Get("Content-Encoding"); got != "" {
		t.Fatalf("content-encoding = %q, want none", got)
	}
	first := make(chan string, 1)
	go func() {
		reader := bufio.NewReader(response.Body)
		var text strings.Builder
		for {
			line, err := reader.ReadString('\n')
			text.WriteString(line)
			if err != nil || strings.HasSuffix(text.String(), "\n\n") {
				break
			}
		}
		first <- text.String()
	}()
	select {
	case data := <-first:
		if !strings.HasPrefix(data, "event: revision\ndata: ") {
			t.Fatalf("the first SSE frame is %q", data)
		}
	case <-time.After(time.Second):
		t.Fatal("the first SSE event was buffered")
	}
}

// The worker must leave live state alone entirely rather than caching it and
// hoping the cache is fresh.
func TestTheServiceWorkerDeclinesToHandleLiveState(t *testing.T) {
	app := newPlainViewerApp(t)
	worker := fetchText(t, app.handler, "/service-worker.js")
	if !strings.Contains(worker, "url.pathname.startsWith('/api/')") {
		t.Fatal("the service worker does not exclude the API")
	}
	if !strings.Contains(worker, "url.pathname.startsWith('/auth/')") {
		t.Fatal("the service worker does not exclude authentication")
	}
	if !strings.Contains(worker, "caches.delete") {
		t.Fatal("the service worker never deletes a superseded cache")
	}
}

// fetchText fetches one unauthenticated asset and returns it as text. Serving
// the application from several files means a check about the application has
// to name the file it is about.
func fetchText(t *testing.T, handler http.Handler, path string) string {
	t.Helper()
	response := request(handler, http.MethodGet, path, nil, "")
	if response.Code != http.StatusOK {
		t.Fatalf("%s is not served: %d", path, response.Code)
	}
	return response.Body.String()
}

// hashedAssetPaths is every `/assets/…` reference the shell page makes. The
// hashed names are the only way to address the compiled bundles, so a test has
// to read them out of the page rather than guess them.
func hashedAssetPaths(page string) []string {
	var paths []string
	rest := page
	for {
		at := strings.Index(rest, "/assets/")
		if at < 0 {
			return paths
		}
		after := rest[at:]
		end := strings.IndexAny(after, "\"') ")
		if end < 0 {
			end = len(after)
		}
		paths = append(paths, after[:end])
		rest = after[end:]
	}
}

// hashedAssetPath is one embedded content-hashed bundle with the given
// extension.
func hashedAssetPath(t *testing.T, extension string) string {
	t.Helper()
	for _, asset := range embeddedAssets() {
		if strings.HasPrefix(asset.path, "/assets/") && strings.HasSuffix(asset.path, extension) {
			return asset.path
		}
	}
	t.Fatalf("the build ships no hashed %s bundle", extension)
	return ""
}

func TestOnDemandBrowserReads(t *testing.T) {
	app := newPlainViewerApp(t)
	var conversationCalled bool
	app.server.options.browser.ProjectConversation = func(ctx context.Context, id string) (*client.WebBrowserTranscript, error) {
		conversationCalled = id == "session-1"
		return &client.WebBrowserTranscript{
			LatestSeq:       42,
			PresentationKey: "k",
			WindowStartSeq:  1,
			Entries:         []*client.BrowserTranscriptEntry{{UpdatedSeq: 10}},
		}, nil
	}
	app.handler = serve(app.server.options)
	cookie := loginCookie(t, app.handler)
	response := request(app.handler, http.MethodGet, "/api/v1/conversations/session-1?after_seq=42&presentation_key=k", cookieHeader(cookie), "")
	body := jsonBody(t, response)
	entries, _ := body["entries"].([]any)
	if response.Code != http.StatusOK || !conversationCalled || body["latest_seq"] != float64(42) || body["reset"] != true || len(entries) != 1 {
		t.Fatalf("conversation fallback: status %d called %v body %v", response.Code, conversationCalled, body)
	}
	cached := client.WebBrowserTranscript{
		LatestSeq:       3,
		PresentationKey: "g2:k",
		WindowStartSeq:  1,
		ResetThroughSeq: 3,
		Entries:         []*client.BrowserTranscriptEntry{{UpdatedSeq: 3, Lines: []string{"mj_send_message Fix CI"}}},
	}
	read := func(query string) client.WebBrowserTranscript {
		t.Helper()
		app := newViewerApp(t, map[string]client.WebBrowserTranscript{"session-1": cached}, nil, nil)
		cookie := loginCookie(t, app.handler)
		response := request(app.handler, http.MethodGet, "/api/v1/conversations/session-1?"+query, cookieHeader(cookie), "")
		var got client.WebBrowserTranscript
		if err := json.Unmarshal(response.Body.Bytes(), &got); err != nil || response.Code != http.StatusOK {
			t.Fatalf("conversation %s: status %d, error %v", query, response.Code, err)
		}
		return got
	}
	if got := read("after_seq=3"); !got.Reset || len(got.Entries) != 1 || !slices.Equal(got.Entries[0].Lines, cached.Entries[0].Lines) {
		t.Fatalf("omitted key at rename: %+v", got)
	}
	if got := read("after_seq=3&presentation_key=g2:k"); got.Reset || len(got.Entries) != 0 {
		t.Fatalf("matching key at rename: %+v", got)
	}
	cached.LatestSeq = 5
	cached.Entries = append(cached.Entries, &client.BrowserTranscriptEntry{UpdatedSeq: 5})
	if got := read("after_seq=3&presentation_key=g2:k"); got.Reset || len(got.Entries) != 1 || got.Entries[0].UpdatedSeq != 5 {
		t.Fatalf("matching key after advance: %+v", got)
	}
	if got := read("after_seq=4"); got.Reset || len(got.Entries) != 1 || got.Entries[0].UpdatedSeq != 5 {
		t.Fatalf("omitted key past rename: %+v", got)
	}
}

func TestConversationCancellationLogging(t *testing.T) {
	log := &lockedLog{}
	if !globalLogInIsolatedChild(t, "server::tests", "TestConversationCancellationLogging", slog.NewTextHandler(log, &slog.HandlerOptions{Level: slog.LevelDebug})) {
		return
	}
	app := newPlainViewerApp(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	app.server.options.browser.ProjectConversation = func(ctx context.Context, id string) (*client.WebBrowserTranscript, error) {
		cancel()
		return nil, fmt.Errorf("projection stopped: %w", ctx.Err())
	}
	app.handler = serve(app.server.options)
	cookie := loginCookie(t, app.handler)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/conversations/session-1", nil).WithContext(ctx)
	req.Header.Set("Cookie", cookie)
	response := httptest.NewRecorder()
	app.handler.ServeHTTP(response, req)
	if got := log.String(); !strings.Contains(got, "level=DEBUG msg=\"could not project conversation\"") {
		t.Fatalf("unexpected log: %s", got)
	}
}

func TestViewerSessionRowWordsReviewUnavailablePerReader(t *testing.T) {
	app := newViewerApp(t, nil, func(snapshot *ViewerSnapshot) {
		config, state := sampleConfigState()
		state.Sessions.GetMut("session-1").Project = &core.ProjectBundleSnapshot{
			Bundle:                core.ProjectBundle{PrimaryRepo: "repo", Repositories: []core.ProjectRepository{{ID: "repo"}}},
			Identities:            map[string]core.RepositoryIdentity{"repo": core.RepositoryIdentityLocal{Root: t.TempDir()}},
			PlainDirectories:      []string{"repo"},
			PlainDirectoryReasons: map[string]core.PlainDirectoryReason{"repo": core.PlainDirectoryNoRepository},
		}
		*snapshot = ViewerSnapshotFromConfigState(&config, &state, 1)
	}, nil)
	headers := cookieHeader(loginCookie(t, app.handler))
	notice := core.PlainDirectoryReviewOff(core.PlainDirectoryNoRepository)
	for _, lang := range []l10n.Language{"en", "fr", "es", "pt-BR"} {
		want := notice.In(l10n.For(lang))
		if (want == notice.English()) != (lang == "en") {
			t.Fatalf("unexpected %s translation %q", lang, want)
		}
		headers["Accept-Language"] = string(lang)
		response := request(app.handler, http.MethodGet, "/api/v1/sessions/session-1/row", headers, "")
		if response.Code != http.StatusOK {
			t.Fatal(response.Body.String())
		}
		if got := jsonBody(t, response)["row"].(map[string]any)["review_unavailable"]; got != want {
			t.Errorf("%s review_unavailable = %q, want %q", lang, got, want)
		}
	}
}
