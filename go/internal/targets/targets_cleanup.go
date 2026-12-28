// Port of mj-targets/src/targets/cleanup.rs.

package targets

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
)

func ClosePlan(locator *core.TargetsTargetLocator, sessionID string) (WorkerControlPlan, error) {
	return closePlanScoped(locator, sessionID, true, nil)
}

// RetireMoveTargetPlan: a Move can have two generations on one host. Shared
// session caches remain owned by the destination.
func RetireMoveTargetPlan(locator *core.TargetsTargetLocator, sessionID string) (WorkerControlPlan, error) {
	return closePlanScoped(locator, sessionID, false, nil)
}

// TerminateEc2Instance uses the durable AWS identity even before SSH has an address.
func TerminateEc2Instance(ctx context.Context, profile, region, instanceID string) error {
	if !core.ValidEc2InstanceID(instanceID) {
		return errors.New("refusing cleanup: invalid EC2 instance ID")
	}
	cfg, err := LoadAWSConfig(ctx, &profile, region)
	if err != nil {
		return err
	}
	_, err = ec2.NewFromConfig(cfg).TerminateInstances(ctx, &ec2.TerminateInstancesInput{InstanceIds: []string{instanceID}})
	return err
}

// closePlanScoped builds a session's close plan; stopped is the proof that
// the worker's managed Stop completed, or nil when the plan stops it.
func closePlanScoped(locator *core.TargetsTargetLocator, sessionID string, removeSharedCache bool, stopped StoppedWorkerProof) (WorkerControlPlan, error) {
	if err := core.VerifyLocator(locator, sessionID); err != nil {
		return WorkerControlPlan{}, err
	}
	if core.IsBorrowed(locator) {
		return WorkerControlPlan{}, errors.New("refusing to operate on a target borrowed from another session; act on the owning session instead")
	}
	description := "close Mjolnir session " + sessionID
	// The engine stops a sandbox's process before it deletes a disk, so
	// removal needs no more than the sandbox and its two named volumes. A
	// sandbox has no host Git cache snapshot to remove.
	if locator.Kind == core.TargetsTargetLocatorSshNitro {
		var commands []ControlCommand
		for _, command := range nitroDestroyCommands(locator.SSH, locator.ContainerID) {
			commands = append(commands, ControlCommandFromCommandSpec(command))
		}
		return NewWorkerControlPlan("clean up stopped Mjolnir session "+sessionID, commands, locator, sessionID)
	}
	sessionWorkerRoot, err := core.WorkerRoot(locator, sessionID)
	if err != nil {
		return WorkerControlPlan{}, err
	}
	if locator.Kind == core.TargetsTargetLocatorLocalPodman || locator.Kind == core.TargetsTargetLocatorSshPodman {
		plan, err := podmanCleanupPlan(locator, sessionID, removeSharedCache)
		if err != nil {
			return WorkerControlPlan{}, err
		}
		var commands []ControlCommand
		for _, command := range plan.Commands {
			commands = append(commands, ControlCommandFromCommandSpec(command))
		}
		return NewWorkerControlPlan(plan.Description, commands, locator, sessionID)
	}
	// stopScript is the kill that comes first, or nothing once the managed
	// Stop has already ended the worker.
	stopScript := func() ControlScript {
		if stopped != nil {
			return ControlScriptWithoutControl("")
		}
		return KillWorkerDaemonScript(sessionWorkerRoot)
	}
	removeSharedCacheArgument := "false"
	if removeSharedCache {
		removeSharedCacheArgument = "true"
	}
	var command ControlCommand
	switch locator.Kind {
	case core.TargetsTargetLocatorLocalBare:
		if isLocalWindows(locator) {
			// The same order in Go: the worker's job ends before its root
			// and the nested profile root go.
			cleanup := &localWindowsCleanup{
				root:    sessionWorkerRoot,
				stop:    localStopKill,
				purpose: "stop the local Mjolnir worker and remove exact local Mjolnir worker state",
				remove:  []string{sessionWorkerRoot, LocalNestedProfileRoot(sessionID)},
			}
			if stopped != nil {
				cleanup.stop = localStopNone
				cleanup.purpose = "remove exact stopped local Mjolnir worker state"
			}
			return localWindowsCleanupPlan(description, cleanup), nil
		}
		// The daemon dies before its root does: a survivor's next durable
		// write would recreate the directory this command removes. The
		// session's staged profile home, and with it the project-memory
		// replica and native history inside, goes with the worker root; a
		// harness with a nested home keeps its root under the data directory
		// instead.
		script := stopScript().MapScript(func(kill string) string {
			return removeBareProfilesScript(kill, sessionWorkerRoot, LocalNestedProfileRoot(sessionID), "")
		})
		purpose := "stop the local Mjolnir worker and remove exact local Mjolnir worker state"
		if stopped != nil {
			purpose = "remove exact stopped local Mjolnir worker state"
		}
		command = script.IntoCommand(func(script string) core.CommandSpec {
			return core.NewCommandSpec("sh", []string{"-c", script}).WithPurpose(purpose)
		})
	case core.TargetsTargetLocatorLocalDocker, core.TargetsTargetLocatorSshDocker:
		script := temporaryVolumeFunctions + "\n" + localDockerCloseScript
		endpoint, _ := locator.ContainerEndpoint()
		removal := core.NewCommandSpec("sh", []string{
			"-c",
			script,
			"mj-close",
			locator.ContainerID,
			sessionID,
			removeSharedCacheArgument,
			ContainerTemporaryVolumeName(locator.ContainerID),
		}).WithPurpose("remove local Docker session container, overlay volumes, and cache state")
		// A Windows controller's own Docker never has overlay volumes or a
		// helper container (see dockerContainerRun), so its form removes the
		// container, the temporary volume and the cache snapshot.
		steps := []core.HostStep{
			core.HostRemoveContainer{Engine: "docker", Session: sessionID, Container: locator.ContainerID},
			core.HostRemoveVolume{Engine: "docker", Session: sessionID, Volume: ContainerTemporaryVolumeName(locator.ContainerID), What: "docker temporary volume"},
		}
		if removeSharedCache {
			if snapshot, ok := cacheSnapshotHostStep(sessionID); ok {
				steps = append(steps, snapshot)
			}
		}
		command = ControlCommandFromCommandSpec(endpoint.HostCommand(core.SshTrafficClassControl, removal.WithWindowsHostSteps(steps...)))
	case core.TargetsTargetLocatorAppleContainer, core.TargetsTargetLocatorSshAppleContainer:
		script := "status=0; container rm --force \"$1\" || status=$?; if [ \"$status\" -eq 0 ] && [ \"$3\" = true ]; then rm -rf -- \"$HOME/.cache/mjolnir/git/sessions/$2\" || status=$?; fi; exit \"$status\""
		endpoint, _ := locator.ContainerEndpoint()
		command = ControlCommandFromCommandSpec(endpoint.HostCommand(core.SshTrafficClassControl, core.NewCommandSpec("sh", []string{
			"-c",
			script,
			"mj-close",
			locator.ContainerID,
			sessionID,
			removeSharedCacheArgument,
		}).WithPurpose("remove Apple session container and Git cache snapshot")))
	case core.TargetsTargetLocatorAwsEc2:
		if !core.ValidEc2InstanceID(locator.InstanceID) {
			return WorkerControlPlan{}, errors.New("refusing cleanup: invalid EC2 instance ID")
		}
		return WorkerControlPlan{description: description, ec2Cleanup: &ec2Cleanup{profile: locator.Profile, region: locator.Region, instanceID: locator.InstanceID}}, nil
	case core.TargetsTargetLocatorSshHostBare:
		script := stopScript().MapScript(func(kill string) string {
			return removeBareProfilesScript(kill, sessionWorkerRoot, sessionProfileRoot(locator, sessionID), "")
		})
		command = script.IntoCommand(func(script string) core.CommandSpec {
			return core.SSHCommand(core.SshTrafficClassControl, locator.SSH, []string{"sh", "-c", script}).
				WithPurpose("stop the remote worker and remove its exact host-bare state")
		})
	case core.TargetsTargetLocatorSshBare:
		if _, windows := WindowsTargetOf(locator); windows {
			args := []string{"windows-cleanup", "--root", sessionWorkerRoot}
			if stopped == nil {
				args = append(args, "--stop")
			}
			for _, path := range []string{locator.Workspace, sessionWorkerRoot, sessionProfileRoot(locator, sessionID)} {
				if path != "" {
					args = append(args, "--path", path)
				}
			}
			return windowsStoreOperationPlan(description, locator, args), nil
		}
		// Same ordering constraint as the local bare target: stop the daemon
		// before deleting the root it keeps writing to.
		script := stopScript().MapScript(func(kill string) string {
			return removeBareProfilesScript(kill, sessionWorkerRoot, sessionProfileRoot(locator, sessionID), locator.Workspace)
		})
		purpose := "stop the remote Mjolnir worker and remove exact SSH session workspace and runtime state"
		if stopped != nil {
			purpose = "remove exact stopped SSH session workspace and runtime state"
		}
		command = script.IntoCommand(func(script string) core.CommandSpec {
			return core.SSHCommand(core.SshTrafficClassControl, locator.SSH, []string{"sh", "-c", script}).WithPurpose(purpose)
		})
	default:
		panic("unreachable: every other target kind is handled above")
	}
	return NewWorkerControlPlan(description, []ControlCommand{command}, locator, sessionID)
}

