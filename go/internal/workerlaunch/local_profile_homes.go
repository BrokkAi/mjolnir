// Port of mj-worker-launch/src/local_profile_homes.rs.

// What earlier releases left in the profile homes on this machine.
//
// Before this release, a local bare session of most harnesses ran straight
// out of the person's profile home, such as `~/.codex`. Every session now
// runs from a staged home at `<worker root>/profile`, and the controller
// derives every path it uses (the launch configuration, a checkpoint's
// harness home, the project-memory replica) from that one rule.
//
// **Sessions still running from a profile home.** A session an earlier
// release started is still running from the profile home, with its login,
// its native transcript and its project-memory replica there. So that the
// rule still holds for such a session, daemon start puts a symbolic link at
// the staged path that points at the home the installed worker was started
// with. A restart with a refreshed launch configuration and a checkpoint then
// find the files the harness is using. Nothing is copied into or out of the
// profile home.
//
// Three writers must never go through the link: installing worker files,
// which would copy a stage over the person's own configuration, a restore,
// which would write a native session there, and the skills sync, which would
// replace their skills tree. Installing replaces the link with a new
// directory, the cleanup before a fresh restore unlinks it, and the
// credential sync leaves a session alone while its staged home is a link. The
// link goes when the worker root does, at close or when the harness is
// replaced in place; a resume then stages the session like any other.
//
// **Replicas of ended sessions.** Such a session kept Mjolnir's replica of
// its project memory at `<profile home>/projects/hel-<key>-<session>/`, and
// closing the session left it there. Daemon start leaves these alone: a
// profile home can be shared by several Mjolnir instances, and one instance
// cannot tell another's stopped session from an ended one.
//
// Platform parts: linkDirectory and runningProcessArguments differ between
// Unix (local_profile_homes_unix.go) and other systems
// (local_profile_homes_nonunix.go); processCommandLines, sysinfo's process
// listing, is in local_profile_homes_processes_<os>.go.

package workerlaunch

import (
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// LinkedProfileHome is a session whose staged home was linked to the profile
// home its worker runs from.
type LinkedProfileHome struct {
	SessionID string
	// StagedHome is the staged path, now a symbolic link.
	StagedHome string
	// ProfileHome is the profile home the installed worker was started with.
	ProfileHome string
}

// LinkProfileHomesOfEarlierSessions links the staged home of every local bare
// session whose installed worker an earlier release started from a profile
// home. Returns what was linked, in session id order; a session that already
// has a staged home, or has no installed worker, is left alone.
func LinkProfileHomesOfEarlierSessions(state *core.StateState) []LinkedProfileHome {
	var linked []LinkedProfileHome
	for session := range state.Sessions.Values() {
		locator, ok := session.Target.(core.TargetLocatorLocalBare)
		if !ok {
			continue
		}
		// A harness with a nested home always ran from a per-session root
		// under the data directory.
		if session.HarnessKind.NestedHome() {
			continue
		}
		profileHome, ok, err := linkProfileHome(locator.WorkerRoot)
		switch {
		case err != nil:
			slog.Warn(
				"could not link the staged home of a session an earlier release started", "error", err,
				"session_id", session.ID,
			)
		case ok:
			slog.Info(
				"this session's worker was started by an earlier release from the profile "+
					"home; its staged home now links there until the session is next staged",
				"session_id", session.ID,
				"profile_home", profileHome,
			)
			linked = append(linked, LinkedProfileHome{
				SessionID:   session.ID,
				StagedHome:  core.PathPush(locator.WorkerRoot, "profile"),
				ProfileHome: profileHome,
			})
		}
	}
	return linked
}

// linkProfileHome links `<workerRoot>/profile` to the home the installed
// worker was started with, when that home is not inside the worker root.
// Returns the linked profile home; ok is false when nothing was linked.
func linkProfileHome(workerRoot string) (profileHome string, ok bool, err error) {
	stagedHome := core.PathPush(workerRoot, "profile")
	if _, err := os.Lstat(stagedHome); err == nil {
		return "", false, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", false, rustIOError(err)
	}
	locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare}
	layout, err := workerstaging.SettledWorkerRootLayout(core.ProcessExecutor{}, &locator, workerRoot, "")
	if err != nil {
		return "", false, err
	}
	installedHome, ok, err := core.InstalledHarnessHome(filepath.Join(workerRoot, layout.Settings))
	if err != nil || !ok {
		return "", false, err
	}
	if core.PathStartsWith(installedHome, workerRoot) {
		return "", false, nil
	}
	if info, err := os.Stat(installedHome); err != nil || !info.IsDir() {
		return "", false, nil
	}
	if err := linkDirectory(installedHome, stagedHome); err != nil {
		return "", false, rustIOError(err)
	}
	return installedHome, true, nil
}

