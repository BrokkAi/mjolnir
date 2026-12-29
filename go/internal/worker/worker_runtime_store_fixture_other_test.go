//go:build !windows

package worker

import (
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func prepareRuntimeStoreFixture(_ *testing.T, _ string, _ *core.WorkerLaunchConfig) {}

func prepareReloadLaunch(_ *testing.T, _ string, _ *core.WorkerLaunchConfig) {}
