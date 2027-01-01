// Port of mj-daemon/src/daemon/continuation/quota.rs.

package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

//sumtype:decl
type plan interface{ isPlan() }

type planObsolete struct{}

type planPending struct {
	value quotaWait
}

type planWait struct {
	value core.QuotaRecovery
}

type planMove struct {
	request     *core.MoveSessionRequest
	destination string
	reservation *accounts.PlacementReservation
	// Why the session moves, as a clause for the destination's notice.
	reason    string
	fallback  core.QuotaRecovery
	childKind *core.SubagentKind
}

func (planObsolete) isPlan() {}
func (planPending) isPlan()  {}
func (planWait) isPlan()     {}
func (planMove) isPlan()     {}

// startMove starts the Move of a quota stop and takes ownership of the
// admission it is given: it releases it when the Move no longer needs it.
type startMove = func(context.Context, core.MoveSessionRequest, string, core.QuotaMoveContinuation, *core.UpgradeWork) (core.MoveOutcome, error)

func eligibleDestinations(config *core.Config, source string, harness core.HarnessKind, model string, candidates []accounts.SubagentCandidate, now int64) []accounts.SubagentCandidate {
	return slices.DeleteFunc(candidates, func(c accounts.SubagentCandidate) bool {
		if c.ProfileID == source || c.Harness != harness {
			return true
		}
		continuity, err := config.NativeContinuity(harness, source, c.ProfileID)
		if err != nil || !continuity {
			return true
		}
		if !slices.ContainsFunc(c.Choices.Models, func(choice core.SessionConfigChoice) bool { return choice.Value == model }) {
			return true
		}
		if _, unhealthy := c.Unhealthy[model]; unhealthy {
			return true
		}
		identity := model
		if strings.TrimSpace(model) != "" {
			identity = core.ModelID(c.Choices.Models, model)
		}
		_, ineligible := accounts.Ineligibility(&c, identity, now)
		return ineligible
	})
}

type destinationCandidate struct {
	candidate accounts.SubagentCandidate
	scheduled accounts.ScheduledCandidate
}

// Rust: `AsRef::as_ref`.
func (d *destinationCandidate) AsScheduledCandidate() *accounts.ScheduledCandidate {
	return &d.scheduled
}

func wrapDestinations(candidates []accounts.SubagentCandidate, model string, efforts ...*string) []*destinationCandidate {
	var effort *string
	if len(efforts) > 0 {
		effort = efforts[0]
	}
	wrapped := make([]*destinationCandidate, 0, len(candidates))
	for _, candidate := range candidates {
		identity := model
		if strings.TrimSpace(model) != "" {
			identity = core.ModelID(candidate.Choices.Models, model)
		}
		scheduled := accounts.ScheduledCandidate{
			ProfileID:         candidate.ProfileID,
			Harness:           candidate.Harness,
			Model:             identity,
			Effort:            effort,
			Quota:             candidate.Quota,
			MayConsumeCredits: candidate.MayConsumeCredits,
			CacheIdentity:     candidate.CacheIdentity,
		}
		wrapped = append(wrapped, &destinationCandidate{candidate: candidate, scheduled: scheduled})
	}
	return wrapped
}

// chronoMinMs and chronoMaxMs bound the instants chrono's
// `DateTime::from_timestamp_millis` accepts: its dates run from -262143-01-01
// to 262143-12-31.
const (
	chronoMinMs int64 = -8334601315200000
	chronoMaxMs int64 = 8210298412799999
)

// chronoOffset is chrono's `FixedOffset` Display: `+hh:mm`, with `:ss` only
// when the offset has seconds. `%Z` of a `DateTime<Local>` prints it.
func chronoOffset(offsetSeconds int) string {
	sign := '+'
	if offsetSeconds < 0 {
		sign, offsetSeconds = '-', -offsetSeconds
	}
	seconds := offsetSeconds % 60
	minutes := offsetSeconds / 60
	text := fmt.Sprintf("%c%02d:%02d", sign, minutes/60, minutes%60)
	if seconds != 0 {
		text += fmt.Sprintf(":%02d", seconds)
	}
	return text
}

func localReset(ms int64) (string, bool) {
	if ms < chronoMinMs || ms > chronoMaxMs {
		return "", false
	}
	local := time.UnixMilli(ms).In(time.Local)
	_, offsetSeconds := local.Zone()
	offset := chronoOffset(offsetSeconds)
	// `%:z` is the same `+hh:mm` (a chrono offset with seconds drops them).
	colon := offset
	if len(colon) > 6 {
		colon = colon[:6]
	}
	return fmt.Sprintf("%s %s (%s)", local.Format("2006-01-02 15:04:05"), offset, colon), true
}

type resolver = func(context.Context, string, client.ManagedSessionView, bool) (plan, error)

// How far ahead a quota reset may be and still earn an automatic resume.
const autoresumeHorizonMs int64 = 16 * 60 * 60 * 1000

// saturatingSubInt64 is i64::saturating_sub.
func saturatingSubInt64(a, b int64) int64 {
	if b < 0 && a > math.MaxInt64+b {
		return math.MaxInt64
	}
	if b > 0 && a < math.MinInt64+b {
		return math.MinInt64
	}
	return a - b
}

// checkedMulInt64 is i64::checked_mul.
func checkedMulInt64(a, b int64) (int64, bool) {
	if a == 0 || b == 0 {
		return 0, true
	}
	product := a * b
	if product/b != a || (a == -1 && b == math.MinInt64) || (b == -1 && a == math.MinInt64) {
		return 0, false
	}
	return product, true
}

// checkedAddInt64 is i64::checked_add.
func checkedAddInt64(a, b int64) (int64, bool) {
	sum := a + b
	if (b > 0 && sum < a) || (b < 0 && sum > a) {
		return 0, false
	}
	return sum, true
}

// Decide the stored deadline and the notice that explains it. A reset beyond
// the horizon would resume the session against a world that has moved on, so
// it records the wait rather than scheduling a continuation.
func deadline(resetAtMs *int64, nowMs int64, usedCache bool) (*int64, *int64, l10n.Message) {
	var distant *int64
	if resetAtMs != nil && saturatingSubInt64(*resetAtMs, nowMs) > autoresumeHorizonMs {
		distant = resetAtMs
	}
	if distant != nil {
		resetAtMs = nil
	}
	var retryAtMs *int64
	if resetAtMs != nil {
		if sum, ok := checkedAddInt64(*resetAtMs, 60_000); ok {
			retryAtMs = &sum
		}
	}
	retryTime, hasRetryTime := "", false
	if retryAtMs != nil {
		retryTime, hasRetryTime = localReset(*retryAtMs)
	}
	distantTime, hasDistantTime := "", false
	if distant != nil {
		distantTime, hasDistantTime = localReset(*distant)
	}
	var notice l10n.Message
	switch {
	case hasRetryTime:
		if usedCache {
			notice = l10n.Msg("Subscription quota reached. Automatically continuing at %s (one minute after reset); using last-known quota reset times.", retryTime)
		} else {
			notice = l10n.Msg("Subscription quota reached. Automatically continuing at %s (one minute after reset).", retryTime)
		}
	case hasDistantTime:
		notice = l10n.Msg("Subscription quota reached. Quota resets at %s, more than %d hours away; no automatic continuation was scheduled because the pending work would likely be stale by then. Resume the session yourself if the work still applies.",
			distantTime, autoresumeHorizonMs/3_600_000)
	default:
		notice = l10n.Msg("Subscription quota reached. No reliable reset time is available from the provider, saved quota data, or this message; automatic continuation was not scheduled.")
	}
	return resetAtMs, retryAtMs, notice
}

