//go:build unix

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// TestLatchRelayChildServesStdio is the stand-in worker relay that a test's
// `ssh` runs (controller.LatchRelayChildTest). Run on its own it does nothing.
func TestLatchRelayChildServesStdio(t *testing.T) {
	worker.ServeLatchRelay()
}

// withoutReadinessWait is what an adoption wrote to stderr without the wait
// that can follow it: reattaching says so when it meets the daemon's own
// readiness observation of the worker, which depends on how fast each runs.
func withoutReadinessWait(stderr string) string {
	return strings.TrimSuffix(stderr, "Waiting for worker readiness observation to stop.\n")
}

// A worker whose target was renamed is listed once and adopted without flags,
// on either of two targets that reach it (#2362, #2377). The scan says that it
// chose the target, and names the other. Where a bare SSH
// worker's files are can be a guess. Both commands say so, because `recover
// adopt` can be run without reading a scan.
func TestRecoverAdoptsARenamedTargetsWorkerAndSaysWhatItGuessed(t *testing.T) {
	t.Parallel()
	const sessionID = core.LatchRelaySession
	layer := core.TargetTemplateLocalPodman{ContainerTemplate: core.ContainerTemplate{Image: "unused", PullPolicy: core.ImagePullPolicyNever, WorkspaceStorage: core.PodmanWorkspaceStorageContainerLayer{}}}
	volume := core.TargetTemplateLocalPodman{ContainerTemplate: core.ContainerTemplate{Image: "unused", PullPolicy: core.ImagePullPolicyNever, WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{}}}
	const renamed = "note: worker " + sessionID +
		" was created on target old-name, but it is listed under box-a, the first target that reaches it. Other targets that reach it: %s. Use --target to adopt it through one of those.\n"
	// Podman on this computer is also a built-in target, except on macOS.
	others := "box-b, podman"
	if runtime.GOOS == "darwin" {
		others = "box-b"
	}
	for name, test := range map[string]struct {
		first, second core.TargetTemplate
		// unmarked is a worker without a readable marker. Its adoption has to
		// be told the profile and the project.
		unmarked bool
		// chosen is what the scan says about the target it chose.
		chosen string
		// warning is the one that a guess causes, for a target.
		warning string
	}{
		"bare SSH": {
			first:  core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "box.test"}, Permissions: core.PermissionModeGuardian, WorkspacePrefix: "/srv"},
			second: core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "box.test"}, Permissions: core.PermissionModeYolo, WorkspacePrefix: "/srv"},
			chosen: fmt.Sprintf(renamed, "box-b"),
			warning: "warning: worker " + sessionID + " recorded no usable workspace. Mjolnir assumes /srv/" + sessionID +
				", from the current workspace_prefix of target %s. If that setting has changed since the session was created, closing the adopted session leaves its real workspace behind.\n",
		},
		"Podman": {
			first: layer, second: volume, chosen: fmt.Sprintf(renamed, others),
		},
		"Podman without a marker": {
			first: layer, second: volume, unmarked: true,
			chosen: "note: Mjolnir could not tell which target created worker " + sessionID +
				". It is listed under box-a, the first target that reaches it. Other targets that reach it: " + others + ". Use --target to adopt it through one of those.\n",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			recover, mark, _ := recoverFixture(t, map[string]core.TargetTemplate{"box-a": test.first, "box-b": test.second})
			// The first scan starts the daemon and names this instance.
			stdout, _, _ := recover("scan", "--json")
			var scan core.RecoveryScan
			if err := json.Unmarshal([]byte(stdout), &scan); err != nil {
				t.Fatal(err)
			}
			mark(scan.InstanceID, !test.unmarked)
			resource := ""
			if _, podman := test.first.(core.TargetTemplateLocalPodman); podman {
				container, err := core.ResourceName(sessionID)
				if err != nil {
					t.Fatal(err)
				}
				resource = "\t" + container
			}
			metadata, adopt := "ownership verified", []string{"adopt", "--session", sessionID, "--target", "box-b"}
			if test.unmarked {
				metadata, adopt = "v1 resource; profile and bundle unknown", append(adopt, "--profile", "codex", "--bundle", "project")
			}

			stdout, stderr, ok := recover("scan")
			if want := sessionID + "\tbox-a\tthis instance\t" + metadata + resource + "\n"; !ok || stdout != want {
				t.Errorf("scan printed %q, want %q", stdout, want)
			}
			warned, adopting := test.chosen, ""
			if test.warning != "" {
				warned += fmt.Sprintf(test.warning, "box-a") + "note: if a target's workspace_prefix has changed, put the old value back before you adopt the worker\n"
				adopting = "warning: worker " + sessionID + " recorded no usable workspace. Mjolnir assumed /srv/" + sessionID +
					", from the workspace_prefix that target box-b had when the worker was adopted. If the session was created with another prefix, closing it leaves its real workspace behind.\n"
			}
			if stderr != warned {
				t.Errorf("scan warned %q, want %q", stderr, warned)
			}
			stdout, stderr, ok = recover(adopt...)
			if want := "adopted worker " + sessionID + "\n"; !ok || stdout != want {
				t.Errorf("adopt printed %q, want %q", stdout, want)
			}
			if want := "adopted worker " + sessionID + "; reattaching\n" + adopting; !strings.HasSuffix(withoutReadinessWait(stderr), want) {
				t.Errorf("adopt warned %q, want %q", stderr, want)
			}
		})
	}
}

