// Port of mj-controller/src/controller/subagents.rs.

// Registration and ownership rules for child sessions on a parent's target.

package controller

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

type OrchestratorRegistration struct {
	Relation           core.SubagentRecord
	Created            bool
	ProjectNoticeWords *l10n.Message
}

type OrchestratorPlacement struct {
	projectNoticeWords *l10n.Message
	LaunchProject      *LaunchProject
	TargetID           string
	BundleID           string
	// Bundle is the saved definition of BundleID when the spawn created or
	// reused that project, checked under the config lock as the child is
	// recorded (lockSavedBundle). It is nil when BundleID is the parent's,
	// which may be a canonical ID that only a pending alias configures.
	Bundle             *core.ProjectBundle
	Project            *core.ProjectBundleSnapshot
	Directory          *string
	Allocation         core.SessionResourceAllocation
	MachineFingerprint string
}

func prepareReportDir(executor core.CommandExecutor, backend *core.TargetsTargetLocator, sessionID string, directory string, excludeIn *string) (string, error) {
	return targets.OperationsFor(backend, workerstaging.ControlWorker{}).EnsurePrivateDirectory(executor, sessionID, directory, excludeIn)
}

// A pre-close snapshot survives the cascade deleting the children's rows.
type subagentReportCleanup struct {
	backend      core.TargetsTargetLocator
	sessionID    string
	root         string
	expectedRoot string
	childIDs     []string
}

func (s *subagentReportCleanup) execute(executor core.CommandExecutor) error {
	return targets.OperationsFor(&s.backend, workerstaging.ControlWorker{}).RemoveSubagentReports(executor, s.sessionID, s.root, s.expectedRoot, s.childIDs)
}

// Rust: `Path::ends_with`, which compares whole components.
func pathEndsWith(path string, child string) bool {
	left, right := core.PathComponents(path), core.PathComponents(child)
	return len(right) <= len(left) && slices.Equal(left[len(left)-len(right):], right)
}

func cleanupOwnedReports(authority *reclamation, backend *core.TargetsTargetLocator, sessionID string, reports []struct {
	V0 string
	V1 string
}, executor core.CommandExecutor) error {
	if len(reports) == 0 {
		return nil
	}
	expectedRoot := ""
	if _, windows := targets.WindowsTargetOf(backend); windows {
		if authority == nil {
			return errors.New("report removal requires the owning environment")
		}
		placement := authority.environment.Placement
		project := placement.ProjectDirectory
		if placement.ManagedWorktree != nil {
			directory, ok := placement.ManagedWorktree.CheckoutDirectory()
			if !ok {
				return errors.New("environment project directory is unavailable")
			}
			project = &directory
		}
		if project != nil {
			expectedRoot = core.JoinForSSH(core.SshHostOsWindows, *project, core.ProjectReportRootDir)
		} else {
			workspace := targets.WorkspaceRoot(backend, placement.ContainerWorkspace, sessionID)
			if workspace == "" {
				return errors.New("environment workspace is unavailable")
			}
			expectedRoot = core.JoinForSSH(core.SshHostOsWindows, workspace, core.ReportRootDir)
		}
	}
	for _, report := range reports {
		childID, directory := report.V0, report.V1
		parts := core.ComponentsForSSH(backend.HostOS(), directory)
		if len(parts) == 0 || parts[len(parts)-1] != childID {
			return errors.New("environment report path does not name its child")
		}
		root := core.ParentForSSH(backend.HostOS(), directory)
		if root == "." {
			return errors.New("environment report root is unavailable")
		}
		cleanup := subagentReportCleanup{
			backend:      *backend,
			sessionID:    sessionID,
			root:         root,
			expectedRoot: expectedRoot,
			childIDs:     []string{childID},
		}
		if err := cleanup.execute(executor); err != nil {
			return err
		}
	}
	return nil
}

