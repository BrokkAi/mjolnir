// Port of mj-store/src/database/tests.rs, continued (container settings
// through queue entry kinds).

package store

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func dtContainerAllocation(cpus, memoryBytes uint64) core.SessionResourceAllocation {
	return core.SessionResourceAllocationContainer{Cpus: cpus, MemoryBytes: memoryBytes}
}

func TestContainerSettingsWriteOverridesMountsAndRememberedSources(t *testing.T) {
	database := dtDatabase(t, "hel.sqlite3")
	record := session("session-1", "project-1")
	dtOK(t, SaveSessionTo(database, &record))
	host := "local"
	dtOK(t, rememberSources(database, host, []string{"/host/datasets", "/host/models"}))

	dtMust(setSessionContainerSettingsTo(
		database,
		"session-1",
		&ValidatedContainerSettings{
			Change: core.ContainerSettingsChange{
				ResourceAllocation: dtContainerAllocation(6, 12<<30),
				Mounts: []core.AdditionalMount{{
					Source:      "/host/models",
					Destination: "/mnt/models",
					Access:      core.MountAccessRo,
				}},
				ForgottenMountSources: []string{"/host/models"},
			},
			Baseline:         ContainerSettingsBaselineOf(&record),
			MountHistoryHost: &host,
		},
		"2026-08-13T00:00:00Z",
	))

	loaded := dtMust(LoadStateFrom(database))
	session := dtSessionOf(loaded, "session-1")
	dtEqual(t, session.ResourceAllocation, dtContainerAllocation(6, 12<<30))
	dtEqual(t, session.AdditionalMounts, []core.AdditionalMount{{
		Source:      "/host/models",
		Destination: "/mnt/models",
		Access:      core.MountAccessRo,
	}})
	dtEqual(t, session.UpdatedAt, "2026-08-13T00:00:00Z")
	dtEqual(t, *loaded.MountHistory.Index("local"), []string{"/host/models", "/host/datasets"})
}

func TestAppliedContainerSizePreservesPendingSettings(t *testing.T) {
	database := dtDatabase(t, "hel.sqlite3")
	record := session("session-1", "project-1")
	record.State = core.SessionStateRunning
	record.AdditionalMounts = []core.AdditionalMount{{Source: "/host/models", Destination: "/mnt/models", Access: core.MountAccessRo}}
	runtime := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalPodman{})
	runtime.ContainerSettings = &core.ContainerSettings{ResourceAllocation: dtContainerAllocation(2, 4<<30)}
	record.TargetRuntime = &runtime
	dtOK(t, SaveSessionTo(database, &record))
	host := "local"
	dtOK(t, rememberSources(database, host, []string{"/host/cache"}))

	settings := ValidatedContainerSettings{
		Baseline:         ContainerSettingsBaselineOf(&record),
		AppliedSize:      dtContainerAllocation(8, 16<<30),
		MountHistoryHost: &host,
		Change:           core.ContainerSettingsChange{ForgottenMountSources: []string{"/host/cache"}},
	}
	// Reload between dispatch and settlement. Reserving a growth cannot
	// publish the edit or erase the last confirmed limits.
	reservation := core.PendingContainerResize{ContainerID: "one", Change: settings.Change}
	size := core.SessionResourceAllocationContainer{Cpus: 1, MemoryBytes: 12 << 30}
	begin := func() error { return beginContainerResizeTo(database, record.ID, settings.Baseline, size, reservation) }
	dtOK(t, begin())
	pending := dtSessionOf(dtMust(LoadStateFrom(database)), record.ID)
	dtEqual(t, pending.TargetRuntime.ContainerSettings.ResourceAllocation, runtime.ContainerSettings.ResourceAllocation)
	dtEqual(t, core.CountedContainerAllocation(&pending), dtContainerAllocation(2, 12<<30))
	dtEqual(t, ContainerSettingsBaselineOf(&pending), settings.Baseline)

	if err := begin(); err == nil {
		t.Fatal("accepted a second resize while an earlier one was unconfirmed")
	}
	deferred := ValidatedContainerSettings{
		Baseline: settings.Baseline,
		Change:   core.ContainerSettingsChange{ResourceAllocation: record.ResourceAllocation, Mounts: record.AdditionalMounts},
	}
	if _, err := setSessionContainerSettingsTo(database, record.ID, &deferred, record.UpdatedAt); err == nil {
		t.Fatal("accepted competing desired edit")
	}
	failure := ContainerResizeFailure{Notice: core.RefusalPreconditionf("resize failed")}
	stale := reservation
	stale.Change.ForgottenMountSources = nil
	if err := endContainerResizeTo(database, record.ID, stale, failure); err == nil {
		t.Fatal("released another edit")
	}
	dtOK(t, endContainerResizeTo(database, record.ID, reservation, failure))
	released := dtSessionOf(dtMust(LoadStateFrom(database)), record.ID)
	dtEqual(t, released.TargetRuntime.ContainerSettings.UnconfirmedResize, runtime.ContainerSettings.UnconfirmedResize)
	dtEqual(t, core.CountedContainerAllocation(&released), runtime.ContainerSettings.ResourceAllocation)

	size = settings.AppliedSize.(core.SessionResourceAllocationContainer)
	dtOK(t, begin())
	settings.CompletingContainerID = reservation.ContainerID
	wrong := settings
	wrong.AppliedSize = dtContainerAllocation(1, 2<<30)
	if _, err := setSessionContainerSettingsTo(database, record.ID, &wrong, record.UpdatedAt); err == nil {
		t.Fatal("accepted a different applied size")
	}
	dtMust(setSessionContainerSettingsTo(database, record.ID, &settings, record.UpdatedAt))
	if err := endContainerResizeTo(database, record.ID, reservation, failure); err == nil {
		t.Fatal("released settled edit")
	}
	state := dtMust(LoadStateFrom(database))
	loaded := dtSessionOf(state, record.ID)
	if loaded.TargetRuntime.ContainerSettings.PendingResize != nil || len(loaded.AdditionalMounts) != 0 {
		t.Fatal("resize did not commit desired settings")
	}
	if state.MountHistory.ContainsKey(host) {
		t.Fatal("forgotten suggestion retained")
	}
	dtEqual(t, core.CountedContainerAllocation(&loaded), dtContainerAllocation(8, 16<<30))
	if loaded.TargetRuntime.ContainerSettings.UnconfirmedResize != nil {
		t.Fatal("confirmed resize retained its reservation")
	}
	conn := dtOpen(t, database)
	id := dtQuery[string](t, conn, "SELECT environment_id FROM environment_bindings WHERE session_id=?1", record.ID)
	env := dtMust(readEnvironment(conn, id))
	dtEqual(t, env.Placement.Runtime.ContainerSettings, loaded.TargetRuntime.ContainerSettings)
}

