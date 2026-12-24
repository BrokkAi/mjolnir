//go:build unix

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Hard-won: #2416: Suspend refused a deleted attached directory and lost access to the conversation.
func TestSuspendMissingCheckoutAndResume(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"worktree", "filesystem", "plain"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			var repo string
			git := func(args ...string) {
				t.Helper()
				cmd := newCommand("git", args...)
				cmd.Dir = repo
				if output, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("git %v: %v: %s", args, err, output)
				}
			}
			l := newLocalSession(t, func(root, project string) (string, string) {
				if kind == "plain" {
					return project, ""
				}
				repo = project
				git("init", "-q")
				mustWrite(t, filepath.Join(repo, "tracked"), []byte("clean\n"), 0644)
				git("add", "tracked")
				git("-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-qm", "base")
				origin := filepath.Join(root, "origin.git")
				git("clone", "--bare", ".", origin)
				git("remote", "add", "origin", origin)
				git("fetch", "origin")
				if kind == "worktree" {
					git("remote", "set-url", "origin", "git://127.0.0.1:1/origin.git")
				}
				path := filepath.Join(root, "attached")
				git("worktree", "add", "-b", "attached", path)
				mustWrite(t, filepath.Join(path, "tracked"), []byte("edited\n"), 0644)
				return path, ""
			})
			l.answer("before deletion")
			db := openSQLite(t, filepath.Join(l.data, "mj.sqlite3"))
			mirror := func() (*checkpoint.Manifest, string) {
				t.Helper()
				var build string
				if err := db.QueryRow("SELECT build_dir FROM session_mirrors WHERE session_id=?", l.session).Scan(&build); err != nil {
					return nil, ""
				}
				data, err := os.ReadFile(filepath.Join(core.DataLayoutAt(l.data).SessionMirrorBuildDir(l.session, build), "manifest.json"))
				if os.IsNotExist(err) {
					return nil, ""
				}
				if err != nil {
					t.Fatal(err)
				}
				var m checkpoint.Manifest
				if err := json.Unmarshal(data, &m); err != nil {
					t.Fatal(err)
				}
				for _, file := range m.Files {
					if strings.HasSuffix(file.Path, "/pack") && file.Sha256 != nil {
						return &m, *file.Sha256
					}
				}
				return &m, ""
			}
			var pack string
			if kind != "plain" {
				deadline := time.Now().Add(localSessionWait)
				for pack == "" {
					_, pack = mirror()
					if time.Now().After(deadline) {
						t.Fatal("tracked edit was never captured")
					}
					if pack == "" {
						time.Sleep(200 * time.Millisecond)
					}
				}
				git("worktree", "remove", "--force", l.project)
			} else if err := os.RemoveAll(l.project); err != nil {
				t.Fatal(err)
			}
			l.succeed("suspend", "--session", l.session)
			l.wait("suspended", "after suspend")
			manifest, stored := mirror()
			if manifest == nil {
				t.Fatal("no sealed mirror")
			}
			// A filesystem origin cannot pass the final portability check.
			if kind == "filesystem" {
				pack = ""
			}
			if manifest.HistoryOnly != (kind == "filesystem") || stored != pack {
				t.Fatalf("sealed history only=%v pack=%q, want pack=%q", manifest.HistoryOnly, stored, pack)
			}
			checkTranscript := func() {
				t.Helper()
				history := string(l.succeed("transcript", "--session", l.session, "--json"))
				notice := "is saving the conversation without it."
				if kind == "worktree" {
					notice = "is saving the conversation and the Git changes captured at"
				}
				if !strings.Contains(history, "before deletion") || !strings.Contains(history, notice) {
					t.Fatalf("missing history or notice: %s", history)
				}
			}
			checkTranscript()
			if kind == "filesystem" {
				return
			}
			refused := l.mj("resume", "--session", l.session, "--json")
			if refused.Status.Success() || !strings.Contains(string(refused.Stderr), filepath.Base(l.project)) || !strings.Contains(string(refused.Stderr), "git worktree add") {
				t.Fatalf("resume: %s %s", refused.Stdout, refused.Stderr)
			}
			l.wait("suspended", "after refused resume")
			if kind == "worktree" {
				git("worktree", "add", l.project, "attached")
			} else {
				mustMkdirAll(t, l.project)
			}
			l.succeed("resume", "--session", l.session, "--json")
			l.waitUntilRunning("after retry")
			l.answer("after retry")
			checkTranscript()
			l.succeed("suspend", "--session", l.session)
			l.wait("suspended", "after cleanup")
		})
	}
}

