// Port of the tests in mj-worker-staging/src/worker_binary/project_memory.rs.

//go:build unix

package workerstaging

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// memorySeedTransfer runs commands locally and either pauses the seed's
// stdin after 128 KiB until released, or truncates it there (Rust's
// LocalTransfer with Transfer::Paused or Transfer::Truncated).
type memorySeedTransfer struct {
	core.ProcessExecutor
	// paused is nil for a truncated transfer.
	paused *memorySeedPause
	// supersededParent, when set, makes another attempt sweep this one's
	// staging directory before its publish step runs (Rust's
	// Transfer::Superseded).
	supersededParent string
}

func (e memorySeedTransfer) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	switch {
	case e.paused != nil && e.paused.restrictedPath != nil:
		restricted := *command
		restricted.Env = maps.Clone(command.Env)
		if restricted.Env == nil {
			restricted.Env = map[string]string{}
		}
		restricted.Env["PATH"] = *e.paused.restrictedPath
		return e.ProcessExecutor.Execute(&restricted)
	case e.supersededParent != "" && strings.Contains(command.Purpose, "publish"):
		entries, err := os.ReadDir(e.supersededParent)
		if err != nil {
			return core.CommandOutput{}, err
		}
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), ".memory-seed-stage") {
				if err := os.RemoveAll(filepath.Join(e.supersededParent, entry.Name())); err != nil {
					return core.CommandOutput{}, err
				}
			}
		}
	}
	return e.ProcessExecutor.Execute(command)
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
	if e.supersededParent != "" {
		return e.ProcessExecutor.ExecuteWithStdin(command, input)
	}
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
		work <- InstallMemorySeed(executor, &locator, "session-1", seed, destination, seedAttempt(1))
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
	if err := InstallMemorySeed(memorySeedTransfer{}, &locator, "session-1", seed, destination, seedAttempt(2)); err == nil {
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

	if err := InstallMemorySeed(core.ProcessExecutor{}, &locator, "session-1", seed, destination, seedAttempt(1)); err != nil {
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
	if want := []string{".hel-memory-baseline", ".hel-memory-seed", ".memory-seed.fence", ".memory-seed.lock", "memory"}; !slices.Equal(names, want) {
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
	transfers.Go(func() {
		firstWork <- InstallMemorySeed(executor, &locator, "session-1", first, destination, seedAttempt(1))
	})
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
		secondWork <- InstallMemorySeed(core.ProcessExecutor{}, &locator, "session-1", second, destination, seedAttempt(2))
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
	// The waiting transfer takes the lock as soon as the first stage ends
	// and sweeps the first's staging directory; or the first publishes
	// before that. Either way no stale publish overwrites it.
	firstResult := <-firstWork
	if err := <-secondWork; err != nil {
		t.Fatal(err)
	}
	if firstResult != nil && !strings.Contains(firstResult.Error(), "superseded") {
		t.Fatalf("an overtaken transfer must say so: %v", firstResult)
	}
	if newer, err := os.ReadFile(filepath.Join(destination, "second.md")); err != nil || string(newer) != "newer" {
		t.Fatalf("%q %v", newer, err)
	}
	for _, name := range []string{"first.md", "old.md", seedCompleteMarker} {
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
	transfers.Go(func() { work <- InstallMemorySeed(executor, &locator, "session-1", seed, destination, seedAttempt(1)) })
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

// slowLink starts each stream after a delay, as a slow link does, through a
// real operation-deadline executor.
type slowLink struct {
	core.CancellableProcessExecutor
	delay time.Duration
}

func (e slowLink) ExecuteWithStdin(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	time.Sleep(e.delay)
	return e.CancellableProcessExecutor.ExecuteWithStdin(command, input)
}

func (e slowLink) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	time.Sleep(e.delay)
	return e.CancellableProcessExecutor.ExecuteWithStdinWithoutDeadline(command, input)
}

// shimSSH is an SSH target whose `ssh` is a shim that records the stream it
// receives on the wire, then runs the remote command line in a local shell,
// as the remote side would. A `replace` file is sent instead of the real
// stream. Commands without a stream (publish, discard) run plainly and are
// listed in plain; a `fail_discard` file makes the discard fail as a dropped
// connection would (Rust's ShimSsh).
type shimSSH struct {
	core.ProcessExecutor
	directory string
	mu        sync.Mutex
	plain     []string
}

func newShimSSH(t *testing.T) *shimSSH {
	t.Helper()
	directory := t.TempDir()
	script := `#!/bin/sh
dir=$(dirname "$0")
for last; do :; done
if [ -n "$MJ_SHIM_PLAIN" ]; then
  exec sh -c "$last" < /dev/null
fi
# The stream is not sent until the remote command prints its start marker, so
# the remote command must run while stdin is still being read.
if [ -e "$dir/replace" ]; then
  cat <&0 > /dev/null &
  cat "$dir/replace" | sh -c "$last"
  status=$?
  wait
  exit $status
else
  tee "$dir/wire" | sh -c "$last"
fi
`
	if err := os.WriteFile(filepath.Join(directory, "ssh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(directory, "ssh"), 0o755); err != nil {
		t.Fatal(err)
	}
	return &shimSSH{directory: directory}
}

func shimSSHLocator(session string) core.TargetsTargetLocator {
	return core.TargetsTargetLocator{
		Kind:      core.TargetsTargetLocatorSshBare,
		SSH:       &core.SshTarget{Destination: "fake-host", SSHArgs: []string{}},
		Workspace: "/srv/mj/" + session,
	}
}

func (s *shimSSH) wire(t *testing.T) []byte {
	t.Helper()
	wire, err := os.ReadFile(filepath.Join(s.directory, "wire"))
	if err != nil {
		t.Fatal(err)
	}
	return wire
}

func (s *shimSSH) shimmed(command *core.CommandSpec) *core.CommandSpec {
	shimmed := *command
	shimmed.Env = maps.Clone(command.Env)
	if shimmed.Env == nil {
		shimmed.Env = map[string]string{}
	}
	shimmed.Env["PATH"] = s.directory + ":" + os.Getenv("PATH")
	return &shimmed
}

func (s *shimSSH) runPlain(command *core.CommandSpec) (core.CommandOutput, error) {
	s.mu.Lock()
	s.plain = append(s.plain, command.Purpose)
	s.mu.Unlock()
	shimmed := s.shimmed(command)
	shimmed.Env["MJ_SHIM_PLAIN"] = "1"
	return s.ProcessExecutor.Execute(shimmed)
}

func (s *shimSSH) takePlain() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	taken := s.plain
	s.plain = nil
	return taken
}

func (s *shimSSH) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	return s.runPlain(command)
}

func (s *shimSSH) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	if _, err := os.Stat(filepath.Join(s.directory, "fail_discard")); err == nil {
		s.mu.Lock()
		s.plain = append(s.plain, command.Purpose)
		s.mu.Unlock()
		return core.CommandOutput{}, errors.New("the connection dropped during cleanup")
	}
	return s.runPlain(command)
}

func (s *shimSSH) ExecuteWithoutDeadline(*core.CommandSpec) (core.CommandOutput, error) {
	panic("the seed install streams stdin")
}

func (s *shimSSH) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return s.ProcessExecutor.ExecuteWithStdin(s.shimmed(command), input)
}

