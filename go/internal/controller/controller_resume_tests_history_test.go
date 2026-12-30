// Port of the missing-native-history tests of
// mj-controller/src/controller/resume/tests.rs: a session whose harness lost
// its conversation while the checkout and Mjolnir's transcript survived
// (issue #1710).

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

const missingNativeHistoryChild = "MJ_MISSING_NATIVE_HISTORY_CHILD"

// inMissingNativeHistoryChild is the first lines of each Rust test of this
// file: run alone in a child with its own store, the parent returning once
// the child passed.
func inMissingNativeHistoryChild(t *testing.T) bool {
	t.Helper()
	if _, ok := os.LookupEnv(missingNativeHistoryChild); ok {
		return true
	}
	runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName("controller::resume::tests", t.Name())).
		Env(missingNativeHistoryChild, "1").
		IsolatedStore(t.TempDir()))
	return false
}

func missingNativeHistoryController(directory string, session core.SessionRecord) *Controller {
	config := ResumeCompatibilityConfig()
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, filepath.Join(directory, "profile-config"))
	state := core.NewStateState()
	state.EnvironmentOwners.Insert(session.ID, session.ID)
	state.Sessions.Insert(session.ID, session)
	return &Controller{Config: config, State: state}
}

// The checkout remains, but the harness home and worker are gone.
func missingNativeHistoryExecutor() *ctlTestExecutor {
	return &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		switch command.Purpose {
		case "probe retained environment directory":
			return core.CommandOutput{Status: 0, Stdout: []byte("absent"), Stderr: []byte{}}, nil
		case "probe Mjolnir worker daemon liveness":
			return core.CommandOutput{Stdout: []byte("dead\n")}, nil
		case "stop Mjolnir worker daemon":
			return core.CommandOutput{Status: 0, Stdout: []byte{}, Stderr: []byte{}}, nil
		default:
			panic(fmt.Sprintf("unexpected command in missing native history test: %s", command.Purpose))
		}
	}}
}

func TestMissingHomeWithoutNativeIDOrCopyRebuildsParentRelayFromStore(t *testing.T) {
	if !inMissingNativeHistoryChild(t) {
		return
	}
	installIsolatedWriter(t)
	directory := t.TempDir()
	session, _ := resumeOriginMissingNativeHistorySession(t, directory, "0123456789abcdef0123456789abcdef")
	session.NativeSessionID = nil
	requireNoError(t, store.SaveSession(&session))
	controller := missingNativeHistoryController(directory, session)

	// Stop after recovery has built the relay seed from the saved session,
	// before staging a worker on the target.
	staging := errors.New("worker preparation requested")
	_, err := controller.recoverMissingParentData(context.Background(), session.ID, resumeRepair{}, missingNativeHistoryExecutor(), LifecycleWorker{Request: staging})
	if !errors.Is(err, staging) {
		t.Fatalf("expected relay reconstruction to reach worker preparation, got %v", err)
	}
}

func TestMissingNativeHistoryWithoutACheckpointNamesTheKeptCheckoutAndFreshSessionPath(t *testing.T) {
	if !inMissingNativeHistoryChild(t) {
		return
	}
	t.Setenv(core.InstanceEnv, "-work")
	installIsolatedWriter(t)
	sessionID := "0123456789abcdef0123456789abcdef"
	session, checkout := resumeOriginMissingNativeHistorySession(t, t.TempDir(), sessionID)
	requireNoError(t, store.SaveSession(&session))
	controller := missingNativeHistoryController(t.TempDir(), session)

	_, err := controller.recoverMissingParentData(context.Background(), sessionID, resumeRepair{}, missingNativeHistoryExecutor(), LifecycleWorker{})
	if err == nil {
		t.Fatal("recovering a session without native history succeeded")
	}
	if !isMissingNativeHistoryError(err) {
		t.Fatalf("not a missing native history error: %s", alternateErrorText(err))
	}
	message := alternateErrorText(err)
	for _, want := range []string{
		"Codex",
		"missing-native-thread",
		"no recovery archive holds it",
		checkout,
		"kept untouched",
		"no blank conversation was started",
		"`mj --instance=-work transcript --session " + sessionID + "`",
		"`mj-memory`",
		"`mj --instance=-work diff --session " + sessionID + "`",
		"`mj --instance=-work export --session " + sessionID + "`",
		"`mj --instance=-work fetch --session " + sessionID + "`",
		"`mj --instance=-work new`",
		"`mj --instance=-work destroy --session " + sessionID + "`",
	} {
		if !strings.Contains(message, want) {
			t.Fatalf("missing %q: %s", want, message)
		}
	}
	if strings.Contains(message, "retry Resume") {
		t.Fatal(message)
	}

	record := controller.State.Sessions.Index(sessionID)
	if record.State != core.SessionStateError {
		t.Fatalf("state = %v, want error", record.State)
	}
	if record.LastError == nil || *record.LastError != message {
		t.Fatalf("last error = %v, want %q", record.LastError, message)
	}
	stored, err := store.LoadSessionRecord(sessionID)
	requireNoError(t, err)
	if stored == nil {
		t.Fatal("the session was not stored")
	}
	if stored.State != core.SessionStateError {
		t.Fatalf("stored state = %v, want error", stored.State)
	}
	if stored.LastError == nil || *stored.LastError != message {
		t.Fatalf("the actionable diagnostic must be the one mj sessions shows: %v", stored.LastError)
	}
}

