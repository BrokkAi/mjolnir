// Port of the tests of mj-daemon/src/pollers/tests.rs that exercise the
// image refresher of pollers/quota.rs.

package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/daemonfeed"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// imageTestExecutor is the part of a hand-written CommandExecutor the image
// refresher tests share: Rust's `pause_deadline`,
// `cancellation_requested_without_deadline` and the `execute_*without_deadline`
// forwards.
type imageTestExecutor struct {
	core.CommandExecutorDefaults
	execute func(*core.CommandSpec) (core.CommandOutput, error)
}

func (e *imageTestExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.execute(command)
}

func (e *imageTestExecutor) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e *imageTestExecutor) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e *imageTestExecutor) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e *imageTestExecutor) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return e.ExecuteWithStdin(command, input)
}

func (e *imageTestExecutor) CancellationRequestedWithoutDeadline() bool {
	return e.CancellationRequested()
}

func (e *imageTestExecutor) PauseDeadline() *core.DeadlinePause { return core.DeadlinePauseNone() }

// imageRefreshOf is `mj_controller::targets::image_refresh(..)` for a remote
// `latest` image with the default pull policy.
func imageRefreshOf(t *testing.T, host core.ImageHostKind, image string) core.ImageRefresh {
	t.Helper()
	refresh, ok := core.ImageRefreshFor(core.ImageHost{Kind: host}, image, nil, core.ImagePullPolicyAuto)
	if !ok {
		t.Fatal("a remote latest image is refreshed")
	}
	return refresh
}

// Hard-won: #1358: the image refresher restarted an Apple container service the user had stopped
// Hard-won: #1476: Apple image refreshes omitted cleanup and accumulated 128 GB of old data.
func TestTheImageRefresherSkipsAStoppedAppleContainerServiceWithoutStartingIt(t *testing.T) {
	type appleExecutor struct {
		imageTestExecutor
		serviceRunning bool
		failedCommand  string
		mu             sync.Mutex
		commands       []string
	}
	newExecutor := func(serviceRunning bool, failedCommand string) *appleExecutor {
		executor := &appleExecutor{serviceRunning: serviceRunning, failedCommand: failedCommand}
		executor.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
			line := command.Program + " " + strings.Join(command.Args, " ")
			isStatus := line == "container system status --format json"
			stopped := isStatus && !executor.serviceRunning
			failed := executor.failedCommand != "" && executor.failedCommand == line
			executor.mu.Lock()
			executor.commands = append(executor.commands, line)
			executor.mu.Unlock()
			output := core.CommandOutput{Stdout: []byte("sha256:1111\n"), Stderr: []byte{}}
			if stopped || failed {
				output.Status = 1
			}
			switch {
			case stopped:
				output.Stdout = []byte(`{"status":"unregistered"}`)
			case isStatus:
				output.Stdout = []byte(`{"status":"running"}`)
			}
			if failed {
				output.Stderr = []byte("image store unavailable")
			}
			return output, nil
		}
		return executor
	}
	refresh := func() core.ImageRefresh {
		return imageRefreshOf(t, core.ImageHostAppleContainer, "ghcr.io/example/dev:latest")
	}
	var reports refreshReports

	stopped := newExecutor(false, "")
	recorder := newImageRefreshRecorder(reports.record(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if ok := refreshOneHost(refresh(), stopped, recorder); ok {
		t.Fatal("a stopped service has nothing to record")
	}
	if want := []string{"container system status --format json"}; !slices.Equal(stopped.commands, want) {
		t.Fatalf("a stopped service is observed, never started, and nothing is pulled: %v", stopped.commands)
	}
	if got := reports.taken(); len(got) != 0 {
		t.Fatalf("reports = %v", got)
	}

	running := newExecutor(true, "")
	if !refreshOneHost(refresh(), running, recorder) {
		t.Fatal("running host should continue")
	}
	want := []string{
		"container system status --format json",
		"container image inspect ghcr.io/example/dev:latest",
		"container image pull ghcr.io/example/dev:latest",
		"container image inspect ghcr.io/example/dev:latest",
		"container image prune",
	}
	if !slices.Equal(running.commands, want) {
		t.Fatalf("a successful pull must reclaim orphaned data without deleting tagged preloads: %v", running.commands)
	}

	for _, failedCommand := range []string{
		"container image pull ghcr.io/example/dev:latest",
		"container image prune",
	} {
		failing := newExecutor(true, failedCommand)
		reports.taken()
		ok := refreshOneHost(refresh(), failing, recorder)
		if !ok {
			t.Fatal("the failure is returned for the daemon to report")
		}
		got := reports.taken()
		if len(got) != 1 || !strings.Contains(got[0].(daemonfeed.ImageRefreshReportFailed).Error, "image store unavailable") {
			t.Fatalf("failure = %v", got)
		}
		if last := failing.commands[len(failing.commands)-1]; last != failedCommand {
			t.Fatalf("a failed download must not proceed to cleanup: last command %q, want %q", last, failedCommand)
		}
	}
}

type failingPullExecutor struct {
	imageTestExecutor
	failingImage string
	mu           sync.Mutex
	commands     []struct {
		program string
		args    []string
	}
}

func newFailingPullExecutor(failingImage string) *failingPullExecutor {
	executor := &failingPullExecutor{failingImage: failingImage}
	executor.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
		executor.mu.Lock()
		executor.commands = append(executor.commands, struct {
			program string
			args    []string
		}{command.Program, slices.Clone(command.Args)})
		executor.mu.Unlock()
		if command.Purpose == "refresh container image "+executor.failingImage {
			return core.CommandOutput{Status: 125, Stdout: []byte{}, Stderr: []byte("short-name resolution failed")}, nil
		}
		return core.CommandOutput{Status: 0, Stdout: []byte("sha256:1111\n"), Stderr: []byte{}}, nil
	}
	return executor
}

