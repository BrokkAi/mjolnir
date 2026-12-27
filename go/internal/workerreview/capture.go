// Port of mj-worker-review/src/capture.rs.
//
// Worker-owned Git capture for push review.
//
// Names that collided with other mj-worker modules when this was part of
// the worker package keep this module's prefix: captureRun (Rust run).

package workerreview

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/review"
)

// PushCapture is the committed work a push review covers.
type PushCapture struct {
	Delta      core.RepoDelta
	Base       PushBase
	HeadCommit string
	Stacked    *string
}

// ReviewBaseMode is how a push review picks its base: Auto may stack on a
// published prerequisite branch, Default always starts at the default
// branch. The zero value reads as Auto, Rust's `#[default]`.
type ReviewBaseMode string

const (
	ReviewBaseModeAuto    ReviewBaseMode = "Auto"
	ReviewBaseModeDefault ReviewBaseMode = "Default"
)

func (m ReviewBaseMode) isAuto() bool {
	switch m {
	case ReviewBaseModeAuto, "":
		return true
	case ReviewBaseModeDefault:
		return false
	}
	panic(fmt.Sprintf("unclassified review base mode %q", string(m)))
}

// PushBase is where a push review's coverage starts. One of
// PushBaseReviewPoint, PushBaseMergeBase, PushBaseMergedReviewPoint,
// PushBaseSessionStart, PushBaseRoot. Variants are comparable values.
//
//sumtype:decl
type PushBase interface {
	isPushBase()
	// BaseCommit is Rust's PushBase::commit: the commit coverage starts
	// after, or nil for PushBaseRoot.
	BaseCommit() *string
}

type PushBaseReviewPoint struct {
	Commit string
}

type PushBaseMergeBase struct {
	DefaultBranch string
	Commit        string
}

type PushBaseMergedReviewPoint struct {
	Commit        string
	MergeBase     string
	DefaultBranch string
}

type PushBaseSessionStart struct {
	Commit string
}

// PushBaseRoot: HEAD shares no history with the session start or a default
// branch, as on an orphan branch: every commit it holds is reviewed.
type PushBaseRoot struct{}

func (PushBaseReviewPoint) isPushBase()       {}
func (PushBaseMergeBase) isPushBase()         {}
func (PushBaseMergedReviewPoint) isPushBase() {}
func (PushBaseSessionStart) isPushBase()      {}
func (PushBaseRoot) isPushBase()              {}

func (b PushBaseReviewPoint) BaseCommit() *string       { return &b.Commit }
func (b PushBaseMergeBase) BaseCommit() *string         { return &b.Commit }
func (b PushBaseMergedReviewPoint) BaseCommit() *string { return &b.Commit }
func (b PushBaseSessionStart) BaseCommit() *string      { return &b.Commit }
func (PushBaseRoot) BaseCommit() *string                { return nil }

// PushCaptureRefusal is why committed work cannot be captured for push
// review. One of PushCaptureRefusalDirtyTracked, PushCaptureRefusalNoHead,
// PushCaptureRefusalGit. CapturePushableCommits returns it as its error.
//
//sumtype:decl
type PushCaptureRefusal interface {
	error
	isPushCaptureRefusal()
}

type PushCaptureRefusalDirtyTracked struct {
	Files []string
}

type PushCaptureRefusalNoHead struct{}

// PushCaptureRefusalGit is Rust's From<anyhow::Error>: a Git failure.
type PushCaptureRefusalGit struct {
	Err error
}

func (PushCaptureRefusalDirtyTracked) isPushCaptureRefusal() {}
func (PushCaptureRefusalNoHead) isPushCaptureRefusal()       {}
func (PushCaptureRefusalGit) isPushCaptureRefusal()          {}

func (r PushCaptureRefusalDirtyTracked) Error() string {
	var text strings.Builder
	text.WriteString("commit or stash these tracked changes first:")
	for _, file := range r.Files {
		text.WriteString("\n  " + file)
	}
	return text.String()
}

func (PushCaptureRefusalNoHead) Error() string { return "the repository has no HEAD commit" }

func (r PushCaptureRefusalGit) Error() string { return r.Err.Error() }

func (r PushCaptureRefusalGit) Unwrap() error { return r.Err }

// CapturePushableCommits captures committed work only, using the last
// reviewed commit within the branch's current merge-base boundary. Its
// error is always a PushCaptureRefusal.
func CapturePushableCommits(runner checkpoint.GitCommandRunner, root string, sessionStartHead string) (PushCapture, error) {
	return CapturePushableCommitsWithMode(runner, root, sessionStartHead, ReviewBaseModeAuto)
}

// CapturePushableCommitsWithMode is CapturePushableCommits with a chosen
// base mode. Its error is always a PushCaptureRefusal.
func CapturePushableCommitsWithMode(runner checkpoint.GitCommandRunner, root string, sessionStartHead string, mode ReviewBaseMode) (PushCapture, error) {
	capture, err := capturePushableCommits(runner, root, sessionStartHead, mode)
	if err == nil {
		return capture, nil
	}
	var refusal PushCaptureRefusal
	if errors.As(err, &refusal) {
		return PushCapture{}, refusal
	}
	return PushCapture{}, PushCaptureRefusalGit{Err: err}
}

