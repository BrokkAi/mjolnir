package core

import (
	"errors"
	"slices"
)

var errMissingRefJob = errors.New("Git ref transaction has no Windows job")

func (c *targetChild) watchRefExit() {
	c.reap()
	close(c.exited)
}

func (c *targetChild) finishRefExit() { c.releaseTree() }

func (c *targetChild) refMembers(owners []WorkerIdentity) ([]WorkerIdentity, error) {
	if c.tree.job == nil {
		return nil, errMissingRefJob
	}
	ids, err := c.tree.job.WorkerProcessIDs()
	if err != nil {
		return nil, err
	}
	members, err := c.tree.job.WorkerMembers(ids)
	return slices.DeleteFunc(members, func(member WorkerIdentity) bool {
		return slices.Contains(owners, member)
	}), err
}

func (c *targetChild) stopRefHelper(member WorkerIdentity) error {
	if c.tree.job == nil {
		return errMissingRefJob
	}
	return c.tree.job.TerminateWorkerMember(member)
}
