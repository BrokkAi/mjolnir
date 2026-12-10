// Port of mj-daemon/src/daemon/jev_limit.rs.

package daemon

import (
	"context"
	"errors"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func publishNotices(ctx context.Context, state *RuntimeState, cancellation context.Context) {
	revisions := state.Revisions()
	defer revisions.Close()
	local := core.RateLimitChanges()
	sharedReported := false
	fastinoReported := false
	for {
		revisions.BorrowAndUpdate()
		// Subscribed before the limit is read, so a change after the read
		// wakes the wait below.
		localChanged, stopLocal := local.Subscribe()
		own, limited := core.CurrentRateLimit()
		shared := limited && own == core.RateLimitKindSharedProxy
		fastino := limited && own == core.RateLimitKindFastino
		withOwner(state, func(owner *runtimeStateOwner) struct{} {
			for view := range owner.sessions.Values() {
				if !view.Connected || view.Operational == nil {
					continue
				}
				if limit := view.Operational.Get().JevRateLimit; limit != nil {
					switch *limit {
					case core.RateLimitKindSharedProxy:
						shared = true
					case core.RateLimitKindFastino:
						fastino = true
					}
				}
			}
			return struct{}{}
		})
		if shared && !sharedReported {
			sharedReported = true
			state.pushPublicNotice(
				"",
				"The shared Jev proxy rate limit was reached. Turn, question, handback, or GitHub relevance checks may fall back. Add your Fastino key in Settings → Jev to use your own quota.",
			)
		}
		if fastino && !fastinoReported {
			fastinoReported = true
			state.pushPublicNotice(
				"",
				"Fastino rate-limited Jev. Turn, question, handback, or GitHub relevance checks may fall back. Wait for the limit to reset or check your Fastino quota if you supplied a key.",
			)
		}
		if sharedReported && fastinoReported {
			stopLocal()
			return
		}
		wake, stopWaiting := context.WithCancel(cancellation)
		revisionChanged := make(chan error, 1)
		// The waiter is joined on every path below, so it never outlives this
		// iteration.
		go func() { revisionChanged <- revisions.Changed(wake) }()
		revisionsDrained, revisionsClosed := false, false
		select {
		case <-cancellation.Done():
		case err := <-revisionChanged:
			revisionsDrained = true
			revisionsClosed = errors.Is(err, async.ErrChannelClosed)
		case <-localChanged:
		}
		stopWaiting()
		stopLocal()
		if !revisionsDrained {
			<-revisionChanged //nolint:errcheck // joins the stopped waiter; the next pass sees a closed feed again
		}
		if cancellation.Err() != nil || revisionsClosed {
			return
		}
	}
}
