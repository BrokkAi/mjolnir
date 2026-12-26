package server

import (
	"context"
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

// runtimeRefusalBackend refuses every create as the controller does before
// registration.
type runtimeRefusalBackend struct{ *profileBackend }

func (b *runtimeRefusalBackend) TerminalStartCreateSession(_ context.Context, req client.CreateSessionRequest) (client.RegisteredSession, error) {
	return client.RegisteredSession{}, refuseRuntime(req.TargetTemplateID)
}

// runtimeRefusalRestoreBackend refuses every archive restore the same way,
// since a restore creates its session through the same create.
type runtimeRefusalRestoreBackend struct{ *FakeBackend }

func (b *runtimeRefusalRestoreBackend) WikiRestore(_ context.Context, req client.WikiRestoreRequest) (*client.RegisteredSession, error) {
	return nil, refuseRuntime(req.TargetTemplateID)
}

// A create or archive restore refused finally before registration reaches
// the client as final, so the dashboard offers no Retry launch of the same
// request; a runtime
// that is only switched off can be switched on again, and an unknown one
// added, so their refusals stay open to a retry. Daemon code that reads a
// failure back keeps finality too.
func TestCreateRefusedFinallyBeforeRegistrationReachesTheClientAsFinal(t *testing.T) {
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
		final  bool
	}{
		{"legacy-ec2", "Per-session EC2 targets were removed", true},
		{"local", "is turned off", false},
		{"unknown", "unknown runtime", false},
	} {
		_, created := api.StartCreateSession(t.Context(), client.CreateSessionRequest{ProfileID: "codex", TargetTemplateID: tc.target})
		_, restored := api.WikiRestore(t.Context(), client.WikiRestoreRequest{WikiID: "wiki-1", ProfileID: "codex", TargetTemplateID: tc.target})
		for _, attempt := range []struct {
			name string
			err  error
		}{{"create", created}, {"restore", restored}} {
			if attempt.err == nil {
				t.Fatalf("%s %s: not refused", attempt.name, tc.target)
			}
			if !strings.Contains(attempt.err.Error(), tc.reason) {
				t.Errorf("%s %s: %v, want the refusal %q", attempt.name, tc.target, attempt.err, tc.reason)
			}
			if final := client.IsFinalRefusal(attempt.err); final != tc.final {
				t.Errorf("%s %s: %v: final=%t, want %t", attempt.name, tc.target, attempt.err, final, tc.final)
			}
		}
	}
	refusal := core.RefusalUnusablef("gone").Final()
	if again, _ := core.RefusalOf(RefusalFromFailure(ApiFailureFromError(context.Background(), refusal), l10n.Message{})); !again.IsFinal() {
		t.Errorf("RefusalFromFailure dropped finality: %#v", again)
	}
}
