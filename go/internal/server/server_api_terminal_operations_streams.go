// Port of mj-server/src/server/api/terminal_operations/streams.rs.

package server

import (
	"context"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// TerminalBytes is one chunk of a terminal stream (axum's `Bytes`).
type TerminalBytes = []byte

// TerminalChunk is one item of a TerminalStream: the bytes, or the read error
// that ends the stream (Rust's `io::Result<Bytes>`).
type TerminalChunk struct {
	Bytes TerminalBytes
	Err   error
}

// TerminalStream is Rust's `BoxStream<'static, io::Result<Bytes>>`: Next waits
// for the next chunk and reports false when the stream has ended or ctx did.
// Close is Rust dropping the stream: it cancels the work behind it.
type TerminalStream interface {
	Next(ctx context.Context) (TerminalChunk, bool)
	Close()
}

// streamsRoutes is the streams route table.
//
// The routes, exactly as Rust's `Router` declares them (path => METHOD handler [layers]);
// the Go handler is the camelCase of the Rust name (a handler renamed to avoid a collision says so in its doc):
//
//	/runtime/changes => POST runtime_changes
//	/recovery/adopt => POST adopt_recovery
//	/login-terminal => POST open_login_terminal
//	/login-terminal/{terminal_id}/input => POST send_login_input
func streamsRoutes() *Router {
	return NewRouter().
		Route(http.MethodPost, "/runtime/changes", runtimeChanges).
		Route(http.MethodPost, "/recovery/adopt", adoptRecovery).
		Route(http.MethodPost, "/login-terminal", openLoginTerminal).
		Route(http.MethodPost, "/login-terminal/{terminal_id}/input", sendLoginInput)
}

// TerminalStreams are the operations that stream: runtime changes, recovery
// adoption and the login terminal.
type TerminalStreams interface {
	TerminalRuntimeChanges(ctx context.Context, request client.RuntimeChangesRequest) (wiretypes.RuntimeFrame, error)
	TerminalAdoptRecovery(request client.RecoveryAdoptionRequest, localizer l10n.Localizer, shutdown context.Context, upgradeGate *core.Gate) TerminalStream
	// TerminalOpenLogin answers the terminal id and its output stream.
	TerminalOpenLogin(request client.LoginTerminalRequest, shutdown context.Context) (string, TerminalStream, error)
	TerminalSendLoginInput(ctx context.Context, id string, input client.TerminalInput) error
	// ViewerAttachSessionTerminal answers the id and the output stream of
	// the session's terminal: the shell its worker hosts, started when there
	// is none. The worker owns the shell, so closing the stream only detaches
	// this viewer. A viewer that was attached before names the shell and the
	// offset it had reached, and reads on from there.
	ViewerAttachSessionTerminal(ctx context.Context, sessionID string, attach SessionTerminalAttach, shutdown context.Context) (string, TerminalStream, error)
	// ViewerSessionTerminalInput types into the shell or resizes it. Identity
	// is zero for a legacy caller or a resize; a byte write carries the
	// viewer attachment and sequence that let the worker drop a retried write.
	ViewerSessionTerminalInput(ctx context.Context, sessionID, terminalID string, input client.TerminalInput, identity SessionTerminalInputIdentity) error
	// ViewerEndSessionTerminal ends the shell.
	ViewerEndSessionTerminal(ctx context.Context, sessionID, terminalID string) error
}

// SessionTerminalInputIdentity names the viewer document that sent an input
// and that document's input sequence. The same pair arrives on a transport
// retry so a duplicate write can be answered without applying it twice.
type SessionTerminalInputIdentity struct {
	Attachment string
	Sequence   uint64
}

// SessionTerminalAttach is the body of a session terminal's attach request.
type SessionTerminalAttach struct {
	// Cols and Rows are the viewer's terminal, in character cells: the size
	// of a shell this request starts.
	Cols uint16 `json:"cols"`
	Rows uint16 `json:"rows"`
	// TerminalID and After continue an earlier attachment: the shell, and
	// the offset of the first output byte the viewer lacks. Both are absent
	// from a viewer that has none.
	TerminalID *string `json:"terminal_id"`
	After      *uint64 `json:"after"`
}

// SessionTerminalFrame is one NDJSON line of a session terminal's stream.
type SessionTerminalFrame struct {
	// Offset is the position of Data's first byte in everything the shell
	// has printed; the viewer continues from Offset plus Data's length.
	Offset uint64 `json:"offset"`
	// Data is base64 of the output.
	Data string `json:"data"`
	// Reset: output before Offset was not kept, so the viewer clears what it
	// shows before it writes Data.
	Reset bool `json:"reset,omitempty"`
	// LiveFrom, on the first frame of an attachment, is how much the shell
	// had printed when the viewer attached. Output before it is history: the
	// viewer shows it and does not answer the terminal queries in it, which
	// the shell's programs stopped waiting for long ago.
	LiveFrom *uint64 `json:"live_from,omitempty"`
	// Exited is the shell's exit status, on the last frame of a shell that
	// ended.
	Exited *uint32 `json:"exited,omitempty"`
	// Gone: the shell this viewer named no longer exists (it ended, or its
	// worker was replaced). The last frame.
	Gone bool `json:"gone,omitempty"`
}

// attachSessionTerminal is `POST /api/v1/viewer/sessions/{session_id}/terminal`:
// Path<String>, Json<SessionTerminalAttach>. The response carries the
// terminal id in the client.LoginTerminalIDHeader header and streams
// SessionTerminalFrame as NDJSON.
func attachSessionTerminal(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("session_id")
	if err := validatePublicID(sessionID); err != nil {
		return nil, err
	}
	recordRequestSession(ctx, sessionID)
	attach, err := ExtractJSON[SessionTerminalAttach](r, false)
	if err != nil {
		return nil, err
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	id, stream, err := backend.ViewerAttachSessionTerminal(ctx, sessionID, attach, state.shutdown)
	if err != nil {
		return nil, err
	}
	response := ndjsonResponse(ctx, stream)
	response.Header.Set(client.LoginTerminalIDHeader, id)
	return response, nil
}

// sessionTerminalInput is
// `POST /api/v1/viewer/sessions/{session_id}/terminal/{terminal_id}/input`:
// Path<(String, String)>, Json<client.TerminalInput>.
func sessionTerminalInput(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID, terminalID := r.PathValue("session_id"), r.PathValue("terminal_id")
	if err := validatePublicID(sessionID); err != nil {
		return nil, err
	}
	recordRequestSession(ctx, sessionID)
	identity, err := sessionTerminalInputIdentity(r)
	if err != nil {
		return nil, err
	}
	input, err := extractJSONWith(r, client.UnmarshalTerminalInputJSON)
	if err != nil {
		return nil, err
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	if err := backend.ViewerSessionTerminalInput(ctx, sessionID, terminalID, input, identity); err != nil {
		return nil, err
	}
	return StatusResponse(http.StatusNoContent), nil
}

// sessionTerminalInputIdentity reads the optional viewer attachment and
// sequence headers. A caller that sends neither keeps the older behavior.
func sessionTerminalInputIdentity(r *http.Request) (SessionTerminalInputIdentity, error) {
	attachment := strings.TrimSpace(r.Header.Get(client.SessionTerminalAttachmentHeader))
	sequence := strings.TrimSpace(r.Header.Get(client.SessionTerminalInputSequenceHeader))
	if attachment == "" && sequence == "" {
		return SessionTerminalInputIdentity{}, nil
	}
	if !validSessionTerminalAttachment(attachment) {
		return SessionTerminalInputIdentity{}, NewApiFailuref(http.StatusBadRequest, "terminal input identity needs an attachment and a positive sequence")
	}
	value, err := strconv.ParseUint(sequence, 10, 64)
	if err != nil || value == 0 {
		return SessionTerminalInputIdentity{}, NewApiFailuref(http.StatusBadRequest, "terminal input identity needs an attachment and a positive sequence")
	}
	return SessionTerminalInputIdentity{Attachment: attachment, Sequence: value}, nil
}

func validSessionTerminalAttachment(value string) bool {
	if len(value) == 0 || len(value) > 128 {
		return false
	}
	for index := 0; index < len(value); index++ {
		char := value[index]
		if (char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z') ||
			(char >= '0' && char <= '9') || char == '-' || char == '_' {
			continue
		}
		return false
	}
	return true
}

// endSessionTerminal is
// `DELETE /api/v1/viewer/sessions/{session_id}/terminal/{terminal_id}`.
func endSessionTerminal(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID, terminalID := r.PathValue("session_id"), r.PathValue("terminal_id")
	if err := validatePublicID(sessionID); err != nil {
		return nil, err
	}
	recordRequestSession(ctx, sessionID)
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	if err := backend.ViewerEndSessionTerminal(ctx, sessionID, terminalID); err != nil {
		return nil, err
	}
	return StatusResponse(http.StatusNoContent), nil
}

// runtimeChanges: Json<client.RuntimeChangesRequest>.
func runtimeChanges(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[client.RuntimeChangesRequest](r, false)
	if err != nil {
		return nil, err
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	frame, err := untilShutdown(ctx, state, shutdownFailure(state), func(ctx context.Context) (wiretypes.RuntimeFrame, error) {
		return backend.TerminalRuntimeChanges(ctx, request)
	})
	if err != nil {
		return nil, err
	}
	return JSONResponse(http.StatusOK, frame.In(requestLocalizer(ctx))), nil
}

// adoptRecovery: Json<client.RecoveryAdoptionRequest>; the response streams
// NDJSON.
func adoptRecovery(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[client.RecoveryAdoptionRequest](r, false)
	if err != nil {
		return nil, err
	}
	recordRequestSession(ctx, request.SessionID)
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	return ndjsonResponse(ctx, backend.TerminalAdoptRecovery(request, requestLocalizer(ctx), state.shutdown, state.upgradeGate)), nil
}

// openLoginTerminal: Json<client.LoginTerminalRequest>; the response carries
// the terminal id in the `LOGIN_TERMINAL_ID_HEADER` header and streams NDJSON.
func openLoginTerminal(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[client.LoginTerminalRequest](r, false)
	if err != nil {
		return nil, err
	}
	return openLoginTerminalRequest(ctx, state, request)
}

// openLoginTerminalRequest opens the daemon's login terminal for request
// after the caller validated who may ask.
func openLoginTerminalRequest(ctx context.Context, state *serverState, request client.LoginTerminalRequest) (*Response, error) {
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	id, stream, err := backend.TerminalOpenLogin(request, state.shutdown)
	if err != nil {
		return nil, err
	}
	response := ndjsonResponse(ctx, stream)
	response.Header.Set(client.LoginTerminalIDHeader, id)
	return response, nil
}

// sendLoginInput: Path<String>, Json<client.TerminalInput>.
func sendLoginInput(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	id := r.PathValue("terminal_id")
	input, err := extractJSONWith(r, client.UnmarshalTerminalInputJSON)
	if err != nil {
		return nil, err
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	if err := backend.TerminalSendLoginInput(ctx, id, input); err != nil {
		return nil, err
	}
	return StatusResponse(http.StatusNoContent), nil
}

// terminalStreamBody is the response body over a terminal stream: each chunk
// the stream yields is written as it arrives, and an error chunk ends the
// body with that error. Closing it (the response ended or the client left)
// closes the stream, which cancels the work behind it.
type terminalStreamBody struct {
	stream  TerminalStream
	ctx     context.Context
	cancel  context.CancelFunc
	pending []byte
	err     error
	once    sync.Once
}

func (b *terminalStreamBody) Read(p []byte) (int, error) {
	for len(b.pending) == 0 {
		if b.err != nil {
			return 0, b.err
		}
		chunk, ok := b.stream.Next(b.ctx)
		if !ok {
			b.err = io.EOF
			return 0, io.EOF
		}
		if chunk.Err != nil {
			b.err = chunk.Err
			return 0, chunk.Err
		}
		b.pending = chunk.Bytes
	}
	count := copy(p, b.pending)
	b.pending = b.pending[count:]
	return count, nil
}

func (b *terminalStreamBody) Close() error {
	b.once.Do(func() {
		b.cancel()
		b.stream.Close()
	})
	return nil
}

// ndjsonResponse is a streaming response over a terminal stream; the stream is
// closed when the response ends or ctx (the request) does.
func ndjsonResponse(ctx context.Context, stream TerminalStream) *Response {
	// Compression can buffer progress and release an admission-owning chunk
	// before its contents reach the connection writer.
	response := NewResponse(http.StatusOK)
	response.Header.Set("Content-Type", "application/x-ndjson")
	response.Header.Set("Content-Encoding", "identity")
	body := &terminalStreamBody{stream: stream}
	// A client that goes away ends the request context, which wakes the body
	// waiting for the stream: dropping the Rust response body is what ends the
	// work behind it.
	body.ctx, body.cancel = context.WithCancel(ctx)
	response.Body = body
	response.Stream = true
	response.AbortOnReadError = true
	return response
}
