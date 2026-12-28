// Port of the tests in mj-worker/src/relay/inspect.rs.

package worker

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// inspectTestValue decodes what InspectRoot answered.
func inspectTestValue(t *testing.T, root, mode string, ids []string) map[string]any {
	t.Helper()
	encoded, err := InspectRoot(root, mode, ids)
	if err != nil {
		t.Fatal(err)
	}
	var value map[string]any
	rtNoErr(json.Unmarshal(encoded, &value))
	return value
}

// inspectFileMetadata is each file's length and modification time.
func inspectFileMetadata(root string) map[string]string {
	entries := rtMust(os.ReadDir(root))
	metadata := map[string]string{}
	for _, entry := range entries {
		info := rtMust(entry.Info())
		metadata[entry.Name()] = fmt.Sprintf("%d %s", info.Size(), info.ModTime().Format(time.RFC3339Nano))
	}
	return metadata
}

func TestInspectClosedDatabaseDoesNotChangeFiles(t *testing.T) {
	root := t.TempDir()
	rtNoErr(os.WriteFile(filepath.Join(root, "worker.lock"), nil, 0o666))
	db, _, err := relayDBOpenOrMigrate(root, "inspect-test")
	rtNoErr(err)
	db.close()
	before := inspectFileMetadata(root)
	if runtime.GOOS != "windows" {
		rtNoErr(os.Chmod(root, 0o500))
	}
	encoded, err := InspectRoot(root, "summary", nil)
	if runtime.GOOS != "windows" {
		rtNoErr(os.Chmod(root, 0o700))
	}
	rtNoErr(err)
	var value map[string]any
	rtNoErr(json.Unmarshal(encoded, &value))
	rtEqual(t, value["present"], true)
	if after := inspectFileMetadata(root); !reflect.DeepEqual(after, before) {
		t.Fatalf("files changed: %v became %v", before, after)
	}
}

func TestInspectRecoversWalTailWithoutChangingRoot(t *testing.T) {
	source := t.TempDir()
	db, state, err := relayDBOpenOrMigrate(source, "inspect-test")
	rtNoErr(err)
	nativeSessionID := "from-wal"
	state.NativeSessionID = &nativeSessionID
	if _, err := db.commitBatch(&state, nil, nil); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	rtNoErr(os.WriteFile(filepath.Join(root, "worker.lock"), nil, 0o666))
	for _, name := range []string{"relay.db", "relay.db-wal", "relay-state.json"} {
		rtNoErr(os.WriteFile(filepath.Join(root, name), rtMust(os.ReadFile(filepath.Join(source, name))), 0o600))
	}
	if info := rtMust(os.Stat(filepath.Join(root, "relay.db-wal"))); info.Size() == 0 {
		t.Fatal("the copied WAL is empty")
	}
	before := inspectFileMetadata(root)
	value := inspectTestValue(t, root, "summary", nil)
	rtEqual(t, value["native_session_id"], "from-wal")
	rtEqual(t, value["operational"].(map[string]any)["native_session_id"], "from-wal")
	if after := inspectFileMetadata(root); !reflect.DeepEqual(after, before) {
		t.Fatalf("files changed: %v became %v", before, after)
	}
	db.close()
}

func TestInspectRejectsNewerSqliteSchema(t *testing.T) {
	root := t.TempDir()
	rtNoErr(os.WriteFile(filepath.Join(root, "worker.lock"), nil, 0o666))
	db, _, err := relayDBOpenOrMigrate(root, "inspect-test")
	rtNoErr(err)
	db.close()
	conn := rtMust(sql.Open("sqlite", core.SQLiteFileURI(filepath.Join(root, "relay.db"), "mode=rw")))
	_, err = conn.Exec("PRAGMA user_version = 2;")
	rtNoErr(err)
	rtNoErr(conn.Close())
	_, err = InspectRoot(root, "summary", nil)
	var unsupported InspectUnsupportedError
	if !errors.As(err, &unsupported) || unsupported.Version != 2 {
		t.Fatalf("inspect = %v, want unsupported 2", err)
	}
}

func TestInspectFallsBackToNewerLegacyState(t *testing.T) {
	root := t.TempDir()
	rtNoErr(os.WriteFile(filepath.Join(root, "worker.lock"), nil, 0o666))
	relay := rtMust(openRelay(t, root, "inspect-test", "test"))
	legacy := rtMust(core.SerdeJSON(&relay.snapshot))
	exportLegacyRoot(relay)
	db, _, err := relayDBOpenOrMigrate(root, "inspect-test")
	rtNoErr(err)
	db.close()
	var value map[string]any
	decoder := json.NewDecoder(bytes.NewReader(legacy))
	decoder.UseNumber()
	rtNoErr(decoder.Decode(&value))
	value["native_session_id"] = "legacy-newer"
	rtNoErr(os.WriteFile(filepath.Join(root, core.RelayStateFile), rtMust(json.Marshal(value)), 0o666))
	result := inspectTestValue(t, root, "summary", nil)
	rtEqual(t, result["native_session_id"], "legacy-newer")
}

func TestInspectReplaysReceiptFromUnpersistedTailWithoutWriting(t *testing.T) {
	root := t.TempDir()
	rtNoErr(os.WriteFile(filepath.Join(root, "worker.lock"), nil, 0o666))
	relay := rtMust(openRelay(t, root, "inspect-test", "test"))
	path := filepath.Join(root, core.RelayStateFile)
	old := rtMust(core.SerdeJSON(&relay.snapshot))
	submitRelay(relay, "tail-command", prompt("hello"))
	exportLegacyRoot(relay)
	rtNoErr(os.WriteFile(path, old, 0o666))
	value := inspectTestValue(t, root, "receipt-check", []string{"tail-command"})
	rtEqual(t, value["handled_commands"].(map[string]any)["tail-command"], true)
	rtEqual(t, string(rtMust(os.ReadFile(path))), string(old))
}

