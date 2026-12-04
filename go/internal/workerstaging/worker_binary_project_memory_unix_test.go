// Port of the tests in mj-worker-staging/src/worker_binary/project_memory.rs.

//go:build unix

package workerstaging

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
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
	return e.ProcessExecutor.ExecuteWithStdin(command, &memorySeedPausedRead{input: input, pause: e.paused})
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
		if strings.HasPrefix(entry.Name(), ".memory-seed-stage.") {
			t.Fatalf("a staging directory was left: %s", entry.Name())
		}
	}
}
