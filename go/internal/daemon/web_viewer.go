// Port of mj-daemon/src/web_viewer.rs.

// Listener recovery lives beside the daemon, independently of session control.

package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

type ViewerControl struct {
	access   *sessionruntime.WatchSender[client.WebViewerAccess]
	commands controller.Mutex[*sessionruntime.MpscSender[client.WebViewerRecovery]]
}

// Rust: `Default::default` for `ViewerControl`.
func DefaultViewerControl() *ViewerControl {
	return NewViewerControl()
}

// Rust: `ViewerControl::new`.
func NewViewerControl() *ViewerControl {
	access, receiver := sessionruntime.NewWatch[client.WebViewerAccess](client.WebViewerAccessStarting{})
	// Rust keeps only the sender; readers borrow the current value.
	receiver.Close()
	return &ViewerControl{access: access}
}

func (v *ViewerControl) Access() client.WebViewerAccess {
	return v.access.Borrow()
}

func (v *ViewerControl) Publish(access client.WebViewerAccess) {
	v.access.SendReplace(access)
}

func (v *ViewerControl) Recover(action client.WebViewerRecovery) error {
	// Serialize checking and queueing so two attached clients cannot start two recoveries.
	commands := v.commands.Lock()
	defer v.commands.Unlock()
	if _, failed := v.Access().(client.WebViewerAccessFailed); !failed {
		return errors.New("The viewer is already running or starting. Refresh its status before retrying.")
	}
	sender := *commands
	if sender == nil {
		return errors.New("Viewer recovery is unavailable")
	}
	previous := v.Access()
	if _, stop := action.(client.WebViewerRecoveryStopAndRetry); stop {
		if _, err := v.ConflictAddress(); err != nil {
			return err
		}
	}
	v.Publish(client.WebViewerAccessStarting{})
	if err := sender.TrySend(action); err != nil {
		v.Publish(previous)
		return fmt.Errorf("A viewer recovery is already in progress: %w", err)
	}
	return nil
}

// ConflictAddress is the address the viewer failed to take because another
// process holds it. Rust returns a `SocketAddr`; Go uses the `netip.AddrPort`
// the client types carry, so no caller parses it again.
func (v *ViewerControl) ConflictAddress() (netip.AddrPort, error) {
	if failed, ok := v.Access().(client.WebViewerAccessFailed); ok && failed.PortConflict {
		return failed.Address, nil
	}
	return netip.AddrPort{}, errors.New("The viewer no longer has a port conflict. Refresh its status.")
}

// Retain the controller and authentication while the listener waits for recovery.
func Serve(ctx context.Context, options server.ServerOptions, ready client.WebViewerAccess, control *ViewerControl, report func(client.WebViewerAccess)) error {
	commands, requests := sessionruntime.NewMpsc[client.WebViewerRecovery](1)
	control.commands.With(func(slot **sessionruntime.MpscSender[client.WebViewerRecovery]) { *slot = &commands })
	result := serveInner(ctx, options, ready, requests, report)
	control.commands.With(func(slot **sessionruntime.MpscSender[client.WebViewerRecovery]) { *slot = nil })
	// Dropping the receiver ends the channel after nothing can queue to it.
	requests.Close()
	return result
}

