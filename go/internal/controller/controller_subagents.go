// Port of mj-controller/src/controller/subagents.rs.

// Registration and ownership rules for child sessions on a parent's target.

package controller

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

type OrchestratorPlacement struct {
	TargetID   string
	BundleID   string
	Project    *core.ProjectBundleSnapshot
	Directory  *string
	Allocation core.SessionResourceAllocation
}

// Creates a report directory on a target and prints its absolute path.
//
// `$1` is the directory, which may be relative to the login home the way an
// SSH or EC2 workspace is. `$2`, when not empty, is a repository whose
// `info/exclude` must list [`mj_core::subagent::PROJECT_REPORT_ROOT_DIR`], so a
// report root inside a bare project never shows in `git status`. A directory
// that is not a repository has no status to keep clean. The absolute path is
// what the parent and child are told, because neither runs in the login home.
const prepareReportDirScript = `set -eu
cd
mkdir -p -- "$1"
if [ -n "$2" ] && exclude=$(git -C "$2" rev-parse --git-path info/exclude 2>/dev/null); then
  case "$exclude" in /*) ;; *) exclude="$2/$exclude" ;; esac
  line="/$3/"
  if ! grep -qxF -- "$line" "$exclude" 2>/dev/null; then
    mkdir -p -- "$(dirname -- "$exclude")"
    if [ -s "$exclude" ] && [ -n "$(tail -c 1 -- "$exclude")" ]; then
      printf '
' >> "$exclude"
    fi
    printf '%s
' "$line" >> "$exclude"
  fi
fi
cd -- "$1"
pwd -P
`

// The argv that runs [`PREPARE_REPORT_DIR_SCRIPT`] for `directory`, adding
// the exclude line to `exclude_in` when given.
func prepareReportDirArgv(directory string, excludeIn *string) []string {
	exclude := ""
	if excludeIn != nil {
		exclude = *excludeIn
	}
	return []string{
		"sh",
		"-c",
		prepareReportDirScript,
		"sh",
		directory,
		exclude,
		core.ProjectReportRootDir,
	}
}

// Run [`PREPARE_REPORT_DIR_SCRIPT`] on `backend` and return the absolute
// directory it printed.
func prepareReportDir(executor core.CommandExecutor, backend *core.TargetsTargetLocator, sessionID string, directory string, excludeIn *string) (string, error) {
	if windows, ok := targets.WindowsTargetOf(backend); ok {
		if windows.Local() {
			return core.PrepareSubagentReportDirectory(directory, excludeIn)
		}
		runner, err := workerstaging.NewPinnedWindowsStoreRunnerReadOnly(executor, backend)
		if err != nil {
			return "", err
		}
		args := []string{"ensure-directory", "--path", core.TextForSSH(core.SshHostOsWindows, directory), "--print-absolute"}
		if excludeIn != nil {
			args = append(args, "--exclude-in", core.TextForSSH(core.SshHostOsWindows, *excludeIn))
		}
		output, err := runner.Run(args)
		if err != nil {
			return "", fmt.Errorf("create the sub-agent report directory: %w", err)
		}
		if output.Status != 0 {
			return "", fmt.Errorf("create the sub-agent report directory: %s", strings.TrimSpace(string(output.Stderr)))
		}
		text, err := stringFromUTF8(output.Stdout)
		if err != nil {
			return "", fmt.Errorf("the sub-agent report directory is not UTF-8: %w", err)
		}
		absolute := strings.TrimRight(text, "\r\n")
		if absolute == "" {
			return "", errors.New("the target did not report a sub-agent report directory")
		}
		return absolute, nil
	}
	command, err := core.CommandOnLocator(
		core.SshTrafficClassControl,
		backend,
		sessionID,
		prepareReportDirArgv(directory, excludeIn),
		"create the sub-agent report directory",
	)
	if err != nil {
		return "", err
	}
	output, err := targets.ExecuteChecked(executor, command)
	if err != nil {
		return "", err
	}
	text, err := stringFromUTF8(output.Stdout)
	if err != nil {
		return "", fmt.Errorf("the sub-agent report directory is not UTF-8: %w", err)
	}
	absolute := strings.TrimRight(text, "\n")
	if !strings.HasPrefix(absolute, "/") {
		return "", fmt.Errorf("the target did not report an absolute sub-agent report directory: %s", core.RustDebugString(absolute))
	}
	return absolute, nil
}

