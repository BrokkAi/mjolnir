// Port of mj-daemon/src/server_runtime/api/subagent_input.rs.

// Deferred child input uses the parent's existing durable request queue.

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/acp-go/schema"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

const startDeadline time.Duration = 30 * 60 * time.Second

const inputPoll time.Duration = 250 * time.Millisecond

const minSessionIDPrefixLength = core.ShortIDLen

const queuedUntilStartupNote = "Queued until startup ends."

const queuedUntilMoveNote = "Target session is moving; message queued in its mailbox for delivery when the move finishes."

//sumtype:decl
type subagentInputDelivery interface{ isSubagentInputDelivery() }

type subagentInputDeliveryMailbox struct{}

type subagentInputDeliveryMailboxUncertain struct{}

type subagentInputDeliveryTurn struct {
	ordinal uint64
}

func (subagentInputDeliveryMailbox) isSubagentInputDelivery()          {}
func (subagentInputDeliveryMailboxUncertain) isSubagentInputDelivery() {}
func (subagentInputDeliveryTurn) isSubagentInputDelivery()             {}

// inputDeliveryFailure is a failed delivery and the way it was attempted
// (`via` is "mailbox" or "turn").
type inputDeliveryFailure struct {
	Via    string
	source error
}

// Rust: `Display::fmt`.
func (i *inputDeliveryFailure) Error() string {
	return fmt.Sprintf("%s delivery failed: %s", i.Via, errorChainText(i.source))
}

// Rust: `Error::source`.
func (i *inputDeliveryFailure) Unwrap() error {
	return i.source
}

// Rust: `SubagentInputDelivery::via`.
func subagentInputDeliveryVia(self subagentInputDelivery) string {
	switch self.(type) {
	case subagentInputDeliveryMailbox, subagentInputDeliveryMailboxUncertain:
		return "mailbox"
	case subagentInputDeliveryTurn:
		return "turn"
	}
	panic(fmt.Sprintf("unhandled sub-agent input delivery %T", self))
}

func childFailureGuidance(ctx context.Context, state core.SessionState, id, version string) (string, error) {
	if state == core.SessionStateError {
		pending, err := apiBlocking(ctx, "check child EC2 auto-resume", func() (bool, error) {
			return store.PendingEc2AutoResume(id, version)
		})
		if err != nil {
			return "", err
		}
		if pending {
			return core.PendingEc2AutoResumeGuidance, nil
		}
	}
	return core.FailedChildCloseGuidance, nil
}

func ensureSubagentChildCanReceiveWorkObserved(ctx context.Context, record *core.SessionRecord, life core.ChildLife, work string) error {
	if life == core.ChildLifeAutoSuspended || life == core.ChildLifeAutoSuspending {
		return nil
	}
	return ensureSubagentChildCanReceiveWork(ctx, record, work)
}

func ensureSubagentChildCanReceiveWork(ctx context.Context, record *core.SessionRecord, work string) error {
	if record.State.CanReceiveChildWork() {
		return nil
	}
	lastError := ""
	if record.LastError != nil {
		lastError = ": " + *record.LastError
	}
	err := fmt.Errorf("child session is %s; queued %s was not delivered%s", sessionStateVariantName(record.State), work, lastError)
	if record.State == core.SessionStateError || record.State == core.SessionStateLost {
		guidance, lookupErr := childFailureGuidance(ctx, record.State, record.ID, record.UpdatedAt)
		if lookupErr != nil {
			return lookupErr
		}
		err = fmt.Errorf("%s: %w", guidance, err)
	}
	if record.State == core.SessionStateStartupCleanup || record.State == core.SessionStateClosing {
		err = fmt.Errorf("Wait for cleanup to finish (check list_agents with child_session_id) before replacing it.: %w", err)
	}
	return err
}

func parentUnsealedMoveGuidance(ctx context.Context, child string, errorArg error) error {
	id := child
	unsealed, err := apiBlocking(ctx, "inspect child Move", func() (bool, error) {
		record, err := store.LoadSessionRecord(id)
		if err != nil {
			return false, err
		}
		operation, err := store.LoadMoveOperation(id)
		if err != nil {
			return false, err
		}
		return record != nil && record.State == core.SessionStateError &&
			operation != nil && controller.IsUnsealedCancelledMove(operation), nil
	})
	if err != nil {
		slog.Warn("could not inspect child Move for parent guidance", "problem", err)
		return errorArg
	}
	if unsealed {
		// Keep the original error — for a close it carries the lifecycle
		// reference — and add the guidance after it, instead of
		// replacing the reference-bearing text outright.
		return fmt.Errorf("%w. The child is already in Error and no longer blocks parent handback once any pending finish settles. A human must run `mj resume` with its current profile and target, or `mj destroy --session %s`, instead of retrying close", errorArg, child)
	}
	return errorArg
}

// mailboxDeliveryNotePtr is `mailbox_delivery_note` with its `Option<String>`.
func mailboxDeliveryNotePtr(delivery *core.MailboxDeliveryMode) *string {
	if note, found := mailboxDeliveryNote(delivery); found {
		return &note
	}
	return nil
}

// mailboxDeliveryModePtr is `published_mailbox_delivery` as the
// `Option<MailboxDeliveryMode>` the response carries.
func mailboxDeliveryModePtr(mode core.MailboxDeliveryMode, found bool) *core.MailboxDeliveryMode {
	if !found {
		return nil
	}
	return &mode
}

// acceptedTurn is the `if let (MessageRoute::Turn, Some(ordinal))` of a
// retry: a prior accepted turn fixes the route.
func acceptedTurn(ordinal uint64, accepted bool) (uint64, bool) {
	return ordinal, core.MessageRouteFor(false, false, accepted, nil) == core.MessageRouteTurn && accepted
}

// One authorization and routing operation shared by MCP and the
// authenticated HTTP/CLI surface for a message one session sends.
// Sender identity is supplied by the caller context, never by MCP tool
// arguments. A message from the user has no sender and is the user's
// prompt, which the HTTP route submits as one.
func (a *ApiBackend) deliverSessionMessage(ctx context.Context, senderSessionID string, requestedTargetID string, text string, requestID string, createdAtMs int64, peerAccepted core.PeerEvidence) (server.SessionMessageResponse, error) {
	return a.deliverSessionMessageWithPeerEventKey(ctx, senderSessionID, requestedTargetID, text, requestID, createdAtMs, peerAccepted, nil)
}

