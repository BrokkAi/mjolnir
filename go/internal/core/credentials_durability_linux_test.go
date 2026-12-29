package core

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// A directory must be opened to sync its entries, even when another
// writer may have just created the children we found there.
func TestWriteCredentialFileOpensAncestorDirectories(t *testing.T) {
	t.Chdir(t.TempDir())
	ancestors := []string{"aliases", "bridge", "storage", "storage/home"}
	for _, ancestor := range ancestors {
		if err := os.Mkdir(ancestor, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	link := "aliases/current"
	if err := os.Symlink("../bridge/next", link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../storage/home", "bridge/next"); err != nil {
		t.Fatal(err)
	}
	write := func(t *testing.T, dir string, writers int) {
		t.Helper()
		fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = unix.Close(fd) }()
		pending := make(map[int32]string)
		for _, ancestor := range ancestors {
			wd, err := unix.InotifyAddWatch(fd, ancestor, unix.IN_OPEN|unix.IN_ONLYDIR)
			if err != nil {
				t.Fatal(err)
			}
			pending[int32(wd)] = ancestor
		}

		results := make(chan error, writers)
		for i := range writers {
			data := kimiCredentials(t, int64(i+1))
			go func() {
				results <- WriteCredentialFile(HarnessKindKimi, filepath.Join(dir, "credentials.json"), data)
			}()
		}
		for range writers {
			if err := <-results; err != nil {
				t.Error(err)
			}
		}
		for len(pending) > 0 {
			var buf [4096]byte
			n, err := unix.Read(fd, buf[:])
			if err == unix.EAGAIN {
				for _, path := range pending {
					t.Errorf("credential write did not open ancestor %s", path)
				}
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			for offset := 0; offset < n; {
				var event unix.InotifyEvent
				size, err := binary.Decode(buf[offset:n], binary.NativeEndian, &event)
				if err != nil {
					t.Fatal(err)
				}
				// Named events describe opens of children.
				if event.Len == 0 && event.Mask&unix.IN_OPEN != 0 {
					delete(pending, event.Wd)
				}
				offset += size + int(event.Len)
			}
		}
	}

	dir := filepath.Join(link, "new", "kimi")
	t.Run("create", func(t *testing.T) { write(t, dir, 1) })
	t.Run("existing", func(t *testing.T) {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		// Non-root writers must restore read permission before opening dir.
		if err := os.Chmod(dir, 0o300); err != nil {
			t.Fatal(err)
		}
		write(t, dir, 1)
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o700 {
			t.Errorf("credential directory mode = %o, want 0700", info.Mode().Perm())
		}
	})
	t.Run("concurrent", func(t *testing.T) { write(t, filepath.Join(link, "shared", "kimi"), 2) })
}
