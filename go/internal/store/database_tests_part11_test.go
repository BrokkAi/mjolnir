// Port of mj-store/src/database/tests.rs, continued (target runtime,
// sub-agent reports, profile preferences, migrations and the rest).

package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/review"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

func TestTargetAccessSurvivesLifecycleUpdatesAndChangesWithTheTarget(t *testing.T) {
	database := dtDatabase(t, "target-runtime.sqlite3")
	record := session("runtime-session", "project")
	template := dtMust(core.UnmarshalTargetTemplateJSON([]byte(
		`{"kind":"ssh-podman","host":"original.test","user":"builder","identity_file":"/keys/id","extra_args":["-p","2222"],"image":"test"}`,
	)))
	runtime := core.TargetRuntimeSettingsFromTemplate(template)
	runtime.ToolCache = &core.ToolCachePlacement{
		Host:      "ssh:builder@original.test",
		Directory: "/fast/shared native caches",
		NxHome:    "/home/hel/.nx",
	}
	record.TargetRuntime = &runtime
	record.Target = core.TargetLocatorSshPodman{
		Host:             "original.test",
		ContainerID:      "original-container",
		WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{},
	}
	record.Project = &core.ProjectBundleSnapshot{
		Bundle: core.ProjectBundle{
			PrimaryRepo: "source",
			Repositories: []core.ProjectRepository{{
				ID:          "source",
				Github:      dtPtr("acme/source"),
				Destination: "source",
			}},
		},
		Identities: map[string]core.RepositoryIdentity{
			"source": core.RepositoryIdentityGithub{Owner: "acme", Repository: "source"},
		},
		NetworkSources: map[string]core.NetworkGitSource{},
	}
	projectJSON := string(dtJSON(t, record.Project))
	runtimeJSON := string(dtJSON(t, record.TargetRuntime))
	dtOK(t, SaveSessionTo(database, &record))
	var storedProject, storedRuntime string
	dtOK(t, dtOpenReader(t, database).QueryRow(
		"SELECT project_json, target_runtime_json FROM sessions WHERE session_id=?1", record.ID,
	).Scan(&storedProject, &storedRuntime))
	dtEqual(t, storedProject, projectJSON)
	dtEqual(t, storedRuntime, runtimeJSON)
	loaded := dtMust(LoadStateFrom(database))
	loadedRecord := loaded.Sessions.Index(record.ID)
	dtEqual(t, string(dtJSON(t, loadedRecord.Project)), projectJSON)
	dtEqual(t, string(dtJSON(t, loadedRecord.TargetRuntime)), runtimeJSON)
	interns := dtMust(sessionInternsFromState(&loaded))
	refreshed := dtMust(loadSessionInternedWith(dtOpenReader(t, database), record.ID, interns, configuredSessionsRoot()))
	dtTrue(t, refreshed != nil)
	dtTrue(t, loadedRecord.Project == refreshed.Project, "the project snapshot is shared, not copied")
	dtTrue(t, loadedRecord.TargetRuntime == refreshed.TargetRuntime, "the target runtime is shared, not copied")

	record.State = core.SessionStateError
	dtOK(t, saveLifecycleSessionTo(database, &record))
	// The database's failure trigger advances the generation on the state change.
	record.FailureGeneration++
	dtEqual(t, dtSessionOf(dtMust(LoadStateFrom(database)), record.ID), record)
	bare := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
	record.TargetRuntime = &bare
	record.Target = core.TargetLocatorLocalBare{WorkerRoot: core.LocalPathFixture(filepath.Join("/new", record.ID))}
	dtOK(t, saveLifecycleSessionTo(database, &record))
	dtEqual(t, dtSessionOf(dtMust(LoadStateFrom(database)), record.ID), record)
}

// A child's report is recorded once per turn and replaced by the next turn's,
// and it goes away with the child's relation.
func TestASubagentReportIsKeptOncePerTurnAndLeavesWithItsChild(t *testing.T) {
	path := dtDatabase(t, "state.sqlite3")
	_, child := subagentPair(t, path)
	handback := func(commandID, message string) *core.SubagentHandback {
		return &core.SubagentHandback{CommandID: commandID, Message: message, RecordedAtMs: 1}
	}
	dtEqual(t, dtMust(loadSubagentReportFrom(path, child.ID)), core.SubagentReport{})
	dtTrue(t, dtMust(recordSubagentHandbackTo(path, child.ID, handback("turn-1", "first"))))
	dtTrue(t, !dtMust(recordSubagentHandbackTo(path, child.ID, handback("turn-1", "again"))),
		"a second report for the same turn is refused")
	// Hard-won: 540e61a0d: a restart continuation could overwrite its turn's report.
	recovered := core.RestartContinuationID("turn-1")
	dtTrue(t, !dtMust(recordSubagentHandbackTo(path, child.ID, handback(recovered, "again"))),
		"a restart continuation is the same turn")
	dtTrue(t, dtMust(recordSubagentHandbackTo(path, child.ID, handback("turn-2", "next"))))
	dtEqual(t, dtMust(loadSubagentReportFrom(path, child.ID)).Handback, handback("turn-2", "next"))

	state := dtMust(LoadStateFrom(path))
	state.Subagents.Remove(child.ID)
	state.Sessions.Remove(child.ID)
	dtOK(t, deleteSessionFrom(path, child.ID))
	dtOK(t, SaveStateTo(path, &state))
	dtEqual(t, dtMust(loadSubagentReportFrom(path, child.ID)), core.SubagentReport{}, "the report leaves with its child")
}

// A parent's suspend lists the children it stopped on the parent, in the
// order it stopped them. A suspend that runs again after a restart updates a
// child already listed instead of listing it twice, a full state save from
// any controller copy leaves the list alone, and the list goes with the
// parent's record.
func TestAParentsStoppedSubAgentsAreListedOnceAndLeaveWithTheParent(t *testing.T) {
	path := dtDatabase(t, "state.sqlite3")
	parent, child := subagentPair(t, path)
	stopped := func(id string, handedBack bool) core.StoppedSubagent {
		return core.StoppedSubagent{
			ChildSessionID: id,
			Title:          fmt.Sprintf("title %s", id),
			Task:           dtPtr("say ready"),
			HandedBack:     handedBack,
		}
	}
	dtEqual(t, len(dtMust(loadStoppedSubagentsFrom(path, parent.ID))), 0)
	dtOK(t, recordStoppedSubagentsTo(path, parent.ID, []core.StoppedSubagent{stopped(child.ID, false), stopped("other-child", true)}))
	dtOK(t, recordStoppedSubagentsTo(path, parent.ID, []core.StoppedSubagent{stopped(child.ID, true)}))
	dtEqual(t, dtMust(loadStoppedSubagentsFrom(path, parent.ID)),
		[]core.StoppedSubagent{stopped(child.ID, true), stopped("other-child", true)})

	// The child's own record is gone; a full save of that state keeps the list.
	state := dtMust(LoadStateFrom(path))
	state.Subagents.Remove(child.ID)
	state.Sessions.Remove(child.ID)
	dtOK(t, deleteSessionFrom(path, child.ID))
	dtOK(t, SaveStateTo(path, &state))
	dtEqual(t, len(dtMust(loadStoppedSubagentsFrom(path, parent.ID))), 2)

	dtOK(t, deleteSessionFrom(path, parent.ID))
	dtEqual(t, len(dtMust(loadStoppedSubagentsFrom(path, parent.ID))), 0)
}

// Once the parent's relay has taken the note, only the children it named
// are forgotten: one listed after the note was built waits for the next.
func TestDeliveringTheNoteClearsOnlyTheSubAgentsItNamed(t *testing.T) {
	path := dtDatabase(t, "state.sqlite3")
	parent, _ := subagentPair(t, path)
	stopped := func(id string) core.StoppedSubagent {
		return core.StoppedSubagent{ChildSessionID: id, Title: id}
	}
	dtOK(t, recordStoppedSubagentsTo(path, parent.ID, []core.StoppedSubagent{stopped("a"), stopped("b")}))
	dtOK(t, clearStoppedSubagentsFrom(path, parent.ID, []string{"a"}))
	dtEqual(t, dtMust(loadStoppedSubagentsFrom(path, parent.ID)), []core.StoppedSubagent{stopped("b")})
	dtOK(t, clearStoppedSubagentsFrom(path, parent.ID, []string{"b", "c"}))
	dtEqual(t, len(dtMust(loadStoppedSubagentsFrom(path, parent.ID))), 0)
}

// The ordinal of the parent's newest prompt is recorded only for a sub-agent
// child, and a late write for an older prompt never moves it back.
// Hard-won: a91cfd04: a parent reported a just-started child complete before its turn was stored
func TestASubagentPromptOrdinalIsKeptForChildrenAndOnlyMovesForward(t *testing.T) {
	path := dtDatabase(t, "state.sqlite3")
	parent, child := subagentPair(t, path)
	connection := dtMust(open(path))
	defer connection.Close()
	dtOK(t, recordSubagentPromptWith(connection, child.ID, 20))
	dtOK(t, recordSubagentPromptWith(connection, child.ID, 45))
	dtOK(t, recordSubagentPromptWith(connection, child.ID, 30))
	dtEqual(t, dtMust(loadSubagentReportFrom(path, child.ID)).AwaitedOrdinal, dtPtr(uint64(45)))
	dtOK(t, recordSubagentPromptWith(connection, parent.ID, 7))
	dtEqual(t, dtMust(loadSubagentReportFrom(path, parent.ID)), core.SubagentReport{},
		"a session that is not a child records nothing")
}

// Migration 53 rebuilds `sessions` so its state constraint admits a parked
// sub-agent. The rebuild keeps every row, column and trigger of the table,
// and raises the compatibility floor: an older build reads a session state it
// does not know as a broken store, so it must refuse this one.
func TestTheParkedStateMigrationKeepsEverySessionAndRefusesOlderBuilds(t *testing.T) {
	// Other tests install subscribers that make tracing cache "no interest"
	// in the migration event, so the log is checked alone, in a child with a
	// global subscriber (the same shape as the worker-source pinning test).
	const child = "MJ_PARKED_MIGRATION_LOG_TEST_CHILD"
	if _, ok := os.LookupEnv(child); !ok {
		root := t.TempDir()
		targets.NewIsolatedTest(targets.TestName(
			"mj_store::database::tests",
			"TestTheParkedStateMigrationKeepsEverySessionAndRefusesOlderBuilds",
		)).
			Env(child, "1").
			IsolatedStore(root).
			Run(t)
		return
	}
	database := dtDatabase(t, "parked-migration.sqlite3")
	old := session("old-session", "project-1")
	old.LaunchBranch = dtPtr("main")
	dtOK(t, SaveSessionTo(database, &old))

	// Put the store back at revision 52, whose constraint has no `parked`.
	raw := dtMust(OpenConnection(database))
	restoreGithubV84Schema(t, raw)
	restorePre101SubagentPreference(t, raw)
	restoreReviewStateSchema(t, raw, 52)
	restoreGithubV166Schema(t, raw)
	restorePre153TranscriptLayout(t, raw)
	restorePre185MaterializedSessions(t, raw)
	dtExec(t, raw, `PRAGMA writable_schema = ON;
         UPDATE sqlite_schema
            SET sql = replace(replace(sql, '''startup-cleanup'',', ''), '''stopped'',''parked'',''lost'',', '''stopped'',''lost'',')
          WHERE type = 'table' AND name = 'sessions';
         PRAGMA writable_schema = OFF;
         DELETE FROM schema_migrations WHERE version >= 53;
         UPDATE schema_compatibility SET minimum_compatible_version = 49;
         DROP TABLE IF EXISTS operator_away_requests; DROP TABLE IF EXISTS operator_away_workers; DROP TABLE IF EXISTS operator_away; DROP TABLE IF EXISTS subagent_accounting; DROP TABLE IF EXISTS session_turn_selections; ALTER TABLE subagent_sessions DROP COLUMN notification_epoch; ALTER TABLE session_restart_intents DROP COLUMN automatic; ALTER TABLE mailbox_outbox DROP COLUMN failure; PRAGMA writable_schema=ON; UPDATE sqlite_schema SET sql=replace(sql, '''startup-cleanup'',', '') WHERE type='table' AND name='sessions'; PRAGMA writable_schema=RESET; PRAGMA user_version = 52;`)
	dtOK(t, raw.Close())
	raw = dtMust(OpenConnection(database))
	_, err := raw.Exec("UPDATE sessions SET state = 'parked'")
	dtTrue(t, err != nil, "the rolled-back store refuses the new state")
	dtOK(t, raw.Close())
	forgetVerifiedSchema(database)

	log := core.NewCapturedLog()
	slog.SetDefault(slog.New(log))
	connection := dtOpen(t, database)
	var logged []string
	for _, event := range log.AtOrAbove(slog.LevelInfo) {
		if strings.Contains(event, "database migrations applied") {
			logged = append(logged, event)
		}
	}
	dtEqual(t, len(logged), 1, logged)
	dtTrue(t, strings.Contains(logged[0], "database migrations applied") &&
		strings.Contains(logged[0], "from_revision=52") &&
		strings.Contains(logged[0], fmt.Sprintf("to_revision=%d", schemaVersion)), logged)
	state := dtMust(readSchemaState(connection))
	dtEqual(t, state.revision, schemaVersion)
	floor := dtQuery[int64](t, connection, "SELECT minimum_compatible_version FROM schema_compatibility")
	dtTrue(t, floor >= 53, "builds predating parked sessions are refused")
	triggers := dtQuery[int64](t, connection,
		"SELECT count(*) FROM sqlite_schema WHERE type = 'trigger' AND name IN ('api_session_error_updated','api_session_error_inserted')")
	dtEqual(t, triggers, int64(0), "generic error triggers are retired by migration 57")
	dtTrue(t, !dtHasRow(t, connection, "PRAGMA foreign_key_check"))
	dtOK(t, connection.Close())

	loaded := dtMust(LoadStateFrom(database))
	dtEqual(t, dtSessionOf(loaded, "old-session").LaunchBranch, dtPtr("main"))
	parked := dtSessionOf(loaded, "old-session")
	parked.State = core.SessionStateParked
	dtOK(t, saveLifecycleSessionTo(database, &parked))
	dtEqual(t, dtSessionOf(dtMust(LoadStateFrom(database)), "old-session").State, core.SessionStateParked)
}

func TestOracleChoiceSurvivesLegacyDisabledSessionAndRename(t *testing.T) {
	path := dtDatabase(t, "oracle-choice.sqlite3")
	record := session("advisor-parent", "project")
	record.Subagents = &core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir}
	record.OracleChoice = &core.SubagentChoice{Model: "advisor", Effort: dtPtr("high")}
	dtOK(t, saveNewSessionTo(path, &record, nil, true, false))
	connection := dtOpen(t, path)
	dtExec(t, connection, "UPDATE sessions SET oracle = 0 WHERE session_id = ?1", record.ID)
	dtExec(t, connection, "INSERT INTO oracle_preference(profile_id, enabled) VALUES(?1, 0)", record.LastProfile)
	dtOK(t, connection.Close())
	state := dtMust(LoadStateFrom(path))
	loaded := dtSessionOf(state, record.ID)
	dtEqual(t, loaded.OracleChoice, record.OracleChoice)
	choices := core.DefaultSubagentConfig()
	dtEqual(t, loaded.EffectiveOracle(&choices), []core.SubagentChoice{*record.OracleChoice})
	dtMust(renameProfileReferencesAt(path, record.LastProfile, "renamed"))
	dtEqual(t, dtSessionOf(dtMust(LoadStateFrom(path)), record.ID).OracleChoice, record.OracleChoice)
}

func dtMjolnirPolicy(orchestrators bool) core.SubagentPolicy {
	return core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir, Orchestrators: orchestrators}
}

func dtPolicy(mode core.SubagentPolicyMode) core.SubagentPolicy {
	return core.SubagentPolicy{Mode: mode}
}

// dtRememberedPolicy is state.last_subagent_policies.get(profile).
func dtRememberedPolicy(state core.StateState, profile string) *core.SubagentPolicy {
	policy, ok := state.LastSubagentPolicies[profile]
	if !ok {
		return nil
	}
	return &policy
}

func TestSchemaOrchestratorPolicySurvivesReopenAndProfileRename(t *testing.T) {
	path := dtDatabase(t, "orchestrators.sqlite3")
	record := session("parent", "project")
	record.Subagents = dtPtr(dtMjolnirPolicy(true))
	dtOK(t, saveNewSessionTo(path, &record, nil, true, false))
	state := dtMust(LoadStateFrom(path))
	dtTrue(t, dtSessionOf(state, record.ID).Subagents.OrchestratorsEnabled())
	dtTrue(t, dtRememberedPolicy(state, record.LastProfile).OrchestratorsEnabled())

	dtMust(renameProfileReferencesAt(path, record.LastProfile, "renamed"))
	renamed := dtMust(LoadStateFrom(path))
	dtTrue(t, dtRememberedPolicy(renamed, "renamed").OrchestratorsEnabled())
	dtTrue(t, dtRememberedPolicy(renamed, record.LastProfile) == nil)

	record = dtSessionOf(renamed, record.ID)
	record.Subagents = dtPtr(dtMjolnirPolicy(false))
	dtOK(t, saveNewSessionTo(path, &record, nil, true, false))
	disabled := dtMust(LoadStateFrom(path))
	dtTrue(t, !dtSessionOf(disabled, record.ID).Subagents.OrchestratorsEnabled())
	dtTrue(t, !dtRememberedPolicy(disabled, "renamed").OrchestratorsEnabled())
}

