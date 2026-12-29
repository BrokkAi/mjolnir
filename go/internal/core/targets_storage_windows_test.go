//go:build windows

// Port of the Windows test in mj-core/src/targets/storage.rs.

package core

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

func TestWindowsStorageMeasuresMissingPathsAtAnExistingAncestor(t *testing.T) {
	directory := t.TempDir()
	missing := filepath.Join(directory, "not/yet/created")
	paths := []string{
		missing,
		directory,
		// Inside Docker Desktop's VM, which Windows cannot measure.
		"/var/lib/docker",
	}
	filesystems := MeasureWindowsFilesystems(paths)
	if len(filesystems) != 1 {
		t.Fatalf("%+v", filesystems)
	}
	if !strings.HasPrefix(strings.ToLower(missing), strings.ToLower(filesystems[0].Mount)) {
		t.Fatalf("%+v", filesystems)
	}
	if filesystems[0].AvailableBytes > filesystems[0].TotalBytes {
		t.Fatalf("%+v", filesystems[0])
	}
	if !slices.Equal(filesystems[0].Paths, paths[:2]) {
		t.Fatalf("%v", filesystems[0].Paths)
	}
}

// Run the exact remote command line as OpenSSH does, before any hel.exe
// exists. Windows user names need not round-trip through the OEM code page.
func TestWindowsSSHStorageCommandOnWindows(t *testing.T) {
	dir := t.TempDir()
	// Neither a forwarding shim nor a bin wrapper without the tools
	// should hide the actual Git installation later on PATH.
	var search []string
	for _, subdir := range []string{"shims", filepath.Join("chocolatey", "bin")} {
		entry := filepath.Join(dir, subdir)
		if err := os.MkdirAll(entry, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(entry, "git.exe"), nil, 0o700); err != nil {
			t.Fatal(err)
		}
		search = append(search, entry)
	}
	t.Setenv("PATH", strings.Join(append(search, os.Getenv("PATH")), string(os.PathListSeparator)))
	home := filepath.Join(dir, "Zoë & 花")
	ssh := windowsHostTarget()
	probe := SSHWindowsStorageCommand(&ssh, []string{home})
	sample, err := MeasureWindowsSSHStorage(&probe, func(command *CommandSpec) (CommandOutput, error) {
		line := command.Args[len(command.Args)-1]
		cmd := exec.Command("cmd.exe")
		cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: `cmd.exe /d /c "` + line + `"`}
		cmd.Env = append(os.Environ(), "USERPROFILE="+home, "LocalAppData="+dir, "TEMP="+dir, "TMP="+dir)
		input, _ := command.SensitiveStdin()
		out, err := RunWithInput(cmd, input)
		if err != nil {
			t.Fatal(err)
		}
		return CommandOutput{Status: out.Status.ExitCode(), Stdout: out.Stdout, Stderr: out.Stderr}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	native := MeasureWindowsFilesystems([]string{dir})
	if sample.Home == nil || *sample.Home != home || len(sample.Filesystems) != 1 || len(native) != 1 ||
		sample.Filesystems[0].TotalBytes != native[0].TotalBytes || !slices.Contains(sample.Filesystems[0].Paths, home) {
		t.Fatalf("storage=%+v, native=%+v", sample, native)
	}
}
