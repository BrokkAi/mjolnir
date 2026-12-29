//go:build !windows

package sessionruntime

import (
	"os"
	"testing"
)

func grantPrivateKeyGroupRead(t *testing.T, path string) string {
	t.Helper()
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}
	return "chmod 600"
}
