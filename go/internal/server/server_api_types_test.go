// Port of the API type tests of mj-server/src/server/api/tests.rs (types.rs):
// what an ApiSession publishes about a launch failure, and how a live view
// reads as relay health.

package server

import (
	"reflect"
	"testing"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// Hard-won: be5abcca: failed launches returned no actionable reason.
func TestApiSessionExposesALaunchFailureReasonOnlyWhenTheSessionErrored(t *testing.T) {
	config, state := sampleConfigState()

	// A running session that carries an internal error still only flags it;
	// it never puts the raw text on the wire.
	snapshot := ViewerSnapshotFromConfigState(&config, &state, 1)
	running := ApiSessionFromViewer(firstSession(&snapshot), l10n.Localizer{})
	if !running.HasError {
		t.Fatal("the running session still flags an error")
	}
	if running.Error != nil {
		t.Fatalf("a running session does not expose raw error text: %q", *running.Error)
	}
	encoded, err := core.SerdeJSON(running)
	if err != nil {
		t.Fatal(err)
	}
	if _, present := mustParse(t, string(encoded)).(jsonvalue.Object).Get("error"); present {
		t.Fatal("the error field is omitted when there is nothing to show")
	}

	// Once the same session has failed to launch, it carries its reason so
	// a client sees why instead of a bare state.
	state.Sessions.GetMut("session-1").State = core.SessionStateError
	snapshot = ViewerSnapshotFromConfigState(&config, &state, 1)
	failed := ApiSessionFromViewer(firstSession(&snapshot), l10n.Localizer{})
	const reason = "secret-token at /highly/secret/codex"
	if failed.Error == nil || *failed.Error != reason {
		t.Fatalf("a failed launch surfaces its recorded reason: %v", failed.Error)
	}
	encoded, err = core.SerdeJSON(failed)
	if err != nil {
		t.Fatal(err)
	}
	if got := valueMember(mustParse(t, string(encoded)), "error"); got != reason {
		t.Fatalf("error = %v", got)
	}
}

// Hard-won: ce490a90: unusable workers appeared as unexplained wait timeouts.
func TestRelayHealthNamesEachWayTheLiveViewCanBeUnusable(t *testing.T) {
	connected := liveView(t, "flash", []string{"high"})
	if got, want := RelayHealthFrom(&connected, l10n.Localizer{}), (RelayHealth{State: RelayStateConnected}); !reflect.DeepEqual(got, want) {
		t.Fatalf("RelayHealthFrom(connected) = %+v, want %+v", got, want)
	}
	// Not yet attached is not the same as a failure.
	if got := RelayHealthFrom(&client.ManagedSessionView{}, l10n.Localizer{}).State; got != RelayStateConnecting {
		t.Fatalf("state = %q, want connecting", got)
	}

	for _, attempt := range []struct {
		err      wiretypes.ViewError
		expected RelayState
	}{
		{wiretypes.ViewError{Kind: wiretypes.ViewErrorKindUnreachable, Message: "ssh: connection refused"}, RelayStateUnreachable},
		{wiretypes.ViewError{Kind: wiretypes.ViewErrorKindTargetMissing, Message: "container gone"}, RelayStateTargetMissing},
		{wiretypes.ViewError{Kind: wiretypes.ViewErrorKindProjectionIntegrity, Message: "digest mismatch"}, RelayStateProjectionIntegrity},
		{wiretypes.ViewError{Kind: wiretypes.ViewErrorKindUnverifiedEvents, Message: "worker events failed verification: relay event 5236 digest is invalid"}, RelayStateUnverifiedEvents},
	} {
		detail := attempt.err.Detail()
		// Connected plus an error is what a relay that dropped mid-turn looks
		// like; the error is the thing the caller needs.
		viewError := attempt.err
		view := liveView(t, "flash", []string{"high"})
		view.Error = &viewError
		want := RelayHealth{State: attempt.expected, Detail: &detail}
		if got := RelayHealthFrom(&view, l10n.Localizer{}); !reflect.DeepEqual(got, want) {
			t.Fatalf("RelayHealthFrom(%s) = %+v, want %+v", attempt.expected, got, want)
		}
	}
	// When the daemon's own store failed, nothing new is known of the worker:
	// the detail says what failed.
	storeFailed := wiretypes.ViewError{Kind: wiretypes.ViewErrorKindStoreFailed, Message: "database disk image is malformed"}
	detail := storeFailed.Detail()
	if got, want := RelayHealthFrom(&client.ManagedSessionView{Error: &storeFailed}, l10n.Localizer{}), (RelayHealth{State: RelayStateConnecting, Detail: &detail}); !reflect.DeepEqual(got, want) {
		t.Fatalf("RelayHealthFrom(store_failed) = %+v, want %+v", got, want)
	}
}

func TestProjectDisplayLaunchOptions(t *testing.T) {
	config, state := sampleConfigState()
	url := "https://host/repo?access_token=secret"
	config.Bundles = map[string]core.ProjectBundle{"app": {PrimaryRepo: "app", Repositories: []core.ProjectRepository{{ID: "app", Github: &url}}}}
	snapshot := ViewerSnapshotFromConfigState(&config, &state, 1)
	options := launchOptions(&snapshot, "")
	if got := *options.Bundles[0].Repositories[0].Github; got != "https://host/repo" {
		t.Fatalf("launch source = %q", got)
	}
}
