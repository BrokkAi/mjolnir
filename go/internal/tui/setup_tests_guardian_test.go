// Port of mj-tui/src/setup/tests/guardian.rs.

package tui

import (
	"errors"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func guardianTestProvider(name string, local, stage2 uint64) core.GuardianProviderStats {
	p50, avg := uint64(24), 31.0
	return core.GuardianProviderStats{
		Harness:           name,
		DisplayName:       name,
		TotalReviews:      local + stage2,
		LocalReviews:      local,
		Stage2Reviews:     stage2,
		LocalScored:       1,
		P50LocalLatencyMs: &p50,
		AvgLocalLatencyMs: &avg,
	}
}

func guardianTestGpuDescriptor(t *testing.T, dashboard *DashboardState) SettingControl {
	t.Helper()
	dialog := setupDialog(t, dashboard)
	for _, descriptor := range dialog.descriptors {
		if len(descriptor.path) > 0 && descriptor.path[len(descriptor.path)-1] == "gpu_device" {
			return descriptor
		}
	}
	t.Fatal("no gpu_device row")
	return SettingControl{}
}

func TestGuardianStatsAndGpuClearOnBackgroundResult(t *testing.T) {
	for _, ascii := range []bool{false, true} {
		dashboard := dashboardWithSession(stoppedSession())
		if ascii {
			configuration := *dashboard.config.Get()
			symbols := core.SymbolSetAscii
			configuration.Advanced.Symbols = &symbols
			dashboard.SetConfig(configuration)
		}
		configuration := *dashboard.config.Get()
		gpuIndex := uint32(7)
		configuration.Guardian.GpuDevice = &gpuIndex
		dashboard.SetConfig(configuration)
		dashboard.beginSettingsSection("guardian", nil)
		request, ok := dashboard.TakeGuardianStatsRequest()
		if !ok {
			t.Fatal("no stats request")
		}
		if loading := strings.Join(drawn(dashboard, 140, 60), "\n"); !strings.Contains(loading, "Loading Guardian stats") {
			t.Fatal(loading)
		}
		p50, avg := uint64(24), 31.0
		dashboard.GuardianStatsFinished(request, core.GuardianStatsResponse{
			Stats: core.GuardianStats{
				Providers: []core.GuardianProviderStats{
					guardianTestProvider("Codex", 3, 1),
					guardianTestProvider("Claude", 1, 1),
					guardianTestProvider("Unused", 0, 0),
				},
				TotalReviews:      6,
				LocalReviews:      4,
				Stage2Reviews:     2,
				LocalScored:       2,
				P50LocalLatencyMs: &p50,
				AvgLocalLatencyMs: &avg,
			},
		}, nil)
		output := strings.Join(drawn(dashboard, 140, 60), "\n")
		if !strings.Contains(output, "Local 67%") || !strings.Contains(output, "Stage 2 33%") {
			t.Fatal(output)
		}
		if !strings.Contains(output, "Codex") || !strings.Contains(output, "Claude") || strings.Contains(output, "Unused") {
			t.Fatal(output)
		}
		if !strings.Contains(output, "p50 24 ms") || !strings.Contains(output, "avg 31 ms") {
			t.Fatal(output)
		}
		bar := "███"
		if ascii {
			bar = "###"
		}
		if !strings.Contains(output, bar) {
			t.Fatal(output)
		}
		if _, ok := guardianTestGpuDescriptor(t, dashboard).kind.(SettingKindChoices); !ok {
			t.Fatal("the GPU row is not a choice")
		}
		setupChoose(t, dashboard, "gpu_device")
		if output := strings.Join(drawn(dashboard, 140, 60), "\n"); !strings.Contains(output, "Automatic") || !strings.Contains(output, "GPU 7 (configured)") {
			t.Fatal(output)
		}
		dashboard.HandleKey(key(tea.KeyUp))
		dashboard.HandleKey(key(tea.KeyEnter))
		if got := setupValuePath(setupDialog(t, dashboard).draft, "guardian", "gpu_device"); got != nil {
			t.Fatalf("gpu_device = %v", got)
		}
	}
}

func TestGuardianStatsEmptyFailureAndAutomaticGpu(t *testing.T) {
	dashboard := dashboardWithSession(stoppedSession())
	dashboard.beginSettingsSection("guardian", nil)
	request, ok := dashboard.TakeGuardianStatsRequest()
	if !ok {
		t.Fatal("no stats request")
	}
	dashboard.GuardianStatsFinished(request, core.GuardianStatsResponse{}, nil)
	if output := strings.Join(drawn(dashboard, 140, 60), "\n"); !strings.Contains(output, "No Guardian reviews recorded yet") {
		t.Fatal(output)
	}
	if _, ok := guardianTestGpuDescriptor(t, dashboard).kind.(SettingKindChoices); !ok {
		t.Fatal("the GPU row is not a choice")
	}
	dialog := setupDialog(t, dashboard)
	dialog.openPage([]string{})
	dialog.openPage([]string{"guardian"})
	request, ok = dashboard.TakeGuardianStatsRequest()
	if !ok {
		t.Fatal("no second stats request")
	}
	dashboard.GuardianStatsFinished(request, core.GuardianStatsResponse{}, errors.New("offline"))
	if output := strings.Join(drawn(dashboard, 140, 60), "\n"); !strings.Contains(output, "offline") {
		t.Fatal(output)
	}
}

func TestGuardianContainerPermissionChoiceChangesDraft(t *testing.T) {
	dashboard := dashboardWithSession(stoppedSession())
	dashboard.beginSettingsSection("guardian", nil)
	output := strings.Join(drawn(dashboard, 140, 60), "\n")
	if !strings.Contains(output, "Containerized sessions") || !strings.Contains(output, "YOLO") {
		t.Fatal(output)
	}
	setupChoose(t, dashboard, "container_permissions")
	dashboard.HandleKey(key(tea.KeyDown))
	dashboard.HandleKey(key(tea.KeyEnter))
	dialog := setupDialog(t, dashboard)
	if got := setupValuePath(dialog.draft, "guardian", "container_permissions"); !setupValueEqual(got, "guardian") {
		t.Fatalf("container_permissions = %s", setupValueDisplay(got))
	}
}

func TestGuardianGpuDeviceIndexFromDaemonCapability(t *testing.T) {
	dashboard := dashboardWithSession(stoppedSession())
	dashboard.beginSettingsSection("guardian", nil)
	request, ok := dashboard.TakeGuardianStatsRequest()
	if !ok {
		t.Fatal("no stats request")
	}
	dashboard.GuardianStatsFinished(request, core.GuardianStatsResponse{GpuDeviceSelectable: true}, nil)
	if _, ok := guardianTestGpuDescriptor(t, dashboard).kind.(SettingKindField); !ok {
		t.Fatal("GPU index must be a numeric field")
	}
	setupChoose(t, dashboard, "gpu_device")
	setupReplaceText(dashboard, "3")
	dashboard.HandleKey(key(tea.KeyEnter))
	if got := setupValuePath(setupDialog(t, dashboard).draft, "guardian", "gpu_device"); !setupValueEqual(got, uint64(3)) {
		t.Fatalf("gpu_device = %v", got)
	}
	setupChoose(t, dashboard, "gpu_device")
	setupReplaceText(dashboard, "")
	dashboard.HandleKey(key(tea.KeyEnter))
	if got := setupValuePath(setupDialog(t, dashboard).draft, "guardian", "gpu_device"); got != nil {
		t.Fatalf("gpu_device = %v", got)
	}
}
