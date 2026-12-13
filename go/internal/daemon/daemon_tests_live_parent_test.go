// Port of the live-parent fixtures of mj-daemon/src/daemon/tests.rs lines
// 10903-11500 (dmn-t): ParentRecoveryCopy, LiveParent,
// live_parent_with_a_working_sub_agent, STAND_IN_EXPORT and the test
// stand_in_worker_exports_a_checkpoint, LiveClone and
// quiesced_clone_with_an_unpushed_commit. The tests that use them are in this
// file's siblings daemon_tests_live_parent_*_test.go. `in_isolated_live_parent_test`,
// `serve_live_session`, `relay_sealed`, `LIVE_PARENT_CHILD` and `WORKING_CHILD`
// are in daemon_tests_live_fixtures_test.go, `seed_live_session` is
// `seedLiveSession` in daemon_session_move_test.go.

package daemon

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"weak"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
	"github.com/BrokkAi/mjolnir/go/internal/workerlaunch"
)

// liveMust fails the test on an error Rust `unwrap`s.
func liveMust(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// liveTestDirectory is `tempfile::tempdir()` for a fixture whose stand-in
// relay and daemon tasks may still be writing into it as the test ends, which
// fails t.TempDir's removal. Rust's `TempDir` drop ignores that too.
func liveTestDirectory(t *testing.T) string {
	t.Helper()
	directory, err := os.MkdirTemp("", "daemon-live-")
	liveMust(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(directory) })
	return directory
}

// currentLatchRelay is whether the stand-in relay of this test process speaks
// the current relay protocol: `LATCH_RELAY_MAX_PROTOCOL` names a version of at
// least `RELAY_CHECKPOINT_PROMPT_CONTEXT_PROTOCOL`.
func currentLatchRelay() bool {
	version, err := strconv.ParseUint(os.Getenv(core.LatchRelayMaxProtocol), 10, 32)
	return err == nil && uint32(version) >= core.RelayCheckpointPromptContextProtocol
}

// parentRecoveryCopy is `ParentRecoveryCopy`: whether the parent in
// liveParentWithAWorkingSubAgent already has a recovery copy.
type parentRecoveryCopy int

const (
	// parentRecoveryInstalled: the unchanged relay lets a close reuse it, so
	// the checkpoint succeeds.
	parentRecoveryInstalled parentRecoveryCopy = iota
	// parentRecoveryMissing: a close has to export one, and the export fails.
	parentRecoveryMissing
)

// liveParent is `LiveParent`.
type liveParent struct {
	directory string
	relayRoot string
	channels  *sessionruntime.SessionManagerChannels
	state     *RuntimeState
}

// relayState is `LiveParent::relay_state`: the stand-in relay's snapshot as
// serde writes it.
func (p *liveParent) relayState(t *testing.T) string {
	t.Helper()
	snapshot, err := worker.ReadRelaySnapshot(p.relayRoot)
	liveMust(t, err)
	encoded, err := core.SerdeJSON(snapshot)
	liveMust(t, err)
	return string(encoded)
}

// transcript is `LiveParent::transcript`: the daemon's projected transcript.
// The worker collects journal files once the daemon acknowledges them
// (b370417ba), so the store is where a journaled notice lasts.
func (p *liveParent) transcript(t *testing.T) string {
	t.Helper()
	materialized, err := store.LoadMaterializedSession(core.LatchRelaySession)
	liveMust(t, err)
	if materialized == nil {
		t.Fatal("the daemon keeps the parent's projection")
	}
	encoded, err := core.SerdeJSON(materialized.Transcript)
	liveMust(t, err)
	return string(encoded)
}

