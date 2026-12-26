//go:build windows

package checkpoint

import (
	"errors"
	"io/fs"
	"testing"

	"golang.org/x/sys/windows"
)

// Windows reports a link loop and a path through a file with its own errors,
// not ELOOP and ENOTDIR. Such a link under .git/worktrees names no
// registration and is skipped, while a refusal or an I/O failure is not.
func TestWindowsLinkErrorsThatNameNoWorktreeRegistration(t *testing.T) {
	stat := func(errno error) error {
		return &fs.PathError{Op: "stat", Path: `C:\repo\.git\worktrees\wt`, Err: errno}
	}
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{stat(windows.ERROR_CANT_RESOLVE_FILENAME), true},
		{stat(windows.ERROR_DIRECTORY), true},
		{stat(windows.ERROR_ACCESS_DENIED), false},
		{stat(windows.ERROR_IO_DEVICE), false},
		{errors.New("other"), false},
	} {
		if got := isNonRegistrationLinkError(tc.err); got != tc.want {
			t.Errorf("isNonRegistrationLinkError(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}
