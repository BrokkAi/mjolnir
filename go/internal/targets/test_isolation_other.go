// Port of the non-Unix parts of mj-targets/src/test_isolation.rs.

//go:build !unix

package targets

import (
	"bytes"
	"errors"
	"fmt"
	"os/exec"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Output runs the child and returns its output. It fails when the child could
// not be run or ran no test (see requireRan) and otherwise leaves the verdict
// to the caller.
func (t *IsolatedTest) Output() (core.ProcessOutput, error) {
	defer t.removeConfigDir()
	command := t.command
	command.Env = t.environment()
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	err := command.Run()
	var exited *exec.ExitError
	if err != nil && !errors.As(err, &exited) {
		return core.ProcessOutput{}, fmt.Errorf("run isolated %s: %w", t.name, err)
	}
	return t.requireRan(core.ProcessOutput{Status: command.ProcessState, Stdout: stdout.Bytes(), Stderr: stderr.Bytes()})
}

// MakeTreeWritable does nothing off Unix: a read-only file is removed there
// without changing its permissions first.
func MakeTreeWritable(string) {}
