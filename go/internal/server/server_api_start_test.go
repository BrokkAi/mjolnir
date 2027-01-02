// Port of the start-session tests of mj-server/src/server/api/tests.rs.
//
// A start request that waits for the controller's answer runs on a goroutine of
// its own (startSessionAwaitingAction), as the Rust tests spawn the future. A
// panic in such a request surfaces on the test goroutine.

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// acceptedSession is `ActionOutcome::Accepted { session_id: Some(id), notice: None }`.
func acceptedSession(id string) ActionOutcome { return ActionOutcomeAccepted{ID: &id} }

// startSessionAwaitingAction starts a start request on a goroutine of its own
// and waits for the action it forwards to the controller. A request that
// answers first fails the test with its answer, as the `select!` of the Rust
// tests does.
func startSessionAwaitingAction(t *testing.T, app http.Handler, server *testServer, body string) (*pending[*httptest.ResponseRecorder], ControllerRequest) {
	t.Helper()
	response := spawnRequest(func() *httptest.ResponseRecorder { return startRequest(app, body) })
	ctx, cancel := context.WithTimeout(context.Background(), within)
	defer cancel()
	forwarded := make(chan ControllerRequest, 1)
	go func() {
		if action, ok := server.actions.Recv(ctx); ok {
			forwarded <- action
		}
	}()
	select {
	case action := <-forwarded:
		return response, action
	case <-response.done:
		// Await panics when the handler did.
		answered := response.Await(t)
		t.Fatalf("start returned before its action: %d %s", answered.Code, answered.Body.String())
	case <-ctx.Done():
		t.Fatal("timed out waiting for the start action")
	}
	panic("unreachable")
}

// requireNewAction is `let ControllerAction::New { .. } = &request.action else { panic! }`.
func requireNewAction(t *testing.T, request ControllerRequest) ControllerActionNew {
	t.Helper()
	action, ok := request.Action.(ControllerActionNew)
	if !ok {
		t.Fatalf("expected a New action, got %#v", request.Action)
	}
	return action
}

// startFollowupString is `followup.field.as_deref() == Some(want)`.
func startFollowupString(got *string, want string) bool { return got != nil && *got == want }

// startErrorMessage is `json_body(response).await["error"].as_str().unwrap()`.
func startErrorMessage(t *testing.T, response *httptest.ResponseRecorder) string {
	t.Helper()
	message, ok := jsonBody(t, response)["error"].(string)
	if !ok {
		t.Fatalf("no error message in %s", response.Body.String())
	}
	return message
}

// startBodyText is `json_body(response).await.to_string()`: the response as
// serde_json prints a value.
func startBodyText(t *testing.T, response *httptest.ResponseRecorder) string {
	t.Helper()
	return mustMarshal(t, mustParse(t, response.Body.String()))
}

func TestViewerNewReturnsAutoPrimaryDelegationNotice(t *testing.T) {
	candidate := candidateOfferingWithEfforts("codex-1", 80, "primary", []string{"high"})
	candidate.Harness = core.HarnessKindKimi
	backend := &FakeBackend{
		subagentConfiguration:  &core.SubagentConfig{Primary: []core.SubagentChoice{{Model: "primary"}}},
		sessionModelCandidates: &accounts.SubagentCandidates{Offered: []accounts.SubagentCandidate{candidate}},
	}
	app, server := apiApp(t, backend, func(snapshot *ViewerSnapshot) { snapshot.PrimaryConfigured = true })
	headers := map[string]string{"Authorization": apiBearer["Authorization"], "Accept-Language": "fr"}
	response := spawnRequest(func() *httptest.ResponseRecorder {
		return postJSON(app, "/api/v1/actions", headers, `{"action":"new","bundle_id":"hel","target_id":"podman","subagents":{"mode":"mjolnir","no_workers":true}}`)
	})
	request := receiveAction(t, server.actions)
	action := requireNewAction(t, request)
	if !action.DelegationFallback || action.ProfileID != candidate.ProfileID {
		t.Fatalf("unexpected primary selection: %+v", action)
	}
	notice := "This profile does not support Mjolnir delegation."
	request.Reply.Send(ActionOutcomeAccepted{ID: ptr("sess-primary-1"), Notices: []l10n.Message{core.NoReviewersReviewOff(), l10n.Msg("%s", notice)}})
	wantNotice := core.NoReviewersReviewOff().In(l10n.For("fr")) + "\n" + notice
	got := response.Await(t)
	if got.Code != http.StatusAccepted || jsonBody(t, got)["notice"] != wantNotice {
		t.Fatalf("accepted launch lost its notice: %d %s", got.Code, got.Body.String())
	}
	if len(backend.followups.All()) != 1 {
		t.Fatal("returning the notice must still apply the selected model")
	}
}

func TestBareSessionStartWithPrimaryForwardsModelAndEffortToFollowup(t *testing.T) {
	preferencesPath := filepath.Join(t.TempDir(), "go.json")
	xhigh := "xhigh"
	backend := &FakeBackend{
		subagentConfiguration: &core.SubagentConfig{
			Primary: []core.SubagentChoice{{Model: "gpt-6.1-sol", Effort: &xhigh}},
		},
		sessionModelCandidates: &accounts.SubagentCandidates{
			Offered:     []accounts.SubagentCandidate{candidateOfferingWithEfforts("codex-1", 80, "gpt-6.1-sol", []string{"high", "xhigh"})},
			Unavailable: []accounts.UnavailableProfile{},
		},
	}
	app, server := apiAppWithPreferences(t, backend, func(snapshot *ViewerSnapshot) {
		snapshot.PrimaryConfigured = true
	}, preferencesPath)
	response, request := startSessionAwaitingAction(t, app, server, `{"bundle_id":"hel","target_id":"podman"}`)
	if action := requireNewAction(t, request); action.ProfileID != "codex-1" {
		t.Fatalf("profile = %q, want codex-1", action.ProfileID)
	}
	request.Reply.Send(acceptedSession("sess-primary-1"))
	if got := response.Await(t).Code; got != http.StatusCreated {
		t.Fatalf("status = %d, want 201", got)
	}
	followups := backend.followups.All()
	if len(followups) != 1 {
		t.Fatalf("%d followups, want 1", len(followups))
	}
	if !startFollowupString(followups[0].Followup.Model, "gpt-6.1-sol") {
		t.Fatalf("model = %v", followups[0].Followup.Model)
	}
	if !startFollowupString(followups[0].Followup.Effort, "xhigh") {
		t.Fatalf("effort = %v", followups[0].Followup.Effort)
	}
}

func TestModelFirstSessionStartSelectsTheProfileThatOffersTheModel(t *testing.T) {
	preferencesPath := filepath.Join(t.TempDir(), "go.json")
	saveGlobalDefault(t, preferencesPath, "codex-1", "podman")
	backend := &FakeBackend{
		sessionModelCandidates: &accounts.SubagentCandidates{
			Offered: []accounts.SubagentCandidate{
				candidateOfferingWithEfforts("codex-1", 80, "gpt-6.6", []string{}),
				candidateOfferingForHarness("grok-main", 80, "grok-4.6", core.HarnessKindGrok),
			},
			Unavailable: []accounts.UnavailableProfile{},
		},
	}
	app, server := apiAppWithPreferences(t, backend, func(snapshot *ViewerSnapshot) {
		snapshot.Profiles = append(snapshot.Profiles, ViewerProfile{ID: "grok-main", HarnessKind: "grok"})
	}, preferencesPath)
	response, request := startSessionAwaitingAction(t, app, server, `{"bundle_id":"hel","model":"grok-4.6","effort":"high"}`)

	if action := requireNewAction(t, request); action.ProfileID != "grok-main" {
		t.Fatalf("profile = %q, want grok-main", action.ProfileID)
	}
	request.Reply.Send(acceptedSession("session-2"))
	if got := response.Await(t).Code; got != http.StatusCreated {
		t.Fatalf("status = %d, want 201", got)
	}
	followups := backend.followups.All()
	if len(followups) != 1 {
		t.Fatalf("%d followups, want 1", len(followups))
	}
	if followups[0].SessionID != "session-2" {
		t.Fatalf("session = %q", followups[0].SessionID)
	}
	if !startFollowupString(followups[0].Followup.Model, "grok-4.6") {
		t.Fatalf("model = %v", followups[0].Followup.Model)
	}
	if !startFollowupString(followups[0].Followup.Effort, "high") {
		t.Fatalf("effort = %v", followups[0].Followup.Effort)
	}
}

