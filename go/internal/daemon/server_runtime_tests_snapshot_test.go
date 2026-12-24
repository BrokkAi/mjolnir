// Tests of mj-daemon/src/server_runtime/tests.rs (module path
// mj_daemon::server_runtime::tests) lines 1816-1929, 2543-2632, 2634-2685 and
// 2937-3381 that read what a published viewer snapshot says: launch
// availability, quota readings, failed launches, workspace tabs, a reviewer's
// question, a child worker's turn, and the verdicts of a session row.

package daemon

import (
	"encoding/json"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// emptyPhoneViews is `&PhoneSessionViews { .. }` with every view empty: the
// fixture of the tests that read only what the controller itself says.
func emptyPhoneViews() *phoneSessionViews {
	return &phoneSessionViews{
		nativeAgents:   map[string][]core.NativeAgent{},
		conversations:  &core.SnapshotMap[string, conversationPreview]{},
		sessions:       &core.SnapshotMap[string, wiretypes.RuntimeSessionView]{},
		projectSources: &core.SnapshotMap[string, resolvedProjectSource]{},
		operations:     map[string]server.ViewerOperation{},
		moveRecoveries: viewerMoveRecoveries{},
		capacity:       nil,
		launchFailures: nil,
		reviews:        map[string][]wiretypes.RuntimeReviewView{},
	}
}

// Hard-won: 97bf5586: A silent target must carry its unavailable status into the web picker snapshot.
func TestSnapshotPublishesLaunchAvailabilityFromTheRuntimeCapture(t *testing.T) {
	controllerArg := controllerWithProfilesS2("codex")
	for _, id := range []string{"answering", "silent", "unread"} {
		controllerArg.Config.Targets[id] = core.TargetTemplateLocalBare{}
	}
	sampled := uint64(1)
	reading := func(id string, hasError bool) server.ViewerTargetCapacity {
		return server.ViewerTargetCapacity{
			ID:                    id,
			Label:                 id,
			TargetIDs:             []string{id},
			SampledAtEpochSeconds: &sampled,
			HasError:              hasError,
			Storage:               []server.ViewerTargetStorage{},
		}
	}
	capacity := []server.ViewerTargetCapacity{reading("answering", true), reading("silent", false)}
	sources := newPhoneProjectSources()
	var publication viewerPublication
	missing := wiretypes.AvailabilityVerdict{Kind: wiretypes.AvailabilityVerdictMissing, Reason: "SSH to silent failed."}
	const private = "private-credential-excerpt"
	var runtimeArg wiretypes.RuntimeProjection
	runtimeArg.Metadata.Availability = core.NewSharedSnapshot(wiretypes.RuntimeAvailability{
		Profiles: map[string]wiretypes.AvailabilityVerdict{
			"codex": {Kind: wiretypes.AvailabilityVerdictMissing, Reason: private},
		},
		TargetNotes: []wiretypes.AvailabilityNote{{Full: private, Text: private, Routine: false}},
		Browser: wiretypes.BrowserAvailabilityReasons{
			Profiles: map[string]string{"codex": "Verify the profile."},
			Targets:  map[string]string{"silent": "SSH to silent failed."},
			TargetNotes: []wiretypes.AvailabilityNote{{
				Full:    "SSH to silent failed.",
				Text:    "SSH to silent failed.",
				Routine: false,
			}},
		},
		Targets: map[string]wiretypes.AvailabilityVerdict{
			"answering": {Kind: wiretypes.AvailabilityVerdictAvailable},
			"silent":    {Kind: wiretypes.AvailabilityVerdictMissing, Reason: private},
			"unread":    {Kind: wiretypes.AvailabilityVerdictUnknown},
		},
	})
	publication.observeRuntime(&runtimeArg, map[string][]core.NativeAgent{}, viewerMoveRecoveries{})
	views := emptyPhoneViews()
	resolved := sources.resolved(&controllerArg)
	views.projectSources = &resolved
	views.capacity = capacity
	snapshot := publication.snapshot(&controllerArg, nil, nil, views, 1)
	encoded, err := core.SerdeJSON(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), private) {
		t.Fatalf("the snapshot carries the private excerpt: %s", encoded)
	}
	if len(snapshot.Profiles) == 0 {
		t.Fatal("the snapshot has no profile")
	}
	if reason, found := snapshot.Profiles[0].Availability.MissingReason(); !found || reason != "Verify the profile." {
		t.Fatalf("profile missing reason = %q, %v, want %q", reason, found, "Verify the profile.")
	}
	if len(snapshot.TargetAvailabilityNotes) == 0 || snapshot.TargetAvailabilityNotes[0].Text != "SSH to silent failed." {
		t.Fatalf("target availability notes = %+v", snapshot.TargetAvailabilityNotes)
	}
	target := func(id string) server.ViewerTarget {
		t.Helper()
		for _, candidate := range snapshot.Targets {
			if candidate.ID == id {
				return candidate
			}
		}
		t.Fatalf("no target %s in %+v", id, snapshot.Targets)
		return server.ViewerTarget{}
	}
	if got := target("answering").Availability; got != (wiretypes.AvailabilityVerdict{Kind: wiretypes.AvailabilityVerdictAvailable}) {
		t.Fatalf("answering availability = %+v", got)
	}
	if got := target("silent").Availability; got != missing {
		t.Fatalf("silent availability = %+v, want %+v", got, missing)
	}
	if got := target("unread").Availability; got != (wiretypes.AvailabilityVerdict{Kind: wiretypes.AvailabilityVerdictUnknown}) {
		t.Fatalf("unread availability = %+v", got)
	}
	silent, err := core.SerdeJSON(target("silent"))
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(silent, &decoded); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"status": "missing", "reason": "SSH to silent failed."}
	if !reflect.DeepEqual(decoded["availability"], want) {
		t.Fatalf("silent availability JSON = %v, want %v", decoded["availability"], want)
	}
}

