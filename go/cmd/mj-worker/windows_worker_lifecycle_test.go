// Port of mj-worker-bin/tests/windows_worker_lifecycle.rs: the native worker
// process on Windows, through the built executable.

//go:build windows

package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/harnessinstall"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
	"github.com/BrokkAi/mjolnir/go/internal/workerstore"
)

// reapChild kills and reaps a child still running when the test ends.
func reapChild(t *testing.T, child *exec.Cmd) {
	t.Helper()
	t.Cleanup(func() {
		if child.ProcessState == nil {
			_ = child.Process.Kill()
			_, _ = child.Process.Wait()
		}
	})
}

// waitWithDeadline waits for child, failing the test when it outlives
// timeout.
func waitWithDeadline(t *testing.T, child *exec.Cmd, timeout time.Duration, label string) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- child.Wait() }()
	select {
	case err := <-done:
		return err
	case <-time.After(timeout):
		t.Fatalf("%s did not exit", label)
		return nil
	}
}

// publishLaunchWithoutConfig publishes a launch the worker accepts and then
// removes its configuration, so the worker fails after taking over the root. A
// launch that was never published is refused before it touches any record.
func publishLaunchWithoutConfig(t *testing.T, root string) []string {
	t.Helper()
	config := filepath.Join(t.TempDir(), "launch.json")
	windowsWriteJSON(t, config, map[string]any{
		"session_id":       "test",
		"harness":          "codex",
		"bridge_command":   "codex-acp",
		"bridge_args":      []string{},
		"environment":      map[string]any{},
		"cwd":              root,
		"execution_policy": "configured_approvals",
	})
	arguments := publishTestLaunch(t, root, config)
	record, err := worker.ReadLaunchRecord(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(record.BootInputs); err != nil {
		t.Fatal(err)
	}
	return arguments
}

func TestFailedWorkerWritesExitRecordAndReturnsNonzero(t *testing.T) {
	root := t.TempDir()
	arguments := publishLaunchWithoutConfig(t, root)
	if err := os.WriteFile(filepath.Join(root, core.FencedWorkerExitFile), []byte("stale exit"), 0o666); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, core.FencedWorkerStartupFile), []byte("stale startup"), 0o666); err != nil {
		t.Fatal(err)
	}
	command := exec.Command(workerExecutable, arguments...)
	if err := core.SpawnChild(command); err != nil {
		t.Fatal(err)
	}
	reapChild(t, command)
	if err := waitWithDeadline(t, command, 20*time.Second, "worker"); err == nil {
		t.Fatal("missing launch config unexpectedly succeeded")
	}
	exit, err := os.ReadFile(filepath.Join(root, core.FencedWorkerExitFile))
	if err != nil {
		t.Fatal(err)
	}
	if string(exit) == "stale exit" {
		t.Fatal("the stale exit record stayed")
	}
	startup, err := os.ReadFile(filepath.Join(root, core.FencedWorkerStartupFile))
	if err == nil && string(startup) == "stale startup" {
		t.Fatal("the stale startup record stayed")
	}
}

// supervisedBridge runs `worker acp-supervisor` over a PowerShell bridge
// and returns its exit error and everything it wrote.
func supervisedBridge(t *testing.T, script string) (error, []byte) {
	t.Helper()
	root := t.TempDir()
	spec := filepath.Join(root, "spec.json")
	windowsWriteJSON(t, spec, map[string]any{
		"command":     "powershell.exe",
		"args":        []string{"-NoProfile", "-NonInteractive", "-Command", script},
		"environment": map[string]any{},
		"cwd":         root,
	})
	command := exec.Command(workerExecutable, "worker", "acp-supervisor", "--spec", spec)
	stdin, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	command.Stderr = os.Stderr
	if err := core.SpawnChild(command); err != nil {
		t.Fatal(err)
	}
	reapChild(t, command)
	defer stdin.Close()
	type read struct {
		bytes []byte
		err   error
	}
	reads := make(chan read, 1)
	go func() {
		data, err := io.ReadAll(stdout)
		reads <- read{data, err}
	}()
	var output []byte
	select {
	case result := <-reads:
		if result.err != nil {
			t.Fatal(result.err)
		}
		output = result.bytes
	case <-time.After(20 * time.Second):
		t.Fatal("supervisor output timed out")
	}
	return waitWithDeadline(t, command, 20*time.Second, "supervisor"), output
}

