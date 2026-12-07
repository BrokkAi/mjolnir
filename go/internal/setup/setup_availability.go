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
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// What one availability check found and changed.
type AvailabilityReport struct {
	// Every configured profile, as it was checked, and why it is missing,
	// or `None` when it is there.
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

// ProfileCheck is one entry of [AvailabilityReport.Profiles] (Rust's tuple
// `(HarnessProfile, Option<ProfilePresenceFailure>)`): the profile as it was
// checked and why it is missing, nil when it is there.
type ProfileCheck struct {
	Profile core.HarnessProfile
	Missing *ProfilePresenceFailure
}

// Readiness detail for the local operator and an explanation safe to publish.
type ProfilePresenceFailure struct {
	Detail        string
	BrowserReason string
}

// Why `profile` cannot be used here, or `Ok` when it can. A profile is
// there when a harness can start from it (`HarnessProfile::ensure_ready`,
// which every launch asks) and, for an agent that keeps its login in its
// home, that installation still exists: the home, or the agent's own
// command. Mjolnir runs its own pinned bridges, so a profile whose command
// was uninstalled but whose home remains is still there. The result is nil
// where Rust returns `Ok`.
func ProfilePresence(id string, profile *core.HarnessProfile, executor core.CommandExecutor) *ProfilePresenceFailure {
	panic("unported: mj-setup/src/setup/availability.rs profile_presence")
}

// Check everything at once and add what is new, under the configuration
// lock against the latest file. Nothing is removed: what is missing is
// reported, so it can come back without the user configuring it again.
func CheckAvailability(configPath string, executor core.CommandExecutor, cancelled func() bool) (AvailabilityReport, error) {
	panic("unported: mj-setup/src/setup/availability.rs check_availability")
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
	panicked bool
	panic    any
}

// spawnScoped runs work on its own goroutine (Rust's `Scope::spawn`),
// catching a panic so [join] can re-raise it on the spawner's goroutine.
func spawnScoped[T any](work func() T) scopedJoinHandle[T] {
	panic("unported: mj-setup/src/setup/availability.rs spawn_scoped")
}

// A probe thread's result, re-raising its panic: a scope re-raises only
// the panics of threads nobody joined.
func join[T any](handle scopedJoinHandle[T]) T {
	panic("unported: mj-setup/src/setup/availability.rs join")
}
