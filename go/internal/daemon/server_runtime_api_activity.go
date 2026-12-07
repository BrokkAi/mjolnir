// Port of mj-daemon/src/server_runtime/api_activity.rs.

// Record the UI's activity facts without doing database work on its loop,
// and without letting a recording failure stop the server.

package daemon

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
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
	panic("unported: mj-daemon/src/server_runtime/api_activity.rs record_activity_stream")
}
