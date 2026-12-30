// Which directory a session on this computer resumes in, end to end: the real
// daemon and worker with a stand-in harness.

package main

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// resumeCheckoutGit runs Git in directory with an identity of its own.
func resumeCheckoutGit(t *testing.T, directory string, args ...string) {
	t.Helper()
	command := newCommand("git", append([]string{"-c", "user.name=Mjolnir Test", "-c", "user.email=test@example.invalid"}, args...)...)
	command.Dir = directory
	runChecked(t, command)
}

// resumeAndWrite resumes the session, waits until it runs, and has its agent
// write name in its working directory.
func resumeAndWrite(t *testing.T, local localSession, session, name string) core.SessionRecord {
	t.Helper()
	local.succeed("resume", "--session", session)
	deadline := time.Now().Add(localSessionWait)
	for {
		state, err := store.LoadStateFrom(filepath.Join(local.data, "mj.sqlite3"))
		if err != nil {
			t.Fatal(err)
		}
		record, ok := state.Sessions.Get(session)
		if !ok {
			t.Fatal("the resumed session is missing from the store")
		}
		if record.State == core.SessionStateRunning {
			local.succeed("prompt", "--session", session, "--timeout", "180", "write-file "+name)
			return record
		}
		if record.LastError != nil {
			t.Fatalf("the resume failed: %s", *record.LastError)
		}
		if time.Now().After(deadline) {
			t.Fatalf("the session is still %s", record.State)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// importKimiConversation records a Kimi conversation in directory, imports it
// and returns the new session.
func importKimiConversation(t *testing.T, local localSession, id, directory string, args ...string) string {
	t.Helper()
	native := filepath.Join(local.root, "kimi-home", "sessions", "stand-in", id)
	mustMkdirAll(t, filepath.Join(native, "agents", "main"))
	state, err := json.Marshal(map[string]string{"id": id, "title": "Imported", "workDir": directory})
	if err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(native, "state.json"), state, 0o644)
	mustWrite(t, filepath.Join(native, "agents", "main", "wire.jsonl"),
		[]byte(`{"type":"turn.prompt","origin":{"kind":"user"},"input":[{"type":"text","text":"first prompt"}]}`+"\n"), 0o644)
	local.succeed(append([]string{"import", "kimi", "--session", id, "--allow-dirty", "--workspace", "Local"}, args...)...)
	saved, err := store.LoadStateFrom(filepath.Join(local.data, "mj.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	for session, record := range saved.Sessions.All() {
		if record.NativeSessionID != nil && *record.NativeSessionID == id {
			// Resume decides from these whether the session's host runs
			// Windows; without them it is refused on a Windows host.
			if record.TargetRuntime == nil {
				t.Fatalf("the import of %s recorded no target access settings", id)
			}
			return session
		}
	}
	t.Fatalf("the import of %s left no session", id)
	return ""
}

// #2675: a conversation imported from a local project with commits could never be resumed on localhost.
func TestAnImportedConversationResumesInAManagedClone(t *testing.T) {
	t.Parallel()
	local := newLocalSession(t, nil)
	// The session records its clone with symlinks resolved, and macOS's
	// temporary directory is below one.
	root, err := core.Canonicalize(local.root)
	if err != nil {
		t.Fatal(err)
	}
	project := filepath.Join(root, "imported")
	nested := filepath.Join(project, "nested")
	mustMkdirAll(t, nested)
	resumeCheckoutGit(t, project, "init", "-q", "-b", "main")
	mustWrite(t, filepath.Join(nested, "tracked"), []byte("base\n"), 0o644)
	// Git for Windows would check the clone's file out with CRLF.
	mustWrite(t, filepath.Join(project, ".gitattributes"), []byte("* -text\n"), 0o644)
	resumeCheckoutGit(t, project, "add", ".")
	resumeCheckoutGit(t, project, "commit", "-qm", "base")
	mustWrite(t, filepath.Join(nested, "tracked"), []byte("edited\n"), 0o644)

	session := importKimiConversation(t, local, "imported-session", nested, "--path", nested)
	record := resumeAndWrite(t, local, session, "written")
	clone := filepath.Join(project, ".mj", "clones", session)
	if record.ManagedWorktree == nil || !core.HostPathEqual(record.ManagedWorktree.WorktreeRoot, clone) {
		t.Fatalf("the session has checkout %+v, want a managed clone at %s", record.ManagedWorktree, clone)
	}
	if _, err := os.Stat(filepath.Join(clone, "nested", "written")); err != nil {
		t.Fatalf("the agent did not work in the clone: %v", err)
	}
	if _, err := os.Stat(filepath.Join(nested, "written")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the agent worked in the selected checkout: %v", err)
	}
	// The user's edit stays where it was, and the clone starts clean.
	for path, want := range map[string]string{filepath.Join(nested, "tracked"): "edited\n", filepath.Join(clone, "nested", "tracked"): "base\n"} {
		if data, err := os.ReadFile(path); err != nil || string(data) != want {
			t.Fatalf("%s holds %q, %v; want %q", path, data, err, want)
		}
	}
}

// #2689: a conversation recorded in a linked worktree could not be imported.
func TestAConversationImportedFromALinkedWorktreeResumesThere(t *testing.T) {
	t.Parallel()
	local := newLocalSession(t, nil)
	project, linked := filepath.Join(local.root, "imported"), filepath.Join(local.root, "linked")
	nested := filepath.Join(linked, "nested")
	mustMkdirAll(t, project)
	resumeCheckoutGit(t, project, "init", "-q", "-b", "main")
	resumeCheckoutGit(t, project, "commit", "-q", "--allow-empty", "-m", "base")
	resumeCheckoutGit(t, project, "worktree", "add", "-q", "-b", "feature", linked)
	mustMkdirAll(t, nested)
	mustWrite(t, filepath.Join(nested, "tracked"), []byte("base\n"), 0o644)
	resumeCheckoutGit(t, linked, "add", ".")
	resumeCheckoutGit(t, linked, "commit", "-qm", "feature")
	mustWrite(t, filepath.Join(nested, "tracked"), []byte("edited\n"), 0o644)

	for _, test := range []struct {
		id, cwd, directory string
		args               []string
	}{
		{id: "in-the-worktree", cwd: linked, directory: linked, args: []string{"--path", linked}},
		{id: "in-a-subdirectory", cwd: nested, directory: linked},
		{id: "relocated", cwd: nested, directory: nested, args: []string{"--path", nested}},
	} {
		session := importKimiConversation(t, local, test.id, test.cwd, test.args...)
		record := resumeAndWrite(t, local, session, test.id)
		// A linked worktree is a checkout of its own, so the session runs in it.
		if record.ManagedWorktree != nil {
			t.Fatalf("%s: the session moved to %s", test.id, record.ManagedWorktree.WorktreeRoot)
		}
		if _, err := os.Stat(filepath.Join(test.directory, test.id)); err != nil {
			t.Fatalf("%s: the agent did not work in %s: %v", test.id, test.directory, err)
		}
	}
	if data, err := os.ReadFile(filepath.Join(nested, "tracked")); err != nil || string(data) != "edited\n" {
		t.Fatalf("the user's edit is now %q, %v", data, err)
	}
	if entries, err := os.ReadDir(project); err != nil || len(entries) != 1 {
		t.Fatalf("the main checkout holds %v, %v; want only .git", entries, err)
	}
}

// #2675: a session in a directory without a commit could not be resumed after its first commit.
func TestASessionResumesInItsProjectDirectoryAfterTheFirstCommit(t *testing.T) {
	t.Parallel()
	local := newLocalSession(t, func(_, project string) (string, string) { return project, "" })
	local.succeed("prompt", "--session", local.session, "--timeout", "180", "write-file before")
	resumeCheckoutGit(t, local.project, "init", "-q", "-b", "main")
	resumeCheckoutGit(t, local.project, "commit", "-q", "--allow-empty", "-m", "first")
	local.succeed("suspend", "--session", local.session)
	local.wait("suspended", "after suspend")

	record := resumeAndWrite(t, local, local.session, "after")
	if record.ManagedWorktree != nil {
		t.Fatalf("the session moved to %s", record.ManagedWorktree.WorktreeRoot)
	}
	for _, name := range []string{"before", "after"} {
		if _, err := os.Stat(filepath.Join(local.project, name)); err != nil {
			t.Fatalf("the project directory lost the session's work: %v", err)
		}
	}
}

// #2480: Suspend refused an attached worktree whose origin was a local directory.
func TestSuspendAndResumeAttachedWorktreeWithLocalOrigin(t *testing.T) {
	t.Parallel()
	local := newLocalSession(t, func(root, project string) (string, string) {
		origin := filepath.Join(root, "origin.git")
		linked := filepath.Join(root, "attached")
		resumeCheckoutGit(t, project, "init", "-q", "-b", "main")
		mustWrite(t, filepath.Join(project, "tracked"), []byte("base\n"), 0o644)
		resumeCheckoutGit(t, project, "add", "tracked")
		resumeCheckoutGit(t, project, "commit", "-qm", "base")
		resumeCheckoutGit(t, project, "clone", "--bare", ".", origin)
		resumeCheckoutGit(t, project, "remote", "add", "-f", "origin", origin)
		resumeCheckoutGit(t, project, "worktree", "add", "-b", "attached", linked)
		mustWrite(t, filepath.Join(linked, "tracked"), []byte("edited\n"), 0o644)
		return linked, ""
	})
	local.answer("before suspend")
	local.succeed("suspend", "--session", local.session)
	local.wait("suspended", "after suspend")
	resumeAndWrite(t, local, local.session, "written")
	if _, err := os.Stat(filepath.Join(local.project, "written")); err != nil {
		t.Fatalf("the agent did not work in the attached worktree: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(local.project, "tracked")); err != nil || string(data) != "edited\n" {
		t.Fatalf("the tracked edit was lost: %q, %v", data, err)
	}
}
