// Port of mj-core/src/local_git.rs.

// Controller-side support for repositories configured with `local` sources.

package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// GitStatusProblem is empty when Git read the checkout.
type GitStatusProblem string

const (
	GitStatusPlainFolder      GitStatusProblem = "plain_folder"
	GitStatusBareRepository   GitStatusProblem = "bare_repository"
	GitStatusDubiousOwnership GitStatusProblem = "dubious_ownership"
	GitStatusUnreadable       GitStatusProblem = "unreadable"
)

func (p GitStatusProblem) MessageIn(l l10n.Localizer) string {
	switch p {
	case "":
		return ""
	case GitStatusPlainFolder:
		return l.T("Not a Git checkout")
	default:
		if refusal, ok := p.checkoutRefusal(); ok {
			return refusal.MessageIn(l)
		}
		return l.T("Git could not read this checkout.")
	}
}

// SessionGitStatus is what a session's checkout looks like right now: the
// branch, how far it is from its upstream, and the files that differ from
// HEAD. Produced by the controller from the target's own `git`, consumed by
// the session rows and the changed-files overlay.
type SessionGitStatus struct {
	Checkout string `json:"checkout"`
	// The branch name, `detached HEAD`, or a short reason there is none.
	Branch  string           `json:"branch"`
	Problem GitStatusProblem `json:"problem,omitempty"`
	// Commits ahead of and behind the upstream, when there is one.
	Ahead   *uint32       `json:"ahead"`
	Behind  *uint32       `json:"behind"`
	Changed []ChangedFile `json:"changed"`
}

// MarshalJSON writes no changed files as `[]`, as serde writes an empty Vec.
func (s SessionGitStatus) MarshalJSON() ([]byte, error) {
	type wire SessionGitStatus
	value := wire(s)
	if value.Changed == nil {
		value.Changed = []ChangedFile{}
	}
	return SerdeJSON(value)
}

func (s *SessionGitStatus) UnmarshalJSON(data []byte) error {
	if err := requireFields(data, "checkout", "branch", "changed"); err != nil {
		return err
	}
	type wire SessionGitStatus
	return json.Unmarshal(data, (*wire)(s))
}

// RowText is the compact form a session row carries beside its target:
// `⎇ main ↑1 ↓2 ±4`. Empty when the checkout is not a repository.
func (s *SessionGitStatus) RowText() string { return s.RowTextWith(false) }

// RowTextWith is RowText with plain ASCII markers when `ascii` is set:
// `br main +1 -2 ~4`.
func (s *SessionGitStatus) RowTextWith(ascii bool) string {
	if s.Branch == "" || s.Problem != "" {
		return ""
	}
	branch, ahead, behind, changed := "⎇", "↑", "↓", "±"
	if ascii {
		branch, ahead, behind, changed = "br", "+", "-", "~"
	}
	text := branch + " " + s.Branch
	if s.Ahead != nil && *s.Ahead > 0 {
		text += fmt.Sprintf(" %s%d", ahead, *s.Ahead)
	}
	if s.Behind != nil && *s.Behind > 0 {
		text += fmt.Sprintf(" %s%d", behind, *s.Behind)
	}
	if len(s.Changed) > 0 {
		text += fmt.Sprintf(" %s%d", changed, len(s.Changed))
	}
	return text
}

// Totals is the lines added and removed across every changed file, from what
// git could count (binary files count nothing).
func (s *SessionGitStatus) Totals() (uint32, uint32) {
	var added, removed uint32
	for _, file := range s.Changed {
		if file.Added != nil {
			added += *file.Added
		}
		if file.Removed != nil {
			removed += *file.Removed
		}
	}
	return added, removed
}

// ChangedFile is one file that differs from HEAD, as `git status --porcelain`
// names it.
type ChangedFile struct {
	Path string `json:"path"`
	// The two-letter porcelain code: `M ` modified in the index, ` M` in the
	// worktree, `A ` added, `D ` deleted, `R ` renamed, `??` untracked.
	Status string `json:"status"`
	// Lines added and removed against HEAD; nil for a binary file or one git
	// did not count (an untracked file).
	Added   *uint32 `json:"added"`
	Removed *uint32 `json:"removed"`
}

func (c *ChangedFile) UnmarshalJSON(data []byte) error {
	if err := requireFields(data, "path", "status"); err != nil {
		return err
	}
	type wire ChangedFile
	return json.Unmarshal(data, (*wire)(c))
}

// Kind is one word for the change, for a list a person reads, in the
// interface's language.
func (c *ChangedFile) Kind() string {
	code := c.Status
	switch {
	case code == "??":
		return l10n.Tc("changed file", "new")
	case strings.HasPrefix(code, "A"):
		return l10n.Tc("changed file", "added")
	case strings.HasPrefix(code, "D") || strings.HasSuffix(code, "D"):
		return l10n.Tc("changed file", "deleted")
	case strings.HasPrefix(code, "R"):
		return l10n.Tc("changed file", "renamed")
	case strings.HasPrefix(code, "C"):
		return l10n.Tc("changed file", "copied")
	case strings.Contains(code, "U"):
		return l10n.Tc("changed file", "conflict")
	}
	return l10n.Tc("changed file", "modified")
}

// NumstatArgs and StatusArgs are the git arguments whose output
// ParseGitStatus reads. Both are `-z` so git prints names as they are, not
// C-quoted with octal escapes.
var NumstatArgs = [5]string{"--no-optional-locks", "diff", "--numstat", "-z", "HEAD"}
var StatusArgs = [6]string{
	"--no-optional-locks",
	"status",
	"--porcelain",
	"--branch",
	"-z",
	"--untracked-files=normal",
}

// ParseGitStatus builds a SessionGitStatus from the raw output of two git
// commands: `status --porcelain --branch -z` and `diff --numstat -z HEAD`.
// Pure, so the parsing has tests that need no repository.
func ParseGitStatus(checkout string, status string, numstat string) SessionGitStatus {
	header, porcelain, _ := strings.Cut(status, "\x00")
	branch, ahead, behind := parseBranchHeader(header)
	type counts struct{ added, removed *uint32 }
	optional := func(text string) *uint32 {
		if value, ok := parseUint32(text); ok {
			return &value
		}
		return nil
	}
	// Both listings are NUL-separated (`-z`), so git does not quote names.
	numstats := map[string]counts{}
	records := nonEmptyRecords(numstat)
	for i := 0; i < len(records); i++ {
		parts := strings.SplitN(records[i], "\t", 3)
		if len(parts) < 3 {
			continue
		}
		path := parts[2]
		// A rename has an empty path here, followed by the old and new names.
		if path == "" {
			i++ // the old name
			path = ""
			if i+1 < len(records) {
				i++
				path = records[i]
			} else {
				i = len(records)
			}
		}
		numstats[path] = counts{optional(parts[0]), optional(parts[1])}
	}
	changed := []ChangedFile{}
	records = nonEmptyRecords(porcelain)
	for i := 0; i < len(records); i++ {
		record := records[i]
		if len(record) < 4 || !isUTF8Boundary(record[3]) {
			continue
		}
		status := record[:2]
		// With `-z`, a rename or copy lists the new name, then the old one.
		if strings.ContainsAny(status, "RC") {
			i++
		}
		path := record[3:]
		count := numstats[path]
		changed = append(changed, ChangedFile{Path: path, Status: status, Added: count.added, Removed: count.removed})
	}
	return SessionGitStatus{
		Checkout: checkout,
		Branch:   branch,
		Ahead:    ahead,
		Behind:   behind,
		Changed:  changed,
	}
}

// parseBranchHeader reads the `## ` line of `git status --porcelain --branch`:
//
//	## main
//	## main...origin/main [ahead 1, behind 2]
//	## No commits yet on main
//	## HEAD (no branch)
//
// The counts are nil when there is no upstream, or its ref is gone. A ref name
// cannot contain a space, `[` or `..`, so the separators are unambiguous.
func parseBranchHeader(header string) (branch string, ahead, behind *uint32) {
	text := strings.TrimPrefix(header, "## ")
	if text == "HEAD (no branch)" {
		return "detached HEAD", nil, nil
	}
	// Older versions of git say "Initial commit on".
	for _, unborn := range []string{"No commits yet on ", "Initial commit on "} {
		text = strings.TrimPrefix(text, unborn)
	}
	refs, tracking, _ := strings.Cut(text, " [")
	branch, _, tracked := strings.Cut(refs, "...")
	if !tracked || tracking == "gone]" {
		return branch, nil, nil
	}
	ahead, behind = new(uint32), new(uint32)
	for _, part := range strings.Split(strings.TrimSuffix(tracking, "]"), ", ") {
		side, count, _ := strings.Cut(part, " ")
		value, _ := parseUint32(count)
		switch side {
		case "ahead":
			*ahead = value
		case "behind":
			*behind = value
		}
	}
	return branch, ahead, behind
}

// nonEmptyRecords is the NUL-separated records of a `-z` listing.
func nonEmptyRecords(text string) []string {
	var records []string
	for _, record := range strings.Split(text, "\x00") {
		if record != "" {
			records = append(records, record)
		}
	}
	return records
}

// parseUint32 is Rust's `str::parse::<u32>`.
func parseUint32(text string) (uint32, bool) {
	text = strings.TrimPrefix(text, "+")
	if text == "" || text[0] == '+' {
		return 0, false
	}
	value, err := strconv.ParseUint(text, 10, 32)
	if err != nil {
		return 0, false
	}
	return uint32(value), true
}

type DirtyLocalRepository struct {
	ID      string
	Path    string
	Summary string
}

func DirtyLocalRepositories(bundle *ProjectBundle) ([]DirtyLocalRepository, error) {
	var dirty []DirtyLocalRepository
	for _, repository := range bundle.Repositories {
		if repository.Local == nil {
			continue
		}
		path := *repository.Local
		summary, err := localStatus(path)
		if err != nil {
			return nil, fmt.Errorf("inspect local repository %s: %w", debugString(repository.ID), err)
		}
		if summary != nil {
			dirty = append(dirty, DirtyLocalRepository{ID: repository.ID, Path: path, Summary: *summary})
		}
	}
	return dirty, nil
}

