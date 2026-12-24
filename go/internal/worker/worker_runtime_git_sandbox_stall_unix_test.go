//go:build unix

package worker

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// stalledGitLookup is the Git directory lookup on a file system that stops
// answering at path until unstall is closed. entered is closed when the lookup
// reaches path, and returned when it ends.
type stalledGitLookup struct {
	path                       string
	entered, unstall, returned chan struct{}
	enter, release             sync.Once
}

func newStalledGitLookup(t *testing.T, path string) *stalledGitLookup {
	stalled := &stalledGitLookup{path: path, entered: make(chan struct{}), unstall: make(chan struct{}), returned: make(chan struct{})}
	t.Cleanup(func() { stalled.release.Do(func() { close(stalled.unstall) }) })
	return stalled
}

func (s *stalledGitLookup) lookup(harness core.HarnessKind, roots gitSandboxRoots, reading func(string)) *gitSandboxAccess {
	defer close(s.returned)
	return resolveGitSandboxAccess(harness, roots, func(path string) {
		reading(path)
		if path == s.path {
			s.enter.Do(func() { close(s.entered) })
			<-s.unstall
		}
	})
}

// finish checks that the worker's stop, which joins the preparation gate, does
// not wait for the lookup while it is still stalled, then ends the lookup.
func (s *stalledGitLookup) finish(t *testing.T, gate *preparationGate) {
	t.Helper()
	select {
	case <-gate.close():
	case <-time.After(ioTimeout):
		t.Error("Suspend waits for the stalled lookup")
	}
	select {
	case <-s.returned:
		t.Error("the lookup ended before it was released")
	default:
	}
	s.release.Do(func() { close(s.unstall) })
	<-s.returned
}