func serveInner(ctx context.Context, options server.ServerOptions, ready client.WebViewerAccess, requests *sessionruntime.MpscReceiver[client.WebViewerRecovery], report func(client.WebViewerAccess)) error {
	// The viewer stops when the daemon's shutdown token or the caller's
	// context ends: Rust has only the token, and Go callers pass the
	// supervising context as well.
	stopCtx, stop := context.WithCancel(ctx)
	defer stop()
	if options.Shutdown != nil {
		release := context.AfterFunc(options.Shutdown, stop)
		defer release()
	}
	address := options.Bind
	var recoveryFailure *string
	for {
		var failure client.WebViewerAccess
		if recoveryFailure != nil {
			failure = client.WebViewerAccessFailed{
				Address:      address,
				Message:      *recoveryFailure,
				PortConflict: true,
			}
			recoveryFailure = nil
		} else {
			report(client.WebViewerAccessStarting{})
			if stopCtx.Err() != nil {
				return nil
			}
			listener, err := listenViewer(stopCtx, address)
			if err == nil {
				bound, parseErr := netip.ParseAddrPort(listener.Addr().String())
				if parseErr != nil {
					_ = listener.Close()
					return fmt.Errorf("read reserved viewer port: %w", parseErr)
				}
				address = bound
				access, readyErr := readyAt(ready, address)
				if readyErr != nil {
					_ = listener.Close()
					return readyErr
				}
				report(access)
				result := server.RunServerOnListener(stopCtx, options, listener)
				if stopCtx.Err() != nil {
					return result
				}
				var message string
				if result == nil {
					message = "The web viewer stopped unexpectedly. Try starting it again."
				} else {
					slog.Warn("web viewer stopped", "error", result.Error(), "address", address.String())
					message = "The web viewer stopped: " + core.ErrorChain(result)[0]
				}
				failure = client.WebViewerAccessFailed{
					Address:      address,
					Message:      message,
					PortConflict: false,
				}
			} else {
				if stopCtx.Err() != nil {
					return nil
				}
				portConflict := addressInUse(err)
				var message string
				if portConflict {
					message = portConflictMessage(stopCtx, address)
				} else {
					message = fmt.Sprintf("Could not listen on %s: %s", address, core.IOErrorDisplay(err))
				}
				failure = client.WebViewerAccessFailed{
					Address:      address,
					Message:      message,
					PortConflict: portConflict,
				}
			}
		}
		report(failure)
		request, ok := requests.Recv(stopCtx)
		if !ok {
			if stopCtx.Err() != nil {
				return nil
			}
			return errors.New("viewer recovery channel closed")
		}
		report(client.WebViewerAccessStarting{})
		switch request := request.(type) {
		case client.WebViewerRecoveryRetry:
		case client.WebViewerRecoveryAnotherPort:
			address = netip.AddrPortFrom(address.Addr(), 0)
		case client.WebViewerRecoveryStopAndRetry:
			if err := stopListener(ctx, address, request.Process, stopCtx); err != nil {
				message := "Could not stop the server: " + err.Error()
				recoveryFailure = &message
			}
		}
	}
}

// listenViewer binds the viewer's address, giving up when shutdown wins.
//
// An IPv4 address binds an IPv4 socket, as Rust's `bind` does: Go's plain
// "tcp" turns the IPv4 wildcard into a dual-stack IPv6 one, which would also
// answer on addresses the configuration did not name.
func listenViewer(ctx context.Context, address netip.AddrPort) (net.Listener, error) {
	network := "tcp"
	if address.Addr().Is4() {
		network = "tcp4"
	}
	var config net.ListenConfig
	return config.Listen(ctx, network, address.String())
}

// addressInUse is `io::ErrorKind::AddrInUse`.
func addressInUse(err error) bool {
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return false
	}
	// Windows reports WSAEADDRINUSE, which is not syscall.EADDRINUSE there.
	const wsaEAddrInUse = syscall.Errno(10048)
	return errno == syscall.EADDRINUSE || (runtime.GOOS == "windows" && errno == wsaEAddrInUse)
}

// Explain a taken viewer port and give the exact `[phone] bind` line that
// moves this instance off it. The suggested port is one the OS reports free
// right now; writing it into the config keeps it stable across restarts.
func portConflictMessage(ctx context.Context, address netip.AddrPort) string {
	taken := fmt.Sprintf("Port %d is already in use, possibly by another Mjolnir instance.", address.Port())
	free, err := listenViewer(ctx, netip.AddrPortFrom(address.Addr(), 0))
	if err != nil {
		return taken
	}
	defer free.Close()
	local, err := netip.ParseAddrPort(free.Addr().String())
	if err != nil {
		return taken
	}
	return fmt.Sprintf("%s To use another port, add `bind = \"%s\"` under `[phone]` in %s.", taken, local, core.ConfigPath())
}