func TestAcceptedSessionPolicySurvivesReopenAndOnlyCreationChangesTheDefault(t *testing.T) {
	path := dtDatabase(t, "mj.sqlite3")
	native := dtPolicy(core.SubagentPolicyNative)
	none := dtPolicy(core.SubagentPolicyNone)
	connection := dtOpen(t, path)
	dtExec(t, connection, "INSERT INTO subagent_preference(profile_id, policy) VALUES('', ?1)", string(dtJSON(t, native)))
	dtOK(t, connection.Close())
	parent := session("fixed-parent", "project")
	fixed := core.SubagentPolicy{
		Mode:            core.SubagentPolicyMjolnir,
		Orchestrators:   false,
		Straightforward: &core.SubagentChoice{Model: "gpt-6-luna", Effort: dtPtr("max")},
	}
	parent.Subagents = dtPtr(fixed)
	dtOK(t, saveNewSessionTo(path, &parent, nil, true, true))
	state := dtMust(LoadStateFrom(path))
	dtEqual(t, dtRememberedPolicy(state, "codex"), &fixed)
	dtEqual(t, dtRememberedPolicy(state, ""), &native)
	dtEqual(t, state.LastSubagentPolicyFor("unseen-profile"), native)
	dtEqual(t, dtSessionOf(state, parent.ID).Subagents, &fixed)
	otherProfile := session("other-profile", "project")
	otherProfile.LastProfile = "codex-alt"
	otherProfile.Subagents = dtPtr(native)
	dtOK(t, saveNewSessionTo(path, &otherProfile, nil, true, true))
	state = dtMust(LoadStateFrom(path))
	dtEqual(t, dtRememberedPolicy(state, "codex"), &fixed)
	dtEqual(t, dtRememberedPolicy(state, "codex-alt"), &native)
	child := session("child", "project")
	child.Subagents = dtPtr(none)
	dtOK(t, SaveSessionTo(path, &child))
	parent.Title = "resumed parent"
	dtOK(t, SaveSessionTo(path, &parent))
	dtEqual(t, dtRememberedPolicy(dtMust(LoadStateFrom(path)), "codex"), &fixed)
	// An explicit unattended create keeps the accepted session policy but
	// cannot replace the interactive choice or host-size preselection.
	builder := &HostContainerSizeChoice{Host: "builder", Size: core.HostContainerSize{Cpus: 16, MemoryBytes: 64}}
	unattended := session("unattended", "project")
	unattended.Subagents = dtPtr(native)
	dtOK(t, saveNewSessionTo(path, &unattended, builder, false, false))
	state = dtMust(LoadStateFrom(path))
	dtEqual(t, dtRememberedPolicy(state, "codex"), &fixed)
	dtEqual(t, dtSessionOf(state, "unattended").Subagents, &native)
	dtTrue(t, !state.ContainerSizes.ContainsKey("builder"))
	// Interactive defaults and the container-size default are independent.
	// Checking the broader launch-choice flag does not opt into saving size.
	interactiveWithoutSize := session("interactive-without-size", "project")
	interactiveWithoutSize.HarnessKind = core.HarnessKindDsh
	interactiveWithoutSize.LastProfile = "dsh"
	interactiveWithoutSize.Subagents = dtPtr(native)
	dtOK(t, saveNewSessionTo(path, &interactiveWithoutSize, builder, true, false))
	dtEqual(t, dtRememberedPolicy(dtMust(LoadStateFrom(path)), "dsh"), &native)
	dtTrue(t, !dtMust(LoadStateFrom(path)).ContainerSizes.ContainsKey("builder"))
	interactiveWithSize := session("interactive-with-size", "project")
	interactiveWithSize.HarnessKind = core.HarnessKindDsh
	interactiveWithSize.LastProfile = "dsh"
	interactiveWithSize.Subagents = dtPtr(native)
	dtOK(t, saveNewSessionTo(path, &interactiveWithSize, builder, true, true))
	dtEqual(t, *dtMust(LoadStateFrom(path)).ContainerSizes.Index("builder"), core.HostContainerSize{Cpus: 16, MemoryBytes: 64})
	// Each profile remembers its own accepted policy, including DSH choices.
	dsh := session("dsh-none", "project")
	dsh.HarnessKind = core.HarnessKindDsh
	dsh.LastProfile = "dsh"
	dsh.Subagents = dtPtr(none)
	dtOK(t, saveNewSessionTo(path, &dsh, nil, true, true))
	dtEqual(t, dtRememberedPolicy(dtMust(LoadStateFrom(path)), "dsh"), &none)
	dtEqual(t, dtRememberedPolicy(dtMust(LoadStateFrom(path)), "codex"), &fixed)
	plain := dtMjolnirPolicy(false)
	dsh = session("dsh-mjolnir", "project")
	dsh.HarnessKind = core.HarnessKindDsh
	dsh.LastProfile = "dsh"
	dsh.Subagents = dtPtr(plain)
	dtOK(t, saveNewSessionTo(path, &dsh, nil, true, true))
	dtEqual(t, dtRememberedPolicy(dtMust(LoadStateFrom(path)), "dsh"), &plain)
	next := session("next", "project")
	next.Subagents = dtPtr(none)
	dtOK(t, saveNewSessionTo(path, &next, nil, true, true))
	dtEqual(t, dtRememberedPolicy(dtMust(LoadStateFrom(path)), "codex"), &none)
	dtEqual(t, dtSessionOf(dtMust(LoadStateFrom(path)), parent.ID).Subagents, &fixed)
	connection = dtOpen(t, path)
	for _, entry := range []struct {
		stored   string
		expected core.SubagentPolicy
	}{
		{`{"mode":"all_models"}`, dtMjolnirPolicy(false)},
		{`{"mode":"single_model","model":"old","effort":"high"}`, dtMjolnirPolicy(false)},
		{`{"mode":"single_model","model":"old","effort":"adaptive"}`, dtMjolnirPolicy(false)},
		{"true", dtMjolnirPolicy(false)},
		{"false", native},
	} {
		dtExec(t, connection, "UPDATE sessions SET subagents=?1 WHERE session_id=?2", entry.stored, parent.ID)
		dtExec(t, connection, "UPDATE subagent_preference SET policy=?1 WHERE profile_id='codex'", entry.stored)
		state := dtMust(LoadStateFrom(path))
		dtEqual(t, dtSessionOf(state, parent.ID).Subagents, &entry.expected)
		dtEqual(t, dtRememberedPolicy(state, "codex"), &entry.expected)
	}
}

func TestProfileRenameMovesRememberedChoiceAtomicallyAndIdempotently(t *testing.T) {
	path := dtDatabase(t, "rename-profile.sqlite3")
	old := session("old-profile-session", "project")
	old.LastProfile = "old-profile"
	old.Subagents = dtPtr(dtMjolnirPolicy(false))
	dtOK(t, saveNewSessionTo(path, &old, nil, true, true))
	destination := session("new-profile-session", "project")
	destination.LastProfile = "new-profile"
	destination.Subagents = dtPtr(dtPolicy(core.SubagentPolicyNone))
	dtOK(t, saveNewSessionTo(path, &destination, nil, true, true))

	dtEqual(t, dtMust(renameProfileReferencesAt(path, "old-profile", "new-profile")), 1)
	state := dtMust(LoadStateFrom(path))
	dtEqual(t, dtSessionOf(state, old.ID).LastProfile, "new-profile")
	dtEqual(t, dtRememberedPolicy(state, "new-profile"), old.Subagents)
	dtTrue(t, dtRememberedPolicy(state, "old-profile") == nil)
	dtEqual(t, dtMust(renameProfileReferencesAt(path, "old-profile", "new-profile")), 0)
	dtEqual(t, dtRememberedPolicy(dtMust(LoadStateFrom(path)), "new-profile"), old.Subagents)
	dtEqual(t, dtMust(renameProfileReferencesAt(path, "new-profile", "new-profile")), 0)
	dtEqual(t, dtRememberedPolicy(dtMust(LoadStateFrom(path)), "new-profile"), old.Subagents)
}

func TestCommittedProfilePreferencesTrackInsertOverwriteRenameRollbackAndDelete(t *testing.T) {
	const child = "MJ_COMMITTED_PROFILE_PREFERENCE_CHILD"
	if _, ok := os.LookupEnv(child); !ok {
		directory := t.TempDir()
		targets.NewIsolatedTest(targets.TestName(
			"mj_store::database::tests",
			"TestCommittedProfilePreferencesTrackInsertOverwriteRenameRollbackAndDelete",
		)).
			Env(child, "1").
			IsolatedStore(directory).
			Run(t)
		return
	}

	native := dtPolicy(core.SubagentPolicyNative)
	none := dtPolicy(core.SubagentPolicyNone)
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	committed := func() *CommittedState {
		state := dtMust(WriterCommittedState())
		if state == nil {
			panic("called unwrap on a None value")
		}
		return state
	}
	dtMust(submitDatabaseWrite("seed_legacy_profile_preference", func(connection *Connection) (struct{}, error) {
		_, err := connection.Exec("INSERT INTO subagent_preference(profile_id, policy) VALUES('', ?1)", string(dtJSON(t, native)))
		return struct{}{}, err
	}))
	dtEqual(t, dtRememberedPolicy(committed().State, ""), &native)

	first := session("profile-choice-one", "project")
	first.Subagents = dtPtr(none)
	dtOK(t, SaveNewSession(&first, nil, dtPtr("codex"), false))
	dtEqual(t, dtRememberedPolicy(committed().State, "codex"), &none)
	second := session("profile-choice-two", "project")
	second.Subagents = dtPtr(native)
	dtOK(t, SaveNewSession(&second, nil, dtPtr("codex"), false))
	dtEqual(t, dtRememberedPolicy(committed().State, "codex"), &native)
	dtEqual(t, dtRememberedPolicy(committed().State, ""), &native)

	// Another launch can resolve an inherited policy before the first explicit
	// launch commits. Its session keeps that policy and the saved value wins.
	inherited := session("profile-choice-inherited", "project")
	inherited.Subagents = dtPtr(none)
	saved, err := SaveNewSessionWithPreferences(&inherited, nil, NewSessionPreferences{
		RememberLaunchChoices: true,
		RememberContainerSize: false,
		SubagentPolicy:        SubagentPreferenceWriteIfAbsent,
		PreferenceKey:         dtPtr("codex"),
	})
	dtOK(t, err)
	dtTrue(t, !saved.SubagentPolicy)
	snapshot := committed().State
	dtEqual(t, snapshot.Sessions.GetShared(inherited.ID).Subagents, inherited.Subagents)
	dtEqual(t, dtRememberedPolicy(snapshot, "codex"), &native)

	dtMust(RenameProfileReferences("codex", "codex-renamed"))
	dtEqual(t, dtRememberedPolicy(committed().State, "codex-renamed"), &native)
	dtTrue(t, dtRememberedPolicy(committed().State, "codex") == nil)
	dtEqual(t, dtRememberedPolicy(committed().State, ""), &native)

	dtMust(submitDatabaseWrite("rollback_profile_preference", func(connection *Connection) (struct{}, error) {
		transaction, err := connection.Begin()
		if err != nil {
			return struct{}{}, err
		}
		_, err = transaction.Exec("UPDATE subagent_preference SET policy='true' WHERE profile_id='codex-renamed'")
		return struct{}{}, errors.Join(err, transaction.Rollback())
	}))
	dtEqual(t, dtRememberedPolicy(committed().State, "codex-renamed"), &native)

	dtMust(submitDatabaseWrite("delete_profile_preference", func(connection *Connection) (struct{}, error) {
		_, err := connection.Exec("DELETE FROM subagent_preference WHERE profile_id='codex-renamed'")
		return struct{}{}, err
	}))
	dtTrue(t, dtRememberedPolicy(committed().State, "codex-renamed") == nil)
	state := committed().State
	dtEqual(t, state.LastSubagentPolicyFor("codex-renamed"), native)
}

// A converted session's bundle may already be an alias of another project in
// the catalog. The context then holds the canonical project, and rebinding
// reports it so the resumed record can follow (resume publication rejects a
// record whose bundle differs from its context).
// Hard-won: cb051da9: canonical bundle aliases made imported session resume publication fail
func TestRebindingToAnAliasedBundleReportsTheCanonicalProject(t *testing.T) {
	database := dtDatabase(t, "hel.sqlite3")
	dtOK(t, recordPromptTo(database, "session-1", "project-1", 1, dtPtr("2026-08-12T00:00:00Z"), "fix parser"))
	dtEqual(t, dtMust(rebindSessionBundleTo(database, "session-1", "project-2")), "project-2",
		"a bundle the catalog does not alias is its own project")
	connection := dtOpen(t, database)
	dtExec(t, connection, `INSERT INTO project_catalog(bundle_id, project_key, snapshot_json, hidden)
             VALUES ('project-2', 'key-project-2', '{}', 0);
             INSERT INTO project_aliases(bundle_id, canonical_id, snapshot_json, config_pending)
             VALUES ('import-project-3', 'project-2', '{}', 0);`)
	dtOK(t, connection.Close())
	dtEqual(t, dtMust(rebindSessionBundleTo(database, "session-1", "import-project-3")), "project-2")
	context := dtQuery[string](t, dtOpen(t, database), "SELECT bundle_id FROM session_contexts WHERE session_id = 'session-1'")
	dtEqual(t, context, "project-2")
}

func TestObsoleteTurnReviewRowsAreRetiredBeforeRecovery(t *testing.T) {
	database := dtDatabase(t, "hel.sqlite3")
	for _, id := range []string{"turn", "forward", "push"} {
		record := session(id, "project-1")
		dtOK(t, SaveSessionTo(database, &record))
	}
	connection := dtMust(open(database))
	restorePre145ReviewColumns(t, connection)
	for _, row := range []struct {
		id      string
		group   string
		forward *string
	}{
		{"turn", `{"scope":"turn_delta","driver":{"obsolete":"shape"}}`, nil},
		{"forward", `{"scope":"pushable_commits"}`, dtPtr("obsolete handoff")},
		{"push", `{"scope":"pushable_commits"}`, nil},
	} {
		dtExec(t, connection,
			"INSERT INTO turn_review_state(session_id, baselines, reviewed_through_ordinal, active_group, pending_forward, pending_followup) VALUES (?1, '{}', 0, ?2, ?3, 1)",
			row.id, row.group, row.forward)
	}
	dropEnvironmentSchema(t, connection)
	restoreGithubV166Schema(t, connection)
	restorePre153TranscriptLayout(t, connection)
	restorePre185MaterializedSessions(t, connection)
	dtExec(t, connection, `ALTER TABLE sessions DROP COLUMN no_github_credentials;
             DELETE FROM schema_migrations WHERE version >= 115;
             UPDATE schema_compatibility SET minimum_compatible_version = 114;
             PRAGMA user_version = 114;`)
	dtOK(t, connection.Close())
	forgetVerifiedSchema(database)
	connection = dtOpen(t, database)
	type reviewRow struct {
		sessionID string
		group     bool
		forward   bool
		followup  bool
	}
	rows, err := connection.Query(`SELECT session_id,
                EXISTS(SELECT 1 FROM json_each(open_reviews) WHERE json_extract(value, '$.group') IS NOT NULL),
                pending_forward IS NOT NULL, pending_followup
         FROM turn_review_state ORDER BY session_id`)
	dtOK(t, err)
	var groups []reviewRow
	for rows.Next() {
		var row reviewRow
		dtOK(t, rows.Scan(&row.sessionID, &row.group, &row.forward, &row.followup))
		groups = append(groups, row)
	}
	dtOK(t, rows.Err())
	dtOK(t, rows.Close())
	dtEqual(t, groups, []reviewRow{
		{"forward", false, false, false},
		{"push", true, false, false},
		{"turn", false, false, false},
	})
	dtEqual(t, len(dtMust(turnReviewStateIn(database, "turn")).OpenReviews), 0)
}

// Hard-won: e13ed5c7c: page joins duplicated parked output across page boundaries
func TestHistoryPagesJoinParkedTerminalOutputWithoutChangingPageBoundaries(t *testing.T) {
	for _, outputFirst := range []bool{false, true} {
		path := dtDatabase(t, "history.sqlite3")
		full := MaterializedSession("joined-history")
		owner := *full.Transcript[2]
		record := core.TerminalOutputRecord{
			TerminalID: "parked",
			Output:     core.NewPackedText("authoritative terminal output"),
			ExitCode:   dtPtr(uint32(0)),
		}
		if tool, ok := owner.Body.(core.TranscriptBodyTool); ok {
			tool.TerminalRefs = append(slices.Clone(tool.TerminalRefs), record.TerminalID)
			older := record
			older.Output = core.NewPackedText("older streamed output")
			embedded := record
			embedded.TerminalID = "embedded-only"
			embedded.Output = core.NewPackedText("embedded terminal output")
			tool.TerminalOutputs = append(slices.Clone(tool.TerminalOutputs), older, embedded)
			owner.Body = tool
		}
		position := uint64(4)
		if outputFirst {
			position = 1
		}
		parked := &core.TranscriptItem{
			StableID:        "terminal:parked",
			Position:        position,
			CreatedAtMs:     1,
			LastChangedAtMs: 1,
			Body:            core.TranscriptBodyTerminalOutputOf(record),
		}
		if outputFirst {
			full.Transcript = []*core.TranscriptItem{parked, &owner}
		} else {
			full.Transcript = []*core.TranscriptItem{&owner, parked}
		}
		sessionRecord := session(full.SessionID, "project-1")
		dtOK(t, SaveSessionTo(path, &sessionRecord))
		dtOK(t, SaveMaterializedSessionTo(path, &full))
		filtered := dtFilteredPage(t, path, full.SessionID, 0, 1, []core.TranscriptRole{core.TranscriptRoleTool}, false)
		dtEqual(t, len(filtered.Items), 1)
		dtEqual(t, filtered.Items[0].StableID, owner.StableID)
		text := transcript.TranscriptItemText(filtered.Items[0])
		dtTrue(t, strings.Contains(text, "authoritative terminal output"), text)
		dtTrue(t, strings.Contains(text, "embedded terminal output"), text)
		dtTrue(t, !strings.Contains(text, "older streamed output"), text)
		var before *core.TranscriptCursor
		if !outputFirst {
			before = dtPtr(core.TranscriptCursorOf(full.Transcript[1]))
		}
		page := dtMust(loadTranscriptHistoryFrom(path, full.SessionID, before, 1))
		dtTrue(t, page != nil)
		dtEqual(t, page.Items[0].StableID, owner.StableID)
		dtTrue(t, !strings.Contains(client.HistoryEntries(page, l10n.Localizer{})[0].Text, "authoritative terminal output"))
		// Convert single-item pages independently, as dispatch_earlier_history does.
		newest := dtMust(loadTranscriptHistoryFrom(path, full.SessionID, nil, 1))
		dtTrue(t, newest != nil)
		older := dtMust(loadTranscriptHistoryFrom(path, full.SessionID, newest.Before, 1))
		dtTrue(t, older != nil)
		var texts []string
		for _, historyPage := range []*core.TranscriptHistoryPage{newest, older} {
			for _, entry := range client.HistoryEntries(historyPage, l10n.Localizer{}) {
				texts = append(texts, entry.Text)
			}
		}
		dtEqual(t, strings.Count(strings.Join(texts, "\n"), "authoritative terminal output"), 1)
		unfiltered := dtFilteredPage(t, path, full.SessionID, 0, 10, nil, false)
		texts = nil
		for _, item := range unfiltered.Items {
			texts = append(texts, transcript.TranscriptItemText(item))
		}
		dtEqual(t, strings.Count(strings.Join(texts, "\n"), "authoritative terminal output"), 1)
		stored := dtMust(LoadMaterializedSessionFrom(path, full.SessionID))
		dtEqual(t, stored.Transcript, full.Transcript, "presentation joins never write to storage")
	}
}

// Hard-won: e13ed5c7c: history hydration duplicated output for evicted owners
func TestTerminalOutputForEvictedOwnerParksAndJoinsHistoryPages(t *testing.T) {
	path := dtDatabase(t, "history.sqlite3")
	full := longConversation(t)
	owner := dtFixtureTool(full.SessionID)
	if tool, ok := owner.Body.(core.TranscriptBodyTool); ok {
		tool.TerminalRefs = append(slices.Clone(tool.TerminalRefs), "evicted-terminal")
		owner.Body = tool
	}
	full.Transcript[2] = owner
	record := session(full.SessionID, "project-1")
	dtOK(t, SaveSessionTo(path, &record))
	dtOK(t, SaveMaterializedSessionTo(path, &full))
	live, _ := dtActorProjection(t, path, full.SessionID)
	dtTrue(t, !dtHasStableID(live.Transcript, owner.StableID))
	output := "output from an evicted terminal owner"
	event := dtRelayEvent(t, 2501, full.AppliedEventDigest, core.RelayObservationTerminalOutput{
		TerminalID: "evicted-terminal",
		Output:     output,
		Truncated:  false,
		ExitCode:   dtPtr(uint32(0)),
	})
	references := dtMust(loadProjectionReferencesFrom(path, &live, []core.RelayEvent{event}))
	dtEqual(t, len(references), 0, "terminal output must not scan history for its owner")
	dtCommitEvent(t, path, full.SessionID, &live, &event)
	stored := dtMust(LoadMaterializedSessionFrom(path, full.SessionID))
	index := slices.IndexFunc(stored.Transcript, func(item *core.TranscriptItem) bool { return item.StableID == owner.StableID })
	dtTrue(t, index >= 0)
	dtEqual(t, stored.Transcript[index], owner)
	dtTrue(t, dtHasStableID(stored.Transcript, "terminal:evicted-terminal"))
	for _, roles := range [][]core.TranscriptRole{nil, {core.TranscriptRoleTool}} {
		page := dtFilteredPage(t, path, full.SessionID, 2, 1, roles, false)
		dtEqual(t, len(page.Items), 1)
		dtEqual(t, page.Items[0].StableID, owner.StableID)
		items := make([]core.TranscriptItem, len(page.Items))
		for index, item := range page.Items {
			items[index] = *item
		}
		outputs := core.TerminalOutputsOf(items)
		text := transcript.TranscriptItemTextWithOutputs(page.Items[0], outputs)
		expected := 0
		if len(roles) != 0 {
			expected = 1
		}
		dtEqual(t, strings.Count(text, output), expected)
	}
	before := core.TranscriptCursorOf(full.Transcript[3])
	page := dtMust(loadTranscriptHistoryFrom(path, full.SessionID, &before, 1))
	dtTrue(t, page != nil)
	dtEqual(t, strings.Count(client.HistoryEntries(page, l10n.Localizer{})[0].Text, output), 0)
	all := core.TranscriptHistoryPage{
		Items:    stored.Transcript,
		Frontier: stored.AppliedEventOrdinal,
	}
	total := 0
	for _, entry := range client.HistoryEntries(&all, l10n.Localizer{}) {
		total += strings.Count(entry.Text, output)
	}
	dtEqual(t, total, 1)
	summary := transcript.TranscriptSummaryFromMaterializedKeeping(stored, int(^uint(0)>>1))
	dtEqual(t, strings.Count(summary.Render(int(^uint(0)>>1)), output), 1)
	total = 0
	for _, entry := range client.MaterializedChatEntries(stored) {
		total += strings.Count(entry.Text, output)
	}
	dtEqual(t, total, 1)
}

