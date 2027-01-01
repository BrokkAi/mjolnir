// Port of mj-client/src/runtime_feed.rs.

// Keyed runtime publications. A cursor belongs to one daemon incarnation.
//
// This file also holds the JSON helpers the wire-type files and client share
// (FeedMarshalJSON, FeedObjectFields, FeedDecodeStruct, SortedStringSet):
// serde's wire forms that encoding/json does not produce by itself.

package wiretypes

import (
	"bytes"
	"cmp"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"iter"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// FeedMarshalJSON encodes v as serde_json does for the shapes here: without
// encoding/json's HTML escaping of <, > and &.
func FeedMarshalJSON(v any) ([]byte, error) {
	var b bytes.Buffer
	encoder := json.NewEncoder(&b)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), nil
}

// FeedObjectFields reads a JSON object's members, as a serde struct or
// internally tagged enum reads them.
func FeedObjectFields(data []byte) (map[string]json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return nil, err
	}
	if fields == nil {
		return nil, errors.New("invalid type: null, expected a JSON object")
	}
	return fields, nil
}

// FeedDecodeStruct decodes data into v, a plain alias of a struct without
// its custom methods, as serde derives a struct's Deserialize: each of
// required must be present (serde's "missing field" for a field that is
// neither an Option nor #[serde(default)]), and with denyUnknown a field v
// does not declare is refused (#[serde(deny_unknown_fields)]).
func FeedDecodeStruct(data []byte, v any, denyUnknown bool, required ...string) error {
	fields, err := FeedObjectFields(data)
	if err != nil {
		return err
	}
	for _, name := range required {
		if _, ok := fields[name]; !ok {
			return fmt.Errorf("missing field `%s`", name)
		}
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	if denyUnknown {
		decoder.DisallowUnknownFields()
	}
	return decoder.Decode(v)
}

// SortedStringSet is a BTreeSet<String>: a set of names that serializes as
// a sorted JSON array.
type SortedStringSet map[string]struct{}

func (s SortedStringSet) MarshalJSON() ([]byte, error) { return core.SerdeJSON(s) }

func (s SortedStringSet) MarshalJSONTo(enc *jsontext.Encoder) error {
	if err := enc.WriteToken(jsontext.BeginArray); err != nil {
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(s)) {
		if err := enc.WriteToken(jsontext.String(name)); err != nil {
			return err
		}
	}
	return enc.WriteToken(jsontext.EndArray)
}

func (s *SortedStringSet) UnmarshalJSON(data []byte) error {
	var names []string
	if err := json.Unmarshal(data, &names); err != nil {
		return err
	}
	if names == nil {
		return errors.New("invalid type: null, expected a sequence")
	}
	set := make(SortedStringSet, len(names))
	for _, name := range names {
		set[name] = struct{}{}
	}
	*s = set
	return nil
}

// RuntimeCursor is a client's position in one daemon incarnation's feed.
type RuntimeCursor struct {
	// AlertSequence is the durable alert frontier acknowledged by this
	// client.
	AlertSequence uint64 `json:"alert_sequence"`
	Incarnation   string `json:"incarnation"`
	Sequence      uint64 `json:"sequence"`
	// SubagentParents is the families whose historical session rows belong
	// to this cursor's view.
	SubagentParents SortedStringSet `json:"subagent_parents,omitempty"`
}

func (c RuntimeCursor) MarshalJSON() ([]byte, error) { return core.SerdeJSON(c) }

func (c RuntimeCursor) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RuntimeCursor
	return core.SerdeEncode(enc, plain(c))
}

func (c *RuntimeCursor) UnmarshalJSON(data []byte) error {
	type plain RuntimeCursor
	var value plain
	if err := FeedDecodeStruct(data, &value, false, "incarnation", "sequence"); err != nil {
		return err
	}
	*c = RuntimeCursor(value)
	return nil
}

// Equal is Rust's derived PartialEq.
func (c RuntimeCursor) Equal(other RuntimeCursor) bool {
	return c.AlertSequence == other.AlertSequence && c.Incarnation == other.Incarnation &&
		c.Sequence == other.Sequence && maps.Equal(c.SubagentParents, other.SubagentParents)
}

// RuntimeBootstrap is one atomic runtime snapshot used to start a replica
// without another download. Unknown fields are refused.
type RuntimeBootstrap struct {
	Cursor     RuntimeCursor     `json:"cursor"`
	Projection RuntimeProjection `json:"projection"`
}

func (b *RuntimeBootstrap) UnmarshalJSON(data []byte) error {
	type plain RuntimeBootstrap
	return FeedDecodeStruct(data, (*plain)(b), true, "cursor", "projection")
}

func (b RuntimeBootstrap) IntoReplica() RuntimeReplica {
	cursor := b.Cursor
	published := max(b.Cursor.AlertSequence, b.Projection.Metadata.AlertHighSequence)
	return RuntimeReplica{Cursor: &cursor, Projection: b.Projection, PublishedAlertSequence: &published}
}

// SessionVerdict is session facts and action offers from the daemon's
// capture. Every field defaults when absent (serde default).
type SessionVerdict struct {
	// WaitingFor is the agent's answer for an otherwise idle row.
	WaitingFor        string                      `json:"waiting_for,omitempty"`
	Transition        *core.SessionTransitionKind `json:"transition"`
	TransitionFailure *core.SessionTransitionKind `json:"transition_failure"`
	LiveDashboard     bool                        `json:"live_dashboard"`
	NeedsPerson       bool                        `json:"needs_person"`
	MoveQueueHeld     bool                        `json:"move_queue_held"`
	MoveRetry         bool                        `json:"move_retry"`
	// OwnIdle covers this worker, including its native agents. SubtreeIdle
	// also requires idle managed descendants and no outstanding review work.
	OwnIdle     bool `json:"idle"`
	SubtreeIdle bool `json:"subtree_idle"`
	// DescendantsIdleBlocked is daemon-internal state recording whether any
	// live descendant or subagent background hold prevents SubtreeIdle, even
	// when WorkingDescendants is 0 (for example a disconnected descendant or
	// one holding a user shell). Used when wait refreshes a lagging own verdict.
	DescendantsIdleBlocked bool `json:"-"`
	// DescendantsBusy is daemon-internal state: a live descendant is busy or
	// a subagent background hold is open. A descendant that is only
	// unreachable or in transition does not set it, so attention can tell a
	// busy subtree from one whose state is merely unknown.
	DescendantsBusy bool `json:"-"`
	// DescendantsDisconnected is whether a live descendant, a sub-agent or a
	// native agent, is disconnected. The session says so in its status
	// instead of working.
	DescendantsDisconnected bool                     `json:"descendants_disconnected,omitempty"`
	WorkComplete            *core.WorkCompleteNotice `json:"work_complete,omitempty"`
	Working                 bool                     `json:"working"`
	// ReviewWorking defaults to false and is omitted when false.
	ReviewWorking     bool         `json:"review_working,omitempty"`
	ActiveWork        bool         `json:"active_work"`
	Unfinished        bool         `json:"unfinished"`
	Interrupt         bool         `json:"interrupt"`
	InterruptShell    bool         `json:"interrupt_shell,omitempty"`
	InterruptMember   bool         `json:"interrupt_member"`
	InterruptAll      bool         `json:"interrupt_all"`
	InterruptCount    int          `json:"interrupt_count"`
	StartReview       SessionOffer `json:"start_review,omitempty"`
	PushBranch        SessionOffer `json:"push_branch,omitempty"`
	Stop              SessionOffer `json:"stop"`
	Restart           SessionOffer `json:"restart"`
	MoveSession       SessionOffer `json:"move_session"`
	ChangeWorkspace   SessionOffer `json:"change_workspace"`
	ContainerSettings SessionOffer `json:"container_settings"`
	Resume            SessionOffer `json:"resume"`
	// The two wire fields distinguish an upgrade from a failed Destroy.
	// Readers use RecoveryHold for the common decision.
	ContainerUpgrade core.RecoveryHold `json:"container_upgrade,omitempty"`
	FailedDestroy    bool              `json:"failed_destroy,omitempty"`
	// ContainerUpgradeRetry offers the retry of a committed container
	// upgrade; omitted when hidden.
	ContainerUpgradeRetry SessionOffer `json:"container_upgrade_retry,omitempty"`
	// RecoveryAvailable is omitted when false.
	RecoveryAvailable bool `json:"recovery_available,omitempty"`
	LiveCheckout      bool `json:"live_checkout,omitempty"`
	// PublishedMirrorAtMs is omitted when absent.
	PublishedMirrorAtMs *int64 `json:"published_mirror_at_ms,omitempty"`
	WorkingChildren     int    `json:"working_children"`
	// WorkingDescendants defaults to 0 when absent (serde default).
	WorkingDescendants int `json:"working_descendants"`
	UnfinishedChildren int `json:"unfinished_children"`
}

// SetRecoveryHold keeps the existing container_upgrade wire values specific
// to upgrades. Only a committed upgrade can be retried.
func (v *SessionVerdict) SetRecoveryHold(hold core.RecoveryHold, operation SessionOffer) {
	v.ContainerUpgrade = hold
	v.FailedDestroy = hold == core.RecoveryHoldFailedDestroy
	if v.FailedDestroy {
		v.ContainerUpgrade = core.RecoveryHoldNone
	}
	v.ContainerUpgradeRetry = SessionOfferHidden
	if hold == core.RecoveryHoldCommittedUpgrade {
		v.ContainerUpgradeRetry = operation
	}
}

func (v SessionVerdict) RecoveryHold() core.RecoveryHold {
	if v.FailedDestroy {
		return core.RecoveryHoldFailedDestroy
	}
	return v.ContainerUpgrade
}

func (v SessionVerdict) MarshalJSON() ([]byte, error) { return core.SerdeJSON(v) }

func (v SessionVerdict) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain SessionVerdict
	return core.SerdeEncode(enc, plain(v))
}

// Equal is Rust's derived PartialEq.
func (v SessionVerdict) Equal(other SessionVerdict) bool {
	left, right := v, other
	left.WorkComplete, right.WorkComplete = nil, nil
	left.Transition, right.Transition = nil, nil
	left.TransitionFailure, right.TransitionFailure = nil, nil
	left.PublishedMirrorAtMs, right.PublishedMirrorAtMs = nil, nil
	return left == right && QuotaOptionalEqual(v.WorkComplete, other.WorkComplete) && QuotaOptionalEqual(v.Transition, other.Transition) &&
		QuotaOptionalEqual(v.TransitionFailure, other.TransitionFailure) &&
		QuotaOptionalEqual(v.PublishedMirrorAtMs, other.PublishedMirrorAtMs)
}

// SessionOffer is whether a session action is offered, and why not.
// Serialized snake_case; the zero value is the default, Hidden.
type SessionOffer int

const (
	SessionOfferHidden SessionOffer = iota
	SessionOfferReady
	SessionOfferMoveQueueHeld
	SessionOfferTransitioning
	SessionOfferTransitionFailed
	SessionOfferOperationInProgress
	SessionOfferNoRecoveryCopy
	SessionOfferNoOtherWorkspace
	SessionOfferActive
	SessionOfferMoveEnvironmentRetained
	SessionOfferPlainDirectory
	SessionOfferNoReviewers
	SessionOfferWorkerUnavailable
	SessionOfferWorkerTooOld
	SessionOfferNoLiveCheckout
)

var sessionOfferNames = [...]string{
	"hidden", "ready", "move_queue_held", "transitioning", "transition_failed",
	"operation_in_progress", "no_recovery_copy", "no_other_workspace", "active",
	"move_environment_retained", "plain_directory", "no_reviewers", "worker_unavailable", "worker_too_old", "no_live_checkout",
}

func (o SessionOffer) MarshalText() ([]byte, error) {
	if o < 0 || int(o) >= len(sessionOfferNames) {
		return nil, fmt.Errorf("unknown session offer %d", o)
	}
	return []byte(sessionOfferNames[o]), nil
}

func (o *SessionOffer) UnmarshalText(text []byte) error {
	index := slices.Index(sessionOfferNames[:], string(text))
	if index < 0 {
		quoted := make([]string, len(sessionOfferNames))
		for i, name := range sessionOfferNames {
			quoted[i] = "`" + name + "`"
		}
		return fmt.Errorf("unknown variant `%s`, expected one of %s", text, strings.Join(quoted, ", "))
	}
	*o = SessionOffer(index)
	return nil
}

// Offered is whether the action is offered.
func (o SessionOffer) Offered() bool { return o == SessionOfferReady }

// SessionTransitionReason is shared by the review and branch push offers
// and the push request's refusal.
func SessionTransitionReason() l10n.Message {
	return l10n.Msg("a session transition is in progress")
}

// ReviewReason words the daemon's offer. A plain directory has a more
// specific reason on the project record.
func (o SessionOffer) ReviewReason() *l10n.Message {
	var reason l10n.Message
	switch o {
	case SessionOfferNoReviewers:
		reason = core.NoReviewersReviewOff()
	case SessionOfferWorkerTooOld:
		reason = l10n.Msg("The session's worker is too old for review. Restart the session.")
	case SessionOfferWorkerUnavailable:
		reason = l10n.Msg("the live session is unavailable")
	case SessionOfferTransitioning:
		reason = SessionTransitionReason()
	default:
		return nil
	}
	return &reason
}