// The size saved for a host is reported even where the target's own size
// outranks it, and the default names the setting it came from.
func TestSnapshotReportsTheSavedSizeBesideTheDefaultThatOutranksIt(t *testing.T) {
	controllerArg := controllerWithProfilesS2("codex")
	cpus, memory := "6", "12g"
	controllerArg.Config.Targets["sized"] = core.TargetTemplateLocalPodman{ContainerTemplate: core.ContainerTemplate{CPUs: &cpus, Memory: &memory}}
	controllerArg.Config.Targets["plain"] = core.TargetTemplateLocalPodman{}
	saved := core.HostContainerSize{Cpus: 3, MemoryBytes: 5 << 30}
	var runtimeArg wiretypes.RuntimeProjection
	runtimeArg.Metadata.ContainerSizes.Insert("local", saved)
	var publication viewerPublication
	publication.observeRuntime(&runtimeArg, map[string][]core.NativeAgent{}, viewerMoveRecoveries{})
	views := emptyPhoneViews()
	resolved := newPhoneProjectSources().resolved(&controllerArg)
	views.projectSources = &resolved
	snapshot := publication.snapshot(&controllerArg, nil, nil, views, 1)

	want := map[string]struct {
		size   core.HostContainerSize
		source core.ContainerSizeSource
	}{
		"sized": {core.HostContainerSize{Cpus: 6, MemoryBytes: 12 << 30}, core.ContainerSizeSourceTarget},
		"plain": {saved, core.ContainerSizeSourceRemembered},
	}
	seen := 0
	for _, target := range snapshot.Targets {
		expected, ok := want[target.ID]
		if !ok {
			continue
		}
		seen++
		if target.RememberedContainerSize == nil || *target.RememberedContainerSize != saved {
			t.Errorf("%s: saved size %+v, want %+v", target.ID, target.RememberedContainerSize, saved)
		}
		if target.DefaultContainerSizeSource != expected.source || target.DefaultResourceAllocation == nil ||
			*target.DefaultResourceAllocation != core.SessionResourceAllocation(core.SessionResourceAllocationContainer(expected.size)) {
			t.Errorf("%s: default %+v from %q, want %+v from %q", target.ID, target.DefaultResourceAllocation, target.DefaultContainerSizeSource, expected.size, expected.source)
		}
	}
	if seen != len(want) {
		t.Fatalf("%d of %d targets in the snapshot", seen, len(want))
	}
}