// The warning about a guessed workspace was lost with the connection of a
// client that left before it read it, and the retry said nothing (#2482).
func TestRecoverAdoptRepeatsAWorkspaceGuessThatNoClientRead(t *testing.T) {
	t.Parallel()
	const sessionID = core.LatchRelaySession
	target := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "box.test"}, Permissions: core.PermissionModeYolo, WorkspacePrefix: "/srv"}
	recover, mark, root := recoverFixture(t, map[string]core.TargetTemplate{"box": target})
	stdout, _, _ := recover("scan", "--json")
	var scan core.RecoveryScan
	if err := json.Unmarshal([]byte(stdout), &scan); err != nil {
		t.Fatal(err)
	}
	mark(scan.InstanceID, true)
	// The connection that prepares the adoption is answered. The one that
	// reattaches, after the record is saved, waits until the client is gone.
	hold := filepath.Join(root, "hold")
	if err := os.WriteFile(hold, nil, 0o666); err != nil {
		t.Fatal(err)
	}
	endpoint, err := client.ReadAPIEndpointFrom(client.APIEndpointPathIn(filepath.Join(root, "data")))
	if err != nil {
		t.Fatal(err)
	}
	daemon, err := client.NewHttpDaemonClient("http://"+endpoint.Address.String(), endpoint.Token)
	if err != nil {
		t.Fatal(err)
	}
	connected, disconnect := context.WithCancel(t.Context())
	defer disconnect()
	installed := false
	err = daemon.AdoptRecovery(connected, client.RecoveryAdoptionRequest{SessionID: sessionID, TargetID: "box"},
		func(event client.RecoveryAdoptionProgress) {
			_, installed = event.(client.RecoveryAdoptionProgressInstalled)
			disconnect()
		})
	if err == nil || !installed {
		t.Fatalf("the client left after installation %v: %v", installed, err)
	}
	// A stopped daemon can no longer finish the first adoption.
	stop := ownTestDaemons(mjCommand(t, "--instance", "upgrade-test", "daemon", "stop"))
	setEnv(stop, "MJ_DATA_DIR", filepath.Join(root, "data"))
	setEnv(stop, "MJ_CONFIG_DIR", filepath.Join(root, "config"))
	if output := runCaptured(t, stop); !output.Status.Success() {
		t.Fatalf("stop the daemon: %s", output.Stderr)
	}
	if err := os.Remove(hold); err != nil {
		t.Fatal(err)
	}
	// The retry repeats the recorded guess. It does not guess again.
	configured := filepath.Join(root, "config", "config.toml")
	config, err := os.ReadFile(configured)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configured, bytes.ReplaceAll(config, []byte("/srv"), []byte("/changed")), 0o666); err != nil {
		t.Fatal(err)
	}

	stdout, stderr, ok := recover("adopt", "--session", sessionID, "--target", "box")

	want := "adopted worker " + sessionID + "; reattaching\nwarning: worker " + sessionID +
		" recorded no usable workspace. Mjolnir assumed /srv/" + sessionID +
		", from the workspace_prefix that target box had when the worker was adopted. If the session was created with another prefix, closing it leaves its real workspace behind.\n"
	if !ok || stdout != "adopted worker "+sessionID+"\n" || !strings.HasSuffix(withoutReadinessWait(stderr), want) {
		t.Errorf("the retry printed %q and warned %q, want %q", stdout, stderr, want)
	}

	// A client can lose the end of an adoption that finished. Trying again then
	// says that the session is there, with the warning, and suggests nothing
	// destructive (#2587).
	stdout, stderr, ok = recover("adopt", "--session", sessionID, "--target", "box")

	want = "Error: Mjolnir already has session " + sessionID + ", in state running. Nothing was changed.\n" +
		want[strings.Index(want, "warning: "):]
	if ok || stdout != "" || !strings.HasSuffix(stderr, want) || strings.Contains(stderr, "destroy") {
		t.Errorf("adopting again printed %q and warned %q, want %q", stdout, stderr, want)
	}
}