func TestPendingResizeDefersSettingsWhenContainerDisappears(t *testing.T) {
	database := dtDatabase(t, "hel.sqlite3")
	record := session("session-1", "project-1")
	record.State = core.SessionStateParked
	record.ResourceAllocation = dtContainerAllocation(4, 8<<30)
	runtime := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalPodman{})
	applied := core.ContainerSettingsRequested(&record)
	runtime.ContainerSettings = &applied
	record.TargetRuntime = &runtime
	dtOK(t, SaveSessionTo(database, &record))
	host := "local"
	dtOK(t, rememberSources(database, host, []string{"/host/cache"}))

	// The accepted edit cleared the override to use a concrete target default.
	pending := core.PendingContainerResize{ContainerID: "gone", Change: core.ContainerSettingsChange{ForgottenMountSources: []string{"/host/cache"}}}
	save := ValidatedContainerSettings{
		Baseline: ContainerSettingsBaselineOf(&record), Change: pending.Change,
		MountHistoryHost: &host, CompletingContainerID: pending.ContainerID,
	}
	size := core.SessionResourceAllocationContainer{Cpus: 2, MemoryBytes: 4 << 30}
	dtOK(t, beginContainerResizeTo(database, record.ID, save.Baseline, size, pending))
	dtMust(setSessionContainerSettingsTo(database, record.ID, &save, record.UpdatedAt))
	state := dtMust(LoadStateFrom(database))
	loaded := dtSessionOf(state, record.ID)
	if loaded.ResourceAllocation != nil || state.MountHistory.ContainsKey(host) {
		t.Fatal("deferred resize lost the accepted edit")
	}
	snapshot := loaded.TargetRuntime.ContainerSettings
	if snapshot.PendingResize != nil || snapshot.UnconfirmedResize != nil || snapshot.ResourceAllocation != applied.ResourceAllocation {
		t.Fatalf("deferred resize left snapshot %+v", snapshot)
	}
}

func TestLiveResizeClearsOverrideAndChargesTargetDefault(t *testing.T) {
	database := dtDatabase(t, "hel.sqlite3")
	record := session("session-1", "project-1")
	record.State = core.SessionStateRunning
	runtime := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalPodman{})
	applied := core.ContainerSettingsRequested(&record)
	runtime.ContainerSettings = &applied
	record.TargetRuntime = &runtime
	dtOK(t, SaveSessionTo(database, &record))

	size := dtContainerAllocation(4, 8<<30)
	settings := ValidatedContainerSettings{
		Baseline:    ContainerSettingsBaselineOf(&record),
		Change:      core.ContainerSettingsChange{Mounts: record.AdditionalMounts},
		AppliedSize: size,
	}
	dtMust(setSessionContainerSettingsTo(database, record.ID, &settings, "2026-08-13T00:00:00Z"))

	// A second editor still has the original override as its baseline.
	settings.AppliedSize = dtContainerAllocation(6, 12<<30)
	settings.Change.ResourceAllocation = settings.AppliedSize
	_, err := setSessionContainerSettingsTo(database, record.ID, &settings, "2026-08-13T00:01:00Z")
	if _, refused := core.RefusalOf(err); !refused {
		t.Fatalf("expected stale settings refusal, got %v", err)
	}

	loaded := dtSessionOf(dtMust(LoadStateFrom(database)), record.ID)
	dtEqual(t, loaded.ResourceAllocation, nil)
	dtEqual(t, core.CountedContainerAllocation(&loaded), size)
	dtEqual(t, loaded.TargetRuntime.ContainerSettings.AdditionalMounts, record.AdditionalMounts)
	conn := dtOpen(t, database)
	id := dtQuery[string](t, conn, "SELECT environment_id FROM environment_bindings WHERE session_id=?1", record.ID)
	env := dtMust(readEnvironment(conn, id))
	dtEqual(t, env.Placement.Runtime.ContainerSettings, loaded.TargetRuntime.ContainerSettings)
}

func TestMountReadOnlyRoundTripsThroughBothWriters(t *testing.T) {
	database := dtSeededDatabase(t, "hel.sqlite3")
	record := session("session-1", "project-1")
	record.AdditionalMounts = []core.AdditionalMount{
		{Source: "/host/cache", Destination: "/mnt/cache", Access: core.MountAccessCow},
		{Source: "/net/share", Destination: "/mnt/share", Access: core.MountAccessRo},
		{Source: "/host/build-cache", Destination: "/mnt/build-cache", Access: core.MountAccessRw},
	}

	dtOK(t, SaveSessionTo(database, &record))
	dtEqual(t, dtSessionOf(dtMust(LoadStateFrom(database)), "session-1").AdditionalMounts, record.AdditionalMounts)
}

func TestReadWriteMountsSurviveAnOlderWriterRewritingSessionMounts(t *testing.T) {
	database := dtSeededDatabase(t, "hel.sqlite3")
	record := session("session-1", "project-1")
	record.AdditionalMounts = []core.AdditionalMount{
		{Source: "/host/build-cache", Destination: "/mnt/build-cache", Access: core.MountAccessRw},
		{Source: "/host/scratch", Destination: "/mnt/scratch", Access: core.MountAccessRw},
	}
	dtOK(t, SaveSessionTo(database, &record))

	// An older build rewrites `session_mounts` from its own view, where a
	// read-write mount is merely not read-only, and knows nothing of the
	// access table. Here it keeps the first mount and makes the second one
	// read-only.
	connection := dtOpen(t, database)
	dtExec(t, connection, "DELETE FROM session_mounts WHERE session_id = 'session-1'")
	for _, row := range []struct {
		ordinal  int64
		mount    core.AdditionalMount
		readOnly int64
	}{{0, record.AdditionalMounts[0], 0}, {1, record.AdditionalMounts[1], 1}} {
		dtExec(t, connection, `INSERT INTO session_mounts(session_id, ordinal, source, destination, read_only)
                 VALUES ('session-1', ?1, ?2, ?3, ?4)`,
			row.ordinal, pathToBlob(row.mount.Source), pathToBlob(row.mount.Destination), row.readOnly)
	}
	dtOK(t, connection.Close())

	loaded := dtSessionOf(dtMust(LoadStateFrom(database)), "session-1").AdditionalMounts
	dtEqual(t, loaded[0].Access, core.MountAccessRw)
	dtEqual(t, loaded[1].Access, core.MountAccessRo)
}

// Hard-won: b91beebe: a stale lifecycle write erased newer mounts and container settings
func TestLifecycleSavePreservesContainerSettingsAndMounts(t *testing.T) {
	database := dtDatabase(t, "hel.sqlite3")
	stale := session("session-1", "project-1")
	stale.AdditionalMounts = nil
	dtOK(t, SaveSessionTo(database, &stale))

	// A read-only mount proves the flag survives a stale lifecycle save too.
	attached := core.AdditionalMount{Source: "/host/models", Destination: "/mnt/models", Access: core.MountAccessRo}
	dtMust(setSessionContainerSettingsTo(
		database,
		"session-1",
		&ValidatedContainerSettings{
			Change:   core.ContainerSettingsChange{ResourceAllocation: dtContainerAllocation(6, 12<<30), Mounts: []core.AdditionalMount{attached}},
			Baseline: ContainerSettingsBaselineOf(&stale),
		},
		"2026-08-15T00:00:00Z",
	))

	// The lifecycle writer still holds the record as it was before the
	// container settings were edited.
	stale.State = core.SessionStateDestroying
	stale.UpdatedAt = "2026-08-15T00:01:00Z"
	dtOK(t, saveLifecycleSessionTo(database, &stale))

	loaded := dtMust(LoadStateFrom(database))
	session := dtSessionOf(loaded, "session-1")
	dtEqual(t, session.State, core.SessionStateDestroying)
	dtEqual(t, session.AdditionalMounts, []core.AdditionalMount{attached})
	dtEqual(t, session.ResourceAllocation, dtContainerAllocation(6, 12<<30))
}

func dtPushReview(reviewers ...core.SubagentChoice) *core.SessionReview {
	review := core.SessionReview(core.SessionReviewPush{Reviewers: &reviewers})
	return &review
}

