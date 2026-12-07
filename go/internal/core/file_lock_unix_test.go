//go:build unix

// Port of the tests in mj-core/src/file_lock.rs.

package core

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// A fork keeps the same open file description alive after its owner exits.
func TestDropUnlocksEvenWhenAnInheritedDescriptorRemainsOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	locked, err := TryLockFile(file, false)
	if err != nil || !locked {
		t.Fatalf("lock = %v, %v", locked, err)
	}
	inherited, err := syscall.Dup(int(file.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(inherited)
	lock := NewFileLock(file)
	lock.Drop()
	other, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	locked, err = TryLockFile(other, false)
	if err != nil || !locked {
		t.Fatalf("the lock is still held through the inherited descriptor: %v, %v", locked, err)
	}
	if err := fileUnlock(other); err != nil {
		t.Fatal(err)
	}
}