// Hard-won: 0bb46ff94: the create API checked the enabled-only snapshot, so `mj new --profile <disabled>` was refused.
func TestSessionStartAcceptsANamedDisabledProfileButNotADisabledSavedDefault(t *testing.T) {
	preferencesPath := filepath.Join(t.TempDir(), "go.json")
	saveGlobalDefault(t, preferencesPath, "gemini", "podman")
	app, server := apiAppWithPreferences(t, &FakeBackend{}, func(snapshot *ViewerSnapshot) {
		snapshot.DisabledProfileIDs = map[string]struct{}{"gemini": {}}
	}, preferencesPath)

	response := startRequest(app, `{"bundle_id":"hel"}`)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", response.Code, response.Body.String())
	}
	if body := startBodyText(t, response); !strings.Contains(body, `the saved default names an unknown profile \"gemini\"`) {
		t.Fatalf("%s", body)
	}

	started, request := startSessionAwaitingAction(t, app, server, `{"profile_id":"gemini","target_id":"podman","bundle_id":"hel"}`)
	if action := requireNewAction(t, request); action.ProfileID != "gemini" {
		t.Fatalf("profile = %q, want gemini", action.ProfileID)
	}
	request.Reply.Send(acceptedSession("session-2"))
	if got := started.Await(t).Code; got != http.StatusCreated {
		t.Fatalf("status = %d, want 201", got)
	}
}

func TestModelFirstSessionStartReportsIncompatibleProfilesInTheApiError(t *testing.T) {
	preferencesPath := filepath.Join(t.TempDir(), "go.json")
	saveGlobalDefault(t, preferencesPath, "codex-1", "podman")
	backend := &FakeBackend{
		sessionModelCandidates: &accounts.SubagentCandidates{
			Offered:     []accounts.SubagentCandidate{candidateOfferingWithEfforts("codex-1", 80, "gpt-6.6", []string{})},
			Unavailable: []accounts.UnavailableProfile{{ProfileID: "claude-2", Reason: l10n.Msg("%s", "authentication expired")}},
		},
	}
	app, server := apiAppWithPreferences(t, backend, nil, preferencesPath)

	response := startRequest(app, `{"bundle_id":"hel","model":"grok-4.6"}`)
	pretty, err := core.SerdeJSONPretty(jsonBody(t, response))
	if err != nil {
		t.Fatal(err)
	}
	rendered := fmt.Sprintf("HTTP %d\n%s\n", response.Code, pretty)
	core.AssertGolden(t, "testdata", "start-model-incompatible-profile", rendered)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", response.Code)
	}
	if !noAction(server.actions) {
		t.Fatal("an incompatible model is refused before session creation")
	}
}

func TestStartWithoutLaterHistoryNeedsAtAndReachesTheController(t *testing.T) {
	app, server := apiApp(t, &FakeBackend{}, nil)

	response := startRequest(app, startBody(`,"no_later_history":true`))
	if response.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", response.Code, response.Body.String())
	}
	if !strings.Contains(startBodyText(t, response), "requires `at`") {
		t.Fatalf("the refusal names the missing field: %s", response.Body.String())
	}
	if !noAction(server.actions) {
		t.Fatal("a refused start reached the controller")
	}

	at := "0123456789abcdef0123456789abcdef01234567"
	base := "89abcdef0123456789abcdef0123456789abcdef"
	_, request := startSessionAwaitingAction(t, app, server, startBody(
		fmt.Sprintf(`,"at":"%s","base":"%s","no_later_history":true`, at, base)))
	action := requireNewAction(t, request)
	if action.GitURLCredentialsRemoved {
		t.Fatal("bundle start reported discovery-time credential removal")
	}
	if action.At == nil || *action.At != at {
		t.Fatalf("at = %v, want %s", action.At, at)
	}
	if action.Base == nil || *action.Base != base {
		t.Fatalf("base = %v, want %s", action.Base, base)
	}
	if !action.NoLaterHistory {
		t.Fatal("no_later_history was not forwarded")
	}
}

// A bare target's managed clone takes `at` as a bundle's repository does: the
// handler forwards it, and the controller validates it.
func TestStartOnABareTargetForwardsAtBranchBaseAndNoLaterHistory(t *testing.T) {
	app, server := apiApp(t, &FakeBackend{}, nil)

	at := "0123456789abcdef0123456789abcdef01234567"
	base := "89abcdef0123456789abcdef0123456789abcdef"
	response, request := startSessionAwaitingAction(t, app, server, fmt.Sprintf(
		`{"profile_id":"codex-1","target_id":"raw","project_directory":"/work/project","at":"%s","branch":"fix","base":"%s","no_later_history":true}`,
		at, base))
	action := requireNewAction(t, request)
	if action.At == nil || *action.At != at {
		t.Fatalf("at = %v, want %s", action.At, at)
	}
	if action.Branch == nil || *action.Branch != "fix" {
		t.Fatalf("branch = %v, want fix", action.Branch)
	}
	if action.Base == nil || *action.Base != base {
		t.Fatalf("base = %v, want %s", action.Base, base)
	}
	if !action.NoLaterHistory {
		t.Fatal("no_later_history was not forwarded")
	}
	if action.DirectoryLaunch || action.ProjectDirectory == nil || *action.ProjectDirectory != "/work/project" {
		t.Fatalf("directory launch = %v, project directory = %v", action.DirectoryLaunch, action.ProjectDirectory)
	}
	request.Reply.Send(acceptedSession("session-2"))
	if got := response.Await(t).Code; got != http.StatusCreated {
		t.Fatalf("status = %d, want 201", got)
	}
}

// Hard-won: d91504f8: API-created container sessions had no CPU or memory limits.
func TestStartReturnsTheCreatedSessionAndHandsItsPromptToTheFollowup(t *testing.T) {
	backend := &FakeBackend{}
	app, server := apiApp(t, backend, nil)

	oldName := startRequest(app, startBody(`,"no_mailbox":true`))
	if oldName.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422: %s", oldName.Code, oldName.Body.String())
	}
	if !noAction(server.actions) {
		t.Fatal("a refused start reached the controller")
	}

	response := spawnRequest(func() *httptest.ResponseRecorder {
		headers := map[string]string{"Authorization": apiBearer["Authorization"], "Accept-Language": "fr"}
		return postJSON(app, "/api/v1/sessions", headers, startBody(
			`,"prompt":"add a README line","no_github_events":true,"no_github_credentials":true,"remember_container_size":true`))
	})
	request := receiveAction(t, server.actions)
	preparation := requireNewAction(t, request).Preparation
	if preparation == nil || preparation.Err() != nil {
		t.Fatal("expected a live session preparation context")
	}
	// The Rust test's empty mounts and dirty acknowledgements are nil here: the
	// handler leaves both unset. The size is nil too: the daemon resolves it.
	want := ControllerActionNew{
		Preparation:           preparation,
		OracleChoice:          nil,
		RememberLaunchChoices: false,
		RememberContainerSize: true,
		Review:                nil,
		NoProjectMemory:       false,
		NoGithubEvents:        true,
		NoGithubCredentials:   true,
		NotificationsIgnored:  false,
		WorkCompleteIgnored:   false,
		At:                    nil,
		Branch:                nil,
		Base:                  nil,
		NoLaterHistory:        false,
		Subagents:             nil,
		CreateManagedWorktree: nil,
		WorkspaceID:           fakeWorkspaceRecord("existing").ID,
		ProfileID:             "codex-1",
		BundleID:              "hel",
		TargetID:              "podman",
		ResourceAllocation:    nil,
		Title:                 nil,
		ProjectDirectory:      nil,
		AdditionalMounts:      nil,
		DirtyAck:              nil,
	}
	if !reflect.DeepEqual(request.Action, ControllerAction(want)) {
		t.Fatalf("action = %#v\nwant     %#v", request.Action, want)
	}
	const warning = "Capacity warning"
	request.Reply.Send(ActionOutcomeAccepted{ID: ptr("session-2"), Notices: []l10n.Message{core.NoReviewersReviewOff(), l10n.Msg("%s", warning)}})

	answered := response.Await(t)
	if preparation.Err() == nil {
		t.Fatal("preparation outlived the HTTP request")
	}
	if answered.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201: %s", answered.Code, answered.Body.String())
	}
	if got := jsonBody(t, answered)["session_id"]; got != "session-2" {
		t.Fatalf("session_id = %v", got)
	}
	if got, want := jsonBody(t, answered)["notice"], core.NoReviewersReviewOff().In(l10n.For("fr"))+"\n"+warning; got != want {
		t.Errorf("notice = %q, want %q", got, want)
	}
	followups := backend.followups.All()
	if len(followups) != 1 {
		t.Fatalf("%d followups, want 1", len(followups))
	}
	if followups[0].SessionID != "session-2" {
		t.Fatalf("session = %q", followups[0].SessionID)
	}
	if !startFollowupString(followups[0].Followup.Prompt, "add a README line") {
		t.Fatalf("the first prompt is the backend's to submit once the harness is ready: %v", followups[0].Followup.Prompt)
	}
}

