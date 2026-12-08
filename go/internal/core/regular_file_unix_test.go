// Port of mj-core/src/regular_file.rs and credentials/tests.rs.
//go:build unix

package core

import (
	"golang.org/x/sys/unix"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAUnixSocketIsNotRegularRatherThanAnError(t *testing.T) {
	directory, err := os.MkdirTemp("", "socket-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(directory); err != nil {
			t.Error(err)
		}
	})
	path := filepath.Join(directory, "socket")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	kind, _, err := ReadRegularFile(path)
	if err != nil || kind != RegularFileNotRegular {
		t.Fatalf("kind=%v err=%v", kind, err)
	}
}

func TestAFifoOrALinkToOneAtACredentialPathIsRefusedWithoutBlocking(t *testing.T) {
	root := t.TempDir()
	pipe := filepath.Join(root, "auth.json")
	if err := unix.Mkfifo(pipe, 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link.json")
	if err := os.Symlink(pipe, link); err != nil {
		t.Fatal(err)
	}
	done := make(chan []error, 1)
	go func() {
		var results []error
		for _, path := range []string{pipe, link} {
			_, _, err := ReadCredentialFile(HarnessKindCodex, path)
			results = append(results, err)
		}
		done <- results
	}()
	select {
	case results := <-done:
		for _, err := range results {
			if err == nil || !strings.Contains(err.Error(), "not a regular file") {
				t.Fatalf("expected non-regular error: %v", err)
			}
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a credential read blocked on a FIFO")
	}
}