func TestASessionKeepsItsReviewChoiceThroughLifecycleWrites(t *testing.T) {
	database := dtDatabase(t, "hel.sqlite3")
	record := session("session-1", "project-1")
	record.Review = dtPushReview(core.SubagentChoice{Model: "gpt-6-astra", Effort: dtPtr("high")})
	dtOK(t, SaveSessionTo(database, &record))
	record.State = core.SessionStateRunning
	dtOK(t, saveLifecycleSessionTo(database, &record))

	loaded := dtMust(LoadStateFrom(database))
	dtEqual(t, dtSessionOf(loaded, "session-1").Review,
		dtPushReview(core.SubagentChoice{Model: "gpt-6-astra", Effort: dtPtr("high")}),
		"writes omit the legacy tier while preserving the review choice")
}

// Per-turn review was removed. A session stored with the `turn` mode (or the
// older `on`) by an earlier build loads as before-push review with the same
// reviewers, and the next write stores `push`.
func TestASessionStoredWithTurnReviewLoadsAsPushAndIsRewrittenAsPush(t *testing.T) {
	database := dtDatabase(t, "hel.sqlite3")
	reviewers := `[{"model":"gpt-6-astra","effort":"high"}]`
	stored := []string{
		fmt.Sprintf(`{"mode":"turn","reviewers":%s}`, reviewers),
		fmt.Sprintf(`{"mode":"on","reviewers":%s}`, reviewers),
	}
	expected := dtPushReview(core.SubagentChoice{Model: "gpt-6-astra", Effort: dtPtr("high")})
	for _, reviewJSON := range stored {
		record := session("session-1", "project-1")
		record.Review = expected
		dtOK(t, SaveSessionTo(database, &record))
		dtExec(t, dtRaw(t, database), "UPDATE sessions SET review_json = ?1 WHERE session_id = 'session-1'", reviewJSON)
		loaded := dtMust(LoadStateFrom(database))
		dtEqual(t, dtSessionOf(loaded, "session-1").Review, expected)
		reloaded := dtSessionOf(loaded, "session-1")
		dtOK(t, SaveSessionTo(database, &reloaded))
		rewritten := dtQuery[string](t, dtRaw(t, database), "SELECT review_json FROM sessions WHERE session_id = 'session-1'")
		dtTrue(t, strings.Contains(rewritten, `"mode":"push"`), rewritten)
	}
}

// Hard-won: 06cfc1cfe: reviewer-only flags replaced before-push review with end-of-turn.
func TestInheritedSessionReviewSurvivesLifecycleWritesAndKeepsTriggerInheritance(t *testing.T) {
	database := dtDatabase(t, "hel.sqlite3")
	threeReviewers := func() *[]core.SubagentChoice {
		choice := core.SubagentChoice{Model: "gpt-6-astra", Effort: dtPtr("high")}
		return &[]core.SubagentChoice{choice, choice, choice}
	}
	record := session("session-1", "project-1")
	inherit := core.SessionReview(core.SessionReviewInherit{Reviewers: threeReviewers()})
	record.Review = &inherit
	dtOK(t, SaveSessionTo(database, &record))
	record.State = core.SessionStateRunning
	dtOK(t, saveLifecycleSessionTo(database, &record))

	loaded := dtMust(LoadStateFrom(database))
	review := dtSessionOf(loaded, "session-1").Review
	dtTrue(t, review != nil, "the review choice survives")
	dtEqual(t, *review, core.SessionReview(core.SessionReviewInherit{Reviewers: threeReviewers()}))
	// The session reviewer choice enables review with either global list.
	for _, entry := range []struct {
		globalReviewers []core.SubagentChoice
		trigger         core.ReviewTrigger
	}{
		{nil, core.ReviewTriggerPush},
		{[]core.SubagentChoice{{Model: "gpt-6-sol"}}, core.ReviewTriggerPush},
	} {
		global := core.ReviewConfig{Reviewers: entry.globalReviewers}
		effective := global.ForSession(*review)
		dtEqual(t, effective.Trigger(), entry.trigger)
		dtEqual(t, len(effective.Reviewers), 3)
	}
}

func TestASessionKeepsItsProjectMemoryAndMailboxOptOutsThroughLifecycleWrites(t *testing.T) {
	database := dtDatabase(t, "hel.sqlite3")
	record := session("session-1", "project-1")
	record.NoProjectMemory = true
	record.NoGithubEvents = true
	dtOK(t, SaveSessionTo(database, &record))
	record.State = core.SessionStateRunning
	dtOK(t, saveLifecycleSessionTo(database, &record))

	loaded := dtMust(LoadStateFrom(database))
	dtTrue(t, dtSessionOf(loaded, "session-1").NoProjectMemory)
	dtTrue(t, dtSessionOf(loaded, "session-1").NoGithubEvents)
	ordinary := session("session-2", "project-1")
	dtOK(t, SaveSessionTo(database, &ordinary))
	loaded = dtMust(LoadStateFrom(database))
	dtTrue(t, !dtSessionOf(loaded, "session-2").NoProjectMemory)
	dtTrue(t, !dtSessionOf(loaded, "session-2").NoGithubEvents)
}

// Hard-won: d92ab7ce: the lifecycle UPDATE omitted build_cache_json and live sessions reloaded without their mounted cache
func TestProvisioningPersistsTheBuildCacheItResolved(t *testing.T) {
	database := dtDatabase(t, "hel.sqlite3")
	record := session("session-1", "project-1")
	dtOK(t, SaveSessionTo(database, &record))

	// Provisioning resolves the cache once the container's mounts are fixed
	// and then saves through the lifecycle path, which is the only write a
	// newly provisioned session gets.
	record.State = core.SessionStateRunning
	record.BuildCache = &core.SessionBuildCache{
		Host:      "ssh:morannon",
		Directory: "/mnt/nvme/mbx",
		MaxSize:   dtPtr("1000GB"),
	}
	dtOK(t, saveLifecycleSessionTo(database, &record))

	loaded := dtMust(LoadStateFrom(database))
	dtEqual(t, dtSessionOf(loaded, "session-1").BuildCache, record.BuildCache,
		"a resumed session must find the cache its container is already mounting")
}

// dtMarked is the result of a missing-target report as Rust's
// Option<SessionState>: nil when nothing changed.
func dtMarked(state core.SessionState, changed bool, err error) *core.SessionState {
	if err != nil {
		panic(fmt.Sprintf("called unwrap on an error: %v", err))
	}
	if !changed {
		return nil
	}
	return &state
}