func TestStartForwardsWorkCompleteIgnoredAndDefaultsFalse(t *testing.T) {
	backend := &FakeBackend{}
	app, server := apiApp(t, backend, nil)

	response, request := startSessionAwaitingAction(t, app, server, startBody(`,"work_complete_ignored":true`))
	action := requireNewAction(t, request)
	if !action.WorkCompleteIgnored || action.NotificationsIgnored {
		t.Fatalf("action = (notifications=%v, work_complete=%v), want (false, true)",
			action.NotificationsIgnored, action.WorkCompleteIgnored)
	}
	request.Reply.Send(acceptedSession("session-wc-ignored"))
	if answered := response.Await(t); answered.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201: %s", answered.Code, answered.Body.String())
	}

	defaultResponse, defaultRequest := startSessionAwaitingAction(t, app, server, startBody(""))
	defaultAction := requireNewAction(t, defaultRequest)
	if defaultAction.WorkCompleteIgnored || defaultAction.NotificationsIgnored {
		t.Fatalf("default action = (notifications=%v, work_complete=%v), want (false, false)",
			defaultAction.NotificationsIgnored, defaultAction.WorkCompleteIgnored)
	}
	defaultRequest.Reply.Send(acceptedSession("session-wc-default"))
	if answered := defaultResponse.Await(t); answered.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201: %s", answered.Code, answered.Body.String())
	}
}

// Hard-won: e47f4581: session creation ignored configured profiles outside the sub-agent pool.
func TestStartWithoutAProfileSelectsFromAllConfiguredProfilesByQuota(t *testing.T) {
	preferences := filepath.Join(t.TempDir(), "go.json")
	saveGlobalDefault(t, preferences, "codex-1", "podman")
	eligibleCandidates := accounts.SubagentCandidates{
		Offered: []accounts.SubagentCandidate{
			candidateOffering("codex-1", 0, "luna"),
			candidateOfferingWithEfforts("quota-wrong-effort", 99, "luna", []string{"low"}),
			candidateOffering("quota-winner", 0, "luna"),
		},
		Unavailable: []accounts.UnavailableProfile{},
	}
	sessionCandidates := accounts.SubagentCandidates{
		Offered:     append(slices.Clone(eligibleCandidates.Offered), candidateOfferingForHarness("claude4", 98, "luna", core.HarnessKindClaude)),
		Unavailable: []accounts.UnavailableProfile{},
	}
	backend := &FakeBackend{
		sessionModelCandidates:  &sessionCandidates,
		subagentModelCandidates: &eligibleCandidates,
	}
	const expected = "claude4"
	app, server := apiAppWithPreferences(t, backend, func(snapshot *ViewerSnapshot) {
		snapshot.Profiles = append(snapshot.Profiles,
			ViewerProfile{ID: "quota-winner", HarnessKind: "codex"},
			ViewerProfile{ID: "claude4", HarnessKind: "claude"})
	}, preferences)

	response, request := startSessionAwaitingAction(t, app, server, `{"bundle_id":"hel","model":"luna","effort":"high","prompt":"go"}`)
	if action := requireNewAction(t, request); action.ProfileID != expected {
		t.Fatalf("profile = %q, want %s", action.ProfileID, expected)
	}
	request.Reply.Send(acceptedSession("session-2"))
	if got := response.Await(t).Code; got != http.StatusCreated {
		t.Fatalf("status = %d, want 201", got)
	}
	followups := backend.followups.All()
	if len(followups) == 0 {
		t.Fatal("no followup")
	}
	if !startFollowupString(followups[0].Followup.Model, "luna") ||
		!startFollowupString(followups[0].Followup.Effort, "high") ||
		!startFollowupString(followups[0].Followup.Prompt, "go") {
		t.Fatalf("followup = %+v", followups[0].Followup)
	}
}

// Hard-won: 4b84c75cf: weighted draws made the valid Codex winner nondeterministic.
func TestSubagentModelSelectionUsesAnyEnabledProfile(t *testing.T) {
	backend := &FakeBackend{
		subagentConfiguration: &core.SubagentConfig{
			Straightforward: []core.SubagentChoice{{Model: "luna"}},
			Subtle:          []core.SubagentChoice{{Model: "luna"}},
		},
		sessionModelCandidates: &accounts.SubagentCandidates{
			Offered: []accounts.SubagentCandidate{
				candidateOffering("codex-1", 5, "luna"),
				candidateOfferingForHarness("claude4", 98, "luna", core.HarnessKindClaude),
			},
			Unavailable: []accounts.UnavailableProfile{},
		},
		subagentModelCandidates: &accounts.SubagentCandidates{
			Offered: []accounts.SubagentCandidate{
				// Keep the cross-profile assertion independent of the weighted random draw.
				candidateOffering("codex-1", 0, "luna"),
				candidateOfferingForHarness("claude4", 98, "luna", core.HarnessKindClaude),
			},
			Unavailable: []accounts.UnavailableProfile{},
		},
	}

	selection, err := ResolveSubagentPolicySelection(context.Background(), CandidateHost{}, backend, "codex-1",
		&core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir, Orchestrators: false},
		core.SubagentTaskTypeStraightforward)
	if err != nil {
		t.Fatal(err)
	}
	// The Rust selection releases its reservation when it is dropped.
	defer selection.Reservation.CommitSession(nil)

	if selection.ProfileID != "claude4" {
		t.Fatalf("profile = %q, want claude4", selection.ProfileID)
	}
}

func TestStartWithoutAProfileLoadBalancesWithAndWithoutExplicitEffort(t *testing.T) {
	preferences := filepath.Join(t.TempDir(), "go.json")
	saveGlobalDefault(t, preferences, "codex-1", "podman")
	backend := &FakeBackend{
		sessionModelCandidates: &accounts.SubagentCandidates{
			Offered: []accounts.SubagentCandidate{
				candidateOfferingForHarness("kimi-1", 80, "luna", core.HarnessKindKimi),
				candidateOffering("codex-1", 80, "luna"),
			},
			Unavailable: []accounts.UnavailableProfile{},
		},
	}
	app, server := apiAppWithPreferences(t, backend, func(snapshot *ViewerSnapshot) {
		snapshot.Profiles = append(snapshot.Profiles, ViewerProfile{ID: "kimi-1", HarnessKind: "kimi"})
	}, preferences)

	high := "high"
	for _, target := range []string{"podman", "raw"} {
		for _, effort := range []*string{nil, &high} {
			selected := map[string]struct{}{}
			// Exercise both session-selection paths through the public API. With
			// equal weights, missing either account in 64 draws has probability 2^-63.
			for range 64 {
				body := map[string]any{"bundle_id": "hel", "target_id": target, "model": "luna"}
				if target == "raw" {
					body["project_directory"] = "/work/project"
				}
				if effort != nil {
					body["effort"] = *effort
				}
				encoded, err := core.SerdeJSON(body)
				if err != nil {
					t.Fatal(err)
				}
				response, request := startSessionAwaitingAction(t, app, server, string(encoded))
				action := requireNewAction(t, request)
				if !slices.Contains([]string{"codex-1", "kimi-1"}, action.ProfileID) {
					t.Fatalf("profile = %q", action.ProfileID)
				}
				selected[action.ProfileID] = struct{}{}
				request.Reply.Send(acceptedSession("session-2"))
				if got := response.Await(t).Code; got != http.StatusCreated {
					t.Fatalf("status = %d, want 201", got)
				}
			}
			if len(selected) != 2 {
				t.Fatalf("model-first launches must spread across accounts, even with a saved default: %v", selected)
			}
		}
	}
}

