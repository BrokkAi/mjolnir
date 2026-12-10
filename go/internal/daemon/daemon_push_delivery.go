// Port of mj-daemon/src/daemon/push_delivery.rs.

// The daemon's Web Push delivery loop.

package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"reflect"
	"strconv"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

type notificationInputs = *map[string]store.PushEntry

//sumtype:decl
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
	// Rust's `previous` is an `Option<NotificationInputs>`, and the inputs are
	// themselves optional (no cards published); recorded is the outer option.
	previous notificationInputs
	recorded bool
}

func (n *notificationReconciler) reconcile(ctx context.Context, runtimeArg wiretypes.RuntimeProjection) (notificationObservation, error) {
	var inputs notificationInputs
	if entries, published := store.CardEntries(&runtimeArg); published {
		inputs = &entries
	}
	if n.recorded && reflect.DeepEqual(n.previous, inputs) {
		return notificationObservationUnchanged{}, nil
	}
	// Only a panicked storage task is fatal; a failed write is retried.
	type reconciled struct {
		result *store.NotificationReconcile
		err    error
	}
	outcome, err := store.Blocking(ctx, func() (reconciled, error) {
		result, err := store.ReconcileNotifications(&runtimeArg)
		return reconciled{result: result, err: err}, nil
	})
	if err != nil {
		return nil, err
	}
	if outcome.err != nil {
		slog.Warn("notification reconciliation failed; the next runtime revision retries", "error", errorChainText(outcome.err))
		return notificationObservationFailed{}, nil
	}
	// Refused observations were not accepted: retain the previous inputs so
	// a lapsed handoff can reobserve them, as a fresh daemon would.
	result := outcome.result
	if result == nil {
		return notificationObservationDeferred{}, nil
	}
	// Partial observations commit successful items, but the next
	// runtime revision must retry any unreadable items.
	if result.Complete {
		n.previous, n.recorded = inputs, true
		return notificationObservationObserved{value: result.AlertsChanged}, nil
	}
	n.previous, n.recorded = nil, false
	return notificationObservationIncomplete{value: result.AlertsChanged}, nil
}

// A refused observation waits on the admission owner, not an unrelated runtime event.
func waitForNotificationChange(ctx context.Context, observation notificationObservation, revisions *async.WatchReceiver[uint64], cancellation context.Context, retryAfter time.Duration) (bool, error) {
	feedClosed := func(err error) error {
		return fmt.Errorf("notification runtime feed closed: %w", err)
	}
	switch observation.(type) {
	case notificationObservationDeferred:
		if core.UpgradeGate().WaitAfterDraining(cancellation) {
			return true, nil
		}
		<-cancellation.Done()
		return false, nil
	case notificationObservationFailed, notificationObservationIncomplete:
		// A failed write or unreadable item retries on the backoff or the next
		// revision, whichever is first: an idle daemon may publish no revision.
		wait, stopWaiting := context.WithTimeout(cancellation, retryAfter)
		defer stopWaiting()
		err := revisions.Changed(wait)
		switch {
		case err == nil:
			return true, nil
		case cancellation.Err() != nil:
			return false, nil
		case wait.Err() != nil:
			return true, nil
		default:
			return false, feedClosed(err)
		}
	default:
		err := revisions.Changed(cancellation)
		switch {
		case err == nil:
			return true, nil
		case cancellation.Err() != nil:
			return false, nil
		default:
			return false, feedClosed(err)
		}
	}
}

// Latency choices for retrying a transient storage failure, not limits: the
// first retry comes after about a second, doubling to a minute, and a
// success resets it. A new runtime revision always retries at once.
const alertRetryFirst time.Duration = 1 * time.Second

const alertRetryLongest time.Duration = 60 * time.Second