func (*shimSSH) CancellationRequestedWithoutDeadline() bool { return false }

func (*shimSSH) PauseDeadline() *core.DeadlinePause { return core.DeadlinePauseNone() }

// memorySeedFilesUnder is every file under root, by relative path.
func memorySeedFilesUnder(t *testing.T, root string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(root, path)
		files[relative] = string(body)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func TestInstallMemorySeedGzipsOverSshAndPublishesNothingFromACutOrDamagedStream(t *testing.T) {
	const session = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	core.SetSSHConnectionSharingForTest(&core.SshSharingForTest{Kind: core.SshSharingForTestDisabled})
	defer core.SetSSHConnectionSharingForTest(nil)

	temp := t.TempDir()
	seed := filepath.Join(temp, "source")
	if err := os.MkdirAll(filepath.Join(seed, "notes"), 0o777); err != nil {
		t.Fatal(err)
	}
	for index := range 12 {
		body := strings.Repeat(fmt.Sprintf("memory note %d about the build\n", index), 800)
		if err := os.WriteFile(filepath.Join(seed, fmt.Sprintf("note-%d.md", index)), []byte(body), 0o666); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(seed, "notes/with space.md"), []byte(strings.Repeat("spaced\n", 900)), 0o666); err != nil {
		t.Fatal(err)
	}

	// A destination with spaces in its path, holding an older seed.
	parent := filepath.Join(temp, "profile dir/projects/replica space")
	destination := filepath.Join(parent, ".hel-memory-seed")
	if err := os.MkdirAll(destination, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(destination, "old.md"), []byte("old"), 0o666); err != nil {
		t.Fatal(err)
	}
	locator := shimSSHLocator(session)
	ssh := newShimSSH(t)

	// The target scripts never decompress: the SSH host does.
	for _, script := range []string{seedStageScript, seedPublishScript, seedDiscardScript} {
		if strings.Contains(script, "gzip") {
			t.Fatal("a target script decompresses")
		}
	}

	// The stream crosses the wire compressed and extracts exactly.
	if err := InstallMemorySeed(ssh, &locator, session, seed, destination, seedAttempt(1)); err != nil {
		t.Fatal(err)
	}
	if got := ssh.takePlain(); !slices.Equal(got, []string{"publish project memory seed"}) {
		t.Fatalf("%q", got)
	}
	wire := ssh.wire(t)
	if len(wire) < 2 || wire[0] != 0x1f || wire[1] != 0x8b {
		t.Fatal("the wire is not gzip")
	}
	reader, err := gzip.NewReader(bytes.NewReader(wire))
	if err != nil {
		t.Fatal(err)
	}
	inflated, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if len(inflated) <= 256*1024 {
		t.Fatalf("%d", len(inflated))
	}
	if len(wire) >= len(inflated)/4 {
		t.Fatalf("wire %d bytes for a %d byte tar", len(wire), len(inflated))
	}
	entries := tar.NewReader(bytes.NewReader(inflated))
	last := ""
	for {
		header, err := entries.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		last = header.Name
	}
	if last != seedCompleteMarker {
		t.Fatalf("the last entry is %q", last)
	}
	if got, want := memorySeedFilesUnder(t, destination), memorySeedFilesUnder(t, seed); !maps.Equal(got, want) {
		t.Fatal("the published seed differs from the source")
	}
	if names := memorySeedStagingNames(t, parent); len(names) != 0 {
		t.Fatalf("%q", names)
	}

	// No stream that is cut or damaged, however late, reaches publish,
	// replaces the previous seed or leaves a staging directory behind. The
	// marker is checked in the cut prefixes: a cut inside the 8-byte gzip
	// trailer still inflates to a whole tar, which the stage script alone
	// would accept.
	if err := os.WriteFile(filepath.Join(destination, "kept.md"), []byte("kept"), 0o666); err != nil {
		t.Fatal(err)
	}
	expected := memorySeedFilesUnder(t, seed)
	expected["kept.md"] = "kept"
	marker := []byte(seedCompleteMarker)
	corruptCRC := slices.Clone(wire)
	corruptCRC[len(wire)-6] ^= 0x01
	damagedStreams := []struct {
		name               string
		stream             []byte
		wholeTarBeforeFail bool
	}{
		{"half the stream", wire[:len(wire)/2], false},
		{"the trailer's last byte", wire[:len(wire)-1], true},
		{"half the trailer", wire[:len(wire)-4], true},
		{"a flipped checksum bit", corruptCRC, true},
	}
	unchanged := func(name string) {
		t.Helper()
		if remaining := memorySeedFilesUnder(t, destination); !maps.Equal(remaining, expected) {
			t.Fatalf("%s changed the published seed", name)
		}
	}
	for index, damaged := range damagedStreams {
		var prefix []byte
		if reader, err := gzip.NewReader(bytes.NewReader(damaged.stream)); err == nil {
			prefix, _ = io.ReadAll(reader)
		}
		if bytes.Contains(prefix, marker) != damaged.wholeTarBeforeFail {
			t.Fatalf("%s: the test must cut where it means to", damaged.name)
		}
		if err := os.WriteFile(filepath.Join(ssh.directory, "replace"), damaged.stream, 0o666); err != nil {
			t.Fatal(err)
		}
		if err := InstallMemorySeed(ssh, &locator, session, seed, destination, seedAttempt(uint64(index)+2)); err == nil {
			t.Fatalf("%s must fail the install", damaged.name)
		}
		if got := ssh.takePlain(); !slices.Equal(got, []string{"discard staged project memory seed"}) {
			t.Fatalf("%s must not reach publish: %q", damaged.name, got)
		}
		unchanged(damaged.name)
		if names := memorySeedStagingNames(t, parent); len(names) != 0 {
			t.Fatalf("%s left staging: %q", damaged.name, names)
		}
	}

	// A discard that itself fails leaves the staged directory for the next
	// stage to sweep, and does not hide why the install failed.
	if err := os.WriteFile(filepath.Join(ssh.directory, "fail_discard"), nil, 0o666); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ssh.directory, "replace"), damagedStreams[2].stream, 0o666); err != nil {
		t.Fatal(err)
	}
	err = InstallMemorySeed(ssh, &locator, session, seed, destination, seedAttempt(uint64(len(damagedStreams))+2))
	if err == nil {
		t.Fatal("a late cut must fail the install")
	}
	if strings.Contains(err.Error(), "during cleanup") {
		t.Fatalf("the install's own failure was masked: %v", err)
	}
	if got := ssh.takePlain(); !slices.Equal(got, []string{"discard staged project memory seed"}) {
		t.Fatalf("%q", got)
	}
	unchanged("a late cut with a failed discard")
	if names := memorySeedStagingNames(t, parent); len(names) != 1 {
		t.Fatalf("the extracted tree is left: %q", names)
	}
	for _, name := range []string{"fail_discard", "replace"} {
		if err := os.Remove(filepath.Join(ssh.directory, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := InstallMemorySeed(ssh, &locator, session, seed, destination, seedAttempt(uint64(len(damagedStreams))+3)); err != nil {
		t.Fatal(err)
	}
	if got, want := memorySeedFilesUnder(t, destination), memorySeedFilesUnder(t, seed); !maps.Equal(got, want) {
		t.Fatal("the next install differs from the source")
	}
	if names := memorySeedStagingNames(t, parent); len(names) != 0 {
		t.Fatalf("the next stage sweeps: %q", names)
	}

	// A local target takes the raw stream: no gzip runs or is needed.
	local := t.TempDir()
	localDestination := filepath.Join(local, "seed")
	if err := os.MkdirAll(localDestination, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localDestination, "old.md"), []byte("old"), 0o666); err != nil {
		t.Fatal(err)
	}
	localLocator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: filepath.Join(local, session)}
	if err := InstallMemorySeed(core.ProcessExecutor{}, &localLocator, session, seed, localDestination, seedAttempt(uint64(len(damagedStreams))+4)); err != nil {
		t.Fatal(err)
	}
	if got, want := memorySeedFilesUnder(t, localDestination), memorySeedFilesUnder(t, seed); !maps.Equal(got, want) {
		t.Fatal("the local install differs from the source")
	}
}

