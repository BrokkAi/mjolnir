// Port of mj-session-runtime/src/checkpoint_transfer.rs.

// Controller-side checkpoint transport and verified teardown gates.

package sessionruntime

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// ExportStdinCommand exports by streaming the spec to the worker's standard
// input.
//
// Every wrapper this builds keeps the target's stdin attached: the container
// engines are invoked with `exec -i` and `ssh` forwards stdin by default.
//
// The spec crosses SSH gzipped. The decompression runs in the SSH shell, so it
// works with any worker version.
func ExportStdinCommand(locator *core.TargetsTargetLocator, sessionID string) (core.CommandSpec, error) {
	command, err := ExportCommand(locator, sessionID, checkpoint.ExportSpecStdin)
	if err != nil {
		return core.CommandSpec{}, err
	}
	return command.GzipSSHStdin(), nil
}

func SuspendPreflightStdinCommand(locator *core.TargetsTargetLocator, sessionID string) (core.CommandSpec, error) {
	return SuspendPreflightStdinCommandWithBinary(locator, sessionID, "hel")
}

func SuspendPreflightStdinCommandWithBinary(locator *core.TargetsTargetLocator, sessionID string, binaryName string) (core.CommandSpec, error) {
	return workerBinaryStdinCommand(locator, sessionID, binaryName, "suspend-preflight", "suspend preflight target")
}

func ResolveSuspendBlockersStdinCommand(locator *core.TargetsTargetLocator, sessionID string) (core.CommandSpec, error) {
	return ResolveSuspendBlockersStdinCommandWithBinary(locator, sessionID, "hel")
}

func ResolveSuspendBlockersStdinCommandWithBinary(locator *core.TargetsTargetLocator, sessionID string, binaryName string) (core.CommandSpec, error) {
	return workerBinaryStdinCommand(locator, sessionID, binaryName, "resolve-suspend-blockers", "resolve suspend blockers target")
}

// workerBinaryStdinCommand is the shared body of the two commands that name
// the worker binary and read the spec from standard input.
func workerBinaryStdinCommand(locator *core.TargetsTargetLocator, sessionID string, binaryName string, subcommand string, purpose string) (core.CommandSpec, error) {
	if binaryName == "" || strings.Contains(binaryName, "/") || strings.Contains(binaryName, "..") {
		return core.CommandSpec{}, fmt.Errorf("invalid worker binary name %s", core.RustDebugString(binaryName))
	}
	root, err := core.WorkerRoot(locator, sessionID)
	if err != nil {
		return core.CommandSpec{}, err
	}
	args := []string{
		root + "/" + binaryName,
		"worker",
		subcommand,
		"--spec",
		checkpoint.ExportSpecStdin,
	}
	return core.CommandOnLocator(core.SshTrafficClassBulk, locator, sessionID, args, purpose)
}

func CaptureStdinCommand(locator *core.TargetsTargetLocator, sessionID string) (core.CommandSpec, error) {
	return checkpointStdinCommand(locator, sessionID, "capture-checkpoint", "capture target checkpoint")
}

// PackStdinCommand packs a captured checkpoint by streaming
// `CheckpointPackSpec` (which carries `canonical_session`) over stdin, gzipped
// across SSH.
func PackStdinCommand(locator *core.TargetsTargetLocator, sessionID string) (core.CommandSpec, error) {
	command, err := checkpointStdinCommand(locator, sessionID, "pack-checkpoint", "pack target checkpoint")
	if err != nil {
		return core.CommandSpec{}, err
	}
	return command.GzipSSHStdin(), nil
}

func checkpointStdinCommand(locator *core.TargetsTargetLocator, sessionID string, subcommand string, purpose string) (core.CommandSpec, error) {
	root, err := core.WorkerRoot(locator, sessionID)
	if err != nil {
		return core.CommandSpec{}, err
	}
	args := []string{root + "/hel", "worker", subcommand}
	return core.CommandOnLocator(core.SshTrafficClassBulk, locator, sessionID, args, purpose)
}

func ExportCommand(locator *core.TargetsTargetLocator, sessionID string, specPath string) (core.CommandSpec, error) {
	if err := validateCheckpointPath(locator, specPath); err != nil {
		return core.CommandSpec{}, err
	}
	root, err := core.WorkerRoot(locator, sessionID)
	if err != nil {
		return core.CommandSpec{}, err
	}
	args := []string{
		root + "/hel",
		"worker",
		"export-checkpoint",
		"--spec",
		specPath,
	}
	return core.CommandOnLocator(core.SshTrafficClassBulk, locator, sessionID, args, "export target checkpoint")
}

