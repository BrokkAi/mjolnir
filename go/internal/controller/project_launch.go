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

// AdmittedBundleImages keeps the accepted assignments for provisioning if
// the settings write that would publish them could not be confirmed.
func (p *LaunchProject) AdmittedBundleImages(projectNotice *l10n.Message) map[string]string {
	if p == nil || projectNotice == nil {
		return nil
	}
	return maps.Clone(p.Config.Images.Bundles[p.BundleID])
}

// ApplyAdmittedBundleImages fills gaps in the create controller's private
// settings. A newer assignment for a platform still takes precedence.
func (c *Controller) ApplyAdmittedBundleImages(sessionID string, images map[string]string) {
	if len(images) == 0 {
		return
	}
	session := c.State.Sessions.GetShared(sessionID)
	if session == nil || session.Project == nil {
		return
	}
	id := session.BundleID
	// SessionImage ignores assignments for unknown projects. The canonical
	// ID may still exist only in the catalog after an alias consolidation.
	if _, known := c.Config.Bundles[id]; !known {
		c.Config.ReplaceBundle(id, session.Project.Bundle)
	}
	if c.Config.Images.Bundles == nil {
		c.Config.Images.Bundles = make(map[string]map[string]string)
	}
	merged := maps.Clone(images)
	maps.Copy(merged, c.Config.Images.Bundles[id])
	c.Config.Images.Bundles[id] = merged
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
	if p.previous != nil {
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
		if err := register(p.sourceID, &p.source); err != nil {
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
	if err != nil || !created || !changed {
		return nil, err
	}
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
	return nil, nil
}