// gitSandboxLaunch is a configured-approvals launch of harness in a linked
// worktree, with a second repository as its additional directory.
func gitSandboxLaunch(t *testing.T, harness core.HarnessKind) (root, home, additional string, launch core.WorkerLaunchConfig) {
	t.Helper()
	repositories := gitSandboxTestRepositories(t)
	additional = filepath.Join(repositories.base, "additional")
	testSupportGit(repositories.base, "init", "-q", "-b", "main", additional)
	root = filepath.Join(repositories.base, "worker")
	home = gitSandboxClaudeHome(t, root)
	launch = launchConfig(home)
	launch.Harness = harness
	launch.ExecutionPolicy = core.ExecutionPolicyConfiguredApprovals
	launch.Environment = map[string]string{harness.HomeEnv(): home}
	launch.TargetEnvironment = map[string]string{"PATH": "/usr/bin:/bin"}
	launch.Cwd = repositories.worktree
	launch.AdditionalDirectories = []string{additional}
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

// A session directory that stops answering while its Git directories are
// looked up refuses an in-place reload before the coordinator hears of it, so
// nothing commits and the running harness stays. The stuck lookup holds
// neither the next reload nor Suspend (#2285).
func TestAStalledGitDirectoryLookupRefusesTheReloadBeforeItCommits(t *testing.T) {
	for _, harness := range []core.HarnessKind{core.HarnessKindClaude, core.HarnessKindCodex} {
		for _, stalls := range []string{"working directory", "additional directory"} {
			t.Run(harness.ID()+" "+stalls, func(t *testing.T) {
				root, home, additional, launch := gitSandboxLaunch(t, harness)
				path := launch.Cwd
				if stalls == "additional directory" {
					path = additional
				}
				relay := preparationTestRelay(t, root)
				var storeID string
				relay.Write(func(guard *DurableRelay) {
					storeID = *guard.OperationalState().StoreID
					_ = guard.Handle(core.RelayRequestEnvelope{
						RequestID:       "hold",
						ProtocolVersion: core.RelayProtocolVersion,
						Request:         core.RelayRequestHoldInPlaceMoveDispatch{OperationID: "move", ExpectedStoreID: storeID},
					})
				})
				endpoint, endpointErr := credentialEndpoint(&launch)
				credentials := newSharedCredentials(credentialEndpointResult{endpoint: endpoint, err: endpointErr})
				commands := newCommandChannel(1)
				reload := func(reads harnessPreparationReads) core.RelayResponseEnvelope {
					return restartHarnessInPlaceResponseWith(context.Background(), core.RelayRequestEnvelope{
						RequestID:       "reload",
						ProtocolVersion: 90,
						Request: core.RelayRequestRestartHarnessInPlace{
							OperationID: "move", ExpectedStoreID: storeID, LaunchConfig: launch,
						},
					}, commands, relay, credentials, root, &sharedSubagents{}, nil, reads)
				}

				stalled := newStalledGitLookup(t, path)
				reads := launchPreparationReads()
				reads.gitSandbox, reads.gitSandboxTimeout = stalled.lookup, 200*time.Millisecond
				response := reload(reads)
				refused, ok := response.Body.(core.RelayResponseBodyError)
				if !ok || refused.Error.Detail != nil || !strings.Contains(refused.Error.Message, path+", or the Git directory it uses, did not respond") {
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
				if entries, err := os.ReadDir(home); err != nil || len(entries) != 0 {
					t.Fatalf("the live profile home was written: %v (%v)", entries, err)
				}
				// Nothing wrote in the workspace while its state was unknown.
				if _, err := os.Lstat(filepath.Join(launch.Cwd, ".mj")); !os.IsNotExist(err) {
					t.Fatalf("the workspace was written: %v", err)
				}

				// The first lookup is still stuck; the next reload applies.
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
				if protected := gitSandboxProtected(t, harness, home); !slices.Contains(protected, filepath.Join(additional, ".git/hooks")) {
					t.Fatalf("protected = %q", protected)
				}
				stalled.finish(t, relay.preparationWriter)
			})
		}
	}
}

// Cancelling a preparation during a stalled lookup ends it at once, long
// before the step's own limit, and leaves nothing for the worker's stop to
// join.
func TestCancellingAStalledGitDirectoryLookupEndsThePreparation(t *testing.T) {
	root, _, additional, launch := gitSandboxLaunch(t, core.HarnessKindClaude)
	relay := preparationTestRelay(t, root)
	gate := relay.preparationWriter
	writer, refusal := tryAcquirePreparationWriter(gate, "worker startup")
	if refusal != nil {
		t.Fatal(refusal.Message)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stalled := newStalledGitLookup(t, additional)
	reads := launchPreparationReads()
	reads.gitSandbox = stalled.lookup
	ended := make(chan error, 1)
	go func() {
		ended <- preparationWriterTrack(ctx, writer, func(ctx context.Context) error {
			_, err := prepareHarnessPrivateWith(ctx, root, &launch, relay, nil, false, reads)
			return err
		})
	}()
	select {
	case <-stalled.entered:
	case err := <-ended:
		t.Fatalf("the preparation ended before its lookup: %v", err)
	}
	cancel()
	select {
	case err := <-ended:
		if err == nil || !strings.Contains(err.Error(), "git-sandbox cancelled") {
			t.Errorf("error = %v, want the step's cancellation", err)
		}
	case <-time.After(ioTimeout):
		t.Fatal("the cancelled preparation waits for the stalled lookup")
	}
	writer.release()
	stalled.finish(t, gate)
}

// The profile is written after a reload has committed, so it must use what the
// preparation looked up. With the repositories gone by then, a lookup in that
// step would find nothing and leave hooks and configuration unprotected. A
// launch that never looked fails instead of writing such a profile.
func TestTheHarnessProfileProtectsWhatThePreparationLookedUp(t *testing.T) {
	for _, harness := range []core.HarnessKind{core.HarnessKindClaude, core.HarnessKindCodex} {
		t.Run(harness.ID(), func(t *testing.T) {
			root, home, additional, launch := gitSandboxLaunch(t, harness)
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
