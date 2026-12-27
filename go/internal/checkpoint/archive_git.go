// Port of mj-checkpoint/src/archive/git.rs.

package checkpoint

import (
	"archive/tar"
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"math"
	"os"
	"os/exec"
	slashpath "path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"lukechampine.com/blake3"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/serdejson"
)

// GitCommandRunner is a command boundary that lets Git collection and
// restore be tested without invoking the host's Git executable.
//
// Implementations must be safe for concurrent use (Rust: Sync): collection
// runs independent Git commands from several goroutines at once.
type GitCommandRunner interface {
	Run(repository string, command *GitCommand) (GitOutput, error)
}

// gitFileRunner is a GitCommandRunner that writes a command's standard
// output directly to a file rather than buffering it in memory (an override
// of Rust's GitCommandRunner::run_to_file).
type gitFileRunner interface {
	RunToFile(repository string, command *GitCommand, output *os.File) (GitOutput, error)
}

// runToFile runs command with its stdout written to output. A runner without
// its own RunToFile runs the command and writes the captured output, as the
// Rust trait's default method does. The returned Stdout is empty. The caller
// keeps owning output.
func runToFile(runner GitCommandRunner, repository string, command *GitCommand, output *os.File) (GitOutput, error) {
	if fileRunner, ok := runner.(gitFileRunner); ok {
		return fileRunner.RunToFile(repository, command, output)
	}
	result, err := runner.Run(repository, command)
	if err != nil {
		return GitOutput{}, err
	}
	if _, err := output.Write(result.Stdout); err != nil {
		return GitOutput{}, err
	}
	return GitOutput{Status: result.Status, Stdout: []byte{}, Stderr: result.Stderr}, nil
}

// GitCommand is one Git invocation. Empty Stdin and Env are nil.
type GitCommand struct {
	Arguments []string
	Stdin     []byte
	// Env is extra environment for this one command, as name/value pairs.
	// The review capture points Git at a scratch index through
	// `GIT_INDEX_FILE`, which is the only way to stage a tree without
	// touching the repository's real index.
	Env [][2]string
	// ReadOnly is for a command that changes nothing and takes no lock. With a
	// Context, SystemGit.Run kills it at once when the Context ends and also
	// when this process ends, so a caller may stop waiting for it. A command
	// with Stdin does not get this.
	ReadOnly bool
}

// GitOutput is a finished Git command: its exit status (-1 when it has none,
// such as after a signal) and its captured output.
type GitOutput struct {
	Status int
	Stdout []byte
	Stderr []byte
}

// RunnerGitEnv is the environment every GitCommandRunner gives its Git
// commands.
//
// No command has an operator watching its terminal - a checkpoint export
// shares the controller's - so a credential prompt or a promisor lazy fetch
// would hold the command open until its caller's deadline. Both have to fail
// fast instead.
//
// GIT_DIFF_OPTS is cleared because it overrides even an explicit number of
// context lines, and `git apply` refuses a patch without context.
//
// The global pathspec settings are turned off because commands choose how
// their pathspecs are read: Git refuses --literal-pathspecs beside an
// inherited GIT_ICASE_PATHSPECS or GIT_GLOB_PATHSPECS, and an inherited
// GIT_LITERAL_PATHSPECS makes `:/` match nothing.
var RunnerGitEnv = [...][2]string{
	{"GIT_TERMINAL_PROMPT", "0"},
	{"GIT_NO_LAZY_FETCH", "1"},
	{"GIT_DIFF_OPTS", ""},
	{"GIT_LITERAL_PATHSPECS", "0"},
	{"GIT_GLOB_PATHSPECS", "0"},
	{"GIT_NOGLOB_PATHSPECS", "0"},
	{"GIT_ICASE_PATHSPECS", "0"},
}

// SystemGit runs the host's `git` executable.
//
// With a Context, each command runs in its own process group. Ending the
// Context stops that group (Git and any helper it started), with time for Git
// to remove its lock files, and reaps Git before the call returns with the
// Context's error. A zero SystemGit is not cancellable and leaves Git in the
// caller's process group.
type SystemGit struct {
	Context context.Context
}

func (g SystemGit) Run(repository string, command *GitCommand) (GitOutput, error) {
	process := prepareGitCommand(repository, command)
	var output core.ProcessOutput
	var err error
	switch {
	case g.Context == nil:
		output, err = core.RunWithInput(process, command.Stdin)
	case command.ReadOnly && len(command.Stdin) == 0:
		output, err = core.CaptureUntilOwnerExits(g.Context, process, math.MaxInt)
	default:
		output, err = core.CaptureWithInput(g.Context, process, command.Stdin)
	}
	return finishedGit(repository, output, err)
}

// RunToFile runs Git with its stdout written directly to output. The caller
// keeps owning output.
func (g SystemGit) RunToFile(repository string, command *GitCommand, output *os.File) (GitOutput, error) {
	process := prepareGitCommand(repository, command)
	var result core.ProcessOutput
	var err error
	if g.Context != nil {
		result, err = core.CaptureWithInputToFile(g.Context, process, command.Stdin, output)
	} else {
		result, err = core.RunWithInputToFile(process, command.Stdin, output)
	}
	return finishedGit(repository, result, err)
}

// finishedGit is a command's result. A repository that Git could not enter is
// an error, not a status: callers read a nonzero status as an answer about the
// repository, such as "it has no origin".
func finishedGit(repository string, output core.ProcessOutput, err error) (GitOutput, error) {
	if err != nil {
		return GitOutput{}, fmt.Errorf("run git in %s: %w", repository, err)
	}
	result := GitOutput{Status: output.Status.ExitCode(), Stdout: output.Stdout, Stderr: output.Stderr}
	// Git's own message decides, because looking at the directory from here
	// could wait for its file system. 128 is the status of every fatal error.
	// Git translates the "fatal: " before this message but not the message.
	if result.Status == 128 && bytes.Contains(result.Stderr, []byte("cannot change to '"+repository+"'")) {
		return GitOutput{}, gitFailure("run git in "+repository, &result)
	}
	return result, nil
}

// HostGitLongPathsConfig is also used by the self-contained review hook.
const HostGitLongPathsConfig = "core.longpaths=true"

// HostGitArguments is arguments with the configuration every Git started on
// this host needs. Git for Windows refuses a path longer than Windows'
// MAX_PATH of 260 characters unless core.longpaths is set, which its
// installer leaves unset, and a checkout under a user's profile reaches it:
// a session-start ref is 156 characters below .git. Git passes -c settings
// on to the Git commands it starts itself.
func HostGitArguments(arguments []string) []string {
	if runtime.GOOS != "windows" {
		return arguments
	}
	return append([]string{"-c", HostGitLongPathsConfig}, arguments...)
}

// hostGitEnvironment is the process environment with what every Git started
// on this host needs. Git for Windows runs its shell scripts, such as
// `git submodule`, and hooks through MSYS sh, and quotes an argument for it
// only around whitespace and \ " { ' ? * ~ (compat/mingw.c,
// quote_arg_msys2). The MSYS2 runtime expands an unquoted argument started
// by a native program as a glob, so `[` in a path made a pattern:
// `git submodule update -- 'sub[0]'` initialized the module at sub0. Its
// noglob option turns the expansion off.
func hostGitEnvironment() []string {
	environment := os.Environ()
	if runtime.GOOS != "windows" {
		return environment
	}
	return append(environment, "MSYS="+strings.TrimSpace(os.Getenv("MSYS")+" noglob"))
}

// prepareGitCommand is command run in repository; an empty repository is this
// process's own directory.
//
// Git changes to the repository itself. On Linux a child that changes to
// exec.Cmd.Dir does so before it starts its program, while the thread that
// started it waits in a call the Go runtime cannot interrupt. If the
// directory's file system does not answer, the start cannot be cancelled and
// the next garbage collection stops the whole process (#2356).
func prepareGitCommand(repository string, command *GitCommand) *exec.Cmd {
	arguments := append([]string{"-c", core.GitRefLockWaitConfig}, command.Arguments...)
	if repository != "" {
		arguments = append([]string{"-C", repository}, arguments...)
	}
	process := exec.Command("git", HostGitArguments(arguments)...)
	// Later entries win in os/exec, as later `Command::env` calls do in Rust.
	process.Env = hostGitEnvironment()
	for _, pair := range RunnerGitEnv {
		process.Env = append(process.Env, pair[0]+"="+pair[1])
	}
	for _, pair := range command.Env {
		process.Env = append(process.Env, pair[0]+"="+pair[1])
	}
	ownSSHCommand := slices.ContainsFunc(command.Env, func(pair [2]string) bool {
		return pair[0] == "GIT_SSH_COMMAND"
	})
	if ssh, ok := core.LocalGitSSHCommand(false); ok && !ownSSHCommand {
		process.Env = append(process.Env, "GIT_SSH_COMMAND="+ssh)
	}
	return process
}

// syntheticGitIdentity is a stable identity for internal commits and
// reflogs; it is never written to user config.
func syntheticGitIdentity() [][2]string {
	return [][2]string{
		{"GIT_AUTHOR_NAME", "Mjolnir"},
		{"GIT_AUTHOR_EMAIL", "mjolnir@localhost"},
		{"GIT_COMMITTER_NAME", "Mjolnir"},
		{"GIT_COMMITTER_EMAIL", "mjolnir@localhost"},
	}
}

// syntheticGitCommitIdentity: commit objects use a fixed date for stable
// IDs; reflogs must use current time because Git does not list epoch-zero
// stash reflog entries.
func syntheticGitCommitIdentity() [][2]string {
	return append(syntheticGitIdentity(),
		[2]string{"GIT_AUTHOR_DATE", "@0 +0000"},
		[2]string{"GIT_COMMITTER_DATE", "@0 +0000"})
}

// GitHistoryMode is how much committed history a snapshot has to carry.
// Committed work that is already reachable from an origin ref is durable at
// its source, so it is never bundled. One of GitHistoryModeSessionDelta,
// GitHistoryModeCloneFrom, GitHistoryModeDeltaFrom, GitHistoryModeNoBundle.
//
//sumtype:decl
type GitHistoryMode interface {
	isGitHistoryMode()
}

// GitHistoryModeSessionDelta bundles commits reachable from HEAD but not
// from what origin has (originObjects). Errors when the repository has no
// origin refs at all.
type GitHistoryModeSessionDelta struct{}

// GitHistoryModeCloneFrom preserves every local ref and stash entry beyond a
// recorded source commit.
type GitHistoryModeCloneFrom string

// GitHistoryModeDeltaFrom bundles commits since `merge-base(HEAD, rev)`.
// Errors when the revision or the merge base cannot be resolved.
type GitHistoryModeDeltaFrom string

// GitHistoryModeNoBundle has no committed bundle: origin serves all
// committed history. Dirty state and identity are still collected.
type GitHistoryModeNoBundle struct{}

func (GitHistoryModeSessionDelta) isGitHistoryMode() {}
func (GitHistoryModeCloneFrom) isGitHistoryMode()    {}
func (GitHistoryModeDeltaFrom) isGitHistoryMode()    {}
func (GitHistoryModeNoBundle) isGitHistoryMode()     {}

type GitCollectionSpec struct {
	ID                  string
	RelativeDestination string
	History             GitHistoryMode
	OriginOverride      *string
}

// GitSnapshotProgress reports collection progress. Its one variant is
// GitSnapshotProgressUntrackedFile.
//
//sumtype:decl
type GitSnapshotProgress interface {
	isGitSnapshotProgress()
}

type GitSnapshotProgressUntrackedFile struct {
	Current int
	Total   int
	Path    string
}

func (GitSnapshotProgressUntrackedFile) isGitSnapshotProgress() {}

// UntrackedFiles is whether a capture carries the untracked files. A file that
// HEAD holds and only the index lost is carried either way (removedFiles).
type UntrackedFiles int

const (
	UntrackedFilesInclude UntrackedFiles = iota
	UntrackedFilesExclude
)

// capturePayloads is where collection puts each repository payload: in
// memory (inlinePayloads) or in files of a directory (filePayloads). B is
// Rust's associated Body type.
type capturePayloads[B repositoryPayloadBody] interface {
	git(runner GitCommandRunner, repository string, command GitCommand, action string) (B, error)
	write(write func(io.Writer) error) (B, error)
}

type inlinePayloads struct{}

func (inlinePayloads) git(runner GitCommandRunner, repository string, command GitCommand, action string) ([]byte, error) {
	return gitSuccess(runner, repository, &command, action)
}

func (inlinePayloads) write(write func(io.Writer) error) ([]byte, error) {
	var output bytes.Buffer
	if err := write(&output); err != nil {
		return nil, err
	}
	return output.Bytes(), nil
}

// filePayloads writes each payload to a new file in its directory.
type filePayloads string

func (directory filePayloads) git(runner GitCommandRunner, repository string, command GitCommand, action string) (stagedPayload, error) {
	file, err := os.CreateTemp(string(directory), ".tmp")
	if err != nil {
		return stagedPayload{}, err
	}
	path := file.Name()
	output, err := func() (GitOutput, error) {
		if len(command.Arguments) >= 3 && command.Arguments[0] == "bundle" &&
			command.Arguments[1] == "create" && command.Arguments[2] == "-" {
			// git writes the bundle to a lock file and renames it over this
			// path. Rust's open tempfile handle shares delete access on
			// Windows (std's default share mode); Go's os handles do not, so
			// the file is closed first or the rename fails there.
			if err := file.Close(); err != nil {
				return GitOutput{}, err
			}
			command.Arguments = slices.Clone(command.Arguments)
			command.Arguments[2] = path
			output, err := runner.Run(repository, &command)
			if err != nil {
				return GitOutput{}, err
			}
			if err := restrictArchivePermissions(path); err != nil {
				return GitOutput{}, err
			}
			return output, nil
		}
		output, err := runToFile(runner, repository, &command, file)
		if closeErr := file.Close(); err == nil && closeErr != nil {
			err = fmt.Errorf("close staged Git payload %s: %w", path, closeErr)
		}
		return output, err
	}()
	if err == nil && output.Status != 0 {
		err = gitFailure(action, &output)
	}
	if err != nil {
		_ = os.Remove(path)
		return stagedPayload{}, err
	}
	return fileStagedPayload(path), nil
}

func (directory filePayloads) write(write func(io.Writer) error) (stagedPayload, error) {
	file, err := os.CreateTemp(string(directory), ".tmp")
	if err != nil {
		return stagedPayload{}, err
	}
	path := file.Name()
	err = write(file)
	if closed := file.Close(); err == nil {
		err = closed
	}
	if err != nil {
		_ = os.Remove(path)
		return stagedPayload{}, err
	}
	return fileStagedPayload(path), nil
}

func collectFileBackedGitSnapshot(
	runner GitCommandRunner,
	repository string,
	spec *GitCollectionSpec,
	untrackedFiles UntrackedFiles,
	directory string,
) (RepositorySnapshotOf[stagedPayload], error) {
	return collectGitSnapshotInto(runner, repository, spec, untrackedFiles,
		func(GitSnapshotProgress) error { return nil }, capturePayloads[stagedPayload](filePayloads(directory)))
}

func CollectGitSnapshot(runner GitCommandRunner, repository string, spec *GitCollectionSpec) (RepositorySnapshot, error) {
	return CollectGitSnapshotWithProgress(runner, repository, spec, UntrackedFilesInclude,
		func(GitSnapshotProgress) error { return nil })
}

// CollectGitSnapshotWithProgress captures the checkout around repository.
// progress must be safe for concurrent use (Rust: Sync): untracked files of
// the checkout and of its linked worktrees are walked concurrently.
func CollectGitSnapshotWithProgress(
	runner GitCommandRunner,
	repository string,
	spec *GitCollectionSpec,
	untrackedFiles UntrackedFiles,
	progress func(GitSnapshotProgress) error,
) (RepositorySnapshot, error) {
	return collectGitSnapshotInto(runner, repository, spec, untrackedFiles, progress,
		capturePayloads[[]byte](inlinePayloads{}))
}

func collectGitSnapshotInto[B repositoryPayloadBody](
	runner GitCommandRunner,
	repository string,
	spec *GitCollectionSpec,
	untrackedFiles UntrackedFiles,
	progress func(GitSnapshotProgress) error,
	payloads capturePayloads[B],
) (RepositorySnapshotOf[B], error) {
	if err := ValidateComponent(spec.ID, "repository id"); err != nil {
		return RepositorySnapshotOf[B]{}, err
	}
	if err := validateArchiveRelativePath(spec.RelativeDestination); err != nil {
		return RepositorySnapshotOf[B]{}, err
	}

	// A session can work in a subdirectory of its checkout, but its work is
	// the whole checkout's, and a managed checkout is deleted on Stop. Every
	// command runs from the top level, so work outside the subdirectory is
	// kept and every path is named from where a restore starts.
	checkout, err := locateCheckout(runner, repository)
	if err != nil {
		return RepositorySnapshotOf[B]{}, err
	}
	repository = checkout.topLevel
	identity, err := collectGitIdentity(runner, repository, spec.OriginOverride)
	if err != nil {
		return RepositorySnapshotOf[B]{}, err
	}
	var cloneState *cloneRefState[B]
	if base, ok := spec.History.(GitHistoryModeCloneFrom); ok {
		state, err := collectCloneRefs(runner, repository, string(base), payloads)
		if err != nil {
			return RepositorySnapshotOf[B]{}, err
		}
		cloneState = &state
	}
	// Temporary refs made for linked worktrees; removed with the clone's on
	// every exit path below.
	var worktreeRefs []string
	snapshot, captured := func() (RepositorySnapshotOf[B], error) {
		var history gitHistorySelection
		if cloneState != nil {
			history = cloneState.history
		} else {
			selected, err := selectGitHistory(runner, repository, spec.History, identity.headCommit)
			if err != nil {
				return RepositorySnapshotOf[B]{}, err
			}
			history = selected
		}
		var reviewRefs map[string]string
		if cloneState == nil {
			refs, err := collectReviewRefs(runner, repository)
			if err != nil {
				return RepositorySnapshotOf[B]{}, err
			}
			reviewRefs = refs
		}
		includeReviewHistory(&history, reviewRefs)
		linked, err := discoverLinkedWorktreesScoped(runner, repository, worktreeScopeForHistory(spec.History))
		if err != nil {
			return RepositorySnapshotOf[B]{}, err
		}
		linkedDirectories := make(map[string]struct{}, len(linked))
		for _, worktree := range linked {
			linkedDirectories[worktree.directory] = struct{}{}
		}
		prepared, err := prepareLinkedWorktrees(runner, linked, cloneState != nil, &worktreeRefs, payloads)
		if err != nil {
			return RepositorySnapshotOf[B]{}, err
		}
		if err := includeWorktreeHistory(runner, repository, spec.History, &history, prepared, worktreeRefs); err != nil {
			return RepositorySnapshotOf[B]{}, err
		}
		var unmergedPaths []string
		if cloneState != nil && cloneState.operation != nil {
			unmergedPaths = cloneState.operation.unmergedPaths()
		}
		snapshot, err := collectGitContents(runner, &checkout, spec, identity, history, unmergedPaths,
			untrackedFiles, linkedDirectories, progress, payloads)
		if err != nil {
			return RepositorySnapshotOf[B]{}, err
		}
		snapshot.LinkedWorktrees, err = collectLinkedWorktrees(len(prepared), func(i int) (LinkedWorktreeSnapshotOf[B], error) {
			return collectLinkedWorktreeContent(runner, &prepared[i], untrackedFiles, linkedDirectories, progress, payloads)
		})
		if err != nil {
			return RepositorySnapshotOf[B]{}, err
		}
		if cloneState == nil && len(reviewRefs) > 0 {
			scope, err := SessionStartScope(runner, repository)
			if err != nil {
				return RepositorySnapshotOf[B]{}, err
			}
			snapshot.Metadata.ReviewBaselineRef = &scope
		}
		snapshot.Metadata.SavedRefs = reviewRefs
		return snapshot, nil
	}()
	temporaryRefs := worktreeRefs
	if cloneState != nil {
		temporaryRefs = append(temporaryRefs, cloneState.temporaryRefs...)
	}
	cleanup := removeTemporaryRefs(runner, repository, temporaryRefs)
	switch {
	case captured == nil && cleanup != nil:
		return RepositorySnapshotOf[B]{}, cleanup
	case captured != nil && cleanup == nil:
		return RepositorySnapshotOf[B]{}, captured
	case captured != nil && cleanup != nil:
		return RepositorySnapshotOf[B]{}, fmt.Errorf("also failed to remove temporary refs: %v: %w", cleanup, captured)
	}
	if cloneState != nil {
		for name := range cloneState.savedRefs {
			if strings.HasPrefix(name, core.MjolnirRefNamespace) {
				scope, err := SessionStartScope(runner, repository)
				if err != nil {
					return RepositorySnapshotOf[B]{}, err
				}
				snapshot.Metadata.ReviewBaselineRef = &scope
				break
			}
		}
		snapshot.Metadata.SavedRefs = cloneState.savedRefs
		snapshot.Metadata.StashStack = cloneState.stashStack
		if operation := cloneState.operation; operation != nil {
			metadata, payloads := operation.metadata, operation.payloads
			snapshot.Metadata.GitOperation = &metadata
			snapshot.OperationPayloads = &payloads
		}
	}
	return snapshot, nil
}

// CollectGitMetadataSnapshot collects only enough Git identity to associate
// native harness state with an existing project, together with its durable
// review ref names and object IDs. The project remains the recovery source
// for objects and working files.
func CollectGitMetadataSnapshot(runner GitCommandRunner, repository string, spec *GitCollectionSpec) (RepositorySnapshot, error) {
	return collectGitMetadataSnapshotWith[[]byte](runner, repository, spec)
}

func collectGitMetadataSnapshotWith[T repositoryPayloadBody](runner GitCommandRunner, repository string, spec *GitCollectionSpec) (RepositorySnapshotOf[T], error) {
	if err := ValidateComponent(spec.ID, "repository id"); err != nil {
		return RepositorySnapshotOf[T]{}, err
	}
	if err := validateArchiveRelativePath(spec.RelativeDestination); err != nil {
		return RepositorySnapshotOf[T]{}, err
	}
	identity, err := collectGitIdentity(runner, repository, spec.OriginOverride)
	if err != nil {
		return RepositorySnapshotOf[T]{}, err
	}
	savedRefs, err := collectReviewRefs(runner, repository)
	if err != nil {
		return RepositorySnapshotOf[T]{}, err
	}
	// Move handoffs omit workspace payloads but still own the immutable base
	// needed to finalize the independently transferred destination checkout.
	managedBase, err := RemoteWorkspaceBase(runner, repository)
	if err != nil {
		return RepositorySnapshotOf[T]{}, err
	}
	var reviewBaselineRef *string
	if len(savedRefs) > 0 {
		scope, err := SessionStartScope(runner, repository)
		if err != nil {
			return RepositorySnapshotOf[T]{}, err
		}
		reviewBaselineRef = &scope
	}
	baseCommit := identity.headCommit
	if managedBase != nil {
		baseCommit = *managedBase
	}
	return RepositorySnapshotOf[T]{
		Metadata: core.RepositoryMetadata{
			// Every capture here is metadata only, whether or not it carries
			// refs: restore must never check out its commit into a checkout
			// other sessions or the user may be working in.
			ReviewRefsMetadataOnly: true,
			ReviewBaselineRef:      reviewBaselineRef,
			SavedRefs:              savedRefs,
			ID:                     spec.ID,
			RelativeDestination:    spec.RelativeDestination,
			Origin:                 identity.origin,
			PushURLs:               identity.pushURLs,
			RemoteWorkspace:        managedBase != nil,
			BaseCommit:             baseCommit,
			HeadCommit:             identity.headCommit,
			Branch:                 identity.branch,
		},
	}, nil
}

// CollectPlainDirectorySnapshot is a snapshot of a bare local session's
// directory when it is not a Git checkout.
//
// Nothing about the folder is captured: it is the user's own directory, not
// a managed checkout, so a restore never replaces its files. The metadata
// still names the directory so an archive describes the shape of the session
// it belongs to, and it carries no commit, so nothing claims Git provenance.
func CollectPlainDirectorySnapshot(spec *GitCollectionSpec) (RepositorySnapshot, error) {
	return collectPlainDirectorySnapshotWith[[]byte](spec)
}

func collectPlainDirectorySnapshotWith[T repositoryPayloadBody](spec *GitCollectionSpec) (RepositorySnapshotOf[T], error) {
	if err := ValidateComponent(spec.ID, "repository id"); err != nil {
		return RepositorySnapshotOf[T]{}, err
	}
	if err := validateArchiveRelativePath(spec.RelativeDestination); err != nil {
		return RepositorySnapshotOf[T]{}, err
	}
	if spec.OriginOverride != nil {
		return RepositorySnapshotOf[T]{}, errors.New("a plain project directory has no origin to override")
	}
	return RepositorySnapshotOf[T]{
		Metadata: core.RepositoryMetadata{
			ID:                  spec.ID,
			RelativeDestination: spec.RelativeDestination,
			PlainDirectory:      true,
		},
	}, nil
}

// checkoutLocation is a Git checkout, found from a directory somewhere
// inside it.
type checkoutLocation struct {
	topLevel string
	// subdirectory is the directory's path below topLevel; nil at the top
	// level.
	subdirectory *string
}

// notInGitRepositoryError is repositoryGit's failure for a directory that
// Git says is in no repository.
type notInGitRepositoryError struct{ error }

func (e notInGitRepositoryError) Unwrap() error { return e.error }

// localGitRunner is a runner whose Git runs on this computer, so the
// directory it ran in can be inspected here. runsHere also gives the context
// that ends the runner's commands.
//
//sumtype:decl
type localGitRunner interface {
	runsHere() (context.Context, bool)
}

func (g SystemGit) runsHere() (context.Context, bool) {
	if g.Context == nil {
		return context.Background(), true
	}
	return g.Context, true
}

// ReadGitRepositoryAbsence reads a failed Git command that runner ran in
// directory. Only a runner whose Git runs on this computer has the directory
// checked for a .git that Git skipped (core.ReadLocalGitRepositoryAbsence);
// any other runner's output is read alone.
func ReadGitRepositoryAbsence(runner GitCommandRunner, directory string, status int, stderr []byte) (core.GitRepositoryAbsence, error) {
	if local, ok := runner.(localGitRunner); ok {
		if ctx, here := local.runsHere(); here {
			return core.ReadLocalGitRepositoryAbsence(ctx, directory, status, stderr)
		}
	}
	return core.ReadGitRepositoryAbsence(status, stderr), nil
}

// LocalFileRead runs read, a read of this computer's file system made for
// the Git work of runner. When runner's commands end with a context, the read
// runs off the runtime (core.FileReadOffRuntime), so a caller whose context
// ends is not held by a file system that stopped answering: ending the
// context stops runner's Git, but not a stat or a symbolic link lookup. read
// is then left to finish alone, so it must touch nothing but the paths it
// reads. Its own error is returned with its value, so a read left behind
// fails quietly.
func LocalFileRead[T any](runner GitCommandRunner, name string, read func() (T, error)) (T, error) {
	local, ok := runner.(localGitRunner)
	if !ok {
		return read()
	}
	ctx, here := local.runsHere()
	if !here || ctx.Done() == nil {
		return read()
	}
	type outcome struct {
		value T
		err   error
	}
	result, err := core.FileReadOffRuntime(ctx, name, func() (outcome, error) {
		value, err := read()
		return outcome{value, err}, nil
	})
	if err != nil {
		return result.value, err
	}
	return result.value, result.err
}

// repositoryGit runs a Git command that needs a repository in directory. It
// fails with notInGitRepositoryError when Git says directory is in none.
func repositoryGit(runner GitCommandRunner, directory string, arguments []string, action string) ([]byte, error) {
	// Git translates the message that tells a directory in no repository
	// apart from one whose repository it cannot read.
	result, err := runner.Run(directory, &GitCommand{Arguments: arguments, Env: [][2]string{{"LC_ALL", "C"}}})
	if err != nil {
		return nil, err
	}
	if result.Status != 0 {
		failure := gitFailure(action, &result)
		absence, err := ReadGitRepositoryAbsence(runner, directory, result.Status, result.Stderr)
		if err != nil {
			return nil, err
		}
		if absence == core.GitRepositoryNone {
			return nil, notInGitRepositoryError{failure}
		}
		return nil, failure
	}
	return result.Stdout, nil
}

func locateCheckout(runner GitCommandRunner, directory string) (checkoutLocation, error) {
	// Each path is asked for alone: Git prints it as it is, followed by a
	// line break, and a name may hold line breaks too (#3297).
	output, err := repositoryGit(runner, directory, []string{"rev-parse", "--show-toplevel"},
		"locate the Git checkout's top level")
	if err != nil {
		return checkoutLocation{}, err
	}
	topLevel, err := gitOutputPath(output)
	if err != nil {
		return checkoutLocation{}, err
	}
	if !filepath.IsAbs(topLevel) {
		return checkoutLocation{}, fmt.Errorf("Git reported a relative checkout top level %s", topLevel)
	}
	// The prefix is empty at the top level.
	output, err = repositoryGit(runner, directory, []string{"rev-parse", "--show-prefix"},
		"locate the Git checkout's prefix")
	if err != nil {
		return checkoutLocation{}, err
	}
	prefix, err := gitOutputPath(output)
	if err != nil {
		return checkoutLocation{}, err
	}
	location := checkoutLocation{topLevel: topLevel}
	if subdirectory := gitCollectComponents(prefix); subdirectory != "" {
		if err := validateArchiveRelativePath(subdirectory); err != nil {
			return checkoutLocation{}, err
		}
		location.subdirectory = &subdirectory
	}
	return location, nil
}

type collectedGitIdentity struct {
	origin     string
	pushURLs   []string
	headCommit string
	branch     *string
}

// collectGitIdentity leaves headCommit empty when HEAD is unborn, as a
// snapshot does; branch then names the branch that has no commit.
func collectGitIdentity(runner GitCommandRunner, repository string, originOverride *string) (collectedGitIdentity, error) {
	headCommit, err := headOID(runner, repository)
	if err != nil {
		return collectedGitIdentity{}, fmt.Errorf("repository has no valid Git HEAD: %w", err)
	}
	var origin string
	if originOverride != nil {
		origin = core.RedactOriginCredentials(*originOverride)
	} else {
		output, err := runGit(runner, repository, []string{"remote", "get-url", "origin"}, nil)
		if err != nil {
			return collectedGitIdentity{}, err
		}
		if output.Status == 0 {
			text, err := trimOutput(output.Stdout, "read Git origin")
			if err != nil {
				return collectedGitIdentity{}, err
			}
			origin = core.RedactOriginCredentials(text)
		}
	}
	pushURLs, err := collectGitPushURLs(runner, repository)
	if err != nil {
		return collectedGitIdentity{}, err
	}
	// The full name, because `--short` prints heads/<name> when a tag or
	// another ref shares the branch's name (#3419).
	branchOutput, err := runGit(runner, repository, []string{"symbolic-ref", "--quiet", "HEAD"}, nil)
	if err != nil {
		return collectedGitIdentity{}, err
	}
	var branch *string
	switch branchOutput.Status {
	case 0:
		// A HEAD that names a ref outside refs/heads/ is on no branch, as
		// `git branch --show-current` reports, and is recorded detached at
		// its commit. headOID has refused one that names no commit.
		name, ok := strings.CutPrefix(strings.TrimSuffix(string(branchOutput.Stdout), "\n"), "refs/heads/")
		if !ok {
			break
		}
		// A checkpoint records HEAD's branch as JSON text.
		if !utf8.ValidString(name) {
			return collectedGitIdentity{}, fmt.Errorf("HEAD names branch %s, which is not UTF-8; rename it", core.RustOsStrDebug(name))
		}
		branch = &name
	case 1:
	default:
		return collectedGitIdentity{}, gitFailure("read Git branch", &branchOutput)
	}
	return collectedGitIdentity{origin: origin, pushURLs: pushURLs, headCommit: headCommit, branch: branch}, nil
}

// collectGitPushURLs reads only explicitly configured push destinations.
// `git remote get-url --push` falls back to the fetch URL when no push URL
// is configured, which would lose the distinction that lets a managed
// workspace keep its host's default push destination after restore.
func collectGitPushURLs(runner GitCommandRunner, repository string) ([]string, error) {
	output, err := runGit(runner, repository, []string{"config", "--local", "--get-all", "remote.origin.pushurl"}, nil)
	if err != nil {
		return nil, err
	}
	switch output.Status {
	case 0:
		text, err := gitDecodeUTF8(output.Stdout)
		if err != nil {
			return nil, fmt.Errorf("decode Git push URLs: %w", err)
		}
		var urls []string
		for _, url := range gitLines(text) {
			if strings.TrimSpace(url) == "" {
				continue
			}
			urls = append(urls, core.RedactOriginCredentials(strings.TrimSpace(url)))
		}
		return urls, nil
	case 1:
		return nil, nil
	default:
		return nil, gitFailure("read Git push URLs", &output)
	}
}

// RemoteWorkspaceBase reads the immutable launch base recorded on a managed
// network workspace. Returning nil for an absent or false marker keeps raw
// local DeltaFrom captures separate from the managed restore path.
func RemoteWorkspaceBase(runner GitCommandRunner, repository string) (*string, error) {
	output, err := runGit(runner, repository, []string{"config", "--local", "--bool", "--get", "mj.remoteWorkspace"}, nil)
	if err != nil {
		return nil, err
	}
	var marker string
	switch output.Status {
	case 0:
		if marker, err = trimOutput(output.Stdout, "read managed workspace marker"); err != nil {
			return nil, err
		}
	case 1:
		return nil, nil
	default:
		return nil, gitFailure("read managed workspace marker", &output)
	}
	if marker != "true" {
		return nil, nil
	}

	base, err := runGit(runner, repository, []string{"config", "--local", "--get", "mj.baseCommit"}, nil)
	if err != nil {
		return nil, err
	}
	if base.Status != 0 {
		return nil, fmt.Errorf("managed workspace is marked true but mj.baseCommit is missing: %v",
			gitFailure("read managed workspace base commit", &base))
	}
	commit, err := trimOutput(base.Stdout, "read managed workspace base commit")
	if err != nil {
		return nil, err
	}
	if commit == "" {
		return nil, errors.New("managed workspace is marked true but mj.baseCommit is empty")
	}
	return &commit, nil
}

// ManagedBaseIsAvailable reports whether the recorded managed base is an
// available commit in this checkout. A missing legacy object is distinct
// from a Git execution/storage failure.
func ManagedBaseIsAvailable(runner GitCommandRunner, repository string, base string) (bool, error) {
	output, err := runGit(runner, repository, []string{"rev-parse", "--verify", "--quiet", base + "^{commit}"}, nil)
	if err != nil {
		return false, err
	}
	switch output.Status {
	case 0:
		return true, nil
	case 1:
		return false, nil
	default:
		return false, gitFailure("inspect managed base object", &output)
	}
}

// MergeBase is the commit a GitHistoryModeDeltaFrom capture of baseRevision
// bundles from when HEAD has a commit: the merge base of HEAD and
// baseRevision. Nil when baseRevision does not resolve or shares no history
// with HEAD, which capture refuses as unresolvable.
func MergeBase(runner GitCommandRunner, repository string, baseRevision string) (*string, error) {
	base, err := runGit(runner, repository, []string{"rev-parse", "--verify", baseRevision}, nil)
	if err != nil {
		return nil, err
	}
	if base.Status != 0 {
		return nil, nil
	}
	commit, err := trimOutput(base.Stdout, "decode Git base revision")
	if err != nil {
		return nil, err
	}
	if commit == "" {
		return nil, nil
	}
	merged, err := runGit(runner, repository, []string{"merge-base", "HEAD", commit}, nil)
	if err != nil {
		return nil, err
	}
	switch merged.Status {
	case 0:
		text, err := trimOutput(merged.Stdout, "decode Git merge base")
		if err != nil {
			return nil, err
		}
		if text == "" {
			return nil, nil
		}
		return &text, nil
	case 1:
		return nil, nil
	default:
		return nil, gitFailure("find Git merge base", &merged)
	}
}

// HasOriginRefs is true when the repository has at least one of origin's
// remote-tracking refs (originObjects), the exclusion set every session
// delta is measured against.
func HasOriginRefs(runner GitCommandRunner, repository string) (bool, error) {
	objects, err := originObjects(runner, repository)
	return len(objects) > 0, err
}

