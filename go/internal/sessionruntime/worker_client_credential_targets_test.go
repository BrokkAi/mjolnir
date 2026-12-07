// Port of the `#[cfg(test)]` module of mj-session-runtime/src/worker_client/credential_targets.rs.

package sessionruntime

import (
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
