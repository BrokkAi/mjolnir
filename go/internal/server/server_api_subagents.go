// Port of mj-server/src/server/api/subagents.rs.
//
// Sub-agent spawning and the profile, model and effort choice every spawn,
// oracle, reviewer and primary-session request goes through: candidates are
// ranked by quota and drawn by the shared profile scheduler (accounts).

package server

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

const maxSubagentContextBytes = 256 * 1024

// spawnSubagent is `POST /api/v1/sessions/{session_id}/subagents`: it answers
// 201 with a SubagentView. Extractors: Path<String>,
// Json<SpawnSubagentRequest> (deny_unknown_fields).
func spawnSubagent(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/subagents.rs spawn_subagent")
}

// ReservationSlot is a shared handle for an in-flight quota placement
// reservation. Copies share the slot; the reservation is committed or
// released at most once (releasing is the reservation's own Drop). All
// slots compare equal (Rust's `PartialEq`).
type ReservationSlot struct {
	cell *reservationSlotCell
}

type reservationSlotCell struct {
	mu          sync.Mutex
	reservation *accounts.PlacementReservation
}

// NewReservationSlot is `ReservationSlot::new`.
func NewReservationSlot(reservation *accounts.PlacementReservation) ReservationSlot {
	return ReservationSlot{cell: &reservationSlotCell{reservation: reservation}}
}

// CommitSession (Rust `commit`) ties the reservation to the session that used it (nil session id
// releases it), then empties the slot.
func (s ReservationSlot) CommitSession(sessionID *string) {
	panic("unported: mj-server/src/server/api/subagents.rs ReservationSlot::commit")
}

// Commit is `ReviewReservationCommit::commit`, so a ReservationSlot is a
// core.ReviewReservationCommit.
func (s ReservationSlot) Commit(childSessionID string) {
	panic("unported: mj-server/src/server/api/subagents.rs ReservationSlot as ReviewReservationCommit::commit")
}

// SubagentSelection is the profile, model and effort a spawn runs its child
// with.
type SubagentSelection struct {
	ProfileID   string
	Model       string
	Effort      *string
	FastMode    bool
	Reservation ReservationSlot
}

// ProviderSessionSelection is a profile chosen by load-balancing across a
// single quota provider.
type ProviderSessionSelection struct {
	ProfileID   string
	Reservation ReservationSlot
}

// modelCandidate is a candidate offering a model, with its schedule. It reads
// through to its SubagentCandidate (Rust's Deref).
type modelCandidate struct {
	candidate accounts.SubagentCandidate
	model     core.ModelCatalogModelOffer
	scheduled accounts.ScheduledCandidate
}

// choiceCandidate is a candidate for one configured choice.
type choiceCandidate struct {
	candidate    accounts.SubagentCandidate
	model        core.ModelCatalogModelOffer
	choiceEffort *string
	scheduled    accounts.ScheduledCandidate
}

func scheduledCandidate(candidate *accounts.SubagentCandidate, model string, effort *string) accounts.ScheduledCandidate {
	panic("unported: mj-server/src/server/api/subagents.rs scheduled_candidate")
}

// ResolveSubagentPolicySelection resolves the session override or global task
// choices, drawing a profile by quota.
func ResolveSubagentPolicySelection(ctx context.Context, backend SubagentBackend, parentProfile string, policy *core.SubagentPolicy, taskType core.SubagentTaskType) (SubagentSelection, error) {
	panic("unported: mj-server/src/server/api/subagents.rs resolve_subagent_policy_selection")
}

// ResolveOracleSelection is the profile and effort for the oracle's model
// choices. Like a spawn, it ranks the enabled profiles that offer any
// configured model by quota.
func ResolveOracleSelection(ctx context.Context, backend SubagentBackend, parentProfile string, choices []core.SubagentChoice) (SubagentSelection, error) {
	panic("unported: mj-server/src/server/api/subagents.rs resolve_oracle_selection")
}

// ResolvePrimarySessionSelection load-balances a bare `mj new` session across
// configured `[[subagents.primary]]` choices.
func ResolvePrimarySessionSelection(ctx context.Context, backend SubagentBackend, rankingAnchor *string, choices []core.SubagentChoice) (SubagentSelection, error) {
	panic("unported: mj-server/src/server/api/subagents.rs resolve_primary_session_selection")
}

