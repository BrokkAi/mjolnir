// Port of mj-controller/src/controller/checkpoint/stand_in.rs.

// The parent half of the stand-in latch relay: a relay target that runs this
// test binary again as the relay (`mj_worker::stand_in_relay`), and the
// controller fixtures built on it. mj-daemon's tests use these through the
// `test-support` feature.

package controller

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
)

// Whether the scripted relay understands the early checkpoint release.
// Rust: #[cfg(unix)]
type ReleaseSupport int

const (
	ReleaseSupportSupported ReleaseSupport = iota
	// Answer a release exactly as a worker that predates the command does:
	// its `RelayCommand` cannot deserialize the variant at all.
	ReleaseSupportRejected
)

// Metadata reported at the cut by this stand-in's current resumed relay.
// Rust: #[cfg(unix)]
func CurrentLatchArchiveMetadata(input *checkpoint.ArchiveInput) {
	panic("unported: mj-controller/src/controller/checkpoint/stand_in.rs current_latch_archive_metadata")
}

// The shell command a stand-in `hel` runs for `worker proxy`: one more
// connection to the stand-in relay over `relay_root`. A checkpoint opens such
// a connection for its project-memory transaction from the worker root, not
// from the session manager's target, so a fixture whose session has project
// memory needs its `hel` to answer it.
// Rust: #[cfg(unix)]
func LatchRelayProxyCommand(relayRoot string) string {
	panic("unported: mj-controller/src/controller/checkpoint/stand_in.rs latch_relay_proxy_command")
}

// A relay target served by this test binary over stdio. Each start of the
// server appends to `starts`, if given.
// Rust: #[cfg(unix)]
func LatchRelayTarget(relayRoot string, starts *string, release ReleaseSupport, running bool) sessiontypes.RelaySessionTarget {
	panic("unported: mj-controller/src/controller/checkpoint/stand_in.rs latch_relay_target")
}

// The session actor absorbs a returned connection on its own task, so the
// first command after a latch ends may still be refused.
// Rust: #[cfg(unix)]
func WaitUntilTheActorServesAgain(ctx context.Context, handle *sessionruntime.ManagedSessionHandle) {
	panic("unported: mj-controller/src/controller/checkpoint/stand_in.rs wait_until_the_actor_serves_again")
}

// A live session behind the scripted relay, in `state`, whose installed
// archive holds exactly what that relay journals at startup, so a close
// reuses the archive and nothing but the scripted write moves the cut.
// Rust: #[cfg(unix)]
func CloseCutController(ctx context.Context, state core.SessionState) (Controller, sessionruntime.SessionManagerChannels, sessionruntime.ManagedSessionHandle) {
	panic("unported: mj-controller/src/controller/checkpoint/stand_in.rs close_cut_controller")
}

// [`close_cut_controller`], with the stand-in worker holding a running turn
// when `running`.
// Rust: #[cfg(unix)]
func CloseCutControllerWith(ctx context.Context, state core.SessionState, running bool) (Controller, sessionruntime.SessionManagerChannels, sessionruntime.ManagedSessionHandle) {
	panic("unported: mj-controller/src/controller/checkpoint/stand_in.rs close_cut_controller_with")
}

// Rust: #[cfg(unix)]
func CloseCutControllerForChild(ctx context.Context, state core.SessionState, running bool, relation *core.SubagentRecord) (Controller, sessionruntime.SessionManagerChannels, sessionruntime.ManagedSessionHandle) {
	panic("unported: mj-controller/src/controller/checkpoint/stand_in.rs close_cut_controller_for_child")
}
