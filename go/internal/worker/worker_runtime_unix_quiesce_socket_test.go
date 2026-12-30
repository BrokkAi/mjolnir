// Port of the quiescence tests of mj-worker/src/worker_runtime/unix.rs
// preparation_tests that go through a relay connection.

//go:build unix || windows

package worker

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func quiesceSocketOnly(t *testing.T, relay *RelayCell) preparationControlServer {
	t.Helper()
	return startControlServer(t, t.TempDir(), relay, newDispatchWakeChannel(), defaultConnectionRuntime(),
		newSharedCredentials(credentialEndpointResult{err: os.ErrNotExist}))
}

func TestQuiescenceAttachmentSpoilsCutButHousekeepingDoesNot(t *testing.T) {
	root := t.TempDir()
	relay := preparationTestRelay(t, root)
	t.Cleanup(relay.Close)
	cut := RelayWriteValue(relay, func(guard *DurableRelay) core.RelayCursor { return readyCheckpoint(guard, "barrier-1") })
	server := quiesceSocketOnly(t, relay)
	housekeeping := server.request(t, "housekeeping", core.RelayRequestPollSubagentQueue{Acknowledged: new(uint64)})
	if _, ok := housekeeping.Body.(core.RelayResponseBodyOk); !ok {
		t.Fatalf("housekeeping answered %#v", housekeeping.Body)
	}
	holdsCut := func() bool {
		return RelayReadValue(relay, func(guard *DurableRelay) bool {
			_, refused := guard.closeCutRefusal("barrier-1", &cut)
			return !refused
		})
	}
	if !holdsCut() {
		t.Fatal("housekeeping spoiled the cut")
	}
	image := []byte("\x89PNG\r\n\x1a\nexample")
	reference, err := core.NewAttachmentRef(image, "image/png", 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	response := server.request(t, "attachment", core.RelayRequestInstallAttachment{
		Reference: reference,
		Data:      base64.StdEncoding.EncodeToString(image),
	})
	if _, ok := response.Body.(core.RelayResponseBodyOk); !ok {
		t.Fatalf("the attachment install answered %#v", response.Body)
	}
	if holdsCut() {
		t.Fatal("an attachment install did not spoil the cut")
	}
	if _, err := os.Stat(filepath.Join(root, core.WorkerSuspendRequest)); err == nil {
		t.Fatal("a suspend request was recorded")
	}
}

func TestQuiescenceRejectsConnectionControlsBeforeDispatch(t *testing.T) {
	root := t.TempDir()
	relay := preparationTestRelay(t, root)
	t.Cleanup(relay.Close)
	RelayWriteValue(relay, func(guard *DurableRelay) struct{} {
		operation := "operation"
		guard.setQuiescedOperation(&operation)
		return struct{}{}
	})
	commands := newCommandChannel(4)
	response := elicitationResponse(t.Context(), relayRequest("answer", core.RelayRequestRespondElicitation{
		ElicitationID: "question",
		Response:      core.ElicitationResponse{Action: core.ElicitationResponseCancel},
	}), commands, relay)
	if !quiesceInvalidState(response.Body) {
		t.Fatalf("an elicitation answer in a quiescing relay: %#v", response.Body)
	}
	response = backgroundTaskStopResponse(t.Context(), relayRequest("stop", core.RelayRequestStopBackgroundTask{
		BackgroundTaskID: "task",
	}), commands, relay, nil, nil)
	if !quiesceInvalidState(response.Body) {
		t.Fatalf("a background task stop in a quiescing relay: %#v", response.Body)
	}
	select {
	case <-commands.rx.Ready():
		command, _, _ := commands.rx.TryRecv()
		t.Fatalf("a refused control reached the ACP runtime: %#v", command)
	default:
	}
}

func TestQuiescenceSocketRejectsFileMutationsButAllowsStatus(t *testing.T) {
	root := t.TempDir()
	relay := preparationTestRelay(t, root)
	t.Cleanup(relay.Close)
	RelayWriteValue(relay, func(guard *DurableRelay) struct{} {
		relay.mutationGate.mu.Lock()
		relay.mutationGate.quiesced = true
		relay.mutationGate.mu.Unlock()
		operation := "operation"
		guard.setQuiescedOperation(&operation)
		return struct{}{}
	})
	server := quiesceSocketOnly(t, relay)
	var emptySnapshot core.ProjectMemorySnapshot
	acknowledged := uint64(1)
	for _, operation := range []core.RelayRequest{
		core.RelayRequestInstallCredentials{Data: "data"},
		core.RelayRequestInstallGithubToken{Data: "data"},
		core.RelayRequestRemoveAwsCredentials{},
		core.RelayRequestProjectMemoryTransfer{Action: core.ProjectMemoryTransferActionCommitUpload{TransferID: 1}},
		core.RelayRequestProjectMemoryTransfer{Action: core.ProjectMemoryTransferActionBeginTurnSnapshot{
			Absorbed: nil, HeadVersion: emptySnapshot.Version(),
		}},
		core.RelayRequestPollSubagentQueue{Acknowledged: &acknowledged},
		core.RelayRequestAckRetiredLogin{ID: "id", Fingerprint: "fingerprint"},
	} {
		answer := server.request(t, "file-mutation", operation)
		if !quiesceInvalidState(answer.Body) {
			t.Fatalf("%T answered %#v", operation, answer.Body)
		}
	}
	if class := quiescedRequestClass(core.RelayRequestPollSubagentQueue{Acknowledged: nil}); class != quiescedRequestInspect {
		t.Fatalf("an unacknowledged poll is class %v", class)
	}
	for _, action := range []core.ProjectMemoryTransferAction{
		core.ProjectMemoryTransferActionBeginSnapshot{},
		core.ProjectMemoryTransferActionReadSnapshotPage{TransferID: 1, Offset: 0},
		core.ProjectMemoryTransferActionBeginUpload{Kind: core.ProjectMemoryUploadKindInstallSnapshot{}, TotalBytes: 0},
		core.ProjectMemoryTransferActionAppendUpload{TransferID: 1, Offset: 0, Chunk: ""},
		core.ProjectMemoryTransferActionAbort{TransferID: 1},
	} {
		if class := quiescedRequestClass(core.RelayRequestProjectMemoryTransfer{Action: action}); class != quiescedRequestInspect {
			t.Fatalf("%T is class %v", action, class)
		}
	}
	answer := server.request(t, "status", core.RelayRequestStatus{})
	ok, isOk := answer.Body.(core.RelayResponseBodyOk)
	if !isOk {
		t.Fatalf("status answered %#v", answer.Body)
	}
	if _, status := ok.Payload.(core.RelayResponsePayloadStatus); !status {
		t.Fatalf("status answered %#v", ok.Payload)
	}
}
