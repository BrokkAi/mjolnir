package workerreview

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"golang.org/x/sys/unix"
)

// Publish the marker only after the hook has left Git's process group.
const escapedRefHook = `exec setsid sh -c 'echo "$PPID" > held; exec sleep 60'`

func TestCancellingTheSessionStartWithEscapedHook(t *testing.T) {
	checkSessionStartCancellation(t, escapedRefHook, func(_, _ string, cancel context.CancelFunc, result <-chan error) error {
		cancel()
		return waitForStartCancellation(t, result)
	})
}

func TestCancellingTheSessionStartWithChildEscapedFromHook(t *testing.T) {
	hook := `setsid sh -c 'echo "$$ $PPID" > held; exec sleep 60' & wait $!`
	checkSessionStartCancellation(t, hook, func(raw, _ string, cancel context.CancelFunc, result <-chan error) error {
		var childPID, hookPID uint32
		if _, err := fmt.Sscan(raw, &childPID, &hookPID); err != nil {
			t.Fatalf("held marker %q: %v", raw, err)
		}
		child, present, err := core.ReadProcStat(childPID)
		if err != nil || !present {
			t.Fatalf("escaped child %d is not live: %+v, %v", childPID, child, err)
		}
		parent, present, err := core.ReadProcStat(hookPID)
		if err != nil || !present {
			t.Fatalf("hook %d is not live: %+v, %v", hookPID, parent, err)
		}
		if child.Ppid != hookPID || child.Pgrp != childPID || child.Pgrp == parent.Pgrp {
			t.Fatalf("child did not escape while remaining hook-parented: hook %+v, child %+v", parent, child)
		}
		fd, err := unix.PidfdOpen(int(childPID), 0)
		if err != nil {
			t.Fatal(err)
		}
		defer unix.Close(fd) //nolint:errcheck // pidfd
		defer func() {
			if err := unix.PidfdSendSignal(fd, unix.SIGKILL, nil, 0); err != nil && !errors.Is(err, unix.ESRCH) {
				t.Errorf("clean up escaped child: %v", err)
			}
		}()

		cancel()
		outcome := waitForStartCancellation(t, result)
		poll := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
		for {
			ready, err := unix.Poll(poll, 5000)
			if errors.Is(err, unix.EINTR) {
				continue
			}
			if err != nil || ready == 0 {
				t.Errorf("escaped child %d did not exit after cancellation: poll=%d err=%v", childPID, ready, err)
			}
			break
		}
		return outcome
	})
}

// Stall Git longer than capture's two-second grace while its hook ignores
// termination. Both the launcher and Git must survive the stall (#2508).
func TestCancellingTheSessionStartDuringStalledCheckout(t *testing.T) {
	t.Run("same group", func(t *testing.T) { checkStalledGit(t, false) })
	t.Run("separate sessions", func(t *testing.T) { checkStalledGit(t, true) })
}

func checkStalledGit(t *testing.T, separate bool) {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	prefix, hook := "", "trap '' TERM"
	if separate {
		prefix, hook = "setsid ", escapedRefHook
	}
	wrapper := `#!/bin/sh
case " $* " in
  *" update-ref "*) ` + prefix + `"$REAL_GIT" "$@"; exit $? ;;
  *) exec "$REAL_GIT" "$@" ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(wrapper), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REAL_GIT", git)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	checkSessionStartCancellation(t, hook, func(raw, lock string, cancel context.CancelFunc, result <-chan error) error {
		pid, err := strconv.Atoi(raw)
		if err != nil {
			t.Fatal(err)
		}
		fd, err := unix.PidfdOpen(pid, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer unix.Close(fd) //nolint:errcheck // pidfd
		if err := unix.PidfdSendSignal(fd, unix.SIGSTOP, nil, 0); err != nil {
			t.Fatal(err)
		}
		resume := func() {
			if err := unix.PidfdSendSignal(fd, unix.SIGCONT, nil, 0); err != nil && !errors.Is(err, unix.ESRCH) {
				t.Errorf("resume Git: %v", err)
			}
		}
		defer resume()
		live := func(id uint32) core.ProcStat {
			t.Helper()
			stat, present, err := core.ReadProcStat(id)
			if err != nil || !present || stat.Zombie() {
				t.Fatalf("expected live process %d, got %+v: %v", id, stat, err)
			}
			return stat
		}
		child := live(uint32(pid))
		launcher := live(child.Ppid)
		wantGroup := launcher.Pgrp
		if separate {
			wantGroup = uint32(pid)
		}
		if launcher.Ppid != uint32(os.Getpid()) || launcher.Pgrp != child.Ppid || child.Pgrp != wantGroup {
			t.Fatalf("unexpected launcher %+v and Git %+v", launcher, child)
		}
		original, err := os.Stat(lock)
		if err != nil {
			t.Fatal(err)
		}
		cancel()
		select {
		case err := <-result:
			t.Fatalf("cancellation returned while Git should still hold the lock: %v", err)
		case <-time.After(3 * time.Second):
		}
		if current, err := os.Stat(lock); err != nil || !os.SameFile(original, current) {
			t.Errorf("Git lost its original lock during the stall: %v", err)
		}
		for id, before := range map[uint32]core.ProcStat{child.Ppid: launcher, uint32(pid): child} {
			after := live(id)
			if after.Start != before.Start || after.Pgrp != before.Pgrp || after.Ppid != before.Ppid || (id == uint32(pid) && after.State != 'T') {
				t.Errorf("process %d changed during stall: %+v -> %+v", id, before, after)
			}
		}
		resume()
		outcome := waitForStartCancellation(t, result)
		for _, id := range []uint32{child.Ppid, uint32(pid)} {
			if _, present, err := core.ReadProcStat(id); err != nil || present {
				t.Errorf("process %d was not reaped before cancellation returned: %v", id, err)
			}
		}
		return outcome
	})
}
