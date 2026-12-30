// Port of the tests in mj-client/src/http.rs.

package client

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

const (
	httpTestHandoff     = `{"error":"restarting","code":"daemon_handoff"}`
	httpTestUnavailable = "503 Service Unavailable"
)

// httpTestRequest is one request a test server read: its connection, its
// request line, headers and body.
type httpTestRequest struct {
	conn    net.Conn
	line    string
	headers textproto.MIMEHeader
	body    []byte
}

func httpTestReadRequest(listener net.Listener) (*httpTestRequest, error) {
	conn, err := listener.Accept()
	if err != nil {
		return nil, err
	}
	return httpTestReadRequestOn(conn, bufio.NewReader(conn))
}

// httpTestReadRequestOn reads the next request of conn through buffered, so
// a keep-alive connection can carry several.
func httpTestReadRequestOn(conn net.Conn, buffered *bufio.Reader) (*httpTestRequest, error) {
	reader := textproto.NewReader(buffered)
	line, err := reader.ReadLine()
	if err != nil {
		conn.Close()
		return nil, err
	}
	headers, err := reader.ReadMIMEHeader()
	if err != nil {
		conn.Close()
		return nil, err
	}
	body, err := httpTestReadBody(reader.R, headers)
	if err != nil {
		conn.Close()
		return nil, err
	}
	return &httpTestRequest{conn: conn, line: line, headers: headers, body: body}, nil
}

// httpTestReadBody reads a chunked body to its last chunk, or a body of
// Content-Length bytes.
func httpTestReadBody(reader *bufio.Reader, headers textproto.MIMEHeader) ([]byte, error) {
	var body []byte
	if headers.Get("transfer-encoding") == "chunked" {
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				return nil, err
			}
			length, err := strconv.ParseUint(strings.TrimRight(line, "\r\n"), 16, 64)
			if err != nil {
				return nil, err
			}
			if length == 0 {
				end, err := reader.ReadString('\n')
				if err != nil {
					return nil, err
				}
				if end != "\r\n" {
					return nil, fmt.Errorf("chunked body ends with %q", end)
				}
				return body, nil
			}
			offset := len(body)
			body = append(body, make([]byte, length)...)
			if _, err := io.ReadFull(reader, body[offset:]); err != nil {
				return nil, err
			}
			end := make([]byte, 2)
			if _, err := io.ReadFull(reader, end); err != nil {
				return nil, err
			}
			if string(end) != "\r\n" {
				return nil, fmt.Errorf("chunk ends with %q", end)
			}
		}
	}
	if value := headers.Get("content-length"); value != "" {
		length, err := strconv.Atoi(value)
		if err != nil {
			return nil, err
		}
		body = make([]byte, length)
		if _, err := io.ReadFull(reader, body); err != nil {
			return nil, err
		}
	}
	return body, nil
}

// httpTestRespond answers request and closes its connection.
func httpTestRespond(request *httpTestRequest, status, body string) error {
	defer request.conn.Close()
	response := fmt.Sprintf(
		"HTTP/1.1 %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s",
		status, len(body), body)
	_, err := request.conn.Write([]byte(response))
	return err
}

func httpTestListen(t *testing.T) net.Listener {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	return listener
}

// httpTestReconnectingClient is a reconnecting client of initial whose
// reconnects find replacement's endpoint; with no replacement a reconnect
// fails. It counts the reconnect probes.
func httpTestReconnectingClient(t *testing.T, initial, replacement net.Listener) (*HttpDaemonClient, *atomic.Int64) {
	t.Helper()
	client, err := NewHttpDaemonClient("http://"+initial.Addr().String(), "endpoint-secret")
	if err != nil {
		t.Fatal(err)
	}
	client.allowReconnect = true
	instance := "original-instance"
	client.endpoint.instanceID = &instance
	reconnects := &atomic.Int64{}
	var next *endpointState
	if replacement != nil {
		endpoint := newEndpointState("http://"+replacement.Addr().String()+"/replacement", "replacement-secret")
		nextInstance := "next-instance"
		endpoint.instanceID = &nextInstance
		endpoint.sharesClientFilesystem = true
		next = &endpoint
	}
	client.localEndpoint = func(context.Context) (*endpointState, error) {
		probe := reconnects.Add(1) - 1
		if next == nil {
			return nil, errors.New("unexpected reconnect")
		}
		// Simulate the handoff gap where the old daemon has exited and the
		// replacement has not yet published its endpoint.
		if probe == 0 {
			return nil, nil
		}
		endpoint := *next
		return &endpoint, nil
	}
	return client, reconnects
}

// httpTestServe runs server beside the test's requests and reports its
// failure.
func httpTestServe(server func() error) <-chan error {
	done := make(chan error, 1)
	go func() { done <- server() }()
	return done
}

func httpTestWaitServer(t *testing.T, ctx context.Context, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("the server did not finish")
	}
}

// httpTestJSONEquals compares body with want as JSON values (Rust compares
// serde_json Values).
func httpTestJSONEquals(body []byte, want string) error {
	var got, expected any
	if err := json.Unmarshal(body, &got); err != nil {
		return err
	}
	if err := json.Unmarshal([]byte(want), &expected); err != nil {
		return err
	}
	if !reflect.DeepEqual(got, expected) {
		return fmt.Errorf("body %s, want %s", body, want)
	}
	return nil
}