// A ReadThrough card names the agent message complete at its ordinal; a newer
// reply must never answer for it.
func TestAgentMessageThroughAnOrdinalIgnoresNewerReplies(t *testing.T) {
	database := dtDatabase(t, "hel.sqlite3")
	record := session("session-1", "project-1")
	dtOK(t, SaveSessionTo(database, &record))
	materialized := MaterializedSession("session-1")
	materialized.Transcript = append(materialized.Transcript, &core.TranscriptItem{
		StableID:                  "agent:6",
		Position:                  6,
		LatestContentEventOrdinal: dtPtr(uint64(7)),
		CreatedAtMs:               1_700,
		LastChangedAtMs:           1_700,
		Body: core.TranscriptBodyAgent{
			Chunks:    []json.RawMessage{dtAgentText(t, "Newer reply")},
			Streaming: false,
		},
	})
	dtOK(t, SaveMaterializedSessionTo(database, &materialized))
	connection := dtOpen(t, database)
	through := func(ordinal *uint64) *string {
		_, text, ok, err := lastMaterializedAgentMessageIn(connection, "session-1", 0, ordinal)
		dtOK(t, err)
		if !ok {
			return nil
		}
		return &text
	}
	dtEqual(t, through(dtPtr(uint64(2))), dtPtr("Working on it"))
	dtEqual(t, through(dtPtr(uint64(6))), dtPtr("Working on it"))
	dtEqual(t, through(dtPtr(uint64(7))), dtPtr("Newer reply"))
	dtEqual(t, through(nil), dtPtr("Newer reply"))
	dtEqual(t, through(dtPtr(uint64(1))), (*string)(nil))
}

// Hard-won: c4688b4: an interrupted or slower adoption must not replace a committed cut.
func TestLiveBaselineInstallRollsBackAndRetriesWithoutOverwritingAWinner(t *testing.T) {
	database := dtDatabase(t, "hel.sqlite3")
	record := session("session-1", "project-1")
	dtOK(t, SaveSessionTo(database, &record))
	snapshot := core.NewRelaySnapshot("session-1")
	state := snapshot.OperationalState()
	state.LatestOrdinal = 7
	state.LatestDigest = EventDigest(7)
	state.Steering = &core.SteeringOperation{
		CommandID:      "hook-steer",
		ActivePromptID: "active",
		QueuedPromptID: "held",
		Status:         core.SteeringStatusUnconfirmed,
		Message:        dtPtr("hook lease lost"),
	}
	child := core.NativeAgent{
		OwnerSessionID: "session-1",
		SessionID:      "child",
		Name:           "child",
		Task:           "work",
		Capabilities:   core.NativeAgentCapabilities{},
		State:          core.NativeAgentStateRunning,
	}
	state.NativeAgents = append(state.NativeAgents, child)
	wrongOwner := child
	wrongOwner.OwnerSessionID = "wrong-owner"
	question := dtMust(core.ElicitationRequestFromACPParams("recovered-question", dtValue(t, map[string]any{
		"mode":            "form",
		"sessionId":       "session-1",
		"message":         "Approve?",
		"requestedSchema": map[string]any{"type": "object", "properties": map[string]any{}},
	})))
	baseline := core.LiveSessionBaseline{
		DeliveredInitialPrompts: []core.LiveQueuedCommand{},
		State:                   state,
		Queue:                   []core.LiveQueuedCommand{},
		Questions:               []core.ElicitationRequest{question},
		UnavailableQuestions:    0,
		NativeAgentReplay:       &[]core.NativeAgent{wrongOwner},
	}
	projection := dtMust(transcript.MaterializedSessionFromLiveBaseline(&baseline))
	dtEqual(t, projection.Execution, core.MaterializedExecutionState(core.MaterializedExecutionStateIdle{}))
	// Fail after published identities were written but before the cut commits.
	_, err := installLiveSessionBaselineTest(database, &projection, &baseline)
	dtTrue(t, err != nil)
	saved := dtMust(LoadMaterializedSessionFrom(database, "session-1"))
	dtTrue(t, saved == nil || saved.AppliedEventOrdinal == 0)
	connection := dtOpen(t, database)
	dtEqual(t, dtQuery[int64](t, connection, "SELECT count(*) FROM native_agents WHERE owner='session-1'"), int64(0))
	filter := core.ApiEventFilter{SessionID: dtPtr("session-1")}
	for _, event := range dtMust(loadAPIEventsFrom(database, &filter, dtPtr(uint64(0)), 100)).Events {
		_, required := event.Event.(core.ApiEventDataInputRequired)
		dtTrue(t, !required)
	}
	baseline.NativeAgentReplay = &[]core.NativeAgent{child}
	dtTrue(t, dtMust(installLiveSessionBaselineTest(database, &projection, &baseline)))
	dtTrue(t, !dtMust(installLiveSessionBaselineTest(database, &projection, &baseline)))
	requiredEvents := dtMust(loadAPIEventsFrom(database, &filter, dtPtr(uint64(0)), 100))
	matching := 0
	for _, event := range requiredEvents.Events {
		if required, ok := event.Event.(core.ApiEventDataInputRequired); ok && required.Request != nil && required.Request.ID == question.ID {
			matching++
		}
	}
	dtEqual(t, matching, 1)
	dtEqual(t, dtQuery[int64](t, connection,
		"SELECT count(*) FROM operator_away_requests WHERE session_id='session-1' AND elicitation_id='recovered-question'"), int64(1))
	dtEqual(t, dtMust(LoadMaterializedSessionFrom(database, "session-1")), &projection)
	// The baseline is the worker's full state at this cut, so its steering is
	// projected with it.
	steering := dtMust(loadSessionSteeringFrom(database, "session-1"))
	if steering == nil {
		t.Fatal("the baseline records its steering")
	}
	dtEqual(t, steering.ThroughOrdinal, uint64(7))
	if steering.Steering == nil {
		t.Fatal("the hold is recorded")
	}
	dtEqual(t, steering.Steering.CommandID, "hook-steer")
}

// Dropping an unaccepted enqueue must not leave a blocked sender behind.
func TestCancelledWriterEnqueueCannotCommitAfterQueueSpaceReturns(t *testing.T) {
	database := dtDatabase(t, "hel.sqlite3")
	record := session("session-1", "project-1")
	dtOK(t, SaveSessionTo(database, &record))
	owner := dtMust(startDatabaseWriterAt(database, false))
	writer := owner.writer
	entered := make(chan struct{}, 1)
	release := make(chan struct{}, 1)
	writer.sender <- databaseWriterMessageRun{
		label: "block writer",
		job: func(*Connection, error) {
			entered <- struct{}{}
			<-release
		},
	}
	<-entered
	for range databaseWriteQueueCapacity {
		select {
		case writer.sender <- databaseWriterMessageRun{label: "fill writer", job: func(*Connection, error) {}}:
		default:
			t.Fatal("queue unexpectedly full")
		}
	}
	var ran atomic.Bool
	{
		ctx, cancel := context.WithCancel(context.Background())
		type enqueued struct {
			accepted *AcceptedDatabaseWrite[struct{}, *struct{}]
			err      error
		}
		done := make(chan enqueued, 1)
		guard := &struct{}{}
		go func() {
			accepted, err := DatabaseWriterEnqueue(ctx, writer, "cancelled adoption", guard, func(*Connection) (struct{}, error) {
				ran.Store(true)
				return struct{}{}, nil
			})
			done <- enqueued{accepted, err}
		}()
		// Rust polls the future once and sees it pending; here the enqueue must
		// still be waiting for queue space.
		select {
		case result := <-done:
			t.Fatalf("an enqueue into a full queue returned at once: %+v", result)
		case <-time.After(50 * time.Millisecond):
		}
		// Cancel without leaving a blocked sender which might later accept it.
		cancel()
		result := <-done
		dtTrue(t, result.accepted == nil && result.err != nil, "a cancelled enqueue accepts nothing")
	}
	release <- struct{}{}
	finish := dtMust(DatabaseWriterEnqueue(context.Background(), writer, "barrier", struct{}{}, func(*Connection) (struct{}, error) {
		return struct{}{}, nil
	}))
	reply := dtMust(finish.Finish())
	dtOK(t, reply.Err)
	dtTrue(t, !ran.Load())
	dtOK(t, owner.Shutdown())
}

// Hard-won: 282a657: a slower repair replaced transcript already committed and acknowledged by another attachment.
func TestProjectionRepairYieldsToAConcurrentCommittedFrontier(t *testing.T) {
	database := dtDatabase(t, "hel.sqlite3")
	record := session("session-1", "project-1")
	dtOK(t, SaveSessionTo(database, &record))
	observed := MaterializedSession("session-1")
	dtOK(t, SaveMaterializedSessionTo(database, &observed))
	replacement := dtCloneSession(observed)
	// Both repairs observed the same broken cursor. The first repairs and
	// catches up before the second reaches the serialized replacement write.
	dtTrue(t, dtMust(repairMaterializedSessionIfCurrentTest(database, &replacement, observed.AppliedEventOrdinal, observed.AppliedEventDigest)))
	winner := dtCloneSession(observed)
	winner.AppliedEventOrdinal++
	winner.AppliedEventDigest = EventDigest(winner.AppliedEventOrdinal)
	winner.SessionTitle = dtPtr("concurrent recovered transcript")
	dtOK(t, SaveMaterializedSessionTo(database, &winner))
	dtTrue(t, !dtMust(repairMaterializedSessionIfCurrentTest(database, &replacement, observed.AppliedEventOrdinal, observed.AppliedEventDigest)))
	saved := dtMust(LoadMaterializedSessionFrom(database, "session-1"))
	dtEqual(t, dtJSON(t, saved), dtJSON(t, &winner))
	// A changed digest at the same ordinal is also a different owner state.
	dtTrue(t, !dtMust(repairMaterializedSessionIfCurrentTest(database, &replacement, winner.AppliedEventOrdinal, observed.AppliedEventDigest)))
}

// Hard-won: c1da39f: a pending ACK could prune the good prefix after repair rewound its durable projection.
func TestProjectionRepairNeverRewindsAFrontierAnAttachmentCanAcknowledge(t *testing.T) {
	database := dtDatabase(t, "hel.sqlite3")
	record := session("session-1", "project-1")
	dtOK(t, SaveSessionTo(database, &record))
	durable := MaterializedSession("session-1")
	dtTrue(t, durable.AppliedEventOrdinal > 0)
	dtOK(t, SaveMaterializedSessionTo(database, &durable))
	// Both a genesis probe and a checkpoint probe may succeed on their first
	// replay page while the later journal tail is corrupt. Neither permits
	// deleting a prefix another connection has committed and can now ACK.
	for _, ordinal := range []uint64{0, durable.AppliedEventOrdinal - 1} {
		candidate := core.MaterializedSessionEmpty("session-1")
		candidate.AppliedEventOrdinal = ordinal
		if ordinal > 0 {
			candidate.AppliedEventDigest = EventDigest(ordinal)
		}
		_, err := repairMaterializedSessionIfCurrentTest(database, &candidate, durable.AppliedEventOrdinal, durable.AppliedEventDigest)
		err = dtErr(t, err)
		dtTrue(t, strings.Contains(err.Error(), fmt.Sprintf("durable frontier %d:", durable.AppliedEventOrdinal)), err)
		saved := dtMust(LoadMaterializedSessionFrom(database, "session-1"))
		dtEqual(t, dtJSON(t, saved), dtJSON(t, &durable))
	}
}

// Two reviews of one session can have a role of the same name. A report
// belongs to the review it names, and closing one review finishes only it.
func TestClosingOneOfTwoOpenReviewsFinishesOnlyThatReview(t *testing.T) {
	database := dtDatabase(t, "hel.sqlite3")
	owner := "two-reviews-owner"
	record := session(owner, "project-1")
	dtOK(t, SaveSessionTo(database, &record))
	openReview := func(reviewID, root string) core.OpenReview {
		driver, _ := review.TurnReviewDriverStart(core.TurnReviewSeed{
			Task:         "inspect",
			UserMessages: []core.UserMessage{},
			Declined:     []core.ReviewOverride{},
		}, reviewID, 1)
		driver.DeltaCaptured([]core.RepoDelta{{
			Root:        root,
			BaseCommit:  dtPtr("base"),
			HeadCommit:  dtPtr("head"),
			CurrentTree: fmt.Sprintf("tree-%s", reviewID),
			Patch:       "+one",
		}})
		return core.OpenReview{
			Active: dtPtr(reviewID),
			ActiveGroup: &core.ActiveReviewGroup{
				Driver:    driver.Snapshot(),
				Reviewers: make([]core.ResolvedReviewSettings, 1),
				Registrations: []core.ReviewerRegistration{{
					Role:       "reviewer-1",
					RequestKey: fmt.Sprintf("key-%s", reviewID),
				}},
			},
		}
	}
	first, second := openReview("review-a", "/workspace/a"), openReview("review-c", "/workspace/c")
	dtEqual(t, first.Roots(), []string{"/workspace/a"})
	both := core.TurnReviewState{OpenReviews: []core.OpenReview{first, second}}
	// The report names review-a; review-c has a role of the same name.
	dtOK(t, saveReviewerOutcomeIn(database, owner, &both, []AcceptedReport{{
		ReviewID: "review-a",
		Role:     "reviewer-1",
		Text:     "A's report",
	}}))
	dtEqual(t, dtMust(turnReviewStateIn(database, owner)), both)

	dtOK(t, closeTurnReviewStateIn(database, owner, "review-a", &core.TurnReviewState{
		OpenReviews: []core.OpenReview{second},
	}, core.FinishedReviewResolutionCompleted))
	finished := dtMust(finishedReviewIn(database, owner, nil))
	if finished == nil {
		t.Fatal("review-a finished")
	}
	dtEqual(t, finished.ReviewID, "review-a")
	dtEqual(t, finished.Resolution, core.FinishedReviewResolutionCompleted)
	dtEqual(t, finished.Roles[0].Handback, dtPtr("A's report"))
	dtTrue(t, dtMust(finishedReviewIn(database, owner, dtPtr("review-c"))) == nil, "the other review is still open")
	connection := dtOpen(t, database)
	otherHandback := dtQuery[*string](t, connection, "SELECT handback FROM review_reports WHERE review_id = 'review-c'")
	dtEqual(t, otherHandback, (*string)(nil), "A's report did not reach review-c")
}

func TestInterruptedSpillLeavesInlineBodyAndRetryCommitsDurableDetail(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "mj.sqlite3")
	sessionID := "session-1"
	record := session(sessionID, "project-1")
	dtOK(t, SaveSessionTo(path, &record))
	projection := core.MaterializedSessionEmpty(sessionID)
	projection.AppliedEventOrdinal = 10
	projection.AppliedEventDigest = EventDigest(10)
	item := toolItem(t, 4, "source.rs", "old\n", "new\n")
	projection.Transcript = []*core.TranscriptItem{item}
	dtOK(t, SaveMaterializedSessionTo(path, &projection))
	connection := dtOpen(t, path)
	dtExec(t, connection, `CREATE TRIGGER stop_spill BEFORE UPDATE OF detail_offset ON materialized_transcript_items
         WHEN NEW.detail_offset IS NOT NULL
         BEGIN SELECT RAISE(ABORT, 'interrupted after append'); END;`)

	_, failure := SpillAndTrimSettledToolsThroughFrom(path, sessionID, 10)
	failure = dtErr(t, failure)
	dtTrue(t, strings.Contains(failure.Error(), "interrupted after append"), failure)
	detailPath := filepath.Join(directory, "tool-details", "session-1.mjtd")
	info := dtMust(os.Stat(detailPath))
	orphanLen := uint64(info.Size())
	dtTrue(t, orphanLen > 0)
	dtTrue(t, dtMust(ReadStoredToolDetailFrom(path, sessionID, item)) == nil)
	dtEqual(t, dtMust(LoadMaterializedSessionFrom(path, sessionID)).Transcript, []*core.TranscriptItem{item})

	dtExec(t, connection, "DROP TRIGGER stop_spill")
	dtEqual(t, len(dtMust(SpillAndTrimSettledToolsThroughFrom(path, sessionID, 10))), 1)
	dtEqual(t, dtMust(ReadStoredToolDetailFrom(path, sessionID, item)), item.Body)
	offset := dtQuery[int64](t, connection,
		"SELECT detail_offset FROM materialized_transcript_items WHERE session_id = ?1 AND stable_id = ?2",
		sessionID, item.StableID)
	dtEqual(t, uint64(offset), orphanLen)

	compact := dtMust(LoadMaterializedSessionFrom(path, sessionID))
	dtOK(t, SaveMaterializedSessionTo(path, compact))
	dtEqual(t, dtMust(ReadStoredToolDetailFrom(path, sessionID, item)), item.Body)
	dtExec(t, connection, `CREATE TRIGGER stop_delete BEFORE DELETE ON sessions
         BEGIN SELECT RAISE(ABORT, 'interrupted delete'); END;`)
	dtTrue(t, deleteSessionFrom(path, sessionID) != nil)
	stat, err := os.Stat(detailPath)
	dtTrue(t, err == nil && stat.Mode().IsRegular())
	dtExec(t, connection, "DROP TRIGGER stop_delete")
	dtOK(t, deleteSessionFrom(path, sessionID))
	_, err = os.Stat(detailPath)
	dtTrue(t, os.IsNotExist(err))
}

func TestUnsettledFallbackTerminalDefersSpillingSettledTools(t *testing.T) {
	path := dtDatabase(t, "mj.sqlite3")
	sessionID := "session-fallback-defer"
	record := session(sessionID, "project-1")
	dtOK(t, SaveSessionTo(path, &record))
	projection := core.MaterializedSessionEmpty(sessionID)
	projection.AppliedEventOrdinal = 10
	projection.AppliedEventDigest = EventDigest(10)

	fallback := &core.TranscriptItem{
		StableID:        "tool:hel-terminal:term-1",
		Position:        2,
		CreatedAtMs:     1_000,
		LastChangedAtMs: 1_000,
		Body: core.TranscriptBodyTool{
			Call:            core.OpaqueToolCallFromValue(dtJSON(t, core.FallbackTerminalToolCall("term-1", "cargo test"))),
			TerminalOutputs: []core.TerminalOutputRecord{},
			TerminalRefs:    []string{"term-1"},
		},
	}
	providerTool := toolItem(t, 4, "source.rs", "old\n", "new\n")
	projection.Transcript = []*core.TranscriptItem{fallback, providerTool}
	dtOK(t, SaveMaterializedSessionTo(path, &projection))

	// While the fallback terminal tool is unsettled, settled tools stay inline so
	// raw-result matching can claim the fallback when the terminal closes.
	dtEqual(t, len(dtMust(SpillAndTrimSettledToolsThroughFrom(path, sessionID, 10))), 0)
	loaded := dtMust(LoadMaterializedSessionFrom(path, sessionID))
	dtTrue(t, !core.TranscriptBodyDetailTrimmed(loaded.Transcript[1].Body))

	// Once the fallback terminal is consumed and removed, the settled tool spills cleanly.
	projection.Transcript = []*core.TranscriptItem{providerTool}
	dtOK(t, SaveMaterializedSessionTo(path, &projection))
	spilled := dtMust(SpillAndTrimSettledToolsThroughFrom(path, sessionID, 10))
	dtEqual(t, len(spilled), 1)
	dtEqual(t, spilled[0].StableID, providerTool.StableID)
	dtTrue(t, core.TranscriptBodyDetailTrimmed(spilled[0].Body))
}

