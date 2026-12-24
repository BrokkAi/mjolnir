// Tests of mj-daemon/src/server_runtime/tests.rs, lines 16-455 and 618-644:
// the web lifecycle cancellation control, the publication of changed rows,
// the viewer listener, the move recovery projection and the image prompt
// capability.

package daemon

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func TestWebSuspendRestartResumeAndMoveUseTheLifecycleCancellationControl(t *testing.T) {
	for _, action := range []server.ControllerAction{
		server.ControllerActionSuspend{
			Interrupt:           false,
			SessionID:           "suspend-web-session",
			DiscardUntracked:    core.UntrackedConsent{Kind: core.ConsentAny},
			AbortOperations:     core.OperationConsent{Kind: core.ConsentNone},
			WithoutCheckpoint:   false,
			ConfirmNoCheckpoint: false,
			HistoryOnly:         false,
		},
		server.ControllerActionRestart{
			SessionID:                      "restart-web-session",
			AcknowledgeContainerRecreation: false,
		},
		phoneMoveAction(t, "move-web-session"),
		server.ControllerActionResume{
			SessionID:          "resume-web-session",
			WorkspaceID:        "workspace",
			ProfileID:          "profile",
			TargetID:           "target",
			Queue:              core.ResumeQueueDispositionStart,
			AdditionalMounts:   nil,
			ResourceAllocation: nil,
		},
	} {
		control := phoneActionControlForAction(action)
		if control.lifecycle == nil {
			t.Fatalf("%T: web lifecycle actions share their lifecycle cancellation control", action)
		}
		lifecycleControl := control.lifecycle
		if control.cancelled != lifecycleControl.Cancelled {
			t.Fatalf("%T: the action and its lifecycle control hold different cancellation flags", action)
		}
		if !control.requestCancel("test cancellation") {
			t.Fatalf("%T: the cancellation was refused", action)
		}
		if !control.cancelled.Load() {
			t.Fatalf("%T: the action's flag is not set", action)
		}
		if !lifecycleControl.Cancelled.Load() {
			t.Fatalf("%T: the lifecycle control's flag is not set", action)
		}
	}
}

