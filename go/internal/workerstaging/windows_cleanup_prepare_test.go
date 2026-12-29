package workerstaging

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

type slowArchiveReader struct {
	entered chan struct{}
	resume  chan struct{}
	closed  atomic.Bool
}

func (r *slowArchiveReader) Read(p []byte) (int, error) {
	close(r.entered)
	<-r.resume
	return copy(p, make([]byte, len(p))), nil
}

func (r *slowArchiveReader) Close() error { r.closed.Store(true); return nil }

func TestWindowsArchiveCancellationClosesSpool(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	source := filepath.Join(dir, "worker")
	if err := os.WriteFile(source, make([]byte, 128*1024), 0600); err != nil {
		t.Fatal(err)
	}
	reader := &slowArchiveReader{entered: make(chan struct{}), resume: make(chan struct{})}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		file, err := windowsFilesArchiveUsing(ctx, []windowsArchiveFile{{source: source, name: "worker"}}, true, func(string) (io.ReadCloser, error) { return reader, nil })
		if file != nil {
			_ = file.Close()
		}
		done <- err
	}()
	select {
	case <-reader.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("archive copy did not begin")
	}
	cancel()
	close(reader.resume)
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("archive cancellation: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("archive did not stop")
	}
	if !reader.closed.Load() {
		t.Fatal("archive reader remained open")
	}
	entries, err := os.ReadDir(core.CurrentDataLayout().StagingDir())
	if err != nil || len(entries) != 0 {
		t.Fatalf("spool files left behind: %v, %v", entries, err)
	}
}

func TestCancelledPublishedWorkerFinishesDirectorySync(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no directory sync")
	}
	dir := t.TempDir()
	file, err := os.CreateTemp(dir, ".tmp")
	if err != nil {
		t.Fatal(err)
	}
	data := []byte(core.WorkerBuildStamp())
	if _, err := file.Write(data); err != nil {
		t.Fatal(err)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(data))
	name := file.Name()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	synced := false
	_, err = publishCachedWorker(ctx, file, dir, digest, func(path string) error {
		if _, err := os.Stat(filepath.Join(path, "hel")); err != nil {
			t.Errorf("link not published: %v", err)
		}
		cancel()
		synced = true
		return syncDirectory(path)
	})
	if !synced || !errors.Is(err, context.Canceled) {
		t.Fatalf("sync=%v cancellation=%v", synced, err)
	}
	if _, err := os.Stat(filepath.Join(dir, digest, "hel")); err != nil {
		t.Fatalf("published entry removed: %v", err)
	}
	if _, err := os.Stat(name); !os.IsNotExist(err) {
		t.Fatalf("temporary file remains: %v", err)
	}
}

func TestWindowsPublishedWorkerSurvivesUploadCleanupFailure(t *testing.T) {
	const isolated = "MJ_TEST_WINDOWS_UPLOAD_CANCEL_LOG"
	if os.Getenv(isolated) == "" {
		targets.NewIsolatedTest(targets.TestName("worker::tests", t.Name())).Env(isolated, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	for _, tc := range []struct {
		name      string
		err       error
		cancelled bool
		warn      bool
	}{
		{"deadline", context.DeadlineExceeded, true, false},
		{"cancel", core.ErrOperationCancelled, true, false},
		{"deadline error", context.DeadlineExceeded, false, false},
		{"cancel error", context.Canceled, false, false},
		{"error", errors.New("cleanup failed"), false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
			defer slog.SetDefault(previous)
			source := filepath.Join(t.TempDir(), "hel.exe")
			if err := os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600); err != nil {
				t.Fatal(err)
			}
			digest, err := core.WorkerExecutableDigest(source)
			if err != nil {
				t.Fatal(err)
			}
			var cancelled atomic.Bool
			published, cleaned := false, false
			executor := &workerTestExecutor{
				cancelled: cancelled.Load,
				execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
					switch command.Purpose {
					case "verify shared Mjolnir worker":
						return core.CommandOutput{Status: 1, Stdout: []byte("hel-run-missing\r\n")}, nil
					case "publish and link Mjolnir worker":
						published = true
					case "remove completed worker upload":
						if !published {
							t.Fatal("cleanup before publication")
						}
						cleaned = true
						cancelled.Store(tc.cancelled)
						return core.CommandOutput{}, tc.err
					}
					return core.CommandOutput{}, nil
				},
				executeWithStdin: func(_ *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
					_, err := io.Copy(io.Discard, input)
					return core.CommandOutput{}, err
				},
			}
			locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "test", Os: core.SshHostOsWindows}}
			path, err := EnsureWindowsWorkerPublished(executor, locator, source)
			want := windowsJoin(windowsJoin(WindowsWorkerStoreRoot(), digest), "hel.exe")
			if err != nil || path != want || !published || !cleaned {
				t.Fatalf("publication: path=%q want=%q published=%v cleaned=%v err=%v", path, want, published, cleaned, err)
			}
			if got := strings.Contains(logs.String(), "level=WARN"); got != tc.warn {
				t.Fatalf("warning=%v want=%v: %s", got, tc.warn, logs.String())
			}
			if !tc.warn && !strings.Contains(logs.String(), "level=DEBUG") {
				t.Fatalf("expected debug log: %s", logs.String())
			}
		})
	}
}

