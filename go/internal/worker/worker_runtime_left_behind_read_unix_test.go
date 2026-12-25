//go:build unix

package worker

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
)

// leftBehindReadVariable makes this test binary a worker whose preparation step
// runs a Git that does not answer. Its value is the step, then "cancel" to end
// the preparation and exit at once or "wait" to go on until it is killed, then
// the directory with the checkout and the Git's process ID file.
const leftBehindReadVariable = "MJ_TEST_LEFT_BEHIND_READ"

func init() {
	arguments := strings.SplitN(os.Getenv(leftBehindReadVariable), " ", 3)
	if len(arguments) != 3 {
		return
	}
	step, end, root := arguments[0], arguments[1], arguments[2]
	launch := reviewGateLaunch([]string{filepath.Join(root, "checkout")})
	reads := launchPreparationReads()
	ctx, cancel := context.WithCancel(context.Background())
	if end == "cancel" {
		go func() {
			for !fileExists(filepath.Join(root, "pid")) {
				time.Sleep(time.Millisecond)
			}
			cancel()
		}()
	}
	var err error
	if step == "session-keep" {
		err = prepareSessionKeep(ctx, root, &launch, nil, reads)
	} else {
		_, err = prepareReviewGate(ctx, root, &launch, nil, reads)
	}
	fmt.Print(err)
	os.Exit(0)
}

// A preparation does not wait for a read that it gave up on, so the worker can
// end while the read's Git still runs. That Git must end too, however the worker
// ends, and also when it ignores SIGTERM (#2496).
func TestAGitCommandOfAPreparationReadEndsWithTheWorker(t *testing.T) {
	t.Parallel()
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []string{"session-keep", "review-gate-repositories"} {
		for _, end := range []string{"cancel", "wait"} {
			t.Run(step+" "+end, func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				bin, pidFile := filepath.Join(root, "bin"), filepath.Join(root, "pid")
				for _, directory := range []string{bin, filepath.Join(root, "checkout")} {
					if err := os.Mkdir(directory, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				// It ends by itself some time after the test has failed.
				script := fmt.Sprintf("#!/bin/sh\ntrap '' TERM\necho $$ > '%s.new'\nmv '%s.new' '%s'\nexec sleep %d\n",
					pidFile, pidFile, pidFile, int((3 * ioTimeout).Seconds()))
				if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
					t.Fatal(err)
				}
				// The late read can still log to standard error.
				var ended, log strings.Builder
				worker := exec.Command(program)
				worker.Env = append(os.Environ(), "PATH="+bin+":/usr/bin:/bin",
					leftBehindReadVariable+"="+step+" "+end+" "+root)
				worker.Stdout, worker.Stderr = &ended, &log
				if err := worker.Start(); err != nil {
					t.Fatal(err)
				}
				exited := make(chan error, 1)
				go func() { exited <- worker.Wait() }()
				for deadline := time.Now().Add(ioTimeout); !fileExists(pidFile); time.Sleep(10 * time.Millisecond) {
					if time.Now().After(deadline) {
						_ = worker.Process.Kill()
						err := <-exited
						t.Fatalf("Git never ran: %v: %s%s", err, ended.String(), log.String())
					}
				}
				if end == "wait" {
					if err := worker.Process.Kill(); err != nil {
						t.Fatal(err)
					}
				}
				select {
				case <-exited: //nolint:errcheck // a killed worker has no other end
				case <-time.After(ioTimeout):
					_ = worker.Process.Kill()
					t.Fatal("the worker waits for Git")
				}
				if end == "cancel" && !strings.HasSuffix(ended.String(), "worker preparation step "+step+" cancelled") {
					t.Fatalf("the preparation ended with %q, want its cancellation", ended.String())
				}
				text, err := os.ReadFile(pidFile)
				if err != nil {
					t.Fatal(err)
				}
				pid, err := strconv.Atoi(strings.TrimSpace(string(text)))
				if err != nil {
					t.Fatal(err)
				}
				for deadline := time.Now().Add(ioTimeout); client.ProcessIsAlive(uint32(pid)); time.Sleep(10 * time.Millisecond) {
					if time.Now().After(deadline) {
						_ = testKillProcess(pid)
						t.Fatal("Git outlived the worker")
					}
				}
			})
		}
	}
}