func ramp(length int) []byte {
	data := make([]byte, length)
	for index := range data {
		data[index] = byte(index % 251)
	}
	return data
}

func TestAcpSupervisorDrainsLargeReplyAfterBridgeExits(t *testing.T) {
	err, output := supervisedBridge(t, strings.Join([]string{
		"$bytes = New-Object byte[] 262144; ",
		"for ($i=0; $i -lt $bytes.Length; $i++) { $bytes[$i] = $i % 251 }; ",
		"$s=[Console]::OpenStandardOutput(); ",
		"$s.Write($bytes,0,$bytes.Length); $s.Flush(); exit 0",
	}, ""))
	if err != nil {
		t.Fatalf("supervisor failed: %v", err)
	}
	if len(output) != 256*1024 || !bytes.Equal(output, ramp(256*1024)) {
		t.Fatalf("drained %d bytes", len(output))
	}
}

func TestAcpSupervisorReportsNonzeroBridgeExit(t *testing.T) {
	err, output := supervisedBridge(t, strings.Join([]string{
		"$bytes = New-Object byte[] 32768; ",
		"for ($i=0; $i -lt $bytes.Length; $i++) { $bytes[$i] = $i % 251 }; ",
		"$s=[Console]::OpenStandardOutput(); ",
		"$s.Write($bytes,0,$bytes.Length); $s.Flush(); exit 42",
	}, ""))
	if err == nil {
		t.Fatal("a failing bridge exited cleanly")
	}
	if len(output) != 32*1024 || !bytes.Equal(output, ramp(32*1024)) {
		t.Fatalf("drained %d bytes", len(output))
	}
}

