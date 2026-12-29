// Port of the tests of mj-worker-staging/src/worker_binary/windows.rs.

package workerstaging

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// windowsTestHost is a Windows host that answers each command from a script
// of statuses and keeps what the daemon sent: the decoded script (or command
// line) and the stdin bytes.
type windowsTestHost struct {
	mu           sync.Mutex
	linkStatuses []int
	// checkStatuses is what the check of the published entry answers, in
	// order. Later checks report a missing executable.
	checkStatuses []int
	seen          []windowsSeen
}

type windowsSeen struct {
	script string
	input  []byte
	// keptOpen is whether the input stays open after input is delivered.
	keptOpen bool
}

func newWindowsTestHost(linkStatuses []int, checkStatuses ...int) *windowsTestHost {
	return &windowsTestHost{linkStatuses: linkStatuses, checkStatuses: checkStatuses}
}

func (h *windowsTestHost) executor() core.CommandExecutor {
	run := func(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
		// Every command this install makes must be one a Windows host accepts.
		if err := command.RefuseUnsupportedHost(core.SshHostOsWindows); err != nil {
			return core.CommandOutput{}, err
		}
		bytes, err := io.ReadAll(input)
		if err != nil {
			return core.CommandOutput{}, err
		}
		line := ""
		if len(command.Args) > 0 {
			line = command.Args[len(command.Args)-1]
		}
		script := line
		h.mu.Lock()
		defer h.mu.Unlock()
		status := 0
		if strings.Contains(script, `"verify"`) || strings.Contains(script, `"ensure"`) {
			if len(h.checkStatuses) == 0 {
				status = 1
			} else {
				status = h.checkStatuses[0]
				h.checkStatuses = h.checkStatuses[1:]
			}
		}

		var stdout, stderr []byte
		if strings.Contains(script, `"verify"`) || strings.Contains(script, `"ensure"`) {
			if status == 0 || status == 77 || status == 2 {
				stderr = []byte(fmt.Sprintf("hel-run-start\ncheck detail\n\nhel-run-exit: %d\n", status))
			} else if status == 1 {
				stdout = []byte("hel-run-missing\r\n")
			} else if status == 255 {
				stderr = []byte("connection failed")
			}
		}
		if strings.Contains(script, `"link"`) && len(h.linkStatuses) > 0 {
			status = h.linkStatuses[0]
			h.linkStatuses = h.linkStatuses[1:]
		}
		h.seen = append(h.seen, windowsSeen{script, bytes, command.KeepStdinOpen})
		return core.CommandOutput{Status: status, Stdout: stdout, Stderr: stderr}, nil
	}
	return &workerTestExecutor{
		execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
			input, _ := command.SensitiveStdin()
			return run(command, bytes.NewReader(input))
		},
		executeWithStdin: run,
	}
}

func windowsTestLocator() core.TargetsTargetLocator {
	return core.TargetsTargetLocator{
		Kind: core.TargetsTargetLocatorSshBare,
		SSH: &core.SshTarget{
			Destination: "dev@win.test",
			SSHArgs:     []string{},
			Os:          core.SshHostOsWindows,
		},
		Workspace: `.local\share\hel\workspaces\0123456789abcdef`,
	}
}

const windowsTestSession = "0123456789abcdef"

