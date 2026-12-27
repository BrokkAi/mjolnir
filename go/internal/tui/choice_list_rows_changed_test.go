package tui

import (
	"maps"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestChoiceListRowsChanged(t *testing.T) {
	for _, list := range []string{"MountHistory", "Target", "Profile", "Project", "CPU"} {
		for _, gesture := range []string{"beforeClick", "duringPress", "betweenClicks", "redrawn", "unchanged"} {
			t.Run(list+"/"+gesture, func(t *testing.T) {
				var d *DashboardState
				var old, next string
				var replace func()
				var selected func() string
				switch list {
				case "MountHistory":
					d = dashboardAtMountEditor("")
					old, next = "/opt/old", "/opt/new"
					setWizardMountHistory(d, "/opt/first", old)
					replace = func() { setWizardMountHistory(d, "/opt/first", next) }
					selected = func() string {
						m := wizardMounts(d)
						if !m.source.IsEmpty() {
							t.Fatalf("filled mount source %q", m.source.String())
						}
						return m.historySelected
					}
				case "Target":
					old, next = "server-b", "server-c"
					cfg := config()
					cfg.Targets = map[string]core.TargetTemplate{"server-a": bareSshTarget(), old: bareSshTarget()}
					d = wzNewDashboard(cfg, core.NewStateState())
					readyOpenNewWizard(d)
					answerTargetChecks(d, nil)
					resolveProviderToTargetPage(t, d, core.QuotaProviderAnthropic{}, "claude-1")
					replace = func() {
						cfg.Targets = maps.Clone(cfg.Targets)
						cfg.Targets[next] = cfg.Targets[old]
						delete(cfg.Targets, old)
						d.SetConfig(cfg)
					}
					selected = func() string { return newWizard(d).target }
				case "Profile":
					old, next = "claude-2", "claude-3"
					cfg := config()
					cfg.Profiles[old] = core.NewHarnessProfile(core.HarnessKindClaude, "/profiles/second")
					d = wzNewDashboard(cfg, core.NewStateState())
					d.quotaProviders.settle()
					d.beginNew()
					newWizard(d).expandedProviders = map[core.QuotaProvider]struct{}{core.QuotaProviderAnthropic{}: {}}
					replace = func() {
						cfg := *d.config.Get()
						cfg.Profiles = maps.Clone(cfg.Profiles)
						cfg.Profiles[next] = cfg.Profiles[old]
						delete(cfg.Profiles, old)
						d.SetConfig(cfg)
						d.quotaProviders.settle()
					}
					selected = func() string { return newWizard(d).profile.ID }
				case "Project":
					old, next = "owner/old", "owner/new"
					d = dashboardAtProjectPicker(t)
					clickProjectText(t, d, newWizardsTerminal(120, 35), "GitHub")
					ctx, _ := takeProjectRequest(t, d)
					apply := func(source string) {
						d.ApplyProjectDiscovery(ctx, discoveredProjects([]core.ProjectEntry{discoveredRepository("owner/first"), discoveredRepository(source)}), nil)
					}
					apply(old)
					replace = func() { apply(next) }
					selected = func() string {
						w := newWizard(d)
						if len(w.newBundleRepositories) != 0 {
							t.Fatalf("added repositories %v", w.newBundleRepositories)
						}
						p := w.projectPicker
						return p.entries[p.selected].Source
					}
				case "CPU":
					old, next = "kid-b", "kid-a"
					d, _ = dashboardWithSubagents([]string{old, "kid-c"})
					d.DispatchCommand(CommandIdSessionCpuReport)
					replace = func() {
						other, _ := dashboardWithSubagents([]string{next, old})
						d.SetState(*other.state.Get())
					}
					selected = func() string {
						dialog := cpuReportDialog(t, d, "report should remain open")
						if dialog.selectedSessionID == nil {
							return ""
						}
						return *dialog.selectedSessionID
					}
				}
				stopClickClock(d)
				pos := point(componentEventsDraw(d), old)
				var step WizardStep
				if list != "CPU" {
					step = newWizard(d).step
				}
				check := func(want string) {
					t.Helper()
					if list != "CPU" {
						if mode, ok := d.mode.(ModeNew); !ok || mode.step != step {
							t.Fatalf("wizard left step %v", step)
						}
					}
					if got := selected(); got != want {
						t.Fatalf("selected %q, want %q", got, want)
					}
				}
				if gesture == "unchanged" || gesture == "betweenClicks" {
					wzAction(t, componentEventsClick(d, pos), DashboardActionNone{})
					check(old)
					if gesture == "unchanged" {
						return
					}
				}
				if gesture == "duringPress" {
					d.HandleMouse(mouseAt(tea.MouseClickMsg{Button: tea.MouseLeft}, pos))
				}
				replace()
				want := selected()
				if want == next {
					t.Fatalf("replacement already selected %q", next)
				}
				if gesture == "redrawn" {
					pos = point(componentEventsDraw(d), next)
					want = next
				}
				if gesture != "duringPress" {
					d.HandleMouse(mouseAt(tea.MouseClickMsg{Button: tea.MouseLeft}, pos))
				}
				wzAction(t, d.HandleMouse(mouseAt(tea.MouseReleaseMsg{Button: tea.MouseLeft}, pos)), DashboardActionNone{})
				check(want)
			})
		}
	}
}
