//go:build windows

// The `#[cfg(windows)]` test of mj-controller/src/controller/update/tests.rs.

package controller

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// openWithoutSharing opens path the way `OpenOptionsExt::share_mode(0)`
// does: no other open of the file, delete included, while the handle lives.
func openWithoutSharing(t *testing.T, path string) windows.Handle {
	t.Helper()
	name, err := windows.UTF16PtrFromString(path)
	requireNoError(t, err)
	handle, err := windows.CreateFile(name, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	requireNoError(t, err)
	return handle
}

func TestZipReleaseReplacesARunningWindowsExecutable(t *testing.T) {
	const fixtureEnv = "MJ_UPDATE_WINDOWS_RUNNING_FIXTURE"
	if _, fixture := os.LookupEnv(fixtureEnv); fixture {
		select {}
	}

	root := t.TempDir()
	executable := filepath.Join(root, windowsBinName)
	fixture, err := os.Executable()
	requireNoError(t, err)
	contents, err := os.ReadFile(fixture)
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(executable, contents, 0o777))
	executable, err = filepath.EvalSymlinks(executable)
	requireNoError(t, err)

	archive := releaseZip(t, []releaseEntry{{"release/mj.exe", []byte("replacement executable")}})
	func() {
		staging := t.TempDir()
		_, err := stageReleaseArchive("release.zip", archive, staging)
		requireNoError(t, err)
		staged := filepath.Join(staging, windowsBinName)
		lock := openWithoutSharing(t, staged)
		defer windows.CloseHandle(lock)
		err = replaceInstalledFile(staged, executable)
		if err == nil {
			t.Fatal("a locked staged binary was promoted")
		}
		if got := core.ErrorChain(err)[0]; got != "promote staged binary" {
			t.Fatalf("error = %q, want %q", got, "promote staged binary")
		}
	}()
	metadata, err := os.Stat(executable)
	requireNoError(t, err)
	if metadata.Size() != int64(len(contents)) {
		t.Fatalf("the executable is %d bytes, want %d", metadata.Size(), len(contents))
	}

	// Start the installed executable only after the rollback check: the
	// loader briefly keeps a starting image open without delete sharing, so
	// renaming it before the process settles can fail the aside move.
	child := exec.Command(executable, "-test.run=^TestZipReleaseReplacesARunningWindowsExecutable$")
	child.Env = append(os.Environ(), fixtureEnv+"=1")
	requireNoError(t, core.SpawnChild(child))
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		_ = child.Process.Kill()
		_ = child.Wait()
	}
	defer stop()

	// Hold a leftover without delete sharing so this also exercises the
	// sweep's failure handling on systems that can unlink a mapped image.
	stale := fakeUpdateExecutable(t, filepath.Join(root, ".mj-replaced-mj.exe-locked"))
	lock := openWithoutSharing(t, stale)
	_, err = installReleaseArchive(executable, "release.zip", archive)
	requireNoError(t, err)
	requireFileText(t, executable, "replacement executable")
	if metadata, err := os.Stat(stale); err != nil || !metadata.Mode().IsRegular() {
		t.Fatalf("the sweep removed a file it cannot delete: %v", err)
	}
	requireStillRunning(t, child)
	stop()
	requireNoError(t, windows.CloseHandle(lock))
	sweepReplacedFiles(root)
	if got := directoryEntryCount(t, root); got != 2 {
		t.Fatalf("directory entries = %d, want 2", got)
	}
}

// requireStillRunning fails the test when child has exited.
func requireStillRunning(t *testing.T, child *exec.Cmd) {
	t.Helper()
	handle, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(child.Process.Pid))
	requireNoError(t, err)
	defer windows.CloseHandle(handle)
	state, err := windows.WaitForSingleObject(handle, 0)
	requireNoError(t, err)
	if state != uint32(windows.WAIT_TIMEOUT) {
		t.Fatal("the old executable is no longer running")
	}
}
