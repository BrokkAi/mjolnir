// Port of mj-setup/src/setup/startup.rs.

// One serialized setup transaction per instance, including interruption recovery.

package setup

import (
	"errors"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"slices"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// Returns `None` when automatic setup belongs to an existing installation.
// The before-save callback runs under the setup lock, after discovery.
func RunSetup(configPath string, instanceData string, projectDirectory *string, executor core.CommandExecutor, cancelled func() bool, beforeSave func() error) (client.FirstRunSetupReport, bool, error) {
	return runSetupTransaction(
		configPath,
		instanceData,
		cancelled,
		func() {},
		beforeSave,
		func() ([]DiscoveredHome, *string, error) {
			homes := DiscoverProfiles(executor)
			cwd := projectDirectory
			if cwd == nil {
				if current, err := os.Getwd(); err == nil {
					cwd = &current
				}
			}
			var repository *string
			if cwd != nil {
				if source, stripped, err := core.DiscoverProjectSource(*cwd, executor); err == nil {
					if stripped {
						slog.Warn("credentials removed from Git URL", "notice", core.GitURLCredentialsRemoved().English())
					}
					repository = &source
				}
			}
			return homes, repository, nil
		},
	)
}

// Whether automatic setup has work to do: a new installation, or one whose
// setup did not finish. A dashboard asks before it shows the first-run
// welcome, so an existing installation never sees one; `run_setup` then
// decides again under the setup lock.
func AutomaticSetupDue(configPath string, instanceData string) (bool, error) {
	return automaticSetupIsDue(core.DataLayoutAt(instanceData).SetupState(), configPath)
}

// The one reading of the setup marker and the configuration.
func automaticSetupIsDue(marker string, configPath string) (bool, error) {
	state, err := os.ReadFile(marker)
	present := true
	if errors.Is(err, fs.ErrNotExist) {
		present = false
	} else if err != nil {
		return false, l10n.Errorf("read setup state: %w", err)
	}
	pending := false
	switch {
	case !present || string(state) == "complete\n":
	case string(state) == "pending\n":
		pending = true
	default:
		return false, l10n.Errorf("unrecognized setup state in %s", marker)
	}
	existing, err := core.ConfigLoadFrom(configPath)
	if err != nil {
		return false, err
	}
	complete := present && string(state) == "complete\n"
	return !(complete || (!pending && !existing.IsUnconfigured())), nil
}

func runSetupTransaction(configPath string, instanceData string, cancelled func() bool, accepted func(), beforeSave func() error, discover func() ([]DiscoveredHome, *string, error)) (client.FirstRunSetupReport, bool, error) {
	if err := core.CreateOwnerOnlyDirectory(instanceData); err != nil {
		return client.FirstRunSetupReport{}, false, l10n.Errorf("create setup state directory: %w", err)
	}
	layout := core.DataLayoutAt(instanceData)
	owner, err := acquireSetupLock(layout.SetupLock(), cancelled)
	if err != nil {
		return client.FirstRunSetupReport{}, false, err
	}
	defer releaseSetupLock(owner)
	marker := layout.SetupState()
	due, err := automaticSetupIsDue(marker, configPath)
	if err != nil {
		return client.FirstRunSetupReport{}, false, err
	}
	if !due {
		return client.FirstRunSetupReport{}, false, nil
	}
	if cancelled() {
		return client.FirstRunSetupReport{}, false, l10n.Errorf("setup cancelled")
	}
	accepted()
	// Persist intent first: if the process dies after saving the config, the
	// next launch must finish setup rather than misclassify it as an old install.
	if err := core.AtomicWrite(marker, []byte("pending\n")); err != nil {
		return client.FirstRunSetupReport{}, false, err
	}
	homes, repository, err := discover()
	if err != nil {
		return client.FirstRunSetupReport{}, false, err
	}
	if cancelled() {
		return client.FirstRunSetupReport{}, false, l10n.Errorf("setup cancelled")
	}
	if err := beforeSave(); err != nil {
		return client.FirstRunSetupReport{}, false, err
	}
	_, _, err = core.ConfigUpdateTo(configPath, func(latest *core.Config) (struct{}, error) {
		// Choose identifiers against the latest file under its transaction lock.
		// This preserves simultaneous Settings edits and makes reruns additive.
		discovered := BuildConfig(withoutConventionalDuplicates(latest, homes), repository)
		ReferenceSecretAPIKeys(&discovered, configPath)
		additions := latest.SetupAdditions(discovered)
		if latest.Profiles == nil {
			latest.Profiles = map[string]core.HarnessProfile{}
		}
		if latest.Bundles == nil {
			latest.Bundles = map[string]core.ProjectBundle{}
		}
		if latest.Targets == nil {
			latest.Targets = map[string]core.TargetTemplate{}
		}
		maps.Copy(latest.Profiles, additions.Profiles)
		maps.Copy(latest.Bundles, additions.Bundles)
		maps.Copy(latest.Targets, additions.Targets)
		return struct{}{}, nil
	})
	if err != nil {
		return client.FirstRunSetupReport{}, false, err
	}
	if err := core.AtomicWrite(marker, []byte("complete\n")); err != nil {
		return client.FirstRunSetupReport{}, false, err
	}
	// Rust collects the kinds into a `BTreeSet`: each once, in harness order.
	agents := []core.HarnessKind{}
	for _, kind := range core.HarnessKindAll {
		if slices.ContainsFunc(homes, func(home DiscoveredHome) bool { return home.Kind == kind }) {
			agents = append(agents, kind)
		}
	}
	return client.FirstRunSetupReport{Agents: agents, Repository: repository}, true, nil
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
	return addProfilesFor(configPath, DiscoverProfiles(executor), cancelled)
}

func addProfilesFor(configPath string, homes []DiscoveredHome, cancelled func() bool) ([]string, error) {
	if cancelled() {
		return nil, l10n.Errorf("profile detection cancelled")
	}
	// Leave the file untouched on the common launch that finds nothing new.
	existing, err := core.ConfigLoadFrom(configPath)
	if err != nil {
		return nil, err
	}
	discovered := AutomaticProfilesConfig(&existing, homes)
	ReferenceSecretAPIKeys(&discovered, configPath)
	if len(existing.SetupAdditions(discovered).Profiles) == 0 {
		return []string{}, nil
	}
	_, added, err := core.ConfigUpdateToCancellable(configPath, cancelled, func(latest *core.Config) ([]string, error) {
		// Choose identifiers against the latest file under its lock, so a
		// concurrent Settings save is preserved.
		discovered := AutomaticProfilesConfig(latest, homes)
		ReferenceSecretAPIKeys(&discovered, configPath)
		additions := latest.SetupAdditions(discovered).Profiles
		added := slices.Sorted(maps.Keys(additions))
		if latest.Profiles == nil {
			latest.Profiles = map[string]core.HarnessProfile{}
		}
		maps.Copy(latest.Profiles, additions)
		return added, nil
	})
	if err != nil {
		return nil, err
	}
	return added, nil
}

func acquireSetupLock(path string, cancelled func() bool) (*core.FileLock, error) {
	// Rust opens with `create(true).read(true).write(true)` and, on Unix,
	// mode 0o600.
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, l10n.Errorf("open setup lock: %w", err)
	}
	lock, err := core.AcquireFileLockCancellable(file, cancelled)
	if err != nil {
		_ = file.Close()
		return nil, l10n.Errorf("lock setup: %w", err)
	}
	return lock, nil
}

// Welcome displays errors and concrete remedies, without successful checks
// or warnings about optional built-in runtimes and background image downloads.
func WelcomeErrors(checks []DoctorCheck) []string {
	messages := []string{}
	for _, check := range checks {
		// Welcome reports agent discovery and offers setup itself.
		switch check.ID {
		case "config.session-prerequisites", "harness.discovery", "harness.profiles":
			continue
		}
		if check.Status != CheckStatusFixable {
			continue
		}
		if check.Remediation != nil {
			// The footer has one line: make the remedy visible before long
			// diagnostic context, while retaining that context in the log.
			messages = append(messages, l10n.F("%s: %s\n%s", check.Title, *check.Remediation, check.Detail))
		} else {
			messages = append(messages, l10n.F("%s: %s", check.Title, check.Detail))
		}
	}
	return messages
}

// releaseSetupLock is the drop of Rust's `FileLock`, which owns the file it
// locked: unlock, then close it.
func releaseSetupLock(lock *core.FileLock) {
	file := lock.File()
	lock.Drop()
	if err := file.Close(); err != nil {
		slog.Warn("could not close the setup lock file", "error", err)
	}
}