// A background refresh is a chore, not a launch. One host that cannot
// reach its registry must not cost the other hosts their pull, and the
// failure has to say which host, which image, and what the engine
// reported. `refresh_images` gives every host its own task for the same
// reason.
func TestAFailedPullIsReportedAndLeavesTheOtherHostAlone(t *testing.T) {
	failingImage := "ghcr.io/example/broken:latest"
	broken := imageRefreshOf(t, core.ImageHostLocalPodman, failingImage)
	healthy := imageRefreshOf(t, core.ImageHostLocalDocker, "ghcr.io/example/dev:latest")
	executor := newFailingPullExecutor(failingImage)

	var reports refreshReports
	recorder := newImageRefreshRecorder(reports.record(), slog.New(slog.NewTextHandler(io.Discard, nil)))

	_, err := RefreshHostImage(&broken, executor, reports.record())
	if err == nil {
		t.Fatal("a failed pull has to reach the caller")
	}
	reported := errorChainText(err)
	if !strings.Contains(reported, "short-name resolution failed") {
		t.Fatalf("%s", reported)
	}
	if !strings.Contains(reported, failingImage) {
		t.Fatalf("%s", reported)
	}
	recorder.record(refreshSubject{host: broken.Host.Label(), image: broken.Image}, err)

	if _, err := RefreshHostImage(&healthy, executor, reports.record()); err != nil {
		t.Fatalf("the second host still refreshes: %v", err)
	}
	recorder.record(refreshSubject{host: healthy.Host.Label(), image: healthy.Image}, nil)

	failures := []daemonfeed.ImageRefreshReport{}
	for _, report := range reports.taken() {
		if _, failed := report.(daemonfeed.ImageRefreshReportFailed); failed {
			failures = append(failures, report)
		}
	}
	want := []daemonfeed.ImageRefreshReport{daemonfeed.ImageRefreshReportFailed{Host: "local podman", Image: failingImage, Error: reported}}
	if !reflect.DeepEqual(failures, want) {
		t.Fatalf("only the host that could not pull is reported as failed: %v, want %v", failures, want)
	}

	ran := func(program string, args ...string) bool {
		return slices.ContainsFunc(executor.commands, func(command struct {
			program string
			args    []string
		}) bool {
			return command.program == program && slices.Equal(command.args, args)
		})
	}
	if !ran("podman", "pull", failingImage) {
		t.Fatalf("%v", executor.commands)
	}
	if ran("podman", "image", "prune", "-f") {
		t.Fatalf("a host that could not pull has nothing to prune: %v", executor.commands)
	}
	if !ran("docker", "pull", "ghcr.io/example/dev:latest") {
		t.Fatalf("%v", executor.commands)
	}
	if !ran("docker", "image", "prune", "-f") {
		t.Fatalf("%v", executor.commands)
	}
}

func TestNitroMaintenanceKeepsAllTargetsImagesAfterSuccessfulAndFailedPulls(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	requireNoError(t, os.WriteFile(path, []byte(`
version = 23

[machines.nitro]
kind = "ssh"
host = "nitro.example.test"

[targets.first]
kind = "nitro"
machine = "nitro"
platform = "linux/amd64"
image = "ghcr.io/example/base:latest"

[targets.second]
kind = "nitro"
machine = "nitro"
platform = "linux/amd64"
image = "ghcr.io/example/offline:1"
pull_policy = "never"

[bundles.app]
primary_repo = "app"

[[bundles.app.repositories]]
id = "app"
github = "example/app"
destination = "app"

[images.bundles.app]
"linux/amd64" = "ghcr.io/example/bundle:latest"
`), 0o666))
	config, err := core.ConfigLoadFrom(path)
	requireNoError(t, err)
	host, _, ok := core.TargetTemplateImageHost(config.Targets["first"])
	if !ok {
		t.Fatal("the first target has an image host")
	}
	for _, failedImage := range []string{"ghcr.io/example/bundle:latest", ""} {
		plan := targets.ImageRefreshPlanFor(&config, []string{"first", "second"}, nil)
		executor := newFailingPullExecutor(failedImage)
		var reports refreshReports
		refreshHostImages(&host, plan, executor, newImageRefreshRecorder(reports.record(), slog.New(slog.NewTextHandler(io.Discard, nil))))
		maintenance := []struct {
			index   int
			command string
		}{}
		for index, command := range executor.commands {
			if len(command.args) == 0 {
				continue
			}
			last := command.args[len(command.args)-1]
			if strings.Contains(last, "'maintain'") {
				maintenance = append(maintenance, struct {
					index   int
					command string
				}{index, last})
			}
		}
		if len(maintenance) != 1 {
			t.Fatalf("expected one maintain command, got %v", executor.commands)
		}
		if maintenance[0].index != len(executor.commands)-1 {
			t.Fatalf("the maintain command is not last: %d of %d", maintenance[0].index, len(executor.commands))
		}
		for _, image := range []string{"base:latest", "bundle:latest", "offline:1"} {
			if !strings.Contains(maintenance[0].command, "'--keep-image' 'ghcr.io/example/"+image+"'") {
				t.Fatalf("%s", maintenance[0].command)
			}
		}
		failedResult := ""
		for _, result := range reports.taken() {
			if failure, ok := result.(daemonfeed.ImageRefreshReportFailed); ok {
				failedResult = failure.Image
				break
			}
		}
		if failedResult != failedImage {
			t.Fatalf("the failed image is %q, want %q", failedResult, failedImage)
		}
	}
	plan := targets.ImageRefreshPlanFor(&config, []string{"first", "second"}, nil)
	logs := &refreshLogCapture{}
	var reports refreshReports
	recorder := newImageRefreshRecorder(reports.record(), slog.New(logs))
	failPull := false
	executor := &imageTestExecutor{}
	executor.execute = func(c *core.CommandSpec) (core.CommandOutput, error) {
		if c.Purpose == refreshStepReconcile || (failPull && c.Purpose == plan.Pulls[0].Pull.Purpose) {
			return core.CommandOutput{Status: 125, Stderr: []byte("socket denied")}, nil
		}
		return core.CommandOutput{Stdout: []byte("id")}, nil
	}
	pass := func() {
		t.Helper()
		complete := refreshHostImages(&host, plan, executor, recorder)
		recorder.finishHost(imageHostID(&host), complete)
		if !complete {
			t.Fatal("Nitro pass incomplete")
		}
	}
	pass()
	if got := logs.take(); !slices.Equal(got, []slog.Level{slog.LevelWarn}) {
		t.Fatalf("maintain first: %v", got)
	}
	gotReports := reports.taken()
	var hostFailures []daemonfeed.ImageRefreshReportHostFailed
	for _, report := range gotReports {
		if failure, ok := report.(daemonfeed.ImageRefreshReportHostFailed); ok {
			hostFailures = append(hostFailures, failure)
		}
	}
	if len(hostFailures) != 1 || hostFailures[0].Step != "reconcile Nitro sandbox images" {
		t.Fatalf("host failures: %v", hostFailures)
	}
	pass()
	if got := logs.take(); !slices.Equal(got, []slog.Level{slog.LevelDebug}) {
		t.Fatalf("maintain repeat: %v", got)
	}
	for _, report := range reports.taken() {
		if _, ok := report.(daemonfeed.ImageRefreshReportHostFailed); ok {
			t.Fatalf("repeated host failure: %v", report)
		}
	}
	// Start a fresh host history so the pull owns the first warning in this pass.
	recorder = newImageRefreshRecorder(reports.record(), slog.New(logs))
	failPull = true
	pass()
	if got := logs.take(); !slices.Equal(got, []slog.Level{slog.LevelWarn, slog.LevelDebug}) {
		t.Fatalf("pull then maintain: %v", got)
	}

}

