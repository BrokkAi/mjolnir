// Port of the session list and detail, resume, wiki and probe tests of
// mj-server/src/server/api/tests.rs.

package server

import (
	"context"
	"encoding/json"
	"errors"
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
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// Hard-won: c6ac3b7aa: new sync requests extended an already draining handoff.
func TestWikiSyncRequestIsRefusedDuringHandoffDrain(t *testing.T) {
	backend := &FakeBackend{}
	app, _ := apiApp(t, backend, nil)
	backend.gate().BeginDraining()
	response := request(app, http.MethodPost, "/api/v1/wiki/sync", apiBearer, "")
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503: %s", response.Code, response.Body.String())
	}
	if got := response.Header().Get(UpgradeHeader); got != "pending" {
		t.Fatalf("%s = %q, want pending", UpgradeHeader, got)
	}
	if got := jsonBody(t, response)["code"]; got != DaemonHandoffCode {
		t.Fatalf("code = %v, want %s", got, DaemonHandoffCode)
	}
}

// Hard-won: 18753da4d: backend corruption was retried forever as a shutdown503.
func TestWikiBackendFailuresAreNotRetryableShutdowns(t *testing.T) {
	app, _ := apiApp(t, &FakeBackend{}, nil)
	for _, c := range []struct{ method, path, expected string }{
		{
			"GET",
			"/api/v1/wiki/search?q=needle",
			"session history search failed: session history search is unavailable",
		},
		{
			"POST",
			"/api/v1/wiki/sync",
			"session history sync failed: session history sync is unavailable",
		},
		{
			"GET",
			"/api/v1/wiki/sync/watch?epoch=fixture&after=0",
			"session history sync watch failed: session history sync is unavailable",
		},
	} {
		response := request(app, c.method, c.path, apiBearer, "")
		if response.Code != http.StatusInternalServerError {
			t.Fatalf("%s: status = %d, want 500", c.path, response.Code)
		}
		if marked := response.Header().Values(UpgradeHeader); len(marked) != 0 {
			t.Fatalf("%s: %s = %v", c.path, UpgradeHeader, marked)
		}
		if got := jsonBody(t, response); !reflect.DeepEqual(got, map[string]any{"error": c.expected}) {
			t.Fatalf("%s: body = %v, want error %q", c.path, got, c.expected)
		}
	}
}

// Hard-won: 3c523cbdd: CLI callers could not retrieve cleanup warnings after Destroy removed the record.
func TestCleanupNoticesAreAuthenticatedAndReadableAfterSessionRemoval(t *testing.T) {
	app, _ := apiApp(t, &FakeBackend{}, func(snapshot *ViewerSnapshot) {
		snapshot.Sessions = ViewerSessions{}
		snapshot.Notices = []wiretypes.RuntimeNotice{
			{ID: 1, SessionID: "removed", Text: "Cleanup failed; resources may remain."},
			{ID: 2, SessionID: "other", Text: "Another session's notice"},
		}
	})
	const path = "/api/v1/sessions/removed/notices"
	if denied := getWith(app, path, nil); denied.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", denied.Code)
	}
	response := getWith(app, path, apiBearer)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", response.Code, response.Body.String())
	}
	var notices []wiretypes.RuntimeNotice
	if err := json.Unmarshal(response.Body.Bytes(), &notices); err != nil {
		t.Fatal(err)
	}
	if len(notices) != 1 {
		t.Fatalf("notices = %v, want one", notices)
	}
	if notices[0].SessionID != "removed" {
		t.Fatalf("session = %q", notices[0].SessionID)
	}
	if notices[0].Text != "Cleanup failed; resources may remain." {
		t.Fatalf("text = %q", notices[0].Text)
	}
}

func TestGuardianStatsHTTPContract(t *testing.T) {
	app, _ := apiApp(t, &FakeBackend{}, nil)
	if denied := getWith(app, "/api/v1/guardian/stats", nil); denied.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", denied.Code)
	}
	response := getWith(app, "/api/v1/guardian/stats", apiBearer)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", response.Code, response.Body.String())
	}
	var stats core.GuardianStatsResponse
	if err := json.Unmarshal(response.Body.Bytes(), &stats); err != nil {
		t.Fatal(err)
	}
	// Rust's default: the stats of nothing and an empty list of devices.
	want := core.GuardianStatsResponse{
		Stats:         core.GuardianStats{Providers: []core.GuardianProviderStats{}},
		AvailableGpus: []core.GuardianGpuDevice{},
	}
	if !reflect.DeepEqual(stats, want) {
		t.Fatalf("stats = %+v, want %+v", stats, want)
	}
}

