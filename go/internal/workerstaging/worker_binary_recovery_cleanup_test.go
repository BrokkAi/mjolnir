package workerstaging

import (
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestRecoveryPinCleanupHelper(t *testing.T) {
	path := os.Getenv("MJ_TEST_RECOVERY_CLEANUP_PIN")
	if path == "" {
		return
	}
	if err := os.Remove(path); err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

func TestRecoveryPinCleanupIgnoresPreparationCancellation(t *testing.T) {
	dir := t.TempDir()
	image := filepath.Join(dir, "image")
	pin := filepath.Join(dir, "prepared")
	if err := os.WriteFile(image, []byte("worker"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(image, pin); err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cleanup := core.NewCommandSpec(executable, []string{"-test.run=^TestRecoveryPinCleanupHelper$"})
	cleanup.Env = map[string]string{"MJ_TEST_RECOVERY_CLEANUP_PIN": pin}
	cancelled := new(atomic.Bool)
	live, _ := liveStagingRegister("cleanup-cancellation-test", "prepared")
	prepared := &PreparedWorkerBinary{cleanup: cleanup, cleanupNeeded: true, executor: core.NewCancellableProcessExecutor(cancelled), live: live}
	cancelled.Store(true)
	prepared.Close()
	if _, err := os.Stat(pin); !os.IsNotExist(err) {
		t.Fatalf("cancelled preparation left pin: %v", err)
	}
	if names := liveStagingNames("cleanup-cancellation-test"); len(names) != 0 {
		t.Fatalf("live registrations: %v", names)
	}
}
