// Port of the tests of mj-controller/src/controller/subagent_park.rs.
//
// This file holds the helpers every test of the module shares. The park
// tests (racing stop, failed start, native login) are in
// controller_subagent_park_stop_test.go, and the wake tests (unpark, parked
// Move boot, readiness) in controller_subagent_park_wake_test.go.

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

const (
	subagentParkMarker = "MJ_TEST_SUBAGENT_PARK_CHILD"
	// subagentParkPlacementKey names the placement a child run is on.
	subagentParkPlacementKey = "MJ_TEST_SUBAGENT_PARK_PLACEMENT"
)

// parkPlacement is the target the park tests' parent and child run on.
// Rust has only the local bare one, which it compiles for Unix only.
type parkPlacement string

const (
	// parkOnLocalBare: worker roots under the test's directory on this
	// machine, in the POSIX form these tests build, so only a Unix host runs
	// it until Milestone 5 of .agents/plans/windows-local-sessions.md.
	parkOnLocalBare parkPlacement = "local-bare"
	// parkInContainer: the parent's Docker container, which the child
	// borrows, as a sub-agent child does. Every controller has it. The
	// tests' executors and a stand-in `docker` play the container
	// (parkContainer).
	parkInContainer parkPlacement = "container"
)

const (
	parkParentID            = "parent-1"
	parkContainerTemplateID = "docker"
	parkContainerFileSystem = "park-container"
)

// parkPlacements are the placements this host runs.
func parkPlacements() []parkPlacement {
	if runtime.GOOS != "windows" {
		return []parkPlacement{parkOnLocalBare, parkInContainer}
	}
	return []parkPlacement{parkInContainer}
}

// subagentParkInChild runs the calling test alone, with a store of its own
// (Rust: `isolated`), once per requested placement (defaulting to all this host
// runs), and reports whether this process is one of those runs.
func subagentParkInChild(t *testing.T, placements ...parkPlacement) bool {
	t.Helper()
	if _, ok := os.LookupEnv(subagentParkMarker); ok {
		return true
	}
	if len(placements) == 0 {
		placements = parkPlacements()
	}
	for _, placement := range placements {
		directory := t.TempDir()
		worker := filepath.Join(directory, "worker-source")
		requireNoError(t, os.WriteFile(worker, []byte(core.WorkerBuildStamp()), 0o644))
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName("controller::subagent_park::tests", t.Name())).
			Env(subagentParkMarker, "1").
			Env(subagentParkPlacementKey, string(placement)).
			Env("MJ_WORKER_BINARY", worker).
			Env("MJ_INSTANCE", "durable-unpark-test").
			IsolatedStore(directory))
	}
	return false
}

// currentParkPlacement is the placement of this child run.
func currentParkPlacement(t *testing.T) parkPlacement {
	t.Helper()
	switch placement := parkPlacement(os.Getenv(subagentParkPlacementKey)); placement {
	case parkOnLocalBare, parkInContainer:
		return placement
	default:
		t.Fatalf("%s names no park placement: %q", subagentParkPlacementKey, placement)
		return ""
	}
}

// placeParkSession puts session on this run's placement: its own worker root
// under root, or the parent's container. The local bare placement leaves the
// session's template as it is.
func placeParkSession(t *testing.T, session *core.SessionRecord, root string) {
	t.Helper()
	switch currentParkPlacement(t) {
	case parkOnLocalBare:
		session.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(root, session.ID)}
	case parkInContainer:
		container, err := core.ResourceName(parkParentID)
		requireNoError(t, err)
		var owner *string
		if session.ID != parkParentID {
			parent := parkParentID
			owner = &parent
		}
		session.TargetTemplateID = parkContainerTemplateID
		session.Target = core.TargetLocatorLocalDocker{ContainerID: container, BorrowedFrom: owner}
	}
}

// parkContainerTemplate is the template the parent's container was created
// from.
func parkContainerTemplate() core.TargetTemplateLocalDocker {
	return core.TargetTemplateLocalDocker{ContainerTemplate: core.ContainerTemplate{
		Image:            core.DefaultSessionImage,
		PullPolicy:       core.ImagePullPolicyAuto,
		WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{},
	}}
}

// parkHostPath is where a path of the child's target is on this machine.
func parkHostPath(t *testing.T, path string) string {
	t.Helper()
	if currentParkPlacement(t) == parkOnLocalBare {
		return path
	}
	return newParkContainer(t).path(path)
}

// parkWorkerRootOnHost is the recorded child's worker root on this
// machine.
func parkWorkerRootOnHost(t *testing.T, controller *Controller) string {
	t.Helper()
	_, workerRoot, err := controller.workerPlacement(context.Background(), core.LatchRelaySession)
	requireNoError(t, err)
	return parkHostPath(t, workerRoot)
}

