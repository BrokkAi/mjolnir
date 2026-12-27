//go:build !windows

package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// The local worker wrapper uses a POSIX shell to run the real worker diff.
func TestManagedCheckoutBorrowerExports(t *testing.T) {
	if !inIsolatedLiveParentTest(t, "managed_checkout_borrower_exports") {
		return
	}
	installIsolatedWriter(t)
	enableFencedWorkerFixture(t)
	for i, makeSession := range []func(string, string) core.SessionRecord{controller.ManagedCloneSession, controller.ManagedWorktreeSession} {
		repo := controller.CommittedRepository(t)
		if i > 0 {
			liveMust(t, os.WriteFile(filepath.Join(repo, "before.txt"), []byte("already present\n"), 0644))
			store.TestGit(repo, []string{"add", "before.txt"})
			store.TestGit(repo, []string{"-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "-m", "independent base"})
		}
		owner := makeSession(repo, fmt.Sprintf("%032x", i+1))
		root := owner.ManagedWorktree.WorktreeRoot
		owner.State = core.SessionStateRunning
		owner.Subagents = &core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir, Orchestrators: true}
		owner.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(t.TempDir(), owner.ID)}
		liveMust(t, store.SaveSession(&owner))
		liveMust(t, os.WriteFile(filepath.Join(root, "new.txt"), []byte("committed\n"), 0644))
		store.TestGit(root, []string{"add", "new.txt"})
		store.TestGit(root, []string{"-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "-m", "session"})
		liveMust(t, os.WriteFile(filepath.Join(root, "nested", "file.txt"), []byte("edited\n"), 0644))
		c, err := controller.ControllerLoad()
		liveMust(t, err)
		c.Config.Profiles["codex"] = loggedInCodexProfile(t, t.TempDir())
		id := owner.ID
		var want [3]string
		for _, role := range []string{"owner", "child", "grandchild"} {
			if role != "owner" {
				child, err := c.RegisterSubagent(sessiontypes.RegisterSubagentRequest{
					Kind: core.SubagentKindWorker, ParentSessionID: id, TaskName: role,
					Orchestrator: role == "child", ProfileID: "codex", WorkingDirectory: root,
					InitialPrompt: "test", RequestKey: id, Category: "straightforward",
				})
				liveMust(t, err)
				id = child.ChildSessionID
				layout, err := c.SessionExportLayout(id, core.ProcessExecutor{})
				liveMust(t, err)
				repos, err := c.LiveSyncRepositories(id, core.ProcessExecutor{})
				liveMust(t, err)
				if layout.ManagedWorktree != nil || len(repos) != 1 || repos[0].OriginOverride != nil {
					t.Fatalf("borrower owns checkout: %+v %+v", layout, repos)
				}
			}
			record := liveDurableSession(t, id)
			workerRoot := record.Target.(core.TargetLocatorLocalBare).WorkerRoot
			liveMust(t, os.MkdirAll(workerRoot, 0755))
			core.InstallScriptOnlyFake(workerRoot, "hel", `MJ_TEST_FENCE_COMMAND=1 exec "$MJ_TEST_FENCE_WORKER" -test.run=^TestFencedWorkerFixture$ -- "$@"`)
			api := NewApiBackend(client.SessionControl{}, nil, stoppedExports{record: record})
			diff, err := api.diff(t.Context(), id, server.DiffOptions{})
			liveMust(t, err)
			summary, err := api.diff(t.Context(), id, server.DiffOptions{JSON: true})
			liveMust(t, err)
			patch, err := api.exportPatch(t.Context(), id)
			liveMust(t, err)
			got := [3]string{diff, summary, string(patch.Bytes)}
			if role == "owner" {
				want = got
				for _, output := range got {
					if strings.Contains(output, "before.txt") || !strings.Contains(output, "new.txt") || !strings.Contains(output, "nested/file.txt") {
						t.Fatal(output)
					}
				}
			} else if got != want {
				t.Fatalf("%s exports %q, want %q", role, got, want)
			}
		}

		// A sub-agent with a worktree of its own compares with its own base,
		// not its parent's.
		liveMust(t, os.WriteFile(filepath.Join(repo, "own-base.txt"), []byte("in the child's base\n"), 0644))
		store.TestGit(repo, []string{"add", "own-base.txt"})
		store.TestGit(repo, []string{"-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "-m", "child base"})
		own := makeSession(repo, fmt.Sprintf("%032x", i+0x10))
		own.State = core.SessionStateRunning
		own.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(t.TempDir(), own.ID)}
		category := "subtle"
		unavailable := core.UnavailableSpawnWorktree("test")
		relation := core.SubagentRecord{
			TaskType: &category, SpawnWorktree: &unavailable, Kind: core.SubagentKindWorker,
			ChildSessionID: own.ID, ParentSessionID: owner.ID, TaskName: "own", ProfileID: "codex",
			WorkingDirectory: own.ManagedWorktree.WorktreeRoot, InitialPrompt: "test", RequestKey: own.ID,
		}
		liveMust(t, store.RegisterSubagentWithStartupAdmitted(&own, &relation, nil, nil, &category, true, nil, ""))
		liveMust(t, os.WriteFile(filepath.Join(own.ManagedWorktree.WorktreeRoot, "own.txt"), []byte("child work\n"), 0644))
		c, err = controller.ControllerLoad()
		liveMust(t, err)
		layout, err := c.SessionExportLayout(own.ID, core.ProcessExecutor{})
		liveMust(t, err)
		if layout.ManagedWorktree == nil || layout.BaseWorktree == nil ||
			layout.BaseWorktree.WorktreeRoot != own.ManagedWorktree.WorktreeRoot ||
			*layout.BaseWorktree.BaseCommit != *own.ManagedWorktree.BaseCommit ||
			*layout.BaseWorktree.BaseCommit == *owner.ManagedWorktree.BaseCommit {
			t.Fatalf("own worktree layout: %+v", layout)
		}
		record := liveDurableSession(t, own.ID)
		workerRoot := record.Target.(core.TargetLocatorLocalBare).WorkerRoot
		liveMust(t, os.MkdirAll(workerRoot, 0755))
		core.InstallScriptOnlyFake(workerRoot, "hel", `MJ_TEST_FENCE_COMMAND=1 exec "$MJ_TEST_FENCE_WORKER" -test.run=^TestFencedWorkerFixture$ -- "$@"`)
		api := NewApiBackend(client.SessionControl{}, nil, stoppedExports{record: record})
		diff, err := api.diff(t.Context(), own.ID, server.DiffOptions{})
		liveMust(t, err)
		if !strings.Contains(diff, "own.txt") || strings.Contains(diff, "own-base.txt") || strings.Contains(diff, "new.txt") {
			t.Fatalf("own worktree diff: %s", diff)
		}
	}
}

// An Error session has no relay to notice when the container disappears.
// A failed git read alone cannot distinguish that from an engine outage.
func TestMissingTargetAfterSessionError(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	core.InstallScriptOnlyFake(dir, "podman", `#!/bin/sh
[ "$MJ_TEST_ENGINE" != offline ] || exit 125
case "$1 $2" in
"container ls")
    if [ "$MJ_TEST_ENGINE" = present ]; then echo "abc $MJ_TEST_NAME|running"; fi ;;
"container inspect"|"inspect "*) echo running ;;
*) exit 125 ;;
esac
`)
	config := runtimeTestConfig()
	config.Bundles["project"] = store.LocalBundle(dir)
	_, config.Targets["local"] = upgradeTestTarget(t, "later-session")
	resumeMust(t, config.Save())
	detail := "worker failed"
	for _, id := range []string{"later-session", "legacy-session", "diff-session"} {
		s := store.TestSession(id, "project")
		s.Target, _ = upgradeTestTarget(t, id)
		if id == "later-session" {
			t.Setenv("MJ_TEST_NAME", s.Target.(core.TargetLocatorLocalPodman).ContainerID)
		}
		s.State = core.SessionStateError
		s.LastError = &detail
		resumeMust(t, store.SaveSession(&s))
	}
	state := testRuntimeStateLoadingTheStore(t)
	probe := func(id, engine string, want core.SessionFailureKind) {
		t.Helper()
		t.Setenv("MJ_TEST_ENGINE", engine)
		_, found, err := state.SessionGitStatus(t.Context(), id)
		resumeMust(t, err)
		if !found {
			t.Fatal("session not found")
		}
		db, err := store.LoadState()
		resumeMust(t, err)
		cached := withOwner(state, func(owner *runtimeStateOwner) core.SessionRecord {
			return *owner.controller().State.Sessions.GetShared(id)
		})
		for source, s := range map[string]core.SessionRecord{"controller": cached, "store": *db.Sessions.GetShared(id)} {
			if s.State != core.SessionStateError || s.LastError == nil || *s.LastError != detail || s.PlacementLoss != want || s.HasLiveCheckout(&core.Config{}) != (want == "") {
				t.Errorf("%s %s %s: state=%s error=%v loss=%q live=%t, want Error with original failure and loss=%q", id, engine, source, s.State, s.LastError, s.PlacementLoss, s.HasLiveCheckout(&core.Config{}), want)
			}
		}
	}
	probe("later-session", "present", "")
	probe("later-session", "offline", "")
	probe("later-session", "gone", core.SessionFailureTargetMissing)
	probe("legacy-session", "gone", core.SessionFailureTargetMissing)

	// A diff runs the worker in the container. Its failure finds the
	// container gone, and the diff is refused as for any session without a
	// checkout instead of failing with the command's error.
	api := NewApiBackend(state.sessionManager.Client(), noSessionStates, delegationExports{state})
	_, err := api.diff(t.Context(), "diff-session", server.DiffOptions{})
	if err == nil || !server.IsCallerFailure(err) || !strings.Contains(err.Error(), "has no live target") {
		t.Fatalf("diff of a session whose container is gone: %v, want the no-live-target refusal", err)
	}
	record, _, _ := state.CheckoutRecord("diff-session")
	if record.PlacementLoss != core.SessionFailureTargetMissing || record.State != core.SessionStateError {
		t.Fatalf("diff-session after the diff: state=%s loss=%q", record.State, record.PlacementLoss)
	}
}