func TestWindowsStoreNeedsRoomOnlyForAnUpload(t *testing.T) {
	locator := windowsTestLocator()
	locator.SSH.Destination = "dev@store-space.test"
	home := `C:\Users\dev`
	source := filepath.Join(t.TempDir(), "worker.exe")
	payload := []byte("worker")
	writeFixture(t, source, payload)
	sample := targets.TestStorageSample(targets.StorageHost(&locator), core.WriteReserveBytes+uint64(len(payload))-1, 0)
	sample.Connection = targets.StorageConnection(&locator)
	sample.Home = &home
	sample.Filesystems = sample.Filesystems[:1]
	sample.Filesystems[0].Mount = `C:\`
	sample.Filesystems[0].Paths = []string{home}
	targets.RecordSamples([]core.HostStorageSample{sample}, 1)

	miss := newWindowsTestHost(nil)
	err := installWindowsWorkerBinary(miss.executor(), locator.SSH, &locator, "", source, "")
	if err == nil || !targets.IsStorageFull(err) || len(miss.seen) != 1 {
		t.Fatalf("expected refusal after store check, got %v and %d commands", err, len(miss.seen))
	}
	hit := newWindowsTestHost(nil, 0)
	destination := core.SshBareWorkerRoot(core.SshHostOsWindows, windowsTestSession) + `\hel.exe`
	if err := installWindowsWorkerBinary(hit.executor(), locator.SSH, &locator, windowsTestSession, source, destination); err != nil {
		t.Fatal(err)
	}
	if len(hit.seen) != 2 || !strings.Contains(hit.seen[1].script, `"link"`) {
		t.Fatalf("expected reuse of published worker, got %+v", hit.seen)
	}
}

// The worker is 300 KiB, well over a 64 KiB pipe buffer, so the gzip stream
// is only complete if it is fed and drained concurrently.
func TestABuildMissingFromTheWindowsStoreIsUploadedOnceVerifiedAndLinked(t *testing.T) {
	directory := t.TempDir()
	source := filepath.Join(directory, "mj-worker.exe")
	payload := make([]byte, 300*1024)
	for index := range payload {
		payload[index] = byte(index * 31 % 251)
	}
	if err := os.WriteFile(source, payload, 0o666); err != nil {
		t.Fatal(err)
	}
	digest, err := core.WorkerExecutableDigest(source)
	if err != nil {
		t.Fatal(err)
	}
	destination := fmt.Sprintf(`.local\share\hel\workers\%s\hel.exe`, windowsTestSession)
	locator := windowsTestLocator()
	ssh := WindowsHost(&locator)
	if ssh == nil {
		t.Fatal("not a Windows host")
	}

	host := newWindowsTestHost(nil)
	if err := installWindowsWorkerBinary(host.executor(), ssh, &locator, windowsTestSession, source, destination); err != nil {
		t.Fatal(err)
	}
	seen := host.seen
	if len(seen) != 4 {
		t.Fatalf("%d commands", len(seen))
	}
	if !strings.Contains(seen[0].script, `"verify"`) || !strings.Contains(seen[0].script, digest) {
		t.Fatal(seen[0].script)
	}
	upload := seen[1]
	if !strings.Contains(upload.script, `\System32\tar.exe" "-xzf" "-"`) {
		t.Fatal(upload.script)
	}

	reader, err := gzip.NewReader(bytes.NewReader(upload.input))
	if err != nil {
		t.Fatal(err)
	}
	entries := tar.NewReader(reader)
	header, err := entries.Next()
	if err != nil || !strings.HasSuffix(header.Name, "/hel.exe") {
		t.Fatalf("header: %v %v", header, err)
	}
	decoded, err := io.ReadAll(entries)
	if err != nil || !bytes.Equal(decoded, payload) {
		t.Fatal("uploaded bytes differ", err)
	}
	for i, operation := range []string{"publish", "cleanup"} {
		if !strings.Contains(seen[i+2].script, operation) {
			t.Fatalf("missing %s: %s", operation, seen[i+2].script)
		}
	}
	hit := newWindowsTestHost(nil, 0)
	if err := installWindowsWorkerBinary(hit.executor(), ssh, &locator, windowsTestSession, source, destination); err != nil {
		t.Fatal(err)
	}
	if len(hit.seen) != 2 || !strings.Contains(hit.seen[1].script, "link") || len(hit.seen[1].input) != 0 {
		t.Fatalf("cache hit: %+v", hit.seen)
	}

}

