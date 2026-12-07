// Port of mj-daemon/src/daemon/startup_followup.rs.

package daemon

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

type startupRejected struct {
	Value string
}

// Rust: `Display::fmt`.
func (s *startupRejected) Error() string {
	panic("unported: mj-daemon/src/daemon/startup_followup.rs StartupRejected::fmt")
}

func (r *RuntimeState) hasPendingStartupWork(ctx context.Context, sessionID string) (bool, error) {
	panic("unported: mj-daemon/src/daemon/startup_followup.rs RuntimeState::has_pending_startup_work")
}

func (r *RuntimeState) queueAPIFollowup(ctx context.Context, sessionID string, groupID string, followup store.StartFollowup) error {
	panic("unported: mj-daemon/src/daemon/startup_followup.rs RuntimeState::queue_api_followup")
}

func (r *RuntimeState) cancelAPIFollowup(ctx context.Context, sessionID string) error {
	panic("unported: mj-daemon/src/daemon/startup_followup.rs RuntimeState::cancel_api_followup")
}

// One peer message held until startup can take it. The command id is the
// turn id a later delivery uses, so a retry of the same request is the same
// step. `created_at_ms` is the first request's clock; a retry must not
// rewrite it.
type queuedSessionMessage struct {
	RequestID     string
	SenderID      string
	SenderTitle   string
	Text          string
	CreatedAtMs   uint64
	WaitedOnGroup *string
}

func sessionMessageStartupStep(message *queuedSessionMessage) (string, store.StartupStep) {
	panic("unported: mj-daemon/src/daemon/startup_followup.rs session_message_startup_step")
}

// Accept one peer message into the session's startup queue. The row stays
// ungrouped so it cannot become the status `mj wait` reads.
func (r *RuntimeState) queueStartupSessionMessage(ctx context.Context, sessionID string, message queuedSessionMessage) error {
	panic("unported: mj-daemon/src/daemon/startup_followup.rs RuntimeState::queue_startup_session_message")
}

func configureStartup(ctx context.Context, handle *client.SessionHandle, commandID string, key string, value string, optional bool) (uint64, bool, error) {
	panic("unported: mj-daemon/src/daemon/startup_followup.rs configure_startup")
}
