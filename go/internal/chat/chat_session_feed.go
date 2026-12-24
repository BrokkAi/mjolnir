package chat

import (
	"context"
	"slices"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// preparedView is one view of a session with its transcript converted, or the
// error that ended the session's feed.
type preparedView struct {
	view client.ManagedSessionView
	// entries is the view's transcript. The chat that receives them owns them.
	// Nil means the transcript is still to be converted.
	entries []core.ChatEntry
	err     error
	// failure is why the view's transcript could not be converted. The feed
	// goes on.
	failure error
}

// sessionFeed is the one owner of a chat's session feed: it waits for each
// view, converts what changed in its transcript off the event loop, and hands
// both over together, in order. A session keeps only its newest view, so what
// arrives during a conversion is merged into the next one, and a conversion
// that started always reaches the chat.
//
// A chat that attaches to another session actor stops its feed and starts a
// new one, so it cannot receive a view of the old one afterwards.
type sessionFeed struct {
	views chan preparedView
	stop  context.CancelFunc
}

// followSession prepares every view of session, starting with its current one.
// shown is what the chat shows now, whose entries are reused.
func followSession(session client.SessionHandle, shown *client.EntryList) *sessionFeed {
	ctx, stop := context.WithCancel(context.Background())
	feed := &sessionFeed{views: make(chan preparedView), stop: stop}
	session = session.Clone()
	entries := shown.Range(0, shown.Len())
	core.Spawn(func() struct{} {
		next := preparedView{view: session.View()}
		for {
			if snapshot := next.view.Snapshot; snapshot != nil && next.err == nil {
				converted, err := core.SpawnBlocking(func() []core.ChatEntry {
					return client.MaterializedChatEntriesReusing(&snapshot.Materialized, entries)
				}).Join(ctx)
				if err != nil {
					next.failure = err
				} else {
					entries, next.entries = converted, slices.Clone(converted)
				}
			}
			select {
			case feed.views <- next:
			case <-ctx.Done():
				return struct{}{}
			}
			if next.err != nil {
				return struct{}{}
			}
			view, err := session.Changed(ctx)
			next = preparedView{view: view, err: err}
		}
	})
	return feed
}

// next is the view that is ready now, if there is one.
func (f *sessionFeed) next() (preparedView, bool) {
	select {
	case prepared := <-f.views:
		return prepared, true
	default:
		return preparedView{}, false
	}
}
