// Port of the `#[cfg(test)]` module of mj-session-runtime/src/worker_client/credential_targets.rs.

package sessionruntime

import (
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/workerlaunch"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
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

// #2782. The staged home belongs to the running worker even after a profile
// edit or a change to the daemon environment used by the next launch.
func TestCredentialSyncKeepsClaudeLaunchChoice(t *testing.T) {
	const (
		id      = "0123456789abcdef0123456789abcdef"
		bedrock = "CLAUDE_CODE_USE_BEDROCK"
		vertex  = "CLAUDE_CODE_USE_VERTEX"
		ref     = "MJ_TEST_CLAUDE_SYNC_2782"
	)
	for _, tc := range []struct {
		name, launched, targetRef string
		profileBedrock, legacy    bool
	}{
		{name: "login then Bedrock profile", profileBedrock: true},
		{name: "Bedrock then login profile", launched: bedrock},
		{name: "login then Vertex reference enabled", targetRef: vertex},
		{name: "Vertex reference disabled", launched: vertex, targetRef: vertex},
		{name: "login missing unrelated reference", targetRef: "EDITOR"},
		{name: "legacy login missing unrelated reference", targetRef: "EDITOR", legacy: true},
		{name: "legacy login missing AWS key", targetRef: "AWS_ACCESS_KEY_ID", legacy: true},
		{name: "login missing AWS key", targetRef: "AWS_ACCESS_KEY_ID"},
		{"Bedrock missing unrelated reference", bedrock, "EDITOR", true, false},
		{"legacy Bedrock missing unrelated reference", bedrock, "EDITOR", true, true},
		{"Bedrock missing AWS region", bedrock, "AWS_REGION", true, false},
		{"legacy Bedrock missing target AWS profile", bedrock, "AWS_PROFILE", true, true},
		{"legacy role withdrawal", bedrock, "AWS_SECRET_ACCESS_KEY", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := core.DefaultConfig()
			config.Targets["localhost"] = core.TargetTemplateLocalBare{}
			profile := core.NewHarnessProfile(core.HarnessKindClaude, t.TempDir())
			if tc.profileBedrock {
				profile.Environment.Insert(bedrock, "1")
			}
			if tc.targetRef == "AWS_SECRET_ACCESS_KEY" {
				profile.AWS = &core.AwsRoleConfig{RoleARN: "arn:aws:iam::123456789012:role/edited"}
			}
			config.Profiles["claude"] = profile
			session := store.CheckpointTestSession(id)
			session.TargetTemplateID = "localhost"
			session.LastProfile = "claude"
			session.HarnessKind = core.HarnessKindClaude
			session.Target = core.TargetLocatorSshBare{Host: "source", Workspace: "/work/" + id}
			project := "/workspace"
			session.ProjectDirectory = &project
			settings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
			settings.Kind = core.TargetTemplateSshBare{}.KindName()
			settings.Connection = core.TargetConnectionSsh{SSH: core.SshConnection{Host: "source", Os: core.SshHostOsPosix}}
			if tc.targetRef != "" {
				settings.EnvironmentReferences = map[string]core.EnvironmentValue{tc.targetRef: core.EnvironmentValueFromEnv{Value: ref}}
				if tc.targetRef == vertex {
					value := "1"
					if tc.launched == vertex {
						value = "0"
					}
					t.Setenv(ref, value)
				} else if _, err := settings.LaunchEnvironment(); err == nil {
					t.Fatal("expected a missing target reference")
				}
			}
			session.TargetRuntime = &settings
			if !tc.legacy {
				launchedEnv := map[string]string{}
				if tc.launched != "" {
					launchedEnv[tc.launched] = "1"
				}
				launch := core.WorkerLaunchConfig{Harness: session.HarnessKind, HarnessHome: "/profile", Environment: launchedEnv}
				if tc.launched == bedrock {
					workerstaging.ApplyAwsLaunchEnvironment(launchedEnv, launch.HarnessHome, &core.AwsCredentialSource{Environment: map[string]string{"AWS_PROFILE": "original"}}, core.SshHostOsPosix)
				}
				provider := launch.LaunchCredentials(core.SshHostOsPosix)
				session.LaunchedAwsProvider = &provider
			}
			pinned := tc.launched == bedrock && tc.targetRef != "AWS_PROFILE"
			if pinned {
				staged := "original"
				session.StagedAwsProfile = &staged
			}
			var state core.StateState
			state.Sessions.Insert(id, session)
			targets := CredentialSyncTargetsFromSources(&config, &state, nil, StagedCredentialSessions{id: workerlaunch.StagedProfileOwned})
			if len(targets) != 1 {
				t.Fatalf("got %d sync targets, want one", len(targets))
			}
			got := targets[0]
			if !got.SyncGithubToken || got.SkillsScope != core.SkillsScopeIsolated {
				t.Errorf("GitHub sync = %v, skills scope = %v", got.SyncGithubToken, got.SkillsScope)
			}
			if got.SkipsLoginFileSync != (tc.launched != "") {
				t.Errorf("skips login = %v, launch switch = %q", got.SkipsLoginFileSync, tc.launched)
			}
			if (tc.targetRef == "AWS_ACCESS_KEY_ID" || tc.targetRef == "AWS_PROFILE") && got.AwsCredentials != nil {
				t.Error("unexpected AWS forwarding")
			}
			if profile.AWS != nil {
				if aws := got.AwsCredentials; aws == nil || aws.Role == nil || aws.Mints {
					t.Error("missing reference must allow withdrawal only")
				}
			} else if pinned && tc.targetRef != "" {
				if aws := got.AwsCredentials; aws == nil || !aws.Mints || aws.Environment["AWS_PROFILE"] != "original" {
					t.Error("lost staged AWS profile sync")
				}
			}
		})
	}
}
