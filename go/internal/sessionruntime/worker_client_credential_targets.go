// Port of mj-session-runtime/src/worker_client/credential_targets.rs.

// Which sessions the daemon keeps supplied with credentials.

package sessionruntime

import (
	"context"
	"fmt"
	"log/slog"
	"sync"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/workerlaunch"
)

// StagedCredentialSessions maps a session id to who owns its staged profile
// home.
type StagedCredentialSessions = map[string]workerlaunch.StagedProfileOwnership

// CredentialSyncTargets are the sessions whose worker can answer credential
// requests right now. Sessions still provisioning or already disconnected
// would only produce connection errors, so they stay out.
//
// Every session runs from a staged home of its own, on this machine as on any
// other target, so each one is reconciled the same way. The one exception is
// a local session an earlier release started from the profile home itself. Its
// worker still reads that home, so a push would replace the person's own
// skills tree; it is left out until it is next staged (see
// `workerlaunch.LocalProfileHomes`). A local session whose login file links
// to the profile's own keeps its skills sync but skips the login file, which
// is already the profile's.
func CredentialSyncTargets(config *core.Config, state *core.StateState) []core.CredentialSyncTarget {
	schemes := make(map[string]bool, len(config.Profiles))
	for id, profile := range config.Profiles {
		if profile.Kind != core.HarnessKindCodex {
			continue
		}
		schemes[id] = !profile.AuthScheme().SyncsLogin()
	}
	return CredentialSyncTargetsWithAuth(config, state, schemes)
}

func CredentialSyncTargetsWithAuth(config *core.Config, state *core.StateState, schemes map[string]bool) []core.CredentialSyncTarget {
	return CredentialSyncTargetsFromSources(config, state, schemes, StagedCredentialSessionsOf(config, state))
}

func StagedCredentialSessionsOf(config *core.Config, state *core.StateState) StagedCredentialSessions {
	return StagedCredentialSessionsWithCache(context.Background(), config, state, nil, false)
}

// StagedCredentialSessionsWithCache returns owned homes. With an attachment
// owner (wakes), remote probes run independently and their cached
// observations are reused until reconnect. ctx cancels the probes.
func StagedCredentialSessionsWithCache(ctx context.Context, config *core.Config, state *core.StateState, wakes *CredentialWakes, reprobeNonOwned bool) StagedCredentialSessions {
	var remote, local []*core.SessionRecord
	for session := range state.Sessions.Values() {
		if !SessionTargetIsPollable(session) || session.State == core.SessionStateDisconnected {
			continue
		}
		_, hostBare := session.Target.(core.TargetLocatorSshHostBare)
		if hostBare && !session.HarnessKind.NestedHome() {
			remote = append(remote, session)
		} else {
			local = append(local, session)
		}
	}
	staged := StagedCredentialSessions{}
	resolver := core.NewCodexProviderResolver()
	for _, session := range local {
		if ownership, known := workerlaunch.ProbeStagedHomeOnTargetWithResolver(session, config, core.ProcessExecutor{}, resolver); known && ownership.OwnsHome() {
			staged[session.ID] = ownership
		}
	}
	if wakes != nil {
		for _, session := range remote {
			if ownership, known := wakes.CachedOrSpawnProfileProbe(ctx, session, config, reprobeNonOwned); known && ownership.OwnsHome() {
				staged[session.ID] = ownership
			}
		}
		return staged
	}
	type observation struct {
		ownership workerlaunch.StagedProfileOwnership
		owned     bool
	}
	observed := make([]observation, len(remote))
	var tasks sync.WaitGroup
	for index, session := range remote {
		tasks.Add(1)
		go func() {
			defer tasks.Done()
			defer func() {
				if recovered := recover(); recovered != nil {
					slog.Error("credential profile observation panicked", "panic", fmt.Sprint(recovered))
				}
			}()
			ownership, known := workerlaunch.ProbeStagedHomeOnTarget(session, config, core.ProcessExecutor{})
			observed[index] = observation{ownership: ownership, owned: known && ownership.OwnsHome()}
		}()
	}
	tasks.Wait()
	for index, session := range remote {
		if observed[index].owned {
			staged[session.ID] = observed[index].ownership
		}
	}
	return staged
}