func waitForPID(t *testing.T, path string, timeout time.Duration, what string) uint32 {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if data, err := os.ReadFile(path); err == nil {
			if pid, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 32); err == nil {
				return uint32(pid)
			}
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("%s did not start", what)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func TestAcpSupervisorTerminatesGrandchildBeforeDrainingOutput(t *testing.T) {
	root := t.TempDir()
	marker := filepath.Join(root, "holder.pid")
	release := filepath.Join(root, "release-bridge")
	spec := filepath.Join(root, "spec.json")
	script := strings.Join([]string{
		"$p=Start-Process powershell.exe -NoNewWindow -PassThru ",
		"-ArgumentList '-NoProfile','-Command','Start-Sleep -Seconds 60'; ",
		"[IO.File]::WriteAllText($env:MJ_HOLDER_PID, [string]$p.Id); ",
		"while (-not [IO.File]::Exists($env:MJ_RELEASE_BRIDGE)) { Start-Sleep -Milliseconds 10 }; ",
		"[Console]::Out.Write('marker'); [Console]::Out.Flush(); exit 0",
	}, "")
	windowsWriteJSON(t, spec, map[string]any{
		"command":     "powershell.exe",
		"args":        []string{"-NoProfile", "-NonInteractive", "-Command", script},
		"environment": map[string]any{"MJ_HOLDER_PID": marker, "MJ_RELEASE_BRIDGE": release},
		"cwd":         root,
	})
	command := exec.Command(workerExecutable, "worker", "acp-supervisor", "--spec", spec)
	stdin, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	stdout, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	command.Stderr = os.Stderr
	if err := core.SpawnChild(command); err != nil {
		t.Fatal(err)
	}
	reapChild(t, command)
	reads := make(chan []byte, 1)
	go func() {
		data, _ := io.ReadAll(stdout)
		reads <- data
	}()
	pid := waitForPID(t, marker, 10*time.Second, "grandchild")
	birth, err := core.ProcessBirthIdentity(pid)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(release, []byte("release"), 0o666); err != nil {
		t.Fatal(err)
	}
	if err := waitWithDeadline(t, command, 20*time.Second, "supervisor"); err != nil {
		t.Fatalf("supervisor failed after terminating stdout holder: %v", err)
	}
	select {
	case output := <-reads:
		if !bytes.Contains(output, []byte("marker")) {
			t.Fatalf("output %q", output)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the output was not drained")
	}
	if exited, err := core.WaitForProcessExitByBirth(pid, birth, 0); err != nil || !exited {
		t.Fatalf("process %d still running: exited=%v err=%v", pid, exited, err)
	}
}

func TestAcpSupervisorStripsGithubCredentialsCaseInsensitively(t *testing.T) {
	root := t.TempDir()
	for _, noGithubCredentials := range []bool{false, true} {
		excluded := []string{}
		if noGithubCredentials {
			excluded = []string{"gh_enterprise_token"}
		}
		var config core.WorkerLaunchConfig
		raw, err := json.Marshal(map[string]any{
			"session_id":     "test-session",
			"harness":        "codex",
			"bridge_command": "powershell.exe",
			"bridge_args": []string{"-NoProfile", "-NonInteractive", "-Command", strings.Join([]string{
				"$keys=@('GH_TOKEN','GITHUB_TOKEN','GH_ENTERPRISE_TOKEN',",
				"'GITHUB_ENTERPRISE_TOKEN'); ",
				"$values=$keys | ForEach-Object { ",
				"if ([Environment]::GetEnvironmentVariable($_)) {'present'} else {'unset'} }; ",
				"[Console]::Out.Write(($values -join '|'))",
			}, "")},
			"environment":           map[string]any{"Gh_Token": "spec-secret"},
			"excluded_environment":  excluded,
			"no_github_credentials": noGithubCredentials,
			"cwd":                   root,
			"execution_policy":      "configured_approvals",
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &config); err != nil {
			t.Fatal(err)
		}
		spec := worker.AcpSupervisorSpecFrom(&config)
		if noGithubCredentials {
			count := 0
			for _, name := range spec.ExcludedEnvironment {
				if strings.EqualFold(name, "gh_enterprise_token") {
					count++
				}
			}
			if count != 1 {
				t.Fatalf("excluded environment %v", spec.ExcludedEnvironment)
			}
		}
		specPath := filepath.Join(root, "credential-spec.json")
		windowsWriteJSON(t, specPath, spec)
		outputPath := filepath.Join(root, "credential-output.txt")
		output, err := os.Create(outputPath)
		if err != nil {
			t.Fatal(err)
		}
		command := exec.Command(workerExecutable, "worker", "acp-supervisor", "--spec", specPath)
		command.Env = append(os.Environ(),
			"GH_TOKEN=inherited-secret", "github_token=inherited-secret",
			"gh_enterprise_token=inherited-secret", "github_enterprise_token=inherited-secret")
		command.Stdout = output
		command.Stderr = os.Stderr
		stdin, err := command.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := core.SpawnChild(command); err != nil {
			t.Fatal(err)
		}
		reapChild(t, command)
		if err := waitWithDeadline(t, command, 20*time.Second, "supervisor"); err != nil {
			t.Fatalf("supervisor failed: %v", err)
		}
		stdin.Close()
		output.Close()
		expected := "unset|unset|present|present"
		if noGithubCredentials {
			expected = "unset|unset|unset|unset"
		}
		got, err := os.ReadFile(outputPath)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != expected {
			t.Fatalf("no_github_credentials=%v: %q, want %q", noGithubCredentials, got, expected)
		}
	}
}

func TestJobSetupFailureClearsStaleRecordsAndWritesExitRecord(t *testing.T) {
	root := t.TempDir()
	arguments := publishLaunchWithoutConfig(t, root)
	startup := filepath.Join(root, core.FencedWorkerStartupFile)
	exit := filepath.Join(root, core.FencedWorkerExitFile)
	if err := os.WriteFile(startup, []byte("stale startup"), 0o666); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exit, []byte("stale exit"), 0o666); err != nil {
		t.Fatal(err)
	}
	command := exec.Command(workerExecutable, arguments...)
	command.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_SUSPENDED}
	if err := core.SpawnChild(command); err != nil {
		t.Fatal(err)
	}
	reapChild(t, command)
	pid := uint32(command.Process.Pid)
	birth, err := core.ProcessBirthIdentity(pid)
	if err != nil {
		t.Fatal(err)
	}
	name, err := windows.UTF16PtrFromString(core.WorkerJobName(pid, birth))
	if err != nil {
		t.Fatal(err)
	}
	// A different kernel object with the future job name makes the worker's
	// job creation fail.
	event, err := windows.CreateEvent(nil, 0, 0, name)
	if err != nil {
		t.Fatalf("create competing named event: %v", err)
	}
	defer windows.CloseHandle(event)
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPTHREAD, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(snapshot)
	entry := windows.ThreadEntry32{Size: uint32(unsafe.Sizeof(windows.ThreadEntry32{}))}
	resumed := false
	for found := windows.Thread32First(snapshot, &entry); found == nil; found = windows.Thread32Next(snapshot, &entry) {
		if entry.OwnerProcessID != pid {
			continue
		}
		thread, err := windows.OpenThread(windows.THREAD_SUSPEND_RESUME, false, entry.ThreadID)
		if err != nil {
			t.Fatal(err)
		}
		_, err = windows.ResumeThread(thread)
		windows.CloseHandle(thread)
		if err != nil {
			t.Fatal(err)
		}
		resumed = true
		break
	}
	if !resumed {
		t.Fatal("worker primary thread not found")
	}
	if err := waitWithDeadline(t, command, 20*time.Second, "worker"); err == nil {
		t.Fatal("the worker succeeded without its job")
	}
	if _, err := os.Stat(startup); err == nil {
		t.Fatal("job setup must precede the startup record")
	}
	record, err := os.ReadFile(exit)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(record), "stale exit") {
		t.Fatalf("the stale exit record stayed: %s", record)
	}
	if !strings.Contains(string(record), "create worker job") {
		t.Fatalf("%s", record)
	}
}