// Hard-won: #1534: model-first starts forwarded the request alias instead of the selected harness value.
func TestModelFirstSonnetAliasUsesTheSelectedProfilesLaunchValue(t *testing.T) {
	recordedBytes, err := os.ReadFile(filepath.Join("testdata", "start", "claude-antigravity-models.json"))
	if err != nil {
		t.Fatal(err)
	}
	var recorded map[string][]core.SessionConfigChoice
	if err := json.Unmarshal(recordedBytes, &recorded); err != nil {
		t.Fatal(err)
	}
	var rendered strings.Builder
	high := "high"
	for _, left := range [][2]uint8{{0, 100}, {100, 0}} {
		claudeLeft, geminiLeft := left[0], left[1]
		for _, effort := range []*string{nil, &high} {
			claude := candidateOfferingForHarness("claude", claudeLeft, "sonnet", core.HarnessKindClaude)
			claude.Choices.Models = recorded["claude"]
			gemini := candidateOfferingForHarness("gemini", geminiLeft, "claude-sonnet-5-5", core.HarnessKindAntigravity)
			gemini.Choices.Models = recorded["antigravity"]
			if gemini.Quota.Kind == accounts.CandidateQuotaSubscription {
				scope := "claude,gpt"
				gemini.Quota.Windows[0].ModelScope = &scope
			}
			backend := &FakeBackend{
				sessionModelCandidates: &accounts.SubagentCandidates{
					Offered:     []accounts.SubagentCandidate{claude, gemini},
					Unavailable: []accounts.UnavailableProfile{},
				},
			}
			app, server := apiApp(t, backend, func(snapshot *ViewerSnapshot) {
				for _, profile := range [][2]string{{"claude", "claude"}, {"gemini", "antigravity"}} {
					snapshot.Profiles = append(snapshot.Profiles, ViewerProfile{ID: profile[0], HarnessKind: profile[1]})
				}
			})
			body := map[string]any{"bundle_id": "hel", "target_id": "podman", "model": "sonnet"}
			if effort != nil {
				body["effort"] = *effort
			}
			encoded, err := core.SerdeJSON(body)
			if err != nil {
				t.Fatal(err)
			}
			response, request := startSessionAwaitingAction(t, app, server, string(encoded))
			profile := requireNewAction(t, request).ProfileID
			request.Reply.Send(acceptedSession("session-2"))
			answered := response.Await(t)
			if answered.Code != http.StatusCreated {
				t.Fatalf("status = %d, want 201", answered.Code)
			}
			pretty, err := core.SerdeJSONPretty(jsonBody(t, answered))
			if err != nil {
				t.Fatal(err)
			}
			followups := backend.followups.All()
			if len(followups) == 0 {
				t.Fatal("no followup")
			}
			followup := followups[0].Followup
			if followup.Model == nil {
				t.Fatal("the followup names no model")
			}
			effortText, followupEffort := "default", "default"
			if effort != nil {
				effortText = *effort
			}
			if followup.Effort != nil {
				followupEffort = *followup.Effort
			}
			fmt.Fprintf(&rendered, "quota Claude=%d%% Gemini-Claude=%d%%, effort=%s\nHTTP %d\n%s\nprofile=%s, model=%s, effort=%s\n\n",
				claudeLeft, geminiLeft, effortText, answered.Code, pretty, profile, *followup.Model, followupEffort)
		}
	}
	core.AssertGolden(t, "testdata", "start-sonnet-model-identity", rendered.String())
}

func TestStartWithoutASavedDefaultSelectsAModelWithAnExplicitTarget(t *testing.T) {
	backend := &FakeBackend{
		sessionModelCandidates: &accounts.SubagentCandidates{
			Offered: []accounts.SubagentCandidate{
				candidateOffering("zeta", 80, "luna"),
				candidateOffering("alpha", 80, "luna"),
			},
			Unavailable: []accounts.UnavailableProfile{},
		},
	}
	app, server := apiApp(t, backend, func(snapshot *ViewerSnapshot) {
		for _, id := range []string{"alpha", "zeta"} {
			snapshot.Profiles = append(snapshot.Profiles, ViewerProfile{ID: id, HarnessKind: "codex"})
		}
	})

	response, request := startSessionAwaitingAction(t, app, server, `{"bundle_id":"hel","target_id":"podman","model":"luna"}`)
	action := requireNewAction(t, request)
	if !slices.Contains([]string{"alpha", "zeta"}, action.ProfileID) {
		t.Fatalf("profile = %q", action.ProfileID)
	}
	if action.TargetID != "podman" {
		t.Fatalf("target = %q, want podman", action.TargetID)
	}
	request.Reply.Send(acceptedSession("session-2"))
	if got := response.Await(t).Code; got != http.StatusCreated {
		t.Fatalf("status = %d, want 201", got)
	}
}

func TestStartWithoutASavedTargetRequiresAnExplicitTarget(t *testing.T) {
	app, server := apiApp(t, &FakeBackend{}, nil)
	response := startRequest(app, `{"bundle_id":"hel","model":"luna"}`)

	if response.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", response.Code, response.Body.String())
	}
	message := startErrorMessage(t, response)
	if !strings.Contains(message, "`target_id`") {
		t.Fatalf("%s", message)
	}
	if !strings.Contains(message, "no saved default") {
		t.Fatalf("%s", message)
	}
	if !noAction(server.actions) {
		t.Fatal("a refused start reached the controller")
	}
}

// Hard-won: e47f4581: unavailable-model errors described session candidates as sub-agent eligible.
func TestStartWithoutAProfileReportsConfiguredProfilesForAnUnavailableModel(t *testing.T) {
	preferences := filepath.Join(t.TempDir(), "go.json")
	saveGlobalDefault(t, preferences, "codex-1", "podman")
	backend := &FakeBackend{
		sessionModelCandidates: &accounts.SubagentCandidates{
			Offered:     []accounts.SubagentCandidate{candidateOffering("codex-1", 5, "luna")},
			Unavailable: []accounts.UnavailableProfile{{ProfileID: "broken-login", Reason: l10n.Msg("%s", "login was rejected")}},
		},
	}
	app, server := apiAppWithPreferences(t, backend, nil, preferences)

	response := startRequest(app, `{"bundle_id":"hel","model":"missing"}`)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", response.Code, response.Body.String())
	}
	body := startErrorMessage(t, response)
	if !strings.Contains(body, `no configured profile offers model "missing"`) {
		t.Fatalf("%s", body)
	}
	if strings.Contains(body, "eligible") {
		t.Fatalf("%s", body)
	}
	if strings.Contains(body, "sub-agent") {
		t.Fatalf("%s", body)
	}
	if !strings.Contains(body, "broken-login (login was rejected)") {
		t.Fatalf("%s", body)
	}
	if !noAction(server.actions) {
		t.Fatal("nothing was launched")
	}
}

