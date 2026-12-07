// Port of mj-controller/src/controller/environment.rs.

// Physical teardown belongs to an environment, never to a session's UI row.

package controller

import (
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// Issued after retirement closes admission and every managed Stop completes.
// Ancestor-first child admissions prevent accepted mutations from
// racing Stop or physical removal. Fields are private: callers cannot invent proof.
type reclamation struct {
	environment store.EnvironmentRecord
	workers     []struct {
		V0 store.EnvironmentWorker
		V1 core.TargetsTargetLocator
	}
	permits          []store.WorkerPermit
	removedPlacement bool
}

// Exact worker whose managed Stop completed under retained launch permits.
type stoppedWorker struct {
	permit *store.WorkerPermit
	target *core.TargetsTargetLocator
	root   string
}

// Rust: `StoppedWorkerProof::session_id`.
func (s *stoppedWorker) SessionID() string {
	panic("unported: mj-controller/src/controller/environment.rs StoppedWorker::session_id")
}

// Rust: `StoppedWorkerProof::target`.
func (s *stoppedWorker) Target() *core.TargetsTargetLocator {
	panic("unported: mj-controller/src/controller/environment.rs StoppedWorker::target")
}

// Rust: `StoppedWorkerProof::root`.
func (s *stoppedWorker) Root() string {
	panic("unported: mj-controller/src/controller/environment.rs StoppedWorker::root")
}

// Rust: `StoppedWorker::new`.
func newStoppedWorker(permit *store.WorkerPermit, target *core.TargetsTargetLocator, root string) stoppedWorker {
	panic("unported: mj-controller/src/controller/environment.rs StoppedWorker::new")
}

func (r *reclamation) stoppedWorker(worker *store.EnvironmentWorker, target *core.TargetsTargetLocator) (stoppedWorker, error) {
	panic("unported: mj-controller/src/controller/environment.rs Reclamation::stopped_worker")
}

func backend(worker *store.EnvironmentWorker, config *core.Config) (core.TargetsTargetLocator, error) {
	panic("unported: mj-controller/src/controller/environment.rs backend")
}

func workerSharesPlacement(placement *store.EnvironmentPlacement, worker *store.EnvironmentWorker) bool {
	panic("unported: mj-controller/src/controller/environment.rs worker_shares_placement")
}

// Workers whose stops would be skipped if this environment's placement is lost.
func LossAffectedWorkers(sessionID string) ([]string, error) {
	panic("unported: mj-controller/src/controller/environment.rs loss_affected_workers")
}

// Rust: `Reclamation::acquire`.
func reclamationAcquire(admission *core.SessionAdmission, environment store.EnvironmentRecord, config *core.Config, executor core.CommandExecutor) (reclamation, error) {
	panic("unported: mj-controller/src/controller/environment.rs Reclamation::acquire")
}

// Rust: `Reclamation::acquire_with_loss`.
func reclamationAcquireWithLoss(admission *core.SessionAdmission, environment store.EnvironmentRecord, config *core.Config, executor core.CommandExecutor, loss *ConfirmedTargetLoss) (reclamation, error) {
	panic("unported: mj-controller/src/controller/environment.rs Reclamation::acquire_with_loss")
}

// Remove private child roots before their enclosing target disappears.
func (r *reclamation) removeTargets(executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/environment.rs Reclamation::remove_targets")
}

func (r *reclamation) recordPreparedInstance(instanceID string) error {
	panic("unported: mj-controller/src/controller/environment.rs Reclamation::record_prepared_instance")
}

func (r *reclamation) Finish() error {
	panic("unported: mj-controller/src/controller/environment.rs Reclamation::finish")
}

func executeOwnedTargetCleanup(authority *reclamation, target *core.TargetsTargetLocator, worker *store.EnvironmentWorker, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/environment.rs execute_owned_target_cleanup")
}

// Stop each borrowed worker and remove its private roots. Keep the lease
// inventory until the entire environment is reclaimed, including after Destroy.
func stopBorrower(sessionID string, config *core.Config, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/environment.rs stop_borrower")
}

func stopWorkersInEnvironments(sessionID string, config *core.Config, executor core.CommandExecutor, environments []*store.EnvironmentRecord) error {
	panic("unported: mj-controller/src/controller/environment.rs stop_workers_in_environments")
}

func retireSessionEnvironmentWithClonePrerequisite(session *core.SessionRecord, config *core.Config, executor core.CommandExecutor, branch BranchDisposition, clonePrerequisite cloneRetirementPrerequisite) error {
	panic("unported: mj-controller/src/controller/environment.rs retire_session_environment_with_clone_prerequisite")
}

func retireOwnedEnvironment(environment store.EnvironmentRecord, config *core.Config, executor core.CommandExecutor, branch BranchDisposition, checkout CheckoutDisposition) (string, bool, error) {
	panic("unported: mj-controller/src/controller/environment.rs retire_owned_environment")
}

func retireOwnedEnvironmentWithClonePrerequisite(environment store.EnvironmentRecord, config *core.Config, executor core.CommandExecutor, branch BranchDisposition, checkout CheckoutDisposition, clonePrerequisite cloneRetirementPrerequisite) (string, bool, error) {
	panic("unported: mj-controller/src/controller/environment.rs retire_owned_environment_with_clone_prerequisite")
}

func retireOwnedEnvironmentWithLoss(environment store.EnvironmentRecord, config *core.Config, executor core.CommandExecutor, branch BranchDisposition, checkout CheckoutDisposition, clonePrerequisite cloneRetirementPrerequisite, loss *ConfirmedTargetLoss) (string, bool, error) {
	panic("unported: mj-controller/src/controller/environment.rs retire_owned_environment_with_loss")
}

// Suspend can move large Podman storage cleanup to its existing supervised
// task. Admission is closed and managed Stops complete before it returns.
func quiesceSessionEnvironment(session *core.SessionRecord, config *core.Config, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/environment.rs quiesce_session_environment")
}

// A deletion capability is scoped to one exact checkout and to the lifetime
// of the retirement holding all worker launch permits, or to a just-created checkout
// which has never been handed to a worker.
type checkoutRemoval struct {
	checkout   *core.ManagedWorktree
	retirement *reclamation
}

func (c *checkoutRemoval) Covers(checkout *core.ManagedWorktree) error {
	panic("unported: mj-controller/src/controller/environment.rs CheckoutRemoval::covers")
}

func (r *reclamation) checkoutRemoval() (checkoutRemoval, error) {
	panic("unported: mj-controller/src/controller/environment.rs Reclamation::checkout_removal")
}

// Replace execution while retaining the owned workspace and its identity.
// Failed removal leaves admission closed; successful removal retires the old
// leases before reopening, under the same owner permit used by reclamation.
func removeRuntimePreservingWorkspace(session *core.SessionRecord, config *core.Config, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/environment.rs remove_runtime_preserving_workspace")
}

// Destroy relinquishes every environment the logical owner left behind,
// including an interrupted Move. Failure of one never hides the others.
func destroySessionEnvironments(session *core.SessionRecord, config *core.Config, executor core.CommandExecutor, branch BranchDisposition) error {
	panic("unported: mj-controller/src/controller/environment.rs destroy_session_environments")
}

// Automatic permanent deletion must settle every old placement too; a failed
// stop retains the logical record and all outstanding physical ownership.
func retireInactiveEnvironments(session *core.SessionRecord, config *core.Config, executor core.CommandExecutor, branch BranchDisposition, checkout CheckoutDisposition, loss *ConfirmedTargetLoss) (string, bool, error) {
	panic("unported: mj-controller/src/controller/environment.rs retire_inactive_environments")
}

// Whether a recorded placement is on a remote machine.
func RecordedPlacementIsRemote(locator core.TargetLocator) bool {
	panic("unported: mj-controller/src/controller/environment.rs recorded_placement_is_remote")
}

// Configuration evidence that a recorded remote placement was removed.
// A legacy placement without a machine identity cannot prove removal.
func PlacementNoLongerConfigured(locator core.TargetLocator, targetTemplateID string, machineID *core.MachineID, config *core.Config) bool {
	panic("unported: mj-controller/src/controller/environment.rs placement_no_longer_configured")
}

func TargetAvailability(controller *Controller, sessionID string, executor core.CommandExecutor) (targets.TargetAvailability, error) {
	panic("unported: mj-controller/src/controller/environment.rs target_availability")
}

func targetAvailabilityWithStart(controller *Controller, sessionID string, executor core.CommandExecutor, start bool) (targets.TargetAvailability, error) {
	panic("unported: mj-controller/src/controller/environment.rs target_availability_with_start")
}

func targetAvailabilityForRecord(controller *Controller, record *core.SessionRecord, executor core.CommandExecutor, start bool) (targets.TargetAvailability, error) {
	panic("unported: mj-controller/src/controller/environment.rs target_availability_for_record")
}

func locatorIsRemote(locator *core.TargetsTargetLocator) bool {
	panic("unported: mj-controller/src/controller/environment.rs locator_is_remote")
}

// Directory evidence shared by advisory preflight and the lifecycle decision.
func directoryAvailable(backend *core.TargetsTargetLocator, directory string, executor core.CommandExecutor) (bool, error) {
	panic("unported: mj-controller/src/controller/environment.rs directory_available")
}

func retainedContainerCheckoutAvailable(controller *Controller, sessionID string, backend *core.TargetsTargetLocator, executor core.CommandExecutor) (bool, error) {
	panic("unported: mj-controller/src/controller/environment.rs retained_container_checkout_available")
}

func resumeCheckoutAvailable(controller *Controller, sessionID string, executor core.CommandExecutor) (bool, error) {
	panic("unported: mj-controller/src/controller/environment.rs resume_checkout_available")
}

func resumeCheckoutDirectories(controller *Controller, sessionID string, backend *core.TargetsTargetLocator) ([]string, error) {
	panic("unported: mj-controller/src/controller/environment.rs resume_checkout_directories")
}

func resumeCheckoutsPresent(controller *Controller, sessionID string, backend *core.TargetsTargetLocator, executor core.CommandExecutor) (bool, error) {
	panic("unported: mj-controller/src/controller/environment.rs resume_checkouts_present")
}

func resumeCheckoutDirectory(controller *Controller, sessionID string, backend *core.TargetsTargetLocator) (string, error) {
	panic("unported: mj-controller/src/controller/environment.rs resume_checkout_directory")
}

// Evidence for Resume, obtained while its worker lifecycle permit is held.
type resumeEnvironment interface{ isResumeEnvironment() }

type resumeEnvironmentLiveWorker struct{}

type resumeEnvironmentWorkerMissing struct{}

type resumeEnvironmentParentDataMissing struct{}

type resumeEnvironmentRetainedContainerMissing struct{}

type resumeEnvironmentCheckoutMissing struct{}

type resumeEnvironmentAbsent struct{}

type resumeEnvironmentUnknown struct {
	value error
}

func (resumeEnvironmentLiveWorker) isResumeEnvironment()               {}
func (resumeEnvironmentWorkerMissing) isResumeEnvironment()            {}
func (resumeEnvironmentParentDataMissing) isResumeEnvironment()        {}
func (resumeEnvironmentRetainedContainerMissing) isResumeEnvironment() {}
func (resumeEnvironmentCheckoutMissing) isResumeEnvironment()          {}
func (resumeEnvironmentAbsent) isResumeEnvironment()                   {}
func (resumeEnvironmentUnknown) isResumeEnvironment()                  {}

// Evidence about one recorded placement, bound to its configured EC2 identity.
type ConfirmedTargetLoss struct {
	target           core.TargetLocator
	machineID        *core.MachineID
	targetTemplateID string
	ec2              *core.Ec2InstanceRef
	machine          core.Machine
	template         core.TargetTemplate
}

// The stopped raw checkout outlives its worker placement. Its reclaimed
// environment is the durable owner of the host identity after target is cleared.
func lossPlacement(session *core.SessionRecord) (core.TargetLocator, *core.MachineID, bool, error) {
	panic("unported: mj-controller/src/controller/environment.rs loss_placement")
}

func (c *ConfirmedTargetLoss) StillMatches(session *core.SessionRecord, config *core.Config) bool {
	panic("unported: mj-controller/src/controller/environment.rs ConfirmedTargetLoss::still_matches")
}

// Serialize loss while holding the same configuration lock used by host edits.
func CommitConfirmedTargetLoss(session *core.SessionRecord, loss *ConfirmedTargetLoss) (core.SessionState, error) {
	panic("unported: mj-controller/src/controller/environment.rs commit_confirmed_target_loss")
}

// Build removal evidence while the caller holds configuration and lifecycle admission.
func RemovedPlacementLoss(session *core.SessionRecord, config *core.Config) (ConfirmedTargetLoss, bool) {
	panic("unported: mj-controller/src/controller/environment.rs removed_placement_loss")
}

type TargetLossClassification interface{ isTargetLossClassification() }

type TargetLossClassificationReachable struct{}

type TargetLossClassificationMissing struct{}

type TargetLossClassificationLost struct {
	Value *ConfirmedTargetLoss
}

func (TargetLossClassificationReachable) isTargetLossClassification() {}
func (TargetLossClassificationMissing) isTargetLossClassification()   {}
func (TargetLossClassificationLost) isTargetLossClassification()      {}

// Classify loss only for an explicit user operation; network failure alone is unknown.
func ClassifyTargetLoss(controller *Controller, sessionID string, executor core.CommandExecutor) (TargetLossClassification, error) {
	panic("unported: mj-controller/src/controller/environment.rs classify_target_loss")
}

func ec2InstanceGone(instance *core.Ec2InstanceRef, executor core.CommandExecutor) (bool, error) {
	panic("unported: mj-controller/src/controller/environment.rs ec2_instance_gone")
}

func classifyResumeEnvironment(controller *Controller, sessionID string, executor core.CommandExecutor) resumeEnvironment {
	panic("unported: mj-controller/src/controller/environment.rs classify_resume_environment")
}

func classifyResumeEnvironmentWithEC2Lookup(controller *Controller, sessionID string, executor core.CommandExecutor, lookup func(*core.TargetsTargetLocator) (core.Ec2InstanceRef, bool)) resumeEnvironment {
	panic("unported: mj-controller/src/controller/environment.rs classify_resume_environment_with_ec2_lookup")
}
