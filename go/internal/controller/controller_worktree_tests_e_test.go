// The tests of mj-controller/src/controller/worktree/tests.rs that follow
// group D (cached origin HEAD preservation and Windows direct checkouts).

package controller

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"unicode/utf16"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// worktreeOriginHeadSymbolicRef is the `symbolic-ref --quiet
// refs/remotes/origin/HEAD` of staging, as its Git exit status and output.
func worktreeOriginHeadSymbolicRef(t *testing.T, staging string) core.CommandOutput {
	t.Helper()
	command := core.NewCommandSpec("git", []string{"-C", staging, "symbolic-ref", "--quiet", "refs/remotes/origin/HEAD"})
	output, err := core.ProcessExecutor{}.Execute(&command)
	requireNoError(t, err)
	return output
}

func TestSeedCloneFromSourcePreservesOnlyValidOriginHead(t *testing.T) {
	source := CommittedRepository(t)
	store.TestGit(source, []string{"remote", "add", "origin", "https://example.test/project.git"})
	base := store.TestGit(source, []string{"rev-parse", "HEAD"})
	store.TestGit(source, []string{"update-ref", "refs/remotes/origin/trunk", base})
	for _, target := range []*string{
		ctlStr("refs/remotes/origin/trunk"),
		nil,
		ctlStr("refs/remotes/origin/missing"),
		ctlStr("refs/heads/main"),
	} {
		staging := t.TempDir()
		store.TestGit(staging, []string{"init", "-q"})
		if target != nil {
			store.TestGit(source, []string{"symbolic-ref", "refs/remotes/origin/HEAD", *target})
		} else {
			store.TestGit(source, []string{"symbolic-ref", "--delete", "refs/remotes/origin/HEAD"})
		}
		checkout := core.ManagedWorktree{
			Kind:                   core.ManagedCheckoutKindClone,
			SourceProjectDirectory: source,
			SourceRepository:       source,
			WorktreeRoot:           staging,
			Branch:                 "main",
			Target:                 core.ManagedWorktreeTargetLocal{},
			BaseCommit:             &base,
		}
		requireNoError(t, seedCloneFromSource(core.ProcessExecutor{}, &checkout, staging, true, ""))
		output := worktreeOriginHeadSymbolicRef(t, staging)
		if target != nil && *target == "refs/remotes/origin/trunk" {
			if output.Status != 0 {
				t.Fatalf("status = %d", output.Status)
			}
			if got := strings.TrimSpace(string(output.Stdout)); got != "refs/remotes/origin/trunk" {
				t.Fatalf("origin HEAD = %q", got)
			}
		} else if output.Status != 1 {
			t.Fatalf("target=%v: status = %d, want 1", target, output.Status)
		}
	}
	// APFS rejects non-UTF-8 file names with EILSEQ, so this fixture can only
	// be laid down on Unix filesystems that store names as bytes. Linux
	// covers the byte-preserving ref copy this exercises.
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		return
	}
	refsDir := filepath.Join(source, ".git/refs/remotes/origin")
	requireNoError(t, os.WriteFile(filepath.Join(refsDir, "invalid-\xff"), []byte(base+"\n"), 0o666))
	requireNoError(t, os.WriteFile(filepath.Join(refsDir, "HEAD"), []byte("ref: refs/remotes/origin/invalid-\xff\n"), 0o666))
	staging := t.TempDir()
	store.TestGit(staging, []string{"init", "-q"})
	checkout := core.ManagedWorktree{
		Kind:                   core.ManagedCheckoutKindClone,
		SourceProjectDirectory: source,
		SourceRepository:       source,
		WorktreeRoot:           staging,
		Branch:                 "main",
		Target:                 core.ManagedWorktreeTargetLocal{},
		BaseCommit:             &base,
	}
	requireNoError(t, seedCloneFromSource(core.ProcessExecutor{}, &checkout, staging, true, ""))
	if output := worktreeOriginHeadSymbolicRef(t, staging); output.Status != 1 {
		t.Fatalf("status = %d, want 1", output.Status)
	}
}

// windowsGitHost is a Windows host answering the Git questions a direct
// checkout asks, and keeping the notices it is told.
type windowsGitHost struct {
	ctlTestExecutor
	mu      sync.Mutex
	notices []string
	scripts []string
	// profile is the host's USERPROFILE; empty is `C:\Users\Jörg`.
	profile string
}