// The pre-pull's whole point: an image the host does not have is downloaded
// once, and the hourly refresh after that only checks that it is still there.
func TestAMissingImageIsPulledOnceAndNotAgainWhenPresent(t *testing.T) {
	// firstPullExecutor reports the image as absent until a pull has run, the
	// way a host behaves the first time it sees an image.
	type firstPullExecutor struct {
		imageTestExecutor
		mu       sync.Mutex
		commands [][]string
		pulled   atomic.Bool
	}
	executor := &firstPullExecutor{}
	executor.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
		executor.mu.Lock()
		executor.commands = append(executor.commands, slices.Clone(command.Args))
		executor.mu.Unlock()
		if len(command.Args) > 0 && command.Args[0] == "pull" {
			executor.pulled.Store(true)
			return core.CommandOutput{Status: 0, Stdout: []byte{}, Stderr: []byte{}}, nil
		}
		if slices.Contains(command.Args, "inspect") && !executor.pulled.Load() {
			return core.CommandOutput{Status: 125, Stdout: []byte{}, Stderr: []byte("no such image")}, nil
		}
		return core.CommandOutput{Status: 0, Stdout: []byte("sha256:1111\n"), Stderr: []byte{}}, nil
	}

	refresh := imageRefreshOf(t, core.ImageHostLocalPodman, "ghcr.io/example/dev:1.2.3")
	if refresh.When != core.RefreshWhenWhenAbsent {
		t.Fatalf("a versioned tag is downloaded when the host lacks it: %v", refresh.When)
	}

	var reports refreshReports
	outcome, err := RefreshHostImage(&refresh, executor, reports.record())
	if err != nil {
		t.Fatalf("the first refresh downloads the image: %v", err)
	}
	if want := (daemonfeed.ImageRefreshOutcomePulled{ID: "sha256:1111"}); outcome != daemonfeed.ImageRefreshOutcome(want) {
		t.Fatalf("outcome = %v, want %v", outcome, want)
	}
	wantReports := []daemonfeed.ImageRefreshReport{
		daemonfeed.ImageRefreshReportStarted{Host: "local podman", Image: "ghcr.io/example/dev:1.2.3"},
		daemonfeed.ImageRefreshReportPulled{Host: "local podman", Image: "ghcr.io/example/dev:1.2.3"},
	}
	if got := reports.taken(); !reflect.DeepEqual(got, wantReports) {
		t.Fatalf("the user should hear about the download and about it finishing: %v", got)
	}
	outcome, err = RefreshHostImage(&refresh, executor, reports.record())
	if err != nil {
		t.Fatalf("the second refresh finds it present: %v", err)
	}
	if outcome != daemonfeed.ImageRefreshOutcome(daemonfeed.ImageRefreshOutcomePresent{}) {
		t.Fatalf("outcome = %v, want present", outcome)
	}
	if got := reports.taken(); len(got) != 0 {
		t.Fatalf("an hourly check that downloads nothing has nothing to say: %v", got)
	}

	pulls := 0
	prunes := 0
	for _, args := range executor.commands {
		if len(args) > 0 && args[0] == "pull" {
			pulls++
		}
		if slices.Contains(args, "prune") {
			prunes++
		}
	}
	if pulls != 1 {
		t.Fatalf("the image was downloaded twice: %v", executor.commands)
	}
	if prunes != 0 {
		t.Fatalf("a fresh pull has no previous image to prune: %v", executor.commands)
	}
	if last := executor.commands[len(executor.commands)-1]; !slices.Contains(last, "inspect") {
		t.Fatalf("the second refresh should stop after finding the image present: %v", executor.commands)
	}
}

