// Port of the tests in mj-core/src/targets.rs that run on every platform.

package core

import (
	"slices"
	"strings"
	"testing"
)

func TestPodmanExecKeepsTheContainerConfiguredUser(t *testing.T) {
	cases := [][]string{
		{"exec", "--detach", "session", "true"},
		{"exec", "--user", "1000:1000", "session", "id"},
		{"exec", "session", "tool", "--user", "42"},
	}
	for _, args := range cases {
		if got := NewCommandSpec("podman", args).Args; !slices.Equal(got, args) {
			t.Fatalf("podman %v became %v", args, got)
		}
	}
	args := []string{"exec", "session", "id"}
	if got := NewCommandSpec("docker", args).Args; !slices.Equal(got, args) {
		t.Fatalf("docker %v became %v", args, got)
	}
}

func TestCheckedCommandOutputRedactsGitDiagnosticsOnly(t *testing.T) {
	command := NewCommandSpec("git", []string{"fetch", "origin"})
	const diagnostic = "fatal: unable to access 'https://host/r.git?access_token=X/': connection refused"
	for _, marker := range []string{"", "MJ_STEP_FAILED 0 128 \"fetch origin\"\n"} {
		output := CommandOutput{Status: 128, Stderr: []byte(marker + diagnostic)}
		_, err := CheckedCommandOutput(&command, output)
		if err == nil || !strings.Contains(err.Error(), "https://host/r.git") || strings.Contains(err.Error(), "access_token") || !strings.Contains(err.Error(), "connection refused") {
			t.Errorf("fetch error = %v", err)
		}
	}
	output := CommandOutput{Stdout: []byte(diagnostic), Stderr: []byte(diagnostic)}
	got, err := CheckedCommandOutput(&command, output)
	if err != nil || string(got.Stdout) != diagnostic || string(got.Stderr) != diagnostic {
		t.Fatalf("raw command output changed: %v, %v", got, err)
	}
}
