// Port of mj-controller/src/controller/resume.rs (the cross-harness handoff
// lanes and the Move keep directory).

// Provisioning and the cross-harness compaction run as two joined lanes; a
// source's native transcript is read while watching for cancellation.
//
// Go has no task-local or thread-local worker owner, so the functions that
// ask Rust's `worker_lifecycle::capture`/`require` take a leading
// `ctx context.Context` that carries the permit:
// provisionWithCrossHarnessHandoff, blockOnCrossHarnessLane and
// executeJoinedCrossHarnessWork. Rust's `CancellationToken` is a
// `context.Context`: a lane's work gets the context that the joined run
// cancels when the peer lane fails.

package controller

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"time"
	"unicode"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// Provisioning currently performs its target plan synchronously inside an
// async function. Run the network-bound cross-harness handoff on a joined
// side runtime so it can make progress during that plan without borrowing
// the mutable controller or leaving work behind on failure.
//
// Go: the trait defaults the Rust type keeps (cleanup runs `execute`, no
// borrowed workers, no resumable work) come from CommandExecutorDefaults and
// the two cleanup methods below.
type crossHarnessProvisionExecutor[E core.CommandExecutor] struct {
	core.CommandExecutorDefaults
	inner        E
	cancellation context.Context
}

// cancelled is `self.cancellation.is_cancelled()`.
func (c *crossHarnessProvisionExecutor[E]) cancelled() bool {
	return c.cancellation.Err() != nil
}

// Rust: `CommandExecutor::execute_to_file`.
func (c *crossHarnessProvisionExecutor[E]) ExecuteToFile(command *core.CommandSpec, output *os.File) (core.CommandOutput, error) {
	if c.cancelled() {
		return core.CommandOutput{}, core.OperationCancelled("operation cancelled while provisioning destination")
	}
	return core.ExecuteCommandToFile(c.inner, command, output)
}

// Rust: `CommandExecutor::pause_deadline`.
func (c *crossHarnessProvisionExecutor[E]) PauseDeadline() *core.DeadlinePause {
	return c.inner.PauseDeadline()
}

// Rust: `CommandExecutor::cancellation_requested_without_deadline`.
func (c *crossHarnessProvisionExecutor[E]) CancellationRequestedWithoutDeadline() bool {
	return c.cancelled() || c.inner.CancellationRequestedWithoutDeadline()
}

// Rust: `CommandExecutor::execute`.
func (c *crossHarnessProvisionExecutor[E]) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if c.cancelled() {
		return core.CommandOutput{}, core.OperationCancelled("operation cancelled while provisioning destination")
	}
	return c.inner.Execute(command)
}

// The trait default: cleanup runs this type's `execute`.
func (c *crossHarnessProvisionExecutor[E]) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return c.Execute(command)
}

// The trait default: the timeout is ignored.
func (c *crossHarnessProvisionExecutor[E]) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return c.ExecuteCleanup(command)
}

// Rust: `CommandExecutor::cancellation_requested`.
func (c *crossHarnessProvisionExecutor[E]) CancellationRequested() bool {
	return c.cancelled() || c.inner.CancellationRequested()
}

// Rust: `CommandExecutor::shutdown_interrupted`.
func (c *crossHarnessProvisionExecutor[E]) ShutdownInterrupted() bool {
	return c.inner.ShutdownInterrupted()
}

func (c *crossHarnessProvisionExecutor[E]) HoldsUpgradeAdmission() bool {
	return c.inner.HoldsUpgradeAdmission()
}

// Rust: `CommandExecutor::stage_started`.
func (c *crossHarnessProvisionExecutor[E]) StageStarted(stage core.ProvisionStage) {
	c.inner.StageStarted(stage)
}

// Rust: `CommandExecutor::stage_finished`.
func (c *crossHarnessProvisionExecutor[E]) StageFinished(stage core.ProvisionStage) {
	c.inner.StageFinished(stage)
}

