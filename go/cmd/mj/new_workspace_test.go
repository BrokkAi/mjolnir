// `mj new` without --workspace chooses the workspace the current folder is
// bound to (mj-cli/src/api_commands.rs infer_new_session_inputs, which asks
// go.rs's inferred_workspace). The Rust tests do not run this path: it needs
// a running daemon on the client's filesystem, and the refusals of
// mj-cli/tests/daemon_startup.rs stop before one starts. These tests run the
// real `mj` against a real daemon in an isolated instance.

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// A folder go.json binds to a workspace names it for `mj new`, which then
// asks only for what is still open; without the binding it asks which of the
// workspaces to use. A binding file the client cannot read is the command's
// error, not a silent choice of another workspace.
func TestNewChoosesTheWorkspaceTheCurrentFolderIsBoundTo(t *testing.T) {
	t.Parallel()
	storage := upgradeStorage(t)
	data := filepath.Join(storage.path(), "data")
	config := filepath.Join(storage.path(), "config")
	project := filepath.Join(storage.path(), "project")
	for _, path := range []string{data, project} {
		if err := os.MkdirAll(path, 0o777); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.CreateWorkspaceAt(filepath.Join(data, "mj.sqlite3"), "alpha"); err != nil {
		t.Fatal(err)
	}
	beta, err := store.CreateWorkspaceAt(filepath.Join(data, "mj.sqlite3"), "beta")
	if err != nil {
		t.Fatal(err)
	}
	// The command compares the canonical folder with the bound one.
	folder, err := filepath.EvalSymlinks(project)
	if err != nil {
		t.Fatal(err)
	}
	// Without --profile the command refuses and names what it lacks, so no
	// session is started. The target is a local one every host offers:
	// a Windows host has no localhost target (core.LocalSessionsAvailable), and the
	// folder names a workspace only for a target on this machine.
	refusalOn := func(target string) string {
		t.Helper()
		command := upgradeCommand(t, storage, "new", "--target", target, "--project-directory", project)
		agentIsolationUnder(t, storage.path()).apply(command)
		output := runCaptured(t, command)
		if output.Status.Success() {
			t.Fatalf("mj new without a profile succeeded: %s", output.Stdout)
		}
		return string(output.Stderr)
	}
	refusal := func() string {
		t.Helper()
		return refusalOn("docker")
	}

	// A target this instance does not have is its own refusal, naming the
	// ones it has, not a request for more arguments; `localhost` is one on a
	// Windows host, which runs no sessions itself yet.
	for _, target := range []string{"nowhere", "localhost"} {
		if target == "localhost" && core.LocalSessionsAvailable {
			continue
		}
		unknown := refusalOn(target)
		if !strings.Contains(unknown, `there is no target named "`+target+`"`) ||
			!strings.Contains(unknown, "--target with one of: ") || !strings.Contains(unknown, "docker") ||
			strings.Contains(unknown, "needs more than it was given") {
			t.Fatalf("the refusal of target %s does not name the targets there are: %s", target, unknown)
		}
	}

	unbound := refusal()
	if !strings.Contains(unbound, "--workspace NAME (one of: ") || !strings.Contains(unbound, "alpha") || !strings.Contains(unbound, "beta") {
		t.Fatalf("the refusal does not ask which workspace: %s", unbound)
	}

	if err := core.GoPreferencesBindWorkspace(filepath.Join(config, "go.json"), folder, beta.ID); err != nil {
		t.Fatal(err)
	}
	bound := refusal()
	if strings.Contains(bound, "--workspace") {
		canonical, canonicalErr := core.Canonicalize(project)
		preferences, _ := os.ReadFile(filepath.Join(config, "go.json"))
		t.Fatalf("the folder is bound to a workspace, yet the refusal asks for one: %s\nbound %q; the command's canonical folder %q (%v); go.json: %s",
			bound, folder, canonical, canonicalErr, preferences)
	}
	if !strings.Contains(bound, "--profile ID") {
		t.Fatalf("the refusal does not name the missing profile: %s", bound)
	}

	if err := os.WriteFile(filepath.Join(config, "go.json"), []byte("{"), 0o666); err != nil {
		t.Fatal(err)
	}
	unreadable := refusal()
	if strings.Contains(unreadable, "--workspace NAME") || !strings.Contains(unreadable, "read fast-start preferences") {
		t.Fatalf("an unreadable binding file is not the command's error: %s", unreadable)
	}
}
