// Tests of the dashboard and terminal operation routes that Go adds to the
// ported ones of server_api_dashboard_test.go: that each route decodes its
// path, query and body as its Rust extractors do and answers what the backend
// answered, and that an empty collection answers `[]` or `{}`, never `null`.
// The recording backends are Go-only fakes over the profile backend fake.

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// dashboardRecorder answers the dashboard operations with empty answers and
// records what each was asked, so a test sees what the routes decoded. Every
// operation it does not name is the profile backend fake's.
type dashboardRecorder struct {
	*profileBackend
	calls   recorder[string]
	startup client.DashboardStartup
}

func (b *dashboardRecorder) note(format string, args ...any) {
	b.calls.Add(fmt.Sprintf(format, args...))
}

func (b *dashboardRecorder) DashboardStartup(ctx context.Context, clientID, workspaceID string) (client.DashboardStartup, error) {
	b.note("dashboard_startup(%s,%s)", clientID, workspaceID)
	return b.startup, nil
}

func (b *dashboardRecorder) WorkspaceLayouts(ctx context.Context, workspaceIDs []string) (client.WorkspaceLayouts, error) {
	b.note("workspace_layouts(%v)", workspaceIDs)
	return client.WorkspaceLayouts{}, nil
}

func (b *dashboardRecorder) StoredSessionMetadata(ctx context.Context) (client.StoredSessionMetadata, error) {
	b.note("stored_session_metadata")
	return client.StoredSessionMetadata{}, nil
}

func (b *dashboardRecorder) StoredProjectionTail(ctx context.Context, sessionID string, items int) (*core.MaterializedSession, error) {
	b.note("stored_projection_tail(%s,%d)", sessionID, items)
	return nil, nil
}

func (b *dashboardRecorder) StoredTranscriptItem(ctx context.Context, sessionID, stableID string) (*core.TranscriptItem, error) {
	b.note("stored_transcript_item(%s,%s)", sessionID, stableID)
	return nil, nil
}

func (b *dashboardRecorder) StoredAgentMessageThrough(ctx context.Context, sessionID string, through uint64) (*core.TranscriptItem, error) {
	b.note("stored_agent_message_through(%s,%d)", sessionID, through)
	return nil, nil
}

func (b *dashboardRecorder) StoredSessionSummary(ctx context.Context, sessionID string) (*core.MaterializedSessionSummary, error) {
	b.note("stored_session_summary(%s)", sessionID)
	return nil, nil
}

func (b *dashboardRecorder) SessionTail(ctx context.Context, sessionID string, cursor wiretypes.RuntimeCursor) (wiretypes.SessionTailReply, error) {
	b.note("session_tail(%s,%s,%d,%d)", sessionID, cursor.Incarnation, cursor.Sequence, cursor.AlertSequence)
	return wiretypes.SessionTailReply{Kind: wiretypes.SessionTailReplyNoTail}, nil
}

func (b *dashboardRecorder) DecisionCardsAt(ctx context.Context, from *wiretypes.RuntimeCursor, cursor wiretypes.RuntimeCursor) (wiretypes.KeyChanges[core.DecisionCard], bool, error) {
	b.note("decision_cards_at(%s,%d)", cursor.Incarnation, cursor.Sequence)
	return nil, true, nil
}

func (b *dashboardRecorder) ResumeCandidates(ctx context.Context) (client.ResumeCandidates, error) {
	b.note("resume_candidates")
	return client.ResumeCandidates{}, nil
}

func (b *dashboardRecorder) SessionRecordWithVerdict(ctx context.Context, sessionID string) (*client.SessionRecordWithVerdict, error) {
	b.note("session_record_with_verdict(%s)", sessionID)
	return nil, nil
}

func (b *dashboardRecorder) GoStartupSession(ctx context.Context, workspaceID string, lastSessionID *string) (*core.SessionRecord, error) {
	last := "<none>"
	if lastSessionID != nil {
		last = *lastSessionID
	}
	b.note("go_startup_session(%s,%s)", workspaceID, last)
	return nil, nil
}

