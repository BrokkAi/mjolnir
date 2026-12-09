//go:build linux

package worker

import (
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

func TestMkdiratWithExactPermPreservesModeWithoutChangingProcessUmask(t *testing.T) {
	old := syscall.Umask(0o022)
	defer syscall.Umask(old)

	commonDir := t.TempDir()
	if err := os.Chmod(commonDir, 0o775|fs.ModeSetgid); err != nil {
		t.Fatal(err)
	}
	existing := filepath.Join(commonDir, "existing")
	if err := os.Mkdir(existing, 0o700); err != nil {
		t.Fatal(err)
	}
	before, err := os.Lstat(existing)
	if err != nil {
		t.Fatal(err)
	}

	dirFD, err := unix.Open(commonDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(dirFD) }()

	mode := uint32(0o775 | unix.S_ISGID)
	modules := filepath.Join(commonDir, "modules")
	mkdiratWithExactPerm(dirFD, modules, "modules", mode)
	mkdiratWithExactPerm(dirFD, existing, "existing", mode)

	if got := syscall.Umask(0o022); got != 0o022 {
		t.Fatalf("process umask changed to %#o, want 0o022", got)
	}
	info, err := os.Lstat(modules)
	if err != nil {
		t.Fatalf("modules was not created: %v", err)
	}
	want := fs.ModeDir | fs.ModeSetgid | 0o775
	if info.Mode() != want {
		t.Fatalf("modules mode %v, want %v", info.Mode(), want)
	}
	after, err := os.Lstat(existing)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) || after.Mode() != before.Mode() {
		t.Fatalf("existing changed: %v -> %v", before.Mode(), after.Mode())
	}
}
