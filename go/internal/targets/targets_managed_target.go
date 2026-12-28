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
	"path/filepath"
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

// ManagedTargetCommand runs program on the machine that holds a managed
// worktree. On another machine it answers in English, so that a full disk is
// recognised; the only programs run this way are Git and file commands.
func ManagedTargetCommand(class core.SshTrafficClass, target core.ManagedWorktreeTarget, program string, args []string) core.CommandSpec {
	args = append([]string(nil), args...)
	ssh := ManagedTargetSSH(target)
	if ssh == nil {
		return core.NewCommandSpec(program, args)
	}
	return sshCommandInEnglish(class, ssh, append([]string{program}, args...))
}

// sshCommandInEnglish runs args on ssh in English (core.InEnglish). A Windows
// host has no `env`, so it gets args as they are.
func sshCommandInEnglish(class core.SshTrafficClass, ssh *core.SshTarget, args []string) core.CommandSpec {
	if !ssh.Os.IsWindows() {
		args = core.InEnglish(args)
	}
	return core.SSHCommand(class, ssh, args)
}

// WritesPathOnManagedTarget is command, which writes only path on target, with
// that stated for an SSH host (core.CommandSpec.WithWritesPath). A path of this
// machine can be a Windows one, which the storage owner does not read.
func WritesPathOnManagedTarget(command core.CommandSpec, target core.ManagedWorktreeTarget, path string) core.CommandSpec {
	if ManagedTargetSSH(target) == nil {
		return command
	}
	return command.WithWritesPath(path)
}

// ManagedGithubCommand authenticates one HTTPS operation in the source
// checkout. Local Git can receive a private environment variable directly.
// SSH carries the token on stdin, outside the remote command line.
func ManagedGithubCommand(executor core.CommandExecutor, class core.SshTrafficClass, target core.ManagedWorktreeTarget, directory string, args []string, token string) (core.CommandSpec, error) {
	gitArgs := append([]string{"-C", directory, "-c", core.GitRefLockWaitConfig}, args...)
	if ssh := ManagedTargetSSH(target); ssh != nil {
		wrapped, input := cloneWithGithubToken(append([]string{"git"}, gitArgs...), token)
		return sshCommandInEnglish(class, ssh, wrapped).WithSensitiveStdin(input), nil
	}
	command := core.NewCommandSpec("git", append(core.GithubTokenCredentialConfig(), gitArgs...))
	if err := core.UnattendedNetworkGit(&command, executor); err != nil {
		return core.CommandSpec{}, err
	}
	return command.WithSensitiveEnv("GH_TOKEN", []byte(token)), nil
}

func PathExistsOnManagedTarget(executor core.CommandExecutor, target core.ManagedWorktreeTarget, path string) (bool, error) {
	return pathExistsOnManagedTarget(executor, target, path, false)
}

// PathEntryExistsOnManagedTarget reports whether the directory entry exists,
// including when it is a dangling symbolic link.
func PathEntryExistsOnManagedTarget(executor core.CommandExecutor, target core.ManagedWorktreeTarget, path string) (bool, error) {
	return pathExistsOnManagedTarget(executor, target, path, true)
}

