// Port of mj-tui/src/ingest/tests.rs.

package tui

import (
	"encoding/json"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"reflect"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// ingestDetail is `dashboard.session_details[id]`: it fails the test when
// the session has no detail.
func ingestDetail(t *testing.T, dashboard *DashboardState, sessionID string) *SessionDetail {
	t.Helper()
	detail, ok := (*dashboard.sessionDetails.Get())[sessionID]
	if !ok {
		t.Fatalf("no session detail for %s", sessionID)
	}
	return detail
}

// ingestSetViewedThrough sets a held record's read cursor, as the Rust tests
// do through `state.sessions.get_mut(..)`.
func ingestSetViewedThrough(t *testing.T, state *core.StateState, sessionID string, ordinal uint64) {
	t.Helper()
	record := state.Sessions.GetMut(sessionID)
	if record == nil {
		t.Fatalf("no record for %s", sessionID)
	}
	record.ViewedThroughEventOrdinal = ordinal
}

func ingestText(value *string) string {
	if value == nil {
		return "<none>"
	}
	return *value
}

func ingestString(value string) *string {
	return &value
}

func TestDelayedProjectionAndSummaryCannotReviveAcknowledgedContent(t *testing.T) {
	dashboard := dashboardWithSession(runningSession())
	materialized := materializedSessionFor("session-1", []*core.TranscriptItem{agentMessage(2, "done"), workInterruption(3)})
	prepared := PreparedMaterializedSessionDetailFromMaterialized(materialized, 0, MaterializedProjectionCache{})
	summary := PreparedMaterializedSessionSummaryFromMaterialized(core.MaterializedSessionSummary{
		SessionID:                         "session-1",
		AppliedEventOrdinal:               3,
		Execution:                         core.MaterializedExecutionStateIdle{},
		LastAgentMessage:                  ingestString("done"),
		LastAgentMessageFollowsLastUser:   true,
		AgentMessageLatestContentOrdinals: []uint64{2},
		InterruptionEventOrdinals:         []uint64{3},
	}, 0)
	ingestSetViewedThrough(t, dashboard.state.Mut(), "session-1", 3)
	if !dashboard.ApplyPreparedMaterializedSessionSummary(summary) {
		t.Fatal("the summary should apply")
	}
	detail := ingestDetail(t, dashboard, "session-1")
	if detail.unreadAgentMessages != 0 || detail.unreadInterruptions != 0 {
		t.Fatalf("unread = (%d, %d), want (0, 0)", detail.unreadAgentMessages, detail.unreadInterruptions)
	}
	if !dashboard.ApplyPreparedMaterializedSession(prepared) {
		t.Fatal("the projection should apply")
	}
	detail = ingestDetail(t, dashboard, "session-1")
	if detail.unreadAgentMessages != 0 || detail.unreadInterruptions != 0 {
		t.Fatalf("unread = (%d, %d), want (0, 0)", detail.unreadAgentMessages, detail.unreadInterruptions)
	}
	newer := materializedSessionFor("session-1", []*core.TranscriptItem{
		agentMessage(2, "done"),
		workInterruption(3),
		agentMessage(4, "new reply"),
	})
	dashboard.ApplyMaterializedSession(&newer)
	if got := ingestDetail(t, dashboard, "session-1").unreadAgentMessages; got != 1 {
		t.Fatalf("unread agent messages = %d, want 1", got)
	}
}

// Hard-won: e063b7f41d77: a background config refresh dismissed newer palette interactions.
func TestChangedConfigPreservesANewPaletteAndItsQuery(t *testing.T) {
	dashboard := dashboardWithSession(runningSession())
	savedConfig := *dashboard.config.Get()
	savedConfig.Advanced.DetailedActivityClocks = !savedConfig.Advanced.DetailedActivityClocks
	openPalette(dashboard)
	dashboard.HandlePaste("rename")
	dashboard.SetConfig(savedConfig)
	if !reflect.DeepEqual(*dashboard.config.Get(), savedConfig) {
		t.Fatal("the saved configuration should be in force")
	}
	if _, ok := dashboard.mode.(ModePalette); !ok {
		t.Fatalf("mode = %T, want the palette", dashboard.mode)
	}
	dashboard.HandleKey(key(tea.KeyEnter))
	if _, ok := dashboard.mode.(ModeRename); !ok {
		t.Fatalf("mode = %T, want the rename editor", dashboard.mode)
	}

	session := stoppedSession()
	session.State = core.SessionStateRunning
	unchanged := dashboardWithSession(session)
	saved := *unchanged.config.Get()
	openPalette(unchanged)
	unchanged.HandlePaste("container")
	unchanged.SetConfig(saved)
	if _, ok := unchanged.mode.(ModePalette); !ok {
		t.Fatalf("mode = %T, want the palette", unchanged.mode)
	}
	unchanged.HandleKey(key(tea.KeyEnter))
	if _, ok := unchanged.mode.(ModeEditContainer); !ok {
		t.Fatalf("mode = %T, want the container editor", unchanged.mode)
	}
}

func TestResumeIsProjectedIntoActiveWhileBackgroundWorkRuns(t *testing.T) {
	dashboard := dashboardWithSession(stoppedSession())
	dashboard.BeginSessionOperation("session-1", SessionOperationKindResuming, nil)

	if state := dashboard.state.Get().Sessions.Index("session-1").State; state != core.SessionStateStopped {
		t.Fatalf("state = %v, want stopped", state)
	}
	if got := len(dashboard.orderedSessions()); got != 1 {
		t.Fatalf("ordered sessions = %d, want 1", got)
	}
	if kind := dashboard.sessionOperations.Get().Index("session-1").kind; kind != SessionOperationKindResuming {
		t.Fatalf("operation = %v, want resuming", kind)
	}
}

func TestACompletedRemoteLaunchRestoresTheReadyRowWithoutAnotherRecordChange(t *testing.T) {
	dashboard := dashboardWithSession(stoppedSession())
	dashboard.BeginSessionOperation("session-1", SessionOperationKindLaunching, nil)
	ready := stoppedSession()
	ready.State = core.SessionStateRunning
	state := *dashboard.state.Get()
	state.Sessions.Insert(ready.ID, ready)
	dashboard.SetState(state)
	if dashboard.TransitionKind("session-1") == nil {
		t.Fatal("the launch should still show its transition")
	}
	dashboard.FinishSessionOperation("session-1")
	if kind := dashboard.TransitionKind("session-1"); kind != nil {
		t.Fatalf("transition = %v, want none", *kind)
	}
	if state := dashboard.orderedSessions()[0].State; state != core.SessionStateRunning {
		t.Fatalf("state = %v, want running", state)
	}
	dashboard.SelectActiveSession("session-1")
	if action, ok := dashboard.openSelectedSession().(DashboardActionOpen); !ok {
		t.Fatalf("action = %#v, want Open", action)
	}
}

// Each operation withdraws the notice it put up when it ends, and nothing else.
//
// Hard-won: #2541: an operation that ended removed whatever notice was shown
func TestTheEndOfAnOperationLeavesOtherNoticesAlone(t *testing.T) {
	name, email := "Ada", "ada@example.com"
	identity := client.GitIdentity{Name: &name, Email: &email}
	const opening = "Opening session…"
	// A new-session draft on its target page, over an empty bar.
	newDashboard := func(t *testing.T) *DashboardState {
		dashboard := wzNewDashboard(standardLocalTargetsConfig(), core.NewStateState())
		readyOpenNewWizard(dashboard)
		answerTargetChecks(dashboard, nil)
		resolveProviderToTargetPage(t, dashboard, core.QuotaProviderAnthropic{}, "claude-1")
		dashboard.notices.ClearAny()
		return dashboard
	}
	for _, test := range []struct {
		name  string
		begin func(t *testing.T, d *DashboardState) (end func())
		// after is the bar once the operation ended with its notice showing.
		after string
	}{
		{"a conversation opens", func(_ *testing.T, d *DashboardState) func() {
			d.ReportOpening("session-1", opening)
			return func() { d.ReportChatAttachmentResult("session-1", nil, true) }
		}, ""},
		{"a conversation opens after a failed attempt", func(_ *testing.T, d *DashboardState) func() {
			d.ReportOpenFailure("session-1", "timed out")
			return func() { d.ReportChatAttachmentResult("session-1", nil, true) }
		}, ""},
		{"an attach is given up", func(_ *testing.T, d *DashboardState) func() {
			d.ReportOpening("session-1", opening)
			return func() { d.SyncOpening(func(string) bool { return false }, opening) }
		}, ""},
		{"a second conversation is still opening", func(_ *testing.T, d *DashboardState) func() {
			d.ReportOpening("session-1", opening)
			d.ReportOpening("session-2", opening)
			return func() { d.ReportChatAttachmentResult("session-1", nil, true) }
		}, opening},
		{"the Git identity is read", func(_ *testing.T, d *DashboardState) func() {
			d.RequireGitIdentityCheck()
			d.GateLaunchOnGitIdentity(DashboardActionNone{})
			d.GateLaunchOnGitIdentity(DashboardActionNone{})
			return func() { d.ApplyGitIdentityCheck(identity, nil) }
		}, ""},
		{"a profile is selected after its wizard closed", func(t *testing.T, d *DashboardState) func() {
			generation, _ := requestTargetPageCheck(t, d)
			d.CancelModal()
			return func() { d.ApplyProviderProfileSelection(generation, "claude-1", nil) }
		}, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			dashboard := newDashboard(t)
			end := test.begin(t, dashboard)
			if notice, _ := dashboard.Notice(); notice == "" {
				t.Fatal("the operation shows no notice")
			}
			end()
			if notice, _ := dashboard.Notice(); notice != test.after {
				t.Errorf("notice %q after the end, want %q", notice, test.after)
			}

			dashboard = newDashboard(t)
			end = test.begin(t, dashboard)
			dashboard.SetNotice("Copied.")
			end()
			if notice, _ := dashboard.Notice(); notice != "Copied." {
				t.Errorf("the end changed another operation's notice to %q", notice)
			}
		})
	}
}