func TestWindowsCleanupPreparationCancelsColdDownload(t *testing.T) {
	const isolated = "MJ_TEST_CANCEL_COLD_CLEANUP_DOWNLOAD"
	if os.Getenv(isolated) == "" {
		targets.NewIsolatedTest(targets.TestName("worker::tests", t.Name())).Env(isolated, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	entered, disconnected := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		close(entered)
		<-request.Context().Done()
		close(disconnected)
	}))
	defer server.Close()
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(core.WorkerBuildStamp())))
	key := WorkerBinarySourceKey{Arch: "x86_64", Requirement: WorkerBinaryRequirementWindows}
	PinnedWorkerBinarySources.Set(&WorkerBinarySourceSnapshot{Entries: map[WorkerBinarySourceKey]WorkerBinarySourceResult{key: {Availability: WorkerBinaryAvailabilityRemote{URL: server.URL, SHA256: digest, Triple: "x86_64-pc-windows-msvc"}}}})
	executor := &workerTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		if command.Purpose == "detect target platform" {
			return core.CommandOutput{Stdout: []byte("AMD64\n")}, nil
		}
		return core.CommandOutput{Status: 1, Stdout: []byte("hel-run-missing\r\n")}, nil
	}}
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "test", Os: core.SshHostOsWindows}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- PrepareWindowsCleanupWorker(ctx, executor, locator) }()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("download did not start")
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("cancelled preparation succeeded")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("preparation did not stop")
	}
	select {
	case <-disconnected:
	case <-time.After(5 * time.Second):
		t.Fatal("download connection remained open")
	}
}

func TestWindowsCleanupPreparationCancelsPinnedCacheLockWait(t *testing.T) {
	const isolated = "MJ_TEST_CANCEL_PINNED_CACHE_LOCK_WAIT"
	if os.Getenv(isolated) == "" {
		targets.NewIsolatedTest(targets.TestName("worker::tests", t.Name())).Env(isolated, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	hold, err := pinnedCacheUseExclusive(core.CurrentDataLayout().PinnedWorkersDir())
	if err != nil || hold == nil {
		t.Fatalf("exclusive cache lock: %v", err)
	}
	defer hold.drop()
	var downloads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { downloads.Add(1) }))
	defer server.Close()
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(core.WorkerBuildStamp())))
	key := WorkerBinarySourceKey{Arch: "x86_64", Requirement: WorkerBinaryRequirementWindows}
	PinnedWorkerBinarySources.Set(&WorkerBinarySourceSnapshot{Entries: map[WorkerBinarySourceKey]WorkerBinarySourceResult{key: {Availability: WorkerBinaryAvailabilityRemote{URL: server.URL, SHA256: digest, Triple: "x86_64-pc-windows-msvc"}}}})
	verified := make(chan struct{})
	executor := &workerTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		if command.Purpose == "detect target platform" {
			return core.CommandOutput{Stdout: []byte("AMD64\n")}, nil
		}
		close(verified)
		return core.CommandOutput{Status: 1, Stdout: []byte("hel-run-missing\r\n")}, nil
	}}
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "test", Os: core.SshHostOsWindows}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- PrepareWindowsCleanupWorker(ctx, executor, locator) }()
	select {
	case <-verified:
	case <-time.After(10 * time.Second):
		t.Fatal("host verification did not run")
	}
	select {
	case err := <-done:
		t.Fatalf("preparation did not wait for lock: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancellation: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled cache lock wait did not stop")
	}
	if downloads.Load() != 0 {
		t.Fatal("download started while the cache was exclusively locked")
	}
}

