//go:build windows

package worker

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/workerstore"
)

// prepareRuntimeStoreFixture gives the fixture a local store beside its worker
// roots, as staging does, and a root executable that serves store operations.
func prepareRuntimeStoreFixture(t *testing.T, root string, config *core.WorkerLaunchConfig) {
	t.Helper()
	t.Setenv("MJ_TEST_GIT_PIN_HELPER", "1")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// Copy rather than link: GOTMPDIR can put the test executable on another
	// volume, and a Windows hard link needs both paths on the same one.
	image, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	worker := filepath.Join(root, "hel.exe")
	if err := os.WriteFile(worker, image, 0o700); err != nil {
		t.Fatal(err)
	}
	digest, err := workerstore.WindowsFileDigest(worker)
	if err != nil {
		t.Fatal(err)
	}
	config.WindowsWorkerStore = filepath.Join(filepath.Dir(root), "worker-binaries")
	entry := filepath.Join(config.WindowsWorkerStore, digest, "hel.exe")
	if err := os.MkdirAll(filepath.Dir(entry), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(worker, entry); err != nil {
		t.Fatal(err)
	}
}
