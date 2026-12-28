// Port of the tests in mj-targets/src/targets/windows_worker.rs.

package targets

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

const windowsWorkerSession = "0123456789abcdef"

func windowsLocator() *core.TargetsTargetLocator {
	return &core.TargetsTargetLocator{
		Kind: core.TargetsTargetLocatorSshBare,
		SSH: &core.SshTarget{
			Destination: "dev@win.test",
			SSHArgs:     []string{"-p", "2222"},
			Os:          core.SshHostOsWindows,
		},
		Workspace: `.local\share\hel\workspaces\` + windowsWorkerSession,
	}
}

func remoteLine(command *core.CommandSpec) string {
	return command.Args[len(command.Args)-1]
}

func TestAWindowsWorkerIsStartedControlledAndReachedByRunningHelExeDirectly(t *testing.T) {
	locator := windowsLocator()
	root, err := core.WorkerRoot(locator, windowsWorkerSession)
	if err != nil {
		t.Fatal(err)
	}
	if want := `.local\share\hel\workers\` + windowsWorkerSession; root != want {
		t.Fatalf("root = %q, want %q", root, want)
	}
	control := func(script ControlScript) core.CommandSpec {
		return script.IntoLocatorCommand(core.SshTrafficClassControl, locator, "control").UnstagedCommand()
	}
	for _, check := range []struct {
		script     ControlScript
		subcommand string
	}{
		{WorkerDaemonLivenessScript(root), `"liveness" "--root"`},
		{WorkerDaemonHolderScript(root), `"holder" "--root"`},
		{StopWorkerDaemonScript(root), `"stop" "--root"`},
	} {
		command := control(check.script)
		if !strings.Contains(remoteLine(&command), `"worker" `+check.subcommand+` ".local`) {
			t.Fatal(remoteLine(&command))
		}
		if err := command.RefuseUnsupportedHost(core.SshHostOsWindows); err != nil {
			t.Fatal(err)
		}
	}
	kill := control(KillWorkerDaemonScript(root))
	if !strings.Contains(remoteLine(&kill), `"worker" "stop" "--kill" "--root"`) {
		t.Fatal(remoteLine(&kill))
	}
	if err := kill.RefuseUnsupportedHost(core.SshHostOsWindows); err != nil {
		t.Fatal(err)
	}

	// Both relay lanes run the same proxy, on their own SSH connection.
	reconnect, err := ReconnectPlan(locator, windowsWorkerSession)
	if err != nil {
		t.Fatal(err)
	}
	controlLane := reconnect.Commands[0]
	bulkLane, err := BulkRelayCommand(locator, windowsWorkerSession)
	if err != nil {
		t.Fatal(err)
	}
	if remoteLine(&controlLane) != remoteLine(&bulkLane) {
		t.Fatalf("%q != %q", remoteLine(&controlLane), remoteLine(&bulkLane))
	}
	if !strings.Contains(remoteLine(&bulkLane), `"worker" "proxy" "--root"`) {
		t.Fatal(remoteLine(&bulkLane))
	}
	if controlLane.SSHSession.Class != core.SshTrafficClassControl || bulkLane.SSHSession.Class != core.SshTrafficClassBulk {
		t.Fatalf("%v %v", controlLane.SSHSession.Class, bulkLane.SSHSession.Class)
	}

}

type stoppedWindowsWorker struct {
	locator *core.TargetsTargetLocator
	root    string
}

func (s stoppedWindowsWorker) SessionID() string                  { return windowsWorkerSession }
func (s stoppedWindowsWorker) Target() *core.TargetsTargetLocator { return s.locator }
func (s stoppedWindowsWorker) Root() string                       { return s.root }

