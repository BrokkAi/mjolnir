// The viewer snapshot golden test of mj-daemon/src/server_runtime/tests.rs
// (golden_phone_session_snapshot, lines 1170-1767).

package daemon

import (
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"testing"

	"github.com/BrokkAi/acp-go/jsonvalue"
	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// Hard-won: b72adcc6f: the viewer must distinguish pending checks from failed assessments on idle sessions.
func TestGoldenPhoneSessionSnapshot(t *testing.T) {
	var out strings.Builder
	section := func(label string, size string, value any) {
		fmt.Fprintf(&out, "=== %s (%s) ===\n", label, size)
		fmt.Fprintln(&out, viewerTestPretty(t, value))
	}
	sessionCard := func(session *server.ViewerSession) any {
		value, ok := viewerTestValue(t, session).(jsonvalue.Object)
		if !ok {
			t.Fatal("a session does not serialise to an object")
		}
		// The viewer formats relative activity clocks against SystemTime; the
		// family assertions cover the other session-card fields.
		value.Set("activity", "<relative activity clock>")
		return value
	}
	wireRow := func(session *server.ViewerSession) any {
		projected, err := server.WireRowOf(session, l10n.Localizer{})
		if err != nil {
			t.Fatal(err)
		}
		row := projected.Row
		if _, found := row.Get("activity"); found {
			row.Set("activity", "<relative activity clock>")
		}
		return jsonvalue.Object{
			{Key: "row", Value: row},
			{Key: "interned", Value: projected.Interned},
		}
	}
	rowOf := func(snapshot server.ViewerSnapshot, id string) *server.ViewerSession {
		row, found := snapshot.Sessions.Get(id)
		if !found {
			t.Fatalf("the snapshot has no row for %q", id)
		}
		return row
	}

	modelCategory := acpschema.SessionConfigOptionCategoryModel
	selectOption := func(id, name, current string, category *acpschema.SessionConfigOptionCategory, choices ...[2]string) acpschema.SessionConfigOption {
		options := make([]acpschema.SessionConfigSelectOption, 0, len(choices))
		for _, choice := range choices {
			options = append(options, acpschema.SessionConfigSelectOption{
				Value: acpschema.SessionConfigValueId(choice[0]),
				Name:  choice[1],
			})
		}
		return acpschema.SessionConfigOption{
			Kind:     acpschema.SessionConfigOptionKindSelect,
			ID:       acpschema.SessionConfigId(id),
			Name:     name,
			Category: category,
			Select: &acpschema.SessionConfigSelect{
				CurrentValue: acpschema.SessionConfigValueId(current),
				Options:      options,
			},
		}
	}
	makeOptions := func(model, effort string) []acpschema.SessionConfigOption {
		return []acpschema.SessionConfigOption{
			selectOption("model_selector", "Model", model, &modelCategory,
				[2]string{"sonnet", "Claude Sonnet"}, [2]string{"opus", "Claude Opus"}),
			selectOption("reasoning_effort", "Effort", effort, nil,
				[2]string{"high", "High"}, [2]string{"max", "Maximum"}),
		}
	}
	for _, advertised := range []struct{ label, model, effort string }{
		{"initial advertised options", "sonnet", "high"},
		{"updated advertised options", "opus", "max"},
	} {
		options := makeOptions(advertised.model, advertised.effort)
		facts := core.AcpSessionFactsFromOperational(core.HarnessKindClaude, map[string]string{}, options, nil)
		projected := server.ViewerConfigOptions(options, &facts)
		section(advertised.label, "1 session card configuration", viewerTestValue(t, projected))
	}

	controllerArg := controllerWithProfiles("codex")
	podman, err := core.UnmarshalTargetTemplateJSON([]byte(`{"kind": "local-podman", "image": "image"}`))
	if err != nil {
		t.Fatal(err)
	}
	controllerArg.Config.Targets["podman"] = podman
	sessionOwner := "session-1"
	for _, id := range []string{"session-1", "child-1"} {
		record := phoneSessionS1(id, 0)
		record.State = core.SessionStateRunning
		insertSessionFixtureS1(&controllerArg, record, &sessionOwner)
	}
	controllerArg.State.Subagents.Insert("child-1", core.SubagentMetadata{
		Kind:             core.SubagentKindWorker,
		ChildSessionID:   "child-1",
		ParentSessionID:  "session-1",
		TaskName:         "piece",
		ProfileID:        "codex",
		WorkingDirectory: "",
		RequestKey:       "request",
		CreatedAt:        "now",
	})
	workspace := func(id string) core.WorkspaceRecord {
		return core.WorkspaceRecord{ID: id, Name: id, CreatedAt: "now", LastOpenedAt: "now", SessionCount: 1}
	}
	oneWorkspace := []core.WorkspaceRecord{workspace("workspace-1")}
	twoWorkspaces := []core.WorkspaceRecord{workspace("workspace-1"), workspace("workspace-2")}
	operationalState := func(sessionID string) core.SharedSnapshot[core.RelayOperationalState] {
		var state core.RelayOperationalState
		body := fmt.Sprintf(`{
			"session_id": %q,
			"execution": "idle",
			"latest_ordinal": 0,
			"latest_digest": "",
			"acknowledged_through": 0,
			"acknowledged_digest": "",
			"recovery_floor_ordinal": 0,
			"recovery_floor_digest": "",
			"native_session_id": null,
			"agent_capabilities": null,
			"agent_info": null,
			"config_options": [],
			"available_commands": [],
			"config": {},
			"active_prompt": null,
			"queued_prompts": [],
			"checkpoint_barrier": null,
			"checkpoint_ready": null
		}`, sessionID)
		if err := json.Unmarshal([]byte(body), &state); err != nil {
			t.Fatalf("the operational state fixture does not decode: %v", err)
		}
		state.Goal = core.GoalState{Known: true, Execution: &core.GoalExecution{Status: "idle"}}
		return core.NewSharedSnapshot(state)
	}
	operational := map[string]core.SharedSnapshot[core.RelayOperationalState]{
		"session-1": operationalState("session-1"),
		"child-1":   operationalState("child-1"),
	}
	nativeAgent := func(state core.NativeAgentState) core.NativeAgent {
		stableID := "agent-1"
		return core.NativeAgent{
			Availability:       core.NativeAgentAvailabilityUnknown,
			AvailabilityReason: nil,
			StableID:           &stableID,
			OwnerSessionID:     "session-1",
			SessionID:          "provider-session-1",
			ParentSessionID:    nil,
			Name:               "Research helper",
			Task:               "private task text",
			Capabilities:       core.NativeAgentCapabilities{},
			State:              state,
		}
	}
	liveNativeAgents := map[string][]core.NativeAgent{
		"session-1": {nativeAgent(core.NativeAgentStateRunning)},
	}
	stoppedNativeAgents := map[string][]core.NativeAgent{
		"session-1": {nativeAgent(core.NativeAgentStateCompleted)},
	}
	noNativeAgents := map[string][]core.NativeAgent{}
	project := func(controllerArg *controller.Controller, workspaces []core.WorkspaceRecord, operational map[string]core.SharedSnapshot[core.RelayOperationalState], nativeAgents map[string][]core.NativeAgent) server.ViewerSnapshot {
		views := viewerTestViews()
		views.nativeAgents = nativeAgents
		views.sessions = fixtureRuntimeSessionsS1(operational, nil)
		return viewerSnapshot(controllerArg, workspaces, map[string]wiretypes.ProfileQuota{}, &views, 1)
	}
	eligible := project(&controllerArg, twoWorkspaces, operational, liveNativeAgents)
	section("live container session with a second workspace", "1 session card", sessionCard(rowOf(eligible, "session-1")))
	section("wire detail row for a live session", "1 session row and intern table", wireRow(rowOf(eligible, "session-1")))
	one := project(&controllerArg, oneWorkspace, operational, noNativeAgents)
	section("only workspace", "1 session card", sessionCard(rowOf(one, "session-1")))
	for _, step := range []struct {
		label  string
		status core.Status
	}{
		{"idle with a pending assessment", core.StatusPending},
		{"idle with a failed assessment", core.StatusFailed},
	} {
		assessing := maps.Clone(operational)
		state := assessing["session-1"]
		assessment := core.TurnAssessmentPending("completed-turn", 10, 1_000, core.CompletionEvidenceBounded("EndTurn", nil))
		assessment.Status = step.status
		mutable := state.Mut()
		mutable.Assessment = &assessment
		mutable.RetryAssessmentPending = true
		idleSince := int64(1_000)
		mutable.IdleSinceMs = &idleSince
		assessing["session-1"] = state
		snapshot := project(&controllerArg, oneWorkspace, assessing, noNativeAgents)
		session := rowOf(snapshot, "session-1")
		section(step.label, "1 session row and intern table", jsonvalue.Object{
			{Key: "control_retry_assessment_pending", Value: true},
			{Key: "activity", Value: session.Activity},
			{Key: "session", Value: wireRow(session)},
		})
	}
	busy := maps.Clone(operational)
	child := busy["child-1"]
	child.Mut().HarnessTurn = &core.HarnessTurn{StartedAtMs: 1_000}
	busy["child-1"] = child
	childBusy := project(&controllerArg, twoWorkspaces, busy, noNativeAgents)
	section("turn running in child session", "2 session cards", jsonvalue.Object{
		{Key: "parent", Value: sessionCard(rowOf(childBusy, "session-1"))},
		{Key: "child", Value: sessionCard(rowOf(childBusy, "child-1"))},
	})
	controllerArg.Config.Targets["podman"] = core.TargetTemplateLocalBare{}
	bare := project(&controllerArg, twoWorkspaces, operational, noNativeAgents)
	section("bare target", "1 session card", sessionCard(rowOf(bare, "session-1")))
	controllerArg.State.Sessions.GetMut("session-1").State = core.SessionStateStopped
	stopped := project(&controllerArg, twoWorkspaces, operational, stoppedNativeAgents)
	section("stopped session without recovery copy", "1 session card", sessionCard(rowOf(stopped, "session-1")))
	section("wire summary row for a settled suspended session", "1 session row and intern table", wireRow(rowOf(stopped, "session-1")))

	controllerArg = controllerWithProfiles("codex")
	record := phoneSessionS1("session-1", 0)
	record.State = core.SessionStateRunning
	insertSessionFixtureS1(&controllerArg, record, nil)
	entry := func(id uint64, role string, recordedAtMs *int64) *client.BrowserTranscriptEntry {
		return &client.BrowserTranscriptEntry{
			ID:           id,
			UpdatedSeq:   id,
			Role:         role,
			Label:        "label",
			RecordedAtMs: recordedAtMs,
			Lines:        []string{"line"},
			Glyph:        "●",
			Tone:         "agent",
		}
	}
	conversations := func(entries ...*client.BrowserTranscriptEntry) *core.SnapshotMap[string, conversationPreview] {
		previews := core.NewSnapshotMap[string, conversationPreview]()
		previews.Insert("session-1", conversationPreviewOf(
			conversationProjectionKey{ordinal: 3, digest: ""},
			&client.WebBrowserTranscript{
				LatestSeq:       3,
				PresentationKey: "key",
				WindowStartSeq:  1,
				Reset:           false,
				Entries:         entries,
			},
		))
		return &previews
	}
	// The message time is the durable materialized watermark, not a property
	// of the preview lines.
	projectConversation := func(conversations *core.SnapshotMap[string, conversationPreview], lastMessageAtMs *int64) server.ViewerSnapshot {
		views := viewerTestViews()
		views.conversations = conversations
		if lastMessageAtMs != nil {
			sessions := core.NewSnapshotMap[string, wiretypes.RuntimeSessionView]()
			shared := core.NewSharedSnapshot(wiretypes.RuntimeMaterializedSession{LastMessageAtMs: lastMessageAtMs, Execution: core.MaterializedExecutionStateIdle{}})
			sessions.Insert("session-1", wiretypes.RuntimeSessionView{Materialized: &shared, MaterializedOnly: true})
			views.sessions = &sessions
		}
		return viewerSnapshot(&controllerArg, nil, map[string]wiretypes.ProfileQuota{}, &views, 1)
	}
	ms := func(value int64) *int64 { return &value }
	withTopLevel := projectConversation(conversations(
		entry(1, "user", ms(1_000)),
		entry(2, "tool", ms(9_999)),
		entry(3, "agent", ms(2_000)),
	), ms(2_000))
	section("last top-level message time", "1 session card", sessionCard(rowOf(withTopLevel, "session-1")))
	withoutTimes := projectConversation(conversations(
		entry(1, "user", nil),
		entry(2, "agent", nil),
	), nil)
	section("messages without recorded times", "1 session card", sessionCard(rowOf(withoutTimes, "session-1")))
	empty := core.NewSnapshotMap[string, conversationPreview]()
	noConversation := projectConversation(&empty, nil)
	section("conversation not available", "1 session card", sessionCard(rowOf(noConversation, "session-1")))
	// The preview is projected once, in English, and each delivery words it
	// in its client's language: the labels and a line Mjolnir recorded with
	// its message, never the text a person or an agent wrote.
	settings := l10n.Msg("Settings")
	system := client.MaterializedChatEntry(&core.TranscriptItem{StableID: "system:1", Position: 1, Body: core.TranscriptBodySystem{Text: settings.English(), Words: &settings}}, 0)
	message := client.MaterializedChatEntry(&core.TranscriptItem{StableID: "message:2", Position: 2, Body: core.TranscriptBodyMessage{Event: &core.MailboxEvent{Key: "m", Source: "parent", CreatedAtMs: 1, Body: core.MailboxEventBodyParentMessage{Text: "hello"}}}}, 0)
	agent := core.ChatEntryPlain(3, core.ChatRoleAgent, "done")
	var worded []*client.BrowserTranscriptEntry
	for _, chat := range []*core.ChatEntry{&system, &message, &agent} {
		entry := client.BrowserEntry(chat)
		worded = append(worded, &entry)
	}
	withPreview := rowOf(projectConversation(conversations(worded...), nil), "session-1")
	previews := jsonvalue.Object{}
	for _, language := range []l10n.Language{l10n.English, "fr", "es"} {
		projected, err := server.WireRowOf(withPreview, l10n.For(language))
		if err != nil {
			t.Fatal(err)
		}
		preview, _ := projected.Row.Get("preview")
		previews = append(previews, jsonvalue.Member{Key: string(language), Value: preview})
	}
	section("conversation preview in each reader's language", "1 wire preview per language", previews)

	sessionID := "0123456789abcdef0123456789abcdef"
	activeActions := map[string]struct{}{}
	actionSessions := map[uint64]string{}
	if err := trackStartedPhoneSession(activeActions, actionSessions, 7, sessionID); err != nil {
		t.Fatal(err)
	}
	controllerArg = controllerWithProfiles()
	insertSessionFixtureS1(&controllerArg, phoneSessionS1(sessionID, 0), nil)
	startedViews := viewerTestViews()
	started := viewerSnapshot(&controllerArg, nil, map[string]wiretypes.ProfileQuota{}, &startedViews, 1)
	var actionSession any
	if id, found := actionSessions[7]; found {
		actionSession = id
	}
	_, active := activeActions[sessionID]
	section("phone launch before provisioning completes", "1 session card and action", jsonvalue.Object{
		{Key: "session", Value: sessionCard(rowOf(started, sessionID))},
		{Key: "action", Value: jsonvalue.Object{
			{Key: "active", Value: active},
			{Key: "session_id", Value: actionSession},
		}},
	})

	quotaController := controllerWithProfiles("agy", "agy-new", "claude", "claude-expired", "claude-unknown", "codex")
	for id, kind := range map[string]core.HarnessKind{
		"agy":            core.HarnessKindAntigravity,
		"agy-new":        core.HarnessKindAntigravity,
		"claude":         core.HarnessKindClaude,
		"claude-expired": core.HarnessKindClaude,
		"claude-unknown": core.HarnessKindClaude,
	} {
		profile := quotaController.Config.Profiles[id]
		profile.Kind = kind
		quotaController.Config.Profiles[id] = profile
	}
	quotaWindow := func(label string, remainingPercent *uint8, modelScope *string, durationSeconds int64) wiretypes.QuotaWindow {
		resetsAt := int64(2_000_000_000)
		return wiretypes.QuotaWindow{
			Label:                label,
			RemainingPercent:     remainingPercent,
			DurationSeconds:      &durationSeconds,
			ModelScope:           modelScope,
			Used:                 nil,
			Limit:                nil,
			Resets:               nil,
			ResetsAtEpochSeconds: &resetsAt,
		}
	}
	percent := func(value uint8) *uint8 { return &value }
	scope := func(value string) *string { return &value }
	const week, fiveHours = 7 * 24 * 60 * 60, 5 * 60 * 60
	geminiScope := scope(core.AntigravityQuotaPoolGemini.ModelScope())
	claudeScope := scope(core.AntigravityQuotaPoolClaude.ModelScope())
	quotaReport := func(profileID string, harness core.HarnessKind, windows []wiretypes.QuotaWindow) wiretypes.ProfileQuota {
		return wiretypes.ProfileQuota{
			AccountIdentityHash:          nil,
			PaidCredits:                  nil,
			MonthlyPriceUsd:              nil,
			BankedResets:                 nil,
			ProfileID:                    profileID,
			Harness:                      harness,
			Windows:                      windows,
			Extra:                        nil,
			Error:                        nil,
			RefreshedAtEpochSeconds:      0,
			RateLimitedUntilEpochSeconds: nil,
			NextCheckAtEpochSeconds:      nil,
		}
	}
	quotaReports := map[string]wiretypes.ProfileQuota{
		"agy": quotaReport("agy", core.HarnessKindAntigravity, []wiretypes.QuotaWindow{
			quotaWindow("Week", percent(73), geminiScope, week),
			quotaWindow("5H", percent(48), geminiScope, fiveHours),
			quotaWindow("Week", percent(0), claudeScope, week),
			quotaWindow("5H", percent(81), claudeScope, fiveHours),
		}),
		"claude": quotaReport("claude", core.HarnessKindClaude, []wiretypes.QuotaWindow{
			quotaWindow("Week", percent(21), nil, week),
			quotaWindow("Week (Fable)", percent(17), scope("fable"), week),
			quotaWindow("5H", percent(63), nil, fiveHours),
		}),
		"claude-unknown": quotaReport("claude-unknown", core.HarnessKindClaude, []wiretypes.QuotaWindow{
			quotaWindow("Week", nil, nil, week),
			quotaWindow("Week (Fable)", percent(17), scope("fable"), week),
			quotaWindow("5H", percent(63), nil, fiveHours),
		}),
		"codex": quotaReport("codex", core.HarnessKindCodex, []wiretypes.QuotaWindow{
			quotaWindow("Week", percent(70), nil, week),
			quotaWindow("5H", percent(80), nil, fiveHours),
		}),
	}
	pending := quotaReport("agy-new", core.HarnessKindAntigravity, []wiretypes.QuotaWindow{})
	pending.Error = scope("account verification required")
	pending.AccountVerificationURL = scope("https://accounts.google.com/v3/signin/continue?plt=FAKE")
	quotaReports["agy-new"] = pending
	// Two sessions wait on this profile's confirmed expired login.
	expired := quotaReport("claude-expired", core.HarnessKindClaude, []wiretypes.QuotaWindow{})
	expired.Error = scope(wiretypes.RefusedLoginMessage("claude-expired"))
	expired.BlockedSessions = 2
	quotaReports["claude-expired"] = expired
	quotaViews := viewerTestViews()
	quotaSnapshot := viewerSnapshot(&quotaController, nil, quotaReports, &quotaViews, 1)
	profiles := make([]any, 0, len(quotaSnapshot.Profiles))
	for _, profile := range quotaSnapshot.Profiles {
		// Rust's `Vec` of a profile with no pools is empty; a Go slice is nil.
		pools := profile.QuotaPools
		if pools == nil {
			pools = []string{}
		}
		profiles = append(profiles, jsonvalue.Object{
			{Key: "id", Value: profile.ID},
			{Key: "quota_pools", Value: viewerTestValue(t, pools)},
			{Key: "quota", Value: viewerTestValue(t, profile.Quota)},
		})
	}
	section("viewer quota windows", "Antigravity, unverified Antigravity, Claude, expired-login Claude, unknown Claude, and Codex profiles", jsonvalue.Object{
		{Key: "profiles", Value: profiles},
	})

	core.AssertGolden(t, "testdata", "phone-session-snapshot", out.String())
}
