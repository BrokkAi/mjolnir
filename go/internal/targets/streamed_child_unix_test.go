//go:build unix

package targets

import (
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Hard-won: #1851: StartKill reported a just-reaped proxy as exited while
// TryWait still said it was running, so the relay logged "could not stop
// dropped relay proxy" for a proxy that was already gone.
func TestAProxyThatStartKillReportsExitedIsExitedForTryWait(t *testing.T) {
	// StartKill and TryWait are two readings of one fact. The window between
	// them is the few instructions after the operating system reaps the child,
	// so spin on a child that exits at once, many times.
	for attempt := 0; attempt < 300; attempt++ {
		spawned, err := SpawnProxy(&core.CommandSpec{Program: "true", Purpose: "test"})
		if err != nil {
			t.Fatal(err)
		}
		child := spawned.Child
		for {
			if err := child.StartKill(); err == nil {
				continue
			}
			exit, waitErr := child.TryWait()
			if waitErr != nil {
				t.Fatal(waitErr)
			}
			if exit == nil {
				t.Fatalf("attempt %d: StartKill reported the proxy exited but TryWait reported it running", attempt)
			}
			break
		}
		child.Close()
		_ = spawned.Stdin.Close()
		_ = spawned.Stdout.Close()
		_ = spawned.Stderr.Close()
	}
}