// Hard-won: e47f4581: model-first effort refusals called configured profiles “eligible”.
func TestStartWithoutAProfileRefusesAnEffortTheSelectedModelDoesNotOffer(t *testing.T) {
	preferences := filepath.Join(t.TempDir(), "go.json")
	saveGlobalDefault(t, preferences, "codex-1", "podman")
	backend := &FakeBackend{
		sessionModelCandidates: &accounts.SubagentCandidates{
			Offered:     []accounts.SubagentCandidate{candidateOffering("codex-1", 80, "luna")},
			Unavailable: []accounts.UnavailableProfile{},
		},
	}
	app, server := apiAppWithPreferences(t, backend, nil, preferences)

	response := startRequest(app, `{"bundle_id":"hel","model":"luna","effort":"ultra"}`)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", response.Code, response.Body.String())
	}
	body := startErrorMessage(t, response)
	if !strings.Contains(body, `no configured profile offers model "luna" with effort "ultra"`) {
		t.Fatalf("%s", body)
	}
	if strings.Contains(body, "eligible") {
		t.Fatalf("%s", body)
	}
	if !strings.Contains(body, "codex-1 offers efforts: high") {
		t.Fatalf("%s", body)
	}
	if !noAction(server.actions) {
		t.Fatal("nothing was launched")
	}
}

// The unavailable-model refusal reaches the client with its code, so each
// client can add the remedy that fits it.
// Hard-won: 9fe54d8e: API refusals directed browser callers to CLI-only flags.
func TestStartAnswersAnUnavailableSubagentModelWithACode(t *testing.T) {
	app, server := apiApp(t, &FakeBackend{}, nil)
	body := startBody(`,"subagents":{"mode":"single_model","model":"fake-model"}`)
	response, request := startSessionAwaitingAction(t, app, server, body)
	request.Reply.Send(ActionOutcomeRefused{Refusal: core.RefusalUnusable(
		`Selected subagent model "fake-model" is unavailable.`,
	).WithCode(core.ChoiceUnavailableCode)})
	answered := response.Await(t)
	if answered.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422: %s", answered.Code, answered.Body.String())
	}
	failure := jsonBody(t, answered)
	if failure["code"] != core.ChoiceUnavailableCode {
		t.Fatalf("code = %v, want %s", failure["code"], core.ChoiceUnavailableCode)
	}
	if message, _ := failure["error"].(string); !strings.Contains(message, "fake-model") {
		t.Fatalf("error = %v", failure["error"])
	}
}

// Hard-won: d91504f8: API-created container sessions had no CPU or memory limits.
//
// The daemon resolves the default when it admits the launch, so the API passes
// on only what the caller named, whatever default the snapshot shows.
func TestStartLeavesTheDefaultContainerSizeToTheDaemon(t *testing.T) {
	host := core.HostContainerSize{Cpus: 16, MemoryBytes: 64 << 30}
	app, server := apiApp(t, &FakeBackend{}, func(snapshot *ViewerSnapshot) {
		for i := range snapshot.Targets {
			if snapshot.Targets[i].ID != "podman" {
				continue
			}
			limits := host
			allocation := core.SessionResourceAllocation(core.SessionResourceAllocationContainer{Cpus: 12, MemoryBytes: 48 << 30})
			snapshot.Targets[i].ContainerHostLimits = &limits
			snapshot.Targets[i].DefaultResourceAllocation = &allocation
			return
		}
		panic("the sample snapshot has no podman target")
	})

	four, memory := uint64(4), uint64(24<<30)
	whole := core.SessionResourceAllocation(core.SessionResourceAllocationContainer{Cpus: four, MemoryBytes: memory})
	for index, entry := range []struct {
		fields     string
		allocation *core.SessionResourceAllocation
		override   core.ContainerSizeOverride
	}{
		{"", nil, core.ContainerSizeOverride{}},
		{`,"cpus":4`, nil, core.ContainerSizeOverride{Cpus: &four}},
		{fmt.Sprintf(`,"memory_bytes":%d`, memory), nil, core.ContainerSizeOverride{MemoryBytes: &memory}},
		{fmt.Sprintf(`,"cpus":4,"memory_bytes":%d`, memory), &whole, core.ContainerSizeOverride{}},
	} {
		response, request := startSessionAwaitingAction(t, app, server, startBody(entry.fields))
		action := requireNewAction(t, request)
		if !reflect.DeepEqual(action.ResourceAllocation, entry.allocation) || !reflect.DeepEqual(action.ContainerSizeOverride, entry.override) {
			t.Fatalf("%q: allocation = %v, override = %+v", entry.fields, action.ResourceAllocation, action.ContainerSizeOverride)
		}
		request.Reply.Send(acceptedSession(fmt.Sprintf("sized-%d", index)))
		if got := response.Await(t).Code; got != http.StatusCreated {
			t.Fatalf("%q: status = %d, want 201", entry.fields, got)
		}
	}

	// A named field that no size can satisfy is refused before anything is
	// created: over the host's totals, or under the minimum.
	for _, fields := range []string{fmt.Sprintf(`,"memory_bytes":%d`, host.MemoryBytes+1), `,"cpus":1`} {
		if refused := startRequest(app, startBody(fields)); refused.Code != http.StatusBadRequest {
			t.Fatalf("%q: status = %d, want 400: %s", fields, refused.Code, refused.Body.String())
		}
	}

	// A bare target has no container size to override.
	bare := startRequest(app, `{"profile_id":"codex-1","target_id":"raw","project_directory":"/repo","cpus":4}`)
	if bare.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", bare.Code, bare.Body.String())
	}
	if body := startBodyText(t, bare); !strings.Contains(body, "not a container target") {
		t.Fatalf("%s", body)
	}
	if !noAction(server.actions) {
		t.Fatal("no refused start reaches the controller")
	}
}

// Launch finding R2-4: `mj workspaces create default` answered `500
// Internal Server Error` with a sentence about sessions made before a
// workspace was required. The name is the caller's mistake, so it is refused
// as other unusable names are, in words a new user can act on.
// Hard-won: 26ae8304: a reserved workspace name returned 500 for caller error.
func TestTheReservedWorkspaceNameIsRefusedAsTheCallersMistake(t *testing.T) {
	backend := &FakeBackend{workspaces: fakeWorkspacesEmpty()}
	app, _ := apiApp(t, backend, nil)

	response := postJSON(app, "/api/v1/workspaces", apiBearer, `{"name":" Default "}`)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", response.Code, response.Body.String())
	}
	body := startBodyText(t, response)
	if !strings.Contains(body, `the workspace name \"default\" is reserved`) {
		t.Fatalf("%s", body)
	}
	// Launch finding R3-11: the refusal gave no reason. It says what the
	// name is kept for.
	if !strings.Contains(body, "sessions made before Mjolnir had workspaces") {
		t.Fatalf("%s", body)
	}
	if !strings.Contains(body, "choose another name") {
		t.Fatalf("%s", body)
	}
	if got := backend.workspaceStore().All(); len(got) != 0 {
		t.Fatalf("workspaces = %v, want none", got)
	}
}

// Hard-won: 5bf8e5cf: a client key could resurrect a session after failed close.
func TestStartRejectsARequestThatStillSendsAnIdempotencyKey(t *testing.T) {
	backend := &FakeBackend{}
	app, server := apiApp(t, backend, nil)

	response := startRequest(app, startBody(`,"idempotency_key":"key-1"`))
	if response.Code != http.StatusUnprocessableEntity {
		t.Fatalf("the field is gone, so the body no longer parses: status = %d: %s", response.Code, response.Body.String())
	}
	if !strings.Contains(response.Body.String(), "idempotency_key") {
		t.Fatalf("the refusal must name the field it did not expect: %s", response.Body.String())
	}
	if !noAction(server.actions) {
		t.Fatal("a request that does not parse must not reach the controller")
	}
	if got := backend.followups.Len(); got != 0 {
		t.Fatalf("%d followups", got)
	}
}