func TestProviderProfileSelectionReadsTheDaemonsProfileAndSurfacesFailure(t *testing.T) {
	listener := httpTestListen(t)
	client, err := NewHttpDaemonClient("http://"+listener.Addr().String(), "secret")
	if err != nil {
		t.Fatal(err)
	}
	serverDone := httpTestServe(func() error {
		for _, answer := range [][2]string{
			{"200 OK", `"codex-2"`},
			{"409 Conflict", `{"error":"provider unavailable","code":"workspace_launch_refused"}`},
		} {
			request, err := httpTestReadRequest(listener)
			if err != nil {
				return err
			}
			if request.line != "POST /api/v1/profiles/select HTTP/1.1" {
				request.conn.Close()
				return fmt.Errorf("request line %q", request.line)
			}
			var selection ProviderProfileSelectionRequest
			if err := json.Unmarshal(request.body, &selection); err != nil {
				request.conn.Close()
				return err
			}
			if !reflect.DeepEqual(selection, ProviderProfileSelectionRequest{Provider: core.QuotaProviderOpenAI{}}) {
				request.conn.Close()
				return fmt.Errorf("selection %#v", selection)
			}
			if err := httpTestRespond(request, answer[0], answer[1]); err != nil {
				return err
			}
		}
		return nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	profile, err := client.SelectProviderProfile(ctx, ProviderProfileSelectionRequest{Provider: core.QuotaProviderOpenAI{}})
	if err != nil {
		t.Fatal(err)
	}
	if profile != "codex-2" {
		t.Fatalf("profile %q", profile)
	}
	_, err = client.SelectProviderProfile(ctx, ProviderProfileSelectionRequest{Provider: core.QuotaProviderOpenAI{}})
	if !IsWorkspaceLaunchRefusal(err) || !strings.Contains(err.Error(), "provider unavailable") {
		t.Fatalf("error %v does not surface the daemon's failure", err)
	}
	httpTestWaitServer(t, ctx, serverDone)
}

// Rust's provider is not an Option: serde refuses null for it, and a Rust
// client cannot write it.
func TestAProviderSelectionRequiresItsProviderAsSerdeDoes(t *testing.T) {
	for _, body := range []string{
		`{"provider":"OpenAI","unknown":true,"profile_id":null,"target_template_id":null}`,
		`{"provider":null,"profile_id":null,"target_template_id":null}`,
		`{"profile_id":"codex-2","target_template_id":null}`,
	} {
		var selection ProviderProfileSelectionRequest
		if err := json.Unmarshal([]byte(body), &selection); err == nil {
			t.Fatalf("%s decoded as %#v", body, selection)
		}
	}
	var selection ProviderProfileSelectionRequest
	if err := json.Unmarshal([]byte(`{"provider":"OpenAI","profile_id":null,"target_template_id":null}`), &selection); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(selection, ProviderProfileSelectionRequest{Provider: core.QuotaProviderOpenAI{}}) {
		t.Fatalf("%#v", selection)
	}
	encoded, err := json.Marshal(selection)
	if err != nil || string(encoded) != `{"provider":"OpenAI","profile_id":null,"target_template_id":null}` {
		t.Fatalf("legacy request = %s, %v", encoded, err)
	}
	id := "reviewer"
	selection.MoveSessionID = &id
	encoded, err = json.Marshal(selection)
	if err != nil {
		t.Fatal(err)
	}
	var roundTrip ProviderProfileSelectionRequest
	if err := json.Unmarshal(encoded, &roundTrip); err != nil || roundTrip.MoveSessionID == nil || *roundTrip.MoveSessionID != id {
		t.Fatalf("move request = %#v, %v", roundTrip, err)
	}
	if encoded, err := json.Marshal(ProviderProfileSelectionRequest{}); err == nil {
		t.Fatalf("a selection without a provider encoded as %s", encoded)
	}
}

// A Move's draw names its attached directories and size as the Move selection
// preparation seals does, so the daemon decides from the same values. Omitted
// keeps the session's own, and an empty list clears them.
func TestAMoveDrawCarriesTheSelectionsContainerSettingsInItsEncoding(t *testing.T) {
	id := "box"
	size := core.SessionResourceAllocationContainer{Cpus: 2, MemoryBytes: 4 << 30}
	moveSelection := core.MoveSelection{
		SessionID:               id,
		AdditionalMounts:        &[]core.AdditionalMount{},
		ResourceAllocation:      size,
		ClearResourceAllocation: false,
	}
	sealed, err := json.Marshal(moveSelection)
	if err != nil {
		t.Fatal(err)
	}
	var sealedMembers map[string]json.RawMessage
	if err := json.Unmarshal(sealed, &sealedMembers); err != nil {
		t.Fatal(err)
	}
	request := ProviderProfileSelectionRequest{
		Provider:           core.QuotaProviderOpenAI{},
		MoveSessionID:      &id,
		AdditionalMounts:   moveSelection.AdditionalMounts,
		ResourceAllocation: moveSelection.ResourceAllocation,
	}
	encoded, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &members); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"additional_mounts", "resource_allocation"} {
		if string(members[name]) != string(sealedMembers[name]) {
			t.Errorf("%s = %s, the Move selection encodes %s", name, members[name], sealedMembers[name])
		}
	}
	if _, present := members["clear_resource_allocation"]; present {
		t.Errorf("an unset clear is written as %s", members["clear_resource_allocation"])
	}
	var roundTrip ProviderProfileSelectionRequest
	if err := json.Unmarshal(encoded, &roundTrip); err != nil || !reflect.DeepEqual(roundTrip, request) {
		t.Fatalf("round trip = %#v, %v; want %#v", roundTrip, err, request)
	}
	request = ProviderProfileSelectionRequest{Provider: core.QuotaProviderOpenAI{}, MoveSessionID: &id, ClearResourceAllocation: true}
	encoded, err = json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	roundTrip = ProviderProfileSelectionRequest{}
	if err := json.Unmarshal(encoded, &roundTrip); err != nil || !reflect.DeepEqual(roundTrip, request) {
		t.Fatalf("clear round trip = %#v from %s, %v", roundTrip, encoded, err)
	}
}

