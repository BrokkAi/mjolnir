// Port of mj-server/src/server/handlers.rs.
//
// The viewer's own routes (everything outside `/api/v1`): sign-in, the
// snapshot and conversation reads, attachment upload, the action POST and the
// preflights. Each handler is a Handler; its doc names the axum extractors the
// Rust signature takes, which the body decodes itself.

package server

import (
	"context"
	"net/http"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// loginRequest is the body of `POST /auth/session` (the six-digit code). Rust:
// deny_unknown_fields.
type loginRequest struct {
	Code string `json:"code"`
}

// loginQuery is the query of `GET /auth/login` (a QR login token). Rust:
// deny_unknown_fields.
type loginQuery struct {
	Token string `json:"token"`
}

// createSessionFromQuery signs a viewer in with a login token. Extractors:
// Query<LoginQuery>.
func createSessionFromQuery(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/handlers.rs create_session_from_query")
}

// createSession signs a viewer in with the six-digit code. Extractors:
// Json<LoginRequest>.
func createSession(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/handlers.rs create_session")
}

func issueSessionCookie(state *serverState, status int) (*Response, error) {
	panic("unported: mj-server/src/server/handlers.rs issue_session_cookie")
}

// sessionStatus answers whether this browser holds a valid viewer cookie. The
// page asks before it loads anything protected, so a signed-out load shows
// the login form without a failed request in the console. It answers 200
// either way and neither issues nor renews a cookie. Extractors: HeaderMap.
func sessionStatus(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/handlers.rs session_status")
}

// clearSession signs the viewer out. Extractors: HeaderMap.
func clearSession(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/handlers.rs clear_session")
}

// snapshot is `GET /api/v1/snapshot`.
func snapshot(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/handlers.rs snapshot")
}

// sessionRow is `GET /api/v1/sessions/{session_id}/row`: one session's detail row.
// Extractors: Path<String>.
func sessionRow(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/handlers.rs session_row")
}

// notificationMessageQuery is the identity a card captured: the session it
// opens, the pending request ids (comma separated) and the question message
// id. The answer is for exactly this identity or a conflict, so text is never
// shown under another's card. Rust: deny_unknown_fields.
type notificationMessageQuery struct {
	MessageID  *string `json:"message_id"`
	Through    *uint64 `json:"through"`
	Holder     *string `json:"holder"`
	RequestID  *string `json:"request_id"`
	RaisedAtMs *int64  `json:"raised_at_ms"`
}

// notificationMessage reads only the item explicitly selected from the current
// published card. Extractors: Path<String>, Query<NotificationMessageQuery>.
func notificationMessage(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/handlers.rs notification_message")
}

func readNotificationCompletion(sessionID string, through uint64) (*string, error) {
	panic("unported: mj-server/src/server/handlers.rs read_notification_completion")
}

func readNotificationItem(sessionID, target string) (*string, error) {
	panic("unported: mj-server/src/server/handlers.rs read_notification_item")
}

// readNotificationMessage runs the blocking read off the request goroutine.
func readNotificationMessage(ctx context.Context, sessionID string, read func(sessionID string) (*string, error)) (*Response, error) {
	panic("unported: mj-server/src/server/handlers.rs read_notification_message")
}

// uploadAttachmentQuery is the query of the attachment upload. It does not
// deny unknown fields.
type uploadAttachmentQuery struct {
	Mode *string `json:"mode" serde:"default"`
}

// uploadedAttachment is what an upload answers: serde's untagged enum, so the
// wire form is either a ViewerPromptImage as it is, or `{"file": ...}`.
type uploadedAttachment interface {
	isUploadedAttachment()
}

// uploadedAttachmentImage serializes as the ViewerPromptImage itself.
type uploadedAttachmentImage struct{ Image ViewerPromptImage }

// uploadedAttachmentFile serializes as `{"file": ...}`.
type uploadedAttachmentFile struct {
	File core.FileAttachmentRef `json:"file"`
}

func (uploadedAttachmentImage) isUploadedAttachment() {}
func (uploadedAttachmentFile) isUploadedAttachment()  {}

// MarshalJSON writes the image untagged.
func (a uploadedAttachmentImage) MarshalJSON() ([]byte, error) {
	panic("unported: mj-server/src/server/handlers.rs UploadedAttachment::serialize")
}

// uploadAttachment stages a raw attachment and returns the reference the
// prompt needs. Extractors: Path<String>, Query<UploadAttachmentQuery>, the
// raw Request body (limit maxAttachmentUploadBytes).
func uploadAttachment(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/handlers.rs upload_attachment")
}

func uploadFileAttachment(ctx context.Context, sessionID string, headers http.Header, body []byte) (core.FileAttachmentRef, error) {
	panic("unported: mj-server/src/server/handlers.rs upload_file_attachment")
}

func uploadImageAttachment(ctx context.Context, sessionID string, body []byte) (ViewerPromptImage, error) {
	panic("unported: mj-server/src/server/handlers.rs upload_image_attachment")
}

// action hands one validated action to the controller and answers as soon as
// the controller accepts it. Waiting for completion would hold the request
// open for the whole of a provision, resume or close, which mobile networks
// end long before the work does, reporting failure for an action that is in
// fact still running. Extractors: Json<serde_json::Value> (body limit
// maxPromptBodyBytes), decoded with DecodeControllerAction after the
// validation the Rust handler does on the raw value.
func action(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/handlers.rs action")
}

// identifyRawProject is called after request validation. Bare projects need a
// durable context id, not a saved bundle; the daemon resolves their paths on
// the selected host.
func identifyRawProject(action *ControllerAction) {
	panic("unported: mj-server/src/server/handlers.rs identify_raw_project")
}

const (
	maxBundleSourceChars = 1024
	maxBundleSources     = 32
)

// createBundleRequest is the body of `POST /api/v1/bundles`. Rust:
// deny_unknown_fields.
type createBundleRequest struct {
	Source         *string   `json:"source"`
	Sources        *[]string `json:"sources"`
	IncludeProject bool      `json:"include_project" serde:"default"`
}

// createBundle creates a quick bundle through the controller's dedicated
// persistence path. The control loop publishes the resulting config before
// resolving `reply`, so a successful response can immediately use the
// returned bundle id in the next new-session request. Extractors: HeaderMap,
// Json<CreateBundleRequest>.
func createBundle(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/handlers.rs create_bundle")
}

func validateBundleSource(source string) error {
	panic("unported: mj-server/src/server/handlers.rs validate_bundle_source")
}

func requestBundle(ctx context.Context, state *serverState, source string, exactSources *[]string, discovered bool) (string, error) {
	panic("unported: mj-server/src/server/handlers.rs request_bundle")
}

func mutationAdmission(state *serverState, label string) (*core.UpgradeWork, error) {
	panic("unported: mj-server/src/server/handlers.rs mutation_admission")
}

func createBundleResponse(ctx context.Context, state *serverState, source string, exactSources *[]string, discovered, includeProject bool) (CreateBundleResponse, error) {
	panic("unported: mj-server/src/server/handlers.rs create_bundle_response")
}

// conversationQuery is the query of `GET /api/v1/conversations/{session_id}`.
type conversationQuery struct {
	AfterSeq        *uint64 `json:"after_seq"`
	PresentationKey *string `json:"presentation_key"`
}

// conversation is `GET /api/v1/conversations/{session_id}`. Extractors: Path<String>,
// Query<ConversationQuery>.
func conversation(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/handlers.rs conversation")
}

// readRequest is the body of the mark-read route. Rust: deny_unknown_fields.
type readRequest struct {
	Through uint64 `json:"through"`
}

// markConversationRead is `POST /api/v1/conversations/{session_id}/read`. Extractors:
// Path<String>, HeaderMap, Json<ReadRequest>.
func markConversationRead(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/handlers.rs mark_conversation_read")
}

// preflightNewRequest is the body of the new-session preflight.
type preflightNewRequest = client.NewSessionPreflightRequest

// preflightNew answers whether a new session would launch cleanly, and what
// to warn about.
//
// The same validation the action itself runs happens here, so a phone learns
// about an impossible combination while it can still change it rather than
// after it has committed. Extractors: HeaderMap, Json<PreflightNewRequest>.
func preflightNew(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/handlers.rs preflight_new")
}

// maxCompletionPrefixBytes is the longest path prefix worth completing. A
// longer one is not a path a person is typing, and it has no business reaching
// a shell.
const maxCompletionPrefixBytes = 4096

// completePathRequest is the body of the path completion. Rust:
// deny_unknown_fields.
type completePathRequest struct {
	// TargetID is the target whose machine owns the path, or absent for the
	// controller's own filesystem.
	TargetID *string             `json:"target_id" serde:"default"`
	Machine  *core.Machine       `json:"machine" serde:"default"`
	Prefix   string              `json:"prefix"`
	Kind     core.CompletionKind `json:"kind" serde:"default"`
}

// completePath lists what a half-typed path could be, on the machine that
// owns it.
//
// The browser asks this while a person types, so the answer says only what
// the candidates are: a controller failure is a single fixed sentence, and the
// reason it failed stays in the log. Extractors: HeaderMap,
// Json<CompletePathRequest>.
func completePath(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/handlers.rs complete_path")
}

// discoverProjects is `POST /api/v1/projects/discover`. Extractors:
// Json<ProjectDiscoveryRequest>.
func discoverProjects(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/handlers.rs discover_projects")
}

// preflightUntilShutdown runs a preflight, ending it when the daemon shuts
// down.
func preflightUntilShutdown[T, E any](ctx context.Context, state *serverState, operation func(ctx context.Context) (InnerResult[T, E], error)) (InnerResult[T, E], error) {
	panic("unported: mj-server/src/server/handlers.rs preflight_until_shutdown")
}

// preflightResumeRequest is the body of the resume preflight. Rust:
// deny_unknown_fields.
type preflightResumeRequest struct {
	SessionID string `json:"session_id"`
	TargetID  string `json:"target_id"`
}

// preflightResume answers what resuming this session on this target would do
// to its repository content, before the person commits to it.
//
// A resume that changes nothing answers `Ready` without touching the disk, so
// the browser can ask about every destination it offers. Extractors:
// Json<PreflightResumeRequest>.
func preflightResume(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/handlers.rs preflight_resume")
}

// prepareMove prepares a move without changing the source session. The
// returned preparation is an expiring, fingerprinted capability: the
// confirmation action must send it back verbatim, and the daemon rechecks it
// immediately before interrupting work. Extractors: Query<HashMap<String,
// String>>, HeaderMap, Json<MoveSelection>.
func prepareMove(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/handlers.rs prepare_move")
}

func viewerBackend(state *serverState) (SubagentBackend, error) {
	panic("unported: mj-server/src/server/handlers.rs viewer_backend")
}

func storedViewerState[T any](answer InnerResult[T, string]) (T, error) {
	panic("unported: mj-server/src/server/handlers.rs stored_viewer_state")
}

// clientState is this viewer's draft and read frontier for one session.
// Extractors: Path<String>, HeaderMap.
func clientState(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/handlers.rs client_state")
}

// draftRequest is the body of the draft save. Rust: deny_unknown_fields.
type draftRequest struct {
	Draft string `json:"draft"`
}

// saveDraft is `PUT /api/v1/sessions/{session_id}/draft`. Extractors: Path<String>,
// HeaderMap, Json<DraftRequest>.
func saveDraft(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/handlers.rs save_draft")
}

// markWorkspaceRead marks every session in a workspace read, in one request.
//
// Opening a workspace should not cost one request per session. Extractors:
// Path<String>, HeaderMap.
func markWorkspaceRead(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/handlers.rs mark_workspace_read")
}

// historyQuery is the query of the prompt history search.
type historyQuery struct {
	Q     string  `json:"q" serde:"default"`
	Scope *string `json:"scope" serde:"default"`
}

// promptHistory searches this session's or this project's earlier prompts.
// Extractors: Path<String>, Query<HistoryQuery>.
func promptHistory(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/handlers.rs prompt_history")
}

// handlersEventsQuery is the query of the viewer's event stream (`format`,
// `since`).
type handlersEventsQuery struct {
	Format *string `json:"format"`
	Since  *string `json:"since"`
}

// handlersEvents is the viewer's event stream (`GET /api/v1/viewer/events`). Extractors:
// Query<EventsQuery>, HeaderMap.
func handlersEvents(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/handlers.rs events")
}

// projectCatalogQuery is the query of the project catalog refresh.
type projectCatalogQuery struct {
	Retry bool `json:"retry" serde:"default"`
}

// readProjects is `GET /api/v1/projects`.
func readProjects(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/handlers.rs read_projects")
}

// refreshProjects is `POST /api/v1/projects`. Extractors: Query<ProjectCatalogQuery>.
func refreshProjects(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/handlers.rs refresh_projects")
}

func catalogResponse(ctx context.Context, state *serverState, refresh, retry bool) (*Response, error) {
	panic("unported: mj-server/src/server/handlers.rs catalog_response")
}

// readGitIdentity is the commit author in this host's global Git
// configuration. Sessions inherit it, so the new-session form asks for one
// when a part is missing.
func readGitIdentity(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/handlers.rs read_git_identity")
}

// gitIdentityRequest is the body of the identity save. Rust:
// deny_unknown_fields.
type gitIdentityRequest struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

// saveGitIdentity saves the commit author with `git config --global` on this
// host and answers with the identity Git now reports, so the form can confirm
// what it wrote. Extractors: Json<GitIdentityRequest>.
func saveGitIdentity(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/handlers.rs save_git_identity")
}

func gitIdentityFailure(verb string, err error) *apiError {
	panic("unported: mj-server/src/server/handlers.rs git_identity_failure")
}

func askResolveSuspendBlockers(ctx context.Context, state *serverState, sessionID string) (core.ResolveSuspendBlockersResponse, error) {
	panic("unported: mj-server/src/server/handlers.rs ask_resolve_suspend_blockers")
}

func askSuspendPreflight(ctx context.Context, state *serverState, sessionID string, dryRun, withoutCheckpoint, historyOnly bool) (core.SuspendPreflight, error) {
	panic("unported: mj-server/src/server/handlers.rs ask_suspend_preflight")
}

// ValidateNewPreflight validates a new-session preflight request against a
// snapshot, as the action itself would.
func ValidateNewPreflight(request *client.NewSessionPreflightRequest, snapshot *ViewerSnapshot) error {
	panic("unported: mj-server/src/server/handlers.rs validate_new_preflight")
}
