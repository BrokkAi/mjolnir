//go:build windows

package harnessinstall

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Windows refuses to rename a folder while another process has a file in it
// open, and says only "Access is denied". The publish rename names the
// process, and goes through once that process lets go.
func TestPublishRenameRefusalNamesTheProcessHoldingAFile(t *testing.T) {
	root := t.TempDir()
	staging := filepath.Join(root, ".install-held")
	held := filepath.Join(staging, "bin", "held.txt")
	if err := os.MkdirAll(filepath.Dir(held), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(held, []byte("held"), 0o666); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(root, "published")
	marker := filepath.Join(root, "holder")

	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	holder := exec.Command(executable)
	holder.Env = append(os.Environ(), "MJ_TEST_HOLD_FILE="+held, "MJ_TEST_HOLD_FILE_MARKER="+marker)
	if err := core.SpawnChild(holder); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() {
		_ = holder.Wait()
		close(exited)
	}()
	t.Cleanup(func() {
		_ = holder.Process.Kill()
		<-exited
	})
	for {
		if _, err := os.Stat(marker + ".started"); err == nil {
			break
		}
		select {
		case <-exited:
			t.Fatal("the holder exited before it opened the file")
		case <-time.After(10 * time.Millisecond):
		}
	}

	err = publishRename(staging, destination)
	if err == nil {
		t.Fatal("Windows renamed a folder while another process had a file in it open")
	}
	for _, want := range []string{
		fmt.Sprintf("pid %d", holder.Process.Pid),
		"the destination does not exist",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("refusal %q does not say %q", err, want)
		}
	}

	if err := os.WriteFile(marker+".release", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	<-exited
	if err := publishRename(staging, destination); err != nil {
		t.Fatalf("rename after the holder exited: %v", err)
	}
	if _, err := os.Stat(filepath.Join(destination, "bin", "held.txt")); err != nil {
		t.Fatal(err)
	}
}