// liveParentWithAWorkingSubAgent is `live_parent_with_a_working_sub_agent`: a
// live parent with one Mjolnir sub-agent at work ("Review the docs"), served
// by the stand-in relay of the checkpoint suite. A suspend takes a real
// checkpoint of it. Without a recovery copy to reuse, the export runs `hel` in
// the parent's worker root, which fails the way a full disk does.
func liveParentWithAWorkingSubAgent(t *testing.T, recoveryCopy parentRecoveryCopy) *liveParent {
	t.Helper()
	enableFencedWorkerFixture(t)
	directory := liveTestDirectory(t)
	// A LocalBare worker root ends in its session id.
	workerRoot := filepath.Join(directory, core.LatchRelaySession)
	relayRoot := filepath.Join(directory, "relay")
	archives := filepath.Join(directory, "archives")
	checkout := filepath.Join(directory, "checkout")
	for _, path := range []string{workerRoot, relayRoot, archives, checkout} {
		liveMust(t, os.MkdirAll(path, 0o777))
	}
	seedLiveSession(t, directory, relayRoot)
	core.InstallFakeWorker(workerRoot, "hel",
		"#!/bin/sh\n"+
			"[ \"$1\" = --version ] && { echo test; exit 0; }\n"+
			"[ \"$2\" = prepare-harness ] && exit 0\n"+
			"[ \"$2\" = run ] && exit 0\n"+
			"[ \"$2\" = stop ] && exit 0\n"+
			"[ \"$2\" = proxy ] && { root=$(dirname \"$0\"); settings=$root/launch.json; [ ! -f \"$root/"+core.WorkerLaunchStateFile+"\" ] || settings=$root/"+core.FencedWorkerSettingsFile+"; grep -Eq '\"run_mode\"[[:space:]]*:[[:space:]]*\"harness\"' \"$settings\" && unset "+core.LatchCheckpointOnly+"; "+
			controller.LatchRelayProxyCommand(relayRoot)+"; exit 0; }\n"+
			"cat >/dev/null\necho 'No space left on device' >&2\nexit 1\n")

	workspace, err := store.CreateWorkspace("Parent suspension")
	liveMust(t, err)
	parent := store.CheckpointTestSession(core.LatchRelaySession)
	currentRelay := currentLatchRelay()
	// The stand-in does not implement the project-memory transfer transport.
	parent.NoProjectMemory = currentRelay
	parent.WorkspaceID = workspace.ID
	parent.TargetTemplateID = "removed-local"
	runtimeSettings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
	parent.TargetRuntime = &runtimeSettings
	parent.Target = core.TargetLocatorLocalBare{WorkerRoot: workerRoot}
	parent.Project = &core.ProjectBundleSnapshot{
		Bundle:           store.LocalBundle(checkout),
		Identities:       map[string]core.RepositoryIdentity{"project": core.RepositoryIdentityLocal{Root: checkout}},
		NetworkSources:   map[string]core.NetworkGitSource{},
		PlainDirectories: []string{"project"},
	}
	parent.ProjectDirectory = &checkout
	if recoveryCopy == parentRecoveryInstalled {
		input := controller.CheckpointArchiveInput(core.LatchRelaySession, 2,
			[]checkpoint.RepositorySnapshot{controller.NetworkCheckpointRepository(core.LatchRelaySession)}, nil)
		if currentRelay {
			controller.CurrentLatchArchiveMetadata(&input)
		}
		written := controller.WriteCheckpointArchiveInput(archives, core.LatchRelaySession, input)
		parent.Checkpoint = &written
	}
	liveMust(t, store.SaveSession(&parent))
	loaded, err := controller.ControllerLoad()
	liveMust(t, err)
	backend, err := targets.BackendLocator(parent.Target, &parent, &loaded.Config)
	liveMust(t, err)
	launch, err := workerlaunch.CurrentWorkerLaunchConfig(&loaded.Config, &loaded.State, core.LatchRelaySession, &backend)
	liveMust(t, err)
	settings, err := core.SerdeJSON(launch)
	liveMust(t, err)
	liveMust(t, os.WriteFile(filepath.Join(workerRoot, "launch.json"), settings, 0o666))
	empty := core.MaterializedSessionEmpty(core.LatchRelaySession)
	liveMust(t, store.SaveMaterializedSession(&empty))

	child := runtimeTestSession(workingChild, workspace.ID, core.SessionStateRunning)
	child.Title = "Review the docs"
	child.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(directory, workingChild)}
	relation := runtimeTestSubagent(workingChild, core.LatchRelaySession)
	liveMust(t, store.SaveSubagentSession(&child, &relation))

	reports := filepath.Join(*parent.ProjectDirectory, ".mj/agents", workingChild)
	liveMust(t, os.MkdirAll(reports, 0o777))
	liveMust(t, os.WriteFile(filepath.Join(reports, "evidence.log"), []byte("child evidence survives capture failure"), 0o666))
	liveMust(t, store.RecordSubagentReportDir(workingChild, reports))

	channels, state := serveLiveSession(t, relayRoot, false)
	syncRuntime := weak.Make(state)
	channels.Control.InstallSyncRepositoryProvider(func(id string, repositories *[]core.SyncRepository) (sessionruntime.SyncInputs, error) {
		runtime := syncRuntime.Value()
		if runtime == nil {
			return sessionruntime.SyncInputs{}, fmt.Errorf("daemon stopped before repository resolution")
		}
		synced := withOwner(runtime, func(owner *runtimeStateOwner) controller.Controller {
			source := owner.controller()
			return controller.Controller{Config: core.DeepClone(source.Config), State: source.State}
		})
		return synced.LiveSyncInputs(id, core.ProcessExecutor{}, repositories)
	})
	return &liveParent{directory: directory, relayRoot: relayRoot, channels: channels, state: state}
}

// standInExport is `STAND_IN_EXPORT`: it marks the stand-in worker's run of
// TestStandInWorkerExportsACheckpoint.
const standInExport = "MJ_TEST_STAND_IN_EXPORT"

