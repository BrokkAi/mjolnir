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
// Paths are target text (POSIX on every target Mjolnir writes to), so they
// are interpreted here, at that boundary, and nowhere else.

package core

import (
	"cmp"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
)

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
		strings.Contains(lower, "os error 28)") ||
		strings.Contains(lower, "disk quota exceeded") {
		return true
	}
	if _, ok := tarShortWriteFile(text); ok {
		return true
	}
	words := strings.FieldsFunc(lower, func(character rune) bool {
		return !(character < 0x80 && (character >= 'a' && character <= 'z' || character >= 'A' && character <= 'Z' ||
			character >= '0' && character <= '9' || strings.ContainsRune("_-./", character)))
	})
	for _, word := range words {
		if word == "enospc" || word == "edquot" {
			return true
		}
	}
	return false
}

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
// storage.
type SessionStoragePaths struct {
	Host       string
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

// ViewIn is the board's view of the session's host, nil when views has none.
func (p *SessionStoragePaths) ViewIn(views []TargetStorageView) *TargetStorageView {
	for index := range views {
		if views[index].Host == p.Host {
			return &views[index]
		}
	}
	return nil
}

// ProblemIn is the sentence for a full filesystem the worker or its harness
// writes to, from the board views.
func (p *SessionStoragePaths) ProblemIn(views []TargetStorageView) (string, bool) {
	view := p.ViewIn(views)
	if view == nil {
		return "", false
	}
	return view.ProblemFor(p.All())
}

// SessionStorage is the storage paths of session, whose checkout is the one
// its environment owner holds (a sub-agent works in its owner's). It fails when
// the session recorded no target or this state has no binding for it, so a
// caller never guesses from the record alone.
func (s *StateState) SessionStorage(session *SessionRecord) (SessionStoragePaths, error) {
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

// NormalizeTargetPath is a target path as the board compares it: absolute
// against home, without a trailing slash. `~/x` and `x` are home-relative, as
// for ssh and scp.
func NormalizeTargetPath(path string, home *string) string {
	path = strings.TrimSpace(path)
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

// NoSpaceObserver is told that a write failed on host because its disk is
// full. path is where that write landed, when it is known.
type NoSpaceObserver func(host string, path *string, detail string)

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
// disk on host is full. path is where the command writes; when it is empty, the
// path detail names is used, which is cut short at a space unless it is quoted.
// foreignPaths says that detail names paths of a container and not of host, so
// they are not used. Returns whether detail says so.
func ReportIfNoSpace(host, path, detail string, foreignPaths bool) bool {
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
		observer(host, known, strings.TrimSpace(detail))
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
// command's script are about destination rather than the host the command
// runs on.
func (c CommandSpec) WithStderrPeer(destination string) CommandSpec {
	c.stderrPeer = destination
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
	host := StorageHostOfDestination(command.SSHDestination)
	if command.writesLocally {
		host = LocalStorageHost
	}
	if command.stderrPeer != "" {
		own, peer := splitPeerStderr(stderr)
		observeHostStderr(command, StorageHostOfDestination(&command.stderrPeer), "", peer, command.peerErrorPaths.foreign(output.Status))
		stderr = own
	}
	observeHostStderr(command, host, command.writesPath, stderr, command.errorPaths.foreign(output.Status))
}

// sensitiveNoSpace is what is reported of a full disk that a command with
// SensitiveOutput names: the fact, and no word of what it printed.
const sensitiveNoSpace = "No space left on device"

func observeHostStderr(command *CommandSpec, host, path, stderr string, foreignPaths bool) {
	if command.SensitiveOutput {
		if !ReportsNoSpace(stderr) {
			return
		}
		stderr = sensitiveNoSpace
	}
	if ReportIfNoSpace(host, path, stderr, foreignPaths) {
		slog.Warn("target command failed because the disk is full", "stderr", strings.TrimSpace(stderr),
			"host", host, "purpose", command.Purpose)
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
	// Source is the SSH connection that took the sample (StorageSourceOf),
	// empty for this machine. An SSH host reached by several connections
	// has one sample from each, and each replaces only its own source's
	// earlier one on the storage board. The daemon does not publish it.
	Source string `json:"-"`
	// Home is the probing user's home, against which relative paths are read.
	Home        *string           `json:"home"`
	Filesystems []FilesystemSpace `json:"filesystems"`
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
	Host                  string           `json:"host"`
	Home                  *string          `json:"home"`
	Filesystems           []FilesystemView `json:"filesystems"`
	SampledAtEpochSeconds *uint64          `json:"sampled_at_epoch_seconds"`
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

// FilesystemFor is the filesystem path lands on: the one holding the longest
// measured path that contains it.
func (v *TargetStorageView) FilesystemFor(path string) *FilesystemView {
	path = NormalizeTargetPath(path, v.Home)
	var best *FilesystemView
	bestLength := -1
	for i := range v.Filesystems {
		filesystem := &v.Filesystems[i]
		for _, base := range filesystem.Paths {
			// Rust's max_by_key keeps the last of equal maxima.
			if pathWithin(path, base) && len(base) >= bestLength {
				best, bestLength = filesystem, len(base)
			}
		}
	}
	return best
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

// Explanation reads "precision-3260 has 0 B free on /home (the filesystem
// reserves 24.69 GB more for root)".
func (v *TargetStorageView) Explanation(filesystem *FilesystemView) string {
	text := fmt.Sprintf("%s has %s free on %s", v.Host, FormatBytes(filesystem.AvailableBytes), filesystem.Mount)
	if filesystem.QuotaLimited {
		text += " within its disk quota"
	}
	if filesystem.ReservedBytes >= WriteReserveBytes {
		text += fmt.Sprintf(" (the filesystem reserves %s more for root)", FormatBytes(filesystem.ReservedBytes))
	}
	if filesystem.Condition == StorageConditionFull && filesystem.AvailableBytes >= WriteReserveBytes {
		detail := filesystem.NoSpaceDetail
		if detail == nil {
			detail = v.UnattributedNoSpace
		}
		if detail != nil {
			text += "; a write failed: " + *detail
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
	if filesystem := v.FullFor(paths); filesystem != nil {
		return "disk full: " + v.Explanation(filesystem), true
	}
	// A failure no measurement has placed yet holds every path.
	explanation, ok := v.unattributedExplanation()
	if !ok || !slices.ContainsFunc(paths, func(path string) bool { return path != "" }) {
		return "", false
	}
	return "disk full: " + explanation, true
}

// unattributedExplanation is "host ran out of disk space: …" for a failure no
// measurement has placed on a filesystem yet.
func (v *TargetStorageView) unattributedExplanation() (string, bool) {
	if v.UnattributedNoSpace == nil {
		return "", false
	}
	return v.Host + " ran out of disk space: " + *v.UnattributedNoSpace, true
}

// RefuseWrite is the refusal for a write of bytes (zero when the size is
// unknown) to path, or false when it fits beside WriteReserveBytes or the
// path's filesystem has not been measured.
func (v *TargetStorageView) RefuseWrite(path string, bytes uint64, what string) (string, bool) {
	var explanation string
	if filesystem := v.FilesystemFor(path); filesystem != nil {
		needed := bytes + WriteReserveBytes
		if needed < bytes {
			needed = math.MaxUint64
		}
		if filesystem.Condition != StorageConditionFull && filesystem.AvailableBytes >= needed {
			return "", false
		}
		explanation = v.Explanation(filesystem)
	} else {
		unattributed, ok := v.unattributedExplanation()
		if !ok {
			return "", false
		}
		explanation = unattributed
	}
	size := ""
	if bytes > 0 {
		size = fmt.Sprintf(" (%s)", FormatBytes(bytes))
	}
	return fmt.Sprintf("Cannot %s%s: %s. Mjolnir keeps %s free for running sessions; free space on %s to continue.",
		what, size, explanation, FormatBytes(WriteReserveBytes), v.Host), true
}

// CapacityStorageHosts are the storage hosts a capacity row stands for: the
// host itself, or each instance a fleet's last reading measured. A row with no
// reading has none: storage is kept by host name, so what is known for that
// name can be from another machine the name reached before.
func CapacityStorageHosts(target *DeploymentCapacityTarget, usage *DeploymentCapacityUsage) []string {
	if usage == nil {
		return nil
	}
	if target.Kind == DeploymentCapacityKindHost {
		return []string{target.Host}
	}
	hosts := make([]string, 0, len(usage.Storage))
	for _, sample := range usage.Storage {
		hosts = append(hosts, sample.Host)
	}
	return hosts
}

// ViewsFor are the views a row that stands for hosts shows.
func ViewsFor(views []TargetStorageView, hosts []string) []*TargetStorageView {
	var out []*TargetStorageView
	for i := range views {
		for _, host := range hosts {
			if views[i].Host == host {
				out = append(out, &views[i])
				break
			}
		}
	}
	return out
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

// ParseStorageLines parses StorageProbeScript output into the probing user's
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

// StorageSourceOf names the connection a storage probe runs through, as
// HostStorageSample.Source: its destination and `ssh` arguments, which can
// change the user, port or route. Empty for a command run on this machine.
func StorageSourceOf(command *CommandSpec) string {
	if command.SSHSession == nil {
		return ""
	}
	return connectionKey(&command.SSHSession.Target, SshTrafficClassControl)
}

// MergeFilesystems is the filesystems of several samples of one host, one
// entry per mount holding the paths every sample measured on it. Where two
// samples measured a mount, the one with less room describes it: each
// login's disk quota can leave it less than the filesystem has free, and on
// a tie the quota-limited one does, so the quota stays visible.
//
// Each path belongs to one filesystem. A login that cannot enter a
// directory measures a path below it at an ancestor's filesystem, so where
// samples place a path on several, a mount inside another wins over it;
// between mounts neither holds, the one with less room does. A filesystem
// left with none of the paths it was measured for is dropped.
func MergeFilesystems(samples [][]FilesystemSpace) []FilesystemSpace {
	merged := []FilesystemSpace{}
	for _, filesystems := range samples {
		for _, measured := range filesystems {
			index := slices.IndexFunc(merged, func(known FilesystemSpace) bool { return known.Mount == measured.Mount })
			if index < 0 {
				measured.Paths = slices.Clone(measured.Paths)
				merged = append(merged, measured)
				continue
			}
			known := &merged[index]
			paths := known.Paths
			if measured.AvailableBytes < known.AvailableBytes ||
				measured.AvailableBytes == known.AvailableBytes && measured.QuotaLimited && !known.QuotaLimited {
				*known = measured
				known.Paths = paths
			}
			for _, path := range measured.Paths {
				if !slices.Contains(known.Paths, path) {
					known.Paths = append(known.Paths, path)
				}
			}
		}
	}
	return withOneFilesystemPerPath(merged)
}

// withOneFilesystemPerPath keeps each path of filesystems on the filesystem
// it belongs to (MergeFilesystems), whatever order they come in.
func withOneFilesystemPerPath(filesystems []FilesystemSpace) []FilesystemSpace {
	holders := map[string][]int{}
	for index := range filesystems {
		for _, path := range filesystems[index].Paths {
			holders[path] = append(holders[path], index)
		}
	}
	owner := map[string]int{}
	for path, candidates := range holders {
		if len(candidates) == 1 {
			continue
		}
		// A mount that holds another candidate's was reached by walking up.
		innermost := slices.DeleteFunc(slices.Clone(candidates), func(outer int) bool {
			return slices.ContainsFunc(candidates, func(inner int) bool {
				return filesystems[inner].Mount != filesystems[outer].Mount && pathWithin(filesystems[inner].Mount, filesystems[outer].Mount)
			})
		})
		owner[path] = slices.MinFunc(innermost, func(left, right int) int {
			a, b := &filesystems[left], &filesystems[right]
			return cmp.Or(cmp.Compare(a.AvailableBytes, b.AvailableBytes), -compareBool(a.QuotaLimited, b.QuotaLimited), cmp.Compare(a.Mount, b.Mount))
		})
	}
	if len(owner) == 0 {
		return filesystems
	}
	kept := make([]FilesystemSpace, 0, len(filesystems))
	for index, filesystem := range filesystems {
		measured := len(filesystem.Paths) != 0
		filesystem.Paths = slices.DeleteFunc(filesystem.Paths, func(path string) bool {
			holder, shared := owner[path]
			return shared && holder != index
		})
		if measured && len(filesystem.Paths) == 0 {
			continue
		}
		kept = append(kept, filesystem)
	}
	return kept
}

// compareBool orders false before true.
func compareBool(left, right bool) int {
	switch {
	case left == right:
		return 0
	case right:
		return -1
	default:
		return 1
	}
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