// Hard-won: 92684ad3b: unread-frontier changes must reach the viewer even when attention stays unchanged.
// Hard-won: 4c2c5b4f8: conversation jumps exposed a newer held question.
func TestOrdinaryWebPublicationsProjectOnlyChangedRowsAtEveryHistorySize(t *testing.T) {
	for _, count := range []int{100, 10_000, 100_000} {
		controllerArg := controllerWithProfiles()
		for index := 0; index < count; index++ {
			id := fmt.Sprintf("history-%06d", index)
			record := phoneSessionS1(id, 0)
			record.State = core.SessionStateStopped
			insertSessionFixtureS1(&controllerArg, record, nil)
		}
		sources := newPhoneProjectSources()
		native := core.NativeAgent{
			OwnerSessionID:  "history-000000",
			SessionID:       "native",
			ParentSessionID: nil,
			Name:            "Inspect",
			Task:            "",
			Capabilities:    core.NativeAgentCapabilities{},
			State:           core.NativeAgentStateRunning,
			Availability:    core.NativeAgentAvailabilityUnknown,
		}
		nativeRows := map[string][]core.NativeAgent{"history-000000": {native}}
		liveSnapshot := core.NewRelaySnapshot("history-000000")
		live := liveSnapshot.OperationalState()
		protocol := core.RelayProtocolVersion
		live.RelayProtocolVersion = &protocol
		heldMessage := "agent:held-b"
		live.OpenRequest = &core.OpenRequest{
			Question:        core.InferredQuestion{TurnID: "held-b", CompletedOrdinal: 20},
			QuestionMessage: &heldMessage,
		}

		views := viewerTestViews()
		views.nativeAgents = nativeRows
		resolved := sources.resolved(&controllerArg)
		views.projectSources = &resolved
		var publisher viewerPublication
		var runtime wiretypes.RuntimeProjection
		runtime.NativeAgents.Insert(native.ViewID(), core.NativeAgentSummary{
			GenerationOrdinal: 1,
			Agent:             native,
			ProjectionOrdinal: 0,
			ProjectionDigest:  "",
			PendingInput:      false,
		})
		runtime.Metadata.SessionAttention.Insert(native.ViewID(), core.SessionAttentionWorking)
		attention := core.SessionAttentionImportant
		runtime.Metadata.SessionAttention.Insert("history-000000", attention)
		runtime.Metadata.UnreadFrontiers.Insert("history-000000", 80)
		runtimeView := client.RuntimeSessionViewFromManaged("history-000000", client.ManagedSessionView{Attention: attention})
		operational := core.NewSharedSnapshot(live)
		runtimeView.Operational = &operational
		runtime.Sessions.Insert("history-000000", runtimeView)
		views.sessions = &runtime.Sessions
		observe := func() {
			publisher.observeRuntime(&runtime, map[string][]core.NativeAgent{}, viewerMoveRecoveries{})
		}
		observe()
		held := publisher.snapshot(&controllerArg, nil, nil, &views, 1)
		viewer, found := held.Sessions.Get("history-000000")
		if !found {
			t.Fatalf("%d sessions: the held snapshot has no row for the session", count)
		}
		if !reflect.DeepEqual(
			viewerTestMember(t, runtimeView, "attention"),
			viewerTestMember(t, server.ApiSessionFromViewer(viewer, l10n.Localizer{}), "attention"),
		) {
			t.Fatalf("%d sessions: the API attention differs from the runtime's", count)
		}
		if viewer.Attention != runtimeView.Attention {
			t.Fatalf("%d sessions: attention = %q, want %q", count, viewer.Attention, runtimeView.Attention)
		}
		if viewer.UnreadFrontier == nil || *viewer.UnreadFrontier != 80 {
			t.Fatalf("%d sessions: unread frontier = %v, want 80", count, viewer.UnreadFrontier)
		}
		if viewer.NativeSubagentAttention["native"] != core.SessionAttentionWorking {
			t.Fatalf("%d sessions: native attention = %q, want working", count, viewer.NativeSubagentAttention["native"])
		}
		runtime.Metadata.SessionAttention.Insert(native.ViewID(), core.SessionAttentionUnreachable)
		observe()
		refreshed := publisher.snapshot(&controllerArg, nil, nil, &views, 2)
		refreshedRow, _ := refreshed.Sessions.Get("history-000000")
		if refreshedRow.NativeSubagentAttention["native"] != core.SessionAttentionUnreachable {
			t.Fatalf("%d sessions: refreshed native attention = %q, want unreachable", count, refreshedRow.NativeSubagentAttention["native"])
		}
		server.TakeViewerRowVisits()
		publisher.snapshot(&controllerArg, nil, nil, &views, 2)
		if visits := server.TakeViewerRowVisits(); visits != 0 {
			t.Fatalf("%d sessions: an unchanged republish visited %d rows, want 0", count, visits)
		}
		runtime.Metadata.UnreadFrontiers.Insert("history-000000", 99)
		observe()
		frontierOnly := publisher.snapshot(&controllerArg, nil, nil, &views, 3)
		frontierRow, _ := frontierOnly.Sessions.Get("history-000000")
		if frontierRow.UnreadFrontier == nil || *frontierRow.UnreadFrontier != 99 {
			t.Fatalf("%d sessions: frontier-only unread frontier = %v, want 99", count, frontierRow.UnreadFrontier)
		}
		if viewer.UnreadFrontier == nil || *viewer.UnreadFrontier != 80 {
			t.Fatalf("%d sessions: the held snapshot's frontier moved to %v, want 80", count, viewer.UnreadFrontier)
		}
		if visits := server.TakeViewerRowVisits(); visits != 1 {
			t.Fatalf("%d sessions: a frontier change visited %d rows, want 1", count, visits)
		}
		title := "Changed"
		controllerArg.State.Sessions.GetMut("history-000000").SessionTitleOverride = &title
		changed := publisher.snapshot(&controllerArg, nil, nil, &views, 4)
		if visits := server.TakeViewerRowVisits(); visits != 1 {
			t.Fatalf("%d sessions: a title change visited %d rows, want 1", count, visits)
		}
		changedRow, _ := changed.Sessions.Get("history-000000")
		if changedRow.Title != "Changed" {
			t.Fatalf("%d sessions: title = %q, want Changed", count, changedRow.Title)
		}
		if viewer.Title == "Changed" {
			t.Fatalf("%d sessions: the held snapshot's title changed", count)
		}
		// The public jump target must stay on shown A, despite the worker's B.
		controllerArg.State.Sessions.GetMut("history-000000").State = core.SessionStateRunning
		runtime.Metadata.SessionAttention.Insert("history-000000", core.SessionAttentionNeedsInput)
		card := wiretypes.NotificationCard{
			SinceMs: 1,
			Badge:   core.NotificationKindNeedsInput,
			Entries: []core.NotificationStackEntry{{
				CompletedAtMs:    1,
				CompletedOrdinal: 10,
				Kind:             core.NotificationKindNeedsInput,
				Message:          core.EntryMessageFound{Value: "agent:shown-a"},
			}},
			Dismissal: core.NotificationDismissalStack{Revision: 20},
			Holder:    nil,
			Form:      nil,
		}
		cards := core.NewSnapshotMap[string, wiretypes.NotificationCard]()
		cards.Insert("history-000000", card)
		runtime.Metadata.NotificationCards = &cards
		observe()
		shown := publisher.snapshot(&controllerArg, nil, nil, &views, 5)
		shownRow, _ := shown.Sessions.Get("history-000000")
		if shownRow.QuestionMessage == nil || *shownRow.QuestionMessage != "agent:shown-a" {
			t.Fatalf("%d sessions: question message = %v, want agent:shown-a", count, shownRow.QuestionMessage)
		}
		if message, ok := runtimeView.Operational.Get().QuestionMessage(); !ok || message != "agent:held-b" {
			t.Fatalf("%d sessions: the worker's question message = %q, %v, want agent:held-b", count, message, ok)
		}
		if visits := server.TakeViewerRowVisits(); visits != 1 {
			t.Fatalf("%d sessions: the card change visited %d rows, want 1", count, visits)
		}
		// Rust's `Option<SnapshotMap>` and the `Vec` of the card are copied with
		// the capture the publisher holds; a Go pointer and a slice are
		// shared with it, so the map is copied first, and so are the entries.
		locatingCards := *runtime.Metadata.NotificationCards
		shownCard := locatingCards.GetMut("history-000000")
		shownCard.Entries = slices.Clone(shownCard.Entries)
		shownCard.Entries[0].Message = core.EntryMessageLocating{}
		runtime.Metadata.NotificationCards = &locatingCards
		observe()
		locating := publisher.snapshot(&controllerArg, nil, nil, &views, 6)
		locatingRow, _ := locating.Sessions.Get("history-000000")
		if locatingRow.QuestionMessage != nil {
			t.Fatalf("%d sessions: question message = %q, want none while locating", count, *locatingRow.QuestionMessage)
		}
		if visits := server.TakeViewerRowVisits(); visits != 1 {
			t.Fatalf("%d sessions: the locating change visited %d rows, want 1", count, visits)
		}
		controllerArg.State.Sessions.Remove("history-000000")
		removed := publisher.snapshot(&controllerArg, nil, nil, &views, 7)
		if visits := server.TakeViewerRowVisits(); visits != 0 {
			t.Fatalf("%d sessions: a removal visited %d rows, want 0", count, visits)
		}
		if removed.Sessions.Len() != count-1 {
			t.Fatalf("%d sessions: %d rows after the removal, want %d", count, removed.Sessions.Len(), count-1)
		}
		if count == 100 {
			encoded, err := core.SerdeJSON(removed)
			if err != nil {
				t.Fatal(err)
			}
			var members map[string]json.RawMessage
			if err := json.Unmarshal(encoded, &members); err != nil {
				t.Fatal(err)
			}
			if sessions := strings.TrimSpace(string(members["sessions"])); !strings.HasPrefix(sessions, "[") {
				t.Fatalf("the sessions of a snapshot are not an array: %.40s", sessions)
			}
		}
	}
}