// HTTP contract integration: optional All and encoded profile names must reach
// the same store query, with authentication and no caching on the report.
func TestUsageReportHTTPContractPreservesFiltersAndRequiresAuthentication(t *testing.T) {
	model := "gpt-6.1-terra"
	codex := "codex"
	consumed, covered, price := uint64(125), uint64(3600), uint32(200)
	cost := core.KnownCost(10_000_000_000)
	// Rust's `..Default::default()` of a report holds empty lists and maps.
	expected := core.SessionUsageReport{
		Hours:    []core.HourlyUsage{},
		Profiles: []string{},
		Sessions: []core.SessionUsageEstimate{},
		AgentUsage: []core.AgentUsageEstimate{{
			Role: core.UsageAgentRolePrimary,
			Models: []core.ModelUsageEstimate{{
				Model:           &model,
				Totals:          map[string]core.UsageCounterTotal{},
				UnreportedTurns: 2,
				CostUsdTicks:    cost,
			}},
			CostUsdTicks: cost,
		}},
		ProfileUsage: []core.ProfileUsageEstimate{{
			Profile:      &codex,
			CostUsdTicks: cost,
		}},
		QuotaUsage: []core.ProfileQuotaUsage{{
			Profile:             "codex",
			ConsumedBasisPoints: &consumed,
			CoveredSeconds:      &covered,
			Partial:             true,
			MonthlyPriceUsd:     &price,
		}},
		CostUsdTicks: cost,
	}
	backend := &FakeBackend{usageResult: expected}
	app, _ := apiApp(t, backend, nil)
	if denied := getWith(app, "/api/v1/usage/report", nil); denied.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", denied.Code)
	}
	for _, path := range []string{
		"/api/v1/usage/report",
		"/api/v1/usage/report?provider=OpenAI&profile=account%2Bapi&hour_start_ms=7200000&include_suspended=true",
		"/api/v1/usage/report?hour_start_ms=1&hour_starts_ms=7200001%2C0%2C7200001",
		"/api/v1/usage/report?hour_start_ms=7200000&hour_starts_ms=",
		// A client from before the hour graph still sends a period.
		"/api/v1/usage/report?period=daily",
	} {
		response := getWith(app, path, apiBearer)
		if response.Code != http.StatusOK {
			t.Fatalf("%s: status = %d: %s", path, response.Code, response.Body.String())
		}
		if got := response.Header().Get(APIVersionHeader); got != APIVersion {
			t.Fatalf("%s = %q, want %q", APIVersionHeader, got, APIVersion)
		}
		if got := response.Header().Get("Cache-Control"); got != "no-store" {
			t.Fatalf("cache-control = %q, want no-store", got)
		}
		bytes := response.Body.Bytes()
		var report core.SessionUsageReport
		if err := json.Unmarshal(bytes, &report); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(report, expected) {
			t.Fatalf("report = %+v, want %+v", report, expected)
		}
		// Responses from older daemons lack the additive role summary and the
		// additive unreported count on each model estimate.
		var legacy map[string]json.RawMessage
		if err := json.Unmarshal(bytes, &legacy); err != nil {
			t.Fatal(err)
		}
		var agentUsage []map[string]json.RawMessage
		if err := json.Unmarshal(legacy["agent_usage"], &agentUsage); err != nil {
			t.Fatal(err)
		}
		var models []map[string]json.RawMessage
		if err := json.Unmarshal(agentUsage[0]["models"], &models); err != nil {
			t.Fatal(err)
		}
		legacyModelMembers := models[0]
		delete(legacyModelMembers, "unreported_turns")
		legacyModelBytes, err := json.Marshal(legacyModelMembers)
		if err != nil {
			t.Fatal(err)
		}
		var legacyModel core.ModelUsageEstimate
		if err := json.Unmarshal(legacyModelBytes, &legacyModel); err != nil {
			t.Fatal(err)
		}
		if legacyModel.UnreportedTurns != 0 {
			t.Fatalf("unreported turns = %d, want 0", legacyModel.UnreportedTurns)
		}
		delete(legacy, "agent_usage")
		delete(legacy, "profile_usage")
		delete(legacy, "quota_usage")
		legacyBytes, err := json.Marshal(legacy)
		if err != nil {
			t.Fatal(err)
		}
		var legacyReport core.SessionUsageReport
		if err := json.Unmarshal(legacyBytes, &legacyReport); err != nil {
			t.Fatal(err)
		}
		if len(legacyReport.AgentUsage) != 0 || len(legacyReport.ProfileUsage) != 0 || len(legacyReport.QuotaUsage) != 0 {
			t.Fatalf("legacy report = %+v", legacyReport)
		}
		if legacyReport.CostUsdTicks != report.CostUsdTicks {
			t.Fatalf("legacy cost = %+v, want %+v", legacyReport.CostUsdTicks, report.CostUsdTicks)
		}
	}
	want := []core.SessionUsageQuery{
		{},
		{
			Provider:         ptr("OpenAI"),
			Profile:          ptr("account+api"),
			HourStartMs:      ptr(int64(7_200_000)),
			IncludeSuspended: true,
		},
		{
			HourStartMs:  ptr(int64(1)),
			HourStartsMs: ptr(core.NewUsageHours(0, 7_200_001)),
		},
		{
			HourStartMs:  ptr(int64(7_200_000)),
			HourStartsMs: ptr(core.NewUsageHours()),
		},
		{},
	}
	if got := backend.usageQueries.All(); !reflect.DeepEqual(got, want) {
		t.Fatalf("usage queries = %+v, want %+v", got, want)
	}
}

func TestSessionListFilterDefaultsToAllForOldClientsAndSupportsTopLevelOnly(t *testing.T) {
	app, server := apiApp(t, &FakeBackend{}, nil)
	current := server.snapshotTx.Borrow()
	child := *firstSession(&current)
	child.ID = "managed-child"
	child.Title = "child"
	child.isSubagentSession = true
	server.snapshotTx.SendModify(func(snapshot *ViewerSnapshot) { snapshot.Sessions.Push(child) })

	listed := func(uri string) []any {
		t.Helper()
		response := getWith(app, uri, apiBearer)
		if response.Code != http.StatusOK {
			t.Fatalf("%s: status = %d, want 200: %s", uri, response.Code, response.Body.String())
		}
		return jsonBody(t, response)["sessions"].([]any)
	}

	if got := len(listed("/api/v1/sessions")); got != 2 {
		t.Fatalf("historical list has %d sessions, want 2", got)
	}

	sessions := listed("/api/v1/sessions?all=false")
	if len(sessions) != 1 {
		t.Fatalf("top-level list has %d sessions, want 1", len(sessions))
	}
	if sessions[0].(map[string]any)["id"] == "managed-child" {
		t.Fatal("the top-level list holds the managed child")
	}

	if got := len(listed("/api/v1/sessions?all=true")); got != 2 {
		t.Fatalf("full list has %d sessions, want 2", got)
	}
}

func TestLiveSyncSessionDetailReportsPublishedTime(t *testing.T) {
	published := "2026-12-03T20:00:00Z"
	app, _ := apiApp(t, &FakeBackend{liveCheckpointPublishedAt: &published}, nil)
	response := getWith(app, "/api/v1/sessions/session-1", apiBearer)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", response.Code, response.Body.String())
	}
	detail := jsonBody(t, response)
	if got := detail["live_checkpoint_published_at"]; got != "2026-12-03T20:00:00Z" {
		t.Fatalf("live_checkpoint_published_at = %v", got)
	}
}

// sessionsConfigOption is the option of a session detail that has this key.
func sessionsConfigOption(t *testing.T, options []any, key string) map[string]any {
	t.Helper()
	for _, option := range options {
		if option.(map[string]any)["key"] == key {
			return option.(map[string]any)
		}
	}
	t.Fatalf("no option %s in %v", key, options)
	return nil
}

// Hard-won: d01553c0: successful configuration changes disappeared while the session snapshot lagged.
func TestSessionDetailKeepsTheSetterConfigurationWhileTheSnapshotLags(t *testing.T) {
	view := liveView(t, "flash", []string{"max", "high"})
	backend := &FakeBackend{liveView: &view}
	app, _ := apiApp(t, backend, func(snapshot *ViewerSnapshot) {
		session := firstSession(snapshot)
		session.Capabilities.SetConfig = true
		lagging := liveView(t, "slow", []string{"high"})
		session.ConfigOptions = SessionConfigView(core.HarnessKindCodex, lagging.Snapshot.Operational.Get())
	})

	response := request(app, http.MethodPatch, "/api/v1/sessions/session-1/config", promptHeaders(), `{"key":"effort","value":"max"}`)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", response.Code, response.Body.String())
	}
	applied := jsonBody(t, response)

	response = getWith(app, "/api/v1/sessions/session-1", apiBearer)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", response.Code, response.Body.String())
	}
	detail := jsonBody(t, response)
	options := detail["config_options"].([]any)
	for _, c := range []struct{ key, current string }{{"model", "flash"}, {"effort", "max"}} {
		if got := sessionsConfigOption(t, options, c.key)["current"]; got != c.current {
			t.Fatalf("%s = %v, want %s", c.key, got, c.current)
		}
	}
	if !reflect.DeepEqual(detail["config_options"], applied["config_options"]) {
		t.Fatalf("detail options %v differ from the applied %v", detail["config_options"], applied["config_options"])
	}
}