// Integration: a start from a project directory on a container target answers
// 400 when the directory is one the caller has to change, and 500 when the
// controller could not read it, so a client knows whose problem it is.
func TestDirectoryStartRefusesOnlyADirectoryTheCallerCanChange(t *testing.T) {
	root := t.TempDir()
	git := func(directory string, args ...string) {
		t.Helper()
		command := core.NewCommandSpec("git", args)
		command.Cwd = &directory
		result, err := core.ProcessExecutor{}.Execute(&command)
		if err != nil || result.Status != 0 {
			t.Fatalf("git %v: status %d: %v: %s", args, result.Status, err, result.Stderr)
		}
	}
	directory := func(name string, args ...[]string) string {
		path := filepath.Join(root, name)
		if err := os.Mkdir(path, 0o777); err != nil {
			t.Fatal(err)
		}
		for _, arguments := range args {
			git(path, arguments...)
		}
		return path
	}
	checkout := directory("checkout", []string{"init", "--quiet"}, []string{"remote", "add", "origin", "https://github.com/o/app.git"})
	app, server := apiApp(t, &FakeBackend{}, nil)
	startIn := func(language, project string) *httptest.ResponseRecorder {
		t.Helper()
		encoded, err := core.SerdeJSON(map[string]any{"profile_id": "codex-1", "target_id": "podman", "project_directory": project})
		if err != nil {
			t.Fatal(err)
		}
		headers := map[string]string{"Authorization": apiBearer["Authorization"], "Accept-Language": language}
		response := spawnRequest(func() *httptest.ResponseRecorder {
			return postJSON(app, "/api/v1/sessions", headers, string(encoded))
		})
		deadline := time.Now().Add(within)
		for !response.Finished() {
			if !noCall(server.bundles) {
				t.Fatalf("%s: a refused directory reached bundle creation", project)
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: the start did not answer", project)
			}
			time.Sleep(time.Millisecond)
		}
		return response.value
	}
	start := func(project string) *httptest.ResponseRecorder { return startIn("en", project) }
	for _, refused := range []struct{ name, directory string }{
		{"missing", filepath.Join(root, "missing")},
		{"plain folder", directory("plain")},
		{"no remote", directory("unpublished", []string{"init", "--quiet"})},
		{"local remote", directory("mirror", []string{"init", "--quiet"}, []string{"remote", "add", "origin", filepath.Join(root, "upstream.git")})},
		{"bare repository", directory("bare.git", []string{"init", "--quiet", "--bare"}, []string{"remote", "add", "origin", "https://github.com/o/bare.git"})},
		{"remote URL with a space", directory("spaced", []string{"init", "--quiet"}, []string{"remote", "add", "origin", "../upstream copy.git"})},
		{"empty remote URL", directory("emptied", []string{"init", "--quiet"}, []string{"config", "remote.origin.url", ""})},
		{"remote name with a space", directory("named", []string{"init", "--quiet"}, []string{"config", "remote.a b.url", "https://github.com/o/app.git"})},
	} {
		if response := start(refused.directory); response.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400: %s", refused.name, response.Code, response.Body.String())
		}
	}
	// The reason inside the refusal is worded for the reader too, and names
	// the directory as it was sent.
	for _, refused := range []struct{ name, directory, reason string }{
		{"missing", filepath.Join(root, "missing"), "n'existe pas"},
		{"plain folder", filepath.Join(root, "plain"), "n'est pas un dépôt Git"},
	} {
		response := startIn("fr", refused.directory)
		message, _ := jsonBody(t, response)["error"].(string)
		if response.Code != http.StatusBadRequest || !strings.Contains(message, refused.reason) || !strings.Contains(message, core.RustDebugString(refused.directory)) {
			t.Errorf("%s in French: status %d, error %q, want a 400 saying %q about the directory", refused.name, response.Code, message, refused.reason)
		}
		for _, english := range []string{"resolve project directory", "does not exist", "is not a Git repository"} {
			if strings.Contains(message, english) {
				t.Errorf("%s in French: error %q still holds %q", refused.name, message, english)
			}
		}
	}
	t.Setenv("PATH", t.TempDir())
	if response := start(checkout); response.Code != http.StatusInternalServerError || !strings.Contains(response.Body.String(), "git") {
		t.Errorf("without Git: status = %d, want 500 naming the cause: %s", response.Code, response.Body.String())
	}
}

// The API passes the sanitized remote with the directory for admission.
func TestIsolatedDirectoryStartUsesTheDiscoveredProjectAndReportsRemovedCredentials(t *testing.T) {
	repository := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		command := core.NewCommandSpec("git", args)
		command.Cwd = &repository
		result, err := core.ProcessExecutor{}.Execute(&command)
		if err != nil || result.Status != 0 {
			t.Fatalf("git %v: status %d: %v: %s", args, result.Status, err, result.Stderr)
		}
	}
	git("init", "--quiet")
	git("remote", "add", "upstream", "https://user:secret@gitlab.example/team/hel.git")
	git("remote", "set-url", "--push", "upstream", "https://gitlab.example/fork/hel.git")
	// Discovery reads only the remote's URL. A branch tracking another remote
	// would make a repository identity ask the network for the default branch;
	// Git may not reach any network here.
	git("config", "branch.topic.remote", "other")
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	app, server := apiApp(t, &FakeBackend{}, nil)
	body := map[string]any{
		"profile_id":        "codex-1",
		"target_id":         "podman",
		"project_directory": repository,
	}
	encoded, err := core.SerdeJSON(body)
	if err != nil {
		t.Fatal(err)
	}
	body["create_managed_worktree"] = true
	invalid, err := core.SerdeJSON(body)
	if err != nil {
		t.Fatal(err)
	}
	refused := spawnRequest(func() *httptest.ResponseRecorder { return startRequest(app, string(invalid)) })
	deadline := time.Now().Add(within)
	for !refused.Finished() {
		if !noCall(server.bundles) {
			t.Fatal("an invalid directory launch tried to save a project")
		}
		if time.Now().After(deadline) {
			t.Fatal("the invalid directory launch did not answer")
		}
		time.Sleep(time.Millisecond)
	}
	if got := refused.value.Code; got != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", got, refused.value.Body.String())
	}

	// The route hands its discovery fact to the create step, which words the
	// removal line among the create notices. The daemon puts the review
	// notice ahead of those, so the reply here has that order, and every line
	// is worded for the reader that asked.
	for _, language := range []string{"en", "es", "fr", "pt-BR"} {
		response := spawnRequest(func() *httptest.ResponseRecorder {
			headers := map[string]string{"Authorization": apiBearer["Authorization"], "Accept-Language": language}
			return postJSON(app, "/api/v1/sessions", headers, string(encoded))
		})
		forwarded := receiveAction(t, server.actions)
		action := requireNewAction(t, forwarded)
		if !action.GitURLCredentialsRemoved || action.DiscoveredSource != "https://gitlab.example/team/hel.git" {
			t.Fatalf("discovery = %q, removed = %v", action.DiscoveredSource, action.GitURLCredentialsRemoved)
		}
		if !action.DirectoryLaunch || action.BundleID != "" || action.ProjectDirectory == nil || *action.ProjectDirectory != repository {
			t.Fatal("discovery must forward the original directory without saving a bundle")
		}
		forwarded.Reply.Send(ActionOutcomeAccepted{ID: ptr("s1"), Notices: []l10n.Message{core.NoReviewersReviewOff(), core.GitURLCredentialsRemoved()}})
		answered := response.Await(t)
		if answered.Code != http.StatusCreated {
			t.Fatalf("%s: status = %d, want 201: %s", language, answered.Code, answered.Body.String())
		}
		reader := l10n.For(l10n.Language(language))
		removed := core.GitURLCredentialsRemoved().In(reader)
		if language != "en" && removed == core.GitURLCredentialsRemoved().English() {
			t.Errorf("%s: the removal line is not translated: %q", language, removed)
		}
		if got, want := jsonBody(t, answered)["notice"], core.NoReviewersReviewOff().In(reader)+"\n"+removed; got != want {
			t.Errorf("%s: notice = %q, want %q", language, got, want)
		}
	}
}

