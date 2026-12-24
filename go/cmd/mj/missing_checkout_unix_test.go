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
				if kind != "filesystem" {
					git("remote", "set-url", "origin", "git://127.0.0.1:1/origin.git")
				}
				path := filepath.Join(root, "attached")
				git("worktree", "add", "-b", "attached", path)
				mustWrite(t, filepath.Join(path, "tracked"), []byte("edited\n"), 0644)
				if kind == "worktree" {
					return path, suspendAcceptedHook
				}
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
				waitUntil(t, time.Now().Add(localSessionWait), 100*time.Millisecond, func() bool { _, pack = mirror(); return pack != "" }, "tracked edit was never captured")
				git("worktree", "remove", "--force", l.project)
			} else if err := os.RemoveAll(l.project); err != nil {
				t.Fatal(err)
			}
			if kind == "worktree" {
				recoverMissingCheckout(t, l, "cancelled")
			} else if kind == "filesystem" {
				checkFailedSuspend(t, l, true)
				if _, saved := mirror(); saved != pack {
					t.Fatal("refusal discarded the saved Git pack")
				}
				l.succeed("suspend", "--session", l.session, "--history-only")
				l.wait("suspended", "after explicit history-only retry")
				pack = ""
			} else {
				l.succeed("suspend", "--session", l.session)
				l.wait("suspended", "after suspend")
			}
			manifest, stored := mirror()
			if manifest == nil {
				t.Fatal("no sealed mirror")
			}
			if manifest.HistoryOnly != (kind == "filesystem") || stored != pack {
				t.Fatalf("sealed history only=%v pack=%q, want pack=%q", manifest.HistoryOnly, stored, pack)
			}
			checkGuidance := func(text string) {
				t.Helper()
				for _, kindArg := range []string{"patch", "bundle"} {
					cmd := "mj export --session " + l.session + " --kind " + kindArg
					if strings.Contains(text, cmd) != (kind == "worktree") {
						t.Fatalf("unexpected export advice: %s", text)
					}
				}
			}
			checkTranscript := func() {
				t.Helper()
				history := string(l.succeed("transcript", "--session", l.session, "--json"))
				checkGuidance(history)
				if kind == "filesystem" && strings.Contains(history, "no longer exists") {
					t.Fatal("explicit history-only added a missing-directory notice")
				}
				notice := "is saving the conversation without it."
				if kind == "worktree" {
					notice = "is saving the conversation and the Git changes captured at"
				}
				if !strings.Contains(history, "before deletion") || kind != "filesystem" && !strings.Contains(history, notice) {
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
			checkGuidance(string(refused.Stderr))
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

// Hard-won: #2416: recovery launched a harness in the deleted checkout on every daemon start.
func TestRecoverSuspendMissingCheckout(t *testing.T) {
	t.Parallel()
	for _, phase := range []string{"accepted", "published", "uninterrupted"} {
		t.Run(phase, func(t *testing.T) {
			t.Parallel()
			l := newLocalSession(t, func(_, project string) (string, string) { return project, suspendAcceptedHook })
			l.answer("before interruption")
			if err := os.RemoveAll(l.project); err != nil {
				t.Fatal(err)
			}
			recoverMissingCheckout(t, l, phase)
			history := string(l.succeed("transcript", "--session", l.session, "--json"))
			if !strings.Contains(history, "before interruption") || !strings.Contains(history, l.project) {
				t.Fatalf("missing conversation or notice: %s", history)
			}
		})
	}
}

// A checkout restored after Suspend found it missing holds files nothing saved.
func TestSuspendMissingCheckoutReappears(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"repository", "directory"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			l := newLocalSession(t, nil)
			l.answer("before removal")
			l.succeed("daemon", "stop")
			db := openSQLite(t, filepath.Join(l.data, "mj.sqlite3"))
			if _, err := db.Exec("DELETE FROM session_mirrors WHERE session_id=?", l.session); err != nil {
				t.Fatal(err)
			}
			// Teardown removes this managed clone after a completed Suspend.
			checkout := filepath.Join(l.project, ".mj", "clones", l.session)
			moved := filepath.Join(l.root, "moved")
			if err := os.Rename(checkout, moved); err != nil {
				t.Fatal(err)
			}
			// The background sync cannot publish without the checkout or
			// earlier Git, so only Suspend's final sync reaches this hook.
			const hook = "live_sync_build_before_publish"
			*l.hook = hook
			// The daemon refuses while a background sync is still running.
			suspend := func() {
				t.Helper()
				waitUntil(t, time.Now().Add(localSessionWait), 250*time.Millisecond, func() bool {
					return l.mj("suspend", "--session", l.session).Status.Success()
				}, "Suspend was never accepted")
			}
			suspend()
			waitUntil(t, time.Now().Add(localSessionWait), 100*time.Millisecond, func() bool {
				_, err := os.Stat(filepath.Join(l.root, hook+".reached"))
				return err == nil
			}, "final sync never reached publication")
			if kind == "repository" {
				if err := os.Rename(moved, checkout); err != nil {
					t.Fatal(err)
				}
			} else {
				mustMkdirAll(t, checkout)
			}
			edit := filepath.Join(checkout, "restored")
			mustWrite(t, edit, []byte("unsaved\n"), 0o644)
			mustWrite(t, filepath.Join(l.root, hook+".continue"), nil, 0o644)
			var view struct{ State, Error string }
			waitUntil(t, time.Now().Add(localSessionWait), 100*time.Millisecond, func() bool {
				if err := json.Unmarshal(l.succeed("sessions", "--session", l.session, "--json"), &view); err != nil {
					t.Fatal(err)
				}
				// The session returns to running before its error is saved.
				return view.State != "suspending" && (view.State != "running" || view.Error != "")
			}, "Suspend never settled")
			if view.State != "running" || !strings.Contains(view.Error, "is available again") {
				t.Fatalf("session after its directory came back: %+v", view)
			}
			if data, err := os.ReadFile(edit); err != nil || string(data) != "unsaved\n" {
				t.Fatalf("lost restored file: %q, %v", data, err)
			}
			if kind == "repository" {
				add := newCommand("git", "add", "restored")
				add.Dir = checkout
				if output, err := add.CombinedOutput(); err != nil {
					t.Fatalf("git add: %v: %s", err, output)
				}
				suspend()
				l.wait("suspended", "after second suspend")
				patch := filepath.Join(l.root, "edits.patch")
				l.succeed("export", "--session", l.session, "--kind", "patch", "--out", patch)
				if data, err := os.ReadFile(patch); err != nil || !strings.Contains(string(data), "unsaved") {
					t.Fatalf("second suspend did not save the restored file: %q, %v", data, err)
				}
			}
		})
	}
}