// Hard-won: #1209: session detail hid provisioning progress and stale readiness when the worker went offline.
func TestSessionDetailReportsLifecycleAndDisconnectedWorker(t *testing.T) {
	view := liveView(t, "flash", []string{"high", "max"})
	view.Connected = false
	view.Error = &wiretypes.ViewError{
		Kind:    wiretypes.ViewErrorKindUnreachable,
		Message: "connection refused at /private/worker.sock",
	}
	backend := &FakeBackend{liveView: &view}
	app, server := apiApp(t, backend, func(snapshot *ViewerSnapshot) {
		session := firstSession(snapshot)
		session.RelayState = ptr(RelayStateConnecting)
		session.Operation = &ViewerOperation{
			ID:                    "create-1",
			SessionID:             session.ID,
			Kind:                  ViewerOperationKindCreate,
			StartedAtEpochSeconds: 100,
			Stages: []ViewerOperationStage{{
				Label:                 "Sync",
				StartedAtEpochSeconds: 110,
			}},
			Notice:      ptr("sync failed at /private/worker.sock"),
			Cancellable: true,
		}
	})
	get := func(path string) *httptest.ResponseRecorder { return getWith(app, path, apiBearer) }
	const path = "/api/v1/sessions/session-1"
	response := get(path)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", response.Code, response.Body.String())
	}
	detail := jsonBody(t, response)
	if got := detail["relay"]; !reflect.DeepEqual(got, map[string]any{"state": "connecting"}) {
		t.Fatalf("relay = %v", got)
	}
	operation := detail["operation"].(map[string]any)
	if operation["kind"] != "create" {
		t.Fatalf("operation kind = %v", operation["kind"])
	}
	if operation["started_at_epoch_seconds"] != float64(100) {
		t.Fatalf("operation started at %v", operation["started_at_epoch_seconds"])
	}
	wantStages := []any{map[string]any{"label": "Sync", "started_at_epoch_seconds": float64(110)}}
	if !reflect.DeepEqual(operation["stages"], wantStages) {
		t.Fatalf("stages = %v, want %v", operation["stages"], wantStages)
	}
	if _, present := operation["notice"]; present {
		t.Fatalf("the operation publishes its notice: %v", operation)
	}

	server.snapshotTx.SendModify(func(snapshot *ViewerSnapshot) {
		session := firstSession(snapshot)
		session.Operation = nil
		session.RelayState = ptr(RelayStateUnreachable)
		session.IsIdle = false
		since := int64(120_000)
		state := core.WhileDisconnected(core.MaterializedExecutionStateIdle{}, &since)
		session.ActivityState = &state
		session.Capabilities.SetConfig = true
	})
	response = get(path)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", response.Code, response.Body.String())
	}
	detail = jsonBody(t, response)
	if got := detail["relay"]; !reflect.DeepEqual(got, map[string]any{"state": "unreachable"}) {
		t.Fatalf("relay = %v", got)
	}
	if _, present := detail["operation"]; present {
		t.Fatalf("operation = %v", detail["operation"])
	}
	if detail["is_idle"] != false {
		t.Fatalf("is_idle = %v", detail["is_idle"])
	}
	if detail["chat_phase"] != "idle" {
		t.Fatalf("chat_phase = %v", detail["chat_phase"])
	}
	if got := detail["activity_state"].(map[string]any)["state"]; got != "unknown" {
		t.Fatalf("activity state = %v", got)
	}
	if !slices.ContainsFunc(detail["config_options"].([]any), func(option any) bool {
		member := option.(map[string]any)
		return member["key"] == "effort" && member["current"] == "high"
	}) {
		t.Fatalf("config_options = %v", detail["config_options"])
	}
	list := jsonBody(t, get("/api/v1/sessions"))
	if _, present := list["sessions"].([]any)[0].(map[string]any)["relay"]; present {
		t.Fatalf("the list publishes relay: %v", list["sessions"])
	}

	response = request(app, http.MethodPatch, "/api/v1/sessions/session-1/config", promptHeaders(), `{"key":"effort","value":"max"}`)
	if response.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409: %s", response.Code, response.Body.String())
	}
	body := jsonBody(t, response)
	if !strings.Contains(body["error"].(string), "configuration connection failed") {
		t.Fatalf("error = %v", body["error"])
	}
}

// A model change replaces the effort catalogue at once, while the controller
// snapshot still carries the previous model's choices for a while. Validating
// the next change against the snapshot refused an effort the session does
// offer (#1091).
// Hard-won: 410836fe: a valid effort was rejected using stale choices after a model change.
func TestAnEffortTheLiveSessionOffersIsAcceptedWhileTheSnapshotStillLags(t *testing.T) {
	view := liveView(t, "flash", []string{"low", "high", "max"})
	backend := &FakeBackend{liveView: &view}
	app, _ := apiApp(t, backend, func(snapshot *ViewerSnapshot) {
		session := firstSession(snapshot)
		session.Capabilities.SetConfig = true
		// What the previous model offered, which is all the snapshot knows.
		choices := []ViewerConfigChoice{}
		for _, value := range []string{"low", "high"} {
			choices = append(choices, ViewerConfigChoice{Value: value, Name: value})
		}
		session.ConfigOptions = []ViewerConfigOption{{
			Key:     "effort",
			Label:   "effort",
			Current: ptr("low"),
			Choices: choices,
		}}
	})

	response := request(app, http.MethodPatch, "/api/v1/sessions/session-1/config", promptHeaders(), `{"key":"effort","value":"max"}`)
	if response.Code != http.StatusOK {
		t.Fatalf("the value the model just selected offers must not be refused: status = %d: %s", response.Code, response.Body.String())
	}
	body := jsonBody(t, response)
	options, ok := body["config_options"].([]any)
	if !ok {
		t.Fatalf("the answer lists the session's options: %v", body)
	}
	effort := sessionsConfigOption(t, options, "effort")
	var values []string
	for _, choice := range effort["choices"].([]any) {
		values = append(values, choice.(map[string]any)["value"].(string))
	}
	if want := []string{"low", "high", "max"}; !slices.Equal(values, want) {
		t.Fatalf("the answer reports the live choices, not the snapshot's: %v, want %v", values, want)
	}

	// Neither list offers this one, so the refusal stands.
	response = request(app, http.MethodPatch, "/api/v1/sessions/session-1/config", promptHeaders(), `{"key":"effort","value":"extreme"}`)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", response.Code, response.Body.String())
	}
}