func TestAcpSupervisorRejectsBridgeThatClosesStdoutWithoutExiting(t *testing.T) {
	root := t.TempDir()
	marker := filepath.Join(root, "bridge.pid")
	release := filepath.Join(root, "release")
	spec := filepath.Join(root, "spec.json")
	script := strings.Join([]string{
		core.TestPythonGate(t),
		"import os, time\n",
		"open(os.environ['MJ_BRIDGE_PID'], 'w').write(str(os.getpid()))\n",
		"wait_for_file(os.environ['MJ_BRIDGE_RELEASE'])\n",
		"os.close(1)\n",
		"time.sleep(60)\n",
	}, "")
	windowsWriteJSON(t, spec, map[string]any{
		"command":     "python.exe",
		"args":        []string{"-c", script},
		"environment": map[string]any{"MJ_BRIDGE_PID": marker, "MJ_BRIDGE_RELEASE": release},
		"cwd":         root,
	})
	command := exec.Command(workerExecutable, "worker", "acp-supervisor", "--spec", spec)
	stdin, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	command.Stderr = os.Stderr
	if err := core.SpawnChild(command); err != nil {
		t.Fatal(err)
	}
	reapChild(t, command)
	pid := waitForPID(t, marker, 10*time.Second, "bridge")
	birth, err := core.ProcessBirthIdentity(pid)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(release, []byte("release"), 0o666); err != nil {
		t.Fatal(err)
	}
	if err := waitWithDeadline(t, command, 20*time.Second, "supervisor"); err == nil {
		t.Fatal("bridge with closed stdout must fail")
	}
	if exited, err := core.WaitForProcessExitByBirth(pid, birth, 0); err != nil || !exited {
		t.Fatalf("process %d still running: exited=%v err=%v", pid, exited, err)
	}
}

func windowsWriteJSON(t *testing.T, path string, value any) {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o666); err != nil {
		t.Fatal(err)
	}
}

