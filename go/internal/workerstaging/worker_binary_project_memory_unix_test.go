// Port of the tests in mj-worker-staging/src/worker_binary/project_memory.rs.

//go:build unix

package workerstaging

import (
	"bytes"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// memorySeedTransfer runs commands locally and either pauses the seed's
// stdin after 128 KiB until released, or truncates it there (Rust's
// LocalTransfer with Transfer::Paused or Transfer::Truncated).
type memorySeedTransfer struct {
	core.ProcessExecutor
	// paused is nil for a truncated transfer.
	paused *memorySeedPause
}

type memorySeedPause struct {
	reached chan<- struct{}
	release <-chan struct{}
	// restrictedPath replaces PATH for the target command, to exercise a
	// branch of the lock acquisition that the host's own PATH would not
	// take.
	restrictedPath *string
}

func (e memorySeedTransfer) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e memorySeedTransfer) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return e.ExecuteWithStdin(command, input)
}

func (memorySeedTransfer) CancellationRequestedWithoutDeadline() bool { return false }

func (memorySeedTransfer) PauseDeadline() *core.DeadlinePause { return core.DeadlinePauseNone() }

func (e memorySeedTransfer) ExecuteWithStdin(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	if e.paused == nil {
		sent, err := io.ReadAll(input)
		if err != nil {
			return core.CommandOutput{}, err
		}
		if len(sent) > 128*1024 {
			sent = sent[:128*1024]
		}
		return e.ProcessExecutor.ExecuteWithStdin(command, bytes.NewReader(sent))
	}
	paused := &memorySeedPausedRead{input: input, pause: e.paused}
	if path := e.paused.restrictedPath; path != nil {
		restricted := *command
		restricted.Env = maps.Clone(command.Env)
		if restricted.Env == nil {
			restricted.Env = map[string]string{}
		}
		restricted.Env["PATH"] = *path
		return e.ProcessExecutor.ExecuteWithStdin(&restricted, paused)
	}
	return e.ProcessExecutor.ExecuteWithStdin(command, paused)
}

func memorySeedStagingNames(t *testing.T, parent string) []string {
	t.Helper()
	entries, err := os.ReadDir(parent)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".memory-seed-stage") {
			names = append(names, entry.Name())
		}
	}
	slices.Sort(names)
	return names
}

// memorySeedTargetLockIsHeld reports whether another process holds the
// target's staging lock, probed from a process that is not the transfer's
// shell.
func memorySeedTargetLockIsHeld(t *testing.T, lock string) bool {
	t.Helper()
	if _, err := exec.LookPath("flock"); err == nil {
		probe := core.NewCommandSpec("flock", []string{"-n", lock, "true"})
		output, err := core.ProcessExecutor{}.Execute(&probe)
		if err != nil {
			t.Fatalf("probe the memory seed lock: %v", err)
		}
		return output.Status != 0
	}
	// macOS has no flock utility; the transfer's own lock branch uses perl
	// there, so probe the same way.
	probe := core.NewCommandSpec("perl", []string{
		"-MFcntl=:flock",
		"-e",
		`open(my $f, "<", $ARGV[0]) or die $!; exit(flock($f, LOCK_EX|LOCK_NB) ? 3 : 0)`,
		lock,
	})
	output, err := core.ProcessExecutor{}.Execute(&probe)
	if err != nil {
		t.Fatalf("the platform lock probe needs perl: %v", err)
	}
	return output.Status == 0
}