// An unreachable host fails the same way every hour. The user hears about it
// once, and hears again only when something changes.
func TestAFailedPullIsReportedOnceUntilTheErrorChanges(t *testing.T) {
	var reports refreshReports
	recorder := newImageRefreshRecorder(reports.record(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	host := "podman on builder.example.test"
	image := "ghcr.io/example/dev:latest"
	fail := func(message string) {
		recorder.record(refreshSubject{host: host, image: image}, errors.New(message))
	}

	fail("ssh: connect to host builder: timed out")
	if got := len(reports.taken()); got != 1 {
		t.Fatalf("the first failure is news: %d reports", got)
	}

	fail("ssh: connect to host builder: timed out")
	if got := reports.taken(); len(got) != 0 {
		t.Fatalf("the same failure an hour later is not news: %v", got)
	}

	fail("podman: no space left on device")
	want := []daemonfeed.ImageRefreshReport{daemonfeed.ImageRefreshReportFailed{Host: host, Image: image, Error: "podman: no space left on device"}}
	if got := reports.taken(); !reflect.DeepEqual(got, want) {
		t.Fatalf("a different failure is news again: %v", got)
	}

	// A success clears the record, so the next failure is news even if it
	// reads exactly like the last one.
	recorder.record(refreshSubject{host: host, image: image}, nil)
	if got := reports.taken(); len(got) != 0 {
		t.Fatalf("a success says nothing here: %v", got)
	}
	fail("podman: no space left on device")
	if got := len(reports.taken()); got != 1 {
		t.Fatalf("a failure after a success is news again: %d reports", got)
	}
}

// The default configuration names every local engine, installed or not. An
// engine that is not on the machine is skipped, not reported as a failed
// download; a remote host is always tried, because its engine is elsewhere.
//
// Hard-won: a2d660f1: absent local engines caused startup image-refresh warnings on every daemon start
func TestAnUninstalledLocalEngineIsSkippedByTheImageRefresh(t *testing.T) {
	directory := t.TempDir()
	// An installed program, as the platform names one: Windows looks for
	// `podman.exe` (PATHEXT), not an extensionless `podman`.
	podman := "podman"
	if runtime.GOOS == "windows" {
		podman += ".exe"
	}
	requireNoError(t, os.WriteFile(filepath.Join(directory, podman), nil, 0o777))
	path := directory

	if !localEngineInstalled(&core.ImageHost{Kind: core.ImageHostLocalPodman}, &path) {
		t.Fatal("podman is installed")
	}
	if localEngineInstalled(&core.ImageHost{Kind: core.ImageHostLocalDocker}, &path) {
		t.Fatal("docker is not installed")
	}
	if localEngineInstalled(&core.ImageHost{Kind: core.ImageHostLocalPodman}, nil) {
		t.Fatal("no PATH finds no engine")
	}
	ssh := core.SshTarget{Destination: "build@example", SSHArgs: []string{}}
	if !localEngineInstalled(&core.ImageHost{Kind: core.ImageHostSshDocker, SSH: &ssh}, nil) {
		t.Fatal("a remote host is always tried")
	}
}

// Hard-won: c2d74db67: the refresher's first look could run while daemon startup was still starting Apple's container service, read it as stopped, and skip a whole interval.
func TestOnlyTheAppleContainerRefreshWaitsForItsStartup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		settled, settle := context.WithCancel(context.Background())
		defer settle()
		cancellation := context.Background()
		ran := func(name string) func() string { return func() string { return name } }
		type refreshed struct {
			value string
			ran   bool
		}
		apple := core.Spawn(func() refreshed {
			value, ran2 := refreshHostAfterStartup(context.Background(), true, settled, cancellation, ran("apple"))
			return refreshed{value, ran2}
		})
		// A slow Apple start holds no other host's refresh.
		docker, ran2 := refreshHostAfterStartup(context.Background(), false, settled, cancellation, ran("docker"))
		if !ran2 || docker != "docker" {
			t.Fatalf("docker = %q %v", docker, ran2)
		}

		time.Sleep(600 * time.Second)
		select {
		case <-apple.Done():
			t.Fatal("the Apple refresh looked before startup finished")
		default:
		}
		settle()
		got, err := apple.Join(context.Background())
		requireNoError(t, err)
		if !got.ran || got.value != "apple" {
			t.Fatalf("apple = %+v", got)
		}
	})
}

type refreshLogCapture struct {
	mu     sync.Mutex
	levels []slog.Level
}

func (h *refreshLogCapture) Enabled(context.Context, slog.Level) bool { return true }
func (h *refreshLogCapture) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.levels = append(h.levels, r.Level)
	return nil
}
func (h *refreshLogCapture) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *refreshLogCapture) WithGroup(string) slog.Handler      { return h }
func (h *refreshLogCapture) take() []slog.Level {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := h.levels
	h.levels = nil
	return out
}

func TestDockerRefreshProbeFailureAndRecovery(t *testing.T) {
	var reports refreshReports
	logs := &refreshLogCapture{}
	recorder := newImageRefreshRecorder(reports.record(), slog.New(logs))
	a := imageRefreshOf(t, core.ImageHostLocalDocker, "first:latest")
	b := imageRefreshOf(t, core.ImageHostLocalDocker, "second:latest")
	plan := targets.ImageRefreshPlan{Pulls: []core.ImageRefresh{a, b}}
	broken := true
	commands := 0
	executor := &imageTestExecutor{execute: func(c *core.CommandSpec) (core.CommandOutput, error) {
		commands++
		if c.Purpose == "check Docker engine" && broken {
			return core.CommandOutput{Status: 1, Stderr: []byte(`permission denied while trying to connect to the Docker daemon socket at unix:///var/run/docker.sock`)}, nil
		}
		return core.CommandOutput{Stdout: []byte("id")}, nil
	}}
	pass := func() bool {
		complete := refreshHostImages(&a.Host, plan, executor, recorder)
		recorder.finishHost(imageHostID(&a.Host), complete)
		return complete
	}
	if pass() || commands != 1 {
		t.Fatalf("failed probe must skip both pulls; commands = %d", commands)
	}
	if got := logs.take(); !slices.Equal(got, []slog.Level{slog.LevelWarn}) {
		t.Fatalf("first failure logs: %v", got)
	}
	if got := reports.taken(); len(got) != 1 {
		t.Fatalf("first failure reports: %v", got)
	} else if _, ok := got[0].(daemonfeed.ImageRefreshReportHostFailed); !ok {
		t.Fatalf("expected host failure, got %#v", got[0])
	}
	if pass() || commands != 2 {
		t.Fatalf("repeated probe must skip both pulls; commands = %d", commands)
	}
	if got := logs.take(); !slices.Equal(got, []slog.Level{slog.LevelDebug}) {
		t.Fatalf("repeat logs: %v", got)
	}
	if got := reports.taken(); len(got) != 0 {
		t.Fatalf("repeat reports: %v", got)
	}
	broken = false
	if !pass() || commands <= 3 {
		t.Fatalf("recovery must try pulls; commands = %d", commands)
	}
	logs.take()
	reports.taken()
	broken = true
	if pass() {
		t.Fatal("probe should fail again")
	}
	if got := logs.take(); !slices.Equal(got, []slog.Level{slog.LevelWarn}) {
		t.Fatalf("failure after recovery logs: %v", got)
	}
	if got := reports.taken(); len(got) != 1 {
		t.Fatalf("failure after recovery reports: %v", got)
	}
	before := commands
	refreshHostImages(&a.Host, targets.ImageRefreshPlan{}, executor, recorder)
	if commands != before {
		t.Fatalf("empty plan ran %d commands", commands-before)
	}
}