func TestQuotaProjectionPreservesResetMetadataAndMarksOnlyOverdueReadingsStale(t *testing.T) {
	controllerArg := controllerWithProfilesS2("codex")
	// The readings are dated from the clock the snapshot is taken at: a
	// second read of the clock can fall in the next second, and a reading
	// exactly at the limit is then past it.
	now := nowSeconds()
	quotaRefreshed := func(age time.Duration) bool {
		t.Helper()
		one, resetsAt := uint64(1), int64(now)+3600
		remaining := uint8(70)
		legacy := "legacy time"
		var windows []wiretypes.QuotaWindow
		for _, label := range []string{"Week", "5H"} {
			windows = append(windows, wiretypes.QuotaWindow{
				Label:                label,
				RemainingPercent:     &remaining,
				Resets:               &legacy,
				ResetsAtEpochSeconds: &resetsAt,
			})
		}
		limited, next := now+600, now+600
		quotas := map[string]wiretypes.ProfileQuota{
			"codex": {
				BankedResets:                 &one,
				ProfileID:                    "codex",
				Harness:                      core.HarnessKindCodex,
				Windows:                      windows,
				RefreshedAtEpochSeconds:      now - uint64(age/time.Second),
				RateLimitedUntilEpochSeconds: &limited,
				NextCheckAtEpochSeconds:      &next,
			},
		}
		snapshot := viewerSnapshotAt(&controllerArg, nil, quotas, emptyPhoneViews(), 1, now)
		if len(snapshot.Profiles) == 0 || snapshot.Profiles[0].Quota == nil {
			t.Fatal("the profile carries its quota")
		}
		projected := *snapshot.Profiles[0].Quota
		if projected.RateLimitedUntilEpochSeconds == nil || *projected.RateLimitedUntilEpochSeconds != now+600 {
			t.Fatalf("rate limited until = %v, want %d", projected.RateLimitedUntilEpochSeconds, now+600)
		}
		if len(projected.Windows) != 2 {
			t.Fatalf("windows = %+v", projected.Windows)
		}
		if got := projected.Windows[0].BankedResets; got == nil || *got != 1 {
			t.Fatalf("windows[0] banked resets = %v, want 1", got)
		}
		if got := projected.Windows[1].BankedResets; got != nil {
			t.Fatalf("windows[1] banked resets = %v, want none", *got)
		}
		if got := projected.Windows[0].ResetCountdownStyle; got != wiretypes.ResetCountdownStyleLong {
			t.Fatalf("windows[0] countdown style = %v, want long", got)
		}
		if got := projected.Windows[1].ResetCountdownStyle; got != wiretypes.ResetCountdownStyleFiveHour {
			t.Fatalf("windows[1] countdown style = %v, want five hour", got)
		}
		if got := projected.Windows[0].ResetsAtEpochSeconds; got == nil || *got != int64(now)+3600 {
			t.Fatalf("windows[0] resets at = %v, want %d", got, int64(now)+3600)
		}
		encoded, err := core.SerdeJSON(projected)
		if err != nil {
			t.Fatal(err)
		}
		var serialized struct {
			Windows []map[string]any `json:"windows"`
		}
		if err := json.Unmarshal(encoded, &serialized); err != nil {
			t.Fatal(err)
		}
		if got := serialized.Windows[1]["reset_countdown_style"]; got != "five_hour" {
			t.Fatalf("windows[1].reset_countdown_style = %v, want five_hour", got)
		}
		if _, present := serialized.Windows[1]["banked_resets"]; present {
			t.Fatalf("windows[1] has banked_resets: %s", encoded)
		}
		return projected.Stale
	}

	// A reading taken one refresh interval ago is exactly what a healthy
	// refresher produces, so it must not be labelled stale.
	if quotaRefreshed(accounts.QuotaRefreshInterval) {
		t.Fatal("a reading one refresh interval old is stale")
	}
	if quotaRefreshed(QuotaStaleAfter) {
		t.Fatal("a reading exactly QUOTA_STALE_AFTER old is stale")
	}
	if !quotaRefreshed(QuotaStaleAfter + time.Second) {
		t.Fatal("a reading past QUOTA_STALE_AFTER is not stale")
	}
}

