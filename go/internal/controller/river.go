package controller

import (
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// The engine keeps this named volume across removal. Like the tool cache,
// it isn't a user attachment or part of the agent's workspace.
func (c *Controller) addRiverRuntime(session *core.SessionRecord, target *core.TargetsTargetTemplate, executor core.CommandExecutor) error {
	profile := c.Config.Profiles[session.LastProfile]
	r, bound, err := profile.RiverContainer()
	if err != nil || !bound {
		return err
	}
	engine, container := target.ContainerEngine()
	if err := profile.CheckRiverPlacement(session.TargetTemplateID, container); err != nil {
		return err
	}
	host, _, ok := target.ImageHost()
	if !ok {
		return core.RefusalPreconditionf("%s", core.RiverTargetError)
	}
	if err := r.CheckStorage(host, executor); err != nil {
		return err
	}
	args, err := r.RunArgs(engine)
	if err != nil {
		return err
	}
	target.Container.ExtraRunArgs = append(target.Container.ExtraRunArgs, args...)
	return nil
}
