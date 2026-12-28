//go:build unix

package worker

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// stalledRead is a preparation's reads of a workspace whose file system stops
// answering at path until unstall is closed. entered is closed when a read
// reaches path, and returned when the lookup that made it ends.
type stalledRead struct {
	path                       string
	entered, unstall, returned chan struct{}
	enter, release, end        sync.Once
	// contentsOnly is a file system whose cache still answers a stat of path.
	contentsOnly bool
}

func newStalledRead(t *testing.T, path string) *stalledRead {
	stalled := &stalledRead{path: path, entered: make(chan struct{}), unstall: make(chan struct{}), returned: make(chan struct{})}
	t.Cleanup(func() { stalled.release.Do(func() { close(stalled.unstall) }) })
	return stalled
}

// wait returns once path answers.
func (s *stalledRead) wait(path string) {
	if path == s.path {
		s.enter.Do(func() { close(s.entered) })
		<-s.unstall
	}
}

func (s *stalledRead) reading(reading func(string)) func(string) {
	return func(path string) {
		reading(path)
		s.wait(path)
	}
}

// ended reports that a lookup ended, if it is the one that stalled.
func (s *stalledRead) ended() {
	select {
	case <-s.entered:
		s.end.Do(func() { close(s.returned) })
	default:
	}
}

// reads is what a launch prepares with on that file system.
func (s *stalledRead) reads() harnessPreparationReads {
	reads := launchPreparationReads()
	reads.stat = func(path string) (os.FileInfo, error) {
		if path == s.path {
			defer s.ended()
		}
		if !s.contentsOnly {
			s.wait(path)
		}
		return os.Stat(path)
	}
	reads.readFile = func(path string) ([]byte, error) {
		if path == s.path {
			defer s.ended()
		}
		s.wait(path)
		return os.ReadFile(path)
	}
	reads.gitSandbox = func(ctx context.Context, passes gitSandboxPasses, harness core.HarnessKind, roots gitSandboxRoots) (*gitSandboxAccess, error) {
		passes.reading = func(path string) {
			if path == s.path {
				defer s.ended()
			}
			s.wait(path)
		}
		return resolveGitSandboxAccess(ctx, passes, harness, roots)
	}
	reads.sessionKeep = func(ctx context.Context, cwd, sessionID string, reading func(string)) (*core.SessionKeepPlan, error) {
		defer s.ended()
		// A read the kernel holds does not see ctx end, so once released it
		// runs to its end.
		return core.PlanSessionKeepDir(context.WithoutCancel(ctx), cwd, sessionID, s.reading(reading))
	}
	return reads
}

// finish checks that the worker's stop, which joins the preparation gate, does
// not wait for the lookup while it is still stalled, then ends the lookup.
func (s *stalledRead) finish(t *testing.T, gate *preparationGate) {
	t.Helper()
	select {
	case <-gate.close():
	case <-time.After(ioTimeout):
		t.Error("Suspend waits for the stalled read")
	}
	select {
	case <-s.returned:
		t.Error("the lookup ended before it was released")
	default:
	}
	s.release.Do(func() { close(s.unstall) })
	<-s.returned
}

// gitSandboxLaunch is a launch of harness under policy in a linked worktree,
// with a second repository as its additional directory.
func gitSandboxLaunch(t *testing.T, harness core.HarnessKind, policy core.ExecutionPolicy) (root, home, additional string, launch core.WorkerLaunchConfig) {
	t.Helper()
	repositories := gitSandboxTestRepositories(t)
	additional = filepath.Join(repositories.base, "additional")
	testSupportGit(repositories.base, "init", "-q", "-b", "main", additional)
	root = filepath.Join(repositories.base, "worker")
	home = gitSandboxClaudeHome(t, root)
	launch = launchConfig(home)
	launch.Harness = harness
	launch.ExecutionPolicy = policy
	launch.Environment = map[string]string{harness.HomeEnv(): home}
	launch.TargetEnvironment = map[string]string{"PATH": "/usr/bin:/bin"}
	launch.Cwd = repositories.worktree
	launch.AdditionalDirectories = []string{additional}
	// An earlier session left its keep directory's parent.
	if err := os.MkdirAll(filepath.Join(launch.Cwd, ".mj", "keep"), 0o777); err != nil {
		t.Fatal(err)
	}
	return root, home, additional, launch
}

