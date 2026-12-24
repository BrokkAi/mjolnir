// Port of the tests in mj-tui/src/component_events.rs.

package tui

import (
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/core"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"
)

func componentEventsDraw(dashboard *DashboardState) []string {
	return drawn(dashboard, 120, 35)
}

// componentEventsClick presses and releases the left button at position and
// returns what the release did.
func componentEventsClick(dashboard *DashboardState, position uv.Position) DashboardAction {
	dashboard.HandleMouse(mouseAt(tea.MouseClickMsg{Button: tea.MouseLeft}, position))
	return dashboard.HandleMouse(mouseAt(tea.MouseReleaseMsg{Button: tea.MouseLeft}, position))
}

func TestDoubleClickOnNextCannotSkipAWizardStep(t *testing.T) {
	dashboard := dashboardWithSession(runningSession())
	advance := stopClickClock(dashboard)
	dashboard.beginNew()
	position := point(componentEventsDraw(dashboard), "Next")
	componentEventsClick(dashboard, position)
	if wizard, ok := dashboard.mode.(ModeNew); !ok || wizard.step != WizardStepTarget {
		t.Fatalf("mode = %#v, want the wizard on its Target step", dashboard.mode)
	}
	componentEventsDraw(dashboard)
	advance(chat.DoubleClickInterval)
	componentEventsClick(dashboard, position)
	if wizard, ok := dashboard.mode.(ModeNew); !ok || wizard.step != WizardStepTarget {
		t.Fatalf("mode = %#v, want the wizard still on its Target step", dashboard.mode)
	}
}

// Hard-won: 0e37e4b79b: click coordinates missed profile rows below the heading.
func TestClickingAProfileRowBelowTheHeadingSelectsThatProfile(t *testing.T) {
	dashboard := dashboardWithSession(runningSession())
	dashboard.beginNew()
	wizard, ok := dashboard.mode.(ModeNew)
	if !ok {
		t.Fatal("new-session wizard did not open")
	}
	if wizard.expandedProviders == nil {
		wizard.expandedProviders = map[core.QuotaProvider]struct{}{}
	}
	wizard.expandedProviders[core.QuotaProviderOpenAI{}] = struct{}{}
	// The provider heading sits above its profiles, so the third profile
	// is below the heading rather than on it.
	position := point(componentEventsDraw(dashboard), "codex-2")
	componentEventsClick(dashboard, position)
	if wizard, ok := dashboard.mode.(ModeNew); !ok || wizard.profile != profileChoiceProfile("codex-2") {
		t.Fatalf("mode = %#v: the click did not select the third profile", dashboard.mode)
	}
}
