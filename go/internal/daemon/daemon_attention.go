// Port of mj-daemon/src/daemon/attention.rs.

// The sole person-facing classification, applied at the common runtime publication.

package daemon

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Only publication calls this rule. Raw owner views are compared before attention
// is overlaid, so the overlay cannot make an unchanged input appear dirty.
func update(previous *client.RuntimeProjection, next *client.RuntimeProjection, committed *store.CommittedState) {
	panic("unported: mj-daemon/src/daemon/attention.rs update")
}

// Read receipts are durable before the worker reclaims any entries. The
// publication filters them immediately; losing a prune only delays cleanup.
func pruneReadNotifications(ctx context.Context, state *RuntimeState, cancellation context.Context) error {
	panic("unported: mj-daemon/src/daemon/attention.rs prune_read_notifications")
}

func unreadFrontier(runtimeArg *client.RuntimeProjection, id string) (uint64, bool) {
	panic("unported: mj-daemon/src/daemon/attention.rs unread_frontier")
}

// The request owner is the worker. Pre-64 workers retain the latest-turn rule;
// remove that compatibility branch when relay protocols below 64 are retired.
func semanticQuestion(runtimeArg *client.RuntimeProjection, id string) (core.InferredQuestion, bool) {
	panic("unported: mj-daemon/src/daemon/attention.rs semantic_question")
}

// Workers before open-request projection can dismiss only their current
// inferred assessment. Older workers may be unable to dismiss prose at all.
func supportsQuestionDismissal(live *core.RelayOperationalState, question *core.InferredQuestion) bool {
	panic("unported: mj-daemon/src/daemon/attention.rs supports_question_dismissal")
}

func currentConditionFailure(runtimeArg *client.RuntimeProjection, id string) bool {
	panic("unported: mj-daemon/src/daemon/attention.rs current_condition_failure")
}

func failedReview(reviews []*client.RuntimeReviewView) bool {
	panic("unported: mj-daemon/src/daemon/attention.rs failed_review")
}

func dismissal(runtimeArg *client.RuntimeProjection, id string, attention core.SessionAttention) core.NotificationDismissal {
	panic("unported: mj-daemon/src/daemon/attention.rs dismissal")
}

type attentionProjection struct {
	states  map[string]core.SessionAttention
	targets map[string]core.NotificationDismissal
	holders map[string]string
	cards   map[string]client.NotificationCard
}

func projectStates(runtimeArg *client.RuntimeProjection, ids map[string]struct{}, committed *store.CommittedState) attentionProjection {
	panic("unported: mj-daemon/src/daemon/attention.rs project_states")
}

// Older workers did not publish their completed reply id. The current
// turn's last text item can name its native id when it is in the projection.
func legacyCompletedReply(runtimeArg *client.RuntimeProjection, id string, completed uint64) core.EntryMessage {
	panic("unported: mj-daemon/src/daemon/attention.rs legacy_completed_reply")
}

func notificationCard(runtimeArg *client.RuntimeProjection, id string, attention core.SessionAttention, raisedQuestion *core.InferredQuestion, holder *string, native *struct {
	V0 string
	V1 *core.NativeAgentSummary
}, committed *store.CommittedState) (client.NotificationCard, bool) {
	panic("unported: mj-daemon/src/daemon/attention.rs notification_card")
}
