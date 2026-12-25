package daemon

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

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
	exports := &recordingExports{config: config, parent: apiParentRecord("parent-1", "parent")}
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
	synctest.Test(t, func(t *testing.T) {
		_, calls, config, backend := spawnDiscoveryFixture(t)
		entered, release := make(chan struct{}), make(chan struct{})
		var releaseOnce sync.Once
		unblock := func() { releaseOnce.Do(func() { close(release) }) }
		defer unblock()
		probe := profilecatalog.CountingProbe(calls)
		shutdown, cancel := context.WithCancel(t.Context())
		defer cancel()
		gatedProbe := func(id string) profilecatalog.ProbeRun {
			run := probe(id)
			return func(ctx context.Context) (core.ProfileConfig, error) {
				close(entered)
				select {
				case <-release:
					return run(ctx)
				case <-ctx.Done():
					return core.ProfileConfig{}, ctx.Err()
				}
			}
		}
		catalog := profilecatalog.BuildProfileCatalog(shutdown, gatedProbe, func(id, _ string) profilecatalog.ProbeRun { return gatedProbe(id) })
		updated := backend.WithProfileCatalog(catalog)
		catalog.Sync(&config)
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("discovery did not start")
		}
		done := make(chan core.SubagentToolResult, 1)
		go func() {
			done <- updated.executeSubagentToolPrepared(t.Context(), "parent-1", spawnWith(), nil, nil, core.PeerEvidenceFromMailbox(false), nil)
		}()
		synctest.Wait()
		select {
		case result := <-done:
			t.Fatalf("spawn completed before discovery: %#v", result)
		default:
		}
		unblock()
		var result core.SubagentToolResult
		select {
		case result = <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("spawn did not finish")
		}
		if !result.IsError || !strings.Contains(result.Message, `no enabled profile offers model "luna"`) || !strings.Contains(result.Message, "parent (parent-model)") {
			t.Fatalf("result = %#v", result)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("probe calls = %d, want 1", got)
		}
	})
}
