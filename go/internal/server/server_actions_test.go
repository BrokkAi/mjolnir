// Port of the tests of mj-server/src/server/actions.rs.

package server

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
)

func TestNewActionResourceAllocationRoundTripsAndRemainsOptional(t *testing.T) {
	withAllocation := `{
		"action": "new",
		"profile_id": "codex",
		"bundle_id": "project",
		"target_id": "podman",
		"remember_container_size": true,
		"resource_allocation": {
			"kind": "container",
			"cpus": 4,
			"memory_bytes": 8589934592
		}
	}`
	action, err := DecodeControllerAction([]byte(withAllocation))
	if err != nil {
		t.Fatal(err)
	}
	created, ok := action.(ControllerActionNew)
	if !ok {
		t.Fatalf("action = %T, want ControllerActionNew", action)
	}
	if !created.RememberContainerSize || created.ResourceAllocation == nil {
		t.Fatalf("new action = %+v, want a remembered container size and an allocation", created)
	}
	if got, want := *created.ResourceAllocation, core.SessionResourceAllocation(core.SessionResourceAllocationContainer{Cpus: 4, MemoryBytes: 8589934592}); got != want {
		t.Fatalf("allocation = %#v, want %#v", got, want)
	}
	encoded, err := json.Marshal(action)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeControllerAction(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(decoded, action) {
		t.Fatalf("round trip = %#v, want %#v", decoded, action)
	}

	olderClient, err := DecodeControllerAction([]byte(`{
		"action": "new",
		"profile_id": "codex",
		"bundle_id": "project",
		"target_id": "podman"
	}`))
	if err != nil {
		t.Fatal(err)
	}
	older, ok := olderClient.(ControllerActionNew)
	if !ok {
		t.Fatalf("action = %T, want ControllerActionNew", olderClient)
	}
	if older.RememberContainerSize || older.ResourceAllocation != nil {
		t.Fatalf("older client's action = %+v, want no remembered size and no allocation", older)
	}
	encoded, err = json.Marshal(olderClient)
	if err != nil {
		t.Fatal(err)
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &members); err != nil {
		t.Fatal(err)
	}
	if _, present := members["resource_allocation"]; present {
		t.Fatalf("an absent allocation was written: %s", encoded)
	}
}

// Every variant a stored or posted action can take reads back as it was
// written, with the tag first and the members in declaration order, and the
// variants serde skips or refuses are refused.
func TestControllerActionsRoundTripEveryWireVariantAndRefuseTheRest(t *testing.T) {
	bodies := []string{
		`{"action":"push-subscribe","subscription":{"endpoint":"https://push.example/1","keys":{"p256dh":"p","auth":"a"},"expirationTime":null}}`,
		`{"action":"push-unsubscribe","endpoint":"https://push.example/1"}`,
		`{"action":"push-test","endpoint":"https://push.example/1"}`,
		`{"action":"set-session-notifications-ignored","session_id":"s","ignored":true}`,
		`{"action":"set-session-notifications-ignored","session_id":"s","ignored":true,"work_complete_only":true}`,
		`{"action":"record-operator-activity"}`,
		`{"action":"set-operator-away","away":true}`,
		`{"action":"new","create_managed_worktree":null,"subagents":null,"workspace_id":"","profile_id":"codex","bundle_id":"b","target_id":"t","title":null,"project_directory":null}`,
		`{"action":"new","create_managed_worktree":null,"subagents":null,"work_complete_ignored":true,"workspace_id":"","profile_id":"codex","bundle_id":"b","target_id":"t","title":null,"project_directory":null}`,
		`{"action":"rename","session_id":"s","title":"New title"}`,
		`{"action":"interrupt-turn","session_id":"s"}`,
		`{"action":"set-config","session_id":"s","key":"model","value":"m"}`,
		`{"action":"set-plan-mode","session_id":"s","active":true}`,
		`{"action":"change-workspace","session_id":"s","workspace_id":"w"}`,
		`{"action":"set-container-settings","session_id":"s","resource_allocation":null,"mounts":[]}`,
		`{"action":"restart","session_id":"s"}`,
		`{"action":"interrupt-all","session_id":"s"}`,
		`{"action":"refresh-quota","profile_id":"p"}`,
		`{"action":"check-availability"}`,
		`{"action":"refresh-capacity","target_id":"t"}`,
		`{"action":"resume","session_id":"s","workspace_id":"w","profile_id":"p","target_id":"t","queue":"start","additional_mounts":null,"resource_allocation":null}`,
		`{"action":"resume","session_id":"s","workspace_id":"w","profile_id":"p","target_id":"t","queue":"start","additional_mounts":null,"resource_allocation":null,"project_directory":"/home/dev/moved project"}`,
		`{"action":"open","session_id":"s"}`,
		`{"action":"prompt","session_id":"s","text":"hello"}`,
		`{"action":"run-shell","session_id":"s","command":"ls"}`,
		`{"action":"cancel-shell","session_id":"s","shell_command_id":"c"}`,
		`{"action":"suspend","session_id":"s","discard_untracked":"None","abort_operations":"None","without_checkpoint":false}`,
		`{"action":"cancel","session_id":"s"}`,
		`{"action":"cancel-container-upgrade","session_id":"s"}`,
		`{"action":"start-review","session_id":"s"}`,
		`{"action":"remove-queued-prompt","session_id":"s","queue_id":"q"}`,
		`{"action":"dismiss-launch-failure","id":"l"}`,
	}
	for _, body := range bodies {
		action, err := DecodeControllerAction([]byte(body))
		if err != nil {
			t.Fatalf("%s: %v", body, err)
		}
		encoded, err := json.Marshal(action)
		if err != nil {
			t.Fatalf("%s: %v", body, err)
		}
		if string(encoded) != body {
			t.Fatalf("wrote %s, want %s", encoded, body)
		}
	}

	// `destroy` is `#[serde(skip)]`: a request cannot name it and it has no
	// wire form.
	_, err := DecodeControllerAction([]byte(`{"action":"destroy","session_id":"s"}`))
	if err == nil || !strings.HasPrefix(err.Error(), "unknown variant `destroy`, expected one of `push-subscribe`, ") {
		t.Fatalf("destroy decode error = %v, want an unknown variant", err)
	}
	if _, err := json.Marshal(ControllerActionDestroy{SessionID: "s"}); err == nil || !strings.Contains(err.Error(), "the enum variant ControllerAction::Destroy cannot be serialized") {
		t.Fatalf("destroy encode error = %v, want the skipped-variant refusal", err)
	}
	for body, want := range map[string]string{
		`{"session_id":"s"}`:                           "missing field `action`",
		`{"action":"open"}`:                            "missing field `session_id`",
		`{"action":"open","session_id":"s","extra":1}`: "unknown field `extra`, expected `session_id`",
		`{"action":"new","bundle_id":"b","target_id":"t","remember_launch_choices":true}`: "unknown field `remember_launch_choices`",
	} {
		if _, err := DecodeControllerAction([]byte(body)); err == nil || !strings.HasPrefix(err.Error(), want) {
			t.Fatalf("%s: error = %v, want %q", body, err, want)
		}
	}
}

// The variants that carry sealed-interface members read back as they were
// written.
func TestControllerActionsWithInterfaceMembersRoundTrip(t *testing.T) {
	for _, action := range []ControllerAction{
		ControllerActionDismissNotification{SessionID: "s", Target: core.NotificationDismissalReadThrough{Value: 5}},
		ControllerActionPriorityAction{PriorityAction: core.PriorityActionRequest{SessionID: "s", ItemID: "reply:s:r", Action: core.PriorityActionDismiss}},
		ControllerActionTurnControl{SessionID: "s", Command: core.RelayCommandCancelTurnTarget{
			Target: core.TurnInterruptTargetQueuedRestart{CommandID: "restart-1"},
		}},
	} {
		encoded, err := json.Marshal(action)
		if err != nil {
			t.Fatal(err)
		}
		decoded, err := DecodeControllerAction(encoded)
		if err != nil {
			t.Fatalf("%s: %v", encoded, err)
		}
		if !reflect.DeepEqual(decoded, action) {
			t.Fatalf("%s read back as %#v, want %#v", encoded, decoded, action)
		}
	}
}

func TestLifecycleFailureWordsRefusal(t *testing.T) {
	prefix := l10n.Msg("%s", "Restart failed")
	retry := core.RefusalPrecondition("Wait for startup")
	retryDot := core.RefusalPrecondition("Wait for startup.")
	final := core.RefusalPrecondition("Resume the session").Final()
	finalDot := core.RefusalPrecondition("Resume the session.").Final()
	checkpoint := sessiontypes.LifecycleFailureReasonRestartCheckpoint
	for _, tc := range []struct {
		refusal core.Refusal
		reason  *sessiontypes.LifecycleFailureReason
		want    string
	}{
		{retry, nil, "Wait for startup. Follow this guidance, then retry the action."},
		{retryDot, nil, "Wait for startup. Follow this guidance, then retry the action."},
		{final, nil, "Resume the session."},
		{finalDot, nil, "Resume the session."},
		{final, &checkpoint, "Environment kept; the worker refused the checkpoint: Resume the session."},
		{finalDot, &checkpoint, "Environment kept; the worker refused the checkpoint: Resume the session."},
	} {
		got := LifecycleFailureWords(prefix, &tc.refusal, tc.reason, "123").English()
		if want := "Restart failed: " + tc.want + " Reference 123."; got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}

// The missing-directory preflight answer carries the original directory, its
// target and, when the recovery copy may hold saved edits, that fact; it reads
// back as written. A kind this wire does not have is refused.
func TestResumePreflightMissingDirectoryWireForm(t *testing.T) {
	for _, tc := range []struct {
		answer PreflightResumeMissingDirectory
		want   map[string]any
	}{
		{
			PreflightResumeMissingDirectory{OriginalDirectory: "/work/gone dir", TargetID: "local"},
			map[string]any{"kind": "missing-directory", "original_directory": "/work/gone dir", "target_id": "local"},
		},
		{
			PreflightResumeMissingDirectory{OriginalDirectory: "/work/gone dir", TargetID: "local", HasSavedUncommittedEdits: true},
			map[string]any{"kind": "missing-directory", "original_directory": "/work/gone dir", "target_id": "local", "has_saved_uncommitted_edits": true},
		},
	} {
		encoded, err := json.Marshal(tc.answer)
		if err != nil {
			t.Fatal(err)
		}
		var members map[string]any
		if err := json.Unmarshal(encoded, &members); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(members, tc.want) {
			t.Fatalf("wrote %s, want %v", encoded, tc.want)
		}
		decoded, err := DecodePreflightResume(encoded)
		if err != nil || decoded != PreflightResume(tc.answer) {
			t.Fatalf("read back %#v (%v), want %#v", decoded, err, tc.answer)
		}
	}
	if _, err := DecodePreflightResume([]byte(`{"kind":"somewhere-else"}`)); err == nil {
		t.Fatal("a kind this wire does not have was accepted")
	}
}

// The Resume request omits the replacement directory when none is named, and
// reads it back when one is.
func TestResumeRequestReplacementDirectoryWireForm(t *testing.T) {
	none, err := json.Marshal(ResumeSessionRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(none), "project_directory") {
		t.Fatalf("an absent directory was written: %s", none)
	}
	named := "/home/dev/moved"
	request, err := DecodeJSONBody[ResumeSessionRequest]([]byte(`{"project_directory":"/home/dev/moved"}`), true)
	if err != nil || request.ProjectDirectory == nil || *request.ProjectDirectory != named {
		t.Fatalf("decoded %+v, %v", request, err)
	}
}
