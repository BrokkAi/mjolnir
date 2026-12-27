// Port of mj-server/src/server/api/options.rs.

package server

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// options is `GET /api/v1/options`: the launch verdicts and the user's saved
// default. The web new-session view trusts this answer after it saves or
// removes a bundle, so it reads the daemon's newest view.
func options(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	snapshot, err := currentViewerSnapshot(state)
	if err != nil {
		return nil, err
	}
	return JSONResponse(http.StatusOK, launchOptions(snapshot, state.preferencesPath)), nil
}

// launchOptions builds the launch options from one projection.
//
// Kept apart from the handler so the mapping is a pure function of the
// projection and the preferences path, which is what the contract tests
// exercise. Everything here comes from the viewer projection, which is already
// the controller's redacted answer to "what is configured"; this function
// must not reach past it into `Config`.
func launchOptions(snapshot *ViewerSnapshot, preferencesPath string) LaunchOptions {
	profiles := make([]LaunchProfile, 0, len(snapshot.Profiles))
	for _, profile := range snapshot.Profiles {
		profiles = append(profiles, LaunchProfile{ID: profile.ID, Harness: profile.HarnessKind})
	}
	launchTargets := make([]LaunchTarget, 0, len(snapshot.Targets))
	for i := range snapshot.Targets {
		launchTargets = append(launchTargets, launchTarget(&snapshot.Targets[i], snapshot.Capacity))
	}
	bundles := make([]LaunchBundle, 0, len(snapshot.Bundles))
	for _, bundle := range snapshot.Bundles {
		repositories := make([]LaunchRepository, 0, len(bundle.Repositories))
		for _, repository := range bundle.Repositories {
			repositories = append(repositories, LaunchRepository{
				ID:          repository.ID,
				Github:      repository.Github,
				Destination: repository.Destination,
			})
		}
		bundles = append(bundles, LaunchBundle{
			ID:                   bundle.ID,
			PrimaryRepository:    bundle.PrimaryRepository,
			Repositories:         repositories,
			DefaultContainerSize: bundle.DefaultContainerSize,
		})
	}
	hosts := make([]LaunchHost, 0, len(snapshot.Capacity))
	for _, host := range snapshot.Capacity {
		hosts = append(hosts, LaunchHost{
			ID:         host.ID,
			Label:      host.Label,
			Targets:    host.TargetIDs,
			Stale:      host.Stale,
			Refreshing: host.Refreshing,
			HasError:   host.HasError,
		})
	}
	return LaunchOptions{
		Revision:          snapshot.Revision,
		PrimaryConfigured: snapshot.PrimaryConfigured,
		Profiles:          profiles,
		Targets:           launchTargets,
		Bundles:           bundles,
		RecentBundles:     recentBundles(snapshot),
		Hosts:             hosts,
		Default:           savedDefault(preferencesPath),
	}
}

func recentBundles(snapshot *ViewerSnapshot) []RecentBundle {
	latest := make(map[string]int64)
	for row := range snapshot.Sessions.Iter() {
		if row.BundleID == "" {
			continue
		}
		var stamp int64
		if row.LastActivityAtMs != nil {
			stamp = *row.LastActivityAtMs
		} else if t, err := time.Parse(time.RFC3339Nano, row.UpdatedAt); err == nil {
			stamp = t.UnixMilli()
		}
		if prev, ok := latest[row.BundleID]; !ok || stamp > prev {
			latest[row.BundleID] = stamp
		}
	}
	if len(latest) == 0 {
		return nil
	}
	bundles := make([]RecentBundle, 0, len(latest))
	for id, stamp := range latest {
		bundles = append(bundles, RecentBundle{BundleID: id, LastActivityAtMs: stamp})
	}
	slices.SortFunc(bundles, func(a, b RecentBundle) int {
		if a.LastActivityAtMs != b.LastActivityAtMs {
			if b.LastActivityAtMs > a.LastActivityAtMs {
				return 1
			}
			return -1
		}
		return strings.Compare(a.BundleID, b.BundleID)
	})
	return bundles
}

func launchTarget(target *ViewerTarget, hosts []ViewerTargetCapacity) LaunchTarget {
	var host *string
	for _, candidate := range hosts {
		for _, id := range candidate.TargetIDs {
			if id == target.ID {
				label := candidate.Label
				host = &label
				break
			}
		}
		if host != nil {
			break
		}
	}
	var reason *string
	if missing, ok := target.Availability.MissingReason(); ok {
		reason = &missing
	}
	return LaunchTarget{
		ID:                        target.ID,
		Kind:                      target.Kind,
		RequiresProjectDirectory:  target.RequiresProjectDirectory,
		OffersAttachedDirectories: target.OffersAttachedDirectories,
		Availability:              launchAvailability(target.Availability),
		UnavailableReason:         reason,
		RuntimeMissing:            target.RuntimeMissing,
		DefaultCandidate:          target.DefaultCandidate,
		Host:                      host,
	}
}

func launchAvailability(verdict wiretypes.AvailabilityVerdict) LaunchAvailability {
	switch verdict.Kind {
	case wiretypes.AvailabilityVerdictAvailable:
		return LaunchAvailabilityReady
	case wiretypes.AvailabilityVerdictMissing:
		return LaunchAvailabilityUnavailable
	case wiretypes.AvailabilityVerdictUnknown:
		return LaunchAvailabilityUnknown
	default:
		panic(fmt.Sprintf("unclassified availability verdict %v", verdict.Kind))
	}
}

// savedDefault reads the pair the user saved as their default, which the
// first setup also becomes.
//
// A missing file is ordinary, and a damaged one is not worth failing a read
// the caller can otherwise use, so both answer nil with the cause recorded at
// debug level. Session creation resolves an omitted profile or target from the
// same value, so the pair a caller reads here is the pair it may leave
// unnamed.
func savedDefault(path string) *LaunchDefault {
	preferences, err := core.GoPreferencesLoad(path)
	if err != nil {
		slog.Debug("could not read fast-start preferences for launch options", "error", err.Error(), "path", path)
		return nil
	}
	if preferences.Default == nil {
		return nil
	}
	return &LaunchDefault{ProfileID: preferences.Default.ProfileID, TargetID: preferences.Default.TargetID}
}