// Prepare the shared report directory before registering a child.
func (c *Controller) PrepareSubagentReportRoot(parentSessionID string, executor core.CommandExecutor) (string, error) {
	parent := c.State.Sessions.GetShared(parentSessionID)
	if parent == nil {
		return "", fmt.Errorf("unknown parent session %s", parentSessionID)
	}
	if parent.Target == nil {
		return "", errors.New("parent session has no live target")
	}
	backend, err := targets.BackendLocator(parent.Target, parent, &c.Config)
	if err != nil {
		return "", err
	}
	checkout, err := c.State.Checkout(parentSessionID)
	if err != nil {
		return "", err
	}
	root, excludeIn := subagentReportRoot(parent, &backend, checkout)
	return prepareReportDir(executor, &backend, parentSessionID, root, excludeIn)
}

// Create a registered child's own report directory on its target. A
// child registered without one has nothing to create.
func (c *Controller) prepareSubagentReportDir(sessionID string, backend *core.TargetsTargetLocator, executor core.CommandExecutor) error {
	launch, err := store.LoadSubagent(sessionID)
	if err != nil {
		return err
	}
	if launch == nil {
		return nil
	}
	if ownsEnvironmentKnown(&c.State, sessionID) {
		checkout, err := c.State.Checkout(sessionID)
		if err != nil {
			return err
		}
		root, excludeIn := subagentReportRoot(c.State.Sessions.Index(sessionID), backend, checkout)
		directory := fmt.Sprintf("%s/%s", strings.TrimRight(root, "/"), sessionID)
		absolute, err := prepareReportDir(executor, backend, sessionID, directory, excludeIn)
		if err != nil {
			return err
		}
		return store.RecordSubagentReportDir(sessionID, absolute)
	}
	report, err := store.LoadSubagentReport(sessionID)
	if err != nil {
		return err
	}
	if report.ReportDir != nil {
		_, err := prepareReportDir(executor, backend, sessionID, *report.ReportDir, nil)
		return err
	}
	return nil
}

// Rust: `state.owns_environment(id) == Some(true)`.
func ownsEnvironmentKnown(state *core.StateState, sessionID string) bool {
	owns, known := state.OwnsEnvironment(sessionID)
	return known && owns
}

// Store-only fixtures have no launching daemon. Production must register
// with the manager first, or sends can misclassify a starting child.
func (c *Controller) RegisterSubagent(request sessiontypes.RegisterSubagentRequest) (core.SubagentRecord, error) {
	record, _, err := c.registerSubagentInner(request, nil, nil)
	return record, err
}

// Register managed launches before the committed relation becomes addressable.
func (c *Controller) RegisterSubagentWithManager(request sessiontypes.RegisterSubagentRequest, manager *sessionruntime.SessionManagerControl) (core.SubagentRecord, bool, error) {
	return c.registerSubagentInner(request, nil, manager)
}

func (c *Controller) RegisterOrchestratorWithManager(request sessiontypes.RegisterSubagentRequest, placement OrchestratorPlacement, manager *sessionruntime.SessionManagerControl) (OrchestratorRegistration, error) {
	if !request.Orchestrator {
		return OrchestratorRegistration{}, errors.New("owning child must be an orchestrator")
	}
	record, created, err := c.registerSubagentInner(request, &placement, manager)
	return OrchestratorRegistration{Relation: record, Created: created, ProjectNoticeWords: placement.projectNoticeWords}, err
}

func (c *Controller) registerSubagentInner(request sessiontypes.RegisterSubagentRequest, placement *OrchestratorPlacement, manager *sessionruntime.SessionManagerControl) (core.SubagentRecord, bool, error) {
	requestKey := request.Kind.RequestKey(request.RequestKey)
	existing, err := store.LookupSubagentRequest(request.ParentSessionID, requestKey)
	if err != nil {
		return core.SubagentRecord{}, false, err
	}
	if existing != nil {
		return *existing, false, nil
	}
	return c.registerSubagentAfterLookup(request, placement, manager)
}