// SessionHasAStagedHomeOfItsOwn is whether a session's staged home is a
// directory of its own, which the credential sync may write into.
//
// Every target but this machine stages a home for each session, and so does
// this release on this machine. A local session is left out while its staged
// home is a link to a profile home, or missing because an earlier release
// started its worker from a profile home that could not be linked.
func SessionHasAStagedHomeOfItsOwn(session *core.SessionRecord) bool {
	if _, hostBare := session.Target.(core.TargetLocatorSshHostBare); hostBare {
		return session.HarnessKind.NestedHome()
	}
	locator, ok := session.Target.(core.TargetLocatorLocalBare)
	if !ok {
		return true
	}
	if session.HarnessKind.NestedHome() {
		return true
	}
	info, err := os.Lstat(filepath.Join(locator.WorkerRoot, "profile"))
	return err == nil && info.IsDir()
}

// StagedProfileOwnership is whether a staged home and its login file are
// owned by the session.
type StagedProfileOwnership int

const (
	StagedProfileOwned StagedProfileOwnership = iota
	StagedProfileOwnedSharedLogin
	StagedProfileSharedHome
)

// OwnsHome reports whether the session owns the staged home itself.
func (o StagedProfileOwnership) OwnsHome() bool {
	return o == StagedProfileOwned || o == StagedProfileOwnedSharedLogin
}

// SessionHasAStagedHomeOnTarget checks ownership on the machine holding the
// profile, failing closed when it cannot be reached. Call from supervised
// background work.
func SessionHasAStagedHomeOnTarget(session *core.SessionRecord, config *core.Config, executor core.CommandExecutor) bool {
	ownership, known := ProbeStagedHomeOnTarget(session, config, executor)
	return known && ownership.OwnsHome()
}

// ProbeStagedHomeOnTarget returns an ownership verdict only when the target
// can prove one; known is false otherwise.
func ProbeStagedHomeOnTarget(session *core.SessionRecord, config *core.Config, executor core.CommandExecutor) (ownership StagedProfileOwnership, known bool) {
	return ProbeStagedHomeOnTargetWithResolver(session, config, executor, nil)
}

func ProbeStagedHomeOnTargetWithResolver(session *core.SessionRecord, config *core.Config, executor core.CommandExecutor, resolver *core.CodexProviderResolver) (ownership StagedProfileOwnership, known bool) {
	locator, ok := session.Target.(core.TargetLocatorSshHostBare)
	if !ok || session.HarnessKind.NestedHome() {
		switch {
		case !SessionHasAStagedHomeOfItsOwn(session):
			return StagedProfileSharedHome, true
		case SessionSharesProfileLogin(session, session.HarnessKind, owningProfileLoginFile(config, session, resolver)):
			return StagedProfileOwnedSharedLogin, true
		default:
			return StagedProfileOwned, true
		}
	}
	backend, err := targets.BackendLocator(locator, session, config)
	if err != nil {
		slog.Warn("could not check remote profile ownership", "session_id", session.ID, "error", err)
		return 0, false
	}
	home := filepath.Join(core.DataLayoutAt(locator.DataRoot).WorkerRoot(session.ID), "profile")
	marker := ""
	if session.HarnessKind.SharesLocalLogin() {
		marker = core.Text(core.HarnessAuthenticationMarker(session.HarnessKind, home))
	}
	command, err := core.CommandOnLocator(core.SshTrafficClassControl, &backend, session.ID, []string{
		"sh",
		"-c",
		`if [ -L "$1" ] || [ ! -d "$1" ]; then printf 'shared_home\n'; elif [ -n "$2" ] && [ -L "$2" ]; then printf 'shared_login\n'; else printf 'owned\n'; fi`,
		"mj-profile-ownership",
		core.Text(home),
		marker,
	}, "check remote profile ownership")
	if err != nil {
		slog.Warn("could not check remote profile ownership", "session_id", session.ID, "error", err)
		return 0, false
	}
	output, err := executor.Execute(&command)
	if err != nil {
		slog.Warn("could not check remote profile ownership", "session_id", session.ID, "error", err)
		return 0, false
	}
	answer := ""
	if utf8.Valid(output.Stdout) {
		answer = strings.TrimSpace(string(output.Stdout))
	}
	if output.Status == 0 {
		switch answer {
		case "owned":
			return StagedProfileOwned, true
		case "shared_login":
			return StagedProfileOwnedSharedLogin, true
		case "shared_home":
			return StagedProfileSharedHome, true
		}
	}
	slog.Warn("could not check remote profile ownership", "session_id", session.ID, "status", output.Status)
	return 0, false
}

