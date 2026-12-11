// Port of mj-worker/src/worker_runtime/git_sandbox.rs.
//
// Keep Git usable inside the harness sandboxes of Codex and Claude Code.
//
// Both sandboxes treat a repository's Git directory as read-only (Codex) or
// outside the writable roots (Claude Code, for a linked worktree whose
// administrative directory and common directory live in the primary clone).
// Each harness gets the same answer here: the worker resolves the Git
// directories on the machine that runs the harness, then grants them writable
// while keeping hooks and configuration read-only, because those run or steer
// code outside the sandbox. Only session-private staged configuration is
// edited.

package worker

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// codexSandboxProfile is the name of the Codex permission profile Mjolnir
// stages.
const codexSandboxProfile = "mjolnir_workspace"

// claudeGrantsFile holds the Mjolnir-staged `sandbox.filesystem` entries in
// the Claude home, so a reload or a changed workspace removes exactly what
// an earlier launch added.
const claudeGrantsFile = "mj-sandbox-git-grants.json"

// gitHarnessSandbox is what a harness sandbox profile is built from (Rust's
// HarnessSandbox).
type gitHarnessSandbox struct {
	// directories is every directory the ACP session may write, tool caches
	// included.
	directories []string
	// gitRoots is the session's working directory and workspace roots; the
	// Git directories enclosing them are the ones granted. A borrowed
	// child's preserved owner roots are not here: a child in one of its
	// owner's linked worktrees works in that worktree, not in the owner's
	// clone.
	gitRoots []string
	// approvedRoots is every root the session may write, the owner roots
	// included. Git directories inside them need no proof of ownership.
	approvedRoots []string
}

// gitSandboxTarget is the Git directories of one working tree.
type gitSandboxTarget struct {
	// gitDir holds this working tree's HEAD and index: `.git` itself for a
	// clone, `<common>/worktrees/<name>` for a linked worktree.
	gitDir string
	// commonDir holds objects, refs, hooks and configuration.
	commonDir string
	// isWorktree: `.git` is a file pointing elsewhere (a linked worktree or
	// submodule), so the Git directories are outside the working tree.
	isWorktree bool
}

// siblingWorktrees is the linked worktrees of commonDir other than the
// session's own.
func siblingWorktrees(commonDir string, own []string) []string {
	entries, err := os.ReadDir(filepath.Join(commonDir, "worktrees"))
	if err != nil {
		return nil
	}
	var siblings []string
	for _, entry := range entries {
		path := gitSandboxCanonical(filepath.Join(commonDir, "worktrees", entry.Name()))
		if gitSandboxIsDir(path) && !slices.Contains(own, path) {
			siblings = append(siblings, path)
		}
	}
	slices.SortFunc(siblings, gitSandboxPathCompare)
	return siblings
}

// gitAccess is the Git directories a session's working trees share, split
// by what the session may do to them.
type gitAccess struct {
	targets []gitSandboxTarget
	// own is the session's own administrative directories.
	own []string
	// clones is the common directories of clones, where the session may
	// `git worktree add`.
	clones []string
}

func newGitAccess(targets []gitSandboxTarget) gitAccess {
	access := gitAccess{targets: targets}
	for _, target := range targets {
		access.own = gitSandboxSetInsert(access.own, target.gitDir)
		if !target.isWorktree {
			access.clones = gitSandboxSetInsert(access.clones, target.commonDir)
		}
	}
	return access
}

// gitSandboxSetInsert inserts path into the Path-ordered set.
func gitSandboxSetInsert(set []string, path string) []string {
	index, found := slices.BinarySearchFunc(set, path, gitSandboxPathCompare)
	if found {
		return set
	}
	return slices.Insert(set, index, path)
}

func (g *gitAccess) commonDirs() []string {
	var common []string
	for _, target := range g.targets {
		common = gitSandboxSetInsert(common, target.commonDir)
	}
	return common
}

// gitSandboxShouldDeny reports whether a Git pointer file (which breaks Git if
// materialized as a 0-byte placeholder) should be listed as read-only. On Linux
// bubblewrap mounts /dev/null onto missing deny paths, so pointer files are
// listed only when already present; off Linux (e.g. macOS Seatbelt) they are
// denied even when absent.
func gitSandboxShouldDeny(path string) bool {
	return !sandboxMaterializesMissingReadOnly || gitSandboxExists(path)
}

// adminConfigReadOnly is the hooks and configuration of a Git administrative
// directory. Hooks, configuration and `config.worktree` are listed even when
// absent, so the sandbox cannot create one that later runs outside it
// (`core.hooksPath`). `config.lock` is transient, so on Linux it is never
// listed: probing its existence at staging time would pin an in-flight lock
// into the long-lived profile, after which bubblewrap would materialize an
// empty `config.lock` and block future `git config` calls once the lock clears.
func adminConfigReadOnly(dir string) []string {
	paths := []string{
		filepath.Join(dir, "hooks"),
		filepath.Join(dir, "config"),
		filepath.Join(dir, "config.worktree"),
	}
	if !sandboxMaterializesMissingReadOnly {
		paths = append(paths, filepath.Join(dir, "config.lock"))
	}
	return paths
}