func TestEitherTheBearerTokenOrTheViewerCookieListsSessions(t *testing.T) {
	app, _ := apiApp(t, &FakeBackend{}, nil)
	cookie := loginCookie(t, app)

	for _, headers := range []map[string]string{apiBearer, {"Cookie": cookie}} {
		response := getWith(app, "/api/v1/sessions", headers)
		if response.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200: %s", response.Code, response.Body.String())
		}
		if got := response.Header().Get(APIVersionHeader); got != APIVersion {
			t.Fatalf("%s = %q, want %q", APIVersionHeader, got, APIVersion)
		}
		body := jsonBody(t, response)
		if got := body["sessions"].([]any)[0].(map[string]any)["id"]; got != "session-1" {
			t.Fatalf("first session = %v", got)
		}
	}
}

func TestOneSessionIsReadableByIDAndAnUnknownOneIsNotFound(t *testing.T) {
	app, _ := apiApp(t, &FakeBackend{}, nil)

	response := getWith(app, "/api/v1/sessions/session-1", apiBearer)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", response.Code, response.Body.String())
	}
	if got := jsonBody(t, response)["id"]; got != "session-1" {
		t.Fatalf("id = %v", got)
	}

	response = getWith(app, "/api/v1/sessions/session-9", apiBearer)
	if response.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", response.Code)
	}
}

// backendHoldingTheSessionWorkspace is `backend_holding_the_session_workspace`:
// a backend whose store holds the fixture session's workspace, which is where
// a resume of that session must find it.
func backendHoldingTheSessionWorkspace() *FakeBackend {
	workspace := fakeWorkspaceRecord("default")
	workspace.ID = "default"
	return &FakeBackend{workspaces: fakeWorkspacesOf(workspace)}
}

// makeStopped is `make_stopped`: the fixture session looks the way `mj suspend`
// leaves one: suspended, with resume as the thing it can do next.
func makeStopped(snapshot *ViewerSnapshot) {
	session := firstSession(snapshot)
	session.State = "stopped"
	session.Lifecycle = sessionruntime.ViewerLifecycleCategorySuspended
	session.HasCheckpoint = true
	session.ResumeSource = true
	session.Capabilities.Resume = true
	session.Capabilities.Prompt = false
	session.IncompatibleResumeTargets = []string{}
	session.CompatibleResumeTargets = []string{"podman", "raw"}
}

// sessionsFailedMove is the recovery of a failed Move that retains the session's
// environment and its checkpoint (the literal both resume tests spell out).
func sessionsFailedMove() *sessiontypes.ViewerMoveRecovery {
	return &sessiontypes.ViewerMoveRecovery{
		FailureNotice: nil,

		OracleChoice:                  nil,
		OperationID:                   "move-a",
		SourceProfileID:               "destination",
		SourceTargetTemplateID:        "destination",
		DestinationProfileID:          "fake",
		DestinationTargetTemplateID:   "localhost",
		Phase:                         "failed",
		Queue:                         "discard",
		ClearResourceAllocation:       false,
		SourceAdditionalMounts:        []core.AdditionalMount{},
		SourceResourceAllocation:      nil,
		DestinationAdditionalMounts:   []core.AdditionalMount{},
		DestinationResourceAllocation: nil,
		CheckpointRetained:            true,
		EnvironmentRetained:           true,
		DestinationReady:              false,
		QueueAdmissionStarted:         false,
		QueueAdmissionFinished:        false,
	}
}

// Hard-won: 94d7 resume: an intact failed environment needs no checkpoint to repair.
func TestResumeResponseWaitsUntilAStaleStoppedSnapshotShowsTheOperation(t *testing.T) {
	for _, source := range []string{"checkpoint", "retained environment", "failed launch"} {
		app, server := apiApp(t, backendHoldingTheSessionWorkspace(), func(snapshot *ViewerSnapshot) {
			makeStopped(snapshot)
			switch source {
			case "retained environment":
				session := firstSession(snapshot)
				session.State = "error"
				session.Lifecycle = sessionruntime.ViewerLifecycleCategoryFailed
				session.HasCheckpoint = false
				session.ResumeSource = true
			case "failed launch":
				config, state := sampleConfigState()
				record := state.Sessions.GetMut("session-1")
				record.State = core.SessionStateError
				record.NativeSessionID = nil
				record.LastError = ptr("worker bootstrap failed")
				*snapshot = ViewerSnapshotFromConfigState(&config, &state, 1)
				if !firstSession(snapshot).FailedLaunchRetry {
					t.Fatal("the failed launch is not retryable")
				}
			}
		})
		response := startViewerRequest(app, http.MethodPost, "/api/v1/sessions/session-1/resume", apiBearer, "")

		action := receiveAction(t, server.actions)
		if _, ok := action.Action.(ControllerActionResume); !ok {
			t.Fatalf("%s: action = %#v, want a resume", source, action.Action)
		}
		action.Reply.Send(AcceptedOutcome())
		time.Sleep(100 * time.Millisecond)
		if !noValue(response) {
			t.Fatalf("%s: the accepted resume must not answer while the snapshot still says suspended", source)
		}

		server.snapshotTx.SendModify(func(snapshot *ViewerSnapshot) {
			session := firstSession(snapshot)
			kind := ViewerOperationKindResume
			if source == "failed launch" {
				kind = ViewerOperationKindCreate
			}
			session.Operation = &ViewerOperation{
				ID:                    "resume-op",
				SessionID:             session.ID,
				Kind:                  kind,
				StartedAtEpochSeconds: 1,
				Cancellable:           true,
			}
		})
		recorded := promptResponseWithin(t, response, 2*time.Second, source+": operation publication releases the waiting response")
		if recorded.Code != http.StatusAccepted {
			t.Fatalf("%s: status = %d, want 202: %s", source, recorded.Code, recorded.Body.String())
		}
		body := jsonBody(t, recorded)
		for key, want := range map[string]string{
			"session_id":   "session-1",
			"workspace_id": "default",
			"profile_id":   "codex-1",
			"target_id":    "podman",
		} {
			if body[key] != want {
				t.Fatalf("%s: %s = %v, want %s", source, key, body[key], want)
			}
		}
	}
}

func TestResumeDefersRunningAndFailedSessionsToDaemon(t *testing.T) {
	for _, state := range []string{"running", "disconnected", "error"} {
		app, server := apiAppWithWorkerCheck(t, backendHoldingTheSessionWorkspace(), func(snapshot *ViewerSnapshot) {
			session := firstSession(snapshot)
			session.State = state
			session.Capabilities.Resume = false
			if state == "error" {
				session.Lifecycle = sessionruntime.ViewerLifecycleCategoryFailed
				session.MoveRecovery = sessionsFailedMove()
			}
		}, "", func(target, _ string) error {
			t.Errorf("server checked worker on %s before the daemon chose how to resume", target)
			return nil
		})
		response := startViewerRequest(app, http.MethodPost, "/api/v1/sessions/session-1/resume", apiBearer, "")
		action := receiveAction(t, server.actions)
		if _, ok := action.Action.(ControllerActionResume); !ok {
			t.Fatalf("%s: action = %#v, want a resume", state, action.Action)
		}
		server.snapshotTx.SendModify(func(snapshot *ViewerSnapshot) {
			firstSession(snapshot).Lifecycle = sessionruntime.ViewerLifecycleCategoryLive
		})
		action.Reply.Send(AcceptedOutcome())
		if got := awaitResponse(t, response).Code; got != http.StatusAccepted {
			t.Fatalf("%s: status = %d, want 202", state, got)
		}
	}
}

