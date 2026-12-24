// Port of the tests in mj-worker/src/worker_runtime/project_tools.rs.
//
// Unix only: a Windows worker installs no project tools, it drops the
// launch's recipe roots (worker_runtime_project_tools_windows.go; #1964).

//go:build unix

package worker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestFailingProjectRecipeRecordsNoticeAndContinuesPreparation(t *testing.T) {
	root := t.TempDir()
	checkout := filepath.Join(root, "checkout")
	bin := filepath.Join(root, "bin")
	for _, directory := range []string{checkout, bin} {
		if err := os.MkdirAll(directory, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(checkout, "mise.toml"), []byte("[tools]\nmissing = '1'\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mise := filepath.Join(bin, "mise")
	// More than 64KB catches pipe truncation/deadlocks; both streams belong
	// in the log even when installation exits unsuccessfully.
	if err := os.WriteFile(mise, []byte("#!/bin/sh\n/usr/bin/head -c 131072 /dev/zero\nprintf 'recipe failed\\n' >&2\nexit 42\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	relay := preparationTestRelay(t, root)
	status := async.NewWatchCell(preparationSnapshot{})
	config := launchConfig(root)
	if config.Environment == nil {
		config.Environment = map[string]string{}
	}
	config.Environment["PATH"] = bin
	config.Environment["MISE_DATA_DIR"] = filepath.Join(root, "mise")
	// A recipe that cannot be read is left for mise to report. Only one that
	// does not answer refuses the launch.
	reads := launchPreparationReads()
	reads.readFile = func(string) ([]byte, error) { return nil, os.ErrPermission }
	_, install, err := prepareProjectTools(context.Background(), root, []string{checkout}, &config, map[string]string{}, status, relay, reads)
	if err != nil {
		t.Fatal(err)
	}
	// mise failing its status commands falls back to naming the recipe
	// files; the installation then runs after preparation returns.
	if install == nil {
		t.Fatal("installation planned")
	}
	install.run(context.Background(), root, relay)
	relay.Write(func(guard *DurableRelay) {

		payload, err := guard.DrainMailbox("PostToolBatch", nil)
		if err != nil {
			t.Fatal(err)
		}
		drained, ok := payload.(core.RelayResponsePayloadMailboxDrained)
		if !ok || drained.Text == nil {
			t.Fatalf("drain returned another payload: %#v", payload)
		}
		text := *drained.Text
		if drained.Count != 2 {
			t.Fatalf("%d items: %s", drained.Count, text)
		}
		started := strings.Index(text, "being installed in the background")
		finished := strings.Index(text, "did not finish")
		if started < 0 || finished < 0 || started >= finished {
			t.Fatal(text)
		}
		if !strings.Contains(text, "mise.toml") || !strings.Contains(text, "second message") {
			t.Fatal(text)
		}
		if !strings.Contains(text, "42") || !strings.Contains(text, "project-tools.log") || !strings.Contains(text, "rerun `mise install`") {
			t.Fatal(text)
		}
		events, err := guard.EventsAfter(0, core.RelayEventGenesisDigest)
		if err != nil {
			t.Fatal(err)
		}
		var notices []string
		for _, event := range events {
			if notice, ok := event.Observation.(core.RelayObservationNotice); ok {
				notices = append(notices, notice.Message)
			}
		}
		if len(notices) != 2 {
			t.Fatalf("notices %#v", notices)
		}
		found := false
		for _, message := range notices {
			found = found || (strings.Contains(message, "mise install") && strings.Contains(message, "42") && strings.Contains(message, "project-tools.log"))
		}
		if !found {
			t.Fatalf("notices %#v", notices)
		}
		log, err := os.ReadFile(filepath.Join(root, projectToolsLogFile))
		if err != nil {
			t.Fatal(err)
		}
		if len(log) <= 262144 {
			t.Fatalf("the log holds %d bytes", len(log))
		}
		if !strings.Contains(string(log), "recipe failed") {
			t.Fatal("the log lacks the recipe's stderr")
		}
	})
}

// Hard-won: review of 562a30751: an image whose tools were current skipped `mise install`, and with it a changed postinstall hook.
func TestPostinstallHookRunsUnlessTheImageWasBuiltFromThisRecipe(t *testing.T) {
	checkout := t.TempDir()
	baked := t.TempDir()
	recipe := "[tools]\nnode = \"24\"\n[hooks]\npostinstall = \"npx playwright@1.62.1 install\"\n"
	write := func(path, body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o666); err != nil {
			t.Fatal(err)
		}
	}
	pending := func(baked string) *string {
		t.Helper()
		recipes := recipeReader{reads: launchPreparationReads(), reading: func(string) {}}
		files, err := recipes.files(context.Background(), checkout)
		if err != nil {
			t.Fatal(err)
		}
		image, err := recipes.files(context.Background(), baked)
		if err != nil {
			t.Fatal(err)
		}
		hook, err := pendingPostinstallHook(checkout, files, image)
		if err != nil {
			t.Fatal(err)
		}
		return hook
	}
	isHook := func(hook *string, expected string) bool {
		return hook != nil && *hook == expected
	}
	write(filepath.Join(checkout, "mise.toml"), recipe)
	write(filepath.Join(checkout, ".nvmrc"), "24\n")
	write(filepath.Join(baked, "mise.toml"), recipe)
	// Same hook, but the image lacks a recipe file the checkout has.
	if hook := pending(baked); !isHook(hook, "mise.toml") {
		t.Fatalf("hook = %v", hook)
	}
	write(filepath.Join(baked, ".nvmrc"), "24\n")
	if hook := pending(baked); hook != nil {
		t.Fatalf("hook = %v", *hook)
	}
	write(filepath.Join(checkout, "mise.toml"), strings.ReplaceAll(recipe, "1.62.1", "1.63.0"))
	if hook := pending(baked); !isHook(hook, "mise.toml") {
		t.Fatalf("hook = %v", hook)
	}
	if hook := pending(filepath.Join(baked, "absent")); !isHook(hook, "mise.toml") {
		t.Fatalf("hook = %v", hook)
	}
}

// Hard-won: review of a045f704a: a version mismatch was not counted, so a recipe pinning a package the image has at another version skipped `apply`.
func TestPackageVersionMismatchesNeedApplyExceptForAnyVersion(t *testing.T) {
	// Output of mise 2026.11.9 on Ubuntu noble.
	status, err := jsonvalue.Parse([]byte(`{"apt": {"available": true, "packages": [
            {"package": "curl", "requested_version": "latest", "desired_state": "present",
             "state": "installed", "installed_version": "8.5.0-2ubuntu10.16"},
            {"package": "git", "requested_version": "1:2.30.0-1", "desired_state": "present",
             "state": "version_mismatch", "installed_version": "1:2.43.0-1ubuntu7.4"},
            {"package": "cowsay", "requested_version": "latest", "desired_state": "present",
             "state": "missing", "installed_version": ""},
            {"package": "make", "requested_version": "*", "desired_state": "present",
             "state": "version_mismatch", "installed_version": "4.3-4.1build2"}
        ]}}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := unsatisfiedPackages(status); !slices.Equal(got, []string{"apt:git=1:2.30.0-1", "apt:cowsay"}) {
		t.Fatalf("unsatisfied = %q", got)
	}
}

// Hard-won: review of b0f32d6: restoring the mise shims put them ahead of the build-cache launchers, bypassing mbx for mise-installed cmake.
func TestBuildCacheLaunchersStayAheadOfProjectShims(t *testing.T) {
	environment := map[string]string{
		"PATH":              "/managed-node/bin:/worker/bin:/wrap:/usr/bin",
		"MJ_BUILD_TOOL_BIN": "/wrap",
		"MJ_GITHUB_CLI_BIN": "/worker/bin",
		"MBX_SHIMS_DIR":     "/worker/mbx-shims",
		"MISE_DATA_DIR":     "/data",
	}
	if err := projectToolsApplyEnvironment(environment, []string{"/workspace/repo"}, nil); err != nil {
		t.Fatal(err)
	}
	if got := environment["PATH"]; got != "/wrap:/worker/bin:/data/shims:/managed-node/bin:/usr/bin" {
		t.Fatalf("PATH = %s", got)
	}
}

// stuckMiseVariable makes this test binary a mise that does not end when it is
// killed, as one that a stalled file system holds: a process outside its group
// keeps its output open. Its value is the directory for both process IDs.
const stuckMiseVariable = "MJ_TEST_STUCK_MISE"

func init() {
	directory := os.Getenv(stuckMiseVariable)
	if directory == "" {
		return
	}
	name := "holder.pid"
	if os.Getenv(stuckMiseVariable+"_HOLDER") == "" {
		name = "mise.pid"
		holder := exec.Command(os.Args[0])
		holder.Env = append(os.Environ(), stuckMiseVariable+"_HOLDER=1")
		holder.Stdout, holder.Stderr = os.Stdout, os.Stderr
		holder.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := holder.Start(); err != nil {
			os.Exit(1)
		}
		for !fileExists(filepath.Join(directory, "holder.pid")) {
			time.Sleep(time.Millisecond)
		}
	}
	path := filepath.Join(directory, name)
	if os.WriteFile(path+".new", []byte(strconv.Itoa(os.Getpid())), 0o600) != nil || os.Rename(path+".new", path) != nil {
		os.Exit(1)
	}
	time.Sleep(2 * ioTimeout)
	os.Exit(1)
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// projectToolsStart is a worker start's project tools step for a checkout with
// a recipe, run by a preparation that holds the gate.
type projectToolsStart struct {
	root, checkout, recipe string
	// others are further checkouts, asked after the first.
	others []string
	relay  *RelayCell
	config core.WorkerLaunchConfig
	reads  harnessPreparationReads
}

// newProjectToolsStart uses a mise that records its arguments and working
// directory and then runs script.
func newProjectToolsStart(t *testing.T, script string) *projectToolsStart {
	t.Helper()
	root := t.TempDir()
	start := &projectToolsStart{root: root, checkout: filepath.Join(root, "checkout"), reads: launchPreparationReads()}
	start.recipe = filepath.Join(start.checkout, "mise.toml")
	bin := filepath.Join(root, "bin")
	for _, directory := range []string{start.checkout, bin} {
		if err := os.MkdirAll(directory, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(start.recipe, []byte("[hooks]\npostinstall = 'true'\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	script = fmt.Sprintf("#!/bin/sh\nprintf '%%s %%s\\n' \"$(pwd)\" \"$*\" >> '%s/mise.calls'\n%s\n", root, script)
	if err := os.WriteFile(filepath.Join(bin, "mise"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	start.relay = preparationTestRelay(t, root)
	start.config = launchConfig(root)
	start.config.Environment = map[string]string{"PATH": bin + ":/usr/bin:/bin", "MISE_DATA_DIR": filepath.Join(root, "mise")}
	return start
}

// stuckMise is the script of a mise that outlives its kill.
func stuckMise(t *testing.T) string {
	t.Helper()
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%s=\"${0%%/*}\" exec '%s'", stuckMiseVariable, program)
}

func (s *projectToolsStart) run(t *testing.T, ctx context.Context) (*projectToolsInstall, error) {
	t.Helper()
	writer, refusal := tryAcquirePreparationWriter(s.relay.preparationWriter, "worker startup")
	if refusal != nil {
		t.Fatal(refusal.Message)
	}
	defer writer.release()
	var install *projectToolsInstall
	err := preparationWriterTrack(ctx, writer, func(ctx context.Context) error {
		var err error
		_, install, err = prepareProjectTools(ctx, s.root, append([]string{s.checkout}, s.others...), &s.config, nil,
			async.NewWatchCell(preparationSnapshot{}), s.relay, s.reads)
		return err
	})
	return install, err
}

// checkGateIsFree checks that the worker's stop does not wait for what the
// preparation left behind.
func (s *projectToolsStart) checkGateIsFree(t *testing.T) {
	t.Helper()
	select {
	case <-s.relay.preparationWriter.close():
	case <-time.After(ioTimeout):
		t.Error("the preparation gate is still held")
	}
}

// checkRefused checks that the launch was refused over the recipe, and that no
// notice says the session continues.
func (s *projectToolsStart) checkRefused(t *testing.T, install *projectToolsInstall, err error) {
	t.Helper()
	if install != nil || err == nil || !strings.Contains(err.Error(), s.recipe) || !strings.Contains(err.Error(), "did not respond") {
		t.Fatalf("install = %v, error = %v, want a refusal that names %s", install, err, s.recipe)
	}
	if fileExists(filepath.Join(s.root, projectToolsLogFile)) {
		if log, err := os.ReadFile(filepath.Join(s.root, projectToolsLogFile)); err != nil || strings.Contains(string(log), "will continue") {
			t.Errorf("the refused launch says it continues: %s (%v)", log, err)
		}
	}
}

// checkMiseWasKilled checks that the stuck mise is gone while the process that
// holds its output still runs, then ends that one.
func (s *projectToolsStart) checkMiseWasKilled(t *testing.T) {
	t.Helper()
	pid := func(name string) int {
		contents, err := os.ReadFile(filepath.Join(s.root, "bin", name))
		if err != nil {
			t.Fatal(err)
		}
		pid, err := strconv.Atoi(string(contents))
		if err != nil {
			t.Fatal(err)
		}
		return pid
	}
	holder := pid("holder.pid")
	defer syscall.Kill(holder, syscall.SIGKILL) //nolint:errcheck // the test's own process
	if err := syscall.Kill(holder, 0); err != nil {
		t.Errorf("nothing held mise's output any more: %v", err)
	}
	mise := pid("mise.pid")
	for deadline := time.Now().Add(ioTimeout); !errors.Is(syscall.Kill(mise, 0), syscall.ESRCH); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the abandoned mise still runs")
		}
	}
}

// A checkout that stops answering during a worker start refuses the launch and
// leaves the preparation gate free while the read is still stuck (#2346).
func TestAStalledRecipeReadRefusesTheWorkerStart(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name  string
		stall func(reads *harnessPreparationReads, stalled *stalledRead)
	}{
		{"recipe lookup", func(reads *harnessPreparationReads, stalled *stalledRead) {
			reads.stat = func(path string) (os.FileInfo, error) {
				defer stalled.ended()
				stalled.wait(path)
				return os.Stat(path)
			}
		}},
		{"postinstall hook", func(reads *harnessPreparationReads, stalled *stalledRead) {
			reads.readFile = func(path string) ([]byte, error) {
				defer stalled.ended()
				stalled.wait(path)
				return os.ReadFile(path)
			}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			start := newProjectToolsStart(t, "echo '{}'")
			stalled := newStalledRead(t, start.recipe)
			test.stall(&start.reads, stalled)
			// Long enough for the status commands before the hook, under load.
			start.reads.workspaceTimeout = 10 * time.Second
			install, err := start.run(t, context.Background())
			start.checkRefused(t, install, err)
			stalled.finish(t, start.relay.preparationWriter)
		})
	}
}

// A mise status command that neither answers nor ends when it is killed holds
// nothing. If the checkout still answers, the launch goes on as after any failed
// status command, and another checkout's answer still counts. If it does not,
// the launch is refused, even when its cache still answers a stat (#2346).
func TestAStuckMiseStatusCommandHoldsNothing(t *testing.T) {
	t.Parallel()
	for _, checkoutStalls := range []bool{false, true} {
		t.Run(fmt.Sprintf("checkout stalls %t", checkoutStalls), func(t *testing.T) {
			t.Parallel()
			start := newProjectToolsStart(t, "case \"$1\" in */other) echo '{}'; exit;; esac\n"+stuckMise(t))
			other := filepath.Join(start.root, "other")
			if err := os.Mkdir(other, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(other, "mise.toml"), []byte("[tools]\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			start.others = []string{other}
			// Long enough for the stuck mise to start.
			start.reads.workspaceTimeout = 10 * time.Second
			stalled := newStalledRead(t, start.recipe)
			if checkoutStalls {
				start.reads.readFile = func(path string) ([]byte, error) {
					defer stalled.ended()
					stalled.wait(path)
					return os.ReadFile(path)
				}
			}
			install, err := start.run(t, context.Background())
			if checkoutStalls {
				start.checkRefused(t, install, err)
				stalled.finish(t, start.relay.preparationWriter)
			} else {
				if err != nil || install == nil || len(install.missing) != 1 || install.missing[0].root != start.checkout {
					t.Fatalf("install = %v, error = %v, want an installation for the first checkout only", install, err)
				}
				missing := install.missing[0]
				if missing.statusFailure == nil || !strings.Contains(*missing.statusFailure, "exceeded") || !slices.Equal(missing.files, []string{"mise.toml"}) {
					t.Fatalf("missing = %#v", missing)
				}
				start.checkGateIsFree(t)
			}
			start.checkMiseWasKilled(t)
			// The worker must not change to the checkout to start mise: that
			// blocks every later command it starts.
			calls, err := os.ReadFile(filepath.Join(start.root, "mise.calls"))
			if want := fmt.Sprintf("/ --cd=%s install --dry-run\n", start.checkout); err != nil || !strings.Contains("\n"+string(calls), "\n"+want) {
				t.Errorf("mise calls = %q (%v), want %q", calls, err, want)
			}
		})
	}
}

// Cancelling a worker start during a stuck status command ends the preparation
// at once, frees the gate and kills the command (#2346).
func TestCancellingAStuckMiseStatusCommandEndsThePreparation(t *testing.T) {
	t.Parallel()
	start := newProjectToolsStart(t, stuckMise(t))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for !fileExists(filepath.Join(start.root, "bin", "mise.pid")) && ctx.Err() == nil {
			time.Sleep(time.Millisecond)
		}
		cancel()
	}()
	ended := make(chan error, 1)
	go func() {
		_, err := start.run(t, ctx)
		ended <- err
	}()
	select {
	case err := <-ended:
		if err == nil || !strings.Contains(err.Error(), "cancel") {
			t.Errorf("error = %v, want the step's cancellation", err)
		}
	case <-time.After(ioTimeout):
		t.Fatal("the cancelled preparation waits for mise")
	}
	start.checkGateIsFree(t)
	start.checkMiseWasKilled(t)
}