// Rust: `CommandExecutor::notify_notice`.
func (c *crossHarnessProvisionExecutor[E]) NotifyNotice(notice l10n.Message) {
	c.inner.NotifyNotice(notice)
}

func (c *crossHarnessProvisionExecutor[E]) ReportSessionNotice(notice core.SessionNotice) {
	notice.ReportTo(c.inner)
}

// Rust: `CommandExecutor::execute_with_stdin`.
func (c *crossHarnessProvisionExecutor[E]) ExecuteWithStdin(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	if c.cancelled() {
		return core.CommandOutput{}, core.OperationCancelled("operation cancelled while provisioning destination")
	}
	return c.inner.ExecuteWithStdin(command, input)
}

// Rust: `CommandExecutor::execute_without_deadline`.
func (c *crossHarnessProvisionExecutor[E]) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	if c.cancelled() {
		return core.CommandOutput{}, core.OperationCancelled("operation cancelled while provisioning destination")
	}
	return c.inner.ExecuteWithoutDeadline(command)
}

// Rust: `CommandExecutor::execute_with_stdin_without_deadline`.
func (c *crossHarnessProvisionExecutor[E]) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	if c.cancelled() {
		return core.CommandOutput{}, core.OperationCancelled("operation cancelled while provisioning destination")
	}
	return c.inner.ExecuteWithStdinWithoutDeadline(command, input)
}

// provisionWithCrossHarnessHandoff runs destination provisioning and the
// cross-harness compaction as joined lanes and returns the handoff context.
// ctx carries the caller's worker permit, which both lanes borrow.
func provisionWithCrossHarnessHandoff(ctx context.Context, controller *Controller, sessionID string, executor core.CommandExecutor, githubToken core.GithubTokenSource, config *core.Config, snapshot *core.CanonicalSessionSnapshot, prior *mjimport.PriorCompaction, contextBytes int, moveManifest *core.ArchiveManifest) (string, error) {
	_, handoff, err := executeJoinedCrossHarnessWork(
		ctx,
		"cross-harness provisioning",
		func(cancellation context.Context) (struct{}, error) {
			provisionExecutor := &crossHarnessProvisionExecutor[core.CommandExecutor]{
				inner:        executor,
				cancellation: cancellation,
			}
			return blockOnCrossHarnessLane(cancellation, "cross-harness provisioning", func(ctx context.Context) (struct{}, error) {
				return struct{}{}, controller.provisionSessionWithFailureDisposition(
					ctx,
					sessionID,
					provisionExecutor,
					githubToken,
					provisioningFailureDispositionPreserve,
					repositorySeedRestore{value: moveManifest},
				)
			})
		},
		"cross-harness handoff",
		func(cancellation context.Context) (string, error) {
			return blockOnCrossHarnessLane(cancellation, "cross-harness handoff", func(ctx context.Context) (string, error) {
				return utilityHandoffWhileCancellable(
					ctx,
					sessionID,
					config,
					snapshot,
					prior,
					contextBytes,
					executor,
					cancellation,
				)
			})
		},
	)
	if err != nil {
		return "", err
	}
	if executor.CancellationRequested() {
		return "", core.OperationCancelled("operation cancelled while provisioning destination")
	}
	return handoff, nil
}

// Each joined OS thread must own the Tokio reactor used by provisioning and
// handoff I/O. A plain futures executor cannot drive Tokio sockets or timers.
//
// Go: goroutines need no reactor of their own, so the work runs on the lane's
// goroutine under ctx, the lane's context, which carries the worker permit.
// Rust needs `name` only to say which runtime it could not create.
func blockOnCrossHarnessLane[T any](ctx context.Context, name string, work func(ctx context.Context) (T, error)) (T, error) {
	_ = name
	return work(ctx)
}

// A lane's outcome, sent once when its goroutine ends.
type crossHarnessLaneResult[T any] struct {
	value T
	err   error
}