// OpenSSH may start the shell outside the profile directory, so every direct
// command with a profile-relative path changes into it first, and the
// PowerShell scripts anchor the same directory.
func TestDirectCommandsWithProfileRelativePathsChangeIntoTheProfileDirectory(t *testing.T) {
	ssh := windowsLocator().SSH
	root := `.local\share\hel\workers\` + windowsWorkerSession
	home := `cd /d "%USERPROFILE%" && `
	for _, command := range []core.CommandSpec{
		WindowsWorkerControlCommand(ssh, root, "liveness", false),
		WindowsWorkerProxyCommand(core.SshTrafficClassBulk, ssh, root),
	} {
		if !strings.HasPrefix(remoteLine(&command), home) {
			t.Fatal(remoteLine(&command))
		}
	}
	// The `cd` counts against `cmd.exe`'s limit like the rest of the line.
	long := strings.Repeat("x", 8190-len(home))
	if line, err := core.WindowsDirectCommandLineInHome([]string{long}); err == nil {
		t.Fatalf("%q", line)
	}
	fits := strings.Repeat("x", 8100)
	line, err := core.WindowsDirectCommandLineInHome([]string{fits})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(line, home) {
		t.Fatal(line)
	}
}

func TestAWindowsTargetHasNoManagedCloneAndKeepsWindowsProjectPaths(t *testing.T) {
	template := func(os core.SshHostOs) *core.TargetsTargetTemplate {
		return &core.TargetsTargetTemplate{
			Kind:            core.TargetsTargetTemplateSshBare,
			SSH:             &core.SshTarget{Destination: "dev@win.test", SSHArgs: nil, Os: os},
			WorkspacePrefix: ".local/share/hel/workspaces",
		}
	}
	windows := template(core.SshHostOsWindows)
	url := "https://github.com/example/app.git"
	bundle := core.ProjectBundleSpec{
		Primary: "app",
		Repositories: []core.RepositorySpec{{
			URL:         &url,
			Destination: "app",
		}},
	}
	_, err := ProvisionPlan(windows, windowsWorkerSession, "mj-test", &bundle, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "#1791") {
		t.Fatalf("a managed clone is refused: %v", err)
	}
	plan, err := ProvisionBareProjectPlan(windows, windowsWorkerSession, `C:\Users\dev\repo`)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Commands) != 0 {
		t.Fatalf("%v", plan.Commands)
	}
	for _, check := range []struct {
		template *core.TargetsTargetTemplate
		project  string
	}{
		{windows, "/home/dev/repo"},
		{windows, `C:\Users\dev\..\other`},
		{template(core.SshHostOsPosix), `C:\Users\dev\repo`},
	} {
		if _, err := ProvisionBareProjectPlan(check.template, windowsWorkerSession, check.project); err == nil {
			t.Fatalf("%q was accepted", check.project)
		}
	}
	workspace, err := core.WorkspaceFor(windows, windowsWorkerSession)
	if err != nil {
		t.Fatal(err)
	}
	if want := `.local\share\hel\workspaces\` + windowsWorkerSession; workspace != want {
		t.Fatalf("%q != %q", workspace, want)
	}
}

func TestWindowsWorkerSubcommandUsesTheExplicitExecutable(t *testing.T) {
	locator := windowsLocator()
	command := WindowsWorkerSubcommand(core.SshTrafficClassControl, locator.SSH, `.local/share/hel/pins/a.exe`, []string{"windows-store", "--operation", "remove-pin", "--root", `.local\share\hel\pins\a.exe`})
	if err := command.RefuseUnsupportedHost(core.SshHostOsWindows); err != nil {
		t.Fatal(err)
	}
	line := remoteLine(&command)
	if !strings.Contains(line, `".local\share\hel\pins\a.exe" "worker" "windows-store"`) || !strings.Contains(line, `"remove-pin"`) {
		t.Fatal(line)
	}
}

type windowsFallbackFixture struct {
	stages, fallbacks int
	fallbackErr       error
}

func (f *windowsFallbackFixture) StageControlWorker(core.CommandExecutor, *core.TargetsTargetLocator, string, string) error {
	f.stages++
	return fmt.Errorf("unexpected stage")
}
func (f *windowsFallbackFixture) ResolveWindowsControlFailure(_ core.CommandExecutor, _ *core.TargetsTargetLocator, _, _ string, _ core.CommandOutput, _ error) (core.CommandOutput, error) {
	f.fallbacks++
	return core.CommandOutput{}, f.fallbackErr
}
func TestWindowsControlPlanUsesFallbackWithoutInstalling(t *testing.T) {
	locator := windowsLocator()
	root := `.local\share\hel\workers\test`
	command := StopWorkerDaemonScript(root).IntoLocatorCommand(core.SshTrafficClassControl, locator, "stop")
	plan, err := NewWorkerControlPlan("stop", []ControlCommand{command}, locator, "test")
	if err != nil {
		t.Fatal(err)
	}
	executor := &testExecutor{execute: func(*core.CommandSpec) (core.CommandOutput, error) { return core.CommandOutput{Status: 1}, nil }}
	f := &windowsFallbackFixture{}
	working := &testExecutor{execute: func(*core.CommandSpec) (core.CommandOutput, error) { return core.CommandOutput{}, nil }}
	if _, err := plan.Execute(working, f); err != nil || f.fallbacks != 0 || f.stages != 0 {
		t.Fatalf("working old control staged or fell back: %+v %v", f, err)
	}
	if _, err := plan.Execute(executor, f); err != nil || f.fallbacks != 1 || f.stages != 0 {
		t.Fatalf("fallback=%d stages=%d err=%v", f.fallbacks, f.stages, err)
	}
	f.fallbackErr = fmt.Errorf("access denied")
	if _, err := plan.Execute(executor, f); err == nil || !strings.Contains(err.Error(), "access denied") || f.stages != 0 {
		t.Fatalf("fallback=%d stages=%d err=%v", f.fallbacks, f.stages, err)
	}
}

func TestUnavailableWorkerExitRecordDoesNotReadLocalFiles(t *testing.T) {
	reader := WorkerExitRecordRead{}
	if _, err := reader.Read(core.ProcessExecutor{}); err == nil {
		t.Fatal("empty reader must report unavailable")
	}
}

func (*windowsFallbackFixture) CheckLocalWindowsOwner(string) error {
	return fmt.Errorf("unexpected local ownership check")
}
func (*windowsFallbackFixture) StopLocalWindowsOwner(string) error {
	return fmt.Errorf("unexpected local owner stop")
}

func TestLocalWindowsControlPreservesFailure(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "hel.exe"), []byte("worker"), 0600); err != nil {
		t.Fatal(err)
	}
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
	for _, tc := range []struct {
		name   string
		output core.CommandOutput
		err    error
	}{
		{"denied", core.CommandOutput{Status: 1, Stderr: []byte("access denied")}, nil},
		{"cancelled", core.CommandOutput{Stderr: []byte("cancel detail")}, core.ErrOperationCancelled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			execute := &testExecutor{execute: func(*core.CommandSpec) (core.CommandOutput, error) { return tc.output, tc.err }}
			command := ControlCommand{command: core.NewCommandSpec("worker", nil).WithPurpose("local control"), localWorker: &localWorkerControl{root: root}}
			assert := func(err error) {
				t.Helper()
				if err == nil {
					t.Fatal("expected error")
				}
				if tc.err != nil && (!errors.Is(err, tc.err) || !strings.Contains(err.Error(), "cancel detail")) {
					t.Fatalf("lost cancellation or stderr: %v", err)
				}
				if tc.err == nil && !strings.Contains(err.Error(), "access denied") {
					t.Fatalf("lost stderr: %v", err)
				}
			}
			_, err := RunControl(execute, &windowsFallbackFixture{}, locator, "session", command)
			assert(err)
			plan, err := NewWorkerControlPlan("local control", []ControlCommand{command}, locator, "session")
			if err != nil {
				t.Fatal(err)
			}
			_, err = plan.Execute(execute, &windowsFallbackFixture{})
			assert(err)
		})
	}
}

func TestLocalWindowsDestroyCancellationKeepsFiles(t *testing.T) {
	for _, failure := range []error{core.ErrOperationCancelled, context.DeadlineExceeded} {
		t.Run(failure.Error(), func(t *testing.T) {
			root := t.TempDir()
			binary := filepath.Join(root, "hel.exe")
			if err := os.WriteFile(binary, []byte("worker"), 0600); err != nil {
				t.Fatal(err)
			}
			executor := &testExecutor{execute: func(*core.CommandSpec) (core.CommandOutput, error) { return core.CommandOutput{}, failure }}
			cleanup := localWindowsCleanup{root: root, stop: localStopKill, remove: []string{root}, purpose: "destroy"}
			_, err := cleanup.run(context.Background(), executor, &windowsFallbackFixture{})
			if !errors.Is(err, failure) {
				t.Fatalf("cancellation: %v", err)
			}
			if _, err := os.Stat(binary); err != nil {
				t.Fatalf("destroy removed files: %v", err)
			}
		})
	}
}

func TestLocalWindowsStoppedProofCancellationKeepsRootAndProfile(t *testing.T) {
	root, profile := t.TempDir(), t.TempDir()
	for _, path := range []string{root, profile} {
		if err := os.WriteFile(filepath.Join(path, "keep"), []byte("data"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	executor := &testExecutor{cancelled: func() bool { return true }}
	cleanup := localWindowsCleanup{root: root, stop: localStopNone, remove: []string{root, profile}, purpose: "destroy"}
	plan := localWindowsCleanupPlan("remove a stopped worker", &cleanup)
	if _, err := plan.Execute(executor, &windowsFallbackFixture{}); !errors.Is(err, core.ErrOperationCancelled) {
		t.Fatalf("cancellation: %v", err)
	}
	for _, path := range []string{root, profile} {
		if _, err := os.Stat(filepath.Join(path, "keep")); err != nil {
			t.Fatalf("cancelled cleanup removed %s: %v", path, err)
		}
	}
}

func TestLocalWindowsStoppedCleanupChecksCancellationBetweenRoots(t *testing.T) {
	root, profile := t.TempDir(), t.TempDir()
	for _, path := range []string{root, profile} {
		if err := os.WriteFile(filepath.Join(path, "keep"), []byte("data"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	executor := &testExecutor{cancelled: func() bool {
		_, err := os.Stat(root)
		return os.IsNotExist(err)
	}}
	cleanup := localWindowsCleanup{root: root, stop: localStopNone, remove: []string{root, profile}, purpose: "destroy"}
	plan := localWindowsCleanupPlan("remove a stopped worker", &cleanup)
	if _, err := plan.Execute(executor, &windowsFallbackFixture{}); !errors.Is(err, core.ErrOperationCancelled) {
		t.Fatalf("cancellation: %v", err)
	}
	if _, err := os.Stat(filepath.Join(profile, "keep")); err != nil {
		t.Fatalf("cancelled cleanup removed profile: %v", err)
	}
}

func TestLocalWindowsDestroyUnexpectedStopFailureKeepsFiles(t *testing.T) {
	for _, tc := range []struct {
		name   string
		output core.CommandOutput
		err    error
	}{
		{"executor failure", core.CommandOutput{}, errors.New("executor failed")},
		{"unrelated path failure", core.CommandOutput{}, &os.PathError{Op: "open", Path: "unrelated", Err: os.ErrPermission}},
		{"worker failed", core.CommandOutput{Status: 1, Stderr: []byte("worker stop failed")}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			binary := filepath.Join(root, "hel.exe")
			if err := os.WriteFile(binary, []byte("worker"), 0600); err != nil {
				t.Fatal(err)
			}
			executor := &testExecutor{execute: func(*core.CommandSpec) (core.CommandOutput, error) { return tc.output, tc.err }}
			cleanup := localWindowsCleanup{root: root, stop: localStopKill, remove: []string{root}, purpose: "destroy"}
			_, err := cleanup.run(context.Background(), executor, &windowsFallbackFixture{})
			if err == nil {
				t.Fatal("unexpectedly succeeded")
			}
			if tc.err != nil && !errors.Is(err, tc.err) {
				t.Fatalf("lost executor error: %v", err)
			}
			if _, err := os.Stat(binary); err != nil {
				t.Fatalf("destroy removed files: %v", err)
			}
		})
	}
}

type localDrainFixture struct {
	windowsFallbackFixture
	stops   int
	stopErr error
	onStop  func()
}

func (*localDrainFixture) CheckLocalWindowsOwner(string) error { return nil }
func (s *localDrainFixture) StopLocalWindowsOwner(string) error {
	s.stops++
	if s.onStop != nil {
		s.onStop()
	}
	return s.stopErr
}

func TestLocalWindowsDestroyDrainsRecordedJobBeforeRemoval(t *testing.T) {
	for _, state := range []string{"missing", "running-control", "non-regular"} {
		t.Run(state, func(t *testing.T) {
			root := t.TempDir()
			binary := filepath.Join(root, "hel.exe")
			switch state {
			case "running-control":
				if err := os.WriteFile(binary, []byte("worker"), 0600); err != nil {
					t.Fatal(err)
				}
			case "non-regular":
				if err := os.Mkdir(binary, 0700); err != nil {
					t.Fatal(err)
				}
			}
			fixture := &localDrainFixture{stopErr: errors.New("drain failed")}
			executor := &testExecutor{execute: func(*core.CommandSpec) (core.CommandOutput, error) { return core.CommandOutput{}, nil }}
			cleanup := localWindowsCleanup{root: root, stop: localStopKill, remove: []string{root}, purpose: "destroy"}
			_, err := cleanup.run(context.Background(), executor, fixture)
			if fixture.stops != 1 || !errors.Is(err, fixture.stopErr) {
				t.Fatalf("stops=%d error=%v", fixture.stops, err)
			}
			if _, err := os.Stat(root); err != nil {
				t.Fatalf("destroy removed root after failed drain: %v", err)
			}
		})
	}
}

// linkTo makes path a link to the directory target: a junction on Windows,
// which needs no privilege, and a symlink elsewhere.
func linkTo(t *testing.T, target, path string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		if output, err := exec.Command("cmd", "/c", "mklink", "/J", path, target).CombinedOutput(); err != nil {
			t.Fatalf("make a junction: %v: %s", err, output)
		}
	} else if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
}

// writeWorkerTree fills root with a worker binary, a read-only file, dirs
// directories of many files and links to an attached checkout beside it, and
// returns how many entries are below root.
func writeWorkerTree(t *testing.T, root, checkout string, dirs int) int {
	t.Helper()
	if err := os.MkdirAll(checkout, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(checkout, "source.go"), []byte("package checkout\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	entries := 0
	for d := range dirs {
		dir := filepath.Join(root, fmt.Sprintf("dir-%02d", d), "nested")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		entries += 2
		for f := range 256 {
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("file-%03d", f)), []byte("state"), 0o600); err != nil {
				t.Fatal(err)
			}
			entries++
		}
	}
	for name, mode := range map[string]os.FileMode{"hel.exe": 0o700, "read-only": 0o400} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("owned"), mode); err != nil {
			t.Fatal(err)
		}
		entries++
	}
	for _, link := range []string{filepath.Join(root, "checkout"), filepath.Join(root, "dir-00", "nested", "checkout")} {
		linkTo(t, checkout, link)
		entries++
	}
	return entries
}

func countTreeEntries(t *testing.T, root string) int {
	t.Helper()
	count := -1
	err := filepath.WalkDir(root, func(_ string, _ os.DirEntry, err error) error {
		count++
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return count
}

// removeHalfThenWaitArg makes the test binary, run again, stand in for the
// child of removeLocalWindowsTree: it reads the path on stdin, removes the
// first half of the tree's dir-NN directories, writes its process ID to the
// file named by removeHalfReadyEnv and waits to be killed.
const (
	removeHalfThenWaitArg = "mj-test-remove-half-then-wait"
	removeHalfReadyEnv    = "MJ_TEST_REMOVE_HALF_READY"
)

func init() {
	if len(os.Args) != 2 || os.Args[1] != removeHalfThenWaitArg {
		return
	}
	err := func() error {
		path, err := io.ReadAll(os.Stdin)
		if err != nil {
			return err
		}
		entries, err := os.ReadDir(string(path))
		if err != nil {
			return err
		}
		var dirs []string
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), "dir-") {
				dirs = append(dirs, filepath.Join(string(path), entry.Name()))
			}
		}
		for _, dir := range dirs[:len(dirs)/2] {
			if err := os.RemoveAll(dir); err != nil {
				return err
			}
		}
		return os.WriteFile(os.Getenv(removeHalfReadyEnv), []byte(strconv.Itoa(os.Getpid())), 0o600)
	}()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	for {
		time.Sleep(time.Hour)
	}
}

func TestLocalWindowsCleanupStopsPartwayThroughALargeTreeAndRetryFinishes(t *testing.T) {
	parent := t.TempDir()
	root, checkout := filepath.Join(parent, "worker"), filepath.Join(parent, "attached-checkout")
	const dirs = 8
	total := writeWorkerTree(t, root, checkout, dirs)
	// The session's profile root is a link here; removing it must unlink it
	// without entering the checkout.
	profile := filepath.Join(parent, "profile")
	linkTo(t, checkout, profile)
	ready := filepath.Join(parent, "ready")
	t.Setenv(removeHalfReadyEnv, ready)
	realArg := localWindowsRemoveArg
	localWindowsRemoveArg = removeHalfThenWaitArg
	t.Cleanup(func() { localWindowsRemoveArg = realArg })
	stopped := func(*core.CommandSpec) (core.CommandOutput, error) { return core.CommandOutput{}, nil }
	fixture := &localDrainFixture{}
	fixture.onStop = func() {
		if left := countTreeEntries(t, root); left != total {
			t.Errorf("removal began before the worker stopped: %d of %d entries left", left, total)
		}
	}
	cleanup := localWindowsCleanup{root: root, stop: localStopKill, remove: []string{root, profile}, purpose: "destroy"}
	plan := localWindowsCleanupPlan("stop and remove a worker", &cleanup)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := plan.ExecuteContext(ctx, &testExecutor{execute: stopped}, fixture)
		result <- err
	}()
	// Cancel once the child has removed half the tree and stopped.
	var pid []byte
	for {
		var err error
		if pid, err = os.ReadFile(ready); err == nil && len(pid) > 0 {
			break
		}
		select {
		case err := <-result:
			t.Fatalf("cleanup finished before it could be cancelled: %v", err)
		case <-time.After(time.Millisecond):
		}
	}
	left := countTreeEntries(t, root)
	cancel()
	if err := <-result; !core.CancellationOnlyError(err) {
		t.Fatalf("cancelled cleanup: %v", err)
	}
	// The child has exited and been reaped, and nothing more goes.
	child, err := strconv.Atoi(string(pid))
	if err != nil {
		t.Fatal(err)
	}
	if core.ProcessIsAlive(uint32(child)) {
		t.Fatalf("child %d still runs after the cleanup returned", child)
	}
	if after := countTreeEntries(t, root); after != left || left == 0 || left >= total {
		t.Fatalf("cancelled cleanup left %d of %d entries, then %d", left, total, after)
	}
	if _, err := os.Lstat(profile); err != nil {
		t.Fatalf("cancelled cleanup went on to the profile: %v", err)
	}
	if fixture.stops != 1 {
		t.Fatalf("stops = %d", fixture.stops)
	}
	localWindowsRemoveArg = realArg
	for range 2 {
		// The retry stops the worker again and the real child removes what
		// is left; a second one finds nothing and creates nothing.
		if _, err := plan.Execute(&testExecutor{execute: stopped}, &localDrainFixture{}); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{root, profile} {
			if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("retry left %s: %v", path, err)
			}
		}
	}
	if got, err := os.ReadFile(filepath.Join(checkout, "source.go")); err != nil || string(got) != "package checkout\n" {
		t.Fatalf("cleanup touched the attached checkout: %q %v", got, err)
	}
}

// The child runs outside the tree, so a relative root (from a relative
// MJ_DATA_DIR) must still name the tree under the caller's directory.
func TestRemoveLocalWindowsTreeResolvesARelativePathFromTheCallersDirectory(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "worker")
	total := writeWorkerTree(t, root, filepath.Join(parent, "attached-checkout"), 1)
	t.Chdir(filepath.Dir(parent))
	relative := filepath.Join(filepath.Base(parent), "worker")
	if err := removeLocalWindowsTree(context.Background(), &testExecutor{}, relative); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("removing %s left %s (%d entries before): %v", relative, root, total, err)
	}
}

// The removal must not depend on the temporary directory, which can be gone
// or out of reach.
func TestRemoveLocalWindowsTreeWorksWithoutATemporaryDirectory(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "worker")
	writeWorkerTree(t, root, filepath.Join(parent, "attached-checkout"), 1)
	missing := filepath.Join(parent, "missing-temp")
	for _, name := range []string{"TMPDIR", "TEMP", "TMP"} {
		t.Setenv(name, missing)
	}
	if err := removeLocalWindowsTree(context.Background(), &testExecutor{}, root); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("removal left %s: %v", root, err)
	}
}
