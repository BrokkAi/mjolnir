// Port of the tests in mj-tui/src/render_changes.rs.

package tui

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func TestCapacityClockRedrawsForErroredStorageOnlyReadingPastStaleness(t *testing.T) {
	dashboard := NewDashboardState(config(), core.NewStateState(), map[string]wiretypes.ProfileQuota{})
	target := precisionCapacityTarget()
	dashboard.setDeploymentCapacityTargets([]core.DeploymentCapacityTarget{target})
	sampledAt := uint64(1_000_000)
	dashboard.applyDeploymentCapacity(target.ID, nil, nil, sampledAt)
	failure := "probe failed"
	dashboard.applyDeploymentCapacity(target.ID, nil, &failure, sampledAt)
	dashboard.setTestCapacityStorage([]core.TargetStorageView{precisionStorage(40<<30, 40<<30)})

	reading := dashboard.fixtureCapacityDetails()[0].Reading
	if reading.HasReading || reading.ProbeError == nil || len(reading.Filesystems) == 0 {
		t.Fatalf("fixture reading: has_reading=%v probe_error=%v filesystems=%d, want a storage-only errored reading",
			reading.HasReading, reading.ProbeError != nil, len(reading.Filesystems))
	}
	if clocks := dashboard.capacityClockSignature(sampledAt + 90); len(clocks) != 0 {
		t.Fatalf("age 90: got %v, want no redraw", clocks)
	}
	clocks := dashboard.capacityClockSignature(sampledAt + 91)
	want := []DisplayedClock{{key: "capacity:" + target.ID, value: "1m ago"}}
	if !slices.Equal(clocks, want) {
		t.Fatalf("age 91: got %v, want %v", clocks, want)
	}
}

func TestIdleDashboardHasNoClockToAdvance(t *testing.T) {
	dashboard := dashboardWithSession(stoppedSession())
	dashboard.AcknowledgeRender()

	if dashboard.ClockChanged() {
		t.Fatal("an idle dashboard reported a clock change")
	}
}

func TestVisibleOperationClockAdvancesWithoutRendering(t *testing.T) {
	dashboard := dashboardWithSession(runningSession())
	dashboard.BeginSessionOperationAt(
		"session-1",
		SessionOperationKindLaunching,
		nil,
		max(epochSeconds(), 1)-1,
	)
	dashboard.AcknowledgeRender()
	if dashboard.ClockChanged() {
		t.Fatal("the clock changed right after the render")
	}

	dashboard.renderChangeSnapshot.clock.sessions[0].value = "0s"
	if !dashboard.ClockChanged() {
		t.Fatal("a changed operation clock was not noticed")
	}
}

func TestQuotaReadingCrossingItsResetChangesTheClock(t *testing.T) {
	dashboard := dashboardWithSession(stoppedSession())
	now := epochSeconds()
	var quota wiretypes.ProfileQuota
	if err := json.Unmarshal([]byte(fmt.Sprintf(`{
		"profile_id": "claude",
		"harness": "claude",
		"refreshed_at_epoch_seconds": %d,
		"windows": [{
			"label": "Week",
			"duration_seconds": 604800,
			"remaining_percent": 50,
			"resets_at_epoch_seconds": %d
		}, {
			"label": "Week (Fable)",
			"duration_seconds": 604800,
			"model_scope": "fable",
			"remaining_percent": 20,
			"resets_at_epoch_seconds": %d
		}]
	}`, now-3600, now+1, now+121)), &quota); err != nil {
		t.Fatal(err)
	}
	config := dashboard.config.Mut()
	if config.Profiles == nil {
		config.Profiles = map[string]core.HarnessProfile{}
	}
	config.Profiles["claude"] = core.NewHarnessProfile(core.HarnessKindClaude, "/x")
	dashboard.quotas["claude"] = quota
	pool := dashboard.quotaPools()[0].Pools[0].Key
	quotaGroupsInsert(&dashboard.quotaExpanded, QuotaGroupPool{Key: pool})
	before := dashboard.quotaClockSignature(now)
	after := dashboard.quotaClockSignature(now + 2)
	awaiting := func(clocks []DisplayedClock) (string, bool) {
		for _, clock := range clocks {
			if clock.key == "quota:awaiting-reading" {
				return clock.value, true
			}
		}
		return "", false
	}
	if value, ok := awaiting(before); !ok || value != "0/0/0" {
		t.Fatalf("before = %q (%v), want 0/0/0", value, ok)
	}
	if value, ok := awaiting(after); !ok || value != "1/0/0" {
		t.Fatalf("after = %q (%v), want 1/0/0", value, ok)
	}
	fable := func(clocks []DisplayedClock) (string, bool) {
		for _, clock := range clocks {
			if strings.HasSuffix(clock.key, ":claude:fable") {
				return clock.value, true
			}
		}
		return "", false
	}
	if value, ok := fable(before); !ok || value != "2m" {
		t.Fatalf("Fable before = %q (%v), want 2m", value, ok)
	}
	if value, ok := fable(after); !ok || value != "1m" {
		t.Fatalf("Fable after = %q (%v), want 1m", value, ok)
	}
	afterFable := dashboard.quotaClockSignature(now + 122)
	if value, ok := awaiting(afterFable); !ok || value != "1/0/1" {
		t.Fatalf("after Fable = %q (%v), want 1/0/1", value, ok)
	}
}
