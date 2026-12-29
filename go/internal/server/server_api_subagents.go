// Port of mj-server/src/server/api/subagents.rs.
//
// Sub-agent spawning and the profile, model and effort choice every spawn,
// oracle, reviewer and primary-session request goes through: candidates are
// ranked by quota and drawn by the shared profile scheduler (accounts).
//
// Rust releases an in-flight quota reservation when its handle is dropped.
// Go has no destructor, so every function that holds a ReservationSlot on a
// path that does not hand it to its caller calls Release, and a caller that
// receives a SubagentSelection releases the slot on every path that does not
// commit it (`defer selection.Reservation.Release()`).

package server

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
)

const maxSubagentContextBytes = 256 * 1024

// reviewerDiscoveryTimeout is how long a reviewer's model discovery may take
// before the request is refused as unavailable (Rust: `from_secs(20)`).
const reviewerDiscoveryTimeout = 20 * time.Second

// spawnSubagent is `POST /api/v1/sessions/{session_id}/subagents`: it answers
// 201 with a SubagentView. Extractors: Path<String>,
// Json<SpawnSubagentRequest> (deny_unknown_fields).
func spawnSubagent(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	parentSessionID := r.PathValue("session_id")
	request, err := ExtractJSON[SpawnSubagentRequest](r, true)
	if err != nil {
		return nil, err
	}
	var requestKey string
	if request.RequestKey != nil {
		if err := validatePublicIDField("request_key", *request.RequestKey); err != nil {
			return nil, err
		}
		// Caller keys are per parent, but startup groups and commands are
		// global. Hash the pair to keep even the longest key relay-safe.
		digest := sha256.Sum256([]byte(parentSessionID + "\x00" + *request.RequestKey))
		requestKey = "http-" + core.LowerHex(digest[:])
	} else {
		requestKey, err = core.NewSessionID()
		if err != nil {
			return nil, ApiFailureFromError(ctx, err)
		}
	}
	backend, err := backend(state)
	if err != nil {
		return nil, err
	}
	var (
		parentHarnessKind string
		parentProfileID   string
		parentPolicy      core.SubagentPolicy
	)
	{
		snapshot := state.snapshotRx.Borrow()
		_, parent, err := sessionView(state, &snapshot, parentSessionID)
		if err != nil {
			return nil, ApiFailureFromError(ctx, err)
		}
		parentHarnessKind, parentProfileID, parentPolicy = parent.HarnessKind, parent.ProfileID, parent.Subagents
	}
	initialPrompt, err := buildSubagentPrompt(ctx, request.Instructions)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(request.TaskName) == "" {
		return nil, ApiFailureBadRequestf("task_name cannot be empty")
	}
	if request.RequestKey != nil {
		relation, err := backend.ReplaySubagent(ctx, parentSessionID, core.SubagentKindWorker, requestKey)
		if err != nil || relation != nil {
			return spawnSubagentResponse(ctx, state, relation, err)
		}
	}
	parentHarness, err := core.ParseHarnessKind(parentHarnessKind)
	if err != nil {
		return nil, ApiFailureConflict(err.Error())
	}
	if !parentHarness.SupportsDelegationTools() {
		return nil, ApiFailureConflictf("%s sessions cannot spawn Mjolnir sub-agents", parentHarness.DisplayName())
	}
	taskType := core.SubagentTaskTypeStraightforward
	if request.TaskType != nil && *request.TaskType != "" {
		taskType = *request.TaskType
	}
	selection, err := ResolveSubagentPolicySelection(ctx, CandidateHost{SessionID: parentSessionID, NoGithubCredentials: request.NoGithubCredentials}, backend, parentProfileID, &parentPolicy, taskType)
	if err != nil {
		return nil, err
	}
	// A reservation the child did not take is released.
	defer selection.Reservation.Release()

	model := selection.Model
	var workingDirectory string
	if request.WorkingDirectory != nil {
		workingDirectory = *request.WorkingDirectory
	}
	relation, err := backend.StartSubagent(ctx, sessiontypes.RegisterSubagentRequest{
		Placement:           selection.Reservation,
		SpawnWorktree:       nil,
		NoGithubCredentials: request.NoGithubCredentials,
		Kind:                core.SubagentKindWorker,
		Orchestrator:        taskType == core.SubagentTaskTypeOrchestrator,
		ReviewerLaunch:      nil,
		ParentSessionID:     parentSessionID,
		TaskName:            request.TaskName,
		ProfileID:           selection.ProfileID,
		Model:               &model,
		Effort:              selection.Effort,
		FastMode:            selection.FastMode,
		WorkingDirectory:    workingDirectory,
		InitialPrompt:       initialPrompt,
		RequestKey:          requestKey,
		// The daemon creates the report root when it registers the child.
		ReportRoot: nil,
		Category:   taskType.ID(),
	})
	return spawnSubagentResponse(ctx, state, &relation, err)
}

func spawnSubagentResponse(ctx context.Context, state *serverState, relation *core.SubagentRecord, err error) (*Response, error) {
	if err != nil {
		return nil, ApiFailureConflictf("sub-agent creation failed: %v", err)
	}
	session, err := awaitSessionRecord(ctx, state, relation.ChildSessionID)
	if err != nil {
		return nil, err
	}
	return JSONResponse(http.StatusCreated, SubagentView{
		ParentSessionID: relation.ParentSessionID,
		TaskName:        relation.TaskName,
		Session:         session,
	}), nil
}

// ReservationSlot is a shared handle for an in-flight quota placement
// reservation. Copies share the slot; the reservation is committed or
// released at most once (releasing is the reservation's own Drop in Rust and
// Release here). All slots compare equal (Rust's `PartialEq`). The zero value
// holds no reservation (Rust's `ReservationSlot::default()`).
type ReservationSlot struct {
	cell *reservationSlotCell
}

type reservationSlotCell struct {
	mu          sync.Mutex
	reservation *accounts.PlacementReservation
}

var _ core.ReviewReservationCommit = ReservationSlot{}

// NewReservationSlot is `ReservationSlot::new`.
func NewReservationSlot(reservation *accounts.PlacementReservation) ReservationSlot {
	return ReservationSlot{cell: &reservationSlotCell{reservation: reservation}}
}

// take empties the slot and returns what it held.
func (s ReservationSlot) take() *accounts.PlacementReservation {
	if s.cell == nil {
		return nil
	}
	s.cell.mu.Lock()
	defer s.cell.mu.Unlock()
	reservation := s.cell.reservation
	s.cell.reservation = nil
	return reservation
}

// CommitSession (Rust `commit`) ties the reservation to the session that used it
// (nil session id releases it), then empties the slot.
//
// Rust's `commit(None)` commits an unkeyed placement, but no Rust caller
// passes None: a failed start there simply drops the slot. A nil session id
// releases here, which is what the callers that pass nil mean.
func (s ReservationSlot) CommitSession(sessionID *string) {
	reservation := s.take()
	if reservation == nil {
		return
	}
	if sessionID == nil {
		reservation.Release()
		return
	}
	reservation.Commit(sessionID)
}

// Release drops the reservation without committing it, as dropping the last
// copy of a Rust slot does. It is a no-op once the slot is committed or
// released, so `defer slot.Release()` is safe on a path that may commit.
func (s ReservationSlot) Release() {
	if reservation := s.take(); reservation != nil {
		reservation.Release()
	}
}

// Commit is `ReviewReservationCommit::commit`, so a ReservationSlot is a
// core.ReviewReservationCommit.
func (s ReservationSlot) Commit(childSessionID string) {
	s.CommitSession(&childSessionID)
}

