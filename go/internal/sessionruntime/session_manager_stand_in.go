// Port of mj-session-runtime/src/session_manager/stand_in.rs.

// The parent half of the stand-in leased relay: a relay target that runs this
// test binary again as the relay (`mj_worker::stand_in_relay`). mj-daemon's
// tests use it through the `test-support` feature. Unix only.

package sessionruntime

import "github.com/BrokkAi/mjolnir/go/internal/sessiontypes"

// LeasedRelayTarget is a relay target served by this test binary over stdio.
func LeasedRelayTarget(relayRoot string) sessiontypes.RelaySessionTarget {
	panic("unported: mj-session-runtime/src/session_manager/stand_in.rs leased_relay_target")
}

// RegisterLeasedRelaySession registers the session the projection writes to.
// `ApplyProjectionEvent` rejects events for sessions the controller database
// does not know.
func RegisterLeasedRelaySession() {
	panic("unported: mj-session-runtime/src/session_manager/stand_in.rs register_leased_relay_session")
}