// Adoption used to record the storage its target configures now, and closing
// the session then left the container's real volume or directory (#2444).
func TestRecoverAdoptRecordsTheWorkspaceStorageItsContainerHas(t *testing.T) {
	t.Parallel()
	const sessionID = core.LatchRelaySession
	container, err := core.ResourceName(sessionID)
	if err != nil {
		t.Fatal(err)
	}
	resource := container + "-workspace"
	podman := func(storage core.PodmanWorkspaceStorage) core.TargetTemplate {
		return core.TargetTemplateLocalPodman{ContainerTemplate: core.ContainerTemplate{Image: "unused", PullPolicy: core.ImagePullPolicyNever, WorkspaceStorage: storage}}
	}
	layer, volume := podman(core.PodmanWorkspaceStorageContainerLayer{}), podman(core.PodmanWorkspaceStoragePodmanVolume{})
	helper := podman(core.PodmanWorkspaceStorageHostHelper{Root: "/srv/work", Helper: []string{"ws", "--now"}})
	mount := func(kind, name, source string) string {
		return fmt.Sprintf(`[{"Type":%q,"Name":%q,"Source":%q,"Destination":"/workspace/%s","Driver":"local","Mode":"","Options":["rbind"],"RW":true,"Propagation":"rprivate"}]`, kind, name, source, sessionID)
	}
	volumeMount, directoryMount := mount("volume", resource, "/volumes/"+resource+"/_data"), mount("bind", "", "/srv/work/"+resource)
	for name, test := range map[string]struct {
		target core.TargetTemplate
		mounts string
		want   core.PodmanWorkspaceLocator
		// refusal is what adopt says when it saves nothing, and french is
		// what it says to a French client.
		refusal, french string
	}{
		"a volume through a target without one":   {target: layer, mounts: volumeMount, want: core.PodmanWorkspaceLocatorVolume{Name: resource}},
		"a volume through a target with a helper": {target: helper, mounts: volumeMount, want: core.PodmanWorkspaceLocatorVolume{Name: resource}},
		"no storage through a volume target":      {target: volume, mounts: "[]", want: core.PodmanWorkspaceLocatorContainerLayer{}},
		"a user's own directory":                  {target: volume, mounts: mount("bind", "", "/home/me/project"), want: core.PodmanWorkspaceLocatorContainerLayer{}},
		"a helper's directory":                    {target: helper, mounts: directoryMount, want: core.PodmanWorkspaceLocatorHostPath{Path: "/srv/work/" + resource, Helper: []string{"ws", "--now"}, Resource: resource}},
		"a helper's directory without its helper": {target: volume, mounts: directoryMount, refusal: `keeps its workspace in /srv/work/` + resource, french: "garde son espace de travail dans /srv/work/" + resource},
		"an inspection that says nothing":         {target: volume, mounts: "", refusal: "could not read where worker", french: "impossible de lire où le worker"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			recover, mark, root := recoverFixture(t, map[string]core.TargetTemplate{"box-a": test.target})
			stdout, _, _ := recover("scan", "--json")
			var scan core.RecoveryScan
			if err := json.Unmarshal([]byte(stdout), &scan); err != nil {
				t.Fatal(err)
			}
			mark(scan.InstanceID, true)
			if err := os.WriteFile(filepath.Join(root, "mounts"), []byte(test.mounts), 0o666); err != nil {
				t.Fatal(err)
			}

			stdout, stderr, ok := recover("adopt", "--session", sessionID, "--target", "box-a")

			state, err := store.LoadStateFrom(filepath.Join(root, "data", "mj.sqlite3"))
			if err != nil {
				t.Fatal(err)
			}
			record := state.Sessions.GetShared(sessionID)
			if test.refusal != "" {
				if ok || stdout != "" || !strings.Contains(stderr, test.refusal) || record != nil {
					t.Fatalf("adopt printed %q, %q and saved %+v", stdout, stderr, record)
				}
				speakFrench(t, root)
				if _, stderr, ok := recover("adopt", "--session", sessionID, "--target", "box-a"); ok || !strings.Contains(stderr, test.french) {
					t.Fatalf("adopt in French printed %q", stderr)
				}
				return
			}
			if !ok || record == nil {
				t.Fatalf("adopt failed or saved nothing: %s", stderr)
			}
			if got := record.Target.(core.TargetLocatorLocalPodman).WorkspaceStorage; !reflect.DeepEqual(got, test.want) {
				t.Fatalf("recorded %#v, want %#v", got, test.want)
			}
		})
	}
}

