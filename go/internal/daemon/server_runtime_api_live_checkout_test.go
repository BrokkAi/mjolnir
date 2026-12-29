//go:build !windows

package daemon

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// stoppedLocatorExports is stoppedExports with the sub-agent life a refusal
// reads to choose its guidance.
type stoppedLocatorExports struct{ stoppedExports }

func (s stoppedLocatorExports) ChildParkSnapshot(id string) (core.SessionRecord, core.ChildLife, bool, bool) {
	record, found := s.SessionRecord(id)
	return record, core.ChildLifeOf(record.State, false, false), false, found
}

// StoppedCheckoutKept asks the controller loaded from the test's store.
func (s stoppedLocatorExports) StoppedCheckoutKept(ctx context.Context, id string) (bool, error) {
	loaded, err := controller.ControllerLoad()
	if err != nil {
		return false, err
	}
	session, found := loaded.State.Sessions.Get(id)
	if !found {
		return false, errors.New("session is missing")
	}
	return loaded.StoppedCheckoutKept(ctx, &session)
}

// A stopped session keeps its locator while cleanup of its target is
// deferred, and a lost one keeps the locator of a removed host or a missing
// target. So does a failed one with a recovery copy whose target was
// confirmed missing. Patch and bundle exports of each read its verified
// checkpoint, so a diff, a file read, a context-file read, a branch push and
// the session terminal's shell are refused the same way, and none of them
// runs a command on the target it left (#3104, #3120, #3152, #3228). A
// failed session whose target was not lost still reaches its worker.
func TestASessionKeepingTheLocatorOfATargetItLeftRefusesEveryCheckoutRead(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	log := filepath.Join(t.TempDir(), "commands")
	t.Setenv("MJ_TEST_STOPPED_LOCATOR_LOG", log)
	installWindowsOrderingSSH(t, t.TempDir(), `#!/bin/sh
for last; do :; done
printf '%s\n' "$last" >> "$MJ_TEST_STOPPED_LOCATOR_LOG"
case "$last" in *MJOLNIR-SSH-SESSION-STARTED*) echo MJOLNIR-SSH-SESSION-STARTED ;; esac
case "$last" in *push-branch*) echo '{"remote":"origin","branch":"topic"}' ;; esac
`)
	workspace, err := store.CreateWorkspace("stopped locator")
	liveMust(t, err)
	id := strings.Repeat("d", 32)
	checkout := "/home/dev/checkout"
	template := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "host.test", Os: core.SshHostOsPosix}, Permissions: core.PermissionModeYolo, WorkspacePrefix: ".local/share/hel/workspaces"}
	settings := core.TargetRuntimeSettingsFromTemplate(template)
	// A configured session: a failed one whose target was not lost has a
	// worker to reach.
	config := core.DefaultConfig()
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, filepath.Join(t.TempDir(), "profile"))
	config.Targets["host"] = template
	liveMust(t, config.Save())
	session := store.CheckpointTestSession(id)
	session.WorkspaceID = workspace.ID
	session.TargetTemplateID = "host"
	session.TargetRuntime = &settings
	session.Target = core.TargetLocatorSshBare{Host: "host.test", Workspace: ".local/share/hel/workspaces/" + id}
	session.NoGithubCredentials = true
	session.ProjectDirectory = &checkout
	session.Project = &core.ProjectBundleSnapshot{
		Bundle:           store.LocalBundle(checkout),
		Identities:       map[string]core.RepositoryIdentity{"project": core.RepositoryIdentityLocal{Root: checkout}},
		PlainDirectories: []string{},
	}
	archive := controller.WriteNetworkCheckpointArchive(t.TempDir(), id, 1)
	session.Checkpoint = &archive
	for _, state := range []core.SessionState{core.SessionStateStopped, core.SessionStateLost} {
		session.State = state
		liveMust(t, store.SaveSession(&session))
		backend := NewApiBackend(client.NewSessionControl(noActorBackend{}), nil, stoppedLocatorExports{stoppedExports{record: session}})
		refusesEveryCheckoutRead(t, backend, id, log, string(state))
	}
	session.State = core.SessionStateRunning
	session.LastError, session.LastFailure = nil, nil
	session.UpdatedAt = "2026-12-26T00:00:00Z"
	liveMust(t, store.SaveSession(&session))
	state, changed, err := store.MarkSessionTargetMissingIfCurrent(id, "managed target is missing", "2026-12-26T00:00:01Z", session.UpdatedAt)
	liveMust(t, err)
	if !changed || state != core.SessionStateError {
		t.Fatalf("marking the target missing = %v (changed %v), want Error", state, changed)
	}
	record, err := store.ReadDurableSessionRecord(id)
	liveMust(t, err)
	if record == nil || record.Target == nil {
		t.Fatalf("the failed record = %+v, want it to keep its locator", record)
	}
	backend := NewApiBackend(client.NewSessionControl(noActorBackend{}), nil, stoppedLocatorExports{stoppedExports{record: *record}})
	refusesEveryCheckoutRead(t, backend, id, log, "failed (target missing)")

	session.State = core.SessionStateRunning
	liveMust(t, store.SaveSession(&session))
	session.State = core.SessionStateError
	liveMust(t, store.SaveSession(&session))
	liveMust(t, os.WriteFile(log, nil, 0o600))
	err = testRuntimeStateLoadingTheStore(t).ViewerSessionTerminalInput(t.Context(), id, "shell", client.TerminalInputBytes{Bytes: []byte("ls\n")}, server.SessionTerminalInputIdentity{})
	commands, readErr := os.ReadFile(log)
	liveMust(t, readErr)
	if err == nil || strings.Contains(err.Error(), "has no live target") || len(commands) == 0 {
		t.Errorf("terminal input to a failed session whose target was not lost: got %v after commands %q, want it to reach for the worker", err, commands)
	}
}

