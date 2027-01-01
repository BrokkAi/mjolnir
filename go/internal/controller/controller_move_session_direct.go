// Port of mj-controller/src/controller/move_session.rs: snapshot transfer and the direct peer route.

package controller

import (
	"context"
	"crypto/sha256"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync/atomic"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// The empty archive sections a Move framed for a keep-only stream. Rust
// removes them when the value drops; Go callers defer Drop.
type emptyMoveSections[E core.CommandExecutor] struct {
	executor           E
	sourceCleanup      core.CommandSpec
	destinationCleanup core.CommandSpec
}

// Rust: `Drop::drop`.
func (e *emptyMoveSections[E]) Drop() {
	for _, command := range []*core.CommandSpec{&e.sourceCleanup, &e.destinationCleanup} {
		output, err := e.executor.ExecuteCleanup(command)
		if err != nil {
			slog.Warn("could not remove empty Move stream section", "error", err.Error())
		} else if output.Status != 0 {
			slog.Warn("could not remove empty Move stream section", "status", output.Status)
		}
	}
}

func appendDirectMoveGrants(operation *core.MoveOperation, peer *DirectPeerConfig, src *directMoveSource, destinationMachineID *core.MachineID, destination *core.TargetsTargetLocator, destinationWorkerRoot string) {
	comment := fmt.Sprintf("mj-move-%s", peer.OperationID)
	var sourceSSH, destinationSSH *core.SshTarget
	if ssh, _, ok := directSSHEndpoint(&src.backend, src.workerRoot); ok {
		sourceSSH = directCloneSSHTarget(ssh)
	}
	if ssh, _, ok := directSSHEndpoint(destination, destinationWorkerRoot); ok {
		destinationSSH = directCloneSSHTarget(ssh)
	}
	operation.GrantedKeys = append(operation.GrantedKeys,
		core.GrantedMoveKey{
			Host:               peer.SourceAddress,
			Comment:            comment,
			PrivateKeyPath:     directStringPointer(core.Join(peer.SourceStageDir, fmt.Sprintf("mj-move-%s.key", peer.OperationID))),
			KnownHostsPath:     directStringPointer(core.Join(peer.SourceStageDir, fmt.Sprintf("mj-move-%s.known_hosts", peer.OperationID))),
			AuthorizedKeysPath: directStringPointer(peer.SourceAuthorizedKeys),
			WorkerBin:          directStringPointer(peer.SourceHostWorkerBin),
			SSHTarget:          sourceSSH,
			MachineID:          (*string)(src.machineID),
		},
		core.GrantedMoveKey{
			Host:               peer.DestinationAddress,
			Comment:            comment,
			PrivateKeyPath:     directStringPointer(core.Join(peer.DestinationStageDir, fmt.Sprintf("mj-move-%s.pull.key", peer.OperationID))),
			KnownHostsPath:     directStringPointer(core.Join(peer.DestinationStageDir, fmt.Sprintf("mj-move-%s.pull.known_hosts", peer.OperationID))),
			AuthorizedKeysPath: directStringPointer(peer.DestinationAuthorizedKeys),
			WorkerBin:          directStringPointer(peer.DestinationHostWorkerBin),
			SSHTarget:          destinationSSH,
			MachineID:          (*string)(destinationMachineID),
		},
	)
}

// Stream a cross-target Move archive and optional `.mj/keep/<session-id>/`
// directory (excluding `operation.selection.skip_keep_paths`) straight from
// `source` to `destination` via `transport::transfer_move_stream_with_direct`
// (`SameHost` -> `DirectPush` -> `DirectPull` -> `DaemonStream`), persisting
// `operation.transfer_route`, reporting the chosen route (plus keep bytes on
// `DaemonStream`), and cleaning up ephemeral key files on every exit path.
func (c *Controller) transferMoveSnapshotToDestination(ctx context.Context, operation *core.MoveOperation, src *directMoveSource, destinationMachineID *core.MachineID, destination *core.TargetsTargetLocator, destinationWorkerRoot string, destinationArchive string, destinationKeepDir *string, executor core.CommandExecutor) (_ TransferReceipt, resultErr error) {
	source, sourceWorkerRoot := &src.backend, src.workerRoot
	ctx, finish := core.CommandExecutorCancellationContext(ctx, executor, "move ingress")
	defer finish(&resultErr)
	var emptySections *emptyMoveSections[core.CommandExecutor]
	// Rust drops `empty_sections` on every exit and, explicitly, before the
	// receipt is recorded; the guard runs once.
	dropEmptySections := func() {
		if emptySections != nil {
			emptySections.Drop()
			emptySections = nil
		}
	}
	defer dropEmptySections()

	var sourceArchive, archiveDestination, sha256Hex string
	if snapshot := operation.SourceSnapshot; snapshot != nil {
		sourceArchive = snapshot.ArchivePath
		archiveDestination = destinationArchive
		sha256Hex = snapshot.Sha256
	} else {
		// Older workers' Move-stream CLI requires an archive section even when
		// only keep data is sent, so frame an empty file for compatibility.
		name, err := core.NewCommandID("empty-move-stream")
		if err != nil {
			return TransferReceipt{}, err
		}
		sourcePath := core.Join(sourceWorkerRoot, name)
		destinationPath := core.Join(destinationWorkerRoot, name)
		cleanup := func(target *core.TargetsTargetLocator, path string) (core.CommandSpec, error) {
			return core.CommandOnLocator(
				core.SshTrafficClassControl,
				target,
				operation.Selection.SessionID,
				[]string{"rm", "-f", "--", path},
				"remove empty Move stream section",
			)
		}
		sourceCleanup, err := cleanup(source, sourcePath)
		if err != nil {
			return TransferReceipt{}, err
		}
		destinationCleanup, err := cleanup(destination, destinationPath)
		if err != nil {
			return TransferReceipt{}, err
		}
		emptySections = &emptyMoveSections[core.CommandExecutor]{
			executor:           executor,
			sourceCleanup:      sourceCleanup,
			destinationCleanup: destinationCleanup,
		}
		create, err := core.CommandOnLocator(
			core.SshTrafficClassControl,
			source,
			operation.Selection.SessionID,
			[]string{"sh", "-c", ": > \"$1\"", "mj-empty-move-section", sourcePath},
			"create empty Move stream section",
		)
		if err != nil {
			return TransferReceipt{}, err
		}
		if _, err := targets.ExecuteChecked(executor, create); err != nil {
			return TransferReceipt{}, err
		}
		emptyDigest := sha256.Sum256(nil)
		sourceArchive, archiveDestination, sha256Hex = sourcePath, destinationPath, core.LowerHex(emptyDigest[:])
	}

	keep := KeepTransferOptions{
		KeepDir:  cloneOptionalString(src.keepDir),
		KeepDest: cloneOptionalString(destinationKeepDir),
		Skip:     slices.Clone(operation.Selection.SkipKeepPaths),
	}
	streamCfg := WorkerStreamConfig{
		SourceWorkerBin:      sourceWorkerRoot + "/hel",
		DestinationWorkerBin: destinationWorkerRoot + "/hel",
		Keep:                 directCloneKeepTransferOptions(keep),
	}

	var directPeer *DirectPeerConfig
	if !TargetsShareHost(source, destination) {
		ec2Client := NewAwsEc2Client(ctx)
		if peer, ok := tryBuildDirectPeerConfig(
			operation.OperationID,
			source,
			sourceWorkerRoot,
			destination,
			destinationWorkerRoot,
			keep,
			executor,
			&ec2Client,
			core.LookupEc2HostForLocator,
		); ok {
			directPeer = &peer
		}
	}
	// Keys appended below belong to this attempt; anything before them was
	// carried over from an earlier interrupted attempt.
	attemptKeysStart := len(operation.GrantedKeys)
	if directPeer != nil {
		// Persist ephemeral key ownership BEFORE installing keys on either host,
		// preserving any carried-over unrevoked keys from earlier moves.
		appendDirectMoveGrants(operation, directPeer, src, destinationMachineID, destination, destinationWorkerRoot)
		operation.UpdatedAt = now()
		if err := store.SaveMoveOperation(operation); err != nil {
			return TransferReceipt{}, err
		}
	}

	var ec2Manager *Ec2GrantManager[Ec2GrantStore, Ec2SecurityGroupClient]
	if directPeer != nil && (directPeer.DestinationEC2Grant != nil || directPeer.SourceEC2Grant != nil) {
		// Rust: `daemon_instance_id().ok()`; without an instance id no grants
		// are managed.
		if instanceID, err := store.DaemonInstanceID(); err == nil {
			client := newMoveGrantClient(ctx, executor)
			manager := NewEc2GrantManager[Ec2GrantStore, Ec2SecurityGroupClient](
				&SqliteEc2GrantStore{},
				&client,
				instanceID,
				DefaultEc2GrantConfig(),
			)
			ec2Manager = &manager
		}
	}

	receipt, resultErr := TransferMoveStreamWithDirect(
		source,
		sourceArchive,
		destination,
		archiveDestination,
		sha256Hex,
		executor,
		streamCfg,
		directPeer,
		ec2Manager,
	)
	attemptRemoved := dropCredentialsRemovedByTransfer(&operation.GrantedKeys, attemptKeysStart, directPeer)
	if len(operation.GrantedKeys) != 0 {
		c.cleanupMoveCredentials(operation, []*core.TargetsTargetLocator{source, destination}, executor, nil)
	}
	if attemptRemoved && resultErr != nil {
		// A successful transfer saves the receipt and the updated grants
		// together below. Preserve the transfer failure if recording fails.
		operation.UpdatedAt = now()
		if err := store.SaveMoveOperation(operation); err != nil {
			slog.Warn("could not record Move transfer cleanup", "operation_id", operation.OperationID, "error", err)
		}
	}
	if len(operation.GrantedKeys) != 0 {
		SpawnMoveKeyCleanupBackground()
	}
	if resultErr != nil {
		return TransferReceipt{}, resultErr
	}
	dropEmptySections()
	route := receipt.Route
	operation.TransferRoute = &route
	operation.UpdatedAt = now()
	if err := store.SaveMoveOperation(operation); err != nil {
		return TransferReceipt{}, err
	}
	var notice l10n.Message
	if receipt.Route == core.TransferRouteDaemonStream {
		notice = l10n.Msg("Transferred snapshot via %s (.mj/keep/: %s)", receipt.Route.LabelMessage(), formatTransferBytes(receipt.KeepBytes))
	} else {
		notice = l10n.Msg("Transferred snapshot via %s", receipt.Route.LabelMessage())
	}
	executor.NotifyNotice(notice)
	return receipt, nil
}

func directStringPointer(value string) *string { return &value }

func directCloneKeepTransferOptions(keep KeepTransferOptions) KeepTransferOptions {
	return KeepTransferOptions{
		KeepDir:  cloneOptionalString(keep.KeepDir),
		KeepDest: cloneOptionalString(keep.KeepDest),
		Skip:     slices.Clone(keep.Skip),
	}
}

func directCloneSSHTarget(ssh *core.SshTarget) *core.SshTarget {
	copied := *ssh
	copied.SSHArgs = slices.Clone(ssh.SSHArgs)
	return &copied
}

// Forget the keys this attempt recorded (those from `attempt_keys_start`) when
// the transfer's own cleanup reports it removed them all, which it also does
// after a failed transfer. Running the recovery cleanup over them would only
// repeat its SSH calls. Keys carried over from earlier attempts stay.
func dropCredentialsRemovedByTransfer(grantedKeys *[]core.GrantedMoveKey, attemptKeysStart int, peer *DirectPeerConfig) bool {
	removed := peer != nil && peer.Cleanup.IsClean() && len(*grantedKeys) > attemptKeysStart
	if removed {
		*grantedKeys = (*grantedKeys)[:attemptKeysStart]
	}
	return removed
}

func formatTransferBytes(bytesArg uint64) string {
	if bytesArg < 1024 {
		return fmt.Sprintf("%d B", bytesArg)
	} else if float64(bytesArg) < formatTransferBytesMib {
		return fmt.Sprintf("%.1f KiB", float64(bytesArg)/formatTransferBytesKib)
	}
	return fmt.Sprintf("%.1f MiB", float64(bytesArg)/formatTransferBytesMib)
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
	srcSSH, srcHostWorker, ok := directSSHEndpoint(source, sourceWorkerRoot)
	if !ok {
		return DirectPeerConfig{}, false
	}
	dstSSH, dstHostWorker, ok := directSSHEndpoint(destination, destinationWorkerRoot)
	if !ok {
		return DirectPeerConfig{}, false
	}
	hostLocator := func(ssh *core.SshTarget) *core.TargetsTargetLocator {
		return &core.TargetsTargetLocator{
			Kind:      core.TargetsTargetLocatorSshBare,
			SSH:       directCloneSSHTarget(ssh),
			Workspace: "",
			WorkerID:  nil,
		}
	}
	srcProbe, ok := probeSSHHostIdentity(hostLocator(srcSSH), srcHostWorker, executor)
	if !ok {
		return DirectPeerConfig{}, false
	}
	dstProbe, ok := probeSSHHostIdentity(hostLocator(dstSSH), dstHostWorker, executor)
	if !ok {
		return DirectPeerConfig{}, false
	}
	sourceEC2, sourceHasEC2 := resolveEC2Endpoint(source, ec2Lookup, ec2)
	destinationEC2, destinationHasEC2 := resolveEC2Endpoint(destination, ec2Lookup, ec2)
	var sourceEndpoint, destinationEndpoint *ec2Endpoint
	if sourceHasEC2 {
		sourceEndpoint = &sourceEC2
	}
	if destinationHasEC2 {
		destinationEndpoint = &destinationEC2
	}
	route := planDirectEC2Route(sshHostOf(srcSSH), sshHostOf(dstSSH), sourceEndpoint, destinationEndpoint)
	rewriteDestination := func(ssh *core.SshTarget, address *string) string {
		user, _, hasUser := directRsplitOnce(ssh.Destination, '@')
		switch {
		case address != nil && hasUser:
			return user + "@" + *address
		case address != nil:
			return *address
		default:
			return ssh.Destination
		}
	}
	sourceAddress := sshHostOf(srcSSH)
	if route.sourceAddress != nil {
		sourceAddress = *route.sourceAddress
	}
	destinationAddress := sshHostOf(dstSSH)
	if route.destinationAddress != nil {
		destinationAddress = *route.destinationAddress
	}
	return DirectPeerConfig{
		OperationID:               operationID,
		SourceAddress:             sourceAddress,
		DestinationAddress:        destinationAddress,
		DestinationSSHDestination: rewriteDestination(dstSSH, route.destinationSSHAddress),
		SourceSSHDestination:      rewriteDestination(srcSSH, route.sourceSSHAddress),
		DestinationHostKey:        dstProbe.hostKey,
		SourceHostKey:             srcProbe.hostKey,
		SourceStageDir:            core.Join(srcProbe.home, ".cache/mjolnir/move-stage"),
		DestinationStageDir:       core.Join(dstProbe.home, ".cache/mjolnir/move-stage"),
		DestinationAuthorizedKeys: core.Join(dstProbe.home, ".ssh/authorized_keys"),
		SourceAuthorizedKeys:      core.Join(srcProbe.home, ".ssh/authorized_keys"),
		SourceWorkerBin:           sourceWorkerRoot + "/hel",
		DestinationWorkerBin:      destinationWorkerRoot + "/hel",
		SourceHostWorkerBin:       srcProbe.hostWorkerBin,
		DestinationHostWorkerBin:  dstProbe.hostWorkerBin,
		DestinationEC2Grant:       route.destinationGrant,
		SourceEC2Grant:            route.sourceGrant,
		Keep:                      keep,
		// Rust: `Default::default()`, a fresh tracker no transfer has marked.
		Cleanup: DirectCleanupTracker{dirty: new(atomic.Bool)},
	}, true
}

// directRsplitOnce is Rust's `str::rsplit_once` for one separator byte.
func directRsplitOnce(text string, separator byte) (string, string, bool) {
	index := strings.LastIndexByte(text, separator)
	if index < 0 {
		return "", "", false
	}
	return text[:index], text[index+1:], true
}

func sshHostOf(ssh *core.SshTarget) string {
	if _, host, ok := directRsplitOnce(ssh.Destination, '@'); ok {
		return host
	}
	return ssh.Destination
}

// An EC2 endpoint's identity from local records and its network placement.
type ec2Endpoint struct {
	instance core.Ec2InstanceRef
	network  Ec2InstanceNetwork
}

func (e *ec2Endpoint) securityGroup() (string, bool) {
	if len(e.network.SecurityGroupIDs) == 0 {
		return "", false
	}
	return e.network.SecurityGroupIDs[0], true
}

func (e *ec2Endpoint) grant(peerIP string) (Ec2GrantTarget, bool) {
	securityGroup, ok := e.securityGroup()
	if !ok {
		return Ec2GrantTarget{}, false
	}
	region := e.instance.Region
	return NewEc2GrantTarget(
		Ec2GrantKeySSH(securityGroup, peerIP+"/32"),
		NewEc2GrantRoute(&region, cloneOptionalString(e.instance.AwsProfile)),
	), true
}

// `None` when the locator is not a recorded EC2 instance or AWS cannot
// describe it; that endpoint then simply gets no security-group grant.
func resolveEC2Endpoint(locator *core.TargetsTargetLocator, lookup func(*core.TargetsTargetLocator) (core.Ec2InstanceRef, bool), ec2 Ec2SecurityGroupClient) (ec2Endpoint, bool) {
	instance, ok := lookup(locator)
	if !ok {
		return ec2Endpoint{}, false
	}
	region := instance.Region
	network, err := ec2.DescribeInstance(instance.InstanceID, &region, instance.AwsProfile)
	if err != nil {
		slog.Warn("could not describe EC2 instance for direct Move; no security-group grant for it",
			"instance_id", instance.InstanceID,
			"error", err.Error())
		return ec2Endpoint{}, false
	}
	return ec2Endpoint{instance: instance, network: network}, true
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
	var route directEc2Route
	// grant is `Ec2Endpoint::grant` as an `Option`.
	grant := func(endpoint *ec2Endpoint, peerIP string) *Ec2GrantTarget {
		if target, ok := endpoint.grant(peerIP); ok {
			return &target
		}
		return nil
	}
	switch {
	case source != nil && destination != nil:
		src, dst := source, destination
		sameVPC := src.network.VpcID != nil &&
			dst.network.VpcID != nil &&
			*src.network.VpcID == *dst.network.VpcID &&
			src.instance.Region == dst.instance.Region
		_, srcHasGroup := src.securityGroup()
		_, dstHasGroup := dst.securityGroup()
		if sameVPC && src.network.PrivateIP != nil && dst.network.PrivateIP != nil && srcHasGroup && dstHasGroup {
			srcIP, dstIP := *src.network.PrivateIP, *dst.network.PrivateIP
			route.sourceAddress = directStringPointer(srcIP)
			route.destinationAddress = directStringPointer(dstIP)
			route.sourceSSHAddress = directStringPointer(srcIP)
			route.destinationSSHAddress = directStringPointer(dstIP)
			route.destinationGrant = grant(dst, srcIP)
			route.sourceGrant = grant(src, dstIP)
		} else if src.network.PublicIP != nil && dst.network.PublicIP != nil {
			srcIP, dstIP := *src.network.PublicIP, *dst.network.PublicIP
			route.sourceAddress = directStringPointer(srcIP)
			route.destinationAddress = directStringPointer(dstIP)
			route.destinationGrant = grant(dst, srcIP)
			route.sourceGrant = grant(src, dstIP)
		}
	case source != nil:
		if _, ok := parseIPv4(destinationHost); ok {
			route.sourceGrant = grant(source, destinationHost)
		}
	case destination != nil:
		if _, ok := parseIPv4(sourceHost); ok {
			route.destinationGrant = grant(destination, sourceHost)
		}
	}
	return route
}

// How the host-side worker binary (the one that edits `authorized_keys`) is
// found. A bare or EC2 host runs the session's own `{worker_root}/hel`; a
// container host has no such binary on the host, so the probe looks for one
// that runs there.
//
//sumtype:decl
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
	ssh := locator.SSH
	if ssh == nil {
		ssh = &core.SshTarget{}
	}
	switch locator.Kind {
	case core.TargetsTargetLocatorSshBare, core.TargetsTargetLocatorSshHostBare, core.TargetsTargetLocatorAwsEc2:
		return ssh, hostWorkerKnown{value: workerRoot + "/hel"}, true
	case core.TargetsTargetLocatorSshPodman:
		return ssh, hostWorkerFindOnPodmanHost{}, true
	case core.TargetsTargetLocatorSshNitro:
		return ssh, hostWorkerFindOnNitroHost{}, true
	default:
		// Docker and Apple container hosts keep the framed daemon stream.
		return nil, nil, false
	}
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
	script := "printf '%s\\n' \"$HOME\"\n" +
		"key=$( (cat /etc/ssh/ssh_host_ed25519_key.pub 2>/dev/null || cat /etc/ssh/ssh_host_rsa_key.pub 2>/dev/null) | head -n 1)\n" +
		"printf '%s\\n' \"$key\"\n" +
		hostWorkerScript(hostWorker)
	spec := core.LocatorCommand(
		core.SshTrafficClassControl,
		hostLocator,
		[]string{"sh", "-c", script},
	).WithPurpose("probe trusted SSH host identity for direct Move")
	out, err := executor.Execute(&spec)
	if err != nil {
		return sshHostProbe{}, false
	}
	if out.Status != 0 {
		return sshHostProbe{}, false
	}
	if !utf8.Valid(out.Stdout) {
		return sshHostProbe{}, false
	}
	lines := rustLines(string(out.Stdout))
	next := func() (string, bool) {
		if len(lines) == 0 {
			return "", false
		}
		line := lines[0]
		lines = lines[1:]
		return line, true
	}
	homeLine, ok := next()
	if !ok {
		return sshHostProbe{}, false
	}
	home := strings.TrimSpace(homeLine)
	keyLine, ok := next()
	if !ok {
		return sshHostProbe{}, false
	}
	parts := strings.Fields(strings.TrimSpace(keyLine))
	if len(parts) < 2 {
		return sshHostProbe{}, false
	}
	keyType, keyB64 := parts[0], parts[1]
	if home == "" || keyType == "" || keyB64 == "" {
		return sshHostProbe{}, false
	}
	var hostWorkerBin string
	switch worker := hostWorker.(type) {
	case hostWorkerKnown:
		hostWorkerBin = worker.value
	default:
		line, ok := next()
		if !ok {
			return sshHostProbe{}, false
		}
		hostWorkerBin = strings.TrimSpace(line)
	}
	if hostWorkerBin == "" {
		return sshHostProbe{}, false
	}
	return sshHostProbe{
		home:          home,
		hostKey:       keyType + " " + keyB64,
		hostWorkerBin: hostWorkerBin,
	}, true
}

