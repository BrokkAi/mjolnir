package core

import (
	"bytes"
	"encoding/binary"

	"golang.org/x/sys/unix"
)

// ProcessCommandLine is a process's arguments, as sysinfo reads them from
// `kern.procargs2`: the argument count, the executable path, padding, then
// the arguments. False when the process cannot be read, as for an exiting
// one.
func ProcessCommandLine(pid uint32) ([]string, bool) {
	raw, err := unix.SysctlRaw("kern.procargs2", int(pid))
	if err != nil || len(raw) < 4 {
		return nil, false
	}
	count := int(binary.LittleEndian.Uint32(raw[:4]))
	rest := raw[4:]
	// The executable path, then the NUL padding before the first argument.
	end := bytes.IndexByte(rest, 0)
	if end < 0 {
		return nil, false
	}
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
	return arguments, true
}