func TestDockerRefreshContinuesWhenVersionEndpointIsDenied(t *testing.T) {
	a := imageRefreshOf(t, core.ImageHostLocalDocker, "first:latest")
	b := imageRefreshOf(t, core.ImageHostLocalDocker, "second:latest")
	var pulls []string
	executor := &imageTestExecutor{execute: func(c *core.CommandSpec) (core.CommandOutput, error) {
		if c.Purpose == "check Docker engine" {
			return core.CommandOutput{Status: 1, Stderr: []byte(`request to /version denied: HTTP 403 Forbidden`)}, nil
		}
		if c.Purpose == a.Pull.Purpose || c.Purpose == b.Pull.Purpose {
			pulls = append(pulls, c.Purpose)
		}
		return core.CommandOutput{Stdout: []byte("id")}, nil
	}}
	logs := &refreshLogCapture{}
	var reports refreshReports
	recorder := newImageRefreshRecorder(reports.record(), slog.New(logs))
	if !refreshHostImages(&a.Host, targets.ImageRefreshPlan{Pulls: []core.ImageRefresh{a, b}}, executor, recorder) {
		t.Fatal("version denial prevented refresh")
	}
	if !slices.Equal(pulls, []string{a.Pull.Purpose, b.Pull.Purpose}) {
		t.Fatalf("pulls = %v", pulls)
	}
	if got := logs.take(); len(got) != 0 {
		t.Fatalf("unexpected logs: %v", got)
	}
}

func TestDockerRefreshContinuesWhenRemoteVersionCommandIsRestricted(t *testing.T) {
	for _, status := range []int{126, 127} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			host := core.ImageHost{Kind: core.ImageHostSshDocker, SSH: &core.SshTarget{Destination: "example"}}
			refresh, ok := core.ImageRefreshFor(host, "example:latest", nil, core.ImagePullPolicyAuto)
			if !ok {
				t.Fatal("expected a refresh")
			}
			pulled := false
			executor := &imageTestExecutor{execute: func(c *core.CommandSpec) (core.CommandOutput, error) {
				if c.Purpose == "check Docker engine" {
					return core.CommandOutput{Status: status, Stderr: []byte("command restricted")}, nil
				}
				if c.Purpose == refresh.Pull.Purpose {
					pulled = true
				}
				return core.CommandOutput{Stdout: []byte("id")}, nil
			}}
			recorder := newImageRefreshRecorder(func(daemonfeed.ImageRefreshReport) {}, slog.New(slog.NewTextHandler(io.Discard, nil)))
			if !refreshHostImages(&host, targets.ImageRefreshPlan{Pulls: []core.ImageRefresh{refresh}}, executor, recorder) || !pulled {
				t.Fatal("restricted version command prevented pull")
			}
		})
	}
}

func TestImageRefreshPlatformFailureNotices(t *testing.T) {
	var reports refreshReports
	logs := &refreshLogCapture{}
	recorder := newImageRefreshRecorder(reports.record(), slog.New(logs))
	status := 1
	err := &daemonfeed.RefreshCommandError{Operation: "pull", Status: &status, Cause: "disk full"}
	for _, platform := range []string{"linux/amd64", "linux/arm64"} {
		recorder.record(refreshSubject{hostID: "host", host: "host", image: "example", platform: platform}, err)
	}
	if got := logs.take(); !slices.Equal(got, []slog.Level{slog.LevelWarn, slog.LevelDebug}) {
		t.Fatalf("logs: %v", got)
	}
	got := reports.taken()
	if len(got) != 2 {
		t.Fatalf("reports: %v", got)
	}
	for i, platform := range []string{"linux/amd64", "linux/arm64"} {
		failure, ok := got[i].(daemonfeed.ImageRefreshReportFailed)
		if !ok || failure.Platform != platform || !strings.Contains(imageRefreshFailureNotice(failure), platform) {
			t.Fatalf("report %d: %#v", i, got[i])
		}
	}
}

func TestImageRefreshReportsEachFailureBeforeTheBatchFinishes(t *testing.T) {
	var reports refreshReports
	logs := &refreshLogCapture{}
	recorder := newImageRefreshRecorder(reports.record(), slog.New(logs))
	a := imageRefreshOf(t, core.ImageHostLocalDocker, "docker")
	b := imageRefreshOf(t, core.ImageHostLocalDocker, "other:latest")
	plan := targets.ImageRefreshPlan{Pulls: []core.ImageRefresh{a, b}}
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	cause := "permission denied opening docker.sock"
	executor := &imageTestExecutor{}
	executor.execute = func(c *core.CommandSpec) (core.CommandOutput, error) {
		if c.Purpose == b.Pull.Purpose {
			close(entered)
			<-release
		}
		if c.Purpose == a.Pull.Purpose || c.Purpose == b.Pull.Purpose {
			return core.CommandOutput{Status: 1, Stderr: []byte(cause)}, nil
		}
		return core.CommandOutput{Stdout: []byte("id")}, nil
	}
	go func() { defer close(done); refreshHostImages(&a.Host, plan, executor, recorder) }()
	// A failed assertion must not leave the refresh blocked at the gate.
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(func() { unblock(); <-done })
	<-entered
	if got := logs.take(); !slices.Equal(got, []slog.Level{slog.LevelWarn}) {
		t.Fatalf("first logs: %v", got)
	}
	first := reports.taken()
	if len(first) != 1 {
		t.Fatalf("first reports: %v", first)
	}
	f, ok := first[0].(daemonfeed.ImageRefreshReportFailed)
	if !ok || f.Image != a.Image || f.Error != a.Pull.Purpose+" failed with status 1: "+cause {
		t.Fatalf("first report: %#v", first[0])
	}
	unblock()
	<-done
	if got := logs.take(); !slices.Equal(got, []slog.Level{slog.LevelDebug}) {
		t.Fatalf("second logs: %v", got)
	}
	second := reports.taken()
	if len(second) != 1 {
		t.Fatalf("second reports: %v", second)
	}
	f, ok = second[0].(daemonfeed.ImageRefreshReportFailed)
	if !ok || f.Image != b.Image || f.Error != b.Pull.Purpose+" failed with status 1: "+cause {
		t.Fatalf("second report: %#v", second[0])
	}
	// A second pass must not generate more warnings or dashboard failures.
	executor.execute = func(c *core.CommandSpec) (core.CommandOutput, error) {
		if c.Purpose == a.Pull.Purpose || c.Purpose == b.Pull.Purpose {
			return core.CommandOutput{Status: 1, Stderr: []byte(cause)}, nil
		}
		return core.CommandOutput{Stdout: []byte("id")}, nil
	}
	refreshHostImages(&a.Host, plan, executor, recorder)
	if got := logs.take(); !slices.Equal(got, []slog.Level{slog.LevelDebug, slog.LevelDebug}) {
		t.Fatalf("repeat logs: %v", got)
	}
	if got := reports.taken(); len(got) != 0 {
		t.Fatalf("repeat reports: %v", got)
	}
	executor.execute = func(c *core.CommandSpec) (core.CommandOutput, error) {
		if c.Purpose == a.Pull.Purpose {
			return core.CommandOutput{Status: 1, Stderr: []byte("disk full")}, nil
		}
		return core.CommandOutput{Stdout: []byte("id")}, nil
	}
	refreshOneHost(a, executor, recorder)
	if got := logs.take(); !slices.Equal(got, []slog.Level{slog.LevelWarn}) {
		t.Fatalf("changed cause logs: %v", got)
	}
}

