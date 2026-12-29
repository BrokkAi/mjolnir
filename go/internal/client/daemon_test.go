// Port of the tests in mj-client/src/daemon.rs.

package client

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// daemonTestListener is a loopback listener standing in for the daemon.
func daemonTestListener(t *testing.T) (net.Listener, netip.AddrPort) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return listener, listener.Addr().(*net.TCPAddr).AddrPort()
}

// daemonTestServer runs serve as the fake daemon; the returned wait reports
// when it is done, failing the test on anything serve reported.
func daemonTestServer(t *testing.T, serve func() error) (wait func()) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- serve() }()
	return func() {
		t.Helper()
		if err := <-done; err != nil {
			t.Fatalf("fake daemon: %v", err)
		}
	}
}

func daemonTestMetadata(address netip.AddrPort, protocolVersion uint32, token string) DaemonMetadata {
	return DaemonMetadata{
		ProtocolVersion: protocolVersion,
		Pid:             uint32(os.Getpid()),
		Address:         address,
		Token:           token,
		StartedAt:       "test",
		BuildVersion:    "test-version",
		InstanceID:      "",
		Placement:       DaemonPlacement{Kind: DaemonPlacementKindHost},
	}
}

func daemonCancellationMetadata(address netip.AddrPort) DaemonMetadata {
	return daemonTestMetadata(address, ProtocolVersion, "cancelled-exchange")
}

func daemonTestConnect(t *testing.T, metadata DaemonMetadata) *DaemonClient {
	t.Helper()
	client, err := DaemonClientConnect(context.Background(), metadata)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	return client
}

func daemonTestRespond(stream net.Conn, request RequestEnvelope, result DaemonResult[DaemonReply]) error {
	return WriteFrame(stream, ResponseEnvelope{
		ProtocolVersion: request.ProtocolVersion,
		RequestID:       request.RequestID,
		Result:          result,
	})
}

// daemonTestExpectEOF reads one byte and requires the peer to have closed
// the connection.
func daemonTestExpectEOF(stream net.Conn) error {
	var one [1]byte
	if n, err := stream.Read(one[:]); n != 0 || !errors.Is(err, io.EOF) {
		return fmt.Errorf("expected the client to close the connection, read %d bytes: %v", n, err)
	}
	return nil
}

