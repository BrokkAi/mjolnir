// Port of mj-controller/src/controller/recovery_scan.rs.

// Orphan-worker discovery, adoption, and destruction.

package controller

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

type AdoptionControl struct {
	Cancelled     context.Context
	Progress      *sessionruntime.WatchSender[*[]string]
	Installed     *sessionruntime.OneshotSender[AdoptionPublication]
	LifecycleGate *core.RecoveryGate
}

type AdoptionPublication struct {
	Admission    AdoptionInstall
	Acknowledged *sessionruntime.OneshotSender[struct{}]
}

type AdoptionOutcome struct {
	Result sessionruntime.Result[struct{}]
	// Bounded failure or connected-state publication owns the final reply.
	// Earlier installation transfers its holders with AdoptionPublication.
	Admission *AdoptionInstall
}

type AdoptionInstall struct {
	session *core.ForegroundAdmission
	handoff *core.UpgradeWork
}

// Find managed resources which are not represented by the controller's
// current state. Labels/tags establish Hel ownership; the worker marker
// supplies profile and bundle metadata when it is available.
//
// Unless `all_instances` is set, only workers stamped with this
// instance's identity are listed: a QA instance sharing a host with a
// production instance must never see the production workers as its own.
func (c *Controller) ScanOrphanWorkers(executor core.CommandExecutor, allInstances bool) core.RecoveryScan {
	panic("unported: mj-controller/src/controller/recovery_scan.rs Controller::scan_orphan_workers")
}

// Whether the controller's own state still stands for this resource, so
// recovery must leave it alone.
//
// A session stands for a resource only while some session record holds
// the locator that names it; every record is checked, because a sub-agent
// child borrows its parent's container and keeps the owner alive. Sharing
// the session id is not enough: a failed provision and a failed move both
// clear the locator and leave the session in `error`, and such a record
// has no way of its own to reach the resource it left running.
//
// While the controller is provisioning or tearing a session down it is
// writing that locator, so a record in one of those states is taken as
// representing its resource whatever the locator says at this instant.
func (c *Controller) stateRepresents(candidate *core.RecoveryCandidate) bool {
	panic("unported: mj-controller/src/controller/recovery_scan.rs Controller::state_represents")
}

func (c *Controller) AdoptOrphanWorkerControlled(ctx context.Context, request *client.RecoveryAdoptionRequest, executor core.CommandExecutor, control AdoptionControl) AdoptionOutcome {
	panic("unported: mj-controller/src/controller/recovery_scan.rs Controller::adopt_orphan_worker_controlled")
}

func (c *Controller) adoptOrphanWorkerInner(ctx context.Context, request *client.RecoveryAdoptionRequest, executor core.CommandExecutor, control *AdoptionControl, installAdmission *AdoptionInstall, failureOwner *core.SessionRecord) error {
	panic("unported: mj-controller/src/controller/recovery_scan.rs Controller::adopt_orphan_worker_inner")
}

func (c *Controller) finishAdoptionAttachment(ctx context.Context, prepared struct {
	V0 *core.CommandSpec
	V1 *sessionruntime.RelayClient
}, expected core.SessionRecord, guard AdoptionInstall, executor core.CommandExecutor, control *AdoptionControl, publicationAdmission *AdoptionInstall) error {
	panic("unported: mj-controller/src/controller/recovery_scan.rs Controller::finish_adoption_attachment")
}

func (c *Controller) revalidateAdoptionResource(expected *core.SessionRecord) error {
	panic("unported: mj-controller/src/controller/recovery_scan.rs Controller::revalidate_adoption_resource")
}

func (c *Controller) recordAdoptionFailure(expected *core.SessionRecord, errorArg error) error {
	panic("unported: mj-controller/src/controller/recovery_scan.rs Controller::record_adoption_failure")
}

func (c *Controller) DestroyOrphanWorker(sessionID string, targetID string, confirmation string, allInstances bool, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/recovery_scan.rs Controller::destroy_orphan_worker")
}

func unsupportedOrphanAdoption(sessionID string, target string, allInstances bool) error {
	panic("unported: mj-controller/src/controller/recovery_scan.rs unsupported_orphan_adoption")
}

// Choose advice from the current durable owner, including provisional retries.
func AdoptionDestroyCommand(sessionID string, target string, allInstances bool) (string, error) {
	panic("unported: mj-controller/src/controller/recovery_scan.rs adoption_destroy_command")
}

func recoveryCLIPrefix() string {
	panic("unported: mj-controller/src/controller/recovery_scan.rs recovery_cli_prefix")
}

func RecoveryDestroyCommand(sessionID string, target string, allInstances bool) string {
	panic("unported: mj-controller/src/controller/recovery_scan.rs recovery_destroy_command")
}

// States in which the controller is itself writing the session's locator.
// The record cannot be read as settled evidence about its resource then.
func locatorInFlight(state core.SessionState) bool {
	panic("unported: mj-controller/src/controller/recovery_scan.rs locator_in_flight")
}

// Whether two locators name the same managed resource. Only the identity
// fields count: borrowing, workspace storage, and a discovered address say
// how a session reaches the resource, not which resource it is.
func sameResource(left core.TargetLocator, right core.TargetLocator) bool {
	panic("unported: mj-controller/src/controller/recovery_scan.rs same_resource")
}