// Durable notify decisions belong to the daemon, independently of phone delivery.
func runAlerts(ctx context.Context, state *RuntimeState, cancellation context.Context) error {
	if core.UpgradeWaitForStartupRecovery(cancellation) != nil {
		return nil
	}
	revisions := state.Revisions()
	defer revisions.Close()
	var observer notificationReconciler
	backoff := alertRetryFirst
	for {
		revisions.BorrowAndUpdate()
		runtimeArg, err := state.runtimePublication()
		if err != nil {
			return err
		}
		if cancellation.Err() != nil {
			return nil
		}
		changed, err := observer.reconcile(cancellation, runtimeArg)
		if cancellation.Err() != nil {
			return nil
		}
		if err != nil {
			return err
		}
		if incomplete, ok := changed.(notificationObservationIncomplete); ok && incomplete.value {
			state.publishRevision()
		}
		switch changed.(type) {
		case notificationObservationFailed, notificationObservationIncomplete:
			waited := backoff
			backoff = min(backoff*2, alertRetryLongest)
			proceed, err := waitForNotificationChange(ctx, changed, revisions, cancellation, waited)
			if err != nil {
				return err
			}
			if !proceed {
				return nil
			}
			continue
		default:
		}
		backoff = alertRetryFirst
		if observed, ok := changed.(notificationObservationObserved); ok {
			if observed.value {
				state.publishRevision()
			}
		}
		proceed, err := waitForNotificationChange(ctx, changed, revisions, cancellation, alertRetryFirst)
		if err != nil {
			return err
		}
		if !proceed {
			return nil
		}
	}
}

func recordNotificationsIgnored(records core.SnapshotMap[string, core.SessionRecord], id string) bool {
	record := records.GetShared(id)
	return record != nil && record.NotificationsIgnored
}

// Payload text and revision are read at claim time; they do not change
// whether a delivery is eligible. Records only affect CardEntries through
// NotificationsIgnored for sessions carrying a notification or decision card.
// Deadlines, receipts and store wakes retry claimed or queued entries.
func pushEligibilityEqual(a, b wiretypes.RuntimeProjection) bool {
	ac, bc := a.Metadata.NotificationCards, b.Metadata.NotificationCards
	if a.Metadata.OperatorPresence.Away != b.Metadata.OperatorPresence.Away ||
		!((ac == nil && bc == nil) || (ac != nil && bc != nil && *ac == *bc)) ||
		a.DecisionCards != b.DecisionCards || a.Metadata.SessionAttention != b.Metadata.SessionAttention {
		return false
	}
	if a.Records == b.Records {
		return true
	}
	for _, card := range b.DecisionCards.All() {
		if recordNotificationsIgnored(a.Records, card.SessionID) != recordNotificationsIgnored(b.Records, card.SessionID) {
			return false
		}
	}
	if bc != nil {
		for session := range bc.Keys() {
			if recordNotificationsIgnored(a.Records, session) != recordNotificationsIgnored(b.Records, session) {
				return false
			}
		}
	}
	return true
}

func pushDeliveryRun(ctx context.Context, state *RuntimeState) error {
	return pushDeliveryRunWith(ctx, state, store.PushReady)
}

