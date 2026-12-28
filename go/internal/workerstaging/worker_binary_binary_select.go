// Port of mj-worker-staging/src/worker_binary/binary_select.rs.

package workerstaging

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// A running filesystem syscall may finish; cancellation stops the next chunk.
type preparationReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r preparationReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	if len(p) > 32*1024 {
		p = p[:32*1024]
	}
	n, err := r.reader.Read(p)
	if cancelled := r.ctx.Err(); cancelled != nil {
		return 0, cancelled
	}
	return n, err
}

func workerDownloadContext(parent context.Context, executor core.CommandExecutor) (context.Context, func(*error)) {
	return core.CommandExecutorCancellationContext(parent, executor, "worker staging")
}

// DisplayPath: Linux appends " (deleted)" to `/proc/<pid>/exe` for a
// removed image. That marker belongs in a message but never in a decision,
// which isFile makes.
func DisplayPath(path string) string {
	return strings.TrimSuffix(path, " (deleted)")
}

// TemplateArchitecture is the architecture a configured template names
// outright, if it names one. A container `platform` such as `linux/arm64`
// decides what the target runs whatever the controller's own machine is,
// and it is the only architecture a configured target template can state:
// the configured AwsEc2 variant names a launch template, whose instance
// type is only discoverable through the AWS API.
func TemplateArchitecture(template core.TargetTemplate) (string, bool) {
	container := template.Container()
	if container == nil || container.Platform == nil {
		return "", false
	}
	// Platform strings appear as "linux/arm64", "arm64", or "linux/arm64/v8".
	for _, part := range strings.Split(*container.Platform, "/") {
		if arch, err := targets.NormalizeArchitecture(strings.TrimSpace(part)); err == nil {
			return arch, true
		}
	}
	return "", false
}

// PreflightArchitectures is the architectures a resume must be able to
// serve, knowing only the configured template. Provisioning learns the real
// answer by running `uname -m` on the live target; a resume has no target
// yet, so this uses what is knowable without one: an architecture the
// template names, else the controller's own architecture for a target that
// runs on this machine, else either Linux architecture for a remote target.
func PreflightArchitectures(template core.TargetTemplate) []string {
	if arch, ok := TemplateArchitecture(template); ok {
		return []string{arch}
	}
	switch template.(type) {
	case core.TargetTemplateLocalBare, core.TargetTemplateLocalPodman, core.TargetTemplateLocalDocker,
		core.TargetTemplateAppleContainer:
		return []string{rustArch()}
	case core.TargetTemplateSshAppleContainer:
		// Apple container runs only native Apple-silicon images, so a remote
		// one is arm64 by definition.
		return []string{"aarch64"}
	default:
		return []string{"x86_64", "aarch64"}
	}
}

// workerRequirementForTemplate is the worker a template's sessions need
// when no host answers for it: the native one on this host, otherwise the
// portable Linux one.
func workerRequirementForTemplate(template core.TargetTemplate) WorkerBinaryRequirement {
	if _, ok := template.(core.TargetTemplateLocalBare); ok {
		return WorkerBinaryRequirementLocalHost
	}
	return WorkerBinaryRequirementPortableLinux
}

// sshPlatformProbe asks an existing SSH host what it runs.
func sshPlatformProbe(executor core.CommandExecutor, template core.TargetTemplateSshBare) (targets.TargetPlatform, error) {
	ssh := core.SshTargetFromSshConnection(&template.SSH)
	return targets.ProbeSSHPlatform(executor, &ssh)
}

// ReleaseImageSuppliesWorker is whether a container on this template gets
// its worker from the image: it names this release's own default image,
// which the release workflow published with this build's worker.
// Installation still asks the image's worker for its build before linking
// it (see WorkerInstallForTarget).
func ReleaseImageSuppliesWorker(template core.TargetTemplate) bool {
	if !core.ReleaseImageCarriesWorker() {
		return false
	}
	container := template.Container()
	return container != nil && container.Image == core.ReleaseContainerImage
}

// PreflightWorkerBinary resolves the worker before expensive provisioning
// or transcript compaction. Existing SSH bare hosts are probed; disposable
// targets use their template.
//
// A resume compacts a cross-harness transcript before it provisions
// anything, which costs minutes and paid model requests. Resolving the
// worker binary is performed before target creation, so a resume that could
// never install a worker must fail before spending any of that. Remote
// sources are downloaded and verified here too, before provisioning can
// create a container.
func PreflightWorkerBinary(template core.TargetTemplate, executor core.CommandExecutor) error {
	if ReleaseImageSuppliesWorker(template) {
		return nil
	}
	return PreflightHostWorkerBinary(template, executor)
}

