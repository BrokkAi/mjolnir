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
	config := core.DefaultConfig()
	for _, optedOut := range []bool{false, true} {
		session.NoProjectMemory = optedOut
		launch, memory, _, err := WorkerLaunchConfig(&session, &profile, nil, &locator, LaunchWorkspace{SessionID: sessionID}, &settings, &config)
		if err != nil {
			t.Fatal(err)
		}
		if (launch.ProjectMemory != nil) == optedOut || (memory != nil) == optedOut {
			t.Fatalf("opted out=%v, launch memory=%v, staged memory=%v", optedOut, launch.ProjectMemory, memory)
		}
	}
}
