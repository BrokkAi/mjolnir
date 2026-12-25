package controller

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// An accepted Move that ends on a refusal publishes the refusal's own
// sentence, in each reader's language, beside what became of the source. Any
// other failure stays behind the generic guidance: its text can name host
// paths and is for the daemon log only.
func TestFailedMovePublishesOnlyARefusalsWords(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	// One of the raw-to-workspace refusals, over the Git failure it explains.
	refusal := core.RefusalPreconditionf("The repository this session's managed checkout was created from is missing or is no longer a Git repository: %s. Restore it, then try again.", "/srv/origin").Final()
	refused := refusal.Wrap(errors.New("git rev-parse: /srv/origin/.git: not a git repository"))
	internal := fmt.Errorf("verify destination: %w", errors.New("git: /srv/secret/host-path: permission denied"))
	for _, test := range []struct {
		name, id string
		// source is the source's state after the Move gave it back.
		source core.SessionState
		err    error
		// published must appear in the public sentence, and hidden must not.
		published, hidden []string
	}{
		{
			name:      "refused, source running",
			id:        "refused-running",
			source:    core.SessionStateRunning,
			err:       fmt.Errorf("validate the Move checkpoint: %w", refused),
			published: []string{refusal.Message(), "Source retained and still running."},
			hidden:    []string{"rev-parse"},
		},
		{
			name:      "refused, source stopped",
			id:        "refused-stopped",
			source:    core.SessionStateStopped,
			err:       fmt.Errorf("validate the Move checkpoint: %w", refused),
			published: []string{refusal.Message(), "Source is stopped with a verified checkpoint."},
			hidden:    []string{"rev-parse"},
		},
		{
			name:      "internal",
			id:        "internal",
			source:    core.SessionStateRunning,
			err:       internal,
			published: []string{"Source retained and still running."},
			hidden:    []string{"/srv/secret/host-path"},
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
			if _, refused := core.RefusalOf(test.err); refused {
				if want := refusal.Words().In(l10n.For("es")); !strings.Contains(spanish, want) {
					t.Errorf("Spanish sentence lacks the refusal's Spanish words %q: %s", want, spanish)
				}
				// The quota notice publishes the recovery, and only refusals
				// coded safe for the journal.
				if strings.Contains(*out.Recovery, refusal.Message()) {
					t.Errorf("recovery carries the refusal: %s", *out.Recovery)
				}
			}
		})
	}
}
