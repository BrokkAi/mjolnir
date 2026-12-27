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

// Hard-won: #2614: Git kept the deleted worktree registered, so Resume could not check its branch out again.
func TestResumeRebuildsAManagedWorktreeDeletedByHand(t *testing.T) {
	t.Parallel()
	git := func(directory string, args ...string) string {
		t.Helper()
		command := newCommand("git", append([]string{"-c", "user.name=Test", "-c", "user.email=test@example.invalid"}, args...)...)
		command.Dir = directory
		output, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
		return strings.TrimSpace(string(output))
	}
	l := newLocalSession(t, func(root, project string) (string, string) {
		// Sessions record their checkouts with symlinks resolved, and macOS's
		// temporary directory is below one.
		project, err := core.Canonicalize(project)
		if err != nil {
			t.Fatal(err)
		}
		git(project, "init", "-q")
		git(project, "commit", "-q", "--allow-empty", "-m", "base")
		origin := filepath.Join(root, "origin.git")
		git(project, "clone", "-q", "--bare", ".", origin)
		git(project, "remote", "add", "origin", origin)
		git(project, "fetch", "-q", "origin")
		return project, ""
	})
	stopWorker := func() {
		t.Helper()
		if output, err := newCommand(workerExecutable(t), "worker", "stop", "--root", l.workerRoot).CombinedOutput(); err != nil {
			t.Fatalf("stop worker: %v: %s", err, output)
		}
	}
	var view struct {
		State, Error string
		IsIdle       bool `json:"is_idle"`
	}
	waitForState := func(want string) {
		t.Helper()
		defer func() {
			if t.Failed() {
				t.Logf("last state %s: %s", view.State, view.Error)
			}
		}()
		waitUntil(t, time.Now().Add(localSessionWait), 250*time.Millisecond, func() bool {
			view.Error = ""
			if err := json.Unmarshal(l.succeed("sessions", "--session", l.session, "--json"), &view); err != nil {
				t.Fatal(err)
			}
			return view.State == want && (want != "running" || view.IsIdle)
		}, "the session is not %s", want)
	}

	// New sessions get a managed clone. Put a linked worktree in its place, as
	// sessions of older versions have.
	l.succeed("daemon", "stop")
	stopWorker()
	checkout := filepath.Join(l.project, ".mj", "worktrees", l.session)
	branch := "mj/" + l.session
	if err := os.RemoveAll(filepath.Join(l.project, ".mj", "clones", l.session)); err != nil {
		t.Fatal(err)
	}
	git(l.project, "worktree", "add", "-q", "-b", branch, checkout)
	// Live sync copies Git changes only for a repository with a network origin.
	git(l.project, "remote", "set-url", "origin", "git://127.0.0.1:1/origin.git")
	db := openSQLite(t, filepath.Join(l.data, "mj.sqlite3"))
	bytes := make([]int, len(checkout))
	for i := range checkout {
		bytes[i] = int(checkout[i])
	}
	directory, err := json.Marshal(bytes)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE sessions SET project_directory=CAST(?1 AS BLOB),
		managed_worktree=json_set(json_remove(managed_worktree,'$.kind'),'$.worktree_root',?1,'$.branch',?2)
		WHERE session_id=?3`, checkout, branch, l.session); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE environments SET placement_json=json_set(json_remove(placement_json,'$.managed_worktree.kind'),
		'$.managed_worktree.worktree_root',?1,'$.managed_worktree.branch',?2,'$.project_directory',json(?3))
		WHERE owner_session_id=?4`, checkout, branch, string(directory), l.session); err != nil {
		t.Fatal(err)
	}
	l.waitUntilRunning("on the linked worktree")

	mustWrite(t, filepath.Join(checkout, "edited"), []byte("base\n"), 0o644)
	git(checkout, "add", "edited")
	git(checkout, "commit", "-qm", "unpushed")
	head := git(checkout, "rev-parse", "HEAD")
	mustWrite(t, filepath.Join(checkout, "edited"), []byte("uncommitted\n"), 0o644)
	l.answer("after the edit")
	waitUntil(t, time.Now().Add(localSessionWait), 100*time.Millisecond, func() bool {
		var build string
		if err := db.QueryRow("SELECT build_dir FROM session_mirrors WHERE session_id=?", l.session).Scan(&build); err != nil {
			return false
		}
		directory := core.DataLayoutAt(l.data).SessionMirrorBuildDir(l.session, build)
		data, err := os.ReadFile(filepath.Join(directory, "manifest.json"))
		if err != nil {
			return false
		}
		var manifest checkpoint.Manifest
		if err := json.Unmarshal(data, &manifest); err != nil {
			t.Fatal(err)
		}
		for _, file := range manifest.Files {
			if strings.HasSuffix(file.Path, "metadata.json") {
				metadata, err := os.ReadFile(filepath.Join(filepath.Dir(directory), file.Storage))
				if err == nil && strings.Contains(string(metadata), head) && strings.Contains(string(metadata), `"has_uncommitted_state":true`) {
					return true
				}
			}
		}
		return false
	}, "the edit was never captured")

	// The user's own worktree is also missing, for example on a drive that is
	// not mounted. Its registration must survive.
	other := filepath.Join(l.root, "other")
	git(l.project, "worktree", "add", "-q", "-b", "other", other)
	if err := os.Rename(other, other+"-moved"); err != nil {
		t.Fatal(err)
	}
	l.succeed("daemon", "stop")
	stopWorker()
	git(l.project, "worktree", "lock", checkout)
	if err := os.RemoveAll(checkout); err != nil {
		t.Fatal(err)
	}
	waitForState("error")

	// A refusal says how to go on, and the next Resume works.
	l.succeed("resume", "--session", l.session, "--json")
	// The command is worded for the daemon's instance, so only its arguments
	// are matched.
	guidance := "In the repository the worktree was created from, run `git worktree unlock .mj/worktrees/" + l.session + "`. Run `"
	trace := "trace --session " + l.session + "` on the computer that runs Mjolnir to see which repository that is. Follow this guidance, then retry the action. Reference "
	waitUntil(t, time.Now().Add(localSessionWait), 100*time.Millisecond, func() bool {
		var told bool
		err := db.QueryRow("SELECT EXISTS(SELECT 1 FROM session_notices WHERE session_id=?1 AND instr(text,?2)>0 AND instr(text,?3)>instr(text,?2))", l.session, guidance, trace).Scan(&told)
		return err == nil && told
	}, "no notice says %s ... %s", guidance, trace)
	waitForState("error")
	// What every viewer reads of the refusal names no path; the session's
	// trace, which reads the daemon log, has it.
	if traced := string(l.succeed("trace", "--session", l.session)); !strings.Contains(traced, l.project) {
		t.Errorf("the session's trace does not name %s:\n%s", l.project, traced)
	}
	rows, err := db.Query("SELECT text FROM session_notices WHERE session_id=?1 AND instr(text,'worktree unlock')>0 UNION ALL SELECT last_error FROM sessions WHERE session_id=?1 AND instr(last_error,'worktree unlock')>0", l.session)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var text string
		if err := rows.Scan(&text); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(text, l.project) {
			t.Errorf("viewers read %s: %s", l.project, text)
		}
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	git(l.project, "worktree", "unlock", ".mj/worktrees/"+l.session)

	l.succeed("resume", "--session", l.session, "--json")
	waitForState("running")
	l.answer("after the rebuild")

	if got := git(checkout, "rev-parse", "HEAD"); got != head {
		t.Fatalf("restored HEAD = %s, want %s", got, head)
	}
	if got := git(checkout, "symbolic-ref", "--short", "HEAD"); got != branch {
		t.Fatalf("restored branch = %s, want %s", got, branch)
	}
	if edited, err := os.ReadFile(filepath.Join(checkout, "edited")); err != nil || string(edited) != "uncommitted\n" {
		t.Fatalf("restored edit = %q, %v", edited, err)
	}
	registered := git(l.project, "worktree", "list", "--porcelain")
	if strings.Count(registered, "worktree ") != 3 || strings.Count(registered, "prunable") != 1 ||
		!strings.Contains(registered, "branch refs/heads/other") {
		t.Fatalf("worktree registrations after the rebuild:\n%s", registered)
	}
	l.succeed("suspend", "--session", l.session)
	l.wait("suspended", "after cleanup")
}
