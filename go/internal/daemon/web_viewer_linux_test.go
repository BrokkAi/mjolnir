//go:build linux

// Port of the Linux tests of the inline test module `tests` of
// mj-daemon/src/web_viewer.rs.

package daemon

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
)

// Hard-won: bcdb101ce: process exit during listener inspection failed the scan.
func TestListenerScanSkipsProcessThatExitsAfterListing(t *testing.T) {
	child := exec.Command("sleep", "30")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	process, err := os.Open(fmt.Sprintf("/proc/%d", child.Process.Pid))
	if err != nil {
		t.Fatal(err)
	}
	defer process.Close()
	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = child.Wait()
	// The open proc directory retains the dead process identity even after it is reaped.
	path := fmt.Sprintf("/proc/self/fd/%d", process.Fd())
	_, err = os.ReadDir(filepath.Join(path, "fd"))
	if !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("reading the dead process's descriptors failed with %v, want ESRCH", err)
	}
	owns, err := processOwnsListener(path, map[string]struct{}{})
	if err != nil || owns {
		t.Fatalf("processOwnsListener = %v, %v", owns, err)
	}
}

func TestInspectionFindsRealListenerAndRefusesToStopTheCurrentDaemon(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	address := netip.MustParseAddrPort(listener.Addr().String())
	pids, err := listenerPids(address, new(atomic.Bool))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(pids, uint32(os.Getpid())) {
		t.Fatalf("socket %v owners: %v; expected %d", address, pids, os.Getpid())
	}
	processes, err := InspectListener(address)
	if err != nil {
		t.Fatal(err)
	}
	own := slices.IndexFunc(processes, func(process client.WebListenerProcess) bool { return process.Pid == uint32(os.Getpid()) })
	if own < 0 {
		t.Fatal("listener owner must be found")
	}
	owner := processes[own]
	if owner.StopDisabledReason == nil || !strings.Contains(*owner.StopDisabledReason, "current daemon") {
		t.Fatalf("stop disabled reason = %v", owner.StopDisabledReason)
	}
	err = stopListener(context.Background(), address, owner, context.Background())
	if err == nil || !strings.Contains(err.Error(), "current daemon") {
		t.Fatalf("stop error = %v", err)
	}
	if again, err := net.Listen("tcp", address.String()); err == nil {
		again.Close()
		t.Fatal("the listener was stopped")
	}
}

func TestStoppingRejectsAStaleInspectedIdentity(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	address := netip.MustParseAddrPort(listener.Addr().String())
	processes, err := InspectListener(address)
	if err != nil {
		t.Fatal(err)
	}
	own := slices.IndexFunc(processes, func(process client.WebListenerProcess) bool { return process.Pid == uint32(os.Getpid()) })
	if own < 0 {
		t.Fatal("listener owner must be found")
	}
	owner := processes[own]
	// Rust: `saturating_sub(1)`.
	if owner.StartedAt > 0 {
		owner.StartedAt--
	}
	err = stopListener(context.Background(), address, owner, context.Background())
	if err == nil || !strings.Contains(err.Error(), "identity changed") {
		t.Fatalf("stop error = %v", err)
	}
}