// Start one lane on its own goroutine under ctx and the clone of the caller's
// worker permit (Rust: `owner.clone()` then `owner.scope_blocking`). The
// clone is taken before the goroutine starts and released when the lane ends.
// A panic in the lane is the lane's error, as a panicked thread's join is.
func spawnCrossHarnessLane[T any](ctx context.Context, owner *store.WorkerPermit, name string, work func(context.Context) (T, error)) <-chan crossHarnessLaneResult[T] {
	var lanePermit *store.WorkerPermit
	if owner != nil {
		lanePermit = owner.Clone()
	}
	results := make(chan crossHarnessLaneResult[T], 1)
	go func() {
		var result crossHarnessLaneResult[T]
		defer func() {
			if recovered := recover(); recovered != nil {
				p := async.CapturePanic(recovered)
				slog.Error("cross-harness thread panicked", "lane", name, "panic", p.Error(), "stack", p.Stack)
				result = crossHarnessLaneResult[T]{err: fmt.Errorf("%s thread panicked: %s", name, core.CommandThreadPanicMessage(recovered))}
			}
			lanePermit.Release()
			results <- result
		}()
		laneCtx := ctx
		if lanePermit != nil {
			laneCtx = lanePermit.ScopeBlocking(ctx)
		}
		result.value, result.err = work(laneCtx)
	}()
	return results
}

// Run the two independent cross-harness lanes together, cancelling and
// joining the peer as soon as either lane fails. The lane order is stable so
// diagnostics do not depend on which worker happened to finish first.
//
// ctx carries the worker permit both lanes borrow (Rust: `capture`). The
// context each lane's work receives is cancelled when the other lane fails
// (Rust: the `CancellationToken`).
func executeJoinedCrossHarnessWork[A any, B any](ctx context.Context, firstName string, first func(context.Context) (A, error), secondName string, second func(context.Context) (B, error)) (A, B, error) {
	var zeroA A
	var zeroB B
	cancellation, cancel := context.WithCancel(ctx)
	defer cancel()
	owner := store.Capture(ctx)
	firstDone := spawnCrossHarnessLane(cancellation, owner, firstName, first)
	secondDone := spawnCrossHarnessLane(cancellation, owner, secondName, second)
	var firstResult *crossHarnessLaneResult[A]
	var secondResult *crossHarnessLaneResult[B]
	for firstResult == nil || secondResult == nil {
		select {
		case result := <-firstDone:
			firstResult = &result
			if result.err != nil {
				cancel()
			}
		case result := <-secondDone:
			secondResult = &result
			if result.err != nil {
				cancel()
			}
		}
		// A receive from a lane that already reported blocks forever, so a
		// reported lane's channel is not selected again.
		if firstResult != nil {
			firstDone = nil
		}
		if secondResult != nil {
			secondDone = nil
		}
	}
	switch {
	case firstResult.err != nil && secondResult.err != nil:
		return zeroA, zeroB, fmt.Errorf("%s lane also failed: %s: %w", secondName, alternateErrorText(secondResult.err), firstResult.err)
	case firstResult.err != nil:
		return zeroA, zeroB, firstResult.err
	case secondResult.err != nil:
		return zeroA, zeroB, secondResult.err
	}
	return firstResult.value, secondResult.value, nil
}

func nativePriorWhileCancellable(ctx context.Context, sessionID string, archive *verifiedResumeArchive, executor core.CommandExecutor) (mjimport.PriorCompaction, bool, error) {
	return nativePriorSourceWhileCancellable(
		ctx,
		sessionID,
		mjimport.NativePriorSourceArchive{
			ArchivePath: archive.ArchivePath,
			Manifest:    archive.Manifest,
		},
		archive.CanonicalSession,
		executor,
	)
}

// POSIX scripts that print a source session's native transcript, taking the
// harness home as `$1` and the native session ID as `$2`. They follow no
// symlink and print nothing when the transcript is absent.
const claudeTranscriptReadScript = "if [ -d \"$1/projects\" ] && [ ! -L \"$1/projects\" ]; then for d in \"$1\"/projects/*; do [ -d \"$d\" ] && [ ! -L \"$d\" ] && [ \"${d##*/}\" != subagents ] && f=\"$d/$2.jsonl\" && [ -f \"$f\" ] && [ ! -L \"$f\" ] && exec cat -- \"$f\"; done; fi; exit 0"