func (c *Controller) registerSubagentAfterLookup(request sessiontypes.RegisterSubagentRequest, placement *OrchestratorPlacement, manager *sessionruntime.SessionManagerControl) (core.SubagentRecord, bool, error) {
	reviewer := request.Kind == core.SubagentKindReviewer
	oracle := request.Kind == core.SubagentKindOracle
	if strings.TrimSpace(request.RequestKey) == "" {
		return core.SubagentRecord{}, false, errors.New("sub-agent request key cannot be empty")
	}
	if strings.TrimSpace(request.TaskName) == "" {
		return core.SubagentRecord{}, false, errors.New("sub-agent task name cannot be empty")
	}
	if strings.TrimSpace(request.InitialPrompt) == "" {
		return core.SubagentRecord{}, false, errors.New("sub-agent instructions cannot be empty")
	}
	parentRecord := c.State.Sessions.GetShared(request.ParentSessionID)
	if parentRecord == nil {
		return core.SubagentRecord{}, false, fmt.Errorf("unknown parent session %s", request.ParentSessionID)
	}
	parent := *parentRecord
	// The daemon admits oracle questions before registration. Registration
	// must also finish accepted questions after the parent's policy changes.
	if !(reviewer || oracle || parent.HarnessKind.SupportsDelegationTools()) {
		return core.SubagentRecord{}, false, fmt.Errorf("%s sessions cannot spawn Mjolnir sub-agents", parent.HarnessKind.DisplayName())
	}
	if !reviewer && !oracle {
		if err := ensureParentMayDelegate(&parent, request.Orchestrator); err != nil {
			return core.SubagentRecord{}, false, err
		}
	}
	if refusal := core.AdmitParentSnapshot(parent.State, parent.Target != nil); refusal != nil {
		return core.SubagentRecord{}, false, refusal
	}
	parentSubagent, err := store.LoadSubagent(parent.ID)
	if err != nil {
		return core.SubagentRecord{}, false, err
	}
	if err := core.ValidateSubagentParent(
		parentSubagent,
		ownsEnvironmentKnown(&c.State, parent.ID),
		request.Kind,
		request.Orchestrator,
	); err != nil {
		return core.SubagentRecord{}, false, err
	}
	profile, ok := c.Config.EnabledProfile(request.ProfileID)
	if !ok {
		return core.SubagentRecord{}, false, fmt.Errorf("sub-agent profile %s is unavailable", core.RustDebugString(request.ProfileID))
	}
	if request.ExpectedHarness != nil && profile.Kind != *request.ExpectedHarness {
		return core.SubagentRecord{}, false, fmt.Errorf("sub-agent profile %s harness changed from %s to %s", request.ProfileID, *request.ExpectedHarness, profile.Kind)
	}
	if placement == nil {
		// A borrowed child opens its parent's workspace roots.
		checkout, err := c.State.Checkout(parent.ID)
		if err != nil {
			return core.SubagentRecord{}, false, err
		}
		bundle, attached := parent.WorkspaceRoots(checkout, &c.Config)
		if words, refused := core.WorkspaceLaunchRefusal(profile.Kind, bundle, attached); refused {
			return core.SubagentRecord{}, false, core.RefusalUnusableMsg(words)
		}
	}
	childID, err := core.NewSessionID()
	if err != nil {
		return core.SubagentRecord{}, false, err
	}
	var target core.TargetLocator
	if placement == nil {
		target, err = borrowedLocator(parent.Target, parent.ID, childID)
		if err != nil {
			return core.SubagentRecord{}, false, err
		}
	}
	createdAt := now()
	handbackTool := reviewer || childGetsHandbackTool(profile.Kind)
	var reportDir *string
	if request.ReportRoot != nil {
		directory := fmt.Sprintf("%s/%s", strings.TrimRight(*request.ReportRoot, "/"), childID)
		reportDir = &directory
	}
	// The assignment and directory are per-task data; standing role policy
	// is composed by the worker from the durable subagent record.
	assignment := request.InitialPrompt
	if oracle {
		assignment = fmt.Sprintf("%s\n\n%s", core.ReadOnlyTaskScope, request.InitialPrompt)
	}
	initialPrompt := assignment
	if reportDir != nil {
		initialPrompt = fmt.Sprintf("%s\n\n%s", core.ReportDirectoryNote(*reportDir), assignment)
	}
	category := request.Category
	spawnWorktree := request.SpawnWorktree
	if spawnWorktree == nil {
		unavailable := core.UnavailableSpawnWorktree("spawn-time capture was not supplied by the launching worker")
		spawnWorktree = &unavailable
	}
	relation := core.SubagentRecord{
		TaskType:         &category,
		SpawnWorktree:    spawnWorktree,
		ResumeWithParent: false,
		Kind:             request.Kind,
		ReviewerLaunch:   request.ReviewerLaunch,
		ChildSessionID:   childID,
		ParentSessionID:  parent.ID,
		TaskName:         request.TaskName,
		ProfileID:        request.ProfileID,
		Model:            request.Model,
		Effort:           request.Effort,
		WorkingDirectory: request.WorkingDirectory,
		InitialPrompt:    initialPrompt,
		RequestKey:       request.RequestKey,
		CreatedAt:        createdAt,
		NoticedTurn:      nil,
		ReportedFinish:   nil,
		HandbackTool:     handbackTool,
		Orchestrator:     request.Orchestrator,
	}
	targetRuntime := parent.TargetRuntime
	if targetRuntime == nil {
		settings, err := parent.TargetRuntimeSettings(&c.Config)
		if err != nil {
			return core.SubagentRecord{}, false, err
		}
		owned := *settings
		targetRuntime = &owned
	}
	applied := core.AppliedContainerSettingsOf(&parent)
	var policy core.SubagentPolicy
	if relation.Orchestrator {
		if parent.Subagents == nil {
			panic("orchestrators require Mjolnir policy")
		}
		// Orchestrators inherit their parent's Mjolnir delegation policy
		// (including straightforward/subtle overrides); other children
		// never receive ordinary delegation tools.
		policy = parent.Subagents.ForLaunch(profile.Kind, &relation)
	} else {
		policy = core.SubagentPolicy{Mode: core.SubagentPolicyNone}
	}
	createManagedWorktree := false
	session := core.SessionRecord{
		PublishedMirrorAtMs:       nil,
		LifecycleGenerationPinned: false,
		OracleChoice:              nil,
		NotificationsIgnored:      true,
		Project:                   parent.Project,
		TargetRuntime:             targetRuntime,
		// A child starts in its parent's placement until a placement of
		// its own replaces it.
		MachineID:    parent.MachineID,
		LaunchBase:   nil,
		LaunchBranch: nil,
		Checkout:     nil,
		Publication:  nil,
		// A child shares its parent's container, so it shares the build
		// cache that container was created with.
		BuildCache:            parent.BuildCache,
		Subagents:             &policy,
		CreateManagedWorktree: &createManagedWorktree,
		Archived:              false,
		// A child runs inside its parent's container, so it works in the
		// parent's workspace, including the legacy shared one.
		ContainerWorkspace: parent.ContainerWorkspace,
		ID:                 childID,
		WorkspaceID:        parent.WorkspaceID,
		Title:              request.TaskName,
		HarnessKind:        profile.Kind,
		LastProfile:        request.ProfileID,
		StagedAwsProfile:   nil,
		BundleID:           parent.BundleID,
		// A borrowed child works in its owner's checkout, which
		// `State::checkout` resolves; copying the path would duplicate it.
		ProjectDirectory: nil,
		ManagedWorktree:  nil,
		Review:           nil,
		// A child works in its parent's tree and gets what its parent got,
		// except a reviewer: it reads the change it is asked about, so it
		// carries no project memory, which was 99.96% of what each
		// reviewer sent to its target (two copies of the memory, #1580).
		NoProjectMemory:      parent.NoProjectMemory || reviewer,
		NoGithubEvents:       parent.NoGithubEvents,
		NoGithubCredentials:  c.Config.Github.WithholdsCredentials(parent.NoGithubCredentials || request.NoGithubCredentials),
		TargetTemplateID:     parent.TargetTemplateID,
		ResourceAllocation:   applied.ResourceAllocation,
		AdditionalMounts:     slices.Clone(applied.AdditionalMounts),
		State:                core.SessionStateProvisioning,
		Target:               target,
		NativeSessionID:      nil,
		ACPSessionTitle:      nil,
		SessionTitleOverride: &request.TaskName,
		CreatedAt:            createdAt,
		UpdatedAt:            createdAt,
		DraftInput:           "",
		LastError:            nil,
		DismissedFailure:     nil,
		FailureGeneration:    0,
		LastCheckpointError:  nil,
		Checkpoint:           nil,
	}
	ownsEnvironment := placement != nil
	if placement != nil {
		template, err := c.Config.EnsureTargetEnabled(placement.TargetID)
		if err != nil {
			return core.SubagentRecord{}, false, err
		}
		if err := RequireManagedCloneTarget(template); err != nil {
			return core.SubagentRecord{}, false, err
		}
		if !profile.Kind.SupportsDelegationTools() {
			return core.SubagentRecord{}, false, core.RefusalUnusablef(
				"%s does not support Mjolnir delegation. Choose an orchestrator profile that supports delegation.", profile.Kind.DisplayName())
		}
		if err := targets.ValidateResourceAllocation(core.ResourceAllocationKindFrom(template), placement.Allocation); err != nil {
			return core.SubagentRecord{}, false, err
		}
		session.OracleChoice = parent.OracleChoice
		session.Review = parent.Review
		session.Project = placement.Project
		session.BundleID = placement.BundleID
		session.TargetTemplateID = placement.TargetID
		runtime := core.TargetRuntimeSettingsFromTemplateWithGuardian(template, c.Config.Guardian)
		runtime.MachineFingerprint = placement.MachineFingerprint
		session.TargetRuntime = &runtime
		session.MachineID = nil
		if machine, ok := c.Config.TemplateMachineID(session.TargetTemplateID); ok {
			session.MachineID = &machine
		}
		session.ProjectDirectory = placement.Directory
		session.ResourceAllocation = placement.Allocation
		session.CreateManagedWorktree = nil
		if session.ProjectDirectory != nil {
			managed := true
			session.CreateManagedWorktree = &managed
		}
		workspace, err := core.NewContainerWorkspace(childID)
		if err != nil {
			return core.SubagentRecord{}, false, err
		}
		session.ContainerWorkspace = &workspace
		session.AdditionalMounts = session.AdditionalMounts[:0]
		session.BuildCache = nil
		session.NoGithubEvents = true
		// A standalone orchestrator opens the roots its own record now names.
		bundle, attached := session.WorkspaceRoots(session.RecordCheckout(), &c.Config)
		if words, refused := core.WorkspaceLaunchRefusal(profile.Kind, bundle, attached); refused {
			return core.SubagentRecord{}, false, core.RefusalUnusableMsg(words)
		}
	}
	site, err := session.TargetRuntime.LaunchSite(session.NoGithubCredentials)
	if err != nil {
		return core.SubagentRecord{}, false, err
	}
	if reason, refused := profile.RefusalAt(request.ProfileID, site); refused {
		return core.SubagentRecord{}, false, core.ProfileRefusal(request.ProfileID, reason)
	}
	startup, err := initialStartupDeliveries(&relation, request.FastMode)
	if err != nil {
		return core.SubagentRecord{}, false, err
	}
	var registration *sessionruntime.StartingSessionRegistration
	if manager != nil {
		registration, err = manager.RegisterStartingBlocking(childID)
		if err != nil {
			return core.SubagentRecord{}, false, err
		}
		// Rust drops a registration that was not published, which releases
		// it; Close does nothing once Publish succeeded.
		defer registration.Close()
	}
	maximum := c.Config.Subagents.MaxConcurrent
	var winner core.SubagentRecord
	var created bool
	save := func(register store.RegisterProject) (bool, error) {
		var err error
		winner, created, err = store.RegisterSubagentWithProject(
			&session, &relation, startup, reportDir, &category, ownsEnvironment,
			&maximum, request.ReplacesOracle, register,
		)
		return created, err
	}
	switch {
	case placement != nil && placement.LaunchProject != nil:
		placement.projectNoticeWords, err = admitLaunchProject(placement.LaunchProject, &session, save)
	case placement != nil && placement.Bundle != nil:
		err = recordLaunch(*placement.Bundle, &session, save)
	default:
		_, err = save(nil)
	}
	if err != nil {
		// The registration write counted the live children itself; its
		// refusal names exactly those, not what this older view remembers.
		var refusal store.SlotsFullRefusal
		if errors.As(err, &refusal) {
			return core.SubagentRecord{}, false, errors.New(slotRefusal(refusal.Live, refusal.Maximum))
		}
		return core.SubagentRecord{}, false, err
	}
	if !created {
		return winner, false, nil
	}
	if request.Placement != nil {
		request.Placement.Commit(childID)
	}
	if registration != nil {
		if err := registration.Publish(); err != nil {
			return core.SubagentRecord{}, true, err
		}
	}
	owner, err := store.SessionEnvironmentOwner(childID)
	if err != nil {
		return core.SubagentRecord{}, true, err
	}
	if owner != nil {
		c.State.EnvironmentOwners.Insert(childID, *owner)
	}
	c.State.Sessions.Insert(childID, session)
	c.State.Subagents.Insert(winner.ChildSessionID, core.SubagentMetadataFrom(&winner))
	return winner, true, nil
}

