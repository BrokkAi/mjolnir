// Port of mj-controller/src/controller/move_session.rs: snapshot transfer and the direct peer route.

package controller

import (
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Stream a cross-target Move archive and optional `.mj/keep/<session-id>/`
// directory (excluding `operation.selection.skip_keep_paths`) straight from
// `source` to `destination` via `transport::transfer_move_stream_with_direct`
// (`SameHost` -> `DirectPush` -> `DirectPull` -> `DaemonStream`), persisting
// `operation.transfer_route`, reporting the chosen route (plus keep bytes on
// `DaemonStream`), and cleaning up ephemeral key files on every exit path.
type emptyMoveSections[E core.CommandExecutor] struct {
	executor           E
	sourceCleanup      core.CommandSpec
	destinationCleanup core.CommandSpec
}

// Rust: `Drop::drop`.
func (e *emptyMoveSections[E]) Drop() {
	panic("unported: mj-controller/src/controller/move_session.rs EmptyMoveSections::drop")
}

func transferMoveSnapshotToDestination(operation *core.MoveOperation, source *core.TargetsTargetLocator, sourceWorkerRoot string, destination *core.TargetsTargetLocator, destinationWorkerRoot string, destinationArchive string, sourceKeepDir *string, destinationKeepDir *string, executor core.CommandExecutor) (TransferReceipt, error) {
	panic("unported: mj-controller/src/controller/move_session.rs transfer_move_snapshot_to_destination")
}

// Forget the keys this attempt recorded (those from `attempt_keys_start`) when
// the transfer's own cleanup reports it removed them all, which it also does
// after a failed transfer. Running the recovery cleanup over them would only
// repeat its SSH calls. Keys carried over from earlier attempts stay.
func dropCredentialsRemovedByTransfer(grantedKeys *[]core.GrantedMoveKey, attemptKeysStart int, peer *DirectPeerConfig) bool {
	panic("unported: mj-controller/src/controller/move_session.rs drop_credentials_removed_by_transfer")
}

func formatTransferBytes(bytesArg uint64) string {
	panic("unported: mj-controller/src/controller/move_session.rs format_transfer_bytes")
}

// Nested in `format_transfer_bytes` in Rust.
const formatTransferBytesKib float64 = 1024.0

// Nested in `format_transfer_bytes` in Rust.
const formatTransferBytesMib float64 = formatTransferBytesKib * 1024.0

// Probe verified peer SSH host keys and paths over the daemon's already-trusted
// SSH connections to build a `DirectPeerConfig` for `DirectPush` / `DirectPull`.
// Returns `None` when either endpoint is local, is a Docker or Apple container
// target, or lacks a runnable host-side worker binary for `authorized-keys`,
// falling back cleanly to framed `DaemonStream`.
//
// EC2 instances are identified only through `ec2_lookup` (the local `mj ec2`
// records); nothing on a remote host is asked who it is. Two instances in one
// VPC and region talk over private IPs, otherwise over public IPs, and each
// side's security group gets the grant its peer needs.
func tryBuildDirectPeerConfig(operationID string, source *core.TargetsTargetLocator, sourceWorkerRoot string, destination *core.TargetsTargetLocator, destinationWorkerRoot string, keep KeepTransferOptions, executor core.CommandExecutor, ec2 Ec2SecurityGroupClient, ec2Lookup func(*core.TargetsTargetLocator) (core.Ec2InstanceRef, bool)) (DirectPeerConfig, bool) {
	panic("unported: mj-controller/src/controller/move_session.rs try_build_direct_peer_config")
}

func sshHostOf(ssh *core.SshTarget) string {
	panic("unported: mj-controller/src/controller/move_session.rs ssh_host_of")
}

// An EC2 endpoint's identity from local records and its network placement.
type ec2Endpoint struct {
	instance core.Ec2InstanceRef
	network  Ec2InstanceNetwork
}

func (e *ec2Endpoint) securityGroup() (string, bool) {
	panic("unported: mj-controller/src/controller/move_session.rs Ec2Endpoint::security_group")
}

func (e *ec2Endpoint) grant(peerIP string) (Ec2GrantTarget, bool) {
	panic("unported: mj-controller/src/controller/move_session.rs Ec2Endpoint::grant")
}

// `None` when the locator is not a recorded EC2 instance or AWS cannot
// describe it; that endpoint then simply gets no security-group grant.
func resolveEC2Endpoint(locator *core.TargetsTargetLocator, lookup func(*core.TargetsTargetLocator) (core.Ec2InstanceRef, bool), ec2 Ec2SecurityGroupClient) (ec2Endpoint, bool) {
	panic("unported: mj-controller/src/controller/move_session.rs resolve_ec2_endpoint")
}

// Addresses and security-group grants a direct Move uses between two hosts.
//
// Rust derives: Debug, Default
type directEc2Route struct {
	// Address of the source as the destination sees it (`authorized_keys` `from=`).
	sourceAddress      *string
	destinationAddress *string
	// Host the other side's SSH connects to when it replaces the configured one.
	sourceSSHAddress      *string
	destinationSSHAddress *string
	destinationGrant      *Ec2GrantTarget
	sourceGrant           *Ec2GrantTarget
}

func planDirectEC2Route(sourceHost string, destinationHost string, source *ec2Endpoint, destination *ec2Endpoint) directEc2Route {
	panic("unported: mj-controller/src/controller/move_session.rs plan_direct_ec2_route")
}

// How the host-side worker binary (the one that edits `authorized_keys`) is
// found. A bare or EC2 host runs the session's own `{worker_root}/hel`; a
// container host has no such binary on the host, so the probe looks for one
// that runs there.
type hostWorker interface{ isHostWorker() }

type hostWorkerKnown struct {
	value string
}

type hostWorkerFindOnPodmanHost struct{}

type hostWorkerFindOnNitroHost struct{}

func (hostWorkerKnown) isHostWorker()            {}
func (hostWorkerFindOnPodmanHost) isHostWorker() {}
func (hostWorkerFindOnNitroHost) isHostWorker()  {}

func directSSHEndpoint(locator *core.TargetsTargetLocator, workerRoot string) (*core.SshTarget, hostWorker, bool) {
	panic("unported: mj-controller/src/controller/move_session.rs direct_ssh_endpoint")
}

type sshHostProbe struct {
	home          string
	hostKey       string
	hostWorkerBin string
}

// One SSH round trip: the login home, the trusted SSH host key and, for
// container hosts, a host worker binary that runs here and knows
// `authorized-keys`. `None` when any of them is missing.
func probeSSHHostIdentity(hostLocator *core.TargetsTargetLocator, hostWorker hostWorker, executor core.CommandExecutor) (sshHostProbe, bool) {
	panic("unported: mj-controller/src/controller/move_session.rs probe_ssh_host_identity")
}