// RuntimeProjection is the daemon's runtime publication.
type DashboardIdleSnapshot struct {
	OwnState         core.DashboardIdleState
	SubtreeState     core.DashboardIdleState
	SubtreeAgentBusy bool
	OwnAgentBusy     bool
	Held             bool
	Blockers         []string
}

type RuntimeProjection struct {
	// Incarnation is the daemon a replica's publication came from, read from
	// the replica's cursor (TakePublication). Counters in the projection that
	// every daemon starts again compare only within one incarnation. Never on
	// the wire: a frame's cursor carries it.
	Incarnation           string                                          `json:"-"`
	PriorityNotifications *core.PriorityNotifications                     `json:"priority_notifications,omitempty"`
	PriorityActivity      *core.PriorityActivity                          `json:"priority_activity,omitempty"`
	ActivityNativeSeq     int64                                           `json:"-"`
	ActivityLaunches      []core.ActivityFeedEntry                        `json:"-"`
	ActivityIndexed       bool                                            `json:"-"`
	ActivityFailureTimes  core.SnapshotMap[string, int64]                 `json:"-"`
	LiveFormSessions      core.SnapshotMap[string, struct{}]              `json:"-"`
	ActivityForms         []core.ActivityFeedEntry                        `json:"-"`
	ActivityDecisionSeq   int64                                           `json:"-"`
	ActivityOpenCards     core.SnapshotMap[string, core.DecisionCard]     `json:"-"`
	LegacyImportant       map[string]uint64                               `json:"-"`
	ActivityMutedCards    core.SnapshotMap[string, NotificationCard]      `json:"-"`
	ActivityWork          map[string]core.WorkCompleteNotice              `json:"-"`
	ActivityCutoffs       map[string]uint64                               `json:"-"`
	DashboardIdle         core.SnapshotMap[string, DashboardIdleSnapshot] `json:"-"`
	SessionNameSuffixes   core.SnapshotMap[string, string]                `json:"-"`
	SubagentParents       SortedStringSet                                 `json:"subagent_parents"`
	// Revision is the legacy ordering shared with one-shot management
	// responses.
	Revision          uint64                                            `json:"revision"`
	Records           core.SnapshotMap[string, core.SessionRecord]      `json:"records"`
	EnvironmentOwners core.SnapshotMap[string, string]                  `json:"environment_owners"`
	Subagents         core.SnapshotMap[string, core.SubagentMetadata]   `json:"subagents"`
	Sessions          core.SnapshotMap[string, RuntimeSessionView]      `json:"sessions"`
	Verdicts          core.SnapshotMap[string, SessionVerdict]          `json:"verdicts"`
	Moves             core.SnapshotMap[string, core.MoveOperation]      `json:"moves"`
	NativeAgents      core.SnapshotMap[string, core.NativeAgentSummary] `json:"native_agents"`
	SessionCPU        core.SnapshotMap[string, SessionCpuView]          `json:"session_cpu"`
	Metadata          RuntimeMetadata                                   `json:"metadata"`
	// Transcripts is each live session's transcript tail. Never part of a
	// snapshot frame: sixty tails can be hundreds of megabytes. A client
	// fetches the tails it needs at its cursor, then follows them through
	// deltas.
	Transcripts core.SnapshotMap[string, SessionTail] `json:"-"`
	// DecisionCards is the daemon's open Decision Cards by decision ID.
	// Never part of a snapshot frame or bootstrap: the collection has no
	// size bound, so a client streams it one card per line at its cursor
	// (StreamDecisionCards), then follows it through deltas.
	DecisionCards core.SnapshotMap[string, core.DecisionCard] `json:"-"`
}

func (p RuntimeProjection) MarshalJSON() ([]byte, error) { return core.SerdeJSON(p) }

func (p RuntimeProjection) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RuntimeProjection
	value := plain(p)
	if value.SubagentParents == nil {
		value.SubagentParents = SortedStringSet{}
	}
	wrapped := struct {
		plain
		EnvironmentOwners *core.SnapshotMap[string, string] `json:"environment_owners,omitempty"`
	}{plain: value}
	if !value.EnvironmentOwners.IsEmpty() {
		wrapped.EnvironmentOwners = &value.EnvironmentOwners
	}
	return core.SerdeEncode(enc, wrapped)
}

// Equal is Rust's derived PartialEq.
func (p *RuntimeProjection) Equal(other *RuntimeProjection) bool {
	return reflect.DeepEqual(p.PriorityNotifications, other.PriorityNotifications) && reflect.DeepEqual(p.PriorityActivity, other.PriorityActivity) && maps.Equal(p.SubagentParents, other.SubagentParents) && p.Revision == other.Revision &&
		p.Records.Equal(other.Records, feedJSONEqual[core.SessionRecord]) &&
		p.EnvironmentOwners.Equal(other.EnvironmentOwners, feedComparableEqual[string]) &&
		p.Subagents.Equal(other.Subagents, feedJSONEqual[core.SubagentMetadata]) &&
		p.Sessions.Equal(other.Sessions, runtimeSessionViewEqual) &&
		p.Verdicts.Equal(other.Verdicts, sessionVerdictEqual) &&
		p.Moves.Equal(other.Moves, feedJSONEqual[core.MoveOperation]) &&
		p.NativeAgents.Equal(other.NativeAgents, feedJSONEqual[core.NativeAgentSummary]) &&
		p.SessionCPU.Equal(other.SessionCPU, feedJSONEqual[SessionCpuView]) &&
		p.Metadata.Equal(&other.Metadata) &&
		p.Transcripts.Equal(other.Transcripts, sessionTailEqual) &&
		p.DecisionCards.Equal(other.DecisionCards, feedJSONEqual[core.DecisionCard])
}

// feedJSONEqual is a type's PartialEq read as the values' serialized forms,
// for the record types the feed only compares.
func feedJSONEqual[T any](a, b *T) bool {
	if a == b {
		return true
	}
	left, leftErr := SettingsToValue(a)
	right, rightErr := SettingsToValue(b)
	return leftErr == nil && rightErr == nil && SettingsEqual(left, right)
}

func feedComparableEqual[T comparable](a, b *T) bool { return *a == *b }

func sessionVerdictEqual(a, b *SessionVerdict) bool { return a.Equal(*b) }

// RuntimeSessionViewEqual is RuntimeSessionView's PartialEq, for the daemon's
// diffs of the sessions map.
func RuntimeSessionViewEqual(a, b *RuntimeSessionView) bool { return runtimeSessionViewEqual(a, b) }

// runtimeSessionViewEqual is RuntimeSessionView's PartialEq: its serialized
// fields and the in-process ones serde skips.
func runtimeSessionViewEqual(a, b *RuntimeSessionView) bool {
	if (a.Materialized == nil) != (b.Materialized == nil) {
		return false
	}
	if a.Materialized != nil && !a.Materialized.Equal(*b.Materialized, feedJSONEqual[RuntimeMaterializedSession]) {
		return false
	}
	return a.MaterializedOnly == b.MaterializedOnly && feedJSONEqual(a, b)
}

func (p *RuntimeProjection) UnmarshalJSON(data []byte) error {
	type plain RuntimeProjection
	var value plain
	if err := FeedDecodeStruct(data, &value, false,
		"revision", "records", "subagents", "sessions", "moves", "native_agents", "metadata"); err != nil {
		return err
	}
	*p = RuntimeProjection(value)
	return nil
}

// ForSubagentParents publishes row detail for live work and the families
// the client has opened. Compact relationship metadata remains available for
// counts/navigation.
func (p *RuntimeProjection) ForSubagentParents(parents map[string]struct{}) RuntimeProjection {
	return NewScopedProjection(p, maps.Clone(parents)).Projection
}

// ScopedProjection is a projection scoped to opened families, with the
// inputs its selection read. Advance scopes a later publication from what
// changed between the two, so a terminal's poll costs its changes rather
// than the whole history.
type ScopedProjection struct {
	Projection RuntimeProjection
	selection  scopeSelection
}

// scopeSelection is what decides membership besides each session's own
// record and relation.
type scopeSelection struct {
	// decisionCounts is the open Decision Cards of each session. It is kept
	// from one selection to the next by the cards that changed, never by
	// walking them all.
	decisionCounts core.SnapshotMap[string, int]
	// operations includes lifecycle, move and retained Activity references.
	operations map[string]struct{}
	// ancestors is the opened parents and all of their ancestors.
	ancestors map[string]struct{}
}

// scopeSelectionOf is the selection for full: the base, and the cards counted.
func scopeSelectionOf(full *RuntimeProjection, parents map[string]struct{}) scopeSelection {
	selection := scopeSelectionBaseOf(full, parents)
	for _, card := range full.DecisionCards.All() {
		count, _ := selection.decisionCounts.Get(card.SessionID)
		selection.decisionCounts.Insert(card.SessionID, count+1)
	}
	return selection
}

// scopeSelectionBaseOf is the selection without the cards: the sessions with
// an operation and the opened families' ancestors.
func scopeSelectionBaseOf(full *RuntimeProjection, parents map[string]struct{}) scopeSelection {
	operations := map[string]struct{}{}
	for item := range core.PriorityReferences(full.PriorityNotifications, full.PriorityActivity) {
		if item.Kind != core.PriorityKindLaunch {
			if item.SessionID != "" {
				operations[item.SessionID] = struct{}{}
			}
			if item.TargetSessionID != "" {
				operations[item.TargetSessionID] = struct{}{}
			}
			if item.Form != nil && item.Form.Holder != "" {
				operations[item.Form.Holder] = struct{}{}
			}
		}
	}
	for _, operation := range full.Metadata.Lifecycles {
		operations[operation.SessionID] = struct{}{}
	}
	for id, operation := range full.Moves.All() {
		if operation.IsActive() {
			operations[id] = struct{}{}
		}
	}
	ancestors := maps.Clone(parents)
	if ancestors == nil {
		ancestors = map[string]struct{}{}
	}
	for parent := range parents {
		id := parent
		seen := map[string]struct{}{}
		for {
			if _, repeated := seen[id]; repeated {
				break
			}
			seen[id] = struct{}{}
			relation := full.Subagents.GetShared(id)
			if relation == nil {
				break
			}
			ancestors[relation.ParentSessionID] = struct{}{}
			id = relation.ParentSessionID
		}
	}
	return scopeSelection{operations: operations, ancestors: ancestors}
}

func (s *scopeSelection) keeps(full *RuntimeProjection, parents map[string]struct{}, id string) bool {
	record := full.Records.GetShared(id)
	if record == nil {
		return false
	}
	relation := full.Subagents.GetShared(id)
	inFamily := false
	if relation != nil {
		_, inFamily = parents[relation.ParentSessionID]
	}
	var live bool
	if relation == nil {
		live = record.State != core.SessionStateStopped
	} else {
		live = record.State != core.SessionStateStopped && record.State != core.SessionStateParked
	}
	// Notification membership is the daemon's served answer, including
	// stopped sessions that have no live Sessions-pane row.
	notification := false
	if relation == nil {
		if attention := full.Metadata.SessionAttention.GetShared(id); attention != nil {
			switch *attention {
			case core.SessionAttentionNeedsInput, core.SessionAttentionImportant,
				core.SessionAttentionFailed, core.SessionAttentionUnreachable:
				notification = true
			default:
			}
		}
	}
	_, operation := s.operations[id]
	_, ancestor := s.ancestors[id]
	decision := s.decisionCounts.ContainsKey(id)
	return notification || operation || decision || (!record.Archived && (live || inFamily || ancestor))
}

// keepsRelation: relationships stay for counts and navigation unless their
// session is archived. A lifecycle can retain an archived row; its
// relationship stays too, so clients still recognize it as a child
// throughout cleanup.
func keepsRelation(full *RuntimeProjection, id string, rowKept bool) bool {
	if rowKept {
		return true
	}
	record := full.Records.GetShared(id)
	return record != nil && !record.Archived
}

// NewScopedProjection scopes full to the families parents opened.
func NewScopedProjection(full *RuntimeProjection, parents map[string]struct{}) ScopedProjection {
	if parents == nil {
		parents = map[string]struct{}{}
	}
	selection := scopeSelectionOf(full, parents)
	result := *full
	result.PriorityActivity = core.TerminalPriorityActivity(full.PriorityActivity)
	result.Records = full.Records.Filtered(func(id string, _ *core.SessionRecord) bool {
		return selection.keeps(full, parents, id)
	})
	result.SubagentParents = SortedStringSet(parents)
	kept := result.Records
	result.EnvironmentOwners = full.EnvironmentOwners.Filtered(func(id string, _ *string) bool {
		return kept.ContainsKey(id)
	})
	result.Subagents.Retain(func(id string, _ *core.SubagentMetadata) bool {
		return keepsRelation(full, id, kept.ContainsKey(id))
	})
	result.Sessions = full.Sessions.Filtered(func(id string, view *RuntimeSessionView) bool {
		return kept.ContainsKey(id) && !view.MaterializedOnly
	})
	result.Moves = full.Moves.Filtered(func(id string, _ *core.MoveOperation) bool { return kept.ContainsKey(id) })
	result.SessionCPU = full.SessionCPU.Filtered(func(id string, _ *SessionCpuView) bool { return kept.ContainsKey(id) })
	result.Transcripts = full.Transcripts.Filtered(func(id string, _ *SessionTail) bool { return kept.ContainsKey(id) })
	result.NativeAgents = full.NativeAgents.Filtered(func(_ string, agent *core.NativeAgentSummary) bool {
		return kept.ContainsKey(agent.Agent.OwnerSessionID)
	})
	keptOrNative := func(id string) bool { return kept.ContainsKey(id) || result.NativeAgents.ContainsKey(id) }
	result.Verdicts = full.Verdicts.Filtered(func(id string, _ *SessionVerdict) bool { return keptOrNative(id) })
	result.Metadata.SessionAttention = full.Metadata.SessionAttention.Filtered(func(id string, _ *core.SessionAttention) bool { return keptOrNative(id) })
	result.Metadata.UnreadFrontiers = full.Metadata.UnreadFrontiers.Filtered(func(id string, _ *uint64) bool { return kept.ContainsKey(id) })
	result.Metadata.NotificationDismissals = full.Metadata.NotificationDismissals.Filtered(func(id string, _ *core.NotificationDismissal) bool { return kept.ContainsKey(id) })
	return ScopedProjection{Projection: result, selection: selection}
}

