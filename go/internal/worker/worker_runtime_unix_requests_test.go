// Port of the tests of mj-worker/src/worker_runtime/unix/requests.rs.

//go:build unix

package worker

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	acpschema "github.com/BrokkAi/acp-go/schema"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// handleRequest is the test-only form of handleRequestWithGate: it asks the
// published drain gate whether the request is an empty drain.
func handleRequest(ctx context.Context, relay *RelayCell, envelope core.RelayRequestEnvelope, harnessPreparation core.HarnessPreparation) (core.RelayResponseEnvelope, error) {
	emptyDrain := isEmptyDrain(relay, &envelope)
	return handleRequestWithGate(ctx, relay, envelope, harnessPreparation, emptyDrain, nil)
}

func TestStopBackgroundTaskRollsBackClaudeAckWhenCutReplayFails(t *testing.T) {
	root := t.TempDir()
	durable, err := DurableRelayOpen(root, "018f9dd2-a3b4-7c8d-9000-123456789abc", "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	durable.SetHarnessTurnPolicy(HarnessTurnPolicyClaudeAdapter)
	durable.SetBackgroundWorkPolicy(BackgroundWorkPolicyAirTasks)
	if err := durable.AirTaskChanged("root", core.AirTaskUpdateSpawned{
		TaskID: "sleeper", Description: "sleeper", CanStop: true,
	}); err != nil {
		t.Fatal(err)
	}
	readyCheckpoint(durable, "barrier-1")
	if _, err := durable.RecordObservation(core.RelayObservationWarning{Message: "held"}); err != nil {
		t.Fatal(err)
	}
	durable.injectCommitWriteFault()
	relay := NewRelayCell(durable)
	t.Cleanup(relay.Close)
	commands := newCommandChannel(1)
	answer := backgroundTaskStopResponse(context.Background(), relayRequest("stop", core.RelayRequestStopBackgroundTask{
		BackgroundTaskID: "air:4:root:sleeper",
	}), commands, relay)
	failure, failed := answer.Body.(core.RelayResponseBodyError)
	if !failed {
		t.Fatalf("failed replay must reject the stop: %#v", answer.Body)
	}
	if !strings.Contains(failure.Error.Message, "injected write failure") {
		t.Fatalf("%+v", failure.Error)
	}
	select {
	case command := <-commands.receiver():
		t.Fatalf("a rejected stop reached the ACP runtime: %#v", command)
	default:
	}
	if RelayWriteValue(relay, func(guard *DurableRelay) bool { return consumeTestClaudeStop(guard, "root") }) {
		t.Fatal("the rejected stop left a Claude acknowledgement expected")
	}
}

// Hard-won: 1e7e59c0d: snapshot recovery could overwrite a foreground tool's edit.
func TestBusyTurnSnapshotDoesNotFinishPendingIncoming(t *testing.T) {
	temp := t.TempDir()
	memory := core.ProjectMemoryLaunchConfig{
		ProjectKey:      "test",
		Root:            filepath.Join(temp, "replica"),
		BaselineRoot:    filepath.Join(temp, "baseline"),
		RepositoryRoots: map[string]string{},
		HistorySocket:   nil,
	}
	for _, path := range []string{memory.Root, memory.BaselineRoot} {
		if err := os.MkdirAll(path, 0o777); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(memory.Root, "note.md"), []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := map[string]any{"files": map[string]any{"/note.md": "original"}}
	incoming := map[string]any{"files": map[string]any{"/note.md": "incoming"}}
	record := map[string]any{"base": old, "base_version": nil, "handout": map[string]any{"id": "id", "tree": old}, "incoming": incoming}
	recordPath := filepath.Join(memory.BaselineRoot, ".hel-memory-record.json")
	recordBytes, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(recordPath, recordBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	tools := &core.ToolsInFlight{}
	kind := acpschema.ToolKindExecute
	status := acpschema.ToolCallStatusInProgress
	call := acpschema.SessionUpdate{Kind: acpschema.SessionUpdateKindToolCall, ToolCall: &acpschema.ToolCall{
		ToolCallID: "live", Title: "write", Kind: &kind, Status: &status,
	}}
	tools.ObserveForOwner(&call, 1, core.ForegroundOwnerUnowned{})
	var transfer connectionProjectMemoryTransfer
	empty := core.ProjectMemorySnapshot{Files: map[string]string{}}
	action := core.ProjectMemoryTransferActionBeginTurnSnapshot{Absorbed: nil, HeadVersion: empty.Version()}
	result, err := applyProjectMemoryTransferRequest(&memory, &transfer, action, "request", core.RelayProtocolVersion, tools)
	if err != nil {
		t.Fatal(err)
	}
	if payload, ok := result.(core.RelayResponsePayloadProjectMemoryTransfer); !ok {
		t.Fatalf("result = %#v", result)
	} else if _, busy := payload.Result.(core.ProjectMemoryTransferResultBusy); !busy {
		t.Fatalf("result = %#v", payload.Result)
	}
	if got, err := os.ReadFile(recordPath); err != nil || !bytes.Equal(got, recordBytes) {
		t.Fatalf("record = %q, %v", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(memory.Root, "note.md")); err != nil || string(got) != "original" {
		t.Fatalf("note.md = %q, %v", got, err)
	}
	tools.RetireOwner(core.ForegroundOwnerUnowned{})
	result, err = applyProjectMemoryTransferRequest(&memory, &transfer, action, "request", core.RelayProtocolVersion, tools)
	if err != nil {
		t.Fatal(err)
	}
	if payload, ok := result.(core.RelayResponsePayloadProjectMemoryTransfer); !ok {
		t.Fatalf("result = %#v", result)
	} else if _, started := payload.Result.(core.ProjectMemoryTransferResultSnapshotStarted); !started {
		t.Fatalf("result = %#v", payload.Result)
	}
	if got, err := os.ReadFile(filepath.Join(memory.Root, "note.md")); err != nil || string(got) != "incoming" {
		t.Fatalf("note.md = %q, %v", got, err)
	}
}

// Hard-won: an InstallSnapshot upload started before an in-place reload
// must not commit onto the replacement replica or its baseline.
func TestInstallSnapshotUploadRefusesCommitAfterReplicaReload(t *testing.T) {
	temp := t.TempDir()
	memory := core.ProjectMemoryLaunchConfig{
		ProjectKey:      "test",
		Root:            filepath.Join(temp, "old-replica"),
		BaselineRoot:    filepath.Join(temp, "old-baseline"),
		RepositoryRoots: map[string]string{},
		HistorySocket:   nil,
	}
	install := func(root string, tree core.ProjectMemorySnapshot) {
		t.Helper()
		store := core.NewProjectMemoryStore(root)
		if _, err := store.InstallSnapshot(&tree); err != nil {
			t.Fatal(err)
		}
	}
	snapshot := func(root string) core.ProjectMemorySnapshot {
		t.Helper()
		store := core.NewProjectMemoryStore(root)
		tree, err := store.Snapshot()
		if err != nil {
			t.Fatal(err)
		}
		return tree
	}
	oldTree := core.ProjectMemorySnapshot{Files: map[string]string{"/MEMORY.md": "old replica"}}
	install(memory.Root, oldTree)
	install(memory.BaselineRoot, oldTree)
	oldRoot, oldBaselineRoot := memory.Root, memory.BaselineRoot

	replacement := core.ProjectMemorySnapshot{Files: map[string]string{"/MEMORY.md": "must not land"}}
	wire, err := core.ProjectMemoryWireTreeEncode(replacement, core.RelayProtocolVersion)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := core.SerdeJSON(wire)
	if err != nil {
		t.Fatal(err)
	}
	tools := &core.ToolsInFlight{}
	transfer := connectionProjectMemoryTransfer{}
	started, err := applyProjectMemoryTransferRequest(&memory, &transfer, core.ProjectMemoryTransferActionBeginUpload{
		Kind:       core.ProjectMemoryUploadKindInstallSnapshot{},
		TotalBytes: uint64(len(encoded)),
	}, "begin", core.RelayProtocolVersion, tools)
	if err != nil {
		t.Fatal(err)
	}
	startedTransfer, ok := started.(core.RelayResponsePayloadProjectMemoryTransfer)
	if !ok {
		t.Fatalf("upload did not start: %#v", started)
	}
	uploadStarted, ok := startedTransfer.Result.(core.ProjectMemoryTransferResultUploadStarted)
	if !ok {
		t.Fatalf("upload did not start: %#v", started)
	}
	transferID := uploadStarted.TransferID
	if _, err := applyProjectMemoryTransferRequest(&memory, &transfer, core.ProjectMemoryTransferActionAppendUpload{
		TransferID: transferID,
		Offset:     0,
		Chunk:      base64.StdEncoding.EncodeToString(encoded),
	}, "append", core.RelayProtocolVersion, tools); err != nil {
		t.Fatal(err)
	}

	newRoot := filepath.Join(temp, "new-replica")
	newBaselineRoot := filepath.Join(temp, "new-baseline")
	newTree := core.ProjectMemorySnapshot{Files: map[string]string{"/MEMORY.md": "new replica"}}
	newBaselineTree := core.ProjectMemorySnapshot{Files: map[string]string{"/MEMORY.md": "new baseline"}}
	install(newRoot, newTree)
	install(newBaselineRoot, newBaselineTree)
	memory.Root = newRoot
	memory.BaselineRoot = newBaselineRoot
	memory.ProjectKey = "reloaded"

	_, err = applyProjectMemoryTransferRequest(&memory, &transfer, core.ProjectMemoryTransferActionCommitUpload{
		TransferID: transferID,
	}, "commit", core.RelayProtocolVersion, tools)
	if err == nil || !strings.Contains(err.Error(), "project-memory replica changed after upload started") {
		t.Fatalf("%v", err)
	}
	if transfer.active != nil {
		t.Fatalf("the upload is still active: %#v", transfer.active)
	}
	if got := snapshot(memory.Root); !reflect.DeepEqual(got, newTree) {
		t.Fatalf("%#v", got)
	}
	if got := snapshot(memory.BaselineRoot); !reflect.DeepEqual(got, newBaselineTree) {
		t.Fatalf("%#v", got)
	}
	if got := snapshot(oldRoot); !reflect.DeepEqual(got, oldTree) {
		t.Fatalf("%#v", got)
	}
	if got := snapshot(oldBaselineRoot); !reflect.DeepEqual(got, oldTree) {
		t.Fatalf("%#v", got)
	}
}

func requestsCodexLogin(t *testing.T, refreshed string) []byte {
	t.Helper()
	encoded, err := json.Marshal(map[string]any{
		"auth_mode":    "chatgpt",
		"tokens":       map[string]any{"access_token": "access-" + refreshed},
		"last_refresh": refreshed,
	})
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

// Hard-won: #1485: an install used bytes captured before waiting for the harness refresh lock.
func TestCredentialInstallReportsTheNewerFileFoundAfterWaitingForNativeLock(t *testing.T) {
	home := t.TempDir()
	marker := filepath.Join(home, "auth.json")
	initial := requestsCodexLogin(t, "2026-09-25T20:00:00Z")
	incoming := requestsCodexLogin(t, "2026-09-25T21:00:00Z")
	latest := requestsCodexLogin(t, "2026-09-25T22:00:00Z")
	if err := os.WriteFile(marker, initial, 0o600); err != nil {
		t.Fatal(err)
	}
	held, err := core.CredentialWriteGuardAcquire(context.Background(), core.HarnessKindCodex, marker)
	if err != nil {
		t.Fatal(err)
	}
	endpoint := CredentialEndpoint{
		NoGithubCredentials: false,
		Harness:             core.HarnessKindCodex,
		Home:                home,
		Marker:              marker,
	}
	data := base64.StdEncoding.EncodeToString(incoming)
	relayRoot := t.TempDir()
	relay, err := DurableRelayOpen(relayRoot, "credential-lock-race", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	identity := relay.loginIdentity
	fingerprint := core.CredentialFingerprint(initial)
	identity.observeFile(&fingerprint)
	install := core.Spawn(func() core.RelayResponseEnvelope {
		return credentialResponse(context.Background(), core.RelayRequestEnvelope{
			RequestID:       "credential-lock-race",
			ProtocolVersion: core.RelayProtocolVersion,
			Request:         core.RelayRequestInstallCredentials{Data: data},
		}, credentialEndpointResult{endpoint: endpoint}, endpoint.Home, identity)
	})
	select {
	case <-install.Done():
		t.Fatal("install must wait for the held destination lock")
	case <-time.After(200 * time.Millisecond):
	}
	if err := os.WriteFile(marker, latest, 0o600); err != nil {
		t.Fatal(err)
	}
	held.Release()

	response := testSupportWaitFor("the credential install", func() core.RelayResponseEnvelope {
		response, err := install.Join(context.Background())
		if err != nil {
			t.Error(err)
		}
		return response
	})
	ok, isOk := response.Body.(core.RelayResponseBodyOk)
	if !isOk {
		t.Fatalf("unexpected credential install response: %#v", response)
	}
	state, isState := ok.Payload.(core.RelayResponsePayloadCredentialState)
	if !isState {
		t.Fatalf("unexpected credential install response: %#v", response)
	}
	if !state.Present {
		t.Fatal("the installed login is absent")
	}
	if want := core.CredentialFingerprint(latest); state.Fingerprint != want {
		t.Fatalf("fingerprint %s, want %s", state.Fingerprint, want)
	}
	held2 := relay.OperationalState().HeldLoginFingerprint
	if held2 == nil || *held2 != state.Fingerprint {
		t.Fatalf("held login fingerprint %v", held2)
	}
	stored, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(stored, latest) {
		t.Fatal("the newer login was overwritten")
	}
}
