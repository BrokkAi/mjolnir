package controller

import (
	"errors"
	"log/slog"
	"maps"
	"reflect"

	"github.com/BrokkAi/mjolnir/go/internal/core"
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
	config := cloneProjectConfig(original)
	id, notices, err := addProjectSources(&config, sources, discovered)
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
		accepted, err := mjimport.Snapshot(&old, projectCatalogExecutor(), true)
		if err != nil {
			return nil, err
		}
		p.previous = &accepted
	}
	project, err := mjimport.Snapshot(&bundle, projectCatalogExecutor(), false)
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
			if err := checkBundleSSHLogins(canonical, &configured, &project.Bundle); err != nil {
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

// apply preserves unrelated settings saved while discovery was running.
// An identical launch may already have installed exactly this edit.
func (p *LaunchProject) apply(config *core.Config) (bool, error) {
	matches := func(other core.Config) bool {
		return reflect.DeepEqual(config.Bundles, other.Bundles) && reflect.DeepEqual(config.Images, other.Images)
	}
	if matches(p.Config) {
		return false, nil
	}
	if !matches(p.original) {
		return false, p.changed()
	}
	candidate := cloneProjectConfig(p.Config)
	config.Bundles, config.Images = candidate.Bundles, candidate.Images
	return true, nil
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
	return p.storeProjects(tx.StoreCatalogProject, session.Project)
}

func (p *LaunchProject) storeProjects(save func(string, *core.ProjectBundleSnapshot, bool) (string, error), launch *core.ProjectBundleSnapshot) error {
	if p.previous != nil {
		if _, err := save(p.sourceID, p.previous, true); err != nil {
			return err
		}
	}
	register := func(id string, project *core.ProjectBundleSnapshot) error {
		canonical, err := save(id, project, true)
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
func admitLaunchProject(p *LaunchProject, session *core.SessionRecord, save func(store.RegisterProject) (bool, error)) error {
	fresh, guard, err := core.ConfigLoadLocked()
	if err != nil {
		return err
	}
	defer guard.Close() //nolint:errcheck // Closing releases the file lock.
	changed, err := p.apply(&fresh)
	if err != nil {
		return err
	}
	target, err := fresh.EnsureTargetEnabled(session.TargetTemplateID)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(target, p.Config.Targets[session.TargetTemplateID]) ||
		!reflect.DeepEqual(fresh.Profiles[session.LastProfile], p.Config.Profiles[session.LastProfile]) ||
		!reflect.DeepEqual(fresh.Github, p.Config.Github) ||
		!reflect.DeepEqual(fresh.Subagents, p.Config.Subagents) {
		return core.RefusalPreconditionf("Target %s configuration changed during launch admission", session.TargetTemplateID)
	}
	if err := fresh.Validate(); err != nil {
		return err
	}
	created, err := save(p.register)
	if err != nil || !created || !changed {
		return err
	}
	_, _, err = core.ConfigUpdateLocked(guard, func(config *core.Config) (struct{}, error) {
		config.Bundles, config.Images = fresh.Bundles, fresh.Images
		return struct{}{}, nil
	})
	if err != nil {
		// The session and its accepted snapshot are already durable. A
		// refusal here would invite a retry and create a duplicate session.
		slog.Error("could not save the registered session's project to configuration", "session_id", session.ID, "bundle_id", session.BundleID, "error", err)
	}
	return nil
}
