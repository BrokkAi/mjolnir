//go:build unix

package worker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/harnessinstall"
)

// A slow directory that answers must neither use up the time of the others nor
// make the step fail, and only directories that do not answer are named, in
// their order (#2425). Time is synctest's, so the real limit costs nothing.
func TestASlowDirectoryDoesNotUseUpTheTimeOfAnother(t *testing.T) {
	root := t.TempDir()
	directories := []string{filepath.Join(root, "slow"), filepath.Join(root, "healthy"), filepath.Join(root, "last")}
	for _, directory := range directories {
		testSupportGit(root, "init", "-q", "-b", "main", directory)
		if err := os.WriteFile(filepath.Join(directory, "mise.toml"), nil, 0o666); err != nil {
			t.Fatal(err)
		}
	}
	canonical := make([]string, len(directories))
	for index, directory := range directories {
		canonical[index] = gitSandboxCanonical(directory)
	}
	type step struct {
		name string
		// run reads directories, waiting in wait(path) at each path.
		run func(ctx context.Context, wait func(path string)) (int, error)
	}
	steps := []step{
		{"writable-directories", func(ctx context.Context, wait func(string)) (int, error) {
			budget := newPreparationStepBudget(ctx, "writable-directories", localPreparationStepTimeout)
			found, err := areDirectories(ctx, &budget, directories, func(path string) (os.FileInfo, error) { wait(path); return os.Stat(path) })
			return len(found), err
		}},
		{"project-tools-recipes", func(ctx context.Context, wait func(string)) (int, error) {
			reads := launchPreparationReads()
			reads.stat = func(path string) (os.FileInfo, error) {
				if filepath.Base(path) == harnessinstall.RecipeFiles[0] {
					wait(filepath.Dir(path))
				}
				return os.Stat(path)
			}
			var status *async.WatchCell[preparationSnapshot]
			recipes, err := readCheckoutRecipes(ctx, "", status, "project-tools-recipes", directories, reads)
			for index, recipe := range recipes {
				if recipe.root != directories[index] {
					t.Errorf("recipe %d is of %s", index, recipe.root)
				}
			}
			return len(recipes), err
		}},
	}
	for _, harness := range []core.HarnessKind{core.HarnessKindClaude, core.HarnessKindCodex} {
		steps = append(steps, step{"git-sandbox " + harness.ID(), func(ctx context.Context, wait func(string)) (int, error) {
			passes := gitSandboxTestPasses()
			passes.reading = func(path string) { wait(strings.TrimSuffix(path, "/.git")) }
			access, err := resolveGitSandboxAccess(ctx, passes, harness, gitSandboxRoots{directories, directories})
			if err != nil {
				return 0, err
			}
			protected := 0
			for _, directory := range canonical {
				hooks := filepath.Join(directory, ".git", "hooks")
				if slices.Contains(access.claude.denyWrite, hooks) || access.codex[hooks] == "read" {
					protected++
				}
			}
			return protected, nil
		}})
	}
	for _, step := range steps {
		for _, test := range []struct {
			name  string
			waits []time.Duration
			stuck []int
		}{
			{"slow but answering", []time.Duration{170 * time.Second, 15 * time.Second, 15 * time.Second}, nil},
			{"one stalled", []time.Duration{time.Hour, 15 * time.Second, 15 * time.Second}, []int{0}},
			{"slow and stalled", []time.Duration{170 * time.Second, time.Hour, 0}, []int{1}},
			{"several stalled", []time.Duration{time.Hour, 0, 2 * time.Hour}, []int{0, 2}},
		} {
			t.Run(fmt.Sprintf("%s/%s", step.name, test.name), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					// The bubble's time stops when this returns, so let the
					// reads that were left behind end first.
					defer time.Sleep(3 * time.Hour)
					answered, err := step.run(context.Background(), func(path string) {
						for index := range directories {
							if path == directories[index] || path == canonical[index] {
								time.Sleep(test.waits[index])
							}
						}
					})
					if test.stuck == nil {
						if err != nil || answered != len(directories) {
							t.Fatalf("%d directories answered, error = %v", answered, err)
						}
						return
					}
					if !errors.Is(err, context.DeadlineExceeded) {
						t.Fatalf("error = %v, want the step's limit", err)
					}
					last := -1
					for index, directory := range directories {
						at := strings.Index(err.Error(), directory)
						stuck := slices.Contains(test.stuck, index)
						if stuck != (at >= 0) || (stuck && at < last) {
							t.Errorf("error = %v, want it to name %v in order", err, test.stuck)
						}
						if stuck {
							last = at
						}
					}
				})
			})
		}
	}
}

// Cancelling a preparation ends its reads of several stalled directories at
// once, long before the step's limit (#2425).
func TestCancellingEndsTheReadsOfSeveralStalledDirectories(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		defer time.Sleep(time.Hour)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		time.AfterFunc(time.Second, cancel)
		started := time.Now()
		budget := newPreparationStepBudget(ctx, "git-sandbox-roots", localPreparationStepTimeout)
		values, stuckAt, err := allAnswered(readDirectories(ctx, &budget, []string{"/answers", "/stalled", "/stalled-too"},
			func(_ context.Context, directory string, _ func(string)) (string, error) {
				if directory != "/answers" {
					time.Sleep(time.Hour)
				}
				return directory, nil
			}))
		if values != nil || stuckAt != "" || err == nil || err.Error() != "worker preparation step git-sandbox-roots cancelled" {
			t.Errorf("values = %q, stuck at %q, error = %v, want the step's cancellation", values, stuckAt, err)
		}
		if waited := time.Since(started); waited != time.Second {
			t.Errorf("the cancelled reads were waited for: %s", waited)
		}
	})
}
