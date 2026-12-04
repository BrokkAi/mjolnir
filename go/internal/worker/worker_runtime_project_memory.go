// Port of mj-worker/src/worker_runtime/project_memory.rs. Rust builds the
// module on Unix only; its callers run it only there.

package worker

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// ensureProjectMemoryReplica seeds an absent replica and baseline. The
// worker is the only seeder; a retained or restored replica always wins.
func ensureProjectMemoryReplica(memory *core.ProjectMemoryLaunchConfig) error {
	seed := core.ProjectMemorySeedRoot(memory.BaselineRoot)
	if !projectMemoryPathExists(memory.Root) {
		if info, err := os.Stat(seed); err != nil || !info.IsDir() {
			return fmt.Errorf("project memory seed is missing: %s", seed)
		}
		if projectMemoryPathExists(memory.BaselineRoot) {
			if err := os.RemoveAll(memory.BaselineRoot); err != nil {
				return err
			}
		}
		parent := filepath.Dir(memory.Root)
		if parent == memory.Root {
			return errors.New("project memory root has no parent")
		}
		if err := os.MkdirAll(parent, 0o777); err != nil {
			return err
		}
		temporary, err := os.MkdirTemp(parent, ".tmp")
		if err != nil {
			return err
		}
		defer os.RemoveAll(temporary)
		baseline, err := os.MkdirTemp(parent, ".tmp")
		if err != nil {
			return err
		}
		defer os.RemoveAll(baseline)
		if err := copyReloadOverlay(seed, temporary); err != nil {
			return err
		}
		if err := copyReloadOverlay(seed, baseline); err != nil {
			return err
		}
		if err := os.Rename(baseline, memory.BaselineRoot); err != nil {
			return err
		}
		if err := os.Rename(temporary, memory.Root); err != nil {
			return err
		}
	} else if !projectMemoryPathExists(memory.BaselineRoot) {
		parent := filepath.Dir(memory.BaselineRoot)
		if parent == memory.BaselineRoot {
			return errors.New("project memory baseline has no parent")
		}
		if err := os.MkdirAll(parent, 0o777); err != nil {
			return err
		}
		baseline, err := os.MkdirTemp(parent, ".tmp")
		if err != nil {
			return err
		}
		defer os.RemoveAll(baseline)
		if err := copyReloadOverlay(memory.Root, baseline); err != nil {
			return err
		}
		if err := os.Rename(baseline, memory.BaselineRoot); err != nil {
			return err
		}
	}
	if projectMemoryPathExists(seed) {
		if err := os.RemoveAll(seed); err != nil {
			return err
		}
	}
	return nil
}

// projectMemoryPathExists is Rust's Path::exists: the path resolves, and an
// error reading it counts as absent.
func projectMemoryPathExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