func refusesEveryCheckoutRead(t *testing.T, backend ApiBackend, id, log, kind string) {
	t.Helper()
	ctx := t.Context()
	for _, request := range []struct {
		name string
		run  func() error
	}{
		{"diff", func() error {
			_, err := backend.diff(ctx, id, server.DiffOptions{})
			return err
		}},
		{"file read", func() error {
			fetched, err := backend.readFile(ctx, id, "README.md", checkpoint.FetchMode{})
			if err == nil {
				_ = fetched.Close()
			}
			return err
		}},
		{"context file read", func() error {
			_, err := backend.ReadContextFile(ctx, id, "AGENTS.md")
			return err
		}},
		{"branch push", func() error {
			_, err := backend.pushBranch(ctx, id, "topic", &stagingCounter{controlStager: controlStager{staged: new(atomic.Int64)}})
			return err
		}},
		{"new terminal", func() error {
			_, stream, err := testRuntimeStateLoadingTheStore(t).ViewerAttachSessionTerminal(ctx, id, server.SessionTerminalAttach{Cols: 80, Rows: 24}, ctx)
			if err == nil {
				stream.Close()
			}
			return err
		}},
		{"terminal reattach", func() error {
			shell := "shell"
			_, stream, err := testRuntimeStateLoadingTheStore(t).ViewerAttachSessionTerminal(ctx, id, server.SessionTerminalAttach{Cols: 80, Rows: 24, TerminalID: &shell}, ctx)
			if err == nil {
				stream.Close()
			}
			return err
		}},
		{"terminal input", func() error {
			return testRuntimeStateLoadingTheStore(t).ViewerSessionTerminalInput(ctx, id, "shell", client.TerminalInputBytes{Bytes: []byte("ls\n")}, server.SessionTerminalInputIdentity{})
		}},
		{"terminal end", func() error {
			return testRuntimeStateLoadingTheStore(t).ViewerEndSessionTerminal(ctx, id, "shell")
		}},
	} {
		liveMust(t, os.WriteFile(log, nil, 0o600))
		err := request.run()
		commands, readErr := os.ReadFile(log)
		liveMust(t, readErr)
		if err == nil || !strings.Contains(err.Error(), "has no live target") {
			t.Errorf("%s of a %s session that keeps its locator: got %v, want the no-live-target refusal", request.name, kind, err)
		}
		if len(commands) != 0 {
			t.Errorf("%s ran commands on the %s session's target:\n%s", request.name, kind, commands)
		}
	}
}