func capturePushableCommits(runner checkpoint.GitCommandRunner, root string, sessionStartHead string, mode ReviewBaseMode) (PushCapture, error) {
	status, err := CheckedGit(runner, root, []string{"status", "--porcelain", "--untracked-files=no", "-z"})
	if err != nil {
		return PushCapture{}, err
	}
	entries := bytes.Split(status, []byte{0})
	var files []string
	for index := 0; index < len(entries); index++ {
		entry := entries[index]
		if len(entry) < 4 {
			continue
		}
		files = append(files, captureLossy(entry[3:]))
		// A rename or copy is followed by its original path.
		if slices.ContainsFunc(entry[:2], func(b byte) bool { return b == 'R' || b == 'C' }) {
			index++
		}
	}
	if len(files) > 0 {
		return PushCapture{}, PushCaptureRefusalDirtyTracked{Files: files}
	}
	resolved, err := resolveHead(runner, root)
	if err != nil {
		return PushCapture{}, err
	}
	if resolved == nil {
		return PushCapture{}, PushCaptureRefusalNoHead{}
	}
	head := *resolved
	var base PushBase = PushBaseRoot{}
	if shared, err := mergeBase(runner, root, sessionStartHead, head); err != nil {
		return PushCapture{}, err
	} else if shared != nil {
		base = PushBaseSessionStart{Commit: sessionStartHead}
	}
	origin, err := readOriginBranches(runner, root)
	if err != nil {
		return PushCapture{}, err
	}
	defaultRef, err := origin.defaultBranch(runner, root)
	if err != nil {
		return PushCapture{}, err
	}
	var def *string
	if defaultRef != nil {
		def = &defaultRef.ref
	}
	headRef, err := captureRun(runner, root, []string{"symbolic-ref", "-q", "HEAD"})
	if err != nil {
		return PushCapture{}, err
	}
	if headRef.Status != 0 && headRef.Status != 1 {
		return PushCapture{}, fmt.Errorf("read HEAD branch: %s", captureLossy(headRef.Stderr))
	}
	headRefValid := utf8.Valid(headRef.Stdout)
	branchUTF8 := headRefValid || headRef.Status == 1
	var branch *string
	if headRefValid {
		if name, ok := strings.CutPrefix(strings.TrimSpace(string(headRef.Stdout)), "refs/heads/"); ok {
			branch = &name
		}
	}
	onDefault := branch != nil && (*branch == "main" || *branch == "master" || (defaultRef != nil && defaultRef.branch == *branch))
	originID, err := originURLID(runner, root)
	if err != nil {
		return PushCapture{}, err
	}
	allowStacked := originID != nil && mode.isAuto() && !onDefault && origin.head != nil && branchUTF8
	var reviewScope *string
	if allowStacked {
		reviewScope = originID
	}
	var defaultMB *string
	if def != nil {
		if defaultMB, err = mergeBase(runner, root, head, *def); err != nil {
			return PushCapture{}, err
		}
	}
	if def != nil && defaultMB != nil && *defaultMB != head {
		base = PushBaseMergeBase{DefaultBranch: *def, Commit: *defaultMB}
	}
	boundaryIsStacked := false
	usedStackedBoundary := false
	var boundaryMerge *string
	if allowStacked {
		boundary, found, err := stackedBoundary(runner, root, head, branch, def, defaultMB, *originID, origin)
		if err != nil {
			return PushCapture{}, err
		}
		if found {
			usedStackedBoundary = true
			full, err := hasFullReview(runner, root, boundary.commit)
			if err != nil {
				return PushCapture{}, err
			}
			boundaryIsStacked = !full
			boundaryMerge = boundary.mergeWith
			base = PushBaseMergeBase{DefaultBranch: boundary.reference, Commit: boundary.commit}
		}
	}
	// Git filters the reviewed refs to HEAD's history within the boundary,
	// then keeps the one that every other candidate leads to.
	filters := []string{"--merged=" + head}
	if boundary := base.BaseCommit(); boundary != nil {
		filters = append(filters, "--contains="+*boundary)
	}
	eligible, err := reviewedRefs(runner, root, filters, reviewScope)
	if err != nil {
		return PushCapture{}, err
	}
	if mergeBaseBase, ok := base.(PushBaseMergeBase); ok {
		if _, full := eligible.fullCommits[mergeBaseBase.Commit]; full {
			boundaryIsStacked = false
		}
	}
	commit, err := selectReviewedAncestor(runner, root, &eligible)
	if err != nil {
		return PushCapture{}, err
	}
	if commit != nil && boundaryMerge == nil {
		if mergeBaseBase, ok := base.(PushBaseMergeBase); !ok || mergeBaseBase.Commit != *commit {
			base = PushBaseReviewPoint{Commit: *commit}
		}
	}
	// Reviewed work merged with newer default-branch history: diff from Git's
	// merge of the two, so the reviewer sees only resolutions and later edits.
	var merged, pushReviewWarning *string
	mergedFullCommits := map[string]struct{}{}
	if mergeBaseBase, ok := base.(PushBaseMergeBase); ok {
		eligible, err := reviewedRefs(runner, root, []string{"--merged=" + head, "--no-merged=" + mergeBaseBase.Commit}, reviewScope)
		if err != nil {
			return PushCapture{}, err
		}
		mergedFullCommits = eligible.fullCommits
		var reviewed *string
		if boundaryMerge != nil {
			boundaryCommit := mergeBaseBase.Commit
			reviewed = &boundaryCommit
		} else if reviewed, err = selectReviewedAncestor(runner, root, &eligible); err != nil {
			return PushCapture{}, err
		}
		if reviewed != nil {
			mergeTarget := mergeBaseBase.Commit
			if boundaryMerge != nil {
				mergeTarget = *boundaryMerge
			}
			version, err := checkedGitText(runner, root, []string{"version"})
			if err != nil {
				return PushCapture{}, err
			}
			found, parsed := core.ParseGitVersion(version)
			floor := core.MinimumGitVersion
			versionOK := parsed && core.CompareGitVersions(found, floor) >= 0
			if versionOK {
				tree, err := mergedReviewTree(runner, root, *reviewed, mergeTarget, head)
				if err != nil {
					return PushCapture{}, err
				}
				merged = &tree
			} else if boundaryMerge == nil && !usedStackedBoundary {
				trimmed := strings.TrimSpace(version)
				warning := fmt.Sprintf(
					"Pushed without review: Git %s in %s is older than %d.%d.%d or its version could not be read, so Mjolnir could not separate this merge's new changes from reviewed work. Upgrade Git to review merged work.",
					strings.TrimPrefix(trimmed, "git version "), root, floor[0], floor[1], floor[2])
				pushReviewWarning = &warning
			}
			if boundaryMerge != nil && !versionOK {
				if def == nil {
					panic("stacked boundary has a default branch")
				}
				base = PushBaseMergeBase{DefaultBranch: *def, Commit: mergeTarget}
				boundaryIsStacked = false
				boundaryMerge = nil
			} else if versionOK || !usedStackedBoundary {
				base = PushBaseMergedReviewPoint{
					Commit:        *reviewed,
					MergeBase:     mergeTarget,
					DefaultBranch: mergeBaseBase.DefaultBranch,
				}
			}
		}
	}
	var mergedIn []string
	if mergedBase, ok := base.(PushBaseMergedReviewPoint); ok {
		mergedIn = []string{mergedBase.MergeBase}
	}
	current, err := checkedGitText(runner, root, []string{"rev-parse", "--verify", head + "^{tree}"})
	if err != nil {
		return PushCapture{}, err
	}
	var baseline string
	switch commit := base.BaseCommit(); {
	case merged != nil:
		baseline = *merged
	case pushReviewWarning != nil:
		baseline = current
	case commit != nil:
		if baseline, err = checkedGitText(runner, root, []string{"rev-parse", "--verify", *commit + "^{tree}"}); err != nil {
			return PushCapture{}, err
		}
	default:
		if baseline, err = checkpoint.EmptyTreeID(runner, root); err != nil {
			return PushCapture{}, err
		}
	}
	patch, changed, err := captureDiff(runner, root, baseline, current)
	if err != nil {
		return PushCapture{}, err
	}
	delta := buildDelta(root, &baseline, current, patch, changed, mergedIn, nil)
	if commit := base.BaseCommit(); commit != nil {
		baseCommit := *commit
		delta.BaseCommit = &baseCommit
	}
	delta.PushReviewWarning = pushReviewWarning
	headCommit := head
	delta.HeadCommit = &headCommit
	var stackedBase bool
	switch base := base.(type) {
	case PushBaseReviewPoint:
		_, full := eligible.fullCommits[base.Commit]
		stackedBase = !full
	case PushBaseMergeBase:
		stackedBase = boundaryIsStacked
	case PushBaseMergedReviewPoint:
		_, full := mergedFullCommits[base.Commit]
		stackedBase = boundaryIsStacked || (boundaryMerge == nil && !full)
	case PushBaseSessionStart, PushBaseRoot:
		stackedBase = false
	}
	var stacked *string
	if stackedBase {
		stacked = originID
	}
	delta.Stacked = stacked
	var kind string
	switch base := base.(type) {
	case PushBaseReviewPoint:
		kind = "review point"
	case PushBaseMergeBase:
		kind = "merge base with " + base.DefaultBranch
	case PushBaseMergedReviewPoint:
		if boundaryMerge != nil {
			target := "default branch"
			if def != nil {
				target = *def
			}
			kind = "merge base with " + base.DefaultBranch + " merged with " + target
		} else {
			kind = "review point merged with " + base.DefaultBranch
		}
	case PushBaseSessionStart:
		kind = "session start"
	case PushBaseRoot:
		kind = "no shared history"
	}
	if stacked != nil {
		switch base.(type) {
		case PushBaseMergeBase, PushBaseMergedReviewPoint:
			kind += " (stacked)"
		default:
		}
	}
	delta.BaseKind = &kind
	return PushCapture{Delta: delta, Base: base, HeadCommit: head, Stacked: stacked}, nil
}

