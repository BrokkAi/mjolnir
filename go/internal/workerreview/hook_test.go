// Port of the tests in mj-worker-review/src/hook.rs.

package workerreview

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// hookTestShell finds Git for Windows' bundled shell for direct hook tests.
func hookTestShell(t *testing.T) string {
	t.Helper()
	if runtime.GOOS != "windows" {
		return "/bin/sh"
	}
	shell, err := core.POSIXShell()
	if err != nil {
		t.Fatal(err)
	}
	return shell
}

func hookTestPush(t *testing.T, root string, gate bool, refs ...string) checkpoint.GitOutput {
	t.Helper()
	value := "0"
	if gate {
		value = "1"
	}
	output, err := checkpoint.SystemGit{}.Run(root, &checkpoint.GitCommand{
		Arguments: append([]string{"push", "origin"}, refs...),
		Env:       [][2]string{{"MJ_REVIEW_GATE", value}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return output
}

func hookTestReviewed(t *testing.T, root string) {
	t.Helper()
	tree := testsGit(root, "rev-parse", "HEAD^{tree}")
	head := testsGit(root, "rev-parse", "HEAD")
	pushTestRecordReviewed(t, root, tree, head)
}

// hookTestCheckout is the canonical checkout of a pushTestRepository.
func hookTestCheckout(t *testing.T, temp string) string {
	t.Helper()
	root, err := core.EvalSymlinks(filepath.Join(temp, "checkout"))
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func hookTestInstall(t *testing.T, root string) HookInstall {
	t.Helper()
	installed, err := InstallPrePushHook(checkpoint.SystemGit{}, root)
	if err != nil {
		t.Fatal(err)
	}
	return installed
}

func hookTestExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func hookTestRead(t *testing.T, path string) string {
	t.Helper()
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(contents)
}

func hookTestCommitFile(t *testing.T, root, path string, contents []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(filepath.Join(root, path)), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, path), contents, 0o666); err != nil {
		t.Fatal(err)
	}
	testsGit(root, "add", "--", path)
	testsGit(root, "commit", "-qm", "change a file")
}

func TestHookExemptsDocumentationAfterPublishedOrReviewedWork(t *testing.T) {
	t.Parallel()
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	hookTestInstall(t, root)
	if err := os.Mkdir(filepath.Join(root, "docs"), 0o777); err != nil {
		t.Fatal(err)
	}
	newlinePath := "docs/notes with\na newline.rst"
	if runtime.GOOS == "windows" {
		newlinePath = "docs/notes with spaces.rst"
	}
	for _, path := range []string{
		"README.md",
		newlinePath,
		"LICENSE",
		".agents/docs/context.md",
		".agents/plans/feature.md",
	} {
		hookTestCommitFile(t, root, path, []byte("Plain documentation\n"))
	}
	if status := hookTestPush(t, root, true, "HEAD:refs/heads/main").Status; status != 0 {
		t.Fatal(status)
	}
	hookTestCommitFile(t, root, "docs/guide.adoc", []byte("More documentation\n"))
	testsGit(root, "mv", "docs/guide.adoc", "docs/renamed.markdown")
	testsGit(root, "rm", newlinePath)
	testsGit(root, "commit", "-qm", "rename and delete documentation")
	if status := hookTestPush(t, root, true, "HEAD:refs/heads/docs").Status; status != 0 {
		t.Fatal(status)
	}
	// The code has been reviewed but has never been published.
	pushTestCommit(t, root, "reviewed code")
	hookTestReviewed(t, root)
	hookTestCommitFile(t, root, "README.md", []byte("Updated documentation\n"))
	if status := hookTestPush(t, root, true, "HEAD:refs/heads/reviewed-docs").Status; status != 0 {
		t.Fatal(status)
	}
	if status := hookTestPush(t, root, true, "HEAD:refs/heads/main").Status; status != 0 {
		t.Fatal(status)
	}
	// Documentation exemptions must not manufacture review approval refs.
	tree := testsGit(root, "rev-parse", "HEAD^{tree}")
	if strings.Contains(testsGit(root, "for-each-ref", "refs/mj/reviewed/"), tree) {
		t.Fatal("the exempt tree was recorded as reviewed")
	}
}

func TestHookExemptsDocumentationRootsButNotReplacingCodeWithThem(t *testing.T) {
	t.Parallel()
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	hookTestInstall(t, root)
	testsGit(root, "checkout", "--orphan", "documentation")
	testsGit(root, "rm", "-rf", ".")
	hookTestCommitFile(t, root, "README.md", []byte("An independent documentation history\n"))
	emptyTree := testsGit(root, "hash-object", "-t", "tree", "/dev/null")
	prefix, suffix := emptyTree[:2], emptyTree[2:]
	emptyObject := filepath.Join(root, ".git", "objects", prefix, suffix)
	exists := func() bool {
		_, err := os.Stat(emptyObject)
		return err == nil
	}
	if exists() {
		t.Fatal("the fixture has no stored empty tree")
	}
	if status := hookTestPush(t, root, true, "HEAD:refs/heads/docs").Status; status != 0 {
		t.Fatal(status)
	}
	if exists() {
		t.Fatal("the hook need not store the empty tree")
	}
	// Another published branch is no license to delete the destination's code.
	if hookTestPush(t, root, true, "+HEAD:refs/heads/main").Status == 0 {
		t.Fatal("documentation replaced the destination's code without review")
	}
}

func TestHookDocumentationExemptionCannotRevertPublishedCodeToAReviewedAncestor(t *testing.T) {
	t.Parallel()
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	hookTestInstall(t, root)
	hookTestReviewed(t, root)
	reviewed := testsGit(root, "rev-parse", "HEAD")
	pushTestCommit(t, root, "newer published code")
	if status := hookTestPush(t, root, false, "HEAD:refs/heads/main").Status; status != 0 {
		t.Fatal(status)
	}
	testsGit(root, "reset", "--hard", reviewed)
	hookTestCommitFile(t, root, "README.md", []byte("Documentation after the older reviewed code\n"))
	if hookTestPush(t, root, true, "+HEAD:refs/heads/main").Status == 0 {
		t.Fatal("documentation reverted published code to a reviewed ancestor")
	}
}

func TestHookDocumentationExemptionIncludesIgnoredSubmoduleUpdates(t *testing.T) {
	t.Parallel()
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	hookTestInstall(t, root)
	first := testsGit(root, "rev-parse", "HEAD")
	hookTestCommitFile(t, root, ".gitmodules", []byte("[submodule \"vendor\"]\n\tpath = vendor\n\turl = /unused\n"))
	testsGit(root, "update-index", "--add", "--cacheinfo", "160000", first, "vendor")
	testsGit(root, "commit", "-qm", "add a submodule")
	second := testsGit(root, "rev-parse", "HEAD")
	if status := hookTestPush(t, root, false, "HEAD:refs/heads/main").Status; status != 0 {
		t.Fatal(status)
	}
	testsGit(root, "update-index", "--cacheinfo", "160000", second, "vendor")
	testsGit(root, "commit", "-qm", "update the dependency code")
	hookTestCommitFile(t, root, "README.md", []byte("Documentation beside a submodule update\n"))
	for _, setting := range []string{"diff.ignoreSubmodules", "submodule.vendor.ignore"} {
		testsGit(root, "config", setting, "all")
		if hookTestPush(t, root, true, "HEAD:refs/heads/main").Status == 0 {
			t.Fatal(setting)
		}
		if hookTestPush(t, root, true, "HEAD:refs/heads/new").Status == 0 {
			t.Fatal(setting)
		}
		testsGit(root, "config", "--unset", setting)
	}
}

func TestHookDocumentationExemptionKeepsCodeAndNonPlainFilesGated(t *testing.T) { //nolint:tparallel // The subtest and parent mutate the same repository.
	t.Parallel()
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	hookTestInstall(t, root)
	base := testsGit(root, "rev-parse", "HEAD")
	// Run the exact classification function from the installed shell hook.
	start := strings.Index(script, "documentation_only() {")
	end := strings.Index(script, "documentation_only_push() {")
	if start < 0 || end <= start {
		t.Fatal("hook classification function missing")
	}
	for index, path := range []string{
		"main.rs",
		"Cargo.toml",
		"Cargo.lock",
		"build.sh",
		"page.mdx",
		"requirements.txt",
		"code\nwith a newline.rs",
		"AGENTS.md",
		".agents/PLANS.md",
		"nested/CLAUDE.md",
		"assets/skills/mj/SKILL.md",
		".github/instructions/code.instructions.md",
		".claude/rules/conventions.md",
		"assets/instructions/review_rubric.md",
		"src/guardian/policy.md",
		"README/build.sh",
		"LICENSE/main.rs",
		"nested.md/main.rs",
	} {
		if runtime.GOOS == "windows" && strings.ContainsAny(path, "\r\n") {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, path)), 0o777); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, path), []byte("Needs review\n"), 0o666); err != nil {
			t.Fatal(err)
		}
		testsGit(root, "add", "--", path)
		command := exec.Command(hookTestShell(t), "-c", script[start:end]+`
tmp=$1
documentation_only "$2" "$3"`, "sh", filepath.Join(temp, "classification"), base, testsGit(root, "write-tree"))
		command.Dir = root
		result, err := core.RunWithInput(command, nil)
		if err != nil {
			t.Fatal(err)
		}
		if result.Status.ExitCode() != 1 {
			t.Fatalf("%q: classification exit status %d, stderr: %s", path, result.Status.ExitCode(), result.Stderr)
		}
		// Exercise the surrounding push protocol for source, agent instruction,
		// and documentation-looking directory families.
		if index == 0 || index == 7 || index == 15 {
			testsGit(root, "commit", "-qm", "change a file")
			hookTestCommitFile(t, root, "README.md", []byte("Documentation on top of code\n"))
			if hookTestPush(t, root, true, "HEAD:refs/heads/main").Status == 0 {
				t.Fatalf("%q", path)
			}
			if hookTestPush(t, root, true, "HEAD:refs/heads/new").Status == 0 {
				t.Fatalf("%q", path)
			}
		}
		testsGit(root, "reset", "--hard", base)
	}
	hookTestCommitFile(t, root, "docs/binary.md", []byte("binary\x00data\n"))
	if hookTestPush(t, root, true, "HEAD:refs/heads/main").Status == 0 {
		t.Fatal("binary data under a documentation name was exempt")
	}
	testsGit(root, "reset", "--hard", base)
	hookTestCommitFile(t, root, "docs/executable.md", []byte("#!/bin/sh\nexit 0\n"))
	testsGit(root, "update-index", "--chmod=+x", "docs/executable.md")
	testsGit(root, "commit", "-qm", "make documentation executable")
	if hookTestPush(t, root, true, "HEAD:refs/heads/main").Status == 0 {
		t.Fatal("an executable under a documentation name was exempt")
	}
	testsGit(root, "reset", "--hard", base)
	t.Run("symbolic link", func(t *testing.T) {
		// Commit the link from the index: a Windows account needs a
		// privilege to create one in the checkout.
		target := filepath.Join(t.TempDir(), "target")
		pushTestWrite(t, target, "../tracked.txt")
		blob := testsGit(root, "hash-object", "-w", "--no-filters", target)
		testsGit(root, "update-index", "--add", "--cacheinfo", "120000,"+blob+",docs/link.md")
		testsGit(root, "commit", "-qm", "add a symbolic link")
		if hookTestPush(t, root, true, "HEAD:refs/heads/main").Status == 0 {
			t.Fatal("a symbolic link under a documentation name was exempt")
		}
		testsGit(root, "reset", "--hard", base)
	})
	testsGit(root, "mv", "tracked.txt", "renamed.md")
	testsGit(root, "commit", "-qm", "rename code as documentation")
	if hookTestPush(t, root, true, "HEAD:refs/heads/main").Status == 0 {
		t.Fatal("code renamed as documentation was exempt")
	}
}

func TestHookDocumentationExemptionDoesNotUseFetchHistoryForAnotherPushURL(t *testing.T) {
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	destination := filepath.Join(temp, "different-origin.git")
	testsGit(temp, "init", "--bare", "-q", destination)
	testsGit(root, "remote", "set-url", "--push", "origin", destination)
	hookTestInstall(t, root)
	hookTestCommitFile(t, root, "README.md", []byte("Documentation after code from another repository\n"))
	if hookTestPush(t, root, true, "HEAD:refs/heads/docs").Status == 0 {
		t.Fatal("fetch history exempted a push to another repository")
	}
}

