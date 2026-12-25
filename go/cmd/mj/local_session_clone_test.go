// A managed clone on the controller's own Windows machine, end to end: the
// real daemon, worker and stand-in harness create the clone, run the agent in
// it, suspend and resume it, and destroy it without touching the selected
// checkout.

package main

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestALocalWindowsSessionInAManagedCloneLeavesTheSelectedCheckoutAloneAndLeavesNothingWhenDestroyed(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("this fixture exercises a local Windows worker and its managed clone")
	}
	root := newTempRoot(t, "mj-local-clone-")
	data := filepath.Join(root, "data")
	config := filepath.Join(root, "config")
	project := filepath.Join(root, "project")
	tools := filepath.Join(root, "tools")
	harnessHome := filepath.Join(root, "kimi-home")
	mustMkdirAll(t, data, config, project, tools, harnessHome)
	storage := newDaemonStorage(t, root, config, data)
	worker := workerExecutable(t)
	localAppData := filepath.Join(root, "local-app-data")
	cache, err := core.ManagedHarnessCacheRoot(map[string]string{"LocalAppData": localAppData})
	if err != nil {
		t.Fatal(err)
	}
	install := core.ManagedHarnessInstallDir(cache, core.HarnessKindKimi)
	bin := filepath.Join(install, "bin")
	mustMkdirAll(t, bin)
	installStandInHarness(t, bin)
	receipt, err := json.Marshal(core.ManagedHarnessManifestForHarness(core.HarnessKindKimi))
	if err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(install, core.ManifestFile), receipt, 0o644)
	mustWrite(t, filepath.Join(install, core.LeaseFile), nil, 0o644)

	mustMkdirAll(t, filepath.Join(project, "nested"))
	mustWrite(t, filepath.Join(project, "nested", "file.txt"), []byte("base\n"), 0o666)
	for _, args := range [][]string{
		{"init", "-q"},
		{"-c", "user.name=Mjolnir Test", "-c", "user.email=test@example.invalid", "add", "nested/file.txt"},
		{"-c", "user.name=Mjolnir Test", "-c", "user.email=test@example.invalid", "commit", "-q", "-m", "start"},
	} {
		command := exec.Command("git", args...)
		command.Dir = project
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, output)
		}
	}
	path := strings.Join([]string{tools, filepath.Join(os.Getenv("SystemRoot"), "System32")}, string(os.PathListSeparator))
	quoted := func(text string) string {
		encoded, err := json.Marshal(text)
		if err != nil {
			t.Fatal(err)
		}
		return string(encoded)
	}
	mustWrite(t, filepath.Join(config, "config.toml"), []byte(`version = 1

[phone]
enabled = false

[profiles.stand-in]
kind = "kimi"
home = `+quoted(harnessHome)+`
environment = { PATH = `+quoted(path)+`, LocalAppData = `+quoted(localAppData)+` }
`), 0o666)
	if _, err := store.CreateWorkspaceAt(filepath.Join(data, "mj.sqlite3"), "Local"); err != nil {
		t.Fatal(err)
	}

	mj := func(args ...string) core.ProcessOutput {
		t.Helper()
		command := mjCommand(t, append([]string{"--instance", "local-clone"}, args...)...)
		ownTestDaemons(command)
		agentIsolationUnder(t, root).apply(command)
		setEnv(command, "LocalAppData", localAppData)
		setEnv(command, "MJ_DATA_DIR", data)
		setEnv(command, "MJ_CONFIG_DIR", config)
		setEnv(command, "MJOLNIR_NO_UPDATE_CHECK", "1")
		setEnv(command, "MJ_WORKER_BINARY", worker)
		return runCaptured(t, command)
	}
	succeed := func(args ...string) []byte {
		t.Helper()
		output := mj(args...)
		if !output.Status.Success() {
			t.Fatalf("mj %s failed: %s\n%s", strings.Join(args, " "), output.Status, output.Stderr)
		}
		return output.Stdout
	}

	var created struct {
		SessionID string `json:"session_id"`
	}
	if err := json.Unmarshal(succeed("new", "--workspace", "Local", "--profile", "stand-in", "--target", "localhost",
		"--project-directory", project, "--subagents", "none", "--title", "Local clone session", "--json"), &created); err != nil {
		t.Fatal(err)
	}
	session := created.SessionID
	workerRoot := core.DataLayoutAt(data).WorkerRoot(session)
	cloneRoot := filepath.Join(project, ".mj", "clones", session)
	t.Cleanup(func() {
		if t.Failed() {
			logWorkerRoot(t, workerRoot)
			logLaunchDiagnostics(t, filepath.Join(data, "diagnostics"))
		}
	})

	waitUntilState := func(what string, wantRunning bool, wantStopped bool) {
		t.Helper()
		deadline := time.Now().Add(localSessionWait)
		for {
			var view struct {
				State  string  `json:"state"`
				IsIdle bool    `json:"is_idle"`
				Error  *string `json:"error"`
			}
			output := mj("sessions", "--session", session, "--json")
			if output.Status.Success() {
				if err := json.Unmarshal(output.Stdout, &view); err != nil {
					t.Fatalf("read the session: %v: %s", err, output.Stdout)
				}
				if view.Error != nil {
					t.Fatalf("%s: the session failed in state %s: %s", what, view.State, *view.Error)
				}
				if wantRunning && view.State == "running" && view.IsIdle {
					return
				}
				if wantStopped && (view.State == "stopped" || view.State == "suspended") {
					return
				}
			}
			if !time.Now().Before(deadline) {
				t.Fatalf("%s: the session did not reach the expected state: %s\n%s", what, output.Stdout, output.Stderr)
			}
			time.Sleep(250 * time.Millisecond)
		}
	}
	answer := func(prompt string) {
		t.Helper()
		var waited struct {
			Outcome      string  `json:"outcome"`
			FinalMessage *string `json:"final_message"`
		}
		if err := json.Unmarshal(succeed("prompt", "--session", session, "--timeout", "180", "--json", prompt), &waited); err != nil {
			t.Fatal(err)
		}
		if waited.Outcome != "finished" || waited.FinalMessage == nil ||
			!strings.Contains(*waited.FinalMessage, standInReplyPrefix) || !strings.Contains(*waited.FinalMessage, prompt) {
			t.Fatalf("the turn for %q ended as %+v", prompt, waited)
		}
	}
	selectedStatus := func() string {
		t.Helper()
		command := exec.Command("git", "-C", project, "status", "--porcelain")
		output, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("git status: %v\n%s", err, output)
		}
		return strings.TrimSpace(string(output))
	}

	waitUntilState("after create", true, false)
	if info, err := os.Stat(cloneRoot); err != nil || !info.IsDir() {
		t.Fatalf("the managed clone was not created: %v", err)
	}
	pid := workerPID(t, workerRoot)
	answer("write-file nested/file.txt")
	edited, err := os.ReadFile(filepath.Join(cloneRoot, "nested", "file.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(edited) != "changed by stand-in\n" {
		t.Fatalf("the clone file = %q", edited)
	}
	selected, err := os.ReadFile(filepath.Join(project, "nested", "file.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(selected) != "base\n" {
		t.Fatalf("the selected checkout's file = %q, want base", selected)
	}
	if status := selectedStatus(); status != "" {
		t.Fatalf("the selected checkout changed: %s", status)
	}

	succeed("daemon", "restart")
	waitUntilState("after the daemon restart", true, false)
	if after := workerPID(t, workerRoot); after != pid {
		t.Fatalf("the daemon restart replaced the worker: pid %d, then %d", pid, after)
	}
	answer("hello again after a daemon restart")

	// The stand-in Kimi harness writes no Kimi task journal, so its provider
	// background-task inventory stays unsynchronized; --interrupt lets the
	// suspend proceed without waiting for an inventory that will never arrive.
	succeed("suspend", "--session", session, "--interrupt", "--json")
	waitUntilState("after suspend", false, true)
	if _, err := os.Lstat(cloneRoot); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the suspended clone still exists: %v", err)
	}
	succeed("resume", "--session", session, "--json")
	waitUntilState("after resume", true, false)
	restored, err := os.ReadFile(filepath.Join(cloneRoot, "nested", "file.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(restored) != "changed by stand-in\n" {
		t.Fatalf("the resumed clone file = %q", restored)
	}
	resumedPID := workerPID(t, workerRoot)
	answer("hello after resume")

	succeed("destroy", "--session", session, "--json")
	destroyDeadline := time.Now().Add(localSessionWait)
	for {
		listing := mj("sessions", "--all", "--json")
		listed := !listing.Status.Success() || strings.Contains(string(listing.Stdout), session)
		_, cloneErr := os.Lstat(cloneRoot)
		_, rootErr := os.Lstat(workerRoot)
		if !listed && errors.Is(cloneErr, fs.ErrNotExist) && errors.Is(rootErr, fs.ErrNotExist) {
			break
		}
		if !time.Now().Before(destroyDeadline) {
			t.Fatalf("the destroy did not finish: session listed %v, clone %v, worker root %v", listed, cloneErr, rootErr)
		}
		time.Sleep(250 * time.Millisecond)
	}
	deadline := time.Now().Add(10 * time.Second)
	for client.ProcessIsAlive(resumedPID) {
		if !time.Now().Before(deadline) {
			t.Fatalf("the worker %d outlived its session", resumedPID)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if status := selectedStatus(); status != "" {
		t.Fatalf("the selected checkout changed after destroy: %s", status)
	}
	selected, err = os.ReadFile(filepath.Join(project, "nested", "file.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(selected) != "base\n" {
		t.Fatalf("the selected checkout's file = %q, want base", selected)
	}
	storage.close()
}
