package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// refuseRuntime is the controller's first check of a create before
// registration: the runtime the request names.
func refuseRuntime(target string) error {
	config := core.DefaultConfig()
	config.Targets["legacy-ec2"] = core.TargetTemplateAwsEc2{}
	config.Targets["local"] = core.TargetTemplateLocalBare{}
	config.DisabledTargets = map[string]struct{}{"local": {}}
	_, err := config.EnsureTargetEnabled(target)
	return err
}

// refuseCreate is how a create fails before registration: the runtime check,
// a coded refusal, an internal failure, or a handoff that is waiting.
func refuseCreate(target string) error {
	switch target {
	case "too-small":
		return core.RefusalUnusablef("the container size is too small").WithCode("container-size-too-small")
	case "broken":
		return errors.New("the store is unreachable")
	case "draining":
		return fmt.Errorf("register the session: %w", core.UpgradeHandoffWaitingRefusal())
	}
	return refuseRuntime(target)
}

// runtimeRefusalBackend refuses every create as the controller does before
// registration.
type runtimeRefusalBackend struct{ *profileBackend }

func (b *runtimeRefusalBackend) TerminalStartCreateSession(_ context.Context, req client.CreateSessionRequest) (client.RegisteredSession, error) {
	return client.RegisteredSession{}, refuseCreate(req.TargetTemplateID)
}

// runtimeRefusalRestoreBackend refuses every archive restore the same way,
// since a restore creates its session through the same create.
type runtimeRefusalRestoreBackend struct{ *FakeBackend }

func (b *runtimeRefusalRestoreBackend) WikiRestore(_ context.Context, req client.WikiRestoreRequest) (*client.RegisteredSession, error) {
	return nil, refuseCreate(req.TargetTemplateID)
}

// A create or archive restore refused before registration reaches the client
// with the same status, code and finality. A final refusal gets no Retry
// launch in the dashboard; a runtime that is only switched off can be
// switched on again, and an unknown one added, so their refusals stay open to
// a retry. An internal failure is a 500, and a handoff that is waiting is the
// handoff refusal, which the client sends again to the next daemon: nothing
// was registered. Daemon code that reads a failure back keeps finality too.
func TestCreateAndRestoreRefusedBeforeRegistrationReachTheClientAlike(t *testing.T) {
	fake := &FakeBackend{dashboardBackend: &runtimeRefusalBackend{profileBackend: &profileBackend{}}}
	fixture := apiOptionsWithClientState(t, fake, nil, absentPreferencesPath(t), nil)
	fixture.options.SetSubagentBackend(&runtimeRefusalRestoreBackend{FakeBackend: fake})
	fixture.options.SetLoopbackToken("terminal-token")
	listening := httptest.NewServer(serve(fixture.options))
	defer listening.Close()
	api, err := client.NewHttpDaemonClient(listening.URL, "terminal-token")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		target string
		reason string
		status int
		code   string
		final  bool
	}{
		{"legacy-ec2", "Per-session EC2 targets were removed", http.StatusBadRequest, "", true},
		{"local", "is turned off", http.StatusConflict, "", false},
		{"unknown", "unknown runtime", http.StatusBadRequest, "", false},
		{"too-small", "too small", http.StatusBadRequest, "container-size-too-small", false},
		{"broken", "the store is unreachable", http.StatusInternalServerError, "", false},
		{"draining", "being replaced by an upgrade", http.StatusServiceUnavailable, DaemonHandoffCode, false},
	} {
		_, created := api.StartCreateSession(t.Context(), client.CreateSessionRequest{ProfileID: "codex", TargetTemplateID: tc.target})
		_, restored := api.WikiRestore(t.Context(), client.WikiRestoreRequest{WikiID: "wiki-1", ProfileID: "codex", TargetTemplateID: tc.target})
		for _, attempt := range []struct {
			name string
			err  error
		}{{"create", created}, {"restore", restored}} {
			var failure *client.HttpApiError
			if !errors.As(attempt.err, &failure) {
				t.Fatalf("%s %s: %v, want an API failure", attempt.name, tc.target, attempt.err)
			}
			if !strings.Contains(failure.Message, tc.reason) {
				t.Errorf("%s %s: %v, want the refusal %q", attempt.name, tc.target, failure, tc.reason)
			}
			code := ""
			if failure.Code != nil {
				code = *failure.Code
			}
			if failure.Status != tc.status || code != tc.code {
				t.Errorf("%s %s: %v: status %d code %q, want %d %q", attempt.name, tc.target, failure, failure.Status, code, tc.status, tc.code)
			}
			if final := client.IsFinalRefusal(attempt.err); final != tc.final {
				t.Errorf("%s %s: %v: final=%t, want %t", attempt.name, tc.target, failure, final, tc.final)
			}
			if handoff := failure.IsHandoff(); handoff != (tc.code == DaemonHandoffCode) {
				t.Errorf("%s %s: %v: handoff=%t", attempt.name, tc.target, failure, handoff)
			}
		}
	}
	refusal := core.RefusalUnusablef("gone").Final()
	if again, _ := core.RefusalOf(RefusalFromFailure(ApiFailureFromError(context.Background(), refusal), l10n.Message{})); !again.IsFinal() {
		t.Errorf("RefusalFromFailure dropped finality: %#v", again)
	}
}

func TestEc2ReplacementRefusal(t *testing.T) {
	words := l10n.Msg("EC2 host replacement for target %s is in progress; retry shortly or choose another target", "spot")
	failure := ApiFailureFromError(t.Context(), core.RefusalPreconditionMsg(words).Wrap(errors.New("replacement")))
	localized := failure.wordedIn(l10n.For(l10n.Language("fr")))
	if localized.Status != http.StatusConflict || !strings.Contains(localized.Message, "cible spot") {
		t.Fatalf("unexpected refusal: %d %s", localized.Status, localized.Message)
	}
}