// memorySeedPathWithoutFlock is a PATH holding the tools the seed transfer
// needs but not flock, as a macOS host has, so the perl lock branch runs on
// every platform.
func memorySeedPathWithoutFlock(t *testing.T, root string) string {
	t.Helper()
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0o777); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"sh", "tar", "mkdir", "rm", "mv", "perl"} {
		tool := ""
		for _, directory := range filepath.SplitList(os.Getenv("PATH")) {
			candidate := filepath.Join(directory, name)
			if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() {
				tool = candidate
				break
			}
		}
		if tool == "" {
			t.Fatalf("the seed transfer test needs %s on PATH", name)
		}
		if err := os.Symlink(tool, filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Lstat(filepath.Join(bin, "flock")); err == nil {
		t.Fatal("the restricted PATH must not hold flock")
	}
	return bin
}

type memorySeedPausedRead struct {
	input  io.Reader
	pause  *memorySeedPause
	sent   int
	paused bool
}

func (r *memorySeedPausedRead) Read(buffer []byte) (int, error) {
	if r.sent >= 128*1024 && !r.paused {
		r.paused = true
		r.pause.reached <- struct{}{}
		<-r.pause.release
	}
	read, err := r.input.Read(buffer)
	r.sent += read
	return read, err
}

func TestSeedTransferPublishesOnlyAfterExtractionAndCleansCorruptTar(t *testing.T) {
	temp := t.TempDir()
	seed := filepath.Join(temp, "source")
	parent := filepath.Join(temp, "profile/projects/replica")
	destination := filepath.Join(parent, ".hel-memory-seed")
	for _, directory := range []string{seed, destination} {
		if err := os.MkdirAll(directory, 0o777); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(seed, "note.md"), bytes.Repeat([]byte{'x'}, 512*1024), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(destination, "old.md"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: filepath.Join(temp, "session-1")}
	reached := make(chan struct{}, 1)
	releaseGate := make(chan struct{})
	executor := memorySeedTransfer{paused: &memorySeedPause{reached: reached, release: releaseGate}}
	// A failing assertion still releases the transfer instead of leaving it
	// blocked (Rust's ReleaseOnDrop).
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseGate) }) }
	defer release()
	work := make(chan error, 1)
	go func() {
		work <- InstallMemorySeed(executor, &locator, "session-1", seed, destination)
	}()
	select {
	case <-reached:
	case <-time.After(10 * time.Second):
		release()
		t.Fatalf("seed transfer did not reach its gate: %v", <-work)
	}
	old, err := os.ReadFile(filepath.Join(destination, "old.md"))
	if err != nil {
		t.Fatal(err)
	}
	if string(old) != "old" {
		t.Fatalf("%q", old)
	}
	if _, err := os.Stat(filepath.Join(destination, "note.md")); !os.IsNotExist(err) {
		t.Fatalf("the seed was published before its extraction finished: %v", err)
	}
	release()
	if err := <-work; err != nil {
		t.Fatal(err)
	}
	note, err := os.ReadFile(filepath.Join(destination, "note.md"))
	if err != nil {
		t.Fatal(err)
	}
	if len(note) != 512*1024 {
		t.Fatalf("%d bytes", len(note))
	}
	if _, err := os.Stat(filepath.Join(destination, "old.md")); !os.IsNotExist(err) {
		t.Fatalf("the old seed survived: %v", err)
	}
	if err := InstallMemorySeed(memorySeedTransfer{}, &locator, "session-1", seed, destination); err == nil {
		t.Fatal("a truncated seed transfer succeeded")
	}
	note, err = os.ReadFile(filepath.Join(destination, "note.md"))
	if err != nil {
		t.Fatal(err)
	}
	if len(note) != 512*1024 {
		t.Fatalf("%d bytes", len(note))
	}
	entries, err := os.ReadDir(parent)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".memory-seed-stage") {
			t.Fatalf("a staging directory was left: %s", entry.Name())
		}
	}
}