// siblingWorktreeReadOnly is what a session must not rewrite in another
// linked worktree's administrative directory. `commondir` and `gitdir` are
// read by Git, so they follow gitSandboxShouldDeny.
func siblingWorktreeReadOnly(other string) []string {
	paths := []string{filepath.Join(other, "config.worktree")}
	for _, name := range []string{"commondir", "gitdir"} {
		if path := filepath.Join(other, name); gitSandboxShouldDeny(path) {
			paths = append(paths, path)
		}
	}
	return paths
}

// ownGitDirReadOnly is what a session must not rewrite in its own Git
// directory. A worktree's `commondir` follows gitSandboxShouldDeny; a
// submodule's Git directory is marked as a worktree but has none.
func ownGitDirReadOnly(target gitSandboxTarget) []string {
	paths := []string{filepath.Join(target.gitDir, "config.worktree")}
	if target.isWorktree {
		if path := filepath.Join(target.gitDir, "commondir"); gitSandboxShouldDeny(path) {
			paths = append(paths, path)
		}
	}
	return paths
}

// codex is the Codex profile entries, path to `write` or `read`. See
// adminConfigReadOnly, siblingWorktreeReadOnly and ownGitDirReadOnly for
// which paths are listed when absent. A session that only has
// linked worktrees of a repository gets the `worktrees` directory read-only
// with its own administrative directory writable inside it; a clone's
// session may add worktrees, so each existing sibling's configuration and
// backlinks are protected instead.
func (g *gitAccess) codex() map[string]string {
	access := map[string]string{}
	for _, target := range g.targets {
		access[target.commonDir] = "write"
		access[target.gitDir] = "write"
	}
	var read []string
	for _, commonDir := range g.commonDirs() {
		// The common directory's `config.worktree` configures the primary
		// working tree.
		// `modules` holds initialized submodules' hooks and configuration;
		// a submodule the session works in is granted back inside it.
		read = append(read, adminConfigReadOnly(commonDir)...)
		read = append(read, filepath.Join(commonDir, "modules"))
		if slices.Contains(g.clones, commonDir) {
			for _, other := range siblingWorktrees(commonDir, g.own) {
				read = append(read, siblingWorktreeReadOnly(other)...)
			}
		} else if gitSandboxIsDir(filepath.Join(commonDir, "worktrees")) {
			read = append(read, filepath.Join(commonDir, "worktrees"))
		}
	}
	for _, target := range g.targets {
		read = append(read, ownGitDirReadOnly(target)...)
	}
	for _, path := range read {
		access[path] = "read"
	}
	return access
}

// gitSandboxStartsWith is Rust's Path::starts_with: base is a component
// prefix of path.
func gitSandboxStartsWith(path, base string) bool {
	_, ok := workerRuntimeStripPrefix(path, base)
	return ok
}

// denyModules denies `modules` whole, or, when the session works in a
// submodule inside it, everything around that submodule, so the grant of
// its own directory cannot reach another's hooks or configuration. A
// submodule named with a slash (`libs/foo`) lives in `modules/libs/foo`, so
// every directory on the way to the one in use is walked, siblings
// included.
func (g *gitAccess) denyModules(modules string, deny *[]string) {
	if !slices.ContainsFunc(g.own, func(own string) bool { return gitSandboxStartsWith(own, modules) }) {
		*deny = gitSandboxSetInsert(*deny, modules)
		return
	}
	entries, err := os.ReadDir(modules)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if sandboxMaterializesMissingReadOnly && entry.Name() == "config.lock" && entry.Type().IsRegular() {
			continue
		}
		path := filepath.Join(modules, entry.Name())
		isSymlink := entry.Type()&fs.ModeSymlink != 0
		if isSymlink || !slices.ContainsFunc(g.own, func(own string) bool { return gitSandboxStartsWith(own, path) }) {
			*deny = gitSandboxSetInsert(*deny, path)
		} else if !slices.Contains(g.own, path) {
			// On the way to the submodule in use: deny what is around it,
			// and the configuration this directory may not have yet.
			for _, denied := range adminConfigReadOnly(path) {
				*deny = gitSandboxSetInsert(*deny, denied)
			}
			g.denyModules(path, deny)
		}
	}
}

