// Tests of mj-daemon/src/server_runtime/tests.rs (module path
// mj_daemon::server_runtime::tests) lines 3205-3381: what a published viewer
// snapshot says about each session row when only metadata changes, and what
// the verdicts of a row offer.

package daemon

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func TestMetadataOnlyWorkspaceAndStorageChangesRefreshExistingRows(t *testing.T) {
	controllerArg := controllerWithProfilesS2("codex")
	for _, id := range []string{"one", "two"} {
		record := phoneSession(id, 0)
		record.State = core.SessionStateRunning
		record.Target = core.TargetLocatorLocalBare{WorkerRoot: core.LocalPathFixture(filepath.Join("/worker", id))}
		insertSessionFixture(&controllerArg, record, nil)
	}
	runtimeArg := wiretypes.RuntimeProjection{Records: controllerArg.State.Sessions, EnvironmentOwners: controllerArg.State.EnvironmentOwners}
	workspace := func(id string) core.WorkspaceRecord {
		return core.WorkspaceRecord{ID: id, Name: id, CreatedAt: "now", LastOpenedAt: "now", SessionCount: 0}
	}
	var publisher viewerPublication
	runtimeArg.Metadata.Workspaces = append(runtimeArg.Metadata.Workspaces, workspace("first"))
	before := publishFixture(t, &publisher, &controllerArg, &runtimeArg)
	for row := range before.Sessions.Iter() {
		if row.Capabilities.ChangeWorkspace || row.StorageProblem != nil {
			t.Fatalf("before: row %s change_workspace = %v, storage problem = %v", row.ID, row.Capabilities.ChangeWorkspace, row.StorageProblem)
		}
	}

	runtimeArg.Revision++
	runtimeArg.Metadata.Workspaces = append(slices.Clone(runtimeArg.Metadata.Workspaces), workspace("second"))
	added := publishFixture(t, &publisher, &controllerArg, &runtimeArg)
	for row := range added.Sessions.Iter() {
		if !row.Capabilities.ChangeWorkspace || row.StorageProblem != nil {
			t.Fatalf("added: row %s change_workspace = %v, storage problem = %v", row.ID, row.Capabilities.ChangeWorkspace, row.StorageProblem)
		}
	}

	runtimeArg.Revision++
	exhausted := "fixture exhausted storage"
	runtimeArg.Metadata.Storage = core.NewSharedSnapshot([]core.TargetStorageView{{
		Host:                  core.LocalStorageHost,
		Home:                  nil,
		Filesystems:           []core.FilesystemView{},
		SampledAtEpochSeconds: nil,
		UnattributedNoSpace:   &exhausted,
	}})
	full := publishFixture(t, &publisher, &controllerArg, &runtimeArg)
	for row := range full.Sessions.Iter() {
		for language, want := range map[l10n.Language]string{
			"en": "disk full", "es": "disco lleno", "fr": "disque plein", "pt-BR": "disco cheio",
		} {
			l := l10n.For(language)
			wire, err := server.WireRowOf(row, l)
			if err != nil {
				t.Fatal(err)
			}
			value, _ := wire.Row.Get("storage_problem")
			problem, _ := value.(string)
			if !strings.Contains(strings.ToLower(problem), want) || !strings.Contains(problem, "local") || strings.Contains(problem, exhausted) {
				t.Errorf("%s: storage_problem = %v, want %q and host local without the raw error", language, value, want)
			}
			if api := server.ApiSessionFromViewer(row, l); api.StorageProblem == nil || *api.StorageProblem != problem {
				t.Errorf("%s: API and viewer disagree about storage_problem for %s", language, row.ID)
			}
		}
		if !row.Capabilities.ChangeWorkspace || row.StorageProblem == nil || *row.StorageProblem != "disk full: local ran out of disk space: a write failed for lack of space" {
			t.Fatalf("full: row %s change_workspace = %v, storage problem = %v", row.ID, row.Capabilities.ChangeWorkspace, row.StorageProblem)
		}
	}

	server.TakeViewerRowVisits()
	refreshedStorage := (*runtimeArg.Metadata.Storage.Get())[0]
	sampled := uint64(30)
	refreshedStorage.SampledAtEpochSeconds = &sampled
	runtimeArg.Metadata.Storage = core.NewSharedSnapshot([]core.TargetStorageView{refreshedStorage})
	runtimeArg.Revision++
	refreshed := publishFixture(t, &publisher, &controllerArg, &runtimeArg)
	if visits := server.TakeViewerRowVisits(); visits != 0 {
		t.Fatalf("a refreshed reading of the same problem visited %d rows, want 0", visits)
	}
	requireSameViewerSessions(t, full.Sessions, refreshed.Sessions, "refreshed")

	otherFull := "other host is full"
	otherSampled := uint64(30)
	runtimeArg.Metadata.Storage = core.NewSharedSnapshot([]core.TargetStorageView{
		(*runtimeArg.Metadata.Storage.Get())[0],
		{
			Host:                  "other-host",
			Home:                  nil,
			Filesystems:           []core.FilesystemView{},
			SampledAtEpochSeconds: &otherSampled,
			UnattributedNoSpace:   &otherFull,
		},
	})
	runtimeArg.Revision++
	unrelated := publishFixture(t, &publisher, &controllerArg, &runtimeArg)
	if visits := server.TakeViewerRowVisits(); visits != 0 {
		t.Fatalf("an unrelated host's problem visited %d rows, want 0", visits)
	}
	requireSameViewerSessions(t, full.Sessions, unrelated.Sessions, "unrelated")

	runtimeArg.Revision++
	runtimeArg.Metadata.Storage = core.SharedSnapshot[[]core.TargetStorageView]{}
	freed := publishFixture(t, &publisher, &controllerArg, &runtimeArg)
	for row := range freed.Sessions.Iter() {
		if api := server.ApiSessionFromViewer(row, l10n.For("es")); api.StorageProblem != nil {
			t.Fatalf("freed: API row %s still has storage problem %q", row.ID, *api.StorageProblem)
		}
		if row.StorageProblem != nil {
			t.Fatalf("freed: row %s still has storage problem %q", row.ID, *row.StorageProblem)
		}
	}
	for row := range full.Sessions.Iter() {
		if row.StorageProblem == nil {
			t.Fatalf("an earlier published snapshot changed: row %s lost its storage problem", row.ID)
		}
	}

	withoutHeldPaths := core.TargetStorageView{
		Host:        core.LocalStorageHost,
		Filesystems: []core.FilesystemView{},
	}
	emptyHeldPaths := withoutHeldPaths
	emptyHeldPaths.HeldPaths = []string{}
	if storageProblemInputsDiffer([]core.TargetStorageView{withoutHeldPaths}, []core.TargetStorageView{emptyHeldPaths}) {
		t.Fatal("an empty held-path list changed storage problem inputs")
	}
	runtimeArg.Revision++
	runtimeArg.Metadata.Storage = core.NewSharedSnapshot([]core.TargetStorageView{emptyHeldPaths})
	publishFixture(t, &publisher, &controllerArg, &runtimeArg)
	server.TakeViewerRowVisits()

	withHeldPath := withoutHeldPaths
	withHeldPath.HeldPaths = []string{core.LocalPathFixture("/worker/one")}
	runtimeArg.Revision++
	runtimeArg.Metadata.Storage = core.NewSharedSnapshot([]core.TargetStorageView{withHeldPath})
	held := publishFixture(t, &publisher, &controllerArg, &runtimeArg)
	if visits := server.TakeViewerRowVisits(); visits != 1 {
		t.Fatalf("a held-path-only change visited %d rows, want 1", visits)
	}
	if row := held.Sessions.Rows.GetShared("one"); row == nil || row.StorageProblem == nil {
		t.Fatalf("the session with an unresolved held path was not refreshed: row = %+v", row)
	}
	if row := held.Sessions.Rows.GetShared("two"); row == nil || row.StorageProblem != nil {
		t.Fatalf("the session without a held path was affected: row = %+v", row)
	}
}

