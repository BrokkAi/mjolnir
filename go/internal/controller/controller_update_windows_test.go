//go:build windows

// The `#[cfg(windows)]` test of mj-controller/src/controller/update/tests.rs.

package controller

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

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

// Hard-won: #1310: a permanently blocked fixture triggers Go deadlock detection.
func TestZipReleaseReplacesARunningWindowsExecutable(t *testing.T) {
	const fixtureEnv = "MJ_UPDATE_WINDOWS_RUNNING_FIXTURE"
	if ready, fixture := os.LookupEnv(fixtureEnv); fixture {
		// The value is a file to create once this process has started, so the
		// test replaces the executable of a process that is past its startup.
		if err := os.WriteFile(ready, nil, 0o600); err != nil {
			panic(err)
		}
		for {
			time.Sleep(time.Hour)
		}
	}

	root := t.TempDir()
	executable := filepath.Join(root, windowsBinName)
	fixture, err := os.Executable()
	requireNoError(t, err)
	contents, err := os.ReadFile(fixture)
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(executable, contents, 0o777))
	executable, err = core.EvalSymlinks(executable)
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
	ready := filepath.Join(t.TempDir(), "started")
	child := exec.Command(executable, "-test.run=^TestZipReleaseReplacesARunningWindowsExecutable$")
	child.Env = append(os.Environ(), fixtureEnv+"="+ready)
	var childOutput bytes.Buffer
	child.Stdout, child.Stderr = &childOutput, &childOutput
	requireNoError(t, core.SpawnChild(child))
	// One goroutine waits for the child, which also ends the copying of its
	// output, so the output is safe to read once exited is closed.
	exited := make(chan struct{})
	go func() {
		_ = child.Wait()
		close(exited)
	}()
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		_ = child.Process.Kill()
		<-exited
	}
	defer stop()
	// Wait for the process to be past its startup before its executable is
	// moved. A process that never starts is the failure, not a slow test, so
	// the wait ends when the child does.
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		select {
		case <-exited:
			t.Fatalf("the running executable exited before it started: %s", childOutput.String())
		case <-time.After(20 * time.Millisecond):
		}
	}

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
	requireStillRunning(t, child, exited, &childOutput)
	stop()
	requireNoError(t, windows.CloseHandle(lock))
	sweepReplacedFiles(root)
	if got := directoryEntryCount(t, root); got != 2 {
		t.Fatalf("directory entries = %d, want 2", got)
	}
}

// requireStillRunning fails the test when child has exited, naming its exit
// code and what it printed.
func requireStillRunning(t *testing.T, child *exec.Cmd, exited <-chan struct{}, output *bytes.Buffer) {
	t.Helper()
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, uint32(child.Process.Pid))
	requireNoError(t, err)
	defer windows.CloseHandle(handle)
	state, err := windows.WaitForSingleObject(handle, 0)
	requireNoError(t, err)
	if state != uint32(windows.WAIT_TIMEOUT) {
		var code uint32
		detail := "exit code unknown"
		if err := windows.GetExitCodeProcess(handle, &code); err == nil {
			detail = fmt.Sprintf("exit code %d", code)
		}
		<-exited
		t.Fatalf("the old executable is no longer running (%s): %s", detail, output.String())
	}
}
