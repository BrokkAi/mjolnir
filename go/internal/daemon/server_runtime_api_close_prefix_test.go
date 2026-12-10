package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestCloseResolvesAnOwnedChildPrefixAndPersistsTheFullID(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	const child = "84296e42d46364080fb92a03e559d111"
	storeParentAndChild(t, child)
	exports := newParkingTestExports(core.SessionStateRunning, nil, false)
	backend, _ := parkedScriptedBackend(exports, "child-1")
	request := core.SubagentToolRequest{RequestID: "close-prefix", CreatedAtMs: core.EpochMillis(), Action: core.SubagentToolActionCloseAgent{ChildSessionID: "84296E42"}}
	result, err := backend.executeSubagentToolDurableWithPeer(t.Context(), "parent-1", request, core.PeerEvidenceFromMailbox(false), nil)
	if err != nil || result.result.IsError {
		t.Fatalf("result = %#v, %v", result.result, err)
	}
	var response map[string]any
	if err := json.Unmarshal([]byte(result.result.Message), &response); err != nil {
		t.Fatal(err)
	}
	if response["child_session_id"] != child || response["closed"] != true {
		t.Fatalf("response = %v", response)
	}
	exports.mu.Lock()
	calls := append([][3]string(nil), exports.closeRequests...)
	exports.mu.Unlock()
	if !reflect.DeepEqual(calls, [][3]string{{child, "parent-1", "close-prefix"}}) {
		t.Fatalf("calls = %v", calls)
	}
	prepared, _, err := store.LoadDelegation("parent-1", "close-prefix")
	if err != nil || prepared == nil {
		t.Fatalf("prepared = %#v, %v", prepared, err)
	}
	action, ok := prepared.Request.Action.(core.SubagentToolActionCloseAgent)
	if !ok || action.ChildSessionID != child {
		t.Fatalf("action = %#v", prepared.Request.Action)
	}
}

// closeDryRunBackend is parkedScriptedBackend over a custom exports value.
func closeDryRunBackend(exports ExportRuntime) *ApiBackend {
	view := continuationTestView("child-1", false)
	op := view.Snapshot.Operational.Mut()
	native := "native-1"
	op.NativeSessionID = &native
	mode := core.MailboxDeliveryModeTurnBoundary
	op.MailboxDelivery = &mode
	script := &parkingScript{submitted: async.NewUnbounded[parkingSubmission]()}
	session := &parkingScriptedSession{parkingViewSession: parkingViewSession{id: "child-1", view: view}, script: script, ordinal: 9}
	backend := NewApiBackend(client.NewSessionControl(parkingScriptedControl{session: session}), func(string) (core.SessionState, bool) { return core.SessionStateRunning, true }, exports)
	return &backend
}

func closeDryRunResponse(t *testing.T, backend *ApiBackend, child string, requestID string) map[string]any {
	t.Helper()
	request := core.SubagentToolRequest{RequestID: requestID, CreatedAtMs: core.EpochMillis(), Action: core.SubagentToolActionCloseAgent{ChildSessionID: child, DryRun: true}}
	result, err := backend.executeSubagentToolDurableWithPeer(t.Context(), "parent-1", request, core.PeerEvidenceFromMailbox(false), nil)
	if err != nil || result.result.IsError {
		t.Fatalf("result = %#v, %v", result.result, err)
	}
	var response map[string]any
	if err := json.Unmarshal([]byte(result.result.Message), &response); err != nil {
		t.Fatal(err)
	}
	return response
}

func TestCloseDryRunOnBorrowedChildReportsRouteAndClosesNothing(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	const child = "84296e42d46364080fb92a03e559d111"
	storeParentAndChild(t, child)
	exports := newParkingTestExports(core.SessionStateRunning, nil, false)
	response := closeDryRunResponse(t, closeDryRunBackend(exports), child, "close-dry-run-borrowed")
	if response["child_session_id"] != child || response["dry_run"] != true || response["closed"] != false {
		t.Fatalf("response = %v", response)
	}
	if response["route"] != "borrowed" {
		t.Fatalf("route = %v, want borrowed", response["route"])
	}
	if _, present := response["preflight"]; present {
		t.Fatalf("a borrowed dry-run carries no preflight: %v", response)
	}
	exports.mu.Lock()
	calls := append([][3]string(nil), exports.closeRequests...)
	exports.mu.Unlock()
	if len(calls) != 0 {
		t.Fatalf("a dry-run close was executed: %v", calls)
	}
	state, found, err := store.LoadSessionState(child)
	if err != nil || !found || state != core.SessionStateRunning {
		t.Fatalf("child state = %v, found=%v, %v; want Running", state, found, err)
	}
}