func (b *dashboardRecorder) SessionTextSearch(ctx context.Context, q string, userOnly bool) (client.SessionTextSearchPage, error) {
	b.note("session_text_search(%s,%v)", q, userOnly)
	return client.SessionTextSearchPage{}, nil
}

func (b *dashboardRecorder) DismissNotification(ctx context.Context, sessionID string, target core.NotificationDismissal) (uint64, error) {
	through, _ := target.(core.NotificationDismissalReadThrough)
	b.note("dismiss_notification(%s,%T,%d)", sessionID, target, through.Value)
	return 7, nil
}

func (b *dashboardRecorder) PriorityAction(_ context.Context, req core.PriorityActionRequest) (core.PriorityActionResult, error) {
	b.note("priority_action(%s,%s,%s)", req.SessionID, req.ItemID, req.Action)
	return core.PriorityActionResult{Incarnation: "test", NotificationsRevision: 2, ActivityRevision: 3}, nil
}

func (b *dashboardRecorder) RecordOperatorActivity(ctx context.Context) error {
	b.note("record_operator_activity")
	return nil
}

func (b *dashboardRecorder) SetOperatorAway(ctx context.Context, away bool) error {
	b.note("set_operator_away(%v)", away)
	return nil
}

func (b *dashboardRecorder) Attach(ctx context.Context, clientID string) error {
	b.note("attach(%s)", clientID)
	return nil
}

func (b *dashboardRecorder) Detach(ctx context.Context, clientID string) error {
	b.note("detach(%s)", clientID)
	return nil
}

func (b *dashboardRecorder) SaveSidebarSize(ctx context.Context, size core.PaneSize) error {
	b.note("save_sidebar_size(%s)", size)
	return nil
}

func (b *dashboardRecorder) SaveWorkspacePaneSizes(ctx context.Context, workspaceID string, sizes core.PaneSizes) error {
	b.note("save_workspace_pane_sizes(%s,%s,%s,%s)", workspaceID, sizes.Sessions, sizes.Targets, sizes.Quota)
	return nil
}

func (b *dashboardRecorder) SaveWorkspaceLayout(ctx context.Context, workspaceID string, layout core.ConversationLayout) error {
	b.note("save_workspace_layout(%s,%d)", workspaceID, layout.Focus)
	return nil
}

func (b *dashboardRecorder) SetSessionTitle(ctx context.Context, sessionID, title string) (string, error) {
	b.note("set_session_title(%s,%s)", sessionID, title)
	return title + "!", nil
}

func (b *dashboardRecorder) SetSessionNotificationsIgnored(ctx context.Context, sessionID string, change core.NotificationIgnoreChange) error {
	b.note("set_session_notifications_ignored(%s,%v)", sessionID, change.Ignored)
	return nil
}

func (b *dashboardRecorder) SetSessionWorkspace(ctx context.Context, sessionID, workspaceID string) error {
	b.note("set_session_workspace(%s,%s)", sessionID, workspaceID)
	return nil
}

func (b *dashboardRecorder) SetSessionContainerSettings(ctx context.Context, sessionID string, settings client.ContainerSettingsRequest) (client.ContainerSettingsResponse, error) {
	b.note("set_session_container_settings(%s,%d,%d)", sessionID, len(settings.Mounts), len(settings.ForgottenMountSources))
	return client.ContainerSettingsResponse{}, nil
}