func TestARecoveryArchiveForAnotherNativeSessionIsRefusedWithBothIdsAndTheFreshPath(t *testing.T) {
	if !inMissingNativeHistoryChild(t) {
		return
	}
	t.Setenv(core.InstanceEnv, "-work")
	installIsolatedWriter(t)
	directory := t.TempDir()
	sessionID := "0123456789abcdef0123456789abcdef"
	session, checkout := resumeOriginMissingNativeHistorySession(t, directory, sessionID)
	archive := WriteCheckpointGateArchive(directory, sessionID, 3)
	session.Checkpoint = &archive
	different := "different-native-thread"
	session.NativeSessionID = &different
	requireNoError(t, store.SaveSession(&session))
	controller := missingNativeHistoryController(directory, session)

	_, err := controller.recoverMissingParentData(
		context.Background(),
		sessionID,
		resumeRepair{},
		&RefusingExecutor{Value: "a mismatched archive must not touch the target"},
		LifecycleWorker{},
	)
	if err == nil {
		t.Fatal("recovering from a mismatched archive succeeded")
	}
	if !isMissingNativeHistoryError(err) {
		t.Fatalf("not a missing native history error: %s", alternateErrorText(err))
	}
	message := alternateErrorText(err)
	for _, want := range []string{
		"Codex",
		"native-session",
		"different-native-thread",
		checkout,
		"children were kept untouched",
		"Supply a matching recovery archive",
		"`mj --instance=-work transcript --session " + sessionID + "`",
		"`mj --instance=-work export --session " + sessionID + "`",
		"`mj --instance=-work new`",
		"`mj --instance=-work destroy --session " + sessionID + "`",
	} {
		if !strings.Contains(message, want) {
			t.Fatalf("missing %q: %s", want, message)
		}
	}
	if strings.Contains(message, "retry Resume") {
		t.Fatal(message)
	}

	record := controller.State.Sessions.Index(sessionID)
	if record.State != core.SessionStateError {
		t.Fatalf("state = %v, want error", record.State)
	}
	if record.LastError == nil || *record.LastError != message {
		t.Fatalf("last error = %v, want %q", record.LastError, message)
	}
	stored, err := store.LoadSessionRecord(sessionID)
	requireNoError(t, err)
	if stored == nil || stored.LastError == nil || *stored.LastError != message {
		t.Fatalf("stored session = %+v, want last error %q", stored, message)
	}
}

func TestRepairExistingEnvironmentKeepsTheMissingNativeHistoryInstruction(t *testing.T) {
	if !inMissingNativeHistoryChild(t) {
		return
	}
	installIsolatedWriter(t)
	sessionID := "0123456789abcdef0123456789abcdef"
	session, _ := resumeOriginMissingNativeHistorySession(t, t.TempDir(), sessionID)
	requireNoError(t, store.SaveSession(&session))
	controller := missingNativeHistoryController(t.TempDir(), session)

	err := store.WorkerTestScope(context.Background(), sessionID, func(ctx context.Context) error {
		_, err := controller.repairExistingEnvironment(
			ctx,
			sessionID,
			retainedWorkerMissing{},
			resumeRepair{},
			missingNativeHistoryExecutor(),
			LifecycleWorker{},
			nil,
		)
		return err
	})
	if err == nil {
		t.Fatal("repairing a session without native history succeeded")
	}
	if !isMissingNativeHistoryError(err) {
		t.Fatalf("not a missing native history error: %s", alternateErrorText(err))
	}
	message := alternateErrorText(err)
	if strings.Contains(message, "Resume repair failed") {
		t.Fatal(message)
	}
	if strings.Contains(message, "retry Resume") {
		t.Fatal(message)
	}
	if !strings.Contains(message, "mj new") {
		t.Fatal(message)
	}
	stored, loadErr := store.LoadSessionRecord(sessionID)
	requireNoError(t, loadErr)
	if stored == nil {
		t.Fatal("the session was not stored")
	}
	if stored.State != core.SessionStateError {
		t.Fatalf("stored state = %v, want error", stored.State)
	}
	if stored.LastError == nil || *stored.LastError != message {
		t.Fatalf("stored last error = %v, want %q", stored.LastError, message)
	}
}

