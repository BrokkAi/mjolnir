//go:build !windows

package controller

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// withOlderCompleteArchive replaces the fixture's archive with an older one
// that holds the session's native conversation and every repository.
func (r *replacementResume) withOlderCompleteArchive(t *testing.T) {
	t.Helper()
	archive := writeCheckpointArchive(t.TempDir(), r.id, 0, []checkpoint.RepositorySnapshot{NetworkCheckpointRepository(r.id)}, []core.NativeArtifact{{
		RelativePath: "sessions/native-session.jsonl", Data: core.NativeArtifactDataBytes([]byte("older conversation\n")), Mode: 0o600,
	}})
	archive.CreatedAt = "2000-01-01T00:00:00Z"
	record := r.ctl.State.Sessions.GetMut(r.id)
	record.Checkpoint = &archive
	requireNoError(t, store.SaveState(&r.ctl.State))
}

// publishReplacementMirror publishes an unsealed mirror newer than the archive
// with the session's native conversation and no usable Git capture.
func (r *replacementResume) publishReplacementMirror(t *testing.T, gitPayload string) {
	t.Helper()
	root := core.CurrentDataLayout().SessionMirrorBuildDir(r.id, "")
	files := MirrorGitParts(r.id, nil)
	manifest := checkpoint.Manifest{Trigger: "test", Git: core.GitCaptureCaptured{}}
	switch gitPayload {
	case "history-only":
		manifest.HistoryOnly, manifest.Git = true, core.GitCaptureBorrowed{}
	case "missing", "damaged":
		files = MirrorGitParts(r.id, []string{"project"})
		manifest.RepositoriesCovered = []string{"project"}
	default:
		t.Fatalf("unknown mirror kind %q", gitPayload)
	}
	manifest.Files = append(files, mirrorConversationFile(t, r.id))
	publishTestGeneration(t, r.id, 1, gitPayload, mustMarshalManifest(t, &manifest))
	for _, file := range manifest.Files {
		switch {
		case gitPayload == "missing" && strings.HasPrefix(file.Path, "git/"):
			requireNoError(t, os.Remove(filepath.Join(root, file.Storage)))
		case gitPayload == "damaged" && file.Path == "git/project/metadata.json":
			requireNoError(t, os.WriteFile(filepath.Join(root, file.Storage), []byte("not the recorded bytes"), 0o666))
		}
	}
}

// The user's replacement supplies the workspace. Resume should use the
// newest native history even when the mirror has no usable Git payload.
func TestResumeInAReplacementDirectoryUsesTheNewestNativeHistory(t *testing.T) {
	if !preflightIsolatedRestoreSource(t) {
		return
	}
	installIsolatedWriter(t)
	for i, kind := range []string{"history-only", "missing", "damaged"} {
		t.Run(kind, func(t *testing.T) {
			r := newReplacementResume(t, fmt.Sprintf("%032x", i+16), true, false, false)
			r.withOlderCompleteArchive(t)
			r.publishReplacementMirror(t, kind)

			// Full restore still needs the older archive for its workspace.
			session := r.ctl.State.Sessions.GetShared(r.id)
			full, err := selectRestoreSource(session, &r.ctl.Config, restoreScopeFullRestore, nil)
			requireNoError(t, err)
			requireLegacyArchiveSource(t, full)
			if len(full.MissingRepositories) != 0 {
				t.Fatalf("the archive is missing %v; the fixture needs a complete one", full.MissingRepositories)
			}

			// The receipt of the repository preflight must name the newer
			// mirror, and Resume must accept it.
			preflight, err := r.ctl.PreflightResumeRepositorySources(t.Context(), r.id, nil, "local-bare", core.ProcessExecutor{})
			requireNoError(t, err)
			ready, ok := preflight.(core.ResumeRepositorySourcePreflightReady)
			if !ok || !strings.HasPrefix(ready.Value.CheckpointSha256, "mirror:") {
				t.Fatalf("preflight = %#v; want Ready with a mirror receipt", preflight)
			}
			// The fixture fails the first non-Git command after acceptance.
			var accepted bool
			err = r.resume(t, "local-bare", r.replacement, &ready.Value, func() { accepted = true })
			if !accepted || err == nil || !strings.Contains(alternateErrorText(err), "stop before the worker starts") {
				t.Fatalf("accepted = %v, error = %v, want acceptance followed by the injected launch failure", accepted, err)
			}
			if got := r.replacementFiles(t); got != r.userFiles {
				t.Errorf("the replacement directory changed to %s, was %s", got, r.userFiles)
			}
		})
	}
}

const editsURL = "https://example.com/repo.git"