func TestMoveEligibilityRefreshesWhenCheckoutOwnerChanges(t *testing.T) {
	controllerArg := controllerWithProfilesS2("codex")
	controllerArg.Config.Bundles["project"] = core.ProjectBundle{Repositories: []core.ProjectRepository{{}, {}}}
	first, second, child := phoneSession("first", 0), phoneSession("second", 0), phoneSession("child", 0)
	path := "/checkout"
	first.ProjectDirectory = &path
	insertSessionFixture(&controllerArg, first, nil)
	insertSessionFixture(&controllerArg, second, nil)
	insertSessionFixture(&controllerArg, child, &first.ID)
	runtimeArg := wiretypes.RuntimeProjection{Records: controllerArg.State.Sessions}
	var publisher viewerPublication
	before := publishFixture(t, &publisher, &controllerArg, &runtimeArg)
	if slices.Contains(before.Sessions.Rows.GetShared(child.ID).MoveExcludedHarnesses, core.HarnessKindMuse.ID()) {
		t.Fatal("attached checkout unexpectedly excludes Muse")
	}
	controllerArg.State.EnvironmentOwners.Insert(child.ID, second.ID)
	after := publishFixture(t, &publisher, &controllerArg, &runtimeArg)
	if !slices.Contains(after.Sessions.Rows.GetShared(child.ID).MoveExcludedHarnesses, core.HarnessKindMuse.ID()) {
		t.Fatal("owner rebind did not refresh the child's Move eligibility")
	}
	second.ProjectDirectory = &path
	controllerArg.State.Sessions.Insert(second.ID, second)
	afterOwnerEdit := publishFixture(t, &publisher, &controllerArg, &runtimeArg)
	if slices.Contains(afterOwnerEdit.Sessions.Rows.GetShared(child.ID).MoveExcludedHarnesses, core.HarnessKindMuse.ID()) {
		t.Fatal("owner checkout edit did not refresh the child's Move eligibility")
	}
}