type downloadCancellationExecutor struct {
	*workerTestExecutor
	cancelled atomic.Bool
}

func (e *downloadCancellationExecutor) CancellationRequested() bool { return e.cancelled.Load() }

func (e *downloadCancellationExecutor) CancellationRequestedWithoutDeadline() bool {
	return e.CancellationRequested()
}

func TestWorkerBinaryForCancelsColdDownload(t *testing.T) {
	const isolated = "MJ_TEST_CANCEL_WORKER_SOURCE_DOWNLOAD"
	if os.Getenv(isolated) == "" {
		targets.NewIsolatedTest(targets.TestName("worker::tests", t.Name())).Env(isolated, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	entered, disconnected := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		close(entered)
		<-request.Context().Done()
		close(disconnected)
	}))
	defer server.Close()
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(core.WorkerBuildStamp())))
	key := WorkerBinarySourceKey{Arch: "x86_64", Requirement: WorkerBinaryRequirementWindows}
	PinnedWorkerBinarySources.Set(&WorkerBinarySourceSnapshot{Entries: map[WorkerBinarySourceKey]WorkerBinarySourceResult{key: {Availability: WorkerBinaryAvailabilityRemote{URL: server.URL, SHA256: digest, Triple: "x86_64-pc-windows-msvc"}}}})
	executor := &downloadCancellationExecutor{workerTestExecutor: &workerTestExecutor{execute: func(*core.CommandSpec) (core.CommandOutput, error) {
		return core.CommandOutput{Stdout: []byte("AMD64\n")}, nil
	}}}
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "test", Os: core.SshHostOsWindows}}
	done := make(chan error, 1)
	go func() { _, err := WorkerBinaryFor(locator, executor); done <- err }()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("download did not start")
	}
	executor.cancelled.Store(true)
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("cancelled download succeeded")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("download did not stop")
	}
	select {
	case <-disconnected:
	case <-time.After(5 * time.Second):
		t.Fatal("download connection remained open")
	}
}

func TestWindowsCleanupPreparationUsesStartupPin(t *testing.T) {
	const isolated = "MJ_TEST_WINDOWS_CLEANUP_STARTUP_PIN"
	if os.Getenv(isolated) == "" {
		targets.NewIsolatedTest(targets.TestName("worker::tests", t.Name())).Env(isolated, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	data := []byte(core.WorkerBuildStamp())
	digest := fmt.Sprintf("%x", sha256.Sum256(data))
	var downloads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		downloads.Add(1)
		_, _ = w.Write(data)
	}))
	defer server.Close()
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "test", Os: core.SshHostOsWindows}}
	key := WorkerBinarySourceKey{Arch: "x86_64", Requirement: WorkerBinaryRequirementWindows}
	published := 0
	present := true
	executor := &workerTestExecutor{
		execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
			switch command.Purpose {
			case "detect target platform":
				return core.CommandOutput{Stdout: []byte("AMD64\n")}, nil
			case "verify shared Mjolnir worker":
				if present {
					return core.CommandOutput{Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}, nil
				}
				return core.CommandOutput{Status: 1, Stdout: []byte("hel-run-missing\r\n")}, nil
			case "publish and link Mjolnir worker":
				published++
			}
			return core.CommandOutput{}, nil
		},
		executeWithStdin: func(_ *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
			_, err := io.Copy(io.Discard, input)
			return core.CommandOutput{}, err
		},
	}
	PinnedWorkerBinarySources.Set(&WorkerBinarySourceSnapshot{Entries: map[WorkerBinarySourceKey]WorkerBinarySourceResult{key: {Availability: WorkerBinaryAvailabilityRemote{URL: server.URL, SHA256: digest, Triple: "x86_64-pc-windows-msvc"}}}})
	if err := PrepareWindowsCleanupWorker(context.Background(), executor, locator); err != nil || downloads.Load() != 0 || published != 0 {
		t.Fatalf("present: err=%v downloads=%d publications=%d", err, downloads.Load(), published)
	}
	present = false
	if err := PrepareWindowsCleanupWorker(context.Background(), executor, locator); err != nil {
		t.Fatal(err)
	}
	if downloads.Load() != 1 || published != 1 {
		t.Fatalf("downloads=%d publications=%d", downloads.Load(), published)
	}

}

