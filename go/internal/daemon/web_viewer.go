// Port of mj-daemon/src/web_viewer.rs.

// Listener recovery lives beside the daemon, independently of session control.

package daemon

import (
	"context"
	"os"
	"sync/atomic"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

type ViewerControl struct {
	access   *sessionruntime.WatchSender[client.WebViewerAccess]
	commands controller.Mutex[*sessionruntime.MpscSender[client.WebViewerRecovery]]
}

// Rust: `Default::default` for `ViewerControl`.
func DefaultViewerControl() *ViewerControl {
	panic("unported: mj-daemon/src/web_viewer.rs ViewerControl::default")
}

// Rust: `ViewerControl::new`.
func NewViewerControl() *ViewerControl {
	panic("unported: mj-daemon/src/web_viewer.rs ViewerControl::new")
}

func (v *ViewerControl) Access() client.WebViewerAccess {
	panic("unported: mj-daemon/src/web_viewer.rs ViewerControl::access")
}

func (v *ViewerControl) Publish(access client.WebViewerAccess) {
	panic("unported: mj-daemon/src/web_viewer.rs ViewerControl::publish")
}

func (v *ViewerControl) Recover(action client.WebViewerRecovery) error {
	panic("unported: mj-daemon/src/web_viewer.rs ViewerControl::recover")
}

func (v *ViewerControl) ConflictAddress() (string, error) {
	panic("unported: mj-daemon/src/web_viewer.rs ViewerControl::conflict_address")
}

// Retain the controller and authentication while the listener waits for recovery.
func Serve(ctx context.Context, options server.ServerOptions, ready client.WebViewerAccess, control *ViewerControl, report func(client.WebViewerAccess)) error {
	panic("unported: mj-daemon/src/web_viewer.rs serve")
}

func serveInner(ctx context.Context, options server.ServerOptions, ready client.WebViewerAccess, requests *sessionruntime.MpscReceiver[client.WebViewerRecovery], report func(client.WebViewerAccess)) error {
	panic("unported: mj-daemon/src/web_viewer.rs serve_inner")
}

// Explain a taken viewer port and give the exact `[phone] bind` line that
// moves this instance off it. The suggested port is one the OS reports free
// right now; writing it into the config keeps it stable across restarts.
func portConflictMessage(ctx context.Context, address string) string {
	panic("unported: mj-daemon/src/web_viewer.rs port_conflict_message")
}

func readyAt(ready client.WebViewerAccess, address string) (client.WebViewerAccess, error) {
	panic("unported: mj-daemon/src/web_viewer.rs ready_at")
}

// Nested in `ready_at` in Rust.
func readyAtWithPort(value string, port uint16) (string, error) {
	panic("unported: mj-daemon/src/web_viewer.rs ready_at::with_port")
}

func InspectListener(address string) ([]client.WebListenerProcess, error) {
	panic("unported: mj-daemon/src/web_viewer.rs inspect_listener")
}

func inspectListenerCancellable(address string, cancelled *atomic.Bool) ([]client.WebListenerProcess, error) {
	panic("unported: mj-daemon/src/web_viewer.rs inspect_listener_cancellable")
}

func stopListener(ctx context.Context, address string, expected client.WebListenerProcess, cancel context.Context) error {
	panic("unported: mj-daemon/src/web_viewer.rs stop_listener")
}

// Rust: #[cfg(target_os = "linux")]
func signalProcess(handle *os.File) error {
	panic("unported: mj-daemon/src/web_viewer.rs signal_process")
}

// Rust: #[cfg(target_os = "linux")]
func openProcessHandle(pid uint32) (*os.File, error) {
	panic("unported: mj-daemon/src/web_viewer.rs open_process_handle")
}

// Rust: #[cfg(target_os = "linux")]
func listenerPids(address string, cancelled *atomic.Bool) ([]uint32, error) {
	panic("unported: mj-daemon/src/web_viewer.rs listener_pids")
}

// Rust: #[cfg(target_os = "linux")]
func processOwnsListener(process string, inodes map[string]struct{}) (bool, error) {
	panic("unported: mj-daemon/src/web_viewer.rs process_owns_listener")
}

// Rust: #[cfg(target_os = "linux")]
func vanishedOrInaccessible(errorArg error) bool {
	panic("unported: mj-daemon/src/web_viewer.rs vanished_or_inaccessible")
}

// Rust: #[cfg(target_os = "linux")]
func procAddress(value string, ipv6 bool) (string, error) {
	panic("unported: mj-daemon/src/web_viewer.rs proc_address")
}

// Rust: #[cfg(target_os = "linux")]
func addressesOverlap(a string, b string) bool {
	panic("unported: mj-daemon/src/web_viewer.rs addresses_overlap")
}

// Rust also defines `listener_pids` under #[cfg(not(target_os = "linux"))]; one Go declaration covers both.