// mergedReviewTree is the tree Git makes by merging the reviewed point with
// default-branch work, as the base for reviewing head.
//
// A text conflict leaves markers in that tree, so the diff to head shows its
// resolution. A binary, modify/delete or submodule conflict leaves one
// side's version instead; when head resolved it to that same version, the
// diff would show nothing. Such paths are removed from the base, so the
// reviewer sees each in full.
func mergedReviewTree(runner checkpoint.GitCommandRunner, root, reviewed, mergeBaseCommit, head string) (string, error) {
	output, err := captureRun(runner, root, []string{
		"merge-tree", "--write-tree", "--allow-unrelated-histories", "--no-messages", "--name-only", "-z",
		reviewed, mergeBaseCommit,
	})
	if err != nil {
		return "", err
	}
	// Status 1 means conflicts; the tree is still written.
	if output.Status != 0 && output.Status != 1 {
		return "", fmt.Errorf("git merge-tree failed with status %d: %s", output.Status, captureLossy(output.Stderr))
	}
	// Paths are raw bytes: a file name need not be UTF-8.
	var fields [][]byte
	for _, field := range bytes.Split(output.Stdout, []byte{0}) {
		if len(field) > 0 {
			fields = append(fields, field)
		}
	}
	if len(fields) == 0 {
		return "", errors.New("git merge-tree printed no tree id")
	}
	tree, err := captureFromUTF8(fields[0])
	if err != nil {
		return "", err
	}
	var conflicted []string
	for _, field := range fields[1:] {
		path, err := core.FromGitBytes(field)
		if err != nil {
			return "", err
		}
		conflicted = append(conflicted, path)
	}
	slices.Sort(conflicted)
	conflicted = slices.Compact(conflicted)
	if len(conflicted) == 0 {
		return tree, nil
	}
	mergedEntries, err := treeEntries(runner, root, tree, conflicted)
	if err != nil {
		return "", err
	}
	resolved, err := treeEntries(runner, root, head, conflicted)
	if err != nil {
		return "", err
	}
	var hidden []string
	for _, path := range conflicted {
		inMerge, mergedHas := mergedEntries[path]
		inHead, headHas := resolved[path]
		if mergedHas == headHas && bytes.Equal(inMerge, inHead) {
			hidden = append(hidden, path)
		}
	}
	if len(hidden) == 0 {
		return tree, nil
	}
	return checkpoint.TreeWithoutPaths(runner, root, tree, hidden)
}

// treeEntries is the mode and object of each of paths (sorted, as Rust's
// BTreeSet) that treeIsh holds, keyed by path.
func treeEntries(runner checkpoint.GitCommandRunner, root, treeIsh string, paths []string) (map[string][]byte, error) {
	arguments := append([]string{"--literal-pathspecs", "ls-tree", "-r", "-z", treeIsh, "--"}, paths...)
	output, err := runner.Run(root, &checkpoint.GitCommand{Arguments: arguments})
	if err != nil {
		return nil, err
	}
	if output.Status != 0 {
		return nil, fmt.Errorf("git ls-tree failed with status %d: %s", output.Status, captureLossy(output.Stderr))
	}
	entries := map[string][]byte{}
	for _, record := range bytes.Split(output.Stdout, []byte{0}) {
		tab := bytes.IndexByte(record, '\t')
		if tab < 0 {
			continue
		}
		path, err := core.FromGitBytes(record[tab+1:])
		if err != nil {
			return nil, err
		}
		entries[path] = slices.Clone(record[:tab])
	}
	return entries, nil
}

// originBranches are the refs of a checkout that hold origin's branches.
// Origin's fetch refspecs decide which remote-tracking refs those are
// (core.TrackedBranch), not the path `refs/remotes/origin/`: a checkout can
// fetch origin elsewhere under `refs/remotes/`, leaving stale refs at that
// path, and a remote named, for example, origin/fork writes under it (#3013).
type originBranches struct {
	// tracked are the refs that hold one of origin's branches and a commit,
	// in Git's order by name.
	tracked []branchRef
	// head is the one of tracked that origin's cached HEAD names
	// (core.CachedRemoteHead), when the name is UTF-8 text; nil otherwise.
	head *branchRef
}

// branchRef is a ref that holds a branch, with the commit it held when listed.
type branchRef struct {
	ref, branch, commit string
}

func readOriginBranches(runner checkpoint.GitCommandRunner, root string) (originBranches, error) {
	output, err := captureRun(runner, root, core.FetchRefspecsArgs())
	if err != nil {
		return originBranches{}, err
	}
	specs, err := core.ParseFetchRefspecs(&core.CommandOutput{Status: output.Status, Stdout: output.Stdout, Stderr: output.Stderr})
	if err != nil {
		return originBranches{}, err
	}
	if len(specs["origin"]) == 0 {
		return originBranches{}, nil
	}
	// A broken symref is left out, with a warning on standard error.
	listed, err := CheckedGit(runner, root, []string{
		"for-each-ref", "--format=%(refname)%00%(symref)%00%(objecttype)%00%(objectname)", "refs/remotes/",
	})
	if err != nil {
		return originBranches{}, err
	}
	var branches originBranches
	var headTarget string
	for _, line := range bytes.Split(listed, []byte{'\n'}) {
		fields := strings.Split(string(line), "\x00")
		if len(fields) != 4 {
			continue
		}
		name, symref, kind, commit := fields[0], fields[1], fields[2], fields[3]
		if symref != "" {
			if _, ok := core.CachedRemoteHead(specs, "origin", symref); ok && name == "refs/remotes/origin/HEAD" && utf8.ValidString(symref) {
				headTarget = symref
			}
			continue
		}
		if kind != "commit" {
			continue
		}
		if tracked, ok := core.TrackedBranch(specs, "origin", name); ok {
			branches.tracked = append(branches.tracked, branchRef{ref: name, branch: tracked, commit: commit})
		}
	}
	if index := slices.IndexFunc(branches.tracked, func(r branchRef) bool { return r.ref == headTarget }); index >= 0 {
		branches.head = &branches.tracked[index]
	}
	return branches, nil
}

// holding is the ref that holds origin's branch: Git's own name for it,
// `refs/remotes/origin/<branch>`, when two refspecs write the branch to two
// refs, else the first by name; nil when none does.
func (o originBranches) holding(branch string) *branchRef {
	var found *branchRef
	for index := range o.tracked {
		candidate := &o.tracked[index]
		if candidate.branch != branch {
			continue
		}
		if candidate.ref == "refs/remotes/origin/"+branch {
			return candidate
		}
		if found == nil {
			found = candidate
		}
	}
	return found
}

// defaultBranch is origin's default branch, or the first of the usual
// default branches that exists, origin's before the local ones; nil when
// there is none.
func (o originBranches) defaultBranch(runner checkpoint.GitCommandRunner, root string) (*branchRef, error) {
	if o.head != nil {
		return o.head, nil
	}
	for _, branch := range []string{"main", "master"} {
		if held := o.holding(branch); held != nil {
			return held, nil
		}
	}
	for _, branch := range []string{"main", "master"} {
		commit, err := resolveCommit(runner, root, "refs/heads/"+branch)
		if err != nil {
			return nil, err
		}
		if commit != nil {
			return &branchRef{ref: "refs/heads/" + branch, branch: branch, commit: *commit}, nil
		}
	}
	return nil, nil
}

// CommitLandedOnRemoteDefault reports whether revision is part of origin's
// confirmed default branch (originBranches.head) as last fetched locally
// and is already excluded from capture's diff range. It reads only local refs
// and does not fetch; without a confirmed default branch it returns (false, nil)
// rather than guessing between origin/main and origin/master, and an empty,
// option-like, or unreachable revision returns (false, nil).
func CommitLandedOnRemoteDefault(runner checkpoint.GitCommandRunner, root, revision string, capture PushCapture) (bool, error) {
	if revision == "" || strings.HasPrefix(revision, "-") || capture.HeadCommit == "" {
		return false, nil
	}
	origin, err := readOriginBranches(runner, root)
	if err != nil || origin.head == nil {
		return false, err
	}
	resolved, err := resolveCommit(runner, root, revision)
	if err != nil || resolved == nil {
		return false, err
	}
	landed, err := isAncestor(runner, root, *resolved, origin.head.ref)
	if err != nil || !landed {
		return false, err
	}
	return commitExcludedFromCapture(runner, root, *resolved, capture)
}

