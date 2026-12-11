//go:build windows

package workerstaging

import (
	"bytes"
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
	staging := filepath.Join(root, ".memory-seed-stage-"+testMemorySeedBoot+"-1")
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
	stale := filepath.Join(root, ".memory-seed-stage-"+testMemorySeedBoot+"-1")
	if err := os.Mkdir(stale, 0o700); err != nil {
		t.Fatal(err)
	}
	blocked := filepath.Join(stale, "held")
	if err := os.WriteFile(blocked, []byte("old"), 0o600); err != nil {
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
		if err := windows.CloseHandle(handle); err != nil {
			t.Errorf("close blocking handle: %v", err)
		}
	})
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(previous)
	if err := core.WindowsMemorySeed("publish", destination, testMemorySeedBoot, 2, nil); err != nil {
		t.Fatalf("publication failed after its live rename: %v", err)
	}
	if !strings.Contains(logs.String(), "could not remove superseded project memory seed stages") {
		t.Fatalf("missing cleanup warning: %s", logs.String())
	}
	if got, err := os.ReadFile(filepath.Join(destination, "note")); err != nil || string(got) != "new seed" {
		t.Fatalf("published seed = %q, %v", got, err)
	}
}
