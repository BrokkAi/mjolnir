package controller

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

// The script an SSH bare target runs to remove a destroyed session's raw
// launch record is run here as the target's shell runs it, over a real git
// repository. A record that cannot be deleted must fail the script, which
// once took its exit status from its last line, the rmdir.
func TestRemoteLaunchRecordRemovalReportsARecordItCannotDelete(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the script runs on POSIX targets")
	}
	run := func(t *testing.T, project, id string) (string, error) {
		t.Helper()
		command := exec.Command("sh", "-c", removeLaunchRecordScript, "mj-remove-launch", project, id)
		command.Env = append(os.Environ(), "LC_ALL=C")
		output, err := command.CombinedOutput()
		return string(output), err
	}
	repository := func(t *testing.T) (project, sessions string) {
		t.Helper()
		project = t.TempDir()
		if output, err := exec.Command("git", "init", "-q", project).CombinedOutput(); err != nil {
			t.Fatalf("git init: %v: %s", err, output)
		}
		return project, filepath.Join(project, ".git", "mj", "sessions")
	}
	write := func(t *testing.T, path string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("record\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("a record that is already gone is removed", func(t *testing.T) {
		project, _ := repository(t)
		if output, err := run(t, project, "gone"); err != nil {
			t.Fatalf("%v: %s", err, output)
		}
	})
	t.Run("a directory that still holds something is left", func(t *testing.T) {
		project, sessions := repository(t)
		write(t, filepath.Join(sessions, "busy", "launch"))
		write(t, filepath.Join(sessions, "busy", "other"))
		if output, err := run(t, project, "busy"); err != nil {
			t.Fatalf("%v: %s", err, output)
		}
		if _, err := os.Stat(filepath.Join(sessions, "busy", "launch")); !os.IsNotExist(err) {
			t.Fatalf("the record is still there: %v", err)
		}
		if _, err := os.Stat(filepath.Join(sessions, "busy", "other")); err != nil {
			t.Fatalf("the other file went: %v", err)
		}
	})
	t.Run("a record that cannot be deleted fails the removal", func(t *testing.T) {
		project, sessions := repository(t)
		record := filepath.Join(sessions, "stuck", "launch")
		write(t, record)
		directory := filepath.Dir(record)
		if err := os.Chmod(directory, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(directory, 0o700) })
		// Some accounts and filesystems write through a read-only directory.
		if probe := filepath.Join(directory, "probe"); os.WriteFile(probe, nil, 0o600) == nil {
			_ = os.Remove(probe)
			t.Skip("this account can write through a read-only directory")
		}
		output, err := run(t, project, "stuck")
		if err == nil {
			t.Fatalf("the removal reported success: %s", output)
		}
		if output == "" {
			t.Fatal("the failure carries no reason for the daemon to report")
		}
		if _, err := os.Stat(record); err != nil {
			t.Fatalf("the record is gone after a failed removal: %v", err)
		}
	})
}
