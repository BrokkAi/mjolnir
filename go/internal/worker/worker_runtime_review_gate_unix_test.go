//go:build unix

package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// waitingGit is Git on a file system that is slow: wait is called before each
// command.
type waitingGit struct {
	git  checkpoint.SystemGit
	wait func(ctx context.Context, repository string, arguments []string) error
}

func (g waitingGit) Run(repository string, command *checkpoint.GitCommand) (checkpoint.GitOutput, error) {
	if err := g.wait(g.git.Context, repository, command.Arguments); err != nil {
		return checkpoint.GitOutput{}, err
	}
	return g.git.Run(repository, command)
}

func reviewGateRepositories(t *testing.T, root string, names ...string) []string {
	t.Helper()
	repositories := make([]string, len(names))
	for index, name := range names {
		repositories[index] = filepath.Join(root, name)
		testSupportGit(root, "init", "-q", "-b", "main", repositories[index])
		testSupportGit(repositories[index], "-c", "user.name=T", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "base")
	}
	return repositories
}

func reviewGateLaunch(directories []string) core.WorkerLaunchConfig {
	launch := launchConfig("/test/profile")
	launch.Cwd, launch.AdditionalDirectories = directories[0], directories[1:]
	launch.ReviewTrigger = core.ReviewTriggerPush
	return launch
}

// reviewGatePrepared reports whether repository has a session start and the
// push gate.
func reviewGatePrepared(t *testing.T, repository string) bool {
	t.Helper()
	hook, err := os.ReadFile(filepath.Join(repository, ".git/hooks/pre-push"))
	gated := err == nil && strings.Contains(string(hook), "# mj-review-gate")
	started := testSupportGit(repository, "for-each-ref", "refs/mj/session-start") != ""
	if gated != started {
		t.Errorf("%s: gate installed = %v, session start recorded = %v", repository, gated, started)
	}
	return gated
}

// Slow repositories that answer must all get their gate, and a message names
// only those that do not answer, in their order. Writes never overlap, because
// repositories can share a ref store or a hooks directory (#2479). Time is
// synctest's.
func TestASlowRepositoryDoesNotUseUpTheTimeOfAnother(t *testing.T) {
	const lookup, write = "--show-toplevel", "update-ref"
	for _, test := range []struct {
		name     string
		waitsAt  string
		waits    []time.Duration
		named    []int
		prepared int
	}{
		{"lookup, slow but answering", lookup, []time.Duration{100 * time.Second, 170 * time.Second, 100 * time.Second}, nil, 3},
		{"lookup, one stalled", lookup, []time.Duration{time.Hour, 15 * time.Second, 15 * time.Second}, []int{0}, 0},
		{"lookup, several stalled", lookup, []time.Duration{2 * time.Hour, 170 * time.Second, time.Hour}, []int{0, 2}, 0},
		{"write, slow but answering", write, []time.Duration{100 * time.Second, 170 * time.Second, 100 * time.Second}, nil, 3},
		{"write, stalled", write, []time.Duration{170 * time.Second, time.Hour, time.Hour}, []int{1}, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			root, err := core.Canonicalize(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			repositories := reviewGateRepositories(t, root, "a", "b", "c")
			launch := reviewGateLaunch(repositories)
			synctest.Test(t, func(t *testing.T) {
				var writing atomic.Int32
				waited := make([]bool, len(repositories))
				reads := launchPreparationReads()
				reads.git = func(ctx context.Context) checkpoint.GitCommandRunner {
					return waitingGit{checkpoint.SystemGit{Context: ctx}, func(ctx context.Context, repository string, arguments []string) error {
						index := slices.Index(repositories, repository)
						if !slices.Contains(arguments, test.waitsAt) || waited[index] {
							return nil
						}
						waited[index] = true
						if test.waitsAt == write {
							if writing.Add(1) != 1 {
								t.Errorf("%s is written to beside another repository", repository)
							}
							defer writing.Add(-1)
						}
						select {
						case <-time.After(test.waits[index]):
							return nil
						case <-ctx.Done():
							return ctx.Err()
						}
					}}
				}
				notices, err := prepareReviewGate(context.Background(), root, &launch, nil, reads)
				synctest.Wait()
				if len(notices) != 0 {
					t.Errorf("notices = %q", english(notices))
				}
				var named []string
				for _, index := range test.named {
					named = append(named, repositories[index])
				}
				if named == nil && err != nil {
					t.Fatal(err)
				}
				if named != nil && (!errors.Is(err, context.DeadlineExceeded) || !strings.HasPrefix(err.Error(), strings.Join(named, ", ")+" did not respond")) {
					t.Errorf("error = %v, want the step's limit and %v", err, named)
				}
				for index, repository := range repositories {
					if got := reviewGatePrepared(t, repository); got != (index < test.prepared) {
						t.Errorf("%s prepared = %v", repository, got)
					}
				}
			})
		})
	}
}