// EnsureSubagentRestartSlot applies the same slot policy as registration,
// excluding the child itself if it already holds a slot.
func (c *Controller) EnsureSubagentRestartSlot(childID string) error {
	relation, found := c.State.Subagents.Get(childID)
	if !found {
		return errors.New("child relationship no longer exists")
	}
	return c.ensureSubagentSlotAvailable(relation.ParentSessionID, relation.Kind, &childID)
}

func (c *Controller) ensureSubagentSlotAvailable(parentSessionID string, kind core.SubagentKind, starting *string) error {
	durable := core.WorkspaceDurableOf(&c.State, parentSessionID, c.Config.Subagents.MaxConcurrent, nil)
	refusal := core.SlotAvailable(&durable, kind, starting)
	if refusal == nil {
		return nil
	}
	if full, ok := refusal.(core.BorrowRefusalSlotsFull); ok {
		return errors.New(slotRefusal(liveSubagents(&c.State, full.Live), full.Maximum))
	}
	return refusal
}

// The live children a cap refusal names.
func liveSubagents(state *core.StateState, ids []string) []store.LiveSubagent {
	var live []store.LiveSubagent
	for _, id := range ids {
		session := state.Sessions.GetShared(id)
		if session == nil {
			continue
		}
		live = append(live, store.LiveSubagent{
			ChildSessionID: id,
			Title:          session.MessageName(),
			State:          store.LiveSubagentState(session),
		})
	}
	return live
}

