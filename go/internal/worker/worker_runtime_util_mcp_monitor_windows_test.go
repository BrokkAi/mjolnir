//go:build windows

package worker

import (
	"bufio"
	"context"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestWindowsMonitorRunsGitBashInOwnedJob(t *testing.T) {
	environment := map[string]string{}
	for _, item := range os.Environ() {
		if key, value, ok := strings.Cut(item, "="); ok {
			environment[key] = value
		}
	}
	command, err := utilMCPMonitorCommand(environment, `printf '%070000d' 0`)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.EqualFold(filepath.Base(command.Path), "bash.exe") {
		t.Fatalf("shell = %s", command.Path)
	}
	stdout, stderr, job, err := startUserShell(t.Context(), command)
	if err != nil {
		t.Fatal(err)
	}
	defer stdout.Close()
	defer stderr.Close()
	defer job.Close()
	out, err := io.ReadAll(stdout)
	if err != nil {
		t.Fatal(err)
	}
	if err := command.Wait(); err != nil {
		t.Fatal(err)
	}
	if len(out) != 70000 || strings.Trim(string(out), "0") != "" {
		t.Fatalf("output length %d", len(out))
	}
}

func TestWindowsMonitorStopsItsChildProcess(t *testing.T) {
	environment := map[string]string{}
	for _, item := range os.Environ() {
		if key, value, ok := strings.Cut(item, "="); ok {
			environment[key] = value
		}
	}
	command, err := utilMCPMonitorCommand(environment, `"$BASH" -c 'read -r pid < /proc/self/winpid; printf "%s\n" "$pid"; while :; do :; done' & wait`)
	if err != nil {
		t.Fatal(err)
	}
	stdout, stderr, job, err := startUserShell(t.Context(), command)
	if err != nil {
		t.Fatal(err)
	}
	defer stdout.Close()
	defer stderr.Close()
	defer job.Close()
	type result struct {
		text string
		err  error
	}
	line := make(chan result, 1)
	go func() { text, err := bufio.NewReader(stdout).ReadString('\n'); line <- result{text, err} }()
	var text string
	select {
	case got := <-line:
		if got.err != nil {
			t.Fatal(got.err)
		}
		text = got.text
	case <-time.After(10 * time.Second):
		t.Fatal("monitor did not report its child")
	}
	pid, err := strconv.ParseUint(strings.TrimSpace(text), 10, 32)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := windows.CloseHandle(handle); err != nil {
			t.Errorf("close process handle: %v", err)
		}
	}()
	wait, closeGroup := monitorProcess(command, job)
	closeGroup(true)
	if err := wait(); err == nil || command.ProcessState == nil || command.ProcessState.ExitCode() != 1 {
		t.Fatalf("stopped monitor exit = %v, %v, want code 1", command.ProcessState, err)
	}
	status, err := windows.WaitForSingleObject(handle, 5000)
	if err != nil || status != windows.WAIT_OBJECT_0 {
		t.Fatalf("monitor child did not stop: status=%d err=%v", status, err)
	}
}

func TestWindowsMonitorReportsMissingGitBash(t *testing.T) {
	t.Setenv("PATH", "")
	_, err := utilMCPMonitorCommand(map[string]string{}, "echo hello")
	if err == nil || !strings.Contains(err.Error(), "Git for Windows bash") {
		t.Fatalf("missing Git Bash error = %v", err)
	}
}

func TestWindowsGitBashFindsExecutableOnPath(t *testing.T) {
	path, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// Not one of the launchers' names: this test binary run as gh.exe is the
	// gh launcher (TestMain), which reads its settings and never lists tests.
	directory := t.TempDir()
	if err := os.Link(path, filepath.Join(directory, "mjprobe.exe")); err != nil {
		t.Fatal(err)
	}
	environment := map[string]string{}
	for _, item := range os.Environ() {
		if key, value, ok := strings.Cut(item, "="); ok {
			environment[key] = value
		}
	}
	for key := range environment {
		if strings.EqualFold(key, "PATH") {
			delete(environment, key)
		}
	}
	environment["PATH"] = directory + string(os.PathListSeparator) + os.Getenv("PATH")
	command, err := utilMCPMonitorCommand(environment, `command -v mjprobe; mjprobe -test.list '^TestWindowsMonitorReportsMissingGitBash$'`)
	if err != nil {
		t.Fatal(err)
	}
	output, err := core.RunWithInput(command, nil)
	if err != nil || !output.Status.Success() {
		t.Fatalf("Git Bash mjprobe lookup: %v: %s", err, output.Stderr)
	}
	if !strings.Contains(string(output.Stdout), "mjprobe") || !strings.Contains(string(output.Stdout), "TestWindowsMonitorReportsMissingGitBash") {
		t.Fatalf("Git Bash did not find and execute mjprobe.exe: %s", output.Stdout)
	}
}