// RestoreStdinCommand restores by streaming the spec to the worker's standard
// input, gzipped over SSH. The worker must be this controller's build: an older
// `restore-checkpoint` would read `-` as a file name.
func RestoreStdinCommand(locator *core.TargetsTargetLocator, sessionID string) (core.CommandSpec, error) {
	root, err := core.WorkerRoot(locator, sessionID)
	if err != nil {
		return core.CommandSpec{}, err
	}
	args := []string{
		root + "/hel",
		"worker",
		"restore-checkpoint",
		"--spec",
		checkpoint.ExportSpecStdin,
	}
	command, err := core.CommandOnLocator(core.SshTrafficClassBulk, locator, sessionID, args, "restore target checkpoint")
	if err != nil {
		return core.CommandSpec{}, err
	}
	return command.GzipSSHStdin(), nil
}

type CheckpointTransfer struct {
	Locator                     *core.TargetsTargetLocator
	SessionID                   string
	OperationID                 string
	RemoteArchive               string
	Destination                 string
	ExpectedSHA256              string
	ExpectedEventFrontier       uint64
	ExpectedEventFrontierDigest string
}

// VerifiedCheckpoint is unforgeable outside this package: proof that a
// controller-local archive has the exact digest reported by the target after
// its atomic install. Its fields are unexported; only a transfer makes one.
type VerifiedCheckpoint struct {
	sessionID           string
	archivePath         string
	sha256              string
	eventFrontier       uint64
	eventFrontierDigest string
}

func (v *VerifiedCheckpoint) ArchivePath() string { return v.archivePath }

func (v *VerifiedCheckpoint) SHA256() string { return v.sha256 }

func (v *VerifiedCheckpoint) EventFrontier() uint64 { return v.eventFrontier }

func (v *VerifiedCheckpoint) EventFrontierDigest() string { return v.eventFrontierDigest }

func (v *VerifiedCheckpoint) TeardownAllowed() bool { return true }

// RetainedHostStaging is a host staging archive on an SSH container host that
// was downloaded and verified but not yet removed. The caller owns its removal
// (see CleanupHostStaging) or promotes it in place.
type RetainedHostStaging struct {
	// StagingPath is the home-relative path of the staged archive on the SSH
	// host.
	StagingPath string
	// RemoteHome is the host's `$HOME`, reported by the staging command
	// itself, when it reported one.
	RemoteHome *string
}

// HostStagingNotRemoved is error context marking that the retained host
// staging file may still exist because its removal failed. An error without it
// means the file is gone or was never created.
type HostStagingNotRemoved struct{}

func (HostStagingNotRemoved) Error() string {
	return "target checkpoint host staging may remain on the SSH host"
}

// HostStagingMayRemain is whether the failed
// CheckpointTransfer.ExecuteRetainingHostStaging left its host staging file in
// place.
func HostStagingMayRemain(err error) bool {
	var marker HostStagingNotRemoved
	return errors.As(err, &marker)
}

const remoteHomeMarker = "MJ_REMOTE_HOME="

func (t *CheckpointTransfer) Execute(executor core.CommandExecutor) (VerifiedCheckpoint, error) {
	verified, _, err := t.run(executor, false)
	return verified, err
}

// HostStagingPath is the host staging path this transfer uses, when its
// target is a container or host-bare worker behind SSH. ok is false when it
// has none.
func (t *CheckpointTransfer) HostStagingPath() (path string, ok bool, err error) {
	if !t.usesHostStaging() {
		return "", false, nil
	}
	path, err = remoteStagingPath(t.SessionID, t.OperationID)
	return path, true, err
}

func (t *CheckpointTransfer) usesHostStaging() bool {
	if t.Locator.Kind == core.TargetsTargetLocatorSshHostBare {
		return true
	}
	endpoint, ok := t.Locator.ContainerEndpoint()
	return ok && endpoint.SSH != nil
}

// ExecuteRetainingHostStaging is Execute, except that an SSH target's host
// staging archive is kept after verification so the caller can promote it
// without uploading it again. The caller must remove it with
// CleanupHostStaging or consume it. A failure removes the staging file itself;
// HostStagingMayRemain reports when that failed. staging is nil when there is
// none.
func (t *CheckpointTransfer) ExecuteRetainingHostStaging(executor core.CommandExecutor) (VerifiedCheckpoint, *RetainedHostStaging, error) {
	return t.run(executor, true)
}

