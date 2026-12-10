//go:build unix

package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/workerbin"
)

func waitWorkspaceProcess(t *testing.T, marker string) int {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		if data, err := os.ReadFile(marker); err == nil {
			pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
			if err != nil {
				t.Fatal(err)
			}
			return pid
		}
		select {
		case <-deadline:
			t.Fatal("subprocess never started")
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func assertWorkspaceProcessReaped(t *testing.T, pid int) {
	t.Helper()
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("subprocess %d still exists: %v", pid, err)
	}
}

func TestWorkspaceUploadLossAbortsAndReapsTransfer(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "ready")
	destination := filepath.Join(dir, "destination")
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(context.Canceled)
	var cancelled atomic.Bool
	reader, writer := io.Pipe()
	abort := func() { _ = reader.Close(); _ = writer.Close() }
	defer abort()
	command := core.NewCommandSpec("sh", []string{"-c", `echo $$ > "$1"; sleep 300; echo published > "$2"`, "sh", marker, destination})
	transfer := core.SpawnBlockingIn(context.Background(), func() async.Result[workspaceTransfer] {
		output, err := core.NewCancellableProcessExecutor(&cancelled).WithCancellation(ctx).ExecuteWithAbortableStdin(&command, reader, abort)
		return async.Result[workspaceTransfer]{Value: workspaceTransfer{output: output}, Err: err}
	})
	pid := waitWorkspaceProcess(t, marker)
	done := make(chan error, 1)
	go func() {
		_, err := awaitWorkspaceTransfer(transfer, ctx, func() bool { return errors.Is(context.Cause(ctx), controller.ErrWorkspaceLeaseLost) }, func(context.Context) error { return nil }, &cancelled, abort)
		done <- err
	}()
	cancel(controller.ErrWorkspaceLeaseLost)
	select {
	case err := <-done:
		if !errors.Is(err, controller.ErrWorkspaceLeaseLost) {
			t.Fatalf("wrong error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("upload did not stop")
	}
	assertWorkspaceProcessReaped(t, pid)
	if _, err := os.Stat(destination); !os.IsNotExist(err) {
		t.Fatalf("destination was published: %v", err)
	}
}

func TestWorkspaceRepairLossStopsCurrentAndLaterCommands(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "ready")
	later := filepath.Join(dir, "later")
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(context.Canceled)
	executor := core.NewCancellableProcessExecutor(new(atomic.Bool)).WithCancellation(ctx)
	command := core.NewCommandSpec("sh", []string{"-c", `echo $$ > "$1"; exec sleep 300`, "sh", marker})
	next := core.NewCommandSpec("sh", []string{"-c", `echo started > "$1"`, "sh", later})
	done := make(chan error, 1)
	go func() {
		_, err := executor.Execute(&command)
		if err == nil {
			done <- fmt.Errorf("blocked command succeeded")
			return
		}
		_, err = executor.Execute(&next)
		if err == nil {
			done <- fmt.Errorf("later command succeeded")
			return
		}
		done <- nil
	}()
	pid := waitWorkspaceProcess(t, marker)
	cancel(controller.ErrWorkspaceLeaseLost)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("repair did not stop")
	}
	assertWorkspaceProcessReaped(t, pid)
	if _, err := os.Stat(later); !os.IsNotExist(err) {
		t.Fatalf("later command ran: %v", err)
	}
}