// originObjects are what origin has, as last fetched: the objects of the
// remote-tracking refs that origin's fetch refspecs write from its branches
// and tags and that no other mapping can fill (TrackingRefFilter.Classify).
// The refspecs decide, not the path `refs/remotes/origin/`: a checkout can
// fetch origin elsewhere under `refs/remotes/`, leaving stale refs at that
// path, and a remote named, for example, origin/fork writes under it (#3013).
// Ref names, remote names and refspecs stay the bytes Git printed: none
// needs to be UTF-8, and one that is not origin's must not stop the listing.
func originObjects(runner GitCommandRunner, repository string) ([]string, error) {
	listed, err := gitBytes(runner, repository,
		[]string{"for-each-ref", "--format=%(refname)%00%(objectname)%00%(symref)", "refs/remotes/"},
		nil, "list origin refs")
	if err != nil {
		return nil, err
	}
	refs := map[string]string{}
	for _, line := range bytes.Split(listed, []byte{'\n'}) {
		if len(line) == 0 {
			continue
		}
		fields := bytes.Split(line, []byte{0})
		if len(fields) != 3 {
			return nil, errors.New("list origin refs: malformed Git ref listing")
		}
		// A symbolic ref, such as a remote's cached HEAD, holds no object of
		// its own.
		if len(fields[2]) == 0 {
			refs[string(fields[0])] = string(fields[1])
		}
	}
	tracking, err := originTrackingObjects(runner, repository, refs)
	if err != nil {
		return nil, fmt.Errorf("list origin refs: %w", err)
	}
	return tracking.objects, nil
}

// ReadFetchRefspecs is every remote's fetch refspecs (core.ParseFetchRefspecs),
// as bytes.
func ReadFetchRefspecs(runner GitCommandRunner, checkout string) (map[string][]string, error) {
	output, err := runGit(runner, checkout, core.FetchRefspecsArgs(), nil)
	if err != nil {
		return nil, err
	}
	return core.ParseFetchRefspecs((*core.CommandOutput)(&output))
}

// worktreeReviewScopes is where linked worktrees scoped their review state,
// as `refs/mj/worktrees/<name>/review-baseline`.
const worktreeReviewScopes = "refs/mj/worktrees/"

// Tests replace sessionStartScopeSameDirectory to stall the read.
var sessionStartScopeSameDirectory = sameDirectory

// SessionStartScope is the name that scopes the session-start refs of the
// worktree `repository` is. It is a name only: the ref it spells is no
// longer written, and this reads and writes nothing in the repository.
//
// Every linked worktree shares its repository's refs, so a session's start
// ref is keyed by a hash of this name to keep one worktree's start from
// being taken as another's. The main worktree uses `refs/mj/review-baseline`;
// a linked worktree uses its own name under `refs/mj/worktrees/`.
func SessionStartScope(runner GitCommandRunner, repository string) (string, error) {
	gitDir, commonDir, err := gitDirectories(runner, repository)
	if err != nil {
		return "", err
	}
	same, err := LocalFileRead(runner, "Git directories", func() (bool, error) {
		return sessionStartScopeSameDirectory(gitDir, commonDir)
	})
	if err != nil {
		return "", err
	}
	if same {
		return "refs/mj/review-baseline", nil
	}
	// Path::file_name: the last component when it is a normal one.
	components := archivePathComponents(gitDir)
	if len(components) == 0 || components[len(components)-1].kind != archiveComponentNormal ||
		!utf8.ValidString(components[len(components)-1].text) {
		return "", fmt.Errorf("name the worktree of %s", gitDir)
	}
	return worktreeReviewScopes + components[len(components)-1].text + "/review-baseline", nil
}

// PushReviewBaseRef is the selected push review base for a worktree,
// separate from obsolete per-turn tree baselines and from repository-wide
// reviewed-tree receipts.
func PushReviewBaseRef(scope string) string {
	return "refs/mj/push-base/" + digestBytes([]byte(scope))
}

// PushReviewBaseStackedRef is a stacked review selection, scoped to its
// remote and worktree.
func PushReviewBaseStackedRef(scope string, remoteID string) (string, error) {
	if err := ValidateReviewRemoteID(remoteID); err != nil {
		return "", err
	}
	return "refs/mj/push-base-stacked/" + remoteID + "/" + digestBytes([]byte(scope)), nil
}

// MigrateReviewRef moves a legacy session-start ref without overwriting a
// concurrent initializer or deleting a legacy value that changed after it
// was read.
func MigrateReviewRef(runner GitCommandRunner, repository string, legacy string, reference string) error {
	current, err := runGit(runner, repository, []string{"show-ref", "--verify", "--quiet", reference}, nil)
	if err != nil {
		return err
	}
	if current.Status == 0 {
		return nil
	}
	old, err := runGit(runner, repository, []string{"rev-parse", "--verify", "--quiet", legacy}, nil)
	if err != nil {
		return err
	}
	if old.Status != 0 {
		return nil
	}
	object, err := trimOutput(old.Stdout, "read the legacy session-start ref")
	if err != nil {
		return err
	}
	// One Git transaction publishes the new ref and removes the old one only
	// if neither value changed. Failure is visible; no baseline is discarded.
	transaction := fmt.Sprintf("create %s %s\ndelete %s %s\n", reference, object, legacy, object)
	_, err = gitBytes(runner, repository, []string{"update-ref", "--stdin"}, []byte(transaction),
		"migrate the legacy session-start ref")
	return err
}

// gitOutputPath is the one path Git printed in output, without the line
// feed Git puts after it.
func gitOutputPath(output []byte) (string, error) {
	path, err := core.FromGitBytes(output)
	if err != nil {
		return "", err
	}
	return core.GitOutputLine(path), nil
}

// absoluteGitPath resolves Git's path output against repository without
// requiring --path-format (Git 2.31).
func absoluteGitPath(repository string, output []byte) (string, error) {
	path, err := gitOutputPath(output)
	if err != nil {
		return "", err
	}
	// std::path::absolute, which snapshot.rs uses as well.
	return core.AbsolutePath(gitJoin(repository, path))
}

// gitRevParsePath is the one path `git rev-parse arguments` prints, resolved
// against repository. Ask for one path per call: Git prints each as it is,
// followed by a line break, and a name may hold line breaks too (#3297).
func gitRevParsePath(runner GitCommandRunner, repository string, action string, arguments ...string) (string, error) {
	output, err := gitBytes(runner, repository, slices.Concat([]string{"rev-parse"}, arguments), nil, action)
	if err != nil {
		return "", err
	}
	return absoluteGitPath(repository, output)
}

// gitDirectory is the worktree's own Git directory.
func gitDirectory(runner GitCommandRunner, repository string) (string, error) {
	return gitRevParsePath(runner, repository, "locate the Git directory", "--absolute-git-dir")
}

// gitCommonDirectory is the repository's common Git directory, which is the
// worktree's own in the main worktree.
func gitCommonDirectory(runner GitCommandRunner, repository string) (string, error) {
	return gitRevParsePath(runner, repository, "locate the common Git directory", "--git-common-dir")
}

// gitDirectories returns both.
func gitDirectories(runner GitCommandRunner, repository string) (gitDir string, commonDir string, err error) {
	if gitDir, err = gitDirectory(runner, repository); err != nil {
		return "", "", err
	}
	if commonDir, err = gitCommonDirectory(runner, repository); err != nil {
		return "", "", err
	}
	return gitDir, commonDir, nil
}

func sameDirectory(left string, right string) (bool, error) {
	canonicalLeft, err := core.Canonicalize(left)
	if err != nil {
		return false, fmt.Errorf("resolve %s: %w", left, err)
	}
	canonicalRight, err := core.Canonicalize(right)
	if err != nil {
		return false, fmt.Errorf("resolve %s: %w", right, err)
	}
	return canonicalLeft == canonicalRight, nil
}

// scratchIndex is a scratch index of its own for one capture or merge,
// named to Git through `GIT_INDEX_FILE`, so the repository's real index,
// working tree and HEAD are never touched.
//
// The file lives in the Git directory and is removed by close, which every
// owner defers so it runs on every exit path (Rust: Drop); leaving it behind
// would grow the Git directory by one file per review.
type scratchIndex struct {
	path string
}

func scratchIndexCreate(runner GitCommandRunner, repository string) (*scratchIndex, error) {
	gitDir, err := gitDirectory(runner, repository)
	if err != nil {
		return nil, fmt.Errorf("locate the Git directory for a review capture: %w", err)
	}
	index, err := os.CreateTemp(gitDir, "hel-review-index-*")
	if err != nil {
		return nil, fmt.Errorf("create a scratch Git index in %s: %w", gitDir, err)
	}
	// Git wants to create the index itself; an existing empty file is read
	// as a corrupt index.
	path := index.Name()
	_ = index.Close()
	removeTemporaryGitIndex(path)
	return &scratchIndex{path: path}, nil
}

// close removes the scratch index and its sidecars, if Git wrote any. Owners
// defer it after Git calls return, so a killed process group is already
// reaped. A failure is ignored, as Rust's TempPath drop ignores it.
func (s *scratchIndex) close() {
	removeTemporaryGitIndex(s.path)
}

func (s *scratchIndex) env() [][2]string {
	return [][2]string{{"GIT_INDEX_FILE", s.path}}
}

func (s *scratchIndex) run(runner GitCommandRunner, repository string, arguments []string, stdin []byte, action string) ([]byte, error) {
	return gitSuccess(runner, repository, &GitCommand{Arguments: arguments, Stdin: stdin, Env: s.env()}, action)
}

func (s *scratchIndex) writeTree(runner GitCommandRunner, repository string) (string, error) {
	output, err := s.run(runner, repository, []string{"write-tree"}, nil, "write the review capture tree")
	if err != nil {
		return "", err
	}
	tree, err := trimOutput(output, "decode the review capture tree id")
	if err != nil {
		return "", err
	}
	if tree == "" {
		return "", errors.New("git write-tree produced no tree id")
	}
	return tree, nil
}

// ReviewPoint is the tree a review point names, the commit HEAD was at when
// it was taken, where that sits in HEAD's reflog, the turn's commits no
// review has seen yet, and the session that took it.
type ReviewPoint struct {
	Tree string
	// Head is nil for an unborn branch, and for a bare tree id pinned by a
	// release that did not record HEAD.
	Head *string
	// Reflog is nil for a point recorded by a release that did not record
	// it, and for one taken while HEAD's reflog did not end at Head.
	Reflog *ReflogAnchor
	// Pending are commits the turn made that were not in the workspace when
	// this point was captured, such as work committed on a branch it then
	// left. A later review still counts them as the turn's.
	Pending []string
	// Session is nil for a point recorded by a release that did not record
	// it.
	Session *string
}

// ReflogAnchor is where a review point sits in its worktree's HEAD reflog:
// how many entries the reflog held when the point was taken, and the time of
// the newest one.
//
// Entries expire only from the oldest end, so the count finds the entry even
// when one second holds several entries for one commit; the time finds it
// again after expiry has shifted the count.
type ReflogAnchor struct {
	Entries int
	// Timestamp is nil when the reflog was empty.
	Timestamp *int64
}

// RecordReviewPoint records `point` as one Git object and returns its id:
// the id a review hands on as its capture and later pins as a baseline.
//
// The object is an annotated tag pointing at the tree, with one line per
// field as its message: `head <commit>`, `reflog <entries> [<timestamp>]`,
// one `pending <commit>` per pending commit, and `session <id>`. The tree and
// its commit are one fact, so they travel as one id, and the session lets a
// pin say whose it is. A tag is still a tree-ish, so `git diff`,
// `git ls-tree` and `^{tree}` read it exactly as they read the bare tree ids
// earlier releases stored, with no change to the controller's records or the
// relay protocol. Unlike a commit, a tag pointing at a tree does not appear
// in `git log --all`. The fixed tagger and date make equal captures equal
// ids.
func RecordReviewPoint(runner GitCommandRunner, repository string, point *ReviewPoint) (string, error) {
	var tag strings.Builder
	fmt.Fprintf(&tag, "object %s\ntype tree\ntag mjolnir-review-point\n"+
		"tagger Mjolnir <mjolnir@localhost> 0 +0000\n\n", point.Tree)
	if point.Head != nil {
		fmt.Fprintf(&tag, "head %s\n", *point.Head)
	}
	if anchor := point.Reflog; anchor != nil {
		fmt.Fprintf(&tag, "reflog %d", anchor.Entries)
		if anchor.Timestamp != nil {
			fmt.Fprintf(&tag, " %d", *anchor.Timestamp)
		}
		tag.WriteByte('\n')
	}
	for _, commit := range point.Pending {
		fmt.Fprintf(&tag, "pending %s\n", commit)
	}
	if point.Session != nil {
		fmt.Fprintf(&tag, "session %s\n", *point.Session)
	}
	output, err := gitBytes(runner, repository, []string{"mktag"}, []byte(tag.String()), "record the review point")
	if err != nil {
		return "", err
	}
	return trimOutput(output, "decode the review point id")
}

// ReadReviewPoint reads a review point, or a bare tree id from an earlier
// release as a point with no recorded HEAD.
func ReadReviewPoint(runner GitCommandRunner, repository string, id string) (ReviewPoint, error) {
	kindOutput, err := gitBytes(runner, repository, []string{"cat-file", "-t", id}, nil, "read the review point type")
	if err != nil {
		return ReviewPoint{}, err
	}
	kind, err := trimOutput(kindOutput, "decode the review point type")
	if err != nil {
		return ReviewPoint{}, err
	}
	switch kind {
	case "tree":
		return ReviewPoint{Tree: id}, nil
	case "tag":
	default:
		return ReviewPoint{}, fmt.Errorf("review point %s is a %s, not a tag or tree", id, kind)
	}
	tagOutput, err := gitBytes(runner, repository, []string{"cat-file", "tag", id}, nil, "read the review point")
	if err != nil {
		return ReviewPoint{}, err
	}
	tag := gitFromUTF8Lossy(tagOutput)
	header, message, found := strings.Cut(tag, "\n\n")
	if !found {
		header, message = tag, ""
	}
	field := func(text string, name string) *string {
		for _, line := range gitLines(text) {
			if value, ok := strings.CutPrefix(line, name); ok {
				return &value
			}
		}
		return nil
	}
	if kind := field(header, "type "); kind == nil || *kind != "tree" {
		return ReviewPoint{}, fmt.Errorf("review point %s does not name a tree", id)
	}
	tree := field(header, "object ")
	if tree == nil {
		return ReviewPoint{}, fmt.Errorf("review point %s names no object", id)
	}
	// An anchor that does not parse is treated as absent, which makes the
	// next review diff the whole tree rather than misattribute.
	var reflog *ReflogAnchor
	if anchor := field(message, "reflog "); anchor != nil {
		reflog = parseReflogAnchor(*anchor)
	}
	var pending []string
	for _, line := range gitLines(message) {
		if commit, ok := strings.CutPrefix(line, "pending "); ok {
			pending = append(pending, commit)
		}
	}
	return ReviewPoint{
		Tree:    *tree,
		Head:    field(message, "head "),
		Reflog:  reflog,
		Pending: pending,
		Session: field(message, "session "),
	}, nil
}

// parseReflogAnchor reads `<entries> [<timestamp>]`, or nil when it does not
// parse.
func parseReflogAnchor(anchor string) *ReflogAnchor {
	parts := strings.Fields(anchor)
	if len(parts) == 0 {
		return nil
	}
	entries, err := gitParseUint(parts[0], 63)
	if err != nil {
		return nil
	}
	result := &ReflogAnchor{Entries: int(entries)}
	if len(parts) > 1 {
		timestamp, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil {
			return nil
		}
		result.Timestamp = &timestamp
	}
	return result
}

// ReflogEntry is one entry of a worktree's HEAD reflog: the commit HEAD was
// set to, that commit's tree and parents, when, and the action Git recorded.
type ReflogEntry struct {
	Commit    string
	Tree      string
	Parents   []string
	Timestamp int64
	Message   string
}

// MovesOnly reports whether this entry only moved HEAD to a commit that
// already existed, as a checkout, reset, fast-forward, clone, or the start,
// end and `reset` steps of a rebase do, rather than recording a commit made
// in this worktree. `git rebase --rebase-merges` resets to its `onto` label
// between the branches it replays.
//
// Git names the action at the start of every message (`commit:`,
// `checkout: moving from …`, `merge topic: Fast-forward`, `rebase (pick):
// …`). A commit's own subject can only follow a `commit`, `cherry-pick`,
// `revert`, `am` or rebase action, so the moves are told apart by their
// action alone. A message this does not recognize, such as one written
// under a custom `GIT_REFLOG_ACTION`, counts as a commit made here: a review
// that covers too much is the safe way to be wrong.
func (e ReflogEntry) MovesOnly() bool {
	message := e.Message
	if strings.HasPrefix(message, "commit") {
		return false
	}
	action, rest, found := strings.Cut(message, ": ")
	if !found {
		action, rest = message, ""
	}
	if strings.HasPrefix(message, "checkout: moving from ") ||
		strings.HasPrefix(message, "reset: moving to ") ||
		strings.HasPrefix(message, "clone: from ") ||
		strings.HasPrefix(message, "branch: ") {
		return true
	}
	// `merge topic: Fast-forward` and `pull …: Fast-forward`. After
	// `cherry-pick` the same words could be a commit's subject, so
	// `cherry-pick --ff` counts as a commit.
	if (strings.HasPrefix(action, "merge ") || action == "pull" || strings.HasPrefix(action, "pull ")) &&
		archiveEqualFoldASCII(rest, "fast-forward") {
		return true
	}
	for _, step := range []string{"(start)", "(finish)", "(abort)", "(reset)"} {
		if strings.HasSuffix(action, step) {
			return true
		}
	}
	return false
}

// Amends reports whether this entry records an amend, which replaces the
// commit HEAD held before it.
func (e ReflogEntry) Amends() bool {
	return strings.HasSuffix(e.action(), "(amend)")
}

// Replays reports whether this entry records a commit replaying another
// one: a rebase step or a cherry-pick. Such a commit keeps the author, the
// authoring time and, unless it was reworded, the subject of the one it
// replays.
func (e ReflogEntry) Replays() bool {
	action := e.action()
	return strings.HasPrefix(action, "rebase") ||
		strings.Contains(action, "--rebase") ||
		strings.HasPrefix(action, "cherry-pick")
}

func (e ReflogEntry) action() string {
	action, _, _ := strings.Cut(e.Message, ": ")
	return action
}

// ReadHeadReflog is the worktree's HEAD reflog, oldest entry first, or no
// entries when HEAD has no reflog.
//
// A linked worktree has a HEAD reflog of its own, so this is the history of
// one checkout. `git log -g` shows the current commit as an entry even when
// the reflog is gone, so its existence is checked first.
func ReadHeadReflog(runner GitCommandRunner, repository string) ([]ReflogEntry, error) {
	exists, err := runGit(runner, repository, []string{"reflog", "exists", "HEAD"}, nil)
	if err != nil {
		return nil, err
	}
	switch exists.Status {
	case 0:
	case 1:
		return nil, nil
	default:
		return nil, gitFailure("check for a HEAD reflog", &exists)
	}
	output, err := gitBytes(runner, repository, []string{
		"log",
		"--walk-reflogs",
		"--no-abbrev",
		"--no-show-signature",
		"--date=raw",
		"-z",
		"--format=%H%x1f%T%x1f%P%x1f%gd%x1f%gs",
		"HEAD",
	}, nil, "read the HEAD reflog")
	if err != nil {
		return nil, err
	}
	var entries []ReflogEntry
	for _, raw := range bytes.Split(output, []byte{0}) {
		if len(raw) == 0 {
			continue
		}
		record := gitFromUTF8Lossy(raw)
		fields := strings.SplitN(record, "\x1f", 5)
		if len(fields) != 5 {
			return nil, fmt.Errorf("malformed HEAD reflog entry %s", gitRustDebugString(record))
		}
		commit, tree, parents, selector, message := fields[0], fields[1], fields[2], fields[3], fields[4]
		// `--date=raw` makes the selector `HEAD@{<seconds> <zone>}`.
		timestamp, ok := int64(0), false
		if _, rest, found := strings.Cut(selector, "{"); found {
			if words := strings.Fields(rest); len(words) > 0 {
				if seconds, err := strconv.ParseInt(words[0], 10, 64); err == nil {
					timestamp, ok = seconds, true
				}
			}
		}
		if !ok {
			return nil, fmt.Errorf("HEAD reflog selector %s has no time", gitRustDebugString(selector))
		}
		entries = append(entries, ReflogEntry{
			Commit:    strings.TrimSpace(commit),
			Tree:      tree,
			Parents:   gitFields(parents),
			Timestamp: timestamp,
			Message:   message,
		})
	}
	slices.Reverse(entries)
	return entries, nil
}

// TreeWithoutPaths is `tree` with `paths` removed, written as a new tree
// object through a scratch index. Paths `tree` does not hold are ignored.
func TreeWithoutPaths(runner GitCommandRunner, repository string, tree string, paths []string) (string, error) {
	scratch, err := scratchIndexCreate(runner, repository)
	if err != nil {
		return "", err
	}
	defer scratch.close()
	if _, err := scratch.run(runner, repository, []string{"read-tree", tree}, nil, "read the tree into a scratch index"); err != nil {
		return "", err
	}
	var stdin []byte
	for _, path := range paths {
		stdin = append(stdin, path...)
		stdin = append(stdin, 0)
	}
	if _, err := scratch.run(runner, repository, []string{"update-index", "--force-remove", "-z", "--stdin"}, stdin,
		"remove paths from the scratch index"); err != nil {
		return "", err
	}
	return scratch.writeTree(runner, repository)
}

// PinReviewTree points `reference` at `tree` so the capture survives garbage
// collection.
//
// A failure here is not fatal to a review -- the objects are still reachable
// until the next gc -- so the caller logs it rather than losing the capture.
func PinReviewTree(runner GitCommandRunner, repository string, reference string, tree string) error {
	_, err := gitBytes(runner, repository, []string{"update-ref", reference, tree}, nil, "pin the review capture tree")
	return err
}

// RecordReviewedTree records a clean review of `tree` at `commit`.
func RecordReviewedTree(runner GitCommandRunner, repository string, tree string, commit string) error {
	return PinReviewTree(runner, repository, "refs/mj/reviewed/"+tree, commit)
}

// ValidateReviewRemoteID validates a remote identity before embedding it in a
// Git ref.
func ValidateReviewRemoteID(id string) error {
	if id == "" {
		return errors.New("invalid review remote identity")
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !(c >= '0' && c <= '9') && !(c >= 'a' && c <= 'f') {
			return errors.New("invalid review remote identity")
		}
	}
	return nil
}

// RecordOverriddenTree records an overridden review of `tree` at `commit`. A
// push of the tree is allowed, but capture never takes the commit as the
// base of the next review.
func RecordOverriddenTree(runner GitCommandRunner, repository string, tree string, commit string) error {
	return PinReviewTree(runner, repository, "refs/mj/overridden/"+tree, commit)
}

// RecordStackedOverriddenTree records an override scoped to a non-default
// remote review base.
func RecordStackedOverriddenTree(runner GitCommandRunner, repository string, tree string, commit string, remoteID string) error {
	if err := ValidateReviewRemoteID(remoteID); err != nil {
		return err
	}
	return PinReviewTree(runner, repository, "refs/mj/overridden-stacked/"+remoteID+"/"+tree, commit)
}

// EmptyTreeID is the empty tree of this repository's object format, read
// from Git rather than hardcoded so a SHA-256 repository works as well as a
// SHA-1 one.
func EmptyTreeID(runner GitCommandRunner, repository string) (string, error) {
	output, err := runner.Run(repository, &GitCommand{Arguments: []string{"hash-object", "-t", "tree", "--stdin"}})
	if err != nil {
		return "", err
	}
	if output.Status != 0 {
		return "", gitFailure("compute the empty tree id", &output)
	}
	return trimOutput(output.Stdout, "decode the empty tree id")
}

// DiffBetweenTrees is the unified diff between two captured trees. A nil
// `base` diffs against the empty tree, which renders the whole capture as
// additions -- what a review wants the first time it runs in a repository.
// It ignores the user's display settings, some of which hide a change from a
// review (patchFormat).
func DiffBetweenTrees(runner GitCommandRunner, repository string, base *string, current string) (string, error) {
	var from string
	if base != nil {
		from = *base
	} else {
		empty, err := EmptyTreeID(runner, repository)
		if err != nil {
			return "", err
		}
		from = empty
	}
	patch, err := gitBytes(runner, repository,
		slices.Concat([]string{"diff-tree"}, patchFormat, []string{"-M", from, current}), nil,
		"diff the captured review trees")
	if err != nil {
		return "", err
	}
	return gitFromUTF8Lossy(patch), nil
}

// NumstatBetweenTrees is `git diff-tree --numstat -z` between two trees, with
// rename detection: one record per changed file, as Git emits it. A rename's
// record carries an empty path followed by the old and new paths; a binary
// file's counts are `-`. DiffBetweenTrees supplies the same comparison as a
// patch.
func NumstatBetweenTrees(runner GitCommandRunner, repository string, base string, current string) ([]byte, error) {
	return gitBytes(runner, repository,
		[]string{"diff-tree", "--numstat", "-z", "-M", "--no-ext-diff", "--ignore-submodules=none", base, current},
		nil, "count the captured review trees' changed lines per file")
}

type gitHistorySelection struct {
	// baseCommit is informational only; an empty string for session deltas.
	baseCommit string
	// bundle is what the committed bundle holds. Without tips, nothing has
	// to be sent.
	bundle gitRevisions
	// originExclusions are what origin has (originObjects) for a session
	// delta, which bound the linked worktrees' history too.
	originExclusions []string
}

// gitRevisions are the commits and objects reachable from tips and from no
// exclusion. A checkout can have thousands of refs, so Git reads the names
// from standard input: as arguments they outgrow the 32,767 characters
// Windows allows a command line (#2296).
type gitRevisions struct {
	// tips are `HEAD` and full ref names. A bundle lists them by these names.
	tips []string
	// branchesAndTags adds every local branch and tag to the tips.
	branchesAndTags bool
	// exclusions are commits, or tags that point at them.
	exclusions []string
}

// command is the Git command `verb` over the revisions.
func (r gitRevisions) command(verb ...string) GitCommand {
	arguments := append(slices.Clone(verb), "--stdin")
	if r.branchesAndTags {
		arguments = append(arguments, "--branches", "--tags")
	}
	return GitCommand{Arguments: arguments, Stdin: revisionInput(r.tips, r.exclusions)}
}

func (r gitRevisions) bundleCommand() GitCommand {
	return r.command("bundle", "create", "-")
}

// count is how many commits the revisions hold. Git counts 0 for an empty
// list of tips, which would read as "no commits to save", so that is an
// error here.
func (r gitRevisions) count(runner GitCommandRunner, repository string, action string) (uint64, error) {
	if len(r.tips) == 0 && !r.branchesAndTags {
		return 0, fmt.Errorf("%s: no revisions to count", action)
	}
	command := r.command("rev-list", "--count")
	counted, err := gitSuccess(runner, repository, &command, action)
	if err != nil {
		return 0, err
	}
	text, err := gitDecodeUTF8(counted)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", action, err)
	}
	count, err := gitParseUint(strings.TrimSpace(text), 64)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", action, err)
	}
	return count, nil
}

// collectReviewRefs keeps each ref name as the bytes Git prints, which need
// not be UTF-8, and refuses one it saves that is not.
func collectReviewRefs(runner GitCommandRunner, repository string) (map[string]string, error) {
	listed, err := gitBytes(runner, repository, []string{"for-each-ref", "--format=%(refname) %(objectname)", "refs/mj/"}, nil, "list review refs")
	if err != nil {
		return nil, err
	}
	var refs map[string]string
	for _, line := range gitLines(string(listed)) {
		name, oid, found := strings.Cut(line, " ")
		if !found {
			return nil, errors.New("malformed review ref")
		}
		// Old baseline pins are not carried: nothing reads them.
		if core.IsReviewBaselinePin(name) {
			continue
		}
		if refs == nil {
			refs = map[string]string{}
		}
		refs[name] = oid
	}
	return refs, refuseRefNamesThatAreNotUTF8(refs)
}

// refuseRefNamesThatAreNotUTF8 refuses the refs a checkpoint saves when any
// name is not UTF-8, naming each: the checkpoint records the names as JSON
// text, where encoding/json would write U+FFFD and restore a different ref.
func refuseRefNamesThatAreNotUTF8(refs map[string]string) error {
	var invalid []string
	for _, name := range gitSortedKeys(refs) {
		if !utf8.ValidString(name) {
			invalid = append(invalid, core.RustOsStrDebug(name))
		}
	}
	if len(invalid) > 0 {
		return fmt.Errorf("a checkpoint cannot record Git refs whose names are not UTF-8; rename or delete %s", strings.Join(invalid, ", "))
	}
	return nil
}

func includeReviewHistory(history *gitHistorySelection, refs map[string]string) {
	if len(refs) == 0 {
		return
	}
	history.bundle.tips = append(gitSortedKeys(refs), history.bundle.tips...)
}

type cloneRefState[B repositoryPayloadBody] struct {
	history       gitHistorySelection
	savedRefs     map[string]string
	stashStack    []core.SavedStashEntry
	operation     *collectedOperation[B]
	temporaryRefs []string
}

func collectCloneRefs[B repositoryPayloadBody](runner GitCommandRunner, repository string, base string, payloads capturePayloads[B]) (cloneRefState[B], error) {
	// An unfinished operation is part of the clone's work: it travels in the
	// snapshot, and its objects in the bundle, like a stash entry's.
	operation, err := operationCollect(runner, repository, payloads)
	if err != nil {
		return cloneRefState[B]{}, err
	}
	if _, err := gitText(runner, repository, []string{"rev-parse", "--verify", base + "^{commit}"}); err != nil {
		return cloneRefState[B]{}, fmt.Errorf("managed clone source commit is unavailable: %w", err)
	}
	listRefs := []string{
		"for-each-ref",
		"--format=%(refname) %(objectname) %(objecttype)",
		"refs/heads",
		"refs/tags",
		"refs/notes",
		"refs/mj/",
	}
	if operation != nil {
		listRefs = append(listRefs, operationRefNamespaces[:]...)
	}
	// Each name is kept as the bytes Git prints, which need not be UTF-8; only
	// a name the checkpoint saves must be.
	listed, err := gitBytesOwned(runner, repository, listRefs, "list the clone's refs")
	if err != nil {
		return cloneRefState[B]{}, err
	}
	var savedRefs map[string]string
	// A bundle must hold an annotated tag, or a tag of a tree or blob, even
	// when it holds no commit beyond the base.
	nonCommitTip := operation != nil && operation.carriesTags()
	for _, line := range gitLines(string(listed)) {
		name, object, found := strings.Cut(line, " ")
		if !found {
			return cloneRefState[B]{}, errors.New("malformed saved Git ref")
		}
		oid, kind, found := strings.Cut(object, " ")
		if !found || kind == "" {
			return cloneRefState[B]{}, fmt.Errorf("saved Git ref %s has no object type", name)
		}
		if oid == "" {
			return cloneRefState[B]{}, fmt.Errorf("saved Git ref %s has no object", name)
		}
		if core.IsReviewBaselinePin(name) {
			continue
		}
		if savedRefs == nil {
			savedRefs = map[string]string{}
		}
		savedRefs[name] = oid
		nonCommitTip = nonCommitTip || kind != "commit"
	}
	if err := refuseRefNamesThatAreNotUTF8(savedRefs); err != nil {
		return cloneRefState[B]{}, err
	}
	stash, err := readStash(runner, repository)
	if err != nil {
		return cloneRefState[B]{}, err
	}
	var stashStack []core.SavedStashEntry
	for _, entry := range stash {
		stashStack = append(stashStack, core.SavedStashEntry(entry))
	}
	var temporaryRefs []string
	captureID, err := core.NewSessionID()
	if err != nil {
		return cloneRefState[B]{}, err
	}
	refNames := gitSortedKeys(savedRefs)
	history, staged := func() (gitHistorySelection, error) {
		for index, entry := range stashStack {
			name := fmt.Sprintf("refs/mj-checkpoint/%s/stash/%08d", captureID, index)
			if _, err := gitBytes(runner, repository, []string{"update-ref", name, entry.Commit}, nil,
				"preserve stash entry for checkpoint bundle"); err != nil {
				return gitHistorySelection{}, err
			}
			temporaryRefs = append(temporaryRefs, name)
		}
		if operation != nil {
			if err := operation.carryObjects(runner, repository,
				fmt.Sprintf("refs/mj-checkpoint/%s/operation", captureID), &temporaryRefs); err != nil {
				return gitHistorySelection{}, err
			}
		}
		tips := []string{"HEAD"}
		tips = append(tips, refNames...)
		tips = append(tips, temporaryRefs...)
		revisions := gitRevisions{tips: tips, exclusions: []string{base}}
		count, err := revisions.count(runner, repository, "count clone-owned commits")
		if err != nil {
			return gitHistorySelection{}, err
		}
		selection := gitHistorySelection{baseCommit: base}
		if count > 0 || nonCommitTip {
			selection.bundle = revisions
		}
		return selection, nil
	}()
	if staged != nil {
		if err := removeTemporaryRefs(runner, repository, temporaryRefs); err != nil {
			return cloneRefState[B]{}, err
		}
		return cloneRefState[B]{}, staged
	}
	return cloneRefState[B]{
		history:       history,
		savedRefs:     savedRefs,
		stashStack:    stashStack,
		operation:     operation,
		temporaryRefs: temporaryRefs,
	}, nil
}

// removeTemporaryRefs removes the refs a capture made so the committed
// bundle carries stash entries and operation objects.
func removeTemporaryRefs(runner GitCommandRunner, repository string, names []string) error {
	// Every ref is attempted, so one failure leaves no others behind.
	var firstFailure error
	for _, name := range names {
		_, err := gitBytes(runner, repository, []string{"update-ref", "-d", name}, nil, "remove temporary checkpoint ref")
		if err != nil && firstFailure == nil {
			firstFailure = err
		}
	}
	return firstFailure
}

func selectGitHistory(runner GitCommandRunner, repository string, mode GitHistoryMode, headCommit string) (gitHistorySelection, error) {
	switch mode := mode.(type) {
	case GitHistoryModeCloneFrom:
		panic("unreachable: clone history has a separate ref collector")
	case GitHistoryModeSessionDelta:
		// Collection stays side-effect free; callers repair missing origin
		// refs before asking for a session delta.
		origin, err := originObjects(runner, repository)
		if err != nil {
			return gitHistorySelection{}, err
		}
		if len(origin) == 0 {
			return gitHistorySelection{}, errors.New("repository has no origin refs to delta against")
		}
		revisions := gitRevisions{tips: []string{"HEAD"}, exclusions: origin}
		count, err := revisions.count(runner, repository, "count committed delta")
		if err != nil {
			return gitHistorySelection{}, err
		}
		if count == 0 {
			return gitHistorySelection{originExclusions: origin}, nil
		}
		return gitHistorySelection{bundle: revisions, originExclusions: origin}, nil
	case GitHistoryModeDeltaFrom:
		if headCommit == "" {
			// The branch has no commit to save, and none to have merged the base.
			base, err := gitText(runner, repository, []string{"rev-parse", "--verify", string(mode) + "^{commit}"})
			if err != nil {
				return gitHistorySelection{}, fmt.Errorf("delta base %s is unresolvable: %w", string(mode), err)
			}
			return gitHistorySelection{baseCommit: base}, nil
		}
		baseCommit, err := MergeBase(runner, repository, string(mode))
		if err != nil {
			return gitHistorySelection{}, err
		}
		if baseCommit == nil {
			return gitHistorySelection{}, fmt.Errorf("delta base %s is unresolvable", string(mode))
		}
		revisions := gitRevisions{tips: []string{"HEAD"}, exclusions: []string{*baseCommit}}
		count, err := revisions.count(runner, repository, "count committed delta")
		if err != nil {
			return gitHistorySelection{}, err
		}
		selection := gitHistorySelection{baseCommit: *baseCommit}
		if count > 0 {
			selection.bundle = revisions
		}
		return selection, nil
	case GitHistoryModeNoBundle:
		return gitHistorySelection{baseCommit: headCommit}, nil
	default:
		return gitHistorySelection{}, fmt.Errorf("unknown Git history mode %T", mode)
	}
}

