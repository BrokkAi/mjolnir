// Port of mj-server/src/server/session_images.rs.
//
// Reproducible, cancellable image builds owned by one daemon incarnation.

package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/harnessinstall"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// imageOperationState: an operation keeps its whole log and result until the
// daemon exits, so every follower, including one repeating a request whose
// response was lost, can read both. Image builds are rare user-started
// operations.
type imageOperationState struct {
	log []byte
	// result is nil while the build runs.
	result *imageOutcome
}

// imageOutcome is Rust's `Result<ImageResult, String>`.
type imageOutcome struct {
	value *client.ImageResult
	// failure is the error text when value is nil.
	failure string
}

// imageOperation is one build: its log and result, a signal that they
// changed, and the cancellation of its work. The signal is a channel closed
// and replaced on every change (tokio's Notify).
type imageOperation struct {
	mu      sync.Mutex
	state   imageOperationState
	changed chan struct{}
	cancel  context.CancelFunc
	ctx     context.Context
}

func (o *imageOperation) log(bytes []byte) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.state.log = append(o.state.log, bytes...)
	o.notifyLocked()
}

// notifyLocked wakes every follower (`Notify::notify_waiters`): the channel
// they wait on is closed and replaced. The caller holds mu.
func (o *imageOperation) notifyLocked() {
	close(o.changed)
	o.changed = make(chan struct{})
}

// newImageOperation is one operation whose work stops with the daemon's
// shutdown (`shutdown.child_token()`).
func newImageOperation(shutdown context.Context) *imageOperation {
	ctx, cancel := context.WithCancel(shutdown)
	return &imageOperation{changed: make(chan struct{}), ctx: ctx, cancel: cancel}
}

// ImageBuilds are the builds one daemon incarnation owns. Use the pointer;
// the zero value is not usable, create it with NewImageBuilds.
type ImageBuilds struct {
	mu         sync.Mutex
	operations map[string]*imageOperation
	// tasks tracks the build goroutines (tokio's TaskTracker); Finish waits
	// for them.
	tasks sync.WaitGroup
}

// NewImageBuilds is `ImageBuilds::default()`.
func NewImageBuilds() *ImageBuilds {
	return &ImageBuilds{operations: map[string]*imageOperation{}}
}

// Start begins a build, or reports on the images when status is set, under
// the daemon's shutdown context.
func (b *ImageBuilds) Start(request client.ImageRequest, status bool, shutdown context.Context) (client.ImageStarted, error) {
	accepted, err := core.UpgradeActivityUnlessDraining("image build start")
	if err != nil {
		return client.ImageStarted{}, err
	}
	defer accepted.Release()
	if shutdown.Err() != nil {
		return client.ImageStarted{}, errors.New("daemon is shutting down")
	}
	operationID, err := core.NewSessionID()
	if err != nil {
		return client.ImageStarted{}, err
	}
	operation := newImageOperation(shutdown)
	b.mu.Lock()
	b.operations[operationID] = operation
	b.mu.Unlock()
	b.tasks.Add(1)
	go func() {
		defer b.tasks.Done()
		outcome := func() (outcome imageOutcome) {
			defer func() {
				if p := async.CapturePanic(recover()); p != nil {
					slog.Error("image build task panicked", "operation_id", operationID, "panic", p.Error(), "stack", p.Stack)
					outcome = imageOutcome{failure: "image build task panicked; rerun " + core.MjCommand("image build")}
				}
			}()
			result, err := runImageBuild(request, status, operation)
			if err != nil {
				return imageOutcome{failure: err.Error()}
			}
			return imageOutcome{value: &result}
		}()
		operation.mu.Lock()
		operation.state.result = &outcome
		operation.notifyLocked()
		operation.mu.Unlock()
	}()
	return client.ImageStarted{OperationID: operationID}, nil
}

