//go:build !windows

package controller

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// Hard-won: #2389: Ctrl-C during an update left new workers beside the old mj.
func TestReleaseUpgradeInterruptedBetweenTwoFilesReplacesThemAll(t *testing.T) {
	const fixtureEnv = "MJ_UPDATE_INTERRUPT_FIXTURE"
	names := []string{"mj-worker", "mj"}
	if root, fixture := os.LookupEnv(fixtureEnv); fixture {
		var files []stagedFile
		for _, name := range names {
			files = append(files, stagedFile{staged: filepath.Join(root, "staging", name), target: filepath.Join(root, name)})
		}
		requireNoError(t, replaceInstalledFiles(t.Context(), files, func(from, to string) error {
			if to == files[1].target {
				requireFileText(t, files[0].target, "new")
				for _, signal := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP} {
					requireNoError(t, syscall.Kill(os.Getpid(), signal))
				}
				// A process the signals end does not get past this.
				time.Sleep(200 * time.Millisecond)
			}
			return os.Rename(from, to)
		}))
		return
	}

	root := t.TempDir()
	requireNoError(t, os.Mkdir(filepath.Join(root, "staging"), 0o777))
	for _, name := range names {
		requireNoError(t, os.WriteFile(filepath.Join(root, "staging", name), []byte("new"), 0o666))
		requireNoError(t, os.WriteFile(filepath.Join(root, name), []byte("old"), 0o666))
	}
	executable, err := os.Executable()
	requireNoError(t, err)
	// The signals go to a process of their own, never to this one.
	child := exec.Command(executable, "-test.run=^TestReleaseUpgradeInterruptedBetweenTwoFilesReplacesThemAll$")
	child.Env = append(os.Environ(), targets.IsolatedTestChildEnv+"=1", fixtureEnv+"="+root)
	output, err := core.RunWithInput(child, nil)
	requireNoError(t, err)
	if !output.Status.Success() {
		t.Errorf("the interrupted update: %s: %s%s", output.Status, output.Stdout, output.Stderr)
	}
	for _, name := range names {
		requireFileText(t, filepath.Join(root, name), "new")
	}
}

func TestReleaseUpgradeNeverLeavesACompanionMissing(t *testing.T) {
	root, staging := t.TempDir(), t.TempDir()
	staged, target := filepath.Join(staging, "mj-worker"), filepath.Join(root, "mj-worker")
	requireNoError(t, os.WriteFile(staged, []byte("new"), 0o666))
	requireNoError(t, os.WriteFile(target, []byte("old"), 0o666))
	aside, err := replaceInstalledFile(staged, target, func(from, to string) error {
		requireFileText(t, target, "old")
		return os.Rename(from, to)
	})
	requireNoError(t, err)
	requireFileText(t, target, "new")
	_, err = overwriteInstalledFile(aside, target, func(from, to string) error {
		requireFileText(t, target, "new")
		return os.Rename(from, to)
	})
	requireNoError(t, err)
	requireFileText(t, target, "old")
}

// #2516: the next user must be able to open the lock file that an update
// creates. A lock path that is already there can lead to a private file.
func TestReleaseUpgradeMakesOnlyALockFileItCreatesReadable(t *testing.T) {
	defer syscall.Umask(syscall.Umask(0o077))
	for _, lock := range []struct {
		name  string
		place func(private, path string) error
		mode  os.FileMode
	}{
		{"created", func(string, string) error { return nil }, 0o644},
		{"symbolic link", os.Symlink, 0o600},
		{"hard link", os.Link, 0o600},
	} {
		t.Run(lock.name, func(t *testing.T) {
			root := t.TempDir()
			executable, private := filepath.Join(root, "mj"), filepath.Join(root, "private")
			requireNoError(t, os.WriteFile(executable, []byte("old"), 0o700))
			requireNoError(t, os.WriteFile(private, []byte("secret"), 0o600))
			lockPath := filepath.Join(root, updateLockName)
			requireNoError(t, lock.place(private, lockPath))
			_, err := installReleaseArchive(t.Context(), executable, "release.tar.gz", releaseTar(t, []releaseEntry{{"mj", []byte("new")}}))
			requireNoError(t, err)
			requireFileText(t, executable, "new")
			for path, want := range map[string]os.FileMode{lockPath: lock.mode, private: 0o600} {
				info, err := os.Stat(path)
				requireNoError(t, err)
				if info.Mode().Perm() != want {
					t.Errorf("%s is %s, want %s", path, info.Mode().Perm(), want)
				}
			}
		})
	}
}
