// Port of the tests in mj-core/src/repository.rs.

package core

import (
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// fakeGitExecutor is a hand-written CommandExecutor whose Execute is a
// function, standing in for the Rust tests' one-off executor types.
type fakeGitExecutor struct {
	CommandExecutorDefaults
	execute func(command *CommandSpec) (CommandOutput, error)
}

func (e fakeGitExecutor) Execute(command *CommandSpec) (CommandOutput, error) {
	return e.execute(command)
}

func (e fakeGitExecutor) ExecuteCleanup(command *CommandSpec) (CommandOutput, error) {
	return e.Execute(command)
}

func (e fakeGitExecutor) ExecuteCleanupWithTimeout(command *CommandSpec, _ time.Duration) (CommandOutput, error) {
	return e.Execute(command)
}

func (e fakeGitExecutor) ExecuteWithoutDeadline(command *CommandSpec) (CommandOutput, error) {
	return e.Execute(command)
}

func (e fakeGitExecutor) ExecuteWithStdinWithoutDeadline(command *CommandSpec, input io.Reader) (CommandOutput, error) {
	return e.ExecuteWithStdin(command, input)
}

func (e fakeGitExecutor) CancellationRequestedWithoutDeadline() bool {
	return e.CancellationRequested()
}

func (e fakeGitExecutor) PauseDeadline() *DeadlinePause { return DeadlinePauseNone() }

func failingGit(status int, diagnostic string) fakeGitExecutor {
	return fakeGitExecutor{execute: func(*CommandSpec) (CommandOutput, error) {
		return CommandOutput{Status: status, Stderr: []byte(diagnostic)}, nil
	}}
}

func TestALocalFolderThatIsNotARepositoryIsAPlainProject(t *testing.T) {
	executor := ProcessExecutor{}
	directory := t.TempDir()
	plain, err := ResolveLocalDirectory(directory, executor)
	if err != nil {
		t.Fatal(err)
	}
	canonical, err := Canonicalize(directory)
	if err != nil {
		t.Fatal(err)
	}
	if plain.Plain != PlainDirectoryNoRepository || plain.CheckoutRoot != canonical || plain.CheckoutRoot != plain.RepositoryRoot {
		t.Fatalf("plain = %#v", plain)
	}
	if plain.Identity != (RepositoryIdentityLocal{Root: plain.RepositoryRoot}) {
		t.Fatalf("identity = %#v", plain.Identity)
	}

	// Git failing for any reason other than the expected absence keeps the
	// error: a repository that cannot be read is not a plain folder.
	refusedGit := failingGit(128, "fatal: detected dubious ownership in repository")
	if _, err := ResolveLocalDirectory(directory, refusedGit); err == nil || !strings.Contains(err.Error(), "dubious ownership") {
		t.Fatalf("refused error = %v", err)
	}

	// An initialized repository without a first commit is still usable in
	// place, but it cannot provide the committed snapshot a Git session
	// needs. Record that decision now rather than changing it if the agent
	// commits later.
	unborn := t.TempDir()
	runTestGit(t, unborn, "init", "-q")
	if resolved, err := ResolveLocalDirectory(unborn, executor); err != nil || resolved.Plain != PlainDirectoryNoCommit {
		t.Fatalf("unborn = %#v, %v", resolved, err)
	}

	// The HEAD check must happen before identity resolution. Multiple
	// remotes are ambiguous for a committed repository, but they cannot
	// prevent an unborn repository from opening as a plain directory.
	unbornRemotes := t.TempDir()
	runTestGit(t, unbornRemotes, "init", "-q")
	runTestGit(t, unbornRemotes, "remote", "add", "one", "https://example.test/one.git")
	runTestGit(t, unbornRemotes, "remote", "add", "two", "https://example.test/two.git")
	if resolved, err := ResolveLocalDirectory(unbornRemotes, executor); err != nil || resolved.Plain != PlainDirectoryNoCommit {
		t.Fatalf("unborn with remotes = %#v, %v", resolved, err)
	}
	// Git versions differ on a remote with only a push URL: `get-url` prints
	// the remote's name or fails. Either way the directory stays usable,
	// without a source.
	pushOnly := t.TempDir()
	runTestGit(t, pushOnly, "init", "-q")
	runTestGit(t, pushOnly, "config", "remote.origin.pushurl", "https://github.com/acme/widgets.git")
	failingGetURL := fakeGitExecutor{execute: func(command *CommandSpec) (CommandOutput, error) {
		if slices.Contains(command.Args, "get-url") {
			return CommandOutput{Status: 2, Stderr: []byte("error: remote 'origin' has no URL\n")}, nil
		}
		return executor.Execute(command)
	}}
	for _, git := range []CommandExecutor{executor, failingGetURL} {
		if resolved, err := ResolveLocalDirectory(pushOnly, git); err != nil || resolved.Plain != PlainDirectoryNoCommit || resolved.NetworkSource != nil {
			t.Fatalf("push-only remote = %#v, %v", resolved, err)
		}
	}

	runTestGit(t, unbornRemotes, "config", "user.name", "Repository Test")
	runTestGit(t, unbornRemotes, "config", "user.email", "repository@example.invalid")
	runTestGit(t, unbornRemotes, "commit", "--allow-empty", "-qm", "initial")
	if _, err := ResolveLocalDirectory(unbornRemotes, executor); err == nil || !strings.Contains(err.Error(), "multiple Git remotes") {
		t.Fatalf("ambiguous error = %v", err)
	}

	// An orphan branch has no commit while the repository still has some on
	// other branches; the reason names the branch, not the repository.
	orphan := t.TempDir()
	runTestGit(t, orphan, "init", "-q")
	runTestGit(t, orphan, "-c", "user.name=Repository Test", "-c", "user.email=repository@example.invalid", "commit", "--allow-empty", "-qm", "initial")
	runTestGit(t, orphan, "checkout", "-q", "--orphan", "fresh")
	if resolved, err := ResolveLocalDirectory(orphan, executor); err != nil || resolved.Plain != PlainDirectoryNoCommit {
		t.Fatalf("orphan branch = %#v, %v", resolved, err)
	}

	// A plain local session must not require the Git executable itself:
	// not found on PATH, or a named program that is not there. The real
	// executor starts it, so its mark is what reaches the resolution.
	withoutGit := func(git string, args ...string) CommandExecutor {
		return fakeGitExecutor{execute: func(command *CommandSpec) (CommandOutput, error) {
			if len(args) == 0 || slices.Contains(command.Args, args[0]) {
				command.Program = git
			}
			return executor.Execute(command)
		}}
	}
	for _, git := range []string{"mj-test-no-such-git", filepath.Join(t.TempDir(), "git")} {
		if resolved, err := ResolveLocalDirectory(directory, withoutGit(git)); err != nil || resolved.Plain != PlainDirectoryGitUnavailable {
			t.Fatalf("missing git (%s) = %#v, %v", git, resolved, err)
		}
	}
	// Another missing file met while starting Git is not missing Git.
	missingDirectory := fakeGitExecutor{execute: func(*CommandSpec) (CommandOutput, error) {
		return CommandOutput{}, &fs.PathError{Op: "chdir", Path: filepath.Join(directory, "gone"), Err: fs.ErrNotExist}
	}}
	if resolved, err := ResolveLocalDirectory(directory, missingDirectory); err == nil || IsProgramNotFound(err) {
		t.Fatalf("missing working directory = %#v, %v", resolved, err)
	}

	// Only Git that cannot start is unavailable Git. A checkout that is gone
	// by the time Git has named it is a missing path, and an error (#3298).
	committed := t.TempDir()
	runTestGit(t, committed, "init", "-q")
	runTestGit(t, committed, "-c", "user.name=Repository Test", "-c", "user.email=repository@example.invalid", "commit", "--allow-empty", "-qm", "initial")
	vanished := filepath.Join(t.TempDir(), "vanished")
	vanishedCheckout := fakeGitExecutor{execute: func(command *CommandSpec) (CommandOutput, error) {
		if slices.Contains(command.Args, "--show-toplevel") {
			return CommandOutput{Stdout: []byte(vanished + "\n")}, nil
		}
		return executor.Execute(command)
	}}
	if resolved, err := ResolveLocalDirectory(committed, vanishedCheckout); err == nil || !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("vanished checkout = %#v, %v", resolved, err)
	}
	missing := filepath.Join(t.TempDir(), "git")
	if resolved, err := ResolveLocalDirectory(committed, withoutGit(missing, "--verify")); err != nil || resolved.Plain != PlainDirectoryGitUnavailable {
		t.Fatalf("commit check without Git = %#v, %v", resolved, err)
	}
	// Only the first Git command and the commit check find out whether Git is
	// there. Git that is gone by a later command is an error.
	if resolved, err := ResolveLocalDirectory(committed, withoutGit(missing, "--git-common-dir")); err == nil || !IsProgramNotFound(err) {
		t.Fatalf("Git gone mid-resolution = %#v, %v", resolved, err)
	}

	// A directory that is not there is still an error, not a project.
	_, err = ResolveLocalDirectory(filepath.Join(directory, "missing"), executor)
	var unavailable RepositoryUnavailableDirectory
	if !errors.As(err, &unavailable) {
		t.Fatalf("missing directory error = %v", err)
	}

	// A remote project is addressed by the repository it shares with its
	// sessions, so a plain folder is refused there.
	plainRemote := failingGit(128, "fatal: not a git repository (or any of the parent directories): .git")
	host := &RemoteProjectHost{Name: "example.test", OS: SshHostOsPosix}
	_, err = ResolveDirectory("/projects/plain", host, plainRemote)
	var notRepository RepositoryUnavailableNotRepository
	if !errors.As(err, &notRepository) {
		t.Fatalf("remote plain folder error = %v", err)
	}
	runTestGit(t, unborn, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "--allow-empty", "-m", "first")
	t.Setenv("PATH", t.TempDir())
	if resolved, err := ResolveLocalDirectory(unborn, ProcessExecutor{}); err != nil || resolved.Plain != PlainDirectoryGitUnavailable {
		t.Fatalf("committed checkout without Git on PATH = %#v, %v", resolved, err)
	}
}

