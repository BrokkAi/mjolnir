//go:build unix

// Port of the inline test module `tests` of
// mj-daemon/src/review_host/controller_environment.rs.

package daemon

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// Review cleanup keeps the conversations left by suspend-only close while
// removing newer finished reviewers and preserving their usage accounting.
// Hard-won: #1612: startup sweep destroyed pre-existing Stopped reviewer records
func TestReviewCleanupPreservesStoppedReviewersAndRemovesOtherFinishedReviewers(t *testing.T) {
	const child = "MJ_TEST_REVIEW_CLEANUP"
	if _, isChild := os.LookupEnv(child); !isChild {
		directory := t.TempDir()
		home := filepath.Join(directory, "home")
		if err := os.MkdirAll(home, 0o755); err != nil {
			t.Fatal(err)
		}
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName("mj_daemon::review_host::controller_environment::tests", t.Name())).
			Env(child, "1").
			Env("MJ_INSTANCE", "review-cleanup-retention").
			IsolatedStore(directory).
			Env(core.SessionIndexEnv, filepath.Join(directory, "sessionwiki")).
			Env("HOME", home).
			Env("XDG_DATA_HOME", filepath.Join(home, ".local/share")).
			Env("XDG_CONFIG_HOME", filepath.Join(home, ".config")))
		return
	}
	skipWhenUnported(t, func() {
		store.InstallIsolatedTestWriter()
		workspace, err := store.CreateWorkspace("Reviewer destroy")
		if err != nil {
			t.Fatal(err)
		}
		root := t.TempDir()
		const parentID = "0123456789abcdef0123456789abcdef"
		const stoppedID = "33333333333333333333333333333333"
		const reviewerID = "44444444444444444444444444444444"
		parent := runtimeTestSession(parentID, workspace.ID, core.SessionStateRunning)
		parent.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(root, parentID)}
		if err := store.SaveSession(&parent); err != nil {
			t.Fatal(err)
		}
		for _, entry := range []struct {
			id    string
			state core.SessionState
		}{{stoppedID, core.SessionStateStopped}, {reviewerID, core.SessionStateError}} {
			reviewer := runtimeTestSession(entry.id, workspace.ID, entry.state)
			relation := runtimeTestSubagent(entry.id, parentID)
			relation.Kind = core.SubagentKindReviewer
			relation.TaskName = "review"
			if err := store.SaveSubagentSession(&reviewer, &relation); err != nil {
				t.Fatal(err)
			}
		}

		state := testRuntimeStateLoadingTheStore(t)
		environment := &ControllerEnvironment{runtimeField: new(async.OnceLock[*RuntimeState])}
		environment.runtimeField.Set(state)
		relations, err := environment.ReviewerChildren()
		if err != nil {
			t.Fatal(err)
		}
		var candidates []string
		for _, relation := range relations {
			candidates = append(candidates, relation.ChildSessionID)
		}
		if !slices.Equal(candidates, []string{reviewerID}) {
			t.Fatalf("candidates = %v", candidates)
		}

		// Even a close requested directly must preserve the historical reviewer.
		for _, closing := range []string{stoppedID, reviewerID, reviewerID} {
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			err := environment.CloseChild(ctx, closing)
			cancel()
			if err != nil {
				t.Fatal(err)
			}
		}

		stored, err := store.LoadState()
		if err != nil {
			t.Fatal(err)
		}
		if got := stored.Sessions.GetShared(stoppedID); got == nil || got.State != core.SessionStateStopped {
			t.Fatalf("the stopped reviewer = %v", got)
		}
		if !stored.Subagents.ContainsKey(stoppedID) {
			t.Fatal("the stopped reviewer lost its sub-agent record")
		}
		if stored.Sessions.ContainsKey(reviewerID) || stored.Subagents.ContainsKey(reviewerID) {
			t.Fatal("the finished reviewer was kept")
		}
		if !stored.Sessions.ContainsKey(parentID) {
			t.Fatal("the parent was removed")
		}
		database, err := sql.Open("sqlite", store.DatabasePath())
		if err != nil {
			t.Fatal(err)
		}
		defer database.Close()
		var accounted int64
		if err := database.QueryRow(
			"SELECT COUNT(*) FROM subagent_accounting WHERE child_session_id=?1 AND task_name='review'", reviewerID,
		).Scan(&accounted); err != nil {
			t.Fatal(err)
		}
		if accounted != 1 {
			t.Fatalf("accounting rows = %d", accounted)
		}
	})
}

func TestReviewRegistrationRejectsChangedHarness(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	root := t.TempDir()
	config := core.DefaultConfig()
	config.Profiles["review"] = core.NewHarnessProfile(core.HarnessKindClaude, filepath.Join(root, "profile"))
	config.Targets["local"] = core.TargetTemplateLocalBare{}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("review registration")
	if err != nil {
		t.Fatal(err)
	}
	parent := runtimeTestSession("0123456789abcdef0123456789abcdef", workspace.ID, core.SessionStateRunning)
	parent.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(root, parent.ID)}
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	remote, err := sessionruntime.SpawnRemoteSessionManager(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer remote.Shutdown.Close()
	control := remote.Control
	env := &ControllerEnvironment{manager: &control, runtimeField: new(async.OnceLock[*RuntimeState])}
	expected := core.HarnessKindCodex
	for _, role := range []core.ReviewChildRole{core.ReviewChildRoleReviewer, core.ReviewChildRoleBriefWriter} {
		reviewer := core.ResolvedReviewSettings{Profile: "review", Harness: &expected}
		_, err := env.RegisterChild(parent.ID, &reviewer, role, "review", "key", nil)
		if err == nil || !strings.Contains(err.Error(), "harness changed") {
			t.Fatalf("%v: expected harness changed, got %v", role, err)
		}
	}
}

func TestReviewLegacyPinnedProfileRegistersChild(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	root := t.TempDir()
	config := core.DefaultConfig()
	profile := "codex-high"
	config.Profiles[profile] = core.NewHarnessProfile(core.HarnessKindCodex, filepath.Join(root, "profile"))
	config.Targets["local"] = core.TargetTemplateLocalBare{}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("legacy review registration")
	if err != nil {
		t.Fatal(err)
	}
	parent := runtimeTestSession("0123456789abcdef0123456789abcdef", workspace.ID, core.SessionStateRunning)
	parent.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(root, parent.ID)}
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	backend, _ := selectionBackend(t, sameModels)
	settings := core.ReviewConfig{Legacy: &core.LegacyReview{Profile: &profile}}
	handle := &sessionruntime.ManagedSessionHandle{SessionID: parent.ID}
	reviewers, err := resolve(t.Context(), handle, &settings, backend)
	if err != nil {
		t.Fatal(err)
	}
	if len(reviewers) == 0 || reviewers[0].Harness == nil || *reviewers[0].Harness != core.HarnessKindCodex {
		t.Fatalf("reviewers = %+v", reviewers)
	}
	remote, err := sessionruntime.SpawnRemoteSessionManager(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer remote.Shutdown.Close()
	control := remote.Control
	env := &ControllerEnvironment{manager: &control, runtimeField: new(async.OnceLock[*RuntimeState])}
	child, err := env.RegisterChild(parent.ID, &reviewers[0], core.ReviewChildRoleReviewer, "review", "legacy-review", nil)
	if err != nil {
		t.Fatal(err)
	}
	if child == "" {
		t.Fatal("no child registered")
	}
	for i := 1; i < len(reviewers); i++ {
		reviewers[i].Reservation.Release()
	}
}