// CredentialSyncTargetsFromSources is the sync target of each staged session.
// schemes says, per Codex profile, whether the login file sync skips it: that
// answer comes from files the caller has parsed. Any other profile's comes
// from its environment. Claude also sees the target's provider selection.
func CredentialSyncTargetsFromSources(config *core.Config, state *core.StateState, schemes map[string]bool, staged StagedCredentialSessions) []core.CredentialSyncTarget {
	targets := []core.CredentialSyncTarget{}
	resolver := core.NewCodexProviderResolver()
	for session := range state.Sessions.Values() {
		ownership, ok := staged[session.ID]
		if !ok || !ownership.OwnsHome() {
			continue
		}
		profile, ok := config.Profiles[session.LastProfile]
		if !ok {
			continue
		}
		spec, err := workerlaunch.ReconnectCommand(config, state, session.ID)
		if err != nil {
			slog.Warn("could not build credential sync target", "error", err, "session_id", session.ID)
			continue
		}
		awsCredentials, err := workerlaunch.AwsCredentialSyncSource(config, state, session.ID)
		if err != nil {
			slog.Warn("could not select AWS credential sync source", "error", err, "session_id", session.ID)
			continue
		}
		if session.Target == nil {
			continue
		}
		hostOS := session.HostOS(config)
		var skipsLogin bool
		if profile.Kind == core.HarnessKindCodex {
			if skipsLogin, ok = schemes[session.LastProfile]; !ok {
				continue
			}
		} else {
			site := core.ProfileOnlySite(hostOS)
			if profile.Kind == core.HarnessKindClaude {
				settings, err := session.TargetRuntimeSettings(config)
				if err != nil {
					slog.Warn("could not resolve credential sync target settings", "error", err, "session_id", session.ID)
					continue
				}
				site, err = settings.LaunchSite()
				if err != nil {
					slog.Warn("could not resolve credential sync launch site", "error", err, "session_id", session.ID)
					continue
				}
			}
			skipsLogin = !profile.AuthSchemeAt(resolver, site).SyncsLogin()
		}
		skipsLogin = syncSkipsLoginFileWithResolver(&profile, session, skipsLogin, ownership, resolver)
		targets = append(targets, core.CredentialSyncTarget{
			SessionID:          session.ID,
			ProfileID:          session.LastProfile,
			Harness:            profile.Kind,
			ProfileHome:        profile.Home,
			SkillSources:       core.CanonicalSkillSources(profile.Kind),
			AwsCredentials:     awsCredentials,
			SkipsLoginFileSync: skipsLogin,
			Github:             config.Github,
			SyncGithubToken:    !session.NoGithubCredentials && TargetSyncsGithubToken(session.Target),
			HostOS:             hostOS,
			SkillsScope:        session.Target.SkillsScope(),
			Spec:               spec,
		})
	}
	return targets
}

// syncSkipsLoginFile is whether the sync leaves a session's login file alone:
// the profile signs in some other way, or the session's login is a link. One
// answer, from LoginCustody, from one observation of the staged login.
//
// That observation has one owner per target. A local target is read now: the
// fresh probe decides, and an earlier answer cached in ownership never
// overrides it, or a link that has since become a regular copy would be
// skipped. An SSH host-bare target cannot be read from here, so the remote
// probe's answer (ownership) is the observation.
func syncSkipsLoginFileWithResolver(profile *core.HarnessProfile, session *core.SessionRecord, schemeSkips bool, ownership workerlaunch.StagedProfileOwnership, resolver *core.CodexProviderResolver) bool {
	owning := workerlaunch.ProfileLoginFileWithResolver(profile, resolver)
	var observation core.LinkObservation
	if _, local := session.Target.(core.TargetLocatorLocalBare); local {
		observation = workerlaunch.ObserveLocalStagedLogin(session, profile.Kind)
	} else if ownership == workerlaunch.StagedProfileOwnedSharedLogin {
		observation = core.LinkObservationLink{PointsAt: nil}
	} else {
		observation = core.LinkObservationRegular{}
	}
	return core.LoginCustody(
		profile.Kind,
		core.StagedLoginMayLink,
		core.TargetKindLocalBare,
		core.LoginSchemeFromCachedSkip(profile.Kind, schemeSkips),
		observation,
		owning,
	).SkipsLoginFileSync()
}

func TargetSyncsGithubToken(target core.TargetLocator) bool {
	return target != nil
}
