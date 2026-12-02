// Port of the tests in mj-targets/src/targets/cleanup.rs
// (cfg(all(test, unix))).

//go:build unix

package targets

import (
	"fmt"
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