// requireSameViewerSessions is `assert_eq!` on two `ViewerSessions`.
func requireSameViewerSessions(t *testing.T, want server.ViewerSessions, got server.ViewerSessions, label string) {
	t.Helper()
	if !want.Rows.Equal(got.Rows, func(a, b *server.ViewerSession) bool { return a.Equal(b) }) {
		t.Fatalf("%s: the session rows changed\n want %+v\n  got %+v", label, want.IntoRows(), got.IntoRows())
	}
}

func TestSessionVerdictsReconcileLifecycleMoveAndWorkspaceOffers(t *testing.T) {
	controllerArg := controllerWithProfilesS2("codex")
	checkpoint := phoneSession("checkpoint", 0)
	checkpoint.State = core.SessionStateCheckpointing
	checkpoint.Target = core.TargetLocatorLocalBare{WorkerRoot: "/checkpoint"}
	idle := phoneSession("idle", 0)
	idle.State = core.SessionStateRunning
	idle.Target = core.TargetLocatorLocalBare{WorkerRoot: "/idle"}
	failed := phoneSession("failed", 0)
	failed.State = core.SessionStateDestroying
	failedError := "destroy failed"
	failed.LastError = &failedError
	moving := phoneSession("moving", 0)
	moving.State = core.SessionStateRunning
	failedLaunch := phoneSession("retry-launch", 0)
	failedLaunch.State = core.SessionStateStartupCleanup
	launchError := "launch cleanup failed"
	failedLaunch.LastError = &launchError
	// Interrupted Moves: stopped with a checkpoint to retry from, and one a
	// running operation already owns.
	stopped := phoneSession("stopped", 0)
	stopped.State = core.SessionStateStopped
	retrying := phoneSession("retrying", 0)
	retrying.State = core.SessionStateDestroying
	for _, record := range []core.SessionRecord{idle, checkpoint, failed, moving, failedLaunch, stopped, retrying} {
		insertSessionFixture(&controllerArg, record, nil)
	}
	held := moveRecoveryFixtureS2()
	held.Selection.SessionID = "moving"
	held.Phase = core.MovePhaseFailed
	held.QueueAdmissionStarted = true
	runtimeArg := wiretypes.RuntimeProjection{Records: controllerArg.State.Sessions}
	for _, id := range []string{"idle", "checkpoint"} {
		runtimeArg.EnvironmentOwners.Insert(id, id)
		runtimeArg.Sessions.Insert(id, operationalView(id, runtimeTestOperational(id)))
	}
	runtimeArg.Moves.Insert("moving", held)
	retained := moveRecoveryFixtureS2()
	retained.Selection.SessionID = "stopped"
	retained.Phase = core.MovePhaseFailed
	retained.Checkpoint = &core.CheckpointMetadata{ArchivePath: "sessions/stopped.hel.zip"}
	runtimeArg.Moves.Insert("stopped", retained)
	owned := held
	owned.Selection.SessionID = "retrying"
	runtimeArg.Moves.Insert("retrying", owned)
	live := runtimeTestOperational("moving")
	live.HarnessTurn = &core.HarnessTurn{StartedAtMs: 10}
	view := client.RuntimeSessionViewFromManaged("moving", client.ManagedSessionView{})
	operational := core.NewSharedSnapshot(live)
	view.Operational = &operational
	runtimeArg.Sessions.Insert("moving", view)
	for _, id := range []string{"default", "other"} {
		runtimeArg.Metadata.Workspaces = append(runtimeArg.Metadata.Workspaces, core.WorkspaceRecord{
			ID:           id,
			Name:         id,
			CreatedAt:    "",
			LastOpenedAt: "",
			SessionCount: 0,
		})
	}
	runtimeArg.Metadata.FailedLaunchRetries = map[string]struct{}{"retry-launch": {}}
	var publisher viewerPublication
	snapshot := publishFixture(t, &publisher, &controllerArg, &runtimeArg)
	row := func(id string) *server.ViewerSession {
		t.Helper()
		found, ok := snapshot.Sessions.Get(id)
		if !ok {
			t.Fatalf("no row for %s", id)
		}
		return found
	}
	if !row("retry-launch").Verdict.Resume.Offered() {
		t.Fatal("a failed launch cleanup does not offer a retry")
	}
	failedRow := row("failed")
	if !failedRow.Verdict.LiveDashboard {
		t.Fatal("failed: not on the live dashboard")
	}
	if failedRow.Verdict.Transition != nil {
		t.Fatalf("failed: transition = %v, want none", *failedRow.Verdict.Transition)
	}
	if failedRow.Verdict.TransitionFailure == nil {
		t.Fatal("failed: no transition failure")
	}
	if !failedRow.Verdict.Stop.Offered() {
		t.Fatal("failed: stop is not offered")
	}
	if !failedRow.Capabilities.Suspend {
		t.Fatal("failed: suspend is not a capability")
	}
	if failedRow.Transitioning {
		t.Fatal("failed: the row is transitioning")
	}
	movingRow := row("moving")
	if movingRow.Verdict.MoveSession != wiretypes.SessionOfferMoveQueueHeld {
		t.Fatalf("moving: move offer = %v, want MoveQueueHeld", movingRow.Verdict.MoveSession)
	}
	if !movingRow.Verdict.ActiveWork {
		t.Fatal("moving: no active work")
	}
	for name, capability := range map[string]bool{
		"interrupt_turn":   movingRow.Capabilities.InterruptTurn,
		"interrupt_all":    movingRow.Capabilities.InterruptAll,
		"change_workspace": movingRow.Capabilities.ChangeWorkspace,
	} {
		if capability {
			t.Fatalf("moving: capability %s is on", name)
		}
	}
	for id, retry := range map[string]bool{"moving": true, "stopped": true, "retrying": false} {
		found := row(id)
		if found.Verdict.MoveSession.Offered() || found.Verdict.MoveRetry != retry || found.Capabilities.MoveSession != retry {
			t.Fatalf("%s: new Move = %v, retry = %v, capability = %v; want only a retry: %v",
				id, found.Verdict.MoveSession, found.Verdict.MoveRetry, found.Capabilities.MoveSession, retry)
		}
	}
	checkpointRow := row("checkpoint")
	if checkpointRow.Verdict.Transition != nil {
		t.Fatalf("checkpoint: transition = %v, want none", *checkpointRow.Verdict.Transition)
	}
	if !checkpointRow.Verdict.ChangeWorkspace.Offered() {
		t.Fatal("checkpoint: change workspace is not offered")
	}
	if !checkpointRow.Capabilities.ChangeWorkspace {
		t.Fatal("checkpoint: change_workspace is not a capability")
	}
	if checkpointRow.Verdict.Stop != wiretypes.SessionOfferOperationInProgress {
		t.Fatalf("checkpoint: stop offer = %v, want OperationInProgress", checkpointRow.Verdict.Stop)
	}
	for name, capability := range map[string]bool{
		"suspend":      checkpointRow.Capabilities.Suspend,
		"restart":      checkpointRow.Capabilities.Restart,
		"move_session": checkpointRow.Capabilities.MoveSession,
	} {
		if capability {
			t.Fatalf("checkpoint: capability %s is on", name)
		}
	}

	checkPush := func(id string, want wiretypes.SessionOffer) {
		t.Helper()
		session := row(id)
		if session.Verdict.PushBranch != want || session.Capabilities.PushBranch != want.Offered() {
			t.Errorf("%s: push = %v, capability = %v, want %v", id, session.Verdict.PushBranch, session.Capabilities.PushBranch, want)
		}
		for _, detail := range []bool{false, true} {
			projected := *session
			projected.Verdict.LiveDashboard = detail
			projected.Capabilities.Open = detail
			l := l10n.For("es")
			wire, err := server.WireRowOf(&projected, l)
			if err != nil {
				t.Fatal(err)
			}
			value, present := wire.Row.Get("push_unavailable")
			if want.Offered() {
				if present {
					t.Errorf("%s detail=%v: ready push has reason %v", id, detail, value)
				}
			} else if reason := l.T("a session transition is in progress"); reason == "" || value != reason {
				t.Errorf("%s detail=%v: push reason = %v, want %q", id, detail, value, reason)
			}
		}
	}
	checkPush("checkpoint", wiretypes.SessionOfferReady)
	runtimeArg.Metadata.Lifecycles = []wiretypes.RuntimeLifecycleView{{SessionID: "idle", Kind: wiretypes.RuntimeLifecycleKindSuspend}}
	snapshot = publishFixture(t, &publisher, &controllerArg, &runtimeArg)
	checkPush("idle", wiretypes.SessionOfferTransitioning)
	runtimeArg.Metadata.Lifecycles = nil
	active := moveRecoveryFixtureS2()
	active.Selection.SessionID = "idle"
	active.Phase = core.MovePhaseCapturing
	runtimeArg.Moves.Insert("idle", active)
	snapshot = publishFixture(t, &publisher, &controllerArg, &runtimeArg)
	checkPush("idle", wiretypes.SessionOfferTransitioning)
	runtimeArg.Moves.Remove("idle")
	snapshot = publishFixture(t, &publisher, &controllerArg, &runtimeArg)
	checkPush("idle", wiretypes.SessionOfferReady)
}

