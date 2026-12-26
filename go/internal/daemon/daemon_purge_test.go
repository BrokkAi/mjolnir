//go:build unix

package daemon

import (
	"bytes"
	"context"
	"crypto/sha1"
	"log/slog"
	"path/filepath"
	"slices"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestPurgeUntrackedAllReportsAMissingArchiveAndStillPurgesTheRest(t *testing.T) {
	if daemonPurgeChild(t) {
		return
	}
	installIsolatedWriter(t)
	const first = "11111111111111111111111111111111"
	missing := "22222222222222222222222222222222"
	const next = "33333333333333333333333333333333"
	a := daemonPurgeSave(t, first)
	b := daemonPurgeSave(t, missing)
	requireNoError(t, os.Remove(b.ArchivePath))
	c := daemonPurgeSave(t, next)
	state, _, _ := testRuntimeStateLoadingTheStoreWithLiveRecovery(t)
	_, err := state.purgeUntracked(context.Background(), server.PurgeUntrackedRequest{SessionID: &missing}, new(atomic.Bool))
	if err == nil || !strings.Contains(err.Error(), "missing") || !strings.Contains(err.Error(), missing) {
		t.Fatalf("single: %v", err)
	}
	for _, path := range []string{a.ArchivePath, c.ArchivePath} {
		_, err := os.Stat(path)
		requireNoError(t, err)
	}
	report, err := state.purgeUntracked(context.Background(), server.PurgeUntrackedRequest{All: true}, new(atomic.Bool))
	requireNoError(t, err)
	if len(report.Sessions) != 3 {
		t.Fatalf("sessions: %+v", report.Sessions)
	}
	for i, want := range []struct {
		id     string
		status server.PurgeUntrackedStatus
	}{{first, server.PurgeUntrackedStatusPurged}, {missing, server.PurgeUntrackedStatusFailed}, {next, server.PurgeUntrackedStatusPurged}} {
		row := report.Sessions[i]
		if row.SessionID != want.id || row.Status != want.status {
			t.Fatalf("row: %+v", row)
		}
	}
	if report.Sessions[0].BytesReclaimed == 0 || report.Sessions[2].BytesReclaimed == 0 || report.Sessions[1].BytesReclaimed != 0 || report.Sessions[1].Reason == nil || !strings.Contains(*report.Sessions[1].Reason, "missing") || report.TotalBytesReclaimed != report.Sessions[0].BytesReclaimed+report.Sessions[2].BytesReclaimed {
		t.Fatalf("report: %+v", report)
	}
	for _, path := range []string{a.ArchivePath, c.ArchivePath} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("archive exists or stat failed: %v", err)
		}
	}
	loaded, err := store.LoadState()
	requireNoError(t, err)
	if loaded.Sessions.Index(first).Checkpoint.Sha256 == a.Sha256 || loaded.Sessions.Index(next).Checkpoint.Sha256 == c.Sha256 {
		t.Fatal("archive was not rewritten")
	}
	kept := loaded.Sessions.Index(missing).Checkpoint
	if kept.ArchivePath != b.ArchivePath || kept.Sha256 != b.Sha256 {
		t.Fatalf("missing checkpoint: %+v", kept)
	}
	if _, err := os.Stat(b.ArchivePath); !os.IsNotExist(err) {
		t.Fatalf("missing archive: %v", err)
	}
}

func TestPurgeUntrackedHandoffClosesWhileARewriteWaitsToCommit(t *testing.T) {
	if daemonPurgeChild(t) {
		return
	}
	installIsolatedWriter(t)
	const skipped = "11111111111111111111111111111111"
	const rewrite = "22222222222222222222222222222222"
	session := store.CheckpointTestSession(skipped)
	session.State = core.SessionStateStopped
	session.Checkpoint = nil
	requireNoError(t, store.SaveSession(&session))
	archive := daemonPurgeSave(t, rewrite)
	original, err := os.ReadFile(archive.ArchivePath)
	requireNoError(t, err)
	state, _, _ := testRuntimeStateLoadingTheStoreWithLiveRecovery(t)
	pause := controller.Arm()
	type observed struct {
		blocked, closed bool
		held            []string
	}
	observations := make(chan observed, 1)
	go func() {
		blocked := pause.WaitUntilBlocked(60 * time.Second)
		var held []string
		var closed bool
		if blocked {
			held = state.sessionGate().ForegroundReservationLabels(rewrite)
			closed = core.UpgradeGate().TryClose()
		}
		pause.Release()
		observations <- observed{blocked, closed, held}
	}()
	report, err := state.purgeUntracked(context.Background(), server.PurgeUntrackedRequest{All: true}, new(atomic.Bool))
	requireNoError(t, err)
	observation := <-observations
	if !observation.blocked || !observation.closed || !slices.Equal(observation.held, []string{"purge untracked"}) {
		t.Fatalf("handoff: %+v", observation)
	}
	if len(report.Sessions) != 2 {
		t.Fatalf("report: %+v", report)
	}
	for i, want := range []struct{ id, reason string }{{skipped, "session has no checkpoint"}, {rewrite, "daemon is shutting down"}} {
		row := report.Sessions[i]
		if row.SessionID != want.id || row.Status != server.PurgeUntrackedStatusSkipped || row.Reason == nil || *row.Reason != want.reason {
			t.Fatalf("row: %+v", row)
		}
	}
	if report.TotalBytesReclaimed != 0 {
		t.Fatalf("report: %+v", report)
	}
	got, err := os.ReadFile(archive.ArchivePath)
	requireNoError(t, err)
	if !bytes.Equal(got, original) {
		t.Fatal("original archive changed")
	}
	loaded, err := store.LoadState()
	requireNoError(t, err)
	held := loaded.Sessions.Index(rewrite).Checkpoint
	if held.ArchivePath != archive.ArchivePath || held.Sha256 != archive.Sha256 {
		t.Fatalf("checkpoint: %+v", held)
	}
	entries, err := os.ReadDir(filepath.Dir(archive.ArchivePath))
	requireNoError(t, err)
	var names []string
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".hel.zip") || strings.Contains(entry.Name(), ".tmp") {
			names = append(names, entry.Name())
		}
	}
	if !slices.Equal(names, []string{filepath.Base(archive.ArchivePath)}) {
		t.Fatalf("archives: %v", names)
	}
	if held := state.sessionGate().ForegroundReservationLabels(rewrite); len(held) != 0 {
		t.Fatalf("admission retained: %v", held)
	}
}