func readyAt(ready client.WebViewerAccess, address netip.AddrPort) (client.WebViewerAccess, error) {
	details, ok := ready.(client.WebViewerAccessReady)
	if !ok {
		return nil, errors.New("viewer startup is missing its access details")
	}
	viewerURL, err := readyAtWithPort(details.ViewerURL, address.Port())
	if err != nil {
		return nil, err
	}
	var qrLoginURL *string
	if details.QrLoginURL != nil {
		changed, err := readyAtWithPort(*details.QrLoginURL, address.Port())
		if err != nil {
			return nil, err
		}
		qrLoginURL = &changed
	}
	local := address
	if address.Addr().IsUnspecified() {
		if address.Addr().Is4() {
			local = netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), address.Port())
		} else {
			local = netip.AddrPortFrom(netip.IPv6Loopback(), address.Port())
		}
	}
	return client.WebViewerAccessReady{
		ViewerURL:         viewerURL,
		ViewerCode:        details.ViewerCode,
		QrLoginURL:        qrLoginURL,
		FallbackReason:    details.FallbackReason,
		CertificateSha256: details.CertificateSha256,
		LocalAddress:      &local,
	}, nil
}

// Nested in `ready_at` in Rust.
//
// It serializes the URL as the `url` crate does for the http and https URLs
// the viewer advertises: an empty path becomes "/" and the scheme's default
// port is not written.
func readyAtWithPort(value string, port uint16) (string, error) {
	parsed, err := url.Parse(value)
	if err != nil {
		return "", fmt.Errorf("parse viewer URL: %w", err)
	}
	if parsed.Host == "" || parsed.Opaque != "" || parsed.Scheme == "file" {
		return "", errors.New("viewer URL cannot have a port")
	}
	host := parsed.Hostname()
	if ip, err := netip.ParseAddr(host); err == nil && ip.Is6() {
		host = "[" + host + "]"
	}
	defaultPort := (parsed.Scheme == "http" && port == 80) ||
		(parsed.Scheme == "https" && port == 443) ||
		(parsed.Scheme == "ws" && port == 80) ||
		(parsed.Scheme == "wss" && port == 443) ||
		(parsed.Scheme == "ftp" && port == 21)
	if defaultPort {
		parsed.Host = host
	} else {
		parsed.Host = host + ":" + strconv.FormatUint(uint64(port), 10)
	}
	switch parsed.Scheme {
	case "http", "https", "ws", "wss", "ftp":
		if parsed.Path == "" {
			parsed.Path = "/"
		}
	}
	return parsed.String(), nil
}

func InspectListener(address netip.AddrPort) ([]client.WebListenerProcess, error) {
	return inspectListenerCancellable(address, new(atomic.Bool))
}

func inspectListenerCancellable(address netip.AddrPort, cancelled *atomic.Bool) ([]client.WebListenerProcess, error) {
	pids, err := listenerPids(address, cancelled)
	if err != nil {
		return nil, err
	}
	ownPid := uint32(os.Getpid())
	own, ownKnown := readListenerProcess(ownPid)
	processes := make([]client.WebListenerProcess, 0, len(pids))
	for _, pid := range pids {
		process, ok := readListenerProcess(pid)
		if !ok {
			continue
		}
		isMj := stemOf(process.executable) == "mj" &&
			len(process.cmd) > 1 && process.cmd[1] == "daemon-run"
		var reason string
		switch {
		case pid == ownPid:
			reason = "This is the current daemon; stopping it would disconnect this dashboard."
		case !ownKnown || !own.userKnown || !process.userKnown || process.user != own.user:
			reason = "This process belongs to another user or its owner cannot be verified."
		case !isMj:
			reason = "This is not an identified Mjolnir server. Stop it in its own application."
		case runtime.GOOS != "linux":
			reason = "Safe stopping is unavailable on this platform. Stop this server in its application or use another port."
		}
		listener := client.WebListenerProcess{
			Pid:        pid,
			Name:       process.name,
			Executable: process.executable,
			StartedAt:  process.startTime,
		}
		if reason != "" {
			listener.StopDisabledReason = &reason
		}
		processes = append(processes, listener)
	}
	return processes, nil
}

