package controller

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	pathpkg "path"
	"path/filepath"
	"strings"
	"sync"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// projectStagingPrefix names the folder, inside the project folder, that a
// clone is made in. A clone that is cut off leaves nothing else behind, and a
// later attempt takes a project folder that holds only these as empty.
const projectStagingPrefix = ".mj-new-project-"

// folderFilledStatus is prepareFolderScript's answer for a folder that
// already holds something.
const folderFilledStatus = 10

// prepareFolderScript creates the folder in $1 unless it is there, and prints
// the staging folder it made inside.
const prepareFolderScript = `if [ -d "$1" ]; then
	entries=$(LC_ALL=C find "$1"/. -mindepth 1 -maxdepth 1 ! -name '` + projectStagingPrefix + `*' -print) || exit 1
	[ -z "$entries" ] || exit 10
elif [ -e "$1" ]; then
	exit 10
else
	mkdir -p -- "$1" || exit 1
fi
mktemp -d "$1/` + projectStagingPrefix + `XXXXXX" || exit 1`

// adoptCloneScript moves the clone in the staging folder $2 up into $1.
const adoptCloneScript = `for entry in "$2"/project/* "$2"/project/.[!.]* "$2"/project/..?*; do
	[ -e "$entry" ] || [ -L "$entry" ] || continue
	mv -- "$entry" "$1"/ || exit 1
done
rm -rf -- "$1"/` + projectStagingPrefix + `* || :`

// projectFolder is a folder on the machine of a bare target that a new
// repository is cloned into.
type projectFolder struct {
	path string
	// use is this folder's key in projectFoldersInUse.
	use string
	// staging is the folder the clone is made in, or empty on a Windows SSH
	// host, where Git clones straight into path.
	staging string
	// ssh is nil for this computer.
	ssh      *core.SshTarget
	git      *workerstaging.ProjectGit
	executor core.CommandExecutor
	// remotes are the URLs to clone from on an SSH host, starting with one its
	// own Git signs in to GitHub with.
	remotes []string
	// unanswered says that a command on the SSH host was cut off, so it can
	// still be writing to staging.
	unanswered bool
}

// projectFoldersInUse are the folders a creation is working in, by target and
// path. A creation outlives the client that asked for it, so a second request
// for its folder can arrive while it runs.
var projectFoldersInUse sync.Map

// CreateProjectRepository creates the GitHub repository request names, or
// finds it when request says it exists, and clones it into the requested
// folder. It answers the repository as `owner/name` and the resolved folder.
//
// Nothing here can take a created repository back, so whatever can be found
// out or prepared beforehand is: the folder, and the machine's own access to
// GitHub. A failure after the creation carries core.GithubRepositoryExistsCode,
// so the caller can go on from there.
func (c *Controller) CreateProjectRepository(request core.CreateProjectRequest, executor core.CommandExecutor) (core.CreatedProject, error) {
	repository := strings.TrimSpace(request.Repository)
	if err := core.ValidateNewRepository(repository); err != nil {
		return core.CreatedProject{}, err
	}
	var folder *projectFolder
	if request.TargetID != "" || request.Directory != "" {
		if request.TargetID == "" || request.Directory == "" {
			return core.CreatedProject{}, core.RefusalPreconditionf("Name both the target and the project directory, or neither.")
		}
		prepared, err := c.newProjectFolder(request.TargetID, strings.TrimSpace(request.Directory), executor)
		if err != nil {
			return core.CreatedProject{}, err
		}
		folder = prepared
		defer folder.release()
	}
	name := repository
	var err error
	if request.UseExisting {
		if name, err = mjimport.FindGithubRepository(repository, executor); err != nil {
			return core.CreatedProject{}, err
		}
	}
	if folder != nil && folder.ssh != nil {
		if !strings.Contains(name, "/") {
			owner, err := mjimport.GithubLogin(repository, executor)
			if err != nil {
				return core.CreatedProject{}, err
			}
			name = owner + "/" + name
		}
		if err := folder.findRemotes(name, request.UseExisting); err != nil {
			return core.CreatedProject{}, err
		}
	}
	if !request.UseExisting {
		if name, err = mjimport.CreateGithubRepository(name, request.Public, executor); err != nil {
			return core.CreatedProject{}, err
		}
	}
	created := core.CreatedProject{Repository: name}
	if folder == nil {
		return created, nil
	}
	if err := folder.clone(name); err != nil {
		return core.CreatedProject{}, core.RefusalPreconditionf(
			"%s is on GitHub, but it could not be cloned into %s. Check the network connection and the free space there, then use the existing repository.", name, folder.path,
		).WithCode(core.GithubRepositoryExistsCode).Wrap(err)
	}
	created.Directory = &folder.path
	return created, nil
}