// closeDryRunExports records the owning close route and answers the
// suspend preflight with a canned estimate, so the test proves the dry
// run neither reaches the close nor skips the estimate.
type closeDryRunExports struct {
	*parkingTestExports
	orchestratorCloses []string
	preflightDryRun    bool
	preflightCalls     int
}

func (e *closeDryRunExports) CloseOrchestrator(_ context.Context, id string) (any, error) {
	e.orchestratorCloses = append(e.orchestratorCloses, id)
	return map[string]any{"child_session_id": id, "closed": true}, nil
}

func (e *closeDryRunExports) SuspendPreflight(_ context.Context, id string, dryRun bool, _, _ bool) (core.SuspendPreflight, error) {
	e.preflightCalls++
	e.preflightDryRun = dryRun
	size := uint64(2048)
	return core.SuspendPreflight{SessionID: id, DryRun: &core.DryRunEstimate{GitDeltaBytes: &size}}, nil
}

func TestCloseDryRunOnOwningChildReturnsPreflightAndClosesNothing(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	const (
		parent = "parent-1"
		child  = "84296e42d46364080fb92a03e559d111"
	)
	parentRecord := runtimeTestSession(parent, core.DefaultWorkspaceID, core.SessionStateRunning)
	resumeSaveSession(t, &parentRecord)
	childRecord := runtimeTestSession(child, core.DefaultWorkspaceID, core.SessionStateRunning)
	relation := runtimeTestSubagent(child, parent)
	relation.Orchestrator = true
	resumeRegisterSubagent(t, &childRecord, relation, true)

	exports := &closeDryRunExports{parkingTestExports: newParkingTestExports(core.SessionStateRunning, nil, false)}
	response := closeDryRunResponse(t, closeDryRunBackend(exports), child, "close-dry-run-owning")
	if response["child_session_id"] != child || response["dry_run"] != true || response["closed"] != false {
		t.Fatalf("response = %v", response)
	}
	if response["route"] != "standalone_orchestrator" {
		t.Fatalf("route = %v, want standalone_orchestrator", response["route"])
	}
	preflight, ok := response["preflight"].(map[string]any)
	if !ok {
		t.Fatalf("preflight = %v, want an object", response["preflight"])
	}
	if preflight["session_id"] != child {
		t.Fatalf("preflight.session_id = %v, want %s", preflight["session_id"], child)
	}
	estimate, ok := preflight["dry_run"].(map[string]any)
	if !ok || estimate["git_delta_bytes"] != float64(2048) {
		t.Fatalf("preflight.dry_run = %v, want git_delta_bytes 2048", preflight["dry_run"])
	}
	if !exports.preflightDryRun {
		t.Fatal("the preflight was not asked for its dry-run estimate")
	}
	if len(exports.orchestratorCloses) != 0 {
		t.Fatalf("a dry-run close was executed: %v", exports.orchestratorCloses)
	}
	state, found, err := store.LoadSessionState(child)
	if err != nil || !found || state != core.SessionStateRunning {
		t.Fatalf("child state = %v, found=%v, %v; want Running", state, found, err)
	}
}

