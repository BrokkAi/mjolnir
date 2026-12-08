//go:build linux

// Port of mj-daemon/src/web_viewer.rs, the `#[cfg(target_os = "linux")]`
// items: listener ownership is read from /proc and a listener is stopped
// through a pidfd, so a recycled PID can never receive the signal.

package daemon

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Rust: #[cfg(target_os = "linux")]
func signalProcess(handle *os.File) error {
	// The owned pidfd names the inspected process, never a recycled PID.
	if err := unix.PidfdSendSignal(int(handle.Fd()), unix.SIGTERM, nil, 0); err != nil {
		return errors.New(core.IOErrorDisplay(err))
	}
	return nil
}

// Rust: #[cfg(target_os = "linux")]
func openProcessHandle(pid uint32) (*os.File, error) {
	fd, err := unix.PidfdOpen(int(pid), 0)
	if err != nil {
		return nil, fmt.Errorf("Cannot safely open process %d: %s", pid, core.IOErrorDisplay(err))
	}
	return os.NewFile(uintptr(fd), "pidfd"), nil
}

// Rust: #[cfg(target_os = "linux")]
func listenerPids(address netip.AddrPort, _ *atomic.Bool) ([]uint32, error) {
	inodes := map[string]struct{}{}
	for _, source := range []struct {
		path string
		ipv6 bool
	}{{"/proc/net/tcp", false}, {"/proc/net/tcp6", true}} {
		contents, err := os.ReadFile(source.path)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) && source.ipv6 {
				continue
			}
			return nil, fmt.Errorf("read %s: %w", source.path, err)
		}
		first := true
		for line := range strings.Lines(string(contents)) {
			if first {
				first = false
				continue
			}
			fields := strings.Fields(line)
			if len(fields) < 10 {
				return nil, fmt.Errorf("Invalid listener information in %s", source.path)
			}
			if fields[3] != "0A" {
				continue
			}
			candidate, err := procAddress(fields[1], source.ipv6)
			if err != nil {
				return nil, err
			}
			if addressesOverlap(address, candidate) {
				inodes["socket:["+fields[9]+"]"] = struct{}{}
			}
		}
	}
	if len(inodes) == 0 {
		return nil, nil
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, fmt.Errorf("inspect running processes: %w", err)
	}
	pids := map[uint32]struct{}{}
	for _, entry := range entries {
		pid, err := strconv.ParseUint(entry.Name(), 10, 32)
		if err != nil {
			continue
		}
		owns, err := processOwnsListener(filepath.Join("/proc", entry.Name()), inodes)
		if err != nil {
			return nil, err
		}
		if owns {
			pids[uint32(pid)] = struct{}{}
		}
	}
	sorted := make([]uint32, 0, len(pids))
	for pid := range pids {
		sorted = append(sorted, pid)
	}
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	return sorted, nil
}

// Rust: #[cfg(target_os = "linux")]
func processOwnsListener(process string, inodes map[string]struct{}) (bool, error) {
	descriptors, err := os.ReadDir(filepath.Join(process, "fd"))
	if err != nil {
		if vanishedOrInaccessible(err) {
			return false, nil
		}
		return false, fmt.Errorf("inspect listener process descriptors: %w", err)
	}
	for _, descriptor := range descriptors {
		target, err := os.Readlink(filepath.Join(process, "fd", descriptor.Name()))
		if err != nil {
			if vanishedOrInaccessible(err) {
				continue
			}
			return false, fmt.Errorf("inspect listener socket ownership: %w", err)
		}
		if _, owned := inodes[target]; owned {
			return true, nil
		}
	}
	return false, nil
}

// Rust: #[cfg(target_os = "linux")]
func vanishedOrInaccessible(errorArg error) bool {
	return errors.Is(errorArg, fs.ErrPermission) || errors.Is(errorArg, fs.ErrNotExist) ||
		errors.Is(errorArg, syscall.ESRCH)
}

