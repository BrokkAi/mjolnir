// Port of mj-daemon/src/server_runtime/api_activity.rs.

// Record the UI's activity facts without doing database work on its loop,
// and without letting a recording failure stop the server.

package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Drain activity changes into the database for as long as the viewer
// publishes them.
//
// A recording failure is not fatal: `recorded` is left where it was so the
// same diff is retried on the next snapshot, and the loop keeps running. The
// only way out is the watch sender going away.
func recordActivityStream(ctx context.Context, snapshots *sessionruntime.WatchReceiver[server.ViewerSnapshot], record func([]struct {
	V0 string
	V1 core.ApiActivityState
}, int64) error) error {
	var recorded server.ViewerSessions
	var lastFailure *string
	for {
		current := snapshots.BorrowAndUpdate().Sessions
		var changed []struct {
			V0 string
			V1 core.ApiActivityState
		}
		for id, row := range recorded.Rows.Changes(current.Rows, (*server.ViewerSession).Equal) {
			if row == nil {
				continue
			}
			activity := row.ApiActivity()
			if previous, found := recorded.Get(id); found && reflect.DeepEqual(previous.ApiActivity(), activity) {
				continue
			}
			changed = append(changed, struct {
				V0 string
				V1 core.ApiActivityState
			}{id, activity})
		}
		if len(changed) == 0 {
			recorded = current
		} else {
			task := core.SpawnBlockingIn(ctx, func() error {
				return record(changed, time.Now().UnixMilli())
			})
			joined, err := task.Join(ctx)
			if err != nil {
				if ctx.Err() != nil {
					logAbandonedTask("API activity recorder", task)
					return err
				}
				err = fmt.Errorf("API activity recorder task failed: %w", err)
			} else {
				err = joined
			}
			if err == nil {
				if lastFailure != nil {
					lastFailure = nil
					slog.Info("API activity recorder recovered")
				}
				recorded = current
			} else {
				// Keep `recorded` where it was: the same diff is retried on
				// the next snapshot. Log only when the failure is new, so a
				// persistent one (a stopped writer during shutdown) cannot
				// flood the log.
				text := errorChainText(err)
				switch {
				case lastFailure != nil && *lastFailure == text:
					slog.Debug("the native API activity recorder is still failing", "error", err)
				case store.IsBusyError(err):
					slog.Warn("the native API activity recorder found the database busy; retrying on the next change", "error", err)
				default:
					slog.Warn("the native API activity recorder could not record a change; retrying on the next change", "error", err)
				}
				lastFailure = &text
			}
		}
		if err := snapshots.Changed(ctx); err != nil {
			if errors.Is(err, sessionruntime.ErrChannelClosed) {
				return nil
			}
			return err
		}
	}
}