func (t *CheckpointTransfer) run(executor core.CommandExecutor, retainHostStaging bool) (VerifiedCheckpoint, *RetainedHostStaging, error) {
	fail := func(err error) (VerifiedCheckpoint, *RetainedHostStaging, error) {
		return VerifiedCheckpoint{}, nil, err
	}
	if err := validateCheckpointPath(t.Locator, t.RemoteArchive); err != nil {
		return fail(err)
	}
	parent := filepath.Dir(t.Destination)
	if err := os.MkdirAll(parent, 0o777); err != nil {
		return fail(err)
	}
	// Keep only the reserved name, not an open handle: the copy commands
	// write this file from another process, and Windows OpenSSH `scp`
	// cannot open a file this process still holds open.
	reserved, err := os.CreateTemp(parent, ".hel-checkpoint-")
	if err != nil {
		return fail(err)
	}
	path := reserved.Name()
	if err := reserved.Close(); err != nil {
		_ = os.Remove(path)
		return fail(err)
	}
	// The reserved name goes away with this call unless it was installed;
	// like a dropped temporary path, a failure to remove it is not reported.
	defer func() { _ = os.Remove(path) }()
	staging, err := remoteStagingPath(t.SessionID, t.OperationID)
	if err != nil {
		return fail(err)
	}
	// While retained, the staging file outlives this call, so every later
	// failure removes it before returning.
	abandon := func(err error) (VerifiedCheckpoint, *RetainedHostStaging, error) {
		if retainHostStaging {
			err = abandonHostStaging(t.Locator, staging, executor, err)
		}
		return fail(err)
	}
	plan, err := TransferPlan(t.Locator, t.SessionID, t.RemoteArchive, path, staging)
	if err != nil {
		return fail(err)
	}
	outputs, executeErr := plan.Execute(executor)
	var transferErr error
	if executeErr != nil {
		transferErr = fmt.Errorf("download target checkpoint: %w", executeErr)
	}
	var remoteHome *string
	if transferErr == nil && len(outputs) > 0 {
		if home, ok := parseRemoteHome(outputs[0].Stdout); ok {
			remoteHome = &home
		}
	}
	if retainHostStaging {
		if transferErr != nil {
			return abandon(transferErr)
		}
	} else {
		cleanupErr := CleanupHostStaging(t.Locator, staging, executor)
		if transferErr != nil {
			if cleanupErr == nil {
				return fail(transferErr)
			}
			return fail(&core.CleanupError{Message: fmt.Sprintf("clean target checkpoint host staging also failed: %v: %s", cleanupErr, transferErr), Wrapped: transferErr, Primary: transferErr, Cleanup: cleanupErr})
		}
		if cleanupErr != nil {
			return fail(fmt.Errorf("clean target checkpoint host staging: %w", cleanupErr))
		}
	}
	sha256, err := checkpoint.CheckpointSha256(path)
	if err != nil {
		return abandon(fmt.Errorf("hash downloaded checkpoint: %w", err))
	}
	if sha256 != t.ExpectedSHA256 {
		info, err := os.Stat(path)
		if err != nil {
			return abandon(fmt.Errorf("stat downloaded checkpoint: %w", err))
		}
		return abandon(fmt.Errorf("target and controller checkpoint checksums differ for complete checkpoint archive: "+
			"session=%s, operation=%s, expected_sha256=%s, downloaded_sha256=%s, downloaded_bytes=%d; "+
			"target archive retained at %s. The previous verified checkpoint was not replaced and "+
			"the source workspace was not removed. Preserve the source and retry a fresh export; "+
			"if this repeats, inspect the retained archive and its transfer path",
			t.SessionID, t.OperationID, t.ExpectedSHA256, sha256, info.Size(), t.RemoteArchive))
	}
	if err := os.Rename(path, t.Destination); err != nil {
		return abandon(err)
	}
	// The bytes were already checksum-verified in this same directory and
	// the rename is atomic, so installation only has to make the copy
	// private and durable; re-reading it would hash the same archive again.
	postInstall := checkpoint.RestrictPermissions(t.Destination)
	if postInstall == nil {
		postInstall = checkpoint.SyncDirectory(parent)
	}
	if postInstall != nil {
		return abandon(checkpoint.RemoveFailedCheckpointInstall(t.Destination, postInstall))
	}
	var retained *RetainedHostStaging
	if retainHostStaging && t.usesHostStaging() {
		retained = &RetainedHostStaging{StagingPath: staging, RemoteHome: remoteHome}
	}
	return VerifiedCheckpoint{
		sessionID:           t.SessionID,
		archivePath:         t.Destination,
		sha256:              sha256,
		eventFrontier:       t.ExpectedEventFrontier,
		eventFrontierDigest: t.ExpectedEventFrontierDigest,
	}, retained, nil
}

