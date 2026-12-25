package core

import (
	"bufio"
	"io"
	"os"
	"os/exec"
	"runtime"
	"runtime/debug"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// Hard-won: #2846: a child held before its execve kept the listener open, and
// so stayed held for good after the process that held it had ended.
func TestAHeldCallFailsOnceItsHolderHasEnded(t *testing.T) {
	if !InAProcessOfItsOwn(t) {
		return
	}
	const holder = "MJ_TEST_HELD_CALLS_HOLDER"
	if os.Getenv(holder) != "" {
		// A collection would wait for the start, which holds its processor.
		debug.SetGCPercent(-1)
		next, _ := HoldCalls(t, unix.SYS_EXECVE)
		started := make(chan error, 1)
		go func() { started <- exec.Command("true").Start() }()
		select {
		case <-next:
		case err := <-started:
			t.Fatalf("the start was not held: %v", err)
		}
		os.Stdout.WriteString("held\n") //nolint:errcheck // the test that reads it fails without it
		select {}
	}
	if err := OrphansBecomeSubreaper(); err != nil {
		t.Fatal(err)
	}
	command := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$")
	command.Env = append(os.Environ(), holder+"=1")
	// The held child stays in the group if it outlives the holder.
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	command.Stderr = os.Stderr
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	output, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	defer unix.Kill(-command.Process.Pid, unix.SIGKILL) //nolint:errcheck // the group is normally gone
	reader := bufio.NewReader(output)
	if line, _ := reader.ReadString('\n'); line != "held\n" {
		rest, _ := io.ReadAll(reader)
		t.Fatalf("the holder was not held:\n%s%s", line, rest)
	}
	if err := command.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = command.Wait()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if err := OrphansReapAdoptedChildren(); err != nil {
			t.Fatal(err)
		}
		if children, err := OrphansHasChildren(); err != nil {
			t.Fatal(err)
		} else if !children {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the held child is still there after its holder has ended")
		}
	}
}