func TestInstallMemorySeedSweepsAbandonedStagingDirectories(t *testing.T) {
	temp := t.TempDir()
	seed := filepath.Join(temp, "source")
	parent := filepath.Join(temp, "profile/projects/replica")
	destination := filepath.Join(parent, ".hel-memory-seed")
	write := func(path, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o666); err != nil {
			t.Fatal(err)
		}
	}
	read := func(path string) string {
		t.Helper()
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	write(filepath.Join(seed, "note.md"), "new")
	write(filepath.Join(seed, "nested/deep.md"), "deep")
	write(filepath.Join(destination, "old.md"), "old")
	for _, stale := range []string{".memory-seed-stage-1234-0-5678", ".memory-seed-stage.deadbeef"} {
		write(filepath.Join(parent, stale, "nested", "partial.md"), strings.Repeat("x", 1024))
	}
	memory := filepath.Join(parent, "memory")
	write(filepath.Join(memory, "index.md"), "keep")
	write(filepath.Join(memory, "topic/topic.md"), "keep topic")
	baseline := filepath.Join(parent, ".hel-memory-baseline")
	if err := os.MkdirAll(filepath.Join(baseline, "topic"), 0o777); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(baseline, "index.md"), "keep baseline")
	locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: filepath.Join(temp, "session-1")}

	if err := InstallMemorySeed(core.ProcessExecutor{}, &locator, "session-1", seed, destination); err != nil {
		t.Fatal(err)
	}

	if got := read(filepath.Join(destination, "note.md")); got != "new" {
		t.Fatal(got)
	}
	if got := read(filepath.Join(destination, "nested/deep.md")); got != "deep" {
		t.Fatal(got)
	}
	if _, err := os.Stat(filepath.Join(destination, "old.md")); !os.IsNotExist(err) {
		t.Fatalf("the old seed survived: %v", err)
	}
	if got := read(filepath.Join(memory, "index.md")); got != "keep" {
		t.Fatal(got)
	}
	if got := read(filepath.Join(memory, "topic/topic.md")); got != "keep topic" {
		t.Fatal(got)
	}
	if got := read(filepath.Join(baseline, "index.md")); got != "keep baseline" {
		t.Fatal(got)
	}
	entries, err := os.ReadDir(parent)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	slices.Sort(names)
	if want := []string{".hel-memory-baseline", ".hel-memory-seed", ".memory-seed.lock", "memory"}; !slices.Equal(names, want) {
		t.Fatalf("%q", names)
	}
}

func TestConcurrentMemorySeedTransfersSerializeThroughPublication(t *testing.T) {
	temp := t.TempDir()
	first := filepath.Join(temp, "first")
	second := filepath.Join(temp, "second")
	parent := filepath.Join(temp, "profile/projects/replica")
	destination := filepath.Join(parent, ".hel-memory-seed")
	for _, directory := range []string{first, second, destination} {
		if err := os.MkdirAll(directory, 0o777); err != nil {
			t.Fatal(err)
		}
	}
	for path, body := range map[string][]byte{
		filepath.Join(first, "first.md"):     bytes.Repeat([]byte{'a'}, 512*1024),
		filepath.Join(second, "second.md"):   []byte("newer"),
		filepath.Join(destination, "old.md"): []byte("old"),
	} {
		if err := os.WriteFile(path, body, 0o666); err != nil {
			t.Fatal(err)
		}
	}
	locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: filepath.Join(temp, "session-1")}
	reached := make(chan struct{}, 1)
	releaseGate := make(chan struct{})
	executor := memorySeedTransfer{paused: &memorySeedPause{reached: reached, release: releaseGate}}
	lock := filepath.Join(parent, ".memory-seed.lock")
	// A failing assertion still releases the transfers instead of leaving
	// them blocked (Rust's ReleaseOnDrop), and both are joined before the
	// temporary directory goes, as Rust's thread::scope joins them: the
	// owner stops first, its files go second. Registered after t.TempDir, so
	// it runs before the directory's removal.
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseGate) }) }
	var transfers sync.WaitGroup
	t.Cleanup(func() {
		release()
		transfers.Wait()
	})
	firstWork := make(chan error, 1)
	transfers.Go(func() { firstWork <- InstallMemorySeed(executor, &locator, "session-1", first, destination) })
	select {
	case <-reached:
	case <-time.After(10 * time.Second):
		release()
		t.Fatalf("the first seed transfer did not reach its gate: %v", <-firstWork)
	}
	staging := memorySeedStagingNames(t, parent)
	if len(staging) != 1 {
		t.Fatalf("the first transfer is extracting into its staging directory: %q", staging)
	}
	if !memorySeedTargetLockIsHeld(t, lock) {
		t.Fatal("the first transfer holds the target lock while extracting")
	}
	secondWork := make(chan error, 1)
	transfers.Go(func() {
		secondWork <- InstallMemorySeed(core.ProcessExecutor{}, &locator, "session-1", second, destination)
	})
	time.Sleep(time.Second)
	if len(secondWork) != 0 {
		t.Fatal("the second transfer waits for the first to publish")
	}
	if got := memorySeedStagingNames(t, parent); !slices.Equal(got, staging) {
		t.Fatalf("the waiting transfer must not sweep the live staging directory: %q", got)
	}
	if old, err := os.ReadFile(filepath.Join(destination, "old.md")); err != nil || string(old) != "old" {
		t.Fatalf("neither transfer has published while the first is paused: %q %v", old, err)
	}
	release()
	if err := <-firstWork; err != nil {
		t.Fatal(err)
	}
	if err := <-secondWork; err != nil {
		t.Fatal(err)
	}
	if newer, err := os.ReadFile(filepath.Join(destination, "second.md")); err != nil || string(newer) != "newer" {
		t.Fatalf("%q %v", newer, err)
	}
	for _, name := range []string{"first.md", "old.md"} {
		if _, err := os.Stat(filepath.Join(destination, name)); !os.IsNotExist(err) {
			t.Fatalf("%s survived: %v", name, err)
		}
	}
	if got := memorySeedStagingNames(t, parent); len(got) != 0 {
		t.Fatalf("neither transfer leaves a staging directory behind: %q", got)
	}
	if memorySeedTargetLockIsHeld(t, lock) {
		t.Fatal("the kernel releases the lock when the last shell exits")
	}
}