// runGit runs `git args...` in `directory` on this machine, capturing its
// output as Rust's `Command::output` does.
func runGit(directory string, args ...string) (ProcessOutput, error) {
	command := exec.Command("git", append([]string{"-C", directory}, args...)...)
	return Capture(context.Background(), command)
}

// GitRepositoryAbsence is what a failed Git command says about the repository
// it looked for.
type GitRepositoryAbsence int

const (
	// GitRepositoryNotAbsent is every other result. A failure may then hide a
	// repository that Git could not read.
	GitRepositoryNotAbsent GitRepositoryAbsence = iota
	// GitRepositoryNone is a directory that is in no repository.
	GitRepositoryNone
	// GitRepositoryGone is a .git file that names a repository which is not
	// there, as in a linked worktree whose repository was deleted or is not
	// mounted. A command that reads submodules also reports one of theirs so.
	GitRepositoryGone
)

// ReadGitRepositoryAbsence is the one reader of the messages Git ends with
// when it finds no repository. The command must have run with LC_ALL=C,
// because Git translates them. Output alone cannot distinguish a skipped,
// unusable .git directory from no repository. For Git run on this computer
// use ReadLocalGitRepositoryAbsence.
func ReadGitRepositoryAbsence(status int, stderr []byte) GitRepositoryAbsence {
	if status != 128 {
		return GitRepositoryNotAbsent
	}
	// A remote shell may print lines of its own before Git's.
	for line := range bytes.Lines(stderr) {
		switch {
		// The first wording is Git's before 2.56, the second its later one.
		case bytes.HasPrefix(line, []byte("fatal: not a git repository: ")),
			bytes.HasPrefix(line, []byte("fatal: gitfile does not point to a valid repository: ")):
			return GitRepositoryGone
		case bytes.HasPrefix(line, []byte("fatal: not a git repository")):
			return GitRepositoryNone
		}
	}
	return GitRepositoryNotAbsent
}

// ReadGitStatusProblem classifies a failed checkout probe run with LC_ALL=C.
// Remote shells may print a banner before Git's diagnostic.
func ReadGitStatusProblem(status int, stderr []byte) GitStatusProblem {
	if ReadGitRepositoryAbsence(status, stderr) == GitRepositoryNone {
		return GitStatusPlainFolder
	}
	if status != 128 {
		return GitStatusUnreadable
	}
	for line := range bytes.Lines(stderr) {
		switch {
		// The second wording is Git's with safe.bareRepository=explicit.
		case bytes.HasPrefix(line, []byte("fatal: this operation must be run in a work tree")),
			bytes.HasPrefix(line, []byte("fatal: cannot use bare repository ")):
			return GitStatusBareRepository
		case bytes.HasPrefix(line, []byte("fatal: detected dubious ownership in repository")):
			return GitStatusDubiousOwnership
		}
	}
	return GitStatusUnreadable
}

// checkoutRefusal gives discovery and status the same path-free guidance.
// Discovery keeps Git's original diagnostic on the cause.
func (p GitStatusProblem) checkoutRefusal() (Refusal, bool) {
	switch p {
	case GitStatusBareRepository:
		return RefusalUnusablef("the directory is a bare Git repository or a Git directory, not a checkout; choose the directory of a checkout"), true
	case GitStatusDubiousOwnership:
		return RefusalUnusablef("Git will not use this repository because of who owns it (dubious ownership); choose a checkout you own, or add its repository to Git's safe.directory setting"), true
	default:
		return Refusal{}, false
	}
}

// UnusableGitDirectoryError names a .git entry Git skipped during discovery.
type UnusableGitDirectoryError struct{ Path string }

func (e *UnusableGitDirectoryError) Error() string {
	return fmt.Sprintf("Git cannot use %s: it may be empty, damaged, or unreadable by this user", e.Path)
}

// ReadLocalGitRepositoryAbsence is ReadGitRepositoryAbsence for a Git
// command that ran on this computer in directory. Git walks past a .git
// directory it cannot use (empty, a damaged HEAD, unreadable) and then says
// the directory is in no repository. So GitRepositoryNone holds only when the
// nearest .git entry at or above directory, within the file system Git
// searched, is missing or is a repository Git accepts; one it rejects is an
// UnusableGitDirectoryError.
//
// The file system may stop answering after Git did, so the search runs off
// the caller (#2356), and ending ctx ends the wait for it and for the Git
// command that checks an entry.
func ReadLocalGitRepositoryAbsence(ctx context.Context, directory string, status int, stderr []byte) (GitRepositoryAbsence, error) {
	if absence := ReadGitRepositoryAbsence(status, stderr); absence != GitRepositoryNone {
		return absence, nil
	}
	entry, err := readNearestGitEntry(ctx, directory, gitMountPoint(stderr))
	if err != nil {
		return GitRepositoryNotAbsent, err
	}
	if entry == "" {
		return GitRepositoryNone, nil
	}
	if err := ctx.Err(); err != nil {
		return GitRepositoryNotAbsent, err
	}
	// A valid entry can lie where Git did not look, such as a directory
	// reached through a symbolic link.
	probe, err := sessionKeepGit(ctx, filepath.Dir(entry), []string{"--git-dir=" + entry, "rev-parse", "--git-dir"}, "check repository")
	if err != nil {
		return GitRepositoryNotAbsent, err
	}
	if probe.Status.Success() {
		return GitRepositoryNone, nil
	}
	if ReadGitRepositoryAbsence(probe.Status.ExitCode(), probe.Stderr) == GitRepositoryGone {
		return GitRepositoryNotAbsent, &UnusableGitDirectoryError{Path: entry}
	}
	return GitRepositoryNotAbsent, fmt.Errorf("check %s: %s", entry, strings.TrimSpace(fromUTF8Lossy(probe.Stderr)))
}

// HasLocalGitEntry checks for a .git entry at or above directory
// when Git cannot run. The search respects Git's configured ceilings.
func HasLocalGitEntry(directory string, executor CommandExecutor) (found bool, err error) {
	ctx, finish := CommandExecutorContext(context.Background(), executor, "check for a local Git repository")
	defer finish(&err)
	entry, err := readNearestGitEntry(ctx, directory, "")
	return entry != "", err
}

func readNearestGitEntry(ctx context.Context, directory, mountPoint string) (string, error) {
	return FileReadOffRuntime(ctx, "look for a .git entry", func() (string, error) {
		return nearestGitEntry(directory, mountPoint)
	})
}

// gitMountPoint is the directory Git names when it stops at another file
// system: the first one it did not search. It is empty when Git names none.
func gitMountPoint(stderr []byte) string {
	for line := range bytes.Lines(stderr) {
		line = bytes.TrimRight(line, "\r\n")
		if rest, ok := bytes.CutPrefix(line, []byte("fatal: not a git repository (or any parent up to mount point ")); ok {
			if named, ok := bytes.CutSuffix(rest, []byte(")")); ok {
				return filepath.Clean(filepath.FromSlash(string(named)))
			}
		}
	}
	return ""
}

// nearestGitEntry is the nearest .git entry at or above directory that Git
// searched, or "" when there is none. It reads the file system only, and a
// test replaces it to hold the search.
var nearestGitEntry = func(directory, mountPoint string) (string, error) {
	dir, err := Canonicalize(directory)
	if err != nil {
		// Callers interpret a wrapped ErrNotExist as a missing Git executable.
		return "", fmt.Errorf("resolve %s: %v", directory, err)
	}
	ceilings := gitCeilingDirectories()
	for dir != mountPoint {
		entry := filepath.Join(dir, ".git")
		_, err := os.Lstat(entry)
		if err == nil {
			return entry, nil
		}
		if !PathAbsent(err) {
			return "", err
		}
		parent := filepath.Dir(dir)
		// Git checks the directory it starts in even when that is a ceiling,
		// and stops before each parent that is one.
		if parent == dir || slices.Contains(ceilings, parent) {
			return "", nil
		}
		dir = parent
	}
	return "", nil
}

// gitCeilingDirectories is GIT_CEILING_DIRECTORIES as Git on this computer
// reads it: absolute entries only, with symbolic links resolved in those
// before the first empty entry and the rest taken as written. An entry that
// cannot be resolved is dropped, as Git drops it.
func gitCeilingDirectories() []string {
	var ceilings []string
	resolve := true
	for _, entry := range filepath.SplitList(os.Getenv("GIT_CEILING_DIRECTORIES")) {
		switch {
		case entry == "":
			resolve = false
		case !filepath.IsAbs(entry):
		case !resolve:
			ceilings = append(ceilings, filepath.Clean(entry))
		default:
			if resolved, err := Canonicalize(entry); err == nil {
				ceilings = append(ceilings, resolved)
			}
		}
	}
	return ceilings
}

// fromUTF8Lossy is Rust's `String::from_utf8_lossy`.
func fromUTF8Lossy(bytes []byte) string {
	if utf8.Valid(bytes) {
		return string(bytes)
	}
	var text strings.Builder
	for len(bytes) > 0 {
		r, size := utf8.DecodeRune(bytes)
		if r == utf8.RuneError && size == 1 {
			text.WriteRune(utf8.RuneError)
		} else {
			text.Write(bytes[:size])
		}
		bytes = bytes[size:]
	}
	return text.String()
}

// decodeUTF8 is Rust's `String::from_utf8`, with the context Rust adds.
func decodeUTF8(bytes []byte, context string) (string, error) {
	if !utf8.Valid(bytes) {
		return "", fmt.Errorf("%s: invalid utf-8 sequence", context)
	}
	return string(bytes), nil
}

