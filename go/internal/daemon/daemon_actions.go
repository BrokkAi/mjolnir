// Port of mj-daemon/src/daemon/actions.rs.

package daemon

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func handleAction(ctx context.Context, action client.DaemonAction, metadata *client.DaemonMetadata, state *RuntimeState, cancellation context.Context) (client.DaemonReply, error) {
	switch action.(type) {
	case client.DaemonActionPrepareUpgrade:
		if core.UpgradeGate().TryClose() {
			cancelToken(cancellation)
			return client.DaemonReplyDone{}, nil
		}
		return client.DaemonReplyUpgradePending{}, nil
	case client.DaemonActionProveIdentity:
		panic("internal error: entered unreachable code: identity proof is served before authentication")
	case client.DaemonActionPing:
		return client.DaemonReplyPong{}, nil
	case client.DaemonActionUpgradeBlockers:
		// Each blocker carries its count and age, so the waiting client can say
		// what the upgrade waits for and for how long.
		blockers := core.UpgradeBlockers()
		labels := make([]string, len(blockers))
		for i, blocker := range blockers {
			labels[i] = blocker.String()
		}
		return client.DaemonReplyUpgradeBlockers{Blockers: labels}, nil
	case client.DaemonActionLaunchIdentity:
		return client.DaemonReplyLaunchIdentity{ID: clonedPointer(state.launchID)}, nil
	case client.DaemonActionIdentity:
		return client.DaemonReplyIdentity{Identity: client.DaemonIdentity{
			InstanceID:   metadata.InstanceID,
			BuildVersion: metadata.BuildVersion,
			Placement:    metadata.Placement,
		}}, nil
	case client.DaemonActionStatus:
		state.pruneDeadClients()
		attached := func() int {
			attachments := state.attachments()
			defer state.attachmentsField.Unlock()
			return len(*attachments)
		}()
		return client.DaemonReplyStatus{Status: client.DaemonStatus{
			Pid:             metadata.Pid,
			StartedAt:       metadata.StartedAt,
			BuildVersion:    metadata.BuildVersion,
			AttachedClients: attached,
			PhoneStatus:     state.phoneStatus(),
		}}, nil
	case client.DaemonActionStop:
		if cancellation.Err() != nil {
			return client.DaemonReplyDone{}, nil
		}
		gate := core.UpgradeGate()
		gate.BeginDraining()
		// A destroy in flight was acknowledged as accepted and nothing
		// about it is durable, so the stop waits for it, up to a bound
		// (#1191). The reply does not wait.
		if gate.DestroysHoldTheStop() {
			goLogged("stop waits for destroys", func() {
				for gate.DestroysHoldTheStop() {
					time.Sleep(50 * time.Millisecond)
				}
				cancelToken(cancellation)
			})
		} else {
			cancelToken(cancellation)
		}
		return client.DaemonReplyDone{}, nil
	}
	return nil, fmt.Errorf("unknown daemon action %T", action)
}

func isUpgradeHandoffRefusal(errorArg error) bool {
	refusal, ok := core.RefusalOf(errorArg)
	if !ok {
		return false
	}
	code, ok := refusal.Code()
	return ok && code == core.HandoffRefusalCode
}

