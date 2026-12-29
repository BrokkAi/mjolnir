package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestIdleParkedAdmissionDefersForInput(t *testing.T) {
	isolateTestStore(t)
	state := testRuntimeState(t)
	release := state.HoldSessionInput("child")
	defer release()
	start := lifecycleStartRequest("", nil, nil)
	start.origin = core.LifecycleOriginAutomatic
	start.idleAutoSuspend = true
	_, err := state.admitPreparedLifecycle(t.Context(), "child", lifecycleKindSuspend, start, nil, closeTestWaiter(make(chan struct{})))
	var deferred *idleAutoSuspendDeferred
	if !errors.As(err, &deferred) {
		t.Fatalf("admission = %v, want deferral", err)
	}
}

func TestIdleParkedParentSuspendCancelsAndDoesNotJoin(t *testing.T) {
	isolateTestStore(t)
	state := testRuntimeState(t)
	ctx, cancel := context.WithTimeout(t.Context(), closeTestTimeout)
	defer cancel()
	started := make(chan struct{})
	start := lifecycleStartRequest("", nil, nil)
	start.origin = core.LifecycleOriginAutomatic
	start.idleAutoSuspend = true
	idle, err := state.admitPreparedLifecycle(ctx, "child", lifecycleKindSuspend, start, nil, func(ctx context.Context, _ *RuntimeState, _ string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
		close(started)
		if err := core.WaitUntilCancelled(ctx, control.Cancelled); err != nil {
			return nil, err
		}
		return nil, core.OperationCancelled("idle cancelled")
	})
	if err != nil {
		t.Fatal(err)
	}
	<-started
	ran := make(chan struct{})
	parent, err := state.startOrJoinLifecycle(ctx, "child", lifecycleKindSuspend, func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
		close(ran)
		return daemonLifecycleResultDone{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runtimeStateWaitLifecycleResult(ctx, parent); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ran:
	case <-time.After(time.Second):
		t.Fatal("parent joined idle attempt")
	}
	if _, err := waitStartedLifecycle(ctx, idle); err == nil {
		t.Fatal("idle attempt was not cancelled")
	}
}

func TestIdleParkedNoticeRetriesAfterParentResumes(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	parent := runtimeTestSession("parent", "default", core.SessionStateRunning)
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	child := runtimeTestSession("child", "default", core.SessionStateParked)
	child.Target = core.TargetLocatorLocalBare{WorkerRoot: unstartedLocalBareRoot(child.ID)}
	child.UpdatedAt = core.FormatChronoRFC3339(time.Now().Add(-25 * time.Hour))
	resumeRegisterSubagent(t, &child, runtimeTestSubagent(child.ID, parent.ID), true)
	if err := store.SaveParkedSubagentSession(&child, child.UpdatedAt); err != nil {
		t.Fatal(err)
	}
	parent.State = core.SessionStateStopped
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	sweeper := idleParkedSuspender{state: state}
	c := idleParkedCandidate{id: "child", parentID: parent.ID, taskName: "task", episode: child.UpdatedAt}
	key := core.SubagentAutoSuspendBlockedKey(c.parentID, c.id, c.episode)
	disposition, err := sweeper.notifyParent(t.Context(), c, key, "untracked file", time.Now())
	if err != nil || disposition != store.IdleAutoSuspendNoticeParentSuspended {
		t.Fatalf("suspended parent: %v, %v", disposition, err)
	}
	exists, err := store.MailboxEventExists(key)
	if err != nil || exists {
		t.Fatalf("premature notice: %v, %v", exists, err)
	}
	parent.State = core.SessionStateRunning
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	disposition, err = sweeper.notifyParent(t.Context(), c, key, "untracked file", time.Now())
	if err != nil || disposition != store.IdleAutoSuspendNoticeEnqueued {
		t.Fatalf("resumed parent: %v, %v", disposition, err)
	}
	exists, err = store.MailboxEventExists(key)
	if err != nil || !exists {
		t.Fatalf("missing notice: %v, %v", exists, err)
	}
}

func TestIdleParkedFailedCheckpointRestoresEpisode(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	workspace, err := store.CreateWorkspace("Idle checkpoint rollback")
	if err != nil {
		t.Fatal(err)
	}
	const parentID = "77777777777777777777777777777777"
	const childID = "88888888888888888888888888888888"
	config := core.DefaultConfig()
	config.Targets["local"] = core.TargetTemplateLocalBare{}
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, filepath.Join(core.CurrentDataLayout().Root(), "profile"))
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	parent := runtimeTestSession(parentID, workspace.ID, core.SessionStateRunning)
	resumeSaveSession(t, &parent)
	root := core.ShortTempDir(t)
	workerRoot := filepath.Join(root, childID)
	project := filepath.Join(root, "project")
	if err := os.Mkdir(workerRoot, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(project, 0700); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "--initial-branch=main", project}, {"-C", project, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "initial"}} {
		result, err := core.Capture(t.Context(), exec.Command("git", args...))
		if err != nil || !result.Status.Success() {
			t.Fatalf("git %v: %v %s", args, err, result.Stderr)
		}
	}
	child := runtimeTestSession(childID, workspace.ID, core.SessionStateParked)
	child.Target = core.TargetLocatorLocalBare{WorkerRoot: workerRoot}
	child.ProjectDirectory = &project
	child.UpdatedAt = core.FormatChronoRFC3339(time.Now().Add(-25 * time.Hour))
	resumeRegisterSubagent(t, &child, runtimeTestSubagent(childID, parentID), true)
	if err := store.SaveParkedSubagentSession(&child, child.UpdatedAt); err != nil {
		t.Fatal(err)
	}
	core.InstallScriptOnlyFake(workerRoot, "hel", "#!/bin/sh\nexit 0\n")
	if err := os.WriteFile(filepath.Join(workerRoot, "launch.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	reached, resumeBefore, remove := hookPair(&suspendBeforeEnqueueTestHook)
	started, err := state.startIdleParkedSuspend(t.Context(), childID, child.UpdatedAt)
	if err != nil {
		t.Fatal(err)
	}
	waitHook(t, reached, "before idle suspend intent")
	release := state.HoldSessionInput(childID)
	cancelled := make(chan struct{})
	flag := withOwner(state, func(owner *runtimeStateOwner) *atomic.Bool { return owner.lifecycle[childID].control.Cancelled })
	go func() { state.CancelOrWaitIdleAutoSuspend(t.Context(), childID); close(cancelled) }()
	if err := core.WaitUntilCancelled(t.Context(), flag); err != nil {
		t.Fatal(err)
	}
	resumeBefore <- struct{}{}
	select {
	case <-cancelled:
	case <-time.After(atomicSuspendWait):
		t.Fatal("cancel did not finish")
	}
	release()
	remove()
	_, _ = waitStartedLifecycle(t.Context(), started)
	initial, err := store.ActorSubmissionCheck(childID, nil)
	if err != nil || initial.AutoSuspended || initial.State == nil || *initial.State != core.SessionStateParked {
		t.Fatalf("cancelled intent: %+v %v", initial, err)
	}

	reached, resume, remove := hookPair(&suspendAfterClosingTestHook)
	defer remove()
	started, err = state.startIdleParkedSuspend(t.Context(), childID, child.UpdatedAt)
	if err != nil {
		t.Fatal(err)
	}
	waitHook(t, reached, "after idle suspend intent")
	committed, err := store.ActorSubmissionCheck(childID, nil)
	if err != nil || !committed.AutoSuspended || committed.State == nil || *committed.State != core.SessionStateClosing {
		t.Fatalf("committed intent: %+v %v", committed, err)
	}
	waited := make(chan struct{})
	go func() { state.CancelOrWaitIdleAutoSuspend(t.Context(), childID); close(waited) }()
	select {
	case <-waited:
		t.Fatal("input did not wait for committed suspension")
	case <-time.After(50 * time.Millisecond):
	}
	resume <- struct{}{}
	select {
	case <-waited:
	case <-time.After(atomicSuspendWait):
		t.Fatal("input did not resume after suspension")
	}
	if _, err := waitStartedLifecycle(t.Context(), started); err == nil {
		t.Fatal("invalid worker launch succeeded")
	}
	saved, err := store.ActorSubmissionCheck(childID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if saved.State == nil || *saved.State != core.SessionStateParked || saved.AutoSuspended {
		t.Fatalf("rollback = %+v state=%v durable=%+v", saved, *saved.State, resumeDurableRecord(t, childID))
	}
	durable := resumeDurableRecord(t, childID)
	stored, err := store.LoadSubagent(childID)
	if err != nil || stored == nil {
		t.Fatalf("load child: %v", err)
	}
	_, episode, ok := core.ParkedSince(durable, stored.ParkedAt)
	if !ok || episode != child.UpdatedAt {
		t.Fatalf("park episode = %s, want %s", episode, child.UpdatedAt)
	}

}

func TestIdleParkedBackoffAndRefusalClassification(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	key := idleParkedKey{"child", "episode"}
	s := idleParkedSuspender{retries: make(map[idleParkedKey]idleParkedRetry)}
	s.backoff(key, now, errors.New("unavailable"))
	if got := s.retries[key].next; !got.Equal(now.Add(idleParkedInitialBackoff)) {
		t.Fatalf("first retry = %v", got)
	}
	s.backoff(key, now, errors.New("unavailable"))
	if got := s.retries[key].delay; got != 2*idleParkedInitialBackoff {
		t.Fatalf("second delay = %v", got)
	}
	if !isIdleSuspendRefusal(core.RefusalPrecondition("untracked")) || isIdleSuspendRefusal(errors.New("io error")) {
		t.Fatal("incorrect refusal classification")
	}
}

func TestIdleParkedUntrackedNoticeSurvivesSweeperRestart(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	workspace, err := store.CreateWorkspace("Idle untracked")
	if err != nil {
		t.Fatal(err)
	}
	const parentID = "11111111111111111111111111111111"
	const childID = "22222222222222222222222222222222"
	config := core.DefaultConfig()
	config.Targets["local"] = core.TargetTemplateLocalBare{}
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, filepath.Join(core.CurrentDataLayout().Root(), "profile"))
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	parent := runtimeTestSession(parentID, workspace.ID, core.SessionStateRunning)
	resumeSaveSession(t, &parent)
	root := core.ShortTempDir(t)
	origin := filepath.Join(root, "origin.git")
	seed := filepath.Join(root, "seed")
	clone := filepath.Join(origin, ".mj", "clones", childID)
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com", "GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com")
		out, e := core.Capture(t.Context(), cmd)
		if e != nil || !out.Status.Success() {
			t.Fatalf("git %v: %v %s", args, e, out.Stderr)
		}
	}
	git("init", "--bare", "--initial-branch=main", origin)
	git("init", "--initial-branch=main", seed)
	if err := os.WriteFile(filepath.Join(seed, "tracked"), []byte("tracked"), 0600); err != nil {
		t.Fatal(err)
	}
	git("-C", seed, "add", "tracked")
	git("-C", seed, "commit", "-m", "initial")
	git("-C", seed, "remote", "add", "origin", origin)
	git("-C", seed, "push", "origin", "main")
	if err := os.MkdirAll(filepath.Dir(clone), 0700); err != nil {
		t.Fatal(err)
	}
	git("clone", origin, clone)
	if err := os.WriteFile(filepath.Join(clone, "untracked"), []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	workerRoot := filepath.Join(root, childID)
	if err := os.Mkdir(workerRoot, 0700); err != nil {
		t.Fatal(err)
	}
	child := runtimeTestSession(childID, workspace.ID, core.SessionStateParked)
	child.Target = core.TargetLocatorLocalBare{WorkerRoot: workerRoot}
	child.ProjectDirectory = &clone
	child.UpdatedAt = core.FormatChronoRFC3339(time.Now().Add(-25 * time.Hour))
	base := "0123456789abcdef0123456789abcdef01234567"
	child.ManagedWorktree = &core.ManagedWorktree{Kind: core.ManagedCheckoutKindClone, SourceProjectDirectory: origin, SourceRepository: origin, WorktreeRoot: clone, Branch: "main", Target: core.ManagedWorktreeTargetLocal{}, BaseCommit: &base}
	relation := runtimeTestSubagent(childID, parentID)
	relation.Orchestrator = true
	resumeRegisterSubagent(t, &child, relation, true)
	if err := store.SaveParkedSubagentSession(&child, child.UpdatedAt); err != nil {
		t.Fatal(err)
	}
	borrower := runtimeTestSession("33333333333333333333333333333333", workspace.ID, core.SessionStateRunning)
	borrower.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(root, borrower.ID)}
	resumeRegisterSubagent(t, &borrower, runtimeTestSubagent(borrower.ID, childID), false)
	activeState := testRuntimeStateFollowingStore(t)
	activeSweep := idleParkedSuspender{state: activeState, cfg: idleParkedSuspendConfig{now: time.Now, threshold: 24 * time.Hour}}
	if err := activeSweep.runOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(activeSweep.retries) != 0 {
		t.Fatalf("active borrower was disturbed: %+v", activeSweep.retries)
	}
	if saved := resumeDurableRecord(t, borrower.ID); saved.State != core.SessionStateRunning {
		t.Fatalf("borrower state = %v", saved.State)
	}
	borrower.State = core.SessionStateStopped
	if err := store.SaveSession(&borrower); err != nil {
		t.Fatal(err)
	}
	parent.State = core.SessionStateStopped
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	now := time.Now()
	followActiveTestStore(t, state)
	cfg := idleParkedSuspendConfig{now: func() time.Time { return now }, threshold: 24 * time.Hour}
	s := idleParkedSuspender{state: state, cfg: cfg}
	if err := s.runOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	key := core.SubagentAutoSuspendBlockedKey(parentID, childID, child.UpdatedAt)
	exists, err := store.MailboxEventExists(key)
	if err != nil || exists {
		t.Fatalf("notice for suspended parent: %v %v", exists, err)
	}
	if len(s.retries) != 1 {
		t.Fatalf("missing parent retry: %+v", s.retries)
	}
	parent.State = core.SessionStateRunning
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	now = now.Add(idleParkedSuspendedParentBackoff)
	if err := s.runOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	exists, err = store.MailboxEventExists(key)
	if err != nil || !exists {
		t.Fatalf("missing parent notice: %v %v; retries=%+v", exists, err, s.retries)
	}
	if _, err := os.Stat(filepath.Join(clone, "untracked")); err != nil {
		t.Fatal(err)
	}
	saved := resumeDurableRecord(t, childID)
	if saved.State != core.SessionStateParked {
		t.Fatalf("state = %v", saved.State)
	}
	retryKey := idleParkedKey{childID, child.UpdatedAt}
	if got := s.retries[retryKey].next; !got.Equal(now.Add(idleParkedBlockedRecheckInterval)) {
		t.Fatalf("recheck next = %v, want %v", got, now.Add(idleParkedBlockedRecheckInterval))
	}
	// A fresh sweeper after restart rechecks even if the blocker text changes,
	// deduplicating the parent notice without error and rescheduling recheck.
	if err := os.WriteFile(filepath.Join(clone, "untracked2"), []byte("keep2"), 0600); err != nil {
		t.Fatal(err)
	}
	s = idleParkedSuspender{state: state, cfg: cfg}
	if err := s.runOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := s.retries[retryKey].next; !got.Equal(now.Add(idleParkedBlockedRecheckInterval)) {
		t.Fatalf("post-restart recheck next = %v, want %v", got, now.Add(idleParkedBlockedRecheckInterval))
	}
	// Resolving the blocker in place allows a later sweep to proceed past preflight.
	for _, name := range []string{"untracked", "untracked2"} {
		if err := os.Remove(filepath.Join(clone, name)); err != nil {
			t.Fatal(err)
		}
	}
	reached, resumeBefore, remove := hookPair(&suspendBeforeEnqueueTestHook)
	defer remove()
	now = now.Add(idleParkedBlockedRecheckInterval)
	if err := s.launchSweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	waitHook(t, reached, "resolved blocker passed preflight")
	flag := withOwner(state, func(owner *runtimeStateOwner) *atomic.Bool { return owner.lifecycle[childID].control.Cancelled })
	cancelled := make(chan struct{})
	go func() { state.CancelOrWaitIdleAutoSuspend(t.Context(), childID); close(cancelled) }()
	if err := core.WaitUntilCancelled(t.Context(), flag); err != nil {
		t.Fatal(err)
	}
	resumeBefore <- struct{}{}
	<-cancelled
	s.wg.Wait()
}

