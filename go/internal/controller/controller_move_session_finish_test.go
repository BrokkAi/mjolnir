package controller

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// An accepted Move that ends on a refusal publishes the refusal's own
// sentence, in each reader's language, beside what became of the source. Any
// other failure stays behind the generic guidance: its text can name host
// paths and is for the daemon log only. The Move keeps the refusal, so each
// later rewrite of the sentence from the Move record keeps it too.
func TestFailedMovePublishesOnlyARefusalsWords(t *testing.T) {
	const (
		rewriteCleanup        = "cleanup finished"
		rewriteMissingArchive = "missing archive"
		rewriteInPlaceSource  = "in-place source"
	)
	if !inIsolatedStore(t) {
		return
	}
	t.Setenv(core.InstanceEnv, "-work")
	installIsolatedWriter(t)
	// One of the raw-to-workspace refusals, over the Git failure it explains.
	refusal := core.RefusalPreconditionf("The repository this session's managed checkout was created from is missing or is no longer a Git repository. Restore it")
	refused := refusal.Wrap(errors.New("git rev-parse: /srv/origin/.git: not a git repository"))
	ctl, _ := interruptedLocalSuspendFixture(t, t.TempDir(), "move-missing")
	ctl.State.Sessions.IndexMut("move-missing").ProjectDirectory = ctlStr("/gone")
	missingErr := ctl.missingCheckoutRefusal("move-missing", &missingDirectory{path: "/gone"}, true, CheckpointRetryAfterRepair, nil)
	missing, _ := core.RefusalOf(missingErr)
	internal := fmt.Errorf("verify destination: %w", errors.New("git: /srv/secret/host-path: permission denied"))
	for _, test := range []struct {
		name, id string
		// source is the source's state after the Move gave it back.
		source core.SessionState
		err    error
		// published must appear in the public sentence, and hidden must not.
		published, hidden []string
		// rewrite is the path that later rewrites the sentence from the
		// Move record, and rewritten must appear in what it publishes.
		rewrite   string
		rewritten []string
	}{
		{
			name:      "refused, source running",
			id:        "refused-running",
			source:    core.SessionStateRunning,
			err:       fmt.Errorf("validate the Move checkpoint: %w", refused),
			published: []string{refusal.Message(), "Source retained and still running."},
			hidden:    []string{"rev-parse"},
			rewrite:   rewriteInPlaceSource,
			rewritten: []string{refusal.Message(), "Source retained and still running."},
		},
		{
			name:      "refused, source stopped",
			id:        "refused-stopped",
			source:    core.SessionStateStopped,
			err:       fmt.Errorf("validate the Move checkpoint: %w", refused),
			published: []string{refusal.Message(), "Source is stopped with a verified checkpoint.", "mj --instance=-work resume --session move-refused-stopped"},
			hidden:    []string{"rev-parse"},
			rewrite:   rewriteMissingArchive,
			rewritten: []string{refusal.Message(), "Source is stopped with a verified checkpoint.", "mj --instance=-work resume --session move-refused-stopped"},
		},
		{
			name:      "missing checkout",
			id:        "missing",
			source:    core.SessionStateStopped,
			err:       &missingMoveSource{refusal: missingErr},
			published: []string{missing.Message()},
			hidden:    []string{"/gone"},
			rewrite:   rewriteMissingArchive,
			rewritten: []string{missing.Message()},
		},
		{
			name:      "refused, destination cleanup",
			id:        "cleanup",
			source:    core.SessionStateRunning,
			err:       refused,
			published: []string{refusal.Message(), "Automatic EC2 cleanup is pending"},
			hidden:    []string{"rev-parse"},
			rewrite:   rewriteCleanup,
			rewritten: []string{refusal.Message(), "EC2 destination cleaned up"},
		},
		{
			name:      "internal",
			id:        "internal",
			source:    core.SessionStateRunning,
			err:       internal,
			published: []string{"Source retained and still running."},
			hidden:    []string{"/srv/secret/host-path"},
			rewrite:   rewriteInPlaceSource,
			rewritten: []string{"Source retained and still running."},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			checkout := filepath.Join(dir, "checkout")
			requireNoError(t, os.MkdirAll(checkout, 0o700))
			config := core.DefaultConfig()
			config.Targets["local-bare"] = core.TargetTemplateLocalBare{}
			session := store.CheckpointTestSession("move-" + test.id)
			session.State = test.source
			session.TargetTemplateID = "local-bare"
			session.ProjectDirectory = &checkout
			operation := SourceRecoveryOperation(&session)
			operation.OperationID = session.ID
			if test.source == core.SessionStateStopped {
				session.Target = nil
				session.Checkpoint = &core.CheckpointMetadata{ArchivePath: filepath.Join(dir, "source.tar"), Sha256: strings.Repeat("a", 64), CreatedAt: session.CreatedAt}
				operation.Phase = core.MovePhaseRestoring
			} else {
				// An in-place Move refused before it fenced the worker.
				session.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(dir, "workers", session.ID)}
				operation.InPlace = true
				operation.Phase = core.MovePhaseCapturing
			}
			if test.rewrite == rewriteCleanup {
				operation.InPlace = false
				operation.SourceTarget = session.Target
				operation.PreparedDestination = &core.PreparedMoveDestination{
					Runtime: core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{}),
					State:   core.PreparedDestinationStateCleanupPending{},
				}
			}
			requireNoError(t, store.SaveSession(&session))
			requireNoError(t, store.SaveMoveOperation(&operation))
			controller := Controller{Config: config, State: core.NewStateState()}
			controller.State.Sessions.Insert(session.ID, session)

			out, err := controller.FinishMoveResult(&operation, async.Result[struct{}]{Err: test.err}, core.ProcessExecutor{})
			requireNoError(t, err)
			if out.Outcome != "failed" || out.PublicWords == nil || out.PublicError == nil || out.Recovery == nil {
				t.Fatalf("outcome = %+v", out)
			}
			stored, err := store.LoadSessionRecord(session.ID)
			requireNoError(t, err)
			if stored.LastError == nil || *stored.LastError != *out.PublicError {
				t.Fatalf("stored last error %v, published %q", stored.LastError, *out.PublicError)
			}
			english, spanish := out.PublicWords.English(), out.PublicWords.In(l10n.For("es"))
			for _, want := range test.published {
				if !strings.Contains(english, want) {
					t.Errorf("published sentence lacks %q: %s", want, english)
				}
			}
			for _, unwanted := range test.hidden {
				for _, text := range []string{english, spanish, *out.Recovery} {
					if strings.Contains(text, unwanted) {
						t.Errorf("published text names %q: %s", unwanted, text)
					}
				}
			}
			if _, isMissing := test.err.(*missingMoveSource); isMissing {
				if *out.Recovery != missing.Message() {
					t.Errorf("missing source recovery = %q", *out.Recovery)
				}
			} else if _, refused := core.RefusalOf(test.err); refused {
				if want := refusal.Words().In(l10n.For("es")); !strings.Contains(spanish, want) {
					t.Errorf("Spanish sentence lacks the refusal's Spanish words %q: %s", want, spanish)
				}
				// The quota notice publishes the recovery, and only refusals
				// coded safe for the journal.
				if strings.Contains(*out.Recovery, refusal.Message()) {
					t.Errorf("recovery carries the refusal: %s", *out.Recovery)
				}
			}
			saved, err := store.LoadMoveOperation(session.ID)
			requireNoError(t, err)
			if saved == nil {
				t.Fatal("failed Move absent from store")
			}
			r, isRefusal := core.RefusalOf(test.err)
			if (saved.Refusal != nil) != isRefusal {
				t.Fatalf("persisted refusal = %+v", saved.Refusal)
			}
			controller.State.Sessions.Insert(session.ID, *stored)
			switch test.rewrite {
			case rewriteCleanup:
				// The pending EC2 cleanup finished.
				saved.PreparedDestination.State = core.PreparedDestinationStateReleased{}
				requireNoError(t, RecordFinishedMoveRecovery(&controller.State, saved))
			case rewriteMissingArchive:
				// Startup finds the Move's archive gone.
				saved.Checkpoint = session.Checkpoint
				requireNoError(t, recordMissingMoveArchives(&controller.State, []core.MoveOperation{*saved}))
			case rewriteInPlaceSource:
				// Startup settles an in-place row an older release left
				// with a sealed source.
				saved.RecoverySession = stored
				requireNoError(t, releaseInPlaceMoveSources(&controller.State, []core.MoveOperation{*saved}))
			default:
				t.Fatalf("unknown rewrite %q", test.rewrite)
			}
			rewritten, err := store.LoadSessionRecord(session.ID)
			requireNoError(t, err)
			if rewritten.LastError == nil || *rewritten.LastError == english {
				t.Fatal("recovery did not rewrite the published sentence")
			}
			for _, want := range test.rewritten {
				if !strings.Contains(*rewritten.LastError, want) {
					t.Errorf("rewritten sentence lacks %q: %s", want, *rewritten.LastError)
				}
			}
			if _, ok := test.err.(*missingMoveSource); ok {
				want := failedMoveMessage(nil, false, missing.Words(), saved.OperationID)
				if *rewritten.LastError != want.English() {
					t.Errorf("missing checkout should be the only guidance: %s", *rewritten.LastError)
				}
			}
			core.MoveMachineStep(saved, core.MoveMachineEventRetry(saved.Queue))
			if saved.Refusal != nil {
				t.Error("retry kept the previous refusal")
			}
			for _, lang := range []l10n.Language{"en", "fr"} {
				loc := l10n.For(lang)
				text := rewritten.LastErrorWords().In(loc)
				if isRefusal && !strings.Contains(text, r.Sentence().In(loc)) {
					t.Errorf("rewritten %s sentence lacks refusal: %s", lang, text)
				}
				for _, hidden := range test.hidden {
					if strings.Contains(text, hidden) {
						t.Errorf("rewritten sentence names %q: %s", hidden, text)
					}
				}
			}
		})
	}
}

