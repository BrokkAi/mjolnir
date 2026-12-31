//go:build unix

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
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
				refused := l.mj("suspend", "--session", l.session, "--history-only")
				if refused.Status.Success() || !strings.Contains(string(refused.Stderr), "no recorded network origin") {
					t.Fatalf("history-only suspend: %s %s", refused.Stdout, refused.Stderr)
				}
				if _, saved := mirror(); saved != pack {
					t.Fatal("refusal discarded the saved Git pack")
				}
				if history := string(l.succeed("transcript", "--session", l.session, "--json")); !strings.Contains(history, "before deletion") {
					t.Fatalf("refusal lost the conversation: %s", history)
				}
				git("worktree", "add", l.project, "attached")
				mustWrite(t, filepath.Join(l.project, "tracked"), []byte("edited\n"), 0644)
				retryAndWait(t, l, "suspended", "suspend", "ordinary retry")
			} else {
				l.succeed("suspend", "--session", l.session)
				l.wait("suspended", "after suspend")
			}
			manifest, stored := mirror()
			if manifest == nil {
				t.Fatal("no sealed mirror")
			}
			if manifest.HistoryOnly || stored != pack {
				t.Fatalf("sealed history only=%v pack=%q, want pack=%q", manifest.HistoryOnly, stored, pack)
			}
			checkGuidance := func(text string) {
				t.Helper()
				for _, kindArg := range []string{"patch", "bundle"} {
					cmd := "mj --instance=local-session export --session " + l.session + " --kind " + kindArg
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
					t.Fatal("refused history-only added a missing-directory notice")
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
			if !strings.Contains(history, "before interruption") || !strings.Contains(history, "no longer exists, so Mjolnir is saving the conversation") || strings.Contains(history, l.project) {
				t.Fatalf("missing conversation or notice, or the notice names the path: %s", history)
			}
		})
	}
}