// Parked workers read the Move from the launch settings and report its
// receipts. The default latch protocol predates receipt lookup.
func parkedWorkerRelay(t *testing.T, root string, running bool) sessiontypes.RelaySessionTarget {
	t.Helper()
	// The relay outlives the connection that started it, and on Windows its
	// open journal keeps root from being removed.
	t.Cleanup(func() {
		if err := worker.StopStandInRelay(root); err != nil {
			t.Errorf("stop the stand-in relay: %v", err)
		}
	})
	relay := LatchRelayTarget(root, nil, ReleaseSupportSupported, running)
	if _, pinned := relay.Spec.Env[core.LatchRelayMaxProtocol]; !pinned {
		relay.Spec.Env[core.LatchRelayMaxProtocol] = strconv.FormatUint(uint64(core.RelayProtocolVersion), 10)
	}
	return relay
}

func stageRelayWorkerRoot(t *testing.T, root string, controller *Controller) {
	t.Helper()
	requireNoError(t, os.WriteFile(filepath.Join(root, "staged-worker-root"), []byte(parkWorkerRootOnHost(t, controller)), 0o600))
}

// A parent, and the stand-in relay's session registered as its child on this
// run's placement, with a report it handed back.
func registerParkChild(t *testing.T, root string) {
	t.Helper()
	parent := store.CheckpointTestSession(parkParentID)
	requireNoError(t, store.SaveSession(&parent))
	child := store.CheckpointTestSession(core.LatchRelaySession)
	placeParkSession(t, &child, root)
	record := core.SubagentRecord{
		TaskType:         nil,
		SpawnWorktree:    nil,
		ResumeWithParent: false,
		Kind:             core.SubagentKindWorker,
		ReviewerLaunch:   nil,
		ChildSessionID:   core.LatchRelaySession,
		ParentSessionID:  parkParentID,
		TaskName:         "map the parser",
		ProfileID:        "codex",
		Model:            nil,
		Effort:           nil,
		WorkingDirectory: "",
		InitialPrompt:    "map the parser",
		RequestKey:       "request-1",
		CreatedAt:        "2026-09-25T00:00:00Z",
		NoticedTurn:      nil,
		ReportedFinish:   nil,
		HandbackTool:     true,
		Orchestrator:     false,
	}
	requireNoError(t, store.SaveSubagentSession(&child, &record))
	recorded, err := store.RecordSubagentHandback(core.LatchRelaySession, &core.SubagentHandback{
		CommandID:    "task-1",
		Message:      "The parser has three entry points.",
		RecordedAtMs: 1,
	})
	requireNoError(t, err)
	if !recorded {
		t.Fatal("the handback was not recorded")
	}
}

func loadedParkController(t *testing.T) Controller {
	t.Helper()
	state, err := store.LoadState()
	requireNoError(t, err)
	config := core.DefaultConfig()
	if currentParkPlacement(t) == parkInContainer {
		config.Targets[parkContainerTemplateID] = parkContainerTemplate()
	}
	return Controller{Config: config, State: state}
}

// parkContainer plays the parent's container for the parkInContainer
// placement. Its file system is a directory of the child run's data
// directory. answer carries out there the commands the controller sends the
// container through a test's executor, and answers the probes as an image of
// this build does. The relay connection the controller starts itself goes to
// the stand-in `docker` that installParkContainerRelay puts on PATH.
type parkContainer struct {
	t    *testing.T
	root string
	// status is the engine's word for the container's state, "missing" when
	// it does not exist.
	status       async.Mutex[string]
	owner        string
	foreignLabel bool
}

// newParkContainer is the container of this child run, nil on the local
// bare placement.
func newParkContainer(t *testing.T) *parkContainer {
	t.Helper()
	if currentParkPlacement(t) != parkInContainer {
		return nil
	}
	container := &parkContainer{
		t: t, root: filepath.Join(core.CurrentDataLayout().Root(), parkContainerFileSystem), owner: parkParentID,
	}
	container.setStatus("running")
	return container
}

func (c *parkContainer) setStatus(status string) {
	c.status.With(func(current *string) { *current = status })
}

func (c *parkContainer) currentStatus() string {
	var status string
	c.status.With(func(current *string) { status = *current })
	return status
}

