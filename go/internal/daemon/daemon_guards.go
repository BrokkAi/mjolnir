// Port of mj-daemon/src/daemon/guards.rs.

package daemon

import (
	"context"
	"fmt"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// A session has its own lifecycle operation in flight, so a fresh checkpoint
// would fight it. Callers that only need archived state (bundle export) fall
// back to the last durable checkpoint instead of failing (#1010).
//
// It names the operation and how long it has been running, because "something
// is busy" left people retrying an export with nothing to act on (#1010).
type sessionLifecycleBusy struct {
	SessionID  string
	Operation  string
	AgeSeconds uint64
}

// Rust: `Display::fmt`.
func (s *sessionLifecycleBusy) Error() string {
	return fmt.Sprintf("session %s is busy with a %s that started %ds ago", s.SessionID, s.Operation, s.AgeSeconds)
}

// Name a running operation and how long it has been running. A clock that has
// gone backwards must not print a nonsensical age, so it saturates at zero.
func describeLifecycleBusy(sessionID string, active *activeLifecycle) sessionLifecycleBusy {
	age := uint64(0)
	if now := epochSeconds(); now > active.startedAtEpochSeconds {
		age = now - active.startedAtEpochSeconds
	}
	return sessionLifecycleBusy{
		SessionID:  sessionID,
		Operation:  active.kind.label(),
		AgeSeconds: age,
	}
}

func ensureNoActiveLifecycle(state *RuntimeState) error {
	if busy, ok := state.anyLifecycleBusy(); ok {
		return fmt.Errorf("cannot rename configuration while %s", busy.Error())
	}
	return nil
}

func installRenamedController(state *RuntimeState, controllerArg controller.Controller) {
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		owner.installController(controllerArg)
		return struct{}{}
	})
	state.publishRevision()
}

func (r *RuntimeState) listWorkspaceDrafts(ctx context.Context) ([]client.WorkspaceDrafts, error) {
	drafts, err := blocking(ctx, store.ListAllDetachedDrafts)
	if err != nil {
		return nil, err
	}
	grouped := []client.WorkspaceDrafts{}
	sessions := r.sessionRecords()
	for _, draft := range drafts {
		workspaceID := draft.WorkspaceID
		preview := draftPreview(draft, &sessions)
		if last := len(grouped) - 1; last >= 0 && grouped[last].WorkspaceID == workspaceID {
			grouped[last].Drafts = append(grouped[last].Drafts, preview)
		} else {
			grouped = append(grouped, client.WorkspaceDrafts{
				WorkspaceID: workspaceID,
				Drafts:      []client.DraftPreview{preview},
			})
		}
	}
	return grouped, nil
}

func draftPreview(draft core.DetachedDraft, sessions *core.SnapshotMap[string, core.SessionRecord]) client.DraftPreview {
	var sessionTitle *string
	if draft.SessionID != nil {
		if session, ok := sessions.Get(*draft.SessionID); ok {
			title := session.ListedTitle()
			sessionTitle = &title
		}
	}
	return client.DraftPreview{
		ID:           draft.ID,
		SessionID:    draft.SessionID,
		SessionTitle: sessionTitle,
		Preview:      core.Preview(draft.Text),
		Source:       draft.Source,
		OwnerPid:     draft.OwnerPid,
		SavedAt:      draft.SavedAt,
	}
}
