// Port of the inline test module `tests` of mj-daemon/src/web_viewer.rs.

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func viewerTestOptions(t *testing.T, address netip.AddrPort) server.ServerOptions {
	t.Helper()
	_, snapshots := async.NewWatch(server.ViewerSnapshot{})
	_, conversations := async.NewWatch(core.SnapshotMap[string, client.WebBrowserTranscript]{})
	actions, _ := async.NewMpsc[server.ControllerRequest](1)
	_, revisions := async.NewWatch(uint64(0))
	options, err := server.NewServerOptions(address, snapshots, conversations,
		server.ServerRequests{ActionTx: actions},
		server.BrowserSource{
			Revisions: revisions,
			Views: func(*wiretypes.RuntimeCursor) (server.BrowserViews, error) {
				return server.BrowserViews{}, errors.New("this fixture only exercises listener settings")
			},
		})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(options.ShutdownCancel)
	return options
}

func viewerTestReady(address netip.AddrPort) client.WebViewerAccess {
	return client.WebViewerAccessReady{
		ViewerURL:  "http://" + address.String(),
		ViewerCode: "123456",
	}
}

// waitViewerAccess waits for the published access to satisfy predicate.
func waitViewerAccess(t *testing.T, control *ViewerControl, predicate func(client.WebViewerAccess) bool) client.WebViewerAccess {
	t.Helper()
	updates := control.access.Subscribe()
	defer updates.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for {
		access := updates.BorrowAndUpdate()
		if predicate(access) {
			return access
		}
		if err := updates.Changed(ctx); err != nil {
			t.Fatal("viewer state did not arrive")
		}
	}
}