// gitSandboxProtected is the paths the profile in home keeps the harness from
// writing.
func gitSandboxProtected(t *testing.T, harness core.HarnessKind, home string) []string {
	t.Helper()
	if harness == core.HarnessKindClaude {
		return gitSandboxClaudeDenials(t, home)
	}
	config, err := readStagedTOML(filepath.Join(home, "config.toml"), "parse the staged profile")
	if err != nil {
		t.Fatal(err)
	}
	var protected []string
	for path, access := range config["permissions"].(map[string]any)[codexSandboxProfile].(map[string]any)["filesystem"].(map[string]any) {
		if access == "read" {
			protected = append(protected, path)
		}
	}
	return protected
}

// workspaceStall is a launch and where its workspace stops answering.
type workspaceStall struct {
	harness core.HarnessKind
	policy  core.ExecutionPolicy
	where   string
}

func (s workspaceStall) String() string {
	return s.harness.ID() + " " + string(s.policy) + " " + s.where
}

// path is the place in launch's workspace that stops answering.
func (s workspaceStall) path(launch *core.WorkerLaunchConfig) string {
	switch s.where {
	case "additional directory":
		return launch.AdditionalDirectories[0]
	case "keep directory":
		return filepath.Join(launch.Cwd, ".mj", "keep")
	case "exclude file":
		return filepath.Join(filepath.Dir(launch.Cwd), "clone", ".git", "info", "exclude")
	case "recipe file", "recipe contents":
		return filepath.Join(launch.Cwd, "mise.toml")
	default:
		return launch.Cwd
	}
}

// keepComesFirst is whether the preparation creates the keep directory before
// it reaches the stall.
func (s workspaceStall) keepComesFirst() bool { return s.recipe() }

func (s workspaceStall) recipe() bool {
	return s.where == "recipe file" || s.where == "recipe contents"
}