// Advance scopes after given that s scopes before. Only sessions whose rows
// or selection inputs changed are visited, and unchanged rows keep their
// shared records, so a delta from s costs what changed.
func (s *ScopedProjection) Advance(before, after *RuntimeProjection) ScopedProjection {
	parents := map[string]struct{}(s.Projection.SubagentParents)
	if parents == nil {
		parents = map[string]struct{}{}
	}
	selection := scopeSelectionBaseOf(after, parents)
	// The sessions with open cards follow the cards that changed; an
	// unchanged deck is not looked at, and its counts stay as they are.
	selection.decisionCounts = s.selection.decisionCounts
	cardSessions := map[string]struct{}{}
	for id, card := range before.DecisionCards.Changes(after.DecisionCards, feedJSONEqual[core.DecisionCard]) {
		old := before.DecisionCards.GetShared(id)
		if old != nil && card != nil && old.SessionID == card.SessionID {
			continue
		}
		if old != nil {
			count, _ := selection.decisionCounts.Get(old.SessionID)
			if count <= 1 {
				selection.decisionCounts.Remove(old.SessionID)
				cardSessions[old.SessionID] = struct{}{}
			} else {
				selection.decisionCounts.Insert(old.SessionID, count-1)
			}
		}
		if card != nil {
			count, _ := selection.decisionCounts.Get(card.SessionID)
			if count == 0 {
				cardSessions[card.SessionID] = struct{}{}
			}
			selection.decisionCounts.Insert(card.SessionID, count+1)
		}
	}
	result := s.Projection
	result.Revision = after.Revision
	result.PriorityNotifications = after.PriorityNotifications
	if before.PriorityActivity != after.PriorityActivity {
		result.PriorityActivity = core.TerminalPriorityActivity(after.PriorityActivity)
	}
	attention := result.Metadata.SessionAttention
	frontiers := result.Metadata.UnreadFrontiers
	dismissals := result.Metadata.NotificationDismissals
	result.Metadata = after.Metadata
	result.DecisionCards = after.DecisionCards

	candidates := cardSessions
	for id := range before.Records.Changes(after.Records, feedJSONEqual[core.SessionRecord]) {
		candidates[id] = struct{}{}
	}
	for id := range before.Subagents.Changes(after.Subagents, feedJSONEqual[core.SubagentMetadata]) {
		candidates[id] = struct{}{}
	}
	for id := range before.Metadata.SessionAttention.Changes(after.Metadata.SessionAttention, feedComparableEqual[core.SessionAttention]) {
		candidates[id] = struct{}{}
	}
	for _, sets := range [][2]map[string]struct{}{
		{s.selection.operations, selection.operations},
		{s.selection.ancestors, selection.ancestors},
	} {
		for id := range sets[0] {
			if _, both := sets[1][id]; !both {
				candidates[id] = struct{}{}
			}
		}
		for id := range sets[1] {
			if _, both := sets[0][id]; !both {
				candidates[id] = struct{}{}
			}
		}
	}
	moved := map[string]struct{}{}
	for _, id := range slices.Sorted(maps.Keys(candidates)) {
		keep := selection.keeps(after, parents, id)
		if result.Records.ContainsKey(id) != keep {
			moved[id] = struct{}{}
		}
		result.Records.CopyEntry(after.Records, id, keep)
		result.Subagents.CopyEntry(after.Subagents, id, keepsRelation(after, id, keep))
	}

	records := result.Records
	followRecords(&result.EnvironmentOwners, before.EnvironmentOwners, after.EnvironmentOwners, records, moved, feedComparableEqual[string])
	sessionIDs := maps.Clone(moved)
	for id := range before.Sessions.Changes(after.Sessions, runtimeSessionViewEqual) {
		sessionIDs[id] = struct{}{}
	}
	for _, id := range slices.Sorted(maps.Keys(sessionIDs)) {
		view := after.Sessions.GetShared(id)
		keep := records.ContainsKey(id) && view != nil && !view.MaterializedOnly
		result.Sessions.CopyEntry(after.Sessions, id, keep)
	}
	followRecords(&result.Moves, before.Moves, after.Moves, records, moved, feedJSONEqual[core.MoveOperation])
	followRecords(&result.SessionCPU, before.SessionCPU, after.SessionCPU, records, moved, feedJSONEqual[SessionCpuView])
	followRecords(&result.Transcripts, before.Transcripts, after.Transcripts, records, moved, sessionTailEqual)
	var owned []string
	for owner := range moved {
		owned = append(owned, core.OwnerViewIDPrefix(owner))
	}
	agents := map[string]struct{}{}
	for id := range before.NativeAgents.Changes(after.NativeAgents, feedJSONEqual[core.NativeAgentSummary]) {
		agents[id] = struct{}{}
	}
	for _, prefix := range owned {
		for id := range core.SnapshotMapKeysWithPrefix(after.NativeAgents, prefix) {
			agents[id] = struct{}{}
		}
	}
	for _, id := range slices.Sorted(maps.Keys(agents)) {
		agent := after.NativeAgents.GetShared(id)
		keep := agent != nil && records.ContainsKey(agent.Agent.OwnerSessionID)
		result.NativeAgents.CopyEntry(after.NativeAgents, id, keep)
	}
	// Candidates already include every attention change and every moved
	// record. Native agents can also enter or leave with their owner.
	maps.Copy(candidates, agents)
	keptOrNative := func(id string) bool { return records.ContainsKey(id) || result.NativeAgents.ContainsKey(id) }
	for _, id := range slices.Sorted(maps.Keys(candidates)) {
		attention.CopyEntry(after.Metadata.SessionAttention, id, keptOrNative(id))
	}
	followRecords(&frontiers, before.Metadata.UnreadFrontiers, after.Metadata.UnreadFrontiers, records, moved, feedComparableEqual[uint64])
	followRecords(&dismissals, before.Metadata.NotificationDismissals, after.Metadata.NotificationDismissals, records, moved, notificationDismissalEqual)
	result.Metadata.SessionAttention = attention
	result.Metadata.UnreadFrontiers = frontiers
	result.Metadata.NotificationDismissals = dismissals

	verdicts := maps.Clone(moved)
	maps.Copy(verdicts, agents)
	for id := range before.Verdicts.Changes(after.Verdicts, sessionVerdictEqual) {
		verdicts[id] = struct{}{}
	}
	for _, id := range slices.Sorted(maps.Keys(verdicts)) {
		result.Verdicts.CopyEntry(after.Verdicts, id, keptOrNative(id))
	}
	return ScopedProjection{Projection: result, selection: selection}
}

// followRecords brings a per-session map to after for sessions whose entry
// changed or whose record entered or left the scope. eq is T's PartialEq.
func followRecords[T any](scoped *core.SnapshotMap[string, T], before, after core.SnapshotMap[string, T], records core.SnapshotMap[string, core.SessionRecord], moved map[string]struct{}, eq func(a, b *T) bool) {
	changed := maps.Clone(moved)
	if changed == nil {
		changed = map[string]struct{}{}
	}
	for id := range before.Changes(after, eq) {
		changed[id] = struct{}{}
	}
	for _, id := range slices.Sorted(maps.Keys(changed)) {
		scoped.CopyEntry(after, id, records.ContainsKey(id))
	}
}

// RuntimeContainerCapacity is the daemon's hard container budget for one
// probed deployment host.
type RuntimeContainerCapacity struct {
	TargetIDs []string                   `json:"target_ids"`
	Capacity  core.HostContainerCapacity `json:"capacity"`
}

// ContainerCapacityOf is the budget a new container of targetID is admitted
// against: the entry that lists the target. A host whose Nitro sandboxes and
// other containers have budgets of their own publishes an entry for each.
func ContainerCapacityOf(capacities map[string]RuntimeContainerCapacity, targetID string) (core.HostContainerCapacity, bool) {
	for _, key := range slices.Sorted(maps.Keys(capacities)) {
		if entry := capacities[key]; slices.Contains(entry.TargetIDs, targetID) {
			return entry.Capacity, true
		}
	}
	return core.HostContainerCapacity{}, false
}

func (c RuntimeContainerCapacity) MarshalJSON() ([]byte, error) { return core.SerdeJSON(c) }

func (c RuntimeContainerCapacity) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RuntimeContainerCapacity
	value := plain(c)
	if value.TargetIDs == nil {
		value.TargetIDs = []string{}
	}
	return core.SerdeEncode(enc, value)
}

func (c *RuntimeContainerCapacity) UnmarshalJSON(data []byte) error {
	type plain RuntimeContainerCapacity
	return FeedDecodeStruct(data, (*plain)(c), false, "target_ids", "capacity")
}

// NotificationCard is one session's notification card.
type NotificationCard struct {
	// SinceMs is the time of the oldest visible item.
	SinceMs int64                 `json:"since_ms"`
	Badge   core.NotificationKind `json:"badge"`
	// Entries is the visible entries, oldest first.
	Entries []core.NotificationStackEntry `json:"entries"`
	// Dismissal is nil when absent.
	Dismissal core.NotificationDismissal `json:"dismissal"`
	Holder    *string                    `json:"holder"`
	Form      *CardForm                  `json:"form"`
}

func (c NotificationCard) MarshalJSON() ([]byte, error) { return core.SerdeJSON(c) }

func (c NotificationCard) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain NotificationCard
	value := plain(c)
	if value.Entries == nil {
		value.Entries = []core.NotificationStackEntry{}
	}
	return core.SerdeEncode(enc, struct {
		plain
		HasDecisionForm bool `json:"has_decision_form,omitempty"`
	}{value, c.DecisionForm() != nil})
}

// In is the card with its question in l's language.
func (c NotificationCard) In(l l10n.Localizer) NotificationCard {
	if c.Form != nil {
		c.Form = c.Form.In(l)
	}
	return c
}

// DecisionForm is the live form shown in Priority's Decisions tab.
func (c *NotificationCard) DecisionForm() *CardForm {
	if c != nil && c.Badge == core.NotificationKindNeedsInput && c.Form != nil && c.Form.RequiresElicitation() {
		return c.Form
	}
	return nil
}

func (c *NotificationCard) UnmarshalJSON(data []byte) error {
	type plain NotificationCard
	var value plain
	aux := struct {
		*plain
		Dismissal json.RawMessage `json:"dismissal"`
	}{plain: &value}
	if err := FeedDecodeStruct(data, &aux, false, "badge", "entries"); err != nil {
		return err
	}
	value.Dismissal = nil
	if len(aux.Dismissal) > 0 && string(aux.Dismissal) != "null" {
		dismissal, err := core.UnmarshalNotificationDismissal(aux.Dismissal)
		if err != nil {
			return err
		}
		value.Dismissal = dismissal
	}
	*c = NotificationCard(value)
	return nil
}

// ItemDestination: stack messages belong to the card session; only the
// live form uses its holder. item is the oldest-first entry index, with the
// form after the entries.
// OldestItemMs is the time of the oldest entry or form on the card; 0 when
// it has none.
func (c *NotificationCard) OldestItemMs() int64 {
	var oldest *int64
	for _, entry := range c.Entries {
		if oldest == nil || entry.CompletedAtMs < *oldest {
			at := entry.CompletedAtMs
			oldest = &at
		}
	}
	if c.Form != nil && (oldest == nil || c.Form.RaisedAtMs < *oldest) {
		at := c.Form.RaisedAtMs
		oldest = &at
	}
	if oldest == nil {
		return 0
	}
	return *oldest
}

// UnreadThrough is the card as seen by a reader whose receipt is
// viewedThrough: entries that reader no longer owes are dropped. ok is false
// when that leaves no entry and no form. changed is false when the card
// loses nothing (Rust returns it borrowed), and then the card is c itself.
func (c *NotificationCard) UnreadThrough(viewedThrough uint64) (card *NotificationCard, changed bool, ok bool) {
	all := true
	for index := range c.Entries {
		if !c.Entries[index].IsUnread(viewedThrough) {
			all = false
			break
		}
	}
	if all {
		return c, false, true
	}
	copied := *c
	copied.Entries = nil
	for _, entry := range c.Entries {
		if entry.IsUnread(viewedThrough) {
			copied.Entries = append(copied.Entries, entry)
		}
	}
	if len(copied.Entries) == 0 && copied.Form == nil {
		return nil, true, false
	}
	copied.SinceMs = copied.OldestItemMs()
	return &copied, true, true
}

