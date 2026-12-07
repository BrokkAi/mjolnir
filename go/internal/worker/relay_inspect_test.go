// Port of the tests in mj-worker/src/relay/inspect.rs.

package worker

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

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

func TestInspectReplaysReceiptFromUnpersistedTailWithoutWriting(t *testing.T) {
	root := t.TempDir()
	rtNoErr(os.WriteFile(filepath.Join(root, "worker.lock"), nil, 0o666))
	relay := rtMust(DurableRelayOpen(root, "inspect-test", "test"))
	path := filepath.Join(root, core.RelayStateFile)
	old := rtMust(os.ReadFile(path))
	submitRelay(relay, "tail-command", prompt("hello"))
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
	relay := rtMust(DurableRelayOpen(root, "inspect-test", "test"))
	submitRelay(relay, "covered-command", prompt("hello"))
	rtNoErr(relay.persistSnapshot())
	latest := relay.LatestOrdinal()
	if latest < 2 {
		t.Fatalf("latest ordinal = %d", latest)
	}
	covered := filepath.Join(root, core.RelayJournalDir, fmt.Sprintf("segment-%020d-%020d.jsonl.gz", 1, latest-1))
	// Invalid gzip payload proves receipt-check never opens covered sealed segments.
	rtNoErr(os.WriteFile(covered, []byte("not-gzip"), 0o666))
	value := inspectTestValue(t, root, "receipt-check", []string{"covered-command"})
	rtEqual(t, value["handled_commands"].(map[string]any)["covered-command"], true)
}
