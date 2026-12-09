package daemon

import (
	"encoding/json"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestADashboardRequestIsPublishedOnlyWholeAndOnlyToAnAttachedDashboard(t *testing.T) {
	if !isolatedTestStore(t, "mj_daemon::daemon::ui_requests::tests") {
		return
	}
	state := parityRuntimeState(t, controller.Controller{Config: core.DefaultConfig(), State: core.NewStateState()})
	good := wiretypes.SettingEdit{Path: []string{"notify", "bell"}, Value: json.RawMessage(`false`)}
	stage := func(edits ...wiretypes.SettingEdit) wiretypes.UiRequestBody {
		return wiretypes.UiRequestBody{Action: wiretypes.UiActionStageSettings{Edits: edits}}
	}
	if _, err := state.requestUI(stage(good)); err == nil {
		t.Fatal("expected no dashboard refusal")
	} else if _, ok := err.(wiretypes.UiRequestRefusalNoDashboard); !ok {
		t.Fatalf("refusal: %v", err)
	}
	attachments := state.attachmentsField.Lock()
	(*attachments)["dashboard"] = attachment{renewed: time.Now()}
	state.attachmentsField.Unlock()
	_, err := state.requestUI(stage(good, wiretypes.SettingEdit{Path: []string{"notify", "mode"}, Value: json.RawMessage(`"loud"`)}))
	invalid, ok := err.(wiretypes.UiRequestRefusalInvalid)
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
	action, ok := requests[0].Action.(wiretypes.UiActionStageSettings)
	if !ok || len(action.Edits) == 0 || !reflect.DeepEqual(action.Edits[0].Path, []string{"notify", "bell"}) {
		t.Fatalf("action: %#v", requests[0].Action)
	}
}
