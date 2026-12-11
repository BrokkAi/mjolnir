//go:build windows

package core

import (
	"strings"
	"testing"
)

func TestWindowsSessionKeepReplacesMixedCaseEnvironment(t *testing.T) {
	key := strings.ToLower(SessionKeepDirEnv)
	environment := map[string]string{key: "old"}
	path, err := InstallSessionKeepDir(t.TempDir(), "0123456789abcdef0123456789abcdef", environment)
	if err != nil {
		t.Fatal(err)
	}
	if len(environment) != 1 || environment[SessionKeepDirEnv] != path {
		t.Fatalf("keep environment = %v, want %s=%s", environment, SessionKeepDirEnv, path)
	}
}
