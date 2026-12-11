//go:build windows

package worker

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// PowerShell itself exits 0 or 1; a `!` command reports what the program it
// ran exited with.
func TestUserShellReportsTheExitCodeOfAProgramPowerShellRan(t *testing.T) {
	eventsQueue := newRuntimeEventQueue(64)
	shells := NewUserShellRegistry(t.TempDir(), userShellTestEnvironment(), RuntimeEventSenderFrom(eventsQueue))
	defer shells.Close()
	if err := shells.Start("exit-code", `cmd.exe /c exit 7`); err != nil {
		t.Fatal(err)
	}
	result := userShellFinished(t, eventsQueue.rx, 30*time.Second, "user shell did not finish")
	if result.Status != core.UserShellStatusExited || result.ExitCode == nil || *result.ExitCode != 7 {
		t.Fatalf("%+v", result)
	}
}

// Cancelling stops the shell and the programs it started: they share a job
// object, and nothing else on Windows ties a child to its parent.
func TestCancellingAUserShellStopsTheProgramsItStarted(t *testing.T) {
	eventsQueue := newRuntimeEventQueue(64)
	shells := NewUserShellRegistry(t.TempDir(), userShellTestEnvironment(), RuntimeEventSenderFrom(eventsQueue))
	defer shells.Close()
	// The shell prints the id of a child that would outlive every deadline
	// here, then waits for it.
	if err := shells.Start("cancelled",
		`$child = Start-Process ping.exe -ArgumentList '-n','600','127.0.0.1' -PassThru -WindowStyle Hidden; `+
			`[Console]::Out.WriteLine($child.Id); $child.WaitForExit()`); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(30 * time.Second)
	child := 0
	for child == 0 {
		select {
		case <-eventsQueue.rx.Ready():
			event, _, _ := eventsQueue.rx.TryRecv()
			if output, ok := event.(core.RuntimeEventUserShellOutput); ok {
				child, _ = strconv.Atoi(strings.TrimSpace(output.Stdout))
			}
		case <-deadline:
			t.Fatal("the shell did not print its child's id")
		}
	}
	// Held from before the cancellation, so the id cannot be reused under us.
	handle, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(child))
	if err != nil {
		t.Fatalf("open the shell's child: %v", err)
	}
	defer func() {
		if err := windows.CloseHandle(handle); err != nil {
			t.Errorf("close process handle: %v", err)
		}
	}()
	if outcome := shells.Cancel("cancelled"); outcome != UserShellCancelOutcomeRequested {
		t.Fatalf("cancel = %s", outcome)
	}
	result := userShellFinished(t, eventsQueue.rx, 30*time.Second, "the cancelled shell did not finish")
	if result.Status != core.UserShellStatusCancelled {
		t.Fatalf("%+v", result)
	}
	if waited, err := windows.WaitForSingleObject(handle, 30_000); err != nil || waited != windows.WAIT_OBJECT_0 {
		t.Fatalf("the shell's child outlived the cancellation: %d, %v", waited, err)
	}
}
