//go:build !unix

package sessionruntime

import (
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
)

func smHoldReconnectProxyLock(t *testing.T) func() {
	t.Helper()
	return func() {}
}

func smTrackReconnectProxies(t *testing.T, target *sessiontypes.RelaySessionTarget) func() {
	t.Helper()
	return func() {}
}
