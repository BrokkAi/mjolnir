package mjimport

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Hard-won: #2603: a conversation whose project's branch had no commit could not be imported.
func TestAConversationIsImportedFromABranchWithNoCommit(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		// raw keeps the session in its checkout; otherwise the archive is
		// restored into a clone of the project's origin.
		raw    bool
		branch string
		// prepare makes the checkout at app; its origin has commits unless
		// the test makes the repository itself.
		prepare func(t *testing.T, app string)
	}{
		{name: "init", raw: true, branch: "main", prepare: func(t *testing.T, app string) {
			importTestMkdir(t, app)
			importTestGit(t, app, "init", "-q", "-b", "main")
		}},
		{name: "orphan", raw: true, branch: "pages", prepare: func(t *testing.T, app string) {
			importTestInitializeRepository(t, app, "app")
			importTestGit(t, app, "switch", "-q", "--orphan", "pages")
		}},
		{name: "orphan into a workspace", branch: "pages", prepare: func(t *testing.T, app string) {
			importTestInitializeRepository(t, app, "app")
			importTestGit(t, app, "switch", "-q", "--orphan", "pages")
		}},
		// The clone the archive is restored into has this branch from origin.
		{name: "deleted branch into a workspace", branch: "main", prepare: func(t *testing.T, app string) {
			importTestInitializeRepository(t, app, "app")
			importTestGit(t, app, "update-ref", "-d", "refs/heads/main")
		}},
		{name: "review refs into a workspace", branch: "pages", prepare: func(t *testing.T, app string) {
			importTestInitializeRepository(t, app, "app")
			importTestWrite(t, filepath.Join(app, "reviewed"), "reviewed")
			importTestGit(t, app, "add", ".")
			importTestGit(t, app, "commit", "-qm", "reviewed")
			importTestGit(t, app, "update-ref", "refs/mj/reviewed/test", "HEAD")
			importTestGit(t, app, "switch", "-q", "--orphan", "pages")
		}},
	} {
		for _, edited := range []bool{false, true} {
			name := test.name
			if edited {
				name += " with edits"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				directory := t.TempDir()
				app := filepath.Join(directory, "app")
				test.prepare(t, app)
				if !test.raw {
					// As a clone records it. A branch with no commit has no upstream.
					importTestGit(t, app, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
				}
				// The bytes on disk must survive a restore that converts files.
				importTestGit(t, app, "config", "core.autocrlf", "false")
				if edited {
					for _, name := range []string{"clean", "edited", "gone"} {
						importTestWrite(t, filepath.Join(app, name), "staged\n")
						importTestGit(t, app, "add", name)
					}
					importTestWrite(t, filepath.Join(app, "edited"), "on disk\r\n")
					if err := os.Remove(filepath.Join(app, "gone")); err != nil {
						t.Fatal(err)
					}
					importTestWrite(t, filepath.Join(app, "untracked"), "untracked\n")
				}
				config := core.DefaultConfig()
				config.Bundles = map[string]core.ProjectBundle{"app": {
					PrimaryRepo:  "app",
					Repositories: []core.ProjectRepository{{ID: "app", Local: &app, Destination: "app"}},
				}}
				config.Targets = importTestTargets(test.raw)
				source := filepath.Join(directory, "muse", ".data/muse/sessions/2026/09/08", MuseID, "session.jsonl")
				importTestMkdir(t, filepath.Dir(source))
				WriteMuseSession(source, MuseID, app)
				transcript, err := ReadNativeTranscript(core.HarnessKindMuse, source)
				if err != nil {
					t.Fatal(err)
				}
				state := core.NewStateState()
				objects := importTestGitOutput(t, app, "cat-file", "--batch-all-objects", "--batch-check")
				imported, err := ImportNativeSession(&config, &state, NativeImportRequest{
					Harness: core.HarnessKindMuse, HarnessHome: filepath.Join(directory, "muse"),
					NativeSessionID: MuseID, SourcePath: source, Transcript: &transcript, BundleID: "app",
					ArchiveDirectory: filepath.Join(directory, "archives"),
				}, nil)
				if err != nil {
					t.Fatal(err)
				}
				if after := importTestGitOutput(t, app, "cat-file", "--batch-all-objects", "--batch-check"); after != objects {
					t.Fatalf("the import wrote objects to the project:\n%s\nwant\n%s", after, objects)
				}
				verified, err := checkpoint.VerifyArchiveStreaming(imported.ArchivePath)
				if err != nil {
					t.Fatal(err)
				}
				metadata := verified.Manifest.Repositories[0].Metadata
				if metadata.HeadCommit != "" || metadata.Branch == nil || *metadata.Branch != test.branch {
					t.Fatalf("recorded commit %q on branch %v, want none on %s", metadata.HeadCommit, metadata.Branch, test.branch)
				}
				record, _ := state.Sessions.Get(imported.SessionID)
				if raw := record.ProjectDirectory != nil; raw != test.raw {
					t.Fatalf("imported as a raw session: %t, want %t", raw, test.raw)
				}
				if test.raw {
					return
				}

				workspace := filepath.Join(directory, "workspace")
				restored := filepath.Join(workspace, "app")
				importTestMkdir(t, workspace)
				importTestGit(t, directory, "init", "-q", "--bare", "-b", "main", "origin.git")
				importTestGit(t, app, "push", "-q", filepath.Join(directory, "origin.git"), "refs/remotes/origin/main:refs/heads/main")
				importTestGit(t, workspace, "-c", "core.autocrlf=true", "clone", "-q", "-c", "core.autocrlf=true", filepath.Join(directory, "origin.git"), "app")
				if err := checkpoint.RestoreRepositories(imported.ArchivePath, workspace, checkpoint.SystemGit{}); err != nil {
					t.Fatal(err)
				}
				look := func(checkout string) string {
					text := importTestGitOutput(t, checkout, "status", "--porcelain=v2", "--branch") + importTestGitOutput(t, checkout, "ls-files", "--stage")
					for _, name := range []string{"README.md", "clean", "edited", "gone", "untracked"} {
						contents, err := os.ReadFile(filepath.Join(checkout, name))
						text += name + ": " + string(contents)
						if err != nil {
							text += "missing"
						}
						text += "\n"
					}
					return text
				}
				if after, before := look(restored), look(app); after != before {
					t.Fatalf("restored\n%s\nwant\n%s", after, before)
				}
			})
		}
	}
}

func importTestGitOutput(t *testing.T, path string, arguments ...string) string {
	t.Helper()
	command := exec.Command("git", arguments...)
	command.Dir = path
	output, err := command.Output()
	if err != nil {
		t.Fatalf("git %v: %v", arguments, err)
	}
	lines := strings.Split(string(output), "\n")
	return strings.Join(slices.DeleteFunc(lines, func(line string) bool {
		return strings.HasPrefix(line, "# branch.upstream") || strings.HasPrefix(line, "# branch.ab")
	}), "\n")
}
