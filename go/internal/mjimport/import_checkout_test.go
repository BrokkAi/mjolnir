package mjimport

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// #2689: a bundle names a repository by its main working tree, but the
// conversation's work is in the checkout it ran in.
func TestAConversationIsImportedFromTheCheckoutItRanIn(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		// raw keeps the session in its checkout; otherwise the archive is
		// restored into a clone of the project's origin.
		raw bool
		// clone makes the checkout a second clone, not a linked worktree.
		clone bool
		// noRemote leaves the repository known only by its path.
		noRemote bool
		// localRemote makes origin a repository on this machine's disk.
		localRemote bool
		// mainEdited has the conversation also write in the main checkout.
		mainEdited bool
		// path is where the checkout is said to be on the daemon's host.
		path string
	}{
		{name: "linked worktree", raw: true},
		{name: "linked worktree without a remote", raw: true, noRemote: true},
		{name: "linked worktree at another path", raw: true, noRemote: true, path: "/srv/app"},
		{name: "linked worktree into a workspace"},
		{name: "both checkouts edited, into a workspace", mainEdited: true},
		{name: "both checkouts edited, at another path", mainEdited: true, path: "/srv/app"},
		// #2702: two checkouts of one repository are one project.
		{name: "both checkouts edited", raw: true, mainEdited: true},
		{name: "both checkouts edited without a remote", raw: true, mainEdited: true, noRemote: true},
		{name: "both checkouts edited with a local remote", raw: true, mainEdited: true, localRemote: true},
		{name: "second clone", raw: true, clone: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			// Not a temporary directory: an edited repository there is left out.
			directory := importTestDurableFixtureDirectory(t)
			app, side := filepath.Join(directory, "app"), filepath.Join(directory, "side")
			importTestInitializeRepository(t, app, "app")
			importTestGit(t, app, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
			if test.noRemote {
				importTestGit(t, app, "remote", "remove", "origin")
			}
			if test.localRemote {
				origin := filepath.Join(directory, "origin.git")
				importTestGit(t, directory, "clone", "-q", "--bare", app, origin)
				importTestGit(t, app, "remote", "set-url", "origin", origin)
			}
			if test.clone {
				importTestInitializeRepository(t, side, "app")
				importTestGit(t, side, "switch", "-q", "-c", "feature")
			} else {
				importTestAddWorktree(t, app, side, "feature")
			}
			cwd := filepath.Join(side, "nested")
			importTestMkdir(t, cwd)
			importTestWrite(t, filepath.Join(cwd, "committed"), "committed")
			importTestGit(t, side, "add", ".")
			importTestGit(t, side, "commit", "-qm", "feature")
			importTestWrite(t, filepath.Join(cwd, "untracked"), "untracked")
			app, side = importTestCanonical(t, app), importTestCanonical(t, side)

			edited := []any{map[string]any{"type": "text", "text": "done"}}
			results := []any{}
			if test.mainEdited {
				importTestWrite(t, filepath.Join(app, "other"), "other")
				edited = append(edited, map[string]any{"type": "tool_use", "id": "edit", "name": "Write",
					"input": map[string]any{"file_path": filepath.Join(app, "other")}})
				results = append(results, map[string]any{"type": "tool_result", "tool_use_id": "edit", "content": "ok"})
			}
			home := filepath.Join(directory, "claude")
			source := filepath.Join(home, "projects", "app", importFixtureSession+".jsonl")
			importTestMkdir(t, filepath.Dir(source))
			lines := []string{}
			for _, record := range []jsonvalue.Object{
				{{Key: "type", Value: "user"}, {Key: "cwd", Value: cwd}, {Key: "message", Value: map[string]any{"content": "work"}}},
				{{Key: "type", Value: "assistant"}, {Key: "message", Value: map[string]any{"content": edited, "stop_reason": "end_turn"}}},
				{{Key: "type", Value: "user"}, {Key: "message", Value: map[string]any{"content": results}}},
			} {
				lines = append(lines, importTestJSON(t, record))
			}
			importTestWrite(t, source, strings.Join(lines, "\n")+"\n")
			transcript, err := ReadNativeTranscript(core.HarnessKindClaude, source)
			if err != nil {
				t.Fatal(err)
			}

			// Import as the callers do: resolve the bundle, then archive.
			config := core.DefaultConfig()
			config.Targets = importTestTargets(test.raw)
			if !test.raw {
				// A bundle session's default target says nothing about where
				// the conversation ran, even when it names a Windows host.
				config.Targets["podman"] = core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows}}
			}
			if test.clone {
				config.Bundles = map[string]core.ProjectBundle{"app": {
					PrimaryRepo:  "app",
					Repositories: []core.ProjectRepository{{ID: "app", Local: &app, Destination: "app"}},
				}}
			}
			targets, err := SessionEditTargetsFor(&transcript, home)
			if err != nil {
				t.Fatal(err)
			}
			resolution, err := ResolveBundle(&config, &targets, nil)
			if err != nil {
				t.Fatal(err)
			}
			if synthesized, ok := resolution.(BundleResolutionSynthesized); ok {
				config.ReplaceBundle(synthesized.ID, synthesized.Bundle)
			}
			// The warnings name the checkout the import leaves out, and only
			// the imported checkout's changes.
			bundle := config.Bundles["app"]
			issues, err := ImportSafetyIssuesFor(&targets, &bundle)
			if err != nil {
				t.Fatal(err)
			}
			wantLeftOut := [][2]string{}
			if test.mainEdited {
				wantLeftOut = append(wantLeftOut, [2]string{app, side})
			}
			importTestEqual(t, issues.LeftOutCheckouts, wantLeftOut)
			importTestEqual(t, issues.DirtyGitRoots, [][2]string{{side, "1 untracked path"}})
			request := NativeImportRequest{
				Harness: core.HarnessKindClaude, HarnessHome: home, NativeSessionID: importFixtureSession,
				SourcePath: source, Transcript: &transcript, BundleID: "app",
				ArchiveDirectory: filepath.Join(directory, "archives"),
			}
			wantDirectory, wantLocal := side, app
			if test.path != "" {
				request.DaemonProjectRoot = &test.path
				wantDirectory, wantLocal = test.path, test.path
			}
			state := core.NewStateState()
			imported, err := ImportNativeSession(&config, &state, request, nil)
			if err != nil {
				t.Fatal(err)
			}

			verified, err := checkpoint.VerifyArchiveStreaming(imported.ArchivePath)
			if err != nil {
				t.Fatal(err)
			}
			metadata := verified.Manifest.Repositories[0].Metadata
			if metadata.Branch == nil || *metadata.Branch != "feature" {
				t.Fatalf("archived branch %v, want feature", metadata.Branch)
			}
			record, _ := state.Sessions.Get(imported.SessionID)
			if local := record.Project.Bundle.Primary().Local; local == nil || *local != wantLocal {
				t.Fatalf("the project names %v, want %s", local, wantLocal)
			}
			if test.raw {
				if record.ProjectDirectory == nil || *record.ProjectDirectory != wantDirectory {
					t.Fatalf("the session runs in %v, want %s", record.ProjectDirectory, wantDirectory)
				}
				importTestEqual(t, record.TargetTemplateID, "localhost")
				if record.TargetRuntime == nil || record.TargetRuntime.Kind != (core.TargetTemplateLocalBare{}).KindName() {
					t.Fatalf("the raw session records target access %+v, want the local bare target's", record.TargetRuntime)
				}
				return
			}
			if record.TargetRuntime != nil {
				t.Fatalf("the bundle session records target access %+v, want none", record.TargetRuntime)
			}

			workspace := filepath.Join(directory, "workspace")
			importTestMkdir(t, workspace)
			importTestGit(t, workspace, "clone", "-q", "--branch", "main", app, "app")
			if err := checkpoint.RestoreRepositories(imported.ArchivePath, workspace, checkpoint.SystemGit{}); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"committed", "untracked"} {
				if data, err := os.ReadFile(filepath.Join(workspace, "app", "nested", name)); err != nil || string(data) != name {
					t.Fatalf("restored %s holds %q, %v", name, data, err)
				}
			}
			if _, err := os.Stat(filepath.Join(workspace, "app", "other")); !os.IsNotExist(err) {
				t.Fatalf("the left-out checkout's change was restored: %v", err)
			}
		})
	}
}