func savedEditsFixture(t *testing.T, dir string, gitlink bool) checkpoint.RepositorySnapshot {
	t.Helper()
	f := newExportFixture(t, false)
	if gitlink {
		repairGit(t, f.work, "update-index", "--add", "--cacheinfo", "160000,"+f.base+",sub")
		requireNoError(t, os.Mkdir(filepath.Join(f.work, "sub"), 0755))
	}
	exportWriteFile(t, filepath.Join(f.work, "new file"), []byte("addition\n"))
	repairGit(t, f.work, "add", "new file")
	var repo checkpoint.RepositorySnapshot
	if gitlink {
		snapshot, err := checkpoint.CaptureLiveWorkspaceSnapshot(checkpoint.SystemGit{}, f.work, filepath.Join(f.temp, "live"), nil, nil)
		requireNoError(t, err)
		repo.Metadata.OriginDelta = &snapshot.Metadata
		repo.OriginDeltaPack = snapshot.Pack
	} else {
		repo = exportOriginDeltaRepository(t, &f, f.base)
	}
	repo.Metadata.OriginDelta.OriginURL = ctlStr(editsURL)
	repo.Metadata.Origin = editsURL
	repairGit(t, dir, "clone", f.originURL, ".")
	repairGit(t, dir, "remote", "set-url", "origin", editsURL)
	exportWriteFile(t, filepath.Join(dir, "mine"), []byte("my work\n"))
	repairGit(t, dir, "add", "mine")
	return repo
}

func publishSavedEdits(t *testing.T, id string, repo checkpoint.RepositorySnapshot) {
	t.Helper()
	files := MirrorGitParts(id, nil)
	files = append(files, mirrorConversationFile(t, id))
	root := core.CurrentDataLayout().SessionMirrorBuildDir(id, "")
	metadata, err := core.SerdeJSON(repo.Metadata.OriginDelta)
	requireNoError(t, err)
	for name, data := range map[string][]byte{"metadata.json": metadata, "checkout.json": []byte(`{"checkout_subdirectory":null}`), "pack": tbReadFile(t, *repo.OriginDeltaPack)} {
		exportWriteFile(t, filepath.Join(root, name), data)
		files = append(files, wholeFileManifestEntry("git/project/"+name, name, data))
	}
	manifest := checkpoint.Manifest{Files: files, RepositoriesCovered: []string{"project"}, PrimaryRepository: ctlStr("project"), Trigger: "test", Git: core.GitCaptureCaptured{}}
	publishTestGeneration(t, id, 1, "saved", mustMarshalManifest(t, &manifest))
}

func requireSavedEdits(t *testing.T, dir string) {
	t.Helper()
	for file, want := range map[string]string{"both.txt": "ONE\ntwo\nTHREE\n", "new file": "addition\n", "blob.bin": string([]byte{0, 9, 8, 7, 254, 253})} {
		if got := string(tbReadFile(t, filepath.Join(dir, file))); got != want {
			t.Errorf("%s: got %q want %q", file, got, want)
		}
	}
	if staged := repairGit(t, dir, "diff", "--cached", "--name-only"); staged != "mine" {
		t.Fatalf("staged: %q", staged)
	}
	if !strings.Contains(repairGit(t, dir, "status", "--short"), " A \"new file\"") {
		t.Fatal("new file missing intent-to-add")
	}
}

