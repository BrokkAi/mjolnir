// Port of mj-daemon/src/daemon/mailbox_delivery.rs.

// Single daemon owner for durable mailbox delivery to relay workers.

package daemon

import (
	"context"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

const pendingBatchPerSession int = 256

const sessionConcurrency int = 8

const deliveryTimeout time.Duration = 15 * time.Second

const workerSweep time.Duration = 5 * time.Second

// The event each session's delivery last stopped at, and why. This only
// keeps a held event from being logged on every sweep; a new daemon logs
// each waiting event once more.
type waitingNotice struct {
	eventKey string
	reason   string
}

func waitingNotices() *controller.Mutex[map[string]waitingNotice] {
	panic("unported: mj-daemon/src/daemon/mailbox_delivery.rs waiting_notices")
}

// Nested in `waiting_notices` in Rust.
var waitingNoticesNotices sessionruntime.OnceLock[controller.Mutex[map[string]waitingNotice]]

func waitedMs(createdAtMs uint64) int64 {
	panic("unported: mj-daemon/src/daemon/mailbox_delivery.rs waited_ms")
}

// Log when a session's delivery starts waiting on an event or the reason
// changes. The outbox retries every few seconds, so repeating an unchanged
// reason would bury the log.
func noteWaiting(sessionID string, eventKey string, createdAtMs uint64, reason string, errorArg *string) {
	panic("unported: mj-daemon/src/daemon/mailbox_delivery.rs note_waiting")
}

// Forget a session's waiting notice once its event leaves the outbox, and
// say how long an event that had been logged as waiting was held.
func noteSettled(sessionID string, eventKey string, createdAtMs uint64, outcome string) {
	panic("unported: mj-daemon/src/daemon/mailbox_delivery.rs note_settled")
}

// Drop notices for sessions with nothing left pending, such as after a
// `/clear` discarded their events or the session was destroyed.
func retainWaitingNotices(pendingSessions []string) {
	panic("unported: mj-daemon/src/daemon/mailbox_delivery.rs retain_waiting_notices")
}

// Retry durable events when they are enqueued and periodically after workers
// attach. This service holds no upgrade admission: every accepted command has
// a stable id and stays pending until the worker acknowledges it.
func mailboxDeliveryRun(ctx context.Context, state *RuntimeState, sessions sessionruntime.SessionManagerControl, stop context.Context) error {
	panic("unported: mj-daemon/src/daemon/mailbox_delivery.rs run")
}

// Session publications wake delivery immediately. Historical repair belongs
// only to the periodic sweep; streaming output must not accelerate it.
func nextWake(ctx context.Context, notify *controller.Notify, sweep *time.Ticker, stop context.Context) (bool, bool) {
	panic("unported: mj-daemon/src/daemon/mailbox_delivery.rs next_wake")
}

func reconcileDurableState(ctx context.Context, state *RuntimeState, stop context.Context) error {
	panic("unported: mj-daemon/src/daemon/mailbox_delivery.rs reconcile_durable_state")
}

func processPending(ctx context.Context, state *RuntimeState, sessions sessionruntime.SessionManagerControl, stop context.Context, retries map[string]core.RecipientDelivery, sweep bool) error {
	panic("unported: mj-daemon/src/daemon/mailbox_delivery.rs process_pending")
}

func deliverSessionEventsWithMachine(ctx context.Context, state ExportRuntime, sessions sessionruntime.SessionManagerControl, stop context.Context, sessionID string, events []store.MailboxOutboxEntry, machine *core.RecipientDelivery) (string, bool) {
	panic("unported: mj-daemon/src/daemon/mailbox_delivery.rs deliver_session_events_with_machine")
}

// Rust notes: param 6 pattern `(command_id, attempt_id)`
func deliverMailboxEventWithMachine(ctx context.Context, state ExportRuntime, sessions *sessionruntime.SessionManagerControl, sessionID string, event core.MailboxEvent, unparkParked bool, machine *core.RecipientDelivery, commandIDAttemptID struct {
	V0 string
	V1 string
}) (store.MailboxEventDelivery, error) {
	panic("unported: mj-daemon/src/daemon/mailbox_delivery.rs deliver_mailbox_event_with_machine")
}

func mailboxDeliveryPending(reason string) store.MailboxEventDelivery {
	panic("unported: mj-daemon/src/daemon/mailbox_delivery.rs pending")
}

func prepareReviewOrReport(event *core.MailboxEvent, protocol uint32) {
	panic("unported: mj-daemon/src/daemon/mailbox_delivery.rs prepare_review_or_report")
}