func TestRuntimeReviewProjectionRestoresAndRemovesSessionActivity(t *testing.T) {
	dashboard := dashboardWithSession(stoppedSession())
	review := wiretypes.RuntimeReviewView{
		ReviewID:  "",
		Roots:     []string{},
		SessionID: "session-1",
		Questions: nil,
		Phase:     core.TurnReviewPhaseLaunchingReviewer{},
		Roles:     []core.RoleStatus{},
		Status:    "starting the reviewer…",
	}

	verdict := dashboard.verdict("session-1")
	verdict.Working = true
	dashboard.setSessionVerdict("session-1", verdict)
	dashboard.SetSessionReviews([]wiretypes.RuntimeReviewView{review})
	if len(dashboard.sessionReviews("session-1")) == 0 {
		t.Fatal("the review should be listed")
	}

	// A session keeps every review it has open: a settled one does not hide
	// the one still working, and the row shows the working one.
	settled := review
	settled.ReviewID = "review-a"
	settled.Roots = []string{"/workspace/a"}
	settled.Phase = core.TurnReviewPhaseVerdict{Verdict: core.ReviewVerdictFindings{Synthesis: "[P2] weak test"}}
	dashboard.SetSessionReviews([]wiretypes.RuntimeReviewView{settled, review})
	if got := len(dashboard.sessionReviews("session-1")); got != 2 {
		t.Fatalf("reviews = %d, want 2", got)
	}
	if label, ok := reviewStatusLabel(dashboard.sessionReviews("session-1")); !ok || label != "Reviewing" {
		t.Fatalf("status label = %q, %v", label, ok)
	}

	// Runtime snapshots are complete projections: an empty replacement
	// closes the badge rather than leaving the previous review stuck.
	verdict.Working = false
	dashboard.setSessionVerdict("session-1", verdict)
	dashboard.SetSessionReviews(nil)
	if len(dashboard.sessionReviews("session-1")) != 0 {
		t.Fatal("an empty projection should close every review")
	}
}

