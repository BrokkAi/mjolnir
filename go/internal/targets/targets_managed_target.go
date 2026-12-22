// Port of mj-targets/src/targets/managed_target.rs.
//
// Commands addressed to the machine that holds a managed worktree: this one,
// or another reached over SSH.

package targets

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"runtime"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// ManagedTargetSSH is the SSH host of a managed worktree, or nil for this
// machine.
func ManagedTargetSSH(target core.ManagedWorktreeTarget) *core.SshTarget {
	ssh, ok := target.(core.ManagedWorktreeTargetSsh)
	if !ok {
		return nil
	}
	return &core.SshTarget{Destination: ssh.Destination, SSHArgs: append([]string(nil), ssh.SSHArgs...), Os: ssh.Os}
}

func ManagedTargetCommand(class core.SshTrafficClass, target core.ManagedWorktreeTarget, program string, args []string) core.CommandSpec {
	args = append([]string(nil), args...)
	ssh := ManagedTargetSSH(target)
	if ssh == nil {
		return core.NewCommandSpec(program, args)
	}
	return core.SSHCommand(class, ssh, append([]string{program}, args...))
}

// ManagedGithubCommand authenticates one HTTPS operation in the source
// checkout. Local Git can receive a private environment variable directly.
// SSH carries the token on stdin, outside the remote command line.
func ManagedGithubCommand(class core.SshTrafficClass, target core.ManagedWorktreeTarget, directory string, args []string, token string) core.CommandSpec {
	gitArgs := append([]string{"-C", directory}, args...)
	if ssh := ManagedTargetSSH(target); ssh != nil {
		wrapped, input := cloneWithGithubToken(append([]string{"git"}, gitArgs...), token)
		return core.SSHCommand(class, ssh, wrapped).WithSensitiveStdin(input)
	}
	command := core.NewCommandSpec("git", append(core.GithubTokenCredentialConfig(), gitArgs...))
	core.UnattendedGitEnvironment(&command)
	return command.WithSensitiveEnv("GH_TOKEN", []byte(token))
}

func PathExistsOnManagedTarget(executor core.CommandExecutor, target core.ManagedWorktreeTarget, path string) (bool, error) {
	if isLocalManagedTarget(target) {
		_, err := os.Stat(path)
		switch {
		case err == nil:
			return true, nil
		case errors.Is(err, fs.ErrNotExist):
			return false, nil
		}
		return false, fmt.Errorf("check managed project path %s: %w", path, err)
	}
	command := ManagedTargetCommand(core.SshTrafficClassControl, target, "test", []string{"-e", path}).
		WithPurpose("check managed worktree path")
	output, err := executor.Execute(&command)
	if err != nil {
		return false, err
	}
	switch output.Status {
	case 0:
		return true, nil
	case 1:
		return false, nil
	}
	return false, fmt.Errorf("check managed worktree path failed with status %d: %s", output.Status, strings.TrimSpace(lossyText(output.Stderr)))
}

// isLocalManagedTarget is the exhaustive target-kind check for operations on
// the controller's own filesystem.
func isLocalManagedTarget(target core.ManagedWorktreeTarget) bool {
	switch target.(type) {
	case core.ManagedWorktreeTargetLocal:
		return true
	case core.ManagedWorktreeTargetSsh:
		return false
	}
	return false
}

func MakeDirectoryOnManagedTarget(executor core.CommandExecutor, target core.ManagedWorktreeTarget, path string, purpose string) error {
	switch target.(type) {
	case core.ManagedWorktreeTargetLocal:
		if err := os.MkdirAll(path, 0o777); err != nil {
			return fmt.Errorf("%s: %w", purpose, err)
		}
		return nil
	case core.ManagedWorktreeTargetSsh:
		command := ManagedTargetCommand(core.SshTrafficClassControl, target, "mkdir", []string{"-p", path}).
			WithPurpose(purpose)
		_, err := ExecuteChecked(executor, command)
		return err
	}
	return fmt.Errorf("unknown managed target %T", target)
}

func RenameOnManagedTarget(executor core.CommandExecutor, target core.ManagedWorktreeTarget, from, to string, purpose string) error {
	switch target.(type) {
	case core.ManagedWorktreeTargetLocal:
		if err := os.Rename(from, to); err != nil {
			return fmt.Errorf("%s: %w", purpose, err)
		}
		return nil
	case core.ManagedWorktreeTargetSsh:
		command := ManagedTargetCommand(core.SshTrafficClassControl, target, "mv", []string{"--", from, to}).
			WithPurpose(purpose)
		_, err := ExecuteChecked(executor, command)
		return err
	}
	return fmt.Errorf("unknown managed target %T", target)
}

