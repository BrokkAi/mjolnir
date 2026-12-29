// Port of mj-server/src/server/api/files.rs.

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"unicode"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// diff summarizes session changes or returns a patch for the requested paths
// (`GET /api/v1/sessions/{session_id}/diff`). Extractors: Path<String>,
// Query<Vec<(String, String)>> (ExtractQueryPairs, read into DiffOptions).
func diff(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("session_id")
	pairs, err := ExtractQueryPairs(r)
	if err != nil {
		return nil, err
	}
	// Scalar options may appear once. A path is accumulated for every
	// occurrence, including empty values so the worker can refuse them.
	var options DiffOptions
	var asJSON *bool
	for _, pair := range pairs {
		key, value := pair[0], pair[1]
		switch {
		case key == "base" && options.Base == nil:
			base := value
			options.Base = &base
		case key == "json" && asJSON == nil:
			// `bool::from_str` accepts exactly these two spellings.
			if value != "true" && value != "false" {
				return nil, ApiFailureBadRequestf("json must be true or false")
			}
			parsed := value == "true"
			asJSON = &parsed
		case key == "path":
			options.Paths = append(options.Paths, value)
		default:
			return nil, ApiFailureBadRequestf("unknown or repeated diff option %s", core.RustDebugString(key))
		}
	}
	options.JSON = asJSON != nil && *asJSON
	backend, err := backend(state)
	if err != nil {
		return nil, err
	}
	answered, err := backend.Diff(ctx, sessionID, options, loopbackAuthenticated(state, r.Header))
	if err != nil {
		return nil, exportFailure(ctx, err)
	}
	if answered.Failed {
		return nil, ApiFailureUnavailablef("the controller could not read that session's changes")
	}
	diff := answered.Value
	if options.JSON {
		var details checkpoint.SessionDiff
		if err := core.SerdeDecodeStruct([]byte(diff), &details, false); err != nil {
			return nil, fmt.Errorf("decode session diff metadata: %w", err)
		}
		return JSONResponse(http.StatusOK, details), nil
	}
	return BytesResponse(http.StatusOK, "text/x-diff; charset=utf-8", []byte(diff)), nil
}