func CanonicalRepository(path string) (string, error) {
	cmd := exec.Command("git", "-C", path, "rev-parse", "--show-toplevel")
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	ctx := context.Background()
	output, err := Capture(ctx, cmd)
	if err != nil {
		return "", fmt.Errorf("start git in %s: %w", path, err)
	}
	if !output.Status.Success() {
		info, err := os.Stat(path)
		switch {
		case PathAbsent(err):
			return "", RepositoryUnavailableDirectory{Path: path}
		case err != nil:
			return "", fmt.Errorf("inspect %s after Git failed: %w", path, err)
		case !info.IsDir():
			return "", RepositoryUnavailableDirectory{Path: path}
		}
		absence, err := ReadLocalGitRepositoryAbsence(ctx, path, output.Status.ExitCode(), output.Stderr)
		if err != nil {
			return "", fmt.Errorf("inspect Git repository in %s: %w", path, err)
		}
		if absence == GitRepositoryNone {
			return "", RepositoryUnavailableNotRepository{Path: path}
		}
		return "", fmt.Errorf("%s is not a Git repository with a readable worktree: %s", path, strings.TrimSpace(fromUTF8Lossy(output.Stderr)))
	}
	root, err := decodeUTF8(output.Stdout, "decode Git repository root")
	if err != nil {
		return "", err
	}
	canonical, err := CanonicalGitOutputPath(GitOutputLine(root))
	if err != nil {
		return "", err
	}
	return MainWorktreeRoot(canonical)
}

// CanonicalGitOutputPath is a path on this machine that Git printed, in the
// one spelling local repository paths are stored and compared in: what
// canonicalization returns. Git for Windows prints `C:/Users/...`, which
// names the same directory as canonicalize's `\\?\C:\Users\...` but never
// compares equal.
func CanonicalGitOutputPath(path string) (string, error) {
	canonical, err := Canonicalize(path)
	if err != nil {
		return "", fmt.Errorf("canonicalize local repository path %s: %w", path, err)
	}
	return canonical, nil
}

// MainWorktreeRoot maps a repository top level to the top level of its main
// working tree.
//
// A linked worktree created by `git worktree add` reports its own top level,
// but Hel treats it as the same repository as the main working tree.
func MainWorktreeRoot(root string) (string, error) {
	directory, err := Canonicalize(root)
	if err != nil {
		return "", fmt.Errorf("resolve Git working directory %s: %w", root, err)
	}
	command := exec.Command("git", "-C", directory, "rev-parse", "--path-format=absolute", "--git-common-dir")
	output, err := RunWithInput(command, nil)
	if err != nil {
		return "", fmt.Errorf("start git in %s: %w", root, err)
	}
	if !output.Status.Success() {
		return "", fmt.Errorf("could not read the common Git directory for %s: %s", root, strings.TrimSpace(fromUTF8Lossy(output.Stderr)))
	}
	common, err := decodeUTF8(output.Stdout, "decode common Git directory")
	if err != nil {
		return "", err
	}
	common, err = ResolveGitPath(ThisMachineOS(), directory, common)
	if err != nil {
		return "", err
	}
	// Spelled like directory, so MainWorkingTree recognizes a main working
	// tree without asking Git again.
	canonicalCommon, err := Canonicalize(common)
	if err != nil {
		return "", fmt.Errorf("canonicalize common Git directory %s: %w", common, err)
	}
	main, err := MainWorkingTree(ThisMachineOS(), directory, canonicalCommon, func(directory string, args []string) (string, error) {
		command := exec.Command("git", append([]string{"-C", directory}, args...)...)
		output, err := RunWithInput(command, nil)
		if err != nil {
			return "", err
		}
		if !output.Status.Success() {
			return "", errors.New(strings.TrimSpace(fromUTF8Lossy(output.Stderr)))
		}
		return decodeUTF8(output.Stdout, "decode Git output")
	})
	if err != nil {
		return "", err
	}
	if main == directory {
		return root, nil
	}
	return main, nil
}

// IsCheckoutTop is whether directory on this computer is the top of a
// checkout, judged by its `.git` entry as a search for project files does.
// A `.git` file (a linked worktree or a submodule) marks a checkout even when
// its repository is bare, since Git ignores the common `core.bare` there. A
// `.git` directory marks one unless it holds a bare repository: `git clone
// --bare <url> .git` keeps worktrees side by side, and the directory around
// it is then an ordinary folder, like the one around a bare `app.git`. When
// Git cannot answer, the entry still marks a checkout, as an empty `.git`
// made to end such a search does. Ending ctx stops Git and returns ctx's
// error.
func IsCheckoutTop(ctx context.Context, directory string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	info, err := os.Stat(filepath.Join(directory, ".git"))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.IsDir() {
		return info.Mode().IsRegular(), nil
	}
	bare, err := gitDirectoryIsBare(directory, ".git", func(directory string, args []string) (string, error) {
		command := exec.Command("git", append([]string{"-C", directory}, args...)...)
		// The question is about this `.git` alone: an inherited work tree
		// or common directory would answer for another repository.
		command.Env = slices.DeleteFunc(os.Environ(), func(entry string) bool {
			name, _, _ := strings.Cut(entry, "=")
			return slices.Contains([]string{"GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR"}, strings.ToUpper(name))
		})
		output, err := Capture(ctx, command)
		if err != nil {
			return "", err
		}
		if !output.Status.Success() {
			return "", errors.New(strings.TrimSpace(fromUTF8Lossy(output.Stderr)))
		}
		return decodeUTF8(output.Stdout, "decode Git output")
	})
	if ctxErr := ctx.Err(); ctxErr != nil {
		return false, ctxErr
	}
	if err != nil {
		slog.Debug("Keeping a .git directory as a checkout marker", "directory", directory, "error", err)
		return true, nil
	}
	return !bare, nil
}

// MainWorkingTree is the top level of the main working tree of the repository
// checked out at checkoutRoot, whose common Git directory is common. Both are
// spelled as Git printed them on the machine that holds the repository.
//
// A repository with a main working tree keeps its Git directory in `.git` at
// that tree's top level, so a linked worktree stands for the parent of a
// common directory named `.git`, as the machine (of operating system os) reads
// both paths. A bare repository has no main working tree,
// whatever its directory is called (`git clone --bare <url> .git` is a common
// layout for keeping worktrees side by side), so each of its worktrees stands
// for itself, as with a bare `app.git`. Any other common directory, such as a
// submodule's, leaves checkoutRoot as it is.
//
// git runs Git with args in directory on that machine and returns its
// standard output; it is called only for a linked worktree of a `.git`
// directory, with that worktree as directory.
func MainWorkingTree(os SshHostOs, checkoutRoot string, common string, git func(directory string, args []string) (string, error)) (string, error) {
	if name, ok := ProjectFileNameForSSH(os, common); !ok || name != ".git" {
		return checkoutRoot, nil
	}
	parent, ok := ProjectParentForSSH(os, common)
	if !ok || parent == checkoutRoot {
		return checkoutRoot, nil
	}
	bare, err := gitDirectoryIsBare(checkoutRoot, common, git)
	if err != nil {
		return "", err
	}
	if bare {
		return checkoutRoot, nil
	}
	return parent, nil
}

// gitDirectoryIsBare asks Git whether the repository at gitDir (relative to directory) is bare.
func gitDirectoryIsBare(directory, gitDir string, git func(directory string, args []string) (string, error)) (bool, error) {
	// The repository is named explicitly: inside a linked worktree Git
	// reports that worktree, `core.bare` may sit in the main
	// `config.worktree`, which a linked worktree does not read, and
	// `safe.bareRepository=explicit` refuses to discover a repository from
	// inside its Git directory.
	output, err := git(directory, []string{"--git-dir=" + gitDir, "rev-parse", "--is-bare-repository"})
	if err != nil {
		return false, fmt.Errorf("check whether the repository at %s is bare: %w", gitDir, err)
	}
	switch strings.TrimSpace(output) {
	case "true":
		return true, nil
	case "false":
		return false, nil
	}
	return false, fmt.Errorf("Git did not say whether the repository at %s is bare: %s", gitDir, debugString(output))
}

// RelativeGitURL reports whether Git resolves url from the checkout.
// A leading tilde uses a home directory. A colon before the first slash
// names a transport or an scp-style remote.
func RelativeGitURL(os SshHostOs, url string) bool {
	if url == "" || strings.HasPrefix(url, "~") || IsAbsoluteForSSH(os, url) {
		return false
	}
	return gitPathSpelling(url)
}

// HomeRelativeGitURL distinguishes a local tilde path from an scp-style
// remote such as ~host:repo.
func HomeRelativeGitURL(url string) bool {
	return strings.HasPrefix(url, "~") && gitPathSpelling(url)
}

func gitPathSpelling(url string) bool {
	first, _, _ := strings.Cut(url, "/")
	return !strings.Contains(first, ":")
}

// AnchorGitURL moves a Git configuration value out of its owning repository.
// Keep symlink/.. traversal and trailing separators exactly as written:
// Git concatenates rewrite bases and suffixes without inserting a slash.
func AnchorGitURL(os SshHostOs, repository, url string) string {
	if !RelativeGitURL(os, url) {
		return url
	}
	return PathPushForSSH(os, repository, url)
}

// RemoteURLs holds the active URLs in configuration order, before Git's rewrites.
type RemoteURLs []string

// FetchURL is the first active URL. In the absence of explicit push URLs,
// Git can push to every URL in the list.
func (urls RemoteURLs) FetchURL() *string {
	if len(urls) == 0 {
		return nil
	}
	return &urls[0]
}

func RemoteURLArgs(remote string) []string {
	return []string{"config", "--null", "--get-all", "remote." + remote + ".url"}
}

func LocalOriginPushURLArgs() []string {
	return []string{"config", "--local", "--null", "--get-all", "remote.origin.pushurl"}
}

// activeRemoteURLs selects the values after the last empty entry, which
// resets Git's URL list since Git 2.46.
func activeRemoteURLs(stdout []byte) RemoteURLs {
	var urls RemoteURLs
	for url := range strings.SplitSeq(strings.TrimSuffix(string(stdout), "\x00"), "\x00") {
		if url == "" {
			urls = nil
		} else {
			urls = append(urls, url)
		}
	}
	return urls
}

