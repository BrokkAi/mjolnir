package targets

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// The mounts are what Podman 4.9.3 reported for containers that
// podmanContainerRun made, except the image mount.
func TestAPodmanContainersMountsNameTheStorageItsCleanupRemoves(t *testing.T) {
	name := mustResourceName(t, testSession)
	resource := name + "-workspace"
	volume := core.TargetsPodmanWorkspaceLocator{Kind: core.TargetsPodmanWorkspaceLocatorVolume, Name: resource}
	layer := core.TargetsPodmanWorkspaceLocator{Kind: core.TargetsPodmanWorkspaceLocatorContainerLayer}
	helper := func(root, path string) (core.TargetsPodmanWorkspaceStorage, core.TargetsPodmanWorkspaceLocator) {
		return core.TargetsPodmanWorkspaceStorage{Kind: core.TargetsPodmanWorkspaceStorageHostHelper, Root: root, Helper: []string{"ws"}},
			core.TargetsPodmanWorkspaceLocator{Kind: core.TargetsPodmanWorkspaceLocatorHostPath, Path: path, Helper: []string{"ws"}, Resource: resource}
	}
	const directory = `[{"Type":"volume","Name":"mj-018f9dd2a3b4-d0f791-tmp","Source":"/var/lib/containers/storage/volumes/mj-018f9dd2a3b4-d0f791-tmp/_data","Destination":"/tmp","Driver":"local","Mode":"","Options":["nosuid","nodev","rbind"],"RW":true,"Propagation":"rprivate"},{"Type":"bind","Source":"/srv/ws/mj-018f9dd2a3b4-d0f791-workspace","Destination":"/workspace/018f9dd2-a3b4-7c8d-9000-123456789abc","Driver":"","Mode":"","Options":["nosuid","nodev","rbind"],"RW":true,"Propagation":"rprivate"}]`
	posix, posixWorkspace := helper("/srv/ws/", "/srv/ws/"+resource)
	dotted, dottedWorkspace := helper("/srv/old/../ws", "/srv/old/../ws/"+resource)
	for label, test := range map[string]struct {
		mounts string
		target core.TargetsPodmanWorkspaceStorage
		status int
		want   core.TargetsPodmanWorkspaceLocator
		// err is what a refusal says, and root the directory it names when
		// a helper this target does not have made the workspace.
		err, root string
	}{
		"a volume among attachments":                       {mounts: `[{"Type":"volume","Name":"mj-018f9dd2a3b4-d0f791-tmp","Source":"/var/lib/containers/storage/volumes/mj-018f9dd2a3b4-d0f791-tmp/_data","Destination":"/tmp","Driver":"local","Mode":"","Options":["nosuid","nodev","rbind"],"RW":true,"Propagation":"rprivate"},{"Type":"volume","Name":"mj-018f9dd2a3b4-d0f791-workspace","Source":"/var/lib/containers/storage/volumes/mj-018f9dd2a3b4-d0f791-workspace/_data","Destination":"/workspace/018f9dd2-a3b4-7c8d-9000-123456789abc","Driver":"local","Mode":"","Options":["U","nosuid","nodev","rbind"],"RW":true,"Propagation":"rprivate"},{"Type":"bind","Source":"/srv/att","Destination":"/mnt/ro","Driver":"","Mode":"","Options":["nosuid","nodev","rbind"],"RW":false,"Propagation":"rprivate"},{"Type":"bind","Source":"/srv/att","Destination":"/workspace/018f9dd2-a3b4-7c8d-9000-123456789abc/sub","Driver":"","Mode":"","Options":["nosuid","nodev","rbind"],"RW":true,"Propagation":"rprivate"}]`, want: volume},
		"a volume at the old shared path":                  {mounts: `[{"Type":"volume","Name":"mj-018f9dd2a3b4-d0f791-workspace","Source":"/var/lib/containers/storage/volumes/mj-018f9dd2a3b4-d0f791-workspace/_data","Destination":"/workspace","Driver":"local","Mode":"","Options":["U","nosuid","nodev","rbind"],"RW":true,"Propagation":"rprivate"},{"Type":"volume","Name":"mj-018f9dd2a3b4-d0f791-tmp","Source":"/var/lib/containers/storage/volumes/mj-018f9dd2a3b4-d0f791-tmp/_data","Destination":"/tmp","Driver":"local","Mode":"","Options":["nosuid","nodev","rbind"],"RW":true,"Propagation":"rprivate"}]`, target: posix, want: volume},
		"the user's own volume":                            {mounts: `[{"Type":"volume","Name":"mine","Source":"/var/lib/containers/storage/volumes/mine/_data","Destination":"/workspace/018f9dd2-a3b4-7c8d-9000-123456789abc","Driver":"local","Mode":"","Options":["nosuid","nodev","rbind"],"RW":true,"Propagation":"rprivate"},{"Type":"volume","Name":"mj-018f9dd2a3b4-d0f791-tmp","Source":"/var/lib/containers/storage/volumes/mj-018f9dd2a3b4-d0f791-tmp/_data","Destination":"/tmp","Driver":"local","Mode":"","Options":["nosuid","nodev","rbind"],"RW":true,"Propagation":"rprivate"}]`, want: layer},
		"an image mount":                                   {mounts: `[{"Type":"image","Source":"localhost/e:1","Destination":"/workspace/` + testSession + `","Driver":"","Mode":"","Options":null,"RW":false,"Propagation":""}]`, want: layer},
		"a helper's directory":                             {mounts: directory, target: posix, want: posixWorkspace},
		"a helper's directory under a root with ..":        {mounts: directory, target: dotted, want: dottedWorkspace},
		"a helper's directory on a target without one":     {mounts: directory, root: "/srv/ws", err: "/srv/ws/" + resource},
		"another helper's directory":                       {mounts: strings.ReplaceAll(directory, "/srv/ws/", "/old/ws/"), target: posix, root: "/old/ws", err: "/old/ws/" + resource},
		"another helper's directory with a trailing slash": {mounts: strings.ReplaceAll(strings.ReplaceAll(directory, "/srv/ws/", "/old/ws/"), resource+`","Dest`, resource+`/","Dest`), target: posix, root: "/old/ws", err: "/old/ws/" + resource},
		"a volume of that name mounted elsewhere":          {mounts: `[{"Type":"volume","Name":"` + resource + `","Source":"/volumes/x/_data","Destination":"/mnt/data","RW":true}]`, want: layer},
		"a directory of that name mounted elsewhere":       {mounts: strings.ReplaceAll(directory, `"/workspace/`, `"/mnt/`), target: posix, want: layer},
		"a container that is gone":                         {status: 125, err: "no such container"},
	} {
		ssh := testSSH()
		for _, locator := range []core.TargetsTargetLocator{
			{Kind: core.TargetsTargetLocatorLocalPodman, ContainerID: name},
			{Kind: core.TargetsTargetLocatorSshPodman, ContainerID: name, SSH: &ssh},
		} {
			target := containerTemplate("fake:image", core.ImagePullPolicyMissing, nil, test.target)
			executor := &storageExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
				if (command.Program == "ssh") != (locator.SSH != nil) {
					t.Errorf("%s: ran %s", label, command.Program)
				}
				return core.CommandOutput{Status: test.status, Stdout: []byte(test.mounts), Stderr: []byte("Error: no such container " + name)}, nil
			}}
			got, err := InspectPodmanWorkspaceStorage(&locator, testSession, &target, executor)
			// The recovery report marks a workspace mount exactly when adoption
			// records one that cleanup removes: never a directory this target's
			// settings do not make.
			recovered, read, recoveryErr := InspectRecoveryMounts(&locator, testSession, &target, executor)
			if (recoveryErr != nil) != (test.status != 0) || read == (test.status != 0) {
				t.Errorf("%s: recovery mounts read %v, %v", label, read, recoveryErr)
			}
			marked := 0
			for _, mount := range recovered {
				if mount.SessionStorage == core.RecoveryMountWorkspace {
					marked++
				}
			}
			if wantMarked := test.status == 0 && test.err == "" && test.want.Kind != core.TargetsPodmanWorkspaceLocatorContainerLayer; (marked == 1) != wantMarked || marked > 1 {
				t.Errorf("%s: %d workspace mounts marked, want marked %v: %+v", label, marked, wantMarked, recovered)
			}
			if test.err != "" {
				if err == nil || !strings.Contains(err.Error(), test.err) {
					t.Errorf("%s: %+v, %v", label, got, err)
				}
				var unmanaged *UnmanagedWorkspaceDirectoryError
				if errors.As(err, &unmanaged) != (test.root != "") || test.root != "" && (unmanaged.Root != test.root || unmanaged.Path != test.root+"/"+resource) {
					t.Errorf("%s: %+v", label, unmanaged)
				}
			} else if err != nil || !got.Equal(test.want) {
				t.Errorf("%s: %+v, %v, want %+v", label, got, err, test.want)
			}
		}
	}
}

