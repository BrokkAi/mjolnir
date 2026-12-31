// Port of mj-controller/src/controller/resume.rs.

// Resuming a stopped session onto a profile and target.

package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

type resumeRepositoryBundles struct {
	checkpointSHA256 string
	repositories     []checkpoint.CheckpointRepositoryBundle
}

//sumtype:decl
type restoreSourceId interface{ isRestoreSourceId() }

type restoreSourceIdLegacyArchive struct {
	sha256    string
	createdAt string
}

type restoreSourceIdMirror struct {
	buildDir       string
	manifestSHA256 string
}

func (restoreSourceIdLegacyArchive) isRestoreSourceId() {}
func (restoreSourceIdMirror) isRestoreSourceId()        {}

type selectedMirror struct {
	Generation     int64
	BuildDir       string
	ManifestSHA256 string
	PublishedAt    string
	IsSealed       bool
	// Capture is the harness and profile that wrote the mirror's native
	// history; nil when an older daemon published it (see capturedBy).
	Capture *store.MirrorCapture
}

//sumtype:decl
type restoreSource interface{ isRestoreSource() }

type restoreSourceLegacyArchive struct {
	value core.CheckpointMetadata
}

type restoreSourceMirror struct {
	value selectedMirror
}

type restoreSourceNone struct{}

func (restoreSourceLegacyArchive) isRestoreSource() {}
func (restoreSourceMirror) isRestoreSource()        {}
func (restoreSourceNone) isRestoreSource()          {}

// Rust: `RestoreSource::id`.
func resumeRestoreSourceId(self restoreSource) restoreSourceId {
	return restoreSourceIdOf(self)
}

// Rust: `RestoreSourceId::receipt_key`.
func restoreSourceIdReceiptKey(self restoreSourceId) string {
	return restoreSourceIdKey(self)
}

func mirrorRestoreNotice(generation *selectedMirror) (l10n.Message, bool) {
	return mirrorRestoreNoticeOf(generation)
}

func mirrorMissingRepositoriesNotice(missing []string) (l10n.Message, bool) {
	return mirrorMissingRepositoriesNoticeOf(missing)
}

// Resolve inherited container-only settings once for both Move and Resume.
func destinationSettings(target core.TargetTemplate, inheritedSize core.SessionResourceAllocation, inheritedMounts []core.AdditionalMount, requestedSize core.SessionResourceAllocation, requestedMounts *[]core.AdditionalMount) (core.SessionResourceAllocation, []core.AdditionalMount, droppedSettings) {
	return destinationSettingsOf(target, inheritedSize, inheritedMounts, requestedSize, requestedMounts)
}

// A recovery copy that failed to verify, with its cause kept so a caller can
// tell a recorded fact (errHistoryOnlyMirrorHasNoGit) from a failed read.
type restoreFailure struct {
	copy string
	err  error
}

type restoreFailures []restoreFailure

// Portable selection can reject the mirror before Resume reaches the raw
// conversion planner. Keep its refusal when there is no usable alternative.
func (failures restoreFailures) historyOnlyOriginFailure() error {
	for _, failure := range failures {
		if errors.Is(failure.err, errHistoryOnlyOrigin) {
			return failure.err
		}
	}
	return nil
}

// text is every failure as "<copy>: <cause chain>", joined by "; ".
func (failures restoreFailures) text() string {
	parts := make([]string, len(failures))
	for i, f := range failures {
		parts[i] = f.copy + ": " + alternateErrorText(f.err)
	}
	return strings.Join(parts, "; ")
}

func (failures restoreFailures) refusal() core.Refusal {
	// An archive that failed verification may still work on retry.
	if len(failures) == 1 && failures.historyOnlyOriginFailure() != nil {
		return lostHistoryOnlyCheckoutRefusal()
	}
	// Keep paths and underlying errors out of the public error chain.
	slog.Error("no recovery copy verified", "failures", failures.text())
	return core.RefusalPreconditionf("No recovery copy could be verified. Check the daemon log for details, then try again.")
}

// A verified recovery copy, its repository coverage, and rejected candidates.
type restoreSelection struct {
	scope               restoreScope
	HistoryOnlyFallback bool
	Source              restoreSource
	MissingRepositories []string
	Failures            restoreFailures
	Archive             *verifiedResumeArchive
	Mirror              *checkpoint.VerifiedPublishedMirror
	MirrorFields        *core.SyncWorkerFields
	mirrorGit           []mirrorGitRepository
}

type restoreScope int

const (
	restoreScopeFullRestore restoreScope = iota
	restoreScopeNativeHistory
	restoreScopeGitOnly
	restoreScopeExport
	restoreScopePublication
)

func (scope restoreScope) gitOnly() bool {
	return scope == restoreScopeGitOnly || scope == restoreScopeExport
}

func (scope restoreScope) validatesGit() bool {
	return scope == restoreScopeFullRestore || scope.gitOnly()
}

func selectRestoreSource(session *core.SessionRecord, config *core.Config, scope restoreScope, exactGeneration *int64) (restoreSelection, error) {
	return selectRestoreSourceContext(context.Background(), session, config, scope, exactGeneration)
}

// The exact recovery copy Resume would select for a gone source.
type MoveRecoverySource struct {
	Notice core.MoveRecoveryNotice
}

func ResumeMoveRecoverySource(controller *Controller, sessionID string) (MoveRecoverySource, error) {
	return moveRecoverySourceOf(controller, sessionID)
}

func validateMirrorRestoreLocation(session *core.SessionRecord, config *core.Config, targetID string, selected *restoreSelection, executor core.CommandExecutor) error {
	return validateMirrorLocation(session, config, session.RecordCheckout(), mirrorTarget(config, targetID), selected.Mirror.Manifest(), selected.mirrorGit, executor)
}

//sumtype:decl
type snapshotOrigin interface{ isSnapshotOrigin() }

type snapshotOriginConfigured struct {
	value string
	// objectFormat is the snapshot's, which decides whether the restore
	// seeds its clone from the project's checkout (snapshotCloneSeedsFromSource).
	objectFormat string
}

type snapshotOriginRetained struct {
	checkout  string
	owner     *mirrorCheckoutOwner
	ownerName string
}

func (snapshotOriginConfigured) isSnapshotOrigin() {}
func (snapshotOriginRetained) isSnapshotOrigin()   {}

func validateSnapshotOrigin(origin snapshotOrigin, prerequisites []string, worktree *core.ManagedWorktree, destination core.ManagedWorktreeTarget, executor core.CommandExecutor) error {
	return validateSnapshotOriginOf(origin, prerequisites, worktree, destination, executor)
}

// A small timing scope for the expensive resume phases. Target commands
// already trace their own durations; this covers controller-side work and
// lets an operator see where a slow resume spent its wall-clock budget.
type resumePhaseTimer struct {
	sessionID string
	phase     string
	started   time.Time
}

// Rust: `ResumePhaseTimer::new`.
func newResumePhaseTimer(sessionID string, phase string) resumePhaseTimer {
	return resumePhaseTimer{sessionID: sessionID, phase: phase, started: time.Now()}
}

// Rust: `Drop::drop`.
func (r *resumePhaseTimer) Drop() {
	r.logCompleted()
}

// resumeClassifiesEnvironment reports whether Resume looks at the retained
// environment of a session in this state at all.
func resumeClassifiesEnvironment(session *core.SessionRecord) bool {
	return (session.State == core.SessionStateError || session.State == core.SessionStateRunning) && session.Target != nil
}