// Hard-won: #2416: a stale harness restart survived recovery and a second crash after publication.
func TestRecoverSuspendMissingCheckout(t *testing.T) {
	const accepted = "origin_delta_after_preflight"
	const published = "live_suspend_published_intent"
	l := newLocalSession(t, func(_, project string) (string, string) { return project, accepted })
	l.answer("before interruption")
	// A crash leaves the accepted operation and the worker under the next daemon's ownership.
	interrupt := func(name string) {
		t.Helper()
		marker := filepath.Join(l.root, name+".reached")
		deadline := time.Now().Add(localSessionWait)
		for {
			if _, err := os.Stat(marker); err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("did not reach %s", name)
			}
			time.Sleep(100 * time.Millisecond)
		}
		pid, ok := l.storage.daemonPID(filepath.Join(l.data, "daemon.json"))
		if !ok {
			t.Fatal("missing daemon metadata")
		}
		p, err := os.FindProcess(int(pid))
		if err != nil {
			t.Fatal(err)
		}
		if err := p.Kill(); err != nil {
			t.Fatal(err)
		}
		if err := p.Release(); err != nil {
			t.Fatal(err)
		}
		for processExists(pid) {
			if time.Now().After(deadline) {
				t.Fatalf("daemon %d survived interruption", pid)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	revision := func() int {
		t.Helper()
		var launch struct {
			Revision int `json:"revision"`
		}
		data, err := os.ReadFile(filepath.Join(l.workerRoot, core.WorkerLaunchStateFile))
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, &launch); err != nil {
			t.Fatal(err)
		}
		return launch.Revision
	}
	before := revision()
	l.succeed("suspend", "--session", l.session)
	interrupt(accepted)
	if err := os.RemoveAll(l.project); err != nil {
		t.Fatal(err)
	}
	operation, ok, err := core.WorkerSuspendRead[core.AcceptedSuspend](l.workerRoot, core.WorkerSuspendAccepted)
	if err != nil || !ok {
		t.Fatalf("acceptance missing: %v", err)
	}
	reason := "cannot change to deleted directory"
	restart := core.SuspendReceipt{Operation: operation.Operation(), Error: &reason}
	for _, name := range []string{core.WorkerSuspendRestart, core.WorkerSuspendReceipt} {
		if err := core.WorkerSuspendWrite(l.workerRoot, name, restart); err != nil {
			t.Fatal(err)
		}
	}
	*l.hook = published
	l.succeed("workspaces", "list", "--json")
	interrupt(published)
	if _, err := os.Stat(filepath.Join(l.workerRoot, core.WorkerSuspendRestart)); !os.IsNotExist(err) {
		t.Fatalf("restart survived publication: %v", err)
	}
	launch, err := core.WorkerLaunchConfigRead(filepath.Join(l.workerRoot, core.CurrentWorkerSettingsName(true)))
	if err != nil {
		t.Fatal(err)
	}
	// A launch advances once for pending and once for accepted.
	if after := revision(); launch.RunMode != core.WorkerRunModeCheckpointOnly || after != before+2 {
		t.Fatalf("launch mode %v revision %d -> %d", launch.RunMode, before, after)
	}
	// Also exercise an old daemon's generation with a simultaneous restart.
	if err := core.WorkerSuspendWrite(l.workerRoot, core.WorkerSuspendRestart, restart); err != nil {
		t.Fatal(err)
	}
	*l.hook = ""
	l.succeed("workspaces", "list", "--json")
	l.wait("suspended", "after second recovery")
}