func TestAWindowsSessionGetsItsPrivateFilesAndProfileWithoutAPosixCommand(t *testing.T) {
	directory := t.TempDir()
	launch := filepath.Join(directory, "launch.json")
	ownership := filepath.Join(directory, "ownership.json")
	write := func(path, text string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o666); err != nil {
			t.Fatal(err)
		}
	}
	write(launch, `{"cwd":"C:\\repo"}`)
	write(ownership, "{\"session_id\":\"s\"}")
	write(filepath.Join(directory, core.WorkerPeerFile), "{\"peer\":1}")
	profile := filepath.Join(directory, "profile")
	write(filepath.Join(profile, "config.toml"), "model = \"m\"\n")
	write(filepath.Join(profile, "skills/one/SKILL.md"), "skill")
	// A link is installed as the file it names, whatever the host's links are.
	shared := filepath.Join(directory, "shared-login")
	write(shared, "login")
	if _, err := core.InstallFileLink(shared, filepath.Join(profile, "auth.json")); err != nil {
		t.Fatal(err)
	}

	host := newWindowsTestHost(nil)
	root := fmt.Sprintf(`.local\share\hel\workers\%s`, windowsTestSession)
	home := fmt.Sprintf(`.local\share\hel\profiles\%s`, windowsTestSession)
	locator := windowsTestLocator()
	staged := StagedWorkerProfile{Launch: launch, Ownership: ownership, Profile: profile}
	if err := InstallWorkerProfileFiles(host.executor(), &locator, windowsTestSession, root, home, staged, core.WorkerRootLayouts(false)); err != nil {
		t.Fatal(err)
	}
	seen := host.seen
	if len(seen) != 6 {
		t.Fatalf("%d commands", len(seen))
	}
	for _, item := range seen[:2] {
		if !strings.Contains(item.script, "ensure-directory") {
			t.Fatal(item.script)
		}
	}
	for i, expected := range []struct{ name, body string }{
		{"launch.json", `{"cwd":"C:\\repo"}`}, {"ownership.json", "{\"session_id\":\"s\"}"}, {"peer.json", "{\"peer\":1}"},
	} {
		item := seen[i+2]
		if !strings.Contains(item.script, "write-private-file") || !strings.Contains(item.script, expected.name) || string(item.input) != expected.body {
			t.Fatalf("private file %s: %q %q", expected.name, item.script, item.input)
		}
	}
	unpack, archive := seen[5].script, seen[5].input
	if !strings.Contains(unpack, `\System32\tar.exe" "-xzf" "-" "-C"`) || !strings.Contains(unpack, home) {
		t.Fatal(unpack)
	}

	unpacked := map[string]string{}
	reader, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	entries := tar.NewReader(reader)
	for {
		header, err := entries.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(entries)
		unpacked[strings.TrimSuffix(header.Name, "/")] = string(body)
	}
	if unpacked["config.toml"] != "model = \"m\"\n" || unpacked["auth.json"] != "login" ||
		unpacked["skills/one/SKILL.md"] != "skill" {
		t.Fatalf("%q", unpacked)
	}
}