// validateSessionFilePath rejects a path a file injection can never resolve,
// before it costs a round trip to the target.
//
// An absolute path is always a mistake worth naming here. A `..` is not: it
// is how a multi-repo bundle names a sibling repository, now that a path
// resolves in the directory the agent runs in rather than at the workspace
// root (#1079). How far `..` may climb depends on the session's layout, which
// only the daemon holds, so that is refused there and answers 409.
func validateSessionFilePath(path string) error {
	rooted := strings.HasPrefix(path, "/") || filepath.Separator == '\\' && strings.HasPrefix(path, `\`)
	if path == "" || rooted || filepath.IsAbs(path) || filepath.VolumeName(path) != "" {
		return ApiFailureBadRequestf("path must be relative to the directory the session's agent runs in")
	}
	return nil
}

// WriteFileQuery is the query of the file injection: one file from the
// session's workspace, as bytes.
//
// The path is checked here as well as on the target: a caller that spells an
// absolute or escaping path has made a mistake worth naming, and there is no
// reason to spend a round trip to the target discovering it.
type WriteFileQuery struct {
	Path      string `json:"path"`
	Overwrite bool   `json:"overwrite" serde:"default"`
}

// WriteFileResponse is what `PUT /sessions/{id}/files` answers.
type WriteFileResponse struct {
	Path  string `json:"path"`
	Bytes uint64 `json:"bytes"`
}

// uploadChannelCapacity bounds the unread chunks of an upload.
const uploadChannelCapacity = 8

// uploadChannel is the bounded queue between the request body (the
// producer, on the request goroutine) and the blocking reader the target
// pipe drains. It bounds unread chunks to uploadChannelCapacity so a fast
// HTTP client cannot outrun a slow target pipe. mu guards the queue state;
// readable is signalled when a chunk, EOF, an error or an abort arrives.
type uploadChannel struct {
	mu           sync.Mutex
	chunks       [][]byte
	eof          bool
	err          *string
	producerGone bool
	aborted      bool
	readable     *sync.Cond
	// space holds one token per unread chunk (tokio's Semaphore of
	// uploadChannelCapacity permits: a producer takes a permit by sending a
	// token and the reader returns it by receiving one); abortedCh is closed
	// by abort, which wakes a producer blocked for room (closing a Semaphore).
	space     chan struct{}
	abortedCh chan struct{}
	abortOnce sync.Once
	// free holds the buffers the reader has drained, for the producer to
	// fill again, so an upload reuses a fixed set of buffers instead of
	// allocating one per chunk. At most uploadChannelCapacity are queued,
	// one is being drained and one filled.
	free chan []byte
}

func newUploadChannel() *uploadChannel {
	channel := &uploadChannel{
		chunks:    make([][]byte, 0, uploadChannelCapacity),
		space:     make(chan struct{}, uploadChannelCapacity),
		abortedCh: make(chan struct{}),
		free:      make(chan []byte, uploadChannelCapacity+2),
	}
	channel.readable = sync.NewCond(&channel.mu)
	return channel
}

// abort wakes a blocked producer and reader and ends the upload.
func (c *uploadChannel) abort() {
	c.mu.Lock()
	c.aborted = true
	c.chunks = nil
	c.readable.Broadcast()
	c.mu.Unlock()
	c.abortOnce.Do(func() { close(c.abortedCh) })
}

// buffer is an uploadChunkBytes buffer to fill: a drained one when there is
// one, a new one otherwise.
func (c *uploadChannel) buffer() []byte {
	select {
	case buffer := <-c.free:
		return buffer
	default:
		return make([]byte, uploadChunkBytes)
	}
}

// recycle hands a drained buffer back for the producer to fill again.
func (c *uploadChannel) recycle(buffer []byte) {
	select {
	case c.free <- buffer[:cap(buffer)]:
	default:
	}
}

// uploadProducer is the producing end: it pushes chunks and finishes with EOF
// or an error. Closing it unfinished marks the producer gone.
type uploadProducer struct {
	channel   *uploadChannel
	completed bool
}

func newUploadProducer(channel *uploadChannel) *uploadProducer {
	return &uploadProducer{channel: channel}
}

// push queues a chunk, waiting for room; false when the upload was aborted.
func (p *uploadProducer) push(ctx context.Context, chunk []byte) bool {
	select {
	case p.channel.space <- struct{}{}:
	case <-p.channel.abortedCh:
		return false
	case <-ctx.Done():
		return false
	}
	p.channel.mu.Lock()
	defer p.channel.mu.Unlock()
	if p.channel.aborted {
		return false
	}
	p.channel.chunks = append(p.channel.chunks, chunk)
	p.channel.readable.Signal()
	return true
}

func (p *uploadProducer) finishEOF() {
	p.completed = true
	p.channel.mu.Lock()
	defer p.channel.mu.Unlock()
	p.channel.eof = true
	p.channel.readable.Broadcast()
}

func (p *uploadProducer) finishError(message string) {
	p.completed = true
	p.channel.mu.Lock()
	defer p.channel.mu.Unlock()
	p.channel.err = &message
	p.channel.readable.Broadcast()
}

// Close is Rust's Drop: an unfinished producer is marked gone.
func (p *uploadProducer) Close() {
	if p.completed {
		return
	}
	p.channel.mu.Lock()
	defer p.channel.mu.Unlock()
	p.channel.producerGone = true
	p.channel.readable.Broadcast()
}

// errUploadInterrupted is the read error of an aborted upload (Rust's
// `ErrorKind::Interrupted`, "upload cancelled"): the consumer finished or was
// cancelled while the reader waited.
var errUploadInterrupted = errors.New("upload cancelled")

// errUploadClosedEarly is the read error of an upload whose producer went
// away before EOF (Rust's `ErrorKind::UnexpectedEof`).
var errUploadClosedEarly error = uploadClosedEarlyError{}

type uploadClosedEarlyError struct{}

func (uploadClosedEarlyError) Error() string { return "upload stream closed before EOF" }

// Is makes the error an unexpected EOF, as Rust's kind says.
func (uploadClosedEarlyError) Is(target error) bool { return target == io.ErrUnexpectedEOF }

// uploadBodyError is the read error of an upload whose request body failed
// (Rust's `ErrorKind::BrokenPipe`): the message the producer recorded.
type uploadBodyError struct{ message string }

func (e uploadBodyError) Error() string { return e.message }

// Is makes the error a broken pipe, as Rust's kind says.
func (uploadBodyError) Is(target error) bool { return target == io.ErrClosedPipe }

// uploadChannelReader is the consuming end, a blocking io.Reader.
type uploadChannelReader struct {
	channel *uploadChannel
	// buffer is the chunk being drained and current its unread rest; the
	// buffer goes back to the channel once current is empty.
	buffer   []byte
	current  []byte
	finished bool
}

func newUploadChannelReader(channel *uploadChannel) *uploadChannelReader {
	return &uploadChannelReader{channel: channel}
}

// Read blocks until a chunk, EOF, an error or an abort.
func (r *uploadChannelReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if r.finished {
		return 0, io.EOF
	}
	c := r.channel
	for len(r.current) == 0 {
		c.mu.Lock()
		for {
			if c.aborted {
				c.mu.Unlock()
				r.finished = true
				return 0, errUploadInterrupted
			}
			if c.err != nil {
				message := *c.err
				c.mu.Unlock()
				r.finished = true
				return 0, uploadBodyError{message: message}
			}
			if c.producerGone {
				c.mu.Unlock()
				r.finished = true
				return 0, errUploadClosedEarly
			}
			if len(c.chunks) > 0 {
				chunk := c.chunks[0]
				c.chunks[0] = nil
				c.chunks = c.chunks[1:]
				c.mu.Unlock()
				<-c.space
				if len(chunk) > 0 {
					r.buffer, r.current = chunk, chunk
					break
				}
				c.recycle(chunk)
				c.mu.Lock()
				continue
			}
			if c.eof {
				c.mu.Unlock()
				r.finished = true
				return 0, io.EOF
			}
			c.readable.Wait()
		}
	}
	count := copy(p, r.current)
	r.current = r.current[count:]
	if len(r.current) == 0 {
		c.recycle(r.buffer)
		r.buffer = nil
	}
	return count, nil
}

// Close is Rust's Drop: it aborts the channel.
func (r *uploadChannelReader) Close() error {
	r.channel.abort()
	return nil
}

// writeFile is `PUT /api/v1/sessions/{session_id}/files`. Extractors:
// Path<String>, Query<WriteFileQuery>, HeaderMap, the streaming request body.
func writeFile(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("session_id")
	query, err := ExtractQuery[WriteFileQuery](r, false)
	if err != nil {
		return nil, err
	}
	if err := validateSessionFilePath(query.Path); err != nil {
		return nil, err
	}
	var expectedLen *uint64
	if values := r.Header.Values("Content-Length"); len(values) > 0 {
		length, ok := parseContentLength(values[0])
		if !ok {
			return nil, ApiFailureBadRequestf("invalid Content-Length header")
		}
		expectedLen = &length
	}
	{
		snapshot := state.snapshotRx.Borrow()
		_, session, err := sessionView(state, &snapshot, sessionID)
		if err != nil {
			return nil, err
		}
		if !session.IsIdle || session.Lifecycle != sessionruntime.ViewerLifecycleCategoryLive {
			return nil, ApiFailureConflictf("session must be live and idle for file injection")
		}
	}
	backend, err := backend(state)
	if err != nil {
		return nil, err
	}
	channel := newUploadChannel()
	upload := NewUploadBody(newUploadChannelReader(channel), channel.abort)
	// The pump moves the request body into the channel while the backend
	// drains it. The backend finishing first (an early refusal, a failure)
	// ends the pump: aborting the channel is the Drop of the reader that
	// the backend's end of the upload would be in Rust.
	go pumpUpload(ctx, r.Body, newUploadProducer(channel))
	written, err := backend.WriteFile(ctx, sessionID, query.Path, upload, expectedLen, query.Overwrite, loopbackAuthenticated(state, r.Header))
	channel.abort()
	if err != nil {
		return nil, exportFailure(ctx, err)
	}
	if written.Failed {
		return nil, ApiFailureUnavailablef("the controller could not write that file")
	}
	return JSONResponse(http.StatusOK, WriteFileResponse{Path: query.Path, Bytes: written.Value}), nil
}

// uploadChunkBytes is the size of one read of the request body. It is an I/O
// chunk, not a transfer size limit: uploadChannelCapacity of them are queued
// at most.
const uploadChunkBytes = 64 * 1024

// pumpUpload moves the request body into the producer: every chunk, then EOF
// or the failure that ended the body. It stops when the channel is aborted.
func pumpUpload(ctx context.Context, body io.Reader, producer *uploadProducer) {
	defer producer.Close()
	if body == nil {
		producer.finishEOF()
		return
	}
	for {
		chunk := producer.channel.buffer()
		count, err := body.Read(chunk)
		if count > 0 && !producer.push(ctx, chunk[:count]) {
			return
		}
		if err == io.EOF {
			producer.finishEOF()
			return
		}
		if err != nil {
			producer.finishError(fmt.Sprintf("read upload body: %v", err))
			return
		}
	}
}

// parseContentLength is Rust's `to_str` and `trim().parse::<u64>()` of the
// header: visible ASCII only, surrounding whitespace ignored, digits with an
// optional leading `+`.
func parseContentLength(value string) (uint64, bool) {
	for i := 0; i < len(value); i++ {
		if b := value[i]; b != '\t' && (b < 32 || b >= 127) {
			return 0, false
		}
	}
	text := strings.TrimFunc(value, unicode.IsSpace)
	text = strings.TrimPrefix(text, "+")
	if text == "" || text[0] == '+' || text[0] == '-' {
		return 0, false
	}
	length, err := strconv.ParseUint(text, 10, 64)
	return length, err == nil
}

// exportFailure is `From<ExportError> for ApiFailure`: a refused export
// answers 409 with its reason (requestFailure), a failed one is the failure
// it wraps.
func exportFailure(ctx context.Context, err error) error {
	var failed ExportErrorFailed
	if errors.As(err, &failed) {
		err = failed.Err
	}
	return ApiFailureFromError(ctx, err)
}

// elicitations is `GET /api/v1/sessions/{session_id}/elicitations`: the
// session's pending form questions. Extractors: Path<String>.
func elicitations(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	snapshot := state.snapshotRx.Borrow()
	_, session, err := sessionView(state, &snapshot, r.PathValue("session_id"))
	if err != nil {
		return nil, err
	}
	return JSONResponse(http.StatusOK, emptyCollection(v1Elicitations(core.ElicitationsIn(session.PendingElicitations, requestLocalizer(ctx))))), nil
}

// respondElicitation is `POST
// /api/v1/sessions/{session_id}/elicitations/{elicitation_id}`. Extractors:
// Path<(String, String)>, Json<core.ElicitationResponse>.
func respondElicitation(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	response, err := ExtractJSON[core.ElicitationResponse](r, false)
	if err != nil {
		return nil, err
	}
	return sendAction(ctx, state, ControllerActionRespondElicitation{
		SessionID:     r.PathValue("session_id"),
		ElicitationID: r.PathValue("elicitation_id"),
		Response:      response,
	})
}

// fetchedBodyChunkBytes is the size of one read of a fetched payload. It is an
// I/O chunk, not a transfer size limit.
const fetchedBodyChunkBytes = 64 * 1024

// errFetchedDeliveryAborted fails a fetched payload that the daemon's
// shutdown interrupted: EOF means the whole artifact was delivered, so an
// interrupted stream must fail even if compression removes Content-Length.
var errFetchedDeliveryAborted = errors.New("daemon stopped during fetched payload delivery")

// fetchedBody streams a fetched payload and owns it: closing the body (the
// response ended or the client left) closes the payload file, as dropping the
// last clone of a Rust FetchedPath does.
type fetchedBody struct {
	fetched  *checkpoint.FetchedPath
	reader   io.Reader
	shutdown context.Context
	once     sync.Once
}

func (b *fetchedBody) Read(p []byte) (int, error) {
	if b.shutdown != nil && b.shutdown.Err() != nil {
		return 0, errFetchedDeliveryAborted
	}
	if len(p) > fetchedBodyChunkBytes {
		p = p[:fetchedBodyChunkBytes]
	}
	return b.reader.Read(p)
}

func (b *fetchedBody) Close() error {
	var err error
	b.once.Do(func() { err = b.fetched.Close() })
	return err
}

// handoffUnavailable is the failure of a repeatable read that a shutdown
// interrupted: 503 with the handoff code, so the client may reconnect and
// repeat it.
func handoffUnavailable(format l10n.Text, args ...any) func() error {
	return func() error {
		code := DaemonHandoffCode
		return ApiFailureUnavailablef(format, args...).WithCode(&code)
	}
}

// untilShutdown runs work under a context that ends with the request or with
// the daemon's shutdown. When the shutdown ended it, onShutdown is the
// answer, and work has returned by then: cancelling its context is how the
// Rust future is dropped.
func untilShutdown[T any](ctx context.Context, state *serverState, onShutdown func() error, work func(ctx context.Context) (T, error)) (T, error) {
	var zero T
	shutdown := state.shutdown
	if shutdown == nil {
		shutdown = context.Background()
	}
	if shutdown.Err() != nil {
		return zero, onShutdown()
	}
	workCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(shutdown, cancel)
	defer stop()
	value, err := work(workCtx)
	if err != nil && shutdown.Err() != nil {
		return zero, onShutdown()
	}
	return value, err
}

// UnmarshalJSON reads one of the three kinds, as serde does.
func (k *ExportKind) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return err
	}
	switch kind := ExportKind(text); kind {
	case ExportKindPatch, ExportKindBranch, ExportKindBundle:
		*k = kind
		return nil
	}
	return serdeUnknownVariantError(text, []string{"patch", "branch", "bundle"})
}