// Quoted directory listings can make a replacement look absent. That must
// never give Suspend permission to remove a managed checkout.
func TestSuspendMissingCheckoutReplacement(t *testing.T) {
	t.Setenv("QUOTING_STYLE", "shell-always")
	for _, kind := range []string{"file", "dangling link"} {
		t.Run(kind, func(t *testing.T) {
			l := newLocalSession(t, nil)
			l.answer("before replacement")
			checkout := filepath.Join(l.project, ".mj", "clones", l.session)
			if err := os.Rename(checkout, filepath.Join(l.root, "moved")); err != nil {
				t.Fatal(err)
			}
			if kind == "file" {
				mustWrite(t, checkout, []byte("keep"), 0600)
			} else if err := os.Symlink("dangling", checkout); err != nil {
				t.Fatal(err)
			}
			before, err := os.Lstat(checkout)
			if err != nil {
				t.Fatal(err)
			}
			l.succeed("suspend", "--session", l.session)
			for range 3 {
				var view struct{ State, Error string }
				waitUntil(t, time.Now().Add(localSessionWait), 250*time.Millisecond, func() bool {
					if err := json.Unmarshal(l.succeed("sessions", "--session", l.session, "--json"), &view); err != nil {
						t.Fatal(err)
					}
					return view.State != "suspending"
				}, "Suspend never settled")
				if after, err := os.Lstat(checkout); err != nil || !os.SameFile(before, after) {
					t.Fatalf("lost replacement: %v", err)
				}
				if view.State != "error" || !strings.Contains(view.Error, "--history-only") {
					t.Fatalf("expected a retryable failure, got %+v", view)
				}
				l.succeed("daemon", "stop")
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
		for client.ProcessIsAlive(pid) {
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
	retryAndWait(t, l, "suspended", "suspend", "after retry")
}

// The previous error can remain visible while Suspend or Resume starts.
// Fail immediately if a different error replaces it.
func retryAndWait(t *testing.T, l localSession, want, command, what string, options ...string) {
	t.Helper()
	var before struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(l.succeed("sessions", "--session", l.session, "--json"), &before); err != nil {
		t.Fatal(err)
	}
	l.succeed(append([]string{command, "--session", l.session}, options...)...)
	waitUntil(t, time.Now().Add(localSessionWait), 100*time.Millisecond, func() bool {
		var view struct {
			State  string  `json:"state"`
			IsIdle bool    `json:"is_idle"`
			Error  *string `json:"error"`
		}
		if err := json.Unmarshal(l.succeed("sessions", "--session", l.session, "--json"), &view); err != nil {
			t.Fatal(err)
		}
		if view.State == want && (want != "running" || view.IsIdle && view.Error == nil) {
			return true
		}
		if view.Error != nil && *view.Error != before.Error {
			t.Fatalf("%s: the session failed in state %s: %s", what, view.State, *view.Error)
		}
		return false
	}, "%s: session did not become %s", what, want)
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
		waitUntil(t, time.Now().Add(localSessionWait), 100*time.Millisecond, func() bool {
			var view struct {
				State     string
				Error     string
				Operation *json.RawMessage
			}
			data := l.succeed("sessions", "--session", l.session, "--json")
			if err := json.Unmarshal(data, &view); err != nil {
				t.Fatal(err)
			}
			// Rollback can expose Error before the operation publishes retry advice.
			if view.State == "suspending" || view.Operation != nil {
				return false
			}
			if view.State != "error" || strings.Contains(view.Error, l.project) || !strings.Contains(view.Error, "trace --session "+l.session) || filesystem && (!strings.Contains(view.Error, "--history-only cannot rebuild") || strings.Count(view.Error, "retry the action") != 1) {
				t.Fatalf("expected path-free error pointing to the trace: %s", data)
			}
			return true
		}, "Suspend did not finish publishing the failure")
		if traced := string(l.succeed("trace", "--session", l.session)); !strings.Contains(traced, l.project) {
			t.Fatalf("the session's trace does not name %s:\n%s", l.project, traced)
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

// Hard-won: #2412: Suspend from Error refused a managed clone of a project without a remote.
func TestSuspendErrorWithNoRemote(t *testing.T) {
	t.Parallel()
	l := newLocalSession(t, nil)
	l.succeed("daemon", "stop")
	if err := l.storage.stopLocalWorkers(); err != nil {
		t.Fatal(err)
	}
	// Write after the worker exits so only the final checkpoint can capture the changes.
	clone := filepath.Join(l.project, ".mj", "clones", l.session)
	file := filepath.Join(clone, "tracked")
	mustWrite(t, file, []byte("committed\n"), 0o644)
	resumeCheckoutGit(t, clone, "add", "tracked")
	resumeCheckoutGit(t, clone, "commit", "-qm", "unpushed")
	mustWrite(t, file, []byte("edited\n"), 0o644)

	db := openSQLite(t, filepath.Join(l.data, "mj.sqlite3"))
	if _, err := db.Exec("UPDATE sessions SET state='error' WHERE session_id=?", l.session); err != nil {
		t.Fatal(err)
	}
	l.succeed("suspend", "--session", l.session)
	l.wait("suspended", "after suspend from Error")
	var generation int64
	if err := db.QueryRow("SELECT generation FROM session_mirrors JOIN session_mirror_seals USING(session_id, generation) WHERE session_id=?", l.session).Scan(&generation); err != nil {
		t.Fatalf("expected a sealed checkpoint: %v", err)
	}

	l.succeed("resume", "--session", l.session)
	l.waitUntilRunning("after resume")
	if data, err := newCommand("git", "-C", clone, "show", "HEAD:tracked").Output(); err != nil || string(data) != "committed\n" {
		t.Fatalf("resumed commit: %q, %v", data, err)
	}
	if data, err := os.ReadFile(file); err != nil || string(data) != "edited\n" {
		t.Fatalf("resumed worktree: %q, %v", data, err)
	}
}

// deletedAttached is a session whose attached directory was deleted while it
// was suspended or, "retained", failed with its worker stopped and its
// environment still on disk.
type deletedAttached struct {
	l      localSession
	load   func() core.SessionRecord
	before core.SessionRecord
}

func newDeletedAttached(t *testing.T, mode string) deletedAttached {
	t.Helper()
	return newDeletedAttachedFrom(t, mode, func(_, project string) (string, string) { return project, "" })
}

// newDeletedAttachedFrom is newDeletedAttached for a directory that setup
// prepares.
func newDeletedAttachedFrom(t *testing.T, mode string, setup func(root, project string) (string, string)) deletedAttached {
	t.Helper()
	l := newLocalSession(t, setup)
	l.answer("before deletion")
	database := filepath.Join(l.data, "mj.sqlite3")
	load := func() core.SessionRecord {
		t.Helper()
		state, err := store.LoadStateFrom(database)
		if err != nil {
			t.Fatal(err)
		}
		record, ok := state.Sessions.Get(l.session)
		if !ok || record.ProjectDirectory == nil || record.Project == nil {
			t.Fatal("missing attached session or project")
		}
		return record
	}
	before := load()
	if mode == "suspended" {
		l.succeed("suspend", "--session", l.session)
		l.wait("suspended", "before deletion")
	} else {
		// Simulate worker failure with the environment still on disk.
		l.succeed("daemon", "stop")
		if err := l.storage.stopLocalWorkers(); err != nil {
			t.Fatal(err)
		}
		db := openSQLite(t, database)
		if _, err := db.Exec("UPDATE sessions SET state='error' WHERE session_id=?", l.session); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.RemoveAll(l.project); err != nil {
		t.Fatal(err)
	}
	return deletedAttached{l, load, before}
}

// requireReplacementGuidance checks that Resume without a directory refuses
// and names the flag that supplies one.
func (d deletedAttached) requireReplacementGuidance(t *testing.T) {
	t.Helper()
	refused := d.l.mj("resume", "--session", d.l.session, "--json")
	if refused.Status.Success() || !strings.Contains(string(refused.Stderr), "resume --session "+d.l.session+" --project-directory") {
		t.Fatalf("missing replacement guidance: %s %s", refused.Stdout, refused.Stderr)
	}
}

func newReplacementDirectory(t *testing.T, l localSession) string {
	t.Helper()
	replacement := filepath.Join(l.root, "new directory")
	mustMkdirAll(t, replacement)
	return replacement
}

// requireFirstPrompt sends the first prompt after the move. The stand-in
// echoes all text blocks, including hidden context, so the reply shows what
// the harness was told before the prompt. A retained session also gets its
// transcript, because it starts a fresh conversation.
func (d deletedAttached) requireFirstPrompt(t *testing.T, mode, replacement string) {
	t.Helper()
	var reply struct {
		FinalMessage string `json:"final_message"`
	}
	const first = "first prompt after deletion"
	if err := json.Unmarshal(d.l.succeed("prompt", "--session", d.l.session, "--timeout", "180", "--json", first), &reply); err != nil {
		t.Fatal(err)
	}
	context, _, found := strings.Cut(reply.FinalMessage, first)
	if !found || !strings.Contains(context, *d.before.ProjectDirectory) || !strings.Contains(context, replacement) {
		t.Fatalf("expected both paths before the first prompt, got %q", reply.FinalMessage)
	}
	if !strings.Contains(context, "was deleted") || !strings.Contains(context, "Uncommitted edits from the old directory were not restored") {
		t.Fatalf("missing directory-change notice before the first prompt: %q", reply.FinalMessage)
	}
	if mode == "retained" && !strings.Contains(context, "before deletion") {
		t.Fatalf("expected the compacted transcript before the first prompt, got %q", reply.FinalMessage)
	}
	// A second turn runs without the one-shot prefix, in the new directory.
	d.l.answer("write-file resumed")
	if _, err := os.Stat(filepath.Join(replacement, "resumed")); err != nil {
		t.Fatal(err)
	}
}

// waitForResumeFailure waits for a Resume that was accepted to fail and
// returns the session's error.
func waitForResumeFailure(t *testing.T, l localSession) string {
	t.Helper()
	var failure string
	waitUntil(t, time.Now().Add(localSessionWait), 100*time.Millisecond, func() bool {
		var view struct {
			State string  `json:"state"`
			Error *string `json:"error"`
		}
		if err := json.Unmarshal(l.succeed("sessions", "--session", l.session, "--json"), &view); err != nil {
			t.Fatal(err)
		}
		if view.State == "error" && view.Error != nil {
			failure = *view.Error
			return true
		}
		return false
	}, "the resume did not fail")
	return failure
}

// Hard-won: #2429: deleting an attached directory stranded the session.
func TestResumeDeletedAttachedDirectory(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"suspended", "retained"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			d := newDeletedAttached(t, mode)
			l, before := d.l, d.before
			d.requireReplacementGuidance(t)
			replacement := newReplacementDirectory(t, l)
			retryAndWait(t, l, "running", "resume", "after resume", "--project-directory", replacement, "--json")
			after := d.load()
			if *after.ProjectDirectory != replacement || after.BundleID != before.BundleID {
				t.Fatalf("resumed in %q with bundle %q, want %q and %q", *after.ProjectDirectory, after.BundleID, replacement, before.BundleID)
			}
			// ProjectDirectory preserves the caller's path spelling; Project canonicalizes the local root.
			canonical, err := core.Canonicalize(replacement)
			if err != nil {
				t.Fatal(err)
			}
			source, err := after.Project.SourceKey()
			if err != nil || source != (core.RepositoryIdentityLocal{Root: canonical}).Key() || !after.Project.PrimaryIsPlainDirectory() {
				t.Fatalf("wrong project after resume: %+v (%v)", after.Project, err)
			}
			d.requireFirstPrompt(t, mode, replacement)
		})
	}
}

// A retained session's recovery runs in two steps: it stages the recovery
// files in the worker root, then publishes the replacement directory. A
// failure before the second step leaves the old directory recorded, so
// Resume still asks for a replacement. A failure after it leaves the
// replacement recorded, so a plain Resume finishes the move.
func TestResumeDeletedAttachedDirectoryRetriesAfterFailure(t *testing.T) {
	t.Parallel()
	t.Run("before recovery files are staged", func(t *testing.T) {
		t.Parallel()
		d := newDeletedAttached(t, "retained")
		l := d.l
		replacement := newReplacementDirectory(t, l)
		blocker := filepath.Join(l.workerRoot, "resume-parent-current-seed.json")
		mustMkdirAll(t, blocker)
		mustWrite(t, filepath.Join(blocker, "keep"), []byte("x"), 0o644)
		l.succeed("resume", "--session", l.session, "--project-directory", replacement, "--json")
		t.Logf("failure: %s", waitForResumeFailure(t, l))
		if got := d.load(); *got.ProjectDirectory != *d.before.ProjectDirectory {
			t.Fatalf("the failed resume moved the session to %q", *got.ProjectDirectory)
		}
		d.requireReplacementGuidance(t)
		if err := os.RemoveAll(blocker); err != nil {
			t.Fatal(err)
		}
		retryAndWait(t, l, "running", "resume", "after retry", "--project-directory", replacement, "--json")
		d.requireFirstPrompt(t, "retained", replacement)
	})
	for _, mode := range []string{"retained", "suspended"} {
		t.Run("after the replacement is published/"+mode, func(t *testing.T) {
			t.Parallel()
			d := newDeletedAttached(t, mode)
			l := d.l
			replacement := newReplacementDirectory(t, l)
			// The harness fails to start, after the recovery files are staged.
			cache, err := core.ManagedHarnessCacheRoot(map[string]string{
				"LocalAppData": filepath.Join(l.root, "local-app-data"), "XDG_CACHE_HOME": filepath.Join(l.root, "cache"),
			})
			if err != nil {
				t.Fatal(err)
			}
			harness := filepath.Join(core.ManagedHarnessInstallDir(cache, core.HarnessKindKimi), "bin", standInHarnessProgram)
			if err := os.Remove(harness); err != nil {
				t.Fatal(err)
			}
			mustWrite(t, harness, []byte("#!/bin/sh\nexit 1\n"), 0o755)
			l.succeed("resume", "--session", l.session, "--project-directory", replacement, "--json")
			t.Logf("failure: %s", waitForResumeFailure(t, l))
			if got := d.load(); *got.ProjectDirectory != replacement {
				t.Fatalf("the replacement was not kept: %q", *got.ProjectDirectory)
			}
			if err := os.Remove(harness); err != nil {
				t.Fatal(err)
			}
			installStandInHarness(t, filepath.Dir(harness))
			retryAndWait(t, l, "running", "resume", "after retry")
			if mode == "retained" {
				d.requireFirstPrompt(t, mode, replacement)
				return
			}
			// A stopped session's plain retry can lose the one-shot notice
			// after boot failure. The history and working directory must survive.
			if history := string(l.succeed("transcript", "--session", l.session, "--json")); !strings.Contains(history, "before deletion") {
				t.Fatalf("the retry lost the conversation: %s", history)
			}
			l.answer("write-file resumed")
			if _, err := os.Stat(filepath.Join(replacement, "resumed")); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A stopped session can use an unsealed mirror's native conversation
// even when the mirror has no usable Git capture (#2429).
func TestResumeDeletedAttachedDirectoryFromAMirrorWithoutUsableGit(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"history-only", "missing git", "damaged git"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			// A Git worktree attached from a local origin, so the mirror holds Git.
			d := newDeletedAttachedFrom(t, "suspended", func(root, project string) (string, string) {
				resumeCheckoutGit(t, project, "init", "-q")
				mustWrite(t, filepath.Join(project, "tracked"), []byte("clean\n"), 0o644)
				resumeCheckoutGit(t, project, "add", "tracked")
				resumeCheckoutGit(t, project, "commit", "-qm", "base")
				origin := filepath.Join(root, "origin.git")
				resumeCheckoutGit(t, project, "clone", "--bare", ".", origin)
				resumeCheckoutGit(t, project, "remote", "add", "origin", origin)
				resumeCheckoutGit(t, project, "fetch", "origin")
				attached := filepath.Join(root, "attached")
				resumeCheckoutGit(t, project, "worktree", "add", "-b", "attached", attached)
				return attached, ""
			})
			l := d.l
			l.succeed("daemon", "stop")
			db := openSQLite(t, filepath.Join(l.data, "mj.sqlite3"))
			var build string
			if err := db.QueryRow("SELECT build_dir FROM session_mirrors WHERE session_id=?", l.session).Scan(&build); err != nil {
				t.Fatal(err)
			}
			directory := core.DataLayoutAt(l.data).SessionMirrorBuildDir(l.session, build)
			sessionRoot := core.DataLayoutAt(l.data).SessionMirrorBuildDir(l.session, "")
			manifestPath := filepath.Join(directory, "manifest.json")
			data, err := os.ReadFile(manifestPath)
			if err != nil {
				t.Fatal(err)
			}
			var manifest checkpoint.Manifest
			if err := json.Unmarshal(data, &manifest); err != nil {
				t.Fatal(err)
			}
			var git []checkpoint.ManifestFile
			for _, file := range manifest.Files {
				if strings.HasPrefix(file.Path, "git/") {
					git = append(git, file)
				}
			}
			if manifest.HistoryOnly || len(git) == 0 {
				t.Fatalf("the suspended mirror has history only = %v and %d Git files; want a complete one", manifest.HistoryOnly, len(git))
			}
			switch kind {
			case "history-only":
				manifest.Files = slices.DeleteFunc(manifest.Files, func(file checkpoint.ManifestFile) bool { return strings.HasPrefix(file.Path, "git/") })
				manifest.HistoryOnly, manifest.Git, manifest.RepositoriesCovered = true, core.GitCaptureBorrowed{}, []string{}
				data, err = core.SerdeJSON(&manifest)
				if err != nil {
					t.Fatal(err)
				}
				mustWrite(t, manifestPath, data, 0o644)
				if _, err := db.Exec("UPDATE session_mirrors SET manifest_sha256=? WHERE session_id=?", store.MirrorManifestSHA256(data), l.session); err != nil {
					t.Fatal(err)
				}
			case "missing git":
				for _, file := range git {
					if err := os.Remove(filepath.Join(sessionRoot, file.Storage)); err != nil {
						t.Fatal(err)
					}
				}
			case "damaged git":
				mustWrite(t, filepath.Join(sessionRoot, git[0].Storage), []byte("not the recorded bytes"), 0o644)
			}
			if _, err := db.Exec("DELETE FROM session_mirror_seals WHERE session_id=?", l.session); err != nil {
				t.Fatal(err)
			}

			replacement := newReplacementDirectory(t, l)
			retryAndWait(t, l, "running", "resume", "after resume", "--project-directory", replacement, "--json")
			if got := d.load(); *got.ProjectDirectory != replacement || got.BundleID != d.before.BundleID {
				t.Fatalf("resumed in %q with bundle %q, want %q and %q", *got.ProjectDirectory, got.BundleID, replacement, d.before.BundleID)
			}
			if history := string(l.succeed("transcript", "--session", l.session, "--json")); !strings.Contains(history, "before deletion") {
				t.Fatalf("the resume lost the conversation: %s", history)
			}
			d.requireFirstPrompt(t, "suspended", replacement)
		})
	}
}