func (t *CheckpointTransfer) CleanupPlan(gate *VerifiedCheckpoint) (core.CommandPlan, error) {
	if gate.sessionID != t.SessionID {
		return core.CommandPlan{}, errors.New("checkpoint gate belongs to another session")
	}
	return cleanupPlan(t.Locator, t.SessionID, t.RemoteArchive)
}

// CleanupHostStaging removes the host-side staging copy of an SSH transfer.
// Other targets have none, so this does nothing for them.
//
// Containers need a host-side copy, and host-bare targets need an ASCII path
// that SCP can address safely. The copy is disposable; the target archive
// remains gated by CheckpointTransfer.CleanupPlan until the local copy is
// verified.
func CleanupHostStaging(locator *core.TargetsTargetLocator, staging string, executor core.CommandExecutor) error {
	if err := validateRemotePath(staging); err != nil {
		return err
	}
	var ssh *core.SshTarget
	if locator.Kind == core.TargetsTargetLocatorSshHostBare {
		ssh = locator.SSH
	} else if endpoint, ok := locator.ContainerEndpoint(); ok {
		ssh = endpoint.SSH
	}
	if ssh != nil {
		command := core.SSHCommand(core.SshTrafficClassControl, ssh, []string{"rm", "-f", "--", staging}).
			WithPurpose("remove remote checkpoint staging")
		output, err := executor.Execute(&command)
		if err != nil {
			return err
		}
		if output.Status != 0 {
			return fmt.Errorf("%s failed with status %d: %s", command.Purpose, output.Status, core.LossyUTF8(output.Stderr))
		}
	}
	return nil
}

// abandonHostStaging removes retained host staging after err, reporting a
// removal failure both in the message and through HostStagingMayRemain.
func abandonHostStaging(locator *core.TargetsTargetLocator, staging string, executor core.CommandExecutor, err error) error {
	cleanupErr := CleanupHostStaging(locator, staging, executor)
	if cleanupErr == nil {
		return err
	}
	return &core.CleanupError{Message: fmt.Sprintf("%s: clean target checkpoint host staging also failed: %v: %s", HostStagingNotRemoved{}, cleanupErr, err), Wrapped: fmt.Errorf("%w: %w", HostStagingNotRemoved{}, err), Primary: err, Cleanup: cleanupErr}
}

// parseRemoteHome is the `$HOME` the staging command printed, if it printed an
// absolute one.
func parseRemoteHome(stdout []byte) (string, bool) {
	for _, line := range strings.Split(core.LossyUTF8(stdout), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if rest, found := strings.CutPrefix(line, remoteHomeMarker); found {
			home := strings.TrimSpace(rest)
			if strings.HasPrefix(home, "/") {
				return home, true
			}
			return "", false
		}
	}
	return "", false
}