func (a *ApiBackend) deliverSessionMessageWithPeerEventKey(ctx context.Context, senderSessionID string, requestedTargetID string, text string, requestID string, createdAtMs int64, peerAccepted core.PeerEvidence, peerEventKey *string) (resp server.SessionMessageResponse, err error) {
	peerBypass := core.PeerBypassesAdmission(peerAccepted)
	type authorized struct {
		targetSessionID string
		ownChild        bool
		managedChild    bool
		senderTitle     string
		targetTitle     string
		targetState     core.SessionState
		moving          bool
	}
	// absent is the target of a peer message the daemon cannot resolve, which
	// is told as uncertain instead of refused.
	type authorization struct {
		target       *authorized
		missingChild bool
	}
	authorizedTarget, err := apiBlocking(ctx, "authorize session message", func() (authorization, error) {
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return authorization{}, err
		}
		state := &loaded.State
		sender, found := state.Sessions.Get(senderSessionID)
		if !found {
			return authorization{}, core.RefusalUnusablef("sender session %s does not exist", senderSessionID)
		}
		targetID, err := resolveSessionTarget(state, targetResolutionScopeAgentPeer{}, requestedTargetID)
		if err != nil {
			if !peerBypass {
				return authorization{}, err
			}
			relation, loadErr := store.LoadSubagent(requestedTargetID)
			if loadErr != nil {
				return authorization{}, loadErr
			}
			matchesExisting := false
			for id := range state.Sessions.Keys() {
				if sessionIDMatches(id, requestedTargetID) {
					matchesExisting = true
					break
				}
			}
			if requestedTargetID != senderSessionID &&
				len(requestedTargetID) >= minSessionIDPrefixLength &&
				!matchesExisting &&
				!(relation != nil && relation.Kind.IsHiddenFromAgents()) {
				ownChild := relation != nil && relation.ParentSessionID == senderSessionID
				return authorization{missingChild: ownChild}, nil
			}
			return authorization{}, err
		}
		relation, err := store.LoadSubagent(targetID)
		if err != nil {
			return authorization{}, err
		}
		if relation != nil && relation.Kind.IsHiddenFromAgents() {
			return authorization{}, core.RefusalUnusablef("target session %s does not exist or was destroyed", requestedTargetID)
		}
		target, found := state.Sessions.Get(targetID)
		if !found {
			return authorization{}, core.RefusalUnusablef("target session %s does not exist or was destroyed", requestedTargetID)
		}
		if senderSessionID == targetID {
			return authorization{}, core.RefusalUnusablef("a session cannot send a message to itself")
		}
		ownChild := false
		if state.IsSubagentSession(targetID) {
			if metadata, found := state.Subagents.Get(targetID); found {
				ownChild = metadata.ParentSessionID == senderSessionID
			}
		}
		managedChild := state.Subagents.ContainsKey(targetID)
		moving := false
		if !ownChild && target.State != core.SessionStateDestroyedWithDataLoss {
			operation, err := store.LoadMoveOperation(targetID)
			if err != nil {
				return authorization{}, err
			}
			moving = operation != nil && operation.IsActive()
		}
		if !peerBypass {
			switch core.Admit(target.State, ownChild, moving) {
			case core.AdmissionAllowed:
			case core.AdmissionDestroyed:
				return authorization{}, core.RefusalPreconditionf("target session was destroyed and cannot receive messages")
			case core.AdmissionStopped:
				return authorization{}, core.RefusalPreconditionf("target session is stopped (suspended); resume it before sending a message")
			case core.AdmissionUnavailable:
				stateName := sessionStateVariantName(target.State)
				switch target.State {
				case core.SessionStateError, core.SessionStateLost:
					return authorization{}, core.RefusalPreconditionf("target session is %s and cannot receive messages. An error or lost session cannot be re-prompted; close a failed child and spawn a replacement if needed.", stateName)
				case core.SessionStateStartupCleanup, core.SessionStateClosing:
					return authorization{}, core.RefusalPreconditionf("target session is %s and cannot receive messages. Wait for cleanup to finish (check list_agents with child_session_id) before replacing it.", stateName)
				default:
					return authorization{}, core.RefusalPreconditionf("target session is %s and cannot receive messages", stateName)
				}
			}
		}
		targetTitle := target.MessageName()
		if strings.TrimSpace(targetTitle) == "" || targetTitle == targetID {
			targetTitle = ""
		}
		return authorization{target: &authorized{
			targetTitle:     targetTitle,
			targetSessionID: targetID,
			ownChild:        ownChild,
			managedChild:    managedChild,
			senderTitle:     sender.MessageName(),
			targetState:     target.State,
			moving:          moving,
		}}, nil
	})
	if err != nil {
		return server.SessionMessageResponse{}, err
	}
	if authorizedTarget.target == nil {
		note := core.DestroyedDeliveryUncertainty + "; delivery is uncertain"
		reason := core.DestroyedDeliveryUncertainty
		managedChild := authorizedTarget.missingChild ||
			(peerEventKey != nil && *peerEventKey == core.ParentMessageEventKey(requestID))
		return server.SessionMessageResponse{
			SessionID:       requestedTargetID,
			Via:             "mailbox",
			MailboxDelivery: nil,
			Note:            &note,
			TurnID:          nil,
			ManagedChild:    managedChild,
			EventKey:        peerEventKey,
			UncertainReason: &reason,
		}, nil
	}
	auth := *authorizedTarget.target
	defer func() {
		if err == nil && resp.SessionTitle == nil && auth.targetTitle != "" {
			resp.SessionTitle = &auth.targetTitle
		}
	}()
	targetSessionID := auth.targetSessionID

	if auth.ownChild {
		return a.deliverToOwnChild(ctx, targetSessionID, text, requestID, createdAtMs, peerAccepted)
	}

	if auth.managedChild && !peerBypass {
		// The wake below must not be undone by a park before the message
		// reaches the child's outbox or worker.
		release := a.exports.HoldSessionInput(targetSessionID)
		defer release()
		closeBlocksPeer := false
		if closeKind, closing := a.exports.InProgressCloseKind(targetSessionID); closing {
			switch closeKind {
			case core.CloseKindClose:
				closeBlocksPeer = true
			default:
				closeBlocksPeer = !auth.moving
			}
		}
		if closeBlocksPeer {
			return server.SessionMessageResponse{}, errors.New("child session is closing; queued message was not delivered")
		}
		if !auth.moving {
			if _, err := a.unparkChild(ctx, targetSessionID); err != nil {
				return server.SessionMessageResponse{}, retryDelegationAfterHandoff(err)
			}
		}
	}

	sender := core.Sender{Type: core.SenderSession, ID: senderSessionID, Title: auth.senderTitle}
	// The request id is the durable mailbox idempotency key; the row's
	// target is the resolved full session ID.
	eventKey := core.SessionMessageEventKey(requestID)
	mailboxRouteExists, err := apiBlocking(ctx, "check existing session-message route", func() (bool, error) {
		return store.MailboxEventExists(eventKey)
	})
	if err != nil {
		return server.SessionMessageResponse{}, err
	}
	event := core.MailboxEvent{
		Key:         eventKey,
		Source:      "session_message",
		Wake:        true,
		CreatedAtMs: uint64(max(createdAtMs, 0)),
		Body:        core.MailboxEventBodySessionMessage{From: sender, Text: text},
	}

	if core.MessageRouteFor(mailboxRouteExists, peerBypass, false, nil) == core.MessageRouteMailbox {
		var peerRequestID *string
		if peerBypass {
			peerRequestID = &requestID
		}
		targetGone, err := a.enqueueSessionMessage(ctx, targetSessionID, &event, eventKey, peerRequestID)
		if err != nil {
			return server.SessionMessageResponse{}, err
		}
		mailboxDelivery := mailboxDeliveryModePtr(a.publishedMailboxDelivery(ctx, targetSessionID))
		var note *string
		switch {
		case targetGone:
			goneNote := "target session was destroyed before delivery could be confirmed; delivery is uncertain"
			note = &goneNote
		case auth.moving:
			moveNote := queuedUntilMoveNote
			note = &moveNote
		default:
			note = mailboxDeliveryNotePtr(mailboxDelivery)
		}
		var uncertainReason *string
		if targetGone {
			reason := core.DestroyedDeliveryUncertainty
			uncertainReason = &reason
		}
		return server.SessionMessageResponse{
			SessionID:       targetSessionID,
			Via:             "mailbox",
			Note:            note,
			MailboxDelivery: mailboxDelivery,
			UncertainReason: uncertainReason,
		}, nil
	}

	commandID := core.GeneratedPromptSessionMessageTurn.CommandID(requestID)
	priorOrdinal, priorAccepted, err := promptAcceptance(ctx, targetSessionID, commandID)
	if err != nil {
		return server.SessionMessageResponse{}, err
	}
	if ordinal, accepted := acceptedTurn(priorOrdinal, priorAccepted); accepted {
		return server.SessionMessageResponse{
			SessionID: targetSessionID,
			Via:       "turn",
			TurnID:    &ordinal,
		}, nil
	}

	senderID, messageText, err := sessionMessageIdentity(&event)
	if err != nil {
		return server.SessionMessageResponse{}, err
	}
	if response, found, err := a.sessionMessageStartupReceipt(ctx, targetSessionID, commandID, senderID, messageText); err != nil {
		return server.SessionMessageResponse{}, err
	} else if found {
		return response, nil
	}

	// A session with an active Move may temporarily be Closing, Stopped, or
	// disconnected while transitioning to its destination worker. Queue the
	// message durably in its mailbox instead of reporting Closing (#1341).
	if core.MessageRouteFor(false, auth.moving, false, nil) == core.MessageRouteMailbox {
		if _, err := a.enqueueSessionMessage(ctx, targetSessionID, &event, eventKey, nil); err != nil {
			return server.SessionMessageResponse{}, err
		}
		mailboxDelivery := mailboxDeliveryModePtr(a.publishedMailboxDelivery(ctx, targetSessionID))
		note := queuedUntilMoveNote
		return server.SessionMessageResponse{
			SessionID:       targetSessionID,
			Via:             "mailbox",
			Note:            &note,
			MailboxDelivery: mailboxDelivery,
		}, nil
	}

	// A peer message sent while startup is still running joins that queue.
	// Mailing it immediately would land before the first prompt, and
	// refusing it makes the sender retry until the message is lost (#1553).
	// A committed peer mailbox route bypasses startup queueing so the
	// message keeps its mailbox route and deterministic command ID.
	if !peerAccepted.Mailbox {
		queued, found, err := a.queueSessionMessageUntilStartup(ctx, targetSessionID, auth.targetState, requestID, commandID, &event)
		if err != nil {
			return server.SessionMessageResponse{}, err
		}
		if found {
			return queued, nil
		}
	}

	var protocol *uint32
	if handle, err := a.sessions.Session(ctx, targetSessionID); err == nil {
		view := handle.View()
		protocol = store.PublishedWorkerRelayProtocol(view.Snapshot)
	} else {
		slog.Debug("target worker protocol is not published; session message will use a turn",
			"target_session_id", targetSessionID, "error", errorChainText(err))
	}
	// A target worker that already accepted this event keeps the mailbox
	// route even before its relay protocol is published. That route waits
	// in `mailbox_outbox` for the target and hits its Layer-1 command-ID
	// dedup; a turn here would deliver the same text a second time.
	// A parked top-level target has no worker to ask. Its outbox keeps the
	// message and starts it, on a worker that takes mailbox events.
	parkedTopLevel := auth.targetState == core.SessionStateParked && !auth.managedChild
	mailboxSupported := parkedTopLevel || (protocol != nil && *protocol >= core.RelaySessionMessageProtocol)
	if core.MessageRouteFor(false, peerAccepted.Mailbox, false, &mailboxSupported) == core.MessageRouteMailbox {
		if _, err := a.enqueueSessionMessage(ctx, targetSessionID, &event, eventKey, nil); err != nil {
			return server.SessionMessageResponse{}, err
		}
		mailboxDelivery := mailboxDeliveryModePtr(a.publishedMailboxDelivery(ctx, targetSessionID))
		return server.SessionMessageResponse{
			SessionID:       targetSessionID,
			Via:             "mailbox",
			Note:            mailboxDeliveryNotePtr(mailboxDelivery),
			MailboxDelivery: mailboxDelivery,
		}, nil
	}

	if !auth.managedChild {
		release, err := a.exports.EnsureSessionAwakeForInput(ctx, targetSessionID)
		if err != nil {
			return server.SessionMessageResponse{}, err
		}
		defer release()
	}
	rendered := core.RenderMailboxEvent(&event)
	turnID, err := a.PromptWithID(ctx, targetSessionID, rendered, &commandID)
	if err != nil {
		return server.SessionMessageResponse{}, err
	}
	return server.SessionMessageResponse{
		SessionID: targetSessionID,
		Via:       "turn",
		TurnID:    &turnID,
	}, nil
}

