// Port of the tests in mj-client/src/daemon/ssh.rs.

package client

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
	"weak"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestSSHPortSelectionRetriesCollisionAndReservesDistinctPorts(t *testing.T) {
	attempts := 0
	control, api, err := distinctPorts(context.Background(), true, func(needAPI bool) (uint16, *uint16, error) {
		if !needAPI {
			t.Fatal("the HTTP port was not asked for")
		}
		attempts++
		if attempts == 1 {
			colliding := uint16(12345)
			return 12345, &colliding, nil
		}
		return selectPorts(needAPI)
	})
	if err != nil {
		t.Fatal(err)
	}
	if attempts != 2 {
		t.Fatalf("%d attempts", attempts)
	}
	if api == nil || *api == control {
		t.Fatalf("control %d, api %v", control, api)
	}
	_, none, err := selectPorts(false)
	if err != nil {
		t.Fatal(err)
	}
	if none != nil {
		t.Fatalf("an HTTP port %d was selected when none was needed", *none)
	}
}

func TestHTTPProofNeverSendsBearerAndRejectsAnImposter(t *testing.T) {
	const token = "proof-test-secret"
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	address := netip.MustParseAddrPort(listener.Addr().String())

	type answer struct {
		status   string
		validMac bool
	}
	answers := []answer{{"401 Unauthorized", false}, {"200 OK", false}, {"200 OK", true}}
	served := make(chan error, 1)
	go func() {
		served <- func() error {
			for _, answer := range answers {
				stream, err := listener.Accept()
				if err != nil {
					return err
				}
				reader := bufio.NewReader(stream)
				line, err := reader.ReadString('\n')
				if err != nil {
					stream.Close()
					return err
				}
				rest, found := strings.CutPrefix(line, "GET /api/v1/prove?nonce=")
				if !found {
					stream.Close()
					return fmt.Errorf("request line %q", line)
				}
				nonce := strings.Fields(rest)[0]
				if !IsValidProofNonce(nonce) {
					stream.Close()
					return fmt.Errorf("invalid nonce %q", nonce)
				}
				for {
					line, err := reader.ReadString('\n')
					if err != nil {
						stream.Close()
						return err
					}
					if line == "\r\n" {
						break
					}
					if strings.HasPrefix(strings.ToLower(line), "authorization:") || strings.Contains(line, token) {
						stream.Close()
						return fmt.Errorf("the proof request carried a credential: %q", line)
					}
				}
				key := "wrong secret"
				if answer.validMac {
					key = token
				}
				body, err := json.Marshal(map[string]string{"mac": HTTPAPIProofHex(key, nonce)})
				if err != nil {
					stream.Close()
					return err
				}
				response := fmt.Sprintf("HTTP/1.1 %s\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s",
					answer.status, len(body), body)
				_, err = io.WriteString(stream, response)
				stream.Close()
				if err != nil {
					return err
				}
			}
			return nil
		}()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, expected := range []bool{false, false, true} {
		proven, err := proveHTTPListener(ctx, address, token)
		if err != nil {
			t.Fatal(err)
		}
		if proven != expected {
			t.Fatalf("raw proof %t, want %t", proven, expected)
		}
	}
	select {
	case err := <-served:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("the server did not finish")
	}
}

func TestRemoteEndpointJSONWorksWithOldAndNewDiscoveryClients(t *testing.T) {
	old := map[string]any{
		"protocol_version": 1,
		"build_version":    "2.0.0",
		"control_address":  "127.0.0.1:8787",
		"token":            "control",
		"instance_id":      "started",
	}
	encoded, err := json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	var endpoint DaemonEndpoint
	if err := json.Unmarshal(encoded, &endpoint); err != nil {
		t.Fatal(err)
	}
	if endpoint.APIAddress != nil || endpoint.APIToken != nil {
		t.Fatalf("an old endpoint decoded with an HTTP API: %v %v", endpoint.APIAddress, endpoint.APIToken)
	}
	old["api_address"] = "[::1]:8788"
	old["api_token"] = "api"
	if encoded, err = json.Marshal(old); err != nil {
		t.Fatal(err)
	}
	endpoint = DaemonEndpoint{}
	if err := json.Unmarshal(encoded, &endpoint); err != nil {
		t.Fatal(err)
	}
	encoded, err = json.Marshal(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	var roundTrip map[string]any
	if err := json.Unmarshal(encoded, &roundTrip); err != nil {
		t.Fatal(err)
	}
	if roundTrip["api_address"] != "[::1]:8788" {
		t.Fatalf("api_address %v", roundTrip["api_address"])
	}
	if roundTrip["api_token"] != "api" {
		t.Fatalf("api_token %v", roundTrip["api_token"])
	}
}

func TestDetectsLogOptionsWithoutMatchingOptionValues(t *testing.T) {
	for _, row := range []struct {
		args     []string
		expected bool
	}{
		{[]string{"-E", "user.log"}, true},
		{[]string{"-Euser.log"}, true},
		{[]string{"-p", "2222", "-vE", "user.log"}, true},
		{[]string{"-o", "-Evalue", "-E", "user.log"}, true},
		{[]string{"-o", "-Evalue", "-i", "-Eidentity"}, false},
		{[]string{"-vo-Evalue", "-p22"}, false},
		{[]string{"-p", "2222", "--", "-E"}, false},
		{[]string{"host", "-E"}, false},
		{[]string{}, false},
	} {
		if got := hasLogOption(row.args); got != row.expected {
			t.Fatalf("%q: %v, want %v", row.args, got, row.expected)
		}
	}
}

func TestMergesClientLogWithRemoteStderr(t *testing.T) {
	for _, row := range []struct{ stderr, log, expected string }{
		{"", " \r\n", ""},
		{"", "connection refused\r\n", "connection refused"},
		{"remote error\n", "", "remote error"},
		{" remote error\r\n", " connection refused\r\n", "remote error\nconnection refused"},
	} {
		if got := mergeDiagnostics(row.stderr, row.log); got != row.expected {
			t.Fatalf("%q + %q = %q, want %q", row.stderr, row.log, got, row.expected)
		}
	}
}

// Hard-won: 5159ed294: a forwarding diagnostic printed before bind() released the token to another listener
func TestCompetingListenerNeverReceivesControlToken(t *testing.T) {
	listener, address := daemonTestListener(t)
	const token = "private-control-token-that-must-never-cross-the-wire"
	wait := daemonTestServer(t, func() error {
		stream, err := listener.Accept()
		if err != nil {
			return err
		}
		defer stream.Close()
		var length [4]byte
		if _, err := io.ReadFull(stream, length[:]); err != nil {
			return err
		}
		body := make([]byte, binary.BigEndian.Uint32(length[:]))
		if _, err := io.ReadFull(stream, body); err != nil {
			return err
		}
		if strings.Contains(string(body), token) {
			return errors.New("the control token crossed the wire")
		}
		var request RequestEnvelope
		if err := json.Unmarshal(body, &request); err != nil {
			return err
		}
		if request.Token != "" {
			return errors.New("the proof request carries a token")
		}
		if _, ok := request.Action.(DaemonActionProveIdentity); !ok {
			return errors.New("the first request is not a proof request")
		}
		if _, err := stream.Write([]byte{0, 0, 0, 1, '!'}); err != nil {
			return err
		}
		remainder, err := io.ReadAll(stream)
		if err != nil {
			return err
		}
		if len(remainder) != 0 {
			return errors.New("the client kept talking to an unproven listener")
		}
		return nil
	})
	// Every SSH-placement connection goes through connect_proven, so a proof
	// made earlier on another connection never vouches for this one.
	metadata := DaemonMetadata{
		ProtocolVersion: ProtocolVersion,
		Pid:             0,
		Address:         address,
		Token:           token,
		Placement:       DaemonPlacement{Kind: DaemonPlacementKindHost},
	}
	client, err := daemonClientConnectProven(context.Background(), metadata)
	if err == nil {
		client.Close()
		t.Fatal("an unproven listener was accepted")
	}
	wait()
}

// Run against a disposable sshd with a real, matching mj, never a live
// instance. The driver supplies isolated remote config/data directories.
// (Rust marks it #[ignore]; here it runs only when the fixture is named.)
func TestRealSshEndpointDiscovery(t *testing.T) {
	path := os.Getenv("MJ_SSH_DISCOVERY_PLACEMENT")
	if path == "" {
		t.Skip("requires MJ_SSH_DISCOVERY_PLACEMENT pointing at a disposable sshd fixture")
	}
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	placement, err := core.DaemonConfigLoadPlacement(path)
	must(err)
	overridePath := os.Getenv("MJ_SSH_ENDPOINT_OVERRIDE")
	if overridePath == "" {
		t.Fatal("MJ_SSH_ENDPOINT_OVERRIDE is not set")
	}
	must(os.WriteFile(overridePath, []byte(`{"build_version":"0.0.1"}`), 0o644))
	instance := "ssh-discovery-e2e"
	started, err := Open(ctx, placement, &instance, DiscoveryIntentStart, nil)
	must(err)
	provenClient, err := daemonClientConnectProven(ctx, started.Metadata())
	must(err)
	_, err = provenClient.Identity(ctx)
	must(err)
	must(started.Terminate(ctx))
	for _, mismatch := range []struct {
		protocol uint32
		expected string
	}{
		{ProtocolVersion - 1, "update mj on 127.0.0.1 through its own installation"},
		{ProtocolVersion + 1, "update this client"},
	} {
		must(os.WriteFile(overridePath, fmt.Appendf(nil, `{"protocol_version":%d,"build_version":"0.0.1"}`, mismatch.protocol), 0o644))
		_, err := Open(ctx, placement, &instance, DiscoveryIntentExisting, nil)
		if err == nil {
			t.Fatal("mismatched protocol accepted")
		}
		message := err.Error()
		if !strings.Contains(message, mismatch.expected) {
			t.Fatal(message)
		}
		if !strings.Contains(message, "0.0.1") || !strings.Contains(message, strconv.FormatUint(uint64(mismatch.protocol), 10)) ||
			!strings.Contains(message, strconv.FormatUint(uint64(ProtocolVersion), 10)) {
			t.Fatal(message)
		}
	}
	must(os.Remove(overridePath))
	connectorPlacement := placement
	connectorPlacement.Instance = &instance
	connector := daemonConnectorForPlacement(connectorPlacement)
	connected, err := connector.ConnectOrStart(ctx, func(context.Context) (*DaemonClient, error) {
		t.Fatal("SSH must not run local startup")
		return nil, nil
	})
	must(err)
	firstIdentity, err := connected.Identity(ctx)
	must(err)
	oldLease := weak.Make(connected.sshLease)
	oldAddress := connected.metadata.Address
	secondClient, err := connector.ConnectExisting(ctx)
	must(err)
	secondIdentity, err := secondClient.Identity(ctx)
	must(err)
	if secondIdentity.InstanceID != firstIdentity.InstanceID {
		t.Fatalf("second client reached %s, first %s", secondIdentity.InstanceID, firstIdentity.InstanceID)
	}
	argv := []string{placement.RemoteCommandOrDefault(), "--instance", instance, "daemon", "restart"}
	restartArgs := append([]string{"-o", "BatchMode=yes"}, placement.SSHArgs...)
	restartArgs = append(restartArgs, *placement.Host, core.DaemonLoginCommand(argv))
	restarted, err := core.Capture(ctx, exec.Command("ssh", restartArgs...))
	must(err)
	if !restarted.Status.Success() {
		t.Fatal(string(restarted.Stderr))
	}
	type connection struct {
		client *DaemonClient
		err    error
	}
	connections := make(chan connection, 2)
	for range 2 {
		go func() {
			client, err := connector.ConnectExisting(ctx)
			connections <- connection{client: client, err: err}
		}()
	}
	left, right := <-connections, <-connections
	must(left.err)
	must(right.err)
	newIdentity, err := left.client.Identity(ctx)
	must(err)
	if newIdentity.InstanceID == firstIdentity.InstanceID {
		t.Fatal("the restarted daemon kept its identity")
	}
	rightIdentity, err := right.client.Identity(ctx)
	must(err)
	if rightIdentity.InstanceID != newIdentity.InstanceID {
		t.Fatalf("concurrent refreshes reached %s and %s", rightIdentity.InstanceID, newIdentity.InstanceID)
	}
	// Hard-won: #1514: refreshing one client killed another client's tunnel.
	if oldLease.Value() == nil {
		t.Fatal("the old lease is gone while clients still hold it")
	}
	oldConnection, err := net.Dial("tcp", oldAddress.String())
	must(err)
	_ = oldConnection.Close()
	connected.Close()
	secondClient.Close()
	connected, secondClient = nil, nil
	runtime.GC()
	if oldLease.Value() != nil {
		t.Fatal("the old lease outlived every client holding it")
	}
	connector = nil
	endpoint, err := Discover(ctx, placement, &instance, DiscoveryIntentStart)
	must(err)
	if !endpoint.ControlAddress.Addr().IsLoopback() {
		t.Fatalf("control address %s", endpoint.ControlAddress)
	}
	existing, err := Discover(ctx, placement, &instance, DiscoveryIntentExisting)
	must(err)
	if existing.Token != endpoint.Token || existing.InstanceID != endpoint.InstanceID {
		t.Fatal("existing discovery found another daemon")
	}
	lease, err := Open(ctx, placement, &instance, DiscoveryIntentExisting, nil)
	must(err)
	if lease.endpoint.InstanceID != endpoint.InstanceID {
		t.Fatal("the tunnel reaches another daemon")
	}
	url, token, ok := lease.APIEndpoint()
	if !ok {
		t.Fatal("the remote publishes its HTTP API")
	}
	if lease.localAPIAddr.Port() == lease.LocalAddr.Port() {
		t.Fatal("the control and HTTP forwards share a local port")
	}
	http, err := NewHttpDaemonClient(url, token)
	must(err)
	_, err = HttpGetJSON[any](ctx, http, "/api/v1/options")
	must(err)
	must(lease.Terminate(ctx))
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	must(err)
	defer occupied.Close()
	occupiedPort := uint16(occupied.Addr().(*net.TCPAddr).Port)
	first := true
	second, err := openWithPorts(ctx, placement, &instance, DiscoveryIntentExisting, func(needAPI bool) (uint16, *uint16, error) {
		control, api, err := selectPorts(needAPI)
		if err != nil {
			return 0, nil, err
		}
		if first {
			first = false
			return occupiedPort, api, nil
		}
		return control, api, nil
	})
	must(err)
	if first {
		t.Fatal("the occupied port was never tried")
	}
	if second.LocalAddr.Port() == occupiedPort {
		t.Fatal("the tunnel took the occupied port")
	}
	if second.endpoint.InstanceID != endpoint.InstanceID {
		t.Fatal("the tunnel reaches another daemon")
	}
	must(second.Terminate(ctx))
	missing := placement
	missingCommand := "/missing/mj-discovery-test"
	missing.RemoteCommand = &missingCommand
	_, err = Discover(ctx, missing, &instance, DiscoveryIntentExisting)
	if err == nil {
		t.Fatal("a missing remote command was discovered")
	}
	message := err.Error()
	if !strings.Contains(message, "[daemon] remote_command") || !strings.Contains(message, "installation channel") {
		t.Fatal(message)
	}
}
