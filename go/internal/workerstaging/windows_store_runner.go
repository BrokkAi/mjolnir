package workerstaging

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

var windowsStoreStart = []byte("hel-run-start\n")
var windowsStoreExit = []byte("hel-run-exit: ")

var errWindowsWorkerMissing = errors.New("Windows worker executable missing")

// Only the shell branch that skipped dispatch permits publication and one
// retry. Losing either worker marker leaves the outcome unknown.
func runWindowsStoreOperation(sensitive bool, run func() (core.CommandOutput, error), ensure func() error) (core.CommandOutput, error) {
	for attempt := 0; ; attempt++ {
		output, err := run()
		if err != nil {
			return output, err
		}
		if core.WindowsProgramMissing(output) {
			if ensure == nil || attempt != 0 {
				return output, errWindowsWorkerMissing
			}
			if err := ensure(); err != nil {
				return output, fmt.Errorf("publish Windows worker: %w", err)
			}
			continue
		}
		start := bytes.Index(output.Stderr, windowsStoreStart)
		if start > 0 && output.Stderr[start-1] != '\n' {
			start = -1
		}
		// Without a start line, none of the diagnostics are known to
		// precede the sensitive command's own output.
		before := output.Stderr[:max(start, 0)]
		failure := func(message string, detail []byte) error {
			if sensitive {
				detail = before
			}
			if len(bytes.TrimSpace(detail)) == 0 {
				return errors.New(message)
			}
			return fmt.Errorf("%s: %s", message, detail)
		}
		if start < 0 {
			return output, failure(fmt.Sprintf("Windows worker outcome unknown (status %d)", output.Status), output.Stderr)
		}
		stderr := append([]byte{}, output.Stderr[:start]...)
		stderr = append(stderr, output.Stderr[start+len(windowsStoreStart):]...)
		end := bytes.LastIndex(stderr, windowsStoreExit)
		if end <= 0 || stderr[end-1] != '\n' || len(stderr) == 0 || stderr[len(stderr)-1] != '\n' {
			output.Stderr = stderr
			return output, failure("Windows worker started but did not report completion", stderr)
		}
		status, err := strconv.Atoi(string(stderr[end+len(windowsStoreExit) : len(stderr)-1]))
		if err != nil || status != output.Status {
			output.Stderr = stderr
			return output, failure("Windows worker reported an invalid exit status", stderr[end:])
		}
		// The writer adds exactly one newline to put the marker on its own line.
		output.Stderr = stderr[:end-1]
		return output, nil
	}
}

// WindowsStoreRunner reuses a verified host-store executable. A complete
// hel-run-start/hel-run-exit pair returns the program's status and output.
// Only a confirmed missing executable may trigger re-publication.
type WindowsStoreRunner struct {
	executor   core.CommandExecutor
	locator    *core.TargetsTargetLocator
	source     string
	executable string
	readOnly   bool
}

// NewWindowsStoreRunner ensures the build before its first use.
func NewWindowsStoreRunner(executor core.CommandExecutor, locator *core.TargetsTargetLocator, source string) (_ *WindowsStoreRunner, err error) {
	ctx, cancel := workerDownloadContext(context.Background(), executor)
	defer cancel(&err)
	return newWindowsStoreRunner(ctx, executor, locator, source)
}

func newWindowsStoreRunner(ctx context.Context, executor core.CommandExecutor, locator *core.TargetsTargetLocator, source string) (*WindowsStoreRunner, error) {
	executable, err := ensureWindowsWorkerPublished(ctx, executor, locator, source)
	if err != nil {
		return nil, err
	}
	return &WindowsStoreRunner{executor: executor, locator: locator, source: source, executable: executable}, nil
}

// RunWindowsStore executes a subcommand, ensuring the daemon's build first.
func RunWindowsStore(executor core.CommandExecutor, locator *core.TargetsTargetLocator, source string, args []string) (core.CommandOutput, error) {
	runner, err := NewWindowsStoreRunner(executor, locator, source)
	if err != nil {
		return core.CommandOutput{}, err
	}
	return runner.Run(args)
}

// RunWindowsStoreReadOnly invokes an already published build without ensuring
// or waiting for the store. The source is local and is used only for its digest.
func RunWindowsStoreReadOnly(executor core.CommandExecutor, locator *core.TargetsTargetLocator, source string, args []string) (core.CommandOutput, error) {
	runner, err := NewWindowsStoreRunnerReadOnly(executor, locator, source)
	if err != nil {
		return core.CommandOutput{}, err
	}
	return runner.Run(args)
}