// resumeRetainedEnvironment is Resume's classification of the retained
// environment under its lifecycle permit, which may start a stopped target.
// It is nil when none applies.
func (c *Controller) resumeRetainedEnvironment(ctx context.Context, session *core.SessionRecord, targetID string, loss *ConfirmedTargetLoss, executor core.CommandExecutor) resumeEnvironment {
	if !resumeClassifiesEnvironment(session) {
		return nil
	}
	if loss != nil {
		return resumeEnvironmentAbsent{}
	}
	if c.resumeLeavesHostToDaemon(session, targetID) {
		return nil
	}
	return classifyResumeEnvironment(ctx, c, session.ID, executor)
}

// resumeRepairRefusal applies to repairs in place, which keep their placement.
func resumeRepairRefusal(session *core.SessionRecord, profileID, targetID string) error {
	if profileID == session.LastProfile && targetID == session.TargetTemplateID {
		return nil
	}
	return core.RefusalPreconditionf("Resume repairs the existing environment. Resume with profile %s on target %s, then use Move to change them.", session.LastProfile, session.TargetTemplateID).Final()
}

// retainedEnvironmentUnknownError is Resume's refusal when it could not
// establish the environment a session kept; nothing was changed.
func retainedEnvironmentUnknownError(sessionID string, cause error) error {
	return fmt.Errorf(
		"Could not establish the existing environment for session %s: %s. Everything was kept. Retry Resume when the target is reachable.",
		sessionID,
		alternateErrorText(cause),
	)
}

// reopenKeptTarget takes back, for Resume, the target a stopped session
// kept because no verified recovery copy covers its checkout
// (StoppedCheckoutKept). It reads and decides first and writes once. It
// refuses a different profile or target, a placement the configuration no
// longer names, a template that now points elsewhere than the retained
// placement, a stopped record that changed, and a container that is gone or
// still stopping; none of these touches the host or the store. One store
// transaction (store.ReopenKeptEnvironment) then records the session in
// Error with its target, the state of a failed session that keeps its
// environment, and returns that environment to active, unless grant refuses
// at the last moment (a cancel won). It starts nothing: the in-place repair
// of that state starts the container and the worker, and removes the
// records of the stop that kept the target. A failure there is a failed
// session that keeps its environment, which Resume repairs again.
func (c *Controller) reopenKeptTarget(previous *core.SessionRecord, profileID, targetID string, executor core.CommandExecutor, durable *durableRepair, grant func() bool) error {
	if err := resumeRepairRefusal(previous, profileID, targetID); err != nil {
		return err
	}
	if core.PlacementNoLongerConfigured(previous.Target, previous.MachineID, previous.TargetRuntime, &c.Config) {
		return core.RefusalPreconditionf("The target's connection settings changed since the session was suspended; restore them to resume, or destroy the session")
	}
	backend, err := targets.BackendLocator(previous.Target, previous, &c.Config)
	if err != nil {
		return err
	}
	if !templateNamesRetainedPlacement(c.Config.Targets[targetID], previous.Target, &backend) {
		return core.RefusalPreconditionf("The target's connection settings changed since the session was suspended; restore them to resume, or destroy the session")
	}
	container, err := targets.ParkedContainerOf(&backend, previous.ID)
	if err != nil {
		return err
	}
	// The permit excludes every other lifecycle; the stored record is the
	// owner of whether the target is still the stopped one this decision read.
	stored, err := store.ReadDurableSessionRecord(previous.ID)
	if err != nil {
		return err
	}
	if stored == nil || stored.State != core.SessionStateStopped || !reflect.DeepEqual(stored.Target, previous.Target) {
		return errors.New("the stopped session changed before Resume reopened its target")
	}
	if container != nil {
		state, err := container.State(executor)
		if err != nil {
			return retainedEnvironmentUnknownError(previous.ID, err)
		}
		switch state {
		case targets.ContainerStateMissing, targets.ContainerStateRemovalInterrupted:
			return core.RefusalPreconditionf("The container of session %s's stopped target %s is gone, so Resume cannot restart it in place. Any work its workspace storage kept stays on the target until you destroy the session.", previous.ID, previous.TargetTemplateID).Final()
		case targets.ContainerStateStopping:
			return retainedEnvironmentUnknownError(previous.ID, errors.New("the container is still stopping"))
		case targets.ContainerStateStopped, targets.ContainerStateRunning:
		}
	}
	reopened := *previous
	reopened.State = core.SessionStateError
	reopened.LastError = nil
	reopened.LastFailure = nil
	reopened.UpdatedAt = now()
	// A durable Resume records its row in the transaction that reopens, so
	// the two commit or roll back together.
	intent, err := durable.reopenIntent(previous.ID)
	if err != nil {
		return err
	}
	if err := store.ReopenKeptEnvironment(&reopened, intent, grant); err != nil {
		return err
	}
	c.State.Sessions.Insert(previous.ID, reopened)
	return nil
}

// templateNamesRetainedPlacement reports whether the template Resume admits
// still names the placement a session kept: the same kind of target and, for
// SSH, the same place. A repointed template keeps the old host in the
// recorded settings (core.TargetRuntimeSettingsFor), so the retained backend
// alone cannot show it. A missing template names nothing to contradict.
func templateNamesRetainedPlacement(template core.TargetTemplate, locator core.TargetLocator, backend *core.TargetsTargetLocator) bool {
	if template == nil {
		return true
	}
	// A session migrated from another Mjolnir host keeps the host-bare
	// locator the migration wrote where a local bare checkout was; its
	// configured target is an ssh-bare one.
	_, hostBare := locator.(core.TargetLocatorSshHostBare)
	_, sshBare := template.(core.TargetTemplateSshBare)
	if template.KindName() != core.LocatorKindName(locator) && !(hostBare && sshBare) {
		return false
	}
	connection, ok := core.TargetRuntimeSettingsFromTemplate(template).Connection.(core.TargetConnectionSsh)
	if !ok {
		return true
	}
	if backend.SSH == nil {
		return false
	}
	current := core.SshTargetFromSshConnection(&connection.SSH)
	return core.SameSshPlace(backend.SSH, &current)
}

type resumeObservation int

const (
	observationUnknown resumeObservation = iota
	observationAbsent
	observationRetained
	observationMissingCheckout
	observationMissingCheckoutUnresolved // Preflight knows the checkout is gone, but not whether the worker survives.
)

// A preflight needs only the placement and restore decisions. Admission
// keeps the finer classification too, to execute the chosen repair.
func resumeObservationOf(environment resumeEnvironment) resumeObservation {
	if environment == nil {
		return observationUnknown
	}
	switch environment.(type) {
	case resumeEnvironmentCheckoutMissing:
		return observationMissingCheckout
	case resumeEnvironmentAbsent:
		return observationAbsent
	case resumeEnvironmentLiveWorker, resumeEnvironmentWorkerMissing, resumeEnvironmentParentDataMissing, resumeEnvironmentRetainedContainerMissing:
		return observationRetained
	case resumeEnvironmentUnknown:
		return observationUnknown
	}
	panic("unknown resume environment")
}

func (o resumeObservation) repairsInPlace() bool {
	return o == observationRetained || o == observationMissingCheckout
}

func (o resumeObservation) restoreScope(replacingDirectory bool) restoreScope {
	// A replacement directory supplies its own files, even if an in-place
	// Move changed the profile and Resume has to select the copy again.
	if o == observationRetained || replacingDirectory {
		return restoreScopeNativeHistory
	}
	return o.repositoryScope()
}

// Repository preflight needs the Git metadata even when a retained
// checkout only needs a conversion preview.
func (o resumeObservation) repositoryScope() restoreScope {
	if o == observationMissingCheckout {
		return restoreScopeGitOnly
	}
	return restoreScopeFullRestore
}

