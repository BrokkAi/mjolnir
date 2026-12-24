package workerstaging

import (
	"fmt"
	"os"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// TestMain gives the tests a data directory of their own: preparing a harness
// stages its launch configuration there, never in this machine's own store.
// An isolated child already has the directory its parent gave it.
func TestMain(m *testing.M) {
	if os.Getenv(targets.IsolatedTestChildEnv) != "" {
		os.Exit(m.Run())
	}
	directory, err := os.MkdirTemp("", "mjolnir-workerstaging-tests-*")
	if err == nil {
		err = os.Setenv("MJ_DATA_DIR", directory)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	code := m.Run()
	_ = os.RemoveAll(directory)
	os.Exit(code)
}