// messageReset is the reset the ended turn's text states. The provider's
// diagnostic is read first and on its own, so a reply that mentions "reset"
// or is too long to read does not hide it (#3236); otherwise the reply.
func messageReset(snapshot *core.ManagedSessionSnapshot, observedMs int64) *accounts.StatedReset {
	turn, found := continuationEndedTurn(snapshot)
	if !found {
		return nil
	}
	if turn.Diagnostic != nil {
		// The reset is parsed from the sentence a person reads, so escape
		// sequences and controls go first.
		if stated := accounts.MessageReset(core.SanitizeTerminalText(turn.Diagnostic.Message), observedMs); stated != nil {
			return stated
		}
	}
	if text, ok := endedTurnReply(snapshot, turn); ok {
		return accounts.MessageReset(text, observedMs)
	}
	return nil
}

// endedTurnReply is the text of the reply that last drew in the ended turn.
//
// The transcript joins every fragment of a message ID into the item where it
// began, so a reply that began earlier can draw after a later one, and an
// item's Seq advances with every chunk, drawing or not (#3149). The worker
// records which reply last drew while the turn ran, and that reply is read
// when it began in the turn and was not written after it ended. Otherwise,
// or when the worker does not know (an older worker, an unnamed reply), the
// newest reply to begin in the turn is read, blank or not, as before #3205. When it knows no reply drew, no
// reply is read.
func endedTurnReply(snapshot *core.ManagedSessionSnapshot, turn endedTurn) (string, bool) {
	start := uint64(0)
	if turn.StartPosition != nil {
		start = *turn.StartPosition
	}
	named, known := liveReplyForCompletion(snapshot.Operational.Get(), start, turn.CompletedOrdinal)
	text := ""
	if named != "" || !known {
		// Read every item: an item upserted after it left the trimmed window
		// is appended out of position order.
		// Choose by the items' metadata and decode at most two.
		var drewLast, newest *core.TranscriptItem
		for _, item := range snapshot.Materialized.Transcript {
			if item.Position < start || item.Position >= turn.CompletedOrdinal {
				continue
			}
			if agent, ok := item.Body.(core.TranscriptBodyAgent); !ok || agent.Streaming {
				continue
			}
			// Its text after the turn ended cannot be told apart.
			if named != "" && item.StableID == named && item.Seq() < turn.CompletedOrdinal {
				drewLast = item
			}
			if newest == nil || item.Position > newest.Position {
				newest = item
			}
		}
		if drewLast != nil {
			text = core.MaterializedChunksText(drewLast.Body.(core.TranscriptBodyAgent).Chunks)
		}
		if core.VisibleTextBlank(text) && newest != nil && newest != drewLast {
			text = core.MaterializedChunksText(newest.Body.(core.TranscriptBodyAgent).Chunks)
		}
	}
	// The transcript keeps the reply as written, but the reset is parsed from
	// the sentence a person reads, so escape sequences and controls go first.
	text = core.SanitizeTerminalText(text)
	// Preserve the whole current message; clipping could turn a quotation into
	// an apparent provider failure.
	if strings.TrimSpace(text) != "" && len(text) <= core.AssistantBytes {
		return text, true
	}
	return "", false
}

// The accounting category recorded when a child was registered (`subtle` vs
// `straightforward`). Read off the event loop; a child registered by an older
// writer falls back to its latest recorded turn selection.
func storedChildCategory(ctx context.Context, id string) (string, bool) {
	type loaded struct {
		category *string
		err      error
	}
	read, err := core.SpawnBlockingIn(ctx, func() loaded {
		category, err := store.LoadSubagentCategory(id)
		return loaded{category, err}
	}).Join(ctx)
	if err != nil {
		slog.Warn("quota Move category lookup task failed", "session_id", id, "error", err.Error())
		return "", false
	}
	if read.err != nil {
		slog.Warn("quota Move category lookup failed", "session_id", id, "error", read.err.Error())
		return "", false
	}
	if read.category == nil {
		return "", false
	}
	return *read.category, true
}

// spawnBlockingJoin runs work on a blocking task. A task that fails to join
// is reported under the Rust `.context(...)` text; the work's own error comes
// back as it is.
func spawnBlockingJoin[T any](ctx context.Context, joinContext string, work func() (T, error)) (T, error) {
	type finished struct {
		value T
		err   error
	}
	joined, err := core.SpawnBlockingIn(ctx, func() finished {
		value, err := work()
		return finished{value, err}
	}).Join(ctx)
	if err != nil {
		var zero T
		if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
			return zero, err
		}
		return zero, fmt.Errorf("%s: %w", joinContext, err)
	}
	return joined.value, joined.err
}