func (c *NotificationCard) ItemDestination(session string, item int) string {
	if c.Form != nil && item >= len(c.Entries) && c.Holder != nil {
		return *c.Holder
	}
	return session
}

// ItemIdentity is the durable notify-once key shared by the ledger and
// delayed alerts.
func (c *NotificationCard) ItemIdentity(session string, item int) (string, bool) {
	var identity []any
	switch {
	case item < len(c.Entries):
		entry := &c.Entries[item]
		switch message := entry.Message.(type) {
		case core.EntryMessageFound:
			identity = []any{"message", session, message.Value}
		case core.EntryMessageNone:
			identity = []any{"completion", session, entry.CompletedOrdinal}
		default:
			return "", false
		}
	case item == len(c.Entries):
		if c.Form == nil {
			return "", false
		}
		// An unknown raise time is not an identity: keying it with 0 would
		// make a just-answered form look like a new one and alert again.
		if c.Form.RaisedAtMs == 0 {
			return "", false
		}
		identity = []any{"form", c.ItemDestination(session, item), c.Form.RequestID, c.Form.RaisedAtMs}
	default:
		return "", false
	}
	encoded, err := jsonvalue.Marshal(identity)
	if err != nil {
		panic(fmt.Sprintf("a notification identity serializes: %v", err))
	}
	return string(encoded), true
}

// ShownQuestion is the newest shown stack question, even when a live form
// shares the card.
func (c *NotificationCard) ShownQuestion() *core.NotificationStackEntry {
	if _, stack := c.Dismissal.(core.NotificationDismissalStack); !stack {
		return nil
	}
	for i := len(c.Entries) - 1; i >= 0; i-- {
		if c.Entries[i].Kind == core.NotificationKindNeedsInput {
			return &c.Entries[i]
		}
	}
	return nil
}

// CardFormSource is a form's provenance, explicit because harness request
// IDs are opaque. Serialized snake_case; the zero value is the default,
// Unknown.
type CardFormSource int

const (
	// CardFormSourceUnknown: older publishers did not distinguish requests
	// from notification projections.
	CardFormSourceUnknown CardFormSource = iota
	CardFormSourceElicitation
	CardFormSourceNative
	CardFormSourceReviewFindings
)

var cardFormSourceNames = [...]string{"unknown", "elicitation", "native", "review_findings"}

func (s CardFormSource) MarshalText() ([]byte, error) {
	if s < 0 || int(s) >= len(cardFormSourceNames) {
		return nil, fmt.Errorf("unknown card form source %d", s)
	}
	return []byte(cardFormSourceNames[s]), nil
}

func (s *CardFormSource) UnmarshalText(text []byte) error {
	index := slices.Index(cardFormSourceNames[:], string(text))
	if index < 0 {
		return fmt.Errorf("unknown variant `%s`, expected one of `unknown`, `elicitation`, `native`, `review_findings`", text)
	}
	*s = CardFormSource(index)
	return nil
}

// CardForm is the live form a notification card offers.
type CardForm struct {
	Source     CardFormSource `json:"source"`
	RaisedAtMs int64          `json:"raised_at_ms"`
	RequestID  string         `json:"request_id"`
	Message    string         `json:"message"`
	// Words is Message in pieces, when it is a sentence of ours. A client gets
	// the message in its own language instead (In).
	Words *l10n.Message `json:"-"`
}

// In is the form with its message in l's language.
func (f *CardForm) In(l l10n.Localizer) *CardForm {
	worded := *f
	worded.Message = f.Words.WordedAs(f.Message, l)
	return &worded
}

func (f *CardForm) UnmarshalJSON(data []byte) error {
	type plain CardForm
	return FeedDecodeStruct(data, (*plain)(f), false, "request_id", "message")
}

func CardFormElicitation(request *core.ElicitationRequest, raisedAtMs int64) CardForm {
	form := CardForm{
		Source:     CardFormSourceElicitation,
		RaisedAtMs: raisedAtMs,
		RequestID:  request.ID,
		Message:    request.Message,
	}
	if request.Words != nil {
		form.Words = request.Words.Message
	}
	return form
}

// CardFormNative: native input is a notification projection served through
// its owner's quick reply, rather than an elicitation on the owner chat.
func CardFormNative(source string, generation uint64, request string, raisedAtMs int64, message string) CardForm {
	return CardForm{
		Source:     CardFormSourceNative,
		RaisedAtMs: raisedAtMs,
		RequestID:  fmt.Sprintf("native.%d:%s.%d.%s", len(source), source, generation, request),
		Message:    message,
	}
}

func CardFormReviewFindings(reviewer string, raisedAtMs int64, message string) CardForm {
	return CardForm{
		Source:     CardFormSourceReviewFindings,
		RaisedAtMs: raisedAtMs,
		RequestID:  "review-verdict." + reviewer + ".findings",
		Message:    message,
	}
}

// RequiresElicitation: native input and completed findings are notification
// projections, rather than an elicitation that the content session's chat
// can answer.
func (f CardForm) RequiresElicitation() bool { return f.Source == CardFormSourceElicitation }

func (f CardForm) IsNative() bool { return f.Source == CardFormSourceNative }

// AlertEvent is a notify-once decision persisted alongside the Web Push
// item identity.
type AlertEvent struct {
	Sequence uint64 `json:"sequence"`
	// Identity is the durable item key, used to verify it is still
	// published after a delay.
	Identity     string                `json:"identity"`
	Destination  string                `json:"destination"`
	SessionTitle string                `json:"session_title"`
	Text         string                `json:"text"`
	Kind         core.NotificationKind `json:"kind"`
	// Words is the message Text is the AlertLine of, in pieces, when it is a
	// sentence of ours. A client gets the text in its own language instead (In).
	Words *l10n.Message `json:"-"`
}

// In is the alert with its text in l's language.
func (e AlertEvent) In(l l10n.Localizer) AlertEvent {
	e.Text = AlertLineIn(e.Text, e.Words, l)
	return e
}

// AlertLine is the first line of text, sanitized for drawing, trimmed and cut
// to 180 characters (a presentation length, not a transport or admission
// limit): what an alert, a desktop notification and a push show of a message.
func AlertLine(text string) string {
	line, _, _ := strings.Cut(core.SanitizeTerminalText(text), "\n")
	line = strings.TrimSpace(line)
	if utf8.RuneCountInString(line) > 180 {
		line = string([]rune(line)[:180])
	}
	return line
}

// AlertLineIn is line, kept beside the message it is the AlertLine of, in l's
// language. As in Message.WordedAs, the message counts only while it says line.
func AlertLineIn(line string, words *l10n.Message, l l10n.Localizer) string {
	if words == nil || AlertLine(words.English()) != line {
		return line
	}
	return AlertLine(words.In(l))
}

func (e *AlertEvent) UnmarshalJSON(data []byte) error {
	type plain AlertEvent
	return FeedDecodeStruct(data, (*plain)(e), false, "sequence", "destination", "session_title", "text", "kind")
}

// RuntimeMetadata is configuration and bounded active-operation views,
// separate from history.
type RuntimeMetadata struct {
	// AlertEvents is the events after the requesting client cursor; empty on
	// initial attach.
	AlertEvents       []AlertEvent `json:"alert_events"`
	AlertHighSequence uint64       `json:"alert_high_sequence"`
	// NotificationCards is nil on daemons that do not publish cards.
	NotificationCards      *core.SnapshotMap[string, NotificationCard]          `json:"notification_cards,omitempty"`
	UnreadFrontiers        core.SnapshotMap[string, uint64]                     `json:"unread_frontiers"`
	NotificationDismissals core.SnapshotMap[string, core.NotificationDismissal] `json:"notification_dismissals"`
	// FormHolders is whose form the person answers for each row: the
	// session itself takes precedence over a descendant holding a
	// person-owned form.
	FormHolders           core.SnapshotMap[string, string]                      `json:"form_holders"`
	SessionAttention      core.SnapshotMap[string, core.SessionAttention]       `json:"session_attention"`
	OperatorPresence      core.OperatorPresence                                 `json:"operator_presence"`
	ProfileCapabilities   core.SharedSnapshot[core.ProfileCapabilitiesSnapshot] `json:"profile_capabilities"`
	ProfileCapabilityKeys map[string]string                                     `json:"profile_capability_keys,omitempty"`
	Config                core.SharedSnapshot[core.Config]                      `json:"config"`
	// Availability is the daemon's verdict on every profile and target.
	// Absent from a daemon that predates it, which reads as nothing known.
	Availability core.SharedSnapshot[RuntimeAvailability] `json:"availability"`
	// DefaultTargets is the ids in Config.Targets that hold a standard
	// local target rather than one the user configured
	// (core.Config.DefaultTargets): the file names no target of that id, or
	// its entry repeats the standard one word for word. Config never
	// serializes this set (it is not file content), so the feed carries it
	// beside the config. The daemon owns the origin; a client installs it
	// with InstalledConfig and never recomputes it. A daemon that predates
	// the field sends none, which leaves every target looking user-written.
	DefaultTargets SortedStringSet `json:"default_targets"`
	// LaunchPreferences is the remembered new-session choices; flattened
	// (Rust `#[serde(flatten)]`, Go's embedding) so the wire keeps its
	// per-preference keys. LastSubagentPolicies is also read from the legacy
	// `last_subagent_policy` (core.DeserializePolicyMap).
	core.LaunchPreferences
	WorkspaceNames map[string]string      `json:"workspace_names"`
	Workspaces     []core.WorkspaceRecord `json:"workspaces,omitempty"`
	// DefaultWorkspaceExists says whether the raw legacy `default`
	// workspace row exists. The list hides that row while it holds no
	// sessions, so this separates an empty default from a deleted one.
	DefaultWorkspaceExists bool                                             `json:"default_workspace_exists"`
	ContainerSizes         core.SnapshotMap[string, core.HostContainerSize] `json:"container_sizes"`
	// MountHistory is read by the browser directly from the capture. Native
	// paths may contain bytes JSON cannot represent, so it is never
	// serialized.
	MountHistory        core.SnapshotMap[string, []string] `json:"-"`
	WakingSessions      SortedStringSet                    `json:"waking_sessions,omitempty"`
	Lifecycles          []RuntimeLifecycleView             `json:"lifecycles"`
	Reviews             []RuntimeReviewView                `json:"reviews"`
	Notices             []RuntimeNotice                    `json:"notices"`
	StagingWarning      string                             `json:"staging_warning,omitempty"`
	StagingWarningWords *l10n.Message                      `json:"-"`
	// StartupDiagnostics is what the daemon found wrong while it started,
	// in the order found. Older daemons omit it.
	StartupDiagnostics []StartupDiagnostic `json:"startup_diagnostics,omitempty"`
	// CreationNoticeIDs lists only notices still in Notices that report what
	// session creation changed. Older daemons omit it.
	CreationNoticeIDs []uint64 `json:"creation_notice_ids,omitempty"`
	// UIRequests is requests to change the dashboard made on the person's
	// behalf, newest last. Bounded like Notices; see ui_request.go.
	UIRequests []UiRequest `json:"ui_requests,omitempty"`
	// Quotas is the daemon's quota reports. The daemon is the only prober.
	Quotas core.SharedSnapshot[QuotaSnapshot] `json:"quotas"`
	// Storage is the free space on each target host, and whether it is
	// full. The daemon's storage board is the only judge; a daemon that
	// predates the field sends none.
	Storage core.SharedSnapshot[[]core.TargetStorageView] `json:"storage"`
	// HostCapacities is the CPU, memory and filesystem readings from the
	// daemon capacity service.
	HostCapacities core.SharedSnapshot[[]RuntimeHostCapacity] `json:"host_capacities"`
	// ContainerCapacities is the hard container headroom for each probed
	// deployment host. The daemon includes in-memory resume and move
	// reservations; terminal surfaces must not recompute this from records
	// they happen to have loaded.
	ContainerCapacities core.SharedSnapshot[map[string]RuntimeContainerCapacity] `json:"container_capacities"`
	// LaunchRecency is what new-session defaults are chosen from. The feed
	// carries only live sessions, but the defaults follow every session,
	// stopped ones too.
	LaunchRecency core.SharedSnapshot[[]LaunchRecency] `json:"launch_recency"`
	// RecentLaunch is the latest interactive launch on the daemon host,
	// independent of session history.
	RecentLaunch *core.RecentLaunch `json:"recent_launch"`
	// ContainerUpgradeSessions is the daemon's Restart verdict; surfaces
	// warn before replacing these containers.
	ContainerUpgradeSessions SortedStringSet `json:"container_upgrade_sessions"`
	// FailedLaunchRetries is the sessions whose stored launch request can be
	// retried through Resume.
	FailedLaunchRetries SortedStringSet `json:"failed_launch_retries,omitempty"`
}

func (m RuntimeMetadata) MarshalJSON() ([]byte, error) { return core.SerdeJSON(m) }