// patchCommand leaves the unmerged paths out of a patch. Git describes an
// unmerged path as "Unmerged path" or as a combined diff, neither of which
// `git apply` accepts. The operation capture carries those paths, so both
// patches leave them out and keep everything else, such as the files a merge
// staged cleanly.
//
// Git reads the paths from standard input: as arguments, the names of a few
// hundred outgrow the 32,767 characters Windows allows a command line
// (#2308). It reads one path from each line and drops a carriage return at
// the line's end, so a name it would change that way stays an argument.
// Windows allows no such name.
func patchCommand(arguments []string, unmergedPaths []string) GitCommand {
	command := GitCommand{Arguments: slices.Clone(arguments)}
	var lines []byte
	// Without it, Git refuses a revision that is also the name of a file.
	named := []string{"--"}
	for _, path := range unmergedPaths {
		exclusion := ":(exclude,literal)" + path
		if strings.Contains(path, "\n") || strings.HasSuffix(path, "\r") {
			named = append(named, exclusion)
		} else {
			lines = append(lines, exclusion+"\n"...)
		}
	}
	if len(lines) > 0 {
		command.Arguments = append(command.Arguments, "--stdin")
		command.Stdin = append([]byte("--\n"), lines...)
	}
	command.Arguments = append(command.Arguments, named...)
	return command
}

// patchFormat is how both patches of a checkpoint and the patch of a review
// are written, for diff-index and diff-tree. `git diff` would follow the
// user's display settings: diff.noprefix or color.ui=always make a patch `git
// apply` refuses, and a textconv driver or diff.submodule=log one that
// restores something else (#2315) or hides a change from reviewers (#2342).
// The commands used here ignore those settings; the flags cover
// submodule.<name>.ignore, which they do follow.
var patchFormat = []string{"-p", "--binary", "--no-ext-diff", "--ignore-submodules=none"}

// headTree is what the index of a checkout is compared with: the commit head,
// or the empty tree when head is empty because the branch has no commit.
func headTree(runner GitCommandRunner, repository string, head string) (string, error) {
	if head != "" {
		return head, nil
	}
	return EmptyTreeID(runner, repository)
}

// collectStagedPatch is the patch from head to the index. As in `git diff`,
// a file added with `git add -N` is not in the index yet.
func collectStagedPatch[B repositoryPayloadBody](runner GitCommandRunner, repository string, head string, unmergedPaths []string, payloads capturePayloads[B]) (B, error) {
	command := patchCommand(slices.Concat([]string{"diff-index", "--cached"}, patchFormat,
		[]string{"-M", "--ita-invisible-in-index", head}), unmergedPaths)
	return payloads.git(runner, repository, command, "collect staged Git patch")
}

// collectUnstagedPatch is the patch from the index to the working tree, which
// carries each changed file as its bytes on disk (raw_worktree.go).
func collectUnstagedPatch[B repositoryPayloadBody](runner GitCommandRunner, repository string, head string, unmergedPaths []string, payloads capturePayloads[B]) (B, error) {
	var empty B
	objects, err := objectQuarantineCreate(runner, repository)
	if err != nil {
		return empty, err
	}
	defer objects.close()
	index, work, err := unstagedTrees(runner, repository, head, unmergedPaths, objects.env)
	if err != nil {
		return empty, err
	}
	command := GitCommand{Arguments: slices.Concat([]string{"diff-tree"}, patchFormat, []string{"--no-renames", index, work}), Env: objects.env}
	return payloads.git(runner, repository, command, "collect unstaged Git patch")
}

// unstagedTrees is workingTrees with the unmerged paths left out of both
// trees. A file `git rm --cached` left on disk is in neither, because
// collectUntrackedTar carries it.
func unstagedTrees(runner GitCommandRunner, repository string, head string, unmergedPaths []string, env [][2]string) (index string, work string, err error) {
	temporary, err := privateIndex(runner, repository)
	if err != nil {
		return "", "", err
	}
	defer temporary.remove()
	if len(unmergedPaths) > 0 {
		var paths []byte
		for _, path := range unmergedPaths {
			paths = append(paths, path...)
			paths = append(paths, 0)
		}
		if _, err := gitSuccess(runner, repository, &GitCommand{
			Arguments: []string{"update-index", "--force-remove", "-z", "--stdin"}, Stdin: paths,
			Env: append([][2]string{{"GIT_INDEX_FILE", temporary.path}}, env...),
		}, "leave the unmerged paths out of the index tree"); err != nil {
			return "", "", err
		}
	}
	trees, err := workingTrees(runner, repository, temporary.path, head, nil, env)
	return trees.index, trees.work, err
}

// treePair is what workingTrees writes.
type treePair struct {
	index string
	work  string
	// filesChanged is whether a tracked file, not only a submodule, differs
	// between HEAD and the index or between the index and the disk.
	filesChanged bool
}

// workingTrees writes the index at privateIndex, which holds no unmerged path,
// and the working tree of checkout as trees. It leaves that index file holding
// the working tree. The new objects go where env says.
//
// The working tree is the index with every path Git reports changed recorded
// as it is on disk, and with the NUL-terminated paths of removed, which the
// index does not hold. Each changed file's blob is then replaced by its bytes
// on disk (rawWorktreeTree).
//
// Git decides that a tracked file is gone: nothing is at its path, a directory
// is, or the path leads through a file or a symbolic link, wherever the link
// leads. Such a path is only removed, and not looked up again. A lookup by
// `update-index --remove` fails below a link (#2476). `git stash create` has
// the same failure, and it keeps a file that a directory has replaced (#2477).
func workingTrees(runner GitCommandRunner, checkout string, privateIndex string, head string, removed []byte, env [][2]string) (treePair, error) {
	indexEnv := append([][2]string{{"GIT_INDEX_FILE", privateIndex}}, env...)
	private := func(arguments []string, stdin []byte, action string) ([]byte, error) {
		return gitSuccess(runner, checkout, &GitCommand{
			Arguments: arguments, Stdin: stdin, Env: indexEnv,
		}, action)
	}
	output, err := private([]string{"write-tree"}, nil, "write the index tree")
	if err != nil {
		return treePair{}, err
	}
	index, err := trimOutput(output, "decode the index tree id")
	if err != nil {
		return treePair{}, err
	}
	trees := treePair{index: index, work: index, filesChanged: len(removed) > 0}
	// Without the setting, Git also lists a file whose time alone changed. Only
	// the commit of a submodule is recorded. With `none`, Git also runs `status`
	// in each submodule, and fails if one has lost its Git directory.
	list := []string{"-c", "diff.autoRefreshIndex=true", "-c", "core.safecrlf=false", "diff", "--raw", "-z", "--no-renames", "--ignore-submodules=dirty"}
	onDisk, err := gitScanTracked(runner, checkout, &GitCommand{Arguments: list, Env: indexEnv}, "list the changed tracked files")
	if err != nil {
		return treePair{}, err
	}
	staged, err := private(append(list, "--cached", head, "--"), nil, "list the staged files")
	if err != nil {
		return treePair{}, err
	}
	unstagedRecords, err := diffRecords(onDisk.Stdout)
	if err != nil {
		return treePair{}, err
	}
	stagedRecords, err := diffRecords(staged)
	if err != nil {
		return treePair{}, err
	}
	var gone []byte
	present := slices.Clone(removed)
	listed := map[string]bool{}
	for _, record := range unstagedRecords {
		listed[string(record.path)] = true
		trees.filesChanged = trees.filesChanged || !record.submodule()
		if record.status == "D" {
			gone = append(append(gone, record.path...), 0)
		} else {
			present = append(append(present, record.path...), 0)
		}
	}
	// The scan can have skipped a file whose folder it could not search then.
	for _, change := range onDisk.changed {
		if listed[string(change.path)] {
			continue
		}
		listed[string(change.path)] = true
		trees.filesChanged = trees.filesChanged || !change.submodule
		if change.gone {
			gone = append(append(gone, change.path...), 0)
		} else {
			present = append(append(present, change.path...), 0)
		}
	}
	for _, record := range stagedRecords {
		trees.filesChanged = trees.filesChanged || !record.submodule()
		if record.status != "D" && !listed[string(record.path)] {
			present = append(append(present, record.path...), 0)
		}
	}
	if len(gone) == 0 && len(present) == 0 {
		return trees, nil
	}
	if len(gone) > 0 {
		if _, err := private([]string{"update-index", "--force-remove", "-z", "--stdin"}, gone,
			"record the tracked files that are gone"); err != nil {
			return treePair{}, err
		}
	}
	if len(present) > 0 {
		// core.safecrlf=true refuses to store a file whose line endings do not
		// survive the conversion. rawWorktreeTree keeps the bytes on disk.
		if _, err := private([]string{"-c", "core.safecrlf=false", "update-index", "--ignore-skip-worktree-entries", "-z", "--add", "--remove", "--stdin"}, present,
			"record the changed tracked files"); err != nil {
			return treePair{}, err
		}
	}
	if output, err = private([]string{"write-tree"}, nil, "write the working tree"); err != nil {
		return treePair{}, err
	}
	if trees.work, err = trimOutput(output, "decode the working tree id"); err != nil {
		return treePair{}, err
	}
	trees.work, err = rawWorktreeTree(runner, checkout, env, head, index, trees.work)
	return trees, err
}

// collectUntrackedTar carries the files on disk that the index does not hold:
// the untracked files Git does not ignore, unless untrackedFiles excludes
// them, and the files removedFiles lists.
func collectUntrackedTar[B repositoryPayloadBody](
	runner GitCommandRunner,
	repository string,
	untrackedFiles UntrackedFiles,
	linkedWorktrees map[string]struct{},
	progress func(GitSnapshotProgress) error,
	payloads capturePayloads[B],
) (B, error) {
	var empty B
	var untracked []byte
	if untrackedFiles != UntrackedFilesExclude {
		listed, err := scanUntracked(runner, repository, nil)
		if err != nil {
			return empty, err
		}
		if listed.skipped != "" {
			return empty, &unreadableCheckoutError{Checkout: repository, Folders: []string{"./"}, Problems: listed.skipped}
		}
		untracked = listed.files
	}
	removed, err := removedFiles(runner, repository, untracked)
	if err != nil {
		return empty, err
	}
	if removed, err = withoutLinksOut(repository, removed); err != nil {
		return empty, err
	}
	if untrackedFiles == UntrackedFilesExclude && len(removed) == 0 {
		return empty, nil
	}
	untracked = append(untracked, removed...)
	return payloads.write(func(output io.Writer) error {
		return writeUntrackedTar(repository, untracked, linkedWorktrees, progress, output)
	})
}

// windowsCommandLineLimit is the length of the longest command line
// CreateProcess accepts, including its closing NUL.
const windowsCommandLineLimit = 32767

// removedFiles lists the files on disk that HEAD holds and the index does
// not, NUL-terminated and without those already in listed. `git rm --cached`
// leaves such a file. Until that removal is committed the file is part of the
// change in progress and HEAD holds only its old contents, so it is kept even
// when it is ignored or untracked files are excluded.
func removedFiles(runner GitCommandRunner, repository string, listed []byte) ([]byte, error) {
	output, err := gitBytes(runner, repository,
		[]string{"diff", "--cached", "--diff-filter=D", "--name-only", "-z", "--no-renames", "--ignore-submodules=none"}, nil,
		"list the files removed from the index")
	if err != nil {
		return nil, err
	}
	candidates := map[string]bool{}
	for _, raw := range snapshotNonEmptyFields(output, 0) {
		candidates[string(raw)] = true
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	for _, raw := range snapshotNonEmptyFields(listed, 0) {
		delete(candidates, string(raw))
	}
	// Most removed files are gone from disk, and the files of a directory that
	// took a path were never tracked. Git decides about the rest: a path can
	// also lead through a link or into another repository.
	maps.DeleteFunc(candidates, func(raw string, _ bool) bool {
		relative, err := core.FromGitBytes([]byte(raw))
		if err != nil {
			// The name is not one a file on this system can have.
			return true
		}
		metadata, err := os.Lstat(gitJoin(repository, relative))
		return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || err == nil && metadata.IsDir()
	})
	if len(candidates) == 0 {
		return nil, nil
	}
	// Git 2.43 ls-files has no --pathspec-from-file. Keep each scan scoped
	// to removed paths so unrelated unreadable folders cannot block it.
	// Allow for quoting to double the command line length.
	// The walk's command line without its pathspecs.
	arguments := []string{"--literal-pathspecs", "ls-files", "--others", "-z", "--"}
	paths := slices.Sorted(maps.Keys(candidates))
	var removed []byte
	for len(paths) > 0 {
		budget := windowsCommandLineLimit/2 - len(strings.Join(arguments, "   "))
		n := 0
		for _, path := range paths {
			budget -= len(path) + 3
			if budget <= 0 && n > 0 {
				break
			}
			n++
		}
		output, skipped, err := walkUntracked(runner, repository, []string{"--literal-pathspecs"}, []string{"-z"}, paths[:n], nil, "find the removed files left on disk")
		if err != nil {
			return nil, err
		}
		if skipped != "" {
			// No lookup finds a folder that can be searched but not listed,
			// which the walk skips too, so then the checkout is named.
			folders := unsearchableFolders(repository, paths[:n])
			if len(folders) == 0 {
				folders = []string{"./"}
			}
			return nil, &unreadableCheckoutError{Checkout: repository, Folders: folders, Problems: skipped}
		}
		for _, raw := range snapshotNonEmptyFields(output.Stdout, 0) {
			if candidates[string(raw)] {
				removed = append(append(removed, raw...), 0)
			}
		}
		paths = paths[n:]
	}
	return removed, nil
}

// withoutLinksOut is removed, from removedFiles, without its symbolic links out
// of the checkout, which the restore of an untracked file refuses. The capture
// stops at an untracked one, which the user can ignore. These are already
// ignored or excluded, so the capture leaves them out, as it does an ignored
// link once the removal is committed (#2372).
func withoutLinksOut(repository string, removed []byte) ([]byte, error) {
	var kept []byte
	for _, raw := range snapshotNonEmptyFields(removed, 0) {
		relative, err := core.FromGitBytes(raw)
		if err != nil {
			return nil, err
		}
		if target, err := os.Readlink(gitJoin(repository, relative)); err == nil {
			if err := ValidateSymlinkTarget(relative, target); err != nil {
				slog.Warn("checkpoint leaves out a symbolic link removed from the index",
					"repository", repository, "path", relative, "link_target", target, "error", err)
				continue
			}
		}
		kept = append(append(kept, raw...), 0)
	}
	return kept, nil
}

func collectGitContents[B repositoryPayloadBody](
	runner GitCommandRunner,
	checkout *checkoutLocation,
	spec *GitCollectionSpec,
	identity collectedGitIdentity,
	history gitHistorySelection,
	unmergedPaths []string,
	untrackedFiles UntrackedFiles,
	linkedWorktrees map[string]struct{},
	progress func(GitSnapshotProgress) error,
	payloads capturePayloads[B],
) (RepositorySnapshotOf[B], error) {
	repository := checkout.topLevel
	head, err := headTree(runner, repository, identity.headCommit)
	if err != nil {
		return RepositorySnapshotOf[B]{}, err
	}
	// These commands only inspect repository state and produce independent
	// payloads, so they run at once, including when several repositories are
	// being collected at once.
	var committedBundle, stagedPatch, unstagedPatch, untrackedTar B
	var bundleErr, stagedErr, unstagedErr, untrackedErr error
	var group sync.WaitGroup
	group.Go(func() {
		if len(history.bundle.tips) > 0 {
			committedBundle, bundleErr = payloads.git(runner, repository,
				history.bundle.bundleCommand(), "create committed delta bundle")
		}
	})
	group.Go(func() { stagedPatch, stagedErr = collectStagedPatch(runner, repository, head, unmergedPaths, payloads) })
	group.Go(func() {
		unstagedPatch, unstagedErr = collectUnstagedPatch(runner, repository, head, unmergedPaths, payloads)
	})
	group.Go(func() {
		untrackedTar, untrackedErr = collectUntrackedTar(runner, repository, untrackedFiles, linkedWorktrees,
			progress, payloads)
	})
	group.Wait()
	for _, err := range []error{bundleErr, stagedErr, unstagedErr, untrackedErr} {
		if err != nil {
			return RepositorySnapshotOf[B]{}, err
		}
	}

	return RepositorySnapshotOf[B]{
		Metadata: core.RepositoryMetadata{
			ID:                   spec.ID,
			RelativeDestination:  spec.RelativeDestination,
			CheckoutSubdirectory: checkout.subdirectory,
			Origin:               identity.origin,
			PushURLs:             identity.pushURLs,
			BaseCommit:           history.baseCommit,
			HeadCommit:           identity.headCommit,
			Branch:               identity.branch,
		},
		CommittedBundle: committedBundle,
		StagedPatch:     stagedPatch,
		UnstagedPatch:   unstagedPatch,
		UntrackedTar:    untrackedTar,
	}, nil
}

// linkedWorktreeDirectory is a linked worktree of the captured repository
// that lives inside the captured checkout.
type linkedWorktreeDirectory struct {
	// relative is the directory below the checkout's top level.
	relative string
	// directory is the directory, with symbolic links resolved.
	directory string
	external  bool
}

// preparedWorktree is a linked worktree whose state has been read and whose
// commits are held by temporary refs.
type preparedWorktree[B repositoryPayloadBody] struct {
	location   linkedWorktreeDirectory
	headCommit string
	branch     *string
	lockReason *string
	operation  *collectedOperation[B]
}

// unquoteGitPath decodes a Git C-quoted path, including octal-escaped native
// bytes.
func unquoteGitPath(path []byte) (string, error) {
	quoted, ok := bytes.CutPrefix(path, []byte(`"`))
	if !ok {
		return core.FromGitBytes(path)
	}
	quoted, ok = bytes.CutSuffix(quoted, []byte(`"`))
	if !ok {
		return "", errors.New("unterminated quoted worktree path")
	}
	var decoded []byte
	for len(quoted) > 0 {
		b := quoted[0]
		quoted = quoted[1:]
		if b != '\\' {
			decoded = append(decoded, b)
			continue
		}
		if len(quoted) == 0 {
			return "", errors.New("incomplete worktree path escape")
		}
		escape := quoted[0]
		quoted = quoted[1:]
		switch {
		case escape == 'a':
			decoded = append(decoded, 7)
		case escape == 'b':
			decoded = append(decoded, 8)
		case escape == 't':
			decoded = append(decoded, '\t')
		case escape == 'n':
			decoded = append(decoded, '\n')
		case escape == 'v':
			decoded = append(decoded, 11)
		case escape == 'f':
			decoded = append(decoded, 12)
		case escape == 'r':
			decoded = append(decoded, '\r')
		case escape == '\\' || escape == '"':
			decoded = append(decoded, escape)
		case escape >= '0' && escape <= '7':
			if len(quoted) < 2 || quoted[0] < '0' || quoted[0] > '7' || quoted[1] < '0' || quoted[1] > '7' {
				return "", errors.New("invalid octal worktree path escape")
			}
			value := uint16(escape-'0')*64 + uint16(quoted[0]-'0')*8 + uint16(quoted[1]-'0')
			quoted = quoted[2:]
			if value > 0xff {
				return "", errors.New("worktree path octal escape exceeds one byte")
			}
			decoded = append(decoded, byte(value))
		default:
			return "", errors.New("invalid worktree path escape")
		}
	}
	return core.FromGitBytes(decoded)
}

// worktreeRegistration is a folder in a Git directory's worktrees folder,
// which Git reads as the registration of a linked worktree.
type worktreeRegistration struct {
	// admin is the registration's folder.
	admin string
	// gitdir is its gitdir file without the final newline: where the
	// worktree's .git is. missing is set when there is no gitdir file, or
	// it is not a file.
	gitdir  []byte
	missing bool
}

// readWorktreeRegistrations reads the registrations in gitDir's worktrees
// folder, as Git does: an entry that is not a folder, or a link to one, holds
// no gitdir file and is not one. It is the one reader of the folder, so every
// reader of the registrations agrees which ones cannot be read.
//
// A registration whose gitdir cannot be read is left out of `git worktree
// list`, which hides whether, and where, it is a worktree that may hold work.
// Those come back in unreadable with the reason, as the folders that refuse:
// the registration, or the worktrees folder when it cannot be listed or
// searched and so hides them all. A registration is named by its entry in
// the worktrees folder, even when that entry is a link.
func readWorktreeRegistrations(gitDir string) (registrations []worktreeRegistration, unreadable map[string]error, err error) {
	folder := filepath.Join(gitDir, "worktrees")
	entries, err := os.ReadDir(folder)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, nil, nil
	case errors.Is(err, fs.ErrPermission):
		return nil, map[string]error{folder: err}, nil
	case err != nil:
		return nil, nil, fmt.Errorf("list worktree registrations: %w", err)
	}
	refuse := func(admin string, err error) {
		if unreadable == nil {
			unreadable = map[string]error{}
		}
		unreadable[admin] = err
	}
	for _, entry := range entries {
		if !entry.IsDir() && !core.ModeIsLink(entry.Type()) {
			continue
		}
		// Git follows a link. One that leads nowhere, in a loop, or to
		// something that is not a folder is not a registration; one whose way
		// cannot be searched may hide one.
		admin := filepath.Join(folder, entry.Name())
		reg, err := readWorktreeRegistration(admin)
		switch {
		case err == nil:
			if reg.admin != "" {
				registrations = append(registrations, reg)
			}
		case errors.Is(err, fs.ErrPermission):
			if _, err := os.Lstat(admin); errors.Is(err, fs.ErrPermission) {
				// The worktrees folder cannot be searched, which hides them all.
				return nil, map[string]error{folder: err}, nil
			}
			refuse(admin, err)
		default:
			return nil, nil, fmt.Errorf("read worktree registration: %w", err)
		}
	}
	return registrations, unreadable, nil
}

// A zero registration means the entry is not a directory. Git ignores a
// missing or non-regular gitdir, but a requested relink must report it.
func readWorktreeRegistration(admin string) (worktreeRegistration, error) {
	info, err := os.Stat(admin)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || isNonRegistrationLinkError(err) {
			return worktreeRegistration{}, nil
		}
		return worktreeRegistration{}, err
	}
	if !info.IsDir() {
		return worktreeRegistration{}, nil
	}
	reg := worktreeRegistration{admin: admin, missing: true}
	file := filepath.Join(admin, "gitdir")
	info, err = os.Stat(file)
	if err == nil {
		if !info.Mode().IsRegular() {
			return reg, nil
		}
		var raw []byte
		raw, err = os.ReadFile(file)
		if err == nil {
			reg.gitdir = bytes.TrimSuffix(raw, []byte("\n"))
			reg.missing = false
			return reg, nil
		}
	}
	if errors.Is(err, fs.ErrNotExist) || isNonRegistrationLinkError(err) {
		return reg, nil
	}
	return reg, err
}

func (r worktreeRegistration) checkout(base string) (string, error) {
	recorded, err := r.recordedCheckout(base)
	if err != nil {
		return "", err
	}
	return physicalPath(recorded)
}

// recordedCheckout is the checkout the gitdir file names, as written: only a
// relative backlink is joined to base, and no link is followed.
func (r worktreeRegistration) recordedCheckout(base string) (string, error) {
	named, err := core.FromGitBytes(bytes.TrimRight(r.gitdir, "\r\n"))
	if err != nil {
		return "", err
	}
	if filepath.Base(named) != ".git" {
		return "", fmt.Errorf("invalid backlink in %s", filepath.Join(r.admin, "gitdir"))
	}
	if !gitPathIsAbsolute(named) {
		named = gitJoin(base, named)
	}
	return filepath.Dir(filepath.Clean(named)), nil
}

// unreadableRegistrationsError is the error for registrations in the
// checkout's common Git directory that cannot be read. Inside the checkout
// they are its unreadable folders; a Git directory outside it is not the
// checkout's to name, so it is refused plainly.
func unreadableRegistrationsError(repository string, topLevel string, commonDirectory string, unreadable map[string]error) error {
	var folders, problems []string
	outside := false
	for _, folder := range slices.Sorted(maps.Keys(unreadable)) {
		problems = append(problems, unreadable[folder].Error())
		relative, inside := gitStripPrefix(folder, topLevel)
		outside = outside || !inside
		folders = append(folders, relative)
	}
	if outside {
		return fmt.Errorf("Git cannot read linked worktree registrations in %s, so their worktrees cannot be found: %s; let the session's user read them with `chmod u+rwx`, or remove them",
			commonDirectory, strings.Join(problems, "\n"))
	}
	return &unreadableCheckoutError{Checkout: repository, Folders: folders, Problems: strings.Join(problems, "\n")}
}

// registeredWorktreePathsScoped reads registered checkout paths without
// pruning them. Old-Git path checks apply only inside the requested
// checkout.
func registeredWorktreePathsScoped(runner GitCommandRunner, repository string, scope worktreeScope) ([]string, error) {
	return registeredWorktreePaths(runner, repository, scope, true)
}

func registeredWorktreePathsForNotices(runner GitCommandRunner, repository string, scope worktreeScope) ([]string, error) {
	return registeredWorktreePaths(runner, repository, scope, false)
}

// registeredWorktreePaths returns the paths Git lists. Registrations that
// cannot be read are left out of the list and reported in an error, an
// *unreadableCheckoutError with the paths listed when they are in the
// checkout.
func registeredWorktreePaths(runner GitCommandRunner, repository string, scope worktreeScope, filterExternal bool) ([]string, error) {
	topLevel, err := core.Canonicalize(repository)
	if err != nil {
		return nil, fmt.Errorf("resolve %s: %w", repository, err)
	}
	gitDir, commonDirectory, err := gitDirectories(runner, repository)
	if err != nil {
		return nil, err
	}
	if commonDirectory, err = core.Canonicalize(commonDirectory); err != nil {
		return nil, err
	}
	if scope, err = ownedExternalScope(scope, commonDirectory, topLevel); err != nil {
		return nil, err
	}
	registrations, unreadable, err := readWorktreeRegistrations(commonDirectory)
	if err != nil {
		return nil, err
	}
	if gitDir, err = core.Canonicalize(gitDir); err != nil {
		return nil, err
	}
	// A linked checkout's own registration only leads back to the checkout,
	// even through a link.
	maps.DeleteFunc(unreadable, func(admin string, _ error) bool {
		resolved, err := core.Canonicalize(admin)
		return err == nil && checkpointPathEqual(resolved, gitDir)
	})
	var hidden error
	if len(unreadable) > 0 {
		hidden = unreadableRegistrationsError(repository, topLevel, commonDirectory, unreadable)
		if _, inside := errors.AsType[*unreadableCheckoutError](hidden); !inside {
			return nil, hidden
		}
	}
	listed, err := runGit(runner, repository, []string{"worktree", "list", "--porcelain", "-z"}, nil)
	if err != nil {
		return nil, err
	}
	const newlineError = "Git cannot list newline worktree paths; upgrade Git to 2.36 or newer"
	delimiter := byte(0)
	if listed.Status == 129 {
		// Older target Git rejects -z. Its line format cannot represent a
		// newline path, so inspect registration paths before interpreting
		// it.
		if strings.Contains(topLevel, "\n") {
			return nil, errors.New(newlineError)
		}
		for _, registration := range registrations {
			if registration.missing {
				continue
			}
			registered, err := core.FromGitBytes(registration.gitdir)
			if err != nil {
				return nil, err
			}
			checkout, ok := checkpointParent(registered)
			if !ok {
				return nil, errors.New("worktree registration has no checkout")
			}
			if !archivePathStartsWith(checkout, repository) && !archivePathStartsWith(checkout, topLevel) &&
				(scope == worktreeScopeInCloneOnly || checkpointExists(filepath.Join(registration.admin, "locked"))) {
				continue
			}
			if bytes.Contains(registration.gitdir, []byte("\n")) {
				return nil, errors.New(newlineError)
			}
		}
		if listed, err = runGit(runner, repository, []string{"worktree", "list", "--porcelain"}, nil); err != nil {
			return nil, err
		}
		delimiter = '\n'
	}
	if listed.Status != 0 {
		return nil, gitFailure("list linked worktrees", &listed)
	}
	var paths []string
	var stanzaPath *string
	locked := false
	lines := append(bytes.Split(listed.Stdout, []byte{delimiter}), nil)
	for _, line := range lines {
		if len(line) == 0 {
			if stanzaPath != nil {
				path := *stanzaPath
				stanzaPath = nil
				if !filterExternal || archivePathStartsWith(path, repository) || archivePathStartsWith(path, topLevel) ||
					(scope != worktreeScopeInCloneOnly && !locked) {
					paths = append(paths, path)
				}
			}
			locked = false
		} else if raw, ok := bytes.CutPrefix(line, []byte("worktree ")); ok {
			var path string
			if delimiter == '\n' {
				path, err = unquoteGitPath(raw)
			} else {
				path, err = core.FromGitBytes(raw)
			}
			if err != nil {
				return nil, err
			}
			stanzaPath = &path
		} else if bytes.Equal(line, []byte("locked")) || bytes.HasPrefix(line, []byte("locked ")) {
			locked = true
		}
	}
	return paths, hidden
}

// publicationRecordName names the record of a checkout's publication in its
// own Git directory, which a rename of the checkout carries with it.
const publicationRecordName = "mj-publication-worktrees"

// publicationRecordPath is where checkout keeps its publication record: in
// its `.git` directory, or for a linked worktree in the administrative
// directory its `.git` file names. False when checkout has neither. Git
// failing to read a `.git` file is an error: it may be a checkout this
// recovery just published.
func publicationRecordPath(runner GitCommandRunner, checkout string) (string, bool, error) {
	info, err := os.Lstat(filepath.Join(checkout, ".git"))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "", false, nil
	case err != nil:
		return "", false, err
	case info.IsDir():
		return filepath.Join(checkout, ".git", publicationRecordName), true, nil
	case info.Mode().IsRegular():
		gitDir, err := gitDirectory(runner, checkout)
		if err != nil {
			return "", false, err
		}
		return filepath.Join(gitDir, publicationRecordName), true, nil
	default:
		return "", false, nil
	}
}

const projectPublicationRecordName = "mj-project-publication-worktrees"

// A project directory moves without the staging clone's Git directory.
// Its record stays there until the survivor has repaired the nested links.
func projectPublicationRecord(runner GitCommandRunner, stage, staged string) (top, record string, err error) {
	stage, staged = filepath.Clean(stage), filepath.Clean(staged)
	if stage == staged || !archivePathStartsWith(staged, stage) {
		return "", "", nil
	}
	for top = filepath.Dir(staged); top != stage && top != filepath.Dir(top); top = filepath.Dir(top) {
		path, found, err := publicationRecordPath(runner, top)
		if err != nil {
			return "", "", err
		}
		if found {
			return top, filepath.Join(filepath.Dir(path), projectPublicationRecordName), nil
		}
	}
	return "", "", nil
}

func finishProjectPublication(runner GitCommandRunner, stage, staged, destination string) error {
	// A lost rename race leaves staged in place and destination is not ours.
	if _, err := os.Lstat(staged); err == nil || !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	_, record, err := projectPublicationRecord(runner, stage, staged)
	if err != nil || record == "" {
		return err
	}
	links, recorded, err := readProjectPublicationRecord(record)
	if err != nil || !recorded {
		return err
	}
	// `git worktree repair` would also rewrite, or fail on, every other
	// registration of the survivor, so only the recorded links are moved.
	survivor, err := gitCommonDirectory(runner, destination)
	if err != nil {
		return err
	}
	// A registration that cannot be read cannot be matched; it is another
	// worktree's problem, not this recovery's.
	registrations, _, err := readWorktreeRegistrations(survivor)
	if err != nil {
		return err
	}
	relative, err := relativeWorktreeLinks(runner, destination)
	if err != nil {
		return err
	}
	var missing []string
	for _, link := range links {
		directory := gitJoin(destination, link.relative)
		attached, err := link.attach(runner, directory, registrations, relative)
		if err != nil {
			return err
		}
		if !attached {
			missing = append(missing, directory)
		}
	}
	if len(missing) > 0 {
		slog.Warn("nested worktrees were not reattached; files were kept but Git links may break when staging is removed", "paths", missing)
	}
	return os.Remove(record)
}

// projectPublicationLink is a linked worktree nested in a published project
// directory: its path below the project and the bytes of the `.git` file
// that the staging clone wrote for it.
type projectPublicationLink struct {
	relative string
	gitFile  []byte
}

// attach points directory's `.git` file at the survivor's one registration
// of directory and reports whether directory now uses it. The recovered
// files come from the checkpoint, while HEAD, index, reflog and lock stay
// those of the survivor's registration, as the surviving root keeps its own
// for the project directory: replacing them would lose whatever was
// committed or staged there after the checkpoint (#3129 tracks telling the
// user). Only a `.git` file that still holds the bytes staging wrote is
// rewritten, so nothing is resolved from where the file has moved to, and a
// link someone else changed is left alone.
func (l projectPublicationLink) attach(runner GitCommandRunner, directory string, registrations []worktreeRegistration, relative relativeLinks) (bool, error) {
	canonical, err := core.Canonicalize(directory)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	admin := ""
	for _, registration := range registrations {
		if registration.missing {
			continue
		}
		base, err := core.Canonicalize(registration.admin)
		if err != nil {
			continue
		}
		if worktree, err := registration.checkout(base); err != nil || !core.HostPathEqual(worktree, canonical) {
			continue
		}
		if admin != "" {
			// Two registrations claim the directory; neither is chosen.
			return false, nil
		}
		admin = base
	}
	if admin == "" {
		return false, nil
	}
	if gitDir, err := gitDirectory(runner, directory); err == nil {
		if same, err := sameDirectory(gitDir, admin); err != nil {
			return false, err
		} else if same {
			// An earlier attempt, or someone else, already linked it.
			return true, nil
		}
	}
	dotGit := filepath.Join(directory, ".git")
	if info, err := os.Lstat(dotGit); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	} else if !info.Mode().IsRegular() {
		return false, nil
	}
	current, err := os.ReadFile(dotGit)
	if err != nil {
		return false, err
	}
	if len(l.gitFile) == 0 || !bytes.Equal(current, l.gitFile) {
		return false, nil
	}
	err = publishWorktreePointer(runner, canonical, admin, relative.pointer, true)
	return err == nil, err
}

type relativeLinks struct{ pointer, backlink bool }

func relativeWorktreeLinks(runner GitCommandRunner, repository string) (relativeLinks, error) {
	enabled := func(key string) (bool, error) {
		out, err := runGit(runner, repository, []string{"config", "--type=bool", "--get", key}, nil)
		if err != nil {
			return false, err
		}
		if out.Status != 0 && out.Status != 1 {
			return false, gitFailure("read "+key, &out)
		}
		return strings.TrimSpace(string(out.Stdout)) == "true", nil
	}

	pointer, err := enabled("worktree.useRelativePaths")
	if err != nil || !pointer {
		return relativeLinks{}, err
	}
	// Git 2.43 ignores worktree.useRelativePaths and prunes a live worktree
	// with a relative backlink. Git 2.48+ marks support in the repository
	// with extensions.relativeWorktrees, which Git reads only when the
	// repository format version is at least 1.
	version, err := runGit(runner, repository, []string{"config", "--type=int", "--get", "core.repositoryFormatVersion"}, nil)
	if err != nil {
		return relativeLinks{}, err
	}
	if version.Status != 0 && version.Status != 1 {
		return relativeLinks{}, gitFailure("read core.repositoryFormatVersion", &version)
	}
	if number, err := strconv.Atoi(strings.TrimSpace(string(version.Stdout))); err != nil || number < 1 {
		return relativeLinks{pointer: true}, nil
	}
	backlink, err := enabled("extensions.relativeWorktrees")
	return relativeLinks{pointer: true, backlink: backlink}, err
}

