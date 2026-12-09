package daemon

import (
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
)

func spawnDiscoveryFixture(t *testing.T) (*profilecatalog.ProfileCatalog, *atomic.Int64, core.Config, *ApiBackend) {
	t.Helper()
	calls := new(atomic.Int64)
	catalog := profilecatalog.NewProfileCatalogWithProbe(profilecatalog.CountingProbe(calls))
	config := profilecatalog.TestConfig([]profilecatalog.ProfileCandidate{{ID: "parent", Kind: core.HarnessKindCodex}})
	profile := config.Profiles["parent"]
	profile.Environment = core.EnvironmentFromSources(map[string]core.EnvironmentValue{"CODEX_API_KEY": core.EnvironmentValueLiteral{Value: "test-key"}})
	config.Profiles["parent"] = profile
	exports := &recordingExports{parent: apiParentRecord("parent-1", "parent")}
	backend := NewApiBackend(client.NewSessionControl(apiControl{sessionID: "parent-1"}), nil, exports)
	backend = backend.WithProfileCatalog(catalog)
	return catalog, calls, config, &backend
}
func TestSpawnRefusesAModelNoEnabledProfileOffers(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	catalog, calls, config, backend := spawnDiscoveryFixture(t)
	catalog.SyncNow(t.Context(), &config)
	warmed := calls.Load()
	result := backend.executeSubagentToolPrepared(t.Context(), "parent-1", spawnWith(), nil, nil, core.PeerEvidenceFromMailbox(false), nil)
	if !result.IsError || !strings.Contains(result.Message, `no enabled profile offers model "luna"`) || !strings.Contains(result.Message, "parent (parent-model)") {
		t.Fatalf("result = %#v", result)
	}
	if got := calls.Load(); got != warmed {
		t.Fatalf("probe calls = %d, want %d", got, warmed)
	}
}
func TestSpawnOverAColdCatalogueWaitsForTheBackgroundDiscovery(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	catalog, calls, config, backend := spawnDiscoveryFixture(t)
	catalog.Sync(&config)
	result := backend.executeSubagentToolPrepared(t.Context(), "parent-1", spawnWith(), nil, nil, core.PeerEvidenceFromMailbox(false), nil)
	if !strings.Contains(result.Message, "no enabled profile offers") {
		t.Fatalf("result = %#v", result)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("probe calls = %d, want 1", got)
	}
}
