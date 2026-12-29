// Tests of the terminal operation routes that Go adds to the ported ones: each
// route's path arguments reach the operation it names, a body larger than a
// pipe buffer is read whole, and a startup prompt whose identity conflicts is
// the 409 with its code.

package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// terminalRecorder records the session-scoped terminal operations it is asked.
type terminalRecorder struct {
	*profileBackend
	calls recorder[string]
	// queueFailure is what TerminalQueueStartupPrompt answers.
	queueFailure error
}

func (b *terminalRecorder) note(format string, args ...any) {
	b.calls.Add(fmt.Sprintf(format, args...))
}

func (b *terminalRecorder) MachineTestTarget(ctx context.Context, request client.TestTargetRequest) ([]l10n.Message, error) {
	b.note("test_target(%s)", request.TargetID)
	return []l10n.Message{l10n.Msg("Settings")}, nil
}

func (b *terminalRecorder) TerminalRefreshImportedSession(ctx context.Context) {
	b.note("refresh_imported_session")
}

func (b *terminalRecorder) TerminalInterruptAll(ctx context.Context, sessionID string) (client.InterruptAllResult, error) {
	b.note("interrupt_all(%s)", sessionID)
	return client.InterruptAllResult{Requested: 2}, nil
}

func (b *terminalRecorder) TerminalSubmitSessionCommand(ctx context.Context, sessionID string, request client.SessionCommandRequest) (uint64, error) {
	b.note("submit_session_command(%s,%s)", sessionID, request.CommandID)
	return 41, nil
}

func (b *terminalRecorder) TerminalQueueStartupPrompt(ctx context.Context, sessionID string, request client.StartupPromptRequest) error {
	b.note("queue_startup_prompt(%s,%s,%s)", sessionID, request.CommandID, request.Text)
	return b.queueFailure
}

func (b *terminalRecorder) TerminalWithdrawStartupPrompt(ctx context.Context, sessionID, commandID string) (bool, error) {
	b.note("withdraw_startup_prompt(%s,%s)", sessionID, commandID)
	return true, nil
}

func (b *terminalRecorder) TerminalSyncSession(ctx context.Context, sessionID string) error {
	b.note("sync_session(%s)", sessionID)
	return nil
}

func (b *terminalRecorder) TerminalRespondElicitation(ctx context.Context, sessionID, elicitationID string, request core.ElicitationResponse) error {
	b.note("respond_elicitation(%s,%s)", sessionID, elicitationID)
	return nil
}

func (b *terminalRecorder) TerminalRecordAbandonedPrompt(ctx context.Context, sessionID string, request client.AbandonedPromptRequest) error {
	b.note("record_abandoned_prompt(%s,%s,%s)", sessionID, request.BundleID, request.Text)
	return nil
}

func (b *terminalRecorder) TerminalCancelLifecycle(ctx context.Context, sessionID string) error {
	b.note("cancel_lifecycle(%s)", sessionID)
	return nil
}

func (b *terminalRecorder) TerminalDestroyStoppedSession(ctx context.Context, sessionID string) error {
	b.note("destroy_stopped_session(%s)", sessionID)
	return nil
}

func (b *terminalRecorder) TerminalForceDestroySession(ctx context.Context, sessionID string) error {
	b.note("force_destroy_session(%s)", sessionID)
	return nil
}

func (b *terminalRecorder) TerminalWaitCreateSession(ctx context.Context, sessionID string) error {
	b.note("wait_create_session(%s)", sessionID)
	return nil
}

func (b *terminalRecorder) TerminalTranscriptionStatus(ctx context.Context, preferredProfile string) (client.TranscriptionStatus, error) {
	b.note("transcription_status(%s)", preferredProfile)
	return client.TranscriptionStatus{Backend: client.TranscriptionBackendLocal, LocalEngine: client.LocalSpeechEngineMissing, DownloadBytes: 250079187}, nil
}

func (b *terminalRecorder) TerminalTranscribeAudio(ctx context.Context, preferredProfile string, audio []byte) (string, error) {
	b.note("transcribe_audio(%s,%d)", preferredProfile, len(audio))
	return "heard", nil
}

