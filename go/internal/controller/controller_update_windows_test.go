//go:build windows

// The `#[cfg(windows)]` test of mj-controller/src/controller/update/tests.rs.

package controller

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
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

// Hard-won: #2282: another program briefly holding the installed file failed the update.
func TestRenameAsideWaitsForAnotherProgramToReleaseTheInstalledFile(t *testing.T) {
	root := t.TempDir()
	executable := fakeUpdateExecutable(t, filepath.Join(root, windowsBinName))
	staged := filepath.Join(root, "staged")
	requireNoError(t, os.WriteFile(staged, []byte("new executable"), 0o666))
	lock := openWithoutSharing(t, executable)
	release := sync.OnceValue(func() error { return windows.CloseHandle(lock) })
	defer func() { _ = release() }()

	// The holder lets go once Windows has refused the first move.
	refusals := 0
	aside, err := replaceInstalledFileRenameAside(staged, executable, func(from, to string) error {
		err := os.Rename(from, to)
		if errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
			refusals++
			if closeErr := release(); closeErr != nil {
				t.Errorf("release the installed file: %v", closeErr)
			}
		}
		return err
	})
	requireNoError(t, err)
	if refusals == 0 {
		t.Fatal("Windows did not refuse to move a file that is held open")
	}
	requireFileText(t, executable, "new executable")
	requireFileText(t, aside, "test executable")
	if got := directoryEntryCount(t, root); got != 2 {
		t.Fatalf("directory entries = %d, want 2", got)
	}
}

func TestRenameAsideKeepsTheInstalledFileInPlaceWhileTheStagedFileIsHeld(t *testing.T) {
	root := t.TempDir()
	executable := fakeUpdateExecutable(t, filepath.Join(root, windowsBinName))
	staged := filepath.Join(root, "staged")
	requireNoError(t, os.WriteFile(staged, []byte("new executable"), 0o666))
	lock := openWithoutSharing(t, staged)
	release := sync.OnceValue(func() error { return windows.CloseHandle(lock) })
	defer func() { _ = release() }()

	// The holder lets go at the start of the second attempt, once the old
	// file is seen to be back.
	asides := 0
	aside, err := replaceInstalledFileRenameAside(staged, executable, func(from, to string) error {
		if from == executable {
			asides++
			requireFileText(t, executable, "test executable")
			if asides == 2 {
				requireNoError(t, release())
			}
		}
		return os.Rename(from, to)
	})
	requireNoError(t, err)
	if asides < 2 {
		t.Fatalf("the installed file was moved aside %d times, want a second attempt", asides)
	}
	requireFileText(t, executable, "new executable")
	requireFileText(t, aside, "test executable")
	if got := directoryEntryCount(t, root); got != 2 {
		t.Fatalf("directory entries = %d, want 2", got)
	}
}

func TestRenameAsideStopsWhenTheOldFileCannotBePutBack(t *testing.T) {
	root := t.TempDir()
	executable := fakeUpdateExecutable(t, filepath.Join(root, windowsBinName))
	staged := filepath.Join(root, "staged")
	requireNoError(t, os.WriteFile(staged, []byte("new executable"), 0o666))

	promotions := 0
	_, err := replaceInstalledFileRenameAside(staged, executable, func(from, to string) error {
		switch {
		case from == staged:
			promotions++
			return windows.ERROR_SHARING_VIOLATION
		case to == executable:
			return windows.ERROR_DISK_FULL
		}
		return os.Rename(from, to)
	})
	if err == nil || promotions != 1 {
		t.Fatalf("error = %v after %d promotions, want a failure after one", err, promotions)
	}
}

// Hard-won: #2389: an update that failed part way left new workers beside the old mj.
func TestReleaseUpgradeRestoresTheWorkerWhenTheControllerStaysHeld(t *testing.T) {
	root := t.TempDir()
	executable := fakeUpdateExecutable(t, filepath.Join(root, windowsBinName))
	worker := fakeUpdateExecutable(t, filepath.Join(root, "mj-worker-x86_64-unknown-linux-musl"))
	archive := releaseZip(t, []releaseEntry{
		{"mj.exe", []byte("new controller")},
		{"mj-worker-x86_64-unknown-linux-musl", []byte("new worker")},
	})
	lock := openWithoutSharing(t, executable)
	release := sync.OnceValue(func() error { return windows.CloseHandle(lock) })
	defer func() { _ = release() }()
	if _, err := installReleaseArchive(t.Context(), executable, "release.zip", archive); !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		t.Fatalf("error = %v, want a sharing violation", err)
	}
	requireNoError(t, release())
	requireFileText(t, executable, "test executable")
	requireFileText(t, worker, "test executable")
	// The two binaries and the lock file.
	if got := directoryEntryCount(t, root); got != 3 {
		t.Fatalf("directory entries = %d, want 3", got)
	}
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
		// Stay up until the test closes this process's input, then leave
		// cleanly. Parking in `select {}` does not stay up: started without
		// -test.timeout this binary has no timer, so the runtime finds every
		// goroutine asleep and ends the process about 100 ms after it starts.
		if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
			panic(err)
		}
		return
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
		_, err = replaceInstalledFile(staged, executable, os.Rename)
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
	child.Env = append(os.Environ(), targets.IsolatedTestChildEnv+"=1", fixtureEnv+"="+ready)
	var childOutput bytes.Buffer
	child.Stdout, child.Stderr = &childOutput, &childOutput
	childInput, err := child.StdinPipe()
	requireNoError(t, err)
	requireNoError(t, core.SpawnChild(child))
	// One goroutine waits for the child, which also ends the copying of its
	// output, so the output is safe to read once exited is closed.
	// It is also the one place that learns the child has ended.
	exited := make(chan struct{})
	go func() {
		_ = child.Wait()
		close(exited)
	}()
	defer func() {
		_ = child.Process.Kill()
		<-exited
	}()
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
	unlock := sync.OnceValue(func() error { return windows.CloseHandle(lock) })
	// A failure below must not keep the directory from being removed.
	defer func() { _ = unlock() }()
	_, err = installReleaseArchive(t.Context(), executable, "release.zip", archive)
	requireNoError(t, err)
	requireFileText(t, executable, "replacement executable")
	if metadata, err := os.Stat(stale); err != nil || !metadata.Mode().IsRegular() {
		t.Fatalf("the sweep removed a file it cannot delete: %v", err)
	}
	// The old process must have run through the replacement and still be
	// running its image: it ends only when its input closes, and then
	// cleanly, which a process the replacement had stopped could not do.
	select {
	case <-exited:
		t.Fatalf("the old executable stopped while it was replaced (%s): %s", child.ProcessState, childOutput.String())
	default:
	}
	requireNoError(t, childInput.Close())
	<-exited
	if !child.ProcessState.Success() {
		t.Fatalf("the old executable did not leave cleanly once replaced (%s): %s", child.ProcessState, childOutput.String())
	}
	requireNoError(t, unlock())
	sweepReplacedFiles(root)
	if got := directoryEntryCount(t, root); got != 2 {
		t.Fatalf("directory entries = %d, want 2", got)
	}
}
