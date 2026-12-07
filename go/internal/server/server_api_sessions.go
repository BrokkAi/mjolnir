// Port of mj-server/src/server/api/sessions.rs.

package server

import (
	"context"
	"net/http"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// sessionWorkingContext is `GET /api/v1/sessions/{session_id}/working-context`:
// a client.SessionWorkingContext. Extractors: Path<String>.
func sessionWorkingContext(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/sessions.rs session_working_context")
}

// sessionGitStatus is `GET /api/v1/sessions/{session_id}/git-status`: a
// core.SessionGitStatus. Extractors: Path<String>.
func sessionGitStatus(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/sessions.rs session_git_status")
}

// stopBackgroundTask asks the live session actor to stop one task the current
// projection still shows. The snapshot check is intentionally repeated at
// admission time: a task may have completed, or lost its provider stop
// capability, between the browser rendering its button and the POST arriving
// (`POST /api/v1/sessions/{session_id}/background-tasks/stop`). Extractors:
// Path<String>, HeaderMap, Json<StopBackgroundTaskRequest>.
func stopBackgroundTask(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/sessions.rs stop_background_task")
}

// listSessions is `GET /api/v1/sessions`: a SessionListResponse. Extractors:
// Query<SessionListQuery> (deny_unknown_fields).
func listSessions(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/sessions.rs list_sessions")
}

// getSession is `GET /api/v1/sessions/{session_id}`: an ApiSession.
// Extractors: Path<String>.
func getSession(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/sessions.rs get_session")
}

// newSessionAllocation uses the same resolved default as the viewer's create
// form, with any explicit CPU or memory overrides supplied by the caller.
func newSessionAllocation(state *serverState, targetID string, cpus, memoryBytes *uint64) (*core.SessionResourceAllocation, error) {
	panic("unported: mj-server/src/server/api/sessions.rs new_session_allocation")
}

func discoverProject(ctx context.Context, directory, targetID string) (bundleID string, discovered bool, err error) {
	panic("unported: mj-server/src/server/api/sessions.rs discover_project")
}

// startSession creates a session, and hands its first prompt to the backend
// to submit once the harness is ready (`POST /api/v1/sessions`).
//
// Creation answers as soon as the controller has published an id, because
// provisioning a target takes minutes and the caller's next call is a wait.
// The prompt is therefore not submitted here; the backend follows the session
// up and records the turn it became, which `wait` reads. Extractors:
// Json<StartSessionRequest> (deny_unknown_fields, review decoded with
// deserializeAPISessionReview); it answers 201 with a StartSessionResponse.
func startSession(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/sessions.rs start_session")
}

// resolveLaunch resolves the profile and target for a new session.
//
// A caller may leave either identifier unnamed, and the two resolve
// independently, so naming a profile while taking the saved default target is
// allowed. Model-first requests may also leave the profile unnamed without a
// saved default: that value is only a quota tie-break anchor. The target must
// still be named or saved. Resolution happens here rather than in the
// controller so that every caller of this route behaves the same way and the
// controller always receives two explicit identifiers.
//
// A saved default can name something the user has since deleted. That is
// worth its own sentence: the caller named nothing, so "unknown profile" alone
// would read as though it had.
func resolveLaunch(state *serverState, request *StartSessionRequest) (profile *string, target string, err error) {
	panic("unported: mj-server/src/server/api/sessions.rs resolve_launch")
}

// resume resumes a stopped session from its checkpoint
// (`POST /api/v1/sessions/{session_id}/resume`).
//
// This is the same operation the terminal's Resume wizard and the viewer's
// resume card run: the request becomes ControllerActionResume, which the
// daemon's one resume implementation performs, with its repository preflight,
// its conversions, and its cross-harness handoff. Nothing about resuming is
// reimplemented here.
//
// Like creation, it answers as soon as the action is admitted: restoring an
// archive onto a fresh target takes minutes, so the caller's next call is a
// wait, not a held-open request. Extractors: Path<String>,
// Option<Json<ResumeSessionRequest>> (an absent body is the default request).
func resume(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/sessions.rs resume")
}

// resumeStartTimeout is how long the resume route waits for the daemon to take
// the session before answering anyway. Registering the operation costs one
// state load, so this is slack rather than a real wait.
const resumeStartTimeout = 10 * time.Second

// awaitResumeStarted waits until the session is visibly a resume in progress.
//
// Creation answers only once the controller has published its session, so a
// caller's next call always sees it. A resume has the same requirement for the
// opposite reason: until the daemon registers the operation, the session still
// reads as plain `stopped`, and a `wait` issued in between would answer
// `stopped` about a session that is on its way up. This waits for the
// operation to appear rather than making every client sleep.
//
// It gives up quietly: the action is already accepted, and a resume that
// failed before it started is reported by the session's own state.
func awaitResumeStarted(ctx context.Context, state *serverState, sessionID string) {
	panic("unported: mj-server/src/server/api/sessions.rs await_resume_started")
}

// sessionsResumeRefusal is why a session cannot be resumed, in words the
// caller can act on (Rust: `#[cfg(test)]`, used by the route tests).
func sessionsResumeRefusal(session *ViewerSession) string {
	panic("unported: mj-server/src/server/api/sessions.rs resume_refusal")
}

// noCheckpointRefusal is why a session with no checkpoint cannot be resumed,
// and what can be done with it instead.
func noCheckpointRefusal(session *ViewerSession) string {
	panic("unported: mj-server/src/server/api/sessions.rs no_checkpoint_refusal")
}

// SessionWiki.

const (
	// defaultBriefChars is the size of the briefing a caller gets when it names
	// none; maxBriefChars is the largest it may ask for.
	defaultBriefChars = 24_000
	maxBriefChars     = 400_000
	// maxHitContext is how many messages of context a hit preview may ask for
	// on either side.
	maxHitContext   = 20
	defaultHitChars = 2_000
)

// wikiSyncRequest is `POST /api/v1/wiki/sync`.
func wikiSyncRequest(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/sessions.rs wiki_sync_request")
}

// wikiSyncWatchQuery is the query of the sync watch. Rust:
// deny_unknown_fields.
type wikiSyncWatchQuery struct {
	Epoch string `json:"epoch"`
	After uint64 `json:"after"`
}

// wikiSyncWatch is `GET /api/v1/wiki/sync/watch`. Extractors:
// Query<WikiSyncWatchQuery>.
func wikiSyncWatch(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/sessions.rs wiki_sync_watch")
}

// wikiSearch is `GET /api/v1/wiki/search`. Extractors: Query<WikiSearchQuery>.
func wikiSearch(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/sessions.rs wiki_search")
}

// wikiSession tells what the index knows about one session, including whether
// Mjolnir still has a record of it (`GET /api/v1/wiki/sessions/{wiki_id}`). 404
// when the index holds no session with that id. Extractors: Path<String>.
func wikiSession(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/sessions.rs wiki_session")
}

// wikiBrief is `GET /api/v1/wiki/sessions/{wiki_id}/brief`. Extractors:
// Path<String>, Query<WikiBriefQuery>.
func wikiBrief(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/sessions.rs wiki_brief")
}

// wikiHits is `GET /api/v1/wiki/sessions/{wiki_id}/hits`. Extractors:
// Path<String>, Query<WikiHitsQuery>.
func wikiHits(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/sessions.rs wiki_hits")
}

// wikiRestore is `POST /api/v1/wiki/sessions/{wiki_id}/restore`. Extractors:
// Path<String>, HeaderMap, Json<WikiRestoreBody>; it answers 201 with a
// WikiRestoreResponse.
func wikiRestore(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/sessions.rs wiki_restore")
}
