// Port of mj-daemon/src/daemon/push_delivery.rs.

// The daemon's Web Push delivery loop.

package daemon

import (
	"context"
	"net/http"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

type notificationInputs = *map[string]store.PushEntry

type notificationObservation interface{ isNotificationObservation() }

type notificationObservationUnchanged struct{}

type notificationObservationDeferred struct{}

// The write failed; the inputs stay unrecorded so the next revision retries.
type notificationObservationFailed struct{}

// Readable items committed but at least one item's text could not be read;
// the inputs stay unrecorded and the observer retries on the failure backoff.
type notificationObservationIncomplete struct {
	value bool
}

type notificationObservationObserved struct {
	value bool
}

func (notificationObservationUnchanged) isNotificationObservation()  {}
func (notificationObservationDeferred) isNotificationObservation()   {}
func (notificationObservationFailed) isNotificationObservation()     {}
func (notificationObservationIncomplete) isNotificationObservation() {}
func (notificationObservationObserved) isNotificationObservation()   {}

// Remembers only notification inputs, never transcript history or delivery state.
//
// Rust derives: Default
type notificationReconciler struct {
	previous notificationInputs
}

func (n *notificationReconciler) reconcile(ctx context.Context, runtimeArg client.RuntimeProjection) (notificationObservation, error) {
	panic("unported: mj-daemon/src/daemon/push_delivery.rs NotificationReconciler::reconcile")
}

// A refused observation waits on the admission owner, not an unrelated runtime event.
func waitForNotificationChange(ctx context.Context, observation notificationObservation, revisions *sessionruntime.WatchReceiver[uint64], cancellation context.Context, retryAfter time.Duration) (bool, error) {
	panic("unported: mj-daemon/src/daemon/push_delivery.rs wait_for_notification_change")
}

// Latency choices for retrying a transient storage failure, not limits: the
// first retry comes after about a second, doubling to a minute, and a
// success resets it. A new runtime revision always retries at once.
const alertRetryFirst time.Duration = 1 * time.Second

const alertRetryLongest time.Duration = 60 * time.Second

// Durable notify decisions belong to the daemon, independently of phone delivery.
func runAlerts(ctx context.Context, state *RuntimeState, cancellation context.Context) error {
	panic("unported: mj-daemon/src/daemon/push_delivery.rs run_alerts")
}

func pushDeliveryRun(ctx context.Context, state *RuntimeState) error {
	panic("unported: mj-daemon/src/daemon/push_delivery.rs run")
}

func deliver(ctx context.Context, clientArg *http.Client, vapid *store.Vapid, delivery store.PushDelivery) error {
	panic("unported: mj-daemon/src/daemon/push_delivery.rs deliver")
}