// A moved session's container has a name of its own, and the recovery scan used
// to look for the original name instead (#2556). A destroy removes a container
// only when --resource names it (#2659).
func TestRecoverAdoptsAMovedSessionsContainer(t *testing.T) {
	t.Parallel()
	const sessionID = core.LatchRelaySession
	moved, err := core.MoveResourceName(sessionID, "a-move")
	if err != nil {
		t.Fatal(err)
	}
	target := core.TargetTemplateLocalPodman{ContainerTemplate: core.ContainerTemplate{Image: "unused", PullPolicy: core.ImagePullPolicyNever, WorkspaceStorage: core.PodmanWorkspaceStorageContainerLayer{}}}
	recover, mark, root := recoverFixture(t, map[string]core.TargetTemplate{"box-a": target})
	stdout, _, _ := recover("scan", "--json")
	var scan core.RecoveryScan
	if err := json.Unmarshal([]byte(stdout), &scan); err != nil {
		t.Fatal(err)
	}
	mark(scan.InstanceID, true)
	original, err := core.ResourceName(sessionID)
	if err != nil {
		t.Fatal(err)
	}
	listContainers(t, root, scan.InstanceID, original, moved)
	row := func(container string) string {
		return sessionID + "\tbox-a\tthis instance\townership verified\t" + container + "\n"
	}
	if stdout, stderr, ok := recover("scan"); !ok || stdout != row(original)+row(moved) {
		t.Fatalf("scan printed %q, %q", stdout, stderr)
	}
	adopt := []string{"adopt", "--session", sessionID, "--target", "box-a"}
	destroy := []string{"destroy", "--session", sessionID, "--target", "box-a", "--confirm", sessionID}
	destroyCommand := func(container string) string {
		return "mj --instance=upgrade-test recover destroy --session '" + sessionID + "' --target 'box-a' --confirm '" + sessionID + "' --resource '" + container + "'"
	}
	destroyRefusal := func(containers ...string) string {
		commands := make([]string, len(containers))
		for index, container := range containers {
			commands[index] = destroyCommand(container)
		}
		return "`mj recover destroy` removes a container or an EC2 instance only when --resource names it. Nothing was changed. To destroy a worker of session " +
			sessionID + " on target box-a, run its command:\n" + strings.Join(commands, "\n") + "\n"
	}
	// Neither command may choose a container by itself.
	for _, test := range []struct {
		command []string
		want    string
	}{
		{adopt, "Session " + sessionID + " has more than one worker on target box-a: " + original + ", " + moved +
			". Nothing was changed. Run the command again and add --resource with the one you mean.\n"},
		{destroy, destroyRefusal(original, moved)},
	} {
		stdout, stderr, ok := recover(test.command...)
		if ok || stdout != "" || !strings.HasSuffix(stderr, test.want) {
			t.Fatalf("%s printed %q, %q, want %q", test.command[0], stdout, stderr, test.want)
		}
		if got := savedContainer(t, root); got != "" {
			t.Fatalf("%s saved the container %q", test.command[0], got)
		}
	}
	if _, stderr, ok := recover(append(adopt, "--resource", " ")...); ok || !strings.Contains(stderr, "--resource is blank") {
		t.Fatalf("adopt took a blank resource: %q", stderr)
	}
	if stdout, stderr, ok := recover(append(adopt, "--resource", moved)...); !ok || savedContainer(t, root) != moved {
		t.Fatalf("adopt printed %q, %q and saved %q", stdout, stderr, savedContainer(t, root))
	}
	// Only the other container is still a leftover.
	if stdout, stderr, ok := recover("scan"); !ok || strings.Contains(stdout, moved) || !strings.HasSuffix(stdout, "; destroy only\t"+original+"\n") {
		t.Fatalf("scan printed %q, %q", stdout, stderr)
	}
	// Adopting the session again suggests destroying the other container, and
	// nothing when the request names the session's own (#2587).
	refusal := "Error: Mjolnir already has session " + sessionID + ", in state running. Nothing was changed."
	leftover := " The session left a worker behind on target box-a. If you do not need that worker's files, destroy it with: " + destroyCommand(original)
	for _, test := range []struct {
		command []string
		want    string
	}{
		{adopt, refusal + leftover + "\n"},
		{append(slices.Clone(adopt), "--resource", original), refusal + leftover + "\n"},
		{append(slices.Clone(adopt), "--resource", moved), refusal + "\n"},
	} {
		if stdout, stderr, ok := recover(test.command...); ok || stdout != "" || !strings.HasSuffix(stderr, test.want) || savedContainer(t, root) != moved {
			t.Errorf("%v printed %q, %q, want %q", test.command, stdout, stderr, test.want)
		}
	}
	// A destroy still does not choose the only one, which a scan read before
	// the adoption would not have singled out.
	if stdout, stderr, ok := recover(destroy...); ok || stdout != "" || !strings.HasSuffix(stderr, destroyRefusal(original)) {
		t.Fatalf("destroy printed %q, %q, want %q", stdout, stderr, destroyRefusal(original))
	}
	used := filepath.Join(root, "used")
	if err := os.Remove(used); err != nil {
		t.Fatal(err)
	}
	if stdout, stderr, ok := recover(append(destroy, "--resource", original)...); !ok {
		t.Fatalf("destroy printed %q, %q", stdout, stderr)
	}
	stopped, err := os.ReadFile(used)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(stopped), original+"\n") {
		t.Fatalf("destroy reached %q", stopped)
	}
}