// The dashboard and every other view (chat, background workers) share one
// notifications bar: a clone installed with ShareNotices sees what the
// dashboard sets, and the dashboard sees what the clone sets.
//
// Hard-won: f3705cca23cc: background notices were invisible in chat because each view had its own slot.
func TestASharedNoticeIsVisibleThroughEveryCloneOfTheHandle(t *testing.T) {
	dashboard := NewDashboardState(config(), core.StateState{}, map[string]wiretypes.ProfileQuota{})
	shared := chat.NewNotices()
	dashboard.ShareNotices(shared)

	dashboard.SetNotice("Background import finished")
	if notice, ok := shared.Current(); !ok || notice != "Background import finished" {
		t.Fatalf("shared notice = %q, %v", notice, ok)
	}

	shared.ClearAny()
	if notice, ok := dashboard.Notice(); ok {
		t.Fatalf("notice = %q, want none", notice)
	}

	shared.Set("Quota refresh finished")
	if notice, ok := dashboard.Notice(); !ok || notice != "Quota refresh finished" {
		t.Fatalf("notice = %q, %v", notice, ok)
	}
}

func TestUnreadCountUsesLogicalAgentPositionsAfterTheDetachCursor(t *testing.T) {
	session := stoppedSession()
	session.State = core.SessionStateRunning
	dashboard := dashboardWithSession(session)
	applyMaterializedTranscript(dashboard, []*core.TranscriptItem{
		agentMessage(1, "first message"),
		thought(3, "thinking"),
		agentMessage(4, "second message"),
	})

	if got := ingestDetail(t, dashboard, "session-1").unreadAgentMessages; got != 2 {
		t.Fatalf("unread agent messages = %d, want 2", got)
	}

	state := *dashboard.state.Get()
	ingestSetViewedThrough(t, &state, "session-1", 1)
	dashboard.SetState(state)
	if got := ingestDetail(t, dashboard, "session-1").unreadAgentMessages; got != 1 {
		t.Fatalf("unread agent messages = %d, want 1", got)
	}

	state = *dashboard.state.Get()
	ingestSetViewedThrough(t, &state, "session-1", 4)
	dashboard.SetState(state)
	if got := ingestDetail(t, dashboard, "session-1").unreadAgentMessages; got != 0 {
		t.Fatalf("unread agent messages = %d, want 0", got)
	}
}

func TestPendingQuestionOrdinalStaysPairedWhenANewerSummaryArrives(t *testing.T) {
	session := materializedSessionFor("session-1", nil)
	session.AppliedEventOrdinal = 5
	request, err := core.ElicitationRequestFromACPParams("request-1", json.RawMessage(`{
		"mode": "form",
		"sessionId": "session-1",
		"message": "Choose a path",
		"requestedSchema": {
			"type": "object",
			"properties": {"path": {"type": "string"}}
		}
	}`))
	if err != nil {
		t.Fatalf("valid test question: %v", err)
	}
	session.PendingElicitations = []core.ElicitationRequest{request}
	dashboard := dashboardWithSession(runningSession())
	dashboard.ApplyMaterializedSession(&session)
	if ordinal, _, ok := dashboard.PendingElicitations("session-1"); !ok || ordinal != 5 {
		t.Fatalf("pending ordinal = %d, %v, want 5", ordinal, ok)
	}

	summary := core.MaterializedSessionSummary{
		SessionID:                         "session-1",
		AppliedEventOrdinal:               6,
		Execution:                         core.MaterializedExecutionStateIdle{},
		AgentMessageLatestContentOrdinals: []uint64{},
		InterruptionEventOrdinals:         []uint64{},
	}
	dashboard.ApplyPreparedMaterializedSessionSummary(PreparedMaterializedSessionSummaryFromMaterialized(summary, 0))
	if ordinal, _, ok := dashboard.PendingElicitations("session-1"); !ok || ordinal != 5 {
		t.Fatalf("pending ordinal = %d, %v, want 5", ordinal, ok)
	}
}

func TestAdjacentInterruptionMarkersKeepEachOrdinalForUnreadTracking(t *testing.T) {
	session := stoppedSession()
	session.State = core.SessionStateRunning
	dashboard := dashboardWithSession(session)
	materialized := materializedSessionFor("session-1", []*core.TranscriptItem{workInterruption(3), workInterruption(4)})
	materialized.AppliedEventOrdinal = 4
	dashboard.ApplyMaterializedSession(&materialized)

	detail := ingestDetail(t, dashboard, "session-1")
	if !slices.Equal(detail.interruptionEventOrdinals, []uint64{3, 4}) {
		t.Fatalf("interruption ordinals = %v, want [3 4]", detail.interruptionEventOrdinals)
	}
	if detail.unreadInterruptions != 2 {
		t.Fatalf("unread interruptions = %d, want 2", detail.unreadInterruptions)
	}

	state := *dashboard.state.Get()
	ingestSetViewedThrough(t, &state, "session-1", 3)
	dashboard.SetState(state)
	if got := ingestDetail(t, dashboard, "session-1").unreadInterruptions; got != 1 {
		t.Fatalf("reading through the older marker leaves the newer ordinal unread: unread = %d, want 1", got)
	}
}

