// Port of the tests in mj-harness-install/src/program_path.rs.

package harnessinstall

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// Hard-won: 3bf8fb93: Windows could not find docker.exe or podman.exe because PATH lookup ignored PATHEXT.
func TestPathextExtensionsAreAppendedInOrder(t *testing.T) {
	got := namesWithExtensions("docker", ".COM;.EXE; .cmd ;;")
	want := []string{"docker.COM", "docker.EXE", "docker.cmd"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
	defaults := namesWithExtensions("podman", defaultPathext)
	if !slices.Contains(defaults, "podman.EXE") || !slices.Contains(defaults, "podman.CMD") {
		t.Fatalf("defaults %q", defaults)
	}
}

// Hard-won: 3bf8fb93: Windows PATHEXT lookup reported installed Docker and Podman executables missing.
func TestFindsAnExeByItsBareName(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows only")
	}
	directory := t.TempDir()
	exe := filepath.Join(directory, "docker.exe")
	if err := os.WriteFile(exe, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	// NTFS names are case-insensitive; PATHEXT supplies `.EXE`.
	found, ok := FindProgramOnPath("docker", directory, true)
	if !ok || !strings.EqualFold(found, exe) {
		t.Fatalf("%q", found)
	}
	if _, ok := FindProgramOnPath("podman", directory, true); ok {
		t.Fatal("found podman")
	}
}

// The search skips a file the system would not run: on Unix one without an
// execute bit, on Windows one without an extension `PATHEXT` lists, such as
// the extensionless shell shim npm installs beside `tool.cmd`.
func TestExecutableSearchSkipsFilesWithoutAnExecuteBit(t *testing.T) {
	plain := t.TempDir()
	runnable := t.TempDir()
	plainFile := filepath.Join(plain, "tool")
	if err := os.WriteFile(plainFile, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	program := filepath.Join(runnable, "tool")
	if runtime.GOOS == "windows" {
		program += ".cmd"
	}
	if err := os.WriteFile(program, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(program, 0o755); err != nil {
		t.Fatal(err)
	}

	if IsExecutableFile(plainFile) {
		t.Fatal("a file the system would not run is executable")
	}
	if !IsExecutableFile(program) {
		t.Fatal("the program is not executable")
	}
	// A Unix program search ignores the execute bit. Windows names a program
	// only by its executable extensions, so a bare name finds no plain file.
	if _, ok := FindProgramOnPath("tool", plain, true); ok != (runtime.GOOS != "windows") {
		t.Fatalf("plain file found: %v", ok)
	}
	if _, ok := FindExecutableOnPath("tool", plain, true); ok {
		t.Fatal("non-executable file found")
	}

	both := strings.Join([]string{plain, runnable}, string(os.PathListSeparator))
	found, ok := FindExecutableOnPath("tool", both, true)
	// NTFS names are case-insensitive; the search spells the extension as
	// PATHEXT does.
	if !ok || (found != program && !(runtime.GOOS == "windows" && strings.EqualFold(found, program))) {
		t.Fatalf("got %q", found)
	}
}
