// Port of mj-controller/src/controller/checkpoint/layout.rs.

package controller

import (
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// Whether a bare session's project is a plain folder rather than a Git
// checkout, as recorded when the project was accepted.
func isPlainProjectDirectory(session *core.SessionRecord) bool {
	return session.Project != nil && session.Project.PrimaryIsPlainDirectory()
}

func applyCutoffPolicy(repositories []checkpoint.CheckpointRepositorySpec, session *core.SessionRecord, owner *core.SessionRecord) error {
	cutoff, ok, err := sessionHistoryCutoff(session)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	var cutoffID *string
	if owner.Checkout != nil {
		cutoffID = &owner.Checkout.RepositoryID
	}
	for i := range repositories {
		repository := &repositories[i]
		// A managed bare clone is the single host checkout, keyed by
		// HostCheckoutRepository instead of the bundle repository ID.
		if repository.Capture.Mode == checkpoint.CheckpointRepositoryCaptureManagedClone ||
			(repository.Capture.Mode == checkpoint.CheckpointRepositoryCaptureRemoteWorkspace &&
				cutoffID != nil && *cutoffID == repository.ID) {
			repository.Capture = checkpoint.CheckpointRepositoryCapture{
				Mode:           checkpoint.CheckpointRepositoryCaptureOriginDeltaCutoff,
				ExcludeCommits: cutoff.Commits(),
			}
			repository.OriginOverride = nil
		}
	}
	return nil
}

func (c *Controller) LiveSyncInputs(sessionID string, executor core.CommandExecutor, repositories *[]core.SyncRepository) (sessionruntime.SyncInputs, error) {
	reportDirectories := []string{}
	if owns, known := c.State.OwnsEnvironment(sessionID); known && owns {
		directories, err := c.checkpointReportDirectories(sessionID)
		if err != nil {
			return sessionruntime.SyncInputs{}, err
		}
		reportDirectories = directories
	}
	var syncRepositories []core.SyncRepository
	if repositories != nil {
		syncRepositories = *repositories
	} else {
		resolved, err := c.LiveSyncRepositories(sessionID, executor)
		if err != nil {
			return sessionruntime.SyncInputs{}, err
		}
		syncRepositories = resolved
	}
	inputs := sessionruntime.SyncInputs{
		Repositories:      syncRepositories,
		ReportDirectories: reportDirectories,
	}
	session := c.State.Sessions.GetShared(sessionID)
	if session == nil || (len(syncRepositories) == 0 && !isPlainProjectDirectory(session)) {
		return inputs, nil
	}
	archive, err := c.archiveForMirrorRetirement(session)
	if err != nil || archive == nil {
		return inputs, err
	}
	config := c.Config
	inputs.Supersedes = func(manifest *checkpoint.Manifest) *core.CheckpointMetadata {
		return supersededArchive(session, &config, manifest, archive)
	}
	return inputs, nil
}

func supersededArchive(session *core.SessionRecord, config *core.Config, manifest *checkpoint.Manifest, archive *core.CheckpointMetadata) *core.CheckpointMetadata {
	if _, borrowed := manifest.Git.(core.GitCaptureBorrowed); borrowed || manifest.HistoryOnly || len(manifest.RetainedCheckouts) > 0 || len(mirrorMissingRepositories(session, config, manifest)) != 0 {
		return nil
	}
	return archive
}

// A retained checkout or local origin can disappear when an EC2 host
// terminates. Keep the archive until a verified selection chooses a copy.
func (c *Controller) archiveForMirrorRetirement(session *core.SessionRecord) (*core.CheckpointMetadata, error) {
	if session == nil || session.Checkpoint == nil {
		return nil, nil
	}
	if _, ec2 := session.Target.(core.TargetLocatorAwsEc2); ec2 || c.Config.Ec2TargetOperation(session.TargetTemplateID) != "" {
		return nil, nil
	}
	runtime := session.TargetRuntime
	if runtime == nil {
		var err error
		runtime, err = EffectiveSessionTargetRuntime(session)
		if err != nil {
			return nil, err
		}
	}
	if core.Ec2RuntimeOperation(runtime) != "" {
		return nil, nil
	}
	return session.Checkpoint, nil
}

// Resolve live sync inputs using the same target layout as suspend.
func (c *Controller) LiveSyncRepositories(sessionID string, executor core.CommandExecutor) ([]core.SyncRepository, error) {
	layout, err := c.sessionLayout(sessionID)
	if err != nil {
		return nil, err
	}
	session := c.State.Sessions.GetShared(sessionID)
	if session == nil {
		return nil, errors.New("session is missing")
	}
	owner, err := c.State.WorkspaceOwner(sessionID)
	if err != nil {
		return nil, err
	}
	// The one borrowed fact: the session works in another session's
	// environment, the same binding suspend routing reads through
	// OwnsEnvironment.
	borrowed := owner.ID != sessionID
	if err := applyCutoffPolicy(layout.Repositories, session, owner); err != nil {
		return nil, err
	}
	repositories := []core.SyncRepository{}
	for _, repository := range layout.Repositories {
		if repository.Capture.Mode == checkpoint.CheckpointRepositoryCapturePlainDirectory {
			continue
		}
		primary := repository.ID == layout.PrimaryRepository
		managed := false
		switch repository.Capture.Mode {
		case checkpoint.CheckpointRepositoryCaptureManagedClone,
			checkpoint.CheckpointRepositoryCaptureOriginDelta,
			checkpoint.CheckpointRepositoryCaptureOriginDeltaCutoff,
			checkpoint.CheckpointRepositoryCaptureRemoteWorkspace:
			managed = true
		default:
		}
		var cutoff *[]string
		if repository.Capture.Mode == checkpoint.CheckpointRepositoryCaptureOriginDeltaCutoff {
			excludeCommits := repository.Capture.ExcludeCommits
			cutoff = &excludeCommits
		}
		originOverride := repository.OriginOverride
		if originOverride == nil && cutoff == nil && primary && layout.ManagedWorktree != nil {
			if origin, ok := managedOriginOverride(layout.ManagedWorktree); ok {
				originOverride = &origin
			}
		}
		repositories = append(repositories, core.SyncRepository{
			ID:             repository.ID,
			Checkout:       core.JoinForSSH(layout.Backend.HostOS(), layout.WorkspaceRoot, repository.RelativeDestination),
			Primary:        primary,
			Managed:        managed,
			Borrowed:       borrowed,
			OriginOverride: originOverride,
			AcceptedOrigin: core.AcceptedOrigin{},
			Cutoff:         cutoff,
		})
	}
	return repositories, nil
}

// Select reports attached to this exact environment, including reports
// left by borrowers stopped before the checkpoint.
func (c *Controller) checkpointReportDirectories(sessionID string) ([]string, error) {
	environment, err := store.SessionEnvironment(sessionID)
	if err != nil {
		return nil, err
	}
	if environment == nil {
		return nil, errors.New("session has no environment binding")
	}
	rows, err := store.EnvironmentReports(environment.ID)
	if err != nil {
		return nil, err
	}
	reports := map[string]string{}
	hostOS := core.ThisMachineOS()
	if session := c.State.Sessions.GetShared(sessionID); session != nil {
		hostOS = session.HostOS(&c.Config)
	}
	for _, row := range rows {
		childID, directory := row[0], row[1]
		name, ok := core.ProjectFileNameForSSH(hostOS, directory)
		if !ok || name != childID {
			return nil, errors.New("persisted report directory does not name its child")
		}
		if _, occupied := reports[childID]; !occupied {
			reports[childID] = directory
			continue
		}
		report, err := store.LoadSubagentReport(childID)
		if err != nil {
			return nil, err
		}
		if report.ReportDir != nil && *report.ReportDir == directory {
			reports[childID] = directory
		}
	}
	directories := make([]string, 0, len(reports))
	for _, childID := range slices.Sorted(maps.Keys(reports)) {
		directories = append(directories, reports[childID])
	}
	return directories, nil
}

// Where a session's repositories live on its target, and what each one
// contributes to an export.
//
// A checkpoint and a diff, a file read or a branch push all need the same
// answers - which target, which directory, which repository is the
// primary - so they are derived once here rather than restated wherever a
// caller reaches the target.
func (c *Controller) SessionExportLayout(sessionID string, executor core.CommandExecutor) (SessionExportLayout, error) {
	layout, err := c.sessionLayout(sessionID)
	if err == nil && layout.ManagedWorktree != nil {
		layout.Repositories[0].Capture.BaseCommit, err = managedWorktreeBaseCommit(layout.ManagedWorktree, executor)
	}
	return layout, err
}

// Live sync needs the repository paths, not an archive base commit.
func (c *Controller) sessionLayout(sessionID string) (SessionExportLayout, error) {
	stored := c.State.Sessions.GetShared(sessionID)
	if stored == nil {
		return SessionExportLayout{}, fmt.Errorf("unknown session %s", sessionID)
	}
	session := *stored
	if !session.HasLiveCheckout(&c.Config) {
		return SessionExportLayout{}, errors.New("session has no live target")
	}
	checkout, err := c.State.Checkout(sessionID)
	if err != nil {
		return SessionExportLayout{}, err
	}
	backend, err := targets.BackendLocator(session.Target, &session, &c.Config)
	if err != nil {
		return SessionExportLayout{}, err
	}
	var workspaceRoot, primaryRepository string
	var repositories []checkpoint.CheckpointRepositorySpec
	if projectDirectory, hasProjectDirectory := checkout.ProjectDirectory(); hasProjectDirectory {
		parent, ok := core.ProjectParentForSSH(backend.HostOS(), projectDirectory)
		if !ok {
			return SessionExportLayout{}, errors.New("bare project directory has no parent")
		}
		destination, ok := core.ProjectFileNameForSSH(backend.HostOS(), projectDirectory)
		if !ok {
			return SessionExportLayout{}, errors.New("bare project directory cannot be the filesystem root")
		}
		// Managed worktrees are retired on Stop, so their dirty/untracked
		// state must travel in the archive. Capturing from the branch's
		// creation point means the bundle also carries the session's own
		// commits. The branch and objects remain in the owning Git
		// repository as well; no remote origin is required. Unmanaged raw
		// checkouts remain in place.
		var capture checkpoint.CheckpointRepositoryCapture
		if managed, isManaged := checkout.(core.CheckoutManagedWorktree); isManaged {
			if managed.Worktree.Kind == core.ManagedCheckoutKindClone {
				capture = checkpoint.CheckpointRepositoryCapture{Mode: checkpoint.CheckpointRepositoryCaptureManagedClone}
			} else {
				capture = checkpoint.CheckpointRepositoryCapture{Mode: checkpoint.CheckpointRepositoryCaptureDeltaFrom}
			}
		} else if isPlainProjectDirectory(&session) {
			// A plain project directory is the user's own folder rather than a
			// repository, so there is no Git state to record and no working
			// file of it to capture.
			capture = checkpoint.CheckpointRepositoryCapture{Mode: checkpoint.CheckpointRepositoryCapturePlainDirectory}
		} else {
			capture = checkpoint.CheckpointRepositoryCapture{Mode: checkpoint.CheckpointRepositoryCaptureMetadataOnly}
		}
		workspaceRoot = parent
		primaryRepository = HostCheckoutRepository
		repositories = []checkpoint.CheckpointRepositorySpec{{
			ID:                  HostCheckoutRepository,
			RelativeDestination: destination,
			Capture:             capture,
			OriginOverride:      nil,
		}}
	} else {
		bundle := session.ProjectBundle(&c.Config)
		if bundle == nil {
			return SessionExportLayout{}, errors.New("session bundle is missing")
		}
		workspaceRoot = targets.WorkspaceRoot(&backend, session.ContainerWorkspace, session.ID)
		// A checkout without later history has no origin remote, so
		// the archive records the one the session was created from.
		// A sub-agent works in its parent's workspace, so the
		// workspace owner's record says how that workspace began.
		owner, err := c.State.WorkspaceOwner(sessionID)
		if err != nil {
			return SessionExportLayout{}, err
		}
		cutoffOrigin := func(repository *core.ProjectRepository) *string {
			if owner.Checkout == nil || !owner.Checkout.NoLaterHistory || owner.Checkout.RepositoryID != repository.ID ||
				owner.Project == nil {
				return nil
			}
			source, found := owner.Project.NetworkSources[repository.ID]
			if !found {
				return nil
			}
			fetchURL := source.FetchURL
			return &fetchURL
		}
		repositories = make([]checkpoint.CheckpointRepositorySpec, 0, len(bundle.Repositories))
		for i := range bundle.Repositories {
			repository := &bundle.Repositories[i]
			repositories = append(repositories, checkpoint.CheckpointRepositorySpec{
				ID:                  repository.ID,
				RelativeDestination: repository.Destination,
				Capture:             checkpoint.CheckpointRepositoryCapture{Mode: checkpoint.CheckpointRepositoryCaptureRemoteWorkspace},
				OriginOverride:      cutoffOrigin(repository),
			})
		}
		primaryRepository = bundle.PrimaryRepo
	}
	reportRoot, _ := subagentReportRoot(&session, &backend, checkout)
	layout := SessionExportLayout{
		ReportRoot:        reportRoot,
		Backend:           backend,
		WorkspaceRoot:     workspaceRoot,
		PrimaryRepository: primaryRepository,
		Repositories:      repositories,
	}
	if managed, isManaged := checkout.(core.CheckoutManagedWorktree); isManaged {
		worktree := *managed.Worktree
		layout.ManagedWorktree = &worktree
	}
	switch effective := checkout.Effective().(type) {
	case core.CheckoutManagedWorktree:
		worktree := *effective.Worktree
		layout.BaseWorktree = &worktree
	case core.CheckoutAttached:
		layout.LaunchRecordSession = sessionID
		if owner := checkout.Owner(); owner != nil {
			layout.LaunchRecordSession = owner.ID
		}
	case core.CheckoutManagedWorkspace, core.CheckoutBorrowed:
		// No managed base or launch record. Effective unwraps borrowers.
	}
	return layout, nil
}
