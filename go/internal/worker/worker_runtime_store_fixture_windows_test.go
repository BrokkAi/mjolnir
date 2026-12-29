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

// Reload prepares a real supervisor spec but stops before running the bridge.
// Windows probes a published managed Node even for a custom bridge.
func prepareReloadLaunch(t *testing.T, root string, launch *core.WorkerLaunchConfig) {
	t.Helper()
	prepareRuntimeStoreFixture(t, root, launch)
	launch.BridgeCommand = expectedTestWorker(root)
	env := launch.TargetEnvironment
	env["LocalAppData"] = t.TempDir()
	env["SystemRoot"] = os.Getenv("SystemRoot")
	env["MJ_TEST_FAKE_NODE"] = "1"
	cache, err := core.ManagedNodeCacheRoot(env)
	if err != nil {
		t.Fatal(err)
	}
	// harnessinstall/assets/node/runtime.json has one Windows target.
	node := filepath.Join(cache, "node-v"+core.NodeVersion+"-win-x64")
	npm := filepath.Join(node, "node_modules", "npm", "bin")
	if err := os.MkdirAll(npm, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(launch.BridgeCommand, filepath.Join(node, "node.exe")); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(cache, ".install.lock"), filepath.Join(node, core.LeaseFile), filepath.Join(npm, "npm-cli.js"), filepath.Join(npm, "npx-cli.js")} {
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
}
