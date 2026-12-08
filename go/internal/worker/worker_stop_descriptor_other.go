// Port of mj-worker/src/worker_stop.rs: socket descriptors exist only on
// Windows.

//go:build !windows

package worker

// socketDescriptorOwnedBy is never true: only Windows control sockets are
// descriptors.
func socketDescriptorOwnedBy(string, uint32, string) bool { return false }
