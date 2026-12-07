// Port of mj-session-runtime/src/worker_client/reviewer.rs.

package sessionruntime

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// CaptureReviewDelta captures committed work against the worker's push-review
// base.
func (c *RelayClient) CaptureReviewDelta(ctx context.Context, role *string, repositories *[]string) ([]core.RepoDelta, error) {
	panic("unported: mj-session-runtime/src/worker_client/reviewer.rs RelayClient::capture_review_delta")
}

func (c *RelayClient) RecordReviewed(ctx context.Context, role *string, trees map[string]ReviewedTree) error {
	panic("unported: mj-session-runtime/src/worker_client/reviewer.rs RelayClient::record_reviewed")
}

// ReviewedTree is a repository's reviewed tree and commit ids (Rust's
// `(String, String)`).
type ReviewedTree struct {
	Tree   string
	Commit string
}

// RecordOverridden records trees as overridden: a push of them is allowed,
// but they do not become the base of the next push review.
func (c *RelayClient) RecordOverridden(ctx context.Context, role *string, trees map[string]ReviewedTree) error {
	panic("unported: mj-session-runtime/src/worker_client/reviewer.rs RelayClient::record_overridden")
}

// ReviewBase is the base a push review now compares against: the repository
// path, the commit, the tree and whether the base changed (Rust's
// `(PathBuf, String, String, bool)`).
type ReviewBase struct {
	Path    string
	Commit  string
	Tree    string
	Changed bool
}

// SetReviewBase makes a reviewed or overridden commit the base of the next
// push review.
func (c *RelayClient) SetReviewBase(ctx context.Context, role *string, path *string, commit string) (ReviewBase, error) {
	panic("unported: mj-session-runtime/src/worker_client/reviewer.rs RelayClient::set_review_base")
}

// ResolveRepositories names the repository roots paths select, with no
// capture and no ref written.
func (c *RelayClient) ResolveRepositories(ctx context.Context, role *string, paths []string) ([]string, error) {
	panic("unported: mj-session-runtime/src/worker_client/reviewer.rs RelayClient::resolve_repositories")
}

// reviewerRequest wraps a reviewer action, refusing it on a worker too old to
// know what a reviewer is rather than sending a method it would reject as
// unknown.
func (c *RelayClient) reviewerRequest(role *string, request core.ReviewerRequest) (core.RelayRequest, error) {
	panic("unported: mj-session-runtime/src/worker_client/reviewer.rs RelayClient::reviewer_request")
}

// RespondElicitation answers an ACP form over the live relay connection.
// User-entered content is intentionally excluded from the relay's durable
// command path.
func (c *RelayClient) RespondElicitation(ctx context.Context, elicitationID string, response core.ElicitationResponse) error {
	panic("unported: mj-session-runtime/src/worker_client/reviewer.rs RelayClient::respond_elicitation")
}

// StopBackgroundTask asks the live worker to stop one process-local
// background task.
func (c *RelayClient) StopBackgroundTask(ctx context.Context, backgroundTaskID string) error {
	panic("unported: mj-session-runtime/src/worker_client/reviewer.rs RelayClient::stop_background_task")
}

// WaitForChange waits until the worker's latest event or state digest differs
// from these, or this connection's sub-agent queue has unpolled changes, or
// `core.RelayChangeWaitBound` passes. Protocol 58. The timeout adds the
// ordinary request time to the worker's hold.
func (c *RelayClient) WaitForChange(ctx context.Context, afterOrdinal uint64, stateDigest *string) (ObservedChange, error) {
	panic("unported: mj-session-runtime/src/worker_client/reviewer.rs RelayClient::wait_for_change")
}

// ClaimSubagentRequests durably claims queued sub-agent requests before
// executing them. It returns the claimed and the withdrawn request ids.
//
// A claim the worker no longer holds means the request was withdrawn between
// the queue page and this call; the caller must not execute it.
func (c *RelayClient) ClaimSubagentRequests(ctx context.Context, requestIDs []string) (claimed []string, withdrawn []string, err error) {
	panic("unported: mj-session-runtime/src/worker_client/reviewer.rs RelayClient::claim_subagent_requests")
}

func (c *RelayClient) SubagentRequests(ctx context.Context) (SubagentQueueSnapshot, error) {
	panic("unported: mj-session-runtime/src/worker_client/reviewer.rs RelayClient::subagent_requests")
}

func (c *RelayClient) SetOperatorAway(ctx context.Context, presence core.OperatorPresence) error {
	panic("unported: mj-session-runtime/src/worker_client/reviewer.rs RelayClient::set_operator_away")
}

func (c *RelayClient) SetSubagentAdmission(ctx context.Context, open bool) error {
	panic("unported: mj-session-runtime/src/worker_client/reviewer.rs RelayClient::set_subagent_admission")
}

func (c *RelayClient) HoldInPlaceMoveDispatch(ctx context.Context, operationID string, expectedStoreID string) ([]string, error) {
	panic("unported: mj-session-runtime/src/worker_client/reviewer.rs RelayClient::hold_in_place_move_dispatch")
}

func (c *RelayClient) DiscardHeldMoveCommands(ctx context.Context, operationID string, expectedStoreID string, commandIDs []string) error {
	panic("unported: mj-session-runtime/src/worker_client/reviewer.rs RelayClient::discard_held_move_commands")
}

func (c *RelayClient) SubmitFront(ctx context.Context, operationID string, expectedStoreID string, commandID string, command core.RelayCommand) error {
	panic("unported: mj-session-runtime/src/worker_client/reviewer.rs RelayClient::submit_front")
}

func (c *RelayClient) ReleaseInPlaceMoveDispatch(ctx context.Context, operationID string, expectedStoreID string) error {
	panic("unported: mj-session-runtime/src/worker_client/reviewer.rs RelayClient::release_in_place_move_dispatch")
}

func (c *RelayClient) ReleaseInPlaceMoveDispatchChecked(ctx context.Context, operationID string, expectedStoreID string, expectedHarnessRestarted *bool) error {
	panic("unported: mj-session-runtime/src/worker_client/reviewer.rs RelayClient::release_in_place_move_dispatch_checked")
}

func (c *RelayClient) RestartHarnessInPlace(ctx context.Context, operationID string, expectedStoreID string, launchConfig *core.WorkerLaunchConfig, candidateID *string) error {
	panic("unported: mj-session-runtime/src/worker_client/reviewer.rs RelayClient::restart_harness_in_place")
}

func (c *RelayClient) CompleteSubagentRequest(ctx context.Context, result core.SubagentToolResult) (bool, error) {
	panic("unported: mj-session-runtime/src/worker_client/reviewer.rs RelayClient::complete_subagent_request")
}

// Detach tells the worker this controller is leaving, then closes the
// connection.
func (c *RelayClient) Detach(ctx context.Context) error {
	panic("unported: mj-session-runtime/src/worker_client/reviewer.rs RelayClient::detach")
}

func subagentCompletionDelivery(payload core.RelayResponsePayload) (bool, error) {
	panic("unported: mj-session-runtime/src/worker_client/reviewer.rs subagent_completion_delivery")
}

// ObservedChange is what a worker reported from WaitForChange.
type ObservedChange struct {
	LatestOrdinal        uint64
	StateDigest          string
	SubagentQueueChanged bool
	GuardianQueueChanged bool
	GitRefsChanged       bool
}