func TestPlainDirectoryReasonsInProjectSnapshots(t *testing.T) {
	root := t.TempDir()
	snapshot := ProjectBundleSnapshot{
		Bundle:           repairTestBundle(root),
		Identities:       map[string]RepositoryIdentity{"repo": RepositoryIdentityLocal{Root: root}},
		PlainDirectories: []string{"repo"},
	}
	key, err := snapshot.Key()
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.PlainDirectoryReasons = map[string]PlainDirectoryReason{"repo": PlainDirectoryNoCommit, "foreign": PlainDirectoryGitUnavailable}
	recorded, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(recorded), `"foreign":`) {
		t.Fatalf("non-member in snapshot: %s", recorded)
	}
	future := strings.Replace(string(recorded), `"no_commit"`, `"future","foreign":"no_commit"`, 1)
	for data, want := range map[string]PlainDirectoryReason{
		string(legacy):   PlainDirectoryUnrecorded,
		string(recorded): PlainDirectoryNoCommit,
		future:           PlainDirectoryUnrecorded,
	} {
		var read ProjectBundleSnapshot
		if err := json.Unmarshal([]byte(data), &read); err != nil {
			t.Fatal(err)
		}
		if reason, plain := read.PrimaryPlainDirectory(); !plain || reason != want {
			t.Fatalf("%s: plain=%v reason=%q, want %q", data, plain, reason, want)
		}
		if want == PlainDirectoryUnrecorded && len(read.PlainDirectoryReasons) != 0 {
			t.Fatalf("unexpected stored reasons: %v", read.PlainDirectoryReasons)
		}
		if got, err := read.Key(); err != nil || got != key {
			t.Fatalf("key = %q, %v; want %q", got, err, key)
		}
	}
}