func TestSaveMaterializedSessionPreservesSpillAcrossLegacyJSONEscaping(t *testing.T) {
	path := dtDatabase(t, "mj.sqlite3")
	setupSpilled := func(sessionID string) (*core.TranscriptItem, []byte, *core.MaterializedSession) {
		t.Helper()
		record := session(sessionID, "project-1")
		dtOK(t, SaveSessionTo(path, &record))
		projection := core.MaterializedSessionEmpty(sessionID)
		projection.AppliedEventOrdinal = 10
		projection.AppliedEventDigest = EventDigest(10)
		tool := &core.TranscriptItem{
			StableID:        "tool:escape-1",
			Position:        2,
			CreatedAtMs:     1_000,
			LastChangedAtMs: 1_000,
			Body: core.TranscriptBodyTool{
				Call: core.OpaqueToolCallFromValue(dtValue(t, map[string]any{
					"toolCallId": "escape-1",
					"title":      "Check a<b\u2028line",
					"kind":       "execute",
					"status":     "completed",
					"rawInput":   map[string]any{"command": "cargo test", "padding": strings.Repeat("x", 8_000)},
				})),
				TerminalOutputs: []core.TerminalOutputRecord{},
				TerminalRefs:    []string{},
			},
		}
		projection.Transcript = []*core.TranscriptItem{tool}
		dtOK(t, SaveMaterializedSessionTo(path, &projection))
		spilled := dtMust(SpillAndTrimSettledToolsThroughFrom(path, sessionID, 10))
		dtEqual(t, len(spilled), 1)
		dtTrue(t, core.TranscriptBodyDetailTrimmed(spilled[0].Body))
		legacyBody, err := legacyDatabaseMarshalJSON(spilled[0].Body)
		dtOK(t, err)
		// Baseline SetEscapeHTML(false) kept "<" literal while escaping U+2028.
		dtTrue(t, strings.Contains(string(legacyBody), "a<b"))
		dtTrue(t, strings.Contains(string(legacyBody), `\u2028`))
		reinstalled := dtMust(LoadMaterializedSessionFrom(path, sessionID))
		return tool, legacyBody, reinstalled
	}

	connection := dtMust(open(path))
	defer connection.Close()

	// Exact baseline SetEscapeHTML(false) encoding preserves the spill pointer.
	sessionID := "session-legacy-spill-escape"
	tool, legacyBody, reinstalled := setupSpilled(sessionID)
	dtExec(t, connection,
		"UPDATE materialized_transcript_items SET body_json = ?3 WHERE session_id = ?1 AND stable_id = ?2",
		sessionID, tool.StableID, string(legacyBody))
	dtOK(t, SaveMaterializedSessionTo(path, reinstalled))
	var offset sql.NullInt64
	dtOK(t, connection.QueryRow(
		"SELECT detail_offset FROM materialized_transcript_items WHERE session_id = ?1 AND stable_id = ?2",
		sessionID, tool.StableID).Scan(&offset))
	dtTrue(t, offset.Valid)
	detail := dtMust(LoadToolCallDetailFrom(path, sessionID, tool.StableID))
	dtTrue(t, detail != nil)

	// Damaged rows (trailing garbage or duplicate top-level member) must each
	// be replaced on a fresh spilled row so neither keeps a broken body.
	for _, tc := range []struct {
		id     string
		damage func([]byte) string
	}{
		{id: "session-damaged-trailing", damage: func(b []byte) string { return string(b) + " trailing" }},
		{id: "session-damaged-duplicate", damage: func(b []byte) string { return `{"kind":"tool",` + strings.TrimPrefix(string(b), `{`) }},
	} {
		damagedTool, damagedLegacy, damagedReinstall := setupSpilled(tc.id)
		damaged := tc.damage(damagedLegacy)
		dtExec(t, connection,
			"UPDATE materialized_transcript_items SET body_json = ?3 WHERE session_id = ?1 AND stable_id = ?2",
			tc.id, damagedTool.StableID, damaged)
		dtOK(t, SaveMaterializedSessionTo(path, damagedReinstall))
		var repairedBody string
		var repairedOffset sql.NullInt64
		dtOK(t, connection.QueryRow(
			"SELECT body_json, detail_offset FROM materialized_transcript_items WHERE session_id = ?1 AND stable_id = ?2",
			tc.id, damagedTool.StableID).Scan(&repairedBody, &repairedOffset))
		dtTrue(t, repairedBody != damaged && json.Valid([]byte(repairedBody)) && !repairedOffset.Valid)
	}
}

func TestLoadToolCallDetailJoinsSpilledReferencedStandaloneTerminal(t *testing.T) {
	path := dtDatabase(t, "mj.sqlite3")
	sessionID := "session-referenced-terminal-detail"
	record := session(sessionID, "project-1")
	dtOK(t, SaveSessionTo(path, &record))

	projection := core.MaterializedSessionEmpty(sessionID)
	projection.AppliedEventOrdinal = 10
	projection.AppliedEventDigest = EventDigest(10)

	fullTerminalOutput := "authoritative stdout\n" + strings.Repeat("line\n", 4_000)
	tool := &core.TranscriptItem{
		StableID:        "tool:cmd-1",
		Position:        2,
		CreatedAtMs:     1_000,
		LastChangedAtMs: 1_000,
		Body: core.TranscriptBodyTool{
			Call: core.OpaqueToolCallFromValue(dtValue(t, map[string]any{
				"toolCallId": "cmd-1",
				"title":      "Run command",
				"kind":       "execute",
				"status":     "completed",
				"rawInput":   map[string]any{"command": "cargo test", "padding": strings.Repeat("x", 8_000)},
			})),
			TerminalOutputs: []core.TerminalOutputRecord{{
				TerminalID: "term-1",
				Output:     core.NewPackedText("stale embedded output\n"),
			}},
			TerminalRefs: []string{"term-1"},
		},
	}
	standalone := &core.TranscriptItem{
		StableID:        "terminal:term-1",
		Position:        3,
		CreatedAtMs:     1_001,
		LastChangedAtMs: 1_001,
		Body: core.TranscriptBodyTerminalOutputOf(core.TerminalOutputRecord{
			TerminalID: "term-1",
			Output:     core.NewPackedText(fullTerminalOutput),
			ExitCode:   dtPtr(uint32(0)),
		}),
	}
	projection.Transcript = []*core.TranscriptItem{tool, standalone}
	dtOK(t, SaveMaterializedSessionTo(path, &projection))

	spilled := dtMust(SpillAndTrimSettledToolsThroughFrom(path, sessionID, 10))
	dtEqual(t, len(spilled), 2)

	detail := dtMust(LoadToolCallDetailFrom(path, sessionID, "tool:cmd-1"))
	full, ok := detail.(core.ToolCallDetailResultFull)
	var body core.TranscriptBodyTool
	if ok {
		body, ok = full.Body.(core.TranscriptBodyTool)
	}
	if !ok {
		t.Fatalf("expected hydrated tool detail with joined terminal output, got %#v", detail)
	}
	dtEqual(t, len(body.TerminalOutputs), 1)
	dtEqual(t, body.TerminalOutputs[0].TerminalID, "term-1")
	dtEqual(t, body.TerminalOutputs[0].Output.Text(), fullTerminalOutput)
	dtEqual(t, body.TerminalOutputs[0].ExitCode, dtPtr(uint32(0)))
}

func TestWriterStartupSweepsToolDetailsForDeletedSessionsOnly(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "controller.sqlite")
	liveSessions(t, path, [][2]string{{"kept", "project"}, {"deleted", "project"}})
	body := string(dtMust(json.Marshal(core.TranscriptBody(core.TranscriptBodySystem{Text: "details"}))))
	frame := dtMust(AppendToolDetail(directory, "kept", "item", body))
	dtMust(AppendToolDetail(directory, "deleted", "item", body))
	// Model a crash immediately after SQL commit, before the file is unlinked.
	connection := dtMust(open(path))
	dtExec(t, connection, "DELETE FROM sessions WHERE session_id='deleted'")
	dtOK(t, connection.Close())
	owner := dtMust(startDatabaseWriterAt(path, false))
	if _, err := os.Stat(filepath.Join(directory, "tool-details/deleted.mjtd")); err == nil {
		t.Fatal("the deleted session's tool details survived the startup sweep")
	}
	kept := dtMust(ReadToolDetail(directory, "kept", "item", frame.Offset, frame.Len))
	dtEqual(t, string(dtMust(json.Marshal(kept))), body)
	dtOK(t, owner.Shutdown())
}

func TestSuspendSettlementRollsBackTranscriptDeletesAndTemporaryClosePreservesThem(t *testing.T) {
	const child = "MJ_TEST_SUSPEND_BORROWED_TRANSCRIPT_ROLLBACK"
	if _, ok := os.LookupEnv(child); !ok {
		directory := t.TempDir()
		targets.NewIsolatedTest(targets.TestName(
			"mj_store::database::tests",
			"TestSuspendSettlementRollsBackTranscriptDeletesAndTemporaryClosePreservesThem",
		)).
			Env(child, "1").
			IsolatedStore(directory).
			Run(t)
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	parent := session("parent", "project")
	parent.State = core.SessionStateRunning
	dtOK(t, SaveSession(&parent))
	childRecord := session("child", "project")
	childRecord.State = core.SessionStateStopped
	relation := testSubagent("parent", "child")
	dtOK(t, SaveSubagentSession(&childRecord, &relation))
	dataDir := core.CurrentDataLayout().Root()
	detail := filepath.Join(dataDir, "tool-details/child.mjtd")
	dtMust(AppendToolDetail(dataDir, "child", "detail", "{}"))
	exists := func(path string) bool {
		_, err := os.Stat(path)
		return err == nil
	}

	parent.State = core.SessionStateStopped
	dtOK(t, SaveTemporaryClose(&parent))
	if dtMust(LoadSessionRecord("child")) == nil || !exists(detail) {
		t.Fatal("a temporary close must keep the closed child and its details")
	}
	parent.State = core.SessionStateDestroying
	dtOK(t, SaveLifecycleSession(&parent))

	connection := dtMust(open(DatabasePath()))
	defer connection.Close()
	dtMust(connection.Exec(`CREATE TRIGGER reject_child_delete BEFORE DELETE ON sessions
        WHEN OLD.session_id='child' BEGIN SELECT RAISE(ABORT, 'injected child delete failure'); END;`))
	parent.State = core.SessionStateStopped
	err := SaveClosedSession(&parent)
	if err == nil || !strings.Contains(err.Error(), "injected child delete failure") {
		t.Fatalf("closing error = %v", err)
	}
	dtEqual(t, dtMust(LoadSessionRecord("parent")).State, core.SessionStateDestroying)
	if dtMust(LoadSessionRecord("child")) == nil || !exists(detail) {
		t.Fatal("a failed purge must keep the child and its details")
	}

	dtMust(connection.Exec("DROP TRIGGER reject_child_delete"))
	dtOK(t, SaveClosedSession(&parent))
	dtEqual(t, dtMust(LoadSessionRecord("parent")).State, core.SessionStateStopped)
	if dtMust(LoadSessionRecord("child")) != nil || exists(detail) {
		t.Fatal("suspend must purge the closed child and its details")
	}
}

func seedLegacyDetachedDraft(path, workspaceID string, sessionID *string, source string, ownerPid *uint32, text string) (*string, error) {
	if text == "" {
		return nil, nil
	}
	connection, err := open(path)
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	id, err := core.NewWorkspaceID()
	if err != nil {
		return nil, err
	}
	var pid any
	if ownerPid != nil {
		pid = int64(*ownerPid)
	}
	if _, err := connection.Exec(`INSERT INTO detached_drafts(
             draft_id, workspace_id, session_id, source, owner_pid, saved_at, text
         ) VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7)`, id, workspaceID, sessionID, source, pid, workspacesNow(), text); err != nil {
		return nil, err
	}
	return &id, nil
}

func TestDetachedDraftDiscardRetiresRevisionedRowsAndDeletesLegacyRows(t *testing.T) {
	path := dtDatabase(t, "mj.sqlite3")
	workspace := dtMust(CreateWorkspaceAt(path, "Drafts"))
	other := dtMust(CreateWorkspaceAt(path, "Other"))
	record := session("session-1", "project-1")
	record.WorkspaceID = workspace.ID
	dtOK(t, SaveSessionTo(path, &record))
	conn := dtMust(open(path))
	defer conn.Close()
	save := func(revision int64, text string) {
		t.Helper()
		dtOK(t, saveTerminalDraftIn(conn, record.ID, "terminal", 42, revision, &core.DetachedSessionDraft{Text: text}))
	}
	save(4, "revisioned")
	id := dtMust(listDetachedDraftsAt(path, workspace.ID))[0].ID
	_, err := discardDetachedDraftsAt(path, other.ID, &id)
	dtTrue(t, err != nil)
	dtEqual(t, dtMust(discardDetachedDraftsAt(path, workspace.ID, &id)), 1)
	_, err = discardDetachedDraftsAt(path, workspace.ID, &id)
	dtTrue(t, err != nil)
	save(3, "stale")
	var revision int64
	var retired bool
	dtOK(t, conn.QueryRow("SELECT revision, recovered_at IS NOT NULL FROM detached_drafts WHERE draft_id = ?1", id).Scan(&revision, &retired))
	dtEqual(t, revision, int64(4))
	dtEqual(t, retired, true)
	dtEqual(t, len(dtMust(listDetachedDraftsAt(path, workspace.ID))), 0)

	save(5, "new edit")
	legacy := dtMust(seedLegacyDetachedDraft(path, workspace.ID, nil, "legacy", nil, "copy"))
	dtTrue(t, legacy != nil)
	dtMust(seedLegacyDetachedDraft(path, other.ID, nil, "legacy", nil, "keep"))
	dtEqual(t, dtMust(discardDetachedDraftsAt(path, workspace.ID, nil)), 2)
	dtEqual(t, len(dtMust(listDetachedDraftsAt(path, workspace.ID))), 0)
	dtEqual(t, len(dtMust(listDetachedDraftsAt(path, other.ID))), 1)
	var exists bool
	dtOK(t, conn.QueryRow("SELECT EXISTS(SELECT 1 FROM detached_drafts WHERE draft_id = ?1)", *legacy).Scan(&exists))
	dtTrue(t, !exists)
}

func TestTerminalDraftTransferRetiresSourcesOnlyWithACommittedNewRevision(t *testing.T) {
	path := dtDatabase(t, "mj.sqlite3")
	workspace := dtMust(CreateWorkspaceAt(path, "Draft transfer"))
	record := session("session-1", "project-1")
	record.WorkspaceID = workspace.ID
	dtOK(t, SaveSessionTo(path, &record))
	connection := dtMust(open(path))
	defer connection.Close()
	save := func(connection *Connection, source string, revision int64, text string, retiredDrafts []core.RetiredDetachedDraft) error {
		return saveTerminalDraftIn(connection, record.ID, source, 42, revision, &core.DetachedSessionDraft{
			Text:           text,
			RetiredDrafts:  retiredDrafts,
			InheritedInput: nil,
		})
	}
	dtOK(t, save(connection, "original", 2, "revisioned", nil))
	dtOK(t, save(connection, "destination", 3, "old composer", nil))
	var revisioned string
	found := false
	for _, draft := range dtMust(listDetachedDraftsAt(path, workspace.ID)) {
		if draft.Source == "original" {
			revisioned, found = draft.ID, true
			break
		}
	}
	dtTrue(t, found, "the original draft is listed")
	legacyID := dtMust(seedLegacyDetachedDraft(path, workspace.ID, &record.ID, "legacy", nil, "legacy copy"))
	dtTrue(t, legacyID != nil)
	legacy := *legacyID
	var sources []core.RetiredDetachedDraft
	for _, id := range []string{revisioned, legacy} {
		sources = append(sources, core.RetiredDetachedDraft{
			DraftID:  id,
			Revision: dtSome(dtMust(readDetachedDraftAt(path, id))).Revision,
		})
	}

	dtOK(t, save(connection, "destination", 3, "merged", slices.Clone(sources)))
	for _, source := range sources {
		dtTrue(t, dtMust(readDetachedDraftAt(path, source.DraftID)) != nil)
	}

	_, err := connection.Exec(`CREATE TEMP TRIGGER refuse_legacy_retirement BEFORE DELETE ON detached_drafts
         WHEN OLD.revision IS NULL BEGIN SELECT RAISE(ABORT, 'retirement failed'); END;`)
	dtOK(t, err)
	dtTrue(t, save(connection, "destination", 4, "merged", slices.Clone(sources)) != nil)
	for _, source := range sources {
		dtTrue(t, dtMust(readDetachedDraftAt(path, source.DraftID)) != nil)
	}
	dtTrue(t, slices.ContainsFunc(dtMust(listDetachedDraftsAt(path, workspace.ID)), func(draft core.DetachedDraft) bool {
		return draft.Source == "destination" && draft.Text == "old composer"
	}))

	_, err = connection.Exec("DROP TRIGGER refuse_legacy_retirement")
	dtOK(t, err)
	otherTerminal := dtMust(open(path))
	defer otherTerminal.Close()
	dtOK(t, save(otherTerminal, "original", 3, "newer source edit", nil))
	dtOK(t, save(connection, "destination", 4, "merged", sources))

	updatedSource := dtSome(dtMust(readDetachedDraftAt(path, revisioned)))
	dtEqual(t, updatedSource.Revision, dtPtr(int64(3)))
	dtEqual(t, updatedSource.Text, "newer source edit")
	visible := dtMust(listDetachedDraftsAt(path, workspace.ID))
	dtEqual(t, len(visible), 2)
	dtTrue(t, slices.ContainsFunc(visible, func(draft core.DetachedDraft) bool {
		return draft.Source == "destination" && draft.Text == "merged"
	}))
	dtTrue(t, dtMust(readDetachedDraftAt(path, legacy)) == nil)

	dtOK(t, save(connection, "destination", 5, "merged with newer edit", []core.RetiredDetachedDraft{{
		DraftID:  revisioned,
		Revision: updatedSource.Revision,
	}}))
	visible = dtMust(listDetachedDraftsAt(path, workspace.ID))
	dtEqual(t, len(visible), 1)
	dtEqual(t, visible[0].Text, "merged with newer edit")
	var revision int64
	dtOK(t, connection.QueryRow("SELECT revision FROM detached_drafts WHERE draft_id = ?1 AND recovered_at IS NOT NULL", revisioned).Scan(&revision))
	dtEqual(t, revision, int64(3))
	var exists bool
	dtOK(t, connection.QueryRow("SELECT EXISTS(SELECT 1 FROM detached_drafts WHERE draft_id = ?1)", legacy).Scan(&exists))
	dtTrue(t, !exists)
}

func TestMaterializedForegroundToolSettlesAfterActorReload(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "mj.sqlite3")
	const sessionID = "tool-settlement"
	record := session(sessionID, "project-1")
	dtOK(t, SaveSessionTo(path, &record))
	empty := core.MaterializedSessionEmpty(sessionID)
	dtOK(t, SaveMaterializedSessionTo(path, &empty))

	apply := func(observation core.RelayObservation) {
		t.Helper()
		current, _, err := loadMaterializedActorProjectionFrom(path, sessionID)
		dtOK(t, err)
		if current == nil {
			t.Fatal("the session has no materialized projection")
		}
		event := core.RelayEvent{
			Format:         core.RelayEventFormatV2,
			Ordinal:        current.AppliedEventOrdinal + 1,
			PreviousDigest: "",
			Digest:         "",
			RecordedAtMs:   100 + int64(current.AppliedEventOrdinal),
			CommandID:      nil,
			Observation:    observation,
		}
		event.Digest = dtMust(core.RelayEventDigest(&event))
		projected := dtMust(transcript.ProjectRelayEvent(current, &event))
		mutation := projected.Mutation
		_, err = applyProjectionPageTest(path, sessionID, func(page *ProjectionPage) (core.ProjectionApplyOutcome, error) {
			return page.Apply(event.Ordinal, event.PreviousDigest, event.Digest, &mutation)
		})
		dtOK(t, err)
	}
	apply(core.RelayObservationHarnessTurnStarted{StartedAtMs: 99})
	inProgress := acpschema.ToolCallStatusInProgress
	active := acpschema.ToolCall{ToolCallID: "active", Title: "Build", Status: &inProgress}
	apply(core.RelayObservationSessionUpdate{Update: acpschema.SessionUpdate{Kind: acpschema.SessionUpdateKindToolCall, ToolCall: &active}})
	detached := core.FallbackTerminalToolCall("detached", "Build")
	apply(core.RelayObservationSessionUpdate{Update: acpschema.SessionUpdate{Kind: acpschema.SessionUpdateKindToolCall, ToolCall: &detached}})
	type row struct {
		settled bool
		status  string
	}
	stored := func(stableID string) row {
		t.Helper()
		connection := dtRaw(t, path)
		var stored row
		dtOK(t, connection.QueryRow(
			`SELECT settled, json_extract(body_json, '$.call.status')
                 FROM materialized_transcript_items WHERE session_id=?1 AND stable_id=?2`,
			sessionID, stableID,
		).Scan(&stored.settled, &stored.status))
		return stored
	}
	dtEqual(t, stored("tool:active"), row{false, "in_progress"})
	apply(core.RelayObservationSessionRestarted{})
	dtEqual(t, stored("tool:active"), row{true, "failed"})
	dtEqual(t, stored("tool:hel-terminal:detached"), row{false, "in_progress"})
}

