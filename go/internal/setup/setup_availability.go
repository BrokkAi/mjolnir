// Port of mj-setup/src/setup/availability.rs.

// What is there: the one check that decides which profiles and runtimes the
// session pickers offer.
//
// The dashboard runs this when it starts and whenever a new-session or
// resume picker opens, off its event loop. It adds what is new (a profile
// for an agent installed since the configuration was written, a runtime for
// an engine a machine newly runs) and reports, for everything configured,
// whether it is there. This computer is checked directly; each SSH machine
// with one SSH call unless the POSIX batch needs Windows confirmation.

package setup

import (
	"maps"
	"slices"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// What one availability check found and changed.
type AvailabilityReport struct {
	// Every configured profile, as it was checked.
	Profiles map[string]ProfileCheck
	// Target templates that stood while probing, including exact additions.
	Targets map[string]core.TargetTemplate
	// This computer's container engines, usable or not.
	Local []RuntimeProbe
	// What each SSH and EC2 machine can run.
	Machines []MachineProbe
	// The profiles this check added.
	AddedProfiles []string
	// The runtimes this check added, by machine.
	AddedRuntimes map[core.MachineID][]string
	// The machines this check recorded as Windows hosts, in id order.
	RecordedWindows []core.MachineID
}

// ProfileCheck is one entry of [AvailabilityReport.Profiles]: the profile as
// it was checked and what the check found at each launch site. Which sites
// count depends on the runtimes, which can change without another check, so
// MissingOn decides that when it is asked.
type ProfileCheck struct {
	Profile core.HarnessProfile
	Sites   []SiteCheck
}

// SiteCheck is the result at one launch site: nil Failure when the profile is
// ready there. The site's environment stays in the daemon's memory; it is
// compared, never reported.
type SiteCheck struct {
	Site    core.LaunchSite
	Failure *ProfilePresenceFailure
}

// Readiness detail for the local operator and an explanation safe to publish.
type ProfilePresenceFailure struct {
	Detail        string
	BrowserReason string
}

// CheckProfile asks whether the profile's configuration is ready
// (`HarnessProfile.EnsureReadyAt`), at every site in sessions and at each
// system with no target environment. Its login is not judged here: a check is
// reused while the profile is unchanged, and signing in changes no profile.
// Harness installation is not judged here either:
// every target receives its harness from Mjolnir's pinned managed runtime or
// from its container image, so a command on the controller's PATH is neither
// required nor evidence that the selected target can run the profile.
func CheckProfile(id string, profile core.HarnessProfile, sessions []core.SessionSite) ProfileCheck {
	check := ProfileCheck{Profile: profile}
	sites := []core.LaunchSite{core.ProfileOnlySite(core.SshHostOsPosix), core.ProfileOnlySite(core.SshHostOsWindows)}
	for _, session := range sessions {
		if !slices.ContainsFunc(sites, session.LaunchSite.Same) {
			sites = append(sites, session.LaunchSite)
		}
	}
	for _, site := range sites {
		result := SiteCheck{Site: site}
		if err := profile.EnsureReadyAt(id, site); err != nil {
			result.Failure = &ProfilePresenceFailure{
				Detail:        alternate(err),
				BrowserReason: l10n.F("%s failed its readiness check. Verify this profile in Settings › Profiles.", profile.Kind.DisplayName()),
			}
		}
		check.Sites = append(check.Sites, result)
	}
	return check
}

// MissingOn is why no session on sites (`Config.SessionSites`) can use the
// profile. Known is false when the check did not cover every one of sites and
// none that it covered passed, as when the runtimes changed since: the answer
// is unknown, not missing. A nil failure with known true means a site passed.
func (c ProfileCheck) MissingOn(sites []core.SessionSite) (failure *ProfilePresenceFailure, known bool) {
	uncovered := false
	for _, site := range sites {
		index := slices.IndexFunc(c.Sites, func(checked SiteCheck) bool { return checked.Site.Same(site.LaunchSite) })
		switch {
		case index < 0:
			uncovered = true
		case c.Sites[index].Failure == nil:
			return nil, true
		case failure == nil:
			failure = c.Sites[index].Failure
		}
	}
	if uncovered {
		return nil, false
	}
	return failure, true
}

// Check everything at once and add what is new, under the configuration
// lock against the latest file. Nothing is removed: what is missing is
// reported, so it can come back without the user configuring it again.
func CheckAvailability(configPath string, executor core.CommandExecutor, cancelled func() bool) (AvailabilityReport, error) {
	loaded, err := core.ConfigLoadFrom(configPath)
	if err != nil {
		return AvailabilityReport{}, err
	}
	config := loaded.WithLocalTargets()
	targetTemplates := config.Targets
	machines := []MachineEntry{}
	// Rust walks a `BTreeMap`: by machine id.
	for _, id := range slices.Sorted(maps.Keys(config.Machines)) {
		if _, local := config.Machines[id].(core.MachineLocal); !local {
			machines = append(machines, MachineEntry{ID: id, Machine: config.Machines[id]})
		}
	}
	// Each machine is its own host and this computer is another, so they
	// are all asked at once.
	remote := spawnScoped(func() []MachineProbe { return ProbeMachines(machines, executor) })
	local := spawnScoped(func() []RuntimeProbe { return DiscoverRuntimes(executor) })
	added, addErr := AddDetectedProfiles(configPath, executor, cancelled)
	localRuntimes := join(local)
	machineProbes := join(remote)
	if addErr != nil {
		return AvailabilityReport{}, addErr
	}
	if cancelled() {
		return AvailabilityReport{}, l10n.Errorf("availability check cancelled")
	}
	addedByMachine, recordedWindows, err := AddMachineRuntimes(configPath, machineProbes, cancelled)
	if err != nil {
		return AvailabilityReport{}, err
	}
	addedRuntimes := map[core.MachineID][]string{}
	latest, err := core.ConfigLoadFrom(configPath)
	if err != nil {
		return AvailabilityReport{}, err
	}
	// A changed machine's runtimes are reported as the file now holds them:
	// the ones added, and the ones a recorded operating system changed.
	for machine, runtimes := range addedByMachine {
		addedRuntimes[machine] = slices.Sorted(maps.Keys(runtimes))
		maps.Copy(targetTemplates, maps.Collect(latest.MachineRuntimes(machine)))
	}
	for _, machine := range recordedWindows {
		maps.Copy(targetTemplates, maps.Collect(latest.MachineRuntimes(machine)))
	}
	// The runtimes a session can start on, as the picker offers them.
	sessions := latest.WithLocalTargets()
	profiles := map[string]ProfileCheck{}
	for id, profile := range latest.Profiles {
		profiles[id] = CheckProfile(id, profile, sessions.SessionSites(profile.Kind))
	}
	return AvailabilityReport{
		Profiles:      profiles,
		Targets:       targetTemplates,
		Local:         localRuntimes,
		Machines:      machineProbes,
		AddedProfiles: added,
		AddedRuntimes: addedRuntimes,

		RecordedWindows: recordedWindows,
	}, nil
}

// scopedJoinHandle is Rust's `std::thread::ScopedJoinHandle`: a goroutine
// whose result, or panic, the spawner collects with [join].
type scopedJoinHandle[T any] struct {
	done <-chan scopedResult[T]
}

// scopedResult is what a scoped goroutine ended with: its value, or the
// value it panicked with.
type scopedResult[T any] struct {
	value    T
	panicked *async.TaskPanic
}

// spawnScoped runs work on its own goroutine (Rust's `Scope::spawn`),
// catching a panic so [join] can re-raise it on the spawner's goroutine.
func spawnScoped[T any](work func() T) scopedJoinHandle[T] {
	done := make(chan scopedResult[T], 1)
	go func() {
		var result scopedResult[T]
		defer func() {
			// A goroutine's panic would end the process before anyone joins
			// it; carry it to the joiner, as a thread's join result does.
			result.panicked = async.CapturePanic(recover())
			done <- result
		}()
		result.value = work()
	}()
	return scopedJoinHandle[T]{done: done}
}

// A probe thread's result, re-raising its panic: a scope re-raises only
// the panics of threads nobody joined.
func join[T any](handle scopedJoinHandle[T]) T {
	result := <-handle.done
	if result.panicked != nil {
		panic(result.panicked)
	}
	return result.value
}