// `close` is gone (2e3077d9). A resume refused because the session is
// suspending says what to wait for, in the words the CLI uses now.
// Hard-won: f8f641a2: suspend-then-resume refusal still advised users to use removed close.
func TestAResumeRefusalNamesWhatToWaitForInCurrentWords(t *testing.T) {
	snapshot := sampleSnapshot()
	session := *firstSession(&snapshot)
	session.Lifecycle = sessionruntime.ViewerLifecycleCategorySuspending
	refusal := sessionsResumeRefusal(&session)
	if !strings.Contains(refusal, "wait until it is suspended") {
		t.Fatalf("refusal = %s", refusal)
	}
	if strings.Contains(refusal, "close") {
		t.Fatalf("refusal = %s", refusal)
	}
}

// W-2: a failed Move that holds the session's environment withdraws
// Resume, and the refusal says why and what to do instead, rather than
// claiming an operation is running.
// Hard-won: ae5e37e5: a failed Move with a retained environment was mistaken for a running operation.
func TestAResumeRefusedForAMoveHeldEnvironmentNamesTheMove(t *testing.T) {
	snapshot := sampleSnapshot()
	session := *firstSession(&snapshot)
	session.Lifecycle = sessionruntime.ViewerLifecycleCategoryFailed
	session.MoveRecovery = sessionsFailedMove()
	refusal := sessionsResumeRefusal(&session)
	if !strings.Contains(refusal, "retry the Move to fake / localhost") {
		t.Fatalf("refusal = %s", refusal)
	}
	if strings.Contains(refusal, "operation running") {
		t.Fatalf("refusal = %s", refusal)
	}
	session.MoveRecovery.CheckpointRetained = false
	refusal = sessionsResumeRefusal(&session)
	if !strings.Contains(refusal, "destroy the session") {
		t.Fatalf("refusal = %s", refusal)
	}
	if strings.Contains(refusal, "retry the Move") {
		t.Fatalf("refusal = %s", refusal)
	}
}

// Launch finding R6-1: `mj resume` on a session with no checkpoint was
// accepted, and the daemon's resume then failed with "session has no
// checkpoint" where the caller never saw it. The API now refuses it at once,
// with that reason, the way it refuses every other resume that cannot work.
// Hard-won: 78245c3a: resume without a checkpoint was accepted and then failed silently.
func TestResumingAFailedSessionWithoutACheckpointIsRefusedAtOnce(t *testing.T) {
	t.Setenv(core.InstanceEnv, "")
	for _, priorUse := range []string{"native session", "archived", "sub-agent"} {
		app, server := apiApp(t, backendHoldingTheSessionWorkspace(), func(snapshot *ViewerSnapshot) {
			config, state := sampleConfigState()
			record := state.Sessions.GetMut("session-1")
			record.State = core.SessionStateError
			record.LastError = ptr("worker bootstrap failed: operation cancelled")
			if priorUse != "native session" {
				record.NativeSessionID = nil
			}
			record.Archived = priorUse == "archived"
			if priorUse == "sub-agent" {
				parent := *record
				parent.ID = "parent"
				state.EnvironmentOwners.Insert(parent.ID, parent.ID)
				state.EnvironmentOwners.Insert("session-1", parent.ID)
				state.Sessions.Insert(parent.ID, parent)
				state.Subagents.Insert("session-1", core.SubagentMetadata{
					Kind:             core.SubagentKindWorker,
					ChildSessionID:   "session-1",
					ParentSessionID:  "parent",
					TaskName:         "child",
					ProfileID:        "codex-1",
					Model:            nil,
					Effort:           nil,
					WorkingDirectory: "/tmp/project",
					RequestKey:       "launch-child",
					CreatedAt:        "now",
					NoticedTurn:      nil,
					ReportedFinish:   nil,
					HandbackTool:     false,
					Orchestrator:     false,
				})
			}
			*snapshot = ViewerSnapshotFromConfigState(&config, &state, 1)
		})
		done := startViewerRequest(app, http.MethodPost, "/api/v1/sessions/session-1/resume", apiBearer, "")
		response := promptResponseWithin(t, done, 5*time.Second, priorUse+": the resume was admitted instead of refused")

		if response.Code != http.StatusConflict {
			t.Fatalf("%s: status = %d, want 409: %s", priorUse, response.Code, response.Body.String())
		}
		message := jsonBody(t, response)["error"].(string)
		if !strings.Contains(message, "session has no checkpoint") {
			t.Fatalf("%s: %s", priorUse, message)
		}
		if !strings.Contains(message, "mj destroy --session session-1") {
			t.Fatalf("%s: %s", priorUse, message)
		}
		if !noAction(server.actions) {
			t.Fatalf("%s: a resume reaches the daemon", priorUse)
		}
	}
}

// A stopped sub-agent that works in its parent's checkout can still hold a
// recovery copy (an archive from before 2.61.0). Resume never restores it, so
// the route refuses it at once in Resume's own words; saying it has no
// checkpoint would be false.
func TestResumingABorrowedSubagentWithARecoveryCopyIsRefusedInResumesWords(t *testing.T) {
	app, server := apiApp(t, backendHoldingTheSessionWorkspace(), func(snapshot *ViewerSnapshot) {
		config, state := sampleConfigState()
		record := state.Sessions.GetMut("session-1")
		parent := *record
		parent.ID = "parent"
		record.State = core.SessionStateStopped
		record.Target = nil
		record.Checkpoint = &core.CheckpointMetadata{}
		state.Sessions.Insert(parent.ID, parent)
		state.EnvironmentOwners.Insert(parent.ID, parent.ID)
		state.EnvironmentOwners.Insert("session-1", parent.ID)
		state.Subagents.Insert("session-1", core.SubagentMetadata{
			Kind:            core.SubagentKindWorker,
			ChildSessionID:  "session-1",
			ParentSessionID: "parent",
			TaskName:        "child",
			ProfileID:       "codex-1",
			RequestKey:      "launch-child",
			CreatedAt:       "now",
		})
		*snapshot = ViewerSnapshotFromConfigState(&config, &state, 1)
	})
	done := startViewerRequest(app, http.MethodPost, "/api/v1/sessions/session-1/resume", apiBearer, "")
	response := promptResponseWithin(t, done, 5*time.Second, "the resume was admitted instead of refused")
	if response.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409: %s", response.Code, response.Body.String())
	}
	if message := jsonBody(t, response)["error"].(string); message != core.BorrowedRecoveryRefusal().Message() {
		t.Fatalf("error = %q", message)
	}
	if !noAction(server.actions) {
		t.Fatal("a resume reaches the daemon")
	}
}

