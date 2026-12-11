//go:build windows

package core

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWindowsTargetVolumeAndAbsolutenessMatchFilepath(t *testing.T) {
	for _, path := range []string{
		``, `x`, `C:`, `C:relative`, `C:\`, `C:\x`, `C:/work`, `\other`,
		`\\server`, `\\server\share`, `\\server\share\x`, `//server/share/x`,
		`\\?\C:\x`, `\\?\UNC\server\share\x`, `\\.\COM1`, `\??\C:\x`,
		`C:\link\..\x`, `\\server\share\.\x`,
	} {
		t.Run(path, func(t *testing.T) {
			volume := TextForSSH(SshHostOsWindows, path[:windowsVolumeNameLen(path)])
			if want := filepath.VolumeName(path); volume != want {
				t.Errorf("volume = %q, want %q", volume, want)
			}
			if got, want := windowsPathIsAbsolute(path), filepath.IsAbs(path); got != want {
				t.Errorf("absolute = %v, want %v", got, want)
			}
		})
	}
	for _, relative := range []string{`x`, `folder\child`, `folder/child`} {
		if got, want := ResolveChildDirectoryForSSH(SshHostOsWindows, `C:\repo`, relative), filepath.Join(`C:\repo`, relative); got != want {
			t.Errorf("join %q = %q, want %q", relative, got, want)
		}
	}
}

func TestWindowsDriveRelativeChoosesRootedChild(t *testing.T) {
	base := t.TempDir()
	drive := filepath.VolumeName(base)
	relativeBase := strings.TrimLeft(strings.TrimPrefix(base, drive), `\/`)
	rootChild := filepath.Join(base, "target")
	shadowChild := filepath.Join(base, relativeBase, "target")
	for _, directory := range []string{rootChild, shadowChild} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	requested := drive + relativeBase + `\target`
	got := ResolveChildDirectoryForSSH(SshHostOsWindows, base, requested)
	if got != rootChild || got == shadowChild {
		t.Fatalf("drive-relative child = %q, want %q (not %q)", got, rootChild, shadowChild)
	}
	if info, err := os.Stat(got); err != nil || !info.IsDir() {
		t.Fatalf("resolved child = %q, %v", got, err)
	}
}

func TestWindowsTargetJoinMatchesHostComponentRules(t *testing.T) {
	for _, tc := range []struct{ base, relative string }{
		{`C:\repo`, `x`}, {`C:\repo`, `one\child`}, {`C:\repo`, `\other`},
		{`C:\repo`, `C:child`}, {`C:\repo`, `D:\other`},
		{`C:\repo`, `\\server\share\x`}, {`C:\repo`, `//server/share/x`},
		{`C:\parent`, `//server/share/repo`},
		{`C:\repo`, `\\?\C:\x`}, {`C:\repo`, `.\child`}, {`C:\repo`, `link\..\x`},
		{`C:/repo`, `x`}, {`C:/repo`, `\other`},
	} {
		if got, want := ResolveChildDirectoryForSSH(SshHostOsWindows, tc.base, tc.relative), Join(tc.base, tc.relative); got != want {
			t.Errorf("join %q + %q = %q, host Join = %q", tc.base, tc.relative, got, want)
		}
	}
}