func newWindowsGitHost() *windowsGitHost {
	workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementWindows}: {Availability: workerstaging.WorkerBinaryAvailabilityRemote{SHA256: strings.Repeat("a", 64)}}}})
	host := &windowsGitHost{}
	host.notice = func(notice string) {
		host.mu.Lock()
		host.notices = append(host.notices, notice)
		host.mu.Unlock()
	}
	host.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
		// Nothing but a Windows command line may reach the host.
		if err := command.RefuseUnsupportedHost(core.SshHostOsWindows); err != nil {
			return core.CommandOutput{}, err
		}
		line := ""
		if len(command.Args) != 0 {
			line = command.Args[len(command.Args)-1]
		}
		script := line
		var request core.WindowsGitRequest
		isGit := strings.Contains(line, `"windows-git"`)
		if isGit {
			fields := strings.Fields(line)
			encoded := strings.Trim(fields[len(fields)-1], `"`)
			var err error
			request, err = core.DecodeWindowsGitRequest(encoded)
			if err != nil {
				return core.CommandOutput{}, err
			}
			script = fmt.Sprintf("validate=%s args=%q env=%v", request.ValidateProject, request.Args, request.Env)
		}

		host.mu.Lock()
		host.scripts = append(host.scripts, script)
		host.mu.Unlock()
		status := 0
		stdout := ""
		switch {
		case line == "echo %PROCESSOR_ARCHITECTURE%":
			return core.CommandOutput{Stdout: []byte("AMD64\r\n")}, nil
		case line == `cmd /d /u /c "set USERPROFILE"`:
			var data []byte
			profile := host.profile
			if profile == "" {
				profile = `C:\Users\Jörg`
			}
			for _, unit := range utf16.Encode([]rune("USERPROFILE=" + profile + "\r\n")) {
				data = binary.LittleEndian.AppendUint16(data, unit)
			}
			return core.CommandOutput{Status: 0, Stdout: data}, nil
		case strings.Contains(line, `/d /u /c "set DIRCMD=& echo mj:directories&`):
			// A listing as `cmd /u` writes it, for the directory the line enters.
			listings := map[string][]string{
				`cd /d "C:\Users\Jörg\dir\."`: {"mj:directories", "repo", "répertoire", "mj:files", "notes.txt"},
				`cd /d "C:\Users\."`:          {"mj:directories", "Jörg", "Jörg.WINBOX", "Public"},
				`cd /d "C:\Users\Jörg\."`:     {"mj:directories", "dir", "Projects", "Proposals"},
			}
			var data []byte
			for directory, entries := range listings {
				if !strings.Contains(line, directory) {
					continue
				}
				for _, entry := range entries {
					for _, unit := range utf16.Encode([]rune(entry + "\r\n")) {
						data = binary.LittleEndian.AppendUint16(data, unit)
					}
				}
			}
			return core.CommandOutput{Status: 0, Stdout: data}, nil
		case strings.Contains(script, `"branch" "--show-current"`):
			stdout = "main\n"
		case strings.Contains(script, `"remote" "get-url"`):
			stdout = "https://github.com/acme/repo.git\n"
		case strings.Contains(script, `"config" "--get" "branch.main.remote"`):
			stdout = "origin\n"
		case strings.Contains(script, `"config" "--get"`):
			status = 1
		case strings.Contains(script, `"remote"`):
			stdout = "origin\n"
		}
		var stderr []byte
		if isGit {
			stderr = []byte(fmt.Sprintf("hel-run-start\n\nhel-run-exit: %d\n", status))
		}
		return core.CommandOutput{Status: status, Stdout: []byte(stdout), Stderr: stderr}, nil
	}
	return host
}

func (h *windowsGitHost) scriptsSnapshot() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.scripts)
}

func windowsWinboxConfig() core.Config {
	config := core.DefaultConfig()
	config.Targets["winbox"] = core.TargetTemplateSshBare{
		SSH: core.SshConnection{
			Host:         "win.test",
			User:         nil,
			IdentityFile: nil,
			ExtraArgs:    nil,
			Os:           core.SshHostOsWindows,
		},
		Permissions:     core.PermissionModeGuardian,
		WorkspacePrefix: ".local/share/hel/workspaces",
	}
	return config
}