func TestMaterializedMessageUpdateDoesNotDuplicateUnreadCount(t *testing.T) {
	session := stoppedSession()
	session.State = core.SessionStateRunning
	dashboard := dashboardWithSession(session)
	initial := materializedSessionFor("session-1", []*core.TranscriptItem{agentMessage(1, "first ")})
	initial.QueuedPrompts = append(initial.QueuedPrompts, core.MaterializedQueuedPrompt{
		CommandID:  "queued-1",
		Kind:       core.QueuedCommandKindPrompt{},
		Content:    []any{map[string]any{"type": "text", "text": "next task"}},
		QueuedAtMs: 0,
	})
	dashboard.ApplyMaterializedSession(&initial)

	state := *dashboard.state.Get()
	ingestSetViewedThrough(t, &state, "session-1", 1)
	dashboard.SetState(state)
	if got := ingestDetail(t, dashboard, "session-1").unreadAgentMessages; got != 0 {
		t.Fatalf("unread agent messages = %d, want 0", got)
	}

	updated := agentMessage(1, "first continuation")
	ordinal := uint64(2)
	updated.LatestContentEventOrdinal = &ordinal
	updated.LastChangedAtMs = 2_000
	projection := materializedSessionFor("session-1", []*core.TranscriptItem{updated})
	projection.AppliedEventOrdinal = 2
	dashboard.ApplyMaterializedSession(&projection)

	detail := ingestDetail(t, dashboard, "session-1")
	if detail.unreadAgentMessages != 1 {
		t.Fatalf("unread agent messages = %d, want 1", detail.unreadAgentMessages)
	}
	if got := ingestText(detail.lastAgentMessage); got != "first continuation" {
		t.Fatalf("last agent message = %q", got)
	}
	if len(detail.queuedPrompts) != 0 {
		t.Fatalf("queued prompts = %v, want none", detail.queuedPrompts)
	}

	state = *dashboard.state.Get()
	ingestSetViewedThrough(t, &state, "session-1", 2)
	dashboard.SetState(state)
	if got := ingestDetail(t, dashboard, "session-1").unreadAgentMessages; got != 0 {
		t.Fatalf("unread agent messages = %d, want 0", got)
	}
}

func TestPreparedMaterializedSessionDropsStaleOrdinals(t *testing.T) {
	session := stoppedSession()
	session.State = core.SessionStateRunning
	dashboard := dashboardWithSession(session)
	latest := materializedSessionFor("session-1", []*core.TranscriptItem{agentMessage(2, "latest")})
	latest.AppliedEventOrdinal = 2
	stale := materializedSessionFor("session-1", []*core.TranscriptItem{agentMessage(1, "stale")})
	stale.AppliedEventOrdinal = 1

	if !dashboard.ApplyPreparedMaterializedSession(PreparedMaterializedSessionDetailFromMaterialized(latest, 0, MaterializedProjectionCache{})) {
		t.Fatal("the latest projection should apply")
	}
	if dashboard.ApplyPreparedMaterializedSession(PreparedMaterializedSessionDetailFromMaterialized(stale, 0, MaterializedProjectionCache{})) {
		t.Fatal("a stale projection must not apply")
	}

	if got := ingestText(ingestDetail(t, dashboard, "session-1").lastAgentMessage); got != "latest" {
		t.Fatalf("last agent message = %q, want latest", got)
	}
}

func TestStoredSummaryRestoresDashboardMessagesWithoutMarkingTranscriptReady(t *testing.T) {
	session := stoppedSession()
	session.State = core.SessionStateRunning
	session.ViewedThroughEventOrdinal = 3
	dashboard := dashboardWithSession(session)
	activity := int64(8_000)
	summary := core.MaterializedSessionSummary{
		SessionID:                         "session-1",
		AppliedEventOrdinal:               7,
		LastActivityAtMs:                  &activity,
		Execution:                         core.MaterializedExecutionStateRunning{StartedAtMs: 4_000},
		SessionTitle:                      ingestString("Persisted title"),
		LastAgentMessage:                  ingestString("Persisted answer"),
		LastUserMessage:                   ingestString("Persisted question"),
		LastAgentMessageFollowsLastUser:   true,
		AgentMessageLatestContentOrdinals: []uint64{2, 5, 7},
		InterruptionEventOrdinals:         []uint64{6},
	}

	if !dashboard.ApplyPreparedMaterializedSessionSummary(PreparedMaterializedSessionSummaryFromMaterialized(summary, 3)) {
		t.Fatal("the summary should apply")
	}

	detail := ingestDetail(t, dashboard, "session-1")
	if got := ingestText(detail.lastUserMessage); got != "Persisted question" {
		t.Fatalf("last user message = %q", got)
	}
	if got := ingestText(detail.lastAgentMessage); got != "Persisted answer" {
		t.Fatalf("last agent message = %q", got)
	}
	if detail.unreadAgentMessages != 2 {
		t.Fatalf("unread agent messages = %d, want 2", detail.unreadAgentMessages)
	}
	if detail.unreadInterruptions != 1 {
		t.Fatalf("unread interruptions = %d, want 1", detail.unreadInterruptions)
	}
	if !detail.lastAgentMessageFollowsLastUser {
		t.Fatal("the answer should follow the question")
	}
	if detail.currentTurnStartedAt == nil || *detail.currentTurnStartedAt != 4 {
		t.Fatalf("turn start = %v, want 4", detail.currentTurnStartedAt)
	}
	if detail.transcriptHydration != TranscriptHydrationSummary {
		t.Fatalf("hydration = %v, want summary", detail.transcriptHydration)
	}
	if detail.transcript != nil {
		t.Fatal("a summary must not carry a transcript")
	}
}

// Hard-won: e3e9d9fc21: the TUI named sessions from its own transcript copy, so its names disagreed with the web viewer's.
func TestDashboardNamesASessionOnlyFromTheDaemonRecord(t *testing.T) {
	dashboard := dashboardWithSession(runningSession())
	summary := core.MaterializedSessionSummary{
		SessionID:                         "session-1",
		AppliedEventOrdinal:               1,
		Execution:                         core.MaterializedExecutionStateIdle{},
		SessionTitle:                      ingestString("Transcript title"),
		AgentMessageLatestContentOrdinals: []uint64{},
		InterruptionEventOrdinals:         []uint64{},
	}
	if !dashboard.ApplyPreparedMaterializedSessionSummary(PreparedMaterializedSessionSummaryFromMaterialized(summary, 0)) {
		t.Fatal("the summary should apply")
	}
	materialized := materializedSessionFor("session-1", []*core.TranscriptItem{agentMessage(2, "done")})
	materialized.SessionTitle = ingestString("Transcript title")
	dashboard.ApplyMaterializedSession(&materialized)

	lines := drawn(dashboard, 120, 40)
	if !slices.ContainsFunc(lines, func(line string) bool { return strings.Contains(line, "ACP pretty name") }) {
		t.Fatalf("the record's name is missing:\n%s", strings.Join(lines, "\n"))
	}
	if slices.ContainsFunc(lines, func(line string) bool { return strings.Contains(line, "Transcript title") }) {
		t.Fatalf("the transcript's title must not name the session:\n%s", strings.Join(lines, "\n"))
	}
}

