// Tests of mj-daemon/src/server_runtime/api/tests.rs for the worker-command
// path of api.rs (worker_command_staging, should_stage_control_worker,
// install_renewed_session_github_token, worker_command, export_patch and
// bundle), as of Rust 1087a9799.

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// apiTestsModule is `module_path!()` of server_runtime/api/tests.rs.
const apiTestsModule = "mj_daemon::server_runtime::api::tests"

const workerCommandTestSession = "0123456789abcdef0123456789abcdef"

func localBareLayout(workerRoot string) controller.SessionExportLayout {
	return controller.SessionExportLayout{
		Backend:           core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: workerRoot},
		WorkspaceRoot:     "",
		PrimaryRepository: "project",
		Repositories:      nil,
		ReportRoot:        "",
		ManagedWorktree:   nil,
	}
}

// controlStager is the `Stager` of these tests: it installs `script` as the
// root's `hel-control` and counts how often it is asked.
type controlStager struct {
	script      string
	createsRoot bool
	staged      *atomic.Int64
	// home is the directory a remote target's relative root is under.
	home string
}

func (controlStager) RunWindowsStoreOperation(core.CommandExecutor, *core.TargetsTargetLocator, []string) (core.CommandOutput, error) {
	return core.CommandOutput{}, fmt.Errorf("unexpected Windows store operation")
}

func (s controlStager) StageControlWorker(_ core.CommandExecutor, _ *core.TargetsTargetLocator, _ string, root string) error {
	s.staged.Add(1)
	root = filepath.Join(s.home, root)
	if s.createsRoot {
		if err := os.MkdirAll(root, 0o777); err != nil {
			return err
		}
	}
	core.InstallScriptOnlyFake(root, "hel-control", s.script)
	return nil
}

func exportErrorReason(t *testing.T, err error) (string, bool) {
	t.Helper()
	var refused core.Refusal
	if errors.As(err, &refused) {
		return refused.Message(), true
	}
	return "", false
}

func TestAWorkerCommandAnOlderHelCannotServeRunsOnTheStagedControlWorker(t *testing.T) {
	skipLocalBareOnWindows(t)
	run := func(controlScript string) (result []byte, staged int64, untouched bool, resultErr error) {
		directory := t.TempDir()
		workerRoot := filepath.Join(directory, workerCommandTestSession)
		if err := os.MkdirAll(workerRoot, 0o777); err != nil {
			t.Fatal(err)
		}
		const oldHel = "#!/bin/sh\necho 'error: unrecognized subcommand' >&2\nexit 2\n"
		core.InstallScriptOnlyFake(workerRoot, "hel", oldHel)
		layout := localBareLayout(workerRoot)
		count := new(atomic.Int64)
		stager := controlStager{script: controlScript, staged: count}
		result, resultErr = workerCommandStaging(t.Context(), layout, workerCommandTestSession, []string{"bundle"}, "session bundle", nil, stager)
		script, err := os.ReadFile(filepath.Join(workerRoot, "hel.script"))
		if err != nil {
			t.Fatal(err)
		}
		return result, count.Load(), string(script) == oldHel, resultErr
	}

	result, staged, untouched, err := run("#!/bin/sh\nprintf 'bundle via %s' \"$0\"\n")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(string(result), "/hel-control.script") {
		t.Errorf("the staged control worker ran the command: %q", result)
	}
	if staged != 1 || !untouched {
		t.Errorf("(staged, untouched) = (%d, %v), want (1, true)", staged, untouched)
	}

	// A staged worker that does not know the subcommand either is not asked
	// again: the caller is told to resume, and nothing loops.
	_, staged, untouched, err = run("#!/bin/sh\necho \"error: unrecognized subcommand '$2'\" >&2\nexit 2\n")
	reason, refused := exportErrorReason(t, err)
	if !refused {
		t.Fatalf("expected an upgrade refusal, got %#v", err)
	}
	if !strings.Contains(reason, "resume the session to upgrade") {
		t.Errorf("%s", reason)
	}
	if staged != 1 || !untouched {
		t.Errorf("(staged, untouched) = (%d, %v), want (1, true)", staged, untouched)
	}
}

