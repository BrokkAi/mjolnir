//go:build windows

// Port of the Windows-only tests in mj-harness-install/src/program_path.rs.

package harnessinstall

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEmptyPathDoesNotSearchCurrentDirectory(t *testing.T) {
	directory, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	fixture, err := os.CreateTemp(directory, "mj-empty-path-*.exe")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(fixture.Name())
	if err := fixture.Close(); err != nil {
		t.Fatal(err)
	}
	name := strings.TrimSuffix(filepath.Base(fixture.Name()), filepath.Ext(fixture.Name()))
	if path, ok := FindProgramOnPath(name, "", true); ok {
		t.Fatalf("found %s", path)
	}
	if path, ok := FindExecutableOnPath(name, "", true); ok {
		t.Fatalf("found %s", path)
	}
}
