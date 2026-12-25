// Port of mj-core/src/local_git.rs.

// Controller-side support for repositories configured with `local` sources.

package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// SessionGitStatus is what a session's checkout looks like right now: the
// branch, how far it is from its upstream, and the files that differ from
// HEAD. Produced by the controller from the target's own `git`, consumed by
// the session rows and the changed-files overlay.
type SessionGitStatus struct {
	Checkout string `json:"checkout"`
	// The branch name, `detached HEAD`, or a short reason there is none.
	Branch string `json:"branch"`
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
	if s.Branch == "" || strings.HasPrefix(s.Branch, "not a git") || strings.HasPrefix(s.Branch, "unavailable") {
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
	mountPoint := gitMountPoint(stderr)
	entry, err := FileReadOffRuntime(ctx, "look for a .git Git skipped", func() (string, error) {
		return nearestGitEntry(directory, mountPoint)
	})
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
		_, err := os.Stat(entry)
		if err == nil {
			return entry, nil
		}
		if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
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
	output, err := runGit(path, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", fmt.Errorf("start git in %s: %w", path, err)
	}
	if !output.Status.Success() {
		return "", fmt.Errorf("%s is not a Git repository with a readable worktree: %s", path, strings.TrimSpace(fromUTF8Lossy(output.Stderr)))
	}
	root, err := decodeUTF8(output.Stdout, "decode Git repository root")
	if err != nil {
		return "", err
	}
	canonical, err := CanonicalGitOutputPath(strings.TrimSpace(root))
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
	common, err = ResolveGitPath(directory, common)
	if err != nil {
		return "", err
	}
	// Spelled like directory, so MainWorkingTree recognizes a main working
	// tree without asking Git again.
	canonicalCommon, err := Canonicalize(common)
	if err != nil {
		return "", fmt.Errorf("canonicalize common Git directory %s: %w", common, err)
	}
	main, err := MainWorkingTree(directory, canonicalCommon, func(directory string, args []string) (string, error) {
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

// MainWorkingTree is the top level of the main working tree of the repository
// checked out at checkoutRoot, whose common Git directory is common. Both are
// spelled as Git printed them on the machine that holds the repository.
//
// A repository with a main working tree keeps its Git directory in `.git` at
// that tree's top level, so a linked worktree stands for the parent of a
// common directory named `.git`. A bare repository has no main working tree,
// whatever its directory is called (`git clone --bare <url> .git` is a common
// layout for keeping worktrees side by side), so each of its worktrees stands
// for itself, as with a bare `app.git`. Any other common directory, such as a
// submodule's, leaves checkoutRoot as it is.
//
// git runs Git with args in directory on that machine and returns its
// standard output; it is called only for a linked worktree of a `.git`
// directory, with that worktree as directory.
func MainWorkingTree(checkoutRoot string, common string, git func(directory string, args []string) (string, error)) (string, error) {
	if name, ok := ProjectFileName(common); !ok || name != ".git" {
		return checkoutRoot, nil
	}
	parent, ok := ProjectParent(common)
	if !ok || parent == checkoutRoot {
		return checkoutRoot, nil
	}
	// The repository is named explicitly: inside a linked worktree Git
	// reports that worktree, `core.bare` may sit in the main
	// `config.worktree`, which a linked worktree does not read, and
	// `safe.bareRepository=explicit` refuses to discover a repository from
	// inside its Git directory.
	output, err := git(checkoutRoot, []string{"--git-dir=" + common, "rev-parse", "--is-bare-repository"})
	if err != nil {
		return "", fmt.Errorf("check whether the repository at %s is bare: %w", common, err)
	}
	switch strings.TrimSpace(output) {
	case "true":
		return checkoutRoot, nil
	case "false":
		return parent, nil
	}
	return "", fmt.Errorf("Git did not say whether the repository at %s is bare: %s", common, debugString(output))
}

// ResolveGitPath validates and normalizes a Git path or a relative Git
// configuration path against its working directory.
func ResolveGitPath(directory string, output string) (string, error) {
	if !IsProjectAbsolute(directory) {
		return "", errors.New("Git working directory must be absolute")
	}
	lines := rustLines(output)
	if len(lines) == 0 {
		return "", errors.New("Git omitted the path")
	}
	value := lines[0]
	if value == "" || strings.HasPrefix(value, "--") || len(lines) > 1 {
		return "", fmt.Errorf("Git returned an invalid path: %s", debugString(output))
	}
	// A Windows target's Git prints a drive path (`C:/repo/.git`); this
	// controller's path rules would read it as a relative name, so keep Git's
	// text.
	if IsWindowsAbsolute(value) {
		return value, nil
	}
	// Git separates its output with `/`. Parsed on its own rather than joined
	// as text: inside a verbatim `\\?\` directory `/` is a file name
	// character.
	valueComponents := pathComponents(value)
	hasRoot := false
	for _, component := range valueComponents {
		if component.kind == pathComponentRootDir {
			hasRoot = true
		}
	}
	var all []pathComponent
	if !hasRoot {
		all = append(all, pathComponents(directory)...)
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
		path = rustPathPush(path, component.text)
	}
	if !IsProjectAbsolute(path) {
		return "", errors.New("Git path must be absolute")
	}
	// Pushing separates components with `\` on Windows; a path on a session
	// target keeps POSIX separators.
	if IsAbsolute(directory) {
		return Text(path), nil
	}
	return path, nil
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

// ResolveLocalRepository resolves the fetch and push endpoints Git would use
// for a host checkout.
//
// Git performs URL rewriting while answering `remote get-url`, so the values
// returned here are the actual network endpoints that should be persisted
// for the target checkout. The local checkout may be dirty or have commits
// that are not published; neither affects endpoint selection.
func ResolveLocalRepository(path string, executor CommandExecutor) (NetworkGitSource, error) {
	return resolveLocalRepositoryWithRemote(path, executor, nil)
}

// IdentityFetchURL: the default branch's fetch remote identifies the
// project. Feature-branch tracking and push destinations describe execution,
// not repository identity.
func IdentityFetchURL(path string, executor CommandExecutor) (*string, error) {
	listed, err := gitOutput(path, []string{"remote"}, executor, "list project remotes")
	if err != nil {
		return nil, err
	}
	remotes, err := parseLines(listed.Stdout, "project remotes")
	if err != nil {
		return nil, err
	}
	if len(remotes) == 0 {
		return nil, nil
	}
	initial, err := defaultFetchRemote(remotes)
	if err != nil {
		return nil, err
	}
	initialURL, err := remoteURL(path, initial, executor)
	if err != nil {
		return nil, err
	}
	// A filesystem remote cannot identify a network-backed project.
	if ValidateNetworkURL(initialURL) != nil {
		return nil, nil
	}
	trackingCommand := gitCommand(path, []string{"config", "--get-regexp", `^branch\..*\.remote$`}).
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
	divergent := false
	for _, line := range rustLines(trackingText) {
		if fields := strings.Fields(line); len(fields) > 1 && fields[1] != initial {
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
		branch, found := strings.CutPrefix(strings.TrimSpace(text), fmt.Sprintf("refs/remotes/%s/", initial))
		if !found {
			return nil, errors.New("project remote HEAD does not name a branch on its remote")
		}
		defaultBranch = branch
	case 1:
		branch, err := DefaultBranch(&NetworkGitSource{FetchURL: initialURL}, executor)
		if err != nil {
			return nil, err
		}
		defaultBranch = branch
	default:
		return nil, fmt.Errorf("could not read project default branch (status %d)", head.Status)
	}
	setting := fmt.Sprintf("branch.%s.remote", defaultBranch)
	configured, err := gitConfig(path, setting, executor)
	if err != nil {
		return nil, err
	}
	remote := initial
	if configured != nil {
		remote = *configured
	}
	if err := ensureRemoteName(remote, setting); err != nil {
		return nil, err
	}
	if !containsString(remotes, remote) {
		return nil, fmt.Errorf("default branch %s tracks missing Git remote %s", debugString(defaultBranch), debugString(remote))
	}
	url, err := remoteURL(path, remote, executor)
	if err != nil {
		return nil, err
	}
	if err := ValidateNetworkURL(url); err != nil {
		return nil, fmt.Errorf("default branch needs a network repository remote: %w", err)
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

// RepositoryRemoteRepairs inspects every local source without changing host
// Git configuration.
func RepositoryRemoteRepairs(bundle *ProjectBundle, executor CommandExecutor) ([]LocalRemoteRepair, error) {
	var repairs []LocalRemoteRepair
	for _, repository := range bundle.Repositories {
		if repository.Local == nil {
			continue
		}
		path := *repository.Local
		if info, err := os.Stat(path); err != nil || !info.IsDir() {
			return nil, RefusalPreconditionf(
				"Project %s: the directory %s does not exist.", debugString(repository.ID), path,
			)
		}
		if _, err := ResolveLocalRepository(path, executor); err != nil {
			var repair LocalRemoteRepair
			if !errors.As(err, &repair) {
				return nil, fmt.Errorf("repository %s: %w", debugString(repository.ID), err)
			}
			repairs = append(repairs, repair)
		}
	}
	return repairs, nil
}

// ApplyRepositoryRemoteRepairs applies only reviewed proposals belonging to
// this bundle, after rechecking their branch, stale setting, and destination
// against the current checkout.
func ApplyRepositoryRemoteRepairs(bundle *ProjectBundle, repairs []LocalRemoteRepair, executor CommandExecutor) error {
	for _, repair := range repairs {
		belongs := false
		for _, repository := range bundle.Repositories {
			if repository.Local != nil && comparePaths(*repository.Local, repair.Path) == 0 {
				belongs = true
				break
			}
		}
		if !belongs {
			return errors.New("remote repair repository is not part of the selected bundle")
		}
		_, err := ResolveLocalRepository(repair.Path, executor)
		var current LocalRemoteRepair
		if err == nil || !errors.As(err, &current) || !current.Equal(repair) {
			return errors.New("repository configuration changed; check the repository again before repairing tracking")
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
// push routing. stripped reports that HTTP credentials were removed from the
// URL.
func DiscoverProjectSource(path string, executor CommandExecutor) (source string, stripped bool, err error) {
	url, originErr := remoteURL(path, "origin", executor)
	if originErr != nil {
		listed, err := gitOutput(path, []string{"remote"}, executor, "list Git remotes")
		if err != nil {
			return "", false, err
		}
		remotes, err := parseLines(listed.Stdout, "Git remote names")
		if err != nil {
			return "", false, err
		}
		switch {
		case len(remotes) == 0:
			return "", false, errors.New(noNetworkRemote)
		case containsString(remotes, "origin"):
			return "", false, originErr
		case len(remotes) == 1:
			url, err = remoteURL(path, remotes[0], executor)
			if err != nil {
				return "", false, err
			}
		default:
			return "", false, errors.New("multiple Git remotes and no origin; select a project by URL")
		}
	}
	return ProjectSource(url, ShorthandRejected)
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

func resolveLocalRepositoryWithRemote(path string, executor CommandExecutor, replacement *string) (NetworkGitSource, error) {
	branchText, err := gitText(path, []string{"branch", "--show-current"}, executor, "read current branch")
	if err != nil {
		return NetworkGitSource{}, err
	}
	var branch *string
	if trimmed := strings.TrimSpace(branchText); trimmed != "" {
		branch = &trimmed
	}

	remoteOutput, err := gitOutput(path, []string{"remote"}, executor, "list Git remotes")
	if err != nil {
		return NetworkGitSource{}, err
	}
	remotes, err := parseLines(remoteOutput.Stdout, "Git remote names")
	if err != nil {
		return NetworkGitSource{}, err
	}
	var branchRemote *string
	var fetchSetting string
	if branch != nil {
		fetchSetting = fmt.Sprintf("branch.%s.remote", *branch)
		branchRemote, err = gitConfig(path, fetchSetting, executor)
		if err != nil {
			return NetworkGitSource{}, err
		}
	}

	selected := replacement
	if selected == nil {
		selected = branchRemote
	}
	var fetchRemote string
	if selected != nil {
		remote := *selected
		if err := ensureRemoteName(remote, fetchSetting); err != nil {
			return NetworkGitSource{}, err
		}
		if !containsString(remotes, remote) {
			if replacementRemote, err := defaultFetchRemote(remotes); err == nil {
				source, err := resolveLocalRepositoryWithRemote(path, executor, &replacementRemote)
				if err != nil {
					return NetworkGitSource{}, err
				}
				if branch == nil {
					return NetworkGitSource{}, errors.New("missing branch for remote tracking repair")
				}
				return NetworkGitSource{}, LocalRemoteRepair{
					Path:              path,
					Branch:            *branch,
					MissingRemote:     remote,
					ReplacementRemote: replacementRemote,
					FetchURL:          DisplayNetworkURL(source.FetchURL),
					PushURLs:          DisplayNetworkURLs(source.PushURLs),
				}
			}
			return NetworkGitSource{}, missingRemote(fetchSetting, remote)
		}
		fetchRemote = remote
	} else {
		fetchRemote, err = defaultFetchRemote(remotes)
		if err != nil {
			return NetworkGitSource{}, err
		}
	}

	var pushSetting string
	var configured *string
	if branch != nil {
		pushSetting = fmt.Sprintf("branch.%s.pushRemote", *branch)
		configured, err = gitConfig(path, pushSetting, executor)
		if err != nil {
			return NetworkGitSource{}, err
		}
	}
	if configured == nil {
		pushSetting = "remote.pushDefault"
		configured, err = gitConfig(path, pushSetting, executor)
		if err != nil {
			return NetworkGitSource{}, err
		}
	}
	pushRemote := fetchRemote
	if configured != nil {
		pushRemote = *configured
		if err := ensureRemoteName(pushRemote, pushSetting); err != nil {
			return NetworkGitSource{}, err
		}
		if !containsString(remotes, pushRemote) {
			return NetworkGitSource{}, missingRemote(pushSetting, pushRemote)
		}
	}

	return remoteNetworkSource(path, fetchRemote, pushRemote, executor)
}

// ResolveRepositoryOrigin reads the fetch and push URLs of the origin remote
// of the repository at path, as Git resolves them now. The current branch's
// remote and push settings do not apply.
func ResolveRepositoryOrigin(path string, executor CommandExecutor) (NetworkGitSource, error) {
	remoteOutput, err := gitOutput(path, []string{"remote"}, executor, "list Git remotes")
	if err != nil {
		return NetworkGitSource{}, err
	}
	remotes, err := parseLines(remoteOutput.Stdout, "Git remote names")
	if err != nil {
		return NetworkGitSource{}, err
	}
	switch {
	case len(remotes) == 0:
		return NetworkGitSource{}, RefusalUnusablef(noNetworkRemote)
	case !containsString(remotes, "origin"):
		return NetworkGitSource{}, RefusalUnusablef("The project's Git repository has no remote named origin, and a managed checkout takes its network remote from origin. Rename the remote to clone from, for example `git remote rename <name> origin`.")
	}
	return remoteNetworkSource(path, "origin", "origin", executor)
}

// remoteNetworkSource reads the fetch URL of fetchRemote and the push URLs of
// pushRemote, and refuses any that a target cannot reach over the network.
func remoteNetworkSource(path, fetchRemote, pushRemote string, executor CommandExecutor) (NetworkGitSource, error) {
	fetchURL, err := remoteURL(path, fetchRemote, executor)
	if err != nil {
		return NetworkGitSource{}, err
	}
	pushURLs, err := remoteURLs(path, pushRemote, remoteURLsPush, executor)
	if err != nil {
		return NetworkGitSource{}, err
	}
	if err := ValidateNetworkURL(fetchURL); err != nil {
		detail := fmt.Errorf("fetch URL %s for Git remote %s: %w", DisplayURL(fetchURL), debugString(fetchRemote), err)
		words, err := fetchURLRefusal(path, fetchRemote, executor)
		if err != nil {
			return NetworkGitSource{}, err
		}
		return NetworkGitSource{}, RefusalUnusableMsg(words).Wrap(detail)
	}
	for index, pushURL := range pushURLs {
		if err := ValidateNetworkURL(pushURL); err != nil {
			detail := fmt.Errorf("push URL %s for Git remote %s: %w", DisplayURL(pushURL), debugString(pushRemote), err)
			words, err := pushURLRefusal(path, pushRemote, pushURLs, index, executor)
			if err != nil {
				return NetworkGitSource{}, err
			}
			return NetworkGitSource{}, RefusalUnusableMsg(words).Wrap(detail)
		}
	}
	return NetworkGitSource{FetchURL: fetchURL, PushURLs: pushURLs}, nil
}

// The refusals of a remote URL that is not a network URL name the Git
// setting that gave Git the URL, so that the fix they suggest changes it.
// They never show the URL, which can name a private path or host. Git takes
// a remote's push URLs from remote.<name>.pushurl, rewritten by
// url.<base>.insteadOf rules. Without push URLs, it pushes to the
// remote.<name>.url values that a url.<base>.pushInsteadOf rule rewrites, or
// to all of them, rewritten by insteadOf rules, when no such rule matches.
// It fetches from the first remote.<name>.url value, rewritten by insteadOf.

// fetchURLRefusal is the refusal of remote's fetch URL.
func fetchURLRefusal(path, remote string, executor CommandExecutor) (l10n.Message, error) {
	fetchURLs, err := remoteURLs(path, remote, remoteURLsFetchAll, executor)
	if err != nil {
		return l10n.Message{}, err
	}
	values, total, err := configuredURLs(path, "remote."+remote+".url", len(fetchURLs), executor)
	switch {
	case err != nil:
		return l10n.Message{}, err
	case values == nil || total == 1 && ValidateNetworkURL(values[0].value) != nil:
		return l10n.Msg("The URL of Git remote %s is not a network URL. Set remote.%s.url to a network URL (https://, ssh://, git:// or user@host:path).", remote, remote), nil
	case ValidateNetworkURL(values[0].value) != nil:
		return l10n.Msg("Value %d of the %d values of remote.%s.url is the URL Git fetches from, and it is not a network URL. Replace it with `git config --fixed-value remote.%s.url <network-url> <old-url>`.", values[0].number, total, remote, remote), nil
	}
	return l10n.Msg("A url.<base>.insteadOf rule rewrites remote.%s.url to a URL that is not a network URL. Change the rule (`git config --get-regexp '^url\\..*\\.insteadof$'` lists the rules) or set remote.%s.url to a network URL that no rule rewrites.", remote, remote), nil
}

// pushURLRefusal is the refusal of pushURLs[index], one of remote's push URLs.
func pushURLRefusal(path, remote string, pushURLs []string, index int, executor CommandExecutor) (l10n.Message, error) {
	pushValues, pushTotal, err := configuredURLs(path, "remote."+remote+".pushurl", len(pushURLs), executor)
	if err != nil {
		return l10n.Message{}, err
	}
	if pushValues != nil {
		switch value := pushValues[index]; {
		case ValidateNetworkURL(value.value) == nil:
			return l10n.Msg("A url.<base>.insteadOf rule rewrites remote.%s.pushurl to a URL that is not a network URL. Change the rule (`git config --get-regexp '^url\\..*\\.insteadof$'` lists the rules) or choose another push remote.", remote), nil
		case pushTotal > 1:
			return l10n.Msg("Value %d of the %d values of remote.%s.pushurl is not a network URL. Replace it with `git config --fixed-value remote.%s.pushurl <network-url> <old-url>` or choose another push remote.", value.number, pushTotal, remote, remote), nil
		}
		return l10n.Msg("The push URL of Git remote %s is not a network URL. Set remote.%s.pushurl to a network URL or choose another push remote.", remote, remote), nil
	}
	fetchURLs, err := remoteURLs(path, remote, remoteURLsFetchAll, executor)
	if err != nil {
		return l10n.Message{}, err
	}
	values, total, err := configuredURLs(path, "remote."+remote+".url", len(fetchURLs), executor)
	switch {
	case err != nil:
		return l10n.Message{}, err
	// The remote comes from a file in .git/remotes or .git/branches.
	case values == nil:
		return l10n.Msg("The push URL of Git remote %s is not a network URL. Set remote.%s.pushurl to a network URL or choose another push remote.", remote, remote), nil
	}
	rewritten, err := pushInsteadOfRewrites(path, values, executor)
	switch {
	case err != nil:
		return l10n.Message{}, err
	case rewritten:
		return l10n.Msg("Git remote %s has no push URL setting, and a url.<base>.pushInsteadOf rule rewrites remote.%s.url to a push URL that is not a network URL. Set remote.%s.pushurl to a network URL, change the rule (`git config --get-regexp '^url\\..*\\.pushinsteadof$'` lists the rules), or choose another push remote.", remote, remote, remote), nil
	// Without a pushInsteadOf rule Git pushes to the URLs it fetches from.
	case len(values) != len(pushURLs):
		return l10n.Msg("The push URL of Git remote %s is not a network URL. Set remote.%s.pushurl to a network URL or choose another push remote.", remote, remote), nil
	}
	switch value := values[index]; {
	case ValidateNetworkURL(value.value) == nil:
		return l10n.Msg("Git remote %s has no push URL setting, so Git pushes to remote.%s.url, and a url.<base>.insteadOf rule rewrites it to a URL that is not a network URL. Set remote.%s.pushurl to a network URL, change the rule (`git config --get-regexp '^url\\..*\\.insteadof$'` lists the rules), or choose another push remote.", remote, remote, remote), nil
	case total > 1:
		return l10n.Msg("Git remote %s has no push URL setting, so Git pushes to every value of remote.%s.url, and value %d of %d is not a network URL. Replace it with `git config --fixed-value remote.%s.url <network-url> <old-url>`, set remote.%s.pushurl to a network URL, or choose another push remote.", remote, remote, value.number, total, remote, remote), nil
	}
	return l10n.Msg("Git remote %s has no push URL setting, so Git pushes to remote.%s.url, which is not a network URL. Set remote.%s.pushurl to a network URL or choose another push remote.", remote, remote, remote), nil
}

// pushInsteadOfRewrites reports whether a url.<base>.pushInsteadOf rule
// matches one of values, the remote.<name>.url values of a remote without
// push URLs. Git then pushes only to the URLs such rules give (remote.c,
// add_pushurl_alias). A rule matches a URL that starts with its value, and
// an empty value matches every URL. Git refuses to read a configuration
// with a rule that has no value at all.
func pushInsteadOfRewrites(path string, values []configuredURL, executor CommandExecutor) (bool, error) {
	text, found, err := gitQueryLossy(path, []string{"config", "--null", "--get-regexp", `^url\..*\.pushinsteadof$`}, "read Git pushInsteadOf rules", executor)
	if err != nil || !found {
		return false, err
	}
	for _, record := range strings.Split(strings.TrimSuffix(text, "\x00"), "\x00") {
		_, prefix, hasValue := strings.Cut(record, "\n")
		if !hasValue {
			continue
		}
		for _, value := range values {
			if strings.HasPrefix(value.value, prefix) {
				return true, nil
			}
		}
	}
	return false, nil
}

// gitQueryLossy runs a Git query whose output is only inspected,
// never shown, so bytes that are not UTF-8 do not stop the caller. false
// when Git reports no matching value (status 1).
func gitQueryLossy(path string, args []string, purpose string, executor CommandExecutor) (string, bool, error) {
	if executor.CancellationRequested() {
		return "", false, fmt.Errorf("%w while %s", ErrOperationCancelled, purpose)
	}
	command := gitCommand(path, args).WithPurpose(purpose)
	output, err := executor.Execute(&command)
	if err != nil {
		return "", false, fmt.Errorf("%s in %s: %w", purpose, path, err)
	}
	if executor.CancellationRequested() {
		return "", false, fmt.Errorf("%w while %s", ErrOperationCancelled, purpose)
	}
	switch output.Status {
	case 0:
		return fromUTF8Lossy(output.Stdout), true, nil
	case 1:
		return "", false, nil
	}
	return "", false, fmt.Errorf("%s in %s failed with status %d: %s", purpose, path, output.Status, strings.TrimSpace(fromUTF8Lossy(output.Stderr)))
}

// configuredURL is a value of a Git URL setting, numbered from 1 as
// `git config --get-all` lists the setting's values.
type configuredURL struct {
	number int
	value  string
}

// configuredURLs is the values of key that give Git the listed URLs Git
// prints for it, in order, and how many values key has. Git 2.46 and newer
// start a remote's URL list again after an empty value; older Git keeps an
// empty URL, which remoteURLs drops. Either way the listed URLs come from
// the last nonempty values. nil when key holds no URLs: it has no values,
// they end in a reset, or there are fewer than listed.
func configuredURLs(path, key string, listed int, executor CommandExecutor) ([]configuredURL, int, error) {
	text, found, err := gitQueryLossy(path, []string{"config", "--null", "--get-all", key}, "read Git URL setting "+key, executor)
	if err != nil || !found {
		return nil, 0, err
	}
	all := strings.Split(strings.TrimSuffix(text, "\x00"), "\x00")
	var values []configuredURL
	for i, value := range all {
		if value = strings.TrimSpace(value); value != "" {
			values = append(values, configuredURL{number: i + 1, value: value})
		}
	}
	if all[len(all)-1] == "" && len(values) > 0 {
		resets, err := gitResetsURLLists(path, executor)
		if err != nil {
			return nil, 0, err
		}
		if resets {
			return nil, len(all), nil
		}
	}
	if len(values) == 0 || len(values) < listed {
		return nil, len(all), nil
	}
	return values[len(values)-listed:], len(all), nil
}

// gitResetsURLLists reports whether the Git at path starts a remote's URL
// list again after an empty value, as Git 2.46 and newer do. Output it
// cannot read counts as the newer behavior.
func gitResetsURLLists(path string, executor CommandExecutor) (bool, error) {
	text, found, err := gitQueryLossy(path, []string{"version"}, "read Git version", executor)
	if err != nil {
		return false, err
	}
	version, ok := ParseGitVersion(text)
	return !found || !ok || CompareGitVersions(version, [3]uint32{2, 46, 0}) >= 0, nil
}

func gitCommand(path string, args []string) CommandSpec {
	command := NewCommandSpec("git", append([]string{"-C", path}, args...))
	UnattendedGitEnvironment(&command)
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
// may reach a remote with no one present to answer: fail instead of
// prompting for credentials or host keys, and never fetch missing objects
// behind the caller's back.
func UnattendedGitEnvironment(command *CommandSpec) {
	if command.Env == nil {
		command.Env = map[string]string{}
	}
	command.Env["GIT_TERMINAL_PROMPT"] = "0"
	command.Env["GIT_NO_LAZY_FETCH"] = "1"
	if value, ok := LocalGitSSHCommand(); ok {
		command.Env["GIT_SSH_COMMAND"] = value
	}
}

// NonInteractiveGitSSHCommand: SSH asks about an unknown host key itself,
// which `GIT_TERMINAL_PROMPT` does not reach, so Git that no one is watching
// gets a batch-mode command.
const NonInteractiveGitSSHCommand = "ssh -o BatchMode=yes -o StrictHostKeyChecking=accept-new -o ConnectTimeout=15"

// LocalGitSSHCommand is how Git that Mjolnir starts on this machine reaches
// an SSH remote: the operator's `GIT_SSH_COMMAND` when it is set, otherwise
// NonInteractiveGitSSHCommand. false means the operator's command applies
// and the child inherits it byte for byte; true returns the default to set.
// RemoteGitSSHCommand is the same decision for Git Mjolnir runs on another
// machine, and these two are the only places it is made (#1466).
func LocalGitSSHCommand() (string, bool) {
	if _, set := os.LookupEnv("GIT_SSH_COMMAND"); set {
		return "", false
	}
	return NonInteractiveGitSSHCommand, true
}

// RemoteGitSSHCommand is LocalGitSSHCommand's decision as text, for Git that
// runs on another machine, such as a clone-cache host or a session's target,
// where the command must travel in an argument. An operator command that is
// not UTF-8 cannot travel as text and is refused rather than altered; Git on
// this computer uses LocalGitSSHCommand and inherits it instead.
func RemoteGitSSHCommand() (string, error) {
	command, set := os.LookupEnv("GIT_SSH_COMMAND")
	switch {
	case !set:
		return NonInteractiveGitSSHCommand, nil
	// Git on this computer fails trying to run an empty command. Sent
	// elsewhere, an empty value would read as "use that machine's own", so
	// it is refused here to fail the same way.
	case command == "":
		return "", errors.New("GIT_SSH_COMMAND is set but empty, and Git cannot run an empty command; unset it or set it to an SSH command")
	case !utf8.ValidString(command):
		return "", errors.New("GIT_SSH_COMMAND is not valid UTF-8, so Mjolnir cannot send it to the machine that runs this Git command; set it to a UTF-8 command")
	}
	return command, nil
}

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
		detail := strings.TrimSpace(fromUTF8Lossy(output.Stderr))
		if detail == "" {
			return CommandOutput{}, fmt.Errorf("%s in %s failed with status %d", purpose, path, output.Status)
		}
		return CommandOutput{}, fmt.Errorf("%s in %s failed: %s", purpose, path, detail)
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

func gitConfig(path string, key string, executor CommandExecutor) (*string, error) {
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
	switch output.Status {
	case 0:
		text, err := decodeUTF8(output.Stdout, fmt.Sprintf("decode Git configuration key %s", debugString(key)))
		if err != nil {
			return nil, err
		}
		value := strings.TrimSpace(text)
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

func parseLines(output []byte, kind string) ([]string, error) {
	text, err := decodeUTF8(output, fmt.Sprintf("decode %s", kind))
	if err != nil {
		return nil, err
	}
	var lines []string
	for _, line := range rustLines(text) {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.IndexFunc(line, unicode.IsSpace) >= 0 {
			return nil, fmt.Errorf("%s contains an invalid whitespace-bearing entry", kind)
		}
		lines = append(lines, line)
	}
	return lines, nil
}

func missingRemote(setting, name string) error {
	return RefusalUnusablef("Git setting %s names a remote that is not configured. Choose an existing network remote or unset this setting.", setting).
		Wrap(fmt.Errorf("%s names unconfigured Git remote %s", setting, debugString(name)))
}

func ensureRemoteName(name, setting string) error {
	if name == "" || name == "." || strings.IndexFunc(name, unicode.IsSpace) >= 0 {
		return RefusalUnusablef("Git setting %s must name a network remote. Choose an existing remote or unset this setting.", setting).
			Wrap(fmt.Errorf("%s has invalid Git remote name %s", setting, debugString(name)))
	}
	return nil
}

func remoteURL(path string, remote string, executor CommandExecutor) (string, error) {
	urls, err := remoteURLs(path, remote, remoteURLsFetch, executor)
	if err != nil {
		return "", err
	}
	if len(urls) == 0 {
		return "", fmt.Errorf("Git remote %s has no configured URL", debugString(remote))
	}
	return urls[0], nil
}

// remoteURLsKind is which of a remote's URLs remoteURLs lists.
type remoteURLsKind int

const (
	// remoteURLsFetch is the URL Git fetches from.
	remoteURLsFetch remoteURLsKind = iota
	// remoteURLsFetchAll is every fetch URL, the first of which Git fetches
	// from.
	remoteURLsFetchAll
	// remoteURLsPush is every URL Git pushes to.
	remoteURLsPush
)

func remoteURLs(path string, remote string, which remoteURLsKind, executor CommandExecutor) ([]string, error) {
	var args []string
	var purpose, kind, role string
	switch which {
	case remoteURLsFetch:
		args = []string{"remote", "get-url", remote}
		purpose, kind, role = "read Git fetch URL", "Git fetch URL", "fetch"
	case remoteURLsFetchAll:
		args = []string{"remote", "get-url", "--all", remote}
		purpose, kind, role = "read Git fetch URLs", "Git fetch URLs", "fetch"
	case remoteURLsPush:
		args = []string{"remote", "get-url", "--push", "--all", remote}
		purpose, kind, role = "read Git push URL", "Git push URLs", "push"
	}
	output, err := gitOutput(path, args, executor, purpose)
	if err != nil {
		return nil, err
	}
	urls, err := parseLines(output.Stdout, kind)
	if err != nil {
		return nil, err
	}
	if len(urls) == 0 {
		return nil, fmt.Errorf("Git remote %s has no %s URL", debugString(remote), role)
	}
	return urls, nil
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