// Rust: #[cfg(target_os = "linux")]
func procAddress(value string, ipv6 bool) (netip.AddrPort, error) {
	host, portText, found := strings.Cut(value, ":")
	if !found {
		return netip.AddrPort{}, errors.New("invalid listener address")
	}
	port, err := parseHexUint(portText, 16)
	if err != nil {
		return netip.AddrPort{}, fmt.Errorf("invalid listener port: %w", err)
	}
	if ipv6 {
		if len(host) != 32 || !isASCII(host) {
			return netip.AddrPort{}, errors.New("invalid IPv6 listener")
		}
		var bytes [16]byte
		for index := 0; index < 4; index++ {
			word, err := parseHexUint(host[index*8:index*8+8], 32)
			if err != nil {
				return netip.AddrPort{}, err
			}
			binary.NativeEndian.PutUint32(bytes[index*4:], uint32(word))
		}
		return netip.AddrPortFrom(netip.AddrFrom16(bytes), uint16(port)), nil
	}
	word, err := parseHexUint(host, 32)
	if err != nil {
		return netip.AddrPort{}, err
	}
	var bytes [4]byte
	binary.NativeEndian.PutUint32(bytes[:], uint32(word))
	return netip.AddrPortFrom(netip.AddrFrom4(bytes), uint16(port)), nil
}

func isASCII(value string) bool {
	for index := 0; index < len(value); index++ {
		if value[index] >= 0x80 {
			return false
		}
	}
	return true
}

// parseHexUint is `u16/u32::from_str_radix(text, 16)`, with Rust's error
// texts. Rust accepts an optional leading `+` and no other sign.
func parseHexUint(text string, bits int) (uint64, error) {
	if text == "" {
		return 0, errors.New("cannot parse integer from empty string")
	}
	digits := strings.TrimPrefix(text, "+")
	if digits == "" {
		return 0, errors.New("invalid digit found in string")
	}
	var value uint64
	for index := 0; index < len(digits); index++ {
		digit := digits[index]
		var n uint64
		switch {
		case digit >= '0' && digit <= '9':
			n = uint64(digit - '0')
		case digit >= 'a' && digit <= 'f':
			n = uint64(digit-'a') + 10
		case digit >= 'A' && digit <= 'F':
			n = uint64(digit-'A') + 10
		default:
			return 0, errors.New("invalid digit found in string")
		}
		value = value*16 + n
		if value >= 1<<uint(bits) {
			return 0, errors.New("number too large to fit in target type")
		}
	}
	return value, nil
}

// Rust: #[cfg(target_os = "linux")]
func addressesOverlap(a netip.AddrPort, b netip.AddrPort) bool {
	return a.Port() == b.Port() &&
		(a.Addr().IsUnspecified() || b.Addr().IsUnspecified() ||
			a.Addr() == b.Addr() || a.Addr().Unmap() == b.Addr().Unmap())
}

// readListenerProcess is what sysinfo reads of one process on Linux: its
// name and command line, its executable, the owner of its /proc directory
// and its start time. False when the process is gone.
func readListenerProcess(pid uint32) (listenerProcess, bool) {
	directory := "/proc/" + strconv.FormatUint(uint64(pid), 10)
	info, err := os.Stat(directory)
	if err != nil {
		return listenerProcess{}, false
	}
	stat, err := os.ReadFile(directory + "/stat")
	if err != nil {
		return listenerProcess{}, false
	}
	process := listenerProcess{}
	if status, ok := info.Sys().(*syscall.Stat_t); ok {
		process.user = status.Uid
		process.userKnown = true
	}
	// The command name may hold spaces and parentheses; the fields after the
	// last `)` start with the state.
	text := string(stat)
	opening, closing := strings.IndexByte(text, '('), strings.LastIndexByte(text, ')')
	if opening < 0 || closing < opening {
		return listenerProcess{}, false
	}
	process.name = text[opening+1 : closing]
	fields := strings.Fields(text[closing+1:])
	if len(fields) > 19 {
		if ticks, err := strconv.ParseUint(fields[19], 10, 64); err == nil {
			process.startTime = bootTimeSeconds() + ticks/clockTicksPerSecond
		}
	}
	if executable, err := os.Readlink(directory + "/exe"); err == nil {
		process.executable = executable
	}
	if command, err := os.ReadFile(directory + "/cmdline"); err == nil {
		trimmed := strings.TrimSuffix(string(command), "\x00")
		if trimmed != "" {
			process.cmd = strings.Split(trimmed, "\x00")
		}
	}
	return process, true
}

// clockTicksPerSecond is `sysconf(_SC_CLK_TCK)`, which is 100 on every Linux
// ABI Mjolnir targets (USER_HZ is fixed by the kernel interface).
const clockTicksPerSecond = 100

// bootTimeSeconds is the `btime` line of /proc/stat.
func bootTimeSeconds() uint64 {
	contents, err := os.ReadFile("/proc/stat")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(contents), "\n") {
		if value, found := strings.CutPrefix(line, "btime "); found {
			seconds, err := strconv.ParseUint(strings.TrimSpace(value), 10, 64)
			if err == nil {
				return seconds
			}
		}
	}
	return 0
}