func TestWindowsCleanupPreparationRepairsMissingPin(t *testing.T) {
	checkWindowsPin(t, false)
}
func TestWindowsCleanupRetainsStartupPin(t *testing.T) {
	checkWindowsPin(t, true)
}
func checkWindowsPin(t *testing.T, startup bool) {
	t.Helper()
	const isolated = "MJ_TEST_WINDOWS_CLEANUP_MISSING_PIN"
	if os.Getenv(isolated) == "" {
		targets.NewIsolatedTest(targets.TestName("worker::tests", t.Name())).Env(isolated, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	data := []byte(core.WorkerBuildStamp())
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "test", Os: core.SshHostOsWindows}}
	key := WorkerBinarySourceKey{Arch: "x86_64", Requirement: WorkerBinaryRequirementWindows}
	want := fmt.Sprintf("%x", sha256.Sum256(data))
	executor := &workerTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		if command.Purpose == "detect target platform" {
			return core.CommandOutput{Stdout: []byte("AMD64\n")}, nil
		}
		args := strings.Join(command.Args, " ")
		if command.Purpose == "inspect worker launch state" {
			return core.CommandOutput{Status: 1, Stdout: []byte(core.WindowsHomeEntered + "\r\n")}, nil
		}
		if strings.Contains(args, "read-launch") {
			return core.CommandOutput{Status: 2, Stderr: []byte("unrecognized subcommand")}, nil
		}
		if strings.Contains(args, "windows-probe") && strings.Contains(args, want) {
			return core.CommandOutput{Stdout: []byte(`{"holder":"missing","pids":[]}`), Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}, nil
		}
		if command.Purpose == "verify shared Mjolnir worker" && strings.Contains(strings.Join(command.Args, " "), want) {
			return core.CommandOutput{Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}, nil
		}
		t.Fatalf("unexpected target command %s", command.Purpose)
		return core.CommandOutput{}, nil
	}}
	late := filepath.Join(t.TempDir(), "late.exe")
	if err := os.WriteFile(late, data, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MJ_WORKER_BINARY", late)
	if startup {
		snapshot := WorkerBinarySourceSnapshotCapture(core.CurrentDataLayout().PinnedWorkersDir(), func(arch string, r WorkerBinaryRequirement) (WorkerBinaryAvailability, error) {
			if arch == key.Arch && r == key.Requirement {
				return WorkerBinaryAvailabilityLocal{Path: late}, nil
			}
			return nil, errors.New("unused")
		})
		PinnedWorkerBinarySources.Set(snapshot)
	} else {
		PinnedWorkerBinarySources.Set(&WorkerBinarySourceSnapshot{cacheRoot: core.CurrentDataLayout().PinnedWorkersDir(), Entries: map[WorkerBinarySourceKey]WorkerBinarySourceResult{key: {Error: "no worker at daemon startup"}}})
		if _, err := resolveWorkerSource(t.Context(), key.Arch, key.Requirement, false); err != nil {
			t.Fatal(err)
		}
		if _, err := NewPinnedWindowsStoreRunnerReadOnly(executor, locator); !errors.Is(err, ErrWindowsWorkerNeedsPreparation) {
			t.Fatalf("before preparation: %v", err)
		}
		if err := PrepareWindowsCleanupWorker(t.Context(), executor, locator); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(late, append(data, 'B'), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ProbeWorker(executor, locator, "session", "worker"); err != nil {
		t.Fatal(err)
	}
	runner, err := NewPinnedWindowsStoreRunnerReadOnly(executor, locator)
	if err != nil || !strings.Contains(runner.executable, want) {
		t.Fatalf("runner=%v err=%v", runner, err)
	}
	source, err := WindowsRecoveryWorkerSource(locator, executor)
	if err != nil || source.Digest != want {
		t.Fatalf("source=%v err=%v", source, err)
	}
	build, err := WorkerBinaryForArch(key.Arch, key.Requirement)
	if err != nil || build.(WorkerBinaryAvailabilityLocal).Path != source.Path || !strings.Contains(source.Path, want) {
		t.Fatalf("build=%v err=%v", build, err)
	}
}

func TestWindowsCleanupPreparationDoesNotPublishWithoutConfirmedMiss(t *testing.T) {
	const isolated = "MJ_TEST_WINDOWS_CLEANUP_PREPARATION"
	if os.Getenv(isolated) == "" {
		targets.NewIsolatedTest(targets.TestName("worker::tests", t.Name())).Env(isolated, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	source := filepath.Join(t.TempDir(), "hel.exe")
	if err := os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600); err != nil {
		t.Fatal(err)
	}
	digest, err := core.WorkerExecutableDigest(source)
	if err != nil {
		t.Fatal(err)
	}
	PinnedWorkerBinarySources.Set(&WorkerBinarySourceSnapshot{Entries: map[WorkerBinarySourceKey]WorkerBinarySourceResult{{Arch: "x86_64", Requirement: WorkerBinaryRequirementWindows}: {Availability: WorkerBinaryAvailabilityLocal{Path: source}}}})
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "test", Os: core.SshHostOsWindows}}
	for _, tc := range []struct {
		name    string
		output  core.CommandOutput
		probe   bool
		wantErr bool
	}{
		{name: "present", output: core.CommandOutput{Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}},
		{name: "unframed status 1", probe: true, output: core.CommandOutput{Status: 1}, wantErr: true},
		{name: "started then stopped", output: core.CommandOutput{Status: 1, Stderr: []byte("hel-run-start\n")}, wantErr: true},
		{name: "transport failure", output: core.CommandOutput{Status: 255}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			executor := &workerTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
				calls++
				if command.Purpose == "detect target platform" {
					return core.CommandOutput{Stdout: []byte("AMD64\n")}, nil
				}
				args := strings.Join(command.Args, " ")
				if tc.probe && calls == 3 && strings.Contains(args, "certutil.exe") {
					return core.CommandOutput{Stdout: []byte(digest + "\r\n")}, nil
				}
				if calls != 2 || !strings.Contains(args, digest) || !strings.Contains(args, "ensure") {
					t.Fatalf("unexpected command: %v", command.Args)
				}
				return tc.output, nil
			}}
			err := PrepareWindowsCleanupWorker(context.Background(), executor, locator)
			wantCalls := 2
			if tc.probe {
				wantCalls++
			}
			if (err != nil) != tc.wantErr || calls != wantCalls {
				t.Fatalf("err=%v calls=%d", err, calls)
			}
		})
	}
}