// claudeDenials is the Claude `denyWrite` entries: hooks and configuration
// everywhere, and the siblings of a worktree-only session whole (Claude
// grants the common directory, so its own children are carved back out).
//
// granted is whether Claude is also granted these common directories. Roots
// that are only preserved for a borrowed child are writable to Claude as
// additional directories, with nothing granted by Mjolnir and no native
// hooks or configuration protection, so their siblings are protected file
// by file.
func (g *gitAccess) claudeDenials(granted bool) []string {
	var deny []string
	for _, commonDir := range g.commonDirs() {
		for _, path := range adminConfigReadOnly(commonDir) {
			deny = gitSandboxSetInsert(deny, path)
		}
		g.denyModules(filepath.Join(commonDir, "modules"), &deny)
		for _, other := range siblingWorktrees(commonDir, g.own) {
			if granted && !slices.Contains(g.clones, commonDir) {
				deny = gitSandboxSetInsert(deny, other)
			} else {
				for _, path := range siblingWorktreeReadOnly(other) {
					deny = gitSandboxSetInsert(deny, path)
				}
			}
		}
	}
	for _, target := range g.targets {
		for _, path := range ownGitDirReadOnly(target) {
			deny = gitSandboxSetInsert(deny, path)
		}
	}
	return deny
}

// gitSandboxPathCompare is Rust's Path ordering: component by component.
func gitSandboxPathCompare(a, b string) int {
	left, right := workerRuntimePathComponents(a), workerRuntimePathComponents(b)
	for index := range min(len(left), len(right)) {
		a, b := left[index], right[index]
		if runtime.GOOS == "windows" {
			a, b = strings.ToLower(filepath.FromSlash(a)), strings.ToLower(filepath.FromSlash(b))
		}
		if order := strings.Compare(a, b); order != 0 {
			return order
		}
	}
	return len(left) - len(right)
}

// gitSandboxTargetCompare is the derived Ord of GitSandboxTarget.
func gitSandboxTargetCompare(a, b gitSandboxTarget) int {
	if order := gitSandboxPathCompare(a.gitDir, b.gitDir); order != 0 {
		return order
	}
	if order := gitSandboxPathCompare(a.commonDir, b.commonDir); order != 0 {
		return order
	}
	switch {
	case a.isWorktree == b.isWorktree:
		return 0
	case !a.isWorktree:
		return -1
	}
	return 1
}

// gitSandboxAncestors is Rust's Path::ancestors: the path, then each parent.
func gitSandboxAncestors(path string) []string {
	ancestors := []string{path}
	for {
		parent, ok := workerRuntimePathParent(ancestors[len(ancestors)-1])
		if !ok {
			return ancestors
		}
		ancestors = append(ancestors, parent)
	}
}

// resolveGitSandboxTargets resolves the Git directories enclosing roots;
// those named by a `.git` file outside approvedRoots need proof of
// ownership. A root that does not exist, lies in no repository, or names Git
// directories the workspace has no claim to contributes nothing.
//
// A workspace controls its own `.git` file and the `commondir` file of a Git
// directory inside it, so neither is trusted to point anywhere. Every target
// must be a real Git directory; one outside roots must also be the
// administrative directory its own repository made for this working tree
// (`<common>/worktrees/<name>`, whose `gitdir` file points back at the
// `.git` file that names it).
func resolveGitSandboxTargets(roots, approvedRoots []string) []gitSandboxTarget {
	approved := gitSandboxCanonicalAll(approvedRoots)
	var targets []gitSandboxTarget
	for _, root := range roots {
		if !filepath.IsAbs(root) {
			continue
		}
		if info, err := os.Stat(root); err != nil || !info.IsDir() {
			continue
		}
		// A root that is a symlink works where it leads, so walk up from
		// there.
		physical := gitSandboxCanonical(root)
		var dotgit, base string
		for _, ancestor := range gitSandboxAncestors(physical) {
			candidate := filepath.Join(ancestor, ".git")
			if _, err := os.Stat(candidate); err == nil {
				dotgit, base = candidate, ancestor
				break
			}
		}
		if dotgit == "" {
			continue
		}
		target, ok, err := resolveDotgit(dotgit, base, approved)
		switch {
		case err != nil:
			slog.Warn("skipping a Git directory the harness sandbox cannot be told about",
				"path", dotgit, "error", err.Error())
		case ok:
			index, found := slices.BinarySearchFunc(targets, target, gitSandboxTargetCompare)
			if !found {
				targets = slices.Insert(targets, index, target)
			}
		}
	}
	return targets
}

// readPointer reads a Git pointer file (`.git`, `commondir`, `gitdir`). A
// FIFO or device would block the preparation thread on open, and a huge file
// is no pointer.
func readPointer(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() > 64*1024 {
		return "", fmt.Errorf("%s is not a regular pointer file", path)
	}
	text, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", path, err)
	}
	if !utf8.Valid(text) {
		return "", fmt.Errorf("read %s: stream did not contain valid UTF-8", path)
	}
	return string(text), nil
}

func gitSandboxIsFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

func gitSandboxIsDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func isGitDirectory(directory string) bool {
	return gitSandboxIsFile(filepath.Join(directory, "HEAD"))
}