// Hard-won: #1444: repeated missing-target reports rewrote a recoverable error and announced it again.
func TestMissingTargetKeepsACheckpointedSessionRecoverableAndLosesOneWithoutCheckpoint(t *testing.T) {
	database := dtDatabase(t, "hel.sqlite3")
	live := session("session-1", "project-1")
	live.State = core.SessionStateRunning
	dtOK(t, SaveSessionTo(database, &live))

	dtEqual(t, dtMarked(markSessionTargetMissingTo(database, "session-1", "managed container is missing", "2026-08-25T16:00:00Z")),
		dtPtr(core.SessionStateError))
	loaded := dtMust(LoadStateFrom(database))
	recoverable := dtSessionOf(loaded, "session-1")
	dtEqual(t, recoverable.State, core.SessionStateError)
	dtEqual(t, recoverable.LastError, dtPtr("managed container is missing"))
	// It keeps the locator of the missing container, and with it the fact that
	// the container is gone, so it has no live checkout to read (#3152).
	dtEqual(t, recoverable.PlacementLoss, core.SessionFailureTargetMissing)
	dtEqual(t, recoverable.Target != nil && !recoverable.HasLiveCheckout(&core.Config{}), true)

	dtEqual(t, dtMarked(markSessionTargetMissingTo(database, "session-1", "late duplicate", "2026-08-25T16:01:00Z")),
		(*core.SessionState)(nil))

	unrecoverable := session("session-2", "project-1")
	unrecoverable.State = core.SessionStateRunning
	unrecoverable.Checkpoint = nil
	dtOK(t, SaveSessionTo(database, &unrecoverable))
	dtEqual(t, dtMarked(markSessionTargetMissingTo(database, "session-2", "managed container is missing", "2026-08-25T16:02:00Z")),
		dtPtr(core.SessionStateLost))

	loaded = dtMust(LoadStateFrom(database))
	dtEqual(t, dtSessionOf(loaded, "session-1").LastError, dtPtr("managed container is missing"))
	dtEqual(t, dtSessionOf(loaded, "session-1").UpdatedAt, "2026-08-25T16:00:00Z")
	dtEqual(t, dtSessionOf(loaded, "session-2").State, core.SessionStateLost)

	dtEqual(t, dtMarked(markSessionTargetMissingTo(database, "session-2", "late duplicate", "2026-08-25T16:03:00Z")),
		(*core.SessionState)(nil))

	// A failed close replaces the message but cannot restore the checkout.
	recoverable.LastError = dtPtr("close failed")
	dtOK(t, saveLifecycleSessionTo(database, &recoverable))
	read := func() core.SessionRecord { return dtSessionOf(dtMust(LoadStateFrom(database)), live.ID) }
	saved := read()
	dtEqual(t, saved.LastError, recoverable.LastError)
	dtEqual(t, saved.PlacementLoss, core.SessionFailureTargetMissing)

	for next, want := range map[core.SessionState]core.SessionFailureKind{
		core.SessionStateClosing:        core.SessionFailureTargetMissing,
		core.SessionStateDestroying:     core.SessionFailureTargetMissing,
		core.SessionStateStopped:        core.SessionFailureTargetMissing,
		core.SessionStateProvisioning:   core.SessionFailureTargetMissing,
		core.SessionStateStartupCleanup: core.SessionFailureTargetMissing,
		core.SessionStateLost:           core.SessionFailureTargetMissing,
		core.SessionStateRunning:        "",
		core.SessionStateDisconnected:   "",
		core.SessionStateCheckpointing:  "",
		core.SessionStateParked:         "",
	} {
		dtOK(t, SaveSessionTo(database, &live))
		dtEqual(t, dtMarked(markSessionTargetMissingTo(database, live.ID, "missing", live.UpdatedAt)), dtPtr(core.SessionStateError))
		record := read()
		record.State = next
		if next == core.SessionStateRunning {
			_, err := markSessionWorkerConnectedTo(database, live.ID, nil, live.UpdatedAt, true)
			dtOK(t, err)
		} else {
			dtOK(t, saveLifecycleSessionTo(database, &record))
		}
		saved := read()
		dtEqual(t, saved.State, next)
		dtEqual(t, saved.PlacementLoss, want, next.AsStr())
		dtEqual(t, saved.HasLiveCheckout(&core.Config{}), want == "", next.AsStr())
	}

	// A full-restore Resume releases the lost target before it reserves a
	// replacement, and a failed attempt can keep that replacement in Error.
	// The loss described the released target, so the replacement is not
	// known to be lost, even under the same locator.
	dtOK(t, SaveSessionTo(database, &live))
	dtEqual(t, dtMarked(markSessionTargetMissingTo(database, live.ID, "missing", live.UpdatedAt)), dtPtr(core.SessionStateError))
	resumed := read()
	replacement := resumed.Target
	resumed.State = core.SessionStateProvisioning
	dtOK(t, saveLifecycleSessionTo(database, &resumed))
	dtEqual(t, read().PlacementLoss, core.SessionFailureTargetMissing)
	resumed.Target = nil
	dtOK(t, saveLifecycleSessionTo(database, &resumed))
	dtEqual(t, read().PlacementLoss, core.SessionFailureKind(""))
	resumed.Target = replacement
	dtOK(t, saveLifecycleSessionTo(database, &resumed))
	resumed.State = core.SessionStateError
	resumed.LastError = dtPtr("resume failed and kept its new target")
	dtOK(t, saveLifecycleSessionTo(database, &resumed))
	failedResume := read()
	dtEqual(t, failedResume.PlacementLoss, core.SessionFailureKind(""))
	dtEqual(t, failedResume.Target != nil && failedResume.HasLiveCheckout(&core.Config{}), true)
}

func TestALateMissingWorkspaceReportCannotInvalidateANewerSession(t *testing.T) {
	database := dtDatabase(t, "hel.sqlite3")
	live := session("session-1", "project-1")
	live.State = core.SessionStateRunning
	live.UpdatedAt = "2026-09-08T00:00:00Z"
	dtOK(t, SaveSessionTo(database, &live))
	observed := live.UpdatedAt
	live.UpdatedAt = "2026-09-08T00:01:00Z"
	dtOK(t, SaveSessionTo(database, &live))

	dtEqual(t, dtMarked(markSessionTargetMissingIfCurrentTo(database, live.ID, "old working directory is missing", "2026-09-08T00:02:00Z", &observed, "")),
		(*core.SessionState)(nil))
	dtEqual(t, dtSessionOf(dtMust(LoadStateFrom(database)), live.ID).State, core.SessionStateRunning)
	// A resume may enter Provisioning within the same timestamp second as
	// the old Running observation. State must guard that transition too.
	live.State = core.SessionStateProvisioning
	dtOK(t, SaveSessionTo(database, &live))
	dtEqual(t, dtMarked(markSessionTargetMissingIfCurrentTo(database, live.ID, "old working directory is missing", "2026-09-08T00:02:00Z", dtPtr(live.UpdatedAt), "")),
		(*core.SessionState)(nil))
	dtEqual(t, dtSessionOf(dtMust(LoadStateFrom(database)), live.ID).State, core.SessionStateProvisioning)
	live.State = core.SessionStateRunning
	dtOK(t, SaveSessionTo(database, &live))
	dtEqual(t, dtMarked(markSessionTargetMissingIfCurrentTo(database, live.ID, "current working directory is missing", "2026-09-08T00:02:00Z", dtPtr(live.UpdatedAt), "")),
		dtPtr(core.SessionStateError))
	loaded := dtMust(LoadStateFrom(database))
	dtEqual(t, dtSessionOf(loaded, live.ID).Checkpoint, live.Checkpoint)
	dtEqual(t, dtSessionOf(loaded, live.ID).LastError, dtPtr("current working directory is missing"))
	dtEqual(t, dtMarked(markSessionTargetMissingIfCurrentTo(database, live.ID, "confirmed missing", "2026-09-08T00:03:00Z", dtPtr(live.UpdatedAt), core.SessionStateError)),
		(*core.SessionState)(nil)) // a stale retry cannot overwrite the Error revision
	dtEqual(t, dtMarked(markSessionTargetMissingIfCurrentTo(database, live.ID, "confirmed missing", "2026-09-08T00:03:00Z", dtPtr("2026-09-08T00:02:00Z"), core.SessionStateError)),
		dtPtr(core.SessionStateError))
}