// The worker's root is relative to the profile directory, which OpenSSH need
// not start in.
func TestTheInstalledWorkerProbeChangesIntoTheProfileDirectory(t *testing.T) {
	host := newWindowsTestHost(nil)
	root := fmt.Sprintf(`.local\share\hel\workers\%s`, windowsTestSession)
	locator := windowsTestLocator()
	if failure, failed := WorkerBinaryProbeFailure(host.executor(), &locator, root); failed {
		t.Fatal(failure)
	}
	if got, want := host.seen[0].script, fmt.Sprintf(`cd /d "%%USERPROFILE%%" && "%s\hel.exe" "--version"`, root); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestWindowsUpgradeCommandsUseWindowsPathsAndStdin(t *testing.T) {
	locator := windowsTestLocator()
	root := `.local\share\hel\workers\0123456789abcdef`
	digest := InstalledFileDigestCommand(&locator, windowsJoin(root, "hel.exe"), "digest")
	body := bytes.Repeat([]byte("configuration"), 10000)
	config := writeLaunchConfigCommand(&locator, windowsJoin(root, "launch.json"), body)
	for _, cmd := range []core.CommandSpec{digest, config} {
		if err := cmd.RefuseUnsupportedHost(core.SshHostOsWindows); err != nil {
			t.Fatal(err)
		}
	}
	data, ok := config.SensitiveStdin()
	if !ok || !bytes.Equal(data, body) {
		t.Fatal("private stdin differs")
	}
	line := config.Args[len(config.Args)-1]
	if !strings.Contains(line, "write-private-file") || !strings.Contains(line, `hel.exe`) {
		t.Fatal(line)
	}
}

// A Windows host has no POSIX shell, so the session token is installed by
// the root's own hel.exe, and the token is only ever its input (#2640).
func TestASessionTokenReachesAWindowsWorkerRootOnlyAsInput(t *testing.T) {
	const token = "github_pat_windows"
	host := newWindowsTestHost(nil)
	root := fmt.Sprintf(`.local\share\hel\workers\%s`, windowsTestSession)
	locator := windowsTestLocator()
	executor := host.executor().(*workerTestExecutor)
	execute := executor.execute
	executor.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
		encoded, err := json.Marshal(command)
		if err != nil {
			t.Fatal(err)
		}
		for _, form := range []string{string(encoded), fmt.Sprintf("%#v", command), fmt.Sprintf("%+v", command)} {
			if strings.Contains(form, token) {
				t.Errorf("a printed or serialized form of the command holds the token: %s", form)
			}
		}
		return execute(command)
	}
	if err := WriteSessionGithubToken(token, executor, &locator, root); err != nil {
		t.Fatal(err)
	}
	if len(host.seen) != 1 {
		t.Fatalf("ran %d commands", len(host.seen))
	}
	want := fmt.Sprintf(`cd /d "%%USERPROFILE%%" && "%[1]s\hel.exe" "worker" "write-private-file" "--path" "%[1]s\github-token" "--size" "%[2]d"`, root, len(token)+1)
	if got := host.seen[0].script; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if string(host.seen[0].input) != token+"\n" {
		t.Fatalf("input = %q", host.seen[0].input)
	}
}

func TestWindowsPrivateWriteErrorExplainsOlderWorker(t *testing.T) {
	err := WindowsPrivateWriteError(fmt.Errorf("error: unrecognized subcommand 'write-private-file'"))
	if err == nil || !strings.Contains(err.Error(), "destroy and recreate") {
		t.Fatalf("older worker: %v", err)
	}
	original := fmt.Errorf("permission denied")
	if WindowsPrivateWriteError(original) != original {
		t.Fatal("rewrote an unrelated error")
	}
}

func TestWindowsHostPublicationDoesNotRequireSession(t *testing.T) {
	source := filepath.Join(t.TempDir(), "worker.exe")
	if err := os.WriteFile(source, []byte("worker"), 0600); err != nil {
		t.Fatal(err)
	}
	locator := windowsTestLocator()
	host := newWindowsTestHost(nil)
	if err := installWindowsWorkerBinary(host.executor(), locator.SSH, &locator, "", source, ""); err != nil {
		t.Fatal(err)
	}
	if len(host.seen) != 4 || !strings.Contains(host.seen[0].script, `"ensure"`) || strings.Contains(host.seen[2].script, `"--root"`) {
		t.Fatalf("host publication: %+v", host.seen)
	}
	hit := newWindowsTestHost(nil, 0)
	if err := installWindowsWorkerBinary(hit.executor(), locator.SSH, &locator, "", source, ""); err != nil {
		t.Fatal(err)
	}
	if len(hit.seen) != 1 || !strings.Contains(hit.seen[0].script, `"ensure"`) {
		t.Fatalf("host cache hit: %+v", hit.seen)
	}
}