func (b *terminalRecorder) ScanRecovery(ctx context.Context, request client.ScanRecoveryRequest) (controller.OrphanScan, error) {
	b.note("scan_recovery(%t)", request.AllInstances)
	return controller.OrphanScan{Candidates: []core.RecoveryCandidate{}, Warnings: []l10n.Message{l10n.Msg("Settings")}, InstanceID: "qa", HiddenOtherInstances: 2}, nil
}

func TestTerminalRoutesPassTheirPathArgumentsToTheOperationTheyNameAndMapAnIdentityConflict(t *testing.T) {
	recorded := &terminalRecorder{profileBackend: &profileBackend{}}
	backend := &FakeBackend{dashboardBackend: recorded}
	server := apiOptionsWithClientState(t, backend, nil, absentPreferencesPath(t), nil)
	server.options.SetLoopbackToken("terminal-token")
	app := serve(server.options)
	terminal := map[string]string{"Authorization": "Bearer terminal-token", "Content-Type": "application/json"}
	// Audio larger than a pipe buffer: the body is read whole.
	audio := strings.Repeat("a", 3*64*1024+1)
	for _, route := range []struct {
		method, path, body string
		status             int
		answer             string
		call               string
	}{
		{"POST", "/recovery/scan", `{"all_instances":false}`, 200, `{"candidates":[],"warnings":["Settings"],"instance_id":"qa","hidden_other_instances":2}`, "scan_recovery(false)"},
		{"POST", "/machines/targets/test", `{"target_id":"host"}`, 200, `{"warnings":["Settings"]}`, "test_target(host)"},
		{"POST", "/sessions/session-1/interrupt-all", "", 200, `{"requested":2,"failures":[]}`, "interrupt_all(session-1)"},
		{"POST", "/sessions/session-1/commands", `{"command_id":"id","command":{"type":"clear_queued_prompts"}}`, 200, "41", "submit_session_command(session-1,id)"},
		{"POST", "/sessions/session-1/startup-prompts", `{"command_id":"id","text":"text","prompt":[],"encoded_draft":"text"}`, 204, "", "queue_startup_prompt(session-1,id,text)"},
		{"DELETE", "/sessions/session-1/startup-prompts/id-2", "", 200, "true", "withdraw_startup_prompt(session-1,id-2)"},
		{"POST", "/sessions/session-1/sync", "", 204, "", "sync_session(session-1)"},
		{"POST", "/sessions/session-1/elicitations/elicitation-1/respond", `{"action":"cancel"}`, 204, "", "respond_elicitation(session-1,elicitation-1)"},
		{"POST", "/sessions/session-1/abandoned-prompts", `{"bundle_id":"id","text":"draft"}`, 204, "", "record_abandoned_prompt(session-1,id,draft)"},
		{"POST", "/sessions/session-1/lifecycle/cancel", "", 204, "", "cancel_lifecycle(session-1)"},
		{"POST", "/sessions/session-1/lifecycle/destroy-stopped", "", 204, "", "destroy_stopped_session(session-1)"},
		{"POST", "/sessions/session-1/lifecycle/force-destroy", "", 204, "", "force_destroy_session(session-1)"},
		{"POST", "/sessions/session-1/create/wait", "", 204, "", "wait_create_session(session-1)"},
		{"GET", "/audio/transcription-available?preferred_profile=codex", "", 200, "true", "transcription_status(codex)"},
		{"POST", "/audio/transcribe?preferred_profile=codex", audio, 200, `{"text":"heard"}`, fmt.Sprintf("transcribe_audio(codex,%d)", len(audio))},
	} {
		before := recorded.calls.Len()
		response := request(app, route.method, "/api/v1"+route.path, terminal, route.body)
		if response.Code != route.status {
			t.Fatalf("%s %s: status = %d, want %d: %s", route.method, route.path, response.Code, route.status, response.Body.String())
		}
		if route.answer != "" && strings.TrimSpace(response.Body.String()) != route.answer {
			t.Fatalf("%s %s: body = %s, want %s", route.method, route.path, response.Body.String(), route.answer)
		}
		if calls := recorded.calls.All()[before:]; !reflect.DeepEqual(calls, []string{route.call}) {
			t.Fatalf("%s %s: backend calls = %v, want %q", route.method, route.path, calls, route.call)
		}
	}

	// The daemon serves clients of several languages at once, so the
	// target's warnings are worded in the language of the request.
	french := map[string]string{"Authorization": "Bearer terminal-token", "Content-Type": "application/json", "Accept-Language": "fr"}
	worded := request(app, http.MethodPost, "/api/v1/machines/targets/test", french, `{"target_id":"host"}`)
	if got := strings.TrimSpace(worded.Body.String()); got != `{"warnings":["Paramètres"]}` {
		t.Fatalf("French test_target body = %s", got)
	}

	scan := request(app, http.MethodPost, "/api/v1/recovery/scan", french, `{"all_instances":false}`)
	var result core.RecoveryScan
	if err := json.Unmarshal(scan.Body.Bytes(), &result); err != nil || !reflect.DeepEqual(result, core.RecoveryScan{Candidates: []core.RecoveryCandidate{}, Warnings: []string{"Paramètres"}, InstanceID: "qa", HiddenOtherInstances: 2}) {
		t.Fatalf("French recovery scan = %s (%v)", scan.Body, err)
	}

	// An id the startup prompt was already queued under with a different
	// payload is a conflict the client tells apart by its code.
	recorded.queueFailure = fmt.Errorf("queue: %w", wiretypes.StartupPromptIdentityConflict{})
	response := request(app, http.MethodPost, "/api/v1/sessions/session-1/startup-prompts", terminal,
		`{"command_id":"id","text":"other","prompt":[],"encoded_draft":"other"}`)
	if response.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409: %s", response.Code, response.Body.String())
	}
	if got := jsonBody(t, response)["code"]; got != client.StartupPromptIdentityConflictCode {
		t.Fatalf("code = %v", got)
	}
	recorded.queueFailure = nil

	// Audio over the transcription limit is refused whole.
	tooLarge := bytes.Repeat([]byte{0}, 25*1024*1024+1)
	response = request(app, http.MethodPost, "/api/v1/audio/transcribe?preferred_profile=codex", terminal, string(tooLarge))
	if response.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", response.Code)
	}
}