// Launch finding R6-1: the published session says whether its record holds
// a checkpoint, which is what the resume route and the prompt refusal read.
func TestAPublishedSessionSaysWhetherItHasACheckpoint(t *testing.T) {
	config, state := sampleConfigState()
	record := state.Sessions.GetMut("session-1")
	record.State = core.SessionStateError
	if record.Checkpoint != nil {
		t.Fatal("the sample session has a checkpoint")
	}
	snapshot := ViewerSnapshotFromConfigState(&config, &state, 1)
	if firstSession(&snapshot).HasCheckpoint {
		t.Fatal("a session with no checkpoint reports one")
	}

	state.Sessions.GetMut("session-1").PublishedMirrorAtMs = ptr(int64(1_700_000_000_000))
	snapshot = ViewerSnapshotFromConfigState(&config, &state, 1)
	if !firstSession(&snapshot).HasCheckpoint {
		t.Fatal("a published mirror is a checkpoint")
	}
	state.Sessions.GetMut("session-1").PublishedMirrorAtMs = nil

	state.Sessions.GetMut("session-1").Checkpoint = &core.CheckpointMetadata{
		ArchivePath:   "/private/archive.hel.zip",
		Sha256:        strings.Repeat("a", 64),
		CreatedAt:     "now",
		EventFrontier: 3,
	}
	snapshot = ViewerSnapshotFromConfigState(&config, &state, 1)
	if !firstSession(&snapshot).HasCheckpoint {
		t.Fatal("a recorded checkpoint is not reported")
	}
	published, err := json.Marshal(firstSession(&snapshot))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(published), "/private/archive.hel.zip") {
		t.Fatalf("the archive path is published: %s", published)
	}
}

func TestResumingAnUnknownSessionIsNotFound(t *testing.T) {
	app, _ := apiApp(t, backendHoldingTheSessionWorkspace(), makeStopped)
	response := request(app, http.MethodPost, "/api/v1/sessions/session-404/resume", apiBearer, "")
	if response.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404: %s", response.Code, response.Body.String())
	}
}

func TestCheckoutProbeRoutesValidateTheIDAndReturnTypedStatus(t *testing.T) {
	app, _ := apiApp(t, &FakeBackend{}, nil)
	for _, probe := range []struct{ route, field string }{{"working-context", "cwd"}, {"git-status", "checkout"}} {
		for _, c := range []struct {
			id     string
			status int
		}{
			{"session-1", http.StatusOK},
			{"missing", http.StatusNotFound},
			{"invalid%20id", http.StatusBadRequest},
		} {
			response := getWith(app, "/api/v1/sessions/"+c.id+"/"+probe.route, apiBearer)
			if response.Code != c.status {
				t.Fatalf("%s/%s: status = %d, want %d: %s", c.id, probe.route, response.Code, c.status, response.Body.String())
			}
			if c.status == http.StatusOK {
				body := jsonBody(t, response)
				if body[probe.field] != "/remote/project" {
					t.Fatalf("%s = %v", probe.field, body[probe.field])
				}
				if body["branch"] != "detached HEAD" {
					t.Fatalf("branch = %v", body["branch"])
				}
			}
		}
	}
}

func TestWikiRestorePreservesLegacyResponseAndReturnsOptedInRegistration(t *testing.T) {
	backend := &FakeBackend{}
	server := apiOptionsWithClientState(t, backend, nil, absentPreferencesPath(t), nil)
	server.options.SetLoopbackToken("restore-test-token")
	app := serve(server.options)
	headers := map[string]string{
		"Authorization": "Bearer restore-test-token",
		"Content-Type":  "application/json",
	}
	restore := func(body string) *httptest.ResponseRecorder {
		return request(app, http.MethodPost, "/api/v1/wiki/sessions/archive%2Fsession/restore", headers, body)
	}
	legacy := restore(`{"profile_id":"codex-1","target_id":"raw"}`)
	if legacy.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201: %s", legacy.Code, legacy.Body.String())
	}
	if got := jsonBody(t, legacy); !reflect.DeepEqual(got, map[string]any{"session_id": "session-1"}) {
		t.Fatalf("body = %v", got)
	}
	terminal := restore(`{
		"profile_id":"codex-1",
		"target_id":"podman",
		"include_registration":true,
		"additional_mounts":[{"source":"/host","destination":"/shared","access":"ro"}],
		"resource_allocation":{"kind":"container","cpus":3,"memory_bytes":4096}
	}`)
	if terminal.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201: %s", terminal.Code, terminal.Body.String())
	}
	var started StartSessionResponse
	if err := json.Unmarshal(terminal.Body.Bytes(), &started); err != nil {
		t.Fatal(err)
	}
	var restored WikiRestoreResponse
	if err := json.Unmarshal(terminal.Body.Bytes(), &restored); err != nil {
		t.Fatal(err)
	}
	registered := restored.Registered
	if registered == nil {
		t.Fatalf("the opted-in answer lacks the registration: %s", terminal.Body.String())
	}
	if registered.Session.ID != started.SessionID {
		t.Fatalf("registered session = %q, want %q", registered.Session.ID, started.SessionID)
	}
	if registered.RememberedContainerSize == nil || registered.RememberedContainerSize.First != "host-1" {
		t.Fatalf("remembered size = %+v", registered.RememberedContainerSize)
	}
	requests := backend.wikiRestoreRequests.All()
	if len(requests) < 2 {
		t.Fatalf("%d restore requests, want 2", len(requests))
	}
	if requests[1].WikiID != "archive/session" {
		t.Fatalf("wiki id = %q", requests[1].WikiID)
	}
	if got := requests[1].AdditionalMounts[0].Destination; got != "/shared" {
		t.Fatalf("destination = %q", got)
	}
	want := core.SessionResourceAllocationContainer{Cpus: 3, MemoryBytes: 4096}
	if !reflect.DeepEqual(requests[1].ResourceAllocation, core.SessionResourceAllocation(want)) {
		t.Fatalf("resource allocation = %#v, want %#v", requests[1].ResourceAllocation, want)
	}

	// An omitted allocation reaches the daemon as omitted, even when the
	// snapshot offers a target default: the daemon resolves the default
	// after identifying the archived project's bundle, so a bundle-sized
	// default is not pre-empted by the target's.
	bundleBackend := &FakeBackend{}
	bundleApp, _ := apiApp(t, bundleBackend, func(snapshot *ViewerSnapshot) {
		for i := range snapshot.Targets {
			if snapshot.Targets[i].ID != "podman" {
				continue
			}
			limits := core.HostContainerSize{Cpus: 16, MemoryBytes: 64 << 30}
			allocation := core.SessionResourceAllocation(core.SessionResourceAllocationContainer{Cpus: 12, MemoryBytes: 48 << 30})
			snapshot.Targets[i].ContainerHostLimits = &limits
			snapshot.Targets[i].DefaultResourceAllocation = &allocation
		}
	})
	bundleHeaders := map[string]string{"Content-Type": "application/json"}
	for key, value := range apiBearer {
		bundleHeaders[key] = value
	}
	omitted := request(bundleApp, http.MethodPost, "/api/v1/wiki/sessions/archive%2Fsession/restore", bundleHeaders, `{"profile_id":"codex-1","target_id":"podman"}`)
	if omitted.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201: %s", omitted.Code, omitted.Body.String())
	}
	bundleRequests := bundleBackend.wikiRestoreRequests.All()
	if len(bundleRequests) != 1 {
		t.Fatalf("%d restore requests, want 1", len(bundleRequests))
	}
	if bundleRequests[0].ResourceAllocation != nil {
		t.Fatalf("resource allocation = %#v, want nil (the daemon resolves the bundle-aware default)", bundleRequests[0].ResourceAllocation)
	}

	// An unknown target is refused here with a 400, before the daemon is
	// asked to restore — so it never finds or creates the archived
	// project's bundle (writing bundle config) for a launch that cannot run.
	unknown := request(bundleApp, http.MethodPost, "/api/v1/wiki/sessions/archive%2Fsession/restore", bundleHeaders, `{"profile_id":"codex-1","target_id":"no-such-target"}`)
	if unknown.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", unknown.Code, unknown.Body.String())
	}
	if got := len(bundleBackend.wikiRestoreRequests.All()); got != 1 {
		t.Fatalf("%d restore requests, want 1 (no dispatch for an unknown target)", got)
	}
}

