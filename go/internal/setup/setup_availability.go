// Port of mj-setup/src/setup/availability.rs.

// What is there: the one check that decides which profiles and runtimes the
// session pickers offer.
//
// The dashboard runs this when it starts and whenever a new-session or
// resume picker opens, off its event loop. It adds what is new (a profile
// for an agent installed since the configuration was written, a runtime for
// an engine a machine newly runs) and reports, for everything configured,
// whether it is there. This computer is checked directly; each SSH machine
// with one SSH call (`probe_machine`).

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
}

// ProfileCheck is one entry of [AvailabilityReport.Profiles]: the profile as
// it was checked and, for each system on which no session can use it, why.
// Which systems count depends on the runtimes, which can change without another
// check, so MissingOn decides that when it is asked.
type ProfileCheck struct {
	Profile core.HarnessProfile
	Missing map[core.SshHostOs]ProfilePresenceFailure
}

// Readiness detail for the local operator and an explanation safe to publish.
type ProfilePresenceFailure struct {
	Detail        string
	BrowserReason string
}

// CheckProfile asks what every launch asks about its own target
// (`HarnessProfile.EnsureReadyForTarget`), for each system.
// Harness installation is not judged here: every
// target receives its harness from Mjolnir's pinned managed runtime or from
// its container image, so a command on the controller's PATH is neither
// required nor evidence that the selected target can run the profile.
func CheckProfile(id string, profile core.HarnessProfile) ProfileCheck {
	check := ProfileCheck{Profile: profile, Missing: map[core.SshHostOs]ProfilePresenceFailure{}}
	for _, host := range []core.SshHostOs{core.SshHostOsPosix, core.SshHostOsWindows} {
		if err := profile.EnsureReadyForTarget(id, host); err != nil {
			check.Missing[host] = ProfilePresenceFailure{
				Detail:        alternate(err),
				BrowserReason: l10n.F("%s failed its readiness check. Verify this profile in Settings › Profiles.", profile.Kind.DisplayName()),
			}
		}
	}
	return check
}

// MissingOn is why no session on hosts (`Config.SessionHosts`) can use the
// profile, or nil when one of them can.
func (c ProfileCheck) MissingOn(hosts []core.SshHostOs) *ProfilePresenceFailure {
	var first *ProfilePresenceFailure
	for _, host := range hosts {
		failure, missing := c.Missing[host]
		if !missing {
			return nil
		}
		if first == nil {
			first = &failure
		}
	}
	return first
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
	addedByMachine, err := AddMachineRuntimes(configPath, machineProbes, cancelled)
	if err != nil {
		return AvailabilityReport{}, err
	}
	addedRuntimes := map[core.MachineID][]string{}
	for machine, runtimes := range addedByMachine {
		addedRuntimes[machine] = slices.Sorted(maps.Keys(runtimes))
		maps.Copy(targetTemplates, runtimes)
	}
	latest, err := core.ConfigLoadFrom(configPath)
	if err != nil {
		return AvailabilityReport{}, err
	}
	profiles := map[string]ProfileCheck{}
	for id, profile := range latest.Profiles {
		profiles[id] = CheckProfile(id, profile)
	}
	return AvailabilityReport{
		Profiles:      profiles,
		Targets:       targetTemplates,
		Local:         localRuntimes,
		Machines:      machineProbes,
		AddedProfiles: added,
		AddedRuntimes: addedRuntimes,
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