// stemOf is Rust's `Path::file_stem`: the final component without its last
// extension; a name that only starts with a dot keeps it.
func stemOf(path string) string {
	name := filepath.Base(path)
	if path == "" || name == "." || name == string(filepath.Separator) {
		return ""
	}
	if dot := strings.LastIndexByte(name, '.'); dot > 0 {
		return name[:dot]
	}
	return name
}

// listenerProcess is what the process table says about one listener owner:
// what `sysinfo` reports for it. userKnown is false when the owner cannot be
// read.
type listenerProcess struct {
	name       string
	executable string
	cmd        []string
	user       uint32
	userKnown  bool
	startTime  uint64
}

func stopListener(ctx context.Context, address netip.AddrPort, expected client.WebListenerProcess, cancel context.Context) error {
	stopped, stopStop := context.WithCancel(ctx)
	defer stopStop()
	release := context.AfterFunc(cancel, stopStop)
	defer release()
	task := core.SpawnBlocking(func() error {
		return stopListenerBlocking(address, expected, cancel)
	})
	select {
	case <-task.Done():
		if result, err := task.Join(context.Background()); err != nil {
			return fmt.Errorf("listener stop task failed: %w", err)
		} else if result != nil {
			return result
		}
	case <-stopped.Done():
		// Inspection is bounded; observe its result even when shutdown wins.
		result, err := task.Join(context.WithoutCancel(ctx))
		switch {
		case err != nil:
			slog.Warn("listener stop task failed during shutdown", "error", err)
		case result != nil:
			slog.Warn("listener stop failed during shutdown", "error", result)
		}
		return errors.New("Viewer shutdown interrupted recovery")
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		select {
		case <-stopped.Done():
			return errors.New("Viewer shutdown interrupted recovery")
		case <-time.After(100 * time.Millisecond):
		}
		listener, err := listenViewer(context.Background(), address)
		if err == nil {
			_ = listener.Close()
			return nil
		}
		if !addressInUse(err) {
			return fmt.Errorf("check listener after stopping the server: %w", err)
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("Port %d is still occupied after waiting 10 seconds. No force kill was sent. Use another port or inspect again.", address.Port())
		}
	}
}

// stopListenerBlocking is the blocking part of `stop_listener`: it checks
// that the process still is the one inspected and signals it.
func stopListenerBlocking(address netip.AddrPort, expected client.WebListenerProcess, cancel context.Context) error {
	// Acquire a stable process handle before re-inspecting, so PID reuse cannot redirect a signal.
	handle, err := openProcessHandle(expected.Pid)
	if err != nil {
		return err
	}
	if handle != nil {
		defer handle.Close()
	}
	processes, err := InspectListener(address)
	if err != nil {
		return err
	}
	var current *client.WebListenerProcess
	for index := range processes {
		if processes[index].Pid == expected.Pid {
			current = &processes[index]
			break
		}
	}
	if current == nil {
		return errors.New("That process no longer owns this listener. Inspect the port again.")
	}
	if !sameListenerProcess(*current, expected) {
		return errors.New("The listener's identity changed. Inspect the port again.")
	}
	if current.StopDisabledReason != nil {
		return errors.New(*current.StopDisabledReason)
	}
	if cancel.Err() != nil {
		return errors.New("Viewer shutdown cancelled the stop request")
	}
	return signalProcess(handle)
}

// sameListenerProcess is `WebListenerProcess`'s derived equality.
func sameListenerProcess(a, b client.WebListenerProcess) bool {
	if a.Pid != b.Pid || a.Name != b.Name || a.Executable != b.Executable || a.StartedAt != b.StartedAt {
		return false
	}
	if (a.StopDisabledReason == nil) != (b.StopDisabledReason == nil) {
		return false
	}
	return a.StopDisabledReason == nil || *a.StopDisabledReason == *b.StopDisabledReason
}