func TestWindowsStoreCheckUploadsOnlyRepairableResults(t *testing.T) {
	source := filepath.Join(t.TempDir(), "worker")
	if err := os.WriteFile(source, []byte("worker"), 0600); err != nil {
		t.Fatal(err)
	}
	locator := windowsTestLocator()
	ssh := WindowsHost(&locator)
	for _, tc := range []struct {
		name       string
		status     int
		wantUpload bool
		wantError  string
	}{
		{"present", 0, false, ""}, {"missing", 1, true, ""}, {"unverifiable", 77, true, ""}, {"transport", 255, false, "Windows worker outcome unknown (status 255)"}, {"ensure denied", 2, false, "check detail"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := newWindowsTestHost(nil, tc.status)
			err := installWindowsWorkerBinary(host.executor(), ssh, &locator, "", source, "")
			if tc.wantError == "" && err != nil || tc.wantError != "" && (err == nil || !strings.Contains(err.Error(), tc.wantError)) {
				t.Fatalf("err=%v", err)
			}
			if tc.status == 2 && !strings.Contains(err.Error(), "status 2") {
				t.Fatalf("missing status: %v", err)
			}
			uploaded := false
			for _, command := range host.seen {
				if strings.Contains(command.script, "certutil.exe") {
					t.Fatalf("unexpected digest probe: %s", command.script)
				}
				if strings.Contains(command.script, "tar.exe") {
					uploaded = true
				}
			}
			if uploaded != tc.wantUpload {
				t.Fatalf("upload=%v commands=%+v", uploaded, host.seen)
			}
		})
	}
}

func TestWindowsStoreFailedLinkRecheckDoesNotHideFailure(t *testing.T) {
	source := filepath.Join(t.TempDir(), "worker")
	if err := os.WriteFile(source, []byte("worker"), 0600); err != nil {
		t.Fatal(err)
	}
	locator := windowsTestLocator()
	host := newWindowsTestHost([]int{2}, 0, 255)
	err := installWindowsWorkerBinary(host.executor(), WindowsHost(&locator), &locator, "", source, `root\hel.exe`)
	if err == nil || len(host.seen) != 3 {
		t.Fatalf("err=%v commands=%+v", err, host.seen)
	}
}

func TestWindowsInstalledHarnessPreparationUsesPrivateSettings(t *testing.T) {
	locator := windowsTestLocator()
	host := newWindowsTestHost(nil)
	settings := bytes.Repeat([]byte("private settings"), 5000)
	launch := core.WorkerLaunchConfig{HarnessRuntime: core.HarnessRuntimePolicyManaged}
	if err := PrepareInstalledManagedHarness(host.executor(), &locator, `.local\share\hel\workers\session`, &launch, settings); err != nil {
		t.Fatal(err)
	}
	if len(host.seen) != 3 {
		t.Fatalf("commands: %+v", host.seen)
	}
	if !bytes.Equal(host.seen[0].input, settings) || !strings.Contains(host.seen[0].script, "write-private-file") || !strings.Contains(host.seen[1].script, "prepare-harness") || !host.seen[1].keptOpen || !strings.Contains(host.seen[2].script, "remove-pin") {
		t.Fatalf("commands: %+v", host.seen)
	}
	for _, command := range host.seen {
		if strings.Contains(command.script, "launch.json") {
			t.Fatal("used shared launch config")
		}
	}
}

