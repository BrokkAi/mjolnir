package daemon

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// archive_preview_excludes_unchanged_cleanup_blocker of daemon/tests.rs: the
// only test there that exercises this unit's `archive_space_preview` and
// nothing of the HTTP server.
func TestArchivePreviewExcludesUnchangedCleanupBlocker(t *testing.T) {
	skipLocalBareOnWindows(t)
	const child = "MJ_TEST_PARKED_SUBAGENT_DAEMON_CHILD"
	if _, isChild := os.LookupEnv(child); !isChild {
		directory := t.TempDir()
		home := filepath.Join(directory, "home")
		if err := os.MkdirAll(home, 0o755); err != nil {
			t.Fatal(err)
		}
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
			Env(child, "1").
			IsolatedStore(directory).
			Env(core.SessionIndexEnv, filepath.Join(directory, "sessionwiki")).
			Env("HOME", home).
			Env("XDG_DATA_HOME", filepath.Join(home, ".local/share")).
			Env("XDG_CONFIG_HOME", filepath.Join(home, ".config")))
		return
	}
	installIsolatedWriter(t)
	workspace, err := store.CreateWorkspace("Archive preview")
	if err != nil {
		t.Fatal(err)
	}
	id := "11111111111111111111111111111111"
	session := runtimeTestSession(id, workspace.ID, core.SessionStateStopped)
	temporary := os.TempDir()
	session.ProjectDirectory = &temporary
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(temporary, id)}
	blocker := "deferred target cleanup failed: deferred target cleanup kept the checkout: no verified recovery copy exists"
	session.SetLastFailure(core.SessionFailureDeferredCleanup, blocker)
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	conversation := core.MaterializedSessionEmpty(id)
	conversation.AppliedEventOrdinal = 1
	conversation.AppliedEventDigest = fmt.Sprintf("%064x", 1)
	lastActivity := int64(1_700_000_000_001)
	conversation.LastActivityAtMs = &lastActivity
	conversation.Transcript = append(conversation.Transcript, &core.TranscriptItem{
		StableID:        "prompt",
		Position:        1,
		CreatedAtMs:     1_700_000_000_001,
		LastChangedAtMs: 1_700_000_000_001,
		Body:            core.TranscriptBodyUser{Content: []json.RawMessage{json.RawMessage(`{"type":"text","text":"archive preview"}`)}},
	})
	if err := store.SaveMaterializedSession(&conversation); err != nil {
		t.Fatal(err)
	}
	skipWhenUnported(t, func() {
		// The preview reaches the selection on a blocking task, where a stub's
		// panic cannot be told from a defect; ask for it here first.
		_, _ = runtimeStateArchiveSelection(new(controller.Controller), time.Time{}, 0)
		ctx := t.Context()
		state := testRuntimeStateLoadingTheStore(t)
		loaded, err := controller.ControllerLoad()
		if err != nil {
			t.Fatal(err)
		}
		if !loaded.DeferredCleanupFailureUnchanged(id) {
			t.Fatal("expected unchanged recovery copy blocker")
		}
		older := uint32(1)
		request := client.ArchiveSpacePreviewRequest{OlderThanDays: &older}
		blocked, err := state.ArchiveSpacePreview(ctx, request)
		if err != nil {
			t.Fatal(err)
		}
		if blocked.ReclaimableSessions != 0 {
			t.Fatalf("an unchanged cleanup blocker is reclaimable: %+v", blocked)
		}
		session.LastError, session.LastFailure = nil, nil
		if err := store.SaveLifecycleSession(&session); err != nil {
			t.Fatal(err)
		}
		ready, err := state.ArchiveSpacePreview(ctx, request)
		if err != nil {
			t.Fatal(err)
		}
		if ready.ReclaimableSessions != 1 {
			t.Fatalf("a session with no blocker is not reclaimable: %+v", ready)
		}
		selection := func() []string {
			loaded, err := controller.ControllerLoad()
			if err != nil {
				t.Fatal(err)
			}
			selected, err := runtimeStateArchiveSelection(&loaded, time.Now().UTC(), 1)
			if err != nil {
				t.Fatal(err)
			}
			return selected.Ready
		}
		if got := selection(); !slices.Equal(got, []string{id}) {
			t.Fatalf("selection = %v, want [%s]", got, id)
		}
		refusal := "Archive kept this session and its recovery data because test"
		session.SetLastFailure(core.SessionFailureArchiveRecovery, refusal)
		if err := store.SaveLifecycleSession(&session); err != nil {
			t.Fatal(err)
		}
		held, err := state.ArchiveSpacePreview(ctx, request)
		if err != nil {
			t.Fatal(err)
		}
		if held.ReclaimableSessions != 0 {
			t.Fatalf("an archive-kept session is reclaimable: %+v", held)
		}
		// Words alone are not the refusal: an unrelated failure that begins
		// with them does not hold the session.
		session.SetLastFailure("", refusal+" unrelated failure")
		if err := store.SaveLifecycleSession(&session); err != nil {
			t.Fatal(err)
		}
		lookalike, err := state.ArchiveSpacePreview(ctx, request)
		if err != nil {
			t.Fatal(err)
		}
		if lookalike.ReclaimableSessions != 1 {
			t.Fatalf("a failure worded like the archive refusal holds the session: %+v", lookalike)
		}
		if got := selection(); !slices.Equal(got, []string{id}) {
			t.Fatalf("selection = %v, want [%s]", got, id)
		}
	})
}
