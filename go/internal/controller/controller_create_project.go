package controller

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// hostFolderFilledScript succeeds when its argument names a file, or a folder
// with something in it.
const hostFolderFilledScript = `test -n "$(ls -A -- "$1" 2>/dev/null)"`

// projectFolder is a folder on the machine of a bare target that a new
// repository is cloned into.
type projectFolder struct {
	path string
	// ssh is nil for this computer.
	ssh      *core.SshTarget
	git      *workerstaging.ProjectGit
	executor core.CommandExecutor
}

// CreateProjectRepository creates the GitHub repository request names, or
// finds it when request says it exists, and clones it into the requested
// folder. It answers the repository as `owner/name` and the resolved folder.
//
// Nothing here can take a created repository back, so every check of the
// folder and its machine comes first. A failure after the creation carries
// core.GithubRepositoryExistsCode, so the caller can go on from there.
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
	}
	var name string
	var err error
	if request.UseExisting {
		name, err = mjimport.FindGithubRepository(repository, executor)
	} else {
		name, err = mjimport.CreateGithubRepository(repository, request.Public, executor)
	}
	if err != nil {
		return core.CreatedProject{}, err
	}
	created := core.CreatedProject{Repository: name}
	if folder == nil {
		return created, nil
	}
	if err := folder.clone(name); err != nil {
		return core.CreatedProject{}, core.RefusalPreconditionf(
			"%s is on GitHub, but it could not be cloned into %s: %s", name, folder.path, err,
		).WithCode(core.GithubRepositoryExistsCode).Wrap(err)
	}
	created.Directory = &folder.path
	return created, nil
}

// newProjectFolder resolves directory on the target's machine and refuses one
// that already holds something, or a machine that cannot clone.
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
	if template, remote := target.(core.TargetTemplateSshBare); remote {
		ssh := core.SshTargetFromSshConnection(&template.SSH)
		folder.ssh = &ssh
		folder.git = workerstaging.NewProjectGit(executor, &ssh)
	}
	filled, err := folder.filled()
	if err != nil {
		return nil, core.RefusalPreconditionf("Could not check %s: %s", path, err).Wrap(err)
	}
	if filled {
		return nil, core.RefusalPreconditionf("%s already has something in it. Choose a folder that does not exist yet, or use that one as it is without creating a repository.", path)
	}
	return folder, nil
}

func (f *projectFolder) filled() (bool, error) {
	if f.ssh == nil {
		entries, err := os.ReadDir(f.path)
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return len(entries) > 0, err
	}
	// Git answers on both kinds of host, and shows that the machine can be
	// reached and can clone.
	if err := f.hostGit([]string{"--version"}, "check Git on the project machine"); err != nil {
		return false, err
	}
	if f.ssh.Os == core.SshHostOsWindows {
		// The Windows helper tells a missing folder from an existing one, not
		// an empty one from a filled one, so any existing folder is refused.
		refusal, refused := core.RefusalOf(f.git.Validate(f.path))
		return !refused || refusal.Kind() != core.RefusalKindUnusable, nil
	}
	command := core.SSHValidationCommand(f.ssh, []string{"sh", "-c", hostFolderFilledScript, "mj", f.path}, "check new project folder")
	output, err := f.executor.Execute(&command)
	if err != nil {
		return false, err
	}
	switch output.Status {
	case 0:
		return true, nil
	case 1:
		return false, nil
	}
	return false, fmt.Errorf("status %d: %s", output.Status, strings.TrimSpace(core.LossyUTF8(output.Stderr)))
}

func (f *projectFolder) clone(repository string) error {
	if f.ssh == nil {
		return mjimport.CloneGithubRepository(repository, f.path, f.executor)
	}
	return f.hostGit([]string{"clone", "--", "https://github.com/" + repository + ".git", f.path}, "clone new GitHub repository")
}

// hostGit runs Git on the SSH host with that host's own configuration, and
// never waits for someone to type a password there.
func (f *projectFolder) hostGit(args []string, purpose string) error {
	command := core.NewCommandSpec("git", args).WithPurpose(purpose)
	command.Env["GIT_TERMINAL_PROMPT"] = "0"
	output, err := f.git.Executor().Execute(&command)
	if err != nil {
		return err
	}
	if output.Status != 0 {
		return errors.New(strings.TrimSpace(core.LossyUTF8(output.Stderr)))
	}
	return nil
}