const localDockerCloseScript = `status=0
engine=docker
session=$2
container=$1
temporary_volume=$4
helper="$1-mount-init"
if identity=$(docker container inspect --format '{{index .Config.Labels "dev.mj.attachment-helper"}}|{{index .Config.Labels "dev.mj.session"}}' "$helper" 2>/dev/null); then
    if [ "$identity" = "true|$2" ]; then
        docker rm --force "$helper" || status=$?
    else
        echo 'refusing to remove a foreign Docker attachment helper' >&2
        status=2
    fi
elif ! resource_absent docker container "$helper"; then
    echo 'could not determine whether the Docker attachment helper exists' >&2
    status=1
fi
if identity=$(docker container inspect --format '{{index .Config.Labels "dev.mj.managed"}}|{{index .Config.Labels "dev.mj.session"}}' "$1" 2>/dev/null); then
    if [ "$identity" = "true|$2" ]; then
        docker rm --force "$1" || status=$?
    else
        echo 'refusing to remove a Docker container Mjolnir does not own for this session' >&2
        status=2
    fi
elif ! resource_absent docker container "$1"; then
    echo 'could not determine whether the Docker session container exists' >&2
    status=1
fi
if [ "$status" -eq 0 ]; then
    remove_temporary_volume || status=$?
fi
if [ "$status" -eq 0 ]; then
    volumes=$(docker volume ls --quiet --filter "label=dev.mj.managed=true" --filter "label=dev.mj.session=$2" --filter "name=^$1-mount-") || status=$?
    if [ "$status" -eq 0 ]; then
        backings=
        for volume in $volumes; do
            backing=$(docker volume inspect --format '{{index .Labels "dev.mj.attachment-backing"}}' "$volume") || { status=$?; continue; }
            if [ "$backing" = true ]; then
                backings="$backings $volume"
            else
                docker volume rm --force "$volume" || status=$?
            fi
        done
        if [ "$status" -eq 0 ]; then
            for backing in $backings; do docker volume rm --force "$backing" || status=$?; done
        fi
    fi
fi
if [ "$status" -eq 0 ] && [ "$3" = true ]; then
    rm -rf -- "$HOME/.cache/mjolnir/git/sessions/$2" || status=$?
fi
if [ "$status" -eq 0 ]; then
    root="$HOME/.cache/mjolnir/docker-overlays/$1"
    if [ "$(cat "$root/.hel-session" 2>/dev/null || true)" = "$2" ]; then
        case $1 in mj-*|hel-*) rm -rf -- "$root" || status=$? ;; *) status=2 ;; esac
    fi
fi
exit "$status"`