func TestWindowsStoreProbesUnframedFailureBeforeRepair(t *testing.T) {
	source := filepath.Join(t.TempDir(), "worker.exe")
	if err := os.WriteFile(source, []byte("worker"), 0600); err != nil {
		t.Fatal(err)
	}
	digest, err := core.WorkerExecutableDigest(source)
	if err != nil {
		t.Fatal(err)
	}
	localized := func(hash string) string {
		return "SHA256-Hash von hel.exe:\r\n" + hash + "\r\nCertUtil: Der Befehl wurde erfolgreich ausgeführt.\r\n"
	}
	other := strings.Repeat("aB Cd ", 16)
	for _, tc := range []struct {
		name, stdout string
		status       int
		probeErr     error
		repair       bool
	}{
		{name: "different", stdout: localized(other), repair: true},
		{name: "empty", stdout: "hel-run-empty\r\n", repair: true},
		{name: "missing", stdout: "hel-run-missing\r\n", repair: true},
		{name: "intact", stdout: localized(strings.ToUpper(digest))},
		{name: "malformed", stdout: localized(strings.Repeat("g", 64))},
		{name: "multiple", stdout: localized(other + "\r\n" + digest)},
		{name: "extra output", stdout: "warning\r\nhel-run-empty\r\n"},
		{name: "disconnected", status: 255, stdout: localized(other)},
		{name: "failed", status: 1, stdout: "hel-run-missing\r\n"},
		{name: "probe error", probeErr: fmt.Errorf("probe failed")},
	} {
		for _, operation := range []string{"verify", "ensure"} {
			t.Run(operation+"/"+tc.name, func(t *testing.T) {
				locator := windowsTestLocator()
				destination := ""
				if operation == "verify" {
					destination = `root\hel.exe`
				}
				host := newWindowsTestHost(nil)
				executor := host.executor().(*workerTestExecutor)
				execute := executor.execute
				executor.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
					out, err := execute(command)
					if err != nil {
						return out, err
					}
					script := command.Args[len(command.Args)-1]
					if strings.Contains(script, `"`+operation+`"`) {
						return core.CommandOutput{Status: 193, Stderr: []byte("bad executable")}, nil
					}
					if strings.Contains(script, "certutil.exe") {
						return core.CommandOutput{Status: tc.status, Stdout: []byte(tc.stdout)}, tc.probeErr
					}
					return out, nil
				}
				err := installWindowsWorkerBinary(executor, locator.SSH, &locator, windowsTestSession, source, destination)
				want := []string{operation, "certutil.exe"}
				if tc.repair {
					if err != nil {
						t.Fatal(err)
					}
					want = append(want, "tar.exe", "publish", "cleanup")
				} else if err == nil || !strings.Contains(err.Error(), "Windows worker outcome unknown (status 193): bad executable") {
					t.Fatalf("lost original error: %v", err)
				}
				if len(host.seen) != len(want) {
					t.Fatalf("got %d commands, want %v", len(host.seen), want)
				}
				for i, part := range want {
					if !strings.Contains(host.seen[i].script, part) {
						t.Fatalf("expected %s in %s", part, host.seen[i].script)
					}
				}
				probe := host.seen[1]
				for _, part := range []string{`%SystemRoot%\System32\certutil.exe`, "-hashfile", digest + `\hel.exe`, "SHA256"} {
					if !strings.Contains(probe.script, part) || len(probe.input) != 0 {
						t.Fatalf("unexpected digest probe: %s", probe.script)
					}
				}
			})
		}
	}
}

func TestWindowsStoreDoesNotProbeExecutionErrorOrIncompleteCheck(t *testing.T) {
	source := filepath.Join(t.TempDir(), "worker.exe")
	if err := os.WriteFile(source, []byte("worker"), 0600); err != nil {
		t.Fatal(err)
	}
	locator := windowsTestLocator()
	for _, tc := range []struct {
		stderr string
		err    error
		want   string
	}{
		{"", fmt.Errorf("execution failed"), "execution failed"},
		{"hel-run-start\n", nil, "started but did not report completion"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			host := newWindowsTestHost(nil)
			executor := host.executor().(*workerTestExecutor)
			execute := executor.execute
			executor.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
				if _, err := execute(command); err != nil {
					return core.CommandOutput{}, err
				}
				return core.CommandOutput{Status: 1, Stderr: []byte(tc.stderr)}, tc.err
			}
			err := installWindowsWorkerBinary(executor, locator.SSH, &locator, "", source, "")
			if err == nil || !strings.Contains(err.Error(), tc.want) || len(host.seen) != 1 {
				t.Fatalf("err=%v commands=%d", err, len(host.seen))
			}
		})
	}
}