// Older daemons registered children before saving their initial input. A
// replay of a still-provisioning registration completes that old transaction
// boundary before any worker can start. Existing groups retain their payload.
func RecoverRegisteredSubagentStartup(relation *core.SubagentRecord, fastMode bool) error {
	first, err := store.LoadStartupGroup(relation.ChildSessionID, relation.StartupGroupID())
	if err != nil {
		return err
	}
	if len(first) != 0 {
		return nil
	}
	second, err := store.LoadStartupGroup(relation.ChildSessionID, relation.RequestKey)
	if err != nil {
		return err
	}
	if len(second) != 0 {
		return nil
	}
	deliveries, err := initialStartupDeliveries(relation, fastMode)
	if err != nil {
		return err
	}
	_, err = store.EnqueueStartupDeliveries(deliveries)
	return err
}

func initialStartupDeliveries(relation *core.SubagentRecord, fastMode bool) ([]store.StartupDelivery, error) {
	groupID := relation.StartupGroupID()
	steps := store.APIFollowupSteps(groupID, store.StartFollowup{
		Model:    relation.Model,
		Effort:   relation.Effort,
		FastMode: fastMode,
		Prompt:   &relation.InitialPrompt,
	})
	return encodeStartupDeliveries(relation.ChildSessionID, &groupID, steps)
}