func TestViewerQuotaCarriesSharedAccountIdentityForMuseAdapters(t *testing.T) {
	now := nowSeconds()
	controllerArg := controllerWithProfilesS2()
	home := "/home/agent/muse"
	controllerArg.Config.Profiles["muse"] = core.NewHarnessProfile(core.HarnessKindMuse, home)
	controllerArg.Config.Profiles["muse-native"] = core.NewHarnessProfile(core.HarnessKindMuseNative, home)
	controllerArg.Config.Profiles["muse-other"] = core.NewHarnessProfile(core.HarnessKindMuse, "/home/agent/other-muse")
	remaining := uint8(90)
	windows := []wiretypes.QuotaWindow{{Label: "Week", RemainingPercent: &remaining}}
	report := func(id string, kind core.HarnessKind, identity *string) wiretypes.ProfileQuota {
		return wiretypes.ProfileQuota{
			ProfileID:               id,
			Harness:                 kind,
			Windows:                 windows,
			RefreshedAtEpochSeconds: now,
			AccountIdentityHash:     identity,
		}
	}
	quotas := map[string]wiretypes.ProfileQuota{
		"muse":        report("muse", core.HarnessKindMuse, nil),
		"muse-native": report("muse-native", core.HarnessKindMuseNative, nil),
		"muse-other":  report("muse-other", core.HarnessKindMuse, nil),
	}
	snapshot := viewerSnapshotAt(&controllerArg, nil, quotas, emptyPhoneViews(), 1, now)
	identity := func(id string) string {
		t.Helper()
		for _, profile := range snapshot.Profiles {
			if profile.ID == id {
				if profile.Quota == nil || profile.Quota.AccountIdentityHash == nil {
					t.Fatalf("%s has no quota identity: %+v", id, profile.Quota)
				}
				return *profile.Quota.AccountIdentityHash
			}
		}
		t.Fatalf("missing profile %s", id)
		return ""
	}
	shared := identity("muse")
	if got := identity("muse-native"); got != shared {
		t.Fatalf("muse-native identity = %s, want %s", got, shared)
	}
	if got := identity("muse-other"); got == shared {
		t.Fatalf("another Muse home shared the identity %s", got)
	}
	// A provider-reported account identity wins over the home fallback, so
	// Muse profiles on different homes still share one quota bar.
	reported := wiretypes.HashAccountIdentity(core.HarnessKindMuse, "user@example.com")
	quotas["muse-other"] = report("muse-other", core.HarnessKindMuse, &reported)
	snapshot = viewerSnapshotAt(&controllerArg, nil, quotas, emptyPhoneViews(), 1, now)
	if got := identity("muse-other"); got != reported {
		t.Fatalf("reported identity = %s, want %s", got, reported)
	}
}