// Hard-won: 3b3be86bf: an unpark's 600 s operation deadline cut off a progressing memory seed transfer, failing 13 sub-agent wakes on a slow link.
func TestInstallMemorySeedOutlivesAndDoesNotSpendTheOperationDeadline(t *testing.T) {
	temp := t.TempDir()
	seed := filepath.Join(temp, "source")
	destination := filepath.Join(temp, "profile/projects/replica/.hel-memory-seed")
	if err := os.MkdirAll(seed, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, "note.md"), bytes.Repeat([]byte{'x'}, 512*1024), 0o666); err != nil {
		t.Fatal(err)
	}
	locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: filepath.Join(temp, "session-1")}

	// Running the real commands barely moves the bubble's clock, so only the slow
	// link can outlast the deadline, however loaded the machine is.
	synctest.Test(t, func(t *testing.T) {
		const deadline = time.Minute
		executor := slowLink{core.CancellableProcessExecutorWithTimeout(deadline), 2 * deadline}
		if err := InstallMemorySeed(executor, &locator, "session-1", seed, destination, seedAttempt(1)); err != nil {
			t.Fatalf("a transfer slower than the operation deadline must finish: %v", err)
		}
		if executor.IsCancelled() {
			t.Fatal("the transfer's wall time must not spend the operation's deadline")
		}
	})

	note, err := os.ReadFile(filepath.Join(destination, "note.md"))
	if err != nil || len(note) != 512*1024 {
		t.Fatalf("%d bytes, %v", len(note), err)
	}
}