func TestWindowsMonitorUsesSessionPath(t *testing.T) {
	path := os.Getenv("PATH")
	if path == "" {
		t.Fatal("test worker has no Git PATH")
	}
	decoy := t.TempDir()
	// With PATHEXT=.CMD, appending an extension would pick this over git.exe.
	if err := os.WriteFile(filepath.Join(decoy, "git.exe.cmd"), []byte("@exit /b 1\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", "")
	command, err := utilMCPMonitorCommand(map[string]string{
		"Path":          decoy + string(os.PathListSeparator) + path,
		"PATHEXT":       ".CMD",
		"GIT_EXEC_PATH": filepath.Join(decoy, "bogus", "git-core"),
	}, "echo ok")
	if err != nil {
		t.Fatalf("Git on session PATH was not found: %v", err)
	}
	if !strings.EqualFold(filepath.Base(command.Path), "bash.exe") || strings.HasPrefix(strings.ToLower(command.Path), strings.ToLower(decoy)) {
		t.Fatalf("monitor shell = %s, want Git for Windows bash.exe", command.Path)
	}
	t.Setenv("PATH", path)
	if _, err := utilMCPMonitorCommand(map[string]string{"PATH": t.TempDir()}, "echo ok"); err == nil || !strings.Contains(err.Error(), "Git for Windows bash") {
		t.Fatalf("Git outside session PATH was accepted: %v", err)
	}
}

func TestWindowsBlockedMonitorResolutionDoesNotBlockStopOrCheckpoint(t *testing.T) {
	root := core.ShortTempDir(t)
	relay, err := openRelay(t, root, "monitor-resolution", "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	environment := map[string]string{}
	for _, item := range os.Environ() {
		if key, value, ok := strings.Cut(item, "="); ok {
			environment[key] = value
		}
	}
	cell := NewRelayCell(relay)
	guard, err := utilMCPStartService(root, root, environment, core.HarnessKindCodex, false, nil, cell, newDispatchWakeChannel())
	if err != nil {
		t.Fatal(err)
	}
	defer guard.Shutdown()
	arguments := jsonvalue.Object{{Key: "description", Value: "test"}, {Key: "command", Value: "while :; do :; done"}, {Key: "persistent", Value: true}}
	first, err := utilMCPMonitorStart(guard.service.ctx, guard.service, arguments)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := first.(jsonvalue.Object).Get("task_id")
	gate := &utilMCPMonitorGate{reached: make(chan struct{}), release: make(chan struct{})}
	guard.service.monitorBeforeResolveMu.Lock()
	guard.service.monitorBeforeResolve = gate
	guard.service.monitorBeforeResolveMu.Unlock()
	started := make(chan error, 1)
	go func() { _, err := utilMCPMonitorStart(guard.service.ctx, guard.service, arguments); started <- err }()
	select {
	case <-gate.reached:
	case <-time.After(10 * time.Second):
		close(gate.release)
		t.Fatal("resolution did not start")
	}
	// The blocked lookup holds no checkpoint admission.
	cell.mutationGate.mu.Lock()
	inFlight := cell.mutationGate.inFlight
	cell.mutationGate.mu.Unlock()
	if inFlight != 0 {
		t.Errorf("shell lookup held %d checkpoint admissions", inFlight)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, stopErr := utilMCPMonitorStop(ctx, guard.service, id.(string))
	close(gate.release)
	startErr := <-started
	if stopErr != nil {
		t.Fatalf("stop while resolution blocked: %v", stopErr)
	}
	if startErr == nil {
		t.Fatal("closed resolver gate unexpectedly started a monitor")
	}
}
