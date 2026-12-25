// Port of mj-core/src/worker_suspend.rs: WorkerIdentity::is_alive on Linux.

package core

func workerIdentityIsAlive(w WorkerIdentity) (bool, error) {
	stat, found, err := ReadProcStat(w.Pid)
	if err != nil || !found {
		return false, err
	}
	return stat.Start == w.Start && !stat.Zombie(), nil
}
