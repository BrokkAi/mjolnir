//go:build unix

package worker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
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

// Slow repositories that answer must all get their gate, and only those that
// do not answer are named, in their order (#2479). Time is synctest's.
func TestASlowRepositoryDoesNotUseUpTheTimeOfAnother(t *testing.T) {
	for _, phase := range []struct{ name, command string }{{"lookup", "--show-toplevel"}, {"write", "update-ref"}} {
		for _, test := range []struct {
			name  string
			waits []time.Duration
			stuck []int
		}{
			{"slow but answering", []time.Duration{100 * time.Second, 170 * time.Second, 100 * time.Second}, nil},
			{"one stalled", []time.Duration{time.Hour, 15 * time.Second, 15 * time.Second}, []int{0}},
			{"several stalled", []time.Duration{2 * time.Hour, 170 * time.Second, time.Hour}, []int{0, 2}},
		} {
			t.Run(phase.name+"/"+test.name, func(t *testing.T) {
				root, err := core.Canonicalize(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				repositories := reviewGateRepositories(t, root, "a", "b", "c")
				launch := reviewGateLaunch(repositories)
				synctest.Test(t, func(t *testing.T) {
					waited := make([]bool, len(repositories))
					reads := launchPreparationReads()
					reads.reviewGit = func(ctx context.Context) checkpoint.GitCommandRunner {
						return waitingGit{checkpoint.SystemGit{Context: ctx}, func(ctx context.Context, repository string, arguments []string) error {
							index := slices.Index(repositories, repository)
							if waited[index] || !slices.Contains(arguments, phase.command) {
								return nil
							}
							waited[index] = true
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
						t.Errorf("notices = %v", notices)
					}
					if test.stuck == nil {
						if err != nil {
							t.Fatal(err)
						}
					} else if !errors.Is(err, context.DeadlineExceeded) {
						t.Fatalf("error = %v, want the step's limit", err)
					}
					var named []string
					for _, index := range test.stuck {
						named = append(named, repositories[index])
					}
					if err != nil && !strings.HasPrefix(err.Error(), strings.Join(named, ", ")+" did not respond") {
						t.Errorf("error = %v, want it to name %v", err, named)
					}
					for index, repository := range repositories {
						want := !slices.Contains(test.stuck, index) && (test.stuck == nil || phase.name == "write")
						if got := reviewGatePrepared(t, repository); got != want {
							t.Errorf("%s prepared = %v, want %v", repository, got, want)
						}
					}
				})
			})
		}
	}
}

// The step ends at its limit, but a write that has not ended keeps the
// preparation gate, so that no other preparation can write beside it (#2479).
func TestAStalledReviewGateWriteKeepsThePreparationGate(t *testing.T) {
	root, err := core.Canonicalize(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repositories := reviewGateRepositories(t, root, "a", "b")
	launch := reviewGateLaunch(repositories)
	synctest.Test(t, func(t *testing.T) {
		reads := launchPreparationReads()
		reads.reviewGit = func(ctx context.Context) checkpoint.GitCommandRunner {
			return waitingGit{checkpoint.SystemGit{Context: ctx}, func(_ context.Context, repository string, arguments []string) error {
				if repository == repositories[1] && arguments[0] == "update-ref" {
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
		if reviewGatePrepared(t, repositories[1]) {
			t.Fatal("the stalled write went on after its step ended")
		}
	})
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
			// Git's helper process runs for as long as stalled exists, so it
			// ends with the test even when nothing kills it.
			bin, pidFile, stalled := t.TempDir(), filepath.Join(root, "pid"), filepath.Join(root, "stalled")
			if err := os.WriteFile(stalled, nil, 0o666); err != nil {
				t.Fatal(err)
			}
			script := fmt.Sprintf("#!/bin/sh\ncase \"$*\" in *\"%s\"*update-ref*) (while [ -e '%s' ]; do sleep 0.1; done) & echo $! > '%s.new'; mv '%s.new' '%s'; wait;; esac\nexec '%s' \"$@\"\n",
				repositories[1], stalled, pidFile, pidFile, pidFile, git)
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
			for deadline := time.Now().Add(ioTimeout); syscall.Kill(pid, 0) == nil; time.Sleep(10 * time.Millisecond) {
				// A killed orphan is a zombie until init reaps it.
				if stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); err == nil && strings.Contains(string(stat), ") Z ") {
					break
				}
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
	launch := reviewGateLaunch([]string{plain, repositories[1], bare, filepath.Join(root, "gone"), file, filepath.Join(file, "below"), repositories[0]})
	notices, err := prepareReviewGate(context.Background(), root, &launch, nil, launchPreparationReads())
	if err != nil {
		t.Fatal(err)
	}
	if !reviewGatePrepared(t, repositories[0]) {
		t.Error("the healthy repository has no gate")
	}
	if len(notices) != 1 || !strings.HasPrefix(notices[0].English(), "Before-push review in "+repositories[1]+": ") ||
		!strings.Contains(notices[0].English(), "bad config") {
		t.Errorf("notices = %q, want one for %s", english(notices), repositories[1])
	}
}

func english(messages []l10n.Message) []string {
	var texts []string
	for _, message := range messages {
		texts = append(texts, message.English())
	}
	return texts
}

// Repositories that share a hooks directory are prepared at the same time. The
// user's hook must survive that, and no repository may be refused (#2479).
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
			// Two installs would meet only now and then.
			for round := range 20 {
				if err := errors.Join(os.RemoveAll(hooks), os.Mkdir(hooks, 0o755), os.WriteFile(hook, []byte(users), 0o755)); err != nil {
					t.Fatal(err)
				}
				launch.SessionID = fmt.Sprintf("round-%d", round)
				var together sync.WaitGroup
				together.Add(len(repositories))
				reads := launchPreparationReads()
				reads.reviewGit = func(ctx context.Context) checkpoint.GitCommandRunner {
					return waitingGit{checkpoint.SystemGit{Context: ctx}, func(_ context.Context, _ string, arguments []string) error {
						if arguments[0] == "update-ref" {
							together.Done()
							together.Wait()
						}
						return nil
					}}
				}
				notices, err := prepareReviewGate(context.Background(), root, &launch, nil, reads)
				if err != nil || len(notices) != 0 {
					t.Fatalf("notices = %q, error = %v", english(notices), err)
				}
				installed, installedErr := os.ReadFile(hook)
				kept, keptErr := os.ReadFile(backup)
				if installedErr != nil || keptErr != nil || !strings.Contains(string(installed), "# mj-review-gate") || string(kept) != users {
					t.Fatalf("the user's hook was not kept: %v, %v", installedErr, keptErr)
				}
			}
			starts := testSupportGit(repositories[0], "for-each-ref", "refs/mj/session-start")
			if want := map[string]int{"linked worktrees": 20 * len(names), "core.hooksPath": 20}[shared]; len(strings.Split(starts, "\n")) != want {
				t.Fatalf("session starts = %q, want %d", starts, want)
			}
		})
	}
}