func TestImageRefreshCauseOwnershipAcrossHostsAndRecovery(t *testing.T) {
	var reports refreshReports
	logs := &refreshLogCapture{}
	recorder := newImageRefreshRecorder(reports.record(), slog.New(logs))
	status := 1
	failure := &daemonfeed.RefreshCommandError{Operation: "pull", Status: &status, Cause: "socket denied"}
	a := refreshSubject{hostID: "one", host: "one", image: "a"}
	b := refreshSubject{hostID: "one", host: "one", image: "b"}
	other := refreshSubject{hostID: "two", host: "two", image: "a"}
	var wg sync.WaitGroup
	for _, subject := range []refreshSubject{a, other} {
		wg.Add(1)
		go func() { defer wg.Done(); recorder.record(subject, failure) }()
	}
	wg.Wait()
	if got := logs.take(); !slices.Equal(got, []slog.Level{slog.LevelWarn, slog.LevelWarn}) {
		t.Fatalf("hosts: %v", got)
	}
	recorder.record(b, failure)
	recorder.record(a, nil)
	recorder.record(a, failure)
	if got := logs.take(); !slices.Equal(got, []slog.Level{slog.LevelDebug, slog.LevelDebug}) {
		t.Fatalf("shared cause: %v", got)
	}
	recorder.finishHost("one", true)
	recorder.record(a, nil)
	recorder.record(b, nil)
	recorder.finishHost("one", true)
	recorder.record(a, failure)
	if got := logs.take(); !slices.Equal(got, []slog.Level{slog.LevelWarn}) {
		t.Fatalf("recovered cause: %v", got)
	}
	// Recovery takes effect within a pass: once the cause's last holder
	// succeeds, another image failing with it is news.
	recorder.finishHost("one", false)
	recorder.record(a, nil)
	recorder.record(b, failure)
	if got := logs.take(); !slices.Equal(got, []slog.Level{slog.LevelWarn}) {
		t.Fatalf("cause after its last holder recovered: %v", got)
	}
	recorder.record(b, nil)
	recorder.finishHost("one", true)
	recorder.retainHosts(map[string]struct{}{"two": {}})
	recorder.record(b, failure)
	if got := logs.take(); !slices.Equal(got, []slog.Level{slog.LevelWarn}) {
		t.Fatalf("removed cause: %v", got)
	}

	t.Run("platforms retain independent failures", func(t *testing.T) {
		var reports refreshReports
		logs := &refreshLogCapture{}
		recorder := newImageRefreshRecorder(reports.record(), slog.New(logs))
		host := core.ImageHost{Kind: core.ImageHostLocalDocker}
		platformA, platformB := "linux/amd64", "linux/arm64"
		a, ok := core.ImageRefreshFor(host, "example:latest", &platformA, core.ImagePullPolicyAuto)
		if !ok {
			t.Fatal("platform A must be refreshed")
		}
		b, ok := core.ImageRefreshFor(host, "example:latest", &platformB, core.ImagePullPolicyAuto)
		if !ok {
			t.Fatal("platform B must be refreshed")
		}
		executor := &imageTestExecutor{}
		executor.execute = func(c *core.CommandSpec) (core.CommandOutput, error) {
			if reflect.DeepEqual(c.Args, a.Pull.Args) {
				return core.CommandOutput{Status: 1, Stderr: []byte("socket denied")}, nil
			}
			return core.CommandOutput{Stdout: []byte("id")}, nil
		}
		plan := targets.ImageRefreshPlan{Pulls: []core.ImageRefresh{a, b}}
		refreshHostImages(&host, plan, executor, recorder)
		if got := logs.take(); !slices.Equal(got, []slog.Level{slog.LevelWarn}) {
			t.Fatalf("first pass logs: %v", got)
		}
		reports.taken()
		refreshHostImages(&host, plan, executor, recorder)
		if got := logs.take(); !slices.Equal(got, []slog.Level{slog.LevelDebug}) {
			t.Fatalf("second pass logs: %v", got)
		}
		if got := reports.taken(); len(got) != 0 {
			t.Fatalf("second pass reports: %v", got)
		}

		// Swap distinct failures between images, then exercise recovery at pass boundaries.
		a = imageRefreshOf(t, core.ImageHostLocalDocker, "first:latest")
		b = imageRefreshOf(t, core.ImageHostLocalDocker, "second:latest")
		plan = targets.ImageRefreshPlan{Pulls: []core.ImageRefresh{a, b}}
		causes := map[string]string{a.Pull.Purpose: "A", b.Pull.Purpose: "B"}
		executor.execute = func(c *core.CommandSpec) (core.CommandOutput, error) {
			if cause := causes[c.Purpose]; cause != "" {
				return core.CommandOutput{Status: 1, Stderr: []byte(cause)}, nil
			}
			return core.CommandOutput{Stdout: []byte("id")}, nil
		}
		pass := func(want []slog.Level) {
			t.Helper()
			complete := refreshHostImages(&host, plan, executor, recorder)
			recorder.finishHost(imageHostID(&host), complete)
			if !complete {
				t.Fatal("pass incomplete")
			}
			if got := logs.take(); !slices.Equal(got, want) {
				t.Fatalf("pass logs: %v, want %v", got, want)
			}
		}
		pass([]slog.Level{slog.LevelWarn, slog.LevelWarn})
		causes[a.Pull.Purpose], causes[b.Pull.Purpose] = "B", "A"
		pass([]slog.Level{slog.LevelDebug, slog.LevelDebug})
		causes[a.Pull.Purpose], causes[b.Pull.Purpose] = "C", "C"
		pass([]slog.Level{slog.LevelWarn, slog.LevelDebug})
		causes[a.Pull.Purpose] = ""
		pass([]slog.Level{slog.LevelDebug})
		causes[b.Pull.Purpose] = ""
		pass(nil)
		causes[a.Pull.Purpose] = "C"
		pass([]slog.Level{slog.LevelWarn})
	})
	t.Run("SSH arguments distinguish hosts with the same label", func(t *testing.T) {
		var reports refreshReports
		logs := &refreshLogCapture{}
		recorder := newImageRefreshRecorder(reports.record(), slog.New(logs))
		hostA := core.ImageHost{Kind: core.ImageHostSshDocker, SSH: &core.SshTarget{Destination: "builder", SSHArgs: []string{"-p", "2222"}}}
		hostB := core.ImageHost{Kind: core.ImageHostSshDocker, SSH: &core.SshTarget{Destination: "builder", SSHArgs: []string{"-p", "2223"}}}
		if hostA.Label() != hostB.Label() {
			t.Fatalf("labels differ: %q and %q", hostA.Label(), hostB.Label())
		}
		a, ok := core.ImageRefreshFor(hostA, "example:latest", nil, core.ImagePullPolicyAuto)
		if !ok {
			t.Fatal("host A must be refreshed")
		}
		b, ok := core.ImageRefreshFor(hostB, "example:latest", nil, core.ImagePullPolicyAuto)
		if !ok {
			t.Fatal("host B must be refreshed")
		}
		failing := &imageTestExecutor{}
		failing.execute = func(c *core.CommandSpec) (core.CommandOutput, error) {
			if c.Purpose == a.Pull.Purpose {
				return core.CommandOutput{Status: 1, Stderr: []byte("socket denied")}, nil
			}
			return core.CommandOutput{Stdout: []byte("id")}, nil
		}
		succeeding := &imageTestExecutor{}
		succeeding.execute = func(*core.CommandSpec) (core.CommandOutput, error) {
			return core.CommandOutput{Stdout: []byte("id")}, nil
		}
		refreshOneHost(a, failing, recorder)
		refreshOneHost(b, failing, recorder)
		if got := logs.take(); !slices.Equal(got, []slog.Level{slog.LevelWarn, slog.LevelWarn}) {
			t.Fatalf("separate hosts: %v", got)
		}
		reports.taken()
		refreshOneHost(a, succeeding, recorder)
		refreshOneHost(b, failing, recorder)
		if got := logs.take(); !slices.Equal(got, []slog.Level{slog.LevelDebug}) {
			t.Fatalf("after one recovers: %v", got)
		}
		if got := reports.taken(); len(got) != 0 {
			t.Fatalf("repeat reports: %v", got)
		}
	})

	t.Run("transport error preserves the error chain", func(t *testing.T) {
		var reports refreshReports
		recorder := newImageRefreshRecorder(reports.record(), slog.New(slog.NewTextHandler(io.Discard, nil)))
		refresh := imageRefreshOf(t, core.ImageHostLocalPodman, "example:latest")
		inner := fmt.Errorf("start podman: %w", &os.PathError{Op: "fork/exec", Path: "/usr/bin/podman", Err: syscall.EACCES})
		executor := &imageTestExecutor{}
		executor.execute = func(c *core.CommandSpec) (core.CommandOutput, error) {
			if c.Purpose == refresh.Pull.Purpose {
				return core.CommandOutput{}, inner
			}
			return core.CommandOutput{Stdout: []byte("id")}, nil
		}
		refreshOneHost(refresh, executor, recorder)
		got := reports.taken()
		if len(got) != 1 {
			t.Fatalf("reports: %v", got)
		}
		failure, ok := got[0].(daemonfeed.ImageRefreshReportFailed)
		want := refresh.Pull.Purpose + " could not run: " + errorChainText(inner)
		if !ok || failure.Error != want {
			t.Fatalf("report = %#v, want error %q", got[0], want)
		}
	})

}