// A Windows session has one checkout, the selected one: the notice says what
// that costs, once, and nothing is cloned.
func TestAWindowsSessionRunsInTheSelectedCheckoutAndSaysWhatThatLacksOnce(t *testing.T) {
	config := windowsWinboxConfig()
	session := RawSessionOn("winbox", `C:\Users\dev\repo`)
	controller := worktreeTestsController(config, session)
	host := newWindowsGitHost()
	_, planned, err := controller.planManagedRawWorktree(session.ID, host, core.FixedGithubToken(nil))
	requireNoError(t, err)
	if planned {
		t.Fatal("a Windows session planned a managed checkout")
	}
	// The notice is not an executor notice: registration returns it.
	if len(host.notices) != 0 {
		t.Fatalf("executor notices = %q", host.notices)
	}
	notice, ok := directCheckoutNotice(controller.Config.Targets["winbox"], false)
	if !ok {
		t.Fatal("a Windows target has no direct checkout notice")
	}
	for _, lacking := range []string{"selected checkout", "Git sandbox", "Mjolnir tools", "end of a turn", "Codex Git sandbox enforcement on Windows has not been verified"} {
		if !strings.Contains(notice.English(), lacking) {
			t.Fatalf("%s: %s", lacking, notice)
		}
	}
	// A local target is a Windows session exactly when this controller runs
	// Windows.
	local := core.TargetTemplateLocalBare{}
	if _, ok := directCheckoutNotice(local, false); ok != local.HostOS().IsWindows() {
		t.Fatalf("a local target on %s has a direct checkout notice: %v", runtime.GOOS, ok)
	}
	if local.HostOS().IsWindows() {
		notice, ok := directCheckoutNotice(local, true)
		if !ok || !strings.Contains(notice.English(), "managed clone") || strings.Contains(notice.English(), "runs directly") {
			t.Fatalf("a local Windows clone notice = %q, %v", notice, ok)
		}
	} else if _, ok := directCheckoutNotice(local, true); ok {
		t.Fatal("a local POSIX target has a checkout notice")
	}
	// The project is checked on the host, with Git run
	// through the pinned helper with its environment set.
	scripts := host.scriptsSnapshot()
	if !slices.ContainsFunc(scripts, func(script string) bool { return strings.Contains(script, `validate=C:\Users\dev\repo`) }) {
		t.Fatalf("scripts = %q", scripts)
	}
	if !slices.ContainsFunc(scripts, func(script string) bool { return strings.Contains(script, "GIT_TERMINAL_PROMPT:0") }) {
		t.Fatalf("scripts = %q", scripts)
	}

	// A starting branch or base needs a clone, so a session that carries one
	// is refused, not run in the wrong revision.
	for _, choice := range []struct{ branch, base *string }{{ctlStr("topic"), nil}, {nil, ctlStr("main")}} {
		record := controller.State.Sessions.GetMut(session.ID)
		record.LaunchBranch = choice.branch
		record.LaunchBase = choice.base
		_, _, err := controller.planManagedRawWorktree(session.ID, host, core.FixedGithubToken(nil))
		requireErrorContains(t, err, "`branch` and `base`")
	}
	record := controller.State.Sessions.GetMut(session.ID)
	record.LaunchBranch = nil
	record.LaunchBase = nil

	// An explicit managed clone is refused, naming the issue.
	managed := true
	controller.State.Sessions.GetMut(session.ID).CreateManagedWorktree = &managed
	_, _, err = controller.planManagedRawWorktree(session.ID, host, core.FixedGithubToken(nil))
	requireErrorContains(t, err, "#1791")
}