// Hard-won: #2253: OpenCode and Muse sessions on Windows missed the account's global mise configuration.
func TestWindowsHarnessReadsTheAccountsMiseDirectories(t *testing.T) {
	// The worker takes the account's environment from Windows, not from this
	// process.
	account, err := harnessinstall.Discover(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	profile, _ := core.LookupEnvironment(account, "USERPROFILE")
	targetHome := t.TempDir()
	for _, test := range []struct {
		name         string
		target       map[string]string
		config, data string
	}{
		{name: "account", target: map[string]string{"XDG_CONFIG_HOME": "", "XDG_DATA_HOME": "", "LOCALAPPDATA": targetHome},
			config: filepath.Join(profile, ".config", "mise"), data: filepath.Join(targetHome, "mise")},
		{name: "target directories", target: map[string]string{"XDG_CONFIG_HOME": filepath.Join(targetHome, "cfg"),
			"XDG_DATA_HOME": filepath.Join(targetHome, "data")},
			config: filepath.Join(targetHome, "cfg", "mise"), data: filepath.Join(targetHome, "data", "mise")},
		{name: "explicit directories", target: map[string]string{"XDG_CONFIG_HOME": filepath.Join(targetHome, "cfg"),
			"MISE_CONFIG_DIR": `E:\cfg`, "MISE_DATA_DIR": `E:\data`},
			config: `E:\cfg`, data: `E:\data`},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			staged := filepath.Join(root, "staged")
			home := filepath.Join(staged, "opencode")
			workerRoot := filepath.Join(root, "worker")
			store := filepath.Join(root, "worker-binaries")
			for _, directory := range []string{home, workerRoot} {
				if err := os.MkdirAll(directory, 0o777); err != nil {
					t.Fatal(err)
				}
			}
			// Windows launcher-preparation hashes hel.exe in workerRoot and
			// links session launchers from windows_worker_store.
			workerImage, err := os.ReadFile(workerExecutable)
			if err != nil {
				t.Fatal(err)
			}
			hel := filepath.Join(workerRoot, "hel.exe")
			if err := os.WriteFile(hel, workerImage, 0o700); err != nil {
				t.Fatal(err)
			}
			digest, err := workerstore.WindowsFileDigest(hel)
			if err != nil {
				t.Fatal(err)
			}
			storeEntry := filepath.Join(store, digest, "hel.exe")
			if err := os.MkdirAll(filepath.Dir(storeEntry), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Link(hel, storeEntry); err != nil {
				t.Fatal(err)
			}
			seen := filepath.Join(root, "seen")
			bridge := filepath.Join(root, "bridge.cmd")
			script := "@echo off\r\n(set XDG_CONFIG_HOME& set MISE_CONFIG_DIR& set MISE_DATA_DIR) >\"" + seen + "\"\r\n"
			if err := os.WriteFile(bridge, []byte(script), 0o666); err != nil {
				t.Fatal(err)
			}
			test.target["MJ_INSTANCE"] = "mise-windows-2253"
			config := filepath.Join(root, "launch.json")
			windowsWriteJSON(t, config, map[string]any{
				"session_id": "018f9dd2-a3b4-7c8d-9000-123456789abc", "harness": "open-code",
				"bridge_command": filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe"),
				"bridge_args":    []string{"/d", "/c", bridge},
				"environment": map[string]any{
					"XDG_CONFIG_HOME": staged, "XDG_DATA_HOME": filepath.Join(home, ".data"),
				},
				"target_environment":   test.target,
				"cwd":                  root,
				"execution_policy":     "configured_approvals",
				"harness_home":         home,
				"windows_worker_store": store,
			})
			command := exec.Command(workerExecutable, publishTestLaunch(t, workerRoot, config)...)
			var diagnostics bytes.Buffer
			command.Stderr = &diagnostics
			if err := core.SpawnChild(command); err != nil {
				t.Fatal(err)
			}
			reapChild(t, command)
			// The bridge exits at once, so the worker reports it and exits.
			_ = waitWithDeadline(t, command, 60*time.Second, "worker")
			got, err := os.ReadFile(seen)
			if err != nil {
				t.Fatalf("the harness never started: %v: %s", err, diagnostics.Bytes())
			}
			want := "XDG_CONFIG_HOME=" + staged + "\r\nMISE_CONFIG_DIR=" + test.config + "\r\nMISE_DATA_DIR=" + test.data + "\r\n"
			if string(got) != want {
				t.Fatalf("harness environment %q, want %q", got, want)
			}
		})
	}
}