func TestAPublishWhoseStagingWasSweptFailsClosedAndKeepsTheDestination(t *testing.T) {
	temp := t.TempDir()
	seed := filepath.Join(temp, "source")
	parent := filepath.Join(temp, "profile/projects/replica")
	destination := filepath.Join(parent, ".hel-memory-seed")
	for _, directory := range []string{seed, destination} {
		if err := os.MkdirAll(directory, 0o777); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(seed, "note.md"), []byte("new"), 0o666); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(destination, "kept.md"), []byte("kept"), 0o666); err != nil {
		t.Fatal(err)
	}
	locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: filepath.Join(temp, "session-1")}
	executor := memorySeedTransfer{supersededParent: parent}

	err := InstallMemorySeed(executor, &locator, "session-1", seed, destination, seedAttempt(1))
	if err == nil || !strings.Contains(err.Error(), "superseded") {
		t.Fatalf("a swept staging directory must not be published: %v", err)
	}
	if kept, err := os.ReadFile(filepath.Join(destination, "kept.md")); err != nil || string(kept) != "kept" {
		t.Fatalf("%q %v", kept, err)
	}
	if _, err := os.Stat(filepath.Join(destination, "note.md")); !os.IsNotExist(err) {
		t.Fatalf("note.md was published: %v", err)
	}
	if names := memorySeedStagingNames(t, parent); len(names) != 0 {
		t.Fatalf("%q", names)
	}
}