// A mirror published after the daemon observed a session does not change the
// session's revision, so the observation stays current. The transaction that
// chooses Error or Lost words the error from the same recovery-copy fact, so
// the words cannot disagree with the state.
func TestMissingWorkspaceErrorIsWordedFromTheCopyThatDecidesItsState(t *testing.T) {
	database := dtDatabase(t, "hel.sqlite3")
	word := func(recovery WorkspaceRecovery) string {
		switch recovery {
		case WorkspaceFromCopy:
			return "rebuild it from the copy"
		case WorkspaceAttached:
			return "restore the directory"
		default:
			return "no copy"
		}
	}
	for _, test := range []struct {
		id                  string
		published, attached bool
		state               core.SessionState
		detail              string
	}{
		{"without-copy", false, false, core.SessionStateLost, "no copy"},
		{"mirror-after-observation", true, false, core.SessionStateError, "rebuild it from the copy"},
		{"attached", false, true, core.SessionStateError, "restore the directory"},
		{"attached-with-mirror", true, true, core.SessionStateError, "restore the directory"},
	} {
		live := session(test.id, "project-1")
		if test.attached {
			live.ProjectDirectory = dtPtr("/srv/project-1")
			live.Target = core.TargetLocatorSshBare{Host: "builder", Workspace: "/workers/" + test.id}
		}
		live.State = core.SessionStateRunning
		live.Checkpoint = nil
		live.UpdatedAt = "2026-12-27T00:00:00Z"
		dtOK(t, SaveSessionTo(database, &live))
		observed := live.UpdatedAt
		connection := dtMust(open(database))
		if test.published {
			if _, err := connection.Exec("INSERT INTO session_mirrors(session_id, generation, capture_ordinal, published_at, build_dir, manifest_json) VALUES (?1, 1, 1, '2026-12-27T00:00:30Z', 'build', '{}')", test.id); err != nil {
				t.Fatal(err)
			}
		}
		state, detail, marked, err := markSessionWorkspaceMissingWith(connection, test.id, word, "2026-12-27T00:01:00Z", &observed)
		if err != nil || !marked || state != test.state || detail != test.detail {
			t.Fatalf("%s: mark = (%v, %q, %v, %v), want (%v, %q)", test.id, state, detail, marked, err, test.state, test.detail)
		}
		var storedState, storedError string
		if err := connection.QueryRow("SELECT state, last_error FROM sessions WHERE session_id=?1", test.id).Scan(&storedState, &storedError); err != nil {
			t.Fatal(err)
		}
		if storedState != test.state.AsStr() || storedError != test.detail {
			t.Fatalf("%s: stored (%s, %q), want (%s, %q)", test.id, storedState, storedError, test.state.AsStr(), test.detail)
		}
		dtOK(t, connection.Close())
	}
}

// Hard-won: b91beebe: a stale checkpoint write erased newer mounts and container settings
func TestCheckpointedSavePreservesContainerSettingsAndMounts(t *testing.T) {
	database := dtDatabase(t, "hel.sqlite3")
	stale := session("session-1", "project-1")
	stale.AdditionalMounts = nil
	dtOK(t, SaveSessionTo(database, &stale))

	attached := core.AdditionalMount{Source: "/host/models", Destination: "/mnt/models", Access: core.MountAccessRo}
	dtMust(setSessionContainerSettingsTo(
		database,
		"session-1",
		&ValidatedContainerSettings{
			Change:   core.ContainerSettingsChange{ResourceAllocation: dtContainerAllocation(6, 12<<30), Mounts: []core.AdditionalMount{attached}},
			Baseline: ContainerSettingsBaselineOf(&stale),
		},
		"2026-08-15T00:00:00Z",
	))

	verified := core.CheckpointMetadata{
		ArchivePath:   fixtureArchive("verified"),
		Sha256:        strings.Repeat("c", 64),
		CreatedAt:     "2026-08-15T00:02:00Z",
		EventFrontier: 21,
	}
	stale.State = core.SessionStateRunning
	stale.UpdatedAt = "2026-08-15T00:02:00Z"
	stale.NativeSessionID = dtPtr("native-checkpointed")
	stale.Checkpoint = dtPtr(verified)
	dtOK(t, saveCheckpointedSessionTo(database, &stale))

	loaded := dtMust(LoadStateFrom(database))
	session := dtSessionOf(loaded, "session-1")
	dtEqual(t, session.Checkpoint, &verified)
	dtEqual(t, session.NativeSessionID, dtPtr("native-checkpointed"))
	dtEqual(t, session.AdditionalMounts, []core.AdditionalMount{attached})
	dtEqual(t, session.ResourceAllocation, dtContainerAllocation(6, 12<<30))
}

func TestLifecycleSaveFailsForUnknownSession(t *testing.T) {
	database := dtDatabase(t, "hel.sqlite3")
	missing := session("session-1", "project-1")

	for _, err := range []error{
		dtErr(t, saveLifecycleSessionTo(database, &missing)),
		dtErr(t, saveCheckpointedSessionTo(database, &missing)),
	} {
		dtTrue(t, strings.Contains(err.Error(), "unknown session session-1"), err)
	}

	dtTrue(t, dtMust(LoadStateFrom(database)).Sessions.IsEmpty())
}

func TestDestroyingSessionRoundTripIsDurable(t *testing.T) {
	database := dtDatabase(t, "hel.sqlite3")
	record := session("session-1", "project-1")
	record.State = core.SessionStateDestroying

	dtOK(t, SaveSessionTo(database, &record))

	dtEqual(t, dtSessionOf(dtMust(LoadStateFrom(database)), "session-1"), record)
}

func TestInterruptedCheckpointRecoveryIsFieldScopedAndOneShot(t *testing.T) {
	database := dtDatabase(t, "hel.sqlite3")
	checkpointing := session("session-1", "project-1")
	checkpointing.State = core.SessionStateCheckpointing
	checkpointing.LastError = dtPtr("preserve this diagnostic")
	closing := session("session-2", "project-2")
	closing.State = core.SessionStateClosing
	dtOK(t, SaveSessionTo(database, &checkpointing))
	dtOK(t, SaveSessionTo(database, &closing))

	dtEqual(t, dtMust(recoverInterruptedCheckpointingSessionsTo(database, "2026-08-14T12:00:00Z")), 1)

	recovered := dtMust(LoadStateFrom(database))
	session := dtSessionOf(recovered, "session-1")
	dtEqual(t, session.State, core.SessionStateRunning)
	dtEqual(t, session.UpdatedAt, "2026-08-14T12:00:00Z")
	dtEqual(t, session.LastError, dtPtr("preserve this diagnostic"))
	dtEqual(t, session.Target, checkpointing.Target)
	dtEqual(t, session.Checkpoint, checkpointing.Checkpoint)
	dtTrue(t, session.LastCheckpointError != nil && strings.Contains(*session.LastCheckpointError, "controller restart"))
	dtEqual(t, dtSessionOf(recovered, "session-2"), closing)
	dtEqual(t, dtMust(recoverInterruptedCheckpointingSessionsTo(database, "2026-08-14T12:01:00Z")), 0)
}

