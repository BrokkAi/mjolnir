package worker

import (
	"log/slog"
	"os"

	"golang.org/x/sys/unix"
)

// monitorPipeCapacity is how much pipe holds. A command can change it for a
// pipe it inherits (F_SETPIPE_SZ), so the kernel is asked.
func monitorPipeCapacity(pipe *os.File) int {
	var capacity int
	var failure error
	connection, err := pipe.SyscallConn()
	if err == nil {
		err = connection.Control(func(fd uintptr) {
			capacity, failure = unix.FcntlInt(fd, unix.F_GETPIPE_SZ, 0)
		})
	}
	if err == nil {
		err = failure
	}
	if err != nil {
		slog.Warn("could not read the monitor pipe's capacity; using the default", "error", err)
		return 64 * 1024 // pipe(7)
	}
	return capacity
}