// newProjectFolder resolves directory on the target's machine and prepares it
// for a clone. It refuses one that already holds something, and a machine that
// cannot clone.
func (c *Controller) newProjectFolder(targetID, directory string, executor core.CommandExecutor) (*projectFolder, error) {
	target, ok := c.Config.Targets[targetID]
	if !ok {
		return nil, core.RefusalPreconditionf("Target %s is no longer configured.", core.RustDebugString(targetID))
	}
	if !core.IsBareProjectTarget(target) {
		return nil, core.RefusalPreconditionf("Target %s clones the repository itself and takes no project directory.", core.RustDebugString(targetID))
	}
	if err := core.ValidateAbsoluteInput(directory); err != nil {
		return nil, core.RefusalPrecondition(err.Error())
	}
	path, err := c.ResolveInputPath(targetID, directory, executor)
	if err != nil {
		return nil, core.RefusalPreconditionf("Could not check %s: %s", directory, err).Wrap(err)
	}
	folder := &projectFolder{path: filepath.Clean(path), executor: executor}
	absolute := filepath.IsAbs(path)
	if template, remote := target.(core.TargetTemplateSshBare); remote {
		ssh := core.SshTargetFromSshConnection(&template.SSH)
		folder.ssh = &ssh
		folder.git = workerstaging.NewProjectGit(executor, &ssh)
		absolute = core.ValidateBareProjectPath(ssh.Os, path) == nil
		folder.path = path
		if ssh.Os != core.SshHostOsWindows {
			folder.path = pathpkg.Clean(path)
		}
	}
	// A drive path is absolute on a Windows machine alone.
	if !absolute {
		return nil, core.RefusalPreconditionf("Enter an absolute path or a path starting with ~/.")
	}
	path = folder.path
	folder.use = targetID + "\x00" + path
	if _, used := projectFoldersInUse.LoadOrStore(folder.use, struct{}{}); used {
		return nil, core.RefusalPreconditionf("A project is already being created in %s. Wait for it to finish, then use that folder as it is.", path)
	}
	filled, err := workerstaging.WithPreparedProject(executor, target, folder.prepare)
	if err != nil || filled {
		folder.release()
	}
	if err != nil {
		return nil, core.RefusalPreconditionf("Could not check %s: %s", path, err).Wrap(err)
	}
	if filled {
		return nil, core.RefusalPreconditionf("%s already has something in it. Choose a folder that does not exist yet, or use that one as it is without creating a repository.", path)
	}
	return folder, nil
}

// prepare makes the folder ready for a clone, or answers that it already
// holds something.
func (f *projectFolder) prepare() (filled bool, err error) {
	if f.ssh == nil {
		if err := os.MkdirAll(f.path, 0o755); err != nil {
			return false, err
		}
		entries, err := os.ReadDir(f.path)
		if err != nil {
			return false, err
		}
		for _, entry := range entries {
			if !strings.HasPrefix(entry.Name(), projectStagingPrefix) {
				return true, nil
			}
		}
		f.staging, err = os.MkdirTemp(f.path, projectStagingPrefix)
		return false, err
	}
	// Git answers on both kinds of host, and shows that the machine can be
	// reached and can clone.
	output, err := f.hostGit([]string{"--version"}, "check Git on the project machine", "")
	if err != nil {
		return false, err
	}
	if output.Status != 0 {
		// Git can repeat a credential in what it prints, so only the status
		// is kept.
		return false, fmt.Errorf("git --version exited with status %d", output.Status)
	}
	if f.ssh.Os == core.SshHostOsWindows {
		// The Windows helper tells a missing folder from an existing one, not
		// an empty one from a filled one, so any existing folder is refused:
		// one without a HEAD, and one Git refuses as no checkout.
		err := f.git.Validate(f.path)
		if errors.As(err, new(core.RepositoryUnavailableDirectory)) {
			return false, nil
		}
		var plain core.ProjectWithoutGitHeadError
		if _, refused := core.RefusalOf(err); err == nil || refused || errors.As(err, &plain) {
			return true, nil
		}
		return false, err
	}
	output, err = f.hostScript(prepareFolderScript, "prepare new project folder", f.path)
	switch {
	case output.Status == folderFilledStatus:
		return true, nil
	case err != nil:
		return false, err
	}
	lines := strings.Split(strings.TrimSpace(core.LossyUTF8(output.Stdout)), "\n")
	f.staging = lines[len(lines)-1]
	if !strings.HasPrefix(f.staging, strings.TrimRight(f.path, "/")+"/"+projectStagingPrefix) {
		return false, errors.New("the machine did not name the folder it prepared")
	}
	return false, nil
}

