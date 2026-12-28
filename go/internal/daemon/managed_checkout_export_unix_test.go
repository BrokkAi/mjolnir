//go:build !windows

package daemon

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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
		liveMust(t, store.RegisterSubagentWithStartup(&own, &relation, nil, nil, &category, true))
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
    if [ "$MJ_TEST_ENGINE" = present ]; then echo "$MJ_TEST_LISTING"; else echo "[]"; fi ;;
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
			t.Setenv("MJ_TEST_LISTING", string(podmanTestListing(s.Target.(core.TargetLocatorLocalPodman).ContainerID, id, "running")))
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

// The check of a failed session's target is background work on the session:
// a lifecycle that arrives cancels it and waits only for it to leave, so
// neither the lifecycle nor a daemon handoff waits for a host that does not
// answer, and the check holds no upgrade admission. The write is different:
// it holds upgrade admission, a lifecycle that arrives during it waits for
// it, and the session stays held until it returns even after the read that
// asked has gone, so no Resume starts while the write is queued.
func TestMissingTargetObservationYieldsToALifecycleButNotDuringItsWrite(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	config := runtimeTestConfig()
	config.Bundles["project"] = store.LocalBundle(t.TempDir())
	_, config.Targets["local"] = upgradeTestTarget(t, "observed-session")
	resumeMust(t, config.Save())
	ids := []string{"stalled-check", "lifecycle-during-write", "caller-leaves-during-write"}
	for _, id := range ids {
		session := store.TestSession(id, "project")
		session.Target, _ = upgradeTestTarget(t, id)
		session.State = core.SessionStateError
		resumeMust(t, store.SaveSession(&session))
	}
	state := testRuntimeStateLoadingTheStore(t)
	gate := state.sessionGate()

	const label = "missing target observation"
	admitted := func() bool {
		for _, active := range core.UpgradeGate().ActiveLabels() {
			if strings.HasPrefix(active, label) {
				return true
			}
		}
		return false
	}
	held := func(id string) bool {
		admission, refusal := gate.TryEnterForeground(id, "test", core.LifecycleOriginAutomatic)
		if refusal != nil {
			return true
		}
		admission.Release()
		return false
	}
	lifecycle := func(id string) <-chan *core.ForegroundAdmission {
		entered := make(chan *core.ForegroundAdmission, 1)
		go func() {
			admission, err := gate.EnterForeground(t.Context(), id, "Resume", core.LifecycleOriginPerson, new(atomic.Bool), core.ProcessExecutor{})
			resumeMust(t, err)
			entered <- admission
		}()
		return entered
	}
	waitFree := func(id string) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for held(id) {
			if time.Now().After(deadline) {
				t.Fatalf("%s stayed held", id)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	loss := func(id string) core.SessionFailureKind {
		stored, err := store.ReadDurableSessionRecord(id)
		resumeMust(t, err)
		return stored.PlacementLoss
	}
	notYet := func(entered <-chan *core.ForegroundAdmission, what string) {
		t.Helper()
		select {
		case admission := <-entered:
			admission.Release()
			t.Fatalf("a lifecycle entered %s", what)
		case <-time.After(200 * time.Millisecond):
		}
	}

	// A lifecycle that arrives while the check stalls cancels it, enters once
	// it has left, and finds nothing written, even though the check then
	// answered that the target is gone.
	checking := make(chan struct{})
	stalled := func(cancelled *atomic.Bool, _ *controller.Controller) (bool, error) {
		close(checking)
		for !cancelled.Load() {
			time.Sleep(time.Millisecond)
		}
		return true, nil
	}
	unwritten := func(string, string, string) (bool, error) {
		t.Error("a cancelled check wrote its result")
		return false, nil
	}
	returned := make(chan bool, 1)
	go func() { returned <- state.observeTargetWith(t.Context(), ids[0], stalled, unwritten) }()
	<-checking
	if admitted() {
		t.Error("the target check holds upgrade admission")
	}
	entered := lifecycle(ids[0])
	select {
	case admission := <-entered:
		admission.Release()
	case <-time.After(10 * time.Second):
		t.Fatal("a lifecycle waited for a stalled target check")
	}
	if <-returned || loss(ids[0]) != "" {
		t.Error("a check a lifecycle cancelled recorded the loss")
	}

	// A lifecycle that arrives during the write waits for it.
	writing, written := make(chan struct{}), make(chan struct{})
	gone := func(*atomic.Bool, *controller.Controller) (bool, error) { return true, nil }
	blockedMark := func(sessionID, updatedAt, observed string) (bool, error) {
		close(writing)
		<-written
		if !admitted() {
			t.Error("the missing-target write holds no upgrade admission")
		}
		return store.MarkErrorTargetMissingIfCurrent(sessionID, updatedAt, observed)
	}
	go func() { returned <- state.observeTargetWith(t.Context(), ids[1], gone, blockedMark) }()
	<-writing
	entered = lifecycle(ids[1])
	notYet(entered, "while the missing-target write was running")
	close(written)
	(<-entered).Release()
	if !<-returned || loss(ids[1]) != core.SessionFailureTargetMissing {
		t.Error("the write a lifecycle waited for was not recorded")
	}

	// The session stays held through the write after the caller has gone.
	writing, written = make(chan struct{}), make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	go func() { returned <- state.observeTargetWith(ctx, ids[2], gone, blockedMark) }()
	<-writing
	cancel()
	if <-returned {
		t.Error("a read that left reports a recorded loss")
	}
	if !held(ids[2]) {
		t.Fatal("the session was released while its missing-target write was still running")
	}
	close(written)
	waitFree(ids[2])
	if admitted() {
		t.Error("the write kept its upgrade admission")
	}
	if loss(ids[2]) != core.SessionFailureTargetMissing {
		t.Error("the write of a caller that left was not recorded")
	}
}

// Resolving the export layout can fail before any worker command runs. That
// failure looks for the target too: patch and bundle exports of a session
// whose container is gone fall back to its recovery copy, and the checkout
// reads get the refusal of a session without a checkout.
func TestALayoutFailureFindsAMissingTarget(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	// The engine answers and lists no container: every container is gone.
	core.InstallScriptOnlyFake(dir, "podman", `#!/bin/sh
case "$1 $2" in
"container ls") echo "[]" ;;
*) exit 125 ;;
esac
`)
	config := runtimeTestConfig()
	config.Bundles["project"] = store.LocalBundle(dir)
	_, config.Targets["local"] = upgradeTestTarget(t, "layout-failure")
	resumeMust(t, config.Save())
	workspace, err := store.CreateWorkspace("layout failure")
	resumeMust(t, err)
	ctx := t.Context()
	requests := []struct {
		name    string
		exports bool
		run     func(ApiBackend, string) error
	}{
		{"patch export", true, func(backend ApiBackend, id string) error {
			patch, err := backend.exportPatch(ctx, id)
			if err == nil && !strings.Contains(string(patch.Bytes), "+++ b/kept.txt") {
				return fmt.Errorf("the patch lacks the recovery copy's work:\n%s", patch.Bytes)
			}
			return err
		}},
		{"bundle export", true, func(backend ApiBackend, id string) error {
			bundle, err := backend.bundle(ctx, id)
			if err == nil && !strings.HasPrefix(string(bundle.Bytes), "# v2 git bundle") {
				return fmt.Errorf("the bundle is not the recovery copy's: %d bytes", len(bundle.Bytes))
			}
			return err
		}},
		{"diff", false, func(backend ApiBackend, id string) error {
			_, err := backend.diff(ctx, id, server.DiffOptions{})
			return err
		}},
		{"context file read", false, func(backend ApiBackend, id string) error {
			_, err := backend.ReadContextFile(ctx, id, "AGENTS.md")
			return err
		}},
		{"branch push", false, func(backend ApiBackend, id string) error {
			_, err := backend.pushBranch(ctx, id, "topic", &stagingCounter{controlStager: controlStager{staged: new(atomic.Int64)}})
			return err
		}},
	}
	for i, request := range requests {
		id := fmt.Sprintf("%032x", i+0x3213)
		session := store.CheckpointTestSession(id)
		session.WorkspaceID = workspace.ID
		session.State = core.SessionStateError
		session.NoGithubCredentials = true
		// A project directory with no parent: the layout cannot be resolved.
		root := "/"
		session.ProjectDirectory = &root
		session.Project = &core.ProjectBundleSnapshot{
			Bundle:           store.LocalBundle(root),
			Identities:       map[string]core.RepositoryIdentity{"project": core.RepositoryIdentityLocal{Root: root}},
			PlainDirectories: []string{},
		}
		session.Target, _ = upgradeTestTarget(t, id)
		session.TargetTemplateID = "local"
		archive := localGitCheckpointArchive(t, id)
		session.Checkpoint = &archive
		resumeMust(t, store.SaveSession(&session))
		if _, err := exportLayout(ctx, id); err == nil || !strings.Contains(err.Error(), "no parent") {
			t.Fatalf("the layout of a project directory with no parent: %v", err)
		}
		backend := NewApiBackend(client.NewSessionControl(noActorBackend{}), nil, delegationExports{testRuntimeStateLoadingTheStore(t)})
		err := request.run(backend, id)
		switch {
		case request.exports && err != nil:
			t.Errorf("%s of a session whose container is gone: %v, want its recovery copy", request.name, err)
		case !request.exports && (err == nil || !strings.Contains(err.Error(), "has no live target")):
			t.Errorf("%s of a session whose container is gone: %v, want the no-live-target refusal", request.name, err)
		}
		stored, err := store.ReadDurableSessionRecord(id)
		resumeMust(t, err)
		if stored == nil || stored.PlacementLoss != core.SessionFailureTargetMissing || stored.State != core.SessionStateError {
			t.Errorf("%s: the session after the request is not an Error with its target recorded missing: %v", request.name, stored != nil && stored.State == core.SessionStateError)
		}
	}
}
