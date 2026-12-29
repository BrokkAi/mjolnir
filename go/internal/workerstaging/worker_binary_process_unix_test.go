//go:build unix

package workerstaging

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestDirectoryPresenceNeverReportsAnExistingPathAbsent(t *testing.T) {
	root := t.TempDir()
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare}
	probe := func(name string) (string, error) {
		command := DirectoryPresenceCommand(locator, filepath.Join(root, name))
		output, err := exec.Command(command.Program, command.Args...).Output()
		return string(output), err
	}
	for _, name := range []string{"file", "new\nline"} {
		if err := os.WriteFile(filepath.Join(root, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("nowhere", filepath.Join(root, "dangling")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"file", "new\nline", "file/below", "dangling", "dangling/below"} {
		path := filepath.Join(root, name)
		if available, err := DirectoryAvailable(locator, path, core.ProcessExecutor{}); available || !errors.Is(err, core.ErrPathNotDirectory) {
			t.Errorf("%q: available=%v, error=%v, want ErrPathNotDirectory", name, available, err)
		}
	}
	if output, err := probe("missing/below"); err != nil || output != "absent\n" {
		t.Errorf("below a missing directory: printed %q (%v)", output, err)
	}
	if output, err := probe("missing"); err != nil || output != "absent\n" {
		t.Errorf("missing: printed %q (%v)", output, err)
	}

	// The kernel follows a link before the `..` after it.
	for _, directory := range []string{"work", "data/nested"} {
		if err := os.MkdirAll(filepath.Join(root, directory), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(root, "data/nested"), filepath.Join(root, "work/link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("nowhere", filepath.Join(root, "data/retained")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "data", core.RelayDBFile), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	above := root + "/work/link/.."
	for _, test := range []struct {
		command core.CommandSpec
		want    string
	}{
		{DirectoryPresenceCommand(locator, above+"/retained"), "not-directory\n"},
		{WorkerRecoveryCommand(locator, above), "recoverable\n"},
	} {
		output, err := exec.Command(test.command.Program, test.command.Args...).Output()
		if string(output) != test.want || err != nil {
			t.Errorf("%s: printed %q (%v), want %q", test.command.Purpose, output, err, test.want)
		}
	}

	// Root can read and search every directory, so another user looks at these.
	for directory, mode := range map[string]os.FileMode{"unreadable": 0o111, "unsearchable": 0o444} {
		path := filepath.Join(root, directory)
		if err := os.MkdirAll(filepath.Join(path, "below"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(path, 0o755) })
	}
	for _, directory := range []string{filepath.Dir(root), root} {
		if err := os.Chmod(directory, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("unsearchable/below", filepath.Join(root, "inaccessible-link")); err != nil {
		t.Fatal(err)
	}
	executor := &workerTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		run := exec.Command(command.Program, command.Args...)
		run.Dir = "/"
		if os.Geteuid() == 0 {
			run.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 65534, Gid: 65534}}
		}
		output, err := run.Output()
		if err != nil {
			var exit *exec.ExitError
			if !errors.As(err, &exit) {
				t.Fatal(err)
			}
			return core.CommandOutput{Status: exit.ExitCode(), Stdout: output, Stderr: exit.Stderr}, nil
		}
		return core.CommandOutput{Stdout: output}, nil
	}}
	for _, name := range []string{"unreadable", "unreadable/missing", "unsearchable/below", "inaccessible-link"} {
		path := filepath.Join(root, name)
		available, err := DirectoryAvailable(locator, path, executor)
		if available || err == nil || (name != "inaccessible-link" && errors.Is(err, core.ErrPathNotDirectory)) {
			t.Errorf("%s: available=%v, error=%v, want inspection failure", name, available, err)
		}
		command := WorkerRecoveryCommand(locator, path)
		if output, err := executor.Execute(&command); err != nil || output.Status == 0 || len(output.Stdout) != 0 {
			t.Errorf("%s: recovery output=%+v (%v), want unknown", name, output, err)
		}
	}
}

// Mjolnir gives up what it takes for absent, so a path that is there must not
// be, whatever its name and the target's settings for ls and sh (#2613).
func TestAPathThatIsThereIsNotAbsentWhateverItsNameAndTheTargetsSettings(t *testing.T) {
	for _, setting := range [][2]string{{"QUOTING_STYLE", "literal"}, {"QUOTING_STYLE", "shell-always"}, {"QUOTING_STYLE", "c"}, {"SHELLOPTS", "noglob"}, {"BASHOPTS", "failglob"}, {"BASHOPTS", "nullglob"}, {"CDPATH", "/"}} {
		for _, name := range []string{"plain", "it's \"café\"\\ *", "two\nlines", ".hidden", "*", ".*", "[a]?", `b\s`} {
			t.Run(setting[1]+"/"+name, func(t *testing.T) {
				t.Setenv(setting[0], setting[1])
				parent := t.TempDir()
				path := filepath.Join(parent, name)
				locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: path}
				answer := func(command core.CommandSpec) string {
					t.Helper()
					output, err := core.ProcessExecutor{}.Execute(&command)
					if err != nil {
						t.Fatal(err)
					}
					if output.Status != 0 {
						return "unknown"
					}
					return strings.TrimSpace(string(output.Stdout))
				}
				expect := func(state, directory, recovery string) {
					t.Helper()
					if got := answer(DirectoryPresenceCommand(locator, path)); got != directory {
						t.Errorf("%s: directory %q, want %q", state, got, directory)
					}
					if got := answer(WorkerRecoveryCommand(locator, path)); got != recovery {
						t.Errorf("%s: recovery %q, want %q", state, got, recovery)
					}
				}

				expect("nothing", "absent", "absent")
				if err := os.WriteFile(path+"x", nil, 0o644); err != nil {
					t.Fatal(err)
				}
				expect("a longer name", "absent", "absent")
				if err := os.Symlink("nowhere", path); err != nil {
					t.Fatal(err)
				}
				expect("a dangling link", "not-directory", "unknown")
				record := WorkerExitRecordReadOf(locator, parent, core.WorkerRootLayout{ExitEvidence: name})
				if got := answer(*record.Command); got != "unknown" {
					t.Errorf("exit record behind a dangling link: %q", got)
				}
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if got := answer(*record.Command); got != "null" {
					t.Errorf("no exit record: %q", got)
				}
				if err := os.WriteFile(path, nil, 0o644); err != nil {
					t.Fatal(err)
				}
				expect("a file", "not-directory", "unknown")
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(path, 0o755); err != nil {
					t.Fatal(err)
				}
				expect("an empty directory", "present", "nothing")
				for _, file := range []struct{ name, recovery string }{
					{core.RelayDBFile, "recoverable"},
					{"resume-parent-recovery.json", "partial"},
					{"resume-checkout-recovery.json", "checkout-partial"},
				} {
					if err := os.WriteFile(filepath.Join(path, file.name), nil, 0o644); err != nil {
						t.Fatal(err)
					}
					expect(file.name, "present", file.recovery)
				}
			})
		}
	}
}

func TestDirectoryAvailablePreservesProbeFailures(t *testing.T) {
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "test"}}
	for _, out := range []core.CommandOutput{
		{Stdout: []byte("unknown")},
		{Status: 1, Stderr: []byte("permission denied")},
		{Status: 255, Stdout: []byte("not-directory"), Stderr: []byte("ssh disconnected")},
	} {
		executor := &workerTestExecutor{execute: func(*core.CommandSpec) (core.CommandOutput, error) { return out, nil }}
		if available, err := DirectoryAvailable(locator, "/retained", executor); available || err == nil || errors.Is(err, core.ErrPathNotDirectory) {
			t.Errorf("%+v: available=%v, error=%v, want inspection failure", out, available, err)
		}
	}
}