// runSeedScript runs one target command of an attempt directly: whether it
// succeeded, and its stderr.
func runSeedScript(t *testing.T, script, destination string, attempt core.MemorySeedAttempt, stdin []byte) (bool, string) {
	t.Helper()
	var stderr bytes.Buffer
	command := exec.Command("sh", "-c", script, "mj-memory-seed", destination, attempt.Fence())
	command.Stdin = bytes.NewReader(stdin)
	command.Stderr = &stderr
	err := command.Run()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatal(err)
	}
	return err == nil, stderr.String()
}

func seedAttempt(sequence uint64) core.MemorySeedAttempt {
	return core.MemorySeedAttempt{Boot: "0000000000000001", Sequence: sequence}
}

func memorySeedStageName(attempt core.MemorySeedAttempt) string {
	return ".memory-seed-stage-" + attempt.Fence()
}

// memorySeedStream is a seed stream holding files.
func memorySeedStream(t *testing.T, files map[string]string) []byte {
	t.Helper()
	directory := t.TempDir()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(directory, name), []byte(content), 0o666); err != nil {
			t.Fatal(err)
		}
	}
	stream, err := seedArchive(directory)
	if err != nil {
		t.Fatal(err)
	}
	return stream
}

// memorySeedTarget is a destination holding kept.md under a fresh parent.
func memorySeedTarget(t *testing.T) (parent, destination string) {
	t.Helper()
	temp := t.TempDir()
	parent = filepath.Join(temp, "profile/projects/replica")
	destination = filepath.Join(parent, ".hel-memory-seed")
	if err := os.MkdirAll(destination, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(destination, "kept.md"), []byte("kept"), 0o666); err != nil {
		t.Fatal(err)
	}
	return parent, destination
}