func prepare(ctx context.Context, state *RuntimeState, id string, view *client.ManagedSessionView, answerOnly bool) (plan, error) {
	snapshot := view.Snapshot
	if snapshot == nil {
		return nil, errors.New("missing quota snapshot")
	}
	turn, found := continuationEndedTurn(snapshot)
	if !found {
		return nil, errors.New("missing quota completion")
	}
	type sessionFacts struct {
		profileID         string
		profile           core.HarnessProfile
		child             bool
		childKind         *core.SubagentKind
		ownedChild        bool
		handedBack        bool
		checkStoredReport bool
	}
	facts, err := func() (sessionFacts, error) {
		owner := state.owner()
		defer state.ownerField.Unlock()
		current := owner.controller()
		session, found := current.State.Sessions.Get(id)
		if !found {
			return sessionFacts{}, errors.New("session was removed")
		}
		profile, found := current.Config.Profiles[session.LastProfile]
		if !found {
			return sessionFacts{}, errors.New("profile was removed")
		}
		relation, child := current.State.Subagents.Get(id)
		var childKind *core.SubagentKind
		if child {
			kind := relation.Kind
			childKind = &kind
		}
		owns, known := current.State.OwnsEnvironment(id)
		handedBack := false
		checkStoredReport := false
		if committed := owner.committed(); committed != nil {
			if store.SessionRuntimeStateRetained(committed.State.Sessions.GetShared(id)) {
				if report, reported := committed.SubagentReports.Get(id); reported && report.Handback != nil {
					handedBack = report.Handback.Answers(turn.Key)
				}
			} else if child {
				checkStoredReport = true
			}
		}
		handedBack = handedBack || slices.ContainsFunc(snapshot.Operational.Get().RecordedHandbacks, func(handback core.SubagentHandback) bool {
			return handback.Answers(turn.Key)
		})
		return sessionFacts{
			profileID:         session.LastProfile,
			profile:           profile,
			child:             child,
			childKind:         childKind,
			ownedChild:        known && owns && child,
			handedBack:        handedBack,
			checkStoredReport: checkStoredReport && !handedBack,
		}, nil
	}()
	if err != nil {
		return nil, err
	}
	profileID, profile, child, ownedChild, handedBack := facts.profileID, facts.profile, facts.child, facts.ownedChild, facts.handedBack
	childKind := facts.childKind
	{
		type provenance struct {
			turnProfile    string
			currentProfile string
			found          bool
			handedBack     bool
			deleted        bool
		}
		read, err := spawnBlockingJoin(ctx, "load quota turn profile", func() (provenance, error) {
			turnProfile, currentProfile, found, err := store.LoadSessionTurnProfileCurrent(id, turn.Key)
			if err != nil {
				return provenance{}, err
			}
			storedHandback := false
			if facts.checkStoredReport {
				record, report, err := store.LoadSubagentWithReport(id)
				if err != nil {
					return provenance{}, err
				}
				if record == nil {
					return provenance{deleted: true}, nil
				}
				storedHandback = report.Handback != nil && report.Handback.Answers(turn.Key)
			}
			return provenance{turnProfile, currentProfile, found, storedHandback, false}, nil
		})
		if err != nil {
			return nil, err
		}
		if read.deleted {
			return planObsolete{}, nil
		}
		handedBack = handedBack || read.handedBack
		if read.found && read.turnProfile != read.currentProfile {
			slog.Info("quota recovery assessment is obsolete after profile change", "session_id", id,
				"turn_profile", read.turnProfile, "current_profile", read.currentProfile)
			return planObsolete{}, nil
		}
	}
	harness := profile.Kind
	request, err := spawnBlockingJoin(ctx, "prepare quota request", func() (accounts.QuotaRefreshRequest, error) {
		directory, err := os.Getwd()
		if err != nil {
			directory = "."
		}
		return accounts.QuotaRefreshRequestForProfile(profileID, &profile, directory), nil
	})
	if err != nil {
		return nil, err
	}
	identity := request.CacheIdentity()
	var observedRead quotaRead
	var observedErr error
	if backend := state.quotaReportBackend(); request.LoginUnreadable() {
		// A scan will keep the prior key. Waiting on a new one would
		// request reconciliation on every publication while the read fails.
		observedErr = errors.New("quota login is unreadable")
	} else if backend == nil {
		observedErr = errors.New("quota report service is unavailable")
	} else {
		observedRead, observedErr = backend.quotaReport(profileID, identity)
	}
	// A task that fails to join ends the preparation; a failed read is only
	// logged and leaves no cached report.
	type cacheRead struct {
		quota *wiretypes.ProfileQuota
		err   error
	}
	cacheLoaded, err := spawnBlockingJoin(ctx, "read cached quota resets", func() (cacheRead, error) {
		quota, err := store.LoadQuotaCache(identity)
		return cacheRead{quota, err}, nil
	})
	if err != nil {
		return nil, err
	}
	cached := cacheLoaded.quota
	if cacheLoaded.err != nil {
		slog.Warn("quota reset cache unavailable", "session_id", id, "error", cacheLoaded.err.Error())
		cached = nil
	}
	var observed *wiretypes.ProfileQuota
	var wait *quotaWait
	if observedErr != nil {
		slog.Warn("quota report unavailable; consulting last known resets", "session_id", id, "error", observedErr.Error())
	} else {
		switch read := observedRead.(type) {
		case quotaReadReady:
			report := read.value
			if report.ConflictsWithAccount(cached) {
				cached = nil
			}
			if report.Error == nil {
				observed = &report
			}
		case quotaReadPending:
			pendingWait := read.value
			wait = &pendingWait
		}
	}
	var windows []wiretypes.QuotaWindow
	if observed != nil {
		windows = slices.Clone(observed.Windows)
	}
	if (observed == nil || !observed.IsUsagePriced()) && cached != nil {
		accounts.MergeResetWindows(&windows, cached.Windows)
	}
	if turn.CompletedAtMs < chronoMinMs || turn.CompletedAtMs > chronoMaxMs {
		return nil, errors.New("invalid completion timestamp")
	}
	nowMs := core.EpochMillis()
	// The turn has ended. A later time is the clock of a worker too old to
	// send its time, running ahead of this host's.
	completedAtMs := min(turn.CompletedAtMs, nowMs)
	completedAt := time.UnixMilli(completedAtMs).In(time.Local)
	var stated *accounts.StatedReset
	if turn.Diagnostic != nil && turn.Diagnostic.ResetAt != nil {
		if normalized, ok := accounts.NormalizeResetAt(*turn.Diagnostic.ResetAt, completedAt); ok {
			stated = &accounts.StatedReset{At: normalized.Unix(), Relative: false}
		}
	}
	if stated == nil {
		stated = messageReset(snapshot, completedAtMs)
	}
	operational := snapshot.Operational.Get()
	c := &operational.Continuation
	var consumed *int64
	if c.QuotaRecovery != nil && c.QuotaRecovery.Submitted && c.QuotaRecovery.ResetAtMs != nil {
		seconds := *c.QuotaRecovery.ResetAtMs / 1000
		consumed = &seconds
	}
	effective := core.EffectiveSessionConfigFromOperational(operational.Config, operational.ConfigOptions)
	model := effective.Model
	windows = slices.DeleteFunc(windows, func(window wiretypes.QuotaWindow) bool {
		return model != nil && !accounts.WindowApplies(&window, *model)
	})
	reset := accounts.RetryDeadline(windows, stated, nowMs/1000, consumed)
	if reset == nil && !handedBack && wait != nil && !answerOnly {
		return planPending{value: *wait}, nil
	}
	// These are retained poller observations, not a provider query made for
	// this recovery. Attribute the selected reset after model filtering.
	usedCache := reset != nil && slices.ContainsFunc(windows, func(window wiretypes.QuotaWindow) bool {
		return window.ResetsAtEpochSeconds != nil && *window.ResetsAtEpochSeconds == *reset
	})
	resetMs, hasResetMs := scaleSeconds(reset)
	var resetMsPointer *int64
	if hasResetMs {
		resetMsPointer = &resetMs
	}
	resetAtMs, retryAtMs, notice := deadline(resetMsPointer, nowMs, usedCache)
	if c.UserCommandID == nil {
		return nil, errors.New("missing user request")
	}
	fallback := core.QuotaRecovery{
		UserCommandID:      *c.UserCommandID,
		CompletedCommandID: turn.Key,
		ProfileID:          profileID,
		ResetAtMs:          resetAtMs,
		RetryAtMs:          retryAtMs,
	}
	setNotice(&fallback, notice)
	if child {
		fallback.ResetAtMs = nil
		fallback.RetryAtMs = nil
		if text, ok := localResetOptional(resetMsPointer); ok {
			setNotice(&fallback, l10n.Msg("Profile %s is out of quota until %s.", fallback.ProfileID, text))
		} else {
			setNotice(&fallback, l10n.Msg("Profile %s is out of quota. The reset time is unknown.", fallback.ProfileID))
		}
	}
	if answerOnly {
		answerWithRecoveryOff(&fallback, childKind)
		return planWait{value: fallback}, nil
	}
	var statedAt *int64
	if stated != nil {
		statedAt = &stated.At
	}
	modelName := ""
	if model != nil {
		modelName = *model
	}
	if !handedBack && (child || accounts.LongWindowStop(windows, modelName, statedAt, reset, nowMs/1000)) {
		type committedMove struct {
			operation *core.MoveOperation
			present   bool
		}
		committed := withOwner(state, func(owner *runtimeStateOwner) committedMove {
			if committed := owner.committed(); committed != nil {
				return committedMove{operation: committed.Moves.GetShared(id), present: true}
			}
			return committedMove{}
		})
		operation := committed.operation
		if !committed.present {
			operation, err = spawnBlockingJoin(ctx, "load quota Move", func() (*core.MoveOperation, error) {
				return store.LoadMoveOperation(id)
			})
			if err != nil {
				return nil, err
			}
		}
		if operation != nil && operation.QuotaStopReason != nil &&
			operation.SourceProfileID == fallback.ProfileID &&
			operation.QuotaCompletedCommandID != nil && *operation.QuotaCompletedCommandID == fallback.CompletedCommandID {
			if operation.IsActive() || operation.AwaitsWorkerReload() {
				return nil, fmt.Errorf("quota Move %s is still awaiting recovery", operation.OperationID)
			}
			if operation.Phase == core.MovePhaseFailed || operation.Phase == core.MovePhaseCancelled {
				destination := "unknown"
				if operation.Selection.ProfileID != nil {
					destination = *operation.Selection.ProfileID
				}
				moveError := "Move was cancelled"
				if operation.Error != nil {
					moveError = *operation.Error
				}
				failure := l10n.Msg("The automatic switch to profile %s after the quota stop failed: %s.",
					destination, publicQuotaFailure(errors.New(moveError), operation.OperationID))
				appendNotice(&fallback, failure)
				if child {
					appendNotice(&fallback, childQuotaFallbackAdvice(childKind))
				}
				return planWait{value: fallback}, nil
			}
		}
		protocol := uint32(0)
		if operational.RelayProtocolVersion != nil {
			protocol = *operational.RelayProtocolVersion
		}
		if err := controller.EnsureWorkerSupportsInPlaceMove(id, harness, protocol, core.MovePurposeQuotaRetry); err != nil {
			// The refusal is a worded error, which the notice words with it.
			appendNotice(&fallback, l10n.Msg("%s", err))
			if child {
				appendNotice(&fallback, childQuotaFallbackAdvice(childKind))
			}
			return planWait{value: fallback}, nil
		}
		if model != nil {
			moved, err := prepareQuotaMovePlan(ctx, state, id, turn, harness, *model, &fallback, quotaMoveShape{
				child: child, childKind: childKind, ownedChild: ownedChild,
			}, reset, nowMs, effective.Effort)
			if err != nil {
				return nil, err
			}
			if moved != nil {
				return moved, nil
			}
		} else {
			slog.Warn("quota Move skipped: session model is unknown", "session_id", id)
			appendNotice(&fallback, l10n.Msg("Automatic Move was skipped because the session's current model is unknown."))
		}
	}
	if child {
		appendNotice(&fallback, childQuotaFallbackAdvice(childKind))
	}
	return planWait{value: fallback}, nil
}

