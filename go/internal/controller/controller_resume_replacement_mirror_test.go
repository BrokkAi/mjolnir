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
			missing, ok := preflight.(core.ResumeRepositorySourcePreflightMissingDirectory)
			if !ok || !strings.HasPrefix(missing.Receipt.CheckpointSha256, "mirror:") {
				t.Fatalf("preflight = %#v; want a request for another directory with a mirror receipt", preflight)
			}
			// The fixture fails the first non-Git command after acceptance.
			var accepted bool
			err = r.resume(t, "local-bare", r.replacement, &missing.Receipt, func() { accepted = true })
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
	return savedEditsFixtureFrom(t, dir, gitlink, false, nil)
}

// longFileBase is a file long enough that edits at its two ends are separate hunks.
var longFileBase = "first\n" + strings.Repeat("middle\n", 28) + "last\n"

// savedEditsFixtureFrom clones the origin into dir. origins gives the origin
// the saved checkout recorded and the one dir's clone has, from the origin's
// path; nil means a network URL for both. executable also makes the tracked
// long.txt executable in the saved checkout.
func savedEditsFixtureFrom(t *testing.T, dir string, gitlink, executable bool, origins func(local string) (recorded, actual string)) checkpoint.RepositorySnapshot {
	t.Helper()
	f := newExportFixture(t, false)
	exportWriteFile(t, filepath.Join(f.source, "long.txt"), []byte(longFileBase))
	repairGit(t, f.source, "add", "long.txt")
	repairGit(t, f.source, "commit", "-m", "long file")
	repairGit(t, f.source, "push", "origin", "main")
	repairGit(t, f.work, "fetch", "origin")
	repairGit(t, f.work, "merge", "--ff-only", "origin/main")
	f.base = repairGit(t, f.work, "rev-parse", "HEAD")
	// Trailing whitespace is part of the saved edit.
	exportWriteFile(t, filepath.Join(f.work, "long.txt"), []byte(strings.Replace(longFileBase, "first\n", "first   \n", 1)))
	if executable {
		requireNoError(t, os.Chmod(filepath.Join(f.work, "long.txt"), 0755))
	}
	recorded, actual := editsURL, editsURL
	if origins != nil {
		recorded, actual = origins(f.originURL)
	}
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
	repo.Metadata.OriginDelta.OriginURL = ctlStr(recorded)
	repo.Metadata.Origin = recorded
	repairGit(t, dir, "clone", f.originURL, ".")
	repairGit(t, dir, "remote", "set-url", "origin", actual)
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
	for file, want := range map[string]string{"long.txt": strings.Replace(longFileBase, "first\n", "first   \n", 1), "both.txt": "ONE\ntwo\nTHREE\n", "new file": "addition\n", "blob.bin": string([]byte{0, 9, 8, 7, 254, 253})} {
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
	for i, kind := range []string{"archive", "mirror", "locked", "dirty", "collision", "different", "plain", "legacy", "no origin", "escape", "gitlink", "mode", "staged", "transport", "assume-unchanged", "sparse"} {
		t.Run(kind, func(t *testing.T) {
			r := newReplacementResume(t, fmt.Sprintf("%032x", i+120), true, false, false)
			r.restoreEdits = true
			dir := r.replacement
			if kind != "plain" {
				requireNoError(t, os.RemoveAll(filepath.Join(dir, "src")))
				repo := savedEditsFixtureFrom(t, dir, kind == "gitlink", kind == "mode", nil)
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
			case "mode":
				// An unrelated unstaged edit would let git apply accept the
				// patch while it still changes the executable bit.
				exportWriteFile(t, filepath.Join(dir, "long.txt"), []byte(strings.Replace(longFileBase, "last\n", "last, edited\n", 1)))
			case "assume-unchanged":
				// Status hides this edit, which sits outside the patch hunk, so
				// only the index flag shows that the path is not what it seems.
				repairGit(t, dir, "update-index", "--assume-unchanged", "long.txt")
				exportWriteFile(t, filepath.Join(dir, "long.txt"), []byte(strings.Replace(longFileBase, "last\n", "last, edited\n", 1)))
			case "sparse":
				// The saved addition falls outside the checked-out paths, so
				// git add -N would fail after apply had written it.
				repairGit(t, dir, "sparse-checkout", "set", "--no-cone", "/*", "!/new file")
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
					reason := map[string]string{"dirty": "conflict", "collision": "conflict", "different": "different origin", "plain": "needs a Git checkout", "legacy": "predates", "no origin": "No origin", "escape": "outside", "gitlink": "submodule", "mode": "The saved edits change a file's permissions.", "staged": "conflict", "assume-unchanged": "marks touched files to ignore changes", "sparse": "uses sparse checkout"}[kind]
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
					repairGit(t, dir, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "restored", "--only", "long.txt", "both.txt", "blob.bin", "latin.txt", "eol.txt", "new file")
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

// newSavedEditsResume is a stopped session whose saved edits are published, to
// resume into a clone of the origin that holds the user's staged work.
func newSavedEditsResume(t *testing.T, n int, origins func(string) (string, string)) *replacementResume {
	t.Helper()
	r := newReplacementResume(t, fmt.Sprintf("%032x", n), true, false, false)
	r.restoreEdits = true
	requireNoError(t, os.RemoveAll(filepath.Join(r.replacement, "src")))
	publishSavedEdits(t, r.id, savedEditsFixtureFrom(t, r.replacement, false, false, origins))
	return r
}

// requireRestoredAndRetried resumes twice. Each time the saved edits end up in
// dir and the injected launch failure follows, so the second pass also shows
// that the first one's result is recognized as already present.
func requireRestoredAndRetried(t *testing.T, r *replacementResume, dir string) {
	t.Helper()
	var states []string
	for attempt := range 2 {
		accepted := false
		err := r.resume(t, "local-bare", dir, nil, func() { accepted = true })
		if !accepted || err == nil || !strings.Contains(alternateErrorText(err), "stop before the worker starts") {
			t.Fatalf("attempt %d: accepted = %v, error = %v; want acceptance, then the injected launch failure", attempt, accepted, err)
		}
		requireSavedEdits(t, dir)
		states = append(states, repairGit(t, dir, "status", "--short"))
	}
	if states[0] != states[1] {
		t.Fatalf("the retry changed the checkout: %q, then %q", states[0], states[1])
	}
}

// Between the dry run and the write, an outside writer can change a touched
// file or stage it. Git still applies a patch whose hunks do not overlap the
// change, so the write must check the checkout again.
func TestReplacementRestoreEditsRefusesWhenTheCheckoutChangesBeforeTheWrite(t *testing.T) {
	if !preflightIsolatedRestoreSource(t) {
		return
	}
	installIsolatedWriter(t)
	for i, kind := range []string{"another hunk edited", "touched path staged"} {
		t.Run(kind, func(t *testing.T) {
			r := newSavedEditsResume(t, i+300, nil)
			dir := r.replacement
			var changed string
			statuses := 0
			r.gitFault = func(command *core.CommandSpec) error {
				// The dry run reads status first; the second read is the one
				// made just before the write.
				if !slices.Contains(command.Args, "-uno") {
					return nil
				}
				if statuses++; statuses == 2 {
					edited := strings.Replace(longFileBase, "last\n", "last, edited\n", 1)
					exportWriteFile(t, filepath.Join(dir, "long.txt"), []byte(edited))
					if kind == "touched path staged" {
						repairGit(t, dir, "add", "long.txt")
					}
					changed = r.replacementFiles(t)
				}
				return nil
			}
			binding := r.recordedBinding(t)
			accepted := false
			err := r.resume(t, "local-bare", dir, nil, func() { accepted = true })
			if changed == "" {
				t.Fatalf("the checkout was not changed before the write (status reads: %d)", statuses)
			}
			msg := alternateErrorText(err)
			if _, refused := core.RefusalOf(err); !refused || accepted || !strings.Contains(msg, "conflict") || !strings.Contains(msg, "without --restore-uncommitted-edits") {
				t.Fatalf("accepted = %v; want a refusal before publishing: %v", accepted, err)
			}
			if got := r.replacementFiles(t); got != changed {
				t.Errorf("the refused write changed the checkout:\n%s\nwas\n%s", got, changed)
			}
			if got := r.recordedBinding(t); got != binding {
				t.Errorf("the record changed to %s, was %s", got, binding)
			}
		})
	}
}

// The checkout's apply.whitespace=fix would strip the trailing whitespace the
// saved edit added, in the write and in the checks.
func TestReplacementRestoreEditsKeepsWhitespaceDespiteApplyConfiguration(t *testing.T) {
	if !preflightIsolatedRestoreSource(t) {
		return
	}
	installIsolatedWriter(t)
	r := newSavedEditsResume(t, 310, nil)
	repairGit(t, r.replacement, "config", "apply.whitespace", "fix")
	repairGit(t, r.replacement, "config", "apply.ignoreWhitespace", "change")
	requireRestoredAndRetried(t, r, r.replacement)
}

// A clone of a local origin has no network identity. The saved edits are
// restored when both checkouts name the same repository, however it is spelled.
func TestReplacementRestoreEditsMatchesLocalOrigins(t *testing.T) {
	if !preflightIsolatedRestoreSource(t) {
		return
	}
	installIsolatedWriter(t)
	other := filepath.Join(t.TempDir(), "other.git")
	requireNoError(t, os.Mkdir(other, 0o777))
	repairGit(t, other, "init", "--bare", "--quiet")
	link := filepath.Join(t.TempDir(), "link")
	for i, tc := range []struct {
		name   string
		origin func(local string) (recorded, actual string)
		same   bool
	}{
		{"same path", func(l string) (string, string) { return l, l }, true},
		{"file URL and path", func(l string) (string, string) { return "file://" + l, l }, true},
		{"path and file URL", func(l string) (string, string) { return l, "file://" + l }, true},
		{"trailing slash", func(l string) (string, string) { return l, l + "/" }, true},
		{"symbolic link", func(l string) (string, string) {
			requireNoError(t, os.Symlink(l, link))
			return l, link
		}, true},
		{"other repository", func(l string) (string, string) { return l, other }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSavedEditsResume(t, i+320, tc.origin)
			if tc.same {
				requireRestoredAndRetried(t, r, r.replacement)
				return
			}
			before, binding := r.replacementFiles(t), r.recordedBinding(t)
			accepted := false
			err := r.resume(t, "local-bare", r.replacement, nil, func() { accepted = true })
			if _, refused := core.RefusalOf(err); !refused || accepted || !strings.Contains(alternateErrorText(err), "different origin") {
				t.Fatalf("accepted = %v; want a refusal for a different origin: %v", accepted, err)
			}
			if got := r.replacementFiles(t); got != before || r.recordedBinding(t) != binding {
				t.Errorf("a refused resume changed the checkout or the record:\n%s", got)
			}
		})
	}
}

// Older checkpoints record a local origin relative to the saved checkout, such
// as repos/project, which also reads as GitHub owner/repo shorthand. It is a
// path: resolved against the deleted checkout, it names the repository the
// replacement's origin names.
func TestReplacementRestoreEditsMatchesARelativeLegacyOrigin(t *testing.T) {
	if !preflightIsolatedRestoreSource(t) {
		return
	}
	installIsolatedWriter(t)
	var local string
	r := newReplacementResume(t, fmt.Sprintf("%032x", 330), true, false, false)
	r.restoreEdits = true
	requireNoError(t, os.RemoveAll(filepath.Join(r.replacement, "src")))
	publishSavedEdits(t, r.id, savedEditsFixtureFrom(t, r.replacement, false, false, func(origin string) (string, string) {
		local = origin
		return "repos/project", origin
	}))
	// Resume accepts a replacement only while the saved checkout is missing, so
	// the repository its relative origin names appears under that path once the
	// restore starts reading the replacement.
	linked := false
	r.gitFault = func(command *core.CommandSpec) error {
		if !linked && slices.Contains(command.Args, "--show-prefix") {
			linked = true
			requireNoError(t, os.MkdirAll(filepath.Join(r.original, "repos"), 0o777))
			requireNoError(t, os.Symlink(local, filepath.Join(r.original, "repos", "project")))
		}
		return nil
	}
	accepted := false
	err := r.resume(t, "local-bare", r.replacement, nil, func() { accepted = true })
	if !linked || !accepted || err == nil || !strings.Contains(alternateErrorText(err), "stop before the worker starts") {
		t.Fatalf("linked = %v, accepted = %v, error = %v; want acceptance, then the injected launch failure", linked, accepted, err)
	}
	requireSavedEdits(t, r.replacement)
}

// Git ends its answer with one line feed. A directory name can end in a
// carriage return or a line feed of its own.
func TestReplacementRestoreEditsInADirectoryNamedWithATrailingLineBreak(t *testing.T) {
	if !preflightIsolatedRestoreSource(t) {
		return
	}
	installIsolatedWriter(t)
	for i, ending := range []string{"\n", "\r"} {
		t.Run(fmt.Sprintf("%q", ending), func(t *testing.T) {
			r := newReplacementResume(t, fmt.Sprintf("%032x", i+340), true, false, false)
			r.restoreEdits = true
			requireNoError(t, os.RemoveAll(filepath.Join(r.replacement, "src")))
			named := r.replacement + ending
			requireNoError(t, os.Rename(r.replacement, named))
			r.replacement = named
			publishSavedEdits(t, r.id, savedEditsFixture(t, named, false))
			requireRestoredAndRetried(t, r, named)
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

func TestReplacementRestoreEditsProtectsUntrackedFiles(t *testing.T) {
	if !preflightIsolatedRestoreSource(t) {
		return
	}
	installIsolatedWriter(t)
	for i, kind := range []string{"delete", "modify"} {
		t.Run(kind, func(t *testing.T) {
			r := newReplacementResume(t, fmt.Sprintf("%032x", i+410), true, false, false)
			r.restoreEdits = true
			dir := r.replacement
			requireNoError(t, os.RemoveAll(filepath.Join(dir, "src")))
			f := newExportFixture(t, false)
			if kind == "delete" {
				requireNoError(t, os.Remove(filepath.Join(f.work, "both.txt")))
			}
			publishSavedEdits(t, r.id, exportOriginDeltaRepository(t, &f, f.base))
			repairGit(t, dir, "clone", f.originURL, ".")
			repairGit(t, dir, "rm", "--cached", "both.txt")
			repairGit(t, dir, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "untrack")
			if kind == "delete" {
				exportWriteFile(t, filepath.Join(dir, ".git", "info", "exclude"), []byte("both.txt\n"))
			}
			before := r.replacementFiles(t)
			checked := false
			r.gitFault = func(cmd *core.CommandSpec) error {
				if slices.Contains(cmd.Args, "--cached") && slices.Contains(cmd.Args, "apply") {
					checked = cmd.Env["GIT_NO_LAZY_FETCH"] == "1" && cmd.Env["GIT_ALLOW_PROTOCOL"] == "none"
				}
				return nil
			}
			accepted := false
			err := r.resume(t, "local-bare", dir, nil, func() { accepted = true })
			if _, refused := core.RefusalOf(err); !refused || accepted || !strings.Contains(alternateErrorText(err), "conflict") || before != r.replacementFiles(t) {
				t.Fatalf("want conflict with unchanged files and index, accepted=%v error=%v", accepted, err)
			}
			if !checked {
				t.Fatal("expected an offline index check")
			}
		})
	}
}

// Status trusts the skip-worktree flag, so a saved deletion of a flagged file
// that is absent on disk looks already restored (the reverse patch applies
// to the index). Resume must refuse it.
func TestReplacementRestoreEditsRefusesASavedDeletionOfASkipWorktreeFile(t *testing.T) {
	if !preflightIsolatedRestoreSource(t) {
		return
	}
	installIsolatedWriter(t)
	r := newReplacementResume(t, fmt.Sprintf("%032x", 420), true, false, false)
	r.restoreEdits = true
	dir := r.replacement
	requireNoError(t, os.RemoveAll(filepath.Join(dir, "src")))
	f := newExportFixture(t, false)
	// The saved edits are only the deletion, so the reverse patch fits a
	// checkout that lacks the file.
	repairGit(t, f.work, "checkout", "HEAD", "--", "latin.txt", "blob.bin", "eol.txt")
	repairGit(t, f.work, "rm", "--force", "both.txt")
	publishSavedEdits(t, r.id, exportOriginDeltaRepository(t, &f, f.base))
	repairGit(t, dir, "clone", f.originURL, ".")
	repairGit(t, dir, "update-index", "--skip-worktree", "both.txt")
	requireNoError(t, os.Remove(filepath.Join(dir, "both.txt")))
	before := r.replacementFiles(t)
	accepted := false
	err := r.resume(t, "local-bare", dir, nil, func() { accepted = true })
	if _, refused := core.RefusalOf(err); !refused || accepted || !strings.Contains(alternateErrorText(err), "marks touched files to ignore changes") || before != r.replacementFiles(t) {
		t.Fatalf("want a refusal with unchanged files and index, accepted=%v error=%v", accepted, err)
	}
}

func TestReplacementRestoreEditsSSHPathOrigin(t *testing.T) {
	e := replacementEdits{target: core.ManagedWorktreeTargetSsh{Destination: "fixture"}}
	err := e.requireSameOrigin("/repo", "/old", "/new", nil)
	if reason, ok := savedEditsReason(err); !ok || reason.Error() != "The saved checkout's origin is a path on the SSH host, which this machine cannot read." {
		t.Fatalf("unexpected refusal: %v", err)
	}
}
