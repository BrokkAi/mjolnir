package workerstaging

import (
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestWindowsLaunchIncludesProjectMemoryUnlessOptedOut(t *testing.T) {
	const sessionID = "0123456789abcdef0123456789abcdef"
	project := `C:\work\repo`
	ssh := core.SshTarget{Destination: "test", Os: core.SshHostOsWindows}
	locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &ssh, Workspace: "workspace/" + sessionID}
	session := store.CheckpointTestSession(sessionID)
	session.ProjectDirectory = &project
	session.Target = core.TargetLocatorSshBare{Host: "test", Workspace: "workspace/" + sessionID}
	profile := codexLoginProfile(t, filepath.Join(t.TempDir(), "profile"), "chatgpt")
	settings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
	settings.ToolCache = &core.ToolCachePlacement{
		Directory: "D:\\shared cache",
		NxHome:    "C:\\Users\\builder\\.nx",
	}
	config := core.DefaultConfig()
	var projectKey string
	for _, optedOut := range []bool{false, true} {
		session.NoProjectMemory = optedOut
		launch, memory, _, err := WorkerLaunchConfig(&session, &profile, nil, &locator, LaunchWorkspace{SessionID: sessionID}, &settings, &config)
		if err != nil {
			t.Fatal(err)
		}
		if (launch.ProjectMemory != nil) == optedOut || (memory != nil) == optedOut {
			t.Fatalf("opted out=%v, launch memory=%v, staged memory=%v", optedOut, launch.ProjectMemory, memory)
		}
		// The shared cache uses the same project identity even without memory.
		if !optedOut {
			projectKey = memory.ProjectKey
		}
		for _, env := range []map[string]string{launch.Environment, launch.TargetEnvironment} {
			if env["MJ_TOOL_CACHE_DIR"] != settings.ToolCache.Directory || env["MJ_NX_HOME_DIR"] != settings.ToolCache.NxHome ||
				env["MJ_TOOL_CACHE_HOME"] != ".local\\share\\hel\\workers\\"+sessionID+"\\tool-cache" ||
				projectKey == "" || env["MJ_TOOL_CACHE_PROJECT"] != projectKey {
				t.Fatalf("opted out=%v, unexpected cache placement %q, %q, %q, %q", optedOut, env["MJ_TOOL_CACHE_DIR"], env["MJ_NX_HOME_DIR"], env["MJ_TOOL_CACHE_HOME"], env["MJ_TOOL_CACHE_PROJECT"])
			}
		}
	}
}
