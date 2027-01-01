package tui

import (
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func TestCpuReportAndMenuKeepParentIDsOnNarrowRows(t *testing.T) {
	dashboard, parent := dashboardWithSubagents([]string{"kid"})
	state := *dashboard.state.Get()
	owner := state.Sessions.GetMut(parent)
	owner.Title = strings.Repeat("界", 60)
	owner.ACPSessionTitle = nil
	owner.Target = core.TargetLocatorLocalDocker{ContainerID: "shared"}
	peer := *owner
	peer.ID = "abcdef123456"
	peer.Target = core.TargetLocatorLocalDocker{ContainerID: "other"}
	state.Sessions.Insert(peer.ID, peer)
	state.Sessions.GetMut("kid").Target = core.TargetLocatorLocalDocker{ContainerID: "shared", BorrowedFrom: &parent}
	dashboard.SetState(state)
	cpu := core.NewSnapshotMap[string, wiretypes.SessionCpuView]()
	sample := measuredCPU(100, 100)
	sample.Usage.Scope = core.CpuSampleScopeContainer
	cpu.Insert(parent, sample)
	dashboard.SetSessionCPU(cpu)
	dashboard.DispatchCommand(CommandIdSessionCpuReport)
	report := strings.Join(drawn(dashboard, 100, 30), "\n")
	if strings.Count(report, " · "+core.ShortID(parent)) < 2 || !strings.Contains(report, " · "+core.ShortID(peer.ID)) {
		t.Fatal(report)
	}
	dashboard.beginSessionPaletteFor("kid")
	menu := strings.Join(drawn(dashboard, 80, 40), "\n")
	if !strings.Contains(menu, "included in parent") || !strings.Contains(menu, " · "+core.ShortID(parent)+")") {
		t.Fatal(menu)
	}
}
