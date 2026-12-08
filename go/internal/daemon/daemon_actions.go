// Port of mj-daemon/src/daemon/actions.rs.

package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/anvilclient"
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

// Credential selection lives on the machine owning the profiles.
func transcriptionAuth(config *core.Config, preferred string) (string, bool) {
	return availableAuth(authPaths(config, preferred))
}

// Find candidate Codex subscription auth files, preferring the session's
// current profile and then sorting all remaining profile IDs.
func authPaths(config *core.Config, preferred string) []string {
	var ids []string
	for id, profile := range config.Profiles {
		if profile.Kind == core.HarnessKindCodex {
			ids = append(ids, id)
		}
	}
	slices.SortFunc(ids, func(left, right string) int {
		if leftOther, rightOther := left != preferred, right != preferred; leftOther != rightOther {
			if leftOther {
				return 1
			}
			return -1
		}
		return strings.Compare(left, right)
	})
	paths := make([]string, len(ids))
	for i, id := range ids {
		profile := config.Profiles[id]
		paths[i] = filepath.Join(profile.Home, profile.Kind.CredentialFileName())
	}
	return paths
}

// Return the first auth file containing complete ChatGPT-subscription OAuth
// tokens. API-key auth files are deliberately skipped.
func availableAuth(paths []string) (string, bool) {
	for _, path := range paths {
		auth, err := anvilclient.ReadAuthDotJSONAt(path)
		if err != nil {
			slog.Warn("could not inspect Codex dictation credentials", "error", err.Error())
			continue
		}
		if auth == nil || auth.Tokens == nil {
			continue
		}
		tokens := auth.Tokens
		if strings.TrimSpace(tokens.AccessToken) != "" &&
			strings.TrimSpace(tokens.RefreshToken) != "" &&
			strings.TrimSpace(tokens.AccountID) != "" {
			return path, true
		}
	}
	return "", false
}

func (r *RuntimeState) dismissNotification(ctx context.Context, sessionID string, target core.NotificationDismissal) (uint64, error) {
	runtimeArg, err := r.runtimePublication()
	if err != nil {
		return 0, err
	}
	switch target.(type) {
	case core.NotificationDismissalQuestion, core.NotificationDismissalFailure, core.NotificationDismissalStack:
		current, found := runtimeArg.Metadata.NotificationDismissals.Get(sessionID)
		// Rust compares the derived PartialEq of the exact dismissal; the
		// variants hold only plain values, so deep equality is the same.
		if !found || !reflect.DeepEqual(current, target) {
			return 0, core.RefusalPrecondition("notification is no longer current")
		}
	default:
	}
	var through *uint64
	var commandOrdinal *uint64
	switch target := target.(type) {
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
		ordinal, err := handle.Submit(ctx, fmt.Sprintf("dismiss-question-%d", completed),
			core.RelayCommandDismissQuestion{Question: target.Value})
		if err != nil {
			return 0, err
		}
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
			if entry.Kind == core.NotificationKindImportant && (through == nil || entry.CompletedOrdinal > *through) {
				value := entry.CompletedOrdinal
				through = &value
			}
		}
		handle, err := r.sessionManager.Session(ctx, sessionID)
		if err != nil {
			return 0, err
		}
		ordinal, err := handle.Submit(ctx, fmt.Sprintf("clear-notifications-%d", target.Revision),
			core.RelayCommandClearNotifications{Revision: target.Revision})
		if err != nil {
			return 0, err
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
