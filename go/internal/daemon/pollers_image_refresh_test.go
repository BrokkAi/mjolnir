// Port of the tests of mj-daemon/src/pollers/tests.rs that exercise the
// image refresher of pollers/quota.rs.

package daemon

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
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
	if _, _, _, ok := refreshOneHost(refresh(), stopped, reports.record()); ok {
		t.Fatal("a stopped service has nothing to record")
	}
	if want := []string{"container system status --format json"}; !slices.Equal(stopped.commands, want) {
		t.Fatalf("a stopped service is observed, never started, and nothing is pulled: %v", stopped.commands)
	}
	if got := reports.taken(); len(got) != 0 {
		t.Fatalf("reports = %v", got)
	}

	running := newExecutor(true, "")
	host, image, failure, ok := refreshOneHost(refresh(), running, reports.record())
	if !ok || host != "apple container" || image != "ghcr.io/example/dev:latest" || failure != nil {
		t.Fatalf("refresh = %q %q %v %v", host, image, failure, ok)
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
		_, _, failure, ok := refreshOneHost(refresh(), failing, reports.record())
		if !ok {
			t.Fatal("the failure is returned for the daemon to report")
		}
		if failure == nil || !strings.Contains(*failure, "image store unavailable") {
			t.Fatalf("failure = %v", failure)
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
	lastFailures := map[string]string{}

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
	recordRefreshResult(lastFailures, broken.Host.Label(), broken.Image, &reported, reports.record())

	if _, err := RefreshHostImage(&healthy, executor, reports.record()); err != nil {
		t.Fatalf("the second host still refreshes: %v", err)
	}
	recordRefreshResult(lastFailures, healthy.Host.Label(), healthy.Image, nil, reports.record())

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
		results := refreshHostImages(&host, plan, executor, func(daemonfeed.ImageRefreshReport) {})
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
		for _, result := range results {
			if result.V2 != nil {
				failedResult = result.V1
				break
			}
		}
		if failedResult != failedImage {
			t.Fatalf("the failed image is %q, want %q", failedResult, failedImage)
		}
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
	lastFailures := map[string]string{}
	host := "podman on builder.example.test"
	image := "ghcr.io/example/dev:latest"
	fail := func(message string) {
		recordRefreshResult(lastFailures, host, image, &message, reports.record())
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
	recordRefreshResult(lastFailures, host, image, nil, reports.record())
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