func TestPurgeUntrackedSkipsABusyLifecycleAndRewritesAStoppedLegacyArchive(t *testing.T) {
	if daemonPurgeChild(t) {
		return
	}
	installIsolatedWriter(t)
	var logs lockedBuffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	busy, purge, unknown := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "cccccccccccccccccccccccccccccccc"
	a := daemonPurgeSave(t, busy)
	b := daemonPurgeSave(t, purge, func(repo *checkpoint.RepositorySnapshot) {
		// An empty pack: the stash commit cannot be found in it.
		pack := []byte("PACK\x00\x00\x00\x02\x00\x00\x00\x00")
		trailer := sha1.Sum(pack)
		repo.Metadata.StashStack = []core.SavedStashEntry{{Commit: strings.Repeat("c", 40), Message: "private stash words"}}
		repo.CommittedBundle = append(append([]byte("# v2 git bundle\n\n"), pack...), trailer[:]...)
	})
	aBytes, err := os.ReadFile(a.ArchivePath)
	requireNoError(t, err)
	bBytes, err := os.ReadFile(b.ArchivePath)
	requireNoError(t, err)
	state, _, _ := testRuntimeStateLoadingTheStoreWithLiveRecovery(t)
	started, release := make(chan struct{}), make(chan struct{})
	ctx := context.Background()
	watch, err := state.startOrJoinLifecycle(ctx, busy, lifecycleKindResume, func(ctx context.Context, _ *RuntimeState, _ string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
		close(started)
		<-release
		return daemonLifecycleResultDone{}, nil
	})
	requireNoError(t, err)
	<-started
	dry, err := state.purgeUntracked(ctx, server.PurgeUntrackedRequest{All: true, DryRun: true}, new(atomic.Bool))
	requireNoError(t, err)
	if !dry.DryRun || len(dry.Sessions) != 2 || dry.Sessions[0].SessionID != busy || dry.Sessions[0].Status != server.PurgeUntrackedStatusSkipped || dry.Sessions[0].Reason == nil || *dry.Sessions[0].Reason != lifecycleBusy.English() || dry.Sessions[1].SessionID != purge || dry.Sessions[1].Status != server.PurgeUntrackedStatusDryRun {
		t.Fatalf("dry: %+v", dry)
	}
	inspected, err := checkpoint.VerifyArchiveStreaming(b.ArchivePath)
	requireNoError(t, err)
	var excess uint64
	for _, p := range inspected.Manifest.Payloads {
		if (p.Role.Kind == core.PayloadRoleGitUntrackedTar || p.Role.Kind == core.PayloadRoleGitLinkedWorktreeUntrackedTar) && p.Size > 1024 {
			excess += p.Size - 1024
		}
	}
	if dry.Sessions[1].BytesReclaimed == 0 || dry.Sessions[1].BytesReclaimed >= excess || dry.TotalBytesReclaimed != dry.Sessions[1].BytesReclaimed {
		t.Fatalf("dry: %+v excess %d", dry, excess)
	}
	for _, pair := range []struct {
		path string
		want []byte
	}{{a.ArchivePath, aBytes}, {b.ArchivePath, bBytes}} {
		got, err := os.ReadFile(pair.path)
		requireNoError(t, err)
		if !bytes.Equal(got, pair.want) {
			t.Fatal("dry run changed archive")
		}
	}
	_, err = state.purgeUntracked(ctx, server.PurgeUntrackedRequest{SessionID: &busy}, new(atomic.Bool))
	if e, ok := err.(*PurgeUntrackedError); !ok {
		t.Fatalf("conflict: %v", err)
	} else if _, ok := e.Failure.(server.PurgeUntrackedFailureConflict); !ok || !strings.Contains(err.Error(), busy) || !strings.Contains(err.Error(), lifecycleBusy.English()) {
		t.Fatalf("conflict: %v", err)
	}
	_, err = state.purgeUntracked(ctx, server.PurgeUntrackedRequest{SessionID: &unknown}, new(atomic.Bool))
	if e, ok := err.(*PurgeUntrackedError); !ok {
		t.Fatalf("missing: %v", err)
	} else if _, ok := e.Failure.(server.PurgeUntrackedFailureNotFound); !ok || !strings.Contains(err.Error(), unknown) {
		t.Fatalf("missing: %v", err)
	}
	live, err := state.purgeUntracked(ctx, server.PurgeUntrackedRequest{All: true}, new(atomic.Bool))
	requireNoError(t, err)
	if live.DryRun || len(live.Sessions) != 2 || live.Sessions[0].Status != server.PurgeUntrackedStatusSkipped || live.Sessions[0].Reason == nil || *live.Sessions[0].Reason != lifecycleBusy.English() || live.Sessions[1].Status != server.PurgeUntrackedStatusPurged || live.Sessions[1].BytesReclaimed == 0 || live.Sessions[1].BytesReclaimed >= excess {
		t.Fatalf("live: %+v", live)
	}
	if _, err := os.Stat(b.ArchivePath); !os.IsNotExist(err) {
		t.Fatalf("old archive: %v", err)
	}
	got, err := os.ReadFile(a.ArchivePath)
	requireNoError(t, err)
	if !bytes.Equal(got, aBytes) {
		t.Fatal("busy archive changed")
	}
	loaded, err := store.LoadState()
	requireNoError(t, err)
	rewritten := loaded.Sessions.Index(purge).Checkpoint
	if rewritten.ArchivePath == b.ArchivePath || rewritten.Sha256 == b.Sha256 {
		t.Fatalf("rewritten: %+v", rewritten)
	}
	info, err := os.Stat(rewritten.ArchivePath)
	requireNoError(t, err)
	if live.Sessions[1].BytesReclaimed != uint64(len(bBytes))-uint64(info.Size()) {
		t.Fatal("wrong bytes reclaimed")
	}
	verified, err := checkpoint.VerifyArchiveStreaming(rewritten.ArchivePath)
	requireNoError(t, err)
	if verified.ArchiveSha256 != rewritten.Sha256 {
		t.Fatal("wrong digest")
	}
	kept := loaded.Sessions.Index(busy).Checkpoint
	if kept.ArchivePath != a.ArchivePath || kept.Sha256 != a.Sha256 {
		t.Fatalf("busy checkpoint: %+v", kept)
	}
	close(release)
	_, err = runtimeStateWaitLifecycleResult(ctx, watch)
	requireNoError(t, err)
	released, err := state.purgeUntracked(ctx, server.PurgeUntrackedRequest{SessionID: &busy}, new(atomic.Bool))
	requireNoError(t, err)
	if len(released.Sessions) != 1 || released.Sessions[0].Status != server.PurgeUntrackedStatusPurged || released.Sessions[0].BytesReclaimed == 0 {
		t.Fatalf("released: %+v", released)
	}
	if _, err := os.Stat(a.ArchivePath); !os.IsNotExist(err) {
		t.Fatalf("old archive: %v", err)
	}

	clean, err := state.purgeUntracked(ctx, server.PurgeUntrackedRequest{SessionID: &purge}, new(atomic.Bool))
	requireNoError(t, err)
	row := clean.Sessions[0]
	if row.Status != server.PurgeUntrackedStatusSkipped || row.Reason == nil || *row.Reason != "untracked payloads are already empty" {
		t.Fatalf("clean: %+v", row)
	}
	for _, r := range []server.PurgeUntrackedSession{dry.Sessions[1], live.Sessions[1], row} {
		if len(r.WarningWords) != 1 || len(r.Warnings) != 1 || r.Warnings[0] != r.WarningWords[0].English() || !strings.HasPrefix(r.WarningWords[0].In(l10n.For("fr")), "dépôt project : impossible de vérifier") {
			t.Fatalf("warnings: %+v", r)
		}
	}
	// A browser reads only how many warnings a row had, so the daemon log
	// names the session of each one, once per purge that reported it. The
	// terminal reads the stash message; the log keeps it out.
	if !strings.Contains(row.Warnings[0], "private stash words") {
		t.Fatalf("terminal warning = %q", row.Warnings[0])
	}
	text := logs.String()
	if strings.Contains(text, "private stash words") {
		t.Fatalf("the daemon log holds the stash message: %s", text)
	}
	var logged []string
	for _, line := range strings.Split(text, "\n") {
		if strings.Contains(line, "repository_id=project") {
			logged = append(logged, line)
		}
	}
	if len(logged) != 3 {
		t.Fatalf("logged warnings = %q, want one for each of the dry run, the purge and the clean skip", logged)
	}
	for _, line := range logged {
		if !strings.Contains(line, `level=WARN msg="stash commit is not in the archived bundle" session_id=`+purge+` repository_id=project commit=`+strings.Repeat("c", 40)) {
			t.Fatalf("logged warning = %q", line)
		}
	}
}
