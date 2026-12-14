package targets

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestWorkerOperationsPOSIX(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fixture")
	}
	const id = "0123456789abcdef0123456789abcdef"
	root := filepath.Join(t.TempDir(), id)
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
	ops := OperationsFor(locator, nil)
	for _, tc := range []struct {
		sub, purpose string
		gzip         bool
	}{{"suspend-preflight", "suspend preflight target", false}, {"resolve-suspend-blockers", "resolve suspend blockers target", false}, {"restore-checkpoint", "restore target checkpoint", true}} {
		got, err := ops.WorkerStdinCommand(id, "hel", tc.sub, tc.gzip)
		if err != nil {
			t.Fatal(err)
		}
		want, err := core.CommandOnLocator(core.SshTrafficClassBulk, locator, id, []string{root + "/hel", "worker", tc.sub, "--spec", "-"}, tc.purpose)
		if err != nil {
			t.Fatal(err)
		}
		if tc.gzip {
			want = want.GzipSSHStdin()
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: got %#v want %#v", tc.sub, got, want)
		}
	}
	build, err := ops.WorkerBuildIDCommand(id)
	if err != nil {
		t.Fatal(err)
	}
	wantBuild, err := core.CommandOnLocator(core.SshTrafficClassControl, locator, id, []string{root + "/hel", "worker", "build-id"}, "identify worker preflight protocol")
	if err != nil || !reflect.DeepEqual(build, wantBuild) {
		t.Fatalf("build ID got %#v want %#v err %v", build, wantBuild, err)
	}
	exec := &recordingOperationsExecutor{}
	exists, err := ops.DirectoryExists(exec, id, root)
	if err != nil || !exists {
		t.Fatalf("exists=%v err=%v", exists, err)
	}
	want, err := core.CommandOnLocator(core.SshTrafficClassControl, locator, id, []string{"test", "-d", root}, "verify retained worker root")
	if err != nil || !reflect.DeepEqual(exec.command, want) {
		t.Fatalf("got %#v want %#v err %v", exec.command, want, err)
	}
}

func TestWorkerOperationsWindowsCommand(t *testing.T) {
	const id = windowsWorkerSession
	locator := windowsLocator()
	root, err := core.WorkerRoot(locator, id)
	if err != nil {
		t.Fatal(err)
	}
	got, err := OperationsFor(locator, nil).WorkerStdinCommand(id, "hel", "restore-checkpoint", true)
	if err != nil {
		t.Fatal(err)
	}
	want := core.SSHWindowsDirectCommandInHome(core.SshTrafficClassBulk, locator.SSH, []string{WindowsWorkerFile(root, "hel.exe"), "worker", "restore-checkpoint", "--spec", "-"})
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v want %#v", got, want)
	}
}

func TestDirectoryExistsWindowsProbe(t *testing.T) {
	locator := windowsLocator()
	fixture := &windowsCleanupFixture{output: core.CommandOutput{Stdout: []byte("present\n")}}
	exists, err := OperationsFor(locator, fixture).DirectoryExists(&testExecutor{}, windowsWorkerSession, `C:\worker root`)
	if err != nil || !exists {
		t.Fatalf("exists=%v err=%v", exists, err)
	}
	want := []string{"windows-probe", "--root", `C:\worker root`, "--mode", "directory"}
	if !reflect.DeepEqual(fixture.args, want) {
		t.Fatalf("got %q want %q", fixture.args, want)
	}
}

func TestWindowsRecoveryOwnershipUsesPinnedProbe(t *testing.T) {
	locator := windowsLocator()
	fixture := &windowsCleanupFixture{output: core.CommandOutput{Stdout: []byte(".local\\share\\hel\\workers\\abc\\ownership.json\r\n")}}
	markers, err := OperationsFor(locator, fixture).ListWindowsWorkerOwnershipMarkers(&testExecutor{}, `.local\share\hel\workers`)
	if err != nil || len(markers) != 1 || markers[0] != `.local\share\hel\workers\abc\ownership.json` {
		t.Fatalf("markers = %q, err = %v", markers, err)
	}
	wantList := []string{"windows-probe", "--root", `.local\share\hel\workers`, "--mode", "recovery-markers"}
	if !reflect.DeepEqual(fixture.args, wantList) {
		t.Fatalf("list args = %q, want %q", fixture.args, wantList)
	}
	fixture.output = core.CommandOutput{Stdout: []byte(`{"version":1}`)}
	data, err := OperationsFor(locator, fixture).ReadWindowsWorkerOwnership(&testExecutor{}, `.local\share\hel\workers\abc`)
	if err != nil || string(data) != `{"version":1}` {
		t.Fatalf("ownership = %q, err = %v", data, err)
	}
	wantRead := []string{"windows-probe", "--root", `.local\share\hel\workers\abc`, "--mode", "ownership"}
	if !reflect.DeepEqual(fixture.args, wantRead) {
		t.Fatalf("read args = %q, want %q", fixture.args, wantRead)
	}
}

func TestWindowsCheckoutGitEncodesUserPath(t *testing.T) {
	fixture := &windowsCleanupFixture{output: core.CommandOutput{Stdout: []byte("head\n")}}
	args := []string{"-C", `C:\Projects\100% space`, "rev-parse", "HEAD"}
	output, err := OperationsFor(windowsLocator(), fixture).WindowsCheckoutGit(&testExecutor{}, args, "checkout")
	if err != nil || string(output.Stdout) != "head\n" {
		t.Fatalf("output=%+v err=%v", output, err)
	}
	if len(fixture.args) != 3 || fixture.args[0] != "windows-git" || fixture.args[1] != "--request" {
		t.Fatalf("args=%v", fixture.args)
	}
	request, err := core.DecodeWindowsGitRequest(fixture.args[2])
	if err != nil || !reflect.DeepEqual(request.Args, args) {
		t.Fatalf("request=%+v err=%v", request, err)
	}
}