// ParseRemoteURLs reads either URL list from git config --null --get-all.
func ParseRemoteURLs(output *CommandOutput) (RemoteURLs, error) {
	if output.Status == 1 { // No values configured.
		return nil, nil
	}
	if output.Status != 0 {
		return nil, fmt.Errorf("read remote URLs failed with status %d", output.Status)
	}
	urls := activeRemoteURLs(output.Stdout)
	for _, url := range urls {
		if !utf8.ValidString(url) {
			return nil, errors.New("remote URL was not UTF-8")
		}
	}
	return urls, nil
}

// SymbolicHeadArgs asks for the full ref. With a tag named topic, --short
// can call branch topic "heads/topic", itself a possible branch name.
func SymbolicHeadArgs() []string {
	return []string{"symbolic-ref", "--quiet", "HEAD"}
}

// LocalBranchName returns the exact branch name of a full symbolic HEAD,
// or nil for a detached HEAD or a ref outside refs/heads/.
func LocalBranchName(ref string) *string {
	name, ok := strings.CutPrefix(ref, "refs/heads/")
	if !ok || name == "" {
		return nil
	}
	return &name
}

// GitOutputLine is the one value, such as a path, that Git printed in
// output: output without the line feed Git puts after it. Everything before
// that line feed belongs to the value, since a file name can hold line
// breaks and end in spaces, a carriage return or another line break
// (#3277, #3297). Git for Windows writes its standard output in binary mode,
// so it ends the value with a line feed alone too. `rev-parse` has no option
// that separates several paths without ambiguity, so ask for one path per
// call.
func GitOutputLine(output string) string {
	return strings.TrimSuffix(output, "\n")
}

// ResolveGitPath validates and normalizes a Git path or a relative Git
// configuration path against its working directory, as the machine running
// Git (of operating system os) reads paths. A Windows machine's Git prints a
// drive path as `C:/x` and a network path as `//server/share/x`; an absolute
// value is kept as Git printed it.
func ResolveGitPath(os SshHostOs, directory string, output string) (string, error) {
	if !IsAbsoluteForSSH(os, directory) {
		return "", errors.New("Git working directory must be absolute")
	}
	value := GitOutputLine(output)
	if value == "" || strings.HasPrefix(value, "--") {
		return "", fmt.Errorf("Git returned an invalid path: %s", debugString(output))
	}
	if IsAbsoluteForSSH(os, value) {
		return value, nil
	}
	// Git separates its output with `/`. Parsed on its own rather than joined
	// as text: inside a verbatim `\\?\` directory `/` is a file name
	// character.
	windows := os.IsWindows()
	valueComponents := pathComponentsForOS(value, windows)
	hasRoot := false
	for _, component := range valueComponents {
		if component.kind == pathComponentRootDir {
			hasRoot = true
		}
	}
	var all []pathComponent
	if !hasRoot {
		all = append(all, pathComponentsForOS(directory, windows)...)
	}
	all = append(all, valueComponents...)
	var common []pathComponent
	for _, component := range all {
		switch component.kind {
		case pathComponentCurDir:
		case pathComponentParentDir:
			// PathBuf::pop removes a last name and fails at a root or prefix.
			if len(common) == 0 || common[len(common)-1].kind != pathComponentNormal {
				return "", errors.New("Git path escapes its filesystem root")
			}
			common = common[:len(common)-1]
		default:
			common = append(common, component)
		}
	}
	path := ""
	for _, component := range common {
		path = rustPathPushForOS(path, component.text, windows)
	}
	if !IsAbsoluteForSSH(os, path) {
		return "", errors.New("Git path must be absolute")
	}
	return TextForSSH(os, path), nil
}

func localStatus(path string) (*string, error) {
	root, err := CanonicalRepository(path)
	if err != nil {
		return nil, err
	}
	head, err := runGit(root, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return nil, fmt.Errorf("read HEAD in %s: %w", root, err)
	}
	if !head.Status.Success() {
		return nil, fmt.Errorf("local repository %s has no commit at HEAD", root)
	}
	output, err := runGit(root, "status", "--porcelain=v1", "--untracked-files=normal")
	if err != nil {
		return nil, fmt.Errorf("read Git status in %s: %w", root, err)
	}
	if !output.Status.Success() {
		return nil, fmt.Errorf("git status failed in %s: %s", root, strings.TrimSpace(fromUTF8Lossy(output.Stderr)))
	}
	status, err := decodeUTF8(output.Stdout, "decode Git status")
	if err != nil {
		return nil, err
	}
	lines := rustLines(status)
	if len(lines) == 0 {
		return nil, nil
	}
	summary := lines[0]
	if remaining := len(lines) - 1; remaining > 0 {
		summary = fmt.Sprintf("%s (and %d more)", lines[0], remaining)
	}
	return &summary, nil
}

// initialIdentityRemote is the remote that identifies the project at path
// unless its default branch fetches from another one: the only remote, or
// origin among several. Its URL is nil when the repository has no remote or
// that remote is not on the network. Several remotes without an origin are
// refused as ambiguous. remotes is every remote's name.
func initialIdentityRemote(path string, executor CommandExecutor) (remotes []string, initial string, url *string, err error) {
	remotes, err = localRemoteNames(path, executor, "list project remotes")
	if err != nil || len(remotes) == 0 {
		return nil, "", nil, err
	}
	initial, err = defaultFetchRemote(remotes)
	if err != nil {
		return nil, "", nil, err
	}
	initialURL, err := remoteURL(path, initial, false, executor)
	if err != nil {
		return nil, "", nil, err
	}
	// A filesystem remote cannot identify a network-backed project.
	if ValidateNetworkURL(initialURL) != nil {
		return remotes, initial, nil, nil
	}
	return remotes, initial, &initialURL, nil
}

type identityProbeExecutor struct {
	CancellableProcessExecutor
	timeout time.Duration
}

// WithIdentityProbeTimeout bounds only the network fallback in IdentityFetchURL.
// Use an untimed executor or pause its deadline first. Each probe gets a fresh
// deadline in place of any operation deadline and keeps the caller's cancellation.
func (e CancellableProcessExecutor) WithIdentityProbeTimeout(timeout time.Duration) CommandExecutor {
	return identityProbeExecutor{CancellableProcessExecutor: e, timeout: timeout}
}

func (e identityProbeExecutor) Execute(command *CommandSpec) (CommandOutput, error) {
	if command.identityProbe {
		return e.WithDeadline(e.timeout).Execute(command)
	}
	return e.CancellableProcessExecutor.Execute(command)
}

// IdentityFetchURL: the default branch's fetch remote identifies the
// project. Feature-branch tracking and push destinations describe execution,
// not repository identity.
func IdentityFetchURL(path string, executor CommandExecutor) (*string, error) {
	remotes, initial, found, err := initialIdentityRemote(path, executor)
	if err != nil || found == nil {
		return nil, err
	}
	initialURL := *found
	trackingCommand := gitCommand(path, []string{"config", "--null", "--get-regexp", `^branch\..*\.remote$`}).
		WithPurpose("read project branch remotes")
	tracking, err := executor.Execute(&trackingCommand)
	if err != nil {
		return nil, err
	}
	if tracking.Status != 0 && tracking.Status != 1 {
		return nil, fmt.Errorf("could not read project branch remotes (status %d)", tracking.Status)
	}
	trackingText, err := decodeUTF8(tracking.Stdout, "decode project branch remotes")
	if err != nil {
		return nil, err
	}
	// Avoid a network probe when every possible branch selects the same
	// remote. This also makes ordinary directory discovery work offline.
	// Each entry is `key\nvalue\0`, and the value is the remote name as
	// set, so a name holding Unicode whitespace is compared whole.
	divergent := false
	for _, entry := range strings.Split(strings.TrimSuffix(trackingText, "\x00"), "\x00") {
		if _, value, ok := strings.Cut(entry, "\n"); ok && value != initial {
			divergent = true
			break
		}
	}
	if !divergent {
		return &initialURL, nil
	}
	reference := fmt.Sprintf("refs/remotes/%s/HEAD", initial)
	headCommand := gitCommand(path, []string{"symbolic-ref", "--quiet", reference}).
		WithPurpose("read cached project default branch")
	head, err := executor.Execute(&headCommand)
	if err != nil {
		return nil, err
	}
	var defaultBranch string
	switch head.Status {
	case 0:
		text, err := decodeUTF8(head.Stdout, "decode project default branch")
		if err != nil {
			return nil, err
		}
		specs, err := fetchRefspecsByRemote(path, executor)
		if err != nil {
			return nil, err
		}
		if cached, ok := CachedRemoteHead(specs[initial], initial, GitOutputLine(text)); ok {
			defaultBranch = cached
		}
	case 1:
	default:
		return nil, fmt.Errorf("could not read project default branch (status %d)", head.Status)
	}
	// The remote answers when the cache does not show its default branch.
	if defaultBranch == "" {
		branch, err := probeDefaultBranch(path, initial, initialURL, executor, true)
		if err != nil {
			return nil, err
		}
		defaultBranch = branch
	}
	setting := fmt.Sprintf("branch.%s.remote", defaultBranch)
	configured, err := configuredRemoteName(path, setting, executor)
	if err != nil {
		return nil, err
	}
	remote := initial
	if configured != nil {
		remote = *configured
	}
	if !containsString(remotes, remote) {
		return nil, missingRemote(setting, remote)
	}
	url, err := remoteURL(path, remote, false, executor)
	if err != nil {
		return nil, err
	}
	if err := ValidateNetworkURL(url); err != nil {
		return nil, nonNetworkFetchURL(remote, url, err)
	}
	return &url, nil
}

func containsString(values []string, value string) bool {
	for _, candidate := range values {
		if candidate == value {
			return true
		}
	}
	return false
}

// LocalRemoteRepair is a concrete, read-only proposal. Applying it requires a
// separate user action.
type LocalRemoteRepair struct {
	Path              string   `json:"path"`
	Branch            string   `json:"branch"`
	MissingRemote     string   `json:"missing_remote"`
	ReplacementRemote string   `json:"replacement_remote"`
	FetchURL          string   `json:"fetch_url"`
	PushURLs          []string `json:"push_urls"`
}