func TestHookDocumentationExemptionChecksAllRefsAndPreservesUserHooks(t *testing.T) {
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	pushTestWrite(t, filepath.Join(root, ".git/hooks/pre-push"), "#!/bin/sh\ncat > hook-input\nexit 23\n")
	if err := os.Chmod(filepath.Join(root, ".git/hooks/pre-push"), 0o755); err != nil {
		t.Fatal(err)
	}
	hookTestInstall(t, root)
	hookTestCommitFile(t, root, "README.md", []byte("Documentation\n"))
	// An exempt push still runs the user's hook and obeys its refusal.
	pushed := hookTestPush(t, root, true, "HEAD:refs/heads/docs")
	if pushed.Status == 0 {
		t.Fatal("the user's hook did not control the exit status")
	}
	if !hookTestExists(filepath.Join(root, "hook-input")) {
		t.Fatalf("the user's hook did not run for an exempt push: %s; fetch url %q", pushed.Stderr, testsGit(root, "remote", "get-url", "--all", "origin"))
	}
	if err := os.Remove(filepath.Join(root, "hook-input")); err != nil {
		t.Fatal(err)
	}
	docs := testsGit(root, "rev-parse", "HEAD")
	pushTestCommit(t, root, "unreviewed code")
	if hookTestPush(t, root, true, docs+":refs/heads/docs", "HEAD:refs/heads/code").Status == 0 {
		t.Fatal("unreviewed code was pushed beside exempt documentation")
	}
	if hookTestExists(filepath.Join(root, "hook-input")) {
		t.Fatal("the user's hook ran for a refused push")
	}
}

func TestHookGatesPushesByTreeAllowsDeletionAndIsIdempotent(t *testing.T) {
	temp := pushTestRepository(t)
	root := hookTestCheckout(t, temp)
	if got := hookTestInstall(t, root); got != HookInstall(HookInstallInstalled{}) {
		t.Fatalf("%#v", got)
	}
	if got := hookTestInstall(t, root); got != HookInstall(HookInstallRewritten{}) {
		t.Fatalf("%#v", got)
	}
	if hookTestExists(filepath.Join(root, ".git/hooks/pre-push.before-mj")) {
		t.Fatal("a backup of Mjolnir's own hook was kept")
	}
	pushTestCommit(t, root, "unreviewed")
	rejected := hookTestPush(t, root, true, "HEAD:refs/heads/feature")
	if rejected.Status == 0 {
		t.Fatal("an unreviewed push was accepted")
	}
	stderr := captureLossy(rejected.Stderr)
	for _, want := range []string{
		"mj: HEAD (tree ",
		"has not been reviewed.",
		fmt.Sprintf("call the mj-review request_review tool for the worktree \"%s\", wait for the verdict message, then push again.", filepath.ToSlash(root)),
	} {
		if !strings.Contains(stderr, want) {
			t.Fatalf("missing %q in %s", want, stderr)
		}
	}
	hookTestReviewed(t, root)
	if status := hookTestPush(t, root, true, "HEAD:refs/heads/feature").Status; status != 0 {
		t.Fatal(status)
	}
	pushTestCommit(t, root, "gate off")
	if status := hookTestPush(t, root, false, "HEAD:refs/heads/feature").Status; status != 0 {
		t.Fatal(status)
	}
	if status := hookTestPush(t, root, true, ":refs/heads/feature").Status; status != 0 {
		t.Fatal(status)
	}
}

// An overridden tree may be pushed, and a hook written before overridden
// refs existed is replaced when the hook is installed again.
func TestHookAcceptsAnOverriddenTreeAndAReinstallReplacesTheOldScript(t *testing.T) {
	temp := pushTestRepository(t)
	root := hookTestCheckout(t, temp)
	hookTestInstall(t, root)
	hook := filepath.Join(root, ".git/hooks/pre-push")
	old := strings.ReplaceAll(script, "  git show-ref --verify --quiet \"refs/mj/overridden/$1\" && return 0\n", "")
	old = strings.ReplaceAll(old, "refs/mj/reviewed/ refs/mj/overridden/", "refs/mj/reviewed/")
	if old == script {
		t.Fatal("the old script is the current one")
	}
	pushTestWrite(t, hook, old)
	head := pushTestCommit(t, root, "overridden")
	tree := testsGit(root, "rev-parse", "HEAD^{tree}")
	if err := checkpoint.RecordOverriddenTree(checkpoint.SystemGit{}, root, tree, head); err != nil {
		t.Fatal(err)
	}
	if hookTestPush(t, root, true, "HEAD:refs/heads/feature").Status == 0 {
		t.Fatal("the old hook accepted an overridden tree")
	}
	if got := hookTestInstall(t, root); got != HookInstall(HookInstallRewritten{}) {
		t.Fatalf("%#v", got)
	}
	if got := hookTestRead(t, hook); got != script {
		t.Fatal(got)
	}
	if hookTestExists(filepath.Join(root, ".git/hooks/pre-push.before-mj")) {
		t.Fatal("a backup of Mjolnir's own hook was kept")
	}
	if status := hookTestPush(t, root, true, "HEAD:refs/heads/feature").Status; status != 0 {
		t.Fatal(status)
	}
	pushTestCommit(t, root, "after override")
	if hookTestPush(t, root, true, "HEAD:refs/heads/feature").Status == 0 {
		t.Fatal("an override allowed a different tree")
	}
}

func TestPreservedHookGetsArgumentsStdinAndControlsExitStatus(t *testing.T) {
	temp := pushTestRepository(t)
	root := hookTestCheckout(t, temp)
	hooks := filepath.Join(root, ".git/hooks")
	pushTestWrite(t, filepath.Join(hooks, "pre-push"),
		"#!/bin/sh\nprintf '%s\\n' \"$@\" > hook-arguments\ncat > hook-input\nexit 23\n")
	if err := os.Chmod(filepath.Join(hooks, "pre-push"), 0o755); err != nil {
		t.Fatal(err)
	}
	hookTestInstall(t, root)
	hookTestInstall(t, root)
	if !hookTestExists(filepath.Join(hooks, "pre-push.before-mj")) {
		t.Fatal("the user's hook was not preserved")
	}
	head := pushTestCommit(t, root, "later")
	if hookTestPush(t, root, true, "HEAD:refs/heads/feature").Status == 0 {
		t.Fatal("an unreviewed push was accepted")
	}
	if hookTestExists(filepath.Join(root, "hook-input")) {
		t.Fatal("the user's hook ran for a refused push")
	}
	hookTestReviewed(t, root)
	if hookTestPush(t, root, true, "HEAD:refs/heads/feature").Status == 0 {
		t.Fatal("the user's hook did not control the exit status")
	}
	if input := hookTestRead(t, filepath.Join(root, "hook-input")); !strings.HasPrefix(input, fmt.Sprintf("HEAD %s refs/heads/feature ", head)) {
		t.Fatal(input)
	}
	if arguments := hookTestRead(t, filepath.Join(root, "hook-arguments")); !strings.HasPrefix(arguments, "origin\n") {
		t.Fatal(arguments)
	}
	if err := os.Remove(filepath.Join(root, "hook-input")); err != nil {
		t.Fatal(err)
	}
	if hookTestPush(t, root, false, "HEAD:refs/heads/feature").Status == 0 {
		t.Fatal("the user's hook did not control the exit status")
	}
	if !hookTestExists(filepath.Join(root, "hook-input")) {
		t.Fatal("the user's hook did not run with the gate off")
	}
	// Git collapses hook failures to status 1. Call the script directly
	// as well to check that it preserves the chained hook's exact status.
	input := strings.Repeat("ref line\n", 20_000)
	temporary := filepath.Join(root, "hook-temporary")
	if err := os.Mkdir(temporary, 0o777); err != nil {
		t.Fatal(err)
	}
	command := exec.Command(hookTestShell(t), filepath.Join(hooks, "pre-push"))
	command.Dir = root
	command.Env = append(os.Environ(), "MJ_REVIEW_GATE=0", "TMPDIR="+temporary)
	output, err := core.RunWithInput(command, []byte(input))
	if err != nil {
		t.Fatal(err)
	}
	if code := output.Status.ExitCode(); code != 23 {
		t.Fatal(code)
	}
	if got := hookTestRead(t, filepath.Join(root, "hook-input")); got != input {
		t.Fatalf("the chained hook read %d bytes of %d", len(got), len(input))
	}
	if entries, err := os.ReadDir(temporary); err != nil || len(entries) != 0 {
		t.Fatalf("%v %v", entries, err)
	}
}

func TestConfiguredHooksPathAndLinkedWorktreeUseGitHookLocations(t *testing.T) {
	temp := pushTestRepository(t)
	root := hookTestCheckout(t, temp)
	external := filepath.Join(temp, "custom hooks")
	testsGit(root, "config", "core.hooksPath", external)
	hookTestInstall(t, root)
	if !hookTestExists(filepath.Join(external, "pre-push")) {
		t.Fatal("the hook is not in the configured directory")
	}
	pushTestCommit(t, root, "later")
	if hookTestPush(t, root, true, "HEAD:refs/heads/custom").Status == 0 {
		t.Fatal("an unreviewed push was accepted")
	}
	testsGit(root, "config", "--unset", "core.hooksPath")
	linked := filepath.Join(temp, "linked")
	testsGit(root, "worktree", "add", "-qb", "linked", linked)
	if info, err := os.Stat(filepath.Join(linked, ".git")); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("%v %v", info, err)
	}
	hookTestInstall(t, linked)
	if !hookTestExists(filepath.Join(root, ".git/hooks/pre-push")) {
		t.Fatal("the linked worktree's hook is not in the common directory")
	}
	if hookTestPush(t, linked, true, "HEAD:refs/heads/linked").Status == 0 {
		t.Fatal("an unreviewed push was accepted")
	}
	hookTestReviewed(t, linked)
	if status := hookTestPush(t, linked, true, "HEAD:refs/heads/linked").Status; status != 0 {
		t.Fatal(status)
	}
}

// Hard-won: before-push review: installing into tracked Husky hooks dirtied every review capture.
func TestTrackedWorktreeHooksAreRefusedWithoutFileChanges(t *testing.T) {
	temp := pushTestRepository(t)
	root := hookTestCheckout(t, temp)
	hooks := filepath.Join(root, ".husky")
	if err := os.Mkdir(hooks, 0o777); err != nil {
		t.Fatal(err)
	}
	pushTestWrite(t, filepath.Join(hooks, "pre-push"), "#!/bin/sh\nexit 0\n")
	testsGit(root, "add", ".husky/pre-push")
	testsGit(root, "commit", "-qm", "tracked Husky hook")
	testsGit(root, "config", "core.hooksPath", ".husky")
	before := hookTestRead(t, filepath.Join(hooks, "pre-push"))
	if got := hookTestInstall(t, root); got != HookInstall(HookInstallRefusedWorkTreeHooksDirectory{Path: hooks}) {
		t.Fatalf("%#v", got)
	}
	if got := hookTestRead(t, filepath.Join(hooks, "pre-push")); got != before {
		t.Fatal(got)
	}
	if entries, err := os.ReadDir(hooks); err != nil || len(entries) != 1 {
		t.Fatalf("%v %v", entries, err)
	}
	if status := testsGit(root, "status", "--porcelain", "--untracked-files=all"); status != "" {
		t.Fatal(status)
	}
	head := testsGit(root, "rev-parse", "HEAD")
	if _, err := CapturePushableCommits(checkpoint.SystemGit{}, root, head); err != nil {
		t.Fatal(err)
	}
	t.Run("linked hooks directory", func(t *testing.T) {
		alias := filepath.Join(temp, "linked-hooks")
		if err := core.InstallDirectoryLink(hooks, alias); err != nil {
			t.Fatal(err)
		}
		testsGit(root, "config", "core.hooksPath", alias)
		if got := hookTestInstall(t, root); got != HookInstall(HookInstallRefusedWorkTreeHooksDirectory{Path: hooks}) {
			t.Fatalf("%#v", got)
		}
	})
	// Refuse untracked pollution before even creating the directory.
	testsGit(root, "config", "core.hooksPath", ".untracked-hooks")
	untracked := filepath.Join(root, ".untracked-hooks")
	if got := hookTestInstall(t, root); got != HookInstall(HookInstallRefusedWorkTreeHooksDirectory{Path: untracked}) {
		t.Fatalf("%#v", got)
	}
	if hookTestExists(untracked) {
		t.Fatal("the refused hooks directory was created")
	}
}

