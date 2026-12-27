// Port of mj-daemon/src/daemon/tests.rs, lines 17940 to 18235 and 18913 to
// 19053 (dmn-t): the terminal session import over the HTTP API, the mbx
// preparation that handoff and disconnect cancel, and the stored transcript
// reads that cross the daemon client boundary.

package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/buildcache"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/harnessinstall"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// awaitCondition is Rust's `timeout(d, async { while !condition() { yield_now / sleep } })`:
// it polls condition until it holds, and fails the test after a bound that
// only keeps a regression from hanging the run.
func awaitCondition(t *testing.T, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// directoryEntryCount is `fs::read_dir(path).map(|files| files.count()).unwrap_or(0)`,
// as the test's `upload_count` reads it: 0 for a missing directory.
func directoryEntryCount(path string) int {
	entries, err := os.ReadDir(path)
	if err != nil {
		return 0
	}
	return len(entries)
}

// existingDirectoryEntryCount is `fs::read_dir(path).unwrap().count()`: the
// directory must exist.
func existingDirectoryEntryCount(t *testing.T, path string) int {
	t.Helper()
	entries, err := os.ReadDir(path)
	if err != nil {
		t.Fatal(err)
	}
	return len(entries)
}

func TestTerminalImportStreamsCleansUpAndRefusesRegistrationDuringDrain(t *testing.T) {
	const child = "MJ_TEST_UPLOAD_CHILD"
	if _, isChild := os.LookupEnv(child); !isChild {
		root := t.TempDir()
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
			Env(child, "1").
			Env("MJ_INSTANCE", "upload-exchange").
			IsolatedStore(root))
		return
	}
	installIsolatedWriter(t)
	config := core.DefaultConfig()
	config.ReplaceBundle("project", store.LocalBundle(t.TempDir()))
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	api := startTestDashboardHTTPAPIOn(t, state, listener)
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
	defer cancel()
	staging := t.TempDir()
	archivePath := filepath.Join(staging, "import.zip")
	session := runtimeTestSession("import-session", "default", core.SessionStateStopped)
	history := make([]byte, 0, 4096*sha256.Size)
	for index := range uint32(4096) {
		digest := sha256.Sum256(binary.BigEndian.AppendUint32(nil, index))
		history = append(history, digest[:]...)
	}
	verified, err := checkpoint.WriteArchiveAtomic(archivePath, &checkpoint.ArchiveInput{
		Session: core.SessionManifest{
			ID:              session.ID,
			Title:           session.Title,
			HarnessKind:     session.HarnessKind,
			ProfileID:       session.LastProfile,
			NativeSessionID: "native-import",
			CreatedAt:       session.CreatedAt,
			CheckpointedAt:  session.CreatedAt,
			HelVersion:      "test",
			RelayVersion:    "test",
			AdapterVersion:  "test",
		},
		Target: core.TargetManifest{
			TemplateID: "local",
			TargetKind: "import",
			Details:    map[string]string{},
		},
		Bundle: core.BundleManifest{
			ID:                session.BundleID,
			PrimaryRepository: "repo",
		},
		CanonicalSession: emptyArchiveSnapshot(),
		NativeArtifacts: []core.NativeArtifact{{
			RelativePath: "history.jsonl",
			Data:         core.NativeArtifactDataBytes(history),
			Mode:         0o600,
		}},
		Repositories: []checkpoint.RepositorySnapshotOf[[]byte]{},
	})
	if err != nil {
		t.Fatal(err)
	}
	session.Checkpoint = &core.CheckpointMetadata{
		ArchivePath:   archivePath,
		Sha256:        verified.ArchiveSha256,
		CreatedAt:     session.CreatedAt,
		EventFrontier: 0,
	}
	archiveInfo, err := os.Stat(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	if archiveInfo.Size() <= 64*1024 {
		t.Fatalf("the archive is %d bytes, which does not exceed the pipe buffer", archiveInfo.Size())
	}
	file, err := os.Open(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	metadata := client.ImportSessionMetadata{Session: session, Bundle: nil}
	// A disconnect mid-upload must remove the partial file and leave the gate idle.
	partial, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	defer partial.Close()
	header, err := core.SerdeJSON(metadata)
	if err != nil {
		t.Fatal(err)
	}
	archive, err := os.ReadFile(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	request := fmt.Sprintf("POST /api/v1/sessions/import HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer direct-test-token\r\nContent-Length: %d\r\n\r\n",
		address, 4+len(header)+len(archive))
	if _, err := partial.Write([]byte(request)); err != nil {
		t.Fatal(err)
	}
	if _, err := partial.Write(binary.BigEndian.AppendUint32(nil, uint32(len(header)))); err != nil {
		t.Fatal(err)
	}
	if _, err := partial.Write(header); err != nil {
		t.Fatal(err)
	}
	if _, err := partial.Write(archive[:80*1024]); err != nil {
		t.Fatal(err)
	}
	uploads := filepath.Join(core.CurrentDataLayout().Root(), "uploads")
	awaitCondition(t, "the partial upload to reach the daemon's staging directory", func() bool {
		return directoryEntryCount(uploads) != 0
	})
	if labels := core.UpgradeActiveLabels(); len(labels) != 0 {
		t.Fatalf("a streaming upload holds daemon admission: %v", labels)
	}
	if err := partial.Close(); err != nil {
		t.Fatal(err)
	}
	awaitCondition(t, "the abandoned upload to be removed", func() bool {
		return directoryEntryCount(uploads) == 0
	})
	core.UpgradeGate().BeginDraining()
	err = api.HTTP.ImportSessionObserved(ctx, metadata, file,
		func(context.Context, bool) error { return nil }, nil)
	var refusal *client.HttpApiError
	if !errors.As(err, &refusal) || !refusal.IsHandoff() {
		t.Fatalf("an import during the drain ended with %v, want a handoff refusal", err)
	}
	if labels := core.UpgradeActiveLabels(); len(labels) != 0 {
		t.Fatalf("a refused import holds daemon admission: %v", labels)
	}
	if count := existingDirectoryEntryCount(t, core.CurrentDataLayout().SessionsDir()); count != 0 {
		t.Fatalf("a refused import left %d entries in the sessions directory", count)
	}
	// Without a profile the local speech engine transcribes, where it has a
	// build. "Available" and the refusal come from one decision, and audio
	// the engine cannot read is refused before anything is downloaded for it.
	_, noLocalEngine := harnessinstall.SpeechRuntimeDownloadBytes()
	refused := "16-bit mono PCM WAV"
	if noLocalEngine != nil {
		refused = "nothing to transcribe with"
	}
	available, err := api.HTTP.TranscriptionAvailable(ctx, "missing")
	if err != nil {
		t.Fatal(err)
	}
	if available != (noLocalEngine == nil) {
		t.Fatalf("transcription available = %v without a profile; the local engine: %v", available, noLocalEngine)
	}
	_, err = api.HTTP.TranscribeAudio(ctx, "missing", make([]byte, 196608))
	if err == nil || !strings.Contains(err.Error(), refused) {
		t.Fatalf("transcription without a profile ended with %v", err)
	}
	if labels := core.UpgradeActiveLabels(); len(labels) != 0 {
		t.Fatalf("a refused transcription holds daemon admission: %v", labels)
	}
	core.UpgradeGate().ExpireDrainForTest()
	var phasesMutex sync.Mutex
	var phases []bool
	if err := api.HTTP.ImportSessionObserved(ctx, metadata, file,
		func(_ context.Context, uploading bool) error {
			phasesMutex.Lock()
			defer phasesMutex.Unlock()
			phases = append(phases, uploading)
			return nil
		}, nil); err != nil {
		t.Fatal(err)
	}
	phasesMutex.Lock()
	if !slices.Equal(phases, []bool{true, false}) {
		t.Fatalf("upload phases = %v, want [true false]", phases)
	}
	phasesMutex.Unlock()
	imported, err := api.HTTP.SessionRecord(ctx, "import-session")
	if err != nil {
		t.Fatal(err)
	}
	if imported == nil {
		t.Fatal("the imported session has no record")
	}
	if info, err := os.Stat(filepath.Join(core.CurrentDataLayout().SessionsDir(), "import-session.hel.zip")); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("the imported archive is not a file in the sessions directory: %v", err)
	}
	if count := existingDirectoryEntryCount(t, uploads); count != 0 {
		t.Fatalf("the import left %d entries in the uploads directory", count)
	}
	api.Stop(t)
}

// Hard-won: #1514: admitted mbx downloads kept daemon handoff waiting for minutes.
// The pinned mbx executable installs only on Linux container hosts.
func TestMbxPreparationCancelsOnHandoffAndDisconnectBeforeRemovingStaging(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the Rust test is linux only")
	}
	const child = "MJ_MBX_CANCELLATION_ROOT"
	if _, isChild := os.LookupEnv(child); !isChild {
		root := t.TempDir()
		home := filepath.Join(root, "home")
		bin := filepath.Join(root, "bin")
		for _, directory := range []string{home, bin} {
			if err := os.MkdirAll(directory, 0o777); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Symlink("/bin/sh", filepath.Join(bin, "sh")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("/usr/bin/uname", filepath.Join(bin, "uname")); err != nil {
			t.Fatal(err)
		}
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
			Env(child, root).
			Env("MJ_INSTANCE", "mbx-cancellation").
			Env("HOME", home).
			Env("PATH", bin).
			IsolatedStore(root))
		return
	}
	root := os.Getenv(child)
	downloadServer, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer downloadServer.Close()
	if !buildcache.SetMbxTestReleaseURL("http://" + downloadServer.Addr().String() + "/archive") {
		t.Fatal("the mbx test release URL was already set")
	}
	for _, handoff := range []bool{false, true} {
		api := startTestDashboardHTTPAPI(t, testRuntimeState(t))
		installCtx, abort := context.WithCancel(t.Context())
		installed := make(chan error, 1)
		go func() {
			_, err := api.HTTP.InstallMbx(installCtx, core.MachineLocal{})
			installed <- err
		}()
		accepted := make(chan net.Conn, 1)
		go func() {
			connection, err := downloadServer.Accept()
			if err != nil {
				accepted <- nil
				return
			}
			accepted <- connection
		}()
		var download net.Conn
		select {
		case download = <-accepted:
		case <-time.After(30 * time.Second):
			api.Stop(t)
			t.Fatal("mbx download never reached HTTP fixture")
		}
		if download == nil {
			t.Fatal("the HTTP fixture stopped accepting")
		}
		request := make([]byte, 0, 512)
		for !strings.HasSuffix(string(request), "\r\n\r\n") {
			next := make([]byte, 1)
			if _, err := download.Read(next); err != nil {
				t.Fatalf("read the download request: %v", err)
			}
			request = append(request, next...)
		}
		// The body remains incomplete. The real HTTP request must be dropped on cancellation.
		if _, err := download.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 1048576\r\n\r\n")); err != nil {
			t.Fatal(err)
		}
		if _, err := download.Write([]byte(strings.Repeat("x", 131072))); err != nil {
			t.Fatal(err)
		}
		for _, label := range core.UpgradeActiveLabels() {
			if strings.Contains(label, "mbx installation") {
				t.Fatalf("a download holds daemon admission: %q", label)
			}
		}
		if handoff {
			if !core.UpgradeGate().TryClose() {
				t.Fatal("the upgrade gate would not close")
			}
			api.Shutdown()
			select {
			case err := <-installed:
				var refusal *client.HttpApiError
				if !errors.As(err, &refusal) || !refusal.IsHandoff() {
					t.Fatalf("an install during handoff ended with %v, want a handoff refusal", err)
				}
			case <-time.After(60 * time.Second):
				t.Fatal("the install did not end at handoff")
			}
		} else {
			abort()
			select {
			case err := <-installed:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("an aborted install ended with %v, want a cancellation", err)
				}
			case <-time.After(60 * time.Second):
				t.Fatal("the aborted install did not end")
			}
		}
		abort()
		// The client response and shutdown need not wait for the disposable
		// blocking probe. Wait for it to close the download and clean staging.
		staging := filepath.Join(core.CurrentDataLayout().Root(), "mbx-download")
		// The read ends when the daemon closes its end of the download. Linux
		// answers a close with a reset instead of an end of stream when the
		// closing socket has received data it never read, which is likely
		// when the daemon cancels while bytes are still in flight (#2668).
		readDone := make(chan error, 1)
		go func() {
			_, err := io.Copy(io.Discard, download)
			readDone <- err
		}()
		select {
		case err := <-readDone:
			if err != nil && !errors.Is(err, syscall.ECONNRESET) {
				t.Fatalf("read the rest of the download: %v", err)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("the daemon kept the download open")
		}
		awaitCondition(t, "the mbx staging directory to empty", func() bool {
			entries, err := os.ReadDir(staging)
			if err != nil {
				t.Fatalf("read the mbx staging directory: %v", err)
			}
			return len(entries) == 0
		})
		api.Stop(t)
		download.Close()
		if _, err := os.Stat(filepath.Join(root, "home/.local/bin/mbx")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("mbx was installed: %v", err)
		}
	}
}

func TestNotificationItemReadCrossesTheDaemonClientBoundary(t *testing.T) {
	const child = "MJ_TEST_NOTIFICATION_ITEM_READ"
	if _, isChild := os.LookupEnv(child); !isChild {
		directory := t.TempDir()
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
			Env(child, "1").
			IsolatedStore(directory))
		return
	}
	installIsolatedWriter(t)
	record := runtimeTestSession("notification-history", core.DefaultWorkspaceID, core.SessionStateRunning)
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	history := core.MaterializedSessionEmpty("notification-history")
	history.AppliedEventOrdinal = 600
	history.AppliedEventDigest = fmt.Sprintf("%064x", 600)
	agentItem := func(position uint64, text string) *core.TranscriptItem {
		ordinal := position
		return &core.TranscriptItem{
			StableID:                  fmt.Sprintf("reply-%d", position),
			Position:                  position,
			LatestContentEventOrdinal: &ordinal,
			CreatedAtMs:               int64(position),
			LastChangedAtMs:           int64(position),
			Body: core.TranscriptBodyAgent{
				Chunks:    []json.RawMessage{json.RawMessage(fmt.Sprintf(`{"content":{"type":"text","text":%q}}`, text))},
				Streaming: false,
			},
		}
	}
	for position := uint64(1); position <= 600; position++ {
		history.Transcript = append(history.Transcript, agentItem(position, fmt.Sprintf("Question %d", position)))
	}
	zero := uint64(0)
	history.LastTurnOutcome = &core.MaterializedTurnOutcome{
		CommandID:         "first-reply",
		AcceptedOrdinal:   nil,
		TurnStartPosition: &zero,
		CompletedOrdinal:  1,
		CompletedAtMs:     1,
		Outcome:           core.TurnOutcomeKindCompleted{StopReason: "EndTurn"},
		AnsweredThrough:   nil,
		Diagnostic:        nil,
		Usage:             nil,
		WorkFacts:         nil,
	}
	if err := store.SaveMaterializedSession(&history); err != nil {
		t.Fatal(err)
	}
	tail, _, err := store.LoadMaterializedProjectionTail("notification-history", 512)
	if err != nil {
		t.Fatal(err)
	}
	if tail == nil {
		t.Fatal("the stored session has no projection tail")
	}
	for _, item := range tail.Transcript {
		if item.StableID == "reply-1" {
			t.Fatal("the original reply is inside the stored tail")
		}
	}
	state := testRuntimeStateLoadingTheStore(t)
	api := startTestDashboardHTTPAPI(t, state)
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
	defer cancel()
	stored, err := api.HTTP.StoredTranscriptItem(ctx, "notification-history", "reply-1")
	if err != nil {
		t.Fatal(err)
	}
	found, ok := stored.(client.StoredTranscriptItemFound)
	if !ok {
		t.Fatalf("old question must be found outside the tail, got %#v", stored)
	}
	item := found.Item
	if !reflect.DeepEqual(item, history.Transcript[0]) {
		t.Fatalf("the stored item = %+v, want %+v", item, history.Transcript[0])
	}
	through, err := api.HTTP.StoredAgentMessageThrough(ctx, "notification-history", 1)
	if err != nil {
		t.Fatal(err)
	}
	bounded, ok := through.(client.StoredTranscriptItemFound)
	if !ok {
		t.Fatalf("completion-bound read must find the original reply outside the tail, got %#v", through)
	}
	if !reflect.DeepEqual(bounded, found) {
		t.Fatalf("the completion-bound item = %+v, want %+v", bounded, found)
	}

	missing, err := api.HTTP.StoredTranscriptItem(ctx, "notification-history", "missing")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := missing.(client.StoredTranscriptItemMissing); !ok {
		t.Fatalf("a missing item reads as %#v", missing)
	}
	countTail, err := api.HTTP.StoredProjectionTail(ctx, "notification-history", 512)
	if err != nil {
		t.Fatal(err)
	}
	if countTail == nil {
		t.Fatal("the daemon returned no projection tail")
	}
	if countTail.Transcript[0].Position != 89 {
		t.Fatalf("first tail position = %d, want 89", countTail.Transcript[0].Position)
	}
	if last := countTail.Transcript[len(countTail.Transcript)-1].Position; last != 600 {
		t.Fatalf("last tail position = %d, want 600", last)
	}
	// A single stored item can exceed the transport frame boundary.
	largeText := strings.Repeat("x", client.MaxFrameBytes+128*1024)
	for position := uint64(601); position <= 610; position++ {
		text := fmt.Sprintf("Question %d", position)
		if position == 610 {
			text = largeText
		}
		history.Transcript = append(history.Transcript, agentItem(position, text))
	}
	history.AppliedEventOrdinal = 610
	history.AppliedEventDigest = fmt.Sprintf("%064x", 610)
	if err := store.SaveMaterializedSession(&history); err != nil {
		t.Fatal(err)
	}
	encoded, err := core.SerdeJSON(history.Transcript[len(history.Transcript)-1])
	if err != nil {
		t.Fatal(err)
	}
	if len(encoded) <= client.MaxFrameBytes {
		t.Fatalf("the large item encodes to %d bytes, which fits a frame", len(encoded))
	}
	largeStored, err := api.HTTP.StoredTranscriptItem(ctx, "notification-history", "reply-610")
	if err != nil {
		t.Fatal(err)
	}
	large, ok := largeStored.(client.StoredTranscriptItemFound)
	if !ok {
		t.Fatalf("large item must be returned, got %#v", largeStored)
	}
	if !reflect.DeepEqual(large.Item.Body, history.Transcript[len(history.Transcript)-1].Body) {
		t.Fatal("the large item came back with a different body")
	}
	unknown, err := api.HTTP.StoredAgentMessageThrough(ctx, "missing", 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := unknown.(client.StoredTranscriptItemMissing); !ok {
		t.Fatalf("an item of a missing session reads as %#v", unknown)
	}
	absent, err := api.HTTP.SessionRecord(ctx, "missing")
	if err != nil {
		t.Fatal(err)
	}
	if absent != nil {
		t.Fatalf("a missing session has a record: %+v", absent)
	}
	present, err := api.HTTP.SessionRecord(ctx, "notification-history")
	if err != nil {
		t.Fatal(err)
	}
	if present == nil || present.ID != "notification-history" {
		t.Fatalf("the stored session's record = %+v", present)
	}
	api.Stop(t)
}
