package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func podmanTestListing(name, owner, state string) []byte {
	return fmt.Appendf(nil, `[{"ID":"%064x","Names":[%q],"Labels":{%q:"true",%q:%q},"State":%q}]`, 1, name, core.ManagedLabel, core.SessionLabel, owner, state)
}

type resumePresentEngine struct {
	core.CommandExecutorDefaults
	listing  core.CommandOutput
	mu       sync.Mutex
	commands []string
}

func (e *resumePresentEngine) Execute(c *core.CommandSpec) (core.CommandOutput, error) {
	e.mu.Lock()
	e.commands = append(e.commands, c.Purpose)
	e.mu.Unlock()
	out := core.CommandOutput{}
	switch c.Purpose {
	case "check for Mjolnir session container":
		return e.listing, nil
	case "probe running Mjolnir session container":
	case "probe Mjolnir worker daemon liveness":
		out.Stdout = []byte("dead\n")
	case "probe retained environment directory":
		out.Stdout = []byte("present\n")
	case "probe Mjolnir worker root":
		out.Stdout = []byte("recoverable\n")
	default:
		return out, fmt.Errorf("injected harness preparation failure: %s", c.Purpose)
	}
	return out, nil
}
func (e *resumePresentEngine) CancellationRequestedWithoutDeadline() bool {
	return e.CancellationRequested()
}
func (e *resumePresentEngine) ExecuteCleanup(c *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(c)
}
func (e *resumePresentEngine) ExecuteCleanupWithTimeout(c *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return e.Execute(c)
}
func (e *resumePresentEngine) PauseDeadline() *core.DeadlinePause { return core.DeadlinePauseNone() }
func (e *resumePresentEngine) ExecuteWithoutDeadline(c *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(c)
}
func (e *resumePresentEngine) ExecuteWithStdinWithoutDeadline(c *core.CommandSpec, _ io.Reader) (core.CommandOutput, error) {
	return e.Execute(c)
}

// Hard-won: 94d7 resume: failed Resume deleted the container its live sub-agents used.
func TestFailedResumeKeepsPresentAndUnknownEnvironmentsWithoutAnArchive(t *testing.T) {
	const child = "MJ_GO_RESUME_PRESENT_TEST"
	if os.Getenv(child) == "" {
		dir := t.TempDir()
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName("controller::resume::tests", t.Name())).Env(child, "1").Env("MJ_WORKER_BINARY", filepath.Join(dir, "unavailable-worker")).IsolatedStore(dir))
		return
	}
	installIsolatedWriter(t)
	const id = "0123456789abcdef0123456789abcdef"
	name, err := core.ResourceName(id)
	requireNoError(t, err)
	parent := store.CheckpointTestSession(id)
	parent.State = core.SessionStateError
	parent.Checkpoint = nil
	parent.Target = core.TargetLocatorLocalPodman{ContainerID: name, WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
	requireNoError(t, store.SaveSession(&parent))
	original, err := store.SessionEnvironment(id)
	requireNoError(t, err)
	if original == nil {
		t.Fatal("missing environment")
	}
	state := core.NewStateState()
	state.Sessions.Insert(id, core.DeepClone(parent))
	state.EnvironmentOwners.Insert(id, id)
	c := controller.Controller{Config: controller.ResumeCompatibilityConfig(), State: state}
	_, err = c.RollbackFailedResume(context.Background(), id, &parent, original, false, errors.New("failure before creating a destination"), false, nil)
	requireNoError(t, err)
	env, err := store.SessionEnvironment(id)
	requireNoError(t, err)
	if env == nil || !reflect.DeepEqual(env.Placement.Target, original.Placement.Target) {
		t.Fatalf("environment: %+v", env)
	}
	c.State.Sessions.Insert(id, core.DeepClone(parent))
	requireNoError(t, store.SaveSession(&parent))
	for _, listing := range []core.CommandOutput{
		{Stdout: podmanTestListing(name, id, "running")}, {Status: 125}, {Status: 1}, {Stdout: []byte("[]")},
	} {
		missing := string(listing.Stdout) == "[]"
		e := &resumePresentEngine{listing: listing}
		err := store.WorkerTestScopeAsync(context.Background(), id, func(ctx context.Context) error {
			_, err := c.ResumeSessionControlled(ctx, id, "codex", "podman", store.SessionResumeOptions{}, e)
			return err
		})
		if err == nil {
			t.Fatal("resume succeeded")
		}
		message := fmt.Sprintf("%+v", err)
		if listing.Status != 0 && !strings.Contains(message, "Retry Resume") || missing && !strings.Contains(message, "no checkpoint") || !missing && strings.Contains(message, "no checkpoint") {
			t.Fatalf("listing %+v: %s", listing, message)
		}
		current := c.State.Sessions.Index(id)
		if missing {
			if current.Target != nil || current.State != core.SessionStateLost {
				t.Fatalf("lost session: %+v", current)
			}
			view := server.ViewerSnapshotFromConfigState(&c.Config, &c.State, 1)
			row, ok := view.Sessions.Get(id)
			if !ok || row.Capabilities.Resume || !row.Capabilities.Destroy {
				t.Fatalf("capabilities: %+v", row)
			}
		} else if !reflect.DeepEqual(current.Target, parent.Target) {
			t.Fatalf("target: %+v", current.Target)
		}
		env, err := store.SessionEnvironment(id)
		requireNoError(t, err)
		if env == nil || env.ID != original.ID || env.Phase != original.Phase || !reflect.DeepEqual(env.Placement.Target, original.Placement.Target) {
			t.Fatalf("environment: %+v", env)
		}
		for _, command := range e.commands {
			if strings.Contains(command, "remove") || strings.Contains(command, "stop") {
				t.Fatalf("commands: %v", e.commands)
			}
		}
	}
	parent.State = core.SessionStateProvisioning
	c.State.Sessions.Insert(id, core.DeepClone(parent))
	requireNoError(t, store.SaveSession(&parent))
	owner, err := store.WorkerTestPermit(context.Background(), id, "resume rollback boot regression")
	requireNoError(t, err)
	if owner == nil {
		t.Fatal("no owner")
	}
	defer owner.Release()
	ctx := owner.ScopeBlocking(context.Background())
	intent := store.WorkerRestartIntent{OperationID: owner.OperationID(), Target: parent.Target}
	requireNoError(t, store.BeginWorkerRestart(ctx, id, &intent))
	previous := parent
	previous.State = core.SessionStateError
	previous.Target = nil
	_, err = c.RollbackFailedResume(ctx, id, &previous, nil, false, errors.New("lost startup acknowledgement"), true, nil)
	requireNoError(t, err)
	current := c.State.Sessions.Index(id)
	if current.State != core.SessionStateError || !reflect.DeepEqual(current.Target, parent.Target) {
		t.Fatalf("rollback: %+v", current)
	}
	requireNoError(t, store.FinishWorkerRestart(ctx, id, intent.OperationID))
}
