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

// A non-255 result without a start marker means Windows did not launch the
// helper. An unlaunchable existing image is accepted as a miss: publication
// retries once and reports any actual access error, leaving cleanup to collection.
func windowsStoreDidNotStart(output core.CommandOutput) bool {
	start := bytes.Index(output.Stderr, windowsStoreStart)
	return output.Status != 255 && (start < 0 || (start > 0 && output.Stderr[start-1] != '\n'))
}

// runWindowsStoreOperation retries only commands which did not start. A
// started command without a completion marker may have changed the target.
func runWindowsStoreOperation(sensitive bool, run func() (core.CommandOutput, error), ensure func() error) (core.CommandOutput, error) {
	for attempt := 0; ; attempt++ {
		output, err := run()
		if err != nil {
			return output, err
		}
		start := bytes.Index(output.Stderr, windowsStoreStart)
		// A sensitive command's errors keep only what was printed before the
		// helper started: what follows can be the program's own output.
		before := output.Stderr[:max(start, 0):max(start, 0)]
		failure := func(message string, detail []byte) error {
			if sensitive && start >= 0 {
				if len(bytes.TrimSpace(before)) == 0 {
					return errors.New(message)
				}
				detail = before
			}
			return fmt.Errorf("%s: %s", message, detail)
		}
		if start < 0 || (start > 0 && output.Stderr[start-1] != '\n') {
			if !windowsStoreDidNotStart(output) {
				return output, failure(fmt.Sprintf("Windows worker transport failed with status %d", output.Status), output.Stderr)
			}
			if attempt != 0 {
				return output, failure("Windows worker did not start", output.Stderr)
			}
			if err := ensure(); err != nil {
				return output, fmt.Errorf("publish Windows worker: %w", err)
			}
			continue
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

// WindowsStoreRunner reuses a verified host-store executable. Commands emit
// hel-run-start before work and hel-run-exit: <status> on completion. A complete
// pair returns the program status and output, stripping both lines and preserving
// stdout. A start without an exit is an error and is never retried. No start
// permits one re-ensure and retry; read-only calls instead report unavailable.
type WindowsStoreRunner struct {
	executor   core.CommandExecutor
	locator    *core.TargetsTargetLocator
	source     string
	executable string
	readOnly   bool
}

// NewWindowsStoreRunner ensures the build once; later calls only ensure again
// if the start marker proves the command did not begin.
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
	var last core.CommandOutput
	run := func() (core.CommandOutput, error) {
		traffic := core.SshTrafficClassControl
		if inputPath != "" {
			traffic = core.SshTrafficClassBulk
		}
		command := targets.WindowsWorkerSubcommand(traffic, ssh, r.executable, append([]string{"--hel-run"}, args...))
		if inner != nil {
			command = command.Wrapping(inner)
		}
		var output core.CommandOutput
		var err error
		if inputPath == "" {
			output, err = r.executor.Execute(&command)
		} else {
			output, err = runWindowsStoreWithInput(inputPath, func(input io.Reader) (core.CommandOutput, error) {
				return r.executor.ExecuteWithStdin(&command, input)
			})
		}
		last = output
		return output, err
	}
	ensure := func() error {
		if !allowEnsure {
			// SSH itself uses 255 for transport failure. It proves nothing
			// about the target executable and must not trigger preparation.
			if recovery && windowsStoreDidNotStart(last) {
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