// An owning child with its target still attached previews the route a
// real close takes, without inventorying a checkout that may already be
// gone: Stopped has only cleanup left, and an interrupted close or destroy
// (Closing, Destroying) may only reuse the checkpoint already verified.
func TestCloseDryRunOnOwningChildWithTargetFollowsTheCloseRoute(t *testing.T) {
	for _, tc := range []struct {
		state     core.SessionState
		route     string
		preflight bool
	}{
		{core.SessionStateStopped, "deferred_cleanup", false},
		{core.SessionStateClosing, "recover_interrupted", false},
		{core.SessionStateDestroying, "recover_interrupted", false},
	} {
		t.Run(string(tc.state), func(t *testing.T) {
			if !isolatedTestStore(t, apiTestsModule) {
				return
			}
			const (
				parent = "parent-1"
				child  = "84296e42d46364080fb92a03e559d111"
			)
			parentRecord := runtimeTestSession(parent, core.DefaultWorkspaceID, core.SessionStateRunning)
			resumeSaveSession(t, &parentRecord)
			childRecord := runtimeTestSession(child, core.DefaultWorkspaceID, tc.state)
			workerRoot := filepath.Join(core.ShortTempDir(t), child)
			if err := os.Mkdir(workerRoot, 0o777); err != nil {
				t.Fatal(err)
			}
			childRecord.Target = core.TargetLocatorLocalBare{WorkerRoot: workerRoot}
			relation := runtimeTestSubagent(child, parent)
			relation.Orchestrator = true
			resumeRegisterSubagent(t, &childRecord, relation, true)

			exports := &closeDryRunExports{parkingTestExports: newParkingTestExports(core.SessionStateRunning, nil, false)}
			response := closeDryRunResponse(t, closeDryRunBackend(exports), child, "close-dry-run-"+string(tc.state))
			if response["child_session_id"] != child || response["dry_run"] != true || response["closed"] != false {
				t.Fatalf("response = %v", response)
			}
			if response["route"] != tc.route {
				t.Fatalf("route = %v, want %s", response["route"], tc.route)
			}
			if _, present := response["preflight"]; present != tc.preflight {
				t.Fatalf("preflight present = %v, want %v: %v", present, tc.preflight, response)
			}
			if wantCalls := map[bool]int{false: 0, true: 1}[tc.preflight]; exports.preflightCalls != wantCalls {
				t.Fatalf("the preflight was inventoried %d times, want %d", exports.preflightCalls, wantCalls)
			}
			if len(exports.orchestratorCloses) != 0 {
				t.Fatalf("a dry-run close was executed: %v", exports.orchestratorCloses)
			}
			state, found, err := store.LoadSessionState(child)
			if err != nil || !found || state != tc.state {
				t.Fatalf("child state = %v, found=%v, %v; want %v", state, found, err, tc.state)
			}
		})
	}
}

// The unsealed-Move guidance is added to a close failure, not substituted
// for it: the lifecycle reference the close error carries must survive.
func TestCloseGuidanceForUnsealedMoveKeepsTheLifecycleReference(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	const child = core.LatchRelaySession
	fixture := controller.TestFixturesInPlaceFixture(core.HarnessKindClaude, core.HarnessKindClaude)
	defer fixture.Drop()
	source := fixture.Controller.State.Sessions.GetShared(child)
	if source == nil {
		t.Fatalf("the fixture has no session %s", child)
	}
	record := *source
	record.State = core.SessionStateError
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	operation := controller.InPlaceOperation(&fixture.Controller, controller.InPlaceDestinationProfile)
	operation.Phase = core.MovePhaseCancelled
	operation.QueueAdmissionStarted = false
	operation.QueueAdmissionFinished = false
	operation.RecoverySession = nil
	if err := store.SaveMoveOperation(&operation); err != nil {
		t.Fatal(err)
	}
	failure := lifecycleFailureInternal("checkpoint failed")
	const reference = "lifecycle-0123456789abcdef0123456789abcdef"
	closeErr := fmt.Errorf("%s: %w", failure.publicMessage(lifecycleKindSuspend.failurePrefix(), reference), errors.New("checkpoint failed"))

	guided := parentUnsealedMoveGuidance(t.Context(), child, closeErr)
	text := errorChainText(guided)
	if strings.Count(text, "Reference "+reference) != 1 {
		t.Fatalf("guided error %q must carry the lifecycle reference exactly once", text)
	}
	if !strings.Contains(text, "checkpoint failed") {
		t.Fatalf("guided error %q lost the close failure detail", text)
	}
	if !strings.Contains(text, "no longer blocks parent handback") || !strings.Contains(text, "`mj resume`") {
		t.Fatalf("guided error %q lacks the unsealed-Move guidance", text)
	}
}