// A Windows host answers the same questions about a session's own checkout
// through the pinned helper as a POSIX host does through its shell.
func TestAWindowsSessionsOwnCheckoutMayHaveABranchWithNoCommit(t *testing.T) {
	session := RawSessionOn("winbox", `C:\Users\dev\repo`)
	controller := worktreeTestsController(windowsWinboxConfig(), session)
	for _, test := range []struct {
		name     string
		symbolic int
		head     string
		accepted bool
	}{
		{name: "branch with no commit", head: "refs/heads/pages\n", accepted: true},
		{name: "damaged HEAD", symbolic: 1},
		{name: "missing tag", head: "refs/tags/missing\n"},
		{name: "symbolic-ref failure", symbolic: 128},
	} {
		t.Run(test.name, func(t *testing.T) {
			host := newWindowsGitHost()
			answer := host.execute
			host.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
				output, err := answer(command)
				if err != nil {
					return output, err
				}
				reply := func(status int, stdout string) (core.CommandOutput, error) {
					return core.CommandOutput{Status: status, Stdout: []byte(stdout), Stderr: fmt.Appendf(nil, "hel-run-start\n\nhel-run-exit: %d\n", status)}, nil
				}
				scripts := host.scriptsSnapshot()
				switch script := scripts[len(scripts)-1]; {
				case strings.Contains(script, `validate=C:`):
					return reply(128, "")
				case strings.Contains(script, `"rev-parse" "--verify" "--quiet" "HEAD"`):
					return reply(1, "")
				case strings.Contains(script, `"symbolic-ref"`):
					return reply(test.symbolic, test.head)
				}
				return output, nil
			}
			check := func(err error) {
				t.Helper()
				if test.symbolic == 128 {
					if _, ok := core.RefusalOf(err); ok || err == nil {
						t.Errorf("want unclassified failure, got %v", err)
					}
					return
				}
				refusal, ok := core.RefusalOf(err)
				var withoutHead core.ProjectWithoutGitHeadError
				if !ok || refusal.Kind() != core.RefusalKindUnusable || refusal.Words().IsZero() || !errors.As(err, &withoutHead) {
					t.Fatalf("want typed unusable refusal with words and private diagnostic, got %v", err)
				}
				public := refusal.Message()
				if !test.accepted && (!strings.Contains(public, "HEAD") || strings.Contains(public, *session.ProjectDirectory) || test.head != "" && strings.Contains(public, strings.TrimSpace(test.head))) {
					t.Errorf("public refusal = %q", public)
				}
			}
			err := controller.validateExistingProjectDirectory(&session, "winbox", *session.ProjectDirectory, host)
			if (err == nil) != test.accepted {
				t.Fatalf("existing accepted = %t, want %t: %v", err == nil, test.accepted, err)
			}
			if !test.accepted {
				check(err)
			}
			check(controller.ValidateProjectDirectory("winbox", *session.ProjectDirectory, host))
		})
	}
}