// MarshalJSONTo writes the metadata as serde does: absent lists and maps as
// [] and {}, including inside the shared snapshots.
func (m RuntimeMetadata) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RuntimeMetadata
	value := plain(m)
	if value.AlertEvents == nil {
		value.AlertEvents = []AlertEvent{}
	}
	if value.DefaultTargets == nil {
		value.DefaultTargets = SortedStringSet{}
	}
	if value.LastSubagentPolicies == nil {
		value.LastSubagentPolicies = map[string]core.SubagentPolicy{}
	}
	if value.WorkspaceNames == nil {
		value.WorkspaceNames = map[string]string{}
	}
	if value.Lifecycles == nil {
		value.Lifecycles = []RuntimeLifecycleView{}
	}
	if value.Reviews == nil {
		value.Reviews = []RuntimeReviewView{}
	}
	if value.Notices == nil {
		value.Notices = []RuntimeNotice{}
	}
	if value.ContainerUpgradeSessions == nil {
		value.ContainerUpgradeSessions = SortedStringSet{}
	}
	// An unset configuration is Rust's Default for SharedSnapshot<Config>:
	// Config::default().
	if value.Config.PtrEq(core.SharedSnapshot[core.Config]{}) {
		value.Config = core.NewSharedSnapshot(core.DefaultConfig())
	}
	if *value.Storage.Get() == nil {
		value.Storage = core.NewSharedSnapshot([]core.TargetStorageView{})
	}
	if *value.HostCapacities.Get() == nil {
		value.HostCapacities = core.NewSharedSnapshot([]RuntimeHostCapacity{})
	}
	if *value.ContainerCapacities.Get() == nil {
		value.ContainerCapacities = core.NewSharedSnapshot(map[string]RuntimeContainerCapacity{})
	}
	if *value.LaunchRecency.Get() == nil {
		value.LaunchRecency = core.NewSharedSnapshot([]LaunchRecency{})
	}
	wrapped := struct {
		plain
		ContainerSizes *core.SnapshotMap[string, core.HostContainerSize] `json:"container_sizes,omitempty"`
	}{plain: value}
	if !value.ContainerSizes.IsEmpty() {
		wrapped.ContainerSizes = &value.ContainerSizes
	}
	return core.SerdeEncode(enc, wrapped)
}

// RuntimeHostCapacity is one host or fleet and whether the daemon owes it a
// manual refresh.
type RuntimeHostCapacity struct {
	Reading        core.HostCapacityRow        `json:"reading"`
	Refreshing     bool                        `json:"refreshing"`
	DiskTotalBytes *uint64                     `json:"disk_total_bytes,omitempty"`
	Last1h         *core.CapacityWindowSummary `json:"last_1h,omitempty"`
}

func (c *RuntimeHostCapacity) UnmarshalJSON(data []byte) error {
	type plain RuntimeHostCapacity
	return FeedDecodeStruct(data, (*plain)(c), false, "reading", "refreshing")
}

// UnmarshalJSON applies serde's defaults, reads the policies through
// core.DeserializePolicyMap under either name, and the dismissals through
// their own decoder.
func (m *RuntimeMetadata) UnmarshalJSON(data []byte) error {
	type plain RuntimeMetadata
	var value plain
	aux := struct {
		*plain
		NotificationDismissals json.RawMessage `json:"notification_dismissals"`
		LastSubagentPolicies   json.RawMessage `json:"last_subagent_policies"`
		LastSubagentPolicy     json.RawMessage `json:"last_subagent_policy"`
	}{plain: &value}
	if err := FeedDecodeStruct(data, &aux, false,
		"session_attention", "config", "workspace_names", "lifecycles", "reviews", "notices"); err != nil {
		return err
	}
	value.NotificationDismissals = core.NewSnapshotMap[string, core.NotificationDismissal]()
	if len(aux.NotificationDismissals) > 0 {
		var entries map[string]json.RawMessage
		if err := json.Unmarshal(aux.NotificationDismissals, &entries); err != nil {
			return err
		}
		if entries == nil {
			return errors.New("invalid type: null, expected a map")
		}
		for id, raw := range entries {
			dismissal, err := core.UnmarshalNotificationDismissal(raw)
			if err != nil {
				return err
			}
			value.NotificationDismissals.Insert(id, dismissal)
		}
	}
	policies := aux.LastSubagentPolicies
	if len(aux.LastSubagentPolicy) > 0 {
		if len(policies) > 0 {
			return errors.New("duplicate field `last_subagent_policies`")
		}
		policies = aux.LastSubagentPolicy
	}
	value.LastSubagentPolicies = nil
	if len(policies) > 0 {
		decoded, err := core.DeserializePolicyMap(policies)
		if err != nil {
			return err
		}
		value.LastSubagentPolicies = decoded
	}
	*m = RuntimeMetadata(value)
	return nil
}

// InstalledConfig is the configuration a client installs: the published
// config with the daemon's default-candidate set.
func (m *RuntimeMetadata) InstalledConfig() core.Config {
	config := core.DefaultConfig()
	if !m.Config.PtrEq(core.SharedSnapshot[core.Config]{}) {
		config = *m.Config.Get()
	}
	config.DefaultTargets = maps.Clone(map[string]struct{}(m.DefaultTargets))
	if config.DefaultTargets == nil {
		config.DefaultTargets = map[string]struct{}{}
	}
	return config
}

// LaunchRecency is the newest creation time among the sessions launched with
// one project, profile and target.
type LaunchRecency struct {
	BundleID         string `json:"bundle_id"`
	LastProfile      string `json:"last_profile"`
	TargetTemplateID string `json:"target_template_id"`
	NewestCreatedAt  string `json:"newest_created_at"`
}

func (r *LaunchRecency) UnmarshalJSON(data []byte) error {
	type plain LaunchRecency
	return FeedDecodeStruct(data, (*plain)(r), false,
		"bundle_id", "last_profile", "target_template_id", "newest_created_at")
}

// LaunchRecencyOf is Rust's launch_recency: one LaunchRecency per project,
// profile and target that any session used. A creation time that does not
// parse ranks below every other.
func LaunchRecencyOf(records core.SnapshotMap[string, core.SessionRecord]) []LaunchRecency {
	// A creation time that does not parse is Rust's None, which orders
	// below every Some.
	created := func(record *core.SessionRecord) (int64, bool) {
		timestamp, err := time.Parse(time.RFC3339Nano, record.CreatedAt)
		if err != nil {
			return 0, false
		}
		return timestamp.UnixMilli(), true
	}
	type key struct{ bundle, profile, target string }
	newest := map[key]*core.SessionRecord{}
	for record := range records.Values() {
		k := key{record.BundleID, record.LastProfile, record.TargetTemplateID}
		held, found := newest[k]
		if !found {
			newest[k] = record
			continue
		}
		recordTime, recordOK := created(record)
		heldTime, heldOK := created(held)
		if recordOK && (!heldOK || recordTime > heldTime) {
			newest[k] = record
		}
	}
	keys := slices.SortedFunc(maps.Keys(newest), func(a, b key) int {
		return cmp.Or(strings.Compare(a.bundle, b.bundle), strings.Compare(a.profile, b.profile), strings.Compare(a.target, b.target))
	})
	recency := make([]LaunchRecency, 0, len(keys))
	for _, k := range keys {
		recency = append(recency, LaunchRecency{
			BundleID:         k.bundle,
			LastProfile:      k.profile,
			TargetTemplateID: k.target,
			NewestCreatedAt:  newest[k].CreatedAt,
		})
	}
	return recency
}

// TailKey is where an item sits in a transcript: its creating ordinal, then
// its stable id. The store reads transcripts in this order. It serializes as
// the Rust tuple does: [position, "stable_id"].
type TailKey struct {
	Position uint64
	StableID string
}

func (k TailKey) MarshalJSON() ([]byte, error) { return core.SerdeJSON(k) }

func (k TailKey) MarshalJSONTo(enc *jsontext.Encoder) error {
	if err := enc.WriteToken(jsontext.BeginArray); err != nil {
		return err
	}
	if err := enc.WriteToken(jsontext.Uint(k.Position)); err != nil {
		return err
	}
	if err := enc.WriteToken(jsontext.String(k.StableID)); err != nil {
		return err
	}
	return enc.WriteToken(jsontext.EndArray)
}

func (k *TailKey) UnmarshalJSON(data []byte) error {
	var parts []json.RawMessage
	if err := json.Unmarshal(data, &parts); err != nil {
		return err
	}
	if len(parts) != 2 {
		return fmt.Errorf("invalid length %d, expected a tuple of size 2", len(parts))
	}
	if err := json.Unmarshal(parts[0], &k.Position); err != nil {
		return err
	}
	return json.Unmarshal(parts[1], &k.StableID)
}

// TailMapKey is a TailKey encoded so that ordering the strings orders the
// keys (a fixed-width position, then the stable id): core.SnapshotMap needs
// an ordered key, and Go tuples are not.
type TailMapKey string

// tailPositionDigits is the width of u64::MAX in decimal.
const tailPositionDigits = 20

func (k TailKey) MapKey() TailMapKey {
	return TailMapKey(fmt.Sprintf("%0*d", tailPositionDigits, k.Position) + k.StableID)
}

func (k TailMapKey) TailKey() TailKey {
	position, err := strconv.ParseUint(string(k[:tailPositionDigits]), 10, 64)
	if err != nil {
		panic(fmt.Sprintf("malformed tail map key %q: %v", string(k), err))
	}
	return TailKey{Position: position, StableID: string(k[tailPositionDigits:])}
}

// SessionTail is the newest part of one session's transcript, as the daemon
// publishes it.
//
// Items are shared with the daemon's live projection: an item that did not
// change keeps its pointer from one version to the next, so comparing two
// versions, applying a change, and dropping an old version all cost what
// changed rather than the whole tail.
type SessionTail struct {
	// LatestUserPosition is the latest person-authored transcript position,
	// retained before trimming items or clearing the header. Clients consume
	// served attention, not this watermark.
	LatestUserPosition *uint64
	// Header is the session's projection without its transcript.
	Header core.MaterializedSession
	Window core.ProjectionWindow
	Items  core.SnapshotMap[TailMapKey, *core.TranscriptItem]
}

// SessionTailOf is the newest limit items of a published projection. window
// describes what materialized.Transcript already leaves out.
func SessionTailOf(materialized *core.MaterializedSession, window *core.ProjectionWindow, limit int) SessionTail {
	tail := SessionTail{
		Header: transcriptHeader(materialized),
		Window: *window,
	}
	if position, ok := materialized.LatestPersonPosition(); ok {
		tail.LatestUserPosition = &position
	}
	tail.Publish(materialized, window, limit)
	return tail
}

// Publish brings this tail to a newly published projection. Items whose
// pointer is unchanged are not touched; an item with a new pointer but equal
// content keeps the old one, so a projection reloaded from the store reports
// only the items whose content differs.
func (t *SessionTail) Publish(materialized *core.MaterializedSession, window *core.ProjectionWindow, limit int) {
	t.LatestUserPosition = nil
	if position, ok := materialized.LatestPersonPosition(); ok {
		t.LatestUserPosition = &position
	}
	start := max(len(materialized.Transcript)-limit, 0)
	// The daemon calls this for every view it publishes, so it walks the
	// held items and the published ones side by side in key order, and
	// allocates only for what changed. The published transcript is already
	// in this order but for ties, which the sort settles.
	kept := slices.Clone(materialized.Transcript[start:])
	slices.SortStableFunc(kept, func(left, right *core.TranscriptItem) int {
		return compareTailKeys(tailKey(left), tailKey(right))
	})
	held := slices.Collect(t.Items.Keys())
	next := 0
	var gone []TailMapKey
	var changed []*core.TranscriptItem
	for _, item := range kept {
		key := tailKey(item)
		for next < len(held) && compareTailKeys(held[next].TailKey(), key) < 0 {
			gone = append(gone, held[next])
			next++
		}
		if next < len(held) && compareTailKeys(held[next].TailKey(), key) == 0 {
			heldItem := t.Items.GetShared(held[next])
			next++
			// Pointer equality first, then contents.
			if *heldItem == item || TranscriptItemEqual(*heldItem, item) {
				continue
			}
		}
		changed = append(changed, item)
	}
	gone = append(gone, held[next:]...)
	for _, key := range gone {
		t.Items.Remove(key)
	}
	for _, item := range changed {
		t.Items.Insert(tailKey(item).MapKey(), item)
	}
	if !sameHeader(&t.Header, materialized) {
		t.Header = transcriptHeader(materialized)
	}
	published := *window
	published.OmittedItems = window.OmittedItems + start
	if !projectionWindowEqual(&t.Window, &published) {
		t.Window = published
	}
}

// compareTailKeys orders tail keys as Rust orders the (u64, String) tuple.
func compareTailKeys(a, b TailKey) int {
	return cmp.Or(cmp.Compare(a.Position, b.Position), strings.Compare(a.StableID, b.StableID))
}

// projectionWindowEqual is ProjectionWindow's PartialEq.
func projectionWindowEqual(a, b *core.ProjectionWindow) bool {
	return QuotaOptionalEqual(a.LatestUnreadEventOrdinal, b.LatestUnreadEventOrdinal) &&
		a.OmittedItems == b.OmittedItems &&
		QuotaOptionalEqual(a.ProvisionalTitle, b.ProvisionalTitle) &&
		QuotaOptionalEqual(a.LatestTurnStartPosition, b.LatestTurnStartPosition)
}