// MarshalJSON writes no push URLs as `[]`, as serde writes an empty Vec.
func (r LocalRemoteRepair) MarshalJSON() ([]byte, error) {
	type wire LocalRemoteRepair
	value := wire(r)
	value.PushURLs = nonNilStrings(value.PushURLs)
	return SerdeJSON(value)
}

func (r *LocalRemoteRepair) UnmarshalJSON(data []byte) error {
	if err := requireFields(data, "path", "branch", "missing_remote", "replacement_remote", "fetch_url", "push_urls"); err != nil {
		return err
	}
	type wire LocalRemoteRepair
	return unmarshalDenyUnknown(data, (*wire)(r))
}

func (r LocalRemoteRepair) Error() string {
	return fmt.Sprintf(
		"%s: branch %s tracks missing remote %s. Repair tracking to %s? Fetch: %s; push: %s",
		r.Path, debugString(r.Branch), debugString(r.MissingRemote), debugString(r.ReplacementRemote), r.FetchURL, strings.Join(r.PushURLs, ", "),
	)
}

// Equal is the Rust derived PartialEq.
func (r LocalRemoteRepair) Equal(other LocalRemoteRepair) bool {
	if comparePaths(r.Path, other.Path) != 0 || r.Branch != other.Branch || r.MissingRemote != other.MissingRemote ||
		r.ReplacementRemote != other.ReplacementRemote || r.FetchURL != other.FetchURL ||
		len(r.PushURLs) != len(other.PushURLs) {
		return false
	}
	for i := range r.PushURLs {
		if r.PushURLs[i] != other.PushURLs[i] {
			return false
		}
	}
	return true
}

// ResolveBundleRepositories reads the network source of every repository in
// the bundle, each local checkout once, without changing host Git
// configuration. When a checkout's tracking can be repaired it returns every
// proposal and no sources; otherwise the sources are in bundle order. Every
// other error names its repository.
func ResolveBundleRepositories(bundle *ProjectBundle, executor CommandExecutor) ([]ResolvedGitSource, []LocalRemoteRepair, error) {
	sources := make([]ResolvedGitSource, 0, len(bundle.Repositories))
	var repairs []LocalRemoteRepair
	for i := range bundle.Repositories {
		repository := &bundle.Repositories[i]
		source, err := resolveRepository(repository, executor)
		var repair LocalRemoteRepair
		switch {
		case err == nil:
			sources = append(sources, source)
		case errors.As(err, &repair):
			repairs = append(repairs, repair)
		case repository.Github != nil && repository.Local == nil && repository.GitRef == nil:
			// Only ExpandGithubSource's errors do not name the repository.
			return nil, nil, fmt.Errorf("repository %s: %w", debugString(repository.ID), err)
		default:
			return nil, nil, err
		}
	}
	if len(repairs) != 0 {
		return nil, repairs, nil
	}
	return sources, nil, nil
}

// localCheckoutSource reads the network source of a bundle's local checkout.
// A checkout that is missing, moved or not a directory, or not a repository,
// is the person's to fix, and so is every refusal ResolveLocalRepository
// returns; a repair proposal is returned as it is. A filesystem or Git
// failure, cancellation included, is not the person's and stays unmarked.
// Every error but a repair proposal names the repository.
func localCheckoutSource(repository *ProjectRepository, executor CommandExecutor) (ResolvedGitSource, error) {
	// A cancelled request must not read a checkout it can no longer find
	// as the person's missing directory.
	if executor.CancellationRequested() {
		return ResolvedGitSource{}, OperationCancelled("repository check cancelled")
	}
	path := *repository.Local
	info, err := os.Stat(path)
	if err != nil && !PathAbsent(err) {
		return ResolvedGitSource{}, fmt.Errorf("repository %s: %w", debugString(repository.ID), err)
	}
	if err != nil || !info.IsDir() {
		return ResolvedGitSource{}, RefusalPreconditionf(
			"Project %s: the directory %s does not exist.", debugString(repository.ID), path,
		)
	}
	source, err := ResolveLocalRepository(path, executor)
	var repair LocalRemoteRepair
	var absent RepositoryUnavailableNotRepository
	switch {
	case err == nil, errors.As(err, &repair):
		return source, err
	case errors.As(err, &absent):
		return ResolvedGitSource{}, RefusalPreconditionf(
			"Project %s is not a Git repository. Restore the checkout or choose another directory.", debugString(repository.ID),
		).Wrap(err)
	}
	return ResolvedGitSource{}, fmt.Errorf("repository %s: %w", debugString(repository.ID), err)
}

// ApplyRepositoryRemoteRepairs applies only reviewed proposals belonging to
// this bundle, after rechecking their branch, stale setting, and destination
// against the current checkout.
func ApplyRepositoryRemoteRepairs(bundle *ProjectBundle, repairs []LocalRemoteRepair, executor CommandExecutor) error {
	for _, repair := range repairs {
		var selected *ProjectRepository
		for _, repository := range bundle.Repositories {
			if repository.Local != nil && comparePaths(*repository.Local, repair.Path) == 0 {
				selected = &repository
				break
			}
		}
		if selected == nil {
			return RefusalUnusablef("remote repair repository is not part of the selected bundle")
		}
		// A recheck that could not run is not a changed configuration.
		_, err := localCheckoutSource(selected, executor)
		var current LocalRemoteRepair
		if err != nil && !errors.As(err, &current) {
			return err
		}
		if err == nil || !current.Equal(repair) {
			return RefusalPreconditionf("repository configuration changed; check the repository again before repairing tracking")
		}
		if _, err := gitOutput(repair.Path, []string{
			"config",
			"--local",
			"--replace-all",
			fmt.Sprintf("branch.%s.remote", repair.Branch),
			repair.ReplacementRemote,
		}, executor, "repair branch remote tracking"); err != nil {
			return err
		}
	}
	return nil
}

// noNetworkRemote is what the caller of a new session or resume is told when
// the project's repository has no remote the target can clone from. It names
// no path or host, so it may travel to any client.
const noNetworkRemote = "the project's Git repository has no remote; SSH and container targets clone the project from a network remote. Add one, for example `git remote add origin https://github.com/owner/repository.git`"

// DiscoverProjectSource reads the fetch URL for a project discovered from a
// checkout. Ordinary local-backed projects keep their independent branch and
// push routing. stripped reports that credentials were removed from the URL.
// A checkout whose remotes name no network repository is refused; a failure
// to read them is not.
func DiscoverProjectSource(path string, executor CommandExecutor) (source string, stripped bool, err error) {
	remote := "origin"
	url, originErr := remoteURL(path, remote, false, executor)
	if originErr != nil {
		remotes, err := localRemoteNames(path, executor, "list Git remotes")
		if err != nil {
			return "", false, err
		}
		switch {
		case len(remotes) == 0:
			return "", false, RefusalUnusablef(noNetworkRemote)
		case containsString(remotes, "origin"):
			return "", false, originErr
		case len(remotes) == 1:
			remote = remotes[0]
			url, err = remoteURL(path, remote, false, executor)
			if err != nil {
				return "", false, err
			}
		default:
			return "", false, RefusalUnusablef("the repository has multiple Git remotes and none is named origin; name one origin or select the project by its URL")
		}
	}
	accepted, stripped, err := ProjectSource(url, ShorthandRejected)
	if err != nil {
		return "", false, nonNetworkFetchURL(remote, url, err)
	}
	return accepted, stripped, nil
}

// DiscoverCheckoutSource is DiscoverProjectSource for a directory on this
// computer that must be a checkout. The directory is read the way a bundle's
// local source is, so a missing directory, a folder that is not a repository,
// and one Git refuses for a reason the caller can fix keep their types.
func DiscoverCheckoutSource(path string, executor CommandExecutor) (source string, stripped bool, err error) {
	roots, err := resolveDirectoryRoots(path, nil, executor)
	if err != nil {
		return "", false, err
	}
	return DiscoverProjectSource(roots.checkoutRoot, executor)
}

// nonNetworkFetchURL refuses a remote whose fetch URL is not a network URL.
// It names the settings Git takes the URL from, never the URL.
func nonNetworkFetchURL(remote, url string, err error) error {
	detail := fmt.Errorf("fetch URL %s for Git remote %s: %w", DisplayURL(url), debugString(remote), err)
	return RefusalUnusablef("The URL of Git remote %s is not a network URL (https://, ssh://, git:// or user@host:path). Git fetches from the first value of remote.%s.url, which a url.<base>.insteadOf rule can rewrite. `git remote -v` shows the URLs Git uses, and `git config --show-origin --get-regexp url` lists these settings and the file that sets each one. Change the one that gives this URL.", remote, remote).Wrap(detail)
}

func defaultFetchRemote(remotes []string) (string, error) {
	switch {
	case len(remotes) == 0:
		return "", RefusalUnusablef(noNetworkRemote)
	case len(remotes) == 1:
		return remotes[0], nil
	case containsString(remotes, "origin"):
		return "origin", nil
	}
	return "", RefusalUnusablef("The repository has multiple Git remotes. Name one origin or set branch.<name>.remote to an existing remote.")
}

