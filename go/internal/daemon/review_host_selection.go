// Port of mj-daemon/src/review_host/selection.rs.

// Resolve every reviewer through the daemon's shared profile candidate service.

package daemon

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// resolve chooses the reviewers of one session. Rust takes the handle by
// value; the Go environment holds it by pointer.
func resolve(ctx context.Context, handle *sessionruntime.ManagedSessionHandle, settings *core.ReviewConfig, backend server.SubagentBackend) ([]core.ResolvedReviewSettings, error) {
	loaded, err := joinBlocking(ctx, controller.ControllerLoad)
	if err != nil {
		return nil, err
	}
	controllerArg := loaded
	var review core.ReviewConfig
	if settings != nil {
		review = *settings
	} else {
		review = controllerArg.Config.Review
	}
	session := controllerArg.State.Sessions.GetShared(handle.SessionID)
	if session == nil {
		return nil, errors.New("review session is missing")
	}
	if session.Archived {
		return nil, errors.New("this session is archived")
	}
	choice, failed, ok := controllerArg.State.EffectiveReview(handle.SessionID)
	if !ok {
		return nil, fmt.Errorf("the review settings of session %s cannot be resolved: its parent is missing or the parent chain repeats", failed)
	}
	choices, autoconfigured, err := configuredChoices(ctx, server.CandidateHost{SessionID: handle.SessionID}, review, &controllerArg.Config, backend)
	if err != nil {
		return nil, err
	}
	if autoconfigured && choice != nil {
		if legacy, isLegacy := (*choice).(core.SessionReviewLegacy); isLegacy {
			choices = core.ApplyLegacyOverride(choices, legacy.Count, legacy.Model, legacy.Effort, review)
		}
	}
	var pinnedProfile *string
	var pinnedHarness core.HarnessKind
	if autoconfigured && review.Legacy != nil && review.Legacy.Profile != nil {
		if profile, enabled := controllerArg.Config.EnabledProfile(*review.Legacy.Profile); enabled {
			pinnedHarness = profile.Kind
			pinnedProfile = review.Legacy.Profile
		}
	}
	return resolveReviewers(ctx, server.CandidateHost{SessionID: handle.SessionID}, backend, choices, pinnedProfile, pinnedHarness, autoconfigured)
}

// resolveReviewers resolves each choice to a profile, reserving a placement
// for it. A choice that cannot be resolved ends the resolution, and the
// placements reserved for the choices before it go back: Rust drops the
// vector of them, and a Go slice has no drop. The one deferred release
// covers every exit that does not hand the reviewers on, a panic included.
func resolveReviewers(ctx context.Context, host server.CandidateHost, backend server.SubagentBackend, choices []core.SubagentChoice, pinnedProfile *string, pinnedHarness core.HarnessKind, autoconfigured bool) ([]core.ResolvedReviewSettings, error) {
	selections := make([]core.ResolvedReviewSettings, 0, len(choices))
	handedOn := false
	defer func() {
		if !handedOn {
			for index := range selections {
				selections[index].Reservation.Release()
			}
		}
	}()
	for _, choice := range choices {
		var selected server.SubagentSelection
		var selectErr error
		if pinnedProfile != nil {
			selected, selectErr = server.ResolvePinnedReviewerModelProfileSelection(ctx, backend, *pinnedProfile, pinnedHarness, choice.Model, choice.Effort)
		} else {
			selected, selectErr = server.ResolveReviewerChoiceProfileSelection(ctx, host, backend, choice, "reviewer")
		}
		if selectErr != nil {
			return nil, fmt.Errorf("reviewer model %s: %s", core.RustDebugString(choice.Model), apiFailureMessage(selectErr))
		}
		model := selected.Model
		requested := choice.Clone()
		selections = append(selections, core.ResolvedReviewSettings{
			RequestedChoice: &requested,
			Reservation:     core.NewReviewReservation(selected.Reservation),
			Profile:         selected.ProfileID,
			Harness:         core.CloneHarness(&selected.SelectedHarness),
			Main: core.ReviewModelSettings{
				Model:    &model,
				Effort:   selected.Effort,
				FastMode: false,
			},
			Autoconfigured: autoconfigured,
		})
	}
	handedOn = true
	return selections, nil
}

// apiFailureMessage is Rust's `ApiError::message`.
func apiFailureMessage(err error) string {
	var failure *server.ApiFailure
	if errors.As(err, &failure) {
		return failure.Message
	}
	return err.Error()
}