func TestStartWithoutIdentifiersUsesTheSavedDefault(t *testing.T) {
	path := filepath.Join(t.TempDir(), "go.json")
	saveGlobalDefault(t, path, "codex-1", "podman")
	app, server := apiAppWithPreferences(t, &FakeBackend{}, nil, path)

	response, request := startSessionAwaitingAction(t, app, server, `{"bundle_id":"hel"}`)
	action := requireNewAction(t, request)
	// The controller always receives two explicit identifiers, whatever the
	// caller left out: a session whose profile was implicit would be a session
	// nobody could explain afterwards.
	if action.ProfileID != "codex-1" {
		t.Fatalf("profile = %q, want codex-1", action.ProfileID)
	}
	if action.TargetID != "podman" {
		t.Fatalf("target = %q, want podman", action.TargetID)
	}
	request.Reply.Send(acceptedSession("session-2"))
	if got := response.Await(t).Code; got != http.StatusCreated {
		t.Fatalf("status = %d, want 201", got)
	}

	// The saved default names the bare target; an explicit request target
	// wins while only the omitted profile falls back to the same file.
	saveGlobalDefault(t, path, "codex-1", "raw")
	app, server = apiAppWithPreferences(t, &FakeBackend{}, nil, path)
	response, request = startSessionAwaitingAction(t, app, server, `{"target_id":"podman","bundle_id":"hel"}`)
	action = requireNewAction(t, request)
	if action.ProfileID != "codex-1" {
		t.Fatalf("the profile falls back: %q", action.ProfileID)
	}
	if action.TargetID != "podman" {
		t.Fatalf("the named target wins: %q", action.TargetID)
	}
	request.Reply.Send(acceptedSession("session-2"))
	if got := response.Await(t).Code; got != http.StatusCreated {
		t.Fatalf("status = %d, want 201", got)
	}
}

func TestStartExplainsASavedDefaultThatNamesAMissingProfile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "go.json")
	saveGlobalDefault(t, path, "gone", "podman")
	app, server := apiAppWithPreferences(t, &FakeBackend{}, nil, path)

	response := startRequest(app, `{"bundle_id":"hel"}`)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", response.Code, response.Body.String())
	}
	message := startErrorMessage(t, response)
	// The caller named nothing, so "unknown profile" alone would read as
	// though it had.
	if !strings.Contains(message, "saved default") {
		t.Fatalf("%s", message)
	}
	if !strings.Contains(message, "gone") {
		t.Fatalf("%s", message)
	}
	if !noAction(server.actions) {
		t.Fatal("a refused start reached the controller")
	}
}

func TestStartRejectsInvalidHarnessSelectors(t *testing.T) {
	app, _ := apiApp(t, &FakeBackend{}, nil)
	for _, body := range []string{
		`{"profile_id":"codex","harness":"claude","model":"opus"}`,
		`{"harness":"claude"}`,
		`{"harness":"claude","model":" "}`,
	} {
		response := startRequest(app, body)
		if response.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d: %s", body, response.Code, response.Body.String())
		}
	}
}

func TestSubagentOptionsRejectsUnknownHarness(t *testing.T) {
	app, _ := apiApp(t, &FakeBackend{}, nil)
	response := getWith(app, "/api/v1/subagent-options?harness=bogus", apiBearer)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("status %d: %s", response.Code, response.Body.String())
	}
}

func TestAggregateSubagentOptionsScopesHarness(t *testing.T) {
	if !inIsolatedStore(t, "TestAggregateSubagentOptionsScopesHarness") {
		return
	}
	writeConfig(t, core.ConfigPath(), fmt.Sprintf("version = %d\n[profiles.anti]\nkind = \"antigravity\"\nhome = %q\n[profiles.claude]\nkind = \"claude\"\nhome = %q\n", core.ConfigVersion, t.TempDir(), t.TempDir()))
	app, _ := apiApp(t, &FakeBackend{}, func(snapshot *ViewerSnapshot) {
		snapshot.Profiles = append(snapshot.Profiles, ViewerProfile{ID: "anti", HarnessKind: "antigravity"}, ViewerProfile{ID: "claude", HarnessKind: "claude"}, ViewerProfile{ID: "ghost", HarnessKind: "claude"})
	})
	response := getWith(app, "/api/v1/subagent-options?harness=antigravity&model=kimi-code%2Fk3", apiBearer)
	if response.Code != http.StatusOK {
		t.Fatalf("status %d: %s", response.Code, response.Body.String())
	}
	var options core.SubagentOptions
	if err := json.Unmarshal(response.Body.Bytes(), &options); err != nil {
		t.Fatal(err)
	}
	if len(options.Models) != 1 || options.Models[0].Harness != core.HarnessKindAntigravity || len(options.Efforts) != 1 || options.Efforts[0].Value != "high" {
		t.Fatalf("options = %+v", options)
	}
	response = getWith(app, "/api/v1/profiles/ghost/subagent-options?harness=antigravity", apiBearer)
	if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "unknown profile") {
		t.Fatalf("unknown profile: %d %s", response.Code, response.Body.String())
	}
}

func TestStartHarnessModelRoutesToMatchingProfile(t *testing.T) {
	codex := candidateOffering("codex-1", 80, "shared")
	anti := candidateOffering("anti", 80, "shared")
	anti.Harness = core.HarnessKindAntigravity
	backend := &FakeBackend{sessionModelCandidates: &accounts.SubagentCandidates{Offered: []accounts.SubagentCandidate{codex, anti}}}
	app, srv := apiApp(t, backend, func(snapshot *ViewerSnapshot) {
		snapshot.Profiles = append(snapshot.Profiles, ViewerProfile{ID: "anti", HarnessKind: "antigravity"})
	})
	response, request := startSessionAwaitingAction(t, app, srv, `{"bundle_id":"hel","target_id":"podman","harness":"antigravity","model":"shared"}`)
	action := requireNewAction(t, request)
	if action.ProfileID != "anti" || action.ExpectedHarness == nil || *action.ExpectedHarness != core.HarnessKindAntigravity {
		t.Fatalf("action = %+v", action)
	}
	request.Reply.Send(acceptedSession("session-anti"))
	if got := response.Await(t); got.Code != http.StatusCreated {
		t.Fatalf("status %d: %s", got.Code, got.Body.String())
	}
}

// A device's notifications are worded in the language its enrollment asked for,
// which is the request's: the subscription itself carries none.
func TestPushEnrollmentCarriesTheLanguageOfItsRequest(t *testing.T) {
	const subscription = `"subscription":{"endpoint":"https://push.example/1","keys":{"p256dh":"BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4","auth":"BTBZMqHH6r4Tts7J_aSIgg"},"expirationTime":null}`
	for _, body := range []string{
		`{"action":"push-subscribe",` + subscription + `}`,
		`{"action":"push-renew","old_endpoint":"https://push.example/0",` + subscription + `}`,
	} {
		app, server := apiApp(t, &FakeBackend{}, nil)
		headers := map[string]string{"Authorization": apiBearer["Authorization"], "Accept-Language": "pt-BR"}
		response := spawnRequest(func() *httptest.ResponseRecorder { return postJSON(app, "/api/v1/actions", headers, body) })
		request := receiveAction(t, server.actions)
		request.Reply.Send(ActionOutcomeAccepted{})
		if got := response.Await(t); got.Code >= 300 {
			t.Fatalf("%s: %d %s", body, got.Code, got.Body)
		}
		var language l10n.Language
		if action, ok := request.Action.(ControllerActionPushSubscribe); ok {
			language = action.Language
		} else if action, ok := request.Action.(ControllerActionPushRenew); ok {
			language = action.Language
		}
		if language != "pt-BR" {
			t.Errorf("%s: the action %+v has the language %q", body, request.Action, language)
		}
	}
}

func TestEmptyWorkspaceAdviceNamesInstance(t *testing.T) {
	t.Setenv("MJ_INSTANCE", "-work")
	backend := &FakeBackend{workspaces: fakeWorkspacesEmpty()}
	_, err := workspaceForNewSession(t.Context(), backend, &StartSessionRequest{}, "", "")
	if err == nil || !strings.Contains(err.Error(), "`mj --instance=-work workspaces create NAME`") {
		t.Fatalf("unexpected workspace error: %v", err)
	}
}

