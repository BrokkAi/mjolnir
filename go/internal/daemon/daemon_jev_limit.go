// Port of mj-daemon/src/daemon/jev_limit.rs.

package daemon

import (
	"context"
	"errors"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func sessionJevRateLimit(view *wiretypes.RuntimeSessionView) (core.RateLimitKind, bool) {
	if view == nil || !view.Connected || view.Operational == nil || view.Operational.Get().JevRateLimit == nil {
		return "", false
	}
	return *view.Operational.Get().JevRateLimit, true
}

func sessionJevRateLimitEqual(a, b *wiretypes.RuntimeSessionView) bool {
	left, leftOK := sessionJevRateLimit(a)
	right, rightOK := sessionJevRateLimit(b)
	return leftOK == rightOK && left == right
}

func publishNotices(ctx context.Context, state *RuntimeState, cancellation context.Context) {
	revisions := state.Revisions()
	defer revisions.Close()
	local := core.RateLimitChanges()
	sharedReported := false
	fastinoReported := false
	var previousSessions core.SnapshotMap[string, wiretypes.RuntimeSessionView]
	for {
		revisions.BorrowAndUpdate()
		// Subscribed before the limit is read, so a change after the read
		// wakes the wait below.
		localChanged, stopLocal := local.Subscribe()
		own, limited := core.CurrentRateLimit()
		shared := limited && own == core.RateLimitKindSharedProxy
		fastino := limited && own == core.RateLimitKindFastino
		sessions := withOwner(state, func(owner *runtimeStateOwner) core.SnapshotMap[string, wiretypes.RuntimeSessionView] {
			return owner.sessions
		})
		for _, view := range previousSessions.Changes(sessions, sessionJevRateLimitEqual) {
			if limit, ok := sessionJevRateLimit(view); ok {
				switch limit {
				case core.RateLimitKindSharedProxy:
					shared = true
				case core.RateLimitKindFastino:
					fastino = true
				}
			}
		}
		previousSessions = sessions
		if shared && !sharedReported {
			sharedReported = true
			state.pushPublicNoticef(
				"",
				"The shared Jev proxy rate limit was reached. Turn, question, handback, or GitHub relevance checks may fall back. Add your Fastino key in Settings → Jev to use your own quota.",
			)
		}
		if fastino && !fastinoReported {
			fastinoReported = true
			state.pushPublicNoticef(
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
