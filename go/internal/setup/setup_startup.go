// Port of mj-setup/src/setup/startup.rs.

// One serialized setup transaction per instance, including interruption recovery.

package setup

import (
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Returns `None` when automatic setup belongs to an existing installation.
// The before-save callback runs under the setup lock, after discovery.
func RunSetup(configPath string, instanceData string, projectDirectory *string, executor core.CommandExecutor, cancelled func() bool, beforeSave func() error) (client.FirstRunSetupReport, bool, error) {
	panic("unported: mj-setup/src/setup/startup.rs run_setup")
}

// Whether automatic setup has work to do: a new installation, or one whose
// setup did not finish. A dashboard asks before it shows the first-run
// welcome, so an existing installation never sees one; `run_setup` then
// decides again under the setup lock.
func AutomaticSetupDue(configPath string, instanceData string) (bool, error) {
	panic("unported: mj-setup/src/setup/startup.rs automatic_setup_due")
}

// The one reading of the setup marker and the configuration.
func automaticSetupIsDue(marker string, configPath string) (bool, error) {
	panic("unported: mj-setup/src/setup/startup.rs automatic_setup_is_due")
}

func runSetupTransaction(configPath string, instanceData string, cancelled func() bool, accepted func(), beforeSave func() error, discover func() ([]DiscoveredHome, *string, error)) (client.FirstRunSetupReport, bool, error) {
	panic("unported: mj-setup/src/setup/startup.rs run_setup_transaction")
}

// Adds a profile for every agent installed since the configuration was last
// written. Each launch of an existing installation runs this, so a newly
// installed agent appears without a trip to Settings. A harness that already
// has a profile does not also gain one from its conventional home, because a
// managed launch creates that home itself; a home named by the harness's own
// variable still adds its distinct installation. Settings' Detect profiles
// imports every installation, including a conventional home. Returns the
// identifiers it added.
func AddDetectedProfiles(configPath string, executor core.CommandExecutor, cancelled func() bool) ([]string, error) {
	panic("unported: mj-setup/src/setup/startup.rs add_detected_profiles")
}

func addProfilesFor(configPath string, homes []DiscoveredHome, cancelled func() bool) ([]string, error) {
	panic("unported: mj-setup/src/setup/startup.rs add_profiles_for")
}

func acquireSetupLock(path string, cancelled func() bool) (core.FileLock, error) {
	panic("unported: mj-setup/src/setup/startup.rs acquire_setup_lock")
}

// Welcome displays errors and concrete remedies, without successful checks
// or warnings about optional built-in runtimes and background image downloads.
func WelcomeErrors(checks []DoctorCheck) []string {
	panic("unported: mj-setup/src/setup/startup.rs welcome_errors")
}