// answerWithRecoveryOff turns a child's fallback into the no-retry answer
// recorded while quota recovery is off.
func answerWithRecoveryOff(fallback *core.QuotaRecovery, kind *core.SubagentKind) {
	fallback.ResetAtMs = nil
	fallback.RetryAtMs = nil
	appendNotice(fallback, l10n.Msg("Automatic quota recovery is off."))
	appendNotice(fallback, childQuotaFallbackAdvice(kind))
}

func childQuotaFallbackAdvice(kind *core.SubagentKind) l10n.Message {
	if kind != nil && *kind == core.SubagentKindOracle {
		return l10n.Msg("Ask the oracle again after quota resets.")
	}
	return l10n.Msg("Start a new sub-agent or send again after quota resets.")
}

// localResetOptional is `reset_ms.and_then(local_reset)`.
func localResetOptional(resetMs *int64) (string, bool) {
	if resetMs == nil {
		return "", false
	}
	return localReset(*resetMs)
}

func preparationRefused(notice *core.QuotaRecovery, session string, profile string, errorArg error, reference string) {
	slog.Info("quota Move preparation refused", "session_id", session, "profile_id", profile, "reference", reference, "error", errorArg.Error())
	appendNotice(notice, l10n.Msg("Automatic Move to profile %s was refused: %s.", profile, publicQuotaFailure(errorArg, reference)))
}

// The worker checks this limit on the English notice in SetQuotaRecovery.
const noticeBytes = 4096

// setNotice is the one writer of a recovery's notice: its words cut to the
// worker's limit, and Notice their English, so a reader that words them never
// shows other text than the English says.
func setNotice(r *core.QuotaRecovery, words l10n.Message) {
	words = words.Within(noticeBytes, l10n.Msg("…"))
	r.Words, r.Notice = &words, words.English()
}

// appendNotice adds a whole sentence to a recovery's notice. A recovery
// setNotice did not write keeps its English notice as the first sentence.
func appendNotice(r *core.QuotaRecovery, sentence l10n.Message) {
	if r.Words == nil {
		if r.Notice == "" {
			setNotice(r, sentence)
			return
		}
		existing := l10n.Msg("%s", r.Notice)
		r.Words = &existing
	}
	setNotice(r, l10n.Msg("%s %s", *r.Words, sentence))
}

func cursor(view *client.ManagedSessionView) (core.RelayCursor, error) {
	if view.Snapshot == nil {
		return core.RelayCursor{}, errors.New("missing relay snapshot")
	}
	operational := view.Snapshot.Operational.Get()
	return core.RelayCursor{Ordinal: operational.LatestOrdinal, Digest: operational.LatestDigest}, nil
}

type schedule struct {
	commandID string
	command   core.RelayCommand
	state     scheduleState
}