// The dashboard routes decode their paths, queries and bodies as the Rust
// extractors do, and answer what the backend answered: an absent record is a
// 404 where the route says so and `null` where it does not.
func TestDashboardRoutesDecodeTheirArgumentsAndAnswerWhatTheBackendAnswered(t *testing.T) {
	recorded := &dashboardRecorder{profileBackend: &profileBackend{}}
	backend := &FakeBackend{dashboardBackend: recorded}
	server := apiOptionsWithClientState(t, backend, nil, absentPreferencesPath(t), nil)
	server.options.SetLoopbackToken("terminal-token")
	app := serve(server.options)
	terminal := map[string]string{"Authorization": "Bearer terminal-token", "Content-Type": "application/json"}
	cursor := `{"cursor":{"incarnation":"test","sequence":3,"alert_sequence":2,"subagent_parents":[]}}`
	for _, route := range []struct {
		method, path, body string
		status             int
		answer             string // the exact body, when it is checked
		call               string
	}{
		{"POST", "/dashboard/startup", `{"client_id":"term","workspace_id":"default"}`, 200, "", "dashboard_startup(term,default)"},
		{"POST", "/workspaces/layouts", `{"workspace_ids":["default","other"]}`, 200, "", "workspace_layouts([default other])"},
		{"GET", "/sessions/stored-metadata", "", 200, "", "stored_session_metadata"},
		{"GET", "/sessions/session-1/stored-projection-tail?items=5", "", 200, "null", "stored_projection_tail(session-1,5)"},
		{"GET", "/sessions/session-1/stored-items/item-1", "", 404, `{"error":"transcript item not found"}`, "stored_transcript_item(session-1,item-1)"},
		{"GET", "/sessions/session-1/stored-agent-message?through=12", "", 404, `{"error":"transcript item not found"}`, "stored_agent_message_through(session-1,12)"},
		{"GET", "/sessions/session-1/stored-summary", "", 200, "null", "stored_session_summary(session-1)"},
		{"POST", "/sessions/session-1/tail", cursor, 200, "", "session_tail(session-1,test,3,2)"},
		{"POST", "/decision-cards/stream", cursor, 200, `{"done":true}`, "decision_cards_at(test,3)"},
		{"GET", "/sessions/resume-candidates", "", 200, "", "resume_candidates"},
		{"GET", "/sessions/session-1/record", "", 404, `{"error":"session record not found"}`, "session_record_with_verdict(session-1)"},
		{"GET", "/workspaces/default/go-startup?last_session_id=session-1", "", 200, "null", "go_startup_session(default,session-1)"},
		{"GET", "/workspaces/default/go-startup", "", 200, "null", "go_startup_session(default,<none>)"},
		{"GET", "/sessions/text-search?q=text+x%26y", "", 200, "", "session_text_search(text x&y,false)"},
		{"GET", "/sessions/text-search?q=text&user_only=true", "", 200, "", "session_text_search(text,true)"},
		{"POST", "/sessions/session-1/notifications/dismiss", `{"target":{"read_through":12}}`, 200, "7", "dismiss_notification(session-1,core.NotificationDismissalReadThrough,12)"},
		{"POST", "/priority/action", `{"session_id":"session-1","item_id":"reply:session-1:r","action":"dismiss"}`, 200, `{"incarnation":"test","notifications_revision":2,"activity_revision":3}`, "priority_action(session-1,reply:session-1:r,dismiss)"},
		{"POST", "/activity/read", `{"through_seq":12}`, 200, `{"read_through_seq":12,"high_water_seq":15}`, "mark_activity_read(12)"},
		{"POST", "/operator/activity", "", 204, "", "record_operator_activity"},
		{"PUT", "/operator/away", `{"away":true}`, 204, "", "set_operator_away(true)"},
		{"POST", "/terminal-clients/term/attach", "", 204, "", "attach(term)"},
		{"POST", "/terminal-clients/term/detach", "", 204, "", "detach(term)"},
		{"PUT", "/ui/sidebar-size", `{"size":"maximized"}`, 204, "", "save_sidebar_size(maximized)"},
		{"PUT", "/workspaces/default/pane-sizes", `{"sizes":{"sessions":"minimized","targets":"standard","quota":"maximized"}}`, 204, "", "save_workspace_pane_sizes(default,minimized,standard,maximized)"},
		{"PUT", "/workspaces/default/layout", `{"layout":{"root":{"kind":"pane","id":1},"focus":1,"sessions":{}}}`, 204, "", "save_workspace_layout(default,1)"},
		{"PUT", "/sessions/session-1/title", `{"title":"renamed"}`, 200, `"renamed!"`, "set_session_title(session-1,renamed)"},
		{"PUT", "/sessions/session-1/notifications-ignored", `{"ignored":true}`, 204, "", "set_session_notifications_ignored(session-1,true)"},
		{"PUT", "/sessions/session-1/workspace", `{"workspace_id":"other"}`, 204, "", "set_session_workspace(session-1,other)"},
		{"PUT", "/sessions/session-1/container-settings", `{"resource_allocation":null,"mounts":[],"forgotten_mount_sources":["a"]}`, 200, `{"preview":null}`, "set_session_container_settings(session-1,0,1)"},
		// An enum the serde decoder refuses never reaches the backend.
		{"PUT", "/ui/sidebar-size", `{"size":"huge"}`, 422, "", ""},
		{"PUT", "/workspaces/default/pane-sizes", `{"sizes":{"sessions":"standard","targets":"standard"}}`, 422, "", ""},
		{"POST", "/sessions/session-1/notifications/dismiss", `{"target":{"nobody":1}}`, 422, "", ""},
	} {
		before := recorded.calls.Len()
		response := request(app, route.method, "/api/v1"+route.path, terminal, route.body)
		if response.Code != route.status {
			t.Fatalf("%s %s: status = %d, want %d: %s", route.method, route.path, response.Code, route.status, response.Body.String())
		}
		if route.answer != "" && strings.TrimSpace(response.Body.String()) != route.answer {
			t.Fatalf("%s %s: body = %s, want %s", route.method, route.path, response.Body.String(), route.answer)
		}
		calls := recorded.calls.All()[before:]
		switch {
		case route.call == "" && len(calls) != 0:
			t.Fatalf("%s %s: a refused request reached the backend: %v", route.method, route.path, calls)
		case route.call != "" && !reflect.DeepEqual(calls, []string{route.call}):
			t.Fatalf("%s %s: backend calls = %v, want %q", route.method, route.path, calls, route.call)
		}
	}
}

