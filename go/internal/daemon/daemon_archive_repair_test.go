package daemon

import (
	"context"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Both replacement origins advertise the archived commit on main.
type archiveRepairOrigin struct {
	statusExecutor
	commit string
}

func (o archiveRepairOrigin) Execute(cmd *core.CommandSpec) (core.CommandOutput, error) {
	switch cmd.Purpose {
	case "list checkpoint source refs":
		return core.CommandOutput{Stdout: []byte(o.commit + "\trefs/heads/main\n")}, nil
	case "list checkpoint source commits":
		return core.CommandOutput{Stdout: []byte(o.commit + "\n")}, nil
	}
	return core.CommandOutput{}, nil
}

func TestArchivePreventsPendingOriginRepairFromRecreatingSession(t *testing.T) {
	if !resumeInIsolatedLiveParentTest(t) {
		return
	}
	installIsolatedWriter(t)
	const id = "11111111111111111111111111111111"
	const origin = "https://fetch.example.test/project.git"
	session := runtimeTestSession(id, core.DefaultWorkspaceID, core.SessionStateStopped)
	session.Project = &core.ProjectBundleSnapshot{
		Bundle:         store.LocalBundle(t.TempDir()),
		Identities:     map[string]core.RepositoryIdentity{"project": core.RepositoryIdentityFromRemote(origin)},
		NetworkSources: map[string]core.NetworkGitSource{"project": {FetchURL: origin}},
	}
	archive := controller.WriteNetworkCheckpointArchive(t.TempDir(), id, 1)
	session.Checkpoint = &archive
	resumeSaveSession(t, &session)
	state := testRuntimeStateLoadingTheStore(t)
	loaded, err := controller.ControllerLoad()
	resumeMust(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), resumeTestTimeout)
	defer cancel()
	source := archiveRepairOrigin{commit: controller.NetworkCheckpointRepository(id).Metadata.HeadCommit}
	prepare := func(replacement string) *controller.VerifiedResumeOrigin {
		t.Helper()
		prepared, err := loaded.PrepareResumeRepositoryOrigin(ctx, id, "project", replacement, source)
		resumeMust(t, err)
		repair, ok := prepared.(controller.ResumeOriginPreparationVerified)
		if !ok {
			t.Fatalf("repair preparation = %T", prepared)
		}
		return repair.Value
	}
	_, err = saveVerifiedResumeOrigin(ctx, state, id, &loaded, prepare("acme/moved"))
	resumeMust(t, err)
	if got := resumeDurableRecord(t, id).Project.NetworkSources["project"].FetchURL; got != "https://github.com/acme/moved.git" {
		t.Fatalf("saved source = %q", got)
	}
	repair := prepare("acme/another")

	// Pause the save at the same exclusion that archive holds through
	// deletion. The turn cancellation tells us the save is waiting.
	guard, turn, started := state.sessionManager.SessionGate.ProjectMemorySyncSlot(id).StartTurn()
	if !started {
		t.Fatal("the live sync slot was busy")
	}
	defer guard.Release()
	done := make(chan error, 1)
	go func() {
		_, err := saveVerifiedResumeOrigin(ctx, state, id, &loaded, repair)
		done <- err
	}()
	select {
	case <-turn.Done():
	case err := <-done:
		t.Fatalf("repair finished before taking the sync slot: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	resumeMust(t, store.DeleteSession(id))
	guard.Release()
	if err := <-done; err == nil || ctx.Err() != nil {
		t.Fatalf("expected the archived session to invalidate the repair, got %v", err)
	}
	if resumeDurableRecord(t, id) != nil {
		t.Fatal("the old repair recreated the archived session")
	}
}
