// Port of mj-accounts/src/review_selection.rs.

// Which reviewers a session gets, decided from the profiles on offer.

package accounts

import (
	"context"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// AvailableProfile is one profile on offer with its discovered choices
// (Rust: a `(String, ProfileConfig)` pair).
type AvailableProfile struct {
	ID      string
	Harness core.HarnessKind
	Choices core.ProfileConfig
}

// ReviewModelKey identifies one model within one harness's catalog.
type ReviewModelKey struct {
	Harness core.HarnessKind
	Model   string
}

// ReviewerProbe discovers a profile's choices with model selected. Rust:
// `Fn(String, String) -> Future<Output = anyhow::Result<ProfileConfig>>`,
// called as `probe(profile_id, model)`.
type ReviewerProbe func(ctx context.Context, profileID, model string) (core.ProfileConfig, error)

// UsagePricedProfiles is the profiles among candidates billed per use:
// their last quota report says so, or their harness implies it (OpenCode
// reports no allowance, so a profile on it has no subscription report). A
// profile whose billing neither decides counts as a subscription here; see
// UnclassifiedInDraft for callers that must not guess.
func UsagePricedProfiles(candidates *SubagentCandidates) map[string]bool {
	priced := map[string]bool{}
	for i := range candidates.Offered {
		candidate := &candidates.Offered[i]
		if candidate.Quota.Billing(candidate.Harness) == wiretypes.QuotaBillingUsage {
			priced[candidate.ProfileID] = true
		}
	}
	return priced
}

// UnclassifiedInDraft is the profiles in unclassified (billing not yet
// known) that offer a model in a family the legacy upgrade would draft from
// available. Empty when a pinned profile decides the reviewers without
// Autoconfigure.
func UnclassifiedInDraft(legacy *core.LegacyReview, available []AvailableProfile, usagePriced, unclassified map[string]bool) []string {
	if len(unclassified) == 0 || reviewPinnedProfile(legacy, available) != nil {
		return []string{}
	}
	profileModels := reviewProfileModels(available, usagePriced)
	offers := core.ModelOffers(profileModels)
	draft, ok := core.Autoconfigure(offers, func(core.HarnessKind, string) ([]core.SessionConfigChoice, bool) { return nil, false })
	if !ok {
		return []string{}
	}
	blocked := []string{}
	for index, profile := range available {
		if unclassified[profile.ID] && core.OffersDraftedFamily(profileModels[index], profileModels, draft.Reviewers) {
			blocked = append(blocked, profile.ID)
		}
	}
	return blocked
}

// reviewPinnedProfile is the available profile the legacy section names.
func reviewPinnedProfile(legacy *core.LegacyReview, available []AvailableProfile) *AvailableProfile {
	if legacy.Profile == nil {
		return nil
	}
	for i := range available {
		if available[i].ID == *legacy.Profile {
			return &available[i]
		}
	}
	return nil
}

func reviewProfileModels(available []AvailableProfile, usagePriced map[string]bool) []core.AutoconfigureProfileModels {
	profiles := make([]core.AutoconfigureProfileModels, 0, len(available))
	for _, profile := range available {
		profiles = append(profiles, core.AutoconfigureProfileModels{
			Harness:     profile.Harness,
			Models:      profile.Choices.Models,
			UsagePriced: usagePriced[profile.ID],
		})
	}
	return profiles
}

// reviewModelOffers is the offers of every available profile, flagged
// usage-priced or not.
func reviewModelOffers(available []AvailableProfile, usagePriced map[string]bool) []core.AutoconfigureModelOffer {
	return core.ModelOffers(reviewProfileModels(available, usagePriced))
}

func reviewHarnessModels(profiles []core.AutoconfigureProfileModels, harness core.HarnessKind) []core.SessionConfigChoice {
	var models []core.SessionConfigChoice
	for _, profile := range profiles {
		if profile.Harness == harness {
			models = append(models, profile.Models...)
		}
	}
	return models
}

// UpgradeReviewers is the reviewers a legacy `[review]` section upgrades
// to, whether their efforts are known, and the efforts it had to adjust.
func UpgradeReviewers(ctx context.Context, legacy *core.LegacyReview, available []AvailableProfile, usagePriced map[string]bool, probe ReviewerProbe) ([]core.SubagentChoice, bool, []core.EffortAdjustment) {
	if pinned := reviewPinnedProfile(legacy, available); pinned != nil {
		choices := &pinned.Choices
		var model string
		found := false
		if choices.Model != nil {
			model, found = *choices.Model, true
		} else if len(choices.Models) > 0 {
			model, found = choices.Models[0].Value, true
		}
		if found {
			var efforts []core.SessionConfigChoice
			known := false
			if choices.Model != nil && *choices.Model == model {
				efforts, known = slices.Clone(choices.Efforts), true
			} else {
				probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
				discovered, err := reviewRunProbe(probeCtx, probe, *legacy.Profile, model)
				cancel()
				if err == nil {
					efforts, known = discovered.Efforts, true
				}
			}
			var effort *string
			if legacy.Effort != nil {
				if !known {
					requested := *legacy.Effort
					effort = &requested
				} else if fallback, ok := core.FallbackEffort(*legacy.Effort, efforts); ok {
					effort = &fallback
				}
			}
			adjustments := []core.EffortAdjustment{}
			if legacy.Effort != nil && (effort == nil || *effort != *legacy.Effort) {
				adjustments = append(adjustments, core.EffortAdjustment{
					Harness:   core.CloneHarness(&pinned.Harness),
					Model:     model,
					Requested: *legacy.Effort,
					Used:      cloneOptionalString(effort),
				})
			}
			count := 2
			if legacy.Count != nil {
				count = *legacy.Count
			}
			count = min(max(count, 1), core.MaxReviewers)
			reviewers := make([]core.SubagentChoice, count)
			for index := range reviewers {
				reviewers[index] = core.SubagentChoice{Harness: core.CloneHarness(&pinned.Harness), Model: model, Effort: cloneOptionalString(effort)}
			}
			return reviewers, known, adjustments
		}
	}
	choices, known := AutoconfigureWithEfforts(ctx, available, usagePriced, probe)
	allKnown := true
	for _, modelKnown := range known {
		allKnown = allKnown && modelKnown
	}
	return choices.Reviewers, allKnown, choices.Adjusted
}

// cloneOptionalString is a copy of an optional string.
func cloneOptionalString(value *string) *string {
	if value == nil {
		return nil
	}
	copied := *value
	return &copied
}

// errReviewProbeTimedOut is a probe that did not answer before its
// deadline (Rust: tokio's Elapsed).
var errReviewProbeTimedOut = context.DeadlineExceeded

// reviewRunProbe runs probe until ctx ends. A probe that does not answer
// in time is abandoned, as Rust drops a timed-out future.
func reviewRunProbe(ctx context.Context, probe ReviewerProbe, profileID, model string) (core.ProfileConfig, error) {
	type outcome struct {
		choices core.ProfileConfig
		err     error
	}
	done := make(chan outcome, 1)
	go func() {
		choices, err := probe(ctx, profileID, model)
		done <- outcome{choices: choices, err: err}
	}()
	select {
	case result := <-done:
		return result.choices, result.err
	case <-ctx.Done():
		return core.ProfileConfig{}, errReviewProbeTimedOut
	}
}

// AutoconfigureWithEfforts computes the ordered legacy Auto preset using the
// same model and effort discovery for the daemon upgrade and the startup
// review fallback. The map records, per drafted model, whether its efforts
// are known.
func AutoconfigureWithEfforts(ctx context.Context, available []AvailableProfile, usagePriced map[string]bool, probe ReviewerProbe) (core.Autoconfigured, map[ReviewModelKey]bool) {
	profileModels := reviewProfileModels(available, usagePriced)
	offers := core.ModelOffers(profileModels)
	drafted, _ := core.Autoconfigure(offers, func(core.HarnessKind, string) ([]core.SessionConfigChoice, bool) { return nil, false })
	draft := drafted.Reviewers
	probeCtx, cancel := context.WithDeadline(ctx, time.Now().Add(10*time.Second))
	defer cancel()
	type pair struct {
		key     ReviewModelKey
		profile string
		offered *core.ProfileConfig
		value   string
	}
	models := []ReviewModelKey{}
	for _, choice := range draft {
		key := ReviewModelKey{Harness: *choice.Harness, Model: choice.Model}
		if !slices.Contains(models, key) {
			models = append(models, key)
		}
	}
	sort.Slice(models, func(i, j int) bool {
		return core.HarnessKindOrdinal(models[i].Harness) < core.HarnessKindOrdinal(models[j].Harness) ||
			(models[i].Harness == models[j].Harness && models[i].Model < models[j].Model)
	})
	pairs := []pair{}
	for _, key := range models {
		identity := core.ModelID(reviewHarnessModels(profileModels, key.Harness), key.Model)
		for index := range available {
			if available[index].Harness != key.Harness {
				continue
			}
			offered := &available[index].Choices
			if offer, ok := core.Offer(offered.Models, identity, key.Model); ok {
				pairs = append(pairs, pair{key: key, profile: available[index].ID, offered: offered, value: offer.Value})
			}
		}
	}
	type discovery struct {
		efforts []core.SessionConfigChoice
		known   bool
	}
	discovered := make([]discovery, len(pairs))
	var wait sync.WaitGroup
	for index, candidate := range pairs {
		wait.Go(func() {
			if candidate.offered.Model != nil && *candidate.offered.Model == candidate.value {
				discovered[index] = discovery{efforts: slices.Clone(candidate.offered.Efforts), known: true}
				return
			}
			choices, err := reviewRunProbe(probeCtx, probe, candidate.profile, candidate.value)
			switch {
			case err == errReviewProbeTimedOut && probeCtx.Err() != nil:
				slog.Warn("reviewer effort discovery timed out during legacy Auto configuration",
					"profile_id", candidate.profile, "harness", candidate.key.Harness, "model", candidate.key.Model)
			case err != nil:
				slog.Warn("reviewer effort discovery failed during legacy Auto configuration",
					"profile_id", candidate.profile, "harness", candidate.key.Harness, "model", candidate.key.Model, "error", err)
			case !slices.ContainsFunc(choices.Models, func(choice core.SessionConfigChoice) bool { return choice.Value == candidate.value }):
				slog.Warn("model-specific reviewer discovery omitted the requested model",
					"profile_id", candidate.profile, "harness", candidate.key.Harness, "model", candidate.key.Model)
			default:
				discovered[index] = discovery{efforts: choices.Efforts, known: true}
			}
		})
	}
	wait.Wait()
	efforts := map[ReviewModelKey][]core.SessionConfigChoice{}
	known := map[ReviewModelKey]bool{}
	for index, candidate := range pairs {
		if _, seen := known[candidate.key]; !seen {
			known[candidate.key] = true
		}
		result := discovered[index]
		if !result.known {
			known[candidate.key] = false
			continue
		}
		union := efforts[candidate.key]
		if union == nil {
			union = []core.SessionConfigChoice{}
		}
		for _, item := range result.efforts {
			if !slices.ContainsFunc(union, func(existing core.SessionConfigChoice) bool { return existing.Value == item.Value }) {
				union = append(union, item)
			}
		}
		efforts[candidate.key] = union
	}
	choices, _ := core.Autoconfigure(offers, func(harness core.HarnessKind, model string) ([]core.SessionConfigChoice, bool) {
		key := ReviewModelKey{Harness: harness, Model: model}
		offered, hasOffered := efforts[key]
		if known[key] {
			if !hasOffered {
				return []core.SessionConfigChoice{}, true
			}
			return slices.Clone(offered), true
		}
		if !hasOffered {
			return nil, false
		}
		for _, choice := range draft {
			if choice.Harness == nil || *choice.Harness != harness || choice.Model != model {
				continue
			}
			if choice.Effort == nil || !slices.ContainsFunc(offered, func(item core.SessionConfigChoice) bool { return item.Value == *choice.Effort }) {
				return nil, false
			}
		}
		return slices.Clone(offered), true
	})
	for _, adjustment := range choices.Adjusted {
		harness := core.HarnessKind("")
		if adjustment.Harness != nil {
			harness = *adjustment.Harness
		}
		slog.Warn("legacy reviewer preset effort adjusted",
			"harness", harness, "model", adjustment.Model, "requested", adjustment.Requested, "used", adjustment.Used)
	}
	for _, choice := range choices.Reviewers {
		if choice.Effort == nil {
			continue
		}
		key := ReviewModelKey{Harness: *choice.Harness, Model: choice.Model}
		if items, ok := efforts[key]; ok && slices.ContainsFunc(items, func(item core.SessionConfigChoice) bool { return item.Value == *choice.Effort }) {
			known[key] = true
		}
	}
	return choices, known
}

// PreemptedByLifecycle is whether a refusal only says another operation
// held the session: a lease refused the reviewer action, a lease taken
// meanwhile cancelled it, or the worker turned reviewer work away during a
// checkpoint or replacement (the recovery copy a finished turn starts, or an
// upgrade to the current build).
func PreemptedByLifecycle(reason string) bool {
	return strings.Contains(reason, "session is reserved for a lifecycle operation") ||
		strings.Contains(reason, "cancelled for session lifecycle change") ||
		strings.Contains(reason, "worker is reserved for checkpoint or replacement")
}