// A Rust `Vec` or `BTreeMap` that is empty answers `[]` and `{}`, where a Go
// nil slice or map is `null`: the routes answer the collections whole.
func TestAnEmptyCollectionAnswersAsEmptyNotNull(t *testing.T) {
	backend := &FakeBackend{dashboardBackend: &emptyAnswers{profileBackend: &profileBackend{}}}
	server := apiOptionsWithClientState(t, backend, func(snapshot *ViewerSnapshot) {
		firstSession(snapshot).PendingElicitations = nil
	}, absentPreferencesPath(t), nil)
	server.options.SetLoopbackToken("terminal-token")
	app := serve(server.options)
	terminal := map[string]string{"Authorization": "Bearer terminal-token", "Content-Type": "application/json"}
	for _, route := range []struct{ method, path, body, answer string }{
		{"POST", "/sessions/session-1/move-sources", `{"cleanup_operation_id":null}`, "[]"},
		{"POST", "/sessions/session-1/startup-prompts/outcomes", `{"command_ids":[]}`, "{}"},
		{"GET", "/terminal/capacity", "", "[]"},
		{"POST", "/setup/doctor", "", "[]"},
		{"POST", "/projects/directories/check", `{"paths":[],"target_id":"bare"}`, "[]"},
	} {
		response := request(app, route.method, "/api/v1"+route.path, terminal, route.body)
		if response.Code != http.StatusOK {
			t.Fatalf("%s %s: status = %d: %s", route.method, route.path, response.Code, response.Body.String())
		}
		if got := strings.TrimSpace(response.Body.String()); got != route.answer {
			t.Fatalf("%s %s: body = %s, want %s", route.method, route.path, got, route.answer)
		}
	}
	response := getWith(app, "/api/v1/sessions/session-1/elicitations", apiBearer)
	if got := strings.TrimSpace(response.Body.String()); response.Code != http.StatusOK || got != "[]" {
		t.Fatalf("elicitations: status = %d, body = %s", response.Code, got)
	}
}

// emptyAnswers answers the collection-valued operations with nil collections.
type emptyAnswers struct{ *profileBackend }

func (b *emptyAnswers) TerminalMoveSources(ctx context.Context, sessionID string, request client.MoveSourcesRequest) ([]core.RetainedMoveSource, error) {
	return nil, nil
}