// FetchedPathHeader is the response header naming where a fetched path
// resolved on the target. It is form-urlencoded, because a path need not be
// valid header text.
const FetchedPathHeader = "x-mj-fetched-path"

// FetchedOSHeader is the response header naming the operating system of the
// target that FetchedPathHeader's path is on, `posix` or `windows`. A daemon
// that predates it sends none, which a client reads as `posix`.
const FetchedOSHeader = "x-mj-fetched-os"

// DecodeFetchedPath is the target path a FetchedPathHeader value names, or
// false when it names none.
//
// The value is one form-urlencoded token with no `=` or `&` left in it, so
// it parses as a single key.
func DecodeFetchedPath(value []byte) (string, bool) {
	// url::form_urlencoded::parse: `&`-separated sequences, empty ones
	// skipped, each a name and an optional `=`-separated value.
	for _, sequence := range strings.Split(string(value), "&") {
		if sequence == "" {
			continue
		}
		name, _, _ := strings.Cut(sequence, "=")
		path := formDecodeBytes(name)
		return path, path != ""
	}
	return "", false
}

// readFile reads a file as bytes, a directory as a zip archive, or with
// `list=true` a JSON listing of either, from the session's target
// (`GET /api/v1/sessions/{session_id}/files`).
//
// A relative path resolves in the directory the agent runs in. An absolute
// one is taken as the target spells it. The target accepts either only inside
// the session's workspace, its sub-agent report root or its temporary
// directory, after resolving symlinks. Extractors: Path<String>,
// Query<FileQuery>.
func readFile(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("session_id")
	query, err := ExtractQuery[FileQuery](r, false)
	if err != nil {
		return nil, err
	}
	backend, err := backend(state)
	if err != nil {
		return nil, err
	}
	// A path is bytes. The query decoder makes text of them.
	path := query.Path
	for _, pair := range splitFormPairs(r.URL.RawQuery) {
		if formDecode(pair[0]) == "path" {
			path = formDecodeBytes(pair[1])
		}
	}
	if path == "" || strings.ContainsRune(path, 0) {
		return nil, ApiFailureBadRequestf("path must name a file or directory on the session's target")
	}
	mode := checkpoint.FetchMode{List: query.List, Sort: query.Sort, Offset: query.Offset, Limit: query.Limit, Keep: query.Keep}
	if reason := mode.InvalidReason(); !reason.IsZero() {
		return nil, NewApiFailureMsg(http.StatusBadRequest, reason)
	}
	// A manual restart also interrupts a repeatable read. Tell the client it
	// may reconnect even when this is not an automatic upgrade.
	direct := loopbackAuthenticated(state, r.Header)
	read, err := untilShutdown(ctx, state, handoffUnavailable("the daemon stopped during fetch; reconnect and retry the download"),
		func(ctx context.Context) (InnerResult[checkpoint.FetchedPath, PreflightFailureController], error) {
			return backend.ReadFile(ctx, sessionID, path, mode, direct)
		})
	if err != nil {
		return nil, exportFailure(ctx, err)
	}
	if read.Failed {
		return nil, ApiFailureUnavailablef("the controller could not read that path")
	}
	fetched := read.Value
	var contentType string
	switch fetched.Kind {
	case checkpoint.FetchedKindFile:
		contentType = "application/octet-stream"
	case checkpoint.FetchedKindDirectory:
		contentType = "application/zip"
	case checkpoint.FetchedKindListing:
		contentType = "application/json"
	}
	response := NewResponse(http.StatusOK)
	response.Header.Set("Content-Type", contentType)
	response.Header.Set("Content-Length", strconv.FormatUint(fetched.Len(), 10))
	response.Header.Set(FetchedPathHeader, core.FormURLEncode(fetched.Path))
	fetchedOS, _ := fetched.SourceOS.MarshalText() //nolint:errcheck // SshHostOs.MarshalText never fails
	response.Header.Set(FetchedOSHeader, string(fetchedOS))
	response.Body = &fetchedBody{fetched: &fetched, reader: fetched.Reader(), shutdown: state.shutdown}
	response.AbortOnReadError = true
	return response, nil
}