// ResolveLocalRepository resolves the fetch and push endpoints Git would use
// for a host checkout.
//
// Git rewrites URLs while answering `remote get-url`. The resolver strips
// embedded credentials from those endpoints before returning them
// for the target checkout. The local checkout may be dirty or have commits
// that are not published; neither affects endpoint selection. The result
// names the checkout and the remote it read the fetch URL from.
func ResolveLocalRepository(path string, executor CommandExecutor) (ResolvedGitSource, error) {
	branchText, err := gitText(path, []string{"branch", "--show-current"}, executor, "read current branch")
	if err != nil {
		return ResolvedGitSource{}, err
	}
	branch := GitOutputLine(branchText)
	remotes, err := localRemoteNames(path, executor, "list Git remotes")
	if err != nil {
		return ResolvedGitSource{}, err
	}
	var tracked *string
	fetchSetting := "branch." + branch + ".remote"
	if branch != "" {
		tracked, err = configuredRemoteName(path, fetchSetting, executor)
		if err != nil {
			return ResolvedGitSource{}, err
		}
	}

	var fetchRemote string
	if tracked != nil && containsString(remotes, *tracked) {
		fetchRemote = *tracked
	} else {
		fetchRemote, err = defaultFetchRemote(remotes)
		if err != nil {
			if tracked != nil {
				return ResolvedGitSource{}, missingRemote(fetchSetting, *tracked)
			}
			return ResolvedGitSource{}, err
		}
	}

	var pushSetting string
	var configured *string
	if branch != "" {
		pushSetting = "branch." + branch + ".pushRemote"
		configured, err = configuredRemoteName(path, pushSetting, executor)
		if err != nil {
			return ResolvedGitSource{}, err
		}
	}
	if configured == nil {
		pushSetting = "remote.pushDefault"
		configured, err = configuredRemoteName(path, pushSetting, executor)
		if err != nil {
			return ResolvedGitSource{}, err
		}
	}
	pushRemote := fetchRemote
	if configured != nil {
		pushRemote = *configured
		if !containsString(remotes, pushRemote) {
			return ResolvedGitSource{}, missingRemote(pushSetting, pushRemote)
		}
	}

	// A repair uses the same branch, remote list and push policy we just read.
	source, err := remoteNetworkSource(path, fetchRemote, pushRemote, executor)
	if err != nil || tracked == nil || *tracked == fetchRemote {
		return source, err
	}
	return ResolvedGitSource{}, LocalRemoteRepair{
		Path:              path,
		Branch:            branch,
		MissingRemote:     *tracked,
		ReplacementRemote: fetchRemote,
		FetchURL:          DisplayNetworkURL(source.Network.FetchURL),
		PushURLs:          DisplayNetworkURLs(source.Network.PushURLs),
	}
}

// ResolveRepositoryOrigin reads the fetch and push URLs of the origin remote
// of the repository at path, as Git resolves them now. The current branch's
// remote and push settings do not apply.
func ResolveRepositoryOrigin(path string, executor CommandExecutor) (NetworkGitSource, error) {
	remotes, err := localRemoteNames(path, executor, "list Git remotes")
	if err != nil {
		return NetworkGitSource{}, err
	}
	switch {
	case len(remotes) == 0:
		return NetworkGitSource{}, RefusalUnusablef(noNetworkRemote)
	case !containsString(remotes, "origin"):
		return NetworkGitSource{}, RefusalUnusablef("The project's Git repository has no remote named origin, and a managed checkout takes its network remote from origin. Rename the remote to clone from, for example `git remote rename <name> origin`.")
	}
	source, err := remoteNetworkSource(path, "origin", "origin", executor)
	return source.Network, err
}

// remoteNetworkSource reads the fetch URL of fetchRemote and the push URLs of
// pushRemote, and refuses any that a target cannot reach over the network.
// The result names the checkout and fetchRemote.
func remoteNetworkSource(path, fetchRemote, pushRemote string, executor CommandExecutor) (ResolvedGitSource, error) {
	fetchURL, err := remoteURL(path, fetchRemote, false, executor)
	if err != nil {
		return ResolvedGitSource{}, err
	}
	pushURLs, err := remoteURLs(path, pushRemote, true, executor)
	if err != nil {
		return ResolvedGitSource{}, err
	}
	// The refusals name the settings Git takes the URL from and how to find
	// where each is set, and never the URL, which can name a private path or
	// host. Only Git knows which setting or rewrite rule produced a URL, so
	// they identify a push URL by its place in Git's own list. Their commands
	// hold no remote name, so they need no shell quoting.
	if err := ValidateNetworkURL(fetchURL); err != nil {
		return ResolvedGitSource{}, nonNetworkFetchURL(fetchRemote, fetchURL, err)
	}
	for index, pushURL := range pushURLs {
		if err := ValidateNetworkURL(pushURL); err != nil {
			detail := fmt.Errorf("push URL %s for Git remote %s: %w", DisplayURL(pushURL), debugString(pushRemote), err)
			if len(pushURLs) == 1 {
				return ResolvedGitSource{}, RefusalUnusablef("The push URL of Git remote %s is not a network URL. Git takes push URLs from remote.%s.pushurl, or from remote.%s.url when there are none, and url.<base>.insteadOf and url.<base>.pushInsteadOf rules can rewrite them. `git remote -v` shows the URLs Git uses, and `git config --show-origin --get-regexp url` lists these settings and the file that sets each one. Change the one that gives this URL, or choose another push remote.", pushRemote, pushRemote, pushRemote).Wrap(detail)
			}
			return ResolvedGitSource{}, RefusalUnusablef("Push URL %d of the %d push URLs of Git remote %s is not a network URL. Git takes push URLs from remote.%s.pushurl, or from remote.%s.url when there are none, and url.<base>.insteadOf and url.<base>.pushInsteadOf rules can rewrite them. `git remote -v` shows the URLs Git uses, and `git config --show-origin --get-regexp url` lists these settings and the file that sets each one. Change the one that gives this URL and keep the others, or choose another push remote.", index+1, len(pushURLs), pushRemote, pushRemote, pushRemote).Wrap(detail)
		}
	}
	source := resolvedNetworkSource(fetchURL, pushURLs)
	source.Checkout, source.Remote = path, fetchRemote
	return source, nil
}

func gitCommand(path string, args []string) CommandSpec {
	command := NewCommandSpec("git", append([]string{"-C", path}, args...))
	UnattendedGitEnvironment(&command)
	command.Env["LC_ALL"] = "C"
	return command
}

// GitRefLockWaitConfig is how many milliseconds Git waits for the lock of a
// reftable ref store, which every write to a repository's shared refs takes,
// whichever ref or linked worktree it is for. Git's own 100 ms is too short:
// one `fetch --prune` of 50,000 refs held the lock for 288 ms on a local NVMe
// disk (Git 2.51), and a session that starts meanwhile can fail (#2495).
//
// 10 seconds covers such holders on slower disks too. It still ends well
// before the 3-minute limit of a launch's preparation step, so that Git's own
// error is reported when a killed Git left its lock file behind. Git's value
// for no limit, -1, would wait for such a file forever where the caller passes
// no Context. Git before 2.47 ignores the setting.
//
// Git that Mjolnir runs in a repository other processes also write takes it
// with `-c`: checkpoint.SystemGit, and the commands that manage worktrees in
// the user's repository, on this machine or over SSH (#2529).
const GitRefLockWaitConfig = "reftable.lockTimeout=10000"

// UnattendedGitEnvironment is the environment for a local Git command that
// no one is present to answer: fail instead of prompting for credentials or
// host keys, and never fetch missing objects behind the caller's back. A
// command that may reach a remote also needs UnattendedNetworkGit, which
// picks its SSH command.
//
// SSH asks about an unknown host key or a key's passphrase itself, which
// GIT_TERMINAL_PROMPT does not reach, and so does any SSH a command starts,
// such as the one a jump host needs, whatever SSH command Git chose. So the
// refusal is in the environment rather than in a command's options: with
// SSH_ASKPASS_REQUIRE=force, OpenSSH 8.4 and later ask a program that fails
// in place of the terminal or a window, and the command runs with no
// controlling terminal, where older OpenSSH asks that program or nothing.
// An operator or a caller that set SSH_ASKPASS_REQUIRE chose how SSH asks,
// and keeps it.
func UnattendedGitEnvironment(command *CommandSpec) {
	unattendedGitEnvironment(command, true)
}

// UnattendedRemoteGitEnvironment applies the prompt guard on another host
// without inheriting the controller's askpass settings.
func UnattendedRemoteGitEnvironment(command *CommandSpec) {
	unattendedGitEnvironment(command, false)
}

// unattendedGitEnvironment is UnattendedGitEnvironment. With
// inheritOperatorAskpass false, Git runs on another machine, which does not
// inherit this process's SSH_ASKPASS_REQUIRE, so only the command's own
// setting keeps the refusal out.
func unattendedGitEnvironment(command *CommandSpec, inheritOperatorAskpass bool) {
	if command.Env == nil {
		command.Env = map[string]string{}
	}
	SetEnvironmentForTarget(command.Env, "GIT_TERMINAL_PROMPT", "0", ThisMachineOS())
	SetEnvironmentForTarget(command.Env, "GCM_INTERACTIVE", "never", ThisMachineOS())
	SetEnvironmentForTarget(command.Env, "GIT_NO_LAZY_FETCH", "1", ThisMachineOS())
	operator := false
	if inheritOperatorAskpass && !command.ClearEnv {
		_, operator = os.LookupEnv("SSH_ASKPASS_REQUIRE")
	}
	if _, caller := LookupEnvironmentForTarget(command.Env, "SSH_ASKPASS_REQUIRE", ThisMachineOS()); !operator && !caller {
		SetEnvironmentForTarget(command.Env, "SSH_ASKPASS_REQUIRE", "force", ThisMachineOS())
		// Found on PATH like any askpass program. Where it is missing, SSH
		// fails to start it, which refuses the question all the same.
		SetEnvironmentForTarget(command.Env, "SSH_ASKPASS", "false", ThisMachineOS())
	}
	*command = command.WithoutControllingTerminal()
}

// UnattendedGitClone gives a mirror clone the lowest-priority SSH default.
// Only clone knows the state of its HEAD when Git evaluates conditional
// includes. Put the default before the real system config and let Git read
// everything else as usual. The caller removes staging after the clone.
func UnattendedGitClone(command *CommandSpec, executor CommandExecutor, staging string) error {
	UnattendedGitEnvironment(command)
	if gitSSHProvided(command, true) {
		return nil
	}
	staging, err := AbsolutePath(staging)
	if err != nil {
		return err
	}
	system, err := cloneSystemConfig(command, executor, staging)
	if err != nil {
		return err
	}
	var config strings.Builder
	config.WriteString("[core]\n\tsshCommand = " + quoteGitConfig(NonInteractiveGitSSHCommand) + "\n")
	if system != "" {
		config.WriteString("[include]\n")
		if err := writeGitInclude(&config, system); err != nil {
			return err
		}
	}
	path := filepath.Join(staging, "system-gitconfig")
	if err := os.WriteFile(path, []byte(config.String()), 0o600); err != nil {
		return err
	}
	setGitConfigEnv(command, "GIT_CONFIG_SYSTEM", path)
	command.EnvRemove = append(command.EnvRemove, "GIT_CONFIG_NOSYSTEM")
	return nil
}

