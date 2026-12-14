package tui

import (
	"fmt"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// The dashboard drawn in the pseudo-language: every message of the catalogs is
// marked, accented and about 30% longer, so text that bypassed the catalogs
// stands out as plain English among marked words, and a layout that assumed
// the English length shows cut-off or overlapping text. Names and numbers the
// fixtures supply (a session's name, a path, a model) are data, not messages,
// and stay as they are.
//
// When this golden changes, read the diff for English words outside brackets
// that are not fixture data; each is forgotten text.
func TestDashboardInPseudoLanguageGolden(t *testing.T) {
	t.Cleanup(func() { l10n.Configure("") })
	pseudo := func(dashboard *DashboardState) *DashboardState {
		config := *dashboard.config.Get()
		config.Language = core.LanguageChoice(l10n.Pseudo)
		*dashboard.config.Mut() = config
		dashboard.FocusSessions()
		// The language follows the configuration at the first draw.
		drawn(dashboard, 120, 44)
		return dashboard
	}
	var output strings.Builder
	show := func(label string, width, height int, lines []string) {
		paletteGoldenState(&output, label, width, height, lines)
	}

	dashboard := pseudo(dashboardWithSession(runningSession()))
	show("dashboard", 120, 44, drawn(dashboard, 120, 44))
	openPalette(dashboard)
	show("palette", 120, 44, drawn(dashboard, 120, 44))

	working, parent := dashboardWithOneSubagent()
	pseudo(working)
	serveAttention(working, []string{parent}, core.SessionAttentionWorking)
	working.setDeploymentCapacityTargets([]core.DeploymentCapacityTarget{testCapacityTarget()})
	show("working session with a sub-agent", 120, 44, drawn(working, 120, 44))
	show("too narrow", 50, 12, drawn(working, 50, 12))

	resuming := pseudo(dashboardWithSession(runningSession()))
	resuming.BeginSessionOperation("session-1", SessionOperationKindResuming, nil)
	pinCombinedGoldenOperationClock(t, resuming)
	show("resuming session", 120, 44, renderCombinedGolden(resuming, 120, 44))

	resumePicker := pseudo(dashboardWithRawSshSession(core.SessionStateStopped))
	resumeAction := resumePicker.BeginResumeFor("session-1")
	captureAction(resumeAction)
	wzAction(t, resumeAction, DashboardActionNone{})
	answerTargetChecks(resumePicker, nil)
	resumePicker.HandleKey(key(tea.KeyEnter))
	show("resume target refusal", 140, 40, capturedDrawn(resumePicker, 140, 40))

	managed := legacyManagedSession(stoppedSession())
	managed.TargetTemplateID = "machine"
	managedPicker := dashboardWithSession(managed)
	managedPicker.config.Set(standardLocalTargetsConfig())
	managedPicker.config.Mut().Targets["machine"] = bareSshTarget()
	pseudo(managedPicker)
	managedAction := managedPicker.BeginResumeFor("session-1")
	captureAction(managedAction)
	wzAction(t, managedAction, DashboardActionNone{})
	answerTargetChecks(managedPicker, nil)
	managedPicker.HandleKey(key(tea.KeyEnter))
	show("managed worktree resume target refusal", 140, 40, capturedDrawn(managedPicker, 140, 40))

	welcome := welcomeDashboard()
	pseudo(welcome)
	welcome.BeginWelcome()
	welcome.WelcomeConfigured([]string{"Agents: Codex, Claude Code."}, true)
	welcome.WelcomeChecked(nil)
	show("first-run welcome", 100, 24, drawn(welcome, 100, 24))

	for _, page := range [][]string{{}, {"interface"}, {"profiles"}, {"targets"}} {
		settings := setupAt(t, page...)
		pseudo(settings)
		show(fmt.Sprintf("settings %s", strings.Join(append([]string{"root"}, page...), " / ")), 100, 30, drawn(settings, 100, 30))
	}

	core.AssertGolden(t, "testdata", "dashboard-pseudo", output.String())
}
