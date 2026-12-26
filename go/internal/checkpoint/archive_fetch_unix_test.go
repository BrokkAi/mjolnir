//go:build unix

package checkpoint

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// A shared directory that is a FIFO is refused at once. Opening it by its plain
// name waits for a writer.
func TestASharedDirectoryThatIsAFIFODoesNotHoldUpARead(t *testing.T) {
	directory := t.TempDir()
	archiveWriteFile(t, filepath.Join(directory, "file.txt"), []byte("shared\n"))
	fifo := filepath.Join(t.TempDir(), "fifo")
	if err := unix.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	roots := []string{fifo, directory}
	answered := make(chan error, 2)
	go func() {
		_, err := ReadSessionLines(filepath.Join(directory, "file.txt"), "", roots, nil, nil, nil, 0)
		answered <- err
		_, err = ReadSessionLines(fifo, "", roots, nil, nil, nil, 0)
		answered <- err
	}()
	for _, want := range []error{nil, unix.ENOTDIR} {
		select {
		case err := <-answered:
			if !errors.Is(err, want) {
				t.Fatalf("got %v, want %v", err, want)
			}
		case <-time.After(time.Minute):
			t.Fatal("the read waits for a writer")
		}
	}
}

// Opening through a directory handle follows a link that stays in the
// directory, so the opened file is compared with the one that was inspected.
func TestAFileReplacedWhileItIsOpenedIsNotRead(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "file.txt")
	archiveWriteFile(t, path, []byte("inspected"))
	archiveWriteFile(t, filepath.Join(directory, "sibling.txt"), []byte("sibling"))
	dir, err := os.OpenRoot(directory)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	info, err := dir.Lstat("file.txt")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, path+".moved"); err != nil {
		t.Fatal(err)
	}
	for name, replace := range map[string]func() error{
		"link": func() error { return os.Symlink("sibling.txt", path) },
		"file": func() error { return os.WriteFile(path, []byte("inspected"), 0o600) },
	} {
		if err := replace(); err != nil {
			t.Fatal(err)
		}
		file, _, err := openRegularFile(dir, "file.txt", info)
		if err == nil {
			file.Close()
		}
		if err == nil || !strings.Contains(err.Error(), "was replaced while it was opened") {
			t.Errorf("%s: %v", name, err)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
}