func TestRuntimeChangesReadsResetAndExposesShutdownWithoutReplay(t *testing.T) {
	listener := httpTestListen(t)
	client, reconnects := httpTestReconnectingClient(t, listener, nil)
	reset, err := json.Marshal(wiretypes.RuntimeFrame{Kind: wiretypes.RuntimeFrameResetRequired})
	if err != nil {
		t.Fatal(err)
	}
	serverDone := httpTestServe(func() error {
		for _, answer := range [][2]string{
			{"200 OK", string(reset)},
			{httpTestUnavailable, httpTestHandoff},
		} {
			request, err := httpTestReadRequest(listener)
			if err != nil {
				return err
			}
			if request.line != "POST /api/v1/runtime/changes HTTP/1.1" {
				request.conn.Close()
				return fmt.Errorf("request line %q", request.line)
			}
			if err := httpTestJSONEquals(request.body, `{"cursor": null, "wait": true, "subagent_parents": ["parent"]}`); err != nil {
				request.conn.Close()
				return err
			}
			if err := httpTestRespond(request, answer[0], answer[1]); err != nil {
				return err
			}
		}
		return nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	changes := func() (wiretypes.RuntimeFrame, error) {
		return client.RuntimeChangesForSubagentParents(ctx, nil, true, []string{"parent"})
	}
	frame, err := changes()
	if err != nil {
		t.Fatal(err)
	}
	if frame.Kind != wiretypes.RuntimeFrameResetRequired {
		t.Fatalf("frame %+v", frame)
	}
	if _, err := changes(); !errors.Is(err, DaemonTransportLost{}) {
		t.Fatalf("error %v is not a lost transport", err)
	}
	httpTestWaitServer(t, ctx, serverDone)
	if count := reconnects.Load(); count != 0 {
		t.Fatalf("%d reconnect probes", count)
	}
}

func TestAdoptionDispatchesSplitNdjsonProgressBeforeTheFinalResult(t *testing.T) {
	listener := httpTestListen(t)
	client, reconnects := httpTestReconnectingClient(t, listener, nil)
	progress := make(chan RecoveryAdoptionProgress, 4)
	serverDone := httpTestServe(func() error {
		request, err := httpTestReadRequest(listener)
		if err != nil {
			return err
		}
		defer request.conn.Close()
		if request.line != "POST /api/v1/recovery/adopt HTTP/1.1" {
			return fmt.Errorf("request line %q", request.line)
		}
		if _, err := request.conn.Write([]byte("HTTP/1.1 200 OK\r\nContent-Type: application/x-ndjson\r\nConnection: close\r\n\r\n{\"event\":\"wait")); err != nil {
			return err
		}
		if _, err := request.conn.Write([]byte("ing\",\"blockers\":[\"active turn\"],\"destroy_command\":\"mj recover destroy\"}\n")); err != nil {
			return err
		}
		switch event := (<-progress).(type) {
		case RecoveryAdoptionProgressWaiting:
			if !reflect.DeepEqual(event.Blockers, []string{"active turn"}) {
				return fmt.Errorf("blockers %q", event.Blockers)
			}
			if event.DestroyCommand == nil || *event.DestroyCommand != "mj recover destroy" {
				return fmt.Errorf("destroy command %v", event.DestroyCommand)
			}
		default:
			return fmt.Errorf("unexpected progress %#v", event)
		}
		if _, err := request.conn.Write([]byte("{\"event\":\"installed\",\"session_id\":\"orphan\",\"guessed_workspace\":\"/srv/orphan\"}\n")); err != nil {
			return err
		}
		if event, ok := (<-progress).(RecoveryAdoptionProgressInstalled); !ok || event.SessionID != "orphan" || event.GuessedWorkspace != "/srv/orphan" {
			return fmt.Errorf("unexpected progress %#v", event)
		}
		_, err = request.conn.Write([]byte("{\"event\":\"done\"}\n"))
		return err
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := client.AdoptRecovery(ctx, RecoveryAdoptionRequest{
		SessionID: "orphan",
		TargetID:  "bare",
	}, func(event RecoveryAdoptionProgress) { progress <- event })
	httpTestWaitServer(t, ctx, serverDone)
	if err != nil {
		t.Fatal(err)
	}
	if count := reconnects.Load(); count != 0 {
		t.Fatalf("%d reconnect probes", count)
	}
}

func TestLoginInputStaysOnTheEndpointThatOpenedTheOutput(t *testing.T) {
	initial := httpTestListen(t)
	next := httpTestListen(t)
	client, reconnects := httpTestReconnectingClient(t, initial, next)
	serverDone := httpTestServe(func() error {
		output, err := httpTestReadRequest(initial)
		if err != nil {
			return err
		}
		defer output.conn.Close()
		if output.line != "POST /api/v1/login-terminal HTTP/1.1" {
			return fmt.Errorf("request line %q", output.line)
		}
		if err := httpTestJSONEquals(output.body, `{"profile_id":"codex","cols":80,"rows":24}`); err != nil {
			return err
		}
		if _, err := output.conn.Write([]byte("HTTP/1.1 200 OK\r\nContent-Type: application/x-ndjson\r\nx-mjolnir-terminal-id: abc123\r\nConnection: close\r\n\r\n{\"Bytes\":[65]}\n")); err != nil {
			return err
		}
		input, err := httpTestReadRequest(initial)
		if err != nil {
			return err
		}
		if input.line != "POST /api/v1/login-terminal/abc123/input HTTP/1.1" {
			input.conn.Close()
			return fmt.Errorf("request line %q", input.line)
		}
		if authorization := input.headers.Get("Authorization"); authorization != "Bearer endpoint-secret" {
			input.conn.Close()
			return fmt.Errorf("authorization %q", authorization)
		}
		if err := httpTestJSONEquals(input.body, `{"Resize":{"cols":120,"rows":40}}`); err != nil {
			input.conn.Close()
			return err
		}
		if err := httpTestRespond(input, "204 No Content", ""); err != nil {
			return err
		}
		_, err = output.conn.Write([]byte("{\"Exited\":{\"code\":7}}\n"))
		return err
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	terminal, err := client.OpenLoginTerminal(ctx, "codex", 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	defer terminal.Close()
	client.endpointMu.Lock()
	client.endpoint = newEndpointState("http://"+next.Addr().String(), "other-secret")
	client.endpointMu.Unlock()
	frame, err := terminal.NextOutput()
	if err != nil {
		t.Fatal(err)
	}
	if bytes, ok := frame.(TerminalOutputBytes); !ok || string(bytes.Bytes) != "A" {
		t.Fatalf("output %#v", frame)
	}
	if err := terminal.SendInput(ctx, TerminalInputResize{Cols: 120, Rows: 40}); err != nil {
		t.Fatal(err)
	}
	frame, err = terminal.NextOutput()
	if err != nil {
		t.Fatal(err)
	}
	if exited, ok := frame.(TerminalOutputExited); !ok || exited.Code != 7 {
		t.Fatalf("output %#v", frame)
	}
	httpTestWaitServer(t, ctx, serverDone)
	if count := reconnects.Load(); count != 0 {
		t.Fatalf("%d reconnect probes", count)
	}
}

func TestInstallMbxExposesHandoffWithoutReplayingTheInstall(t *testing.T) {
	initial := httpTestListen(t)
	client, reconnects := httpTestReconnectingClient(t, initial, nil)
	serverDone := httpTestServe(func() error {
		request, err := httpTestReadRequest(initial)
		if err != nil {
			return err
		}
		if request.line != "POST /api/v1/machines/build-cache/install HTTP/1.1" {
			request.conn.Close()
			return fmt.Errorf("request line %q", request.line)
		}
		var body any
		if err := json.Unmarshal(request.body, &body); err != nil {
			request.conn.Close()
			return err
		}
		if want := map[string]any{"machine": map[string]any{"kind": "local"}}; !reflect.DeepEqual(body, want) {
			request.conn.Close()
			return fmt.Errorf("body %s", request.body)
		}
		return httpTestRespond(request, httpTestUnavailable, httpTestHandoff)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := client.InstallMbx(ctx, core.MachineLocal{})
	httpTestWaitServer(t, ctx, serverDone)
	var failure *HttpApiError
	if !errors.As(err, &failure) || !failure.IsHandoff() {
		t.Fatalf("error %v is not a handoff refusal", err)
	}
	if count := reconnects.Load(); count != 0 {
		t.Fatalf("%d reconnect probes", count)
	}
}

func TestImportRewindsAfterExplicitHandoffAndRefreshesTheEndpoint(t *testing.T) {
	initial := httpTestListen(t)
	replacement := httpTestListen(t)
	client, reconnects := httpTestReconnectingClient(t, initial, replacement)
	var session core.SessionRecord
	if err := json.Unmarshal([]byte(`{
		"id": "import-session",
		"title": "Imported",
		"harness_kind": "codex",
		"last_profile": "codex",
		"bundle_id": "project",
		"target_template_id": "local",
		"state": "stopped",
		"created_at": "2026-01-01T00:00:00Z",
		"updated_at": "2026-01-01T00:00:00Z"
	}`), &session); err != nil {
		t.Fatal(err)
	}
	metadata := ImportSessionMetadata{Session: session, Bundle: nil}
	archive := bytes.Repeat([]byte{0x27}, 128*1024)
	staged := filepath.Join(t.TempDir(), "archive")
	if err := os.WriteFile(staged, archive, 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(staged)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	var phases []bool
	serverDone := httpTestServe(func() error {
		request, err := httpTestReadRequest(initial)
		if err != nil {
			return err
		}
		first := request.body
		if request.line != "POST /api/v1/sessions/import HTTP/1.1" {
			request.conn.Close()
			return fmt.Errorf("request line %q", request.line)
		}
		if authorization := request.headers.Get("Authorization"); authorization != "Bearer endpoint-secret" {
			request.conn.Close()
			return fmt.Errorf("authorization %q", authorization)
		}
		headerLen := int(binary.BigEndian.Uint32(first[:4]))
		if !bytes.Equal(first[4+headerLen:], archive) {
			request.conn.Close()
			return errors.New("the archive after the header differs")
		}
		var header map[string]any
		if err := json.Unmarshal(first[4:4+headerLen], &header); err != nil {
			request.conn.Close()
			return err
		}
		if id := header["session"].(map[string]any)["id"]; id != "import-session" {
			request.conn.Close()
			return fmt.Errorf("session id %v", id)
		}
		if err := httpTestRespond(request, httpTestUnavailable, httpTestHandoff); err != nil {
			return err
		}

		request, err = httpTestReadRequest(replacement)
		if err != nil {
			return err
		}
		if request.line != "POST /replacement/api/v1/sessions/import HTTP/1.1" {
			request.conn.Close()
			return fmt.Errorf("replay line %q", request.line)
		}
		if authorization := request.headers.Get("Authorization"); authorization != "Bearer replacement-secret" {
			request.conn.Close()
			return fmt.Errorf("replay authorization %q", authorization)
		}
		if !bytes.Equal(request.body, first) {
			request.conn.Close()
			return errors.New("the replay differs from the first request")
		}
		return httpTestRespond(request, "204 No Content", "")
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err = client.ImportSessionObserved(ctx, metadata, file, func(_ context.Context, uploading bool) error {
		phases = append(phases, uploading)
		return nil
	}, nil)
	httpTestWaitServer(t, ctx, serverDone)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(phases, []bool{true, false, true, false}) {
		t.Fatalf("phases %v", phases)
	}
	if count := reconnects.Load(); count != 2 {
		t.Fatalf("%d reconnect probes, want 2", count)
	}
}

func TestCreateWaitDistinguishesShutdownFromCreationFailure(t *testing.T) {
	listener := httpTestListen(t)
	client, reconnects := httpTestReconnectingClient(t, listener, nil)
	serverDone := httpTestServe(func() error {
		for _, answer := range []struct{ status, body string }{
			{httpTestUnavailable, `{"error":"the server is shutting down"}`},
			{"500 Internal Server Error", `{"error":"checkout failed"}`},
		} {
			request, err := httpTestReadRequest(listener)
			if err != nil {
				return err
			}
			if request.line != "POST /api/v1/sessions/session-1/create/wait HTTP/1.1" {
				request.conn.Close()
				return fmt.Errorf("request line %q", request.line)
			}
			if err := httpTestRespond(request, answer.status, answer.body); err != nil {
				return err
			}
		}
		return nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	shutdown := client.WaitCreateSession(ctx, "session-1")
	if !errors.As(shutdown, new(DaemonTransportLost)) {
		t.Fatalf("shutdown %v is not a lost transport", shutdown)
	}
	failed := client.WaitCreateSession(ctx, "session-1")
	if !errors.As(failed, new(DaemonRefusal)) {
		t.Fatalf("failure %v is not a refusal", failed)
	}
	if failed.Error() != "checkout failed" {
		t.Fatalf("failure %q", failed.Error())
	}
	httpTestWaitServer(t, ctx, serverDone)
	if count := reconnects.Load(); count != 0 {
		t.Fatalf("%d reconnect probes", count)
	}
}

func TestAttachmentRenewalAndDetachReturnWithoutReconnectingDuringHandoff(t *testing.T) {
	initial := httpTestListen(t)
	client, reconnects := httpTestReconnectingClient(t, initial, nil)
	serverDone := httpTestServe(func() error {
		for _, action := range []string{"attach", "detach"} {
			request, err := httpTestReadRequest(initial)
			if err != nil {
				return err
			}
			expected := fmt.Sprintf("POST /api/v1/terminal-clients/display-client/%s HTTP/1.1", action)
			if request.line != expected {
				request.conn.Close()
				return fmt.Errorf("request line %q, want %q", request.line, expected)
			}
			if err := httpTestRespond(request, httpTestUnavailable, httpTestHandoff); err != nil {
				return err
			}
		}
		return nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	attached, err := client.TryAttach(ctx, "display-client")
	if err != nil {
		t.Fatal(err)
	}
	if attached {
		t.Fatal("a handoff refusal renewed the attachment")
	}
	err = client.Detach(ctx, "display-client")
	var failure *HttpApiError
	if !errors.As(err, &failure) || !failure.IsHandoff() {
		t.Fatalf("error %v is not a handoff refusal", err)
	}
	httpTestWaitServer(t, ctx, serverDone)
	if count := reconnects.Load(); count != 0 {
		t.Fatalf("%d reconnect probes", count)
	}
}

func TestConcurrentHandoffRefusalsRefreshOnceAndReplayExactRequests(t *testing.T) {
	initial := httpTestListen(t)
	replacement := httpTestListen(t)
	client, reconnects := httpTestReconnectingClient(t, initial, replacement)
	payload := bytes.Repeat([]byte{0x9b}, 128*1024)
	body := map[string]any{"name": "updated"}
	serverDone := httpTestServe(func() error {
		attempts := map[string]*httpTestRequest{}
		var held []*httpTestRequest
		// Hold the refusals until all requests are in flight at the same endpoint.
		for range 6 {
			request, err := httpTestReadRequest(initial)
			if err != nil {
				return err
			}
			if got := request.headers.Get("authorization"); got != "Bearer endpoint-secret" {
				return fmt.Errorf("authorization %q", got)
			}
			if _, repeated := attempts[request.line]; repeated {
				return fmt.Errorf("request %q arrived twice", request.line)
			}
			attempts[request.line] = request
			held = append(held, request)
		}
		for _, request := range held {
			if err := httpTestRespond(request, httpTestUnavailable, httpTestHandoff); err != nil {
				return err
			}
		}
		for range 6 {
			request, err := httpTestReadRequest(replacement)
			if err != nil {
				return err
			}
			line := strings.Replace(request.line, "/replacement/", "/", 1)
			previous, ok := attempts[line]
			if !ok {
				return fmt.Errorf("replayed %q was never refused", request.line)
			}
			delete(attempts, line)
			if got := request.headers.Get("authorization"); got != "Bearer replacement-secret" {
				return fmt.Errorf("authorization %q", got)
			}
			for _, name := range []string{"content-type", "x-upload-name", "x-command-id"} {
				if got, want := request.headers.Values(name), previous.headers.Values(name); !reflect.DeepEqual(got, want) {
					return fmt.Errorf("%s: %s %q, first sent %q", line, name, got, want)
				}
			}
			if !bytes.Equal(request.body, previous.body) {
				return fmt.Errorf("%s: replayed body differs", line)
			}
			if err := httpTestRespond(request, "200 OK", `{"ok":true}`); err != nil {
				return err
			}
		}
		if len(attempts) != 0 {
			return fmt.Errorf("never replayed: %v", attempts)
		}
		return nil
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	headers := http.Header{}
	headers.Set("x-upload-name", "fixture")
	headers.Set("x-command-id", "test-command")
	var posted, uploaded, queried any
	calls := []func() error{
		func() (err error) { posted, err = HttpPostJSON[any](ctx, client, "/create", body); return err },
		func() error { return client.RenameWorkspace(ctx, "workspace/id", "updated") },
		func() error { return client.PutJSONNoContent(ctx, "/update", body) },
		func() error { return client.RemoveProject(ctx, "bundle") },
		func() (err error) {
			uploaded, err = HttpPostBytes[any](ctx, client, "/upload", payload, "application/octet-stream", headers)
			return err
		},
		func() (err error) {
			queried, err = HttpPostEmptyQuery[any](ctx, client, "/projects", [][2]string{{"retry", "true"}})
			return err
		},
	}
	errs := make(chan error, len(calls))
	for _, call := range calls {
		go func() { errs <- call() }()
	}
	for range calls {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	httpTestWaitServer(t, ctx, serverDone)
	ok := map[string]any{"ok": true}
	if !reflect.DeepEqual(posted, ok) {
		t.Fatalf("posted %#v", posted)
	}
	if !reflect.DeepEqual(uploaded, posted) {
		t.Fatalf("uploaded %#v", uploaded)
	}
	if !reflect.DeepEqual(queried, posted) {
		t.Fatalf("queried %#v", queried)
	}
	if count := reconnects.Load(); count != 2 {
		t.Fatalf("%d reconnect probes", count)
	}
	instance, err := client.InstanceID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if instance == nil || *instance != "next-instance" {
		t.Fatalf("instance %v", instance)
	}
	if shares, err := client.SharesClientFilesystem(ctx); err != nil || !shares {
		t.Fatalf("shares the client filesystem: %v %v", shares, err)
	}
}

func TestAbandonedHandoffResumesAgainstTheSameDaemon(t *testing.T) {
	daemon := httpTestListen(t)
	client, err := NewHttpDaemonClient("http://"+daemon.Addr().String(), "endpoint-secret")
	if err != nil {
		t.Fatal(err)
	}
	client.allowReconnect = true
	instance := "original-instance"
	client.endpoint.instanceID = &instance
	sameEndpoint := client.endpoint
	var reconnects atomic.Int64
	client.localEndpoint = func(context.Context) (*endpointState, error) {
		reconnects.Add(1)
		endpoint := sameEndpoint
		return &endpoint, nil
	}
	serverDone := httpTestServe(func() error {
		// Drain refuses twice, then lapses and the original daemon accepts.
		for _, status := range []string{httpTestUnavailable, httpTestUnavailable, "204 No Content"} {
			request, err := httpTestReadRequest(daemon)
			if err != nil {
				return err
			}
			if request.line != "POST /api/v1/workspaces/sample/touch HTTP/1.1" {
				request.conn.Close()
				return fmt.Errorf("request line %q", request.line)
			}
			body := httpTestHandoff
			if status != httpTestUnavailable {
				body = ""
			}
			if err := httpTestRespond(request, status, body); err != nil {
				return err
			}
		}
		return nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := client.TouchWorkspace(ctx, "sample"); err != nil {
		t.Fatal(err)
	}
	httpTestWaitServer(t, ctx, serverDone)
	if count := reconnects.Load(); count != 2 {
		t.Fatalf("%d reconnect probes", count)
	}
	current, err := client.InstanceID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if current == nil || *current != "original-instance" {
		t.Fatalf("instance %v", current)
	}
}

// A bulk Move stops on the first Ctrl-C but keeps waiting for a Move in
// flight. A Move a draining daemon refused is then not sent to the next
// daemon, whether Ctrl-C came before the refusal or while waiting for the
// successor, and the caller gets the refusal, not a cancellation.
func TestMoveSessionUntilStopsReplayingAHandoffRefusal(t *testing.T) {
	for _, when := range []string{"before the refusal", "while waiting for the next daemon"} {
		t.Run(when, func(t *testing.T) {
			daemon := httpTestListen(t)
			client, err := NewHttpDaemonClient("http://"+daemon.Addr().String(), "endpoint-secret")
			if err != nil {
				t.Fatal(err)
			}
			client.allowReconnect = true
			stop, stopReplay := context.WithCancel(context.Background())
			defer stopReplay()
			var probes atomic.Int64
			client.localEndpoint = func(context.Context) (*endpointState, error) {
				probes.Add(1)
				// No daemon has published an endpoint yet; Ctrl-C arrives.
				stopReplay()
				return nil, nil
			}
			serverDone := httpTestServe(func() error {
				request, err := httpTestReadRequest(daemon)
				if err != nil {
					return err
				}
				if request.line != "POST /api/v1/sessions/moved/lifecycle/move HTTP/1.1" {
					request.conn.Close()
					return fmt.Errorf("request line %q", request.line)
				}
				if when == "before the refusal" {
					stopReplay()
				}
				return httpTestRespond(request, httpTestUnavailable, httpTestHandoff)
			})
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_, err = client.MoveSessionUntil(ctx, stop, core.MoveSessionRequest{
				Preparation: core.MovePreparation{Selection: core.MoveSelection{SessionID: "moved"}},
			})
			httpTestWaitServer(t, ctx, serverDone)
			// A replay would reach no answering server and run out of time.
			var failure *HttpApiError
			if !errors.As(err, &failure) || !failure.IsHandoff() || ctx.Err() != nil {
				t.Fatalf("error %v, want the handoff refusal", err)
			}
			want := int64(1)
			if when == "before the refusal" {
				want = 0
			}
			if count := probes.Load(); count != want {
				t.Fatalf("%d reconnect probes, want %d", count, want)
			}
		})
	}
}

// httpTestCountReplays answers every later request listener accepts with 204
// No Content, so a replay returns at once instead of hanging, and counts
// them. It ends when the test closes the listener.
func httpTestCountReplays(listener net.Listener) *atomic.Int64 {
	replays := &atomic.Int64{}
	go func() {
		for {
			request, err := httpTestReadRequest(listener)
			if err != nil {
				if errors.Is(err, net.ErrClosed) {
					return
				}
				continue
			}
			replays.Add(1)
			// The replay is already counted; the answer only keeps the
			// client from hanging.
			_ = httpTestRespond(request, "204 No Content", "")
		}
	}()
	return replays
}

// httpTestAssertLostAcknowledgement checks that the mutation whose answer
// was lost failed with a transport error, not by running out of time (a
// replay to a silent server) and not by succeeding (a replay that was
// answered), and that the server received it exactly once.
func httpTestAssertLostAcknowledgement(t *testing.T, err error, replays *atomic.Int64, reconnects *atomic.Int64) {
	t.Helper()
	if count := replays.Load(); count != 0 {
		t.Fatalf("the mutation arrived %d more times", count)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("the mutation ran out of time: %v", err)
	}
	var transport *url.Error
	if !errors.As(err, &transport) {
		t.Fatalf("error %v is not a transport error", err)
	}
	if count := reconnects.Load(); count != 0 {
		t.Fatalf("%d reconnect probes", count)
	}
}

func TestLostAcknowledgementDoesNotReplayAMutation(t *testing.T) {
	initial := httpTestListen(t)
	client, reconnects := httpTestReconnectingClient(t, initial, nil)
	body := map[string]any{"name": "maybe saved"}
	replays := make(chan *atomic.Int64, 1)
	serverDone := httpTestServe(func() error {
		request, err := httpTestReadRequest(initial)
		if err != nil {
			return err
		}
		defer request.conn.Close()
		replays <- httpTestCountReplays(initial)
		if request.line != "POST /create HTTP/1.1" {
			return fmt.Errorf("request line %q", request.line)
		}
		if string(request.body) != `{"name":"maybe saved"}` {
			return fmt.Errorf("body %s", request.body)
		}
		return nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := HttpPostJSON[any](ctx, client, "/create", body)
	httpTestWaitServer(t, ctx, serverDone)
	httpTestAssertLostAcknowledgement(t, err, <-replays, reconnects)
}

// Go's Transport, unlike reqwest, may send a request again on its own when a
// reused keep-alive connection fails; a mutation must still arrive once.
func TestLostAcknowledgementOnAReusedConnectionDoesNotReplayAMutation(t *testing.T) {
	initial := httpTestListen(t)
	client, reconnects := httpTestReconnectingClient(t, initial, nil)
	// One connection per host makes the mutation wait for the idle
	// keep-alive connection instead of racing it with a fresh dial.
	client.http.Transport.(httpUserAgentTransport).inner.(*http.Transport).MaxConnsPerHost = 1
	replays := make(chan *atomic.Int64, 1)
	serverDone := httpTestServe(func() error {
		conn, err := initial.Accept()
		if err != nil {
			return err
		}
		defer conn.Close()
		buffered := bufio.NewReader(conn)
		request, err := httpTestReadRequestOn(conn, buffered)
		if err != nil {
			return err
		}
		if request.line != "GET /health HTTP/1.1" {
			return fmt.Errorf("request line %q", request.line)
		}
		if _, err := conn.Write([]byte("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 2\r\n\r\n{}")); err != nil {
			return err
		}
		request, err = httpTestReadRequestOn(conn, buffered)
		if err != nil {
			return err
		}
		replays <- httpTestCountReplays(initial)
		if request.line != "POST /create HTTP/1.1" {
			return fmt.Errorf("request line %q", request.line)
		}
		if string(request.body) != `{"name":"maybe saved"}` {
			return fmt.Errorf("body %s", request.body)
		}
		return nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := HttpGetJSON[any](ctx, client, "/health"); err != nil {
		t.Fatal(err)
	}
	var reused []bool
	traced := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) { reused = append(reused, info.Reused) },
	})
	_, err := HttpPostJSON[any](traced, client, "/create", map[string]any{"name": "maybe saved"})
	httpTestWaitServer(t, ctx, serverDone)
	if len(reused) == 0 || !reused[0] {
		t.Fatalf("the mutation did not reuse the keep-alive connection: %v", reused)
	}
	httpTestAssertLostAcknowledgement(t, err, <-replays, reconnects)
}

func TestOrdinaryServiceFailuresAndConflictsDoNotReplayMutations(t *testing.T) {
	initial := httpTestListen(t)
	client, reconnects := httpTestReconnectingClient(t, initial, nil)
	serverDone := httpTestServe(func() error {
		for _, answer := range []struct{ status, body string }{
			{httpTestUnavailable, `{"error":"unavailable"}`},
			{"409 Conflict", httpTestHandoff},
		} {
			request, err := httpTestReadRequest(initial)
			if err != nil {
				return err
			}
			if request.line != "DELETE /remove HTTP/1.1" {
				request.conn.Close()
				return fmt.Errorf("request line %q", request.line)
			}
			if err := httpTestRespond(request, answer.status, answer.body); err != nil {
				return err
			}
		}
		return nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, status := range []int{http.StatusServiceUnavailable, http.StatusConflict} {
		err := client.DeleteNoContent(ctx, "/remove")
		var failure *HttpApiError
		if !errors.As(err, &failure) {
			t.Fatalf("error %v is not an HTTP API error", err)
		}
		if failure.Status != status {
			t.Fatalf("status %d, want %d", failure.Status, status)
		}
		if failure.IsHandoff() {
			t.Fatalf("status %d is a handoff", status)
		}
	}
	httpTestWaitServer(t, ctx, serverDone)
	if count := reconnects.Load(); count != 0 {
		t.Fatalf("%d reconnect probes", count)
	}
}

func TestWikiEpisodeAndStreamRequestsExposeHandoffWithoutReconnect(t *testing.T) {
	initial := httpTestListen(t)
	client, reconnects := httpTestReconnectingClient(t, initial, nil)
	serverDone := httpTestServe(func() error {
		for _, expected := range []string{
			"POST /api/v1/wiki/sync HTTP/1.1",
			"GET /api/v1/wiki/sync/watch?epoch=original&after=17 HTTP/1.1",
			"GET /api/v1/wiki/search?q=words&limit=2 HTTP/1.1",
			"POST /api/v1/wiki/search?q=words&limit=2&tab=import HTTP/1.1",
			"POST /api/v1/wiki/search?q=words&limit=2&tab=archived HTTP/1.1",
			"POST /api/v1/wiki/search?q=words&limit=2&order=recent&tab=suspended HTTP/1.1",
			"GET /api/v1/events HTTP/1.1",
		} {
			request, err := httpTestReadRequest(initial)
			if err != nil {
				return err
			}
			if request.line != expected {
				request.conn.Close()
				return fmt.Errorf("request line %q, want %q", request.line, expected)
			}
			if (strings.Contains(expected, "tab=import") || strings.Contains(expected, "tab=archived")) && !bytes.Contains(request.body, []byte(`"native_id":"native-one"`)) {
				return fmt.Errorf("missing Import identity in %s", request.body)
			}
			if strings.Contains(expected, "tab=suspended") && bytes.Contains(request.body, []byte(`"importable"`)) {
				return fmt.Errorf("suspended search sent Import list: %s", request.body)
			}
			if err := httpTestRespond(request, httpTestUnavailable, httpTestHandoff); err != nil {
				return err
			}
		}
		return nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, syncErr := client.WikiSyncRequest(ctx)
	_, watchErr := client.WikiSyncWatch(ctx, "original", 17)
	_, searchErr := client.WikiSearch(ctx, "words", 2, false, nil)
	_, recentSearchErr := client.WikiSearch(ctx, "words", 2, false, &WikiSearchScope{Tab: WikiSearchTabImport, Importable: []WikiNativeKey{{Harness: core.HarnessKindCodex, NativeID: "native-one"}}})
	_, archivedSearchErr := client.WikiSearch(ctx, "words", 2, false, &WikiSearchScope{Tab: WikiSearchTabArchived, Importable: []WikiNativeKey{{Harness: core.HarnessKindCodex, NativeID: "native-one"}}})
	_, tabSearchErr := client.WikiSearch(ctx, "words", 2, false, &WikiSearchScope{Tab: WikiSearchTabSuspended, Recent: true, Importable: []WikiNativeKey{{Harness: core.HarnessKindCodex, NativeID: "not-sent"}}})
	_, streamErr := client.GetStream(ctx, "/api/v1/events")
	for _, err := range []error{syncErr, watchErr, searchErr, recentSearchErr, archivedSearchErr, tabSearchErr, streamErr} {
		var failure *HttpApiError
		if !errors.As(err, &failure) || !failure.IsHandoff() {
			t.Fatalf("error %v is not a handoff refusal", err)
		}
	}
	httpTestWaitServer(t, ctx, serverDone)
	if count := reconnects.Load(); count != 0 {
		t.Fatalf("%d reconnect probes", count)
	}
}

func TestSessionTextSearchRequestsUserOnlyWhenRequested(t *testing.T) {
	listener := httpTestListen(t)
	client, err := NewHttpDaemonClient("http://"+listener.Addr().String(), "endpoint-secret")
	if err != nil {
		t.Fatal(err)
	}
	serverDone := httpTestServe(func() error {
		for _, expected := range []string{
			"GET /api/v1/sessions/text-search?q=words HTTP/1.1",
			"GET /api/v1/sessions/text-search?q=words&user_only=true HTTP/1.1",
		} {
			request, err := httpTestReadRequest(listener)
			if err != nil {
				return err
			}
			if request.line != expected {
				request.conn.Close()
				return fmt.Errorf("request line %q, want %q", request.line, expected)
			}
			if err := httpTestRespond(request, "200 OK", `{"matches":[]}`); err != nil {
				return err
			}
		}
		return nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := client.SessionTextSearch(ctx, "words", false); err != nil {
		t.Fatal(err)
	}
	if _, err := client.SessionTextSearch(ctx, "words", true); err != nil {
		t.Fatal(err)
	}
	httpTestWaitServer(t, ctx, serverDone)
}

func TestAuthenticatesJSONAndBinaryRequestsAndDecodesAPIFailures(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	client, err := NewHttpDaemonClient("http://"+listener.Addr().String(), "endpoint-secret")
	if err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte{0x9b}, 128*1024)
	type exchange struct {
		path, requestBody, contentType, responseStatus, responseBody string
	}
	exchanges := []exchange{
		{"/json", `{"id":42}`, "application/json", "200 OK", `{"id":42}`},
		{"/bytes", string(payload), "application/octet-stream", "200 OK", `{"id":43}`},
		{"/error", "", "", "503 Service Unavailable", `{"error":"restarting","code":"daemon_handoff"}`},
	}
	serverDone := make(chan error, 1)
	go func() {
		serverDone <- func() error {
			for _, exchange := range exchanges {
				request, err := httpTestReadRequest(listener)
				if err != nil {
					return err
				}
				method := "POST"
				if exchange.path == "/error" {
					method = "GET"
				}
				if want := method + " " + exchange.path + " HTTP/1.1"; request.line != want {
					return fmt.Errorf("request line %q, want %q", request.line, want)
				}
				headers := request.headers
				if got := headers.Get("authorization"); got != "Bearer endpoint-secret" {
					return fmt.Errorf("authorization %q", got)
				}
				if got := headers.Get("user-agent"); got != "mj/"+core.PackageVersion {
					return fmt.Errorf("user-agent %q", got)
				}
				if exchange.contentType != "" {
					if got := headers.Get("content-type"); got != exchange.contentType {
						return fmt.Errorf("content-type %q, want %q", got, exchange.contentType)
					}
				}
				if exchange.path == "/bytes" {
					if got := headers.Get("x-upload-name"); got != "fixture" {
						return fmt.Errorf("x-upload-name %q", got)
					}
				}
				if string(request.body) != exchange.requestBody {
					return fmt.Errorf("%s: request body of %d bytes differs", exchange.path, len(request.body))
				}
				if err := httpTestRespond(request, exchange.responseStatus, exchange.responseBody); err != nil {
					return err
				}
			}
			return nil
		}()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	echoed, err := HttpPostJSON[any](ctx, client, "/json", map[string]any{"id": 42})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(echoed, map[string]any{"id": float64(42)}) {
		t.Fatalf("echoed %#v", echoed)
	}
	headers := http.Header{}
	headers.Set("x-upload-name", "fixture")
	uploaded, err := HttpPostBytes[any](ctx, client, "/bytes", payload, "application/octet-stream", headers)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(uploaded, map[string]any{"id": float64(43)}) {
		t.Fatalf("uploaded %#v", uploaded)
	}
	_, err = HttpGetJSON[any](ctx, client, "/error")
	var failure *HttpApiError
	if !errors.As(err, &failure) {
		t.Fatalf("error %v is not an HTTP API error", err)
	}
	if failure.Status != http.StatusServiceUnavailable {
		t.Fatalf("status %d", failure.Status)
	}
	if failure.Code == nil || *failure.Code != "daemon_handoff" {
		t.Fatalf("code %v", failure.Code)
	}
	if failure.Message != "restarting" {
		t.Fatalf("message %q", failure.Message)
	}
	if !failure.IsHandoff() {
		t.Fatal("a daemon_handoff refusal is not a handoff")
	}
	select {
	case err := <-serverDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("the server did not finish")
	}
}

func TestUploadFileAttachmentEncodesFilenameAndDecodesReference(t *testing.T) {
	listener := httpTestListen(t)
	client, err := NewHttpDaemonClient("http://"+listener.Addr().String(), "endpoint-secret")
	if err != nil {
		t.Fatal(err)
	}
	data := bytes.Repeat([]byte{'x'}, 128*1024)
	filename := "café +.txt"
	expected, err := core.NewFileAttachmentRef(data, filename, "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	answer, err := json.Marshal(map[string]any{"file": expected})
	if err != nil {
		t.Fatal(err)
	}
	serverDone := httpTestServe(func() error {
		request, err := httpTestReadRequest(listener)
		if err != nil {
			return err
		}
		if request.line != "POST /api/v1/sessions/session-1/attachments?mode=file HTTP/1.1" {
			request.conn.Close()
			return fmt.Errorf("request line %q", request.line)
		}
		if name := request.headers.Get("x-mjolnir-filename"); name != "caf%C3%A9%20%2B.txt" {
			request.conn.Close()
			return fmt.Errorf("filename header %q", name)
		}
		if contentType := request.headers.Get("Content-Type"); contentType != "text/plain" {
			request.conn.Close()
			return fmt.Errorf("content type %q", contentType)
		}
		if !bytes.Equal(request.body, data) {
			request.conn.Close()
			return fmt.Errorf("body of %d bytes differs", len(request.body))
		}
		return httpTestRespond(request, "200 OK", string(answer))
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	uploaded, err := client.UploadFileAttachment(ctx, "session-1", filename, data, "text/plain")
	httpTestWaitServer(t, ctx, serverDone)
	if err != nil {
		t.Fatal(err)
	}
	if uploaded != expected {
		t.Fatalf("uploaded %+v, want %+v", uploaded, expected)
	}
}

func TestCreateSessionProviderJSONCompatibility(t *testing.T) {
	profile := "source"
	for _, field := range []*string{nil, &profile} {
		data, err := json.Marshal(CreateSessionRequest{ProviderOfProfile: field})
		if err != nil {
			t.Fatal(err)
		}
		var decoded CreateSessionRequest
		if err := json.Unmarshal(data, &decoded); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(decoded.ProviderOfProfile, field) {
			t.Fatalf("round trip: %v", decoded.ProviderOfProfile)
		}
		var object map[string]json.RawMessage
		if err := json.Unmarshal(data, &object); err != nil {
			t.Fatal(err)
		}
		delete(object, "provider_of_profile")
		old, _ := json.Marshal(object)
		if err := json.Unmarshal(old, &decoded); err != nil || decoded.ProviderOfProfile != nil {
			t.Fatalf("old request: %v", err)
		}
		object["unrelated"] = json.RawMessage("true")
		unknown, _ := json.Marshal(object)
		if err := json.Unmarshal(unknown, &decoded); err == nil {
			t.Fatal("unknown field accepted")
		}
	}
}

func TestCreateSessionWorkCompleteIgnoredJSONCompatibility(t *testing.T) {
	for _, want := range []bool{false, true} {
		data, err := json.Marshal(CreateSessionRequest{WorkCompleteIgnored: want})
		if err != nil {
			t.Fatal(err)
		}
		var object map[string]json.RawMessage
		if err := json.Unmarshal(data, &object); err != nil {
			t.Fatal(err)
		}
		_, present := object["work_complete_ignored"]
		if present != want {
			t.Fatalf("want=%v: work_complete_ignored present=%v in %s", want, present, data)
		}
		var decoded CreateSessionRequest
		if err := json.Unmarshal(data, &decoded); err != nil {
			t.Fatal(err)
		}
		if decoded.WorkCompleteIgnored != want {
			t.Fatalf("round trip = %v, want %v", decoded.WorkCompleteIgnored, want)
		}
	}
}

func TestTargetTestReadsWarningsAndLegacySuccess(t *testing.T) {
	for _, tc := range []struct {
		body string
		want []string
	}{
		{`{"warnings":["linger disabled"]}`, []string{"linger disabled"}},
		{`{}`, nil},
		{`null`, nil},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if _, err := fmt.Fprint(w, tc.body); err != nil {
				t.Error(err)
			}
		}))
		t.Cleanup(server.Close)
		client, err := NewHttpDaemonClient(server.URL, "secret")
		if err != nil {
			t.Fatal(err)
		}
		got, err := client.TestTarget(t.Context(), "host")
		if err != nil || !reflect.DeepEqual(got.Warnings, tc.want) {
			t.Fatalf("response %s: got %#v, %v", tc.body, got, err)
		}
	}
}

func TestStoreRevisionHeader(t *testing.T) {
	for _, values := range [][]string{{""}, {"1"}, {"0:1"}, {"-1:0"}, {"1:2:3"}, {"1:18446744073709551616"}, {"1:0", "1:0"}} {
		if _, err := storeRevisionFrom(http.Header{storeRevisionHeader: values}); err == nil {
			t.Errorf("accepted invalid revision %q", values)
		}
	}
}

func TestStoredMetadataRevisionAcrossHandoff(t *testing.T) {
	const legacy = `{"mount_history":{},"container_sizes":{}}`
	body, err := json.Marshal(StoredSessionMetadata{Revision: StoreRevision{Generation: 7}})
	if err != nil || string(body) != legacy {
		t.Fatalf("legacy metadata JSON changed: %s, %v", body, err)
	}

	// Read once from a legacy daemon, then follow its explicit handoff refusal.
	var reads atomic.Int64
	initial := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if reads.Add(1) == 1 {
			_, _ = io.WriteString(w, legacy)
			return
		}
		http.Error(w, httpTestHandoff, http.StatusServiceUnavailable)
	}))
	defer initial.Close()
	replacement := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Mjolnir-Store-Revision", "7:0")
		_, _ = io.WriteString(w, legacy)
	}))
	defer replacement.Close()
	client, _ := httpTestReconnectingClient(t, initial.Listener, replacement.Listener)
	for _, want := range []StoreRevision{{}, {Generation: 7}} {
		got, err := client.StoredSessionMetadata(t.Context())
		if err != nil || got.Revision != want {
			t.Fatalf("metadata revision = %+v, %v, want %+v", got.Revision, err, want)
		}
	}
}