// A parent's message to one of its children: through the child's mailbox,
// waking it when parked, or as a turn, keyed by the request for replay.
func (a *ApiBackend) deliverToOwnChild(ctx context.Context, childSessionID string, text string, requestID string, createdAtMs int64, peerAccepted core.PeerEvidence) (server.SessionMessageResponse, error) {
	request := core.SubagentToolRequest{
		RequestID:   requestID,
		CreatedAtMs: createdAtMs,
		Action: core.SubagentToolActionSendMessage{
			ChildSessionID: childSessionID,
			Message:        text,
		},
	}
	delivery, err := a.deliverSubagentInput(ctx, childSessionID, text, &request, peerAccepted)
	if err != nil {
		return server.SessionMessageResponse{}, err
	}
	_, uncertain := delivery.(subagentInputDeliveryMailboxUncertain)
	via := subagentInputDeliveryVia(delivery)
	var turnID *uint64
	if turn, ok := delivery.(subagentInputDeliveryTurn); ok {
		ordinal := turn.ordinal
		turnID = &ordinal
	}
	var mailboxDelivery *core.MailboxDeliveryMode
	if via == "mailbox" {
		mailboxDelivery = mailboxDeliveryModePtr(a.publishedMailboxDelivery(ctx, childSessionID))
	}
	note := mailboxDeliveryNotePtr(mailboxDelivery)
	var uncertainReason *string
	if uncertain {
		goneNote := "target session was destroyed before delivery could be confirmed; delivery is uncertain"
		note = &goneNote
		reason := core.DestroyedDeliveryUncertainty
		uncertainReason = &reason
	}
	return server.SessionMessageResponse{
		SessionID:       childSessionID,
		Via:             via,
		Note:            note,
		MailboxDelivery: mailboxDelivery,
		TurnID:          turnID,
		ManagedChild:    true,
		UncertainReason: uncertainReason,
	}, nil
}

// Read the capability from the worker state already published by its
// session actor. Older or disconnected workers leave it unknown.
func (a *ApiBackend) publishedMailboxDelivery(ctx context.Context, sessionID string) (core.MailboxDeliveryMode, bool) {
	handle, err := a.sessions.Session(ctx, sessionID)
	if err != nil {
		return "", false
	}
	snapshot := handle.View().Snapshot
	if snapshot == nil {
		return "", false
	}
	mode := snapshot.Operational.Get().MailboxDelivery
	if mode == nil {
		return "", false
	}
	return *mode, true
}

// enqueueSessionMessage writes the message to the target's outbox, where it
// starts a parked target. It answers whether the target was gone, which only a
// peer message (peerRequestID set) tolerates; any other message to a gone
// target is an error.
func (a *ApiBackend) enqueueSessionMessage(ctx context.Context, target string, event *core.MailboxEvent, eventKey string, peerRequestID *string) (bool, error) {
	peerBypass := peerRequestID != nil
	eventJSON, err := core.SerdeJSON(*event)
	if err != nil {
		return false, err
	}
	admission, err := core.UpgradeActivityUnlessDraining("session message outbox write")
	if err != nil {
		return false, err
	}
	enqueued, err := apiBlocking(ctx, "enqueue session message", func() (store.Enqueued, error) {
		defer admission.Release()
		if peerRequestID != nil {
			return store.EnqueuePeerMailboxEvent(eventKey, target, string(eventJSON), true, true, *peerRequestID)
		}
		return store.EnqueueMailboxEvent(eventKey, target, string(eventJSON), true, true)
	})
	if err != nil {
		return false, err
	}
	_, gone := enqueued.(store.EnqueuedTargetGone)
	if !peerBypass && gone {
		return false, fmt.Errorf("session %s no longer exists, so the message was not delivered", target)
	}
	return gone, nil
}

// Queue `event` when `target` cannot take it yet. `None` means deliver now.
// Existing startup receipts are checked before routing in
// `deliver_session_message`; this handles the remaining new-step race.
func (a *ApiBackend) queueSessionMessageUntilStartup(ctx context.Context, target string, targetState core.SessionState, requestID string, commandID string, event *core.MailboxEvent) (server.SessionMessageResponse, bool, error) {
	senderID, messageText, err := sessionMessageIdentity(event)
	if err != nil {
		return server.SessionMessageResponse{}, false, err
	}
	eligible := targetState == core.SessionStateProvisioning ||
		targetState == core.SessionStateRunning ||
		targetState == core.SessionStateDisconnected ||
		targetState == core.SessionStateCheckpointing
	if !eligible {
		return server.SessionMessageResponse{}, false, nil
	}
	groupID, status, err := a.exports.StartupContext(ctx, target)
	if err != nil {
		return server.SessionMessageResponse{}, false, err
	}
	inProgress, err := apiBlocking(ctx, "read startup queue", func() (bool, error) {
		step, err := store.NextStartupDelivery(target)
		if err != nil {
			return false, err
		}
		return step != nil && (step.Phase == "pending" || step.Phase == "delivering" || step.Phase == "accepted"), nil
	})
	if err != nil {
		return server.SessionMessageResponse{}, false, err
	}
	_, pending := status.(sessionruntime.StartStatusPending)
	provisioning := targetState == core.SessionStateProvisioning
	actorMissing := false
	if !(provisioning || pending || inProgress) {
		_, sessionErr := a.sessions.Session(ctx, target)
		actorMissing = sessionErr != nil
	}
	if !(provisioning || pending || inProgress || actorMissing) {
		return server.SessionMessageResponse{}, false, nil
	}
	// A sticky failed startup must not block a later message once the
	// session can take work. Only a message queued behind a still-pending
	// group remembers that group, and only that group can retire it.
	var waitedOnGroup *string
	if pending {
		waitedOnGroup = groupID
	}
	title, err := sessionMessageTitle(event)
	if err != nil {
		return server.SessionMessageResponse{}, false, err
	}
	message := queuedSessionMessage{
		RequestID:     requestID,
		SenderID:      senderID,
		SenderTitle:   title,
		Text:          messageText,
		CreatedAtMs:   event.CreatedAtMs,
		WaitedOnGroup: waitedOnGroup,
	}
	queued := queuedSessionMessageResponse(target)
	err = a.exports.QueueStartupSessionMessage(ctx, target, message)
	if err == nil {
		return queued, true, nil
	}
	var conflict wiretypes.StartupPromptIdentityConflict
	if errors.As(err, &conflict) {
		response, found, receiptErr := a.sessionMessageStartupReceipt(ctx, target, commandID, senderID, messageText)
		if receiptErr != nil {
			return server.SessionMessageResponse{}, false, receiptErr
		}
		if !found {
			return server.SessionMessageResponse{}, false, errors.New("startup command ID was reused with a different payload")
		}
		return response, true, nil
	}
	return server.SessionMessageResponse{}, false, err
}

