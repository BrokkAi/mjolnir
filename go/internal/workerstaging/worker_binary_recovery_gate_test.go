package workerstaging

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestWindowsWorkerLinkCollectionIsBestEffort(t *testing.T) {
	source := filepath.Join(t.TempDir(), "worker")
	if err := os.WriteFile(source, []byte("worker"), 0600); err != nil {
		t.Fatal(err)
	}
	ssh := &core.SshTarget{Destination: "collection-test", Os: core.SshHostOsWindows}
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: ssh}
	collected := 0
	executor := &workerTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		switch command.Purpose {
		case "verify shared Mjolnir worker", "link shared Mjolnir worker":
			return core.CommandOutput{}, nil
		case "collect unused worker builds":
			collected++
			return core.CommandOutput{}, errors.New("collection failed")
		default:
			return core.CommandOutput{}, fmt.Errorf("unexpected command %q", command.Purpose)
		}
	}}
	if err := installWindowsWorkerBinary(executor, ssh, locator, "", source, `root\hel.exe`); err != nil || collected != 1 {
		t.Fatalf("err=%v collected=%d", err, collected)
	}
}
