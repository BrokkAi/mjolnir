package targets

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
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
	if exists, err := ops.WindowsDirectoryExists(&recordingOperationsExecutor{}, root); err == nil {
		t.Fatalf("POSIX locator: exists=%v, want an error", exists)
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

func TestWindowsDirectoryExistsProbe(t *testing.T) {
	locator := windowsLocator()
	fixture := &windowsCleanupFixture{output: core.CommandOutput{Stdout: []byte("present\n")}}
	exists, err := OperationsFor(locator, fixture).WindowsDirectoryExists(&testExecutor{}, `C:\worker root`)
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

type keepRestoreExecutor struct {
	core.ProcessExecutor
	command core.CommandSpec
	status  int
	stderr  []byte
}

func (e *keepRestoreExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	e.command = *command
	stderr := e.stderr
	if stderr == nil {
		stderr = []byte("secret=presigned")
	}
	return core.CommandOutput{Status: e.status, Stderr: stderr}, nil
}
func TestRestoreKeepS3ViaWorker(t *testing.T) {
	const id = "0123456789abcdef0123456789abcdef"
	root := filepath.Join(t.TempDir(), id)
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
	payload, err := json.Marshal(map[string]string{"url": "https://example.com/?secret=presigned", "large": strings.Repeat("x", 150000)})
	if err != nil {
		t.Fatal(err)
	}
	fake := &keepRestoreExecutor{}
	if err := RestoreKeepS3ViaWorker(locator, id, payload, fake); err != nil {
		t.Fatal(err)
	}
	input, sensitive := fake.command.SensitiveStdin()
	if !fake.command.SensitiveOutput || !sensitive || !reflect.DeepEqual(input, payload) || strings.Contains(strings.Join(fake.command.Args, " "), "presigned") {
		t.Fatal("invalid command or input")
	}
	args := fake.command.Args
	if len(args) < 4 || !reflect.DeepEqual(args[len(args)-4:], []string{"worker", "restore-keep-s3", "--spec", "-"}) {
		t.Fatalf("args %v", args)
	}
	fake.status = 1
	for _, tc := range []struct {
		name      string
		stderr    string
		want      string
		forbidSub string
	}{
		{
			name:   "unknown error redacts stderr",
			stderr: "secret=presigned",
			want:   "keep restore worker failed with status 1",
		},
		{
			name:   "no space left on device",
			stderr: "Error: write /work/a: no space left on device (secret=presigned)",
			want:   "keep restore worker failed with status 1: destination disk is full while restoring keep files",
		},
		{
			name:      "case-insensitive collision",
			stderr:    `Error: destination filesystem cannot represent colliding keep path "SecretFile" (secret=presigned)`,
			want:      "case-sensitive target",
			forbidSub: "SecretFile",
		},
		{
			name:   "http 404 status",
			stderr: "Error: keep restore download returned status 404 (secret=presigned)",
			want:   "keep restore worker failed with status 1: S3 download returned HTTP 404",
		},
		{
			name:   "invalid http status ignored",
			stderr: "Error: keep restore download returned status 9999 (secret=presigned)",
			want:   "keep restore worker failed with status 1",
		},
		{
			name:   "hash mismatch",
			stderr: "Error: keep restore hash mismatch (secret=presigned)",
			want:   "keep restore worker failed with status 1: keep file verification failed (SHA-256 hash mismatch)",
		},
		{
			name:   "size mismatch",
			stderr: "Error: keep restore size mismatch (secret=presigned)",
			want:   "keep restore worker failed with status 1: keep file verification failed (size mismatch)",
		},
		{
			name:   "symlink refused",
			stderr: "Error: refusing symlink in keep path or ancestor: /tmp/secret=presigned",
			want:   "keep restore worker failed with status 1: refused symlink or unsafe keep directory on destination",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake.stderr = []byte(tc.stderr)
			err := RestoreKeepS3ViaWorker(locator, id, payload, fake)
			if err == nil || strings.Contains(err.Error(), "presigned") {
				t.Fatalf("error %v", err)
			}
			if tc.forbidSub != "" && strings.Contains(err.Error(), tc.forbidSub) {
				t.Fatalf("error leaked %q: %v", tc.forbidSub, err)
			}
			if tc.name == "case-insensitive collision" {
				if !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("got %q, want substring %q", err.Error(), tc.want)
				}
			} else if err.Error() != tc.want {
				t.Fatalf("got %q, want %q", err.Error(), tc.want)
			}
		})
	}
	if runtime.GOOS == "windows" {
		t.Skip("shell worker fixture")
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	// The worker fills stdout before reading stdin, forcing concurrent pipe draining.
	script := "#!/bin/sh\nhead -c 131072 /dev/zero\ncat > \"$(dirname \"$0\")/payload\"\n"
	if err := os.WriteFile(filepath.Join(root, "hel"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	if err := RestoreKeepS3ViaWorker(locator, id, payload, core.ProcessExecutor{}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(root, "payload"))
	if err != nil || !reflect.DeepEqual(got, payload) {
		t.Fatalf("payload mismatch: %v", err)
	}
}

func TestWindowsDirectoryExistsProbeObstructions(t *testing.T) {
	const parent = `C:\worker is not a directory`
	const path = parent + `\leads to no directory`
	const link = parent + " leads to no directory: CreateFile " + parent + ": "
	for _, tc := range []struct {
		status         int
		stdout, stderr string
		obstructed     bool
	}{
		{0, "not-directory\r\n", "", true},
		{1, "", path + " is not a directory\n", true},
		{1, "", parent + " is not a directory\r\n", true},
		{1, "", link + "The system cannot find the path specified.\n", true},
		{1, "", link + "Access is denied.\n", false},
		{1, "", "CreateFile " + path + ": Access is denied.\n", false},
		{1, "", "ssh: " + path + " is not a directory\n", false},
		{255, "", path + " is not a directory\n", false},
		{0, "unknown\n", "", false},
	} {
		fixture := &windowsCleanupFixture{output: core.CommandOutput{Status: tc.status, Stdout: []byte(tc.stdout), Stderr: []byte(tc.stderr)}}
		exists, err := OperationsFor(windowsLocator(), fixture).WindowsDirectoryExists(&testExecutor{}, path)
		if exists || err == nil || errors.Is(err, core.ErrPathNotDirectory) != tc.obstructed {
			t.Errorf("%+v: exists=%v err=%v", tc, exists, err)
		}
	}
}