func TestLateStartupSummaryDoesNotEraseLiveToolPreviewAtTheSameFrontier(t *testing.T) {
	dashboard := dashboardWithSession(runningSession())
	snapshot := materializedSessionFor("session-1", []*core.TranscriptItem{thought(2, "Checking files")})
	dashboard.ApplyMaterializedSession(&snapshot)
	summary := core.MaterializedSessionSummary{
		SessionID:                         "session-1",
		AppliedEventOrdinal:               snapshot.AppliedEventOrdinal,
		LastActivityAtMs:                  snapshot.LastActivityAtMs,
		Execution:                         snapshot.Execution,
		AgentMessageLatestContentOrdinals: []uint64{},
		InterruptionEventOrdinals:         []uint64{},
	}
	if dashboard.ApplyPreparedMaterializedSessionSummary(PreparedMaterializedSessionSummaryFromMaterialized(summary, 0)) {
		t.Fatal("a summary at the same frontier must not apply")
	}
	if got := ingestText(ingestDetail(t, dashboard, "session-1").latestAgentActivityAfterLastUser); got != "Checking files" {
		t.Fatalf("latest activity = %q", got)
	}
}

func TestStoredSummaryElidesHiddenContextFromTheUserPreview(t *testing.T) {
	dashboard := dashboardWithSession(stoppedSession())
	activity := int64(2_000)
	summary := core.MaterializedSessionSummary{
		SessionID:           "session-1",
		AppliedEventOrdinal: 2,
		LastActivityAtMs:    &activity,
		Execution:           core.MaterializedExecutionStateIdle{},
		LastUserMessage: ingestString("<hel-project-memory>private</hel-project-memory>\n" +
			"Visible question"),
		AgentMessageLatestContentOrdinals: []uint64{},
		InterruptionEventOrdinals:         []uint64{},
	}

	if !dashboard.ApplyPreparedMaterializedSessionSummary(PreparedMaterializedSessionSummaryFromMaterialized(summary, 0)) {
		t.Fatal("the summary should apply")
	}

	if got := ingestText(ingestDetail(t, dashboard, "session-1").lastUserMessage); got != "Visible question" {
		t.Fatalf("last user message = %q", got)
	}
}

// setAgentText rewrites one agent message the way the projection does: the
// item is copied, so every other handle in the transcript survives.
func setAgentText(item **core.TranscriptItem, text string, contentOrdinal uint64) {
	copied := **item
	chunk, err := json.Marshal(map[string]any{"content": map[string]any{"type": "text", "text": text}})
	if err != nil {
		panic(err)
	}
	copied.Body = core.TranscriptBodyAgent{Chunks: []json.RawMessage{chunk}, Streaming: false}
	copied.LatestContentEventOrdinal = &contentOrdinal
	copied.LastChangedAtMs = int64(contentOrdinal) * 1_000
	*item = &copied
}

// The projection reuses per-item results across updates, so every shape of
// transcript change must land where a full rescan would.
func TestIncrementalProjectionMatchesAFullRescanThroughTranscriptChanges(t *testing.T) {
	const viewedThroughEventOrdinal = 1
	// One transcript, changed the way the projection changes it: items are
	// appended, and an item that changes is replaced by a copy while the
	// rest keep their handles.
	transcript := []*core.TranscriptItem{}
	updates := [][]*core.TranscriptItem{slices.Clone(transcript)}
	transcript = append(transcript, agentMessage(1, "first"), thought(2, "thinking"))
	updates = append(updates, slices.Clone(transcript))
	transcript = append(transcript, agentMessage(3, "answer"))
	updates = append(updates, slices.Clone(transcript))
	// More content streams into the tail message.
	setAgentText(&transcript[2], "answer, at length", 4)
	updates = append(updates, slices.Clone(transcript))
	// The tail message loses its text, so the previous answer no longer holds
	// and the earlier items have to decide it.
	setAgentText(&transcript[2], "   ", 5)
	updates = append(updates, slices.Clone(transcript))
	// An item inside the unchanged prefix changes.
	setAgentText(&transcript[0], "first, corrected", 6)
	updates = append(updates, slices.Clone(transcript))
	transcript = append(transcript, workInterruption(7))
	updates = append(updates, slices.Clone(transcript))
	// `/clear` starts a new conversation; the earlier messages stay in the
	// transcript but leave the dashboard preview.
	boundary := transcriptItem(8, core.TranscriptBodySystem{Text: "Context cleared"})
	boundary.StableID = core.ContextBoundaryPrefix + "clear-1"
	transcript = append(transcript, boundary)
	clearedUpdate := len(updates)
	updates = append(updates, slices.Clone(transcript))
	transcript = append(transcript, agentMessage(9, "fresh start"))
	updates = append(updates, slices.Clone(transcript))
	// A restore rebuilds every item, sharing no handles.
	transcript = []*core.TranscriptItem{agentMessage(1, "restored"), agentMessage(2, "and again")}
	updates = append(updates, slices.Clone(transcript))
	// A checkpoint restore leaves a shorter transcript.
	transcript = transcript[:1]
	updates = append(updates, transcript)
	// Items share an ID: a thought, then an agent message without text, then
	// one with text. The first agent message answers for the ID.
	shared := []*core.TranscriptItem{thought(2, "thinking"), agentMessage(3, ""), agentMessage(4, "a repeat")}
	for _, item := range shared {
		item.StableID = "shared"
	}
	transcript = append(slices.Clone(transcript), shared...)
	updates = append(updates, slices.Clone(transcript))
	// The first of them goes away, and the next one answers.
	updates = append(updates, slices.Delete(slices.Clone(transcript), 2, 3))

	cache := MaterializedProjectionCache{}
	for index, transcript := range updates {
		session := materializedSessionFor("session-1", transcript)
		incremental := PreparedMaterializedSessionDetailFromMaterialized(session, viewedThroughEventOrdinal, cache)
		rescanned := PreparedMaterializedSessionDetailFromMaterialized(session, viewedThroughEventOrdinal, MaterializedProjectionCache{})
		if ingestText(incremental.lastAgentMessage) != ingestText(rescanned.lastAgentMessage) {
			t.Fatalf("last agent message after update %d: %q, want %q", index,
				ingestText(incremental.lastAgentMessage), ingestText(rescanned.lastAgentMessage))
		}
		if !slices.Equal(incremental.agentMessageLatestContentOrdinals, rescanned.agentMessageLatestContentOrdinals) {
			t.Fatalf("agent ordinals after update %d: %v, want %v", index,
				incremental.agentMessageLatestContentOrdinals, rescanned.agentMessageLatestContentOrdinals)
		}
		if incremental.unreadAgentMessages != rescanned.unreadAgentMessages {
			t.Fatalf("unread count after update %d: %d, want %d", index,
				incremental.unreadAgentMessages, rescanned.unreadAgentMessages)
		}
		if !slices.Equal(incremental.interruptionEventOrdinals, rescanned.interruptionEventOrdinals) {
			t.Fatalf("interruption ordinals after update %d: %v, want %v", index,
				incremental.interruptionEventOrdinals, rescanned.interruptionEventOrdinals)
		}
		if incremental.unreadInterruptions != rescanned.unreadInterruptions {
			t.Fatalf("unread interruption count after update %d: %d, want %d", index,
				incremental.unreadInterruptions, rescanned.unreadInterruptions)
		}
		// Finding a message by its ID answers as a scan of the entries does.
		projection := &incremental.projection
		ids := []string{"absent"}
		for _, item := range transcript {
			ids = append(ids, item.StableID)
		}
		for _, id := range ids {
			var want string
			first := slices.IndexFunc(projection.convertedEntries.Range(0, projection.convertedEntries.Len()), func(entry core.ChatEntry) bool {
				return entry.Role == core.ChatRoleAgent && entry.Source.Item.StableID == id
			})
			if first >= 0 {
				want = projection.convertedEntries.At(first).Text
			}
			if got, found := projection.agentMessageText(id); got != want || found != (first >= 0) {
				t.Fatalf("message %s after update %d: %q, %t, want %q, %t", id, index, got, found, want, first >= 0)
			}
		}
		if index == clearedUpdate {
			if incremental.lastAgentMessage != nil || incremental.lastUserMessage != nil ||
				incremental.latestAgentActivityAfterLastUser != nil {
				t.Fatalf("the cleared conversation still previews: %q, %q, %q",
					ingestText(incremental.lastAgentMessage), ingestText(incremental.lastUserMessage),
					ingestText(incremental.latestAgentActivityAfterLastUser))
			}
		}
		if index == clearedUpdate+1 {
			if got := ingestText(incremental.lastAgentMessage); got != "fresh start" {
				t.Fatalf("last agent message after the clear = %q, want fresh start", got)
			}
		}
		cache = incremental.projection
	}
}