// The step ends at its limit, but a write that has not ended keeps the
// preparation gate and starts no other repository, so that nothing can write
// beside it (#2479).
func TestAStalledReviewGateWriteKeepsThePreparationGate(t *testing.T) {
	root, err := core.Canonicalize(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repositories := reviewGateRepositories(t, root, "a", "b")
	launch := reviewGateLaunch(repositories)
	synctest.Test(t, func(t *testing.T) {
		reads := launchPreparationReads()
		reads.git = func(ctx context.Context) checkpoint.GitCommandRunner {
			return waitingGit{checkpoint.SystemGit{Context: ctx}, func(_ context.Context, repository string, arguments []string) error {
				if repository == repositories[0] && arguments[0] == "update-ref" {
					// The system call does not end with ctx.
					time.Sleep(time.Hour)
				}
				return nil
			}}
		}
		gate := &preparationGate{}
		writer, refusal := tryAcquirePreparationWriter(gate, "first")
		if refusal != nil {
			t.Fatal(refusal)
		}
		started := time.Now()
		err := preparationWriterTrack(context.Background(), writer, func(ctx context.Context) error {
			_, err := prepareReviewGate(ctx, root, &launch, nil, reads)
			return err
		})
		writer.release()
		if waited := time.Since(started); !errors.Is(err, context.DeadlineExceeded) || waited != localPreparationStepTimeout {
			t.Fatalf("after %s: %v", waited, err)
		}
		if _, refusal := tryAcquirePreparationWriter(gate, "second"); refusal == nil || !strings.Contains(refusal.Message, "first is already in progress at review-gate ") {
			t.Fatalf("a second preparation was admitted beside the stalled write: %v", refusal)
		}
		<-gate.close()
		if waited := time.Since(started); waited != time.Hour {
			t.Fatalf("the gate was released after %s", waited)
		}
		for _, repository := range repositories {
			if reviewGatePrepared(t, repository) {
				t.Errorf("%s was written to after the step ended", repository)
			}
		}
	})
}

// The command succeeded before the deadline, but its result reaches the
// worker only after the caller has given up.
type lateGitResult struct {
	git     checkpoint.SystemGit
	command string
}

func (g lateGitResult) Run(repo string, c *checkpoint.GitCommand) (checkpoint.GitOutput, error) {
	out, err := g.git.Run(repo, c)
	if err == nil && c.Arguments[0] == g.command {
		time.Sleep(time.Hour)
	}
	return out, err
}

func TestACheckoutThatAnswersTooLateIsNotRecordedAsTheLaunch(t *testing.T) {
	for _, test := range []struct {
		command string
		before  bool
	}{
		{"rev-parse", true}, {"worktree", true},
		{"rev-parse", false}, {"worktree", false}, {"update-ref", false},
	} {
		stalled := test.command
		t.Run(fmt.Sprintf("%s/before=%v", stalled, test.before), func(t *testing.T) {
			root, err := core.Canonicalize(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			launch := rawReviewLaunch(t, root)
			synctest.Test(t, func(t *testing.T) {
				reads := launchPreparationReads()
				reads.git = func(ctx context.Context) checkpoint.GitCommandRunner {
					git := checkpoint.SystemGit{Context: ctx}
					if test.before {
						return waitingGit{git, func(_ context.Context, _ string, args []string) error {
							if args[0] == stalled {
								time.Sleep(time.Hour)
							}
							return nil
						}}
					}
					return lateGitResult{git, stalled}
				}
				gate := &preparationGate{}
				writer, refusal := tryAcquirePreparationWriter(gate, "first")
				if refusal != nil {
					t.Fatal(refusal)
				}
				attempt := launch
				err := preparationWriterTrack(context.Background(), writer, func(ctx context.Context) error {
					relay := preparationTestRelay(t, root)
					defer relay.Close()
					if stalled == "update-ref" {
						_, err := prepareHarnessPrivateWith(ctx, root, &attempt, relay, async.NewWatchCell(preparationSnapshot{}), true, reads)
						return err
					}
					record, err := prepareRawLaunchBase(ctx, root, &attempt, relay, nil, reads)
					if record != nil {
						t.Error("timeout returned a launch record")
					}
					return err
				})
				writer.release()
				defer func() { <-gate.close() }()
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("expected timeout, got %v", err)
				}
				requireNoRawLaunch(t, launch)
			})
			requireNoRawLaunch(t, launch)
			if stalled != "update-ref" {
				return
			}

			// The retry must capture the new HEAD before session keep changes it again.
			advance := func(message string) {
				testSupportGit(launch.Cwd, "commit", "-q", "--allow-empty", "-m", message)
			}
			advance("retry")
			want := testSupportGit(launch.Cwd, "rev-parse", "HEAD")
			reads := launchPreparationReads()
			reads.sessionKeep = func(ctx context.Context, cwd, id string, reading func(string)) (*core.SessionKeepPlan, error) {
				advance("session keep")
				return core.PlanSessionKeepDir(ctx, cwd, id, reading)
			}
			relay := preparationTestRelay(t, root)
			defer relay.Close()
			prepared, err := prepareHarnessPrivateWith(context.Background(), root, &launch, relay, async.NewWatchCell(preparationSnapshot{}), true, reads)
			if err != nil {
				t.Fatal(err)
			}
			defer prepared.launch.Release()
			defer prepared.gitSetup.remove()
			requireNoRawLaunch(t, launch)
			if prepared.rawLaunch == nil || testSupportGit(launch.Cwd, "rev-parse", "HEAD") == want {
				t.Fatal("retry did not capture a base and advance HEAD")
			}
			if err := prepared.rawLaunch.WriteIfAbsent(context.Background()); err != nil {
				t.Fatal(err)
			}
			record, err := checkpoint.ReadLaunchRecord(checkpoint.SystemGit{}, launch.Cwd, launch.SessionID)
			if err != nil || record == nil || record.Base != want {
				t.Fatalf("retry record = %+v, %v, want base %s", record, err, want)
			}
		})
	}
}

func TestFailedACPSetupLeavesNoRawLaunch(t *testing.T) {
	root := t.TempDir()
	launch := rawReviewLaunch(t, root)
	relay := preparationTestRelay(t, root)
	defer relay.Close()
	spec := filepath.Join(root, "acp-supervisor.json")
	if err := os.Mkdir(spec, 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	wakes := newDispatchWakeChannel()
	endpoint, err := credentialEndpoint(&launch)
	setup := harnessPreparationSetup{root: root, config: launch, relay: relay, dispatchWake: wakes, credentials: credentialEndpointResult{endpoint: endpoint, err: err}}
	_, err = prepareAndStartHarness(ctx, cancel, setup, &wakes, async.NewWatchCell(preparationSnapshot{}))
	if err == nil || !strings.Contains(err.Error(), "acp-supervisor.json") {
		t.Fatalf("expected supervisor spec write failure, got %v", err)
	}
	if !RelayReadValue(relay, func(guard *DurableRelay) bool { return guard.rawLaunch != nil }) {
		t.Fatal("ACP setup failed without handing the launch record to the relay")
	}
	requireNoRawLaunch(t, launch)
}

// Run the hold in a child so the test can observe whether cancellation
// reaches Git's descendants. Losing the test must also stop the update.
func reviewGateGitScript(repository, hold, pidFile, git string) string {
	return fmt.Sprintf(`#!/bin/sh
case "$*" in
  *%s*update-ref*)
    (%s) &
    child=$!
    pid_file=%s
    echo "$child" > "$pid_file.new"
    mv "$pid_file.new" "$pid_file"
    wait "$child" || exit $? ;;
esac
exec %s "$@"
`, core.PosixQuote(repository), hold, core.PosixQuote(pidFile), core.PosixQuote(git))
}

func TestFailedReviewGateHoldAbortsGitUpdate(t *testing.T) {
	root := t.TempDir()
	called := filepath.Join(root, "called")
	core.InstallScriptOnlyFake(root, "git", ": > "+core.PosixQuote(called)+"\n")
	script := reviewGateGitScript("repo", "exit 7", filepath.Join(root, "pid"), filepath.Join(root, "git"))
	out, err := core.RunWithInput(exec.Command("/bin/sh", "-c", script, "git", "-C", "repo", "update-ref"), nil)
	if err != nil || out.Status.ExitCode() != 7 {
		t.Errorf("failed hold: status %v, error %v, stderr %s", out.Status, err, out.Stderr)
	}
	if _, err := os.Stat(called); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Git ran after the hold failed or its marker was unreadable: %v", err)
	}
}

// Cancelling a preparation, and a step's limit, kill the Git commands of the
// review gate before the preparation gate is released (#2479).
func TestEndingTheReviewGateKillsItsGitCommands(t *testing.T) {
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	for _, cancelled := range []bool{true, false} {
		t.Run(fmt.Sprintf("cancelled=%v", cancelled), func(t *testing.T) {
			root, err := core.Canonicalize(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			repositories := reviewGateRepositories(t, root, "a", "b")
			launch := reviewGateLaunch(repositories)
			// Hold Git while the marker exists and the test is alive.
			bin, pidFile, stalled := t.TempDir(), filepath.Join(root, "pid"), filepath.Join(root, "stalled")
			if err := os.WriteFile(stalled, nil, 0o666); err != nil {
				t.Fatal(err)
			}
			hold := core.TestShellWait(t, "[ -e "+core.PosixQuote(stalled)+" ]")
			script := reviewGateGitScript(repositories[1], hold, pidFile, git)
			if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
			reads := launchPreparationReads()
			if !cancelled {
				reads.workspaceTimeout = 5 * time.Second
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var pid int
			seen := make(chan struct{})
			go func() {
				defer close(seen)
				for deadline := time.Now().Add(ioTimeout); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
					if text, err := os.ReadFile(pidFile); err == nil {
						pid, _ = strconv.Atoi(strings.TrimSpace(string(text)))
						break
					}
				}
				if cancelled {
					cancel()
				}
			}()
			gate := &preparationGate{}
			writer, _ := tryAcquirePreparationWriter(gate, "first")
			err = preparationWriterTrack(ctx, writer, func(ctx context.Context) error {
				_, err := prepareReviewGate(ctx, root, &launch, nil, reads)
				return err
			})
			writer.release()
			<-seen
			if pid == 0 {
				t.Fatalf("Git never stalled: %v", err)
			}
			// The step reports its cancellation, or the one that Git reported if
			// Git ended first.
			if cancelled && !errors.Is(err, context.Canceled) && (err == nil || err.Error() != "worker preparation step review-gate cancelled") {
				t.Fatalf("error = %v, want the cancellation", err)
			}
			if !cancelled && (err == nil || !strings.HasPrefix(err.Error(), repositories[1]+" did not respond")) {
				t.Fatalf("error = %v, want it to name %s", err, repositories[1])
			}
			select {
			case <-gate.close():
			case <-time.After(ioTimeout):
				t.Fatal("the gate is still held")
			}
			// A killed orphan is a zombie until init reaps it; it has stopped.
			for deadline := time.Now().Add(ioTimeout); client.ProcessIsAlive(uint32(pid)); time.Sleep(10 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("a Git process outlived the preparation gate")
				}
			}
		})
	}
}

// A directory that is in no repository has nothing to gate, but one that Git
// refuses to read is reported, not taken for a plain directory (#2479).
func TestTheReviewGateReportsARepositoryGitCannotRead(t *testing.T) {
	root, err := core.Canonicalize(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repositories := reviewGateRepositories(t, root, "healthy", "broken")
	// A linked worktree whose repository is gone, for example not mounted.
	dangling := filepath.Join(root, "dangling")
	if err := errors.Join(os.Mkdir(dangling, 0o755), os.WriteFile(filepath.Join(dangling, ".git"), []byte("gitdir: "+filepath.Join(root, "unmounted")+"\n"), 0o666)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repositories[1], ".git/config"), []byte("[broken\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	plain, bare, file := filepath.Join(root, "plain"), filepath.Join(root, "bare.git"), filepath.Join(root, "file")
	testSupportGit(root, "init", "-q", "--bare", bare)
	if err := errors.Join(os.Mkdir(plain, 0o755), os.WriteFile(file, nil, 0o666)); err != nil {
		t.Fatal(err)
	}
	// Git's messages decide, so they must not depend on the language.
	t.Setenv("LC_ALL", "de_DE.UTF-8")
	t.Setenv("LANGUAGE", "de")
	launch := reviewGateLaunch([]string{plain, repositories[1], bare, filepath.Join(root, "gone"), file, filepath.Join(file, "below"), dangling, repositories[0]})
	notices, err := prepareReviewGate(context.Background(), root, &launch, nil, launchPreparationReads())
	if err != nil {
		t.Fatal(err)
	}
	if !reviewGatePrepared(t, repositories[0]) {
		t.Error("the healthy repository has no gate")
	}
	// Git versions word the missing repository differently.
	unreadable := []struct{ directory, reason string }{{repositories[1], "bad config"}, {dangling, "resolve checkout " + dangling + ": fatal: "}}
	if len(notices) != len(unreadable) {
		t.Fatalf("notices = %q, want one for each of %v", english(notices), unreadable)
	}
	for index, want := range unreadable {
		if text := notices[index].English(); !strings.HasPrefix(text, "Before-push review in "+want.directory+": ") || !strings.Contains(text, want.reason) {
			t.Errorf("notice = %q, want one for %v", text, want)
		}
	}
}

func english(messages []l10n.Message) []string {
	var texts []string
	for _, message := range messages {
		texts = append(texts, message.English())
	}
	return texts
}

// Repositories that share a hooks directory, and linked worktrees that share a
// ref store, must all be prepared and must keep the user's hook (#2479).
func TestRepositoriesThatShareAHooksDirectoryKeepTheUsersHook(t *testing.T) {
	for _, shared := range []string{"linked worktrees", "core.hooksPath"} {
		t.Run(shared, func(t *testing.T) {
			root, err := core.Canonicalize(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			names := []string{"a", "b", "c", "d", "e", "f"}
			var repositories []string
			hooks := filepath.Join(root, "a/.git/hooks")
			if shared == "core.hooksPath" {
				hooks = filepath.Join(root, "hooks")
				repositories = reviewGateRepositories(t, root, names...)
				for _, repository := range repositories {
					testSupportGit(repository, "config", "core.hooksPath", hooks)
				}
			} else {
				repositories = reviewGateRepositories(t, root, "a")
				for _, name := range names[1:] {
					repositories = append(repositories, filepath.Join(root, name))
					testSupportGit(repositories[0], "worktree", "add", "-q", "--detach", filepath.Join(root, name))
				}
			}
			const users = "#!/bin/sh\nexit 0\n"
			hook, backup := filepath.Join(hooks, "pre-push"), filepath.Join(hooks, "pre-push.before-mj")
			launch := reviewGateLaunch(repositories)
			if err := errors.Join(os.MkdirAll(hooks, 0o755), os.WriteFile(hook, []byte(users), 0o755)); err != nil {
				t.Fatal(err)
			}
			notices, err := prepareReviewGate(context.Background(), root, &launch, nil, launchPreparationReads())
			if err != nil || len(notices) != 0 {
				t.Fatalf("notices = %q, error = %v", english(notices), err)
			}
			installed, installedErr := os.ReadFile(hook)
			kept, keptErr := os.ReadFile(backup)
			if installedErr != nil || keptErr != nil || !strings.Contains(string(installed), "# mj-review-gate") || string(kept) != users {
				t.Fatalf("the user's hook was not kept: %v, %v", installedErr, keptErr)
			}
			starts := testSupportGit(repositories[0], "for-each-ref", "refs/mj/session-start")
			if want := map[string]int{"linked worktrees": len(names), "core.hooksPath": 1}[shared]; len(strings.Split(starts, "\n")) != want {
				t.Fatalf("session starts = %q, want %d", starts, want)
			}
		})
	}
}

// The published state must follow the tools the reloaded harness gets, not
// the ones the previous harness had: verdict messages ask for the review tools
// only when the harness has them (#2497). Claude gets no Mjolnir servers when it
// runs on the person's own profile, whatever the launch offers.
func TestReloadPublishesWhetherTheHarnessGetsTheReviewTools(t *testing.T) {
	for _, test := range []struct {
		name    string
		trigger core.ReviewTrigger
		profile string
		offered bool
	}{
		{"push", core.ReviewTriggerPush, "profile", true},
		{"off", core.ReviewTriggerOff, "profile", false},
		{"shared-profile", core.ReviewTriggerPush, "shared", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			home := filepath.Join(root, test.profile)
			if err := os.MkdirAll(home, 0o700); err != nil {
				t.Fatal(err)
			}
			launch := launchConfig(root)
			launch.Cwd = root
			launch.Harness = core.HarnessKindClaude
			launch.HarnessHome = home
			launch.Environment = map[string]string{"CLAUDE_CONFIG_DIR": home, core.SessionMessageMCPEnv: "1"}
			launch.ReviewTrigger = test.trigger
			durable, err := openRelay(t, root, launch.SessionID, "1.0.0")
			if err != nil {
				t.Fatal(err)
			}
			relay := NewRelayCell(durable)
			var storeID string
			relay.Write(func(guard *DurableRelay) {
				if published := guard.OperationalState().ReviewTools; published != nil {
					t.Errorf("review tools = %v before a launch decided them", *published)
				}
				guard.SetReviewTools(!test.offered)
				storeID = *guard.OperationalState().StoreID
				guard.Handle(core.RelayRequestEnvelope{
					RequestID:       "hold",
					ProtocolVersion: core.RelayProtocolVersion,
					Request:         core.RelayRequestHoldInPlaceMoveDispatch{OperationID: "move", ExpectedStoreID: storeID},
				})
			})
			endpoint, endpointErr := credentialEndpoint(&launch)
			credentials := newSharedCredentials(credentialEndpointResult{endpoint: endpoint, err: endpointErr})
			commands := newCommandChannel(1)
			shared := &sharedSubagents{}
			defer shared.stop()
			applied := core.Spawn(func() error {
				reload, ok := recvTest(commands.rx).(CommandRequestReloadLaunchConfig)
				if !ok {
					return errors.New("the restart sent no reload")
				}
				if reload.Leases != nil {
					defer reload.Leases.Release()
				}
				_, err := applyHarnessReloadTransition(context.Background(), relay, &taskMonitors{}, reload.OnRestart)
				if err != nil {
					reload.Resolved.answer(ReloadResolution{Kind: ReloadResolutionRefusedBeforeCommit, Message: err.Error()})
					return err
				}
				reload.Resolved.answer(ReloadResolution{Kind: ReloadResolutionStarted})
				return nil
			})
			response := restartHarnessInPlaceResponse(context.Background(), core.RelayRequestEnvelope{
				RequestID:       "reload",
				ProtocolVersion: 90,
				Request:         core.RelayRequestRestartHarnessInPlace{OperationID: "move", ExpectedStoreID: storeID, LaunchConfig: launch},
			}, commands, relay, credentials, root, shared, nil)
			if _, ok := response.Body.(core.RelayResponseBodyOk); !ok {
				t.Fatalf("response = %#v", response.Body)
			}
			if err, joinErr := applied.Join(context.Background()); joinErr != nil || err != nil {
				t.Fatal(joinErr, err)
			}
			var profile struct {
				Servers map[string]json.RawMessage `json:"mcpServers"`
			}
			if data, err := os.ReadFile(filepath.Join(home, ".claude.json")); err == nil {
				if err := json.Unmarshal(data, &profile); err != nil {
					t.Fatal(err)
				}
			} else if !errors.Is(err, fs.ErrNotExist) {
				t.Fatal(err)
			}
			if _, registered := profile.Servers[core.ReviewMCPServer]; registered != test.offered {
				t.Fatalf("the reloaded profile registers %s = %v, want %v", core.ReviewMCPServer, registered, test.offered)
			}
			relay.Write(func(guard *DurableRelay) {
				if published := guard.OperationalState().ReviewTools; published == nil || *published != test.offered {
					t.Errorf("published review tools = %v, want %v", published, test.offered)
				}
			})
		})
	}
}