func TestIgnoredWorktreeHooksInstallWithoutDirtyingTheCheckout(t *testing.T) {
	temp := pushTestRepository(t)
	root := hookTestCheckout(t, temp)
	hooks := filepath.Join(root, ".husky/_")
	if err := os.MkdirAll(hooks, 0o777); err != nil {
		t.Fatal(err)
	}
	pushTestWrite(t, filepath.Join(hooks, ".gitignore"), "*\n")
	testsGit(root, "config", "core.hooksPath", ".husky/_")
	if got := hookTestInstall(t, root); got != HookInstall(HookInstallInstalled{}) {
		t.Fatalf("%#v", got)
	}
	if !hookTestExists(filepath.Join(hooks, "pre-push")) {
		t.Fatal("the hook was not installed")
	}
	if status := testsGit(root, "status", "--porcelain", "--untracked-files=all"); status != "" {
		t.Fatal(status)
	}
	pushTestCommit(t, root, "unreviewed")
	if hookTestPush(t, root, true, "HEAD:refs/heads/feature").Status == 0 {
		t.Fatal("an unreviewed push was accepted")
	}
	hookTestReviewed(t, root)
	if status := hookTestPush(t, root, true, "HEAD:refs/heads/feature").Status; status != 0 {
		t.Fatal(status)
	}
}

func TestInterruptedBackupOfTheSameFileCanFinish(t *testing.T) {
	temp := pushTestRepository(t)
	root := hookTestCheckout(t, temp)
	hooks := filepath.Join(root, ".git/hooks")
	pushTestWrite(t, filepath.Join(hooks, "pre-push"), "user hook")
	if err := os.Link(filepath.Join(hooks, "pre-push"), filepath.Join(hooks, "pre-push.before-mj")); err != nil {
		t.Fatal(err)
	}
	if got := hookTestInstall(t, root); got != HookInstall(HookInstallInstalled{}) {
		t.Fatalf("%#v", got)
	}
	if got := hookTestRead(t, filepath.Join(hooks, "pre-push.before-mj")); got != "user hook" {
		t.Fatal(got)
	}
}

func TestTakenBackupRefusesWithoutChangingEitherHook(t *testing.T) {
	temp := pushTestRepository(t)
	root := hookTestCheckout(t, temp)
	hooks := filepath.Join(root, ".git/hooks")
	pushTestWrite(t, filepath.Join(hooks, "pre-push"), "user hook")
	pushTestWrite(t, filepath.Join(hooks, "pre-push.before-mj"), "earlier hook")
	want := HookInstallRefusedExistingBackup{Path: filepath.Join(hooks, "pre-push.before-mj")}
	if got := hookTestInstall(t, root); got != HookInstall(want) {
		t.Fatalf("%#v", got)
	}
	if got := hookTestRead(t, filepath.Join(hooks, "pre-push")); got != "user hook" {
		t.Fatal(got)
	}
	if got := hookTestRead(t, filepath.Join(hooks, "pre-push.before-mj")); got != "earlier hook" {
		t.Fatal(got)
	}
}

// hookTestPublishUpstream is publish_upstream: another clone publishes a
// commit to origin/main, and the checkout fetches it.
func hookTestPublishUpstream(t *testing.T, temp, path string, contents []byte) string {
	t.Helper()
	root := filepath.Join(temp, "checkout")
	other := filepath.Join(temp, "other")
	if hookTestExists(other) {
		testsGit(other, "pull", "-q", "--ff-only", "origin", "main")
	} else {
		testsGit(temp, "clone", "-q", filepath.Join(temp, "origin.git"), other)
		testsGit(other, "config", "user.name", "Upstream Test")
		testsGit(other, "config", "user.email", "upstream@example.test")
	}
	hookTestCommitFile(t, other, path, contents)
	testsGit(other, "push", "-q", "origin", "HEAD:main")
	testsGit(root, "fetch", "-q", "origin")
	return testsGit(other, "rev-parse", "HEAD")
}

func hookTestMergeUpstream(root string) string {
	testsGit(root, "merge", "-q", "--no-edit", "origin/main")
	return testsGit(root, "rev-parse", "HEAD")
}

// hookTestReviewedFeature is reviewed_feature: a reviewed feature commit on
// the local branch, with the hook installed.
func hookTestReviewedFeature(t *testing.T) (string, string, string) {
	t.Helper()
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	hookTestInstall(t, root)
	hookTestCommitFile(t, root, "feature.txt", []byte("reviewed feature\n"))
	hookTestCommitFile(t, root, "tracked.txt", []byte("local\n"))
	hookTestReviewed(t, root)
	return temp, root, testsGit(root, "rev-parse", "HEAD")
}

func hookTestRejectedAsUnreviewed(t *testing.T, output checkpoint.GitOutput) {
	t.Helper()
	stderr := string(output.Stderr)
	if output.Status == 0 {
		t.Fatalf("the push was accepted: %s", stderr)
	}
	if !strings.Contains(stderr, "has not been reviewed.") {
		t.Fatal(stderr)
	}
}

func hookTestAcceptedAsACleanMerge(t *testing.T, output checkpoint.GitOutput) {
	t.Helper()
	stderr := string(output.Stderr)
	if output.Status != 0 {
		t.Fatalf("the push was refused: %s", stderr)
	}
	if !strings.Contains(stderr, "cleanly merges reviewed or overridden work with upstream history") {
		t.Fatal(stderr)
	}
}

func TestHookExemptsCleanMergesOfReviewedWorkWithUpstreamHistory(t *testing.T) {
	temp, root, _ := hookTestReviewedFeature(t)
	hookTestPublishUpstream(t, temp, "upstream.txt", []byte("first\n"))
	first := hookTestMergeUpstream(root)
	hookTestAcceptedAsACleanMerge(t, hookTestPush(t, root, true, "HEAD:refs/heads/feature"))
	// The merge has no review of its own, yet a second upstream commit still
	// merges onto it by the same reviewed point.
	if strings.Contains(testsGit(root, "for-each-ref", "refs/mj/reviewed/"), first) {
		t.Fatal("the merge was recorded as reviewed")
	}
	hookTestPublishUpstream(t, temp, "upstream.txt", []byte("second\n"))
	hookTestMergeUpstream(root)
	hookTestAcceptedAsACleanMerge(t, hookTestPush(t, root, true, "HEAD:refs/heads/feature"))
	// The destination's own tip may be the merged upstream parent.
	hookTestAcceptedAsACleanMerge(t, hookTestPush(t, root, true, "HEAD:refs/heads/main"))
}

func TestHookCleanMergeExemptionChecksEveryRefAndRunsThePreservedHook(t *testing.T) {
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	hooks := filepath.Join(root, ".git/hooks")
	pushTestWrite(t, filepath.Join(hooks, "pre-push"), "#!/bin/sh\nprintf '%s\\n' \"$@\" > hook-arguments\ncat > hook-input\nexit 0\n")
	if err := os.Chmod(filepath.Join(hooks, "pre-push"), 0o755); err != nil {
		t.Fatal(err)
	}
	hookTestInstall(t, root)
	hookTestCommitFile(t, root, "feature.txt", []byte("reviewed feature\n"))
	hookTestReviewed(t, root)
	// The branch already exists on the remote when the merge arrives.
	if status := hookTestPush(t, root, true, "HEAD:refs/heads/feature").Status; status != 0 {
		t.Fatal(status)
	}
	hookTestPublishUpstream(t, temp, "upstream.txt", []byte("upstream\n"))
	merge := hookTestMergeUpstream(root)
	hookTestAcceptedAsACleanMerge(t, hookTestPush(t, root, true, "HEAD:refs/heads/feature"))
	if input := hookTestRead(t, filepath.Join(root, "hook-input")); !strings.HasPrefix(input, fmt.Sprintf("HEAD %s refs/heads/feature ", merge)) {
		t.Fatal(input)
	}
	if arguments := strings.Split(hookTestRead(t, filepath.Join(root, "hook-arguments")), "\n"); arguments[0] != "origin" {
		t.Fatalf("%q", arguments)
	}
	// An exempt ref does not exempt an unreviewed sibling in the same push.
	if err := os.Remove(filepath.Join(root, "hook-input")); err != nil {
		t.Fatal(err)
	}
	testsGit(root, "checkout", "-q", "-b", "side", "HEAD~")
	hookTestCommitFile(t, root, "side.txt", []byte("unreviewed\n"))
	side := testsGit(root, "rev-parse", "HEAD")
	hookTestRejectedAsUnreviewed(t, hookTestPush(t, root, true, merge+":refs/heads/merged", side+":refs/heads/side"))
	if hookTestExists(filepath.Join(root, "hook-input")) {
		t.Fatal("the preserved hook ran for a refused push")
	}
}