func TestProjectionCacheKeepsTerminalDiffstatsAcrossUnrelatedUpdates(t *testing.T) {
	call := core.OpaqueToolCallFromValue(json.RawMessage(`{
		"toolCallId": "edit",
		"title": "Edit src/lib.rs",
		"status": "completed",
		"content": [{
			"type": "diff",
			"path": "/workspace/src/lib.rs",
			"oldText": "alpha\n",
			"newText": "alpha\nbeta\n"
		}]
	}`))
	tool := &core.TranscriptItem{
		StableID:        "tool:edit",
		Position:        1,
		CreatedAtMs:     1,
		LastChangedAtMs: 2,
		Body:            core.TranscriptBodyTool{Call: call},
	}
	first := PreparedMaterializedSessionDetailFromMaterialized(
		materializedSessionFor("session-1", []*core.TranscriptItem{tool}),
		0,
		MaterializedProjectionCache{},
	)
	if got := len(first.projection.toolDiffstats); got != 1 {
		t.Fatalf("tool diffstats = %d, want 1", got)
	}

	second := PreparedMaterializedSessionDetailFromMaterialized(
		materializedSessionFor("session-1", []*core.TranscriptItem{tool, agentMessage(2, "unrelated update")}),
		0,
		first.projection,
	)
	if got := len(second.projection.toolDiffstats); got != 1 {
		t.Fatalf("tool diffstats = %d, want 1", got)
	}
	lines := second.transcript.BrowserTranscript(nil).Entries[0].Lines
	if want := []string{"Edit lib.rs", "/workspace/src/lib.rs  +1 −0"}; !slices.Equal(lines, want) {
		t.Fatalf("lines = %q, want %q", lines, want)
	}
}

// Hard-won: e063b7f41d77: sessions without a user row showed an empty sidebar preview despite live activity.
func TestTranscriptWithoutUserEntriesKeepsAgentActivityForTheSidebar(t *testing.T) {
	dashboard := dashboardWithSession(runningSession())
	applyMaterializedTranscript(dashboard, []*core.TranscriptItem{thought(2, "Checking the workspace")})
	detail := ingestDetail(t, dashboard, "session-1")
	if detail.lastUserMessage != nil {
		t.Fatalf("last user message = %q, want none", *detail.lastUserMessage)
	}
	if got := ingestText(detail.latestAgentActivityAfterLastUser); got != "Checking the workspace" {
		t.Fatalf("latest activity = %q", got)
	}
	applyMaterializedTranscript(dashboard, []*core.TranscriptItem{agentMessage(3, "The checks passed")})
	detail = ingestDetail(t, dashboard, "session-1")
	if detail.lastUserMessage != nil {
		t.Fatalf("last user message = %q, want none", *detail.lastUserMessage)
	}
	if !detail.lastAgentMessageFollowsLastUser {
		t.Fatal("an answer with no question follows the last user message")
	}
	if got := ingestText(detail.lastAgentMessage); got != "The checks passed" {
		t.Fatalf("last agent message = %q", got)
	}
}

