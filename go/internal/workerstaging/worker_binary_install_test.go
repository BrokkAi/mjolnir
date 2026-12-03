// Port of mj-worker-staging/src/worker_binary/install.rs's `mbx_shim_tests`
// module.

package workerstaging

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func mbxExecuteScript(t *testing.T, script string, arguments []string, path, home *string) core.CommandOutput {
	t.Helper()
	args := append([]string{"-c", script, "sh"}, arguments...)
	command := core.NewCommandSpec("sh", args)
	if command.Env == nil {
		command.Env = map[string]string{}
	}
	if path != nil {
		command.Env["PATH"] = *path + ":/usr/bin:/bin"
	}
	if home != nil {
		command.Env["HOME"] = *home
	}
	output, err := core.ProcessExecutor{}.Execute(&command)
	if err != nil {
		t.Fatal(err)
	}
	return output
}

func mbxRunScript(t *testing.T, script string, arguments []string) {
	t.Helper()
	output := mbxExecuteScript(t, script, arguments, nil, nil)
	if output.Status != 0 {
		t.Fatalf("status %d: %s", output.Status, lossyText(output.Stderr))
	}
}

func TestTheSessionPolicySnapshotIsReplacedWholeUnderEveryLinkedLookup(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux only, as in Rust")
	}
	root := t.TempDir()
	home := filepath.Join(root, "home")
	reviewer := filepath.Join(root, "reviewer-xdg")
	directory := filepath.Join(root, "worker/mbx-config")
	stage := func(text string) {
		t.Helper()
		command := core.NewCommandSpec("sh", []string{"-c", mbxConfigScript, "mj-mbx-config", directory, reviewer}).
			WithSensitiveStdin([]byte(text))
		if command.Env == nil {
			command.Env = map[string]string{}
		}
		command.Env["HOME"] = home
		output, err := core.ProcessExecutor{}.Execute(&command)
		if err != nil {
			t.Fatal(err)
		}
		if output.Status != 0 {
			t.Fatalf("status %d: %s", output.Status, lossyText(output.Stderr))
		}
	}
	first := "[gc]\nmax_total_size = '500GiB'\n"
	stage(first)
	links := []string{
		filepath.Join(home, ".config/mbx/config.toml"),
		filepath.Join(reviewer, "mbx/config.toml"),
	}
	for _, link := range links {
		if text, err := os.ReadFile(link); err != nil || string(text) != first {
			t.Fatalf("%s = %q, %v", link, text, err)
		}
	}
	// More than a pipe buffer, so the snapshot cannot be truncated by a
	// reader that stops at 64 KiB.
	second := "[gc]\nmax_total_size = '100GB'\n# " + strings.Repeat("x", 256*1024) + "\n"
	stage(second)
	for _, link := range links {
		info, err := os.Lstat(link)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("%s is not a symlink", link)
		}
		if text, err := os.ReadFile(link); err != nil || string(text) != second {
			t.Fatalf("%s holds %d bytes, %v", link, len(text), err)
		}
	}
	file := filepath.Join(directory, "config.toml")
	directoryInfo, err := os.Stat(directory)
	if err != nil {
		t.Fatal(err)
	}
	if mode := directoryInfo.Mode().Perm(); mode != 0o700 {
		t.Fatalf("directory mode %o", mode)
	}
	info, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Fatalf("mode %o", mode)
	}
	leftovers, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	if len(leftovers) != 1 {
		t.Fatalf("no temporary snapshot files remain: %v", leftovers)
	}
}