// The recovery report reads the engine the locator names, from the host the
// locator names. It marks the /tmp volume, and a workspace only where the
// engine's provisioning makes one: a sandbox's volume, never Docker's, and
// never a directory that a sandbox's settings name no helper for.
func TestRecoveryMountsAreReadFromTheEngineTheLocatorNames(t *testing.T) {
	name := mustResourceName(t, testSession)
	mounts := `[{"Type":"volume","Name":"` + name + `-workspace","Source":"/v/ws","Destination":"/workspace/` + testSession + `","RW":true},` +
		`{"Type":"volume","Name":"` + name + `-tmp","Source":"/v/tmp","Destination":"/tmp","RW":true},` +
		`{"Type":"bind","Source":"/srv/` + name + `-workspace","Destination":"/workspace","RW":true},` +
		`{"Type":"bind","Source":"/home/me","Destination":"/home/me","RW":false}]`
	want := func(workspace string) []core.RecoveryMount {
		return []core.RecoveryMount{
			{Type: "volume", Name: name + "-workspace", Source: "/v/ws", Destination: "/workspace/" + testSession, SessionStorage: workspace},
			{Type: "volume", Name: name + "-tmp", Source: "/v/tmp", Destination: "/tmp", SessionStorage: core.RecoveryMountTemporary},
			{Type: "bind", Source: "/srv/" + name + "-workspace", Destination: "/workspace"},
			{Type: "bind", Source: "/home/me", Destination: "/home/me"},
		}
	}
	ssh := testSSH()
	for label, test := range map[string]struct {
		locator core.TargetsTargetLocator
		stdout  string
		// program is what runs on this computer, and engine what asks the
		// engine, which an SSH locator runs on its host.
		program, engine string
		read            bool
		want            []core.RecoveryMount
	}{
		"local Docker":  {locator: core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalDocker, ContainerID: name}, stdout: mounts, program: "docker", engine: "docker", read: true, want: want("")},
		"SSH Docker":    {locator: core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshDocker, ContainerID: name, SSH: &ssh}, stdout: mounts, program: "ssh", engine: "docker", read: true, want: want("")},
		"SSH Nitro":     {locator: core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshNitro, ContainerID: name, SSH: &ssh}, stdout: `[{"Mounts":` + mounts + `}]`, program: "ssh", engine: core.MicrovmEngine, read: true, want: want(core.RecoveryMountWorkspace)},
		"Apple":         {locator: core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorAppleContainer, ContainerID: name}},
		"a bare target": {locator: core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare}},
	} {
		executor := &storageExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
			if command.Program != test.program || !strings.Contains(strings.Join(append([]string{command.Program}, command.Args...), " "), test.engine) {
				t.Errorf("%s: ran %s %v", label, command.Program, command.Args)
			}
			return core.CommandOutput{Stdout: []byte(test.stdout)}, nil
		}}
		// A helper's settings would match the directory's path; only Podman
		// reads them.
		settings := containerTemplate("fake:image", core.ImagePullPolicyMissing, nil, core.TargetsPodmanWorkspaceStorage{
			Kind: core.TargetsPodmanWorkspaceStorageHostHelper, Root: "/srv", Helper: []string{"helper"},
		})
		got, read, err := InspectRecoveryMounts(&test.locator, testSession, &settings, executor)
		if err != nil || read != test.read || !reflect.DeepEqual(got, test.want) {
			t.Errorf("%s: %+v, %v, %v", label, got, read, err)
		}
	}
}

type storageExecutor struct {
	testExecutor
	execute func(command *core.CommandSpec) (core.CommandOutput, error)
}

func (e *storageExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.execute(command)
}
