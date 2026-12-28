// Port of the inline test module of mj-daemon/src/daemon/owner.rs.

package daemon

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerlaunch"
)

// The pollability counter and the daemon's other test fixtures are off unless
// a test binary opts in.
func init() { core.EnableTestFixtures() }

// ownerTestSession is the owner tests' `runtime_test_session`: a Codex session
// record in `state` of `workspace`.
func ownerTestSession(id, workspaceID string, state core.SessionState) core.SessionRecord {
	return core.SessionRecord{

		ID:               id,
		WorkspaceID:      workspaceID,
		Title:            id,
		HarnessKind:      core.HarnessKindCodex,
		LastProfile:      "codex",
		BundleID:         "project",
		TargetTemplateID: "local",
		State:            state,
		CreatedAt:        "2026-09-03T00:00:00Z",
		UpdatedAt:        "2026-09-03T00:00:00Z",
	}
}

// ownerTestSubagent is the owner tests' `runtime_test_subagent`.
func ownerTestSubagent(childSessionID, parentSessionID string) core.SubagentMetadata {
	return core.SubagentMetadata{
		Kind:            core.SubagentKindWorker,
		ChildSessionID:  childSessionID,
		ParentSessionID: parentSessionID,
		TaskName:        "task",
		ProfileID:       "codex",
		RequestKey:      "request-" + childSessionID,
		CreatedAt:       "2026-09-03T00:00:00Z",
	}
}

func ownerTestState(t *testing.T, controllerArg controller.Controller, reviewerEnded reviewerEnded) *runtimeStateOwner {
	t.Helper()
	owner := newRuntimeStateOwner(controllerArg, reviewerEnded)
	return &owner
}

func ownerTestStateWithReviewer(child core.SessionState) core.StateState {
	state := core.NewStateState()
	record := ownerTestSession("child", "workspace", child)
	state.Sessions.Insert(record.ID, record)
	relation := ownerTestSubagent("child", "parent")
	relation.Kind = core.SubagentKindReviewer
	relation.WorkingDirectory = ""
	state.Subagents.Insert("child", relation)
	return state
}

// A failed start's session passes through `StartupCleanup`, so the reviewer's
// session has not ended while it is there.
// Hard-won: pre-push review of 2ac022d85/4aaf9274c: a reviewer whose worker start was being retried was reported ended
func TestAReviewerChildPassingThroughStartupCleanupHasNotEnded(t *testing.T) {
	step := func(from, to core.SessionState) (l10n.Message, bool) {
		before := ownerTestStateWithReviewer(from)
		after := ownerTestStateWithReviewer(to)
		return reviewerChildEnd(&before, "child", after.Sessions.GetShared("child"))
	}
	if reason, ok := step(core.SessionStateProvisioning, core.SessionStateStartupCleanup); ok {
		t.Fatalf("Provisioning to StartupCleanup ended the reviewer: %q", reason)
	}
	if reason, ok := step(core.SessionStateStartupCleanup, core.SessionStateRunning); ok {
		t.Fatalf("StartupCleanup to Running ended the reviewer: %q", reason)
	}
	// Cleanup that gives up does end it.
	if reason, ok := step(core.SessionStateStartupCleanup, core.SessionStateError); !ok || !strings.Contains(reason.English(), "ended") {
		t.Fatalf("StartupCleanup to Error = %q, %v; want an ended reason", reason, ok)
	}
	reason, _ := step(core.SessionStateRunning, core.SessionStateError)
	if french := reason.In(l10n.For("fr")); !strings.Contains(french, "(erreur)") {
		t.Errorf("a French reader sees %q, want the state in French too", french)
	}
	if _, ok := step(core.SessionStateRunning, core.SessionStateStopped); !ok {
		t.Fatal("Running to Stopped did not end the reviewer")
	}
}