// Only positive evidence of retention can block a change. Resume resolves
// uncertainty under its permit, where it can start containers and stage workers.
func (c *Controller) observeResume(ctx context.Context, session *core.SessionRecord, targetID string, executor core.CommandExecutor, changingPlacement bool) resumeObservation {
	if !resumeClassifiesEnvironment(session) || c.resumeLeavesHostToDaemon(session, targetID) {
		return observationUnknown
	}
	if core.PlacementNoLongerConfigured(session.Target, session.MachineID, session.TargetRuntime, &c.Config) {
		return observationAbsent
	}
	terminated, err := SessionConfirmedTerminatedEc2(session)
	if err != nil {
		return observationUnknown
	}
	if terminated {
		return observationAbsent
	}
	backend, root, err := c.workerPlacement(ctx, session.ID)
	if err != nil {
		return observationUnknown
	}
	container, err := targets.ParkedContainerOf(&backend, session.ID)
	if err != nil {
		return observationUnknown
	}
	if container == nil {
		checkout, err := probeResumeCheckout(c, session.ID, &backend, root, executor)
		if err != nil {
			return observationUnknown
		}
		if checkout.present {
			return observationRetained
		}
		live, liveErr := resumeWorkerLive(workerstaging.ProbeInstalledWorkerLiveness(executor, &backend, session.ID, root))
		environment, err := checkout.classify(c, session.ID, &backend, executor, live, liveErr)
		if errors.Is(err, errResumeLivenessUnstaged) && session.State == core.SessionStateError && !changingPlacement {
			return observationMissingCheckoutUnresolved
		}
		if err != nil {
			return observationUnknown
		}
		return resumeObservationOf(environment)
	}
	state, err := container.StateWithoutExec(executor)
	if err != nil {
		return observationUnknown
	}
	switch state {
	case targets.ContainerStateStopped, targets.ContainerStateStopping:
		return observationRetained
	case targets.ContainerStateRunning:
		// Only repository scope needs to enter the running container.
		if !changingPlacement {
			available, err := checkoutAvailableOnReachableTarget(c, session.ID, &backend, root, executor)
			if err != nil {
				return observationUnknown
			}
			if !available {
				return observationMissingCheckout
			}
		}
		return observationRetained
	case targets.ContainerStateMissing, targets.ContainerStateRemovalInterrupted:
		available, err := retainedContainerCheckoutAvailable(c, session.ID, &backend, executor)
		if err != nil {
			return observationUnknown
		}
		if available {
			return observationRetained
		}
		return observationAbsent
	}
	return observationUnknown
}

// RequestedResumeProfile is the profile a preflight asks about: the named one,
// or the recorded one when the client omits it or names none.
func RequestedResumeProfile(session *core.SessionRecord, profileID *string) string {
	if profileID != nil && strings.TrimSpace(*profileID) != "" {
		return *profileID
	}
	return session.LastProfile
}

// ResumeRepairPreflight is one preflight's answers about the environment a
// session kept: whether Resume restarts a stopped session's kept target
// (preflightKeptTarget), and otherwise the read-only observation of that
// environment, taken at most once. Later checks in the same preflight take
// these answers instead of asking again.
type ResumeRepairPreflight struct {
	keptTarget bool
	observe    func() resumeObservation
}

// PreflightResumeRepair answers whether Resume would refuse this profile and
// target because it repairs the existing environment. It observes the
// environment read-only when the placement changes, and returns its answers
// for the checks that follow.
func (c *Controller) PreflightResumeRepair(ctx context.Context, sessionID string, profileID *string, targetID string, executor core.CommandExecutor) (ResumeRepairPreflight, error) {
	if kept, err := c.preflightKeptTarget(ctx, sessionID, profileID, targetID); kept || err != nil {
		return ResumeRepairPreflight{keptTarget: kept}, err
	}
	observe, err := c.preflightResumeRepair(ctx, sessionID, profileID, targetID, executor)
	return ResumeRepairPreflight{observe: observe}, err
}

// preflightKeptTarget reports whether Resume restarts a stopped session's
// kept target in place (reopenKeptTarget), which restores nothing, and
// applies that restart's placement rule. It asks StoppedCheckoutKept, as the
// cleanup Resume runs first does, and contacts no host.
func (c *Controller) preflightKeptTarget(ctx context.Context, sessionID string, profileID *string, targetID string) (bool, error) {
	session := c.State.Sessions.GetShared(sessionID)
	if session == nil || session.State != core.SessionStateStopped || session.Target == nil {
		return false, nil
	}
	kept, err := c.StoppedCheckoutKept(ctx, session)
	if err != nil || !kept {
		return false, err
	}
	if err := c.EnsureSupportedOnWindowsTarget(sessionID, &targetID, "resume"); err != nil {
		return true, err
	}
	return true, resumeRepairRefusal(session, RequestedResumeProfile(session, profileID), targetID)
}

// preflightResumeRepair applies the placement rule to a session in Error and
// returns its probe, so the repository checks that follow reuse its
// answer instead of probing again. It first checks target support, as
// resumeSessionWithOrigin does, so both refuse with the same words.
func (c *Controller) preflightResumeRepair(ctx context.Context, sessionID string, profileID *string, targetID string, executor core.CommandExecutor) (func() resumeObservation, error) {
	if err := c.EnsureSupportedOnWindowsTarget(sessionID, &targetID, "resume"); err != nil {
		return nil, err
	}
	session := c.State.Sessions.GetShared(sessionID)
	if session == nil {
		return nil, errors.New("session missing")
	}
	var refusal error
	if session.State == core.SessionStateError {
		refusal = resumeRepairRefusal(session, RequestedResumeProfile(session, profileID), targetID)
	}
	observe := sync.OnceValue(func() resumeObservation {
		return c.observeResume(ctx, session, targetID, executor, refusal != nil)
	})
	if refusal != nil && observe().repairsInPlace() {
		return nil, refusal
	}
	return observe, nil
}

// Prove that each configured repository source still supplies the commit
// boundary its checkpoint bundle expects, before provisioning anything,
// and describe a local checkout's conversion so a person can confirm it.
// It first applies the placement rule.
func (c *Controller) PreflightResumeRepositorySources(ctx context.Context, sessionID string, profileID *string, targetID string, executor core.CommandExecutor) (core.ResumeRepositorySourcePreflight, error) {
	return c.preflightResumeSources(ctx, sessionID, profileID, targetID, nil, executor)
}

// Preflight when the caller already resolved the session's token and must
// keep the remaining repository checks synchronous. It applies the same
// placement rule as Resume and shares one probe with the checks.
func (c *Controller) PreflightResumeRepositorySourcesWithToken(ctx context.Context, sessionID string, profileID *string, targetID string, githubToken *string, executor core.CommandExecutor) (core.ResumeRepositorySourcePreflight, error) {
	return c.preflightResumeSources(ctx, sessionID, profileID, targetID, core.FixedGithubToken(githubToken), executor)
}