func isCommonDirectory(directory string) bool {
	return isGitDirectory(directory) &&
		gitSandboxIsDir(filepath.Join(directory, "objects")) &&
		gitSandboxIsDir(filepath.Join(directory, "refs"))
}

func gitSandboxCanonicalAll(roots []string) []string {
	canonical := make([]string, len(roots))
	for index, root := range roots {
		canonical[index] = gitSandboxCanonical(root)
	}
	return canonical
}

// gitSandboxInside is whether directory lies at or below one of approved,
// compared by component as Rust's Path::starts_with does.
func gitSandboxInside(approved []string, directory string) bool {
	return slices.ContainsFunc(approved, func(root string) bool {
		return gitSandboxStartsWith(directory, root)
	})
}

func resolveDotgit(dotgit, base string, approved []string) (gitSandboxTarget, bool, error) {
	info, err := os.Stat(dotgit)
	if err != nil {
		return gitSandboxTarget{}, false, err
	}
	if info.IsDir() {
		gitDir := gitSandboxCanonical(dotgit)
		if !isCommonDirectory(gitDir) {
			return gitSandboxTarget{}, false, fmt.Errorf("%s is not a Git directory", dotgit)
		}
		// A `.git` symlink is the workspace's to plant, so it may lead only
		// to a Git directory inside the approved roots; a real directory
		// found above a subdirectory session is the repository itself.
		link, err := os.Lstat(dotgit)
		if err != nil {
			return gitSandboxTarget{}, false, err
		}
		if link.Mode()&fs.ModeSymlink != 0 && !gitSandboxInside(approved, gitDir) {
			return gitSandboxTarget{}, false, fmt.Errorf("%s is a symlink to a Git directory outside the workspace", dotgit)
		}
		return gitSandboxTarget{gitDir: gitDir, commonDir: gitDir, isWorktree: false}, true, nil
	}
	// A gitfile is never a writable directory: Codex's sandbox cannot mount
	// over a file, so only the directory it names is granted.
	text, err := readPointer(dotgit)
	if err != nil {
		return gitSandboxTarget{}, false, err
	}
	pointer := ""
	for _, line := range gitSandboxLines(text) {
		if value, ok := strings.CutPrefix(line, "gitdir:"); ok {
			pointer = strings.TrimSpace(value)
			break
		}
	}
	if pointer == "" {
		return gitSandboxTarget{}, false, fmt.Errorf("gitfile %s has no gitdir line", dotgit)
	}
	gitDir, err := core.Canonicalize(core.Join(base, pointer))
	if err != nil {
		return gitSandboxTarget{}, false, nil
	}
	commonDir := gitDir
	if _, err := os.Lstat(filepath.Join(gitDir, "commondir")); err == nil {
		text, err := readPointer(filepath.Join(gitDir, "commondir"))
		if err != nil {
			return gitSandboxTarget{}, false, err
		}
		common, err := core.Canonicalize(core.Join(gitDir, strings.TrimSpace(text)))
		if err != nil {
			return gitSandboxTarget{}, false, fmt.Errorf("commondir of %s names no directory", gitDir)
		}
		commonDir = common
	}
	if !isGitDirectory(gitDir) || !isCommonDirectory(commonDir) {
		return gitSandboxTarget{}, false, fmt.Errorf("%s does not lead to a Git directory", dotgit)
	}
	if !gitSandboxInside(approved, gitDir) || !gitSandboxInside(approved, commonDir) {
		parent, hasParent := workerRuntimePathParent(gitDir)
		administrative := hasParent && core.PathEqual(parent, filepath.Join(commonDir, "worktrees"))
		backlink := ""
		if text, err := readPointer(filepath.Join(gitDir, "gitdir")); err == nil {
			if resolved, err := core.Canonicalize(core.Join(gitDir, strings.TrimSpace(text))); err == nil {
				backlink = resolved
			}
		}
		// The backlink must name this workspace's own `.git` file. A symlink
		// there would borrow the proof of the checkout it leads to.
		ownGitfile := filepath.Join(gitSandboxCanonical(base), ".git")
		proven := administrative
		if proven {
			link, err := os.Lstat(dotgit)
			if err != nil {
				return gitSandboxTarget{}, false, err
			}
			proven = link.Mode()&fs.ModeSymlink == 0 && backlink != "" && core.PathEqual(backlink, ownGitfile)
		}
		if !proven {
			return gitSandboxTarget{}, false, fmt.Errorf("%s points outside the workspace at a Git directory that does not belong to it", dotgit)
		}
	}
	return gitSandboxTarget{gitDir: gitDir, commonDir: commonDir, isWorktree: true}, true, nil
}