// The dashboard asks these two questions before it creates the session. On a
// Windows host both run only Windows commands, and the answer is the direct
// checkout that creation accepts.
func TestAWindowsProjectPreflightOffersOnlyTheDirectCheckout(t *testing.T) {
	controller := worktreeTestsController(windowsWinboxConfig())
	host := newWindowsGitHost()
	directory := `C:\Users\dev\repo`
	// `~` expands to the host's login home, and the result is the project path
	// the rest of the preflight takes.
	expanded, err := controller.ResolveInputPath("winbox", "~/dir/repo", host)
	requireNoError(t, err)
	if want := `C:\Users\Jörg\dir\repo`; expanded != want {
		t.Fatalf("expanded = %q, want %q", expanded, want)
	}
	tilde := "~/dir/repo"
	preflight, err := controller.PreflightNewSession("", "winbox", &tilde, host)
	requireNoError(t, err)
	if preflight.ProjectDirectory == nil || *preflight.ProjectDirectory != `C:\Users\Jörg\dir\repo` {
		t.Fatalf("project directory = %v", preflight.ProjectDirectory)
	}
	// Completion lists the expanded directory on the host and answers in the
	// shape the user typed: `~` with `/` after it.
	completion, err := controller.CompletePath(core.CompletionHostTarget{ID: "winbox"}, "~/dir/", core.CompletionKindDirectories, host)
	requireNoError(t, err)
	if want := []string{"~/dir/repo/", "~/dir/répertoire/"}; !slices.Equal(completion.Candidates, want) {
		t.Fatalf("candidates = %q, want %q", completion.Candidates, want)
	}
	if completion.Insert == nil || *completion.Insert != "~/dir/r" {
		t.Fatalf("insert = %v", completion.Insert)
	}
	completion, err = controller.CompletePath(core.CompletionHostTarget{ID: "winbox"}, "~/dir/N", core.CompletionKindAny, host)
	requireNoError(t, err)
	if want := []string{"~/dir/notes.txt"}; !slices.Equal(completion.Candidates, want) {
		t.Fatalf("candidates = %q, want %q", completion.Candidates, want)
	}
	// A bare `~` lists the profile's parent. A sibling profile whose name
	// starts the same way (`Jörg.WINBOX`) is not below home and is left out.
	completion, err = controller.CompletePath(core.CompletionHostTarget{ID: "winbox"}, "~", core.CompletionKindDirectories, host)
	requireNoError(t, err)
	if want := []string{"~/"}; !slices.Equal(completion.Candidates, want) {
		t.Fatalf("candidates = %q, want %q", completion.Candidates, want)
	}
	// A drive path keeps the separators and the directory the user typed.
	completion, err = controller.CompletePath(core.CompletionHostTarget{ID: "winbox"}, `C:\Users\Jörg\dir\R`, core.CompletionKindDirectories, host)
	requireNoError(t, err)
	if want := []string{`C:\Users\Jörg\dir\repo\`, `C:\Users\Jörg\dir\répertoire\`}; !slices.Equal(completion.Candidates, want) {
		t.Fatalf("candidates = %q, want %q", completion.Candidates, want)
	}
	// `~\` is the Windows spelling of `~/`, whatever this controller is, and
	// the shared prefix extends the text as the host compares names.
	expanded, err = controller.ResolveInputPath("winbox", `~\dir\repo`, host)
	requireNoError(t, err)
	if want := `C:\Users\Jörg\dir\repo`; expanded != want {
		t.Fatalf("expanded = %q, want %q", expanded, want)
	}
	backslashed := `~\dir\repo`
	preflight, err = controller.PreflightNewSession("", "winbox", &backslashed, host)
	requireNoError(t, err)
	if preflight.ProjectDirectory == nil || *preflight.ProjectDirectory != `C:\Users\Jörg\dir\repo` {
		t.Fatalf("project directory = %v", preflight.ProjectDirectory)
	}
	completion, err = controller.CompletePath(core.CompletionHostTarget{ID: "winbox"}, `~\dir\`, core.CompletionKindDirectories, host)
	requireNoError(t, err)
	if want := []string{"~/dir/repo/", "~/dir/répertoire/"}; !slices.Equal(completion.Candidates, want) {
		t.Fatalf("candidates = %q, want %q", completion.Candidates, want)
	}
	completion, err = controller.CompletePath(core.CompletionHostTarget{ID: "winbox"}, `~\p`, core.CompletionKindDirectories, host)
	requireNoError(t, err)
	if want := []string{"~/Projects/", "~/Proposals/"}; !slices.Equal(completion.Candidates, want) {
		t.Fatalf("candidates = %q, want %q", completion.Candidates, want)
	}
	if completion.Insert == nil || *completion.Insert != "~/Pro" {
		t.Fatalf("insert = %v", completion.Insert)
	}
	host.mu.Lock()
	host.scripts = nil
	host.mu.Unlock()
	options, err := controller.ManagedWorktreeOptions("winbox", directory, host)
	requireNoError(t, err)
	if options.Available || options.DefaultCreate {
		t.Fatalf("options = %+v", options)
	}

	preflight, err = controller.PreflightNewSession("", "winbox", &directory, host)
	requireNoError(t, err)
	if preflight.ManagedWorktree != options {
		t.Fatalf("managed worktree = %+v, want %+v", preflight.ManagedWorktree, options)
	}
	if preflight.ProjectDirectory == nil || *preflight.ProjectDirectory != directory {
		t.Fatalf("project directory = %v", preflight.ProjectDirectory)
	}
	// The project was checked on the host, and nothing else ran there.
	scripts := host.scriptsSnapshot()
	if !slices.ContainsFunc(scripts, func(script string) bool {
		return strings.Contains(script, `validate=C:\Users\dev\repo`)
	}) {
		t.Fatalf("scripts = %q", scripts)
	}
	if len(host.notices) != 0 {
		t.Fatalf("executor notices = %q", host.notices)
	}

	// What the dashboard submits for these options creates a session.
	session := RawSessionOn("winbox", `C:\Users\dev\repo`)
	create := options.Available && options.DefaultCreate
	session.CreateManagedWorktree = &create
	controller = worktreeTestsController(controller.Config, session)
	_, planned, err := controller.planManagedRawWorktree(session.ID, host, core.FixedGithubToken(nil))
	requireNoError(t, err)
	if planned {
		t.Fatal("a Windows session planned a managed checkout")
	}
}

// A Windows SSH host has no POSIX shell, so both readings of a checkout go
// through a worker binary; the fake host refuses anything else. It must be the
// session's own: after a daemon upgrade the host has no copy of the new build
// while the old worker keeps running.
func TestAWindowsSSHCheckoutIsReadThroughTheSessionsOwnWorker(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	const id = "0123456789abcdef0123456789abcdef"
	session := RawSessionOn("winbox", `C:\Users\dev\repo`)
	session.State = core.SessionStateRunning
	workerID := id
	session.Target = core.TargetLocatorSshBare{Host: "win.test", Workspace: `C:\Users\dev\repo`, WorkerID: &workerID}
	config := ResumeCompatibilityConfig()
	config.Profiles[session.LastProfile] = core.NewHarnessProfile(session.HarnessKind, "/profile")
	config.Targets["winbox"] = windowsWinboxConfig().Targets["winbox"]
	controller := worktreeTestsController(config, session)

	host := newWindowsGitHost()
	// The upgraded daemon has no pinned build for this host.
	workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{}})
	installed := true
	answer := host.execute
	host.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
		if line := command.Args[len(command.Args)-1]; !strings.Contains(line, `\workers\`+id+`\hel.exe" "worker" "--hel-run" "windows-git"`) {
			t.Errorf("not the session's worker: %s", line)
		}
		if !installed {
			return core.CommandOutput{Status: 1, Stdout: []byte("hel-run-missing\r\n")}, nil
		}
		output, err := answer(command)
		if err != nil {
			return output, err
		}
		scripts := host.scriptsSnapshot()
		script := scripts[len(scripts)-1]
		if !strings.Contains(script, "LC_ALL:C") {
			t.Errorf("checkout probe needs C locale diagnostics: %s", script)
		}
		switch {
		case strings.Contains(script, `"symbolic-ref" "--quiet" "HEAD"`):
			output.Stdout = []byte("refs/heads/main\n")
		case strings.Contains(script, `"status"`):
			output.Stdout = []byte("## main...origin/main [behind 3]\x00 M a.txt\x00")
		case strings.Contains(script, `"--numstat"`):
			output.Stdout = []byte("2\t1\ta.txt\x00")
		}
		return output, nil
	}
	working, _, err := controller.SessionWorkingContext(id, host)
	requireNoError(t, err)
	if working.Branch != "main" {
		t.Errorf("branch = %q", working.Branch)
	}
	if trips := len(host.scriptsSnapshot()); trips != 1 {
		t.Errorf("the working context took %d trips, want 1", trips)
	}
	status, _, err := controller.SessionGitStatus(id, host)
	requireNoError(t, err)
	added, removed := status.Totals()
	if got := status.RowText(); got != "⎇ main ↓3 ±1" || added != 2 || removed != 1 {
		t.Errorf("row = %q, +%d-%d", got, added, removed)
	}
	if trips := len(host.scriptsSnapshot()) - 1; trips != 2 {
		t.Errorf("the git status took %d trips, want 2", trips)
	}

	status, _, err = controller.SessionGitStatus(id, &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		line := command.Args[len(command.Args)-1]
		if strings.Contains(line, `"windows-git"`) {
			return core.CommandOutput{Status: 128, Stderr: []byte("hel-run-start\nfatal: failed\nhel-run-exit: 128\n")}, nil
		}
		t.Fatalf("unexpected command %s", line)
		return core.CommandOutput{}, nil
	}})
	requireNoError(t, err)
	if status.Problem != core.GitStatusUnreadable || status.Branch != "" {
		t.Errorf("status = %+v", status)
	}

	// A host still being set up has no worker to ask, which is not an answer
	// from git.
	installed = false
	if status, _, err := controller.SessionGitStatus(id, host); err == nil || !strings.Contains(err.Error(), "may not be installed yet") {
		t.Errorf("status = %#v, error = %v", status, err)
	}
}