func pathExistsOnManagedTarget(executor core.CommandExecutor, target core.ManagedWorktreeTarget, path string, entry bool) (bool, error) {
	if isLocalManagedTarget(target) {
		stat := os.Stat
		if entry {
			stat = os.Lstat
		}
		_, err := stat(path)
		switch {
		case err == nil:
			return true, nil
		case errors.Is(err, fs.ErrNotExist):
			return false, nil
		}
		return false, fmt.Errorf("check managed project path %s: %w", path, err)
	}
	test := `[ -e "$1" ]`
	if entry {
		test = `[ -e "$1" ] || [ -L "$1" ]`
	}
	command := ManagedTargetCommand(core.SshTrafficClassControl, target, "sh",
		[]string{"-c", failWhenHiddenScript + test, "mj-path-exists", path}).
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

// RegularFileOnManagedTarget is whether path on target is a regular file,
// following symbolic links: stat(2) and S_ISREG, which Git asks of a
// repository candidate. A path stat cannot reach is none, as for Git and
// `test -f`.
func RegularFileOnManagedTarget(executor core.CommandExecutor, target core.ManagedWorktreeTarget, path string) (bool, error) {
	if isLocalManagedTarget(target) {
		info, err := os.Stat(path)
		return err == nil && info.Mode().IsRegular(), nil
	}
	command := ManagedTargetCommand(core.SshTrafficClassControl, target, "test", []string{"-f", path}).
		WithPurpose("check managed worktree file")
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
	return false, fmt.Errorf("check managed worktree file failed with status %d: %s", output.Status, strings.TrimSpace(lossyText(output.Stderr)))
}

// failWhenHiddenScript exits with status 2 when nothing can be found at $1 for
// any reason but that nothing is there. The shell's own tests are false both for
// a missing path and for one below a directory that this user cannot search
// (#2549). ls answers with status 0 when the path appears in between, and its
// output is then a name that can end like one of the messages.
const failWhenHiddenScript = `if [ ! -e "$1" ] && [ ! -L "$1" ]; then
	problem=$(LC_ALL=C ls -d -- "$1" 2>&1)
	case $?$problem in
	0*)
		printf '%s appeared while it was being checked\n' "$1" >&2
		exit 2
		;;
	*': No such file or directory' | *': Not a directory') ;;
	*)
		printf '%s\n' "$problem" >&2
		exit 2
		;;
	esac
fi
`

// ListPathOnManagedTarget is the names in the directory at path, the path
// itself when something else is there, such as a file or a link, or nothing when
// nothing is there. It fails when that cannot be read.
func ListPathOnManagedTarget(executor core.CommandExecutor, target core.ManagedWorktreeTarget, path string, purpose string) ([]string, error) {
	var names []string
	if isLocalManagedTarget(target) {
		info, err := os.Lstat(path)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return nil, nil
		case err != nil:
			return nil, fmt.Errorf("%s: %w", purpose, err)
		case !info.IsDir():
			return []string{path}, nil
		}
		entries, err := os.ReadDir(path)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", purpose, err)
		}
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		return names, nil
	}
	output, err := ExecuteChecked(executor, ManagedTargetCommand(core.SshTrafficClassControl, target, "sh",
		[]string{"-c", listPathScript, "mj-list-path", path}).WithPurpose(purpose))
	if err != nil {
		return nil, err
	}
	for name := range strings.SplitAfterSeq(string(output.Stdout), "\x00") {
		if name, ended := strings.CutSuffix(name, "\x00"); ended {
			names = append(names, name)
		}
	}
	return names, nil
}

// A name can hold a newline, so each one ends with a NUL. find reads the names
// as they are, whatever ls would print (#2613, #2697).
const listPathScript = failWhenHiddenScript + `if [ -L "$1" ]; then
	printf '%s\0' "$1"
elif [ -d "$1" ]; then
	CDPATH= cd -P -- "$1" || exit
	exec find . -mindepth 1 -maxdepth 1 -exec sh -c 'for path do printf "%s\0" "${path#./}"; done' sh {} +
elif [ -e "$1" ]; then
	printf '%s\0' "$1"
fi`

// ReadWorktreeGitDirsOnManagedTarget is core.ReadLocalWorktreeGitDirs for the
// repository on target whose common Git directory is common.
func ReadWorktreeGitDirsOnManagedTarget(executor core.CommandExecutor, target core.ManagedWorktreeTarget, common string, purpose string) ([]core.WorktreeGitDir, error) {
	if isLocalManagedTarget(target) {
		dirs, err := core.ReadLocalWorktreeGitDirs(common)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", purpose, err)
		}
		return dirs, nil
	}
	arguments := []string{"-c", worktreeGitDirsScript, "mj-worktree-git-dirs", common}
	for _, name := range core.WorktreeStateMarkers {
		arguments = append(arguments, "m:"+name)
	}
	for _, name := range core.WorktreeStateFiles {
		arguments = append(arguments, "f:"+name)
	}
	output, err := ExecuteChecked(executor, ManagedTargetCommand(core.SshTrafficClassControl, target, "sh", arguments).
		WithPurpose(purpose))
	if err != nil {
		return nil, err
	}
	malformed := fmt.Errorf("%s: a file in a worktree's Git directory holds a NUL byte", purpose)
	fields := strings.Split(string(output.Stdout), "\x00")
	if fields[len(fields)-1] != "" {
		return nil, malformed
	}
	fields = fields[:len(fields)-1]
	var dirs []core.WorktreeGitDir
	for index := 0; index < len(fields); index++ {
		field := fields[index]
		if field == "D" && index+1 < len(fields) {
			index++
			dir := core.WorktreeGitDir{Path: common, Files: map[string][]byte{}}
			if name := fields[index]; name != "" {
				dir.Path, dir.Linked = core.Join(core.Join(common, "worktrees"), name), true
			}
			dirs = append(dirs, dir)
			continue
		}
		if len(dirs) == 0 {
			return nil, malformed
		}
		dir := &dirs[len(dirs)-1]
		if name, ok := strings.CutPrefix(field, "m:"); ok {
			dir.Files[name] = nil
		} else if name, ok := strings.CutPrefix(field, "f:"); ok && index+1 < len(fields) {
			index++
			if name == "gitdir" {
				dir.GitDirFile = []byte(fields[index])
			} else {
				dir.Files[name] = []byte(fields[index])
			}
		} else {
			return nil, malformed
		}
	}
	return dirs, nil
}