func (r *RuntimeState) dismissNotification(ctx context.Context, sessionID string, target core.NotificationDismissal) (uint64, error) {
	runtimeArg, err := r.runtimePublication()
	if err != nil {
		return 0, err
	}
	// Clients crossing an upgrade may still hold an exact legacy target.
	// Validate against the worker without advertising a dismissal on new cards.
	switch legacy := target.(type) {
	case core.NotificationDismissalQuestion:
		q, ok := semanticQuestion(&runtimeArg, sessionID)
		if !ok || q != legacy.Value || !supportsQuestionDismissal(runtimeArg.Sessions.GetShared(sessionID).Operational.Get(), &q) {
			return 0, core.RefusalPreconditionf("notification is no longer current").WithCode(core.NotificationStaleCode)
		}
	case core.NotificationDismissalStack:
		v := runtimeArg.Sessions.GetShared(sessionID)
		if v == nil || v.Operational == nil || v.Operational.Get().NotificationStack.Revision != legacy.Revision || !slices.ContainsFunc(v.Operational.Get().NotificationStack.Entries, func(e core.NotificationStackEntry) bool { return e.Kind == core.NotificationKindNeedsInput }) {
			return 0, core.RefusalPreconditionf("notification is no longer current").WithCode(core.NotificationStaleCode)
		}
	case core.NotificationDismissalFailure:
		current, found := runtimeArg.Metadata.NotificationDismissals.Get(sessionID)
		if !found || !reflect.DeepEqual(current, target) {
			return 0, core.RefusalPreconditionf("notification is no longer current").WithCode(core.NotificationStaleCode)
		}
	default:
	}
	var through *uint64
	var commandOrdinal *uint64
	switch target := target.(type) {
	case core.NotificationDismissalAnswer:
		return 0, r.dismissAnswer(sessionID, target)
	case core.NotificationDismissalWorkComplete:
		verdict := runtimeArg.Verdicts.GetShared(sessionID)
		if verdict == nil || verdict.WorkComplete == nil || verdict.WorkComplete.EpisodeID != target.EpisodeID {
			return 0, core.RefusalPreconditionf("notification is no longer current").WithCode(core.NotificationStaleCode)
		}
		dismissed, err := blocking(ctx, func() (bool, error) {
			return store.DismissWorkComplete(sessionID, target.EpisodeID, core.EpochMillis())
		})
		if err != nil {
			return 0, err
		}
		if !dismissed {
			return 0, core.RefusalPreconditionf("notification is no longer current").WithCode(core.NotificationStaleCode)
		}
		r.publishRevision()
		return 0, nil
	case core.NotificationDismissalFailure:
		if _, err := blocking(ctx, func() (struct{}, error) {
			return struct{}{}, store.DismissRecordedFailure(sessionID, target.Value)
		}); err != nil {
			return 0, err
		}
		return 0, nil
	case core.NotificationDismissalQuestion:
		completed := target.Value.CompletedOrdinal
		handle, err := r.sessionManager.Session(ctx, sessionID)
		if err != nil {
			return 0, err
		}
		commandID := fmt.Sprintf("dismiss-question-%d", completed)
		ordinal, err := handle.Submit(ctx, commandID,
			core.RelayCommandDismissQuestion{Question: target.Value})
		if err != nil {
			return 0, err
		}
		entry := core.NotificationStackEntry{CompletedOrdinal: completed, Kind: core.NotificationKindNeedsInput}
		var live *core.RelayOperationalState
		if view := runtimeArg.Sessions.GetShared(sessionID); view != nil && view.Operational != nil {
			live = view.Operational.Get()
			for _, item := range live.NotificationStack.Entries {
				if item.Kind == core.NotificationKindNeedsInput && item.CompletedOrdinal == completed {
					entry = item
					break
				}
			}
		}
		r.logQuestionDismissed(sessionID, commandID, "question", false, entry, live)
		through, commandOrdinal = &completed, &ordinal
	case core.NotificationDismissalReadThrough:
		value := target.Value
		through = &value
	case core.NotificationDismissalStack:
		view, found := runtimeArg.Sessions.Get(sessionID)
		if !found || view.Operational == nil {
			return 0, errors.New("notification stack session missing")
		}
		stack := view.Operational.Get().NotificationStack
		for _, entry := range stack.Entries {
			if entry.Kind == core.NotificationKindImportant && (through == nil || entry.ReadOrdinal() > *through) {
				value := entry.ReadOrdinal()
				through = &value
			}
		}
		handle, err := r.sessionManager.Session(ctx, sessionID)
		if err != nil {
			return 0, err
		}
		commandID := fmt.Sprintf("clear-notifications-%d", target.Revision)
		ordinal, err := handle.Submit(ctx, commandID,
			core.RelayCommandClearNotifications{Revision: target.Revision})
		if err != nil {
			return 0, err
		}
		hasImportant := false
		for _, entry := range stack.Entries {
			if entry.Kind == core.NotificationKindImportant {
				hasImportant = true
				break
			}
		}
		for _, entry := range stack.Entries {
			if entry.Kind == core.NotificationKindNeedsInput {
				r.logQuestionDismissed(sessionID, commandID, "stack", hasImportant, entry, view.Operational.Get())
			}
		}
		commandOrdinal = &ordinal
	}
	if through == nil {
		if commandOrdinal != nil {
			return *commandOrdinal, nil
		}
		return 0, nil
	}
	record, found := runtimeArg.Records.Get(sessionID)
	if !found {
		return 0, errors.New("session missing")
	}
	workspaceID := record.WorkspaceID
	completed := *through
	frontier, err := blocking(ctx, func() (uint64, error) {
		return store.PersistReadReceipt("notification-dismissal", workspaceID, sessionID, completed)
	})
	if err != nil {
		return 0, err
	}
	if commandOrdinal != nil {
		return *commandOrdinal, nil
	}
	return frontier, nil
}

// logQuestionDismissed records only accepted commands; assessment details are
// meaningful only for the exact turn whose question was dismissed.
func (r *RuntimeState) logQuestionDismissed(sessionID, commandID, dismissalKind string, mixed bool, entry core.NotificationStackEntry, live *core.RelayOperationalState) {
	fields := map[string]any{"session_id": sessionID, "command_id": commandID, "dismissal_kind": dismissalKind, "mixed_stack": mixed, "completed_ordinal": entry.CompletedOrdinal, "completed_at_ms": entry.CompletedAtMs, "question_message": nil, "source": "unknown"}
	if message, ok := entry.Message.(core.EntryMessageFound); ok {
		fields["question_message"] = message.Value
	} else if live != nil && live.OpenRequest != nil && live.OpenRequest.Question.CompletedOrdinal == entry.CompletedOrdinal && live.OpenRequest.QuestionMessage != nil {
		fields["question_message"] = *live.OpenRequest.QuestionMessage
	}
	if live != nil && live.Assessment != nil && live.Assessment.CompletedOrdinal == entry.CompletedOrdinal {
		a := live.Assessment
		fields["turn_id"], fields["assessment_revision"], fields["assessment_action"], fields["assessment_reason"] = a.TurnID, a.Revision, a.Action, a.Reason
		if a.Glide != nil {
			fields["glide"] = a.Glide
		}
		if a.Reason == "explicit_handoff_or_cancellation" {
			fields["source"] = "explicit_handoff"
		} else if a.Glide != nil {
			fields["source"] = "glide"
		}
		if entry.CompletedAtMs == 0 {
			fields["completed_at_ms"] = a.CompletedAtMs
		}
	}
	id := fmt.Sprintf("question-dismissed-%s-%s-%d", sessionID, commandID, entry.CompletedOrdinal)
	r.recordWorkCompleteDiagnostic(id, sessionID, "question-dismissed", "dismissed_without_answer", "dismissed", fields)
}
