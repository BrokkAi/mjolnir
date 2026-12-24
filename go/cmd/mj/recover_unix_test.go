//go:build unix

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// TestLatchRelayChildServesStdio is the stand-in worker relay that a test's
// `ssh` runs (controller.LatchRelayChildTest). Run on its own it does nothing.
func TestLatchRelayChildServesStdio(t *testing.T) {
	worker.ServeLatchRelay()
}

// A bare SSH worker that recorded no workspace is adopted at a path derived
// from the current workspace_prefix. Both commands say so, because `recover
// adopt` can be run without reading a scan (#2377).
func TestRecoverSaysWhenAWorkspaceIsAGuess(t *testing.T) {
	storage := upgradeStorage(t)
	tools := filepath.Join(storage.path(), "tools")
	project := filepath.Join(storage.path(), "project")
	relay := filepath.Join(storage.path(), "relay")
	home := filepath.Join(storage.path(), "user")
	for _, path := range []string{tools, project, relay, home} {
		if err := os.MkdirAll(path, 0o777); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "start"},
	} {
		command := exec.Command("git", args...)
		command.Dir = project
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
	}
	const sessionID = core.LatchRelaySession
	marker := filepath.Join(storage.path(), "marker")
	core.InstallFakeCommand(tools, "ssh", fmt.Sprintf(`case " $* " in *" -O "*) exit 0 ;; esac
case "$*" in
  *"'find'"*) printf '.local/share/hel/workers/%[1]s/ownership.json\n' ;;
  *ownership.json*) cat %[2]s ;;
  *proxy*) %[3]s ;;
esac
`, sessionID, core.PosixQuote(marker), controller.LatchRelayProxyCommand(relay)))

	// The scan also asks the engines of this machine's own targets.
	for _, engine := range []string{"docker", "podman", "container"} {
		core.InstallFakeCommand(tools, engine, "case \"$1\" in ps|list) echo '[]' ;; *) exit 1 ;; esac\n")
	}

	config := core.DefaultConfig()
	config.Phone.Enabled = false
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, filepath.Join(home, ".codex"))
	config.Bundles["project"] = core.ProjectBundle{PrimaryRepo: "project", Repositories: []core.ProjectRepository{{ID: "project", Local: &project, Destination: "project"}}}
	config.Targets["box"] = core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "box.test"}, Permissions: core.PermissionModeGuardian, WorkspacePrefix: "/srv"}
	if err := config.SaveTo(filepath.Join(storage.path(), "config/config.toml")); err != nil {
		t.Fatal(err)
	}
	recover := func(args ...string) (string, string) {
		t.Helper()
		command := upgradeCommand(t, storage, append([]string{"recover"}, args...)...)
		agentIsolationUnder(t, storage.path()).apply(command)
		setEnv(command, "HOME", home)
		setEnv(command, "LC_ALL", "C")
		setEnv(command, "PATH", tools+":/usr/bin:/bin")
		output := runCaptured(t, command)
		if !output.Status.Success() {
			t.Fatalf("recover %v: %s", args, output.Stderr)
		}
		return string(output.Stdout), string(output.Stderr)
	}

	// The first scan starts the daemon and names this instance.
	stdout, _ := recover("scan", "--json")
	var scan core.RecoveryScan
	if err := json.Unmarshal([]byte(stdout), &scan); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, fmt.Appendf(nil,
		`{"version":3,"workspace_id":"default","session_id":%[1]q,"profile_id":"codex","bundle_id":"project","target_template_id":"box","instance_id":%[2]q}{"session_id":%[1]q,"orchestrator":false,"oracle":false}`,
		sessionID, scan.InstanceID), 0o666); err != nil {
		t.Fatal(err)
	}

	warning := "warning: worker " + sessionID + " recorded no usable workspace. Mjolnir assumes /srv/" + sessionID +
		", from the current workspace_prefix of target box. If that setting has changed since the session was created, closing the adopted session leaves its real workspace behind.\n"
	stdout, stderr := recover("scan")
	if want := sessionID + "\tbox\tthis instance\townership verified\n"; stdout != want {
		t.Errorf("scan printed %q, want %q", stdout, want)
	}
	if want := warning + "note: if a target's settings have changed, put the old ones back before you adopt the worker, or adopt it through the target it was created on\n"; stderr != want {
		t.Errorf("scan warned %q, want %q", stderr, want)
	}
	stdout, stderr = recover("adopt", "--session", sessionID, "--target", "box")
	if want := "adopted worker " + sessionID + "\n"; stdout != want {
		t.Errorf("adopt printed %q, want %q", stdout, want)
	}
	if want := "adopted worker " + sessionID + "; reattaching\n" + warning; !strings.HasSuffix(stderr, want) {
		t.Errorf("adopt warned %q, want %q", stderr, want)
	}
}