// commitExcludedFromCapture prevents clearing declined findings when capture
// includes any commit shared with commit's history outside its already-excluded
// baseline (for example re-reviewing HEAD, an ancestor, or a merged sibling
// branch right after landing when capture falls back to the session-start
// base). Every shared commit in the DAG lies at or below a maximal common
// ancestor returned by `git merge-base --all`.
func commitExcludedFromCapture(runner checkpoint.GitCommandRunner, root, commit string, capture PushCapture) (bool, error) {
	output, err := captureRun(runner, root, []string{"merge-base", "--all", commit, capture.HeadCommit})
	if err != nil {
		return false, err
	}
	switch output.Status {
	case 0:
	case 1:
		return true, nil
	default:
		return false, fmt.Errorf("find shared commits: %s", captureLossy(output.Stderr))
	}
	var excluded []string
	if base := capture.Base.BaseCommit(); base != nil {
		excluded = append(excluded, *base)
	}
	if capture.Delta.PushReviewWarning == nil {
		excluded = append(excluded, capture.Delta.MergedIn...)
	}
	for _, shared := range strings.Fields(string(output.Stdout)) {
		covered := false
		for _, boundary := range excluded {
			inBoundary, err := isAncestor(runner, root, shared, boundary)
			if err != nil {
				return false, err
			}
			if inBoundary {
				covered = true
				break
			}
		}
		if !covered {
			return false, nil
		}
	}
	return true, nil
}

func treeOf(runner checkpoint.GitCommandRunner, root, commit string) (string, error) {
	return checkedGitText(runner, root, []string{"rev-parse", "--verify", commit + "^{tree}"})
}

func hasFullReview(runner checkpoint.GitCommandRunner, root, commit string) (bool, error) {
	tree, err := treeOf(runner, root, commit)
	if err != nil {
		return false, err
	}
	recorded, err := checkedGitText(runner, root, []string{"for-each-ref", "--format=%(objectname)", "refs/mj/reviewed/" + tree})
	if err != nil {
		return false, err
	}
	return slices.Contains(captureLines(recorded), commit), nil
}

func hasFullOrOverride(runner checkpoint.GitCommandRunner, root, commit string) (bool, error) {
	tree, err := treeOf(runner, root, commit)
	if err != nil {
		return false, err
	}
	recorded, err := checkedGitText(runner, root, []string{
		"for-each-ref", "--format=%(refname)", "refs/mj/reviewed/" + tree, "refs/mj/overridden/" + tree,
	})
	if err != nil {
		return false, err
	}
	return recorded != "", nil
}

func isAncestor(runner checkpoint.GitCommandRunner, root, a, b string) (bool, error) {
	result, err := captureRun(runner, root, []string{"merge-base", "--is-ancestor", a, b})
	if err != nil {
		return false, err
	}
	switch result.Status {
	case 0:
		return true, nil
	case 1:
		return false, nil
	}
	return false, fmt.Errorf("check ancestry: %s", captureLossy(result.Stderr))
}