func TestDisplayUpdatesCannotRestoreAStaleCheckpoint(t *testing.T) {
	database := dtDatabase(t, "hel.sqlite3")
	stale := session("session-1", "project-1")
	stale.State = core.SessionStateError
	stale.LastError = dtPtr("worker bootstrap failed: upload failed")
	dtOK(t, SaveSessionTo(database, &stale))
	recovered := core.CheckpointMetadata{
		ArchivePath:   fixtureArchive("recovered"),
		Sha256:        strings.Repeat("b", 64),
		CreatedAt:     "2026-08-14T12:00:00Z",
		EventFrontier: 42,
	}
	saved := stale
	saved.NativeSessionID = dtPtr("native-recovered")
	saved.Checkpoint = dtPtr(recovered)
	dtOK(t, saveCheckpointedSessionTo(database, &saved))

	dtOK(t, setSessionTitleOverrideTo(database, "session-1", "Renamed safely", "2026-08-14T12:01:00Z"))
	dtOK(t, setSessionACPTitleTo(database, "session-1", dtPtr("Harness title")))

	loaded := dtMust(LoadStateFrom(database))
	session := dtSessionOf(loaded, "session-1")
	dtEqual(t, session.Checkpoint, &recovered)
	dtEqual(t, session.NativeSessionID, dtPtr("native-recovered"))
	dtEqual(t, session.SessionTitleOverride, dtPtr("Renamed safely"))
	dtEqual(t, session.ACPSessionTitle, dtPtr("Harness title"))
	dtEqual(t, session.State, core.SessionStateError)
	dtEqual(t, session.LastError, dtPtr("worker bootstrap failed: upload failed"))

	dtOK(t, setSessionACPTitleTo(database, "session-1", nil))
	dtTrue(t, dtSessionOf(dtMust(LoadStateFrom(database)), "session-1").ACPSessionTitle == nil)
}

func TestARelayTitleCommitsAndRollsBackWithItsProjectionPage(t *testing.T) {
	path := dtDatabase(t, "relay-title-page.sqlite3")
	record := session("session-1", "project")
	dtOK(t, SaveSessionTo(path, &record))
	empty := core.MaterializedSessionEmpty("session-1")
	dtOK(t, SaveMaterializedSessionTo(path, &empty))

	_, rejected := applyProjectionPageTest(path, "session-1", func(page *ProjectionPage) (struct{}, error) {
		if err := page.SetResolvedTitle(dtPtr("Rejected title")); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, errors.New("fail after changing the title")
	})
	dtTrue(t, rejected != nil)
	dtEqual(t, dtSessionOf(dtMust(LoadStateFrom(path)), "session-1").ACPSessionTitle, record.ACPSessionTitle)

	dtMust(applyProjectionPageTest(path, "session-1", func(page *ProjectionPage) (struct{}, error) {
		if _, err := page.Apply(1, core.RelayEventGenesisDigest, EventDigest(1), &core.MaterializedSessionMutation{}); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, page.SetResolvedTitle(dtPtr("Committed title"))
	}))
	stored := dtMust(LoadStateFrom(path))
	dtEqual(t, dtSessionOf(stored, "session-1").ACPSessionTitle, dtPtr("Committed title"))
	dtEqual(t, dtMust(LoadMaterializedSessionFrom(path, "session-1")).AppliedEventOrdinal, uint64(1))
}

func TestADelayedRelayTitleCannotReplaceTheTitleOfANewerProjection(t *testing.T) {
	path := dtDatabase(t, "relay-title.sqlite3")
	record := session("session-1", "project")
	dtOK(t, SaveSessionTo(path, &record))
	previousDigest := strings.Repeat("a", 64)
	currentDigest := strings.Repeat("b", 64)
	materialized := core.MaterializedSessionEmpty("session-1")
	materialized.AppliedEventOrdinal = 2
	materialized.AppliedEventDigest = currentDigest
	dtOK(t, SaveMaterializedSessionTo(path, &materialized))

	connection := dtOpen(t, path)
	dtOK(t, setSessionACPTitleAtProjectionTest(connection, "session-1", 2, currentDigest, dtPtr("New title")))
	dtOK(t, setSessionACPTitleAtProjectionTest(connection, "session-1", 1, previousDigest, dtPtr("Old title")))
	dtOK(t, setSessionACPTitleAtProjectionTest(connection, "session-1", 2, previousDigest, nil))
	stored := dtMust(LoadStateFrom(path))
	dtEqual(t, dtSessionOf(stored, "session-1").ACPSessionTitle, dtPtr("New title"))
}

func TestHarnessTitleWriteCapsLargeTitlesInStorage(t *testing.T) {
	path := dtDatabase(t, "title-write.sqlite3")
	record := session("session-1", "project")
	dtOK(t, SaveSessionTo(path, &record))
	dtOK(t, setSessionACPTitleTo(path, "session-1", dtPtr(strings.Repeat("word ", 20_000))))
	stored := dtQuery[string](t, dtRaw(t, path), "SELECT acp_session_title FROM sessions WHERE session_id='session-1'")
	dtEqual(t, stored, strings.Repeat("word ", 50)+"word…")
	dtEqual(t, dtSessionOf(dtMust(LoadStateFrom(path)), "session-1").ACPSessionTitle, &stored)
}

func TestLifecycleWritePreservesIndependentlyOwnedSessionFields(t *testing.T) {
	database := dtDatabase(t, "hel.sqlite3")
	stale := session("session-1", "project-1")
	stale.NativeSessionID = dtPtr("native-old")
	stale.ACPSessionTitle = dtPtr("Old harness title")
	stale.SessionTitleOverride = dtPtr("Old user title")
	stale.Checkpoint = &core.CheckpointMetadata{
		ArchivePath:   fixtureArchive("old"),
		Sha256:        strings.Repeat("a", 64),
		CreatedAt:     "2026-08-14T11:00:00Z",
		EventFrontier: 10,
	}
	dtOK(t, SaveSessionTo(database, &stale))
	recovered := core.CheckpointMetadata{
		ArchivePath:   fixtureArchive("recovered"),
		Sha256:        strings.Repeat("b", 64),
		CreatedAt:     "2026-08-14T12:00:00Z",
		EventFrontier: 42,
	}
	saved := stale
	saved.NativeSessionID = dtPtr("native-recovered")
	saved.Checkpoint = dtPtr(recovered)
	dtOK(t, saveCheckpointedSessionTo(database, &saved))
	dtOK(t, setSessionTitleOverrideTo(database, "session-1", "Current user title", "2026-08-14T12:01:00Z"))
	dtOK(t, setSessionACPTitleTo(database, "session-1", dtPtr("Current harness title")))

	stale.State = core.SessionStateDestroying
	dtOK(t, saveLifecycleSessionTo(database, &stale))

	loaded := dtMust(LoadStateFrom(database))
	session := dtSessionOf(loaded, "session-1")
	dtEqual(t, session.State, core.SessionStateDestroying)
	dtEqual(t, session.NativeSessionID, dtPtr("native-recovered"))
	dtEqual(t, session.Checkpoint, &recovered)
	dtEqual(t, session.SessionTitleOverride, dtPtr("Current user title"))
	dtEqual(t, session.ACPSessionTitle, dtPtr("Current harness title"))
}

// Archiving is a display choice with its own writer: it must not disturb
// the lifecycle state, checkpoint, or titles other writers own.
func TestTheArchivedFlagRoundTripsWithoutTouchingOtherSessionFields(t *testing.T) {
	database := dtDatabase(t, "hel.sqlite3")
	record := session("session-1", "project-1")
	dtOK(t, SaveSessionTo(database, &record))
	dtTrue(t, !dtSessionOf(dtMust(LoadStateFrom(database)), "session-1").Archived)

	dtOK(t, setSessionArchivedTo(database, "session-1", true))
	reloaded := dtSessionOf(dtMust(LoadStateFrom(database)), "session-1")
	dtTrue(t, reloaded.Archived)
	record.Archived = true
	dtEqual(t, reloaded.State, record.State)
	dtEqual(t, reloaded.Checkpoint, record.Checkpoint)
	dtEqual(t, reloaded.ACPSessionTitle, record.ACPSessionTitle)

	dtOK(t, setSessionArchivedTo(database, "session-1", false))
	dtTrue(t, !dtSessionOf(dtMust(LoadStateFrom(database)), "session-1").Archived)
	dtTrue(t, setSessionArchivedTo(database, "missing", true) != nil)
}