func TestContainerOwnerToleratesFutureFieldsWhileLegacyMetadataStaysStrict(t *testing.T) {
	directory := t.TempDir()
	owner := filepath.Join(directory, "daemon-container.json")
	err := os.WriteFile(owner, []byte(`{
		"runtime": "podman",
		"container_id": "full-id",
		"container_name": "mj-daemon",
		"address": "127.0.0.1:8787",
		"token": "fixture-token",
		"started_at": "2026-11-23T00:00:00Z",
		"future_field": {"extra": true}
	}`), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	record, err := readContainerOwnerAt(owner)
	if err != nil || record == nil {
		t.Fatalf("read owner: %v, %v", record, err)
	}
	if record.Schema != ContainerOwnerSchema {
		t.Fatalf("schema %d", record.Schema)
	}
	if record.ContainerID != "full-id" {
		t.Fatalf("container id %q", record.ContainerID)
	}
	otherAddress := netip.MustParseAddrPort("127.0.0.1:8788")
	if err := removeContainerOwnerAt(owner, otherAddress, record.Token); err != nil {
		t.Fatal(err)
	}
	if err := removeContainerOwnerAt(owner, record.Address, "replacement-token"); err != nil {
		t.Fatal(err)
	}
	kept, err := readContainerOwnerAt(owner)
	if err != nil || kept == nil || *kept != *record {
		t.Fatalf("a different daemon's removal changed the owner: %v, %v", kept, err)
	}
	if err := removeContainerOwnerAt(owner, record.Address, record.Token); err != nil {
		t.Fatal(err)
	}
	if gone, err := readContainerOwnerAt(owner); err != nil || gone != nil {
		t.Fatalf("owner after its removal: %v, %v", gone, err)
	}

	metadata := filepath.Join(directory, "daemon.json")
	fixture := map[string]any{
		"protocol_version": ProtocolVersion,
		"pid":              0,
		"address":          record.Address.String(),
		"token":            record.Token,
		"started_at":       record.StartedAt,
		"build_version":    "2.73.0",
	}
	write := func() {
		body, err := json.Marshal(fixture)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(metadata, body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write()
	read, err := readMetadataAt(metadata)
	if err != nil {
		t.Fatal(err)
	}
	if !record.Matches(&read) {
		t.Fatal("the owner does not match its daemon's metadata")
	}
	fixture["container_id"] = record.ContainerID
	write()
	if _, err := readMetadataAt(metadata); err == nil || !strings.Contains(err.Error(), "unknown field `container_id`") {
		t.Fatalf("legacy metadata accepted a container field: %v", err)
	}
}

func TestAPIEndpointReplacementIsPrivate(t *testing.T) {
	path := APIEndpointPathIn(filepath.Join(t.TempDir(), "data"))
	for _, token := range []string{"first", "replacement"} {
		metadata := APIEndpointMetadata{Address: netip.MustParseAddrPort("127.0.0.1:8787"), Token: token, ProtocolVersion: ProtocolVersion}
		check(t, WriteAPIEndpointTo(path, &metadata))
		check(t, core.CheckOwnerOnlyPath(filepath.Dir(path), 0o700))
		check(t, core.CheckOwnerOnlyPath(path, 0o600))
		got, err := ReadAPIEndpointFrom(path)
		check(t, err)
		if got == nil || got.Token != token {
			t.Fatalf("endpoint = %#v", got)
		}
	}
}

func TestAPIEndpointDiscoveryToleratesFutureFields(t *testing.T) {
	path := APIEndpointPathIn(t.TempDir())
	body := fmt.Sprintf(`{"address": "127.0.0.1:8787", "token": "fixture-token", "pid": 42,
		"instance_id": "current-start", "protocol_version": %d, "future_field": {"extra": true}}`, ProtocolVersion)
	if err := os.WriteFile(path, []byte(body), 0o666); err != nil {
		t.Fatal(err)
	}
	endpoint, err := ReadAPIEndpointFrom(path)
	if err != nil {
		t.Fatal(err)
	}
	if endpoint == nil {
		t.Fatal("no endpoint")
	}
	if endpoint.InstanceID != "current-start" {
		t.Fatalf("instance %q", endpoint.InstanceID)
	}
}

// Hard-won: 372572b0b7b6: stopped daemon endpoint removal broke status and session refresh
func TestAMissingEndpointFileReadsAsAStoppedDaemon(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon.json")
	_, err := readMetadataAt(path)
	stopped, ok := DaemonNotRunningOf(err)
	if !ok {
		t.Fatalf("stopped, not an I/O failure: %v", err)
	}
	if stopped.MetadataPath != path {
		t.Fatalf("metadata path %q, want %q", stopped.MetadataPath, path)
	}
	if got := err.Error(); got != "the Mjolnir daemon is not running" {
		t.Fatalf("error %q", got)
	}

	if err := os.WriteFile(path, []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = readMetadataAt(path)
	if _, ok := DaemonNotRunningOf(err); ok || err == nil {
		t.Fatalf("an unreadable endpoint is not a stopped daemon: %v", err)
	}
}

// Hard-won: #1566: a cancelled request left its reply for the next request on a reused daemon connection.
func TestCancelledRequestCannotReuseACompleteOrPartialResponse(t *testing.T) {
	// Cancel before the reply, within its length header, and within its body.
	for _, prefix := range []int{0, 2, 8} {
		listener, address := daemonTestListener(t)
		metadata := daemonCancellationMetadata(address)
		received := make(chan struct{})
		release := make(chan struct{})
		wait := daemonTestServer(t, func() error {
			stream, err := listener.Accept()
			if err != nil {
				return err
			}
			defer stream.Close()
			ping, err := ReadFrame[RequestEnvelope](stream)
			if err != nil {
				return err
			}
			if err := daemonTestRespond(stream, ping, DaemonOk[DaemonReply](DaemonReplyDone{})); err != nil {
				return err
			}
			request, err := ReadFrame[RequestEnvelope](stream)
			if err != nil {
				return err
			}
			if _, ok := request.Action.(DaemonActionIdentity); !ok {
				return fmt.Errorf("expected an identity request, got %T", request.Action)
			}
			body, err := json.Marshal(ResponseEnvelope{
				ProtocolVersion: request.ProtocolVersion,
				RequestID:       request.RequestID,
				Result:          DaemonOk[DaemonReply](DaemonReplyDone{}),
			})
			if err != nil {
				return err
			}
			frame := binary.BigEndian.AppendUint32(nil, uint32(len(body)))
			frame = append(frame, body...)
			if _, err := stream.Write(frame[:prefix]); err != nil {
				return err
			}
			close(received)
			<-release
			// Cancellation may already have closed the socket. Either result
			// is valid; the client must never consume this abandoned reply.
			_, _ = stream.Write(frame[prefix:])
			return nil
		})
		client := daemonTestConnect(t, metadata)
		if _, err := client.Request(context.Background(), DaemonActionPing{}); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		result := make(chan error, 1)
		go func() {
			_, err := client.RequestSingle(ctx, DaemonActionIdentity{})
			result <- err
		}()
		select {
		case err := <-result:
			t.Fatalf("reply was not released: %v", err)
		case <-received:
		}
		cancel()
		if err := <-result; err == nil {
			t.Fatalf("prefix %d: the cancelled request succeeded", prefix)
		}
		close(release)
		wait()
		_, err := client.Request(context.Background(), DaemonActionPing{})
		if err == nil || !strings.Contains(err.Error(), "connection lost to an interrupted request") {
			t.Fatalf("prefix %d: %v", prefix, err)
		}
		if !errors.As(err, new(DaemonTransportLost)) {
			t.Fatalf("prefix %d: not a lost transport: %v", prefix, err)
		}
	}
}

// Only a connection that dropped after the request was sent is marked as a
// lost transport; a daemon's answer, even an error, is not.
func TestOnlyAConnectionDroppedAfterTheRequestIsMarkedAsLost(t *testing.T) {
	listener, address := daemonTestListener(t)
	metadata := daemonTestMetadata(address, ProtocolVersion, "transport-lost-test")
	wait := daemonTestServer(t, func() error {
		stream, err := listener.Accept()
		if err != nil {
			return err
		}
		defer stream.Close()
		request, err := ReadFrame[RequestEnvelope](stream)
		if err != nil {
			return err
		}
		if err := daemonTestRespond(stream, request, DaemonErr[DaemonReply]("create failed: clone refused")); err != nil {
			return err
		}
		// The second request is read and then the connection is dropped.
		_, err = ReadFrame[RequestEnvelope](stream)
		return err
	})
	client := daemonTestConnect(t, metadata)
	refused := client.WaitCreateSession(context.Background(), "session-1")
	if !errors.As(refused, new(DaemonRefusal)) || errors.As(refused, new(DaemonTransportLost)) {
		t.Fatalf("refusal %v", refused)
	}
	dropped := client.WaitCreateSession(context.Background(), "session-1")
	if !errors.As(dropped, new(DaemonTransportLost)) || errors.As(dropped, new(DaemonRefusal)) {
		t.Fatalf("drop %v", dropped)
	}
	wait()
}

func TestRestartSessionRejectsAnOldDaemonBeforeSendingTheAction(t *testing.T) {
	listener, address := daemonTestListener(t)
	metadata := daemonTestMetadata(address, ProtocolVersion-1, "old-restart-daemon")
	wait := daemonTestServer(t, func() error {
		stream, err := listener.Accept()
		if err != nil {
			return err
		}
		defer stream.Close()
		return daemonTestExpectEOF(stream)
	})
	client := daemonTestConnect(t, metadata)

	err := client.RestartSession(context.Background(), "session-1")
	if err == nil {
		t.Fatal("an old daemon accepted Restart")
	}
	message := err.Error()
	for _, want := range []string{
		fmt.Sprintf("daemon protocol %d", ProtocolVersion-1),
		fmt.Sprintf("client protocol %d", ProtocolVersion),
		"restart the daemon",
	} {
		if !strings.Contains(message, want) {
			t.Fatalf("%q lacks %q", message, want)
		}
	}
	client.Close()
	wait()
}

// Hard-won: 25fee3db784d: protocol-mismatch advice omitted which installed mj the user ran
func TestUnsupportedProtocolMessageNamesBothBinariesAndVersions(t *testing.T) {
	daemonExecutable := "/home/dev/mj/target/release/mj"
	clientExecutable := "/home/dev/.cargo/bin/mj"
	message := unsupportedDaemonProtocolMessage(
		ProtocolVersion+5,
		DescribeDaemonAndClientBuilds(
			4242,
			BuildDescription{Executable: &daemonExecutable, Version: "2.14.0"},
			BuildDescription{Executable: &clientExecutable, Version: "2.9.0"},
		),
	)
	want := fmt.Sprintf("the daemon uses a newer protocol (%d) than this client (%d). "+
		"Daemon 4242 runs /home/dev/mj/target/release/mj (version 2.14.0), "+
		"while this client runs /home/dev/.cargo/bin/mj (version 2.9.0). "+
		"Put the daemon's directory first on PATH, or reinstall this client from that build.",
		ProtocolVersion+5, ProtocolVersion)
	if message != want {
		t.Fatalf("message\n%s\nwant\n%s", message, want)
	}
}

func TestUnsupportedProtocolMessageStillNamesTheClientWhenTheDaemonFileIsUnknown(t *testing.T) {
	clientExecutable := "/home/dev/.cargo/bin/mj"
	message := unsupportedDaemonProtocolMessage(
		ProtocolVersion+1,
		DescribeDaemonAndClientBuilds(
			4242,
			BuildDescription{Executable: nil, Version: "2.14.0"},
			BuildDescription{Executable: &clientExecutable, Version: "2.9.0"},
		),
	)
	if !strings.Contains(message, "Daemon 4242 runs an unknown file (version 2.14.0)") {
		t.Fatal(message)
	}
	if !strings.Contains(message, "this client runs /home/dev/.cargo/bin/mj (version 2.9.0)") {
		t.Fatal(message)
	}
}

// Whether a daemon answer left delivery unconfirmed is the answer's code,
// not its words: a reworded sentence with the code is unconfirmed, the old
// words without it are a refusal, and a reply to a client from before the
// code has no member that client's strict reader would reject.
func TestADaemonAnswerIsUnconfirmedByItsCodeNotItsWords(t *testing.T) {
	lost := fmt.Errorf("%w: %w", DeliveryUnconfirmed{}, errors.New("channel closed"))
	code := FailureCodeOf(lost)
	if code == nil || *code != DeliveryUnconfirmedCode || FailureCodeOf(errors.New("delivery unconfirmed: said in words")) != nil {
		t.Fatalf("the code of a lost delivery is %v, and words alone must give none", code)
	}
	coded, err := json.Marshal(ResponseEnvelope{ProtocolVersion: ProtocolVersion, RequestID: 1,
		Result: DaemonErr[DaemonReply]("the delivery could not be confirmed"), FailureCode: code})
	if err != nil {
		t.Fatal(err)
	}
	var read ResponseEnvelope
	if err := json.Unmarshal(coded, &read); err != nil {
		t.Fatal(err)
	}
	if read.FailureCode == nil || !(DaemonRefusal{Message: *read.Result.Err, Code: *read.FailureCode}).DeliveryUnconfirmed() {
		t.Errorf("a reworded answer with the code reads %s", coded)
	}
	if (DaemonRefusal{Message: "delivery unconfirmed: channel closed"}).DeliveryUnconfirmed() {
		t.Error("the words without the code must not make an answer unconfirmed")
	}
	plain, err := json.Marshal(ResponseEnvelope{ProtocolVersion: FailureCodeProtocol - 1, RequestID: 1,
		Result: DaemonErr[DaemonReply]("refused")})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(plain), "failure_code") {
		t.Errorf("a reply without a code carries the member: %s", plain)
	}
}

func TestWikiRowLegacyWireShape(t *testing.T) {
	type legacyWikiRow struct {
		ID           string  `json:"id"`
		Tool         string  `json:"tool"`
		Project      string  `json:"project"`
		Title        string  `json:"title"`
		Started      *string `json:"started"`
		Msgs         int64   `json:"msgs"`
		Preview      *string `json:"preview"`
		Archived     bool    `json:"archived"`
		NativeID     *string `json:"native_id"`
		Snippet      *string `json:"snippet"`
		HelSessionID *string `json:"hel_session_id"`
		Target       *string `json:"target"`
		Profile      *string `json:"profile"`
		Harness      *string `json:"harness"`
	}
	row := WikiRow{ID: "a"}
	wire, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	var old legacyWikiRow
	decoder := json.NewDecoder(strings.NewReader(string(wire)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&old); err != nil {
		t.Fatal(err)
	}
	ended := "2026-01-01"
	row.Ended = &ended
	wire, err = json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(wire), `"ended":"2026-01-01"`) {
		t.Fatalf("missing ended: %s", wire)
	}
}