func (b *terminalRecorder) WebAccess(ctx context.Context) (client.WebViewerAccess, error) {
	b.note("web_access")
	login := "https://forge.example.ts.net:3765/auth/login?token=secret"
	return client.WebViewerAccessReady{ViewerURL: "https://forge.example.ts.net:3765", ViewerCode: "123456", QrLoginURL: &login}, nil
}

func (b *terminalRecorder) ViewerAttachSessionTerminal(ctx context.Context, sessionID string, attach SessionTerminalAttach, shutdown context.Context) (string, TerminalStream, error) {
	resumed := "new"
	if attach.TerminalID != nil && attach.After != nil {
		resumed = fmt.Sprintf("%s@%d", *attach.TerminalID, *attach.After)
	}
	b.note("attach_session_terminal(%s,%dx%d,%s)", sessionID, attach.Cols, attach.Rows, resumed)
	stream := newScriptedStream()
	close(stream.chunks)
	return "abc123", stream, nil
}

func (b *terminalRecorder) ViewerSessionTerminalInput(ctx context.Context, sessionID, terminalID string, input client.TerminalInput, identity SessionTerminalInputIdentity) error {
	b.note("session_terminal_input(%s,%s,%#v)", sessionID, terminalID, input)
	return nil
}

func (b *terminalRecorder) ViewerEndSessionTerminal(ctx context.Context, sessionID, terminalID string) error {
	b.note("end_session_terminal(%s,%s)", sessionID, terminalID)
	return nil
}