func TestMissingMoveArchiveKeepsCheckoutPathPrivate(t *testing.T) {
	state := core.NewStateState()
	session := store.CheckpointTestSession("missing-archive")
	checkout := filepath.Join(t.TempDir(), "private-checkout")
	project := filepath.Join(checkout, "subdirectory")
	session.ManagedWorktree = &core.ManagedWorktree{WorktreeRoot: checkout}
	session.ProjectDirectory = &project
	state.Sessions.Insert(session.ID, session)
	state.EnvironmentOwners.Insert(session.ID, session.ID)
	operation := SourceRecoveryOperation(&session)
	operation.Phase = core.MovePhaseFailed
	operation.RecoverySession = &session
	operation.Checkpoint = &core.CheckpointMetadata{ArchivePath: filepath.Join(t.TempDir(), "missing.zip")}
	logs := core.NewCapturedLog()
	previous := slog.Default()
	slog.SetDefault(slog.New(logs))
	forgot := forgetMissingMoveArchives(&operation)
	_, recovery := reportFailedMove(&operation, &state, false, nil, false)
	slog.SetDefault(previous)
	if !forgot {
		t.Fatal("missing archive was not forgotten")
	}
	if warnings := strings.Join(logs.At(slog.LevelWarn), "\n"); strings.Count(warnings, fmt.Sprintf("checkout=%q", checkout)) != 1 {
		t.Errorf("missing full worktree root in daemon log: %s", warnings)
	}
	words := recovery.English()
	if strings.Contains(words, checkout) || !strings.Contains(words, "daemon log") || !strings.Contains(words, "copy out") {
		t.Errorf("unexpected missing archive guidance: %s", words)
	}
	session.ManagedWorktree = nil
	session.ProjectDirectory = nil
	if words := reportMissingMoveCheckpoint(&operation).English(); strings.Contains(words, "daemon log") {
		t.Errorf("bundle workspace has no recorded checkout path: %s", words)
	}
}

