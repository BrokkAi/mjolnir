// Port of mj-worker/src/worker_stop/suspension.rs: the Linux parts.

//go:build linux

package worker

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// suspendSupported: a Linux worker quiesces its checkout only while it reaps
// the children reparented to it.
func suspendSupported() bool { return core.OrphansActive() }

func sealSuspendSpawns() { core.OrphansSealSpawns() }

func suspendNoChildren() (bool, error) {
	if err := core.OrphansReapAdoptedChildren(); err != nil {
		return false, err
	}
	hasChildren, err := core.OrphansHasChildren()
	return !hasChildren, err
}

// signalVerified signals the process expected describes while it is still
// the same process and stillOwned holds for it, and reports whether it did.
func signalVerified(expected *processEntry, signalNumber syscall.Signal, stillOwned func(*processEntry) bool) (bool, error) {
	// First pin the kernel process identity. The subsequent stat and
	// ownership reads can reject a recycled PID, and signalling never uses
	// the number.
	descriptor, err := unix.PidfdOpen(int(expected.pid), 0)
	if err != nil {
		return false, disappeared(err)
	}
	defer unix.Close(descriptor) //nolint:errcheck // pidfd: closing it cannot lose data
	entry, found, err := processTableLookup(expected.pid)
	if err != nil {
		return false, err
	}
	if !found || !entry.isLiveInstanceOf(expected) || !stillOwned(&entry) {
		return false, nil
	}
	if err := unix.PidfdSendSignal(descriptor, signalNumber, nil, 0); err != nil {
		return false, disappeared(err)
	}
	return true, nil
}

func checkoutHolders(checkout string) ([]string, error) {
	checkout, err := core.Canonicalize(checkout)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	table, err := processTableList()
	if err != nil {
		return nil, err
	}
	// holds is whether directory shows a working directory, root or open
	// file inside the checkout, and whether a link could not be read or the
	// open files listed none (a leader that exits drops its file table, and
	// its listing then reads empty without an error).
	holds := func(directory string) (held, incomplete bool) {
		inside := func(path string) bool {
			target, err := os.Readlink(path)
			incomplete = incomplete || err != nil
			return err == nil && suspensionPathStartsWith(target, checkout)
		}
		if inside(filepath.Join(directory, "cwd")) || inside(filepath.Join(directory, "root")) {
			return true, false
		}
		entries, err := os.ReadDir(filepath.Join(directory, "fd"))
		if err != nil || len(entries) == 0 {
			return false, true
		}
		held = slices.ContainsFunc(entries, func(entry os.DirEntry) bool {
			return inside(filepath.Join(directory, "fd", entry.Name()))
		})
		return held, incomplete
	}
	var holders []string
	for i := range table {
		process := &table[i]
		if process.zombie {
			continue
		}
		holdsFiles, incomplete := holds(fmt.Sprintf("/proc/%d", process.pid))
		if !holdsFiles && incomplete {
			threads, err := threadDirectories(process.pid)
			if err != nil {
				return nil, err
			}
			holdsFiles = slices.ContainsFunc(threads, func(thread string) bool {
				held, _ := holds(thread)
				return held
			})
		}
		if !holdsFiles {
			continue
		}
		current, found, err := processTableLookup(process.pid)
		if err != nil {
			return nil, err
		}
		if found && current.isLiveInstanceOf(process) {
			// The short command name, never the arguments: an unrelated
			// process's command line can carry credentials, and this text
			// reaches the user's refusal.
			name, _ := os.ReadFile(fmt.Sprintf("/proc/%d/comm", process.pid))
			holders = append(holders, fmt.Sprintf("%d %s", process.pid, strings.TrimSpace(strings.ToValidUTF8(string(name), "�"))))
		}
	}
	return holders, nil
}

// suspensionPathStartsWith is Path::starts_with: whole components only.
func suspensionPathStartsWith(path, base string) bool {
	return path == base || strings.HasPrefix(path, strings.TrimSuffix(base, "/")+"/")
}

func markedProcess(pid uint32, sessionID string) bool {
	return sessionMarker(pid, []byte("MJ_SESSION_ID="+sessionID)) == WorkFactsMarkerPresent
}
