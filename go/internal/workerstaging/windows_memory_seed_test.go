package workerstaging

import (
	"archive/tar"
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

const testMemorySeedBoot = "0123456789abcdef"

func TestWindowsMemorySeedPublishesCompleteStreamAndRejectsTruncation(t *testing.T) {
	root := t.TempDir()
	seed := filepath.Join(root, "source")
	if err := os.MkdirAll(filepath.Join(seed, "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	want := bytes.Repeat([]byte("memory data\n"), 16384)
	if err := os.WriteFile(filepath.Join(seed, "nested", "note.md"), want, 0o600); err != nil {
		t.Fatal(err)
	}
	stream, err := seedArchive(seed)
	if err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(root, "profile with spaces", ".hel-memory-seed")
	if err := core.WindowsMemorySeed("stage", destination, testMemorySeedBoot, 1, bytes.NewReader(stream)); err != nil {
		t.Fatal(err)
	}
	if err := core.WindowsMemorySeed("publish", destination, testMemorySeedBoot, 1, nil); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(destination, "nested", "note.md"))
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("published data length=%d: %v", len(got), err)
	}
	if _, err := os.Stat(filepath.Join(destination, seedCompleteMarker)); !os.IsNotExist(err) {
		t.Fatalf("published seed retains completion marker: %v", err)
	}
	for index, size := range []int{len(stream) / 2, len(stream) - 512, len(stream) - 1024} {
		sequence := uint64(index + 2)
		if err := core.WindowsMemorySeed("stage", destination, testMemorySeedBoot, sequence, bytes.NewReader(stream[:size])); err == nil {
			t.Fatalf("accepted truncated stream of %d bytes", size)
		}
		stage := filepath.Join(filepath.Dir(destination), fmt.Sprintf(".memory-seed-stage-%s-%d", testMemorySeedBoot, sequence))
		if _, err := os.Stat(stage); !os.IsNotExist(err) {
			t.Fatalf("incomplete stage remains: %v", err)
		}
		got, err := os.ReadFile(filepath.Join(destination, "nested", "note.md"))
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("truncated stream changed the published seed: %v", err)
		}
	}
}

func TestWindowsMemorySeedRejectsUnsafeEntriesAndOrdersAttempts(t *testing.T) {
	root := t.TempDir()
	destination := filepath.Join(root, ".hel-memory-seed")
	for index, name := range []string{"../escape", `folder\..\escape`, "C:/escape"} {
		var buffer bytes.Buffer
		writer := tar.NewWriter(&buffer)
		if err := writer.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: 1, Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Write([]byte("x")); err != nil {
			t.Fatal(err)
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		if err := core.WindowsMemorySeed("stage", destination, testMemorySeedBoot, uint64(index+1), &buffer); err == nil {
			t.Fatalf("accepted unsafe entry %q", name)
		}
	}
	source := filepath.Join(root, "source")
	if err := os.Mkdir(source, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "MEMORY.md"), []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	stream, err := seedArchive(source)
	if err != nil {
		t.Fatal(err)
	}
	for _, seq := range []uint64{4, 5} {
		if err := core.WindowsMemorySeed("stage", destination, testMemorySeedBoot, seq, bytes.NewReader(stream)); err != nil {
			t.Fatal(err)
		}
	}
	if err := core.WindowsMemorySeed("publish", destination, testMemorySeedBoot, 5, nil); err != nil {
		t.Fatal(err)
	}
	if err := core.WindowsMemorySeed("publish", destination, testMemorySeedBoot, 4, nil); err == nil || !strings.Contains(err.Error(), "superseded") {
		t.Fatalf("older publish was not rejected: %v", err)
	}
	if err := core.WindowsMemorySeed("stage", destination, testMemorySeedBoot, 4, bytes.NewReader(stream)); err == nil || !strings.Contains(err.Error(), "superseded") {
		t.Fatalf("older stage was not rejected: %v", err)
	}
}

func TestWindowsMemorySeedHoldsLockWhileReceivingStream(t *testing.T) {
	root := t.TempDir()
	source := filepath.Join(root, "source")
	if err := os.Mkdir(source, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "large"), bytes.Repeat([]byte("x"), 128*1024), 0o600); err != nil {
		t.Fatal(err)
	}
	stream, err := seedArchive(source)
	if err != nil {
		t.Fatal(err)
	}
	reader, writer := io.Pipe()
	done := make(chan error, 1)
	destination := filepath.Join(root, ".hel-memory-seed")
	go func() { done <- core.WindowsMemorySeed("stage", destination, testMemorySeedBoot, 1, reader) }()
	if _, err := writer.Write(stream[:4096]); err != nil {
		t.Fatal(err)
	}
	lock, acquired, err := core.TryAcquireFileLock(filepath.Join(root, ".memory-seed.lock"))
	if err != nil || acquired {
		if lock != nil {
			lock.Drop()
		}
		t.Fatalf("seed stream does not hold its lock: acquired=%v err=%v", acquired, err)
	}
	if _, err := writer.Write(stream[4096:]); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestWindowsMemorySeedRecoversInterruptedSwap(t *testing.T) {
	root := t.TempDir()
	destination := filepath.Join(root, ".hel-memory-seed")
	previous := filepath.Join(root, ".memory-seed-previous")
	if err := os.Mkdir(destination, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(destination, "old"), []byte("old seed"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(destination, previous); err != nil {
		t.Fatal(err)
	}
	// A crash before the new seed's rename leaves only the aside copy.
	if err := core.WindowsMemorySeed("discard", destination, testMemorySeedBoot, 1, nil); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(destination, "old")); err != nil || string(got) != "old seed" {
		t.Fatalf("previous seed was not restored: %q %v", got, err)
	}
	if err := os.Mkdir(previous, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(previous, "obsolete"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A crash after the new seed's rename leaves both; the live seed wins.
	if err := core.WindowsMemorySeed("discard", destination, testMemorySeedBoot, 2, nil); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(destination, "old")); err != nil || string(got) != "old seed" {
		t.Fatalf("live seed changed during recovery: %q %v", got, err)
	}
	if _, err := os.Lstat(previous); !os.IsNotExist(err) {
		t.Fatalf("aside seed remains: %v", err)
	}
	if err := core.WindowsMemorySeed("discard", previous, testMemorySeedBoot, 3, nil); err == nil {
		t.Fatal("accepted a destination equal to the aside path")
	}
	if got, err := os.ReadFile(filepath.Join(destination, "old")); err != nil || string(got) != "old seed" {
		t.Fatalf("rejecting the aside path changed the live seed: %q %v", got, err)
	}
}