// WorkerSourceError reports a missing or incompatible worker source.
type WorkerSourceError struct {
	err             error
	invalidOverride bool
}

func (e *WorkerSourceError) Error() string { return e.err.Error() }
func (e *WorkerSourceError) Unwrap() error { return e.err }

// InvalidOverride reports whether the explicitly named MJ_WORKER_BINARY failed.
func (e *WorkerSourceError) InvalidOverride() bool { return e.invalidOverride }

// Missing sources explain failure only when every platform lacks a source.
func workerFailure(previous, current error) error {
	if _, missing := errors.AsType[*WorkerSourceError](current); missing && previous != nil {
		return previous
	}
	return current
}

// PreflightHostWorkerBinary is PreflightWorkerBinary without trusting a
// release's image: a worker of this build must be available from the host.
func PreflightHostWorkerBinary(template core.TargetTemplate, executor core.CommandExecutor) (err error) {
	ctx, cancel := workerDownloadContext(context.Background(), executor)
	defer cancel(&err)
	arches := PreflightArchitectures(template)
	requirement := workerRequirementForTemplate(template)
	sshBare, ssh := template.(core.TargetTemplateSshBare)
	if ssh {
		platform, err := sshPlatformProbe(executor, sshBare)
		if err != nil {
			return err
		}
		arches = []string{platform.Architecture}
		requirement = WorkerBinaryRequirementForOs(platform.Os)
	}
	var failure error
	for _, arch := range arches {
		availability, err := workerBinaryForArch(ctx, arch, requirement)
		if err == nil {
			_, err = materializeWorkerSource(ctx, availability)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err == nil {
			return nil
		}
		failure = workerFailure(failure, err)
	}
	if ssh || failure == nil {
		return failure
	}
	return fmt.Errorf("preflight the worker binary before provisioning: %w", failure)
}

// WorkerSourceProblem is why no worker binary could serve a session on this
// target; false when one can (or when that cannot be told without a host
// that does not answer).
//
// This is the resolution PreflightWorkerBinary performs, without the
// download or the build check, so the daemon can refuse a launch up front
// instead of admitting it and failing the session seconds later. An
// existing SSH host is asked its platform; a host that does not answer, or
// answers with a platform Mjolnir does not support, is not a worker-source
// problem and is left to the launch to report.
func WorkerSourceProblem(template core.TargetTemplate, executor core.CommandExecutor) (string, bool) {
	if ReleaseImageSuppliesWorker(template) {
		return "", false
	}
	if sshBare, ok := template.(core.TargetTemplateSshBare); ok {
		platform, err := sshPlatformProbe(executor, sshBare)
		if err != nil {
			return "", false
		}
		if _, err := WorkerBinaryForArch(platform.Architecture, WorkerBinaryRequirementForOs(platform.Os)); err != nil {
			return err.Error(), true
		}
		return "", false
	}
	if err := templateWorkerSourceProblem(template, true); err != nil {
		return err.Error(), true
	}
	return "", false
}

// CheckWorkerSourceReadOnly checks host sources after the caller has ruled
// out an image-supplied worker. It neither probes hosts nor pins replacements.
// Reject only if every possible platform fails.
func CheckWorkerSourceReadOnly(template core.TargetTemplate) error {
	return templateWorkerSourceProblem(template, false)
}

func templateWorkerSourceProblem(template core.TargetTemplate, pinReplacement bool) error {
	requirements := []WorkerBinaryRequirement{workerRequirementForTemplate(template)}
	if ssh, ok := template.(core.TargetTemplateSshBare); ok {
		if ssh.HostOS().IsWindows() {
			requirements = []WorkerBinaryRequirement{WorkerBinaryRequirementWindows}
		} else {
			requirements = []WorkerBinaryRequirement{WorkerBinaryRequirementPortableLinux, WorkerBinaryRequirementDarwin}
		}
	}
	var failure error
	for _, requirement := range requirements {
		for _, arch := range PreflightArchitectures(template) {
			if _, err := resolveWorkerSource(context.Background(), arch, requirement, pinReplacement); err != nil {
				failure = workerFailure(failure, err)
				continue
			}
			return nil
		}
	}
	return failure
}

// SSHWorkerPrerequisite is the worker an existing SSH host needs, with the
// target triple it is named by (Rust: `(String,
// Result<WorkerBinaryAvailability>)`).
type SSHWorkerPrerequisite struct {
	Triple       string
	Availability WorkerBinaryAvailability
	Err          error
}

// SSHWorkerBinaryPrerequisite is the worker an existing SSH host needs,
// read from the host's own platform. Nil for a template that is not a bare
// SSH host and for a host that does not say what it runs; the SSH
// reachability check reports the latter.
func SSHWorkerBinaryPrerequisite(template core.TargetTemplate, executor core.CommandExecutor) *SSHWorkerPrerequisite {
	sshBare, ok := template.(core.TargetTemplateSshBare)
	if !ok {
		return nil
	}
	platform, err := sshPlatformProbe(executor, sshBare)
	if err != nil {
		return nil
	}
	requirement := WorkerBinaryRequirementForOs(platform.Os)
	availability, err := WorkerBinaryForArch(platform.Architecture, requirement)
	return &SSHWorkerPrerequisite{Triple: requirement.Triple(platform.Architecture), Availability: availability, Err: err}
}

// pinnedWorkerDigest reads the digest owned by a startup pin, without
// opening the already verified executable.
func pinnedWorkerDigest(snapshot *WorkerBinarySourceSnapshot, availability WorkerBinaryAvailability) (string, error) {
	switch source := availability.(type) {
	case WorkerBinaryAvailabilityLocal:
		parent := filepath.Dir(source.Path)
		if snapshot.cacheRoot == "" || filepath.Clean(filepath.Dir(parent)) != filepath.Clean(snapshot.cacheRoot) || filepath.Base(source.Path) != pinnedWorkerFileName() || ValidateWorkerSHA256(filepath.Base(parent)) != nil {
			return "", errors.New("startup worker pin has no content digest")
		}
		return strings.ToLower(filepath.Base(parent)), nil
	case WorkerBinaryAvailabilityRemote:
		if err := ValidateWorkerSHA256(source.SHA256); err != nil {
			return "", err
		}
		return strings.ToLower(source.SHA256), nil
	default:
		return "", errors.New("this daemon has no Windows worker build")
	}
}

// RecoveryWorkerSource is the daemon's startup-pinned worker and its digest.
type RecoveryWorkerSource struct{ Path, Digest string }

// WindowsRecoveryWorkerSource uses the startup pin without rereading it. A
// remote pin is verified by DownloadWorker the first time it is materialized.
func WindowsRecoveryWorkerSource(locator *core.TargetsTargetLocator, executor core.CommandExecutor) (_ RecoveryWorkerSource, err error) {
	ctx, cancel := workerDownloadContext(context.Background(), executor)
	defer cancel(&err)
	platform, err := TargetPlatform(locator, executor)
	if err != nil {
		return RecoveryWorkerSource{}, err
	}
	requirement := WorkerBinaryRequirementForOs(platform.Os)
	if locator.Kind == core.TargetsTargetLocatorLocalBare {
		requirement = WorkerBinaryRequirementLocalHost
	}
	snapshot := PinnedWorkerBinarySources.Get()
	if snapshot == nil {
		path, err := WorkerBinaryFor(locator, executor)
		if err != nil {
			return RecoveryWorkerSource{}, err
		}
		digest, err := core.WorkerExecutableDigest(path)
		return RecoveryWorkerSource{Path: path, Digest: digest}, err
	}
	result := snapshot.Entries[WorkerBinarySourceKey{Arch: platform.Architecture, Requirement: requirement}]
	if result.Error != "" {
		return RecoveryWorkerSource{}, errors.New(result.Error)
	}
	digest, err := pinnedWorkerDigest(snapshot, result.Availability)
	if err != nil {
		return RecoveryWorkerSource{}, err
	}
	switch source := result.Availability.(type) {
	case WorkerBinaryAvailabilityLocal:
		return RecoveryWorkerSource{Path: source.Path, Digest: digest}, nil
	case WorkerBinaryAvailabilityRemote:
		path := filepath.Join(snapshot.cacheRoot, digest, pinnedWorkerFileName())
		if !remoteWorkerVerified(snapshot.cacheRoot, digest) {
			path, err = DownloadWorker(ctx, source.URL, digest, source.Triple)
			if err != nil {
				return RecoveryWorkerSource{}, err
			}
		}
		return RecoveryWorkerSource{Path: path, Digest: digest}, nil
	default:
		return RecoveryWorkerSource{}, errors.New("this daemon has no pinned Windows worker build")
	}
}

func WorkerBinaryFor(locator *core.TargetsTargetLocator, executor core.CommandExecutor) (string, error) {
	platform, err := TargetPlatform(locator, executor)
	if err != nil {
		return "", err
	}
	requirement := WorkerBinaryRequirementForOs(platform.Os)
	if locator.Kind == core.TargetsTargetLocatorLocalBare {
		requirement = WorkerBinaryRequirementLocalHost
	}
	return workerBinaryForPlatform(platform, requirement, executor)
}

func workerBinaryForPlatform(platform targets.TargetPlatform, requirement WorkerBinaryRequirement, executor core.CommandExecutor) (_ string, err error) {
	ctx, cancel := workerDownloadContext(context.Background(), executor)
	defer cancel(&err)
	availability, err := workerBinaryForArch(ctx, platform.Architecture, requirement)
	if err != nil {
		return "", err
	}
	return materializeWorkerSource(ctx, availability)
}

func materializeWorkerSource(ctx context.Context, source WorkerBinaryAvailability) (string, error) {
	var path string
	switch source := source.(type) {
	case WorkerBinaryAvailabilityLocal:
		path = source.Path
	case WorkerBinaryAvailabilityRemote:
		return DownloadWorker(ctx, source.URL, source.SHA256, source.Triple)
	default:
		return "", errors.New("no worker source")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := core.VerifyWorkerBuild(path); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return path, nil
}

func TargetPlatform(locator *core.TargetsTargetLocator, executor core.CommandExecutor) (targets.TargetPlatform, error) {
	if locator.Kind == core.TargetsTargetLocatorLocalBare {
		return targets.LocalPlatform()
	}
	return probePlatform(executor, targets.PlatformProbe(locator))
}

func probePlatform(executor core.CommandExecutor, command core.CommandSpec) (targets.TargetPlatform, error) {
	output, err := targets.ExecuteChecked(executor, command)
	if err != nil {
		return targets.TargetPlatform{}, err
	}
	text, err := binarySelectFromUTF8(output.Stdout)
	if err != nil {
		return targets.TargetPlatform{}, err
	}
	return targets.TargetPlatformParse(text)
}

// binarySelectFromUTF8 is Rust's `std::str::from_utf8`, failing with the
// text of Rust's Utf8Error ("invalid utf-8 sequence of 1 bytes from index
// 3", "incomplete utf-8 byte sequence from index 3").
func binarySelectFromUTF8(text []byte) (string, error) {
	index := 0
	for index < len(text) {
		first := text[index]
		if first < 0x80 {
			index++
			continue
		}
		width := 0
		switch {
		case first >= 0xC2 && first <= 0xDF:
			width = 2
		case first >= 0xE0 && first <= 0xEF:
			width = 3
		case first >= 0xF0 && first <= 0xF4:
			width = 4
		}
		if width == 0 {
			return "", fmt.Errorf("invalid utf-8 sequence of 1 bytes from index %d", index)
		}
		low, high := byte(0x80), byte(0xBF)
		switch first {
		case 0xE0:
			low = 0xA0
		case 0xED:
			high = 0x9F
		case 0xF0:
			low = 0x90
		case 0xF4:
			high = 0x8F
		}
		for offset := 1; offset < width; offset++ {
			if index+offset >= len(text) {
				return "", fmt.Errorf("incomplete utf-8 byte sequence from index %d", index)
			}
			next := text[index+offset]
			if offset == 1 && (next < low || next > high) || offset > 1 && (next < 0x80 || next > 0xBF) {
				return "", fmt.Errorf("invalid utf-8 sequence of %d bytes from index %d", offset, index)
			}
		}
		index += width
	}
	return string(text), nil
}

var verifiedRemoteWorkers sync.Map

func remoteWorkerKey(root, digest string) string {
	return filepath.Join(root, strings.ToLower(digest), pinnedWorkerFileName())
}

func remoteWorkerVerified(root, digest string) bool {
	_, ok := verifiedRemoteWorkers.Load(remoteWorkerKey(root, digest))
	return ok
}

func rememberVerifiedRemoteWorker(root, digest string) {
	verifiedRemoteWorkers.Store(remoteWorkerKey(root, digest), struct{}{})
}

func DownloadWorker(ctx context.Context, url, expectedSHA256, triple string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := ValidateWorkerSHA256(expectedSHA256); err != nil {
		return "", err
	}
	root := core.CurrentDataLayout().PinnedWorkersDir()
	if remoteWorkerVerified(root, expectedSHA256) {
		return remoteWorkerKey(root, expectedSHA256), nil
	}
	if remoteWorkerVerified(root, expectedSHA256) {
		return remoteWorkerKey(root, expectedSHA256), nil
	}
	path, err := downloadWorker(ctx, url, expectedSHA256, triple)
	if err == nil {
		rememberVerifiedRemoteWorker(root, expectedSHA256)
	}
	return path, err
}

func downloadWorker(ctx context.Context, url, expectedSHA256, triple string) (string, error) {
	if err := ValidateWorkerSHA256(expectedSHA256); err != nil {
		return "", err
	}
	digest := strings.ToLower(expectedSHA256)
	directory := core.CurrentDataLayout().PinnedWorkersDir()
	shared, err := pinnedCacheUseShared(ctx, directory)
	if err != nil {
		return "", err
	}
	defer shared.drop()
	destination := pathJoin(directory, digest, pinnedWorkerFileName())
	parent, ok := pathParent(destination)
	if !ok {
		parent = directory
	}
	if err := os.MkdirAll(parent, 0o777); err != nil {
		return "", rustIOError(err)
	}
	if isFile(destination) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if err := verifyCachedWorker(destination, digest); err != nil {
			return "", err
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
		return destination, nil
	}
	body, err := onDedicatedThread(func() ([]byte, error) {
		// No overall deadline: a worker takes minutes on a slow link, and the
		// caller's cancellation ends a stalled request. The default transport
		// still bounds the dial and TLS handshake and sends TCP keepalives.
		client := http.DefaultClient
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil, err
		}
		response, err := client.Do(request)
		if err != nil {
			return nil, err
		}
		defer response.Body.Close()
		if response.StatusCode >= 400 {
			class := "client error"
			if response.StatusCode >= 500 {
				class = "server error"
			}
			return nil, fmt.Errorf("HTTP status %s (%s) for url (%s)", class, response.Status, url)
		}
		return io.ReadAll(response.Body)
	})
	if err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, preparationReader{ctx: ctx, reader: bytes.NewReader(body)}); err != nil {
		return "", err
	}
	actual := core.LowerHex(hash.Sum(nil))
	if !strings.EqualFold(actual, expectedSHA256) {
		return "", fmt.Errorf("downloaded worker checksum mismatch: expected %s, got %s", expectedSHA256, actual)
	}
	if err := os.MkdirAll(directory, 0o777); err != nil {
		return "", rustIOError(err)
	}
	temporary, err := os.CreateTemp(directory, ".tmp")
	if err != nil {
		return "", rustIOError(err)
	}
	prepare := func() error {
		if _, err := io.Copy(temporary, preparationReader{ctx: ctx, reader: bytes.NewReader(body)}); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		syncErr := temporary.Sync()
		if err := ctx.Err(); err != nil {
			return errors.Join(err, syncErr)
		}
		if syncErr != nil {
			return syncErr
		}
		if runtime.GOOS != "windows" {
			return os.Chmod(temporary.Name(), 0o700)
		}
		return nil
	}
	if err := prepare(); err != nil {
		temporary.Close() //nolint:errcheck // already failing; the earlier error is reported
		core.RemoveLeftover(temporary.Name(), core.LeftoverScratch)
		return "", rustIOError(err)
	}
	return publishCachedWorker(ctx, temporary, directory, digest, syncDirectory)
}

func ValidateWorkerSHA256(expectedSHA256 string) error {
	valid := len(expectedSHA256) == 64
	for index := 0; valid && index < len(expectedSHA256); index++ {
		b := expectedSHA256[index]
		valid = (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
	}
	if !valid {
		return errors.New("MJ_WORKER_SHA256 must be a 64-character hexadecimal digest")
	}
	return nil
}