// A moved relative link can now lead through a file instead of a directory.
func missingWorktreePath(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

// physicalPath resolves links in the surviving ancestor of a moved path.
func physicalPath(path string) (string, error) {
	resolved, err := core.Canonicalize(path)
	if err == nil || !missingWorktreePath(err) {
		return resolved, err
	}
	parent := filepath.Dir(path)
	if parent == path {
		return "", err
	}
	base, err := physicalPath(parent)
	if err != nil {
		return "", err
	}
	return filepath.Join(base, filepath.Base(path)), nil
}

// forgetReplacedWorktrees removes the registrations that restoring
// repository for publication replaces. A linked worktree staged for a
// missing destination shares its common Git directory with the
// registrations of the worktrees that were nested in the destination. Kept,
// each still holds its branch, so the restore would check the worktree out
// detached, and once the new one is relinked to the same path `git worktree
// prune` removes one of the two as a duplicate, often the live one (#3133).
// A restore in place removes those at the paths it restores itself
// (forgetMissingWorktrees).
func forgetReplacedWorktrees(runner GitCommandRunner, session string, workspaceRoot string, repository *core.RepositoryManifest, publications []CheckoutRecoveryPublication) error {
	if len(publications) == 0 || repository.Metadata.PlainDirectory {
		return nil
	}
	var nested []string
	for index := range repository.LinkedWorktrees {
		nested = append(nested, repository.LinkedWorktrees[index].Metadata.Path)
	}
	if delta := repository.Metadata.OriginDelta; delta != nil {
		for _, tree := range delta.Worktrees {
			nested = append(nested, tree.RelativePath)
		}
	}
	if len(nested) == 0 {
		return nil
	}
	staged, err := checkoutTopLevel(core.Join(workspaceRoot, repository.Metadata.RelativeDestination), &repository.Metadata)
	if err != nil {
		return err
	}
	published := slices.IndexFunc(publications, func(publication CheckoutRecoveryPublication) bool {
		return checkpointPathEqual(publication.StagedCheckout, staged)
	})
	if published < 0 {
		return nil
	}
	destination := publications[published].DestinationCheckout
	if _, err := os.Lstat(destination); !errors.Is(err, fs.ErrNotExist) {
		// Present, so nothing is published there.
		return err
	}
	root, err := physicalPath(destination)
	if err != nil {
		return err
	}
	var replaced []string
	for _, relative := range nested {
		if err := validateWorktreeRelativePath(relative); err != nil {
			return err
		}
		replaced = append(replaced, gitJoin(root, relative))
	}
	return forgetMissingWorktrees(runner, staged, &session, replaced)
}

// forgetMissingWorktrees removes the registrations in repository's common
// Git directory of the worktrees at paths, the paths a restore adds
// worktrees at, whose .git is gone: those Git calls missing. A registration
// is at a path when its gitdir file names that path's .git as written, as
// Git compares them to find a duplicate; no link is followed on either side,
// so a link cannot make another worktree's registration match. Git refuses to
// add a worktree at a path it still lists, and `worktree add -f` does not
// replace the registration when the folder above the path is gone too: Git
// 2.43 adds a second one, and `git worktree prune` then removes one of the
// two as a duplicate, often the live one (#3264).
//
// A locked registration is removed too: a legacy snapshot locks the new
// worktree again as it was captured, while an origin-delta snapshot records
// no worktree locks. Its HEAD commit is kept under a recovery ref, as the
// controller keeps the root's. One holding the repositories of its
// submodules is refused: they can hold the only copy of a commit or stash.
func forgetMissingWorktrees(runner GitCommandRunner, repository string, session *string, paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	common, err := gitCommonDirectory(runner, repository)
	if err != nil {
		return err
	}
	matched, err := registrationsNaming(common, paths)
	if err != nil {
		return err
	}
	// Every registration is checked before any is removed, so a refusal
	// leaves them all.
	type replacedRegistration struct{ admin, checkout, head string }
	var forget []replacedRegistration
	for _, registration := range matched {
		checkout := registration.checkout
		if live, err := ownsCheckout(checkout, registration.admin); err != nil || live {
			if err != nil {
				return err
			}
			continue
		}
		submodules := filepath.Join(registration.admin, "modules")
		if _, err := os.Lstat(submodules); err == nil {
			return fmt.Errorf("the missing worktree %s had submodules, whose Git repositories are still in %s and can hold unpushed commits or stashes; when you no longer need them, remove %s, then resume again",
				checkout, submodules, registration.admin)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		output, err := runGit(runner, repository, []string{"rev-parse", "--verify", "--quiet",
			"worktrees/" + filepath.Base(registration.admin) + "/HEAD^{commit}"}, nil)
		if err != nil {
			return err
		}
		head := ""
		switch output.Status {
		case 0:
			if head, err = trimOutput(output.Stdout, "decode the HEAD of a missing worktree"); err != nil {
				return err
			}
		case 1: // no commit yet
		default:
			return gitFailure("read the HEAD of a missing worktree", &output)
		}
		forget = append(forget, replacedRegistration{admin: registration.admin, checkout: checkout, head: head})
	}
	for _, registration := range forget {
		kept := ""
		if registration.head != "" {
			var err error
			if kept, err = pinSkippedSavedCommit(runner, repository, session, registration.head); err != nil {
				return err
			}
		}
		if err := core.RemoveDirAllChecked(registration.admin); err != nil {
			return fmt.Errorf("remove the registration of the missing worktree %s: %w", registration.checkout, err)
		}
		slog.Info("replaced the registration of a missing nested worktree", "worktree", registration.checkout,
			"registration", registration.admin, "recovery_ref", kept)
	}
	return nil
}

// namedRegistration is a registration with the checkout its gitdir file
// names.
type namedRegistration struct {
	worktreeRegistration
	checkout string
}

// registrationsNaming returns the registrations in the common Git directory
// whose gitdir file names a worktree at one of paths as written
// (recordedCheckout). One that cannot be read is not one Git lists or prunes
// either.
func registrationsNaming(common string, paths []string) ([]namedRegistration, error) {
	registrations, _, err := readWorktreeRegistrations(common)
	if err != nil {
		return nil, err
	}
	var named []namedRegistration
	for _, registration := range registrations {
		if registration.missing {
			continue
		}
		base, err := core.Canonicalize(registration.admin)
		if err != nil {
			return nil, err
		}
		checkout, err := registration.recordedCheckout(base)
		if err != nil || !slices.ContainsFunc(paths, func(path string) bool { return core.HostPathEqual(path, checkout) }) {
			continue
		}
		named = append(named, namedRegistration{worktreeRegistration: registration, checkout: checkout})
	}
	return named, nil
}

// ownsCheckout is whether the worktree registered in admin is at checkout:
// its .git there is a file that names admin. Any other .git, such as another
// repository's reached through a link above checkout, is not this worktree.
// A path that leads nowhere, through a link loop too, reaches no worktree.
func ownsCheckout(checkout string, admin string) (bool, error) {
	unreachable := func(err error) bool { return missingWorktreePath(err) || isNonRegistrationLinkError(err) }
	_, contents, err := openGitFile(filepath.Join(checkout, ".git"))
	if unreachable(err) {
		return false, nil
	}
	if err != nil || contents == nil {
		return false, err
	}
	named, ok, err := gitFilePointer(contents)
	if err != nil || !ok || named == "" {
		return false, err
	}
	if !gitPathIsAbsolute(named) {
		// As the system resolves "..", through a link above checkout.
		canonical, err := core.Canonicalize(checkout)
		if unreachable(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		named = gitJoin(canonical, named)
	}
	same, err := sameDirectory(named, admin)
	if unreachable(err) {
		return false, nil
	}
	return same, err
}

// refuseRegisteredWorktreePath refuses to add a worktree at relative in
// checkout while a registration still names that path, such as that of a
// worktree that was there through a link the restore replaced. Git would
// refuse the path, or, when the folder above it is missing, register it a
// second time, and `git worktree prune` then removes one of the two, often
// the live one (#3264).
func refuseRegisteredWorktreePath(runner GitCommandRunner, checkout string, relative string) error {
	paths, err := nestedWorktreePaths(checkout, []string{relative})
	if err != nil {
		return err
	}
	common, err := gitCommonDirectory(runner, checkout)
	if err != nil {
		return err
	}
	claimed, err := registrationsNaming(common, paths)
	if err != nil || len(claimed) == 0 {
		return err
	}
	return fmt.Errorf("the worktree %s is still registered in %s, so it cannot be added there again; if you still need that worktree, move it back to %s, otherwise remove %s, then resume again",
		claimed[0].checkout, claimed[0].admin, claimed[0].checkout, claimed[0].admin)
}

// RelinkWorktrees repairs only the named worktrees after a rename.
// Paths are relative to the root moved from "from" to "to". An empty path names the root itself.
func RelinkWorktrees(runner GitCommandRunner, repository, from, to string, rels []string) error {
	if len(rels) == 0 {
		return nil
	}
	common, err := gitCommonDirectory(runner, repository)
	if err != nil {
		return err
	}
	relative, err := relativeWorktreeLinks(runner, repository)
	if err != nil {
		return err
	}
	common, err = core.Canonicalize(common)
	if err != nil {
		return err
	}
	to, err = core.Canonicalize(to)
	if err != nil {
		return err
	}
	from, err = physicalPath(from)
	if err != nil {
		return err
	}
	oldCommon := common
	if rel, err := filepath.Rel(to, common); err == nil && filepath.IsLocal(rel) {
		oldCommon = filepath.Join(from, rel)
	}
	folder := filepath.Join(common, "worktrees")
	oldFolder, err := physicalPath(filepath.Join(oldCommon, "worktrees"))
	if err != nil {
		return err
	}
	current, err := core.Canonicalize(folder)
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(folder)
	if err != nil {
		return err
	}
	move := worktreeMove{from: from, to: to, folder: folder, current: current, former: oldFolder, relative: relative}
	for _, entry := range entries {
		if core.ModeIsLink(entry.Type()) {
			move.aliases = append(move.aliases, entry.Name())
		}
	}
	for _, rel := range rels {
		if err := move.relink(runner, rel); err != nil {
			return fmt.Errorf("relink worktree %s: %w", filepath.Join(to, rel), err)
		}
	}
	return nil
}

type worktreeMove struct {
	from, to        string
	folder          string // Preserve entry names when publishing a gitfile.
	current, former string // Physical registration directories.
	aliases         []string
	relative        relativeLinks
}

func (m worktreeMove) relink(runner GitCommandRunner, rel string) error {
	dir, err := core.Canonicalize(filepath.Join(m.to, rel))
	if err != nil {
		return err
	}
	oldDir, err := physicalPath(filepath.Join(m.from, rel))
	if err != nil {
		return err
	}
	raw, err := stagedGitFile(dir)
	if err != nil {
		return err
	}
	pointer, ok, err := gitFilePointer(raw)
	if err != nil {
		return err
	}
	if !ok || pointer == "" {
		return fmt.Errorf("expected a linked worktree at %s", dir)
	}
	candidates := []string{pointer}
	if !gitPathIsAbsolute(pointer) {
		candidates = []string{gitJoin(dir, pointer), gitJoin(oldDir, pointer)}
	}
	id, err := m.registrationID(candidates)
	if err != nil {
		return err
	}
	if _, ok := core.HostPathSingleNormal(id); !ok {
		return fmt.Errorf("%s is linked to %s, which is not a registration of %s", dir, pointer, filepath.Dir(m.folder))
	}
	admin := filepath.Join(m.folder, id)
	reg, err := readWorktreeRegistration(admin)
	if err != nil {
		return err
	}
	if reg.admin == "" || reg.missing {
		return fmt.Errorf("missing or non-regular %s", filepath.Join(admin, "gitdir"))
	}
	base, err := core.Canonicalize(admin)
	if err != nil {
		return err
	}
	named, err := reg.checkout(base)
	if err != nil {
		return err
	}
	same, err := sameDirectory(candidates[0], admin)
	if err != nil && !missingWorktreePath(err) {
		return err
	}
	if !core.HostPathEqual(named, dir) {
		former, err := reg.checkout(filepath.Join(m.former, id))
		if err != nil {
			return err
		}
		if !core.HostPathEqual(former, oldDir) && !core.HostPathEqual(named, oldDir) && !core.HostPathEqual(former, dir) {
			return fmt.Errorf("registration %s already claimed by %s", admin, named)
		}
		// Publishing the backlink first leaves the old pointer usable on retry.
		if err := writeWorktreeLink(base, "gitdir", "", filepath.Join(dir, ".git"), m.relative.backlink); err != nil {
			return err
		}
	}
	return publishWorktreePointer(runner, dir, admin, m.relative.pointer, !same)
}

// Match the parent before following the entry itself. Git may also have
// written the resolved target of a symlinked registration into the gitfile.
func (m worktreeMove) registrationID(candidates []string) (string, error) {
	id := ""
	accept := func(name string) error {
		if id != "" && !core.HostPathEqual(id, name) {
			return fmt.Errorf("ambiguous worktree registrations %s and %s", id, name)
		}
		id = name
		return nil
	}
	for _, candidate := range candidates {
		parent, err := physicalPath(filepath.Dir(candidate))
		if err != nil {
			return "", err
		}
		if core.HostPathEqual(parent, m.current) || core.HostPathEqual(parent, m.former) {
			if err := accept(filepath.Base(candidate)); err != nil {
				return "", err
			}
		}
		for _, alias := range m.aliases {
			target, err := core.Canonicalize(filepath.Join(m.current, alias))
			if err == nil && core.HostPathEqual(target, filepath.Join(parent, filepath.Base(candidate))) {
				if err := accept(alias); err != nil {
					return "", err
				}
			}
		}
	}
	return id, nil
}

func writeWorktreeLink(base, name, prefix, target string, useRelative bool) error {
	if useRelative {
		// Across Windows volumes Git uses an absolute path.
		if rel, err := filepath.Rel(base, target); err == nil {
			target = rel
		}
	}
	// The replacement keeps the permissions of the file it replaces,
	// as Git's in-place write does, so a shared checkout stays shared.
	dir, err := core.ConfinedDirOpenRoot(base)
	if err != nil {
		return err
	}
	if dir == nil {
		return fmt.Errorf("write %s: %w", filepath.Join(base, name), fs.ErrNotExist)
	}
	defer dir.Close() //nolint:errcheck // the write syncs and reports its own errors
	if err := dir.WriteAtomically(name, []byte(prefix+filepath.ToSlash(target)+"\n"), core.PublishReplace); err != nil {
		return fmt.Errorf("write %s: %w", filepath.Join(base, name), err)
	}
	return nil
}

func publishWorktreePointer(runner GitCommandRunner, directory, admin string, relative, stale bool) error {
	if stale {
		if err := writeWorktreeLink(directory, ".git", "gitdir: ", admin, relative); err != nil {
			return err
		}
	}
	gitDir, err := gitDirectory(runner, directory)
	if err != nil {
		return fmt.Errorf("relink nested worktree %s: %w", directory, err)
	}
	if same, err := sameDirectory(gitDir, admin); err != nil {
		return err
	} else if !same {
		return fmt.Errorf("relinked nested worktree %s, but Git reads %s instead of %s", directory, gitDir, admin)
	}
	return nil
}

// PrepareCheckoutPublication runs before staged is renamed into place.
// For a whole checkout the record moves with its Git directory. For a
// project subdirectory the enclosing clone keeps the record in staging.
func PrepareCheckoutPublication(runner GitCommandRunner, stage, staged string) error {
	record, whole, err := publicationRecordPath(runner, staged)
	if err != nil {
		return err
	}
	top := staged
	if !whole {
		top, record, err = projectPublicationRecord(runner, stage, staged)
		if err != nil || record == "" {
			return err
		}
	}
	worktrees, err := discoverLinkedWorktrees(runner, top)
	if err != nil {
		return err
	}
	// Each field is ended by a NUL, which no path contains: the relative
	// paths, and for a project directory each followed by its `.git` file.
	var body []byte
	for _, worktree := range worktrees {
		relative, inside := gitStripPrefix(gitJoin(top, worktree.relative), staged)
		if !inside || relative == "" {
			continue
		}
		body = append(append(body, relative...), 0)
		if !whole {
			gitFile, err := stagedGitFile(gitJoin(staged, relative))
			if err != nil {
				return err
			}
			body = append(append(body, gitFile...), 0)
		}
	}
	if len(body) == 0 {
		if !whole {
			return nil
		}
		if info, err := os.Lstat(filepath.Join(staged, ".git")); err != nil {
			return err
		} else if !info.Mode().IsRegular() {
			return nil
		}
	}
	return core.AtomicWrite(record, body)
}

// FinishCheckoutPublication runs after staged is renamed to destination,
// and again on every retry. When destination holds a publication record, it
// relinks destination and the recorded worktrees before removing the
// record. Without a record it repairs destination only when it is a
// linked worktree, so a publication by an older worker that stopped before
// its repair is still completed. A project subdirectory is repaired only
// with the enclosing clone's record and evidence that the rename succeeded.
func FinishCheckoutPublication(runner GitCommandRunner, stage, staged, destination string) error {
	record, repairFrom, ok, err := checkoutPublicationRecord(runner, staged, destination)
	if err != nil {
		return err
	}
	if !ok {
		return finishProjectPublication(runner, stage, staged, destination)
	}
	nested, recorded, err := readPublicationRecord(record)
	if err != nil {
		return err
	}
	var paths []string
	if info, err := os.Lstat(filepath.Join(destination, ".git")); err != nil {
		return err
	} else if info.Mode().IsRegular() {
		// A .git file can also name a separate Git directory or a
		// submodule's, which is not a registration to relink.
		gitDir, commonDir, err := gitDirectories(runner, repairFrom)
		if err != nil {
			return err
		}
		if same, err := sameDirectory(gitDir, commonDir); err != nil {
			return err
		} else if !same {
			paths = append(paths, "")
		}
	}
	if err := RelinkWorktrees(runner, repairFrom, staged, destination, append(paths, nested...)); err != nil {
		return err
	}
	if recorded {
		return os.Remove(record)
	}
	return nil
}

// checkoutPublicationRecord finds destination's publication record and the
// directory Git repairs destination's links from. False when destination
// has no `.git`.
//
// A relative `.git` file (worktree.useRelativePaths) names its Git directory
// from where it was written. The rename moves the file but not a linked
// worktree's Git directory, so from destination the file can name nothing,
// and Git fails, or by chance another repository's registration with the
// same name, and Git reads that one (#3214). So the file is read from
// staged's old place first: a registration there of this checkout with a
// publication record is this recovery's, and the repair starts from it,
// whatever Git reads from destination. Otherwise Git's answer stands: its
// error, or a repair from destination, also of a publication by an older
// worker, which kept no record. Read from staged's old place, a pointer
// already relinked for destination can lead anywhere, so failing to read
// what is there does not stop a destination Git can read.
func checkoutPublicationRecord(runner GitCommandRunner, staged, destination string) (record, repairFrom string, ok bool, err error) {
	gitDir, moved, movedErr := movedGitDirectory(staged, destination)
	if movedErr == nil && moved {
		return filepath.Join(gitDir, publicationRecordName), gitDir, true, nil
	}
	record, ok, err = publicationRecordPath(runner, destination)
	if err != nil {
		return "", "", false, errors.Join(err, movedErr)
	}
	if movedErr != nil {
		slog.Debug("could not read the staged location of a published checkout; using the Git directory read from the checkout", "destination", destination, "error", movedErr)
	}
	return record, destination, ok, nil
}

// stagedGitFile is the `.git` file of a staged nested worktree, or nothing
// when it is not a regular file, which no relink rewrites.
func stagedGitFile(directory string) ([]byte, error) {
	dotGit := filepath.Join(directory, ".git")
	info, err := os.Lstat(dotGit)
	if err != nil || !info.Mode().IsRegular() {
		return nil, err
	}
	contents, err := os.ReadFile(dotGit)
	if bytes.IndexByte(contents, 0) >= 0 {
		return nil, err
	}
	return contents, err
}

// readPublicationRecordFields is a publication record's NUL-ended fields,
// and false when there is no record.
func readPublicationRecordFields(record string) ([][]byte, bool, error) {
	info, err := os.Lstat(record)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if !info.Mode().IsRegular() {
		return nil, false, fmt.Errorf("publication record %s is not a regular file", record)
	}
	body, err := os.ReadFile(record)
	if err != nil {
		return nil, false, err
	}
	fields := bytes.Split(body, []byte{0})
	if last := len(fields) - 1; len(fields[last]) != 0 {
		return nil, false, fmt.Errorf("publication record %s is incomplete", record)
	}
	return fields[:len(fields)-1], true, nil
}

func readPublicationRecord(record string) ([]string, bool, error) {
	fields, recorded, err := readPublicationRecordFields(record)
	if err != nil || !recorded {
		return nil, recorded, err
	}
	var nested []string
	for _, relative := range fields {
		if err := validateWorktreeRelativePath(string(relative)); err != nil {
			return nil, false, err
		}
		nested = append(nested, string(relative))
	}
	return nested, true, nil
}

func readProjectPublicationRecord(record string) ([]projectPublicationLink, bool, error) {
	fields, recorded, err := readPublicationRecordFields(record)
	if err != nil || !recorded {
		return nil, recorded, err
	}
	if len(fields)%2 != 0 {
		return nil, false, fmt.Errorf("publication record %s is incomplete", record)
	}
	var links []projectPublicationLink
	for index := 0; index < len(fields); index += 2 {
		if err := validateWorktreeRelativePath(string(fields[index])); err != nil {
			return nil, false, err
		}
		links = append(links, projectPublicationLink{relative: string(fields[index]), gitFile: fields[index+1]})
	}
	return links, true, nil
}

// movedGitDirectory is the Git directory that destination's relative `.git`
// file named when the file was in staged, and whether that directory is a
// registration of staged or destination that holds a publication record.
// False while staged is still there: the rename did not happen, and
// destination is someone else's. A record in a registration of another
// checkout is that checkout's: read from staged's old place, a pointer
// already relinked for destination can name it by chance.
func movedGitDirectory(staged string, destination string) (string, bool, error) {
	if _, err := os.Lstat(staged); err == nil || !errors.Is(err, fs.ErrNotExist) {
		return "", false, err
	}
	dotGit := filepath.Join(destination, ".git")
	if info, err := os.Lstat(dotGit); errors.Is(err, fs.ErrNotExist) || err == nil && !info.Mode().IsRegular() {
		return "", false, nil
	} else if err != nil {
		return "", false, err
	}
	raw, err := os.ReadFile(dotGit)
	if err != nil {
		return "", false, err
	}
	path, ok, err := gitFilePointer(raw)
	if err != nil || !ok || path == "" || gitPathIsAbsolute(path) {
		return "", false, err
	}
	// Git wrote the path from staged with symbolic links resolved. staged
	// is gone; its parent, the staging directory, stays until recovery
	// succeeds.
	parent, err := core.Canonicalize(filepath.Dir(staged))
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	} else if err != nil {
		return "", false, err
	}
	gitDir := filepath.Join(parent, filepath.Base(staged), path)
	if info, err := os.Lstat(filepath.Join(gitDir, publicationRecordName)); err != nil || !info.Mode().IsRegular() {
		return "", false, nil
	}
	reg, err := readWorktreeRegistration(gitDir)
	if err != nil || reg.admin == "" || reg.missing {
		return "", false, err
	}
	base, err := core.Canonicalize(gitDir)
	if err != nil {
		return "", false, err
	}
	named, err := reg.checkout(base)
	if err != nil {
		return "", false, err
	}
	for _, checkout := range []string{staged, destination} {
		physical, err := physicalPath(checkout)
		if err != nil {
			return "", false, err
		}
		if core.HostPathEqual(named, physical) {
			return gitDir, true, nil
		}
	}
	return "", false, nil
}

// worktreeScope scopes discovery to a checkout or includes its unlocked
// external worktrees.
type worktreeScope int

const (
	worktreeScopeInCloneOnly worktreeScope = iota
	worktreeScopeIncludeExternalRoot
)

// ownedExternalScope narrows a scope that includes external worktrees to the
// clone alone unless the checkout owns its Git directory. Only the scope that
// includes them looks at the directory.
func ownedExternalScope(scope worktreeScope, commonDirectory string, topLevel string) (worktreeScope, error) {
	if scope != worktreeScopeIncludeExternalRoot {
		return scope, nil
	}
	canonicalCommon, err := core.Canonicalize(commonDirectory)
	if err != nil {
		return 0, err
	}
	if !archivePathStartsWith(canonicalCommon, topLevel) {
		return worktreeScopeInCloneOnly, nil
	}
	return scope, nil
}

// worktreeScopeForHistory is WorktreeScope::for_history.
func worktreeScopeForHistory(history GitHistoryMode) worktreeScope {
	if _, ok := history.(GitHistoryModeCloneFrom); ok {
		return worktreeScopeIncludeExternalRoot
	}
	return worktreeScopeInCloneOnly
}

// discoverLinkedWorktrees returns the linked worktrees of `repository`'s
// checkout that live inside it, at any depth, parents before children.
func discoverLinkedWorktrees(runner GitCommandRunner, repository string) ([]linkedWorktreeDirectory, error) {
	return discoverLinkedWorktreesScoped(runner, repository, worktreeScopeInCloneOnly)
}

// discoverLinkedWorktreesScoped is discoverLinkedWorktrees for scope.
//
// A worktree is "ours" by Git's own definition of the same repository: the
// common Git directory that `git rev-parse` names inside it is the
// checkout's. A registered worktree whose directory is gone holds nothing
// this checkout's session owns and is left out; this never prunes a
// registration. An unlocked external worktree is included only when scope
// asks for it and the checkout owns its Git directory, under a stable name
// inside the clone.
//
// A folder that cannot be searched hides whether a registered worktree inside
// the checkout is still there, and a .git file that cannot be read hides
// whether it is ours; a registration in the checkout's Git directory that
// cannot be read hides whether, and where, it is a worktree. Each may hold
// work. The worktrees found are then returned with an *unreadableCheckoutError
// naming the folder.
func discoverLinkedWorktreesScoped(runner GitCommandRunner, repository string, scope worktreeScope) ([]linkedWorktreeDirectory, error) {
	topLevel, err := core.Canonicalize(repository)
	if err != nil {
		return nil, err
	}
	commonDirectory, err := gitCommonDirectory(runner, repository)
	if err != nil {
		return nil, err
	}
	if scope, err = ownedExternalScope(scope, commonDirectory, topLevel); err != nil {
		return nil, err
	}
	registered, err := registeredWorktreePathsScoped(runner, repository, scope)
	unregistered, _ := errors.AsType[*unreadableCheckoutError](err)
	if err != nil && unregistered == nil {
		return nil, err
	}
	var found []linkedWorktreeDirectory
	type externalWorktree struct{ admin, directory string }
	var external []externalWorktree
	hidden := map[string]bool{}
	var problems []string
	if unregistered != nil {
		for _, folder := range unregistered.Folders {
			hidden[folder] = true
		}
		problems = append(problems, unregistered.Problems)
	}
	for _, path := range registered {
		if scope == worktreeScopeInCloneOnly && !archivePathStartsWith(path, repository) && !archivePathStartsWith(path, topLevel) {
			continue
		}
		if folder, problem, ok := hidingWorktreeFolder(repository, topLevel, path); ok {
			hidden[folder] = true
			problems = append(problems, problem)
			continue
		}
		directory, err := core.Canonicalize(path)
		if errors.Is(err, fs.ErrNotExist) {
			// Registered, but the directory is gone: nothing to capture.
			continue
		}
		if lookup, ok := refusedLookup(err); ok {
			// The folder that refused the lookup is where the links before it
			// lead. One outside the checkout is not the checkout's: the
			// worktree is outside in effect and, like an external worktree
			// whose .git cannot be read, is left out.
			if folder, inside := gitStripPrefix(filepath.Dir(lookup.Path), topLevel); inside {
				problems = append(problems, fmt.Sprintf("%s: %v", gitJoin(folder, filepath.Base(lookup.Path)), lookup.Err))
				if folder == "" {
					folder = "./"
				}
				hidden[folder] = true
			}
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("resolve %s: %w", path, err)
		}
		if directory == topLevel {
			continue
		}
		// A .git file that Git cannot read hides whether the worktree is ours.
		info, _, err := openGitFile(filepath.Join(directory, ".git"))
		if errors.Is(err, fs.ErrPermission) {
			// Reached past a link Git does not follow, so hidingWorktreeFolder
			// did not see it, or the .git file cannot be read. Only a worktree
			// in the checkout is named.
			if relative, inside := gitStripPrefix(directory, topLevel); inside {
				cause := err
				if lookup, ok := errors.AsType[*fs.PathError](err); ok {
					cause = lookup.Err
				}
				hidden[relative] = true
				problems = append(problems, fmt.Sprintf("%s: %v", gitJoin(relative, ".git"), cause))
			}
			continue
		}
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		// A directory Git no longer reads as a repository is not one of ours.
		admin, common, err := gitDirectories(runner, directory)
		if err != nil {
			continue
		}
		same, err := sameDirectory(common, commonDirectory)
		if err != nil {
			return nil, err
		}
		if !same {
			continue
		}
		if relative, ok := gitStripPrefix(directory, topLevel); ok {
			if err := validateWorktreeRelativePath(relative); err != nil {
				return nil, err
			}
			found = append(found, linkedWorktreeDirectory{relative: relative, directory: directory})
		} else if scope == worktreeScopeIncludeExternalRoot {
			admin, err := core.Canonicalize(admin)
			if err != nil {
				return nil, err
			}
			if checkpointExists(filepath.Join(admin, "locked")) {
				continue
			}
			external = append(external, externalWorktree{admin: admin, directory: directory})
		}
	}
	slices.SortStableFunc(external, func(left, right externalWorktree) int {
		return gitComparePaths(left.admin, right.admin)
	})
	if len(external) > 0 {
		for _, tree := range found {
			if archivePathStartsWith(".mj/worktrees", tree.relative) {
				return nil, errors.New("external worktree destination is inside another worktree")
			}
		}
	}
	for _, tree := range external {
		sum := blake3.Sum256([]byte(tree.admin))
		base := "external-" + hex.EncodeToString(sum[:])
		for suffix := 1; ; suffix++ {
			name := base
			if suffix != 1 {
				name = fmt.Sprintf("%s-%d", base, suffix)
			}
			relative := gitJoin(".mj/worktrees", name)
			if err := validateWorktreeRelativePath(relative); err != nil {
				return nil, err
			}
			if err := ensureNoSymlinkAncestors(topLevel, relative); err != nil {
				return nil, err
			}
			occupied := true
			if _, err := os.Lstat(gitJoin(topLevel, relative)); errors.Is(err, fs.ErrNotExist) {
				occupied = false
			} else if err != nil {
				return nil, err
			}
			if !occupied && !slices.ContainsFunc(found, func(other linkedWorktreeDirectory) bool {
				return archivePathStartsWith(other.relative, relative) || archivePathStartsWith(relative, other.relative)
			}) {
				found = append(found, linkedWorktreeDirectory{relative: relative, directory: tree.directory, external: true})
				break
			}
		}
	}
	slices.SortStableFunc(found, func(left, right linkedWorktreeDirectory) int {
		return gitComparePaths(left.relative, right.relative)
	})
	if len(hidden) > 0 {
		return found, &unreadableCheckoutError{Checkout: repository, Folders: slices.Sorted(maps.Keys(hidden)), Problems: strings.Join(problems, "\n")}
	}
	return found, nil
}

// gitFileMaxBytes is the largest .git file Git reads: read_gitfile_gently in
// Git's setup.c refuses a larger one before it opens it (max_file_size).
const gitFileMaxBytes = 1 << 20

// openGitFile looks up the .git at path, following a link, and reads it when
// it is a regular file Git would read, as Git does before it reads the
// folder the file names. It returns the metadata of the .git and what the
// file holds, with the error when the read fails. A .git folder is not read,
// nor a file larger than Git reads, which is left to Git.
func openGitFile(path string) (fs.FileInfo, []byte, error) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > gitFileMaxBytes {
		return info, nil, err
	}
	file, err := os.Open(path)
	if err != nil {
		return info, nil, err
	}
	contents, err := io.ReadAll(io.LimitReader(file, gitFileMaxBytes+1))
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil || len(contents) > gitFileMaxBytes {
		// The file grew past Git's limit after the lookup.
		return info, nil, err
	}
	return info, contents, nil
}

// gitFilePointer is the path that the contents of a .git file name: all that
// follows "gitdir: ", less the line ends at the end, as Git reads it. False
// when the contents do not start so.
func gitFilePointer(contents []byte) (string, bool, error) {
	pointer, ok := bytes.CutPrefix(contents, []byte("gitdir: "))
	if !ok {
		return "", false, nil
	}
	path, err := core.FromGitBytes(bytes.TrimRight(pointer, "\r\n"))
	return path, err == nil, err
}

// gitPathIsAbsolute is whether Git takes path, read from a file, as it is
// rather than from the folder holding the file. On Windows that includes a
// path rooted without a drive and one with a drive but not rooted.
func gitPathIsAbsolute(path string) bool {
	return filepath.IsAbs(path) || filepath.VolumeName(path) != "" || path != "" && os.IsPathSeparator(path[0])
}

// gitFileRefusal is gitFolderRefusal for the Git directory that contents,
// read from the .git file in folder, name: a relative path is joined to
// folder, where the system resolves "..", as for Git, through any link.
// Contents Git cannot parse are left to the Git command that follows.
func gitFileRefusal(runner GitCommandRunner, checkout string, folder string, contents []byte) error {
	named, ok, err := gitFilePointer(contents)
	if err != nil || !ok || named == "" {
		return nil
	}
	gitDir := named
	if !gitPathIsAbsolute(named) {
		gitDir = gitJoin(folder, named)
	}
	err = gitFolderRefusal(runner, checkout, gitDir)
	if lookup, ok := errors.AsType[*fs.PathError](err); ok {
		err = lookup.Err
	}
	if err != nil {
		err = fmt.Errorf("gitdir %s: %w", named, err)
	}
	return err
}

// gitFolderRefusal is the refused read, wrapping fs.ErrPermission, among
// those Git makes of the folder at path as a submodule's repository. Git
// takes the folder for a repository when it can open HEAD in it and search
// objects and refs in its common folder (gitCommonFolder), as its
// is_git_directory does. It then reads packed-refs and config in the common
// folder and the index in path, and stops when it cannot read one that
// exists (#3062). When that config turns on extensions.worktreeConfig, Git
// also reads config.worktree in path and stops when it cannot (#3175). Any
// other failure, and a file that does not exist, is left to the Git command
// that follows. Only regular files are opened, so a pipe cannot block the
// check. runner asks Git, in checkout, how it reads the config.
func gitFolderRefusal(runner GitCommandRunner, checkout string, path string) error {
	// path can hold a link followed by "..", which the system resolves where
	// the link leads, as it does for Git, so it is joined without cleaning.
	for _, file := range []string{"HEAD", "index"} {
		if err := openRegularGitFile(gitJoin(path, file)); errors.Is(err, fs.ErrPermission) {
			return err
		}
	}
	common, ok, err := gitCommonFolder(path)
	if err != nil || !ok {
		return err
	}
	for _, folder := range []string{"objects", "refs"} {
		// Looking up "." in a folder needs only search permission, which
		// is what Git asks for.
		if _, err := os.Stat(gitJoin(gitJoin(common, folder), ".")); errors.Is(err, fs.ErrPermission) {
			return err
		}
	}
	for _, file := range []string{"packed-refs", "config"} {
		if err := openRegularGitFile(gitJoin(common, file)); errors.Is(err, fs.ErrPermission) {
			return err
		}
	}
	err = openRegularGitFile(gitJoin(path, "config.worktree"))
	if !errors.Is(err, fs.ErrPermission) {
		return nil
	}
	// Git reads extensions.worktreeConfig, with the repository's format,
	// from the common config without following includes; the last value
	// wins, and one that is not a boolean stops Git before it gets here.
	// Git runs in checkout, so a relative path is taken from here first.
	config := gitJoin(common, "config")
	if !gitPathIsAbsolute(config) {
		directory, wdErr := os.Getwd()
		if wdErr != nil {
			return wdErr
		}
		config = directory + string(filepath.Separator) + config
	}
	// Git reads only a regular file here, so a pipe cannot block it.
	if info, statErr := os.Stat(config); statErr != nil || !info.Mode().IsRegular() {
		return nil
	}
	// With --file, Git ignores configuration from -c and the environment.
	arguments := []string{"config", "--file=" + config, "--no-includes", "--type=bool", "--get", "extensions.worktreeConfig"}
	output, runErr := runner.Run(checkout, &GitCommand{Arguments: arguments})
	if runErr != nil || output.Status != 0 || string(bytes.TrimSpace(output.Stdout)) != "true" {
		return runErr
	}
	return err
}

// gitCommonFolder is the folder holding what the worktrees of the
// repository at path share: path itself, or the folder its commondir file
// names, as a linked worktree's Git directory has (#3057). Git takes a
// relative name from path and resolves it with gitRealpath. A refused read
// or lookup wraps fs.ErrPermission; any other failure, which Git also stops
// at or after, is false, left to the Git command that follows.
func gitCommonFolder(path string) (string, bool, error) {
	file := gitJoin(path, "commondir")
	if _, err := os.Lstat(file); err != nil {
		// Git takes a commondir it cannot look up for one that is not there.
		return path, true, nil
	}
	refused := func(what string, err error) error {
		if lookup, ok := errors.AsType[*fs.PathError](err); ok {
			err = lookup.Err
		}
		return fmt.Errorf("%s: %w", what, err)
	}
	contents, ok, err := readCommondir(file)
	if errors.Is(err, fs.ErrPermission) {
		return "", false, refused("commondir", err)
	}
	if err != nil || !ok {
		return "", false, nil
	}
	named, err := core.FromGitBytes(contents)
	if err != nil {
		return "", false, nil
	}
	common := named
	if !gitPathIsAbsolute(named) {
		common = gitJoin(path, named)
	}
	if common, err = gitRealpath(common); errors.Is(err, fs.ErrPermission) {
		return "", false, refused("commondir "+named, err)
	}
	return common, err == nil, nil
}

// readCommondir is the name in the commondir file at path as Git's
// get_common_dir_noenv reads it: the text before the first NUL, or, with
// none, the whole file less the line ends at its end. Only a regular file is
// opened, so a pipe cannot block the check. Git reads the whole file into
// its own process; this reads at most gitFileMaxBytes, the most Git reads
// of a .git file (openGitFile) and far more than a name Git can resolve
// (PATH_MAX), so a large or sparse file cannot fill the daemon's memory.
// False, for Git to report, when the file is empty, is not a regular file,
// or holds more than that with no NUL.
func readCommondir(path string) ([]byte, bool, error) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, false, err
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = file.Close() }() // read only; a close error loses nothing
	contents, err := bufio.NewReader(io.LimitReader(file, gitFileMaxBytes+1)).ReadBytes(0)
	switch {
	case err == nil:
		// The NUL ends the name. Git strips line ends only from the end of
		// the file, which is after the NUL.
		return contents[:len(contents)-1], true, nil
	case !errors.Is(err, io.EOF):
		return nil, false, err
	case len(contents) == 0 || len(contents) > gitFileMaxBytes:
		return nil, false, nil
	}
	return bytes.TrimRight(contents, "\r\n"), true, nil
}