const suspendAcceptedHook = "origin_delta_after_preflight"

func recoverMissingCheckout(t *testing.T, l localSession, phase string) {
	t.Helper()
	const published = "live_suspend_published_intent"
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
	l.succeed("suspend", "--session", l.session)
	interrupt(suspendAcceptedHook)
	if phase == "published" {
		*l.hook = published
		l.succeed("workspaces", "list", "--json")
		interrupt(published)
	}
	*l.hook = ""
	if phase == "uninterrupted" {
		l.succeed("workspaces", "list", "--json")
		l.wait("suspended", "after recovery")
		return
	}
	if phase != "published" {
		cmd := newCommand(workerExecutable(t), "worker", "stop", "--root", l.workerRoot)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("stop worker: %v: %s", err, out)
		}
	}
	operation, ok, err := core.WorkerSuspendRead[core.AcceptedSuspend](l.workerRoot, core.WorkerSuspendAccepted)
	if err != nil || !ok {
		t.Fatalf("acceptance missing: %v", err)
	}
	reason := "cannot change to deleted directory"
	if phase == "cancelled" {
		reason = "suspend was cancelled"
	}
	if err := core.WorkerSuspendWrite(l.workerRoot, core.WorkerSuspendRestart, core.SuspendReceipt{Operation: operation.Operation(), Error: &reason}); err != nil {
		t.Fatal(err)
	}
	checkFailedSuspend(t, l, false)
	l.succeed("suspend", "--session", l.session)
	l.wait("suspended", "after retry")
}

func checkFailedSuspend(t *testing.T, l localSession, filesystem bool) {
	t.Helper()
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
	if filesystem {
		l.succeed("suspend", "--session", l.session)
		// One checkpoint-only launch writes pending and accepted revisions.
		before += 2
	}
	for range 2 {
		l.succeed("workspaces", "list", "--json")
		deadline := time.Now().Add(localSessionWait)
		for {
			var view struct {
				State string
				Error string
			}
			data := l.succeed("sessions", "--session", l.session, "--json")
			if err := json.Unmarshal(data, &view); err != nil {
				t.Fatal(err)
			}
			if view.State != "suspending" || time.Now().After(deadline) {
				if view.State != "error" || !strings.Contains(view.Error, l.project) || filesystem && !strings.Contains(view.Error, "--history-only") {
					t.Fatalf("expected error naming missing directory: %s", data)
				}
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		if filesystem {
			launch, err := core.WorkerLaunchConfigRead(filepath.Join(l.workerRoot, core.FencedWorkerSettingsFile))
			if err != nil || launch.RunMode != core.WorkerRunModeCheckpointOnly {
				t.Fatalf("expected checkpoint-only launch, got %v (%v)", launch.RunMode, err)
			}
		}
		if after := revision(); after != before {
			t.Fatalf("launched during rollback: revision %d -> %d", before, after)
		}
		l.succeed("daemon", "stop")
	}
}