func TransferPlan(locator *core.TargetsTargetLocator, sessionID string, remoteArchive string, localTemporary string, staging string) (core.CommandPlan, error) {
	if err := validateCheckpointPath(locator, remoteArchive); err != nil {
		return core.CommandPlan{}, err
	}
	if err := validateRemotePath(staging); err != nil {
		return core.CommandPlan{}, err
	}
	if !filepath.IsAbs(localTemporary) {
		return core.CommandPlan{}, errors.New("local temporary path must be absolute")
	}
	if _, err := core.WorkerRoot(locator, sessionID); err != nil {
		return core.CommandPlan{}, err
	}
	local := localTemporary
	var commands []core.CommandSpec
	if endpoint, ok := locator.ContainerEndpoint(); ok {
		source := endpoint.ContainerID + ":" + remoteArchive
		if ssh := endpoint.SSH; ssh != nil {
			// One SSH session creates the staging directory, copies the
			// archive out of the container, and reports the host's `$HOME`,
			// so a caller that promotes the staged file needs no further
			// round trip to learn where the cache lives.
			script := "set -eu; (umask 077; mkdir -p -- .local/share/hel/transfers); " +
				"chmod 0700 .local/share/hel/transfers; " +
				core.EngineShellWords(endpoint.Engine) + ` cp "$1" "$2"; printf '` + remoteHomeMarker + `%s\n' "$HOME"`
			commands = []core.CommandSpec{
				core.SSHCommandOwned(core.SshTrafficClassBulk, ssh, []string{
					"sh", "-c", script, "hel-checkpoint-stage", source, staging,
				}).WithPurpose("stage remote container checkpoint"),
				core.SCPDownload(ssh, staging, local).
					WithPurpose("download remote container checkpoint over SSH"),
			}
		} else {
			commands = []core.CommandSpec{
				core.NewCommandSpec(endpoint.Engine, []string{"cp", source, local}).
					WithPurpose(fmt.Sprintf("download checkpoint from local %s", endpoint.Engine)),
			}
		}
	} else {
		switch locator.Kind {
		case core.TargetsTargetLocatorLocalBare:
			commands = []core.CommandSpec{
				core.NewCommandSpec("cp", []string{"--", remoteArchive, local}).
					WithPurpose("copy local bare checkpoint"),
			}
		case core.TargetsTargetLocatorSshHostBare:
			script := "set -eu; (umask 077; mkdir -p -- .local/share/hel/transfers); chmod 0700 .local/share/hel/transfers; " +
				`ln -f -- "$1" "$2" 2>/dev/null || cp -f -- "$1" "$2"; printf '` + remoteHomeMarker + `%s\n' "$HOME"`
			commands = []core.CommandSpec{
				core.SSHCommandOwned(core.SshTrafficClassBulk, locator.SSH, []string{
					"sh", "-c", script, "hel-checkpoint-stage", remoteArchive, staging,
				}).WithPurpose("stage remote host checkpoint"),
				core.SCPDownload(locator.SSH, staging, local).
					WithPurpose("download checkpoint over SSH"),
			}
		case core.TargetsTargetLocatorAwsEc2, core.TargetsTargetLocatorSshBare:
			commands = []core.CommandSpec{
				core.SCPDownload(locator.SSH, remoteArchive, local).
					WithPurpose("download checkpoint over SSH"),
			}
		default:
			panic("containers handled above")
		}
	}
	return core.CommandPlan{
		Description: "download checkpoint for " + sessionID,
		Commands:    commands,
	}, nil
}

func cleanupPlan(locator *core.TargetsTargetLocator, sessionID string, remote string) (core.CommandPlan, error) {
	if err := validateCheckpointPath(locator, remote); err != nil {
		return core.CommandPlan{}, err
	}
	if _, err := core.WorkerRoot(locator, sessionID); err != nil {
		return core.CommandPlan{}, err
	}
	commands := []core.CommandSpec{
		core.LocatorCommand(core.SshTrafficClassControl, locator, []string{"rm", "-f", "--", remote}).
			WithPurpose("remove checkpoint staging"),
	}
	return core.CommandPlan{
		Description: "clean checkpoint for " + sessionID,
		Commands:    commands,
	}, nil
}

func remoteStagingPath(sessionID string, operationID string) (string, error) {
	if err := checkpoint.ValidateComponent(sessionID, "session ID"); err != nil {
		return "", err
	}
	if err := checkpoint.ValidateComponent(operationID, "checkpoint operation ID"); err != nil {
		return "", err
	}
	return fmt.Sprintf(".local/share/hel/transfers/%s-%s.hel.zip", sessionID, operationID), nil
}

func validateCheckpointPath(locator *core.TargetsTargetLocator, path string) error {
	hasParentDir := slices.Contains(core.PathComponents(path), "..")
	if locator.Kind == core.TargetsTargetLocatorSshHostBare {
		if !(core.IsAbsolute(path) && strings.IndexFunc(path, unicode.IsControl) < 0 && !hasParentDir) {
			return fmt.Errorf("invalid host-bare checkpoint path %s", core.RustDebugString(path))
		}
		return nil
	}
	if locator.Kind == core.TargetsTargetLocatorLocalBare {
		// Local commands receive argv directly. Their paths never pass through
		// SCP or a remote shell and may contain spaces, Unicode, and punctuation.
		if path == "" || strings.Contains(path, "\x00") || hasParentDir {
			return fmt.Errorf("invalid local checkpoint path %s", core.RustDebugString(path))
		}
		return nil
	}
	return validateRemotePath(path)
}

func validateRemotePath(path string) error {
	if path == "" {
		return errors.New("empty remote checkpoint path")
	}
	for index := 0; index < len(path); index++ {
		b := path[index]
		safe := b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' ||
			b == '/' || b == '~' || b == '.' || b == '-' || b == '_'
		if !safe {
			return fmt.Errorf("unsafe remote checkpoint path %s", core.RustDebugString(path))
		}
	}
	if slices.Contains(strings.Split(path, "/"), "..") {
		return fmt.Errorf("remote checkpoint path traverses parent: %s", core.RustDebugString(path))
	}
	return nil
}
