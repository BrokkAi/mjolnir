package launchfence

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestReadWorkerRootUsesRecordWithoutInstalledWorker(t *testing.T) {
	for _, state := range []string{"pending", "cutover"} {
		t.Run(state, func(t *testing.T) {
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, core.WorkerLaunchStateFile), []byte(`{"revision":1,"state":"`+state+`"}`), 0600); err != nil {
				t.Fatal(err)
			}
			// A present pre-fence executable cannot determine the layout either.
			if state == "pending" {
				if err := os.WriteFile(filepath.Join(root, "hel"), []byte("old"), 0700); err != nil {
					t.Fatal(err)
				}
			}
			locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare}
			record, fenced, err := ReadWorkerRoot(core.ProcessExecutor{}, &locator, root)
			if err != nil || !fenced || string(record.State) != state {
				t.Fatalf("record=%+v fenced=%v err=%v", record, fenced, err)
			}
		})
	}
}