// findRemotes asks the SSH host's own Git whether it can sign in to GitHub for
// repository (`owner/name`), over HTTPS or with an SSH key. It stops at the
// first URL that works, since a machine can be cut off from the other; that one
// is tried only if the clone fails. A repository that is still to be created
// answers "not found" to any login GitHub knows; whether that login may read it
// shows in the clone.
func (f *projectFolder) findRemotes(repository string, exists bool) error {
	remotes := []string{"https://github.com/" + repository + ".git", "git@github.com:" + repository + ".git"}
	for index, remote := range remotes {
		output, err := f.hostGit([]string{"ls-remote", "--", remote, "HEAD"}, "check GitHub access of the project machine", "")
		if err != nil {
			return core.RefusalPreconditionf("Could not check %s: %s", f.path, err).Wrap(err)
		}
		signedIn := strings.Contains(strings.ToLower(core.LossyUTF8(output.Stderr)), "repository not found")
		if output.Status == 0 || (!exists && signedIn) {
			f.remotes = remotes[index:]
			return nil
		}
	}
	return core.RefusalPreconditionf("Git on the project machine could not sign in to GitHub for %s. Check that machine's network connection, and set up an SSH key or a credential helper for GitHub there, then retry.", repository)
}

func (f *projectFolder) clone(repository string) error {
	if f.ssh == nil {
		clone := filepath.Join(f.staging, "project")
		if err := mjimport.CloneGithubRepository(repository, clone, f.executor); err != nil {
			return err
		}
		entries, err := os.ReadDir(clone)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if err := os.Rename(filepath.Join(clone, entry.Name()), filepath.Join(f.path, entry.Name())); err != nil {
				return err
			}
		}
		f.removeLocalStaging()
		return nil
	}
	clone := f.path
	if f.staging != "" {
		clone = f.staging + "/project"
	}
	var failed error
	for _, remote := range f.remotes {
		output, err := f.hostGit([]string{"clone", "--", remote, clone}, "clone new GitHub repository", clone)
		if err != nil {
			return err
		}
		if output.Status == 0 {
			failed = nil
			break
		}
		// Git can repeat a credential in what it prints, so only the status
		// is kept.
		failed = fmt.Errorf("git clone exited with status %d", output.Status)
	}
	if failed != nil {
		return failed
	}
	if f.staging == "" {
		return nil
	}
	_, err := f.hostScript(adoptCloneScript, "finish new project folder", f.path, f.staging)
	return err
}

// removeLocalStaging also removes what earlier attempts were cut off in. The
// clone is in place by then, so a folder that stays does not undo it.
func (f *projectFolder) removeLocalStaging() {
	entries, err := os.ReadDir(f.path)
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), projectStagingPrefix) {
			err = errors.Join(err, os.RemoveAll(filepath.Join(f.path, entry.Name())))
		}
	}
	if err != nil {
		slog.Warn("unfinished clone left in the project folder", "path", f.path, "error", err)
	}
}

// release gives the folder back, without what an unfinished attempt left in it.
func (f *projectFolder) release() {
	defer projectFoldersInUse.Delete(f.use)
	// Nothing is deleted under a command that may still be writing; the next
	// attempt ignores the staging folder and removes it when it is done.
	if f.staging == "" || f.unanswered {
		return
	}
	var err error
	if f.ssh == nil {
		err = os.RemoveAll(f.staging)
	} else {
		command := core.SSHValidationCommand(f.ssh, []string{"rm", "-rf", "--", f.staging}, "remove unfinished clone")
		_, err = f.executor.ExecuteCleanup(&command)
	}
	if err != nil {
		slog.Warn("unfinished clone left in the project folder; the next attempt ignores it", "path", f.staging, "error", err)
	}
}

// sshLostStatus is what ssh exits with when the connection fails, which says
// nothing about the command on the host.
const sshLostStatus = 255

// hostScript runs script on a POSIX SSH host. The output is also returned
// with the error for a failed status.
func (f *projectFolder) hostScript(script, purpose string, args ...string) (core.CommandOutput, error) {
	command := core.SSHValidationCommand(f.ssh, append([]string{"sh", "-c", script, "mj"}, args...), purpose)
	output, err := f.executor.Execute(&command)
	f.unanswered = f.unanswered || err != nil || output.Status == sshLostStatus
	if err == nil && output.Status != 0 {
		err = fmt.Errorf("status %d: %s", output.Status, strings.TrimSpace(core.LossyUTF8(output.Stderr)))
	}
	return output, err
}

// hostGit runs Git on the SSH host with that host's own configuration, and
// never waits for someone to sign in there. writes is the one folder the
// command writes, or empty for one that writes nothing.
func (f *projectFolder) hostGit(args []string, purpose, writes string) (core.CommandOutput, error) {
	command := core.NewCommandSpec("git", args).WithPurpose(purpose).WithWritesPath(writes)
	command.Env["GIT_TERMINAL_PROMPT"] = "0"
	command.Env["GCM_INTERACTIVE"] = "never"
	command.Env["LC_ALL"] = "C"
	command.SensitiveOutput = true
	output, err := f.git.Executor().Execute(&command)
	f.unanswered = f.unanswered || err != nil || output.Status == sshLostStatus
	return output, err
}