// A stopped session whose target may hold a checkout no verified recovery
// copy covers has the only complete copy of its work in that checkout, before
// any deferred cleanup ran and after a retry recorded another failure. Patch
// and bundle exports, diffs, file reads and branch pushes all refuse and name
// the checkout, its resource and the host recorded for it (an SSH host named
// "local" too), rather than export a checkpoint that lacks the work or tell
// the person to resume, which runs the same refused cleanup. None of them
// runs a command on the target. A session whose verified copy covers its
// checkout still exports that copy without touching the target (#3121).
func TestAStoppedSessionWhoseCleanupKeptItsCheckoutNamesItInEveryRefusal(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	log := filepath.Join(t.TempDir(), "commands")
	t.Setenv("MJ_TEST_STOPPED_LOCATOR_LOG", log)
	installWindowsOrderingSSH(t, t.TempDir(), `#!/bin/sh
for last; do :; done
printf '%s\n' "$last" >> "$MJ_TEST_STOPPED_LOCATOR_LOG"
case "$last" in *MJOLNIR-SSH-SESSION-STARTED*) echo MJOLNIR-SSH-SESSION-STARTED ;; esac
`)
	workspace, err := store.CreateWorkspace("kept checkout")
	liveMust(t, err)
	id := strings.Repeat("e", 32)
	checkout := "/home/dev/checkout"
	session := store.CheckpointTestSession(id)
	session.WorkspaceID = workspace.ID
	session.State = core.SessionStateStopped
	session.NoGithubCredentials = true
	session.ProjectDirectory = &checkout
	session.Project = &core.ProjectBundleSnapshot{
		Bundle:           store.LocalBundle(checkout),
		Identities:       map[string]core.RepositoryIdentity{"project": core.RepositoryIdentityLocal{Root: checkout}},
		PlainDirectories: []string{},
	}
	ctx := t.Context()
	podman := core.TargetLocatorSshPodman{Host: "host.test", ContainerID: "mj-kept-container", WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
	// The real runtime answers each request, as the daemon does.
	serve := func() ApiBackend {
		liveMust(t, store.SaveSession(&session))
		return NewApiBackend(client.NewSessionControl(noActorBackend{}), nil, delegationExports{testRuntimeStateLoadingTheStore(t)})
	}
	requests := func(backend ApiBackend) []struct {
		name string
		run  func() error
	} {
		return []struct {
			name string
			run  func() error
		}{
			{"patch export", func() error {
				_, err := backend.exportPatch(ctx, id)
				return err
			}},
			{"bundle export", func() error {
				_, err := backend.bundle(ctx, id)
				return err
			}},
			{"diff", func() error {
				_, err := backend.diff(ctx, id, server.DiffOptions{})
				return err
			}},
			{"file read", func() error {
				fetched, err := backend.readFile(ctx, id, "README.md", checkpoint.FetchMode{})
				if err == nil {
					_ = fetched.Close()
				}
				return err
			}},
			{"branch push", func() error {
				_, err := backend.pushBranch(ctx, id, "topic", &stagingCounter{controlStager: controlStager{staged: new(atomic.Int64)}})
				return err
			}},
		}
	}
	// The Podman container is what deferred cleanup keeps today; a bare
	// checkout is kept only on a record an older daemon left.
	for _, kept := range []struct {
		name     string
		target   core.TargetLocator
		template string
		failure  string
		names    []string
	}{
		{"Podman, before cleanup ran", podman, "podman-host", "", []string{"in mj-kept-container on host host.test", "podman-host"}},
		{"Podman, after a retry failed otherwise", podman, "podman-host", "deferred target cleanup failed: database is locked", []string{"in mj-kept-container on host host.test", "podman-host"}},
		{"Podman on an SSH host named local", core.TargetLocatorSshPodman{Host: "local", ContainerID: "mj-kept-container", WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}, "podman-host", "", []string{"in mj-kept-container on host local", "podman-host"}},
		{"legacy bare", core.TargetLocatorSshBare{Host: "dev@host.test", Workspace: ".local/share/hel/workspaces/" + id}, "bare-host", "", []string{"on host host.test", "bare-host"}},
	} {
		session.Target = kept.target
		session.TargetTemplateID = kept.template
		session.LastError, session.LastFailure = nil, nil
		if kept.failure != "" {
			session.SetLastFailure(core.SessionFailureDeferredCleanup, kept.failure)
		}
		for _, request := range requests(serve()) {
			liveMust(t, os.WriteFile(log, nil, 0o600))
			err := request.run()
			commands, readErr := os.ReadFile(log)
			liveMust(t, readErr)
			reason, refused := exportErrorReason(t, err)
			named := refused && strings.Contains(reason, "may hold the only complete copy") && !strings.Contains(reason, "resume it first")
			for _, name := range kept.names {
				named = named && strings.Contains(reason, name)
			}
			if !named || strings.Contains(reason, "/") {
				t.Errorf("%s of a stopped session (%s): got %v, want a refusal naming %q and no path", request.name, kept.name, err, kept.names)
			}
			if len(commands) != 0 {
				t.Errorf("%s ran commands on the kept target (%s):\n%s", request.name, kept.name, commands)
			}
		}
	}

	// A verified recovery copy covers the checkout: the exports rebuild the
	// work from it, the checkout reads get the ordinary refusal, and none
	// addresses the target. Its origin is a repository on disk, so nothing
	// reaches a network either.
	archive := localGitCheckpointArchive(t, id)
	session.Target = podman
	session.TargetTemplateID = "podman-host"
	session.Checkpoint = &archive
	session.LastError, session.LastFailure = nil, nil
	liveMust(t, os.WriteFile(log, nil, 0o600))
	backend := serve()
	patch, err := backend.exportPatch(ctx, id)
	if err != nil {
		t.Errorf("the patch export of a session with a verified recovery copy: %v", err)
	} else if text := string(patch.Bytes); !strings.Contains(text, "+++ b/kept.txt") || !strings.Contains(text, "+edited after the commit") {
		t.Errorf("the patch export lacks the checkpoint's work:\n%s", text)
	}
	bundle, err := backend.bundle(ctx, id)
	if err != nil {
		t.Errorf("the bundle export of a session with a verified recovery copy: %v", err)
	} else if bundle.Repository != "project" || !bytes.HasPrefix(bundle.Bytes, []byte("# v2 git bundle")) {
		t.Errorf("the bundle export is not the checkpoint's: repository %q, %d bytes", bundle.Repository, len(bundle.Bytes))
	}
	for _, request := range requests(backend)[2:] {
		if err := request.run(); err == nil || !strings.Contains(err.Error(), "has no live target") {
			t.Errorf("%s of a session with a verified recovery copy: got %v, want the no-live-target refusal", request.name, err)
		}
	}
	commands, err := os.ReadFile(log)
	liveMust(t, err)
	if len(commands) != 0 {
		t.Errorf("requests for a session with a verified recovery copy ran commands on its target:\n%s", commands)
	}
}

// localGitCheckpointArchive writes a verified checkpoint of a checkout whose
// origin is a bare repository on disk: one commit beyond the pushed base
// (kept.txt) and an unstaged edit of that file.
func localGitCheckpointArchive(t *testing.T, sessionID string) core.CheckpointMetadata {
	t.Helper()
	temp := t.TempDir()
	origin := filepath.Join(temp, "origin.git")
	liveMust(t, os.MkdirAll(origin, 0o777))
	store.TestGit(origin, []string{"init", "--bare", "--initial-branch=main"})
	work := filepath.Join(temp, "work")
	store.TestGit(temp, []string{"clone", origin, work})
	identity := []string{"-c", "user.name=test", "-c", "user.email=test@example.com"}
	liveMust(t, os.WriteFile(filepath.Join(work, "base.txt"), []byte("base\n"), 0o666))
	store.TestGit(work, []string{"add", "base.txt"})
	store.TestGit(work, append(identity, "commit", "-m", "base"))
	store.TestGit(work, []string{"push", "-u", "origin", "main"})
	base := store.TestGit(work, []string{"rev-parse", "HEAD"})
	store.TestGit(work, []string{"checkout", "-b", "feature/kept"})
	liveMust(t, os.WriteFile(filepath.Join(work, "kept.txt"), []byte("committed\n"), 0o666))
	store.TestGit(work, []string{"add", "kept.txt"})
	store.TestGit(work, append(identity, "commit", "-m", "session commit"))
	liveMust(t, os.WriteFile(filepath.Join(work, "kept.txt"), []byte("committed\nedited after the commit\n"), 0o666))
	captured, err := checkpoint.CaptureSessionSnapshot(checkpoint.SystemGit{}, []checkpoint.RepositoryInput{{
		ID:             "project",
		Checkout:       work,
		Ownership:      checkpoint.CheckoutOwnershipManaged(),
		OriginOverride: &origin,
		PackPath:       filepath.Join(temp, "origin.pack"),
		Exclusions:     checkpoint.ExclusionSource{Kind: checkpoint.ExclusionSourceOrigin},
	}}, checkpoint.SessionCaptureConsent{Repositories: map[string]checkpoint.CaptureConsent{"project": {}}})
	liveMust(t, err)
	snapshot, ok := captured.Repositories["project"]
	if !ok {
		t.Fatal("the capture holds no project repository")
	}
	branch := "feature/kept"
	delta := snapshot.Metadata
	repository := checkpoint.RepositorySnapshot{
		Metadata: core.RepositoryMetadata{
			ID:                  "project",
			RelativeDestination: "project",
			Origin:              origin,
			PushURLs:            []string{},
			BaseCommit:          base,
			HeadCommit:          snapshot.Metadata.Head.Commit,
			Branch:              &branch,
			SavedRefs:           map[string]string{},
			StashStack:          []core.SavedStashEntry{},
			OriginDelta:         &delta,
		},
		OriginDeltaPack: snapshot.Pack,
		CommittedBundle: []byte{},
		StagedPatch:     []byte{},
		UnstagedPatch:   []byte{},
		UntrackedTar:    []byte{},
		LinkedWorktrees: []checkpoint.LinkedWorktreeSnapshot{},
	}
	input := controller.CheckpointArchiveInput(sessionID, 1, []checkpoint.RepositorySnapshot{repository}, []core.NativeArtifact{})
	return controller.WriteCheckpointArchiveInput(t.TempDir(), sessionID, input)
}

// A failed session whose machine was removed from the configuration keeps
// its locator for Resume, and the host name it records may now belong to
// another machine. Patch and bundle exports read its checkpoint, and git
// status, the working context, diffs, file reads, context-file reads, branch
// pushes and the session terminal's shell are refused, none of them running
// a command on that host. Whether the machine is configured is read when a
// request asks, not stored, so adding the machine back makes the same
// session's checkout readable again (#3152).
func TestAFailedSessionReadsNoCheckoutWhileItsMachineIsRemovedFromConfiguration(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	log := filepath.Join(t.TempDir(), "commands")
	t.Setenv("MJ_TEST_STOPPED_LOCATOR_LOG", log)
	installWindowsOrderingSSH(t, t.TempDir(), `#!/bin/sh
for last; do :; done
printf '%s\n' "$last" >> "$MJ_TEST_STOPPED_LOCATOR_LOG"
case "$last" in *MJOLNIR-SSH-SESSION-STARTED*) echo MJOLNIR-SSH-SESSION-STARTED ;; esac
`)
	workspace, err := store.CreateWorkspace("removed machine")
	liveMust(t, err)
	id := strings.Repeat("f", 32)
	checkout := "/home/dev/checkout"
	machine, err := core.NewMachineID("builder")
	liveMust(t, err)
	connection := core.SshConnection{Host: "host.test", Os: core.SshHostOsPosix}
	template := core.TargetTemplateSshBare{SSH: connection, Permissions: core.PermissionModeYolo, WorkspacePrefix: ".local/share/hel/workspaces"}
	profile := filepath.Join(t.TempDir(), "profile")
	configure := func(configured bool) {
		config := core.DefaultConfig()
		config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, profile)
		// Removing a machine removes the runtimes on it.
		if configured {
			config.Machines[machine] = core.MachineSsh{SSH: connection, WorkspacePrefix: ".local/share/hel/workspaces"}
			config.Targets["host"] = template
		}
		liveMust(t, config.Save())
	}
	settings := core.TargetRuntimeSettingsFromTemplate(template)
	session := store.CheckpointTestSession(id)
	session.WorkspaceID = workspace.ID
	session.State = core.SessionStateError
	session.SetLastFailure("", "the worker stopped answering")
	session.TargetTemplateID = "host"
	session.MachineID = &machine
	session.TargetRuntime = &settings
	session.Target = core.TargetLocatorSshBare{Host: "host.test", Workspace: ".local/share/hel/workspaces/" + id}
	session.NoGithubCredentials = true
	session.ProjectDirectory = &checkout
	session.Project = &core.ProjectBundleSnapshot{
		Bundle:           store.LocalBundle(checkout),
		Identities:       map[string]core.RepositoryIdentity{"project": core.RepositoryIdentityLocal{Root: checkout}},
		PlainDirectories: []string{},
	}
	archive := localGitCheckpointArchive(t, id)
	session.Checkpoint = &archive
	liveMust(t, store.SaveSession(&session))
	ctx := t.Context()
	serve := func() ApiBackend {
		return NewApiBackend(client.NewSessionControl(noActorBackend{}), nil, delegationExports{testRuntimeStateLoadingTheStore(t)})
	}

	configure(false)
	liveMust(t, os.WriteFile(log, nil, 0o600))
	backend := serve()
	patch, err := backend.exportPatch(ctx, id)
	if err != nil {
		t.Errorf("the patch export of a failed session whose machine was removed: %v", err)
	} else if text := string(patch.Bytes); !strings.Contains(text, "+++ b/kept.txt") || !strings.Contains(text, "+edited after the commit") {
		t.Errorf("the patch export lacks the checkpoint's work:\n%s", text)
	}
	bundle, err := backend.bundle(ctx, id)
	if err != nil {
		t.Errorf("the bundle export of a failed session whose machine was removed: %v", err)
	} else if bundle.Repository != "project" || !bytes.HasPrefix(bundle.Bytes, []byte("# v2 git bundle")) {
		t.Errorf("the bundle export is not the checkpoint's: repository %q, %d bytes", bundle.Repository, len(bundle.Bytes))
	}
	_, statusErr := backend.SessionGitStatus(ctx, id)
	_, workingErr := backend.SessionWorkingContext(ctx, id)
	for name, err := range map[string]error{"git status": statusErr, "working context": workingErr} {
		if err == nil || !strings.Contains(err.Error(), "has no live target") {
			t.Errorf("%s of a failed session whose machine was removed: got %v, want the no-live-target refusal", name, err)
		}
	}
	commands, err := os.ReadFile(log)
	liveMust(t, err)
	if len(commands) != 0 {
		t.Errorf("requests for a failed session whose machine was removed ran commands on its old host:\n%s", commands)
	}
	refusesEveryCheckoutRead(t, backend, id, log, "failed (machine removed)")

	configure(true)
	liveMust(t, os.WriteFile(log, nil, 0o600))
	backend = serve()
	_, err = backend.diff(ctx, id, server.DiffOptions{})
	commands, readErr := os.ReadFile(log)
	liveMust(t, readErr)
	if (err != nil && strings.Contains(err.Error(), "has no live target")) || len(commands) == 0 {
		t.Errorf("a diff after the machine was added back: got %v after commands %q, want it to reach the session's host", err, commands)
	}
}