func TestStartCommandReplay(t *testing.T) {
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
	preferences := filepath.Join(t.TempDir(), "go.json")
	saveGlobalDefault(t, preferences, "codex-1", "raw")
	folder, err := core.Canonicalize(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	backend.workspaces = fakeWorkspacesOf(fakeWorkspaceRecord("one"), fakeWorkspaceRecord("two"))
	if err := core.GoPreferencesBindWorkspace(preferences, folder, "id-of-two"); err != nil {
		t.Fatal(err)
	}
	app, server := apiAppWithPreferences(t, backend, nil, preferences)
	body := fmt.Sprintf(`{"local_context":{"cwd":%q},"model":"gpt-6.6","command_id":"build.1","prompt":"do it"}`, folder)
	first, refused := startSessionAwaitingAction(t, app, server, body)
	refused.Reply.Send(ActionOutcomeRefused{Refusal: core.RefusalPrecondition("no quota")})
	if got := first.Await(t); got.Code != 409 {
		t.Fatalf("refusal: %d %s", got.Code, got.Body.String())
	}

	first, req := startSessionAwaitingAction(t, app, server, body)
	action := requireNewAction(t, req)
	if action.TargetID != "raw" || action.WorkspaceID != "id-of-two" || action.ProjectDirectory == nil || *action.ProjectDirectory != folder {
		t.Fatalf("inferred launch: %+v", action)
	}
	otherListener := serve(server.options)
	duplicate := spawnRequest(func() *httptest.ResponseRecorder { return startRequest(otherListener, body) })
	session := store.TestSession("winner", "hel")
	session.State = core.SessionStateProvisioning
	rows, err := store.EncodeStartupDeliveries(session.ID, action.StartupGroup, action.InitialStartup)
	if err != nil || len(rows) != 2 || action.StartupGroup == nil || action.CreateCommand == nil {
		t.Fatalf("registration: %+v %v", action, err)
	}
	prefs := store.NewSessionPreferences{CreateCommand: action.CreateCommand, Startup: rows}
	// A rejected write after inserting the command must release the ID.
	invalid := session
	invalid.LastProfile = ""
	if _, err := store.SaveNewSessionWithPreferences(&invalid, nil, prefs); err == nil {
		t.Fatal("invalid registration committed")
	}
	if _, err := store.SaveNewSessionWithPreferences(&session, nil, prefs); err != nil {
		t.Fatal(err)
	}
	// Simulate a dropped acknowledgement immediately after registration.
	req.Reply.Drop()
	if got := first.Await(t); got.Code != 503 {
		t.Fatalf("lost response: %d %s", got.Code, got.Body.String())
	}
	success := func(got *httptest.ResponseRecorder) {
		t.Helper()
		if got.Code != 201 || jsonBody(t, got)["session_id"] != "winner" || jsonBody(t, got)["turn_id"] != nil {
			t.Fatalf("replay: %d %s", got.Code, got.Body.String())
		}
	}
	success(duplicate.Await(t))
	success(startRequest(app, body))
	if !noAction(server.actions) || backend.followups.Len() != 0 {
		t.Fatal("replay dispatched another action or follow-up")
	}
	if err := writer.Shutdown(); err != nil {
		t.Fatal(err)
	}
	writer = store.InstallIsolatedTestWriter()
	// The profile that won the original draw is no longer available.
	backend.sessionModelCandidates = &accounts.SubagentCandidates{}
	saveGlobalDefault(t, preferences, "codex-1", "podman")
	backend.workspaces = fakeWorkspacesEmpty()
	if err := os.Remove(folder); err != nil {
		t.Fatal(err)
	}
	app, server = apiAppWithPreferences(t, backend, nil, preferences)
	success(startRequest(app, body))
	conflict := func(body, reason string) {
		t.Helper()
		got := startRequest(app, body)
		if got.Code != 409 || !strings.Contains(got.Body.String(), reason) {
			t.Fatalf("conflict: %d %s", got.Code, got.Body.String())
		}
	}
	conflict(strings.Replace(body, "{", `{"target_id":"raw",`, 1), "different request")
	conflict(strings.Replace(body, "{", `{"workspace_name":"two",`, 1), "different request")
	conflict(strings.Replace(body, "do it", "other", 1), "different request")
	if err := store.FailStartupGroup(session.ID, *action.StartupGroup, "configuration rejected"); err != nil {
		t.Fatal(err)
	}
	success(startRequest(app, body))
	steps, err := store.LoadLatestStartupGroup(session.ID)
	if err != nil || len(steps) != 2 || steps[1].Phase != "failed" || steps[1].CommandID != rows[1].CommandID {
		t.Fatalf("settled prompt: %+v %v", steps, err)
	}
	if err := store.DismissStartupGroup(session.ID, *action.StartupGroup); err != nil {
		t.Fatal(err)
	}
	success(startRequest(app, body))
	if steps, err := store.LoadLatestStartupGroup(session.ID); err != nil || len(steps) != 0 {
		t.Fatalf("dismissed prompt: %+v %v", steps, err)
	}
	if err := store.DeleteSession(session.ID); err != nil {
		t.Fatal(err)
	}
	conflict(body, "was destroyed")
	if !noAction(server.actions) || backend.followups.Len() != 0 {
		t.Fatal("replay revived startup")
	}
}

func TestStartLocalContextRespectsProjectAndTarget(t *testing.T) {
	dir := t.TempDir()
	project := "child"
	want := filepath.Join(dir, project)
	if err := os.Mkdir(want, 0700); err != nil {
		t.Fatal(err)
	}
	want, err := core.Canonicalize(want)
	if err != nil {
		t.Fatal(err)
	}
	request := StartSessionRequest{LocalContext: &LocalStartContext{Cwd: dir}, ProjectDirectory: &project}
	folder, err := request.resolveLocalFolder(&ViewerTarget{Kind: "local-bare", RequiresProjectDirectory: true})
	if err != nil || folder != want || *request.ProjectDirectory != want {
		t.Fatalf("local project = %q, want %q: %v", folder, want, err)
	}
	remote := `~\project`
	request.ProjectDirectory = &remote
	folder, err = request.resolveLocalFolder(&ViewerTarget{Kind: "ssh-bare", RequiresProjectDirectory: true})
	if err != nil || folder != "" || *request.ProjectDirectory != remote {
		t.Fatalf("remote project = %q: %v", *request.ProjectDirectory, err)
	}
	if runtime.GOOS != "windows" {
		return
	}

	// Both spellings exist. C:child uses the caller's directory on C:,
	// while \child starts at the root of that drive.
	drive := filepath.VolumeName(dir)
	relativeBase := strings.TrimLeft(strings.TrimPrefix(dir, drive), `\/`)
	rootChild := filepath.Join(dir, "target")
	shadowChild := filepath.Join(dir, relativeBase, "target")
	for _, child := range []string{rootChild, shadowChild} {
		if err := os.MkdirAll(child, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	local := &ViewerTarget{Kind: "local-bare", RequiresProjectDirectory: true}
	relative := relativeBase + `\target`
	for _, tc := range []struct{ raw, want string }{
		{strings.ToLower(drive) + relative, shadowChild},
		{`\` + relative, rootChild},
		{drive, dir},
	} {
		want, err := core.Canonicalize(tc.want)
		if err != nil {
			t.Fatal(err)
		}
		request.ProjectDirectory = &tc.raw
		if got, err := request.resolveLocalFolder(local); err != nil || got != want || *request.ProjectDirectory != want {
			t.Fatalf("project %q = %q, want %q: %v", tc.raw, got, want, err)
		}
	}
	other := "D:"
	if strings.EqualFold(drive, other) {
		other = "C:"
	}
	raw := other + relative
	request.ProjectDirectory = &raw
	if _, err := request.resolveLocalFolder(local); err == nil || !strings.Contains(err.Error(), "absolute client working directory") {
		t.Fatalf("mismatched drive %q: %v", raw, err)
	}
	if got, err := request.resolveLocalFolder(&ViewerTarget{Kind: "ssh-bare"}); err != nil || got != "" || *request.ProjectDirectory != other+relative {
		t.Fatalf("SSH project = %q: %v", *request.ProjectDirectory, err)
	}
}
