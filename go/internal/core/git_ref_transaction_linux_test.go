package core

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func startRefHelper(t *testing.T, cmd *exec.Cmd) (*targetChild, *os.File, *os.File) {
	t.Helper()
	prepareOwnedGroup(cmd)
	child, input, output, stderr, err := spawnTargetChild(cmd, true, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = input.Close()
		_ = output.Close()
		_ = stderr.Close()
		<-child.exited
	})
	return child, input, output
}

func TestRefHelperWithoutPidfd(t *testing.T) {
	for _, cause := range []error{unix.ENOSYS, unix.EPERM} {
		t.Run(cause.Error(), func(t *testing.T) {
			child, input, output := startRefHelper(t, exec.Command("cat"))
			stat, found := testProcStat(t, child.pid())
			if !found {
				t.Fatal("missing helper")
			}
			member := WorkerIdentity{Pid: uint32(child.pid()), Start: stat.Start}
			stale := member
			stale.Start++
			if err := retryRefHelperByPID(stale, cause); err != nil {
				t.Fatal(err)
			}
			if err := retryRefHelperByPID(member, unix.EMFILE); !errors.Is(err, unix.EMFILE) {
				t.Fatalf("unexpected fallback on descriptor exhaustion: %v", err)
			}
			// A stale identity or an unrelated error must leave the helper running.
			if _, err := input.Write([]byte("x")); err != nil {
				t.Fatal(err)
			}
			if _, err := io.ReadFull(output, make([]byte, 1)); err != nil {
				t.Fatal(err)
			}
			if err := retryRefHelperByPID(member, cause); err != nil {
				t.Fatal(err)
			}
			if !child.waitExit(5*time.Second) || child.err != nil || child.state.Success() {
				t.Fatal("matching helper did not stop")
			}
		})
	}
}

func TestRefSnapshotStopsParentBeforeEscapedChild(t *testing.T) {
	// Keep the escaped child alive on our stdin even after its parent exits.
	cmd := exec.Command("sh", "-c", `setsid sh -c 'echo $$; exec cat'; exit $?`)
	parent, _, output := startRefHelper(t, cmd)
	var pid uint32
	if _, err := fmt.Fscanln(output, &pid); err != nil {
		t.Fatal(err)
	}
	helpers, err := parent.refMembers([]WorkerIdentity{})
	if err != nil {
		t.Fatal(err)
	}
	if len(helpers) != 2 {
		t.Fatalf("expected parent and child: %v", helpers)
	}
	if helpers[0].Pid == pid {
		helpers[0], helpers[1] = helpers[1], helpers[0]
	}
	if helpers[0].Pid != uint32(parent.pid()) || helpers[1].Pid != pid {
		t.Fatalf("unexpected members: %v", helpers)
	}
	for _, member := range helpers {
		if err := parent.stopRefHelper(member); err != nil {
			t.Fatal(err)
		}
		if member.Pid != pid && !parent.waitExit(5*time.Second) {
			t.Fatal("parent did not exit")
		}
	}
	if err := output.SetReadDeadline(time.Now().Add(targetsIODrainTimeout)); err != nil {
		t.Fatal(err)
	}
	if _, err := output.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("escaped child still holds stdout after the parent exited: %v", err)
	}
}
