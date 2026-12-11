// Port of the tests in mj-worker/src/worker_runtime/git_sandbox.rs.
//
// Unix only: a Windows worker stages no Git sandbox for its harness, which
// is #1796 (its launch registers none, workerIntegrationRegistrationsReady).

//go:build unix

package worker

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type gitSandboxRepositories struct {
	base     string
	clone    string
	worktree string
}

// gitSandboxTestRepositories is a clone with a subdirectory and a linked
// worktree, built by real Git.
func gitSandboxTestRepositories(t *testing.T) gitSandboxRepositories {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	clone := filepath.Join(base, "clone")
	if err := os.MkdirAll(filepath.Join(clone, "crates/foo"), 0o777); err != nil {
		t.Fatal(err)
	}
	testSupportGit(clone, "init", "-q", "-b", "main")
	testSupportGit(clone, "config", "user.name", "Sandbox Test")
	testSupportGit(clone, "config", "user.email", "sandbox@example.invalid")
	if err := os.WriteFile(filepath.Join(clone, "crates/foo/lib.rs"), []byte("\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	testSupportGit(clone, "add", ".")
	testSupportGit(clone, "commit", "-qm", "base")
	worktree := filepath.Join(base, "linked")
	testSupportGit(clone, "worktree", "add", "-qb", "feature", worktree)
	return gitSandboxRepositories{base: base, clone: clone, worktree: worktree}
}

func gitSandboxTestSandbox(gitRoots, directories []string) *gitHarnessSandbox {
	return &gitHarnessSandbox{directories: directories, gitRoots: gitRoots, approvedRoots: slices.Clone(gitRoots)}
}

func TestGitDirectoriesResolveFromACloneASubdirectoryAndALinkedWorktree(t *testing.T) {
	repositories := gitSandboxTestRepositories(t)
	plain := filepath.Join(repositories.base, "plain")
	if err := os.Mkdir(plain, 0o777); err != nil {
		t.Fatal(err)
	}
	gitDir := filepath.Join(repositories.clone, ".git")
	worktreeDir := filepath.Join(gitDir, "worktrees/linked")

	roots := []string{
		filepath.Join(repositories.clone, "crates/foo"),
		repositories.clone,
		repositories.worktree,
		filepath.Join(repositories.worktree, "crates"),
		plain,
		filepath.Join(repositories.base, "missing"),
		"relative",
	}
	targets := resolveGitSandboxTargets(roots, roots)
	// The scratch directory may itself sit inside a repository; the plain
	// directory resolves to that one, which is not under test.
	targets = slices.DeleteFunc(targets, func(target gitSandboxTarget) bool {
		_, inside := workerRuntimeStripPrefix(target.gitDir, repositories.clone)
		return !inside
	})

	want := []gitSandboxTarget{
		{gitDir: gitDir, commonDir: gitDir, isWorktree: false},
		{gitDir: worktreeDir, commonDir: gitDir, isWorktree: true},
	}
	if !reflect.DeepEqual(targets, want) {
		t.Fatalf("%+v, want %+v", targets, want)
	}
}

func TestCodexProfileGrantsGitDirectoriesAndKeepsHooksAndConfigReadOnly(t *testing.T) {
	repositories := gitSandboxTestRepositories(t)
	gitDir := filepath.Join(repositories.clone, ".git")
	worktreeDir := filepath.Join(gitDir, "worktrees/linked")
	memory := filepath.Join(repositories.base, "memory")
	inherited := filepath.Join(repositories.base, "inherited")
	config, err := core.TOMLTableFromStr(fmt.Sprintf("[sandbox_workspace_write]\nwritable_roots = [%q, \"relative\"]\n", inherited))
	if err != nil {
		t.Fatal(err)
	}
	sandbox := gitSandboxTestSandbox([]string{repositories.worktree}, []string{repositories.clone, memory})

	changed, err := configureCodexPermissions(config, "config.toml", core.ExecutionPolicyConfiguredApprovals, sandbox)
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("the first staging changed nothing")
	}
	changed, err = configureCodexPermissions(config, "config.toml", core.ExecutionPolicyConfiguredApprovals, sandbox)
	if err != nil {
		t.Fatal(err)
	}
	if changed {
		t.Fatal("staging the same session twice is a no-op")
	}

	if config["default_permissions"] != codexSandboxProfile {
		t.Fatalf("default_permissions = %v", config["default_permissions"])
	}
	profile := config["permissions"].(map[string]any)[codexSandboxProfile].(map[string]any)
	if profile["extends"] != ":workspace" {
		t.Fatalf("extends = %v", profile["extends"])
	}
	if profile["network"].(map[string]any)["enabled"] != true {
		t.Fatalf("network = %v", profile["network"])
	}
	filesystem := map[string]string{}
	for path, access := range profile["filesystem"].(map[string]any) {
		filesystem[path] = access.(string)
	}
	expected := map[string]string{}
	for _, writable := range []string{repositories.clone, memory, inherited, gitDir, worktreeDir} {
		expected[writable] = "write"
	}
	// A clone and a worktree both have hooks and configuration to protect,
	// and a worktree its (here absent) `config.worktree`. On Linux, missing
	// lock and pointer files (`config.lock`) are omitted because bubblewrap
	// mounts an empty file there; off Linux they stay denied when absent.
	// The worktrees directory is read-only around the session's own.
	protected := []string{
		filepath.Join(gitDir, "hooks"),
		filepath.Join(gitDir, "config"),
		filepath.Join(gitDir, "config.worktree"),
		filepath.Join(gitDir, "modules"),
		filepath.Join(gitDir, "worktrees"),
		filepath.Join(worktreeDir, "config.worktree"),
		filepath.Join(worktreeDir, "commondir"),
	}
	if !sandboxMaterializesMissingReadOnly {
		protected = append(protected, filepath.Join(gitDir, "config.lock"))
	}
	for _, entry := range protected {
		expected[entry] = "read"
	}
	if !maps.Equal(filesystem, expected) {
		t.Fatalf("filesystem %v, want %v", filesystem, expected)
	}
	// A gitfile is not a directory Codex can mount over.
	if _, ok := filesystem[filepath.Join(repositories.worktree, ".git")]; ok {
		t.Fatal("the gitfile was granted")
	}
}

func TestCodexProfileProtectsHooksAndWorktreeConfigThatDoNotExistYet(t *testing.T) {
	repositories := gitSandboxTestRepositories(t)
	gitDir := filepath.Join(repositories.clone, ".git")
	worktreeDir := filepath.Join(gitDir, "worktrees/linked")
	if err := os.RemoveAll(filepath.Join(gitDir, "hooks")); err != nil {
		t.Fatal(err)
	}
	profile := func(roots []string) []string {
		t.Helper()
		config := map[string]any{}
		if _, err := configureCodexPermissions(config, "config.toml", core.ExecutionPolicyConfiguredApprovals, gitSandboxTestSandbox(roots, nil)); err != nil {
			t.Fatal(err)
		}
		filesystem := config["permissions"].(map[string]any)[codexSandboxProfile].(map[string]any)["filesystem"].(map[string]any)
		var read []string
		for path, access := range filesystem {
			if access == "read" {
				read = append(read, path)
			}
		}
		slices.Sort(read)
		return read
	}
	sorted := func(paths ...string) []string {
		slices.Sort(paths)
		return paths
	}

	// Without them the sandbox could create a hook or a worktree config
	// that Git later runs outside it.
	wantWorktree := []string{
		filepath.Join(gitDir, "hooks"),
		filepath.Join(gitDir, "config"),
		filepath.Join(gitDir, "config.worktree"),
		filepath.Join(gitDir, "modules"),
		filepath.Join(gitDir, "worktrees"),
		filepath.Join(worktreeDir, "config.worktree"),
		filepath.Join(worktreeDir, "commondir"),
	}
	wantClone := []string{
		filepath.Join(gitDir, "hooks"),
		filepath.Join(gitDir, "config"),
		filepath.Join(gitDir, "config.worktree"),
		filepath.Join(gitDir, "modules"),
		filepath.Join(worktreeDir, "config.worktree"),
		filepath.Join(worktreeDir, "commondir"),
		filepath.Join(worktreeDir, "gitdir"),
	}
	if !sandboxMaterializesMissingReadOnly {
		wantWorktree = append(wantWorktree, filepath.Join(gitDir, "config.lock"))
		wantClone = append(wantClone, filepath.Join(gitDir, "config.lock"))
	}
	if got, want := profile([]string{repositories.worktree}), sorted(wantWorktree...); !slices.Equal(got, want) {
		t.Fatalf("%q, want %q", got, want)
	}
	// A clone has no `commondir` (an empty one breaks Git on Linux) but may
	// name a `config.worktree` into being; its existing worktree is protected.
	if got, want := profile([]string{repositories.clone}), sorted(wantClone...); !slices.Equal(got, want) {
		t.Fatalf("%q, want %q", got, want)
	}
}

// gitSandboxSiblingFixture is the repositories plus a second linked
// worktree, `sibling`.
func gitSandboxSiblingFixture(t *testing.T) (gitSandboxRepositories, string) {
	t.Helper()
	repositories := gitSandboxTestRepositories(t)
	sibling := filepath.Join(repositories.base, "sibling")
	testSupportGit(repositories.clone, "worktree", "add", "-q", "-b", "sibling", sibling)
	return repositories, sibling
}

func gitSandboxClaudeDenials(t *testing.T, home string) []string {
	t.Helper()
	settings := gitSandboxClaudeSettings(t, home)
	var deny []string
	for _, entry := range settings["sandbox"].(map[string]any)["filesystem"].(map[string]any)["denyWrite"].([]any) {
		deny = append(deny, entry.(string))
	}
	return deny
}

func TestAWorktreeSessionCannotReachItsSiblingsInCodexOrClaude(t *testing.T) {
	repositories, _ := gitSandboxSiblingFixture(t)
	gitDir := filepath.Join(repositories.clone, ".git")
	mine := filepath.Join(gitDir, "worktrees/linked")
	theirs := filepath.Join(gitDir, "worktrees/sibling")
	// The worktree alone, and a borrowed child whose owner clone is an
	// approved root but not a place it works in.
	for _, approved := range [][]string{
		{repositories.worktree},
		{repositories.worktree, repositories.clone},
	} {
		sandbox := &gitHarnessSandbox{
			gitRoots:      []string{repositories.worktree},
			approvedRoots: approved,
		}
		config := map[string]any{}
		if _, err := configureCodexPermissions(config, "config.toml", core.ExecutionPolicyConfiguredApprovals, sandbox); err != nil {
			t.Fatal(err)
		}
		filesystem := config["permissions"].(map[string]any)[codexSandboxProfile].(map[string]any)["filesystem"].(map[string]any)
		access := func(path string) any { return filesystem[path] }
		// Codex lets the child entry beat the read-only directory above.
		for path, want := range map[string]any{
			filepath.Join(gitDir, "worktrees"):       "read",
			mine:                                     "write",
			filepath.Join(mine, "config.worktree"):   "read",
			theirs:                                   nil,
			filepath.Join(gitDir, "config.worktree"): "read",
		} {
			if got := access(path); got != want {
				t.Fatalf("%q with approved %q: %v, want %v", path, approved, got, want)
			}
		}

		root := filepath.Join(repositories.base, "worker")
		home := gitSandboxClaudeHome(t, root)
		if err := configureClaudeGitSandbox(root, "session", home, core.ExecutionPolicyConfiguredApprovals, sandbox); err != nil {
			t.Fatal(err)
		}
		deny := gitSandboxClaudeDenials(t, home)
		for _, denied := range []string{
			theirs,
			filepath.Join(mine, "config.worktree"),
			filepath.Join(mine, "commondir"),
			filepath.Join(gitDir, "hooks"),
			filepath.Join(gitDir, "config.worktree"),
		} {
			if !slices.Contains(deny, denied) {
				t.Fatalf("denyWrite %q lacks %s", deny, denied)
			}
		}
		if slices.Contains(deny, mine) {
			t.Fatalf("denyWrite %q holds the session's own directory", deny)
		}
		if err := os.RemoveAll(root); err != nil {
			t.Fatal(err)
		}
	}
}

func TestACloneSessionProtectsTheConfigurationAndBacklinksOfExistingWorktrees(t *testing.T) {
	repositories, _ := gitSandboxSiblingFixture(t)
	gitDir := filepath.Join(repositories.clone, ".git")
	sandbox := gitSandboxTestSandbox([]string{repositories.clone}, nil)

	config := map[string]any{}
	if _, err := configureCodexPermissions(config, "config.toml", core.ExecutionPolicyConfiguredApprovals, sandbox); err != nil {
		t.Fatal(err)
	}
	filesystem := config["permissions"].(map[string]any)[codexSandboxProfile].(map[string]any)["filesystem"].(map[string]any)
	for _, name := range []string{"linked", "sibling"} {
		for _, file := range []string{"config.worktree", "commondir", "gitdir"} {
			protected := filepath.Join(gitDir, "worktrees", name, file)
			if filesystem[protected] != "read" {
				t.Fatalf("%s: %v", protected, filesystem[protected])
			}
		}
	}
	// The clone may add worktrees, so their directory stays writable.
	if _, ok := filesystem[filepath.Join(gitDir, "worktrees")]; ok {
		t.Fatal("the worktrees directory was listed")
	}

	root := filepath.Join(repositories.base, "worker")
	home := gitSandboxClaudeHome(t, root)
	if err := configureClaudeGitSandbox(root, "session", home, core.ExecutionPolicyConfiguredApprovals, sandbox); err != nil {
		t.Fatal(err)
	}
	if deny := gitSandboxClaudeDenials(t, home); !slices.Contains(deny, filepath.Join(gitDir, "worktrees/sibling/gitdir")) {
		t.Fatalf("denyWrite %q", deny)
	}
}

func TestAPointerFileThatIsNotARegularFileIsSkippedWithoutBlocking(t *testing.T) {
	repositories, _ := gitSandboxSiblingFixture(t)
	workspace := filepath.Join(repositories.base, "workspace")
	fifo := func(path string) {
		t.Helper()
		if err := syscall.Mkfifo(path, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	resolve := func(roots []string) []gitSandboxTarget {
		t.Helper()
		done := make(chan []gitSandboxTarget, 1)
		go func() { done <- resolveGitSandboxTargets(roots, roots) }()
		select {
		case targets := <-done:
			return targets
		case <-time.After(10 * time.Second):
			t.Fatal("a FIFO pointer file blocked the resolver")
			return nil
		}
	}

	// `.git` itself.
	if err := os.MkdirAll(filepath.Join(workspace, "a"), 0o777); err != nil {
		t.Fatal(err)
	}
	fifo(filepath.Join(workspace, "a/.git"))
	if got := resolve([]string{filepath.Join(workspace, "a")}); len(got) != 0 {
		t.Fatalf("%+v", got)
	}

	// `commondir` of a Git directory the workspace made.
	forged := filepath.Join(workspace, "b")
	for _, directory := range []string{"fake/objects", "fake/refs"} {
		if err := os.MkdirAll(filepath.Join(forged, directory), 0o777); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(forged, "fake/HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(forged, ".git"), []byte("gitdir: fake\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fifo(filepath.Join(forged, "fake/commondir"))
	if got := resolve([]string{forged}); len(got) != 0 {
		t.Fatalf("%+v", got)
	}

	// `gitdir` of an external worktree's administrative directory.
	backlink := filepath.Join(repositories.clone, ".git/worktrees/linked/gitdir")
	if err := os.Remove(backlink); err != nil {
		t.Fatal(err)
	}
	fifo(backlink)
	if got := resolve([]string{repositories.worktree}); len(got) != 0 {
		t.Fatalf("%+v", got)
	}
}

func TestInitializedSubmodulesStayReadOnlyUnlessTheSessionWorksInOne(t *testing.T) {
	repositories := gitSandboxTestRepositories(t)
	gitDir := filepath.Join(repositories.clone, ".git")
	for _, name := range []string{"sub", "other", "libs/a", "libs/b"} {
		source := filepath.Join(repositories.base, strings.ReplaceAll(name, "/", "-")+"-source")
		if err := os.Mkdir(source, 0o777); err != nil {
			t.Fatal(err)
		}
		testSupportGit(source, "init", "-q", "-b", "main")
		testSupportGit(source, "config", "user.name", "Sandbox Test")
		testSupportGit(source, "config", "user.email", "sandbox@example.invalid")
		testSupportGit(source, "commit", "-q", "--allow-empty", "-m", "base")
		testSupportGit(repositories.clone, "-c", "protocol.file.allow=always", "submodule", "add", "-q", source, name)
	}
	modules := filepath.Join(gitDir, "modules")
	stage := func(gitRoots []string) (map[string]any, []string) {
		t.Helper()
		sandbox := &gitHarnessSandbox{gitRoots: gitRoots, approvedRoots: slices.Clone(gitRoots)}
		config := map[string]any{}
		if _, err := configureCodexPermissions(config, "config.toml", core.ExecutionPolicyConfiguredApprovals, sandbox); err != nil {
			t.Fatal(err)
		}
		codex := config["permissions"].(map[string]any)[codexSandboxProfile].(map[string]any)["filesystem"].(map[string]any)
		root := filepath.Join(repositories.base, "worker")
		home := gitSandboxClaudeHome(t, root)
		if err := configureClaudeGitSandbox(root, "session", home, core.ExecutionPolicyConfiguredApprovals, sandbox); err != nil {
			t.Fatal(err)
		}
		claude := gitSandboxClaudeDenials(t, home)
		if err := os.RemoveAll(root); err != nil {
			t.Fatal(err)
		}
		return codex, claude
	}
	expectCodex := func(codex map[string]any, path, want string) {
		t.Helper()
		if codex[path] != want {
			t.Fatalf("Codex %s: %v, want %s", path, codex[path], want)
		}
	}
	expectClaude := func(claude []string, path string, denied bool) {
		t.Helper()
		if slices.Contains(claude, path) != denied {
			t.Fatalf("Claude denyWrite %q: %s denied should be %v", claude, path, denied)
		}
	}

	// The clone's submodules (initialized ones, and any a later `git
	// submodule add` would create) cannot be reconfigured.
	codex, claude := stage([]string{repositories.clone})
	expectCodex(codex, modules, "read")
	expectClaude(claude, modules, true)

	// A session in one submodule works in its own directory only.
	codex, claude = stage([]string{repositories.clone, filepath.Join(repositories.clone, "sub")})
	expectCodex(codex, modules, "read")
	expectCodex(codex, filepath.Join(modules, "sub"), "write")
	expectCodex(codex, filepath.Join(modules, "sub/hooks"), "read")
	expectCodex(codex, filepath.Join(modules, "sub/config"), "read")
	expectClaude(claude, modules, false)
	expectClaude(claude, filepath.Join(modules, "sub"), false)
	expectClaude(claude, filepath.Join(modules, "other"), true)
	expectClaude(claude, filepath.Join(modules, "sub/hooks"), true)
	// A slash-named sibling (`libs/b`) is not hidden behind `libs`.
	expectClaude(claude, filepath.Join(modules, "libs"), true)

	codex, claude = stage([]string{repositories.clone, filepath.Join(repositories.clone, "libs/a")})
	expectCodex(codex, filepath.Join(modules, "libs/a"), "write")
	expectClaude(claude, filepath.Join(modules, "libs/b"), true)
	expectClaude(claude, filepath.Join(modules, "sub"), true)
	expectClaude(claude, filepath.Join(modules, "libs"), false)
	expectClaude(claude, filepath.Join(modules, "libs/a"), false)
	expectClaude(claude, filepath.Join(modules, "libs/a/hooks"), true)
}

func TestARootThatIsASymlinkIsResolvedWhereItLeads(t *testing.T) {
	repositories := gitSandboxTestRepositories(t)
	alias := filepath.Join(repositories.base, "alias")
	if err := os.Symlink(filepath.Join(repositories.worktree, "crates/foo"), alias); err != nil {
		t.Fatal(err)
	}

	targets := resolveGitSandboxTargets([]string{alias}, []string{alias})

	want := []gitSandboxTarget{{
		gitDir:     filepath.Join(repositories.clone, ".git/worktrees/linked"),
		commonDir:  filepath.Join(repositories.clone, ".git"),
		isWorktree: true,
	}}
	if !reflect.DeepEqual(targets, want) {
		t.Fatalf("%+v, want %+v", targets, want)
	}
}

func TestClaudeProtectsPreservedOwnerRootsTheChildDoesNotWorkIn(t *testing.T) {
	repositories := gitSandboxTestRepositories(t)
	gitDir := filepath.Join(repositories.clone, ".git")
	unrelated := filepath.Join(repositories.base, "unrelated")
	if err := os.Mkdir(unrelated, 0o777); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(repositories.base, "worker")
	home := gitSandboxClaudeHome(t, root)
	// The child works outside any repository; its owner's clone is only an
	// additional directory to Claude, writable and unprotected.
	if err := configureClaudeGitSandbox(root, "session", home, core.ExecutionPolicyConfiguredApprovals, &gitHarnessSandbox{
		approvedRoots: []string{unrelated, repositories.clone},
	}); err != nil {
		t.Fatal(err)
	}

	filesystem := gitSandboxClaudeSettings(t, home)["sandbox"].(map[string]any)["filesystem"].(map[string]any)
	deny := gitSandboxClaudeDenials(t, home)
	for _, name := range []string{"hooks", "config", "config.worktree", "modules"} {
		if protected := filepath.Join(gitDir, name); !slices.Contains(deny, protected) {
			t.Fatalf("denyWrite %q lacks %s", deny, protected)
		}
	}
	linked := filepath.Join(gitDir, "worktrees/linked")
	for _, name := range []string{"config.worktree", "commondir", "gitdir"} {
		if protected := filepath.Join(linked, name); !slices.Contains(deny, protected) {
			t.Fatalf("denyWrite %q lacks %s", deny, protected)
		}
	}
	// Nothing is granted: the child does not work in that repository.
	if _, ok := filesystem["allowWrite"]; ok {
		t.Fatalf("allowWrite %v", filesystem["allowWrite"])
	}
}

func TestAMalformedGrantRecordIsAnErrorThatLeavesTheSettingsAlone(t *testing.T) {
	repositories := gitSandboxTestRepositories(t)
	root := filepath.Join(repositories.base, "worker")
	home := gitSandboxClaudeHome(t, root)
	settings := []byte("{\"sandbox\": {\"enabled\": true}}\n")
	if err := os.WriteFile(filepath.Join(home, "settings.json"), settings, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, claudeGrantsFile), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}

	err := configureClaudeGitSandbox(root, "session", home, core.ExecutionPolicyConfiguredApprovals,
		gitSandboxTestSandbox([]string{repositories.worktree}, nil))

	if err == nil || !strings.Contains(err.Error(), "parse sandbox grant record") {
		t.Fatalf("error %v", err)
	}
	if after, readErr := os.ReadFile(filepath.Join(home, "settings.json")); readErr != nil || string(after) != string(settings) {
		t.Fatalf("settings %q (%v)", after, readErr)
	}
}

// The grant record decodes as serde decodes it: what serde reads is never an
// error here, and what serde refuses always is.
func TestTheGrantRecordReadsWhatSerdeReads(t *testing.T) {
	for _, accepted := range []struct {
		record     string
		allowWrite []string
		denyWrite  []string
	}{
		{`[]`, nil, nil},
		{`[["a"],["b"]]`, []string{"a"}, []string{"b"}},
		{`[["b","a"]]`, []string{"a", "b"}, nil},
		{`{"x":1e400,"allowWrite":["a"]}`, []string{"a"}, nil},
		{`{"x":"\udc00","denyWrite":["d"]}`, nil, []string{"d"}},
		{`{"AllowWrite":null,"allowWrite":[]}`, []string{}, nil},
		{`{"allowWrite":["\ud83d\ude00"]}`, []string{"😀"}, nil},
	} {
		var grants claudeGrants
		if err := json.Unmarshal([]byte(accepted.record), &grants); err != nil {
			t.Fatalf("%s: %v", accepted.record, err)
		}
		if len(grants.allowWrite) != len(accepted.allowWrite) || len(grants.denyWrite) != len(accepted.denyWrite) ||
			!slices.Equal(grants.allowWrite, accepted.allowWrite) && len(accepted.allowWrite) > 0 ||
			!slices.Equal(grants.denyWrite, accepted.denyWrite) && len(accepted.denyWrite) > 0 {
			t.Fatalf("%s: %+v", accepted.record, grants)
		}
	}
	for _, refused := range []string{
		`null`,
		`{"allowWrite":null}`,
		`{"allowWrite":[null]}`,
		`{"denyWrite":[1]}`,
		`{"allowWrite":[],"allowWrite":[]}`,
		`[null]`,
		`[[],[],[]]`,
		`"text"`,
		`{"allowWrite":["\ud800"]}`,
		`{"denyWrite":["\udc00"]}`,
		`[["a\ud800\u0041"]]`,
		`{"\udc00":1,"allowWrite":[]}`,
		"{\"allowWrite\":[\"\xff\"]}",
	} {
		var grants claudeGrants
		if err := json.Unmarshal([]byte(refused), &grants); err == nil {
			t.Fatalf("%s was accepted as %+v", refused, grants)
		}
	}
}

func TestCodexProfileKeepsAPersonsNetworkRefusal(t *testing.T) {
	network := func(sandboxWorkspaceWrite string) bool {
		t.Helper()
		config, err := core.TOMLTableFromStr(sandboxWorkspaceWrite)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := configureCodexPermissions(config, "config.toml", core.ExecutionPolicyConfiguredApprovals, gitSandboxTestSandbox(nil, nil)); err != nil {
			t.Fatal(err)
		}
		return config["permissions"].(map[string]any)[codexSandboxProfile].(map[string]any)["network"].(map[string]any)["enabled"].(bool)
	}
	if !network("") {
		t.Fatal("no setting must keep the network")
	}
	if !network("[sandbox_workspace_write]\nnetwork_access = true\n") {
		t.Fatal("network_access = true must keep the network")
	}
	if network("[sandbox_workspace_write]\nnetwork_access = false\n") {
		t.Fatal("network_access = false must be kept")
	}
}

func TestAWorkspaceCannotPointTheSandboxAtGitDirectoriesThatAreNotItsOwn(t *testing.T) {
	repositories := gitSandboxTestRepositories(t)
	admin := filepath.Join(repositories.clone, ".git/worktrees/linked")
	other := filepath.Join(repositories.base, "other")
	testSupportGit(repositories.clone, "worktree", "add", "-q", "-b", "other", other)
	workspace := filepath.Join(repositories.base, "workspace")
	plant := func(name, gitfile string) string {
		t.Helper()
		root := filepath.Join(workspace, name)
		if err := os.MkdirAll(root, 0o777); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, ".git"), []byte(gitfile), 0o644); err != nil {
			t.Fatal(err)
		}
		return root
	}
	resolve := func(root string) []gitSandboxTarget { return resolveGitSandboxTargets([]string{root}, []string{root}) }
	pointingAt := func(directory string) string { return fmt.Sprintf("gitdir: %s\n", directory) }

	// A directory that is no repository (an `.ssh`).
	ssh := filepath.Join(repositories.base, "victim/.ssh")
	if err := os.MkdirAll(ssh, 0o777); err != nil {
		t.Fatal(err)
	}
	if got := resolve(plant("ssh", pointingAt(ssh))); len(got) != 0 {
		t.Fatalf("an .ssh directory was granted: %+v", got)
	}

	// An unrelated real repository, named directly or by one of its
	// worktrees' administrative directories that points back elsewhere.
	if got := resolve(plant("direct", pointingAt(filepath.Join(repositories.clone, ".git")))); len(got) != 0 {
		t.Fatalf("an unrelated repository was granted: %+v", got)
	}
	if got := resolve(plant("stolen", pointingAt(filepath.Join(repositories.clone, ".git/worktrees/other")))); len(got) != 0 {
		t.Fatalf("another worktree's directory was granted: %+v", got)
	}

	// A fake Git directory inside the workspace whose `commondir` leads to a
	// real repository outside it.
	forged := plant("forged", "gitdir: fake\n")
	for _, directory := range []string{"fake/objects", "fake/refs"} {
		if err := os.MkdirAll(filepath.Join(forged, directory), 0o777); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(forged, "fake/HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(forged, "fake/commondir"), []byte(filepath.Join(repositories.clone, ".git")), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := resolve(forged); len(got) != 0 {
		t.Fatalf("a forged commondir was granted: %+v", got)
	}

	// A `.git` symlink into a real repository outside the workspace.
	linked := filepath.Join(workspace, "linked-dotgit")
	if err := os.MkdirAll(linked, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(repositories.clone, ".git"), filepath.Join(linked, ".git")); err != nil {
		t.Fatal(err)
	}
	if got := resolve(linked); len(got) != 0 {
		t.Fatalf("a .git symlink was granted: %+v", got)
	}

	// A `.git` symlink to another checkout's gitfile does not borrow its
	// backlink.
	borrowed := filepath.Join(workspace, "linked-gitfile")
	if err := os.MkdirAll(borrowed, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(repositories.worktree, ".git"), filepath.Join(borrowed, ".git")); err != nil {
		t.Fatal(err)
	}
	if got := resolve(borrowed); len(got) != 0 {
		t.Fatalf("a borrowed gitfile was granted: %+v", got)
	}

	// A real external worktree proves ownership both ways and is accepted;
	// so is one whose directory moved when its repository is in the
	// workspace's approved roots.
	accepted := resolve(repositories.worktree)
	if len(accepted) != 1 || accepted[0].gitDir != admin {
		t.Fatalf("%+v", accepted)
	}
	moved := filepath.Join(repositories.base, "moved")
	if err := os.Rename(other, moved); err != nil {
		t.Fatal(err)
	}
	if got := resolve(moved); len(got) != 0 {
		t.Fatalf("the backlink no longer matches: %+v", got)
	}
	trusted := resolveGitSandboxTargets([]string{moved}, []string{moved, repositories.clone})
	if !slices.ContainsFunc(trusted, func(target gitSandboxTarget) bool {
		return target.isWorktree && target.gitDir == filepath.Join(repositories.clone, ".git/worktrees/other")
	}) {
		t.Fatalf("%+v", trusted)
	}
}

func TestCodexProfileYieldsToThePersonsPermissionsAndIsRemovedWhenUnconstrained(t *testing.T) {
	repositories := gitSandboxTestRepositories(t)
	sandbox := gitSandboxTestSandbox([]string{repositories.clone}, nil)
	parse := func(text string) map[string]any {
		t.Helper()
		config, err := core.TOMLTableFromStr(text)
		if err != nil {
			t.Fatal(err)
		}
		return config
	}
	stage := func(config map[string]any, policy core.ExecutionPolicy) bool {
		t.Helper()
		changed, err := configureCodexPermissions(config, "config.toml", policy, sandbox)
		if err != nil {
			t.Fatal(err)
		}
		return changed
	}

	for _, person := range []string{
		"default_permissions = \":read-only\"\n",
		"default_permissions = \"team\"\n[permissions.team]\nextends = \":workspace\"\n",
		"default_permissions = \"custom\"\n",
		"sandbox_mode = \"read-only\"\n",
	} {
		config := parse(person)
		if stage(config, core.ExecutionPolicyConfiguredApprovals) {
			t.Fatalf("%s: changed", person)
		}
		if !reflect.DeepEqual(config, parse(person)) {
			t.Fatalf("%s: %v", person, config)
		}
	}

	// codex-acp clamps these to workspace-write, so they give way.
	for _, clamped := range []string{
		"sandbox_mode = \"danger-full-access\"\n",
		"default_permissions = \":danger-full-access\"\n",
	} {
		config := parse(clamped)
		if !stage(config, core.ExecutionPolicyConfiguredApprovals) {
			t.Fatalf("%s: unchanged", clamped)
		}
		if config["default_permissions"] != codexSandboxProfile {
			t.Fatalf("%s: default_permissions = %v", clamped, config["default_permissions"])
		}
	}

	config := parse("sandbox_mode = \"workspace-write\"\n[tui]\nstatus = true\n")
	if !stage(config, core.ExecutionPolicyConfiguredApprovals) {
		t.Fatal("the profile was not staged")
	}
	if _, ok := config["permissions"]; !ok {
		t.Fatal("no permissions table")
	}
	// Moving the session to unconstrained removes only what this staged.
	if !stage(config, core.ExecutionPolicyUnconstrained) {
		t.Fatal("unconstrained removed nothing")
	}
	if !reflect.DeepEqual(config, parse("sandbox_mode = \"workspace-write\"\n[tui]\nstatus = true\n")) {
		t.Fatalf("%v", config)
	}
	team := parse("default_permissions = \"team\"\n[permissions.team]\nextends = \":workspace\"\n")
	if stage(team, core.ExecutionPolicyUnconstrained) {
		t.Fatal("the person's profile changed")
	}
	if !reflect.DeepEqual(team, parse("default_permissions = \"team\"\n[permissions.team]\nextends = \":workspace\"\n")) {
		t.Fatalf("%v", team)
	}
}

func gitSandboxClaudeHome(t *testing.T, root string) string {
	t.Helper()
	home := filepath.Join(root, "profile")
	if err := os.MkdirAll(home, 0o777); err != nil {
		t.Fatal(err)
	}
	return home
}

func gitSandboxClaudeSettings(t *testing.T, home string) map[string]any {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(home, "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	var settings map[string]any
	if err := json.Unmarshal(body, &settings); err != nil {
		t.Fatal(err)
	}
	return settings
}

func TestClaudeWorktreeGrantsFollowTheWorkspaceAndNeverTouchThePersonsEntries(t *testing.T) {
	repositories := gitSandboxTestRepositories(t)
	root := filepath.Join(repositories.base, "worker")
	home := gitSandboxClaudeHome(t, root)
	gitDir := filepath.Join(repositories.clone, ".git")
	common := gitDir
	hooks := filepath.Join(gitDir, "hooks")
	worktreeDir := filepath.Join(gitDir, "worktrees/linked")
	ownDeny := filepath.Join(gitDir, "config")
	initial, err := json.Marshal(map[string]any{
		"sandbox": map[string]any{
			"enabled": true,
			"filesystem": map[string]any{
				"allowWrite": []string{"/person/cache"},
				// The person already denies this path themselves.
				"denyWrite": []string{ownDeny, "/person/secret"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "settings.json"), initial, 0o644); err != nil {
		t.Fatal(err)
	}
	stage := func(policy core.ExecutionPolicy, roots []string) {
		t.Helper()
		if err := configureClaudeGitSandbox(root, "session", home, policy, gitSandboxTestSandbox(roots, nil)); err != nil {
			t.Fatal(err)
		}
	}
	texts := func(value any) []string {
		var out []string
		for _, entry := range value.([]any) {
			out = append(out, entry.(string))
		}
		return out
	}

	stage(core.ExecutionPolicyConfiguredApprovals, []string{repositories.worktree})
	settings := gitSandboxClaudeSettings(t, home)
	sandbox := settings["sandbox"].(map[string]any)
	if sandbox["enabled"] != true {
		t.Fatalf("enabled = %v", sandbox["enabled"])
	}
	filesystem := sandbox["filesystem"].(map[string]any)
	if got := texts(filesystem["allowWrite"]); !slices.Equal(got, []string{"/person/cache", common}) {
		t.Fatalf("allowWrite %q", got)
	}
	deny := texts(filesystem["denyWrite"])
	for _, protected := range []string{hooks, filepath.Join(worktreeDir, "commondir"), "/person/secret"} {
		if !slices.Contains(deny, protected) {
			t.Fatalf("denyWrite %q lacks %s", deny, protected)
		}
	}
	count := 0
	for _, entry := range deny {
		if entry == ownDeny {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("an entry the person already had is not duplicated: %q", deny)
	}
	// Staging again changes nothing.
	before, err := os.ReadFile(filepath.Join(home, "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	stage(core.ExecutionPolicyConfiguredApprovals, []string{repositories.worktree})
	if after, err := os.ReadFile(filepath.Join(home, "settings.json")); err != nil || string(after) != string(before) {
		t.Fatalf("restaging changed the settings (%v)", err)
	}

	// The session moves to a workspace with no repository: what was staged
	// goes, the person's entries (including the shared one) stay.
	stage(core.ExecutionPolicyConfiguredApprovals, nil)
	settings = gitSandboxClaudeSettings(t, home)
	want := map[string]any{
		"enabled": true,
		"filesystem": map[string]any{
			"allowWrite": []any{"/person/cache"},
			"denyWrite":  []any{ownDeny, "/person/secret"},
		},
	}
	if !reflect.DeepEqual(settings["sandbox"], want) {
		t.Fatalf("sandbox %v, want %v", settings["sandbox"], want)
	}
	if _, err := os.Stat(filepath.Join(home, claudeGrantsFile)); !os.IsNotExist(err) {
		t.Fatalf("the grant record survived: %v", err)
	}

	// Unconstrained removes the grants of a launch that had them, and a
	// session that never had any leaves no sandbox keys behind.
	stage(core.ExecutionPolicyConfiguredApprovals, []string{repositories.worktree})
	stage(core.ExecutionPolicyUnconstrained, []string{repositories.worktree})
	allow := gitSandboxClaudeSettings(t, home)["sandbox"].(map[string]any)["filesystem"].(map[string]any)["allowWrite"]
	if got := texts(allow); !slices.Equal(got, []string{"/person/cache"}) {
		t.Fatalf("allowWrite %q", got)
	}
	if _, err := os.Stat(filepath.Join(home, claudeGrantsFile)); !os.IsNotExist(err) {
		t.Fatalf("the grant record survived: %v", err)
	}

	bareRoot := filepath.Join(repositories.base, "bare-worker")
	bare := gitSandboxClaudeHome(t, bareRoot)
	if err := configureClaudeGitSandbox(bareRoot, "session", bare, core.ExecutionPolicyConfiguredApprovals, gitSandboxTestSandbox(nil, nil)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(bare, "settings.json")); !os.IsNotExist(err) {
		t.Fatalf("settings were written for a session without grants: %v", err)
	}
}

// gitSandboxStage stages both harnesses for gitRoots and returns Codex's
// filesystem entries and Claude's denyWrite.
func gitSandboxStage(t *testing.T, base string, gitRoots []string) (map[string]any, []string) {
	t.Helper()
	sandbox := &gitHarnessSandbox{gitRoots: gitRoots, approvedRoots: slices.Clone(gitRoots)}
	config := map[string]any{}
	if _, err := configureCodexPermissions(config, "config.toml", core.ExecutionPolicyConfiguredApprovals, sandbox); err != nil {
		t.Fatal(err)
	}
	codex := config["permissions"].(map[string]any)[codexSandboxProfile].(map[string]any)["filesystem"].(map[string]any)
	root := filepath.Join(base, "worker")
	home := gitSandboxClaudeHome(t, root)
	if err := configureClaudeGitSandbox(root, "session", home, core.ExecutionPolicyConfiguredApprovals, sandbox); err != nil {
		t.Fatal(err)
	}
	deny := gitSandboxClaudeDenials(t, home)
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	return codex, deny
}

func TestConfigLockCommondirAndGitdirAreProtectedOnlyWhenPresentInCodexAndClaude(t *testing.T) {
	repositories, sibling := gitSandboxSiblingFixture(t)
	gitDir := filepath.Join(repositories.clone, ".git")
	siblingDir := filepath.Join(gitDir, "worktrees", filepath.Base(sibling))
	linkedDir := filepath.Join(gitDir, "worktrees/linked")
	lock := filepath.Join(gitDir, "config.lock")
	check := func(roots []string, paths map[string]bool) {
		t.Helper()
		codex, deny := gitSandboxStage(t, repositories.base, roots)
		for path, present := range paths {
			if got := codex[path] == "read"; got != present {
				t.Fatalf("Codex read-only %s = %v, want %v", path, got, present)
			}
			if got := slices.Contains(deny, path); got != present {
				t.Fatalf("Claude denyWrite %s = %v, want %v (%q)", path, got, present, deny)
			}
		}
	}

	wantAbsent := !sandboxMaterializesMissingReadOnly
	// Transient config.lock is always omitted on Linux (even if present while
	// staging, so an in-flight lock is not pinned into the long-lived profile)
	// and always denied off Linux. Sibling backlinks are omitted only when
	// absent on Linux.
	check([]string{repositories.clone}, map[string]bool{
		lock:                                   wantAbsent,
		filepath.Join(siblingDir, "commondir"): true,
		filepath.Join(siblingDir, "gitdir"):    true,
		filepath.Join(siblingDir, "config.worktree"): true,
	})
	for _, name := range []string{"commondir", "gitdir"} {
		if err := os.Remove(filepath.Join(siblingDir, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(lock, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	check([]string{repositories.clone}, map[string]bool{
		lock:                                   wantAbsent,
		filepath.Join(siblingDir, "commondir"): wantAbsent,
		filepath.Join(siblingDir, "gitdir"):    wantAbsent,
		filepath.Join(siblingDir, "config.worktree"): true,
	})

	// A worktree's own `commondir` is what makes it a worktree, so it is
	// there; a submodule's Git directory has none and is checked below.
	check([]string{repositories.worktree}, map[string]bool{filepath.Join(linkedDir, "commondir"): true})
}

func TestClaudeProtectsConfigLockOfTheDirectoriesLeadingToASubmoduleOnlyWhenPresent(t *testing.T) {
	repositories := gitSandboxTestRepositories(t)
	gitDir := filepath.Join(repositories.clone, ".git")
	for _, name := range []string{"libs/a", "libs/b"} {
		source := filepath.Join(repositories.base, strings.ReplaceAll(name, "/", "-")+"-source")
		if err := os.Mkdir(source, 0o777); err != nil {
			t.Fatal(err)
		}
		testSupportGit(source, "init", "-q", "-b", "main")
		testSupportGit(source, "config", "user.name", "Sandbox Test")
		testSupportGit(source, "config", "user.email", "sandbox@example.invalid")
		testSupportGit(source, "commit", "-q", "--allow-empty", "-m", "base")
		testSupportGit(repositories.clone, "-c", "protocol.file.allow=always", "submodule", "add", "-q", source, name)
	}
	wantAbsent := !sandboxMaterializesMissingReadOnly
	libs := filepath.Join(gitDir, "modules/libs")
	roots := []string{repositories.clone, filepath.Join(repositories.clone, "libs/a")}
	_, deny := gitSandboxStage(t, repositories.base, roots)
	if !slices.Contains(deny, filepath.Join(libs, "hooks")) || slices.Contains(deny, filepath.Join(libs, "config.lock")) != wantAbsent {
		t.Fatalf("denyWrite %q", deny)
	}
	if err := os.WriteFile(filepath.Join(libs, "config.lock"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	_, deny = gitSandboxStage(t, repositories.base, roots)
	if slices.Contains(deny, filepath.Join(libs, "config.lock")) != wantAbsent {
		t.Fatalf("denyWrite %q mismatch for config.lock (want %v)", deny, wantAbsent)
	}
	// The submodule's own Git directory is marked a worktree but has no
	// `commondir`; on Linux it is omitted when absent, and off Linux denied.
	if slices.Contains(deny, filepath.Join(gitDir, "modules/libs/a/commondir")) != wantAbsent {
		t.Fatalf("denyWrite %q mismatch for absent commondir (want %v)", deny, wantAbsent)
	}
}

func gitSandboxRemoveAdminDirs(t *testing.T, gitDir string) {
	t.Helper()
	for _, name := range []string{"hooks", "modules"} {
		if err := os.RemoveAll(filepath.Join(gitDir, name)); err != nil {
			t.Fatal(err)
		}
	}
}

func gitSandboxExpectAdminDirs(t *testing.T, gitDir string, want fs.FileMode) {
	t.Helper()
	for _, name := range []string{"hooks", "modules"} {
		info, err := os.Lstat(filepath.Join(gitDir, name))
		if err != nil {
			t.Fatalf("%s was not created: %v", name, err)
		}
		if info.Mode() != want {
			t.Fatalf("%s mode %v, want %v", name, info.Mode(), want)
		}
	}
}

func gitSandboxExpectNoAdminDirs(t *testing.T, gitDir string) {
	t.Helper()
	for _, name := range []string{"hooks", "modules"} {
		if _, err := os.Lstat(filepath.Join(gitDir, name)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("%s was created: %v", name, err)
		}
	}
}

func gitSandboxClaudeStage(t *testing.T, base string, policy core.ExecutionPolicy, sandbox *gitHarnessSandbox) error {
	t.Helper()
	root := filepath.Join(base, "worker")
	home := gitSandboxClaudeHome(t, root)
	defer os.RemoveAll(root)
	return configureClaudeGitSandbox(root, "session", home, policy, sandbox)
}

func TestStagingCreatesMissingHooksAndModulesWithTheGitDirectorysModeUnderAUmask(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("bubblewrap materializes the missing paths on Linux only")
	}
	old := syscall.Umask(0o022)
	defer syscall.Umask(old)
	repositories := gitSandboxTestRepositories(t)
	gitDir := filepath.Join(repositories.clone, ".git")
	if err := os.Chmod(gitDir, 0o775|fs.ModeSetgid); err != nil {
		t.Fatal(err)
	}
	want := fs.ModeDir | fs.ModeSetgid | 0o775
	sandbox := gitSandboxTestSandbox([]string{repositories.clone}, nil)

	gitSandboxRemoveAdminDirs(t, gitDir)
	if _, err := configureCodexPermissions(map[string]any{}, "config.toml", core.ExecutionPolicyConfiguredApprovals, sandbox); err != nil {
		t.Fatal(err)
	}
	gitSandboxExpectAdminDirs(t, gitDir, want)

	gitSandboxRemoveAdminDirs(t, gitDir)
	if err := gitSandboxClaudeStage(t, repositories.base, core.ExecutionPolicyConfiguredApprovals, sandbox); err != nil {
		t.Fatal(err)
	}
	gitSandboxExpectAdminDirs(t, gitDir, want)
}

func TestPreparingGitAdminDirsLeavesWhateverIsAlreadyThere(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("bubblewrap materializes the missing paths on Linux only")
	}
	commonDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(commonDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, sub := range []string{"objects", "refs"} {
		if err := os.Mkdir(filepath.Join(commonDir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(commonDir, "existing"), 0o700); err != nil {
		t.Fatal(err)
	}
	elsewhere := t.TempDir()
	for name, link := range map[string]string{"linked": elsewhere, "dangling": filepath.Join(elsewhere, "missing")} {
		if err := os.Symlink(link, filepath.Join(commonDir, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(commonDir, "empty"), nil, 0o444); err != nil {
		t.Fatal(err)
	}
	names := []string{"existing", "linked", "dangling", "empty"}
	before := map[string]fs.FileInfo{}
	for _, name := range names {
		info, err := os.Lstat(filepath.Join(commonDir, name))
		if err != nil {
			t.Fatal(err)
		}
		before[name] = info
	}
	ensureGitAdminDirs(commonDir, names...)
	for _, name := range names {
		info, err := os.Lstat(filepath.Join(commonDir, name))
		if err != nil {
			t.Fatal(err)
		}
		if !os.SameFile(info, before[name]) || info.Mode() != before[name].Mode() {
			t.Fatalf("%s changed: %v -> %v", name, before[name].Mode(), info.Mode())
		}
	}
	if entries, err := os.ReadDir(elsewhere); err != nil || len(entries) != 0 {
		t.Fatalf("a link was followed: %v %v", entries, err)
	}
	// A symlinked ancestor component must not be followed into the target repo.
	alias := filepath.Join(filepath.Dir(commonDir), "alias")
	if err := os.Symlink(commonDir, alias); err != nil {
		t.Fatal(err)
	}
	ensureGitAdminDirs(alias, "modules")
	if _, err := os.Lstat(filepath.Join(commonDir, "modules")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("symlinked commonDir created modules: %v", err)
	}
}

func TestAReadOnlyGitDirectoryDoesNotFailStaging(t *testing.T) {
	if runtime.GOOS != "linux" || os.Geteuid() == 0 {
		t.Skip("needs Linux and a user the mode binds")
	}
	repositories := gitSandboxTestRepositories(t)
	gitDir := filepath.Join(repositories.clone, ".git")
	gitSandboxRemoveAdminDirs(t, gitDir)
	if err := os.Chmod(gitDir, 0o555); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.Chmod(gitDir, 0o755); err != nil {
			t.Error(err)
		}
	}()
	sandbox := gitSandboxTestSandbox([]string{repositories.clone}, nil)
	if _, err := configureCodexPermissions(map[string]any{}, "config.toml", core.ExecutionPolicyConfiguredApprovals, sandbox); err != nil {
		t.Fatal(err)
	}
	if err := gitSandboxClaudeStage(t, repositories.base, core.ExecutionPolicyConfiguredApprovals, sandbox); err != nil {
		t.Fatal(err)
	}
	gitSandboxExpectNoAdminDirs(t, gitDir)
}

func TestGitDirectoriesAreNotPreparedWhenTheProfileDoesNotMountThem(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("bubblewrap materializes the missing paths on Linux only")
	}
	repositories := gitSandboxTestRepositories(t)
	gitDir := filepath.Join(repositories.clone, ".git")
	gitSandboxRemoveAdminDirs(t, gitDir)
	sandbox := gitSandboxTestSandbox([]string{repositories.clone}, nil)

	policy := core.ExecutionPolicyUnconstrained
	if _, err := configureCodexPermissions(map[string]any{}, "config.toml", policy, sandbox); err != nil {
		t.Fatal(err)
	}
	if err := gitSandboxClaudeStage(t, repositories.base, policy, sandbox); err != nil {
		t.Fatal(err)
	}
	chosen, err := core.TOMLTableFromStr("default_permissions = \":read-only\"\n")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := configureCodexPermissions(chosen, "config.toml", core.ExecutionPolicyConfiguredApprovals, sandbox); err != nil {
		t.Fatal(err)
	}
	// A session in a subdirectory of a clone outside the approved roots is
	// not granted that clone's `.git`.
	nested := filepath.Join(repositories.clone, "crates/foo")
	if err := gitSandboxClaudeStage(t, repositories.base, core.ExecutionPolicyConfiguredApprovals, &gitHarnessSandbox{
		gitRoots:      []string{nested},
		approvedRoots: []string{nested},
	}); err != nil {
		t.Fatal(err)
	}
	gitSandboxExpectNoAdminDirs(t, gitDir)
	// When the person's own Claude settings already grant write access to the
	// enclosing clone root, the subdirectory session prepares `hooks` and
	// `modules` before launch.
	root := filepath.Join(repositories.base, "worker-allow")
	home := gitSandboxClaudeHome(t, root)
	defer os.RemoveAll(root)
	body, err := json.Marshal(map[string]any{
		"sandbox": map[string]any{
			"filesystem": map[string]any{
				"allowWrite": []string{repositories.clone},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "settings.json"), body, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := configureClaudeGitSandbox(root, "session", home, core.ExecutionPolicyConfiguredApprovals, &gitHarnessSandbox{
		gitRoots:      []string{nested},
		approvedRoots: []string{nested},
	}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"hooks", "modules"} {
		info, err := os.Lstat(filepath.Join(gitDir, name))
		if err != nil || !info.IsDir() {
			t.Fatalf("expected %s dir with user allowWrite: info=%v err=%v", name, info, err)
		}
	}
}