// mailboxTurn is a completed turn of the mailbox delivery tests: accepted
// and started one position before it completes.
func mailboxTurn(id string, ordinal uint64, outcome core.TurnOutcomeKind) core.MaterializedTurnOutcome {
	previous := ordinal - 1
	start := ordinal - 1
	return core.MaterializedTurnOutcome{
		CommandID:         id,
		AcceptedOrdinal:   &previous,
		TurnStartPosition: &start,
		CompletedOrdinal:  ordinal,
		CompletedAtMs:     int64(ordinal),
		Outcome:           outcome,
	}
}

// mailboxInsertTurn is the tests' `INSERT INTO session_turn_usage VALUES
// (?1,?2,?3,?4,?5)` of a turn.
func mailboxInsertTurn(t testing.TB, connection Queryer, verb, sessionID string, turn core.MaterializedTurnOutcome) {
	t.Helper()
	dtExec(t, connection, verb+" INTO session_turn_usage VALUES (?1,?2,?3,?4,?5)",
		sessionID, turn.CommandID, int64(turn.CompletedOrdinal), turn.TurnStartPosition, dtMust(serializeTurnOutcome(&turn)))
}

// mailboxStatusKeys is the keys of the deliveries in status, in order.
func mailboxStatusKeys(deliveries []ProjectedMailboxDelivery, status core.ProjectedMailboxStatus) []string {
	keys := []string{}
	for _, delivery := range deliveries {
		if delivery.Status == status {
			keys = append(keys, delivery.EventKey)
		}
	}
	return keys
}

// Hard-won: #1705: an unanswered mailbox wake replaced the child's earlier report.
func TestUnansweredWakeReadsPriorTurnAndAllMessageKeysFromTheStore(t *testing.T) {
	path := dtDatabase(t, "store.sqlite3")
	record := session("session-1", "project-1")
	dtOK(t, SaveSessionTo(path, &record))
	connection := dtOpen(t, path)
	for _, turn := range []core.MaterializedTurnOutcome{
		mailboxTurn("original", 3, core.TurnOutcomeKindCompleted{StopReason: "EndTurn"}),
		mailboxTurn("mailbox-wake-12345678", 6, core.TurnOutcomeKindCompleted{StopReason: core.PromptUnansweredStopReason}),
	} {
		mailboxInsertTurn(t, connection, "INSERT", "session-1", turn)
	}
	agent := core.TranscriptBodyAgent{
		Chunks:    []json.RawMessage{json.RawMessage(`{"content":{"type":"text","text":"earlier report"}}`)},
		Streaming: false,
	}
	dtExec(t, connection, "INSERT INTO materialized_transcript_items(session_id,stable_id,position,latest_content_event_ordinal,created_at_ms,last_changed_at_ms,item_kind,update_ordinal,body_json) VALUES ('session-1','answer',3,3,3,3,'agent',3,?1)",
		string(dtMust(databaseMarshalJSON(agent))))
	for _, key := range []string{"parent-1", "parent-2"} {
		dtExec(t, connection, "INSERT INTO mailbox_delivery_state(session_id,event_key,from_parent,delivery_path,carrier_command_id,updated_at_ms) VALUES ('session-1',?1,1,'wake','mailbox-wake-12345678',1)", key)
	}
	report := dtMust(LoadChildReportView(connection, "session-1"))
	if report == nil {
		t.Fatal("no report")
	}
	dtEqual(t, report.CommandID, "original")
	dtEqual(t, report.FinalMessage, dtPtr("earlier report"))
	deliveries := dtMust(LoadProjectedMailboxDeliveries(connection, "session-1"))
	dtEqual(t, mailboxStatusKeys(deliveries, core.ProjectedMailboxStatusUnanswered), []string{"parent-1", "parent-2"})
}

func TestMailboxDeliveryStateProjectsPendingUnpark(t *testing.T) {
	path := dtDatabase(t, "store.sqlite3")
	record := session("session-1", "project-1")
	dtOK(t, SaveSessionTo(path, &record))
	connection := dtOpen(t, path)
	dtExec(t, connection, `INSERT INTO mailbox_outbox(event_key,target_session_id,event_json,wake,unpark,created_at,accepted_at) VALUES
		('pending','session-1','{"created_at_ms":1}',1,1,'now',NULL),
		('quiet','session-1','{"created_at_ms":1}',1,0,'now',NULL),
		('accepted','session-1','{"created_at_ms":1}',1,1,'now','later'),
		('merged','session-1','{"created_at_ms":1}',1,1,'now',NULL)`)
	dtExec(t, connection, `INSERT INTO mailbox_delivery_state(session_id,event_key,from_parent,delivery_path,carrier_command_id,updated_at_ms)
		VALUES ('session-1','merged',0,'wake','prompt',1)`)
	wakes := map[string]bool{}
	for _, delivery := range dtMust(LoadProjectedMailboxDeliveries(connection, record.ID)) {
		wakes[delivery.EventKey] = delivery.WakesRecipient
	}
	dtEqual(t, wakes, map[string]bool{"pending": true, "quiet": false, "accepted": false, "merged": true})
}

func TestMailboxDeliveryStateReplayReplacementAndLargeOutbox(t *testing.T) {
	path := dtDatabase(t, "store.sqlite3")
	record := session("session-1", "project-1")
	dtOK(t, SaveSessionTo(path, &record))
	keys := make([]string, 0, 600)
	for i := range 600 {
		keys = append(keys, fmt.Sprintf("key-%d", i))
	}
	sender := "sender"
	facts := make([]core.MaterializedMailboxDeliveryEvent, 0, len(keys)+1)
	for _, key := range keys {
		facts = append(facts, core.MaterializedMailboxDeliveryEventAccepted{
			EventKey:        key,
			SenderSessionID: &sender,
			FromParent:      false,
			Ordinal:         1,
		})
	}
	facts = append(facts, core.MaterializedMailboxDeliveryEventClaimedByCommand{
		EventKeys:        slices.Clone(keys),
		CarrierCommandID: "old-wake",
		Path:             core.ProjectedMailboxPathWake,
		Ordinal:          1,
	})
	mutation := core.MaterializedSessionMutation{MailboxDeliveries: facts}
	_, aborted := applyProjectionPageTest(path, "session-1", func(page *ProjectionPage) (core.ProjectionApplyOutcome, error) {
		if _, err := page.Apply(1, core.RelayEventGenesisDigest, EventDigest(1), &mutation); err != nil {
			return 0, err
		}
		return page.Apply(3, EventDigest(1), EventDigest(3), &core.MaterializedSessionMutation{})
	})
	_ = dtErr(t, aborted)
	connection := dtOpen(t, path)
	dtEqual(t, dtQuery[int64](t, connection, "SELECT count(*) FROM mailbox_delivery_state"), int64(0))
	connection.Close()
	apply := func() (core.ProjectionApplyOutcome, error) {
		return applyProjectionEventTest(path, "session-1", 1, core.RelayEventGenesisDigest, EventDigest(1), &mutation)
	}
	dtEqual(t, dtMust(apply()), core.ProjectionApplyOutcomeApplied)
	dtEqual(t, dtMust(apply()), core.ProjectionApplyOutcomeAlreadyApplied)
	connection = dtOpen(t, path)
	for i := range 70 {
		event := core.MailboxEvent{
			Key:         fmt.Sprintf("outbox-%d", i),
			Source:      "parent",
			Wake:        true,
			CreatedAtMs: 1,
			Body:        core.MailboxEventBodyParentMessage{Text: "message"},
		}
		var acceptedAt *string
		if i%2 == 0 {
			acceptedAt = dtPtr("now")
		}
		dtExec(t, connection, "INSERT INTO mailbox_outbox(event_key,target_session_id,event_json,wake,created_at,accepted_at) VALUES (?1,'session-1',?2,1,'now',?3)",
			event.Key, string(dtMust(databaseMarshalJSON(event))), acceptedAt)
	}
	for _, key := range []string{"outbox-0", "outbox-1", "outbox-3"} {
		dtExec(t, connection, "INSERT INTO mailbox_delivery_state(session_id,event_key,from_parent,updated_at_ms) VALUES ('session-1',?1,1,1)", key)
	}
	dtExec(t, connection, "UPDATE mailbox_outbox SET failure='fixture failure' WHERE event_key='outbox-3'")
	deliveries := dtMust(LoadProjectedMailboxDeliveries(connection, "session-1"))
	for _, expected := range []struct {
		key    string
		status core.ProjectedMailboxStatus
	}{
		{"outbox-0", core.ProjectedMailboxStatusUnknown},
		{"outbox-1", core.ProjectedMailboxStatusQueued},
		{"outbox-3", core.ProjectedMailboxStatusFailed},
	} {
		index := slices.IndexFunc(deliveries, func(delivery ProjectedMailboxDelivery) bool { return delivery.EventKey == expected.key })
		if index < 0 {
			t.Fatalf("%s: no delivery", expected.key)
		}
		dtEqual(t, deliveries[index].Status, expected.status)
	}
	dtEqual(t, len(deliveries), 670)
	dtEqual(t, len(mailboxStatusKeys(deliveries, core.ProjectedMailboxStatusSent)), 600)
	dtEqual(t, len(mailboxStatusKeys(deliveries, core.ProjectedMailboxStatusUnknown)), 35)
	dtEqual(t, len(mailboxStatusKeys(deliveries, core.ProjectedMailboxStatusQueued)), 34)
	// A create retry resets the projection frontier but retains its lineage.
	dtExec(t, connection, "UPDATE materialized_sessions SET applied_event_ordinal=0, applied_event_digest=?2 WHERE session_id=?1", "session-1", core.RelayEventGenesisDigest)
	connection.Close()
	redelivery := core.MaterializedSessionMutation{MailboxDeliveries: []core.MaterializedMailboxDeliveryEvent{
		core.MaterializedMailboxDeliveryEventClaimedByCommand{
			EventKeys:        []string{keys[0]},
			CarrierCommandID: "new-wake",
			Path:             core.ProjectedMailboxPathWake,
			Ordinal:          1,
		},
	}}
	dtMust(applyProjectionEventTest(path, "session-1", 1, core.RelayEventGenesisDigest, EventDigest(1), &redelivery))
	connection = dtOpen(t, path)
	deliveries = dtMust(LoadProjectedMailboxDeliveries(connection, "session-1"))
	index := slices.IndexFunc(deliveries, func(delivery ProjectedMailboxDelivery) bool { return delivery.EventKey == keys[0] })
	if index < 0 {
		t.Fatal("the redelivered key is gone")
	}
	dtEqual(t, deliveries[index].CarrierCommandID, dtPtr("new-wake"))
	dtEqual(t, deliveries[index].SenderSessionID, dtPtr("sender"))
	dtEqual(t, len(deliveries), 670)
}

func TestMailboxDeliveryStateTurnHandbacksAndReportOrder(t *testing.T) {
	path := dtDatabase(t, "store.sqlite3")
	_, child := subagentPair(t, path)
	wake := "mailbox-wake-12345678"
	connection := dtOpen(t, path)
	completed := func(reason string) core.TurnOutcomeKind { return core.TurnOutcomeKindCompleted{StopReason: reason} }
	for _, turn := range []core.MaterializedTurnOutcome{
		mailboxTurn("initial-prompt", 2, completed("EndTurn")),
		mailboxTurn(wake, 4, completed(core.PromptUnansweredStopReason)),
		mailboxTurn("newer-prompt", 6, completed("EndTurn")),
	} {
		mailboxInsertTurn(t, connection, "INSERT", child.ID, turn)
	}
	connection.Close()
	delivery := core.MaterializedSessionMutation{MailboxDeliveries: []core.MaterializedMailboxDeliveryEvent{
		core.MaterializedMailboxDeliveryEventClaimedByCommand{
			EventKeys:        []string{"wake-key"},
			CarrierCommandID: wake,
			Path:             core.ProjectedMailboxPathWake,
			Ordinal:          1,
		},
	}}
	dtMust(applyProjectionEventTest(path, child.ID, 1, core.RelayEventGenesisDigest, EventDigest(1), &delivery))
	report := func(commandID, message string, recordedAtMs int64) *core.SubagentHandback {
		return &core.SubagentHandback{CommandID: commandID, Message: message, RecordedAtMs: recordedAtMs}
	}
	dtTrue(t, dtMust(recordSubagentHandbackTo(path, child.ID, report("newer-prompt", "new", 1))))
	dtTrue(t, dtMust(recordSubagentHandbackTo(path, child.ID, report(wake, "old", 99))))
	dtTrue(t, !dtMust(recordSubagentHandbackTo(path, child.ID, report(wake, "duplicate", 100))))
	stored := dtMust(loadSubagentReportFrom(path, child.ID))
	dtEqual(t, dtSome(stored.Handback).Message, "new")
	connection = dtOpen(t, path)
	dtEqual(t, dtMust(LoadProjectedMailboxDeliveries(connection, child.ID))[0].Status, core.ProjectedMailboxStatusAcknowledged)
	view := dtMust(LoadChildReportView(connection, child.ID))
	if view == nil {
		t.Fatal("no report")
	}
	dtEqual(t, view.FinalMessage, dtPtr("new"))
}

func TestChildReportViewSkipsUnansweredAndInterruptedWakesButKeepsOrdinaryFailures(t *testing.T) {
	path := dtDatabase(t, "store.sqlite3")
	record := session("session-1", "project-1")
	dtOK(t, SaveSessionTo(path, &record))
	connection := dtOpen(t, path)
	complete := func(stopReason string) core.TurnOutcomeKind {
		return core.TurnOutcomeKindCompleted{StopReason: stopReason}
	}
	put := func(turn core.MaterializedTurnOutcome) {
		t.Helper()
		mailboxInsertTurn(t, connection, "INSERT OR REPLACE", "session-1", turn)
	}
	view := func() *ChildReportView {
		t.Helper()
		found := dtMust(LoadChildReportView(connection, "session-1"))
		if found == nil {
			t.Fatal("no report")
		}
		return found
	}
	put(mailboxTurn("ordinary-prompt", 2, complete("EndTurn")))
	put(mailboxTurn("mailbox-wake-12345678", 4, complete(core.PromptUnansweredStopReason)))
	put(mailboxTurn("mailbox-wake-87654321", 6, core.TurnOutcomeKindInterrupted{Message: "worker restarted", Reason: nil}))
	dtEqual(t, view().CommandID, "ordinary-prompt")
	dtExec(t, connection, "INSERT INTO subagent_handbacks(child_session_id,handback_command_id,handback_message,handback_recorded_at_ms) VALUES ('session-1','mailbox-wake-12345678','legacy answer',1)")
	legacy := view()
	dtEqual(t, legacy.CommandID, "mailbox-wake-12345678")
	dtEqual(t, legacy.FinalMessage, dtPtr("legacy answer"))
	put(mailboxTurn("ordinary-failure", 8, core.TurnOutcomeKindRejected{Message: "error", Reason: nil}))
	failure := view()
	dtEqual(t, failure.CommandID, "ordinary-failure")
	if failure.FinalMessage != nil {
		t.Fatalf("final message %q", *failure.FinalMessage)
	}
	put(mailboxTurn("thought-only", 10, complete("EndTurn")))
	thought := core.TranscriptBodyThought{
		Chunks:    []json.RawMessage{json.RawMessage(`{"content":{"type":"text","text":"thinking"}}`)},
		Streaming: false,
	}
	dtExec(t, connection, "INSERT INTO materialized_transcript_items(session_id,stable_id,position,created_at_ms,last_changed_at_ms,item_kind,body_json) VALUES ('session-1','thought',10,10,10,'thought',?1)",
		string(dtMust(databaseMarshalJSON(thought))))
	thoughtOnly := view()
	dtEqual(t, thoughtOnly.CommandID, "thought-only")
	if thoughtOnly.FinalMessage != nil {
		t.Fatalf("final message %q", *thoughtOnly.FinalMessage)
	}
}

func TestSessionHandbackTurnOrderIncludesUnprojectedCurrentTurn(t *testing.T) {
	directory := t.TempDir()
	for _, test := range []struct {
		name          string
		olderFirst    bool
		completeNewer bool
	}{
		{"ahead", true, false},
		{"late-unprojected", false, false},
		{"late-completed", false, true},
	} {
		path := filepath.Join(directory, test.name+".sqlite3")
		_, child := subagentPair(t, path)
		connection := dtOpen(t, path)
		insert := func(id string, ordinal uint64) {
			t.Helper()
			mailboxInsertTurn(t, connection, "INSERT", child.ID, mailboxTurn(id, ordinal, core.TurnOutcomeKindCompleted{StopReason: "EndTurn"}))
		}
		insert("older-turn", 2)
		if test.completeNewer {
			insert("newer-turn", 4)
		}
		connection.Close()
		handback := func(commandID, message string) *core.SubagentHandback {
			return &core.SubagentHandback{CommandID: commandID, Message: message, RecordedAtMs: 1}
		}
		if test.olderFirst {
			dtTrue(t, dtMust(recordSubagentHandbackTo(path, child.ID, handback("older-turn", "old"))))
		}
		dtTrue(t, dtMust(recordSubagentHandbackTo(path, child.ID, handback("newer-turn", "new"))))
		if !test.olderFirst {
			dtTrue(t, dtMust(recordSubagentHandbackTo(path, child.ID, handback("older-turn", "old"))))
		}
		stored := dtMust(loadSubagentReportFrom(path, child.ID))
		dtEqual(t, dtSome(stored.Handback).Message, "new", test.name)
	}
}

