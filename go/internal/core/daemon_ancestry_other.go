//go:build !linux

// Port of mj-core/src/daemon_ancestry.rs: worker_ancestor off Linux.

package core

// FindWorkerAncestor finds a worker among a process's ancestors; only Linux
// can (Rust's worker_ancestor).
func FindWorkerAncestor(uint32) (WorkerAncestor, bool) {
	return WorkerAncestor{}, false
}