func encodeStartupDeliveries(sessionID string, groupID *string, steps []store.StartupStepEntry) ([]store.StartupDelivery, error) {
	deliveries := make([]store.StartupDelivery, 0, len(steps))
	for _, step := range steps {
		stepJSON, err := core.SerdeJSON(step.Step)
		if err != nil {
			return nil, err
		}
		deliveries = append(deliveries, store.StartupDelivery{
			SessionID:       sessionID,
			CommandID:       step.CommandID,
			StepJSON:        string(stepJSON),
			Phase:           "pending",
			GroupID:         groupID,
			AcceptedOrdinal: nil,
			Error:           nil,
		})
	}
	return deliveries, nil
}

// One child that holds processes on its parent's target, as a cap refusal
// names it.
// The refusal a parent model reads when it asks for one child too many: how
// many are live, the maximum, which ones they are, and how a slot frees up.
func slotRefusal(live []store.LiveSubagent, maximum int) string {
	entries := make([]string, 0, len(live))
	for _, child := range live {
		entries = append(entries, fmt.Sprintf("%s \"%s\" (%s)", core.ShortID(child.ChildSessionID), child.Title, child.State))
	}
	listed := strings.Join(entries, ", ")
	return fmt.Sprintf("this session already has %d live sub-agents and the maximum is %d. "+
		"Live sub-agents: %s. A sub-agent frees its slot when it hands back its "+
		"report (it is then parked and holds no processes until you send it input) or "+
		"when you close it. Close unneeded or failed children after reading their error; failed-start cleanup must finish before a replacement can use its slot.",
		len(live), maximum, listed)
}