// Hard-won: b9a90454: dashboard-created sessions were published with their IDs as titles.
func TestASessionNobodyHasNamedIsPublishedByItsCreationTitleNotItsId(t *testing.T) {
	config, state := sampleConfigState()
	record := state.Sessions.GetMut("session-1")
	record.SessionTitleOverride = nil
	record.ACPSessionTitle = nil
	record.Title = "proj via fake"
	snapshot := ViewerSnapshotFromConfigState(&config, &state, 1)
	if got := firstSession(&snapshot).Title; got != "proj via fake" {
		t.Fatalf("title = %q", got)
	}
	title := "Fix the parser"
	state.Sessions.GetMut("session-1").ACPSessionTitle = &title
	snapshot = ViewerSnapshotFromConfigState(&config, &state, 1)
	if got := firstSession(&snapshot).Title; got != title {
		t.Fatalf("title = %q, want %q", got, title)
	}
}

type failedMoveBackend struct{ *FakeBackend }

func (failedMoveBackend) PrepareMove(_ context.Context, selection core.MoveSelection, _ bool) (InnerResult[core.MovePreparation, *core.Refusal], error) {
	return InnerOk[core.MovePreparation, *core.Refusal](core.MovePreparation{Selection: selection, DestinationChecks: core.DestinationChecksChecked, SuspendPreflightFailure: &core.SuspendPreflightFailure{Detail: "private host"}}), nil
}

func TestMoveInventoryDetailOnlyForLoopback(t *testing.T) {
	snapshot := sampleSnapshot()
	firstSession(&snapshot).Capabilities.MoveSession = true
	server := newTestServer(t, snapshot)
	server.options.SetSubagentBackend(failedMoveBackend{&FakeBackend{}})
	server.options.SetLoopbackToken("terminal-token")
	app := serve(server.options)
	for _, tc := range []struct {
		auth string
		want map[string]any
	}{
		{apiBearer["Authorization"], map[string]any{}},
		{"Bearer terminal-token", map[string]any{"detail": "private host"}},
	} {
		response := postJSON(app, "/api/v1/moves/prepare", map[string]string{"Authorization": tc.auth}, `{"session_id":"session-1","clear_resource_allocation":true}`)
		if response.Code != http.StatusOK {
			t.Fatal(response.Code, response.Body.String())
		}
		if got := jsonBody(t, response)["suspend_preflight_failure"]; !reflect.DeepEqual(got, tc.want) {
			t.Errorf("inventory failure = %#v, want %#v", got, tc.want)
		}
	}
}

type checkoutProbeBackend struct {
	*FakeBackend
	status *core.SessionGitStatus
	err    error
}

func (b checkoutProbeBackend) SessionWorkingContext(context.Context, string) (*client.SessionWorkingContext, error) {
	if b.status == nil {
		return nil, b.err
	}
	return &client.SessionWorkingContext{Cwd: b.status.Checkout, Branch: b.status.Branch, Problem: b.status.Problem}, nil
}

func (b checkoutProbeBackend) SessionGitStatus(context.Context, string) (*core.SessionGitStatus, error) {
	return b.status, b.err
}

func TestGitStatusKeepsLegacyPlaceholdersOnlyOnTheWire(t *testing.T) {
	french := l10n.For("fr")
	headers := map[string]string{"Authorization": apiBearer["Authorization"], "Accept-Language": "fr"}
	for _, tc := range []struct {
		problem core.GitStatusProblem
		branch  string
		legacy  string
	}{
		{core.GitStatusPlainFolder, "", "not a git checkout"},
		{core.GitStatusUnreadable, "", "unavailable: " + core.GitStatusUnreadable.MessageIn(french)},
		{core.GitStatusDubiousOwnership, "", "unavailable: " + core.GitStatusDubiousOwnership.MessageIn(french)},
		{"", "unavailable-fix", "unavailable-fix"},
	} {
		status := core.SessionGitStatus{Checkout: "/repo", Branch: tc.branch, Problem: tc.problem}
		server := newTestServer(t, sampleSnapshot())
		server.options.SetSubagentBackend(checkoutProbeBackend{FakeBackend: &FakeBackend{}, status: &status})
		app := serve(server.options)
		get := func(route string) map[string]any {
			t.Helper()
			response := getWith(app, "/api/v1/sessions/session-1/"+route, headers)
			if response.Code != http.StatusOK {
				t.Fatalf("%s: %d %s", route, response.Code, response.Body)
			}
			return jsonBody(t, response)
		}
		git := get("git-status")
		problem, _ := git["problem"].(string)
		if git["branch"] != tc.legacy || problem != string(tc.problem) || status.Branch != tc.branch {
			t.Errorf("problem %q: reply %v, original branch %q", tc.problem, git, status.Branch)
		}
		if tc.problem != "" {
			if got := get("working-context")["branch"]; got != tc.problem.MessageIn(french) {
				t.Errorf("working-context for %q: %v", tc.problem, got)
			}
		}
	}
}

