//go:build unix

package checkpoint

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The directory a session shares is opened before a path in it is checked. A
// link that then takes the directory's place does not change what is read.
// (Windows does not let an open directory be renamed.)
func TestASessionReadStaysInTheSharedDirectoryThatALinkReplaces(t *testing.T) {
	for _, test := range sessionReads() {
		t.Run(test.name, func(t *testing.T) {
			content, err := readWhileReplacing(t, ".", test.read)
			if err != nil || content == "" || strings.Contains(content, "private") {
				t.Fatalf("read %q, %v", content, err)
			}
		})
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
