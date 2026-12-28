package core

import "errors"

var errMissingRefJob = errors.New("Git ref transaction has no Windows job")

func (c *targetChild) watchRefExit() {
	c.reap()
	close(c.exited)
}

func (c *targetChild) finishRefExit() { c.releaseTree() }

func (c *targetChild) refMembers() (refSnapshot, error) {
	if c.tree.job == nil {
		return refSnapshot{}, errMissingRefJob
	}
	ids, err := c.tree.job.WorkerProcessIDs()
	if err != nil {
		return refSnapshot{}, err
	}
	members, err := c.tree.job.WorkerMembers(ids)
	return refSnapshot{members: members, stop: c.stopRefHelper}, err
}

func (c *targetChild) stopRefHelper(member WorkerIdentity) error {
	if c.tree.job == nil {
		return errMissingRefJob
	}
	return c.tree.job.TerminateWorkerMember(member)
}