func TestInspectTreatsSeedOnlyRootAsUninitialized(t *testing.T) {
	root := t.TempDir()
	rtNoErr(os.WriteFile(filepath.Join(root, core.RestoredRelaySeedFile), []byte("{}"), 0o666))
	value := inspectTestValue(t, root, "receipt-check", []string{"parked-move:op"})
	rtEqual(t, value["present"], false)
	rtEqual(t, value["handled_commands"].(map[string]any)["parked-move:op"], false)
}

func TestReceiptCheckSkipsSealedSegmentsAlreadyCoveredBySnapshot(t *testing.T) {
	root := t.TempDir()
	rtNoErr(os.WriteFile(filepath.Join(root, "worker.lock"), nil, 0o666))
	relay := rtMust(openRelay(t, root, "inspect-test", "test"))
	submitRelay(relay, "covered-command", prompt("hello"))
	rtNoErr(relay.persistSnapshot())
	latest := relay.LatestOrdinal()
	if latest < 2 {
		t.Fatalf("latest ordinal = %d", latest)
	}
	exportLegacyRoot(relay)
	covered := filepath.Join(root, core.RelayJournalDir, fmt.Sprintf("segment-%020d-%020d.jsonl.gz", 1, latest-1))
	// Invalid gzip payload proves receipt-check never opens covered sealed segments.
	rtNoErr(os.WriteFile(covered, []byte("not-gzip"), 0o666))
	value := inspectTestValue(t, root, "receipt-check", []string{"covered-command"})
	rtEqual(t, value["handled_commands"].(map[string]any)["covered-command"], true)
}

func TestInspectExportEventsRejectsTamperedSqlitePayload(t *testing.T) {
	root := t.TempDir()
	rtNoErr(os.WriteFile(filepath.Join(root, "worker.lock"), nil, 0o666))
	relay := rtMust(openRelay(t, root, "inspect-test", "test"))
	ordinal := rtMust(relay.RecordObservation(core.RelayObservationWarning{Message: "original"}))
	relay.Shutdown()

	conn := rtMust(sql.Open("sqlite", core.SQLiteFileURI(filepath.Join(root, "relay.db"), "mode=rw")))
	var payload []byte
	rtNoErr(conn.QueryRow("SELECT payload FROM outbox_events WHERE ordinal = ?1", ordinal).Scan(&payload))
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.UseNumber()
	var event map[string]any
	rtNoErr(decoder.Decode(&event))
	data := event["observation"].(map[string]any)["data"].(map[string]any)
	rtEqual(t, data["message"], "original")
	data["message"] = "tampered"
	_, err := conn.Exec("UPDATE outbox_events SET payload = ?1 WHERE ordinal = ?2", rtMust(json.Marshal(event)), ordinal)
	rtNoErr(err)
	rtNoErr(conn.Close())

	_, err = InspectRoot(root, "export-events", nil)
	if err == nil || !strings.Contains(err.Error(), "digest is invalid") {
		t.Fatalf("expected digest validation error, got %v", err)
	}
}

func TestInspectNativeUseAtSameFrontier(t *testing.T) {
	root := t.TempDir()
	rtNoErr(os.WriteFile(filepath.Join(root, "worker.lock"), nil, 0o600))
	relay := rtMust(openRelay(t, root, session, "test"))
	journalTestRecord(t, relay, core.RelayObservationSessionOpened{NativeSessionID: "native"})
	frontier := relay.snapshot.LatestOrdinal
	rtEqual(t, relay.snapshot.NativeUseEvidence.Usage, core.NativeSessionUseUnused)
	rtNoErr(relay.MarkNativeSessionUsed())
	relay.Shutdown()

	var summary inspectSummary
	rtNoErr(json.Unmarshal(rtMust(InspectRoot(root, "summary", nil)), &summary))
	rtEqual(t, summary.LatestOrdinal, frontier)
	if evidence := summary.NativeUseEvidence; evidence == nil || evidence.NativeSessionID != "native" || evidence.Usage != core.NativeSessionUseUsed {
		t.Fatalf("reopened native use evidence = %+v", evidence)
	}
}

func TestInspectDispatchedPromptContradictsUnusedEvidence(t *testing.T) {
	root := t.TempDir()
	rtNoErr(os.WriteFile(filepath.Join(root, "worker.lock"), nil, 0o600))
	relay := rtMust(openRelay(t, root, session, "test"))
	journalTestRecord(t, relay, core.RelayObservationSessionOpened{NativeSessionID: "native"})
	submitRelay(relay, "covered-command", prompt("hello"))
	rtEqual(t, len(journalTestClaim(t, relay)), 1)
	// Model an older snapshot that recorded the dispatch alone.
	next := relay.snapshot.Clone()
	next.NativeUseEvidence.Usage = core.NativeSessionUseUnused
	rtNoErr(relay.commitSnapshot(next))
	relay.Shutdown()

	var summary inspectSummary
	rtNoErr(json.Unmarshal(rtMust(InspectRoot(root, "summary", nil)), &summary))
	if evidence := summary.NativeUseEvidence; evidence == nil || evidence.Usage != core.NativeSessionUseUnknown {
		t.Fatalf("dispatched prompt evidence = %+v", evidence)
	}
}