// Follow reads the operation's log from offset and its result when done; nil
// when no operation has this id.
func (b *ImageBuilds) Follow(ctx context.Context, id string, offset int) (*client.ImageFollow, error) {
	b.mu.Lock()
	operation := b.operations[id]
	b.mu.Unlock()
	if operation == nil {
		return nil, nil
	}
	for {
		operation.mu.Lock()
		changed := operation.changed
		state := &operation.state
		if offset > len(state.log) {
			operation.mu.Unlock()
			return nil, errors.New("log offset exceeds the operation's log")
		}
		start := offset
		end := start
		for _, chunk := range utf8Chunks(state.log[start:]) {
			end += len(chunk.valid)
			if state.result == nil && len(chunk.invalid) > 0 && !utf8.FullRune(chunk.invalid) {
				break
			}
			end += len(chunk.invalid)
		}
		if end > start || state.result != nil {
			follow := &client.ImageFollow{
				Log:        core.LossyUTF8(state.log[start:end]),
				NextOffset: end,
			}
			if state.result != nil {
				if state.result.value != nil {
					follow.Result = &client.ImageOutcome{Ok: state.result.value}
				} else {
					failure := state.result.failure
					follow.Result = &client.ImageOutcome{Err: &failure}
				}
			}
			operation.mu.Unlock()
			return follow, nil
		}
		operation.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// utf8Chunk is one piece of `[u8]::utf8_chunks`: a valid prefix, then the
// invalid sequence after it (empty only for the last chunk of valid text).
type utf8Chunk struct {
	valid   []byte
	invalid []byte
}

// utf8Chunks splits data as `[u8]::utf8_chunks` does.
func utf8Chunks(data []byte) []utf8Chunk {
	var chunks []utf8Chunk
	for len(data) > 0 {
		i := 0
		for i < len(data) {
			r, size := utf8.DecodeRune(data[i:])
			if r == utf8.RuneError && size == 1 {
				break
			}
			i += size
		}
		chunk := utf8Chunk{valid: data[:i]}
		data = data[i:]
		if len(data) > 0 {
			invalid := utf8InvalidPrefixLength(data)
			chunk.invalid = data[:invalid]
			data = data[invalid:]
		}
		chunks = append(chunks, chunk)
	}
	return chunks
}

// utf8InvalidPrefixLength is how many bytes of an invalid sequence one
// replacement character stands for: the lead byte and the continuation bytes
// that could still have completed it.
func utf8InvalidPrefixLength(data []byte) int {
	first := data[0]
	low, high := byte(0x80), byte(0xBF)
	width := 0
	switch {
	case first >= 0xC2 && first <= 0xDF:
		width = 2
	case first == 0xE0:
		width, low = 3, 0xA0
	case first >= 0xE1 && first <= 0xEC, first == 0xEE, first == 0xEF:
		width = 3
	case first == 0xED:
		width, high = 3, 0x9F
	case first == 0xF0:
		width, low = 4, 0x90
	case first >= 0xF1 && first <= 0xF3:
		width = 4
	case first == 0xF4:
		width, high = 4, 0x8F
	default:
		return 1
	}
	n := 1
	for n < width && n < len(data) {
		next := data[n]
		if n == 1 && (next < low || next > high) {
			break
		}
		if n > 1 && (next < 0x80 || next > 0xBF) {
			break
		}
		n++
	}
	return n
}

// Cancel cancels the operation; false when none has this id.
func (b *ImageBuilds) Cancel(id string) bool {
	b.mu.Lock()
	operation := b.operations[id]
	b.mu.Unlock()
	if operation == nil {
		return false
	}
	operation.cancel()
	return true
}

// Finish cancels every operation and waits for their goroutines.
func (b *ImageBuilds) Finish(ctx context.Context) {
	b.mu.Lock()
	for _, operation := range b.operations {
		operation.cancel()
	}
	b.mu.Unlock()
	done := make(chan struct{})
	go func() {
		b.tasks.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// imageSelection is what a request resolves to.
type imageSelection struct {
	config *core.Config
	bundle string
	target *string
	name   string
}

func selectImage(request *client.ImageRequest, status bool) (imageSelection, error) {
	config, state, err := store.LoadConfigAndState()
	if err != nil {
		return imageSelection{}, err
	}
	var session *core.SessionRecord
	if request.SessionID != nil {
		session = state.Sessions.GetShared(*request.SessionID)
	}
	var bundle string
	switch {
	case request.Bundle != nil:
		bundle = *request.Bundle
	case session != nil:
		bundle = session.BundleID
	default:
		for _, id := range slices.Sorted(maps.Keys(config.Bundles)) {
			if bundleHasLocalCheckout(config.Bundles[id], request.Path) {
				bundle = id
				break
			}
		}
		if bundle == "" {
			return imageSelection{}, errors.New("cannot find this repository's bundle; use --bundle ID")
		}
	}
	if _, ok := config.Bundles[bundle]; !ok {
		return imageSelection{}, fmt.Errorf("unknown bundle %s", core.RustDebugString(bundle))
	}
	preferences, err := core.GoPreferencesLoad(core.GoPreferencesPath())
	if err != nil {
		return imageSelection{}, err
	}
	isContainer := func(targetID string) bool {
		target, ok := config.Targets[targetID]
		return ok && target.Container() != nil
	}
	var target *string
	switch {
	case request.Target != nil:
		target = request.Target
	case session != nil && isContainer(session.TargetTemplateID):
		id := session.TargetTemplateID
		target = &id
	default:
		if recipe := preferences.Recipe(request.Path); recipe != nil && isContainer(recipe.TargetID) {
			id := recipe.TargetID
			target = &id
		}
	}
	if !status && target == nil {
		return imageSelection{}, errors.New("choose a container target with --target ID or save a default target")
	}
	if target != nil && !isContainer(*target) {
		return imageSelection{}, fmt.Errorf("target %s is not a configured container target", core.RustDebugString(*target))
	}
	name := bundle
	if request.Name != nil {
		name = *request.Name
	}
	valid := name != ""
	for i := 0; i < len(name); i++ {
		b := name[i]
		if !(b >= 'a' && b <= 'z' || b >= '0' && b <= '9' || b == '.' || b == '_' || b == '-') {
			valid = false
		}
	}
	if !valid {
		return imageSelection{}, errors.New("image name must contain lowercase letters, digits, dots, underscores, or hyphens")
	}
	return imageSelection{config: &config, bundle: bundle, target: target, name: name}, nil
}

// bundleHasLocalCheckout is whether one of the bundle's repositories is the
// local checkout at path, by name or after resolving symbolic links.
func bundleHasLocalCheckout(bundle core.ProjectBundle, path string) bool {
	for _, repository := range bundle.Repositories {
		if repository.Local == nil {
			continue
		}
		if *repository.Local == path {
			return true
		}
		if root, err := core.EvalSymlinks(*repository.Local); err == nil && root == path {
			return true
		}
	}
	return false
}

// miseArtifact: only the manifest owner supplies production artifacts. This
// fixture is a temporary integration seam until Milestone 1 is merged by the
// parent.
func miseArtifact(platform string) (harnessinstall.MiseArtifact, error) {
	arch, err := harnessinstall.PlatformArch(platform)
	if err != nil {
		return harnessinstall.MiseArtifact{}, err
	}
	return harnessinstall.PinnedMise(arch)
}

// imageExecutor is a process executor that stops with ctx.
func imageExecutor(ctx context.Context) core.CancellableProcessExecutor {
	return core.NewCancellableProcessExecutor(&atomic.Bool{}).WithCancellation(ctx)
}

func imagePlatform(ctx context.Context, config *core.Config, target string) (string, error) {
	template, ok := config.Targets[target]
	if !ok {
		return "", errors.New("unknown image target")
	}
	return targets.SessionImagePlatform(template, imageExecutor(ctx))
}

func imageBuilder(ctx context.Context, config *core.Config, target, platform string, operation *imageOperation) (string, error) {
	isNitro := func(template core.TargetTemplate) bool {
		_, nitro := template.(core.TargetTemplateSshNitro)
		return nitro
	}
	if !isNitro(config.Targets[target]) {
		return target, nil
	}
	var considered []string
	var candidates []string
	for _, id := range slices.Sorted(maps.Keys(config.Targets)) {
		template := config.Targets[id]
		if _, disabled := config.DisabledTargets[id]; !disabled && template.Container() != nil && !isNitro(template) {
			candidates = append(candidates, id)
		}
	}
	isSSHEngine := func(id string) bool {
		switch config.Targets[id].(type) {
		case core.TargetTemplateSshPodman, core.TargetTemplateSshDocker, core.TargetTemplateSshAppleContainer:
			return true
		default:
			return false
		}
	}
	slices.SortStableFunc(candidates, func(a, b string) int {
		switch {
		case isSSHEngine(a) == isSSHEngine(b):
			return 0
		case !isSSHEngine(a):
			return -1
		}
		return 1
	})
	for _, id := range candidates {
		candidate, err := imagePlatform(ctx, config, id)
		if err != nil {
			considered = append(considered, fmt.Sprintf("%s (%v)", id, err))
			continue
		}
		if candidate == platform {
			host, container, _ := core.TargetTemplateImageHost(config.Targets[id])
			// The native platform probe already checked unpinned Podman and
			// Docker engines. A configured platform or Apple's fixed platform
			// answers the architecture even if the engine cannot build.
			if container.Platform != nil || host.Engine() == "container" {
				if err := probeBuilder(ctx, host); err != nil {
					considered = append(considered, fmt.Sprintf("%s (%v)", id, err))
					continue
				}
			}
			operation.log([]byte(fmt.Sprintf("Building on %s: Nitro target %s consumes %s images but has no build engine.\n", id, target, platform)))
			return id, nil
		}
		considered = append(considered, fmt.Sprintf("%s (%s)", id, candidate))
	}
	list := "none"
	if len(considered) > 0 {
		list = strings.Join(considered, ", ")
	}
	return "", fmt.Errorf("Nitro image build needs a configured Podman, Docker, or Apple container target for %s; considered: %s", platform, list)
}

func probeBuilder(ctx context.Context, host core.ImageHost) error {
	executor := imageExecutor(ctx)
	var ssh *core.SshTarget
	switch host.Kind {
	case core.ImageHostAppleContainer:
	case core.ImageHostSshAppleContainer:
		ssh = host.SSH
	default:
		command := host.Command([]string{host.Engine(), "info"}, "check the container image builder")
		_, err := targets.ExecuteChecked(executor, command)
		return err
	}
	status, err := targets.AppleContainerRuntimeStatus(ssh, executor)
	if err != nil {
		return err
	}
	switch status.Kind {
	case targets.AppleContainerStatusRunning:
		return nil
	case targets.AppleContainerStatusStopped:
		return fmt.Errorf("Apple container service is stopped: %s", status.Detail)
	case targets.AppleContainerStatusBroken:
		return fmt.Errorf("Apple container status failed with status %d: %s", status.Status, status.Detail)
	default:
		panic(fmt.Sprintf("unclassified Apple container status %d", status.Kind))
	}
}

const imageRepositoryHint = "set [images] repository in config.toml, for example:\n[images]\nrepository = \"ghcr.io/your-account/projects\""

func runImageBuild(request client.ImageRequest, status bool, operation *imageOperation) (client.ImageResult, error) {
	selection, err := selectImage(&request, status)
	if err != nil {
		return client.ImageResult{}, err
	}
	if status {
		return statusImages(&selection, &request, operation)
	}
	repository := ""
	if selection.config.Images.Repository != nil {
		repository = strings.TrimSpace(*selection.config.Images.Repository)
	}
	if !request.Print && repository == "" {
		return client.ImageResult{}, errors.New(imageRepositoryHint)
	}
	if selection.target == nil {
		return client.ImageResult{}, errors.New("image build target is missing")
	}
	target := *selection.target
	platform, err := imagePlatform(operation.ctx, selection.config, target)
	if err != nil {
		return client.ImageResult{}, err
	}
	builderID, err := imageBuilder(operation.ctx, selection.config, target, platform, operation)
	if err != nil {
		return client.ImageResult{}, err
	}
	text, err := prepareImage(selection.config, target, builderID, platform, request.Files, operation)
	if err != nil {
		return client.ImageResult{}, err
	}
	if request.Print {
		return client.ImageResult{Containerfile: &text}, nil
	}
	if repository == "" {
		return client.ImageResult{}, errors.New(imageRepositoryHint)
	}
	// The registry host is read from the repository as configured, which is
	// what the engine is asked to push to.
	configured := *selection.config.Images.Repository
	reference := fmt.Sprintf("%s/%s:%s", strings.TrimRight(configured, "/"), selection.name, harnessinstall.ImageTag(text))
	host, _, ok := core.TargetTemplateImageHost(selection.config.Targets[builderID])
	if !ok {
		return client.ImageResult{}, errors.New("builder has no container engine")
	}
	apple := host.Kind == core.ImageHostAppleContainer || host.Kind == core.ImageHostSshAppleContainer
	pull := []string{host.Engine()}
	if apple {
		pull = append(pull, "image")
	}
	pull = append(pull, "pull", reference)
	check := host.Command(pull, "check published image tag")
	existing, existingErr := engineCommand(host, check, nil, operation)
	skipped := existingErr == nil && existing.Status == 0
	if !skipped {
		if existingErr == nil {
			operation.log(existing.Stderr)
		} else {
			operation.log([]byte(fmt.Sprintf("Registry pull did not complete: %v\n", existingErr)))
		}
		if operation.ctx.Err() != nil {
			return client.ImageResult{}, errors.New("image build cancelled")
		}
		operation.log([]byte(fmt.Sprintf("Building %s\n", reference)))
		args := []string{host.Engine(), "build", "--platform", platform, "--tag", reference}
		var buildContext *string
		if apple {
			command := host.Command([]string{"mktemp", "-d"}, "create empty image build context")
			output, err := engineCommand(host, command, nil, operation)
			if err != nil {
				return client.ImageResult{}, err
			}
			if output.Status != 0 {
				return client.ImageResult{}, fmt.Errorf("cannot create empty image build context: %s", core.LossyUTF8(output.Stderr))
			}
			if !utf8.Valid(output.Stdout) {
				return client.ImageResult{}, errors.New("invalid utf-8 sequence in the empty image build context")
			}
			directory := strings.TrimSpace(string(output.Stdout))
			buildContext = &directory
		}
		if host.Engine() == "docker" {
			// Docker interprets a plain Containerfile on stdin as a build with
			// no context. Podman uses --file - for the same contract.
			args = append(args, "-")
		} else {
			args = append(args, "--file", "-")
			if buildContext != nil {
				args = append(args, *buildContext)
			}
		}
		build := host.Command(args, "build project image from stdin")
		built, builtErr := engineCommand(host, build, []byte(text), operation)
		if buildContext != nil {
			if builtErr == nil {
				cleanup := host.Command([]string{"rmdir", *buildContext}, "remove completed empty image context")
				output, err := engineCommand(host, cleanup, nil, operation)
				if err != nil {
					return client.ImageResult{}, err
				}
				if output.Status != 0 {
					return client.ImageResult{}, fmt.Errorf("cannot remove completed empty image context: %s", core.LossyUTF8(output.Stderr))
				}
			} else if host.Kind == core.ImageHostAppleContainer {
				// The local command was reaped before returning its error.
				if err := os.Remove(*buildContext); err != nil {
					return client.ImageResult{}, fmt.Errorf("remove cancelled empty image context: %w", err)
				}
			}
			// A cancelled SSH build may still be using its empty context.
		}
		if builtErr != nil {
			return client.ImageResult{}, builtErr
		}
		failure := strings.ToLower(asciiLossy(built.Stderr))
		if built.Status != 0 &&
			(strings.Contains(failure, "checksum") || strings.Contains(failure, "stdin") || strings.Contains(failure, "--file")) &&
			(strings.Contains(failure, "unknown") || strings.Contains(failure, "unsupported") ||
				strings.Contains(failure, "not support") || strings.Contains(failure, "unrecognized")) {
			version := host.Command([]string{host.Engine(), "--version"}, "read incompatible image engine version")
			output, err := engineCommand(host, version, nil, operation)
			if err != nil {
				return client.ImageResult{}, err
			}
			return client.ImageResult{}, fmt.Errorf(
				"%s: %s. Image builds require ADD --checksum and a Containerfile on stdin with an empty context. %s",
				host.Label(), strings.TrimSpace(core.LossyUTF8(output.Stdout)), engineError(&host, configured, &built))
		}
		if built.Status != 0 {
			return client.ImageResult{}, errors.New(engineError(&host, configured, &built))
		}
		if operation.ctx.Err() != nil {
			return client.ImageResult{}, errors.New("image build cancelled")
		}
		pushArgs := []string{host.Engine(), "push", reference}
		if apple {
			pushArgs = []string{host.Engine(), "image", "push", reference}
		}
		push := host.Command(pushArgs, "push project image")
		pushed, err := engineCommand(host, push, nil, operation)
		if err != nil {
			return client.ImageResult{}, err
		}
		if pushed.Status != 0 {
			return client.ImageResult{}, errors.New(engineError(&host, configured, &pushed))
		}
	} else {
		operation.log([]byte(fmt.Sprintf("Image %s already in the registry; pulled; skipping build.\n", reference)))
	}
	if operation.ctx.Err() != nil {
		return client.ImageResult{}, errors.New("image build cancelled")
	}
	image := reference
	assignment, err := core.UpgradeActivityUnlessDraining("image assignment")
	if err != nil {
		return client.ImageResult{}, err
	}
	defer assignment.Release()
	_, _, err = core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		if _, ok := config.Bundles[selection.bundle]; !ok {
			return struct{}{}, errors.New("bundle was removed during image build")
		}
		if config.Images.Bundles == nil {
			config.Images.Bundles = map[string]map[string]string{}
		}
		if config.Images.Bundles[selection.bundle] == nil {
			config.Images.Bundles[selection.bundle] = map[string]string{}
		}
		config.Images.Bundles[selection.bundle][platform] = image
		return struct{}{}, nil
	})
	if err != nil {
		return client.ImageResult{}, err
	}
	return client.ImageResult{Image: &reference, Skipped: skipped}, nil
}

// asciiLossy is `String::from_utf8_lossy(bytes)` for text that is only
// compared with ASCII words.
func asciiLossy(bytes []byte) string { return core.LossyUTF8(bytes) }

func engineError(host *core.ImageHost, repository string, output *core.CommandOutput) string {
	registry := "docker.io"
	if first, _, ok := strings.Cut(repository, "/"); ok && (strings.Contains(first, ".") || strings.Contains(first, ":") || first == "localhost") {
		registry = first
	}
	nitro := host.Kind == core.ImageHostSshNitro
	var words []string
	if nitro {
		words = []string{"sudo", "crane", "auth"}
	} else {
		words = []string{host.Engine()}
	}
	if host.Kind == core.ImageHostAppleContainer || host.Kind == core.ImageHostSshAppleContainer {
		words = append(words, "registry")
	}
	words = append(words, "login", registry)
	var login string
	switch host.Kind {
	case core.ImageHostSshPodman, core.ImageHostSshDocker, core.ImageHostSshAppleContainer, core.ImageHostSshNitro:
		command := []string{"ssh"}
		command = append(command, host.SSH.SSHArgs...)
		command = append(command, host.SSH.Destination, core.JoinRemoteCommand(words))
		login = core.JoinRemoteCommand(command)
	default:
		login = core.JoinRemoteCommand(words)
	}
	stderr := core.LossyUTF8(output.Stderr)
	failure := fmt.Sprintf("%s exited %d: %s", host.Label(), output.Status, stderr)
	lower := strings.ToLower(stderr)
	for _, message := range []string{
		"unauthorized",
		"authentication required",
		"authentication failed",
		"access denied",
		"authorization failed",
		"no basic auth credentials",
		"denied:",
		"forbidden",
	} {
		if strings.Contains(lower, message) {
			if nitro {
				return fmt.Sprintf("%s\nRun `%s -u <user> --password-stdin` with the token on stdin; Mjolnir pulls as root.", failure, login)
			}
			return fmt.Sprintf("%s\nSign in on the engine host with: %s", failure, login)
		}
	}
	return failure
}

func prepareImage(config *core.Config, target, builder, platform string, files map[string]string, operation *imageOperation) (string, error) {
	_, source, ok := core.TargetTemplateImageHost(config.Targets[target])
	if !ok {
		return "", errors.New("image target is not a container")
	}
	host, _, ok := core.TargetTemplateImageHost(config.Targets[builder])
	if !ok {
		return "", errors.New("image builder is not a container")
	}
	base := source.Image
	executor := imageExecutor(operation.ctx)
	if err := pullBaseImage(executor, host, base, platform); err != nil {
		return "", err
	}
	inspect := host.Command([]string{host.Engine(), "image", "inspect", base}, "inspect base image digest and defaults")
	output, err := engineCommand(host, inspect, nil, operation)
	if err != nil {
		return "", err
	}
	if output.Status != 0 {
		return "", errors.New(engineError(&host, base, &output))
	}
	var values any
	if err := json.Unmarshal(output.Stdout, &values); err != nil {
		return "", fmt.Errorf("decode engine image metadata: %w", err)
	}
	metadata := values
	if list, ok := values.([]any); ok && len(list) > 0 {
		metadata = list[0]
	}
	apple := host.Kind == core.ImageHostAppleContainer || host.Kind == core.ImageHostSshAppleContainer
	var digest string
	var imageConfig any
	if apple {
		architecture, ok := strings.CutPrefix(platform, "linux/")
		if !ok {
			return "", errors.New("unsupported image platform")
		}
		var variant map[string]any
		variants, _ := jsonField(metadata, "variants").([]any)
		for _, candidate := range variants {
			if jsonField(jsonField(candidate, "platform"), "os") == "linux" &&
				jsonField(jsonField(candidate, "platform"), "architecture") == architecture {
				variant, _ = candidate.(map[string]any)
				break
			}
		}
		if variant == nil {
			return "", errors.New("Apple image metadata has no requested platform variant")
		}
		text, ok := variant["digest"].(string)
		if !ok {
			return "", errors.New("Apple image variant has no manifest digest")
		}
		digest = text
		imageConfig = jsonField(jsonField(variant, "config"), "config")
	} else {
		if text, ok := jsonField(metadata, "Digest").(string); ok && text != "" {
			digest = text
		} else if digests, ok := jsonField(metadata, "RepoDigests").([]any); ok && len(digests) > 0 {
			if first, ok := digests[0].(string); ok {
				if _, after, found := strings.Cut(first, "@"); found {
					digest = after
				}
			}
		}
		if digest == "" {
			return "", errors.New("engine image metadata did not report a registry digest")
		}
		imageConfig = jsonField(metadata, "Config")
	}
	bakedNode, bakedHarnesses := harnessinstall.ParseBakedLabels(jsonField(imageConfig, "Labels"))
	var harnesses []core.HarnessKind
	for _, profile := range config.EnabledProfiles() {
		harnesses = append(harnesses, profile.Kind)
	}
	slices.SortStableFunc(harnesses, func(a, b core.HarnessKind) int { return strings.Compare(a.ID(), b.ID()) })
	harnesses = slices.Compact(harnesses)
	mise, err := miseArtifact(platform)
	if err != nil {
		return "", err
	}
	user, _ := jsonField(imageConfig, "User").(string)
	workdir, _ := jsonField(imageConfig, "WorkingDir").(string)
	reference, _, _ := strings.Cut(base, "@")
	return harnessinstall.Containerfile(&harnessinstall.ImageBase{
		BakedNode:      bakedNode,
		BakedHarnesses: bakedHarnesses,
		Reference:      reference + "@" + digest,
		User:           user,
		Workdir:        workdir,
	}, platform, &mise, files, harnesses)
}

// pullBaseImage refreshes the build's base image on the builder host, holding
// the image pull gate while it runs.
func pullBaseImage(executor core.CancellableProcessExecutor, host core.ImageHost, base, platform string) error {
	lock := targets.ImagePullMutex(&host, base)
	guard, err := targets.HoldImagePull(lock, executor.CancellationRequested, func() {})
	if err != nil {
		return err
	}
	defer guard.Release()
	refresh, ok := core.ImageRefreshFor(host, base, &platform, core.ImagePullPolicyMissing)
	if !ok {
		return errors.New("base image refresh missing")
	}
	present, err := executor.Execute(&refresh.ImageID)
	if err != nil {
		return err
	}
	if present.Status != 0 {
		output, err := executor.Execute(&refresh.Pull)
		if err != nil {
			return err
		}
		if output.Status != 0 {
			return errors.New(engineError(&refresh.Host, base, &output))
		}
	}
	return nil
}

// jsonField is `value["name"]` on a decoded `serde_json::Value`: the member of
// an object, and null (nil) for anything else.
func jsonField(value any, name string) any {
	object, ok := value.(map[string]any)
	if !ok {
		return nil
	}
	return object[name]
}

func statusImages(selection *imageSelection, request *client.ImageRequest, operation *imageOperation) (client.ImageResult, error) {
	var selectedTarget, selectedPlatform string
	selected := false
	if selection.target != nil {
		platform, err := imagePlatform(operation.ctx, selection.config, *selection.target)
		if err != nil {
			operation.log([]byte(fmt.Sprintf("Image freshness for target %s is unknown: %v\n", *selection.target, err)))
		} else {
			selectedTarget, selectedPlatform, selected = *selection.target, platform, true
		}
	}
	status := []client.ImageStatus{}
	assigned := selection.config.Images.Bundles[selection.bundle]
	for _, platform := range slices.Sorted(maps.Keys(assigned)) {
		image := assigned[platform]
		var current *bool
		noBuilder := false
		if selected && selectedPlatform == platform {
			builderID, err := imageBuilder(operation.ctx, selection.config, selectedTarget, platform, operation)
			if err != nil {
				noBuilder = true
				operation.log([]byte(fmt.Sprintf("%v\n", err)))
			} else {
				text, err := prepareImage(selection.config, selectedTarget, builderID, platform, request.Files, operation)
				if err != nil {
					operation.log([]byte(fmt.Sprintf("Image freshness for target %s is unknown: %v\n", selectedTarget, err)))
				} else {
					fresh := false
					if _, tag, found := cutLast(image, ":"); found {
						fresh = tag == harnessinstall.ImageTag(text)
					}
					current = &fresh
				}
			}
		}
		status = append(status, client.ImageStatus{Platform: platform, Image: image, Current: current, NoBuilder: noBuilder})
	}
	return client.ImageResult{Status: status}, nil
}

// cutLast is `str::rsplit_once`.
func cutLast(text, separator string) (before, after string, found bool) {
	index := strings.LastIndex(text, separator)
	if index < 0 {
		return text, "", false
	}
	return text[:index], text[index+len(separator):], true
}

func engineCommand(host core.ImageHost, command core.CommandSpec, input []byte, operation *imageOperation) (core.CommandOutput, error) {
	if operation.ctx.Err() != nil {
		return core.CommandOutput{}, errors.New("image build cancelled")
	}
	executor := imageExecutor(operation.ctx)
	guard := executor.CancelOnDrop()
	defer guard.Cancel()
	stream := strings.HasPrefix(command.Purpose, "build ") || strings.HasPrefix(command.Purpose, "push ")
	observer := func(chunk []byte) {
		if stream {
			operation.log(chunk)
		}
	}
	description := fmt.Sprintf("%s: %s", host.Label(), command.Purpose)
	output, err := executor.ExecuteWithStdinObserved(&command, bytes.NewReader(input), observer)
	if err != nil {
		return core.CommandOutput{}, fmt.Errorf("%s: %w", description, err)
	}
	return output, nil
}