// export gets the session's work out, in whichever form the caller asked for
// (`POST /api/v1/sessions/{session_id}/export`). Extractors: Path<String>,
// Json<ExportRequest>.
func export(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("session_id")
	request, err := ExtractJSON[ExportRequest](r, false)
	if err != nil {
		return nil, err
	}
	backend, err := backend(state)
	if err != nil {
		return nil, err
	}
	direct := loopbackAuthenticated(state, r.Header)
	switch request.Kind {
	case ExportKindPatch:
		// A patch is a repeatable read, and a stopped session's can take
		// minutes to rebuild. Cancelling its context stops its Git work, so a
		// shutdown or handoff is not held up behind it; the client retries.
		// Like a fetch, tell the client it may reconnect and repeat the read
		// even when this is a manual restart.
		exported, err := untilShutdown(ctx, state, handoffUnavailable("the daemon stopped during the patch export; reconnect and retry"),
			func(ctx context.Context) (InnerResult[ExportPatch, PreflightFailureController], error) {
				return backend.ExportPatch(ctx, sessionID, direct)
			})
		if err != nil {
			return nil, exportFailure(ctx, err)
		}
		if exported.Failed {
			return nil, ApiFailureUnavailablef("the controller could not export that session's patch")
		}
		patch := exported.Value
		// Git writes the patch bytes as they are in the files, so no charset
		// is claimed for them.
		response := BytesResponse(http.StatusOK, "text/x-diff", patch.Bytes)
		setExportNotice(ctx, response, patch.RecoveryNotice, patch.Notice)
		return response, nil
	case ExportKindBranch:
		var branch string
		if request.Branch != nil {
			branch = strings.TrimFunc(*request.Branch, unicode.IsSpace)
		}
		if branch == "" {
			return nil, ApiFailureBadRequestf("a branch export needs a branch name")
		}
		pushed, err := backend.PushBranch(ctx, sessionID, branch, direct)
		if err != nil {
			return nil, exportFailure(ctx, err)
		}
		if pushed.Failed {
			return nil, ApiFailureUnavailablef("the controller could not push that branch")
		}
		return JSONResponse(http.StatusOK, pushed.Value), nil
	case ExportKindBundle:
		// Like a patch, a bundle is a repeatable read that can take minutes to
		// build from a stopped session's checkpoint.
		bundled, err := untilShutdown(ctx, state, handoffUnavailable("the daemon stopped during the bundle export; reconnect and retry"),
			func(ctx context.Context) (InnerResult[BundleExport, PreflightFailureController], error) {
				return backend.Bundle(ctx, sessionID, direct)
			})
		if err != nil {
			return nil, exportFailure(ctx, err)
		}
		if bundled.Failed {
			return nil, ApiFailureUnavailablef("the controller could not make a git bundle of that session")
		}
		bundle := bundled.Value
		// The filename reaches a header, so keep it to characters that cannot
		// end the quoted string or split the response.
		filename := strings.Map(func(character rune) rune {
			switch {
			case 'A' <= character && character <= 'Z', 'a' <= character && character <= 'z',
				'0' <= character && character <= '9', character == '.', character == '-', character == '_':
				return character
			}
			return '-'
		}, fmt.Sprintf("%s-%s.bundle", sessionID, bundle.Repository))
		response := BytesResponse(http.StatusOK, "application/octet-stream", bundle.Bytes)
		setExportNotice(ctx, response, bundle.RecoveryNotice, nil)
		response.Header.Set("Content-Disposition", fmt.Sprintf("attachment; filename=\"%s\"", filename))
		return response, nil
	}
	return nil, ApiFailureBadRequestf("unknown export kind %s", core.RustDebugString(string(request.Kind)))
}

func setExportNotice(ctx context.Context, response *Response, recovery l10n.Message, base *string) {
	line := recovery.In(requestLocalizer(ctx))
	if base != nil {
		// Keep the saved-HEAD notice restricted to one line of visible ASCII.
		if line != "" {
			line += " "
		}
		line += strings.Map(func(r rune) rune {
			if r >= ' ' && r < 0x7f {
				return r
			}
			return '?'
		}, *base)
	}
	if line != "" {
		response.Header.Set(ExportNoticeHeader, mime.QEncoding.Encode("utf-8", line))
	}
}