func TestWorkerDownloadDistinguishesDeadlineFromCancellation(t *testing.T) {
	const isolated = "MJ_TEST_WORKER_DOWNLOAD_DEADLINE"
	if os.Getenv(isolated) == "" {
		targets.NewIsolatedTest(targets.TestName("worker::tests", t.Name())).Env(isolated, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	entered := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		entered <- struct{}{}
		<-request.Context().Done()
	}))
	defer server.Close()
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(core.WorkerBuildStamp())))
	key := WorkerBinarySourceKey{Arch: "x86_64", Requirement: WorkerBinaryRequirementWindows}
	PinnedWorkerBinarySources.Set(&WorkerBinarySourceSnapshot{Entries: map[WorkerBinarySourceKey]WorkerBinarySourceResult{key: {Availability: WorkerBinaryAvailabilityRemote{URL: server.URL, SHA256: digest, Triple: "x86_64-pc-windows-msvc"}}}})
	for _, reason := range []string{"deadline", "cancel"} {
		t.Run(reason, func(t *testing.T) {
			flag := new(atomic.Bool)
			bounded := core.NewCancellableProcessExecutor(flag).WithDeadline(2 * time.Second)
			executor := &workerTestExecutor{
				execute: func(*core.CommandSpec) (core.CommandOutput, error) {
					return core.CommandOutput{Stdout: []byte("AMD64\n")}, nil
				},
				cancelled:                bounded.CancellationRequested,
				cancelledWithoutDeadline: bounded.CancellationRequestedWithoutDeadline,
			}
			locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "test", Os: core.SshHostOsWindows}}
			done := make(chan error, 1)
			go func() { _, err := WorkerBinaryFor(locator, executor); done <- err }()
			select {
			case <-entered:
			case <-time.After(time.Second):
				t.Fatal("download did not start before deadline")
			}
			if reason == "cancel" {
				flag.Store(true)
			}
			select {
			case err := <-done:
				if reason == "deadline" {
					if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, core.ErrOperationCancelled) {
						t.Fatalf("deadline misclassified: %v", err)
					}
				} else if !errors.Is(err, core.ErrOperationCancelled) || !errors.Is(err, context.Canceled) {
					t.Fatalf("cancellation misclassified: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("download did not stop")
			}
		})
	}
}