// Ignoring notifications is a display choice with its own writer: it must not
// disturb the lifecycle state, checkpoint, or titles other writers own.
func TestTheNotificationsIgnoredFlagRoundTripsWithoutTouchingOtherSessionFields(t *testing.T) {
	database := dtDatabase(t, "hel.sqlite3")
	record := session("session-1", "project-1")
	dtOK(t, SaveSessionTo(database, &record))
	dtTrue(t, !dtSessionOf(dtMust(LoadStateFrom(database)), "session-1").NotificationsIgnored)

	dtOK(t, setSessionNotificationsIgnoredTo(database, "session-1", core.NotificationIgnoreChange{Ignored: true}))
	reloaded := dtSessionOf(dtMust(LoadStateFrom(database)), "session-1")
	dtTrue(t, reloaded.NotificationsIgnored)
	record.NotificationsIgnored = true
	dtEqual(t, reloaded.State, record.State)
	dtEqual(t, reloaded.Checkpoint, record.Checkpoint)
	dtEqual(t, reloaded.ACPSessionTitle, record.ACPSessionTitle)

	dtOK(t, setSessionNotificationsIgnoredTo(database, "session-1", core.NotificationIgnoreChange{Ignored: false}))
	dtTrue(t, !dtSessionOf(dtMust(LoadStateFrom(database)), "session-1").NotificationsIgnored)
	dtTrue(t, setSessionNotificationsIgnoredTo(database, "missing", core.NotificationIgnoreChange{Ignored: true}) != nil)
}

// Hel never writes a harness home, so the hidden set for native sessions
// is Hel's own state and is keyed per harness.
func TestTheNativeHiddenSetIsKeyedByHarnessAndIsIdempotent(t *testing.T) {
	database := dtDatabase(t, "hel.sqlite3")
	dtEqual(t, len(dtMust(hiddenNativeSessionsFrom(database))), 0)

	dtOK(t, setNativeSessionHiddenTo(database, core.HarnessKindCodex, "native-1", true))
	dtOK(t, setNativeSessionHiddenTo(database, core.HarnessKindCodex, "native-1", true))
	dtOK(t, setNativeSessionHiddenTo(database, core.HarnessKindClaude, "native-1", true))
	dtEqual(t, dtMust(hiddenNativeSessionsFrom(database)), map[HiddenNativeSession]struct{}{
		{Harness: core.HarnessKindClaude, NativeSessionID: "native-1"}: {},
		{Harness: core.HarnessKindCodex, NativeSessionID: "native-1"}:  {},
	})

	dtOK(t, setNativeSessionHiddenTo(database, core.HarnessKindCodex, "native-1", false))
	dtEqual(t, dtMust(hiddenNativeSessionsFrom(database)), map[HiddenNativeSession]struct{}{
		{Harness: core.HarnessKindClaude, NativeSessionID: "native-1"}: {},
	})
	// Revealing something that was never hidden is not an error.
	dtOK(t, setNativeSessionHiddenTo(database, core.HarnessKindGrok, "native-9", false))
	dtTrue(t, setNativeSessionHiddenTo(database, core.HarnessKindGrok, "  ", true) != nil)
}

func TestAFreshDatabaseAcceptsASessionForEveryHarnessKind(t *testing.T) {
	connection := dtOpen(t, dtDatabase(t, "hel.sqlite3"))

	for index, kind := range core.HarnessKindAll {
		sessionID := fmt.Sprintf("session-%d", index)
		dtExec(t, connection, `INSERT INTO session_contexts(session_id, bundle_id, created_at)
                 VALUES (?1, 'project-1', 'now')`, sessionID)
		if _, err := connection.Exec(`INSERT INTO sessions(
                         session_id, title, harness_kind, last_profile, target_template_id,
                         state, updated_at
                     ) VALUES (?1, ?2, ?3, 'profile-1', 'podman', 'running', 'now')`,
			sessionID, fmt.Sprintf("%v session", kind), kind.ID()); err != nil {
			t.Fatalf("the sessions harness_kind CHECK must admit %v (%q): %v", kind, kind.ID(), err)
		}
	}

	dtEqual(t, dtQuery[int64](t, connection, "SELECT count(*) FROM sessions"), int64(len(core.HarnessKindAll)))
}

// The ZCode and DeepSeek (`deepseek`) harnesses are gone but their rows
// remain readable, so a store that still holds one must list every other
// session instead of failing outright.
func TestASessionForARemovedHarnessIsSkippedWithoutHidingTheOthers(t *testing.T) {
	database := dtDatabase(t, "mj.sqlite3")
	for _, id := range []string{"supported", "legacy-zcode", "legacy-deepseek"} {
		record := session(id, "project")
		dtOK(t, SaveSessionTo(database, &record))
	}
	connection := dtOpen(t, database)
	for _, entry := range [][2]string{{"legacy-zcode", "zcode"}, {"legacy-deepseek", "deepseek"}} {
		if _, err := connection.Exec("UPDATE sessions SET harness_kind=?2 WHERE session_id=?1", entry[0], entry[1]); err != nil {
			t.Fatalf("the CHECK constraint still tolerates the stored value: %v", err)
		}
		dtExec(t, connection, "INSERT INTO hidden_native_sessions VALUES (?1,?2,'now')", entry[1], "native-"+entry[1])
	}
	dtOK(t, connection.Close())

	state, err := LoadStateFrom(database)
	if err != nil {
		t.Fatalf("the listing must not fail: %v", err)
	}
	dtTrue(t, state.Sessions.ContainsKey("supported"))
	for _, legacy := range []string{"legacy-zcode", "legacy-deepseek"} {
		dtTrue(t, !state.Sessions.ContainsKey(legacy),
			"a session whose harness was removed cannot be resumed, so it is not listed")
	}
	hidden, err := hiddenNativeSessionsFrom(database)
	if err != nil {
		t.Fatalf("hidden sessions must not fail: %v", err)
	}
	dtEqual(t, len(hidden), 0)
}