// What a retry of `command_id` should answer. `None` when no step exists.
func (a *ApiBackend) sessionMessageStartupReceipt(ctx context.Context, target string, commandID string, senderID string, messageText string) (server.SessionMessageResponse, bool, error) {
	existing, err := apiBlocking(ctx, "read session-message startup step", func() (*store.StartupDelivery, error) {
		return store.LoadStartupDelivery(commandID)
	})
	if err != nil {
		return server.SessionMessageResponse{}, false, err
	}
	if existing == nil {
		return server.SessionMessageResponse{}, false, nil
	}
	if existing.SessionID != target {
		return server.SessionMessageResponse{}, false, sessionMessageIdentityConflict()
	}
	stored, err := store.UnmarshalStartupStep([]byte(existing.StepJSON))
	if err != nil {
		return server.SessionMessageResponse{}, false, fmt.Errorf("stored session message could not be read: %w", err)
	}
	storedMessage, isMessage := stored.(store.StartupStepSessionMessage)
	if !isMessage {
		return server.SessionMessageResponse{}, false, sessionMessageIdentityConflict()
	}
	if storedMessage.SenderID != senderID || storedMessage.Text != messageText {
		return server.SessionMessageResponse{}, false, sessionMessageIdentityConflict()
	}
	switch existing.Phase {
	case "failed", "rejecting":
		if existing.Error != nil {
			return server.SessionMessageResponse{}, false, errors.New(*existing.Error)
		}
		return server.SessionMessageResponse{}, false, errors.New("the message was not delivered")
	case "pending", "delivering", "accepted", "cancelling":
		return queuedSessionMessageResponse(target), true, nil
	case "done", "dismissed":
		return server.SessionMessageResponse{}, false, errors.New("the message was already settled but its delivery receipt is missing")
	}
	return server.SessionMessageResponse{}, false, fmt.Errorf("session message is in an unknown startup phase %s", existing.Phase)
}

// The parent's messages to its children and what became of them. The
// mailbox's part comes from the store. The part kept in the parent's
// worker queue is unknown while the parent has no session actor or its
// actor has no snapshot yet; see [`InputProgress::queue_known`].
func (a *ApiBackend) subagentInputProgress(ctx context.Context, parent string) (inputProgress, error) {
	return a.subagentInputProgressAmong(ctx, parent, nil)
}

// subagentInputProgressAmong is subagentInputProgress with the mailbox's
// part read for the given children only, or for every child when among is
// nil. Each child's part is read from its own rows, so a child left out
// only goes missing from the result.
func (a *ApiBackend) subagentInputProgressAmong(ctx context.Context, parent string, among []string) (inputProgress, error) {
	snapshot, found, err := a.subagentQueueSnapshot(ctx, parent)
	if err != nil {
		return inputProgress{}, err
	}
	if !found {
		return a.inputProgressAmong(ctx, parent, nil, among)
	}
	return a.inputProgressAmong(ctx, parent, &snapshot, among)
}

func (a *ApiBackend) subagentQueueSnapshot(ctx context.Context, parent string) (core.ManagedSessionSnapshot, bool, error) {
	handle, found, err := a.sessionHandleOf(ctx, parent)
	if err != nil {
		return core.ManagedSessionSnapshot{}, false, err
	}
	var snapshot *core.ManagedSessionSnapshot
	if found {
		snapshot = handle.View().Snapshot
	}
	if snapshot != nil && snapshot.SubagentQueueError != nil {
		queueError := *snapshot.SubagentQueueError
		if queueError == core.DelegationQueueConnecting {
			return core.ManagedSessionSnapshot{}, false, &delegationQueueConnecting{}
		}
		return core.ManagedSessionSnapshot{}, false, errors.New(queueError)
	}
	if snapshot == nil {
		return core.ManagedSessionSnapshot{}, false, nil
	}
	return *snapshot, true, nil
}

// inputProgressAmong reads the mailbox's part for among, or for every child
// of parent when among is nil.
func (a *ApiBackend) inputProgressAmong(ctx context.Context, parent string, snapshot *core.ManagedSessionSnapshot, among []string) (inputProgress, error) {
	// The snapshot that scheduled these tools includes preceding requests.
	// The actor publishes completion updates; forcing a sync here would
	// race the lease used to deliver those very completions.
	progress := inputProgress{}
	if snapshot != nil {
		progress = inputProgressFromSnapshot(snapshot)
	}
	type mailboxStatus struct {
		messages  []store.SubagentMailboxMessage
		projected map[string][]store.ProjectedMailboxDelivery
	}
	status, err := apiBlocking(ctx, "read sub-agent mailbox delivery status", func() (mailboxStatus, error) {
		messages, err := store.SubagentMailboxMessages(parent)
		if err != nil {
			return mailboxStatus{}, err
		}
		children := among
		if children == nil {
			children, err = store.ListSubagentIDs(parent)
			if err != nil {
				return mailboxStatus{}, err
			}
		}
		projected := make(map[string][]store.ProjectedMailboxDelivery, len(children))
		for _, child := range children {
			deliveries, err := store.ProjectedMailboxDeliveries(child)
			if err != nil {
				return mailboxStatus{}, err
			}
			projected[child] = deliveries
		}
		return mailboxStatus{messages: messages, projected: projected}, nil
	})
	if err != nil {
		return inputProgress{}, err
	}
	progress.addMailboxMessages(status.messages, status.projected)
	return progress, nil
}

func (a *ApiBackend) deliverSubagentInput(ctx context.Context, child string, message string, request *core.SubagentToolRequest, peerAccepted core.PeerEvidence) (subagentInputDelivery, error) {
	return a.deliverSubagentInputWithDeadline(ctx, child, message, request, peerAccepted, startDeadline)
}