func TestCredentialStagingChangesAreObservedWithoutRecordChanges(t *testing.T) {
	root := t.TempDir()
	profile := filepath.Join(root, "profile")
	original := filepath.Join(root, "original")
	if err := os.Mkdir(original, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := core.InstallDirectoryLink(original, profile); err != nil {
		t.Fatal(err)
	}
	state := core.NewStateState()
	active := ownerTestSession("active", "workspace", core.SessionStateRunning)
	active.Target = core.TargetLocatorLocalBare{WorkerRoot: root}
	state.Sessions.Insert(active.ID, active)
	owner := ownerTestState(t, controller.Controller{Config: core.DefaultConfig(), State: state}, func(string, l10n.Message) {})
	inputs := owner.pollableWorkerInputs()
	if staged := inputs.stagedCredentialsWithCache(nil, nil, false); len(staged) != 0 {
		t.Fatalf("staged = %v, want none", staged)
	}
	if err := os.Remove(profile); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(profile, 0o777); err != nil {
		t.Fatal(err)
	}
	want := sessionruntime.StagedCredentialSessions{"active": workerlaunch.StagedProfileOwned}
	if staged := inputs.stagedCredentialsWithCache(nil, nil, false); !maps.Equal(staged, want) {
		t.Fatalf("staged = %v, want %v", staged, want)
	}
	if owner.pollableWorkerInputs() != inputs {
		t.Fatal("the publication identity changed")
	}
	if err := os.Remove(profile); err != nil {
		t.Fatal(err)
	}
	if err := core.InstallDirectoryLink(original, profile); err != nil {
		t.Fatal(err)
	}
	if staged := inputs.stagedCredentialsWithCache(nil, nil, false); len(staged) != 0 {
		t.Fatalf("staged = %v, want none", staged)
	}
}

func TestCredentialPreparationCannotInstallAfterOwnershipOrConfigChanges(t *testing.T) {
	state := core.NewStateState()
	active := ownerTestSession("active", "workspace", core.SessionStateRunning)
	active.Target = core.TargetLocatorLocalBare{WorkerRoot: "/worker"}
	state.Sessions.Insert(active.ID, active)
	owner := ownerTestState(t, controller.Controller{Config: core.DefaultConfig(), State: state}, func(string, l10n.Message) {})
	inputs := owner.pollableWorkerInputs()
	if inputs != owner.pollableWorkerInputs() {
		t.Fatal("unchanged input records retain publication identity")
	}
	closing := closingSnapshot{}
	for _, connected := range []bool{false, true, false} {
		owner.publishView("active", viewWithConnection(connected))
		if inputs != owner.pollableWorkerInputs() {
			t.Fatal("operational views cannot rebuild worker input records")
		}
	}
	publication := async.NewWatchCell([]core.CredentialSyncTarget{})
	changed, stop := publication.Subscribe()
	defer stop()
	unchanged := func(message string) {
		t.Helper()
		select {
		case <-changed:
			t.Fatal(message)
		default:
		}
	}
	if !owner.installCredentials(inputs, closing, nil, publication, nil) {
		t.Fatal("a complete preparation was refused")
	}
	unchanged("an unchanged target set publishes nothing")
	hold := owner.sessionGate.AcquireCloseKind("active", core.CloseKindClose)
	if owner.installCredentials(inputs, closing, nil, publication, nil) {
		t.Fatal("a preparation after a close request was complete")
	}
	hold.Release()
	if inputs != owner.pollableWorkerInputs() {
		t.Fatal("clearing the close request rebuilt the worker inputs")
	}
	owner.editSessions(func(sessions *core.SnapshotMap[string, core.SessionRecord]) any {
		sessions.GetMut("active").State = core.SessionStateParked
		return nil
	})
	if owner.installCredentials(inputs, closing, nil, publication, nil) {
		t.Fatal("a preparation after the session parked was complete")
	}
	parked := owner.pollableWorkerInputs()
	// A published config is never edited in place (its maps are shared with
	// the copy the worker inputs hold), so the edit replaces the map.
	profiles := maps.Clone(owner.controllerField.Config.Profiles)
	profiles["new"] = core.NewHarnessProfile(core.HarnessKindCodex, "/profile")
	owner.controllerField.Config.Profiles = profiles
	if owner.installCredentials(parked, closing, nil, publication, nil) {
		t.Fatal("a preparation after a config change was complete")
	}
	unchanged("stale preparation never changes the published targets")
}

// Hard-won: #1581: an unrelated session change discarded a whole delivery fan-out.
func TestCredentialFanoutRevalidatesOnlyTheSessionWhoseRecordChanged(t *testing.T) {
	state := core.NewStateState()
	target := func(id string) core.CredentialSyncTarget {
		return core.CredentialSyncTarget{
			SessionID:          id,
			ProfileID:          "work",
			Harness:            core.HarnessKindCodex,
			ProfileHome:        "/profile",
			SkillSources:       core.SkillSourcesForHome("/profile"),
			AwsCredentials:     nil,
			SkipsLoginFileSync: false,
			SyncGithubToken:    false,
			SkillsScope:        core.SkillsScopeLocalhost,
			Spec:               core.NewCommandSpec("fixture", []string{id}),
		}
	}
	for _, id := range []string{"a", "b", "c"} {
		record := ownerTestSession(id, "workspace", core.SessionStateRunning)
		record.Target = core.TargetLocatorLocalBare{WorkerRoot: core.LocalPathFixture(filepath.Join("/worker", id))}
		state.Sessions.Insert(id, record)
	}
	owner := ownerTestState(t, controller.Controller{Config: core.DefaultConfig(), State: state}, func(string, l10n.Message) {})
	prepared := owner.pollableWorkerInputs()
	closing := closingSnapshot{}
	published := async.NewWatchCell([]core.CredentialSyncTarget{})
	owner.editSessions(func(sessions *core.SnapshotMap[string, core.SessionRecord]) any {
		sessions.GetMut("b").State = core.SessionStateCheckpointing
		return nil
	})
	if owner.installCredentials(prepared, closing, []core.CredentialSyncTarget{target("a"), target("b"), target("c")}, published, nil) {
		t.Fatal("a preparation over a changed record was complete")
	}
	if got, want := published.Borrow(), []core.CredentialSyncTarget{target("a"), target("c")}; !reflect.DeepEqual(got, want) {
		t.Fatalf("published = %v, want %v", got, want)
	}
	refreshed := owner.pollableWorkerInputs()
	if !owner.installCredentials(refreshed, closing, []core.CredentialSyncTarget{target("a"), target("b"), target("c")}, published, nil) {
		t.Fatal("a refreshed preparation was not complete")
	}
	if got, want := published.Borrow(), []core.CredentialSyncTarget{target("a"), target("b"), target("c")}; !reflect.DeepEqual(got, want) {
		t.Fatalf("published = %v, want %v", got, want)
	}
}

func TestPollingVisitsNoHistoricalRecordsAtAnyHistorySize(t *testing.T) {
	for _, historical := range []int{100, 10_000, 100_000} {
		state := core.NewStateState()
		for index := 0; index < historical; index++ {
			id := historyID(index)
			state.Sessions.Insert(id, ownerTestSession(id, "workspace", core.SessionStateStopped))
		}
		active := ownerTestSession("active", "workspace", core.SessionStateRunning)
		active.Target = core.TargetLocatorLocalBare{WorkerRoot: "/worker"}
		state.Sessions.Insert(active.ID, active)
		owner := ownerTestState(t, controller.Controller{Config: core.DefaultConfig(), State: state}, func(string, l10n.Message) {})
		sessionruntime.TakePollabilityVisits()
		held := owner.pollableWorkerInputs()
		if held != owner.pollableWorkerInputs() {
			t.Fatalf("%d: the publication identity changed", historical)
		}
		if !slices.Equal(held.ids, []string{"active"}) {
			t.Fatalf("%d: ids = %v", historical, held.ids)
		}
		if held.records.Sessions.Len() != 1 {
			t.Fatalf("%d: records = %d", historical, held.records.Sessions.Len())
		}
		if visits := sessionruntime.TakePollabilityVisits(); visits != 0 {
			t.Fatalf("%d: polling re-evaluated session history (%d visits)", historical, visits)
		}
		owner.editSessions(func(sessions *core.SnapshotMap[string, core.SessionRecord]) any {
			record := sessions.GetMut("history-000000")
			record.State = core.SessionStateRunning
			record.Target = active.Target
			return nil
		})
		if visits := sessionruntime.TakePollabilityVisits(); visits != 2 {
			t.Fatalf("%d: only the changed record's before and after eligibility may be evaluated, got %d visits", historical, visits)
		}
		if got := owner.pollableWorkerInputs().ids; !slices.Equal(got, []string{"active", "history-000000"}) {
			t.Fatalf("%d: ids = %v", historical, got)
		}
		if held.records.Sessions.Len() != 1 {
			t.Fatalf("%d: a retained query snapshot changed", historical)
		}
		if visits := sessionruntime.TakePollabilityVisits(); visits != 0 {
			t.Fatalf("%d: %d visits after the rebuild", historical, visits)
		}
	}
}

// Only the transition into an ended state, or the record's removal, is
// reported, and only for reviewer children.
// Hard-won: f61b30a62: a reviewer child's end never reached its open review
func TestAReviewerChildsEndIsReportedOnceAndOtherSessionsNever(t *testing.T) {
	state := core.NewStateState()
	for _, id := range []string{"reviewer", "worker", "plain"} {
		state.Sessions.Insert(id, ownerTestSession(id, "workspace", core.SessionStateRunning))
	}
	for id, kind := range map[string]core.SubagentKind{"reviewer": core.SubagentKindReviewer, "worker": core.SubagentKindWorker} {
		relation := ownerTestSubagent(id, "parent")
		relation.Kind = kind
		state.Subagents.Insert(id, relation)
	}
	type ended struct{ id, reason string }
	var mu sync.Mutex
	var reported []ended
	owner := ownerTestState(t, controller.Controller{Config: core.DefaultConfig(), State: state}, func(id string, reason l10n.Message) {
		mu.Lock()
		defer mu.Unlock()
		reported = append(reported, ended{id, reason.English()})
	})
	stop := func(to core.SessionState) {
		owner.editSessions(func(sessions *core.SnapshotMap[string, core.SessionRecord]) any {
			for _, id := range []string{"reviewer", "worker", "plain"} {
				sessions.GetMut(id).State = to
			}
			return nil
		})
	}
	stop(core.SessionStateClosing)
	if len(reported) != 0 {
		t.Fatalf("closing is not the end: %v", reported)
	}
	stop(core.SessionStateStopped)
	stop(core.SessionStateError)
	want := []ended{{"reviewer", "the reviewer's session ended (stopped)"}}
	if !reflect.DeepEqual(reported, want) {
		t.Fatalf("one report, for the reviewer, at the transition: got %v, want %v", reported, want)
	}
	owner.editSessions(func(sessions *core.SnapshotMap[string, core.SessionRecord]) any {
		sessions.Remove("reviewer")
		return nil
	})
	if len(reported) != 1 {
		t.Fatalf("an ended session stays reported once: %v", reported)
	}
}

func TestInPlaceMoveFencesCredentialSyncUntilRestartedOrCleared(t *testing.T) {
	temp := t.TempDir()
	workerRoot := filepath.Join(temp, core.LatchRelaySession)
	if err := os.MkdirAll(filepath.Join(workerRoot, "profile"), 0o777); err != nil {
		t.Fatal(err)
	}
	state := core.NewStateState()
	record := ownerTestSession(core.LatchRelaySession, "workspace", core.SessionStateRunning)
	record.Target = core.TargetLocatorLocalBare{WorkerRoot: workerRoot}
	config := core.DefaultConfig()
	config.Profiles["dest"] = core.NewHarnessProfile(core.HarnessKindCodex, "/dest-profile")
	config.Targets["local-bare"] = core.TargetTemplateLocalBare{}
	record.TargetTemplateID = "local-bare"
	state.Sessions.Insert(core.LatchRelaySession, record)
	owner := ownerTestState(t, controller.Controller{Config: config, State: state}, func(string, l10n.Message) {})
	target := core.CredentialSyncTarget{
		SessionID:    core.LatchRelaySession,
		ProfileID:    "work",
		Harness:      core.HarnessKindCodex,
		ProfileHome:  "/profile",
		SkillSources: core.SkillSourcesForHome("/profile"),
		SkillsScope:  core.SkillsScopeLocalhost,
		Spec:         core.NewCommandSpec("fixture", []string{core.LatchRelaySession}),
	}
	op := controller.InPlaceOperation(&owner.controllerField, "dest")
	commit := func(sequence uint64, op *core.MoveOperation) *store.CommittedState {
		moves := core.NewSnapshotMap[string, core.MoveOperation]()
		moves.Insert(core.LatchRelaySession, *op)
		return &store.CommittedState{Sequence: sequence, State: state, Moves: moves}
	}

	// Before store fence is captured: credential sync is admitted.
	owner.observeCommitted(commit(1, &op))
	before := owner.pollableWorkerInputs()
	if _, staged := before.stagedCredentialsWithCache(nil, nil, false)[core.LatchRelaySession]; !staged {
		t.Fatal("credential sync was not admitted before the fence")
	}
	if !before.sessionIsCurrent(owner, core.LatchRelaySession) {
		t.Fatal("the session was not current before the fence")
	}

	// Store fence captured while harness restart has not completed:
	// credential sync is excluded AND any in-flight preparation is rejected.
	op.InPlaceState.FenceDispatch("store-1")
	owner.observeCommitted(commit(2, &op))
	published := async.NewWatchCell([]core.CredentialSyncTarget{})
	if owner.installCredentials(before, closingSnapshot{}, []core.CredentialSyncTarget{target}, published, nil) {
		t.Fatal("an in-flight preparation was accepted under the fence")
	}
	if len(published.Borrow()) != 0 {
		t.Fatal("the fenced preparation published targets")
	}
	fenced := owner.pollableWorkerInputs()
	if _, staged := fenced.stagedCredentialsWithCache(nil, nil, false)[core.LatchRelaySession]; staged {
		t.Fatal("credential sync was admitted under the fence")
	}
	if fenced.sessionIsCurrent(owner, core.LatchRelaySession) {
		t.Fatal("the session was current under the fence")
	}

	// Even after a Failed phase (e.g. crash/ambiguous failure while staged),
	// credential sync stays fenced until cleared or restarted.
	op.Phase = core.MovePhaseFailed
	owner.observeCommitted(commit(3, &op))
	failed := owner.pollableWorkerInputs()
	if _, staged := failed.stagedCredentialsWithCache(nil, nil, false)[core.LatchRelaySession]; staged {
		t.Fatal("credential sync was admitted after the failed phase")
	}
	if failed.sessionIsCurrent(owner, core.LatchRelaySession) {
		t.Fatal("the session was current after the failed phase")
	}

	// Once harness restart completes (or store fence is cleared), sync resumes.
	op.InPlaceState.MarkHandoffComplete()
	owner.observeCommitted(commit(4, &op))
	restarted := owner.pollableWorkerInputs()
	if _, staged := restarted.stagedCredentialsWithCache(nil, nil, false)[core.LatchRelaySession]; !staged {
		t.Fatal("credential sync did not resume after the restart")
	}
	if !restarted.sessionIsCurrent(owner, core.LatchRelaySession) {
		t.Fatal("the session was not current after the restart")
	}
}

func viewWithConnection(connected bool) client.ManagedSessionView {
	return client.ManagedSessionView{Connected: connected}
}

func historyID(index int) string { return fmt.Sprintf("history-%06d", index) }

// A branch push reads its GitHub settings from the owner that decides whether
// a sync pass's target is current (#2783): once those settings change, a
// target built from the previous ones is refused at once, before the targets
// are published again, so the push and a pass never deliver from two sources.
func TestGithubConfigChangeInvalidatesPublishedCredentialTarget(t *testing.T) {
	state := core.NewStateState()
	session := ownerTestSession("active", "workspace", core.SessionStateRunning)
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: core.LocalPathFixture("/worker")}
	state.Sessions.Insert(session.ID, session)
	config := core.DefaultConfig()
	config.Github.SessionTokenPath = new("old")
	target := core.CredentialSyncTarget{SessionID: session.ID, ProfileID: session.LastProfile, Harness: session.HarnessKind, SyncGithubToken: true, Github: config.Github}
	r := &RuntimeState{
		ownerField:        async.NewMutex(newRuntimeStateOwner(controller.Controller{Config: config, State: state}, func(string, l10n.Message) {})),
		credentialTargets: async.NewWatchCell([]core.CredentialSyncTarget{}),
	}
	installed := withOwner(r, func(owner *runtimeStateOwner) bool {
		return owner.installCredentials(owner.pollableWorkerInputs(), closingSnapshot{}, []core.CredentialSyncTarget{target}, r.credentialTargets, nil)
	})
	if !installed {
		t.Fatal("credential target was not published")
	}
	if current, err := r.credentialTargetIsCurrent(&target); err != nil || !current {
		t.Fatalf("before settings change: current = %v, err = %v", current, err)
	}
	// A push and a sync pass must agree even before the next target publication.
	updated := config.Github
	updated.SessionTokenPath = new("new")
	owner := r.owner()
	owner.controllerField.Config.Github = updated
	r.ownerField.Unlock()
	if got, err := r.GithubConfig(); err != nil || !reflect.DeepEqual(got, updated) {
		t.Fatalf("push settings = %+v, err = %v, want %+v", got, err, updated)
	}
	if current, err := r.credentialTargetIsCurrent(&target); err != nil || current {
		t.Fatalf("after settings change: current = %v, err = %v", current, err)
	}
}