func TestBrowserOperationOmitsPrivateLifecycleNotice(t *testing.T) {
	const diagnostic = "private-cache-diagnostic"
	view := wiretypes.RuntimeLifecycleView{OperationID: "resume", SessionID: "one", Kind: wiretypes.RuntimeLifecycleKindResume, Notice: new(diagnostic)}
	operation := viewerOperation(&view)
	session := server.ViewerSession{ID: view.SessionID, Operation: &operation}
	for _, detail := range []bool{false, true} {
		session.Verdict.LiveDashboard = detail
		session.Capabilities.Open = detail
		wire, err := server.WireRowOf(&session, l10n.Localizer{})
		requireNoError(t, err)
		raw, _ := wire.Row.Get("operation")
		op, ok := raw.(jsonvalue.Object)
		if !ok {
			t.Fatalf("missing operation in browser row: %v", raw)
		}
		if notice, found := op.Get("notice"); found {
			t.Errorf("detail=%v leaked private lifecycle notice %v", detail, notice)
		}
	}
	if view.Notice == nil || *view.Notice != diagnostic {
		t.Fatal("browser projection changed the terminal's lifecycle notice")
	}
}

func TestViewerRefreshesUnchangedSessionWhenPeerRenamedOrSuspended(t *testing.T) {
	c := controllerWithProfilesS2("codex")
	other := "Different title"
	first := phoneSession("11111111111111111111111111111111", 0)
	peer := phoneSession("22222222222222222222222222222222", 0)
	insertSessionFixture(&c, first, nil)

	var publisher viewerPublication
	var runtime wiretypes.RuntimeProjection
	check := func(collision bool) {
		t.Helper()
		runtime.Revision++
		runtime.Records = c.State.Sessions
		runtime.SessionNameSuffixes = chat.NewSessionNames(&c.State).Suffixes
		snapshot := publishFixture(t, &publisher, &c, &runtime)
		row, ok := snapshot.Sessions.Get(first.ID)
		if !ok {
			t.Fatal("missing original session")
		}
		for _, detail := range []bool{false, true} {
			view := *row
			view.Verdict.LiveDashboard = detail
			view.Capabilities.Open = detail
			wire, err := server.WireRowOf(&view, l10n.For("en"))
			if err != nil {
				t.Fatal(err)
			}
			for _, key := range []string{"title", "given_title"} {
				if got, _ := wire.Row.Get(key); got != first.ListedTitle() {
					t.Errorf("%s = %v, want raw title %q", key, got, first.ListedTitle())
				}
			}
			value, present := wire.Row.Get("display_title")
			if present != collision || (collision && value != first.ListedTitle()+" · "+core.ShortID(first.ID)) {
				t.Errorf("detail=%v collision=%v display_title=%v", detail, collision, value)
			}
		}
	}
	check(false)
	insertSessionFixture(&c, peer, nil)
	check(true)
	c.State.Sessions.GetMut(peer.ID).SessionTitleOverride = &other
	check(false)
	c.State.Sessions.GetMut(peer.ID).SessionTitleOverride = first.SessionTitleOverride
	check(true)
	c.State.Sessions.GetMut(peer.ID).State = core.SessionStateStopped
	check(false)
	c.State.Sessions.GetMut(peer.ID).State = core.SessionStateRunning
	check(true)
	c.State.Sessions.Remove(peer.ID)
	c.State.EnvironmentOwners.Remove(peer.ID)
	check(false)
}
