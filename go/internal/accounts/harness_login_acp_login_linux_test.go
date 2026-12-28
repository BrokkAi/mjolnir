package accounts

import (
	"runtime"
	"runtime/debug"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestStalledLoginBridgeDoesNotBlockGC(t *testing.T) {
	testStalledLoginHome(t, "ACP bridge")
}

func TestStalledLoginTerminalDoesNotBlockGC(t *testing.T) {
	testStalledLoginHome(t, "terminal login")
}

func testStalledLoginHome(t *testing.T, stalled string) {
	t.Helper()
	if !core.InAProcessOfItsOwn(t) {
		return
	}
	debug.SetGCPercent(-1)
	home := t.TempDir()
	bridge := acpBridge(t, home, `[{"id":"muse-login","name":"Muse"}]`)
	next, release := core.HoldCalls(t, unix.SYS_CHDIR)
	done := make(chan struct{})
	go func() {
		defer close(done)
		// Muse runs the entrypoint with "login" after the bridge exits.
		outcome, err := signIn(t.Context(), core.HarnessKindMuse, home, bridge, nil, "/bin/true", acpHome(home), nil)
		if _, ok := outcome.(acpLoginOutcomeSignedIn); !ok || err != nil {
			t.Errorf("signIn returned %#v, %v", outcome, err)
		}
	}()
	for _, start := range []string{"ACP bridge", "terminal login"} {
		select {
		case <-done:
			t.Fatalf("%s never changed directory", start)
		case held := <-next:
			if start == stalled {
				t.Logf("%s stuck in chdir", start)
				runtime.GC()
			}
			release(held)
		}
	}
	<-done
}
