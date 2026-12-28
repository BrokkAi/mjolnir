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

// WithPendingProjectImages resolves the same assignments catalog refresh
// would publish. Keep them private to the check: a launch must only save
// its own project edits, never the other pending aliases.
func WithPendingProjectImages(config core.Config, canonicalID string, fallback *core.ProjectBundle) (core.Config, error) {
	if canonicalID == "" || len(config.Images.Bundles) == 0 {
		return config, nil
	}
	aliases, err := store.PendingProjectAliases()
	if err != nil {
		return core.Config{}, err
	}
	cloned := false
	for _, alias := range aliases {
		if alias.CanonicalID != canonicalID {
			continue
		}
		current, ok := config.Bundles[alias.BundleID]
		if !ok || !current.SameRepositoryDefinition(alias.Project.Bundle) {
			continue
		}
		if !cloned {
			config = cloneProjectConfig(config)
			cloned = true
		}
		// SessionImage ignores assignments for unknown projects.
		if _, known := config.Bundles[canonicalID]; !known && fallback != nil {
			config.ReplaceBundle(canonicalID, cloneBundle(*fallback))
		}
		config.Images.ConsolidateBundle(alias.BundleID, canonicalID)
	}
	return config, nil
}

// LoadCreateProjectConfig reads settings and pending aliases under the
// same lock so a refresh cannot finish consolidation between those reads.
func LoadCreateProjectConfig(bundleID string, fallback *core.ProjectBundle) (core.Config, error) {
	fresh, guard, err := core.ConfigLoadLocked()
	if err != nil {
		return core.Config{}, err
	}
	defer guard.Close() //nolint:errcheck // Closing releases the file lock.
	return WithPendingProjectImages(fresh, bundleID, fallback)
}

func (c *Controller) applyPendingProjectImages(sessionID string) error {
	session := c.State.Sessions.GetShared(sessionID)
	if session == nil || session.Project == nil || len(c.Config.Images.Bundles) == 0 || session.ProjectDirectory != nil {
		return nil
	}
	fresh, err := LoadCreateProjectConfig(session.BundleID, &session.Project.Bundle)
	if err != nil {
		return err
	}
	c.Config.Bundles, c.Config.Images.Bundles = fresh.Bundles, fresh.Images.Bundles
	return nil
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

// admitLaunchProject is the commit point shared by directory launches and
// standalone orchestrators. Git, provider selection and capacity probes run
// before taking the config lock. Recheck their inputs under it and keep it
// through registration so a settings edit or project removal orders wholly
// before or after the new session. The SQLite transaction owns both the
// session and the catalog. Only its winner can add a project to TOML.
func admitLaunchProject(p *LaunchProject, session *core.SessionRecord, save func(store.RegisterProject) (bool, error)) (*l10n.Message, error) {
	fresh, guard, err := core.ConfigLoadLocked()
	if err != nil {
		return nil, err
	}
	defer guard.Close() //nolint:errcheck // Closing releases the file lock.
	changed, err := p.Apply(&fresh)
	if err != nil {
		return nil, err
	}
	target, err := fresh.EnsureTargetEnabled(session.TargetTemplateID)
	if err != nil {
		return nil, err
	}
	if !reflect.DeepEqual(target, p.Config.Targets[session.TargetTemplateID]) ||
		!reflect.DeepEqual(fresh.Profiles[session.LastProfile], p.Config.Profiles[session.LastProfile]) ||
		!reflect.DeepEqual(fresh.Github, p.Config.Github) ||
		!reflect.DeepEqual(fresh.Subagents, p.Config.Subagents) {
		return nil, core.RefusalPreconditionf("Target %s configuration changed during launch admission", session.TargetTemplateID)
	}
	if err := fresh.Validate(); err != nil {
		return nil, err
	}
	created, err := save(p.register)
	if err != nil || !created {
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
			slog.Error("could not save the registered session's project to configuration", "session_id", session.ID, "bundle_id", session.BundleID, "error", err)
			notice := l10n.Msg("Session created. Mjolnir couldn't confirm that project %s was saved to settings. Check your saved projects before the next launch.", session.BundleID)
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