// Interrupted removal is a Podman state and cannot be inspected.
func parkDuringRemoval(controller *Controller, record *core.SessionRecord) {
	docker := record.Target.(core.TargetLocatorLocalDocker)
	record.TargetTemplateID = "podman"
	controller.Config.Targets["podman"] = core.TargetTemplateLocalPodman{ContainerTemplate: parkContainerTemplate().ContainerTemplate}
	record.Target = core.TargetLocatorLocalPodman{ContainerID: docker.ContainerID, BorrowedFrom: docker.BorrowedFrom, WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
}

// engineAnswer carries out the commands that read or start the container, and
// refuses every other one as the engine does while it is not running.
func (c *parkContainer) engineAnswer(command *core.CommandSpec) (core.CommandOutput, bool) {
	status := c.currentStatus()
	switch command.Purpose {
	case "check for Mjolnir session container":
		return podmanListing(c.t, c.owner, c.owner, status), true
	case "check for Mjolnir Docker session container":
		if status == "missing" {
			return core.CommandOutput{}, true
		}
		return dockerListing(c.t, c.owner), true
	case "probe running Mjolnir session container":
		if status == "running" {
			return core.CommandOutput{}, true
		}
	case "inspect Mjolnir Docker session container":
		owner := c.owner
		if c.foreignLabel {
			owner = "another-session"
		}
		return recoveryInspect(c.t, c.owner, owner, status), true
	case "start stopped Mjolnir Docker session container":
		if status == "missing" {
			return core.CommandOutput{Status: 1, Stderr: []byte("no such container")}, true
		}
		c.setStatus("running")
		return core.CommandOutput{}, true
	}
	if command.Program == "docker" && status != "running" {
		return core.CommandOutput{Status: 255, Stderr: []byte(
			"can only create exec sessions on running containers: container state improper")}, true
	}
	return core.CommandOutput{}, false
}

// path is where a path of the container is on this machine.
func (c *parkContainer) path(path string) string {
	return filepath.Join(c.root, filepath.FromSlash(path))
}

var parkLaunchConfigWrite = regexp.MustCompile(`cat > '([^']+)\.next'`)

// answer carries out command when it is one of the container's, and
// reports whether it was. Rust's `assert!` is `t.Errorf` here: answer runs
// on goroutines of the code under test.
func (c *parkContainer) answer(command *core.CommandSpec) (core.CommandOutput, bool) {
	if command.Program != "docker" || len(command.Args) == 0 {
		return core.CommandOutput{}, false
	}
	done := func(stdout []byte, err error) (core.CommandOutput, bool) {
		if err != nil {
			c.t.Errorf("the stand-in container could not %s: %v", command.Purpose, err)
			return core.CommandOutput{Status: 1, Stdout: []byte{}, Stderr: []byte(err.Error())}, true
		}
		return core.CommandOutput{Status: 0, Stdout: stdout, Stderr: []byte{}}, true
	}
	args := command.Args
	if command.Purpose == "inspect worker launch state" || command.Purpose == "read worker launch state" {
		if len(args) < 2 {
			return done(nil, errors.New("missing launch state path"))
		}
		var root string
		if command.Purpose == "inspect worker launch state" {
			root = args[len(args)-2]
		} else {
			root = filepath.Dir(args[len(args)-1])
		}
		data, err := os.ReadFile(c.path(filepath.Join(root, core.WorkerLaunchStateFile)))
		if errors.Is(err, fs.ErrNotExist) && command.Purpose == "inspect worker launch state" {
			info, rootErr := os.Stat(c.path(root))
			if rootErr != nil || !info.IsDir() {
				return core.CommandOutput{Status: 2}, true
			}
			return core.CommandOutput{Status: 1, Stdout: []byte("absent\n")}, true
		}
		if command.Purpose == "inspect worker launch state" && err == nil {
			return done(nil, nil)
		}
		return done(data, err)
	}
	for i, arg := range args {
		if arg == "finish-cutover" {
			for j := i + 1; j+1 < len(args); j++ {
				if args[j] == "--root" {
					result, err := worker.FinishCutover(c.path(args[j+1]))
					return done([]byte(result), err)
				}
			}
			return done(nil, errors.New("finish-cutover missing root"))
		}
		if arg == "read-launch" {
			for j := i + 1; j+1 < len(args); j++ {
				if args[j] == "--root" {
					record, err := worker.ReadLaunchRecord(c.path(args[j+1]))
					if err != nil {
						return done(nil, err)
					}
					data, err := json.Marshal(record)
					return done(data, err)
				}
			}
			return done(nil, errors.New("read-launch missing root"))
		}
	}
	if _, rest, ok := strings.Cut(strings.Join(args, " "), "mj-read-suspend-records"); ok {
		fields := strings.Fields(rest)
		root := strings.Trim(fields[0], "'")
		return batchedSuspendProbeAnswerReading(command, func(name string) targets.ProbeFixture {
			data, err := os.ReadFile(c.path(filepath.Join(root, name)))
			switch {
			case err == nil:
				return targets.ProbeFixture{Name: name, Status: 0, Stdout: core.LossyUTF8(data)}
			case errors.Is(err, fs.ErrNotExist):
				return targets.ProbeFixture{Name: name, Status: 44}
			}
			// The script's cat fails on what it cannot read.
			return targets.ProbeFixture{Name: name, Status: 1, Stderr: err.Error()}
		}, func() bool { return false }, "")
	}
	last := args[len(args)-1]
	if args[0] == "cp" && len(args) == 3 {
		_, destination, found := strings.Cut(args[2], ":")
		if !found {
			return done(nil, fmt.Errorf("no container path in %q", args[2]))
		}
		return done(nil, parkCopy(args[1], c.path(destination)))
	}
	switch command.Purpose {
	case "inspect session container storage":
		return done([]byte("[]"), nil)
	case "read the container image's worker build":
		return done([]byte(core.WorkerBuildID()+"\n"), nil)
	case "create target worker directories":
		for index := len(args) - 1; args[index] != "-p"; index-- {
			if err := os.MkdirAll(c.path(args[index]), 0o777); err != nil {
				return done(nil, err)
			}
		}
		return done([]byte{}, nil)
	case "replace stale Mjolnir worker launch config":
		match := parkLaunchConfigWrite.FindStringSubmatch(strings.Join(args, " "))
		body, ok := command.SensitiveStdin()
		if match == nil || !ok {
			return done(nil, fmt.Errorf("no launch configuration in %q", args))
		}
		return done([]byte{}, os.WriteFile(c.path(match[1]), body, 0o666))
	case "read parked Move worker launch config":
		body, err := os.ReadFile(c.path(last))
		return done(body, err)
	case "read staged native login":
		// The script's arguments: ownership.json, the staged login, its
		// home and the login's parent.
		ownership, err := parkReadIfPresent(c.path(args[len(args)-4]))
		if err != nil {
			return done(nil, err)
		}
		login, err := parkReadIfPresent(c.path(args[len(args)-3]))
		if err != nil {
			return done(nil, err)
		}
		return done(append(append(ownership, 0), login...), nil)
	case "replace profile configuration while retaining native state",
		"match uploaded files to the worker directory owner",
		"restrict harness profile permissions",
		"remove stale private worker staging",
		"link image worker and collect store":
		// Permissions, owners and the image's worker store: nothing a test
		// reads.
		return done([]byte{}, nil)
	}
	return core.CommandOutput{}, false
}

// parkReadIfPresent is the file's contents, or nothing when it is absent.
func parkReadIfPresent(path string) ([]byte, error) {
	body, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return []byte{}, nil
	}
	return body, err
}

