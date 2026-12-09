package daemon

import (
	"context"
	"encoding/json"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestUndersizedContainerIsAUserFacingRefusal(t *testing.T) {
	err := validateMinimumContainerAllocation(core.SessionResourceAllocationContainer{Cpus: 1, MemoryBytes: 2 << 30})
	refusal, ok := core.RefusalOf(err)
	if !ok {
		t.Fatalf("expected refusal: %v", err)
	}
	if code, ok := refusal.Code(); !ok || code != "container-size-too-small" {
		t.Fatalf("code: %q, present: %v", code, ok)
	}
	if !strings.Contains(refusal.Message(), "at least 2 CPUs") {
		t.Fatalf("message: %s", refusal.Message())
	}
}
func TestAGithubQueryMatchReachesOlderWorkersAsEscapedText(t *testing.T) {
	event := core.MailboxEvent{Key: "github-query:1:acme/widgets#7:2026-12-07T10:00:00Z:session", Source: "github", Wake: true, CreatedAtMs: 1, Body: core.MailboxEventBodyGithubQueryMatch{SubscriptionID: "ghq-1", Query: "repo:acme/widgets is:issue label:bug", ItemKind: core.GithubItemKindIssue, Number: 7, Title: "Crash in <widget>", Author: "alice", Body: "It crashes."}}
	current := core.RelayGithubQueryMatchProtocol
	for _, protocol := range []uint32{current - 1, current} {
		_, encoded := wireOfMailboxEvent(t, event)
		var delivered core.MailboxEvent
		if err := json.Unmarshal(encoded, &delivered); err != nil {
			t.Fatal(err)
		}
		prepareReviewOrReport(&delivered, protocol)
		if protocol < current {
			wire, _ := wireOfMailboxEvent(t, delivered)
			body := wire["body"].(map[string]any)
			if body["type"] != "plain_text" {
				t.Fatalf("body: %#v", body)
			}
			text, ok := body["text"].(string)
			if !ok || !strings.Contains(text, `New issue #7 matches your GitHub query ghq-1: "Crash in ‹widget›"`) || !strings.Contains(text, "Opened by alice.") || !strings.Contains(text, `gh_unsubscribe("ghq-1")`) {
				t.Fatalf("text: %q", text)
			}
		} else if !reflect.DeepEqual(delivered, event) {
			t.Fatalf("event changed: %#v", delivered)
		}
	}
}
func TestADashboardRequestIsPublishedOnlyWholeAndOnlyToAnAttachedDashboard(t *testing.T) {
	if !isolatedTestStore(t, "mj_daemon::daemon::ui_requests::tests") {
		return
	}
	state := parityRuntimeState(t, controller.Controller{Config: core.DefaultConfig(), State: core.NewStateState()})
	good := client.SettingEdit{Path: []string{"notify", "bell"}, Value: json.RawMessage(`false`)}
	stage := func(edits ...client.SettingEdit) client.UiRequestBody {
		return client.UiRequestBody{Action: client.UiActionStageSettings{Edits: edits}}
	}
	if _, err := state.requestUI(stage(good)); err == nil {
		t.Fatal("expected no dashboard refusal")
	} else if _, ok := err.(client.UiRequestRefusalNoDashboard); !ok {
		t.Fatalf("refusal: %v", err)
	}
	attachments := state.attachmentsField.Lock()
	(*attachments)["dashboard"] = attachment{renewed: time.Now()}
	state.attachmentsField.Unlock()
	_, err := state.requestUI(stage(good, client.SettingEdit{Path: []string{"notify", "mode"}, Value: json.RawMessage(`"loud"`)}))
	invalid, ok := err.(client.UiRequestRefusalInvalid)
	if !ok || !strings.HasPrefix(invalid.Reason, "notify.mode:") {
		t.Fatalf("invalid refusal: %v", err)
	}
	published, err := state.runtimePublication()
	if err != nil {
		t.Fatal(err)
	}
	if len(published.Metadata.UIRequests) != 0 {
		t.Fatalf("published: %#v", published.Metadata.UIRequests)
	}
	receipt, err := state.requestUI(stage(good))
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Dashboards != 1 {
		t.Fatalf("dashboards: %d", receipt.Dashboards)
	}
	published, err = state.runtimePublication()
	if err != nil {
		t.Fatal(err)
	}
	requests := published.Metadata.UIRequests
	if len(requests) != 1 || requests[0].ID != receipt.ID {
		t.Fatalf("requests: %#v, receipt: %#v", requests, receipt)
	}
	action, ok := requests[0].Action.(client.UiActionStageSettings)
	if !ok || len(action.Edits) == 0 || !reflect.DeepEqual(action.Edits[0].Path, []string{"notify", "bell"}) {
		t.Fatalf("action: %#v", requests[0].Action)
	}
}

// Hard-won: a2afafcb3: a model probe exempted its requested hidden model.
func TestAModelProbeCannotExemptAHiddenRequestedModel(t *testing.T) {
	probe := func(id string) profilecatalog.ProbeRun {
		return func(context.Context) (core.ProfileConfig, error) {
			choices := profilecatalog.TestChoices(id)
			choices.Models = append(choices.Models, core.SessionConfigChoice{Value: "hidden", Name: "hidden"})
			return choices, nil
		}
	}
	catalog := profilecatalog.BuildProfileCatalog(t.Context(), probe, func(id, model string) profilecatalog.ProbeRun {
		return func(ctx context.Context) (core.ProfileConfig, error) {
			choices, err := probe(id)(ctx)
			if err != nil {
				return choices, err
			}
			choices.Model = &model
			return choices, nil
		}
	})
	config := profilecatalog.TestConfig([]profilecatalog.ProfileCandidate{{ID: "p", Kind: core.HarnessKindCodex}})
	profile := config.Profiles["p"]
	profile.Models = []string{"allowed"}
	config.Profiles["p"] = profile
	catalog.SyncNow(t.Context(), &config)
	choices, err := catalog.ModelCapabilities(t.Context(), "p", "hidden")
	if err != nil {
		t.Fatal(err)
	}
	hidden := "hidden"
	if err := server.ValidateSelectors(&choices, &hidden, nil); err == nil {
		t.Fatal("hidden model accepted")
	}
	for _, choice := range choices.Models {
		if choice.Value == "p-model" {
			return
		}
	}
	t.Fatalf("missing p-model: %#v", choices.Models)
}

func parityRuntimeState(t *testing.T, loaded controller.Controller) *RuntimeState {
	t.Helper()
	remote, err := sessionruntime.SpawnRemoteSessionManager(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(remote.Shutdown.Close)
	recovery := remote.Control.SessionGate
	upgrades := WorkerUpgradeCoordinatorSpawn(remote.Control, recovery)
	return runtimeStateNewWithControllerLoader(remote.Control, loaded, recovery, upgrades.Observer(), nil, testControllerLoader)
}