// Path arguments are the same session-owned roots that the stopped cleanup
// already removes. Some harnesses leave read-only directories in the homes
// there, the session's and its approval reviewer's (Vibe's unpacked plugins),
// so those are made writable first, without following links. The removal
// decides whether cleanup worked: a permission step that fails does not stop
// it.
func removeBareProfilesScript(stop, workerRoot, profileRoot, workspace string) string {
	worker := core.PosixQuote(workerRoot)
	profile := core.PosixQuote(profileRoot)
	script := fmt.Sprintf("%s\n%s\nmake_owned_tree_writable %s\nmake_owned_tree_writable %s\n",
		stop, makeOwnedTreeWritableScript, worker, profile)
	var prefix string
	if workspace != "" {
		prefix = core.PosixQuote(workspace) + " "
	}
	return script + fmt.Sprintf("rm -rf -- %s%s %s\n", prefix, worker, profile)
}

// LocalNestedProfileRoot is where a session of a harness with an XDG-nested
// home (Muse, OpenCode) on this machine keeps its per-session profile root,
// which lies under the data directory rather than the worker root, so
// closing the session names it separately.
func LocalNestedProfileRoot(sessionID string) string {
	return core.CurrentDataLayout().ProfileRoot(sessionID)
}

// BorrowedWorkerCleanupPlan stops and removes only a child session's private
// worker state from a target owned by its parent. This never removes the
// target or project workspace.
func BorrowedWorkerCleanupPlan(locator *core.TargetsTargetLocator, childSessionID string) (WorkerControlPlan, error) {
	return borrowedWorkerCleanupPlanScoped(locator, childSessionID, nil)
}

func borrowedWorkerCleanupPlanScoped(locator *core.TargetsTargetLocator, childSessionID string, stopped StoppedWorkerProof) (WorkerControlPlan, error) {
	if err := core.VerifyLocator(locator, childSessionID); err != nil {
		return WorkerControlPlan{}, err
	}
	workerRoot, err := core.WorkerRoot(locator, childSessionID)
	if err != nil {
		return WorkerControlPlan{}, err
	}
	if isLocalWindows(locator) {
		cleanup := &localWindowsCleanup{
			root:    workerRoot,
			stop:    localStopKill,
			purpose: "stop a borrowed-target sub-agent and remove its private worker state",
			remove:  []string{workerRoot, sessionProfileRoot(locator, childSessionID)},
		}
		if stopped != nil {
			cleanup.stop = localStopNone
			cleanup.purpose = "remove a stopped borrowed-target sub-agent's private worker state"
		}
		return localWindowsCleanupPlan("clean up sub-agent worker "+childSessionID, cleanup), nil
	}
	if _, windows := WindowsTargetOf(locator); windows {
		args := []string{"windows-cleanup", "--root", workerRoot}
		if stopped == nil {
			args = append(args, "--stop")
		}
		args = append(args, "--path", workerRoot, "--path", sessionProfileRoot(locator, childSessionID))
		return windowsStoreOperationPlan("clean up sub-agent worker "+childSessionID, locator, args), nil
	}
	if err := EnsureNotWindows(locator, "cleaning up a sub-agent worker"); err != nil {
		return WorkerControlPlan{}, err
	}
	script := KillWorkerDaemonScript(workerRoot)
	if stopped != nil {
		script = ControlScriptWithoutControl("")
	}
	script = script.MapScript(func(script string) string {
		return removeBareProfilesScript(script, workerRoot, sessionProfileRoot(locator, childSessionID), "")
	})
	purpose := "stop a borrowed-target sub-agent and remove its private worker state"
	if stopped != nil {
		purpose = "remove a stopped borrowed-target sub-agent's private worker state"
	}
	command := script.IntoCommand(func(script string) core.CommandSpec {
		return core.LocatorCommand(core.SshTrafficClassControl, locator, []string{"sh", "-c", script}).WithPurpose(purpose)
	})
	return NewWorkerControlPlan("clean up sub-agent worker "+childSessionID, []ControlCommand{command}, locator, childSessionID)
}

