package daemon

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/server"
)

// suspendPreflightExports answers SuspendPreflight with err.
type suspendPreflightExports struct {
	ExportRuntime
	err error
}

func (e suspendPreflightExports) SuspendPreflight(context.Context, string, bool, bool, bool) (core.SuspendPreflight, error) {
	return core.SuspendPreflight{}, e.err
}

// A suspend preflight hands a refusal the person can act on, and a handoff,
// to the request as they are, so the answer keeps the refusal's words for the
// reader's language and the handoff's retry marks. A Git or SSH failure is a
// check that could not complete: the browser is told only that, and the error
// chain stays with the daemon. A terminal reads the failure itself.
func TestASuspendPreflightTellsARefusalFromACheckThatFailed(t *testing.T) {
	const private = "/home/private/project"
	infrastructure := fmt.Errorf("inventory repository %s: %w", private, errors.New("git status failed: ssh: connect to host builder.invalid port 22: Connection refused"))
	refusal := core.RefusalPreconditionf("Orchestrators with their own placement are not yet supported on Windows targets (#1791)").Wrap(errors.New(private))
	handoff := core.RefusalPreconditionf("daemon upgrade handoff is underway").WithCode(core.HandoffRefusalCode)
	ask := func(ctx context.Context, err error, direct bool) (server.InnerResult[core.SuspendPreflight, server.PreflightFailureController], error) {
		return (&ApiBackend{exports: suspendPreflightExports{err: err}}).SuspendPreflight(ctx, "session-1", false, false, false, direct)
	}

	failed, err := ask(t.Context(), infrastructure, false)
	if err != nil || !failed.Failed {
		t.Fatalf("a Git failure answered %#v, %v", failed, err)
	}
	if !strings.Contains(failed.Err.Message, "git status failed") || !strings.Contains(failed.Err.Message, private) {
		t.Errorf("the log loses why the check failed: %q", failed.Err.Message)
	}

	_, err = ask(t.Context(), refusal, false)
	words, ok := server.CallerFailureWords(err)
	if !ok {
		t.Fatalf("a refusal answered %v, not a refusal", err)
	}
	if french := words.In(l10n.For("fr")); french == words.English() || strings.Contains(french, private) {
		t.Errorf("the refusal is not worded for a French reader without its cause: %q", french)
	}

	if _, err = ask(t.Context(), handoff, false); !isUpgradeHandoffRefusal(err) {
		t.Errorf("a handoff answered %v, not the handoff refusal", err)
	}

	gone, cancel := context.WithCancel(t.Context())
	cancel()
	if result, err := ask(gone, infrastructure, false); err == nil || result.Failed {
		t.Errorf("a request whose caller went away answered %#v, %v", result, err)
	}

	if result, err := ask(t.Context(), infrastructure, true); !errors.Is(err, infrastructure) || result.Failed {
		t.Errorf("a terminal's request answered %#v, %v", result, err)
	}
}
