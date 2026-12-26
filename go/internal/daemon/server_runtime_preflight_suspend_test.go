package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/server"
)

// controllerAnswerExports answers every operation controllerAnswer decides
// for with err.
type controllerAnswerExports struct {
	ExportRuntime
	err error
}

func (e controllerAnswerExports) SuspendPreflight(context.Context, string, bool, bool, bool) (core.SuspendPreflight, error) {
	return core.SuspendPreflight{}, e.err
}

func (e controllerAnswerExports) ResolveSuspendBlockers(context.Context, string) (core.ResolveSuspendBlockersResponse, error) {
	return core.ResolveSuspendBlockersResponse{}, e.err
}

func (e controllerAnswerExports) PreviewContainerUpgrade(context.Context, string) (core.ContainerUpgradePreview, error) {
	return core.ContainerUpgradePreview{}, e.err
}

func (e controllerAnswerExports) ProjectCatalog(context.Context, bool, bool) (core.ProjectCatalogView, error) {
	return core.ProjectCatalogView{}, e.err
}

// A suspend preflight, a fix of suspend blockers, a container upgrade preview
// and the project catalog hand a refusal the person can act on, and a
// handoff, to the request as they are, so the answer keeps the refusal's
// words for the reader's language and the handoff's retry marks. A Git or SSH
// failure is an operation that could not complete: the browser is told only
// that, and the error chain stays in the daemon's log. A terminal reads the
// failure itself.
func TestAControllerAnswerTellsARefusalFromAnOperationThatFailed(t *testing.T) {
	const private = "/home/private/project"
	infrastructure := fmt.Errorf("inventory repository %s: %w", private, errors.New("git status failed: ssh: connect to host builder.invalid port 22: Connection refused"))
	refusal := core.RefusalPreconditionf("Orchestrators with their own placement are not yet supported on Windows targets (#1791)").Wrap(errors.New(private))
	handoff := core.RefusalPreconditionf("daemon upgrade handoff is underway").WithCode(core.HandoffRefusalCode)
	type answer struct {
		failure *server.PreflightFailureController
		err     error
	}
	answerOf := func(failed bool, failure server.PreflightFailureController, err error) answer {
		if failed {
			return answer{failure: &failure, err: err}
		}
		return answer{err: err}
	}
	for _, operation := range []struct {
		name string
		ask  func(ctx context.Context, backend *ApiBackend, direct bool) answer
	}{
		{"suspend preflight", func(ctx context.Context, backend *ApiBackend, direct bool) answer {
			result, err := backend.SuspendPreflight(ctx, "session-1", false, false, false, direct)
			return answerOf(result.Failed, result.Err, err)
		}},
		{"resolve suspend blockers", func(ctx context.Context, backend *ApiBackend, direct bool) answer {
			result, err := backend.ResolveSuspendBlockers(ctx, "session-1", direct)
			return answerOf(result.Failed, result.Err, err)
		}},
		{"container upgrade preview", func(ctx context.Context, backend *ApiBackend, direct bool) answer {
			result, err := backend.ContainerUpgradePreview(ctx, "session-1", direct)
			return answerOf(result.Failed, result.Err, err)
		}},
		{"project catalog", func(ctx context.Context, backend *ApiBackend, direct bool) answer {
			result, err := backend.ProjectCatalog(ctx, true, false, direct)
			return answerOf(result.Failed, result.Err, err)
		}},
	} {
		t.Run(operation.name, func(t *testing.T) {
			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
			t.Cleanup(func() { slog.SetDefault(previous) })
			ask := func(ctx context.Context, err error, direct bool) answer {
				return operation.ask(ctx, &ApiBackend{exports: controllerAnswerExports{err: err}}, direct)
			}

			failed := ask(t.Context(), infrastructure, false)
			if failed.err != nil || failed.failure == nil {
				t.Fatalf("a Git failure answered %#v", failed)
			}
			if !strings.Contains(failed.failure.Message, "git status failed") || !strings.Contains(failed.failure.Message, private) {
				t.Errorf("the log loses why the operation failed: %q", failed.failure.Message)
			}
			logged := logs.String()
			if strings.Count(logged, "level=WARN") != 1 || !strings.Contains(logged, "operation=\""+operation.name+"\"") || !strings.Contains(logged, "git status failed") {
				t.Errorf("the failure is not logged once at WARN with its operation and chain: %s", logged)
			}
			logs.Reset()

			refused := ask(t.Context(), refusal, false)
			words, ok := server.CallerFailureWords(refused.err)
			if !ok || refused.failure != nil {
				t.Fatalf("a refusal answered %#v, not a refusal", refused)
			}
			if french := words.In(l10n.For("fr")); french == words.English() || strings.Contains(french, private) {
				t.Errorf("the refusal is not worded for a French reader without its cause: %q", french)
			}

			if handed := ask(t.Context(), handoff, false); !isUpgradeHandoffRefusal(handed.err) || handed.failure != nil {
				t.Errorf("a handoff answered %#v, not the handoff refusal", handed)
			}

			gone, cancel := context.WithCancel(t.Context())
			cancel()
			if left := ask(gone, infrastructure, false); left.err == nil || left.failure != nil {
				t.Errorf("a request whose caller went away answered %#v", left)
			}

			if terminal := ask(t.Context(), infrastructure, true); !errors.Is(terminal.err, infrastructure) || terminal.failure != nil {
				t.Errorf("a terminal's request answered %#v", terminal)
			}
			if logged := logs.String(); logged != "" {
				t.Errorf("an answer the request words itself was logged here too: %s", logged)
			}
		})
	}
}