// resourceExistsScript defines resource_exists ENGINE KIND NAME [FILTER...]
// and resource_absent with the same arguments. A failed command that names
// one resource does not prove it is absent: Podman 5.7 returns the same exit
// status from `exists` for a missing resource and for a broken rootless
// runtime (#1708), a Docker authorization plugin can refuse `inspect` while it
// allows `info` (#3312), and a health check made after the fact can pass once
// the runtime has recovered. Presence and absence therefore come from one
// successful engine listing: the listing's own exit status is the proof that
// the engine could answer. resource_exists ends with 0 when present, 1 when
// absent from a successful listing, and 125 when unknown; resource_absent
// succeeds only for 1. A container locator is the generated name or an
// immutable runtime ID (`verify_locator`); a name matches exactly and an ID by
// prefix, as `container inspect` does, so no value is ever read as a pattern.
// Arguments after the name are filters of a container listing.
//
// For a container, mj_state is then its state in lower case. The listing is
// the one source for it: `podman inspect` fails for a container whose removal
// was interrupted after its files were gone. Podman 4.3 lists "Exited (0) 2
// hours ago" where later versions list "exited". host-steps.ps1's
// Test-MjResource is the Windows form.
const resourceExistsScript = `resource_exists() {
    [ -n "$3" ] || return 125
    mj_engine=$1
    mj_kind=$2
    mj_want=$3
    shift 3
    case $mj_kind in
        container) mj_listing=$("$mj_engine" container ls --all --no-trunc "$@" --format '{{.ID}} {{.Names}}|{{.State}}') || return 125 ;;
        volume) mj_listing=$("$mj_engine" volume ls --format '{{.Name}}') || return 125 ;;
        *) return 125 ;;
    esac
    mj_match=0
    mj_state=$(printf '%s\n' "$mj_listing" | awk -F '|' -v kind="$mj_kind" -v want="$mj_want" '
        {
            gsub(",", " ", $1)
            found = kind == "container" && index($1, want) == 1
            count = split($1, names, " ")
            for (i = 1; i <= count; i++) if (names[i] == want) found = 1
            if (found) { state = tolower($2); sub(/ .*/, "", state); print state; exit }
        }
        END { exit found ? 0 : 1 }
    ') || mj_match=$?
    case $mj_match in 0 | 1) return "$mj_match" ;; *) return 125 ;; esac
}
resource_absent() {
    mj_absent=0
    resource_exists "$@" || mj_absent=$?
    [ "$mj_absent" -eq 1 ]
}
`

const podmanOwnedContainerExists = `resource_exists podman container "$container" --filter label=dev.mj.managed=true --filter "label=dev.mj.session=$session"`

// podmanContainerIdentityScript ends the script when the container is absent
// or is not this session's.
const podmanContainerIdentityScript = `set -eu
container=$1
session=$2
status=0
` + podmanOwnedContainerExists + ` || status=$?
if [ "$status" -eq 1 ]; then
    status=0
    resource_exists podman container "$container" || status=$?
    case $status in
        0)
            echo 'refusing to operate on a Podman container Mjolnir does not own for this session' >&2
            exit 2
            ;;
        1) exit 0 ;;
    esac
fi
[ "$status" -eq 0 ] || {
    echo 'could not determine whether the Podman session container exists' >&2
    exit 1
}
`

// podmanStopContainerScript stops the container that
// podmanContainerIdentityScript found, and ends the script when the container
// is gone or may still have processes. It also finishes a stop that was
// interrupted. State.Running cannot tell: it is false while a container is
// stopping or paused, although it still has processes.
const podmanStopContainerScript = `stop_podman_container() {
    # Podman refuses to stop a paused container.
    [ "$mj_state" != paused ] || podman unpause "$container" >/dev/null || true
    stop_err=$(podman stop --time 0 --ignore "$container" 2>&1 >/dev/null) || true
    [ -z "$stop_err" ] || printf '%s\n' "$stop_err" >&2
    # A second successful listing must still show the container before it is read.
    status=0
    resource_exists podman container "$container" || status=$?
    case $status in
        0) ;;
        1) exit 0 ;;
        *)
            echo 'could not determine whether the Podman session container stopped' >&2
            exit 1
            ;;
    esac
    case $mj_state in
        running | up | stopping | paused)
            echo 'Podman session container is still running' >&2
            exit 1
            ;;
        '')
            echo 'could not determine whether the Podman session container stopped' >&2
            exit 1
            ;;
    esac
}
`

// podmanRemoveContainerScript removes the container that
// podmanContainerIdentityScript found. Before version 4.4, Podman's `rm
// --force` does not finish a stop that was interrupted: it forgets the
// container while its processes run on, so such a stop is finished first.
const podmanRemoveContainerScript = `[ "$mj_state" != stopping ] || stop_podman_container
rm_err=$(podman rm --force --ignore "$container" 2>&1 >/dev/null) || true
[ -z "$rm_err" ] || printf '%s\n' "$rm_err" >&2
# Confirm engine health before accepting absence.
status=0
resource_exists podman container "$container" || status=$?
case $status in
    1) ;;
    0) echo 'Podman session container is still present' >&2; exit 1 ;;
    *) echo 'could not determine whether the Podman session container was removed' >&2; exit 1 ;;
esac
`

// podmanRemoveOwnedVolumeScript removes one volume only after a successful
// listing shows it and its labels show this session owns it. The caller
// sets `set -eu` after defining this.
const podmanRemoveOwnedVolumeScript = `remove_owned_podman_volume() {
    mj_volume_status=0
    resource_exists podman volume "$1" || mj_volume_status=$?
    case $mj_volume_status in
        0) ;;
        1) return 0 ;;
        *)
            echo "could not determine whether the $3 exists" >&2
            return 1
            ;;
    esac
    mj_volume_identity=$(podman volume inspect --format '{{index .Labels "dev.mj.managed"}}|{{index .Labels "dev.mj.session"}}' "$1") || return 1
    [ "$mj_volume_identity" = "true|$2" ] || {
        echo "refusing to remove foreign $3 $1" >&2
        return 2
    }
    podman volume rm --force "$1" >/dev/null
}
`