// The transcript keeps an agent's and a user's exact text, so a message that
// draws nothing (it only resets the colour or closes a bidirectional run)
// must not become the Sessions preview and hide the reply, thought or prompt
// before it.
func TestAMessageThatDrawsNothingDoesNotReplaceTheSessionPreview(t *testing.T) {
	dashboard := dashboardWithSession(runningSession())
	applyMaterializedTranscript(dashboard, []*core.TranscriptItem{
		thought(2, "Checking the workspace"), thought(3, "\x1b[0m\u202c"),
	})
	if got := ingestText(ingestDetail(t, dashboard, "session-1").latestAgentActivityAfterLastUser); got != "Checking the workspace" {
		t.Fatalf("latest activity = %q", got)
	}
	applyMaterializedTranscript(dashboard, []*core.TranscriptItem{
		agentMessage(4, "The \x1b[1mchecks\x1b[0m passed"), agentMessage(5, "\x1b[0m\u202c \r\n"),
	})
	if got := ingestText(ingestDetail(t, dashboard, "session-1").lastAgentMessage); got != "The \x1b[1mchecks\x1b[0m passed" {
		t.Fatalf("last agent message = %q", got)
	}
	prompt := func(position uint64, text string) *core.TranscriptItem {
		encoded, _ := json.Marshal(map[string]string{"type": "text", "text": text})
		return transcriptItem(position, core.TranscriptBodyUser{Content: []json.RawMessage{encoded}})
	}
	applyMaterializedTranscript(dashboard, []*core.TranscriptItem{
		prompt(6, "Fix \x1b[1mthis\x1b[0m"), prompt(7, "\x1b[0m\u202c"),
	})
	if got := ingestText(ingestDetail(t, dashboard, "session-1").lastUserMessage); got != "Fix \x1b[1mthis\x1b[0m" {
		t.Fatalf("last user message = %q", got)
	}
	// A line break ends a title sequence the agent left open, so the answer
	// after it is what the Sessions row shows.
	var preview OutputPreviewCache
	rows := preview.rows("", "\x1b]0;title\nThe answer", 40)
	if len(rows) != 1 || strings.TrimSpace(rows[0].String()) != "The answer" {
		t.Fatalf("preview rows = %q", rows)
	}
}

func TestMaterializedIdleStateClearsAStaleTurnClock(t *testing.T) {
	dashboard := dashboardWithSession(stoppedSession())
	running := core.MaterializedSessionEmpty("session-1")
	running.Execution = core.MaterializedExecutionStateRunning{StartedAtMs: 1_000_000}
	dashboard.ApplyMaterializedSession(&running)
	idle := core.MaterializedSessionEmpty("session-1")
	dashboard.ApplyMaterializedSession(&idle)

	if started := ingestDetail(t, dashboard, "session-1").currentTurnStartedAt; started != nil {
		t.Fatalf("turn start = %d, want none", *started)
	}
}

func TestFailedClosingRecordIsRecoveryStatusNotAnActiveTransition(t *testing.T) {
	session := stoppedSession()
	session.State = core.SessionStateClosing
	session.LastError = ingestString("checkpoint copy failed")
	dashboard := dashboardWithSession(session)

	if kind := dashboard.TransitionKind("session-1"); kind != nil {
		t.Fatalf("transition = %v, want none", *kind)
	}
	kind := dashboard.TransitionFailureKind("session-1")
	if kind == nil {
		t.Fatal("failure kind = none, want suspending")
	}
	if *kind != core.SessionTransitionKindSuspending {
		t.Fatalf("failure kind = %v, want suspending", *kind)
	}
}

func TestApplyMaterializedSessionHidesQueuedMailboxWakes(t *testing.T) {
	dashboard := dashboardWithSession(stoppedSession())
	session := core.MaterializedSessionEmpty("session-1")
	session.QueuedPrompts = []core.MaterializedQueuedPrompt{
		{CommandID: "mailbox-wake-12345678", Kind: core.QueuedCommandKindPrompt{}, Content: []any{}, QueuedAtMs: 1},
		{CommandID: "user-prompt-1", Kind: core.QueuedCommandKindPrompt{}, Content: []any{map[string]any{"type": "text", "text": "hello"}}, QueuedAtMs: 2},
		{CommandID: core.RestartContinuationID("mailbox-wake-12345678"), Kind: core.QueuedCommandKindPrompt{}, Content: []any{}, QueuedAtMs: 3},
	}
	dashboard.ApplyMaterializedSession(&session)

	queued := ingestDetail(t, dashboard, "session-1").queuedPrompts
	if len(queued) != 1 || queued[0].ID != "user-prompt-1" || queued[0].Text != "hello" {
		t.Fatalf("dashboard queued prompts = %#v", queued)
	}
}

// The row's "You: …" line shows the user's reply to a question in the reader's
// language, and a typed prompt as it was typed.
func TestTheLastMessagePreviewWordsAReplyInTheReadersLanguage(t *testing.T) {
	l10n.Configure("fr")
	t.Cleanup(func() { l10n.Configure("") })
	words := l10n.MsgC("question reply", "Skipped")
	content := []json.RawMessage{json.RawMessage(`{"type":"text","text":"Skipped"}`)}
	reply := transcriptItem(3, core.TranscriptBodyUser{Content: content, Words: &words})
	dashboard := dashboardWithSession(runningSession())
	applyMaterializedTranscript(dashboard, []*core.TranscriptItem{reply})
	if got := ingestText(ingestDetail(t, dashboard, "session-1").lastUserMessage); got != "Ignoré" {
		t.Fatalf("the reply's preview = %q", got)
	}
	applyMaterializedTranscript(dashboard, []*core.TranscriptItem{transcriptItem(4, core.TranscriptBodyUser{Content: content})})
	if got := ingestText(ingestDetail(t, dashboard, "session-1").lastUserMessage); got != "Skipped" {
		t.Fatalf("the typed prompt's preview = %q", got)
	}
}

