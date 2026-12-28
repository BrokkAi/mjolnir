//go:build windows

package workerstaging

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"golang.org/x/sys/windows"
)

func TestWindowsMemorySeedRestoresPreviousWhenPublicationIsBlocked(t *testing.T) {
	root := core.ShortTempDir(t)
	destination := filepath.Join(root, ".hel-memory-seed")
	if err := os.Mkdir(destination, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(destination, "old"), []byte("old seed"), 0o600); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(root, "source")
	if err := os.Mkdir(source, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "new"), []byte("new seed"), 0o600); err != nil {
		t.Fatal(err)
	}
	stream, err := seedArchive(source)
	if err != nil {
		t.Fatal(err)
	}
	if err := core.WindowsMemorySeed("stage", destination, testMemorySeedBoot, 1, bytes.NewReader(stream)); err != nil {
		t.Fatal(err)
	}
	staging := filepath.Join(root, ".memory-seed-stage-"+testMemorySeedBoot+"-1-1")
	// Deliberately omit FILE_SHARE_DELETE so this handle reproduces a blocked
	// rename; the shared opener normally includes it to avoid this problem.
	longPath, err := core.ExtendedLengthPath(staging)
	if err != nil {
		t.Fatal(err)
	}
	name, err := windows.UTF16PtrFromString(longPath)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		t.Fatal(err)
	}
	err = core.WindowsMemorySeed("publish", destination, testMemorySeedBoot, 1, nil)
	if closeErr := windows.CloseHandle(handle); closeErr != nil {
		t.Fatal(closeErr)
	}
	if err == nil {
		t.Fatal("publication succeeded despite the blocking handle")
	}
	if got, err := os.ReadFile(filepath.Join(destination, "old")); err != nil || string(got) != "old seed" {
		t.Fatalf("previous seed was not restored: %q %v", got, err)
	}
	if err := core.WindowsMemorySeed("discard", destination, testMemorySeedBoot, 1, nil); err != nil {
		t.Fatal(err)
	}
	if err := core.WindowsMemorySeed("stage", destination, testMemorySeedBoot, 2, bytes.NewReader(stream)); err != nil {
		t.Fatal(err)
	}
	if err := core.WindowsMemorySeed("publish", destination, testMemorySeedBoot, 2, nil); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(destination, "new")); err != nil || string(got) != "new seed" {
		t.Fatalf("next seed was not published: %q %v", got, err)
	}
}