func TestRetryMissingMoveArchiveLogsRetainedCheckout(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	dir := t.TempDir()
	checkout := filepath.Join(dir, "retained")
	session := store.CheckpointTestSession("retry-missing-archive")
	session.State = core.SessionStateError
	session.ProjectDirectory = &checkout
	session.TargetTemplateID = "local-bare"
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(dir, "workers", session.ID)}
	requireNoError(t, store.SaveSession(&session))
	// An older daemon already cleared the archive without logging the checkout.
	operation := SourceRecoveryOperation(&session)
	operation.Phase = core.MovePhaseFailed
	operation.RecoverySession = &session
	requireNoError(t, store.SaveMoveOperation(&operation))
	controller := Controller{Config: core.DefaultConfig(), State: core.NewStateState()}
	controller.State.Sessions.Insert(session.ID, session)
	catalog := profilecatalog.NewProfileCatalog(t.Context())
	logs := core.NewCapturedLog()
	previous := slog.Default()
	slog.SetDefault(slog.New(logs))
	t.Cleanup(func() { slog.SetDefault(previous) })
	_, err := controller.PrepareMoveSessionControlled(t.Context(), catalog, operation.Selection, core.ProcessExecutor{}, nil, nil)
	refusal, ok := core.RefusalOf(err)
	if !ok || !refusal.IsFinal() || !strings.Contains(refusal.Message(), "daemon log") || strings.Contains(refusal.Message(), checkout) {
		t.Fatalf("unexpected retry refusal: %v", err)
	}
	warnings := strings.Join(logs.At(slog.LevelWarn), "\n")
	for key, value := range map[string]string{"session_id": session.ID, "reference": operation.OperationID, "checkout": checkout} {
		if !strings.Contains(warnings, fmt.Sprintf("%s=%q", key, value)) {
			t.Errorf("missing %s in warning: %s", key, warnings)
		}
	}
}
