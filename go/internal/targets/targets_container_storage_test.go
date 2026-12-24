package targets

import (
	"errors"
	"runtime"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// The mounts are what Podman 4.9.3 reported for containers that
// podmanContainerRun made, except the Windows path and the image mount.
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
	// A Podman machine names a directory of its Windows host its own way.
	nativeRoot, reportedRoot := "/srv/native", "/srv/native/"
	if runtime.GOOS == "windows" {
		nativeRoot, reportedRoot = `C:\ws`, "/mnt/c/ws/"
	}
	native, nativeWorkspace := helper(nativeRoot, core.Text(core.Join(core.Text(nativeRoot), resource)))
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
		"a helper's directory of this computer":            {mounts: strings.ReplaceAll(directory, "/srv/ws/", reportedRoot), target: native, want: nativeWorkspace},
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
			got, err := InspectPodmanWorkspaceStorage(&locator, testSession, &target, &storageExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
				if (command.Program == "ssh") != (locator.SSH != nil) {
					t.Errorf("%s: ran %s", label, command.Program)
				}
				return core.CommandOutput{Status: test.status, Stdout: []byte(test.mounts), Stderr: []byte("Error: no such container " + name)}, nil
			}})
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

type storageExecutor struct {
	testExecutor
	execute func(command *core.CommandSpec) (core.CommandOutput, error)
}

func (e *storageExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.execute(command)
}
