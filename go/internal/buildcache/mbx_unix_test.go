//go:build unix

// Port of the Unix-only tests in mj-build-cache/src/mbx.rs.

package buildcache

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Runs on macOS too, where the probe must work without `readlink -f`.
func TestNativeProbePrefersPathThenUserBinsAndCanonicalizesSymlinks(t *testing.T) {
	root := t.TempDir()
	pathBin := filepath.Join(root, "path-bin")
	home := filepath.Join(root, "home")
	localBin := filepath.Join(home, ".local/bin")
	cargoBin := filepath.Join(home, ".cargo/bin")
	realBin := filepath.Join(root, "real")
	mkdirAll(t, pathBin, localBin, cargoBin, realBin)
	install := func(path, version string) { writeExecutable(t, path, fakeMbxScript(version)) }
	realMbx := filepath.Join(realBin, "mbx-real")
	install(realMbx, "1.30.0")
	// Relative links, one of them reached through a symlinked directory.
	symlink(t, realBin, filepath.Join(root, "alias"))
	symlink(t, "mbx-real", filepath.Join(realBin, "mbx-hop"))
	symlink(t, "../alias/mbx-hop", filepath.Join(pathBin, "mbx"))
	install(filepath.Join(localBin, "mbx"), "1.31.0")
	install(filepath.Join(cargoBin, "mbx"), "1.32.0")
	readlink := lookPath(t, "readlink")
	// Hard-won: #1330: the probe needed `readlink -f`, which macOS before 12.3 lacks.
	writeExecutable(t, filepath.Join(pathBin, "readlink"),
		"#!/bin/sh\ncase $1 in -*) echo \"readlink: illegal option $1\" >&2; exit 1 ;; esac\nexec '"+readlink+"' \"$@\"\n")

	command := core.NewCommandSpec("/bin/sh", []string{"-c", NativeVersionScript}).
		WithPurpose("test native mbx path resolution")
	command.ClearEnv = true
	command.Env = map[string]string{"PATH": pathBin, "HOME": home}
	executor := core.ProcessExecutor{}

	probe := func() NativeMbx {
		t.Helper()
		result, err := executor.Execute(&command)
		if err != nil {
			t.Fatal(err)
		}
		if result.Status != 0 {
			t.Fatalf("status %d: %s", result.Status, result.Stderr)
		}
		native, err := parseNativeProbeOutput(result.Stdout)
		if err != nil {
			t.Fatal(err)
		}
		return native
	}
	if got, want := probe(), (NativeMbx{Program: canonical(t, realMbx), Version: "1.30.0"}); got != want {
		t.Fatalf("got %#v, want %#v", got, want)
	}

	if err := os.Remove(filepath.Join(pathBin, "mbx")); err != nil {
		t.Fatal(err)
	}
	if got := probe().Program; got != canonical(t, filepath.Join(localBin, "mbx")) {
		t.Fatal(got)
	}

	if err := os.Remove(filepath.Join(localBin, "mbx")); err != nil {
		t.Fatal(err)
	}
	if got := probe().Program; got != canonical(t, filepath.Join(cargoBin, "mbx")) {
		t.Fatal(got)
	}
}