// An absent `hel`, or an absent root, reports a local `NotFound` error. Both
// must stage the current build's control worker beside the root and rerun.
func TestAMissingHelIsRecoveredByStagingTheControlWorker(t *testing.T) {
	skipLocalBareOnWindows(t)
	for _, missingRoot := range []bool{true, false} {
		directory := t.TempDir()
		workerRoot := filepath.Join(directory, workerCommandTestSession)
		if !missingRoot {
			if err := os.MkdirAll(workerRoot, 0o777); err != nil {
				t.Fatal(err)
			}
		}
		layout := localBareLayout(workerRoot)
		count := new(atomic.Int64)
		stager := controlStager{script: "#!/bin/sh\nprintf 'bundle via %s' \"$0\"\n", createsRoot: true, staged: count}
		result, err := workerCommandStaging(t.Context(), layout, workerCommandTestSession, []string{"bundle"}, "session bundle", nil, stager)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(string(result), "/hel-control.script") {
			t.Errorf("the staged control worker ran the command: %q", result)
		}
		if staged := count.Load(); staged != 1 {
			t.Errorf("staged = %d, want 1", staged)
		}
	}

	// On a remote target the executor starts SSH, so its `NotFound` is the
	// SSH client's, not proof that the root's `hel` is missing.
	missing := async.Result[core.CommandOutput]{Err: fmt.Errorf("no such file: %w", fs.ErrNotExist)}
	remote := core.TargetsTargetLocator{
		Kind:      core.TargetsTargetLocatorSshBare,
		SSH:       &core.SshTarget{Destination: "builder", SSHArgs: []string{}},
		Workspace: ".local/share/hel/workspaces/x",
		WorkerID:  nil,
	}
	if stage, err := shouldStageControlWorker(core.ProcessExecutor{}, &remote, "root", "session bundle", missing); stage || !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a remote transport failure: (stage, err) = (%v, %v), want (false, the failure)", stage, err)
	}
}

// probeFailingExecutor answers every command, the root probe included, with
// one transport failure.
type probeFailingExecutor struct{ core.ProcessExecutor }

func (probeFailingExecutor) Execute(*core.CommandSpec) (core.CommandOutput, error) {
	return core.CommandOutput{}, errors.New("connection reset")
}

// A worker command that failed on a remote target, followed by a failed
// check for its worker, is an error naming both, never a reason to stage.
func TestAFailedCheckForTheWorkerIsAnErrorAndDoesNotStage(t *testing.T) {
	remote := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "builder", SSHArgs: []string{}}}
	failed := async.Result[core.CommandOutput]{Value: core.CommandOutput{Status: 1, Stderr: []byte("disk I/O error\n")}}
	stage, err := shouldStageControlWorker(probeFailingExecutor{}, &remote, "root", "session bundle", failed)
	if stage || err == nil || !strings.Contains(err.Error(), "disk I/O error") || !strings.Contains(err.Error(), "connection reset") {
		t.Fatalf("(stage, err) = (%v, %v)", stage, err)
	}
}