func TestMailboxDeliveryStateDerivesTurnOutcomesAndExplicitAcknowledgements(t *testing.T) {
	path := dtDatabase(t, "store.sqlite3")
	record := session("session-1", "project-1")
	dtOK(t, SaveSessionTo(path, &record))
	connection := dtOpen(t, path)
	for _, turn := range []core.MaterializedTurnOutcome{
		mailboxTurn("empty", 2, core.TurnOutcomeKindCompleted{StopReason: core.PromptUnansweredStopReason}),
		mailboxTurn("success", 4, core.TurnOutcomeKindCompleted{StopReason: "EndTurn"}),
		mailboxTurn("failure", 6, core.TurnOutcomeKindRejected{Message: "provider failed", Reason: nil}),
		mailboxTurn("interrupted", 8, core.TurnOutcomeKindInterrupted{Message: "worker lost", Reason: nil}),
	} {
		mailboxInsertTurn(t, connection, "INSERT", "session-1", turn)
	}
	connection.Close()
	facts := []core.MaterializedMailboxDeliveryEvent{
		core.MaterializedMailboxDeliveryEventAccepted{EventKey: "accepted", SenderSessionID: nil, FromParent: true, Ordinal: 1},
		core.MaterializedMailboxDeliveryEventExplicitlyAcknowledged{EventKeys: []string{"hook"}, Path: core.ProjectedMailboxPathToolHook, Ordinal: 1},
		core.MaterializedMailboxDeliveryEventExplicitlyAcknowledged{EventKeys: []string{"toolhook"}, Path: core.ProjectedMailboxPathToolHook, Ordinal: 1},
		core.MaterializedMailboxDeliveryEventExplicitlyAcknowledged{EventKeys: []string{"steering"}, Path: core.ProjectedMailboxPathSteering, Ordinal: 1},
	}
	for _, id := range []string{"empty", "success", "failure", "interrupted", "inflight"} {
		facts = append(facts, core.MaterializedMailboxDeliveryEventClaimedByCommand{
			EventKeys:        []string{id},
			CarrierCommandID: id,
			Path:             core.ProjectedMailboxPathPrompt,
			Ordinal:          1,
		})
	}
	facts = append(facts, core.MaterializedMailboxDeliveryEventClaimedByCommand{
		EventKeys:        []string{"hook"},
		CarrierCommandID: "inflight",
		Path:             core.ProjectedMailboxPathWake,
		Ordinal:          1,
	})
	dtMust(applyProjectionEventTest(path, "session-1", 1, core.RelayEventGenesisDigest, EventDigest(1),
		&core.MaterializedSessionMutation{MailboxDeliveries: facts}))
	connection = dtOpen(t, path)
	byKey := map[string]ProjectedMailboxDelivery{}
	for _, delivery := range dtMust(LoadProjectedMailboxDeliveries(connection, "session-1")) {
		byKey[delivery.EventKey] = delivery
	}
	at := func(key string) ProjectedMailboxDelivery {
		t.Helper()
		delivery, ok := byKey[key]
		if !ok {
			t.Fatalf("no delivery %q", key)
		}
		return delivery
	}
	for _, entry := range []struct {
		key    string
		status core.ProjectedMailboxStatus
	}{
		{"accepted", core.ProjectedMailboxStatusAccepted},
		{"empty", core.ProjectedMailboxStatusUnanswered},
		{"success", core.ProjectedMailboxStatusAcknowledged},
		{"failure", core.ProjectedMailboxStatusFailed},
		{"interrupted", core.ProjectedMailboxStatusUnknown},
		{"inflight", core.ProjectedMailboxStatusSent},
		{"hook", core.ProjectedMailboxStatusAcknowledged},
		{"toolhook", core.ProjectedMailboxStatusAcknowledged},
		{"steering", core.ProjectedMailboxStatusAcknowledged},
	} {
		dtEqual(t, at(entry.key).Status, entry.status, entry.key)
	}
	dtEqual(t, at("hook").DeliveryPath, dtPtr(core.ProjectedMailboxPathWake))
	dtEqual(t, at("toolhook").DeliveryPath, dtPtr(core.ProjectedMailboxPathToolHook))
	dtEqual(t, at("steering").DeliveryPath, dtPtr(core.ProjectedMailboxPathSteering))
	dtEqual(t, at("failure").Reason, dtPtr("provider failed"))
}

// #1916: a recovered wake still exposed the original quota failure to the parent.
func TestMailboxDeliveryStateFollowsQuotaRetries(t *testing.T) {
	unanswered := core.TurnOutcomeKindCompleted{StopReason: core.PromptUnansweredStopReason}
	for _, tc := range []struct {
		name             string
		stops            int
		interruptAttempt int // One-based, zero for no interruption.
		outcome          core.TurnOutcomeKind
		status           core.ProjectedMailboxStatus
		reason           *string
	}{
		{"retry succeeds", 1, 0, core.TurnOutcomeKindCompleted{StopReason: "EndTurn"}, core.ProjectedMailboxStatusAcknowledged, nil},
		{"second retry fails", 2, 3, core.TurnOutcomeKindRejected{Message: "provider failed"}, core.ProjectedMailboxStatusFailed, dtPtr("provider failed")},
		{"interrupted wake then unanswered retry", 1, 1, unanswered, core.ProjectedMailboxStatusUnknown, nil},
		{"unanswered retry without interruption", 1, 0, unanswered, core.ProjectedMailboxStatusUnanswered, nil},
		{"interrupted retry then unanswered second retry", 2, 2, unanswered, core.ProjectedMailboxStatusUnknown, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := dtDatabase(t, "store.sqlite3")
			_, child := subagentPair(t, path)
			const key = "subagent-message-12345678"
			command := "mailbox-wake-12345678"
			mutation := core.MaterializedSessionMutation{MailboxDeliveries: []core.MaterializedMailboxDeliveryEvent{
				core.MaterializedMailboxDeliveryEventAccepted{EventKey: key, FromParent: true, Ordinal: 1},
				core.MaterializedMailboxDeliveryEventClaimedByCommand{
					EventKeys:        []string{key},
					CarrierCommandID: command,
					Path:             core.ProjectedMailboxPathWake,
					Ordinal:          1,
				},
			}}
			dtMust(applyProjectionEventTest(path, child.ID, 1, core.RelayEventGenesisDigest, EventDigest(1), &mutation))
			connection := dtOpen(t, path)
			check := func(status core.ProjectedMailboxStatus, reason *string) {
				t.Helper()
				delivery := dtMust(LoadProjectedMailboxDeliveries(connection, child.ID))[0]
				dtEqual(t, delivery.EventKey, key)
				if delivery.Status != status || !reflect.DeepEqual(delivery.Reason, reason) {
					t.Errorf("delivery = %s (%s), want %s (%s)", delivery.Status, dtShow(delivery.Reason), status, dtShow(reason))
				}
			}
			ordinal := uint64(4)
			for attempt := 1; ; attempt++ {
				if attempt == tc.interruptAttempt {
					interrupted := core.TurnOutcomeKindInterrupted{Message: "worker restarted", Reason: dtPtr(core.OutcomeReasonWorkerRestarted)}
					mailboxInsertTurn(t, connection, "INSERT", child.ID, mailboxTurn(command, ordinal, interrupted))
					check(core.ProjectedMailboxStatusUnknown, nil)
					command = core.RestartContinuationID(command)
					ordinal += 2
				}
				if attempt > tc.stops {
					break
				}
				turn := mailboxTurn(command, ordinal, core.TurnOutcomeKindCompleted{StopReason: core.QuotaStopReason})
				turn.Diagnostic = &core.TurnDiagnostic{Message: "You've hit your weekly limit · resets Dec 9, 11pm (UTC)", Code: dtPtr("usageLimitExceeded")}
				mailboxInsertTurn(t, connection, "INSERT", child.ID, turn)
				check(core.ProjectedMailboxStatusFailed, &turn.Diagnostic.Message)

				// Only a retry carrying this completion ordinal answers the wake.
				command = core.GeneratedPromptQuotaRetry.CommandID(ordinal)
				if attempt == 1 {
					ordinal += 2
					mailboxInsertTurn(t, connection, "INSERT", child.ID, mailboxTurn("unrelated", ordinal, core.TurnOutcomeKindCompleted{StopReason: "EndTurn"}))
					check(core.ProjectedMailboxStatusFailed, &turn.Diagnostic.Message)
				}
				ordinal += 2
				dtOK(t, replaceMaterializedQueuedPromptsIn(path, child.ID, []core.MaterializedQueuedPrompt{{
					CommandID: command, Kind: core.QueuedCommandKindPrompt{}, Content: []any{},
					QueuedAtMs: int64(ordinal - 1), AcceptedOrdinal: dtPtr(ordinal - 1),
				}}))
				check(core.ProjectedMailboxStatusSent, nil)
				dtOK(t, replaceMaterializedQueuedPromptsIn(path, child.ID, nil))
			}
			mailboxInsertTurn(t, connection, "INSERT", child.ID, mailboxTurn(command, ordinal, tc.outcome))
			check(tc.status, tc.reason)
		})
	}
}

func TestMailboxDeliveryStateSurvivesCheckpointProjectionReplacement(t *testing.T) {
	path := dtDatabase(t, "store.sqlite3")
	record := session("session-1", "project-1")
	dtOK(t, SaveSessionTo(path, &record))
	wake := "mailbox-wake-12345678"
	queued := []core.MaterializedQueuedPrompt{{
		CommandID:       wake,
		Kind:            core.QueuedCommandKindPrompt{},
		Content:         []any{},
		QueuedAtMs:      1,
		AcceptedOrdinal: dtPtr(uint64(1)),
	}}
	mutation := core.MaterializedSessionMutation{
		MailboxDeliveries: []core.MaterializedMailboxDeliveryEvent{
			core.MaterializedMailboxDeliveryEventAccepted{EventKey: "key", SenderSessionID: nil, FromParent: true, Ordinal: 1},
			core.MaterializedMailboxDeliveryEventClaimedByCommand{
				EventKeys:        []string{"key"},
				CarrierCommandID: wake,
				Path:             core.ProjectedMailboxPathWake,
				Ordinal:          1,
			},
		},
		QueuedPrompts: &queued,
	}
	dtMust(applyProjectionEventTest(path, "session-1", 1, core.RelayEventGenesisDigest, EventDigest(1), &mutation))
	snapshot := dtMust(LoadMaterializedSessionFrom(path, "session-1"))
	if snapshot == nil {
		t.Fatal("no projection")
	}
	canonical := dtMust(transcript.CanonicalSessionFromMaterialized(snapshot))
	archiveBytes := dtMust(json.Marshal(canonical))
	var restoredArchive core.CanonicalSessionSnapshot
	dtOK(t, json.Unmarshal(archiveBytes, &restoredArchive))
	restored := dtMust(transcript.MaterializedSessionFromCanonical("session-1", &restoredArchive))
	dtEqual(t, restored.QueuedPrompts[0].CommandID, wake)
	dtOK(t, SaveMaterializedSessionTo(path, &restored))
	connection := dtOpen(t, path)
	deliveries := dtMust(LoadProjectedMailboxDeliveries(connection, "session-1"))
	if len(deliveries) == 0 {
		t.Fatal("no delivery")
	}
	delivery := deliveries[len(deliveries)-1]
	dtEqual(t, delivery.CarrierCommandID, dtPtr(wake))
	dtEqual(t, delivery.Status, core.ProjectedMailboxStatusSent)
}

func TestSessionHandbackPreservesPre168AnswerWhenLatestIsReplaced(t *testing.T) {
	path := dtDatabase(t, "store.sqlite3")
	_, child := subagentPair(t, path)
	connection := dtOpen(t, path)
	dtExec(t, connection, "INSERT INTO subagent_handbacks(child_session_id,handback_command_id,handback_message,handback_recorded_at_ms) VALUES (?1,'mailbox-wake-12345678','legacy',1)", child.ID)
	connection.Close()
	next := core.SubagentHandback{CommandID: "next-turn", Message: "new", RecordedAtMs: 2}
	dtTrue(t, dtMust(recordSubagentHandbackTo(path, child.ID, &next)))
	connection = dtOpen(t, path)
	dtEqual(t, dtQuery[string](t, connection, "SELECT message FROM subagent_turn_handbacks WHERE session_id=?1 AND root_command_id='mailbox-wake-12345678'", child.ID), "legacy")
	connection.Close()
	duplicate := core.SubagentHandback{CommandID: "mailbox-wake-12345678", Message: "duplicate", RecordedAtMs: 3}
	dtTrue(t, !dtMust(recordSubagentHandbackTo(path, child.ID, &duplicate)))
}

func TestChildReportViewUsesSeededLatestTurnWithoutUsageHistory(t *testing.T) {
	path := dtDatabase(t, "store.sqlite3")
	record := session("session-1", "project-1")
	dtOK(t, SaveSessionTo(path, &record))
	projection := dtMust(LoadMaterializedSessionFrom(path, "session-1"))
	if projection == nil {
		t.Fatal("no projection")
	}
	one := uint64(1)
	projection.LastTurnOutcome = &core.MaterializedTurnOutcome{
		CommandID:         "ordinary-turn",
		AcceptedOrdinal:   &one,
		TurnStartPosition: &one,
		CompletedOrdinal:  2,
		CompletedAtMs:     2,
		Outcome:           core.TurnOutcomeKindRejected{Message: "failed", Reason: nil},
	}
	projection.AppliedEventOrdinal = 2
	projection.AppliedEventDigest = EventDigest(2)
	dtOK(t, SaveMaterializedSessionTo(path, projection))
	view := dtMust(ChildReportViewFrom(path, "session-1"))
	if view == nil {
		t.Fatal("no report")
	}
	dtEqual(t, view.CommandID, "ordinary-turn")
	if _, ok := view.Outcome.(core.TurnOutcomeKindRejected); !ok {
		t.Fatalf("outcome %#v", view.Outcome)
	}
}

func TestMailboxDeliveryStateInterruptedWakeWithEmptyRestartIsUnknown(t *testing.T) {
	path := dtDatabase(t, "store.sqlite3")
	record := session("session-1", "project-1")
	dtOK(t, SaveSessionTo(path, &record))
	root := "mailbox-wake-12345678"
	continuation := core.RestartContinuationID(root)
	connection := dtOpen(t, path)
	unansweredRoot := "mailbox-wake-87654321"
	unansweredContinuation := core.RestartContinuationID(unansweredRoot)
	unansweredEarlier2 := core.RestartContinuationID(unansweredContinuation)
	unansweredEarlier3 := core.RestartContinuationID(unansweredEarlier2)
	restarted := core.OutcomeReasonWorkerRestarted
	for _, turn := range []core.MaterializedTurnOutcome{
		mailboxTurn("ordinary-prompt", 2, core.TurnOutcomeKindCompleted{StopReason: "EndTurn"}),
		mailboxTurn(root, 4, core.TurnOutcomeKindInterrupted{Message: "worker restarted", Reason: &restarted}),
		mailboxTurn(continuation, 6, core.TurnOutcomeKindCompleted{StopReason: core.PromptUnansweredStopReason}),
		// The same root with two older attempts is still an unanswered
		// turn: neither earlier attempt was interrupted or cancelled.
		mailboxTurn(unansweredEarlier2, 7, core.TurnOutcomeKindCompleted{StopReason: core.PromptUnansweredStopReason}),
		mailboxTurn(unansweredEarlier3, 8, core.TurnOutcomeKindCompleted{StopReason: core.PromptUnansweredStopReason}),
		mailboxTurn(unansweredContinuation, 10, core.TurnOutcomeKindCompleted{StopReason: core.PromptUnansweredStopReason}),
	} {
		mailboxInsertTurn(t, connection, "INSERT", "session-1", turn)
	}
	connection.Close()
	mutation := core.MaterializedSessionMutation{MailboxDeliveries: []core.MaterializedMailboxDeliveryEvent{
		core.MaterializedMailboxDeliveryEventClaimedByCommand{
			EventKeys:        []string{"key"},
			CarrierCommandID: root,
			Path:             core.ProjectedMailboxPathWake,
			Ordinal:          1,
		},
	}}
	dtMust(applyProjectionEventTest(path, "session-1", 1, core.RelayEventGenesisDigest, EventDigest(1), &mutation))
	mutation = core.MaterializedSessionMutation{MailboxDeliveries: []core.MaterializedMailboxDeliveryEvent{
		core.MaterializedMailboxDeliveryEventClaimedByCommand{
			EventKeys:        []string{"key-2"},
			CarrierCommandID: unansweredRoot,
			Path:             core.ProjectedMailboxPathWake,
			Ordinal:          2,
		},
	}}
	dtMust(applyProjectionEventTest(path, "session-1", 2, EventDigest(1), EventDigest(2), &mutation))
	connection = dtOpen(t, path)
	deliveries := dtMust(LoadProjectedMailboxDeliveries(connection, "session-1"))
	status := func(key string) core.ProjectedMailboxStatus {
		t.Helper()
		index := slices.IndexFunc(deliveries, func(delivery ProjectedMailboxDelivery) bool { return delivery.EventKey == key })
		if index < 0 {
			t.Fatalf("no delivery %s", key)
		}
		return deliveries[index].Status
	}
	dtEqual(t, status("key"), core.ProjectedMailboxStatusUnknown)
	dtEqual(t, status("key-2"), core.ProjectedMailboxStatusUnanswered)
	view := dtMust(LoadChildReportView(connection, "session-1"))
	if view == nil {
		t.Fatal("no report")
	}
	dtEqual(t, view.CommandID, "ordinary-prompt")
}

func TestMailboxDeliveryStateProjectsWorkerOriginWakeWithoutOutbox(t *testing.T) {
	path := dtDatabase(t, "store.sqlite3")
	record := session("session-1", "project-1")
	dtOK(t, SaveSessionTo(path, &record))
	projection := core.MaterializedSessionEmpty("session-1")
	wake := "mailbox-wake-12345678"
	message := core.MailboxEvent{
		Key:         "worker-origin",
		Source:      "session_message",
		Wake:        true,
		CreatedAtMs: 1,
		Body: core.MailboxEventBodySessionMessage{
			From: core.Sender{Type: core.SenderSession, ID: "peer-id", Title: "peer"},
			Text: "not stored in the sidecar",
		},
	}
	event := core.RelayEvent{
		Format:         core.RelayEventFormatV1,
		Ordinal:        1,
		PreviousDigest: core.RelayEventGenesisDigest,
		Digest:         "",
		RecordedAtMs:   1,
		CommandID:      nil,
		Observation: core.RelayObservationCommandQueued{
			CommandID:     wake,
			Command:       core.RelayCommandMailboxWake{Events: []core.MailboxEvent{message}},
			CreatedAtMs:   1,
			InsertAtFront: false,
		},
	}
	event.Digest = dtMust(core.RelayEventDigest(&event))
	mutation := dtMust(transcript.ProjectRelayEvent(&projection, &event)).Mutation
	dtMust(applyProjectionEventTest(path, "session-1", 1, event.PreviousDigest, event.Digest, &mutation))
	connection := dtOpen(t, path)
	dtEqual(t, dtQuery[int64](t, connection, "SELECT count(*) FROM mailbox_outbox WHERE target_session_id='session-1'"), int64(0))
	deliveries := dtMust(LoadProjectedMailboxDeliveries(connection, "session-1"))
	if len(deliveries) == 0 {
		t.Fatal("no delivery")
	}
	delivery := deliveries[len(deliveries)-1]
	dtEqual(t, delivery.EventKey, "worker-origin")
	dtEqual(t, delivery.SenderSessionID, dtPtr("peer-id"))
	dtTrue(t, !delivery.FromParent)
	dtEqual(t, delivery.DeliveryPath, dtPtr(core.ProjectedMailboxPathWake))
	dtEqual(t, delivery.Status, core.ProjectedMailboxStatusSent)
}

