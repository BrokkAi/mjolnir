// Port of the Windows `readable` of mj-core/src/targets.rs's pollable_pipe.

//go:build windows

package core

import (
	"os"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// procPeekNamedPipe is kernel32's PeekNamedPipe, which x/sys/windows does
// not wrap.
var procPeekNamedPipe = windows.NewLazySystemDLL("kernel32.dll").NewProc("PeekNamedPipe")

// pipeReadable reports whether a read of pipe would not block: data is
// waiting, or the peek fails (the read then observes EOF or reports the
// actual pipe error). Otherwise it waits timeout and reports false, so a
// cancelled reader can stop without a read that blocks until the pipe
// closes. Anonymous pipes have no read deadlines on Windows.
func pipeReadable(pipe *os.File, timeout time.Duration) bool {
	var available uint32
	// A zero-length peek does not copy or consume data.
	ok, _, _ := procPeekNamedPipe.Call(pipe.Fd(), 0, 0, 0, uintptr(unsafe.Pointer(&available)), 0)
	if ok == 0 || available > 0 {
		return true
	}
	time.Sleep(timeout)
	return false
}
