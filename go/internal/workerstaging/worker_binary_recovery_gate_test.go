package workerstaging

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestWindowsWorkerLinkDoesNotRunSeparateCollection(t *testing.T) {
	source := filepath.Join(t.TempDir(), "worker")
	if err := os.WriteFile(source, []byte("worker"), 0600); err != nil {
		t.Fatal(err)
	}
	ssh := &core.SshTarget{Destination: "collection-test", Os: core.SshHostOsWindows}
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: ssh}
	executor := &workerTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		switch command.Purpose {
		case "verify shared Mjolnir worker":
			return core.CommandOutput{Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}, nil
		case "link shared Mjolnir worker":
			return core.CommandOutput{}, nil
		default:
			return core.CommandOutput{}, fmt.Errorf("unexpected command %q", command.Purpose)
		}
	}}
	if err := installWindowsWorkerBinary(executor, ssh, locator, "", source, `root\hel.exe`); err != nil {
		t.Fatal(err)
	}
}
