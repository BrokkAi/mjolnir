// Port of mj-controller/src/controller/move_session/transport.rs.

// Direct archive + `.mj/keep/` transport for Move operations.
//
// Chooses the transfer route in strict order:
// 1. **SameHost**: single host-local pipe through `exec -i` wrappers; zero
//    bytes leave the host.
// 2. **DirectPush**: ephemeral ed25519 keypair + verified peer `known_hosts`
//    (`StrictHostKeyChecking=yes`, `HostKeyAlias`) + restricted
//    `authorized_keys` on destination + optional shared EC2 SG ingress grant.
// 3. **DirectPull**: reverse direction when source cannot reach destination.
// 4. **DaemonStream**: streams source stdout through daemon memory directly
//    into destination stdin without writing to daemon disk.

package controller

import (
	"io"
	"os/exec"
	"sync/atomic"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Preview the transfer route without mutating any host, key, or AWS resource.
func PreviewTransferRoute(source *core.TargetsTargetLocator, destination *core.TargetsTargetLocator) core.RoutePreview {
	panic("unported: mj-controller/src/controller/move_session/transport.rs preview_transfer_route")
}

// Normalized host identity used to decide whether two targets share a machine.
type hostIdentity interface{ isHostIdentity() }

type hostIdentityLocal struct{}

type hostIdentitySsh struct {
	value core.SshTarget
}

func (hostIdentityLocal) isHostIdentity() {}
func (hostIdentitySsh) isHostIdentity()   {}

func transportHostIdentity(locator *core.TargetsTargetLocator) hostIdentity {
	panic("unported: mj-controller/src/controller/move_session/transport.rs host_identity")
}

// Returns `true` when `source` and `destination` resolve to the same machine
// (both local, or equal SSH host identity).
func TargetsShareHost(source *core.TargetsTargetLocator, destination *core.TargetsTargetLocator) bool {
	panic("unported: mj-controller/src/controller/move_session/transport.rs targets_share_host")
}

// Optional `.mj/keep/` transfer parameters threaded into export/receive commands.
//
// Rust derives: Debug, Clone, Default, PartialEq, Eq
type KeepTransferOptions struct {
	// Source `.mj/keep/<session-id>/` directory to stream after the archive.
	KeepDir *string
	// Destination `.mj/keep/<session-id>/` directory to extract into.
	KeepDest *string
	// Relative paths under `keep_dir` to exclude from the keep tar stream.
	Skip []string
}

// Worker binaries and `.mj/keep/` options for framed Move streams
// (`export-move-stream | receive-move-stream`). Used on `SameHost` and
// `DaemonStream` routes even when direct host-to-host SSH is unavailable.
type WorkerStreamConfig struct {
	SourceWorkerBin      string
	DestinationWorkerBin string
	Keep                 KeepTransferOptions
}

// Verified outcome of a Move archive (+ optional `.mj/keep/`) transfer.
type TransferReceipt struct {
	Route core.TransferRoute
	// `.mj/keep/` tar payload size in bytes reported by `receive-move-stream`
	// (0 when no keep directory was streamed or a raw transfer ran).
	KeepBytes uint64
}

func parseKeepTarBytes(stdout []byte) uint64 {
	panic("unported: mj-controller/src/controller/move_session/transport.rs parse_keep_tar_bytes")
}

// Optional parameters for direct host-to-host SSH push/pull transfers.
type DirectPeerConfig struct {
	OperationID string
	// Initiator's source address for `from="<addr>"` in `authorized_keys`.
	SourceAddress string
	// Destination's address for `from="<addr>"` on reverse pull.
	DestinationAddress string
	// SSH `user@host` (or host) used by source when pushing to destination.
	DestinationSSHDestination string
	// SSH `user@host` (or host) used by destination when pulling from source.
	SourceSSHDestination string
	// Verified SSH host key line for destination (without alias prefix).
	DestinationHostKey string
	// Verified SSH host key line for source (without alias prefix).
	SourceHostKey string
	// Stage directory on source host for temporary private key & `known_hosts`.
	SourceStageDir string
	// Stage directory on destination host for temporary private key & `known_hosts`.
	DestinationStageDir string
	// Path to `authorized_keys` on destination host (for DirectPush).
	DestinationAuthorizedKeys string
	// Path to `authorized_keys` on source host (for DirectPull).
	SourceAuthorizedKeys string
	// Worker binary that runs `export-move-stream` for the source: inside the
	// source container when container-backed, otherwise on the host.
	SourceWorkerBin string
	// Worker binary that runs `receive-move-stream` for the destination:
	// inside the destination container when container-backed, otherwise on
	// the host.
	DestinationWorkerBin string
	// Host-side worker binary running `worker authorized-keys install|remove`
	// on the source host. Differs from `source_worker_bin` for containers.
	SourceHostWorkerBin string
	// Host-side worker binary running `worker authorized-keys install|remove`
	// on the destination host. Differs from `destination_worker_bin` for
	// containers.
	DestinationHostWorkerBin string
	// Optional EC2 SG grant key to open on destination for DirectPush.
	DestinationEC2Grant *Ec2GrantTarget
	// Optional EC2 SG grant key to open on source for DirectPull.
	SourceEC2Grant *Ec2GrantTarget
	// Optional `.mj/keep/` source, destination, and `--skip` exclusions.
	Keep KeepTransferOptions
	// Reports whether every credential this transfer created was removed.
	Cleanup DirectCleanupTracker
}

// Shared record of whether the credentials a direct transfer created were all
// removed. Clones observe the same state, so the caller can read it even when
// the transfer returns an error.
//
// Clean means every removal the transfer's cleanup guards ran (the
// `authorized_keys` entry and the staged key and `known_hosts` files) exited
// zero; a transfer that created nothing is trivially clean.
//
// Rust derives: Debug, Clone, Default
type DirectCleanupTracker struct {
	dirty *atomic.Bool
}

func (d *DirectCleanupTracker) markDirty() {
	panic("unported: mj-controller/src/controller/move_session/transport.rs DirectCleanupTracker::mark_dirty")
}

// True when no cleanup failed so far. Read after the transfer returned.
func (d *DirectCleanupTracker) IsClean() bool {
	panic("unported: mj-controller/src/controller/move_session/transport.rs DirectCleanupTracker::is_clean")
}

// Transfer `source_path` on `source` to `destination_path` on `destination`
// and verify its SHA-256 at the destination.
//
// Chooses `SameHost` when both targets share a machine, otherwise falls back
// to `DaemonStream` (use [`transfer_archive_with_direct`] when direct SSH
// peer metadata and optional EC2 grant manager are available).
func TransferArchive(source *core.TargetsTargetLocator, sourcePath string, destination *core.TargetsTargetLocator, destinationPath string, sha256Arg string, executor core.CommandExecutor) (core.TransferRoute, error) {
	panic("unported: mj-controller/src/controller/move_session/transport.rs transfer_archive")
}

// Full route-ordered transfer supporting `SameHost` -> `DirectPush` ->
// `DirectPull` -> `DaemonStream`, with automatic cleanup of temporary keys,
// `known_hosts`, `authorized_keys` entries, and EC2 security-group grants on
// every exit path.
func TransferArchiveWithDirect(source *core.TargetsTargetLocator, sourcePath string, destination *core.TargetsTargetLocator, destinationPath string, sha256Arg string, executor core.CommandExecutor, direct *DirectPeerConfig, ec2Grants *Ec2GrantManager[Ec2GrantStore, Ec2SecurityGroupClient]) (core.TransferRoute, error) {
	panic("unported: mj-controller/src/controller/move_session/transport.rs transfer_archive_with_direct")
}

// Full route-ordered Move transfer carrying both archive and `.mj/keep/`
// (honoring `--skip`) across `SameHost` -> `DirectPush` -> `DirectPull` ->
// `DaemonStream`, returning both the chosen route and verified keep size.
func TransferMoveStreamWithDirect(source *core.TargetsTargetLocator, sourcePath string, destination *core.TargetsTargetLocator, destinationPath string, sha256Arg string, executor core.CommandExecutor, stream *WorkerStreamConfig, direct *DirectPeerConfig, ec2Grants *Ec2GrantManager[Ec2GrantStore, Ec2SecurityGroupClient]) (TransferReceipt, error) {
	panic("unported: mj-controller/src/controller/move_session/transport.rs transfer_move_stream_with_direct")
}

// Run one host-local pipeline piping source archive bytes directly into
// destination archive verification and atomic installation. Zero bytes leave
// the host.
func transferSameHost(source *core.TargetsTargetLocator, sourcePath string, destination *core.TargetsTargetLocator, destinationPath string, expectedSHA256 string, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/move_session/transport.rs transfer_same_host")
}

// Same-host framed `export-move-stream | receive-move-stream` pipeline so
// `.mj/keep/` (with `--skip`) travels identically on the `SameHost` route.
func transferSameHostStreamConfig(source *core.TargetsTargetLocator, sourcePath string, destination *core.TargetsTargetLocator, destinationPath string, expectedSHA256 string, executor core.CommandExecutor, cfg *WorkerStreamConfig) (uint64, error) {
	panic("unported: mj-controller/src/controller/move_session/transport.rs transfer_same_host_stream_config")
}

// Bounded-memory concurrent pipe between a source export command and a
// destination import command.
//
// When `expected_sha256` is `Some`, the piped bytes are raw archive bytes and
// hashed on the fly; when `None`, the piped bytes are a framed
// `export-move-stream` -> `receive-move-stream` stream whose receiver verifies
// the archive SHA-256 and extracts `.mj/keep/`.
type StreamPipe interface {
	Pipe(source *core.CommandSpec, destination *core.CommandSpec, expectedSHA256 *string) error
	// (Rust provides a default body.)
	PipeCaptureStdout(source *core.CommandSpec, destination *core.CommandSpec, expectedSHA256 *string) ([]byte, error)
}

// Real bounded-memory (64 KiB buffer) concurrent subprocess pipe.
//
// Spawns both source and destination processes, drains stderr/stdout
// concurrently to avoid >64 KiB pipe deadlocks, hashes bytes on the fly, and
// never buffers the full archive in memory or writes to daemon disk.
//
// Its SSH session leases run on the supervising `executor`'s shutdown-only
// view, so a daemon handoff interrupts a stalled lease while a person's
// cancellation, which the pipe itself does not observe, does not.
type ProcessStreamPipe struct {
	executor core.CommandExecutor
}

// Rust: `ProcessStreamPipe::new`.
func NewProcessStreamPipe(executor core.CommandExecutor) ProcessStreamPipe {
	panic("unported: mj-controller/src/controller/move_session/transport.rs ProcessStreamPipe::new")
}

func buildStdCommand(spec *core.CommandSpec) *exec.Cmd {
	panic("unported: mj-controller/src/controller/move_session/transport.rs build_std_command")
}

// Rust: `StreamPipe::pipe`.
func (p *ProcessStreamPipe) Pipe(source *core.CommandSpec, destination *core.CommandSpec, expectedSHA256 *string) error {
	panic("unported: mj-controller/src/controller/move_session/transport.rs ProcessStreamPipe::pipe")
}

// Rust: `StreamPipe::pipe_capture_stdout`.
func (p *ProcessStreamPipe) PipeCaptureStdout(source *core.CommandSpec, destination *core.CommandSpec, expectedSHA256 *string) ([]byte, error) {
	panic("unported: mj-controller/src/controller/move_session/transport.rs ProcessStreamPipe::pipe_capture_stdout")
}

// Nested in `pipe_capture_stdout` in Rust.
const implPipeCaptureStdoutBUFSIZE int = 64 * 1024

func drainToVec(reader io.Reader) ([]byte, error) {
	panic("unported: mj-controller/src/controller/move_session/transport.rs drain_to_vec")
}

// Stream source archive bytes through daemon memory in bounded 64 KiB chunks
// directly into destination stdin without writing any temporary archive file
// to daemon disk.
func transferDaemonStream(source *core.TargetsTargetLocator, sourcePath string, destination *core.TargetsTargetLocator, destinationPath string, expectedSHA256 string, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/move_session/transport.rs transfer_daemon_stream")
}

// [`transfer_daemon_stream`] parameterized by a [`StreamPipe`] for testing.
func TransferDaemonStreamWithPipe(source *core.TargetsTargetLocator, sourcePath string, destination *core.TargetsTargetLocator, destinationPath string, expectedSHA256 string, pipe StreamPipe) error {
	panic("unported: mj-controller/src/controller/move_session/transport.rs transfer_daemon_stream_with_pipe")
}

// Framed `DaemonStream` transfer piping `export-move-stream` (with `--keep-dir`
// and `--skip`) into `receive-move-stream` (with `--keep-dir` from `keep_dest`)
// through bounded daemon memory.
func TransferDaemonStreamWithWorker(source *core.TargetsTargetLocator, sourcePath string, destination *core.TargetsTargetLocator, destinationPath string, expectedSHA256 string, peer *DirectPeerConfig, pipe StreamPipe) error {
	panic("unported: mj-controller/src/controller/move_session/transport.rs transfer_daemon_stream_with_worker")
}

func transferDaemonStreamWithConfig(source *core.TargetsTargetLocator, sourcePath string, destination *core.TargetsTargetLocator, destinationPath string, expectedSHA256 string, cfg *WorkerStreamConfig, pipe StreamPipe) (uint64, error) {
	panic("unported: mj-controller/src/controller/move_session/transport.rs transfer_daemon_stream_with_config")
}

type ephemeralKeypair struct {
	privateKey []byte
	publicKey  string
}

func generateEphemeralEd25519Keypair() (ephemeralKeypair, error) {
	panic("unported: mj-controller/src/controller/move_session/transport.rs generate_ephemeral_ed25519_keypair")
}

// RAII guard that cleans up the temporary private key, `known_hosts`,
// `authorized_keys` entry, and EC2 security-group grant on every exit path.
type directTransferCleanup[E core.CommandExecutor, S Ec2GrantStore, C Ec2SecurityGroupClient] struct {
	executor               E
	initiatorHost          core.TargetsTargetLocator
	receiverHost           core.TargetsTargetLocator
	receiverWorkerBin      string
	receiverAuthorizedKeys string
	operationID            string
	stageFiles             []string
	authorizedKeyInstalled bool
	ec2Grants              *Ec2GrantManager[S, C]
	ec2Key                 *Ec2GrantKey
	tracker                DirectCleanupTracker
}

// Rust: `Drop::drop`.
func (d *directTransferCleanup[E, S, C]) Drop() {
	panic("unported: mj-controller/src/controller/move_session/transport.rs DirectTransferCleanup::drop")
}

func tryDirectPush(source *core.TargetsTargetLocator, sourcePath string, destination *core.TargetsTargetLocator, destinationPath string, expectedSHA256 string, executor core.CommandExecutor, peer *DirectPeerConfig, ec2Grants *Ec2GrantManager[Ec2GrantStore, Ec2SecurityGroupClient]) (uint64, bool, error) {
	panic("unported: mj-controller/src/controller/move_session/transport.rs try_direct_push")
}

func tryDirectPull(source *core.TargetsTargetLocator, sourcePath string, destination *core.TargetsTargetLocator, destinationPath string, expectedSHA256 string, executor core.CommandExecutor, peer *DirectPeerConfig, ec2Grants *Ec2GrantManager[Ec2GrantStore, Ec2SecurityGroupClient]) (uint64, bool, error) {
	panic("unported: mj-controller/src/controller/move_session/transport.rs try_direct_pull")
}

func stageMode0600File(executor core.CommandExecutor, host *core.TargetsTargetLocator, path string, bytesArg []byte) error {
	panic("unported: mj-controller/src/controller/move_session/transport.rs stage_mode_0600_file")
}

// Best-effort revocation of ephemeral Move SSH credentials recorded in
// `MoveOperation::granted_keys` after an interrupted or recovered Move.
//
// For each key whose recorded `host` matches one of `candidate_targets` (an
// SSH/EC2 host), runs both `worker authorized-keys remove --operation-id` and
// `rm -f -- <private_key_path> <known_hosts_path>` on that host via the
// daemon's control connection. A known remote grant without a locator stays
// pending. Local-only keys fall back to local file removal.
//
// Returns the subset of keys whose remote cleanup failed so callers can retain
// them for retry if a host was unreachable.
func cleanupInterruptedMoveCredentials(operationID string, grantedKeys []core.GrantedMoveKey, candidateTargets []*core.TargetsTargetLocator, executor core.CommandExecutor) []core.GrantedMoveKey {
	panic("unported: mj-controller/src/controller/move_session/transport.rs cleanup_interrupted_move_credentials")
}

func targetSSHHost(locator *core.TargetsTargetLocator) (string, bool) {
	panic("unported: mj-controller/src/controller/move_session/transport.rs target_ssh_host")
}

// Convert any target locator into a host-level locator for running host-local
// commands (outside containers).
func hostShellLocator(locator *core.TargetsTargetLocator) core.TargetsTargetLocator {
	panic("unported: mj-controller/src/controller/move_session/transport.rs host_shell_locator")
}

func hostSideReadCommand(locator *core.TargetsTargetLocator, path string) string {
	panic("unported: mj-controller/src/controller/move_session/transport.rs host_side_read_command")
}

func hostSideWriteVerifyCommand(locator *core.TargetsTargetLocator, destinationPath string, expectedSHA256 string) string {
	panic("unported: mj-controller/src/controller/move_session/transport.rs host_side_write_verify_command")
}

func shellQuote(value string) string {
	panic("unported: mj-controller/src/controller/move_session/transport.rs shell_quote")
}

// Format the direct-push / direct-pull `ssh` client invocation.
//
// Explicitly disables ControlMaster/ControlPath/ControlPersist so a host's
// `~/.ssh/config` multiplexed socket can never bypass `-i <temp-key>` and its
// forced `authorized_keys` command.
func FormatDirectSSHCommand(privPath string, knownHostsPath string, hostKeyAlias string, destination string) string {
	panic("unported: mj-controller/src/controller/move_session/transport.rs format_direct_ssh_command")
}

// Reject ASCII control characters (including NUL/CR/LF) for ordinary POSIX
// single-quoted shell arguments on `SameHost` / `DaemonStream` routes, while
// safely allowing apostrophes, double quotes, and backslashes.
func validateShellArg(label string, value string) error {
	panic("unported: mj-controller/src/controller/move_session/transport.rs validate_shell_arg")
}

// Format a POSIX-single-quoted `receive-move-stream` shell command for
// non-`authorized_keys` routes (`SameHost` and `DaemonStream`).
func FormatShellReceiveCommand(destination *core.TargetsTargetLocator, workerBin string, destinationPath string, expectedSHA256 string, keepDest *string) (string, error) {
	panic("unported: mj-controller/src/controller/move_session/transport.rs format_shell_receive_command")
}

// Format a POSIX-single-quoted `export-move-stream` shell command for
// non-`authorized_keys` routes (`SameHost` and `DaemonStream`).
func FormatShellExportCommand(source *core.TargetsTargetLocator, workerBin string, sourcePath string, keepDir *string, skip []string) (string, error) {
	panic("unported: mj-controller/src/controller/move_session/transport.rs format_shell_export_command")
}

// Reject characters that cannot be safely embedded inside an SSH
// `authorized_keys` double-quoted `command="..."` option.
func validateAuthorizedKeysCommandArg(label string, value string) error {
	panic("unported: mj-controller/src/controller/move_session/transport.rs validate_authorized_keys_command_arg")
}

func containerExecPrefix(locator *core.TargetsTargetLocator, forAuthorizedKeys bool) (string, string, bool) {
	panic("unported: mj-controller/src/controller/move_session/transport.rs container_exec_prefix")
}

// Format the POSIX-quoted forced `receive-move-stream` command for
// `authorized_keys` `command="..."` (wrapping in `<engine> exec -i <container>`
// when `destination` is container-backed, and threading `--keep-dir` when set).
func FormatForcedReceiveCommand(destination *core.TargetsTargetLocator, workerBin string, destinationPath string, expectedSHA256 string, keepDest *string) (string, error) {
	panic("unported: mj-controller/src/controller/move_session/transport.rs format_forced_receive_command")
}

// Format the POSIX-quoted forced `export-move-stream` command for
// `authorized_keys` `command="..."` on reverse-pull transfers (and source push
// export), wrapping in `<engine> exec -i <container>` when `source` is
// container-backed and threading `--keep-dir` and repeated `--skip` flags.
func FormatForcedExportCommand(source *core.TargetsTargetLocator, workerBin string, sourcePath string, keepDir *string, skip []string) (string, error) {
	panic("unported: mj-controller/src/controller/move_session/transport.rs format_forced_export_command")
}