const removeReportDirsScript = `set -eu
cd
root=$1
shift
case "$root" in /*) ;; *) root="$(pwd -P)/$root" ;; esac
if [ -L "$root" ]; then echo 'refusing a symlinked report root' >&2; exit 1; fi
case "$root" in
*/.mj/agents)
    if [ -L "${root%/agents}" ]; then echo 'refusing a symlinked report root' >&2; exit 1; fi ;;
esac
[ -e "$root" ] || exit 0
cd -- "$root"
status=0
for child do
    case "$child" in ''|*[!0123456789abcdefABCDEF]*) echo 'invalid report child id' >&2; exit 1;; esac
    rm -rf -- "$child" || status=1
done
# A shared bare-project root survives while anyone else's reports remain.
name=${root##*/}
cd ..
remaining=$(ls -A -- "$name")
if [ -z "$remaining" ]; then
    rmdir -- "$name"
fi
exit "$status"
`

// A pre-close snapshot survives the cascade deleting the children's rows.
type subagentReportCleanup struct {
	backend   core.TargetsTargetLocator
	sessionID string
	root      string
	childIDs  []string
}

func (s *subagentReportCleanup) execute(executor core.CommandExecutor) error {
	if err := validateReportRoot(s.root); err != nil {
		return err
	}
	for _, child := range s.childIDs {
		if child == "" || !isASCIIHexDigits(child) {
			return fmt.Errorf("invalid sub-agent report child id %s", core.RustDebugString(child))
		}
	}
	argv := []string{
		"sh",
		"-c",
		removeReportDirsScript,
		"mj-remove-reports",
		s.root,
	}
	argv = append(argv, s.childIDs...)
	command, err := core.CommandOnLocator(
		core.SshTrafficClassControl,
		&s.backend,
		s.sessionID,
		argv,
		"remove sub-agent report directories",
	)
	if err != nil {
		return err
	}
	_, err = targets.ExecuteChecked(executor, command)
	return err
}

// Rust: `byte.is_ascii_hexdigit()` for every byte.
func isASCIIHexDigits(text string) bool {
	for i := 0; i < len(text); i++ {
		byteValue := text[i]
		if !(byteValue >= '0' && byteValue <= '9' || byteValue >= 'a' && byteValue <= 'f' || byteValue >= 'A' && byteValue <= 'F') {
			return false
		}
	}
	return true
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
	for _, report := range reports {
		childID, directory := report.V0, report.V1
		if name, ok := core.HostPathFileName(directory); !ok || name != childID {
			return errors.New("environment report path does not name its child")
		}
		root, ok := core.HostPathParent(directory)
		if !ok {
			return errors.New("environment report root is unavailable")
		}
		cleanup := subagentReportCleanup{
			backend:   *backend,
			sessionID: sessionID,
			root:      root,
			childIDs:  []string{childID},
		}
		if err := cleanup.execute(executor); err != nil {
			return err
		}
	}
	return nil
}

