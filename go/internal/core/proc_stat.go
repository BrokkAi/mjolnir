package core

// ProcStat is the fields Mjolnir reads from one Linux /proc/<pid>/stat text.
// It is not Linux-only: a client on any system reads the state and thread
// count of a Linux container's processes.
type ProcStat struct {
	// State is the thread-group leader's state letter, not the process's.
	State byte
	Ppid  uint32
	Pgrp  uint32
	// Threads is num_threads.
	Threads uint32
	// Start is starttime, in clock ticks since boot.
	Start uint64
}

// Zombie is whether the process has finished exiting and waits only to be
// reaped.
//
// The state is the thread-group leader's. A leader that has exited reads `Z`
// while the process's other threads still run and hold its files, sockets
// and locks, so a process is a zombie only once the leader is the last
// thread left: each other thread leaves the count only after it has closed
// its files (exit_files comes before exit_notify in the kernel's do_exit).
func (s ProcStat) Zombie() bool {
	return s.State == 'Z' && s.Threads <= 1
}