func viewerHTTPResponse(t *testing.T, address netip.AddrPort) string {
	t.Helper()
	connection, err := net.DialTimeout("tcp", address.String(), 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	if err := connection.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := connection.Write([]byte("GET / HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	response, err := io.ReadAll(connection)
	if err != nil {
		t.Fatalf("viewer did not serve HTTP: %v", err)
	}
	return string(response)
}

// spawnViewer runs Serve on its own goroutine and returns what it ended with.
func spawnViewer(options server.ServerOptions, control *ViewerControl) <-chan error {
	ended := make(chan error, 1)
	go func() {
		ready := viewerTestReady(options.Bind)
		ended <- Serve(context.Background(), options, ready, control, control.Publish)
	}()
	return ended
}

func awaitViewerEnd(t *testing.T, ended <-chan error, within time.Duration) {
	t.Helper()
	select {
	case err := <-ended:
		if err != nil {
			t.Fatalf("the viewer ended with %v", err)
		}
	case <-time.After(within):
		t.Fatalf("the viewer did not end within %v", within)
	}
}

func isFailedAccess(access client.WebViewerAccess) bool {
	_, failed := access.(client.WebViewerAccessFailed)
	return failed
}

func isReadyAccess(access client.WebViewerAccess) bool {
	_, ready := access.(client.WebViewerAccessReady)
	return ready
}

// The phone server runs its control loop beside this listener. The loop
// takes long turns — it builds snapshots, waits on the daemon's locks,
// and follows every session — and while it does, a cheap read must still
// be answered. `run_server` therefore puts the listener on its own task
// through `ViewerServer` instead of polling it in the loop's `select!`,
// which is what left `GET /api/v1/sessions` unanswered past the client's
// ten-second timeout during a remote provisioning run (issue 1061).
// Hard-won: #1061: a sessions API request timed out during remote provisioning.
func TestTheAPIAnswersWhileTheControlLoopTakesALongTurn(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := netip.MustParseAddrPort(listener.Addr().String())
	options := viewerTestOptions(t, address)
	options.SetAPIToken("test-api-token")
	cancel := options.ShutdownCancel
	viewer := viewerServerSpawn(func(ctx context.Context) error {
		return server.RunServerOnListener(ctx, options, listener)
	})

	busy := make(chan struct{})
	// A turn that occupies its task for far longer than the client waits.
	control := make(chan struct{})
	go func() {
		close(busy)
		time.Sleep(3 * time.Second)
		close(control)
	}()
	response := make(chan string, 1)
	go func() {
		<-busy
		response <- viewerAPIResponse(t, address, time.Second)
	}()

	// The same composition `run_server` uses: whatever the control loop is
	// doing, the server keeps its own schedule.
	stopped := make(chan error, 1)
	go func() { stopped <- viewer.stopped(context.Background()) }()
	select {
	case err := <-stopped:
		t.Fatalf("the viewer stopped early: %v", err)
	case <-control:
	}
	got := <-response
	if !strings.HasPrefix(got, "HTTP/1.1 200") {
		t.Fatalf("the sessions list must answer during a long control-loop turn: %s", got)
	}
	if !strings.Contains(got, "\"sessions\"") {
		t.Fatal(got)
	}
	cancel()
}

// viewerAPIResponse reads one API route over a fresh connection, the way a
// CLI client and `probe_api` do. A stalled listener shows up here as a
// timeout, because a new connection has to be accepted before anything can
// answer.
func viewerAPIResponse(t *testing.T, address netip.AddrPort, deadline time.Duration) string {
	t.Helper()
	connection, err := net.DialTimeout("tcp", address.String(), deadline)
	if err != nil {
		t.Errorf("the API did not answer while the control loop was busy: %v", err)
		return ""
	}
	defer connection.Close()
	_ = connection.SetDeadline(time.Now().Add(deadline))
	request := "GET /api/v1/sessions HTTP/1.1\r\nHost: localhost\r\nAuthorization: Bearer test-api-token\r\nConnection: close\r\n\r\n"
	if _, err := connection.Write([]byte(request)); err != nil {
		t.Errorf("the API did not answer while the control loop was busy: %v", err)
		return ""
	}
	response, err := io.ReadAll(connection)
	if err != nil {
		t.Errorf("the API did not answer while the control loop was busy: %v", err)
	}
	return string(response)
}

// Hard-won: #1440: an advertised Tailscale hostname could be unreachable from its own host.
func TestOccupiedPortCanRecoverOnAnotherReservedPortAndServeHTTP(t *testing.T) {
	occupied, err := net.Listen("tcp4", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	address := netip.MustParseAddrPort(occupied.Addr().String())
	options := viewerTestOptions(t, address)
	cancel := options.ShutdownCancel
	control := NewViewerControl()
	task := spawnViewer(options, control)
	failure := waitViewerAccess(t, control, isFailedAccess)
	failed, ok := failure.(client.WebViewerAccessFailed)
	if !ok || !failed.PortConflict || failed.Address != address {
		t.Fatalf("failure = %v", failure)
	}
	if !strings.Contains(failed.Message, "under `[phone]`") || !strings.Contains(failed.Message, "bind = \"0.0.0.0:") {
		t.Fatalf("a port conflict must name the config line that resolves it: %s", failed.Message)
	}
	if err := control.Recover(client.WebViewerRecoveryAnotherPort{}); err != nil {
		t.Fatal(err)
	}
	if err := control.Recover(client.WebViewerRecoveryAnotherPort{}); err == nil {
		t.Fatal("concurrent recovery must be rejected")
	}
	access := waitViewerAccess(t, control, isReadyAccess)
	ready := access.(client.WebViewerAccessReady)
	if ready.LocalAddress == nil {
		t.Fatal("the ready access has no local address")
	}
	parsed, err := url.Parse(ready.ViewerURL)
	if err != nil {
		t.Fatal(err)
	}
	port := parsed.Port()
	actual := netip.MustParseAddrPort(net.JoinHostPort(address.Addr().String(), port))
	if want := netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), actual.Port()); *ready.LocalAddress != want {
		t.Fatalf("local address = %v, want %v", *ready.LocalAddress, want)
	}
	if actual.Port() == address.Port() || actual.Port() == 0 {
		t.Fatalf("recovery did not move off port %d: %d", address.Port(), actual.Port())
	}
	if response := viewerHTTPResponse(t, *ready.LocalAddress); !strings.HasPrefix(response, "HTTP/1.1 200") {
		t.Fatalf("response = %s", response)
	}
	// Probe with an IPv4 socket, as the viewer binds one: plain "tcp" turns
	// 0.0.0.0 into a dual-stack IPv6 socket, which macOS lets share a port
	// with an IPv4 listener, so it would bind there even while `occupied`
	// still holds the port.
	if again, err := listenViewer(context.Background(), address); err == nil {
		again.Close()
		t.Fatal("recovery must leave the existing listener alone")
	}
	if err := control.Recover(client.WebViewerRecoveryRetry{}); err == nil {
		t.Fatal("a healthy viewer must not be restarted")
	}
	cancel()
	awaitViewerEnd(t, task, 3*time.Second)
}

func TestRetryUsesTheOriginalPortAfterItsOwnerReleasesIt(t *testing.T) {
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := netip.MustParseAddrPort(occupied.Addr().String())
	options := viewerTestOptions(t, address)
	cancel := options.ShutdownCancel
	control := NewViewerControl()
	task := spawnViewer(options, control)
	waitViewerAccess(t, control, isFailedAccess)
	occupied.Close()
	if err := control.Recover(client.WebViewerRecoveryRetry{}); err != nil {
		t.Fatal(err)
	}
	access := waitViewerAccess(t, control, func(access client.WebViewerAccess) bool {
		return isReadyAccess(access) || isFailedAccess(access)
	})
	ready, ok := access.(client.WebViewerAccessReady)
	if !ok || ready.ViewerURL != fmt.Sprintf("http://%s/", address) {
		t.Fatalf("retry did not restore the original listener: %v", access)
	}
	if response := viewerHTTPResponse(t, address); !strings.HasPrefix(response, "HTTP/1.1 200") {
		t.Fatalf("response = %s", response)
	}
	cancel()
	awaitViewerEnd(t, task, 3*time.Second)
}

func TestShutdownDoesNotWaitForAPortConflictToBeResolved(t *testing.T) {
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	options := viewerTestOptions(t, netip.MustParseAddrPort(occupied.Addr().String()))
	cancel := options.ShutdownCancel
	control := NewViewerControl()
	task := spawnViewer(options, control)
	waitViewerAccess(t, control, isFailedAccess)
	cancel()
	awaitViewerEnd(t, task, 500*time.Millisecond)
	if err := control.Recover(client.WebViewerRecoveryRetry{}); err == nil {
		t.Fatal("a stopped viewer accepted a recovery")
	}
}

func TestChangingPortsPreservesHTTPSHostnameAndLoginCredentials(t *testing.T) {
	loginURL := "https://host.tailnet.ts.net:37650/auth/login?token=secret"
	pinned := "pinned"
	ready := client.WebViewerAccessReady{
		ViewerURL:         "https://host.tailnet.ts.net:37650/",
		ViewerCode:        "123456",
		QrLoginURL:        &loginURL,
		CertificateSha256: &pinned,
	}
	changed, err := readyAt(ready, netip.MustParseAddrPort("0.0.0.0:49152"))
	if err != nil {
		t.Fatal(err)
	}
	got, ok := changed.(client.WebViewerAccessReady)
	if !ok || got.CertificateSha256 == nil || *got.CertificateSha256 != "pinned" ||
		got.ViewerURL != "https://host.tailnet.ts.net:49152/" || got.ViewerCode != "123456" ||
		got.QrLoginURL == nil || *got.QrLoginURL != "https://host.tailnet.ts.net:49152/auth/login?token=secret" ||
		got.LocalAddress == nil || *got.LocalAddress != netip.MustParseAddrPort("127.0.0.1:49152") {
		t.Fatalf("changed = %#v", changed)
	}
	wire, err := json.Marshal(changed)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]map[string]any
	if err := json.Unmarshal(wire, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded["Ready"]["local_address"] != "127.0.0.1:49152" {
		t.Fatalf("wire = %s", wire)
	}
	delete(decoded["Ready"], "local_address")
	older, err := json.Marshal(decoded)
	if err != nil {
		t.Fatal(err)
	}
	reread, err := client.UnmarshalWebViewerAccessJSON(older)
	if err != nil {
		t.Fatal(err)
	}
	if ready, ok := reread.(client.WebViewerAccessReady); !ok || ready.LocalAddress != nil {
		t.Fatalf("an older wire form decoded as %#v", reread)
	}
	ipv6, err := readyAt(viewerTestReady(netip.MustParseAddrPort("[::]:0")), netip.MustParseAddrPort("[::]:49152"))
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := ipv6.(client.WebViewerAccessReady); !ok || got.ViewerURL != "http://[::]:49152/" ||
		got.LocalAddress == nil || *got.LocalAddress != netip.MustParseAddrPort("[::1]:49152") {
		t.Fatalf("ipv6 = %#v", ipv6)
	}
}