func pushDeliveryRunWith(ctx context.Context, state *RuntimeState, pushReady func(*wiretypes.RuntimeProjection) ([]store.PushDelivery, *int64, bool, error)) error {
	// Let the startup owner settle before the first map can consume cutover.
	if core.UpgradeWaitForStartupRecovery(ctx) != nil {
		return nil
	}
	vapid, err := store.Blocking(ctx, store.VapidLoad)
	if err != nil {
		return err
	}
	httpClient := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	revisions := state.Revisions()
	defer revisions.Close()
	// Each send reports to completed; the loop reads one report per send. A
	// send still running when the loop ends is cancelled and collected, as
	// dropping Rust's JoinSet aborts its tasks.
	sendCtx, stopSends := context.WithCancel(ctx)
	completed := make(chan error)
	inFlight := 0
	defer func() {
		stopSends()
		for ; inFlight > 0; inFlight-- {
			if err := <-completed; err != nil && !errors.Is(err, context.Canceled) {
				slog.Warn("Web Push delivery ended with the daemon", "error", err)
			}
		}
	}()
	if _, err := store.Blocking(ctx, func() (struct{}, error) { return struct{}{}, store.PushRecover() }); err != nil {
		return err
	}
	type ready struct {
		due    []store.PushDelivery
		next   *int64
		active bool
	}
	var batch ready
	var previous wiretypes.RuntimeProjection
	revisionOnly := false
	for {
		revisions.BorrowAndUpdate()
		runtimeArg, err := state.runtimePublication()
		if err != nil {
			return err
		}
		if !revisionOnly || !pushEligibilityEqual(previous, runtimeArg) {
			batch, err = store.Blocking(ctx, func() (ready, error) {
				due, next, active, err := pushReady(&runtimeArg)
				return ready{due: due, next: next, active: active}, err
			})
			if err != nil {
				if ctx.Err() != nil {
					return nil
				}
				return err
			}
			var cards *core.SnapshotMap[string, wiretypes.NotificationCard]
			if runtimeArg.Metadata.NotificationCards != nil {
				snapshot := *runtimeArg.Metadata.NotificationCards
				cards = &snapshot
			}
			previous = wiretypes.RuntimeProjection{
				Records: runtimeArg.Records, DecisionCards: runtimeArg.DecisionCards,
				Metadata: wiretypes.RuntimeMetadata{
					OperatorPresence:  runtimeArg.Metadata.OperatorPresence,
					NotificationCards: cards,
					SessionAttention:  runtimeArg.Metadata.SessionAttention,
				},
			}
		} else {
			batch.due = nil
		}

		for _, delivery := range batch.due {
			inFlight++
			go func() {
				defer func() {
					if recovered := recover(); recovered != nil {
						// Rust's "push task disappeared" names an empty join
						// set; a panicked send is the bare join error.
						completed <- fmt.Errorf("task panicked: %v", recovered)
					}
				}()
				completed <- deliver(sendCtx, httpClient, vapid, delivery)
			}()
		}
		// Serialize each device/tag so an older request cannot replace a newer
		// card. Other sessions and devices continue independently.
		var deadline <-chan time.Time
		var deadlineTimer *time.Timer
		if batch.next != nil {
			delay := max(*batch.next-time.Now().Unix(), 0)
			// A service's Retry-After can exceed this clock's range.
			// In that case, the service waits for a state change.
			if delay <= math.MaxInt64/int64(time.Second) {
				deadlineTimer = time.NewTimer(time.Duration(delay) * time.Second)
				deadline = deadlineTimer.C
			}
		}
		completions := completed
		if inFlight == 0 {
			completions = nil
		}
		var revisionChanged <-chan struct{}
		if batch.active || batch.next != nil || inFlight > 0 {
			revisionChanged = revisions.ChangedReady()
		}
		var outcome error
		revisionOnly = false
		select {
		case <-ctx.Done():
		case <-revisionChanged:
			revisionOnly = true
			if _, err := revisions.HasChanged(); err != nil {
				outcome = fmt.Errorf("push runtime feed closed: %w", err)
			}
		case <-store.WakeSignal():
		case err := <-completions:
			inFlight--
			outcome = err
		case <-deadline:
		}
		if deadlineTimer != nil {
			deadlineTimer.Stop()
		}
		if outcome != nil {
			return outcome
		}
		if ctx.Err() != nil {
			return nil
		}
	}
}