// A root kept for an `Error` session can lose its `hel`. `mj fetch` must
// stage the control worker there and read through it, with a fresh spool for
// the retried command.
func TestAFetchFromARootWithoutHelStagesTheControlWorker(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	directory := t.TempDir()
	checkout := filepath.Join(directory, "checkout")
	if err := os.MkdirAll(checkout, 0o777); err != nil {
		t.Fatal(err)
	}
	workerRoot := filepath.Join(directory, "worker roots", workerCommandTestSession)
	session := store.CheckpointTestSession(workerCommandTestSession)
	session.State = core.SessionStateError
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: workerRoot}
	session.TargetTemplateID = "local-bare"
	session.ProjectDirectory = &checkout
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}

	count := new(atomic.Int64)
	stager := controlStager{
		script:      "#!/bin/sh\nprintf '%s\\n' '{\"kind\":\"file\",\"path\":\"/w/out\",\"length\":5}'\nprintf 'hello'\n",
		createsRoot: true,
		staged:      count,
	}
	fetched, err := readWithStager(t.Context(), workerCommandTestSession, "out", checkpoint.FetchMode{}, stager)
	if err != nil {
		t.Fatal(err)
	}
	defer fetched.Close()
	if fetched.Kind != checkpoint.FetchedKindFile {
		t.Errorf("kind = %v", fetched.Kind)
	}
	if fetched.Path != "/w/out" {
		t.Errorf("path = %q", fetched.Path)
	}
	if fetched.Len() != 5 {
		t.Errorf("len = %d", fetched.Len())
	}
	content, err := io.ReadAll(fetched.Reader())
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "hello" {
		t.Errorf("content = %q", content)
	}
	if count.Load() != 1 {
		t.Errorf("staged = %d, want 1", count.Load())
	}
}

// read-lines carries fetch's roots (export root and report root, plus
// --temp) and only the range flags the caller set.
func TestReadLinesArgumentsCarryFetchRootsAndRange(t *testing.T) {
	// The shape session_export_layout builds for a bare project session.
	layout := controller.SessionExportLayout{
		Backend:           core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: "/home/dev/.local/share/hel/workers/session"},
		WorkspaceRoot:     "/home/dev",
		ReportRoot:        "/home/dev/project/.mj/agents",
		PrimaryRepository: "project",
		Repositories: []checkpoint.CheckpointRepositorySpec{{
			ID:                  "project",
			RelativeDestination: "project",
			Capture:             checkpoint.CheckpointRepositoryCapture{Mode: checkpoint.CheckpointRepositoryCaptureMetadataOnly},
		}},
	}
	start, end, offset := uint64(10), uint64(20), uint64(5)
	arguments, err := readLinesArguments(&layout, "docs/big.txt", &core.SubagentToolActionReadRemote{
		StartLine: &start, EndLine: &end, ByteOffset: &offset,
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"read-lines", "--path", "/home/dev/project/docs/big.txt", "--encoded", "--requested-path=docs/big.txt",
		"--root", "/home/dev/project", "--root", "/home/dev/project/.mj/agents", "--temp",
		"--start-line", "10", "--end-line", "20", "--byte-offset", "5",
	}
	if !slices.Equal(arguments, want) {
		t.Fatalf("arguments = %q, want %q", arguments, want)
	}

	arguments, err = readLinesArguments(&layout, "docs/big.txt", &core.SubagentToolActionReadRemote{})
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(arguments, "--start-line") || slices.Contains(arguments, "--end-line") || slices.Contains(arguments, "--byte-offset") {
		t.Fatalf("unset range produced flags: %q", arguments)
	}
}

