//go:build windows

package workerstore

import (
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"golang.org/x/sys/windows"
)

func TestWindowsStoreReaderHelper(t *testing.T) {
	if os.Getenv("MJ_STORE_READER") != "1" {
		return
	}
	f, err := core.OpenWindowsFile(os.Getenv("MJ_STORE_FILE"), windows.GENERIC_READ, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := os.WriteFile(os.Getenv("MJ_STORE_READY"), []byte("ready"), 0600); err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(os.Getenv("MJ_STORE_RELEASE")); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(os.Getenv("MJ_STORE_RESULT"), []byte(fmt.Sprintf("%x", h.Sum(nil))), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestWindowsStoreRepairHelper(t *testing.T) {
	if os.Getenv("MJ_STORE_REPAIR") != "1" {
		return
	}
	if err := PublishAndLinkWindowsWorker(os.Getenv("MJ_STORE_PATH"), os.Getenv("MJ_STORE_UPLOAD"), os.Getenv("MJ_STORE_DIGEST"), os.Getenv("MJ_STORE_PIN")); err != nil {
		t.Fatal(err)
	}
}

func TestWindowsSharedReaderAllowsConcurrentRepair(t *testing.T) {
	base := t.TempDir()
	store := filepath.Join(base, "store")
	for range 4 {
		store = filepath.Join(store, strings.Repeat("longpath", 8))
	}
	old := []byte("damaged image")
	replacement := []byte("verified image")
	digest := fmt.Sprintf("%x", sha256.Sum256(replacement))
	entry := filepath.Join(store, digest, "hel.exe")
	upload := filepath.Join(base, "upload.exe")
	pin := filepath.Join(base, "pin.exe")
	ready := filepath.Join(base, "ready")
	release := filepath.Join(base, "release")
	result := filepath.Join(base, "hash")
	if err := os.MkdirAll(filepath.Dir(entry), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(entry, old, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(upload, replacement, 0600); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	reader := exec.Command(exe, "-test.run=^TestWindowsStoreReaderHelper$")
	reader.Env = append(os.Environ(), "MJ_STORE_READER=1", "MJ_STORE_FILE="+entry, "MJ_STORE_READY="+ready, "MJ_STORE_RELEASE="+release, "MJ_STORE_RESULT="+result)
	if err := core.SpawnChild(reader); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Process.Kill(); _ = reader.Wait() }()
	deadline := time.Now().Add(15 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("reader did not open file")
		}
		time.Sleep(20 * time.Millisecond)
	}
	repair := exec.Command(exe, "-test.run=^TestWindowsStoreRepairHelper$")
	repair.Env = append(os.Environ(), "MJ_STORE_REPAIR=1", "MJ_STORE_PATH="+store, "MJ_STORE_UPLOAD="+upload, "MJ_STORE_DIGEST="+digest, "MJ_STORE_PIN="+pin)
	if err := core.SpawnChild(repair); err != nil {
		t.Fatal(err)
	}
	finished := make(chan error, 1)
	go func() { finished <- repair.Wait() }()
	select {
	case err := <-finished:
		if err != nil {
			t.Fatalf("repair while reader open: %v", err)
		}
	case <-time.After(15 * time.Second):
		_ = repair.Process.Kill()
		err := <-finished
		t.Fatalf("repair blocked while reader held file: %v", err)
	}
	if err := os.WriteFile(release, []byte("done"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := reader.Wait(); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(result)
	if err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf("%x", sha256.Sum256(old)); string(got) != want {
		t.Fatalf("reader saw %q, want %q", got, want)
	}
	for _, path := range []string{entry, pin} {
		got, err := windowsFileDigest(path)
		if err != nil || got != digest {
			t.Fatalf("digest of %s = %s: %v", path, got, err)
		}
	}
}