func (c *Controller) preflightResumeSources(ctx context.Context, sessionID string, profileID *string, targetID string, githubToken core.GithubTokenSource, executor core.CommandExecutor) (core.ResumeRepositorySourcePreflight, error) {
	kept, err := c.preflightKeptTarget(ctx, sessionID, profileID, targetID)
	if err != nil {
		return nil, err
	}
	var observe func() resumeObservation
	if !kept {
		observe, err = c.preflightResumeRepair(ctx, sessionID, profileID, targetID, executor)
		if err != nil {
			return nil, err
		}
	}
	// A repair refusal above takes precedence. Otherwise an attached session
	// whose directory is confirmed gone asks for another one, whatever else
	// would have made this resume ready.
	if offer, err := c.PreflightMissingResumeDirectory(ctx, sessionID, targetID, ResumeRepairPreflight{keptTarget: kept, observe: observe}, executor); err != nil || offer != nil {
		if err != nil {
			return nil, err
		}
		return core.ResumeRepositorySourcePreflightMissingDirectory{
			Receipt:                  offer.Receipt,
			OriginalDirectory:        offer.OriginalDirectory,
			TargetID:                 offer.TargetID,
			HasSavedUncommittedEdits: offer.HasSavedUncommittedEdits,
		}, nil
	}
	if kept {
		return core.ResumeRepositorySourcePreflightReady{Value: AdvisoryResumeRepositoryReceipt(c.State.Sessions.GetShared(sessionID))}, nil
	}
	receipt, ready, err := c.repairPreflightReceipt(sessionID, targetID, observe)
	if err != nil {
		return nil, err
	}
	var common *restoreSelection
	if ready {
		if observe() == observationMissingCheckoutUnresolved {
			common, err = c.commonResumeArchive(sessionID)
			if err != nil {
				return nil, err
			}
		}
		if common == nil {
			return core.ResumeRepositorySourcePreflightReady{Value: receipt}, nil
		}
	}
	if githubToken == nil {
		// Raw-checkout preflight reads its selected recovery copy and does not
		// check bundle bases. Looking up an App token here could inspect a lost
		// local repository before we have selected that copy.
		checkout, err := c.State.Checkout(sessionID)
		if err != nil {
			return nil, err
		}
		githubToken = core.FixedGithubToken(nil)
		if _, raw := checkout.ProjectDirectory(); !raw {
			githubToken = c.lazySessionGithubToken(ctx, sessionID)
		}
	}
	if common != nil {
		return c.preflightRepositorySourcesWithSource(sessionID, targetID, true, githubToken, executor, common)
	}
	return c.preflightRepositorySources(sessionID, targetID, githubToken, observe().repositoryScope(), nil, executor)
}

// An old worker may need a staged control to distinguish Git-only repair
// from full restore. Offer replacement only for an archive both would use.
func (c *Controller) commonResumeArchive(sessionID string) (*restoreSelection, error) {
	session := c.State.Sessions.Index(sessionID)
	if session.Checkpoint == nil {
		return nil, nil
	}
	checkout, err := c.State.Checkout(sessionID)
	if err != nil {
		return nil, err
	}
	if _, raw := checkout.ProjectDirectory(); raw {
		return nil, nil
	}
	full, err := selectRestoreSource(session, &c.Config, restoreScopeFullRestore, nil)
	if err != nil {
		return nil, err
	}
	git, err := selectRestoreSource(session, &c.Config, restoreScopeGitOnly, nil)
	if err != nil {
		return nil, err
	}
	id, legacy := resumeRestoreSourceId(full.Source).(restoreSourceIdLegacyArchive)
	if !legacy || resumeRestoreSourceId(git.Source) != id {
		return nil, nil
	}
	return &full, nil
}

// Retained placements can repair without repository credentials or an
// archive, but a raw conversion still needs its preview and confirmation.
func (c *Controller) repairPreflightReceipt(sessionID string, targetID string, observe func() resumeObservation) (core.ResumeRepositorySourceReceipt, bool, error) {
	session := c.State.Sessions.GetShared(sessionID)
	if session == nil {
		return core.ResumeRepositorySourceReceipt{}, false, errors.New("session missing")
	}
	if !resumeClassifiesEnvironment(session) {
		return core.ResumeRepositorySourceReceipt{}, false, nil
	}
	// A disconnected Running session can repair a missing container in place.
	// Only positive evidence that its checkout survived clears that repair.
	if session.State == core.SessionStateRunning && (targetID != session.TargetTemplateID || observe() != observationRetained) {
		return core.ResumeRepositorySourceReceipt{}, false, nil
	}
	checkout, err := c.State.Checkout(sessionID)
	if err != nil {
		selection, selectErr := selectRestoreSource(session, &c.Config, restoreScopeFullRestore, nil)
		if selectErr != nil {
			return core.ResumeRepositorySourceReceipt{}, false, selectErr
		}
		source, sourceErr := selection.intoSource()
		if sourceErr != nil {
			return core.ResumeRepositorySourceReceipt{}, false, sourceErr
		}
		if ownedErr := c.ensureRecoveryCopyOwned(source, sessionID); ownedErr != nil {
			return core.ResumeRepositorySourceReceipt{}, false, ownedErr
		}
		return core.ResumeRepositorySourceReceipt{}, false, err
	}
	plan, err := client.ResumeCompatibilityWithCheckout(session, checkout, &c.Config, targetID)
	if err != nil {
		return core.ResumeRepositorySourceReceipt{}, false, err
	}
	if plan == client.ResumePlanRawToWorkspace || plan == client.ResumePlanNeedsDaemonDecision {
		return core.ResumeRepositorySourceReceipt{}, false, nil
	}
	// Advisory only: the lifecycle owner reclassifies under its permit.
	// Unknown evidence is not permission to demand archive credentials.
	switch observe() {
	case observationAbsent, observationMissingCheckout:
		return core.ResumeRepositorySourceReceipt{}, false, nil
	case observationUnknown, observationRetained, observationMissingCheckoutUnresolved:
	}
	return AdvisoryResumeRepositoryReceipt(session), true, nil
}

// AdvisoryResumeRepositoryReceipt is the Ready answer of a repository
// preflight for a Resume that restores nothing from a recovery copy. Its empty
// checkpoint identity never matches a restore source, so Resume treats it as
// no receipt and checks sources itself if it does restore.
func AdvisoryResumeRepositoryReceipt(session *core.SessionRecord) core.ResumeRepositorySourceReceipt {
	return core.ResumeRepositorySourceReceipt{
		SessionID:        session.ID,
		BundleID:         session.BundleID,
		CheckpointSha256: "",
		Repositories:     []core.ProjectRepository{},
	}
}

// ValidateResumeLaunch checks local prerequisites before any preparation.
// Retained environments may reattach without launching a profile or installing
// a worker. Provisioning still resolves the actual platform and worker.
func (c *Controller) ValidateResumeLaunch(session *core.SessionRecord, profileID, targetID string, holds AccountHolds) error {
	if session == nil || resumeClassifiesEnvironment(session) {
		return nil
	}
	if err := holds.Refusal(profileID); err != nil {
		return err
	}
	template, err := c.Config.EnsureTargetEnabled(targetID)
	if err != nil {
		// Destination validation owns unavailable runtimes.
		return nil
	}
	return c.validateResumeWorker(session, targetID, template)
}

func (c *Controller) validateResumeWorker(session *core.SessionRecord, targetID string, template core.TargetTemplate) error {
	if template.Container() != nil && core.ReleaseImageCarriesWorker() && len(c.Config.Images.Bundles[session.BundleID]) != 0 {
		arches, err := workerstaging.PreflightArchitectures(template)
		if err != nil {
			return err
		}
		for _, arch := range arches {
			candidate, err := c.Config.SessionTarget(&session.BundleID, targetID, arch)
			if err != nil {
				return err
			}
			if workerstaging.ReleaseImageSuppliesWorker(candidate) {
				return nil
			}
		}
	} else if workerstaging.ReleaseImageSuppliesWorker(template) {
		return nil
	}
	return WorkerSourceRefusal(targetID, workerstaging.CheckWorkerSourceReadOnly(template))
}

// ValidateResumeMove protects the source of a cross-target Move. Only
// the Move's own transfer may resume into its destination while held.
func ValidateResumeMove(move *core.MoveOperation) error {
	if move != nil && move.HoldsSourceEnvironment() {
		return core.MoveEnvironmentHeldRefusal()
	}
	return nil
}