func (a *ApiBackend) deliverSubagentInputWithDeadline(ctx context.Context, child string, message string, request *core.SubagentToolRequest, peerAccepted core.PeerEvidence, waitWindow time.Duration) (subagentInputDelivery, error) {
	peerBypass := core.PeerBypassesAdmission(peerAccepted)
	pickedUp := time.Now()
	if peerBypass {
		eventKey := core.ParentMessageEventKey(request.RequestID)
		gone, err := a.enqueueParentMessage(ctx, child, message, request, eventKey, &request.RequestID)
		if err != nil {
			return nil, err
		}
		if gone {
			return subagentInputDeliveryMailboxUncertain{}, nil
		}
		return subagentInputDeliveryMailbox{}, nil
	}
	// The window runs from this daemon's first look at the request. The
	// request's own creation stamp is not the start: it comes from the
	// parent's clock, and a request that waited in the durable queue while
	// the daemon was away (#1445) has spent no time with a child yet.
	deadline := pickedUp.Add(waitWindow)
	waitCtx, cancelWait := context.WithDeadline(ctx, deadline)
	defer cancelWait()
	// Until the input is in the child's outbox or worker, a park would stop
	// the child this delivery may wake for it.
	release := a.exports.HoldSessionInput(child)
	defer release()
	a.exports.CancelOrWaitIdleAutoSuspend(waitCtx, child)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if waitCtx.Err() != nil {
		return nil, errors.New("child was not ready for queued message within 30 minutes")
	}
	record, life, _, found := a.exports.ChildParkSnapshot(child)
	if !found {
		return nil, errors.New("child session no longer exists")
	}
	if life == core.ChildLifeClosing {
		return nil, errors.New("child session is closing; queued message was not delivered")
	}
	status, err := a.exports.StartupStatus(ctx, child)
	if err != nil {
		return nil, err
	}
	if failed, isFailed := status.(sessionruntime.StartStatusFailed); isFailed {
		return nil, fmt.Errorf("child startup failed: %s", failed.Message)
	}
	if err := ensureSubagentChildCanReceiveWorkObserved(ctx, &record, life, "message"); err != nil {
		return nil, parentUnsealedMoveGuidance(ctx, child, err)
	}

	eventKey := core.ParentMessageEventKey(request.RequestID)
	// Retries keep the first durable route even after config or worker changes.
	if peerAccepted.Mailbox {
		if _, err := a.enqueueParentMessage(ctx, child, message, request, eventKey, nil); err != nil {
			return nil, err
		}
		return subagentInputDeliveryMailbox{}, nil
	}
	mailboxRouteExists, priorOrdinal, priorAccepted, err := parentInputAcceptance(ctx, child, request.RequestID)
	if err != nil {
		return nil, err
	}
	if core.MessageRouteFor(mailboxRouteExists, peerAccepted.Mailbox, false, nil) == core.MessageRouteMailbox {
		if _, err := a.enqueueParentMessage(ctx, child, message, request, eventKey, nil); err != nil {
			return nil, err
		}
		return subagentInputDeliveryMailbox{}, nil
	}

	commandID := core.GeneratedPromptSubagentInputID(request.RequestID)
	if ordinal, accepted := acceptedTurn(priorOrdinal, priorAccepted); accepted {
		return subagentInputDeliveryTurn{ordinal: ordinal}, nil
	}

	// A known mailbox-capable worker can accept the durable outbox now.
	// When the worker is absent, wait for readiness before deciding
	// whether the resumed worker needs the legacy prompt route.
	route, err := a.sessions.ParentMessageRoute(ctx, child)
	if err != nil {
		return nil, err
	}
	if parentMessageUsesMailbox(route) {
		if _, err := a.enqueueParentMessage(ctx, child, message, request, eventKey, nil); err != nil {
			return nil, err
		}
		return subagentInputDeliveryMailbox{}, nil
	}

	for {
		// Rust's futures stop where they await when the caller drops them;
		// a cancelled context ends the loop here.
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		a.exports.CancelOrWaitIdleAutoSuspend(waitCtx, child)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if waitCtx.Err() != nil {
			return nil, errors.New("child was not ready for queued message within 30 minutes")
		}
		record, life, _, found := a.exports.ChildParkSnapshot(child)
		if life == core.ChildLifeClosing {
			return nil, errors.New("child session is closing; queued message was not delivered")
		}
		if !found {
			return nil, errors.New("child session no longer exists")
		}
		// A child whose startup failed is recorded as failed too; the
		// startup's own cause is the answer either way.
		start, err := a.StartStatus(ctx, child)
		if err != nil {
			return nil, err
		}
		if failed, isFailed := start.(sessionruntime.StartStatusFailed); isFailed {
			return nil, fmt.Errorf("child startup failed: %s", failed.Message)
		}
		if err := ensureSubagentChildCanReceiveWorkObserved(ctx, &record, life, "message"); err != nil {
			return nil, parentUnsealedMoveGuidance(ctx, child, err)
		}
		if !time.Now().Before(deadline) {
			return nil, errors.New("child was not ready for queued message within 30 minutes")
		}
		if _, pending := start.(sessionruntime.StartStatusPending); pending {
			sleepUnlessDone(waitCtx, inputPoll)
			continue
		}
		if core.UpgradeIsDraining() {
			sleepUnlessDone(waitCtx, 250*time.Millisecond)
			continue
		}
		if life == core.ChildLifeAutoSuspending {
			sleepUnlessDone(waitCtx, inputPoll)
			continue
		}
		if life.WantsWake() {
			_, err := a.unparkChild(waitCtx, child)
			var notReady *wakeNotReady
			switch {
			case err == nil:
			case ctx.Err() != nil:
				return nil, ctx.Err()
			case waitCtx.Err() != nil:
				return nil, errors.New("child was not ready for queued message within 30 minutes")
			case isUpgradeHandoffRefusal(err):
				slog.Debug("child wake admission deferred; retaining queued input", "child_session_id", child, "error", err)
				sleepUnlessDone(waitCtx, 250*time.Millisecond)
			// The wake was accepted and the child is starting under
			// its durable boot intent; slow readiness is not a failed
			// delivery. Wait for it within the delivery deadline. A
			// reattach can fail at once, so pause before asking again
			// rather than restarting the worker in a tight loop.
			case errors.As(err, &notReady):
				slog.Debug("accepted child wake is not ready yet; retaining queued input", "child_session_id", child, "error", err)
				sleepUnlessDone(waitCtx, inputPoll)
			default:
				return nil, err
			}
			continue
		}
		handlePtr, err := a.SessionHandle(ctx, child)
		if err != nil {
			return nil, err
		}
		if handlePtr == nil {
			sleepUnlessDone(waitCtx, 250*time.Millisecond)
			continue
		}
		handle := *handlePtr
		view := handle.View()
		if view.Error != nil && view.Error.Kind == wiretypes.ViewErrorKindTargetMissing {
			return nil, fmt.Errorf("child lost its target: %s", view.Error.Message)
		}
		if !view.Connected || view.Snapshot == nil || !view.Snapshot.Operational.Get().NativeSessionIsReady() {
			// The next round gets a new handle, whose first wait for a change
			// ends at once, so this has to be a pause.
			sleepUnlessDone(waitCtx, inputPoll)
			continue
		}
		submission, err := core.UpgradeActivityUnlessDraining("subagent input delivery")
		if err != nil {
			continue
		}
		delivery, delivered, err := a.submitChildInput(ctx, child, message, request, commandID, eventKey, &handle, submission)
		if err != nil {
			return nil, err
		}
		if delivered {
			return delivery, nil
		}
	}
}

// submitChildInput is the part of `deliver_subagent_input`'s loop that holds
// the submission admission: it ends with the admission released, as the
// loop's scope does. `delivered` false means the loop goes round again.
func (a *ApiBackend) submitChildInput(ctx context.Context, child string, message string, request *core.SubagentToolRequest, commandID string, eventKey string, handle *client.SessionHandle, submission *core.UpgradeWork) (subagentInputDelivery, bool, error) {
	defer submission.Release()
	// Synchronization materializes every accepted prompt before we
	// decide whether this request still needs a relay submission.
	if err := handle.SyncNow(ctx); err != nil {
		if failed := handle.View().Error; failed != nil &&
			(failed.Kind == wiretypes.ViewErrorKindProjectionIntegrity || failed.Kind == wiretypes.ViewErrorKindTargetMissing ||
				failed.Kind == wiretypes.ViewErrorKindUnverifiedEvents) {
			return nil, false, err
		}
		// Sync has no delivery side effect. A park may reserve the
		// actor after our view was read; wait for its new owner.
		slog.Debug("child not available for queued input yet", "child_session_id", child, "error", err)
		submission.Release()
		sleepUnlessDone(ctx, 100*time.Millisecond)
		return nil, false, nil
	}
	priorOrdinal, priorAccepted, err := promptAcceptance(ctx, child, commandID)
	if err != nil {
		return nil, false, err
	}
	if ordinal, accepted := acceptedTurn(priorOrdinal, priorAccepted); accepted {
		return subagentInputDeliveryTurn{ordinal: ordinal}, true, nil
	}
	route, err := a.sessions.ParentMessageRoute(ctx, child)
	if err != nil {
		return nil, false, err
	}
	if parentMessageUsesMailbox(route) {
		submission.Release()
		if _, err := a.enqueueParentMessage(ctx, child, message, request, eventKey, nil); err != nil {
			if isUpgradeHandoffRefusal(err) {
				sleepUnlessDone(ctx, 250*time.Millisecond)
				return nil, false, nil
			}
			return nil, false, err
		}
		return subagentInputDeliveryMailbox{}, true, nil
	}
	if a.exports.CloseIsRequested(child) {
		return nil, false, errors.New("child session is closing; queued message was not delivered")
	}
	var appliedOrdinal uint64
	if snapshot := handle.View().Snapshot; snapshot != nil {
		appliedOrdinal = snapshot.Materialized.AppliedEventOrdinal
	}
	ordinal, err := handle.Submit(ctx, commandID, core.RelayCommandPrompt{
		Prompt: []schema.ContentBlock{{Kind: schema.ContentBlockKindText, Text: &schema.TextContent{Text: message}}},
	})
	if err == nil {
		if ordinal > appliedOrdinal {
			a.exports.RecordSupervisorCheckin(child)
		}
		return subagentInputDeliveryTurn{ordinal: ordinal}, true, nil
	}
	var unconfirmed client.DeliveryUnconfirmed
	if errors.As(err, &unconfirmed) {
		// Never treat a missing acknowledgement as permission to
		// make a new prompt. Expose the uncertainty to the parent.
		return nil, false, fmt.Errorf("input delivery is unconfirmed; do not resend without checking the child: %w", err)
	}
	if _, life, _, found := a.exports.ChildParkSnapshot(child); found && life.WantsWake() {
		// The existing park admission explicitly refused the
		// command. Re-enter readiness with the same identity.
		submission.Release()
		sleepUnlessDone(ctx, 100*time.Millisecond)
		return nil, false, nil
	}
	return nil, false, err
}