// QuiescePlan stops a Podman target without deleting its potentially large
// writable layer; nil for a target that has none. A successful return means
// the exact owned container is absent or not running.
func QuiescePlan(locator *core.TargetsTargetLocator, sessionID string) (*core.CommandPlan, error) {
	if err := core.VerifyLocator(locator, sessionID); err != nil {
		return nil, err
	}
	if core.IsBorrowed(locator) {
		return nil, errors.New("refusing to operate on a target borrowed from another session; act on the owning session instead")
	}
	description := "quiesce Mjolnir session " + sessionID
	if locator.Kind == core.TargetsTargetLocatorSshNitro {
		return &core.CommandPlan{
			Description: description,
			Commands:    []core.CommandSpec{nitroQuiesceCommand(locator.SSH, locator.ContainerID)},
		}, nil
	}
	var ssh *core.SshTarget
	switch locator.Kind {
	case core.TargetsTargetLocatorLocalPodman:
	case core.TargetsTargetLocatorSshPodman:
		ssh = locator.SSH
	default:
		return nil, nil
	}
	script := resourceExistsScript + podmanStopContainerScript + podmanContainerIdentityScript +
		// Podman stops a container before it marks it for removal, and then
		// refuses to stop it again.
		`[ "$mj_state" = removing ] || stop_podman_container
`
	args := []string{"sh", "-c", script, "mj-quiesce", locator.ContainerID, sessionID}
	var command core.CommandSpec
	if ssh != nil {
		command = core.SSHCommand(core.SshTrafficClassControl, ssh, args)
	} else {
		command = core.NewCommandSpec(args[0], args[1:]).
			WithWindowsHostSteps(core.HostStopContainer{Engine: "podman", Session: sessionID, Container: locator.ContainerID})
	}
	command = command.WithPurpose("stop exact Podman session container without removing storage").
		WithStage(core.ProvisionStage{Kind: core.ProvisionStageStoppingTarget}).
		WithWarnOnStderr()
	return &core.CommandPlan{Description: description, Commands: []core.CommandSpec{command}}, nil
}

// StopContainerPlan stops every writer in an owned container through its
// engine; nil for a target that is not a container. Unlike `exec`, this also
// proves termination when a container exists but is already stopped. Podman
// retains its existing storage-preserving quiescence implementation.
func StopContainerPlan(locator *core.TargetsTargetLocator, sessionID string) (*core.CommandPlan, error) {
	plan, err := QuiescePlan(locator, sessionID)
	if err != nil || plan != nil {
		return plan, err
	}
	endpoint, ok := locator.ContainerEndpoint()
	if !ok {
		return nil, nil
	}
	var script string
	switch endpoint.Engine {
	case "container":
		// Apple's default list contains only running containers; a stopped
		// container remains in `list --all`. Stop only the exact recorded ID.
		// CLI contract: github.com/apple/container/blob/main/docs/command-reference.md
		script = appleStopContainerScript
	case "docker":
		script = resourceExistsScript + dockerStopContainerScript
	default:
		return nil, nil
	}
	command := core.NewCommandSpec("sh", []string{"-c", script, "mj-stop-container", endpoint.ContainerID, sessionID}).
		WithPurpose("confirm owned container writers stopped through the engine").
		WithStage(core.ProvisionStage{Kind: core.ProvisionStageStoppingTarget})
	if endpoint.Engine == "docker" {
		command = command.WithWindowsHostSteps(core.HostStopContainer{Engine: "docker", Session: sessionID, Container: endpoint.ContainerID})
	}
	command = endpoint.HostCommand(core.SshTrafficClassControl, command)
	return &core.CommandPlan{
		Description: "stop environment container " + sessionID,
		Commands:    []core.CommandSpec{command},
	}, nil
}

const appleStopContainerScript = `set -eu
container=$1
running=$(container list --quiet)
for id in $running; do
    if [ "$id" = "$container" ]; then container stop --time 0 "$container" >/dev/null; fi
done
running=$(container list --quiet)
for id in $running; do
    [ "$id" != "$container" ] || { echo 'Apple session container is still running' >&2; exit 1; }
done
`

const dockerStopContainerScript = `set -eu
container=$1
session=$2
if identity=$(docker container inspect --format '{{index .Config.Labels "dev.mj.managed"}}|{{index .Config.Labels "dev.mj.session"}}' "$container" 2>/dev/null); then
    [ "$identity" = "true|$session" ] || { echo 'refusing to stop a foreign Docker container' >&2; exit 2; }
    running=$(docker container inspect --format '{{.State.Running}}' "$container")
    case $running in
        true) docker stop --time 0 "$container" >/dev/null ;;
        false) ;;
        *) echo 'unknown Docker container execution state' >&2; exit 1 ;;
    esac
    running=$(docker container inspect --format '{{.State.Running}}' "$container")
    [ "$running" = false ] || { echo 'Docker session container is still running' >&2; exit 1; }
else
    resource_absent docker container "$container" || { echo 'could not determine whether the Docker session container exists' >&2; exit 1; }
fi
`

