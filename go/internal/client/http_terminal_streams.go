// Port of mj-client/src/http/terminal_streams.rs.

package client

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"runtime"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

const LoginTerminalIDHeader = "x-mjolnir-terminal-id"

// Session terminal input identity: the viewer document that sent the input
// and that document's monotonically increasing input sequence. A retry of the
// same request carries the same pair, so the worker can drop a duplicate
// write after a lost response without applying the bytes twice.
const (
	SessionTerminalAttachmentHeader    = "x-mjolnir-terminal-attachment"
	SessionTerminalInputSequenceHeader = "x-mjolnir-terminal-input-sequence"
)

type RuntimeChangesRequest struct {
	Cursor *wiretypes.RuntimeCursor `json:"cursor"`
	Wait   bool                     `json:"wait"`
	// SubagentParents is a set: sorted and without repeats, as Rust's BTreeSet
	// serializes.
	SubagentParents []string `json:"subagent_parents"`
}

func (v RuntimeChangesRequest) MarshalJSON() ([]byte, error) {
	type plain RuntimeChangesRequest
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *RuntimeChangesRequest) UnmarshalJSON(data []byte) error {
	type plain RuntimeChangesRequest
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

type LoginTerminalRequest struct {
	ProfileID string `json:"profile_id"`
	Cols      uint16 `json:"cols"`
	Rows      uint16 `json:"rows"`
}

func (v LoginTerminalRequest) MarshalJSON() ([]byte, error) {
	type plain LoginTerminalRequest
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *LoginTerminalRequest) UnmarshalJSON(data []byte) error {
	type plain LoginTerminalRequest
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

// AdoptionEvent is one line of a recovery adoption's NDJSON stream.
// Internally tagged by "event", in snake_case. A sealed interface over
// AdoptionEventWaiting, AdoptionEventInstalled, AdoptionEventDone and
// AdoptionEventFailed.
//
//sumtype:decl
type AdoptionEvent interface {
	isAdoptionEvent()
}

type AdoptionEventWaiting struct {
	Blockers       []string `json:"blockers"`
	DestroyCommand *string  `json:"destroy_command"`
}

type AdoptionEventInstalled struct {
	SessionID string `json:"session_id"`
	// WorkspaceGuess is what the installed session assumes about the
	// worker's files, if anything.
	WorkspaceGuess *core.WorkspaceGuess `json:"workspace_guess,omitempty"`
}

type AdoptionEventDone struct{}

type AdoptionEventFailed struct {
	Error string `json:"error"`
}

func (AdoptionEventWaiting) isAdoptionEvent()   {}
func (AdoptionEventInstalled) isAdoptionEvent() {}
func (AdoptionEventDone) isAdoptionEvent()      {}
func (AdoptionEventFailed) isAdoptionEvent()    {}

func (v AdoptionEventWaiting) MarshalJSON() ([]byte, error) {
	type plain AdoptionEventWaiting
	return wiretypes.DaemonInternalJSON("event", "waiting", plain(v))
}

func (v AdoptionEventInstalled) MarshalJSON() ([]byte, error) {
	type plain AdoptionEventInstalled
	return wiretypes.DaemonInternalJSON("event", "installed", plain(v))
}

func (AdoptionEventDone) MarshalJSON() ([]byte, error) {
	return wiretypes.DaemonInternalJSON("event", "done", nil)
}

func (v AdoptionEventFailed) MarshalJSON() ([]byte, error) {
	type plain AdoptionEventFailed
	return wiretypes.DaemonInternalJSON("event", "failed", plain(v))
}

// UnmarshalAdoptionEventJSON decodes an AdoptionEvent by its "event" tag.
func UnmarshalAdoptionEventJSON(data []byte) (AdoptionEvent, error) {
	name, err := wiretypes.DaemonSplitInternal(data, "event")
	if err != nil {
		return nil, err
	}
	switch name {
	case "waiting":
		var v AdoptionEventWaiting
		if err := wiretypes.DaemonDecodeStruct(data, &v, false); err != nil {
			return nil, err
		}
		return v, nil
	case "installed":
		var v AdoptionEventInstalled
		if err := wiretypes.DaemonDecodeStruct(data, &v, false); err != nil {
			return nil, err
		}
		return v, nil
	case "done":
		return AdoptionEventDone{}, nil
	case "failed":
		var v AdoptionEventFailed
		if err := wiretypes.DaemonDecodeStruct(data, &v, false); err != nil {
			return nil, err
		}
		return v, nil
	}
	return nil, wiretypes.DaemonUnknownVariant(name, []string{"waiting", "installed", "done", "failed"})
}

// ndjson reads one JSON value per line of a streamed response body.
type ndjson struct {
	body   io.ReadCloser
	reader *bufio.Reader
}

func newNdjson(response *http.Response) *ndjson {
	return &ndjson{body: response.Body, reader: bufio.NewReader(response.Body)}
}

// next is the next line, decoded. A failed read, or a stream that ends
// without finishing its line, is a lost transport.
func ndjsonNext[T any](n *ndjson, decode func([]byte) (T, error)) (T, error) {
	var zero T
	line, err := n.reader.ReadBytes('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return zero, fmt.Errorf("%w: %w", DaemonTransportLost{}, err)
	}
	if len(line) == 0 || line[len(line)-1] != '\n' {
		return zero, DaemonTransportLost{}
	}
	return decode(line)
}

// HttpLoginTerminal is an open login terminal: its output stream and the
// input endpoint of the daemon that opened it. Close releases the output
// stream (Rust drops it).
type HttpLoginTerminal struct {
	output *ndjson
	input  HttpLoginTerminalInput
}

// HttpLoginTerminalInput sends input to the login terminal on the endpoint
// that opened it, never on a refreshed one. It keeps that endpoint's SSH
// forward alive.
type HttpLoginTerminalInput struct {
	client   *http.Client
	endpoint endpointState
	path     string
}

func (t *HttpLoginTerminal) NextOutput() (TerminalOutput, error) {
	return ndjsonNext(t.output, UnmarshalTerminalOutputJSON)
}

func (t *HttpLoginTerminal) Input() HttpLoginTerminalInput {
	return t.input
}

func (t *HttpLoginTerminal) SendInput(ctx context.Context, input TerminalInput) error {
	return t.input.SendInput(ctx, input)
}

// Close ends the output stream.
func (t *HttpLoginTerminal) Close() error {
	return t.output.body.Close()
}

func (i HttpLoginTerminalInput) SendInput(ctx context.Context, input TerminalInput) error {
	body, err := core.SerdeJSON(input)
	if err != nil {
		return err
	}
	spec := &httpRequest{method: http.MethodPost, path: i.path, body: body, contentType: "application/json"}
	request, err := spec.build(ctx, &i.endpoint)
	if err != nil {
		return err
	}
	response, err := httpSendOnce(i.client, request)
	if err != nil {
		return err
	}
	return response.Body.Close()
}

func (c *HttpDaemonClient) RuntimeChanges(ctx context.Context, cursor *wiretypes.RuntimeCursor, wait bool) (wiretypes.RuntimeFrame, error) {
	return c.RuntimeChangesForSubagentParents(ctx, cursor, wait, []string{})
}

// RuntimeChangesForSubagentParents asks for the runtime changes since
// cursor, scoped to the sub-agents of subagentParents (a sorted set). A
// handoff refusal or a failed exchange is a lost transport, never replayed.
func (c *HttpDaemonClient) RuntimeChangesForSubagentParents(
	ctx context.Context,
	cursor *wiretypes.RuntimeCursor,
	wait bool,
	subagentParents []string,
) (wiretypes.RuntimeFrame, error) {
	if subagentParents == nil {
		subagentParents = []string{}
	}
	spec, err := jsonBody(http.MethodPost, "/api/v1/runtime/changes", RuntimeChangesRequest{
		Cursor:          cursor,
		Wait:            wait,
		SubagentParents: subagentParents,
	})
	if err != nil {
		return wiretypes.RuntimeFrame{}, err
	}
	response, lease, err := c.send(ctx, spec, false)
	if err != nil {
		// Rust marks only a reqwest connect or request error lost, not a
		// failed read of an error body (TransportError): here that is a
		// failed send, net/http's *url.Error.
		var failure *HttpApiError
		var sent *url.Error
		if errors.As(err, &failure) && failure.Status == http.StatusServiceUnavailable || errors.As(err, &sent) {
			return wiretypes.RuntimeFrame{}, fmt.Errorf("%w: %w", DaemonTransportLost{}, err)
		}
		return wiretypes.RuntimeFrame{}, err
	}
	defer runtime.KeepAlive(lease)
	defer response.Body.Close()
	// Read the body before decoding it, so the caller can tell a severed
	// connection from an undecodable answer.
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return wiretypes.RuntimeFrame{}, fmt.Errorf("%w: %w", DaemonTransportLost{}, err)
	}
	var frame wiretypes.RuntimeFrame
	if err := frame.UnmarshalJSON(body); err != nil {
		return wiretypes.RuntimeFrame{}, err
	}
	return frame, nil
}

// AdoptRecovery runs one adoption, reporting each wait and the installed
// session to progress as the daemon streams them.
func (c *HttpDaemonClient) AdoptRecovery(
	ctx context.Context,
	adoption RecoveryAdoptionRequest,
	progress func(RecoveryAdoptionProgress),
) error {
	spec, err := jsonBody(http.MethodPost, "/api/v1/recovery/adopt", adoption)
	if err != nil {
		return err
	}
	response, lease, err := c.send(ctx, spec, false)
	if err != nil {
		return err
	}
	defer runtime.KeepAlive(lease)
	events := newNdjson(response)
	defer events.body.Close()
	for {
		event, err := ndjsonNext(events, UnmarshalAdoptionEventJSON)
		if err != nil {
			return fmt.Errorf("adoption connection ended before completion; check mj sessions, then rerun recover adopt if needed: %w", err)
		}
		switch event := event.(type) {
		case AdoptionEventWaiting:
			progress(RecoveryAdoptionProgressWaiting{Blockers: event.Blockers, DestroyCommand: event.DestroyCommand})
		case AdoptionEventInstalled:
			progress(RecoveryAdoptionProgressInstalled{SessionID: event.SessionID, WorkspaceGuess: event.WorkspaceGuess})
		case AdoptionEventDone:
			return nil
		case AdoptionEventFailed:
			return errors.New(event.Error)
		}
	}
}

// OpenLoginTerminal opens a login terminal for profileID. The terminal's
// output streams for as long as ctx lasts or until it is closed; its input
// goes to the endpoint that opened it.
func (c *HttpDaemonClient) OpenLoginTerminal(ctx context.Context, profileID string, cols, rows uint16) (*HttpLoginTerminal, error) {
	endpoint, err := c.readEndpoint(ctx)
	if err != nil {
		return nil, err
	}
	spec, err := jsonBody(http.MethodPost, "/api/v1/login-terminal", LoginTerminalRequest{
		ProfileID: profileID,
		Cols:      cols,
		Rows:      rows,
	})
	if err != nil {
		return nil, err
	}
	request, err := spec.build(ctx, &endpoint)
	if err != nil {
		return nil, err
	}
	response, err := httpSendOnce(c.http, request)
	if err != nil {
		return nil, err
	}
	values := response.Header.Values(LoginTerminalIDHeader)
	if len(values) == 0 {
		response.Body.Close()
		return nil, errors.New("daemon did not provide a login terminal ID")
	}
	id := values[0]
	// reqwest's HeaderValue::to_str accepts only visible ASCII and tabs.
	for i := range len(id) {
		if b := id[i]; b != '\t' && (b < 32 || b >= 127) {
			response.Body.Close()
			return nil, errors.New("failed to convert header to a str")
		}
	}
	segment, err := encodeSegment(id)
	if err != nil {
		response.Body.Close()
		return nil, err
	}
	return &HttpLoginTerminal{
		output: newNdjson(response),
		input: HttpLoginTerminalInput{
			client:   c.http,
			endpoint: endpoint,
			path:     fmt.Sprintf("/api/v1/login-terminal/%s/input", segment),
		},
	}, nil
}