// An older `hel` without `read-lines` answers clap's usage failure; the
// daemon stages its control worker and retries through it, leaving the
// root's own `hel` untouched. A staged worker that still cannot serve it
// surfaces the resume-to-upgrade refusal instead of looping.
func TestReadLinesFromARootWithoutReadLinesStagesTheControlWorker(t *testing.T) {
	skipLocalBareOnWindows(t)
	run := func(controlScript string) (result []byte, staged int64, untouched bool, resultErr error) {
		directory := t.TempDir()
		workerRoot := filepath.Join(directory, workerCommandTestSession)
		if err := os.MkdirAll(workerRoot, 0o777); err != nil {
			t.Fatal(err)
		}
		const oldHel = "#!/bin/sh\necho 'error: unrecognized subcommand' >&2\nexit 2\n"
		core.InstallScriptOnlyFake(workerRoot, "hel", oldHel)
		layout := localBareLayout(workerRoot)
		count := new(atomic.Int64)
		stager := controlStager{script: controlScript, staged: count}
		arguments := []string{"read-lines", "--path", "/w/notes.txt", "--root", "/w", "--temp"}
		result, resultErr = readLinesRemoteStaged(t.Context(), layout, workerCommandTestSession, arguments, stager)
		script, err := os.ReadFile(filepath.Join(workerRoot, "hel.script"))
		if err != nil {
			t.Fatal(err)
		}
		return result, count.Load(), string(script) == oldHel, resultErr
	}

	const slice = `{"path":"/w/notes.txt","total_lines":3,"start_line":2,"end_line":2,"content":"two\n","truncated":false}`
	body, staged, untouched, err := run("#!/bin/sh\nprintf '%s' '" + slice + "'\n")
	if err != nil {
		t.Fatal(err)
	}
	var result checkpoint.ReadLinesResult
	if err := json.Unmarshal(body, &result); err != nil {
		t.Fatalf("body is not a read-lines result: %v (%s)", err, body)
	}
	if result.Content != "two\n" || result.TotalLines != 3 || result.Truncated {
		t.Fatalf("result = %+v", result)
	}
	if staged != 1 || !untouched {
		t.Errorf("(staged, untouched) = (%d, %v), want (1, true)", staged, untouched)
	}

	_, staged, untouched, err = run("#!/bin/sh\necho \"error: unrecognized subcommand '$2'\" >&2\nexit 2\n")
	reason, refused := exportErrorReason(t, err)
	if !refused {
		t.Fatalf("expected an upgrade refusal, got %#v", err)
	}
	if !strings.Contains(reason, "resume the session to upgrade") {
		t.Errorf("%s", reason)
	}
	if staged != 1 || !untouched {
		t.Errorf("(staged, untouched) = (%d, %v), want (1, true)", staged, untouched)
	}
}

// noActorBackend is the `NoActor` of the Rust test: no session is managed.
type noActorBackend struct{}

func (noActorBackend) Session(_ context.Context, sessionID string) (client.SessionHandle, error) {
	return client.SessionHandle{}, fmt.Errorf("session %s is not managed", sessionID)
}

func (noActorBackend) FindSession(context.Context, string) (*client.SessionHandle, error) {
	return nil, nil
}