func validateReportRoot(root string) error {
	if !pathEndsWith(root, core.ReportRootDir) && !pathEndsWith(root, core.ProjectReportRootDir) {
		return fmt.Errorf("invalid sub-agent report root %s", core.RustDebugString(root))
	}
	for _, component := range core.PathComponents(root) {
		if component == ".." || component == "." {
			return fmt.Errorf("sub-agent report root contains traversal: %s", core.RustDebugString(root))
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
	if err := core.RequireChildReportTarget(backend.HostOS()); err != nil {
		return "", err
	}
	checkout, err := c.State.Checkout(parentSessionID)
	if err != nil {
		return "", err
	}
	root, excludeIn := subagentReportRoot(parent, &backend, checkout)
	return prepareReportDir(executor, &backend, parentSessionID, root, excludeIn)
}

// RequireChildReportSession checks the placement that a wake will use.
func (c *Controller) RequireChildReportSession(sessionID string) error {
	session := c.State.Sessions.GetShared(sessionID)
	if session == nil {
		return fmt.Errorf("unknown session %s", sessionID)
	}
	if session.Target == nil {
		template, err := c.Config.EnsureTargetEnabled(session.TargetTemplateID)
		if err != nil {
			return err
		}
		return core.RequireChildReportTarget(template.HostOS())
	}
	backend, err := targets.BackendLocator(session.Target, session, &c.Config)
	if err != nil {
		return err
	}
	return core.RequireChildReportTarget(backend.HostOS())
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
	return c.registerSubagentInner(request, nil, nil)
}

// Register managed launches before the committed relation becomes addressable.
func (c *Controller) RegisterSubagentWithManager(request sessiontypes.RegisterSubagentRequest, manager *sessionruntime.SessionManagerControl) (core.SubagentRecord, error) {
	return c.registerSubagentInner(request, nil, manager)
}

func (c *Controller) RegisterOrchestratorWithManager(request sessiontypes.RegisterSubagentRequest, placement OrchestratorPlacement, manager *sessionruntime.SessionManagerControl) (core.SubagentRecord, error) {
	if !request.Orchestrator {
		return core.SubagentRecord{}, errors.New("owning child must be an orchestrator")
	}
	return c.registerSubagentInner(request, &placement, manager)
}

func (c *Controller) registerSubagentInner(request sessiontypes.RegisterSubagentRequest, placement *OrchestratorPlacement, manager *sessionruntime.SessionManagerControl) (core.SubagentRecord, error) {
	requestKey := request.Kind.RequestKey(request.RequestKey)
	reviewer := request.Kind == core.SubagentKindReviewer
	oracle := request.Kind == core.SubagentKindOracle
	existing, err := store.LookupSubagentRequest(request.ParentSessionID, requestKey)
	if err != nil {
		return core.SubagentRecord{}, err
	}
	if existing != nil {
		return *existing, nil
	}
	if strings.TrimSpace(request.RequestKey) == "" {
		return core.SubagentRecord{}, errors.New("sub-agent request key cannot be empty")
	}
	if strings.TrimSpace(request.TaskName) == "" {
		return core.SubagentRecord{}, errors.New("sub-agent task name cannot be empty")
	}
	if strings.TrimSpace(request.InitialPrompt) == "" {
		return core.SubagentRecord{}, errors.New("sub-agent instructions cannot be empty")
	}
	parentRecord := c.State.Sessions.GetShared(request.ParentSessionID)
	if parentRecord == nil {
		return core.SubagentRecord{}, fmt.Errorf("unknown parent session %s", request.ParentSessionID)
	}
	parent := *parentRecord
	// Every top-level session has the message-only server that carries
	// ask_oracle, so the oracle does not depend on delegation.
	if !(reviewer || oracle || parent.HarnessKind.SupportsDelegationTools()) {
		return core.SubagentRecord{}, fmt.Errorf("%s sessions cannot spawn Mjolnir sub-agents", parent.HarnessKind.DisplayName())
	}
	if !reviewer && !oracle {
		if err := ensureParentMayDelegate(&parent); err != nil {
			return core.SubagentRecord{}, err
		}
	}
	if refusal := core.AdmitParentSnapshot(parent.State, parent.Target != nil); refusal != nil {
		return core.SubagentRecord{}, refusal
	}
	parentSubagent, err := store.LoadSubagent(parent.ID)
	if err != nil {
		return core.SubagentRecord{}, err
	}
	if err := core.ValidateSubagentParent(
		parentSubagent,
		ownsEnvironmentKnown(&c.State, parent.ID),
		request.Kind,
		request.Orchestrator,
	); err != nil {
		return core.SubagentRecord{}, err
	}
	if request.Orchestrator {
		if parent.Subagents == nil || !parent.Subagents.OrchestratorsEnabled() {
			return core.SubagentRecord{}, errors.New("orchestrators are not enabled for this session")
		}
	}
	if !reviewer || request.ReportRoot != nil {
		if placement != nil {
			template, err := c.Config.EnsureTargetEnabled(placement.TargetID)
			if err != nil {
				return core.SubagentRecord{}, err
			}
			if err := core.RequireChildReportTarget(template.HostOS()); err != nil {
				return core.SubagentRecord{}, err
			}
		} else if err := c.RequireChildReportSession(parent.ID); err != nil {
			return core.SubagentRecord{}, err
		}
	}
	profile, ok := c.Config.EnabledProfile(request.ProfileID)
	if !ok {
		return core.SubagentRecord{}, fmt.Errorf("sub-agent profile %s is unavailable", core.RustDebugString(request.ProfileID))
	}
	if err := profile.EnsureReady(request.ProfileID); err != nil {
		return core.SubagentRecord{}, err
	}
	if placement == nil && profile.Kind == core.HarnessKindMuse {
		multipleRoots := len(core.AppliedContainerSettingsOf(&parent).AdditionalMounts) != 0
		if !multipleRoots {
			checkout, err := c.State.Checkout(parent.ID)
			if err != nil {
				return core.SubagentRecord{}, err
			}
			_, hasProjectDirectory := checkout.ProjectDirectory()
			if bundle := parent.ProjectBundle(&c.Config); !hasProjectDirectory && bundle != nil && len(bundle.Repositories) > 1 {
				multipleRoots = true
			}
		}
		if multipleRoots {
			return core.SubagentRecord{}, fmt.Errorf("%s ACP supports one workspace root; this parent exposes multiple roots", profile.Kind.DisplayName())
		}
	}
	childID, err := core.NewSessionID()
	if err != nil {
		return core.SubagentRecord{}, err
	}
	var target core.TargetLocator
	if placement == nil {
		target, err = borrowedLocator(parent.Target, parent.ID, childID)
		if err != nil {
			return core.SubagentRecord{}, err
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
			return core.SubagentRecord{}, err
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
		NoGithubCredentials:  parent.NoGithubCredentials || request.NoGithubCredentials || !c.Config.Github.SessionCredentials,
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
			return core.SubagentRecord{}, err
		}
		if !profile.Kind.SupportsDelegationTools() {
			return core.SubagentRecord{}, errors.New("orchestrator profile must support delegation")
		}
		if profile.Kind == core.HarnessKindMuse && len(placement.Project.Bundle.Repositories) > 1 {
			return core.SubagentRecord{}, errors.New("Muse ACP supports one workspace root. Use a single-repository project")
		}
		if err := targets.ValidateResourceAllocation(core.ResourceAllocationKindFrom(template), placement.Allocation); err != nil {
			return core.SubagentRecord{}, err
		}
		session.OracleChoice = parent.OracleChoice
		session.Review = parent.Review
		session.Project = placement.Project
		session.BundleID = placement.BundleID
		session.TargetTemplateID = placement.TargetID
		runtime := core.TargetRuntimeSettingsFromTemplateWithGuardian(template, c.Config.Guardian)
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
			return core.SubagentRecord{}, err
		}
		session.ContainerWorkspace = &workspace
		session.AdditionalMounts = session.AdditionalMounts[:0]
		session.BuildCache = nil
		session.NoGithubEvents = true
	}
	startup, err := initialStartupDeliveries(&relation, request.FastMode)
	if err != nil {
		return core.SubagentRecord{}, err
	}
	var registration *sessionruntime.StartingSessionRegistration
	if manager != nil {
		registration, err = manager.RegisterStartingBlocking(childID)
		if err != nil {
			return core.SubagentRecord{}, err
		}
		// Rust drops a registration that was not published, which releases
		// it; Close does nothing once Publish succeeded.
		defer registration.Close()
	}
	maximum := c.Config.Subagents.MaxConcurrent
	if err := store.RegisterSubagentWithStartupAdmitted(
		&session,
		&relation,
		startup,
		reportDir,
		&category,
		ownsEnvironment,
		&maximum,
	); err != nil {
		// The registration write counted the live children itself; its
		// refusal names exactly those, not what this older view remembers.
		var refusal store.SlotsFullRefusal
		if errors.As(err, &refusal) {
			return core.SubagentRecord{}, errors.New(slotRefusal(refusal.Live, refusal.Maximum))
		}
		return core.SubagentRecord{}, err
	}
	if registration != nil {
		if err := registration.Publish(); err != nil {
			return core.SubagentRecord{}, err
		}
	}
	owner, err := store.SessionEnvironmentOwner(childID)
	if err != nil {
		return core.SubagentRecord{}, err
	}
	if owner != nil {
		c.State.EnvironmentOwners.Insert(childID, *owner)
	}
	c.State.Sessions.Insert(childID, session)
	c.State.Subagents.Insert(relation.ChildSessionID, core.SubagentMetadataFrom(&relation))
	return relation, nil
}

// Count workers borrowing the owner's environment and each live
// orchestrator owning a separate environment directly under that owner.
// A parked worker holds no slot. Skip the child being restarted.
func (c *Controller) EnsureSubagentSlotAvailable(parentSessionID string, starting *string) error {
	return ensureSubagentSlotAvailable(&c.State, parentSessionID, starting, c.Config.Subagents.MaxConcurrent)
}

func ensureSubagentSlotAvailable(state *core.StateState, parentSessionID string, starting *string, maximum int) error {
	durable := core.WorkspaceDurableOf(state, parentSessionID, maximum, nil)
	refusal := core.SlotAvailable(&durable, core.SubagentKindWorker, starting)
	if refusal == nil {
		return nil
	}
	if full, ok := refusal.(core.BorrowRefusalSlotsFull); ok {
		return errors.New(slotRefusal(liveSubagents(state, full.Live), full.Maximum))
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
	deliveries := make([]store.StartupDelivery, 0, len(steps))
	for _, step := range steps {
		stepJSON, err := core.SerdeJSON(step.Step)
		if err != nil {
			return nil, err
		}
		group := groupID
		deliveries = append(deliveries, store.StartupDelivery{
			SessionID:       relation.ChildSessionID,
			CommandID:       step.CommandID,
			StepJSON:        string(stepJSON),
			Phase:           "pending",
			GroupID:         &group,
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
func ensureParentMayDelegate(parent *core.SessionRecord) error {
	if parent.Subagents == nil || !parent.Subagents.UsesMjolnir() {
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
