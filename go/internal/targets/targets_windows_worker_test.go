// Port of the tests in mj-targets/src/targets/windows_worker.rs.

package targets

import (
	"fmt"
	"strings"
	"testing"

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

func decodedScript(t *testing.T, command *core.CommandSpec) string {
	t.Helper()
	script, err := core.DecodePowershellCommand(remoteLine(command))
	if err != nil {
		t.Fatal(err)
	}
	return script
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
	// The configuration is passed explicitly: `worker launch` has no default.
	launch := WindowsWorkerLaunchCommand(locator.SSH, root)
	want := fmt.Sprintf(`cd /d "%%USERPROFILE%%" && ".local\share\hel\workers\%[1]s\hel.exe" "worker" "launch" "--root" ".local\share\hel\workers\%[1]s" "--config" ".local\share\hel\workers\%[1]s\launch.json"`, windowsWorkerSession)
	if got := remoteLine(&launch); got != want {
		t.Fatalf("launch line = %q, want %q", got, want)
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
	// A retiring kill runs `hel.exe` only where it exists: a failed create
	// never received its worker.
	kill := control(KillWorkerDaemonScript(root))
	script := decodedScript(t, &kill)
	if !strings.Contains(script, "Test-Path -LiteralPath $h -PathType Leaf") ||
		!strings.Contains(script, "worker stop --kill --root $r") {
		t.Fatal(script)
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
	// What has no Windows form says so before it builds anything.
	_, clearErr := ClearRelayStatePlan(locator, windowsWorkerSession)
	_, resetErr := InPlaceWorkerResetPlan(locator, windowsWorkerSession, "profile")
	_, borrowedErr := BorrowedWorkerCleanupPlan(locator, windowsWorkerSession)
	for _, refused := range []error{clearErr, resetErr, borrowedErr} {
		if refused == nil || !strings.HasSuffix(refused.Error(), "is not yet supported on Windows targets") {
			t.Fatalf("%v", refused)
		}
	}
}

type stoppedWindowsWorker struct {
	locator *core.TargetsTargetLocator
	root    string
}

func (s stoppedWindowsWorker) SessionID() string                  { return windowsWorkerSession }
func (s stoppedWindowsWorker) Target() *core.TargetsTargetLocator { return s.locator }
func (s stoppedWindowsWorker) Root() string                       { return s.root }

func TestClosingAWindowsSessionStopsItsWorkerThenRemovesOnlyItsOwnDirectories(t *testing.T) {
	locator := windowsLocator()
	root, err := core.WorkerRoot(locator, windowsWorkerSession)
	if err != nil {
		t.Fatal(err)
	}
	scriptOf := func(plan *WorkerControlPlan) string {
		commands, err := plan.CommandsWithoutStaging()
		if err != nil {
			t.Fatal(err)
		}
		return decodedScript(t, &commands[0])
	}
	closing, err := ClosePlan(locator, windowsWorkerSession)
	if err != nil {
		t.Fatal(err)
	}
	stopping := scriptOf(&closing)
	stoppedPlan, err := CloseStoppedTargetPlan(stoppedWindowsWorker{locator: locator, root: root})
	if err != nil {
		t.Fatal(err)
	}
	stopped := scriptOf(&stoppedPlan.plan)
	// Without proof the worker is stopped first, and only when it was installed.
	if !strings.Contains(stopping, "& $h worker stop --kill --root $r") {
		t.Fatal(stopping)
	}
	if strings.Contains(stopped, "worker stop") {
		t.Fatal(stopped)
	}
	for _, script := range []string{stopping, stopped} {
		// The private workspace, worker root and profile home, never the
		// attached repository, each guarded by `Test-Path` and retried 20
		// times 250 ms apart; a failure reports the path and exits.
		for _, directory := range []string{
			`'.local\share\hel\workspaces\` + windowsWorkerSession + `'`,
			`'.local\share\hel\workers\` + windowsWorkerSession + `'`,
			`'.local\share\hel\profiles\` + windowsWorkerSession + `'`,
		} {
			if !strings.Contains(script, directory) {
				t.Fatalf("%s is not in %s", directory, script)
			}
		}
		for _, part := range []string{
			"if (-not (Test-Path -LiteralPath $p)) { break }",
			"Remove-Item -LiteralPath $p -Recurse -Force",
			"$i -le 20",
			"Start-Sleep -Milliseconds 250",
			"cannot remove ",
			"exit 1",
		} {
			if !strings.Contains(script, part) {
				t.Fatalf("%q is not in %s", part, script)
			}
		}
		if strings.Contains(script, "-ErrorAction") {
			t.Fatal(script)
		}
	}
}

func TestAWindowsHostReportsTheWorkerProbeDocumentTheReadinessWaitParses(t *testing.T) {
	ssh := windowsLocator().SSH
	probe := WindowsWorkerProbeCommand(ssh, `.local\share\hel\workers\it's`)
	script := decodedScript(t, &probe)
	// `'` in a root is doubled, the records are inserted as written, and the
	// lock holder comes from `hel.exe worker holder`.
	for _, part := range []string{
		`P '.local\share\hel\workers\it''s'`,
		core.WorkerStartupFile,
		core.WorkerExitFile,
		"& $h worker holder --root $r",
		`'{"startup":'`,
		`',"pids":['`,
		// The records leave as bytes, never through the console code page.
		"[IO.File]::ReadAllBytes($f)",
		"[Console]::OpenStandardOutput()",
	} {
		if !strings.Contains(script, part) {
			t.Fatalf("%q is not in %s", part, script)
		}
	}
	if strings.Contains(script, "ReadAllText") || strings.Contains(script, "[Console]::Out") {
		t.Fatal(script)
	}
	exit := WindowsWorkerExitRecordCommand(ssh, `.local\share\hel\workers\x`)
	script = decodedScript(t, &exit)
	if !strings.Contains(script, "ReadAllBytes") || !strings.Contains(script, "GetBytes('null')") {
		t.Fatal(script)
	}
	if strings.Contains(script, "ReadAllText") || strings.Contains(script, "[Console]::Out") {
		t.Fatal(script)
	}
}

// OpenSSH may start the shell outside the profile directory, so every direct
// command with a profile-relative path changes into it first, and the
// PowerShell scripts anchor the same directory.
func TestDirectCommandsWithProfileRelativePathsChangeIntoTheProfileDirectory(t *testing.T) {
	ssh := windowsLocator().SSH
	root := `.local\share\hel\workers\` + windowsWorkerSession
	home := `cd /d "%USERPROFILE%" && `
	for _, command := range []core.CommandSpec{
		WindowsWorkerLaunchCommand(ssh, root),
		WindowsWorkerControlCommand(ssh, root, "liveness", false),
		WindowsWorkerProxyCommand(core.SshTrafficClassBulk, ssh, root),
	} {
		if !strings.HasPrefix(remoteLine(&command), home) {
			t.Fatal(remoteLine(&command))
		}
	}
	if !strings.Contains(PowershellHomePath, "$env:USERPROFILE") {
		t.Fatal(PowershellHomePath)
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