// Resolves one model choice, such as the brief writer's, to a profile the
// way every reviewer is resolved.
func resolveChoice(ctx context.Context, host server.CandidateHost, backend server.SubagentBackend, choice core.SubagentChoice) (core.ResolvedReviewSettings, error) {
	selected, err := server.ResolveReviewerChoiceProfileSelection(ctx, host, backend, choice, "brief_writer")
	if err != nil {
		return core.ResolvedReviewSettings{}, fmt.Errorf("model %s: %s", core.RustDebugString(choice.Model), apiFailureMessage(err))
	}
	model := selected.Model
	requested := choice.Clone()
	return core.ResolvedReviewSettings{
		RequestedChoice: &requested,
		Reservation:     core.NewReviewReservation(selected.Reservation),
		Profile:         selected.ProfileID,
		Harness:         core.CloneHarness(&selected.SelectedHarness),
		Main: core.ReviewModelSettings{
			Model:    &model,
			Effort:   selected.Effort,
			FastMode: false,
		},
		Autoconfigured: false,
	}, nil
}

func configuredChoices(ctx context.Context, host server.CandidateHost, settings core.ReviewConfig, config *core.Config, backend server.SubagentBackend) ([]core.SubagentChoice, bool, error) {
	autoconfigured := settings.IsLegacy()
	// Profiles automatic selection could not check, for the refusal below.
	var unavailableProfiles [][2]string
	var choices []core.SubagentChoice
	if autoconfigured {
		var pinned *string
		var pinnedHarness core.HarnessKind
		if settings.Legacy.Profile != nil {
			if profile, enabled := config.EnabledProfile(*settings.Legacy.Profile); enabled {
				pinned = settings.Legacy.Profile
				pinnedHarness = profile.Kind
			}
		}
		usagePriced := map[string]bool{}
		var available []accounts.AvailableProfile
		if pinned != nil {
			// Only the discovery's own deadline is a timeout; an error the
			// backend answers within it is the profile being unavailable.
			timed, cancel := context.WithTimeout(ctx, 30*time.Second)
			discovered, discoverErr := backend.ProfileConfig(timed, *pinned, nil, false)
			timedOut := timed.Err() != nil && ctx.Err() == nil
			cancel()
			if discoverErr != nil {
				if timedOut {
					return nil, false, fmt.Errorf("review profile %s did not become available within 30 seconds", core.RustDebugString(*pinned))
				}
				return nil, false, fmt.Errorf("review profile %s is unavailable: %s", core.RustDebugString(*pinned), strings.Join(core.ErrorChain(discoverErr), ": "))
			}
			available = []accounts.AvailableProfile{{ID: *pinned, Harness: pinnedHarness, Choices: discovered}}
		} else {
			ready, err := backend.ReviewerReadyCandidates(ctx, host, "", nil)
			if err != nil {
				return nil, false, err
			}
			usagePriced = accounts.UsagePricedProfiles(&ready)
			profiles := make([]core.AutoconfigureProfileModels, 0, len(ready.Offered))
			for _, candidate := range ready.Offered {
				profiles = append(profiles, core.AutoconfigureProfileModels{
					Harness: candidate.Harness, Models: candidate.Choices.Models, UsagePriced: usagePriced[candidate.ProfileID],
				})
			}
			candidates := ready
			noEfforts := func(core.HarnessKind, string) ([]core.SessionConfigChoice, bool) { return nil, false }
			if _, ok := core.Autoconfigure(core.ModelOffers(profiles), noEfforts); !ok {
				candidates, err = backend.ReviewerAutoconfigureCandidates(ctx, host)
				if err != nil {
					return nil, false, err
				}
			}
			for id := range accounts.UsagePricedProfiles(&candidates) {
				usagePriced[id] = true
			}
			unavailableProfiles = candidates.Unavailable
			for _, candidate := range candidates.Offered {
				available = append(available, accounts.AvailableProfile{ID: candidate.ProfileID, Harness: candidate.Harness, Choices: candidate.Choices})
			}
		}
		if pinned != nil {
			allEmpty := true
			for _, profile := range available {
				if profile.Choices.Model != nil || len(profile.Choices.Models) != 0 {
					allEmpty = false
					break
				}
			}
			if allEmpty {
				return nil, false, fmt.Errorf("review profile %s has no available reviewer model", core.RustDebugString(*pinned))
			}
		}
		choices, _, _ = accounts.UpgradeReviewers(ctx, settings.Legacy, available, usagePriced,
			func(ctx context.Context, profile, model string) (core.ProfileConfig, error) {
				return backend.ProfileConfig(ctx, profile, &model, false)
			})
	} else {
		choices = settings.Reviewers
	}
	if len(choices) == 0 {
		message := "No reviewers are configured; choose reviewers or press Autoconfigure in Settings › Code Review."
		if len(unavailableProfiles) != 0 {
			skipped := make([]string, 0, len(unavailableProfiles))
			for _, unavailable := range unavailableProfiles {
				skipped = append(skipped, fmt.Sprintf("%s (%s)", unavailable[0], unavailable[1]))
			}
			message += fmt.Sprintf(" Could not check: %s.", strings.Join(skipped, "; "))
		}
		return nil, false, errors.New(message)
	}
	return choices, autoconfigured, nil
}