const antigravityTranscriptReadScript = "d=\"$1\"; for part in antigravity-cli brain \"$2\" .system_generated logs; do d=\"$d/$part\"; [ -d \"$d\" ] && [ ! -L \"$d\" ] || exit 0; done; f=\"$d/transcript_full.jsonl\"; [ -f \"$f\" ] && [ ! -L \"$f\" ] && exec cat -- \"$f\"; exit 0"

func nativePriorFromTargetWhileCancellable(ctx context.Context, sessionID string, sourceBackend *core.TargetsTargetLocator, sourceHarnessKind core.HarnessKind, nativeSessionID *string, snapshot *core.CanonicalSessionSnapshot, executor core.CommandExecutor) (mjimport.PriorCompaction, bool, error) {
	var none mjimport.PriorCompaction
	var script string
	switch sourceHarnessKind {
	case core.HarnessKindClaude:
		script = claudeTranscriptReadScript
	case core.HarnessKindAntigravity:
		script = antigravityTranscriptReadScript
	default:
		return none, false, nil
	}
	if nativeSessionID == nil {
		return none, false, nil
	}
	id := *nativeSessionID
	if id == "" ||
		strings.Contains(id, "/") ||
		strings.Contains(id, "\\") ||
		strings.Contains(id, "..") ||
		strings.IndexFunc(id, unicode.IsControl) >= 0 {
		return none, false, nil
	}
	harnessHome := targets.TargetProfileHomeForKind(sourceBackend, sessionID, sourceHarnessKind)
	if sourceBackend.Kind == core.TargetsTargetLocatorLocalBare {
		return nativePriorSourceWhileCancellable(
			ctx,
			sessionID,
			mjimport.NativePriorSourceHome{
				HarnessKind:     sourceHarnessKind,
				HarnessHome:     harnessHome,
				NativeSessionID: id,
			},
			snapshot,
			executor,
		)
	}

	if executor.CancellationRequested() {
		return none, false, core.OperationCancelled("operation cancelled while reading native compaction")
	}
	spool, err := checkpoint.CreateFetchSpool()
	if err != nil {
		return none, false, err
	}
	defer spool.Close() //nolint:errcheck // anonymous spool, read back before close: closing it cannot lose data
	command := core.LocatorCommand(
		core.SshTrafficClassBulk,
		sourceBackend,
		[]string{"sh", "-c", script, "mj-read-native-transcript", harnessHome, id},
	).WithPurpose("read source native transcript for compaction")
	output, err := core.ExecuteCommandToFile(executor, &command, spool)
	if err != nil {
		if executor.CancellationRequested() {
			return none, false, fmt.Errorf("operation cancelled while reading native compaction: %w", err)
		}
		slog.Warn("could not read source native transcript; using canonical history",
			"session_id", sessionID, "error", alternateErrorText(err))
		return none, false, nil
	}
	if executor.CancellationRequested() {
		return none, false, core.OperationCancelled("operation cancelled while reading native compaction")
	}
	if output.Status != 0 {
		slog.Warn("could not read source native transcript; using canonical history",
			"session_id", sessionID, "status", output.Status, "stderr", strings.TrimSpace(core.LossyUTF8(output.Stderr)))
		return none, false, nil
	}
	if _, err := spool.Seek(0, io.SeekStart); err != nil {
		return none, false, fmt.Errorf("rewind the native transcript spool: %w", err)
	}
	info, err := spool.Stat()
	if err != nil {
		return none, false, fmt.Errorf("read the native transcript spool size: %w", err)
	}
	if info.Size() == 0 {
		return none, false, nil
	}
	return nativePriorSourceWhileCancellable(
		ctx,
		sessionID,
		mjimport.NativePriorSourceFile{
			HarnessKind: sourceHarnessKind,
			File:        spool,
		},
		snapshot,
		executor,
	)
}