func TestAStartedResumeFailureForMissingNativeHistoryIsNotWrappedAsRetryable(t *testing.T) {
	if !inMissingNativeHistoryChild(t) {
		return
	}
	installIsolatedWriter(t)
	sessionID := "0123456789abcdef0123456789abcdef"
	session, _ := resumeOriginMissingNativeHistorySession(t, t.TempDir(), sessionID)
	requireNoError(t, store.SaveSession(&session))
	controller := missingNativeHistoryController(t.TempDir(), session)
	message := "Codex has no native history for session 0123456789abcdef0123456789abcdef; the existing conversation or goal cannot be resumed. The session, checkout, and Mjolnir transcript were kept; read the transcript, export any work, and start a fresh session instead of retrying Resume."

	kept, err := controller.keepStartedResumeAfterFailure(sessionID, newMissingNativeHistoryError(message))
	requireNoError(t, err)
	if !isMissingNativeHistoryError(kept) {
		t.Fatalf("not a missing native history error: %s", alternateErrorText(kept))
	}
	if got := alternateErrorText(kept); got != message {
		t.Fatalf("error = %q, want %q", got, message)
	}
	record := controller.State.Sessions.Index(sessionID)
	if record.State != core.SessionStateError {
		t.Fatalf("state = %v, want error", record.State)
	}
	if record.LastError == nil || *record.LastError != message {
		t.Fatalf("last error = %v, want %q", record.LastError, message)
	}
	if strings.Contains(*record.LastError, "retry Resume") {
		t.Fatal(*record.LastError)
	}
	stored, loadErr := store.LoadSessionRecord(sessionID)
	requireNoError(t, loadErr)
	if stored == nil || stored.LastError == nil || *stored.LastError != message {
		t.Fatalf("stored session = %+v, want last error %q", stored, message)
	}
}

// A session that names a native conversation still needs it from a recovery
// copy, so a copy that does not verify refuses its recovery before anything
// on the target changes.
func TestAnUnverifiableRecoveryCopyIsRefusedWhenTheSessionNamesANativeConversation(t *testing.T) {
	if !inMissingNativeHistoryChild(t) {
		return
	}
	installIsolatedWriter(t)
	directory := t.TempDir()
	sessionID := "0123456789abcdef0123456789abcdef"
	session, _ := resumeOriginMissingNativeHistorySession(t, directory, sessionID)
	archive := WriteCheckpointGateArchive(directory, sessionID, 3)
	archive.Sha256 = strings.Repeat("0", 64)
	session.Checkpoint = &archive
	requireNoError(t, store.SaveSession(&session))
	controller := missingNativeHistoryController(directory, session)

	_, err := controller.recoverMissingParentData(
		context.Background(),
		sessionID,
		resumeRepair{},
		&RefusingExecutor{Value: "an unverifiable copy must not touch the target"},
		LifecycleWorker{},
	)
	refusal, ok := core.RefusalOf(err)
	if !ok || refusal.Kind() != core.RefusalKindPrecondition || refusal.Words().IsZero() || strings.Contains(err.Error(), archive.ArchivePath) {
		t.Fatalf("recovery with an unverifiable copy: %v", err)
	}
}