func CopyFileOnManagedTarget(executor core.CommandExecutor, target core.ManagedWorktreeTarget, from, to string, purpose string) error {
	switch target.(type) {
	case core.ManagedWorktreeTargetLocal:
		if err := copyLocalManagedFile(from, to); err != nil {
			return fmt.Errorf("%s: %w", purpose, err)
		}
		return nil
	case core.ManagedWorktreeTargetSsh:
		command := ManagedTargetCommand(core.SshTrafficClassControl, target, "cp", []string{"--", from, to}).
			WithPurpose(purpose)
		_, err := ExecuteChecked(executor, command)
		return err
	}
	return fmt.Errorf("unknown managed target %T", target)
}

func copyLocalManagedFile(from, to string) error {
	source, err := os.Open(from)
	if err != nil {
		return err
	}
	defer source.Close() //nolint:errcheck // read-only handle
	info, err := source.Stat()
	if err != nil {
		return err
	}
	mode := info.Mode().Perm()
	if mode == 0 {
		mode = 0o666
	}
	destination, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(destination, source); err != nil {
		destination.Close() //nolint:errcheck // already failing; the copy error is reported
		return err
	}
	return destination.Close()
}

// RemoveTreeOnManagedTarget removes path and reports whether it existed.
func RemoveTreeOnManagedTarget(executor core.CommandExecutor, target core.ManagedWorktreeTarget, path string, purpose string) (bool, error) {
	switch target.(type) {
	case core.ManagedWorktreeTargetLocal:
		info, err := os.Lstat(path)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return false, nil
		case err != nil:
			return false, fmt.Errorf("%s: %w", purpose, err)
		}
		if runtime.GOOS == "windows" {
			if err := removeLocalWindowsTree(path); err != nil {
				return false, fmt.Errorf("%s: %w", purpose, err)
			}
			return true, nil
		}
		if !info.IsDir() || info.Mode()&fs.ModeSymlink != 0 {
			if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return false, fmt.Errorf("%s: %w", purpose, err)
			}
			return true, nil
		}
		if err := core.RemoveOwnedDirAllChecked(path); err != nil {
			return false, fmt.Errorf("%s: %w", purpose, err)
		}
		return true, nil
	case core.ManagedWorktreeTargetSsh:
		exists, err := PathExistsOnManagedTarget(executor, target, path)
		if err != nil || !exists {
			return false, err
		}
		command := ManagedTargetCommand(core.SshTrafficClassControl, target, "sh",
			[]string{"-c", removeManagedWorktreeCheckoutRemoveClone, "mj-remove-clone", path}).
			WithPurpose(purpose)
		if _, err := ExecuteChecked(executor, command); err != nil {
			return false, err
		}
		return true, nil
	}
	return false, fmt.Errorf("unknown managed target %T", target)
}

func RemoveEmptyDirectoriesOnManagedTarget(executor core.CommandExecutor, target core.ManagedWorktreeTarget, paths ...string) error {
	switch target.(type) {
	case core.ManagedWorktreeTargetLocal:
		for _, directory := range paths {
			if err := removeDirectoryIfEmpty(directory); err != nil {
				return err
			}
		}
		return nil
	case core.ManagedWorktreeTargetSsh:
		command := ManagedTargetCommand(core.SshTrafficClassControl, target, "rmdir",
			append([]string{"--"}, paths...)).
			WithPurpose("remove empty managed worktree directories")
		// A directory that still holds something fails `rmdir`, which is the
		// answer; only a command that cannot run is an error.
		_, err := executor.Execute(&command)
		return err
	}
	return fmt.Errorf("unknown managed target %T", target)
}

// The callers own these stopped trees. Skip directory links and make only
// directories owned by the cleanup account writable so their children unlink.
const makeOwnedTreeWritableScript = `
make_owned_tree_writable() {
    owner=$(id -u) || return
    for tree do
        if [ -d "$tree" ] && [ ! -L "$tree" ]; then
            find -P "$tree" -type d -user "$owner" ! -perm -0200 -exec chmod -- u+w {} + || return
        fi
    done
}
`

const removeManagedWorktreeCheckoutRemoveClone = makeOwnedTreeWritableScript + `
make_owned_tree_writable "$1" && exec rm -rf -- "$1"
`

// removeDirectoryIfEmpty is Rust's `std::fs::remove_dir`, which leaves a
// missing directory and a directory with something in it alone, and refuses
// anything that is not a directory (`os.Remove` would delete a file).
func removeDirectoryIfEmpty(directory string) error {
	info, err := os.Lstat(directory)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return &os.PathError{Op: "remove", Path: directory, Err: errNotADirectory}
	}
	if err := os.Remove(directory); err != nil && !errors.Is(err, os.ErrNotExist) && !isDirectoryNotEmpty(err) {
		return err
	}
	return nil
}

var errNotADirectory = errors.New("not a directory")