// podmanCleanupPlan removes a stopped Podman session's container and
// storage, in that order. Over SSH the steps run as one script, so a host far
// from the daemon costs one round trip instead of four; a step that fails
// stops the script before the next one, and the error names the step. A
// local engine runs each step as its own command.
func podmanCleanupPlan(locator *core.TargetsTargetLocator, sessionID string, removeSharedCache bool) (core.CommandPlan, error) {
	var ssh *core.SshTarget
	switch locator.Kind {
	case core.TargetsTargetLocatorLocalPodman:
	case core.TargetsTargetLocatorSshPodman:
		ssh = locator.SSH
	default:
		panic("Podman cleanup requires a Podman locator")
	}
	containerID, workspaceStorage := locator.ContainerID, locator.WorkspaceStorage
	removeContainerScript := resourceExistsScript + podmanStopContainerScript + podmanContainerIdentityScript + podmanRemoveContainerScript
	steps := []podmanCleanupStep{{
		purpose: "remove exact stopped Podman session container",
		stage:   core.ProvisionStage{Kind: core.ProvisionStageRemovingContainer},
		argv:    []string{"sh", "-c", removeContainerScript, "mj-remove-container", containerID, sessionID},
		windows: core.HostRemoveContainer{Engine: "podman", Session: sessionID, Container: containerID},
	}}
	removingStorage := core.ProvisionStage{Kind: core.ProvisionStageRemovingStorage}
	switch workspaceStorage.EffectiveKind() {
	case core.TargetsPodmanWorkspaceLocatorVolume:
		script := resourceExistsScript + podmanRemoveOwnedVolumeScript + "set -eu\nremove_owned_podman_volume \"$1\" \"$2\" 'Podman workspace volume'\n"
		steps = append(steps, podmanCleanupStep{
			purpose: "remove exact Podman session workspace volume",
			stage:   removingStorage,
			argv:    []string{"sh", "-c", script, "mj-remove-volume", workspaceStorage.Name, sessionID},
			windows: core.HostRemoveVolume{Engine: "podman", Session: sessionID, Volume: workspaceStorage.Name, What: "Podman workspace volume"},
		})
	case core.TargetsPodmanWorkspaceLocatorHostPath:
		helper := core.JoinRemoteCommand(workspaceStorage.Helper)
		script := strings.ReplaceAll(`set -eu
resource=$1
state=$({helper} status "$resource")
case $state in
    present) {helper} destroy "$resource" ;;
    absent) ;;
    *) echo "workspace helper returned invalid status $state for $resource" >&2; exit 1 ;;
esac
[ "$({helper} status "$resource")" = absent ] || {
    echo "workspace helper did not destroy $resource" >&2
    exit 1
}
`, "{helper}", helper)
		steps = append(steps, podmanCleanupStep{
			purpose: "remove exact helper-managed Podman session workspace",
			stage:   removingStorage,
			argv:    []string{"sh", "-c", script, "mj-remove-host-workspace", workspaceStorage.Resource},
			windows: core.HostRemoveWorkspace{Helper: workspaceStorage.Helper, Resource: workspaceStorage.Resource},
		})
	case core.TargetsPodmanWorkspaceLocatorContainerLayer:
	}
	temporaryVolume := ContainerTemporaryVolumeName(containerID)
	temporaryCleanup := resourceExistsScript + podmanRemoveOwnedVolumeScript + "set -eu\nremove_owned_podman_volume \"$1\" \"$2\" 'Podman temporary volume'\n"
	steps = append(steps, podmanCleanupStep{
		purpose: "remove exact Podman session temporary volume",
		stage:   removingStorage,
		argv:    []string{"sh", "-c", temporaryCleanup, "mj-remove-temporary-volume", temporaryVolume, sessionID},
		windows: core.HostRemoveVolume{Engine: "podman", Session: sessionID, Volume: temporaryVolume, What: "Podman temporary volume"},
	})
	if removeSharedCache {
		snapshot := podmanCleanupStep{
			purpose: "remove Podman session Git cache snapshot",
			stage:   core.ProvisionStage{Kind: core.ProvisionStageCleaningCache},
			argv:    []string{"rm", "-rf", "--", ".cache/mjolnir/git/sessions/" + sessionID},
		}
		if step, ok := cacheSnapshotHostStep(sessionID); ok {
			snapshot.windows = step
		}
		steps = append(steps, snapshot)
	}
	var commands []core.CommandSpec
	if ssh != nil {
		scripted := make([]core.CommandStep, 0, len(steps))
		for _, step := range steps {
			scripted = append(scripted, core.NewCommandStep(step.purpose, step.argv))
		}
		commands = []core.CommandSpec{
			core.SSHCommandOwned(core.SshTrafficClassControl, ssh, core.StepScript(scripted)).
				WithPurpose("clean up stopped Podman session container and storage").
				WithStage(core.ProvisionStage{Kind: core.ProvisionStageRemovingContainer}).
				WithWarnOnStderr(),
		}
	} else {
		for index, step := range steps {
			command := core.NewCommandSpec(step.argv[0], step.argv[1:]).WithPurpose(step.purpose).WithStage(step.stage)
			if step.windows != nil {
				command = command.WithWindowsHostSteps(step.windows)
			}
			// Only the container's removal reports warnings on success.
			if index == 0 {
				command = command.WithWarnOnStderr()
			}
			commands = append(commands, command)
		}
	}
	return core.CommandPlan{
		Description: "clean up stopped Mjolnir session " + sessionID,
		Commands:    commands,
	}, nil
}