// Hard-won: c2617cceee: removed harness records blocked workspace removal but could never be suspended.
func TestWorkspaceRemovalIgnoresRemovedHarnessesAndPreservesTheirHistory(t *testing.T) {
	for _, discardDrafts := range []bool{false, true} {
		database := dtDatabase(t, "mj.sqlite3")
		workspace := dtMust(CreateWorkspaceAt(database, "BB26"))
		for _, entry := range [][2]string{
			{"supported", "codex"},
			{"legacy-zcode", "zcode"},
			{"legacy-deepseek", "deepseek"},
		} {
			record := session(entry[0], "project")
			record.WorkspaceID = workspace.ID
			record.State = core.SessionStateRunning
			dtOK(t, SaveSessionTo(database, &record))
			connection := dtOpen(t, database)
			dtExec(t, connection, "UPDATE sessions SET harness_kind=?2 WHERE session_id=?1", entry[0], entry[1])
			dtOK(t, connection.Close())
		}
		materialized := MaterializedSession("legacy-zcode")
		dtOK(t, SaveMaterializedSessionTo(database, &materialized))
		dtEqual(t, dtMust(LoadStateFrom(database)).Sessions.Len(), 1)
		dtEqual(t, dtMust(ListWorkspacesFrom(database))[0].SessionCount, uint64(1))
		remove := func(workspaceID string) error {
			if discardDrafts {
				return CloseWorkspaceAt(database, workspaceID)
			}
			return DeleteWorkspaceAt(database, workspaceID)
		}
		dtTrue(t, remove(workspace.ID) != nil)
		supported := dtSessionOf(dtMust(LoadStateFrom(database)), "supported")
		supported.State = core.SessionStateStopped
		dtOK(t, SaveSessionTo(database, &supported))
		dtEqual(t, dtMust(ListWorkspacesFrom(database))[0].SessionCount, uint64(0))
		dtOK(t, remove(workspace.ID))
		dtEqual(t, len(dtMust(ListWorkspacesFrom(database))), 0)
		connection := dtOpenReader(t, database)
		dtEqual(t, dtQuery[int64](t, connection,
			"SELECT count(*) FROM sessions WHERE session_id IN ('legacy-zcode', 'legacy-deepseek') AND state='running'"),
			int64(2), "removing the workspace must retain the original legacy records")
		dtEqual(t, dtMust(LoadMaterializedSessionFrom(database, "legacy-zcode")), &materialized)
	}
}

func TestQueueEntryKindsRoundTripAndDefaultToPrompt(t *testing.T) {
	database := dtDatabase(t, "hel.sqlite3")
	record := session("session-1", "project-1")
	dtOK(t, SaveSessionTo(database, &record))
	materialized := MaterializedSession("session-1")
	materialized.QueuedPrompts = append(materialized.QueuedPrompts, core.MaterializedQueuedPrompt{
		CommandID:  "config-1",
		Kind:       core.QueuedCommandKindSetConfig{Key: "model", Value: "sonnet"},
		Content:    []any{map[string]any{"type": "text", "text": "/model sonnet"}},
		QueuedAtMs: 1_600,
	})
	dtOK(t, SaveMaterializedSessionTo(database, &materialized))

	loaded := dtMust(LoadMaterializedSessionFrom(database, "session-1"))
	dtEqual(t, loaded.QueuedPrompts, materialized.QueuedPrompts)
	dtEqual(t, dtMust(loadMaterializedQueuedPromptsFrom(database))["session-1"], materialized.QueuedPrompts)

	// Rows written before queue entries carried a kind load as prompts.
	connection := dtOpen(t, database)
	dtExec(t, connection, `INSERT INTO materialized_queued_prompts(
                     session_id, ordinal, command_id, content_json, queued_at_ms
                 ) VALUES ('session-1', 9, 'legacy-1', ?1, 1700)`,
		`[{"text":"older","type":"text"}]`)
	dtOK(t, connection.Close())

	loaded = dtMust(LoadMaterializedSessionFrom(database, "session-1"))
	last := loaded.QueuedPrompts[len(loaded.QueuedPrompts)-1]
	dtEqual(t, last.CommandID, "legacy-1")
	dtEqual(t, last.Kind, core.QueuedCommandKind(core.QueuedCommandKindPrompt{}))
}

// The store writes back a saved directory the launch checks refuse: whether a
// target accepts it is the controller's decision, not the store's (#3081).
func TestContainerSettingsStoreLegacyDirectory(t *testing.T) {
	database := dtDatabase(t, "hel.sqlite3")
	record := session("session-1", "project-1")
	record.AdditionalMounts = []core.AdditionalMount{{Source: "/host/a,b", Destination: "/mnt/a", Access: core.MountAccessRo}}
	dtOK(t, SaveSessionTo(database, &record))
	dtMust(setSessionContainerSettingsTo(database, record.ID, &ValidatedContainerSettings{
		Change:   core.ContainerSettingsChange{ResourceAllocation: dtContainerAllocation(6, 12<<30), Mounts: record.AdditionalMounts},
		Baseline: ContainerSettingsBaselineOf(&record),
	}, "2026-08-13T00:00:00Z"))
	dtEqual(t, dtSessionOf(dtMust(LoadStateFrom(database)), record.ID).AdditionalMounts, record.AdditionalMounts)
}

func TestMissingTargetOnErrorOnlyRecordsPlacementLoss(t *testing.T) {
	database := dtDatabase(t, "hel.sqlite3")
	conn := dtOpen(t, database)
	read := func(id string) core.SessionRecord { return dtSessionOf(dtMust(LoadStateFrom(database)), id) }
	events := func() int { return dtQuery[int](t, conn, "SELECT count(*) FROM api_events") }
	for _, id := range []string{"parent", "without-copy", "child", "running", "moving", "no-target"} {
		s := session(id, "project")
		s.State = core.SessionStateError
		s.LastError = dtPtr("original error")
		switch id {
		case "without-copy":
			s.Checkpoint = nil
			s.LastError = nil
		case "running":
			s.State = core.SessionStateRunning
		case "no-target":
			s.Target = nil
		}
		if id == "child" {
			relation := testSubagent("parent", id)
			dtOK(t, registerTestSubagent(database, &s, &relation))
		} else {
			dtOK(t, SaveSessionTo(database, &s))
		}
		if id == "moving" {
			op := moveTestOperation(&s)
			moveTestSave(t, conn, &op)
		}
		eligible := id == "parent" || id == "without-copy" || id == "child"
		if eligible {
			saved := read(id)
			dtOK(t, dismissRecordedFailureWith(conn, id, *core.FailureIdentityOf(&saved)))
		}
		before := read(id)
		count := events()
		mark := func(observed, updated string, want bool) {
			t.Helper()
			_, changed, err := markErrorTargetMissingWith(conn, id, updated, observed)
			dtOK(t, err)
			dtEqual(t, changed, want)
		}
		mark("stale", "later", false)
		dtEqual(t, read(id), before)
		mark(before.UpdatedAt, "later", eligible)
		if eligible {
			dtTrue(t, before.DismissedFailure != nil)
			before.PlacementLoss = core.SessionFailureTargetMissing
			before.UpdatedAt = "later"
			after := read(id)
			dtTrue(t, !after.HasLiveCheckout(&core.Config{}))
			mark("later", "latest", false)
		}
		dtEqual(t, read(id), before)
		dtEqual(t, events(), count)
	}
}

// A save forgets only what the editor removed: a source remembered after the
// editor read the history survives it (#3285).
func TestContainerSettingsMergeCurrentHistory(t *testing.T) {
	for _, tc := range []struct {
		name            string
		forgotten, want []string
	}{
		{"forget", []string{"/a"}, []string{"/c", "/b"}},
		{"resize", nil, []string{"/c", "/a", "/b"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			database := dtDatabase(t, "hel.sqlite3")
			record := session("session-1", "project-1")
			dtOK(t, SaveSessionTo(database, &record))
			host := "local"
			dtOK(t, rememberSources(database, host, []string{"/a", "/b"}))
			settings := ValidatedContainerSettings{Baseline: ContainerSettingsBaselineOf(&record), MountHistoryHost: &host, Change: core.ContainerSettingsChange{ResourceAllocation: dtContainerAllocation(6, 12<<30), ForgottenMountSources: tc.forgotten}}
			dtOK(t, rememberSources(database, host, []string{"/c"}))
			dtMust(setSessionContainerSettingsTo(database, record.ID, &settings, "2026-08-13T00:00:00Z"))
			state := dtMust(LoadStateFrom(database))
			dtEqual(t, *state.MountHistory.Index(host), tc.want)
		})
	}
}
