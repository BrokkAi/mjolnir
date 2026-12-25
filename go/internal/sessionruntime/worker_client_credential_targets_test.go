// Port of the `#[cfg(test)]` module of mj-session-runtime/src/worker_client/credential_targets.rs.

package sessionruntime

import (
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/workerlaunch"
)

// An SSH host-bare login file can still symlink to a personal home.
func TestHostBareSharedLoginSkipsLoginButKeepsOtherSyncs(t *testing.T) {
	id := "0123456789abcdef0123456789abcdef"
	config := core.DefaultConfig()
	config.Targets["localhost"] = core.TargetTemplateLocalBare{}
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, "/profile")
	session := store.CheckpointTestSession(id)
	session.TargetTemplateID = "localhost"
	projectDirectory := "/workspace"
	session.ProjectDirectory = &projectDirectory
	session.Target = core.TargetLocatorSshHostBare{Host: "source", DataRoot: "/remote"}
	runtimeSettings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
	runtimeSettings.Kind = "ssh-host-bare"
	runtimeSettings.Connection = core.TargetConnectionSsh{SSH: core.SshConnection{Host: "source"}}
	session.TargetRuntime = &runtimeSettings
	var state core.StateState
	state.Sessions.Insert(id, session)
	schemes := map[string]bool{"codex": false}
	for _, test := range []struct {
		ownership workerlaunch.StagedProfileOwnership
		skip      bool
	}{
		{workerlaunch.StagedProfileOwned, false},
		{workerlaunch.StagedProfileOwnedSharedLogin, true},
	} {
		staged := StagedCredentialSessions{id: test.ownership}
		targets := CredentialSyncTargetsFromSources(&config, &state, schemes, staged)
		if len(targets) != 1 {
			t.Fatalf("targets: %d", len(targets))
		}
		if targets[0].SkipsLoginFileSync != test.skip {
			t.Fatalf("skips login file sync: %v", targets[0].SkipsLoginFileSync)
		}
		if !targets[0].SyncGithubToken {
			t.Fatal("the GitHub token is not synced")
		}
		if targets[0].SkillsScope != core.SkillsScopeIsolated {
			t.Fatalf("skills scope: %v", targets[0].SkillsScope)
		}
	}
	shared := StagedCredentialSessions{id: workerlaunch.StagedProfileSharedHome}
	if got := CredentialSyncTargetsFromSources(&config, &state, schemes, shared); len(got) != 0 {
		t.Fatalf("a shared home is a target: %v", got)
	}
}

// The session's host decides which of the profile's variables count, whatever
// system this machine runs.
//
// Hard-won: #1322: every non-Codex profile was synced, so the poller pulled an OpenCode session's staged logins into the profile home.
func TestEveryHarnessSkipsLoginFileSyncAsItsAuthSchemeOnTheSessionsHostSays(t *testing.T) {
	const id = "0123456789abcdef0123456789abcdef"
	home := t.TempDir()
	config := core.DefaultConfig()
	config.Targets["localhost"] = core.TargetTemplateLocalBare{}
	for _, kind := range core.HarnessKindAll {
		config.Profiles[kind.ID()] = core.NewHarnessProfile(kind, filepath.Join(home, kind.ID()))
	}
	for name, profile := range map[string]struct {
		kind        core.HarnessKind
		environment map[string]string
	}{
		"target-bedrock": {core.HarnessKindClaude, nil},
		"bedrock":        {core.HarnessKindClaude, map[string]string{"CLAUDE_CODE_USE_BEDROCK": "1"}},
		"bedrock-mixed":  {core.HarnessKindClaude, map[string]string{"Claude_Code_Use_Bedrock": "1"}},
		"copilot-mixed":  {core.HarnessKindCopilot, map[string]string{"Copilot_GitHub_Token": "token"}},
	} {
		harness := core.NewHarnessProfile(profile.kind, filepath.Join(home, name))
		harness.Environment = core.EnvironmentFromMap(profile.environment)
		config.Profiles[name] = harness
	}
	schemes := map[string]bool{"codex": false}
	for _, host := range []core.SshHostOs{core.SshHostOsPosix, core.SshHostOsWindows} {
		workspace := "/work/" + id
		if host.IsWindows() {
			workspace = `C:\work\` + id
		}
		skips := map[string]bool{}
		for name, profile := range config.Profiles {
			session := store.CheckpointTestSession(id)
			session.TargetTemplateID = "localhost"
			session.LastProfile = name
			session.HarnessKind = profile.Kind
			projectDirectory := "/workspace"
			session.ProjectDirectory = &projectDirectory
			session.Target = core.TargetLocatorSshBare{Host: "source", Workspace: workspace}
			settings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
			settings.Kind = core.TargetTemplateSshBare{}.KindName()
			if name == "target-bedrock" {
				settings.Environment = map[string]string{"CLAUDE_CODE_USE_BEDROCK": "1"}
			}
			settings.Connection = core.TargetConnectionSsh{SSH: core.SshConnection{Host: "source", Os: host}}
			session.TargetRuntime = &settings
			var state core.StateState
			state.Sessions.Insert(id, session)
			targets := CredentialSyncTargetsFromSources(&config, &state, schemes,
				StagedCredentialSessions{id: workerlaunch.StagedProfileOwned})
			if len(targets) != 1 {
				t.Fatalf("%q %s: targets: %d", host, name, len(targets))
			}
			if targets[0].HostOS != host {
				t.Errorf("%q %s: host system = %q", host, name, targets[0].HostOS)
			}
			skips[name] = targets[0].SkipsLoginFileSync
			if want := !profile.AuthSchemeAt(nil, core.LaunchSite{OS: host, Environment: settings.Environment}).SyncsLogin(); skips[name] != want {
				t.Errorf("%q %s: skips login file sync = %v, want %v", host, name, skips[name], want)
			}
		}
		for name, want := range map[string]bool{
			"target-bedrock": true, "claude": false, "opencode": false, "bedrock": true, "bedrock-mixed": host.IsWindows(), "copilot-mixed": host.IsWindows(),
		} {
			if skips[name] != want {
				t.Errorf("%q %s: skips login file sync = %v, want %v", host, name, skips[name], want)
			}
		}
	}
}