// finishContainerRemoval completes the removal of a session's Podman container
// when an earlier removal was interrupted, and leaves a container in any other
// state alone. Such a container keeps its name, and Podman can neither start
// nor inspect it. Named volumes stay. The caller must have the user's consent,
// or own the interrupted removal. container is a name, or the full ID when the
// caller recorded which container it retired.
func finishContainerRemoval(host *core.ImageHost, container, sessionID string, executor core.CommandExecutor) error {
	if host.Engine() != "podman" {
		return nil
	}
	script := resourceExistsScript + podmanStopContainerScript + podmanContainerIdentityScript +
		"[ \"$mj_state\" = removing ] || exit 0\n" + podmanRemoveContainerScript
	command := host.Command([]string{"sh", "-c", script, "mj-finish-removal", container, sessionID},
		"finish the interrupted removal of the session container")
	if host.SSH == nil {
		command = command.WithWindowsHostSteps(core.HostRemoveContainer{Engine: "podman", Session: sessionID, Container: container, OnlyInterrupted: true})
	}
	output, err := executor.Execute(&command)
	if err != nil {
		return err
	}
	_, err = CheckOutput(&command, output)
	return err
}

// FinishInterruptedRemoval frees the name of the container a restore is about
// to create, when an earlier removal of this session's container left it taken.
// Only Podman leaves one; any other target is left alone.
func FinishInterruptedRemoval(template *core.TargetsTargetTemplate, container, sessionID string, executor core.CommandExecutor) error {
	var host core.ImageHost
	switch template.Kind {
	case core.TargetsTargetTemplateLocalPodman:
		host = core.ImageHost{Kind: core.ImageHostLocalPodman}
	case core.TargetsTargetTemplateSshPodman:
		ssh := template.SSH.Clone()
		host = core.ImageHost{Kind: core.ImageHostSshPodman, SSH: &ssh}
	default:
		return nil
	}
	return finishContainerRemoval(&host, container, sessionID, executor)
}

// cacheSnapshotHostStep is a Windows controller's form of removing a session's
// Git cache snapshot from its own cache; false when this computer has no home
// directory, and so no cache to remove it from.
func cacheSnapshotHostStep(sessionID string) (core.HostStep, bool) {
	home, ok := core.UserHome()
	if !ok {
		return nil, false
	}
	return core.HostRemoveTree{Path: filepath.Join(home, ".cache", "mjolnir", "git", "sessions", sessionID)}, true
}

// podmanCleanupStep is one removal in podmanCleanupPlan, in the order it must
// run.
type podmanCleanupStep struct {
	purpose string
	stage   core.ProvisionStage
	argv    []string
	// windows is the step for a Windows controller's own Podman.
	windows core.HostStep
}

// CleanupTargetIsConfirmedAbsent confirms that a container is absent after
// its exact delete command failed. Other target deletion commands are
// already idempotent: filesystem removal uses `rm -rf`, Podman uses
// `--ignore`, and EC2 termination is an idempotent API operation. Apple
// lists exact container IDs; Docker checks both the exact container name and
// exact session-labeled volumes while distinguishing an unavailable daemon
// from absence.
func CleanupTargetIsConfirmedAbsent(locator *core.TargetsTargetLocator, sessionID string, executor core.CommandExecutor) (bool, error) {
	if err := core.VerifyLocator(locator, sessionID); err != nil {
		return false, err
	}
	if core.IsBorrowed(locator) {
		return false, errors.New("refusing to operate on a target borrowed from another session; act on the owning session instead")
	}
	if endpoint, ok := locator.ContainerEndpoint(); ok && endpoint.Engine == "container" {
		container := ParkedContainer{endpoint: endpoint, owner: sessionID}
		availability, err := container.appleContainerAvailability(executor, CheckRetention)
		if err != nil {
			return false, err
		}
		switch availability {
		case TargetAvailabilityMissing:
			return true, nil
		case TargetAvailabilityReachable:
			return false, nil
		default:
			return false, errors.New("could not confirm Apple session container is absent: SSH connection failed")
		}
	}
	var command core.CommandSpec
	switch locator.Kind {
	case core.TargetsTargetLocatorLocalDocker, core.TargetsTargetLocatorSshDocker:
		command = core.NewCommandSpec("sh", []string{
			"-c",
			resourceExistsScript + `status=0
resource_exists docker container "$1" || status=$?
case $status in 0) exit 1 ;; 1) ;; *) exit 2 ;; esac
volumes=$(docker volume ls --quiet --filter label=dev.mj.managed=true --filter "label=dev.mj.session=$2") || exit 2
[ -z "$volumes" ] || exit 1
`,
			"hel-confirm-absent",
			locator.ContainerID,
			sessionID,
		}).WithPurpose("confirm exact Docker session resources are absent").
			// A Windows controller's own Docker holds only the container and
			// its temporary volume (see dockerContainerRun).
			WithWindowsHostSteps(core.HostConfirmAbsent{
				Engine:          "docker",
				Container:       locator.ContainerID,
				TemporaryVolume: ContainerTemporaryVolumeName(locator.ContainerID),
			})
		endpoint, _ := locator.ContainerEndpoint()
		command = endpoint.HostCommand(core.SshTrafficClassControl, command)
	case core.TargetsTargetLocatorLocalPodman:
		command = podmanAbsenceCommand(nil, locator.ContainerID, &locator.WorkspaceStorage, sessionID)
	case core.TargetsTargetLocatorSshPodman:
		command = podmanAbsenceCommand(locator.SSH, locator.ContainerID, &locator.WorkspaceStorage, sessionID)
	case core.TargetsTargetLocatorSshNitro:
		command = nitroAbsenceCommand(locator.SSH, locator.ContainerID)
	default:
		return false, nil
	}
	output, err := executor.Execute(&command)
	if err != nil {
		return false, err
	}
	switch output.Status {
	case 0:
		return true, nil
	case 1:
		return false, nil
	}
	return false, fmt.Errorf("%s failed with status %d: %s", command.Purpose, output.Status, lossyText(output.Stderr))
}