// enqueueParentMessage writes the parent's message to the child's outbox. It
// answers whether the child was gone, which only a peer message
// (peerRequestID set) tolerates.
func (a *ApiBackend) enqueueParentMessage(ctx context.Context, child string, message string, request *core.SubagentToolRequest, eventKey string, peerRequestID *string) (bool, error) {
	peerBypass := peerRequestID != nil
	event := core.MailboxEvent{
		Key:         eventKey,
		Source:      "parent",
		Wake:        true,
		CreatedAtMs: uint64(max(request.CreatedAtMs, 0)),
		Body:        core.MailboxEventBodyParentMessage{Text: message},
	}
	eventJSON, err := core.SerdeJSON(event)
	if err != nil {
		return false, &inputDeliveryFailure{Via: "mailbox", source: err}
	}
	admission, err := core.UpgradeActivityUnlessDraining("subagent parent-message outbox write")
	if err != nil {
		return false, &inputDeliveryFailure{Via: "mailbox", source: err}
	}
	enqueued, err := apiBlocking(ctx, "enqueue parent message for child", func() (store.Enqueued, error) {
		defer admission.Release()
		if peerRequestID != nil {
			return store.EnqueuePeerMailboxEvent(eventKey, child, string(eventJSON), true, true, *peerRequestID)
		}
		return store.EnqueueMailboxEvent(eventKey, child, string(eventJSON), true, true)
	})
	if err != nil {
		return false, &inputDeliveryFailure{Via: "mailbox", source: err}
	}
	_, gone := enqueued.(store.EnqueuedTargetGone)
	if !peerBypass && gone {
		return false, &inputDeliveryFailure{
			Via:    "mailbox",
			source: fmt.Errorf("session %s no longer exists, so the message was not delivered", child),
		}
	}
	if _, inserted := enqueued.(store.EnqueuedInserted); inserted {
		a.exports.RecordSupervisorCheckin(child)
	}
	return gone, nil
}

func parentMessageUsesMailbox(route client.ParentMessageRoute) bool {
	var supported *bool
	switch route := route.(type) {
	// Launch registration owns a worker built for this daemon.
	case client.ParentMessageRouteStarting:
		trusted := true
		supported = &trusted
	case client.ParentMessageRoutePublished:
		if route.RelayProtocolVersion != nil {
			_, refused := store.TrustedParentMessageProtocolError(route.RelayProtocolVersion)
			trusted := !refused
			supported = &trusted
		}
	case client.ParentMessageRouteUnmanaged:
	}
	return core.MessageRouteFor(false, false, false, supported) == core.MessageRouteMailbox
}

func mailboxDeliveryNote(delivery *core.MailboxDeliveryMode) (string, bool) {
	return core.MailboxDeliveryNote(delivery)
}

//sumtype:decl
type targetResolutionScope interface{ isTargetResolutionScope() }

type targetResolutionScopeHuman struct{}

type targetResolutionScopeAgentPeer struct{}

type targetResolutionScopeAgentChild struct {
	owner string
}

// targetResolutionScopeOwnChildren permits only the owner's worker
// children: the sessions list_agents lists. A top-level peer or
// another agent's child is not a match, so it cannot make a prefix
// ambiguous or resolved-to; it is simply not this owner's child.
type targetResolutionScopeOwnChildren struct {
	owner string
}

func (targetResolutionScopeHuman) isTargetResolutionScope()       {}
func (targetResolutionScopeAgentPeer) isTargetResolutionScope()   {}
func (targetResolutionScopeAgentChild) isTargetResolutionScope()  {}
func (targetResolutionScopeOwnChildren) isTargetResolutionScope() {}

// sessionIDMatches is whether id is the requested id or a hexadecimal session
// id that starts with the requested hexadecimal prefix, ignoring case.
func sessionIDMatches(id string, requested string) bool {
	isHexText := func(text string) bool {
		for index := 0; index < len(text); index++ {
			if !isASCIIHexDigit(text[index]) {
				return false
			}
		}
		return true
	}
	return id == requested ||
		(isHexText(requested) && isHexText(id) && len(id) >= len(requested) && strings.EqualFold(id[:len(requested)], requested))
}

// Resolve a target within the caller's visibility and authorization scope.
func resolveSessionTarget(state *core.StateState, scope targetResolutionScope, requestedID string) (string, error) {
	_, human := scope.(targetResolutionScopeHuman)
	hiddenFromAgents := func(id string) bool {
		relation, found := state.Subagents.Get(id)
		return found && relation.Kind.IsHiddenFromAgents()
	}
	ownChildren, ownScope := scope.(targetResolutionScopeOwnChildren)
	isOwnWorkerChild := func(id string) bool {
		relation, found := state.Subagents.Get(id)
		return found && relation.ParentSessionID == ownChildren.owner && relation.Kind == core.SubagentKindWorker
	}
	if state.Sessions.ContainsKey(requestedID) {
		if !human && hiddenFromAgents(requestedID) {
			return "", core.RefusalUnusablef("target session %s does not exist or was destroyed", requestedID)
		}
		if ownScope && !isOwnWorkerChild(requestedID) {
			return "", core.RefusalUnusablef("target session %s does not exist or was destroyed", requestedID)
		}
		return requestedID, nil
	}

	if len(requestedID) < minSessionIDPrefixLength {
		return "", core.RefusalUnusablef("session id must be a full id or a prefix of at least %d hexadecimal characters", minSessionIDPrefixLength)
	}

	isHex := func(text string) bool {
		for index := 0; index < len(text); index++ {
			if !isASCIIHexDigit(text[index]) {
				return false
			}
		}
		return true
	}
	type permitted struct {
		id     string
		record *core.SessionRecord
	}
	const (
		refusedSelf            = "self"
		refusedForeignSubagent = "foreign_subagent"
	)
	var permittedMatches []permitted
	var refusedMatches []string
	if isHex(requestedID) {
		for id, record := range state.Sessions.All() {
			if !sessionIDMatches(id, requestedID) {
				continue
			}

			if !human && hiddenFromAgents(id) {
				continue
			}
			if ownScope && !isOwnWorkerChild(id) {
				continue
			}
			if child, isChild := scope.(targetResolutionScopeAgentChild); isChild {
				isSubagent := state.IsSubagentSession(id)
				relation, found := state.Subagents.Get(id)
				isOwnChild := found && relation.ParentSessionID == child.owner
				if isSubagent && !isOwnChild {
					refusedMatches = append(refusedMatches, refusedForeignSubagent)
					continue
				}
				if !isSubagent && id == child.owner {
					refusedMatches = append(refusedMatches, refusedSelf)
					continue
				}
			}
			permittedMatches = append(permittedMatches, permitted{id: id, record: record})
		}
	}

	switch {
	case len(permittedMatches) == 1:
		return permittedMatches[0].id, nil
	case len(permittedMatches) == 0 && len(refusedMatches) == 1:
		switch refusedMatches[0] {
		case refusedSelf:
			return "", core.RefusalUnusablef("a session cannot send a message to itself")
		case refusedForeignSubagent:
			return "", core.RefusalUnusablef("a session cannot message another session's sub-agent")
		}
		panic("all refused prefix matches have a refusal kind")
	case len(permittedMatches) == 0:
		return "", core.RefusalUnusablef("target session %s does not exist or was destroyed", requestedID)
	}
	candidates := make([]string, 0, len(permittedMatches))
	for _, match := range permittedMatches {
		candidates = append(candidates, fmt.Sprintf("%s (%s)", match.id, core.RustDebugString(match.record.MessageName())))
	}
	return "", core.RefusalUnusablef("session id prefix %s is ambiguous; matching sessions: %s",
		core.RustDebugString(requestedID), strings.Join(candidates, ", "))
}