// gitRealpath is path with every link in it resolved as Git's
// strbuf_realpath (abspath.c) resolves it on every system: from the root,
// it looks up one name at a time with lstat, puts what a link leads to in
// front of the names still to resolve, and removes ".." from the path
// resolved so far as text, so it never searches the folder that ".."
// leaves. core.Canonicalize does not do this on Windows, where it lets
// GetFullPathNameW remove ".." before it follows any link. A relative path
// is taken from the working directory. A lookup that fails is the
// *fs.PathError of that lookup; unlike Git's, it fails for a last name that
// does not exist, which Git would not find a repository in either.
func gitRealpath(path string) (string, error) {
	if path == "" {
		return "", &fs.PathError{Op: "realpath", Path: path, Err: fs.ErrNotExist}
	}
	if !gitPathIsAbsolute(path) {
		directory, err := os.Getwd()
		if err != nil {
			return "", err
		}
		path = directory + string(filepath.Separator) + path
	}
	// The bound filepath.EvalSymlinks and core.Canonicalize put on a chain
	// of links.
	const maxLinks = 255
	links := 0
	root, names := gitPathParts(path)
	resolved := root
	for len(names) > 0 {
		name := names[0]
		names = names[1:]
		switch name {
		case ".":
			continue
		case "..":
			if parent := strings.LastIndexFunc(resolved[len(root):], isPathSeparator); parent >= 0 {
				resolved = resolved[:len(root)+parent]
			} else {
				resolved = root
			}
			continue
		}
		candidate := resolved + name
		if resolved != "" && !os.IsPathSeparator(resolved[len(resolved)-1]) {
			candidate = resolved + string(filepath.Separator) + name
		}
		info, err := os.Lstat(candidate)
		if err != nil {
			return "", err
		}
		if !core.ModeIsLink(info.Mode()) {
			resolved = candidate
			continue
		}
		target, err := os.Readlink(candidate)
		symlink := info.Mode()&fs.ModeSymlink != 0
		switch {
		case err != nil && symlink:
			return "", err
		case err != nil:
			// A Windows reparse point with no target to read is no link.
			resolved = candidate
			continue
		}
		if drive := filepath.VolumeName(target); !symlink && (len(drive) != 2 || drive[1] != ':') {
			// A volume mounted on a Windows folder has no other name to
			// put in its place (core.Canonicalize).
			resolved = candidate
			continue
		}
		if links++; links > maxLinks {
			return "", &fs.PathError{Op: "realpath", Path: path, Err: errors.New("too many links")}
		}
		targetRoot, targetNames := gitPathParts(target)
		if gitPathIsAbsolute(target) {
			resolved = targetRoot
		}
		names = append(targetNames, names...)
	}
	return resolved, nil
}

// gitPathParts splits path into its root, as Git keeps it (a volume and one
// separator, either of which can be missing), and the names after it. Both
// separators count on Windows, as for Git.
func gitPathParts(path string) (string, []string) {
	root := filepath.VolumeName(path)
	rest := path[len(root):]
	if rest != "" && os.IsPathSeparator(rest[0]) {
		root += rest[:1]
	}
	return root, strings.FieldsFunc(rest, isPathSeparator)
}

func isPathSeparator(r rune) bool { return r < utf8.RuneSelf && os.IsPathSeparator(byte(r)) }

// openRegularGitFile opens and closes the file at path, without reading it,
// when it is a regular file: the index and packed-refs can be large.
func openRegularGitFile(path string) error {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return err
	}
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	return file.Close()
}

// hidingWorktreeFolder names the folder of the checkout that refuses the
// lookup of the registered worktree at path, as Git looks it up, or the
// worktree itself when its .git link leads through a folder that cannot be
// searched. A worktree outside the checkout has none.
func hidingWorktreeFolder(repository string, topLevel string, path string) (string, string, bool) {
	root := topLevel
	relative, inside := gitStripPrefix(path, topLevel)
	if !inside {
		root = repository
		relative, inside = gitStripPrefix(path, repository)
	}
	if !inside || relative == "" {
		return "", "", false
	}
	gitFile := gitJoin(relative, ".git")
	metadata, err := gitWorktreeEntry(root, gitFile)
	if err == nil && metadata != nil && core.ModeIsLink(metadata.Mode()) {
		// Git follows the link, as submoduleCheckedOut does.
		if _, err := os.Stat(gitJoin(root, gitFile)); errors.Is(err, fs.ErrPermission) {
			return relative, err.Error(), true
		}
	}
	if !errors.Is(err, fs.ErrPermission) {
		return "", "", false
	}
	cause := err
	if lookup, ok := errors.AsType[*fs.PathError](err); ok {
		cause = lookup.Err
	}
	return hidingFolder(err), fmt.Sprintf("%s: %v", gitFile, cause), true
}

// refusedLookup is the lookup that err, from core.Canonicalize, reports was
// refused, with the links before it resolved. Git does not follow a link in a
// checkout, so a worktree registered below one is where the link leads.
func refusedLookup(err error) (*fs.PathError, bool) {
	lookup, ok := errors.AsType[*fs.PathError](err)
	return lookup, ok && errors.Is(lookup.Err, fs.ErrPermission)
}

// linkedWorktreeDirectoriesForHistory returns the absolute directories of
// the checkout's linked worktrees, for checks that must run in each of them.
func linkedWorktreeDirectoriesForHistory(runner GitCommandRunner, repository string, history GitHistoryMode) ([]string, error) {
	checkout, err := locateCheckout(runner, repository)
	if err != nil {
		return nil, err
	}
	worktrees, err := discoverLinkedWorktreesScoped(runner, checkout.topLevel, worktreeScopeForHistory(history))
	if err != nil {
		return nil, err
	}
	directories := make([]string, 0, len(worktrees))
	for _, worktree := range worktrees {
		directories = append(directories, worktree.directory)
	}
	return directories, nil
}

// prepareLinkedWorktrees reads each worktree's HEAD, lock and (for a clone)
// operation, and makes temporary refs so the committed bundle carries every
// worktree's commits, including a detached HEAD that no branch holds. Each
// ref is added to `temporaryRefs` as soon as it exists, so the caller
// removes it on every path. A worktree whose branch has no commit gets no
// ref and records an empty commit ID, as the checkout itself does.
func prepareLinkedWorktrees[B repositoryPayloadBody](
	runner GitCommandRunner,
	worktrees []linkedWorktreeDirectory,
	captureOperations bool,
	temporaryRefs *[]string,
	payloads capturePayloads[B],
) ([]preparedWorktree[B], error) {
	if len(worktrees) == 0 {
		return nil, nil
	}
	captureID, err := core.NewSessionID()
	if err != nil {
		return nil, err
	}
	prepared := make([]preparedWorktree[B], 0, len(worktrees))
	for index, location := range worktrees {
		directory := location.directory
		name := location.relative
		describe := func(action string) string { return fmt.Sprintf("%s of linked worktree %s", action, name) }
		head, err := readHead(runner, directory)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", describe("read the HEAD"), err)
		}
		headCommit := head.Commit
		var branch *string
		if head.Kind != core.SnapshotHeadDetached {
			short, ok := strings.CutPrefix(head.Name, "refs/heads/")
			if !ok {
				return nil, fmt.Errorf("linked worktree %s has HEAD at %s, not a branch", name, head.Name)
			}
			branch = &short
		}
		locked, err := gitPaths(runner, directory, []string{"locked"})
		if err != nil {
			return nil, fmt.Errorf("%s: %w", describe("find the lock"), err)
		}
		var lockReason *string
		reason, err := os.ReadFile(locked[0][1])
		switch {
		case err == nil:
			// Git keeps the reason as the bytes it was given, and only shows
			// it; the lock is what keeps the worktree. A reason that is not
			// UTF-8 is kept with U+FFFD in place of those bytes.
			text := strings.TrimRight(gitFromUTF8Lossy(reason), "\n")
			lockReason = &text
		case errors.Is(err, fs.ErrNotExist):
		default:
			return nil, fmt.Errorf("%s: %w", describe("read the lock"), err)
		}
		if headCommit != "" {
			pin := fmt.Sprintf("refs/mj-checkpoint/%s/worktree/%08d", captureID, index)
			if _, err := gitBytes(runner, directory, []string{"update-ref", pin, headCommit}, nil,
				"preserve a linked worktree HEAD for the checkpoint bundle"); err != nil {
				return nil, err
			}
			*temporaryRefs = append(*temporaryRefs, pin)
		}
		var operation *collectedOperation[B]
		if captureOperations {
			operation, err = operationCollect(runner, directory, payloads)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", describe("capture the Git operation"), err)
			}
			if operation != nil {
				if err := operation.carryObjects(runner, directory,
					fmt.Sprintf("refs/mj-checkpoint/%s/worktree-operation/%08d", captureID, index),
					temporaryRefs); err != nil {
					return nil, err
				}
			}
		}
		prepared = append(prepared, preparedWorktree[B]{
			location:   location,
			headCommit: headCommit,
			branch:     branch,
			lockReason: lockReason,
			operation:  operation,
		})
	}
	return prepared, nil
}

// includeWorktreeHistory adds every worktree's temporary refs to the
// committed bundle as tips, with the same exclusions the checkout's own
// history uses. A worktree whose branch has no commit has no ref.
func includeWorktreeHistory[B repositoryPayloadBody](
	runner GitCommandRunner,
	repository string,
	mode GitHistoryMode,
	history *gitHistorySelection,
	worktrees []preparedWorktree[B],
	tips []string,
) error {
	if len(tips) == 0 && !slices.ContainsFunc(worktrees, func(worktree preparedWorktree[B]) bool {
		return worktree.headCommit != ""
	}) {
		return nil
	}
	revisions := gitRevisions{tips: tips}
	switch mode.(type) {
	case GitHistoryModeSessionDelta:
		revisions.exclusions = history.originExclusions
	case GitHistoryModeCloneFrom, GitHistoryModeDeltaFrom:
		revisions.exclusions = []string{history.baseCommit}
	case GitHistoryModeNoBundle:
		// Origin serves all committed history.
		return nil
	default:
		return fmt.Errorf("unknown Git history mode %T", mode)
	}
	if len(history.bundle.tips) > 0 {
		history.bundle.tips = slices.Concat(tips, history.bundle.tips)
		return nil
	}
	count, err := revisions.count(runner, repository, "count linked worktree commits")
	if err != nil {
		return err
	}
	carriesTags := slices.ContainsFunc(worktrees, func(worktree preparedWorktree[B]) bool {
		return worktree.operation != nil && worktree.operation.carriesTags()
	})
	if count > 0 || carriesTags {
		history.bundle = revisions
	}
	return nil
}

// collectLinkedWorktrees waits for every checkout and reports results and
// the first error in discovery order, independent of Git command timing.
func collectLinkedWorktrees[T any](count int, collect func(int) (T, error)) ([]T, error) {
	if count == 0 {
		return nil, nil
	}
	results := make([]T, count)
	failures := make([]error, count)
	var group sync.WaitGroup
	for index := range count {
		group.Go(func() {
			results[index], failures[index] = collect(index)
		})
	}
	group.Wait()
	if err := firstError(failures); err != nil {
		return nil, err
	}
	return results, nil
}

func collectLinkedWorktreeContent[B repositoryPayloadBody](
	runner GitCommandRunner,
	worktree *preparedWorktree[B],
	untrackedFiles UntrackedFiles,
	linkedWorktrees map[string]struct{},
	progress func(GitSnapshotProgress) error,
	payloads capturePayloads[B],
) (LinkedWorktreeSnapshotOf[B], error) {
	directory := worktree.location.directory
	var unmergedPaths []string
	if worktree.operation != nil {
		unmergedPaths = worktree.operation.unmergedPaths()
	}
	relative := worktree.location.relative
	worktreeProgress := func(event GitSnapshotProgress) error {
		if file, ok := event.(GitSnapshotProgressUntrackedFile); ok {
			file.Path = gitJoin(relative, file.Path)
			return progress(file)
		}
		return progress(event)
	}
	head, err := headTree(runner, directory, worktree.headCommit)
	if err != nil {
		return LinkedWorktreeSnapshotOf[B]{}, fmt.Errorf("linked worktree %s: %w", relative, err)
	}
	var stagedPatch, unstagedPatch, untrackedTar B
	var stagedErr, unstagedErr, untrackedErr error
	var group sync.WaitGroup
	group.Go(func() {
		stagedPatch, stagedErr = collectStagedPatch(runner, directory, head, unmergedPaths, payloads)
	})
	group.Go(func() {
		unstagedPatch, unstagedErr = collectUnstagedPatch(runner, directory, head, unmergedPaths, payloads)
	})
	group.Go(func() {
		untrackedTar, untrackedErr = collectUntrackedTar(runner, directory, untrackedFiles, linkedWorktrees,
			worktreeProgress, payloads)
	})
	group.Wait()
	var gitOperation *core.SavedGitOperation
	var operationPayloads *GitOperationPayloadsOf[B]
	if operation := worktree.operation; operation != nil {
		metadata, payloads := operation.metadata, operation.payloads
		gitOperation, operationPayloads = &metadata, &payloads
	}
	for _, err := range []error{stagedErr, unstagedErr, untrackedErr} {
		if err != nil {
			return LinkedWorktreeSnapshotOf[B]{}, fmt.Errorf("linked worktree %s: %w", relative, err)
		}
	}
	return LinkedWorktreeSnapshotOf[B]{
		Metadata: core.LinkedWorktreeMetadata{
			Path:         relative,
			HeadCommit:   worktree.headCommit,
			Branch:       worktree.branch,
			LockReason:   worktree.lockReason,
			GitOperation: gitOperation,
		},
		StagedPatch:       stagedPatch,
		UnstagedPatch:     unstagedPatch,
		UntrackedTar:      untrackedTar,
		OperationPayloads: operationPayloads,
	}, nil
}

// relocatedReviewRefs keeps every archived ref except old baseline pins,
// which are not restored, and publishes that session's start under the
// destination checkout's name as well. A worktree name changes when a
// session moves into another checkout.
func relocatedReviewRefs(
	runner GitCommandRunner,
	repository string,
	metadata *core.RepositoryMetadata,
	session *string,
) (map[string]string, error) {
	refs := map[string]string{}
	for _, name := range gitSortedKeys(metadata.SavedRefs) {
		oid := metadata.SavedRefs[name]
		if core.IsReviewBaselinePin(name) {
			continue
		}
		if metadata.ReviewRefsMetadataOnly {
			object, err := runGit(runner, repository, []string{"cat-file", "-e", oid}, nil)
			if err != nil {
				return nil, err
			}
			if object.Status != 0 {
				slog.Debug("skip raw review ref whose object is unavailable",
					"reference", name, "object", oid, "repository", repository)
				continue
			}
		}
		refs[name] = oid
	}
	restored := maps.Clone(refs)
	if metadata.ReviewBaselineRef == nil {
		return restored, nil
	}
	source := *metadata.ReviewBaselineRef
	destination, err := SessionStartScope(runner, repository)
	if err != nil {
		return nil, err
	}
	if base, ok := refs[PushReviewBaseRef(source)]; ok {
		restored[PushReviewBaseRef(destination)] = base
	}
	sourceDigest := digestBytes([]byte(source))
	for _, name := range gitSortedKeys(refs) {
		tail, ok := strings.CutPrefix(name, "refs/mj/push-base-stacked/")
		if !ok {
			continue
		}
		remoteID, scope, ok := strings.Cut(tail, "/")
		if !ok || scope != sourceDigest {
			continue
		}
		stacked, err := PushReviewBaseStackedRef(destination, remoteID)
		if err != nil {
			return nil, err
		}
		restored[stacked] = refs[name]
	}
	if session == nil {
		return restored, nil
	}
	prefix := fmt.Sprintf("refs/mj/session-start/%s/", digestBytes([]byte(*session)))
	for _, candidate := range []string{source, strings.Replace(source, "refs/mj/", "refs/hel/", 1)} {
		if start, ok := refs[prefix+digestBytes([]byte(candidate))]; ok {
			restored[prefix+digestBytes([]byte(destination))] = start
			break
		}
	}
	return restored, nil
}

// RestoreGitSnapshot restores a snapshot into `repository`, the directory
// its paths are named from. For a snapshot that records a
// `checkout_subdirectory` that is the destination checkout's top level: its
// untracked files are named from there, and `git apply` run from a
// subdirectory skips every path outside it.
func RestoreGitSnapshot(runner GitCommandRunner, repository string, snapshot *RepositorySnapshot) error {
	_, err := restoreGitSnapshotForSession(runner, repository, snapshot, nil, true)
	return err
}

// LegacyRestoreOptions adjust how a legacy (non-origin-delta) snapshot is
// restored.
type LegacyRestoreOptions struct {
	// DetachOnBranchCollision checks out a detached HEAD, with a notice,
	// when the saved branch already exists at a different commit, instead
	// of moving that branch.
	DetachOnBranchCollision bool
}

// restoreGitSnapshotForSession restores a snapshot and returns the resume
// notices describing anything it could not give back as captured.
func restoreGitSnapshotForSession(
	runner GitCommandRunner,
	repository string,
	snapshot *RepositorySnapshot,
	session *string,
	restoreContents bool,
) ([]string, error) {
	return restoreGitSnapshotForSessionWithOptions(runner, repository, snapshot, session, restoreContents,
		LegacyRestoreOptions{})
}

// requireSavedHead refuses a snapshot with nothing to check out: only a branch
// can be without a commit.
func requireSavedHead(metadata *core.RepositoryMetadata) error {
	if metadata.HeadCommit == "" && metadata.Branch == nil {
		return errors.New("the snapshot records neither a commit nor a branch to check out")
	}
	return nil
}

func restoreGitSnapshotForSessionWithOptions(
	runner GitCommandRunner,
	repository string,
	snapshot *RepositorySnapshot,
	session *string,
	restoreContents bool,
	options LegacyRestoreOptions,
) ([]string, error) {
	notices := []string{}
	metadata := &snapshot.Metadata
	// Raw snapshots restore ref metadata only, even when the caller asks to
	// restore repositories. Other sessions may be using this checkout.
	restoreContents = restoreContents && !metadata.ReviewRefsMetadataOnly
	carriesMjolnirRefs := false
	for name := range metadata.SavedRefs {
		if strings.HasPrefix(name, core.MjolnirRefNamespace) {
			carriesMjolnirRefs = true
			break
		}
	}
	if !restoreContents && !carriesMjolnirRefs {
		return notices, nil
	}
	if metadata.RemoteWorkspace {
		if err := core.ValidateNetworkURL(metadata.Origin); err != nil {
			return nil, err
		}
		for _, url := range metadata.PushURLs {
			if err := core.ValidateNetworkURL(url); err != nil {
				return nil, err
			}
		}
	}
	if restoreContents {
		if err := requireSavedHead(metadata); err != nil {
			return nil, err
		}
	}
	if restoreContents {
		// Before any branch is checked for another worktree holding it.
		if err := forgetMissingLinkedWorktrees(runner, repository, session, snapshot.LinkedWorktrees); err != nil {
			return nil, err
		}
	}
	if restoreContents && metadata.Branch != nil {
		if err := ensureBranchAvailableForCheckout(runner, repository, *metadata.Branch); err != nil {
			return nil, err
		}
	}
	operation, payloads := metadata.GitOperation, snapshot.OperationPayloads
	if (operation == nil) != (payloads == nil) {
		return nil, errors.New("the snapshot's Git operation metadata and payloads disagree")
	}
	// A bundle fetched through HEAD cannot carry a linked worktree's commits,
	// and it may have no HEAD of its own, so such a bundle is only unpacked
	// and the checkout names its commit.
	importsWithoutHead := len(metadata.SavedRefs) > 0 || len(metadata.StashStack) > 0 ||
		len(snapshot.LinkedWorktrees) > 0
	if len(snapshot.CommittedBundle) > 0 {
		if err := importCommittedBundle(runner, repository, snapshot.CommittedBundle, importsWithoutHead); err != nil {
			return nil, err
		}
	}
	savedRefs, err := relocatedReviewRefs(runner, repository, metadata, session)
	if err != nil {
		return nil, err
	}
	cloneRefs := len(metadata.SavedRefs) > 0 || len(metadata.StashStack) > 0
	var preservedCollidingBranch *string
	if restoreContents && metadata.HeadCommit == "" {
		head := SnapshotHead{Kind: core.SnapshotHeadBranch, Name: "refs/heads/" + *metadata.Branch}
		if _, err := gitBytes(runner, repository, []string{"check-ref-format", head.Name}, nil,
			"validate restored branch"); err != nil {
			return nil, err
		}
		if err := removeSeedRefsInTheWay(runner, repository, WorkspaceSnapshotMetadata{Head: head}); err != nil {
			return nil, err
		}
		if err := checkoutHead(runner, repository, head); err != nil {
			return nil, fmt.Errorf("restore a branch with no commit: %w", err)
		}
	} else if restoreContents {
		checkoutTarget := "FETCH_HEAD"
		if len(snapshot.CommittedBundle) == 0 || importsWithoutHead {
			checkoutTarget = metadata.HeadCommit
		}
		if metadata.Branch != nil {
			branch := *metadata.Branch
			if _, err := gitBytes(runner, repository, []string{"check-ref-format", "--branch", branch}, nil,
				"validate restored branch"); err != nil {
				return nil, err
			}
			detachForCollision := false
			if options.DetachOnBranchCollision {
				existing, err := runGit(runner, repository,
					[]string{"rev-parse", "--verify", "--quiet", "refs/heads/" + branch + "^{commit}"}, nil)
				if err != nil {
					return nil, err
				}
				switch existing.Status {
				case 0:
					existingCommit, err := trimOutput(existing.Stdout, "read existing branch")
					if err != nil {
						return nil, err
					}
					resolved, err := gitBytes(runner, repository,
						[]string{"rev-parse", "--verify", checkoutTarget + "^{commit}"}, nil, "resolve restored commit")
					if err != nil {
						return nil, fmt.Errorf("%s: %w", checkoutAdvice(snapshot), err)
					}
					targetCommit, err := trimOutput(resolved, "resolve restored commit")
					if err != nil {
						return nil, err
					}
					if existingCommit != targetCommit {
						detachForCollision = true
						preserved := "refs/heads/" + branch
						preservedCollidingBranch = &preserved
						notices = append(notices, fmt.Sprintf(
							"Checked out detached HEAD at %s because branch '%s' already exists at %s in the fresh clone.",
							targetCommit, branch, existingCommit))
					}
				case 1:
				default:
					return nil, gitFailure("read existing branch", &existing)
				}
			}
			if detachForCollision {
				if _, err := gitBytes(runner, repository, []string{"checkout", "--detach", checkoutTarget}, nil,
					"restore detached commit on branch collision"); err != nil {
					return nil, fmt.Errorf("%s: %w", checkoutAdvice(snapshot), err)
				}
			} else if _, err := gitBytes(runner, repository, []string{"checkout", "-B", branch, checkoutTarget}, nil,
				"restore committed branch"); err != nil {
				return nil, fmt.Errorf("%s: %w", checkoutAdvice(snapshot), err)
			}
		} else {
			if _, err := gitBytes(runner, repository, []string{"checkout", "--detach", checkoutTarget}, nil,
				"restore detached commit"); err != nil {
				return nil, fmt.Errorf("%s: %w", checkoutAdvice(snapshot), err)
			}
		}
	}
	// Check out before moving saved refs: changing the currently checked-out
	// branch first leaves the old index and worktree staged against its new
	// tip.
	if cloneRefs {
		// update-ref bypasses Git's worktree checks. Read holders after
		// checkout so we discount the destination's new HEAD.
		var holders *branchHolders
		for _, name := range gitSortedKeys(savedRefs) {
			oid := savedRefs[name]
			mjolnirRef := strings.HasPrefix(name, core.MjolnirRefNamespace)
			if !restoreContents && !mjolnirRef {
				continue
			}
			if preservedCollidingBranch != nil && *preservedCollidingBranch == name {
				continue
			}
			operationRef := operation != nil && slices.ContainsFunc(operationRefNamespaces[:], func(namespace string) bool {
				return strings.HasPrefix(name, namespace)
			})
			if operationRef {
				continue
			}
			if !strings.HasPrefix(name, "refs/heads/") && !strings.HasPrefix(name, "refs/tags/") &&
				!strings.HasPrefix(name, "refs/notes/") && !mjolnirRef {
				return nil, fmt.Errorf("saved Git ref has an unsupported namespace: %s", name)
			}
			if _, err := gitBytes(runner, repository, []string{"check-ref-format", name}, nil,
				"validate saved Git ref"); err != nil {
				return nil, err
			}
			if _, err := gitBytes(runner, repository, []string{"cat-file", "-e", oid}, nil,
				"verify saved Git ref object"); err != nil {
				return nil, err
			}
			if branch, ok := strings.CutPrefix(name, "refs/heads/"); ok {
				if holders == nil {
					holders, err = readBranchHolders(runner, repository)
					if err != nil {
						return nil, err
					}
				}
				held, err := holders.heldElsewhere(branch)
				if err != nil {
					return nil, err
				}
				if held {
					existing, err := runGit(runner, repository, []string{"rev-parse", "--verify", "--quiet", name}, nil)
					if err != nil {
						return nil, err
					}
					if existing.Status != 0 && existing.Status != 1 {
						return nil, gitFailure("read held branch", &existing)
					}
					tip := strings.TrimSpace(string(existing.Stdout))
					if tip != oid {
						// The saved commit came only from the bundle; a ref keeps
						// it from garbage collection and in later checkpoints.
						recoveryRef, err := pinSkippedSavedCommit(runner, repository, session, oid)
						if err != nil {
							return nil, err
						}
						notice := fmt.Sprintf("Did not restore branch '%s' at its saved commit %s (saved at %s) because it is checked out in another worktree.", branch, oid, recoveryRef)
						if tip != "" {
							notice = fmt.Sprintf("Kept branch '%s' at %s instead of restoring its saved commit %s (saved at %s) because it is checked out in another worktree.", branch, tip, oid, recoveryRef)
						}
						slog.Warn("saved branch held by another worktree", "repository", repository, "branch", branch, "current_commit", tip, "saved_commit", oid, "recovery_ref", recoveryRef)
						notices = append(notices, notice)
					}
					continue
				}
			}
			if !mjolnirRef {
				// --no-deref writes the saved name itself, as capture saved
				// it, never a branch a symbolic ref here points to.
				if _, err := gitBytes(runner, repository, []string{"update-ref", "--no-deref", name, oid}, nil,
					"restore saved Git ref"); err != nil {
					return nil, err
				}
				continue
			}
			existing, err := runGit(runner, repository, []string{"rev-parse", "--verify", "--quiet", name}, nil)
			if err != nil {
				return nil, err
			}
			old := ""
			if existing.Status == 0 {
				if old, err = trimOutput(existing.Stdout, "read destination review ref"); err != nil {
					return nil, err
				}
			}
			if old != "" {
				if strings.HasPrefix(name, "refs/mj/reviewed/") ||
					strings.HasPrefix(name, "refs/mj/overridden/") ||
					strings.HasPrefix(name, "refs/mj/reviewed-stacked/") ||
					strings.HasPrefix(name, "refs/mj/overridden-stacked/") {
					continue
				}
				ownedStart := session != nil && strings.HasPrefix(name,
					fmt.Sprintf("refs/mj/session-start/%s/", digestBytes([]byte(*session))))
				if !ownedStart {
					continue
				}
			}
			if _, err := gitBytes(runner, repository, []string{"update-ref", name, oid, old}, nil,
				"restore durable review ref"); err != nil {
				return nil, err
			}
		}
		if restoreContents {
			for index := len(metadata.StashStack) - 1; index >= 0; index-- {
				entry := metadata.StashStack[index]
				if err := storeStash(runner, repository, entry.Commit, entry.Message); err != nil {
					return nil, err
				}
			}
		}
	}
	if !restoreContents {
		return notices, nil
	}
	if err := restoreRemoteWorkspaceConfiguration(runner, repository, metadata); err != nil {
		return nil, err
	}
	if err := removeUnmergedPaths(runner, repository, operation); err != nil {
		return nil, err
	}
	if err := restorePatches(runner, repository, snapshot.StagedPatch, snapshot.UnstagedPatch, ""); err != nil {
		return nil, err
	}
	if err := restoreUntrackedTar(repository, snapshot.UntrackedTar); err != nil {
		return nil, err
	}
	if operation != nil {
		notice, err := operationRestore(runner, repository, operation, payloads)
		if err != nil {
			return nil, err
		}
		notices = append(notices, notice)
	}
	// After the checkout is whole: a worktree cannot take a branch the
	// checkout holds, and its directory must not exist when it is added.
	worktreeNotices, err := restoreLinkedWorktrees(runner, repository, snapshot.LinkedWorktrees)
	if err != nil {
		return nil, err
	}
	return append(notices, worktreeNotices...), nil
}

// pinSkippedSavedCommit keeps a saved branch commit the restore did not
// apply under refs/mj/recovery/, the namespace a retained managed worktree
// branch is preserved in, and returns the ref. A ref already there at the
// commit is kept; one at another commit is an error.
func pinSkippedSavedCommit(runner GitCommandRunner, repository string, session *string, oid string) (string, error) {
	ref := "refs/mj/recovery/restore/" + oid
	if session != nil && *session != "" {
		ref = "refs/mj/recovery/" + *session + "/" + oid
		valid, err := runGit(runner, repository, []string{"check-ref-format", ref}, nil)
		if err != nil {
			return "", err
		}
		if valid.Status != 0 {
			ref = "refs/mj/recovery/" + digestBytes([]byte(*session)) + "/" + oid
		}
	}
	// The ref itself, not what a symbolic ref there names, and not another
	// ref rev-parse would find for the same spelling.
	listed, err := gitBytes(runner, repository,
		[]string{"for-each-ref", "--format=%(refname)%00%(objectname)%00%(symref)", ref}, nil, "read recovery ref")
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(strings.TrimRight(string(listed), "\r\n"), "\n") {
		fields := strings.Split(strings.TrimRight(line, "\r"), "\x00")
		if len(fields) != 3 || fields[0] != ref {
			continue
		}
		if fields[2] != "" || fields[1] != oid {
			return "", fmt.Errorf("recovery ref %s already exists and does not name the saved commit %s", ref, oid)
		}
		return ref, nil
	}
	// The empty old value creates the ref only if it is still absent.
	if _, err := gitBytes(runner, repository, []string{"update-ref", "--no-deref", ref, oid, ""}, nil,
		"preserve a saved branch commit"); err != nil {
		return "", err
	}
	return ref, nil
}

// importCommittedBundle writes the bundle to a temporary file in the
// repository and imports it: unpacked when the checkout names its commit
// itself, fetched through HEAD otherwise. The file is removed on every path.
func importCommittedBundle(runner GitCommandRunner, repository string, data []byte, importsWithoutHead bool) error {
	bundle, err := os.CreateTemp(repository, ".tmp*")
	if err != nil {
		return fmt.Errorf("create temporary Git bundle in %s: %w", repository, err)
	}
	path := bundle.Name()
	defer core.RemoveLeftover(path, core.LeftoverScratch)
	if _, err := bundle.Write(data); err != nil {
		_ = bundle.Close()
		return fmt.Errorf("write temporary Git bundle: %w", err)
	}
	if err := bundle.Close(); err != nil {
		return fmt.Errorf("flush temporary Git bundle: %w", err)
	}
	arguments := []string{"fetch", path, "HEAD"}
	if importsWithoutHead {
		arguments = []string{"bundle", "unbundle", path}
	}
	_, err = gitSuccess(runner, repository, &GitCommand{Arguments: arguments}, "import committed delta bundle")
	return err
}

// restoreLinkedWorktrees recreates the checkout's linked worktrees, parents
// before children, each with the HEAD, index, files, operation and lock it
// was captured with.
func restoreLinkedWorktrees(runner GitCommandRunner, repository string, worktrees []LinkedWorktreeSnapshot) ([]string, error) {
	notices := []string{}
	ordered := make([]*LinkedWorktreeSnapshot, len(worktrees))
	for index := range worktrees {
		ordered[index] = &worktrees[index]
	}
	depth := func(worktree *LinkedWorktreeSnapshot) int {
		return len(archivePathComponents(worktree.Metadata.Path))
	}
	slices.SortStableFunc(ordered, func(left, right *LinkedWorktreeSnapshot) int {
		if order := cmp.Compare(depth(left), depth(right)); order != 0 {
			return order
		}
		return gitComparePaths(left.Metadata.Path, right.Metadata.Path)
	})
	for _, worktree := range ordered {
		worktreeNotices, err := restoreLinkedWorktree(runner, repository, worktree)
		if err != nil {
			return nil, fmt.Errorf("restore linked worktree %s: %w", worktree.Metadata.Path, err)
		}
		notices = append(notices, worktreeNotices...)
	}
	return notices, nil
}

// forgetMissingLinkedWorktrees is forgetMissingNestedWorktrees for a legacy
// snapshot's linked worktrees.
func forgetMissingLinkedWorktrees(runner GitCommandRunner, repository string, session *string, worktrees []LinkedWorktreeSnapshot) error {
	relatives := make([]string, 0, len(worktrees))
	for index := range worktrees {
		metadata := &worktrees[index].Metadata
		if err := validateLinkedWorktreeMetadata(metadata); err != nil {
			return err
		}
		relatives = append(relatives, metadata.Path)
	}
	return forgetMissingNestedWorktrees(runner, repository, session, relatives)
}

// forgetMissingNestedWorktrees removes, in one pass before the restore
// moves any branch, ref or HEAD, the registrations of the missing worktrees
// at relatives in checkout (forgetMissingWorktrees): a refusal for one leaves
// them all, and none still holds a branch the restore checks out. The paths
// are named, not looked up, so what the checkout is about to replace above
// them does not matter; the worktrees are added only below folders.
func forgetMissingNestedWorktrees(runner GitCommandRunner, checkout string, session *string, relatives []string) error {
	if len(relatives) == 0 {
		return nil
	}
	paths, err := nestedWorktreePaths(checkout, relatives)
	if err != nil {
		return err
	}
	return forgetMissingWorktrees(runner, checkout, session, paths)
}

// nestedWorktreePaths names the worktrees at relatives in checkout: only the
// checkout itself is resolved.
func nestedWorktreePaths(checkout string, relatives []string) ([]string, error) {
	root, err := core.Canonicalize(checkout)
	if err != nil {
		return nil, fmt.Errorf("resolve %s: %w", checkout, err)
	}
	paths := make([]string, 0, len(relatives))
	for _, relative := range relatives {
		paths = append(paths, gitJoin(root, relative))
	}
	return paths, nil
}

// listedWorktree is one entry of `git worktree list --porcelain`.
type listedWorktree struct {
	path   string
	branch *string
}