type scheduleState int

const (
	scheduleStateUnconfirmed scheduleState = iota
	scheduleStateAccepted
	scheduleStateFinished
)

func unanswered(env *environment, id string) bool {
	schedules := env.schedules.Lock()
	defer env.schedules.Unlock()
	saved, found := (*schedules)[id]
	return found && saved.state != scheduleStateFinished
}

func finished(env *environment, id string, view *client.ManagedSessionView) bool {
	idForTurn, ok := waitCommandID(view)
	if !ok {
		return false
	}
	schedules := env.schedules.Lock()
	defer env.schedules.Unlock()
	saved, found := (*schedules)[id]
	return found && saved.state == scheduleStateFinished && saved.commandID == idForTurn
}

func waitCommandID(view *client.ManagedSessionView) (string, bool) {
	if view.Snapshot == nil {
		return "", false
	}
	turn, ok := continuationEndedTurn(view.Snapshot)
	if !ok {
		return "", false
	}
	return fmt.Sprintf("quota-schedule-%d", turn.CompletedOrdinal), true
}

func admit(env *environment, id string) (*core.RecoveryAttempt, error) {
	attempt, refusal := env.sessionGate.TryStart(id, core.BackgroundWorkQuotaScheduling)
	if refusal != nil {
		holders := refusal.EnglishHolders()
		slog.Info("quota scheduling deferred", "session_id", id, "holders", debugStringList(holders))
		return nil, fmt.Errorf("quota scheduling deferred by %s", strings.Join(holders, ", "))
	}
	return attempt, nil
}