// Parent repair restores a mirror's native history only when the session's
// profile continues the one that captured it, the rule Resume applies. A
// Codex profile on another model service names no conversation after its
// Resume, and its repair rebuilds the relay from durable state instead of
// loading the capturing service's history.
func TestParentRepairRestoresAMirrorsNativeHistoryOnlyUnderAContinuingProfile(t *testing.T) {
	if !inMissingNativeHistoryChild(t) {
		return
	}
	installIsolatedWriter(t)
	directory := t.TempDir()
	sessionID := "0123456789abcdef0123456789abcdef"
	session, _ := resumeOriginMissingNativeHistorySession(t, directory, sessionID)
	// A root without a worker executable is dead on a Windows client, which
	// then asks nothing.
	workerRoot := filepath.Join(directory, "workers", sessionID)
	requireNoError(t, os.MkdirAll(workerRoot, 0o777))
	requireNoError(t, os.WriteFile(targets.WindowsTarget{}.WorkerBinary(workerRoot), nil, 0o700))
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: workerRoot}
	session.NativeSessionID = nil
	requireNoError(t, store.SaveSession(&session))
	root := core.CurrentDataLayout().SessionMirrorBuildDir(session.ID, "")
	requireNoError(t, os.MkdirAll(root, 0o777))
	history := []byte("{}\n")
	requireNoError(t, os.WriteFile(filepath.Join(root, "log"), history, 0o666))
	fields, err := core.SerdeJSON(core.SyncWorkerFields{Mailbox: core.CheckpointMailboxRead{Mailbox: core.CanonicalMailbox{}, WakePrompts: map[string][]json.RawMessage{}}})
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(filepath.Join(root, "fields"), fields, 0o666))
	manifest := checkpoint.Manifest{
		Files: []checkpoint.ManifestFile{
			repairManifestFile("native/sessions/rollout.jsonl", core.SyncTypeAppendLog, "log", uint64(len(history)), nil, []string{repairSha256Hex(history)}),
			repairManifestFile("fields.json", core.SyncTypeWholeFile, "fields", uint64(len(fields)), ctlStr(repairSha256Hex(fields)), []string{}),
		},
		RepositoriesCovered: []string{},
		Trigger:             "test",
		Git:                 core.GitCaptureBorrowed{},
		GitOrdinals:         map[string]uint64{},
		RetainedCheckouts:   map[string]string{},
		HistoryOnly:         true,
		GitNotices:          []string{},
	}
	publishTestGeneration(t, session.ID, 1, "one", mustMarshalManifest(t, &manifest))
	deepseek := filepath.Join(directory, "deepseek")
	requireNoError(t, os.MkdirAll(deepseek, 0o777))
	requireNoError(t, os.WriteFile(filepath.Join(deepseek, "config.toml"), []byte("model_provider = \"deepseek\"\n"+
		"[model_providers.deepseek]\n"+
		"base_url = \"https://api.deepseek.com/v1\"\n"+
		"env_key = \"DEEPSEEK_API_KEY\"\n"+
		"wire_api = \"responses\"\n"), 0o666))
	sameService := filepath.Join(directory, "profile-config")
	requireNoError(t, os.MkdirAll(sameService, 0o777))
	requireNoError(t, os.WriteFile(filepath.Join(sameService, "auth.json"), []byte("{}"), 0o600))
	// The worker answers that it is alive, which ends each path at its
	// first probe with the path's own refusal.
	alive := &ctlTestExecutor{execute: func(*core.CommandSpec) (core.CommandOutput, error) {
		return core.CommandOutput{Status: 0, Stdout: []byte("alive\n"), Stderr: []byte{}}, nil
	}}
	owner, err := store.WorkerTestPermit(t.Context(), sessionID, "test parent repair")
	requireNoError(t, err)
	if owner == nil {
		t.Fatal("no worker permit")
	}
	defer owner.Release()
	ctx := owner.ScopeBlocking(t.Context())
	for _, step := range []struct {
		profile string
		home    string
		refusal string
	}{
		{"codex-same-service", sameService, "Cannot recover parent files while its worker may be live"},
		{"deepseek", deepseek, "Parent runtime cannot be reconstructed while its worker may be live"},
	} {
		switched := session
		switched.LastProfile = step.profile
		requireNoError(t, store.SaveSession(&switched))
		controller := missingNativeHistoryController(directory, switched)
		controller.Config.Profiles[step.profile] = core.NewHarnessProfile(core.HarnessKindCodex, step.home)
		controller.Config.Bundles[switched.BundleID] = store.LocalBundle(*switched.ProjectDirectory)
		_, err := controller.recoverMissingParentData(ctx, sessionID, resumeRepair{}, alive, LifecycleWorker{})
		if err == nil || !strings.Contains(err.Error(), step.refusal) {
			t.Fatalf("repair under %s: %v, want %q", step.profile, err, step.refusal)
		}
	}
}

func TestAttachedGitGuidanceExportsFromNamedInstance(t *testing.T) {
	t.Setenv(core.InstanceEnv, "qa")
	words := attachedGitGuidance("abc").English()
	for _, kind := range []string{"patch", "bundle"} {
		if !strings.Contains(words, core.MjCommand("export --session abc --kind "+kind+" --out edits."+kind)) {
			t.Errorf("missing named-instance %s export in %q", kind, words)
		}
	}
}