func TestMailboxDeliveryStateClearDiscardsOnlyPendingAndAllowsNewClaims(t *testing.T) {
	path := dtDatabase(t, "store.sqlite3")
	record := session("session-1", "project-1")
	dtOK(t, SaveSessionTo(path, &record))
	accepted := func(key string, ordinal uint64) core.MaterializedMailboxDeliveryEvent {
		return core.MaterializedMailboxDeliveryEventAccepted{EventKey: key, SenderSessionID: nil, FromParent: true, Ordinal: ordinal}
	}
	apply := func(ordinal uint64, mutation core.MaterializedSessionMutation) {
		t.Helper()
		previous := core.RelayEventGenesisDigest
		if ordinal != 1 {
			previous = EventDigest(ordinal - 1)
		}
		dtMust(applyProjectionEventTest(path, "session-1", ordinal, previous, EventDigest(ordinal), &mutation))
	}
	apply(1, core.MaterializedSessionMutation{MailboxDeliveries: []core.MaterializedMailboxDeliveryEvent{
		accepted("pending", 1),
		accepted("claimed", 1),
		accepted("acknowledged", 1),
		accepted("redelivered-claim", 1),
		accepted("redelivered-ack", 1),
		accepted("redelivered-unclaimed", 1),
		core.MaterializedMailboxDeliveryEventClaimedByCommand{
			EventKeys:        []string{"claimed"},
			CarrierCommandID: "prompt",
			Path:             core.ProjectedMailboxPathPrompt,
			Ordinal:          1,
		},
		core.MaterializedMailboxDeliveryEventExplicitlyAcknowledged{
			EventKeys: []string{"acknowledged"},
			Path:      core.ProjectedMailboxPathToolHook,
			Ordinal:   1,
		},
	}})
	apply(2, core.MaterializedSessionMutation{ClearMailbox: true})
	apply(3, core.MaterializedSessionMutation{MailboxDeliveries: []core.MaterializedMailboxDeliveryEvent{
		accepted("new", 3),
		accepted("redelivered-claim", 3),
		accepted("redelivered-unclaimed", 3),
		core.MaterializedMailboxDeliveryEventClaimedByCommand{
			EventKeys:        []string{"redelivered-claim"},
			CarrierCommandID: "new-prompt",
			Path:             core.ProjectedMailboxPathPrompt,
			Ordinal:          3,
		},
		core.MaterializedMailboxDeliveryEventExplicitlyAcknowledged{
			EventKeys: []string{"redelivered-ack"},
			Path:      core.ProjectedMailboxPathToolHook,
			Ordinal:   3,
		},
	}})
	connection := dtOpen(t, path)
	// Replaying an old reset must not discard acceptances after that reset.
	dtOK(t, clearMailboxWith(connection, "session-1", 2))
	rows := map[string]ProjectedMailboxDelivery{}
	for _, row := range dtMust(LoadProjectedMailboxDeliveries(connection, "session-1")) {
		rows[row.EventKey] = row
	}
	at := func(key string) ProjectedMailboxDelivery {
		t.Helper()
		row, ok := rows[key]
		if !ok {
			t.Fatalf("no delivery %q", key)
		}
		return row
	}
	dtEqual(t, at("pending").Status, core.ProjectedMailboxStatusFailed)
	dtEqual(t, at("pending").Reason, dtPtr(MailboxClearedReason))
	dtEqual(t, at("claimed").Status, core.ProjectedMailboxStatusSent)
	dtEqual(t, at("acknowledged").Status, core.ProjectedMailboxStatusAcknowledged)
	dtEqual(t, at("new").Status, core.ProjectedMailboxStatusAccepted)
	dtEqual(t, at("redelivered-unclaimed").Status, core.ProjectedMailboxStatusFailed)
	dtEqual(t, at("redelivered-claim").Status, core.ProjectedMailboxStatusSent)
	dtEqual(t, at("redelivered-ack").Status, core.ProjectedMailboxStatusAcknowledged)
	for _, key := range []string{"claimed", "acknowledged", "new", "redelivered-claim", "redelivered-ack"} {
		reason := dtQuery[*string](t, connection, "SELECT discarded_reason FROM mailbox_delivery_state WHERE session_id='session-1' AND event_key=?1", key)
		if reason != nil {
			t.Fatalf("%s: discarded %q", key, *reason)
		}
	}
}

func TestMailboxDeliveryStateRecoversPreUpgradeOutboxAttribution(t *testing.T) {
	path := dtDatabase(t, "store.sqlite3")
	record := session("session-1", "project-1")
	dtOK(t, SaveSessionTo(path, &record))
	connection := dtOpen(t, path)
	for _, entry := range []struct {
		key    string
		parent bool
	}{
		{"parent-prompt", true},
		{"parent-hook", true},
		{"peer-prompt", false},
		{"peer-hook", false},
	} {
		event := core.MailboxEvent{
			Key:         entry.key,
			Source:      "fixture",
			Wake:        true,
			CreatedAtMs: 1,
		}
		if entry.parent {
			event.Body = core.MailboxEventBodyParentMessage{Text: "parent"}
		} else {
			event.Body = core.MailboxEventBodySessionMessage{
				From: core.Sender{Type: core.SenderSession, ID: "peer", Title: "Peer"},
				Text: "peer",
			}
		}
		dtExec(t, connection, "INSERT INTO mailbox_outbox(event_key,target_session_id,event_json,wake,created_at,accepted_at,accepted_ordinal) VALUES (?1,'session-1',?2,1,'now','now',7)",
			entry.key, string(dtMust(databaseMarshalJSON(event))))
	}
	connection.Close()
	dtMust(applyProjectionEventTest(path, "session-1", 1, core.RelayEventGenesisDigest, EventDigest(1), &core.MaterializedSessionMutation{
		MailboxDeliveries: []core.MaterializedMailboxDeliveryEvent{
			core.MaterializedMailboxDeliveryEventClaimedByCommand{
				EventKeys:        []string{"parent-prompt", "peer-prompt"},
				CarrierCommandID: "prompt",
				Path:             core.ProjectedMailboxPathPrompt,
				Ordinal:          1,
			},
			core.MaterializedMailboxDeliveryEventExplicitlyAcknowledged{
				EventKeys: []string{"parent-hook", "peer-hook"},
				Path:      core.ProjectedMailboxPathToolHook,
				Ordinal:   1,
			},
		},
	}))
	connection = dtOpen(t, path)
	rows := map[string]ProjectedMailboxDelivery{}
	for _, row := range dtMust(LoadProjectedMailboxDeliveries(connection, "session-1")) {
		rows[row.EventKey] = row
	}
	for _, suffix := range []string{"prompt", "hook"} {
		parent, ok := rows["parent-"+suffix]
		if !ok {
			t.Fatalf("no parent-%s", suffix)
		}
		dtTrue(t, parent.FromParent)
		dtEqual(t, parent.AcceptedOrdinal, dtPtr(uint64(7)))
		peer, ok := rows["peer-"+suffix]
		if !ok {
			t.Fatalf("no peer-%s", suffix)
		}
		dtTrue(t, !peer.FromParent)
		dtEqual(t, peer.SenderSessionID, dtPtr("peer"))
		dtEqual(t, peer.AcceptedOrdinal, dtPtr(uint64(7)))
	}
}