// debugStringList is `{:?}` of a `Vec<String>`.
func debugStringList(values []string) string {
	quoted := make([]string, len(values))
	for i, value := range values {
		quoted[i] = core.RustDebugString(value)
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

func invalidRequest(errorArg error) bool {
	var refusal sessionruntime.SubmitRefusalCode
	return errors.As(errorArg, &refusal) && refusal.Code == core.RelayErrorCodeInvalidRequest
}

func sameWaitFrontier(env *environment, id string, view *client.ManagedSessionView, current *client.ManagedSessionView, recovery *core.QuotaRecovery) bool {
	if !quotaSchedulable(current) {
		return false
	}
	if profile, ok := env.profile(id); !ok || profile != recovery.ProfileID {
		return false
	}
	continuation := current.Snapshot.Operational.Get().Continuation
	return equalOptions(continuation.UserCommandID, &recovery.UserCommandID) &&
		equalOptions(continuation.CompletedCommandID, &recovery.CompletedCommandID) &&
		equalOptions(optionalEvidenceOrdinal(current), optionalEvidenceOrdinal(view))
}

func wait(ctx context.Context, env *environment, id string, view *client.ManagedSessionView, recovery *core.QuotaRecovery) (*client.ManagedSessionView, error) {
	admission, err := admit(env, id)
	if err != nil {
		return nil, err
	}
	defer admission.Release()
	handle, err := env.control.WaitForSession(ctx, id, 5*time.Second)
	if err != nil {
		return nil, err
	}
	current := handle.CurrentView()
	var scheduled schedule
	schedules := env.schedules.Lock()
	previous, hasPrevious := (*schedules)[id]
	env.schedules.Unlock()
	if hasPrevious && previous.state != scheduleStateFinished {
		scheduled = previous
	} else {
		if recovery == nil {
			return nil, errors.New("no unanswered quota Wait")
		}
		if finished(env, id, view) {
			return &current, nil
		}
		if current.Snapshot == nil {
			return nil, errors.New("missing quota snapshot")
		}
		c := &current.Snapshot.Operational.Get().Continuation
		if c.QuotaRecovery != nil && c.QuotaRecovery.CompletedCommandID == recovery.CompletedCommandID {
			return &current, nil
		}
		if !(env.claim(id).answers() && sameWaitFrontier(env, id, view, &current, recovery)) {
			return nil, errors.New("quota evidence changed during refresh")
		}
		commandID, ok := waitCommandID(view)
		if !ok {
			return nil, errors.New("missing quota completion")
		}
		expected, err := cursor(&current)
		if err != nil {
			return nil, err
		}
		recorded := *recovery
		scheduled = schedule{
			commandID: commandID,
			command:   core.RelayCommandSetQuotaRecovery{Expected: expected, Recovery: &recorded},
			state:     scheduleStateUnconfirmed,
		}
	}
	remember := func() {
		held := env.schedules.Lock()
		(*held)[id] = scheduled
		env.schedules.Unlock()
	}
	if admission.Cancelled() {
		return nil, errors.New("quota scheduling preempted")
	}
	if scheduled.state == scheduleStateUnconfirmed {
		// Keep the exact request until the worker acknowledges or refuses it.
		remember()
		_, err := handle.Submit(ctx, scheduled.commandID, scheduled.command)
		var refused client.Refused
		switch {
		case err == nil:
			scheduled.state = scheduleStateAccepted
			remember()
		case invalidRequest(err):
			slog.Warn("quota command ID explicitly refused; completion will not be resubmitted",
				"session_id", id, "command_id", scheduled.commandID, "error", err.Error())
			scheduled.state = scheduleStateFinished
			remember()
		case errors.As(err, &refused):
			slog.Info("quota Wait refused by worker", "session_id", id, "command_id", scheduled.commandID, "error", err.Error())
			held := env.schedules.Lock()
			delete(*held, id)
			env.schedules.Unlock()
			currentView := handle.CurrentView()
			if commandID, ok := waitCommandID(&currentView); !ok || commandID != scheduled.commandID {
				return &currentView, nil
			}
			return nil, err
		default:
			return nil, err
		}
	}
	if scheduled.state == scheduleStateAccepted {
		if err := handle.SyncNow(ctx); err != nil {
			return nil, err
		}
		scheduled.state = scheduleStateFinished
		remember()
	}
	if admission.Cancelled() {
		return nil, errors.New("quota scheduling preempted")
	}
	latest := handle.CurrentView()
	return &latest, nil
}

// quotaSchedule takes ownership of work and releases it when it is done with
// it: at the end of a Wait, or by handing it to the Move that needs it.
func quotaSchedule(ctx context.Context, env *environment, id string, view client.ManagedSessionView, plan plan, gate *core.Gate, work *core.UpgradeWork) (*client.ManagedSessionView, error) {
	handedOver := false
	defer func() {
		if !handedOver {
			work.Release()
		}
	}()
	var fallback core.QuotaRecovery
	switch planned := plan.(type) {
	case planWait:
		fallback = planned.value
	case planMove:
		fallback = planned.fallback
		destination, reason, reservation := planned.destination, planned.reason, planned.reservation
		handle, err := env.control.FindSession(ctx, id)
		if err != nil {
			reservation.Release()
			return nil, err
		}
		if handle != nil {
			current := handle.CurrentView()
			if current.Connected && current.Snapshot != nil &&
				slices.ContainsFunc(current.Snapshot.Operational.Get().RecordedHandbacks, func(handback core.SubagentHandback) bool {
					return handback.Answers(fallback.CompletedCommandID)
				}) {
				reservation.Release()
				fallback.ResetAtMs = nil
				fallback.RetryAtMs = nil
				return wait(ctx, env, id, &current, &fallback)
			}
		}
		continuation := core.QuotaMoveContinuationPrompt
		if view.Snapshot != nil && goalResumesAfterQuota(view.Snapshot.Operational.Get()) {
			continuation = core.QuotaMoveContinuationResumeGoal
		}
		reference := planned.request.Preparation.OperationID
		if work == nil {
			reservation.Release()
			return nil, errors.New("missing quota admission")
		}
		handedOver = true
		result, moveErr := env.startQuotaMove(ctx, *planned.request, reason, continuation, work)
		var recovery *string
		var failure error
		switch {
		case moveErr == nil && result.Outcome == "completed":
			if reservation != nil {
				session := id
				reservation.Commit(&session)
			}
			return nil, nil
		case moveErr == nil && result.Outcome == controller.QuotaMoveDeferred:
			reservation.Release()
			return nil, controller.ErrQuotaMoveBusy
		case moveErr == nil && result.Outcome == "interrupted":
			reservation.Release()
			slog.Info("quota Move source stop is awaiting recovery", "session_id", id, "reference", reference)
			return nil, fmt.Errorf("quota Move %s is awaiting recovery", reference)
		case moveErr == nil:
			failure = fmt.Errorf("Move %s: %s", result.Outcome, debugOptionalString(result.Error))
			recovery = result.Recovery
		default:
			failure = moveErr
		}
		reservation.Release()
		if errors.Is(moveErr, errAutomaticQuotaRecoveryDisabled) {
			// Recovery was turned off before Move admission: an expected
			// outcome, answered without a retry.
			fallback.RetryAtMs = nil
			if planned.childKind != nil {
				answerWithRecoveryOff(&fallback, planned.childKind)
			} else {
				appendNotice(&fallback, l10n.Msg("Automatic quota recovery is off."))
			}
		} else {
			slog.Warn("quota Move did not complete", "session_id", id, "profile_id", destination, "reference", reference, "error", failure.Error())
			words := l10n.Msg("The automatic switch to profile %s after the quota stop failed: %s.", destination, publicQuotaFailure(failure, reference))
			if recovery != nil {
				// The Move's own recovery advice is an English sentence.
				words = l10n.Msg("The automatic switch to profile %s after the quota stop failed: %s. %s", destination, publicQuotaFailure(failure, reference), *recovery)
			}
			if env.childSwitchRuntime != nil {
				env.childSwitchRuntime.pushNoticeMsg(id, words)
			}
			appendNotice(&fallback, words)
			if planned.childKind != nil {
				appendNotice(&fallback, childQuotaFallbackAdvice(planned.childKind))
			}
		}
		waited, waitErr := func() (*client.ManagedSessionView, error) {
			admission, err := gate.EnterUnlessDraining("quota Wait")
			if err != nil {
				return nil, err
			}
			defer admission.Release()
			recorded := fallback
			return wait(ctx, env, id, &view, &recorded)
		}()
		// Retry an unanswered exchange, transient refusal/draining, or
		// temporary worker disconnect; stop only once the session leaves
		// the source profile or a connected snapshot shows the turn changed.
		if waitErr != nil && !unanswered(env, id) {
			sourceMovedOn := false
			if profile, ok := env.profile(id); !ok || profile != fallback.ProfileID {
				sourceMovedOn = true
			} else if found, err := env.control.FindSession(ctx, id); err == nil && found != nil {
				current := found.CurrentView()
				sourceMovedOn = current.Connected && !sameWaitFrontier(env, id, &view, &current, &fallback)
			}
			if sourceMovedOn {
				slog.Info("could not record quota Wait after Move", "session_id", id, "reference", reference, "error", waitErr.Error())
				return nil, nil
			}
		}
		return waited, waitErr
	case planObsolete, planPending:
		panic("quota plan is not ready for submission")
	default:
		panic(fmt.Sprintf("unclassified quota plan %T", planned))
	}
	return wait(ctx, env, id, &view, &fallback)
}

// debugOptionalString is `{:?}` of an `Option<String>`.
func debugOptionalString(value *string) string {
	if value == nil {
		return "None"
	}
	return "Some(" + core.RustDebugString(*value) + ")"
}

func resume(ctx context.Context, env *environment, id string, view *client.ManagedSessionView, clearArg bool) (*client.ManagedSessionView, error) {
	admission, err := admit(env, id)
	if err != nil {
		return nil, err
	}
	defer admission.Release()
	handle, err := env.control.WaitForSession(ctx, id, 5*time.Second)
	if err != nil {
		return nil, err
	}
	current := handle.CurrentView()
	var recovery *core.QuotaRecovery
	if current.Snapshot != nil {
		recovery = current.Snapshot.Operational.Get().Continuation.QuotaRecovery
	}
	if recovery == nil {
		return nil, errors.New("quota recovery was cancelled")
	}
	var viewRecovery *core.QuotaRecovery
	if view.Snapshot != nil {
		viewRecovery = view.Snapshot.Operational.Get().Continuation.QuotaRecovery
	}
	if viewRecovery == nil || !reflect.DeepEqual(*viewRecovery, *recovery) {
		return nil, errors.New("quota recovery changed")
	}
	turn, found := continuationEndedTurn(current.Snapshot)
	if !found {
		return nil, errors.New("missing blocked turn")
	}
	ordinal := turn.CompletedOrdinal
	var commandID string
	var command core.RelayCommand
	if clearArg {
		expected, err := cursor(&current)
		if err != nil {
			return nil, err
		}
		commandID = fmt.Sprintf("quota-cancel-%d", ordinal)
		command = core.RelayCommandSetQuotaRecovery{Expected: expected}
	} else {
		profile, hasProfile := env.profile(id)
		if !(env.claim(id) == claimAllowed && quotaResumable(&current) && hasProfile && profile == recovery.ProfileID) {
			return nil, errors.New("quota recovery no longer allowed")
		}
		// Older workers would take the command for a user's plain resume.
		if goalResumesAfterQuota(current.Snapshot.Operational.Get()) {
			// Restarting the goal restarts its own loop; a continuation
			// prompt would get one turn and leave the goal stopped.
			commandID = fmt.Sprintf("%s%d", core.QuotaGoalResumePrefix, ordinal)
			command = core.RelayCommandGoalControl{Action: core.GoalControlActionResume}
		} else {
			expected, err := cursor(&current)
			if err != nil {
				return nil, err
			}
			commandID = core.GeneratedPromptQuotaRetry.CommandID(ordinal)
			command = core.RelayCommandResumeAfterQuota{Expected: expected, CompletedCommandID: recovery.CompletedCommandID}
		}
	}
	if admission.Cancelled() {
		return nil, errors.New("quota continuation preempted")
	}
	if _, err := handle.Submit(ctx, commandID, command); err != nil {
		return nil, err
	}
	if err := handle.SyncNow(ctx); err != nil {
		return nil, err
	}
	latest := handle.CurrentView()
	return &latest, nil
}

// quotaMoveShape is what kind of session a quota Move is for.
type quotaMoveShape struct {
	child      bool
	childKind  *core.SubagentKind
	ownedChild bool
}

// prepareQuotaMovePlan is the last stage of `prepare`: it looks for another
// profile of the harness that can take the session over, and returns the
// Move plan for the first one that agrees. A nil plan means none did and
// `fallback`'s notice says why.
func prepareQuotaMovePlan(ctx context.Context, state *RuntimeState, id string, turn endedTurn, harness core.HarnessKind, model string, fallback *core.QuotaRecovery, shape quotaMoveShape, reset *int64, nowMs int64, efforts ...*string) (plan, error) {
	source := fallback.ProfileID
	// The reason reads after "because" in the destination's notice.
	reason := fmt.Sprintf("the quota for profile %s has no known reset time", source)
	if resetMs, ok := scaleSeconds(reset); ok {
		if text, ok := localReset(resetMs); ok {
			reason = fmt.Sprintf("the quota for profile %s resets at %s", source, text)
			if resetMs-nowMs > 5*time.Hour.Milliseconds() {
				reason += ", more than five hours away"
			}
		}
	}
	var effort *string
	if len(efforts) > 0 {
		effort = efforts[0]
	}
	drawn, err := planAutomaticMove(ctx, state, automaticMoveSource{
		id: id, profile: source, harness: harness, model: model, effort: effort, shape: shape, nowMs: nowMs,
	}, automaticMovePreparation{
		prepare: func(ctx context.Context, destination string) (core.MoveSessionRequest, error) {
			return state.prepareQuotaMove(ctx, id, destination, fallback)
		},
		// The source blocks every destination. Leave the assessment unanswered.
		stops: func(err error) bool { return errors.Is(err, controller.ErrQuotaMoveBusy) },
		refused: func(destination string, err error) {
			preparationRefused(fallback, id, destination, err, fmt.Sprintf("quota-move-prepare-%s-%d", id, turn.CompletedOrdinal))
		},
	})
	if err != nil {
		return nil, err
	}
	if !drawn.available {
		return nil, nil
	}
	if drawn.move != nil {
		return planMove{
			request:     &drawn.move.request,
			destination: drawn.move.destination,
			reservation: drawn.move.reservation,
			reason:      reason,
			fallback:    *fallback,
			childKind:   shape.childKind,
		}, nil
	}
	if !drawn.refused {
		appendNotice(fallback, l10n.Msg("No other enabled profile of this harness with quota or paid credits left can take over this session with model %s.", model))
	}
	return nil, nil
}

// automaticMoveSource is the session an automatic Move takes to another
// profile of its harness.
type automaticMoveSource struct {
	id      string
	profile string
	harness core.HarnessKind
	model   string
	effort  *string
	shape   quotaMoveShape
	nowMs   int64
}

// automaticMovePreparation is how one automatic Move's cause prepares the
// Move to a drawn destination.
type automaticMovePreparation struct {
	prepare func(ctx context.Context, destination string) (core.MoveSessionRequest, error)
	// stops says a refusal is the source's own: no destination can do better.
	stops func(error) bool
	// refused hears each destination whose preparation was refused.
	refused func(destination string, err error)
}

// automaticMove is a destination drawn, reserved and prepared. The caller
// commits or releases the reservation.
type automaticMove struct {
	request     core.MoveSessionRequest
	destination string
	reservation *accounts.PlacementReservation
}

// automaticMoveDraw is what planAutomaticMove found. available is false when
// the candidates could not be read at all; noneOffered says they were read
// and every profile is unavailable (an answer about the pool, so also
// available is false); refused says some destination was drawn and its
// preparation refused. incomplete says a candidate other than the source was
// left out because its model discovery failed for a reason that may pass: the
// pool read is not the whole pool, so an empty or fully refused draw is no
// finding about it.
type automaticMoveDraw struct {
	available   bool
	noneOffered bool
	refused     bool
	incomplete  bool
	move        *automaticMove
}

// planAutomaticMove is the one planner of the automatic Moves (quota stop and
// expired login): the destinations that can continue the session natively
// with its harness and model and are healthy and not refused, drawn by the
// quota scheduler for the session's placement, category, reviewer choice and
// effort, and the first whose Move the cause's preparation accepts.
func planAutomaticMove(ctx context.Context, state *RuntimeState, source automaticMoveSource, preparation automaticMovePreparation) (automaticMoveDraw, error) {
	id, harness, model, shape, nowMs := source.id, source.harness, source.model, source.shape, source.nowMs
	var candidates []accounts.SubagentCandidate
	var haveCandidates, incomplete bool
	// discoveryFailed says a candidate other than the session's own profile
	// has no discovery yet; the source is never a destination.
	discoveryFailed := func(unavailable []accounts.UnavailableProfile) bool {
		return slices.ContainsFunc(unavailable, func(profile accounts.UnavailableProfile) bool {
			return profile.DiscoveryFailed && profile.ProfileID != source.profile
		})
	}
	if backend := state.quotaReportBackend(); backend != nil {
		offered, err := backend.SessionProfileCandidates(ctx, server.CandidateHost{SessionID: id}, server.SessionProfileFilter{Harnesses: []core.HarnessKind{harness}})
		var none *server.NoAvailableProfilesError
		switch {
		case err == nil:
			candidates, haveCandidates = offered.Offered, true
			incomplete = discoveryFailed(offered.Unavailable)
		case errors.As(err, &none):
			slog.Warn("automatic Move candidates unavailable", "session_id", id, "error", err.Error())
			return automaticMoveDraw{noneOffered: true, incomplete: discoveryFailed(none.Unavailable)}, nil
		default:
			slog.Warn("automatic Move candidates unavailable", "session_id", id, "error", err.Error())
		}
	}
	if !haveCandidates {
		return automaticMoveDraw{}, nil
	}
	config := withOwner(state, func(owner *runtimeStateOwner) core.Config { return owner.controller().Config })
	placement := accounts.PlacementTopLevel
	switch {
	case shape.ownedChild:
		placement = accounts.PlacementOrchestrator
	case shape.child:
		placement = accounts.PlacementChild
	}
	var childRecord *core.SubagentRecord
	if shape.child {
		childRecord = withOwner(state, func(owner *runtimeStateOwner) *core.SubagentRecord {
			if record, found := owner.controller().State.Subagents.Get(id); found {
				return &core.SubagentRecord{Kind: record.Kind, ParentSessionID: record.ParentSessionID, RequestKey: record.RequestKey, TaskType: record.TaskType, Effort: record.Effort}
			}
			return nil
		})
	}
	if childRecord != nil && childRecord.Kind == core.SubagentKindReviewer {
		type loadedChild struct {
			record *core.SubagentRecord
			err    error
		}
		loaded, err := core.SpawnBlockingIn(ctx, func() loadedChild { record, err := store.LoadSubagent(id); return loadedChild{record, err} }).Join(ctx)
		if err != nil {
			slog.Warn("quota Move child lookup task failed", "session_id", id, "error", err)
		} else if loaded.err != nil {
			slog.Warn("quota Move child lookup failed", "session_id", id, "error", loaded.err)
		} else if loaded.record != nil {
			childRecord.ReviewerLaunch = loaded.record.ReviewerLaunch
		}
	}
	moveEffort := source.effort
	if moveEffort == nil && childRecord != nil {
		moveEffort = childRecord.Effort
	}
	var reviewerChoice *core.SubagentChoice
	var category string
	switch {
	case shape.ownedChild:
		category = "orchestrator"
	case shape.child:
		switch {
		case childRecord != nil && childRecord.Kind == core.SubagentKindOracle:
			category = "oracle"
		case childRecord != nil && childRecord.Kind == core.SubagentKindReviewer:
			category = "reviewer"
			if (childRecord.ReviewerLaunch != nil && childRecord.ReviewerLaunch.Role == core.ReviewChildRoleBriefWriter) || (childRecord.TaskType != nil && strings.TrimSpace(*childRecord.TaskType) == "brief_writer") {
				category = "brief_writer"
			} else {
				settings, brief := quotaMoveReviewSettings(ctx, id, childRecord)
				if brief {
					category = "brief_writer"
				} else if settings != nil && settings.RequestedChoice != nil {
					c := settings.RequestedChoice.Clone()
					reviewerChoice = &c
				} else if childRecord.TaskType == nil && childRecord.ReviewerLaunch == nil && func() bool {
					c, ok := storedChildCategory(ctx, id)
					return ok && strings.TrimSpace(c) == "brief_writer"
				}() {
					category = "brief_writer"
				} else {
					reviewerChoice = inferQuotaMoveReviewerChoice(config.Review.Reviewers, harness, model, moveEffort, candidates)
				}
			}
		default:
			// Preserve the child's registered accounting category
			// (`subtle` vs `straightforward`) so the reserve check
			// classifies this Move correctly.
			category = "straightforward"
			if stored, ok := storedChildCategory(ctx, id); ok {
				if trimmed := strings.TrimSpace(stored); trimmed != "" {
					category = trimmed
				}
			}
		}
	default:
		category = "primary"
	}
	powerRanking := state.powerRanking.Snapshot()
	draw := automaticMoveDraw{available: true, incomplete: incomplete}
	remaining := wrapDestinations(eligibleDestinations(&config, source.profile, harness, model, candidates, nowMs/1000), model, moveEffort)
	for len(remaining) > 0 {
		reservation, err := accounts.DrawAndReserveForSession(state.quotaTelemetry, &remaining, placement, &category, nil, &powerRanking, nowMs/1000, id, reviewerChoice)
		if err != nil {
			return automaticMoveDraw{}, err
		}
		if reservation == nil {
			break
		}
		candidate := remaining[0].candidate
		remaining = remaining[1:]
		request, err := preparation.prepare(ctx, candidate.ProfileID)
		if err == nil {
			draw.move = &automaticMove{request: request, destination: candidate.ProfileID, reservation: reservation}
			return draw, nil
		}
		reservation.Release()
		if preparation.stops(err) {
			return automaticMoveDraw{}, err
		}
		draw.refused = true
		preparation.refused(candidate.ProfileID, err)
	}
	return draw, nil
}

// scaleSeconds is `reset.and_then(|s| s.checked_mul(1000))`.
func scaleSeconds(reset *int64) (int64, bool) {
	if reset == nil {
		return 0, false
	}
	return checkedMulInt64(*reset, 1000)
}

// quotaMoveReviewSettings reads the persisted registration without blocking the owner.
func quotaMoveReviewSettings(ctx context.Context, id string, child *core.SubagentRecord) (*core.ResolvedReviewSettings, bool) {
	if child.ParentSessionID == "" {
		return nil, false
	}
	type loaded struct {
		state *core.TurnReviewState
		err   error
	}
	read, err := core.SpawnBlockingIn(ctx, func() loaded { state, err := store.TurnReviewState(child.ParentSessionID); return loaded{&state, err} }).Join(ctx)
	if err != nil {
		slog.Warn("quota Move review lookup task failed", "session_id", id, "error", err)
		return nil, false
	}
	if read.err != nil {
		slog.Warn("quota Move review lookup failed", "session_id", id, "error", read.err)
		return nil, false
	}
	if read.state == nil {
		return nil, false
	}
	for _, review := range read.state.OpenReviews {
		group := review.ActiveGroup
		if group == nil {
			continue
		}
		idx := 0
		for _, reg := range group.Registrations {
			brief := reg.Role == core.BriefWriterRole
			matched := (reg.ChildSessionID != nil && *reg.ChildSessionID == id) || (child.RequestKey != "" && reg.RequestKey == child.RequestKey)
			if matched {
				if brief {
					return group.BriefWriter, true
				}
				if idx < len(group.Reviewers) {
					return &group.Reviewers[idx], false
				}
				return nil, false
			}
			if !brief {
				idx++
			}
		}
	}
	return nil, false
}

func inferQuotaMoveReviewerChoice(choices []core.SubagentChoice, harness core.HarnessKind, model string, effort *string, candidates []accounts.SubagentCandidate) *core.SubagentChoice {
	var models []core.SessionConfigChoice
	for _, candidate := range candidates {
		if candidate.Harness == harness {
			models = append(models, candidate.Choices.Models...)
		}
	}
	identity := func(s string) string {
		if len(models) == 0 {
			return core.NormalizeModel(s)
		}
		return core.ModelID(models, s)
	}
	target := identity(model)
	unique := make(map[accounts.ReviewerLegKey]core.SubagentChoice)
	for _, choice := range choices {
		if choice.Harness != nil && *choice.Harness != harness {
			continue
		}
		if choice.Effort != nil && effort != nil && !strings.EqualFold(strings.TrimSpace(*choice.Effort), strings.TrimSpace(*effort)) {
			continue
		}
		if identity(choice.Model) != target {
			continue
		}
		unique[accounts.NewReviewerLegKey(&choice)] = choice
	}
	if len(unique) != 1 {
		return nil
	}
	for _, choice := range unique {
		c := choice.Clone()
		return &c
	}
	return nil
}