// Materialized is the projection this tail stands for, transcript included.
func (t *SessionTail) Materialized() core.MaterializedSession {
	materialized := t.Header
	materialized.Transcript = slices.Collect(t.itemValues())
	return materialized
}

// itemValues is the tail's items in key order.
func (t *SessionTail) itemValues() iter.Seq[*core.TranscriptItem] {
	return func(yield func(*core.TranscriptItem) bool) {
		for item := range t.Items.Values() {
			if !yield(*item) {
				return
			}
		}
	}
}

// ChangeFrom is what turns before into this tail. A receiver that holds
// nothing yet is never assumed by a delta: see TranscriptChangeRefetch.
func (t *SessionTail) ChangeFrom(before *SessionTail) TranscriptChange {
	var items TranscriptItems
	for key, entry := range before.Items.Changes(t.Items, transcriptItemPointerEqual) {
		if entry != nil {
			items.Upserts = append(items.Upserts, *entry)
		} else {
			items.Removes = append(items.Removes, key.TailKey())
		}
	}
	if !materializedEqual(&before.Header, &t.Header) {
		header := t.Header
		items.Header = &header
	}
	if !projectionWindowEqual(&before.Window, &t.Window) {
		window := t.Window
		items.Window = &window
	}
	return TranscriptChange{Kind: TranscriptChangeItems, Items: items}
}

// transcriptItemPointerEqual is Arc<TranscriptItem>'s PartialEq: the same
// pointer, or equal contents.
func transcriptItemPointerEqual(a, b **core.TranscriptItem) bool {
	return *a == *b || TranscriptItemEqual(*a, *b)
}

// materializedEqual is MaterializedSession's PartialEq, read as the two
// projections' serialized forms.
func materializedEqual(a, b *core.MaterializedSession) bool {
	return feedJSONEqual(a, b)
}

func (t *SessionTail) apply(change TranscriptItems) {
	if change.Header != nil {
		t.Header = *change.Header
	}
	for _, key := range change.Removes {
		t.Items.Remove(key.MapKey())
	}
	for _, item := range change.Upserts {
		t.Items.Insert(tailKey(item).MapKey(), item)
	}
	if change.Window != nil {
		t.Window = *change.Window
	}
}

// SessionTailEqual is SessionTail's PartialEq, for the daemon's diffs of the
// transcripts map.
func SessionTailEqual(a, b *SessionTail) bool { return sessionTailEqual(a, b) }

// sessionTailEqual is SessionTail's PartialEq.
func sessionTailEqual(a, b *SessionTail) bool {
	return QuotaOptionalEqual(a.LatestUserPosition, b.LatestUserPosition) &&
		materializedEqual(&a.Header, &b.Header) &&
		projectionWindowEqual(&a.Window, &b.Window) &&
		SessionTailItemsEqual(*a, *b)
}

// SessionTailItemsEqual compares the displayed rows independently of the
// queue, projection window and other session metadata.
func SessionTailItemsEqual(a, b SessionTail) bool {
	return a.Items.Equal(b.Items, transcriptItemPointerEqual)
}

func tailKey(item *core.TranscriptItem) TailKey {
	return TailKey{Position: item.Position, StableID: item.StableID}
}

// transcriptHeader is the parts of a projection a tail keeps besides its
// items.
func transcriptHeader(materialized *core.MaterializedSession) core.MaterializedSession {
	header := *materialized
	header.Transcript = nil
	return header
}

func sameHeader(header, materialized *core.MaterializedSession) bool {
	left, right := *header, *materialized
	left.Transcript, right.Transcript = nil, nil
	return materializedEqual(&left, &right)
}

// SessionTailReplyKind is which answer a tail request got.
type SessionTailReplyKind int

const (
	SessionTailReplyTail SessionTailReplyKind = iota
	// SessionTailReplyNoTail: the session has no projection at that cursor.
	SessionTailReplyNoTail
	// SessionTailReplyResetRequired: the daemon no longer holds that cursor;
	// take a new snapshot first.
	SessionTailReplyResetRequired
)

// SessionTailReply is a session's whole tail at one feed cursor, answered on
// request. Internally tagged on `kind`, snake_case. One struct with a kind:
// Header, Window and Items belong to Tail.
type SessionTailReply struct {
	Kind   SessionTailReplyKind
	Header *core.MaterializedSession
	Window core.ProjectionWindow
	// Items is oldest first.
	Items []*core.TranscriptItem
}

// SessionTailReplyOf is Rust's SessionTailReply::of.
func SessionTailReplyOf(tail *SessionTail) SessionTailReply {
	header := tail.Header
	items := slices.Collect(tail.itemValues())
	if items == nil {
		items = []*core.TranscriptItem{}
	}
	return SessionTailReply{Kind: SessionTailReplyTail, Header: &header, Window: tail.Window, Items: items}
}

// In is the reply with the session's pending questions in l's language.
func (r SessionTailReply) In(l l10n.Localizer) SessionTailReply {
	r.Header = r.Header.QuestionsIn(l)
	return r
}

func (r SessionTailReply) MarshalJSON() ([]byte, error) { return core.SerdeJSON(r) }

func (r SessionTailReply) MarshalJSONTo(enc *jsontext.Encoder) error {
	switch r.Kind {
	case SessionTailReplyTail:
		if r.Header == nil {
			return errors.New("a tail reply has no header")
		}
		header, err := serializeClientProjection(r.Header)
		if err != nil {
			return err
		}
		items := r.Items
		if items == nil {
			items = []*core.TranscriptItem{}
		}
		return core.SerdeEncode(enc, struct {
			Kind   string                 `json:"kind"`
			Header json.RawMessage        `json:"header"`
			Window core.ProjectionWindow  `json:"window"`
			Items  []*core.TranscriptItem `json:"items"`
		}{"tail", header, r.Window, items})
	case SessionTailReplyNoTail:
		return enc.WriteValue(jsontext.Value(`{"kind":"no_tail"}`))
	case SessionTailReplyResetRequired:
		return enc.WriteValue(jsontext.Value(`{"kind":"reset_required"}`))
	}
	return fmt.Errorf("unknown session tail reply kind %d", r.Kind)
}

func (r *SessionTailReply) UnmarshalJSON(data []byte) error {
	kind, err := FeedTag(data, "kind")
	if err != nil {
		return err
	}
	switch kind {
	case "tail":
		var value struct {
			Header *core.MaterializedSession `json:"header"`
			Window core.ProjectionWindow     `json:"window"`
			Items  []*core.TranscriptItem    `json:"items"`
		}
		if err := FeedDecodeStruct(data, &value, false, "header", "window", "items"); err != nil {
			return err
		}
		*r = SessionTailReply{Kind: SessionTailReplyTail, Header: value.Header, Window: value.Window, Items: value.Items}
	case "no_tail":
		*r = SessionTailReply{Kind: SessionTailReplyNoTail}
	case "reset_required":
		*r = SessionTailReply{Kind: SessionTailReplyResetRequired}
	default:
		return fmt.Errorf("unknown variant `%s`, expected one of `tail`, `no_tail`, `reset_required`", kind)
	}
	return nil
}

// FeedTag is the string tag of an internally tagged enum.
func FeedTag(data []byte, tag string) (string, error) {
	fields, err := FeedObjectFields(data)
	if err != nil {
		return "", err
	}
	raw, ok := fields[tag]
	if !ok {
		return "", fmt.Errorf("missing field `%s`", tag)
	}
	var name string
	if err := json.Unmarshal(raw, &name); err != nil {
		return "", err
	}
	return name, nil
}

// SessionTailFromParts is a tail received whole, keeping each item's
// pointer.
func SessionTailFromParts(header core.MaterializedSession, window core.ProjectionWindow, items []*core.TranscriptItem) SessionTail {
	var tail SessionTail
	for _, item := range items {
		tail.Items.Insert(tailKey(item).MapKey(), item)
	}
	tail.Header = header
	tail.Window = window
	return tail
}

// TranscriptItems is the item changes to one session's tail between two feed
// versions.
type TranscriptItems struct {
	// Header is serialized through serializeClientProjection.
	Header  *core.MaterializedSession
	Window  *core.ProjectionWindow
	Upserts []*core.TranscriptItem
	Removes []TailKey
}

func (i TranscriptItems) MarshalJSON() ([]byte, error) { return core.SerdeJSON(i) }

func (i TranscriptItems) MarshalJSONTo(enc *jsontext.Encoder) error {
	return i.encode(enc, "")
}

func (i TranscriptItems) encode(enc *jsontext.Encoder, kind string) error {
	var header json.RawMessage
	if i.Header != nil {
		var err error
		if header, err = serializeClientProjection(i.Header); err != nil {
			return err
		}
	}
	return core.SerdeEncode(enc, struct {
		Kind    string                 `json:"kind,omitempty"`
		Header  json.RawMessage        `json:"header,omitempty"`
		Window  *core.ProjectionWindow `json:"window,omitempty"`
		Upserts []*core.TranscriptItem `json:"upserts,omitempty"`
		Removes []TailKey              `json:"removes,omitempty"`
	}{kind, header, i.Window, i.Upserts, i.Removes})
}

func (i *TranscriptItems) UnmarshalJSON(data []byte) error {
	var value struct {
		Header  *core.MaterializedSession `json:"header"`
		Window  *core.ProjectionWindow    `json:"window"`
		Upserts []*core.TranscriptItem    `json:"upserts"`
		Removes []TailKey                 `json:"removes"`
	}
	if err := FeedDecodeStruct(data, &value, false); err != nil {
		return err
	}
	*i = TranscriptItems{Header: value.Header, Window: value.Window, Upserts: value.Upserts, Removes: value.Removes}
	return nil
}

// TranscriptChangeKind is what a delta says about one session's transcript
// tail.
type TranscriptChangeKind int

const (
	// TranscriptChangeItems: apply Items to the tail held at the delta's
	// starting cursor.
	TranscriptChangeItems TranscriptChangeKind = iota
	// TranscriptChangeRefetch: the change was too large to send: drop the
	// held tail and fetch it again.
	TranscriptChangeRefetch
	// TranscriptChangeRemoved: the session no longer publishes a tail.
	TranscriptChangeRemoved
)

// TranscriptChange is internally tagged on `kind`, snake_case; Items's
// fields follow the tag. One struct with a kind: Items belongs to Items.
type TranscriptChange struct {
	Kind  TranscriptChangeKind
	Items TranscriptItems
}

func (c TranscriptChange) MarshalJSON() ([]byte, error) { return core.SerdeJSON(c) }

func (c TranscriptChange) MarshalJSONTo(enc *jsontext.Encoder) error {
	switch c.Kind {
	case TranscriptChangeItems:
		return c.Items.encode(enc, "items")
	case TranscriptChangeRefetch:
		return enc.WriteValue(jsontext.Value(`{"kind":"refetch"}`))
	case TranscriptChangeRemoved:
		return enc.WriteValue(jsontext.Value(`{"kind":"removed"}`))
	}
	return fmt.Errorf("unknown transcript change kind %d", c.Kind)
}

func (c *TranscriptChange) UnmarshalJSON(data []byte) error {
	kind, err := FeedTag(data, "kind")
	if err != nil {
		return err
	}
	switch kind {
	case "items":
		var items TranscriptItems
		if err := items.UnmarshalJSON(data); err != nil {
			return err
		}
		*c = TranscriptChange{Kind: TranscriptChangeItems, Items: items}
	case "refetch":
		*c = TranscriptChange{Kind: TranscriptChangeRefetch}
	case "removed":
		*c = TranscriptChange{Kind: TranscriptChangeRemoved}
	default:
		return fmt.Errorf("unknown variant `%s`, expected one of `items`, `refetch`, `removed`", kind)
	}
	return nil
}

func (c TranscriptChange) IsEmpty() bool {
	return c.Kind == TranscriptChangeItems && c.Items.Header == nil && c.Items.Window == nil &&
		len(c.Items.Upserts) == 0 && len(c.Items.Removes) == 0
}

// SessionCpuViewState is which answer a session's CPU view holds.
type SessionCpuViewState int

const (
	SessionCpuViewMeasured SessionCpuViewState = iota
	SessionCpuViewUnavailable
)

// SessionCpuView is internally tagged on `state`, snake_case. One struct
// with a kind: Usage belongs to Measured, Reason to Unavailable.
type SessionCpuView struct {
	State  SessionCpuViewState
	Usage  core.SessionCpuUsage
	Reason string
}

func (v SessionCpuView) MarshalJSON() ([]byte, error) { return core.SerdeJSON(v) }

func (v SessionCpuView) MarshalJSONTo(enc *jsontext.Encoder) error {
	switch v.State {
	case SessionCpuViewMeasured:
		return core.SerdeEncode(enc, struct {
			State string               `json:"state"`
			Usage core.SessionCpuUsage `json:"usage"`
		}{"measured", v.Usage})
	case SessionCpuViewUnavailable:
		return core.SerdeEncode(enc, struct {
			State  string `json:"state"`
			Reason string `json:"reason"`
		}{"unavailable", v.Reason})
	}
	return fmt.Errorf("unknown session CPU view state %d", v.State)
}