// The phone sign-in details are credentials, dictation spends the person's
// ChatGPT login and a session terminal is a shell on the session's target, so
// only a signed-in viewer reaches them: an agent's API token and the
// terminal's loopback credential (which has its own routes) do not.
func TestViewerOnlyRoutesAnswerACookieAndRefuseTheAPITokenAndTheLoopbackCredential(t *testing.T) {
	recorded := &terminalRecorder{profileBackend: &profileBackend{}}
	server := apiOptionsWithClientState(t, &FakeBackend{dashboardBackend: recorded}, nil, absentPreferencesPath(t), nil)
	server.options.SetLoopbackToken("terminal-token")
	app := serve(server.options)
	cookie := loginCookie(t, app)
	audio := strings.Repeat("a", 3*64*1024+1)
	for _, route := range []struct {
		method, path, body string
		answer             string
		call               string
	}{
		{"GET", "/viewer/web-access", "", `{"Ready":{"viewer_url":"https://forge.example.ts.net:3765","viewer_code":"123456","qr_login_url":"https://forge.example.ts.net:3765/auth/login?token=secret","fallback_reason":null,"certificate_sha256":null}}`, "web_access"},
		{"GET", "/viewer/audio/transcription-status?preferred_profile=codex", "", `{"backend":"local","local_engine":"missing","download_bytes":250079187,"reason":""}`, "transcription_status(codex)"},
		{"POST", "/viewer/audio/transcribe?preferred_profile=codex", audio, `{"text":"heard"}`, fmt.Sprintf("transcribe_audio(codex,%d)", len(audio))},
		{"POST", "/viewer/sessions/session-1/terminal", `{"cols":120,"rows":40}`, "", "attach_session_terminal(session-1,120x40,new)"},
		{"POST", "/viewer/sessions/session-1/terminal", `{"cols":120,"rows":40,"terminal_id":"abc123","after":4096}`, "", "attach_session_terminal(session-1,120x40,abc123@4096)"},
		{"POST", "/viewer/sessions/session-1/terminal/abc123/input", `{"Resize":{"cols":100,"rows":30}}`, "", "session_terminal_input(session-1,abc123,client.TerminalInputResize{Cols:0x64, Rows:0x1e})"},
		{"DELETE", "/viewer/sessions/session-1/terminal/abc123", "", "", "end_session_terminal(session-1,abc123)"},
	} {
		for _, refused := range []string{"Bearer test-api-token", "Bearer terminal-token"} {
			before := recorded.calls.Len()
			response := request(app, route.method, "/api/v1"+route.path, map[string]string{"Authorization": refused, "Content-Type": "application/json"}, route.body)
			if response.Code != http.StatusUnauthorized {
				t.Fatalf("%s %s with %q: status = %d, want 401: %s", route.method, route.path, refused, response.Code, response.Body.String())
			}
			if recorded.calls.Len() != before {
				t.Fatalf("%s %s with %q reached the backend: %v", route.method, route.path, refused, recorded.calls.All()[before:])
			}
		}
		before := recorded.calls.Len()
		response := request(app, route.method, "/api/v1"+route.path, map[string]string{"Cookie": cookie, "Content-Type": "application/json"}, route.body)
		if response.Code != http.StatusOK && response.Code != http.StatusNoContent {
			t.Fatalf("%s %s: status = %d: %s", route.method, route.path, response.Code, response.Body.String())
		}
		if route.answer != "" {
			requireJSONEqual(t, response.Body.String(), route.answer)
		}
		if calls := recorded.calls.All()[before:]; !reflect.DeepEqual(calls, []string{route.call}) {
			t.Fatalf("%s %s: backend calls = %v, want %q", route.method, route.path, calls, route.call)
		}
	}
}

type disconnectCreateBackend struct {
	*profileBackend
	disconnect context.CancelFunc
	observed   chan error
}

func (b *disconnectCreateBackend) TerminalStartCreateSession(ctx context.Context, _ client.CreateSessionRequest) (client.RegisteredSession, error) {
	b.disconnect()
	b.observed <- ctx.Err()
	return client.RegisteredSession{}, ctx.Err()
}

func TestDisconnectCancelsCreatePreparation(t *testing.T) {
	ctx, disconnect := context.WithCancel(t.Context())
	defer disconnect()
	backend := &disconnectCreateBackend{profileBackend: &profileBackend{}, disconnect: disconnect, observed: make(chan error, 1)}
	fixture := apiOptionsWithClientState(t, &FakeBackend{dashboardBackend: backend}, nil, absentPreferencesPath(t), nil)
	fixture.options.SetLoopbackToken("terminal-token")
	body := mustMarshal(t, client.CreateSessionRequest{AdditionalMounts: []core.AdditionalMount{}})
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/v1/sessions/create", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer terminal-token")
	req.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	serve(fixture.options).ServeHTTP(response, req)
	if ctx.Err() == nil || <-backend.observed != context.Canceled {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
}