// Cooperatively stop native parsing on cancellation and join its blocking
// task before releasing the source and lifecycle ownership.
func nativePriorSourceWhileCancellable(ctx context.Context, sessionID string, source mjimport.NativePriorSource, snapshot *core.CanonicalSessionSnapshot, executor core.CommandExecutor) (mjimport.PriorCompaction, bool, error) {
	var none mjimport.PriorCompaction
	if executor.CancellationRequested() {
		return none, false, core.OperationCancelled("operation cancelled while reading native compaction")
	}
	// Rust: `cancel.clone().drop_guard()`; the deferred cancel runs after the
	// join below, so the task never outlives this call.
	cancelled, cancel := context.WithCancel(ctx)
	defer cancel()
	type outcome struct {
		prior *mjimport.PriorCompaction
		err   error
	}
	done := make(chan outcome, 1)
	go func() {
		var result outcome
		defer func() {
			if recovered := recover(); recovered != nil {
				p := async.CapturePanic(recovered)
				slog.Error("native compaction thread panicked", "session_id", sessionID, "panic", p.Error(), "stack", p.Stack)
				result = outcome{err: fmt.Errorf("native compaction thread panicked: %s", core.CommandThreadPanicMessage(recovered))}
			}
			done <- result
		}()
		result.prior, result.err = mjimport.NativePrior(cancelled, sessionID, source, snapshot)
	}()
	unpack := func(result outcome) (mjimport.PriorCompaction, bool, error) {
		if result.err != nil {
			return none, false, result.err
		}
		if result.prior == nil {
			return none, false, nil
		}
		return *result.prior, true, nil
	}
	ticker := time.NewTicker(sessionruntime.CancellationPollInterval)
	defer ticker.Stop()
	for {
		select {
		case result := <-done:
			return unpack(result)
		case <-ticker.C:
			if executor.CancellationRequested() {
				cancel()
				result := <-done
				if result.err != nil {
					return none, false, fmt.Errorf("operation cancelled while reading native compaction: %w", result.err)
				}
				return none, false, core.OperationCancelled("operation cancelled while reading native compaction")
			}
		}
	}
}

// Discover a utility model and compact the cross-harness handoff while still
// watching for cancellation. Discovery and compaction can both make several
// network requests, so a cancelled resume must not wait them out.
//
// Go cannot drop a running task: the cancelled compaction is stopped through
// its context and joined, and it returns as soon as its requests notice.
func utilityHandoffWhileCancellable(ctx context.Context, sessionID string, config *core.Config, snapshot *core.CanonicalSessionSnapshot, prior *mjimport.PriorCompaction, contextBytes int, executor core.CommandExecutor, cancellation context.Context) (string, error) {
	phase := newResumePhaseTimer(sessionID, "cross-harness handoff")
	defer phase.Drop()
	cancelledError := core.OperationCancelled("operation cancelled while compacting the cross-harness handoff")
	cancelled := func() bool { return cancellation.Err() != nil || executor.CancellationRequested() }
	if cancelled() {
		return "", cancelledError
	}
	compacting := core.NewProvisionStageGuard(executor, core.ProvisionStage{Kind: core.ProvisionStageCompacting})
	defer compacting.End()
	operationCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	type outcome struct {
		context string
		err     error
	}
	done := make(chan outcome, 1)
	go func() {
		var result outcome
		defer func() {
			if recovered := recover(); recovered != nil {
				p := async.CapturePanic(recovered)
				slog.Error("handoff compaction thread panicked", "session_id", sessionID, "panic", p.Error(), "stack", p.Stack)
				result = outcome{err: fmt.Errorf("handoff compaction thread panicked: %s", core.CommandThreadPanicMessage(recovered))}
			}
			done <- result
		}()
		result.context, result.err = mjimport.BuildHandoffContextWithPrior(operationCtx, sessionID, config, snapshot, contextBytes, prior)
	}()
	ticker := time.NewTicker(sessionruntime.CancellationPollInterval)
	defer ticker.Stop()
	for {
		select {
		case result := <-done:
			// Both the result and cancellation can be ready at once.
			if cancelled() {
				return "", cancelledError
			}
			return result.context, result.err
		case <-cancellation.Done():
			cancel()
			<-done
			return "", cancelledError
		case <-ticker.C:
			if executor.CancellationRequested() {
				cancel()
				<-done
				return "", cancelledError
			}
		}
	}
}

