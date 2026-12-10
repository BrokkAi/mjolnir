//go:build unix

package sessionruntime

import (
	"context"
	"database/sql"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestInBandRateLimitTurnAttribution(t *testing.T) {
	const child = "MJ_TEST_INBAND_ATTRIBUTION_CHILD"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestInBandRateLimitTurnAttribution")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	state, err := store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	second := *state.Sessions.GetShared(core.LeasedRelaySession)
	second.ID = "inband-second-session"
	if err := store.SaveSession(&second); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", store.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// The latest session profile differs from turn A's stored selection.
	_, err = db.Exec(`UPDATE sessions SET last_profile='inband-p2' WHERE session_id=?`, core.LeasedRelaySession)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO session_turn_selections(session_id,command_id,profile) VALUES (?, 'a','inband-p1'), (?, 'b','inband-p2')`, core.LeasedRelaySession, core.LeasedRelaySession)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`UPDATE sessions SET last_profile='inband-p3' WHERE session_id=?`, second.ID)
	if err != nil {
		t.Fatal(err)
	}
	value1, value2, value3 := .2, .8, .5
	reading := func(v *float64) core.InBandRateLimitReading {
		return core.InBandRateLimitReading{ObservedAtMs: 1, Windows: []core.InBandRateLimitWindow{{Key: "five_hour", Utilization: v}}}
	}
	eventCommand := "a"
	projection := core.MaterializedSession{ActiveTurn: &core.MaterializedTurn{CommandID: "b"}}
	command, ok := inBandEventCommand(&core.RelayEvent{CommandID: &eventCommand}, &projection)
	if !ok || command != "a" {
		t.Fatalf("event command = %q, %v", command, ok)
	}
	// A steered turn resolves to the prompt still executing it, which holds
	// the selection row.
	original := "a"
	steered := core.MaterializedSession{ActiveTurn: &core.MaterializedTurn{CommandID: "steer", SteeredInto: &original}}
	if command, ok := inBandEventCommand(&core.RelayEvent{}, &steered); !ok || command != "a" {
		t.Fatalf("steered command = %q, %v", command, ok)
	}
	recordInBandReadings(context.Background(), core.LeasedRelaySession, []inBandTurnReading{{command, reading(&value1)}, {"b", reading(&value2)}})
	if _, ok := inBandEventCommand(&core.RelayEvent{}, &core.MaterializedSession{}); ok {
		t.Fatal("unattributed event has command")
	}
	recordInBandReadings(context.Background(), second.ID, []inBandTurnReading{{"", reading(&value3)}, {"missing", reading(&value3)}})
	if c, ok := accounts.InBandRateLimitsShared().Observation("inband-p3"); ok {
		t.Fatalf("unattributed reading recorded: %+v", c)
	}
	a, ok := accounts.InBandRateLimitsShared().Observation("inband-p1")
	if !ok || *a.Windows["five_hour"].Window.Utilization != value1 {
		t.Fatalf("turn a: %+v", a)
	}
	b, ok := accounts.InBandRateLimitsShared().Observation("inband-p2")
	if !ok || *b.Windows["five_hour"].Window.Utilization != value2 {
		t.Fatalf("turn b: %+v", b)
	}
}
