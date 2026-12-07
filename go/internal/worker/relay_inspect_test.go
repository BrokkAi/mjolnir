// Port of the tests in mj-worker/src/relay/inspect.rs.

package worker

import (
	"encoding/json"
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