func (c *Controller) preflightRepositorySources(sessionID string, targetID string, githubToken core.GithubTokenSource, scope restoreScope, observeCheckout func() resumeObservation, executor core.CommandExecutor) (core.ResumeRepositorySourcePreflight, error) {
	session := c.State.Sessions.GetShared(sessionID)
	if session == nil {
		return nil, errors.New("session missing")
	}

	selection, err := selectRestoreSource(session, &c.Config, scope, nil)
	if err != nil {
		return nil, err
	}
	if scope == restoreScopeGitOnly {
		// Resume would end in recoverMissingCheckout; answer as it does.
		if err := c.missingCheckoutRestoreError(sessionID, &selection, c.MissingResumeDirectory(sessionID, targetID, executor)); err != nil {
			return nil, err
		}
	}
	// Resume preflights already checked for an advisory receipt before selection.
	if observeCheckout != nil {
		receipt, ready, err := c.repairPreflightReceipt(sessionID, targetID, observeCheckout)
		if err != nil {
			return nil, err
		}
		if ready {
			return core.ResumeRepositorySourcePreflightReady{Value: receipt}, nil
		}
	}
	return c.preflightRepositorySourcesWithSource(sessionID, targetID, true, githubToken, executor, &selection)
}

// resumeLeavesHostToDaemon reports whether Resume onto targetID converts a
// remote raw checkout only on the daemon's classification of its host. The
// existing environment is then not probed: a confirmed loss restores the
// recovery copy, and any other answer is remoteRawRecoveryRefusal. Resume and
// its preflight both decide here, so they answer alike for a session in Error.
func (c *Controller) resumeLeavesHostToDaemon(session *core.SessionRecord, targetID string) bool {
	checkout, err := c.State.Checkout(session.ID)
	if err != nil {
		return false
	}
	plan, err := client.ResumeCompatibilityWithCheckout(session, checkout, &c.Config, targetID)
	return err == nil && plan == client.ResumePlanNeedsDaemonDecision
}

// noRecoveryCopyRefusal: recorded data shows that the session has no
// recovery copy and that none failed to verify, so a retry cannot help.
func noRecoveryCopyRefusal() core.Refusal {
	return core.RefusalPreconditionf("This session has no checkpoint to restore on the selected target.").Final()
}

// lostRawLegacyRepository is the repository of a legacy archive that can
// rebuild a raw checkout lost with its host: only a history-only capture can,
// starting from the origin. Preflight and Resume both decide here.
func lostRawLegacyRepository(manifest *core.ArchiveManifest) (*core.RepositoryManifest, error) {
	if len(manifest.Repositories) != 1 {
		return nil, errors.New("a raw checkout can only transition with a single-repository archive")
	}
	repository := &manifest.Repositories[0]
	if !repository.Metadata.ReviewRefsMetadataOnly || repository.Metadata.OriginDelta != nil {
		return nil, core.RefusalPreconditionf("This older checkpoint cannot restore a lost checkout.").Final()
	}
	return repository, nil
}

