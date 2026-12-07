// Port of the Unix test in mj-core/src/worktree_observation.rs.

//go:build unix

package core

import (
	"context"
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestSpawnCaptureTimeoutTerminatesItsGitProcesses(t *testing.T) {
	temp := t.TempDir()
	fake := temp + "/git"
	InstallScriptOnlyFake(temp, "git", "#!/bin/sh\necho $$ > '"+temp+"/'pid-$$\nexec sleep 60\n")
	result := captureSpawnWithGit(context.Background(), temp, fake, 200*time.Millisecond)
	if result.Worktree.Known() != nil || !strings.Contains(result.Worktree.Reason, "timed out") {
		t.Fatalf("worktree %+v", result.Worktree)
	}
	if result.Repository.Known() != nil || !strings.Contains(result.Repository.Reason, "timed out") {
		t.Fatalf("repository %+v", result.Repository)
	}
	entries, err := os.ReadDir(temp)
	if err != nil {
		t.Fatal(err)
	}
	var pids []int
	for _, entry := range entries {
		name, ok := strings.CutPrefix(entry.Name(), "pid-")
		if !ok {
			continue
		}
		if pid, err := strconv.Atoi(name); err == nil {
			pids = append(pids, pid)
		}
	}
	if len(pids) == 0 {
		t.Fatal("the fake Git must run before cancellation")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		alive := false
		for _, pid := range pids {
			if syscall.Kill(pid, 0) == nil {
				alive = true
			}
		}
		if !alive {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("timed-out Git processes survived cancellation")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
