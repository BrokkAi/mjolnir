// Port of mj-core/src/targets/storage.rs.
//
// Recognising a full disk on a target, and measuring a target's free space.
//
// Mjolnir writes to targets through `scp`, `ssh`, container engines and its
// own worker. Each says "the disk is full" in its own words, so the one
// classifier lives here and every executor reports through it.
//
// Free space is kept per filesystem: a host can have a full `~/Projects`
// beside a healthy `/`, and a write is judged by the filesystem it lands on.
// Paths are target text, independent of the controller's own OS, so they
// are interpreted here, at that boundary, and nowhere else.

package core

import (
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"math"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// IsNoSpace classifies a write while the native error is still available.
// A path or diagnostic in the message must not override a different errno.
// Subprocesses and older workers can supply only text.
func IsNoSpace(err error) bool {
	if full := NativeNoSpace(err); full != nil {
		return *full
	}
	return err != nil && ReportsNoSpace(err.Error())
}

// NativeNoSpace returns the verdict to persist with a worker exit, or nil
// when no native error is available and the reader must use the diagnostic.
func NativeNoSpace(err error) *bool {
	if errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT) || isWindowsDiskFull(err) {
		return new(true)
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return new(false)
	}
	return nil
}

// ReportsNoSpace reports whether text says that a write failed for lack of
// space.
//
// Covers `No space left on device` (scp, ssh, coreutils, podman, docker and
// Rust's `os error 28`) and `Disk quota exceeded` (EDQUOT): a quota stops
// writes the same way a full filesystem does. Also covers a file GNU tar wrote
// only in part (tarShortWriteFile).
//
// The errno names count only as words of their own: `/work/enospc-repro` in
// an unrelated error is a path, not a full disk.
//
// It reads English. A command whose failed writes must be recognised sets
// LC_ALL=C on its target (InEnglish), where the shell and programs such as
// `cat`, `cp`, `git` and `tar` otherwise answer in the host's language.
func ReportsNoSpace(text string) bool {
	lower := ASCIILowercase(text)
	if strings.Contains(lower, "no space left on device") ||
		windowsDiskFullMessage.MatchString(lower) ||
		strings.Contains(lower, "os error 28)") ||
		strings.Contains(lower, "disk quota exceeded") {
		return true
	}
	if _, ok := tarShortWriteFile(text); ok {
		return true
	}
	words := strings.FieldsFunc(lower, func(character rune) bool {
		return !(character < 0x80 && (character >= 'a' && character <= 'z' || character >= 'A' && character <= 'Z' ||
			character >= '0' && character <= '9' || strings.ContainsRune(`_-./\`, character)))
	})
	for _, word := range words {
		if word == "enospc" || word == "edquot" {
			return true
		}
	}
	return false
}

// Match the Windows system messages at a sentence boundary. A path or
// a diagnostic such as "the disk is fully encrypted" is not a failed write.
var windowsDiskFullMessage = regexp.MustCompile(`(?m)(?:^|[\s:"'(])(?:there is not enough space on the disk|the disk is full)(?:\.(?:\s|$)|\.?["')]|\r?$| \(os error )`)

// tarShortWrite is how GNU tar reports a write that fitted only in part. It
// gives no reason. The last `tar: ` before the report starts the name, and tar
// may have been started by its path.
var tarShortWrite = regexp.MustCompile(`(?m)^(?:.*[\s/])?tar: (.+): Wrote only \d+ of \d+ bytes?\b`)

// tarShortWriteFile is the file, as tar names it, that GNU tar could write only
// in part. For a file that means a full disk.
//
// tar reports a pipe whose reader went away in the same words, so its standard
// output (`-`) and devices do not count. `tar -xO` names the member and not the
// output, so do not use it to feed a pipe where its errors are read here.
func tarShortWriteFile(text string) (string, bool) {
	for _, match := range tarShortWrite.FindAllStringSubmatch(text, -1) {
		name := match[1]
		if name != "-" && !strings.HasPrefix(name, "/dev/") && !strings.HasPrefix(name, "/proc/") {
			return name, true
		}
	}
	return "", false
}

// InEnglish is args, a command for a POSIX target, with its messages in English
// for ReportsNoSpace. LC_MESSAGES would not do: LC_ALL on the target overrides
// it. RemoteCommandLine must not do this for every command, because it also
// starts bare SSH workers, whose agents would inherit the setting.
func InEnglish(args []string) []string {
	return append([]string{"env", "LC_ALL=C"}, args...)
}

// InEnglishAt is InEnglish for a command on locator's target. Without a target
// of its own, a local bare session keeps this computer's language, and a
// Windows host has no `env`.
func InEnglishAt(locator *TargetsTargetLocator, args []string) []string {
	if locator.Kind == TargetsTargetLocatorLocalBare || locator.HostOS().IsWindows() {
		return args
	}
	return InEnglish(args)
}

// NoSpacePath is the target path a no-space failure names, when it names
// one: scp's `write remote "PATH"`, coreutils' `cp: error writing 'PATH'`, GNU
// tar's `tar: PATH: Wrote only N of M bytes`, or a `PATH: No space left on
// device` prefix.
func NoSpacePath(text string) (string, bool) {
	var line string
	found := false
	for _, candidate := range targetsLines(text) {
		if ReportsNoSpace(candidate) {
			line, found = candidate, true
			break
		}
	}
	if !found {
		return "", false
	}
	if file, ok := tarShortWriteFile(line); ok {
		if strings.HasPrefix(file, "/") {
			return file, true
		}
		return "", false // Relative to tar's own directory, which it does not name.
	}
	quoted := func(open string, close byte) (string, bool) {
		start := strings.Index(line, open)
		if start < 0 {
			return "", false
		}
		start += len(open)
		end := strings.IndexByte(line[start:], close)
		if end < 0 {
			return "", false
		}
		return line[start : start+end], true
	}
	if path, ok := quoted("write remote \"", '"'); ok {
		return path, true
	}
	if path, ok := quoted("write local \"", '"'); ok {
		return path, true
	}
	path, ok := quoted("error writing '", '\'')
	if !ok {
		path, ok = quoted("error writing \"", '"')
	}
	if path == "standard output" { // `head` into a redirected file.
		return "", false
	}
	if ok {
		return path, true
	}
	// `cat: /path: No space left on device`, `write /path: no space left`.
	for _, word := range strings.FieldsFunc(line, func(r rune) bool { return r == ' ' || r == ':' }) {
		if strings.HasPrefix(word, "/") && len(word) > 1 {
			return word, true
		}
	}
	return "", false
}

// StorageHostOfDestination is the host a target command ran on, as the
// storage owner names it: the SSH destination without its user, or
// LocalStorageHost. An empty destination means none.
func StorageHostOfDestination(destination *string) string {
	if destination != nil {
		return SSHHostName(*destination)
	}
	return LocalStorageHost
}

// SSHHostName is the host part of an OpenSSH destination such as `build@host`.
func SSHHostName(destination string) string {
	if i := strings.LastIndexByte(destination, '@'); i >= 0 {
		return destination[i+1:]
	}
	return destination
}

// LocalStorageHost is the name the storage owner gives the machine the daemon
// runs on.
const LocalStorageHost = "local"

// RemoteWorkersDirectory is where worker roots live under an SSH or EC2
// user's home.
const RemoteWorkersDirectory = ".local/share/hel/workers"

// RemoteProfilesDirectory is where staged profile homes live under an SSH or
// EC2 user's home.
const RemoteProfilesDirectory = ".local/share/hel/profiles"

// RemoteCacheDirectory holds upload staging and binary caches under an SSH
// user's home.
const RemoteCacheDirectory = ".cache/mjolnir"

// DefaultBuildCacheDirectory is mbx's default cache under a user's home.
const DefaultBuildCacheDirectory = ".cache/mbx"

// TemporaryDirectory holds temporary files every target writes.
const TemporaryDirectory = "/tmp"

// ContainerStorage names container engines whose storage Mjolnir measures.
type ContainerStorage int

const (
	ContainerStoragePodman ContainerStorage = iota
	ContainerStorageDocker
	// ContainerStorageMicrovm is the `mj-worker microvm` engine's state:
	// image bases, per-VM root disks and volume disks, on the SSH host.
	ContainerStorageMicrovm
)

// Path is where the engine keeps images and container layers, which hold
// every path inside a container: rootless Podman under the user's home,
// Docker under its root directory.
func (s ContainerStorage) Path() string {
	switch s {
	case ContainerStoragePodman:
		return ".local/share/containers"
	case ContainerStorageDocker:
		return "/var/lib/docker"
	default:
		return "/var/lib/mj-microvm"
	}
}

// SessionStoragePaths are the filesystems one session writes to: its worker
// root, workspace (the project directory or managed clone), staged profile
// home and `/tmp`; a container session writes them all inside its engine's
// storage, and also writes to the host directories it attaches read-write;
// an EC2 session also writes to the copies of its attached directories on
// the instance (attachedStorage).
type SessionStoragePaths struct {
	Host string
	// Connection is the SSH connection (StorageConnectionOf) the session's
	// worker runs through: its relative paths are read against that
	// connection's home, and its disk is the one that connection measures.
	// Empty for this machine, and for a session whose connection cannot be
	// resolved.
	Connection string
	WorkerRoot string
	Others     []string
	// BuildCache is where the mbx cache the session recorded lives on Host.
	// A full cache slows builds but does not stop the worker, so it is not
	// among the paths a restart waits on (All).
	BuildCache []string
}

// All lists the worker root followed by the other paths: what the worker and
// its harness write to.
func (p *SessionStoragePaths) All() []string {
	return append([]string{p.WorkerRoot}, p.Others...)
}

// Measured is every path the session writes to, which the capacity poller and
// the session's disk details measure: All and the build cache.
func (p *SessionStoragePaths) Measured() []string {
	return append(p.All(), p.BuildCache...)
}

// ViewIn is the board's view of the session's connection on its host, nil when
// views has none (StorageViewFor).
func (p *SessionStoragePaths) ViewIn(views []TargetStorageView) *TargetStorageView {
	return StorageViewFor(views, p.Host, p.Connection)
}

// ProblemIn is the sentence for a full filesystem the worker or its harness
// writes to, from the board views.
func (p *SessionStoragePaths) ProblemIn(views []TargetStorageView) (string, bool) {
	words, ok := p.ProblemWordsIn(views)
	return words.English(), ok
}

// ProblemWordsIn gives ProblemIn's sentence in the reader's language.
func (p *SessionStoragePaths) ProblemWordsIn(views []TargetStorageView) (l10n.Message, bool) {
	view := p.ViewIn(views)
	if view == nil {
		return l10n.Message{}, false
	}
	return view.problemWordsFor(p.All())
}

// SessionStorage is the storage paths of session, whose checkout is the one
// its environment owner holds (a sub-agent works in its owner's). It fails when
// the session recorded no target or this state has no binding for it, so a
// caller never guesses from the record alone. The paths' connection is the one the
// session's recorded connection resolves to under config; a record that
// resolves to none (a legacy record with neither recorded runtime nor
// template) keeps this machine's empty connection and its paths.
func (s *StateState) SessionStorage(session *SessionRecord, config *Config) (SessionStoragePaths, error) {
	if session.Target == nil {
		return SessionStoragePaths{}, fmt.Errorf("session %s has recorded no target", session.ID)
	}
	checkout, err := s.CheckoutForRecord(session.ID, session)
	if err != nil {
		return SessionStoragePaths{}, err
	}
	var projectDirectory *string
	if directory, ok := checkout.ProjectDirectory(); ok {
		projectDirectory = &directory
	}
	paths := SessionStoragePathsOf(session.Target, session.ID, session.HarnessKind, projectDirectory)
	locator, err := RecordedBackendLocator(session.Target, session.ID, session.TargetTemplateID, session.TargetRuntime, session.MachineID, config)
	if err == nil {
		paths.Connection = StorageConnectionOf(locator.SSH)
		if locator.SSH != nil && locator.SSH.Os.IsWindows() {
			paths.Others = slices.DeleteFunc(paths.Others, func(p string) bool { return p == TemporaryDirectory })
			if projectDirectory != nil {
				paths.Others = append(paths.Others, *projectDirectory)
			}
			site := ProfileOnlySite(SshHostOsWindows)
			if session.TargetRuntime != nil {
				site.Environment = session.TargetRuntime.Environment
			}
			env := config.Profiles[session.LastProfile].EnvironmentAt(site)
			paths.Others = append(paths.Others, WindowsHarnessStoragePaths(env)...)
		}
	}
	// A borrowing session writes to the directories its owner's environment
	// attaches.
	owner := cmp.Or(checkout.Owner(), session)
	paths.Others = append(paths.Others, attachedStorage(session.Target, owner.AttachedDirectories(config))...)
	if session.BuildCache != nil {
		paths.BuildCache = session.BuildCache.HostPaths()
	}
	return paths, nil
}

// SessionStoragePathsOf is SessionStoragePaths for a recorded target
// (Rust: session_storage_paths). kind is the session's harness, which decides
// where a bare session's staged profile home lives (DataLayout.BareProfileRoot).
// projectDirectory is the session's checkout on a local bare target; empty
// means none.
func SessionStoragePathsOf(locator TargetLocator, sessionID string, kind HarnessKind, projectDirectory *string) SessionStoragePaths {
	remoteProfile := RemoteProfilesDirectory + "/" + sessionID
	paths := SessionStoragePaths{Host: LocalStorageHost, Others: []string{}}
	switch locator := locator.(type) {
	case TargetLocatorLocalBare:
		paths.WorkerRoot = locator.WorkerRoot
		if projectDirectory != nil {
			paths.Others = append(paths.Others, *projectDirectory)
		}
		paths.Others = append(paths.Others, CurrentDataLayout().BareProfileRoot(locator.WorkerRoot, sessionID, kind), TemporaryDirectory)
	case TargetLocatorLocalPodman:
		paths.WorkerRoot = LocalHomePath(ContainerStoragePodman.Path())
		paths.Others = podmanHostWorkspace(locator.WorkspaceStorage)
	case TargetLocatorLocalDocker:
		paths.WorkerRoot = ContainerStorageDocker.Path()
	case TargetLocatorAppleContainer:
		// Apple's container runtime keeps its storage in a VM disk image.
	case TargetLocatorAwsEc2:
		paths.Host = locator.InstanceID
		if locator.Address != nil {
			paths.Host = *locator.Address
		}
		paths.WorkerRoot = RemoteWorkersDirectory + "/" + sessionID
		paths.Others = []string{AWSWorkspace(sessionID), remoteProfile, TemporaryDirectory}
	case TargetLocatorSshHostBare:
		layout := DataLayoutAt(locator.DataRoot)
		paths.Host = SSHHostName(locator.Host)
		// The host is POSIX: spell its paths with `/` on any controller, as
		// the profile staging does (targets.removableProfileRootForKind).
		paths.WorkerRoot = Text(layout.WorkerRoot(sessionID))
		if projectDirectory != nil {
			paths.Others = append(paths.Others, *projectDirectory)
		}
		paths.Others = append(paths.Others, Text(layout.BareProfileRoot(paths.WorkerRoot, sessionID, kind)), TemporaryDirectory)
	case TargetLocatorSshBare:
		paths.Host = SSHHostName(locator.Host)
		worker := sessionID
		if locator.WorkerID != nil {
			worker = *locator.WorkerID
		}
		paths.WorkerRoot = RemoteWorkersDirectory + "/" + worker
		paths.Others = []string{locator.Workspace, remoteProfile, TemporaryDirectory}
	case TargetLocatorSshPodman:
		paths.Host = SSHHostName(locator.Host)
		paths.WorkerRoot = ContainerStoragePodman.Path()
		paths.Others = podmanHostWorkspace(locator.WorkspaceStorage)
	case TargetLocatorSshDocker:
		paths.Host = SSHHostName(locator.Host)
		paths.WorkerRoot = ContainerStorageDocker.Path()
	case TargetLocatorSshAppleContainer:
		// Apple's container runtime keeps its storage in a VM disk image on
		// the remote host, so there is no directory to board (as locally).
		paths.Host = SSHHostName(locator.Host)
	case TargetLocatorSshNitro:
		// A Nitro sandbox's disks are sparse files the engine keeps on the
		// host.
		paths.Host = SSHHostName(locator.Host)
		paths.WorkerRoot = ContainerStorageMicrovm.Path()
	}
	return paths
}

// attachedStorage is where on the host of a session with the recorded target
// the session writes to the directories it attaches. Destination is the path
// inside the environment: an EC2 instance is the host, and gets a writable
// copy of each attached directory there whatever its access. A container
// writes to the host's Source only through a read-write bind; a read-only or
// Apple copy-on-write mount is not written, and a Podman or Docker
// copy-on-write one writes to the engine's storage.
func attachedStorage(locator TargetLocator, attached []AdditionalMount) []string {
	paths := []string{}
	for _, mount := range attached {
		switch locator.(type) {
		case TargetLocatorAwsEc2:
			paths = append(paths, mount.Destination)
		case TargetLocatorLocalPodman, TargetLocatorLocalDocker, TargetLocatorAppleContainer,
			TargetLocatorSshPodman, TargetLocatorSshDocker, TargetLocatorSshAppleContainer:
			if mount.Access == MountAccessRw {
				paths = append(paths, mount.Source)
			}
		case TargetLocatorLocalBare, TargetLocatorSshBare, TargetLocatorSshHostBare, TargetLocatorSshNitro:
			// SessionRecord.AttachedDirectories gives these none.
		}
	}
	return paths
}

// SessionStorageHost is the storage board's name for the machine a session
// with the recorded target runs on.
func SessionStorageHost(locator TargetLocator, sessionID string) string {
	return SessionStoragePathsOf(locator, sessionID, "", nil).Host
}

// podmanHostWorkspace is the directory on the Podman host that holds a
// session's workspace outside the engine's storage, when it has one.
func podmanHostWorkspace(storage PodmanWorkspaceLocator) []string {
	if hostPath, ok := storage.(PodmanWorkspaceLocatorHostPath); ok {
		return []string{hostPath.Path}
	}
	return []string{}
}

// LocalHomePath is a home-relative path made absolute against this machine's
// home.
func LocalHomePath(relative string) string {
	home, ok := UserHome()
	if !ok {
		return relative
	}
	if filepath.IsAbs(relative) {
		return relative
	}
	return filepath.Join(home, relative)
}

// Only generated storage aliases refer to the SSH login environment.
// '*' cannot start a literal Windows filename, while '%' can.
const windowsStorageLoginPrefix = "*"

// GetTempPath tries each name in order in the merged environment. A TEMP
// override still loses to a nonempty login TMP. Keep the unresolved choices
// together as a single alias until the probe reads that login. A pipe cannot
// occur in a Windows path.
func windowsTemporaryPath(overrides map[string]string) string {
	var choices []string
	for _, key := range []string{"TMP", "TEMP", "USERPROFILE", "SYSTEMROOT"} {
		value, set := LookupEnvironmentForTarget(overrides, key, SshHostOsWindows)
		if !set {
			choices = append(choices, windowsStorageLoginPrefix+key)
		} else if value != "" {
			choices = append(choices, value)
			break
		}
	}
	return strings.Join(choices, "|")
}

func windowsStoragePath(path string, login map[string]string) string {
	for candidate := range strings.SplitSeq(path, "|") {
		if ref, ok := strings.CutPrefix(candidate, windowsStorageLoginPrefix); ok {
			key, rest, _ := strings.Cut(TextForSSH(SshHostOsWindows, ref), `\`)
			base := login[key]
			if base == "" {
				continue
			}
			candidate = JoinForSSH(SshHostOsWindows, base, rest)
		}
		return windowsStorageAbsolute(candidate, login["USERPROFILE"])
	}
	return ""
}

func windowsStorageAbsolute(path, home string) string {
	path = WindowsPathWithoutVerbatimPrefix(TextForSSH(SshHostOsWindows, path))
	if windowsPathIsAbsolute(path) || strings.HasPrefix(path, `\`) || strings.HasPrefix(path, windowsStorageLoginPrefix) {
		return path
	}
	path, _ = cutHomeForSSH(SshHostOsWindows, path)
	path = strings.TrimPrefix(path, `.\`)
	if path == "~" || path == "." {
		path = ""
	}
	return JoinForSSH(SshHostOsWindows, home, path)
}

// NormalizeTargetPath is a target path as the board compares it: absolute
// against home, without a trailing slash. `~/x` and `x` are home-relative, as
// for ssh and scp.
func NormalizeTargetPath(path string, home *string) string {
	path = strings.TrimSpace(path)
	// The SSH login identifies the target's path syntax, even on a POSIX
	// controller. Keep Windows absolute paths independent of that login.
	if home != nil && IsAbsoluteIncludingUNCForSSH(SshHostOsWindows, *home) {
		path = windowsStorageAbsolute(path, *home)
		return strings.ToLower(strings.ReplaceAll(strings.TrimRight(path, `\`), `\`, "/"))
	}
	var joined string
	if strings.HasPrefix(path, "/") {
		joined = path
	} else {
		relative := strings.TrimPrefix(path, "~/")
		relative = strings.TrimPrefix(relative, "./")
		switch {
		case home != nil && (relative == "" || relative == "~" || relative == "."):
			joined = *home
		case home != nil:
			joined = strings.TrimRight(*home, "/") + "/" + relative
		default:
			joined = relative
		}
	}
	if len(joined) > 1 {
		return strings.TrimRight(joined, "/")
	}
	return joined
}

// pathWithin reports whether path is base or lies under it, by whole
// components.
func pathWithin(path, base string) bool {
	if path == base || base == "/" {
		return true
	}
	rest, ok := strings.CutPrefix(path, base)
	return ok && strings.HasPrefix(rest, "/")
}

// NoSpaceObserver is told that a write failed on host through connection
// because its disk is full. path is where that write landed, when it is known.
type NoSpaceObserver func(host, connection string, path *string, detail string)

var (
	noSpaceObserverOnce sync.Once
	noSpaceObserver     NoSpaceObserver
)

// SetNoSpaceObserver installs the process's owner of target storage health.
// Only the daemon installs one; other processes classify nothing.
func SetNoSpaceObserver(observer NoSpaceObserver) {
	noSpaceObserverOnce.Do(func() { noSpaceObserver = observer })
}

// ReportIfNoSpace reports detail to the installed owner when it says the
// disk on host is full for the connection that ran the command. path is where the
// command writes; when it is empty, the path detail names is used, which is cut
// short at a space unless it is quoted. foreignPaths says that detail names
// paths of a container and not of host, so they are not used. Returns whether
// detail says so.
func ReportIfNoSpace(host, connection, path, detail string, foreignPaths bool) bool {
	if !ReportsNoSpace(detail) {
		return false
	}
	if observer := noSpaceObserver; observer != nil {
		if path == "" && !foreignPaths {
			path, _ = NoSpacePath(detail)
		}
		var known *string
		if path != "" {
			known = &path
		}
		observer(host, connection, known, strings.TrimSpace(detail))
	}
	return true
}

// WithWritesPath records the one target path this command writes, so a full
// disk is recorded against that path's filesystem even when the error does not
// name it.
func (c CommandSpec) WithWritesPath(path string) CommandSpec {
	c.writesPath = path
	return c
}

// WithWritesPathAt is WithWritesPath for a command that writes path on
// locator's target. A path inside a container is not a path of the host the
// failure is recorded against, so there, as with no locator, no path is stated.
func (c CommandSpec) WithWritesPathAt(locator *TargetsTargetLocator, path string) CommandSpec {
	if locator == nil {
		return c
	}
	if _, container := locator.ContainerEngine(); container {
		return c
	}
	return c.WithWritesPath(path)
}

// Wrapping marks a command that runs inner on the same host, such as through
// ssh or the Windows helper, as inner is marked: its purpose, the path it
// writes, whether its output is sensitive and whether only daemon shutdown may
// stop it. A nil inner leaves c as it is.
func (c CommandSpec) Wrapping(inner *CommandSpec) CommandSpec {
	if inner == nil {
		return c
	}
	c.Purpose = inner.Purpose
	c.identityProbe = inner.identityProbe
	c.SensitiveOutput = inner.SensitiveOutput
	c.writesPath = inner.writesPath
	c.shutdownOnly = c.shutdownOnly || inner.shutdownOnly
	return c
}

// containerHostFailure is the status of a command in a container that failed on
// the host: `podman exec` and `microvm exec` end with it when the engine itself
// failed. Docker and Apple's `container` have no status of their own for that.
const containerHostFailure = 125

// errorPaths says whose paths a command's errors name. Zero is the host's.
type errorPaths int

const (
	// containerExecErrorPaths are a container's, unless the command ended with
	// containerHostFailure.
	containerExecErrorPaths errorPaths = iota + 1
	// containerErrorPaths are a container's whatever the status.
	containerErrorPaths
)

// foreign reports whether the paths in the errors of a command that ended with
// status are not its host's.
func (p errorPaths) foreign(status int) bool {
	return p == containerErrorPaths || p == containerExecErrorPaths && status != containerHostFailure
}

// InContainer records that this command, or the last program of its pipeline,
// writes inside a container, so the paths in its errors are not the host's. A
// script that also writes on the host ends with containerHostFailure when that
// part failed, or the whole host is held. One that also copies into the container
// must not end with it when the copy failed (IntoContainer, CommandStepOf).
func (c CommandSpec) InContainer() CommandSpec {
	c.errorPaths = containerExecErrorPaths
	return c
}

// IntoContainer records that this command is one copy into a container with the
// engine's `cp` (ContainerUpload). `podman cp` ends with 125 whatever failed, so
// no status makes a path the host's.
func (c CommandSpec) IntoContainer() CommandSpec {
	c.errorPaths = containerErrorPaths
	return c
}

// WithWriterAt is InContainer when locator's target is a container.
func (c CommandSpec) WithWriterAt(locator *TargetsTargetLocator) CommandSpec {
	if _, container := locator.ContainerEngine(); container {
		return c.InContainer()
	}
	return c
}

// peerStderrTag starts each error line that came from the second host of a
// command that drives two.
const peerStderrTag = "mj-peer: "

// TagPeerStderr is the Bash command line script, which runs on another host
// over ssh, with each line of its stderr marked as that host's. Its stdin,
// stdout and, under pipefail, exit status are script's own. The marking needs
// nothing from the other host. WithStderrPeer names the host the marked lines
// are about.
func TagPeerStderr(script string) string {
	return "{ " + script + ` 2>&1 >&3 3>&- | while IFS= read -r line || [ -n "$line" ]; do printf '%s%s\n' ` +
		PosixQuote(peerStderrTag) + ` "$line"; done >&2 3>&-; } 3>&1`
}

// WithStderrPeer records that the error lines TagPeerStderr marked in this
// command's script are about peer rather than the host the command
// runs on.
func (c CommandSpec) WithStderrPeer(peer *SshTarget) CommandSpec {
	c.stderrPeer = peer.Destination
	c.stderrPeerConnection = StorageConnectionOf(peer)
	return c
}

// WithPeerWriterAt is WithWriterAt for the program on the host of
// WithStderrPeer. Its status must be the command's. A peer that sends the
// stream does not need this: its worker's errors name no path, so one that is
// named is the engine's.
func (c CommandSpec) WithPeerWriterAt(locator *TargetsTargetLocator) CommandSpec {
	if _, container := locator.ContainerEngine(); container {
		c.peerErrorPaths = containerExecErrorPaths
	}
	return c
}

// splitPeerStderr separates the lines TagPeerStderr marked, without their
// mark, from the command's own.
func splitPeerStderr(stderr string) (own, peer string) {
	var ownLines, peerLines strings.Builder
	for line := range strings.Lines(stderr) {
		if text, ok := strings.CutPrefix(line, peerStderrTag); ok {
			peerLines.WriteString(text)
		} else {
			ownLines.WriteString(line)
		}
	}
	return ownLines.String(), peerLines.String()
}

// observeCommandOutput is called by every process executor once a command
// has finished. It alone decides which host a failed command's errors are
// about, and whether the paths they name are that host's. The engine's errors
// share the stream of the command it runs in a container, but the status tells
// which of them failed.
func observeCommandOutput(command *CommandSpec, output *CommandOutput) {
	if output.Status == 0 {
		return
	}
	stderr := targetsLossyText(output.Stderr)
	host, connection := StorageHostOfDestination(command.SSHDestination), command.StorageConnection()
	if command.writesLocally {
		host, connection = LocalStorageHost, ""
	}
	if command.stderrPeer != "" {
		own, peer := splitPeerStderr(stderr)
		observeHostStderr(command, StorageHostOfDestination(&command.stderrPeer), command.stderrPeerConnection, "", peer, command.peerErrorPaths.foreign(output.Status))
		stderr = own
	}
	observeHostStderr(command, host, connection, command.writesPath, stderr, command.errorPaths.foreign(output.Status))
}

// sensitiveNoSpace is what is reported of a full disk that a command with
// SensitiveOutput names: the fact, and no word of what it printed.
const sensitiveNoSpace = "No space left on device"

func observeHostStderr(command *CommandSpec, host, connection, path, stderr string, foreignPaths bool) {
	if command.SensitiveOutput {
		if !ReportsNoSpace(stderr) {
			return
		}
		stderr = sensitiveNoSpace
	}
	if ReportIfNoSpace(host, connection, path, stderr, foreignPaths) {
		slog.Warn("target command failed because the disk is full", "stderr", strings.TrimSpace(stderr),
			"host", host, "connection", connection, "purpose", command.Purpose)
	}
}

// FilesystemSpace is one filesystem Mjolnir writes to on a target, as
// `df -Pk` reports it.
type FilesystemSpace struct {
	// Mount is where the filesystem is mounted on the target.
	Mount string `json:"mount"`
	// AvailableBytes is what an unprivileged writer can still use (`f_bavail`).
	AvailableBytes uint64 `json:"available_bytes"`
	TotalBytes     uint64 `json:"total_bytes"`
	// ReservedBytes the filesystem keeps back for root (ext4's reserve):
	// free, but not to Mjolnir's non-root writers.
	ReservedBytes uint64 `json:"reserved_bytes"`
	// Paths are the measured paths that live on this filesystem, normalized.
	// A write belongs to the filesystem of the longest of these that
	// contains it.
	Paths []string `json:"paths"`
	// QuotaLimited: AvailableBytes is the probing user's or group's disk
	// quota, which is smaller than the filesystem's free space.
	QuotaLimited bool `json:"quota_limited,omitempty"`
}

// MarshalJSON writes Paths as [] when empty, as serde does.
func (s FilesystemSpace) MarshalJSON() ([]byte, error) {
	type plain FilesystemSpace
	if s.Paths == nil {
		s.Paths = []string{}
	}
	return json.Marshal(plain(s))
}

// HostStorageSample is what one probe found on one host: every filesystem
// Mjolnir writes to there.
type HostStorageSample struct {
	Host string `json:"host"`
	// Connection is the SSH connection that took the sample
	// (StorageConnectionOf), empty for this machine. An SSH host reached by
	// several connections has one sample from each, and each replaces only
	// its own connection's earlier one on the storage board. The daemon does
	// not publish it here: the board's views carry it
	// (TargetStorageView.Connection).
	Connection string `json:"-"`
	// Home is the probing user's home, against which relative paths are read.
	Home        *string           `json:"home"`
	Filesystems []FilesystemSpace `json:"filesystems"`
	// UnmeasuredPaths names requested paths missing from a partial sample.
	// The board must not use readings elsewhere to clear their holds.
	UnmeasuredPaths []string `json:"-"`
}

// MarshalJSON writes Filesystems as [] when empty, as serde does.
func (s HostStorageSample) MarshalJSON() ([]byte, error) {
	type plain HostStorageSample
	if s.Filesystems == nil {
		s.Filesystems = []FilesystemSpace{}
	}
	return json.Marshal(plain(s))
}

// WriteReserveBytes is what a write must leave free for the sessions already
// running on the filesystem: their journals, logs and harness writes are what
// fail first on a full disk. A flat amount rather than a percentage, because
// 2% of a 4 TB disk would refuse writes with 80 GB free.
const WriteReserveBytes uint64 = 1 << 30

// LowSpaceBytes is the level below which a filesystem is shown as low on
// space; nothing is refused.
const LowSpaceBytes uint64 = 5 << 30

// StorageCondition is the storage owner's verdict on one filesystem. The
// order is Ok < Low < Full.
type StorageCondition string

const (
	StorageConditionOk  StorageCondition = "ok"
	StorageConditionLow StorageCondition = "low"
	// StorageConditionFull is below WriteReserveBytes, or a write to it
	// failed for lack of space since the last measurement. Writes are
	// refused and recovery waits.
	StorageConditionFull StorageCondition = "full"
)

// rank orders conditions as the Rust derive(Ord) does.
func (c StorageCondition) rank() int {
	switch c {
	case StorageConditionOk:
		return 0
	case StorageConditionLow:
		return 1
	default:
		return 2
	}
}

// Compare is the derived Ord::cmp: Ok < Low < Full.
func (c StorageCondition) Compare(other StorageCondition) int {
	return cmp.Compare(c.rank(), other.rank())
}

// FilesystemView is one filesystem with the storage owner's verdict.
type FilesystemView struct {
	FilesystemSpace
	Condition StorageCondition `json:"condition"`
	// NoSpaceDetail is the failed write that marked this filesystem full,
	// until a later measurement replaces it.
	NoSpaceDetail *string `json:"no_space_detail,omitempty"`
}

// MarshalJSON flattens the space beside the verdict, as serde's flatten does.
// (Without it the embedded FilesystemSpace.MarshalJSON would be promoted.)
func (v FilesystemView) MarshalJSON() ([]byte, error) {
	paths := v.Paths
	if paths == nil {
		paths = []string{}
	}
	return json.Marshal(struct {
		Mount          string           `json:"mount"`
		AvailableBytes uint64           `json:"available_bytes"`
		TotalBytes     uint64           `json:"total_bytes"`
		ReservedBytes  uint64           `json:"reserved_bytes"`
		Paths          []string         `json:"paths"`
		Condition      StorageCondition `json:"condition"`
		NoSpaceDetail  *string          `json:"no_space_detail,omitempty"`
	}{v.Mount, v.AvailableBytes, v.TotalBytes, v.ReservedBytes, paths, v.Condition, v.NoSpaceDetail})
}

// UnmarshalJSON reads the flattened space and the verdict.
func (v *FilesystemView) UnmarshalJSON(data []byte) error {
	var space FilesystemSpace
	type plainSpace FilesystemSpace
	if err := json.Unmarshal(data, (*plainSpace)(&space)); err != nil {
		return err
	}
	var rest struct {
		Condition     StorageCondition `json:"condition"`
		NoSpaceDetail *string          `json:"no_space_detail"`
	}
	if err := json.Unmarshal(data, &rest); err != nil {
		return err
	}
	*v = FilesystemView{FilesystemSpace: space, Condition: rest.Condition, NoSpaceDetail: rest.NoSpaceDetail}
	return nil
}

// TargetStorageView is the storage owner's published answer for one host.
type TargetStorageView struct {
	Host string `json:"host"`
	// Connection is the SSH connection (StorageConnectionOf) this view
	// measures; empty for this machine and for an older daemon's host-wide
	// view. The board has one view per host and connection (StorageViewFor).
	Connection            string           `json:"connection,omitempty"`
	Home                  *string          `json:"home"`
	Filesystems           []FilesystemView `json:"filesystems"`
	SampledAtEpochSeconds *uint64          `json:"sampled_at_epoch_seconds"`
	// HeldPaths are normalized paths with a failed write but no known
	// filesystem. Missing measurements alone never hold a path.
	HeldPaths []string `json:"held_paths,omitempty"`
	// UnattributedNoSpace is a write that failed for lack of space without
	// naming where. Every filesystem on the host counts as full until the
	// measurement it triggered says which one is.
	UnattributedNoSpace *string `json:"unattributed_no_space,omitempty"`
}

// MarshalJSON writes Filesystems as [] when empty, as serde does.
func (v TargetStorageView) MarshalJSON() ([]byte, error) {
	type plain TargetStorageView
	if v.Filesystems == nil {
		v.Filesystems = []FilesystemView{}
	}
	return json.Marshal(plain(v))
}

// TargetStorageViewEvaluate judges each filesystem of one host from its
// latest measurement and any failure since (Rust: TargetStorageView::evaluate).
func TargetStorageViewEvaluate(
	host string,
	home *string,
	filesystems []FilesystemSpace,
	sampledAtEpochSeconds *uint64,
	noSpace func(space *FilesystemSpace) *string,
	unattributedNoSpace *string,
) TargetStorageView {
	views := make([]FilesystemView, 0, len(filesystems))
	for i := range filesystems {
		space := &filesystems[i]
		noSpaceDetail := noSpace(space)
		condition := StorageConditionOk
		switch {
		case noSpaceDetail != nil || unattributedNoSpace != nil || space.AvailableBytes < WriteReserveBytes:
			condition = StorageConditionFull
		case space.AvailableBytes < LowSpaceBytes:
			condition = StorageConditionLow
		}
		copied := *space
		copied.Paths = append([]string(nil), space.Paths...)
		views = append(views, FilesystemView{FilesystemSpace: copied, Condition: condition, NoSpaceDetail: noSpaceDetail})
	}
	return TargetStorageView{
		Host:                  host,
		Home:                  home,
		Filesystems:           views,
		SampledAtEpochSeconds: sampledAtEpochSeconds,
		UnattributedNoSpace:   unattributedNoSpace,
	}
}

// MatchStoragePath selects the longest whole-component match among
// measured aliases and normalized paths awaiting a measurement. A known
// filesystem wins a tie. The caller normalizes path against the view's home.
func (v *TargetStorageView) MatchStoragePath(path string, pending iter.Seq[string]) (*FilesystemView, string) {
	var best *FilesystemView
	var missed string
	bestLength := -1
	for base := range pending {
		if len(base) > bestLength && pathWithin(path, base) {
			missed, bestLength = base, len(base)
		}
	}
	for i := range v.Filesystems {
		filesystem := &v.Filesystems[i]
		for _, base := range filesystem.Paths {
			if v.Home != nil && IsAbsoluteIncludingUNCForSSH(SshHostOsWindows, *v.Home) {
				base = NormalizeTargetPath(base, v.Home)
			}
			if len(base) >= bestLength && pathWithin(path, base) {
				best, bestLength, missed = filesystem, len(base), ""
			}
		}
	}
	return best, missed
}

// WriteLanding reports whether the board can judge a write. A hold can
// block the write even when the filesystem is still unknown.
func (v *TargetStorageView) WriteLanding(path string) (*FilesystemView, bool) {
	fs, held := v.MatchStoragePath(NormalizeTargetPath(path, v.Home), slices.Values(v.HeldPaths))
	return fs, fs != nil || held != "" || v.UnattributedNoSpace != nil
}

// FilesystemFor is the measured filesystem path lands on, if known.
func (v *TargetStorageView) FilesystemFor(path string) *FilesystemView {
	fs, _ := v.WriteLanding(path)
	return fs
}

// WorstFor is the worst filesystem among those paths land on.
func (v *TargetStorageView) WorstFor(paths []string) *FilesystemView {
	var worst *FilesystemView
	for _, path := range paths {
		if path == "" {
			continue
		}
		filesystem := v.FilesystemFor(path)
		if filesystem == nil {
			continue
		}
		// Rust's max_by_key keeps the last of equal maxima.
		if worst == nil || filesystem.Condition.rank() >= worst.Condition.rank() {
			worst = filesystem
		}
	}
	return worst
}

// Worst is the worst filesystem on the host, for a one-line summary.
func (v *TargetStorageView) Worst() *FilesystemView {
	var worst *FilesystemView
	for i := range v.Filesystems {
		filesystem := &v.Filesystems[i]
		if worst == nil {
			worst = filesystem
			continue
		}
		order := cmp.Compare(filesystem.Condition.rank(), worst.Condition.rank())
		if order == 0 {
			order = cmp.Compare(worst.AvailableBytes, filesystem.AvailableBytes)
		}
		// Rust's max_by keeps the last of equal maxima.
		if order >= 0 {
			worst = filesystem
		}
	}
	return worst
}

// FullFor is the full filesystem one of paths lands on, or every
// filesystem's stand-in while a failure is still unattributed.
func (v *TargetStorageView) FullFor(paths []string) *FilesystemView {
	worst := v.WorstFor(paths)
	if worst != nil && worst.Condition == StorageConditionFull {
		return worst
	}
	return nil
}

// failedWriteDetail is the raw error of the write that failed for lack of space
// on filesystem, or the connection's unattributed one. It is command output
// with host paths, so only the daemon log and `mj trace` show it.
func (v *TargetStorageView) failedWriteDetail(filesystem *FilesystemView) *string {
	if filesystem != nil && filesystem.NoSpaceDetail != nil {
		return filesystem.NoSpaceDetail
	}
	return v.UnattributedNoSpace
}

// Explanation reads "precision-3260 has 0 B free on /home (the filesystem
// reserves 24.69 GB more for root)". A full filesystem with room left says a
// write there, or on the host when no measurement placed it, failed for lack
// of space, without the write's raw error.
func (v *TargetStorageView) Explanation(filesystem *FilesystemView) string {
	return v.ExplanationWords(filesystem).English()
}

// ExplanationWords keeps the disk measurement and any write failure in one localizable explanation.
func (v *TargetStorageView) ExplanationWords(filesystem *FilesystemView) l10n.Message {
	free := FormatBytes(filesystem.AvailableBytes)
	var text l10n.Message
	if filesystem.QuotaLimited {
		text = l10n.Msg("%s has %s free on %s within its disk quota", v.Host, free, filesystem.Mount)
	} else {
		text = l10n.Msg("%s has %s free on %s", v.Host, free, filesystem.Mount)
	}
	if filesystem.ReservedBytes >= WriteReserveBytes {
		text = l10n.Msg("%s (the filesystem reserves %s more for root)", text, FormatBytes(filesystem.ReservedBytes))
	}
	if filesystem.Condition == StorageConditionFull && filesystem.AvailableBytes >= WriteReserveBytes {
		switch {
		case filesystem.NoSpaceDetail != nil:
			text = l10n.Msg("%s; a write there failed for lack of space", text)
		case v.UnattributedNoSpace != nil:
			// No measurement placed the failure, so it names the host, not this mount.
			text = l10n.Msg("%s; a write on %s failed for lack of space", text, v.Host)
		}
	}
	return text
}

// FilesystemLines is one line per filesystem: mount, free space, root
// reserve, and a flag on the full or low ones.
func (v *TargetStorageView) FilesystemLines() []string {
	lines := make([]string, 0, len(v.Filesystems))
	for _, filesystem := range v.Filesystems {
		line := fmt.Sprintf("%s: %s free", filesystem.Mount, FormatBytes(filesystem.AvailableBytes))
		if filesystem.ReservedBytes >= WriteReserveBytes {
			line += fmt.Sprintf(", %s reserved for root", FormatBytes(filesystem.ReservedBytes))
		}
		switch filesystem.Condition {
		case StorageConditionFull:
			line += " (full)"
		case StorageConditionLow:
			line += " (low)"
		case StorageConditionOk:
		}
		lines = append(lines, line)
	}
	return lines
}

// ShortStatus is a short summary of every filesystem, such as "/: 41.0 GB ·
// /home: 0 B full".
func (v *TargetStorageView) ShortStatus() string {
	if len(v.Filesystems) == 0 {
		return "free space unknown"
	}
	parts := make([]string, 0, len(v.Filesystems))
	for _, filesystem := range v.Filesystems {
		free := FormatBytes(filesystem.AvailableBytes)
		switch filesystem.Condition {
		case StorageConditionFull:
			parts = append(parts, fmt.Sprintf("%s %s full", filesystem.Mount, free))
		case StorageConditionLow:
			parts = append(parts, fmt.Sprintf("%s %s low", filesystem.Mount, free))
		default:
			parts = append(parts, fmt.Sprintf("%s %s", filesystem.Mount, free))
		}
	}
	return strings.Join(parts, " · ")
}

// ProblemFor is "disk full: precision-3260 has 0 B free on /home …" when one
// of paths lands on a full filesystem.
func (v *TargetStorageView) ProblemFor(paths []string) (string, bool) {
	words, ok := v.problemWordsFor(paths)
	return words.English(), ok
}

func (v *TargetStorageView) problemWordsFor(paths []string) (l10n.Message, bool) {
	if filesystem := v.FullFor(paths); filesystem != nil {
		return l10n.Msg("disk full: %s", v.ExplanationWords(filesystem)), true
	}
	if v.UnattributedNoSpace != nil || len(v.HeldPaths) != 0 {
		for _, path := range paths {
			if path == "" {
				continue
			}
			if fs, known := v.WriteLanding(path); known && fs == nil {
				return l10n.Msg("disk full: %s", v.failedWriteExplanationWords()), true
			}
		}
	}
	return l10n.Message{}, false
}

func (v *TargetStorageView) failedWriteExplanationWords() l10n.Message {
	return l10n.Msg("%s ran out of disk space: a write failed for lack of space", v.Host)
}

// RefuseWrite is the refusal for a write of bytes (zero when the size is
// unknown) to path, or false when it fits beside WriteReserveBytes or the
// path's filesystem has not been measured.
//
// A lifecycle failure notice publishes the refusal's words to every reader, so
// they name the host, the free space and what to do, but no mount and not the
// failed write, whose error is raw command output with host paths. They name no
// amount to free: the check is an estimate (a write of unknown size counts as
// none, an archive is checked without what it unpacks), so no amount it gives
// is sure to be enough. The wrapped cause includes the operation, mount,
// root reserve and raw failed write for the daemon log and `mj trace`.
func (v *TargetStorageView) RefuseWrite(path string, bytes uint64, what string) (Refusal, bool) {
	needed := bytes + WriteReserveBytes
	if needed < bytes {
		needed = math.MaxUint64
	}
	var explanation string
	var words l10n.Message
	local := v.onDaemonHost()
	filesystem, known := v.WriteLanding(path)
	if filesystem != nil {
		if filesystem.Condition != StorageConditionFull && filesystem.AvailableBytes >= needed {
			return Refusal{}, false
		}
		explanation = v.Explanation(filesystem)
		free, reserve := FormatBytes(filesystem.AvailableBytes), FormatBytes(WriteReserveBytes)
		switch {
		case filesystem.AvailableBytes >= needed:
			// Room by the measurement, but a write since failed for lack of space.
			words = v.failedWriteWords()
		case filesystem.QuotaLimited && local:
			words = l10n.Msg("The disk quota on the computer that runs Mjolnir has %s left, which is not enough for this write and the %s Mjolnir keeps free for running sessions. Free space within the quota, or raise it, to continue.", free, reserve)
		case filesystem.QuotaLimited:
			words = l10n.Msg("The disk quota on %s has %s left, which is not enough for this write and the %s Mjolnir keeps free for running sessions. Free space within the quota, or raise it, to continue.", v.Host, free, reserve)
		case local:
			words = l10n.Msg("A disk on the computer that runs Mjolnir has %s free, which is not enough for this write and the %s Mjolnir keeps free for running sessions. Free space on it to continue.", free, reserve)
		default:
			words = l10n.Msg("A disk on %s has %s free, which is not enough for this write and the %s Mjolnir keeps free for running sessions. Free space there to continue.", v.Host, free, reserve)
		}
	} else {
		if !known {
			return Refusal{}, false
		}
		explanation = v.failedWriteExplanationWords().English()
		words = v.failedWriteWords()
	}
	size := ""
	if bytes > 0 {
		size = fmt.Sprintf(" (%s)", FormatBytes(bytes))
	}
	if raw := v.failedWriteDetail(filesystem); raw != nil {
		explanation += "; the write that failed: " + *raw
	}
	detail := fmt.Errorf("cannot %s%s: %s; Mjolnir keeps %s free for running sessions", what, size, explanation, FormatBytes(WriteReserveBytes))
	refusal := RefusalPreconditionMsg(words)
	refusal.source = detail
	return refusal, true
}

// onDaemonHost is whether this is the board's view of the machine the daemon
// runs on, (LocalStorageHost, ""): an SSH host named `local` has a connection.
func (v *TargetStorageView) onDaemonHost() bool {
	return v.Host == LocalStorageHost && v.Connection == ""
}

// failedWriteWords is RefuseWrite's words for a write that failed for lack of
// space where the board cannot say how much is free.
func (v *TargetStorageView) failedWriteWords() l10n.Message {
	if v.onDaemonHost() {
		return l10n.Msg("A write on the computer that runs Mjolnir failed for lack of space. Free space on it to continue.")
	}
	return l10n.Msg("A write on %s failed for lack of space. Free space there to continue.", v.Host)
}

// CapacityStorageViews keeps the last measurements of a fleet's planned
// connections across timeouts. Other logins to the same host may see
// different filesystems and quotas.
func CapacityStorageViews(target *DeploymentCapacityTarget, state *TargetCapacityState, views []TargetStorageView) []*TargetStorageView {
	// A host can answer with storage alone. Until this route has answered,
	// keep hiding old readings across a change of connection.
	hostAnswered := target.Kind == DeploymentCapacityKindHost && len(target.StorageProbes) != 0 &&
		(len(target.Probes) == 0 || state.HasAnswered())
	if state.Usage == nil && !hostAnswered {
		return nil
	}
	if target.Kind == DeploymentCapacityKindHost {
		var members []*TargetStorageView
		for i := range views {
			if target.Local && views[i].Host == target.Host && views[i].Connection == "" ||
				!target.Local && target.StableIdentity != nil && slices.Contains(target.StableIdentity.StorageConnections, views[i].Connection) {
				members = append(members, &views[i])
			}
		}
		if len(members) > 1 {
			merged := mergeConnectionViews(members)
			return []*TargetStorageView{&merged}
		}
		return members
	}
	type key struct{ host, connection string }
	planned := make(map[key]bool, len(target.StorageProbes))
	for _, probe := range target.StorageProbes {
		planned[key{StorageHostOfDestination(probe.SSHDestination), probe.StorageConnection()}] = true
	}
	return groupStorageViews(views, func(view *TargetStorageView) bool {
		return planned[key{view.Host, view.Connection}]
	})
}

// StorageViewFor is the one rule that picks the view a write or a session's
// disk verdict reads: the view of exactly (host, connection), the same key the
// storage board uses, or nil. A host measured only through other connections
// gives nil, "not measured", and never another connection's view: this
// machine's (local, "") is not an SSH host named `local`.
func StorageViewFor(views []TargetStorageView, host, connection string) *TargetStorageView {
	for index := range views {
		if view := &views[index]; view.Host == host && view.Connection == connection {
			return view
		}
	}
	return nil
}

// HostStorageViews are the views a row that stands for hosts shows: one per
// host, the host's connection views merged. Only a display reads it; a
// decision asks StorageViewFor for one connection's view.
//
// Per mount the merge keeps the reading with the worst condition, then less
// room, then the quota-limited one on a tie. The merged view keeps a
// connection's unattributed hold as its own, so Explanation reports it on the
// host rather than on a mount.
func HostStorageViews(views []TargetStorageView, hosts []string) []*TargetStorageView {
	return groupStorageViews(views, func(view *TargetStorageView) bool {
		return slices.Contains(hosts, view.Host)
	})
}

func groupStorageViews(views []TargetStorageView, include func(*TargetStorageView) bool) []*TargetStorageView {
	var order []string
	byHost := map[string][]*TargetStorageView{}
	for index := range views {
		if !include(&views[index]) {
			continue
		}
		host := views[index].Host
		if _, known := byHost[host]; !known {
			order = append(order, host)
		}
		byHost[host] = append(byHost[host], &views[index])
	}
	out := make([]*TargetStorageView, 0, len(order))
	for _, host := range order {
		if connections := byHost[host]; len(connections) == 1 {
			out = append(out, connections[0])
		} else {
			merged := mergeConnectionViews(connections)
			out = append(out, &merged)
		}
	}
	return out
}

// oldestStorageSample dates a display by the oldest reading it includes.
// A successful probe through one login cannot refresh another login's figures.
func oldestStorageSample(views []*TargetStorageView) *uint64 {
	var oldest *uint64
	for _, view := range views {
		if at := view.SampledAtEpochSeconds; at != nil && (oldest == nil || *at < *oldest) {
			oldest = at
		}
	}
	return oldest
}

// mergeConnectionViews is HostStorageViews' merge of one host's connection
// views.
func mergeConnectionViews(connections []*TargetStorageView) TargetStorageView {
	merged := TargetStorageView{
		Host:                  connections[0].Host,
		Filesystems:           []FilesystemView{},
		SampledAtEpochSeconds: oldestStorageSample(connections),
	}
	for _, view := range connections {
		if merged.Home == nil {
			merged.Home = view.Home
		}
		if merged.UnattributedNoSpace == nil {
			merged.UnattributedNoSpace = view.UnattributedNoSpace
		}
		for _, filesystem := range view.Filesystems {
			filesystem.Paths = slices.Clone(filesystem.Paths)
			index := slices.IndexFunc(merged.Filesystems, func(known FilesystemView) bool { return known.Mount == filesystem.Mount })
			if index < 0 {
				merged.Filesystems = append(merged.Filesystems, filesystem)
				continue
			}
			known := &merged.Filesystems[index]
			paths := known.Paths
			if cmp.Or(
				-cmp.Compare(filesystem.Condition.rank(), known.Condition.rank()),
				cmp.Compare(filesystem.AvailableBytes, known.AvailableBytes),
				-boolRank(filesystem.QuotaLimited)+boolRank(known.QuotaLimited),
			) < 0 {
				*known = filesystem
			}
			known.Paths = paths
			for _, path := range filesystem.Paths {
				if !slices.Contains(known.Paths, path) {
					known.Paths = append(known.Paths, path)
				}
			}
		}
	}
	return merged
}

func boolRank(value bool) int {
	if value {
		return 1
	}
	return 0
}

// StorageProbeScript is shell that prints the probing user's home and clock,
// then measures each path given as an argument at its nearest existing
// ancestor: `storage=<avail-kib>\t<total-kib>\t<used-kib>\t<mount>\t<path>`.
// `df -Pk` is POSIX, so it reads the same on Linux and macOS; its "Available"
// column is what a non-root user can write. The ancestor walk ends whenever
// a step fails or makes no progress, so a host without `dirname` cannot spin
// it.
//
// `df` does not see a user or group quota (statfs reports XFS and ext4
// project quotas already), so where Linux quota-tools are installed each
// filesystem's quota rows follow as `quota=<mount>\t<the nine columns>`.
// Elsewhere `quota` is absent or rejects these options, and prints nothing.
const StorageProbeScript = `
printf 'home=%s\n' "$HOME"
printf 'now=%s\n' "$(date +%s)"
for hel_path in "$@"; do
    hel_probe=$hel_path
    while [ ! -e "$hel_probe" ]; do
        hel_parent=$(dirname -- "$hel_probe") || break
        [ "$hel_parent" != "$hel_probe" ] || break
        hel_probe=$hel_parent
    done
    hel_row=$(df -Pk -- "$hel_probe" 2>/dev/null | awk -v hel_path="$hel_path" 'NR == 2 { mount = $6; for (i = 7; i <= NF; i++) mount = mount " " $i; printf "storage=%s\t%s\t%s\t%s\t%s\n", $4, $2, $3, mount, hel_path }')
    [ -n "$hel_row" ] || continue
    printf '%s\n' "$hel_row"
    command -v quota >/dev/null 2>&1 || continue
    hel_mount=$(printf '%s\n' "$hel_row" | cut -f4)
    LC_ALL=C quota -ug -w -p -v --show-mntpoint --hide-device -f "$hel_mount" 2>/dev/null | awk -v hel_mount="$hel_mount" '$1 == hel_mount && NF == 9 { printf "quota=%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", $1, $2, $3, $4, $5, $6, $7, $8, $9 }'
done
`

// ParseStorageLines parses the POSIX storage probe output into the probing user's
// home and one entry per filesystem, each listing the measured paths on it.
func ParseStorageLines(output []byte) (home *string, filesystems []FilesystemSpace) {
	text := targetsLossyText(output)
	lines := targetsLines(text)
	for _, line := range lines {
		if value, ok := strings.CutPrefix(line, "home="); ok {
			value = strings.TrimSpace(value)
			if strings.HasPrefix(value, "/") {
				home = &value
			}
			break
		}
	}
	saturatingMul := func(value uint64) uint64 {
		if value > math.MaxUint64/1024 {
			return math.MaxUint64
		}
		return value * 1024
	}
	saturatingSub := func(left, right uint64) uint64 {
		if right > left {
			return 0
		}
		return left - right
	}
	for _, line := range lines {
		row, ok := strings.CutPrefix(line, "storage=")
		if !ok {
			continue
		}
		fields := strings.Split(row, "\t")
		if len(fields) != 5 {
			continue
		}
		available, err1 := strconv.ParseUint(fields[0], 10, 64)
		total, err2 := strconv.ParseUint(fields[1], 10, 64)
		used, err3 := strconv.ParseUint(fields[2], 10, 64)
		if err1 != nil || err2 != nil || err3 != nil {
			continue
		}
		placeMeasuredPath(&filesystems, FilesystemSpace{
			Mount:          fields[3],
			AvailableBytes: saturatingMul(available),
			TotalBytes:     saturatingMul(total),
			ReservedBytes:  saturatingMul(saturatingSub(saturatingSub(total, used), available)),
			Paths:          []string{NormalizeTargetPath(fields[4], home)},
		})
	}
	var now *uint64
	for _, line := range lines {
		if value, ok := strings.CutPrefix(line, "now="); ok {
			if parsed, ok := parseRustUnsigned(strings.TrimSpace(value)); ok {
				now = &parsed
			}
			break
		}
	}
	for _, line := range lines {
		row, ok := strings.CutPrefix(line, "quota=")
		if !ok {
			continue
		}
		mount, room, ok := quotaRoomBytes(row, now)
		if !ok {
			continue
		}
		for index := range filesystems {
			if filesystems[index].Mount == mount && room < filesystems[index].AvailableBytes {
				filesystems[index].AvailableBytes = room
				filesystems[index].QuotaLimited = true
			}
		}
	}
	if filesystems == nil {
		filesystems = []FilesystemSpace{}
	}
	return home, filesystems
}

// quotaRoomBytes is what one `quota -w -p -v` row (mount, then blocks,
// quota, limit and grace for space and for files; KiB, grace as epoch
// seconds, 0 when none) still lets its user or group write, or false when it
// sets no limit. A soft limit whose grace has run out stops writes like a
// hard one; without the probe's clock an expired grace cannot be told apart,
// so the hard limit decides.
func quotaRoomBytes(row string, now *uint64) (string, uint64, bool) {
	fields := strings.Split(row, "\t")
	mount, rest := fields[0], fields[1:]
	if len(rest) != 8 {
		return "", 0, false
	}
	var numbers [8]uint64
	for index, field := range rest {
		// `quota` marks a usage over its soft limit with `*`.
		value, ok := parseRustUnsigned(strings.TrimRight(field, "*"))
		if !ok {
			return "", 0, false
		}
		numbers[index] = value
	}
	blocks, soft, hard, grace := numbers[0], numbers[1], numbers[2], numbers[3]
	files, fileSoft, fileHard, fileGrace := numbers[4], numbers[5], numbers[6], numbers[7]
	expired := func(grace uint64) bool { return grace != 0 && now != nil && grace <= *now }
	filesStopped := (fileHard != 0 && files >= fileHard) || (fileSoft != 0 && files > fileSoft && expired(fileGrace))
	blocksStopped := soft != 0 && blocks > soft && expired(grace)
	var roomKiB uint64
	switch {
	case filesStopped || blocksStopped:
		roomKiB = 0
	case hard != 0:
		if hard > blocks {
			roomKiB = hard - blocks
		}
	default:
		return "", 0, false
	}
	if roomKiB > math.MaxUint64/1024 {
		return mount, math.MaxUint64, true
	}
	return mount, roomKiB * 1024, true
}

// SameStorageTarget compares probe sources. Two targets can share an
// SSH transport but need different commands for their configured OS.
func SameStorageTarget(left, right SshTarget) bool {
	return left.Os == right.Os && SameSshTarget(&left, &right)
}

// StorageConnectionOf names the SSH connection a storage probe or command
// reaches: the hex SHA-256 of its OS and connection key, the destination and every
// `ssh` argument, so two targets that differ in any of them (a `-o HostName`,
// a port, a configuration file) are different connections, each with its own
// home, quota and disk. It is opaque: it holds none of the key's text, so it
// can be logged and cross the wire. Empty for this machine, which has one.
func StorageConnectionOf(ssh *SshTarget) string {
	if ssh == nil {
		return ""
	}
	key := connectionKey(ssh, SshTrafficClassControl)
	// Keep existing POSIX keys. Windows can share the transport but measures
	// different paths with a different probe.
	if ssh.Os.IsWindows() {
		key = "windows\x00" + key
	}
	digest := sha256.Sum256([]byte(key))
	return LowerHex(digest[:])
}

// StorageConnection is the connection (StorageConnectionOf) this command's
// storage failures are charged to, and the key of what is held per connection;
// empty for a command run on this machine. A storage owner recorded on the
// command (WithStorageOwner, or the identity captured when its SSH session was
// leased) comes first, then the command's own SSH session.
func (c *CommandSpec) StorageConnection() string {
	if c.storageConnection != "" {
		return c.storageConnection
	}
	if c.SSHSession != nil {
		return StorageConnectionOf(&c.SSHSession.Target)
	}
	return ""
}

// WithStorageOwner charges this command's storage failures to the connection
// of owner, when the command reaches the host through a different spelling of
// it, such as a copy of owner with an option added for transport.
func (c CommandSpec) WithStorageOwner(owner *SshTarget) CommandSpec {
	c.storageConnection = StorageConnectionOf(owner)
	return c
}

// releaseSSHSession is the one place a leased command lets go of its SSH
// session, keeping the connection it was charged to: the executors clear
// SSHSession before the command finishes, and observeCommandOutput reads the
// connection afterwards.
func (c *CommandSpec) releaseSSHSession() {
	c.storageConnection = c.StorageConnection()
	c.SSHSession = nil
}

// placeMeasuredPath adds one measurement, a filesystem holding one path,
// keeping one entry per filesystem and the first reading of each.
func placeMeasuredPath(filesystems *[]FilesystemSpace, measured FilesystemSpace) {
	for i := range *filesystems {
		known := &(*filesystems)[i]
		if known.Mount != measured.Mount {
			continue
		}
		for _, path := range measured.Paths {
			if !slices.Contains(known.Paths, path) {
				known.Paths = append(known.Paths, path)
			}
		}
		return
	}
	*filesystems = append(*filesystems, measured)
}