func TestWorkerPinConcurrentRepairs(t *testing.T) {
	var cell WorkerBinarySourcesCell
	initial := &WorkerBinarySourceSnapshot{cacheRoot: "cache", Entries: map[WorkerBinarySourceKey]WorkerBinarySourceResult{}}
	cell.Set(initial)
	first := WorkerBinarySourceKey{"x86_64", WorkerBinaryRequirementWindows}
	other := WorkerBinarySourceKey{"aarch64", WorkerBinaryRequirementWindows}
	results := make(chan WorkerBinaryAvailability, 2)
	for _, url := range []string{"a", "b"} {
		go func() {
			winner, _ := cell.fill(first, WorkerBinaryAvailabilityRemote{URL: url})
			results <- winner
		}()
	}
	distinct := WorkerBinaryAvailabilityRemote{URL: "other"}
	cell.fill(other, distinct)
	a, b := <-results, <-results
	final := cell.Get()
	if a != b || a == nil || final.Entries[first].Availability != a || final.Entries[other].Availability != distinct || len(initial.Entries) != 0 || final.cacheRoot != "cache" {
		t.Fatalf("winners %v %v, initial %v, final %v", a, b, initial, final)
	}
	if winner, published := cell.fill(first, distinct); published || winner != a || cell.Get() != final {
		t.Fatalf("populated key changed: winner=%v published=%v snapshot=%v", winner, published, cell.Get())
	}
}

func TestWindowsCleanupMissingLocalPin(t *testing.T) {
	checkWindowsHostPin(t, false, func(path, replacement string) {
		if err := os.Remove(replacement); err != nil {
			t.Fatal(err)
		}
	})
}

func TestWindowsCleanupKeepsPreparedPinAcrossLaunch(t *testing.T) {
	checkWindowsHostPin(t, true, nil)
}