func TestFailedLaunchNoticeSurvivesSessionRollbackAndHistoryIsBounded(t *testing.T) {
	controllerArg := controllerWithProfilesS2("codex")
	var browser browserInputs
	for index := range 20 {
		sessionID := "session-" + strconv.Itoa(index)
		message := "worker bootstrap failed for " + strconv.Itoa(index)
		browser.recordAction(nil, nil, &server.ViewerLaunchFailure{
			ID:          actionReference(uint64(index)),
			WorkspaceID: "workspace-" + strconv.Itoa(index),
			SessionID:   &sessionID,
			Error:       &message,
		})
	}
	failures := *browser.launchFailures.Get()
	views := emptyPhoneViews()
	views.launchFailures = failures
	snapshot := viewerSnapshot(&controllerArg, nil, nil, views, 1)
	if !snapshot.Sessions.IsEmpty() {
		t.Fatalf("sessions = %+v, want none", snapshot.Sessions.IntoRows())
	}
	if len(failures) != 16 {
		t.Fatalf("recorded failures = %d, want 16", len(failures))
	}
	if failures[0].WorkspaceID != "workspace-4" {
		t.Fatalf("first failure workspace = %q, want workspace-4", failures[0].WorkspaceID)
	}
	if failures[15].WorkspaceID != "workspace-19" {
		t.Fatalf("last failure workspace = %q, want workspace-19", failures[15].WorkspaceID)
	}
	if failures[0].ID == failures[1].ID {
		t.Fatalf("two failures share the reference %q", failures[0].ID)
	}
	// A wait on that session has to be able to recognize its own launch failure.
	if failures[15].SessionID == nil || *failures[15].SessionID != "session-19" {
		t.Fatalf("last failure session = %v, want session-19", failures[15].SessionID)
	}
	encoded, err := core.SerdeJSON(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		LaunchFailures []map[string]any `json:"launch_failures"`
	}
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	last := decoded.LaunchFailures[15]
	if last["workspace_id"] != "workspace-19" {
		t.Fatalf("serialized workspace = %v, want workspace-19", last["workspace_id"])
	}
	// The recorded failure carries its reason so a client can show it.
	if last["error"] != "worker bootstrap failed for 19" {
		t.Fatalf("serialized error = %v, want %q", last["error"], "worker bootstrap failed for 19")
	}
	if len(last) != 4 {
		t.Fatalf("serialized failure has %d members, want 4: %v", len(last), last)
	}
}

// A stopped history retains its old workspace id after deletion. Only the
// daemon's published workspace list determines browser tabs.
func TestHistoricalSessionsDoNotRestoreMissingWorkspaceTabs(t *testing.T) {
	controllerArg := controllerWithProfilesS2("codex")
	listed := phoneSession("in-listed", 0)
	listed.WorkspaceID = "workspace-1"
	insertSessionFixture(&controllerArg, listed, nil)
	unlisted := phoneSession("in-default", 0)
	insertSessionFixture(&controllerArg, unlisted, nil)
	workspaces := []core.WorkspaceRecord{{
		ID:           "workspace-1",
		Name:         "Mjolnir",
		CreatedAt:    "",
		LastOpenedAt: "",
		SessionCount: 1,
	}}
	snapshot := viewerSnapshot(&controllerArg, workspaces, nil, emptyPhoneViews(), 1)
	type tab struct{ id, name string }
	var tabs []tab
	for _, workspace := range snapshot.Workspaces {
		tabs = append(tabs, tab{workspace.ID, workspace.Name})
	}
	if want := []tab{{"workspace-1", "Mjolnir"}}; !reflect.DeepEqual(tabs, want) {
		t.Fatalf("only published workspaces become tabs: got %v, want %v", tabs, want)
	}
	if got := snapshot.Sessions.Len(); got != 2 {
		t.Fatalf("history remains discoverable: %d sessions, want 2", got)
	}
}