func (v *SessionCpuView) UnmarshalJSON(data []byte) error {
	state, err := FeedTag(data, "state")
	if err != nil {
		return err
	}
	switch state {
	case "measured":
		var value struct {
			Usage core.SessionCpuUsage `json:"usage"`
		}
		if err := FeedDecodeStruct(data, &value, false, "usage"); err != nil {
			return err
		}
		*v = SessionCpuView{State: SessionCpuViewMeasured, Usage: value.Usage}
	case "unavailable":
		var value struct {
			Reason string `json:"reason"`
		}
		if err := FeedDecodeStruct(data, &value, false, "reason"); err != nil {
			return err
		}
		*v = SessionCpuView{State: SessionCpuViewUnavailable, Reason: value.Reason}
	default:
		return fmt.Errorf("unknown variant `%s`, expected `measured` or `unavailable`", state)
	}
	return nil
}

// KeyChange is one (String, Option<T>) of a KeyChanges: the record at ID
// now, or nil when it was removed. It serializes as the tuple:
// ["id", value-or-null].
type KeyChange[T any] struct {
	ID    string
	Value *T
}

func (c KeyChange[T]) MarshalJSON() ([]byte, error) { return core.SerdeJSON(c) }

func (c KeyChange[T]) MarshalJSONTo(enc *jsontext.Encoder) error {
	return encodeKeyChange(enc, c.ID, c.Value)
}

func encodeKeyChange(enc *jsontext.Encoder, id string, value any) error {
	if err := enc.WriteToken(jsontext.BeginArray); err != nil {
		return err
	}
	if err := enc.WriteToken(jsontext.String(id)); err != nil {
		return err
	}
	if err := core.SerdeEncode(enc, value); err != nil {
		return err
	}
	return enc.WriteToken(jsontext.EndArray)
}

func (c *KeyChange[T]) UnmarshalJSON(data []byte) error {
	var parts []json.RawMessage
	if err := json.Unmarshal(data, &parts); err != nil {
		return err
	}
	if len(parts) != 2 {
		return fmt.Errorf("invalid length %d, expected a tuple of size 2", len(parts))
	}
	if err := json.Unmarshal(parts[0], &c.ID); err != nil {
		return err
	}
	c.Value = nil
	if string(bytes.TrimSpace(parts[1])) == "null" {
		return nil
	}
	var value T
	if err := json.Unmarshal(parts[1], &value); err != nil {
		return err
	}
	c.Value = &value
	return nil
}

// KeyChanges is Rust's Vec<(String, Option<T>)>.
type KeyChanges[T any] = []KeyChange[T]

// KeyedTranscriptChange is one (String, TranscriptChange) of
// RuntimeDelta.Transcripts, serialized as the tuple.
type KeyedTranscriptChange struct {
	ID     string
	Change TranscriptChange
}

func (c KeyedTranscriptChange) MarshalJSON() ([]byte, error) { return core.SerdeJSON(c) }

func (c KeyedTranscriptChange) MarshalJSONTo(enc *jsontext.Encoder) error {
	return encodeKeyChange(enc, c.ID, c.Change)
}

func (c *KeyedTranscriptChange) UnmarshalJSON(data []byte) error {
	var parts []json.RawMessage
	if err := json.Unmarshal(data, &parts); err != nil {
		return err
	}
	if len(parts) != 2 {
		return fmt.Errorf("invalid length %d, expected a tuple of size 2", len(parts))
	}
	if err := json.Unmarshal(parts[0], &c.ID); err != nil {
		return err
	}
	return json.Unmarshal(parts[1], &c.Change)
}

// RuntimeDelta is what changed between two feed versions.
type RuntimeDelta struct {
	PriorityNotifications *core.PriorityNotifications         `json:"priority_notifications,omitempty"`
	PriorityActivity      *core.PriorityActivity              `json:"priority_activity,omitempty"`
	Revision              *uint64                             `json:"revision"`
	Records               KeyChanges[core.SessionRecord]      `json:"records"`
	EnvironmentOwners     KeyChanges[string]                  `json:"environment_owners,omitempty"`
	Subagents             KeyChanges[core.SubagentMetadata]   `json:"subagents"`
	Sessions              KeyChanges[RuntimeSessionView]      `json:"sessions"`
	Verdicts              KeyChanges[SessionVerdict]          `json:"verdicts"`
	Moves                 KeyChanges[core.MoveOperation]      `json:"moves"`
	NativeAgents          KeyChanges[core.NativeAgentSummary] `json:"native_agents"`
	SessionCPU            KeyChanges[SessionCpuView]          `json:"session_cpu"`
	Metadata              *RuntimeMetadata                    `json:"metadata"`
	Transcripts           []KeyedTranscriptChange             `json:"transcripts,omitempty"`
	// DecisionCards is the open cards that appeared, changed or closed.
	DecisionCards KeyChanges[core.DecisionCard] `json:"decision_cards,omitempty"`
	// DecisionCardsDeferred: the card changes were too many to send in this
	// delta, so DecisionCards is empty and the receiver reads them, from the
	// cursor this delta is from to the one it brings it to, as a stream.
	DecisionCardsDeferred bool `json:"decision_cards_deferred,omitempty"`
}

func (d RuntimeDelta) MarshalJSON() ([]byte, error) { return core.SerdeJSON(d) }

func (d RuntimeDelta) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RuntimeDelta
	value := plain(d)
	if value.Records == nil {
		value.Records = KeyChanges[core.SessionRecord]{}
	}
	if value.Verdicts == nil {
		value.Verdicts = KeyChanges[SessionVerdict]{}
	}
	if value.Subagents == nil {
		value.Subagents = KeyChanges[core.SubagentMetadata]{}
	}
	if value.Sessions == nil {
		value.Sessions = KeyChanges[RuntimeSessionView]{}
	}
	if value.Moves == nil {
		value.Moves = KeyChanges[core.MoveOperation]{}
	}
	if value.NativeAgents == nil {
		value.NativeAgents = KeyChanges[core.NativeAgentSummary]{}
	}
	if value.SessionCPU == nil {
		value.SessionCPU = KeyChanges[SessionCpuView]{}
	}
	return core.SerdeEncode(enc, value)
}

func (d *RuntimeDelta) UnmarshalJSON(data []byte) error {
	type plain RuntimeDelta
	var value plain
	if err := FeedDecodeStruct(data, &value, false,
		"records", "subagents", "sessions", "moves", "native_agents"); err != nil {
		return err
	}
	*d = RuntimeDelta(value)
	return nil
}

// RuntimeFrameKind is which publication a frame carries.
type RuntimeFrameKind int

const (
	RuntimeFrameSnapshot RuntimeFrameKind = iota
	RuntimeFrameDelta
	RuntimeFrameResetRequired
)

// RuntimeFrame is one publication of the feed. Externally tagged, as serde
// writes an enum without attributes: {"Snapshot":{...}}, {"Delta":{...}} or
// "ResetRequired". One struct with a kind: Cursor belongs to Snapshot and
// Delta, Projection to Snapshot, From and Changes to Delta.
type RuntimeFrame struct {
	Kind       RuntimeFrameKind
	Cursor     RuntimeCursor
	Projection *RuntimeProjection
	From       RuntimeCursor
	Changes    *RuntimeDelta
}

func (f RuntimeFrame) MarshalJSON() ([]byte, error) { return core.SerdeJSON(f) }

func (f RuntimeFrame) MarshalJSONTo(enc *jsontext.Encoder) error {
	switch f.Kind {
	case RuntimeFrameSnapshot:
		if f.Projection == nil {
			return errors.New("a snapshot frame has no projection")
		}
		return encodeRuntimeFrame(enc, "Snapshot", struct {
			Cursor     RuntimeCursor      `json:"cursor"`
			Projection *RuntimeProjection `json:"projection"`
		}{f.Cursor, f.Projection})
	case RuntimeFrameDelta:
		if f.Changes == nil {
			return errors.New("a delta frame has no changes")
		}
		return encodeRuntimeFrame(enc, "Delta", struct {
			From    RuntimeCursor `json:"from"`
			Cursor  RuntimeCursor `json:"cursor"`
			Changes *RuntimeDelta `json:"changes"`
		}{f.From, f.Cursor, f.Changes})
	case RuntimeFrameResetRequired:
		return enc.WriteToken(jsontext.String("ResetRequired"))
	}
	return fmt.Errorf("unknown runtime frame kind %d", f.Kind)
}

func encodeRuntimeFrame(enc *jsontext.Encoder, tag string, body any) error {
	if err := enc.WriteToken(jsontext.BeginObject); err != nil {
		return err
	}
	if err := enc.WriteToken(jsontext.String(tag)); err != nil {
		return err
	}
	if err := core.SerdeEncode(enc, body); err != nil {
		return err
	}
	return enc.WriteToken(jsontext.EndObject)
}

func (f *RuntimeFrame) UnmarshalJSON(data []byte) error {
	var unit string
	if json.Unmarshal(data, &unit) == nil {
		if unit != "ResetRequired" {
			return fmt.Errorf("unknown variant `%s`, expected one of `Snapshot`, `Delta`, `ResetRequired`", unit)
		}
		*f = RuntimeFrame{Kind: RuntimeFrameResetRequired}
		return nil
	}
	fields, err := FeedObjectFields(data)
	if err != nil {
		return err
	}
	if len(fields) != 1 {
		return errors.New("invalid value: map, expected map with a single key")
	}
	for tag, content := range fields {
		switch tag {
		case "Snapshot":
			var value struct {
				Cursor     RuntimeCursor      `json:"cursor"`
				Projection *RuntimeProjection `json:"projection"`
			}
			if err := FeedDecodeStruct(content, &value, false, "cursor", "projection"); err != nil {
				return err
			}
			*f = RuntimeFrame{Kind: RuntimeFrameSnapshot, Cursor: value.Cursor, Projection: value.Projection}
		case "Delta":
			var value struct {
				From    RuntimeCursor `json:"from"`
				Cursor  RuntimeCursor `json:"cursor"`
				Changes *RuntimeDelta `json:"changes"`
			}
			if err := FeedDecodeStruct(content, &value, false, "from", "cursor", "changes"); err != nil {
				return err
			}
			*f = RuntimeFrame{Kind: RuntimeFrameDelta, From: value.From, Cursor: value.Cursor, Changes: value.Changes}
		case "ResetRequired":
			*f = RuntimeFrame{Kind: RuntimeFrameResetRequired}
		default:
			return fmt.Errorf("unknown variant `%s`, expected one of `Snapshot`, `Delta`, `ResetRequired`", tag)
		}
	}
	return nil
}

// RuntimeDeltaBetween is Rust's RuntimeDelta::between.
func RuntimeDeltaBetween(before, after *RuntimeProjection) RuntimeDelta {
	delta := RuntimeDelta{
		Records:           changes(before.Records, after.Records, feedJSONEqual[core.SessionRecord]),
		EnvironmentOwners: changes(before.EnvironmentOwners, after.EnvironmentOwners, feedComparableEqual[string]),
		Subagents:         changes(before.Subagents, after.Subagents, feedJSONEqual[core.SubagentMetadata]),
		Sessions:          changes(before.Sessions, after.Sessions, runtimeSessionViewEqual),
		Verdicts:          changes(before.Verdicts, after.Verdicts, sessionVerdictEqual),
		Moves:             changes(before.Moves, after.Moves, feedJSONEqual[core.MoveOperation]),
		NativeAgents:      changes(before.NativeAgents, after.NativeAgents, feedJSONEqual[core.NativeAgentSummary]),
		SessionCPU:        changes(before.SessionCPU, after.SessionCPU, feedJSONEqual[SessionCpuView]),
		DecisionCards:     changes(before.DecisionCards, after.DecisionCards, feedJSONEqual[core.DecisionCard]),
	}
	if after.PriorityNotifications != nil && before.PriorityNotifications != after.PriorityNotifications && !reflect.DeepEqual(before.PriorityNotifications, after.PriorityNotifications) {
		delta.PriorityNotifications = after.PriorityNotifications
	}
	if after.PriorityActivity != nil && before.PriorityActivity != after.PriorityActivity && !reflect.DeepEqual(before.PriorityActivity, after.PriorityActivity) {
		delta.PriorityActivity = after.PriorityActivity
	}
	if before.Revision != after.Revision {
		revision := after.Revision
		delta.Revision = &revision
	}
	if !before.Metadata.Equal(&after.Metadata) {
		metadata := after.Metadata
		delta.Metadata = &metadata
	}
	for id, tail := range before.Transcripts.Changes(after.Transcripts, sessionTailEqual) {
		var change TranscriptChange
		held := before.Transcripts.GetShared(id)
		switch {
		case tail != nil && held != nil:
			change = tail.ChangeFrom(held)
		case tail != nil:
			// A tail the receiver cannot hold yet is fetched, not sent whole
			// inside a delta.
			change = TranscriptChange{Kind: TranscriptChangeRefetch}
		default:
			change = TranscriptChange{Kind: TranscriptChangeRemoved}
		}
		delta.Transcripts = append(delta.Transcripts, KeyedTranscriptChange{ID: id, Change: change})
	}
	return delta
}

