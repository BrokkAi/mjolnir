//go:build unix

// Port of the Unix-only tests in mj-core/src/worker_launch.rs.

package core

import (
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestWorkerLaunchWriteAtomicallyReplacesPrivateFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "launch.json")
	if err := os.WriteFile(path, []byte("old launch"), 0o666); err != nil {
		t.Fatal(err)
	}
	old, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	launch := workerLaunchMustDecode(t, workerLaunchJSON())
	if err := launch.Write(path); err != nil {
		t.Fatal(err)
	}
	inode := func(info os.FileInfo) uint64 {
		t.Helper()
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			t.Fatal("no inode")
		}
		return uint64(stat.Ino)
	}
	oldInfo, err := old.Stat()
	if err != nil {
		t.Fatal(err)
	}
	newInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if inode(oldInfo) == inode(newInfo) {
		t.Fatal("the launch file was rewritten in place")
	}
	if mode := newInfo.Mode().Perm(); mode != 0o600 {
		t.Fatalf("%o", mode)
	}
	previous, err := io.ReadAll(old)
	if err != nil {
		t.Fatal(err)
	}
	if string(previous) != "old launch" {
		t.Fatal(string(previous))
	}
	if _, err := WorkerLaunchConfigRead(path); err != nil {
		t.Fatal(err)
	}
	blocked := filepath.Join(dir, "directory")
	if err := os.Mkdir(blocked, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := launch.Write(blocked); err == nil {
		t.Fatal("a launch file replaced a directory")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("%v", entries)
	}
}
