// Port of mj-daemon/src/daemon/actions.rs.

package daemon

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func handleAction(ctx context.Context, action client.DaemonAction, metadata *client.DaemonMetadata, state *RuntimeState, cancellation context.Context) (client.DaemonReply, error) {
	panic("unported: mj-daemon/src/daemon/actions.rs handle_action")
}

func isUpgradeHandoffRefusal(errorArg error) bool {
	panic("unported: mj-daemon/src/daemon/actions.rs is_upgrade_handoff_refusal")
}

// Credential selection lives on the machine owning the profiles.
func transcriptionAuth(config *core.Config, preferred string) (string, bool) {
	panic("unported: mj-daemon/src/daemon/actions.rs transcription_auth")
}

// Find candidate Codex subscription auth files, preferring the session's
// current profile and then sorting all remaining profile IDs.
func authPaths(config *core.Config, preferred string) []string {
	panic("unported: mj-daemon/src/daemon/actions.rs auth_paths")
}

// Return the first auth file containing complete ChatGPT-subscription OAuth
// tokens. API-key auth files are deliberately skipped.
func availableAuth(paths []string) (string, bool) {
	panic("unported: mj-daemon/src/daemon/actions.rs available_auth")
}

func (r *RuntimeState) dismissNotification(ctx context.Context, sessionID string, target core.NotificationDismissal) (uint64, error) {
	panic("unported: mj-daemon/src/daemon/actions.rs RuntimeState::dismiss_notification")
}