// The command that an adoption suggests, when its worker is too old to adopt or
// stays busy, reaches that worker's container by name even when the request did
// not name one: the session can have another container by the time it is run
// (#2556). A bare SSH worker has no name to give.
func TestRecoverAdoptAdviceNamesTheContainerItChose(t *testing.T) {
	t.Parallel()
	const sessionID = core.LatchRelaySession
	moved, err := core.MoveResourceName(sessionID, "a-move")
	if err != nil {
		t.Fatal(err)
	}
	for name, test := range map[string]struct {
		target   core.TargetTemplate
		resource string
	}{
		"Podman": {
			target:   core.TargetTemplateLocalPodman{ContainerTemplate: core.ContainerTemplate{Image: "unused", PullPolicy: core.ImagePullPolicyNever, WorkspaceStorage: core.PodmanWorkspaceStorageContainerLayer{}}},
			resource: " --resource '" + moved + "'",
		},
		"bare SSH": {
			target: core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "box.test"}, Permissions: core.PermissionModeYolo, WorkspacePrefix: "/srv"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			recover, mark, root := recoverFixture(t, map[string]core.TargetTemplate{"box-a": test.target})
			stdout, _, _ := recover("scan", "--json")
			var scan core.RecoveryScan
			if err := json.Unmarshal([]byte(stdout), &scan); err != nil {
				t.Fatal(err)
			}
			mark(scan.InstanceID, true)
			listContainers(t, root, scan.InstanceID, moved)
			relay := func(protocol uint32) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(root, "relay-environment"), fmt.Appendf(nil, "%s=1\n%s=%d\n", core.LatchRelayLostHistory, core.LatchRelayMaxProtocol, protocol), 0o666); err != nil {
					t.Fatal(err)
				}
			}
			want := "mj --instance=upgrade-test recover destroy --session '" + sessionID + "' --target 'box-a' --confirm '" + sessionID + "'" + test.resource

			relay(core.RelayLiveBaselineProtocol - 1)
			if stdout, stderr, ok := recover("adopt", "--session", sessionID, "--target", "box-a"); ok || !strings.HasSuffix(stderr, "it cannot be adopted. The agent's work continues on the worker, and its harness session files remain on the target. When you are done, run: "+want+"\n") {
				t.Errorf("adopting a worker that is too old printed %q, %q, want the command %q", stdout, stderr, want)
			}

			relay(core.RelayLiveBaselineProtocol)
			endpoint, err := client.ReadAPIEndpointFrom(client.APIEndpointPathIn(filepath.Join(root, "data")))
			if err != nil {
				t.Fatal(err)
			}
			daemon, err := client.NewHttpDaemonClient("http://"+endpoint.Address.String(), endpoint.Token)
			if err != nil {
				t.Fatal(err)
			}
			connected, disconnect := context.WithCancel(t.Context())
			defer disconnect()
			advice := ""
			err = daemon.AdoptRecovery(connected, client.RecoveryAdoptionRequest{SessionID: sessionID, TargetID: "box-a"},
				func(event client.RecoveryAdoptionProgress) {
					if waiting, ok := event.(client.RecoveryAdoptionProgressWaiting); ok && waiting.DestroyCommand != nil {
						advice = *waiting.DestroyCommand
					}
					disconnect()
				})
			if err == nil || advice != want {
				t.Errorf("a waiting adoption suggested %q, want %q (%v)", advice, want, err)
			}
		})
	}
}

