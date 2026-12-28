// Port of mj-tui/src/go.rs.

// The optional fast-start workflow. All IO remains in the CLI supervisor.

package tui

import (
	"fmt"
	"slices"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

const simpleTargetID = "localhost"

// GoMode is the fast-start workflow's state for one workspace.
type GoMode struct {
	WorkspaceID   *string
	LastSessionID *string
	Directory     string
	Recipe        *core.GoRecipe
	SaveAsDefault bool
	// Simple: `mj simple` fixes the target, checkout, review, and key
	// prefix. The startup state machine uses this marker rather than
	// inferring those invariants from a recipe that a normal `mj go` user
	// may edit.
	Simple bool
}

// RememberedGoLaunch is what RememberGoLaunch hands the host to save: the
// directory the recipe belongs to, the recipe, and whether it becomes the
// default.
type RememberedGoLaunch struct {
	Directory     string
	Recipe        core.GoRecipe
	SaveAsDefault bool
}

// SetLaunchProjectDirectory records the repository mj was started in, so a
// new local session starts with it as its project directory.
func (d *DashboardState) SetLaunchProjectDirectory(directory *string) {
	d.launchProjectDirectory = directory
}

func (d *DashboardState) RegisterGoWorkspaces(modes []GoMode) {
	for _, mode := range modes {
		if mode.WorkspaceID == nil {
			continue
		}
		if d.goWorkspaces == nil {
			d.goWorkspaces = map[string]GoMode{}
		}
		d.goWorkspaces[*mode.WorkspaceID] = mode
	}
}

func (d *DashboardState) switchGoWorkspace(workspaceID *string) {
	if mode := d.goMode; mode != nil && mode.WorkspaceID != nil {
		mode.LastSessionID = nil
		if selected, ok := d.SelectedSessionID(); ok {
			mode.LastSessionID = &selected
		}
		if d.goWorkspaces == nil {
			d.goWorkspaces = map[string]GoMode{}
		}
		d.goWorkspaces[*mode.WorkspaceID] = *mode
	}
	d.goMode = nil
	if workspaceID != nil {
		if mode, ok := d.goWorkspaces[*workspaceID]; ok {
			d.goMode = &mode
		}
	}
}

// SetGoContext records where a session's checkout is and on which branch
// (First and Second), or why that could not be read.
func (d *DashboardState) SetGoContext(sessionID string, result client.DaemonResult[wiretypes.DaemonPair[string, string]]) {
	if d.goContexts == nil {
		d.goContexts = map[string]client.DaemonResult[wiretypes.DaemonPair[string, string]]{}
	}
	d.goContexts[sessionID] = result
}

// BeginGo starts the fast-start workflow. startup is the session the daemon
// chose for this workspace (DaemonClient.GoStartupSession): the remembered
// one while it is still eligible, otherwise the newest.
func (d *DashboardState) BeginGo(mode GoMode, setup bool, startup *core.SessionRecord) DashboardAction {
	if mode.Simple {
		d.simpleMode = true
		d.prefixPending = false
		d.keybinds = core.SimpleKeybinds()
	}
	needsRemotePath := false
	if recipe := mode.Recipe; recipe != nil {
		if target, ok := d.config.Get().Targets[recipe.TargetID]; ok {
			_, sshBare := target.(core.TargetTemplateSshBare)
			needsRemotePath = sshBare && recipe.ProjectDirectory == nil
		}
	}
	d.goMode = &mode
	d.FocusPrompt()
	if d.simpleMode {
		if startup != nil && !goSimpleStartupEligible(startup) {
			startup = nil
		}
		if startup != nil {
			sessionID := startup.ID
			d.SelectActiveSession(sessionID)
			return d.openSelectedSession()
		}
		if d.goMode != nil && d.goMode.Recipe != nil {
			return d.goLaunch(d.goMode)
		}
		d.SetFailureNotice(l10n.T("Simple mode has no launch recipe; run `mj simple` again."))
		return DashboardActionNone{}
	}
	switch {
	case setup || needsRemotePath:
		return d.changeGoSetup()
	case startup != nil:
		sessionID := startup.ID
		if startup.State == core.SessionStateStopped {
			// The host fetched the stopped record and its verdict on demand.
			return d.BeginResumeFor(sessionID)
		}
		d.SelectActiveSession(sessionID)
		return d.openSelectedSession()
	default:
		return d.beginNew()
	}
}

// goLaunch is the launch of mode's recipe, fixed to the workspace and mode
// it begins in. mode.Recipe must be set.
func (d *DashboardState) goLaunch(mode *GoMode) DashboardActionGoLaunch {
	workspaceID, _ := d.ActiveWorkspaceID()
	return DashboardActionGoLaunch{
		WorkspaceID: workspaceID,
		Directory:   mode.Directory,
		Simple:      mode.Simple,
		Recipe:      *mode.Recipe,
	}
}

// goSimpleStartupEligible says whether simple mode may reopen startup: a
// live local session that is never reviewed, in its own worktree or in a
// folder that had no Git commit to give it one.
func goSimpleStartupEligible(session *core.SessionRecord) bool {
	if !session.State.IsActive() || session.TargetTemplateID != simpleTargetID {
		return false
	}
	ownWorktree := session.CreateManagedWorktree != nil && *session.CreateManagedWorktree
	if !ownWorktree && (session.Project == nil || !session.Project.PrimaryIsPlainDirectory()) {
		return false
	}
	if session.Review == nil {
		return false
	}
	_, off := (*session.Review).(core.SessionReviewOff)
	return off
}

func (d *DashboardState) GoConversationTitle(sessionID string) string {
	session := d.state.Get().Sessions.GetShared(sessionID)
	if session == nil {
		return l10n.T("Conversation")
	}
	if session.HasGivenName() {
		return session.ListedTitle()
	}
	sessions := []*core.SessionRecord{}
	for _, other := range d.state.Get().Sessions.All() {
		if other.WorkspaceID == session.WorkspaceID {
			sessions = append(sessions, other)
		}
	}
	slices.SortStableFunc(sessions, func(a, b *core.SessionRecord) int { return a.CompareByCreation(b) })
	number := max(slices.IndexFunc(sessions, func(other *core.SessionRecord) bool { return other.ID == sessionID }), 0) + 1
	return l10n.F("Conversation %d", number)
}

func (d *DashboardState) GoMode() *GoMode {
	return d.goMode
}

func (d *DashboardState) SimpleMode() bool {
	return d.simpleMode
}

func (d *DashboardState) changeGoSetup() DashboardAction {
	action := d.beginNewWizard()
	mode := d.goMode
	if mode == nil {
		return action
	}
	// The recipe's choices apply where they are still offered; anything
	// else keeps the wizard's own default.
	var recipeProfile, recipeTarget *string
	var revealProvider core.QuotaProvider
	if recipe := mode.Recipe; recipe != nil {
		if d.profileOffered(recipe.ProfileID) {
			recipeProfile = &recipe.ProfileID
			revealProvider = newWizardProviderForProfile(d, recipe.ProfileID)
		}
		if d.targetOffered(recipe.TargetID) {
			recipeTarget = &recipe.TargetID
		}
	}
	if wizard, ok := d.mode.(ModeNew); ok {
		// The local source is explicit. A remote bare path is requested
		// separately after target selection, never guessed from this path.
		wizard.projectDirectory = chat.PathInputFromValue(mode.Directory)
		if recipe := mode.Recipe; recipe != nil {
			if recipeProfile != nil {
				wizard.setProfileChoice(profileChoiceProfile(*recipeProfile))
			}
			if recipeTarget != nil {
				wizard.target = *recipeTarget
				// The size was chosen for that target.
				wizard.resourceAllocation = recipe.ResourceAllocation
			}
			wizard.createManagedWorktree = recipe.CreateManagedWorktree != nil && *recipe.CreateManagedWorktree
			wizard.mounts.mounts = slices.Clone(recipe.AdditionalMounts)
			if revealProvider != nil {
				if wizard.expandedProviders == nil {
					wizard.expandedProviders = map[core.QuotaProvider]struct{}{}
				}
				wizard.expandedProviders[revealProvider] = struct{}{}
			}
		}
	}
	return action
}

// localProjectPreview uses only an unambiguous path already in the dashboard
// config. Git identity and any alias resolution belong to registration.
func localProjectPreview(config *core.Config, directory string) string {
	match := ""
	for id, bundle := range config.Bundles {
		if len(bundle.Repositories) != 1 {
			continue
		}
		if local := bundle.Repositories[0].Local; local != nil && *local == directory {
			if match != "" {
				return ""
			}
			match = id
		}
	}
	return match
}

// GoLaunchAction uses the launch's original folder even when preparation
// completes after a workspace switch. A resolved bare recipe already names
// the target path. An isolated recipe can leave the project implicit.
func (d *DashboardState) GoLaunchAction(launch DashboardActionGoLaunch) DashboardAction {
	recipe := launch.Recipe
	// Normalize explicit choices from old recipes and let admission resolve
	// omission.
	var subagents *core.SubagentPolicy
	if recipe.Subagents != nil {
		policy := *recipe.Subagents
		if profile, ok := d.config.Get().Profiles[recipe.ProfileID]; ok {
			policy = recipe.Subagents.AsChoiceFor(profile.Kind)
		}
		subagents = &policy
	}
	bundleID := ""
	if recipe.BundleID != nil {
		bundleID = *recipe.BundleID
	} else if recipe.ProjectDirectory != nil {
		bundleID = core.RawProjectContextID(*recipe.ProjectDirectory)
	} else {
		recipe.ProjectDirectory = &launch.Directory
	}
	var review *core.SessionReview
	if launch.Simple {
		var off core.SessionReview = core.SessionReviewOff{}
		review = &off
	}
	return DashboardActionCreateSession{
		RememberContainerSize: false,
		WorkspaceID:           launch.WorkspaceID,
		ProfileID:             recipe.ProfileID,
		Provider:              nil,
		TargetTemplateID:      recipe.TargetID,
		BundleID:              bundleID,
		ProjectDirectory:      recipe.ProjectDirectory,
		CreateManagedWorktree: recipe.CreateManagedWorktree,
		Subagents:             subagents,
		OracleChoice:          nil,
		Review:                review,
		AdditionalMounts:      recipe.AdditionalMounts,
		ResourceAllocation:    recipe.ResourceAllocation,
		Carried:               CarriedLaunchSettings{},

		// Registration decides from its own reading of the folder.
		ManagedWorktreeWhenAvailable: launch.Simple,
	}
}

// RememberGoLaunch records a launch's settings as its workspace's fast-start
// recipe and returns what the host should save, or nil when the launch is
// not one to remember.
func (d *DashboardState) RememberGoLaunch(action DashboardAction) *RememberedGoLaunch {
	create, ok := action.(DashboardActionCreateSession)
	if !ok {
		return nil
	}
	mode := d.goMode
	if mode == nil || mode.WorkspaceID == nil || *mode.WorkspaceID != create.WorkspaceID {
		saved, ok := d.goWorkspaces[create.WorkspaceID]
		if !ok {
			return nil
		}
		mode = &saved
	}
	if mode.Simple {
		// The launch's workspace decides, not the dashboard: `mj simple`
		// fixes its recipe, which is not the folder's `mj go` recipe.
		return nil
	}
	if create.ProfileID == "" {
		// Fast-start recipes store a concrete profile id; do not overwrite
		// them with an empty id from Auto or provider-balanced launches.
		return nil
	}
	var bundleID *string
	if create.ProjectDirectory == nil {
		id := create.BundleID
		bundleID = &id
	}
	directory := create.ProjectDirectory
	if create.BundleID == "" {
		// The workspace supplies the folder. It is not a remote bare path.
		directory = nil
	}
	recipe := core.GoRecipe{
		ProfileID:             create.ProfileID,
		TargetID:              create.TargetTemplateID,
		BundleID:              bundleID,
		ProjectDirectory:      directory,
		CreateManagedWorktree: create.CreateManagedWorktree,
		Subagents:             create.Subagents,
		AdditionalMounts:      slices.Clone(create.AdditionalMounts),
		ResourceAllocation:    create.ResourceAllocation,
	}
	stored := recipe
	mode.Recipe = &stored
	if mode != d.goMode {
		d.goWorkspaces[create.WorkspaceID] = *mode
	}
	return &RememberedGoLaunch{Directory: mode.Directory, Recipe: recipe, SaveAsDefault: mode.SaveAsDefault}
}

func (d *DashboardState) goContext() []string {
	mode := d.goMode
	if mode == nil {
		return []string{}
	}
	lines := []string{
		core.GoPreferencesDirectoryLabel(mode.Directory),
		l10n.F("Source: %s", mode.Directory),
	}
	if session := d.selectedSession(); session != nil {
		lines[0] = fmt.Sprintf("%s · %s · %s", lines[0], session.LastProfile, session.TargetTemplateID)
		sharing := l10n.T("isolated checkout")
		if checkout, err := d.state.Get().Checkout(session.ID); err == nil {
			switch checkout.(type) {
			case core.CheckoutManagedWorktree:
				sharing = l10n.T("separate checkout")
			case core.CheckoutAttached, core.CheckoutBorrowed:
				sharing = l10n.T("shared folder")
			case core.CheckoutManagedWorkspace:
				sharing = l10n.T("isolated checkout")
			}
		}
		switch context, ok := d.goContexts[session.ID]; {
		case ok && context.Err == nil:
			lines = append(lines, l10n.F("Working: %s · branch: %s · %s", context.Ok.First, context.Ok.Second, sharing))
		case ok:
			lines = append(lines, l10n.F("Working location unavailable: %s", *context.Err))
		default:
			lines = append(lines, l10n.F("Checking working location… · %s", sharing))
		}
		// The recorded project, read when the session was registered, so it
		// stays true after a later first commit.
		if reason, plain := session.Project.PrimaryPlainDirectory(); plain {
			lines = append(lines, plainDirectoryHeader(reason))
			if mode.Simple {
				lines = append(lines, plainDirectoryHint(reason))
			}
		}
	} else if recipe := mode.Recipe; recipe != nil {
		lines[0] = fmt.Sprintf("%s · %s · %s", lines[0], recipe.ProfileID, recipe.TargetID)
	}
	return lines
}

func plainDirectoryHeader(reason core.PlainDirectoryReason) string {
	switch reason {
	case core.PlainDirectoryNoRepository:
		return l10n.T("This conversation edits the folder directly: Mjolnir found no Git repository for it when it started.")
	case core.PlainDirectoryNoCommit:
		return l10n.T("This conversation edits the folder directly: its checked-out Git branch had no commit when it started.")
	case core.PlainDirectoryRepositoryUnusable:
		return l10n.T("This conversation edits the folder directly: its .git file named a missing or damaged repository when it started.")
	case core.PlainDirectoryGitUnavailable:
		return l10n.T("This conversation edits the folder directly: Mjolnir could not run Git when it started.")
	default:
		return l10n.T("This conversation edits the folder directly: Mjolnir found no Git commit in it when it started.")
	}
}

func plainDirectoryHint(reason core.PlainDirectoryReason) string {
	switch reason {
	case core.PlainDirectoryNoRepository:
		return l10n.T("A first Git commit gives the next conversation its own checkout.")
	case core.PlainDirectoryNoCommit:
		return l10n.T("Making a commit, or checking out a branch that has one, gives the next conversation its own checkout.")
	case core.PlainDirectoryRepositoryUnusable:
		return l10n.T("Once that repository is restored or repaired, the next conversation gets its own checkout.")
	case core.PlainDirectoryGitUnavailable:
		return l10n.T("Once Mjolnir can run Git, a folder with a commit gives the next conversation its own checkout.")
	default:
		return l10n.T("With Git installed, a first commit gives the next conversation its own checkout.")
	}
}