func TestManagedCloneResolvesCredentialsOnlyForGithubHTTPS(t *testing.T) {
	if !checkpointTestsInChild(t, "MJ_TEST_MANAGED_CLONE_CREDENTIALS", func(test *targets.IsolatedTest, root string) { test.IsolatedStore(root) }) {
		return
	}
	installIsolatedWriter(t)
	const https = "https://github.com/owner/repo.git"
	const ssh = "git@github.com:owner/repo.git"
	for _, tc := range []struct {
		name, origin string
		broken       bool
		wantLookups  int
	}{
		{"no origin", "", true, 0},
		{"other host", "https://git.example.test/repo.git", true, 0},
		{"GitHub HTTPS", https, false, 1},
		{"GitHub SSH retry", ssh, false, 1},
		{"broken credentials", https, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := core.DefaultConfig()
			config.Targets["box"] = core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "box.test", Os: core.SshHostOsPosix}, Permissions: core.PermissionModeGuardian}
			session := RawSessionOn("box", "/repo")
			session.Target = core.TargetLocatorSshHostBare{Host: "box.test", DataRoot: "/data"}
			settings := core.TargetRuntimeSettingsFromTemplate(config.Targets["box"])
			settings.Kind = core.LocatorKindName(session.Target)
			session.TargetRuntime = &settings
			enabled := true
			session.CreateManagedWorktree = &enabled
			requireNoError(t, store.SaveSession(&session))
			controller := worktreeTestsController(config, session)
			token := "test-session-token"
			lookups := 0
			source := core.GithubTokenSource(func() (*string, error) {
				lookups++
				if tc.broken {
					return nil, fmt.Errorf("unreadable token file")
				}
				return &token, nil
			}).Once()
			var authenticated []string
			host := &ctlTestExecutor{execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
				if _, ok := cmd.SensitiveEnv("GH_TOKEN"); ok || strings.Contains(fmt.Sprint(cmd.Args, cmd.Env), token) {
					t.Errorf("%s leaked token", cmd.Purpose)
				}
				if input, ok := cmd.SensitiveStdin(); ok {
					if !strings.Contains(string(input), token) {
						t.Errorf("%s missing token", cmd.Purpose)
					}
					authenticated = append(authenticated, cmd.Purpose)
				}
				var stdout string
				switch cmd.Purpose {
				case "check retained project directory":
				case inspectRawProjectOverSSHPurpose:
					return core.CommandOutput{Stdout: targets.SSHPodmanProbeFixture([]targets.ProbeFixture{
						{Name: "toplevel", Stdout: "/repo"}, {Name: "prefix"}, {Name: "git_dir", Stdout: "/repo/.git"}, {Name: "common_git_dir", Stdout: "/repo/.git"}, {Name: "branch", Stdout: "refs/heads/main"}, {Name: "upstream"},
					})}, nil
				case "inspect origin remote":
					if tc.origin == "" {
						return core.CommandOutput{Status: 2}, nil
					}
					stdout = tc.origin
				case "fetch origin":
					if tc.origin == ssh {
						if lookups != 0 {
							t.Error("credentials resolved before SSH failed")
						}
						return core.CommandOutput{Status: 128}, nil
					}
				case "inspect HTTPS retry remote":
					stdout = https
				case "fetch origin over HTTPS":
				case "read origin fetch refspecs":
					stdout = "remote.origin.fetch\n+refs/heads/*:refs/remotes/origin/*\x00"
				case "read cached origin branches":
					stdout = "refs/remotes/origin/main\x00\x00commit\x00abc123"
				case "resolve remote default branch":
					stdout = "ref: refs/heads/main\tHEAD\n"
				case "resolve source checkout branch":
					stdout = "refs/heads/main"
				case "check managed worktree path":
					return core.CommandOutput{Status: 1}, nil
				case "resolve selected branch tip":
					stdout = "abc123"
				default:
					return core.CommandOutput{}, fmt.Errorf("unexpected command %q", cmd.Purpose)
				}
				return core.CommandOutput{Stdout: []byte(stdout)}, nil
			}}
			_, planned, err := controller.planManagedRawWorktree(session.ID, host, source)
			if lookups != tc.wantLookups {
				t.Errorf("got %d lookups, want %d", lookups, tc.wantLookups)
			}
			if tc.broken && tc.origin == https {
				if err == nil || !strings.Contains(err.Error(), "resolve GitHub credentials for session") {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			requireNoError(t, err)
			if !planned {
				t.Fatal("managed checkout not planned")
			}
			var want []string
			switch tc.origin {
			case https:
				want = []string{"fetch origin", "resolve remote default branch"}
			case ssh:
				want = []string{"fetch origin over HTTPS"}
			}
			if !slices.Equal(authenticated, want) {
				t.Errorf("commands with sensitive stdin = %q, want %q", authenticated, want)
			}
		})
	}
}

