// Port of mj-controller/src/controller/container_upgrade.rs.

package controller

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// Historical recreation may have started a replacement before publishing
// Running. A live journal wins over every older checkpoint.
func (c *Controller) ReconnectLegacyRestart(ctx context.Context, sessionID string, executor core.CommandExecutor) (bool, error) {
	panic("unported: mj-controller/src/controller/container_upgrade.rs Controller::reconnect_legacy_restart")
}

// Replace an explicitly selected container under the worker's atomic idle
// reservation. The private journal and profile are transferred separately from retained
// workspace/cache mounts; no checkpoint or worker-root reset is involved.
func (c *Controller) UpgradeContainerWorker(ctx context.Context, admission *core.SessionAdmission, sessionID string, plan *targets.RetainedContainer, recovering bool, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, commit func() (bool, error)) error {
	panic("unported: mj-controller/src/controller/container_upgrade.rs Controller::upgrade_container_worker")
}

func (c *Controller) RecoverRemovedRestartContainer(ctx context.Context, sessionID string, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/container_upgrade.rs Controller::recover_removed_restart_container")
}

func (c *Controller) recoverRemovedResumeContainer(ctx context.Context, sessionID string, discardQueue bool, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/container_upgrade.rs Controller::recover_removed_resume_container")
}

func (c *Controller) recoverRemovedContainerWithMode(ctx context.Context, sessionID string, executor core.CommandExecutor, forResume bool, discardQueue bool) error {
	panic("unported: mj-controller/src/controller/container_upgrade.rs Controller::recover_removed_container_with_mode")
}

func (c *Controller) PlanContainerUpgrade(sessionID string, operationID string, executor core.CommandExecutor) (targets.RetainedContainer, error) {
	panic("unported: mj-controller/src/controller/container_upgrade.rs Controller::plan_container_upgrade")
}

func (c *Controller) PlanContainerSettingsReplacement(sessionID string, operationID string, settings *core.ContainerSettingsChange, executor core.CommandExecutor) (targets.RetainedContainer, bool, error) {
	panic("unported: mj-controller/src/controller/container_upgrade.rs Controller::plan_container_settings_replacement")
}

func (c *Controller) planContainerReplacement(sessionID string, operationID string, settings *core.ContainerSettingsChange, executor core.CommandExecutor) (targets.RetainedContainer, error) {
	panic("unported: mj-controller/src/controller/container_upgrade.rs Controller::plan_container_replacement")
}

func (c *Controller) RecordContainerUpgrade(sessionID string, plan *targets.RetainedContainer) error {
	panic("unported: mj-controller/src/controller/container_upgrade.rs Controller::record_container_upgrade")
}

// Pending relay waits yield immediately when daemon handoff interrupts them.
func whileUpgradeActive[T any](ctx context.Context, executor core.CommandExecutor, future func(ctx context.Context) (T, error)) (T, error) {
	panic("unported: mj-controller/src/controller/container_upgrade.rs while_upgrade_active")
}
