package core

import (
	"runtime"
	"testing"
)

// A Windows SSH project may live on a network share (#2046). Every consumer of
// a project path reads it with the same rule as registration, on every
// controller, while a POSIX target keeps `\` as an ordinary name character.
func TestAWindowsNetworkPathProjectIsAcceptedByEveryConsumer(t *testing.T) {
	for _, path := range []string{`\\server\share\repo`, `//server/share/repo`, `\\?\UNC\server\share\repo`, `\\?\C:\work\repo`} {
		if err := ValidateBareProjectPath(SshHostOsWindows, path); err != nil {
			t.Errorf("registration refused %q: %v", path, err)
		}
		if !projectDirectoryIsSafe(path, false, SshHostOsWindows) {
			t.Errorf("stored record refused %q", path)
		}
		if !IsProjectAbsolute(path) {
			t.Errorf("discovery refused %q", path)
		}
	}
	// Windows reads a device namespace and an incomplete network name as
	// absolute, but neither names a project directory.
	for _, path := range []string{`\\server`, `\\`, `//server`, `\\.\pipe\name`, `\\?\Volume{1}\repo`, `\\?\UNC\server`, `1:\repo`} {
		if ValidateBareProjectPath(SshHostOsWindows, path) == nil || projectDirectoryIsSafe(path, false, SshHostOsWindows) || IsFilesystemPathForSSH(SshHostOsWindows, path) {
			t.Errorf("accepted %q as a project directory", path)
		}
	}
	// Settings that only need a path Windows reads as absolute keep taking
	// them: a target's writable_paths may name a directory on a volume
	// without a drive letter.
	for _, path := range []string{`\\?\Volume{0b2c6e4a-1f3d-4c5e-9a7b-2d8f6e1c3b5a}\scratch`, `\\.\pipe\name`, `\\server`} {
		if !IsAbsoluteForSSH(SshHostOsWindows, path) {
			t.Errorf("IsAbsoluteForSSH refused %q", path)
		}
		if got, belowHome, ok := WritablePathForSSH(SshHostOsWindows, path); !ok || belowHome || got != path {
			t.Errorf("writable path %q read as %q, %v, %v", path, got, belowHome, ok)
		}
	}
	for _, path := range []string{`\\server\share\..\other`, `//server/share/repo/../x`} {
		if ValidateBareProjectPath(SshHostOsWindows, path) == nil || projectDirectoryIsSafe(path, false, SshHostOsWindows) {
			t.Errorf("accepted %q with a parent component", path)
		}
	}
}

// Git for Windows prints a network path with `/`, so the checkout root a Linux
// daemon records is `//server/share/repo`. A relative Git path joins below it
// with `\`. Only a Windows target reads `\\other\share\hooks` as absolute.
func TestResolveGitPathReadsANetworkPathByTheTargetsRules(t *testing.T) {
	for _, row := range []struct {
		os                SshHostOs
		directory, output string
		want              string
	}{
		{SshHostOsWindows, `\\server\share\repo`, "//server/share/repo/.git\n", "//server/share/repo/.git"},
		{SshHostOsWindows, "//server/share/repo", "//server/share/repo/.git\n", "//server/share/repo/.git"},
		{SshHostOsWindows, "//server/share/repo", `\\other\share\hooks` + "\n", `\\other\share\hooks`},
		{SshHostOsWindows, "//server/share/repo", ".git/info/exclude\n", `\\server\share\repo\.git\info\exclude`},
		{SshHostOsWindows, `\\server\share\repo\sub`, "../.git\n", `\\server\share\repo\.git`},
		{SshHostOsWindows, `\\?\UNC\server\share\repo`, ".git\n", `\\?\UNC\server\share\repo\.git`},
		{SshHostOsWindows, `\\?\UNC\server\share\repo`, ".git/info/exclude\n", `\\?\UNC\server\share\repo\.git\info\exclude`},
		{SshHostOsPosix, "//server/share/repo", `\\other\share\hooks` + "\n", `/server/share/repo/\\other\share\hooks`},
	} {
		got, err := ResolveGitPath(row.os, row.directory, row.output)
		if err != nil || got != row.want {
			t.Errorf("ResolveGitPath(%q, %q, %q) = %q, %v; want %q", row.os, row.directory, row.output, got, err, row.want)
		}
	}
	for _, escape := range []string{"../../.git\n", "../../../.git\n"} {
		if got, err := ResolveGitPath(SshHostOsWindows, `\\server\share\repo`, escape); err == nil {
			t.Errorf("a path above the share root resolved to %q", got)
		}
	}
	if _, err := ResolveGitPath(SshHostOsWindows, "/projects/app", ".git\n"); err == nil {
		t.Error("a Windows target took a POSIX directory as absolute")
	}
}

// On a POSIX target `\\server\share` is a relative name.
func TestABackslashNetworkPathStaysRelativeOnAPosixTarget(t *testing.T) {
	if IsAbsoluteForSSH(SshHostOsPosix, `\\server\share`) {
		t.Error(`\\server\share is absolute on POSIX`)
	}
	if ValidateBareProjectPath(SshHostOsPosix, `\\server\share\repo`) == nil {
		t.Error("POSIX registration accepted a backslash network path")
	}
	// A Windows controller keeps accepting a host path in a POSIX record
	// (state.go's legacy allowance), as it does a drive path.
	if runtime.GOOS != "windows" && projectDirectoryIsSafe(`\\server\share\repo`, false, SshHostOsPosix) {
		t.Error("POSIX stored record accepted a backslash network path")
	}
}