func TestImageRefreshAppleStatusFailureIsReportedForHost(t *testing.T) {
	var reports refreshReports
	logs := &refreshLogCapture{}
	recorder := newImageRefreshRecorder(reports.record(), slog.New(logs))
	a := imageRefreshOf(t, core.ImageHostAppleContainer, "one:latest")
	b := imageRefreshOf(t, core.ImageHostAppleContainer, "two:latest")
	calls := 0
	executor := &imageTestExecutor{}
	executor.execute = func(c *core.CommandSpec) (core.CommandOutput, error) {
		calls++
		return core.CommandOutput{Status: 1, Stderr: []byte("status unavailable")}, nil
	}
	refreshHostImages(&a.Host, targets.ImageRefreshPlan{Pulls: []core.ImageRefresh{a, b}}, executor, recorder)
	// A failed status check may be brief, so each image checks again; the
	// repeat is the host's cause already reported, and nothing is pulled.
	if calls != 2 {
		t.Fatalf("commands: %d", calls)
	}
	if got := logs.take(); !slices.Equal(got, []slog.Level{slog.LevelWarn, slog.LevelDebug}) {
		t.Fatalf("logs: %v", got)
	}
	got := reports.taken()
	if len(got) != 1 {
		t.Fatalf("reports: %v", got)
	}
	if f, ok := got[0].(daemonfeed.ImageRefreshReportHostFailed); !ok || f.Host != a.Host.Label() || !strings.Contains(f.Error, "status unavailable") {
		t.Fatalf("host report: %#v", got[0])
	}
	executor.execute = func(c *core.CommandSpec) (core.CommandOutput, error) {
		if c.Program == "container" && slices.Equal(c.Args, []string{"system", "status", "--format", "json"}) {
			return core.CommandOutput{Stdout: []byte(`{"status":"running"}`)}, nil
		}
		if c.Purpose == a.Pull.Purpose {
			return core.CommandOutput{Status: 1, Stderr: []byte("status unavailable")}, nil
		}
		return core.CommandOutput{Stdout: []byte("id")}, nil
	}
	// The status check succeeding is recovery, so the pull failing with the
	// same diagnostic is news again.
	refreshHostImages(&a.Host, targets.ImageRefreshPlan{Pulls: []core.ImageRefresh{a}}, executor, recorder)
	if got := logs.take(); !slices.Equal(got, []slog.Level{slog.LevelWarn}) {
		t.Fatalf("same cause after status recovery: %v", got)
	}
	got = reports.taken()
	if len(got) != 1 {
		t.Fatalf("image reports: %v", got)
	}
	if f, ok := got[0].(daemonfeed.ImageRefreshReportFailed); !ok || f.Image != a.Image || !strings.Contains(f.Error, "status unavailable") {
		t.Fatalf("image report: %#v", got[0])
	}
	// The pull still holds the cause, so the status check failing with the
	// same exit status and diagnostic is the cause already reported.
	executor.execute = func(c *core.CommandSpec) (core.CommandOutput, error) {
		return core.CommandOutput{Status: 1, Stderr: []byte("status unavailable")}, nil
	}
	refreshHostImages(&a.Host, targets.ImageRefreshPlan{Pulls: []core.ImageRefresh{a}}, executor, recorder)
	if got := logs.take(); !slices.Equal(got, []slog.Level{slog.LevelDebug}) {
		t.Fatalf("status failure with the pull's cause: %v", got)
	}
	got = reports.taken()
	if len(got) != 1 {
		t.Fatalf("host reports: %v", got)
	}
	if _, ok := got[0].(daemonfeed.ImageRefreshReportHostFailed); !ok {
		t.Fatalf("host report: %#v", got[0])
	}
	// Establish two image causes, interrupt the next pass at engine status,
	// then confirm both causes remain known on the following complete pass.
	plan := targets.ImageRefreshPlan{Pulls: []core.ImageRefresh{a, b}}
	causes := map[string]string{a.Pull.Purpose: "A", b.Pull.Purpose: "B"}
	statusFails := false
	executor.execute = func(c *core.CommandSpec) (core.CommandOutput, error) {
		if c.Program == "container" && slices.Equal(c.Args, []string{"system", "status", "--format", "json"}) {
			if statusFails {
				return core.CommandOutput{Status: 1, Stderr: []byte("status down")}, nil
			}
			return core.CommandOutput{Stdout: []byte(`{"status":"running"}`)}, nil
		}
		if cause := causes[c.Purpose]; cause != "" {
			return core.CommandOutput{Status: 1, Stderr: []byte(cause)}, nil
		}
		return core.CommandOutput{Stdout: []byte("id")}, nil
	}
	pass := func() bool {
		complete := refreshHostImages(&a.Host, plan, executor, recorder)
		recorder.finishHost(imageHostID(&a.Host), complete)
		return complete
	}
	if !pass() {
		t.Fatal("first pass incomplete")
	}
	if got := logs.take(); !slices.Equal(got, []slog.Level{slog.LevelWarn, slog.LevelWarn}) {
		t.Fatalf("first logs: %v", got)
	}
	statusFails = true
	if pass() {
		t.Fatal("status failure completed pass")
	}
	logs.take()
	statusFails = false
	if !pass() {
		t.Fatal("final pass incomplete")
	}
	if got := logs.take(); !slices.Equal(got, []slog.Level{slog.LevelDebug, slog.LevelDebug}) {
		t.Fatalf("after interruption: %v", got)
	}

	// A status check that reports a stopped engine has recovered, even
	// though the stopped engine cuts the pass short: the same status error
	// afterwards is news again.
	statusFails = true
	pass()
	logs.take()
	statusStopped := true
	stopped := executor.execute
	executor.execute = func(c *core.CommandSpec) (core.CommandOutput, error) {
		if statusStopped && c.Program == "container" && slices.Equal(c.Args, []string{"system", "status", "--format", "json"}) {
			return core.CommandOutput{Status: 1, Stdout: []byte(`{"status":"unregistered"}`)}, nil
		}
		return stopped(c)
	}
	if pass() {
		t.Fatal("a stopped engine completed the pass")
	}
	statusStopped = false
	pass()
	if got := logs.take(); !slices.Equal(got, []slog.Level{slog.LevelWarn, slog.LevelDebug}) {
		t.Fatalf("status failure after a stopped engine: %v", got)
	}

	// A daemon that cannot execute the engine fails the pull and the next
	// image's status probe for the same reason: one warning, two notices
	// that each name their own operation.
	for _, subject := range []refreshSubject{hostRefreshSubject(&a.Host, refreshStepEngineStatus), imageRefreshSubject(&a), imageRefreshSubject(&b)} {
		recorder.record(subject, nil)
	}
	recorder.finishHost(imageHostID(&a.Host), true)
	logs.take()
	reports.taken()
	missing := fmt.Errorf("start container: %w", &os.PathError{Op: "fork/exec", Path: "/usr/local/bin/container", Err: syscall.ENOENT})
	probes := 0
	executor.execute = func(c *core.CommandSpec) (core.CommandOutput, error) {
		if c.Program == "container" && slices.Equal(c.Args, []string{"system", "status", "--format", "json"}) {
			probes++
			if probes == 1 {
				return core.CommandOutput{Stdout: []byte(`{"status":"running"}`)}, nil
			}
			return core.CommandOutput{}, missing
		}
		if c.Purpose == a.Pull.Purpose {
			return core.CommandOutput{}, missing
		}
		return core.CommandOutput{Stdout: []byte("id")}, nil
	}
	refreshHostImages(&a.Host, plan, executor, recorder)
	if got := logs.take(); !slices.Equal(got, []slog.Level{slog.LevelWarn, slog.LevelDebug}) {
		t.Fatalf("pull and probe that cannot execute the engine: %v", got)
	}
	notices := reports.taken()
	if len(notices) != 2 {
		t.Fatalf("notices: %v", notices)
	}
	if f, ok := notices[0].(daemonfeed.ImageRefreshReportFailed); !ok || !strings.HasPrefix(f.Error, a.Pull.Purpose+" could not run: ") {
		t.Fatalf("pull notice: %#v", notices[0])
	}
	if f, ok := notices[1].(daemonfeed.ImageRefreshReportHostFailed); !ok || !strings.HasPrefix(f.Error, "check Apple container runtime could not run: ") {
		t.Fatalf("probe notice: %#v", notices[1])
	}
}
