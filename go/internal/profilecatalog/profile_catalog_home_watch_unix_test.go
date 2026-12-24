//go:build unix

// Port of the Unix-only home watch tests in
// mj-profile-catalog/src/profile_catalog.rs.

package profilecatalog

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// A FIFO blocks a reader that opens it until a writer appears, so the watch
// must classify it from its metadata alone.
func TestHomeWatchNeverOpensAFifoInput(t *testing.T) {
	home := t.TempDir()
	for _, name := range []string{"AGENTS.md", core.DshSdkPatchFile, core.HarnessKindDsh.StagedUserPath(core.DshSdkPatchFile)} {
		path := filepath.Join(home, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Mkfifo(path, 0o666); err != nil {
			t.Fatalf("mkfifo %s: %v", path, err)
		}
	}
	type result struct {
		hashed []watchedInput
		polled homeFiles
		err    error
	}
	results := make(chan result, 1)
	go func() {
		hashed, ok := hashHomeInputs(home, core.HarnessKindDsh)
		polled, polledOK := pollHomeFiles(home, core.HarnessKindDsh, nil)
		if !ok || !polledOK {
			results <- result{err: os.ErrInvalid}
			return
		}
		results <- result{hashed: hashed, polled: polled}
	}()
	select {
	case got := <-results:
		if got.err != nil {
			t.Fatal("the home could not be read")
		}
		for _, input := range append(got.hashed, got.polled.inputs...) {
			if input != (watchedInput{kind: watchedUnreadable}) {
				t.Fatalf("%+v", input)
			}
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a FIFO input must not block the home watch")
	}
}