func TestHookCleanMergeExemptionRefusesResolutionsAndExtraEdits(t *testing.T) {
	temp, root, base := hookTestReviewedFeature(t)
	hookTestPublishUpstream(t, temp, "upstream.txt", []byte("upstream\n"))
	for _, edit := range []string{"an extra file", "a mode change"} {
		testsGit(root, "merge", "-q", "--no-commit", "--no-ff", "origin/main")
		if edit == "an extra file" {
			pushTestWrite(t, filepath.Join(root, "extra.txt"), "extra\n")
			testsGit(root, "add", "extra.txt")
		} else {
			testsGit(root, "update-index", "--chmod=+x", "feature.txt")
		}
		testsGit(root, "commit", "-qm", "merge with another change")
		hookTestRejectedAsUnreviewed(t, hookTestPush(t, root, true, "HEAD:refs/heads/feature"))
		testsGit(root, "reset", "-q", "--hard", base)
	}
	// A conflict resolved by hand is new work.
	hookTestPublishUpstream(t, temp, "tracked.txt", []byte("upstream\n"))
	conflicted, err := checkpoint.SystemGit{}.Run(root, &checkpoint.GitCommand{
		Arguments: []string{"merge", "-q", "--no-edit", "origin/main"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if conflicted.Status == 0 {
		t.Fatal("the conflicting merge succeeded")
	}
	pushTestWrite(t, filepath.Join(root, "tracked.txt"), "resolved\n")
	testsGit(root, "add", "tracked.txt")
	testsGit(root, "commit", "-qm", "resolve the conflict")
	hookTestRejectedAsUnreviewed(t, hookTestPush(t, root, true, "HEAD:refs/heads/feature"))
}

func TestHookCleanMergeExemptionAllowsOverriddenWorkWithoutSetBaseline(t *testing.T) {
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	hookTestInstall(t, root)
	hookTestCommitFile(t, root, "feature.txt", []byte("overridden feature\n"))
	hookTestCommitFile(t, root, "tracked.txt", []byte("local\n"))
	head := testsGit(root, "rev-parse", "HEAD")
	tree := testsGit(root, "rev-parse", "HEAD^{tree}")
	if err := checkpoint.RecordOverriddenTree(checkpoint.SystemGit{}, root, tree, head); err != nil {
		t.Fatal(err)
	}
	hookTestPublishUpstream(t, temp, "upstream.txt", []byte("upstream\n"))
	hookTestMergeUpstream(root)
	hookTestAcceptedAsACleanMerge(t, hookTestPush(t, root, true, "HEAD:refs/heads/feature"))

	// An extra edit on the overridden merge is still new work.
	testsGit(root, "reset", "-q", "--hard", head)
	testsGit(root, "merge", "-q", "--no-commit", "--no-ff", "origin/main")
	pushTestWrite(t, filepath.Join(root, "extra.txt"), "extra\n")
	testsGit(root, "add", "extra.txt")
	testsGit(root, "commit", "-qm", "merge with another change")
	hookTestRejectedAsUnreviewed(t, hookTestPush(t, root, true, "HEAD:refs/heads/extra"))

	// Two incomparable reviewed and overridden points do not choose a base.
	testsGit(root, "reset", "-q", "--hard", head)
	branch := testsGit(root, "rev-parse", "--abbrev-ref", "HEAD")
	first := testsGit(root, "rev-list", "--max-parents=0", "HEAD")
	testsGit(root, "checkout", "-q", "-b", "right", first)
	hookTestCommitFile(t, root, "right.txt", []byte("reviewed right\n"))
	hookTestReviewed(t, root)
	testsGit(root, "checkout", "-q", branch)
	testsGit(root, "merge", "-q", "--no-edit", "right")
	hookTestPublishUpstream(t, temp, "later.txt", []byte("later\n"))
	hookTestMergeUpstream(root)
	hookTestRejectedAsUnreviewed(t, hookTestPush(t, root, true, "HEAD:refs/heads/ambiguous"))

	// A conflict resolved by hand is still new work.
	testsGit(root, "reset", "-q", "--hard", head)
	hookTestPublishUpstream(t, temp, "tracked.txt", []byte("upstream side\n"))
	conflicted, err := checkpoint.SystemGit{}.Run(root, &checkpoint.GitCommand{
		Arguments: []string{"merge", "-q", "--no-edit", "origin/main"},
		Stdin:     []byte{},
		Env:       [][2]string{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if conflicted.Status == 0 {
		t.Fatal("the conflicting merge succeeded")
	}
	pushTestWrite(t, filepath.Join(root, "tracked.txt"), "resolved\n")
	testsGit(root, "add", "tracked.txt")
	testsGit(root, "commit", "-qm", "resolve the conflict")
	hookTestRejectedAsUnreviewed(t, hookTestPush(t, root, true, "HEAD:refs/heads/resolved"))
}

func TestHookCleanMergeExemptionRefusesUnprovenParentsAndDestinations(t *testing.T) {
	temp, root, base := hookTestReviewedFeature(t)
	branch := testsGit(root, "rev-parse", "--abbrev-ref", "HEAD")
	hookTestPublishUpstream(t, temp, "upstream.txt", []byte("first\n"))
	// Unreviewed work between the reviewed point and the merge.
	hookTestCommitFile(t, root, "unreviewed.txt", []byte("unreviewed\n"))
	hookTestMergeUpstream(root)
	hookTestRejectedAsUnreviewed(t, hookTestPush(t, root, true, "HEAD:refs/heads/feature"))
	testsGit(root, "reset", "-q", "--hard", base)
	// A local branch from before the reviewed work is not upstream history.
	first := testsGit(root, "rev-list", "--max-parents=0", "HEAD")
	testsGit(root, "checkout", "-q", "-b", "side", first)
	hookTestCommitFile(t, root, "side.txt", []byte("unreviewed\n"))
	testsGit(root, "checkout", "-q", branch)
	testsGit(root, "merge", "-q", "--no-edit", "side")
	hookTestRejectedAsUnreviewed(t, hookTestPush(t, root, true, "HEAD:refs/heads/feature"))
	testsGit(root, "reset", "-q", "--hard", base)
	// Three parents are not an ordinary merge, even with the right tree.
	tree := testsGit(root, "merge-tree", "--write-tree", base, "origin/main")
	octopus := testsGit(root, "commit-tree", tree, "-p", base, "-p", "origin/main", "-p", first, "-m", "octopus")
	testsGit(root, "reset", "-q", "--hard", octopus)
	hookTestRejectedAsUnreviewed(t, hookTestPush(t, root, true, "HEAD:refs/heads/feature"))
	testsGit(root, "reset", "-q", "--hard", base)
	// Fetch history says nothing about a different push destination.
	elsewhere := filepath.Join(temp, "elsewhere.git")
	testsGit(temp, "init", "--bare", "-q", elsewhere)
	testsGit(root, "remote", "set-url", "--push", "origin", elsewhere)
	hookTestMergeUpstream(root)
	hookTestRejectedAsUnreviewed(t, hookTestPush(t, root, true, "HEAD:refs/heads/feature"))
	testsGit(root, "config", "--unset", "remote.origin.pushurl")
	// The merge is fine, but force-pushing it would discard newer upstream
	// work.
	hookTestAcceptedAsACleanMerge(t, hookTestPush(t, root, true, "HEAD:refs/heads/feature"))
	hookTestPublishUpstream(t, temp, "upstream.txt", []byte("second\n"))
	hookTestRejectedAsUnreviewed(t, hookTestPush(t, root, true, "+HEAD:refs/heads/main"))
}

func TestHookCleanMergeExemptionRefusesRevertsOfMergedWorkAndAmbiguousBaselines(t *testing.T) {
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	hookTestInstall(t, root)
	branch := testsGit(root, "rev-parse", "--abbrev-ref", "HEAD")
	// Reviewed work is published, then upstream builds on it and the local
	// branch reverts that build before merging newer upstream history.
	hookTestCommitFile(t, root, "feature.txt", []byte("reviewed feature\n"))
	hookTestReviewed(t, root)
	if status := hookTestPush(t, root, true, "HEAD:refs/heads/main").Status; status != 0 {
		t.Fatal(status)
	}
	hookTestPublishUpstream(t, temp, "published.txt", []byte("published\n"))
	testsGit(root, "merge", "-q", "--ff-only", "origin/main")
	testsGit(root, "rm", "-q", "published.txt")
	testsGit(root, "commit", "-qm", "revert the published commit")
	hookTestPublishUpstream(t, temp, "upstream.txt", []byte("newer\n"))
	hookTestMergeUpstream(root)
	hookTestRejectedAsUnreviewed(t, hookTestPush(t, root, true, "HEAD:refs/heads/feature"))
	// Two incomparable reviewed points do not choose a baseline.
	testsGit(root, "checkout", "-q", "-b", "left", branch)
	hookTestCommitFile(t, root, "left.txt", []byte("reviewed left\n"))
	hookTestReviewed(t, root)
	testsGit(root, "checkout", "-q", "-b", "right", branch)
	// Upstream will publish the same change, so this point alone adds
	// nothing.
	hookTestCommitFile(t, root, "upstream.txt", []byte("newest\n"))
	hookTestReviewed(t, root)
	testsGit(root, "checkout", "-q", "left")
	testsGit(root, "merge", "-q", "--no-edit", "right")
	hookTestPublishUpstream(t, temp, "upstream.txt", []byte("newest\n"))
	hookTestMergeUpstream(root)
	hookTestRejectedAsUnreviewed(t, hookTestPush(t, root, true, "HEAD:refs/heads/ambiguous"))
}

func TestHookCleanMergeExemptionRefusesUnreviewedWorkResolvedToTheUpstreamSide(t *testing.T) {
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	hookTestInstall(t, root)
	hookTestCommitFile(t, root, "feature.txt", []byte("reviewed feature\n"))
	hookTestReviewed(t, root)
	reviewedCommit := testsGit(root, "rev-parse", "HEAD")
	// Unreviewed work edits a line that upstream also edits; the merge takes
	// upstream's side, so its tree equals Git's merge of the reviewed point
	// with upstream.
	hookTestCommitFile(t, root, "tracked.txt", []byte("unreviewed\n"))
	upstream := hookTestPublishUpstream(t, temp, "tracked.txt", []byte("upstream\n"))
	clean := testsGit(root, "merge-tree", "--write-tree", reviewedCommit, upstream)
	conflicted, err := checkpoint.SystemGit{}.Run(root, &checkpoint.GitCommand{
		Arguments: []string{"merge", "-q", "--no-edit", "origin/main"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if conflicted.Status == 0 {
		t.Fatal("the conflicting merge succeeded")
	}
	testsGit(root, "checkout", "--theirs", "tracked.txt")
	testsGit(root, "add", "tracked.txt")
	testsGit(root, "commit", "-qm", "take upstream's side")
	if tree := testsGit(root, "rev-parse", "HEAD^{tree}"); tree != clean {
		t.Fatalf("merge tree %s, clean merge %s", tree, clean)
	}
	hookTestRejectedAsUnreviewed(t, hookTestPush(t, root, true, "HEAD:refs/heads/feature"))
}

// hookTestRemoteID is remote_id: the hash the hook names stacked receipts by.
func hookTestRemoteID(t *testing.T, root string) string {
	t.Helper()
	url := testsGit(root, "remote", "get-url", "origin")
	output, err := checkpoint.SystemGit{}.Run(root, &checkpoint.GitCommand{
		Arguments: []string{"hash-object", "--stdin"},
		Stdin:     []byte(url),
	})
	if err != nil {
		t.Fatal(err)
	}
	if output.Status != 0 {
		t.Fatal(output.Status)
	}
	return strings.TrimSpace(string(output.Stdout))
}

// hookTestRecordStacked points a stacked receipt of the origin URL at commit.
func hookTestRecordStacked(t *testing.T, root, tier, tree, commit string) {
	t.Helper()
	testsGit(root, "update-ref", fmt.Sprintf("refs/mj/%s/%s/%s", tier, hookTestRemoteID(t, root), tree), commit)
}

// hookTestPushRemote pushes one ref to a named remote with the gate on.
func hookTestPushRemote(t *testing.T, root, remote, ref string) checkpoint.GitOutput {
	t.Helper()
	output, err := checkpoint.SystemGit{}.Run(root, &checkpoint.GitCommand{
		Arguments: []string{"push", remote, ref},
		Env:       [][2]string{{"MJ_REVIEW_GATE", "1"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return output
}

func hookTestPushRejected(t *testing.T, root string, gate bool, refs ...string) checkpoint.GitOutput {
	t.Helper()
	output := hookTestPush(t, root, gate, refs...)
	if output.Status == 0 {
		t.Fatalf("the push of %v was accepted", refs)
	}
	return output
}

func hookTestPushAccepted(t *testing.T, root string, gate bool, refs ...string) checkpoint.GitOutput {
	t.Helper()
	output := hookTestPush(t, root, gate, refs...)
	if output.Status != 0 {
		t.Fatalf("the push of %v was refused: %s", refs, output.Stderr)
	}
	return output
}

func TestMasterRemoteParserAndWindowsDestinationAgreement(t *testing.T) {
	start := strings.Index(script, "is_non_relative_remote_url() {")
	end := strings.Index(script, "# Let Git match paths")
	if start < 0 || end <= start {
		t.Fatal("remote helpers are missing from the hook")
	}
	shell := hookTestShell(t)
	program := filepath.Join(t.TempDir(), "destination.sh")
	if err := os.WriteFile(program, []byte(script[start:end]+"\ncase \"$MJ_TEST_MODE\" in class) is_non_relative_remote_url \"$MJ_TEST_FIRST\" ;; same) same_remote_destination \"$MJ_TEST_FIRST\" \"$MJ_TEST_SECOND\" ;; esac"), 0o600); err != nil {
		t.Fatal(err)
	}
	run := func(mode, first, second string) bool {
		command := exec.Command(shell, program)
		command.Env = append(os.Environ(), "MJ_TEST_MODE="+mode, "MJ_TEST_FIRST="+first, "MJ_TEST_SECOND="+second)
		output, err := core.RunWithInput(command, nil)
		if err != nil {
			t.Fatal(err)
		}
		return output.Status.Success()
	}
	for _, test := range []struct {
		url   string
		valid bool
	}{
		{`x:/srv/repo.git`, true}, {`x://host/repo`, true},
		{`git@host:/srv/archive://repo.git`, true}, {`\\server\share\repo`, false},
		{`//server/share/repo`, true}, {`../origin.git`, false},
		{`https://example.com/repo`, true}, {`file://relative`, false},
	} {
		if got := isNonRelativeRemoteURL(test.url); got != test.valid || run("class", test.url, "") != got {
			t.Errorf("classifier %q: Go=%v hook=%v want=%v", test.url, got, run("class", test.url, ""), test.valid)
		}
	}
	windows := runtime.GOOS == "windows"
	for _, pair := range []struct {
		first, second string
		equal         bool
	}{
		{`../origin.git`, `../origin.git`, true},
		{`C:\repo\origin.git`, `C:/repo/origin.git`, windows},
		{`\\server\share\repo`, `//server/share/repo`, windows},
		{`x://host/repo`, `x:/host/repo`, false},
		{`C:\repo\..\other`, `C:/repo/../other`, false},
		{`C:\repo\file:stream`, `C:/repo/file:stream`, false},
		{`\\?\C:\repo`, `//?/C:/repo`, false},
		{`\\.\device\repo`, `//./device/repo`, false},
		{`//server/share\repo`, `//server/share/repo`, windows},
	} {
		goEqual := pair.first == pair.second || windows && sameWindowsLocalDestination(pair.first, pair.second)
		if got := run("same", pair.first, pair.second); got != pair.equal || got != goEqual {
			t.Errorf("%q / %q: hook=%v Go=%v want=%v", pair.first, pair.second, got, goEqual, pair.equal)
		}
	}
}

func TestRelativeRemoteDoesNotExemptStackedPublishedOrMergePushes(t *testing.T) {
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	testsGit(root, "remote", "set-url", "origin", "../origin.git")
	hookTestInstall(t, root)
	originalBranch := testsGit(root, "branch", "--show-current")
	base := testsGit(root, "rev-parse", "HEAD")
	hookTestCommitFile(t, root, "feature.txt", []byte("feature\n"))
	feature := testsGit(root, "rev-parse", "HEAD")
	tree := testsGit(root, "rev-parse", "HEAD^{tree}")
	hookTestRecordStacked(t, root, "reviewed-stacked", tree, feature)
	hookTestPushRejected(t, root, true, "HEAD:refs/heads/feature")
	hookTestPushAccepted(t, root, false, "HEAD:refs/heads/staging")
	hookTestPushRejected(t, root, true, "HEAD:refs/heads/published")
	hookTestCommitFile(t, root, "docs/notes.md", []byte("notes\n"))
	hookTestPushRejected(t, root, true, "HEAD:refs/heads/docs-feature")
	testsGit(root, "reset", "-q", "--hard", feature)
	hookTestReviewed(t, root)
	testsGit(root, "checkout", "-qb", "prerequisite", base)
	hookTestCommitFile(t, root, "upstream.txt", []byte("published prerequisite\n"))
	hookTestPushAccepted(t, root, false, "HEAD:refs/heads/prerequisite")
	testsGit(root, "checkout", "-q", originalBranch)
	testsGit(root, "merge", "-q", "--no-edit", "origin/prerequisite")
	hookTestPushRejected(t, root, true, "HEAD:refs/heads/merged")
}

func TestPublishedFeaturePushRequiresMatchingRemoteAndPreservedDestination(t *testing.T) {
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	hookTestInstall(t, root)
	base := testsGit(root, "rev-parse", "HEAD")
	hookTestPushAccepted(t, root, false, "HEAD:refs/heads/feature")
	hookTestCommitFile(t, root, "code.txt", []byte("published work\n"))
	published := testsGit(root, "rev-parse", "HEAD")
	hookTestPushAccepted(t, root, false, "HEAD:refs/heads/staging")
	result := hookTestPushAccepted(t, root, true, "HEAD:refs/heads/feature")
	if !strings.Contains(string(result.Stderr), "already published on origin") {
		t.Fatal(string(result.Stderr))
	}
	rejected := hookTestPushRejected(t, root, true, "HEAD:refs/heads/main")
	if !strings.Contains(string(rejected.Stderr), `base: "default"`) {
		t.Fatal(string(rejected.Stderr))
	}
	testsGit(root, "symbolic-ref", "--delete", "refs/remotes/origin/HEAD")
	hookTestPushRejected(t, root, true, "HEAD:refs/heads/another")
	testsGit(root, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
	other := filepath.Join(temp, "other.git")
	testsGit(temp, "init", "--bare", "-q", other)
	testsGit(root, "remote", "set-url", "--push", "origin", other)
	hookTestPushRejected(t, root, true, "HEAD:refs/heads/another")
	testsGit(root, "config", "--unset", "remote.origin.pushurl")
	testsGit(root, "remote", "add", "elsewhere", other)
	testsGit(root, "update-ref", "refs/remotes/elsewhere/main", base)
	testsGit(root, "symbolic-ref", "refs/remotes/elsewhere/HEAD", "refs/remotes/elsewhere/main")
	if output := hookTestPushRemote(t, root, "elsewhere", "HEAD:refs/heads/another"); output.Status == 0 {
		t.Fatal("a push to another remote was accepted")
	}
	testsGit(root, "reset", "-q", "--hard", base)
	hookTestCommitFile(t, root, "side.txt", []byte("different history\n"))
	hookTestPushAccepted(t, root, false, "HEAD:refs/heads/side")
	hookTestPushRejected(t, root, true, "+HEAD:refs/heads/feature")
	if testsGit(root, "rev-parse", "HEAD") == published {
		t.Fatal("the reset did not move HEAD")
	}
}

func TestStackedReceiptCannotCrossRemoteURLsForExactDocsOrMerges(t *testing.T) {
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	other := filepath.Join(temp, "other.git")
	testsGit(temp, "clone", "--bare", "-q", filepath.Join(temp, "origin.git"), other)
	hookTestInstall(t, root)
	hookTestCommitFile(t, root, "code.txt", []byte("stacked code\n"))
	base := testsGit(root, "rev-parse", "HEAD")
	tree := testsGit(root, "rev-parse", "HEAD^{tree}")
	hookTestRecordStacked(t, root, "reviewed-stacked", tree, base)
	testsGit(root, "remote", "add", "elsewhere", other)
	initial := testsGit(root, "rev-parse", "origin/main")
	testsGit(root, "update-ref", "refs/remotes/elsewhere/main", initial)
	pushOther := func() checkpoint.GitOutput {
		return hookTestPushRemote(t, root, "elsewhere", "HEAD:refs/heads/feature")
	}
	if pushOther().Status == 0 {
		t.Fatal("the push to another remote was accepted")
	}
	testsGit(root, "remote", "set-url", "--push", "origin", other)
	hookTestPushRejected(t, root, true, "HEAD:refs/heads/feature")
	hookTestCommitFile(t, root, "docs/notes.md", []byte("notes\n"))
	if pushOther().Status == 0 {
		t.Fatal("the documentation push to another remote was accepted")
	}
	hookTestPushRejected(t, root, true, "HEAD:refs/heads/feature")
	testsGit(root, "reset", "-q", "--hard", base)
	testsGit(root, "config", "--unset", "remote.origin.pushurl")
	hookTestPublishUpstream(t, temp, "upstream.txt", []byte("default advance\n"))
	hookTestMergeUpstream(root)
	upstream := testsGit(root, "rev-parse", "origin/main")
	testsGit(root, "update-ref", "refs/remotes/elsewhere/main", upstream)
	if pushOther().Status == 0 {
		t.Fatal("the merge push to another remote was accepted")
	}
	testsGit(root, "remote", "set-url", "--push", "origin", other)
	hookTestPushRejected(t, root, true, "HEAD:refs/heads/feature")
	testsGit(root, "config", "--unset", "remote.origin.pushurl")
	testsGit(root, "remote", "set-url", "origin", other)
	hookTestPushRejected(t, root, true, "HEAD:refs/heads/feature")
	testsGit(root, "reset", "-q", "--hard", base)
	hookTestPushRejected(t, root, true, "HEAD:refs/heads/feature")
	hookTestCommitFile(t, root, "docs/notes.md", []byte("notes\n"))
	hookTestPushRejected(t, root, true, "HEAD:refs/heads/feature")
}

func TestMissingRemoteHeadFailsClosedEvenWithKnownBranchRefs(t *testing.T) {
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	hookTestInstall(t, root)
	base := testsGit(root, "rev-parse", "HEAD")
	testsGit(root, "push", "-q", "origin", "HEAD:refs/heads/trunk")
	testsGit(root, "update-ref", "refs/remotes/origin/trunk", base)
	testsGit(root, "symbolic-ref", "--delete", "refs/remotes/origin/HEAD")
	testsGit(root, "update-ref", "-d", "refs/remotes/origin/main")
	hookTestCommitFile(t, root, "feature.txt", []byte("feature\n"))
	head := testsGit(root, "rev-parse", "HEAD")
	tree := testsGit(root, "rev-parse", "HEAD^{tree}")
	hookTestRecordStacked(t, root, "reviewed-stacked", tree, head)
	hookTestPushRejected(t, root, true, "HEAD:refs/heads/feature")
	testsGit(root, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/trunk")
	hookTestPushAccepted(t, root, true, "HEAD:refs/heads/feature")
	hookTestPushRejected(t, root, true, "HEAD:refs/heads/trunk")
	testsGit(root, "symbolic-ref", "--delete", "refs/remotes/origin/HEAD")
	testsGit(root, "update-ref", "refs/remotes/origin/master", base)
	rejected := hookTestPushRejected(t, root, true, "HEAD:refs/heads/another-feature")
	if !strings.Contains(string(rejected.Stderr), "git remote set-head origin --auto") {
		t.Fatal(string(rejected.Stderr))
	}
	hookTestPushRejected(t, root, true, "HEAD:refs/heads/master")
}

func TestInvalidRemoteHeadProtectsCustomDefaultsAndMultiURLFetches(t *testing.T) {
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	base := testsGit(root, "rev-parse", "HEAD")
	testsGit(root, "update-ref", "refs/remotes/origin/develop", base)
	hookTestInstall(t, root)
	hookTestCommitFile(t, root, "feature.txt", []byte("feature\n"))
	head := testsGit(root, "rev-parse", "HEAD")
	tree := testsGit(root, "rev-parse", "HEAD^{tree}")
	hookTestRecordStacked(t, root, "reviewed-stacked", tree, head)
	// An empty target is Rust's `None`: the remote HEAD is deleted.
	for _, target := range []string{"", "refs/remotes/origin/missing", "refs/heads/main"} {
		if target != "" {
			testsGit(root, "symbolic-ref", "refs/remotes/origin/HEAD", target)
		} else {
			testsGit(root, "symbolic-ref", "--delete", "refs/remotes/origin/HEAD")
		}
		for _, branch := range []string{"develop", "feature"} {
			rejected := hookTestPush(t, root, true, "HEAD:refs/heads/"+branch)
			if rejected.Status == 0 {
				t.Fatalf("target=%q branch=%s stderr=%s", target, branch, rejected.Stderr)
			}
			if !strings.Contains(string(rejected.Stderr), "git remote set-head origin --auto") {
				t.Fatalf("target=%q branch=%s stderr=%s", target, branch, rejected.Stderr)
			}
		}
	}
	testsGit(root, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/develop")
	for _, branch := range []string{"develop", "main", "master"} {
		hookTestPushRejected(t, root, true, "HEAD:refs/heads/"+branch)
	}
	hookTestPushAccepted(t, root, true, "HEAD:refs/heads/feature")
	url := testsGit(root, "remote", "get-url", "origin")
	testsGit(root, "remote", "set-url", "--add", "origin", url)
	hookTestPushRejected(t, root, true, "HEAD:refs/heads/other-feature")
}

func TestUnknownDefaultDoesNotExemptFeatureMergeToTrunk(t *testing.T) {
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	initial := testsGit(root, "rev-parse", "HEAD")
	branch := testsGit(root, "branch", "--show-current")
	testsGit(root, "push", "-q", "origin", "HEAD:refs/heads/trunk")
	testsGit(root, "checkout", "-qb", "prerequisite", initial)
	hookTestCommitFile(t, root, "upstream.txt", []byte("published\n"))
	testsGit(root, "push", "-q", "origin", "prerequisite")
	testsGit(root, "checkout", "-q", branch)
	hookTestInstall(t, root)
	hookTestCommitFile(t, root, "feature.txt", []byte("reviewed\n"))
	hookTestReviewed(t, root)
	testsGit(root, "merge", "-q", "--no-edit", "origin/prerequisite")
	testsGit(root, "symbolic-ref", "--delete", "refs/remotes/origin/HEAD")
	rejected := hookTestPush(t, root, true, "HEAD:refs/heads/trunk")
	hookTestRejectedAsUnreviewed(t, rejected)
	if !strings.Contains(string(rejected.Stderr), "git remote set-head origin --auto") {
		t.Fatal(string(rejected.Stderr))
	}
}

func TestCleanMergeChainSkipsOnlyEmptyFirstParentCommits(t *testing.T) {
	temp, root, _ := hookTestReviewedFeature(t)
	testsGit(root, "commit", "--allow-empty", "-qm", "empty")
	hookTestPublishUpstream(t, temp, "upstream.txt", []byte("first\n"))
	hookTestMergeUpstream(root)
	hookTestAcceptedAsACleanMerge(t, hookTestPush(t, root, true, "HEAD:refs/heads/feature"))
	testsGit(root, "commit", "--allow-empty", "-qm", "empty again")
	hookTestPublishUpstream(t, temp, "upstream.txt", []byte("second\n"))
	hookTestMergeUpstream(root)
	hookTestAcceptedAsACleanMerge(t, hookTestPush(t, root, true, "HEAD:refs/heads/feature"))
}

func TestStackedReceiptsAreLimitedToFeatureDestinations(t *testing.T) {
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	hookTestInstall(t, root)
	base := testsGit(root, "rev-parse", "HEAD")
	testsGit(root, "update-ref", "refs/remotes/origin/trunk", base)
	testsGit(root, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/trunk")
	for _, tier := range []string{"reviewed-stacked", "overridden-stacked"} {
		hookTestCommitFile(t, root, "feature.txt", []byte(tier))
		tree := testsGit(root, "rev-parse", "HEAD^{tree}")
		head := testsGit(root, "rev-parse", "HEAD")
		hookTestRecordStacked(t, root, tier, tree, head)
		hookTestPushAccepted(t, root, true, "HEAD:refs/heads/"+tier)
		for _, branch := range []string{"main", "master", "trunk"} {
			output := hookTestPushRejected(t, root, true, "HEAD:refs/heads/"+branch)
			if !strings.Contains(string(output.Stderr), `base: "default"`) {
				t.Fatal(string(output.Stderr))
			}
		}
	}
}

func TestStackedReceiptDoesNotBlockDefaultDocumentationOrCleanMerge(t *testing.T) {
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	hookTestInstall(t, root)
	hookTestCommitFile(t, root, "docs/notes.md", []byte("notes\n"))
	head := testsGit(root, "rev-parse", "HEAD")
	tree := testsGit(root, "rev-parse", "HEAD^{tree}")
	hookTestRecordStacked(t, root, "reviewed-stacked", tree, head)
	hookTestPushAccepted(t, root, true, "HEAD:refs/heads/main")
	temp, root, _ = hookTestReviewedFeature(t)
	hookTestPublishUpstream(t, temp, "upstream.txt", []byte("published\n"))
	hookTestMergeUpstream(root)
	head = testsGit(root, "rev-parse", "HEAD")
	tree = testsGit(root, "rev-parse", "HEAD^{tree}")
	hookTestRecordStacked(t, root, "overridden-stacked", tree, head)
	hookTestAcceptedAsACleanMerge(t, hookTestPush(t, root, true, "HEAD:refs/heads/main"))
}

func TestNonCommitRemoteRefsDoNotBreakPublishedMergesAndTagsAreProtected(t *testing.T) {
	temp, root, base := hookTestReviewedFeature(t)
	hookTestPublishUpstream(t, temp, "upstream.txt", []byte("published\n"))
	blob := testsGit(root, "rev-parse", "HEAD:tracked.txt")
	testsGit(root, "update-ref", "refs/remotes/origin/stray-blob", blob)
	hookTestMergeUpstream(root)
	hookTestAcceptedAsACleanMerge(t, hookTestPush(t, root, true, "HEAD:refs/heads/feature"))
	testsGit(root, "reset", "-q", "--hard", base)
	tree := testsGit(root, "rev-parse", "HEAD^{tree}")
	testsGit(root, "update-ref", "-d", "refs/mj/reviewed/"+tree)
	hookTestRecordStacked(t, root, "reviewed-stacked", tree, base)
	tag := hookTestPushRejected(t, root, true, "HEAD:refs/tags/v1")
	if !strings.Contains(string(tag.Stderr), `base: "default"`) {
		t.Fatal(string(tag.Stderr))
	}
}

func TestChainedPublishedFeatureAndDefaultMergesRequireAFeatureDestination(t *testing.T) {
	temp, root, _ := hookTestReviewedFeature(t)
	other := filepath.Join(temp, "other")
	origin := filepath.Join(temp, "origin.git")
	testsGit(temp, "clone", "-q", origin, other)
	testsGit(other, "config", "user.name", "Test")
	testsGit(other, "config", "user.email", "test@example.test")
	testsGit(other, "checkout", "-qb", "prerequisite")
	hookTestCommitFile(t, other, "prerequisite", []byte("upstream feature\n"))
	testsGit(other, "push", "-q", "origin", "prerequisite")
	testsGit(root, "fetch", "-q", "origin")
	a2 := testsGit(root, "rev-parse", "origin/prerequisite")
	tree := testsGit(root, "rev-parse", "origin/prerequisite^{tree}")
	pushTestRecordReviewed(t, root, tree, a2)
	testsGit(root, "merge", "-q", "--no-edit", "origin/prerequisite")
	testsGit(other, "checkout", "-q", "main")
	hookTestCommitFile(t, other, "default", []byte("default advance\n"))
	testsGit(other, "push", "-q", "origin", "main")
	testsGit(root, "fetch", "-q", "origin")
	hookTestMergeUpstream(root)
	hookTestAcceptedAsACleanMerge(t, hookTestPush(t, root, true, "HEAD:refs/heads/feature"))
	hookTestRejectedAsUnreviewed(t, hookTestPush(t, root, true, "HEAD:refs/heads/main"))
	published := hookTestPushAccepted(t, root, true, "HEAD:refs/heads/second-feature")
	if !strings.Contains(string(published.Stderr), "already published on origin") {
		t.Fatal(string(published.Stderr))
	}
}

func TestStackedReceiptAllowsDocumentationAndSuccessorMergeOnlyOnFeature(t *testing.T) {
	temp, root, base := hookTestReviewedFeature(t)
	tree := testsGit(root, "rev-parse", "HEAD^{tree}")
	testsGit(root, "update-ref", "-d", "refs/mj/reviewed/"+tree)
	hookTestRecordStacked(t, root, "reviewed-stacked", tree, base)
	hookTestCommitFile(t, root, "docs/notes.md", []byte("notes\n"))
	hookTestPushAccepted(t, root, true, "HEAD:refs/heads/docs-feature")
	hookTestRejectedAsUnreviewed(t, hookTestPush(t, root, true, "HEAD:refs/heads/main"))
	testsGit(root, "reset", "-q", "--hard", base)
	hookTestPushAccepted(t, root, true, "HEAD:refs/heads/feature")
	testsGit(root, "update-ref", "-d", fmt.Sprintf("refs/mj/reviewed-stacked/%s/%s", hookTestRemoteID(t, root), tree))
	hookTestPublishUpstream(t, temp, "upstream.txt", []byte("published\n"))
	hookTestMergeUpstream(root)
	hookTestAcceptedAsACleanMerge(t, hookTestPush(t, root, true, "HEAD:refs/heads/feature"))
	hookTestRejectedAsUnreviewed(t, hookTestPush(t, root, true, "HEAD:refs/heads/main"))
}

func TestCleanPublishedFeatureMergeIsNotADefaultBranchExemption(t *testing.T) {
	temp, root, _ := hookTestReviewedFeature(t)
	other := filepath.Join(temp, "other")
	origin := filepath.Join(temp, "origin.git")
	testsGit(temp, "clone", "-q", origin, other)
	testsGit(other, "config", "user.name", "Test")
	testsGit(other, "config", "user.email", "test@example.test")
	hookTestCommitFile(t, other, "prerequisite.txt", []byte("published\n"))
	testsGit(other, "push", "-q", "origin", "HEAD:refs/heads/prerequisite")
	testsGit(root, "fetch", "-q", "origin")
	testsGit(root, "merge", "-q", "--no-edit", "origin/prerequisite")
	hookTestAcceptedAsACleanMerge(t, hookTestPush(t, root, true, "HEAD:refs/heads/feature"))
	hookTestRejectedAsUnreviewed(t, hookTestPush(t, root, true, "HEAD:refs/heads/main"))
}

// Capture records a scoped receipt and the actual hook accepts it for the
// same destination, including Windows spellings that Git passes differently.
func TestStackedCaptureReceiptMatchesHookForWindowsRemotePaths(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows destination spellings")
	}
	for _, test := range []struct {
		name, fetch, push string
	}{
		{"unc", `\\server\share\repo.git`, `\\server\share\repo.git`},
		{"drive-separators", `C:\repo\origin.git`, `C:/repo/origin.git`},
	} {
		t.Run(test.name, func(t *testing.T) {
			temp := pushTestRepository(t)
			root := filepath.Join(temp, "checkout")
			initial := testsGit(root, "rev-parse", "HEAD")
			testsGit(root, "checkout", "-qb", "prerequisite")
			pushTestCommit(t, root, "prerequisite")
			testsGit(root, "push", "-q", "origin", "prerequisite")
			testsGit(root, "checkout", "-qb", "feature", "origin/prerequisite")
			commit := pushTestCommit(t, root, "feature")
			testsGit(root, "remote", "set-url", "origin", test.fetch)
			testsGit(root, "remote", "set-url", "--push", "origin", test.push)
			capture := pushTestCapture(t, root, initial)
			if capture.Stacked == nil {
				t.Fatal("capture did not select the published prerequisite")
			}
			id := pushTestOriginID(t, root)
			tree := testsGit(root, "rev-parse", "HEAD^{tree}")
			pushTestRecordScoped(t, root, tree, commit, &id)
			hookTestInstall(t, root)
			invoke := func(url string) core.ProcessOutput {
				command := exec.Command(hookTestShell(t), filepath.Join(root, ".git", "hooks", "pre-push"), "origin", url)
				command.Dir = root
				command.Env = append(os.Environ(), "MJ_REVIEW_GATE=1")
				input := fmt.Sprintf("refs/heads/feature %s refs/heads/feature %s\n", commit, strings.Repeat("0", len(commit)))
				output, err := core.RunWithInput(command, []byte(input))
				if err != nil {
					t.Fatal(err)
				}
				return output
			}
			if got := invoke(test.push); !got.Status.Success() {
				t.Fatalf("same destination rejected: %s", got.Stderr)
			}
			if got := invoke(`C:/different/repository.git`); got.Status.Success() {
				t.Fatal("receipt accepted for a different destination")
			}
		})
	}
}

func TestRelativeOriginAllowsReviewedCleanMergeToDefault(t *testing.T) {
	temp, root, _ := hookTestReviewedFeature(t)
	testsGit(root, "remote", "set-url", "origin", "../origin.git")
	hookTestPublishUpstream(t, temp, "upstream-relative.txt", []byte("published\n"))
	hookTestMergeUpstream(root)
	hookTestAcceptedAsACleanMerge(t, hookTestPush(t, root, true, "HEAD:refs/heads/main"))
}

func TestUnixBackslashRemoteCannotBorrowStackedReceipt(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix backslash is a filename character")
	}
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	initial := testsGit(root, "rev-parse", "HEAD")
	testsGit(root, "checkout", "-qb", "prerequisite")
	pushTestCommit(t, root, "prerequisite")
	testsGit(root, "push", "-q", "origin", "prerequisite")
	testsGit(root, "checkout", "-qb", "feature", "origin/prerequisite")
	commit := pushTestCommit(t, root, "feature")
	fetch := `//server/share\repo`
	testsGit(root, "remote", "set-url", "origin", fetch)
	capture := pushTestCapture(t, root, initial)
	if capture.Stacked == nil {
		t.Fatal("capture did not select a stacked base")
	}
	id := pushTestOriginID(t, root)
	pushTestRecordScoped(t, root, testsGit(root, "rev-parse", "HEAD^{tree}"), commit, &id)
	hookTestInstall(t, root)
	command := exec.Command(hookTestShell(t), filepath.Join(root, ".git", "hooks", "pre-push"), "origin", `//server/share/repo`)
	command.Dir = root
	command.Env = append(os.Environ(), "MJ_REVIEW_GATE=1")
	input := fmt.Sprintf("refs/heads/feature %s refs/heads/feature %s\n", commit, strings.Repeat("0", len(commit)))
	result, err := core.RunWithInput(command, []byte(input))
	if err != nil {
		t.Fatal(err)
	}
	if result.Status.Success() {
		t.Fatal("receipt accepted for a different Unix path")
	}
}

func TestRemoteDestinationReceiptIDsPreserveConfiguredFetchBytes(t *testing.T) {
	root := filepath.Join(pushTestRepository(t), "checkout")
	windows := runtime.GOOS == "windows"
	for _, test := range []struct {
		name, fetch, push string
		eligible          bool
	}{
		{"one-letter-scp", `x:/srv/repo.git`, `x:/srv/repo.git`, true},
		{"scp-embedded-scheme", `git@host:/srv/archive://repo.git`, `git@host:/srv/archive://repo.git`, true},
		{"https", `https://example.com/a`, `https://example.com/a`, true},
		{"relative", `../origin.git`, `../origin.git`, false},
		{"unc-backslash", `\\server\share\repo`, `\\server\share\repo`, windows},
		{"unc-mixed", `\\server\share\repo`, `//server/share/repo`, windows},
		{"drive-mixed", `C:\repo\origin.git`, `C:/repo/origin.git`, windows},
		{"single-letter-url", `x://host/repo`, `x:/host/repo`, false},
		{"different", `https://example.com/a`, `https://example.com/b`, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			testsGit(root, "remote", "set-url", "origin", test.fetch)
			testsGit(root, "remote", "set-url", "--push", "origin", test.push)
			id, err := originURLID(checkpoint.SystemGit{}, root)
			if err != nil {
				t.Fatal(err)
			}
			if (id != nil) != test.eligible {
				t.Fatalf("id=%v, want eligible=%v", id, test.eligible)
			}
			if id != nil {
				output, err := checkpoint.SystemGit{}.Run(root, &checkpoint.GitCommand{Arguments: []string{"hash-object", "--stdin"}, Stdin: []byte(test.fetch)})
				if err != nil || output.Status != 0 {
					t.Fatalf("hash: %v status=%v", err, output.Status)
				}
				if *id != strings.TrimSpace(string(output.Stdout)) {
					t.Fatalf("receipt id=%s, fetch URL hash=%s", *id, output.Stdout)
				}
			}
		})
	}
}

func TestWindowsGitPushUsesConfiguredDrivePathReceipt(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("requires Git for Windows")
	}
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	initial := testsGit(root, "rev-parse", "HEAD")
	testsGit(root, "checkout", "-qb", "prerequisite")
	pushTestCommit(t, root, "prerequisite")
	testsGit(root, "push", "-q", "origin", "prerequisite")
	testsGit(root, "checkout", "-qb", "feature", "origin/prerequisite")
	commit := pushTestCommit(t, root, "feature")
	capture := pushTestCapture(t, root, initial)
	if capture.Stacked == nil {
		t.Fatal("capture did not select the prerequisite")
	}
	id := pushTestOriginID(t, root)
	pushTestRecordScoped(t, root, testsGit(root, "rev-parse", "HEAD^{tree}"), commit, &id)
	hookTestInstall(t, root)
	result := hookTestPush(t, root, true, "HEAD:refs/heads/feature")
	if result.Status != 0 {
		t.Fatalf("Git push rejected the capture receipt: %s", result.Stderr)
	}
}

// hookTestForkRemote adds a remote named origin/fork, which Git fetches into
// refs/remotes/origin/fork/, inside the path of origin's own refs.
func hookTestForkRemote(t *testing.T, temp, root string) {
	t.Helper()
	fork := filepath.Join(temp, "fork.git")
	if err := os.Mkdir(fork, 0o777); err != nil {
		t.Fatal(err)
	}
	testsGit(fork, "init", "--bare", "-q", "-b", "main")
	testsGit(root, "remote", "add", "origin/fork", fork)
}

// hookTestPushUngated pushes ref to remote with the gate off.
func hookTestPushUngated(t *testing.T, root, remote, ref string) {
	t.Helper()
	output, err := checkpoint.SystemGit{}.Run(root, &checkpoint.GitCommand{
		Arguments: []string{"push", "-q", remote, ref},
		Env:       [][2]string{{"MJ_REVIEW_GATE", "0"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if output.Status != 0 {
		t.Fatalf("push %s %s: %s", remote, ref, output.Stderr)
	}
}

func TestHookTakesOnlyRefsThatTheRemotesRefspecsFetchAsPublished(t *testing.T) {
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	hookTestInstall(t, root)
	hookTestForkRemote(t, temp, root)
	testsGit(root, "checkout", "-qb", "feature")
	hookTestCommitFile(t, root, "feature.txt", []byte("unreviewed\n"))
	hookTestPushUngated(t, root, "origin/fork", "HEAD:refs/heads/feature")
	testsGit(root, "fetch", "-q", "origin/fork")
	// refs/remotes/origin/fork/feature holds the commit, but origin does not.
	hookTestRejectedAsUnreviewed(t, hookTestPush(t, root, true, "HEAD:refs/heads/feature"))
	// Nor is that commit published history for a new branch's documentation.
	hookTestCommitFile(t, root, "docs/guide.md", []byte("guide\n"))
	hookTestRejectedAsUnreviewed(t, hookTestPush(t, root, true, "HEAD:refs/heads/feature"))
	// The fork leaves origin's own published history as it was.
	hookTestPushUngated(t, root, "origin", "HEAD~1:refs/heads/published")
	published := hookTestPush(t, root, true, "HEAD~1:refs/heads/copy")
	if published.Status != 0 || !strings.Contains(string(published.Stderr), "already published on origin;") {
		t.Fatalf("status %d: %s", published.Status, published.Stderr)
	}
	// Once origin's refspecs leave the fork's refs to it, the fork's own
	// published history is the fork's.
	testsGit(root, "config", "--add", "remote.origin.fetch", "^refs/heads/fork/*")
	hookTestPushUngated(t, root, "origin/fork", "HEAD~1:refs/heads/main")
	testsGit(root, "fetch", "-q", "origin/fork")
	testsGit(root, "remote", "set-head", "origin/fork", "main")
	testsGit(root, "reset", "-q", "--hard", "HEAD~1")
	published = hookTestPushRemote(t, root, "origin/fork", "HEAD:refs/heads/copy")
	if published.Status != 0 || !strings.Contains(string(published.Stderr), "already published on origin/fork") {
		t.Fatalf("status %d: %s", published.Status, published.Stderr)
	}
}

func TestHookFollowsACustomFetchNamespace(t *testing.T) {
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	hookTestInstall(t, root)
	testsGit(root, "config", "--replace-all", "remote.origin.fetch", "+refs/heads/main:refs/remotes/origin/main")
	testsGit(root, "config", "--add", "remote.origin.fetch", "+refs/heads/*:refs/remotes/upstream/*")
	testsGit(root, "checkout", "-qb", "feature")
	hookTestCommitFile(t, root, "feature.txt", []byte("published\n"))
	hookTestPushUngated(t, root, "origin", "HEAD:refs/heads/feature")
	testsGit(root, "fetch", "-q", "origin")
	testsGit(root, "update-ref", "-d", "refs/remotes/origin/feature")
	published := hookTestPush(t, root, true, "HEAD:refs/heads/copy")
	if published.Status != 0 || !strings.Contains(string(published.Stderr), "already published on origin") {
		t.Fatalf("status %d: %s", published.Status, published.Stderr)
	}
}

// A remote that fetches only into another namespace still has a default
// branch, the ref that holds its main (#3387).
func TestHookUsesTheDefaultBranchOfACustomFetchNamespace(t *testing.T) {
	temp, root, _ := hookTestReviewedFeature(t)
	testsGit(root, "config", "--replace-all", "remote.origin.fetch", "+refs/heads/*:refs/remotes/upstream/*")
	testsGit(root, "symbolic-ref", "--delete", "refs/remotes/origin/HEAD")
	testsGit(root, "update-ref", "-d", "refs/remotes/origin/main")
	hookTestPublishUpstream(t, temp, "upstream.txt", []byte("published\n"))
	reviewed := testsGit(root, "rev-parse", "HEAD")
	// Without a cached HEAD every branch is protected, and new documentation
	// may build on the published default branch.
	testsGit(root, "checkout", "-qb", "docs", "refs/remotes/upstream/main")
	hookTestCommitFile(t, root, "docs/guide.md", []byte("guide\n"))
	documentation := hookTestPush(t, root, true, "HEAD:refs/heads/docs")
	if documentation.Status != 0 || !strings.Contains(string(documentation.Stderr), "changes only plain documentation") {
		t.Fatalf("status %d: %s", documentation.Status, documentation.Stderr)
	}
	hookTestCommitFile(t, root, "code.txt", []byte("unreviewed\n"))
	rejected := hookTestPush(t, root, true, "HEAD:refs/heads/code")
	hookTestRejectedAsUnreviewed(t, rejected)
	if !strings.Contains(string(rejected.Stderr), "git remote set-head origin --auto") {
		t.Fatal(string(rejected.Stderr))
	}
	// Reviewed work merges cleanly with that default branch, on a feature
	// branch and on main.
	testsGit(root, "checkout", "-qB", "merged", reviewed)
	testsGit(root, "merge", "-q", "--no-edit", "refs/remotes/upstream/main")
	hookTestAcceptedAsACleanMerge(t, hookTestPush(t, root, true, "HEAD:refs/heads/feature"))
	hookTestAcceptedAsACleanMerge(t, hookTestPush(t, root, true, "HEAD:refs/heads/main"))
}

func TestHookRefusesARemoteHeadThatNamesAnotherRemotesRef(t *testing.T) {
	temp, root, reviewed := hookTestReviewedFeature(t)
	hookTestForkRemote(t, temp, root)
	branch := testsGit(root, "branch", "--show-current")
	testsGit(root, "checkout", "-qb", "side", reviewed+"~2")
	hookTestCommitFile(t, root, "upstream.txt", []byte("unreviewed\n"))
	hookTestPushUngated(t, root, "origin/fork", "HEAD:refs/heads/main")
	testsGit(root, "checkout", "-q", branch)
	testsGit(root, "fetch", "-q", "origin/fork")
	// origin's HEAD now names a ref that origin/fork's fetch writes.
	testsGit(root, "remote", "set-head", "origin", "fork/main")
	testsGit(root, "merge", "-q", "--no-edit", "refs/remotes/origin/fork/main")
	rejected := hookTestPush(t, root, true, "HEAD:refs/heads/main")
	hookTestRejectedAsUnreviewed(t, rejected)
	rejected = hookTestPush(t, root, true, "HEAD:refs/heads/feature")
	hookTestRejectedAsUnreviewed(t, rejected)
	if !strings.Contains(string(rejected.Stderr), "git remote set-head origin --auto") {
		t.Fatal(string(rejected.Stderr))
	}
}

func TestHookRefusesADefaultBranchRefThatIsASymref(t *testing.T) {
	temp, root, reviewed := hookTestReviewedFeature(t)
	hookTestForkRemote(t, temp, root)
	branch := testsGit(root, "branch", "--show-current")
	testsGit(root, "checkout", "-qb", "side", reviewed+"~2")
	hookTestCommitFile(t, root, "upstream.txt", []byte("unreviewed\n"))
	hookTestPushUngated(t, root, "origin/fork", "HEAD:refs/heads/main")
	testsGit(root, "checkout", "-q", branch)
	testsGit(root, "fetch", "-q", "origin/fork")
	// origin's refspecs write refs/remotes/origin/main, but as a symref it
	// shows origin/fork's branch.
	testsGit(root, "update-ref", "-d", "refs/remotes/origin/main")
	testsGit(root, "symbolic-ref", "refs/remotes/origin/main", "refs/remotes/origin/fork/main")
	testsGit(root, "merge", "-q", "--no-edit", "refs/remotes/origin/fork/main")
	// Git follows origin's cached HEAD through refs/remotes/origin/main.
	hookTestRejectedAsUnreviewed(t, hookTestPush(t, root, true, "HEAD:refs/heads/main"))
	testsGit(root, "symbolic-ref", "--delete", "refs/remotes/origin/HEAD")
	hookTestRejectedAsUnreviewed(t, hookTestPush(t, root, true, "HEAD:refs/heads/main"))
}

// The hook and core.TrackedBranch must read the same refspecs the same way.
func TestHookRemoteBranchesAgreeWithTrackedBranch(t *testing.T) {
	start := strings.Index(script, "# Every remote's fetch refspecs")
	end := strings.Index(script, "# The commit of the remote's default branch")
	if start < 0 || end <= start {
		t.Fatal("the refspec helpers are missing from the hook")
	}
	temp := t.TempDir()
	program := filepath.Join(temp, "branches.sh")
	if err := os.WriteFile(program, []byte(script[start:end]+"tmp=$MJ_TEST_TMP\nfetch_refspecs \"$1\" > \"$tmp.specs\" || exit 1\nremote_branches\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(temp, "checkout")
	if err := os.Mkdir(root, 0o777); err != nil {
		t.Fatal(err)
	}
	testsGit(root, "init", "-q")
	remotes := []struct {
		name  string
		specs []string
	}{
		{"origin", []string{
			"+refs/heads/*:refs/remotes/origin/*", "^refs/heads/fork/*",
			"+refs/heads/main:refs/remotes/mirror/main", "refs/pull/*/head:refs/remotes/origin/pr/*",
			"+refs/tags/*:refs/remotes/origin/tags/*", "main:remotes/origin/short",
			"trunk:refs/remotes/abbreviated", "refs/heads/no-destination",
		}},
		{"origin/fork", []string{"+refs/heads/*:refs/remotes/origin/fork/*", "^refs/heads/*-wip"}},
		{"o[r]i*g?n", []string{"+refs/heads/*:refs/remotes/glob/*", "+refs/heads/*:glob/*"}},
		{"dots.in.name", []string{
			"+refs/heads/*/x:refs/remotes/dots/*/x", "++refs/heads/same-a:refs/remotes/dots/same",
			"+refs/heads/same-b:refs/remotes/dots/same", "+refs/heads/twice:refs/remotes/dots/twice",
			"+refs/heads/twice:refs/remotes/dots/twice", "+refs/heads/:refs/remotes/dots/empty",
		}},
		{`we ird\%s$x`, []string{"+refs/heads/*:refs/remotes/weird/*", "^refs/heads/tmp/*"}},
	}
	refs := []string{
		"refs/remotes/origin/main", "refs/remotes/origin/fork/main", "refs/remotes/origin/fork/x-wip",
		"refs/remotes/origin/forked", "refs/remotes/mirror/main", "refs/remotes/origin/pr/1",
		"refs/remotes/origin/tags/v1", "refs/remotes/origin/short", "refs/remotes/abbreviated",
		"refs/remotes/glob/a", "refs/remotes/dots/a/x", "refs/remotes/dots/a/y", "refs/remotes/dots/same",
		"refs/remotes/dots/twice", "refs/remotes/dots/empty", "refs/remotes/weird/tmp/a",
		"refs/remotes/weird/b", "refs/remotes/nofetch/main", "refs/heads/main", "refs/remotes/origin/",
		"refs/remotes/origin/HEAD",
	}
	// Windows passes arguments as UTF-16, which cannot hold these bytes.
	if runtime.GOOS != "windows" {
		remotes = append(remotes, struct {
			name  string
			specs []string
		}{"caf\xe9", []string{"+refs/heads/*:refs/remotes/caf\xe9/*", "+refs/heads/\xff*:refs/remotes/origin/\xfe*"}})
		refs = append(refs, "refs/remotes/caf\xe9/main", "refs/remotes/origin/\xfex", "refs/remotes/origin/\xff")
	}
	testsGit(root, "config", "remote.nofetch.url", "unused")
	for _, remote := range remotes {
		for _, spec := range remote.specs {
			testsGit(root, "config", "--add", "remote."+remote.name+".fetch", spec)
		}
	}
	listed, err := checkpoint.SystemGit{}.Run(root, &checkpoint.GitCommand{Arguments: core.FetchRefspecsArgs()})
	if err != nil {
		t.Fatal(err)
	}
	specs, err := core.ParseFetchRefspecs(&core.CommandOutput{Status: listed.Status, Stdout: listed.Stdout, Stderr: listed.Stderr})
	if err != nil {
		t.Fatal(err)
	}
	shells := []string{hookTestShell(t)}
	if runtime.GOOS != "windows" {
		if bash, err := exec.LookPath("bash"); err == nil {
			shells = append(shells, bash)
		}
	}
	var names, data strings.Builder
	for _, ref := range refs {
		names.WriteString(ref + "\n")
		data.WriteString(ref + "\t\t" + ref + "\n")
	}
	// A symref holds no branch, whatever its name.
	data.WriteString("refs/remotes/origin/main\trefs/remotes/origin/main\tsymref\n")
	selected := []string{"nofetch", "absent"}
	for _, remote := range remotes {
		selected = append(selected, remote.name)
	}
	held := 0
	for _, shell := range shells {
		for _, remote := range selected {
			var branches, holders []string
			for _, ref := range refs {
				if branch, ok := core.TrackedBranch(specs, remote, ref); ok {
					branches = append(branches, branch)
					holders = append(holders, ref)
				}
			}
			held += len(holders)
			run := func(input string) []string {
				command := exec.Command(shell, program, remote)
				command.Dir = root
				command.Env = append(os.Environ(), "MJ_TEST_TMP="+filepath.ToSlash(filepath.Join(temp, "hook")))
				output, err := core.RunWithInput(command, []byte(input))
				if err != nil {
					t.Fatal(err)
				}
				if !output.Status.Success() {
					t.Fatalf("%s %q: %s", shell, remote, output.Stderr)
				}
				return strings.Fields(string(output.Stdout))
			}
			if got := run(names.String()); !slices.Equal(got, branches) {
				t.Errorf("%s %q: hook branches %q, core.TrackedBranch %q", shell, remote, got, branches)
			}
			if got := run(data.String()); !slices.Equal(got, holders) {
				t.Errorf("%s %q: hook refs %q, core.TrackedBranch %q", shell, remote, got, holders)
			}
		}
	}
	if held == 0 {
		t.Fatal("no ref holds a branch")
	}
}

// The gate and review capture must pick the same default branch for a
// remote, whatever namespace its refspecs fetch into (#3387).
func TestHookDefaultBranchAgreesWithCapture(t *testing.T) {
	start := strings.Index(script, "# Every remote's fetch refspecs")
	end := strings.Index(script, "is_default_remote_ref() {")
	if start < 0 || end <= start {
		t.Fatal("the default-branch helpers are missing from the hook")
	}
	temp := t.TempDir()
	program := filepath.Join(temp, "default.sh")
	if err := os.WriteFile(program, []byte(script[start:end]+"tmp=$MJ_TEST_TMP\nfetch_refspecs \"$1\" > \"$tmp.specs\" || exit 1\nremote_default_branch \"$1\" || echo none\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	shells := []string{hookTestShell(t)}
	if runtime.GOOS != "windows" {
		for _, name := range []string{"bash", "dash"} {
			if shell, err := exec.LookPath(name); err == nil {
				shells = append(shells, shell)
			}
		}
	}
	standard := []string{"+refs/heads/*:refs/remotes/origin/*"}
	custom := []string{"+refs/heads/*:refs/remotes/upstream/*"}
	cases := []struct {
		name string
		// specs are origin's refspecs, then any other remote's.
		specs map[string][]string
		// refs name each ref's commit: a number, "tag <number>" for an
		// annotated tag of it, or "symref <ref>".
		refs map[string]string
		head string
		want string
	}{
		{"standard prefers main", map[string][]string{"origin": standard},
			map[string]string{"refs/remotes/origin/main": "1", "refs/remotes/origin/master": "2"}, "", "1"},
		{"standard follows its cached HEAD", map[string][]string{"origin": standard},
			map[string]string{"refs/remotes/origin/main": "1", "refs/remotes/origin/develop": "3"}, "refs/remotes/origin/develop", "3"},
		{"custom namespace main", map[string][]string{"origin": custom},
			map[string]string{"refs/remotes/upstream/main": "1", "refs/remotes/upstream/master": "2", "refs/remotes/origin/main": "3"}, "", "1"},
		{"custom namespace master", map[string][]string{"origin": custom},
			map[string]string{"refs/remotes/upstream/master": "2", "refs/remotes/origin/master": "3"}, "", "2"},
		{"cached HEAD naming another namespace", map[string][]string{"origin": custom},
			map[string]string{"refs/remotes/upstream/main": "1", "refs/remotes/upstream/develop": "3"}, "refs/remotes/upstream/develop", "1"},
		{"cached HEAD naming another namespace's master", map[string][]string{"origin": custom},
			map[string]string{"refs/remotes/upstream/main": "1", "refs/remotes/upstream/master": "2"}, "refs/remotes/upstream/master", "1"},
		{"own path before an earlier name", map[string][]string{"origin": {"+refs/heads/main:refs/remotes/a-mirror/main", standard[0]}},
			map[string]string{"refs/remotes/a-mirror/main": "2", "refs/remotes/origin/main": "1"}, "", "1"},
		{"first name otherwise", map[string][]string{"origin": {"+refs/heads/*:refs/remotes/zeta/*", "+refs/heads/main:refs/remotes/alpha/main"}},
			map[string]string{"refs/remotes/alpha/main": "2", "refs/remotes/zeta/main": "1"}, "", "2"},
		{"contested by another remote", map[string][]string{"origin": custom, "fork": {"+refs/heads/main:refs/remotes/upstream/main"}},
			map[string]string{"refs/remotes/upstream/main": "1", "refs/remotes/upstream/master": "2"}, "", "2"},
		{"inside another remote's path", map[string][]string{"origin": standard, "origin/fork": {"+refs/heads/*:refs/remotes/origin/fork/*"}},
			map[string]string{"refs/remotes/origin/fork/main": "1"}, "", "none"},
		{"negated", map[string][]string{"origin": {custom[0], "^refs/heads/main"}},
			map[string]string{"refs/remotes/upstream/main": "1", "refs/remotes/upstream/master": "2"}, "", "2"},
		{"symref", map[string][]string{"origin": custom},
			map[string]string{"refs/remotes/upstream/x": "3", "refs/remotes/upstream/main": "symref refs/remotes/upstream/x", "refs/remotes/upstream/master": "2"}, "", "2"},
		{"annotated tag", map[string][]string{"origin": custom},
			map[string]string{"refs/remotes/upstream/main": "tag 1", "refs/remotes/upstream/master": "2"}, "", "2"},
		{"no refspecs", map[string][]string{"origin": nil},
			map[string]string{"refs/remotes/origin/main": "1"}, "", "none"},
	}
	for index, test := range cases {
		root := filepath.Join(temp, fmt.Sprint(index))
		if err := os.Mkdir(root, 0o777); err != nil {
			t.Fatal(err)
		}
		// No local main or master, whose commits capture falls back to.
		testsGit(root, "init", "-q", "-b", "scratch")
		empty := testsGit(root, "hash-object", "-t", "tree", "--stdin")
		commits := map[string]string{}
		for _, number := range []string{"1", "2", "3"} {
			commits[number] = testsGit(root, "-c", "user.name=Review Test", "-c", "user.email=review@example.test",
				"commit-tree", empty, "-m", number)
		}
		testsGit(root, "config", "remote.origin.url", "unused")
		for remote, specs := range test.specs {
			for _, spec := range specs {
				testsGit(root, "config", "--add", "remote."+remote+".fetch", spec)
			}
		}
		for ref, value := range test.refs {
			if number, ok := strings.CutPrefix(value, "tag "); ok {
				testsGit(root, "-c", "user.name=Review Test", "-c", "user.email=review@example.test",
					"tag", "-a", "-m", "tag", "t"+number, commits[number])
				testsGit(root, "update-ref", ref, testsGit(root, "rev-parse", "refs/tags/t"+number))
			} else if target, ok := strings.CutPrefix(value, "symref "); ok {
				testsGit(root, "symbolic-ref", ref, target)
			} else {
				testsGit(root, "update-ref", ref, commits[value])
			}
		}
		if test.head != "" {
			testsGit(root, "symbolic-ref", "refs/remotes/origin/HEAD", test.head)
		}
		want := "none"
		if test.want != "none" {
			want = commits[test.want]
		}
		origin, err := readOriginBranches(checkpoint.SystemGit{}, root)
		if err != nil {
			t.Fatal(err)
		}
		captured, err := origin.defaultBranch(checkpoint.SystemGit{}, root)
		if err != nil {
			t.Fatal(err)
		}
		capture := "none"
		if captured != nil {
			capture = captured.commit
		}
		if capture != want {
			t.Errorf("%s: capture picks %s, want %s", test.name, capture, want)
		}
		for _, shell := range shells {
			command := exec.Command(shell, program, "origin")
			command.Dir = root
			command.Env = append(os.Environ(), "MJ_TEST_TMP="+filepath.ToSlash(filepath.Join(temp, "hook")))
			output, err := core.RunWithInput(command, nil)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.TrimSpace(string(output.Stdout)); !output.Status.Success() || got != capture {
				t.Errorf("%s: %s picks %s, capture %s: %s", test.name, shell, got, capture, output.Stderr)
			}
		}
	}
}