func TestDisablingDetectionKeepsTheViewerOnLoopback(t *testing.T) {
	resolved, err := resolveServerArgs(t.Context(), ServerArgs{
		bind:            "127.0.0.1:4765",
		tailscaleDetect: false,
		tlsCert:         nil,
		tlsKey:          nil,
	}, t.Context())
	if err != nil {
		t.Fatal(err)
	}

	if resolved.bind.String() != "127.0.0.1:4765" {
		t.Fatalf("bind = %s, want 127.0.0.1:4765", resolved.bind)
	}
	if resolved.viewerURL != "http://127.0.0.1:4765" {
		t.Fatalf("viewer URL = %q, want http://127.0.0.1:4765", resolved.viewerURL)
	}
	if resolved.fallbackReason == nil || !strings.Contains(*resolved.fallbackReason, "detection is disabled") {
		t.Fatalf("fallback reason = %v, want one naming that detection is disabled", resolved.fallbackReason)
	}
}

func TestMoveRecoveryProjectionExposesSafeRetrySettingsOnly(t *testing.T) {
	operation := moveRecoveryFixture()
	operation.Selection.Subagents = &core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir, NoWorkers: true}
	operation.Selection.SkipKeepPaths = []string{"cache"}
	operation.Selection.Consent.DiscardUntracked.Kind = core.ConsentAny
	operation.Selection.Consent.AbortOperations.Kind = core.ConsentAny
	operation.InPlace = true
	operation.InPlaceState.FenceDispatch("store")
	recovery := sessiontypes.ViewerMoveRecoveryFromOperation(&operation)
	if recovery == nil {
		t.Fatal("a cancelled move that is not resolved has no recovery projection")
	}
	if recovery.Phase != "cancelled" {
		t.Fatalf("phase = %q, want cancelled", recovery.Phase)
	}
	if recovery.SourceProfileID != "source-profile" {
		t.Fatalf("source profile = %q, want source-profile", recovery.SourceProfileID)
	}
	if !recovery.ClearResourceAllocation {
		t.Fatal("the recovery lost the clear-allocation choice")
	}
	if len(recovery.SourceAdditionalMounts) != 1 {
		t.Fatalf("source mounts = %d, want 1", len(recovery.SourceAdditionalMounts))
	}
	if recovery.SourceResourceAllocation == nil {
		t.Fatal("the recovery has no source resource allocation")
	}
	if len(recovery.DestinationAdditionalMounts) != 1 {
		t.Fatalf("destination mounts = %d, want 1", len(recovery.DestinationAdditionalMounts))
	}
	if recovery.DestinationResourceAllocation != nil {
		t.Fatalf("destination allocation = %v, want none", recovery.DestinationResourceAllocation)
	}
	encoded, err := core.SerdeJSON(recovery)
	if err != nil {
		t.Fatal(err)
	}
	var decoded sessiontypes.ViewerMoveRecovery
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	if !decoded.DestinationLocked || !decoded.DelegationLocked || !core.MoveSelectionEqual(decoded.Selection, &operation.Selection) {
		t.Fatalf("lost retained destination: %+v", decoded)
	}
	// A cross-target retry that has started delivering commands no longer
	// holds the source, but still requires the exact original selection.
	operation.InPlace = false
	operation.QueueAdmissionStarted = true
	operation.RecoverySession = nil
	operation.Selection.Subagents = &core.SubagentPolicy{Mode: core.SubagentPolicyNative}
	queued := sessiontypes.ViewerMoveRecoveryFromOperation(&operation)
	if queued == nil || !queued.DestinationLocked || !queued.DelegationLocked || !core.MoveSelectionEqual(queued.Selection, &operation.Selection) {
		t.Fatalf("lost the accepted selection during queue admission: %+v", queued)
	}
	for _, private := range []string{"private-native-id", "private-fingerprint", "private path and token"} {
		if strings.Contains(string(encoded), private) {
			t.Fatalf("the recovery JSON exposes %q: %s", private, encoded)
		}
	}
}

func TestImagePromptsAreOfferedOnlyAfterTheAgentAdvertisesThem(t *testing.T) {
	snapshot := core.NewRelaySnapshot("image-capability-poc")
	operational := snapshot.OperationalState()
	if operational.AcceptsPromptImages() {
		t.Fatal("a session that advertised nothing accepts images")
	}
	// ACP wire shapes, including omitted optional capabilities. Replacing the
	// advertisement must also revoke an earlier positive result.
	for _, step := range []struct {
		wire      string
		supported bool
	}{
		{`{}`, false},
		{`{"promptCapabilities": {"image": false}}`, false},
		{`{"promptCapabilities": {"image": true}}`, true},
		{`{"promptCapabilities": {}}`, false},
	} {
		var capabilities acpschema.AgentCapabilities
		if err := json.Unmarshal([]byte(step.wire), &capabilities); err != nil {
			t.Fatalf("%s: %v", step.wire, err)
		}
		snapshot.AgentCapabilities = &capabilities
		operational := snapshot.OperationalState()
		if got := operational.AcceptsPromptImages(); got != step.supported {
			t.Fatalf("%s: accepts images = %v, want %v", step.wire, got, step.supported)
		}
	}
}