func memorySeedRead(t *testing.T, path string) string {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func memorySeedExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func TestADelayedCancelledStageCannotDeleteItsRetrysStagedTree(t *testing.T) {
	parent, destination := memorySeedTarget(t)
	newer := memorySeedStream(t, map[string]string{"new.md": "newer"})
	abandoned := memorySeedStream(t, map[string]string{"old-attempt.md": strings.Repeat("x", 4096)})

	// The retry (sequence 2) staged; the cancelled first attempt's stage now
	// reaches the lock and fails on its cut stream.
	staged, stderr := runSeedScript(t, seedStageScript, destination, seedAttempt(2), newer)
	if !staged {
		t.Fatal(stderr)
	}
	if staleOK, _ := runSeedScript(t, seedStageScript, destination, seedAttempt(1), abandoned[:700]); staleOK {
		t.Fatal("a cut stream staged")
	}
	if got := memorySeedStagingNames(t, parent); !slices.Equal(got, []string{memorySeedStageName(seedAttempt(2))}) {
		t.Fatalf("%q", got)
	}
	if !memorySeedExists(filepath.Join(parent, memorySeedStageName(seedAttempt(2)), seedCompleteMarker)) {
		t.Fatal("the retry's staged tree lost its marker")
	}

	published, stderr := runSeedScript(t, seedPublishScript, destination, seedAttempt(2), nil)
	if !published {
		t.Fatal(stderr)
	}
	if got := memorySeedRead(t, filepath.Join(destination, "new.md")); got != "newer" {
		t.Fatal(got)
	}
	if memorySeedExists(filepath.Join(destination, "kept.md")) {
		t.Fatal("kept.md survived")
	}
	if names := memorySeedStagingNames(t, parent); len(names) != 0 {
		t.Fatalf("%q", names)
	}
}

func TestMemorySeedStageSweepsPreviousDaemonsCompletedStage(t *testing.T) {
	parent, destination := memorySeedTarget(t)
	stream := memorySeedStream(t, map[string]string{"note.md": "note"})
	current := core.MemorySeedAttempt{Boot: "0000000000000002", Sequence: 1}
	for _, attempt := range []core.MemorySeedAttempt{seedAttempt(99), current} {
		if ok, stderr := runSeedScript(t, seedStageScript, destination, attempt, stream); !ok {
			t.Fatal(stderr)
		}
	}
	if got := memorySeedStagingNames(t, parent); !slices.Equal(got, []string{memorySeedStageName(current)}) {
		t.Fatalf("only the current daemon's stage should remain: %q", got)
	}
}

func TestDelayedMemorySeedPublishAcrossDaemonUpgrade(t *testing.T) {
	for _, phase := range []string{"afterStage", "afterPublishBeforeSweep"} {
		t.Run(phase, func(t *testing.T) {
			parent, destination := memorySeedTarget(t)
			// A legacy random boot ID has no ordering relative to either daemon.
			if err := os.WriteFile(filepath.Join(parent, ".memory-seed.lock"), []byte("fedcba9876543210 98\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			old := seedAttempt(99)
			current := core.MemorySeedAttempt{Boot: "0000000000000002", Sequence: 1}
			oldStream := memorySeedStream(t, map[string]string{"old.md": "old"})
			if ok, stderr := runSeedScript(t, seedStageScript, destination, old, oldStream); !ok {
				t.Fatal(stderr)
			}
			// Keep a complete stale tree across cleanup. The fence must reject
			// publication even if the old stage survived a stopped sweep.
			oldStage, saved := filepath.Join(parent, memorySeedStageName(old)), filepath.Join(parent, "saved")
			if err := os.Rename(oldStage, saved); err != nil {
				t.Fatal(err)
			}
			newStream := memorySeedStream(t, map[string]string{"new.md": "new"})
			if ok, stderr := runSeedScript(t, seedStageScript, destination, current, newStream); !ok {
				t.Fatal(stderr)
			}
			publishNew := func() {
				t.Helper()
				if ok, stderr := runSeedScript(t, seedPublishScript, destination, current, nil); !ok {
					t.Fatal(stderr)
				}
			}
			if phase == "afterPublishBeforeSweep" {
				publishNew()
			}
			if err := os.Rename(saved, oldStage); err != nil {
				t.Fatal(err)
			}
			if ok, stderr := runSeedScript(t, seedPublishScript, destination, old, nil); ok || !strings.Contains(stderr, "superseded") {
				t.Fatalf("delayed publish succeeded=%v stderr=%q", ok, stderr)
			}
			if ok, stderr := runSeedScript(t, seedStageScript, destination, seedAttempt(100), oldStream); ok || !strings.Contains(stderr, "superseded") {
				t.Fatalf("delayed stage succeeded=%v stderr=%q", ok, stderr)
			}
			if ok, stderr := runSeedScript(t, seedDiscardScript, destination, old, nil); !ok {
				t.Fatal(stderr)
			}
			if phase == "afterStage" {
				if got := memorySeedRead(t, filepath.Join(destination, "kept.md")); got != "kept" {
					t.Fatalf("previous seed changed to %q before publication", got)
				}
				publishNew()
			}
			if got := memorySeedRead(t, filepath.Join(destination, "new.md")); got != "new" {
				t.Fatalf("new seed changed to %q", got)
			}
			if memorySeedExists(filepath.Join(destination, "old.md")) {
				t.Fatal("the previous daemon installed its stale seed")
			}
		})
	}
}

func TestAnAttemptOvertakenByANewerPublicationNeitherStagesNorPublishes(t *testing.T) {
	parent, destination := memorySeedTarget(t)
	newer := memorySeedStream(t, map[string]string{"new.md": "newer"})
	older := memorySeedStream(t, map[string]string{"older.md": "older"})

	// Sequence 1 staged, then sequence 2 staged and published.
	if ok, stderr := runSeedScript(t, seedStageScript, destination, seedAttempt(1), older); !ok {
		t.Fatal(stderr)
	}
	if ok, stderr := runSeedScript(t, seedStageScript, destination, seedAttempt(2), newer); !ok {
		t.Fatal(stderr)
	}
	if got := memorySeedStagingNames(t, parent); !slices.Equal(got, []string{memorySeedStageName(seedAttempt(2))}) {
		t.Fatalf("%q", got)
	}
	if ok, stderr := runSeedScript(t, seedPublishScript, destination, seedAttempt(2), nil); !ok {
		t.Fatal(stderr)
	}

	// The first attempt's delayed commands arrive after that publication.
	staged, stderr := runSeedScript(t, seedStageScript, destination, seedAttempt(1), older)
	if staged || !strings.Contains(stderr, "superseded") {
		t.Fatalf("%v %q", staged, stderr)
	}
	published, stderr := runSeedScript(t, seedPublishScript, destination, seedAttempt(1), nil)
	if published || !strings.Contains(stderr, "superseded") {
		t.Fatalf("%v %q", published, stderr)
	}
	if got := memorySeedRead(t, filepath.Join(destination, "new.md")); got != "newer" {
		t.Fatal(got)
	}
	if names := memorySeedStagingNames(t, parent); len(names) != 0 {
		t.Fatalf("no staging debris: %q", names)
	}
}

func TestMemoryReplicaIntactRequiresExactWorkerConfirmation(t *testing.T) {
	const id = "0123456789abcdef0123456789abcdef"
	windows, container := windowsTestLocator(), sshPodmanLocator()
	windows.Workspace = "workspace/" + id
	container.ContainerID = strings.Repeat("a", 64)
	memory := &core.ProjectMemoryLaunchConfig{ProjectKey: "project", Root: "replica", BaselineRoot: "baseline"}
	launch := &core.WorkerLaunchConfig{SessionID: id, ProjectMemory: memory, Harness: core.HarnessKindCodex, HarnessHome: "profile home"}
	version := core.TreeVersion(strings.Repeat("b", 64))
	for _, locator := range []core.TargetsTargetLocator{sshBareLocator(id), windows, container} {
		root, err := core.WorkerRoot(&locator, id)
		if err != nil {
			t.Fatal(err)
		}
		binary := root + "/hel"
		want := worker.MemoryReplicaCheck{WorkerRoot: root, SessionID: id, ProfileID: "profile",
			Harness: launch.Harness, HarnessHome: launch.HarnessHome,
			ProjectKey: memory.ProjectKey, Root: memory.Root, BaselineRoot: memory.BaselineRoot, Version: version}
		if locator.SSH.Os == core.SshHostOsWindows {
			binary = windowsJoin(root, "hel.exe")
		}
		for _, tc := range []struct {
			status int
			stdout string
			err    error
			want   bool
		}{
			{0, "intact\n", nil, true},
			{0, "intact", nil, false},
			{0, "intact\nextra\n", nil, false},
			{0, "", nil, false},
			{1, "intact\n", nil, false},
			{0, "intact\n", errors.New("transport failed"), false},
		} {
			executor := &workerTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
				args := strings.Join(command.Args, " ")
				input, ok := command.SensitiveStdin()
				var request worker.MemoryReplicaCheck
				if !strings.Contains(args, binary) || !strings.Contains(args, "check-memory-replica") || strings.Contains(args, string(version)) ||
					!ok || json.Unmarshal(input, &request) != nil || request != want {
					t.Fatalf("unexpected probe %q with stdin %q", args, input)
				}
				return core.CommandOutput{Status: tc.status, Stdout: []byte(tc.stdout)}, tc.err
			}}
			if got := MemoryReplicaIntact(executor, &locator, root, "profile", launch, version); got != tc.want {
				t.Errorf("%s probe %+v returned %v", binary, tc, got)
			}
		}
	}
}