type unavailableCopyBackend struct{ *profileBackend }

func (b *unavailableCopyBackend) TerminalStartCreateSession(ctx context.Context, req client.CreateSessionRequest) (client.RegisteredSession, error) {
	config := core.DefaultConfig()
	_, _, err := ResolveCopiedSessionPlacement(ctx, &fakeSelectionBackend{}, &config, *req.ProviderOfProfile, req.Subagents, NewSessionHost(req.TargetTemplateID, req.BundleID, req.ProjectDirectory, req.AdditionalMounts, req.NoGithubCredentials))
	return client.RegisteredSession{}, err
}

func TestCopiedCreateHandlerReportsUnavailableProfilesAsConflict(t *testing.T) {
	backend := &unavailableCopyBackend{profileBackend: &profileBackend{}}
	fixture := apiOptionsWithClientState(t, &FakeBackend{dashboardBackend: backend}, nil, absentPreferencesPath(t), nil)
	fixture.options.SetLoopbackToken("terminal-token")
	source := "missing"
	body := string(mustMarshal(t, client.CreateSessionRequest{ProviderOfProfile: &source, AdditionalMounts: []core.AdditionalMount{}}))
	response := request(serve(fixture.options), http.MethodPost, "/api/v1/sessions/create", map[string]string{"Authorization": "Bearer terminal-token", "Content-Type": "application/json"}, body)
	if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), "No profile can start") {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
}

// placementStatusBackend exercises the same selection errors through the create route.
type placementStatusBackend struct{ *profileBackend }

func (b *placementStatusBackend) TerminalStartCreateSession(ctx context.Context, req client.CreateSessionRequest) (client.RegisteredSession, error) {
	if req.ProviderOfProfile != nil && (req.ProfileID != "" || req.Provider != nil) {
		return client.RegisteredSession{}, core.RefusalUnusable("provider_of_profile cannot be combined with profile_id or provider")
	}
	config := core.DefaultConfig()
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, "")
	if req.Provider != nil {
		_, err := ResolveProviderSessionSelection(ctx, &fakeSelectionBackend{}, &config, req.Provider, req.Subagents, NewSessionHost(req.TargetTemplateID, req.BundleID, req.ProjectDirectory, req.AdditionalMounts, req.NoGithubCredentials))
		return client.RegisteredSession{}, err
	}
	_, _, err := ResolveCopiedSessionPlacement(ctx, &fakeSelectionBackend{}, &config, *req.ProviderOfProfile, req.Subagents, NewSessionHost(req.TargetTemplateID, req.BundleID, req.ProjectDirectory, req.AdditionalMounts, req.NoGithubCredentials))
	return client.RegisteredSession{}, err
}

func TestCreatePlacementRefusalHTTPStatus(t *testing.T) {
	source := "missing"
	for _, tc := range []struct {
		name   string
		req    client.CreateSessionRequest
		status int
	}{
		{"conflicting profile", client.CreateSessionRequest{ProviderOfProfile: &source, ProfileID: "other"}, http.StatusBadRequest},
		{"conflicting provider", client.CreateSessionRequest{ProviderOfProfile: &source, Provider: core.QuotaProviderOpenAI{}}, http.StatusBadRequest},
		{"provider absent", client.CreateSessionRequest{Provider: core.QuotaProviderOther{Value: "missing"}}, http.StatusBadRequest},
		{"provider unavailable", client.CreateSessionRequest{Provider: core.QuotaProviderOpenAI{}}, http.StatusConflict},
		{"copy unavailable", client.CreateSessionRequest{ProviderOfProfile: &source}, http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := &placementStatusBackend{profileBackend: &profileBackend{}}
			fixture := apiOptionsWithClientState(t, &FakeBackend{dashboardBackend: backend}, nil, absentPreferencesPath(t), nil)
			fixture.options.SetLoopbackToken("terminal-token")
			body := string(mustMarshal(t, tc.req))
			response := request(serve(fixture.options), http.MethodPost, "/api/v1/sessions/create", map[string]string{"Authorization": "Bearer terminal-token", "Content-Type": "application/json"}, body)
			if response.Code != tc.status {
				t.Fatalf("status=%d, want %d: %s", response.Code, tc.status, response.Body.String())
			}
		})
	}
}