// SubagentSelection is the profile, model and effort a spawn runs its child
// with.
type SubagentSelection struct {
	// DelegationFallback is set only when no eligible primary can provide the requested tools.
	DelegationFallback bool
	SelectedHarness    core.HarnessKind
	ProfileID          string
	Model              string
	Effort             *string
	FastMode           bool
	Reservation        ReservationSlot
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

// AsScheduledCandidate is Rust's `AsRef<ScheduledCandidate>`.
func (c *modelCandidate) AsScheduledCandidate() *accounts.ScheduledCandidate { return &c.scheduled }

// AsSubagentCandidate is Rust's `AsRef<SubagentCandidate>`.
func (c *modelCandidate) AsSubagentCandidate() *accounts.SubagentCandidate { return &c.candidate }

// choiceCandidate is a candidate for one configured choice.
type choiceCandidate struct {
	candidate    accounts.SubagentCandidate
	model        core.ModelCatalogModelOffer
	choiceEffort *string
	scheduled    accounts.ScheduledCandidate
}

// AsScheduledCandidate is Rust's `AsRef<ScheduledCandidate>`.
func (c *choiceCandidate) AsScheduledCandidate() *accounts.ScheduledCandidate { return &c.scheduled }

// AsSubagentCandidate is Rust's `AsRef<SubagentCandidate>`.
func (c *choiceCandidate) AsSubagentCandidate() *accounts.SubagentCandidate { return &c.candidate }

func scheduledCandidate(candidate *accounts.SubagentCandidate, model string, effort *string) accounts.ScheduledCandidate {
	return accounts.ScheduledCandidate{
		ProfileID:         candidate.ProfileID,
		Harness:           candidate.Harness,
		Model:             model,
		Effort:            cloneOptionalString(effort),
		Quota:             candidate.Quota,
		MayConsumeCredits: candidate.MayConsumeCredits,
		CacheIdentity:     cloneOptionalString(candidate.CacheIdentity),
	}
}

func cloneOptionalString(value *string) *string {
	if value == nil {
		return nil
	}
	copied := *value
	return &copied
}

// drawAndReserve draws candidates in place through the backend's shared
// telemetry store and wraps the reservation of the first one in a slot (empty
// when none survived).
func drawAndReserve[T accounts.ScheduledCandidateRef](ctx context.Context, store *accounts.QuotaTelemetryStore, candidates *[]T, placement accounts.Placement, category, anchor *string, powerRanking *accounts.PowerRankingSnapshot, reviewerChoice *core.SubagentChoice) (ReservationSlot, error) {
	var reservation *accounts.PlacementReservation
	var err error
	if reviewerChoice != nil {
		reservation, err = accounts.DrawAndReserveForReviewer(store, candidates, placement, category, anchor, powerRanking, nowEpochSeconds(), reviewerChoice)
	} else {
		reservation, err = accounts.DrawAndReserve(store, candidates, placement, category, anchor, powerRanking, nowEpochSeconds())
	}
	if err != nil {
		return ReservationSlot{}, ApiFailureFromError(ctx, err)
	}
	return NewReservationSlot(reservation), nil
}

// ResolveSubagentPolicySelection resolves the session override or global task
// choices, drawing a profile by quota.
func ResolveSubagentPolicySelection(ctx context.Context, host CandidateHost, backend SubagentBackend, parentProfile string, policy *core.SubagentPolicy, taskType core.SubagentTaskType) (SubagentSelection, error) {
	if taskType == core.SubagentTaskTypeOracle {
		return SubagentSelection{}, ApiFailureBadRequestf("task_type `oracle` is reserved for the read-only oracle and cannot be spawned as a sub-agent")
	}
	if !policy.AllowsSpawn(taskType == core.SubagentTaskTypeOrchestrator) {
		return SubagentSelection{}, ApiFailureConflictf("this session does not allow Mjolnir sub-agents")
	}
	config, err := backend.SubagentConfig(ctx)
	if err != nil {
		return SubagentSelection{}, ApiFailureFromError(ctx, err)
	}
	choices := config.EffectiveChoices(*policy, taskType)
	if len(choices) == 0 {
		// A parent launched while subtle was configured can still ask for it.
		if taskType == core.SubagentTaskTypeSubtle &&
			len(config.EffectiveChoices(*policy, core.SubagentTaskTypeStraightforward)) > 0 {
			return SubagentSelection{}, ApiFailureConflict("The user configured only the straightforward task type; spawn this child with task_type `straightforward`") //l10n:ignore tells the coding agent how to repeat its spawn call
		}
		return SubagentSelection{}, ApiFailureConflict(fmt.Sprintf(
			"Configure [subagents.%s] or pass --subagent-%s <MODEL> before spawning this Mjolnir sub-agent", //l10n:ignore tells the coding agent how to repeat its spawn call
			taskType.ID(), taskType.ID()))
	}
	category := taskType.ID()
	selected, err := resolveChoicesSelection(ctx, backend, choices,
		modelProfileCandidateSource{host: host, kind: candidateSourceSubagents, parentProfile: parentProfile}, &category)
	if err != nil {
		// A failure that is not the caller's, such as a handoff, answers as
		// it is. A refusal says which configuration it came from, keeping
		// its words, so the request's language words it, and its code,
		// which still names the reason.
		failure := ApiFailureFromError(ctx, err)
		if failure.Status >= http.StatusInternalServerError {
			return SubagentSelection{}, failure
		}
		var origin any = fmt.Sprintf("[subagents.%s]", taskType.ID())
		if policy.OverrideChoice(taskType) != nil {
			origin = l10n.Msg("session --subagent-%s override", taskType.ID())
		}
		return SubagentSelection{}, ApiFailureConflictf("%s: %s", origin, failure.words()).WithCode(failure.Code)
	}
	return selected, nil
}

// ResolveOracleSelection is the profile and effort for the oracle's model
// choices. Like a spawn, it ranks the enabled profiles that offer any
// configured model by quota.
func ResolveOracleSelection(ctx context.Context, host CandidateHost, backend SubagentBackend, parentProfile string, choices []core.SubagentChoice) (SubagentSelection, error) {
	category := "oracle"
	return resolveChoicesSelection(ctx, backend, choices,
		modelProfileCandidateSource{host: host, kind: candidateSourceSubagents, parentProfile: parentProfile}, &category)
}

// ResolvePrimarySessionSelection load-balances a bare `mj new` session across
// configured `[[subagents.primary]]` choices.
func ResolvePrimarySessionSelection(ctx context.Context, host CandidateHost, backend SubagentBackend, rankingAnchor *string, choices []core.SubagentChoice, policy *core.SubagentPolicy) (SubagentSelection, error) {
	category := "primary"
	source := modelProfileCandidateSource{host: host, kind: candidateSourceSession, rankingAnchor: rankingAnchor, preferDelegation: policy.UsesMjolnir()}
	selected, err := resolveChoicesSelection(ctx, backend, choices, source, &category)
	if err == nil {
		selected.DelegationFallback = source.preferDelegation && !selected.SelectedHarness.SupportsDelegationTools()
	}
	return selected, err
}

// ResolveProviderSessionSelection load-balances across enabled profiles
// belonging to provider using the shared quota-weighted profile scheduler.
// host.TargetTemplateID, when not empty, names the destination runtime: the
// candidate source leaves out a profile whose harness cannot launch there, or
// whose login that runtime cannot read.
func ResolveProviderSessionSelection(ctx context.Context, backend SubagentBackend, config *core.Config, provider core.QuotaProvider, subagents *core.SubagentPolicy, host CandidateHost) (ProviderSessionSelection, error) {
	return ResolvePinnedProviderSessionSelection(ctx, backend, config, provider, subagents, host, "")
}

func ResolvePinnedProviderSessionSelection(ctx context.Context, backend SubagentBackend, config *core.Config, provider core.QuotaProvider, subagents *core.SubagentPolicy, host CandidateHost, pinned string) (ProviderSessionSelection, error) {
	type enabledProfile struct {
		id      string
		profile core.HarnessProfile
	}
	var profiles []enabledProfile
	for id, profile := range config.EnabledProfiles() {
		if pinned != "" && id != pinned {
			continue
		}
		profiles = append(profiles, enabledProfile{id: id, profile: profile})
	}
	// The provider reads the harness's own configuration: not on the request
	// goroutine's own time.
	matching, err := core.SpawnBlockingIn(ctx, func() map[string]struct{} {
		ids := map[string]struct{}{}
		for _, entry := range profiles {
			if entry.profile.QuotaProvider() == provider {
				ids[entry.id] = struct{}{}
			}
		}
		return ids
	}).Join(ctx)
	if err != nil {
		return ProviderSessionSelection{}, ApiFailureFromError(ctx, fmt.Errorf("resolve provider profiles: %w", err))
	}
	if len(matching) == 0 {
		return ProviderSessionSelection{}, ApiFailureBadRequestf(
			"no enabled profile belongs to provider %s", provider.DisplayName())
	}
	candidates, err := loadSessionProfileCandidates(ctx, host, backend, SessionProfileFilter{ProfileIDs: matching})
	if err != nil {
		return ProviderSessionSelection{}, err
	}
	selected, err := drawSessionProfilePool(ctx, backend, candidates, matching, provider.DisplayName(), subagents)
	if refusal, ok := err.(poolRefusal); ok {
		return ProviderSessionSelection{}, refusal.failure
	}
	return selected, err
}

// NoAvailableProfilesError is a candidate source's answer that every profile
// it considered is unavailable (a refused or missing login, a failed
// discovery). That is an answer about the pool, not a failure to decide, so
// a session placement reads it as a pool with no offered profile.
type NoAvailableProfilesError struct {
	// Unavailable is each profile and why it is unavailable.
	Unavailable []accounts.UnavailableProfile
	Message     l10n.Message
}

func (e *NoAvailableProfilesError) Error() string       { return e.Message.English() }
func (e *NoAvailableProfilesError) Words() l10n.Message { return e.Message }

// enabledPoolName is drawSessionProfilePool's name for every enabled profile.
const enabledPoolName = "enabled"

type poolRefusal struct{ failure *ApiFailure }

func (r poolRefusal) Error() string { return r.failure.Message }

func loadSessionProfileCandidates(ctx context.Context, host CandidateHost, backend SubagentBackend, filter SessionProfileFilter) (accounts.SubagentCandidates, error) {
	candidates, shared, err := discoverSessionProfilePool(ctx, host, backend, filter)
	if shared != nil {
		return accounts.SubagentCandidates{}, ApiFailureFromError(ctx, *shared)
	}
	return candidates, err
}

// A launch refusal shared by one subset of a copied session's profiles
// only applies to the whole draw if the other subset shares it too.
func discoverSessionProfilePool(ctx context.Context, host CandidateHost, backend SubagentBackend, filter SessionProfileFilter) (accounts.SubagentCandidates, *core.Refusal, error) {
	candidates, err := backend.SessionProfileCandidates(ctx, host, filter)
	if err == nil {
		return candidates, nil, nil
	}
	var refusal core.Refusal
	if errors.As(err, &refusal) && len(candidates.Unavailable) > 0 {
		return candidates, &refusal, nil
	}
	var none *NoAvailableProfilesError
	if errors.As(err, &none) {
		return accounts.SubagentCandidates{Unavailable: none.Unavailable}, nil, nil
	}
	return accounts.SubagentCandidates{}, nil, ApiFailureFromError(ctx, err)
}

// drawSessionProfilePool distinguishes an exhausted pool from backend failures.
// poolName names the pool's profiles in refusals: a provider's display name,
// or "enabled" for every enabled profile.
func drawSessionProfilePool(ctx context.Context, backend SubagentBackend, candidates accounts.SubagentCandidates, matching map[string]struct{}, poolName string, subagents *core.SubagentPolicy) (ProviderSessionSelection, error) {
	offered, unavailable := candidates.Offered, candidates.Unavailable
	now := nowEpochSeconds()
	matchedAny := false
	var excluded []l10n.Message
	type eligibleProfile struct {
		candidate accounts.SubagentCandidate
		model     string
		scheduled accounts.ScheduledCandidate
	}
	var eligible []eligibleProfile
	for index := range offered {
		candidate := &offered[index]
		if _, ok := matching[candidate.ProfileID]; !ok {
			continue
		}
		matchedAny = true
		if subagents != nil && subagents.UsesMjolnir() && !candidate.Harness.SupportsDelegationTools() {
			excluded = append(excluded, l10n.Msg(
				"profile %s (%s) does not support Mjolnir sub-agent delegation",
				candidate.ProfileID, candidate.Harness.DisplayName()))
			continue
		}
		currentModel := ""
		switch {
		case candidate.Choices.Model != nil:
			currentModel = *candidate.Choices.Model
		case len(candidate.Choices.Models) > 0:
			currentModel = candidate.Choices.Models[0].Value
		}
		identity := currentModel
		if strings.TrimSpace(currentModel) != "" {
			identity = core.ModelID(candidate.Choices.Models, currentModel)
		}
		if reason, ineligible := accounts.Ineligibility(candidate, identity, now); ineligible {
			excluded = append(excluded, reason.Describe(candidate.ProfileID, identity))
			continue
		}
		eligible = append(eligible, eligibleProfile{
			candidate: *candidate,
			model:     currentModel,
			scheduled: scheduledCandidate(candidate, identity, nil),
		})
	}
	if !matchedAny {
		var reasons l10n.Message
		for _, entry := range unavailable {
			if _, ok := matching[entry.ProfileID]; ok {
				reasons = appendReason(reasons, l10n.Msg("%s: %s", entry.ProfileID, entry.Reason))
			}
		}
		none := l10n.Msg("no profile in provider %s is currently available", poolName)
		if poolName == enabledPoolName {
			none = l10n.Msg("no enabled profile is currently available")
		}
		if !reasons.IsZero() {
			none = l10n.Msg("%s (%s)", none, reasons)
		}
		return ProviderSessionSelection{}, poolRefusal{NewApiFailureMsg(http.StatusConflict, none)}
	}
	if len(eligible) == 0 {
		words := l10n.Msg("every %s profile is ineligible: %s", poolName, joinReasons(excluded))
		if poolName == enabledPoolName {
			words = l10n.Msg("every enabled profile is ineligible: %s", joinReasons(excluded))
		}
		return ProviderSessionSelection{}, poolRefusal{NewApiFailureMsg(http.StatusConflict, words)}
	}
	var unhealthy []l10n.Message
	eligible = slices.DeleteFunc(eligible, func(entry eligibleProfile) bool {
		if note, marked := unhealthyNote(&entry.candidate, entry.model); marked {
			unhealthy = append(unhealthy, note)
			return true
		}
		return false
	})
	if len(eligible) == 0 {
		words := l10n.Msg("every eligible %s profile is marked unhealthy: %s", poolName, joinReasons(unhealthy))
		if poolName == enabledPoolName {
			words = l10n.Msg("every eligible enabled profile is marked unhealthy: %s", joinReasons(unhealthy))
		}
		return ProviderSessionSelection{}, poolRefusal{NewApiFailureMsg(http.StatusConflict, words)}
	}
	// When Native delegation is requested on a mixed-harness provider, prefer
	// profiles with native sub-agents; if none in the provider have them (e.g.
	// an Antigravity-only or DSH-only provider), keep them so the launch can
	// fall back to None rather than failing.
	if subagents != nil && subagents.IsNative() &&
		slices.ContainsFunc(eligible, func(entry eligibleProfile) bool { return entry.candidate.Harness.HasNativeSubagents() }) {
		eligible = slices.DeleteFunc(eligible, func(entry eligibleProfile) bool { return !entry.candidate.Harness.HasNativeSubagents() })
	}
	powerRanking, err := backend.PowerRanking(ctx)
	if err != nil {
		return ProviderSessionSelection{}, ApiFailureFromError(ctx, err)
	}
	telemetryStore := backend.QuotaTelemetryStore()
	drawPool := make([]*accounts.ScheduledCandidate, len(eligible))
	for index := range eligible {
		drawPool[index] = &eligible[index].scheduled
	}
	reservation, err := drawAndReserve(ctx, telemetryStore, &drawPool, accounts.PlacementTopLevel, nil, nil, &powerRanking, nil)
	if err != nil {
		return ProviderSessionSelection{}, err
	}
	if len(drawPool) == 0 {
		reservation.Release()
		words := l10n.Msg("no eligible %s profile has available quota", poolName)
		if poolName == enabledPoolName {
			words = l10n.Msg("no eligible enabled profile has available quota")
		}
		return ProviderSessionSelection{}, poolRefusal{NewApiFailureMsg(http.StatusConflict, words)}
	}
	return ProviderSessionSelection{ProfileID: drawPool[0].ProfileID, Reservation: reservation}, nil
}

// ResolveCopiedSessionPlacement resolves the source's current provider at admission.
//
// host.TargetTemplateID is the destination runtime; the candidate source
// leaves out profiles that cannot launch there.
func ResolveCopiedSessionPlacement(ctx context.Context, backend SubagentBackend, config *core.Config, sourceProfile string, subagents *core.SubagentPolicy, host CandidateHost) (ProviderSessionSelection, *l10n.Message, error) {
	type pools struct {
		provider      core.QuotaProvider
		configured    bool
		matching, all map[string]struct{}
	}
	resolved, err := core.SpawnBlockingIn(ctx, func() pools {
		p := pools{matching: map[string]struct{}{}, all: map[string]struct{}{}}
		if source, ok := config.Profiles[sourceProfile]; ok {
			p.configured = true
			p.provider = source.QuotaProvider()
		}
		for id, profile := range config.EnabledProfiles() {
			p.all[id] = struct{}{}
			if p.configured && profile.QuotaProvider() == p.provider {
				p.matching[id] = struct{}{}
			}
		}
		return p
	}).Join(ctx)
	if err != nil {
		return ProviderSessionSelection{}, nil, ApiFailureFromError(ctx, fmt.Errorf("resolve copied session profiles: %w", err))
	}
	// A pool refuses the copied delegation only when no profile in it can
	// start at all: Mjolnir narrows the draw to delegating harnesses and
	// Native prefers native sub-agents, so each refusal widens the draw a
	// step (Mjolnir, then Native, then no preference). Creation then
	// downgrades the policy to what the drawn profile supports, with a
	// notice.
	attempts := []*core.SubagentPolicy{subagents}
	if subagents != nil && subagents.UsesMjolnir() {
		attempts = append(attempts, &core.SubagentPolicy{Mode: core.SubagentPolicyNative})
	}
	if subagents != nil && (subagents.UsesMjolnir() || subagents.IsNative()) {
		attempts = append(attempts, nil)
	}
	var candidates accounts.SubagentCandidates
	draw := func(pool map[string]struct{}, name string) (ProviderSessionSelection, error) {
		var selected ProviderSessionSelection
		var err error
		for _, policy := range attempts {
			selected, err = drawSessionProfilePool(ctx, backend, candidates, pool, name, policy)
			if _, refused := err.(poolRefusal); !refused {
				break
			}
		}
		return selected, err
	}
	// A provider whose configuration cannot be read (or is still resolving)
	// names no pool: every unreadable profile would share its placeholder.
	resolvable := false
	if resolved.configured {
		_, resolvable = resolved.provider.LaunchPreferenceKey()
	}
	first := resolved.all
	if resolvable && len(resolved.matching) > 0 {
		first = resolved.matching
	}
	candidates, shared, err := discoverSessionProfilePool(ctx, host, backend, SessionProfileFilter{ProfileIDs: first})
	if err != nil {
		return ProviderSessionSelection{}, nil, err
	}
	if shared != nil && len(first) == len(resolved.all) {
		return ProviderSessionSelection{}, nil, ApiFailureFromError(ctx, *shared)
	}
	// reason is the refusal for each reader's language to word.
	var reason l10n.Message
	if resolvable {
		selected, err := draw(resolved.matching, resolved.provider.DisplayName())
		if err == nil {
			return selected, nil, nil
		}
		refusal, ok := err.(poolRefusal)
		if !ok {
			return ProviderSessionSelection{}, nil, err
		}
		reason = refusal.failure.words()
	}
	if len(first) < len(resolved.all) {
		if err := ctx.Err(); err != nil {
			return ProviderSessionSelection{}, nil, ApiFailureFromError(ctx, err)
		}
		remaining := maps.Clone(resolved.all)
		for id := range first {
			delete(remaining, id)
		}
		rest, other, err := discoverSessionProfilePool(ctx, host, backend, SessionProfileFilter{ProfileIDs: remaining})
		if err != nil {
			return ProviderSessionSelection{}, nil, err
		}
		if shared != nil && other != nil && shared.Equal(*other) {
			return ProviderSessionSelection{}, nil, ApiFailureFromError(ctx, *shared)
		}
		candidates.Offered = append(candidates.Offered, rest.Offered...)
		candidates.Unavailable = append(candidates.Unavailable, rest.Unavailable...)
	}
	selected, err := draw(resolved.all, enabledPoolName)
	if err != nil {
		if refusal, ok := err.(poolRefusal); ok {
			return ProviderSessionSelection{}, nil, ApiFailureConflictf("No profile can start the session now (%s). Enable a profile, log in, or wait for quota.", refusal.failure.words())
		}
		return ProviderSessionSelection{}, nil, err
	}
	var notice l10n.Message
	switch {
	case !resolved.configured:
		notice = l10n.Msg("Profile %s is no longer configured, so this session uses profile %s.", sourceProfile, selected.ProfileID)
	case !resolvable:
		notice = l10n.Msg("The provider of profile %s could not be determined (%s), so this session uses profile %s.", sourceProfile, resolved.provider.DisplayName(), selected.ProfileID)
	default:
		notice = l10n.Msg("Profile %s's provider %s cannot start a session now (%s), so this session uses profile %s.", sourceProfile, resolved.provider.DisplayName(), reason, selected.ProfileID)
	}
	return selected, &notice, nil
}

type choiceKey struct {
	profileID, value, effort string
	hasEffort                bool
}

func categoryRequiresDelegationTools(category *string) bool {
	return category != nil && (*category == "orchestrator" || *category == "supervisor")
}
func delegationCapableHarnesses() []core.HarnessKind {
	var result []core.HarnessKind
	for _, h := range core.HarnessKindAll {
		if h.SupportsDelegationTools() {
			result = append(result, h)
		}
	}
	return result
}

// selectionHarnesses narrows discovery when every choice pins a harness, or
// to delegation-capable harnesses for orchestrator/supervisor spawns.
func selectionHarnesses(choices []core.SubagentChoice, category *string) ([]core.HarnessKind, bool) {
	var harnesses []core.HarnessKind
	for _, choice := range choices {
		if choice.Harness == nil {
			if categoryRequiresDelegationTools(category) {
				delegating := delegationCapableHarnesses()
				return delegating, len(delegating) > 0
			}
			return nil, true
		}
		h := *choice.Harness
		if categoryRequiresDelegationTools(category) && !h.SupportsDelegationTools() {
			continue
		}
		if !slices.Contains(harnesses, h) {
			harnesses = append(harnesses, h)
		}
	}
	return harnesses, len(harnesses) > 0
}

func resolveChoicesSelection(ctx context.Context, backend SubagentBackend, choices []core.SubagentChoice, source modelProfileCandidateSource, category *string) (SubagentSelection, error) {
	for _, choice := range choices {
		if choice.Effort != nil && *choice.Effort == "adaptive" {
			return SubagentSelection{}, ApiFailureBadRequestf("adaptive sub-agent effort is not supported")
		}
	}
	// A primary with one model can still have two pools of profiles.
	if len(choices) == 1 && !source.preferDelegation {
		single := choices[0]
		requirement := effortRequirement{kind: effortRequirementDefault}
		if single.Effort != nil {
			requirement = effortRequirement{kind: effortRequirementExact, exact: *single.Effort}
		}
		return resolveModelProfileSelectionMatching(ctx, backend, nil, single.Model, requirement, nil, source, category, &single)
	}
	if len(choices) == 0 {
		return SubagentSelection{}, ApiFailureBadRequestf("no model choices configured")
	}
	harnesses, possible := selectionHarnesses(choices, category)
	var (
		candidates accounts.SubagentCandidates
		err        error
	)
	if possible {
		switch source.kind {
		case candidateSourceSession:
			candidates, err = loadSessionProfileCandidates(ctx, source.host, backend, SessionProfileFilter{Harnesses: harnesses})
		case candidateSourceReviewers:
			candidates, err = backend.ReviewerCandidates(ctx, source.host, harnesses)
		case candidateSourceReviewersReady:
			candidates, err = backend.ReviewerReadyCandidates(ctx, source.host, choices[0].Model, choices[0].Harness)
		case candidateSourceSubagents:
			candidates, err = backend.SubagentCandidates(ctx, source.host, harnesses)
		}
		if err != nil {
			return SubagentSelection{}, ApiFailureFromError(ctx, err)
		}
	}
	offered, unavailable := candidates.Offered, candidates.Unavailable
	now := nowEpochSeconds()
	matchedAny := false
	var excluded []l10n.Message
	seenPairs := map[choiceKey]struct{}{}
	var eligible []*choiceCandidate
	for _, choice := range choices {
		filtered := filterSelectionCandidates(offered, choice.Harness, category)
		var allModels []core.SessionConfigChoice
		for _, candidate := range filtered {
			allModels = append(allModels, candidate.Choices.Models...)
		}
		identity := core.ModelID(allModels, choice.Model)
		for index := range filtered {
			candidate := &filtered[index]
			offer, ok := core.Offer(candidate.Choices.Models, identity, choice.Model)
			if !ok {
				continue
			}
			matchedAny = true
			if reason, ineligible := accounts.Ineligibility(candidate, identity, now); ineligible {
				excluded = append(excluded, reason.Describe(candidate.ProfileID, identity))
				continue
			}
			key := choiceKey{profileID: candidate.ProfileID, value: offer.Value}
			if choice.Effort != nil {
				key.effort, key.hasEffort = *choice.Effort, true
			}
			if _, seen := seenPairs[key]; seen {
				continue
			}
			seenPairs[key] = struct{}{}
			eligible = append(eligible, &choiceCandidate{
				candidate:    *candidate,
				model:        offer,
				choiceEffort: cloneOptionalString(choice.Effort),
				scheduled:    scheduledCandidate(candidate, identity, choice.Effort),
			})
		}
	}
	modelNames := func() string {
		names := make([]string, len(choices))
		for index, choice := range choices {
			names[index] = core.FormatHarnessModelLabel(choice.Model, choice.Harness)
		}
		return strings.Join(names, ", ")
	}
	if !matchedAny {
		return SubagentSelection{}, noProfileOffers(modelNames(), offered, unavailable, source).failure()
	}
	if len(eligible) == 0 {
		words := l10n.Msg("every enabled profile that can run configured models (%s) is ineligible: %s.", modelNames(), joinReasons(excluded))
		if source.configured() {
			words = l10n.Msg("every configured profile that can run configured models (%s) is ineligible: %s.", modelNames(), joinReasons(excluded))
		}
		return SubagentSelection{}, NewApiFailureMsg(http.StatusConflict, words)
	}
	var unhealthy []l10n.Message
	eligible = slices.DeleteFunc(eligible, func(entry *choiceCandidate) bool {
		if note, marked := unhealthyNote(&entry.candidate, entry.model.Value); marked {
			unhealthy = append(unhealthy, note)
			return true
		}
		return false
	})
	if len(eligible) == 0 {
		return SubagentSelection{}, ApiFailureConflictf(
			"every eligible profile is marked unhealthy: %s", joinReasons(unhealthy))
	}
	powerRanking, err := backend.PowerRanking(ctx)
	if err != nil {
		return SubagentSelection{}, ApiFailureFromError(ctx, err)
	}
	anchor, placement := source.anchorAndPlacement(category)
	telemetryStore := backend.QuotaTelemetryStore()
	// Keep the normal scheduler within each pool. An effort check can still
	// reject a drawn profile, so keep the other pool until a draw succeeds.
	var fallback []*choiceCandidate
	if source.preferDelegation {
		eligible = slices.DeleteFunc(eligible, func(entry *choiceCandidate) bool {
			if entry.candidate.Harness.SupportsDelegationTools() {
				return false
			}
			fallback = append(fallback, entry)
			return true
		})
	}
	var selectionErrors []l10n.Message
	for len(eligible) > 0 || len(fallback) > 0 {
		if len(eligible) == 0 {
			eligible, fallback = fallback, nil
		}
		drawPool := slices.Clone(eligible)
		reservation, err := drawAndReserve(ctx, telemetryStore, &drawPool, placement, category, anchor, &powerRanking, nil)
		if err != nil {
			return SubagentSelection{}, err
		}
		if len(drawPool) == 0 {
			reservation.Release()
			eligible = nil
			continue
		}
		entry := drawPool[0]
		eligible = slices.DeleteFunc(eligible, func(item *choiceCandidate) bool {
			return item.candidate.ProfileID == entry.candidate.ProfileID &&
				item.model.Value == entry.model.Value &&
				equalOptionalString(item.choiceEffort, entry.choiceEffort)
		})
		efforts, err := modelEfforts(ctx, backend, &entry.candidate, entry.model.Value)
		if err != nil {
			reservation.Release()
			if profilecatalog.IsStaleConfiguration(err) {
				return SubagentSelection{}, ApiFailureFromError(ctx, err)
			}
			selectionErrors = append(selectionErrors, effortDiscoveryFailure(entry.candidate.ProfileID, err))
			continue
		}
		var effort *string
		if entry.choiceEffort != nil {
			requested := *entry.choiceEffort
			if !slices.ContainsFunc(efforts, func(choice core.SessionConfigChoice) bool { return choice.Value == requested }) {
				reservation.Release()
				selectionErrors = append(selectionErrors, offeredEfforts(entry.candidate.ProfileID, efforts))
				continue
			}
			effort = &requested
		}
		selected := selection(entry.candidate.Harness, entry.candidate.ProfileID, entry.model.Value, effort)
		selected.Reservation = reservation
		return selected, nil
	}
	if len(unhealthy) > 0 && len(selectionErrors) == 0 {
		return SubagentSelection{}, ApiFailureConflictf(
			"every eligible profile is marked unhealthy: %s", joinReasons(unhealthy))
	}
	return SubagentSelection{}, ApiFailureBadRequestf(
		"no eligible profile supports the configured model/effort pairs (%s)", joinReasons(selectionErrors))
}

func equalOptionalString(left, right *string) bool {
	if left == nil || right == nil {
		return left == right
	}
	return *left == *right
}

// resolveSessionModelProfileSelection chooses a profile for a user-created
// session from all enabled, usable profiles and validates its effort.
func resolveSessionModelProfileSelection(ctx context.Context, host CandidateHost, backend SubagentBackend, rankingAnchor *string, model string, effort *string, harness *core.HarnessKind) (SubagentSelection, error) {
	if effort != nil && *effort == "adaptive" {
		return SubagentSelection{}, ApiFailureBadRequestf("adaptive effort is no longer supported")
	}
	requirement := effortRequirement{kind: effortRequirementAny}
	if effort != nil {
		requirement = effortRequirement{kind: effortRequirementExact, exact: *effort}
	}
	category := "primary"
	return resolveModelProfileSelectionMatching(ctx, backend, nil, model, requirement, nil,
		modelProfileCandidateSource{host: host, kind: candidateSourceSession, rankingAnchor: rankingAnchor}, &category, &core.SubagentChoice{Model: model, Harness: harness})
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
	host             CandidateHost
	preferDelegation bool
	kind             candidateSourceKind
	rankingAnchor    *string
	parentProfile    string
}

// configured is whether the candidates are the profiles the user configured
// for a session, not every enabled profile.
func (s modelProfileCandidateSource) configured() bool { return s.kind == candidateSourceSession }

func joinReasons(reasons []l10n.Message) l10n.Message {
	var list l10n.Message
	for _, item := range reasons {
		list = appendReason(list, item)
	}
	return list
}

func appendReason(list, item l10n.Message) l10n.Message {
	if list.IsZero() {
		return item
	}
	return l10n.Msg("%s; %s", list, item)
}

// anchorAndPlacement is the ranking anchor and the placement a draw from this
// source is made for.
func (s modelProfileCandidateSource) anchorAndPlacement(category *string) (*string, accounts.Placement) {
	switch s.kind {
	case candidateSourceSubagents:
		anchor := s.parentProfile
		placement := accounts.PlacementChild
		if categoryRequiresDelegationTools(category) {
			placement = accounts.PlacementOrchestrator
		}
		return &anchor, placement
	case candidateSourceSession:
		return s.rankingAnchor, accounts.PlacementTopLevel
	case candidateSourceReviewers, candidateSourceReviewersReady:
		return nil, accounts.PlacementChild
	default:
		panic(fmt.Sprintf("unclassified candidate source %d", s.kind))
	}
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
func ResolveReviewerModelProfileSelection(ctx context.Context, host CandidateHost, backend SubagentBackend, model string, effort *string, category string) (SubagentSelection, error) {
	return ResolveReviewerChoiceProfileSelection(ctx, host, backend, core.SubagentChoice{Model: model, Effort: effort}, category)
}

// ResolveReviewerChoiceProfileSelection preserves the requested leg for quota
// reserve membership in addition to resolving its model and effort.
func ResolveReviewerChoiceProfileSelection(ctx context.Context, host CandidateHost, backend SubagentBackend, choice core.SubagentChoice, category string) (SubagentSelection, error) {
	requirement := effortRequirement{kind: effortRequirementDefault}
	if choice.Effort != nil {
		requirement = effortRequirement{kind: effortRequirementExact, exact: *choice.Effort}
	}
	timed, cancel := context.WithTimeout(ctx, reviewerDiscoveryTimeout)
	defer cancel()
	selected, err := resolveReviewerSelectionWithin(timed, host, backend, choice, requirement, category)
	if err == nil {
		return selected, nil
	}
	// The deadline is the timeout's own: the discovery it bounds failed
	// because it ran out, whatever the backend reported.
	if timed.Err() != nil && ctx.Err() == nil {
		return SubagentSelection{}, ApiFailureUnavailablef(
			"reviewer model discovery timed out for model %s", core.RustDebugString(choice.Model))
	}
	return SubagentSelection{}, err
}

func resolveReviewerSelectionWithin(ctx context.Context, host CandidateHost, backend SubagentBackend, choice core.SubagentChoice, requirement effortRequirement, category string) (SubagentSelection, error) {
	model := choice.Model
	ready := modelProfileCandidateSource{host: host, kind: candidateSourceReviewersReady}
	if selected, err := resolveModelProfileSelectionMatching(ctx, backend, nil, model, requirement, nil, ready, &category, &choice); err == nil {
		return selected, nil
	}
	// A profile that offers the model but cannot serve this slot does not
	// end the search: later-discovered profiles may.
	var tried []string
	var lastError *candidateRefusal
	// Profiles whose capability check failed, kept across iterations so a
	// later refusal for one profile never hides the others.
	var unavailableProfiles []accounts.UnavailableProfile
	for {
		candidates, err := backend.ReviewerCandidatesForModel(ctx, host, model, slices.Clone(tried), &choice)
		if err != nil {
			failure := lastError
			if failure == nil {
				failure = candidateRefusalFromFailure(ApiFailureFromError(ctx, err))
			}
			return SubagentSelection{}, failure.withUnchecked(unavailableProfiles).failure()
		}
		before := len(tried)
		consider := func(id string) {
			if !slices.Contains(tried, id) {
				tried = append(tried, id)
			}
		}
		for index := range candidates.Offered {
			consider(candidates.Offered[index].ProfileID)
		}
		for _, entry := range candidates.Unavailable {
			consider(entry.ProfileID)
		}
		unavailableProfiles = append(unavailableProfiles, candidates.Unavailable...)
		if len(tried) == before {
			failure := lastError
			if failure == nil {
				failure = candidateRefusalFromFailure(ApiFailureUnavailablef("no reviewer profile offers model %s", core.RustDebugString(model)))
			}
			return SubagentSelection{}, failure.withUnchecked(unavailableProfiles).failure()
		}
		// Profiles that could only be reported as unavailable add no
		// selection result; keep the earlier refusal, which has the reason a
		// profile that did offer the model was refused.
		if len(candidates.Offered) == 0 && lastError != nil {
			continue
		}
		selected, err := resolveModelProfileSelectionFrom(ctx, backend, candidates, nil, model, requirement, nil,
			modelProfileCandidateSource{host: host, kind: candidateSourceReviewers}, &category, &choice)
		if err == nil {
			return selected, nil
		}
		if !errors.As(err, &lastError) {
			lastError = candidateRefusalFromFailure(ApiFailureFromError(ctx, err))
		}
	}
}

// candidateRefusal keeps the sentence separate from profiles that later
// reviewer draws may add before returning the failure.
type candidateRefusal struct {
	base      l10n.Message
	unchecked []accounts.UnavailableProfile
	status    int
	code      *string
	final     bool
}

func candidateRefusalFromFailure(f *ApiFailure) *candidateRefusal {
	return &candidateRefusal{base: f.words(), status: f.Status, code: f.Code, final: f.Final}
}

func (r *candidateRefusal) Error() string { return r.failure().Error() }
func (r *candidateRefusal) Unwrap() error { return r.failure() }

func (r *candidateRefusal) withUnchecked(profiles []accounts.UnavailableProfile) *candidateRefusal {
	for _, entry := range profiles {
		if !slices.ContainsFunc(r.unchecked, func(p accounts.UnavailableProfile) bool { return p.ProfileID == entry.ProfileID }) {
			r.unchecked = append(r.unchecked, entry)
		}
	}
	return r
}

func (r *candidateRefusal) failure() *ApiFailure {
	words := r.base
	if len(r.unchecked) != 0 {
		list := accounts.UnavailableReasons(r.unchecked)
		if strings.HasSuffix(words.English(), ".") {
			words = l10n.Msg("%s Could not check: %s.", words, list)
		} else {
			words = l10n.Msg("%s. Could not check: %s.", words, list)
		}
	}
	failure := NewApiFailureMsg(r.status, words).WithCode(r.code)
	failure.Final = r.final
	return failure
}

// ResolvePinnedReviewerModelProfileSelection: a pinned reviewer still runs
// only a model its profile offers, as the profile's allow-list filters it.
// Its configured effort needs no discovery: the harness reports a value it
// rejects.
func ResolvePinnedReviewerModelProfileSelection(ctx context.Context, backend SubagentBackend, profile string, harness core.HarnessKind, model string, effort *string) (SubagentSelection, error) {
	timed, cancel := context.WithTimeout(ctx, reviewerDiscoveryTimeout)
	defer cancel()
	choices, err := backend.ProfileConfig(timed, profile, nil, false)
	if err != nil {
		if timed.Err() != nil && ctx.Err() == nil {
			return SubagentSelection{}, ApiFailureUnavailablef(
				"review profile %s model discovery timed out", core.RustDebugString(profile))
		}
		return SubagentSelection{}, ApiFailureUnavailablef(
			"review profile %s is unavailable: %v", core.RustDebugString(profile), err)
	}
	if err := ValidateSelectors(&choices, &model, nil); err != nil {
		return SubagentSelection{}, ApiFailureFromError(ctx, err)
	}
	return selection(harness, profile, model, cloneOptionalString(effort)), nil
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
	reviewerChoice *core.SubagentChoice,
) (SubagentSelection, error) {
	choices := []core.SubagentChoice{{}}
	if reviewerChoice != nil {
		choices[0] = *reviewerChoice
	}
	harnesses, possible := selectionHarnesses(choices, category)
	var (
		candidates accounts.SubagentCandidates
		err        error
	)
	if possible {
		switch source.kind {
		case candidateSourceSession:
			candidates, err = loadSessionProfileCandidates(ctx, source.host, backend, SessionProfileFilter{Harnesses: harnesses})
		case candidateSourceReviewers:
			candidates, err = backend.ReviewerCandidatesForModel(ctx, source.host, model, []string{}, reviewerChoice)
		case candidateSourceReviewersReady:
			var harness *core.HarnessKind
			if reviewerChoice != nil {
				harness = reviewerChoice.Harness
			}
			candidates, err = backend.ReviewerReadyCandidates(ctx, source.host, model, harness)
		case candidateSourceSubagents:
			candidates, err = backend.SubagentCandidates(ctx, source.host, harnesses)
		}
		if err != nil {
			return SubagentSelection{}, ApiFailureFromError(ctx, err)
		}
	}
	return resolveModelProfileSelectionFrom(ctx, backend, candidates, profileID, model, requirement, inheritedEffort, source, category, reviewerChoice)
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
	reviewerChoice *core.SubagentChoice,
) (SubagentSelection, error) {
	offered, unavailable := slices.Clone(candidates.Offered), candidates.Unavailable
	if profileID != nil {
		requested := *profileID
		for _, entry := range unavailable {
			if entry.ProfileID == requested {
				return SubagentSelection{}, ApiFailureConflictf(
					"profile %s is unavailable: %s", core.RustDebugString(requested), entry.Reason)
			}
		}
		offered = slices.DeleteFunc(offered, func(candidate accounts.SubagentCandidate) bool {
			return candidate.ProfileID != requested
		})
		if len(offered) == 0 {
			var message l10n.Message
			switch source.kind {
			case candidateSourceSession:
				message = l10n.Msg("profile %s is not available for a new session", core.RustDebugString(requested))
			case candidateSourceSubagents:
				message = l10n.Msg("profile %s is unavailable for sub-agent use from this session", core.RustDebugString(requested))
			default:
				message = l10n.Msg("profile %s is unavailable for reviewer use", core.RustDebugString(requested))
			}
			return SubagentSelection{}, NewApiFailureMsg(http.StatusBadRequest, message)
		}
	}
	var harness *core.HarnessKind
	if reviewerChoice != nil {
		harness = reviewerChoice.Harness
	}
	offered = filterSelectionCandidates(offered, harness, category)
	allOffered := slices.Clone(offered)
	var models []core.SessionConfigChoice
	for index := range offered {
		models = append(models, offered[index].Choices.Models...)
	}
	identity := core.ModelID(models, model)
	var requestedEffort *string
	switch {
	case requirement.kind == effortRequirementExact:
		exact := requirement.exact
		requestedEffort = &exact
	default:
		requestedEffort = inheritedEffort
	}
	var matching []*modelCandidate
	for index := range offered {
		candidate := &offered[index]
		offer, ok := core.Offer(candidate.Choices.Models, identity, model)
		if !ok {
			continue
		}
		matching = append(matching, &modelCandidate{
			candidate: *candidate,
			model:     offer,
			scheduled: scheduledCandidate(candidate, identity, requestedEffort),
		})
	}
	if len(matching) == 0 {
		if len(allOffered) > 0 && profileID != nil {
			if err := ValidateSelectors(&allOffered[0].Choices, &model, nil); err != nil {
				return SubagentSelection{}, ApiFailureFromError(ctx, err)
			}
		}
		return SubagentSelection{}, noProfileOffers(core.FormatHarnessModelLabel(model, harness), allOffered, unavailable, source)
	}
	var unhealthy []l10n.Message
	type drawContext struct {
		store          *accounts.QuotaTelemetryStore
		powerRanking   accounts.PowerRankingSnapshot
		anchor         *string
		placement      accounts.Placement
		reviewerChoice *core.SubagentChoice
	}
	reviewerSource := source.kind == candidateSourceReviewers || source.kind == candidateSourceReviewersReady
	var draw *drawContext
	if profileID == nil {
		// Load balancing offers only profiles that may still run the model
		// from their own allowance (or credits they may spend). A named
		// profile is not load balancing and keeps its pin.
		now := nowEpochSeconds()
		var excluded []l10n.Message
		matching = slices.DeleteFunc(matching, func(candidate *modelCandidate) bool {
			reason, ineligible := accounts.Ineligibility(&candidate.candidate, identity, now)
			if ineligible {
				excluded = append(excluded, reason.Describe(candidate.candidate.ProfileID, identity))
			}
			return ineligible
		})
		if len(matching) == 0 {
			words := l10n.Msg("every enabled profile that can run model %s is out of subscription quota: %s. Try again after the quota resets.", core.RustDebugString(model), joinReasons(excluded))
			if source.configured() {
				words = l10n.Msg("every configured profile that can run model %s is out of subscription quota: %s. Try again after the quota resets.", core.RustDebugString(model), joinReasons(excluded))
			}
			return SubagentSelection{}, NewApiFailureMsg(http.StatusConflict, words)
		}
		matching = slices.DeleteFunc(matching, func(candidate *modelCandidate) bool {
			if note, marked := unhealthyNote(&candidate.candidate, candidate.model.Value); marked {
				unhealthy = append(unhealthy, note)
				return true
			}
			return false
		})
		if len(matching) == 0 {
			return SubagentSelection{}, allUnhealthy(model, unhealthy, source)
		}
		powerRanking, err := backend.PowerRanking(ctx)
		if err != nil {
			return SubagentSelection{}, ApiFailureFromError(ctx, err)
		}
		anchor, placement := source.anchorAndPlacement(category)
		if !reviewerSource {
			reviewerChoice = nil
		}
		draw = &drawContext{store: backend.QuotaTelemetryStore(), powerRanking: powerRanking, anchor: anchor, placement: placement, reviewerChoice: reviewerChoice}
	}
	offeredAnyEffort := false
	var selectionErrors []l10n.Message
	for len(matching) > 0 {
		var reservation ReservationSlot
		if draw != nil {
			slot, err := drawAndReserve(ctx, draw.store, &matching, draw.placement, category, draw.anchor, &draw.powerRanking, draw.reviewerChoice)
			if err != nil {
				return SubagentSelection{}, err
			}
			reservation = slot
		}
		if len(matching) == 0 {
			reservation.Release()
			break
		}
		candidate := matching[0]
		matching = matching[1:]
		// Failed validation drops the tentative reservation before the next
		// draw, so concurrent placements are included in its telemetry.
		effort, skip, err := chooseEffort(ctx, backend, candidate, requirement, inheritedEffort, reviewerSource, &offeredAnyEffort, &selectionErrors)
		if err != nil {
			reservation.Release()
			return SubagentSelection{}, err
		}
		if skip {
			reservation.Release()
			continue
		}
		selected := selection(candidate.candidate.Harness, candidate.candidate.ProfileID, candidate.model.Value, effort)
		selected.Reservation = reservation
		return selected, nil
	}
	if len(unhealthy) > 0 {
		return SubagentSelection{}, allUnhealthy(model, unhealthy, source)
	}
	var required l10n.Message
	switch requirement.kind {
	case effortRequirementExact:
		required = l10n.Msg("effort %s", core.RustDebugString(requirement.exact))
	case effortRequirementDefault:
		required = l10n.Msg("harness default effort")
	default:
		required = l10n.Msg("an available effort")
	}
	var words l10n.Message
	switch {
	case requirement.kind == effortRequirementExact && !offeredAnyEffort:
		words = l10n.Msg("model %s offers no effort choices; requested effort %s is unavailable.", core.RustDebugString(model), core.RustDebugString(requirement.exact))
	case source.configured():
		words = l10n.Msg("no configured profile offers model %s with %s.", core.RustDebugString(model), required)
	default:
		words = l10n.Msg("no enabled profile offers model %s with %s.", core.RustDebugString(model), required)
	}
	reasons := joinReasons(selectionErrors)
	for _, entry := range unavailable {
		reasons = appendReason(reasons, l10n.Msg("%s: %s", entry.ProfileID, entry.Reason))
	}
	return SubagentSelection{}, ApiFailureBadRequestf("%s %s", words, reasons)
}

// chooseEffort is the effort a drawn candidate runs with. skip is set when
// the candidate cannot serve the slot and the next draw should go on; its
// reason is added to selectionErrors.
func chooseEffort(
	ctx context.Context,
	backend SubagentBackend,
	candidate *modelCandidate,
	requirement effortRequirement,
	inheritedEffort *string,
	reviewerSource bool,
	offeredAnyEffort *bool,
	selectionErrors *[]l10n.Message,
) (effort *string, skip bool, err error) {
	// A reviewer's effort is configured, not chosen: start with it as
	// configured and let the harness report a value it rejects, rather than
	// launching every candidate harness to list its efforts first. Efforts
	// already known for this model still pass over a profile that cannot
	// serve the slot, so a later one that can still runs it.
	if reviewerSource {
		if requirement.kind != effortRequirementExact {
			return nil, false, nil
		}
		requested := requirement.exact
		known := backend.CachedModelEfforts(candidate.candidate.ProfileID, candidate.model.Value)
		if known != nil && !slices.ContainsFunc(*known, func(choice core.SessionConfigChoice) bool { return choice.Value == requested }) {
			*offeredAnyEffort = true
			*selectionErrors = append(*selectionErrors, offeredEfforts(candidate.candidate.ProfileID, *known))
			return nil, true, nil
		}
		return &requested, false, nil
	}
	efforts, err := modelEfforts(ctx, backend, &candidate.candidate, candidate.model.Value)
	if err != nil {
		if profilecatalog.IsStaleConfiguration(err) {
			return nil, false, ApiFailureFromError(ctx, err)
		}
		*selectionErrors = append(*selectionErrors, effortDiscoveryFailure(candidate.candidate.ProfileID, err))
		return nil, true, nil
	}
	*offeredAnyEffort = *offeredAnyEffort || len(efforts) > 0
	switch requirement.kind {
	case effortRequirementExact:
		requested := requirement.exact
		if slices.ContainsFunc(efforts, func(choice core.SessionConfigChoice) bool { return choice.Value == requested }) {
			return &requested, false, nil
		}
		*selectionErrors = append(*selectionErrors, offeredEfforts(candidate.candidate.ProfileID, efforts))
		return nil, true, nil
	case effortRequirementDefault:
		return nil, false, nil
	case effortRequirementAny:
		effort, err = childEffort(candidate.model.Value, efforts, nil, inheritedEffort)
		if err != nil {
			return nil, false, err
		}
		return effort, false, nil
	default:
		panic(fmt.Sprintf("unclassified effort requirement %d", requirement.kind))
	}
}

func modelEfforts(ctx context.Context, backend SubagentBackend, candidate *accounts.SubagentCandidate, model string) ([]core.SessionConfigChoice, error) {
	if candidate.Choices.Model != nil && *candidate.Choices.Model == model && len(candidate.Choices.Efforts) > 0 {
		return slices.Clone(candidate.Choices.Efforts), nil
	}
	choices, err := backend.ProfileConfig(ctx, candidate.ProfileID, &model, false)
	if profilecatalog.IsStaleConfiguration(err) {
		return nil, err
	}
	if err != nil {
		return nil, ApiFailureUnavailablef(
			"could not read the efforts profile %s offers for model %s: %v",
			core.RustDebugString(candidate.ProfileID), core.RustDebugString(model), err)
	}
	return choices.Efforts, nil
}

func selection(harness core.HarnessKind, profileID, model string, effort *string) SubagentSelection {
	return SubagentSelection{
		SelectedHarness: harness,
		ProfileID:       profileID,
		Model:           model,
		Effort:          effort,
		FastMode:        core.IsLunaModel(model),
		Reservation:     ReservationSlot{},
	}
}

func effortDiscoveryFailure(profileID string, err error) l10n.Message {
	// ApiFailure.Error puts the status before the message; its words hold
	// only the message, so the status stays as written beside them.
	detail := l10n.Msg("%s", err.Error())
	var failure *ApiFailure
	if errors.As(err, &failure) && failure.Error() == err.Error() && !failure.Words.IsZero() && failure.Words.English() == failure.Message {
		detail = l10n.Msg("%s: %s", statusCodeDisplay(failure.Status), failure.Words)
	}
	return l10n.Msg("%s: %s", profileID, detail)
}

func offeredEfforts(profileID string, efforts []core.SessionConfigChoice) l10n.Message {
	if len(efforts) == 0 {
		return l10n.Msg("%s offers efforts: none", profileID)
	}
	values := make([]string, len(efforts))
	for index, choice := range efforts {
		values[index] = choice.Value
	}
	return l10n.Msg("%s offers efforts: %s", profileID, strings.Join(values, ", "))
}

// childEffort is the effort a child starts with, from the efforts its model
// offers. A requested effort must be one of them; a model that offers none
// takes no effort at all. An omitted effort follows the parent's only when the
// child's model offers it, so a parent at `high` can delegate to a model
// without efforts.
func childEffort(model string, offered []core.SessionConfigChoice, requested, parent *string) (*string, error) {
	offers := func(effort string) bool {
		return slices.ContainsFunc(offered, func(choice core.SessionConfigChoice) bool { return choice.Value == effort })
	}
	switch {
	case requested != nil && *requested == "adaptive":
		return nil, ApiFailureBadRequestf("adaptive effort is no longer supported")
	case requested != nil && len(offered) == 0:
		return nil, ApiFailureBadRequestf(
			"model %s offers no effort choices; spawn it without effort, not %s",
			core.RustDebugString(model), core.RustDebugString(*requested))
	case requested != nil && !offers(*requested):
		values := make([]string, len(offered))
		for index, choice := range offered {
			values[index] = choice.Value
		}
		return nil, ApiFailureBadRequestf(
			"model %s does not offer %s as effort; choices: %s",
			core.RustDebugString(model), core.RustDebugString(*requested), strings.Join(values, ", "))
	case requested != nil:
		return cloneOptionalString(requested), nil
	}
	if parent != nil && *parent != "adaptive" && offers(*parent) {
		return cloneOptionalString(parent), nil
	}
	return nil, nil
}

// unhealthyNote is "profile codex2 is rate-limited until 2026-10-25 14:05:00
// UTC (...)" when the candidate's sessions just failed running model.
func unhealthyNote(candidate *accounts.SubagentCandidate, model string) (l10n.Message, bool) {
	mark, ok := candidate.Unhealthy[model]
	if !ok {
		return l10n.Message{}, false
	}
	return mark.Describe(candidate.ProfileID), true
}

// allUnhealthy is the refusal when every profile that could run model is
// marked. It is a conflict, not a bad request: the same spawn succeeds once a
// mark ends.
func allUnhealthy(model string, notes []l10n.Message, source modelProfileCandidateSource) *ApiFailure {
	words := l10n.Msg("every enabled profile that can run model %s failed at the provider just now: %s. Try again after that time.", core.RustDebugString(model), joinReasons(notes))
	if source.configured() {
		words = l10n.Msg("every configured profile that can run model %s failed at the provider just now: %s. Try again after that time.", core.RustDebugString(model), joinReasons(notes))
	}
	return NewApiFailureMsg(http.StatusConflict, words)
}

func nowEpochSeconds() int64 {
	return core.EpochMillis() / 1000
}

// noProfileOffers is a refusal that lists the models each candidate offers and
// profiles that could not be checked.
func noProfileOffers(model string, offered []accounts.SubagentCandidate, unavailable []accounts.UnavailableProfile, source modelProfileCandidateSource) *candidateRefusal {
	message := l10n.Msg("no enabled profile offers model %s.", core.RustDebugString(model))
	if source.configured() {
		message = l10n.Msg("no configured profile offers model %s.", core.RustDebugString(model))
	}
	if len(offered) > 0 {
		offers := make([]string, len(offered))
		for index := range offered {
			candidate := &offered[index]
			models := make([]string, len(candidate.Choices.Models))
			for position, choice := range candidate.Choices.Models {
				models[position] = choice.Value
			}
			offers[index] = fmt.Sprintf("%s (%s)", candidate.ProfileID, strings.Join(models, ", "))
		}
		message = l10n.Msg("%s Offered: %s.", message, strings.Join(offers, "; "))
	}
	return &candidateRefusal{base: message, status: http.StatusBadRequest, unchecked: slices.Clone(unavailable)}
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
	snapshotRx := state.snapshotRx.Clone()
	defer snapshotRx.Close()
	deadline := time.NewTimer(snapshotCatchUp)
	defer deadline.Stop()
	for {
		// The borrow ends before the wait: a reader that holds the snapshot
		// across it would block every other reader.
		snapshot := snapshotRx.Borrow()
		if session, found := snapshot.Sessions.Get(sessionID); found {
			return ApiSessionFromViewer(session, requestLocalizer(ctx)), nil
		}
		select {
		case <-snapshotRx.ChangedReady():
			if err := snapshotRx.Changed(ctx); err != nil {
				if errors.Is(err, async.ErrChannelClosed) {
					// The publisher is gone: nothing more will arrive.
					return ApiSession{}, apiFailureShutdown(state)
				}
				return ApiSession{}, ApiFailureFromError(ctx, err)
			}
		case <-deadline.C:
			snapshot := snapshotRx.Borrow()
			_, record, err := sessionView(state, &snapshot, sessionID)
			if err != nil {
				return ApiSession{}, ApiFailureFromError(ctx, err)
			}
			return ApiSessionFromViewer(record, requestLocalizer(ctx)), nil
		case <-state.shutdown.Done():
			return ApiSession{}, apiFailureShutdown(state)
		case <-ctx.Done():
			return ApiSession{}, ApiFailureFromError(ctx, ctx.Err())
		}
	}
}

// listSubagents is `GET /api/v1/sessions/{session_id}/subagents`: a
// SubagentListResponse. Extractors: Path<String>.
func listSubagents(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	parentSessionID := r.PathValue("session_id")
	{
		snapshot := state.snapshotRx.Borrow()
		if _, _, err := sessionView(state, &snapshot, parentSessionID); err != nil {
			return nil, ApiFailureFromError(ctx, err)
		}
	}
	backend, err := backend(state)
	if err != nil {
		return nil, err
	}
	records, err := backend.ListSubagents(ctx, parentSessionID)
	if err != nil {
		return nil, ApiFailureFromError(ctx, err)
	}
	snapshot := state.snapshotRx.Borrow()
	view := &snapshot
	subagents := make([]SubagentView, 0, len(records))
	for index := range records {
		record := &records[index]
		if record.Kind == core.SubagentKindReviewer {
			continue
		}
		var session *ViewerSession
		view, session, err = sessionView(state, view, record.ChildSessionID)
		if err != nil {
			return nil, ApiFailureFromError(ctx, err)
		}
		subagents = append(subagents, SubagentView{
			ParentSessionID: parentSessionID,
			TaskName:        record.TaskName,
			Session:         ApiSessionFromViewer(session, requestLocalizer(ctx)),
		})
	}
	return JSONResponse(http.StatusOK, SubagentListResponse{Subagents: subagents}), nil
}

// buildSubagentPrompt: new assignments have one text input; children read
// their own source files.
func buildSubagentPrompt(ctx context.Context, instructions string) (string, error) {
	prompt := strings.TrimSpace(instructions)
	if err := validatePromptText(prompt, false); err != nil {
		return "", ApiFailureFromError(ctx, err)
	}
	if len(prompt) > maxSubagentContextBytes {
		return "", ApiFailureBadRequestf("sub-agent handoff exceeds the %d-byte limit", maxSubagentContextBytes)
	}
	return prompt, nil
}

// LegacySubagentSourceRange is compatibility for accepted requests from
// workers running an older build.
type LegacySubagentSourceRange struct {
	File  string
	Start uint64
	End   uint64
}

func BuildLegacySubagentPrompt(ctx context.Context, backend SubagentBackend, parentSessionID, instructions string, parentContext *string, ranges []LegacySubagentSourceRange) (string, error) {
	// Accepted wire requests retain their original validation and byte limit.
	var prompt strings.Builder
	prompt.WriteString(strings.TrimSpace(instructions))
	if parentContext != nil {
		if trimmed := strings.TrimSpace(*parentContext); trimmed != "" {
			prompt.WriteString("\n\n<parent_context>\n")
			prompt.WriteString(trimmed)
			prompt.WriteString("\n</parent_context>")
		}
	}
	tooLarge := func() *ApiFailure {
		return ApiFailureBadRequest(fmt.Sprintf("sub-agent handoff exceeds the %d-byte limit", maxSubagentContextBytes)) //l10n:ignore reply to a legacy worker's spawn request
	}
	for _, sourceRange := range ranges {
		if legacyPathEscapes(sourceRange.File) {
			return "", ApiFailureBadRequest(fmt.Sprintf(
				"source path %s must be relative and must not contain '..'", sourceRange.File)) //l10n:ignore reply to a legacy worker's spawn request
		}
		if sourceRange.Start == 0 || sourceRange.End < sourceRange.Start {
			return "", ApiFailureBadRequest(fmt.Sprintf(
				"invalid source range %s:%d-%d; lines are one-based and inclusive", //l10n:ignore reply to a legacy worker's spawn request
				sourceRange.File, sourceRange.Start, sourceRange.End))
		}
		content, err := backend.ReadContextFile(ctx, parentSessionID, sourceRange.File)
		if err != nil {
			return "", exportFailure(ctx, err)
		}
		if !utf8.Valid(content) {
			return "", ApiFailureBadRequest(fmt.Sprintf("source file %s is not UTF-8 text", sourceRange.File)) //l10n:ignore reply to a legacy worker's spawn request
		}
		lines := subagentSourceLines(string(content))
		if sourceRange.End > uint64(len(lines)) {
			return "", ApiFailureBadRequest(fmt.Sprintf(
				"source range %s:%d-%d exceeds its %d lines", //l10n:ignore reply to a legacy worker's spawn request
				sourceRange.File, sourceRange.Start, sourceRange.End, len(lines)))
		}
		fmt.Fprintf(&prompt, "\n\n--- source %s, lines %d-%d (one-based, inclusive) ---\n",
			core.RustDebugString(sourceRange.File), sourceRange.Start, sourceRange.End)
		for offset, line := range lines[sourceRange.Start-1 : sourceRange.End] {
			fmt.Fprintf(&prompt, "%6d  %s\n", sourceRange.Start+uint64(offset), line)
		}
		prompt.WriteString("--- end source ---")
		if prompt.Len() > maxSubagentContextBytes {
			return "", tooLarge()
		}
	}
	if prompt.Len() > maxSubagentContextBytes {
		return "", tooLarge()
	}
	return prompt.String(), nil
}

// legacyPathEscapes is whether a legacy source path is empty, absolute,
// or has a `..` or a drive prefix component (Rust: `PathBuf::is_absolute`,
// `Component::ParentDir` and `Component::Prefix`).
func legacyPathEscapes(file string) bool {
	if file == "" || filepath.IsAbs(file) || filepath.VolumeName(file) != "" {
		return true
	}
	return slices.Contains(strings.Split(filepath.ToSlash(file), "/"), "..")
}

// subagentSourceLines is Rust's `str::lines`: lines split on `\n`, each
// terminated line without its `\r`, and no empty last line after a final
// newline.
func subagentSourceLines(text string) []string {
	if text == "" {
		return nil
	}
	terminated := strings.HasSuffix(text, "\n")
	lines := strings.Split(text, "\n")
	if terminated {
		lines = lines[:len(lines)-1]
	}
	for index := range lines {
		// Only a line a `\n` ended loses its `\r`; an unterminated last
		// line keeps it.
		if terminated || index < len(lines)-1 {
			lines[index] = strings.TrimSuffix(lines[index], "\r")
		}
	}
	return lines
}

// filterSelectionCandidates scopes identity resolution to eligible harnesses.
func filterSelectionCandidates(offered []accounts.SubagentCandidate, harness *core.HarnessKind, category *string) []accounts.SubagentCandidate {
	return slices.DeleteFunc(slices.Clone(offered), func(candidate accounts.SubagentCandidate) bool {
		return (harness != nil && candidate.Harness != *harness) || (categoryRequiresDelegationTools(category) && !candidate.Harness.SupportsDelegationTools())
	})
}