// savedContainer is the container that the fixture's session is saved with,
// empty when the session is not saved.
func savedContainer(t *testing.T, root string) string {
	t.Helper()
	state, err := store.LoadStateFrom(filepath.Join(root, "data", "mj.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	record := state.Sessions.GetShared(core.LatchRelaySession)
	if record == nil {
		return ""
	}
	return record.Target.(core.TargetLocatorLocalPodman).ContainerID
}

// recoverFixture is a configuration with targets, behind an `ssh` and a
// `podman` that reach one worker, the stand-in relay. recover runs `mj recover`
// and mark has the engine list the worker, with the marker of a target named
// old-name when marked is set.
func recoverFixture(t *testing.T, targets map[string]core.TargetTemplate) (recover func(args ...string) (stdout, stderr string, ok bool), mark func(instance string, marked bool), root string) {
	const sessionID = core.LatchRelaySession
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
	marker := filepath.Join(storage.path(), "marker")
	listing := filepath.Join(storage.path(), "listing")
	if err := os.WriteFile(listing, []byte("[]"), 0o666); err != nil {
		t.Fatal(err)
	}
	// A test sets the stand-in relay's own settings here.
	environment := filepath.Join(storage.path(), "relay-environment")
	if err := os.WriteFile(environment, nil, 0o666); err != nil {
		t.Fatal(err)
	}
	// The stand-in relay is this test binary, which must not build mj again.
	// While the file `hold` exists, the worker answers one connection and keeps
	// the next one waiting.
	hold := core.PosixQuote(filepath.Join(storage.path(), "hold"))
	reach := fmt.Sprintf(`  *ownership.json*) if [ -e %[1]s ]; then printf 'present\n'; cat %[1]s; else printf 'absent\n'; fi ;;
  *proxy*)
    if [ -e %[2]s.used ]; then %[6]s; fi
    if [ -e %[2]s ]; then : > %[2]s.used; fi
    set -a; . %[5]s; %[3]s=1 %[4]s ;;
esac
`, core.PosixQuote(marker), hold, rerunVariable, controller.LatchRelayProxyCommand(relay), core.PosixQuote(environment), core.TestShellWait(t, "[ -e "+hold+" ]"))
	core.InstallFakeCommand(tools, "ssh", `case " $* " in *" -O "*) exit 0 ;; esac
case "$*" in
  *"'find'"*) printf '.local/share/hel/workers/`+sessionID+`/ownership.json\n' ;;
`+reach)
	// Like the real one, this engine refuses a container that it does not list.
	// It records each command that names one, and a container with its own marker
	// file answers with that marker.
	core.InstallFakeCommand(tools, "podman", `named=
for argument in "$@"; do
  case "$argument" in mj-*) named=$argument ;; esac
done
if [ -n "$named" ]; then
  if ! grep -qF "\"$named\"" `+core.PosixQuote(listing)+`; then
    echo "Error: no container with name or ID \"$named\" found: no such container" >&2
    exit 125
  fi
  printf '%s\n' "$named" >> `+core.PosixQuote(filepath.Join(storage.path(), "used"))+`
  case "$*" in *ownership.json*)
    if [ -e `+core.PosixQuote(marker)+`."$named" ]; then printf 'present\n'; exec cat `+core.PosixQuote(marker)+`."$named"; fi ;;
  esac
fi
case "$*" in
  ps*) cat `+core.PosixQuote(listing)+` ;;
  *" inspect "*) cat `+core.PosixQuote(filepath.Join(storage.path(), "mounts"))+` ;;
  *"root='/workspace/`+sessionID+`'"*) printf 'present\n' ;;
`+reach)
	// The scan also asks this machine's other engines.
	for _, engine := range []string{"docker", "container"} {
		core.InstallFakeCommand(tools, engine, "case \"$1\" in ps|list) echo '[]' ;; *) exit 1 ;; esac\n")
	}

	if err := os.WriteFile(filepath.Join(storage.path(), "mounts"), []byte("[]"), 0o666); err != nil {
		t.Fatal(err)
	}
	config := core.DefaultConfig()
	config.Phone.Enabled = false
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, filepath.Join(home, ".codex"))
	config.Bundles["project"] = core.ProjectBundle{PrimaryRepo: "project", Repositories: []core.ProjectRepository{{ID: "project", Local: &project, Destination: "project"}}}
	maps.Copy(config.Targets, targets)
	if err := config.SaveTo(filepath.Join(storage.path(), "config/config.toml")); err != nil {
		t.Fatal(err)
	}
	recover = func(args ...string) (string, string, bool) {
		t.Helper()
		command := upgradeCommand(t, storage, append([]string{"recover"}, args...)...)
		agentIsolationUnder(t, storage.path()).apply(command)
		setEnv(command, "HOME", home)
		setEnv(command, "LC_ALL", "C")
		setEnv(command, "PATH", tools+":/usr/bin:/bin")
		output := runCaptured(t, command)
		if !output.Status.Success() {
			t.Logf("recover %v failed: %s", args, output.Stderr)
			return string(output.Stdout), string(output.Stderr), false
		}
		return string(output.Stdout), string(output.Stderr), true
	}
	mark = func(instance string, marked bool) {
		t.Helper()
		if marked {
			if err := os.WriteFile(marker, fmt.Appendf(nil,
				`{"version":3,"workspace_id":"default","session_id":%[1]q,"profile_id":"codex","bundle_id":"project","target_template_id":"old-name","instance_id":%[2]q}`+"\n\"present\"\n"+`{"session_id":%[1]q,"orchestrator":false,"oracle":false}`+"\n\"ok\"\n",
				sessionID, instance), 0o666); err != nil {
				t.Fatal(err)
			}
		}
		// Podman runs the worker only where the test's targets are Podman's.
		if _, podman := targets["box-a"].(core.TargetTemplateLocalPodman); !podman {
			return
		}
		container, err := core.ResourceName(sessionID)
		if err != nil {
			t.Fatal(err)
		}
		listContainers(t, storage.path(), instance, container)
	}
	return recover, mark, storage.path()
}

// speakFrench has recoverFixture's mj speak French: the configured language
// replaces the C locale that the fixture runs mj in.
func speakFrench(t *testing.T, root string) {
	t.Helper()
	path := filepath.Join(root, "config/config.toml")
	config, err := core.ConfigLoadFrom(path)
	if err != nil {
		t.Fatal(err)
	}
	config.Language = "fr"
	if err := config.SaveTo(path); err != nil {
		t.Fatal(err)
	}
}

// listContainers has recoverFixture's Podman list these containers of its
// session.
func listContainers(t *testing.T, root, instance string, containers ...string) {
	t.Helper()
	listed := []any{}
	for _, container := range containers {
		listed = append(listed, map[string]any{"Names": []string{container}, "Labels": map[string]string{
			core.ManagedLabel: "true", core.SessionLabel: core.LatchRelaySession, core.InstanceLabel: instance,
		}})
	}
	listing, err := json.Marshal(listed)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "listing"), listing, 0o666); err != nil {
		t.Fatal(err)
	}
}