// RVC-3: a reviewing harness's form was on screen in the terminal while
// `mj elicitations --session <parent>` answered `[]`. The session's question
// list now includes it, under an id that routes the answer back to the role
// that asked; the API accepts an answer only for an id on this list.
// Hard-won: 8ab93dd3: A reviewer form must appear in session elicitations and reach the waiting reviewer.
func TestAReviewersQuestionIsOneOfTheSessionsQuestions(t *testing.T) {
	controllerArg := controllerWithProfilesS2("codex")
	record := phoneSession("parent", 0)
	record.State = core.SessionStateRunning
	insertSessionFixture(&controllerArg, record, nil)
	question := core.ElicitationRequest{
		ID:      "fable-decline-1",
		Message: "claude-fable-5-1 declined this request (cyber). Retry with claude-opus-4-8?",
		Fields:  []core.ElicitationField{},
	}
	reviews := map[string][]wiretypes.RuntimeReviewView{
		"parent": {{
			ReviewID:  "",
			Roots:     []string{},
			SessionID: "parent",
			Questions: []wiretypes.ReviewerQuestion{{Role: "reviewer", Request: question}},
			Phase:     core.TurnReviewPhaseRunning{Roles: []core.RoleStatus{}},
			Roles:     []core.RoleStatus{},
			Status:    "the reviewer is reading the change…",
			Verdict:   nil,
		}},
	}
	sources := newPhoneProjectSources()
	views := emptyPhoneViews()
	resolved := sources.resolved(&controllerArg)
	views.projectSources = &resolved
	views.reviews = reviews
	snapshot := viewerSnapshot(&controllerArg, nil, nil, views, 1)
	parent, found := snapshot.Sessions.Get("parent")
	if !found {
		t.Fatal("the snapshot has no parent session")
	}
	listed := parent.PendingElicitations
	if len(listed) != 1 {
		t.Fatalf("pending elicitations = %+v, want one", listed)
	}
	if listed[0].Message != question.Message {
		t.Fatalf("message = %q, want %q", listed[0].Message, question.Message)
	}
	// The listed id says which reviewing role to answer.
	role, inner, ok := wiretypes.ParseReviewerQuestionID(listed[0].ID)
	if !ok || role != "reviewer" || inner != "fable-decline-1" {
		t.Fatalf("ParseReviewerQuestionID(%q) = %q, %q, %v", listed[0].ID, role, inner, ok)
	}
}

func TestChildWorkerTurnAndAttentionPublishTogetherAndUpdateTheParent(t *testing.T) {
	controllerArg := controllerWithProfilesS2("codex")
	parentID := "parent"
	for _, id := range []string{"parent", "child"} {
		record := phoneSession(id, 0)
		record.State = core.SessionStateRunning
		insertSessionFixture(&controllerArg, record, &parentID)
	}
	subagent := core.SubagentRecord{
		Kind:             core.SubagentKindWorker,
		ChildSessionID:   "child",
		ParentSessionID:  "parent",
		TaskName:         "piece",
		ProfileID:        "codex",
		WorkingDirectory: "",
		InitialPrompt:    "",
		RequestKey:       "request",
		CreatedAt:        "now",
	}
	controllerArg.State.Subagents.Insert("child", core.SubagentMetadataFrom(&subagent))
	runtimeArg := wiretypes.RuntimeProjection{
		Records:   controllerArg.State.Sessions,
		Subagents: controllerArg.State.Subagents,
	}
	live := runtimeTestOperational("child")
	var publisher viewerPublication
	for _, step := range []struct {
		revision uint64
		working  bool
	}{{1, false}, {2, true}, {3, false}} {
		if step.working {
			live.HarnessTurn = &core.HarnessTurn{StartedAtMs: 10}
		} else {
			live.HarnessTurn = nil
		}
		live.LatestOrdinal = step.revision
		view := client.RuntimeSessionViewFromManaged("child", client.ManagedSessionView{})
		operational := core.NewSharedSnapshot(live)
		view.Operational = &operational
		if step.working {
			view.Attention = core.SessionAttentionWorking
		} else {
			view.Attention = core.SessionAttentionImportant
		}
		runtimeArg.Metadata.SessionAttention.Insert("child", view.Attention)
		runtimeArg.Sessions.Insert("child", view)
		runtimeArg.Revision = step.revision
		snapshot := publishFixture(t, &publisher, &controllerArg, &runtimeArg)
		child, found := snapshot.Sessions.Get("child")
		if !found {
			t.Fatalf("revision %d: no child row", step.revision)
		}
		if child.LatestEventOrdinal != step.revision {
			t.Fatalf("revision %d: child latest event ordinal = %d", step.revision, child.LatestEventOrdinal)
		}
		if child.Attention != view.Attention {
			t.Fatalf("revision %d: child attention = %v, want %v", step.revision, child.Attention, view.Attention)
		}
		parent, found := snapshot.Sessions.Get("parent")
		if !found {
			t.Fatalf("revision %d: no parent row", step.revision)
		}
		if parent.Capabilities.InterruptAll != step.working {
			t.Fatalf("revision %d: parent interrupt_all = %v, want %v", step.revision, parent.Capabilities.InterruptAll, step.working)
		}
	}
}
