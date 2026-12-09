//go:build !unix

package sessionruntime

import (
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
)

func smTrackReconnectProxies(t *testing.T, target *sessiontypes.RelaySessionTarget) func() {
	t.Helper()
	return func() {}
}