func deliver(ctx context.Context, clientArg *http.Client, vapid *store.Vapid, delivery store.PushDelivery) error {
	endpoint := delivery.Subscription.Endpoint
	identity := delivery.Identity
	body, err := store.Encrypt(&delivery.Subscription, []byte(delivery.Payload))
	if err != nil {
		return err
	}
	authorization, err := vapid.Authorization(endpoint)
	if err != nil {
		return err
	}
	// At-least-once: a crash after remote acceptance but before this receipt can
	// repeat a send. Stable session tags replace the card; they cannot prevent
	// a second alert after dismissal. Never discard unknown outcomes.
	var serviceStatus *uint16
	var retryAfter *int64
	var failure *string
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	var response *http.Response
	if err == nil {
		request.Header.Set("Authorization", authorization)
		request.Header.Set("Content-Encoding", "aes128gcm")
		request.Header.Set("Content-Type", "application/octet-stream")
		// RFC 8030 requires TTL. Retain notifications for one day when a phone is offline.
		request.Header.Set("TTL", "86400")
		response, err = clientArg.Do(request)
	}
	switch {
	case err != nil && ctx.Err() != nil:
		// The daemon is stopping: the outcome stays unknown, and the next
		// startup's recovery treats the send as uncertain.
		return ctx.Err()
	case err != nil:
		// Subscription URLs are capabilities: retain diagnostics without them.
		reason := "error sending request"
		if request == nil {
			reason = "builder error"
		}
		text := fmt.Sprintf("push transport failed; outcome unknown: %s", reason)
		failure = &text
	default:
		defer response.Body.Close()
		status := response.StatusCode
		code := uint16(status)
		serviceStatus = &code
		accepted := status >= 200 && status < 300
		if !accepted {
			text := fmt.Sprintf("push service returned %s", pushStatusDisplay(status))
			failure = &text
		}
		switch {
		case status == 429 || status >= 500 && status < 600:
			retryAfter = pushRetryAfter(response.Header.Get("Retry-After"), time.Now().Unix())
		case !accepted:
			// Permanent rejection: keep the error visible until re-enrollment.
			permanent := int64(math.MaxInt64)
			retryAfter = &permanent
		}
	}
	if failure != nil {
		slog.Warn("Web Push delivery deferred", "error", *failure)
	}
	// Exponential backoff has no guessed retry cap. The persisted due time
	// prevents hot retry loops when the service omits Retry-After.
	seconds := int64(math.MaxInt64)
	if delivery.Failures < 64 {
		// A shift by 63 wraps negative, as Rust's checked_shl leaves it.
		seconds = int64(1) << delivery.Failures
	}
	at := core.SaturatingAddInt64(time.Now().Unix(), seconds)
	if retryAfter != nil {
		at = *retryAfter
	}
	_, err = store.Blocking(ctx, func() (struct{}, error) {
		return struct{}{}, store.PushResult(delivery.Subscription, delivery.Enrollment, identity, serviceStatus, at, failure)
	})
	return err
}

// pushRetryAfter is the due time a Retry-After header names: a count of
// seconds from now or an HTTP date. A value that is neither, or a header
// that is not visible ASCII (the http crate's `to_str` refuses it), names
// none.
func pushRetryAfter(value string, now int64) *int64 {
	for _, b := range []byte(value) {
		if !(b >= 32 && b < 127 || b == '\t') {
			return nil
		}
	}
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil {
		due := core.SaturatingAddInt64(now, max(seconds, 0))
		return &due
	}
	if date, ok := core.ParseChronoRFC2822(value); ok {
		due := date.Unix()
		return &due
	}
	return nil
}

// pushStatusDisplay is the http crate's StatusCode Display: the code and its
// canonical reason, which for a few codes is worded differently from
// net/http's.
func pushStatusDisplay(status int) string {
	reason := http.StatusText(status)
	switch status {
	case http.StatusNonAuthoritativeInfo:
		reason = "Non Authoritative Information"
	case http.StatusRequestEntityTooLarge:
		reason = "Payload Too Large"
	case http.StatusRequestURITooLong:
		reason = "URI Too Long"
	case http.StatusRequestedRangeNotSatisfiable:
		reason = "Range Not Satisfiable"
	case http.StatusUnprocessableEntity:
		reason = "Unprocessable Entity"
	case http.StatusEarlyHints:
		reason = ""
	}
	if reason == "" {
		reason = "<unknown status code>"
	}
	return strconv.Itoa(status) + " " + reason
}
