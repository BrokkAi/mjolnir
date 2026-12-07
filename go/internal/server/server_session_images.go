// Port of mj-server/src/server/session_images.rs.
//
// Reproducible, cancellable image builds owned by one daemon incarnation.

package server

import (
	"context"
	"sync"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/harnessinstall"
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
	panic("unported: mj-server/src/server/session_images.rs Operation::log")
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
	panic("unported: mj-server/src/server/session_images.rs ImageBuilds::start")
}

// Follow reads the operation's log from offset and its result when done; nil
// when no operation has this id.
func (b *ImageBuilds) Follow(ctx context.Context, id string, offset int) (*client.ImageFollow, error) {
	panic("unported: mj-server/src/server/session_images.rs ImageBuilds::follow")
}

// Cancel cancels the operation; false when none has this id.
func (b *ImageBuilds) Cancel(id string) bool {
	panic("unported: mj-server/src/server/session_images.rs ImageBuilds::cancel")
}

// Finish cancels every operation and waits for their goroutines.
func (b *ImageBuilds) Finish(ctx context.Context) {
	panic("unported: mj-server/src/server/session_images.rs ImageBuilds::finish")
}

// imageSelection is what a request resolves to.
type imageSelection struct {
	config *core.Config
	bundle string
	target *string
	name   string
}

func selectImage(request *client.ImageRequest, status bool) (imageSelection, error) {
	panic("unported: mj-server/src/server/session_images.rs select")
}

// miseArtifact: only the manifest owner supplies production artifacts. This
// fixture is a temporary integration seam until Milestone 1 is merged by the
// parent.
func miseArtifact(platform string) (harnessinstall.MiseArtifact, error) {
	panic("unported: mj-server/src/server/session_images.rs mise_artifact")
}

func imagePlatform(ctx context.Context, config *core.Config, target string) (string, error) {
	panic("unported: mj-server/src/server/session_images.rs platform")
}

func imageBuilder(ctx context.Context, config *core.Config, target, platform string, operation *imageOperation) (string, error) {
	panic("unported: mj-server/src/server/session_images.rs builder")
}

func probeBuilder(ctx context.Context, host core.ImageHost) error {
	panic("unported: mj-server/src/server/session_images.rs probe_builder")
}

func runImageBuild(request client.ImageRequest, status bool, operation *imageOperation) (client.ImageResult, error) {
	panic("unported: mj-server/src/server/session_images.rs run")
}

func engineError(host *core.ImageHost, repository string, output *core.CommandOutput) string {
	panic("unported: mj-server/src/server/session_images.rs engine_error")
}

func prepareImage(config *core.Config, target, builder, platform string, files map[string]string, operation *imageOperation) (string, error) {
	panic("unported: mj-server/src/server/session_images.rs prepare")
}

func statusImages(selection *imageSelection, request *client.ImageRequest, operation *imageOperation) (client.ImageResult, error) {
	panic("unported: mj-server/src/server/session_images.rs status_images")
}

func engineCommand(host core.ImageHost, command core.CommandSpec, input []byte, operation *imageOperation) (core.CommandOutput, error) {
	panic("unported: mj-server/src/server/session_images.rs engine_command")
}
