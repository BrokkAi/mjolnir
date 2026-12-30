// Port of mj-client/src/http/terminal_operations.rs.

package client

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"sync"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

type SessionCommandRequest struct {
	CommandID      string            `json:"command_id"`
	Command        core.RelayCommand `json:"command"`
	InheritedDraft *string           `json:"inherited_draft"`
}

func (v SessionCommandRequest) MarshalJSON() ([]byte, error) {
	type plain SessionCommandRequest
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *SessionCommandRequest) UnmarshalJSON(data []byte) error {
	type plain SessionCommandRequest
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

type StartupPromptRequest struct {
	CommandID           string                   `json:"command_id"`
	Text                string                   `json:"text"`
	Prompt              []acpschema.ContentBlock `json:"prompt"`
	EncodedDraft        string                   `json:"encoded_draft"`
	MoveOperationID     *string                  `json:"move_operation_id"`
	InheritedDraft      *string                  `json:"inherited_draft"`
	DismissPriorityItem *string                  `json:"dismiss_priority_item,omitempty"`
}

func (v StartupPromptRequest) MarshalJSON() ([]byte, error) {
	type plain StartupPromptRequest
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *StartupPromptRequest) UnmarshalJSON(data []byte) error {
	type plain StartupPromptRequest
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

type StartupPromptOutcomesRequest struct {
	CommandIDs []string `json:"command_ids"`
}

func (v StartupPromptOutcomesRequest) MarshalJSON() ([]byte, error) {
	type plain StartupPromptOutcomesRequest
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *StartupPromptOutcomesRequest) UnmarshalJSON(data []byte) error {
	type plain StartupPromptOutcomesRequest
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

type AbandonedPromptRequest struct {
	BundleID string `json:"bundle_id"`
	Text     string `json:"text"`
}

func (v *AbandonedPromptRequest) UnmarshalJSON(data []byte) error {
	type plain AbandonedPromptRequest
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

type SuspendPreflightRequest struct {
	DryRun            bool `json:"dry_run"`
	WithoutCheckpoint bool `json:"without_checkpoint"`
	HistoryOnly       bool `json:"history_only" serde:"default"`
}

func (v *SuspendPreflightRequest) UnmarshalJSON(data []byte) error {
	type plain SuspendPreflightRequest
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

type RestartSessionRequest struct {
	AcknowledgeContainerRecreation bool `json:"acknowledge_container_recreation"`
}

func (v *RestartSessionRequest) UnmarshalJSON(data []byte) error {
	type plain RestartSessionRequest
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

// CancelMoveRequest names the exact Move a move-scoped cancel may stop. The
// daemon refuses a stale operation id instead of cancelling whatever owns
// the session now. Unknown fields are refused.
type CancelMoveRequest struct {
	OperationID *string `json:"operation_id,omitempty"`
}

func (v *CancelMoveRequest) UnmarshalJSON(data []byte) error {
	type plain CancelMoveRequest
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), true)
}

type MoveSourcesRequest struct {
	CleanupOperationID *string `json:"cleanup_operation_id"`
}

func (v *MoveSourcesRequest) UnmarshalJSON(data []byte) error {
	type plain MoveSourcesRequest
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

type ImportSessionMetadata struct {
	Session core.SessionRecord `json:"session"`
	// Bundle is the project the import synthesized or remapped, saved with
	// the session. It is nil when the session uses a project the daemon
	// already has and must still have when the session is recorded.
	Bundle *ImportedBundle `json:"bundle"`
}

func (v ImportSessionMetadata) MarshalJSON() ([]byte, error) {
	type plain ImportSessionMetadata
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *ImportSessionMetadata) UnmarshalJSON(data []byte) error {
	type plain ImportSessionMetadata
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

// LifecycleCompletion is how an accepted lifecycle operation ended.
// Adjacently tagged by "outcome" with its value under "value", in
// snake_case. A sealed interface over LifecycleCompletionDone,
// LifecycleCompletionMoveOutcome, LifecycleCompletionLifecycleFailed and
// LifecycleCompletionLifecycleObservationUnavailable.
//
//sumtype:decl
type LifecycleCompletion interface {
	isLifecycleCompletion()
}

type LifecycleCompletionDone struct{}

type LifecycleCompletionMoveOutcome struct {
	Outcome core.MoveOutcome
}

type LifecycleCompletionLifecycleFailed struct {
	Detail string `json:"value"`
	Code   string `json:"code,omitempty"`
}

type LifecycleCompletionLifecycleObservationUnavailable struct {
	Receipt LifecycleReceipt
}

func (LifecycleCompletionDone) isLifecycleCompletion()                            {}
func (LifecycleCompletionMoveOutcome) isLifecycleCompletion()                     {}
func (LifecycleCompletionLifecycleFailed) isLifecycleCompletion()                 {}
func (LifecycleCompletionLifecycleObservationUnavailable) isLifecycleCompletion() {}

func (LifecycleCompletionDone) MarshalJSON() ([]byte, error) {
	return wiretypes.DaemonAdjacentJSON("outcome", "value", "done", nil)
}

func (v LifecycleCompletionMoveOutcome) MarshalJSON() ([]byte, error) {
	return wiretypes.DaemonAdjacentValue("outcome", "value", "move_outcome", v.Outcome)
}

func (v LifecycleCompletionLifecycleFailed) MarshalJSON() ([]byte, error) {
	type fields LifecycleCompletionLifecycleFailed
	return wiretypes.DaemonInternalJSON("outcome", "lifecycle_failed", fields(v))
}

func (v LifecycleCompletionLifecycleObservationUnavailable) MarshalJSON() ([]byte, error) {
	return wiretypes.DaemonAdjacentValue("outcome", "value", "lifecycle_observation_unavailable", v.Receipt)
}

// UnmarshalLifecycleCompletionJSON decodes a LifecycleCompletion by its
// "outcome" tag, with its value under "value".
func UnmarshalLifecycleCompletionJSON(data []byte) (LifecycleCompletion, error) {
	name, body, err := wiretypes.DaemonSplitAdjacent(data, "outcome", "value")
	if err != nil {
		return nil, err
	}
	switch name {
	case "done":
		return LifecycleCompletionDone{}, nil
	case "move_outcome":
		var v LifecycleCompletionMoveOutcome
		if err := wiretypes.DaemonDecodeRequired(body, "value", &v.Outcome); err != nil {
			return nil, err
		}
		return v, nil
	case "lifecycle_failed":
		var v LifecycleCompletionLifecycleFailed
		if err := wiretypes.DaemonDecodeStruct(data, &v, false); err != nil {
			return nil, err
		}
		return v, nil
	case "lifecycle_observation_unavailable":
		var v LifecycleCompletionLifecycleObservationUnavailable
		if err := wiretypes.DaemonDecodeRequired(body, "value", &v.Receipt); err != nil {
			return nil, err
		}
		return v, nil
	}
	return nil, wiretypes.DaemonUnknownVariant(name, []string{"done", "move_outcome", "lifecycle_failed", "lifecycle_observation_unavailable"})
}

// lifecycleCompletionBody decodes a LifecycleCompletion response body.
type lifecycleCompletionBody struct {
	completion LifecycleCompletion
}

func (v *lifecycleCompletionBody) UnmarshalJSON(data []byte) error {
	completion, err := UnmarshalLifecycleCompletionJSON(data)
	v.completion = completion
	return err
}

// startupPromptOutcomesBody decodes a map of StartupPromptOutcome.
type startupPromptOutcomesBody struct {
	outcomes map[string]wiretypes.StartupPromptOutcome
}

func (v *startupPromptOutcomesBody) UnmarshalJSON(data []byte) error {
	return wiretypes.DaemonDecodeValue(data, &v.outcomes)
}

type TranscriptionProfile struct {
	PreferredProfile string `json:"preferred_profile"`
}

func (v *TranscriptionProfile) UnmarshalJSON(data []byte) error {
	type plain TranscriptionProfile
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

// TranscriptionStatus is what would transcribe a recording now.
type TranscriptionStatus struct {
	// Backend is one of the TranscriptionBackend values.
	Backend string `json:"backend"`
	// LocalEngine is one of the LocalSpeechEngine values when Backend is the
	// local engine, and empty otherwise.
	LocalEngine string `json:"local_engine"`
	// DownloadBytes is what the first local transcription downloads, while
	// the engine is not installed.
	DownloadBytes uint64 `json:"download_bytes"`
	// Reason says why nothing can transcribe, when Backend is none.
	Reason string `json:"reason"`
}

const (
	// TranscriptionBackendChatGPT is a Codex profile's ChatGPT login.
	TranscriptionBackendChatGPT = "chatgpt"
	// TranscriptionBackendOpenAIKey is a Codex profile's OpenAI API key.
	TranscriptionBackendOpenAIKey = "openai_api_key"
	// TranscriptionBackendLocal is the speech engine on the daemon's machine.
	TranscriptionBackendLocal = "local"
	// TranscriptionBackendNone is a daemon that cannot transcribe.
	TranscriptionBackendNone = "none"

	LocalSpeechEngineInstalled  = "installed"
	LocalSpeechEngineInstalling = "installing"
	// LocalSpeechEngineMissing: the next transcription downloads it.
	LocalSpeechEngineMissing = "missing"
)

type TranscriptionResponse struct {
	Text string `json:"text"`
}

func (v *TranscriptionResponse) UnmarshalJSON(data []byte) error {
	type plain TranscriptionResponse
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

const StartupPromptIdentityConflictCode = "startup_prompt_identity_conflict"

func (c *HttpDaemonClient) InterruptAll(ctx context.Context, sessionID string) (InterruptAllResult, error) {
	path, err := sessionPath(sessionID, "/interrupt-all")
	if err != nil {
		return InterruptAllResult{}, err
	}
	return HttpPostEmpty[InterruptAllResult](ctx, c, path)
}

func (c *HttpDaemonClient) SubmitSessionCommand(ctx context.Context, sessionID string, request SessionCommandRequest) (uint64, error) {
	path, err := sessionPath(sessionID, "/commands")
	if err != nil {
		return 0, err
	}
	return HttpPostJSON[uint64](ctx, c, path, request)
}

func (c *HttpDaemonClient) QueueStartupPrompt(ctx context.Context, sessionID string, request StartupPromptRequest) error {
	path, err := sessionPath(sessionID, "/startup-prompts")
	if err != nil {
		return err
	}
	err = c.PostJSONNoContent(ctx, path, request)
	var failure *HttpApiError
	if errors.As(err, &failure) && failure.Status == http.StatusConflict &&
		failure.Code != nil && *failure.Code == StartupPromptIdentityConflictCode {
		return wiretypes.StartupPromptIdentityConflict{}
	}
	return err
}

func (c *HttpDaemonClient) WithdrawStartupPrompt(ctx context.Context, sessionID, commandID string) (bool, error) {
	segment, err := encodeSegment(commandID)
	if err != nil {
		return false, err
	}
	path, err := sessionPath(sessionID, "/startup-prompts/"+segment)
	if err != nil {
		return false, err
	}
	return HttpDeleteJSON[bool](ctx, c, path)
}

func (c *HttpDaemonClient) StartupPromptOutcomes(
	ctx context.Context,
	sessionID string,
	request StartupPromptOutcomesRequest,
) (map[string]wiretypes.StartupPromptOutcome, error) {
	path, err := sessionPath(sessionID, "/startup-prompts/outcomes")
	if err != nil {
		return nil, err
	}
	body, err := HttpPostJSON[startupPromptOutcomesBody](ctx, c, path, request)
	return body.outcomes, err
}

func (c *HttpDaemonClient) SyncSession(ctx context.Context, sessionID string) error {
	path, err := sessionPath(sessionID, "/sync")
	if err != nil {
		return err
	}
	return c.PostEmptyNoContent(ctx, path)
}

func (c *HttpDaemonClient) RespondElicitation(ctx context.Context, sessionID, elicitationID string, request core.ElicitationResponse) error {
	segment, err := encodeSegment(elicitationID)
	if err != nil {
		return err
	}
	path, err := sessionPath(sessionID, "/elicitations/"+segment+"/respond")
	if err != nil {
		return err
	}
	return c.PostJSONNoContent(ctx, path, request)
}

func (c *HttpDaemonClient) RecordAbandonedPrompt(ctx context.Context, sessionID string, request AbandonedPromptRequest) error {
	path, err := sessionPath(sessionID, "/abandoned-prompts")
	if err != nil {
		return err
	}
	return c.PostJSONNoContent(ctx, path, request)
}

func (c *HttpDaemonClient) StartSessionLifecycle(ctx context.Context, request SessionLifecycleRequest) (LifecycleReceipt, error) {
	return HttpPostJSON[LifecycleReceipt](ctx, c, "/api/v1/sessions/lifecycle/start", request)
}

func (c *HttpDaemonClient) WaitSessionLifecycle(ctx context.Context, request LifecycleReceipt) (LifecycleCompletion, error) {
	// The accepting daemon owns the receipt and its result.
	spec, err := jsonBody(http.MethodPost, "/api/v1/sessions/lifecycle/wait", request)
	if err != nil {
		return nil, err
	}
	body, err := httpJSON[lifecycleCompletionBody](ctx, c, spec, false)
	if err != nil {
		return nil, err
	}
	return body.completion, nil
}

// ListSessionFiles requests one page in name order (empty sort) or newest first.
func (c *HttpDaemonClient) ListSessionFiles(ctx context.Context, sessionID, path, sort string, keep bool, offset, limit uint64) (wiretypes.SessionListing, error) {
	endpoint, err := sessionPath(sessionID, "/files")
	if err != nil {
		return wiretypes.SessionListing{}, err
	}
	query := [][2]string{{"path", path}, {"list", "true"}, {"offset", strconv.FormatUint(offset, 10)}, {"limit", strconv.FormatUint(limit, 10)}}
	if sort != "" {
		query = append(query, [2]string{"sort", sort})
	}
	if keep {
		query = append(query, [2]string{"keep", "true"})
	}
	return HttpGetJSONQuery[wiretypes.SessionListing](ctx, c, endpoint, query)
}

func (c *HttpDaemonClient) SuspendPreflight(ctx context.Context, sessionID string, request SuspendPreflightRequest) (core.SuspendPreflight, error) {
	path, err := sessionPath(sessionID, "/lifecycle/suspend-preflight")
	if err != nil {
		return core.SuspendPreflight{}, err
	}
	return HttpPostJSON[core.SuspendPreflight](ctx, c, path, request)
}

func (c *HttpDaemonClient) ResolveSuspendBlockers(ctx context.Context, sessionID string) (core.ResolveSuspendBlockersResponse, error) {
	path, err := sessionPath(sessionID, "/suspend-resolve-blockers")
	if err != nil {
		return core.ResolveSuspendBlockersResponse{}, err
	}
	return HttpPostJSON[core.ResolveSuspendBlockersResponse](ctx, c, path, map[string]any{})
}

func (c *HttpDaemonClient) SuspendSessionWithConsent(ctx context.Context, sessionID string, request core.SuspendConsent) error {
	path, err := sessionPath(sessionID, "/lifecycle/suspend")
	if err != nil {
		return err
	}
	return c.PostJSONNoContent(ctx, path, request)
}

func (c *HttpDaemonClient) RestartSessionWithAck(ctx context.Context, sessionID string, request RestartSessionRequest) error {
	path, err := sessionPath(sessionID, "/lifecycle/restart")
	if err != nil {
		return err
	}
	return c.PostJSONNoContent(ctx, path, request)
}

func (c *HttpDaemonClient) StartCreateSession(ctx context.Context, request CreateSessionRequest) (RegisteredSession, error) {
	return HttpPostJSON[RegisteredSession](ctx, c, "/api/v1/sessions/create", request)
}

func (c *HttpDaemonClient) WaitCreateSession(ctx context.Context, sessionID string) error {
	path, err := sessionPath(sessionID, "/create/wait")
	if err != nil {
		return err
	}
	response, _, err := c.send(ctx, &httpRequest{method: http.MethodPost, path: path}, false)
	if err != nil {
		return terminalWaitError(err)
	}
	return response.Body.Close()
}

func (c *HttpDaemonClient) ResumeSession(ctx context.Context, request ResumeSessionRequest) error {
	path, err := sessionPath(request.SessionID, "/lifecycle/resume")
	if err != nil {
		return err
	}
	return c.PostJSONNoContent(ctx, path, request)
}

func (c *HttpDaemonClient) MoveSession(ctx context.Context, request core.MoveSessionRequest) (core.MoveOutcome, error) {
	return c.MoveSessionUntil(ctx, nil, request)
}

// MoveSessionUntil is MoveSession that stops sending the request again after
// an explicit handoff refusal once stop is done, and returns that refusal.
// ctx still bounds the wait for a Move the daemon accepted.
func (c *HttpDaemonClient) MoveSessionUntil(ctx, stop context.Context, request core.MoveSessionRequest) (core.MoveOutcome, error) {
	path, err := sessionPath(request.Preparation.Selection.SessionID, "/lifecycle/move")
	if err != nil {
		return core.MoveOutcome{}, err
	}
	spec, err := jsonBody(http.MethodPost, path, request)
	if err != nil {
		return core.MoveOutcome{}, err
	}
	spec.replayCtx = stop
	return httpJSON[core.MoveOutcome](ctx, c, spec, true)
}

func (c *HttpDaemonClient) MoveSources(ctx context.Context, sessionID string, request MoveSourcesRequest) ([]core.RetainedMoveSource, error) {
	path, err := sessionPath(sessionID, "/move-sources")
	if err != nil {
		return nil, err
	}
	return HttpPostJSON[[]core.RetainedMoveSource](ctx, c, path, request)
}

func (c *HttpDaemonClient) DestroyStoppedSession(ctx context.Context, sessionID string) error {
	path, err := sessionPath(sessionID, "/lifecycle/destroy-stopped")
	if err != nil {
		return err
	}
	return c.PostEmptyNoContent(ctx, path)
}

func (c *HttpDaemonClient) ForceDestroySession(ctx context.Context, sessionID string) error {
	path, err := sessionPath(sessionID, "/lifecycle/force-destroy")
	if err != nil {
		return err
	}
	return c.PostEmptyNoContent(ctx, path)
}

func (c *HttpDaemonClient) CancelLifecycle(ctx context.Context, sessionID string) error {
	path, err := sessionPath(sessionID, "/lifecycle/cancel")
	if err != nil {
		return err
	}
	return c.PostEmptyNoContent(ctx, path)
}

// CancelMove cancels only a Move. A dedicated endpoint makes an older
// daemon fail visibly with 404 instead of ignoring the scope and cancelling
// whatever unrelated lifecycle happens to be running.
func (c *HttpDaemonClient) CancelMove(ctx context.Context, sessionID string, operationID *string) error {
	path, err := sessionPath(sessionID, "/move/cancel")
	if err != nil {
		return err
	}
	if operationID != nil {
		return c.PostJSONNoContent(ctx, path, &CancelMoveRequest{OperationID: operationID})
	}
	return c.PostEmptyNoContent(ctx, path)
}

func (c *HttpDaemonClient) TranscriptionAvailable(ctx context.Context, preferredProfile string) (bool, error) {
	return HttpGetJSONQuery[bool](ctx, c, "/api/v1/audio/transcription-available",
		[][2]string{{"preferred_profile", preferredProfile}})
}

func (c *HttpDaemonClient) TranscribeAudio(ctx context.Context, preferredProfile string, audio []byte) (string, error) {
	if audio == nil {
		audio = []byte{}
	}
	response, err := httpJSON[TranscriptionResponse](ctx, c, &httpRequest{
		method:      http.MethodPost,
		path:        "/api/v1/audio/transcribe",
		query:       core.FormURLEncodePairs([][2]string{{"preferred_profile", preferredProfile}}),
		body:        audio,
		contentType: "audio/wav",
	}, false)
	if err != nil {
		return "", err
	}
	return response.Text, nil
}

// ImportSessionObserved streams metadata's length-prefixed JSON header and
// then file to the daemon. onPhase(true) runs before each attempt and
// onPhase(false) once the whole body has been sent. An explicit handoff
// refusal rewinds the file and sends it again to the refreshed endpoint.
// Closing cancel abandons the upload with "upload cancelled".
func (c *HttpDaemonClient) ImportSessionObserved(
	ctx context.Context,
	metadata ImportSessionMetadata,
	file *os.File,
	onPhase func(ctx context.Context, uploading bool) error,
	cancel <-chan struct{},
) error {
	encoded, err := core.SerdeJSON(metadata)
	if err != nil {
		return err
	}
	if len(encoded) > MaxFrameBytes {
		return errors.New("import header exceeds the daemon frame limit")
	}
	header := make([]byte, 4, 4+len(encoded))
	binary.BigEndian.PutUint32(header, uint32(len(encoded)))
	header = append(header, encoded...)
	errUploadCancelled := errors.New("upload cancelled")
	cancellable, stop := context.WithCancel(ctx)
	defer stop()
	// Keep one file position owner even if an early refusal arrives while
	// the HTTP transport is still dropping its request body: the transport
	// closes each body, and the next attempt waits for that.
	var owner sync.Mutex
	upload := func() error {
		endpoint, err := c.readEndpoint(cancellable)
		if err != nil {
			return err
		}
		for {
			if err := onPhase(cancellable, true); err != nil {
				return err
			}
			owner.Lock()
			if _, err := file.Seek(0, io.SeekStart); err != nil {
				owner.Unlock()
				return err
			}
			reachedEOF := make(chan struct{})
			body := &importBody{
				Reader: io.MultiReader(bytes.NewReader(header), file, eofSignal{reached: reachedEOF}),
				owner:  &owner,
			}
			request, err := http.NewRequestWithContext(cancellable, http.MethodPost, endpoint.url("/api/v1/sessions/import"), body)
			if err != nil {
				body.Close() //nolint:errcheck // importBody.Close only unlocks and always returns nil
				return err
			}
			request.Header.Set("Content-Type", "application/octet-stream")
			endpoint.authorize(request)
			SetAcceptLanguage(request)
			type sent struct {
				response *http.Response
				err      error
			}
			result := make(chan sent, 1)
			go func() {
				response, err := httpSendOnce(c.http, request)
				result <- sent{response, err}
			}()
			// Rust's select is biased towards the end of the body: a body
			// sent in full reports the upload finished before the answer
			// is read.
			var outcome sent
			select {
			case <-reachedEOF:
			case outcome = <-result:
			}
			select {
			case <-reachedEOF:
				if err := onPhase(cancellable, false); err != nil {
					stop()
					if outcome.response == nil && outcome.err == nil {
						outcome = <-result
					}
					if outcome.response != nil {
						outcome.response.Body.Close()
					}
					return err
				}
			default:
			}
			if outcome.response == nil && outcome.err == nil {
				outcome = <-result
			}
			var failure *HttpApiError
			if c.allowReconnect && errors.As(outcome.err, &failure) && failure.IsHandoff() {
				if endpoint, err = c.refreshEndpoint(cancellable, &endpoint); err != nil {
					return err
				}
				continue
			}
			if outcome.err != nil {
				return outcome.err
			}
			// Read the acknowledgement before returning: the daemon holds
			// the import's admission until it has written it.
			defer outcome.response.Body.Close()
			_, err = io.Copy(io.Discard, outcome.response.Body)
			return err
		}
	}
	done := make(chan error, 1)
	go func() { done <- upload() }()
	select {
	case <-cancel:
		stop()
		<-done //nolint:errcheck // the upload's error only reports the stop above
		err = errUploadCancelled
	case err = <-done:
		// Rust's select is biased towards the cancellation.
		select {
		case <-cancel:
			err = errUploadCancelled
		default:
		}
	}
	// Rust reads through a handle it owns; here the transport may close the
	// last attempt's body after the request returned. Wait for that close,
	// so nothing reads file once this returns. stop() ends a request still
	// writing, which bounds the wait.
	stop()
	owner.Lock()
	owner.Unlock() //nolint:staticcheck // SA2001: waits for the body to close
	return err
}

// importBody is one attempt's request body. It holds the file position
// until the transport closes it.
type importBody struct {
	io.Reader
	owner *sync.Mutex
	once  sync.Once
}

func (b *importBody) Close() error {
	b.once.Do(b.owner.Unlock)
	return nil
}

// eofSignal ends the body and reports, once, that the transport read it all.
type eofSignal struct {
	reached chan struct{}
}

func (s eofSignal) Read([]byte) (int, error) {
	select {
	case <-s.reached:
	default:
		close(s.reached)
	}
	return 0, io.EOF
}

func terminalWaitError(err error) error {
	var failure *HttpApiError
	if errors.As(err, &failure) {
		if failure.Status == http.StatusServiceUnavailable {
			return fmt.Errorf("%w: %w", DaemonTransportLost{}, err)
		}
		return refusalOf(failure)
	}
	if IsTransportError(err) {
		return fmt.Errorf("%w: %w", DaemonTransportLost{}, err)
	}
	return err
}
