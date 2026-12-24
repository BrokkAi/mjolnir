//go:build unix

package controller

import (
	"os"
	"path/filepath"
	"testing"
)

func TestAManagedWorktreeOnAnSSHHostWithHiddenNestedSubmoduleWorkIsNotClean(t *testing.T) {
	programs := t.TempDir()
	requireNoError(t, os.WriteFile(filepath.Join(programs, "ssh"), []byte(standInSSH), 0o755))
	t.Setenv("HOST_BIN", programs)
	t.Setenv("PATH", programs+string(os.PathListSeparator)+os.Getenv("PATH"))
	hiddenNestedSubmoduleWorkIsNotClean(t, SSHWorktreeTarget())
}