// The worker's `export-checkpoint`, run from this test binary for the
// stand-in worker of the quiesced clone fixture, because unit
// tests have no worker binary. It does nothing unless that stand-in runs it.
func TestStandInWorkerExportsACheckpoint(t *testing.T) {
	if _, set := os.LookupEnv(standInExport); !set {
		return
	}
	// With `-test.v` the test framework writes `=== RUN   <name>` before the
	// body runs. Rust ends that line first so the result is a line of its own;
	// the framework already ends it here, and the empty line is harmless to
	// the `grep '^{'` that reads the result.
	fmt.Println()
	exported, err := worker.ExportFromSpecReader(os.Stdin)
	liveMust(t, err)
	encoded, err := core.SerdeJSON(exported)
	liveMust(t, err)
	fmt.Printf("%s\n", encoded)
}

// liveClone is `LiveClone`.
type liveClone struct {
	source         string
	directory      string
	checkout       string
	origin         string
	unpushedCommit string
	relayRoot      string
	channels       *sessionruntime.SessionManagerChannels
	state          *RuntimeState
}

// restoreLegacyArchive is `LiveClone::restore_legacy_archive`: it exports a
// legacy archive directly, then restores it into a clean origin seed.
func (c *liveClone) restoreLegacyArchive(t *testing.T, workspace string) string {
	t.Helper()
	input := controller.CheckpointArchiveInput(core.LatchRelaySession, 0, []checkpoint.RepositorySnapshot{}, nil)
	workerRoot := filepath.Join(c.directory, core.LatchRelaySession)
	outputPath := filepath.Join(workerRoot, "legacy-checkpoint.zip")
	repositoryName := filepath.Base(c.checkout)
	origin := c.origin
	spec := checkpoint.CheckpointExportSpec{
		ProtocolVersion: checkpoint.CheckpointOriginDeltaExportProtocolVersion,
		Consent:         core.CaptureConsent{},
		Session:         input.Session,
		Target:          input.Target,
		Bundle:          input.Bundle,
		RelayRoot:       workerRoot,
		HarnessHome:     filepath.Join(workerRoot, "profile"),
		WorkspaceRoot:   filepath.Dir(c.checkout),
		Repositories: []checkpoint.CheckpointRepositorySpec{{
			ID:                  "project",
			RelativeDestination: repositoryName,
			Capture:             checkpoint.CheckpointRepositoryCapture{Mode: checkpoint.CheckpointRepositoryCaptureOriginDelta},
			OriginOverride:      &origin,
		}},
		ReportDirectories: nil,
		CanonicalSession:  input.CanonicalSession,
		OutputPath:        outputPath,
	}
	encoded, err := core.SerdeJSON(spec)
	liveMust(t, err)
	exported, err := worker.ExportFromSpecReader(bytes.NewReader(encoded))
	liveMust(t, err)
	archive, err := checkpoint.ReadCheckpointManifest(exported.Path)
	liveMust(t, err)
	if len(archive.Repositories) != 1 {
		t.Fatalf("expected a single archived repository, got %d", len(archive.Repositories))
	}
	repository := archive.Repositories[0]
	if repository.Metadata.OriginDelta == nil {
		t.Fatal("the archived repository has no origin delta")
	}
	restored := filepath.Join(workspace, repository.Metadata.RelativeDestination)
	liveMust(t, os.MkdirAll(filepath.Dir(restored), 0o777))
	store.TestGit(workspace, []string{"clone", c.origin, restored})
	liveMust(t, checkpoint.RestoreRepositories(exported.Path, workspace, checkpoint.SystemGit{}))
	return restored
}