func TestMirrorVerdictsPreserveRawSnapshotAndLocalEdits(t *testing.T) {
	d := dashboardWithSession(runningSession())
	raw := *d.state.Get()
	id := "session-1"
	ms := int64(123)
	verdict := d.verdict(id)
	verdict.PublishedMirrorAtMs = &ms
	visits := d.reconciliationVisits
	derived := d.sessionFacts().derivations
	d.setSessionVerdict(id, verdict)
	row := d.state.Get().Sessions.GetShared(id)
	if row.PublishedMirrorAtMs != &ms || row != d.presentedRecords.GetShared(id) || d.durableRecords.GetShared(id) != raw.Sessions.GetShared(id) {
		t.Fatal("mirror overlay lost snapshot sharing")
	}
	rev := d.state.Revision()
	verdict.NeedsPerson = !verdict.NeedsPerson
	d.setSessionVerdict(id, verdict)
	if d.state.Revision() != rev || d.sessionFactsField.derivations != derived {
		t.Fatal("verdict eagerly rebuilt state or facts")
	}
	d.SetState(raw)
	if d.reconciliationVisits != visits || d.state.Get().Sessions.GetShared(id) != row {
		t.Fatal("unchanged mirror reconciled")
	}
	local := *row
	local.Title = "optimistic"
	d.state.Mut().Sessions.Insert(id, local)
	d.SetSessionVerdicts(core.NewSnapshotMap[string, wiretypes.SessionVerdict]())
	if d.state.Get().Sessions.GetShared(id).PublishedMirrorAtMs != nil {
		t.Fatal("removed verdict retained mirror")
	}
	d.SetState(raw)
	if d.state.Get().Sessions.GetShared(id).Title != row.Title {
		t.Fatal("mirror patch hid optimistic edit")
	}
}

func TestSummaryCandidatesAndSparseWorkspaceBadges(t *testing.T) {
	d, parent := dashboardWithOneSubagent()
	derived := d.sessionFacts().derivations
	mutableSessionDetail(d, parent).lastAgentMessage = new(string)
	d.ReviewerCountsFor(parent)
	if d.SubagentCountFor(parent) != 1 || d.sessionFactsField.derivations != derived {
		t.Fatal("child counts rebuilt session facts")
	}
	workspace := core.DefaultWorkspaceID
	d.activeWorkspaceID.Set(&workspace)
	d.childWorkspace.Set(&ChildWorkspace{ParentID: parent})
	state := d.state.Mut()
	child := *state.Sessions.GetShared("child-session")
	child.State = stoppedSession().State
	child.ViewedThroughEventOrdinal = 7
	state.Sessions.Insert(child.ID, child)
	failed := stoppedSession()
	failed.ID = "failed"
	state.Sessions.Insert(failed.ID, failed)
	foreign := runningSession()
	foreign.ID = "foreign"
	foreign.WorkspaceID = "other"
	foreign.ViewedThroughEventOrdinal = 9
	state.Sessions.Insert(foreign.ID, foreign)
	native := runningSession()
	native.ID = "native"
	state.Sessions.Insert(native.ID, native)
	(*d.nativeAgents.Mut())[native.ID] = &NativeAgentPane{}
	d.SetCurrentSession(&foreign.ID)
	want := map[string]uint64{parent: state.Sessions.GetShared(parent).ViewedThroughEventOrdinal, child.ID: 7, foreign.ID: 9}
	if got := d.WantedSummarySessions(); !reflect.DeepEqual(got, want) {
		t.Fatalf("wanted summaries %v, expected %v", got, want)
	}
	d.SetSessionAttentionFor(failed.ID, core.SessionAttentionFailed)
	d.SetSessionAttentionFor(child.ID, core.SessionAttentionFailed)
	if level, n, ok := d.workspaceAttentionSummary(workspace); !ok || level != AttentionLevelFailed || n != 1 {
		t.Fatalf("failed badge %v %v %v", level, n, ok)
	}
	d.SetSessionAttentionFor(failed.ID, core.SessionAttentionNeedsInput)
	d.SetNotificationCards(nil)
	if level, n, ok := d.workspaceAttentionSummary(workspace); !ok || level != AttentionLevelWaiting || n != 1 {
		t.Fatalf("waiting badge %v %v %v", level, n, ok)
	}
	cards := core.NewSnapshotMap[string, wiretypes.NotificationCard]()
	d.SetNotificationCards(&cards)
	if _, _, ok := d.workspaceAttentionSummary(workspace); ok {
		t.Fatal("shared question remained after card removal")
	}
}

func TestToolDiffstatCacheIncludesNegativeResults(t *testing.T) {
	project := func(item *core.TranscriptItem, previous MaterializedProjectionCache) MaterializedProjectionCache {
		return PreparedMaterializedSessionDetailFromMaterialized(materializedSessionFor("session-1", []*core.TranscriptItem{item}), 0, previous).projection
	}
	tool := &core.TranscriptItem{StableID: "tool:edit", Position: 1, CreatedAtMs: 1, LastChangedAtMs: 2, Body: core.TranscriptBodyTool{Call: core.OpaqueToolCallFromValue(json.RawMessage(`{"toolCallId":"edit","title":"Edit","status":"in_progress"}`))}}
	first := project(tool, MaterializedProjectionCache{})
	key := toolDiffstatKey{item: tool, stableID: tool.StableID, lastChangedAtMs: 2}
	if stats, ok := first.toolDiffstats[key]; !ok || stats != nil {
		t.Fatal("missing cached negative result")
	}
	// Mark the cached empty result so a second decode (which returns nil)
	// would be observable.
	first.toolDiffstats[key] = []string{}
	if project(tool, first).toolDiffstats[key] == nil {
		t.Fatal("unchanged non-diff tool decoded again")
	}
	completed := *tool
	completed.Body = core.TranscriptBodyTool{Call: core.OpaqueToolCallFromValue(json.RawMessage(`{"toolCallId":"edit","title":"Edit","status":"completed","content":[{"type":"diff","path":"/file","oldText":"a","newText":"b"}]}`))}
	for _, ms := range []int64{2, 3} {
		next := completed
		next.LastChangedAtMs = ms
		result := project(&next, first)
		if len(result.toolDiffstats[toolDiffstatKey{item: &next, stableID: next.StableID, lastChangedAtMs: ms}]) == 0 {
			t.Fatalf("completion at %d retained negative", ms)
		}
	}
}
