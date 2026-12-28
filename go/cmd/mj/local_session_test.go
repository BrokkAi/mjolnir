// A session on the controller's own machine, run end to end: the real `mj`,
// its daemon in an isolated instance, the real worker and a stand-in harness
// (stand_in_harness_test.go). On Windows this is the local Windows session of
// .agents/plans/windows-local-sessions.md: the worker is a native Windows
// worker, staged, launched, probed, connected and removed without a shell.

package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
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
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// localSessionWait bounds each wait for the session to change state. It is a
// hang guard: a worker, its harness and a daemon start on a loaded runner.
const localSessionWait = 3 * time.Minute

type localSession struct {
	root, data, workerRoot, session, project string
	storage                                  *daemonStorage
	mj                                       func(...string) core.ProcessOutput
	succeed                                  func(...string) []byte
	waitUntilRunning                         func(string)
	wait                                     func(string, string)
	answer                                   func(string)
	hook                                     *string
}

func newLocalSession(t *testing.T, setup func(root, project string) (string, string)) localSession {
	t.Helper()
	return newLocalSessionWithOwner(t, setup, nil)
}

func newLocalSessionWithOwner(t *testing.T, setup func(root, project string) (string, string), owner *child) localSession {
	t.Helper()
	root := newTempRoot(t, "mj-local-session-")
	data := filepath.Join(root, "data")
	config := filepath.Join(root, "config")
	project := filepath.Join(root, "project")
	tools := filepath.Join(root, "tools")
	harnessHome := filepath.Join(root, "kimi-home")
	mustMkdirAll(t, data, config, project, tools, harnessHome)
	storage := newDaemonStorage(t, root, config, data)
	worker := workerExecutable(t)
	localAppData := filepath.Join(root, "local-app-data")
	cacheHome := filepath.Join(root, "cache")
	cache, err := core.ManagedHarnessCacheRoot(map[string]string{"LocalAppData": localAppData, "XDG_CACHE_HOME": cacheHome})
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

	hook := ""
	if setup != nil {
		project, hook = setup(root, project)
	} else {
		for _, args := range [][]string{
			{"init", "-q"},
			{"-c", "user.name=Mjolnir Test", "-c", "user.email=test@example.invalid", "commit", "-q", "--allow-empty", "-m", "start"},
		} {
			command := exec.Command("git", args...)
			command.Dir = project
			if output, err := command.CombinedOutput(); err != nil {
				t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, output)
			}
		}
	}
	path := os.Getenv("PATH")
	if runtime.GOOS == "windows" && setup == nil {
		// The managed cache supplies the stand-in; PATH contains system programs.
		path = strings.Join([]string{tools, filepath.Join(os.Getenv("SystemRoot"), "System32")}, string(os.PathListSeparator))
	}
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
environment = { PATH = `+quoted(path)+`, LocalAppData = `+quoted(localAppData)+`, XDG_CACHE_HOME = `+quoted(cacheHome)+` }
`), 0o666)
	if _, err := store.CreateWorkspaceAt(filepath.Join(data, "mj.sqlite3"), "Local"); err != nil {
		t.Fatal(err)
	}

	mj := func(args ...string) core.ProcessOutput {
		t.Helper()
		command := mjCommand(t, append([]string{"--instance", "local-session"}, args...)...)
		ownTestDaemons(command)
		if owner != nil {
			setEnv(command, daemonOwnerEnv, fmt.Sprint(owner.id()))
		}
		agentIsolationUnder(t, root).apply(command)
		setEnv(command, "LocalAppData", localAppData)
		setEnv(command, "XDG_CACHE_HOME", cacheHome)
		if hook != "" {
			setEnv(command, "MJ_CHAOS_ISOLATED", "1")
			setEnv(command, "MJ_TEST_HOOK", hook)
			setEnv(command, "MJ_TEST_HOOK_DIR", root)
		}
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
		"--project-directory", project, "--subagents", "none", "--title", "Local session", "--json"), &created); err != nil {
		t.Fatal(err)
	}
	session := created.SessionID
	workerRoot := core.DataLayoutAt(data).WorkerRoot(session)
	t.Cleanup(func() {
		if t.Failed() {
			logWorkerRoot(t, workerRoot)
			logLaunchDiagnostics(t, filepath.Join(data, "diagnostics"))
		}
	})

	wait := func(state, what string) {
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
				if view.Error != nil && !(state == "suspended" && view.State == state) {
					t.Fatalf("%s: the session failed in state %s: %s", what, view.State, *view.Error)
				}
				if view.State == state && (state != "running" || view.IsIdle) {
					return
				}
			}
			if !time.Now().Before(deadline) {
				t.Fatalf("%s: the session did not become %s: %s\n%s", what, state, output.Stdout, output.Stderr)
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

	waitUntilRunning := func(what string) { wait("running", what) }
	waitUntilRunning("after create")

	return localSession{root, data, workerRoot, session, project, storage, mj, succeed, waitUntilRunning, wait, answer, &hook}
}

func TestALocalWindowsSessionAnswersSurvivesADaemonRestartAndLeavesNothingWhenDestroyed(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("this fixture exercises a local Windows worker and its managed cache")
	}
	local := newLocalSession(t, nil)
	data, workerRoot, session := local.data, local.workerRoot, local.session
	mj, succeed, waitUntilRunning, answer := local.mj, local.succeed, local.waitUntilRunning, local.answer
	pid := workerPID(t, workerRoot)

	// Profile discovery runs on this Windows machine through its local worker,
	// not as a refusal that this machine runs no local worker.
	var apiInfo struct {
		BaseURL string `json:"base_url"`
	}
	if err := json.Unmarshal(succeed("api-info", "--json"), &apiInfo); err != nil {
		t.Fatal(err)
	}
	token, err := os.ReadFile(filepath.Join(data, "api-token"))
	if err != nil {
		t.Fatal(err)
	}
	discoveryRequest, err := http.NewRequest(http.MethodGet, apiInfo.BaseURL+"/profiles/stand-in/config", nil)
	if err != nil {
		t.Fatal(err)
	}
	discoveryRequest.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	discoveryResponse, err := (&http.Client{Transport: &http.Transport{Proxy: nil}}).Do(discoveryRequest)
	if err != nil {
		t.Fatal(err)
	}
	discoveryBody, err := io.ReadAll(discoveryResponse.Body)
	discoveryResponse.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if discoveryResponse.StatusCode != http.StatusOK {
		t.Fatalf("profile discovery on Windows failed: %s: %s", discoveryResponse.Status, discoveryBody)
	}
	var discovered struct {
		Models []json.RawMessage `json:"models"`
	}
	if err := json.Unmarshal(discoveryBody, &discovered); err != nil {
		t.Fatalf("profile discovery on Windows returned %s: %v", discoveryBody, err)
	}
	if discovered.Models == nil {
		t.Fatalf("profile discovery on Windows returned no model list: %s", discoveryBody)
	}

	answer("hello from a local session")

	// The worker owns the turn and runs on without the daemon: a restarted
	// daemon finds the same worker, with the session running again, and the
	// session answers a second prompt through it.
	succeed("daemon", "restart")
	waitUntilRunning("after the daemon restart")
	if after := workerPID(t, workerRoot); after != pid {
		t.Fatalf("the daemon restart replaced the worker: pid %d, then %d", pid, after)
	}
	if !client.ProcessIsAlive(pid) {
		t.Fatalf("the worker %d did not outlive the daemon restart", pid)
	}
	answer("hello again after a daemon restart")

	succeed("destroy", "--session", session, "--json")
	// `mj destroy` answers once the daemon has accepted it, so the session
	// and its worker root go away afterwards. The fixture's daemon must not
	// stop before they do.
	destroyDeadline := time.Now().Add(localSessionWait)
	for {
		listing := mj("sessions", "--all", "--json")
		listed := !listing.Status.Success() || strings.Contains(string(listing.Stdout), session)
		_, rootErr := os.Lstat(workerRoot)
		if !listed && errors.Is(rootErr, fs.ErrNotExist) {
			break
		}
		if !time.Now().Before(destroyDeadline) {
			t.Fatalf("the destroy did not finish: session listed %v, worker root %s: %v", listed, workerRoot, rootErr)
		}
		time.Sleep(250 * time.Millisecond)
	}
	deadline := time.Now().Add(10 * time.Second)
	for client.ProcessIsAlive(pid) {
		if !time.Now().Before(deadline) {
			t.Fatalf("the worker %d outlived its session", pid)
		}
		time.Sleep(50 * time.Millisecond)
	}
	local.storage.close()
}

// A session that started on a branch with no commit keeps comparing with the empty
// tree after it makes the first one.
func TestASessionStartedBeforeTheFirstCommitStillShowsItsChangesAfterIt(t *testing.T) {
	git := func(project string, args ...string) string {
		t.Helper()
		command := exec.Command("git", append([]string{"-c", "user.name=Mjolnir Test", "-c", "user.email=test@example.invalid"}, args...)...)
		command.Dir = project
		output, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, output)
		}
		return strings.TrimSpace(string(output))
	}
	local := newLocalSession(t, func(_, project string) (string, string) {
		git(project, "init", "-q")
		return project, ""
	})
	mustWrite(t, filepath.Join(local.project, "first.txt"), []byte("one\n"), 0o666)
	git(local.project, "add", "first.txt")
	git(local.project, "commit", "-q", "-m", "first")

	var diff struct {
		Base         string `json:"base"`
		Head         string `json:"head"`
		TrackedFiles []struct {
			Path string `json:"path"`
		} `json:"tracked_files"`
	}
	if err := json.Unmarshal(local.succeed("diff", "--session", local.session, "--json"), &diff); err != nil {
		t.Fatal(err)
	}
	if diff.Base != "" || diff.Head != git(local.project, "rev-parse", "HEAD") || len(diff.TrackedFiles) != 1 || diff.TrackedFiles[0].Path != "first.txt" {
		t.Fatalf("diff = %+v", diff)
	}
	if patch := local.succeed("export", "--session", local.session, "--kind", "patch"); !strings.Contains(string(patch), "+one\n") {
		t.Fatalf("patch = %s", patch)
	}
	record := filepath.Join(local.project, ".git", "mj", "sessions", local.session, "launch")
	if _, err := os.Stat(record); err != nil {
		t.Fatal(err)
	}

	local.succeed("destroy", "--session", local.session, "--json")
	deadline := time.Now().Add(localSessionWait)
	for {
		if _, err := os.Stat(record); errors.Is(err, fs.ErrNotExist) {
			break
		}
		if !time.Now().Before(deadline) {
			t.Fatal("the destroy left the session's launch record in the checkout")
		}
		time.Sleep(250 * time.Millisecond)
	}
	for listed := true; listed; {
		listing := local.mj("sessions", "--all", "--json")
		listed = !listing.Status.Success() || strings.Contains(string(listing.Stdout), local.session)
		if listed && !time.Now().Before(deadline) {
			t.Fatal("the destroy did not finish")
		}
	}
	local.storage.close()
}

// A detached launch can first run after the daemon has died and worker
// stop has observed an unlocked root. Run it before close removes the root.
func TestFixtureDelayedWorkerLaunch(t *testing.T) {
	for _, scenario := range []string{"owner exited", "fixture closed"} {
		t.Run(scenario, func(t *testing.T) {
			storage := upgradeStorage(t)
			root := core.DataLayoutAt(storage.data).WorkerRoot("delayed")
			settings := []byte(`{"session_id":"018f9dd2-a3b4-7c8d-9000-123456789abc","harness":"codex","bridge_command":"codex-acp","bridge_args":[],"environment":{},"cwd":"/workspace","execution_policy":"configured_approvals"}`)
			result, err := worker.PublishSettingsLaunch(root, 0, "", "worker-owner-delayed", mjExecutable(t).workerBuildID(), settings, fmt.Sprintf("%x", sha256.Sum256(settings)))
			if err != nil || result != worker.LaunchPublished {
				t.Fatalf("publish: %s %v", result, err)
			}
			record, err := worker.ReadLaunchRecord(root)
			if err != nil {
				t.Fatal(err)
			}
			// Fail fast after acceptance even on a broken build.
			mustWrite(t, record.BootInputs, []byte("{"), 0600)
			command := ownTestDaemons(newCommand(workerExecutable(t), "worker", "run", "--root", root, "--config", record.BootInputs, "--launch-id", record.OperationID, "--launch-revision", fmt.Sprint(record.Revision)))
			run := func() error {
				output := runCaptured(t, command)
				after, err := worker.ReadLaunchRecord(root)
				if err != nil {
					return err
				}
				if after.State == worker.LaunchAccepted || output.Status.Success() {
					t.Errorf("delayed worker: launch %s, %s: %s", after.State, output.Status, output.Stderr)
				}
				return nil
			}
			if scenario == "owner exited" {
				owner := spawn(t, mjCommand(t, "--version"))
				owner.wait()
				setEnv(command, daemonOwnerEnv, fmt.Sprint(owner.id()))
				if err := run(); err != nil {
					t.Fatal(err)
				}
			} else {
				storage.onceStopped(run)
				storage.close()
			}
		})
	}
}

func TestLocalWorkerExitsWhenDaemonOwnerDies(t *testing.T) {
	if os.Getenv(rerunVariable) == "1" {
		time.Sleep(localSessionWait)
		return
	}
	t.Parallel()
	owner := spawn(t, rerunTest(t, t.Name()))
	local := newLocalSessionWithOwner(t, nil, owner)
	var job uint32
	if runtime.GOOS == "linux" || runtime.GOOS == "darwin" {
		local.answer("start-background-job")
		data, err := os.ReadFile(filepath.Join(local.workerRoot, "profile", "background-pid"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fmt.Sscan(string(data), &job); err != nil {
			t.Fatal(err)
		}
		process, err := os.FindProcess(int(job))
		if err != nil || !client.ProcessIsAlive(job) {
			t.Fatalf("expected live background job %d: %v", job, err)
		}
		t.Cleanup(func() {
			if client.ProcessIsAlive(job) {
				_ = process.Kill()
			}
			_ = process.Release()
		})
	} else {
		local.answer("before owner death")
	}
	pid := workerPID(t, local.workerRoot)
	body, err := os.ReadFile(filepath.Join(local.workerRoot, "profile", "stand-in-pids"))
	if err != nil {
		t.Fatal(err)
	}
	var supervisor, harness uint32
	if _, err := fmt.Sscan(string(body), &supervisor, &harness); err != nil {
		t.Fatal(err)
	}
	if owner.tryWait() != nil || !client.ProcessIsAlive(pid) || !client.ProcessIsAlive(supervisor) || !client.ProcessIsAlive(harness) {
		t.Fatal("expected a live owner, worker, supervisor and harness before owner death")
	}

	// Check before fixture teardown can stop the worker itself.
	owner.kill()
	waitForDaemonExit(t, func() bool {
		return !client.ProcessIsAlive(pid) && !client.ProcessIsAlive(supervisor) && !client.ProcessIsAlive(harness)
	}, "local worker tree outlived the daemon owner")
	if job != 0 {
		waitUntil(t, time.Now().Add(worker.TermGrace+10*time.Second), 20*time.Millisecond, func() bool {
			return !client.ProcessIsAlive(job)
		}, "detached job %d outlived the fixture worker", job)
	}
}

// A worker outlives its daemon, so the fixture's teardown has to stop it
// before it removes the storage the worker runs in.
func TestFixtureTeardownStopsALocalWorkerBeforeRemovingItsStorage(t *testing.T) {
	t.Parallel()
	local := newLocalSession(t, nil)
	worker := workerExecutable(t)
	liveness := ""
	// afterStop runs once the daemon has stopped, just before the storage is
	// removed.
	local.storage.onceStopped(func() error {
		output, err := core.RunWithInput(newCommand(worker, "worker", "liveness", "--root", local.workerRoot), nil)
		if err != nil {
			return err
		}
		if !output.Status.Success() {
			return fmt.Errorf("worker liveness: %s: %s", output.Status, output.Stderr)
		}
		liveness = strings.TrimSpace(string(output.Stdout))
		return nil
	})
	local.storage.close()
	if liveness != "dead" {
		t.Fatalf("the worker was %q when its storage was about to be removed", liveness)
	}
}

// installStandInHarness puts this test binary into tools under the stand-in
// harness's program name.
func installStandInHarness(t *testing.T, tools string) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	name := standInHarnessProgram
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	destination := filepath.Join(tools, name)
	if err := os.Link(self, destination); err == nil {
		return
	}
	contents, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	mustWrite(t, destination, contents, 0o755)
}

// workerPID is the pid the running worker recorded in its root.
func workerPID(t *testing.T, workerRoot string) uint32 {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(workerRoot, core.WorkerStartupFile))
	if err != nil {
		t.Fatal(err)
	}
	var record struct {
		Pid *uint32 `json:"pid"`
	}
	if err := json.Unmarshal(body, &record); err != nil || record.Pid == nil {
		t.Fatalf("read the worker's startup record: %v: %s", err, body)
	}
	return *record.Pid
}

// logLaunchDiagnostics logs the diagnostics the daemon saved for a failed
// launch. They outlive the worker root, which a failed launch removes.
func logLaunchDiagnostics(t *testing.T, directory string) {
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Logf("diagnostics %s: %v", directory, err)
		return
	}
	for _, entry := range entries {
		if tail, err := fileTail(filepath.Join(directory, entry.Name()), 16384); err == nil {
			t.Logf("diagnostic %s:\n%s", entry.Name(), tail)
		}
	}
}

// logWorkerRoot logs what a failed test's worker root holds, and its logs.
func logWorkerRoot(t *testing.T, workerRoot string) {
	entries, err := os.ReadDir(workerRoot)
	if err != nil {
		t.Logf("worker root %s: %v", workerRoot, err)
		return
	}
	for _, entry := range entries {
		t.Logf("worker root entry: %s", entry.Name())
		name := entry.Name()
		if strings.HasSuffix(name, ".log") || name == core.WorkerExitFile || name == core.WorkerStartupFile {
			if tail, err := fileTail(filepath.Join(workerRoot, name), 16384); err == nil {
				t.Logf("%s:\n%s", name, tail)
			}
		}
	}
}