// quiescedCloneWithAnUnpushedCommit is
// `quiesced_clone_with_an_unpushed_commit`: a managed clone with an unpublished
// commit. Suspend recovery starts after the durable quiescence receipt and
// checkpoint-only worker boot. The relay is a stand-in, while capture runs the
// real worker exporter.
func quiescedCloneWithAnUnpushedCommit(t *testing.T) *liveClone {
	t.Helper()
	directory := liveTestDirectory(t)
	// A LocalBare worker root ends in its session id, and its harness home is
	// the worker root's `profile` directory.
	workerRoot := filepath.Join(directory, core.LatchRelaySession)
	relayRoot := filepath.Join(directory, "relay")
	for _, path := range []string{filepath.Join(workerRoot, "profile"), relayRoot} {
		liveMust(t, os.MkdirAll(path, 0o777))
	}
	seedLiveSession(t, directory, relayRoot)
	currentRelay := currentLatchRelay()
	if currentRelay {
		// The resumed stand-in says its native session was used, so the real
		// exporter must find that session's rollout.
		nativeSessions := filepath.Join(workerRoot, "profile/sessions/2026/08/14")
		liveMust(t, os.MkdirAll(nativeSessions, 0o777))
		liveMust(t, os.WriteFile(
			filepath.Join(nativeSessions, "rollout-native-session.jsonl"),
			[]byte("{\"type\":\"session_meta\",\"payload\":{\"id\":\"native-session\"}}\n"),
			0o666))
	}
	program, err := os.Executable()
	liveMust(t, err)
	core.InstallScriptOnlyFake(workerRoot, "hel",
		"#!/bin/sh\n"+
			"[ \"$2\" = stop ] && exit 0\n"+
			"[ \"$2\" = liveness ] && {\n"+
			"if [ \"$3\" != --help ] && [ -f \"$(dirname \"$0\")/withhold-reattach\" ]; then\n"+
			"echo 'transient capture contact failure' >&2; exit 1\n"+
			"fi\n"+
			"printf 'alive\\n'; exit 0;\n"+
			"}\n"+
			"[ \"$2\" = proxy ] && { "+controller.LatchRelayProxyCommand(relayRoot)+"; exit 0; }\n"+
			"[ \"$1 $2\" = 'worker export-checkpoint' ] || "+
			"{ echo \"the stand-in worker only exports: $*\" >&2; exit 2; }\n"+
			standInExport+"=1 '"+program+"' -test.run '^TestStandInWorkerExportsACheckpoint$' -test.v | grep '^{'\n")

	// The project's `master` is on its origin, and the session's clone has one
	// commit of its own that is not.
	source := controller.CommittedRepository(t)
	origin := filepath.Join(directory, "origin.git")
	store.TestGit(directory, []string{"init", "--bare", "--initial-branch=master", "origin.git"})
	store.TestGit(source, []string{"remote", "add", "origin", origin})
	store.TestGit(source, []string{"push", "origin", "master"})
	session := controller.ManagedCloneSession(source, core.LatchRelaySession)
	checkout := *session.ProjectDirectory
	store.TestGit(checkout, []string{"config", "user.name", "Hel Tests"})
	store.TestGit(checkout, []string{"config", "user.email", "hel@example.invalid"})
	liveMust(t, os.WriteFile(filepath.Join(checkout, "session.txt"), []byte("work\n"), 0o666))
	store.TestGit(checkout, []string{"add", "."})
	store.TestGit(checkout, []string{"commit", "-m", "session work"})
	unpushedCommit := store.TestGit(checkout, []string{"rev-parse", "HEAD"})

	workspace, err := store.CreateWorkspace("Clone suspension")
	liveMust(t, err)
	session.WorkspaceID = workspace.ID
	// The stand-in does not implement the project-memory transfer transport.
	session.NoProjectMemory = currentRelay
	session.State = core.SessionStateClosing
	session.TargetTemplateID = "removed-local"
	runtimeSettings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
	session.TargetRuntime = &runtimeSettings
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: workerRoot}
	liveMust(t, store.SaveSession(&session))
	empty := core.MaterializedSessionEmpty(core.LatchRelaySession)
	liveMust(t, store.SaveMaterializedSession(&empty))

	loaded, err := controller.ControllerLoad()
	liveMust(t, err)
	backend, err := targets.BackendLocator(session.Target, &session, &loaded.Config)
	liveMust(t, err)
	launch, err := workerlaunch.CurrentWorkerLaunchConfig(&loaded.Config, &loaded.State, core.LatchRelaySession, &backend)
	liveMust(t, err)
	launch.RunMode = core.WorkerRunModeCheckpointOnly
	encoded, err := core.SerdeJSON(launch)
	liveMust(t, err)
	liveMust(t, os.WriteFile(filepath.Join(workerRoot, "launch.json"), encoded, 0o666))
	operation, err := core.NewCommandID("test-suspend")
	liveMust(t, err)
	liveMust(t, core.WorkerSuspendWrite(workerRoot, core.WorkerSuspendAccepted, operation))
	liveMust(t, core.WorkerSuspendWrite(workerRoot, core.WorkerSuspendRequest, core.SuspendRequest{
		Operation: operation,
		// A process with a different birth identity cannot be the
		// original quiesced worker, even when its PID has been reused.
		Worker:        core.WorkerIdentity{Pid: uint32(os.Getpid()), Start: 0},
		Checkout:      checkout,
		ChildSessions: []string{},
	}))
	liveMust(t, core.WorkerSuspendWrite(workerRoot, core.WorkerSuspendReceipt, core.SuspendReceipt{
		Operation: operation,
		Error:     nil,
	}))

	channels, state := serveLiveSession(t, relayRoot, false)
	return &liveClone{
		source:         source,
		directory:      directory,
		checkout:       checkout,
		origin:         origin,
		unpushedCommit: unpushedCommit,
		relayRoot:      relayRoot,
		channels:       channels,
		state:          state,
	}
}