// NewWindowsStoreRunnerReadOnly creates a reusable handle without publishing.
func NewWindowsStoreRunnerReadOnly(executor core.CommandExecutor, locator *core.TargetsTargetLocator, source string) (*WindowsStoreRunner, error) {
	digest, err := core.WorkerExecutableDigest(source)
	if err != nil {
		return nil, err
	}
	return newWindowsStoreRunnerReadOnlyDigest(executor, locator, digest), nil
}

func newWindowsStoreRunnerReadOnlyDigest(executor core.CommandExecutor, locator *core.TargetsTargetLocator, digest string) *WindowsStoreRunner {
	return &WindowsStoreRunner{executor: executor, locator: locator, executable: windowsJoin(windowsJoin(WindowsWorkerStoreRoot(), digest), "hel.exe"), readOnly: true}
}

func (r *WindowsStoreRunner) Run(args []string) (core.CommandOutput, error) {
	return r.run(args, !r.readOnly, false)
}

// RunWithInput opens a local file afresh for every attempt, including retries.
func (r *WindowsStoreRunner) RunWithInput(args []string, inputPath string) (core.CommandOutput, error) {
	if inputPath == "" {
		return core.CommandOutput{}, errors.New("Windows worker input file is required")
	}
	return r.runWithInput(args, !r.readOnly, false, inputPath, nil)
}

func runWindowsStoreWithInput(path string, execute func(io.Reader) (core.CommandOutput, error)) (core.CommandOutput, error) {
	input, err := os.Open(path)
	if err != nil {
		return core.CommandOutput{}, fmt.Errorf("open Windows worker input: %w", err)
	}
	output, runErr := execute(input)
	if closeErr := input.Close(); closeErr != nil {
		return output, errors.Join(runErr, fmt.Errorf("close Windows worker input: %w", closeErr))
	}
	return output, runErr
}

func (r *WindowsStoreRunner) run(args []string, allowEnsure, recovery bool) (core.CommandOutput, error) {
	return r.runWithInput(args, allowEnsure, recovery, "", nil)
}

func (r *WindowsStoreRunner) runWithInput(args []string, allowEnsure, recovery bool, inputPath string, inner *core.CommandSpec) (core.CommandOutput, error) {
	ssh := WindowsHost(r.locator)
	if ssh == nil {
		return core.CommandOutput{}, fmt.Errorf("Windows host required")
	}
	run := func() (core.CommandOutput, error) {
		traffic := core.SshTrafficClassControl
		if inputPath != "" {
			traffic = core.SshTrafficClassBulk
		}
		command := targets.WindowsWorkerSubcommand(traffic, ssh, r.executable, append([]string{"--hel-run"}, args...))
		if inner != nil {
			command = command.Wrapping(inner)
		}
		if inputPath == "" {
			return r.executor.Execute(&command)
		}
		return runWindowsStoreWithInput(inputPath, func(input io.Reader) (core.CommandOutput, error) {
			return r.executor.ExecuteWithStdin(&command, input)
		})
	}
	ensure := func() error {
		if !allowEnsure {
			if recovery {
				return ErrWindowsWorkerNeedsPreparation
			}
			return fmt.Errorf("published Windows worker unavailable")
		}
		path, err := EnsureWindowsWorkerPublished(r.executor, r.locator, r.source)
		if err == nil {
			r.executable = path
		}
		return err
	}
	return runWindowsStoreOperation(inner != nil && inner.SensitiveOutput, run, ensure)
}

// RunWithBytes sends a reopenable in-memory payload to a prepared helper.
func (r *WindowsStoreRunner) RunWithBytes(args []string, input []byte) (core.CommandOutput, error) {
	ssh := WindowsHost(r.locator)
	if ssh == nil {
		return core.CommandOutput{}, errors.New("Windows host required")
	}
	run := func() (core.CommandOutput, error) {
		command := targets.WindowsWorkerSubcommand(core.SshTrafficClassControl, ssh, r.executable, append([]string{"--hel-run"}, args...))
		return r.executor.ExecuteWithStdin(&command, bytes.NewReader(input))
	}
	return runWindowsStoreOperation(false, run, func() error { return ErrWindowsWorkerNeedsPreparation })
}
