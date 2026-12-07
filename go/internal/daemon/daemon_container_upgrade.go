// Port of mj-daemon/src/daemon/container_upgrade.rs.

package daemon

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func retainedUpgradePreview(plan *targets.RetainedContainer, session core.SessionRecord) core.ContainerUpgradePreview {
	panic("unported: mj-daemon/src/daemon/container_upgrade.rs retained_upgrade_preview")
}

// Save deferred settings or return the confirmation for applying them now.
func (r *RuntimeState) setContainerSettings(ctx context.Context, sessionID string, settings core.ContainerSettingsChange) (core.ContainerUpgradePreview, bool, error) {
	panic("unported: mj-daemon/src/daemon/container_upgrade.rs RuntimeState::set_container_settings")
}

func (r *RuntimeState) PreviewContainerUpgrade(ctx context.Context, sessionID string) (core.ContainerUpgradePreview, error) {
	panic("unported: mj-daemon/src/daemon/container_upgrade.rs RuntimeState::preview_container_upgrade")
}

// Acceptance returns only after the selection is durable. The lifecycle
// continues independently of the caller and of daemon handoff while idle.
func (r *RuntimeState) UpgradeContainer(ctx context.Context, request core.ContainerUpgradeRequest) error {
	panic("unported: mj-daemon/src/daemon/container_upgrade.rs RuntimeState::upgrade_container")
}