// A worker whose ownership marker or peer.json could not be read is listed as
// one that cannot be adopted, not as a v1 resource, and without advice on
// adopting it (#3116). A bare SSH worker without a marker still gets that
// advice.
func TestRecoverScanSaysWhichRecordItCouldNotRead(t *testing.T) {
	t.Parallel()
	const sessionID = core.LatchRelaySession
	marker := `{"version":3,"workspace_id":"default","session_id":"` + sessionID + `","profile_id":"codex","bundle_id":"project","target_template_id":"old-name","instance_id":"%s"}` + "\n"
	for name, test := range map[string]struct {
		// records is what the worker's root holds, with %s for this instance.
		records                string
		instance, row, warning string
		unread                 *core.RecoveryUnread
	}{
		"no marker": {
			instance: "unknown instance", row: "v1 resource; profile and bundle unknown",
			warning: "note: Mjolnir could not tell which target created worker " + sessionID + ". It is listed under box-a, the first target that reaches it. Other targets that reach it: box-b. Use --target to adopt it through one of those.\n" +
				"warning: worker " + sessionID + " recorded no usable workspace. Mjolnir assumes /srv/" + sessionID + ", from the current workspace_prefix of target box-a. If that setting has changed since the session was created, closing the adopted session leaves its real workspace behind.\n" +
				"note: if a target's workspace_prefix has changed, put the old value back before you adopt the worker\n",
		},
		"unreadable marker": {
			records:  "{not json\n",
			instance: "unknown instance", row: "ownership marker unreadable; cannot be adopted",
			warning: "warning: target box-a: the ownership marker of the worker (session " + sessionID + ") could not be read, so it cannot be adopted: the ownership marker is not valid: invalid character 'n' looking for beginning of object key string\n",
			unread:  &core.RecoveryUnread{Record: core.RecoveryRecordOwnership, Reason: "the ownership marker is not valid: invalid character 'n' looking for beginning of object key string"},
		},
		"unreadable peer.json": {
			records:  marker + "\"unreadable\"\n",
			instance: "this instance", row: "ownership verified; workspace record unreadable; cannot be adopted",
			warning: "warning: target box-a: the workspace of the worker (session " + sessionID + ") could not be read, so it cannot be adopted: the worker's peer.json could not be read\n",
			unread:  &core.RecoveryUnread{Record: core.RecoveryRecordWorkspace, Reason: "the worker's peer.json could not be read"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			recover, _, root := recoverFixture(t, map[string]core.TargetTemplate{
				"box-a": core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "box.test"}, Permissions: core.PermissionModeGuardian, WorkspacePrefix: "/srv"},
				"box-b": core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "box.test"}, Permissions: core.PermissionModeYolo, WorkspacePrefix: "/srv"},
			})
			// The first scan starts the daemon and names this instance.
			stdout, _, _ := recover("scan", "--json")
			var scan core.RecoveryScan
			if err := json.Unmarshal([]byte(stdout), &scan); err != nil {
				t.Fatal(err)
			}
			if test.records != "" {
				records := strings.ReplaceAll(test.records, "%s", scan.InstanceID)
				if err := os.WriteFile(filepath.Join(root, "marker"), []byte(records), 0o666); err != nil {
					t.Fatal(err)
				}
			}

			stdout, stderr, ok := recover("scan", "--all-instances")
			if want := sessionID + "\tbox-a\t" + test.instance + "\t" + test.row + "\n"; !ok || stdout != want {
				t.Errorf("scan printed %q, want %q", stdout, want)
			}
			if stderr != test.warning {
				t.Errorf("scan warned %q, want %q", stderr, test.warning)
			}
			stdout, _, _ = recover("scan", "--all-instances", "--json")
			scan = core.RecoveryScan{}
			if err := json.Unmarshal([]byte(stdout), &scan); err != nil {
				t.Fatal(err)
			}
			if len(scan.Candidates) != 1 || !reflect.DeepEqual(scan.Candidates[0].Unread, test.unread) {
				t.Errorf("scan --json listed %s, want one worker with unread %+v", stdout, test.unread)
			}
		})
	}
}