func TestWorkspaceFramedUploadDisconnectCleansBeforeExit(t *testing.T) {
	const childRoot = "MJ_TEST_FRAMED_WRITER_ROOT"
	if root := os.Getenv(childRoot); root != "" {
		os.Args = []string{"hel", "worker", "write-file", "--root", root, "--path", "destination", "--framed"}
		status := workerbin.Main()
		if status == 0 {
			t.Fatal("truncated frame succeeded")
		}
		if err := os.WriteFile(filepath.Join(root, "exited"), []byte(fmt.Sprintf("exit=%d", status)), 0600); err != nil {
			t.Fatal(err)
		}
		return
	}
	root := t.TempDir()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command := core.NewCommandSpec(executable, []string{"-test.run=^TestWorkspaceFramedUploadDisconnectCleansBeforeExit$"}).WithKeepStdinOpen()
	command.Env = map[string]string{childRoot: root}
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(context.Canceled)
	reader, writer := io.Pipe()
	abort := func() { _ = reader.Close(); _ = writer.Close() }
	defer abort()
	var cancelled atomic.Bool
	transfer := core.SpawnBlockingIn(context.Background(), func() async.Result[workspaceTransfer] {
		output, err := core.NewCancellableProcessExecutor(&cancelled).WithCancellation(ctx).ExecuteWithAbortableStdin(&command, core.NewFramedUploadEncoder(reader), abort)
		return async.Result[workspaceTransfer]{Value: workspaceTransfer{output: output}, Err: err}
	})
	written := make(chan error, 1)
	go func() { _, err := writer.Write(bytes.Repeat([]byte("x"), 128*1024)); written <- err }()
	select {
	case err := <-written:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("body did not reach helper")
	}
	done := make(chan error, 1)
	go func() {
		_, err := awaitWorkspaceTransfer(transfer, ctx, func() bool { return errors.Is(context.Cause(ctx), controller.ErrWorkspaceLeaseLost) }, func(context.Context) error { return nil }, &cancelled, abort)
		done <- err
	}()
	cancel(controller.ErrWorkspaceLeaseLost)
	select {
	case err := <-done:
		if !errors.Is(err, controller.ErrWorkspaceLeaseLost) {
			t.Fatalf("wrong error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("helper did not exit after stdin closed")
	}
	marker, err := os.ReadFile(filepath.Join(root, "exited"))
	if err != nil || !strings.Contains(string(marker), "exit=1") {
		t.Fatalf("helper did not cleanly observe EOF: %s %v", marker, err)
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 1 || entries[0].Name() != "exited" {
		t.Fatalf("destination or temp remains: %v %v", entries, err)
	}
}

func TestWorkspaceFramedUploadReadErrorCleansBeforeExit(t *testing.T) {
	root := t.TempDir()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command := core.NewCommandSpec(executable, []string{"-test.run=^TestWorkspaceFramedUploadDisconnectCleansBeforeExit$"}).WithKeepStdinOpen()
	command.Env = map[string]string{"MJ_TEST_FRAMED_WRITER_ROOT": root}
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	done := make(chan error, 1)
	go func() {
		_, err := core.NewCancellableProcessExecutor(new(atomic.Bool)).ExecuteWithAbortableStdin(&command, core.NewFramedUploadEncoder(reader), func() { _ = reader.Close(); _ = writer.Close() })
		done <- err
	}()
	if _, err := writer.Write(bytes.Repeat([]byte("x"), 128*1024)); err != nil {
		t.Fatal(err)
	}
	_ = writer.CloseWithError(errors.New("broken upload body"))
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "broken upload body") {
			t.Fatalf("wrong body error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("helper did not exit after input failed")
	}
	marker, err := os.ReadFile(filepath.Join(root, "exited"))
	if err != nil || !strings.Contains(string(marker), "exit=1") {
		t.Fatalf("helper did not observe EOF: %s %v", marker, err)
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 1 || entries[0].Name() != "exited" {
		t.Fatalf("destination or temp remains: %v %v", entries, err)
	}
}

func TestWorkspaceUploadStalledVerificationAbortsAndReapsTransfer(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "ready")
	ctx := context.Background()
	var cancelled atomic.Bool
	reader, writer := io.Pipe()
	abort := func() { _ = reader.Close(); _ = writer.Close() }
	defer abort()
	command := core.NewCommandSpec("sh", []string{"-c", `echo $$ > "$1"; exec sleep 300`, "sh", marker})
	transfer := core.SpawnBlockingIn(ctx, func() async.Result[workspaceTransfer] {
		output, err := core.NewCancellableProcessExecutor(&cancelled).ExecuteWithAbortableStdin(&command, reader, abort)
		return async.Result[workspaceTransfer]{Value: workspaceTransfer{output: output}, Err: err}
	})
	pid := waitWorkspaceProcess(t, marker)
	verify := func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }
	_, err := awaitWorkspaceTransfer(transfer, ctx, func() bool { return false }, verify, &cancelled, abort)
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "barrier timed out") {
		t.Fatalf("verification: %v", err)
	}
	assertWorkspaceProcessReaped(t, pid)
}

func TestWorkspaceFramedUploadStalledWriterIsKilledAndReaped(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ready")
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(context.Canceled)
	var cancelled atomic.Bool
	reader, writer := io.Pipe()
	abort := func() { _ = reader.Close(); _ = writer.Close() }
	defer abort()
	command := core.NewCommandSpec("sh", []string{"-c", `echo $$ > "$1"; exec sleep 300`, "sh", marker}).WithKeepStdinOpen()
	transfer := core.SpawnBlockingIn(ctx, func() async.Result[workspaceTransfer] {
		output, err := core.NewCancellableProcessExecutor(&cancelled).WithCancellation(ctx).ExecuteWithAbortableStdin(&command, core.NewFramedUploadEncoder(reader), abort)
		return async.Result[workspaceTransfer]{Value: workspaceTransfer{output: output}, Err: err}
	})
	pid := waitWorkspaceProcess(t, marker)
	cancel(controller.ErrWorkspaceLeaseLost)
	started := time.Now()
	_, err := awaitWorkspaceTransfer(transfer, ctx, func() bool { return true }, func(context.Context) error { return nil }, &cancelled, abort)
	if !errors.Is(err, controller.ErrWorkspaceLeaseLost) {
		t.Fatalf("cancel: %v", err)
	}
	if elapsed := time.Since(started); elapsed > 10*time.Second {
		t.Fatalf("writer took %v to stop", elapsed)
	}
	assertWorkspaceProcessReaped(t, pid)
}

func TestWorkspaceReplacementUploadCancellationStopsPreparation(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ready")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var cancelled atomic.Bool
	done := make(chan error, 1)
	go func() {
		done <- withWorkspaceReplacement(ctx, &cancelled, func(ctx context.Context, executor *workspaceReplacementExecutor) error {
			if err := executor.BeginResumableWork(); err != nil {
				return err
			}
			command := core.NewCommandSpec("sh", []string{"-c", `echo $$ > "$1"; exec sleep 300`, "sh", marker})
			_, err := executor.Execute(&command)
			return err
		})
	}()
	pid := waitWorkspaceProcess(t, marker)
	cancelled.Store(true)
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("cancelled preparation succeeded")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("preparation did not stop")
	}
	assertWorkspaceProcessReaped(t, pid)
}

