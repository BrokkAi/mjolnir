package controller

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// TestMain gives this package's top-level test process its own data and
// configuration directories, so tests that do not spawn an isolated child
// cannot write into the instance a developer's shell inherits. Isolated
// children already have the fixture paths their parent gave them.
func TestMain(m *testing.M) {
	// Fixtures use this test binary as MJ_WORKER_BINARY when they only need
	// a stamped worker for preflight. On Windows, cleanup control runs the
	// staged hel.exe directly; a worker that never started answers stop with
	// success instead of letting the test binary run its whole suite.
	if len(os.Args) >= 3 && os.Args[1] == "worker" && os.Args[2] == "stop" {
		os.Exit(0)
	}
	if os.Getenv(targets.IsolatedTestChildEnv) != "" {
		os.Exit(m.Run())
	}
	directory, err := os.MkdirTemp("", "mjolnir-controller-tests-*")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	for name, subdirectory := range map[string]string{
		"MJ_DATA_DIR":   "data",
		"MJ_CONFIG_DIR": "config",
	} {
		if err := os.Setenv(name, filepath.Join(directory, subdirectory)); err != nil {
			_ = os.RemoveAll(directory)
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
	code := m.Run()
	if err := os.RemoveAll(directory); err != nil {
		fmt.Fprintln(os.Stderr, err)
		if code == 0 {
			code = 1
		}
	}
	os.Exit(code)
}