// A correction belongs to the finish it names. A later clean local finish
// replaces the mail record with its own exact key, and a daemon-recorded
// finish with no mail record never falls back to an older correction.
func TestReportMailFollowsTheCurrentFinishNotAnOlderCorrection(t *testing.T) {
	const childEnv = "MJ_REPORT_MAIL_CURRENT_FINISH_TEST"
	if _, ok := os.LookupEnv(childEnv); !ok {
		root := t.TempDir()
		targets.NewIsolatedTest(targets.TestName(
			"mj_store::database::tests",
			"TestReportMailFollowsTheCurrentFinishNotAnOlderCorrection",
		)).
			Env(childEnv, "1").
			IsolatedStore(root).
			Run(t)
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	parent := session("parent", "project")
	parent.State = core.SessionStateRunning
	dtOK(t, SaveSession(&parent))
	child := session("child", "project")
	child.State = core.SessionStateRunning
	relation := testSubagent("parent", "child")
	dtOK(t, SaveSubagentSession(&child, &relation))
	identity := func(ordinal uint64) core.SubagentFinishIdentity {
		start := uint64(0)
		if ordinal > 0 {
			start = ordinal - 1
		}
		return core.SubagentFinishIdentity{
			Kind:             core.SubagentFinishIdentityTurn,
			StartPosition:    start,
			CompletedOrdinal: ordinal,
			State:            "completed",
		}
	}
	report := func(unanswered []string) core.SubagentFinishedReport {
		body := dtMust(json.Marshal(map[string]any{
			"child_session_id":      child.ID,
			"task_name":             "probe",
			"state":                 "completed",
			"finished":              true,
			"output":                "done",
			"report_dir":            nil,
			"unanswered_event_keys": unanswered,
		}))
		var decoded core.SubagentFinishedReport
		dtOK(t, json.Unmarshal(body, &decoded))
		return decoded
	}
	// Turn 1 delivered locally but left a parent message unanswered: the
	// db-owned report is a correction under its own key.
	reconcile := LocalFinishReconcile{PeerDeliveryPossible: map[string]struct{}{child.ID: {}}}
	dtOK(t, EnqueueSubagentReportsWithLocallyReported(parent.ID,
		[]SubagentFinishReport{{Identity: identity(9), Report: report([]string{"parent-mail-1"})}},
		nil, reconcile))
	nine := identity(9)
	turnOneKey := core.SubagentUnansweredCorrectionKey(parent.ID, child.ID, &nine)
	dtEqual(t, dtMust(LoadReportMail(parent.ID, child.ID)), &ReportMail{Key: turnOneKey})

	// Turn 2 is a clean local finish the parent already accepted at ordinal
	// 99; the daemon records an already-accepted row and the exact mail.
	eleven := identity(11)
	turnTwoKey := core.SubagentReportKey(parent.ID, child.ID, &eleven)
	reconcile = LocalFinishReconcile{Confirmed: map[string]uint64{child.ID: 99}}
	clean := report([]string{})
	clean.MessageDeliveries = []json.RawMessage{json.RawMessage(`{"event_key":"parent-mail-1","status":"unanswered"}`)}
	dtOK(t, EnqueueSubagentReportsWithLocallyReported(parent.ID,
		[]SubagentFinishReport{{Identity: eleven, Report: clean}}, nil, reconcile))
	dtEqual(t, dtMust(LoadReportMail(parent.ID, child.ID)), &ReportMail{Key: turnTwoKey, AcceptedOrdinal: dtPtr(uint64(99))},
		"the current finish's mail wins over Turn 1's correction")
	for _, row := range dtMust(PendingMailboxEvents(10)) {
		dtTrue(t, row.EventKey != turnTwoKey, "an already-accepted local finish adds nothing pending")
	}
	connection := dtOpenReader(t, DatabasePath())
	var acceptedAt *string
	var acceptedOrdinal *int64
	var eventJSON string
	dtOK(t, connection.QueryRow("SELECT accepted_at, accepted_ordinal, event_json FROM mailbox_outbox WHERE event_key=?1", turnTwoKey).
		Scan(&acceptedAt, &acceptedOrdinal, &eventJSON))
	dtTrue(t, acceptedAt != nil, "the local finish is recorded as already accepted")
	dtEqual(t, acceptedOrdinal, dtPtr(int64(99)))
	var event core.MailboxEvent
	dtOK(t, json.Unmarshal([]byte(eventJSON), &event))
	finished, ok := event.Body.(core.MailboxEventBodySubagentFinished)
	if !ok {
		t.Fatal("wrong report")
	}
	dtTrue(t, len(finished.Report.MessageDeliveries) == 0, "the local finish carried no delivery details")

	// A daemon-recorded finish that never wrote an outbox row must not
	// resolve to the old correction.
	nextIdentity := identity(13)
	dtMust(submitDatabaseWrite("advance reported finish without mail", func(connection *Connection) (unitResult, error) {
		var stored string
		if err := connection.QueryRow("SELECT record_json FROM subagent_sessions WHERE child_session_id=?1", child.ID).Scan(&stored); err != nil {
			return unitResult{}, err
		}
		var relation core.SubagentRecord
		if err := json.Unmarshal([]byte(stored), &relation); err != nil {
			return unitResult{}, err
		}
		relation.ReportedFinish = &nextIdentity
		encoded, err := databaseMarshalJSON(relation)
		if err != nil {
			return unitResult{}, err
		}
		_, err = connection.Exec("UPDATE subagent_sessions SET record_json=?2 WHERE child_session_id=?1", child.ID, string(encoded))
		return unitResult{}, err
	}))
	dtEqual(t, dtMust(LoadReportMail(parent.ID, child.ID)), (*ReportMail)(nil))
}

// A stale reconciliation of Turn 1 must not enqueue a second plain report or
// move reported_finish back after Turn 2 advanced it, even though Turn 1's
// unanswered keys were already advised by its correction row and are
// therefore filtered out here as previously told.
func TestAStaleReconciliationNeverReinsertsAFinishAlreadyAdvisedByItsCorrection(t *testing.T) {
	const childEnv = "MJ_REPORT_MAIL_STALE_RECONCILE_TEST"
	if _, ok := os.LookupEnv(childEnv); !ok {
		root := t.TempDir()
		targets.NewIsolatedTest(targets.TestName(
			"mj_store::database::tests",
			"TestAStaleReconciliationNeverReinsertsAFinishAlreadyAdvisedByItsCorrection",
		)).
			Env(childEnv, "1").
			IsolatedStore(root).
			Run(t)
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	parent := session("parent", "project")
	parent.State = core.SessionStateRunning
	dtOK(t, SaveSession(&parent))
	child := session("child", "project")
	child.State = core.SessionStateRunning
	relation := testSubagent("parent", "child")
	dtOK(t, SaveSubagentSession(&child, &relation))
	identity := func(ordinal uint64) core.SubagentFinishIdentity {
		start := uint64(0)
		if ordinal > 0 {
			start = ordinal - 1
		}
		return core.SubagentFinishIdentity{
			Kind:             core.SubagentFinishIdentityTurn,
			StartPosition:    start,
			CompletedOrdinal: ordinal,
			State:            "completed",
		}
	}
	report := func(unanswered []string) core.SubagentFinishedReport {
		body := dtMust(json.Marshal(map[string]any{
			"child_session_id":      child.ID,
			"task_name":             "probe",
			"state":                 "completed",
			"finished":              true,
			"output":                "done",
			"report_dir":            nil,
			"unanswered_event_keys": unanswered,
		}))
		var decoded core.SubagentFinishedReport
		dtOK(t, json.Unmarshal(body, &decoded))
		return decoded
	}
	// Turn 1 delivered locally but left a parent message unanswered, so its
	// correction row names that message under the correction key.
	turnOne := identity(9)
	turnOneCorrection := core.SubagentUnansweredCorrectionKey(parent.ID, child.ID, &turnOne)
	dtOK(t, EnqueueSubagentReportsWithLocallyReported(parent.ID,
		[]SubagentFinishReport{{Identity: turnOne, Report: report([]string{"parent-mail-1"})}},
		nil, LocalFinishReconcile{PeerDeliveryPossible: map[string]struct{}{child.ID: {}}}))
	dtTrue(t, slices.ContainsFunc(dtMust(PendingMailboxEvents(10)), func(row MailboxOutboxEntry) bool {
		return row.EventKey == turnOneCorrection
	}))

	// Turn 2 advanced the stored marker with an accepted local finish.
	turnTwo := identity(11)
	turnTwoKey := core.SubagentReportKey(parent.ID, child.ID, &turnTwo)
	dtOK(t, EnqueueSubagentReportsWithLocallyReported(parent.ID,
		[]SubagentFinishReport{{Identity: turnTwo, Report: report([]string{})}},
		nil, LocalFinishReconcile{Confirmed: map[string]uint64{child.ID: 99}}))
	dtEqual(t, storedReportedFinish(t, child.ID), &turnTwo)

	// The late Turn 1 reconciliation filters out the key its correction
	// already advised, which would otherwise make it look like a plain,
	// unenqueued report.
	dtOK(t, EnqueueSubagentReportsWithLocallyReported(parent.ID,
		[]SubagentFinishReport{{Identity: turnOne, Report: report([]string{"parent-mail-1"})}},
		nil, LocalFinishReconcile{PeerDeliveryPossible: map[string]struct{}{child.ID: {}}}))

	turnOnePlain := core.SubagentReportKey(parent.ID, child.ID, &turnOne)
	dtTrue(t, !dtMust(MailboxEventExists(turnOnePlain)), "a stale reconciliation must not insert a plain Turn 1 report")
	dtTrue(t, dtMust(MailboxEventExists(turnOneCorrection)), "Turn 1's correction row remains the only report for that finish")
	dtEqual(t, storedReportedFinish(t, child.ID), &turnTwo, "the stale reconciliation must not move the marker back")
	dtEqual(t, dtMust(LoadReportMail(parent.ID, child.ID)), &ReportMail{Key: turnTwoKey, AcceptedOrdinal: dtPtr(uint64(99))},
		"the current finish's mail stays the accepted Turn 2 row")
}

func storedReportedFinish(t *testing.T, child string) *core.SubagentFinishIdentity {
	t.Helper()
	var stored string
	dtOK(t, dtOpenReader(t, DatabasePath()).QueryRow("SELECT record_json FROM subagent_sessions WHERE child_session_id=?1", child).Scan(&stored))
	var record core.SubagentRecord
	dtOK(t, json.Unmarshal([]byte(stored), &record))
	return record.ReportedFinish
}

// syncSubagentHandbacksTo is SyncSubagentHandbacks against the store at
// path (Rust: cfg(test)).
func syncSubagentHandbacksTo(path string, childSessionID string, handbacks []core.SubagentHandback) (int, error) {
	missing, err := func() ([]core.SubagentHandback, error) {
		reader, err := openReader(path)
		if err != nil {
			return nil, err
		}
		defer reader.Close()
		return missingSubagentHandbacks(reader, childSessionID, handbacks)
	}()
	if err != nil {
		return 0, err
	}
	if len(missing) == 0 {
		return 0, nil
	}
	return writeMissingSubagentHandbacks(path, childSessionID, missing)
}

// Steady-state handback sweeps read first: a batch whose turns are already
// stored opens no write transaction, and a mixed batch inserts only the
// missing turns once, in one transaction.
func TestSyncSubagentHandbacksWritesOnlyMissingTurnsAndReadsFirst(t *testing.T) {
	path := dtDatabase(t, "sync-handbacks.sqlite3")
	_, child := subagentPair(t, path)
	handback := func(commandID, message string, recordedAtMs int64) core.SubagentHandback {
		return core.SubagentHandback{CommandID: commandID, Message: message, RecordedAtMs: recordedAtMs}
	}
	first := handback("turn-a", "a", 1)
	second := handback("turn-b", "b", 2)
	// A restart continuation carries turn-a; it is not a new turn.
	duplicate := handback("auto-continue-restart-1-turn-a", "duplicate", 3)
	batch := []core.SubagentHandback{first, second, duplicate}
	dtEqual(t, dtMust(syncSubagentHandbacksTo(path, child.ID, batch)), 2, "one row per carried turn")
	rows := func() [][2]string {
		connection := dtOpenReader(t, path)
		return dtMust(valuesQueryMap(connection, "SELECT root_command_id, message FROM subagent_turn_handbacks WHERE session_id=?1 ORDER BY root_command_id",
			[]any{child.ID}, func(rows *sql.Rows) ([2]string, error) {
				var row [2]string
				err := rows.Scan(&row[0], &row[1])
				return row, err
			}))
	}()
	dtEqual(t, rows, [][2]string{{"turn-a", "a"}, {"turn-b", "b"}})

	dataVersion := func(path string) int64 {
		var version int64
		dtOK(t, dtOpenReader(t, path).QueryRow("PRAGMA data_version").Scan(&version))
		return version
	}
	before := dataVersion(path)
	dtEqual(t, dtMust(syncSubagentHandbacksTo(path, child.ID, batch)), 0, "an identical repeat records nothing")
	dtEqual(t, dataVersion(path), before, "the steady-state repeat opens no write transaction")

	// Only the new turn is written; an already-known turn in the same batch
	// is skipped.
	third := handback("turn-c", "c", 4)
	dtEqual(t, dtMust(syncSubagentHandbacksTo(path, child.ID, []core.SubagentHandback{first, third})), 1)
	dtEqual(t, dtMust(syncSubagentHandbacksTo(path, child.ID, []core.SubagentHandback{second})), 0)
}

func TestMirrorSubagentHandbacksAtomic(t *testing.T) {
	path := dtDatabase(t, "mirror-handbacks.sqlite3")
	_, child := subagentPair(t, path)
	old := core.SubagentHandback{CommandID: "turn-a", Message: "old", RecordedAtMs: 1}
	if recorded, err := recordSubagentHandbackTo(path, child.ID, &old); err != nil || !recorded {
		t.Fatalf("seed: %v, %v", recorded, err)
	}
	connection := dtOpen(t, path)
	_, err := connection.Exec(`CREATE TRIGGER reject_handback BEFORE INSERT ON subagent_turn_handbacks WHEN NEW.message='fail' BEGIN SELECT RAISE(ABORT,'test failure'); END`)
	dtOK(t, err)
	winner := core.SubagentHandback{CommandID: "turn-a", Message: "winner", RecordedAtMs: 2}
	failure := core.SubagentHandback{CommandID: "turn-b", Message: "fail", RecordedAtMs: 3}
	tx, err := connection.BeginWith(TransactionImmediate)
	dtOK(t, err)
	if err := mirrorSubagentHandbacksIn(tx, child.ID, []core.SubagentHandback{winner, failure}); err == nil {
		t.Fatal("batch should fail")
	}
	dtOK(t, tx.Rollback())
	stored, err := loadSubagentTurnHandbacks(connection, child.ID, []core.SubagentHandback{old, failure})
	dtOK(t, err)
	if len(stored) != 1 || stored["turn-a"] != old {
		t.Fatalf("failed batch changed reports: %#v", stored)
	}
	_, err = connection.Exec("DROP TRIGGER reject_handback")
	dtOK(t, err)
	newer := core.SubagentHandback{CommandID: "turn-b", Message: "new", RecordedAtMs: 3}
	tx, err = connection.BeginWith(TransactionImmediate)
	dtOK(t, err)
	dtOK(t, mirrorSubagentHandbacksIn(tx, child.ID, []core.SubagentHandback{winner, newer}))
	dtOK(t, tx.Commit())
	stored, err = loadSubagentTurnHandbacks(connection, child.ID, []core.SubagentHandback{winner, newer})
	dtOK(t, err)
	if len(stored) != 2 || stored["turn-a"] != winner || stored["turn-b"] != newer {
		t.Fatalf("committed reports: %#v", stored)
	}
	var latest core.SubagentHandback
	dtOK(t, connection.QueryRow("SELECT handback_command_id,handback_message,handback_recorded_at_ms FROM subagent_handbacks WHERE child_session_id=?1", child.ID).Scan(&latest.CommandID, &latest.Message, &latest.RecordedAtMs))
	if latest != newer {
		t.Fatalf("latest = %#v, want %#v", latest, newer)
	}
}

func TestLoadSubagentTurnHandbacksSelectsRequestedLegacyTurns(t *testing.T) {
	path := dtDatabase(t, "selected-handbacks.sqlite3")
	_, child := subagentPair(t, path)
	connection := dtOpen(t, path)
	legacy := core.SubagentHandback{CommandID: "auto-continue-restart-2-turn-a", Message: "legacy", RecordedAtMs: 12}
	_, err := connection.Exec(`INSERT INTO subagent_handbacks(child_session_id,handback_command_id,handback_message,handback_recorded_at_ms) VALUES (?1,?2,?3,?4)`, child.ID, legacy.CommandID, legacy.Message, legacy.RecordedAtMs)
	dtOK(t, err)
	_, err = connection.Exec(`INSERT INTO subagent_turn_handbacks(session_id,root_command_id,message,recorded_at_ms) VALUES (?1,'historical','history',1)`, child.ID)
	dtOK(t, err)
	load := func(ids ...string) map[string]core.SubagentHandback {
		t.Helper()
		reports := make([]core.SubagentHandback, 0, len(ids))
		for _, id := range ids {
			reports = append(reports, core.SubagentHandback{CommandID: id})
		}
		result, err := loadSubagentTurnHandbacks(connection, child.ID, reports)
		dtOK(t, err)
		return result
	}
	if got := load("turn-a"); len(got) != 1 || got["turn-a"] != legacy {
		t.Fatalf("legacy continuation = %#v", got)
	}
	if got := load("a"); len(got) != 0 {
		t.Fatalf("unrelated suffix matched = %#v", got)
	}
	if got := load(); len(got) != 0 {
		t.Fatalf("empty selection = %#v", got)
	}
	if got := load("missing"); len(got) != 0 {
		t.Fatalf("historical report included = %#v", got)
	}
}

func TestSupersededProtocolAndToolSpillLeaveReplacementStateIntact(t *testing.T) {
	const child = "MJ_TEST_SUPERSEDED_PROTOCOL_SPILL"
	if _, ok := os.LookupEnv(child); !ok {
		targets.NewIsolatedTest(targets.TestName("database::tests",
			"TestSupersededProtocolAndToolSpillLeaveReplacementStateIntact")).
			Env(child, "1").
			IsolatedStore(t.TempDir()).
			Run(t)
		return
	}
	_ = InstallIsolatedTestWriter()
	record := session("session-1", "project-1")
	dtOK(t, SaveSession(&record))
	cut := core.MaterializedSessionEmpty("session-1")
	cut.AppliedEventOrdinal = 2
	cut.AppliedEventDigest = EventDigest(2)
	cut.Transcript = append(cut.Transcript, toolItem(t, 1, "file", "old", "new"))
	dtOK(t, SaveMaterializedSession(&cut))
	stale := dtMust(ReadProjectionGeneration("session-1"))
	dtOK(t, SaveMaterializedSession(&cut))
	dtOK(t, RecordOperatorAwayWorkerProtocol("session-1", stale+1, 42))
	var superseded *ProjectionSupersededError
	dtTrue(t, errors.As(dtErr(t, RecordOperatorAwayWorkerProtocol("session-1", stale, 7)), &superseded))
	conn := dtOpenReader(t, DatabasePath())
	var protocol uint32
	dtOK(t, conn.QueryRow("SELECT protocol FROM operator_away_workers WHERE session_id='session-1'").Scan(&protocol))
	dtEqual(t, protocol, uint32(42))
	before := dtMust(LoadMaterializedSession("session-1"))
	_, err := SpillAndTrimSettledToolsVersioned("session-1", stale, 2)
	dtTrue(t, errors.As(dtErr(t, err), &superseded))
	dtEqual(t, dtMust(LoadMaterializedSession("session-1")), before)
}

func TestRecordPermanentChildCloseIntentPreservesLiveStatesAndParks(t *testing.T) {
	const child = "MJ_TEST_PERMANENT_CHILD_CLOSE"
	if _, ok := os.LookupEnv(child); !ok {
		targets.NewIsolatedTest(targets.TestName("database::tests",
			"TestRecordPermanentChildCloseIntentPreservesLiveStatesAndParks")).
			Env(child, "1").
			IsolatedStore(t.TempDir()).
			Run(t)
		return
	}
	_ = InstallIsolatedTestWriter()
	parent := session("parent", "project")
	dtOK(t, SaveSession(&parent))
	for _, step := range []struct {
		id       string
		initial  core.SessionState
		expected core.SessionState
	}{
		{"disconnected", core.SessionStateDisconnected, core.SessionStateDisconnected},
		{"checkpointing", core.SessionStateCheckpointing, core.SessionStateCheckpointing},
		{"borrower", core.SessionStateParked, core.SessionStateDestroying},
		{"owner", core.SessionStateParked, core.SessionStateClosing},
		{"error", core.SessionStateError, core.SessionStateError},
		{"closing", core.SessionStateClosing, core.SessionStateClosing},
		{"stopped", core.SessionStateStopped, core.SessionStateStopped},
	} {
		record := session(step.id, "project")
		record.State = step.initial
		record.Target = core.TargetLocatorLocalBare{WorkerRoot: core.LocalPathFixture("/worker/" + step.id)}
		dtOK(t, SaveSession(&record))
		connection := dtOpen(t, DatabasePath())
		relation := testSubagent("parent", step.id)
		relation.ResumeWithParent = true
		encoded, err := json.Marshal(relation)
		dtOK(t, err)
		dtExec(t, connection, "INSERT INTO subagent_sessions(child_session_id,parent_session_id,request_key,record_json) VALUES (?1,'parent',?1,?2)", step.id, string(encoded))
		if step.id == "borrower" {
			dtExec(t, connection, "UPDATE environment_bindings SET environment_id=(SELECT environment_id FROM environment_bindings WHERE session_id='parent') WHERE session_id=?1", step.id)
		}
		dtOK(t, RecordPermanentChildCloseIntent(step.id))
		var expectedKind *core.CloseKind
		if step.expected == core.SessionStateDestroying || step.expected == core.SessionStateStopped {
			kind := core.CloseKindClose
			expectedKind = &kind
		}
		// A parked owner's close remembers where it came from, so recovery
		// restores a parked session rather than discovering a live relay.
		source := step.expected
		if step.id == "owner" {
			source = core.SessionStateParked
		}
		for range 2 {
			current := dtMust(LoadSessionRecord(step.id))
			dtEqual(t, current.StateBeforeClose(), source, step.id)
			snapshot := dtMust(ActorSubmissionCheck(step.id, nil))
			dtTrue(t, snapshot.State != nil && *snapshot.State == step.expected, step.id)
			dtEqual(t, snapshot.CloseKind, expectedKind, step.id)
			dtTrue(t, !snapshot.ResumeWithParent, step.id)
			if expectedKind == nil {
				loaded := dtMust(LoadSessionRecord(step.id))
				dtOK(t, SaveLifecycleSession(loaded))
			}
		}
	}
	rolledBack := dtMust(LoadSessionRecord("closing"))
	rolledBack.State = core.SessionStateError
	dtOK(t, SaveLifecycleSession(rolledBack))
	dtEqual(t, dtMust(ActorSubmissionCheck("closing", nil)).CloseKind, (*core.CloseKind)(nil))
}

func TestPermanentCloseLeavesParkedTopLevelBorrowerParked(t *testing.T) {
	const child = "MJ_TEST_PERMANENT_TOP_LEVEL_CLOSE"
	if _, ok := os.LookupEnv(child); !ok {
		targets.NewIsolatedTest(targets.TestName("database::tests",
			"TestPermanentCloseLeavesParkedTopLevelBorrowerParked")).
			Env(child, "1").
			IsolatedStore(t.TempDir()).
			Run(t)
		return
	}
	_ = InstallIsolatedTestWriter()
	parent := session("parent", "project")
	dtOK(t, SaveSession(&parent))
	record := session("top-level-borrower", "project")
	record.State = core.SessionStateParked
	record.Target = core.TargetLocatorLocalBare{WorkerRoot: core.LocalPathFixture("/worker/top-level-borrower")}
	dtOK(t, SaveSession(&record))
	connection := dtOpen(t, DatabasePath())
	dtExec(t, connection, "UPDATE environment_bindings SET environment_id=(SELECT environment_id FROM environment_bindings WHERE session_id='parent') WHERE session_id=?1", record.ID)
	var owns bool
	dtOK(t, connection.QueryRow("SELECT EXISTS(SELECT 1 FROM environment_bindings b JOIN environments e USING (environment_id) WHERE b.session_id=?1 AND e.owner_session_id=?1)", record.ID).Scan(&owns))
	dtTrue(t, !owns, "top-level fixture owns its environment")
	dtOK(t, RecordPermanentChildCloseIntent(record.ID))
	snapshot := dtMust(ActorSubmissionCheck(record.ID, nil))
	dtTrue(t, snapshot.State != nil && *snapshot.State == core.SessionStateParked, snapshot)
	dtTrue(t, !snapshot.IsSubagent, snapshot)
}

func TestChildProjectionSummariesAndMailboxMetadata(t *testing.T) {
	path := dtDatabase(t, "store.sqlite3")
	record := session("summary-child", "project-1")
	dtOK(t, SaveSessionTo(path, &record))
	projection := core.MaterializedSessionEmpty(record.ID)
	dtOK(t, SaveMaterializedSessionTo(path, &projection))
	connection := dtOpen(t, path)
	original := mailboxTurn("original", 3, core.TurnOutcomeKindCompleted{StopReason: "EndTurn"})
	wake := mailboxTurn("mailbox-wake-12345678", 6, core.TurnOutcomeKindCompleted{StopReason: core.PromptUnansweredStopReason})
	mailboxInsertTurn(t, connection, "INSERT", record.ID, original)
	mailboxInsertTurn(t, connection, "INSERT", record.ID, wake)
	view := dtMust(LoadChildReportView(connection, record.ID))
	if view == nil || view.CommandID != original.CommandID {
		t.Fatalf("unanswered wake selected: %#v", view)
	}
	latest := original
	latest.Outcome = core.TurnOutcomeKindCompleted{StopReason: "error"}
	latest.Diagnostic = &core.TurnDiagnostic{Message: "provider failure"}
	dtExec(t, connection, "UPDATE materialized_sessions SET last_turn_outcome_json=?2 WHERE session_id=?1", record.ID, dtMust(serializeTurnOutcome(&latest)))
	dtExec(t, connection, "INSERT INTO mailbox_delivery_state(session_id,event_key,from_parent,carrier_command_id,updated_at_ms) VALUES (?1,'parent',1,'original',1)", record.ID)
	events := []core.MailboxEvent{
		{Key: "parent", Source: "parent", Wake: true, CreatedAtMs: 0, Body: core.MailboxEventBodyParentMessage{Text: "hi"}},
		{Key: "session", Source: "peer", Wake: true, CreatedAtMs: 1, Body: core.MailboxEventBodySessionMessage{From: core.Sender{Type: core.SenderSession, ID: "sender", Title: "Sender"}, Text: "hi"}},
		{Key: "user", Source: "user", Wake: true, CreatedAtMs: 2, Body: core.MailboxEventBodySessionMessage{From: core.Sender{Type: core.SenderUser}, Text: "hi"}},
		{Key: "plain", Source: "source", Wake: true, CreatedAtMs: 3, Body: core.MailboxEventBodyPlainText{Text: "hi"}},
	}
	for _, event := range events {
		dtExec(t, connection, "INSERT INTO mailbox_outbox(event_key,target_session_id,event_json,wake,created_at) VALUES (?1,?2,?3,1,'now')", event.Key, record.ID, string(dtMust(json.Marshal(event))))
	}
	dtExec(t, connection, "INSERT INTO mailbox_outbox(event_key,target_session_id,event_json,wake,created_at) VALUES ('legacy',?1,?2,1,'now')", record.ID, `{"key":"legacy","source":"parent","wake":true,"text":"hi","created_at_ms":4}`)
	check := func(view *ChildReportView, deliveries []ProjectedMailboxDelivery) {
		t.Helper()
		if view == nil || view.CommandID != "original" || view.Turn.Diagnostic == nil || view.Turn.Diagnostic.Message != "provider failure" {
			t.Fatalf("latest report: %#v", view)
		}
		byKey := map[string]ProjectedMailboxDelivery{}
		for _, delivery := range deliveries {
			byKey[delivery.EventKey] = delivery
		}
		for _, expected := range []struct {
			key       string
			timestamp uint64
			parent    bool
			sender    *string
		}{{"parent", 0, true, nil}, {"session", 1, false, dtPtr("sender")}, {"user", 2, false, nil}, {"plain", 3, false, nil}, {"legacy", 4, false, nil}} {
			d := byKey[expected.key]
			if d.CreatedAtMs == nil || *d.CreatedAtMs != expected.timestamp || d.FromParent != expected.parent || !reflect.DeepEqual(d.SenderSessionID, expected.sender) {
				t.Errorf("metadata %s: %#v", expected.key, d)
			}
		}
		if d := byKey["parent"]; d.Status != core.ProjectedMailboxStatusFailed || d.Reason == nil || *d.Reason != "provider failure" {
			t.Errorf("failed delivery: %#v", d)
		}
	}
	check(dtMust(LoadChildReportView(connection, record.ID)), dtMust(LoadProjectedMailboxDeliveries(connection, record.ID)))
	connection.Close()
	snapshots := dtMust(loadChildProgressSnapshotsFrom(path, []string{record.ID}, nil))
	check(snapshots[record.ID].ReportView, snapshots[record.ID].MailboxDeliveries)
	connection = dtOpen(t, path)
	dtExec(t, connection, "UPDATE session_turn_usage SET body='{}' WHERE session_id=?1 AND command_id='original'", record.ID)
	if _, err := LoadProjectedMailboxDeliveries(connection, record.ID); err == nil {
		t.Fatal("missing raw_outcome accepted")
	}
	dtExec(t, connection, "UPDATE session_turn_usage SET body=?2 WHERE session_id=?1 AND command_id='original'", record.ID, `{"raw_outcome":{"command_id":"original","completed_ordinal":3,"completed_at_ms":3}}`)
	if _, err := LoadProjectedMailboxDeliveries(connection, record.ID); err == nil {
		t.Fatal("missing outcome accepted")
	}
	dtExec(t, connection, "UPDATE session_turn_usage SET body=?2 WHERE session_id=?1 AND command_id='original'", record.ID, dtMust(serializeTurnOutcome(&original)))
	dtExec(t, connection, "UPDATE mailbox_outbox SET event_json=?1 WHERE event_key='parent'", `{"key":"parent","source":"parent","wake":true,"body":{"type":"parent_message","text":"hi"}}`)
	if _, err := LoadProjectedMailboxDeliveries(connection, record.ID); err == nil {
		t.Fatal("missing created_at_ms accepted")
	}
	dtExec(t, connection, "UPDATE mailbox_outbox SET event_json=?1 WHERE event_key='parent'", `{"key":"parent","source":"parent","wake":true,"created_at_ms":18446744073709551615,"body":{"type":"parent_message","text":"hi"}}`)
	large := dtMust(LoadProjectedMailboxDeliveries(connection, record.ID))
	for _, d := range large {
		if d.EventKey == "parent" && (d.CreatedAtMs == nil || *d.CreatedAtMs != ^uint64(0)) {
			t.Fatalf("large timestamp: %#v", d)
		}
	}
}

func TestBrowserHistoryInterruptAcrossPages(t *testing.T) {
	for _, kind := range []string{"user", "harness", "reply", "message", "uninterrupted", "nearest"} {
		t.Run(kind, func(t *testing.T) {
			path := dtDatabase(t, "history.sqlite3")
			full := MaterializedSession("session-1")
			boundary, agent, tool := full.Transcript[0], full.Transcript[1], full.Transcript[2]
			agent.LatestContentEventOrdinal = dtPtr(uint64(4))
			switch kind {
			case "reply":
				boundary.StableID = core.ElicitationReplyItemPrefix + "2"
			case "message":
				event := core.MailboxEvent{Key: "report", Source: "session_message", Body: core.MailboxEventBodySessionMessage{
					From: core.Sender{Type: core.SenderSession, ID: "child", Title: "Child"}, Text: "report",
				}}
				boundary.StableID = core.MessageItemID(event.Key)
				boundary.Body = core.TranscriptBodyMessage{Event: &event}
			case "harness":
				boundary.StableID = core.HarnessTurnItemPrefix + "2"
				boundary.Body = core.TranscriptBodySystem{Text: core.HarnessTurnText}
			}
			early := *tool
			early.StableID = "tool:earlier"
			interrupt := func(id string, at int64) *core.TranscriptItem {
				return &core.TranscriptItem{StableID: core.TurnInterruptedItemPrefix + id, CreatedAtMs: at, LastChangedAtMs: at, Body: core.TranscriptBodySystem{Text: "Interrupted"}}
			}
			// Both tools finished at 1400, between the two interruptions.
			full.Transcript = []*core.TranscriptItem{&early, boundary, tool, agent, interrupt("1", 1300), interrupt("2", 1500)}
			if kind == "uninterrupted" {
				full.Transcript = full.Transcript[:4]
			} else if kind == "nearest" {
				full.Transcript[4], full.Transcript[5] = interrupt("2", 1400), interrupt("1", 1300)
			}
			for i, item := range full.Transcript {
				item.Position = uint64(i + 1)
			}
			record := session(full.SessionID, "project-1")
			dtOK(t, SaveSessionTo(path, &record))
			dtOK(t, SaveMaterializedSessionTo(path, &full))
			live := client.MaterializedChatEntries(&full)
			if kind == "message" {
				// The page immediately before the marker holds only an agent item.
				before := core.TranscriptCursorOf(full.Transcript[4])
				page := dtMust(loadTranscriptHistoryFrom(path, full.SessionID, &before, 1))
				dtTrue(t, page.TailTurnInterruptedAtMs == nil)
			}
			dtEqual(t, live[0].EndedAfterInterrupt, kind == "message")
			dtEqual(t, live[2].EndedAfterInterrupt, kind != "uninterrupted" && kind != "nearest")
			for _, size := range []int{1, 3} {
				before := core.TranscriptCursorOf(full.Transcript[size])
				page := dtMust(loadTranscriptHistoryFrom(path, full.SessionID, &before, size))
				if kind == "nearest" || kind == "uninterrupted" {
					dtTrue(t, page.TailTurnInterruptedAtMs == nil)
				}
				history := client.BrowserHistoryEntries(page, l10n.Localizer{}, client.DefaultBrowserToolDisplay())
				dtEqual(t, len(history), size)
				for i := 0; i < size; i += 2 {
					dtEqual(t, *history[i].Tool.ToolStatus, client.ToolStateName(&live[i]))
				}
			}
		})
	}
}
