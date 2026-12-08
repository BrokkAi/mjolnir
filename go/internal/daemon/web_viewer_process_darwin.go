//go:build darwin

// Port of mj-daemon/src/web_viewer.rs: sysinfo's process table on macOS, read
// through sysctl.

package daemon

import (
	"bytes"
	"encoding/binary"

	"golang.org/x/sys/unix"
)

// readListenerProcess is what sysinfo reads of one process on macOS: its name
// and start time and owner from `kern.proc.pid`, its executable and
// arguments from `kern.procargs2`. False when the process is gone.
func readListenerProcess(pid uint32) (listenerProcess, bool) {
	info, err := unix.SysctlKinfoProc("kern.proc.pid", int(pid))
	if err != nil || info == nil || info.Proc.P_pid != int32(pid) {
		return listenerProcess{}, false
	}
	name := make([]byte, 0, len(info.Proc.P_comm))
	for _, character := range info.Proc.P_comm {
		if character == 0 {
			break
		}
		name = append(name, byte(character))
	}
	process := listenerProcess{
		name:      string(name),
		user:      info.Eproc.Ucred.Uid,
		userKnown: true,
	}
	if info.Proc.P_starttime.Sec > 0 {
		process.startTime = uint64(info.Proc.P_starttime.Sec)
	}
	process.executable, process.cmd = processArguments(pid)
	return process, true
}

// processArguments splits `kern.procargs2`: the argument count, the
// executable path, padding, then the arguments.
func processArguments(pid uint32) (string, []string) {
	raw, err := unix.SysctlRaw("kern.procargs2", int(pid))
	if err != nil || len(raw) < 4 {
		return "", nil
	}
	count := int(binary.LittleEndian.Uint32(raw[:4]))
	rest := raw[4:]
	end := bytes.IndexByte(rest, 0)
	if end < 0 {
		return "", nil
	}
	executable := string(rest[:end])
	rest = rest[end:]
	for len(rest) > 0 && rest[0] == 0 {
		rest = rest[1:]
	}
	arguments := make([]string, 0, count)
	for len(arguments) < count && len(rest) > 0 {
		end := bytes.IndexByte(rest, 0)
		if end < 0 {
			end = len(rest)
		}
		arguments = append(arguments, string(rest[:end]))
		if end == len(rest) {
			break
		}
		rest = rest[end+1:]
	}
	return executable, arguments
}
