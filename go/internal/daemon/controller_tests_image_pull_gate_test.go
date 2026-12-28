package daemon

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/daemonfeed"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

type imageGateLaunch struct {
	imageTestExecutor
	release chan struct{}
	once    sync.Once
	waits   atomic.Int32
	notices chan string
}

func (l *imageGateLaunch) NotifyNotice(notice l10n.Message) {
	l.notices <- notice.English()
	l.waits.Add(1)
	l.once.Do(func() { close(l.release) })
}

// Hard-won: 0703826: EC2 warming bypassed the gate used by session launches.
func TestACreateWaitsForTheInFlightPullOfItsImage(t *testing.T) {
	const image = "ghcr.io/example/preload-coordination:1"
	started := make(chan struct{})
	release := make(chan struct{})
	var ready atomic.Bool
	download := &imageTestExecutor{}
	download.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
		if len(command.Args) > 0 && command.Args[0] == "pull" {
			close(started)
			<-release
			ready.Store(true)
		}
		output := core.CommandOutput{Stdout: []byte{}, Stderr: []byte{}}
		if ready.Load() {
			output.Stdout = []byte("sha256:preloaded\n")
		}
		return output, nil
	}
	refresh, ok := core.ImageRefreshFor(core.ImageHost{Kind: core.ImageHostLocalPodman}, image, nil, core.ImagePullPolicyMissing)
	if !ok {
		t.Fatal("no image refresh")
	}
	finished := make(chan error, 1)
	go func() {
		_, err := RefreshHostImage(&refresh, download, func(daemonfeed.ImageRefreshReport) {})
		finished <- err
	}()
	select {
	case <-started:
	case err := <-finished:
		t.Fatalf("download ended before pull: %v", err)
	}
	launch := &imageGateLaunch{release: release, notices: make(chan string, 1)}
	launch.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
		return core.CommandOutput{}, fmt.Errorf("unexpected command: %v", command)
	}
	target := &core.TargetsTargetTemplate{Kind: core.TargetsTargetTemplateLocalPodman, Container: &core.TargetsContainerTemplate{Image: image, PullPolicy: core.ImagePullPolicyMissing}}
	type launchResult struct {
		ready bool
		err   error
	}
	launched := make(chan launchResult, 1)
	go func() {
		result, err := targets.WithImageReady(target, launch, func() (bool, error) { return ready.Load(), nil })
		launched <- launchResult{result, err}
	}()
	var outcome launchResult
	select {
	case outcome = <-launched:
	case <-time.After(5 * time.Second):
		launch.once.Do(func() { close(release) })
		<-finished //nolint:errcheck // joins the goroutine before failing
		<-launched
		t.Fatal("launch did not report waiting for the image pull")
	}
	result, err := outcome.ready, outcome.err
	launch.once.Do(func() { close(release) })
	if downloadErr := <-finished; downloadErr != nil {
		t.Fatal(downloadErr)
	}
	if err != nil {
		t.Fatal(err)
	}
	if !result {
		t.Fatal("launch ran before preload finished")
	}
	if launch.waits.Load() != 1 {
		t.Fatalf("waits: %d", launch.waits.Load())
	}
	if notice := <-launch.notices; !strings.Contains(notice, "Waiting for image") {
		t.Fatalf("notice: %s", notice)
	}
}