func TestWindowsMemorySeedWarnsWhenPublishedStageCleanupIsBlocked(t *testing.T) {
	root := core.ShortTempDir(t)
	destination := filepath.Join(root, ".hel-memory-seed")
	source := filepath.Join(root, "source")
	if err := os.Mkdir(source, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "note"), []byte("new seed"), 0o600); err != nil {
		t.Fatal(err)
	}
	stream, err := seedArchive(source)
	if err != nil {
		t.Fatal(err)
	}
	if err := core.WindowsMemorySeed("stage", destination, testMemorySeedBoot, 2, bytes.NewReader(stream)); err != nil {
		t.Fatal(err)
	}
	if err := core.WindowsMemorySeed("publish", destination, testMemorySeedBoot, 2, nil); err != nil {
		t.Fatal(err)
	}
	const oldBoot = "0000000000000001"
	stale := filepath.Join(root, ".memory-seed-stage-"+oldBoot+"-42-1")
	if err := os.Mkdir(stale, 0o700); err != nil {
		t.Fatal(err)
	}
	blocked := filepath.Join(stale, seedCompleteMarker)
	if err := os.WriteFile(blocked, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	longPath, err := core.ExtendedLengthPath(blocked)
	if err != nil {
		t.Fatal(err)
	}
	name, err := windows.UTF16PtrFromString(longPath)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if handle == 0 {
			return
		}
		if err := windows.CloseHandle(handle); err != nil {
			t.Errorf("close blocking handle: %v", err)
		}
	})
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(previous)
	if err := core.WindowsMemorySeedWithLogger("stage", destination, testMemorySeedBoot, 3, bytes.NewReader(stream), slog.With("session_id", "session-local")); err != nil {
		t.Fatalf("staging failed because an older stage was held: %v", err)
	}
	for _, want := range []string{"could not remove superseded project memory seed stages", "session-local", "destination="} {
		if !strings.Contains(logs.String(), want) {
			t.Fatalf("local pre-stage warning lacks %q: %s", want, logs.String())
		}
	}
	if err := core.WindowsMemorySeed("publish", destination, oldBoot, 42, nil); err == nil || !strings.Contains(err.Error(), "superseded") {
		t.Fatalf("older stage was not fenced: %v", err)
	}
	logs.Reset()
	if err := core.WindowsMemorySeed("publish", destination, testMemorySeedBoot, 3, nil); err != nil {
		t.Fatalf("publication failed after its live rename: %v", err)
	}
	if !strings.Contains(logs.String(), "could not remove superseded project memory seed stages") {
		t.Fatalf("missing post-publish cleanup warning: %s", logs.String())
	}
	// Release the marker after cleanup failed. The complete stage remains
	// physically publishable, so only the fence can refuse the delayed swap.
	if err := windows.CloseHandle(handle); err != nil {
		t.Fatal(err)
	}
	handle = 0
	if _, err := os.Stat(blocked); err != nil {
		t.Fatal(err)
	}
	if err := core.WindowsMemorySeed("publish", destination, oldBoot, 42, nil); err == nil || !strings.Contains(err.Error(), "superseded") {
		t.Fatalf("retained stage was not fenced after publication: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(destination, "note")); err != nil || string(got) != "new seed" {
		t.Fatalf("published seed = %q, %v", got, err)
	}
	// Feed the actual helper warning through the SSH runner framing to the
	// daemon installer, which must retain it on a successful publication.
	helperWarning := logs.String()
	logs.Reset()
	worker := filepath.Join(root, "worker.exe")
	if err := os.WriteFile(worker, StampedWorker([]byte("worker")), 0o600); err != nil {
		t.Fatal(err)
	}
	executor := &workerTestExecutor{}
	executor.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
		args := strings.Join(command.Args, " ")
		switch {
		case strings.Contains(args, "windows-store"):
			return core.CommandOutput{Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}, nil
		case strings.Contains(args, "windows-memory-seed") && strings.Contains(args, "publish"):
			return core.CommandOutput{Stderr: []byte("hel-run-start\n" + helperWarning + "\nhel-run-exit: 0\n")}, nil
		default:
			return core.CommandOutput{}, fmt.Errorf("unexpected command: %v", command.Args)
		}
	}
	executor.executeWithStdin = func(_ *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
		if _, err := io.Copy(io.Discard, input); err != nil {
			return core.CommandOutput{}, err
		}
		return core.CommandOutput{Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}, nil
	}
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "fixture", Os: core.SshHostOsWindows}}
	if err := InstallWindowsMemorySeed(executor, locator, "session-test", worker, source, "target-seed", core.MemorySeedAttempt{Boot: testMemorySeedBoot, Sequence: 1}); err != nil {
		t.Fatalf("SSH seed publication failed: %v", err)
	}
	for _, want := range []string{"could not remove superseded project memory seed stages", "session-test", "target-seed"} {
		if !strings.Contains(logs.String(), want) {
			t.Fatalf("daemon warning lacks %q: %s", want, logs.String())
		}
	}
}

func TestWindowsMemorySeedHeldAsideDoesNotBlockLaterPublications(t *testing.T) {
	root := core.ShortTempDir(t)
	destination := filepath.Join(root, ".hel-memory-seed")
	source := filepath.Join(root, "source")
	if err := os.Mkdir(source, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "note"), []byte("seed"), 0600); err != nil {
		t.Fatal(err)
	}
	stream, err := seedArchive(source)
	if err != nil {
		t.Fatal(err)
	}
	aside := filepath.Join(root, ".memory-seed-previous-fedcba9876543210-999-held")
	if err := os.Mkdir(aside, 0700); err != nil {
		t.Fatal(err)
	}
	held := filepath.Join(aside, "held")
	if err := os.WriteFile(held, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	longPath, err := core.ExtendedLengthPath(held)
	if err != nil {
		t.Fatal(err)
	}
	name, err := windows.UTF16PtrFromString(longPath)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := windows.CloseHandle(handle); err != nil {
			t.Error(err)
		}
	})
	for _, name := range []string{".memory-seed-previous-fedcba9876543210-500-old", ".memory-seed-previous-" + testMemorySeedBoot + "-1-old"} {
		old := filepath.Join(root, name)
		if err := os.Mkdir(old, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(old, "unwanted"), []byte("old"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	for _, seq := range []uint64{2, 3} {
		logs.Reset()
		if err := core.WindowsMemorySeedWithLogger("stage", destination, testMemorySeedBoot, seq, bytes.NewReader(stream), logger); err != nil {
			t.Fatal(err)
		}
		if err := core.WindowsMemorySeedWithLogger("publish", destination, testMemorySeedBoot, seq, nil, logger); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(logs.String(), "could not remove previous project memory seed") {
			t.Fatalf("missing warning: %s", logs.String())
		}
		entries, err := os.ReadDir(destination)
		if err != nil || len(entries) != 1 || entries[0].Name() != "note" {
			t.Fatalf("unexpected live seed contents: %v, %v", entries, err)
		}
		content, err := os.ReadFile(filepath.Join(destination, "note"))
		if err != nil || string(content) != "seed" {
			t.Fatalf("live content: %q, %v", content, err)
		}
	}
}