// Resolve a Move source or destination `.mj/keep/<session-id>` directory using
// the same Git top-level interpretation worker startup uses for `MJ_KEEP_DIR`,
// so sessions started inside a repository subdirectory or nested repository
// transfer the exact scratch directory their worker created.
func (c *Controller) moveSourceKeepDir(source *core.SessionRecord, backend *core.TargetsTargetLocator, executor core.CommandExecutor) (string, error) {
	checkout, err := c.State.Checkout(source.ID)
	if err != nil {
		return "", err
	}
	var cwd string
	if path, ok := checkout.ProjectDirectory(); ok {
		cwd = path
	} else if worktree := checkout.ManagedWorktree(); worktree != nil {
		cwd = worktree.WorktreeRoot
	} else {
		workspace := targets.WorkspaceRoot(backend, source.ContainerWorkspace, source.ID)
		cwd = workspace
		if bundle := source.ProjectBundle(&c.Config); bundle != nil {
			if primary := bundle.Primary(); primary != nil {
				cwd = core.Join(workspace, primary.Destination)
			}
		}
	}
	// Rust runs this off the async worker; a goroutine waiting on a child
	// process holds no scheduler thread.
	return resolveMoveKeepDir(executor, backend, source.ID, cwd)
}

func resolveMoveKeepDir(executor core.CommandExecutor, backend *core.TargetsTargetLocator, sessionID string, cwd string) (string, error) {
	// The reply is read for Git's "not a git repository", which Git
	// translates, so Git must answer in English wherever it runs: a plain
	// directory on a host with another locale was otherwise an error. A
	// local command takes the variable directly; a container or an SSH
	// target runs it through `env`, as the archive checkout check does.
	local := backend.Kind == core.TargetsTargetLocatorLocalBare
	// Each path is asked for alone: Git prints it as it is, followed by a
	// line break, and a name may hold line breaks too (#3297).
	revParse := func(option string) (core.CommandOutput, error) {
		var args []string
		if !local {
			args = append(args, "env", "LC_ALL=C")
		}
		args = append(args, "git", "-C", cwd, "rev-parse", option)
		command, err := core.CommandOnLocator(
			core.SshTrafficClassControl,
			backend,
			sessionID,
			args,
			"resolve checkout top level for session keep directory",
		)
		if err != nil {
			return core.CommandOutput{}, err
		}
		if local {
			if command.Env == nil {
				command.Env = map[string]string{}
			}
			command.Env["LC_ALL"] = "C"
		}
		return executor.Execute(&command)
	}
	output, err := revParse("--show-toplevel")
	if err != nil {
		return "", err
	}
	status := output.Status
	topLevel, found, err := core.InterpretCheckoutTopLevel(cwd, status, output.Stdout, output.Stderr, core.ReadGitRepositoryAbsence(status, output.Stderr))
	if err != nil {
		return "", err
	}
	if found {
		// Git spells the top level with symlinks resolved (`/var` is
		// `/private/var` on macOS) and absolute where a session records it
		// relative to the target user's home, while a Move's preview and
		// capture find the keep directory under the session's recorded
		// checkout. A cwd that is itself the top level is used as given.
		prefix, err := revParse("--show-prefix")
		if err != nil {
			return "", err
		}
		if prefix.Status != 0 {
			return "", fmt.Errorf("resolve checkout prefix %s: %s", cwd, strings.TrimSpace(core.LossyUTF8(prefix.Stderr)))
		}
		if core.GitOutputLine(string(prefix.Stdout)) == "" {
			topLevel = cwd
		}
	}
	return checkpoint.SessionKeepDir(topLevel, sessionID)
}