func TestCheckoutProbeFailures(t *testing.T) {
	const diagnostic = `Windows SSH helper: stderr: fatal: cannot read C:\Users\private-user\project`
	french := l10n.For("fr")
	refusal := core.RefusalPreconditionf("Not a Git checkout").WithCode("checkout_busy")
	for _, route := range []string{"working-context", "git-status"} {
		t.Run(route, func(t *testing.T) {
			var logs lockedLog
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
			t.Cleanup(func() { slog.SetDefault(previous) })
			check := func(err error, status int, want map[string]any) {
				t.Helper()
				server := newTestServer(t, sampleSnapshot())
				server.options.SetSubagentBackend(checkoutProbeBackend{FakeBackend: &FakeBackend{}, err: err})
				headers := map[string]string{"Authorization": apiBearer["Authorization"], "Accept-Language": "fr"}
				response := request(serve(server.options), http.MethodGet, "/api/v1/sessions/session-1/"+route, headers, "")
				if response.Code != status || !reflect.DeepEqual(jsonBody(t, response), want) {
					t.Errorf("got %d %s, want %d %v", response.Code, response.Body.String(), status, want)
				}
			}
			check(errors.New(diagnostic), http.StatusServiceUnavailable, map[string]any{"error": core.GitStatusUnreadable.MessageIn(french)})
			if !strings.Contains(logs.String(), "private-user") || !strings.Contains(logs.String(), "stderr: fatal") || !strings.Contains(logs.String(), "session-1") {
				t.Errorf("missing session diagnostic in %s", logs.String())
			}
			check(fmt.Errorf("%s: %w", diagnostic, refusal), http.StatusConflict, map[string]any{"error": refusal.MessageIn(french), "code": "checkout_busy"})
		})
	}
}

func TestWikiRestoreLocalizesProjectNotice(t *testing.T) {
	words := core.NoReviewersReviewOff()
	server := apiOptionsWithClientState(t, &FakeBackend{wikiProjectNotice: &words}, nil, absentPreferencesPath(t), nil)
	server.options.SetLoopbackToken("restore-test-token")
	app := serve(server.options)
	restore := func(auth, body string) map[string]any {
		t.Helper()
		headers := map[string]string{"Authorization": auth, "Accept-Language": "fr", "Content-Type": "application/json"}
		response := request(app, http.MethodPost, "/api/v1/wiki/sessions/archive%2Fsession/restore", headers, body)
		if response.Code != http.StatusCreated {
			t.Fatalf("status = %d: %s", response.Code, response.Body.String())
		}
		var restored WikiRestoreResponse
		if err := json.Unmarshal(response.Body.Bytes(), &restored); err != nil {
			t.Fatal(err)
		}
		if want := words.In(l10n.For("fr")); restored.Notice == nil || *restored.Notice != want {
			t.Fatalf("want notice %q in %s", want, response.Body.String())
		}
		return jsonBody(t, response)
	}
	public := restore(apiBearer["Authorization"], `{"profile_id":"codex-1","target_id":"raw"}`)
	if len(public) != 2 || public["session_id"] != "session-1" {
		t.Fatalf("unexpected public response: %v", public)
	}
	terminal := restore("Bearer restore-test-token", `{"profile_id":"codex-1","target_id":"raw","include_registration":true}`)
	registration, _ := terminal["registered"].(map[string]any)
	if len(registration) != 2 || registration["session"] == nil || registration["remembered_container_size"] == nil {
		t.Fatalf("unexpected registration fields: %v", registration)
	}
}

// A caller names a replacement working directory for a deleted attached
// directory in the Resume request body, and the controller action carries it
// as written, spaces included. A request without one carries none.
func TestResumeForwardsTheReplacementWorkingDirectory(t *testing.T) {
	headers := map[string]string{"Authorization": apiBearer["Authorization"], "Content-Type": "application/json"}
	for _, tc := range []struct {
		name string
		body string
		want *string
	}{
		{"named", `{"restore_uncommitted_edits":true,"project_directory":"/home/dev/moved project"}`, ptr("/home/dev/moved project")},
		{"absent", `{}`, nil},
	} {
		app, server := apiApp(t, backendHoldingTheSessionWorkspace(), makeStopped)
		response := startViewerRequest(app, http.MethodPost, "/api/v1/sessions/session-1/resume", headers, tc.body)
		action := receiveAction(t, server.actions)
		resume, ok := action.Action.(ControllerActionResume)
		if !ok {
			t.Fatalf("%s: action = %#v, want a resume", tc.name, action.Action)
		}
		if resume.RestoreUncommittedEdits != (tc.want != nil) || !reflect.DeepEqual(resume.ProjectDirectory, tc.want) {
			t.Fatalf("%s: project directory = %v, want %v", tc.name, resume.ProjectDirectory, tc.want)
		}
		action.Reply.Send(AcceptedOutcome())
		server.snapshotTx.SendModify(func(snapshot *ViewerSnapshot) {
			session := firstSession(snapshot)
			session.Operation = &ViewerOperation{ID: "resume-op", SessionID: session.ID, Kind: ViewerOperationKindResume, StartedAtEpochSeconds: 1, Cancellable: true}
		})
		if got := awaitResponse(t, response).Code; got != http.StatusAccepted {
			t.Fatalf("%s: status = %d, want 202", tc.name, got)
		}
	}
}

// A replacement directory is refused at the door when it can never apply: an
// empty one, and a Resume that restores nothing (a parked wake or a
// failed-launch retry). Nothing reaches the daemon.
func TestResumeRefusesAReplacementWorkingDirectoryThatCannotApply(t *testing.T) {
	t.Setenv(core.InstanceEnv, "")
	headers := map[string]string{"Authorization": apiBearer["Authorization"], "Content-Type": "application/json"}
	for _, tc := range []struct {
		name   string
		adjust func(*ViewerSnapshot)
		body   string
	}{
		{"empty", makeStopped, `{"project_directory":"  "}`},
		{"restore without directory", makeStopped, `{"restore_uncommitted_edits":true}`},
		{"parked", func(snapshot *ViewerSnapshot) {
			session := firstSession(snapshot)
			session.State = core.SessionStateParked.AsStr()
			session.Capabilities.Resume = false
		}, `{"project_directory":"/home/dev/moved"}`},
		{"failed launch", func(snapshot *ViewerSnapshot) {
			config, state := sampleConfigState()
			record := state.Sessions.GetMut("session-1")
			record.State = core.SessionStateError
			record.NativeSessionID = nil
			record.LastError = ptr("worker bootstrap failed")
			*snapshot = ViewerSnapshotFromConfigState(&config, &state, 1)
		}, `{"project_directory":"/home/dev/moved"}`},
	} {
		app, server := apiApp(t, backendHoldingTheSessionWorkspace(), tc.adjust)
		done := startViewerRequest(app, http.MethodPost, "/api/v1/sessions/session-1/resume", headers, tc.body)
		response := promptResponseWithin(t, done, 5*time.Second, tc.name+": the resume was admitted instead of refused")
		if response.Code != http.StatusBadRequest {
			t.Fatalf("%s: status = %d, want 400: %s", tc.name, response.Code, response.Body.String())
		}
		if !noAction(server.actions) {
			t.Fatalf("%s: a resume reaches the daemon", tc.name)
		}
	}
}