// Drop candidates another or an unknown instance created, counting them so
// the user learns that `--all-instances` would show more.
func restrictToInstance(scan *core.RecoveryScan) {
	panic("unported: mj-controller/src/controller/recovery_scan.rs restrict_to_instance")
}

// Refuse to act on a worker that another instance created, or whose
// instance is unknown, unless the caller widened the scope explicitly.
func requireInstanceAccess(candidate *core.RecoveryCandidate, scanInstance string, allInstances bool) error {
	panic("unported: mj-controller/src/controller/recovery_scan.rs require_instance_access")
}

func ensureAdoptableWorker(state *core.RelayOperationalState) error {
	panic("unported: mj-controller/src/controller/recovery_scan.rs ensure_adoptable_worker")
}

// The workspace a running container actually holds. A container created
// before per-session workspaces has only the shared `/workspace`, so an
// adoption that cannot see `/workspace/<session id>` keeps the legacy path
// rather than pointing the recovered harness at a directory that is not there.
func adoptedContainerWorkspace(backend *core.TargetsTargetLocator, sessionID string, executor core.CommandExecutor) (string, bool) {
	panic("unported: mj-controller/src/controller/recovery_scan.rs adopted_container_workspace")
}

// The session record adoption commits before it tries the relay handshake.
func adoptedSessionRecord(sessionID string, targetID string, profileID string, harnessKind core.HarnessKind, bundleID string, workspaceID string, locator core.TargetLocator) core.SessionRecord {
	panic("unported: mj-controller/src/controller/recovery_scan.rs adopted_session_record")
}

// Whether a tracked session is one an adoption committed and never finished:
// it names this target, carries the locator the scan found, and no harness
// session has ever been observed on it. Such a record is the retry, so
// adoption completes it instead of refusing it as already tracked.
func adoptionUnfinished(record *core.SessionRecord, targetID string) (bool, error) {
	panic("unported: mj-controller/src/controller/recovery_scan.rs adoption_unfinished")
}

func scanTargetWorkers(targetID string, template core.TargetTemplate, executor core.CommandExecutor) ([]core.RecoveryCandidate, error) {
	panic("unported: mj-controller/src/controller/recovery_scan.rs scan_target_workers")
}

func scanContainerEngine(targetID string, template core.TargetTemplate, engine string, args []string, executor core.CommandExecutor) ([]core.RecoveryCandidate, error) {
	panic("unported: mj-controller/src/controller/recovery_scan.rs scan_container_engine")
}

// Where a Podman session's workspace really lives, derived the same way
// provisioning derives it: the backend container template plus the session id.
func recoveryWorkspaceStorage(template core.TargetTemplate, sessionID string) (core.PodmanWorkspaceLocator, error) {
	panic("unported: mj-controller/src/controller/recovery_scan.rs recovery_workspace_storage")
}

func candidatesFromContainerJSON(targetID string, template core.TargetTemplate, stdout []byte) ([]core.RecoveryCandidate, error) {
	panic("unported: mj-controller/src/controller/recovery_scan.rs candidates_from_container_json")
}

func candidatesFromAwsJSON(targetID string, addressSource core.AwsAddressSource, stdout []byte) ([]core.RecoveryCandidate, error) {
	panic("unported: mj-controller/src/controller/recovery_scan.rs candidates_from_aws_json")
}

func executeScan(executor core.CommandExecutor, command core.CommandSpec, operation string) (core.CommandOutput, error) {
	panic("unported: mj-controller/src/controller/recovery_scan.rs execute_scan")
}

func sshSpec(ssh *core.SshConnection, remote []string) core.CommandSpec {
	panic("unported: mj-controller/src/controller/recovery_scan.rs ssh_spec")
}

func readRecoveryOwnership(template core.TargetTemplate, candidate *core.RecoveryCandidate, executor core.CommandExecutor) (core.WorkerOwnership, bool) {
	panic("unported: mj-controller/src/controller/recovery_scan.rs read_recovery_ownership")
}

// The backend locator recovery uses to destroy an orphan worker.
//
// This stays separate from `backend_locator` (and from the shared
// `TryFrom<StoredTarget>` conversion) because destroying an orphan has to
// succeed in two cases the shared conversion rejects or cannot answer:
//
//   - The AWS arm substitutes `unavailable.invalid` for a missing address on
//     purpose. AWS cleanup terminates the instance through the `aws` CLI
//     (`targets/cleanup.rs`), so an instance with no address must still be
//     destroyable, whereas the shared conversion errors on the missing address.
//   - `worker_id: None` for `SshBare` is correct here. The scan takes the
//     session id from the worker directory name and `targets::worker_root`
//     falls back to the session id, so the root resolves. A borrowed target's
//     shared parent workspace is not discoverable from a scan, and recomputing
//     the child's own (nonexistent) path is the safe direction for destroy.
func recoveryBackendLocator(template core.TargetTemplate, locator core.TargetLocator, sessionID string) (core.TargetsTargetLocator, error) {
	panic("unported: mj-controller/src/controller/recovery_scan.rs recovery_backend_locator")
}
