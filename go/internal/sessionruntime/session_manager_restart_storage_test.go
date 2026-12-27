package sessionruntime

import (
	"slices"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// A restart waits on what the worker and its harness write to. The build
// cache a session recorded is measured and shown, but a full one slows builds
// without stopping the worker.
func TestARestartWaitsOnAFullWorkingDirectoryButNotOnAFullBuildCache(t *testing.T) {
	// The storage board is per process; this host name is this test's own.
	host := "restart-build-cache-host"
	// TestStorageSample puts /home/jonathan/Projects on a filesystem of its
	// own, apart from the root.
	cache := "/home/jonathan/Projects/mbx"
	planFor := func(workspace string) *sessiontypes.WorkerRecoveryPlan {
		session := core.SessionRecord{
			ID: "live", State: core.SessionStateRunning,
			Target:     core.TargetLocatorSshBare{Host: host, Workspace: workspace},
			BuildCache: &core.SessionBuildCache{Host: "ssh:" + host, Directory: cache},
		}
		state := core.NewStateState()
		state.Sessions.Insert(session.ID, session)
		state.EnvironmentOwners.Insert(session.ID, session.ID)
		config := core.DefaultConfig()
		storage, err := state.SessionStorage(&session, &config)
		if err != nil {
			t.Fatal(err)
		}
		return &sessiontypes.WorkerRecoveryPlan{SourceTarget: session.Target, Storage: storage}
	}
	targets.RecordSamples([]core.HostStorageSample{targets.TestStorageSample(host, 40<<30, 0)}, uint64(time.Now().Unix()))

	elsewhere := planFor("/srv/work/app")
	if !slices.Contains(elsewhere.Storage.Measured(), cache) {
		t.Fatalf("the recorded cache is not among the measured paths: %v", elsewhere.Storage.Measured())
	}
	if _, problem, blocked := restartStorageProblem(elsewhere); blocked {
		t.Fatalf("a full build cache blocked a restart: %s", problem)
	}
	if _, _, blocked := restartStorageProblem(planFor("/home/jonathan/Projects/app")); !blocked {
		t.Fatal("a full working directory did not block a restart")
	}
}