// Every field ends with a NUL. A Git directory starts with D and its name in
// $1/worktrees, empty for $1 itself. Each name after $1 is m: or f: and a
// file's path in the Git directory; it is printed when the file is there,
// followed by the file's content for f:. Only a gitdir file names its
// checkout, and the main worktree has none.
//
// Git removes and creates these files as operations start and end, and a
// whole registration with its worktree, so nothing is looked at before it is
// read: each read decides from its own error whether the path is missing.
const worktreeGitDirsScript = `# $1 is what a failed LC_ALL=C ls or cat printed. Only a missing path is
# not an error.
missing() {
	case $1 in
	*': No such file or directory' | *': Not a directory') return 0 ;;
	esac
	printf '%s\n' "$1" >&2
	exit 2
}
state() {
	git_dir=$1
	shift
	for entry do
		path=$git_dir/${entry#?:}
		case $entry in
		m:*)
			if problem=$(LC_ALL=C ls -dL -- "$path" 2>&1); then
				printf '%s\0' "$entry"
			else
				missing "$problem"
			fi
			;;
		f:*)
			if content=$(LC_ALL=C cat -- "$path" 2>&1 && printf x); then
				printf '%s\0%s\0' "$entry" "${content%x}"
			else
				missing "$content"
			fi
			;;
		esac
	done
}
common=$1
shift
printf 'D\0\0'
state "$common" "$@"
registrations=$common/worktrees
# A pattern matches nothing in a folder that cannot be read, so the folder is
# listed once first. A pattern that matches nothing stays as it is and names
# a registration with no gitdir file, which is not a worktree.
if problem=$(LC_ALL=C ls -A -- "$registrations/" 2>&1 >/dev/null); then
	for registration in "$registrations"/* "$registrations"/.*; do
		case ${registration##*/} in
		. | ..) continue ;;
		esac
		printf 'D\0%s\0' "${registration##*/}"
		state "$registration" "$@" f:gitdir
	done
else
	missing "$problem"
fi`

// GitDirsOnManagedTarget is every Git directory at or below root, relative to
// root, which can be absent. Git reads HEAD as a file, so a directory that holds
// a directory of that name is not one. It follows no links, and fails when any
// directory below root cannot be read.
func GitDirsOnManagedTarget(executor core.CommandExecutor, target core.ManagedWorktreeTarget, root string, purpose string) ([]string, error) {
	var found []string
	if isLocalManagedTarget(target) {
		// The system resolves root as the shell's `cd -P` does: a link before a
		// `..` is followed first, and so is a link that a separator ends. Lexical
		// cleaning would name a different directory (#2699).
		info, err := os.Lstat(root)
		if errors.Is(err, fs.ErrNotExist) || err == nil && !info.IsDir() {
			return nil, nil
		}
		if err == nil {
			root, err = core.Canonicalize(root)
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", purpose, err)
		}
		err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			// A directory that cannot be searched can still be listed.
			if _, err := entry.Info(); err != nil {
				return err
			}
			if path == root || entry.IsDir() || entry.Name() != "HEAD" {
				return nil
			}
			directory := filepath.Dir(path)
			isDir := func(name string) bool {
				info, err := os.Stat(filepath.Join(directory, name))
				return err == nil && info.IsDir()
			}
			if !isDir("objects") || !isDir("refs") && !isDir("reftable") {
				return nil
			}
			relative, err := filepath.Rel(root, directory)
			found = append(found, relative)
			return err
		})
		if err != nil {
			return nil, fmt.Errorf("%s: %w", purpose, err)
		}
		return found, nil
	}
	output, err := ExecuteChecked(executor, ManagedTargetCommand(core.SshTrafficClassControl, target, "sh",
		[]string{"-c", gitDirsScript, "mj-git-dirs", root}).WithPurpose(purpose))
	if err != nil {
		return nil, err
	}
	for directory := range strings.SplitAfterSeq(string(output.Stdout), "\x00") {
		if directory, ended := strings.CutSuffix(directory, "\x00"); ended {
			found = append(found, strings.TrimPrefix(directory, "./"))
		}
	}
	return found, nil
}

// A name can hold a newline, so each one ends with a NUL.
const gitDirsScript = failWhenHiddenScript + `if [ -L "$1" ] || [ ! -d "$1" ]; then exit 0; fi
CDPATH= cd -P -- "$1" || exit
exec find . \( -type d -o -name HEAD \) -exec sh -c 'for path do
	if [ -d "$path" ] && [ ! -L "$path" ]; then
		[ -x "$path" ] && continue
		printf "%s: this directory cannot be searched\n" "$path" >&2
		exit 1
	fi
	directory=${path%/HEAD}
	if [ -d "$directory/objects" ] && { [ -d "$directory/refs" ] || [ -d "$directory/reftable" ]; }; then
		printf "%s\\0" "$directory"
	fi
done' sh {} +`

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
			WithPurpose(purpose).WithWritesPath(to)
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
			if err := RemoveWindowsTree(path, executor.CancellationRequested); err != nil {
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