func (d *RuntimeDelta) IsEmpty() bool {
	return d.PriorityNotifications == nil && d.PriorityActivity == nil && d.Revision == nil && len(d.Records) == 0 && len(d.EnvironmentOwners) == 0 &&
		len(d.Subagents) == 0 && len(d.Sessions) == 0 && len(d.Verdicts) == 0 &&
		len(d.Moves) == 0 && len(d.NativeAgents) == 0 && len(d.SessionCPU) == 0 &&
		d.Metadata == nil && len(d.Transcripts) == 0 && len(d.DecisionCards) == 0 && !d.DecisionCardsDeferred
}

func (d *RuntimeDelta) apply(projection *RuntimeProjection) {
	if d.PriorityNotifications != nil {
		projection.PriorityNotifications = d.PriorityNotifications
	}
	if d.PriorityActivity != nil {
		projection.PriorityActivity = d.PriorityActivity
	}
	if d.Revision != nil {
		projection.Revision = *d.Revision
	}
	applyKeys(&projection.Records, d.Records)
	applyKeys(&projection.EnvironmentOwners, d.EnvironmentOwners)
	applyKeys(&projection.Subagents, d.Subagents)
	applyKeys(&projection.Sessions, d.Sessions)
	applyKeys(&projection.Verdicts, d.Verdicts)
	applyKeys(&projection.Moves, d.Moves)
	applyKeys(&projection.NativeAgents, d.NativeAgents)
	applyKeys(&projection.SessionCPU, d.SessionCPU)
	applyKeys(&projection.DecisionCards, d.DecisionCards)
	if d.Metadata != nil {
		projection.Metadata = *d.Metadata
	}
	// Only the tails this receiver holds are followed; the others are
	// fetched when needed, at a cursor of their own.
	for _, entry := range d.Transcripts {
		switch entry.Change.Kind {
		case TranscriptChangeItems:
			if tail := projection.Transcripts.GetMut(entry.ID); tail != nil {
				tail.apply(entry.Change.Items)
			}
		default:
			projection.Transcripts.Remove(entry.ID)
		}
	}
}

// changes is what turns before into after, record by record; eq is T's
// PartialEq.
func changes[T any](before, after core.SnapshotMap[string, T], eq func(a, b *T) bool) KeyChanges[T] {
	var result KeyChanges[T]
	for id, value := range before.Changes(after, eq) {
		change := KeyChange[T]{ID: id}
		if value != nil {
			copied := *value
			change.Value = &copied
		}
		result = append(result, change)
	}
	return result
}

func applyKeys[T any](m *core.SnapshotMap[string, T], changes KeyChanges[T]) {
	for _, change := range changes {
		if change.Value != nil {
			m.Insert(change.ID, *change.Value)
		} else {
			m.Remove(change.ID)
		}
	}
}

// RuntimeReplica is a client's copy of the feed.
type RuntimeReplica struct {
	Cursor     *RuntimeCursor
	Projection RuntimeProjection
	// DecisionCardsSynced is whether Projection.DecisionCards holds the
	// daemon's open cards at Cursor. A snapshot or reset leaves it false:
	// the cards are streamed at the cursor, not carried by the frame, and
	// deltas only follow them once they are held.
	DecisionCardsSynced bool
	// DecisionCardsDeltaFrom is, while the cards are not synced, the cursor
	// they are held at: the changes since then are read, not the whole set.
	// Nil means the whole set is read.
	DecisionCardsDeltaFrom *RuntimeCursor
	// PublishedAlertSequence is the alert frontier the consumer has been
	// handed: it moves only when a publication is taken, so alerts a
	// snapshot carried stay owed until then, however often the cursor is
	// replaced meanwhile. Nil until the replica has published.
	PublishedAlertSequence *uint64
}

// AlertFrontier is the alert sequence a request for a new cursor starts
// from: everything through it has been published.
func (r *RuntimeReplica) AlertFrontier() uint64 {
	switch {
	case r.PublishedAlertSequence != nil:
		return *r.PublishedAlertSequence
	case r.Cursor != nil:
		return r.Cursor.AlertSequence
	default:
		return r.Projection.Metadata.AlertHighSequence
	}
}

// TakePublication is the projection for one publication. The transient alert
// batch belongs to this publication only, including across unchanged polls,
// and the alerts it carries are published from here on.
func (r *RuntimeReplica) TakePublication() RuntimeProjection {
	events := r.Projection.Metadata.AlertEvents
	r.Projection.Metadata.AlertEvents = nil
	published := max(r.Projection.Metadata.AlertHighSequence, r.AlertFrontier())
	if r.Cursor != nil {
		published = max(published, r.Cursor.AlertSequence)
	}
	r.PublishedAlertSequence = &published
	projection := r.Projection
	projection.Metadata.AlertEvents = events
	if r.Cursor != nil {
		projection.Incarnation = r.Cursor.Incarnation
	}
	return projection
}

// Apply validates the entire cursor before applying any part of a
// publication.
func (r *RuntimeReplica) Apply(frame RuntimeFrame) (bool, error) {
	retainAlerts := func(after, through uint64) {
		r.Projection.Metadata.AlertEvents = slices.DeleteFunc(r.Projection.Metadata.AlertEvents, func(event AlertEvent) bool {
			return !(event.Sequence > after && event.Sequence <= through)
		})
	}
	switch frame.Kind {
	case RuntimeFrameSnapshot:
		acknowledged := r.AlertFrontier()
		// The open cards are the same in every scope, so a snapshot of the
		// same daemon, at or after the cursor the cards are held at, keeps
		// them and reads only what changed since; any other snapshot starts
		// them again.
		heldCards := r.Projection.DecisionCards
		var cardsBase *RuntimeCursor
		sameDaemon := func(base RuntimeCursor) bool {
			return base.Incarnation == frame.Cursor.Incarnation && base.Sequence <= frame.Cursor.Sequence
		}
		if r.Cursor != nil && sameDaemon(*r.Cursor) && r.DecisionCardsSynced {
			base := *r.Cursor
			cardsBase = &base
		} else if r.DecisionCardsDeltaFrom != nil && !r.DecisionCardsSynced && sameDaemon(*r.DecisionCardsDeltaFrom) {
			base := *r.DecisionCardsDeltaFrom
			cardsBase = &base
		}
		r.Projection = *frame.Projection
		r.DecisionCardsSynced = false
		r.DecisionCardsDeltaFrom = nil
		if cardsBase != nil {
			r.Projection.DecisionCards = heldCards
			if cardsBase.Sequence == frame.Cursor.Sequence {
				r.DecisionCardsSynced = true
			} else {
				r.DecisionCardsDeltaFrom = cardsBase
			}
		}
		retainAlerts(acknowledged, frame.Cursor.AlertSequence)
		cursor := frame.Cursor
		r.Cursor = &cursor
		return true, nil
	case RuntimeFrameDelta:
		from, cursor := frame.From, frame.Cursor
		if r.Cursor != nil && r.Cursor.Equal(cursor) {
			r.Projection.Metadata.AlertEvents = nil
			return false, nil
		}
		if r.Cursor == nil || !r.Cursor.Equal(from) {
			return false, errors.New("runtime cursor gap")
		}
		if !(from.Incarnation == cursor.Incarnation && (from.Sequence < cursor.Sequence ||
			(from.Sequence == cursor.Sequence && from.AlertSequence < cursor.AlertSequence))) {
			return false, errors.New("invalid runtime cursor transition")
		}
		r.Projection.Metadata.AlertEvents = nil
		frame.Changes.apply(&r.Projection)
		if frame.Changes.DecisionCardsDeferred && r.DecisionCardsSynced {
			// The cards held are at the cursor this delta is from; a replica
			// already waiting for cards keeps the earlier cursor it holds.
			base := from
			r.DecisionCardsDeltaFrom = &base
			r.DecisionCardsSynced = false
		}
		retainAlerts(from.AlertSequence, cursor.AlertSequence)
		r.Cursor = &cursor
		return true, nil
	case RuntimeFrameResetRequired:
		r.Projection.Metadata.AlertEvents = nil
		r.Cursor = nil
		r.DecisionCardsSynced = false
		r.DecisionCardsDeltaFrom = nil
		return false, nil
	}
	panic(fmt.Sprintf("unclassified RuntimeFrame kind %d", int(frame.Kind)))
}

// serializeClientProjection writes projection without the internal
// `answered_through` of its last turn outcome: older clients strictly decode
// the shared internal outcome inside projections.
func serializeClientProjection(projection any) ([]byte, error) {
	encoded, err := FeedMarshalJSON(projection)
	if err != nil {
		return nil, err
	}
	value, err := jsonvalue.Parse(encoded)
	if err != nil {
		return nil, err
	}
	object, ok := value.(jsonvalue.Object)
	if !ok {
		return encoded, nil
	}
	outcome, ok := object.Get("last_turn_outcome")
	if outcomeObject, isObject := outcome.(jsonvalue.Object); ok && isObject {
		outcomeObject = outcomeObject.Clone()
		// serde_json's Map::remove with preserve_order is a swap remove.
		outcomeObject.SwapDelete("answered_through")
		object.Set("last_turn_outcome", outcomeObject)
	}
	return jsonvalue.Marshal(object)
}

func (v *RuntimeSessionView) withErrorIn(l l10n.Localizer) *RuntimeSessionView {
	if v == nil || v.Error == nil || v.Error.Words == nil {
		return v
	}
	view := *v
	detail := v.Error.In(l)
	view.Error = &detail
	return &view
}

// In localizes a snapshot for one reader without changing the publication.
func (p RuntimeProjection) In(l l10n.Localizer) RuntimeProjection {
	p.Metadata = p.Metadata.in(l)
	for id, view := range p.Sessions.All() {
		if in := view.withErrorIn(l); in != view {
			p.Sessions.Insert(id, *in)
		}
	}
	p.PriorityNotifications = p.PriorityNotifications.In(l)
	p.PriorityActivity = p.PriorityActivity.In(l)
	return p
}

// In is the frame with notices, errors and questions worded
// in l's language: the daemon serves terminals of several languages from one
// publication, so each response words them for the client it answers. The frame
// itself is not changed; what was made as a plain sentence stays English.
func (f RuntimeFrame) In(l l10n.Localizer) RuntimeFrame {
	if f.Projection != nil {
		projection := f.Projection.In(l)
		f.Projection = &projection
	}
	if f.Changes != nil {
		changes := *f.Changes
		if changes.Metadata != nil {
			metadata := changes.Metadata.in(l)
			changes.Metadata = &metadata
		}
		changes.PriorityNotifications = changes.PriorityNotifications.In(l)
		changes.PriorityActivity = changes.PriorityActivity.In(l)
		changes.Transcripts = transcriptsIn(changes.Transcripts, l)
		copied := false
		for i, change := range f.Changes.Sessions {
			if in := change.Value.withErrorIn(l); in != change.Value {
				if !copied {
					changes.Sessions = slices.Clone(changes.Sessions)
					copied = true
				}
				changes.Sessions[i].Value = in
			}
		}
		f.Changes = &changes
	}
	return f
}

// in is the metadata with its notices, its alerts, its reviews and the questions
// on its cards in l's language.
func (m RuntimeMetadata) in(l l10n.Localizer) RuntimeMetadata {
	if slices.ContainsFunc(m.Lifecycles, func(operation RuntimeLifecycleView) bool { return operation.Words != nil }) {
		m.Lifecycles = slices.Clone(m.Lifecycles)
		for i, operation := range m.Lifecycles {
			if operation.Words != nil {
				m.Lifecycles[i].Notice = new(operation.Words.In(l))
			}
		}
	}
	m.Notices = NoticesIn(m.Notices, l)
	if m.StagingWarningWords != nil {
		m.StagingWarning = m.StagingWarningWords.In(l)
	}
	if slices.ContainsFunc(m.StartupDiagnostics, func(d StartupDiagnostic) bool { return d.Words != nil }) {
		m.StartupDiagnostics = slices.Clone(m.StartupDiagnostics)
		for i := range m.StartupDiagnostics {
			m.StartupDiagnostics[i] = m.StartupDiagnostics[i].In(l)
		}
	}
	if slices.ContainsFunc(m.AlertEvents, func(event AlertEvent) bool { return event.Words != nil }) {
		m.AlertEvents = slices.Clone(m.AlertEvents)
		for i := range m.AlertEvents {
			m.AlertEvents[i] = m.AlertEvents[i].In(l)
		}
	}
	if m.NotificationCards != nil {
		// An insert replaces the copy's tree, so the shared cards stay as they are.
		cards := *m.NotificationCards
		for session, card := range m.NotificationCards.All() {
			if card.Form != nil && card.Form.Words != nil {
				cards.Insert(session, card.In(l))
				m.NotificationCards = &cards
			}
		}
	}
	m.Reviews = slices.Clone(m.Reviews)
	for i, review := range m.Reviews {
		m.Reviews[i] = review.In(l)
	}
	return m
}

// transcriptsIn is the changes with the pending questions of their headers in
// l's language.
func transcriptsIn(changes []KeyedTranscriptChange, l l10n.Localizer) []KeyedTranscriptChange {
	var worded []KeyedTranscriptChange
	for i := range changes {
		header := changes[i].Change.Items.Header
		if in := header.QuestionsIn(l); in != header {
			if worded == nil {
				worded = slices.Clone(changes)
			}
			worded[i].Change.Items.Header = in
		}
	}
	if worded == nil {
		return changes
	}
	return worded
}
