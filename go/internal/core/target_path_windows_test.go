//go:build windows

package core

import (
	"path/filepath"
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
			if got, want := IsWindowsAbsolute(path), filepath.IsAbs(path); got != want {
				t.Errorf("absolute = %v, want %v", got, want)
			}
		})
	}
	for _, relative := range []string{`x`, `folder\child`, `folder/child`} {
		if got, want := JoinForSSH(SshHostOsWindows, `C:\repo`, relative), filepath.Join(`C:\repo`, relative); got != want {
			t.Errorf("join %q = %q, want %q", relative, got, want)
		}
	}
}
