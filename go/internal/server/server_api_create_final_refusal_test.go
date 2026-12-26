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

// runtimeRefusalBackend refuses every create as the controller does before
// registration: it checks the runtime the request names first.
type runtimeRefusalBackend struct{ *profileBackend }

func (b *runtimeRefusalBackend) TerminalStartCreateSession(_ context.Context, req client.CreateSessionRequest) (client.RegisteredSession, error) {
	config := core.DefaultConfig()
	config.Targets["legacy-ec2"] = core.TargetTemplateAwsEc2{}
	config.Targets["local"] = core.TargetTemplateLocalBare{}
	config.DisabledTargets = map[string]struct{}{"local": {}}
	_, err := config.EnsureTargetEnabled(req.TargetTemplateID)
	return client.RegisteredSession{}, err
}

// A create refused finally before registration reaches the client as final,
// so the dashboard offers no Retry launch of the same request; a runtime
// that is only switched off can be switched on again, and an unknown one
// added, so their refusals stay open to a retry. Daemon code that reads a
// failure back keeps finality too.
func TestCreateRefusedFinallyBeforeRegistrationReachesTheClientAsFinal(t *testing.T) {
	fixture := apiOptionsWithClientState(t, &FakeBackend{dashboardBackend: &runtimeRefusalBackend{profileBackend: &profileBackend{}}}, nil, absentPreferencesPath(t), nil)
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
		_, err := api.StartCreateSession(t.Context(), client.CreateSessionRequest{ProfileID: "codex", TargetTemplateID: tc.target})
		if err == nil {
			t.Fatalf("%s: the create was not refused", tc.target)
		}
		if !strings.Contains(err.Error(), tc.reason) {
			t.Errorf("%s: %v, want the refusal %q", tc.target, err, tc.reason)
		}
		if final := client.IsFinalRefusal(err); final != tc.final {
			t.Errorf("%s: %v: final=%t, want %t", tc.target, err, final, tc.final)
		}
	}
	refusal := core.RefusalUnusablef("gone").Final()
	if again, _ := core.RefusalOf(RefusalFromFailure(ApiFailureFromError(context.Background(), refusal), l10n.Message{})); !again.IsFinal() {
		t.Errorf("RefusalFromFailure dropped finality: %#v", again)
	}
}