// CommandSpec removals take precedence even over an explicit setting.
func setGitConfigEnv(command *CommandSpec, name, value string) {
	command.EnvRemove = slices.DeleteFunc(command.EnvRemove, gitEnvKey(name))
	SetEnvironmentForTarget(command.Env, name, value, ThisMachineOS())
}

func gitEnvKey(name string) func(string) bool {
	return func(key string) bool {
		return key == name || (ThisMachineOS().IsWindows() && strings.EqualFold(key, name))
	}
}

// cloneSystemConfig asks Git to list only keys in the root system file.
// The ceiling prevents discovery of a checkout above staging.
func cloneSystemConfig(command *CommandSpec, executor CommandExecutor, staging string) (string, error) {
	read := NewCommandSpec(command.Program, []string{"config", "--show-scope", "--show-origin", "-z", "--no-includes", "--name-only", "--list"})
	read.Cwd = &staging
	read.ClearEnv = command.ClearEnv
	read.Env = maps.Clone(command.Env)
	read.EnvRemove = append(slices.Clone(command.EnvRemove), "GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_INDEX_FILE", "GIT_CONFIG_COUNT", "GIT_CONFIG_PARAMETERS")
	setGitConfigEnv(&read, "GIT_CONFIG_GLOBAL", os.DevNull)
	setGitConfigEnv(&read, "GIT_CEILING_DIRECTORIES", filepath.Dir(staging))
	// A relative system path belongs to the clone's working directory.
	if path, _ := gitCommandEnv(command, "GIT_CONFIG_SYSTEM"); path != "" && !filepath.IsAbs(path) {
		if command.Cwd != nil {
			path = *command.Cwd + "/" + path
		}
		absolute, err := AbsolutePath(path)
		if err != nil {
			return "", err
		}
		setGitConfigEnv(&read, "GIT_CONFIG_SYSTEM", absolute)
	}
	output, err := runCheckoutGit(executor, "read Git's system configuration", read)
	if err != nil {
		return "", err
	}
	entries, err := parseGitConfigList(staging, output)
	if err != nil {
		return "", err
	}
	for _, entry := range entries {
		if entry.scope == "system" && entry.file != "" {
			return entry.file, nil
		}
	}
	return "", nil
}

// UnattendedNetworkGit prepares command, a Git command that may reach a
// remote, to run through executor with no one present: UnattendedGitEnvironment,
// then the SSH command, decided where Git runs. A GIT_SSH_COMMAND that the
// command itself sets wins; then one set in the environment Git inherits on
// its machine; then a core.sshCommand Git finds there; then GIT_SSH; otherwise
// NonInteractiveGitSSHCommand. On this machine that environment is this
// process's. Through a RemoteHostGitExecutor both are the host's, and the
// controller's own GIT_SSH_COMMAND never travels there (#3140), and neither
// does its SSH_ASKPASS_REQUIRE: Git there gets the refusal unless the command
// itself sets SSH_ASKPASS_REQUIRE. command names its repository and settings
// only with -C, --git-dir= and -c before its subcommand (CheckoutSource).
func UnattendedNetworkGit(command *CommandSpec, executor CommandExecutor) error {
	remote, isRemote := executor.(RemoteHostGitExecutor)
	unattendedGitEnvironment(command, !isRemote)
	if gitSSHProvided(command, !isRemote) {
		return nil
	}
	execute := executor.Execute
	if isRemote {
		execute = remote.ExecuteSSHCommandRead
	}
	configured, err := gitSSHCommandConfigured(command, execute)
	if err != nil {
		return err
	}
	if !configured {
		command.Env["GIT_SSH_COMMAND"] = NonInteractiveGitSSHCommand
	}
	return nil
}

// RemoteHostGitExecutor is an executor that runs Git on another machine,
// whose environment and configuration, not this process's, decide Git's SSH
// command there. ExecuteSSHCommandRead runs read, gitSSHCommandConfigured's
// `git config --get core.sshCommand`, on that machine with read's EnvRemove
// applied, and answers status 0 without running it when GIT_SSH_COMMAND or GIT_SSH is
// set in the environment Git inherits there: either way Git has its own
// command. It is one round trip.
type RemoteHostGitExecutor interface {
	ExecuteSSHCommandRead(*CommandSpec) (CommandOutput, error)
}

// gitSSHCommandConfigured reports whether Git, run as command is, finds a
// core.sshCommand in any scope: -c, the repository, the user's or the
// system's configuration. An empty value counts: Git runs it and fails.
// GIT_CONFIG is left out: `git config` reads only the file it names, which
// the Git that reaches the remote never reads.
func gitSSHCommandConfigured(command *CommandSpec, execute func(*CommandSpec) (CommandOutput, error)) (bool, error) {
	var global []string
	for index := 0; index < len(command.Args); {
		option := command.Args[index]
		if strings.HasPrefix(option, "--git-dir=") {
			global = append(global, option)
			index++
			continue
		}
		if option != "-C" && option != "-c" {
			if strings.HasPrefix(option, "-") {
				return false, fmt.Errorf("cannot read core.sshCommand for a Git command that starts with %s; name the repository with -C or --git-dir= and settings with -c", debugString(option))
			}
			break
		}
		if index+1 == len(command.Args) {
			return false, fmt.Errorf("Git option %s has no value", option)
		}
		global = append(global, option, command.Args[index+1])
		index += 2
	}
	read := NewCommandSpec(command.Program, append(global, "config", "--get", "core.sshCommand"))
	read.Env = maps.Clone(command.Env)
	delete(read.Env, "GIT_CONFIG")
	read.EnvRemove = append(slices.Clone(command.EnvRemove), "GIT_CONFIG")
	read.ClearEnv = command.ClearEnv
	read.Cwd = command.Cwd
	read.SensitiveOutput = true
	read = read.WithPurpose("read the SSH command Git uses")
	output, err := execute(&read)
	if err != nil {
		return false, err
	}
	switch output.Status {
	case 0:
		return true, nil
	case 1:
		return false, nil
	}
	return false, fmt.Errorf("could not read core.sshCommand (Git exited with status %d): %s", output.Status, strings.TrimSpace(strings.ToValidUTF8(string(output.Stderr), "\uFFFD")))
}

// NonInteractiveGitSSHCommand is the SSH command for Git that no one is
// watching when neither the operator nor Git's configuration names one: it
// trusts a host key on first use and gives up on a host that does not answer.
const NonInteractiveGitSSHCommand = "ssh -o BatchMode=yes -o StrictHostKeyChecking=accept-new -o ConnectTimeout=15"

// ForwardGitSSHCommand carries a repository's SSH command to child Git
// processes that cannot read its configuration, such as submodule clones.
// Unlike UnattendedNetworkGit we need the value even if GIT_SSH is set,
// because core.sshCommand takes precedence over that executable.
func ForwardGitSSHCommand(env [][2]string, lookup func() (*string, error)) ([][2]string, error) {
	return ForwardGitSSHCommandIn(nil, env, lookup)
}

// ForwardGitSSHCommandIn uses the Git runner's environment, inheriting the
// process environment only when base is nil.
func ForwardGitSSHCommandIn(base map[string]string, env [][2]string, lookup func() (*string, error)) ([][2]string, error) {
	has := func(key string) bool {
		var inherited bool
		if base == nil {
			_, inherited = os.LookupEnv(key)
		} else {
			_, inherited = LookupEnvironmentForTarget(base, key, ThisMachineOS())
		}
		matches := gitEnvKey(key)
		return inherited || slices.ContainsFunc(env, func(pair [2]string) bool { return matches(pair[0]) })
	}
	if has("GIT_SSH_COMMAND") {
		return env, nil
	}
	configured, err := lookup()
	if err != nil {
		return env, err
	}
	if configured != nil {
		return append(env, [2]string{"GIT_SSH_COMMAND", *configured}), nil
	}
	if has("GIT_SSH") {
		return env, nil
	}
	return append(env, [2]string{"GIT_SSH_COMMAND", NonInteractiveGitSSHCommand}), nil
}

// Only the host running Git can check inherited variables.
func gitSSHProvided(command *CommandSpec, local bool) bool {
	if !local {
		_, cmd := command.Env["GIT_SSH_COMMAND"]
		_, executable := command.Env["GIT_SSH"]
		return cmd || executable
	}
	_, cmd := gitCommandEnv(command, "GIT_SSH_COMMAND")
	_, executable := gitCommandEnv(command, "GIT_SSH")
	return cmd || executable
}

func gitCommandEnv(command *CommandSpec, name string) (string, bool) {
	if slices.ContainsFunc(command.EnvRemove, gitEnvKey(name)) {
		return "", false
	}
	if value, set := LookupEnvironment(command.Env, name); set || command.ClearEnv {
		return value, set
	}
	return os.LookupEnv(name)
}

// GitSSHEnvironmentSet reports whether Git inherits an SSH command or
// executable on this machine. Git ranks core.sshCommand above GIT_SSH.
func GitSSHEnvironmentSet() bool {
	return gitSSHProvided(&CommandSpec{}, true)
}

// Keep Git's exit status with its diagnostic. Execution errors and cancellation
// return no output, so callers can recognize command-specific exit codes.
func gitOutput(path string, args []string, executor CommandExecutor, purpose string) (CommandOutput, error) {
	if executor.CancellationRequested() {
		return CommandOutput{}, fmt.Errorf("%w while %s", ErrOperationCancelled, purpose)
	}
	command := gitCommand(path, args).WithPurpose(purpose)
	output, err := executor.Execute(&command)
	if err != nil {
		return CommandOutput{}, fmt.Errorf("%s in %s: %w", purpose, path, err)
	}
	if executor.CancellationRequested() {
		return CommandOutput{}, fmt.Errorf("%w while %s", ErrOperationCancelled, purpose)
	}
	if output.Status != 0 {
		if ReadGitRepositoryAbsence(output.Status, output.Stderr) == GitRepositoryNone {
			return output, RepositoryUnavailableNotRepository{Path: path}
		}
		detail := strings.TrimSpace(fromUTF8Lossy(output.Stderr))
		if detail == "" {
			return output, fmt.Errorf("%s in %s failed with status %d", purpose, path, output.Status)
		}
		return output, fmt.Errorf("%s in %s failed: %s", purpose, path, detail)
	}
	return output, nil
}