// Recovery observes the replacement outside the controller that staged it.
// The committed state alone must invalidate the previously published policy.
func TestRecoveredAWSProviderInvalidatesCredentialTarget(t *testing.T) {
	const child = "MJ_TEST_RECOVERED_AWS_PROVIDER"
	if os.Getenv(child) == "" {
		targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).Env(child, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	installFencedWriter(t)
	const bedrock, mantle = "CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_MANTLE"
	const id = "00000000000000000000000000000001"
	profile := core.NewHarnessProfile(core.HarnessKindClaude, t.TempDir())
	profile.Environment.Insert(mantle, "1")
	profile.Environment.Insert("AWS_PROFILE", "source")
	profile.AWS = &core.AwsRoleConfig{RoleARN: "arn:aws:iam::123456789012:role/mj-bedrock"}
	config := core.DefaultConfig()
	config.Profiles["claude"] = profile
	config.Targets["docker"] = core.TargetTemplateLocalDocker{}
	config.Bundles["project"] = store.LocalBundle(t.TempDir())
	record := store.CheckpointTestSession(id)
	record.Target = core.TargetLocatorLocalDocker{ContainerID: id}
	record.TargetTemplateID = "docker"
	record.HarnessKind = core.HarnessKindClaude
	record.LastProfile = "claude"
	record.StagedAwsProfile = new("source")
	record.LaunchedAwsProvider = new(bedrock)
	requireNoError(t, store.SaveSession(&record))
	state, err := store.LoadState()
	requireNoError(t, err)
	committed, err := store.SubscribeCommittedState()
	requireNoError(t, err)
	ctrl := controller.Controller{Config: config, State: state}
	r := &RuntimeState{
		ownerField:        async.NewMutex(newRuntimeStateOwner(ctrl, func(string, l10n.Message) {})),
		credentialTargets: async.NewWatchCell([]core.CredentialSyncTarget{}),
		committed:         committed,
	}
	publish := func(provider string) core.CredentialSyncTarget {
		t.Helper()
		inputs := withOwner(r, func(owner *runtimeStateOwner) *pollableWorkerInputs { return owner.pollableWorkerInputs() })
		prepared := inputs.prepareCredentials(nil, inputs.stagedCredentialsWithCache(nil, nil, false))
		if len(prepared) != 1 || prepared[0].SessionID != id {
			t.Fatalf("expected one target for %s, got %+v", id, prepared)
		}
		source := prepared[0].AwsCredentials
		scheme, _ := core.ClaudeAWSProvider(provider)
		if source == nil || !source.Mints || source.Environment["AWS_PROFILE"] != "source" || source.Role == nil || source.Role.SessionPolicy == nil || *source.Role.SessionPolicy != scheme.DefaultPolicy {
			t.Fatalf("expected %s role policy for source, got %+v", provider, source)
		}
		if !withOwner(r, func(owner *runtimeStateOwner) bool {
			return owner.installCredentials(inputs, closingSnapshot{}, prepared, r.credentialTargets, nil)
		}) {
			t.Fatal("credential publication failed")
		}
		return prepared[0]
	}
	check := func(target core.CredentialSyncTarget, want bool) {
		t.Helper()
		current, err := r.credentialTargetIsCurrent(&target)
		requireNoError(t, err)
		if current != want {
			t.Fatalf("credential target current = %v, want %v", current, want)
		}
	}
	recoverBoot := func(operational core.RelayOperationalState) {
		t.Helper()
		const build = "replacement"
		requireNoError(t, store.WorkerTestScope(t.Context(), id, func(ctx context.Context) error {
			owner, err := store.Require(ctx, id)
			requireNoError(t, err)
			requireNoError(t, owner.BeginRestart(ctx, record.Target, build))
			op := owner.OperationID()
			requireNoError(t, store.AdvanceWorkerRestart(ctx, id, op, store.WorkerRestartPhaseSwapping))
			requireNoError(t, store.RecordWorkerRestartAWS(ctx, id, op, nil, mantle))
			return store.AdvanceWorkerRestart(ctx, id, op, store.WorkerRestartPhaseAwaitingReadiness)
		}))
		requireNoError(t, store.WorkerTestScope(t.Context(), id, func(ctx context.Context) error {
			observer, err := store.Require(ctx, id)
			requireNoError(t, err)
			_, err = store.ObserveWorkerRestartOutcome(observer, record.Target, &core.ManagedSessionSnapshot{WorkerBuild: new(build), Operational: core.NewSharedSnapshot(operational)}, nil)
			return err
		}))
		intent, err := store.LoadWorkerRestart(id)
		requireNoError(t, err)
		if intent != nil {
			t.Fatalf("restart intent survived observation: %+v", intent)
		}
	}
	check(publish(bedrock), true)
	recoverBoot(core.RelayOperationalState{HarnessPreparation: core.HarnessPreparationFailed{Step: "login", Error: "refused"}})
	old := publish(bedrock)
	check(old, true)
	recoverBoot(core.RelayOperationalState{NativeSessionID: record.NativeSessionID})
	check(old, false)
	check(publish(mantle), true)
	check(old, false)
}
