package controller

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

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
	entries=$(ls -A -- "$1") || exit 1
	printf '%s\n' "$entries" | LC_ALL=C grep -v '^\` + projectStagingPrefix + `' | LC_ALL=C grep -q . && exit 10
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
rm -rf -- "$1"/` + projectStagingPrefix + `*`

// projectFolder is a folder on the machine of a bare target that a new
// repository is cloned into.
type projectFolder struct {
	path string
	// staging is the folder the clone is made in, or empty on a Windows SSH
	// host, where Git clones straight into path.
	staging string
	// ssh is nil for this computer.
	ssh      *core.SshTarget
	git      *workerstaging.ProjectGit
	executor core.CommandExecutor
	// remote is the repository as an SSH host's own Git can reach it.
	remote string
}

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
		defer folder.discardStaging()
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
		if err := folder.findRemote(name, request.UseExisting); err != nil {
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
	folder := &projectFolder{path: path, executor: executor}
	absolute := filepath.IsAbs(path)
	if template, remote := target.(core.TargetTemplateSshBare); remote {
		ssh := core.SshTargetFromSshConnection(&template.SSH)
		folder.ssh = &ssh
		folder.git = workerstaging.NewProjectGit(executor, &ssh)
		absolute = core.ValidateBareProjectPath(ssh.Os, path) == nil
	}
	// A drive path is absolute on a Windows machine alone.
	if !absolute {
		return nil, core.RefusalPreconditionf("Enter an absolute path or a path starting with ~/.")
	}
	filled, err := workerstaging.WithPreparedProject(executor, target, folder.prepare)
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
	if f.ssh.Os == core.SshHostOsWindows {
		// The Windows helper tells a missing folder from an existing one, not
		// an empty one from a filled one, so any existing folder is refused.
		err := f.git.Validate(f.path)
		if errors.Is(err, workerstaging.ErrWindowsProjectHelperNotPublished) {
			return false, err
		}
		refusal, refused := core.RefusalOf(err)
		if err != nil && !refused {
			return false, err
		}
		return !refused || refusal.Kind() != core.RefusalKindUnusable, nil
	}
	output, err := f.hostScript(prepareFolderScript, "prepare new project folder", f.path)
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

// findRemote asks the SSH host's own Git whether it can sign in to GitHub for
// repository (`owner/name`), over HTTPS or with an SSH key, and keeps the URL
// that works. A repository that is still to be created answers "not found" to
// a login GitHub knows, and asks for one otherwise.
func (f *projectFolder) findRemote(repository string, exists bool) error {
	for _, remote := range []string{"https://github.com/" + repository + ".git", "git@github.com:" + repository + ".git"} {
		output, err := f.hostGit([]string{"ls-remote", "--", remote, "HEAD"}, "check GitHub access of the project machine")
		if err != nil {
			return core.RefusalPreconditionf("Could not check %s: %s", f.path, err).Wrap(err)
		}
		signedIn := strings.Contains(strings.ToLower(core.LossyUTF8(output.Stderr)), "repository not found")
		if output.Status == 0 || (!exists && signedIn) {
			f.remote = remote
			return nil
		}
	}
	return core.RefusalPreconditionf("Git on the project machine has no GitHub login that can reach %s. Set up an SSH key or a credential helper for GitHub there, then retry.", repository)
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
		return f.removeLocalStaging()
	}
	clone := f.path
	if f.staging != "" {
		clone = f.staging + "/project"
	}
	output, err := f.hostGit([]string{"clone", "--", f.remote, clone}, "clone new GitHub repository")
	if err != nil {
		return err
	}
	if output.Status != 0 {
		// Git can repeat a credential in what it prints, so only the status
		// is kept.
		return fmt.Errorf("git clone exited with status %d", output.Status)
	}
	if f.staging == "" {
		return nil
	}
	_, err = f.hostScript(adoptCloneScript, "finish new project folder", f.path, f.staging)
	return err
}

// removeLocalStaging also removes what earlier attempts were cut off in.
func (f *projectFolder) removeLocalStaging() error {
	entries, err := os.ReadDir(f.path)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), projectStagingPrefix) {
			if err := os.RemoveAll(filepath.Join(f.path, entry.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

// discardStaging removes what an attempt that did not finish left behind.
func (f *projectFolder) discardStaging() {
	if f.staging == "" {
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

// hostScript runs script on a POSIX SSH host. The output is also returned
// with the error for a failed status.
func (f *projectFolder) hostScript(script, purpose string, args ...string) (core.CommandOutput, error) {
	command := core.SSHValidationCommand(f.ssh, append([]string{"sh", "-c", script, "mj"}, args...), purpose)
	output, err := f.executor.Execute(&command)
	if err == nil && output.Status != 0 {
		err = fmt.Errorf("status %d: %s", output.Status, strings.TrimSpace(core.LossyUTF8(output.Stderr)))
	}
	return output, err
}

// hostGit runs Git on the SSH host with that host's own configuration, and
// never waits for someone to sign in there.
func (f *projectFolder) hostGit(args []string, purpose string) (core.CommandOutput, error) {
	command := core.NewCommandSpec("git", args).WithPurpose(purpose)
	command.Env["GIT_TERMINAL_PROMPT"] = "0"
	command.Env["GCM_INTERACTIVE"] = "never"
	command.Env["LC_ALL"] = "C"
	return f.git.Executor().Execute(&command)
}