func listWorktrees(runner GitCommandRunner, repository string) ([]listedWorktree, error) {
	listed, err := gitBytes(runner, repository, []string{"worktree", "list", "--porcelain"}, nil, "list restore worktrees")
	if err != nil {
		return nil, err
	}
	var worktrees []listedWorktree
	for _, line := range bytes.Split(listed, []byte("\n")) {
		if raw, ok := bytes.CutPrefix(line, []byte("worktree ")); ok {
			path, err := core.FromGitBytes(raw)
			if err != nil {
				return nil, err
			}
			worktrees = append(worktrees, listedWorktree{path: path})
			continue
		}
		if len(worktrees) == 0 {
			continue
		}
		worktree := &worktrees[len(worktrees)-1]
		if branch, ok := bytes.CutPrefix(line, []byte("branch refs/heads/")); ok {
			name, err := gitDecodeUTF8(branch)
			if err != nil {
				return nil, fmt.Errorf("decode a worktree branch name: %w", err)
			}
			worktree.branch = &name
		}
	}
	return worktrees, nil
}

func restoreLinkedWorktree(runner GitCommandRunner, repository string, worktree *LinkedWorktreeSnapshot) ([]string, error) {
	metadata := &worktree.Metadata
	if err := validateLinkedWorktreeMetadata(metadata); err != nil {
		return nil, err
	}
	if err := ensureNoSymlinkAncestors(repository, metadata.Path); err != nil {
		return nil, err
	}
	directory := gitJoin(repository, metadata.Path)
	// start is the commit the worktree is added at. A branch with no commit
	// starts from the empty commit, as a snapshot's does, and then names the
	// branch again.
	start := metadata.HeadCommit
	if start == "" {
		var err error
		if start, err = emptyCommit(runner, repository); err != nil {
			return nil, err
		}
	} else if _, err := gitBytes(runner, repository, []string{"cat-file", "-e", start + "^{commit}"}, nil,
		"verify the linked worktree's commit"); err != nil {
		return nil, err
	}
	_, err := os.Lstat(directory)
	switch {
	case err == nil:
		// A retry finds what an earlier attempt made; anything else there is
		// not ours to overwrite.
		restored, err := isRestoredLinkedWorktree(runner, repository, directory, metadata, start)
		if err != nil {
			return nil, err
		}
		if !restored {
			return nil, fmt.Errorf("%s already exists and is not a worktree of this repository at %s",
				directory, start)
		}
		return []string{}, nil
	case errors.Is(err, fs.ErrNotExist):
	default:
		return nil, fmt.Errorf("inspect %s: %w", directory, err)
	}

	// The restore removed the registration of the worktree that was here
	// (forgetMissingLinkedWorktrees), with any rebase or bisect it was in and
	// the branch it held.
	listed, err := listWorktrees(runner, repository)
	if err != nil {
		return nil, err
	}
	arguments := []string{"worktree", "add"}
	// branchArguments is nil for a detached worktree, empty for a new branch
	// made from the commit, and the branch name for an existing branch.
	// unborn is a branch made again with no commit. fallback says why a
	// worktree saved on a branch is restored detached.
	var branchArguments []string
	detached, unborn := true, false
	var fallback string
	if metadata.Branch != nil {
		branch := *metadata.Branch
		if _, err := gitBytes(runner, repository, []string{"check-ref-format", "--branch", branch}, nil,
			"validate the linked worktree's branch"); err != nil {
			return nil, err
		}
		current, err := runGit(runner, repository,
			[]string{"rev-parse", "--verify", "--quiet", "refs/heads/" + branch + "^{commit}"}, nil)
		if err != nil {
			return nil, err
		}
		var existing *string
		switch current.Status {
		case 0:
			commit, err := trimOutput(current.Stdout, "decode a worktree branch commit")
			if err != nil {
				return nil, err
			}
			existing = &commit
		case 1:
		default:
			return nil, gitFailure("read the linked worktree's branch", &current)
		}
		common, err := gitCommonDirectory(runner, repository)
		if err != nil {
			return nil, err
		}
		operations, err := worktreeOperationsHolding(common, branch)
		if err != nil {
			return nil, err
		}
		heldElsewhere := len(operations) > 0 || slices.ContainsFunc(listed, func(entry listedWorktree) bool {
			return entry.branch != nil && *entry.branch == branch
		})
		switch {
		case heldElsewhere:
			fallback = "the branch is checked out in another worktree"
		case existing != nil && metadata.HeadCommit == "":
			fallback = "the branch had no commit when it was saved and has one here"
		case existing != nil && *existing != metadata.HeadCommit:
			fallback = "the branch has moved since it was saved"
		case existing != nil:
			detached, branchArguments = false, []string{branch}
		case metadata.HeadCommit == "":
			// Git does not stop a branch with no commit beside refs in its
			// way, such as refs/heads/a/b for refs/heads/a, and neither does
			// this (#2788): the first commit there fails as it would in the
			// checkout that was saved.
			detached, unborn = false, true
		default:
			detached = false
			arguments = append(arguments, "-b", branch)
		}
	}
	arguments = append(arguments, directory)
	switch {
	case detached || unborn:
		// Git before 2.42 cannot add a worktree on a branch with no commit.
		arguments = append(arguments, "--detach", start)
	case len(branchArguments) > 0:
		// An existing branch is named; a new one is made from the commit.
		arguments = append(arguments, branchArguments...)
	default:
		arguments = append(arguments, metadata.HeadCommit)
	}
	if err := refuseRegisteredWorktreePath(runner, repository, metadata.Path); err != nil {
		return nil, err
	}
	if _, err := gitSuccess(runner, repository, &GitCommand{Arguments: arguments}, "add the linked worktree"); err != nil {
		return nil, err
	}
	// All or nothing: a worktree left half-restored would be taken for a
	// finished one by a retry, which skips it and loses its dirty state.
	notices, err := func() ([]string, error) {
		if unborn {
			if _, err := gitText(runner, directory, []string{"symbolic-ref", "HEAD", "refs/heads/" + *metadata.Branch}); err != nil {
				return nil, err
			}
		}
		return restoreLinkedWorktreeState(runner, repository, directory, worktree)
	}()
	if err != nil {
		_, removal := gitSuccess(runner, repository, &GitCommand{
			Arguments: []string{"worktree", "remove", "--force", "--force", directory},
		}, "remove the partly restored linked worktree")
		if removal != nil {
			return nil, fmt.Errorf("also failed to clean up: %v: %w", removal, err)
		}
		return nil, err
	}
	if fallback != "" {
		slog.Warn("linked worktree restored detached", "worktree", metadata.Path, "branch", *metadata.Branch,
			"reason", fallback)
		notice := fmt.Sprintf("Restored linked worktree %s detached at %s instead of on branch '%s', because %s.",
			metadata.Path, start, *metadata.Branch, fallback)
		if metadata.HeadCommit == "" {
			notice += " The branch had no commit, so the worktree starts from an empty commit."
		}
		notices = append(notices, notice)
	}
	return notices, nil
}

// restorePatches applies a checkout's staged and unstaged patches onto its
// checked-out HEAD, then writes each changed file's bytes on disk, which the
// patches carry (raw_worktree.go), over the files Git converted. owner
// prefixes the failure messages.
func restorePatches(runner GitCommandRunner, directory string, staged []byte, unstaged []byte, owner string) error {
	if len(staged) == 0 && len(unstaged) == 0 {
		return nil
	}
	// The restore reproduces the files: apply.whitespace=fix or error in the
	// user's configuration must not edit them or refuse them.
	if len(staged) > 0 {
		if _, err := gitBytes(runner, directory, []string{"apply", "--binary", "--index", "--whitespace=nowarn", "-"}, staged,
			"restore "+owner+"staged Git patch"); err != nil {
			return err
		}
	}
	if len(unstaged) > 0 {
		if _, err := gitBytes(runner, directory, []string{"apply", "--binary", "--whitespace=nowarn", "-"}, unstaged,
			"restore "+owner+"unstaged Git patch"); err != nil {
			return err
		}
	}
	// The trees the capture compared: the restored index, and the same index
	// with the unstaged patch applied, which stores its files as blobs.
	temporary, err := privateIndex(runner, directory)
	if err != nil {
		return err
	}
	defer temporary.remove()
	objects, err := objectQuarantineCreate(runner, directory)
	if err != nil {
		return err
	}
	defer objects.close()
	private := func(arguments []string, stdin []byte, action string) (string, error) {
		output, err := gitSuccess(runner, directory, &GitCommand{
			Arguments: arguments, Stdin: stdin, Env: append([][2]string{{"GIT_INDEX_FILE", temporary.path}}, objects.env...),
		}, action)
		if err != nil {
			return "", err
		}
		return trimOutput(output, action)
	}
	index, err := private([]string{"write-tree"}, nil, "write the restored index tree")
	if err != nil {
		return err
	}
	work := index
	if len(unstaged) > 0 {
		if _, err := private([]string{"apply", "--cached", "--binary", "--whitespace=nowarn", "-"}, unstaged,
			"store "+owner+"unstaged files"); err != nil {
			return err
		}
		if work, err = private([]string{"write-tree"}, nil, "write the restored working tree"); err != nil {
			return err
		}
	}
	head, err := headOID(runner, directory)
	if err != nil {
		return err
	}
	if head, err = headTree(runner, directory, head); err != nil {
		return err
	}
	return writeRawWorktreeFiles(runner, directory, objects.env, head, index, work)
}

// restoreLinkedWorktreeState applies a linked worktree's dirty state,
// operation and lock to its fresh checkout of the recorded commit.
func restoreLinkedWorktreeState(
	runner GitCommandRunner,
	repository string,
	directory string,
	worktree *LinkedWorktreeSnapshot,
) ([]string, error) {
	notices := []string{}
	metadata := &worktree.Metadata
	if err := removeUnmergedPaths(runner, directory, metadata.GitOperation); err != nil {
		return nil, err
	}
	if err := restorePatches(runner, directory, worktree.StagedPatch, worktree.UnstagedPatch, "the linked worktree's "); err != nil {
		return nil, err
	}
	if err := restoreUntrackedTar(directory, worktree.UntrackedTar); err != nil {
		return nil, err
	}
	switch operation, payloads := metadata.GitOperation, worktree.OperationPayloads; {
	case operation == nil && payloads == nil:
	case operation != nil && payloads != nil:
		notice, err := operationRestore(runner, directory, operation, payloads)
		if err != nil {
			return nil, err
		}
		notices = append(notices, notice)
	default:
		return nil, errors.New("the linked worktree's Git operation metadata and payloads disagree")
	}
	if metadata.LockReason != nil {
		arguments := []string{"worktree", "lock"}
		if reason := *metadata.LockReason; reason != "" {
			arguments = append(arguments, "--reason", reason)
		}
		arguments = append(arguments, directory)
		if _, err := gitSuccess(runner, repository, &GitCommand{Arguments: arguments}, "lock the linked worktree"); err != nil {
			return nil, err
		}
	}
	return notices, nil
}

// isRestoredLinkedWorktree reports whether `directory` is already a worktree
// of `repository` as a restore of metadata leaves it: at its commit, or, for
// a branch with no commit, on that branch with no commit or detached at
// start, the empty commit.
func isRestoredLinkedWorktree(
	runner GitCommandRunner,
	repository string,
	directory string,
	metadata *core.LinkedWorktreeMetadata,
	start string,
) (bool, error) {
	common, err := gitCommonDirectory(runner, directory)
	if err != nil {
		return false, nil
	}
	expected, err := gitCommonDirectory(runner, repository)
	if err != nil {
		return false, err
	}
	same, err := sameDirectory(common, expected)
	if err != nil || !same {
		return false, err
	}
	// Git finds the repository from any directory below its checkout.
	if info, err := os.Lstat(filepath.Join(directory, ".git")); err != nil || !info.Mode().IsRegular() {
		return false, nil
	}
	head, err := readHead(runner, directory)
	if err != nil {
		return false, err
	}
	if head.Commit == "" {
		return metadata.HeadCommit == "" && head.Name == "refs/heads/"+*metadata.Branch, nil
	}
	if metadata.HeadCommit == "" && head.Kind != core.SnapshotHeadDetached {
		// The empty commit is only ever a detached HEAD of a restore.
		return false, nil
	}
	return head.Commit == start, nil
}

// restoreRemoteWorkspaceConfiguration rebuilds the Git configuration that
// makes a managed network workspace resumable. This runs after the checkout
// has been selected so a caller that moved a session onto a different branch
// keeps that branch while still inheriting the archived push destinations
// and immutable launch base.
func restoreRemoteWorkspaceConfiguration(runner GitCommandRunner, repository string, metadata *core.RepositoryMetadata) error {
	if !metadata.RemoteWorkspace {
		return nil
	}
	if metadata.Origin == "" {
		return errors.New("managed network workspace has no Git origin")
	}
	if metadata.BaseCommit == "" {
		return errors.New("managed network workspace has no immutable base commit")
	}
	if _, err := gitSuccess(runner, repository, &GitCommand{
		Arguments: []string{"config", "--local", "--replace-all", "remote.origin.url", metadata.Origin},
	}, "restore Git origin"); err != nil {
		return err
	}

	unset, err := runGit(runner, repository, []string{"config", "--local", "--unset-all", "remote.origin.pushurl"}, nil)
	if err != nil {
		return err
	}
	if unset.Status != 0 && unset.Status != 1 && unset.Status != 5 {
		return gitFailure("clear restored Git push URLs", &unset)
	}
	pushRefspec, err := runGit(runner, repository, []string{"config", "--local", "--unset-all", "remote.origin.push"}, nil)
	if err != nil {
		return err
	}
	if pushRefspec.Status != 0 && pushRefspec.Status != 1 && pushRefspec.Status != 5 {
		return gitFailure("clear restored Git push refspec", &pushRefspec)
	}
	for _, pushURL := range metadata.PushURLs {
		if _, err := gitSuccess(runner, repository, &GitCommand{
			Arguments: []string{"config", "--local", "--add", "remote.origin.pushurl", pushURL},
		}, "restore Git push URL"); err != nil {
			return err
		}
	}
	// Older archives could retain the recorded base without carrying its
	// object. Adding a GC root must not turn those existing restores into
	// failures; their marker/config behavior remains unchanged.
	retainBase, err := ManagedBaseIsAvailable(runner, repository, metadata.BaseCommit)
	if err != nil {
		return err
	}
	if !retainBase {
		slog.Warn("legacy checkpoint base object is absent; preserving its recorded base without a GC ref",
			"repository", repository, "base_commit", metadata.BaseCommit)
	}
	return core.FinalizeManagedCheckout(metadata.BaseCommit, retainBase, func(arguments []string) error {
		_, err := gitSuccess(runner, repository, &GitCommand{Arguments: slices.Clone(arguments)},
			"restore managed Git configuration")
		return err
	})
}

// ensureBranchAvailableForCheckout refuses to move a checkout onto a branch
// owned by another worktree, through its HEAD or its unfinished rebase or
// bisect. The checkout's own HEAD and operations do not count.
//
// `git checkout -B` permits this on some Git versions, leaving one branch
// attached to two worktrees. The restore path must detect that before it
// fetches or changes the destination checkout.
func ensureBranchAvailableForCheckout(runner GitCommandRunner, repository string, branch string) error {
	holders, err := readBranchHolders(runner, repository)
	if err != nil {
		return err
	}
	held, err := holders.heldElsewhere(branch)
	if err != nil {
		return err
	}
	if held {
		return fmt.Errorf("restore committed branch: branch %s is checked out in another worktree", gitRustDebugString(branch))
	}
	return nil
}

// branchHolders is what tells whether another worktree holds a branch:
// this checkout's HEAD, the branch lines of `git worktree list`, the
// symbolic refs among the branches, and every worktree's Git directory with
// its unfinished rebase or bisect.
type branchHolders struct {
	runner     GitCommandRunner
	repository string
	// head is the branch this checkout's HEAD resolves to, or "".
	head   string
	listed map[string]int
	// branches are the branches that resolve to a commit, and symrefs the
	// symbolic refs among them with what each names. Git leaves out a
	// symbolic ref to a branch with no commit.
	branches map[string]bool
	symrefs  map[string]string
	dirs     []core.WorktreeGitDir
	gitDir   string
	inMain   bool
}

// readBranchHolders reads the worktree state of repository once, so any
// number of branches can be checked against it.
func readBranchHolders(runner GitCommandRunner, repository string) (*branchHolders, error) {
	// The full name: `--short` writes heads/<branch> when a tag has its name.
	current, err := runGit(runner, repository, []string{"symbolic-ref", "--quiet", "HEAD"}, nil)
	if err != nil {
		return nil, err
	}
	if current.Status != 0 && current.Status != 1 {
		return nil, gitFailure("read current restore branch", &current)
	}
	// Git 2.31 has no `worktree list -z`. A branch line holds a ref name,
	// which cannot contain a newline.
	worktrees, err := runGit(runner, repository, []string{"worktree", "list", "--porcelain"}, nil)
	if err != nil {
		return nil, err
	}
	if worktrees.Status != 0 {
		return nil, gitFailure("list restore worktrees", &worktrees)
	}
	refs, err := gitBytes(runner, repository, []string{"for-each-ref", "--format=%(refname)%00%(symref)", "refs/heads/"}, nil,
		"list restore branches")
	if err != nil {
		return nil, err
	}
	// This checkout may itself be rebasing or bisecting the branch.
	gitDir, common, err := gitDirectories(runner, repository)
	if err != nil {
		return nil, err
	}
	dirs, err := core.ReadLocalWorktreeGitDirs(common)
	if err != nil {
		return nil, err
	}
	// Git can remove a holder's registration at any moment, so its own Git
	// directory is told apart by name rather than by resolving the holder:
	// the main worktree's is the common one, and a linked worktree's is the
	// registration of that name in common/worktrees.
	inMain, err := sameDirectory(gitDir, common)
	if err != nil {
		return nil, err
	}
	holders := &branchHolders{
		runner: runner, repository: repository,
		listed: map[string]int{}, branches: map[string]bool{}, symrefs: map[string]string{},
		dirs: dirs, gitDir: gitDir, inMain: inMain,
	}
	for _, field := range bytes.Split(worktrees.Stdout, []byte("\n")) {
		field = bytes.TrimSuffix(field, []byte("\r"))
		if ref, ok := strings.CutPrefix(string(field), "branch "); ok {
			holders.listed[ref]++
		}
	}
	for _, line := range bytes.Split(refs, []byte("\n")) {
		name, target, ok := bytes.Cut(bytes.TrimSuffix(line, []byte("\r")), []byte{0})
		if !ok {
			continue
		}
		holders.branches[string(name)] = true
		if len(target) > 0 {
			holders.symrefs[string(name)] = string(target)
		}
	}
	if current.Status == 0 {
		// Only line endings: a ref name can end in other white space.
		if holders.head, err = holders.resolve(strings.TrimRight(string(current.Stdout), "\r\n")); err != nil {
			return nil, err
		}
	}
	return holders, nil
}

// resolve is the ref that ref names through symbolic refs, ref itself when
// it is not one. The worktree list names a worktree on a symbolic ref by the
// branch it resolves to.
func (h *branchHolders) resolve(ref string) (string, error) {
	seen := map[string]bool{}
	for !seen[ref] {
		seen[ref] = true
		target, ok := h.symrefs[ref]
		if ok {
			ref = target
			continue
		}
		if h.branches[ref] || len(h.dirs) < 2 {
			return ref, nil
		}
		// A symbolic ref to a branch with no commit is not listed; only a
		// worktree can hold that branch, so ask Git when there is one.
		named, err := runGit(h.runner, h.repository, []string{"symbolic-ref", "--quiet", ref}, nil)
		if err != nil {
			return "", err
		}
		switch named.Status {
		case 0:
			return strings.TrimRight(string(named.Stdout), "\r\n"), nil
		case 1:
			return ref, nil
		default:
			return "", gitFailure("resolve a restore branch", &named)
		}
	}
	return ref, nil
}

// heldElsewhere reports whether a worktree other than this checkout has
// branch, or the branch it names as a symbolic ref, as its HEAD or in its
// unfinished rebase or bisect. This checkout's own rebase or bisect does not
// count.
func (h *branchHolders) heldElsewhere(branch string) (bool, error) {
	// No other worktree.
	if len(h.dirs) < 2 {
		return false, nil
	}
	ref := "refs/heads/" + branch
	resolved, err := h.resolve(ref)
	if err != nil {
		return false, err
	}
	count := h.listed[resolved]
	// The worktree list names the branch once for this checkout when its
	// HEAD does.
	if h.head == resolved {
		count--
	}
	if count > 0 {
		return true, nil
	}
	// An operation names the branch as it was given, which can be any
	// symbolic ref that resolves to the same branch.
	names := []string{ref, resolved}
	for name := range h.symrefs {
		target, err := h.resolve(name)
		if err != nil {
			return false, err
		}
		if target == resolved {
			names = append(names, name)
		}
	}
	for _, name := range names {
		if slices.ContainsFunc(core.WorktreeGitDirsHolding(h.dirs, name), func(dir core.WorktreeGitDir) bool {
			if h.inMain {
				return dir.Linked
			}
			return !dir.Linked || filepath.Base(dir.Path) != filepath.Base(h.gitDir)
		}) {
			return true, nil
		}
	}
	return false, nil
}

// worktreeOperationsHolding is the Git directories of the worktrees of the
// repository whose common Git directory is common and whose unfinished rebase
// or bisect holds branch while their HEAD is detached.
func worktreeOperationsHolding(common string, branch string) ([]core.WorktreeGitDir, error) {
	dirs, err := core.ReadLocalWorktreeGitDirs(common)
	if err != nil {
		return nil, err
	}
	return core.WorktreeGitDirsHolding(dirs, "refs/heads/"+branch), nil
}

// checkoutAdvice names the missing commit and how to make it reachable
// again: a snapshot without a bundle relies on origin for its committed
// history.
func checkoutAdvice(snapshot *RepositorySnapshot) string {
	headCommit := snapshot.Metadata.HeadCommit
	if len(snapshot.CommittedBundle) == 0 {
		return fmt.Sprintf("restore commit %s: the archive carries no committed bundle, so this commit must be reachable from the repository's origin; fetch the origin ref that contains it and retry", headCommit)
	}
	return fmt.Sprintf("restore commit %s", headCommit)
}

func runGit(runner GitCommandRunner, repository string, arguments []string, stdin []byte) (GitOutput, error) {
	return runner.Run(repository, &GitCommand{Arguments: arguments, Stdin: stdin})
}

type unreadableCheckoutError struct {
	Folders  []string
	Checkout string
	Problems string
}

func (e *unreadableCheckoutError) Error() string {
	return fmt.Sprintf("Git could not read %q in %s: %s", e.Folders, e.Checkout, e.Problems)
}

// Git can skip files on success and only warn. Filters and configuration
// write to stderr too, so callers check what a warning means.
func gitScanWorktree(runner GitCommandRunner, checkout string, command *GitCommand, action string) (GitOutput, error) {
	scan := *command
	scan.Arguments = append([]string{"-c", "core.fsmonitor=false"}, command.Arguments...)
	output, err := runner.Run(checkout, &scan)
	if err == nil && output.Status != 0 {
		err = gitFailure(action, &output)
	}
	return output, err
}

// scanWarning is Git's warning, each line once: a status that compares
// submodules relays the warnings of the status it runs in each one, which
// can repeat its own.
func scanWarning(stderr []byte) string {
	// Bound only the displayed diagnostic. Every nonblank line counts.
	const displayLines = 5
	var problems []string
	seen := map[string]bool{}
	omitted := 0
	for line := range bytes.SplitSeq(stderr, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 || seen[string(line)] {
			continue
		}
		seen[string(line)] = true
		if len(problems) < displayLines {
			problems = append(problems, string(line))
		} else {
			omitted++
		}
	}
	if omitted > 0 {
		problems = append(problems, fmt.Sprintf("(+%d more lines)", omitted))
	}
	return strings.Join(problems, "\n")
}

func scanPaths(listed []byte) ([]string, error) {
	var paths []string
	for _, raw := range snapshotNonEmptyFields(listed, 0) {
		path, err := core.FromGitBytes(raw)
		if err != nil {
			return nil, err
		}
		paths = append(paths, path)
	}
	return paths, nil
}

// trackedScan is the output of a scan of the tracked files.
type trackedScan struct {
	GitOutput
	// changed holds, after Git warned, the tracked paths the scan can have
	// left out.
	changed []trackedChange
	// gitlinks holds, after Git warned, the paths of the index's submodules
	// that Git does not skip.
	gitlinks []string
}

// trackedChange is a tracked path the scan can have left out.
type trackedChange struct {
	// path is the path as Git emitted it, which need not be UTF-8.
	path []byte
	// gone is whether Git counts the file as gone: nothing is at its path,
	// or the path leads through a file or a symbolic link.
	gone bool
	// submodule is whether only a submodule changed: the index holds a
	// gitlink, and nothing or a folder is at its path.
	submodule bool
}

// gitScanTracked runs a scan of the tracked files. Git leaves out a tracked
// file it cannot look up and only warns, but clean filters and configuration
// write to standard error too, so a warning only starts a check. The check
// cannot tell whether the scan was complete, since a folder can become
// searchable after the scan skipped it (#2881). It returns instead every
// file the scan would list now that it may not have listed then.
//
// `ls-files --modified` looks up each tracked file once: it lists one it
// cannot look up and one it can when it changed. It follows a symbolic link
// in the path, where the scan counts the file as gone, so each path in the
// index is also looked up here. One that still cannot be looked up names the
// folder that hides it. Git skips a file marked skip-worktree or
// assume-unchanged, so they are not looked up.
//
// Comparing the index with the disk, Git stops at a submodule or a
// repository in place of a file that it cannot read, even a submodule it is
// told to ignore, which is refused once the scan stops
// (stoppedAtRepositories). Any other failure of Git itself is returned as
// Git's.
func gitScanTracked(runner GitCommandRunner, checkout string, command *GitCommand, action string) (trackedScan, error) {
	scan, err := scanTrackedFiles(runner, checkout, command, action)
	return scan, stoppedAtRepositories(runner, checkout, command.Env, nil, command.Arguments, action, scan.Status, err)
}

// scanTrackedFiles is gitScanTracked before a scan Git stopped is asked
// where it stopped. With a refusal it also returns what the scan found
// outside the folders it names: Git's output and the paths it can have left
// out that could be looked up. The refusal gives the line of the lookup that
// found each folder (deniedRefusal), not Git's warning: a scan that compares
// submodules relays the warnings of the status it runs in each one, which
// name folders of that submodule as if they were in checkout.
func scanTrackedFiles(runner GitCommandRunner, checkout string, command *GitCommand, action string) (trackedScan, error) {
	output, err := gitScanWorktree(runner, checkout, command, action)
	scan := trackedScan{GitOutput: output}
	if err != nil || len(bytes.TrimSpace(output.Stderr)) == 0 {
		return scan, err
	}
	// --stage lists every index entry once per stage, and --modified adds a
	// record tagged C. The change check can run a filter, so only the output
	// counts.
	listing, err := gitScanWorktree(runner, checkout, &GitCommand{Arguments: []string{"ls-files", "-v", "--stage", "--modified", "-z"}, Env: command.Env}, action)
	if err != nil {
		return trackedScan{}, err
	}
	entries, err := scannedIndexEntries(listing.Stdout, action)
	if err != nil {
		return trackedScan{}, err
	}
	entries = slices.DeleteFunc(entries, func(found *indexEntry) bool { return found.hidden && !found.modified })
	denied, err := lookUpIndexEntries(checkout, entries, func(found *indexEntry, path string, metadata fs.FileInfo) {
		if found.gitlink {
			scan.gitlinks = append(scan.gitlinks, path)
		}
		switch {
		case metadata == nil:
			scan.changed = append(scan.changed, trackedChange{path: found.raw, gone: true, submodule: found.gitlink})
		case found.modified:
			scan.changed = append(scan.changed, trackedChange{path: found.raw, submodule: found.gitlink && metadata.IsDir()})
		}
	})
	if err != nil {
		return trackedScan{}, err
	}
	if refusal := deniedRefusal(checkout, denied); refusal != nil {
		return scan, refusal
	}
	slog.Debug("Git scan warning with readable tracked paths", "checkout", checkout, "action", action, "warning", scanWarning(output.Stderr))
	return scan, nil
}

// indexEntry is one path of the output of `git ls-files -v --stage`, with
// every stage of a conflicted path together.
type indexEntry struct {
	raw []byte
	// modified is whether --modified listed it.
	modified bool
	// hidden is whether it is marked skip-worktree or assume-unchanged,
	// which Git's scans do not look up.
	hidden  bool
	gitlink bool
}

// scannedIndexEntries reads the output of `git ls-files -v --stage -z`, with
// or without --modified, in index order.
func scannedIndexEntries(listed []byte, action string) ([]*indexEntry, error) {
	var order []*indexEntry
	entries := map[string]*indexEntry{}
	err := indexRecords(listed, action, func(tag, mode, raw []byte) {
		found := entries[string(raw)]
		if found == nil {
			found = &indexEntry{raw: raw}
			entries[string(raw)] = found
			order = append(order, found)
		}
		switch {
		case string(tag) == "C":
			found.modified = true
		case hiddenIndexTag(tag):
			found.hidden = true
		}
		found.gitlink = found.gitlink || string(mode) == "160000"
	})
	return order, err
}

// lookUpIndexEntries looks up the path of each entry in checkout as Git
// does (gitWorktreeEntry), and passes what is there, or nil for nothing, to
// found when it is not nil. A path behind a folder that refuses the lookup
// is not passed. denied names each such folder, from checkout, with the
// first path it hid and why, which Git's scans do not say when they skip
// every path behind one. Any other failure is returned at once.
func lookUpIndexEntries(checkout string, entries []*indexEntry, found func(entry *indexEntry, path string, metadata fs.FileInfo)) (denied map[string]string, err error) {
	denied = map[string]string{}
	for _, entry := range entries {
		path, err := core.FromGitBytes(entry.raw)
		if err != nil {
			return nil, err
		}
		metadata, err := gitWorktreeEntry(checkout, path)
		switch {
		case errors.Is(err, fs.ErrPermission):
			if folder := hidingFolder(err); denied[folder] == "" {
				cause := err
				if lookup, ok := errors.AsType[*fs.PathError](err); ok {
					cause = lookup.Err
				}
				denied[folder] = fmt.Sprintf("%s: %v", path, cause)
			}
		case err != nil:
			return nil, err
		case found != nil:
			found(entry, path, metadata)
		}
	}
	return denied, nil
}

// deniedRefusal is the refusal of checkout that names each folder in
// denied (lookUpIndexEntries) with its line, or nil when there is none.
func deniedRefusal(checkout string, denied map[string]string) *unreadableCheckoutError {
	if len(denied) == 0 {
		return nil
	}
	folders := slices.Sorted(maps.Keys(denied))
	problems := make([]string, 0, len(folders))
	for _, folder := range folders {
		problems = append(problems, denied[folder])
	}
	return &unreadableCheckoutError{Checkout: checkout, Folders: folders, Problems: strings.Join(problems, "\n")}
}

// indexRecords calls visit with the tag, mode and path of each record of
// `git ls-files -v --stage -z` output, `<tag> <mode> <object> <stage>\t<path>`,
// without copying them.
func indexRecords(listed []byte, action string, visit func(tag, mode, raw []byte)) error {
	for len(listed) > 0 {
		record, rest, _ := bytes.Cut(listed, []byte{0})
		listed = rest
		if len(record) == 0 {
			continue
		}
		fields, raw, ok := bytes.Cut(record, []byte{'\t'})
		tag, fields, tagged := bytes.Cut(fields, []byte{' '})
		mode, fields, moded := bytes.Cut(fields, []byte{' '})
		object, stage, staged := bytes.Cut(fields, []byte{' '})
		if !ok || !tagged || !moded || !staged || len(tag) == 0 || len(mode) == 0 || len(object) == 0 || len(stage) == 0 || bytes.IndexByte(stage, ' ') >= 0 {
			return fmt.Errorf("%s: malformed index entry %s", action, gitRustDebugString(string(record)))
		}
		visit(tag, mode, raw)
	}
	return nil
}

// hiddenIndexTag is whether an `ls-files -v` tag marks an entry
// skip-worktree (S) or assume-unchanged (lowercase), which Git's scans do
// not look up.
func hiddenIndexTag(tag []byte) bool {
	return string(tag) == "S" || !bytes.ContainsFunc(tag, unicode.IsUpper)
}

// comparedGitlinks are the gitlink paths, in index order and once each, in
// `git ls-files -v --stage -z` output that Git looks up when it compares the
// index with the disk: every stage of a conflicted gitlink, and none marked
// skip-worktree or assume-unchanged. Other entries are not copied.
func comparedGitlinks(listed []byte, action string) ([][]byte, error) {
	var links [][]byte
	// The stages of a path are adjacent in the index; path is the gitlink
	// of the previous record.
	var path []byte
	err := indexRecords(listed, action, func(tag, mode, raw []byte) {
		if string(mode) != "160000" {
			return
		}
		hidden := hiddenIndexTag(tag)
		if path != nil && bytes.Equal(path, raw) {
			if hidden && len(links) > 0 && bytes.Equal(links[len(links)-1], raw) {
				links = links[:len(links)-1]
			}
			return
		}
		path = raw
		if !hidden {
			links = append(links, raw)
		}
	})
	return links, err
}

// submoduleStatus asks a submodule whether it holds any change, untracked
// files included, whatever the user's configuration says.
var submoduleStatus = []string{
	"-c", "status.showUntrackedFiles=normal", "-c", "diff.ignoreSubmodules=none",
	"status", "--porcelain", "--untracked-files=normal", "--ignore-submodules=none",
}

// statusDirty runs `git status` with arguments, which compare submodules, in
// checkout and reports whether it found a change. After a warning, the walk
// for untracked files is checked when status lists them. Status also leaves
// out a submodule it cannot look up, and the tracked scan compares only a
// submodule's commit, so each submodule present is then asked in turn, as
// status asks it, untracked files included. After a warning every one is
// asked, even once a change is found, so a refusal names each folder Git
// cannot read in any of them, and a change does not hide a folder Git
// cannot read: both are returned.
//
// Where status stops, only the repositories Git cannot read that stop it,
// at every level, are named (repositoryStops), and any other stop leaves
// Git's failure. Status skips a submodule in a folder it cannot search
// without a word, so every submodule below checkout whose metadata Git
// cannot read, looked up before the status runs (unreadableGitFiles), is
// named too once Git's failure is known not to stand. Git cannot compare the tree of such a submodule, so
// no status runs in it, and where status stops in checkout, no further one
// runs: the tracked paths of every checkout the walk reached, less checkout
// itself when status finished, are looked up instead
// (unreadableTrackedFolders). That refusal names every folder there that
// hides a tracked path Git looks up, and nothing below a submodule whose
// .git Git cannot read. A change checkout's own status found is returned
// with it; no other change in that tree is reported.
func statusDirty(runner GitCommandRunner, checkout string, arguments []string, untracked bool, action string) (bool, error) {
	walked, walkErr := unreadableGitFiles(runner, checkout, action)
	scan, failure := scanTrackedFiles(runner, checkout, &GitCommand{Arguments: arguments}, action)
	dirty := len(bytes.TrimSpace(scan.Stdout)) != 0 || len(scan.changed) != 0
	stops := repositoryStops{runner: runner, action: action, nested: submoduleStatusCommand(arguments)}
	err := stops.refusal(checkout, nil, arguments, scan.Status, failure)
	found, refused := errors.AsType[*unreadableCheckoutError](err)
	if err != nil && !refused {
		return false, err
	}
	// After a status that stopped, any failure to ask leaves Git's.
	stopped := scan.Status != 0
	if found, err = keepUnreadable(checkout, found, walkErr); err != nil {
		if stopped {
			return false, failure
		}
		return false, err
	}
	if found != nil {
		// A status Git finished looked up every tracked path of checkout
		// itself; one it stopped did not.
		looked := walked[1:]
		if stopped {
			looked = walked
		}
		err := unreadableTrackedFolders(runner, checkout, looked, found, action)
		if _, refused := errors.AsType[*unreadableCheckoutError](err); stopped && !refused {
			return false, failure
		}
		return dirty, err
	}
	if len(bytes.TrimSpace(scan.Stderr)) == 0 {
		return dirty, nil
	}
	var unreadable *unreadableCheckoutError
	if untracked {
		listed, err := scanUntracked(runner, checkout, nil)
		if unreadable, err = keepUnreadable(checkout, unreadable, err); err != nil {
			return false, err
		}
		dirty = dirty || listed.skipped != "" || len(listed.files) != 0
	}
	for _, link := range scan.gitlinks {
		checkedOut, err := submoduleCheckedOut(runner, checkout, link)
		if err == nil && checkedOut {
			var changed bool
			changed, err = statusDirty(runner, gitJoin(checkout, link), submoduleStatus, true, action)
			dirty = dirty || changed
		}
		if unreadable, err = keepUnreadable(checkout, unreadable, err); err != nil {
			return false, err
		}
	}
	if unreadable != nil {
		return dirty, unreadable
	}
	return dirty, nil
}

