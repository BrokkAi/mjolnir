// Port of mj-daemon/src/server_runtime/api/subagent_input.rs.

// Deferred child input uses the parent's existing durable request queue.

package daemon

import (
	"context"
	"iter"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

const startDeadline time.Duration = 30 * 60 * time.Second

const inputPoll time.Duration = 250 * time.Millisecond

const minSessionIDPrefixLength = core.ShortIDLen

const queuedUntilStartupNote = "Queued until startup ends."

const queuedUntilMoveNote = "Target session is moving; message queued in its mailbox for delivery when the move finishes."

type subagentInputDelivery interface{ isSubagentInputDelivery() }

type subagentInputDeliveryMailbox struct{}

type subagentInputDeliveryTurn struct {
	ordinal uint64
}

func (subagentInputDeliveryMailbox) isSubagentInputDelivery() {}
func (subagentInputDeliveryTurn) isSubagentInputDelivery()    {}

type inputDeliveryFailure struct {
	Via    string
	source error
}

// Rust: `Display::fmt`.
func (i *inputDeliveryFailure) Error() string {
	panic("unported: mj-daemon/src/server_runtime/api/subagent_input.rs InputDeliveryFailure::fmt")
}

// Rust: `Error::source`.
func (i *inputDeliveryFailure) Unwrap() error {
	panic("unported: mj-daemon/src/server_runtime/api/subagent_input.rs InputDeliveryFailure::source")
}

// Rust: `SubagentInputDelivery::via`.
func subagentInputDeliveryVia(self subagentInputDelivery) string {
	panic("unported: mj-daemon/src/server_runtime/api/subagent_input.rs SubagentInputDelivery::via")
}

func ensureSubagentChildCanReceiveWork(record *core.SessionRecord, work string) error {
	panic("unported: mj-daemon/src/server_runtime/api/subagent_input.rs ensure_subagent_child_can_receive_work")
}

func parentUnsealedMoveGuidance(ctx context.Context, child string, errorArg error) error {
	panic("unported: mj-daemon/src/server_runtime/api/subagent_input.rs parent_unsealed_move_guidance")
}

// One authorization and routing operation shared by MCP and the
// authenticated HTTP/CLI surface for a message one session sends.
// Sender identity is supplied by the caller context, never by MCP tool
// arguments. A message from the user has no sender and is the user's
// prompt, which the HTTP route submits as one.
func (a *ApiBackend) deliverSessionMessage(ctx context.Context, senderSessionID string, requestedTargetID string, text string, requestID string, createdAtMs int64, peerAccepted bool) (server.SessionMessageResponse, error) {
	panic("unported: mj-daemon/src/server_runtime/api/subagent_input.rs ApiBackend::deliver_session_message")
}

// A parent's message to one of its children: through the child's mailbox,
// waking it when parked, or as a turn, keyed by the request for replay.
func (a *ApiBackend) deliverToOwnChild(ctx context.Context, childSessionID string, text string, requestID string, createdAtMs int64, peerAccepted bool) (server.SessionMessageResponse, error) {
	panic("unported: mj-daemon/src/server_runtime/api/subagent_input.rs ApiBackend::deliver_to_own_child")
}

// Read the capability from the worker state already published by its
// session actor. Older or disconnected workers leave it unknown.
func (a *ApiBackend) publishedMailboxDelivery(ctx context.Context, sessionID string) (core.MailboxDeliveryMode, bool) {
	panic("unported: mj-daemon/src/server_runtime/api/subagent_input.rs ApiBackend::published_mailbox_delivery")
}

func (a *ApiBackend) enqueueSessionMessage(ctx context.Context, target string, event *core.MailboxEvent, eventKey string, unpark bool) error {
	panic("unported: mj-daemon/src/server_runtime/api/subagent_input.rs ApiBackend::enqueue_session_message")
}

// Queue `event` when `target` cannot take it yet. `None` means deliver now.
// Existing startup receipts are checked before routing in
// `deliver_session_message`; this handles the remaining new-step race.
func (a *ApiBackend) queueSessionMessageUntilStartup(ctx context.Context, target string, targetState core.SessionState, requestID string, commandID string, event *core.MailboxEvent) (server.SessionMessageResponse, bool, error) {
	panic("unported: mj-daemon/src/server_runtime/api/subagent_input.rs ApiBackend::queue_session_message_until_startup")
}

// What a retry of `command_id` should answer. `None` when no step exists.
func (a *ApiBackend) sessionMessageStartupReceipt(ctx context.Context, target string, commandID string, senderID string, messageText string) (server.SessionMessageResponse, bool, error) {
	panic("unported: mj-daemon/src/server_runtime/api/subagent_input.rs ApiBackend::session_message_startup_receipt")
}

// The parent's messages to its children and what became of them. The
// mailbox's part comes from the store. The part kept in the parent's
// worker queue is unknown while the parent has no session actor or its
// actor has no snapshot yet; see [`InputProgress::queue_known`].
func (a *ApiBackend) subagentInputProgress(ctx context.Context, parent string) (inputProgress, error) {
	panic("unported: mj-daemon/src/server_runtime/api/subagent_input.rs ApiBackend::subagent_input_progress")
}

func (a *ApiBackend) subagentQueueSnapshot(ctx context.Context, parent string) (core.ManagedSessionSnapshot, bool, error) {
	panic("unported: mj-daemon/src/server_runtime/api/subagent_input.rs ApiBackend::subagent_queue_snapshot")
}

func (a *ApiBackend) inputProgressWithMailbox(ctx context.Context, parent string, snapshot *core.ManagedSessionSnapshot) (inputProgress, error) {
	panic("unported: mj-daemon/src/server_runtime/api/subagent_input.rs ApiBackend::input_progress_with_mailbox")
}

func (a *ApiBackend) deliverSubagentInput(ctx context.Context, child string, message string, request *core.SubagentToolRequest, peerAccepted bool) (subagentInputDelivery, error) {
	panic("unported: mj-daemon/src/server_runtime/api/subagent_input.rs ApiBackend::deliver_subagent_input")
}

func (a *ApiBackend) enqueueParentMessage(ctx context.Context, child string, message string, request *core.SubagentToolRequest, eventKey string) error {
	panic("unported: mj-daemon/src/server_runtime/api/subagent_input.rs ApiBackend::enqueue_parent_message")
}

func parentMessageUsesMailbox(route client.ParentMessageRoute) bool {
	panic("unported: mj-daemon/src/server_runtime/api/subagent_input.rs parent_message_uses_mailbox")
}

func mailboxDeliveryNote(delivery *core.MailboxDeliveryMode) (string, bool) {
	panic("unported: mj-daemon/src/server_runtime/api/subagent_input.rs mailbox_delivery_note")
}

type targetResolutionScope interface{ isTargetResolutionScope() }

type targetResolutionScopeHuman struct{}

type targetResolutionScopeAgentPeer struct{}

type targetResolutionScopeAgentChild struct {
	owner string
}

func (targetResolutionScopeHuman) isTargetResolutionScope()      {}
func (targetResolutionScopeAgentPeer) isTargetResolutionScope()  {}
func (targetResolutionScopeAgentChild) isTargetResolutionScope() {}

// Resolve a target within the caller's visibility and authorization scope.
func resolveSessionTarget(state *core.StateState, scope targetResolutionScope, requestedID string) (string, error) {
	panic("unported: mj-daemon/src/server_runtime/api/subagent_input.rs resolve_session_target")
}

func queuedSessionMessageResponse(sessionID string) server.SessionMessageResponse {
	panic("unported: mj-daemon/src/server_runtime/api/subagent_input.rs queued_session_message_response")
}

func sessionMessageIdentityConflict() error {
	panic("unported: mj-daemon/src/server_runtime/api/subagent_input.rs session_message_identity_conflict")
}

func sessionMessageIdentity(event *core.MailboxEvent) (string, string, error) {
	panic("unported: mj-daemon/src/server_runtime/api/subagent_input.rs session_message_identity")
}

func sessionMessageTitle(event *core.MailboxEvent) (string, error) {
	panic("unported: mj-daemon/src/server_runtime/api/subagent_input.rs session_message_title")
}

func promptAcceptance(ctx context.Context, child string, command string) (uint64, bool, error) {
	panic("unported: mj-daemon/src/server_runtime/api/subagent_input.rs prompt_acceptance")
}

// Rust derives: Default
type inputProgress struct {
	pending    map[string][]string
	deliveries map[string][]any
	// See [`Self::queue_known`]. The default is unknown.
	queueKnown bool
}

// Rust: `InputProgress::from_snapshot`.
func inputProgressFromSnapshot(snapshot *core.ManagedSessionSnapshot) inputProgress {
	panic("unported: mj-daemon/src/server_runtime/api/subagent_input.rs InputProgress::from_snapshot")
}

func (i *inputProgress) addMailboxMessages(messages []store.SubagentMailboxMessage, projected map[string][]store.ProjectedMailboxDelivery) {
	panic("unported: mj-daemon/src/server_runtime/api/subagent_input.rs InputProgress::add_mailbox_messages")
}

func (i *inputProgress) removeDelivery(child string, requestID string) {
	panic("unported: mj-daemon/src/server_runtime/api/subagent_input.rs InputProgress::remove_delivery")
}

func (i *inputProgress) sortDeliveries() {
	panic("unported: mj-daemon/src/server_runtime/api/subagent_input.rs InputProgress::sort_deliveries")
}

// The child's state with queued messages taken into account. A message
// that is queued for a child that can take it means the child is about
// to run, whatever its last turn said. Nothing else changes the state: a
// delivery that failed is a fact about the message (see
// [`Self::failed_deliveries`]), not about the child, whose record
// alone says whether it can be given work (#1381).
func (i *inputProgress) Status(child string, record *core.SessionRecord, current struct {
	V0 string
	V1 *string
	V2 bool
}) (string, *string, bool) {
	panic("unported: mj-daemon/src/server_runtime/api/subagent_input.rs InputProgress::status")
}

// Whether the parent's worker queue was read: the messages still queued
// in it and the outcome of every delivery made through it. It is not
// read while the parent has no session actor, or its actor has no
// snapshot yet, and then this progress holds only the mailbox's part.
// Unknown is not empty: a failure in the unread queue is not absent.
func (i *inputProgress) QueueKnown() bool {
	panic("unported: mj-daemon/src/server_runtime/api/subagent_input.rs InputProgress::queue_known")
}

// Every message delivery to the child that failed, oldest first. A
// delivery that succeeded later does not undo one that failed: the work
// in the failed message is still lost, so each one is news (#1459).
func (i *inputProgress) FailedDeliveries(child string) iter.Seq[failedDelivery] {
	panic("unported: mj-daemon/src/server_runtime/api/subagent_input.rs InputProgress::failed_deliveries")
}

func (i *inputProgress) Annotate(child string, entry any) {
	panic("unported: mj-daemon/src/server_runtime/api/subagent_input.rs InputProgress::annotate")
}

func (i *inputProgress) AnnotatePending(child string, entry any) {
	panic("unported: mj-daemon/src/server_runtime/api/subagent_input.rs InputProgress::annotate_pending")
}

// One failed message delivery, as `list_agents` shows it.
type failedDelivery struct {
	RequestID string
	Error     string
	Delivery  any
}
