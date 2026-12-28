package core

import (
	"errors"
	"io"
	"os/exec"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestRefHelperWithoutPidfd(t *testing.T) {
	for _, cause := range []error{unix.ENOSYS, unix.EPERM} {
		t.Run(cause.Error(), func(t *testing.T) {
			cmd := exec.Command("cat")
			prepareOwnedGroup(cmd)
			child, input, output, stderr, err := spawnTargetChild(cmd, true, true, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				_ = input.Close()
				_ = output.Close()
				_ = stderr.Close()
				<-child.exited
			}()
			stat, found := testProcStat(t, child.pid())
			if !found {
				t.Fatal("missing helper")
			}
			member := WorkerIdentity{Pid: uint32(child.pid()), Start: stat.Start}
			live, err := liveRefProcesses()
			if err != nil {
				t.Fatal(err)
			}
			tree := refProcessTree{group: uint32(child.pid()), live: live}
			stale := member
			stale.Start++
			if err := tree.retryRefHelperByPID(stale, cause); err != nil {
				t.Fatal(err)
			}
			if err := tree.retryRefHelperByPID(member, unix.EMFILE); !errors.Is(err, unix.EMFILE) {
				t.Fatalf("unexpected fallback on descriptor exhaustion: %v", err)
			}
			// A stale identity or an unrelated error must leave the helper running.
			if _, err := input.Write([]byte("x")); err != nil {
				t.Fatal(err)
			}
			if _, err := io.ReadFull(output, make([]byte, 1)); err != nil {
				t.Fatal(err)
			}
			if err := tree.retryRefHelperByPID(member, cause); err != nil {
				t.Fatal(err)
			}
			if !child.waitExit(5*time.Second) || child.err != nil || child.state.Success() {
				t.Fatal("matching helper did not stop")
			}
		})
	}
}
