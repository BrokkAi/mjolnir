// Port of turn_memory_delivery_notifies_only_for_changed_replica of
// mj-session-runtime/src/session_manager/tests.rs.

//go:build unix

package sessionruntime

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Hard-won: 3c9929f33: turn delivery changed memory without telling the agent to reread it.
func TestTurnMemoryDeliveryNotifiesOnlyForChangedReplica(t *testing.T) {
	if !isolatedProjectionChild(t, "MJ_TEST_TURN_MEMORY_NOTICE_CHILD") {
		return
	}
	ctx := context.Background()
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	temp := writableTempDir(t)
	for _, mode := range []string{"in_sync", "equal", "stale", "changed"} {
		base := pmSnapshot("/note.md", "old")
		canonical := pmSnapshot("/note.md", "old")
		if mode == "stale" || mode == "changed" {
			canonical.Files["/note.md"] = "foreign"
			canonical.Files["/new.md"] = "new"
		}
		root := filepath.Join(temp, mode, "memory")
		state, err := core.ReadCanonicalState(root)
		if err != nil {
			t.Fatal(err)
		}
		if outcome, err := core.CommitCanonical(root, &state, "other", &canonical, nil); err != nil || outcome != core.SwapOutcomeSwapped {
			t.Fatalf("%s: seed canonical memory: %v, %v", mode, outcome, err)
		}
		wireBase, err := core.ProjectMemoryWireTreeEncode(base, core.RelayProtocolVersion)
		if err != nil {
			t.Fatal(err)
		}
		wireTree, err := core.ProjectMemoryWireTreeEncode(base, core.RelayProtocolVersion)
		if err != nil {
			t.Fatal(err)
		}
		encoded, err := core.SerdeJSON(core.ProjectMemoryTurnSnapshot{Base: wireBase, ID: mode + "-handout", Tree: wireTree})
		if err != nil {
			t.Fatal(err)
		}
		controller, peerConn := bufferedDuplex(t)
		// A worker older than the delta protocol still takes the whole-tree path.
		relayClient := duplexRelayClientAt(controller, core.LeasedRelaySession, core.RelayProjectMemoryDeltaProtocol-1)
		peerDone := make(chan struct{})
		go func() {
			defer close(peerDone)
			reader := bufio.NewReader(peerConn)
			count := 5
			if mode == "in_sync" {
				count = 1
			}
			for expected := 0; expected < count; expected++ {
				line, err := reader.ReadBytes('\n')
				if err != nil {
					t.Errorf("%s: read request %d: %v", mode, expected, err)
					return
				}
				var request core.RelayRequestEnvelope
				if err := json.Unmarshal(line, &request); err != nil {
					t.Errorf("%s: decode request %d: %v", mode, expected, err)
					return
				}
				transfer, ok := request.Request.(core.RelayRequestProjectMemoryTransfer)
				if !ok {
					t.Errorf("%s: unexpected request %T", mode, request.Request)
					return
				}
				var result core.ProjectMemoryTransferResult
				switch action := transfer.Action.(type) {
				case core.ProjectMemoryTransferActionBeginTurnSnapshot:
					if expected != 0 {
						t.Errorf("%s: unexpected action %#v", mode, action)
						return
					}
					if mode == "in_sync" {
						result = core.ProjectMemoryTransferResultInSync{}
					} else {
						result = core.ProjectMemoryTransferResultSnapshotStarted{TransferID: 1, TotalBytes: uint64(len(encoded))}
					}
				case core.ProjectMemoryTransferActionReadSnapshotPage:
					if expected != 1 || action.TransferID != 1 || action.Offset != 0 {
						t.Errorf("%s: unexpected action %#v", mode, action)
						return
					}
					result = core.ProjectMemoryTransferResultSnapshotPage{
						TransferID: 1,
						Offset:     0,
						NextOffset: uint64(len(encoded)),
						Complete:   true,
						Chunk:      base64.StdEncoding.EncodeToString(encoded),
					}
				case core.ProjectMemoryTransferActionBeginUpload:
					if expected != 2 {
						t.Errorf("%s: unexpected action %#v", mode, action)
						return
					}
					result = core.ProjectMemoryTransferResultUploadStarted{TransferID: 2}
				case core.ProjectMemoryTransferActionAppendUpload:
					chunk, err := base64.StdEncoding.DecodeString(action.Chunk)
					if expected != 3 || action.TransferID != 2 || err != nil {
						t.Errorf("%s: unexpected action %#v", mode, action)
						return
					}
					result = core.ProjectMemoryTransferResultUploadProgress{TransferID: 2, NextOffset: action.Offset + uint64(len(chunk))}
				case core.ProjectMemoryTransferActionCommitUpload:
					if expected != 4 || action.TransferID != 2 {
						t.Errorf("%s: unexpected action %#v", mode, action)
						return
					}
					outcome := core.ProjectMemoryDeliveryOutcomeDelivered
					if mode == "stale" {
						outcome = core.ProjectMemoryDeliveryOutcomeStale
					}
					result = core.ProjectMemoryTransferResultDelivered{Outcome: outcome}
				default:
					t.Errorf("%s: unexpected action: %#v", mode, action)
					return
				}
				response := core.RelayResponseEnvelope{
					RequestID:       request.RequestID,
					ProtocolVersion: request.ProtocolVersion,
					Body:            core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadProjectMemoryTransfer{Result: result}},
				}
				if err := core.WriteRelayFrame(peerConn, response); err != nil {
					t.Errorf("%s: write response %d: %v", mode, expected, err)
					return
				}
			}
		}()
		target := &sessiontypes.ProjectMemorySyncTarget{CanonicalRoot: root, Relay: core.NewCommandSpec("unused", []string{"unused"})}
		config := core.DefaultConfig()
		completed, err := SyncTurnProjectMemory(ctx, relayClient, target, core.LeasedRelaySession, &config)
		if err != nil || !completed {
			t.Fatalf("%s: sync = %v, %v", mode, completed, err)
		}
		<-peerDone
		relayClient.Close()
		notices, err := store.PendingMailboxEvents(10)
		if err != nil {
			t.Fatal(err)
		}
		if mode != "changed" {
			if len(notices) != 0 {
				t.Fatalf("%s must not enqueue a notice", mode)
			}
			continue
		}
		if len(notices) != 1 {
			t.Fatalf("%s: %d notices, want 1", mode, len(notices))
		}
		var event core.MailboxEvent
		if err := json.Unmarshal([]byte(notices[0].EventJSON), &event); err != nil {
			t.Fatal(err)
		}
		if event.Source != "project-memory" {
			t.Fatalf("source %q", event.Source)
		}
		if event.Wake || notices[0].Unpark {
			t.Fatalf("wake %v unpark %v", event.Wake, notices[0].Unpark)
		}
		if !strings.HasPrefix(event.Key, "project-memory:"+core.LeasedRelaySession+":") {
			t.Fatalf("key %q", event.Key)
		}
		want := core.MailboxEventBodyPlainText{Text: "Project memory changed. Reread MEMORY.md and the affected notes. Added new.md. Updated note.md."}
		if event.Body != core.MailboxEventBody(want) {
			t.Fatalf("body %#v, want %#v", event.Body, want)
		}
	}
}
