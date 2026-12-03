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

//go:build unix

package worker

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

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
	// Git directories enclosing them are the ones granted.
	gitRoots []string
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

// protectedPaths are the paths that must stay read-only: hooks and
// configuration run or steer code outside the sandbox.
func (t *gitSandboxTarget) protectedPaths() []string {
	return []string{
		filepath.Join(t.commonDir, "hooks"),
		filepath.Join(t.commonDir, "config"),
		filepath.Join(t.commonDir, "config.lock"),
		filepath.Join(t.gitDir, "config.worktree"),
		filepath.Join(t.gitDir, "commondir"),
	}
}

// codexReadOnlyPaths are the read-only entries of a Codex profile. Hooks,
// configuration and a worktree's `config.worktree` are listed even when
// absent, so the sandbox cannot create one that later runs outside it.
// `commondir` (read by Git, so an empty mount breaks it) and `config.lock`
// are listed only when present.
func (t *gitSandboxTarget) codexReadOnlyPaths() []string {
	configWorktree := filepath.Join(t.gitDir, "config.worktree")
	paths := []string{
		filepath.Join(t.commonDir, "hooks"),
		filepath.Join(t.commonDir, "config"),
	}
	if t.isWorktree || gitSandboxExists(configWorktree) {
		paths = append(paths, configWorktree)
	}
	for _, path := range []string{
		filepath.Join(t.commonDir, "config.lock"),
		filepath.Join(t.gitDir, "commondir"),
	} {
		if gitSandboxExists(path) {
			paths = append(paths, path)
		}
	}
	return paths
}

// gitSandboxPathCompare is Rust's Path ordering: component by component.
func gitSandboxPathCompare(a, b string) int {
	left, right := workerRuntimePathComponents(a), workerRuntimePathComponents(b)
	for index := range min(len(left), len(right)) {
		if order := strings.Compare(left[index], right[index]); order != 0 {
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

// resolveGitSandboxTargets resolves the Git directories enclosing roots. A
// root that does not exist, lies in no repository, or names Git directories
// the workspace has no claim to contributes nothing.
//
// A workspace controls its own `.git` file and the `commondir` file of a Git
// directory inside it, so neither is trusted to point anywhere. Every target
// must be a real Git directory; one outside roots must also be the
// administrative directory its own repository made for this working tree
// (`<common>/worktrees/<name>`, whose `gitdir` file points back at the
// `.git` file that names it).
func resolveGitSandboxTargets(roots []string) []gitSandboxTarget {
	approved := make([]string, len(roots))
	for index, root := range roots {
		approved[index] = gitSandboxCanonical(root)
	}
	var targets []gitSandboxTarget
	for _, root := range roots {
		if !filepath.IsAbs(root) {
			continue
		}
		if info, err := os.Stat(root); err != nil || !info.IsDir() {
			continue
		}
		var dotgit, base string
		for _, ancestor := range gitSandboxAncestors(root) {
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

// gitSandboxInside is whether directory lies at or below one of approved,
// compared by component as Rust's Path::starts_with does.
func gitSandboxInside(approved []string, directory string) bool {
	return slices.ContainsFunc(approved, func(root string) bool {
		_, ok := workerRuntimeStripPrefix(directory, root)
		return ok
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
	text, err := os.ReadFile(dotgit)
	if err != nil {
		return gitSandboxTarget{}, false, fmt.Errorf("read gitfile %s: %w", dotgit, err)
	}
	pointer := ""
	for _, line := range gitSandboxLines(string(text)) {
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
	if text, err := os.ReadFile(filepath.Join(gitDir, "commondir")); err == nil {
		common, err := core.Canonicalize(core.Join(gitDir, strings.TrimSpace(string(text))))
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
		if text, err := os.ReadFile(filepath.Join(gitDir, "gitdir")); err == nil {
			if resolved, err := core.Canonicalize(core.Join(gitDir, strings.TrimSpace(string(text)))); err == nil {
				backlink = resolved
			}
		}
		named, namedErr := core.Canonicalize(dotgit)
		if !administrative || backlink == "" || namedErr != nil || !core.PathEqual(backlink, named) {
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
	targets := resolveGitSandboxTargets(sandbox.gitRoots)
	writable := slices.Concat(sandbox.directories, inherited)
	for _, target := range targets {
		writable = append(writable, target.commonDir, target.gitDir)
	}
	for _, directory := range writable {
		if filepath.IsAbs(directory) {
			grants[directory] = "write"
		}
	}
	for index := range targets {
		for _, protected := range targets[index].codexReadOnlyPaths() {
			grants[protected] = "read"
		}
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

func (g *claudeGrants) UnmarshalJSON(data []byte) error {
	var wire struct {
		AllowWrite *[]string `json:"allowWrite"`
		DenyWrite  *[]string `json:"denyWrite"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	*g = claudeGrants{}
	if wire.AllowWrite != nil {
		g.allowWrite = claudeGrantsUnion(*wire.AllowWrite, nil)
	}
	if wire.DenyWrite != nil {
		g.denyWrite = claudeGrantsUnion(*wire.DenyWrite, nil)
	}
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
		if err := json.Unmarshal(body, &previous); err != nil {
			slog.Warn("ignoring unreadable sandbox grant record", "path", grantsPath, "error", err)
			previous = claudeGrants{}
		}
	case errors.Is(err, fs.ErrNotExist):
	default:
		return fmt.Errorf("read %s: %w", grantsPath, err)
	}
	var desired claudeGrants
	if policy == core.ExecutionPolicyConfiguredApprovals {
		for _, target := range resolveGitSandboxTargets(sandbox.gitRoots) {
			if target.isWorktree {
				desired.allowWrite = claudeGrantsInsert(desired.allowWrite, target.commonDir)
			}
			for _, path := range target.protectedPaths() {
				desired.denyWrite = claudeGrantsInsert(desired.denyWrite, path)
			}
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
	return writeClaudeGrants(grantsPath, &owned)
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
