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

// #2675: a conversation imported from a local project with commits could never be resumed on localhost.
func TestAnImportedConversationResumesInAManagedClone(t *testing.T) {
	t.Parallel()
	local := newLocalSession(t, nil)
	project := filepath.Join(local.root, "imported")
	nested := filepath.Join(project, "nested")
	mustMkdirAll(t, nested)
	resumeCheckoutGit(t, project, "init", "-q", "-b", "main")
	mustWrite(t, filepath.Join(nested, "tracked"), []byte("base\n"), 0o644)
	resumeCheckoutGit(t, project, "add", ".")
	resumeCheckoutGit(t, project, "commit", "-qm", "base")
	mustWrite(t, filepath.Join(nested, "tracked"), []byte("edited\n"), 0o644)

	native := filepath.Join(local.root, "kimi-home", "sessions", "stand-in", "imported-session")
	mustMkdirAll(t, filepath.Join(native, "agents", "main"))
	state, err := json.Marshal(map[string]string{"id": "imported-session", "title": "Imported", "workDir": nested})
	if err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(native, "state.json"), state, 0o644)
	mustWrite(t, filepath.Join(native, "agents", "main", "wire.jsonl"),
		[]byte(`{"type":"turn.prompt","origin":{"kind":"user"},"input":[{"type":"text","text":"first prompt"}]}`+"\n"), 0o644)
	local.succeed("import", "kimi", "--session", "imported-session", "--path", nested, "--allow-dirty", "--workspace", "Local")
	saved, err := store.LoadStateFrom(filepath.Join(local.data, "mj.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	var session string
	for id := range saved.Sessions.All() {
		if id != local.session {
			session = id
		}
	}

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