func podmanAbsenceCommand(ssh *core.SshTarget, containerID string, workspaceStorage *core.TargetsPodmanWorkspaceLocator, sessionID string) core.CommandSpec {
	var storageCheck, storage string
	switch workspaceStorage.EffectiveKind() {
	case core.TargetsPodmanWorkspaceLocatorVolume:
		storageCheck = `resource_exists podman volume "$3"
case $? in
    0) exit 1 ;;
    1) exit 0 ;;
    *) exit 2 ;;
esac`
		storage = workspaceStorage.Name
	case core.TargetsPodmanWorkspaceLocatorHostPath:
		helper := core.JoinRemoteCommand(workspaceStorage.Helper)
		storageCheck = strings.ReplaceAll(`state=$({helper} status "$3") || exit 2
case $state in
    absent) exit 0 ;;
    present) exit 1 ;;
    *) exit 2 ;;
esac`, "{helper}", helper)
		storage = workspaceStorage.Resource
	default:
		storageCheck = "exit 0"
		storage = "-"
	}
	script := resourceExistsScript + `resource_exists podman container "$1"
case $? in
    0) exit 1 ;;
    1) ;;
    *) exit 2 ;;
esac
resource_exists podman volume "$4"
case $? in
    0) exit 1 ;;
    1) ;;
    *) exit 2 ;;
esac
` + storageCheck
	args := []string{
		"sh",
		"-c",
		script,
		"mj-confirm-podman-absent",
		containerID,
		sessionID,
		storage,
		ContainerTemporaryVolumeName(containerID),
	}
	var command core.CommandSpec
	if ssh != nil {
		command = core.SSHCommandOwned(core.SshTrafficClassControl, ssh, args)
	} else {
		absent := core.HostConfirmAbsent{Engine: "podman", Container: containerID, TemporaryVolume: ContainerTemporaryVolumeName(containerID)}
		switch workspaceStorage.EffectiveKind() {
		case core.TargetsPodmanWorkspaceLocatorVolume:
			absent.Volume = workspaceStorage.Name
		case core.TargetsPodmanWorkspaceLocatorHostPath:
			absent.Helper, absent.Resource = workspaceStorage.Helper, workspaceStorage.Resource
		case core.TargetsPodmanWorkspaceLocatorContainerLayer:
		}
		command = core.NewCommandSpec(args[0], args[1:]).WithWindowsHostSteps(absent)
	}
	return command.WithPurpose("confirm exact Podman session resources are absent")
}

// StoppedCleanupPlan is a removal plan that follows completed managed Stop
// and retains the launch permits. This authority does not assert
// containment of arbitrary detached writers.
type StoppedCleanupPlan[P StoppedWorkerProof] struct {
	proof P
	plan  WorkerControlPlan
}

// StoppedWorkerProof is proof that the managed Stop of one exact worker
// completed and that its launch permits are still held. The lifecycle code
// that performs the Stop issues it; nothing in this package can construct
// one, so a removal plan that skips the worker's own stop cannot be built
// from a guess.
type StoppedWorkerProof interface {
	SessionID() string
	Target() *core.TargetsTargetLocator
	Root() string
}

func (p *StoppedCleanupPlan[P]) Execute(executor core.CommandExecutor, stager ControlWorkerStager) ([]core.CommandOutput, error) {
	return p.plan.Execute(executor, stager)
}

func (p *StoppedCleanupPlan[P]) ExecuteContext(ctx context.Context, executor core.CommandExecutor, stager ControlWorkerStager) ([]core.CommandOutput, error) {
	return p.plan.ExecuteContext(ctx, executor, stager)
}

// ensureStoppedRoot refuses a proof whose worker root is no longer the one
// its target resolves to.
func ensureStoppedRoot(proof StoppedWorkerProof) error {
	root, err := core.WorkerRoot(proof.Target(), proof.SessionID())
	if err != nil {
		return err
	}
	if root != proof.Root() {
		return errors.New("stopped worker root changed")
	}
	return nil
}

func CloseStoppedTargetPlan[P StoppedWorkerProof](proof P) (StoppedCleanupPlan[P], error) {
	if err := ensureStoppedRoot(proof); err != nil {
		return StoppedCleanupPlan[P]{}, err
	}
	plan, err := closePlanScoped(proof.Target(), proof.SessionID(), true, proof)
	if err != nil {
		return StoppedCleanupPlan[P]{}, err
	}
	return StoppedCleanupPlan[P]{proof: proof, plan: plan}, nil
}

func RetireStoppedMoveTargetPlan[P StoppedWorkerProof](proof P) (StoppedCleanupPlan[P], error) {
	if err := ensureStoppedRoot(proof); err != nil {
		return StoppedCleanupPlan[P]{}, err
	}
	plan, err := closePlanScoped(proof.Target(), proof.SessionID(), false, proof)
	if err != nil {
		return StoppedCleanupPlan[P]{}, err
	}
	return StoppedCleanupPlan[P]{proof: proof, plan: plan}, nil
}

func StoppedBorrowedWorkerCleanupPlan[P StoppedWorkerProof](proof P) (StoppedCleanupPlan[P], error) {
	if err := ensureStoppedRoot(proof); err != nil {
		return StoppedCleanupPlan[P]{}, err
	}
	plan, err := borrowedWorkerCleanupPlanScoped(proof.Target(), proof.SessionID(), proof)
	if err != nil {
		return StoppedCleanupPlan[P]{}, err
	}
	return StoppedCleanupPlan[P]{proof: proof, plan: plan}, nil
}