// parkCopy is `docker cp`: a file to a file, or a directory's contents
// (`<directory>/.`, as the controller spells it on every host) into a
// directory.
func parkCopy(source string, destination string) error {
	directory, contents := strings.CutSuffix(source, "/.")
	if !contents {
		body, err := os.ReadFile(source)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(destination), 0o777); err != nil {
			return err
		}
		return os.WriteFile(destination, body, 0o666)
	}
	return filepath.WalkDir(directory, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(directory, path)
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return os.MkdirAll(filepath.Join(destination, relative), 0o777)
		}
		return parkCopy(path, filepath.Join(destination, relative))
	})
}

// parkContainerRelaySource is the stand-in `docker` of the parkInContainer
// placement, after sessionruntime.StandInProgram's prelude. The controller
// starts one program in the container itself, the worker proxy of its relay
// connection: this runs the stand-in relay instead, this test binary run
// again, as the local bare placement's `hel` does. It passes on the relay's
// protocol lines only, as `grep '^{'` does for `hel`.
const parkContainerRelaySource = `import json, subprocess
args = sys.argv[1:]
if len(args) < 6 or args[:2] != ["exec", "-i"] or not args[3].endswith("/hel") or args[4:6] != ["worker", "proxy"]:
    sys.stderr.write("the stand-in container runs only the worker proxy, not %%r\n" %% (args,))
    sys.exit(125)
env = dict(os.environ)
env.update(json.loads(%q))
child = subprocess.Popen([%q, "-test.run", "^" + %q + "$", "-test.v"], env=env, stdout=subprocess.PIPE)
for line in child.stdout:
    if line.startswith(b"{"):
        sys.stdout.buffer.write(line)
        sys.stdout.flush()
sys.exit(child.wait())
`

// installParkContainerRelay puts the stand-in `docker` first on this
// process's PATH, serving the relay with env.
func installParkContainerRelay(t *testing.T, env map[string]string) {
	t.Helper()
	container := newParkContainer(t)
	requireNoError(t, os.MkdirAll(container.root, 0o777))
	program, err := os.Executable()
	requireNoError(t, err)
	encoded, err := json.Marshal(env)
	requireNoError(t, err)
	bin := t.TempDir()
	sessionruntime.StandInProgram(bin, "docker",
		fmt.Sprintf(parkContainerRelaySource, encoded, program, LatchRelayChildTest))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}