func TestRemoteSnapshotWithoutSourceMatchesNoCheckoutClone(t *testing.T) {
	for _, name := range []string{
		"custom", "unborn", "dangling", "shallow",
		"hidden HEAD", "hidden HEAD matching", "hidden branch",
		"detached matching", "detached unmatched",
		"moving unreachable", "moving retained", "moving symbolic",
		"HEAD appears", "HEAD disappears",
		"sha256 explicit", "sha256 omitted", "sha256 empty omitted",
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			source := filepath.Join(root, "origin")
			format := "sha1"
			if strings.HasPrefix(name, "sha256") {
				format = "sha256"
			}
			store.TestGit(root, []string{"init", "--initial-branch=custom", "--object-format=" + format, source})
			git := func(args ...string) { store.TestGit(source, args) }
			commit := func() {
				git("-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "--allow-empty", "-m", "base")
			}
			if name != "unborn" && name != "sha256 empty omitted" {
				commit()
			}
			var beforeFetch []string
			switch name {
			case "moving unreachable", "moving retained", "moving symbolic":
				if name != "moving symbolic" {
					git("switch", "--detach")
				}
				if name == "moving unreachable" {
					commit()
				}
				// An unrelated root reachable only through HEAD after the move.
				nextHead := strings.TrimSpace(store.TestGit(source, []string{"-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit-tree", "HEAD^{tree}", "-m", "new root"}))
				beforeFetch = []string{"update-ref", "--no-deref", "HEAD", nextHead}
			case "HEAD appears":
				git("config", "uploadpack.hideRefs", "HEAD")
				beforeFetch = []string{"config", "--unset", "uploadpack.hideRefs"}
			case "HEAD disappears":
				beforeFetch = []string{"config", "uploadpack.hideRefs", "HEAD"}
			case "shallow":
				commit()
				shallowDir := filepath.Join(root, "shallow")
				store.TestGit(root, []string{"clone", "--depth=1", "--no-local", source, shallowDir})
				source = shallowDir
			case "dangling":
				git("symbolic-ref", "HEAD", "refs/heads/missing")
			case "hidden HEAD", "hidden HEAD matching":
				if name == "hidden HEAD matching" {
					t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(root, "gitconfig"))
					git("config", "--global", "init.defaultBranch", "custom")
				}
				git("config", "uploadpack.hideRefs", "HEAD")
			case "hidden branch":
				git("config", "uploadpack.hideRefs", "refs/heads/custom")
			case "detached matching", "detached unmatched":
				git("switch", "--detach")
				if name == "detached unmatched" {
					commit()
				}
			case "sha256 omitted", "sha256 empty omitted":
				format = ""
			}

			// Exercise upload-pack's advertised refs even with a local fixture.
			origin := "file:///" + strings.TrimPrefix(filepath.ToSlash(source), "/")
			reference := filepath.Join(root, "reference")

			checkout := core.ManagedWorktree{
				Kind:             core.ManagedCheckoutKindClone,
				Target:           core.ManagedWorktreeTargetLocal{},
				SourceRepository: filepath.Join(root, "missing"),
				WorktreeRoot:     filepath.Join(root, "managed"),
			}
			changed := false
			executor := &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
				if beforeFetch != nil && !changed && command.Purpose == "fetch managed clone history from origin" {
					git(beforeFetch...)
					changed = true
				}
				return core.ProcessExecutor{}.Execute(command)
			}}
			_, err := createManagedCloneWithSnapshot(executor, &checkout, cloneSeedModeRemoteSnapshot{objectFormat: format, originURL: &origin}, nil)
			if beforeFetch != nil && !changed {
				t.Fatalf("origin HEAD never changed before fetch (clone error: %v)", err)
			}
			store.TestGit(root, []string{"clone", "--no-checkout", origin, reference})
			requireNoError(t, err)

			state := func(dir string) string {
				config := strings.Split(store.TestGit(dir, []string{"config", "--local", "--get-regexp", `^(branch\.|remote\.origin\.fetch$)`}), "\n")
				slices.Sort(config)
				shallow, err := os.ReadFile(filepath.Join(dir, ".git", "shallow"))
				if err != nil && !os.IsNotExist(err) {
					t.Fatalf("read shallow file: %v", err)
				}
				return strings.Join([]string{
					strings.TrimSpace(string(tbReadFile(t, filepath.Join(dir, ".git", "HEAD")))),
					store.TestGit(dir, []string{"rev-parse", "--show-object-format"}),
					store.TestGit(dir, []string{"for-each-ref", "--format=%(refname) %(objectname) %(symref) %(upstream)"}),
					strings.Join(config, "\n"),
					string(shallow),
				}, "\n")
			}
			if got, want := state(checkout.WorktreeRoot), state(reference); got != want {
				t.Errorf("managed clone:\n%s\ngit clone --no-checkout:\n%s", got, want)
			}
		})
	}
}

// Windows does not keep one spelling of a profile: USERPROFILE may say
// `JÖRG` where the directory lists `Jörg`. A bare `~` still answers `~/`, and
// the sibling `Jörg.WINBOX` is still not below home.
func TestAWindowsHomeFoldsWhateverTheCaseOfItsProfile(t *testing.T) {
	config := windowsWinboxConfig()
	target := config.Targets["winbox"].(core.TargetTemplateSshBare)
	// A resolved home is cached per host, so this case names its own.
	target.SSH.Host = "win-upper.test"
	config.Targets["winbox"] = target
	controller := worktreeTestsController(config)
	host := newWindowsGitHost()
	host.profile = `C:\Users\JÖRG`

	completion, err := controller.CompletePath(core.CompletionHostTarget{ID: "winbox"}, "~", core.CompletionKindDirectories, host)
	requireNoError(t, err)
	if want := []string{"~/"}; !slices.Equal(completion.Candidates, want) {
		t.Fatalf("candidates = %q, want %q", completion.Candidates, want)
	}
}