func TestIdleParkedClosePromotesStoppedChild(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	workspace, err := store.CreateWorkspace("Idle close")
	if err != nil {
		t.Fatal(err)
	}
	const parentID = "11111111111111111111111111111111"
	const childID = "22222222222222222222222222222222"
	parent := runtimeTestSession(parentID, workspace.ID, core.SessionStateRunning)
	resumeSaveSession(t, &parent)
	child := runtimeTestSession(childID, workspace.ID, core.SessionStateParked)
	child.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(core.ShortTempDir(t), childID)}
	child.UpdatedAt = core.FormatChronoRFC3339(time.Now().Add(-25 * time.Hour))
	relation := runtimeTestSubagent(childID, parentID)
	relation.Orchestrator = true
	resumeRegisterSubagent(t, &child, relation, true)
	if err := store.SaveParkedSubagentSession(&child, child.UpdatedAt); err != nil {
		t.Fatal(err)
	}
	_, err = store.SaveIdleParkedSuspensionIntentWithCommit(&child, &core.SuspendConsent{}, nil, child.UpdatedAt, func() error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	child.State = core.SessionStateStopped
	child.Target = nil
	if err := store.SaveSuspendedSession(&child); err != nil {
		t.Fatal(err)
	}
	// A failed resume rolls its record back to stopped without consuming the marker.
	if err := store.SaveResumedSession(&child, nil); err != nil {
		t.Fatal(err)
	}
	rolledBack, err := store.ActorSubmissionCheck(childID, nil)
	if err != nil || !rolledBack.AutoSuspended || rolledBack.CloseKind == nil || *rolledBack.CloseKind != core.CloseKindSuspend {
		t.Fatalf("resume rollback: %+v %v", rolledBack, err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	if _, life, closing, found := state.ChildParkSnapshot(childID); !found || life != core.ChildLifeAutoSuspended || closing {
		t.Fatalf("suspended snapshot: life=%v closing=%v found=%v", life, closing, found)
	}
	// A container upgrade wakes a parked session, but never resumes this one.
	upgrade := core.ContainerUpgradeRequest{Selection: core.ContainerUpgradePreview{SessionID: childID, Available: true}, AcknowledgeWritableLayerLoss: true}
	if err := state.UpgradeContainer(t.Context(), upgrade); err == nil || !strings.Contains(err.Error(), controller.RefuseRestartOfState(&child).Error()) {
		t.Fatalf("container upgrade of a suspended child: %v", err)
	}
	if err := state.suspendOwnedChildren(t.Context(), parentID); err != nil {
		t.Fatal(err)
	}
	control := NewLifecycleControl()
	if err := state.resumeOwnedChildren(t.Context(), parentID, &control); err != nil {
		t.Fatal(err)
	}
	afterCascade, err := store.ActorSubmissionCheck(childID, nil)
	if err != nil || !afterCascade.AutoSuspended || afterCascade.State == nil || *afterCascade.State != core.SessionStateStopped {
		t.Fatalf("parent cascade changed auto-suspended child: %+v, %v", afterCascade, err)
	}
	result, err := state.closeOrchestrator(t.Context(), childID)
	if err != nil {
		t.Fatal(err)
	}
	if got := result.(map[string]any)["status"]; got != "closed" {
		t.Fatalf("promoted status = %v", got)
	}
	snapshot, err := store.ActorSubmissionCheck(childID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, life, _, found := state.ChildParkSnapshot(childID); !found || life == core.ChildLifeAutoSuspended {
		t.Fatalf("closed snapshot: life=%v found=%v", life, found)
	}
	if snapshot.AutoSuspended || snapshot.CloseKind == nil || *snapshot.CloseKind != core.CloseKindClose {
		t.Fatalf("promotion = %+v", snapshot)
	}
	if err := state.resumeAutoSuspendedChild(t.Context(), childID); err == nil {
		t.Fatal("permanently closed child resumed")
	}
	final := resumeDurableRecord(t, childID)
	if final.State != core.SessionStateStopped {
		t.Fatalf("closed child resurrected: %v", final.State)
	}
	result, err = state.closeOrchestrator(t.Context(), childID)
	if err != nil {
		t.Fatal(err)
	}
	if got := result.(map[string]any)["status"]; got != "already_stopped" {
		t.Fatalf("repeat status = %v", got)
	}
}

func TestIdleParkedRecoveryDoesNotCascade(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	workspace, err := store.CreateWorkspace("Idle recovery")
	if err != nil {
		t.Fatal(err)
	}
	const parentID = "11111111111111111111111111111111"
	const childID = "22222222222222222222222222222222"
	const borrowerID = "33333333333333333333333333333333"
	parent := runtimeTestSession(parentID, workspace.ID, core.SessionStateRunning)
	resumeSaveSession(t, &parent)
	root := core.ShortTempDir(t)
	child := runtimeTestSession(childID, workspace.ID, core.SessionStateParked)
	child.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(root, childID)}
	child.UpdatedAt = core.FormatChronoRFC3339(time.Now().Add(-25 * time.Hour))
	relation := runtimeTestSubagent(childID, parentID)
	relation.Orchestrator = true
	resumeRegisterSubagent(t, &child, relation, true)
	if err := store.SaveParkedSubagentSession(&child, child.UpdatedAt); err != nil {
		t.Fatal(err)
	}
	borrower := runtimeTestSession(borrowerID, workspace.ID, core.SessionStateParked)
	borrower.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(root, borrowerID)}
	resumeRegisterSubagent(t, &borrower, runtimeTestSubagent(borrowerID, childID), true)
	_, err = store.SaveIdleParkedSuspensionIntentWithCommit(&child, &core.SuspendConsent{}, nil, child.UpdatedAt, func() error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	child.State = core.SessionStateClosing
	child.Target = nil
	if err := store.SaveLifecycleSession(&child); err != nil {
		t.Fatal(err)
	}
	borrower.State = core.SessionStateRunning
	if err := store.SaveSession(&borrower); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	if _, life, closing, found := state.ChildParkSnapshot(childID); !found || life != core.ChildLifeAutoSuspending || closing {
		t.Fatalf("closing snapshot: life=%v closing=%v found=%v", life, closing, found)
	}
	if _, err := state.recoverSuspension(t.Context(), childID, nil); err != nil {
		t.Fatal(err)
	}
	snapshot, err := store.ActorSubmissionCheck(childID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if saved := resumeDurableRecord(t, borrowerID); saved == nil || saved.State != core.SessionStateRunning {
		t.Fatalf("borrower after recovery = %+v", saved)
	}
	if snapshot.State == nil || *snapshot.State != core.SessionStateStopped || !snapshot.AutoSuspended || snapshot.CloseKind == nil || *snapshot.CloseKind != core.CloseKindSuspend {
		t.Fatalf("recovered state = %+v", snapshot)
	}
}

func TestIdleParkedInputCancelsUncommittedSuspend(t *testing.T) {
	isolateTestStore(t)
	state := testRuntimeState(t)
	ready := make(chan struct{})
	start := lifecycleStartRequest("", nil, nil)
	start.origin = core.LifecycleOriginAutomatic
	start.idleAutoSuspend = true
	started, err := state.admitPreparedLifecycle(t.Context(), "child", lifecycleKindSuspend, start, nil, func(ctx context.Context, _ *RuntimeState, _ string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
		close(ready)
		if err := core.WaitUntilCancelled(ctx, control.Cancelled); err != nil {
			return nil, err
		}
		return nil, core.OperationCancelled("cancelled for input")
	})
	if err != nil {
		t.Fatal(err)
	}
	<-ready
	release := state.HoldSessionInput("child")
	defer release()
	state.CancelOrWaitIdleAutoSuspend(t.Context(), "child")
	if _, err := waitStartedLifecycle(t.Context(), started); err == nil {
		t.Fatal("suspend was not cancelled")
	}
}

func TestIdleParkedCloseWaitsForCommittedAutoSuspend(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	workspace, err := store.CreateWorkspace("Idle close race")
	if err != nil {
		t.Fatal(err)
	}
	const parentID = "11111111111111111111111111111111"
	const childID = "22222222222222222222222222222222"
	parent := runtimeTestSession(parentID, workspace.ID, core.SessionStateRunning)
	resumeSaveSession(t, &parent)
	child := runtimeTestSession(childID, workspace.ID, core.SessionStateParked)
	child.Target = posixContainerPlacement(childID)
	child.UpdatedAt = core.FormatChronoRFC3339(time.Now().Add(-25 * time.Hour))
	relation := runtimeTestSubagent(childID, parentID)
	relation.Orchestrator = true
	resumeRegisterSubagent(t, &child, relation, true)
	if err := store.SaveParkedSubagentSession(&child, child.UpdatedAt); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	committed := make(chan struct{})
	release := make(chan struct{})
	start := lifecycleStartRequest("", nil, nil)
	start.origin = core.LifecycleOriginAutomatic
	start.idleAutoSuspend = true
	started, err := state.admitPreparedLifecycle(t.Context(), childID, lifecycleKindSuspend, start, nil, func(ctx context.Context, s *RuntimeState, id string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
		if _, err := store.SaveIdleParkedSuspensionIntentWithCommit(&child, &core.SuspendConsent{}, nil, child.UpdatedAt, func() error {
			return runtimeStateCommitClose(&control)
		}); err != nil {
			return nil, err
		}
		if err := s.ReloadController(ctx); err != nil {
			return nil, err
		}
		close(committed)
		<-release
		stopped := child
		stopped.State = core.SessionStateStopped
		stopped.Target = nil
		if err := store.SaveSuspendedSessionWithCloseKind(&stopped, core.CloseKindSuspend); err != nil {
			return nil, err
		}
		if err := s.ReloadController(ctx); err != nil {
			return nil, err
		}
		return daemonLifecycleResultDone{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	<-committed
	type closeOutcome struct {
		resp any
		err  error
	}
	done := make(chan closeOutcome, 1)
	go func() {
		resp, err := state.closeOrchestrator(t.Context(), childID)
		done <- closeOutcome{resp, err}
	}()
	select {
	case out := <-done:
		t.Fatalf("close finished before committed idle auto-suspend: %+v", out)
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	if _, err := waitStartedLifecycle(t.Context(), started); err != nil {
		t.Fatal(err)
	}
	out := <-done
	if out.err != nil {
		t.Fatal(errorChainText(out.err))
	}
	if got := out.resp.(map[string]any)["status"]; got != "closed" {
		t.Fatalf("close status after committed idle auto-suspend = %v, want closed", got)
	}
	snapshot, err := store.ActorSubmissionCheck(childID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.AutoSuspended || snapshot.CloseKind == nil || *snapshot.CloseKind != core.CloseKindClose {
		t.Fatalf("final snapshot after racing close = %+v", snapshot)
	}
}

type autoSuspendTargetExports struct{ *parkingTestExports }

func (e autoSuspendTargetExports) ChildParkSnapshot(id string) (core.SessionRecord, core.ChildLife, bool, bool) {
	record, found := e.SessionRecord(id)
	return record, core.ChildLifeAutoSuspended, false, found
}

func (autoSuspendTargetExports) ObserveFailedCheckoutRead(context.Context, string) bool { return false }

func (e autoSuspendTargetExports) CheckoutRecord(sessionID string) (core.SessionRecord, bool, bool) {
	return fakeCheckoutRecord(e.SessionRecord(sessionID))
}

func TestAutoSuspendLiveTargetGuidance(t *testing.T) {
	exports := autoSuspendTargetExports{newParkingTestExports(core.SessionStateStopped, nil, true)}
	exports.mu.Lock()
	record := exports.records["child-1"]
	record.Target = nil
	exports.records["child-1"] = record
	exports.mu.Unlock()
	backend := NewApiBackend(client.NewSessionControl(noActorBackend{}), nil, exports)
	for _, tc := range []struct{ instance, command string }{
		{"", "mj resume --session child-1"},
		{"-work", "mj --instance=-work resume --session child-1"},
	} {
		t.Setenv(core.InstanceEnv, tc.instance)
		err := requireLiveTarget(t.Context(), backend.exports, "child-1")
		if err == nil || !strings.Contains(err.Error(), "send_message") || !strings.Contains(err.Error(), tc.command) {
			t.Fatalf("guidance for %q = %v", tc.instance, err)
		}
	}
	if record, ok := exports.SessionRecord("child-1"); !ok || record.State != core.SessionStateStopped {
		t.Fatalf("state changed: %+v", record)
	}
}

type idleMailboxProbe struct{ wakes int }

func (p *idleMailboxProbe) SessionRecord(id string) (core.SessionRecord, bool) {
	r, _ := store.ReadDurableSessionRecord(id)
	if r == nil {
		return core.SessionRecord{}, false
	}
	return *r, true
}
func (p *idleMailboxProbe) ChildParkSnapshot(id string) (core.SessionRecord, core.ChildLife, bool, bool) {
	r, found := p.SessionRecord(id)
	if !found {
		return r, core.ChildLifeOther, false, false
	}
	snapshot, _ := store.ActorSubmissionCheck(id, nil)
	life := core.ChildLifeOfWithAutoSuspend(r.State, false, false, snapshot.AutoSuspended, snapshot.CloseKind)
	return r, life, life == core.ChildLifeClosing, true
}
func (p *idleMailboxProbe) UnparkSession(context.Context, string) error {
	p.wakes++
	return errors.New("wake observed")
}

func TestAutoSuspendColdMailboxControls(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	parent := runtimeTestSession("parent", "default", core.SessionStateRunning)
	resumeSaveSession(t, &parent)
	cases := []struct {
		id, state, kind          string
		auto, unpark, actionable bool
	}{
		{"wake", "stopped", "suspend", true, true, true},
		{"unmarked", "stopped", "suspend", false, true, false},
		{"closed", "stopped", "close", true, true, true},
		{"no-wake", "stopped", "suspend", true, false, false},
		{"closing", "closing", "", true, true, false},
		{"destroying", "destroying", "suspend", true, true, false},
	}
	conn, err := store.OpenConnection(store.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for _, tc := range cases {
		child := runtimeTestSession(tc.id, "default", core.SessionStateRunning)
		resumeRegisterSubagent(t, &child, runtimeTestSubagent(tc.id, parent.ID), true)
		event := core.MailboxEvent{Key: tc.id, Source: "mjolnir", Wake: true, Body: core.MailboxEventBodyPlainText{Text: "test"}}
		encoded, err := core.SerdeJSON(event)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.EnqueueMailboxEvent(tc.id, tc.id, string(encoded), true, tc.unpark); err != nil {
			t.Fatal(err)
		}
		var kind any
		if tc.kind != "" {
			kind = tc.kind
		}
		if _, err := conn.Exec("UPDATE sessions SET state=?2,close_kind=?3 WHERE session_id=?1", tc.id, tc.state, kind); err != nil {
			t.Fatal(err)
		}
		if tc.auto {
			if _, err := conn.Exec("UPDATE subagent_sessions SET record_json=json_set(record_json,'$.auto_suspended',json('true')) WHERE child_session_id=?1", tc.id); err != nil {
				t.Fatal(err)
			}
		}
	}
	rows, err := store.DeliverableMailboxEvents(100)
	if err != nil {
		t.Fatal(err)
	}
	actionable := map[string]bool{}
	for _, row := range rows {
		actionable[row.TargetSessionID] = true
	}
	probe := &idleMailboxProbe{}
	for _, tc := range cases {
		if actionable[tc.id] != tc.actionable {
			t.Errorf("%s actionable=%v, want %v", tc.id, actionable[tc.id], tc.actionable)
		}
		event := core.MailboxEvent{Key: tc.id, Source: "mjolnir", Wake: true, Body: core.MailboxEventBodyPlainText{Text: "test"}}
		machine := core.DeliveryRecover(tc.id, []core.DeliveryRow{{Key: tc.id}})
		core.DeliveryStep(&machine, core.DeliveryEventSweep{AttemptID: "attempt"})
		before := probe.wakes
		_, _ = deliverMailboxEventWithMachine(t.Context(), probe, nil, tc.id, event, tc.unpark, &machine, struct{ V0, V1 string }{store.MailboxCommandID(tc.id), "attempt"})
		if got, want := probe.wakes-before, boolToInt(tc.id == "wake"); got != want {
			t.Errorf("%s wake calls=%d, want %d", tc.id, got, want)
		}
	}
}
func boolToInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

type autoListingExports struct {
	listingExports
	auto map[string]bool
}

func (e autoListingExports) ChildParkSnapshot(id string) (core.SessionRecord, core.ChildLife, bool, bool) {
	record, life, closing, found := e.listingExports.ChildParkSnapshot(id)
	if found && e.auto[id] {
		life = core.ChildLifeAutoSuspended
		closing = false
	}
	return record, life, closing, found
}

func TestAutoSuspendListAgentsTransparency(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	base, err := store.LoadSubagent("child-1")
	if err != nil || base == nil {
		t.Fatal(err)
	}
	for _, id := range []string{"finished-auto", "failed-auto", "closed-auto"} {
		listingWorkerChild(t, *base, id, core.SessionStateStopped, "podman", nil)
		conversation := core.MaterializedSessionEmpty(id)
		conversation.AppliedEventOrdinal = 9
		conversation.AppliedEventDigest = fmt.Sprintf("%064x", 9)
		turn := finishedTurnOutcome("task")
		if id == "failed-auto" {
			turn.Outcome = core.TurnOutcomeKindRejected{Message: "failed"}
		}
		conversation.LastTurnOutcome = &turn
		if err := store.SaveMaterializedSession(&conversation); err != nil {
			t.Fatal(err)
		}
		if id == "finished-auto" {
			if _, err := store.RecordSubagentHandback(id, &core.SubagentHandback{CommandID: "task", Message: "done", RecordedAtMs: 2}); err != nil {
				t.Fatal(err)
			}
		}
	}
	run := func(action core.SubagentToolActionListAgents) ([]jsonvalue.Object, jsonvalue.Object) {
		t.Helper()
		projection := listingProjection(t, 40)
		exports := autoListingExports{listingExports: listingExports{projection: projection}, auto: map[string]bool{"finished-auto": true, "failed-auto": true}}
		_, agents, omitted := parseListing(t, runListingWithExports(t, action, exports))
		return agents, omitted
	}
	agents, omitted := run(core.SubagentToolActionListAgents{})
	byID := map[string]jsonvalue.Object{}
	for _, agent := range agents {
		id, _ := agent.Get("child_session_id")
		byID[id.(string)] = agent
	}
	for _, tc := range []struct {
		id, state string
		prompt    bool
	}{{"finished-auto", "completed", false}, {"failed-auto", "failed", true}} {
		entry, ok := byID[tc.id]
		if !ok {
			t.Fatalf("missing %s: %#v", tc.id, agents)
		}
		if got, _ := entry.Get("state"); got != tc.state {
			t.Errorf("%s state=%v", tc.id, got)
		}
		if got, _ := entry.Get("parked"); got != true {
			t.Errorf("%s parked=%v", tc.id, got)
		}
		if tc.prompt {
			if got, _ := entry.Get("promptable"); got != true {
				t.Errorf("%s promptable=%v", tc.id, got)
			}
		}
	}
	if _, found := byID["closed-auto"]; found {
		t.Fatal("closed child was listed by default")
	}
	if count, _ := omitted.Get("stopped"); count != int64(1) {
		t.Fatalf("omitted stopped=%v", count)
	}
	all, _ := run(core.SubagentToolActionListAgents{IncludeStopped: true})
	foundClosed := false
	for _, agent := range all {
		id, _ := agent.Get("child_session_id")
		if id == "closed-auto" {
			foundClosed = true
			state, _ := agent.Get("state")
			_, parked := agent.Get("parked")
			if state != "stopped" || parked {
				t.Fatalf("closed entry = %#v", agent)
			}
		}
	}
	if !foundClosed {
		t.Fatal("include_stopped omitted closed child")
	}
	conn, err := store.OpenConnection(store.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Exec("UPDATE sessions SET close_kind='suspend' WHERE session_id='finished-auto'"); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec("UPDATE subagent_sessions SET record_json=json_set(record_json,'$.auto_suspended',json('true')) WHERE child_session_id='finished-auto'"); err != nil {
		t.Fatal(err)
	}
	event := core.MailboxEvent{Key: core.ParentMessageEventKey("pending"), Source: "parent-1", Wake: true, Body: core.MailboxEventBodyParentMessage{Text: "continue"}}
	encoded, err := core.SerdeJSON(event)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.EnqueueMailboxEvent(event.Key, "finished-auto", string(encoded), true, true); err != nil {
		t.Fatal(err)
	}
	agents, _ = run(core.SubagentToolActionListAgents{})
	for _, agent := range agents {
		id, _ := agent.Get("child_session_id")
		if id == "finished-auto" {
			if state, _ := agent.Get("state"); state != "running" {
				t.Fatalf("pending state=%v", state)
			}
			return
		}
	}
	t.Fatal("pending auto-suspended child missing")
}

func TestIdleParkedHungCandidateDoesNotBlockOthers(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	workspace, err := store.CreateWorkspace("Idle independent sweeps")
	if err != nil {
		t.Fatal(err)
	}
	const (
		parentID = "10000000000000000000000000000000"
		childA   = "11111111111111111111111111111111"
		childB   = "22222222222222222222222222222222"
		childC   = "33333333333333333333333333333333"
	)
	config := core.DefaultConfig()
	config.Targets["local"] = core.TargetTemplateLocalBare{}
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, filepath.Join(core.CurrentDataLayout().Root(), "profile"))
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	parent := runtimeTestSession(parentID, workspace.ID, core.SessionStateRunning)
	resumeSaveSession(t, &parent)
	root := core.ShortTempDir(t)
	origin := filepath.Join(root, "origin.git")
	seed := filepath.Join(root, "seed")
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com", "GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com")
		out, e := core.Capture(t.Context(), cmd)
		if e != nil || !out.Status.Success() {
			t.Fatalf("git %v: %v %s", args, e, out.Stderr)
		}
	}
	git("init", "--bare", "--initial-branch=main", origin)
	git("init", "--initial-branch=main", seed)
	if err := os.WriteFile(filepath.Join(seed, "tracked"), []byte("tracked"), 0600); err != nil {
		t.Fatal(err)
	}
	git("-C", seed, "add", "tracked")
	git("-C", seed, "commit", "-m", "initial")
	git("-C", seed, "remote", "add", "origin", origin)
	git("-C", seed, "push", "origin", "main")
	parkedAt := core.FormatChronoRFC3339(time.Now().Add(-25 * time.Hour))
	addChild := func(id string, untracked bool) {
		t.Helper()
		clone := filepath.Join(origin, ".mj", "clones", id)
		if err := os.MkdirAll(filepath.Dir(clone), 0700); err != nil {
			t.Fatal(err)
		}
		git("clone", origin, clone)
		if untracked {
			if err := os.WriteFile(filepath.Join(clone, "untracked"), []byte("keep"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		workerRoot := filepath.Join(root, id)
		if err := os.Mkdir(workerRoot, 0700); err != nil {
			t.Fatal(err)
		}
		child := runtimeTestSession(id, workspace.ID, core.SessionStateParked)
		child.Target = core.TargetLocatorLocalBare{WorkerRoot: workerRoot}
		child.ProjectDirectory = &clone
		child.UpdatedAt = parkedAt
		base := "0123456789abcdef0123456789abcdef01234567"
		child.ManagedWorktree = &core.ManagedWorktree{Kind: core.ManagedCheckoutKindClone, SourceProjectDirectory: origin, SourceRepository: origin, WorktreeRoot: clone, Branch: "main", Target: core.ManagedWorktreeTargetLocal{}, BaseCommit: &base}
		relation := runtimeTestSubagent(id, parentID)
		relation.Orchestrator = true
		resumeRegisterSubagent(t, &child, relation, true)
		if err := store.SaveParkedSubagentSession(&child, parkedAt); err != nil {
			t.Fatal(err)
		}
	}
	addChild(childA, false)
	addChild(childB, true)
	state := testRuntimeStateFollowingStore(t)
	reached, resume, remove := hookPair(&suspendBeforeEnqueueTestHook)
	defer remove()
	sweepCtx, cancelSweep := context.WithCancel(t.Context())
	defer cancelSweep()
	s := &idleParkedSuspender{state: state, cfg: idleParkedSuspendConfig{now: time.Now, threshold: 24 * time.Hour}}
	if err := s.launchSweep(sweepCtx); err != nil {
		t.Fatal(err)
	}
	waitHook(t, reached, "childA blocked before suspend intent")
	waitNotice := func(childID string) {
		t.Helper()
		key := core.SubagentAutoSuspendBlockedKey(parentID, childID, parkedAt)
		deadline := time.Now().Add(atomicSuspendWait)
		for time.Now().Before(deadline) {
			exists, err := store.MailboxEventExists(key)
			if err != nil {
				t.Fatal(err)
			}
			if exists {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("notice for %s did not arrive while %s was hung", childID, childA)
	}
	waitNotice(childB)
	addChild(childC, true)
	if err := state.ReloadController(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := s.launchSweep(sweepCtx); err != nil {
		t.Fatal(err)
	}
	waitNotice(childC)
	doneCancel := make(chan struct{})
	flag := withOwner(state, func(owner *runtimeStateOwner) *atomic.Bool { return owner.lifecycle[childA].control.Cancelled })
	go func() {
		state.CancelOrWaitIdleAutoSuspend(t.Context(), childA)
		close(doneCancel)
	}()
	if err := core.WaitUntilCancelled(t.Context(), flag); err != nil {
		t.Fatal(err)
	}
	resume <- struct{}{}
	<-doneCancel
	cancelSweep()
	s.wg.Wait()
}

type reconcileTestExports struct{ delegationExports }

func (reconcileTestExports) ChildReview(context.Context, string) childReview {
	return childReviewClosed
}

func TestAutoSuspendReconcileDeliversFailedDeliveryNotice(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	base, err := store.LoadSubagent("child-1")
	if err != nil || base == nil {
		t.Fatal(err)
	}
	root := core.ShortTempDir(t)
	setupChild := func(id string, autoSuspend bool, lastError *string) {
		t.Helper()
		record := apiParentRecord(id, "profile")
		record.State = core.SessionStateParked
		record.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(root, id)}
		relation := *base
		relation.Kind = core.SubagentKindWorker
		relation.ChildSessionID = id
		relation.ParentSessionID = "parent-1"
		relation.RequestKey = "request-" + id
		relation.ProfileID = "profile"
		relation.Orchestrator = true
		resumeRegisterSubagent(t, &record, relation, true)
		if err := store.SaveParkedSubagentSession(&record, record.UpdatedAt); err != nil {
			t.Fatal(err)
		}
		conversation := core.MaterializedSessionEmpty(id)
		conversation.AppliedEventOrdinal = 9
		conversation.AppliedEventDigest = fmt.Sprintf("%064x", 9)
		turn := finishedTurnOutcome("task")
		conversation.LastTurnOutcome = &turn
		if err := store.SaveMaterializedSession(&conversation); err != nil {
			t.Fatal(err)
		}
		if _, err := store.RecordSubagentHandback(id, &core.SubagentHandback{CommandID: "task", Message: "done", RecordedAtMs: 2}); err != nil {
			t.Fatal(err)
		}
		if autoSuspend {
			if _, err := store.SaveIdleParkedSuspensionIntentWithCommit(&record, &core.SuspendConsent{}, nil, record.UpdatedAt, func() error { return nil }); err != nil {
				t.Fatal(err)
			}
			record.State = core.SessionStateStopped
			record.Target = nil
			record.LastError = lastError
			if err := store.SaveSuspendedSessionWithCloseKind(&record, core.CloseKindSuspend); err != nil {
				t.Fatal(err)
			}
		} else {
			if _, err := store.SaveSuspensionIntentWithOriginsWithCommit(&record, nil, &core.SuspendConsent{}, nil, false, nil, core.CloseKindClose, func() error { return nil }); err != nil {
				t.Fatal(err)
			}
			record.State = core.SessionStateStopped
			record.Target = nil
			record.LastError = lastError
			if err := store.SaveSuspendedSessionWithCloseKind(&record, core.CloseKindClose); err != nil {
				t.Fatal(err)
			}
		}
	}
	setupChild("auto-failed-mail", true, nil)
	setupChild("closed-failed-mail", false, nil)
	resumeErr := "resume failed: target offline"
	setupChild("auto-failed-wake", true, &resumeErr)
	enqueueFailed := func(id, req string, viaPeer bool) {
		t.Helper()
		event := core.MailboxEvent{Key: core.ParentMessageEventKey(req), Source: "parent", Wake: true, CreatedAtMs: 10, Body: core.MailboxEventBodyParentMessage{Text: "follow up"}}
		encoded, err := core.SerdeJSON(event)
		if err != nil {
			t.Fatal(err)
		}
		if viaPeer {
			if _, err := store.EnqueuePeerMailboxEvent(event.Key, id, string(encoded), true, true, req); err != nil {
				t.Fatal(err)
			}
		} else {
			if _, err := store.EnqueueMailboxEvent(event.Key, id, string(encoded), true, true); err != nil {
				t.Fatal(err)
			}
		}
		if err := store.MarkMailboxEventFailed(event.Key, "resume failed"); err != nil {
			t.Fatal(err)
		}
	}
	enqueueFailed("auto-failed-mail", "req-auto", false)
	enqueueFailed("closed-failed-mail", "req-closed", true)
	state := testRuntimeStateLoadingTheStore(t)
	backend := NewApiBackend(client.NewSessionControl(parkingViewControl{id: "parent-1", view: continuationTestView("parent-1", false)}), func(string) (core.SessionState, bool) { return core.SessionStateRunning, true }, reconcileTestExports{delegationExports{RuntimeState: state}})
	res, err := backend.reconcileExamined(t.Context(), "parent-1", []string{"auto-failed-mail", "closed-failed-mail", "auto-failed-wake"})
	if err != nil {
		t.Fatal(err)
	}
	autoNoticeKey, err := core.FailedDeliveryKey("parent-1", "auto-failed-mail", "req-auto")
	if err != nil {
		t.Fatal(err)
	}
	closedNoticeKey, err := core.FailedDeliveryKey("parent-1", "closed-failed-mail", "req-closed")
	if err != nil {
		t.Fatal(err)
	}
	pending, err := store.PendingMailboxEvents(20)
	if err != nil {
		t.Fatal(err)
	}
	var autoNoticeJSON string
	for _, entry := range pending {
		if entry.EventKey == autoNoticeKey {
			autoNoticeJSON = entry.EventJSON
		}
		if entry.EventKey == closedNoticeKey {
			t.Fatalf("unexpected failed-delivery notice for closed child: %s", entry.EventJSON)
		}
	}
	if autoNoticeJSON == "" {
		t.Fatalf("missing failed-delivery notice for auto-suspended child: res=%#v", res)
	}
	if !strings.Contains(autoNoticeJSON, `"parked":true`) {
		t.Fatalf("failed-delivery notice for auto-suspended child should keep parked=true: %s", autoNoticeJSON)
	}
	_, children, err := backend.notificationChildren(t.Context(), "parent-1", []string{"auto-failed-wake"})
	if err != nil {
		t.Fatal(err)
	}
	if len(children) != 1 || children[0].state != "failed" || children[0].output == nil || !strings.Contains(*children[0].output, "target offline") {
		t.Fatalf("failed auto-suspend wake should surface resume error, got %#v", children)
	}
}

func TestAutoSuspendMailboxWakeDoesNotGateOnSiblingSlotCap(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	config := core.DefaultConfig()
	config.Subagents.MaxConcurrent = 1
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("Auto wake slot parity")
	if err != nil {
		t.Fatal(err)
	}
	const (
		parentID  = "11111111111111111111111111111111"
		targetID  = "22222222222222222222222222222222"
		siblingID = "33333333333333333333333333333333"
	)
	parent := runtimeTestSession(parentID, workspace.ID, core.SessionStateRunning)
	resumeSaveSession(t, &parent)
	sibling := runtimeTestSession(siblingID, workspace.ID, core.SessionStateRunning)
	resumeRegisterSubagent(t, &sibling, runtimeTestSubagent(siblingID, parentID), false)
	child := runtimeTestSession(targetID, workspace.ID, core.SessionStateParked)
	child.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(core.ShortTempDir(t), targetID)}
	child.UpdatedAt = core.FormatChronoRFC3339(time.Now().Add(-25 * time.Hour))
	relation := runtimeTestSubagent(targetID, parentID)
	relation.Orchestrator = true
	resumeRegisterSubagent(t, &child, relation, true)
	if err := store.SaveParkedSubagentSession(&child, child.UpdatedAt); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SaveIdleParkedSuspensionIntentWithCommit(&child, &core.SuspendConsent{}, nil, child.UpdatedAt, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	child.State = core.SessionStateStopped
	child.Target = nil
	if err := store.SaveSuspendedSessionWithCloseKind(&child, core.CloseKindSuspend); err != nil {
		t.Fatal(err)
	}
	loaded, err := controller.ControllerLoad()
	if err != nil {
		t.Fatal(err)
	}
	if slotErr := loaded.EnsureSubagentRestartSlot(targetID); slotErr == nil {
		t.Fatal("expected sibling to fill the delegation slot cap")
	}
	state := testRuntimeStateLoadingTheStore(t)
	// Mailbox wake uses UnparkSession -> resumeAutoSuspendedChild directly;
	// even when siblings fill the delegation slot cap it must not fail on the
	// slot limit (matching parked child mailbox wake).
	err = state.resumeAutoSuspendedChild(t.Context(), targetID)
	if err != nil && strings.Contains(strings.ToLower(errorChainText(err)), "limit") {
		t.Fatalf("mailbox wake unexpectedly gated on slot limit: %v", err)
	}
}

func TestIdleParkedRecoveredRefusalRestoresParkedEpisode(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	workspace, err := store.CreateWorkspace("Idle untracked")
	if err != nil {
		t.Fatal(err)
	}
	const parentID = "11111111111111111111111111111111"
	const childID = "22222222222222222222222222222222"
	config := core.DefaultConfig()
	config.Targets["local"] = core.TargetTemplateLocalBare{}
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, filepath.Join(core.CurrentDataLayout().Root(), "profile"))
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	parent := runtimeTestSession(parentID, workspace.ID, core.SessionStateRunning)
	resumeSaveSession(t, &parent)
	root := core.ShortTempDir(t)
	origin := filepath.Join(root, "origin.git")
	seed := filepath.Join(root, "seed")
	clone := filepath.Join(origin, ".mj", "clones", childID)
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com", "GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com")
		out, e := core.Capture(t.Context(), cmd)
		if e != nil || !out.Status.Success() {
			t.Fatalf("git %v: %v %s", args, e, out.Stderr)
		}
	}
	git("init", "--bare", "--initial-branch=main", origin)
	git("init", "--initial-branch=main", seed)
	if err := os.WriteFile(filepath.Join(seed, "tracked"), []byte("tracked"), 0600); err != nil {
		t.Fatal(err)
	}
	git("-C", seed, "add", "tracked")
	git("-C", seed, "commit", "-m", "initial")
	git("-C", seed, "remote", "add", "origin", origin)
	git("-C", seed, "push", "origin", "main")
	if err := os.MkdirAll(filepath.Dir(clone), 0700); err != nil {
		t.Fatal(err)
	}
	git("clone", origin, clone)
	if err := os.WriteFile(filepath.Join(clone, "untracked"), []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	workerRoot := filepath.Join(root, childID)
	if err := os.Mkdir(workerRoot, 0700); err != nil {
		t.Fatal(err)
	}
	child := runtimeTestSession(childID, workspace.ID, core.SessionStateParked)
	child.Target = core.TargetLocatorLocalBare{WorkerRoot: workerRoot}
	child.ProjectDirectory = &clone
	child.UpdatedAt = core.FormatChronoRFC3339(time.Now().Add(-25 * time.Hour))
	base := "0123456789abcdef0123456789abcdef01234567"
	child.ManagedWorktree = &core.ManagedWorktree{Kind: core.ManagedCheckoutKindClone, SourceProjectDirectory: origin, SourceRepository: origin, WorktreeRoot: clone, Branch: "main", Target: core.ManagedWorktreeTargetLocal{}, BaseCommit: &base}
	relation := runtimeTestSubagent(childID, parentID)
	relation.Orchestrator = true
	resumeRegisterSubagent(t, &child, relation, true)
	if err := store.SaveParkedSubagentSession(&child, child.UpdatedAt); err != nil {
		t.Fatal(err)
	}
	_, err = store.SaveIdleParkedSuspensionIntentWithCommit(&child, &core.SuspendConsent{}, nil, child.UpdatedAt, func() error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	if _, err := state.recoverSuspension(t.Context(), childID, nil); err == nil {
		t.Fatal("expected untracked file refusal")
	}
	snapshot, err := store.ActorSubmissionCheck(childID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.State == nil || *snapshot.State != core.SessionStateParked || snapshot.AutoSuspended || snapshot.CloseKind != nil {
		t.Fatalf("recovered refusal = %+v", snapshot)
	}
	durable := resumeDurableRecord(t, childID)
	stored, err := store.LoadSubagent(childID)
	if err != nil || stored == nil {
		t.Fatalf("load child: %v", err)
	}
	_, episode, ok := core.ParkedSince(durable, stored.ParkedAt)
	if !ok || episode != child.UpdatedAt {
		t.Fatalf("park episode = %s, want %s", episode, child.UpdatedAt)
	}
}

func TestAutoSuspendMailboxWakeDoesNotBlockUnrelatedDeliveryOrReconcile(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	workspace, err := store.CreateWorkspace("cold wake")
	if err != nil {
		t.Fatal(err)
	}
	parent := runtimeTestSession("parent-1", workspace.ID, core.SessionStateRunning)
	resumeSaveSession(t, &parent)
	child := runtimeTestSession("wake-a", workspace.ID, core.SessionStateParked)
	child.Target = core.TargetLocatorLocalBare{WorkerRoot: unstartedLocalBareRoot(child.ID)}
	child.UpdatedAt = core.FormatChronoRFC3339(time.Now().Add(-25 * time.Hour))
	resumeRegisterSubagent(t, &child, runtimeTestSubagent(child.ID, parent.ID), true)
	if err := store.SaveParkedSubagentSession(&child, child.UpdatedAt); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SaveIdleParkedSuspensionIntentWithCommit(&child, &core.SuspendConsent{}, nil, child.UpdatedAt, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	child.State = core.SessionStateStopped
	child.Target = nil
	if err := store.SaveSuspendedSessionWithCloseKind(&child, core.CloseKindSuspend); err != nil {
		t.Fatal(err)
	}
	live := runtimeTestSession("live-b", "default", core.SessionStateRunning)
	resumeSaveSession(t, &live)
	state, manager, _ := storeRuntimeWithManager(t, "live-b")
	mailboxBatchConnected(t, manager, "live-b")
	if _, life, _, found := state.ChildParkSnapshot(child.ID); !found || life != core.ChildLifeAutoSuspended {
		t.Fatalf("child life = %v, found=%v", life, found)
	}
	gate := state.workspaceResumeGate(workspace.ID)
	gate.Lock()
	locked := true
	defer func() {
		if locked {
			gate.Unlock()
		}
	}()
	ctx, cancel := context.WithCancel(t.Context())
	wakes := newMailboxWakeRunner(ctx, time.Now)
	defer func() { cancel(); wakes.wait() }()
	retries := map[string]core.RecipientDelivery{}
	sweep := func() <-chan error {
		done := make(chan error, 1)
		go func() { done <- processPending(ctx, state, manager.control, ctx, retries, nil, true, wakes) }()
		return done
	}
	await := func(done <-chan error) {
		t.Helper()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("work blocked by unrelated wake")
		}
	}
	mailboxBatchEnqueue(t, child.ID)
	await(sweep())
	mailboxBatchEnqueue(t, live.ID)
	done := sweep()
	mailboxBatchAccept(t, manager, live.ID)
	await(done)
	await(sweep())
	wakes.mu.Lock()
	_, active := wakes.inFlight[child.ID]
	count := len(wakes.inFlight)
	wakes.mu.Unlock()
	if !active || count != 1 {
		t.Fatalf("wake jobs = %d, child active=%v", count, active)
	}
	backend := NewApiBackend(client.NewSessionControl(parkingViewControl{id: parent.ID, view: continuationTestView(parent.ID, false)}), func(string) (core.SessionState, bool) { return core.SessionStateRunning, true }, reconcileTestExports{delegationExports{RuntimeState: state}})
	reconciled := make(chan error, 1)
	go func() { _, err := backend.reconcileExamined(ctx, parent.ID, []string{child.ID}); reconciled <- err }()
	await(reconciled)
	gate.Unlock()
	locked = false
	cancel()
	finished := make(chan struct{})
	go func() { wakes.wait(); close(finished) }()
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("wake did not shut down")
	}
}

type blockingAutoSuspendInputExports struct {
	*parkingTestExports
	waitAutoSuspend func(context.Context)
	unpark          func(context.Context) error
	life            core.ChildLife
}

func (e *blockingAutoSuspendInputExports) ChildParkSnapshot(id string) (core.SessionRecord, core.ChildLife, bool, bool) {
	record, _, _, found := e.parkingTestExports.ChildParkSnapshot(id)
	return record, e.life, false, found
}

func (e *blockingAutoSuspendInputExports) CancelOrWaitIdleAutoSuspend(ctx context.Context, _ string) {
	if e.waitAutoSuspend != nil {
		e.waitAutoSuspend(ctx)
	}
}

func (e *blockingAutoSuspendInputExports) UnparkSession(ctx context.Context, _ string) error {
	if e.unpark != nil {
		return e.unpark(ctx)
	}
	return nil
}

func TestDeliverSubagentInputAppliesDeadlineWhileWaitingForAutoSuspend(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	request := core.SubagentToolRequest{
		RequestID: "req-deadline-auto",
		Action:    core.SubagentToolActionSendMessage{Message: "follow up"},
	}

	t.Run("stalled committed auto-suspend", func(t *testing.T) {
		base := newParkingTestExports(core.SessionStateClosing, nil, false)
		rec := apiParentRecord("child-1", "helper")
		rec.State = core.SessionStateClosing
		base.records["child-1"] = rec
		waitObservedDeadline := false
		exports := &blockingAutoSuspendInputExports{
			parkingTestExports: base,
			life:               core.ChildLifeAutoSuspending,
			waitAutoSuspend: func(ctx context.Context) {
				_, waitObservedDeadline = ctx.Deadline()
				<-ctx.Done()
			},
		}
		backend := NewApiBackend(client.NewSessionControl(noActorBackend{}), func(string) (core.SessionState, bool) { return core.SessionStateClosing, true }, exports)
		_, err := backend.deliverSubagentInputWithDeadline(t.Context(), "child-1", "follow up", &request, core.PeerEvidenceFromMailbox(false), 30*time.Millisecond)
		if err == nil || !strings.Contains(err.Error(), "within 30 minutes") {
			t.Fatalf("err = %v, want 30-minute readiness timeout", err)
		}
		if !waitObservedDeadline {
			t.Fatal("CancelOrWaitIdleAutoSuspend did not receive a deadline-bounded context")
		}
	})

	// The delivery reads the store (startup status, prior acceptance, the
	// controller for the restart slot) before it asks for the wake. On the
	// real clock those reads can outlast the window on a loaded machine, and
	// the delivery then times out without ever calling UnparkSession. In a
	// synctest bubble the clock moves only once every goroutine is blocked,
	// so the window starts running down only when the wake stalls.
	t.Run("stalled cold resume wake", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			base := newParkingTestExports(core.SessionStateStopped, nil, false)
			rec := apiParentRecord("child-1", "helper")
			rec.State = core.SessionStateStopped
			base.records["child-1"] = rec
			var unparkDeadline time.Time
			unparkObservedDeadline := false
			exports := &blockingAutoSuspendInputExports{
				parkingTestExports: base,
				life:               core.ChildLifeAutoSuspended,
				unpark: func(ctx context.Context) error {
					unparkDeadline, unparkObservedDeadline = ctx.Deadline()
					<-ctx.Done()
					return ctx.Err()
				},
			}
			backend := NewApiBackend(client.NewSessionControl(noActorBackend{}), func(string) (core.SessionState, bool) { return core.SessionStateStopped, true }, exports)
			const window = 30 * time.Millisecond
			pickedUp := time.Now()
			_, err := backend.deliverSubagentInputWithDeadline(t.Context(), "child-1", "follow up", &request, core.PeerEvidenceFromMailbox(false), window)
			if err == nil || !strings.Contains(err.Error(), "within 30 minutes") {
				t.Fatalf("err = %v, want 30-minute readiness timeout", err)
			}
			if !unparkObservedDeadline {
				t.Fatal("UnparkSession did not receive a deadline-bounded context")
			}
			if want := pickedUp.Add(window); !unparkDeadline.Equal(want) {
				t.Fatalf("UnparkSession deadline = %v, want the delivery's own %v", unparkDeadline, want)
			}
		})
	})
}

func TestIdleParkedBackoffReportsChangedFailure(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(previous)
	s := &idleParkedSuspender{}
	key := idleParkedKey{id: "child", episode: "first"}
	now := time.Now()
	s.backoff(key, now, errors.New("first"))
	s.backoff(key, now, errors.New("first"))
	s.backoff(key, now, errors.New("second"))
	s.clearRetry(key)
	s.backoff(key, now, errors.New("second"))
	if got := strings.Count(logs.String(), "could not auto-suspend"); got != 3 {
		t.Fatalf("warnings = %d, want 3: %s", got, logs.String())
	}
}

func TestIdleParkedWindowsRefusalNotifiesOnce(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	workspace, err := store.CreateWorkspace("Windows idle refusal")
	if err != nil {
		t.Fatal(err)
	}
	const parentID = "11111111111111111111111111111111"
	const childID = "22222222222222222222222222222222"
	parent := runtimeTestSession(parentID, workspace.ID, core.SessionStateRunning)
	resumeSaveSession(t, &parent)
	child := runtimeTestSession(childID, workspace.ID, core.SessionStateParked)
	child.Target = core.TargetLocatorSshBare{Host: "win.test", Workspace: `.local\share\hel\workspaces\` + childID}
	settings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows}, WorkspacePrefix: `.local\share\hel\workspaces`})
	child.TargetRuntime = &settings
	child.UpdatedAt = core.FormatChronoRFC3339(time.Now().Add(-25 * time.Hour))
	relation := runtimeTestSubagent(childID, parentID)
	relation.Orchestrator = true
	resumeRegisterSubagent(t, &child, relation, true)
	if err := store.SaveParkedSubagentSession(&child, child.UpdatedAt); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	cfg := idleParkedSuspendConfig{now: time.Now, threshold: 24 * time.Hour}
	followActiveTestStore(t, state)
	for range 2 {
		s := idleParkedSuspender{state: state, cfg: cfg}
		if err := s.runOnce(t.Context()); err != nil {
			t.Fatal(err)
		}
		key := core.SubagentAutoSuspendBlockedKey(parentID, childID, child.UpdatedAt)
		exists, err := store.MailboxEventExists(key)
		if err != nil || !exists {
			t.Fatalf("notice=%v err=%v", exists, err)
		}
		saved := resumeDurableRecord(t, childID)
		if saved.State != core.SessionStateParked {
			t.Fatalf("state=%v", saved.State)
		}
		meta, err := store.LoadSubagent(childID)
		if err != nil || meta == nil {
			t.Fatalf("load subagent: %v", err)
		}
		_, episode, ok := core.ParkedSince(saved, meta.ParkedAt)
		if !ok || episode != child.UpdatedAt {
			t.Fatalf("episode=%q", episode)
		}
	}
	if _, err := store.SaveIdleParkedSuspensionIntentWithCommit(&child, &core.SuspendConsent{}, nil, child.UpdatedAt, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := state.recoverSuspension(t.Context(), childID, nil); err == nil {
		t.Fatal("expected recovery refusal")
	}
	saved := resumeDurableRecord(t, childID)
	meta, err := store.LoadSubagent(childID)
	if err != nil || meta == nil {
		t.Fatalf("load subagent: %v", err)
	}
	_, episode, ok := core.ParkedSince(saved, meta.ParkedAt)
	if saved.State != core.SessionStateParked || !ok || episode != child.UpdatedAt {
		t.Fatalf("rollback state=%v episode=%q", saved.State, episode)
	}

}

// parkedPosixChildForWakeRecovery prepares a parked orchestrator whose idle
// auto-suspend is recorded as Closing on a POSIX target, ready for recovery.
func parkedPosixChildForWakeRecovery(t *testing.T) (*RuntimeState, string, string) {
	t.Helper()
	workspace, err := store.CreateWorkspace("Idle wake recovery")
	resumeMust(t, err)
	const parentID = "11111111111111111111111111111111"
	const childID = "22222222222222222222222222222222"
	parent := runtimeTestSession(parentID, workspace.ID, core.SessionStateRunning)
	resumeSaveSession(t, &parent)
	original := core.TargetTemplateSshBare{
		SSH:             core.SshConnection{Host: "posix.test", Os: core.SshHostOsPosix},
		WorkspacePrefix: ".local/share/hel/workspaces",
		Permissions:     core.PermissionModeGuardian,
	}
	_, _, err = core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		config.Targets["wake"] = original
		return struct{}{}, nil
	})
	resumeMust(t, err)
	child := runtimeTestSession(childID, workspace.ID, core.SessionStateParked)
	child.TargetTemplateID = "wake"
	settings := core.TargetRuntimeSettingsFromTemplate(original)
	child.TargetRuntime = &settings
	child.Target = core.TargetLocatorSshBare{Host: "posix.test", Workspace: ".local/share/hel/workspaces/" + child.ID}
	child.UpdatedAt = core.FormatChronoRFC3339(time.Now().Add(-25 * time.Hour))
	relation := runtimeTestSubagent(child.ID, parent.ID)
	relation.Orchestrator = true
	resumeRegisterSubagent(t, &child, relation, true)
	resumeMust(t, store.SaveParkedSubagentSession(&child, child.UpdatedAt))
	_, err = store.SaveIdleParkedSuspensionIntentWithCommit(&child, &core.SuspendConsent{}, nil, child.UpdatedAt, func() error { return nil })
	resumeMust(t, err)
	return testRuntimeStateLoadingTheStore(t), child.ID, child.UpdatedAt
}

func switchWakeTargetToWindows(t *testing.T) {
	t.Helper()
	windows := core.TargetTemplateSshBare{
		SSH:             core.SshConnection{Host: "posix.test", Os: core.SshHostOsWindows},
		WorkspacePrefix: `.local\share\hel\workspaces`,
		Permissions:     core.PermissionModeGuardian,
	}
	_, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		config.Targets["wake"] = windows
		return struct{}{}, nil
	})
	resumeMust(t, err)
}

func requireIdleParkedRecoveryRollback(t *testing.T, childID string, episode string) {
	t.Helper()
	snapshot, err := store.ActorSubmissionCheck(childID, nil)
	resumeMust(t, err)
	if snapshot.State == nil || *snapshot.State != core.SessionStateParked || snapshot.AutoSuspended || snapshot.CloseKind != nil {
		t.Fatalf("recovered refusal = %+v", snapshot)
	}
	durable := resumeDurableRecord(t, childID)
	stored, err := store.LoadSubagent(childID)
	if err != nil || stored == nil {
		t.Fatalf("load child: %v", err)
	}
	_, current, ok := core.ParkedSince(durable, stored.ParkedAt)
	if !ok || current != episode {
		t.Fatalf("park episode = %q, want %q", current, episode)
	}
}

func TestIdleParkedRecoveryRefusesChangedWakeTargetBeforeSuspend(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	state, childID, episode := parkedPosixChildForWakeRecovery(t)
	switchWakeTargetToWindows(t)
	_, err := state.recoverSuspension(t.Context(), childID, nil)
	if err == nil || !strings.Contains(errorChainText(err), "#1957") {
		t.Fatalf("recovery refusal = %v, want cross-OS wake refusal", err)
	}
	requireIdleParkedRecoveryRollback(t, childID, episode)
}

func TestIdleParkedRecoveryRefusesChangedWakeTargetFromAdmittedRecheck(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	state, childID, episode := parkedPosixChildForWakeRecovery(t)
	reached, proceed, remove := hookPair(&suspendPreparedTestHook)
	defer remove()
	done := make(chan error, 1)
	go func() { _, err := state.recoverSuspension(t.Context(), childID, nil); done <- err }()
	waitHook(t, reached, "idle recovery preparation")
	switchWakeTargetToWindows(t)
	proceed <- struct{}{}
	var err error
	select {
	case err = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("recovery did not finish after the admitted recheck refused")
	}
	if err == nil || !strings.Contains(errorChainText(err), "#1957") {
		t.Fatalf("recovery refusal = %v, want cross-OS wake refusal", err)
	}
	requireIdleParkedRecoveryRollback(t, childID, episode)
}

// A refused recovery puts the child back in Parked only under session
// admission: while another lifecycle holds the child, the rollback must not
// write the record that lifecycle owns.
func TestIdleParkedRecoveryRollbackWaitsForSessionAdmission(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	state, childID, episode := parkedPosixChildForWakeRecovery(t)
	switchWakeTargetToWindows(t)
	ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
	defer cancel()
	release := make(chan struct{})
	holder, err := state.startAutomaticLifecycle(ctx, childID, lifecycleKindPark, func(ctx context.Context, _ *RuntimeState, _ string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
		select {
		case <-release:
		case <-ctx.Done():
		}
		return daemonLifecycleResultDone{}, nil
	})
	resumeMust(t, err)
	defer holder.Close()
	if _, err := state.recoverSuspension(ctx, childID, nil); err == nil {
		t.Fatal("recovery succeeded while another lifecycle held the child")
	}
	snapshot, err := store.ActorSubmissionCheck(childID, nil)
	resumeMust(t, err)
	if snapshot.State == nil || *snapshot.State != core.SessionStateClosing || !snapshot.AutoSuspended {
		t.Fatalf("recovery rolled the child back while another lifecycle held its admission: %+v", snapshot)
	}
	close(release)
	if _, err := runtimeStateWaitLifecycleResult(ctx, holder); err != nil {
		t.Fatal(err)
	}
	// Once the child is free, the next recovery rolls it back.
	if _, err := state.recoverSuspension(ctx, childID, nil); err == nil || !strings.Contains(errorChainText(err), "#1957") {
		t.Fatalf("recovery refusal = %v, want cross-OS wake refusal", err)
	}
	requireIdleParkedRecoveryRollback(t, childID, episode)
}

func TestIdleParkedChecksWakeDestination(t *testing.T) {
	const id = "22222222222222222222222222222222"
	original := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows}, Permissions: core.PermissionModeGuardian, WorkspacePrefix: `.local\share\hel\workspaces`}
	config := core.DefaultConfig()
	config.Targets["win"] = original
	session := runtimeTestSession(id, "workspace", core.SessionStateParked)
	session.TargetTemplateID = "win"
	settings := core.TargetRuntimeSettingsFromTemplate(original)
	session.TargetRuntime = &settings
	state := core.NewStateState()
	state.Sessions.Insert(id, session)
	loaded := &controller.Controller{Config: config, State: state}
	if err := idleParkedSupportRefusal(loaded, &session); err != nil {
		t.Fatal(err)
	}
	moved := original
	moved.SSH.Host = "other.test"
	loaded.Config.Targets["win"] = moved
	if err := idleParkedSupportRefusal(loaded, &session); err == nil {
		t.Fatal("accepted repointed Windows target")
	}
	moved.SSH.Os = core.SshHostOsPosix
	loaded.Config.Targets["win"] = moved
	if err := idleParkedSupportRefusal(loaded, &session); err == nil || !strings.Contains(err.Error(), "#1957") {
		t.Fatalf("cross-OS refusal = %v", err)
	}
}

func TestIdleParkedRechecksWakeDestinationAfterSweep(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	workspace, err := store.CreateWorkspace("Idle wake repointed")
	resumeMust(t, err)
	parent := runtimeTestSession("11111111111111111111111111111111", workspace.ID, core.SessionStateRunning)
	resumeSaveSession(t, &parent)
	child := runtimeTestSession("22222222222222222222222222222222", workspace.ID, core.SessionStateParked)
	child.TargetTemplateID = "repointed"
	original := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "posix.test", Os: core.SshHostOsPosix}, WorkspacePrefix: ".local/share/hel/workspaces", Permissions: core.PermissionModeGuardian}
	settings := core.TargetRuntimeSettingsFromTemplate(original)
	child.TargetRuntime = &settings
	child.Target = core.TargetLocatorSshBare{Host: "posix.test", Workspace: ".local/share/hel/workspaces/" + child.ID}
	child.UpdatedAt = core.FormatChronoRFC3339(time.Now().Add(-25 * time.Hour))
	_, _, err = core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		config.Targets["repointed"] = original
		return struct{}{}, nil
	})
	resumeMust(t, err)
	relation := runtimeTestSubagent(child.ID, parent.ID)
	relation.Orchestrator = true
	resumeRegisterSubagent(t, &child, relation, true)
	resumeMust(t, store.SaveParkedSubagentSession(&child, child.UpdatedAt))
	state, manager := resumeStoreRuntimeWithManager(t, child.ID)
	followActiveTestStore(t, state)
	resumeMust(t, manager.publisher.Publish(t.Context(), child.ID, client.ManagedSessionView{Connected: true}))
	resumeWaitConnected(t, manager, child.ID)
	reached, proceed, remove := hookPair(&suspendPreparedTestHook)
	defer remove()
	sweep := idleParkedSuspender{state: state, cfg: idleParkedSuspendConfig{now: time.Now, threshold: 24 * time.Hour}}
	done := make(chan error, 1)
	go func() { done <- sweep.runOnce(t.Context()) }()
	waitHook(t, reached, "idle preparation after sweep")
	_, _, err = core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		changed := original
		changed.SSH.Os = core.SshHostOsWindows
		changed.WorkspacePrefix = `.local\share\hel\workspaces`
		config.Targets["repointed"] = changed
		return struct{}{}, nil
	})
	resumeMust(t, err)
	proceed <- struct{}{}
	resumeMust(t, <-done)
	if saved := resumeDurableRecord(t, child.ID); saved.State != core.SessionStateParked || saved.Target == nil {
		t.Fatalf("child after repoint = %+v", saved)
	}
	handle, err := manager.control.FindSession(t.Context(), child.ID)
	resumeMust(t, err)
	if handle == nil || !handle.CurrentView().Connected {
		t.Fatal("parked child lost its connected worker")
	}
	exists, err := store.MailboxEventExists(core.SubagentAutoSuspendBlockedKey(parent.ID, child.ID, child.UpdatedAt))
	resumeMust(t, err)
	if !exists {
		t.Fatal("wake destination refusal did not notify parent")
	}
}

func TestIdleParkedSkipsRemovedHostBeforeAndAfterPreparation(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	parent := runtimeTestSession("parent", core.DefaultWorkspaceID, core.SessionStateRunning)
	resumeSaveSession(t, &parent)
	child := runtimeTestSession("child", parent.WorkspaceID, core.SessionStateParked)
	machine, err := core.NewMachineID("removed")
	resumeMust(t, err)
	child.MachineID = &machine
	child.TargetTemplateID = "removed"
	child.Target = core.TargetLocatorSshBare{Host: "removed.example.test", Workspace: "/workspace/child"}
	child.UpdatedAt = core.FormatChronoRFC3339(time.Now().Add(-25 * time.Hour))
	relation := runtimeTestSubagent(child.ID, parent.ID)
	relation.Orchestrator = true
	resumeRegisterSubagent(t, &child, relation, true)
	resumeMust(t, store.SaveParkedSubagentSession(&child, child.UpdatedAt))
	state := testRuntimeStateLoadingTheStore(t)
	sweep := idleParkedSuspender{state: state, cfg: idleParkedSuspendConfig{now: time.Now, threshold: 24 * time.Hour}}
	checkSkipped := func() {
		t.Helper()
		exists, err := store.MailboxEventExists(core.SubagentAutoSuspendBlockedKey(parent.ID, child.ID, child.UpdatedAt))
		resumeMust(t, err)
		saved := resumeDurableRecord(t, child.ID)
		if exists || len(sweep.retries) != 0 || saved.State != core.SessionStateParked {
			t.Fatalf("notice = %v, retries = %v, state = %s", exists, sweep.retries, saved.State)
		}
	}
	// The startup sweep precedes the removed-host watcher. An old backoff
	// must disappear because this placement is no longer a candidate.
	sweep.retries = map[idleParkedKey]idleParkedRetry{{child.ID, child.UpdatedAt}: {next: time.Now().Add(time.Hour)}}
	resumeMust(t, sweep.runOnce(t.Context()))
	checkSkipped()

	// A rename keeps the host eligible. Remove it during preparation,
	// before the admitted lifecycle reads its configuration.
	resumeMust(t, os.MkdirAll(filepath.Dir(core.ConfigPath()), 0o755))
	resumeMust(t, os.WriteFile(core.ConfigPath(), []byte("version = 1\n[machines.renamed]\nkind = \"ssh\"\nhost = \"removed.example.test\"\n[targets.removed]\nkind = \"bare\"\nmachine = \"renamed\"\n"), 0o600))
	reached, proceed, remove := hookPair(&suspendPreparedTestHook)
	defer remove()
	done := make(chan error, 1)
	go func() { done <- sweep.runOnce(t.Context()) }()
	waitHook(t, reached, "preparation for renamed host")
	resumeMust(t, os.WriteFile(core.ConfigPath(), nil, 0o600))
	proceed <- struct{}{}
	resumeMust(t, <-done)
	checkSkipped()
}

func (e reconcileTestExports) HoldChildSettlement(ctx context.Context, id string) (childReview, func()) {
	return e.ChildReview(ctx, id), func() {}
}
