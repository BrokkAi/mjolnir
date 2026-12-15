//go:build linux || darwin

package worker

import (
	"slices"
	"strings"
	"testing"
)

func TestDarwinLsofPartialResults(t *testing.T) {
	for _, tc := range []struct {
		status         int
		stdout, stderr string
		want           []string
		failure        string
	}{
		{1, "", "", nil, ""},
		{1, "p42\ncGoogle Chrome Helper\nfcwd\nf1\np9\ncfoo\xff\np42\nf2\np5\n", "", []string{"42 Google Chrome Helper", "9 foo�", "5"}, ""},
		{1, "p3\ncsleep\n", "warning", []string{"3 sleep"}, ""},
		{0, "", "permission denied", nil, "permission denied"},
		{1, "", "permission denied", nil, "permission denied"},
		{2, "p1\n", "", nil, "status 2"},
		{-1, "", "", nil, "status -1"},
	} {
		got, err := classifyDarwinLsofHolders("repo", tc.status, []byte(tc.stdout), []byte(tc.stderr))
		if !slices.Equal(got, tc.want) || (err == nil) != (tc.failure == "") || err != nil && !strings.Contains(err.Error(), tc.failure) {
			t.Errorf("lsof %+v returned %q, %v", tc, got, err)
		}
	}
	for _, bad := range []string{"ccmd", "fcwd", "p2\n?", "p0", "p+1", "p4294967296", "garbled"} {
		if _, err := classifyDarwinLsofHolders("repo", 1, []byte(bad), nil); err == nil {
			t.Errorf("accepted malformed lsof output %q", bad)
		}
	}
}
