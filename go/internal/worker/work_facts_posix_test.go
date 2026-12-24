//go:build linux || darwin

package worker

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// A stop of the worker signals the groups of its descendants. A job whose
// shell has exited is ended with the group it is still in, although no parent
// link leads to it and nothing readable says whose it is: macOS hides the
// environment of the programs that come with it. A park must count it.
func TestAJobLeftInTheBridgesGroupIsWorkWithoutAParentOrAMarker(t *testing.T) {
	bridge := exec.Command("/bin/sh", "-c", `read go; /bin/sh -c "/bin/sleep 303 &"; exec /bin/sleep 304`)
	bridge.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	start, err := bridge.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := core.SpawnChild(bridge); err != nil {
		t.Fatal(err)
	}
	pid := bridge.Process.Pid
	t.Cleanup(func() {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		_ = bridge.Wait()
	})
	observer := workFactsTestObserver(fmt.Sprintf("group-test-%d", pid), uint32(os.Getpid()))
	time.Sleep(50 * time.Millisecond)
	now := core.EpochMillis()
	observer.HarnessLaunch.Store(&harnessLaunchRecord{ReadyMs: now, bridgeStart: bridgeStart{BeganMs: now - 1_000, FirstBeganMs: now - 1_000, BridgePID: uint32(pid)}})
	time.Sleep(50 * time.Millisecond)
	if _, err := start.Write([]byte("\n")); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		facts := scanProcesses(&observer)
		if facts.Value == nil {
			t.Fatal(facts.Reason)
		}
		job, bridgeShown := false, false
		for _, shown := range facts.Value.Shown {
			job = job || strings.HasSuffix(shown.Command, "sleep 303")
			bridgeShown = bridgeShown || shown.Pid == uint32(pid)
		}
		if bridgeShown {
			t.Fatalf("the bridge itself is reported: %+v", *facts.Value)
		}
		if job {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the job is not reported: %+v", *facts.Value)
		}
	}
}