func (c *Controller) preflightRepositorySourcesWithSource(sessionID string, targetID string, describeConversion bool, githubToken core.GithubTokenSource, executor core.CommandExecutor, selected *restoreSelection) (core.ResumeRepositorySourcePreflight, error) {
	session := c.State.Sessions.GetShared(sessionID)
	if session == nil {
		return nil, fmt.Errorf("unknown session %s", sessionID)
	}
	selection := selected
	if selection == nil {
		owned, err := selectRestoreSource(session, &c.Config, restoreScopeFullRestore, nil)
		if err != nil {
			return nil, err
		}
		selection = &owned
	}
	source, err := selection.intoSource()
	if err != nil {
		return nil, err
	}
	if err := c.ensureRecoveryCopyOwned(source, sessionID); err != nil {
		return nil, err
	}
	if _, none := source.(restoreSourceNone); none {
		return nil, noRecoveryCopyRefusal()
	}
	checkout, err := c.State.Checkout(sessionID)
	if err != nil {
		return nil, err
	}
	plan, err := client.ResumeCompatibilityWithCheckout(session, checkout, &c.Config, targetID)
	if err != nil {
		return nil, err
	}
	conversionWorkspace := func() (string, error) {
		if session.ContainerWorkspace != nil {
			return *session.ContainerWorkspace, nil
		}
		return core.NewContainerWorkspace(session.ID)
	}
	if describeConversion && plan == client.ResumePlanNeedsDaemonDecision {
		classification, err := ClassifyTargetLoss(c, sessionID, executor)
		if err != nil {
			return nil, fmt.Errorf("check recorded target loss: %w", err)
		}
		if _, lost := classification.(TargetLossClassificationLost); !lost {
			return nil, remoteRawRecoveryRefusal(session, classification)
		}
	}
	if mirrorSource, isMirror := source.(restoreSourceMirror); isMirror {
		generation := mirrorSource.value
		if selection.Mirror == nil {
			return nil, errors.New("selected mirror was not verified")
		}
		manifest := selection.Mirror.Manifest()
		if selection.scope.validatesGit() {
			if err := validateMirrorLocation(session, &c.Config, checkout, mirrorTarget(&c.Config, targetID), manifest, selection.mirrorGit, executor); err != nil {
				return nil, err
			}
		}
		receipt := core.ResumeRepositorySourceReceipt{
			SessionID:        sessionID,
			BundleID:         session.BundleID,
			CheckpointSha256: restoreSourceIdReceiptKey(resumeRestoreSourceId(source)),
			Repositories:     []core.ProjectRepository{},
		}
		if describeConversion && (plan == client.ResumePlanRawToWorkspace || plan == client.ResumePlanNeedsDaemonDecision) {
			if manifest.HistoryOnly {
				conversion, err := planHistoryOnlyRawConversion(session, checkout, plan, &c.Config, executor)
				if err != nil {
					return nil, err
				}
				workspace, err := conversionWorkspace()
				if err != nil {
					return nil, err
				}
				branch := "origin default branch"
				var cause string
				if plan == client.ResumePlanNeedsDaemonDecision {
					cause = "The original checkout was lost with its host; its local changes cannot be recovered."
				} else {
					cause = "The checkout's Git changes were not captured in this recovery copy."
				}
				description := fmt.Sprintf("History-only mirror from %s. %s The session will start from the origin's default branch.", generation.PublishedAt, cause)
				return core.ResumeRepositorySourcePreflightConvertingRawCheckout{
					Receipt: receipt,
					Preview: &core.RawConversionPreview{
						Checkout:             conversion.checkout,
						Destination:          core.Join(workspace, conversion.destination),
						Branch:               &branch,
						FetchURL:             conversion.source.Network.FetchURL,
						PushURLs:             conversion.source.Network.PushURLs,
						DefaultBranch:        "unknown",
						UnpushedCommits:      0,
						StagedFiles:          0,
						UnstagedFiles:        0,
						UntrackedFiles:       0,
						UntrackedBytes:       0,
						HostCheckoutRetained: false,
						CaptureDescription:   &description,
					},
				}, nil
			}
			index := slices.IndexFunc(selection.mirrorGit, func(repo mirrorGitRepository) bool { return repo.id == HostCheckoutRepository })
			if plan == client.ResumePlanRawToWorkspace && index < 0 {
				preview, err := RawConversionPreviewFor(session, checkout, &c.Config, executor)
				if err != nil {
					return nil, err
				}
				return core.ResumeRepositorySourcePreflightConvertingRawCheckout{Receipt: receipt, Preview: &preview}, nil
			}
			if index < 0 {
				return nil, lostCheckoutWithoutGitError(session)
			}
			captured := selection.mirrorGit[index]
			snapshot := captured.metadata
			_, templates, err := c.mirrorRepositoryTemplates(session, manifest, selection.MissingRepositories)
			if err != nil {
				return nil, err
			}
			if len(templates) == 0 {
				return nil, errors.New("selected mirror has no raw checkout repository")
			}
			metadata := templates[len(templates)-1]
			metadata.Origin = ""
			if snapshot.OriginURL != nil {
				metadata.Origin = *snapshot.OriginURL
			}
			metadata.Branch = snapshot.Head.BranchName()
			metadata.CheckoutSubdirectory = captured.subdirectory
			metadata.OriginDelta = snapshot
			conversion, err := planRawToWorkspaceFromMetadata(session, &metadata, &c.Config, executor)
			if err != nil {
				return nil, err
			}
			// The capture does not include the origin's current default branch.
			// Provisioning authenticates when it clones the selected origin.
			workspace, err := conversionWorkspace()
			if err != nil {
				return nil, err
			}
			tracked := "Captured tracked edits will be restored."
			if snapshot.WorkingStateSkipped {
				tracked = "Tracked edits were not captured."
			}
			description := fmt.Sprintf("Mirror captured at %s. %s Live dirty counts and untracked sizes are unknown; untracked files and submodule changes are not captured. The original checkout is not consulted.", generation.PublishedAt, tracked)
			return core.ResumeRepositorySourcePreflightConvertingRawCheckout{
				Receipt: receipt,
				Preview: &core.RawConversionPreview{
					Checkout:        conversion.checkout,
					Destination:     core.Join(workspace, conversion.destination),
					Branch:          metadata.Branch,
					FetchURL:        conversion.source.Network.FetchURL,
					PushURLs:        conversion.source.Network.PushURLs,
					DefaultBranch:   "unknown",
					UnpushedCommits: 0,
					StagedFiles:     0,
					UnstagedFiles:   0,
					UntrackedFiles:  0,
					UntrackedBytes:  0,
					// NeedsDaemonDecision reaches here only with confirmed host loss.
					HostCheckoutRetained: conversion.retire == nil && plan != client.ResumePlanNeedsDaemonDecision,
					CaptureDescription:   &description,
				},
			}, nil
		}
		return core.ResumeRepositorySourcePreflightReady{Value: receipt}, nil
	}
	legacy, isLegacy := source.(restoreSourceLegacyArchive)
	if !isLegacy {
		return nil, errors.New("session has no checkpoint")
	}
	checkpointMetadata := legacy.value

	legacyKey := restoreSourceIdReceiptKey(resumeRestoreSourceId(source))
	if _, raw := checkout.ProjectDirectory(); raw {
		// A raw session resumes from its live checkout. Its accepted
		// snapshot can outlive its configuration entry, so raw preflight
		// does not require the bundle to remain configured.
		receipt := core.ResumeRepositorySourceReceipt{
			SessionID:        sessionID,
			BundleID:         session.BundleID,
			CheckpointSha256: legacyKey,
			Repositories:     []core.ProjectRepository{},
		}
		if describeConversion && plan == client.ResumePlanNeedsDaemonDecision {
			if selection.Archive == nil {
				return nil, errors.New("selected archive was not verified")
			}
			repository, err := lostRawLegacyRepository(&selection.Archive.Manifest)
			if err != nil {
				return nil, err
			}
			conversion, err := planRawToWorkspaceFromMetadata(session, &repository.Metadata, &c.Config, executor)
			if err != nil {
				return nil, err
			}
			// The archive has no current view of the remote's default branch.
			defaultBranch := "unknown"
			workspace, err := conversionWorkspace()
			if err != nil {
				return nil, err
			}
			branch := "origin default branch"
			description := fmt.Sprintf("History-only checkpoint from %s. If the host is confirmed lost, the original checkout and its local changes cannot be recovered; the session will start from the origin's default branch.", checkpointMetadata.CreatedAt)
			return core.ResumeRepositorySourcePreflightConvertingRawCheckout{
				Receipt: receipt,
				Preview: &core.RawConversionPreview{
					Checkout:             conversion.checkout,
					Destination:          core.Join(workspace, conversion.destination),
					Branch:               &branch,
					FetchURL:             conversion.source.Network.FetchURL,
					PushURLs:             conversion.source.Network.PushURLs,
					DefaultBranch:        defaultBranch,
					UnpushedCommits:      0,
					StagedFiles:          0,
					UnstagedFiles:        0,
					UntrackedFiles:       0,
					UntrackedBytes:       0,
					HostCheckoutRetained: false,
					CaptureDescription:   &description,
				},
			}, nil
		}
		// A conversion reads the checkout and its remote so the person
		// sees what will travel. Planning failures (no network remote, an
		// unreachable remote, a dirty submodule) are this preflight's
		// error, which every surface already reports.
		if describeConversion && plan == client.ResumePlanRawToWorkspace {
			preview, err := RawConversionPreviewFor(session, checkout, &c.Config, executor)
			if err != nil {
				return nil, err
			}
			return core.ResumeRepositorySourcePreflightConvertingRawCheckout{Receipt: receipt, Preview: &preview}, nil
		}
		return core.ResumeRepositorySourcePreflightReady{Value: receipt}, nil
	}
	manifest, repositories, err := checkpoint.ReadCheckpointManifestAndRepositoryBundles(checkpointMetadata.ArchivePath)
	if err != nil {
		return nil, err
	}
	if err := validateArchiveOriginDeltas(&manifest, checkout.ManagedWorktree(), mirrorTarget(&c.Config, targetID), executor); err != nil {
		return nil, err
	}
	return c.preflightVerifiedRepositorySources(
		sessionID,
		resumeRepositoryBundles{checkpointSHA256: legacyKey, repositories: repositories},
		nil,
		plan != client.ResumePlanWorkspaceToRaw,
		githubToken,
		executor,
	)
}

func validateArchiveOriginDeltas(manifest *core.ArchiveManifest, worktree *core.ManagedWorktree, destination core.ManagedWorktreeTarget, executor core.CommandExecutor) error {
	// The destination checks the delta's prerequisites after cloning the
	// archived origin, which may only be reachable from that target.
	for index := range manifest.Repositories {
		delta := manifest.Repositories[index].Metadata.OriginDelta
		if delta == nil || delta.OriginURL == nil {
			continue
		}
		if err := validateSnapshotOrigin(
			snapshotOriginConfigured{value: *delta.OriginURL, objectFormat: delta.ObjectFormat},
			delta.Prerequisites,
			worktree,
			destination,
			executor,
		); err != nil {
			return err
		}
	}
	return nil
}