// Leave the host helper intact after removing its local cache copy.
func checkWindowsHostPin(t *testing.T, launch bool, setup func(path, replacement string)) {
	t.Helper()
	const isolated = "MJ_TEST_WINDOWS_HOST_PIN"
	if os.Getenv(isolated) == "" {
		targets.NewIsolatedTest(targets.TestName("worker::tests", t.Name())).Env(isolated, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	root := core.CurrentDataLayout().PinnedWorkersDir()
	replacement := filepath.Join(t.TempDir(), "worker")
	data := []byte(core.WorkerBuildStamp())
	if err := os.WriteFile(replacement, data, 0600); err != nil {
		t.Fatal(err)
	}
	path, err := CopyWorkerSourceToCache(replacement, root)
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("%x", sha256.Sum256(data))
	key := WorkerBinarySourceKey{"x86_64", WorkerBinaryRequirementWindows}
	PinnedWorkerBinarySources.Set(&WorkerBinarySourceSnapshot{cacheRoot: root, Entries: map[WorkerBinarySourceKey]WorkerBinarySourceResult{key: {Availability: WorkerBinaryAvailabilityLocal{Path: path}}}})
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(replacement, append(data, 'B'), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MJ_WORKER_BINARY", replacement)
	if setup != nil {
		setup(path, replacement)
	}
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "test", Os: core.SshHostOsWindows}}
	executor, verified := verifyingWindowsHost(t, want)
	if err := PrepareWindowsCleanupWorker(t.Context(), executor, locator); err != nil || !verified() {
		t.Fatalf("verified=%v err=%v", verified(), err)
	}
	if launch {
		got, err := WorkerBinaryForArch(key.Arch, key.Requirement)
		if err != nil {
			t.Fatal(err)
		}
		digest, err := core.WorkerExecutableDigest(replacement)
		if err != nil {
			t.Fatal(err)
		}
		if local, ok := got.(WorkerBinaryAvailabilityLocal); !ok || local.Path != filepath.Join(root, digest, pinnedWorkerFileName()) {
			t.Fatalf("expected cached replacement for launch, got %v", got)
		}
	}
	runner, err := NewPinnedWindowsStoreRunnerReadOnly(executor, locator)
	if err != nil || !strings.Contains(runner.executable, want) {
		t.Fatalf("runner=%v err=%v", runner, err)
	}
	if pin := PinnedWorkerBinarySources.Get().Entries[key].Availability; pin != (WorkerBinaryAvailabilityLocal{Path: path}) {
		t.Fatalf("expected original pin %s, got %v", path, pin)
	}
}

func verifyingWindowsHost(t *testing.T, want string) (*workerTestExecutor, func() bool) {
	t.Helper()
	verified := false
	executor := &workerTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		if command.Purpose == "detect target platform" {
			return core.CommandOutput{Stdout: []byte("AMD64\n")}, nil
		}
		if command.Purpose != "verify shared Mjolnir worker" || !strings.Contains(strings.Join(command.Args, " "), want) {
			t.Fatalf("expected verification of %s, got %s %v", want, command.Purpose, command.Args)
		}
		verified = true
		return core.CommandOutput{Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}, nil
	}}
	return executor, func() bool { return verified }
}

type cacheWaitContext struct {
	context.Context
	onWait func()
}

func (c cacheWaitContext) Done() <-chan struct{} {
	c.onWait()
	return c.Context.Done()
}

