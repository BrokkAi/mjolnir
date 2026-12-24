package store

import (
	"os"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// The upgrade's durable re-check admits exactly what its scheduling admits:
// a worker whose events failed verification under a Disconnected record,
// and nothing else in that state.
func TestBackgroundUpgradeRecheckAdmitsAnUnverifiedDisconnectedSession(t *testing.T) {
	const child = "MJ_TEST_BACKGROUND_RECHECK_UNVERIFIED"
	if _, ok := os.LookupEnv(child); !ok {
		targets.NewIsolatedTest(targets.TestName("recovery_gate::tests",
			"TestBackgroundUpgradeRecheckAdmitsAnUnverifiedDisconnectedSession")).
			Env(child, "1").
			Env("MJ_INSTANCE", "background-recheck-unverified").
			IsolatedStore(t.TempDir()).
			Run(t)
		return
	}

	writer := InstallIsolatedTestWriter()
	defer func() { _ = writer.Shutdown() }()
	record := session("disconnected", "project")
	record.State = core.SessionStateDisconnected
	if err := SaveNewSession(&record, nil, nil, false); err != nil {
		t.Fatal(err)
	}
	observed, err := ReadDurableSessionRecord(record.ID)
	if err != nil || observed == nil {
		t.Fatalf("durable record = %+v (%v)", observed, err)
	}
	if current, err := CurrentBackgroundSession(observed, true); err != nil || current == nil {
		t.Fatalf("an unverified worker under a Disconnected record = %+v (%v), want the record", current, err)
	}
	if current, err := CurrentBackgroundSession(observed, false); err != nil || current != nil {
		t.Fatalf("an ordinary upgrade under a Disconnected record = %+v (%v), want none", current, err)
	}
}
