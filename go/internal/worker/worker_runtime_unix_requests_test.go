// Port of the tests of mj-worker/src/worker_runtime/unix/requests.rs.

//go:build unix || windows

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
	return handleRequestWithGate(ctx, relay, envelope, harnessPreparation, emptyDrain)
}

func TestStopBackgroundTaskRollsBackClaudeAckWhenCutReplayFails(t *testing.T) {
	root := t.TempDir()
	durable, err := openRelay(t, root, "018f9dd2-a3b4-7c8d-9000-123456789abc", "1.0.0")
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
	}), commands, relay, nil, nil)
	failure, failed := answer.Body.(core.RelayResponseBodyError)
	if !failed {
		t.Fatalf("failed replay must reject the stop: %#v", answer.Body)
	}
	if !strings.Contains(failure.Error.Message, "injected write failure") {
		t.Fatalf("%+v", failure.Error)
	}
	select {
	case <-commands.rx.Ready():
		command, _, _ := commands.rx.TryRecv()
		t.Fatalf("a rejected stop reached the ACP runtime: %#v", command)
	default:
	}
	if RelayWriteValue(relay, func(guard *DurableRelay) bool { return consumeTestClaudeStop(guard, "root") }) {
		t.Fatal("the rejected stop left a Claude acknowledgement expected")
	}

	// A monitor stop never reaches the ACP runtime: it runs on this
	// goroutine through the utility stopper, with no command channel.
	if _, _, err := durable.CancelCheckpointBarrierOnDisconnect("barrier-1"); err != nil {
		t.Fatal(err)
	}
	if registered, err := durable.registerMonitor("watcher", "watching"); err != nil || !registered {
		t.Fatalf("register monitor: %v %v", registered, err)
	}
	var stopped []string
	stopMonitor := func(ctx context.Context, taskID string) error {
		stopped = append(stopped, taskID)
		RelayWriteValue(relay, func(guard *DurableRelay) bool { return guard.cancelMonitor(taskID) })
		return nil
	}
	answer = backgroundTaskStopResponse(context.Background(), relayRequest("monitor-stop", core.RelayRequestStopBackgroundTask{
		BackgroundTaskID: "monitor:watcher",
	}), nil, relay, stopMonitor, nil)
	okBody, isOK := answer.Body.(core.RelayResponseBodyOk)
	if !isOK {
		t.Fatalf("a monitor stop without an ACP runtime: %#v", answer.Body)
	}
	if payload, isStop := okBody.Payload.(core.RelayResponsePayloadBackgroundTaskStopRequested); !isStop || payload.BackgroundTaskID != "monitor:watcher" {
		t.Fatalf("%#v", okBody.Payload)
	}
	if len(stopped) != 1 || stopped[0] != "watcher" {
		t.Fatalf("stopped %v", stopped)
	}
	if !RelayWriteValue(relay, func(guard *DurableRelay) bool { return guard.activeMonitors["watcher"].cancelled }) {
		t.Fatal("the monitor stop did not cancel the monitor")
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

func TestCodexHeldLoginChangesFromTokenToAPIKey(t *testing.T) {
	home := t.TempDir()
	endpoint := CredentialEndpoint{Harness: core.HarnessKindCodex, Home: home, Marker: filepath.Join(home, "auth.json")}
	relay, err := openRelay(t, t.TempDir(), "credential-lock-race", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	setVerdictHarness(t, relay, endpoint.Harness)
	for _, data := range [][]byte{requestsCodexLogin(t, "2026-09-25T20:00:00Z"), []byte(`{"OPENAI_API_KEY":"fixture"}`)} {
		if err := os.WriteFile(endpoint.Marker, data, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := readHeldLogin(t.Context(), &endpoint, relay.loginIdentity); err != nil {
			t.Fatal(err)
		}
		want, ok := core.CodexAccessTokenFingerprint(data)
		if !ok {
			want = core.CredentialFingerprint(data)
		}
		if got := relay.OperationalState().HeldLoginFingerprint; got == nil || *got != want {
			t.Fatalf("held %v want %s", got, want)
		}
		if _, token := relay.loginIdentity.snapshot(); !ok && token != nil {
			t.Fatal("API key retained a failed-turn token")
		}
	}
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
	relay, err := openRelay(t, relayRoot, "credential-lock-race", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	identity := relay.loginIdentity
	identity.installLogin(core.LoginIdentity(core.HarnessKindCodex, initial))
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
	token, found := core.CodexAccessTokenFingerprint(latest)
	if !found || held2 == nil || *held2 != token {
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

// deltaConnection drives the worker's transfer handler directly, as one relay
// connection.
type deltaConnection struct {
	t        *testing.T
	memory   core.ProjectMemoryLaunchConfig
	transfer connectionProjectMemoryTransfer
	tools    *core.ToolsInFlight
}

const deltaRequestID = "relay-ffffffffffffffff-18446744073709551615"

func newDeltaConnection(t *testing.T, directory string, tree core.ProjectMemorySnapshot) *deltaConnection {
	t.Helper()
	memory := core.ProjectMemoryLaunchConfig{
		ProjectKey:      "test",
		Root:            filepath.Join(directory, "replica"),
		BaselineRoot:    filepath.Join(directory, "baseline"),
		RepositoryRoots: map[string]string{},
	}
	for _, root := range []string{memory.BaselineRoot, memory.Root} {
		if err := core.RenderMemoryTree(root, &tree, false); err != nil {
			t.Fatal(err)
		}
	}
	return &deltaConnection{t: t, memory: memory, tools: &core.ToolsInFlight{}}
}

func (c *deltaConnection) step(action core.ProjectMemoryTransferAction) (core.ProjectMemoryTransferResult, error) {
	c.t.Helper()
	payload, err := applyProjectMemoryTransferRequest(&c.memory, &c.transfer, action, deltaRequestID, core.RelayProtocolVersion, c.tools)
	if err != nil {
		return nil, err
	}
	transfer, ok := payload.(core.RelayResponsePayloadProjectMemoryTransfer)
	if !ok {
		c.t.Fatalf("unexpected payload %#v", payload)
	}
	return transfer.Result, nil
}

// download reads every page of the download started announced.
func (c *deltaConnection) download(started core.ProjectMemoryTransferResult) ([]byte, int) {
	c.t.Helper()
	announced, ok := started.(core.ProjectMemoryTransferResultSnapshotStarted)
	if !ok {
		c.t.Fatalf("no download started: %#v", started)
	}
	var bytes []byte
	pages := 0
	for {
		result, err := c.step(core.ProjectMemoryTransferActionReadSnapshotPage{
			TransferID: announced.TransferID,
			Offset:     uint64(len(bytes)),
		})
		if err != nil {
			c.t.Fatal(err)
		}
		page, ok := result.(core.ProjectMemoryTransferResultSnapshotPage)
		if !ok {
			c.t.Fatalf("not a page: %#v", result)
		}
		chunk, err := base64.StdEncoding.DecodeString(page.Chunk)
		if err != nil {
			c.t.Fatal(err)
		}
		bytes = append(bytes, chunk...)
		pages++
		if page.NextOffset != uint64(len(bytes)) {
			c.t.Fatalf("next offset %d, have %d bytes", page.NextOffset, len(bytes))
		}
		if page.Complete {
			if announced.TotalBytes != uint64(len(bytes)) {
				c.t.Fatalf("announced %d bytes, read %d", announced.TotalBytes, len(bytes))
			}
			return bytes, pages
		}
	}
}

func (c *deltaConnection) manifest(head core.ProjectMemorySnapshot) *core.ProjectMemoryTurnManifest {
	c.t.Helper()
	started, err := c.step(core.ProjectMemoryTransferActionBeginTurnManifest{HeadVersion: head.Version()})
	if err != nil {
		c.t.Fatal(err)
	}
	if _, inSync := started.(core.ProjectMemoryTransferResultInSync); inSync {
		return nil
	}
	bytes, _ := c.download(started)
	var manifest core.ProjectMemoryTurnManifest
	if err := core.DecodeGzipJSON(bytes, &manifest); err != nil {
		c.t.Fatal(err)
	}
	return &manifest
}

func (c *deltaConnection) blobs(id string, digests []string) (map[string]string, int, error) {
	c.t.Helper()
	started, err := c.step(core.ProjectMemoryTransferActionReadTurnBlobs{ID: id, Digests: digests})
	if err != nil {
		return nil, 0, err
	}
	bytes, pages := c.download(started)
	var batch core.ProjectMemoryBlobBatch
	if err := core.DecodeGzipJSON(bytes, &batch); err != nil {
		c.t.Fatal(err)
	}
	return batch.Blobs, pages, nil
}

func (c *deltaConnection) deliverDelta(id string, version core.TreeVersion, delta core.ProjectMemoryDeliverDelta) (core.ProjectMemoryTransferResult, error) {
	c.t.Helper()
	bytes, err := core.EncodeGzipJSON(delta)
	if err != nil {
		c.t.Fatal(err)
	}
	result, err := c.step(core.ProjectMemoryTransferActionBeginUpload{
		Kind:       core.ProjectMemoryUploadKindDeliverDelta{ID: id, Version: version},
		TotalBytes: uint64(len(bytes)),
	})
	if err != nil {
		return nil, err
	}
	started, ok := result.(core.ProjectMemoryTransferResultUploadStarted)
	if !ok {
		c.t.Fatal("upload did not start")
	}
	capacity, err := core.ProjectMemoryTransferRequestChunkBytes(core.RelayProtocolVersion, deltaRequestID)
	if err != nil {
		c.t.Fatal(err)
	}
	offset := uint64(0)
	for start := 0; start < len(bytes); start += capacity {
		chunk := bytes[start:min(start+capacity, len(bytes))]
		if _, err := c.step(core.ProjectMemoryTransferActionAppendUpload{
			TransferID: started.TransferID,
			Offset:     offset,
			Chunk:      base64.StdEncoding.EncodeToString(chunk),
		}); err != nil {
			return nil, err
		}
		offset += uint64(len(chunk))
	}
	return c.step(core.ProjectMemoryTransferActionCommitUpload{TransferID: started.TransferID})
}

func (c *deltaConnection) replica() core.ProjectMemorySnapshot {
	c.t.Helper()
	store := core.NewProjectMemoryStore(c.memory.Root)
	snapshot, err := store.Snapshot()
	if err != nil {
		c.t.Fatal(err)
	}
	return snapshot
}

func (c *deltaConnection) baseline() core.ProjectMemorySnapshot {
	c.t.Helper()
	store := core.NewProjectMemoryStore(c.memory.BaselineRoot)
	snapshot, err := store.Snapshot()
	if err != nil {
		c.t.Fatal(err)
	}
	return snapshot
}

func deltaIncompressible(length int) string {
	state := uint64(0x9e37_79b9_7f4a_7c15)
	out := make([]byte, length)
	for index := range out {
		state ^= state << 13
		state ^= state >> 7
		state ^= state << 17
		out[index] = byte('!' + state%90)
	}
	return string(out)
}

func deltaMemoryTree(files map[string]string) core.ProjectMemorySnapshot {
	return core.ProjectMemorySnapshot{Files: files}
}

func deltaDelivered(result core.ProjectMemoryTransferResult, err error) bool {
	if err != nil {
		return false
	}
	delivered, ok := result.(core.ProjectMemoryTransferResultDelivered)
	return ok && delivered.Outcome == core.ProjectMemoryDeliveryOutcomeDelivered
}

func TestTurnManifestServesOnlyItsFrozenSnapshotAcrossPagesAndBusyProbes(t *testing.T) {
	temp := t.TempDir()
	big := deltaIncompressible(10 * 1024 * 1024)
	base := deltaMemoryTree(map[string]string{
		"/a.md":   strings.Repeat("alpha\n", 20_000),
		"/b.md":   "bravo\n",
		"/big.md": big,
	})
	worker := newDeltaConnection(t, temp, base)
	head := deltaMemoryTree(map[string]string{"/other.md": "canonical moved\n"})

	// Nothing frozen yet.
	if _, _, err := worker.blobs("any", []string{core.FileContentDigest("x")}); err == nil {
		t.Fatal("blobs of a missing snapshot were served")
	}

	// A local edit and an addition make the replica differ from `base`.
	if err := os.WriteFile(filepath.Join(worker.memory.Root, "a.md"), []byte(strings.Repeat("alpha local\n", 20_000)), 0o666); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worker.memory.Root, "new.md"), []byte("new\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	local := deltaMemoryTree(map[string]string{
		"/a.md":   strings.Repeat("alpha local\n", 20_000),
		"/b.md":   "bravo\n",
		"/big.md": big,
		"/new.md": "new\n",
	})
	manifest := worker.manifest(head)
	if manifest == nil {
		t.Fatal("the worker is behind head")
	}
	if !reflect.DeepEqual(manifest.Base, base.Manifest()) {
		t.Fatalf("base manifest %v", manifest.Base)
	}
	if manifest.Tree == nil || !reflect.DeepEqual(*manifest.Tree, local.Manifest()) {
		t.Fatalf("tree manifest %v", manifest.Tree)
	}

	// A busy probe is refused and keeps the frozen snapshot usable.
	kind := acpschema.ToolKindExecute
	status := acpschema.ToolCallStatusInProgress
	call := acpschema.SessionUpdate{Kind: acpschema.SessionUpdateKindToolCall, ToolCall: &acpschema.ToolCall{
		ToolCallID: "live", Title: "write", Kind: &kind, Status: &status,
	}}
	worker.tools.ObserveForOwner(&call, 1, core.ForegroundOwnerUnowned{})
	busy, err := worker.step(core.ProjectMemoryTransferActionBeginTurnManifest{HeadVersion: head.Version()})
	if err != nil {
		t.Fatal(err)
	}
	if _, isBusy := busy.(core.ProjectMemoryTransferResultBusy); !isBusy {
		t.Fatalf("result = %#v", busy)
	}
	worker.tools.RetireOwner(core.ForegroundOwnerUnowned{})

	// Only the frozen contents are served, by exact digest, and a page
	// sequence larger than one relay frame reassembles.
	edited := core.FileContentDigest(local.Files["/a.md"])
	blobs, pages, err := worker.blobs(manifest.ID, []string{edited})
	if err != nil {
		t.Fatal(err)
	}
	if blobs[edited] != local.Files["/a.md"] {
		t.Fatal("the edited blob differs")
	}
	if pages < 1 {
		t.Fatalf("pages = %d", pages)
	}
	bigDigest := core.FileContentDigest(big)
	blobs, pages, err = worker.blobs(manifest.ID, []string{bigDigest, bigDigest})
	if err != nil {
		t.Fatal(err)
	}
	if len(blobs) != 1 {
		t.Fatalf("repeated digests are served once, got %d", len(blobs))
	}
	if blobs[bigDigest] != big {
		t.Fatal("the big blob differs")
	}
	if pages <= 1 {
		t.Fatalf("a 10 MiB blob must span relay frames, got %d", pages)
	}
	if _, _, err := worker.blobs(manifest.ID, []string{core.FileContentDigest("never seen")}); err == nil {
		t.Fatal("a digest outside the snapshot was served")
	}
	if _, _, err := worker.blobs(manifest.ID, []string{"not-a-digest"}); err == nil {
		t.Fatal("a malformed digest was served")
	}
	if _, _, err := worker.blobs("another-handout", []string{edited}); err == nil {
		t.Fatal("another handout's blobs were served")
	}

	// Abort drops the snapshot.
	started, err := worker.step(core.ProjectMemoryTransferActionReadTurnBlobs{
		ID:      manifest.ID,
		Digests: []string{core.FileContentDigest(big)},
	})
	if err != nil {
		t.Fatal(err)
	}
	announced, ok := started.(core.ProjectMemoryTransferResultSnapshotStarted)
	if !ok {
		t.Fatalf("no download: %#v", started)
	}
	if _, err := worker.step(core.ProjectMemoryTransferActionAbort{TransferID: announced.TransferID}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := worker.blobs(manifest.ID, []string{core.FileContentDigest(big)}); err == nil {
		t.Fatal("an aborted snapshot served blobs")
	}
}

func TestAPurePullSendsOneManifestAndAppliesADeltaThatReusesFrozenContents(t *testing.T) {
	temp := t.TempDir()
	base := deltaMemoryTree(map[string]string{
		"/a.md":    strings.Repeat("alpha\n", 20_000),
		"/b.md":    "bravo\n",
		"/gone.md": "gone\n",
	})
	worker := newDeltaConnection(t, temp, base)
	// Canonical changed one file, deleted another and added one.
	merged := deltaMemoryTree(map[string]string{
		"/a.md":     strings.Repeat("alpha\n", 20_000),
		"/b.md":     "bravo changed elsewhere\n",
		"/added.md": "added elsewhere\n",
	})

	manifest := worker.manifest(merged)
	if manifest == nil {
		t.Fatal("the worker is behind head")
	}
	if manifest.Tree != nil {
		t.Fatal("no local edit: one manifest")
	}
	if !reflect.DeepEqual(manifest.Base, base.Manifest()) {
		t.Fatalf("base manifest %v", manifest.Base)
	}

	// The delta carries only contents the worker does not already hold.
	known := base.ContentBlobs()
	blobs := map[string]string{}
	for _, text := range merged.Files {
		if _, held := known[core.FileContentDigest(text)]; !held {
			blobs[core.FileContentDigest(text)] = text
		}
	}
	if len(blobs) != 2 {
		t.Fatalf("blobs = %d", len(blobs))
	}
	delta := core.ProjectMemoryDeliverDelta{Manifest: merged.Manifest(), Blobs: blobs}
	if !deltaDelivered(worker.deliverDelta(manifest.ID, merged.Version(), delta)) {
		t.Fatal("the delta was not delivered")
	}
	if !reflect.DeepEqual(worker.replica(), merged) {
		t.Fatalf("replica = %v", worker.replica())
	}

	// The spent snapshot cannot serve contents again, and the worker is now
	// in sync with the head it was delivered.
	if _, _, err := worker.blobs(manifest.ID, []string{core.FileContentDigest("bravo\n")}); err == nil {
		t.Fatal("a spent snapshot served blobs")
	}
	if worker.manifest(merged) != nil {
		t.Fatal("the worker is not in sync")
	}
}

func TestADeltaThatDoesNotVerifyIsRefusedWithoutTouchingTheReplica(t *testing.T) {
	temp := t.TempDir()
	base := deltaMemoryTree(map[string]string{"/a.md": "alpha\n", "/b.md": "bravo\n"})
	head := deltaMemoryTree(map[string]string{"/a.md": "alpha elsewhere\n", "/b.md": "bravo\n"})
	merged := head
	blob := func(text string) map[string]string { return map[string]string{core.FileContentDigest(text): text} }
	honest := core.ProjectMemoryDeliverDelta{Manifest: merged.Manifest(), Blobs: blob("alpha elsewhere\n")}
	worker := newDeltaConnection(t, temp, base)
	untouchedReplica, untouchedBaseline := worker.replica(), worker.baseline()

	for _, tc := range []struct {
		name    string
		delta   core.ProjectMemoryDeliverDelta
		version core.TreeVersion
	}{
		{
			"a blob that does not match its digest",
			core.ProjectMemoryDeliverDelta{
				Manifest: honest.Manifest,
				Blobs:    map[string]string{core.FileContentDigest("alpha elsewhere\n"): "tampered\n"},
			},
			merged.Version(),
		},
		{
			"a manifest digest nobody supplied",
			core.ProjectMemoryDeliverDelta{Manifest: honest.Manifest, Blobs: map[string]string{}},
			merged.Version(),
		},
		{
			"a path that escapes the memory tree",
			core.ProjectMemoryDeliverDelta{
				Manifest: core.ProjectMemoryManifest{"/../escape.md": core.FileContentDigest("alpha elsewhere\n")},
				Blobs:    honest.Blobs,
			},
			merged.Version(),
		},
		{
			"a declared version the tree does not have",
			honest,
			core.TreeVersion(strings.Repeat("0", 64)),
		},
	} {
		manifest := worker.manifest(head)
		if manifest == nil {
			t.Fatalf("%s: the worker is behind head", tc.name)
		}
		if _, err := worker.deliverDelta(manifest.ID, tc.version, tc.delta); err == nil {
			t.Fatalf("%s was accepted", tc.name)
		}
		if !reflect.DeepEqual(worker.replica(), untouchedReplica) || !reflect.DeepEqual(worker.baseline(), untouchedBaseline) {
			t.Fatalf("%s changed the worker", tc.name)
		}
		// The snapshot is spent: a retry starts from a fresh manifest.
		if _, _, err := worker.blobs(manifest.ID, []string{core.FileContentDigest("alpha\n")}); err == nil {
			t.Fatalf("%s: a spent snapshot served blobs", tc.name)
		}
	}

	// A handout from another snapshot is refused before any bytes move.
	worker.manifest(head)
	if _, err := worker.deliverDelta("someone-else", merged.Version(), honest); err == nil {
		t.Fatal("a handout mismatch was accepted")
	}

	// The same delta is accepted once it is the snapshot's own.
	manifest := worker.manifest(head)
	if manifest == nil {
		t.Fatal("the worker is behind head")
	}
	if !deltaDelivered(worker.deliverDelta(manifest.ID, merged.Version(), honest)) {
		t.Fatal("the honest delta was not delivered")
	}
	if !reflect.DeepEqual(worker.replica(), merged) {
		t.Fatalf("replica = %v", worker.replica())
	}
}

func TestADeltaUploadIsRefusedAfterTheReplicaIsSwapped(t *testing.T) {
	temp := t.TempDir()
	base := deltaMemoryTree(map[string]string{"/a.md": "alpha\n"})
	head := deltaMemoryTree(map[string]string{"/a.md": "alpha elsewhere\n"})
	worker := newDeltaConnection(t, temp, base)
	manifest := worker.manifest(head)
	if manifest == nil {
		t.Fatal("the worker is behind head")
	}
	delta := core.ProjectMemoryDeliverDelta{
		Manifest: head.Manifest(),
		Blobs:    map[string]string{core.FileContentDigest("alpha elsewhere\n"): "alpha elsewhere\n"},
	}

	// An in-place reload gives the connection a different replica.
	original := worker.memory
	other := filepath.Join(temp, "other")
	worker.memory.Root = filepath.Join(other, "replica")
	worker.memory.BaselineRoot = filepath.Join(other, "baseline")
	for _, root := range []string{worker.memory.Root, worker.memory.BaselineRoot} {
		if err := core.RenderMemoryTree(root, &base, false); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := worker.deliverDelta(manifest.ID, head.Version(), delta); err == nil {
		t.Fatal("a swapped replica must refuse the delta")
	}
	if !reflect.DeepEqual(worker.replica(), base) {
		t.Fatalf("replica = %v", worker.replica())
	}
	if _, _, err := worker.blobs(manifest.ID, []string{core.FileContentDigest("alpha\n")}); err == nil {
		t.Fatal("a swapped replica drops the frozen snapshot")
	}

	// The original replica was never written.
	worker.memory = original
	if !reflect.DeepEqual(worker.replica(), base) {
		t.Fatalf("replica = %v", worker.replica())
	}
}

// #2223: a newer prompt can finish or be interrupted between the daemon's
// idle observation and the stop reaching the relay writer.
func TestBackgroundStopAdmissionAtRelayWriter(t *testing.T) {
	for _, task := range []string{"air:4:root:srv", "monitor:watcher"} {
		monitorTask := strings.HasPrefix(task, "monitor:")
		for _, row := range []struct {
			name           string
			upgrade, admit bool
		}{
			{"idle", false, true}, {"accepted", false, false}, {"active", false, false}, {"queued", false, false}, {"turn", false, false},
			{"interrupted", false, false}, {"after interruption", false, true}, {"session reopened", false, false},
			// A live monitor can wake the session, so it always blocks an upgrade.
			{"unneeded", true, !monitorTask}, {"unknown", true, false}, {"needed", true, false}, {"terminal", true, false}, {"shell", true, false},
		} {
			t.Run(task+"/"+row.name, func(t *testing.T) {
				r := settledClaudeRelay(t, t.TempDir())
				r.setAcpReady(true)
				verdictAirTaskChanged(t, r, core.AirTaskUpdateSpawned{TaskID: "srv", Description: "cargo test", CanStop: true})
				if monitorTask {
					if ok, err := r.registerMonitor("watcher", "watching"); !ok || err != nil {
						t.Fatalf("monitor %t %v", ok, err)
					}
				}
				settledFinishedTurnWithServer(t, r)
				expected := r.snapshot.TurnCompletion.CompletedOrdinal
				if row.upgrade && row.name != "unknown" {
					verdictPrepare(t, r)
					pending := verdictPending(t, r)
					scores := [3]float64{0, 1, 0}
					if row.name == "needed" {
						scores = [3]float64{1, 0, 0}
					}
					verdictApplyGlide(t, r, pending.Generation, glideAnswer("finished", &scores))
					if needed := r.ActivityFacts().BackgroundNeeded; needed == nil || *needed != (row.name == "needed") {
						t.Fatalf("unexpected judgment %v", needed)
					}
				}
				if !row.admit && !row.upgrade {
					readyCheckpoint(r, "barrier-1")
				}
				newer := expected + 2
				switch row.name {
				case "accepted":
					r.snapshot.LatestPromptAcceptedOrdinal = &expected
				case "active":
					r.snapshot.ActivePrompt = &core.ActiveRelayPrompt{}
				case "queued":
					r.snapshot.QueuedPrompts = []core.QueuedRelayPrompt{{CommandID: "next"}}
				case "turn":
					r.snapshot.LastHarnessTurnStartedOrdinal = &newer
				case "interrupted", "after interruption":
					r.snapshot.LatestPromptAcceptedOrdinal = &newer
					if row.name == "after interruption" {
						expected = newer + 3
					}
				case "session reopened":
					r.snapshot.NativeSessionOpenedOrdinal = &newer
				case "terminal":
					r.sessionTerminals = 1
				case "shell":
					r.snapshot.ActiveUserShells = map[string]core.ActiveUserShell{"shell": {CommandID: "shell", Command: "make"}}
				}
				relay := NewRelayCell(r)
				defer relay.Close()
				commands := newCommandChannel(1)
				request := relayRequest("stop", core.RelayRequestStopBackgroundTask{BackgroundTaskID: task, IfIdle: &core.StopBackgroundTaskIfIdle{ExpectedCompletedOrdinal: expected, RequireUnneeded: row.upgrade}})
				stopped := false
				monitor := func(context.Context, string) error { stopped = true; return nil }
				result := make(chan core.RelayResponseEnvelope, 1)
				go func() { result <- backgroundTaskStopResponse(t.Context(), request, commands, relay, monitor, nil) }()
				var answer core.RelayResponseEnvelope
				sent := false
				select {
				case answer = <-result:
				case <-commands.rx.Ready():
					cmd, _, _ := commands.rx.TryRecv()
					cmd.(CommandRequestStopBackgroundTask).Resolved <- nil
					sent = true
					answer = <-result
				}
				if row.admit {
					if _, ok := answer.Body.(core.RelayResponseBodyOk); !ok || stopped != monitorTask || stopped == sent {
						t.Fatalf("sent=%v monitor=%v response %#v", sent, stopped, answer.Body)
					}
				} else if failure, ok := answer.Body.(core.RelayResponseBodyError); !ok || failure.Error.Code != core.RelayErrorCodeInvalidState || stopped || sent || r.cutSpoiledFor != nil {
					t.Fatalf("sent=%v monitor=%v spoiled=%v response %#v", sent, stopped, r.cutSpoiledFor, answer.Body)
				}
			})
		}
	}
}