// isASCIIHexDigit is `u8::is_ascii_hexdigit`.
func isASCIIHexDigit(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

func queuedSessionMessageResponse(sessionID string) server.SessionMessageResponse {
	note := queuedUntilStartupNote
	return server.SessionMessageResponse{
		SessionID: sessionID,
		Via:       "queued",
		Note:      &note,
	}
}

func sessionMessageIdentityConflict() error {
	return wiretypes.StartupPromptIdentityConflict{}
}

func sessionMessageIdentity(event *core.MailboxEvent) (string, string, error) {
	if body, ok := event.Body.(core.MailboxEventBodySessionMessage); ok && body.From.Type == core.SenderSession {
		return body.From.ID, body.Text, nil
	}
	return "", "", errors.New("session message is missing its sender")
}

func sessionMessageTitle(event *core.MailboxEvent) (string, error) {
	if body, ok := event.Body.(core.MailboxEventBodySessionMessage); ok && body.From.Type == core.SenderSession {
		return body.From.Title, nil
	}
	return "", errors.New("session message is missing its sender")
}

// parentInputAcceptance owns the durable route evidence used by retries.
func parentInputAcceptance(ctx context.Context, child, requestID string) (bool, uint64, bool, error) {
	mailbox, err := apiBlocking(ctx, "check existing parent-message route", func() (bool, error) {
		return store.MailboxEventExists(core.ParentMessageEventKey(requestID))
	})
	if err != nil || mailbox {
		return mailbox, 0, false, err
	}
	ordinal, accepted, err := promptAcceptance(ctx, child, core.GeneratedPromptSubagentInputID(requestID))
	return false, ordinal, accepted, err
}

func promptAcceptance(ctx context.Context, child string, command string) (uint64, bool, error) {
	type acceptance struct {
		ordinal  uint64
		accepted bool
	}
	result, err := apiBlocking(ctx, "reconcile sub-agent input", func() (acceptance, error) {
		ordinal, accepted, err := store.LoadPromptAcceptance(child, command)
		return acceptance{ordinal, accepted}, err
	})
	return result.ordinal, result.accepted, err
}

// Rust derives: Default
type inputProgress struct {
	pending map[string][]string
	// Children with a pending request read from the parent worker's in-memory
	// queue (as opposed to durable queued mailbox rows tracked by store marks).
	queuePending map[string]struct{}
	// Each delivery is the JSON object `list_agents` shows for one message
	// (Rust holds `serde_json::Value`s, which are always objects here).
	deliveries map[string][]jsonvalue.Object
	// See [`Self::queue_known`]. The default is unknown.
	queueKnown bool
}

// Rust: `InputProgress::from_snapshot`.
func inputProgressFromSnapshot(snapshot *core.ManagedSessionSnapshot) inputProgress {
	progress := inputProgress{
		pending:      map[string][]string{},
		queuePending: map[string]struct{}{},
		deliveries:   map[string][]jsonvalue.Object{},
		queueKnown:   true,
	}
	requests := slices.Clone(*snapshot.SubagentRequests.Get())
	slices.SortStableFunc(requests, func(left, right core.SubagentToolRequest) int {
		if left.CreatedAtMs != right.CreatedAtMs {
			if left.CreatedAtMs < right.CreatedAtMs {
				return -1
			}
			return 1
		}
		return strings.Compare(left.RequestID, right.RequestID)
	})
	for _, request := range requests {
		switch action := request.Action.(type) {
		case core.SubagentToolActionSendInput:
			progress.pending[action.ChildSessionID] = append(progress.pending[action.ChildSessionID], request.RequestID)
			progress.queuePending[action.ChildSessionID] = struct{}{}
		case core.SubagentToolActionSendMessage:
			progress.pending[action.ChildSessionID] = append(progress.pending[action.ChildSessionID], request.RequestID)
			progress.queuePending[action.ChildSessionID] = struct{}{}
		default:
		}
	}
	for _, result := range *snapshot.SubagentCompletions.Get() {
		if len(result.InputDelivery) == 0 {
			continue
		}
		parsed, err := jsonvalue.Parse(result.InputDelivery)
		if err != nil {
			continue
		}
		value, isObject := parsed.(jsonvalue.Object)
		if !isObject {
			continue
		}
		childValue, _ := value.Get("child_session_id")
		child, isString := childValue.(string)
		if !isString {
			continue
		}
		// These fields distinguish message results from spawn/close/wait.
		if _, found := value.Get("created_at_ms"); !found {
			continue
		}
		if _, found := value.Get("status"); !found {
			continue
		}
		value.Set("request_id", result.RequestID)
		via, hasVia := "", false
		if existing, found := value.Get("via"); found {
			via, hasVia = existing.(string)
		}
		if !hasVia {
			if kind, _ := value.Get("kind"); kind == "message" {
				via = "mailbox"
			} else {
				via = "turn"
			}
		}
		value.Set("via", via)
		// A historical completion cannot prove semantic mailbox delivery.
		if via == "mailbox" {
			if _, found := value.Get("event_key"); !found {
				value.Set("event_key", "subagent-message-"+result.RequestID)
			}
			if status, _ := value.Get("status"); status != "failed" {
				value.Set("status", "unknown")
			}
		}
		progress.deliveries[child] = append(progress.deliveries[child], value)
	}
	progress.sortDeliveries()
	return progress
}

func deliveriesNeedTimestamps(projected map[string][]store.ProjectedMailboxDelivery) bool {
	for _, deliveries := range projected {
		for _, delivery := range deliveries {
			if (delivery.FromParent || delivery.SenderSessionID != nil) && delivery.CreatedAtMs == nil {
				return true
			}
		}
	}
	return false
}

func (i *inputProgress) addMailboxMessages(messages []store.SubagentMailboxMessage, projected map[string][]store.ProjectedMailboxDelivery) {
	if i.pending == nil {
		i.pending = map[string][]string{}
	}
	if i.deliveries == nil {
		i.deliveries = map[string][]jsonvalue.Object{}
	}
	type timestampKey struct{ target, event string }
	timestamps := map[timestampKey]uint64{}
	if deliveriesNeedTimestamps(projected) {
		for _, row := range messages {
			var event struct {
				CreatedAtMs uint64 `json:"created_at_ms"`
			}
			if err := json.Unmarshal([]byte(row.EventJSON), &event); err == nil {
				timestamps[timestampKey{row.TargetSessionID, row.EventKey}] = event.CreatedAtMs
			}
		}
	}
	for _, child := range slices.Sorted(maps.Keys(projected)) {
		for _, delivery := range projected[child] {
			if !delivery.FromParent && delivery.SenderSessionID == nil {
				continue
			}
			key := delivery.EventKey
			requestID := strings.TrimPrefix(key, "subagent-message-")
			i.removeDelivery(child, requestID)
			status := string(delivery.Status)
			var createdAtMs uint64
			if delivery.CreatedAtMs != nil {
				createdAtMs = *delivery.CreatedAtMs
			} else {
				createdAtMs = timestamps[timestampKey{child, key}]
			}
			value := jsonvalue.Object{
				{Key: "request_id", Value: requestID},
				{Key: "event_key", Value: key},
				{Key: "created_at_ms", Value: createdAtMs},
				{Key: "status", Value: status},
				{Key: "via", Value: "mailbox"},
			}
			if delivery.DeliveryPath != nil {
				var path string
				switch *delivery.DeliveryPath {
				case core.ProjectedMailboxPathWake:
					path = "wake"
				case core.ProjectedMailboxPathPrompt:
					path = "prompt"
				case core.ProjectedMailboxPathToolHook:
					path = "tool_hook"
				case core.ProjectedMailboxPathSteering:
					path = "steering"
				}
				value.Set("delivery_path", path)
			}
			if delivery.CarrierCommandID != nil {
				value.Set("command_id", *delivery.CarrierCommandID)
			}
			if delivery.AcceptedOrdinal != nil {
				value.Set("accepted_ordinal", *delivery.AcceptedOrdinal)
			}
			if delivery.Reason != nil {
				value.Set("error", *delivery.Reason)
			}
			if delivery.Status == core.ProjectedMailboxStatusQueued {
				i.pending[child] = append(i.pending[child], requestID)
			} else if pending, found := i.pending[child]; found {
				i.pending[child] = slices.DeleteFunc(pending, func(id string) bool { return id == requestID })
			}
			i.deliveries[child] = append(i.deliveries[child], value)
		}
	}
	for child, pending := range i.pending {
		slices.Sort(pending)
		pending = slices.Compact(pending)
		if len(pending) == 0 {
			delete(i.pending, child)
		} else {
			i.pending[child] = pending
		}
	}
	i.sortDeliveries()
}

func (i *inputProgress) removeDelivery(child string, requestID string) {
	if deliveries, found := i.deliveries[child]; found {
		i.deliveries[child] = slices.DeleteFunc(deliveries, func(delivery jsonvalue.Object) bool {
			return jsonStringIs(delivery, "request_id", requestID)
		})
	}
}

// jsonStringIs is `value[key] == text` of a `serde_json::Value` object: a
// missing member reads as null, which is no string.
func jsonStringIs(value jsonvalue.Object, key string, text string) bool {
	member, _ := value.Get(key)
	held, isString := member.(string)
	return isString && held == text
}

// jsonAsI64 is `Value::as_i64`.
func jsonAsI64(value any) (int64, bool) {
	switch number := value.(type) {
	case int64:
		return number, true
	case uint64:
		if number <= math.MaxInt64 {
			return int64(number), true
		}
	}
	return 0, false
}

func (i *inputProgress) sortDeliveries() {
	for _, deliveries := range i.deliveries {
		slices.SortStableFunc(deliveries, func(left, right jsonvalue.Object) int {
			leftAt, _ := left.Get("created_at_ms")
			rightAt, _ := right.Get("created_at_ms")
			leftMs, leftOk := jsonAsI64(leftAt)
			rightMs, rightOk := jsonAsI64(rightAt)
			// An `Option` orders `None` first.
			switch {
			case leftOk != rightOk:
				if !leftOk {
					return -1
				}
				return 1
			case leftOk && leftMs != rightMs:
				if leftMs < rightMs {
					return -1
				}
				return 1
			}
			leftID, _ := left.Get("request_id")
			rightID, _ := right.Get("request_id")
			leftText, leftIsString := leftID.(string)
			rightText, rightIsString := rightID.(string)
			switch {
			case leftIsString != rightIsString:
				if !leftIsString {
					return -1
				}
				return 1
			}
			return strings.Compare(leftText, rightText)
		})
	}
}

func (i *inputProgress) hasPendingQueueRequest(child string) bool {
	_, ok := i.queuePending[child]
	return ok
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
}, auto ...bool) (string, *string, bool) {
	isAuto := len(auto) > 0 && auto[0]
	status := core.InputStatusObserved(record, core.ChildStatus{State: current.V0, Output: current.V1, Done: current.V2}, len(i.pending[child]) > 0, isAuto)
	return status.State, status.Output, status.Done
}