func TestReplacementRestoreEdits(t *testing.T) {
	if !preflightIsolatedRestoreSource(t) {
		return
	}
	installIsolatedWriter(t)
	for i, kind := range []string{"archive", "mirror", "locked", "dirty", "collision", "different", "plain", "legacy", "no origin", "escape", "gitlink", "staged", "transport"} {
		t.Run(kind, func(t *testing.T) {
			r := newReplacementResume(t, fmt.Sprintf("%032x", i+120), true, false, false)
			r.restoreEdits = true
			dir := r.replacement
			if kind != "plain" {
				requireNoError(t, os.RemoveAll(filepath.Join(dir, "src")))
				repo := savedEditsFixture(t, dir, kind == "gitlink")
				if kind == "no origin" {
					repo.Metadata.OriginDelta.OriginURL = nil
				}
				if kind == "archive" || kind == "staged" || kind == "transport" {
					archive := writeCheckpointArchive(t.TempDir(), r.id, 0, []checkpoint.RepositorySnapshot{repo}, []core.NativeArtifact{{RelativePath: "sessions/native-session.jsonl", Data: core.NativeArtifactDataBytes([]byte("conversation\n")), Mode: 0600}})
					r.ctl.State.Sessions.GetMut(r.id).Checkpoint = &archive
					requireNoError(t, store.SaveState(&r.ctl.State))
				} else if kind == "legacy" {
					r.withOlderCompleteArchive(t)
				} else {
					publishSavedEdits(t, r.id, repo)
				}
			}
			lock := filepath.Join(dir, ".git", "index.lock")
			switch kind {
			case "dirty":
				// A staged edit undone in the worktree still makes the path
				// dirty even though a forward apply would pass.
				exportWriteFile(t, filepath.Join(dir, "both.txt"), []byte("my work"))
				repairGit(t, dir, "add", "both.txt")
				repairGit(t, dir, "restore", "--source=HEAD", "both.txt")
			case "collision":
				exportWriteFile(t, filepath.Join(dir, "new file"), []byte("my work"))
			case "different":
				repairGit(t, dir, "remote", "set-url", "origin", "https://example.com/other.git")
			case "escape":
				dir = filepath.Join(dir, "nested")
				requireNoError(t, os.Mkdir(dir, 0755))
			case "locked":
				exportWriteFile(t, lock, nil)
			case "transport":
				r.gitFault = func(command *core.CommandSpec) error {
					if slices.Contains(command.Args, "apply") && slices.Contains(command.Args, "--check") {
						return errors.New("connection reset by peer")
					}
					return nil
				}
			}
			before := r.replacementFiles(t)
			binding := r.recordedBinding(t)
			for attempt := 0; attempt < 2; attempt++ {
				accepted := false
				err := r.resume(t, "local-bare", dir, nil, func() { accepted = true })
				if err == nil {
					t.Fatal("expected fixture failure")
				}
				msg := alternateErrorText(err)
				if kind == "locked" && attempt == 0 {
					if accepted || !strings.Contains(msg, "git add -N") {
						t.Fatalf("expected add failure: %s", msg)
					}
					if string(tbReadFile(t, filepath.Join(dir, "new file"))) != "addition\n" || repairGit(t, dir, "diff", "--cached", "--name-only") != "mine" {
						t.Fatal("wrong state after add failure")
					}
					requireNoError(t, os.Remove(lock))
					continue
				}
				if kind == "transport" {
					// A failed dry run is not a refusal: the cause is unknown.
					if _, refused := core.RefusalOf(err); refused || accepted || !strings.Contains(msg, "connection reset") || before != r.replacementFiles(t) || binding != r.recordedBinding(t) {
						t.Fatalf("expected an unrefused failure before mutation, accepted = %v: %s", accepted, msg)
					}
					return
				}
				if (kind != "archive" && kind != "mirror" && kind != "locked" && kind != "staged") || (kind == "staged" && attempt == 1) {
					reason := map[string]string{"dirty": "conflict", "collision": "conflict", "different": "different origin", "plain": "needs a Git checkout", "legacy": "predates", "no origin": "No origin", "escape": "outside", "gitlink": "submodule", "staged": "conflict"}[kind]
					if accepted || !strings.Contains(msg, reason) || !strings.Contains(msg, "without --restore-uncommitted-edits") || before != r.replacementFiles(t) || binding != r.recordedBinding(t) {
						t.Fatalf("expected refusal before mutation: %s", msg)
					}
					return
				}
				if !accepted || !strings.Contains(msg, "stop before the worker starts") {
					t.Fatalf("expected injected failure after apply: %s", msg)
				}
				if kind == "archive" && attempt == 1 {
					if got := repairGit(t, dir, "status", "--short"); got != "A  mine" {
						t.Fatalf("clean retry changed files: %q", got)
					}
					continue
				}
				requireSavedEdits(t, dir)
				if kind == "archive" || kind == "staged" {
					// Now the saved changes are present and clean. Retry must
					// recognize that the reverse patch would apply.
					repairGit(t, dir, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "restored", "--only", "both.txt", "blob.bin", "latin.txt", "eol.txt", "new file")
				}
				if kind == "staged" {
					// Someone staged a deletion of a touched file that is still on
					// disk. The reverse patch would pass; the retry must still refuse.
					repairGit(t, dir, "rm", "--cached", "--quiet", "new file")
					before, binding = r.replacementFiles(t), r.recordedBinding(t)
				}
			}
		})
	}
}

// Saved edits can need an object only a private origin has. The fetch runs in
// the scratch repository on this machine, so it must carry the session's token
// itself, and only for GitHub HTTPS.
func TestSavedEditPrerequisitesFetchCarriesTheSessionToken(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	origin, originURL := incompleteSourceOrigin(t)
	store.TestGit(origin, []string{"config", "uploadpack.allowAnySHA1InWant", "true"})
	tip := store.TestGit(origin, []string{"rev-parse", "refs/heads/feature"})
	for _, tc := range []struct {
		name, recorded string
		lookups        int
	}{
		{"github https", "https://github.com/acme/widgets.git", 1},
		{"local origin", originURL, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scratch := filepath.Join(t.TempDir(), "scratch.git")
			store.TestGit(filepath.Dir(scratch), []string{"init", "--bare", scratch})
			store.TestGit(scratch, []string{"remote", "add", "origin", tc.recorded})
			executor := &tokenRecordingExecutor{origin: tc.recorded, redirect: originURL}
			token, lookups := "session-token", 0
			source := core.GithubTokenSource(func() (*string, error) { lookups++; return &token, nil })
			requireNoError(t, fetchSavedEditPrerequisites(executor, source)(scratch, []string{tip}))
			if lookups != tc.lookups || slices.Contains(executor.tokens, token) != (tc.lookups == 1) || executor.leaked {
				t.Errorf("token lookups = %d, carried %v, leaked %v; want %d lookups", lookups, executor.tokens, executor.leaked, tc.lookups)
			}
			if got := runGitForTest(t, scratch, "cat-file", "-e", tip); got.status != 0 {
				t.Errorf("scratch repository lacks %s: %s", tip, got.output)
			}
		})
	}
}
