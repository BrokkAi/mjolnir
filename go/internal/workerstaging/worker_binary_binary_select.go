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

// WorkerTarget keeps the architecture used to select a project image
// alongside the template, without turning it into a runtime platform flag.
type WorkerTarget struct {
	Template     core.TargetTemplate
	Architecture string
}

func configuredArchitecture(template core.TargetTemplate) (string, error) {
	if _, local := template.(core.TargetTemplateLocalBare); local {
		return rustArch(), nil
	}
	if host, container, ok := core.TargetTemplateImageHost(template); ok {
		return targets.ConfiguredSessionImageArchitecture(host, container)
	}
	return "", nil
}

// PreflightArchitectures lists possible worker architectures before a live
// target can report its platform. Any one available worker suffices for preview.
func PreflightArchitectures(template core.TargetTemplate) ([]string, error) {
	arch, err := configuredArchitecture(template)
	if err != nil {
		return nil, err
	}
	if arch != "" {
		return []string{arch}, nil
	}
	arches := []string{"x86_64", "aarch64"}
	switch template.(type) {
	case core.TargetTemplateLocalPodman, core.TargetTemplateLocalDocker:
		if rustArch() == arches[1] {
			arches[0], arches[1] = arches[1], arches[0]
		}
	default:
	}
	return arches, nil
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

// Preflight materializes the selected worker before provisioning or paid
// transcript compaction. CheckSource makes the same choice without a download.
func (t WorkerTarget) Preflight(executor core.CommandExecutor) error {
	return t.check(executor, true)
}

func (t WorkerTarget) CheckSource(executor core.CommandExecutor) error {
	return t.check(executor, false)
}

func (t WorkerTarget) check(executor core.CommandExecutor, materialize bool) (err error) {
	if ReleaseImageSuppliesWorker(t.Template) {
		return nil
	}
	ctx, cancel := workerDownloadContext(context.Background(), executor)
	defer cancel(&err)
	// EC2 has no host to query until provisioning. Keep accepting either
	// portable worker there, including when only one can be downloaded.
	arches := []string{t.Architecture}
	if _, ec2 := t.Template.(core.TargetTemplateAwsEc2); ec2 && t.Architecture == "" {
		arches = []string{"x86_64", "aarch64"}
	}
	var failure error
	for _, arch := range arches {
		t.Architecture = arch
		source, err := t.selectSource(ctx, executor, materialize)
		if err == nil && materialize {
			_, err = materializeWorkerSource(ctx, source)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err == nil {
			return nil
		}
		failure = workerFailure(failure, err)
	}
	return fmt.Errorf("preflight the worker binary before provisioning: %w", failure)
}

func (t WorkerTarget) selectSource(ctx context.Context, executor core.CommandExecutor, requireHost bool) (WorkerBinaryAvailability, error) {
	if ssh, ok := t.Template.(core.TargetTemplateSshBare); ok {
		platform, err := sshPlatformProbe(executor, ssh)
		if err != nil {
			if !requireHost {
				// Launch reports an unanswered SSH host separately.
				return nil, nil
			}
			return nil, err
		}
		return workerBinaryForArch(ctx, platform.Architecture, WorkerBinaryRequirementForOs(platform.Os))
	}
	arch := t.Architecture
	if arch == "" {
		var err error
		arch, err = configuredArchitecture(t.Template)
		if err != nil {
			return nil, err
		}
	}
	requirement := workerRequirementForTemplate(t.Template)
	if arch != "" {
		return workerBinaryForArch(ctx, arch, requirement)
	}

	// Only query the engine when its architecture changes the choice.
	amd, amdErr := workerBinaryForArch(ctx, "x86_64", requirement)
	arm, armErr := workerBinaryForArch(ctx, "aarch64", requirement)
	switch {
	case amdErr != nil && armErr != nil:
		return nil, workerFailure(amdErr, armErr)
	case amdErr == nil && armErr == nil && amd == arm:
		return arm, nil
	}
	arch, err := targets.SessionImageArchitecture(t.Template, executor)
	if err != nil {
		return nil, err
	}
	if arch == "x86_64" {
		return amd, amdErr
	}
	return arm, armErr
}

// Missing sources explain failure only when every platform lacks a source.
func workerFailure(previous, current error) error {
	if _, missing := errors.AsType[*WorkerSourceError](current); missing && previous != nil {
		return previous
	}
	return current
}

// CheckWorkerSourceReadOnly checks host sources after the caller has ruled
// out an image-supplied worker. It neither probes hosts nor pins replacements.
// Reject only if every possible platform fails.
func CheckWorkerSourceReadOnly(template core.TargetTemplate) error {
	arches, err := PreflightArchitectures(template)
	if err != nil {
		return err
	}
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
		for _, arch := range arches {
			if _, err := resolveWorkerSource(context.Background(), arch, requirement, false); err != nil {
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

// windowsPinnedSource is the cell's pin for the target and its digest.
// Preparation fills an entry that holds no build; it never takes the
// resolver's own answer, so preparation and admitted reads use the same pin.
// Admitted reads only load the cell, without resolving or the cache lock.
func windowsPinnedSource(ctx context.Context, executor core.CommandExecutor, locator *core.TargetsTargetLocator, prepare bool) (WorkerBinaryAvailability, string, error) {
	platform, err := TargetPlatform(locator, executor)
	if err != nil {
		return nil, "", err
	}
	requirement := WorkerBinaryRequirementForOs(platform.Os)
	if locator.Kind == core.TargetsTargetLocatorLocalBare {
		requirement = WorkerBinaryRequirementLocalHost
	}
	key := WorkerBinarySourceKey{Arch: platform.Architecture, Requirement: requirement}
	snapshot := PinnedWorkerBinarySources.Get()
	if snapshot == nil {
		return nil, "", windowsWorkerPinFailure(errors.New("worker sources were not pinned at startup"))
	}
	pinned := snapshot.Entries[key]
	if pinned.Availability == nil && prepare {
		if _, err := workerBinaryForArch(ctx, key.Arch, key.Requirement); err != nil {
			if ctx.Err() != nil {
				return nil, "", err
			}
			return nil, "", windowsWorkerPinFailure(err)
		}
		snapshot = PinnedWorkerBinarySources.Get()
		pinned = snapshot.Entries[key]
	}
	if pinned.Availability == nil {
		return nil, "", windowsWorkerPinFailure(fmt.Errorf("Windows worker source unavailable at daemon startup: %s", pinned.Error))
	}
	source := pinned.Availability
	digest, err := pinnedWorkerDigest(snapshot, source)
	if local, ok := source.(WorkerBinaryAvailabilityLocal); ok && err != nil {
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
		digest, err = core.WorkerExecutableDigest(local.Path)
	}
	if err != nil {
		return nil, "", windowsWorkerPinFailure(err)
	}
	return source, digest, nil
}

// WindowsRecoveryWorkerSource prepares the daemon's pinned build for recovery.
func WindowsRecoveryWorkerSource(locator *core.TargetsTargetLocator, executor core.CommandExecutor) (_ RecoveryWorkerSource, err error) {
	ctx, cancel := workerDownloadContext(context.Background(), executor)
	defer cancel(&err)
	snapshot := PinnedWorkerBinarySources.Get()
	if snapshot == nil {
		path, err := WorkerBinaryFor(locator, executor)
		if err != nil {
			return RecoveryWorkerSource{}, err
		}
		digest, err := core.WorkerExecutableDigest(path)
		return RecoveryWorkerSource{Path: path, Digest: digest}, err
	}
	availability, digest, err := windowsPinnedSource(ctx, executor, locator, true)
	if err != nil {
		return RecoveryWorkerSource{}, err
	}
	switch source := availability.(type) {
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

// OpenPinnedWorker opens only an existing startup pin. A crash report must
// never select an arbitrary file, trigger a download or repin a worker.
func OpenPinnedWorker(ctx context.Context, digest string) *os.File {
	snapshot := PinnedWorkerBinarySources.Get()
	if snapshot == nil || !isWorkerDigest(digest) {
		return nil
	}
	if _, ok := snapshotDigests(snapshot)[digest]; !ok {
		return nil
	}
	use, err := pinnedCacheUseShared(ctx, snapshot.cacheRoot)
	if err != nil {
		return nil
	}
	defer use.drop()
	// Once open, the descriptor identifies this image even across a rename.
	f, _ := os.Open(remoteWorkerKey(snapshot.cacheRoot, digest))
	return f
}

func remoteWorkerVerified(root, digest string) bool {
	_, ok := verifiedRemoteWorkers.Load(remoteWorkerKey(root, digest))
	return ok
}

func rememberVerifiedRemoteWorker(root, digest string) {
	verifiedRemoteWorkers.Store(remoteWorkerKey(root, digest), struct{}{})
}

// verifyWarmRemoteWorker is the pinning rule for a URL source: bytes already
// cached under its digest must match it, and a match is remembered. A cold
// URL is accepted; it is downloaded and verified when first needed.
func verifyWarmRemoteWorker(root, digest string) error {
	path := remoteWorkerKey(root, digest)
	if ValidateWorkerSHA256(digest) != nil || !isFile(path) {
		return nil
	}
	if err := verifyCachedWorker(path, digest); err != nil {
		return err
	}
	rememberVerifiedRemoteWorker(root, digest)
	return nil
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
