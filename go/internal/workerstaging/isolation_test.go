package workerstaging

import (
	"fmt"
	"os"
	"testing"
)

// TestMain gives the tests a data directory of their own: preparing a harness
// stages its launch configuration there, never in this machine's own store.
func TestMain(m *testing.M) {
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
