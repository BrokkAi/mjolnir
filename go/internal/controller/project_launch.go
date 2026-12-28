package controller

import (
	"errors"
	"log/slog"
	"maps"
	"reflect"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// LaunchProject holds a proposed config edit and the snapshots needed to
// register it without running Git in the session writer transaction.
type LaunchProject struct {
	QuickBundleCreation
	original         core.Config
	sourceID         string
	projectKey       string
	previous         *core.ProjectBundleSnapshot
	source           core.ProjectBundleSnapshot
	replaceCanonical bool
}

func cloneProjectConfig(config core.Config) core.Config {
	if config.Bundles != nil {
		config.Bundles = cloneBundles(config.Bundles)
	}
	config.Images.Bundles = maps.Clone(config.Images.Bundles)
	for id, images := range config.Images.Bundles {
		config.Images.Bundles[id] = maps.Clone(images)
	}
	return config
}

// PrepareLaunchProject resolves the sources and predicts the catalog's
// canonical ID without saving either the config or the catalog.
func PrepareLaunchProject(original core.Config, sources []string, discovered bool) (*LaunchProject, error) {
	return prepareLaunchProject(original, sources, discovered, &core.ProcessExecutor{}, projectCatalogExecutor)
}

// PrepareLaunchProjectForAdmission carries cancellation through discovery
// and gives each snapshot its own catalog deadline.
func PrepareLaunchProjectForAdmission(original core.Config, sources []string, discovered bool, executor core.CancellableProcessExecutor) (*LaunchProject, error) {
	return prepareLaunchProject(original, sources, discovered, executor, func() core.CommandExecutor {
		return executor.WithDeadline(projectCatalogTimeout)
	})
}

// PrepareLaunchProjectWithExecutor shares one preflight budget across discovery and both snapshots.
func PrepareLaunchProjectWithExecutor(original core.Config, sources []string, discovered bool, executor core.CommandExecutor) (*LaunchProject, error) {
	return prepareLaunchProject(original, sources, discovered, executor, func() core.CommandExecutor { return executor })
}

func prepareLaunchProject(original core.Config, sources []string, discovered bool, executor core.CommandExecutor, snapshotExecutor func() core.CommandExecutor) (*LaunchProject, error) {
	config := cloneProjectConfig(original)
	id, notices, err := addProjectSources(&config, sources, discovered, executor)
	if err != nil {
		return nil, err
	}
	bundle, ok := config.Bundles[id]
	if !ok {
		return nil, errors.New("created project is missing")
	}
	p := &LaunchProject{original: cloneProjectConfig(original), sourceID: id}
	p.Notices = notices
	if old, ok := original.Bundles[id]; ok && !bundle.SameRepositoryDefinition(old) {
		accepted, err := mjimport.Snapshot(&old, snapshotExecutor(), true)
		if err != nil {
			return nil, err
		}
		p.previous = &accepted
	}
	project, err := mjimport.Snapshot(&bundle, snapshotExecutor(), false)
	if err != nil {
		return nil, err
	}
	p.source = project
	key, err := project.Key()
	if err != nil {
		return nil, err
	}
	p.projectKey = key
	canonical, saved, found, err := store.CatalogProjectByKey(key)
	if err != nil {
		return nil, err
	}
	if !found || canonical == id {
		p.BundleID, p.Project = id, project
	} else {
		configured, isConfigured := config.Bundles[canonical]
		if isConfigured {
			if err := checkBundleSSHLogins(canonical, &configured, &project.Bundle, executor); err != nil {
				return nil, err
			}
		}
		// A discovered source leaves a configured project and its catalog
		// row as they are; otherwise the row takes the new sources.
		replacement := configured
		if !discovered || !isConfigured {
			saved.Bundle = cloneBundle(saved.Bundle)
			for i := range saved.Bundle.Repositories {
				repository := &saved.Bundle.Repositories[i]
				identity, ok := saved.Identities[repository.ID]
				if !ok {
					return nil, errors.New("canonical repository identity is missing")
				}
				for j := range project.Bundle.Repositories {
					source := &project.Bundle.Repositories[j]
					sourceIdentity, known := project.Identities[source.ID]
					if known && repositoryIdentityKey(sourceIdentity) == repositoryIdentityKey(identity) &&
						source.Destination == repository.Destination {
						repository.Local = source.Local
						repository.Github = source.Github
						break
					}
				}
			}
			p.replaceCanonical = true
			replacement = saved.Bundle
		}
		p.BundleID, p.Project = canonical, saved
		config.ReplaceBundle(canonical, cloneBundle(replacement), id)
		delete(config.Bundles, id)
		config.Images.ConsolidateBundle(id, canonical)
	}
	p.Config = config
	return p, nil
}

func (p *LaunchProject) changed() error {
	return core.RefusalPreconditionf("Project %s changed while the session was starting, so no session was created. Start the session again.", core.RustDebugString(p.BundleID))
}

// Apply preserves unrelated settings saved while discovery was running.
// An identical launch may already have installed exactly this edit.
func (p *LaunchProject) Apply(config *core.Config) (bool, error) {
	ids := []string{p.sourceID}
	if p.BundleID != p.sourceID {
		ids = append(ids, p.BundleID)
	}
	matches := func(other core.Config) bool {
		for _, id := range ids {
			if !sameLaunchEntry(config.Bundles, other.Bundles, id) ||
				!sameLaunchEntry(config.Images.Bundles, other.Images.Bundles, id) {
				return false
			}
		}
		return true
	}
	if matches(p.Config) {
		return false, nil
	}
	if !matches(p.original) {
		return false, p.changed()
	}
	config.Bundles = mergeLaunchEntries(config.Bundles, p.Config.Bundles, ids, cloneBundle)
	config.Images.Bundles = mergeLaunchEntries(config.Images.Bundles, p.Config.Images.Bundles, ids, maps.Clone[map[string]string])
	return true, nil
}

func sameLaunchEntry[V any](a, b map[string]V, id string) bool {
	x, okX := a[id]
	y, okY := b[id]
	return okX == okY && reflect.DeepEqual(x, y)
}

func mergeLaunchEntries[V any](current, candidate map[string]V, ids []string, clone func(V) V) map[string]V {
	result := maps.Clone(current)
	for _, id := range ids {
		if value, ok := candidate[id]; ok {
			if result == nil {
				result = make(map[string]V)
			}
			result[id] = clone(value)
		} else {
			delete(result, id)
		}
	}
	return result
}

// register records the accepted launch snapshot, including network sources,
// in the same transaction as the session.
func (p *LaunchProject) register(tx *store.Transaction, session *core.SessionRecord) error {
	if session.BundleID != p.BundleID || session.Project == nil || !session.Project.Bundle.SameRepositoryDefinition(p.Config.Bundles[p.BundleID]) {
		return p.changed()
	}
	key, err := session.Project.Key()
	if err != nil {
		return err
	}
	if key != p.projectKey {
		return p.changed()
	}
	return p.storeProjects(tx, session.Project)
}

func (p *LaunchProject) storeProjects(tx *store.Transaction, launch *core.ProjectBundleSnapshot) error {
	if p.previous != nil && p.sourceID == p.BundleID {
		if _, err := tx.StoreCatalogProject(p.sourceID, p.previous, true); err != nil {
			return err
		}
	}
	register := func(id string, project *core.ProjectBundleSnapshot) error {
		canonical, err := tx.StoreCatalogProject(id, project, true)
		if err != nil {
			return err
		}
		if canonical != p.BundleID {
			return p.changed()
		}
		return nil
	}
	if p.sourceID != p.BundleID {
		// The pending alias must match the settings still on disk, even
		// when this launch selected a local checkout for a saved URL.
		source := &p.source
		if p.previous != nil {
			source = p.previous
		}
		if err := register(p.sourceID, source); err != nil {
			return err
		}
	}
	if launch != nil {
		return register(p.BundleID, launch)
	}
	if p.sourceID == p.BundleID || p.replaceCanonical {
		return register(p.BundleID, &p.Project)
	}
	return nil
}

// ErrLaunchTargetChanged allows a named launch to restart preparation when
// only its destination changed. The enclosing refusal is safe to surface.
var ErrLaunchTargetChanged = errors.New("launch target changed")

func admitLaunchProject(p *LaunchProject, session *core.SessionRecord, save func(store.RegisterProject) (bool, error)) (*l10n.Message, error) {
	return launchAdmission{
		prepared: &p.Config, options: &SessionLaunchOptions{LaunchProject: p},
		profileID: session.LastProfile, targetID: session.TargetTemplateID, bundleID: session.BundleID,
		withhold: session.NoGithubCredentials,
	}.commit(session.ID, nil, save)
}

type launchAdmission struct {
	prepared                      *core.Config
	options                       *SessionLaunchOptions
	profileID, targetID, bundleID string
	bundle                        *core.ProjectBundle
	withhold                      bool
}

// The destination may have changed to one that accepts the original request.
// Check the same inputs before reporting the old destination's path error.
func (a launchAdmission) pathFailure(cause error) (SessionRegistration, error) {
	_, err := a.commit("", nil, func(store.RegisterProject) (bool, error) { return false, cause })
	return SessionRegistration{}, err
}

// commit serializes top-level launches and standalone orchestrators.
// Git, provider selection and capacity probes run
// before taking the config lock. Recheck their inputs under it and keep it
// through registration so a settings edit or project removal orders wholly
// before or after the new session. The SQLite transaction owns both the
// session and the catalog. Only its winner can add a project to TOML.
func (a launchAdmission) commit(sessionID string, register store.RegisterProject, save func(store.RegisterProject) (bool, error)) (*l10n.Message, error) {
	prepared, options, bundle := a.prepared, a.options, a.bundle
	fresh, guard, err := core.ConfigLoadLocked()
	if err != nil {
		return nil, err
	}
	defer guard.Close() //nolint:errcheck // Closing releases the file lock.
	p := options.LaunchProject
	changed := false
	id, targetID := a.bundleID, a.targetID
	drift := core.RefusalPreconditionf("Launch settings changed while the session was starting. Start the session again.")
	if p != nil {
		changed, err = p.Apply(&fresh)
		if err != nil {
			return nil, err
		}
		register = p.register
	} else if bundle != nil {
		if err := checkSavedBundle(&fresh, id, *bundle); err != nil {
			return nil, err
		}
		if !reflect.DeepEqual(fresh.BundleContainerSize(id), prepared.BundleContainerSize(id)) || !sameLaunchEntry(fresh.Images.Bundles, prepared.Images.Bundles, id) {
			return nil, drift
		}
		register = registerSavedProject
	}
	sameProfile := func(id string) bool {
		before, was := prepared.Profiles[id]
		after, now := fresh.Profiles[id]
		return was == now && before.Equal(after)
	}
	if profile, ok := fresh.Profiles[a.profileID]; ok && options.ExpectedHarness != nil && profile.Kind != *options.ExpectedHarness {
		return nil, core.RefusalPreconditionf("The harness changed from %s to %s. Start the session again.", *options.ExpectedHarness, profile.Kind)
	}
	// A draw depends on the alternatives as well as its winner. Explicit
	// launches can ignore edits to other profiles.
	// A launch that already withheld credentials keeps that decision even
	// if sharing was enabled during preparation.
	if !sameProfile(a.profileID) ||
		(options.SourceProfile != nil && !sameProfile(*options.SourceProfile)) ||
		(options.DrawnProfile && !maps.EqualFunc(fresh.Profiles, prepared.Profiles, core.HarnessProfile.Equal)) ||
		!reflect.DeepEqual(fresh.Subagents, prepared.Subagents) ||
		!fresh.Guardian.Equal(prepared.Guardian) ||
		!reflect.DeepEqual(fresh.Review, prepared.Review) ||
		(!a.withhold && (!fresh.Github.SessionCredentials ||
			!reflect.DeepEqual(fresh.Github.App, prepared.Github.App) ||
			!reflect.DeepEqual(fresh.Github.SessionTokenPath, prepared.Github.SessionTokenPath))) {
		return nil, drift
	}
	target, err := fresh.EnsureTargetEnabled(targetID)
	if refusal, ok := core.RefusalOf(err); ok {
		return nil, core.RefusalPreconditionMsg(refusal.Words())
	}
	if err != nil {
		return nil, err
	}
	if !reflect.DeepEqual(target, prepared.Targets[targetID]) {
		return nil, core.RefusalPreconditionf("Target %s configuration changed during launch admission", targetID).Wrap(ErrLaunchTargetChanged)
	}
	if p != nil {
		if err := fresh.Validate(); err != nil {
			return nil, err
		}
	}
	created, err := save(register)
	if err != nil || !created || p == nil {
		return nil, err
	}
	if changed {
		_, _, err = core.ConfigUpdateLocked(guard, func(config *core.Config) (struct{}, error) {
			config.Bundles, config.Images = fresh.Bundles, fresh.Images
			return struct{}{}, nil
		})
		if err != nil {
			// The session and its accepted snapshot are already durable. A
			// refusal here would invite a retry and create a duplicate session.
			slog.Error("could not save the registered session's project to configuration", "session_id", sessionID, "bundle_id", a.bundleID, "error", err)
			notice := l10n.Msg("Session created. Mjolnir couldn't confirm that project %s was saved to settings. Check your saved projects before the next launch.", a.bundleID)
			return &notice, nil
		}
	}
	if p.sourceID != p.BundleID {
		if err := store.FinishProjectAlias(p.sourceID); err != nil {
			slog.Warn("project settings saved, catalog refresh will retry alias completion", "alias", p.sourceID, "error", err)
		}
	}
	return nil, nil
}
