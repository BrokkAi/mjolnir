//go:build windows

package harnessinstall

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"golang.org/x/sys/windows"
)

// legacyDeleteLease emulates filesystems without POSIX-style unlink.
func legacyDeleteLease(path string) error {
	file, err := core.OpenWindowsFile(path, windows.DELETE, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL)
	if err != nil {
		return err
	}
	defer file.Close()
	deleteFile := byte(1)
	return windows.SetFileInformationByHandle(windows.Handle(file.Fd()), windows.FileDispositionInfo, &deleteFile, 1)
}

func TestWindowsLeaseUnlinkFilesystemSemantics(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "install")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, core.LeaseFile)
	file, err := harnessOpenLock(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		file.Close()
		t.Fatal(err)
	}
	err = os.Remove(dir)
	if err == nil {
		t.Log("filesystem unlinks open leases immediately")
	} else {
		t.Logf("filesystem defers unlink until close: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if err != nil {
		if err := os.Remove(dir); err != nil {
			t.Fatalf("remove directory after closing lease: %v", err)
		}
	}
}

func TestWindowsLegacyLeaseDeletionRepairAndCollection(t *testing.T) {
	temp := t.TempDir()
	old := filepath.Join(temp, "old-order")
	if err := os.Mkdir(old, 0700); err != nil {
		t.Fatal(err)
	}
	lease, err := harnessOpenLock(filepath.Join(old, core.LeaseFile))
	if err != nil {
		t.Fatal(err)
	}
	if err := harnessLock(lease, false); err != nil {
		lease.Close()
		t.Fatal(err)
	}
	if err := legacyDeleteLease(filepath.Join(old, core.LeaseFile)); err != nil {
		lease.Close()
		t.Fatal(err)
	}
	if err := os.Remove(old); err == nil {
		lease.Close()
		t.Fatal("old ordering unexpectedly removed a directory with a delete-pending lease")
	}
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(old); err != nil {
		t.Fatal(err)
	}

	previous := removeManagedLease
	removeManagedLease = legacyDeleteLease
	t.Cleanup(func() { removeManagedLease = previous })
	archive, metadata := harnessTestFakeNodeArchive(t, temp, 0)
	_, env := harnessTestFakeNodeServer(t, archive, temp)
	root := filepath.Join(temp, "node")
	node, err := installManagedNode(context.Background(), root, env, metadata, core.NodeMinimumVersion)
	if err != nil {
		t.Fatal(err)
	}
	install := node.Path()
	node.Release()
	if err := os.Remove(filepath.Join(install, "node.exe")); err != nil {
		t.Fatal(err)
	}
	node, err = installManagedNode(context.Background(), root, env, metadata, core.NodeMinimumVersion)
	if err != nil {
		t.Fatalf("repair with legacy deletion: %v", err)
	}
	node.Release()
	if err := gcNodeRoot(root, "different-pin"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(install); !os.IsNotExist(err) {
		t.Fatalf("collection left install: %v", err)
	}
}
