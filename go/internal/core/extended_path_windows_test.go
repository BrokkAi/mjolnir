//go:build windows

package core

import "testing"

func TestExtendedLengthPath(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{`C:\dir\..\file`, `\\?\C:\file`},
		{`\\server\share\dir\..\file`, `\\?\UNC\server\share\file`},
		{`\\?\C:\dir\..\file`, `\\?\C:\dir\..\file`},
	} {
		got, err := ExtendedLengthPath(tc.input)
		if err != nil || got != tc.want {
			t.Errorf("ExtendedLengthPath(%q) = %q, %v; want %q", tc.input, got, err, tc.want)
		}
	}
}
