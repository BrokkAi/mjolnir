// Port of the tests of mj-worker-staging/src/worker_binary/process.rs
// (`mod probe_tests`).

package workerstaging

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestWorkerBinaryProbeFindsEachDurableRelayArtifact(t *testing.T) {
	root := t.TempDir()
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
	for _, name := range core.RelayRootDurableArtifacts {
		path := filepath.Join(root, name)
		if err := os.WriteFile(path, []byte("state"), 0o666); err != nil {
			t.Fatal(err)
		}
		command := WorkerRecoveryCommand(locator, root)
		output, err := exec.Command(command.Program, command.Args...).Output()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := strings.TrimSpace(string(output)); got != "recoverable" {
			t.Fatalf("%s: probe printed %q, want recoverable", name, got)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
}

// R8-2 (cli/048): a resume whose worker exited stored the whole probe as the
// session's error, 96 lines long. The error keeps one line: the reason the
// worker recorded, then the rest of the chain.
// Hard-won: 2fd45e3c62e5: a failed resume stored the 96-line worker probe instead of a one-line cause.
func TestAFailureCarryingAWorkerExitIsOneLineNamingTheWorkersReason(t *testing.T) {
	probe := WorkerProbe{
		Startup: &WorkerStartupRecord{Step: "acp-initialized", Steps: []WorkerStartupStep{}},
		Exit: &WorkerExitRecord{
			Reason: "select required ACP execution mode auto: Cannot set permission mode " +
				"to auto: auto mode unavailable for this model\n" +
				"ACP bridge stderr:\n[session/create] phase=register durationMs=1",
		},
		Pids: []uint32{},
	}
	// Rust: io::Error::from(ErrorKind::BrokenPipe), which displays as
	// "broken pipe".
	err := fmt.Errorf("%s: %w", probe.String(),
		fmt.Errorf("write relay history_requests request: %w", syscall.EPIPE))

	want := "the worker exited: select required ACP execution mode auto: Cannot set " +
		"permission mode to auto: auto mode unavailable for this model: write relay " +
		"history_requests request: broken pipe"
	if got := FailureLine(err); got != want {
		t.Fatalf("FailureLine = %q, want %q", got, want)
	}
}