// arrange gives the launch what the stalled lookup needs to run at all.
func (s workspaceStall) arrange(t *testing.T, launch *core.WorkerLaunchConfig) {
	if !s.recipe() {
		return
	}
	if err := os.WriteFile(s.path(launch), []byte("[tools]\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "mise"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	launch.TargetEnvironment["PATH"] = bin + ":" + launch.TargetEnvironment["PATH"]
	launch.TargetEnvironment["MISE_DATA_DIR"] = bin
	launch.Environment[core.SessionProjectToolsRoots] = fmt.Sprintf("[%q]", launch.Cwd)
}

// workspaceStalls is a stall in each lookup of the workspace. Every harness
// and policy prepares a keep directory; only Claude and Codex with configured
// approvals look up Git directories first.
var workspaceStalls = []workspaceStall{
	{core.HarnessKindClaude, core.ExecutionPolicyConfiguredApprovals, "working directory"},
	{core.HarnessKindClaude, core.ExecutionPolicyConfiguredApprovals, "additional directory"},
	{core.HarnessKindClaude, core.ExecutionPolicyConfiguredApprovals, "keep directory"},
	{core.HarnessKindCodex, core.ExecutionPolicyConfiguredApprovals, "working directory"},
	{core.HarnessKindCodex, core.ExecutionPolicyConfiguredApprovals, "additional directory"},
	{core.HarnessKindClaude, core.ExecutionPolicyUnconstrained, "working directory"},
	{core.HarnessKindCodex, core.ExecutionPolicyUnconstrained, "exclude file"},
	{core.HarnessKindOpenCode, core.ExecutionPolicyConfiguredApprovals, "working directory"},
	{core.HarnessKindOpenCode, core.ExecutionPolicyConfiguredApprovals, "additional directory"},
	{core.HarnessKindOpenCode, core.ExecutionPolicyConfiguredApprovals, "keep directory"},
	{core.HarnessKindKimi, core.ExecutionPolicyUnconstrained, "working directory"},
	{core.HarnessKindKimi, core.ExecutionPolicyUnconstrained, "exclude file"},
	{core.HarnessKindOpenCode, core.ExecutionPolicyUnconstrained, "recipe file"},
	{core.HarnessKindOpenCode, core.ExecutionPolicyUnconstrained, "recipe contents"},
}

// A workspace that stops answering while a launch reads it refuses an in-place
// reload before the coordinator hears of it, so nothing commits and the running
// harness stays. The stuck read holds neither the next reload nor Suspend
// (#2285, #2314, #2346).
func TestAStalledWorkspaceRefusesTheReloadBeforeItCommits(t *testing.T) {
	t.Parallel()
	for _, stall := range workspaceStalls {
		t.Run(stall.String(), func(t *testing.T) {
			t.Parallel()
			root, home, additional, launch := gitSandboxLaunch(t, stall.harness, stall.policy)
			stall.arrange(t, &launch)
			path := stall.path(&launch)
			relay := preparationTestRelay(t, root)
			storeID := RelayReadValue(relay, func(guard *DurableRelay) string { return *guard.OperationalState().StoreID })
			stagedReloadHold(t, relay, storeID)
			request := core.RelayRequestEnvelope{
				RequestID:       "reload",
				ProtocolVersion: 90,
				Request: core.RelayRequestRestartHarnessInPlace{
					OperationID: "move", ExpectedStoreID: storeID, LaunchConfig: launch,
				},
			}
			stalled := newStalledRead(t, path)
			stalled.contentsOnly = stall.where == "recipe contents"
			checkStalledReload(t, root, relay, request, stalled, func() {
				if entries, err := os.ReadDir(home); err != nil || len(entries) != 0 {
					t.Fatalf("the live profile home was written: %v (%v)", entries, err)
				}
				// No keep directory was created before the stall. When the keep lookup is the one
				// that stalls, the git-sandbox step before it may already have
				// created missing Git directories (#2285).
				if _, err := os.Lstat(filepath.Join(launch.Cwd, ".mj", "keep", launch.SessionID)); !stall.keepComesFirst() && !os.IsNotExist(err) {
					t.Fatalf("the refused reload created the keep directory: %v", err)
				}
			})
			if info, err := os.Lstat(filepath.Join(launch.Cwd, ".mj", "keep", launch.SessionID)); err != nil || !info.IsDir() {
				t.Fatalf("the next reload prepared no keep directory: %v", err)
			}
			if needsGitSandbox(stall.harness, stall.policy) {
				if protected := gitSandboxProtected(t, stall.harness, home); !slices.Contains(protected, filepath.Join(additional, ".git/hooks")) {
					t.Fatalf("protected = %q", protected)
				}
			}
		})
	}
}

// A staged reload must leave its candidate private until the Git lookup
// succeeds. Retry the same candidate while the original read is still stuck.
func TestStalledGitDirectoryRefusesStagedReload(t *testing.T) {
	t.Parallel()
	root, home, additional, launch := gitSandboxLaunch(t, core.HarnessKindCodex, core.ExecutionPolicyConfiguredApprovals)
	relay, source, store := stagedReloadSetup(t, root)
	launch.SessionID = source.SessionID
	launch.AcceptedReloadOperationID = source.AcceptedReloadOperationID
	stagedReloadHold(t, relay, store)
	stagedReloadStage(t, root, launch, store)
	candidate := "candidate"
	request := stagedReloadRequest(core.RelayRequestRestartHarnessInPlace{
		OperationID: "move", ExpectedStoreID: store, CandidateID: &candidate, LaunchConfig: source,
	})
	gitDir := filepath.Join(additional, ".git")
	before := stagedReloadLiveBytes(t, root)
	checkStalledReload(t, root, relay, request, newStalledRead(t, gitDir), func() {
		if _, err := os.Lstat(filepath.Join(root, core.PendingReloadFile)); !os.IsNotExist(err) {
			t.Fatalf("pending reload after refusal: %v", err)
		}
		if !reflect.DeepEqual(stagedReloadLiveBytes(t, root), before) {
			t.Fatal("the refused reload changed the live files")
		}
		if entries, err := os.ReadDir(home); err != nil || len(entries) != 0 {
			t.Fatalf("candidate profile home after refusal = %v (%v)", entries, err)
		}
	})
	config, err := readStagedTOML(filepath.Join(home, "config.toml"), "parse the committed profile")
	if err != nil {
		t.Fatal(err)
	}
	if config["model"] != "destination" {
		t.Fatalf("the staged profile was not applied: model = %v", config["model"])
	}
	protected := gitSandboxProtected(t, launch.Harness, home)
	for _, name := range []string{"hooks", "config"} {
		if path := filepath.Join(gitDir, name); !slices.Contains(protected, path) {
			t.Errorf("%s is writable: %q", path, protected)
		}
	}
}

func checkStalledReload(t *testing.T, root string, relay *RelayCell, request core.RelayRequestEnvelope, stalled *stalledRead, checkRefused func()) {
	t.Helper()
	path := stalled.path
	launch := request.Request.(core.RelayRequestRestartHarnessInPlace).LaunchConfig
	endpoint, endpointErr := credentialEndpoint(&launch)
	credentials := newSharedCredentials(credentialEndpointResult{endpoint: endpoint, err: endpointErr})
	commands := newCommandChannel(1)
	reload := func(reads harnessPreparationReads) core.RelayResponseEnvelope {
		// A reload that wrongly reaches the coordinator would wait for it.
		ctx, stop := context.WithTimeout(context.Background(), ioTimeout)
		defer stop()
		return restartHarnessInPlaceResponseWith(ctx, request, commands, relay, credentials, root, &sharedSubagents{}, nil, reads)
	}

	reads := stalled.reads()
	// Long enough for the Git commands that run before the stall.
	reads.workspaceTimeout = 5 * time.Second
	response := reload(reads)
	refused, ok := response.Body.(core.RelayResponseBodyError)
	if !ok || refused.Error.Detail != nil || !strings.Contains(refused.Error.Message, path) || !strings.Contains(refused.Error.Message, "did not respond") {
		t.Fatalf("response = %#v, want a refusal that names %s", response.Body, path)
	}
	select {
	case <-commands.rx.Ready():
		t.Fatal("the refused reload reached the coordinator, which commits it")
	default:
	}
	if message := RelayReadValue(relay, func(guard *DurableRelay) string {
		message, _ := guard.failedAfterCommitReloadMessage()
		return message
	}); message != "" {
		t.Fatalf("the reload was recorded as failed after its commit: %s", message)
	}
	checkRefused()

	// The first read is still stuck; the next reload applies.
	applied := make(chan error, 1)
	go func() {
		request := recvTest(commands.rx).(CommandRequestReloadLaunchConfig)
		_, err := applyHarnessReloadTransition(context.Background(), relay, &taskMonitors{}, request.OnRestart)
		request.Resolved.answer(ReloadResolution{Kind: ReloadResolutionStarted})
		request.Leases.Release()
		applied <- err
	}()
	response = reload(launchPreparationReads())
	if _, ok := response.Body.(core.RelayResponseBodyOk); !ok {
		t.Fatalf("the next reload was refused: %#v", response.Body)
	}
	if err := <-applied; err != nil {
		t.Fatal(err)
	}
	stalled.finish(t, relay.preparationWriter)
}

// Cancelling a preparation during a stalled read ends it at once, long before
// the step's own limit, and leaves nothing for the worker's stop to join. A read
// that ends later writes nothing.
func TestCancellingAStalledWorkspaceReadEndsThePreparation(t *testing.T) {
	for _, stall := range []workspaceStall{
		{core.HarnessKindClaude, core.ExecutionPolicyConfiguredApprovals, "additional directory"},
		{core.HarnessKindOpenCode, core.ExecutionPolicyUnconstrained, "additional directory"},
		{core.HarnessKindOpenCode, core.ExecutionPolicyUnconstrained, "working directory"},
		{core.HarnessKindOpenCode, core.ExecutionPolicyUnconstrained, "keep directory"},
		{core.HarnessKindOpenCode, core.ExecutionPolicyUnconstrained, "exclude file"},
		{core.HarnessKindOpenCode, core.ExecutionPolicyUnconstrained, "recipe file"},
	} {
		t.Run(stall.String(), func(t *testing.T) {
			root, _, _, launch := gitSandboxLaunch(t, stall.harness, stall.policy)
			stall.arrange(t, &launch)
			relay := preparationTestRelay(t, root)
			gate := relay.preparationWriter
			writer, refusal := tryAcquirePreparationWriter(gate, "worker startup")
			if refusal != nil {
				t.Fatal(refusal.Message)
			}
			exclude := workspaceStall{where: "exclude file"}.path(&launch)
			before, err := os.ReadFile(exclude)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			stalled := newStalledRead(t, stall.path(&launch))
			ended := make(chan error, 1)
			go func() {
				ended <- preparationWriterTrack(ctx, writer, func(ctx context.Context) error {
					_, err := prepareHarnessPrivateWith(ctx, root, &launch, relay, nil, false, stalled.reads())
					return err
				})
			}()
			select {
			case <-stalled.entered:
			case err := <-ended:
				t.Fatalf("the preparation ended before its read: %v", err)
			}
			cancel()
			select {
			case err := <-ended:
				if err == nil || !strings.Contains(err.Error(), "cancel") {
					t.Errorf("error = %v, want the step's cancellation", err)
				}
			case <-time.After(ioTimeout):
				t.Fatal("the cancelled preparation waits for the stalled read")
			}
			writer.release()
			stalled.finish(t, gate)
			if stall.keepComesFirst() {
				return
			}
			if _, err := os.Lstat(filepath.Join(launch.Cwd, ".mj", "keep", launch.SessionID)); !os.IsNotExist(err) {
				t.Errorf("the late read wrote in the workspace: %v", err)
			}
			if after, err := os.ReadFile(exclude); err != nil || string(after) != string(before) {
				t.Errorf("the late read changed the exclude file: %q (%v)", after, err)
			}
		})
	}
}

// Without a Git sandbox, a launch needs only that its additional directories
// answer. One that is missing does, and nothing reads the Git directory that
// another names, which may be on a file system that does not answer (#2314).
func TestALaunchWithoutAGitSandboxIgnoresAdditionalGitDirectories(t *testing.T) {
	root, _, _, launch := gitSandboxLaunch(t, core.HarnessKindOpenCode, core.ExecutionPolicyUnconstrained)
	linked := t.TempDir()
	if err := os.WriteFile(filepath.Join(linked, ".git"), []byte("gitdir: /stalled/clone/.git/worktrees/linked\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	launch.AdditionalDirectories = []string{filepath.Join(t.TempDir(), "missing"), linked}
	reads := launchPreparationReads()
	reads.gitSandbox = func(context.Context, gitSandboxPasses, core.HarnessKind, gitSandboxRoots) (*gitSandboxAccess, error) {
		t.Error("the launch looked up Git directories")
		return nil, nil
	}
	var mu sync.Mutex
	var read []string
	reads.stat = func(path string) (os.FileInfo, error) {
		mu.Lock()
		defer mu.Unlock()
		read = append(read, path)
		return os.Stat(path)
	}
	prepared, err := prepareHarnessPrivateWith(context.Background(), root, &launch, preparationTestRelay(t, root), nil, false, reads)
	if err != nil {
		t.Fatal(err)
	}
	defer prepared.launch.Release()
	slices.Sort(read)
	want := slices.Sorted(slices.Values(launch.AdditionalDirectories))
	if !slices.Equal(read, want) {
		t.Errorf("read %q, want only the additional directories", read)
	}
}

// The profile is written after a reload has committed, so it must use what the
// preparation looked up. With the repositories gone by then, a lookup in that
// step would find nothing and leave hooks and configuration unprotected. A
// launch that never looked fails instead of writing such a profile.
func TestTheHarnessProfileProtectsWhatThePreparationLookedUp(t *testing.T) {
	for _, harness := range []core.HarnessKind{core.HarnessKindClaude, core.HarnessKindCodex} {
		t.Run(harness.ID(), func(t *testing.T) {
			root, home, additional, launch := gitSandboxLaunch(t, harness, core.ExecutionPolicyConfiguredApprovals)
			clone := filepath.Join(filepath.Dir(launch.Cwd), "clone")
			relay := preparationTestRelay(t, root)
			hooks := filepath.Join(additional, ".git/hooks")
			if err := os.RemoveAll(hooks); err != nil {
				t.Fatal(err)
			}
			prepared, err := prepareHarnessPrivate(context.Background(), root, &launch, relay, nil, false)
			if err != nil {
				t.Fatal(err)
			}
			defer prepared.launch.Release()
			// Bubblewrap would put an empty file in place of a missing directory.
			if info, err := os.Lstat(hooks); runtime.GOOS == "linux" && (err != nil || !info.IsDir()) {
				t.Fatalf("the preparation left hooks missing: %v (%v)", info, err)
			}
			for _, repository := range []string{clone, launch.Cwd, additional} {
				if err := os.Rename(repository, repository+"-away"); err != nil {
					t.Fatal(err)
				}
			}
			write := func(sandbox gitHarnessSandbox) error {
				_, _, _, err := applyProfileConfiguration(context.Background(), root, &launch, profileCapabilities{},
					prepared.launch.environment, sandbox, nil)
				return err
			}
			if err := write(gitHarnessSandbox{directories: prepared.sandbox().directories}); err == nil || !strings.Contains(err.Error(), errGitSandboxNotResolved.Error()) {
				t.Fatalf("a profile without its Git directories: error = %v", err)
			}
			if err := write(prepared.sandbox()); err != nil {
				t.Fatal(err)
			}
			protected := gitSandboxProtected(t, harness, home)
			for _, commonDir := range []string{filepath.Join(clone, ".git"), filepath.Join(additional, ".git")} {
				for _, name := range []string{"hooks", "config", "config.worktree", "modules"} {
					if path := filepath.Join(commonDir, name); !slices.Contains(protected, path) {
						t.Errorf("%s is writable: %q", path, protected)
					}
				}
			}
		})
	}
}
