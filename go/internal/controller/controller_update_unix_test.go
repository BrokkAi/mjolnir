//go:build !windows

package controller

import (
	"fmt"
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

// #2516, #2527, #2544: the next user must be able to lock the lock file that an
// update creates, which takes write permission on NFS. The modes and groups are
// those of install.sh. A lock path that is already there can lead to a private
// file.
func TestReleaseUpgradeSharesOnlyALockFileItCreates(t *testing.T) {
	create := func(string, string) error { return nil }
	for _, lock := range []struct {
		name      string
		place     func(private, path string) error
		directory os.FileMode
		mode      os.FileMode
	}{
		{"created", create, 0o755, 0o644},
		{"created for a group", create, 0o775, 0o664},
		{"symbolic link", os.Symlink, 0o775, 0o600},
		{"hard link", os.Link, 0o775, 0o600},
	} {
		for _, umask := range []int{0o002, 0o022, 0o077} {
			t.Run(fmt.Sprintf("%s, umask %03o", lock.name, umask), func(t *testing.T) {
				defer syscall.Umask(syscall.Umask(umask))
				root := t.TempDir()
				requireNoError(t, os.Chmod(root, lock.directory))
				executable, private := filepath.Join(root, "mj"), filepath.Join(root, "private")
				requireNoError(t, os.WriteFile(executable, []byte("old"), 0o700))
				requireNoError(t, os.WriteFile(private, []byte("secret"), 0o600))
				group := fileGroup(t, private)
				giveAnotherGroup(t, root)
				lockGroup := group
				if lock.mode == 0o664 {
					lockGroup = fileGroup(t, root)
				} else if lock.mode == 0o644 {
					// What the system gives a new file: the group of the user on
					// Linux, and that of the directory on macOS.
					ordinary := filepath.Join(root, "ordinary")
					requireNoError(t, os.WriteFile(ordinary, nil, 0o600))
					lockGroup = fileGroup(t, ordinary)
				}
				lockPath := filepath.Join(root, updateLockName)
				requireNoError(t, lock.place(private, lockPath))
				_, err := installReleaseArchive(t.Context(), executable, "release.tar.gz", releaseTar(t, []releaseEntry{{"mj", []byte("new")}}))
				requireNoError(t, err)
				requireFileText(t, executable, "new")
				for path, want := range map[string]struct {
					mode  os.FileMode
					group uint32
				}{lockPath: {lock.mode, lockGroup}, private: {0o600, group}} {
					info, err := os.Stat(path)
					requireNoError(t, err)
					if got := fileGroup(t, path); info.Mode().Perm() != want.mode || got != want.group {
						t.Errorf("%s is %s of group %d, want %s of group %d", path, info.Mode().Perm(), got, want.mode, want.group)
					}
				}
			})
		}
	}
}

func fileGroup(t *testing.T, path string) uint32 {
	t.Helper()
	info, err := os.Stat(path)
	requireNoError(t, err)
	return info.Sys().(*syscall.Stat_t).Gid
}

// giveAnotherGroup gives a directory a group that is not this user's own: one
// that the user is in as well, or any when the user is root. A user of a single
// group keeps that one.
func giveAnotherGroup(t *testing.T, directory string) {
	t.Helper()
	groups, err := os.Getgroups()
	requireNoError(t, err)
	for _, group := range append(groups, os.Getegid()+1) {
		if group != os.Getegid() && os.Chown(directory, -1, group) == nil {
			return
		}
	}
}