// gitSandboxLines is Rust's str::lines: split on `\n`, dropping a trailing
// `\r` and a final empty line.
func gitSandboxLines(text string) []string {
	lines := strings.Split(text, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	for index, line := range lines {
		lines[index] = strings.TrimSuffix(line, "\r")
	}
	return lines
}

func gitSandboxCanonical(path string) string {
	canonical, err := core.Canonicalize(path)
	if err != nil {
		return path
	}
	return canonical
}

// gitSandboxExists is Rust's Path::exists: it follows links.
func gitSandboxExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// configureCodexPermissions stages the Codex permission profile in the
// session's `config.toml`.
//
// Under configured approvals, Codex runs `default_permissions =
// "mjolnir_workspace"`: the built-in `:workspace` profile plus network
// access (Codex's restricted-network seccomp filter also refuses
// `shutdown(2)` on a Unix socket, which breaks Node's `spawnSync`), a write
// grant for every Git directory the session works in, and for every
// directory the ACP session was given (a custom profile ignores
// `sandbox_workspace_write.writable_roots`). A permission choice the person
// made, a profile other than this one (`:read-only`, a custom one) or
// `sandbox_mode = "read-only"`, is left alone. `danger-full-access`, as a
// sandbox mode or as `default_permissions = ":danger-full-access"`, is not
// such a choice: codex-acp clamps it to `workspace-write` in a configured
// session, so this profile replaces it. Any other execution policy removes
// what an earlier launch staged. Returns whether config changed.
func configureCodexPermissions(config map[string]any, path string, policy core.ExecutionPolicy, sandbox *gitHarnessSandbox) (bool, error) {
	before, err := core.TOMLTableToString(config)
	if err != nil {
		return false, err
	}
	changed := func() (bool, error) {
		after, err := core.TOMLTableToString(config)
		return after != before, err
	}
	current, hasPermissions := config["default_permissions"]
	currentName, isString := current.(string)
	owned := hasPermissions && isString && currentName == codexSandboxProfile
	// codex-acp clamps `danger-full-access` (a sandbox mode or the
	// `:danger-full-access` profile) down to `workspace-write` in a
	// configured session, so those choices never took effect and give way
	// to this profile.
	personChose := hasPermissions && !(isString && (currentName == codexSandboxProfile || currentName == ":danger-full-access"))
	if mode, ok := config["sandbox_mode"].(string); ok && mode == "read-only" {
		personChose = true
	}
	if policy != core.ExecutionPolicyConfiguredApprovals || personChose {
		if owned {
			removeCodexSandboxProfile(config)
		}
		return changed()
	}

	grants := map[string]string{}
	var inherited []string
	if table, ok := config["sandbox_workspace_write"].(map[string]any); ok {
		if roots, ok := table["writable_roots"].([]any); ok {
			for _, root := range roots {
				if text, ok := root.(string); ok {
					inherited = append(inherited, text)
				}
			}
		}
	}
	targets := resolveGitSandboxTargets(sandbox.gitRoots, sandbox.approvedRoots)
	for _, directory := range slices.Concat(sandbox.directories, inherited) {
		if filepath.IsAbs(directory) {
			grants[directory] = "write"
		}
	}
	access := newGitAccess(targets)
	for path, entry := range access.codex() {
		grants[path] = entry
	}
	// Codex's `workspace-write` sandbox has no network unless the person
	// asked for it; keeping their explicit `network_access = false` is theirs.
	network := true
	if table, ok := config["sandbox_workspace_write"].(map[string]any); ok {
		if value, ok := table["network_access"].(bool); ok {
			network = value
		}
	}
	filesystem := map[string]any{}
	for path, access := range grants {
		filesystem[path] = access
	}
	profile := map[string]any{
		"extends":    ":workspace",
		"network":    map[string]any{"enabled": network},
		"filesystem": filesystem,
	}
	config["default_permissions"] = codexSandboxProfile
	permissions, ok := stagedTOMLTable(config, "permissions")
	if !ok {
		return false, fmt.Errorf("permissions in %s must be a table", path)
	}
	permissions[codexSandboxProfile] = profile
	// Git directories the profile mounts read-only that are missing would be
	// materialized by the sandbox as empty files, so create them first.
	for _, commonDir := range access.commonDirs() {
		ensureGitAdminDirs(commonDir, "hooks", "modules")
	}
	return changed()
}

func removeCodexSandboxProfile(config map[string]any) {
	delete(config, "default_permissions")
	if permissions, ok := config["permissions"].(map[string]any); ok {
		delete(permissions, codexSandboxProfile)
		if len(permissions) == 0 {
			delete(config, "permissions")
		}
	}
}

// claudeGrants is the `sandbox.filesystem` entries Mjolnir owns in Claude's
// staged settings: two sets, kept sorted.
type claudeGrants struct {
	allowWrite []string
	denyWrite  []string
}

func (g *claudeGrants) isEmpty() bool { return len(g.allowWrite) == 0 && len(g.denyWrite) == 0 }

func claudeGrantsUnion(a, b []string) []string {
	union := slices.Concat(a, b)
	sort.Strings(union)
	return slices.Compact(union)
}

func (g *claudeGrants) union(other *claudeGrants) claudeGrants {
	return claudeGrants{
		allowWrite: claudeGrantsUnion(g.allowWrite, other.allowWrite),
		denyWrite:  claudeGrantsUnion(g.denyWrite, other.denyWrite),
	}
}

func claudeGrantsInsert(set []string, entry string) []string {
	index, found := slices.BinarySearch(set, entry)
	if found {
		return set
	}
	return slices.Insert(set, index, entry)
}

func (g claudeGrants) MarshalJSON() ([]byte, error) {
	allow, deny := g.allowWrite, g.denyWrite
	if allow == nil {
		allow = []string{}
	}
	if deny == nil {
		deny = []string{}
	}
	return json.Marshal(struct {
		AllowWrite []string `json:"allowWrite"`
		DenyWrite  []string `json:"denyWrite"`
	}{allow, deny})
}

// UnmarshalJSON is serde's derived decoding with `#[serde(default)]`
// fields. The record is an object whose exactly named `allowWrite` and
// `denyWrite`, each at most once, are sequences of strings when present, or
// the sequence form serde also reads for a struct: up to two such
// sequences, in field order. Unknown members are skipped by their syntax
// alone, as serde skips an ignored field. A malformed record is an error,
// since it names what Mjolnir may remove.
func (g *claudeGrants) UnmarshalJSON(data []byte) error {
	sequence := func(name string, raw json.RawMessage) ([]string, error) {
		var entries []json.RawMessage
		if err := json.Unmarshal(raw, &entries); err != nil || entries == nil {
			return nil, fmt.Errorf("%s: invalid type: expected a sequence", name)
		}
		texts := make([]string, 0, len(entries))
		for _, entry := range entries {
			var text string
			if trimmed := bytes.TrimSpace(entry); len(trimmed) == 0 || trimmed[0] != '"' {
				return nil, fmt.Errorf("%s: invalid type: expected a string", name)
			}
			if err := core.SerdeStringLiteralError(entry); err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
			if err := json.Unmarshal(entry, &text); err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
			texts = append(texts, text)
		}
		return claudeGrantsUnion(texts, nil), nil
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) > 0 && trimmed[0] == '[' {
		var elements []json.RawMessage
		if err := json.Unmarshal(trimmed, &elements); err != nil {
			return err
		}
		if len(elements) > 2 {
			return fmt.Errorf("invalid length %d, expected struct ClaudeGrants with 2 elements", len(elements))
		}
		var grants claudeGrants
		var err error
		if len(elements) > 0 {
			if grants.allowWrite, err = sequence("allowWrite", elements[0]); err != nil {
				return err
			}
		}
		if len(elements) > 1 {
			if grants.denyWrite, err = sequence("denyWrite", elements[1]); err != nil {
				return err
			}
		}
		*g = grants
		return nil
	}
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	open, err := decoder.Token()
	if err != nil {
		return err
	}
	if delim, ok := open.(json.Delim); !ok || delim != '{' {
		return errors.New("invalid type: expected struct ClaudeGrants")
	}
	var grants claudeGrants
	seen := map[string]bool{}
	for decoder.More() {
		keyStart := decoder.InputOffset()
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		// serde decodes every member name, ignored ones included, to match
		// it against the field names.
		rawKey := trimmed[keyStart:decoder.InputOffset()]
		if quote := bytes.IndexByte(rawKey, '"'); quote >= 0 {
			if err := core.SerdeStringLiteralError(rawKey[quote:]); err != nil {
				return err
			}
		}
		key, _ := token.(string)
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err != nil {
			return err
		}
		if key != "allowWrite" && key != "denyWrite" {
			continue
		}
		if seen[key] {
			return fmt.Errorf("duplicate field `%s`", key)
		}
		seen[key] = true
		values, err := sequence(key, raw)
		if err != nil {
			return err
		}
		if key == "allowWrite" {
			grants.allowWrite = values
		} else {
			grants.denyWrite = values
		}
	}
	if _, err := decoder.Token(); err != nil {
		return err
	}
	*g = grants
	return nil
}

// configureClaudeGitSandbox lets Claude Code's own sandbox write a linked
// worktree's Git directories.
//
// Claude's sandbox covers the working directory, so a linked worktree's
// administrative directory and the primary clone's `.git` are read-only
// whenever the person enables the sandbox. `sandbox.enabled` is the
// person's choice and is never touched; this adds the common directory to
// `sandbox.filesystem.allowWrite` and puts hooks and configuration back in
// `denyWrite` (a directory granted from outside the working tree gets no
// such protection). Entries are recorded in a sidecar file beside the
// settings, written before them, so a reload removes what no longer applies
// and never an entry the person wrote. Other execution policies remove
// everything an earlier launch added.
func configureClaudeGitSandbox(root, sessionID, home string, policy core.ExecutionPolicy, sandbox *gitHarnessSandbox) error {
	settingsPath := filepath.Join(home, "settings.json")
	grantsPath := filepath.Join(home, claudeGrantsFile)
	if !(privateStagedHome(root, sessionID, home) && regularFileOrAbsent(settingsPath) && regularFileOrAbsent(grantsPath)) {
		return nil
	}
	var previous claudeGrants
	switch body, err := os.ReadFile(grantsPath); {
	case err == nil:
		// An unreadable record is an error: it names what Mjolnir may
		// remove.
		if err := json.Unmarshal(body, &previous); err != nil {
			return fmt.Errorf("parse sandbox grant record %s: %w", grantsPath, err)
		}
	case errors.Is(err, fs.ErrNotExist):
	default:
		return fmt.Errorf("read %s: %w", grantsPath, err)
	}
	var desired claudeGrants
	var commonDirs []string
	if policy == core.ExecutionPolicyConfiguredApprovals {
		targets := resolveGitSandboxTargets(sandbox.gitRoots, sandbox.approvedRoots)
		for _, target := range targets {
			if target.isWorktree {
				desired.allowWrite = claudeGrantsInsert(desired.allowWrite, target.commonDir)
			}
		}
		access := newGitAccess(targets)
		for _, commonDir := range access.commonDirs() {
			commonDirs = gitSandboxSetInsert(commonDirs, commonDir)
		}
		for _, path := range access.claudeDenials(true) {
			desired.denyWrite = claudeGrantsInsert(desired.denyWrite, path)
		}
		// Owner roots kept for a borrowed child are additional directories
		// to Claude whether or not it works in them. Their hooks and
		// configuration need the protection a working directory has,
		// though nothing more is granted.
		var covered []string
		for _, target := range targets {
			covered = append(covered, target.commonDir)
		}
		var preserved []gitSandboxTarget
		for _, target := range resolveGitSandboxTargets(sandbox.approvedRoots, sandbox.approvedRoots) {
			if !slices.Contains(covered, target.commonDir) {
				preserved = append(preserved, target)
			}
		}
		preservedAccess := newGitAccess(preserved)
		for _, commonDir := range preservedAccess.commonDirs() {
			commonDirs = gitSandboxSetInsert(commonDirs, commonDir)
		}
		for _, path := range preservedAccess.claudeDenials(false) {
			desired.denyWrite = claudeGrantsInsert(desired.denyWrite, path)
		}
	}
	if previous.isEmpty() && desired.isEmpty() {
		return nil
	}

	var original any = jsonvalue.Object{}
	switch body, err := os.ReadFile(settingsPath); {
	case err == nil:
		original, err = jsonvalue.Parse(body)
		if err != nil {
			return fmt.Errorf("parse staged Claude settings %s: %w", settingsPath, err)
		}
	case errors.Is(err, fs.ErrNotExist):
	default:
		return fmt.Errorf("read %s: %w", settingsPath, err)
	}
	object, ok := original.(jsonvalue.Object)
	if !ok {
		return fmt.Errorf("%s must be a JSON object", settingsPath)
	}
	settings := object.Clone()
	owned, err := planClaudeGrants(&settings, &previous, &desired)
	if err != nil {
		return fmt.Errorf("edit staged Claude settings %s: %w", settingsPath, err)
	}

	union := previous.union(&owned)
	if err := writeClaudeGrants(grantsPath, &union); err != nil {
		return err
	}
	if !subagentsJSONEqual(settings, original) {
		body, err := workerRuntimeMarshalPretty(settings)
		if err != nil {
			return err
		}
		body = append(body, '\n')
		if err := core.AtomicWrite(settingsPath, body); err != nil {
			return fmt.Errorf("write staged Claude settings %s: %w", settingsPath, err)
		}
	}
	if len(commonDirs) > 0 {
		// Missing `hooks` and `modules` would be materialized by Claude's
		// sandbox as empty files in each directory it can write, so create
		// them first. Include merged settings allowWrite so user-authored
		// grants enclosing a subdirectory session's `.git` are covered.
		writable := append(gitSandboxCanonicalAll(sandbox.approvedRoots), claudeAllowWrite(settings)...)
		for _, commonDir := range commonDirs {
			if gitSandboxInside(writable, commonDir) {
				ensureGitAdminDirs(commonDir, "hooks", "modules")
			}
		}
	}
	return writeClaudeGrants(grantsPath, &owned)
}

func claudeAllowWrite(settings jsonvalue.Object) []string {
	sandboxValue, ok := settings.Get("sandbox")
	if !ok {
		return nil
	}
	sandbox, ok := sandboxValue.(jsonvalue.Object)
	if !ok {
		return nil
	}
	filesystemValue, ok := sandbox.Get("filesystem")
	if !ok {
		return nil
	}
	filesystem, ok := filesystemValue.(jsonvalue.Object)
	if !ok {
		return nil
	}
	entriesValue, ok := filesystem.Get("allowWrite")
	if !ok {
		return nil
	}
	entries, ok := entriesValue.([]any)
	if !ok {
		return nil
	}
	var roots []string
	for _, entry := range entries {
		if text, ok := entry.(string); ok && filepath.IsAbs(text) {
			roots = append(roots, gitSandboxCanonical(text))
		}
	}
	return roots
}

func writeClaudeGrants(path string, grants *claudeGrants) error {
	if grants.isEmpty() {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("remove %s: %w", path, err)
		}
		return nil
	}
	body, err := workerRuntimeMarshalPretty(grants)
	if err != nil {
		return err
	}
	body = append(body, '\n')
	if err := core.AtomicWrite(path, body); err != nil {
		return fmt.Errorf("write sandbox grant record %s: %w", path, err)
	}
	return nil
}

