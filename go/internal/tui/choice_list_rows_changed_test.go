package tui

import (
	"fmt"
	"maps"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	uv "github.com/charmbracelet/ultraviolet"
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

func TestControlItemsChanged(t *testing.T) {
	for _, control := range []string{"RecentProject", "Path", "Model", "CPUTab", "Disks", "Hours"} {
		gestures := []string{"beforeClick", "duringPress", "redrawn", "unchanged"}
		if control == "Disks" {
			gestures = append(gestures, "insertAbove")
		}
		if control == "Hours" {
			gestures = append(gestures, "duringDrag", "compact", "openedCompact")
		}
		for _, gesture := range gestures {
			t.Run(control+"/"+gesture, func(t *testing.T) {
				var d *DashboardState
				var replace, refresh func()
				var selected func() string
				old, next := "/opt/old", "/opt/new"
				locate := func(label string) uv.Position { return point(componentEventsDraw(d), label) }
				switch control {
				case "RecentProject":
					d = dashboardAtLocalProjectStep(old, "/opt/first")
					replace = func() {
						history := core.NewStateState()
						history.RememberProjectDirectory("local", next)
						history.RememberProjectDirectory("local", "/opt/first")
						d.ApplyMountHistory(wzMountHistory(&history))
					}
					selected = func() string { return newWizard(d).projectDirectory.String() }
				case "Path":
					d = dashboardAtMountEditor("/opt/")
					readyKey(d, wzBackTab())
					apply := func(path string) {
						readyKey(d, wizardsCtrlSpace())
						d.ApplyPathCompletions(d.PathInputContext(), "/opt/", core.PathCompletion{Candidates: []string{"/opt/first", path}}, nil)
					}
					apply(old)
					replace = func() { apply(next) }
					selected = func() string { return wizardMounts(d).source.String() }
				case "Model":
					old, next = "gpt-6-terra", "gpt-6-sol"
					cfg := config()
					cfg.Review.Reviewers = []core.SubagentChoice{{Model: "offline"}}
					d = reviewTestSetupDashboard(cfg)
					apply := func(model string) { d.SetProfileCapabilities(reviewTestCatalog(d.config.Get(), []string{model})) }
					apply(old)
					editor := reviewTestEditor(t, d)
					editor.form.Focus(ReviewSettingsFocusModel(0))
					componentEventsDraw(d)
					d.HandleKey(key(tea.KeyEnter))
					replace = func() { apply(next) }
					selected = func() string { return editor.review.Reviewers[0].Model }
				case "CPUTab":
					d, _ = twoMachineCPUReport()
					old, next = "machine-b", "machine-c"
					replace = func() {
						targets := localCapacityTargets("machine-a", old)
						targets[1].Host = next
						d.setDeploymentCapacityTargets(targets)
					}
					selected = func() string { return *cpuReportDialog(t, d, "report").machineKey }
				case "Disks":
					d = dashboardWithSession(runningSession())
					old, next = "ssh:precision-3260", "ssh:earlier"
					target := precisionCapacityTarget()
					apply := func(targets ...core.DeploymentCapacityTarget) {
						d.setDeploymentCapacityTargets(targets)
						usage := hostCapacityUsage()
						var storage []core.TargetStorageView
						for _, host := range targets {
							d.applyDeploymentCapacity(host.ID, &usage, nil, renderNowEpochSeconds())
							view := precisionStorage(40<<30, 40<<30)
							view.Host = host.Host
							storage = append(storage, view)
						}
						d.setTestCapacityStorage(storage)
					}
					apply(target)
					replace = func() {
						other := target
						other.ID, other.Host = next, "earlier"
						other.TargetIDs = []string{"earlier"}
						if gesture == "insertAbove" {
							apply(other, target)
						} else {
							apply(other)
						}
					}
					locate = func(string) uv.Position { return point(componentEventsDraw(d), "Disks ▾") }
					selected = func() string {
						for _, id := range []string{old, next} {
							if d.capacityDisksMenuOpen(id) {
								return id
							}
						}
						return ""
					}
				case "Hours":
					d = dashboardWithSession(runningSession())
					d.beginSessionUsageReport(nil)
					apply := func(start int64) string {
						generation, _, _ := d.SessionUsageRequest()
						hours := make([]core.HourlyUsage, 24)
						for i := range hours {
							hours[i] = core.HourlyUsage{StartMs: (start + int64(i)) * core.HourMs, KnownCostUsdTicks: 10000000000}
						}
						d.ApplySessionUsageResult(generation, core.SessionUsageReport{Hours: hours, SinceMs: hours[0].StartMs, UntilMs: hours[23].StartMs + core.HourMs, CostUsdTicks: core.KnownCost(0)}, nil)
						return fmt.Sprint(core.NewUsageHours(hours[0].StartMs))
					}
					old = apply(490000)
					replace = func() { next = apply(490001) }
					refresh = func() { apply(490000) }
					locate = func(string) uv.Position {
						componentEventsDraw(d)
						return d.mode.(ModeSessionUsageReport).hourGeometry.Min
					}
					selected = func() string {
						_, q, _ := d.SessionUsageRequest()
						if q.HourStartsMs == nil {
							return ""
						}
						return fmt.Sprint(*q.HourStartsMs)
					}
				}
				if gesture == "compact" || gesture == "openedCompact" {
					// A refresh with the same hours must not bring back a chart
					// the compact layout does not draw.
					if gesture == "compact" {
						locate(old)
					}
					drawn(d, 120, 10)
					if dialog := d.mode.(ModeSessionUsageReport); !dialog.hourGeometry.Empty() {
						t.Fatal("the dialog drew its hour chart at 120x10")
					}
					refresh()
					if d.mode.(ModeSessionUsageReport).form.IsEnabled(UsageControlHours) {
						t.Fatal("a refresh enabled the hour chart the compact layout does not draw")
					}
					return
				}
				pos := locate(old)
				if gesture == "duringDrag" {
					d.HandleMouse(mouseAt(dialogsLeftDown, pos))
					pos.X += d.mode.(ModeSessionUsageReport).hourPitch
					d.HandleMouse(mouseAt(tea.MouseMotionMsg{Button: tea.MouseLeft}, pos))
					if d.mode.(ModeSessionUsageReport).hourDragPreview == nil {
						t.Fatal("no drag preview")
					}
				}
				if gesture == "duringPress" {
					d.HandleMouse(mouseAt(dialogsLeftDown, pos))
				}
				want := old
				if gesture != "unchanged" {
					replace()
					want = selected()
					if gesture == "insertAbove" {
						want = old
					}
					if gesture == "duringDrag" {
						componentEventsDraw(d)
					}
					if gesture == "redrawn" {
						pos = locate(next)
						want = next
					}
				}
				if gesture != "duringPress" && gesture != "duringDrag" {
					d.HandleMouse(mouseAt(dialogsLeftDown, pos))
				}
				d.HandleMouse(mouseAt(dialogsLeftUp, pos))
				if got := selected(); got != want {
					t.Fatalf("selected %q want %q", got, want)
				}
			})
		}
	}
}
