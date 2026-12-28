package controller

import (
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// uploadingWakeTarget also takes the project-memory files a wake uploads.
type uploadingWakeTarget struct{ *wakeTarget }

func (w uploadingWakeTarget) ExecuteWithStdin(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	if slices.Contains(command.Args, "publish-launch") {
		return w.wakeTarget.ExecuteWithStdin(command, input)
	}
	_, err := io.Copy(io.Discard, input)
	return core.CommandOutput{}, err
}

func (w uploadingWakeTarget) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return w.ExecuteWithStdin(command, input)
}

// A wake that cannot use one of the store's tables before its start is saved
// says that this daemon's store failed, whichever table it is.
func TestAWakeReportsEveryUnreadableTableAsAStoreFailure(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !subagentParkInChild(t, parkOnLocalBare) {
		return
	}
	installIsolatedWriter(t)
	controller := wakingController(t, t.TempDir(), 0)
	session := controller.State.Sessions.GetMut(core.LatchRelaySession)
	session.NoProjectMemory = false
	requireNoError(t, store.SaveSession(session))
	met, err := store.MeetMissingTables(func() (bool, error) {
		target := newWakeTarget(t)
		target.deadBeforeStart.Store(true)
		target.failedBootJournal = &failedBootJournal{path: filepath.Join(t.TempDir(), core.RelayStateFile), marker: failedBootMarkerAbsent}
		executor := uploadingWakeTarget{target}
		admission := store.SessionAdmission(core.LatchRelaySession)
		defer admission.Release()
		saved := false
		err := controller.UnparkSession(t.Context(), &admission, core.LatchRelaySession, nil, func() { saved = true }, executor, prepareTestWake(t, &controller, t.Context(), executor), nil)
		return saved, err
	})
	requireNoError(t, err)
	for _, table := range []string{"worker_restart_intents", "environment_workers", "session_memory_keys", "session_restart_intents", "sessions"} {
		if !slices.Contains(met, table) {
			t.Errorf("the wake did not need %s", table)
		}
	}
}

// OpenCode's logins are in a database of its own. A wake that cannot read that
// one fails; waiting for this daemon's store would not help.
func TestAnUnreadableOpenCodeDatabaseIsNoStoreFailure(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !subagentParkInChild(t, parkOnLocalBare) {
		return
	}
	installIsolatedWriter(t)
	root := t.TempDir()
	controller := wakingController(t, root, 0)
	home := filepath.Join(root, "opencode")
	data, _ := core.HarnessKindOpenCode.NestedDataDir(home)
	requireNoError(t, os.MkdirAll(data, 0o777))
	requireNoError(t, os.WriteFile(filepath.Join(data, "opencode.db"), []byte(strings.Repeat("this is no database ", 100)), 0o600))
	controller.Config.Profiles["opencode"] = core.NewHarnessProfile(core.HarnessKindOpenCode, home)
	session := controller.State.Sessions.GetMut(core.LatchRelaySession)
	session.LastProfile, session.HarnessKind = "opencode", core.HarnessKindOpenCode
	requireNoError(t, store.SaveSession(session))
	executor := newWakeTarget(t)
	admission := store.SessionAdmission(core.LatchRelaySession)
	defer admission.Release()
	err := controller.UnparkSession(t.Context(), &admission, core.LatchRelaySession, nil, nil, executor, prepareTestWake(t, &controller, t.Context(), executor), nil)
	if err == nil || !strings.Contains(err.Error(), "read OpenCode logins") || store.IsLocalFailure(err) {
		t.Fatalf("wake = %v; local store failure = %v, want OpenCode's own failure", err, store.IsLocalFailure(err))
	}
}
