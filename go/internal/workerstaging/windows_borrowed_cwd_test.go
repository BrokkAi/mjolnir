package workerstaging

import (
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestWindowsBorrowedChildUsesTargetPathRules(t *testing.T) {
	if err := core.ValidateBareProjectPath(core.SshHostOsWindows, `\\server\share\repo`); err != nil {
		t.Fatalf("a network path is refused as an SSH project: %v", err)
	}
	const sessionID = "0123456789abcdef0123456789abcdef"
	project := `C:\work\repo`
	locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "test", Os: core.SshHostOsWindows}, Workspace: "workspace/" + sessionID}
	session := store.CheckpointTestSession(sessionID)
	session.ProjectDirectory = &project
	session.Target = core.TargetLocatorSshBare{Host: "test", Workspace: "workspace/" + sessionID}
	profile := codexLoginProfile(t, filepath.Join(t.TempDir(), "profile"), "chatgpt")
	settings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
	config := core.DefaultConfig()
	for _, tc := range []struct {
		name  string
		steps []string
		want  string
	}{
		{"absolute reviewer directory", []string{`C:\work\repo`}, `C:\work\repo`},
		{"absolute different drive", []string{`D:\other\repo`}, `D:\other\repo`},
		{"rooted path retains drive", []string{`\other`}, `C:\other`},
		{"drive-relative path uses drive root", []string{`C:child`}, `C:\child`},
		{"absolute UNC", []string{`\\server\share\repo`}, `\\server\share\repo`},
		{"absolute slash UNC", []string{`//server/share/repo`}, `\\server\share\repo`},
		{"verbatim drive", []string{`\\?\C:\work\repo`}, `\\?\C:\work\repo`},
		{"verbatim UNC", []string{`\\?\UNC\server\share\repo`}, `\\?\UNC\server\share\repo`},
		{"relative directory", []string{`nested`, `child`}, `C:\work\repo\nested\child`},
		{"absolute then relative", []string{`D:\other`, `child`}, `D:\other\child`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			launch, _, _, err := WorkerLaunchConfig(&session, &profile, nil, &locator, LaunchWorkspace{SessionID: sessionID, WorkingDirectories: tc.steps}, &settings, &config)
			if err != nil {
				t.Fatal(err)
			}
			if launch.Cwd != tc.want {
				t.Fatalf("child cwd = %q, want %q", launch.Cwd, tc.want)
			}
		})
	}
}
