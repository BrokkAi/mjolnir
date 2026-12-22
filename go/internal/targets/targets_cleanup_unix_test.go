// Port of the tests in mj-targets/src/targets/cleanup.rs
// (cfg(all(test, unix))).

//go:build unix

package targets

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type cleanupTestProof struct {
	target core.TargetsTargetLocator
	root   string
}

func (p *cleanupTestProof) SessionID() string                  { return "child-123" }
func (p *cleanupTestProof) Target() *core.TargetsTargetLocator { return &p.target }
func (p *cleanupTestProof) Root() string                       { return p.root }

func TestStoppedBorrowedCleanupCannotMaskWorkerRootRemovalFailure(t *testing.T) {
	root := "/tmp/parent's workers/child-123"
	proof := &cleanupTestProof{
		target: core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root},
		root:   root,
	}
	plan, err := StoppedBorrowedWorkerCleanupPlan(proof)
	if err != nil {
		t.Fatal(err)
	}
	commands, err := plan.plan.CommandsWithoutStaging()
	if err != nil {
		t.Fatal(err)
	}
	args := commands[0].Args
	script := args[len(args)-1]
	// Emulate rm failing for the worker operand and succeeding everywhere
	// else, while recording every actual operand, including quoting.
	script = fmt.Sprintf(
		"rm() { printf '%%s\\n' \"$@\"; for arg do [ \"$arg\" != %s ] || return 1; done; }\n%s",
		core.PosixQuote(root), script,
	)
	command := core.NewCommandSpec("sh", []string{"-c", script})
	output, err := core.ProcessExecutor{}.Execute(&command)
	if err != nil {
		t.Fatal(err)
	}
	if output.Status == 0 {
		t.Fatal("a failed worker root removal must fail the cleanup")
	}
	lines := strings.Split(strings.TrimSuffix(string(output.Stdout), "\n"), "\n")
	expected := []string{"-rf", "--", root, LocalNestedProfileRoot("child-123")}
	if !reflect.DeepEqual(lines, expected) {
		t.Fatalf("rm operands = %q, want %q", lines, expected)
	}
}

func TestStoppedBareCleanupRemovesReadOnlyProfileTreesWithoutFollowingLinks(t *testing.T) {
	root := t.TempDir()
	worker := filepath.Join(root, "worker")
	profile := filepath.Join(root, "profile")
	outside := filepath.Join(root, "outside")
	for _, path := range []string{filepath.Join(worker, "profile", "plugins"), filepath.Join(profile, "plugins"), outside} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(path, "plugin.json"), []byte("{}"), 0o400); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(path, 0o700) })
	}
	if err := os.Symlink(outside, filepath.Join(worker, "profile", "outside")); err != nil {
		t.Fatal(err)
	}
	command := core.NewCommandSpec("sh", []string{"-c", removeBareProfilesScript("", worker, profile, "")})
	if _, err := ExecuteChecked(core.ProcessExecutor{}, command); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{worker, profile} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("cleanup left %s: %v", path, err)
		}
	}
	if info, err := os.Stat(outside); err != nil || info.Mode().Perm() != 0o500 {
		t.Fatalf("cleanup followed a link out of the profile: %v %v", info, err)
	}
	if _, err := os.Stat(filepath.Join(outside, "plugin.json")); err != nil {
		t.Fatal(err)
	}
}
