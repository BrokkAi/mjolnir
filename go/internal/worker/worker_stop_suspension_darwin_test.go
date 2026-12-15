package worker

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
)

func TestDarwinCheckoutHolders(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "unopened"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing", filepath.Join(dir, "dangling")); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "/bin/sleep", "60")
	cmd.Dir = dir
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	got, err := checkoutHolders(dir)
	if killErr := cmd.Process.Kill(); killErr != nil {
		t.Fatal(killErr)
	}
	_ = cmd.Wait()
	if err != nil || !slices.Contains(got, fmt.Sprintf("%d sleep", cmd.Process.Pid)) {
		t.Fatalf("holders with sleep %d = %q, %v", cmd.Process.Pid, got, err)
	}
	if got, err := checkoutHolders(dir); err != nil || len(got) != 0 {
		t.Fatalf("holders after sleep exited = %q, %v", got, err)
	}
	if os.Geteuid() != 0 {
		private := filepath.Join(dir, "unreadable")
		if err := os.Mkdir(private, 0000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := os.Chmod(private, 0700); err != nil {
				t.Error(err)
			}
		})
		if got, err := checkoutHolders(dir); err == nil {
			t.Fatalf("unreadable directory gave holders %q without a scan error", got)
		}
	}
}
