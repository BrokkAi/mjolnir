// Port of mj-client/src/target.rs.

// Pure target and resume compatibility contracts shared by control surfaces.

package client

import (
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// DefaultImage is the session image used when nothing names another. Session
// tools and harnesses are installed after cloning the project.
const DefaultImage = core.DefaultSessionImage

// ManagedWorktreeTarget converts a configured bare target to the durable
// target identity stored on managed worktrees.
func ManagedWorktreeTarget(template core.TargetTemplate) (core.ManagedWorktreeTarget, error) {
	switch template := template.(type) {
	case core.TargetTemplateLocalBare:
		return core.ManagedWorktreeTargetLocal{}, nil
	case core.TargetTemplateSshBare:
		ssh := template.SSH
		// The same arguments the controller's SSH backend uses. Only the
		// location they name (see core.ManagedWorktreeTarget.SameLocation)
		// decides whether a resume stays put.
		target := core.SshTargetFromSshConnection(&ssh)
		return core.ManagedWorktreeTargetSsh{Destination: target.Destination, SSHArgs: target.SSHArgs, Os: target.Os}, nil
	default:
		return nil, errors.New("managed raw worktrees require a bare target")
	}
}

// ResumePlan is what a resume has to do to the session record before it
// provisions.
type ResumePlan int

const (
	// ResumePlanInPlace keeps the session in the representation it already
	// has.
	ResumePlanInPlace ResumePlan = iota
	// ResumePlanRawToWorkspace moves a raw checkout session into a workspace
	// target as a bundle session. Only a whole checkout on this machine
	// reaches this plan; the conversion still requires that checkout to have
	// a network Git remote, which only Git can answer.
	ResumePlanRawToWorkspace
	// ResumePlanNeedsDaemonDecision: Move inspects the attached checkout
	// on its host. Standalone Resume requires confirmed loss of that host.
	ResumePlanNeedsDaemonDecision
	// ResumePlanWorkspaceToRaw moves a bundle session out of its workspace
	// into a raw local worktree.
	ResumePlanWorkspaceToRaw
)

// ResumeCompatibility reports whether session may resume on targetID, and
// what the resume must do to the session record. The error is shown to the
// person choosing the target, so it says where the session is tied down and
// what to pick instead.
//
// A target that takes no new work (core.Config.EnsureTargetEnabled) is
// refused first, with that refusal, so every chooser and preflight leaves out
// what Move and Resume would refuse. The rest decides representation only.
// It performs no I/O, so it can run on every row of a target picker.
func ResumeCompatibility(session *core.SessionRecord, config *core.Config, targetID string) (ResumePlan, error) {
	checkout := session.RecordCheckout()
	return ResumeCompatibilityWithCheckout(session, checkout, config, targetID)
}

// OriginlessRawRefusal answers a raw checkpoint that records no Git origin, so
// nothing outside the checkout can rebuild it. It also answers after a
// confirmed host loss, when the original target is gone, so it names no
// target.
func OriginlessRawRefusal() core.Refusal {
	return core.RefusalPreconditionf("This raw session has no Git origin remote, so its checkout cannot move to another target.").Final()
}

// ResumeCompatibilityWithCheckout is the same compatibility decision using a
// checkout resolved by State when the caller has the session's sub-agent
// relationship available.
func ResumeCompatibilityWithCheckout(
	session *core.SessionRecord,
	checkout core.Checkout,
	config *core.Config,
	targetID string,
) (ResumePlan, error) {
	target, err := config.EnsureTargetEnabled(targetID)
	if err != nil {
		return 0, err
	}
	projectDirectory, hasDirectory := checkout.ProjectDirectory()
	if !hasDirectory {
		if _, localBare := target.(core.TargetTemplateLocalBare); localBare {
			return workspaceToRawCompatibility(session, config)
		}
		return ResumePlanInPlace, nil
	}
	directory := projectDirectory
	placement := recordedCheckoutPlacementOf(session, config)
	// Only a worktree this session owns itself; a borrowed checkout is its
	// owner's.
	var worktree *core.ManagedWorktree
	if managed, ok := checkout.(core.CheckoutManagedWorktree); ok {
		worktree = managed.Worktree
	}
	if worktree == nil {
		if resumeNeedsDaemonDecision(session, checkout, target, placement) {
			return ResumePlanNeedsDaemonDecision, nil
		}
		if !placement.known {
			return 0, errors.New("the bare target this session last used is no longer configured")
		}
		_, targetLocal := target.(core.TargetTemplateLocalBare)
		if core.IsBareProjectTarget(target) {
			if (placement.kind == checkoutPlacementLocalBare && targetLocal) ||
				(placement.kind == checkoutPlacementSSHBare && !targetLocal) {
				return ResumePlanInPlace, nil
			}
			return 0, checkoutResumeRefusal(placement, directory)
		}
		if session.Project != nil && session.Project.PrimaryIsPlainDirectory() {
			if placement.kind == checkoutPlacementSSHBare {
				return 0, checkoutResumeRefusal(placement, directory)
			}
			return 0, core.RefusalUnusableMsg(l10n.Msg("%s is a directory project without a committed Git checkout; resume it on a local bare target", directory))
		}
		// A checkout on this machine can become an isolated workspace: the
		// resume re-snapshots it against its own network remote. Whether the
		// recorded directory really is a whole checkout with such a remote
		// needs Git, so the conversion plan decides that, not the picker.
		if placement.kind == checkoutPlacementLocalBare {
			return ResumePlanRawToWorkspace, nil
		}
		return 0, checkoutResumeRefusal(placement, directory)
	}
	resumeTarget, err := ManagedWorktreeTarget(target)
	if err == nil {
		if resumeTarget.SameLocation(worktree.Target) {
			return ResumePlanInPlace, nil
		}
		return 0, core.RefusalUnusableMsg(l10n.Msg("this session's working tree lives on %s; resume it there", managedWorktreeLocation(worktree.Target)))
	}
	if _, local := worktree.Target.(core.ManagedWorktreeTargetLocal); !local {
		return 0, core.RefusalUnusableMsg(l10n.Msg("this session works directly in %s on %s; resume it on a bare target there",
			directory, managedWorktreeLocation(worktree.Target)))
	}
	// A cutoff clone deliberately has no origin from which a new target
	// could recover the commits excluded from its checkpoint.
	if session.Checkout != nil && session.Checkout.NoLaterHistory {
		return 0, OriginlessRawRefusal()
	}
	// A whole managed worktree on this machine converts: the resume
	// re-snapshots it against the owning checkout's network remote.
	if targetPathEqual(worktree.WorktreeRoot, projectDirectory) {
		return ResumePlanRawToWorkspace, nil
	}
	return 0, core.RefusalUnusableMsg(l10n.Msg("this session opens %s, a subdirectory of its checkout; resume it on a bare target", directory))
}

type checkoutPlacementKind int

const (
	// checkoutPlacementOther is a recorded target that does not host a raw
	// project checkout directly (a container, for example).
	checkoutPlacementOther checkoutPlacementKind = iota
	checkoutPlacementLocalBare
	checkoutPlacementSSHBare
)

// recordedCheckoutPlacement is where the session's checkout was recorded to
// live when it last ran. A target ID's current template is not part of this:
// the template may have been repointed since.
type recordedCheckoutPlacement struct {
	known bool
	// recorded is true when the placement came from the session's own
	// locator or runtime settings rather than today's template.
	recorded bool
	kind     checkoutPlacementKind
	host     string
}

// recordedCheckoutPlacementOf asks the recorded placement where the checkout
// lives. TargetRuntime is kept across suspend; Target is the live locator of
// a session that has not stopped; only a legacy record with neither falls
// back to the configured template, as backfillTargetRuntime does.
func recordedCheckoutPlacementOf(session *core.SessionRecord, config *core.Config) recordedCheckoutPlacement {
	if session.Target != nil {
		switch target := session.Target.(type) {
		case core.TargetLocatorLocalBare:
			return recordedCheckoutPlacement{known: true, recorded: true, kind: checkoutPlacementLocalBare}
		case core.TargetLocatorSshBare:
			host := core.SshTargetFromSshConnection(&core.SshConnection{Host: target.Host}).Destination
			return recordedCheckoutPlacement{known: true, recorded: true, kind: checkoutPlacementSSHBare, host: host}
		case core.TargetLocatorSshHostBare:
			host := core.SshTargetFromSshConnection(&core.SshConnection{Host: target.Host}).Destination
			return recordedCheckoutPlacement{known: true, recorded: true, kind: checkoutPlacementSSHBare, host: host}
		default:
			return recordedCheckoutPlacement{known: true, recorded: true, kind: checkoutPlacementOther}
		}
	}
	if runtime := session.TargetRuntime; runtime != nil {
		switch runtime.Kind {
		case core.TargetTemplateLocalBare{}.KindName():
			if _, local := runtime.Connection.(core.TargetConnectionLocal); local {
				return recordedCheckoutPlacement{known: true, recorded: true, kind: checkoutPlacementLocalBare}
			}
		case core.TargetTemplateSshBare{}.KindName():
			if connection, ok := runtime.Connection.(core.TargetConnectionSsh); ok {
				host := core.SshTargetFromSshConnection(&connection.SSH).Destination
				return recordedCheckoutPlacement{known: true, recorded: true, kind: checkoutPlacementSSHBare, host: host}
			}
		default:
		}
		return recordedCheckoutPlacement{known: true, recorded: true, kind: checkoutPlacementOther}
	}
	if template, ok := config.Targets[session.TargetTemplateID]; ok {
		switch template.(type) {
		case core.TargetTemplateLocalBare:
			return recordedCheckoutPlacement{known: true, kind: checkoutPlacementLocalBare}
		case core.TargetTemplateSshBare:
			return recordedCheckoutPlacement{known: true, kind: checkoutPlacementSSHBare}
		default:
			return recordedCheckoutPlacement{known: true, kind: checkoutPlacementOther}
		}
	}
	return recordedCheckoutPlacement{}
}

func checkoutResumeRefusal(placement recordedCheckoutPlacement, directory string) core.Refusal {
	if placement.recorded && placement.kind == checkoutPlacementLocalBare {
		return core.RefusalUnusableMsg(l10n.Msg("this session opens %s on this machine; resume it on a local bare target", directory))
	}
	if placement.recorded && placement.kind == checkoutPlacementSSHBare && placement.host != "" {
		return core.RefusalUnusableMsg(l10n.Msg("this session opens %s on %s; resume it on a bare target on that host", directory, placement.host))
	}
	return core.RefusalUnusableMsg(l10n.Msg("this session opens %s on the machine it last ran on; resume it on a bare target on that machine", directory))
}

// MoveOwnsSSHCheckout reports whether Move can inspect a live SSH checkout
// or already owns its capture while stopping the worker or retrying.
func MoveOwnsSSHCheckout(session *core.SessionRecord) bool {
	return session.LifecycleGenerationPinned ||
		(session.Target != nil && (core.CrossTargetMoveCapturesSource(session.State) || session.State == core.SessionStateClosing))
}

// A live Move can capture its own recovery copy before the first mirror
// publication. Only the daemon can inspect that checkout or classify loss.
func resumeNeedsDaemonDecision(
	session *core.SessionRecord,
	checkout core.Checkout,
	target core.TargetTemplate,
	placement recordedCheckoutPlacement,
) bool {
	if _, attached := checkout.(core.CheckoutAttached); !attached ||
		core.IsBareProjectTarget(target) ||
		(session.Project != nil && session.Project.PrimaryIsPlainDirectory()) {
		return false
	}
	state := session.State
	if placement.kind == checkoutPlacementSSHBare && MoveOwnsSSHCheckout(session) {
		return true
	}
	if session.PublishedMirrorAtMs == nil &&
		!(session.Checkpoint != nil &&
			(state == core.SessionStateStopped || state == core.SessionStateError || state == core.SessionStateDisconnected)) {
		return false
	}
	return placement.remote(session)
}

func (p recordedCheckoutPlacement) remote(session *core.SessionRecord) bool {
	// A legacy stopped record can retain only its machine ID. A missing
	// or repointed template cannot make its SSH checkout local.
	return p.kind == checkoutPlacementSSHBare || (!p.recorded && session.State == core.SessionStateStopped &&
		(!p.known || (session.MachineID != nil && !session.MachineID.IsLocal())))
}

// AttachedCheckoutIsLocal reports whether the daemon can interpret the
// attached directory as a path on its own machine.
func AttachedCheckoutIsLocal(session *core.SessionRecord, config *core.Config) bool {
	placement := recordedCheckoutPlacementOf(session, config)
	return placement.kind == checkoutPlacementLocalBare && !placement.remote(session)
}

// targetPathEqual is PathBuf equality: the same components, so repeated
// separators, a trailing separator and inner `.` components do not count.
func targetPathEqual(a, b string) bool {
	components := func(path string) []string {
		separator := func(r rune) bool { return r == '/' || (runtime.GOOS == "windows" && r == '\\') }
		var parts []string
		if path != "" && separator(rune(path[0])) {
			parts = append(parts, "/")
		}
		for index, part := range strings.FieldsFunc(path, separator) {
			if part == "." && !(index == 0 && parts == nil && strings.HasPrefix(path, ".")) {
				continue
			}
			parts = append(parts, part)
		}
		return parts
	}
	return slices.Equal(components(a), components(b))
}

// bundleOnLocalBare is why a bundle session cannot resume on a local bare
// target. A bare target has no managed workspace to restore the bundle into.
const bundleOnLocalBare = "this session was created from a project bundle; a local bare target only hosts raw project sessions — resume it on a container, SSH, or EC2 target"

// workspaceToRawCompatibility reports whether a bundle session can leave its
// workspace for a checkout on this machine. Only a single repository already
// on this machine can become one.
func workspaceToRawCompatibility(session *core.SessionRecord, config *core.Config) (ResumePlan, error) {
	// A host checkout can share or clone later history. Keep cutoff sessions
	// in their independent bundle workspace, just as they started at launch.
	if session.Checkout != nil && session.Checkout.NoLaterHistory {
		return ResumePlanInPlace, nil
	}
	bundle := session.ProjectBundle(config)
	if bundle == nil {
		return 0, errors.New(bundleOnLocalBare)
	}
	if len(bundle.Repositories) != 1 {
		return 0, fmt.Errorf("this session's project has %d repositories; a local bare target holds one checkout — resume it on a container, SSH, or EC2 target",
			len(bundle.Repositories))
	}
	if bundle.Repositories[0].Local == nil {
		return 0, errors.New("this session's project came from GitHub; resume it on a container, SSH, or EC2 target")
	}
	return ResumePlanWorkspaceToRaw, nil
}

// managedWorktreeLocation is the location argument for a managed worktree
// refusal. A local location is a message so the reader's language can word it;
// an SSH destination is literal data.
func managedWorktreeLocation(target core.ManagedWorktreeTarget) any {
	if ssh, ok := target.(core.ManagedWorktreeTargetSsh); ok {
		return ssh.Destination
	}
	return l10n.Msg("this machine")
}