// planClaudeGrants brings `sandbox.filesystem` to desired, removing previous
// entries that no longer apply. It returns the entries Mjolnir now owns; an
// entry that was already present and not in previous is the person's own
// and is neither recorded nor ever removed.
func planClaudeGrants(settings *jsonvalue.Object, previous, desired *claudeGrants) (claudeGrants, error) {
	var owned claudeGrants
	sandboxValue, _ := settings.Get("sandbox")
	existingSandbox, isSandbox := sandboxValue.(jsonvalue.Object)
	hadSandbox := isSandbox && len(existingSandbox) == 0
	hadFilesystem := false
	if isSandbox {
		filesystemValue, _ := existingSandbox.Get("filesystem")
		filesystem, isFilesystem := filesystemValue.(jsonvalue.Object)
		hadFilesystem = isFilesystem && len(filesystem) == 0
	}
	for _, list := range []struct {
		key      string
		previous []string
		desired  []string
		owned    *[]string
	}{
		{"allowWrite", previous.allowWrite, desired.allowWrite, &owned.allowWrite},
		{"denyWrite", previous.denyWrite, desired.denyWrite, &owned.denyWrite},
	} {
		if len(list.previous) == 0 && len(list.desired) == 0 {
			continue
		}
		sandboxValue, present := settings.Get("sandbox")
		if !present {
			sandboxValue = jsonvalue.Object{}
			settings.Set("sandbox", sandboxValue)
		}
		sandbox, ok := sandboxValue.(jsonvalue.Object)
		if !ok {
			return claudeGrants{}, errors.New("sandbox must be a JSON object")
		}
		filesystemValue, present := sandbox.Get("filesystem")
		if !present {
			filesystemValue = jsonvalue.Object{}
			sandbox.Set("filesystem", filesystemValue)
		}
		filesystem, ok := filesystemValue.(jsonvalue.Object)
		if !ok {
			return claudeGrants{}, errors.New("sandbox.filesystem must be a JSON object")
		}
		entriesValue, present := filesystem.Get(list.key)
		if !present {
			entriesValue = []any{}
			filesystem.Set(list.key, entriesValue)
		}
		entries, ok := entriesValue.([]any)
		if !ok {
			return claudeGrants{}, fmt.Errorf("sandbox.filesystem.%s must be a JSON array", list.key)
		}
		kept := make([]any, 0, len(entries))
		for _, entry := range entries {
			text, isText := entry.(string)
			if !isText || !slices.Contains(list.previous, text) || slices.Contains(list.desired, text) {
				kept = append(kept, entry)
			}
		}
		entries = kept
		for _, entry := range list.desired {
			present := slices.ContainsFunc(entries, func(existing any) bool { return existing == entry })
			if !present {
				entries = append(entries, entry)
			}
			if !present || slices.Contains(list.previous, entry) {
				*list.owned = claudeGrantsInsert(*list.owned, entry)
			}
		}
		if len(entries) == 0 {
			filesystem.SwapDelete(list.key)
		} else {
			filesystem.Set(list.key, entries)
		}
		sandbox.Set("filesystem", filesystem)
		settings.Set("sandbox", sandbox)
	}
	pruneEmptySandbox(settings, hadSandbox, hadFilesystem)
	return owned, nil
}

// pruneEmptySandbox drops the `sandbox.filesystem` and `sandbox` objects
// this edit created or emptied, leaving objects the person left empty as
// they were.
func pruneEmptySandbox(settings *jsonvalue.Object, keptSandbox, keptFilesystem bool) {
	sandboxValue, _ := settings.Get("sandbox")
	sandbox, ok := sandboxValue.(jsonvalue.Object)
	if !ok {
		return
	}
	filesystemValue, _ := sandbox.Get("filesystem")
	if filesystem, ok := filesystemValue.(jsonvalue.Object); ok && len(filesystem) == 0 && !keptFilesystem {
		sandbox.SwapDelete("filesystem")
		settings.Set("sandbox", sandbox)
	}
	if len(sandbox) == 0 && !keptSandbox {
		settings.SwapDelete("sandbox")
	}
}