// What a parent's record keeps about a child its suspend stops: the child's
// listed title, one line of its task, and whether it had handed back.
func StoppedSubagent(state *core.StateState, childSessionID string, liveness *core.Liveness) (core.StoppedSubagent, error) {
	relation := state.Subagents.GetShared(childSessionID)
	if relation == nil {
		return core.StoppedSubagent{}, fmt.Errorf("unknown sub-agent session %s", childSessionID)
	}
	title := relation.TaskName
	if session := state.Sessions.GetShared(childSessionID); session != nil {
		title = session.MessageName()
	}
	return StoppedSubagentTitled(childSessionID, title, liveness)
}

// StoppedSubagent for a child the caller's snapshot does not hold: the title
// comes from the child's durable record.
func StoppedSubagentTitled(childSessionID string, title string, liveness *core.Liveness) (core.StoppedSubagent, error) {
	report, err := store.LoadSubagentReport(childSessionID)
	if err != nil {
		return core.StoppedSubagent{}, err
	}
	launch, err := store.LoadSubagent(childSessionID)
	if err != nil {
		return core.StoppedSubagent{}, err
	}
	if launch == nil {
		return core.StoppedSubagent{}, errors.New("sub-agent launch record is missing")
	}
	var task *string
	if summary, ok := core.TaskSummary(launch.InitialPrompt, report.ReportDir); ok {
		task = &summary
	}
	handedBack, err := store.SubagentHasHandedBack(childSessionID, liveness)
	if err != nil {
		return core.StoppedSubagent{}, err
	}
	return core.StoppedSubagent{
		ChildSessionID: childSessionID,
		Title:          title,
		Task:           task,
		HandedBack:     handedBack,
	}, nil
}

func siblingPath(path string, parentID string, childID string) (string, error) {
	if !pathEndsWith(path, parentID) {
		return "", errors.New("parent target path does not end in its session id")
	}
	parent, ok := core.HostPathParent(path)
	if !ok {
		return "", errors.New("parent target path has no parent")
	}
	return core.Join(parent, childID), nil
}