func (c *Controller) preflightVerifiedRepositorySources(sessionID string, verified resumeRepositoryBundles, skipRepositoryID *string, useArchivedNetworkSources bool, githubToken core.GithubTokenSource, executor core.CommandExecutor) (core.ResumeRepositorySourcePreflight, error) {
	session := c.State.Sessions.GetShared(sessionID)
	if session == nil {
		return nil, fmt.Errorf("unknown session %s", sessionID)
	}
	for index := range verified.repositories {
		origin := verified.repositories[index].Metadata.Origin
		if strings.HasPrefix(origin, "mj-local:") || strings.HasPrefix(origin, "ext::") {
			return nil, errors.New("resuming legacy host-bridge sessions is not supported; start a new network-backed session")
		}
	}
	ready := func(repositories []core.ProjectRepository) core.ResumeRepositorySourcePreflight {
		return core.ResumeRepositorySourcePreflightReady{Value: core.ResumeRepositorySourceReceipt{
			SessionID:        sessionID,
			BundleID:         session.BundleID,
			CheckpointSha256: verified.checkpointSHA256,
			Repositories:     repositories,
		}}
	}
	// The immutable archive supplies network provenance. Local source
	// paths and later host configuration changes are irrelevant.
	if useArchivedNetworkSources && !slices.ContainsFunc(verified.repositories, func(repository checkpoint.CheckpointRepositoryBundle) bool {
		return !repository.Metadata.RemoteWorkspace
	}) {
		return ready([]core.ProjectRepository{}), nil
	}
	if len(verified.repositories) == 0 {
		return ready([]core.ProjectRepository{}), nil
	}
	bundle := session.ProjectBundle(&c.Config)
	if bundle == nil {
		return nil, fmt.Errorf("session bundle %s is missing", core.RustDebugString(session.BundleID))
	}
	configured := make([]core.ProjectRepository, 0, len(verified.repositories))
	for index := range verified.repositories {
		archived := &verified.repositories[index]
		position := slices.IndexFunc(bundle.Repositories, func(repository core.ProjectRepository) bool {
			return repository.ID == archived.Metadata.ID
		})
		if position < 0 {
			return nil, fmt.Errorf("session bundle %s no longer contains repository %s",
				core.RustDebugString(session.BundleID), core.RustDebugString(archived.Metadata.ID))
		}
		configured = append(configured, bundle.Repositories[position])
	}
	// Independent sources are checked at the same time, as rayon's
	// `par_iter` does; a panic in one is raised again here once every check
	// has stopped.
	type outcome struct {
		mismatch *core.ResumeRepositorySourceMismatch
		err      error
	}
	outcomes := make([]outcome, len(verified.repositories))
	var group sync.WaitGroup
	var panicOnce sync.Once
	var panicked *async.TaskPanic
	for index := range verified.repositories {
		group.Go(func() {
			defer func() {
				if captured := async.CapturePanic(recover()); captured != nil {
					panicOnce.Do(func() { panicked = captured })
				}
			}()
			archived := &verified.repositories[index]
			repository := &configured[index]
			if skipRepositoryID != nil && *skipRepositoryID == repository.ID {
				return
			}
			missingCommit, missing, err := checkpointSourceMissingCommit(repository, session.Project.NetworkSource(repository.ID), archived, executor, githubToken)
			if err != nil {
				outcomes[index] = outcome{err: err}
				return
			}
			if missing {
				outcomes[index] = outcome{mismatch: &core.ResumeRepositorySourceMismatch{
					SessionID:        sessionID,
					BundleID:         session.BundleID,
					RepositoryID:     repository.ID,
					MissingCommit:    missingCommit,
					ArchivedOrigin:   core.DisplayURL(archived.Metadata.Origin),
					ConfiguredOrigin: repository.SourceLabel(),
				}}
			}
		})
	}
	group.Wait()
	if panicked != nil {
		panic(panicked)
	}
	for _, result := range outcomes {
		if result.err != nil {
			return nil, result.err
		}
		if result.mismatch != nil {
			return core.ResumeRepositorySourcePreflightRepositoryMoved{Value: *result.mismatch}, nil
		}
	}
	return ready(configured), nil
}

func (c *Controller) repositorySourceReceiptIsCurrent(sessionID string, receipt *core.ResumeRepositorySourceReceipt, selected restoreSource) bool {
	session := c.State.Sessions.GetShared(sessionID)
	if session == nil {
		return false
	}
	if receipt.SessionID != sessionID || receipt.BundleID != session.BundleID {
		return false
	}
	if selected == nil {
		selection, err := selectRestoreSource(session, &c.Config, restoreScopeFullRestore, nil)
		if err == nil {
			selected = selection.Source
		}
	}
	// A missing source, or one with no identity, never matches a receipt.
	if selected == nil {
		return false
	}
	id := resumeRestoreSourceId(selected)
	if id == nil || restoreSourceIdReceiptKey(id) != receipt.CheckpointSha256 {
		return false
	}
	if len(receipt.Repositories) == 0 {
		return true
	}
	bundle := session.ProjectBundle(&c.Config)
	if bundle == nil {
		return false
	}
	for index := range receipt.Repositories {
		expected := &receipt.Repositories[index]
		if !slices.ContainsFunc(bundle.Repositories, func(configured core.ProjectRepository) bool {
			return reflect.DeepEqual(configured, *expected)
		}) {
			return false
		}
	}
	return true
}

// Validate a replacement first, then atomically save it and check the
// remaining sources so multi-repository bundles can report the next moved
// repository without ever provisioning a partial target.
func (c *Controller) ReplaceResumeRepositoryOrigin(ctx context.Context, sessionID string, repositoryID string, replacement string, executor core.CommandExecutor) (core.ResumeRepositorySourcePreflight, error) {
	return c.replaceResumeRepositoryOrigin(ctx, sessionID, repositoryID, replacement, executor)
}

func (c *Controller) PrepareResumeRepositoryOrigin(ctx context.Context, sessionID string, repositoryID string, replacement string, executor core.CommandExecutor) (ResumeOriginPreparation, error) {
	return c.prepareResumeRepositoryOrigin(ctx, sessionID, repositoryID, replacement, executor)
}

//sumtype:decl
type ResumeOriginPreparation interface{ isResumeOriginPreparation() }

type ResumeOriginPreparationMismatch struct {
	Value core.ResumeRepositorySourceMismatch
}

type ResumeOriginPreparationVerified struct {
	Value *VerifiedResumeOrigin
}

func (ResumeOriginPreparationMismatch) isResumeOriginPreparation() {}
func (ResumeOriginPreparationVerified) isResumeOriginPreparation() {}

type VerifiedResumeOrigin struct {
	previous     core.SessionRecord
	repositoryID string
	replacement  core.ProjectRepository
	project      *core.ProjectBundleSnapshot
	verified     resumeRepositoryBundles
	githubToken  core.GithubTokenSource
}

func (v *VerifiedResumeOrigin) Save(controller *Controller) (SavedResumeOrigin, error) {
	return v.save(controller)
}

type SavedResumeOrigin struct {
	sessionID    string
	repositoryID string
	verified     resumeRepositoryBundles
	githubToken  core.GithubTokenSource
}

func (s *SavedResumeOrigin) CheckRemaining(controller *Controller, executor core.CommandExecutor) (core.ResumeRepositorySourcePreflight, error) {
	return s.checkRemaining(controller, executor)
}

// Plan a local checkout's conversion into an isolated workspace and describe
// it, without changing anything.
//
// The resume preflight and the browser's resume card both need this answer
// before a person confirms, and neither owns a [`Controller`] at that point,
// so it takes the record and the configuration directly.
// How a restore prepares the worker root it is about to install into.
//
//sumtype:decl
type workerRootReset interface{ isWorkerRootReset() }

// Today's behaviour for a freshly provisioned target: clear leftover relay
// state on a bare target, then make sure the worker root exists.
type workerRootResetFreshTarget struct{}

// The environment is being kept and only the harness replaced. Stop the
// live daemon and clear relay state. A compatible native Move keeps its
// executable and native home; a full replacement removes them.
type workerRootResetInPlace struct {
	// The per-session profile root the replaced harness ran from.
	previousProfileRoot string
	// The compatible native conversation and executable already exist here.
	retainNative bool
}

func (workerRootResetFreshTarget) isWorkerRootReset() {}
func (workerRootResetInPlace) isWorkerRootReset()     {}

func applyMoveSourceSnapshot(canonical *core.CanonicalSessionSnapshot, snapshot *core.MoveSourceSnapshot) {
	applyMoveSourceSnapshotBody(canonical, snapshot)
}

// Direct target-to-target Move transfer context passed into
// `restore_into_target` so the Move archive and `.mj/keep/<session-id>/`
// stream straight from source target to destination target without staging on
// daemon disk.
type moveDirectTransfer struct {
	Operation          *core.MoveOperation
	SourceBackend      core.TargetsTargetLocator
	SourceWorkerRoot   string
	SourceKeepDir      *string
	DestKeepDir        *string
	AlreadyTransferred bool
}