// hostWorkerScript prints, on a container host, the host worker that knows
// `authorized-keys`: a Nitro host's own, or else the newest in the worker
// store. It reads the store with find and compares times with `-nt`, not with
// ls, which can print other names than the ones there (#2613, #2697). Builds
// being staged or retired have names that start with a dot.
func hostWorkerScript(hostWorker hostWorker) string {
	const knows = `[ -x "$cand" ] && "$cand" worker authorized-keys --help >/dev/null 2>&1`
	newest := `(store=$HOME/.local/share/hel/workers/worker-binaries; CDPATH= cd -P -- "$store" 2>/dev/null || exit 0; ` +
		`find . -mindepth 2 -maxdepth 2 -path './[!.]*/hel' 2>/dev/null | { best=; while IFS= read -r cand; do ` +
		`if { [ -z "$best" ] || [ "$cand" -nt "$best" ]; } && ` + knows + `; then best=$cand; fi; done; ` +
		`[ -z "$best" ] || printf '%s\n' "$store/${best#./}"; })`
	switch hostWorker.(type) {
	case hostWorkerKnown:
		return ""
	case hostWorkerFindOnPodmanHost:
		return newest + "\n"
	case hostWorkerFindOnNitroHost:
		return `cand=$HOME/.local/share/hel/microvm/hel; if ` + knows + `; then printf '%s\n' "$cand"; else ` + newest + "; fi\n"
	}
	return ""
}