func TestInstallMemorySeedLocksThroughPerlWhenFlockIsUnavailable(t *testing.T) {
	temp := t.TempDir()
	bin := memorySeedPathWithoutFlock(t, temp)
	seed := filepath.Join(temp, "source")
	parent := filepath.Join(temp, "profile/projects/replica")
	destination := filepath.Join(parent, ".hel-memory-seed")
	for _, directory := range []string{seed, destination} {
		if err := os.MkdirAll(directory, 0o777); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(seed, "note.md"), bytes.Repeat([]byte{'x'}, 512*1024), 0o666); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(destination, "old.md"), []byte("old"), 0o666); err != nil {
		t.Fatal(err)
	}
	locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: filepath.Join(temp, "session-1")}
	reached := make(chan struct{}, 1)
	releaseGate := make(chan struct{})
	executor := memorySeedTransfer{paused: &memorySeedPause{reached: reached, release: releaseGate, restrictedPath: &bin}}
	lock := filepath.Join(parent, ".memory-seed.lock")
	// Released and joined before the temporary directory goes (see
	// TestConcurrentMemorySeedTransfersSerializeThroughPublication).
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseGate) }) }
	var transfers sync.WaitGroup
	t.Cleanup(func() {
		release()
		transfers.Wait()
	})
	work := make(chan error, 1)
	transfers.Go(func() { work <- InstallMemorySeed(executor, &locator, "session-1", seed, destination) })
	select {
	case <-reached:
	case <-time.After(10 * time.Second):
		release()
		t.Fatalf("the seed transfer did not reach its gate: %v", <-work)
	}
	if !memorySeedTargetLockIsHeld(t, lock) {
		t.Fatal("a PATH without flock must acquire the target lock through perl")
	}
	release()
	if err := <-work; err != nil {
		t.Fatal(err)
	}
	note, err := os.ReadFile(filepath.Join(destination, "note.md"))
	if err != nil || len(note) != 512*1024 {
		t.Fatalf("%d bytes, %v", len(note), err)
	}
	if _, err := os.Stat(filepath.Join(destination, "old.md")); !os.IsNotExist(err) {
		t.Fatalf("the old seed survived: %v", err)
	}
	if memorySeedTargetLockIsHeld(t, lock) {
		t.Fatal("the perl-acquired lock is released when the shell exits")
	}
}