// Git reworded the message for a .git file whose repository is gone in 2.56.
// The outputs are recorded from Git 2.43.0 and 2.98.0.
func TestEachGitVersionsAnswerForAMissingRepositoryIsRead(t *testing.T) {
	const boundary = "\nStopping at filesystem boundary (GIT_DISCOVERY_ACROSS_FILESYSTEM not set).\n"
	for _, row := range []struct {
		status int
		stderr string
		want   GitRepositoryAbsence
	}{
		{128, "fatal: not a git repository (or any of the parent directories): .git\n", GitRepositoryNone},
		{128, "fatal: not a git repository (or any parent up to mount point /)" + boundary, GitRepositoryNone},
		{128, "fatal: not a git repository: /unmounted\n", GitRepositoryGone},
		{128, "fatal: gitfile does not point to a valid repository: /work/.git\n", GitRepositoryGone},
		// Windows line ends, and a remote login script that prints first.
		{128, "stty: 'standard input'\r\nfatal: gitfile does not point to a valid repository: C:/work/.git\r\n", GitRepositoryGone},
		{128, "fatal: invalid gitfile format: /work/.git\n", GitRepositoryNotAbsent},
		{128, "fatal: detected dubious ownership in repository at '/work/not a git repository'\n", GitRepositoryNotAbsent},
		{255, "fatal: not a git repository: /unmounted\n", GitRepositoryNotAbsent},
	} {
		if got := ReadGitRepositoryAbsence(row.status, []byte(row.stderr)); got != row.want {
			t.Errorf("%d %q = %d, want %d", row.status, row.stderr, got, row.want)
		}
	}
}