// A session in `Error` keeps its target and worker root but has no actor. A
// renewed export token must land in that root rather than fail as unmanaged.
func TestARenewedExportTokenLandsInARetainedRootWithoutALiveActor(t *testing.T) {
	skipLocalBareOnWindows(t)
	directory := t.TempDir()
	root := filepath.Join(directory, "workers", workerCommandTestSession)
	if err := os.MkdirAll(root, 0o777); err != nil {
		t.Fatal(err)
	}
	layout := localBareLayout(root)
	sessions := client.NewSessionControl(noActorBackend{})
	if err := deliverSessionGithubToken(t.Context(), &sessions, workerCommandTestSession, &layout, new("github_app_token"), workerstaging.ControlWorker{}); err != nil {
		t.Fatal(err)
	}
	token, err := os.ReadFile(filepath.Join(root, "github-token"))
	if err != nil {
		t.Fatal(err)
	}
	if string(token) != "github_app_token\n" {
		t.Errorf("token file = %q", token)
	}
	info, err := os.Stat(filepath.Join(root, "github-token"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("token file mode = %o", info.Mode().Perm())
	}
}

// stoppedExports is the `StoppedWithLocator` and `Stopped` of the Rust tests:
// an export runtime that knows one session record and takes no checkpoint.
type stoppedExports struct {
	ExportRuntime
	record     core.SessionRecord
	transition *core.SessionTransitionKind
}

func (s stoppedExports) RuntimeProjection() (wiretypes.RuntimeProjection, bool, error) {
	var projection wiretypes.RuntimeProjection
	projection.Verdicts.Insert(s.record.ID, wiretypes.SessionVerdict{Transition: s.transition})
	return projection, true, nil
}

func (stoppedExports) ObserveFailedCheckoutRead(context.Context, string) bool { return false }

func (stoppedExports) GithubConfig() (core.GithubConfig, error) {
	config, err := core.ConfigLoad()
	return config.Github, err
}

func (s stoppedExports) SessionRecord(sessionID string) (core.SessionRecord, bool) {
	if sessionID == s.record.ID {
		return s.record, true
	}
	return core.SessionRecord{}, false
}

func (s stoppedExports) CheckoutRecord(sessionID string) (core.SessionRecord, bool, bool) {
	return fakeCheckoutRecord(s.SessionRecord(sessionID))
}

// fakeCheckoutRecord is ExportRuntime.CheckoutRecord for a fake's
// SessionRecord. A fake has no configuration, so no machine counts as
// configured: a record that names a remote machine has no live checkout.
func fakeCheckoutRecord(record core.SessionRecord, found bool) (core.SessionRecord, bool, bool) {
	return record, found && record.HasLiveCheckout(&core.Config{}), found
}

// The default `checkpoint_for_export`: the record as it is, with no archive.
func (s stoppedExports) CheckpointForExport(_ context.Context, record core.SessionRecord) (core.SessionRecord, *checkpoint.TransientArchive, error) {
	return record, nil, nil
}

// A stopped session whose cleanup is deferred keeps its locator. Its work is
// in the checkpoint, so a patch export reads that instead of addressing a
// target that no longer runs it, and a stopped session with nothing saved is
// told so rather than told to export a bundle.
func TestAStoppedSessionsPatchExportReadsItsCheckpointEvenWithALocator(t *testing.T) {
	record := store.CheckpointTestSession("stopped-1")
	record.State = core.SessionStateStopped
	record.Target = core.TargetLocatorLocalBare{WorkerRoot: "/nonexistent/worker-root"}
	backend := NewApiBackend(client.NewSessionControl(noActorBackend{}), nil, stoppedExports{record: record})
	_, err := backend.exportPatch(t.Context(), "stopped-1")
	reason, refused := exportErrorReason(t, err)
	if !refused {
		t.Fatalf("expected a refusal naming the missing checkpoint, got %#v", err)
	}
	if !strings.Contains(reason, "no checkpoint") {
		t.Errorf("%s", reason)
	}
	if strings.Contains(reason, "bundle") {
		t.Errorf("%s", reason)
	}
	_, err = backend.exportPatch(t.Context(), "unknown")
	reason, refused = exportErrorReason(t, err)
	if !refused {
		t.Fatalf("expected a refusal, got %#v", err)
	}
	if !strings.Contains(reason, "unknown session") {
		t.Errorf("%s", reason)
	}
}

// A live export runs a worker command on the target. When its request is
// dropped (the client left, or the daemon is stopping) that command must stop
// at once rather than run on to its five-minute timeout.
// Hard-won: review of b5c722d: dropped live export requests left their target Git/SSH subprocess running.
func TestADroppedLiveExportRequestStopsItsWorkerCommand(t *testing.T) {
	skipLocalBareOnWindows(t)
	directory := t.TempDir()
	// The worker root is named for its session.
	workerRoot := filepath.Join(directory, workerCommandTestSession)
	if err := os.MkdirAll(workerRoot, 0o777); err != nil {
		t.Fatal(err)
	}
	pidFile := filepath.Join(workerRoot, "pid")
	core.InstallScriptOnlyFake(workerRoot, "hel", fmt.Sprintf("#!/bin/sh\necho $$ > '%s'\nexec sleep 300\n", pidFile))
	layout := localBareLayout(workerRoot)
	request, cancel := context.WithCancel(t.Context())
	defer cancel()
	type finished struct {
		output []byte
		err    error
	}
	done := make(chan finished, 1)
	go func() {
		output, err := workerCommand(request, layout, workerCommandTestSession, []string{"diff"}, "session diff")
		done <- finished{output, err}
	}()
	started := time.Now()
	var pid uint32
	for pid == 0 {
		select {
		case ended := <-done:
			t.Fatalf("the command ended before it was dropped: %v", ended.err)
		default:
		}
		if time.Since(started) >= 30*time.Second {
			t.Fatal("no command started")
		}
		if text, err := os.ReadFile(pidFile); err == nil {
			if parsed, err := strconv.ParseUint(strings.TrimSpace(string(text)), 10, 32); err == nil {
				pid = uint32(parsed)
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !client.ProcessIsAlive(pid) {
		t.Fatal("the worker command is not running")
	}
	cancel()
	deadline := time.Now().Add(20 * time.Second)
	for client.ProcessIsAlive(pid) {
		if time.Now().After(deadline) {
			t.Fatal("the worker command outlived its request")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// A bundle of a session with no checkout comes from its stored checkpoint,
// rebuilt in a scratch checkout, even when the session keeps a locator while
// its cleanup is deferred (#1674). A live session's bundle is written by Git
// on its target and never reads a checkpoint.
func TestAStoppedSessionsBundleExportReadsItsStoredCheckpoint(t *testing.T) {
	record := store.CheckpointTestSession("stopped-1")
	record.State = core.SessionStateStopped
	record.Target = core.TargetLocatorLocalBare{WorkerRoot: "/nonexistent/worker-root"}
	record.Checkpoint = &core.CheckpointMetadata{
		ArchivePath:   "/nonexistent/checkpoint.hel.zip",
		Sha256:        strings.Repeat("0", 64),
		CreatedAt:     "2026-08-14T12:00:00Z",
		EventFrontier: 0,
	}
	backend := NewApiBackend(client.NewSessionControl(noActorBackend{}), nil, stoppedExports{record: record})
	_, err := backend.bundle(t.Context(), "stopped-1")
	reason, refused := exportErrorReason(t, err)
	if !refused {
		t.Fatalf("expected the stored checkpoint to be read, got %#v", err)
	}
	if !strings.Contains(reason, "checkpoint archive") {
		t.Errorf("%s", reason)
	}
}

func (controlStager) CheckLocalWindowsOwner(string) error {
	return errors.New("local Windows owner check unsupported by test stager")
}
func (controlStager) StopLocalWindowsOwner(string) error {
	return errors.New("local Windows owner stop unsupported by test stager")
}

func TestPagedListingThroughHTTPAndWorker(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	checkout := t.TempDir()
	root := filepath.Join(t.TempDir(), workerCommandTestSession)
	requireNoError(t, os.Mkdir(root, 0700))
	executable, err := os.Executable()
	requireNoError(t, err)
	// TestMain runs the real worker entry point.
	requireNoError(t, os.Symlink(executable, filepath.Join(root, "hel")))
	session := store.CheckpointTestSession(workerCommandTestSession)
	session.State = core.SessionStateError
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: root}
	session.TargetTemplateID = "local-bare"
	session.ProjectDirectory = &checkout
	requireNoError(t, store.SaveSession(&session))
	// All four times look identical on the wire. The tie spans two pages.
	for name, ms := range map[string]int{"a": 100, "b": 200, "c": 200, "z": 300} {
		path := filepath.Join(checkout, name)
		requireNoError(t, os.WriteFile(path, nil, 0600))
		modified := time.Unix(1700000000, int64(ms)*int64(time.Millisecond))
		requireNoError(t, os.Chtimes(path, modified, modified))
	}
	api := startTestHTTPAPI(t, testRuntimeStateLoadingTheStore(t))
	for _, page := range []struct {
		offset uint64
		names  []string
	}{
		{0, []string{"z", "b"}}, {2, []string{"c", "a"}}, {99, []string{}},
	} {
		listing, err := api.HTTP.ListSessionFiles(t.Context(), session.ID, checkout, "newest", false, page.offset, 2)
		requireNoError(t, err)
		if listing.Total == nil || *listing.Total != 4 || listing.Entries == nil {
			t.Fatalf("offset %d: %+v", page.offset, listing)
		}
		var names []string
		for _, entry := range listing.Entries {
			names = append(names, entry.Name)
		}
		if !slices.Equal(names, page.names) {
			t.Fatalf("offset %d: got %v, want %v", page.offset, names, page.names)
		}
	}
}

func TestPagedListingRetriesOlderWorkerUsageError(t *testing.T) {
	skipLocalBareOnWindows(t)
	root := filepath.Join(t.TempDir(), workerCommandTestSession)
	requireNoError(t, os.Mkdir(root, 0700))
	layout := localBareLayout(root)
	layout.WorkspaceRoot = t.TempDir()
	layout.Repositories = []checkpoint.CheckpointRepositorySpec{{ID: "project", RelativeDestination: "project"}}
	layout.ReportRoot = layout.WorkspaceRoot
	// An older worker knows fetch --list but rejects the new flags.
	core.InstallScriptOnlyFake(root, "hel", `case "$*" in
 *--list*--sort*) echo "error: unexpected argument '--sort' found" >&2; exit 2 ;;
 *) exit 1 ;;
 esac`)
	args, err := fetchArguments(&layout, layout.WorkspaceRoot, checkpoint.FetchMode{
		List: true, Sort: new("newest"), Offset: new(uint64(1)), Limit: new(uint64(2)),
	})
	requireNoError(t, err)
	stager := controlStager{staged: new(atomic.Int64), script: `case "$*" in
 *"--list --sort newest --offset 1 --limit 2") printf '%s\n' '{"kind":"listing","path":"/w","length":0}' ;;
 *) exit 1 ;;
 esac`}
	fetched, err := fetchWithStager(&layout, workerCommandTestSession, args, fetchExecutor(t.Context()), stager)
	requireNoError(t, err)
	defer fetched.Close()
	if fetched.Kind != checkpoint.FetchedKindListing || stager.staged.Load() != 1 {
		t.Fatalf("kind %s, staged %d", fetched.Kind, stager.staged.Load())
	}
}

func TestPushBranchOffer(t *testing.T) {
	var runtime wiretypes.RuntimeProjection
	const id = "session"
	runtime.Records.Insert(id, runtimeTestSession(id, "default", core.SessionStateRunning))
	runtime.EnvironmentOwners.Insert(id, id)
	operational := core.NewSharedSnapshot(core.RelayOperationalState{})
	view := &wiretypes.RuntimeSessionView{Operational: &operational}
	tail := &wiretypes.SessionTail{}
	check := func(live bool, view *wiretypes.RuntimeSessionView, want wiretypes.SessionOffer) {
		t.Helper()
		runtime.Transcripts.Insert(id, *tail)
		if view == nil {
			runtime.Sessions.Remove(id)
		} else {
			runtime.Sessions.Insert(id, *view)
		}
		if got := pushBranchOffer(&runtime, id, live, false); got != want {
			t.Fatalf("push branch offer = %v, want %v", got, want)
		}
	}
	tail.Header.Execution = core.MaterializedExecutionStateRunning{}
	check(false, view, wiretypes.SessionOfferNoLiveCheckout)
	check(true, nil, wiretypes.SessionOfferReady)
	check(true, &wiretypes.RuntimeSessionView{}, wiretypes.SessionOfferReady)
	check(true, view, wiretypes.SessionOfferActive)
	tail.Header.Execution = core.MaterializedExecutionStateIdle{}
	check(true, view, wiretypes.SessionOfferReady)
	tail.Header.ActiveTurn = &core.MaterializedTurn{}
	check(true, view, wiretypes.SessionOfferActive)
}