// Whether the parent's worker queue was read: the messages still queued
// in it and the outcome of every delivery made through it. It is not
// read while the parent has no session actor, or its actor has no
// snapshot yet, and then this progress holds only the mailbox's part.
// Unknown is not empty: a failure in the unread queue is not absent.
func (i *inputProgress) QueueKnown() bool {
	return i.queueKnown
}

// Every message delivery to the child that failed, oldest first. A
// delivery that succeeded later does not undo one that failed: the work
// in the failed message is still lost, so each one is news (#1459).
func (i *inputProgress) FailedDeliveries(child string) iter.Seq[failedDelivery] {
	return func(yield func(failedDelivery) bool) {
		for _, delivery := range i.deliveries[child] {
			if !jsonStringIs(delivery, "status", "failed") {
				continue
			}
			if jsonStringIs(delivery, "via", "mailbox") {
				if path, _ := delivery.Get("delivery_path"); path != nil {
					if _, isString := path.(string); isString {
						continue
					}
				}
			}
			requestID, _ := delivery.Get("request_id")
			requestText, _ := requestID.(string)
			failure, _ := delivery.Get("error")
			failureText, isString := failure.(string)
			if !isString {
				failureText = "delivery failed"
			}
			if !yield(failedDelivery{RequestID: requestText, Error: failureText, Delivery: delivery}) {
				return
			}
		}
	}
}

func (i *inputProgress) Annotate(child string, entry any) {
	i.AnnotatePending(child, entry)
	if deliveries, found := i.deliveries[child]; found {
		// Earlier parents already consume these field names.
		jsonObjectSet(entry, "message_deliveries", cloneDeliveries(deliveries))
		jsonObjectSet(entry, "input_deliveries", cloneDeliveries(deliveries))
	}
}

// compactDeliveredEntries is the `list_agents` compaction of api.rs: a model
// reads this list and confirms its latest messages here, so the three most
// recent final successes stay visible and older ones are omitted and
// counted. Without a history there is nothing to compact, and the delivery
// fields stay absent, as `Annotate` left them.
func compactDeliveredEntries(entry *jsonvalue.Object) {
	raw, found := entry.Get("message_deliveries")
	if !found {
		return
	}
	deliveries, isArray := raw.([]any)
	if !isArray {
		return
	}
	const recentSuccesses = 3
	successes := 0
	for _, delivery := range deliveries {
		if deliveryIsFinalSuccess(delivery) {
			successes++
		}
	}
	omitted := successes - recentSuccesses
	if omitted <= 0 {
		return
	}
	remaining := omitted
	kept := make([]any, 0, len(deliveries)-omitted)
	for _, delivery := range deliveries {
		if deliveryIsFinalSuccess(delivery) && remaining > 0 {
			remaining--
			continue
		}
		kept = append(kept, delivery)
	}
	entry.Set("message_deliveries", kept)
	if _, found := entry.Get("input_deliveries"); found {
		entry.Set("input_deliveries", slices.Clone(kept))
	}
	entry.Set("omitted_delivered_count", int64(omitted))
}

// deliveryIsFinalSuccess is `delivery["status"].as_str().is_some_and(
// is_final_success_delivery_status)`: a missing or non-string status is no
// success, as indexing a non-object reads null in Rust.
func deliveryIsFinalSuccess(delivery any) bool {
	object, ok := delivery.(jsonvalue.Object)
	if !ok {
		return false
	}
	status, _ := object.Get("status")
	text, ok := status.(string)
	return ok && core.IsFinalSuccessDeliveryStatus(text)
}

func (i *inputProgress) AnnotatePending(child string, entry any) {
	if pending, found := i.pending[child]; found {
		// Earlier parents already consume these field names.
		jsonObjectSet(entry, "pending_messages", pendingValue(pending))
		jsonObjectSet(entry, "pending_inputs", pendingValue(pending))
	}
}

// cloneDeliveries is `serde_json::json!(deliveries)`: a copy of the list.
func cloneDeliveries(deliveries []jsonvalue.Object) []any {
	copied := make([]any, 0, len(deliveries))
	for _, delivery := range deliveries {
		copied = append(copied, delivery.Clone())
	}
	return copied
}

// pendingValue is `serde_json::json!(pending)`: a copy of the list.
func pendingValue(pending []string) []any {
	return stringsValue(pending)
}

// One failed message delivery, as `list_agents` shows it.
type failedDelivery struct {
	RequestID string
	Error     string
	Delivery  any
}