// Whatever Git is installed, a linked worktree whose repository is gone is
// used as a plain directory.
func TestADirectoryWhoseRepositoryIsGoneIsUsedAsAPlainOne(t *testing.T) {
	directory, err := Canonicalize(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	below := filepath.Join(directory, "below")
	gitfile := []byte("gitdir: " + filepath.ToSlash(filepath.Join(directory, "unmounted")) + "\n")
	if err := errors.Join(os.Mkdir(below, 0o755), os.WriteFile(filepath.Join(directory, ".git"), gitfile, 0o644)); err != nil {
		t.Fatal(err)
	}

	resolved, err := ResolveLocalDirectory(directory, ProcessExecutor{})
	if err != nil || resolved.Plain != PlainDirectoryRepositoryUnusable || resolved.CheckoutRoot != directory {
		t.Errorf("project = %#v, %v", resolved, err)
	}
	keep, err := InstallSessionKeepDir(below, "gone", map[string]string{})
	if want := filepath.Join(below, keepParent, keepName, "gone"); err != nil || keep != want {
		t.Errorf("keep directory = %q, %v; want %q", keep, err, want)
	}
	reports := filepath.Join(directory, "reports")
	if _, err := PrepareSubagentReportDirectory(reports, &directory); err != nil {
		t.Errorf("sub-agent report directory: %v", err)
	}
}

func TestUnavailableLocalHistoryIsDistinctFromGitFailures(t *testing.T) {
	refusedGit := fakeGitExecutor{execute: func(command *CommandSpec) (CommandOutput, error) {
		if command.Env["LC_ALL"] != "C" {
			t.Errorf("LC_ALL = %q", command.Env["LC_ALL"])
		}
		return CommandOutput{Status: 128, Stderr: []byte("fatal: detected dubious ownership in repository")}, nil
	}}
	directory := t.TempDir()
	_, err := ResolveDirectory(filepath.Join(directory, "missing"), nil, ProcessExecutor{})
	var unavailableDirectory RepositoryUnavailableDirectory
	if !errors.As(err, &unavailableDirectory) {
		t.Fatalf("missing error = %v", err)
	}
	_, err = ResolveDirectory(directory, nil, ProcessExecutor{})
	var notRepository RepositoryUnavailableNotRepository
	if !errors.As(err, &notRepository) {
		t.Fatalf("not repository error = %v", err)
	}
	_, err = ResolveDirectory(directory, nil, refusedGit)
	var unavailable RepositoryUnavailable
	if _, refused := RefusalOf(err); !refused || errors.As(err, &unavailable) || !strings.Contains(err.Error(), "dubious ownership") {
		t.Fatalf("refused error = %v", err)
	}
}

func TestUnavailableRemoteHistoryPreservesTransportAndAccessFailures(t *testing.T) {
	// Absence is expected; a directory Git refuses for a reason the caller
	// can fix is a refusal; anything else is a failure to read it.
	for _, row := range []struct {
		status      int
		diagnostic  string
		unavailable bool
		refused     bool
	}{
		{128, "fatal: cannot change to '/projects/deleted': No such file or directory", true, false},
		{128, "fatal: cannot change to '/projects/file/child': Not a directory", true, false},
		{128, "fatal: not a git repository (or any of the parent directories): .git", true, false},
		{128, "fatal: not a git repository: /projects/gone/.git/worktrees/checkout", true, false},
		{128, "fatal: gitfile does not point to a valid repository: /projects/checkout/.git", true, false},
		{128, "fatal: cannot change to '/projects/private': Permission denied", false, false},
		{128, "fatal: detected dubious ownership in repository at '/projects/checkout'\nTo add an exception for this directory, call:\n", false, true},
		{128, "fatal: this operation must be run in a work tree", false, true},
		{128, "fatal: cannot use bare repository '/projects/checkout' (safe.bareRepository is 'explicit')", false, true},
		{128, "Welcome to remote\nfatal: detected dubious ownership in repository at '/projects/checkout'", false, true},
		{255, "ssh: connect to host remote port 22: No route to host", false, false},
		{255, "fatal: cannot change to '/projects/deleted': No such file or directory", false, false},
		{255, "fatal: this operation must be run in a work tree", false, false},
	} {
		failed := fakeGitExecutor{execute: func(command *CommandSpec) (CommandOutput, error) {
			if command.Env["LC_ALL"] != "C" {
				t.Errorf("LC_ALL = %q", command.Env["LC_ALL"])
			}
			return CommandOutput{Status: row.status, Stderr: []byte(row.diagnostic)}, nil
		}}
		host := &RemoteProjectHost{Name: "remote", OS: SshHostOsPosix}
		_, err := ResolveDirectory("/projects/checkout", host, failed)
		if err == nil {
			t.Fatalf("%d: %s resolved", row.status, row.diagnostic)
		}
		var unavailable RepositoryUnavailable
		if errors.As(err, &unavailable) != row.unavailable {
			t.Fatalf("%d: %s: unavailable = %v", row.status, row.diagnostic, !row.unavailable)
		}
		if _, refused := RefusalOf(err); refused != row.refused {
			t.Fatalf("%d: %s: refused = %v", row.status, row.diagnostic, refused)
		}
	}
}

// gitRootsExecutor answers `rev-parse` with a fixed checkout root and
// common Git directory, says the repository is not bare, and answers every
// other Git command with empty success.
func gitRootsExecutor(checkout, common string) fakeGitExecutor {
	return fakeGitExecutor{execute: func(command *CommandSpec) (CommandOutput, error) {
		stdout := ""
		switch {
		case slices.Contains(command.Args, "--is-bare-repository"):
			stdout = "false\n"
		case slices.Contains(command.Args, "--show-toplevel"):
			stdout = checkout
		case slices.Contains(command.Args, "--git-common-dir"):
			stdout = common
		}
		return CommandOutput{Status: 0, Stdout: []byte(stdout)}, nil
	}}
}

func TestRemoteDirectoryResolutionSupportsSubdirectoriesAndLinkedCheckouts(t *testing.T) {
	for _, row := range []struct {
		os                                          SshHostOs
		directory, toplevel, common, checkout, root string
	}{
		// A repository at a drive root keeps the root.
		{SshHostOsWindows, "D:/", "D:/\n", "D:/.git\n", "D:/", "D:/"},
		{SshHostOsWindows, `D:\`, "D:/\n", "D:\\.git\n", "D:/", `D:\`},
		{SshHostOsWindows, "D:/sub", "D:/\n", "D:/.git\n", "D:/", "D:/"},
		// A Windows host's Git prints drive paths with `/`.
		{SshHostOsWindows, `C:\work\repo\sub`, "C:/work/repo\n", "C:/work/repo/.git\n", "C:/work/repo", "C:/work/repo"},
		// And a network path as `//server/share/...` (#2046), kept as printed.
		{SshHostOsWindows, `\\server\share\repo\sub`, "//server/share/repo\n", "//server/share/repo/.git\n", "//server/share/repo", "//server/share/repo"},
		{SshHostOsWindows, `\\server\share\wt`, "//server/share/wt\n", "//server/share/repo/.git\n", "//server/share/wt", "//server/share/repo"},
		{SshHostOsPosix, "/projects/app/subdir", "/projects/app\n", "/projects/app/.git\n", "/projects/app", "/projects/app"},
		{SshHostOsPosix, "/worktrees/app-side", "/worktrees/app-side\n", "/projects/app/.git\n", "/worktrees/app-side", "/projects/app"},
	} {
		host := &RemoteProjectHost{Name: "remote-host", OS: row.os}
		resolved, err := ResolveDirectory(row.directory, host, gitRootsExecutor(row.toplevel, row.common))
		if err != nil {
			t.Fatalf("%s: %v", row.directory, err)
		}
		if resolved.CheckoutRoot != row.checkout || resolved.RepositoryRoot != row.root {
			t.Fatalf("%s resolved to %#v", row.directory, resolved)
		}
		if resolved.Identity != (RepositoryIdentityRemoteDirectory{Host: "remote-host", Root: row.root}) {
			t.Fatalf("identity = %#v", resolved.Identity)
		}
	}
	// On a POSIX host `\\server\share\repo` is a relative name, as a drive path is.
	for _, directory := range []string{`\\server\share\repo`, `C:\work`} {
		posix := &RemoteProjectHost{Name: "remote-host", OS: SshHostOsPosix}
		if _, err := ResolveDirectory(directory, posix, gitRootsExecutor("/projects/app\n", "/projects/app/.git\n")); err == nil {
			t.Fatalf("a POSIX host accepted %q as absolute", directory)
		}
	}
}

func TestSuccessfulGitExitDoesNotAcceptInvalidProjectRoots(t *testing.T) {
	// A Git without --path-format prints the option back before the path.
	for _, roots := range [][2]string{
		{"--path-format=absolute\n/projects/app\n", "/projects/app/.git\n"},
		{"/projects/app\n", "--path-format=absolute\n.git\n"},
		{"/projects/app\n", ""},
		{"\n", ".git\n"},
	} {
		host := &RemoteProjectHost{Name: "host", OS: SshHostOsPosix}
		if _, err := ResolveDirectory("/projects/app", host, gitRootsExecutor(roots[0], roots[1])); err == nil {
			t.Fatalf("accepted %q", roots)
		}
	}
}

func TestNetworkIdentityKeepsCaseSensitivePathsAndRemovesCredentials(t *testing.T) {
	first := RepositoryIdentityFromRemote("https://user:secret@example.com/Team/App.git")
	if first == nil || first.Key() != "git:https://example.com/Team/App" {
		t.Fatalf("identity = %#v", first)
	}
	if second := RepositoryIdentityFromRemote("https://example.com/team/app.git"); second == first {
		t.Fatalf("case-different paths share an identity: %#v", second)
	}
	if local := RepositoryIdentityFromRemote("../local"); local != nil {
		t.Fatalf("local path has an identity: %#v", local)
	}
}

func TestProjectDisplayKeepsTheSourceKey(t *testing.T) {
	const url = "https://host/repo?access_token=secret#fragment"
	project := &ProjectBundleSnapshot{
		Bundle:     ProjectBundle{PrimaryRepo: "app", Repositories: []ProjectRepository{{ID: "app"}}},
		Identities: map[string]RepositoryIdentity{"app": RepositoryIdentityFromRemote(url)},
	}
	record := SessionRecord{Project: project}
	source := record.ProjectSource(nil)
	if source.Key != "git:"+url || source.Short != "repo" || source.Full != "git:https://host/repo" || record.ProjectName(nil) != "repo" || project.Name() != "repo?access_token=secret#fragment" {
		t.Fatalf("source = %+v, heading = %q, stored name = %q", source, record.ProjectName(nil), project.Name())
	}
}
