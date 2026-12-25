//go:build unix

package workerstaging

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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
		if output, err := probe(name); err == nil || output != "" {
			t.Errorf("%q: printed %q (%v), want an error", name, output, err)
		}
	}
	if output, err := probe("file/below"); err == nil || output != "" {
		t.Errorf("below a file: printed %q (%v), want an error", output, err)
	}
	if output, err := probe("missing/below"); err != nil || output != "absent\n" {
		t.Errorf("below a missing directory: printed %q (%v)", output, err)
	}
	if output, err := probe("missing"); err != nil || output != "absent\n" {
		t.Errorf("missing: printed %q (%v)", output, err)
	}
}

// Mjolnir gives up what it takes for absent, so a path that is there must not
// be, however the target's `ls` writes its name (#2613).
func TestAPathThatIsThereIsNotAbsentWhateverItsNameAndTheQuotingStyle(t *testing.T) {
	for _, style := range []string{"literal", "shell-always", "c"} {
		for _, name := range []string{"plain", "it's \"café\"\\ *", "two\nlines", ".hidden", "*"} {
			t.Run(style+"/"+name, func(t *testing.T) {
				t.Setenv("QUOTING_STYLE", style)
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
				if err := os.Symlink("nowhere", path); err != nil {
					t.Fatal(err)
				}
				expect("a dangling link", "unknown", "unknown")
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
				expect("a file", "unknown", "unknown")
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