// ResolveProviderSessionSelection load-balances across enabled profiles
// belonging to provider using the shared quota-weighted profile scheduler.
func ResolveProviderSessionSelection(ctx context.Context, backend SubagentBackend, config *core.Config, provider *core.QuotaProvider, subagents *core.SubagentPolicy) (ProviderSessionSelection, error) {
	panic("unported: mj-server/src/server/api/subagents.rs resolve_provider_session_selection")
}

func resolveChoicesSelection(ctx context.Context, backend SubagentBackend, choices []core.SubagentChoice, source modelProfileCandidateSource, category *string) (SubagentSelection, error) {
	panic("unported: mj-server/src/server/api/subagents.rs resolve_choices_selection")
}

// resolveSessionModelProfileSelection chooses a profile for a user-created
// session from all enabled, usable profiles and validates its effort.
func resolveSessionModelProfileSelection(ctx context.Context, backend SubagentBackend, rankingAnchor *string, model string, effort *string) (SubagentSelection, error) {
	panic("unported: mj-server/src/server/api/subagents.rs resolve_session_model_profile_selection")
}

// candidateSourceKind is which candidate set a selection draws from.
type candidateSourceKind int

const (
	candidateSourceSession candidateSourceKind = iota
	candidateSourceSubagents
	candidateSourceReviewers
	candidateSourceReviewersReady
)

// modelProfileCandidateSource is where the candidate profiles come from:
// Session{rankingAnchor}, Subagents{parentProfile}, Reviewers, ReviewersReady.
type modelProfileCandidateSource struct {
	kind          candidateSourceKind
	rankingAnchor *string
	parentProfile string
}

func (s modelProfileCandidateSource) profileDescription() string {
	panic("unported: mj-server/src/server/api/subagents.rs ModelProfileCandidateSource::profile_description")
}

// effortRequirementKind is how strictly an effort is required.
type effortRequirementKind int

const (
	effortRequirementAny effortRequirementKind = iota
	effortRequirementDefault
	effortRequirementExact
)

// effortRequirement is Any, Default or Exact(effort).
type effortRequirement struct {
	kind  effortRequirementKind
	exact string
}

// ResolveReviewerModelProfileSelection: a reviewer uses the same
// enabled-profile chooser and effort validation as spawn.
func ResolveReviewerModelProfileSelection(ctx context.Context, backend SubagentBackend, model string, effort *string, category string) (SubagentSelection, error) {
	panic("unported: mj-server/src/server/api/subagents.rs resolve_reviewer_model_profile_selection")
}

// withCouldNotCheck adds the profiles whose capabilities could not be checked
// to a refusal, except the alreadyListed ones its message names.
func withCouldNotCheck(failure *ApiFailure, unavailable [][2]string, alreadyListed []string) *ApiFailure {
	panic("unported: mj-server/src/server/api/subagents.rs with_could_not_check")
}

// ResolvePinnedReviewerModelProfileSelection: a pinned reviewer still runs
// only a model its profile offers, as the profile's allow-list filters it.
// Its configured effort needs no discovery: the harness reports a value it
// rejects.
func ResolvePinnedReviewerModelProfileSelection(ctx context.Context, backend SubagentBackend, profile, model string, effort *string) (SubagentSelection, error) {
	panic("unported: mj-server/src/server/api/subagents.rs resolve_pinned_reviewer_model_profile_selection")
}

func resolveModelProfileSelectionMatching(
	ctx context.Context,
	backend SubagentBackend,
	profileID *string,
	model string,
	requirement effortRequirement,
	inheritedEffort *string,
	source modelProfileCandidateSource,
	category *string,
) (SubagentSelection, error) {
	panic("unported: mj-server/src/server/api/subagents.rs resolve_model_profile_selection_matching")
}

func resolveModelProfileSelectionFrom(
	ctx context.Context,
	backend SubagentBackend,
	candidates accounts.SubagentCandidates,
	profileID *string,
	model string,
	requirement effortRequirement,
	inheritedEffort *string,
	source modelProfileCandidateSource,
	category *string,
) (SubagentSelection, error) {
	panic("unported: mj-server/src/server/api/subagents.rs resolve_model_profile_selection_from")
}

