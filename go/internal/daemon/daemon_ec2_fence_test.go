package daemon

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/review"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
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
	summary, err := state.fenceConfirmedDeadEc2Host(ctx, row, identity)
	if err != nil {
		t.Fatal(err)
	}
	if len(summary.FencedSessions) != 3 || !slices.Contains(summary.DeadReviewers, reviewer.ID) {
		t.Fatalf("summary: %#v", summary)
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