func TestWorkerPinLaunchLosesFillToMissingFile(t *testing.T) {
	const isolated = "MJ_TEST_LAUNCH_FILL_LOSER"
	if os.Getenv(isolated) == "" {
		targets.NewIsolatedTest(targets.TestName("worker::tests", t.Name())).Env(isolated, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	root := core.CurrentDataLayout().PinnedWorkersDir()
	key := WorkerBinarySourceKey{"x86_64", WorkerBinaryRequirementWindows}
	initial := &WorkerBinarySourceSnapshot{cacheRoot: root, Entries: map[WorkerBinarySourceKey]WorkerBinarySourceResult{key: {Error: "missing at startup"}}}
	PinnedWorkerBinarySources.Set(initial)
	candidate := filepath.Join(t.TempDir(), "candidate")
	if err := os.WriteFile(candidate, []byte(core.WorkerBuildStamp()), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MJ_WORKER_BINARY", candidate)
	winner := WorkerBinaryAvailabilityLocal{Path: filepath.Join(root, strings.Repeat("a", 64), pinnedWorkerFileName())}
	ctx := fillDuringCacheWait(t, root, key, winner)
	got, err := resolveWorkerSource(ctx, key.Arch, key.Requirement, true)
	if err != nil {
		t.Fatal(err)
	}
	digest, err := core.WorkerExecutableDigest(candidate)
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(root, digest, pinnedWorkerFileName())
	if local, ok := got.(WorkerBinaryAvailabilityLocal); !ok || local.Path != want {
		t.Fatalf("expected cached launch replacement %s, got %v", want, got)
	}
	if pin := PinnedWorkerBinarySources.Get().Entries[key].Availability; pin != winner {
		t.Fatalf("expected published pin %v, got %v", winner, pin)
	}
}

func fillDuringCacheWait(t *testing.T, root string, key WorkerBinarySourceKey, winner WorkerBinaryAvailabilityLocal) context.Context {
	t.Helper()
	hold, err := pinnedCacheUseExclusive(root)
	if err != nil || hold == nil {
		t.Fatalf("exclusive cache lock: %v", err)
	}
	release := sync.OnceFunc(hold.drop)
	t.Cleanup(release)
	// Waiting for the shared cache lock puts the caller between reading
	// the empty snapshot and filling it.
	return cacheWaitContext{t.Context(), sync.OnceFunc(func() {
		if _, published := PinnedWorkerBinarySources.fill(key, winner); !published {
			t.Fatal("expected concurrent fill to win")
		}
		release()
	})}
}

func TestWorkerPinPublishedWhileWaiting(t *testing.T) {
	checkPublishedWorkerPin(t, false, false)
}

func TestWorkerPinPublishedBeforeCopy(t *testing.T) {
	checkPublishedWorkerPin(t, false, true)
}

func TestWindowsCleanupPublishedWhileWaiting(t *testing.T) {
	checkPublishedWorkerPin(t, true, false)
}

func checkPublishedWorkerPin(t *testing.T, prepare, differentBuild bool) {
	t.Helper()
	const isolated = "MJ_TEST_PUBLISHED_WORKER_PIN"
	if os.Getenv(isolated) == "" {
		targets.NewIsolatedTest(targets.TestName("worker::tests", t.Name())).Env(isolated, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	root := core.CurrentDataLayout().PinnedWorkersDir()
	key := WorkerBinarySourceKey{"x86_64", WorkerBinaryRequirementWindows}
	PinnedWorkerBinarySources.Set(&WorkerBinarySourceSnapshot{cacheRoot: root, Entries: map[WorkerBinarySourceKey]WorkerBinarySourceResult{key: {Error: "missing at startup"}}})
	source := filepath.Join(t.TempDir(), "worker")
	data := []byte(core.WorkerBuildStamp())
	if err := os.WriteFile(source, data, 0600); err != nil {
		t.Fatal(err)
	}
	path, err := CopyWorkerSourceToCache(source, root)
	if err != nil {
		t.Fatal(err)
	}
	winner := WorkerBinaryAvailabilityLocal{Path: path}
	t.Setenv("MJ_WORKER_BINARY", source)
	if differentBuild {
		if err := os.WriteFile(source, append(data, 'B'), 0600); err != nil {
			t.Fatal(err)
		}
	} else if err := os.Remove(source); err != nil {
		t.Fatal(err)
	}
	ctx := fillDuringCacheWait(t, root, key, winner)
	if prepare {
		want := fmt.Sprintf("%x", sha256.Sum256(data))
		locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "test", Os: core.SshHostOsWindows}}
		executor, verified := verifyingWindowsHost(t, want)
		// Prepare wraps its context before selecting the pin. Drive selection
		// directly so the Done hook first fires at the cache lock.
		got, digest, err := windowsPinnedSource(ctx, executor, locator, true)
		if err != nil || got != winner || digest != want {
			t.Fatalf("source=%v digest=%s err=%v", got, digest, err)
		}
		if err := PrepareWindowsCleanupWorker(t.Context(), executor, locator); err != nil || !verified() {
			t.Fatalf("verified=%v err=%v", verified(), err)
		}
		return
	}
	got, err := resolveWorkerSource(ctx, key.Arch, key.Requirement, true)
	if err != nil || got != winner {
		t.Fatalf("expected published %v, got %v err=%v", winner, got, err)
	}
	if differentBuild {
		digest, err := core.WorkerExecutableDigest(source)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(root, digest, pinnedWorkerFileName())); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected no cached copy of %s, stat error %v", digest, err)
		}
	}
}