// unreadableTrackedFolders is err, and when err is a refusal from Git, that
// refusal together with the folders that hide a tracked path in each of
// checkouts, all in root (unreadableTogether). Nothing here compares the
// index with the disk: each path the index lists is looked up, as Git's
// scans look it up after a warning, except one marked skip-worktree or
// assume-unchanged, which they do not look up.
func unreadableTrackedFolders(runner GitCommandRunner, root string, checkouts []string, err error, action string) error {
	unreadable, ok := errors.AsType[*unreadableCheckoutError](err)
	if !ok {
		return err
	}
	for _, checkout := range checkouts {
		listing, err := gitScanWorktree(runner, checkout, &GitCommand{Arguments: []string{"ls-files", "-v", "--stage", "-z"}}, action)
		if err != nil {
			return err
		}
		entries, err := scannedIndexEntries(listing.Stdout, action)
		if err != nil {
			return err
		}
		entries = slices.DeleteFunc(entries, func(entry *indexEntry) bool { return entry.hidden })
		denied, err := lookUpIndexEntries(checkout, entries, nil)
		if err != nil {
			return err
		}
		if unreadable, err = unreadableTogether(root, unreadable, deniedRefusal(checkout, denied)); err != nil {
			return err
		}
	}
	return unreadable
}

// unsearchableFolders names, for each path that cannot be looked up, the
// folder that refused the lookup.
func unsearchableFolders(checkout string, paths []string) []string {
	folders := map[string]bool{}
	for _, path := range paths {
		if _, err := gitWorktreeEntry(checkout, path); errors.Is(err, fs.ErrPermission) {
			folders[hidingFolder(err)] = true
		}
	}
	return slices.Sorted(maps.Keys(folders))
}

// deniedLookup is a lookup that a folder refused. The lookup that failed
// names the folder, so no later lookup can disagree with it.
type deniedLookup struct {
	// folder is the folder that cannot be searched, relative to the root,
	// or "./" for the root itself.
	folder string
	err    error
}

func (e *deniedLookup) Error() string { return e.err.Error() }

func (e *deniedLookup) Unwrap() error { return e.err }

// hidingFolder names the folder that refused the lookup err reports.
func hidingFolder(err error) string {
	if denied, ok := errors.AsType[*deniedLookup](err); ok {
		return denied.folder
	}
	return "./"
}

func gitSuccess(runner GitCommandRunner, repository string, command *GitCommand, action string) ([]byte, error) {
	output, err := runner.Run(repository, command)
	if err != nil {
		return nil, err
	}
	if output.Status != 0 {
		return nil, gitFailure(action, &output)
	}
	return output.Stdout, nil
}

func gitBytes(runner GitCommandRunner, repository string, arguments []string, stdin []byte, action string) ([]byte, error) {
	return gitSuccess(runner, repository, &GitCommand{Arguments: arguments, Stdin: stdin}, action)
}

// gitBytesOwned is gitBytes without stdin; Rust separates the two only by
// argument type.
func gitBytesOwned(runner GitCommandRunner, repository string, arguments []string, action string) ([]byte, error) {
	return gitBytes(runner, repository, arguments, nil, action)
}

type untrackedListing struct {
	files []byte
	// skipped holds Git's warning when it could not open a folder.
	skipped string
}

// paths names the listed files and, when Git skipped a folder, "./" for the
// whole checkout.
func (l untrackedListing) paths() ([]string, error) {
	files, err := scanPaths(l.files)
	if l.skipped != "" {
		files = append(files, "./")
	}
	return files, err
}

// untrackedIn names item, listed in the checkout at prefix, from the
// enclosing checkout. The item "./" stands for the whole checkout.
func untrackedIn(prefix string, item string) string {
	if item == "./" {
		return prefix + "/"
	}
	return gitJoin(prefix, item)
}

// scanUntracked lists the untracked files.
func scanUntracked(runner GitCommandRunner, checkout string, env [][2]string) (untrackedListing, error) {
	output, skipped, err := walkUntracked(runner, checkout, nil, []string{"--exclude-standard", "-z"}, nil, env, "list untracked files")
	return untrackedListing{files: output.Stdout, skipped: skipped}, err
}

// walkUntracked runs `git ls-files --others` with Git's global options,
// options and pathspecs, and returns Git's warning when the walk skipped a
// folder. Git warns about every folder it cannot open, but configuration and
// the environment write to stderr too. Only a walk of the working tree opens
// folders, so the walk skipped one exactly when its stderr differs from that
// of the same command without --others and with the pathspec ".git". That
// reads the index alone, and ".git" matches no index entry, so it prints
// nothing. The answer comes from the walk's own warning, so a folder that
// becomes readable afterwards cannot change it.
func walkUntracked(runner GitCommandRunner, checkout string, global []string, options []string, pathspecs []string, env [][2]string, action string) (GitOutput, string, error) {
	walk := slices.Concat(global, []string{"ls-files", "--others"}, options)
	if len(pathspecs) > 0 {
		walk = slices.Concat(walk, []string{"--"}, pathspecs)
	}
	output, err := gitScanWorktree(runner, checkout, &GitCommand{Arguments: walk, Env: env}, action)
	if err != nil || len(bytes.TrimSpace(output.Stderr)) == 0 {
		return output, "", err
	}
	control := slices.Concat(global, []string{"ls-files"}, options, []string{"--", ".git"})
	quiet, err := gitScanWorktree(runner, checkout, &GitCommand{Arguments: control, Env: env}, action)
	if err != nil {
		return output, "", err
	}
	if bytes.Equal(output.Stderr, quiet.Stderr) {
		slog.Debug("Git listed untracked files with a warning that does not come from the walk", "checkout", checkout, "action", action, "warning", scanWarning(output.Stderr))
		return output, "", nil
	}
	return output, scanWarning(output.Stderr), nil
}

// untrackedPaths lists the untracked files and repositories replacing tracked files.
func untrackedPaths(runner GitCommandRunner, checkout string) ([]string, error) {
	listed, err := scanUntracked(runner, checkout, nil)
	if err != nil {
		return nil, err
	}
	paths, err := listed.paths()
	if err != nil {
		return nil, err
	}
	nested, err := repositoriesInPlaceOfFiles(runner, checkout)
	return append(paths, nested...), err
}

// repositoriesInPlaceOfFiles lists the repositories that stand where the index
// holds a file. Git lists any other untracked repository among the untracked
// files, but says nothing about one of these.
//
// `git diff` would write the refreshed index to the checkout. Submodules are
// ignored because a damaged one must not stop the listing of the other files.
//
// Check the paths Git reports and the ones it skips because they are
// marked skip-worktree or assume-unchanged. If Git cannot compare the
// index with the disk, check every indexed file. The repositories found
// are returned with Git's refusal and the folders that refused a lookup,
// which Git's scans do not name when they skip every path behind one.
func repositoriesInPlaceOfFiles(runner GitCommandRunner, checkout string) ([]string, error) {
	action := "list the tracked files that are gone"
	scan, scanErr := gitScanTracked(runner, checkout, &GitCommand{Arguments: []string{"diff-files", "--raw", "-z", "--no-renames", "--ignore-submodules=all", "--diff-filter=DTU"}}, action)
	changed := map[string]bool{}
	if scanErr == nil {
		records, err := diffRecords(scan.Stdout)
		if err != nil {
			return nil, err
		}
		for _, record := range records {
			changed[string(record.path)] = true
		}
		for _, change := range scan.changed {
			if !change.submodule {
				changed[string(change.path)] = true
			}
		}
	} else if _, ok := errors.AsType[*unreadableCheckoutError](scanErr); !ok {
		return nil, scanErr
	}
	listing, err := gitScanWorktree(runner, checkout, &GitCommand{Arguments: []string{"ls-files", "-v", "--stage", "-z"}}, action)
	if err != nil {
		return nil, err
	}
	// The stages of a path are adjacent. Keep only candidates, once we
	// know none of their stages is a gitlink.
	var candidates []*indexEntry
	var entry indexEntry
	keep := func() {
		if entry.raw != nil && !entry.gitlink && (scanErr != nil || entry.hidden || changed[string(entry.raw)]) {
			candidates = append(candidates, &indexEntry{raw: entry.raw})
		}
	}
	err = indexRecords(listing.Stdout, action, func(tag, mode, raw []byte) {
		if !bytes.Equal(entry.raw, raw) {
			keep()
			entry = indexEntry{raw: raw}
		}
		entry.hidden = entry.hidden || hiddenIndexTag(tag)
		entry.gitlink = entry.gitlink || string(mode) == "160000"
	})
	if err != nil {
		return nil, err
	}
	keep()
	var found []string
	denied, err := lookUpIndexEntries(checkout, candidates, func(_ *indexEntry, path string, metadata fs.FileInfo) {
		if repositoryInPlaceOfFile(checkout, path, metadata) {
			found = append(found, path+"/")
		}
	})
	if err != nil {
		return nil, fmt.Errorf("look for a repository in place of a tracked file: %w", err)
	}
	refusal, _ := errors.AsType[*unreadableCheckoutError](scanErr)
	if refusal != nil {
		for _, folder := range refusal.Folders {
			delete(denied, folder)
		}
	}
	if len(denied) == 0 {
		return found, scanErr
	}
	unreadable, err := unreadableTogether(checkout, refusal, deniedRefusal(checkout, denied))
	if err != nil {
		return nil, err
	}
	return found, unreadable
}

// repositoryInPlaceOfFile is whether a repository stands at the tracked
// path, whose entry metadata describes, or nil when nothing is there. Git
// cannot list what is in a directory that cannot be read either, so that
// needs the same consent.
func repositoryInPlaceOfFile(checkout string, path string, metadata fs.FileInfo) bool {
	if metadata == nil {
		return false
	}
	nested, err := isNestedRepository(gitJoin(checkout, path), metadata)
	return nested || err != nil
}

// HiddenTrackedPaths lists the tracked paths whose index flags
// (skip-worktree, assume-unchanged) can hide tracked edits from Git's stash
// machinery.
func HiddenTrackedPaths(runner GitCommandRunner, checkout string) ([]string, error) {
	listed, err := gitBytes(runner, checkout, []string{"ls-files", "-v", "-z"}, nil, "inspect hidden tracked files")
	if err != nil {
		return nil, err
	}
	paths := []string{}
	for _, entry := range bytes.Split(listed, []byte{0}) {
		if len(entry) == 0 || (entry[0] != 'S' && !(entry[0] >= 'a' && entry[0] <= 'z')) {
			continue
		}
		if len(entry) < 2 || entry[1] != ' ' {
			return nil, errors.New("malformed Git index flag entry")
		}
		path, err := core.FromGitBytes(entry[2:])
		if err != nil {
			return nil, err
		}
		paths = append(paths, path)
	}
	return paths, nil
}

func gitText(runner GitCommandRunner, repository string, arguments []string) (string, error) {
	output, err := gitBytes(runner, repository, arguments, nil, "run Git command")
	if err != nil {
		return "", err
	}
	return trimOutput(output, "decode Git output")
}

func trimOutput(output []byte, action string) (string, error) {
	text, err := gitDecodeUTF8(output)
	if err != nil {
		return "", fmt.Errorf("%s: %w", action, err)
	}
	return strings.TrimSpace(text), nil
}

func gitFailure(action string, output *GitOutput) error {
	stderr := gitFromUTF8Lossy(output.Stderr)
	return fmt.Errorf("%s failed with status %d: %s", action, output.Status, strings.TrimSpace(stderr))
}

// gitDecodeUTF8 is Rust's `std::str::from_utf8`, failing with the text of
// Rust's Utf8Error ("invalid utf-8 sequence of 1 bytes from index 3",
// "incomplete utf-8 byte sequence from index 3").
func gitDecodeUTF8(output []byte) (string, error) {
	for index := 0; index < len(output); {
		valid, complete := gitUTF8Sequence(output[index:])
		switch {
		case valid > 0 && complete:
			index += valid
		case index+valid == len(output) && valid > 0:
			return "", fmt.Errorf("incomplete utf-8 byte sequence from index %d", index)
		default:
			return "", fmt.Errorf("invalid utf-8 sequence of %d bytes from index %d", max(valid, 1), index)
		}
	}
	return string(output), nil
}

// gitUTF8Sequence measures the UTF-8 sequence text starts with: valid is
// how many of its leading bytes form a valid sequence or a valid prefix of
// one, and complete whether that is a whole character. An invalid first
// byte gives zero.
func gitUTF8Sequence(text []byte) (valid int, complete bool) {
	first := text[0]
	width := 0
	switch {
	case first < 0x80:
		return 1, true
	case first >= 0xC2 && first <= 0xDF:
		width = 2
	case first >= 0xE0 && first <= 0xEF:
		width = 3
	case first >= 0xF0 && first <= 0xF4:
		width = 4
	default:
		return 0, false
	}
	low, high := byte(0x80), byte(0xBF)
	switch first {
	case 0xE0:
		low = 0xA0
	case 0xED:
		high = 0x9F
	case 0xF0:
		low = 0x90
	case 0xF4:
		high = 0x8F
	}
	for offset := 1; offset < width; offset++ {
		if offset >= len(text) {
			return offset, false
		}
		next := text[offset]
		if offset == 1 && (next < low || next > high) || offset > 1 && (next < 0x80 || next > 0xBF) {
			return offset, false
		}
	}
	return width, true
}

// gitFromUTF8Lossy is Rust's `String::from_utf8_lossy`, which replaces each
// maximal invalid subsequence with one U+FFFD.
func gitFromUTF8Lossy(output []byte) string {
	if utf8.Valid(output) {
		return string(output)
	}
	var text strings.Builder
	for index := 0; index < len(output); {
		valid, complete := gitUTF8Sequence(output[index:])
		if complete {
			text.Write(output[index : index+valid])
			index += valid
			continue
		}
		text.WriteString("�")
		index += max(valid, 1)
	}
	return text.String()
}

// gitRustDebugString renders text as Rust's `{:?}` does for a str.
func gitRustDebugString(text string) string {
	var quoted strings.Builder
	quoted.WriteByte('"')
	for index, r := range text {
		switch {
		case r == '\t':
			quoted.WriteString(`\t`)
		case r == '\r':
			quoted.WriteString(`\r`)
		case r == '\n':
			quoted.WriteString(`\n`)
		case r == '\\':
			quoted.WriteString(`\\`)
		case r == '"':
			quoted.WriteString(`\"`)
		case r == 0:
			quoted.WriteString(`\0`)
		case r == utf8.RuneError && !strings.HasPrefix(text[index:], "�"):
			// Invalid UTF-8 cannot occur in a Rust str; keep the byte visible.
			fmt.Fprintf(&quoted, `\u{%x}`, text[index])
		case !unicode.IsGraphic(r) || unicode.In(r, unicode.Mn, unicode.Me):
			// Rust escapes non-printable and grapheme-extending characters.
			fmt.Fprintf(&quoted, `\u{%x}`, r)
		default:
			quoted.WriteRune(r)
		}
	}
	quoted.WriteByte('"')
	return quoted.String()
}

// gitParseUint is Rust's `str::parse` for an unsigned integer of `bits`
// bits, failing with the text of Rust's ParseIntError.
func gitParseUint(text string, bits int) (uint64, error) {
	if text == "" {
		return 0, errors.New("cannot parse integer from empty string")
	}
	digits := text
	if text[0] == '+' {
		if len(text) == 1 {
			return 0, errors.New("invalid digit found in string")
		}
		digits = text[1:]
	}
	for index := 0; index < len(digits); index++ {
		if digits[index] < '0' || digits[index] > '9' {
			return 0, errors.New("invalid digit found in string")
		}
	}
	value, err := strconv.ParseUint(digits, 10, bits)
	if err != nil {
		return 0, errors.New("number too large to fit in target type")
	}
	return value, nil
}

// gitFields is Rust's `split_whitespace().collect()`, with nil for none.
func gitFields(text string) []string {
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return nil
	}
	return fields
}

// gitSortedKeys are a map's keys in order, as a Rust BTreeMap iterates them.
func gitSortedKeys[V any](values map[string]V) []string {
	return slices.Sorted(maps.Keys(values))
}

// gitComparePaths orders paths as Rust's Path Ord does: by component.
func gitComparePaths(left string, right string) int {
	return slices.CompareFunc(archivePathComponents(left), archivePathComponents(right),
		func(left, right archivePathComponent) int {
			// Component's derived order: by kind, then by text.
			if order := cmp.Compare(left.kind, right.kind); order != 0 {
				return order
			}
			return strings.Compare(left.text, right.text)
		})
}

// gitStripPrefix is Rust's Path::strip_prefix: the components of path after
// base's, when base's components are a prefix of path's.
func gitStripPrefix(path string, base string) (string, bool) {
	if !archivePathStartsWith(path, base) {
		return "", false
	}
	return gitJoinComponents(archivePathComponents(path)[len(archivePathComponents(base)):]), true
}

// gitJoin is Rust's Path::join: path pushed onto base without cleaning
// either, so a path reads in messages, and resolves, as Rust has it.
func gitJoin(base string, path string) string {
	switch {
	case filepath.IsAbs(path):
		return path
	case base != "" && !os.IsPathSeparator(base[len(base)-1]):
		return base + string(filepath.Separator) + path
	default:
		return base + path
	}
}

// gitCollectComponents is Rust's `path.components().collect::<PathBuf>()`.
func gitCollectComponents(path string) string {
	return gitJoinComponents(archivePathComponents(path))
}

// gitJoinComponents pushes each component onto an empty PathBuf.
func gitJoinComponents(components []archivePathComponent) string {
	joined := ""
	for _, component := range components {
		switch {
		case joined == "" || os.IsPathSeparator(joined[len(joined)-1]):
			joined += component.text
		default:
			joined += string(filepath.Separator) + component.text
		}
	}
	return joined
}

// gitComponentKey names a path by its components, so two spellings of one
// path, such as `a//b` and `a/b`, are the same key as Rust's Path equality
// has them.
func gitComponentKey(path string) string {
	components := archivePathComponents(path)
	texts := make([]string, len(components))
	for index, component := range components {
		texts[index] = component.text
	}
	return strings.Join(texts, "/")
}

// gitLines splits text as Rust's `str::lines` does: on "\n", dropping one
// "\r" before it, with no empty last line for a trailing newline.
func gitLines(text string) []string {
	var lines []string
	for text != "" {
		line, rest, found := strings.Cut(text, "\n")
		if found {
			line = strings.TrimSuffix(line, "\r")
		}
		lines = append(lines, line)
		text = rest
	}
	return lines
}

// worktreeTar is which working-tree files a tar holds, which decides the
// rules it is built, checked and restored under.
type worktreeTar int

const (
	// worktreeTarUntracked holds untracked files. A symbolic link must point
	// inside the checkout, and a restore never replaces a file.
	worktreeTarUntracked worktreeTar = iota
	// worktreeTarConflicted holds the working-tree files of unmerged paths.
	// They are tracked content and travel as exactly as the patches carry the
	// rest of the tracked tree: nothing is left out, a link keeps its
	// target, and a restore replaces the file the checkout wrote at the
	// path.
	worktreeTarConflicted
)

func (k worktreeTar) label() string {
	switch k {
	case worktreeTarUntracked:
		return "untracked"
	case worktreeTarConflicted:
		return "conflicted"
	}
	panic(fmt.Sprintf("unknown worktree tar kind %d", int(k)))
}

// writeUntrackedTar archives the untracked files named in `nulPaths` to
// output. `linkedWorktrees` are the directories of this repository's linked
// worktrees, which are captured as entries of their own, so a walk skips
// them instead of refusing them as foreign nested repositories.
func writeUntrackedTar(
	repository string,
	nulPaths []byte,
	linkedWorktrees map[string]struct{},
	progress func(GitSnapshotProgress) error,
	output io.Writer,
) error {
	var paths [][]byte
	for _, path := range bytes.Split(nulPaths, []byte{0}) {
		if len(path) > 0 {
			paths = append(paths, path)
		}
	}
	total := len(paths)
	builder := tar.NewWriter(output)
	for index, raw := range paths {
		relative, err := core.FromGitBytes(raw)
		if err != nil {
			return err
		}
		if err := validateWorktreeRelativePath(relative); err != nil {
			return err
		}
		if err := progress(GitSnapshotProgressUntrackedFile{Current: index + 1, Total: total, Path: relative}); err != nil {
			return err
		}
		source := gitJoin(repository, relative)
		if err := ensureNoSymlinkAncestors(repository, relative); err != nil {
			return err
		}
		metadata, err := os.Lstat(source)
		if err != nil {
			return fmt.Errorf("stat untracked path %s: %w", source, err)
		}
		if len(linkedWorktrees) > 0 && metadata.IsDir() {
			directory, err := core.Canonicalize(source)
			if err != nil {
				return fmt.Errorf("resolve %s: %w", source, err)
			}
			if _, linked := linkedWorktrees[directory]; linked {
				continue
			}
		}
		if err := appendWorktreeEntry(builder, repository, relative, metadata, worktreeTarUntracked); err != nil {
			return err
		}
	}
	if err := builder.Close(); err != nil {
		return fmt.Errorf("finish untracked-file tar: %w", err)
	}
	return nil
}

// buildConflictedWorktreeTar archives the working-tree files of unmerged
// paths to output, and returns the paths that had no file.
//
// A directory that has replaced a conflicted file is not that file. The files
// in it are untracked and travel with those (#2477). It stays refused where a
// side of the conflict is a submodule, whose files nothing here carries
// (#2317), and where it is a repository of its own, which Git does not list
// among the untracked files.
func buildConflictedWorktreeTar(repository string, unmerged []core.SavedUnmergedEntry, output io.Writer) (missing []string, err error) {
	submodules := map[string]bool{}
	for _, entry := range unmerged {
		submodules[entry.Path] = submodules[entry.Path] || entry.Mode == "160000"
	}
	builder := tar.NewWriter(output)
	for _, relative := range uniquePaths(unmerged) {
		if err := validateWorktreeRelativePath(relative); err != nil {
			return nil, err
		}
		metadata, err := worktreeEntry(repository, relative)
		if err != nil {
			return nil, err
		}
		if metadata != nil && metadata.IsDir() && !submodules[relative] {
			nested, err := isNestedRepository(gitJoin(repository, relative), metadata)
			if err != nil {
				return nil, err
			}
			if !nested {
				metadata = nil
			}
		}
		if metadata == nil {
			missing = append(missing, relative)
			continue
		}
		if err := appendWorktreeEntry(builder, repository, relative, metadata, worktreeTarConflicted); err != nil {
			return nil, err
		}
	}
	if err := builder.Close(); err != nil {
		return nil, fmt.Errorf("finish conflicted-file tar: %w", err)
	}
	return missing, nil
}

func isNestedRepository(source string, metadata fs.FileInfo) (bool, error) {
	if !metadata.IsDir() || core.ModeIsLink(metadata.Mode()) {
		return false, nil
	}
	// Rust's `try_exists` follows links and is false only for a missing
	// path.
	_, err := os.Stat(filepath.Join(source, ".git"))
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	default:
		return false, fmt.Errorf("inspect nested repository directory %s: %w", source, err)
	}
}

func appendWorktreeEntry(builder *tar.Writer, repository string, relative string, metadata fs.FileInfo, kind worktreeTar) error {
	// Git spells the top level and the relative path with /; in the host's
	// own separator the path the messages name has one kind on Windows.
	source := filepath.FromSlash(gitJoin(repository, relative))
	mode := metadata.Mode()
	switch {
	case mode&fs.ModeSymlink != 0:
		target, err := os.Readlink(source)
		if err != nil {
			return fmt.Errorf("read symlink %s: %w", source, err)
		}
		if kind == worktreeTarUntracked {
			if err := ValidateSymlinkTarget(relative, target); err != nil {
				return err
			}
		}
		return builder.WriteHeader(&tar.Header{
			Typeflag: tar.TypeSymlink,
			Name:     gitTarName(relative),
			Linkname: filepath.ToSlash(target),
			Mode:     0o777,
			ModTime:  time.Unix(0, 0),
			Format:   tar.FormatGNU,
		})
	case mode.IsRegular():
		header, err := gitTarFileHeader(metadata)
		if err != nil {
			return err
		}
		header.Name = gitTarName(relative)
		file, err := os.Open(source)
		if err != nil {
			return fmt.Errorf("open %s file %s: %w", kind.label(), source, err)
		}
		defer file.Close() //nolint:errcheck // read-only handle
		if err := builder.WriteHeader(header); err != nil {
			return err
		}
		_, err = io.Copy(builder, file)
		return err
	case metadata.IsDir():
		if kind == worktreeTarUntracked {
			nested, err := isNestedRepository(source, metadata)
			if err != nil {
				return err
			}
			if nested {
				return fmt.Errorf("%s%s: for a disposable scratch worktree, exclude this path using the outer "+
					"repository's .git/info/exclude; otherwise preserve its work separately",
					core.NestedRepositoryCheckpointError, source)
			}
		}
		return fmt.Errorf("unsupported %s directory at %s", kind.label(), source)
	default:
		// Rust's Debug for a file type that is none of the three.
		return fmt.Errorf("unsupported %s file type FileType { is_file: false, is_dir: false, is_symlink: false, .. } at %s",
			kind.label(), source)
	}
}

// gitTarName is a validated relative path as the tar crate's `set_path`
// writes it: its components joined by `/`.
func gitTarName(relative string) string {
	components := archivePathComponents(relative)
	texts := make([]string, len(components))
	for index, component := range components {
		texts[index] = filepath.ToSlash(component.text)
	}
	return strings.Join(texts, "/")
}

// gitTarFileInfo leaves a tar header's user and group names empty, as the
// tar crate's `Header::set_metadata` does.
type gitTarFileInfo struct{ fs.FileInfo }

func (gitTarFileInfo) Uname() (string, error) { return "", nil }
func (gitTarFileInfo) Gname() (string, error) { return "", nil }

// gitTarFileHeader is a GNU header for a regular file as the tar crate's
// `Header::set_metadata` fills it: size, whole-second modification time,
// owner ids and mode (with the file type bits on Unix; 0644 or 0444 on
// Windows), and no access or change time.
func gitTarFileHeader(metadata fs.FileInfo) (*tar.Header, error) {
	header, err := tar.FileInfoHeader(gitTarFileInfo{metadata}, "")
	if err != nil {
		return nil, err
	}
	header.Format = tar.FormatGNU
	header.ModTime = time.Unix(metadata.ModTime().Unix(), 0)
	header.AccessTime, header.ChangeTime = time.Time{}, time.Time{}
	header.Uname, header.Gname = "", ""
	if runtime.GOOS == "windows" {
		header.Uid, header.Gid = 0, 0
		header.Mode = 0o644
		if metadata.Mode().Perm()&0o200 == 0 {
			header.Mode = 0o444
		}
	} else {
		const regularFile = 0o100000
		header.Mode |= regularFile
	}
	return header, nil
}

func validateUntrackedTar(data []byte) error {
	return validateUntrackedTarReader(bytes.NewReader(data))
}

func validateUntrackedTarReader(reader io.Reader) error {
	return validateWorktreeTarReader(reader, worktreeTarUntracked)
}

func validateConflictedWorktreeTarReader(reader io.Reader) error {
	return validateWorktreeTarReader(reader, worktreeTarConflicted)
}

func validateWorktreeTarReader(reader io.Reader, kind worktreeTar) error {
	label := kind.label()
	archive := tar.NewReader(reader)
	for {
		header, err := archive.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read %s-file tar entry: %w", label, err)
		}
		relative := header.Name
		if err := validateWorktreeRelativePath(relative); err != nil {
			return err
		}
		symlink := header.Typeflag == tar.TypeSymlink
		if !gitTarIsFile(header) && !symlink {
			return fmt.Errorf("%s tar contains unsupported entry type for '%s'", label, relative)
		}
		if symlink {
			if header.Linkname == "" {
				return fmt.Errorf("%s symlink '%s' has no target", label, relative)
			}
			if kind == worktreeTarUntracked {
				if err := ValidateSymlinkTarget(relative, header.Linkname); err != nil {
					return err
				}
			}
		}
	}
}

// gitTarIsFile is the tar crate's `EntryType::is_file`: a regular file,
// whether its type flag is `0` or the old NUL.
func gitTarIsFile(header *tar.Header) bool {
	return header.Typeflag == tar.TypeReg || header.Typeflag == '\x00'
}

func restoreUntrackedTar(repository string, data []byte) error {
	return restoreWorktreeTar(repository, data, worktreeTarUntracked)
}

func restoreWorktreeTar(repository string, data []byte, kind worktreeTar) error {
	label := kind.label()
	if err := validateWorktreeTarReader(bytes.NewReader(data), kind); err != nil {
		return err
	}
	archive := tar.NewReader(bytes.NewReader(data))
	for {
		header, err := archive.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read %s-file tar entry: %w", label, err)
		}
		relative := header.Name
		if err := ensureNoSymlinkAncestors(repository, relative); err != nil {
			return err
		}
		destination := gitJoin(repository, relative)
		parent := filepath.Dir(destination)
		if err := os.MkdirAll(parent, 0o777); err != nil {
			return fmt.Errorf("create directory %s: %w", parent, err)
		}
		if err := ensureNoSymlinkAncestors(repository, relative); err != nil {
			return err
		}
		if kind == worktreeTarUntracked {
			if metadata, err := os.Lstat(destination); err == nil {
				// Before #2348 a checkpoint also carried a file that
				// `git rm --cached` left on disk in its unstaged patch.
				same, err := holdsTarEntry(destination, metadata, header, archive)
				if err != nil {
					return err
				}
				if !same {
					return fmt.Errorf("refusing to overwrite restored untracked path '%s'", destination)
				}
				// The tar holds the mode the file had on disk.
				if header.Typeflag != tar.TypeSymlink && runtime.GOOS != "windows" {
					if err := os.Chmod(destination, fs.FileMode(header.Mode&0o777)); err != nil {
						return err
					}
				}
				continue
			}
		}
		if header.Typeflag == tar.TypeSymlink {
			if header.Linkname == "" {
				return fmt.Errorf("%s symlink '%s' has no target", label, relative)
			}
			if err := createSymlink(header.Linkname, destination); err != nil {
				return err
			}
			continue
		}
		output, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
		if err != nil {
			return fmt.Errorf("create %s file %s: %w", label, destination, err)
		}
		if _, err := io.Copy(output, archive); err != nil {
			_ = output.Close()
			return err
		}
		if err := output.Sync(); err != nil {
			_ = output.Close()
			return err
		}
		if err := output.Close(); err != nil {
			return err
		}
		if runtime.GOOS != "windows" {
			if err := os.Chmod(destination, fs.FileMode(header.Mode&0o777)); err != nil {
				return err
			}
		}
	}
}

// holdsTarEntry reports whether the file or symbolic link at path, described
// by metadata, is what header and contents would restore: a link to the same
// target, or a regular file of the same bytes. Its mode may differ, because
// only the tar holds the mode the file had on disk: with core.filemode=false
// Git recorded an executable file as an ordinary one.
func holdsTarEntry(path string, metadata fs.FileInfo, header *tar.Header, contents io.Reader) (bool, error) {
	if header.Typeflag == tar.TypeSymlink {
		if !core.ModeIsLink(metadata.Mode()) {
			return false, nil
		}
		target, err := os.Readlink(path)
		if err != nil {
			return false, fmt.Errorf("read symlink %s: %w", path, err)
		}
		// A target's spelling matters: `file/` does not resolve when `file` is a
		// regular file. An older capture wrote `a//b` to the tar as `a/b`, so its
		// two copies of such a link differ and are refused.
		return filepath.ToSlash(target) == header.Linkname, nil
	}
	if !metadata.Mode().IsRegular() || metadata.Size() != header.Size {
		return false, nil
	}
	file, err := openUntrackedFile(path)
	if err != nil {
		return false, err
	}
	defer file.Close() //nolint:errcheck // read-only handle
	// The file can be large, so neither copy is read into memory whole.
	existing, archived := make([]byte, 64*1024), make([]byte, 64*1024)
	for unread := header.Size; unread > 0; {
		count := min(unread, int64(len(existing)))
		if _, err := io.ReadFull(file, existing[:count]); err != nil {
			return false, fmt.Errorf("read %s: %w", path, err)
		}
		if _, err := io.ReadFull(contents, archived[:count]); err != nil {
			return false, fmt.Errorf("read the archived %s: %w", path, err)
		}
		if !bytes.Equal(existing[:count], archived[:count]) {
			return false, nil
		}
		unread -= count
	}
	return true, nil
}

// removeWorktreeFile removes the file, symbolic link or empty directory at
// relative, if there is one, and the directories that leaves empty. The
// checkout makes an empty directory for each submodule. A directory that holds
// anything is an error: the restored tree disagrees with the archived one.
func removeWorktreeFile(root string, relative string) error {
	metadata, err := worktreeEntry(root, relative)
	if err != nil || metadata == nil {
		return err
	}
	path := gitJoin(root, relative)
	if err := os.Remove(path); err != nil {
		if metadata.IsDir() {
			return fmt.Errorf("refusing to replace directory '%s' with a conflicted file: %w", path, err)
		}
		return fmt.Errorf("remove %s: %w", path, err)
	}
	components := archivePathComponents(relative)
	for length := len(components) - 1; length > 0; length-- {
		// This fails at the first directory that still holds something.
		if os.Remove(gitJoin(root, gitJoinComponents(components[:length]))) != nil {
			break
		}
	}
	return nil
}

// errThroughJunction is worktreeEntry's refusal of a path below a Windows
// junction.
var errThroughJunction = errors.New("traverses a junction")

// worktreeEntry describes what the checkout at root has at relative, or is nil
// when it has nothing there. Git finds nothing below a file or a symbolic
// link, wherever the link leads. No path below one is looked up, because
// systems report that differently. A Windows junction is refused: Git sees the
// files behind it.
func worktreeEntry(root string, relative string) (fs.FileInfo, error) {
	return walkWorktree(root, relative, false)
}

// gitWorktreeEntry is worktreeEntry as Git sees the checkout: Git looks
// through a Windows junction as through a folder. It is only for deciding
// what Git reports; nothing is written or removed through it.
func gitWorktreeEntry(root string, relative string) (fs.FileInfo, error) {
	return walkWorktree(root, relative, true)
}

func walkWorktree(root string, relative string, throughJunctions bool) (fs.FileInfo, error) {
	current := root
	components := archivePathComponents(relative)
	for index, component := range components {
		if component.kind != archiveComponentNormal {
			return nil, fmt.Errorf("unsafe path '%s'", relative)
		}
		current = gitJoin(current, component.text)
		metadata, err := os.Lstat(current)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return nil, nil
		case errors.Is(err, fs.ErrPermission):
			folder := gitJoinComponents(components[:index])
			if folder == "" {
				folder = "./"
			}
			return nil, &deniedLookup{folder: folder, err: fmt.Errorf("inspect %s: %w", current, err)}
		case err != nil:
			return nil, fmt.Errorf("inspect %s: %w", current, err)
		case index == len(components)-1:
			return metadata, nil
		case metadata.IsDir():
		case core.ModeIsLink(metadata.Mode()) && metadata.Mode()&fs.ModeSymlink == 0:
			if !throughJunctions {
				return nil, fmt.Errorf("path '%s' %w", relative, errThroughJunction)
			}
		default:
			return nil, nil
		}
	}
	return nil, fmt.Errorf("unsafe path '%s'", relative)
}

// ensureNoSymlinkAncestors refuses a path whose already-existing
// intermediate directories include a symlink or a Windows junction, so a
// restore can never be redirected out of `root`.
func ensureNoSymlinkAncestors(root string, relative string) error {
	current := root
	components := archivePathComponents(relative)
	for index := 0; index+1 < len(components); index++ {
		component := components[index]
		if component.kind != archiveComponentNormal {
			return fmt.Errorf("unsafe path '%s'", relative)
		}
		current = gitJoin(current, component.text)
		metadata, err := os.Lstat(current)
		switch {
		case err == nil:
			if core.ModeIsLink(metadata.Mode()) {
				return fmt.Errorf("path '%s' traverses a symlink", relative)
			}
		case errors.Is(err, fs.ErrNotExist):
			return nil
		default:
			return fmt.Errorf("inspect %s: %w", current, err)
		}
	}
	return nil
}