func isASCIIAlpha(b byte) bool { return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' }

// isNonRelativeRemoteURL is whether a remote URL names the same place from
// every directory: a relative path would name another repository when the
// checkout moves.
func isNonRelativeRemoteURL(url string) bool {
	if strings.HasPrefix(url, "file://") {
		return strings.HasPrefix(url, "file:///")
	}
	if strings.HasPrefix(url, "/") {
		return true
	}
	if len(url) >= 2 && isASCIIAlpha(url[0]) && url[1] == ':' {
		return len(url) > 2 && (url[2] == '/' || url[2] == '\\')
	}
	if scheme, _, ok := strings.Cut(url, "://"); ok {
		valid := scheme != "" && isASCIIAlpha(scheme[0])
		for index := 1; valid && index < len(scheme); index++ {
			c := scheme[index]
			valid = isASCIIAlpha(c) || c >= '0' && c <= '9' || c == '+' || c == '.' || c == '-'
		}
		if valid {
			return true
		}
	}
	host, path, ok := strings.Cut(url, ":")
	return ok && host != "" && path != "" && !strings.ContainsAny(host, "/\\")
}

// windowsLocalDestination recognizes only unambiguous local drive and UNC
// paths. It is used only on Windows; every other destination stays byte-exact.
func windowsLocalDestination(value string) (string, bool) {
	if value == "" || strings.ContainsAny(value, "\r\n") {
		return "", false
	}
	drive := len(value) >= 3 && isASCIIAlpha(value[0]) && value[1] == ':' && (value[2] == '/' || value[2] == '\\')
	if drive && strings.HasPrefix(value[1:], "://") {
		return "", false
	}
	unc := len(value) >= 2 && (value[0] == '/' || value[0] == '\\') && (value[1] == '/' || value[1] == '\\')
	if !drive && !unc {
		return "", false
	}
	normalized := strings.ReplaceAll(value, `\`, "/")
	for strings.Contains(normalized, "//") {
		normalized = strings.ReplaceAll(normalized, "//", "/")
	}
	parts := strings.Split(strings.TrimPrefix(normalized, "/"), "/")
	check := normalized
	if drive {
		check = normalized[2:]
	}
	if strings.ContainsAny(check, `:?*`) {
		return "", false
	}
	if unc {
		if len(parts) < 2 || parts[0] == "" || parts[1] == "" || parts[0] == "?" || parts[0] == "." {
			return "", false
		}
	}
	for _, part := range parts {
		if part == "." || part == ".." {
			return "", false
		}
	}
	if unc {
		return "unc:/" + normalized, true
	}
	return "drive:" + normalized, true
}

func sameWindowsLocalDestination(first, second string) bool {
	a, ok := windowsLocalDestination(first)
	if !ok {
		return false
	}
	b, ok := windowsLocalDestination(second)
	return ok && a == b
}

// originURLID names origin by a hash of its URL when fetch and push agree
// on one non-relative URL; nil otherwise.
func originURLID(runner checkpoint.GitCommandRunner, root string) (*string, error) {
	fetch, err := captureRun(runner, root, []string{"remote", "get-url", "--all", "--", "origin"})
	if err != nil {
		return nil, err
	}
	push, err := captureRun(runner, root, []string{"remote", "get-url", "--push", "--all", "--", "origin"})
	if err != nil {
		return nil, err
	}
	if fetch.Status != 0 || push.Status != 0 || !utf8.Valid(fetch.Stdout) || !utf8.Valid(push.Stdout) {
		return nil, nil
	}
	url := strings.TrimRight(string(fetch.Stdout), "\r\n")
	pushURL := strings.TrimRight(string(push.Stdout), "\r\n")
	if strings.ContainsAny(url, "\r\n") || strings.ContainsAny(pushURL, "\r\n") {
		return nil, nil
	}
	windowsLocal := runtime.GOOS == "windows" && sameWindowsLocalDestination(url, pushURL)
	if !bytes.Equal(fetch.Stdout, push.Stdout) && !windowsLocal {
		return nil, nil
	}
	if !isNonRelativeRemoteURL(url) && !windowsLocal {
		return nil, nil
	}
	output, err := runner.Run(root, &checkpoint.GitCommand{
		Arguments: []string{"hash-object", "--stdin"},
		Stdin:     []byte(url),
	})
	if err != nil {
		return nil, err
	}
	if output.Status != 0 {
		return nil, fmt.Errorf("hash remote URL: %s", captureLossy(output.Stderr))
	}
	text, err := captureFromUTF8(output.Stdout)
	if err != nil {
		return nil, err
	}
	id := strings.TrimSpace(text)
	if err := checkpoint.ValidateReviewRemoteID(id); err != nil {
		return nil, err
	}
	return &id, nil
}

// stackedBoundaryResult is the published branch a stacked review starts
// after: its ref, the boundary commit, and the default-branch merge base to
// merge it with when the stack was merged with newer default work.
type stackedBoundaryResult struct {
	reference string
	commit    string
	mergeWith *string
}

// stackedBoundary finds the published prerequisite of head, if one bounds
// its work; found is false when none does.
func stackedBoundary(runner checkpoint.GitCommandRunner, root, head string, branch, def, defaultMB *string, remoteID string, origin originBranches) (stackedBoundaryResult, bool, error) {
	none := stackedBoundaryResult{}
	overrides, err := checkedGitText(runner, root, []string{
		"for-each-ref", "--merged=" + head, "--format=%(objectname)",
		"refs/mj/overridden/", "refs/mj/overridden-stacked/" + remoteID + "/",
	})
	if err != nil {
		return none, false, err
	}
	var unbaselined []string
	for _, commit := range captureLines(overrides) {
		if defaultMB != nil {
			ancestor, err := isAncestor(runner, root, commit, *defaultMB)
			if err != nil {
				return none, false, err
			}
			if ancestor {
				continue
			}
		}
		tree, err := treeOf(runner, root, commit)
		if err != nil {
			return none, false, err
		}
		recorded, err := checkedGitText(runner, root, []string{
			"for-each-ref", "--format=%(objectname)",
			"refs/mj/reviewed/" + tree, "refs/mj/reviewed-stacked/" + remoteID + "/" + tree,
		})
		if err != nil {
			return none, false, err
		}
		if !slices.Contains(captureLines(recorded), commit) {
			unbaselined = append(unbaselined, commit)
		}
	}
	excluded := map[string]struct{}{}
	if len(unbaselined) > 0 {
		args := []string{"for-each-ref", "--format=%(refname)"}
		for _, commit := range unbaselined {
			args = append(args, "--contains="+commit)
		}
		args = append(args, "refs/remotes/")
		listed, err := CheckedGit(runner, root, args)
		if err != nil {
			return none, false, err
		}
		for _, line := range bytes.Split(listed, []byte{'\n'}) {
			if len(line) > 0 {
				excluded[string(line)] = struct{}{}
			}
		}
	}
	type remoteRef struct{ name, oid string }
	var remote []remoteRef
	for _, tracked := range origin.tracked {
		if branch != nil && tracked.branch == *branch {
			continue
		}
		if _, skip := excluded[tracked.ref]; !skip {
			remote = append(remote, remoteRef{name: tracked.ref, oid: tracked.commit})
		}
	}
	if len(remote) == 0 {
		return none, false, nil
	}
	var input strings.Builder
	for _, ref := range remote {
		input.WriteString("^" + ref.oid + "\n")
	}
	output, err := runner.Run(root, &checkpoint.GitCommand{
		Arguments: []string{"rev-list", "--stdin", "--boundary", head},
		Stdin:     []byte(input.String()),
	})
	if err != nil {
		return none, false, err
	}
	if output.Status != 0 {
		return none, false, fmt.Errorf("find stacked boundary: %s", captureLossy(output.Stderr))
	}
	listing, err := captureFromUTF8(output.Stdout)
	if err != nil {
		return none, false, err
	}
	var mergeWith *string
	var boundary string
	if !slices.ContainsFunc(captureLines(listing), func(line string) bool { return !strings.HasPrefix(line, "-") }) {
		if def != nil {
			ancestor, err := isAncestor(runner, root, head, *def)
			if err != nil {
				return none, false, err
			}
			if ancestor {
				return none, false, nil
			}
		}
		boundary = head
	} else {
		boundarySet := map[string]struct{}{}
		for _, line := range captureLines(listing) {
			if commit, ok := strings.CutPrefix(line, "-"); ok {
				boundarySet[commit] = struct{}{}
			}
		}
		if len(boundarySet) == 0 {
			return none, false, nil
		}
		boundaries := make([]string, 0, len(boundarySet))
		for commit := range boundarySet {
			boundaries = append(boundaries, commit)
		}
		slices.Sort(boundaries)
		independentText, err := checkedGitText(runner, root, append([]string{"merge-base", "--independent"}, boundaries...))
		if err != nil {
			return none, false, err
		}
		independent := captureLines(independentText)
		var nonDefault []string
		for _, c := range independent {
			if def != nil {
				ancestor, err := isAncestor(runner, root, c, *def)
				if err != nil {
					return none, false, err
				}
				if ancestor {
					continue
				}
			}
			nonDefault = append(nonDefault, c)
		}
		if len(nonDefault) == 0 {
			return none, false, nil
		}
		if len(independent) == 1 {
			boundary = nonDefault[0]
		} else {
			var qualifying []string
			for _, c := range nonDefault {
				refs, err := reviewedRefs(runner, root, []string{"--merged=" + head, "--no-merged=" + c}, &remoteID)
				if err != nil {
					return none, false, err
				}
				refs.selected = nil
				r, err := selectReviewedAncestor(runner, root, &refs)
				if err != nil {
					return none, false, err
				}
				if r == nil {
					continue
				}
				all := true
				for _, o := range independent {
					if o == c {
						continue
					}
					ancestor, err := isAncestor(runner, root, o, *r)
					if err != nil {
						return none, false, err
					}
					if !ancestor {
						all = false
						break
					}
				}
				if all {
					qualifying = append(qualifying, c)
				}
			}
			switch {
			case len(qualifying) == 1:
				boundary = qualifying[0]
			case len(qualifying) == 0 && len(nonDefault) == 1 && defaultMB != nil:
				candidate := nonDefault[0]
				mb := *defaultMB
				for _, other := range independent {
					if other == candidate {
						continue
					}
					ancestor, err := isAncestor(runner, root, other, mb)
					if err != nil {
						return none, false, err
					}
					if !ancestor {
						return none, false, nil
					}
				}
				refs, err := reviewedRefs(runner, root, []string{"--merged=" + head, "--no-merged=" + mb}, &remoteID)
				if err != nil {
					return none, false, err
				}
				for _, reviewed := range refs.commits {
					if reviewed == candidate {
						continue
					}
					ancestor, err := isAncestor(runner, root, candidate, reviewed)
					if err != nil {
						return none, false, err
					}
					if ancestor {
						return none, false, nil
					}
				}
				mergeWith = &mb
				boundary = candidate
			default:
				return none, false, nil
			}
		}
	}
	containingText, err := CheckedGit(runner, root, []string{
		"for-each-ref", "--format=%(refname)", "--contains=" + boundary, "refs/remotes/",
	})
	if err != nil {
		return none, false, err
	}
	containing := map[string]struct{}{}
	for _, line := range bytes.Split(containingText, []byte{'\n'}) {
		if len(line) > 0 {
			containing[string(line)] = struct{}{}
		}
	}
	type candidateRef struct {
		notBoundary bool
		name        string
	}
	var matching []candidateRef
	for _, ref := range remote {
		if _, ok := containing[ref.name]; ok {
			matching = append(matching, candidateRef{notBoundary: ref.oid != boundary, name: ref.name})
		}
	}
	if len(matching) == 0 {
		return none, false, nil
	}
	first := slices.MinFunc(matching, func(left, right candidateRef) int {
		if left.notBoundary != right.notBoundary {
			if !left.notBoundary {
				return -1
			}
			return 1
		}
		return strings.Compare(left.name, right.name)
	})
	return stackedBoundaryResult{reference: captureLossy([]byte(first.name)), commit: boundary, mergeWith: mergeWith}, true, nil
}

// mergeBase is the best common ancestor of two commits, or nil when they
// share no history.
func mergeBase(runner checkpoint.GitCommandRunner, root, one, other string) (*string, error) {
	output, err := captureRun(runner, root, []string{"merge-base", one, other})
	if err != nil {
		return nil, err
	}
	switch output.Status {
	case 0:
		text, err := captureFromUTF8(output.Stdout)
		if err != nil {
			return nil, err
		}
		base := strings.TrimSpace(text)
		return &base, nil
	case 1:
		return nil, nil
	}
	return nil, fmt.Errorf("find a merge base: %s", captureLossy(output.Stderr))
}

// CheckedGit runs git in root and returns its standard output, failing
// when git exits unsuccessfully.
func CheckedGit(runner checkpoint.GitCommandRunner, root string, args []string) ([]byte, error) {
	output, err := captureRun(runner, root, args)
	if err != nil {
		return nil, err
	}
	if output.Status != 0 {
		return nil, fmt.Errorf("git %s: %s", strings.Join(args, " "), captureLossy(output.Stderr))
	}
	return output.Stdout, nil
}

// SetReviewBase makes revision the base of the next push review of root.
// The commit's tree must already be recorded as reviewed or overridden,
// which is what lets the agent move the base only to work a review has
// seen. Returns the commit and tree.
func SetReviewBase(runner checkpoint.GitCommandRunner, root string, revision string) (commit string, tree string, err error) {
	if revision == "" || strings.HasPrefix(revision, "-") {
		return "", "", fmt.Errorf("%s is not a commit; pass a commit hash from a review verdict", strconv.Quote(revision))
	}
	resolve := func(suffix string) (string, error) {
		resolved, err := checkedGitText(runner, root, []string{"rev-parse", "--verify", "--quiet", revision + suffix})
		if err != nil {
			return "", fmt.Errorf("%s is not a commit in %s; pass a commit hash from a review verdict", revision, root)
		}
		return resolved, nil
	}
	if commit, err = resolve("^{commit}"); err != nil {
		return "", "", err
	}
	if tree, err = resolve("^{tree}"); err != nil {
		return "", "", err
	}
	recorded, err := checkedGitText(runner, root, []string{
		"for-each-ref", "--format=%(refname)", "refs/mj/reviewed/" + tree, "refs/mj/overridden/" + tree,
	})
	if err != nil {
		return "", "", err
	}
	var stacked *string
	if recorded == "" {
		remoteID, err := originURLID(runner, root)
		if err != nil {
			return "", "", err
		}
		if remoteID != nil {
			refs, err := checkedGitText(runner, root, []string{
				"for-each-ref", "--format=%(refname)",
				"refs/mj/reviewed-stacked/" + *remoteID + "/" + tree,
				"refs/mj/overridden-stacked/" + *remoteID + "/" + tree,
			})
			if err != nil {
				return "", "", err
			}
			if refs != "" {
				stacked = remoteID
			}
		}
		if stacked == nil {
			otherRefs, err := checkedGitText(runner, root, []string{
				"for-each-ref", "--format=%(refname)",
				"refs/mj/reviewed-stacked/*/" + tree,
				"refs/mj/overridden-stacked/*/" + tree,
			})
			if err != nil {
				return "", "", err
			}
			if otherRefs != "" {
				return "", "", fmt.Errorf("commit %s was only reviewed as a stacked baseline for a different remote URL; call request_review with base: \"default\" or restore the matching origin URL", commit)
			}
			return "", "", fmt.Errorf("commit %s was never reviewed or overridden in %s; call request_review first, then call set_baseline once the verdict is clean or you have overridden it", commit, root)
		}
	}
	if err := RecordReviewBaseWithScope(runner, root, tree, commit, stacked); err != nil {
		return "", "", err
	}
	return commit, tree, nil
}

// RecordReviewBase records a clean review or an accepted explicit baseline
// in one transaction.
func RecordReviewBase(runner checkpoint.GitCommandRunner, root, tree, commit string) error {
	return RecordReviewBaseWithScope(runner, root, tree, commit, nil)
}

// RecordReviewBaseWithScope is RecordReviewBase for a stacked review when
// stacked names the remote it is scoped to.
func RecordReviewBaseWithScope(runner checkpoint.GitCommandRunner, root, tree, commit string, stacked *string) error {
	tier := "reviewed"
	if stacked != nil {
		if err := checkpoint.ValidateReviewRemoteID(*stacked); err != nil {
			return err
		}
		tier = "reviewed-stacked/" + *stacked
	}
	selected, err := worktreeReviewBaseRef(runner, root, stacked)
	if err != nil {
		return err
	}
	output, err := runner.Run(root, &checkpoint.GitCommand{
		Arguments: []string{"update-ref", "--stdin"},
		Stdin:     []byte(fmt.Sprintf("update refs/mj/%s/%s %s\nupdate %s %s\n", tier, tree, commit, selected, commit)),
	})
	if err != nil {
		return err
	}
	if output.Status != 0 {
		return fmt.Errorf("set the review base: %s", captureLossy(output.Stderr))
	}
	return nil
}

func worktreeReviewBaseRef(runner checkpoint.GitCommandRunner, root string, remoteID *string) (string, error) {
	scope, err := checkpoint.SessionStartScope(runner, root)
	if err != nil {
		return "", err
	}
	if remoteID != nil {
		return checkpoint.PushReviewBaseStackedRef(scope, *remoteID)
	}
	return checkpoint.PushReviewBaseRef(scope), nil
}

// ReviewedRefs (Rust's private struct keeps its name: the function
// reviewed_refs takes reviewedRefs) are reviewed commits and the tip of
// this worktree's selected bases among them.
type ReviewedRefs struct {
	commits []string
	// fullCommits are the commits a full review recorded.
	fullCommits map[string]struct{}
	selected    *string
}

// reviewedRefs is the reviewed commits and this worktree's selected bases
// matching the given for-each-ref filters. A remote ID adds the stacked
// reviews of that remote.
func reviewedRefs(runner checkpoint.GitCommandRunner, root string, filters []string, remoteID *string) (ReviewedRefs, error) {
	fullSelected, err := worktreeReviewBaseRef(runner, root, nil)
	if err != nil {
		return ReviewedRefs{}, err
	}
	var stackedSelected *string
	if remoteID != nil {
		name, err := worktreeReviewBaseRef(runner, root, remoteID)
		if err != nil {
			return ReviewedRefs{}, err
		}
		stackedSelected = &name
	}
	args := []string{"for-each-ref", "--format=%(objectname) %(refname)"}
	args = append(args, filters...)
	args = append(args, "refs/mj/reviewed/", fullSelected)
	if remoteID != nil {
		args = append(args, "refs/mj/reviewed-stacked/"+*remoteID+"/")
	}
	if stackedSelected != nil {
		args = append(args, *stackedSelected)
	}
	refs := ReviewedRefs{fullCommits: map[string]struct{}{}}
	var selected []string
	listed, err := checkedGitText(runner, root, args)
	if err != nil {
		return ReviewedRefs{}, err
	}
	for _, line := range captureLines(listed) {
		commit, name, ok := strings.Cut(line, " ")
		if !ok {
			return ReviewedRefs{}, errors.New("read the reviewed ref's name")
		}
		refs.commits = append(refs.commits, commit)
		if strings.HasPrefix(name, "refs/mj/reviewed/") || name == fullSelected {
			refs.fullCommits[commit] = struct{}{}
		}
		if name == fullSelected || (stackedSelected != nil && *stackedSelected == name) {
			selected = append(selected, commit)
		}
	}
	if len(selected) > 0 {
		independent, err := checkedGitText(runner, root, append([]string{"merge-base", "--independent"}, selected...))
		if err != nil {
			return ReviewedRefs{}, err
		}
		if tips := captureLines(independent); len(tips) == 1 {
			refs.selected = &tips[0]
		}
	}
	return refs, nil
}

// selectReviewedAncestor advances when every candidate leads to one
// reviewed commit. When reviewed histories are incomparable, it retains the
// worktree's eligible selected base.
func selectReviewedAncestor(runner checkpoint.GitCommandRunner, root string, candidates *ReviewedRefs) (*string, error) {
	if len(candidates.commits) == 0 {
		return nil, nil
	}
	tips, err := checkedGitText(runner, root, append([]string{"merge-base", "--independent"}, candidates.commits...))
	if err != nil {
		return nil, err
	}
	if lines := captureLines(tips); len(lines) == 1 {
		return &lines[0], nil
	}
	return candidates.selected, nil
}

// LaterReviewBase is the newest reviewed commit after revision in HEAD's
// history, with its tree; found is false when there is none.
func LaterReviewBase(runner checkpoint.GitCommandRunner, root string, revision string) (commit string, tree string, found bool, err error) {
	if revision == "" || strings.HasPrefix(revision, "-") {
		return "", "", false, errors.New("invalid review commit")
	}
	if commit, err = checkedGitText(runner, root, []string{"rev-parse", "--verify", revision + "^{commit}"}); err != nil {
		return "", "", false, err
	}
	head, err := checkedGitText(runner, root, []string{"rev-parse", "HEAD"})
	if err != nil {
		return "", "", false, err
	}
	remoteID, err := originURLID(runner, root)
	if err != nil {
		return "", "", false, err
	}
	full, err := hasFullOrOverride(runner, root, commit)
	if err != nil {
		return "", "", false, err
	}
	var scope *string
	if !full {
		scope = remoteID
	}
	later, err := reviewedRefs(runner, root, []string{"--contains=" + commit, "--merged=" + head}, scope)
	if err != nil {
		return "", "", false, err
	}
	candidate, err := selectReviewedAncestor(runner, root, &later)
	if err != nil {
		return "", "", false, err
	}
	if candidate == nil || *candidate == commit {
		return "", "", false, nil
	}
	if tree, err = checkedGitText(runner, root, []string{"rev-parse", *candidate + "^{tree}"}); err != nil {
		return "", "", false, err
	}
	return *candidate, tree, true, nil
}

func checkedGitText(runner checkpoint.GitCommandRunner, root string, args []string) (string, error) {
	output, err := CheckedGit(runner, root, args)
	if err != nil {
		return "", err
	}
	text, err := captureFromUTF8(output)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(text), nil
}

func captureDiff(runner checkpoint.GitCommandRunner, root, baseline, current string) (string, []core.FileLineChange, error) {
	patch, err := checkpoint.DiffBetweenTrees(runner, root, &baseline, current)
	if err != nil {
		return "", nil, fmt.Errorf("diff the captured trees of %s: %w", root, err)
	}
	numstat, err := checkpoint.NumstatBetweenTrees(runner, root, baseline, current)
	if err != nil {
		return "", nil, fmt.Errorf("count the changed lines of %s: %w", root, err)
	}
	return patch, parseNumstat(numstat), nil
}

func buildDelta(root string, baselineTree *string, currentTree string, patch string, files []core.FileLineChange, mergedIn []string, unattributed *string) core.RepoDelta {
	summary := review.RawDiffSummaryFromPatch(patch)
	return core.RepoDelta{
		Root:         root,
		BaselineTree: baselineTree,
		CurrentTree:  currentTree,
		Patch:        review.BoundReviewSection(patch, review.ReviewCaptureDiffLimit, "workspace diff"),
		Diffstat:     summary.Diffstat(),
		ChangedLines: summary.ChangedLineCount(),
		Files:        files,
		MergedIn:     mergedIn,
		Unattributed: unattributed,
		Stacked:      nil,
	}
}

// CaptureOverrideTree pins the commit before reading its tree. The index
// and worktree may already contain fixes from partial review results.
func CaptureOverrideTree(runner checkpoint.GitCommandRunner, root string) (head, tree string, err error) {
	resolved, err := resolveHead(runner, root)
	if err != nil {
		return "", "", err
	}
	if resolved == nil {
		return "", "", PushCaptureRefusalNoHead{}
	}
	tree, err = treeOf(runner, root, *resolved)
	return *resolved, tree, err
}

// resolveHead is the commit HEAD names, or nil on an unborn branch.
func resolveHead(git checkpoint.GitCommandRunner, repository string) (*string, error) {
	return resolveCommit(git, repository, "HEAD")
}

func resolveCommit(git checkpoint.GitCommandRunner, repository, reference string) (*string, error) {
	output, err := captureRun(git, repository, []string{"rev-parse", "--verify", "--quiet", reference + "^{commit}"})
	if err != nil {
		return nil, err
	}
	switch output.Status {
	case 0:
		commit := strings.TrimSpace(captureLossy(output.Stdout))
		return &commit, nil
	case 1:
		return nil, nil
	}
	return nil, fmt.Errorf("resolving %s of %s failed with status %d: %s",
		reference, repository, output.Status, strings.TrimSpace(captureLossy(output.Stderr)))
}

// captureRun is Rust's review::capture::run (prefixed: acp's run keeps the
// name). It runs one Git command in repository with no input.
func captureRun(git checkpoint.GitCommandRunner, repository string, arguments []string) (checkpoint.GitOutput, error) {
	return git.Run(repository, &checkpoint.GitCommand{Arguments: append([]string(nil), arguments...)})
}

// parseNumstat reads `git diff-tree --numstat -z -M` output: `added\tdeleted\tpath\0`
// per file, or `added\tdeleted\t\0old path\0new path\0` for a rename or copy,
// with `-` for both counts on a binary file.
func parseNumstat(output []byte) []core.FileLineChange {
	fields := bytes.Split(output, []byte{0})
	var files []core.FileLineChange
	for index := 0; index < len(fields); index++ {
		record := fields[index]
		if len(record) == 0 {
			continue
		}
		parts := strings.SplitN(captureLossy(record), "\t", 3)
		if len(parts) < 3 {
			continue
		}
		added, deleted, path := parts[0], parts[1], parts[2]
		binary := added == "-" && deleted == "-"
		var oldPath *string
		if path == "" {
			if index+1 < len(fields) {
				index++
				old := captureLossy(fields[index])
				oldPath = &old
			}
			if index+1 < len(fields) {
				index++
				path = captureLossy(fields[index])
			}
		}
		files = append(files, core.FileLineChange{
			Path:       path,
			OldPath:    oldPath,
			Insertions: captureCount(added),
			Deletions:  captureCount(deleted),
			Binary:     binary,
		})
	}
	return files
}

// captureCount is a numstat count, or 0 for `-` or anything else that is not
// a count (Rust: parse().unwrap_or(0)).
func captureCount(text string) int {
	count, err := strconv.ParseUint(strings.TrimPrefix(text, "+"), 10, strconv.IntSize-1)
	if err != nil {
		return 0
	}
	return int(count)
}

func sessionStartRef(runner checkpoint.GitCommandRunner, root, session string) (string, error) {
	baseline, err := checkpoint.SessionStartScope(runner, root)
	if err != nil {
		return "", err
	}
	sessionDigest := sha256.Sum256([]byte(session))
	prefix := "refs/mj/session-start/" + core.LowerHex(sessionDigest[:])
	baselineDigest := sha256.Sum256([]byte(baseline))
	reference := prefix + "/" + core.LowerHex(baselineDigest[:])
	legacyDigest := sha256.Sum256([]byte(strings.Replace(baseline, "refs/mj/", "refs/hel/", 1)))
	legacy := prefix + "/" + core.LowerHex(legacyDigest[:])
	if err := checkpoint.MigrateReviewRef(runner, root, legacy, reference); err != nil {
		return "", err
	}
	return reference, nil
}

// SessionStartHead reads the immutable start commit, if this checkout has
// recorded one. Legacy checkouts and moves that omit private refs return
// nil.
func SessionStartHead(runner checkpoint.GitCommandRunner, root, session string) (*string, error) {
	reference, err := sessionStartRef(runner, root, session)
	if err != nil {
		return nil, err
	}
	return resolveCommit(runner, root, reference)
}

// LinkedWorktreeStart is where push coverage starts in a linked worktree the
// session did not start in: the fork point of its HEAD with the session's
// start in origin, a workspace checkout of the same repository. Pinning the
// worktree's own start at its current HEAD would leave commits made before
// its first review with nothing to review when no default branch bounds
// them. Without a shared history the session start is returned as is, and
// the capture reviews every commit HEAD holds.
func LinkedWorktreeStart(runner checkpoint.GitCommandRunner, worktree, origin, session string) (*string, error) {
	head, err := resolveHead(runner, worktree)
	if err != nil {
		return nil, err
	}
	start, err := EnsureSessionStartHead(runner, origin, session)
	if err != nil {
		return nil, err
	}
	if head == nil || start == nil {
		return EnsureSessionStartHead(runner, worktree, session)
	}
	base, err := mergeBase(runner, worktree, *head, *start)
	if err != nil || base != nil {
		return base, err
	}
	return start, nil
}

// ReviewStartHead is where a review's coverage starts. A recorded session
// start wins. Without one, the merge base with the default branch bounds the
// session's work when HEAD has moved past it, and then the newest reviewed
// commit in HEAD's history does. Otherwise nothing tells the session's
// commits from older history: the current HEAD is recorded as the start so
// later commits can be reviewed, and this review is refused instead of
// reporting the session's earlier commits as reviewed.
func ReviewStartHead(runner checkpoint.GitCommandRunner, root, session string) (*string, error) {
	if start, err := SessionStartHead(runner, root, session); err != nil || start != nil {
		return start, err
	}
	head, err := resolveHead(runner, root)
	if err != nil || head == nil {
		return nil, err
	}
	origin, err := readOriginBranches(runner, root)
	if err != nil {
		return nil, err
	}
	branch, err := origin.defaultBranch(runner, root)
	if err != nil {
		return nil, err
	}
	if branch != nil {
		base, err := mergeBase(runner, root, *head, branch.ref)
		if err != nil {
			return nil, err
		}
		if base != nil && *base != *head {
			return base, nil
		}
	}
	// An earlier review of HEAD's history bounds the work that follows it.
	reviewed, err := reviewedRefs(runner, root, []string{"--merged=" + *head}, nil)
	if err != nil {
		return nil, err
	}
	if ancestor, err := selectReviewedAncestor(runner, root, &reviewed); err != nil || ancestor != nil {
		return ancestor, err
	}
	if _, err := EnsureSessionStartHead(runner, root, session); err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("No starting point was recorded for this session's work in %s, so its commits cannot be told apart from earlier history. Mjolnir now records the current commit as the start; a later review covers the commits made after it.", root)
}

// EnsureSessionStartHead preserves a recorded start, or starts coverage at
// the current HEAD when an older session or a restored checkout has no start
// ref.
func EnsureSessionStartHead(runner checkpoint.GitCommandRunner, root, session string) (*string, error) {
	if start, err := SessionStartHead(runner, root, session); err != nil || start != nil {
		return start, err
	}
	head, err := resolveHead(runner, root)
	if err != nil || head == nil {
		return nil, err
	}
	reference, err := sessionStartRef(runner, root, session)
	if err != nil {
		return nil, err
	}
	// An empty old value creates the ref only if it does not exist.
	if _, err := CheckedGit(runner, root, []string{"update-ref", reference, *head, ""}); err != nil {
		// A concurrent initializer may have published the start first.
		start, startErr := SessionStartHead(runner, root, session)
		if startErr != nil || start != nil {
			return start, startErr
		}
		return nil, err
	}
	return head, nil
}

// DiscoverRepositories is the workspace repositories a review covers: the
// session's working directory and its additional roots, each resolved to the
// Git repository that contains it. A directory that is not in a repository
// is skipped, and two roots inside one repository collapse to a single
// entry. A directory Git cannot answer for is skipped with a warning, so that
// it does not stop the review of the others. A cancelled request ends the
// search without a warning: nobody waits for its answer.
func DiscoverRepositories(git checkpoint.GitCommandRunner, roots []string) []string {
	var discovered []string
	for _, root := range roots {
		toplevel, found, err := RepositoryRoot(git, root)
		if errors.Is(err, context.Canceled) {
			return discovered
		}
		if err != nil {
			slog.Warn("could not tell whether a workspace directory is in a Git repository; leaving it out of the review", "directory", root, "error", err)
		}
		if found && !captureContainsPath(discovered, toplevel) {
			discovered = append(discovered, toplevel)
		}
	}
	return discovered
}

// Tests replace repositoryRootStat to stall the read.
var repositoryRootStat = os.Stat

// RepositoryRoot is the top level of the work tree that contains directory,
// and false when there is none to review: directory does not exist, is not a
// directory, is in no repository, or is in a repository without a work tree.
// Any other failure is an error, because directory may be in a repository.
func RepositoryRoot(git checkpoint.GitCommandRunner, directory string) (string, bool, error) {
	info, err := checkpoint.LocalFileRead(git, "workspace directory", func() (fs.FileInfo, error) {
		return repositoryRootStat(directory)
	})
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || (err == nil && !info.IsDir()) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	// Git translates the messages that tell the cases apart.
	output, err := git.Run(directory, &checkpoint.GitCommand{
		Arguments: []string{"rev-parse", "--show-toplevel"},
		Env:       [][2]string{{"LC_ALL", "C"}},
		ReadOnly:  true,
	})
	if err != nil {
		return "", false, err
	}
	if output.Status == 128 && bytes.Contains(output.Stderr, []byte("must be run in a work tree")) {
		return "", false, nil
	}
	// The repository is only out of reach, so its work must not go unreviewed
	// without a word.
	absence, err := checkpoint.ReadGitRepositoryAbsence(git, directory, output.Status, output.Stderr)
	if err != nil {
		return "", false, err
	}
	if absence == core.GitRepositoryGone {
		return "", false, fmt.Errorf("resolve checkout %s: %s", directory, strings.TrimSpace(captureLossy(output.Stderr)))
	}
	root, found, err := core.InterpretCheckoutTopLevel(directory, output.Status, output.Stdout, output.Stderr, absence)
	if err != nil || !found {
		return "", false, err
	}
	return root, true, nil
}

// capturePathStartsWith is Rust's Path::starts_with: base's components are
// the leading components of path.
func capturePathStartsWith(path, base string) bool {
	components, prefix := capturePathComponents(path), capturePathComponents(base)
	return len(prefix) <= len(components) && slices.Equal(components[:len(prefix)], prefix)
}

// captureContainsPath is Vec<PathBuf>::contains: paths compared by
// component.
func captureContainsPath(paths []string, path string) bool {
	wanted := capturePathComponents(path)
	return slices.ContainsFunc(paths, func(candidate string) bool {
		return slices.Equal(capturePathComponents(candidate), wanted)
	})
}

// capturePathComponents is a path's components as Rust's Path::components
// yields them: the root as "/", "." dropped except at the start, ".." kept.
func capturePathComponents(path string) []string {
	separator := func(r rune) bool { return r == '/' || (runtime.GOOS == "windows" && r == '\\') }
	var components []string
	if path != "" && separator(rune(path[0])) {
		components = append(components, "/")
	}
	for index, part := range strings.FieldsFunc(path, separator) {
		if part == "." && !(index == 0 && components == nil && strings.HasPrefix(path, ".")) {
			continue
		}
		components = append(components, part)
	}
	return components
}

// captureLines is Rust's str::lines: lines split at \n with a trailing \r
// removed, and no empty last line for a final newline.
func captureLines(text string) []string {
	if text == "" {
		return nil
	}
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	for i, line := range lines {
		lines[i] = strings.TrimSuffix(line, "\r")
	}
	return lines
}

// captureFromUTF8 is Rust's String::from_utf8, failing with the text of
// Rust's Utf8Error.
func captureFromUTF8(data []byte) (string, error) {
	for index := 0; index < len(data); {
		valid, complete := captureUTF8Sequence(data[index:])
		switch {
		case complete:
			index += valid
		case valid > 0 && index+valid == len(data):
			return "", fmt.Errorf("incomplete utf-8 byte sequence from index %d", index)
		default:
			return "", fmt.Errorf("invalid utf-8 sequence of %d bytes from index %d", max(valid, 1), index)
		}
	}
	return string(data), nil
}

// captureLossy is Rust's String::from_utf8_lossy: each maximal invalid
// subsequence becomes one U+FFFD.
func captureLossy(data []byte) string {
	if utf8.Valid(data) {
		return string(data)
	}
	var text strings.Builder
	for len(data) > 0 {
		valid, complete := captureUTF8Sequence(data)
		if complete {
			text.Write(data[:valid])
			data = data[valid:]
			continue
		}
		text.WriteRune(utf8.RuneError)
		data = data[max(valid, 1):]
	}
	return text.String()
}

// captureUTF8Sequence measures the UTF-8 sequence text starts with: valid
// is how many of its leading bytes form a valid sequence or a valid prefix
// of one, and complete whether that is a whole character. An invalid first
// byte gives zero.
func captureUTF8Sequence(text []byte) (valid int, complete bool) {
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
