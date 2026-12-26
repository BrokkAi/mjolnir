//go:build !windows

package daemon

import (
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
func (s stoppedLocatorExports) StoppedCheckoutKept(_ context.Context, id string) (bool, error) {
	loaded, err := controller.ControllerLoad()
	if err != nil {
		return false, err
	}
	session, found := loaded.State.Sessions.Get(id)
	if !found {
		return false, errors.New("session is missing")
	}
	return loaded.StoppedCheckoutKept(&session)
}

// A stopped session keeps its locator while cleanup of its target is
// deferred, and a lost one keeps the locator of a removed host or a missing
// target. Patch and bundle exports of either read its verified checkpoint, so a diff,
// a file read, a context-file read and a branch push are refused the same
// way, and none of them runs a command on the target it left (#3104, #3120).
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
	template := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "host.test", Os: core.SshHostOsPosix}, WorkspacePrefix: ".local/share/hel/workspaces"}
	settings := core.TargetRuntimeSettingsFromTemplate(template)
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
		refusesEveryCheckoutRead(t, backend, id, log, state)
	}
}

func refusesEveryCheckoutRead(t *testing.T, backend ApiBackend, id, log string, state core.SessionState) {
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
	} {
		liveMust(t, os.WriteFile(log, nil, 0o600))
		err := request.run()
		commands, readErr := os.ReadFile(log)
		liveMust(t, readErr)
		if err == nil || !strings.Contains(err.Error(), "has no live target") {
			t.Errorf("%s of a %s session that keeps its locator: got %v, want the no-live-target refusal", request.name, state, err)
		}
		if len(commands) != 0 {
			t.Errorf("%s ran commands on the %s session's target:\n%s", request.name, state, commands)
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

	// A verified recovery copy covers the checkout: the exports read it, the
	// checkout reads get the ordinary refusal, and none addresses the target.
	archive := controller.WriteNetworkCheckpointArchive(t.TempDir(), id, 1)
	session.Target = podman
	session.TargetTemplateID = "podman-host"
	session.Checkpoint = &archive
	session.LastError, session.LastFailure = nil, nil
	liveMust(t, os.WriteFile(log, nil, 0o600))
	for _, request := range requests(serve()) {
		err := request.run()
		if err != nil && strings.Contains(err.Error(), "may hold") {
			t.Errorf("%s of a session with a verified recovery copy named a kept checkout: %v", request.name, err)
		}
		switch request.name {
		case "bundle export":
			// The fixture's checkpoint has no commits, so reaching this
			// refusal shows the bundle was made from the checkpoint.
			if err == nil || !strings.Contains(err.Error(), "no commits beyond the session base") {
				t.Errorf("the bundle export of a session with a verified recovery copy did not read it: %v", err)
			}
		case "diff", "file read", "branch push":
			if err == nil || !strings.Contains(err.Error(), "has no live target") {
				t.Errorf("%s of a session with a verified recovery copy: got %v, want the no-live-target refusal", request.name, err)
			}
		}
	}
	commands, err := os.ReadFile(log)
	liveMust(t, err)
	if len(commands) != 0 {
		t.Errorf("requests for a session with a verified recovery copy ran commands on its target:\n%s", commands)
	}
}