func TestOnlyMarkedMbxShimsAreRemoved(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux only, as in Rust")
	}
	root := t.TempDir()
	generated := filepath.Join(root, "generated")
	mbxRunScript(t, installMbxShimsScript, []string{
		generated,
		"MBX_CARGO_SHIM_MODE=1\nMBX_CARGO_SHIM_PATH=$(command -v \"$0\")\nexport MBX_CARGO_SHIM_MODE MBX_CARGO_SHIM_PATH\nexec /var/lib/hel/workers/session/mbx \"$@\"",
		"exec /var/lib/hel/workers/session/mbx \"$@\"",
	})
	for _, name := range []string{"cargo", "mbx"} {
		script, err := os.ReadFile(filepath.Join(generated, name))
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(installLines(string(script)), "# mjolnir-mbx-shim") {
			t.Fatalf("%s has no shim marker: %q", name, script)
		}
	}

	legacy := filepath.Join(root, "legacy")
	if err := os.Mkdir(legacy, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacy, "cargo"), []byte("legacy cargo binary"), 0o666); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacy, "mbx"), []byte("legacy copied mbx binary"), 0o666); err != nil {
		t.Fatal(err)
	}

	mbxRunScript(t, removeMbxShimsScript, []string{generated})
	mbxRunScript(t, removeMbxShimsScript, []string{legacy})

	for _, name := range []string{"cargo", "mbx"} {
		if _, err := os.Stat(filepath.Join(generated, name)); err == nil {
			t.Fatalf("generated %s survived", name)
		}
	}
	if got, _ := os.ReadFile(filepath.Join(legacy, "cargo")); string(got) != "legacy cargo binary" {
		t.Fatalf("legacy cargo: %q", got)
	}
	if got, _ := os.ReadFile(filepath.Join(legacy, "mbx")); string(got) != "legacy copied mbx binary" {
		t.Fatalf("legacy mbx: %q", got)
	}
}

func TestLegacyDetectionDistinguishesGrepMissMatchAndFailure(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux only, as in Rust")
	}
	temp := t.TempDir()
	source := filepath.Join(temp, "shared config")
	if err := os.MkdirAll(source, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "config.toml"), []byte("[cache]\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	roots := filepath.Join(temp, "config roots")
	home := filepath.Join(temp, "home")
	legacy := filepath.Join(temp, "legacy")
	for _, directory := range []string{legacy, home} {
		if err := os.MkdirAll(directory, 0o777); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(legacy, "mbx"), []byte("private copied mbx binary"), 0o666); err != nil {
		t.Fatal(err)
	}
	args := []string{legacy, source, roots}

	legacyOutput := mbxExecuteScript(t, checkLegacyMbxAndLinkConfigScript, args, nil, &home)
	if legacyOutput.Status != 0 || string(legacyOutput.Stdout) != "legacy" {
		t.Fatalf("legacy: status %d stdout %q stderr %q", legacyOutput.Status, legacyOutput.Stdout, legacyOutput.Stderr)
	}

	if err := os.WriteFile(filepath.Join(legacy, "mbx"), []byte("#!/bin/sh\n# mjolnir-mbx-shim\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	newOutput := mbxExecuteScript(t, checkLegacyMbxAndLinkConfigScript, args, nil, &home)
	if newOutput.Status != 0 || string(newOutput.Stdout) != "new" {
		t.Fatalf("new: status %d stdout %q stderr %q", newOutput.Status, newOutput.Stdout, newOutput.Stderr)
	}

	tools := filepath.Join(temp, "tools")
	if err := os.MkdirAll(tools, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tools, "grep"), []byte("#!/bin/sh\nexit 2\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(tools, "grep"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacy, "mbx"), []byte("private copied mbx binary"), 0o666); err != nil {
		t.Fatal(err)
	}
	failed := mbxExecuteScript(t, checkLegacyMbxAndLinkConfigScript, args, &tools, &home)
	if failed.Status == 0 {
		t.Fatal("a failed grep passed the inspection")
	}
	if !bytes.Contains(failed.Stderr, []byte("grep exited 2")) {
		t.Fatalf("%s", failed.Stderr)
	}
}

func TestLegacyDetectionErrorsAreReturnedToTheCaller(t *testing.T) {
	failedInspection := &workerTestExecutor{
		execute: func(*core.CommandSpec) (core.CommandOutput, error) {
			return commandOutputOf(1, "", "could not inspect the Mjolnir mbx shim marker in /worker/bin/mbx (grep exited 2)"), nil
		},
	}
	_, err := LinkLegacyMbxConfiguration(failedInspection, &core.TargetsTargetLocator{
		Kind:        core.TargetsTargetLocatorLocalPodman,
		ContainerID: "mj-test-container",
		WorkspaceStorage: core.TargetsPodmanWorkspaceLocator{
			Kind: core.TargetsPodmanWorkspaceLocatorContainerLayer,
		},
	}, "/worker", "/var/lib/hel/workers/session/mbx-config", nil)
	if err == nil {
		t.Fatal("a failed inspection succeeded")
	}
	if message := err.Error(); !strings.Contains(message, "grep exited 2") {
		t.Fatal(message)
	}
}
