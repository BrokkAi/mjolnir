package mjimport

import (
	"errors"
	"fmt"
	"io/fs"
	"os/exec"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// CreateGithubRepository creates repository (`name` or `owner/name`) with this
// computer's GitHub CLI login and returns it as `owner/name`. It starts with a
// README, because a repository without a commit has no branch to work from.
func CreateGithubRepository(repository string, public bool, executor core.CommandExecutor) (string, error) {
	visibility := "--private"
	if public {
		visibility = "--public"
	}
	stdout, err := runGithubRepository([]string{"repo", "create", repository, visibility, "--add-readme"},
		"create GitHub repository", repository, executor)
	if err != nil {
		return "", err
	}
	// gh prints the new repository's URL.
	for _, line := range strings.Split(stdout, "\n") {
		if remote := core.ParseGithubRemote(line, core.ShorthandRejected); remote != nil {
			return remote.Owner + "/" + remote.Repository, nil
		}
	}
	// Only GitHub knows the owner of a bare name, and the repository exists.
	return FindGithubRepository(repository, executor)
}

// FindGithubRepository returns an existing repository as `owner/name`.
func FindGithubRepository(repository string, executor core.CommandExecutor) (string, error) {
	stdout, err := runGithubRepository([]string{"repo", "view", repository, "--json", "nameWithOwner", "--jq", ".nameWithOwner"},
		"find GitHub repository", repository, executor)
	if err != nil {
		return "", err
	}
	name := strings.TrimSpace(stdout)
	if owner, rest, found := strings.Cut(name, "/"); !found || !core.ValidGithubOwnerLogin(owner) || !core.ValidGithubRepositoryName(rest) {
		return "", core.RefusalPreconditionf("GitHub returned an unreadable answer about %s. Update the GitHub CLI (gh) and retry.", repository)
	}
	return name, nil
}

// GithubLogin returns the account this computer's GitHub CLI is signed in to,
// which owns a repository named without an owner. repository is what a refusal
// is about.
func GithubLogin(repository string, executor core.CommandExecutor) (string, error) {
	stdout, err := runGithubRepository([]string{"api", "user", "--jq", ".login"}, "find GitHub login", repository, executor)
	if err != nil {
		return "", err
	}
	login := strings.TrimSpace(stdout)
	if !core.ValidGithubOwnerLogin(login) {
		return "", core.RefusalPreconditionf("GitHub returned an unreadable answer about %s. Update the GitHub CLI (gh) and retry.", repository)
	}
	return login, nil
}

// CloneGithubRepository clones repository (`owner/name`) into directory on
// this computer, with the GitHub CLI's own login and protocol choice.
func CloneGithubRepository(repository, directory string, executor core.CommandExecutor) error {
	command := githubCommand([]string{"repo", "clone", repository, directory}, "clone new GitHub repository").WithWritesPath(directory)
	// gh runs Git, and Git may run SSH, with this environment; no one is
	// there to answer either. Mjolnir sets no SSH command: Git reads the
	// clone's configuration in the repository it creates, where no earlier
	// read can look (#3139).
	core.UnattendedGitEnvironment(&command)
	// Git's errors must be in English to be read as a full disk.
	command.Env["LC_ALL"] = "C"
	command.SensitiveOutput = true
	output, err := executor.Execute(&command)
	if err != nil {
		return err
	}
	if output.Status != 0 {
		// gh can write account details to stderr, so only the status is kept.
		return fmt.Errorf("gh repo clone exited with status %d", output.Status) //l10n:ignore for the log
	}
	return nil
}

func githubCommand(args []string, purpose string) core.CommandSpec {
	command := core.NewCommandSpec("gh", args).WithPurpose(purpose)
	command.Env["GH_HOST"] = "github.com"
	command.Env["GH_PROMPT_DISABLED"] = "1"
	command.Env["GH_DEBUG"] = ""
	command.Env["NO_COLOR"] = "1"
	return command
}

func runGithubRepository(args []string, purpose, repository string, executor core.CommandExecutor) (string, error) {
	command := githubCommand(args, purpose)
	output, err := executor.Execute(&command)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, exec.ErrNotFound) {
			return "", core.RefusalPreconditionf("The GitHub CLI (gh) is not installed on the computer that runs Mjolnir. Install it, run gh auth login, and retry.").Wrap(err)
		}
		return "", core.RefusalPreconditionf("GitHub did not answer about %s in time, or the GitHub CLI (gh) could not run. Retry; a repository that was created is offered for use.", repository).Wrap(err)
	}
	if output.Status != 0 {
		return "", githubRepositoryRefusal(repository, output.Status, output.Stderr)
	}
	return core.LossyUTF8(output.Stdout), nil
}

// githubRepositoryRefusal words a failure. As in githubError, stderr only
// selects the sentence, because gh can write account details there.
func githubRepositoryRefusal(repository string, status int, stderr []byte) core.Refusal {
	text := utilityASCIILower(core.LossyUTF8(stderr))
	contains := func(parts ...string) bool {
		for _, part := range parts {
			if strings.Contains(text, part) {
				return true
			}
		}
		return false
	}
	switch {
	case contains("name already exists"):
		return core.RefusalPreconditionf("%s already exists on GitHub. Use the existing repository, or choose another name.", repository).
			WithCode(core.GithubRepositoryExistsCode)
	case contains("rate limit", "http 429"):
		return core.RefusalPreconditionf("GitHub's API rate limit was reached. Wait a few minutes and retry.")
	case status == 4 || contains("gh auth login", "http 401", "bad credentials", "not logged"):
		return core.RefusalPreconditionf("The GitHub login is missing or expired. Run gh auth login on the computer that runs Mjolnir, then retry.")
	case contains("http 403", "http 404", "permission", "could not resolve to", "not accessible"):
		return core.RefusalPreconditionf("GitHub did not allow access to %s. Check the owner's name and that the gh login on the computer that runs Mjolnir may create repositories there.", repository)
	}
	return core.RefusalPreconditionf("GitHub could not complete the request for %s. Check the network connection and the repository name, then retry.", repository)
}
