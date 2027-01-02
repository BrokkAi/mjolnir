package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/review"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

func TestEc2ReplacementFencingGroupReservation(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	state := testRuntimeState(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	ids := []string{"parent", "child"}
	gates, release, ok := state.reserveFenceGroup(ids)
	if !ok || len(gates) != len(ids) {
		t.Fatal("group reservation failed")
	}
	defer func() {
		if release != nil {
			release()
		}
	}()
	if _, _, ok := state.reserveFenceGroup(ids); ok {
		t.Fatal("group was reserved twice")
	}
	waiting := startLifecycleCall(t, func() (lifecycleWatch, error) {
		return state.startOrJoinLifecycle(ctx, "child", lifecycleKindResume, lifecycleDoneWork)
	})
	lifecycleRegistryWait(t, "resume to queue", func() bool { return lifecycleRegistryIntents(state, "child") == 1 })
	waiting.pending(t, "resume while fenced")
	published := func(id string) *wiretypes.RuntimeLifecycleView {
		for _, view := range state.ActiveLifecycles() {
			if view.SessionID == id {
				return &view
			}
		}
		return nil
	}
	// Clients see a fence of any session as an operation nobody can cancel.
	for _, id := range ids {
		if view := published(id); view == nil || view.Kind != wiretypes.RuntimeLifecycleKindStopSubagent || view.Cancellable {
			t.Fatalf("the fence of %s is published as %+v", id, view)
		}
	}
	input := make(chan error, 1)
	go func() {
		done, err := state.EnsureSessionAwakeForInput(ctx, "parent")
		if err == nil {
			done()
		}
		input <- err
	}()
	stillWaiting(t, input, "input to a fenced session")
	release()
	release = nil
	if err := waitForResult(t, input, "input to a fenced session"); err != nil {
		t.Fatal(err)
	}
	// A park of the same top-level session is not one.
	finish := make(chan struct{})
	park, err := state.startOrJoinLifecycle(ctx, "parent", lifecycleKindPark, closeTestWaiter(finish))
	if err != nil {
		t.Fatal(err)
	}
	defer park.Close()
	if view := published("parent"); view != nil {
		t.Fatalf("the park is published as %+v", view)
	}
	close(finish)
	watch, err := waiting.await(t, "resume")
	if err != nil {
		t.Fatal(err)
	}
	defer watch.Close()
}

func TestEc2ReplacementParentReconciliationCancelsOrphanedReview(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	row := core.Ec2HostReplacementRecord{TargetName: "host", ReplacementID: "replacement", OldOperation: "old", Phase: core.Ec2ReplacementPhaseFencing, StartedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z"}
	if _, _, err := store.ClaimEc2HostReplacement(row); err != nil {
		t.Fatal(err)
	}
	identity := "/ec2/old/id_ed25519"
	parent := runtimeTestSession("review-parent", core.DefaultWorkspaceID, core.SessionStateRunning)
	parent.Target = core.TargetLocatorSshBare{Host: "old-host", Workspace: "/work/review-parent"}
	runtime := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
	runtime.Kind = core.LocatorKindName(parent.Target)
	runtime.Connection = core.TargetConnectionSsh{SSH: core.SshConnection{Host: "old-host", IdentityFile: &identity}}
	parent.TargetRuntime = &runtime
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	reviewer := runtimeTestSession("remote-reviewer", core.DefaultWorkspaceID, core.SessionStateDisconnected)
	reviewer.Target = core.TargetLocatorSshBare{Host: "another-host", Workspace: "/work/remote-reviewer"}
	reviewerRuntime := runtime
	reviewerRuntime.Connection = core.TargetConnectionSsh{SSH: core.SshConnection{Host: "another-host"}}
	reviewer.TargetRuntime = &reviewerRuntime
	relation := runtimeTestSubagent(reviewer.ID, parent.ID)
	relation.Kind = core.SubagentKindReviewer
	if err := store.RegisterSubagentWithStartup(&reviewer, &relation, nil, nil, nil, true); err != nil {
		t.Fatal(err)
	}
	reviewID := "review-on-dead-parent"
	driver, _ := review.TurnReviewDriverStart(core.TurnReviewSeed{Task: "review", UserMessages: []core.UserMessage{}, Declined: []core.ReviewOverride{}}, reviewID, 1)
	driver.DeltaCaptured([]core.RepoDelta{{Root: t.TempDir(), CurrentTree: "new", Patch: "+change", ChangedLines: 1}})
	if err := store.SaveTurnReviewState(parent.ID, &core.TurnReviewState{OpenReviews: []core.OpenReview{{Active: &reviewID, ActiveGroup: &core.ActiveReviewGroup{Driver: driver.Snapshot(), Reviewers: []core.ResolvedReviewSettings{{}}, Registrations: []core.ReviewerRegistration{{Role: "reviewer-1", RequestKey: relation.RequestKey, ChildSessionID: &reviewer.ID}}}}}}); err != nil {
		t.Fatal(err)
	}
	state, _, _ := testRuntimeStateLoadingTheStoreWithLiveRecovery(t)
	pollDaemonTest(t, 10*time.Second, "review restoration", func() bool { _, ok := state.ReviewHost().View(parent.ID); return ok })
	if _, err := state.fenceConfirmedDeadEc2Host(ctx, row, identity); err != nil {
		t.Fatal(err)
	}
	resumed, err := store.ReadDurableSessionRecord(parent.ID)
	if err != nil || resumed == nil {
		t.Fatalf("load parent: %v", err)
	}
	resumed.State = core.SessionStateRunning
	resumed.UpdatedAt = time.Now().UTC().Add(time.Second).Format(time.RFC3339Nano)
	if err := store.SaveSession(resumed); err != nil {
		t.Fatal(err)
	}
	pollDaemonTest(t, 10*time.Second, "review cancellation", func() bool { open, err := state.ReviewHost().HasOpenReview(ctx, parent.ID); return err == nil && !open })
}

func TestEc2ReplacementParentReconciliationRestoresDeadReviewer(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	row := core.Ec2HostReplacementRecord{TargetName: "host", ReplacementID: "replacement", OldOperation: "old", Phase: core.Ec2ReplacementPhaseFencing, StartedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z"}
	if _, _, err := store.ClaimEc2HostReplacement(row); err != nil {
		t.Fatal(err)
	}
	parent := runtimeTestSession("live-parent", core.DefaultWorkspaceID, core.SessionStateRunning)
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	identity := "/ec2/old/id_ed25519"
	reviewer := runtimeTestSession("dead-reviewer", core.DefaultWorkspaceID, core.SessionStateDisconnected)
	reviewer.Target = core.TargetLocatorSshBare{Host: "host", Workspace: "/work/dead-reviewer"}
	runtime := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
	runtime.Kind = core.LocatorKindName(reviewer.Target)
	runtime.Connection = core.TargetConnectionSsh{SSH: core.SshConnection{Host: "host", IdentityFile: &identity}}
	reviewer.TargetRuntime = &runtime
	relation := runtimeTestSubagent(reviewer.ID, parent.ID)
	relation.Kind = core.SubagentKindReviewer
	if err := store.RegisterSubagentWithStartup(&reviewer, &relation, nil, nil, nil, true); err != nil {
		t.Fatal(err)
	}
	reviewID := "review-with-dead-reviewer"
	driver, _ := review.TurnReviewDriverStart(core.TurnReviewSeed{Task: "review", UserMessages: []core.UserMessage{}, Declined: []core.ReviewOverride{}}, reviewID, 1)
	driver.DeltaCaptured([]core.RepoDelta{{Root: t.TempDir(), CurrentTree: "new", Patch: "+change", ChangedLines: 1}})
	if err := store.SaveTurnReviewState(parent.ID, &core.TurnReviewState{OpenReviews: []core.OpenReview{{Active: &reviewID, ActiveGroup: &core.ActiveReviewGroup{Driver: driver.Snapshot(), Reviewers: []core.ResolvedReviewSettings{{}}, Registrations: []core.ReviewerRegistration{{Role: "reviewer-1", RequestKey: relation.RequestKey, ChildSessionID: &reviewer.ID}}}}}}); err != nil {
		t.Fatal(err)
	}
	state, _, _ := testRuntimeStateLoadingTheStoreWithLiveRecovery(t)
	if err := state.ReviewHost().Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := state.fenceConfirmedDeadEc2Host(ctx, row, identity); err != nil {
		t.Fatal(err)
	}
	_, _, _ = testRuntimeStateLoadingTheStoreWithLiveRecovery(t)
	pollDaemonTest(t, 10*time.Second, "restored reviewer to settle", func() bool {
		finished, err := store.FinishedReviewOf(parent.ID, &reviewID)
		return err == nil && finished != nil
	})
}

func TestEc2ReplacementFencingGroupReplayAndContestedLifecycles(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	row := core.Ec2HostReplacementRecord{TargetName: "host", ReplacementID: "replacement", OldOperation: "old", Phase: core.Ec2ReplacementPhaseFencing, StartedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z"}
	if _, _, err := store.ClaimEc2HostReplacement(row); err != nil {
		t.Fatal(err)
	}
	identity := "/ec2/old/id_ed25519"
	for _, id := range []string{"mirrored", "unmirrored", "contested", "mounted", "archive", "moving", "stopped-pending", "stopped-nil"} {
		s := runtimeTestSession(id, core.DefaultWorkspaceID, core.SessionStateRunning)
		s.Target = core.TargetLocatorSshBare{Host: "host", Workspace: "/work/" + id}
		runtime := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
		runtime.Kind = core.LocatorKindName(s.Target)
		runtime.Connection = core.TargetConnectionSsh{SSH: core.SshConnection{Host: "host", IdentityFile: &identity}}
		s.TargetRuntime = &runtime
		if strings.HasPrefix(id, "stopped-") {
			s.State = core.SessionStateStopped
		}
		if id == "stopped-nil" {
			s.Target = nil
		}
		if id == "mounted" {
			s.AdditionalMounts = []core.AdditionalMount{{Source: "/host", Destination: "/guest", Access: core.MountAccessRw}}
		}
		if id == "archive" {
			s.Checkpoint = &core.CheckpointMetadata{ArchivePath: "archive", Sha256: strings.Repeat("a", 64), CreatedAt: "2026-01-01T00:00:00Z"}
		}
		if err := store.SaveSession(&s); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.PublishGeneration("mirrored", 1, 1, "build", store.MirrorManifestSHA256([]byte("{}")), false); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PublishGeneration("mounted", 1, 1, "build", store.MirrorManifestSHA256([]byte("{}")), false); err != nil {
		t.Fatal(err)
	}
	moving, err := store.ReadDurableSessionRecord("moving")
	if err != nil || moving == nil {
		t.Fatalf("moving session: %v", err)
	}
	destination := "destination"
	move := core.MoveOperation{OperationID: "move-one", Selection: core.MoveSelection{SessionID: moving.ID, TargetTemplateID: &destination}, SourceProfileID: moving.LastProfile, SourceTargetTemplateID: moving.TargetTemplateID, SourceTarget: moving.Target, ConfigurationFingerprint: "fingerprint", RecoverySession: moving, Queue: core.ResumeQueueDispositionStart, Phase: core.MovePhaseCapturing, CreatedAt: moving.CreatedAt, UpdatedAt: moving.UpdatedAt}
	if err := store.SaveMoveOperation(&move); err != nil {
		t.Fatal(err)
	}
	state, _, _ := testRuntimeStateLoadingTheStoreWithLiveRecovery(t)
	started, finish := make(chan struct{}), make(chan struct{})
	work, err := state.startOrJoinLifecycle(ctx, "contested", lifecycleKindResume, func(ctx context.Context, _ *RuntimeState, _ string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
		close(started)
		select {
		case <-finish:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return daemonLifecycleResultDone{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer work.Close()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	closeCall := startLifecycleCall(t, func() (lifecycleWatch, error) {
		return state.startOrJoinLifecycle(ctx, "contested", lifecycleKindSuspend, lifecycleDoneWork)
	})
	moveCall := startLifecycleCall(t, func() (lifecycleWatch, error) {
		return state.startOrJoinLifecycle(ctx, "contested", lifecycleKindMove, lifecycleDoneWork)
	})
	lifecycleRegistryWait(t, "Close and Move to queue", func() bool { return lifecycleRegistryIntents(state, "contested") == 2 })
	summary, err := state.fenceConfirmedDeadEc2Host(ctx, row, identity)
	if err != nil {
		close(finish)
		t.Fatal(err)
	}
	if !slices.Contains(summary.SkippedSessions, "contested") || !slices.Contains(summary.SkippedSessions, "moving") || !slices.Contains(summary.SkippedSessions, "stopped-pending") || slices.Contains(summary.FencedSessions, "stopped-nil") || !slices.Contains(summary.FencedSessions, "mirrored") || !slices.Contains(summary.FencedSessions, "unmirrored") {
		close(finish)
		t.Fatalf("summary: %#v", summary)
	}
	if current, err := store.ReadDurableSessionRecord("contested"); err != nil || current == nil || current.Target == nil {
		close(finish)
		t.Fatalf("contested: %#v %v", current, err)
	}
	env, err := store.SessionEnvironment("moving")
	if err != nil || env == nil || env.Phase == store.EnvironmentPhaseReclaimed {
		close(finish)
		t.Fatalf("moving environment: %#v %v", env, err)
	}
	replacement, err := store.LoadEc2HostReplacement("host")
	if err != nil || replacement == nil || len(replacement.SessionsToResume) != 1 {
		close(finish)
		t.Fatalf("candidates: %#v %v", replacement, err)
	}
	version := replacement.SessionsToResume[0].ExpectedUpdatedAt
	for id, wanted := range map[string]core.SessionState{"unmirrored": core.SessionStateLost, "archive": core.SessionStateError, "mounted": core.SessionStateError} {
		current, err := store.ReadDurableSessionRecord(id)
		if err != nil || current == nil || current.State != wanted || current.Target != nil {
			close(finish)
			t.Fatalf("%s: %#v %v", id, current, err)
		}
	}
	second, err := state.fenceConfirmedDeadEc2Host(ctx, row, identity)
	if err != nil {
		close(finish)
		t.Fatal(err)
	}
	if len(second.FencedSessions) != 0 {
		close(finish)
		t.Fatalf("replayed: %#v", second)
	}
	replacement, err = store.LoadEc2HostReplacement("host")
	if err != nil || len(replacement.SessionsToResume) != 1 || replacement.SessionsToResume[0].ExpectedUpdatedAt != version {
		close(finish)
		t.Fatalf("changed candidate: %#v %v", replacement, err)
	}
	notices, err := store.LoadSessionNotices("mounted")
	if err != nil || len(notices) != 1 {
		close(finish)
		t.Fatalf("mount notices: %#v %v", notices, err)
	}
	close(finish)
	for _, call := range []*lifecycleCall{closeCall, moveCall} {
		watch, err := call.await(t, "queued lifecycle")
		if err != nil {
			t.Fatal(err)
		}
		watch.Close()
	}
}

func TestEc2ReplacementFencingGroupReservationRollsBack(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	state := testRuntimeState(t)
	gate, refusal := state.sessionGate().TryEnterForeground("child", "test", core.LifecycleOriginPerson)
	if refusal != nil {
		t.Fatal(refusal)
	}
	defer gate.Release()
	if _, _, ok := state.reserveFenceGroup([]string{"parent", "child"}); ok {
		t.Fatal("reserved group with busy child")
	}
	parent, refusal := state.sessionGate().TryEnterForeground("parent", "test", core.LifecycleOriginPerson)
	if refusal != nil {
		t.Fatal("parent admission leaked after failed group reservation")
	}
	parent.Release()
}

func TestEc2ReplacementFencingBorrowedEnvironment(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	row := core.Ec2HostReplacementRecord{TargetName: "host", ReplacementID: "replacement", OldOperation: "old", Phase: core.Ec2ReplacementPhaseFencing, StartedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z"}
	if _, _, err := store.ClaimEc2HostReplacement(row); err != nil {
		t.Fatal(err)
	}
	identity := "/ec2/old/id_ed25519"
	parent := runtimeTestSession("group-owner", core.DefaultWorkspaceID, core.SessionStateRunning)
	parent.Target = core.TargetLocatorSshPodman{Host: "host", ContainerID: "group-container", WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
	runtime := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
	runtime.Kind = core.LocatorKindName(parent.Target)
	runtime.Connection = core.TargetConnectionSsh{SSH: core.SshConnection{Host: "host", IdentityFile: &identity}}
	parent.TargetRuntime = &runtime
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	child := runtimeTestSession("group-child", core.DefaultWorkspaceID, core.SessionStateRunning)
	child.Target = core.TargetLocatorSshPodman{Host: "host", ContainerID: "group-container", WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}, BorrowedFrom: &parent.ID}
	child.TargetRuntime = &runtime
	relation := runtimeTestSubagent(child.ID, parent.ID)
	relation.Orchestrator = true
	if err := store.SaveSubagentSession(&child, &relation); err != nil {
		t.Fatal(err)
	}
	reviewer := runtimeTestSession("group-reviewer", core.DefaultWorkspaceID, core.SessionStateRunning)
	reviewer.Target = core.TargetLocatorSshPodman{Host: "host", ContainerID: "group-container", WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}, BorrowedFrom: &parent.ID}
	reviewer.TargetRuntime = &runtime
	reviewerRelation := runtimeTestSubagent(reviewer.ID, child.ID)
	reviewerRelation.Kind = core.SubagentKindReviewer
	if err := store.SaveSubagentSession(&reviewer, &reviewerRelation); err != nil {
		t.Fatal(err)
	}
	state, _, _ := testRuntimeStateLoadingTheStoreWithLiveRecovery(t)
	groups, err := ec2FenceGroups(identity)
	if err != nil || len(groups) != 1 || groups[0].environment == nil {
		t.Fatalf("expected one environment: %#v %v", groups, err)
	}
	backend, err := targets.BackendLocator(parent.Target, &parent, &core.Config{})
	if err != nil {
		t.Fatal(err)
	}
	cache := workerstaging.CatalogCacheFor(&backend)
	cache.WithEnvironment(groups[0].environment.ID).Store("profile", "key", "catalog")
	stale := row
	stale.ReplacementID = "superseded"
	if _, skipped, err := state.fenceEc2Group(ctx, &stale, identity, groups[0]); err != nil || !skipped {
		t.Fatalf("stale fence skipped=%v err=%v", skipped, err)
	}
	if _, ok := cache.Load("profile", "key"); !ok {
		t.Fatal("skipped fence evicted the catalog")
	}
	summary, err := state.fenceConfirmedDeadEc2Host(ctx, row, identity)
	if err != nil {
		t.Fatal(err)
	}
	if len(summary.FencedSessions) != 3 || !slices.Contains(summary.DeadReviewers, reviewer.ID) {
		t.Fatalf("summary: %#v", summary)
	}
	if _, ok := cache.Load("profile", "key"); ok {
		t.Fatal("fenced environment retained its catalog")
	}
	for _, id := range []string{parent.ID, child.ID, reviewer.ID} {
		s, err := store.ReadDurableSessionRecord(id)
		if err != nil || s == nil || s.State != core.SessionStateLost || s.Target != nil {
			t.Fatalf("%s: %#v %v", id, s, err)
		}
	}
}

func TestEc2ReplacementFencingRetriesLiveSyncLease(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	row := core.Ec2HostReplacementRecord{TargetName: "host", ReplacementID: "replacement", OldOperation: "old", Phase: core.Ec2ReplacementPhaseFencing, StartedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z"}
	if _, _, err := store.ClaimEc2HostReplacement(row); err != nil {
		t.Fatal(err)
	}
	identity := "/ec2/old/id_ed25519"
	session := runtimeTestSession("busy", core.DefaultWorkspaceID, core.SessionStateRunning)
	session.Target = core.TargetLocatorSshBare{Host: "host", Workspace: "/work/busy"}
	runtime := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
	runtime.Kind = core.LocatorKindName(session.Target)
	runtime.Connection = core.TargetConnectionSsh{SSH: core.SshConnection{Host: "host", IdentityFile: &identity}}
	session.TargetRuntime = &runtime
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	state, _, _ := testRuntimeStateLoadingTheStoreWithLiveRecovery(t)
	guard, ok := state.sessionGate().ProjectMemorySyncSlot(session.ID).TryExclusive()
	if !ok {
		t.Fatal("could not hold sync slot")
	}
	finished := make(chan error, 1)
	go func() { _, err := state.fenceConfirmedDeadEc2Host(ctx, row, identity); finished <- err }()
	select {
	case err := <-finished:
		guard.Release()
		t.Fatalf("fenced with sync held: %v", err)
	case <-time.After(250 * time.Millisecond):
	}
	stored, err := store.ReadDurableSessionRecord(session.ID)
	if err != nil || stored == nil || stored.Target == nil {
		guard.Release()
		t.Fatalf("changed while busy: %#v %v", stored, err)
	}
	guard.Release()
	select {
	case err := <-finished:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	stored, err = store.ReadDurableSessionRecord(session.ID)
	if err != nil || stored == nil || stored.State != core.SessionStateLost || stored.Target != nil {
		t.Fatalf("after release: %#v %v", stored, err)
	}
}

func TestEc2ReplacementParentReconciliationAndReviewHostReplay(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	row := core.Ec2HostReplacementRecord{TargetName: "host", ReplacementID: "replacement", OldOperation: "old", Phase: core.Ec2ReplacementPhaseFencing, StartedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z"}
	if _, _, err := store.ClaimEc2HostReplacement(row); err != nil {
		t.Fatal(err)
	}
	parent := runtimeTestSession("parent", core.DefaultWorkspaceID, core.SessionStateRunning)
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	identity := "/ec2/old/id_ed25519"
	for _, tc := range []struct {
		id    string
		state core.SessionState
	}{{"lost-child", core.SessionStateRunning}, {"parked-child", core.SessionStateParked}, {"mirror-child", core.SessionStateRunning}, {"resumed-child", core.SessionStateRunning}, {"failed-child", core.SessionStateRunning}, {"skipped-child", core.SessionStateRunning}} {
		child := runtimeTestSession(tc.id, core.DefaultWorkspaceID, tc.state)
		child.Target = core.TargetLocatorSshBare{Host: "host", Workspace: "/work/" + tc.id}
		runtime := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
		runtime.Kind = core.LocatorKindName(child.Target)
		runtime.Connection = core.TargetConnectionSsh{SSH: core.SshConnection{Host: "host", IdentityFile: &identity}}
		child.TargetRuntime = &runtime
		relation := runtimeTestSubagent(tc.id, parent.ID)
		if err := store.RegisterSubagentWithStartup(&child, &relation, nil, nil, nil, true); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"mirror-child", "resumed-child", "failed-child", "skipped-child"} {
		if _, err := store.PublishGeneration(id, 1, 1, "build", store.MirrorManifestSHA256([]byte("{}")), false); err != nil {
			t.Fatal(err)
		}
	}
	state, _, _ := testRuntimeStateLoadingTheStoreWithLiveRecovery(t)
	summary, err := state.fenceConfirmedDeadEc2Host(ctx, row, identity)
	if err != nil {
		t.Fatal(err)
	}
	if len(summary.FencedSessions) != 6 {
		t.Fatalf("fence summary: %#v", summary)
	}
	resumed, err := store.ReadDurableSessionRecord("resumed-child")
	if err != nil || resumed == nil {
		t.Fatalf("resumed child: %v", err)
	}
	staleVersion := resumed.UpdatedAt
	resumed.State = core.SessionStateRunning
	resumed.UpdatedAt = time.Now().UTC().Add(time.Second).Format(time.RFC3339Nano)
	if err := store.SaveSession(resumed); err != nil {
		t.Fatal(err)
	}
	stale := store.SubagentFinishReport{ObservedState: core.SessionStateError, ObservedUpdatedAt: staleVersion, Identity: core.SubagentFinishIdentity{Kind: core.SubagentFinishIdentityTerminal, State: "error"}, Report: core.SubagentFinishedReport{ChildSessionID: resumed.ID, TaskName: "task", State: "error", Finished: true}}
	if err := store.EnqueueSubagentReports(parent.ID, []store.SubagentFinishReport{stale}, nil); err != nil {
		t.Fatal(err)
	}
	// Recreate the runtime and review host from the durable writer state.
	restarted, _, _ := testRuntimeStateLoadingTheStoreWithLiveRecovery(t)
	// Until its startup sweep ends, the review host holds every report.
	reviewHostReady(t, restarted)
	backend := NewApiBackend(restarted.sessionManager.Client(), noSessionStates, delegationExports{restarted})
	for range 2 {
		if err := backend.reconcileParentReports(ctx, parent.ID); err != nil {
			t.Fatal(err)
		}
	}
	reports := reportsByChild(t)
	if reports["lost-child"] != 1 || reports["parked-child"] != 0 || reports["mirror-child"] != 0 || reports["resumed-child"] != 0 || reports["failed-child"] != 0 || reports["skipped-child"] != 0 {
		t.Fatalf("reports: %v", reports)
	}
	if _, changed, err := store.UpdateEc2HostReplacementCAS("host", "replacement", core.Ec2ReplacementPhaseFencing, func(row *core.Ec2HostReplacementRecord) error {
		row.ResumedSessions = map[string]string{"failed-child": "failed", "skipped-child": "skipped"}
		return nil
	}); err != nil || !changed {
		t.Fatalf("settle candidates: %v %v", changed, err)
	}
	if err := backend.reconcileParentReports(ctx, parent.ID); err != nil {
		t.Fatal(err)
	}
	reports = reportsByChild(t)
	if reports["failed-child"] != 1 || reports["skipped-child"] != 1 || reports["mirror-child"] != 0 {
		t.Fatalf("reports after failures: %v", reports)
	}
	if _, changed, err := store.UpdateEc2HostReplacementCAS("host", "replacement", core.Ec2ReplacementPhaseFencing, func(row *core.Ec2HostReplacementRecord) error { row.Phase = core.Ec2ReplacementPhasePaused; return nil }); err != nil || !changed {
		t.Fatalf("pause: %v %v", changed, err)
	}
	if err := backend.reconcileParentReports(ctx, parent.ID); err != nil {
		t.Fatal(err)
	}
	reports = reportsByChild(t)
	if reports["lost-child"] != 1 || reports["parked-child"] != 0 || reports["mirror-child"] != 1 || reports["failed-child"] != 1 || reports["skipped-child"] != 1 {
		t.Fatalf("reports after pause: %v", reports)
	}
}

func TestEc2ReplacementFencingDrainsUnparkAndBorrowedCreate(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	row := core.Ec2HostReplacementRecord{TargetName: "host", ReplacementID: "replacement", OldOperation: "old", Phase: core.Ec2ReplacementPhaseFencing, StartedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z"}
	if _, _, err := store.ClaimEc2HostReplacement(row); err != nil {
		t.Fatal(err)
	}
	identity := "/ec2/old/id_ed25519"
	parent := ec2PodmanTestSession(identity, "owner", "group", core.SessionStateRunning, nil)
	parked := ec2PodmanTestSession(identity, "parked", "parked", core.SessionStateParked, nil)
	for _, s := range []*core.SessionRecord{&parent, &parked} {
		if err := store.SaveSession(s); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.PublishGeneration(parent.ID, 1, 1, "build", store.MirrorManifestSHA256([]byte("{}")), false); err != nil {
		t.Fatal(err)
	}
	child := ec2PodmanTestSession(identity, "child", "group", core.SessionStateProvisioning, &parent.ID)
	relation := runtimeTestSubagent(child.ID, parent.ID)
	if err := store.SaveSubagentSession(&child, &relation); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	for id, kind := range map[string]lifecycleKind{parked.ID: lifecycleKindUnpark, child.ID: lifecycleKindCreate} {
		started := make(chan LifecycleControl, 1)
		work, err := state.startOrJoinLifecycle(ctx, id, kind, func(_ context.Context, _ *RuntimeState, _ string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
			started <- control
			for !control.Cancelled.Load() {
				if !sleepUnlessDone(ctx, time.Millisecond) {
					return nil, ctx.Err()
				}
			}
			if id == child.ID {
				child.State = core.SessionStateStartupCleanup
				child.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
				if err := store.SaveLifecycleSession(&child); err != nil {
					t.Errorf("record startup cleanup: %v", err)
					return nil, err
				}
			}
			return daemonLifecycleResultDone{}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		defer work.Close()
		select {
		case control := <-started:
			defer func() {
				if !control.Cancelled.Load() {
					t.Errorf("%s not cancelled", id)
				}
			}()
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	summary, err := state.fenceConfirmedDeadEc2Host(ctx, row, identity)
	if err != nil || len(summary.FencedSessions) != 3 || len(summary.SkippedSessions) != 0 {
		t.Fatalf("summary: %#v %v", summary, err)
	}
	replacement, err := store.LoadEc2HostReplacement(row.TargetName)
	if err != nil || len(replacement.SessionsToResume) != 1 || replacement.SessionsToResume[0].SessionID != parent.ID {
		t.Fatalf("resume: %#v %v", replacement, err)
	}
	for id, want := range map[string]core.SessionState{parent.ID: core.SessionStateError, child.ID: core.SessionStateLost, parked.ID: core.SessionStateLost} {
		s, err := store.ReadDurableSessionRecord(id)
		if err != nil || s == nil || s.State != want || s.Target != nil {
			t.Fatalf("%s: %#v %v", id, s, err)
		}
	}
}

func TestEc2ReplacementFencingInterruptsCommittedBorrowers(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	row := core.Ec2HostReplacementRecord{TargetName: "host", ReplacementID: "replacement", OldOperation: "old", Phase: core.Ec2ReplacementPhaseFencing, StartedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z"}
	if _, _, err := store.ClaimEc2HostReplacement(row); err != nil {
		t.Fatal(err)
	}
	identity := "/ec2/old/id_ed25519"
	parent := ec2PodmanTestSession(identity, "parent-owner", strings.Repeat("a", 64), core.SessionStateRunning, nil)

	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PublishGeneration(parent.ID, 1, 1, "build", store.MirrorManifestSHA256([]byte("{}")), false); err != nil {
		t.Fatal(err)
	}
	for id, status := range map[string]core.SessionState{"parking-child": core.SessionStateRunning, "cleaning-child": core.SessionStateStartupCleanup} {
		child := ec2PodmanTestSession(identity, id, strings.Repeat("a", 64), status, &parent.ID)
		relation := runtimeTestSubagent(id, parent.ID)
		if err := store.SaveSubagentSession(&child, &relation); err != nil {
			t.Fatal(err)
		}
	}
	state := testRuntimeStateLoadingTheStore(t)
	bin := t.TempDir()
	stopping := filepath.Join(bin, "stopping")
	core.InstallScriptOnlyFake(bin, "ssh", "#!/bin/sh\ntouch "+core.PosixQuote(filepath.ToSlash(stopping))+"\nexec sleep 600\n")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := state.startStartupCleanup(ctx, "cleaning-child", &cleanupRetry{}); err != nil {
		t.Fatal(err)
	}
	pollDaemonTest(t, parkTestTimeout, "cleanup stop", func() bool { _, err := os.Stat(stopping); return err == nil })
	started := make(chan struct{})
	type parkResult struct {
		outcome daemonLifecycleResult
		err     error
	}
	parkDone := make(chan parkResult, 1)
	go func() {
		res, err := state.runHousekeepingPark(ctx, "parking-child", func(_ context.Context, _ *RuntimeState, _ string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
			wait, finish := core.CommandExecutorCancellationContext(ctx, control.executor(), "park")
			close(started)
			<-wait.Done()
			err := wait.Err()
			finish(&err)
			return nil, err
		})
		parkDone <- parkResult{outcome: res, err: err}
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	for _, id := range []string{"parking-child", "cleaning-child"} {
		control := withOwner(state, func(owner *runtimeStateOwner) LifecycleControl {
			active := owner.lifecycle[id]
			if active.requestCancel(id, "person") {
				t.Errorf("%s accepted person cancellation", id)
			}
			return active.control
		})
		if !control.isCommitted() || control.Cancelled.Load() {
			t.Fatalf("%s allowed person cancellation", id)
		}
		defer func() {
			if !control.interruptedForDeadHost() {
				t.Errorf("%s not interrupted", id)
			}
		}()
	}
	summary, err := state.fenceConfirmedDeadEc2Host(ctx, row, identity)
	if err != nil || len(summary.FencedSessions) != 3 || len(summary.SkippedSessions) != 0 {
		t.Fatalf("summary: %#v %v", summary, err)
	}
	pr := <-parkDone
	parked, ok := pr.outcome.(daemonLifecycleResultPark)
	if pr.err != nil || !ok || parked.value != core.ParkOutcomeNotRunning || parked.refused != idleParkNotRunning {
		t.Fatalf("housekeeping park outcome: %#v %v", pr.outcome, pr.err)
	}
	replacement, err := store.LoadEc2HostReplacement(row.TargetName)
	if err != nil || len(replacement.SessionsToResume) != 1 || replacement.SessionsToResume[0].SessionID != parent.ID {
		t.Fatalf("resume: %#v %v", replacement, err)
	}
	for id, want := range map[string]core.SessionState{parent.ID: core.SessionStateError, "parking-child": core.SessionStateLost, "cleaning-child": core.SessionStateLost} {
		s, err := store.ReadDurableSessionRecord(id)
		if err != nil || s == nil || s.State != want || s.Target != nil || (s.LastError != nil && strings.Contains(*s.LastError, "startup cleanup failed")) {
			t.Fatalf("%s: %#v %v", id, s, err)
		}
		notices, err := store.LoadSessionNotices(id)
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range notices {
			if strings.Contains(n.Text, "park failed") || strings.Contains(n.Text, "Cleanup after the failed launch did not finish") {
				t.Errorf("unexpected notice: %s", n.Text)
			}
		}
	}
}

type deadHostCleanupTestExecutor struct {
	core.CancellableProcessExecutor
	err error
}

func (e *deadHostCleanupTestExecutor) Execute(*core.CommandSpec) (core.CommandOutput, error) {
	return core.CommandOutput{}, e.err
}

func TestDeadHostInterruptPreservesIndependentParkAndCleanupFailures(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	identity := "/ec2/old/id_ed25519"
	parent := ec2PodmanTestSession(identity, "parent-owner", strings.Repeat("a", 64), core.SessionStateRunning, nil)
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	child := ec2PodmanTestSession(identity, "failing-child", strings.Repeat("a", 64), core.SessionStateRunning, &parent.ID)
	relation := runtimeTestSubagent(child.ID, parent.ID)
	if err := store.SaveSubagentSession(&child, &relation); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)

	// Pure dead-host cancellation normalizes both child and top-level housekeeping parks.
	res, err := state.runHousekeepingPark(ctx, parent.ID, func(_ context.Context, _ *RuntimeState, _ string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
		control.interruptForDeadHost("EC2 Spot host was terminated")
		return nil, context.Canceled
	})
	parked, ok := res.(daemonLifecycleResultPark)
	if err != nil || !ok || parked.value != core.ParkOutcomeNotRunning || parked.refused != idleParkNotRunning {
		t.Fatalf("top-level dead-host housekeeping park: %#v %v", res, err)
	}

	// Independent and mixed errors survive dead-host interruption with their notice.
	for name, injected := range map[string]error{
		"independent": errors.New("store write failed"),
		"mixed":       errors.Join(context.Canceled, errors.New("store write failed")),
	} {
		t.Run("park-"+name, func(t *testing.T) {
			_, err := state.runHousekeepingPark(ctx, child.ID, func(_ context.Context, _ *RuntimeState, _ string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
				control.interruptForDeadHost("EC2 Spot host was terminated")
				return nil, injected
			})
			var dead *parkDeadEc2Host
			if err == nil || errors.As(err, &dead) || !strings.Contains(err.Error(), "store write failed") {
				t.Fatalf("park failure masked: %v", err)
			}
			notices, err := store.LoadSessionNotices(child.ID)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, n := range notices {
				if strings.Contains(n.Text, "park failed") {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("expected park failure notice, got %#v", notices)
			}
		})
	}

	// Borrowed startup cleanup keeps independent and mixed failures visible even
	// when dead-host cancellation is set, while pure cancellation and shutdown
	// leave the pending record untouched.
	for _, tc := range []struct {
		id           string
		err          error
		shutdown     bool
		expectRecord bool
	}{
		{"cleanup-independent", errors.New("ssh exit 255"), false, true},
		{"cleanup-mixed", errors.Join(context.Canceled, errors.New("ssh exit 255")), false, true},
		{"cleanup-cancelled", core.OperationCancelled("stopped"), false, false},
		{"cleanup-shutdown", errors.New("shutdown rollback text"), true, false},
	} {
		t.Run(tc.id, func(t *testing.T) {
			c := ec2PodmanTestSession(identity, tc.id, strings.Repeat("a", 64), core.SessionStateStartupCleanup, &parent.ID)
			rel := runtimeTestSubagent(c.ID, parent.ID)
			if err := store.SaveSubagentSession(&c, &rel); err != nil {
				t.Fatal(err)
			}
			if err := state.ReloadController(ctx); err != nil {
				t.Fatal(err)
			}
			var cleanupErr error
			_, _ = state.runLifecycle(ctx, c.ID, lifecycleKindStartupCleanup, func(ctx context.Context, _ *RuntimeState, sessionID string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
				loaded, err := controller.ControllerLoad()
				if err != nil {
					return nil, err
				}
				if tc.shutdown {
					control.interrupt()
				} else {
					control.interruptForDeadHost("EC2 Spot host was terminated")
				}
				exec := &deadHostCleanupTestExecutor{CancellableProcessExecutor: control.executor(), err: tc.err}
				cleanupErr = loaded.CleanupFailedStartupControlled(ctx, sessionID, exec, nil)
				return daemonLifecycleResultDone{}, cleanupErr
			})
			if !errors.Is(cleanupErr, core.ErrRetryScheduled) {
				t.Fatalf("expected retry scheduled, got %v", cleanupErr)
			}
			got, err := store.ReadDurableSessionRecord(c.ID)
			if err != nil || got == nil {
				t.Fatalf("load session: %#v %v", got, err)
			}
			hasFailed := got.LastError != nil && strings.Contains(*got.LastError, "startup cleanup failed")
			if hasFailed != tc.expectRecord {
				t.Fatalf("last_error=%v, expectRecord=%v", got.LastError, tc.expectRecord)
			}
			notices, err := store.LoadSessionNotices(c.ID)
			if err != nil {
				t.Fatal(err)
			}
			hasNotice := false
			for _, n := range notices {
				if strings.Contains(n.Text, "Cleanup after the failed launch did not finish") {
					hasNotice = true
					break
				}
			}
			if hasNotice != tc.expectRecord {
				t.Fatalf("cleanup notice=%v, expectRecord=%v (notices=%#v)", hasNotice, tc.expectRecord, notices)
			}
		})
	}
}

func ec2PodmanTestSession(identity, id, container string, state core.SessionState, owner *string) core.SessionRecord {
	s := runtimeTestSession(id, core.DefaultWorkspaceID, state)
	s.Target = core.TargetLocatorSshPodman{Host: "host", ContainerID: container, WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}, BorrowedFrom: owner}
	runtime := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
	runtime.Kind = core.LocatorKindName(s.Target)
	runtime.Connection = core.TargetConnectionSsh{SSH: core.SshConnection{Host: "host", IdentityFile: &identity}}
	s.TargetRuntime = &runtime
	return s
}

func TestEc2ReplacementFencingHistoricalWorkers(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	row := core.Ec2HostReplacementRecord{TargetName: "host", ReplacementID: "replacement", OldOperation: "old", Phase: core.Ec2ReplacementPhaseFencing, StartedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z"}
	if _, _, err := store.ClaimEc2HostReplacement(row); err != nil {
		t.Fatal(err)
	}
	identity := "/ec2/old/id_ed25519"
	owner := ec2PodmanTestSession(identity, "owner", "group", core.SessionStateRunning, nil)
	if err := store.SaveSession(&owner); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"closed", "deleted"} {
		child := ec2PodmanTestSession(identity, id, "group", core.SessionStateRunning, &owner.ID)
		relation := runtimeTestSubagent(id, owner.ID)
		if err := store.SaveSubagentSession(&child, &relation); err != nil {
			t.Fatal(err)
		}
		child.State = core.SessionStateStopped
		child.Target = nil
		if err := store.SaveLifecycleSession(&child); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.DeleteSession("deleted"); err != nil {
		t.Fatal(err)
	}
	if deleted, err := store.ReadDurableSessionRecord("deleted"); err != nil || deleted != nil {
		t.Fatalf("deleted session: %#v %v", deleted, err)
	}
	env, err := store.SessionEnvironment("closed")
	if err != nil || env == nil || env.OwnerSessionID != owner.ID {
		t.Fatalf("closed binding: %#v %v", env, err)
	}
	workers, err := store.EnvironmentWorkers(env.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"closed", "deleted"} {
		if !slices.ContainsFunc(workers, func(worker store.EnvironmentWorker) bool { return worker.SessionID == id }) {
			t.Fatalf("missing historical worker %s", id)
		}
	}
	state := testRuntimeStateLoadingTheStore(t)
	summary, err := state.fenceConfirmedDeadEc2Host(t.Context(), row, identity)
	if err != nil || !slices.Equal(summary.FencedSessions, []string{owner.ID}) || len(summary.SkippedSessions) > 0 {
		t.Fatalf("summary: %#v %v", summary, err)
	}
	closed, err := store.ReadDurableSessionRecord("closed")
	if err != nil || closed == nil || closed.State != core.SessionStateStopped || closed.Target != nil {
		t.Fatalf("closed session: %#v %v", closed, err)
	}
}

func TestEc2ReplacementFencingRevisitsQueuedSuspendAtSwap(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	ctx, cancel := context.WithTimeout(t.Context(), lifecycleRegistryTestTimeout)
	defer cancel()
	root := t.TempDir()
	oldOp, newOp := strings.Repeat("a", 32), strings.Repeat("b", 32)
	row := core.Ec2HostReplacementRecord{TargetName: "spot", ReplacementID: "replacement", OldOperation: oldOp, Phase: core.Ec2ReplacementPhaseFencing, StartedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z"}
	if _, _, err := store.ClaimEc2HostReplacement(row); err != nil {
		t.Fatal(err)
	}
	identity := filepath.Join(root, oldOp, "id_ed25519")
	owner := ec2PodmanTestSession(identity, "owner", "group", core.SessionStateParked, nil)
	if err := store.SaveSession(&owner); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PublishGeneration(owner.ID, 1, 1, "build", store.MirrorManifestSHA256([]byte("{}")), false); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	started := make(chan LifecycleControl, 1)
	wake, err := state.startOrJoinLifecycle(ctx, owner.ID, lifecycleKindUnpark, func(_ context.Context, _ *RuntimeState, _ string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
		started <- control
		return daemonLifecycleResultDone{}, core.WaitUntilCancelled(ctx, control.Cancelled)
	})
	if err != nil {
		t.Fatal(err)
	}
	defer wake.Close()
	var control LifecycleControl
	select {
	case control = <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	release := make(chan struct{})
	entered, work := closeTestEnteredWaiter(release)
	suspend := startLifecycleCall(t, func() (lifecycleWatch, error) {
		// Queue without preempting the automatic wake so only the fence can cancel it.
		start := lifecycleStartRequest("suspend", nil, nil).automatic()
		start.queueAutomatic = true
		return state.admitLifecycle(ctx, owner.ID, lifecycleKindSuspend, start, work)
	})
	lifecycleRegistryWait(t, "queued suspend", func() bool { return lifecycleRegistryIntents(state, owner.ID) == 1 })
	if control.Cancelled.Load() {
		t.Fatal("wake cancelled before fencing")
	}
	summary, err := state.fenceConfirmedDeadEc2Host(ctx, row, identity)
	if err != nil || !control.Cancelled.Load() || !slices.Equal(summary.SkippedSessions, []string{owner.ID}) || len(summary.FencedSessions) > 0 {
		t.Fatalf("initial fence: %#v %v", summary, err)
	}
	watch := suspend.awaitStarted(t, "queued suspend")
	defer watch.Close()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	// Suspend finishes without changing the parked placement.
	close(release)
	if _, err := runtimeStateWaitLifecycleResult(ctx, watch); err != nil {
		t.Fatal(err)
	}
	// Roll forward after the configuration was swapped to the new identity.
	config := filepath.Join(root, "config.toml")
	next := filepath.Join(root, newOp, "id_ed25519")
	ssh := core.SshConnection{Host: "new", IdentityFile: &next}
	_, _, err = core.ConfigUpdateTo(config, func(c *core.Config) (struct{}, error) {
		c.Machines[core.MachineID(row.TargetName)] = core.MachineSsh{SSH: ssh, WorkspacePrefix: "work"}
		c.Targets[row.TargetName] = core.TargetTemplateSshPodman{SSH: ssh, ContainerTemplate: core.ContainerTemplate{Image: "image", PullPolicy: core.ImagePullPolicyAuto, WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{}}}
		return struct{}{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	record := controller.Ec2Record{Operation: newOp, Target: row.TargetName, HostReady: true, State: controller.Ec2RecordStateActive}
	if err := record.Save(root); err != nil {
		t.Fatal(err)
	}
	swapping, changed, err := store.UpdateEc2HostReplacementCAS(row.TargetName, row.ReplacementID, row.Phase, func(v *core.Ec2HostReplacementRecord) error {
		v.Phase = core.Ec2ReplacementPhaseSwappingTarget
		v.CompletedNewOperation = &newOp
		return nil
	})
	if err != nil || !changed {
		t.Fatalf("advance to swap: %v %v", changed, err)
	}
	resuming, cont, err := runEc2ReplacementSwapPhase(ctx, state, swapping, ec2SwapCleanDeps{recordsRoot: root, configPath: config})
	if err != nil || !cont || resuming.Phase != core.Ec2ReplacementPhaseResumingSessions || len(resuming.SessionsToResume) != 1 || resuming.SessionsToResume[0].SessionID != owner.ID {
		t.Fatalf("resume after swap: %#v %v", resuming, err)
	}
	stored, err := store.ReadDurableSessionRecord(owner.ID)
	if err != nil || stored == nil || stored.State != core.SessionStateError || stored.Target != nil {
		t.Fatalf("owner after swap: %#v %v", stored, err)
	}
}

func TestEc2ReplacementFencingPreservesWakeAfterPlacementChange(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	ctx, cancel := context.WithTimeout(t.Context(), lifecycleRegistryTestTimeout)
	defer cancel()
	oldIdentity := "/ec2/old/id_ed25519"
	old := ec2PodmanTestSession(oldIdentity, "parked", "old-container", core.SessionStateParked, nil)
	if err := store.SaveSession(&old); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	groups, err := ec2FenceGroups(oldIdentity)
	if err != nil || len(groups) != 1 || !slices.Contains(groups[0].ids, old.ID) {
		t.Fatalf("original groups: %#v %v", groups, err)
	}

	live := ec2PodmanTestSession("/ec2/live/id_ed25519", old.ID, "live-container", core.SessionStateParked, nil)
	if err := store.SaveSession(&live); err != nil {
		t.Fatal(err)
	}
	if err := state.ReloadController(ctx); err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	entered := make(chan LifecycleControl, 1)
	wait := lifecycleReleaseOrCancelledWork(release)
	wake, err := state.startOrJoinLifecycle(ctx, live.ID, lifecycleKindUnpark, func(ctx context.Context, r *RuntimeState, id string, control LifecycleControl, admission core.SessionAdmission) (daemonLifecycleResult, error) {
		entered <- control
		return wait(ctx, r, id, control, admission)
	})
	if err != nil {
		t.Fatal(err)
	}
	defer wake.Close()
	var control LifecycleControl
	select {
	case control = <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	drained, err := state.cancelDeadEc2HostLifecycles(ctx, oldIdentity, groups)
	close(release)
	if err != nil || drained || control.Cancelled.Load() {
		t.Fatalf("stale fence drained=%v cancelled=%v err=%v", drained, control.Cancelled.Load(), err)
	}
	if _, err := runtimeStateWaitLifecycleResult(ctx, wake); err != nil {
		t.Fatal(err)
	}
}

func TestEc2ReplacementFencingParkedOrchestrators(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	row := core.Ec2HostReplacementRecord{TargetName: "host", ReplacementID: "replacement", OldOperation: "old", Phase: core.Ec2ReplacementPhaseFencing, StartedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z"}
	_, _, err := store.ClaimEc2HostReplacement(row)
	resumeMust(t, err)
	parent := runtimeTestSession("parent", core.DefaultWorkspaceID, core.SessionStateRunning)
	resumeSaveSession(t, &parent)
	identity := "/ec2/old/id_ed25519"
	for _, id := range []string{"mirrored", "waking", "mounted", "unmirrored"} {
		child := ec2PodmanTestSession(identity, id, id, core.SessionStateParked, nil)
		if id == "mounted" {
			child.AdditionalMounts = []core.AdditionalMount{{Source: "/host", Destination: "/guest", Access: core.MountAccessRw}}
		}
		relation := runtimeTestSubagent(id, parent.ID)
		relation.Orchestrator = true
		resumeRegisterSubagent(t, &child, relation, true)
		if id != "unmirrored" {
			_, err := store.PublishGeneration(id, 1, 1, "build", store.MirrorManifestSHA256([]byte("{}")), false)
			resumeMust(t, err)
		}
	}
	event := core.MailboxEvent{Key: core.ParentMessageEventKey("pending"), Source: parent.ID, Wake: true, Body: core.MailboxEventBodyParentMessage{Text: "continue"}}
	encoded, err := core.SerdeJSON(event)
	resumeMust(t, err)
	_, err = store.EnqueueMailboxEvent(event.Key, "waking", string(encoded), true, true)
	resumeMust(t, err)
	state, _, _ := testRuntimeStateLoadingTheStoreWithLiveRecovery(t)
	summary, err := state.fenceConfirmedDeadEc2Host(t.Context(), row, identity)
	resumeMust(t, err)
	if !slices.Equal(summary.AutoResumeCandidates, []string{"waking"}) {
		t.Fatalf("fence summary: %+v", summary)
	}
	replacement, err := store.LoadEc2HostReplacement(row.TargetName)
	resumeMust(t, err)
	mirrored := resumeDurableRecord(t, "mirrored")
	relation, err := store.LoadSubagent(mirrored.ID)
	resumeMust(t, err)
	snapshot, err := store.ActorSubmissionCheck(mirrored.ID, nil)
	resumeMust(t, err)
	if mirrored.State != core.SessionStateStopped || mirrored.Target != nil || mirrored.PublishedMirrorAtMs == nil || mirrored.State.HasLiveWorker() ||
		!core.IsAutoSuspendedChild(mirrored, snapshot.CloseKind, snapshot.AutoSuspended) || relation.ParkedAt == nil || *relation.ParkedAt != mirrored.UpdatedAt || relation.ResumeWithParent {
		t.Fatalf("mirrored child=%+v relation=%+v snapshot=%+v", mirrored, relation, snapshot)
	}
	waking := resumeDurableRecord(t, "waking")
	if waking.State != core.SessionStateError || waking.Target != nil || !slices.Equal(replacement.SessionsToResume, []core.Ec2ResumeCandidate{{SessionID: waking.ID, ExpectedUpdatedAt: waking.UpdatedAt}}) {
		t.Fatalf("waking child=%+v replacement=%+v", waking, replacement)
	}
	if lost := resumeDurableRecord(t, "unmirrored"); lost.State != core.SessionStateLost || lost.Target != nil {
		t.Fatalf("unmirrored child = %+v", lost)
	}
	db, err := store.OpenConnectionReadOnly(store.DatabasePath())
	resumeMust(t, err)
	var suppressed string
	err = db.QueryRow("SELECT group_concat(child_session_id) FROM subagent_sessions WHERE parked_host_loss_suppressed=1").Scan(&suppressed)
	resumeMust(t, db.Close())
	resumeMust(t, err)
	if suppressed != "unmirrored" {
		t.Fatalf("suppressed children = %q", suppressed)
	}
	reviewHostReady(t, state)
	backend := NewApiBackend(state.sessionManager.Client(), noSessionStates, delegationExports{state})
	observation := backend.observeChildLifecycle(mirrored.ID)
	if observation.life == nil || *observation.life != core.ChildLifeAutoSuspended {
		t.Fatalf("child lifecycle=%+v", observation)
	}
	var entry jsonvalue.Object
	markParkedObserved(&entry, observation)
	progress := core.Progress{LastCompletedOrdinal: new(uint64(1)), ReportView: core.ReportViewAbsent{}}
	status := core.SubagentStatusForObserved(mirrored, &core.MaterializedSessionSummary{}, nil, nil, false, &progress, observation.isAutoSuspended())
	if parked, _ := entry.Get("parked"); parked != true || status.State != "completed" {
		t.Fatalf("parked=%v status=%+v", parked, status)
	}
	resumeMust(t, backend.reconcileParentReports(t.Context(), parent.ID))
	if reports := reportsByChild(t); reports["mirrored"] != 0 || reports["waking"] != 0 || reports["unmirrored"] != 0 || reports["mounted"] != 1 {
		t.Fatalf("reports during auto-resume = %v", reports)
	}
}

func TestEc2ReplacementFencingLegacyBorrower(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	identity := filepath.Join(core.Ec2RecordsDir(), "old", "id_ed25519")
	for _, name := range []string{"matching", "different"} {
		row := core.Ec2HostReplacementRecord{TargetName: name, ReplacementID: name, OldOperation: "old", Phase: core.Ec2ReplacementPhaseFencing, StartedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z"}
		_, _, err := store.ClaimEc2HostReplacement(row)
		resumeMust(t, err)
		parent := ec2PodmanTestSession(identity, name, name, core.SessionStateRunning, nil)
		resumeSaveSession(t, &parent)
		child := ec2PodmanTestSession(identity, name+"-child", name, core.SessionStateRunning, nil)
		child.TargetRuntime = nil
		borrowed := child.Target.(core.TargetLocatorSshPodman)
		borrowed.BorrowedFrom = &parent.ID
		if name == "different" {
			borrowed.Host = "other"
		}
		child.Target = borrowed
		resumeRegisterSubagent(t, &child, runtimeTestSubagent(child.ID, parent.ID), false)
		groups, err := ec2FenceGroups(identity)
		resumeMust(t, err)
		if len(groups) != 1 || slices.ContainsFunc(groups[0].members, func(s core.SessionRecord) bool { return s.ID == child.ID }) != (name == "matching") {
			t.Fatalf("%s groups: %#v", name, groups)
		}
		state, manager := resumeStoreRuntimeWithManager(t, child.ID)
		state.markEc2OperationDead(identity, name, "old", "confirmed")
		if dead := withOwner(state, func(o *runtimeStateOwner) bool { return o.sessionOnDeadEc2Host(child.ID) }); dead != (name == "matching") {
			t.Fatalf("%s admission dead = %v", name, dead)
		}
		resumeMust(t, manager.publisher.Publish(t.Context(), child.ID, client.ManagedSessionView{Connected: true}))
		resumeWaitConnected(t, manager, child.ID)
		summary, err := state.fenceConfirmedDeadEc2Host(t.Context(), row, identity)
		resumeMust(t, err)
		if name == "matching" {
			if len(summary.FencedSessions) != 2 || resumeDurableRecord(t, child.ID).State != core.SessionStateLost {
				t.Fatalf("fence: %#v", summary)
			}
		} else if len(summary.FencedSessions) != 0 {
			t.Fatalf("unexpected fence: %#v", summary)
		}
	}
}

func TestHousekeepingParkDeadEc2(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	identity := filepath.Join(core.Ec2RecordsDir(), "old", "id_ed25519")
	parent := ec2PodmanTestSession(identity, "parent", "box", core.SessionStateRunning, nil)
	resumeSaveSession(t, &parent)
	child := ec2PodmanTestSession(identity, "child", "box", core.SessionStateRunning, nil)
	child.TargetRuntime = nil
	borrowed := child.Target.(core.TargetLocatorSshPodman)
	borrowed.BorrowedFrom = &parent.ID
	child.Target = borrowed
	resumeRegisterSubagent(t, &child, runtimeTestSubagent(child.ID, parent.ID), false)
	state := testRuntimeStateLoadingTheStore(t)
	// A competing reservation makes any attempted park return Busy.
	_, release, ok := state.reserveFenceGroup([]string{child.ID})
	if !ok {
		t.Fatal("reserve child")
	}
	defer release()
	check := func(want core.ParkOutcome) {
		t.Helper()
		got, err := state.ParkSubagent(t.Context(), child.ID, 1)
		if err != nil || got != want {
			t.Fatalf("park: %v %v, want %v", got, err, want)
		}
	}
	state.markEc2OperationUnreadable(identity, "host", "old", "unreadable")
	check(core.ParkOutcomeBusy)
	state.markEc2OperationDead(identity, "host", "old", "confirmed")
	check(core.ParkOutcomeNotRunning)
	if why, err := state.ParkIdleSession(t.Context(), child.ID, core.IdleParkTerms{}); err != nil || why != idleParkNotRunning {
		t.Fatalf("idle park refusal = %q, %v", why, err)
	}
	state.clearEc2OperationDeadAfterReload(identity)
	resumeMust(t, store.RecordEc2Termination(store.Ec2TerminatedOperationRecord{Operation: "old"}))
	check(core.ParkOutcomeNotRunning)
}

func TestEc2ReplacementFencingAllowsAlreadyLostMemberWithTarget(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	identity := filepath.Join(core.Ec2RecordsDir(), "old", "id_ed25519")
	row := core.Ec2HostReplacementRecord{TargetName: "box", ReplacementID: "rep", OldOperation: "old", Phase: core.Ec2ReplacementPhaseFencing, StartedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z"}
	_, _, err := store.ClaimEc2HostReplacement(row)
	resumeMust(t, err)
	parent := ec2PodmanTestSession(identity, "parent", "box", core.SessionStateRunning, nil)
	resumeSaveSession(t, &parent)
	_, err = store.PublishGeneration(parent.ID, 1, 1, "build", store.MirrorManifestSHA256([]byte("{}")), false)
	resumeMust(t, err)
	child := ec2PodmanTestSession(identity, "child", "box", core.SessionStateRunning, &parent.ID)
	borrowed := child.Target.(core.TargetLocatorSshPodman)
	borrowed.BorrowedFrom = &parent.ID
	child.Target = borrowed
	resumeRegisterSubagent(t, &child, runtimeTestSubagent(child.ID, parent.ID), false)
	resumeMust(t, store.RecordEc2Termination(store.Ec2TerminatedOperationRecord{Operation: "old"}))
	state, manager := resumeStoreRuntimeWithManager(t, child.ID)
	resumeMust(t, manager.publisher.Publish(t.Context(), child.ID, client.ManagedSessionView{Connected: true}))
	resumeWaitConnected(t, manager, child.ID)
	// A manual Resume of the borrowed child converts it to Lost while retaining Target.
	err = state.ResumeSession(t.Context(), resumeRequest(child.ID, core.DefaultWorkspaceID, "missing-profile", "missing-target"))
	if err == nil || !strings.Contains(err.Error(), "no recovery copy") {
		t.Fatalf("expected no-recovery-copy error, got: %v", err)
	}
	lostChild := resumeDurableRecord(t, child.ID)
	if lostChild == nil || lostChild.State != core.SessionStateLost || lostChild.Target == nil {
		t.Fatalf("child should be Lost with retained Target: %+v", lostChild)
	}
	state.mailboxWake.drainScopes(time.Now())
	// Spot fencing must still retire both members and queue the parent for auto-resume.
	summary, err := state.fenceConfirmedDeadEc2Host(t.Context(), row, identity)
	resumeMust(t, err)
	if len(summary.SkippedSessions) != 0 || len(summary.FencedSessions) != 2 || !slices.Contains(summary.AutoResumeCandidates, parent.ID) {
		t.Fatalf("unexpected fence summary: %+v", summary)
	}
	if got := resumeDurableRecord(t, parent.ID); got == nil || got.State != core.SessionStateError || got.Target != nil {
		t.Fatalf("parent after fence: %+v", got)
	}
	if got := resumeDurableRecord(t, child.ID); got == nil || got.State != core.SessionStateLost || got.Target != nil {
		t.Fatalf("child after fence: %+v", got)
	} else if got.LastError == nil || lostChild.LastError == nil || *got.LastError != *lostChild.LastError {
		t.Fatalf("fence changed manual loss: before %+v, after %+v", lostChild, got)
	}
	if _, _, woke, _ := state.mailboxWake.drainScopes(time.Now()); len(woke[parent.ID].children) != 0 {
		t.Fatalf("duplicate child report wake: %+v", woke)
	}
}