func borrowedLocator(target core.TargetLocator, parentID string, childID string) (core.TargetLocator, error) {
	// The container owner a borrowing child keeps, even when the direct
	// parent also borrows the container.
	owner := func(borrowedFrom *string) *string {
		if borrowedFrom != nil {
			return borrowedFrom
		}
		return &parentID
	}
	switch target := target.(type) {
	case core.TargetLocatorLocalBare:
		root, err := siblingPath(target.WorkerRoot, parentID, childID)
		if err != nil {
			return nil, err
		}
		return core.TargetLocatorLocalBare{WorkerRoot: root}, nil
	case core.TargetLocatorSshHostBare:
		return core.TargetLocatorSshHostBare{Host: target.Host, DataRoot: target.DataRoot}, nil
	case core.TargetLocatorSshBare:
		return core.TargetLocatorSshBare{Host: target.Host, Workspace: target.Workspace, WorkerID: &childID}, nil
	// A container child runs its own worker inside the parent's container
	// and preserves its original owner even when the direct parent also
	// borrows it. Cleanup and whole-target operations stay with that owner.
	case core.TargetLocatorLocalPodman:
		return core.TargetLocatorLocalPodman{
			ContainerID:      target.ContainerID,
			WorkspaceStorage: target.WorkspaceStorage,
			BorrowedFrom:     owner(target.BorrowedFrom),
		}, nil
	case core.TargetLocatorLocalDocker:
		return core.TargetLocatorLocalDocker{ContainerID: target.ContainerID, BorrowedFrom: owner(target.BorrowedFrom)}, nil
	case core.TargetLocatorAppleContainer:
		return core.TargetLocatorAppleContainer{ContainerID: target.ContainerID, BorrowedFrom: owner(target.BorrowedFrom)}, nil
	case core.TargetLocatorSshPodman:
		return core.TargetLocatorSshPodman{
			Host:             target.Host,
			ContainerID:      target.ContainerID,
			WorkspaceStorage: target.WorkspaceStorage,
			BorrowedFrom:     owner(target.BorrowedFrom),
		}, nil
	case core.TargetLocatorSshDocker:
		return core.TargetLocatorSshDocker{Host: target.Host, ContainerID: target.ContainerID, BorrowedFrom: owner(target.BorrowedFrom)}, nil
	case core.TargetLocatorSshAppleContainer:
		return core.TargetLocatorSshAppleContainer{Host: target.Host, ContainerID: target.ContainerID, BorrowedFrom: owner(target.BorrowedFrom)}, nil
	case core.TargetLocatorSshNitro:
		return core.TargetLocatorSshNitro{Host: target.Host, ContainerID: target.ContainerID, BorrowedFrom: owner(target.BorrowedFrom)}, nil
	// EC2 children keep the parent's locator unchanged, as they did before
	// container borrowing was recorded.
	case core.TargetLocatorAwsEc2:
		return target, nil
	}
	return nil, fmt.Errorf("unknown target locator %T", target)
}

// Whether a child can be given the `handback` tool: it can whenever its
// harness receives Mjolnir's delegation tools. Other harnesses keep reporting
// through their last message.
func childGetsHandbackTool(harness core.HarnessKind) bool {
	return harness.SupportsDelegationTools()
}

// A parent may delegate to Mjolnir children only if its own stored choice
// says so; historical records without a policy use native delegation. A parent
// using its harness's native delegation never received the Mjolnir tools, so
// a request from it is stale.
func ensureParentMayDelegate(parent *core.SessionRecord, orchestrator bool) error {
	if !parent.Subagents.AllowsSpawn(orchestrator) {
		if orchestrator {
			return errors.New("orchestrators are not enabled for this session")
		}
		return errors.New("this session does not allow Mjolnir sub-agents")
	}
	return nil
}

// Where a parent's children keep their report directories, before the target
// resolves it, and the repository whose `info/exclude` must list it.
func subagentReportRoot(parent *core.SessionRecord, backend *core.TargetsTargetLocator, checkout core.Checkout) (string, *string) {
	if project, ok := checkout.ProjectDirectory(); ok {
		if _, windows := targets.WindowsTargetOf(backend); windows {
			return core.JoinForSSH(core.SshHostOsWindows, project, core.ProjectReportRootDir), &project
		}
		project = strings.TrimRight(project, "/")
		return fmt.Sprintf("%s/%s", project, core.ProjectReportRootDir), &project
	}
	workspace := targets.WorkspaceRoot(backend, parent.ContainerWorkspace, parent.ID)
	if _, windows := targets.WindowsTargetOf(backend); windows {
		return core.JoinForSSH(core.SshHostOsWindows, workspace, core.ReportRootDir), nil
	}
	return fmt.Sprintf("%s/%s", strings.TrimRight(workspace, "/"), core.ReportRootDir), nil
}