// Everything the restore tail of a resume needs, once the destination target
// is ready and the session record already describes the destination.
//
// The head of a resume differs a great deal between a fresh environment and an
// in-place harness swap; from here on the two are the same work.
type restoreIntoTarget struct {
	DirectoryChange *core.ResumeDirectoryLaunch
	// The destination profile, which decides the harness home inside the target.
	Profile *core.HarnessProfile
	Archive *verifiedResumeArchive
	// The archive the target actually restores: the conversion's own archive
	// when a resume wrote one, otherwise the verified checkpoint.
	RestoredArchive string
	// The already-verified manifest of RestoredArchive.
	RestoredArchiveManifest   *core.ArchiveManifest
	ResumedProjectDirectory   *string
	ResumedContainerWorkspace *string
	RestoreRepositories       bool
	RestoreKeepFromS3         bool
	NativeContinuity          bool
	DiscardQueuedPrompts      bool
	// Whether the archived queue is resubmitted to a fresh native session.
	ReplayQueue bool
	// `Import` for Resume, `Suppress` for cross-target Move (which admits or
	// discards queued prompts and mail after `DestinationOwns` commits).
	QueuePolicyOverride QueuePolicy
	// Direct source-to-destination transfer for cross-target Move.
	MoveTransfer *moveDirectTransfer
	// The compacted handoff a cross-harness restore installs as its first
	// prompt context. Required whenever `native_continuity` is false.
	UtilityHandoff      *string
	ProjectionBuild     *core.JoinHandle[async.Result[core.MaterializedSession]]
	ProjectionInstalled *bool
	// The results a mirror restore settled, for a rebuild of the projection
	// at install; the zero value for any other restore.
	MirrorResults mirrorProjectedResults
	// The mirror mailbox the restored projection commits with.
	MirrorMailbox *struct {
		V0 core.CanonicalMailbox
		V1 uint64
	}
	// Conversation lines to record once the destination answers.
	ResumeNotices []l10n.Message
	// Refresh the retained-child roster immediately before prompt context and
	// the conversation notice are installed.
	IncludeInPlaceSubagents  bool
	InstallAttachedResources bool
	WorkerRootReset          workerRootReset
	// A managed checkout to retire once, and only once, the restore succeeded.
	RetireAfterReady *store.EnvironmentRecord
}

// Who dispatches the archived queue and the archived worker's pending mail.
//
// The restored worker may own both at once only when nothing must happen
// first. A Move destination admits them after Move commits ownership
// (`admit_move_queue`): until then a failed Move hands the session back to
// its source, which still holds the same queue and mail. A fresh native
// session admits them after its handoff context is installed, which a turn
// started by a waking message would refuse.
// Controls whether shared restore imports the archived queue into the
// destination relay (`Import` for Resume) or leaves the destination relay's
// queue empty (`Suppress` for Move, which admits or discards the queue in its
// own post-commit admission step).
type QueuePolicy int

const (
	QueuePolicyImport QueuePolicy = iota
	QueuePolicySuppress
)

func restoreQueuePolicy(moveQueue *core.ResumeQueueDisposition, nativeContinuity bool, discardQueuedPrompts bool, replayQueue bool) checkpoint.QueueRestorePolicy {
	return restoreQueuePolicyBody(moveQueue, nativeContinuity, discardQueuedPrompts, replayQueue)
}

// The archived worker's pending mail, as the commands that admit it to a
// destination whose restore deferred it. Each keeps the command ID the daemon
// uses for that event, and the worker acknowledges a key it already holds or
// delivered without taking it again, so resubmitting after a lost answer or
// an interrupted admission cannot deliver twice.
func deferredMailCommands(canonical *core.CanonicalSessionSnapshot) []struct {
	V0 string
	V1 core.RelayCommand
} {
	return deferredMailCommandsFromMailbox(canonical.Mailbox)
}

func deferredMailCommandsFromMailbox(mailbox *core.CanonicalMailbox) []struct {
	V0 string
	V1 core.RelayCommand
} {
	return deferredMailCommandsFromMailboxBody(mailbox)
}

func restoreArchiveProjection(ctx context.Context, sessionID string, canonicalSession *core.CanonicalSessionSnapshot, projectionBuild *core.JoinHandle[async.Result[core.MaterializedSession]], queuePolicy checkpoint.QueueRestorePolicy, preserveMoveQueue bool, mirrorMailbox *struct {
	V0 core.CanonicalMailbox
	V1 uint64
}, mirrorResults mirrorProjectedResults) error {
	return restoreArchiveProjectionBody(ctx, sessionID, canonicalSession, projectionBuild, queuePolicy, preserveMoveQueue, mirrorMailbox, mirrorResults)
}

// Prepare the destination worker, seed its relay, start the harness, and
// report the projection the destination answers with.
func (c *Controller) restoreIntoTarget(ctx context.Context, sessionID string, syncExclusion *core.ProjectMemorySyncGuard, restore restoreIntoTarget, executor core.CommandExecutor) (core.MaterializedSession, error) {
	return store.Run(ctx, sessionID, "restore into target", executor, func(ctx context.Context) (core.MaterializedSession, error) {
		return c.restoreIntoTargetRun(ctx, sessionID, restore, executor)
	})
}

// One checkpoint archive that has been read end to end and proved to be the
// one the session record names.
//
// The canonical snapshot is shared behind an `Arc`: on a long session it is
// tens of megabytes, and a resume reads it from several places that would
// otherwise hold private copies.
type verifiedResumeArchive struct {
	// The archive's absolute, canonical path. A LocalBare worker shares the
	// controller's filesystem, so it can consume this file directly instead of
	// receiving a second large copy in its worker root.
	ArchivePath      string
	Manifest         core.ArchiveManifest
	CanonicalSession *core.CanonicalSessionSnapshot
}

// The native session a restore from this archive asks its harness to
// load: the archived one, when the restore continues the same harness and
// the archive holds that session's conversation.
//
// The archive's inventory decides, not its transcript. A session that
// never received a prompt can have no native files at all, and Codex
// cannot load a thread it never wrote, so the restored harness opens a
// new native session instead (#1618).
func (v *verifiedResumeArchive) nativeSessionToLoad(nativeContinuity bool) (string, bool) {
	return v.nativeSessionToLoadOf(nativeContinuity)
}

func loadInPlaceSubagentPromptData(sessionID string) (*string, *l10n.Message, error) {
	return loadInPlaceSubagentPromptDataOf(sessionID)
}

// Read and verify the archive a stopped session will be restored from.
//
// Canonicalizing first keeps one exact absolute path for the restore. The
// digest and session id must both match the record, and a legacy host-bridge
// archive is refused here rather than part way through a restore.
func verifyResumeCheckpoint(sessionID string, checkpointArg *core.CheckpointMetadata) (verifiedResumeArchive, error) {
	return verifyResumeCheckpointUnless(sessionID, checkpointArg, nil)
}

// [`verify_resume_checkpoint`] that stops reading the archive once `cancel`
// returns true, for work that runs for a client that can leave.
func verifyResumeCheckpointUnless(sessionID string, checkpointArg *core.CheckpointMetadata, cancel checkpoint.ArchivePurgeCancel) (verifiedResumeArchive, error) {
	return verifyResumeCheckpointUnlessOf(sessionID, checkpointArg, cancel)
}

func RawConversionPreviewFor(session *core.SessionRecord, checkout core.Checkout, config *core.Config, executor core.CommandExecutor) (core.RawConversionPreview, error) {
	return rawConversionPreviewForBody(session, checkout, config, executor)
}

func replacementRepositorySource(id string, replacement string) (core.ProjectRepository, error) {
	return replacementRepositorySourceBody(id, replacement)
}

func checkpointSourceMissingCommit(configured *core.ProjectRepository, acceptedSource *core.NetworkGitSource, archived *checkpoint.CheckpointRepositoryBundle, executor core.CommandExecutor, githubToken core.GithubTokenSource) (string, bool, error) {
	return checkpointSourceMissingCommitBody(configured, acceptedSource, archived, executor, githubToken)
}