func gitText(path string, args []string, executor CommandExecutor, purpose string) (string, error) {
	output, err := gitOutput(path, args, executor, purpose)
	if err != nil {
		return "", err
	}
	return decodeUTF8(output.Stdout, fmt.Sprintf("decode %s output", purpose))
}

func configuredRemoteName(path string, key string, executor CommandExecutor) (*string, error) {
	command := gitCommand(path, []string{"config", "--get", key}).WithPurpose("read Git configuration key")
	if executor.CancellationRequested() {
		return nil, fmt.Errorf("%w while read Git configuration", ErrOperationCancelled)
	}
	output, err := executor.Execute(&command)
	if err != nil {
		return nil, fmt.Errorf("read Git configuration key %s: %w", debugString(key), err)
	}
	if executor.CancellationRequested() {
		return nil, fmt.Errorf("%w while read Git configuration", ErrOperationCancelled)
	}
	return ParseRemoteSetting(key, &output)
}

// ParseRemoteSetting reads git config --get for a network remote.
// Only an absent setting permits selection of a default.
func ParseRemoteSetting(key string, output *CommandOutput) (*string, error) {
	switch output.Status {
	case 0:
		value := GitOutputLine(string(output.Stdout))
		if err := ensureRemoteName(value, key); err != nil {
			return nil, err
		}
		return &value, nil
	case 1:
		return nil, nil
	}
	detail := strings.TrimSpace(fromUTF8Lossy(output.Stderr))
	if detail == "" {
		return nil, fmt.Errorf("read Git configuration key %s failed with status %d", debugString(key), output.Status)
	}
	return nil, fmt.Errorf("read Git configuration key %s failed: %s", debugString(key), detail)
}

// fetchRefspecsByRemote is every remote's `remote.<name>.fetch` values, in
// Git's order, read in one call.
func fetchRefspecsByRemote(path string, executor CommandExecutor) (map[string][]string, error) {
	command := gitCommand(path, FetchRefspecsArgs()).WithPurpose("read Git fetch refspecs")
	if executor.CancellationRequested() {
		return nil, fmt.Errorf("%w while read Git fetch refspecs", ErrOperationCancelled)
	}
	output, err := executor.Execute(&command)
	if err != nil {
		return nil, fmt.Errorf("read Git fetch refspecs: %w", err)
	}
	if executor.CancellationRequested() {
		return nil, fmt.Errorf("%w while read Git fetch refspecs", ErrOperationCancelled)
	}
	return ParseFetchRefspecs(&output)
}

func localRemoteNames(path string, executor CommandExecutor, purpose string) ([]string, error) {
	output, err := gitOutput(path, []string{"remote"}, executor, purpose)
	if err != nil {
		return nil, err
	}
	return ParseRemoteNames(string(output.Stdout))
}

// ParseRemoteNames reads git remote's LF-separated names. Git permits
// non-ASCII whitespace in names. Never trim one into a different remote.
func ParseRemoteNames(output string) ([]string, error) {
	if output == "" {
		return nil, nil
	}
	return checkedRemoteNames(strings.Split(GitOutputLine(output), "\n"))
}

func checkedRemoteNames(names []string) ([]string, error) {
	for _, name := range names {
		if !utf8.ValidString(name) {
			return nil, errors.New("decode Git remote names: invalid utf-8 sequence")
		}
		if strings.IndexFunc(name, unicode.IsSpace) >= 0 {
			return nil, RefusalUnusablef("A remote of the project's Git repository has a name that contains whitespace. `git remote` lists the names. Rename that remote, for example `git remote rename \"<name>\" <new-name>`.").
				Wrap(fmt.Errorf("Git remote name %s contains whitespace", debugString(name)))
		}
	}
	return names, nil
}

func missingRemote(setting, name string) error {
	return RefusalUnusablef("Git setting %s names a remote that is not configured. Choose an existing network remote or unset this setting.", setting).
		Wrap(fmt.Errorf("%s names unconfigured Git remote %s", setting, debugString(name)))
}

// ReadTrackingRemote returns a branch's preferred network remote. A local
// upstream (.) or an absent setting gives no preference.
func ReadTrackingRemote(branch string, read func(...string) ([]byte, error)) (string, error) {
	if branch == "" {
		return "", nil
	}
	key := "branch." + branch + ".remote"
	output, err := read("config", "--default=", "--get", key)
	if err != nil {
		return "", err
	}
	name := GitOutputLine(string(output))
	if name == "" || name == "." {
		return "", nil
	}
	return name, ensureRemoteName(name, key)
}

func ensureRemoteName(name, setting string) error {
	if name == "" || name == "." || !utf8.ValidString(name) || strings.IndexFunc(name, unicode.IsSpace) >= 0 {
		return RefusalUnusablef("Git setting %s must name a network remote. Choose an existing remote or unset this setting.", setting).
			Wrap(fmt.Errorf("%s has invalid Git remote name %s", setting, debugString(name)))
	}
	return nil
}

func remoteURL(path string, remote string, push bool, executor CommandExecutor) (string, error) {
	urls, err := remoteURLs(path, remote, push, executor)
	if err != nil {
		return "", err
	}
	return urls[0], nil
}

func remoteURLs(path string, remote string, push bool, executor CommandExecutor) ([]string, error) {
	args := []string{"remote", "get-url", remote}
	purpose, kind, role := "read Git fetch URL", "Git fetch URL", "fetch"
	if push {
		args = []string{"remote", "get-url", "--push", "--all", remote}
		purpose, kind, role = "read Git push URL", "Git push URLs", "push"
	}
	output, err := gitOutput(path, args, executor, purpose)
	if output.Status == 2 { // get-url cannot find a remote with a URL.
		return nil, missingRemoteURL(push, err)
	}
	if err != nil {
		return nil, err
	}
	text, err := decodeUTF8(output.Stdout, "decode "+kind)
	if err != nil {
		return nil, err
	}
	urls := rustLines(text)
	// Older Git echoes the remote name when no URL is set. That can also
	// be a real relative URL, so consult configuration only in this case.
	if len(urls) == 1 && urls[0] == remote {
		configured, err := hasRemoteURL(path, remote, push, executor)
		if err != nil {
			return nil, err
		}
		if !configured {
			urls = nil
		}
	}
	if len(urls) == 0 || len(urls) == 1 && urls[0] == "" {
		return nil, missingRemoteURL(push, fmt.Errorf("Git remote %s has no %s URL", debugString(remote), role))
	}
	return urls, nil
}

func hasRemoteURL(path, remote string, push bool, executor CommandExecutor) (bool, error) {
	// A push can use either pushurl or the ordinary fetch URL.
	keys := []string{"remote." + remote + ".url"}
	if push {
		keys = append(keys, "remote."+remote+".pushurl")
	}
	for _, key := range keys {
		value, err := gitText(path, []string{"config", "--default=", "--get", key}, executor, "check Git remote URL")
		if err != nil {
			return false, err
		}
		if GitOutputLine(value) != "" {
			return true, nil
		}
	}
	return false, nil
}

func missingRemoteURL(push bool, detail error) error {
	if push {
		return RefusalUnusablef("A Git remote has no push URL. Check `git remote -v` and set a network URL for pushing.").Wrap(detail)
	}
	return RefusalUnusablef("A Git remote has no fetch URL. Check `git remote -v` and set a network URL for fetching.").Wrap(detail)
}

// MinimumGitVersion is the oldest Git Mjolnir supports: Debian 12's. It has
// `git merge-tree --write-tree` (Git 2.38), which before-push review needs to
// start a merged branch's review from the merge of its reviewed work.
var MinimumGitVersion = [3]uint32{2, 39, 5}

// ParseGitVersion reads the version in `git version` output, such as
// `git version 2.39.5 (Apple Git-154)` or `git version 2.53.0.windows.1`.
// A missing patch number reads as 0.
func ParseGitVersion(output string) ([3]uint32, bool) {
	version, found := strings.CutPrefix(strings.TrimSpace(output), "git version ")
	if !found {
		return [3]uint32{}, false
	}
	// Rust's `split` on non-digits keeps the empty pieces between them.
	var parts []string
	start := 0
	for i, c := range version {
		if c < '0' || c > '9' {
			parts = append(parts, version[start:i])
			start = i + utf8.RuneLen(c)
		}
	}
	parts = append(parts, version[start:])
	if len(parts) < 2 {
		return [3]uint32{}, false
	}
	major, ok := parseUint32(parts[0])
	if !ok {
		return [3]uint32{}, false
	}
	minor, ok := parseUint32(parts[1])
	if !ok {
		return [3]uint32{}, false
	}
	var patch uint32
	if len(parts) > 2 {
		if value, ok := parseUint32(parts[2]); ok {
			patch = value
		}
	}
	return [3]uint32{major, minor, patch}, true
}

// CompareGitVersions orders versions as Rust's tuple comparison does.
func CompareGitVersions(a, b [3]uint32) int {
	for i := range a {
		if a[i] != b[i] {
			if a[i] < b[i] {
				return -1
			}
			return 1
		}
	}
	return 0
}

// nonNilStrings is a present empty list for a nil one.
func nonNilStrings(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

// isUTF8Boundary reports whether a byte starts a UTF-8 sequence.
func isUTF8Boundary(b byte) bool { return b&0xC0 != 0x80 }

// unmarshalDenyUnknown decodes like serde's `deny_unknown_fields`. Call it
// with a method-free alias of the target type so it does not recurse.
func unmarshalDenyUnknown(data []byte, v any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	return decoder.Decode(v)
}