func TestWorkspaceReplacementPreparationYieldsHandoffAdmission(t *testing.T) {
	gate := core.UpgradeGate()
	defer gate.ExpireDrainForTest()
	var cancelled atomic.Bool
	started := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- withWorkspaceReplacement(context.Background(), &cancelled, func(ctx context.Context, executor *workspaceReplacementExecutor) error {
			if err := executor.BeginResumableWork(); err != nil {
				return err
			}
			close(started)
			<-ctx.Done()
			return executor.EndResumableWork("workspace replacement swap")
		})
	}()
	<-started
	for _, label := range gate.ActiveLabels() {
		if label == "workspace replacement swap" || label == "resolve suspend blockers" {
			t.Fatalf("preparation holds admission %q", label)
		}
	}
	gate.BeginDraining()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("handoff did not cancel preparation: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("handoff did not cancel preparation")
	}
}

func TestWorkspaceReplacementSwapAdmissionEndsForReadiness(t *testing.T) {
	var cancelled atomic.Bool
	err := withWorkspaceReplacement(context.Background(), &cancelled, func(ctx context.Context, executor *workspaceReplacementExecutor) error {
		if err := executor.BeginResumableWork(); err != nil {
			return err
		}
		if err := executor.EndResumableWork("workspace replacement swap test"); err != nil {
			return err
		}
		if !slices.Contains(core.UpgradeGate().ActiveLabels(), "workspace replacement swap test") {
			return errors.New("swap admission missing")
		}
		if err := executor.BeginResumableWork(); err != nil {
			return err
		}
		if slices.Contains(core.UpgradeGate().ActiveLabels(), "workspace replacement swap test") {
			return errors.New("readiness retained swap admission")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestWorkspaceReplacementCommittedSwapOutlivesUploadCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var cancelled atomic.Bool
	err := withWorkspaceReplacement(ctx, &cancelled, func(ctx context.Context, executor *workspaceReplacementExecutor) error {
		if err := executor.BeginResumableWork(); err != nil {
			return err
		}
		if err := executor.EndResumableWork("workspace committed swap test"); err != nil {
			return err
		}
		swapCtx := executor.CommittedWorkerSwapContext(ctx)
		cancelled.Store(true)
		cancel()
		if swapCtx.Err() != nil || executor.CancellationRequested() {
			return errors.New("upload cancelled committed swap")
		}
		command := core.NewCommandSpec("sh", []string{"-c", "exit 0"})
		if _, err := executor.Execute(&command); err != nil {
			return fmt.Errorf("swap process was cancelled: %w", err)
		}
		if err := executor.BeginResumableWork(); !errors.Is(err, context.Canceled) {
			return fmt.Errorf("readiness did not stop on upload cancellation: %v", err)
		}
		if slices.Contains(core.UpgradeGate().ActiveLabels(), "workspace committed swap test") {
			return errors.New("readiness retained admission")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

type testWorkspaceLease struct{ released, dropped bool }

func (l *testWorkspaceLease) Release(context.Context) error { l.released = true; return nil }
func (l *testWorkspaceLease) Drop()                         { l.dropped = true }

type testWorkspaceFence struct {
	clear bool
	err   error
}

func (e testWorkspaceFence) EndAndCheckFence() (bool, error) { return e.clear, e.err }

func TestWorkspaceLeaseTeardownDropsContendedBorrowerAndReleasesClearLease(t *testing.T) {
	ctx := context.Background()
	held, clear, failed := &testWorkspaceLease{}, &testWorkspaceLease{}, &testWorkspaceLease{}
	if err := releaseWorkspaceLease(ctx, held, testWorkspaceFence{clear: false}); err == nil {
		t.Fatal("contended fence returned success")
	}
	if err := releaseWorkspaceLease(ctx, clear, testWorkspaceFence{clear: true}); err != nil {
		t.Fatal(err)
	}
	if err := releaseWorkspaceLease(ctx, failed, testWorkspaceFence{err: errors.New("probe failed")}); err == nil {
		t.Fatal("failed probe returned success")
	}
	if !held.dropped || held.released || !clear.released || clear.dropped || !failed.dropped || failed.released {
		t.Fatalf("held=%+v clear=%+v failed=%+v", held, clear, failed)
	}
}

func TestWorkspaceRepairDeadlineStartsAfterFenceAcquisition(t *testing.T) {
	const bound = 2 * time.Second
	var afterAcquire time.Time
	ctx, cancel, err := workspaceRepairContext(context.Background(), bound, func(acquisition context.Context) (context.Context, error) {
		select {
		case <-time.After(200 * time.Millisecond):
		case <-acquisition.Done():
			return nil, acquisition.Err()
		}
		afterAcquire = time.Now()
		return context.Background(), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	deadline, ok := ctx.Deadline()
	if !ok || deadline.Sub(afterAcquire) < bound-50*time.Millisecond {
		t.Fatalf("repair deadline after acquisition = %v", deadline.Sub(afterAcquire))
	}
}