// owningProfileLoginFile is the login file of the session's last profile, or
// "" when the configuration holds no such profile.
func owningProfileLoginFile(config *core.Config, session *core.SessionRecord, resolver *core.CodexProviderResolver) string {
	profile, ok := config.Profiles[session.LastProfile]
	if !ok {
		return ""
	}
	return ProfileLoginFileWithResolver(&profile, resolver)
}

// ProfileLoginFile is the profile's own login file as a link must name it:
// absolute, as `shared_profile_login` makes it.
func ProfileLoginFile(profile *core.HarnessProfile) string {
	return ProfileLoginFileWithResolver(profile, nil)
}

func ProfileLoginFileWithResolver(profile *core.HarnessProfile, resolver *core.CodexProviderResolver) string {
	marker := profile.AuthenticationMarkerWithResolver(resolver)
	if absolute, err := core.AbsolutePath(marker); err == nil {
		return absolute
	}
	return marker
}

// ObserveLocalStagedLogin is how a local session's staged login stands on
// disk, or core.LinkObservationAbsent for a session that is not a local bare
// one.
func ObserveLocalStagedLogin(session *core.SessionRecord, harness core.HarnessKind) core.LinkObservation {
	locator, ok := session.Target.(core.TargetLocatorLocalBare)
	if !ok {
		return core.LinkObservationAbsent{}
	}
	marker := core.HarnessAuthenticationMarker(harness, filepath.Join(locator.WorkerRoot, "profile"))
	info, err := os.Lstat(marker)
	switch {
	case err != nil:
		return core.LinkObservationAbsent{}
	case info.Mode()&fs.ModeSymlink != 0:
		target, err := os.Readlink(marker)
		if err != nil {
			return core.LinkObservationLink{}
		}
		return core.LinkObservationLink{PointsAt: &target}
	default:
		return core.LinkObservationRegular{}
	}
}

// SessionSharesProfileLogin is whether a local session's login file is a
// link, which an earlier release made for a local Codex session (see
// core.HarnessKind.SharesLocalLogin); staging no longer makes one. The
// credential sync has nothing to reconcile for such a session: both sides are
// one file. The answer is the one core.LoginCustody gives; owningProfileFile
// is the file a link must point at to be the profile's (a link elsewhere is
// also left to the sync, which never writes through one).
//
// The file itself is checked rather than the harness, so a session staged
// with a copy keeps its sync, and one an earlier release linked loses the link
// when it is staged again.
func SessionSharesProfileLogin(session *core.SessionRecord, harness core.HarnessKind, owningProfileFile string) bool {
	// The link is a fact on disk whatever the profile's scheme says, so the
	// scheme given here only decides what a session without a link holds.
	return core.LoginCustody(
		harness,
		core.LoginSchemeNativeFile,
		ObserveLocalStagedLogin(session, harness),
		owningProfileFile,
	).IsLinked()
}

// RunningProcessArguments lists the arguments of every running process.
// A failed listing is logged and returns ok false.
func RunningProcessArguments(executor core.CommandExecutor) (arguments []string, ok bool) {
	arguments, err := runningProcessArguments(executor)
	if err != nil {
		slog.Warn("could not list running processes", "error", err)
		return nil, false
	}
	return arguments, true
}

// runningProcessArgumentsWithoutPs is runningProcessArguments where there is
// no usable `ps`: each process's command line as the platform reports it,
// its arguments joined with spaces the way `ps` prints them. A process whose
// command line cannot be read lists as empty. An empty listing cannot be
// right, since it would not even hold this process.
func runningProcessArgumentsWithoutPs() ([]string, error) {
	arguments := processCommandLines()
	for _, argument := range arguments {
		if argument != "" {
			return arguments, nil
		}
	}
	return nil, errors.New("no command line was readable")
}