func ValidateSymlinkTarget(linkPath string, target string) error {
	if filepath.IsAbs(target) {
		return fmt.Errorf("symlink '%s' has an absolute target", linkPath)
	}
	// The depth of the link's parent: Path::parent drops a last component
	// that is normal, `.` or `..`, and there is none above a root.
	depth := 0
	if components := archivePathComponents(linkPath); len(components) > 0 {
		switch components[len(components)-1].kind {
		case archiveComponentNormal, archiveComponentCurDir, archiveComponentParentDir:
			depth = len(components) - 1
		default:
		}
	}
	for _, component := range archivePathComponents(target) {
		switch component.kind {
		case archiveComponentNormal:
			depth++
		case archiveComponentCurDir:
		case archiveComponentParentDir:
			if depth == 0 {
				return fmt.Errorf("symlink '%s' escapes the repository", linkPath)
			}
			depth--
		case archiveComponentPrefix, archiveComponentRootDir:
			return fmt.Errorf("symlink '%s' escapes the repository", linkPath)
		}
	}
	return nil
}

// createSymlink makes `destination` a symbolic link to `target`. Rust uses
// `symlink_file` on Windows; os.Symlink makes a directory link there only
// when the target already resolves to a directory.
func createSymlink(target string, destination string) error {
	if err := os.Symlink(target, destination); err != nil {
		return fmt.Errorf("create symlink %s: %w", destination, err)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Session export
// ---------------------------------------------------------------------------

// ExportRefusedExitCode is the exit code the worker's export subcommands use
// for a precondition the caller can fix, such as a repository with no push
// remote or a session with no recorded base. Anything else is an ordinary
// failure, and clap's exit code 2 stays reserved for a worker too old to
// know these subcommands at all.
const ExportRefusedExitCode = 3

// SessionExportError is why a session export could not be produced: a
// SessionExportErrorRefused or a SessionExportErrorFailed.
//
// A refusal is a precondition the caller can act on, and it survives the
// worker process boundary as ExportRefusedExitCode plus the reason on
// standard error, so the API can answer 409 with that reason instead of 500.
//
//sumtype:decl
type SessionExportError interface {
	error
	isSessionExportError()
}

// SessionExportErrorRefused is a refusal with its reason. Words is what the
// caller reads, worded in its language, and never names a path the caller did
// not give or an OS or Git error; Err, when set, is that detail, which only
// the daemon's log keeps.
type SessionExportErrorRefused struct {
	Words l10n.Message
	Err   error
}

// sessionRefused is the refusal l10n.Msg(format, args...) words.
func sessionRefused(format l10n.Text, args ...any) SessionExportErrorRefused {
	return SessionExportErrorRefused{Words: l10n.Msg(format, args...)}
}

func (e SessionExportErrorRefused) Unwrap() error { return e.Err }

// SessionExportErrorFailed is any other failure (Rust: From<anyhow::Error>).
type SessionExportErrorFailed struct {
	Err error
}

func (SessionExportErrorRefused) isSessionExportError() {}
func (SessionExportErrorFailed) isSessionExportError()  {}

func (e SessionExportErrorRefused) Error() string { return e.Words.English() }
func (e SessionExportErrorFailed) Error() string  { return e.Err.Error() }
func (e SessionExportErrorFailed) Unwrap() error  { return e.Err }

// SessionDiff is a summary or selected-file patch against the session's
// resolved base.
type SessionDiff struct {
	Diff string `json:"diff"`
	// Base is empty when the diff is against an empty tree (sessionDiffStart).
	Base string `json:"base"`
	// Head is empty on a branch that has no commit.
	Head string `json:"head"`
	// HeadDescendsFromBase reports whether the base is an ancestor of HEAD.
	// It is nil without a base, and older workers omit it (serde default;
	// written as null).
	HeadDescendsFromBase *bool          `json:"head_descends_from_base"`
	TrackedFiles         []DiffStatFile `json:"tracked_files,omitempty"`
	UntrackedFiles       []string       `json:"untracked_files,omitempty"`
	UntrackedTotal       *uint64        `json:"untracked_total,omitempty"`
}

type DiffStatFile struct {
	Path       string  `json:"path"`
	Insertions *uint64 `json:"insertions"`
	Deletions  *uint64 `json:"deletions"`
	Binary     bool    `json:"binary"`
}

// UnmarshalJSON requires the fields serde requires.
func (f *DiffStatFile) UnmarshalJSON(data []byte) error {
	type plain DiffStatFile
	if err := gitRequireJSONFields(data, "path", "binary"); err != nil {
		return err
	}
	return json.Unmarshal(data, (*plain)(f))
}

// untrackedDiffstatLimit bounds summary JSON and the web Changed Files DOM
// for checkouts like the brokkbench checkout with 424,715 untracked files
// (#1083). The total stays exact.
const untrackedDiffstatLimit = 500

// sessionDiffConfig keeps diff read-only: Git normally writes refreshed stat
// metadata to the real index during diff.
var sessionDiffConfig = [2]string{"-c", "diff.autoRefreshIndex=false"}

// UnmarshalJSON requires the fields serde requires.
func (d *SessionDiff) UnmarshalJSON(data []byte) error {
	type plain SessionDiff
	if err := gitRequireJSONFields(data, "diff", "base", "head"); err != nil {
		return err
	}
	return json.Unmarshal(data, (*plain)(d))
}

// gitRequireJSONFields fails as serde does for a struct whose fields without
// a default, none of them an Option, are names: on a null where the struct
// belongs, and on such a field that is absent or null.
func gitRequireJSONFields(data []byte, names ...string) error {
	_, err := serdejson.Check(data, nil, serdejson.Options{Required: names, RejectNull: true, Noun: "struct"})
	return err
}

// SessionDiffText is Rust's `session_diff`, renamed because Go cannot name
// a function after the SessionDiff type: the diff alone.
func SessionDiffText(runner GitCommandRunner, repository string, base *string, branch *string, paths []string) (string, SessionExportError) {
	details, err := SessionDiffDetails(runner, repository, base, branch, paths)
	if err != nil {
		return "", err
	}
	return details.Diff, nil
}

func SessionDiffDetails(runner GitCommandRunner, repository string, base *string, branch *string, paths []string) (SessionDiff, SessionExportError) {
	if paths == nil {
		paths = []string{}
	}
	return sessionDiffWithMode(runner, repository, base, branch, paths)
}

// SessionLaunchBase is what the changes of a session in the user's own checkout
// are compared with: the base its launch record names. Without one, only a
// checkout with no commit has an answer. A base in the checkout's Git
// configuration is another session's, so it is not a substitute.
func SessionLaunchBase(runner GitCommandRunner, repository string, sessionID string) (string, SessionExportError) {
	checkout, exportErr := locateSessionCheckout(runner, repository)
	if exportErr != nil {
		return "", exportErr
	}
	record, err := ReadLaunchRecord(runner, checkout.topLevel, sessionID)
	if err != nil {
		return "", SessionExportErrorFailed{Err: err}
	}
	if record != nil && record.Base != "" {
		return record.Base, nil
	}
	return unrecordedSessionBase(runner, checkout.topLevel)
}

// notInGitRepositoryRefusal is why a session export of a folder in no Git
// repository is refused.
const notInGitRepositoryRefusal l10n.Text = "this session's folder is not in a Git repository, so it has no Git changes to show or export"

// locateSessionCheckout is locateCheckout for a session export. A folder in
// no Git repository has no history to compare with, so exporting its changes
// is refused; any other failure, such as a .git file naming a repository that
// is gone, is a failure.
func locateSessionCheckout(runner GitCommandRunner, directory string) (checkoutLocation, SessionExportError) {
	checkout, err := locateCheckout(runner, directory)
	var absent notInGitRepositoryError
	if errors.As(err, &absent) {
		return checkoutLocation{}, sessionRefused(notInGitRepositoryRefusal)
	}
	if err != nil {
		return checkoutLocation{}, SessionExportErrorFailed{Err: err}
	}
	return checkout, nil
}

// unrecordedSessionBase is the empty tree when the checkout has no commit, so
// that everything in it is new, and a refusal when it has one.
func unrecordedSessionBase(runner GitCommandRunner, repository string) (string, SessionExportError) {
	head, err := headOID(runner, repository)
	if err != nil {
		return "", SessionExportErrorFailed{Err: err}
	}
	if head != "" {
		return "", sessionRefused("no session base recorded; choose one with `mj diff --base <commit>`")
	}
	empty, err := EmptyTreeID(runner, repository)
	if err != nil {
		return "", SessionExportErrorFailed{Err: err}
	}
	return empty, nil
}

// SessionDiffPatch exports a unified patch of all tracked changes in the
// checkout.
func SessionDiffPatch(runner GitCommandRunner, repository string, base *string, branch *string) (string, SessionExportError) {
	details, err := sessionDiffWithMode(runner, repository, base, branch, nil)
	if err != nil {
		return "", err
	}
	return details.Diff, nil
}

// locateSessionBase locates the checkout and names the revision a session
// export compares against: the caller's base, else the launch base the
// checkout recorded. A nil base means no base is recorded anywhere.
func locateSessionBase(runner GitCommandRunner, repository string, base *string, branch *string) (string, *string, SessionExportError) {
	failed := func(err error) (string, *string, SessionExportError) {
		return "", nil, SessionExportErrorFailed{Err: err}
	}
	checkout, exportErr := locateSessionCheckout(runner, repository)
	if exportErr != nil {
		return "", nil, exportErr
	}
	repository = checkout.topLevel
	if base != nil {
		requested := strings.TrimSpace(*base)
		if requested == "" {
			return "", nil, sessionRefused("diff base must not be empty")
		}
		return checkout.topLevel, &requested, nil
	}
	recorded, err := RemoteWorkspaceBase(runner, repository)
	if err != nil {
		return failed(err)
	}
	if branch != nil && recorded == nil {
		recorded, err = branchCreationCommit(runner, repository, *branch)
		if err != nil {
			return failed(err)
		}
	}
	return checkout.topLevel, recorded, nil
}

// sessionDiffStart is what a session diff compares the working tree with.
type sessionDiffStart struct {
	topLevel string
	// commit is the session base. It is empty when the session started on a
	// branch with no commit, and when no base is recorded and the branch has
	// no commit: everything in the checkout is then new.
	commit string
	// tree names what to compare with: commit, or the empty tree without one.
	tree string
	// recorded is false when the start was chosen because HEAD names no commit.
	recorded bool
}

// resolveSessionDiffStart locates the checkout and resolves the commit a
// session diff compares against.
func resolveSessionDiffStart(runner GitCommandRunner, repository string, base *string, branch *string) (sessionDiffStart, SessionExportError) {
	topLevel, recorded, exportErr := locateSessionBase(runner, repository, base, branch)
	if exportErr != nil {
		return sessionDiffStart{}, exportErr
	}
	if recorded != nil {
		_, commit, exportErr := resolveCommit(runner, topLevel, *recorded)
		if refusal, refused := exportErr.(SessionExportErrorRefused); refused {
			empty, err := EmptyTreeID(runner, topLevel)
			if err != nil {
				return sessionDiffStart{}, SessionExportErrorFailed{Err: err}
			}
			if *recorded == empty {
				return sessionDiffStart{topLevel: topLevel, tree: empty, recorded: true}, nil
			}
			// Git removes a commit no ref or reflog reaches, such as the
			// launch commit of a branch since rewritten (#2712).
			exportErr = sessionRefused("%s; choose one with `mj diff --base <commit>`", refusal.Words)
		}
		return sessionDiffStart{topLevel: topLevel, commit: commit, tree: commit, recorded: true}, exportErr
	}
	empty, exportErr := unrecordedSessionBase(runner, topLevel)
	return sessionDiffStart{topLevel: topLevel, tree: empty}, exportErr
}

func resolveCommit(runner GitCommandRunner, topLevel string, base string) (string, string, SessionExportError) {
	failed := func(err error) (string, string, SessionExportError) {
		return "", "", SessionExportErrorFailed{Err: err}
	}
	resolved, err := runGit(runner, topLevel,
		[]string{"rev-parse", "--verify", "--end-of-options", base + "^{commit}"}, nil)
	if err != nil {
		return failed(err)
	}
	if resolved.Status != 0 {
		return "", "", sessionRefused("diff base %s does not resolve to a commit", gitRustDebugString(base))
	}
	resolvedBase, err := trimOutput(resolved.Stdout, "resolve the session diff base")
	if err != nil {
		return failed(err)
	}
	return topLevel, resolvedBase, nil
}

// SessionBundleBytes exports the session's committed history as a native
// Git bundle.
//
// The bundle holds `HEAD`, the local branches and the tags, and the commits
// they reach beyond the session base. The base is base, else the launch base
// the checkout recorded; with none recorded and fallbackOrigin set, it is
// everything `origin` already has. Stashes, operation state and Mjolnir's
// own refs are not bundled, so the bundle is committed history and nothing
// else. A session with no commits beyond its base is refused, because Git
// cannot write an empty bundle and its edits are in the patch export.
//
// selectedRefs names exactly the refs to bundle besides `HEAD`, for a
// checkout whose branches and tags are not all the session's: one rebuilt
// from a seed repository also holds what the seed gained since. Nil bundles
// every local branch and tag of a checkout that owns its Git directory. A
// linked worktree shares branches and tags with its siblings, so it bundles
// only its own `HEAD` and the branch checked out there.
func SessionBundleBytes(runner GitCommandRunner, repository string, base *string, branch *string, fallbackOrigin bool, selectedRefs []string) ([]byte, SessionExportError) {
	failed := func(err error) ([]byte, SessionExportError) {
		return nil, SessionExportErrorFailed{Err: err}
	}
	for _, name := range selectedRefs {
		if !strings.HasPrefix(name, "refs/") {
			return failed(fmt.Errorf("%s is not a full ref name", gitRustDebugString(name)))
		}
	}
	topLevel, recorded, exportErr := locateSessionBase(runner, repository, base, branch)
	if exportErr != nil {
		return nil, exportErr
	}
	var revisions gitRevisions
	var noneMessage l10n.Text
	switch {
	case recorded != nil:
		_, resolved, exportErr := resolveCommit(runner, topLevel, *recorded)
		if exportErr != nil {
			return nil, exportErr
		}
		revisions.exclusions = []string{resolved}
		noneMessage = "no commits beyond the session base; use `mj export --kind patch` for uncommitted edits"
	case fallbackOrigin:
		origin, err := originObjects(runner, topLevel)
		if err != nil {
			return failed(err)
		}
		if len(origin) == 0 {
			return nil, sessionRefused(
				"no session base is recorded and the checkout has no origin refs to bundle against; use `mj export --kind patch` for uncommitted edits")
		}
		revisions.exclusions = origin
		noneMessage = "no commits beyond origin; use `mj export --kind patch` for uncommitted edits"
	default:
		return nil, sessionRefused("no session base recorded")
	}
	gitDir, commonDir, err := gitDirectories(runner, topLevel)
	if err != nil {
		return failed(err)
	}
	ownsGitDir, err := sameDirectory(gitDir, commonDir)
	if err != nil {
		return failed(err)
	}
	head, err := headOID(runner, topLevel)
	if err != nil {
		return failed(err)
	}
	if head != "" {
		revisions.tips = []string{"HEAD"}
	}
	ownRefs := selectedRefs
	if selectedRefs == nil && !ownsGitDir && head == "" {
		ownRefs = []string{}
	} else if selectedRefs == nil && !ownsGitDir {
		// Git lets one worktree hold a branch, and it names the same commit
		// as `HEAD`; a detached `HEAD` has none.
		branch, err := runGit(runner, topLevel, []string{"symbolic-ref", "--quiet", "HEAD"}, nil)
		if err != nil {
			return failed(err)
		}
		switch branch.Status {
		case 0:
			name, err := trimOutput(branch.Stdout, "read the checked-out branch")
			if err != nil {
				return failed(err)
			}
			ownRefs = []string{name}
		case 1:
			ownRefs = []string{}
		default:
			return failed(gitFailure("read the checked-out branch", &branch))
		}
	}
	if ownRefs == nil {
		revisions.branchesAndTags = true
	} else {
		// A BTreeSet in Rust: each ref once, in byte order.
		revisions.tips = append(revisions.tips, slices.Compact(slices.Sorted(slices.Values(ownRefs)))...)
	}
	if len(revisions.tips) == 0 && !revisions.branchesAndTags {
		return nil, sessionRefused(noneMessage)
	}
	count, err := revisions.count(runner, topLevel, "count commits beyond the session base")
	if err != nil {
		return failed(err)
	}
	if count == 0 {
		return nil, sessionRefused(noneMessage)
	}
	command := revisions.bundleCommand()
	bundle, err := gitSuccess(runner, topLevel, &command, "create the session bundle")
	if err != nil {
		return failed(err)
	}
	return bundle, nil
}

// SessionDiffPatchBytes exports the whole-checkout patch as the exact bytes
// Git wrote. File content is not required to be UTF-8, so this must not go
// through a string conversion.
func SessionDiffPatchBytes(runner GitCommandRunner, repository string, base *string, branch *string) ([]byte, SessionExportError) {
	start, exportErr := resolveSessionDiffStart(runner, repository, base, branch)
	if exportErr != nil {
		return nil, exportErr
	}
	patch, err := sessionPatchBytes(runner, start.topLevel, start.tree, nil)
	if err != nil {
		return nil, sessionDiffFailure(err)
	}
	return patch, nil
}

// sessionDiffFailure is err as a session export error. A submodule or folder
// Git cannot read stops its comparison, so the diff is refused, naming each
// one from the checkout; Git's own words stay in the diagnostic.
func sessionDiffFailure(err error) SessionExportError {
	unreadable, ok := errors.AsType[*unreadableCheckoutError](err)
	if !ok {
		return SessionExportErrorFailed{Err: err}
	}
	names := make([]string, len(unreadable.Folders))
	for index, folder := range unreadable.Folders {
		names[index] = gitRustDebugString(folder)
	}
	return SessionExportErrorRefused{Words: l10n.CountMsg(len(names),
		"Git cannot read %s in the checkout, so it cannot compare the session's changes; make it readable to the session and retry",
		"Git cannot read %s in the checkout, so it cannot compare the session's changes; make them readable to the session and retry",
		strings.Join(names, ", ")), Err: err}
}

// sessionDiffWithMode: nil paths select the whole-checkout patch used by
// export; empty paths the summary.
func sessionDiffWithMode(runner GitCommandRunner, repository string, base *string, branch *string, paths []string) (SessionDiff, SessionExportError) {
	failed := func(err error) (SessionDiff, SessionExportError) {
		return SessionDiff{}, SessionExportErrorFailed{Err: err}
	}
	if slices.Contains(paths, "") {
		return SessionDiff{}, sessionRefused("diff paths must not be empty")
	}
	start, exportErr := resolveSessionDiffStart(runner, repository, base, branch)
	if exportErr != nil {
		return SessionDiff{}, exportErr
	}
	repository = start.topLevel
	result := SessionDiff{Base: start.commit}
	// Without a recorded base, the start was chosen because HEAD names no
	// commit. Reading HEAD again could find one the session has made since.
	if start.recorded {
		var err error
		if result.Head, err = headOID(runner, repository); err != nil {
			return failed(fmt.Errorf("resolve the session diff head: %w", err))
		}
	}
	if start.commit != "" {
		descends, err := descendsFrom(runner, repository, result.Head, start.commit)
		if err != nil {
			return failed(err)
		}
		result.HeadDescendsFromBase = &descends
	}
	switch {
	case paths == nil:
		var err error
		if result.Diff, err = sessionPatch(runner, repository, start.tree, nil); err != nil {
			return SessionDiff{}, sessionDiffFailure(err)
		}
	case len(paths) == 0:
		if err := summarizeSessionDiff(runner, repository, start.tree, &result); err != nil {
			return SessionDiff{}, sessionDiffFailure(err)
		}
	default:
		untracked, err := selectedUntracked(runner, start, paths)
		if err != nil {
			return failed(err)
		}
		if len(untracked) > 0 {
			for index, name := range untracked {
				untracked[index] = gitRustDebugString(name)
			}
			return SessionDiff{}, sessionRefused(
				"untracked path(s) cannot be diffed: %s — use `mj fetch` to read untracked files",
				strings.Join(untracked, ", "))
		}
		if result.Diff, err = sessionPatch(runner, repository, start.tree, paths); err != nil {
			return SessionDiff{}, sessionDiffFailure(err)
		}
	}
	return result, nil
}

// selectedUntracked lists the untracked files that paths select. A path that
// names a file or a submodule of the base selects that entry's change, even if
// something untracked is in its place now, as after `git switch --orphan`.
func selectedUntracked(runner GitCommandRunner, start sessionDiffStart, paths []string) ([]string, error) {
	if start.commit != "" {
		arguments := append([]string{"--literal-pathspecs", "ls-tree", "-r", "--name-only", "-z", start.tree, "--"}, paths...)
		listed, err := gitBytesOwned(runner, start.topLevel, arguments, "find selected paths in the session base")
		if err != nil {
			return nil, err
		}
		inBase := map[string]bool{}
		for _, name := range bytes.Split(listed, []byte{0}) {
			inBase[string(name)] = true
		}
		paths = slices.DeleteFunc(slices.Clone(paths), func(selected string) bool {
			slashed := filepath.ToSlash(selected)
			// Git takes such an ending for a directory, never for the file.
			switch slashed[strings.LastIndexByte(slashed, '/')+1:] {
			case "", ".", "..":
				return false
			}
			return inBase[slashpath.Clean(slashed)]
		})
		if len(paths) == 0 {
			return nil, nil
		}
	}
	arguments := append([]string{"--literal-pathspecs", "ls-files", "--others", "--exclude-standard", "-z", "--"}, paths...)
	listed, err := gitBytesOwned(runner, start.topLevel, arguments, "check selected paths for untracked files")
	if err != nil {
		return nil, err
	}
	return nulRecords(listed), nil
}

// descendsFrom reports whether base is an ancestor of head. A base that HEAD
// no longer descends from means the session rewrote the history the base sits
// on, so the diff reverts commits the session never touched. An empty head is
// a branch with no commit, which descends from nothing.
func descendsFrom(runner GitCommandRunner, repository string, head string, base string) (bool, error) {
	if head == "" {
		return false, nil
	}
	ancestry, err := runGit(runner, repository, []string{"merge-base", "--is-ancestor", base, head}, nil)
	if err != nil {
		return false, err
	}
	switch ancestry.Status {
	case 0:
		return true, nil
	case 1: // Git's plain "not an ancestor", not a failure.
		return false, nil
	default:
		return false, gitFailure("compare the session base with HEAD", &ancestry)
	}
}

// sessionPatch is the patch of the given paths, or of the whole checkout
// when paths is nil.
func sessionPatch(runner GitCommandRunner, repository string, base string, paths []string) (string, error) {
	patch, err := sessionPatchBytes(runner, repository, base, paths)
	if err != nil {
		return "", err
	}
	return core.LossyUTF8(patch), nil
}

// sessionPatchBytes is the patch from base to the working tree. diff-index
// ignores the settings that make `git diff` write a patch `git apply` refuses
// (patchFormat), and never writes the user's index. Edits inside a submodule
// are left out: a patch cannot carry them, and Git would only add "-dirty" to
// the submodule's commit. Git still reads the commit of each submodule paths
// select, so one it cannot read is refused once Git stops at it, as is a
// repository in place of a file (sessionComparison).
func sessionPatchBytes(runner GitCommandRunner, repository string, base string, paths []string) ([]byte, error) {
	action := "diff tracked session paths"
	comparison := []string{"diff-index", "-p", "--binary", "--no-ext-diff", "--ignore-submodules=dirty", "-M", base}
	return sessionComparison(runner, repository, comparison, paths, action)
}

// sessionComparison is the output of comparison, Git's arguments for a
// comparison of the working tree of repository, the checkout's top level,
// without a pathspec. It is limited to paths when there are any, and otherwise
// covers the whole checkout. When Git stops at a repository in place of a
// file or a submodule it cannot read, it is the refusal that names it
// (stoppedAtRepositories).
func sessionComparison(runner GitCommandRunner, repository string, comparison []string, paths []string, action string) ([]byte, error) {
	arguments := slices.Concat(comparison, []string{"--", ":/"})
	if len(paths) != 0 {
		arguments = slices.Concat([]string{"--literal-pathspecs"}, comparison, []string{"--"}, paths)
	}
	output, err := runner.Run(repository, &GitCommand{Arguments: arguments})
	if err != nil {
		return nil, err
	}
	if output.Status != 0 {
		return nil, stoppedAtRepositories(runner, repository, nil, paths, comparison, action, output.Status, gitFailure(action, &output))
	}
	return output.Stdout, nil
}

// nulRecords are the non-empty NUL-separated records, each read as lossy
// UTF-8.
func nulRecords(output []byte) []string {
	var records []string
	for _, entry := range bytes.Split(output, []byte{0}) {
		if len(entry) > 0 {
			records = append(records, core.LossyUTF8(entry))
		}
	}
	return records
}

// summarizeSessionDiff summarizes the changes from base to the working tree
// of repository, the checkout's top level. Git reads the commit of each
// submodule, so one it cannot read is refused once Git stops at it, as is a
// repository in place of a file (sessionComparison).
func summarizeSessionDiff(runner GitCommandRunner, repository string, base string, result *SessionDiff) error {
	// Keep stat and numstat aligned. Disabling renames gives each old/new
	// name its own row and each row a single literal path.
	// Textconv can write cached conversions into the object store.
	diff := func(flags []string, action string) ([]byte, error) {
		comparison := slices.Concat(sessionDiffConfig[:], []string{"diff"}, flags,
			[]string{"--no-ext-diff", "--no-textconv", "--no-color", "--ignore-submodules=dirty", "--no-renames", base})
		return sessionComparison(runner, repository, comparison, nil, action)
	}
	stat, err := diff([]string{"--stat"}, "summarize tracked session changes")
	if err != nil {
		return err
	}
	numstat, err := diff([]string{"--numstat", "-z"}, "count tracked session changes")
	if err != nil {
		return err
	}
	tracked := []DiffStatFile{}
	for _, entry := range nulRecords(numstat) {
		fields := strings.SplitN(entry, "\t", 3)
		if len(fields) < 1 {
			return errors.New("missing Git numstat insertions")
		}
		if len(fields) < 2 {
			return errors.New("missing Git numstat deletions")
		}
		if len(fields) < 3 {
			return errors.New("missing Git numstat path")
		}
		insertions, deletions := fields[0], fields[1]
		file := DiffStatFile{Path: fields[2], Binary: insertions == "-" && deletions == "-"}
		if !file.Binary {
			added, err := gitParseUint(insertions, 64)
			if err != nil {
				return err
			}
			removed, err := gitParseUint(deletions, 64)
			if err != nil {
				return err
			}
			file.Insertions, file.Deletions = &added, &removed
		}
		tracked = append(tracked, file)
	}
	result.TrackedFiles = tracked

	listed, err := gitBytes(runner, repository,
		[]string{"ls-files", "--others", "--exclude-standard", "--full-name", "-z", "--", ":/"}, nil,
		"list untracked session files")
	if err != nil {
		return err
	}
	untracked := nulRecords(listed)
	total := uint64(len(untracked))
	slices.Sort(untracked)
	if len(untracked) > untrackedDiffstatLimit {
		untracked = untracked[:untrackedDiffstatLimit]
	}
	result.UntrackedTotal = &total
	result.UntrackedFiles = untracked
	result.Diff = core.LossyUTF8(stat)
	if total > 0 {
		var text strings.Builder
		text.WriteString(result.Diff)
		if result.Diff != "" {
			text.WriteByte('\n')
		}
		text.WriteString("Untracked files (use `mj fetch` to read):\n")
		for _, path := range result.UntrackedFiles {
			if strings.ContainsFunc(path, unicode.IsControl) {
				path = gitRustDebugString(path)
			}
			fmt.Fprintf(&text, "  %s (untracked)\n", path)
		}
		if remaining := total - uint64(len(result.UntrackedFiles)); remaining > 0 {
			fmt.Fprintf(&text, "  ... and %d more untracked files\n", remaining)
		}
		result.Diff = text.String()
	}
	return nil
}

// branchCreationCommit is the commit a branch was created at, read from its
// reflog.
//
// The oldest reflog entry is the branch's creation, so its commit is where
// the session started. Reflogs expire, which is why a recorded base is
// preferred; this is the fallback for sessions created before one was
// recorded.
func branchCreationCommit(runner GitCommandRunner, repository string, branch string) (*string, error) {
	output, err := runGit(runner, repository, []string{"reflog", "show", "--format=%H", "refs/heads/" + branch}, nil)
	if err != nil {
		return nil, err
	}
	if output.Status != 0 {
		return nil, nil
	}
	text, err := gitDecodeUTF8(output.Stdout)
	if err != nil {
		return nil, fmt.Errorf("decode the branch reflog: %w", err)
	}
	lines := gitLines(text)
	for index := len(lines) - 1; index >= 0; index-- {
		if commit := strings.TrimSpace(lines[index]); commit != "" {
			return &commit, nil
		}
	}
	return nil, nil
}

// PushedBranch is a branch this push created or advanced, and the remote it
// reached.
type PushedBranch struct {
	Remote string `json:"remote"`
	Branch string `json:"branch"`
}

// UnmarshalJSON requires the fields serde requires.
func (b *PushedBranch) UnmarshalJSON(data []byte) error {
	type plain PushedBranch
	if err := gitRequireJSONFields(data, "remote", "branch"); err != nil {
		return err
	}
	return json.Unmarshal(data, (*plain)(b))
}

// PushBranchError is why a session branch could not be pushed: a
// PushBranchErrorNoRemote, PushBranchErrorInvalidBranch,
// PushBranchErrorNotInRepository, PushBranchErrorNonFastForward or
// PushBranchErrorFailed.
//
// A missing remote and a remote branch that moved on are separated from a
// failed push because the caller can act on them without reading Git's
// output: configuring a remote, or choosing another branch name or
// reconciling the remote branch, makes the same call work.
//
//sumtype:decl
type PushBranchError interface {
	error
	isPushBranchError()
}

// PushBranchErrorNoRemote: the repository names neither
// `remote.pushDefault` nor `origin`.
type PushBranchErrorNoRemote struct{}

// PushBranchErrorInvalidBranch: Git would not accept the name as a branch.
type PushBranchErrorInvalidBranch string

// PushBranchErrorNotInRepository: the session's folder is in no Git
// repository, so it has no branch to push.
type PushBranchErrorNotInRepository struct{}

// PushBranchErrorNonFastForward: the remote refused the push because its
// branch has commits the session's HEAD does not contain. Err is Git's
// failure, for a log; Error names only the branch and the remote.
type PushBranchErrorNonFastForward struct {
	Remote string
	Branch string
	Err    error
}

// PushBranchErrorFailed is any other failure (Rust: From<anyhow::Error>).
type PushBranchErrorFailed struct {
	Err error
}

func (PushBranchErrorNoRemote) isPushBranchError()        {}
func (PushBranchErrorInvalidBranch) isPushBranchError()   {}
func (PushBranchErrorNotInRepository) isPushBranchError() {}
func (PushBranchErrorNonFastForward) isPushBranchError()  {}
func (PushBranchErrorFailed) isPushBranchError()          {}

func (e PushBranchErrorNoRemote) Error() string        { return e.Words().English() }
func (e PushBranchErrorNotInRepository) Error() string { return e.Words().English() }
func (e PushBranchErrorInvalidBranch) Error() string   { return e.Words().English() }
func (e PushBranchErrorNonFastForward) Error() string  { return e.Words().English() }
func (PushBranchErrorNoRemote) Words() l10n.Message    { return l10n.Msg("no push remote configured") }
func (PushBranchErrorNotInRepository) Words() l10n.Message {
	return l10n.Msg(notInGitRepositoryRefusal)
}
func (e PushBranchErrorInvalidBranch) Words() l10n.Message {
	return l10n.Msg("%s is not a valid branch name", gitRustDebugString(string(e)))
}
func (e PushBranchErrorNonFastForward) Words() l10n.Message {
	return l10n.Msg("branch %s on remote %s already has commits that are not in this session; choose a different branch name or reconcile the remote branch",
		gitRustDebugString(e.Branch), gitRustDebugString(e.Remote))
}
func (e PushBranchErrorNonFastForward) Unwrap() error { return e.Err }
func (e PushBranchErrorFailed) Error() string         { return e.Err.Error() }
func (e PushBranchErrorFailed) Unwrap() error         { return e.Err }

// PushBranch pushes the session's current HEAD to `branch` on the
// repository's push remote.
//
// The refspec names HEAD rather than the session branch so this works the
// same way on a detached checkout, and the destination is spelled in full so
// a remote's push rules cannot redirect it somewhere else.
func PushBranch(runner GitCommandRunner, repository string, branch string) (PushedBranch, PushBranchError) {
	if strings.HasPrefix(branch, "-") {
		return PushedBranch{}, PushBranchErrorInvalidBranch(branch)
	}
	// Before the name check, which fails in a repository Git cannot read.
	// --git-dir also finds a bare repository, which has no work tree.
	if _, err := repositoryGit(runner, repository, []string{"rev-parse", "--git-dir"}, "locate the Git repository"); err != nil {
		var absent notInGitRepositoryError
		if errors.As(err, &absent) {
			return PushedBranch{}, PushBranchErrorNotInRepository{}
		}
		return PushedBranch{}, PushBranchErrorFailed{Err: err}
	}
	checked, err := runGit(runner, repository, []string{"check-ref-format", "--branch", branch}, nil)
	if err != nil {
		return PushedBranch{}, PushBranchErrorFailed{Err: err}
	}
	if checked.Status != 0 {
		return PushedBranch{}, PushBranchErrorInvalidBranch(branch)
	}
	remote, failure := pushRemote(runner, repository)
	if failure != nil {
		return PushedBranch{}, failure
	}
	destination := "refs/heads/" + branch
	// --porcelain reports each ref's outcome on standard output in a fixed
	// form, which is how a rejected ref is told from any other failure.
	pushed, err := runner.Run(repository, &GitCommand{
		Arguments: []string{"push", "--porcelain", remote, "HEAD:" + destination},
		Env:       [][2]string{{"LC_ALL", "C"}},
	})
	if err != nil {
		return PushedBranch{}, PushBranchErrorFailed{Err: err}
	}
	if pushed.Status != 0 {
		failure := gitFailure("push the session branch", &pushed)
		// --porcelain moves each ref's outcome from standard error to here.
		if report := strings.TrimSpace(gitFromUTF8Lossy(pushed.Stdout)); report != "" {
			failure = fmt.Errorf("%w\n%s", failure, report)
		}
		if pushRejectedAsBehind(pushed.Stdout, destination) {
			return PushedBranch{}, PushBranchErrorNonFastForward{Remote: remote, Branch: branch, Err: failure}
		}
		return PushedBranch{}, PushBranchErrorFailed{Err: failure}
	}
	return PushedBranch{Remote: remote, Branch: branch}, nil
}

// pushRejectedAsBehind is whether `git push --porcelain` reports that it
// rejected destination because the remote has commits the push does not
// contain: `!<TAB><source>:<destination><TAB>[rejected] (non-fast-forward)`,
// or `(fetch first)` when those commits are not in the local repository
// either. A `[remote rejected]` line, such as a declining hook, is not this.
func pushRejectedAsBehind(stdout []byte, destination string) bool {
	for _, line := range strings.Split(string(stdout), "\n") {
		fields := strings.Split(strings.TrimRight(line, "\r"), "\t")
		if len(fields) < 3 || fields[0] != "!" {
			continue
		}
		_, to, found := strings.Cut(fields[1], ":")
		if !found || to != destination {
			continue
		}
		switch fields[2] {
		case "[rejected] (non-fast-forward)", "[rejected] (fetch first)":
			return true
		}
	}
	return false
}

// pushRemote is the remote a push goes to: the configured default, else
// `origin` when the repository has one.
func pushRemote(runner GitCommandRunner, repository string) (string, PushBranchError) {
	configured, err := runGit(runner, repository, []string{"config", "--get", "remote.pushDefault"}, nil)
	if err != nil {
		return "", PushBranchErrorFailed{Err: err}
	}
	if configured.Status == 0 {
		name, err := trimOutput(configured.Stdout, "read the configured push remote")
		if err != nil {
			return "", PushBranchErrorFailed{Err: err}
		}
		if name != "" {
			return name, nil
		}
	}
	remotes, err := gitText(runner, repository, []string{"remote"})
	if err != nil {
		return "", PushBranchErrorFailed{Err: fmt.Errorf("list the repository remotes: %w", err)}
	}
	for _, remote := range gitLines(remotes) {
		if strings.TrimSpace(remote) == "origin" {
			return "origin", nil
		}
	}
	return "", PushBranchErrorNoRemote{}
}
