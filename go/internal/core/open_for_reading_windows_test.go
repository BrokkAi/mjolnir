//go:build windows

package core

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func TestOpenWindowsFileSharesDeletionAndKeepsLongPath(t *testing.T) {
	dir := filepath.Join(t.TempDir(), strings.Repeat("long-directory-", 10), strings.Repeat("long-directory-", 10))
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "lease")
	file, err := OpenWindowsFile(path, windows.GENERIC_READ|windows.GENERIC_WRITE, windows.OPEN_ALWAYS, windows.FILE_ATTRIBUTE_NORMAL)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if file.Name() != path {
		t.Fatalf("file name = %q, want %q", file.Name(), path)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	_, err = OpenWindowsFile(path, windows.GENERIC_READ, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL)
	var pathErr *os.PathError
	if !errors.Is(err, fs.ErrNotExist) || !errors.As(err, &pathErr) || pathErr.Path != path {
		t.Fatalf("missing file error = %v, want original path and fs.ErrNotExist", err)
	}
}