func TestRetainedNativeHistoryRepairIgnoresInvalidMirrorCheckout(t *testing.T) {
	if !inMissingNativeHistoryChild(t) {
		return
	}
	installIsolatedWriter(t)
	directory := t.TempDir()
	session, _ := resumeOriginMissingNativeHistorySession(t, directory, "0123456789abcdef0123456789abcdef")
	// Falling back to the archive would restore a different native thread.
	archive := WriteCheckpointGateArchive(directory, session.ID, 0)
	archive.CreatedAt = "2000-01-01T00:00:00Z"
	session.Checkpoint = &archive
	requireNoError(t, store.SaveSession(&session))
	controller := missingNativeHistoryController(directory, session)
	controller.Config.Bundles[session.BundleID] = store.LocalBundle("/project")

	files := invalidCheckoutMirrorFiles(t, session.ID)
	history := []byte("{}\n")
	root := core.CurrentDataLayout().SessionMirrorBuildDir(session.ID, "")
	requireNoError(t, os.WriteFile(filepath.Join(root, "log"), history, 0o666))
	manifest := checkpoint.Manifest{
		Files:               append(files, repairManifestFile("native/sessions/rollout.jsonl", core.SyncTypeAppendLog, "log", uint64(len(history)), nil, []string{repairSha256Hex(history)})),
		RepositoriesCovered: []string{"project"},
		PrimaryRepository:   ctlStr("project"),
		Trigger:             "test",
		Git:                 core.GitCaptureCaptured{},
		GitOrdinals:         map[string]uint64{},
		RetainedCheckouts:   map[string]string{},
		GitNotices:          []string{},
	}
	publishTestGeneration(t, session.ID, 1, "invalid-checkout", mustMarshalManifest(t, &manifest))
	for _, scope := range []restoreScope{restoreScopeFullRestore, restoreScopeGitOnly} {
		selected, err := selectRestoreSource(&session, &controller.Config, scope, nil)
		requireNoError(t, err)
		requireLegacyArchiveSource(t, selected)
	}
	selected, err := selectRestoreSource(&session, &controller.Config, restoreScopeNativeHistory, nil)
	requireNoError(t, err)
	requireMirrorSource(t, selected)

	staging := errors.New("worker preparation requested")
	_, err = controller.recoverMissingParentData(t.Context(), session.ID, resumeRepair{}, missingNativeHistoryExecutor(), LifecycleWorker{Request: staging})
	if !errors.Is(err, staging) {
		t.Fatalf("expected native repair to reach worker preparation, got %v", err)
	}
}

func TestRetainedNativeHistoryRepairRefusesRollbackAfterClear(t *testing.T) {
	if !inMissingNativeHistoryChild(t) {
		return
	}
	installIsolatedWriter(t)
	directory := t.TempDir()
	session, _ := resumeOriginMissingNativeHistorySession(t, directory, "0123456789abcdef0123456789abcdef")
	archive := WriteCheckpointArchiveWithNativeState(directory, session.ID, 0)
	archive.CreatedAt = "2000-01-01T00:00:00Z"
	session.Checkpoint = &archive
	session.NativeSessionID = ctlStr("native-session")
	requireNoError(t, store.SaveSession(&session))
	controller := missingNativeHistoryController(directory, session)
	controller.Config.Bundles[session.BundleID] = store.LocalBundle("/project")
	// The worker changed conversations after the last handoff. The archive
	// and the session row still agree on the conversation that was cleared.
	publishDamagedConversationMirror(t, session.ID, 1, "other-thread")
	requireMirrorSource(t, verifiedNativeHistory(t, &session, &controller.Config))

	_, err := controller.recoverMissingParentData(t.Context(), session.ID, resumeRepair{},
		&RefusingExecutor{Value: "a mismatched mirror must not touch the target"}, LifecycleWorker{})
	if err == nil || !isMissingNativeHistoryError(err) {
		t.Fatalf("expected a visible native history refusal, got %v", err)
	}
	message := alternateErrorText(err)
	if !strings.Contains(message, "native session other-thread") || !strings.Contains(message, "expects native session native-session") {
		t.Fatalf("expected both native session IDs in %q", message)
	}
	stored, err := store.LoadSessionRecord(session.ID)
	requireNoError(t, err)
	if stored == nil || stored.State != core.SessionStateError || stored.LastError == nil || *stored.LastError != message {
		t.Fatalf("expected persisted mismatch refusal, got %+v", stored)
	}
}
