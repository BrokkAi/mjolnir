//go:build unix

package daemon

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestSessionCheckoutProbesReadTheRegisteredTargetDuringDrain(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	repository := controller.CommittedRepository(t)
	const id = "session-probes"
	session := controller.ManagedCloneSession(repository, id)
	session.State = core.SessionStateRunning
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(repository, id)}
	checkout, branch := session.ManagedWorktree.WorktreeRoot, session.ManagedWorktree.Branch
	if err := os.WriteFile(filepath.Join(checkout, "untracked.txt"), []byte("new file"), 0600); err != nil {
		t.Fatal(err)
	}
	config := core.DefaultConfig()
	config.Profiles[session.LastProfile] = core.NewHarnessProfile(session.HarnessKind, filepath.Join(repository, "profile"))
	config.Targets[session.TargetTemplateID] = core.TargetTemplateLocalBare{}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	runtime := testRuntimeStateLoadingTheStore(t)
	backend := NewApiBackend(client.NewSessionControl(apiControl{sessionID: id}), func(string) (core.SessionState, bool) { return core.SessionStateRunning, true }, delegationExports{runtime})
	core.UpgradeGate().BeginDraining()
	working, err := backend.SessionWorkingContext(t.Context(), id)
	if err != nil || working == nil {
		t.Fatalf("context = %#v, %v", working, err)
	}
	if working.Cwd != checkout || working.Branch != branch {
		t.Fatalf("context = %#v", working)
	}
	status, err := backend.SessionGitStatus(t.Context(), id)
	if err != nil || status == nil {
		t.Fatalf("status = %#v, %v", status, err)
	}
	if status.Checkout != checkout || status.Branch != branch {
		t.Fatalf("status = %#v", status)
	}
	found := false
	for _, change := range status.Changed {
		if change.Path == "untracked.txt" {
			found = true
		}
	}
	if !found {
		t.Fatalf("changed = %#v", status.Changed)
	}
	missing, err := backend.SessionGitStatus(t.Context(), "missing")
	if err != nil || missing != nil {
		t.Fatalf("missing = %#v, %v", missing, err)
	}
}