func modelEfforts(ctx context.Context, backend SubagentBackend, candidate *accounts.SubagentCandidate, model string) ([]core.SessionConfigChoice, error) {
	panic("unported: mj-server/src/server/api/subagents.rs model_efforts")
}

func selection(profileID, model string, effort *string) SubagentSelection {
	panic("unported: mj-server/src/server/api/subagents.rs selection")
}

func effortNames(efforts []core.SessionConfigChoice) string {
	panic("unported: mj-server/src/server/api/subagents.rs effort_names")
}

// childEffort is the effort a child starts with, from the efforts its model
// offers. A requested effort must be one of them; a model that offers none
// takes no effort at all. An omitted effort follows the parent's only when the
// child's model offers it, so a parent at `high` can delegate to a model
// without efforts.
func childEffort(model string, offered []core.SessionConfigChoice, requested, parent *string) (*string, error) {
	panic("unported: mj-server/src/server/api/subagents.rs child_effort")
}

// unhealthyNote is "profile codex2 is rate-limited until 2026-10-25 14:05:00
// UTC (...)" when the candidate's sessions just failed running model; nil
// otherwise.
func unhealthyNote(candidate *accounts.SubagentCandidate, model string) *string {
	panic("unported: mj-server/src/server/api/subagents.rs unhealthy_note")
}

// allUnhealthy is the refusal when every profile that could run model is
// marked. It is a conflict, not a bad request: the same spawn succeeds once a
// mark ends.
func allUnhealthy(model string, notes []string, profileDescription string) *ApiFailure {
	panic("unported: mj-server/src/server/api/subagents.rs all_unhealthy")
}

func nowEpochSeconds() int64 {
	panic("unported: mj-server/src/server/api/subagents.rs now_epoch_seconds")
}

// mergeSameModels is the candidates `list_profiles` shows: ranked, with
// profiles of one harness that offer exactly the same models merged into the
// best-ranked of them. Several logins of one account type become one entry,
// and a profile that offers different models is never hidden behind another
// (Rust: `#[cfg(test)]`).
func mergeSameModels(candidates []accounts.SubagentCandidate, parentProfile, model string, nowSeconds int64) []accounts.SubagentCandidate {
	panic("unported: mj-server/src/server/api/subagents.rs merge_same_models")
}

// noProfileOffers is a refusal that lists the models each candidate offers and
// profiles that could not be checked.
func noProfileOffers(model string, offered []accounts.SubagentCandidate, unavailable [][2]string, profileDescription string) string {
	panic("unported: mj-server/src/server/api/subagents.rs no_profile_offers")
}

// snapshotCatchUp is how long a just-created session is waited for in the
// viewer snapshot.
//
// The snapshot is republished on a tick, so a child registered a moment ago is
// usually not in it yet. Answering "unknown session" for a spawn that
// succeeded tells the caller its child does not exist while that child is
// starting, and invites it to spawn a second one.
const snapshotCatchUp = 10 * time.Second

func awaitSessionRecord(ctx context.Context, state *serverState, sessionID string) (ApiSession, error) {
	panic("unported: mj-server/src/server/api/subagents.rs await_session_record")
}

// listSubagents is `GET /api/v1/sessions/{session_id}/subagents`: a
// SubagentListResponse. Extractors: Path<String>.
func listSubagents(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/subagents.rs list_subagents")
}

// buildSubagentPrompt: new assignments have one text input; children read
// their own source files.
func buildSubagentPrompt(instructions string) (string, error) {
	panic("unported: mj-server/src/server/api/subagents.rs build_subagent_prompt")
}

// LegacySubagentSourceRange is compatibility for accepted requests from
// workers running an older build.
type LegacySubagentSourceRange struct {
	File  string
	Start uint64
	End   uint64
}

func BuildLegacySubagentPrompt(ctx context.Context, backend SubagentBackend, parentSessionID, instructions string, context_ *string, ranges []LegacySubagentSourceRange) (string, error) {
	panic("unported: mj-server/src/server/api/subagents.rs build_legacy_subagent_prompt")
}