func (b *emptyAnswers) TerminalStartupPromptOutcomes(ctx context.Context, sessionID string, request client.StartupPromptOutcomesRequest) (map[string]wiretypes.StartupPromptOutcome, error) {
	return nil, nil
}

func (b *emptyAnswers) HostCapacity(ctx context.Context) ([]core.HostCapacityRow, error) {
	return nil, nil
}

func (b *emptyAnswers) RunDoctor(ctx context.Context) ([]string, error) { return nil, nil }

func (b *emptyAnswers) MachineCheckProjectDirectories(ctx context.Context, request client.CheckProjectDirectoriesRequest) ([]wiretypes.DaemonPair[string, bool], error) {
	return nil, nil
}

func (b *dashboardRecorder) MarkActivityRead(ctx context.Context, through uint64, incarnation string) (client.ActivityRead, error) {
	b.note("mark_activity_read(%d)", through)
	return client.ActivityRead{ReadThroughSeq: through, HighWaterSeq: 15}, nil
}

func TestDashboardStartupLocalizesWaitingRecoveryPerRequest(t *testing.T) {
	words := l10n.Msg("The relay worker is unreachable. Waiting for %s to finish before recovery.", l10n.Msg("move"))
	cursor := wiretypes.RuntimeCursor{Incarnation: "daemon", Sequence: 42}
	recorded := &dashboardRecorder{profileBackend: &profileBackend{}}
	recorded.startup.Runtime.Cursor = cursor
	notice := l10n.Msg("Waiting for %s", "worker-1")
	recorded.startup.Runtime.Projection.Metadata.Lifecycles = []wiretypes.RuntimeLifecycleView{{SessionID: "s", Kind: wiretypes.RuntimeLifecycleKindResume, Notice: new(notice.English()), Words: &notice}}
	sessions := &recorded.startup.Runtime.Projection.Sessions
	sessions.Insert("s", wiretypes.RuntimeSessionView{Error: &wiretypes.ViewError{Kind: wiretypes.ViewErrorKindUnreachable, Message: words.English(), Words: &words}})
	server := apiOptionsWithClientState(t, &FakeBackend{dashboardBackend: recorded}, nil, absentPreferencesPath(t), nil)
	server.options.SetLoopbackToken("terminal-token")
	app := serve(server.options)
	for _, lang := range []string{"fr", "en"} {
		headers := map[string]string{"Authorization": "Bearer terminal-token", "Content-Type": "application/json", "Accept-Language": lang}
		response := request(app, "POST", "/api/v1/dashboard/startup", headers, `{"client_id":"term","workspace_id":"default"}`)
		var startup client.DashboardStartup
		if err := json.Unmarshal(response.Body.Bytes(), &startup); err != nil || response.Code != http.StatusOK {
			t.Fatalf("%s: status %d, decode %v: %s", lang, response.Code, err, response.Body)
		}
		if !startup.Runtime.Cursor.Equal(cursor) {
			t.Fatalf("%s: cursor changed to %+v", lang, startup.Runtime.Cursor)
		}
		if got, want := startup.Runtime.Projection.Sessions.GetShared("s").Error.Detail(), words.In(l10n.For(l10n.Language(lang))); got != want {
			t.Errorf("%s: got %q, want %q", lang, got, want)
		}
		lifecycles := startup.Runtime.Projection.Metadata.Lifecycles
		if len(lifecycles) != 1 || lifecycles[0].Notice == nil || *lifecycles[0].Notice != notice.In(l10n.For(l10n.Language(lang))) || lifecycles[0].Words != nil {
			t.Errorf("%s: unexpected lifecycle notice in %s", lang, response.Body)
		}
		if *recorded.startup.Runtime.Projection.Metadata.Lifecycles[0].Notice != notice.English() {
			t.Fatal("localization changed the shared lifecycle notice")
		}
		if got := sessions.GetShared("s").Error.Detail(); got != words.English() {
			t.Fatalf("%s changed the shared publication to %q", lang, got)
		}
	}
}
