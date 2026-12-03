// Port of the tests in mj-targets/src/image_pull_gate.rs.

package targets

import (
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func imagePullWaitUntil(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !condition() {
		if !time.Now().Before(deadline) {
			t.Fatal("condition was not met")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func never() bool { return false }

// A cancelled Create stops waiting instead of sitting behind a
// multi-gigabyte download.
func TestAWaitingCreateStopsWhenCancelled(t *testing.T) {
	lock := inProcessImagePullLock()
	held, err := HoldImagePull(lock, never, func() {})
	if err != nil {
		t.Fatal(err)
	}

	_, err = HoldImagePull(lock, func() bool { return true }, func() {})
	if err == nil {
		t.Fatal("a cancelled wait must not return a lock it never took")
	}
	if !strings.Contains(err.Error(), "cancelled while waiting for image download") {
		t.Fatal(err)
	}
	held.Release()
}

// The same image on the same host is one download; a different host or a
// different image is not.
func TestThePullLockIsSharedPerHostAndImage(t *testing.T) {
	podman := core.ImageHost{Kind: core.ImageHostLocalPodman}
	docker := core.ImageHost{Kind: core.ImageHostLocalDocker}
	first := ImagePullMutex(&podman, "ghcr.io/example/dev:latest")
	again := ImagePullMutex(&podman, "ghcr.io/example/dev:latest")
	if first != again {
		t.Fatal("the same image on the same host must share one lock")
	}

	otherImage := ImagePullMutex(&podman, "ghcr.io/example/other:latest")
	if first == otherImage {
		t.Fatal("another image must have its own lock")
	}

	otherHost := ImagePullMutex(&docker, "ghcr.io/example/dev:latest")
	if first == otherHost {
		t.Fatal("another host must have its own lock")
	}
}

// `mj doctor --smoke` runs its smoke test in its own process while the
// daemon may be downloading the same image. The file lock makes it wait, as
// a goroutine of the daemon would: two locks with the same file stand for
// the two processes.
//
// Hard-won: ae03cbf5: doctor/setup smoke raced the daemon image unpack and failed while the same image was downloading.
func TestASmokeTestInAnotherProcessWaitsForTheDaemonSDownload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pulls", "image.lock")
	daemon := newImagePullLock(&path)
	setup := newImagePullLock(&path)
	var holding, released atomic.Bool
	var waits atomic.Int64
	var group sync.WaitGroup
	group.Add(1)
	go func() {
		defer group.Done()
		held, err := HoldImagePull(daemon, never, func() {})
		if err != nil {
			t.Error(err)
			holding.Store(true)
			return
		}
		holding.Store(true)
		time.Sleep(400 * time.Millisecond)
		released.Store(true)
		held.Release()
	}()
	for !holding.Load() {
		time.Sleep(10 * time.Millisecond)
	}
	guard, err := HoldImagePull(setup, never, func() { waits.Add(1) })
	if err != nil {
		t.Fatal(err)
	}
	if !released.Load() {
		t.Error("the smoke test took the lock while the daemon held it")
	}
	guard.Release()
	group.Wait()
	if got := waits.Load(); got != 1 {
		t.Fatalf("waits = %d, want 1", got)
	}
}

// Launches share the image, a download waits for them, and a launch that
// arrives after the download queued does not jump ahead of it: a steady
// stream of launches must not keep a download from ever starting.
func TestAQueuedDownloadIsNotOvertakenByLaterLaunches(t *testing.T) {
	lock := inProcessImagePullLock()
	var writerEntered, writerRelease, thirdEntered, thirdRelease atomic.Bool
	var group sync.WaitGroup
	// Two launches hold the image together.
	first, err := HoldImageShared(lock, never, func() {})
	if err != nil {
		t.Fatal(err)
	}
	second, err := HoldImageShared(lock, never, func() {})
	if err != nil {
		t.Fatal(err)
	}
	if readers := lock.snapshot().readers; readers != 2 {
		t.Fatalf("readers = %d", readers)
	}

	group.Add(1)
	go func() {
		defer group.Done()
		guard, err := HoldImagePull(lock, never, func() {})
		if err != nil {
			t.Error(err)
			return
		}
		writerEntered.Store(true)
		imagePullWaitUntil(t, writerRelease.Load)
		guard.Release()
	}()
	imagePullWaitUntil(t, func() bool { return lock.snapshot().waitingWriters == 1 })
	if writerEntered.Load() {
		t.Fatal("the download entered while launches held the image")
	}

	group.Add(1)
	go func() {
		defer group.Done()
		guard, err := HoldImageShared(lock, never, func() {})
		if err != nil {
			t.Error(err)
			return
		}
		thirdEntered.Store(true)
		imagePullWaitUntil(t, thirdRelease.Load)
		guard.Release()
	}()
	time.Sleep(400 * time.Millisecond)
	if thirdEntered.Load() {
		t.Fatal("a launch overtook the queued download")
	}

	first.Release()
	time.Sleep(400 * time.Millisecond)
	if writerEntered.Load() {
		t.Fatal("the download started while a launch still held the image")
	}
	second.Release()
	imagePullWaitUntil(t, writerEntered.Load)
	time.Sleep(400 * time.Millisecond)
	if thirdEntered.Load() {
		t.Fatal("a launch ran during the download")
	}
	writerRelease.Store(true)
	imagePullWaitUntil(t, thirdEntered.Load)
	thirdRelease.Store(true)
	group.Wait()
	if state := lock.snapshot(); state != (imagePullLockState{}) {
		t.Fatalf("state = %+v", state)
	}
}

// A download that is cancelled while queued must not keep later launches
// waiting for it.
func TestACancelledQueuedDownloadLetsWaitingLaunchesIn(t *testing.T) {
	lock := inProcessImagePullLock()
	var cancelled, readerEntered atomic.Bool
	var group sync.WaitGroup
	held, err := HoldImageShared(lock, never, func() {})
	if err != nil {
		t.Fatal(err)
	}
	writer := make(chan error, 1)
	go func() {
		guard, err := HoldImagePull(lock, cancelled.Load, func() {})
		if err == nil {
			guard.Release()
		}
		writer <- err
	}()
	imagePullWaitUntil(t, func() bool { return lock.snapshot().waitingWriters == 1 })
	group.Add(1)
	go func() {
		defer group.Done()
		guard, err := HoldImageShared(lock, never, func() {})
		if err != nil {
			t.Error(err)
			return
		}
		readerEntered.Store(true)
		guard.Release()
	}()
	time.Sleep(400 * time.Millisecond)
	if readerEntered.Load() {
		t.Fatal("a launch entered ahead of the queued download")
	}

	cancelled.Store(true)
	err = <-writer
	if err == nil || !strings.Contains(err.Error(), "cancelled while waiting") {
		t.Fatalf("%v", err)
	}
	imagePullWaitUntil(t, readerEntered.Load)
	held.Release()
	group.Wait()
	if waiting := lock.snapshot().waitingWriters; waiting != 0 {
		t.Fatalf("waiting writers = %d", waiting)
	}
}

// Launches in separate processes share the image through the file lock
// too, and a download in another process still excludes them.
func TestLaunchesInTwoProcessesShareTheImageAndWaitForADownload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pulls", "image.lock")
	first := newImagePullLock(&path)
	second := newImagePullLock(&path)
	one, err := HoldImageShared(first, never, func() {})
	if err != nil {
		t.Fatal(err)
	}
	two, err := HoldImageShared(second, never, func() {})
	if err != nil {
		t.Fatal(err)
	}
	var waits atomic.Int64
	_, err = HoldImagePull(first, func() bool { return true }, func() { waits.Add(1) })
	if err == nil || !strings.Contains(err.Error(), "cancelled while waiting") {
		t.Fatalf("%v", err)
	}
	if got := waits.Load(); got != 1 {
		t.Fatalf("waits = %d", got)
	}
	one.Release()
	two.Release()
	pull, err := HoldImagePull(first, never, func() {})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := HoldImageShared(second, func() bool { return true }, func() {}); err == nil {
		t.Fatal("a launch in another process ran during the download")
	}
	pull.Release()
}

// imagePullEngineExecutor records the engine commands of the download step
// and answers whether the image is present, while exposing the lock's state
// to the test.
type imagePullEngineExecutor struct {
	testExecutor
	present  bool
	host     core.ImageHost
	image    string
	mu       sync.Mutex
	commands []string
	// stateDuringPull is the lock state the download command found, as
	// (readers, writer).
	stateDuringPull *[2]any
}

func newImagePullEngineExecutor(present bool, image string) *imagePullEngineExecutor {
	executor := &imagePullEngineExecutor{present: present, host: core.ImageHost{Kind: core.ImageHostLocalPodman}, image: image}
	executor.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
		executor.mu.Lock()
		defer executor.mu.Unlock()
		executor.commands = append(executor.commands, strings.Join(command.Args, " "))
		pulling := len(command.Args) > 0 && command.Args[0] == "pull"
		if pulling {
			state := ImagePullMutex(&executor.host, executor.image).snapshot()
			executor.stateDuringPull = &[2]any{state.readers, state.writerActive}
		}
		status := 0
		if !pulling && !executor.present {
			status = 1
		}
		return core.CommandOutput{Status: status, Stdout: []byte("sha256:image\n"), Stderr: []byte{}}, nil
	}
	return executor
}

func imagePullPodmanTarget(image string) *core.TargetsTargetTemplate {
	return &core.TargetsTargetTemplate{
		Kind: core.TargetsTargetTemplateLocalPodman,
		Container: &core.TargetsContainerTemplate{
			Image:        image,
			PullPolicy:   core.ImagePullPolicyMissing,
			ExtraRunArgs: []string{},
		},
	}
}

// A launch whose image is absent downloads it once, under the exclusive
// lock with no launch running, and runs again under the shared lock; a
// launch whose image another launch downloaded meanwhile downloads nothing.
func TestALaunchThatFindsItsImageAbsentDownloadsItExclusivelyAndRunsAgain(t *testing.T) {
	const image = "example.test/miss-then-pull:1"
	for _, alreadyDownloaded := range []bool{false, true} {
		executor := newImagePullEngineExecutor(alreadyDownloaded, image)
		podman := core.ImageHost{Kind: core.ImageHostLocalPodman}
		lock := ImagePullMutex(&podman, image)
		attempts := 0
		created, err := WithImageForLaunch(imagePullPodmanTarget(image), executor, func(gate LaunchImageGate) (CreationAttempt[string], error) {
			if gate != LaunchImageGateSharedPullOnMiss {
				t.Errorf("gate = %v", gate)
			}
			state := lock.snapshot()
			if state.readers != 1 || state.writerActive {
				t.Errorf("state = %+v", state)
			}
			attempts++
			if attempts == 1 {
				return CreationImageMissing[string](), nil
			}
			return CreationCreated("container"), nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if created != "container" || attempts != 2 {
			t.Fatalf("created %q after %d attempts", created, attempts)
		}
		executor.mu.Lock()
		commands := append([]string(nil), executor.commands...)
		duringPull := executor.stateDuringPull
		executor.mu.Unlock()
		pulls := 0
		for _, line := range commands {
			if strings.HasPrefix(line, "pull") {
				pulls++
			}
		}
		wantPulls := 1
		if alreadyDownloaded {
			wantPulls = 0
		}
		if pulls != wantPulls {
			t.Fatalf("%d pulls: %q", pulls, commands)
		}
		var want *[2]any
		if !alreadyDownloaded {
			want = &[2]any{0, true}
		}
		if !reflect.DeepEqual(duringPull, want) {
			t.Fatalf("the download ran exclusively: %v", duringPull)
		}
		if state := lock.snapshot(); state.readers != 0 || state.writerActive {
			t.Fatalf("state = %+v", state)
		}
	}
}

// An image that something outside Mjolnir keeps removing is reported after
// a bounded number of downloads, not retried forever.
func TestALaunchStopsDownloadingAnImageThatKeepsDisappearing(t *testing.T) {
	const image = "example.test/keeps-disappearing:1"
	executor := newImagePullEngineExecutor(false, image)
	attempts := 0
	_, err := WithImageForLaunch(imagePullPodmanTarget(image), executor, func(LaunchImageGate) (CreationAttempt[struct{}], error) {
		attempts++
		return CreationImageMissing[struct{}](), nil
	})
	if err == nil || !strings.Contains(err.Error(), "was removed") {
		t.Fatalf("%v", err)
	}
	if attempts != maxLaunchPulls+1 {
		t.Fatalf("attempts = %d", attempts)
	}
	executor.mu.Lock()
	defer executor.mu.Unlock()
	pulls := 0
	for _, line := range executor.commands {
		if strings.HasPrefix(line, "pull") {
			pulls++
		}
	}
	if pulls != maxLaunchPulls {
		t.Fatalf("%d pulls: %q", pulls, executor.commands)
	}
}

// Arguments that change which image `podman run` wants, or how it pulls,
// keep the launch on the path where `podman run` decides.
func TestPlatformAndPullArgumentsKeepALaunchOnTheExclusivePath(t *testing.T) {
	gate := func(policy core.ImagePullPolicy, args ...string) LaunchImageGate {
		return LaunchImageGateFor(&core.TargetsTargetTemplate{
			Kind: core.TargetsTargetTemplateLocalPodman,
			Container: &core.TargetsContainerTemplate{
				Image:        "example.test/gate:1",
				PullPolicy:   policy,
				ExtraRunArgs: append([]string{}, args...),
			},
		})
	}
	if got := gate(core.ImagePullPolicyMissing); got != LaunchImageGateSharedPullOnMiss {
		t.Fatalf("%v", got)
	}
	if got := gate(core.ImagePullPolicyNever); got != LaunchImageGateShared {
		t.Fatalf("%v", got)
	}
	for _, args := range [][]string{
		{"--platform=linux/amd64"},
		{"--platform", "linux/amd64"},
		{"--arch=amd64"},
		{"--os", "linux"},
		{"--variant=v8"},
	} {
		if got := gate(core.ImagePullPolicyMissing, args...); got != LaunchImageGateExclusive {
			t.Fatalf("%q: %v", args, got)
		}
		if got := gate(core.ImagePullPolicyNever, args...); got != LaunchImageGateShared {
			t.Fatalf("%q: %v", args, got)
		}
	}
	for _, args := range [][]string{{"--pull=always"}, {"--pull", "never"}} {
		for _, policy := range []core.ImagePullPolicy{core.ImagePullPolicyMissing, core.ImagePullPolicyNever} {
			if got := gate(policy, args...); got != LaunchImageGateExclusive {
				t.Fatalf("%v %q: %v", policy, args, got)
			}
		}
	}
	// A flag that only shares a prefix is not the flag.
	if got := gate(core.ImagePullPolicyMissing, "--platformish=1", "--pull-extra"); got != LaunchImageGateSharedPullOnMiss {
		t.Fatalf("%v", got)
	}
}
