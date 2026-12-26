package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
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

// workspaceUploadExports fails the step of a workspace file upload that err
// is set for.
type workspaceUploadExports struct {
	ExportRuntime
	admission, session error
	unknown            bool
}

func (workspaceUploadExports) StartupStatus(context.Context, string) (sessionruntime.StartStatus, error) {
	return sessionruntime.StartStatusSubmitted{}, nil
}

func (e workspaceUploadExports) WorkspaceAdmission(context.Context, string, *atomic.Bool) (core.SessionAdmission, error) {
	return core.SessionAdmission{}, e.admission
}

func (e workspaceUploadExports) SessionRecord(string) (core.SessionRecord, bool) {
	return core.SessionRecord{}, !e.unknown
}

func (e workspaceUploadExports) WorkspaceSession(context.Context, string) (sessionruntime.ManagedSessionHandle, error) {
	return sessionruntime.ManagedSessionHandle{}, e.session
}

// A workspace file upload hands the request what its admission and its
// workspace session fail with, as controllerAnswer decides: a handoff keeps
// the marks a client asks again after, a refusal its words for the reader's
// language and its code, and a session the daemon does not know stays a
// conflict. Any other failure reaches a browser as one the controller could
// not complete, and a terminal as itself.
func TestAWorkspaceUploadAnswersHowItsAdmissionAndSessionFailed(t *testing.T) {
	const private = "/home/private/project"
	handoff := core.RefusalPreconditionf("a daemon upgrade handoff is waiting").WithCode(core.HandoffRefusalCode)
	refusal := core.RefusalPreconditionf("unknown session").WithCode("example_code").Wrap(errors.New(private))
	internal := fmt.Errorf("open relay journal %s: %w", private, errors.New("ssh: connect to host builder.invalid port 22: Connection refused"))
	upload := func(exports ExportRuntime, direct bool) (server.InnerResult[uint64, server.PreflightFailureController], error) {
		body := server.NewUploadBody(io.NopCloser(strings.NewReader("x")), func() {})
		return (&ApiBackend{exports: exports}).WriteFile(t.Context(), "session-1", "a.txt", body, nil, false, direct)
	}
	for _, step := range []struct {
		name    string
		exports func(err error) ExportRuntime
	}{
		{"admission", func(err error) ExportRuntime { return workspaceUploadExports{admission: err} }},
		{"workspace session", func(err error) ExportRuntime { return workspaceUploadExports{session: err} }},
	} {
		t.Run(step.name, func(t *testing.T) {
			if result, err := upload(step.exports(handoff), false); result.Failed || !isUpgradeHandoffRefusal(err) {
				t.Fatalf("a handoff answered %#v, %v", result, err)
			} else if response := server.ApiFailureFromError(t.Context(), err).IntoResponse(); response.Status != http.StatusServiceUnavailable || response.Header.Get(server.UpgradeHeader) != "pending" || response.Header.Get("Retry-After") != "1" {
				t.Errorf("a handoff is answered %d without its marks: %v", response.Status, response.Header)
			}

			result, err := upload(step.exports(refusal), false)
			failure := server.ApiFailureFromError(t.Context(), err)
			if result.Failed || failure.Status != http.StatusConflict || failure.Code == nil || *failure.Code != "example_code" {
				t.Fatalf("a refusal answered %#v, %v", result, err)
			}
			if french := failure.Words.In(l10n.For("fr")); french != "session inconnue" {
				t.Errorf("a French reader reads the refusal as %q", french)
			}

			result, err = upload(step.exports(internal), false)
			if err != nil || !result.Failed || !strings.Contains(result.Err.Message, private) {
				t.Errorf("an internal failure reaches a browser as %#v, %v", result, err)
			}
			if result, err := upload(step.exports(internal), true); result.Failed || !errors.Is(err, internal) {
				t.Errorf("an internal failure reaches a terminal as %#v, %v", result, err)
			}
		})
	}
	result, err := upload(workspaceUploadExports{unknown: true}, false)
	var refused server.ExportErrorRefused
	if result.Failed || !errors.As(err, &refused) || server.ApiFailureFromError(t.Context(), err).Status != http.StatusConflict {
		t.Errorf("an upload to a session the daemon does not know answered %#v, %v", result, err)
	}
}
