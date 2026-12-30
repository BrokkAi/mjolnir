// Port of mj-checkpoint/src/checkpoint/tests.rs: linked worktrees, archive
// schema and wire compatibility, and relay seed tests; and of the
// publication tests in mj-checkpoint/src/checkpoint/restore.rs.

package checkpoint

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/klauspost/compress/zstd"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// Agents make linked worktrees inside their checkout (`git worktree add
// .mj/lanes/x`); a recovery copy must carry each one's HEAD, index, files
// and lock, and bring them back at the same place.
func TestLinkedWorktreesInsideACloneSurviveARecoveryCopy(t *testing.T) {
	t.Parallel()
	temp := t.TempDir()
	spec, archivePath := checkpointFixture(t, temp)
	repository := filepath.Join(spec.WorkspaceRoot, "app")
	base := gitLine(repository, "rev-parse", "HEAD")
	spec.Repositories[0].Capture = CheckpointRepositoryCapture{Mode: CheckpointRepositoryCaptureManagedClone, BaseCommit: base}
	configure := func(directory string) {
		gitLine(directory, "config", "user.email", "hel@example.test")
		gitLine(directory, "config", "user.name", "Hel Test")
	}
	// A lane on its own branch with a commit, a staged edit, an unstaged
	// edit and an untracked file with a non-ASCII name.
	gitLine(repository, "worktree", "add", ".mj/lanes/a", "-b", "lane-a")
	laneA := filepath.Join(repository, ".mj/lanes/a")
	configure(laneA)
	checkpointWriteFile(t, filepath.Join(laneA, "a.txt"), []byte("committed in a\n"))
	gitLine(laneA, "add", "a.txt")
	gitLine(laneA, "commit", "-m", "lane a")
	checkpointWriteFile(t, filepath.Join(laneA, "README.md"), []byte("staged in a\n"))
	gitLine(laneA, "add", "README.md")
	checkpointWriteFile(t, filepath.Join(laneA, "a.txt"), []byte("unstaged in a\n"))
	checkpointWriteFile(t, filepath.Join(laneA, "ü-notes.txt"), []byte("untracked in a\n"))
	// A lane nested inside the first one.
	gitLine(laneA, "worktree", "add", ".mj/lanes/c", "-b", "lane-c")
	checkpointWriteFile(t, filepath.Join(laneA, ".mj/lanes/c/c.txt"), []byte("untracked in c\n"))
	// A detached lane whose HEAD is a commit no ref holds.
	gitLine(repository, "worktree", "add", "--detach", ".mj/lanes/d")
	laneD := filepath.Join(repository, ".mj/lanes/d")
	configure(laneD)
	checkpointWriteFile(t, filepath.Join(laneD, "d.txt"), []byte("only d holds this\n"))
	gitLine(laneD, "add", "d.txt")
	gitLine(laneD, "commit", "-m", "detached lane")
	// A locked lane, and a registered lane whose directory is gone.
	gitLine(repository, "worktree", "add", ".mj/lanes/l", "-b", "lane-l")
	gitLine(repository, "worktree", "lock", "--reason", "busy", ".mj/lanes/l")
	// Git keeps the reason as the bytes it was given, which need not be
	// UTF-8 (#3412).
	lockFile := filepath.Join(gitLine(filepath.Join(repository, ".mj/lanes/l"), "rev-parse", "--path-format=absolute", "--git-dir"), "locked")
	checkpointWriteFile(t, lockFile, []byte("busy caf\xe9\n"))
	gitLine(repository, "worktree", "add", ".mj/lanes/x", "-b", "lane-x")
	checkpointNoError(t, os.RemoveAll(filepath.Join(repository, ".mj/lanes/x")))
	checkpointWriteFile(t, filepath.Join(repository, "keep.txt"), []byte("untracked in the main checkout\n"))

	checkpointMust(ExportCheckpoint(&spec))(t)
	archive := checkpointMust(ReadArchiveVerified(archivePath))(t)
	if archive.Manifest.SchemaVersion != core.ArchiveSchemaVersionLinkedWorktrees {
		t.Fatalf("schema version = %d", archive.Manifest.SchemaVersion)
	}
	var recorded []string
	for _, worktree := range archive.Manifest.Repositories[0].LinkedWorktrees {
		recorded = append(recorded, worktree.Metadata.Path)
	}
	lanes := []string{".mj/lanes/a", ".mj/lanes/a/.mj/lanes/c", ".mj/lanes/d", ".mj/lanes/l"}
	if !checkpointSamePaths(recorded, lanes) {
		t.Fatalf("the missing lane is left out and parents come before children: %v", recorded)
	}
	mainTar := checkpointMust(archive.PayloadByRole(&core.PayloadRole{Kind: core.PayloadRoleGitUntrackedTar, RepositoryID: "app"}))(t)
	var mainFiles []string
	reader := tar.NewReader(bytes.NewReader(mainTar))
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		checkpointNoError(t, err)
		mainFiles = append(mainFiles, header.Name)
	}
	if !checkpointSamePaths(mainFiles, []string{"keep.txt"}) {
		t.Fatalf("lane contents travel as the lanes' own entries: %v", mainFiles)
	}
	if refs := gitLine(repository, "for-each-ref", "refs/mj-checkpoint"); refs != "" {
		t.Fatalf("the capture removes its temporary refs: %s", refs)
	}

	restoredRoot := filepath.Join(temp, "restored")
	checkpointNoError(t, os.Mkdir(restoredRoot, 0o755))
	gitLine(restoredRoot, "clone", repository, "app")
	checkpointNoError(t, RestoreRepositories(archivePath, restoredRoot, SystemGit{}))
	restored := filepath.Join(restoredRoot, "app")
	branch := func(directory string) string {
		command := gitCommand([]string{"symbolic-ref", "--quiet", "HEAD"})
		output := checkpointMust(SystemGit{}.Run(directory, &command))(t)
		return strings.TrimSpace(string(output.Stdout))
	}
	for _, lane := range lanes {
		source, copy := filepath.Join(repository, lane), filepath.Join(restored, lane)
		for _, check := range []struct {
			name      string
			arguments []string
		}{
			{"HEAD", []string{"rev-parse", "HEAD"}},
			{"status", []string{"status", "--porcelain"}},
			{"index", []string{"diff", "--cached"}},
			{"worktree", []string{"diff"}},
		} {
			if got, want := gitLine(copy, check.arguments...), gitLine(source, check.arguments...); got != want {
				t.Fatalf("%s %s = %q, want %q", lane, check.name, got, want)
			}
		}
		if got, want := branch(copy), branch(source); got != want {
			t.Fatalf("%s branch = %q, want %q", lane, got, want)
		}
	}
	if body := checkpointReadFile(t, filepath.Join(restored, ".mj/lanes/a/ü-notes.txt")); string(body) != "untracked in a\n" {
		t.Fatalf("untracked file = %q", body)
	}
	lock := func(checkout string) *string {
		directory := gitLine(checkout, "rev-parse", "--path-format=absolute", "--git-dir")
		body, err := os.ReadFile(filepath.Join(directory, "locked"))
		if err != nil {
			return nil
		}
		reason := strings.TrimRight(string(body), " \t\r\n")
		return &reason
	}
	if reason := lock(filepath.Join(restored, ".mj/lanes/l")); reason == nil || *reason != "busy caf\uFFFD" {
		t.Fatalf("lock reason = %v", reason)
	}
	if reason := lock(filepath.Join(restored, ".mj/lanes/d")); reason != nil {
		t.Fatalf("an unlocked lane is locked: %s", *reason)
	}
	if checkpointExists(filepath.Join(restored, ".mj/lanes/x")) {
		t.Fatal("the missing lane was restored")
	}
	if refs := gitLine(restored, "for-each-ref", "refs/mj-checkpoint"); refs != "" {
		t.Fatalf("the restore left temporary refs: %s", refs)
	}

	// A retried restore finds the worktrees it already made and leaves them.
	snapshot := checkpointMust(archivedRepositorySnapshot(&archive, &archive.Manifest.Repositories[0]))(t)
	checkpointMust(restoreLinkedWorktrees(SystemGit{}, restored, snapshot.LinkedWorktrees))(t)
	if body := checkpointReadFile(t, filepath.Join(restored, ".mj/lanes/a/a.txt")); string(body) != "unstaged in a\n" {
		t.Fatalf("a.txt = %q", body)
	}
}

// A managed worktree's bundle is empty when its own HEAD has nothing beyond
// the base, yet a lane's commits, branch-held or detached, must still
// travel.
func TestLinkedWorktreeCommitsTravelWhenTheCheckoutHasNoneOfItsOwn(t *testing.T) {
	t.Parallel()
	temp := t.TempDir()
	spec, archivePath := checkpointFixture(t, temp)
	repository := filepath.Join(spec.WorkspaceRoot, "app")
	for _, lane := range []struct {
		name      string
		arguments []string
	}{
		{"branch", []string{"-b", "lane-branch"}},
		{"detached", []string{"--detach"}},
	} {
		path := ".mj/lanes/" + lane.name
		gitLine(repository, append([]string{"worktree", "add", path}, lane.arguments...)...)
		directory := filepath.Join(repository, path)
		gitLine(directory, "config", "user.email", "hel@example.test")
		gitLine(directory, "config", "user.name", "Hel Test")
		checkpointWriteFile(t, filepath.Join(directory, lane.name+".txt"), []byte(lane.name))
		gitLine(directory, "add", ".")
		gitLine(directory, "commit", "-m", lane.name)
	}
	checkpointMust(ExportCheckpoint(&spec))(t)

	restoredRoot := filepath.Join(temp, "restored")
	checkpointNoError(t, os.Mkdir(restoredRoot, 0o755))
	gitLine(restoredRoot, "clone", repository, "app")
	checkpointNoError(t, RestoreRepositories(archivePath, restoredRoot, SystemGit{}))
	restored := filepath.Join(restoredRoot, "app")
	for _, lane := range []string{"branch", "detached"} {
		source, copy := filepath.Join(repository, ".mj/lanes", lane), filepath.Join(restored, ".mj/lanes", lane)
		if got, want := gitLine(copy, "rev-parse", "HEAD"), gitLine(source, "rev-parse", "HEAD"); got != want {
			t.Fatalf("%s HEAD = %s, want %s", lane, got, want)
		}
	}
	if got := gitLine(filepath.Join(restored, ".mj/lanes/branch"), "branch", "--show-current"); got != "lane-branch" {
		t.Fatalf("branch lane = %q", got)
	}
	if got := gitLine(filepath.Join(restored, ".mj/lanes/detached"), "branch", "--show-current"); got != "" {
		t.Fatalf("detached lane = %q", got)
	}
}

// A linked worktree whose branch has no commit is its only one: the bundle
// has nothing of it to carry. A restore makes the branch again without a
// commit, a retry finds that worktree, and a branch of that name that the
// clone already has is left alone.
func TestALinkedWorktreeWhoseBranchHasNoCommitIsRestoredWithItsFiles(t *testing.T) {
	t.Parallel()
	temp := t.TempDir()
	spec, archivePath := checkpointFixture(t, temp)
	repository := filepath.Join(spec.WorkspaceRoot, "app")
	spec.Repositories[0].Capture = CheckpointRepositoryCapture{
		Mode: CheckpointRepositoryCaptureManagedClone, BaseCommit: gitLine(repository, "rev-parse", "HEAD"),
	}
	gitLine(repository, "worktree", "add", "--detach", ".mj/lanes/a")
	lane := filepath.Join(repository, ".mj/lanes/a")
	gitLine(lane, "switch", "--orphan", "pages")
	checkpointWriteFile(t, filepath.Join(lane, "a.txt"), []byte("staged\n"))
	gitLine(lane, "add", "a.txt")
	checkpointWriteFile(t, filepath.Join(lane, "a.txt"), []byte("unstaged\n"))
	checkpointWriteFile(t, filepath.Join(lane, "b.txt"), []byte("untracked\n"))
	checkpointMust(ExportCheckpoint(&spec))(t)
	archive := checkpointMust(ReadArchiveVerified(archivePath))(t)
	snapshot := checkpointMust(archivedRepositorySnapshot(&archive, &archive.Manifest.Repositories[0]))(t)

	files := func(checkout string) string {
		text := gitLine(checkout, "ls-files", "--stage")
		for _, name := range []string{"README.md", "a.txt", "b.txt"} {
			contents, err := os.ReadFile(filepath.Join(checkout, name))
			text += fmt.Sprintf("\n%s: %q %v", name, contents, err != nil)
		}
		return text
	}
	for _, test := range []struct {
		name string
		// branch is the restored worktree's, "" for detached.
		branch  string
		prepare func(clone string)
	}{
		{name: "fresh", branch: "pages", prepare: func(string) {}},
		{name: "existing branch", prepare: func(clone string) { gitLine(clone, "branch", "pages") }},
		{name: "branch held by another worktree", prepare: func(clone string) {
			gitLine(clone, "worktree", "add", "--detach", "other")
			gitLine(filepath.Join(clone, "other"), "switch", "--orphan", "pages")
		}},
	} {
		root := filepath.Join(temp, test.name)
		checkpointMkdirAll(t, root)
		gitLine(root, "clone", "-q", repository, "app")
		restored := filepath.Join(root, "app")
		test.prepare(restored)
		before := gitLine(restored, "for-each-ref", "refs/heads")
		worktrees := snapshot.LinkedWorktrees
		notices := checkpointMust(restoreLinkedWorktrees(SystemGit{}, restored, worktrees))(t)
		if retried := checkpointMust(restoreLinkedWorktrees(SystemGit{}, restored, worktrees))(t); len(retried) != 0 {
			t.Fatalf("%s: the retry said %q", test.name, retried)
		}
		copy := filepath.Join(restored, ".mj/lanes/a")
		if got, want := files(copy), files(lane); got != want {
			t.Fatalf("%s: restored\n%s\nwant\n%s", test.name, got, want)
		}
		branch := gitLine(copy, "branch", "--show-current")
		if branch != test.branch {
			t.Fatalf("%s: branch = %q, want %q", test.name, branch, test.branch)
		}
		if status := gitLine(copy, "status", "--porcelain=v2", "--branch"); branch != "" &&
			!strings.Contains(status, "# branch.oid (initial)\n") {
			t.Fatalf("%s: the restored branch has a commit:\n%s", test.name, status)
		}
		if detached := branch == ""; detached != (len(notices) == 1 && strings.Contains(notices[0], "detached")) ||
			len(notices) > 1 {
			t.Fatalf("%s: restored on %q with notices %q", test.name, branch, notices)
		}
		if after := gitLine(restored, "for-each-ref", "refs/heads"); after != before {
			t.Fatalf("%s: the clone's branches changed from\n%s\nto\n%s", test.name, before, after)
		}
		gitLine(copy, "-c", "user.name=T", "-c", "user.email=t@example.invalid", "commit", "-q", "-m", "first")
	}
	// Neither a directory below the clone nor a worktree on another branch
	// with no commit is one a restore made, even where the clone's own
	// branch has no commit.
	for name, prepare := range map[string]func(clone string){
		"plain directory": func(clone string) { checkpointMkdirAll(t, filepath.Join(clone, ".mj/lanes/a")) },
		"other branch": func(clone string) {
			gitLine(clone, "worktree", "add", "--detach", ".mj/lanes/a")
			gitLine(filepath.Join(clone, ".mj/lanes/a"), "switch", "--orphan", "other")
		},
	} {
		root := filepath.Join(temp, name)
		checkpointMkdirAll(t, root)
		gitLine(root, "clone", "-q", repository, "app")
		clone := filepath.Join(root, "app")
		prepare(clone)
		gitLine(clone, "switch", "--orphan", "pages")
		if _, err := restoreLinkedWorktrees(SystemGit{}, clone, snapshot.LinkedWorktrees); err == nil ||
			!strings.Contains(err.Error(), "is not a worktree of this repository") {
			t.Fatalf("%s: restored over it: %v", name, err)
		}
	}
}

// A retry skips a worktree that already sits at its recorded commit, so a
// restore that failed after `worktree add` must not leave one behind.
func TestALinkedWorktreeThatFailsToRestoreLeavesNothingForARetryToSkip(t *testing.T) {
	t.Parallel()
	temp := t.TempDir()
	spec, _ := checkpointFixture(t, temp)
	repository := filepath.Join(spec.WorkspaceRoot, "app")
	head := gitLine(repository, "rev-parse", "HEAD")
	snapshot := LinkedWorktreeSnapshot{
		Metadata: core.LinkedWorktreeMetadata{
			Path:       ".mj/lanes/a",
			HeadCommit: head,
		},
		StagedPatch:   []byte("this is not a patch\n"),
		UnstagedPatch: []byte{},
		UntrackedTar:  []byte{},
	}
	restore := func(snapshot LinkedWorktreeSnapshot) error {
		_, err := restoreLinkedWorktrees(SystemGit{}, repository, []LinkedWorktreeSnapshot{snapshot})
		return err
	}
	if err := restore(snapshot); err == nil {
		t.Fatal("a broken patch restored")
	}
	if checkpointExists(filepath.Join(repository, ".mj/lanes/a")) {
		t.Fatal("a failed restore left its worktree directory")
	}
	if strings.Contains(gitLine(repository, "worktree", "list"), "lanes/a") {
		t.Fatal("a failed restore left its worktree registered")
	}

	snapshot.StagedPatch = []byte{}
	checkpointNoError(t, restore(snapshot))
	if !checkpointExists(filepath.Join(repository, ".mj/lanes/a/README.md")) {
		t.Fatal("the retried restore made no worktree")
	}
}

// zipTestEntry is one entry of a copied archive.
type zipTestEntry struct {
	name string
	mode uint32
	body []byte
}

// readZipTestEntries reads every entry of a checkpoint archive, zstd
// payloads included, as the zip crate reads them for the Rust copies.
func readZipTestEntries(t testing.TB, source string) []zipTestEntry {
	t.Helper()
	reader := checkpointMust(zip.OpenReader(source))(t)
	defer reader.Close()
	reader.RegisterDecompressor(zipMethodZstd, func(compressed io.Reader) io.ReadCloser {
		decoder, err := zstd.NewReader(compressed)
		if err != nil {
			return io.NopCloser(errorReader{err})
		}
		return decoder.IOReadCloser()
	})
	var entries []zipTestEntry
	for _, file := range reader.File {
		mode := uint32(0o600)
		if file.CreatorVersion>>8 == 3 {
			mode = uint32(file.Mode().Perm())
		}
		body := checkpointMust(file.Open())(t)
		data := checkpointMust(io.ReadAll(body))(t)
		body.Close()
		entries = append(entries, zipTestEntry{name: file.Name, mode: mode, body: data})
	}
	return entries
}

// errorReader fails every read with its error.
type errorReader struct{ err error }

func (r errorReader) Read([]byte) (int, error) { return 0, r.err }

// writeZipTestEntries writes entries as a new archive, each deflated with
// its Unix permissions, as the zip crate's default options write them.
func writeZipTestEntries(t testing.TB, destination string, entries []zipTestEntry) {
	t.Helper()
	output := checkpointMust(os.Create(destination))(t)
	writer := zip.NewWriter(output)
	for _, entry := range entries {
		header := &zip.FileHeader{Name: entry.name, Method: zip.Deflate}
		header.SetMode(os.FileMode(entry.mode & 0o777))
		file := checkpointMust(writer.CreateHeader(header))(t)
		checkpointMust(file.Write(entry.body))(t)
	}
	checkpointNoError(t, writer.Close())
	checkpointNoError(t, output.Close())
}

// checkpointPrettyJSON writes a decoded JSON value as serde_json's
// to_vec_pretty does.
func checkpointPrettyJSON(t testing.TB, value any) []byte {
	t.Helper()
	compact := checkpointMust(jsonvalue.Marshal(value))(t)
	var pretty bytes.Buffer
	checkpointNoError(t, json.Indent(&pretty, compact, "", "  "))
	return pretty.Bytes()
}

func copyArchiveWithSchema(t testing.TB, source string, destination string, schemaVersion uint32) {
	t.Helper()
	entries := readZipTestEntries(t, source)
	for i := range entries {
		if entries[i].name == "manifest.json" {
			manifest := checkpointMust(jsonvalue.Parse(entries[i].body))(t).(jsonvalue.Object)
			manifest.Set("schema_version", int64(schemaVersion))
			entries[i].body = checkpointPrettyJSON(t, manifest)
		}
	}
	writeZipTestEntries(t, destination, entries)
}

func copyArchiveWithCanonicalSession(t testing.TB, source string, destination string, canonicalSession *core.CanonicalSessionSnapshot) {
	t.Helper()
	entries := readZipTestEntries(t, source)
	canonicalBody := checkpointMust(core.SerdeJSONPretty(canonicalSession))(t)
	digest := sha256.Sum256(canonicalBody)
	canonicalSha := core.LowerHex(digest[:])
	for i := range entries {
		switch entries[i].name {
		case "canonical/session.json":
			entries[i].body = slices.Clone(canonicalBody)
		case "manifest.json":
			manifest := checkpointMust(jsonvalue.Parse(entries[i].body))(t).(jsonvalue.Object)
			payloadsValue, _ := manifest.Get("payloads")
			payloads := payloadsValue.([]any)
			for j := range payloads {
				descriptor := payloads[j].(jsonvalue.Object)
				if path, _ := descriptor.Get("path"); path == any("canonical/session.json") {
					descriptor.Set("size", int64(len(canonicalBody)))
					descriptor.Set("sha256", canonicalSha)
					payloads[j] = descriptor
					break
				}
			}
			manifest.Set("payloads", payloads)
			entries[i].body = checkpointPrettyJSON(t, manifest)
		}
	}
	writeZipTestEntries(t, destination, entries)
}

// checkpointWithExtension is Path::with_extension.
func checkpointWithExtension(path string, extension string) string {
	return strings.TrimSuffix(path, filepath.Ext(path)) + "." + extension
}

func assertCanonicalRestoreRejectedBeforeMutation(t testing.TB, spec *CheckpointExportSpec, invalidArchive string, canonicalSession *core.CanonicalSessionSnapshot, expectedError string) {
	t.Helper()
	copyArchiveWithCanonicalSession(t, spec.OutputPath, invalidArchive, canonicalSession)
	readme := filepath.Join(spec.WorkspaceRoot, "app/README.md")
	before := checkpointReadFile(t, readme)
	relayRoot := checkpointWithExtension(invalidArchive, "relay")
	harnessHome := checkpointWithExtension(invalidArchive, "harness")

	err := RestoreCheckpoint(&CheckpointRestoreSpec{
		ArchivePath:         invalidArchive,
		WorkspaceRoot:       spec.WorkspaceRoot,
		RelayRoot:           relayRoot,
		HarnessHome:         harnessHome,
		RestoreRepositories: true,
		RestoreNative:       true,
		QueuePolicy:         QueueRestorePolicyRestore,
	}, SystemGit{})

	if err == nil || !strings.Contains(err.Error(), expectedError) {
		t.Fatalf("error = %v", err)
	}
	if after := checkpointReadFile(t, readme); !bytes.Equal(after, before) {
		t.Fatal("a refused restore changed the workspace")
	}
	if checkpointExists(relayRoot) || checkpointExists(harnessHome) {
		t.Fatal("a refused restore wrote relay or native state")
	}
}

// A turn review keeps its whole world - profile, native session and relay -
// inside the primary worker root. A v1 checkpoint is single session, so none
// of it may end up in the archive.
func TestACheckpointExcludesEverythingTheReviewerOwns(t *testing.T) {
	t.Parallel()
	temp := t.TempDir()
	spec, _ := checkpointFixture(t, temp)
	reviewer := filepath.Join(spec.RelayRoot, "reviewer")
	reviewerHome := filepath.Join(reviewer, "profile")
	// A reviewer that ran: a staged profile with its own native rollout, its
	// own relay journal, and its own supervisor spec.
	reviewerNative := filepath.Join(reviewerHome, "sessions/2026/08/09")
	checkpointMkdirAll(t, reviewerNative)
	checkpointWriteFile(t, filepath.Join(reviewerNative, "rollout-reviewer-native.jsonl"), []byte("reviewer native session"))
	checkpointMkdirAll(t, filepath.Join(reviewer, "relay-journal"))
	checkpointWriteFile(t, filepath.Join(reviewer, "relay-journal/active.jsonl"), []byte("reviewer relay events"))
	checkpointWriteFile(t, filepath.Join(reviewer, "relay-state.json"), []byte("reviewer relay state"))
	checkpointWriteFile(t, filepath.Join(reviewer, "acp-supervisor.json"), []byte("reviewer bridge"))

	checkpointMust(ExportCheckpoint(&spec))(t)

	archive := checkpointMust(ReadArchiveVerified(spec.OutputPath))(t)
	var native []string
	for _, payload := range archive.Manifest.Payloads {
		if payload.Role.Kind == core.PayloadRoleNativeArtifact {
			native = append(native, checkpointLossy([]byte(payload.Role.RelativePath)))
		}
	}
	for _, path := range native {
		if strings.Contains(path, "reviewer") {
			t.Fatalf("a reviewer's files must stay out of the checkpoint: %v", native)
		}
	}
	archived := checkpointReadFile(t, spec.OutputPath)
	for _, secret := range []string{"reviewer native session", "reviewer relay events", "reviewer relay state"} {
		if bytes.Contains(archived, []byte(secret)) {
			t.Fatal("the archive must not carry the reviewer's content")
		}
	}
	// The primary's own native session is still captured, so this proves
	// exclusion rather than an export that captured nothing.
	if len(native) == 0 {
		t.Fatal("the primary's native session must still be exported")
	}
}

// R18: a checkout that records a nested repository as a bare gitlink, with
// no `.gitmodules` entry, could not be suspended: the submodule check failed
// on a gitlink Git has no URL for. The gitlink is now recorded as the commit
// it points to.
// Hard-won: 4d80f0eb: an unregistered gitlink made checkpoint fail with Git’s missing .gitmodules URL error.
func TestAGitlinkWithoutAGitmodulesEntryDoesNotBlockTheCheckpoint(t *testing.T) {
	t.Parallel()
	temp := t.TempDir()
	spec, _ := checkpointFixture(t, temp)
	repository := filepath.Join(spec.WorkspaceRoot, "app")
	nested := filepath.Join(repository, "vendor/tool")
	checkpointMkdirAll(t, nested)
	gitLine(nested, "init", "-q")
	gitLine(nested, "-c", "user.email=hel@example.test", "-c", "user.name=Hel Test", "commit", "-q", "--allow-empty", "-m", "tool")
	head := gitLine(nested, "rev-parse", "HEAD")
	gitLine(repository, "update-index", "--add", "--cacheinfo", "160000,"+head+",vendor/tool")
	gitLine(repository, "commit", "-q", "-m", "record the tool")

	if _, err := ExportCheckpoint(&spec); err != nil {
		t.Fatalf("an unregistered gitlink is recorded, not refused: %v", err)
	}
}

func TestRawProjectExportKeepsGitMetadataWithoutGitContents(t *testing.T) {
	t.Parallel()
	temp := t.TempDir()
	spec, _ := checkpointFixture(t, temp)
	spec.Repositories[0].Capture = CheckpointRepositoryCapture{Mode: CheckpointRepositoryCaptureMetadataOnly}
	repository := filepath.Join(spec.WorkspaceRoot, "app")
	checkpointWriteFile(t, filepath.Join(repository, "README.md"), []byte("dirty"))
	checkpointWriteFile(t, filepath.Join(repository, "untracked.txt"), []byte("untracked"))

	checkpointMust(ExportCheckpoint(&spec))(t)
	archive := checkpointMust(ReadArchiveVerified(spec.OutputPath))(t)
	metadata := archive.Manifest.Repositories[0].Metadata
	if metadata.BaseCommit != metadata.HeadCommit {
		t.Fatalf("base %s, head %s", metadata.BaseCommit, metadata.HeadCommit)
	}
	for _, kind := range []core.PayloadRoleKind{
		core.PayloadRoleGitBundle,
		core.PayloadRoleGitStagedPatch,
		core.PayloadRoleGitUnstagedPatch,
		core.PayloadRoleGitUntrackedTar,
	} {
		if payload := checkpointMust(archive.PayloadByRole(&core.PayloadRole{Kind: kind, RepositoryID: "app"}))(t); len(payload) != 0 {
			t.Fatalf("%s carries %d bytes", kind, len(payload))
		}
	}
}

// checkpointSha256Hex is the lower-hex SHA-256 of text.
func checkpointSha256Hex(text string) string {
	digest := sha256.Sum256([]byte(text))
	return core.LowerHex(digest[:])
}

// Hard-won: 32a2ba2bf: raw checkpoints bundled full history and blocked shared-checkout resumes.
func TestRawCheckpointRestoresReviewRefsAndDeclaresTheNewSchema(t *testing.T) {
	t.Parallel()
	temp := t.TempDir()
	spec, _ := checkpointFixture(t, temp)
	spec.Repositories[0].Capture = CheckpointRepositoryCapture{Mode: CheckpointRepositoryCaptureMetadataOnly}
	source := filepath.Join(spec.WorkspaceRoot, "app")
	head := gitLine(source, "rev-parse", "HEAD")
	session := spec.Session.ID
	baseline := "refs/mj/review-baseline"
	start := "refs/mj/session-start/" + checkpointSha256Hex(session) + "/" + checkpointSha256Hex(baseline)
	checkpointWriteFile(t, filepath.Join(source, "README.md"), []byte("review baseline\n"))
	tree := fixtureTreeWithEdit(source, "README.md")
	point := checkpointMust(RecordReviewPoint(SystemGit{}, source, &ReviewPoint{
		Tree:    tree,
		Head:    &head,
		Pending: []string{},
		Session: &session,
	}))(t)
	reviewed := "refs/mj/reviewed/" + tree
	overridden := "refs/mj/overridden/" + tree
	for _, ref := range [][2]string{{baseline, point}, {start, head}, {reviewed, head}, {overridden, head}} {
		gitLine(source, "update-ref", ref[0], ref[1])
	}
	checkpointMust(ExportCheckpoint(&spec))(t)
	archive := checkpointMust(ReadArchiveVerified(spec.OutputPath))(t)
	if archive.Manifest.SchemaVersion != core.ArchiveSchemaVersionReviewRefs {
		t.Fatalf("schema version = %d", archive.Manifest.SchemaVersion)
	}
	if bundle := checkpointMust(archive.PayloadByRole(&core.PayloadRole{Kind: core.PayloadRoleGitBundle, RepositoryID: "app"}))(t); len(bundle) != 0 {
		t.Fatalf("a raw checkpoint bundled %d bytes", len(bundle))
	}
	destination := filepath.Join(temp, "destination")
	gitLine(temp, "clone", "--no-local", "--quiet", source, destination)
	missing := checkpointMust(SystemGit{}.Run(destination, &GitCommand{Arguments: []string{"cat-file", "-e", point}}))(t)
	if missing.Status == 0 {
		t.Fatal("the clone already holds the review point")
	}
	// The raw archive imports no objects. Missing baseline objects are
	// skipped, while commit refs whose objects remain locally available are
	// recreated.
	checkpointMust(RestoreSingleRepositoryIntoCheckout(spec.OutputPath, destination, SystemGit{}))(t)
	if refs := gitLine(destination, "for-each-ref", baseline); refs != "" {
		t.Fatalf("baseline = %q", refs)
	}
	for _, name := range []string{start, reviewed, overridden} {
		if got := gitLine(destination, "rev-parse", name); got != head {
			t.Fatalf("%s = %s, want %s", name, got, head)
		}
	}
	// Move transports workspace files separately and disables repository
	// restore. Its session handoff must still install durable review refs.
	checkpointWriteFile(t, filepath.Join(source, "README.md"), []byte("staged live work\n"))
	gitLine(source, "add", "README.md")
	checkpointWriteFile(t, filepath.Join(source, "README.md"), []byte("unstaged live work\n"))
	index := gitLine(source, "ls-files", "--stage")
	for _, name := range []string{baseline, start, reviewed} {
		gitLine(source, "update-ref", "-d", name)
	}
	restoreInto(t, temp, &spec, false)
	for _, name := range []string{start, reviewed} {
		if got := gitLine(source, "rev-parse", name); got != head {
			t.Fatalf("%s = %s, want %s", name, got, head)
		}
	}
	// The old pin was not archived, so no restore brings it back.
	if refs := gitLine(source, "for-each-ref", baseline); refs != "" {
		t.Fatalf("baseline = %q", refs)
	}
	otherSession := "other-session"
	foreign := checkpointMust(RecordReviewPoint(SystemGit{}, source, &ReviewPoint{
		Tree:    gitLine(source, "rev-parse", "HEAD^{tree}"),
		Head:    &head,
		Pending: []string{},
		Session: &otherSession,
	}))(t)
	gitLine(source, "update-ref", baseline, foreign)
	// Ordinary raw resumes and Move handoffs can share the active checkout.
	// Neither may refuse or replace another session's pin.
	restoreInto(t, filepath.Join(temp, "shared-resume"), &spec, false)
	if got := gitLine(source, "rev-parse", baseline); got != foreign {
		t.Fatalf("baseline = %s, want %s", got, foreign)
	}
	if got := gitLine(source, "ls-files", "--stage"); got != index {
		t.Fatalf("index = %s, want %s", got, index)
	}
	if body := checkpointReadFile(t, filepath.Join(source, "README.md")); string(body) != "unstaged live work\n" {
		t.Fatalf("README.md = %q", body)
	}
}

func TestSessionDeltaWithoutOriginRefsRepairsOnceThenFails(t *testing.T) {
	t.Parallel()
	temp := t.TempDir()
	spec, _ := checkpointFixture(t, temp)
	spec.Repositories[0].Capture = CheckpointRepositoryCapture{Mode: CheckpointRepositoryCaptureSessionDelta}
	git := recordingGitWithFetchFailure()

	_, err := ExportCheckpointWithGit(&spec, git)

	if git.fetches() != 1 {
		t.Fatalf("fetches = %d", git.fetches())
	}
	if err == nil {
		t.Fatal("a repository without origin refs exported")
	}
	for _, expected := range []string{"repository 'app' has no origin refs", "refusing to bundle full history", "repair fetch failed"} {
		if !strings.Contains(err.Error(), expected) {
			t.Fatalf("error = %v", err)
		}
	}
}

func TestRemoteWorkspaceCaptureUsesImmutableMarkerBaseAfterOriginMoves(t *testing.T) {
	t.Parallel()
	temp := t.TempDir()
	spec, _ := checkpointFixture(t, temp)
	repository := filepath.Join(spec.WorkspaceRoot, "app")
	base := gitLine(repository, "rev-parse", "HEAD")
	gitLine(repository, "switch", "-q", "-c", "mj/remote-session")
	gitLine(repository, "config", "--local", "mj.remoteWorkspace", "true")
	gitLine(repository, "config", "--local", "mj.baseCommit", base)
	pushURL := "https://push.example.test/repo.git"
	gitLine(repository, "config", "--local", "--add", "remote.origin.pushurl", pushURL)
	checkpointWriteFile(t, filepath.Join(repository, "session.txt"), []byte("published session\n"))
	gitLine(repository, "add", "session.txt")
	gitLine(repository, "commit", "-qm", "session work")
	head := gitLine(repository, "rev-parse", "HEAD")
	// Make origin-tracking history appear current. A managed checkpoint must
	// still carry the commit because it uses mj.baseCommit.
	gitLine(repository, "update-ref", "refs/remotes/origin/main", head)

	spec.Repositories[0].Capture = CheckpointRepositoryCapture{Mode: CheckpointRepositoryCaptureRemoteWorkspace}
	repositories := checkpointMust(collectCheckpointRepositories(spec.WorkspaceRoot, spec.Repositories, SystemGit{}, temp))(t)
	snapshot := repositories[0]
	if !snapshot.Metadata.RemoteWorkspace || snapshot.Metadata.BaseCommit != base || snapshot.Metadata.HeadCommit != head ||
		!slices.Equal(snapshot.Metadata.PushURLs, []string{pushURL}) {
		t.Fatalf("metadata = %+v", snapshot.Metadata)
	}
	if size := checkpointMust(repositoryPayloadSize(snapshot.CommittedBundle))(t); size == 0 {
		t.Fatal("the session commit was not bundled")
	}
}

func TestInvalidCanonicalSessionIsRejectedBeforeRepositoryRepair(t *testing.T) {
	t.Parallel()
	temp := t.TempDir()
	spec, _ := checkpointFixture(t, temp)
	spec.Repositories[0].Capture = CheckpointRepositoryCapture{Mode: CheckpointRepositoryCaptureSessionDelta}
	spec.CanonicalSession.Session.Execution = core.CanonicalExecutionState{State: core.CanonicalExecutionStateRunning, StartedAtMs: 3}
	git := recordingGitWithFetchFailure()

	_, err := ExportCheckpointWithGit(&spec, git)

	if err == nil || !strings.Contains(err.Error(), "not idle at the checkpoint barrier") {
		t.Fatalf("error = %v", err)
	}
	if git.fetches() != 0 {
		t.Fatalf("fetches = %d", git.fetches())
	}
	if checkpointExists(spec.OutputPath) {
		t.Fatal("a refused export left an archive")
	}
}

func TestSessionDeltaExportSucceedsWhenTheRepairFetchRestoresOriginRefs(t *testing.T) {
	t.Parallel()
	temp := t.TempDir()
	spec, _ := checkpointFixture(t, temp)
	spec.Repositories[0].Capture = CheckpointRepositoryCapture{Mode: CheckpointRepositoryCaptureSessionDelta}
	repository := filepath.Join(spec.WorkspaceRoot, "app")
	origin := filepath.Join(temp, "origin.git")
	gitLine(spec.WorkspaceRoot, "clone", "-q", "--bare", "app", origin)
	gitLine(repository, "remote", "set-url", "origin", origin)
	checkpointWriteFile(t, filepath.Join(repository, "later.txt"), []byte("later"))
	gitLine(repository, "add", ".")
	gitLine(repository, "commit", "-qm", "later")
	gitRunner := recordingGitForwarding()

	checkpointMust(ExportCheckpointWithGit(&spec, gitRunner))(t)

	if gitRunner.fetches() != 1 {
		t.Fatalf("fetches = %d", gitRunner.fetches())
	}
	archive := checkpointMust(ReadArchiveVerified(spec.OutputPath))(t)
	if base := archive.Manifest.Repositories[0].Metadata.BaseCommit; base != "" {
		t.Fatalf("base = %q", base)
	}
	if bundle := checkpointMust(archive.PayloadByRole(&core.PayloadRole{Kind: core.PayloadRoleGitBundle, RepositoryID: "app"}))(t); len(bundle) == 0 {
		t.Fatal("the session commit was not bundled")
	}
}

func TestRawProjectWithoutGitMetadataFailsCheckpointExport(t *testing.T) {
	t.Parallel()
	temp := t.TempDir()
	spec, _ := checkpointFixture(t, temp)
	spec.Repositories[0].Capture = CheckpointRepositoryCapture{Mode: CheckpointRepositoryCaptureMetadataOnly}
	checkpointNoError(t, os.RemoveAll(filepath.Join(spec.WorkspaceRoot, "app/.git")))

	_, err := ExportCheckpoint(&spec)

	if err == nil || !strings.Contains(err.Error(), "repository has no valid Git HEAD") {
		t.Fatalf("error = %v", err)
	}
}

// Hard-won: bd5c08f6: a slow export gave no phase timing in daemon logs.
func TestCheckpointWireRequiresTheNewCaptureModeAndRejectsLegacyFields(t *testing.T) {
	t.Parallel()
	var legacy CheckpointRepositorySpec
	if err := json.Unmarshal([]byte(`{"id":"app","relative_destination":"app","base_commit":"HEAD"}`), &legacy); err == nil {
		t.Fatal("a legacy repository spec decoded")
	}

	var repository CheckpointRepositorySpec
	checkpointNoError(t, json.Unmarshal([]byte(`{
		"id": "app",
		"relative_destination": "app",
		"capture": { "mode": "delta_from", "base_commit": "HEAD" },
		"origin_override": null
	}`), &repository))
	if !repository.Capture.Equal(CheckpointRepositoryCapture{Mode: CheckpointRepositoryCaptureDeltaFrom, BaseCommit: "HEAD"}) {
		t.Fatalf("capture = %+v", repository.Capture)
	}

	var mixed CheckpointRepositorySpec
	if err := json.Unmarshal([]byte(`{
		"id": "app",
		"relative_destination": "app",
		"capture": { "mode": "session_delta" },
		"origin_override": null,
		"session_delta": true
	}`), &mixed); err == nil {
		t.Fatal("a spec with a legacy field decoded")
	}

	restore := map[string]any{
		"archive_path":           "/relay/checkpoint.hel.zip",
		"workspace_root":         "/workspace",
		"relay_root":             "/relay",
		"harness_home":           "/harness",
		"restore_repositories":   true,
		"restore_native":         true,
		"discard_queued_prompts": false,
	}
	decodeRestore := func(value map[string]any) (CheckpointRestoreSpec, error) {
		var spec CheckpointRestoreSpec
		err := json.Unmarshal(checkpointMust(json.Marshal(value))(t), &spec)
		return spec, err
	}
	decoded := checkpointMust(decodeRestore(restore))(t)
	if decoded.QueuePolicy != QueueRestorePolicyRestore {
		t.Fatalf("queue policy = %s", decoded.QueuePolicy)
	}
	legacyDiscard := cloneJSONObject(restore)
	legacyDiscard["discard_queued_prompts"] = true
	if spec := checkpointMust(decodeRestore(legacyDiscard))(t); spec.QueuePolicy != QueueRestorePolicyDiscard {
		t.Fatalf("queue policy = %s", spec.QueuePolicy)
	}
	deferred := decoded
	deferred.ReportRoot = nil
	deferred.QueuePolicy = QueueRestorePolicyDefer
	var roundTripped CheckpointRestoreSpec
	checkpointNoError(t, json.Unmarshal(checkpointMust(json.Marshal(deferred))(t), &roundTripped))
	if !reflect.DeepEqual(roundTripped, deferred) {
		t.Fatalf("round trip = %+v, want %+v", roundTripped, deferred)
	}
	missingFlag := cloneJSONObject(restore)
	delete(missingFlag, "discard_queued_prompts")
	if _, err := decodeRestore(missingFlag); err == nil {
		t.Fatal("a restore spec without a queue policy decoded")
	}
	retiredRoot := cloneJSONObject(restore)
	retiredRoot["worker_root"] = "/legacy"
	if _, err := decodeRestore(retiredRoot); err == nil {
		t.Fatal("a restore spec with the retired worker root decoded")
	}
}

func TestCheckpointRestoreSpecPreviousDirectoryHandoff(t *testing.T) {
	t.Parallel()
	staged := CheckpointRestoreSpec{
		QueuePolicy:      QueueRestorePolicyRestore,
		WorkspaceRoot:    "/primary",
		DirectoryHandoff: &core.ResumeDirectoryLaunch{OperationID: "primary-op"},
		Previous: &ParentDirectoryReceipt{
			WorkspaceRoot:    "/previous",
			DirectoryHandoff: &core.ResumeDirectoryLaunch{OperationID: "previous-op"},
		},
	}
	var spec CheckpointRestoreSpec
	checkpointNoError(t, json.Unmarshal(checkpointMust(core.SerdeJSON(staged))(t), &spec))
	if got := spec.DirectoryHandoffFor("/primary"); got == nil || got.OperationID != "primary-op" {
		t.Fatalf("primary handoff = %+v, want primary-op", got)
	}
	if got := spec.DirectoryHandoffFor("/previous"); got == nil || got.OperationID != "previous-op" {
		t.Fatalf("previous handoff = %+v, want previous-op", got)
	}
	if got := spec.DirectoryHandoffFor("/elsewhere"); got != nil {
		t.Fatalf("unmatched handoff = %+v, want nil", got)
	}
	spec.WorkspaceRoot = "/previous"
	if got := spec.DirectoryHandoffFor("/previous"); got == nil || got.OperationID != "primary-op" {
		t.Fatalf("shared-root handoff = %+v, want primary-op", got)
	}
}

// cloneJSONObject copies a JSON object built in a test.
func cloneJSONObject(value map[string]any) map[string]any {
	clone := make(map[string]any, len(value))
	for key, member := range value {
		clone[key] = member
	}
	return clone
}

func TestCheckpointExportWireUsesRelayRootAndRejectsRetiredWorkerRoot(t *testing.T) {
	t.Parallel()
	temp := t.TempDir()
	spec, _ := checkpointFixture(t, temp)
	var value map[string]json.RawMessage
	checkpointNoError(t, json.Unmarshal(checkpointMust(json.Marshal(spec))(t), &value))
	if string(value["protocol_version"]) != strconv.Itoa(int(CheckpointExportProtocolVersion)) {
		t.Fatalf("protocol version = %s", value["protocol_version"])
	}
	if _, ok := value["relay_root"]; !ok {
		t.Fatal("the spec has no relay_root")
	}
	if _, ok := value["worker_root"]; ok {
		t.Fatal("the spec has a worker_root")
	}

	unversioned := make(map[string]json.RawMessage, len(value))
	for key, member := range value {
		unversioned[key] = member
	}
	delete(unversioned, "protocol_version")
	var decoded CheckpointExportSpec
	if err := json.Unmarshal(checkpointMust(json.Marshal(unversioned))(t), &decoded); err == nil {
		t.Fatal("an unversioned spec decoded")
	}

	value["worker_root"] = json.RawMessage(`"/legacy"`)
	if err := json.Unmarshal(checkpointMust(json.Marshal(value))(t), &decoded); err == nil {
		t.Fatal("a spec with the retired worker root decoded")
	}
}

func TestCheckpointExportRejectsAnUnsupportedProtocolBeforeInterpretingPaths(t *testing.T) {
	t.Parallel()
	temp := t.TempDir()
	spec, _ := checkpointFixture(t, temp)
	spec.ProtocolVersion = CheckpointExportProtocolVersion + 1
	spec.RelayRoot = "relative/worker"

	_, err := ExportCheckpoint(&spec)

	if err == nil || err.Error() != "unsupported checkpoint export protocol version 3; worker supports 2" {
		t.Fatalf("error = %v", err)
	}
}

// checkpointSameJSON compares two values as their JSON, which is how Rust's
// derived equality of these serde types reads after a round trip.
func checkpointSameJSON(t testing.TB, left, right any) bool {
	t.Helper()
	return bytes.Equal(checkpointMust(checkpointMarshal(left))(t), checkpointMust(checkpointMarshal(right))(t))
}

// Hard-won: suspending before the first prompt lost the pending harness handoff.
func TestCheckpointRoundTripsTheLatchedMaterializedSession(t *testing.T) {
	t.Parallel()
	temp := t.TempDir()
	spec, _ := checkpointFixture(t, temp)
	spec.CanonicalSession.EventFrontier = 9
	spec.CanonicalSession.Transcript[0].Position = 7
	pending := strings.Repeat("hidden note: 支持\n", 5_000)
	spec.CanonicalSession.PendingPromptContext = &pending

	target := checkpointMust(ExportCheckpoint(&spec))(t)
	if target.EventFrontier != 9 {
		t.Fatalf("event frontier = %d", target.EventFrontier)
	}
	session := checkpointMust(ReadCheckpointSession(spec.OutputPath))(t)
	if !checkpointSameJSON(t, session, spec.CanonicalSession) {
		t.Fatalf("session = %+v", session)
	}
	verified := checkpointMust(ReadArchiveVerified(spec.OutputPath))(t)
	if verified.Manifest.SchemaVersion != core.ArchiveSchemaVersionPromptContext {
		t.Fatalf("schema = %d", verified.Manifest.SchemaVersion)
	}
	for _, restore := range []struct {
		native bool
		policy QueueRestorePolicy
		name   string
	}{
		{true, QueueRestorePolicyRestore, "Restore"},
		{true, QueueRestorePolicyDiscard, "Discard"},
		{true, QueueRestorePolicyDefer, "Defer"},
		{false, QueueRestorePolicyRestore, "Restore"},
		{false, QueueRestorePolicyDiscard, "Discard"},
		{false, QueueRestorePolicyDefer, "Defer"},
	} {
		relayRoot := filepath.Join(temp, fmt.Sprintf("context-relay-%t-%s", restore.native, restore.name))
		checkpointNoError(t, RestoreCheckpoint(&CheckpointRestoreSpec{
			ReportRoot:            nil,
			ArchivePath:           spec.OutputPath,
			WorkspaceRoot:         spec.WorkspaceRoot,
			RelayRoot:             relayRoot,
			HarnessHome:           filepath.Join(temp, fmt.Sprintf("context-harness-%t-%s", restore.native, restore.name)),
			RestoreRepositories:   false,
			RestoreNative:         restore.native,
			QueuePolicy:           restore.policy,
			PrimaryRepositoryRoot: nil,
		}, SystemGit{}))
		seed := restoredSeed(t, relayRoot)
		if seed.PendingPromptContext == nil || *seed.PendingPromptContext != pending {
			t.Fatalf("%t %s: the seed lost the pending prompt context", restore.native, restore.name)
		}
		if got, want := len(seed.QueuedPrompts) == 0, restore.policy != QueueRestorePolicyRestore; got != want {
			t.Fatalf("%t %s: queued prompts %d", restore.native, restore.name, len(seed.QueuedPrompts))
		}
	}
}

func restoreInto(t testing.TB, temp string, spec *CheckpointExportSpec, discardQueuedPrompts bool) string {
	t.Helper()
	relayRoot := filepath.Join(temp, "restored-relay-"+strconv.FormatBool(discardQueuedPrompts))
	policy := QueueRestorePolicyRestore
	if discardQueuedPrompts {
		policy = QueueRestorePolicyDiscard
	}
	checkpointNoError(t, RestoreCheckpoint(&CheckpointRestoreSpec{
		ArchivePath:         spec.OutputPath,
		WorkspaceRoot:       spec.WorkspaceRoot,
		RelayRoot:           relayRoot,
		HarnessHome:         filepath.Join(temp, "restored-harness"),
		RestoreRepositories: false,
		RestoreNative:       false,
		QueuePolicy:         policy,
	}, SystemGit{}))
	return relayRoot
}

func restoredSeed(t testing.TB, relayRoot string) core.RestoredRelaySeed {
	t.Helper()
	var seed core.RestoredRelaySeed
	checkpointNoError(t, json.Unmarshal(checkpointReadFile(t, core.RestoredRelaySeedPath(relayRoot)), &seed))
	return seed
}

// I1-6: a same-harness resume kept the conversation but not the model the
// session had selected, because the relay seed carried no configuration.
// Hard-won: a78a57a9: native resume silently replaced the accepted Claude model and effort with harness defaults.
func TestANativeRestoreSeedsTheAcceptedModelAndEffortAndATextHandoffDoesNot(t *testing.T) {
	t.Parallel()
	temp := t.TempDir()
	spec, _ := checkpointFixture(t, temp)
	spec.CanonicalSession.Session.Configuration.Values = map[string]any{
		"model":  "opus[1m]",
		"effort": "high",
		"mode":   "plan",
	}
	checkpointMust(ExportCheckpoint(&spec))(t)

	seedFor := func(restoreNative bool) map[string]string {
		relayRoot := filepath.Join(temp, "seeded-relay-"+strconv.FormatBool(restoreNative))
		checkpointNoError(t, RestoreCheckpoint(&CheckpointRestoreSpec{
			ArchivePath:         spec.OutputPath,
			WorkspaceRoot:       spec.WorkspaceRoot,
			RelayRoot:           relayRoot,
			HarnessHome:         filepath.Join(temp, "seeded-harness-"+strconv.FormatBool(restoreNative)),
			RestoreRepositories: false,
			RestoreNative:       restoreNative,
			QueuePolicy:         QueueRestorePolicyRestore,
		}, SystemGit{}))
		return restoredSeed(t, relayRoot).AcceptedConfig
	}

	if accepted := seedFor(true); !reflect.DeepEqual(accepted, map[string]string{"effort": "high", "model": "opus[1m]"}) {
		t.Fatalf("accepted = %v", accepted)
	}
	if accepted := seedFor(false); len(accepted) != 0 {
		t.Fatalf("a text handoff seeded %v", accepted)
	}
}

// X-6: the projection stores each selector under the harness's own option
// id. Codex's effort option is `reasoning_effort`, so a seed that read only
// the key `effort` lost the effort across suspend and resume while the model
// (id `model`) survived.
// Hard-won: 0b5375dc: Codex resume read only the generic effort key and lost its reasoning_effort selection.
func TestANativeRestoreSeedsEffortStoredUnderTheHarnessOptionID(t *testing.T) {
	t.Parallel()
	temp := t.TempDir()
	spec, _ := checkpointFixture(t, temp)
	spec.CanonicalSession.Session.Configuration.Values = map[string]any{
		"model":            "gpt-5.6-luna",
		"reasoning_effort": "low",
	}
	checkpointMust(ExportCheckpoint(&spec))(t)
	relayRoot := filepath.Join(temp, "option-id-relay")
	checkpointNoError(t, RestoreCheckpoint(&CheckpointRestoreSpec{
		ArchivePath:         spec.OutputPath,
		WorkspaceRoot:       spec.WorkspaceRoot,
		RelayRoot:           relayRoot,
		HarnessHome:         filepath.Join(temp, "option-id-harness"),
		RestoreRepositories: false,
		RestoreNative:       true,
		QueuePolicy:         QueueRestorePolicyRestore,
	}, SystemGit{}))
	if accepted := restoredSeed(t, relayRoot).AcceptedConfig; !reflect.DeepEqual(accepted, map[string]string{"effort": "low", "model": "gpt-5.6-luna"}) {
		t.Fatalf("accepted = %v", accepted)
	}
}

// I2-7: an archive carries no relay journal, so the worker restored from a
// session suspended before any prompt could not tell its native session was
// never used, and refused to replace it when the harness had no record of
// it. The seed now says whether the native session the restore continues
// ever received a prompt. `/clear` starts a new native session, so only the
// conversation after the newest context boundary counts.
// Hard-won: 0bb9439b: a never-prompted Codex thread was marked used and refused on resume.
func TestANativeRestoreSaysWhetherTheContinuedSessionEverReceivedAPrompt(t *testing.T) {
	t.Parallel()
	temp := t.TempDir()
	base, _ := checkpointFixture(t, temp)
	boundary := core.CanonicalTranscriptItem{
		StableID:        core.ContextBoundaryPrefix + "clear-1",
		Position:        2,
		CreatedAtMs:     2,
		LastChangedAtMs: 2,
		Body:            core.CanonicalTranscriptBodySystem{Text: "Context cleared — a new conversation starts here."},
	}
	unusedAfterRestore := func(name string, transcript []core.CanonicalTranscriptItem, restoreNative bool) bool {
		spec := base
		spec.CanonicalSession.Transcript = transcript
		spec.CanonicalSession.EventFrontier = 2
		spec.OutputPath = filepath.Join(spec.RelayRoot, name+".hel.zip")
		checkpointMust(ExportCheckpoint(&spec))(t)
		relayRoot := filepath.Join(temp, "relay-"+name)
		checkpointNoError(t, RestoreCheckpoint(&CheckpointRestoreSpec{
			ArchivePath:         spec.OutputPath,
			WorkspaceRoot:       spec.WorkspaceRoot,
			RelayRoot:           relayRoot,
			HarnessHome:         filepath.Join(temp, "harness-"+name),
			RestoreRepositories: false,
			RestoreNative:       restoreNative,
			QueuePolicy:         QueueRestorePolicyRestore,
		}, SystemGit{}))
		return restoredSeed(t, relayRoot).NativeSessionUnused
	}
	// Hard-won: 806b123: an adopted used conversation looked unused without its old transcript.
	adoption := core.CanonicalTranscriptItem{
		StableID:        core.AdoptionHistoryUnavailableItemID,
		Position:        1,
		CreatedAtMs:     1,
		LastChangedAtMs: 1,
		Body:            core.CanonicalTranscriptBodySystem{Text: "Earlier transcript unavailable"},
	}
	if unusedAfterRestore("adopted", []core.CanonicalTranscriptItem{adoption}, true) {
		t.Fatal("an adopted conversation looked unused")
	}
	if !unusedAfterRestore("adopted-cleared", []core.CanonicalTranscriptItem{adoption, boundary}, true) {
		t.Fatal("a cleared adopted conversation looked used")
	}
	prompt := base.CanonicalSession.Transcript[0]

	if !unusedAfterRestore("never-prompted", []core.CanonicalTranscriptItem{}, true) {
		t.Fatal("a never-prompted session looked used")
	}
	if unusedAfterRestore("prompted", []core.CanonicalTranscriptItem{prompt}, true) {
		t.Fatal("a prompted session keeps its imported identity protected")
	}
	if !unusedAfterRestore("cleared", []core.CanonicalTranscriptItem{prompt, boundary}, true) {
		t.Fatal("a cleared session looked used")
	}
	if unusedAfterRestore("text-handoff", []core.CanonicalTranscriptItem{}, false) {
		t.Fatal("a restore that does not continue the native session says nothing about it")
	}
	missingNative := base
	missingNative.CanonicalSession.Transcript = []core.CanonicalTranscriptItem{adoption}
	checkpointNoError(t, os.Remove(filepath.Join(missingNative.HarnessHome, "sessions/2026/08/09/rollout-"+checkpointTestNative+".jsonl")))
	if _, err := ExportCheckpoint(&missingNative); err == nil || !strings.Contains(err.Error(), "no session artifacts found") {
		t.Fatalf("error = %v", err)
	}
}

func TestRestoreSeedsTheRelayFrontierAndCanDiscardQueuedPrompts(t *testing.T) {
	t.Parallel()
	temp := t.TempDir()
	spec, _ := checkpointFixture(t, temp)
	message := "connection lost"
	steering := core.CanonicalUncertainSteering{
		CommandID:      "steer-first",
		ActivePromptID: "prompt-first",
		QueuedPromptID: spec.CanonicalSession.QueuedPrompts[0].CommandID,
		Message:        &message,
	}
	spec.CanonicalSession.UncertainSteering = &steering
	spec.CanonicalSession.Mailbox = &core.CanonicalMailbox{
		QuotaInput: core.CanonicalQuotaInput{
			Pending: []json.RawMessage{json.RawMessage(`{"type":"text","text":"retained"}`)},
		},
	}
	checkpointMust(ExportCheckpoint(&spec))(t)

	if version := checkpointMust(ReadArchiveVerified(spec.OutputPath))(t).Manifest.SchemaVersion; version != core.ArchiveSchemaVersionUncertainSteering {
		t.Fatalf("schema version = %d, want %d", version, core.ArchiveSchemaVersionUncertainSteering)
	}
	mismatched := filepath.Join(temp, "uncertain-schema-17.zip")
	copyArchiveWithSchema(t, spec.OutputPath, mismatched, core.ArchiveSchemaVersionQuotaInput)
	if _, err := ReadArchiveVerified(mismatched); err == nil || !strings.Contains(err.Error(), "uncertain steering requires archive schema") {
		t.Fatalf("a schema 17 archive with uncertain steering read as %v", err)
	}
	legacy := spec.CanonicalSession
	legacy.UncertainSteering = nil
	missing := filepath.Join(temp, "uncertain-missing.zip")
	copyArchiveWithCanonicalSession(t, spec.OutputPath, missing, &legacy)
	if _, err := ReadArchiveVerified(missing); err == nil || !strings.Contains(err.Error(), "requires uncertain steering") {
		t.Fatalf("a schema 18 archive without uncertain steering read as %v", err)
	}
	legacyArchive := filepath.Join(temp, "legacy-17.zip")
	copyArchiveWithSchema(t, missing, legacyArchive, core.ArchiveSchemaVersionQuotaInput)
	legacyRoot := filepath.Join(temp, "legacy-relay")
	checkpointNoError(t, RestoreCheckpoint(&CheckpointRestoreSpec{
		ArchivePath:         legacyArchive,
		WorkspaceRoot:       spec.WorkspaceRoot,
		RelayRoot:           legacyRoot,
		HarnessHome:         filepath.Join(temp, "legacy-harness"),
		RestoreRepositories: false,
		RestoreNative:       false,
		QueuePolicy:         QueueRestorePolicyRestore,
	}, SystemGit{}))
	if seed := restoredSeed(t, legacyRoot); seed.UncertainSteering != nil {
		t.Fatalf("a legacy archive restored uncertain steering: %+v", seed.UncertainSteering)
	}

	kept := restoredSeed(t, restoreInto(t, temp, &spec, false))
	if kept.EventFrontier != spec.CanonicalSession.EventFrontier || kept.EventFrontierDigest != spec.CanonicalSession.EventFrontierDigest {
		t.Fatalf("seed = %+v", kept)
	}
	if !checkpointSameJSON(t, kept.QueuedPrompts, spec.CanonicalSession.QueuedPrompts) {
		t.Fatalf("queued prompts = %+v", kept.QueuedPrompts)
	}

	if !checkpointSameJSON(t, kept.UncertainSteering, &steering) {
		t.Fatalf("uncertain steering = %+v, want %+v", kept.UncertainSteering, steering)
	}
	deferred := checkpointMust(RelaySeedForRestore(&spec.CanonicalSession, core.HarnessKindCodex, true, QueueRestorePolicyDefer))(t)
	if !checkpointSameJSON(t, deferred.UncertainSteering, &steering) {
		t.Fatalf("deferred uncertain steering = %+v, want %+v", deferred.UncertainSteering, steering)
	}
	if len(deferred.QueuedPrompts) != 1 {
		t.Fatalf("deferred queue = %+v", deferred.QueuedPrompts)
	}

	relayRoot := restoreInto(t, temp, &spec, true)
	discarded := restoredSeed(t, relayRoot)
	if discarded.EventFrontier != spec.CanonicalSession.EventFrontier {
		t.Fatalf("event frontier = %d", discarded.EventFrontier)
	}
	if len(discarded.QueuedPrompts) != 0 {
		t.Fatalf("queued prompts = %+v", discarded.QueuedPrompts)
	}
	if discarded.UncertainSteering != nil {
		t.Fatalf("a discarded restore kept uncertain steering: %+v", discarded.UncertainSteering)
	}
	if checkpointExists(filepath.Join(relayRoot, "events.jsonl")) {
		t.Fatal("the restore wrote a relay event log")
	}
}

func TestRestoreTreatsDatabaseArtifactsAsExistingRelayState(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if missing, err := parentRelayMissing(root); err != nil || !missing {
		t.Fatalf("an empty root has no relay: %v, %v", missing, err)
	}
	for _, artifact := range core.RelayRootDurableArtifacts {
		path := filepath.Join(root, artifact)
		checkpointWriteFile(t, path, []byte("state"))
		if missing, err := parentRelayMissing(root); err != nil || missing {
			t.Fatalf("%s: missing = %v, %v", artifact, missing, err)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	checkpointWriteFile(t, filepath.Join(root, core.RestoredRelaySeedFile), []byte("seed"))
	if missing, err := parentRelayMissing(root); err != nil || !missing {
		t.Fatalf("a seed is not relay state: %v, %v", missing, err)
	}
}

// Hard-won: 337bc5e review: an interrupted missing-only write became permanent truncated history.
func TestFailedRecoveryWriteNeverPublishesAPartialFileAndRetryKeepsConcurrentWork(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	destination := filepath.Join(directory, "native-history")
	data := bytes.Repeat([]byte("n"), 128*1024)
	if _, err := publishMissingPrivateFile(destination, 0o600, func(file *os.File) error {
		if _, err := file.Write(data[:70*1024]); err != nil {
			return err
		}
		return errors.New("injected write failure")
	}); err == nil {
		t.Fatal("a failed write published")
	}
	if checkpointExists(destination) {
		t.Fatal("a failed write left a partial file")
	}
	published := checkpointMust(publishMissingPrivateFile(destination, 0o600, func(file *os.File) error {
		_, err := file.Write(data)
		return err
	}))(t)
	if !published {
		t.Fatal("a complete write was not published")
	}
	if body := checkpointReadFile(t, destination); !bytes.Equal(body, data) {
		t.Fatal("the published file differs from what was written")
	}
	checkpointNoError(t, os.Remove(destination))
	published = checkpointMust(publishMissingPrivateFile(destination, 0o600, func(file *os.File) error {
		if _, err := file.Write(data); err != nil {
			return err
		}
		return os.WriteFile(destination, []byte("concurrent native work"), 0o644)
	}))(t)
	if published {
		t.Fatal("the recovery replaced concurrent work")
	}
	if body := checkpointReadFile(t, destination); string(body) != "concurrent native work" {
		t.Fatalf("destination = %q", body)
	}
}

func TestNativeUseEvidenceOverridesEmptyTranscriptAndContentMatchesDetectsChange(t *testing.T) {
	t.Parallel()
	lastActivity := int64(10)
	baseEmpty := core.CanonicalSessionSnapshot{
		EventFrontier:       2,
		EventFrontierDigest: strings.Repeat("a", 64),
		Session: core.CanonicalSessionState{
			Execution:        core.CanonicalExecutionState{State: core.CanonicalExecutionStateIdle},
			LastActivityAtMs: &lastActivity,
		},
		Transcript:    []core.CanonicalTranscriptItem{},
		QueuedPrompts: []core.CanonicalQueuedPrompt{},
	}

	// Legacy archive (no evidence): an empty transcript falls back to
	// CurrentNativeSessionReceivedPrompt == false.
	legacySeed := checkpointMust(RelaySeedForRestore(&baseEmpty, core.HarnessKindCodex, true, QueueRestorePolicyRestore))(t)
	if !legacySeed.NativeSessionUnused {
		t.Fatal("a legacy empty transcript is not unused")
	}
	if legacySeed.NativeUseEvidence != nil {
		t.Fatalf("evidence = %+v", legacySeed.NativeUseEvidence)
	}

	// Worker-owned Used or Unknown evidence overrides an empty transcript:
	// NativeSessionUnused must be false.
	for _, usage := range []core.NativeSessionUse{core.NativeSessionUseUsed, core.NativeSessionUseUnknown} {
		withEvidence := baseEmpty
		withEvidence.NativeUseEvidence = &core.NativeSessionUseEvidence{
			Version:         1,
			NativeSessionID: "native-1",
			OpenedOrdinal:   ptrTo(uint64(1)),
			Usage:           usage,
		}
		seed := checkpointMust(RelaySeedForRestore(&withEvidence, core.HarnessKindCodex, true, QueueRestorePolicyRestore))(t)
		if seed.NativeSessionUnused {
			t.Fatalf("evidence %s must refuse unexplained replacement even with empty transcript", usage)
		}
		if !reflect.DeepEqual(seed.NativeUseEvidence, withEvidence.NativeUseEvidence) {
			t.Fatalf("seed evidence %+v, want %+v", seed.NativeUseEvidence, withEvidence.NativeUseEvidence)
		}
	}

	// Worker-owned Unused evidence authorizes replacement when native
	// continuity is kept.
	unusedSnapshot := baseEmpty
	unusedSnapshot.NativeUseEvidence = &core.NativeSessionUseEvidence{
		Version:         1,
		NativeSessionID: "native-1",
		OpenedOrdinal:   ptrTo(uint64(1)),
		Usage:           core.NativeSessionUseUnused,
	}
	unusedSeed := checkpointMust(RelaySeedForRestore(&unusedSnapshot, core.HarnessKindCodex, true, QueueRestorePolicyRestore))(t)
	if !unusedSeed.NativeSessionUnused {
		t.Fatal("unused evidence did not authorize replacement")
	}

	// ContentMatches must detect Unused -> Unknown even with an identical
	// transcript.
	unknownSnapshot := unusedSnapshot
	unknownEvidence := *unusedSnapshot.NativeUseEvidence
	unknownEvidence.Usage = core.NativeSessionUseUnknown
	unknownSnapshot.NativeUseEvidence = &unknownEvidence
	if unusedSnapshot.ContentMatches(&unknownSnapshot) {
		t.Fatal("ContentMatches must not mask Unused -> Unknown evidence flip")
	}
}

func TestLiveSyncSqliteStagingKeepsWalAndRemovesCredentials(t *testing.T) {
	t.Parallel()
	temp := t.TempDir()
	home := filepath.Join(temp, "home")
	data := filepath.Join(home, ".data/opencode")
	staging := filepath.Join(temp, "staging")
	checkpointMkdirAll(t, data)
	checkpointMkdirAll(t, staging)
	live := openTestDatabase(t, filepath.Join(data, "opencode.db"))
	defer live.Close()
	execTestDatabase(t, live, "PRAGMA journal_mode=WAL")
	execTestDatabase(t, live, "PRAGMA wal_autocheckpoint=0")
	execTestDatabase(t, live, "CREATE TABLE credential (secret TEXT); INSERT INTO credential VALUES ('secret'); CREATE TABLE session (value TEXT); INSERT INTO session VALUES ('live');")
	selected := checkpointMust(CollectNativeSyncArtifacts(t.Context(), core.HarnessKindOpenCode, home, "session", false, staging))(t)
	if len(selected) != 1 {
		t.Fatalf("selected %d artifacts: %+v", len(selected), selected)
	}
	item := selected[0]
	if !item.Derived {
		t.Fatal("the database is not derived")
	}
	if item.SyncType != core.SyncTypeSqlitePages {
		t.Fatalf("sync type %q", item.SyncType)
	}
	file, ok := item.Artifact.Data.(core.NativeArtifactDataFile)
	if !ok {
		t.Fatal("database must be staged to disk")
	}
	path := string(file)
	if !checkpointPathStartsWith(path, staging) {
		t.Fatalf("%s is outside %s", path, staging)
	}
	copied := openTestDatabase(t, path)
	defer copied.Close()
	var session string
	checkpointNoError(t, copied.QueryRow("SELECT value FROM session").Scan(&session))
	var credentials int64
	checkpointNoError(t, copied.QueryRow("SELECT count(*) FROM credential").Scan(&credentials))
	if session != "live" {
		t.Fatalf("session value %q", session)
	}
	if credentials != 0 {
		t.Fatalf("%d credentials were kept", credentials)
	}
}

func TestMirrorArchiveRestoresGitAndNativeToFreshWorkspace(t *testing.T) {
	t.Parallel()
	temp := t.TempDir()
	spec, _ := checkpointFixture(t, temp)
	checkout := filepath.Join(spec.WorkspaceRoot, "app")
	origin := filepath.Join(temp, "origin.git")
	checkpointMkdirAll(t, origin)
	git(origin, "init", "--bare")
	git(checkout, "remote", "set-url", "origin", origin)
	git(checkout, "push", "origin", "HEAD:master")
	checkpointWriteFile(t, filepath.Join(checkout, "new"), []byte("committed"))
	git(checkout, "add", "new")
	git(checkout, "commit", "-m", "new")
	expected := gitLine(checkout, "rev-parse", "HEAD")
	checkpointWriteFile(t, filepath.Join(checkout, "new"), []byte("tracked edit"))
	checkpointMust(ExportCheckpoint(&spec))(t)
	manifest := checkpointMust(ReadCheckpointManifest(spec.OutputPath))(t)
	repository := manifest.Repositories[0].Metadata
	destinationID := repository.ID
	repository.ID = "host-checkout"
	mirrorDir := filepath.Join(temp, "mirror")
	checkpointMkdirAll(t, mirrorDir)
	snapshot := checkpointMust(CaptureLiveWorkspaceSnapshot(SystemGit{}, checkout, filepath.Join(mirrorDir, "pack"), nil, nil))(t)
	if snapshot.Pack != nil {
		checkpointWriteFile(t, filepath.Join(mirrorDir, "pack"), checkpointReadFile(t, *snapshot.Pack))
	}
	encodedMetadata := checkpointMust(core.SerdeJSON(snapshot.Metadata))(t)
	checkpointWriteFile(t, filepath.Join(mirrorDir, "metadata"), encodedMetadata)
	checkpointWriteFile(t, filepath.Join(mirrorDir, "checkout"), []byte(`{"checkout_subdirectory":null}`))
	checkpointWriteFile(t, filepath.Join(mirrorDir, "native"), []byte("native\npartial"))
	files := []ManifestFile{}
	add := func(name, storage string, kind core.SyncType) {
		contents := checkpointReadFile(t, filepath.Join(mirrorDir, storage))
		sum := sha256.Sum256(contents)
		hash := core.LowerHex(sum[:])
		file := ManifestFile{
			Path:        name,
			SyncType:    kind,
			Inode:       nil,
			Storage:     storage,
			Len:         uint64(len(contents)),
			Sha256:      nil,
			ChunkHashes: []string{},
			TailSha256:  nil,
			PageSize:    nil,
			PageHashes:  []string{},
			Patches:     []SqlitePatch{},
		}
		if kind == core.SyncTypeWholeFile {
			file.Sha256 = &hash
		}
		if kind == core.SyncTypeAppendLog {
			file.ChunkHashes = []string{hash}
		}
		files = append(files, file)
	}
	add("git/metadata.json", "metadata", core.SyncTypeWholeFile)
	add("git/checkout.json", "checkout", core.SyncTypeWholeFile)
	if snapshot.Pack != nil {
		add("git/pack", "pack", core.SyncTypeWholeFile)
	}
	add("native/sessions/2026/08/09/rollout-"+checkpointTestNative+".jsonl", "native", core.SyncTypeAppendLog)
	hostCheckout := "host-checkout"
	mirror := Manifest{
		RepositoriesCovered: []string{},
		PrimaryRepository:   &hostCheckout,
		Files:               files,
		WorkerFieldsOrdinal: 0,
		Trigger:             "test",
		Git:                 core.GitCaptureCaptured{},
		GitOrdinal:          nil,
		GitOrdinals:         map[string]uint64{},
		RetainedCheckouts:   map[string]string{},
		GitCaptureTimes:     nil,
		HistoryOnly:         false,
		GitNotices:          []string{},
	}
	archive := checkpointMust(SynthesizeMirrorArchive(mirrorDir, &mirror, spec.CanonicalSession, spec.Session,
		spec.Target, spec.Bundle, []core.RepositoryMetadata{repository},
		&RepositoryIDMapping{Source: "host-checkout", Destination: destinationID}, temp))(t)
	if got := archive.Manifest.Repositories[0].Metadata.ID; got != destinationID {
		t.Fatalf("synthesized repository ID %q, want %q", got, destinationID)
	}
	checkpointNoError(t, os.RemoveAll(checkout))
	workspace := filepath.Join(temp, "restored")
	checkpointMkdirAll(t, workspace)
	primary := filepath.Join(workspace, "app")
	git(workspace, "clone", "--no-checkout", origin, primary)
	home := filepath.Join(temp, "restored-home")
	checkpointNoError(t, RestoreCheckpoint(&CheckpointRestoreSpec{
		ArchivePath:           archive.Path,
		WorkspaceRoot:         workspace,
		ReportRoot:            nil,
		RelayRoot:             filepath.Join(temp, "restored-relay"),
		HarnessHome:           home,
		RestoreRepositories:   true,
		RestoreNative:         true,
		QueuePolicy:           QueueRestorePolicyRestore,
		PrimaryRepositoryRoot: &primary,
	}, SystemGit{}))
	if got := gitLine(primary, "rev-parse", "HEAD"); got != expected {
		t.Fatalf("restored HEAD %s, want %s", got, expected)
	}
	if got := checkpointReadFile(t, filepath.Join(primary, "new")); string(got) != "tracked edit" {
		t.Fatalf("restored tracked edit %q", got)
	}
	rollout := checkpointReadFile(t, filepath.Join(home, "sessions/2026/08/09/rollout-"+checkpointTestNative+".jsonl"))
	if string(rollout) != "native\n" {
		t.Fatalf("restored rollout %q", rollout)
	}
}

func TestMultiRepoLiveMirrorArchiveRestoresGitAndNativeToFreshWorkspace(t *testing.T) {
	t.Parallel()
	temp := t.TempDir()
	spec, _ := checkpointFixture(t, temp)
	checkout := filepath.Join(spec.WorkspaceRoot, "app")
	origin := filepath.Join(temp, "origin.git")
	checkpointMkdirAll(t, origin)
	git(origin, "init", "--bare")
	git(checkout, "remote", "set-url", "origin", origin)
	git(checkout, "push", "origin", "HEAD:master")
	checkpointWriteFile(t, filepath.Join(checkout, "new"), []byte("committed"))
	git(checkout, "add", "new")
	git(checkout, "commit", "-m", "new")
	expected := gitLine(checkout, "rev-parse", "HEAD")
	checkpointMust(ExportCheckpoint(&spec))(t)
	manifest := checkpointMust(ReadCheckpointManifest(spec.OutputPath))(t)
	repository := manifest.Repositories[0].Metadata
	secondary := filepath.Join(temp, "secondary")
	git(temp, "clone", origin, secondary)
	git(secondary, "config", "user.name", "Test")
	git(secondary, "config", "user.email", "test@example.com")
	checkpointWriteFile(t, filepath.Join(secondary, "other"), []byte("second work"))
	git(secondary, "add", "other")
	git(secondary, "commit", "-m", "second")
	secondaryHead := gitLine(secondary, "rev-parse", "HEAD")
	secondRepository := repository
	secondRepository.ID = "second"
	secondRepository.RelativeDestination = "second"
	mirrorDir := filepath.Join(temp, "mirror")
	checkpointMkdirAll(t, mirrorDir)
	snapshot := checkpointMust(CaptureLiveWorkspaceSnapshot(SystemGit{}, checkout, filepath.Join(mirrorDir, "pack"), nil, nil))(t)
	if snapshot.Pack != nil {
		checkpointWriteFile(t, filepath.Join(mirrorDir, "pack"), checkpointReadFile(t, *snapshot.Pack))
	}
	checkpointWriteFile(t, filepath.Join(mirrorDir, "metadata"), checkpointMust(core.SerdeJSON(snapshot.Metadata))(t))
	checkpointWriteFile(t, filepath.Join(mirrorDir, "checkout"), []byte(`{"checkout_subdirectory":null}`))
	secondSnapshot := checkpointMust(CaptureLiveWorkspaceSnapshot(SystemGit{}, secondary, filepath.Join(mirrorDir, "second-pack"), nil, nil))(t)
	if secondSnapshot.Pack != nil {
		checkpointWriteFile(t, filepath.Join(mirrorDir, "second-pack"), checkpointReadFile(t, *secondSnapshot.Pack))
	}
	checkpointWriteFile(t, filepath.Join(mirrorDir, "second-metadata"), checkpointMust(core.SerdeJSON(secondSnapshot.Metadata))(t))
	checkpointWriteFile(t, filepath.Join(mirrorDir, "native"), []byte("native\npartial"))
	files := []ManifestFile{}
	add := func(name, storage string, kind core.SyncType) {
		contents := checkpointReadFile(t, filepath.Join(mirrorDir, storage))
		sum := sha256.Sum256(contents)
		hash := core.LowerHex(sum[:])
		file := ManifestFile{
			Path:        name,
			SyncType:    kind,
			Inode:       nil,
			Storage:     storage,
			Len:         uint64(len(contents)),
			Sha256:      nil,
			ChunkHashes: []string{},
			TailSha256:  nil,
			PageSize:    nil,
			PageHashes:  []string{},
			Patches:     []SqlitePatch{},
		}
		if kind == core.SyncTypeWholeFile {
			file.Sha256 = &hash
		}
		if kind == core.SyncTypeAppendLog {
			file.ChunkHashes = []string{hash}
		}
		files = append(files, file)
	}
	add("git/second/metadata.json", "second-metadata", core.SyncTypeWholeFile)
	add("git/second/checkout.json", "checkout", core.SyncTypeWholeFile)
	if secondSnapshot.Pack != nil {
		add("git/second/pack", "second-pack", core.SyncTypeWholeFile)
	}
	add("git/metadata.json", "metadata", core.SyncTypeWholeFile)
	add("git/checkout.json", "checkout", core.SyncTypeWholeFile)
	if snapshot.Pack != nil {
		add("git/pack", "pack", core.SyncTypeWholeFile)
	}
	add("native/sessions/2026/08/09/rollout-"+checkpointTestNative+".jsonl", "native", core.SyncTypeAppendLog)
	mirror := Manifest{
		RepositoriesCovered: []string{repository.ID, "second"},
		PrimaryRepository:   nil,
		Files:               files,
		WorkerFieldsOrdinal: 0,
		Trigger:             "test",
		Git:                 core.GitCaptureCaptured{},
		GitOrdinal:          nil,
		GitOrdinals:         map[string]uint64{},
		RetainedCheckouts:   map[string]string{},
		GitCaptureTimes:     nil,
		HistoryOnly:         false,
		GitNotices:          []string{},
	}
	archive := checkpointMust(SynthesizeMirrorArchive(mirrorDir, &mirror, spec.CanonicalSession, spec.Session,
		spec.Target, spec.Bundle, []core.RepositoryMetadata{repository, secondRepository}, nil, temp))(t)
	workspace := filepath.Join(temp, "restored")
	checkpointMkdirAll(t, workspace)
	primary := filepath.Join(workspace, "app")
	git(workspace, "clone", "--no-checkout", origin, primary)
	secondTarget := filepath.Join(workspace, "second")
	git(workspace, "clone", "--no-checkout", origin, secondTarget)
	home := filepath.Join(temp, "restored-home")
	checkpointNoError(t, RestoreCheckpoint(&CheckpointRestoreSpec{
		ArchivePath:           archive.Path,
		WorkspaceRoot:         workspace,
		ReportRoot:            nil,
		RelayRoot:             filepath.Join(temp, "restored-relay"),
		HarnessHome:           home,
		RestoreRepositories:   true,
		RestoreNative:         true,
		QueuePolicy:           QueueRestorePolicyRestore,
		PrimaryRepositoryRoot: &primary,
	}, SystemGit{}))
	if got := gitLine(primary, "rev-parse", "HEAD"); got != expected {
		t.Fatalf("restored primary HEAD %s, want %s", got, expected)
	}
	if got := gitLine(secondTarget, "rev-parse", "HEAD"); got != secondaryHead {
		t.Fatalf("restored second HEAD %s, want %s", got, secondaryHead)
	}
	if got := checkpointReadFile(t, filepath.Join(secondTarget, "other")); string(got) != "second work" {
		t.Fatalf("second repository file %q", got)
	}
	rollout := checkpointReadFile(t, filepath.Join(home, "sessions/2026/08/09/rollout-"+checkpointTestNative+".jsonl"))
	if string(rollout) != "native\n" {
		t.Fatalf("restored rollout %q", rollout)
	}
}

// A system line's words travel in the archive under their own schema, so a
// moved conversation reads in the reader's language; an archive without any
// keeps the schema earlier builds read, and one that carries words under an
// older schema is refused instead of being half read.
func TestAnArchiveCarriesASystemLinesWordsUnderItsOwnSchema(t *testing.T) {
	t.Parallel()
	temp := t.TempDir()
	plain, _ := checkpointFixture(t, filepath.Join(temp, "plain"))
	checkpointMust(ExportCheckpoint(&plain))(t)
	if version := checkpointMust(ReadArchiveVerified(plain.OutputPath))(t).Manifest.SchemaVersion; version >= core.ArchiveSchemaVersionNoticeWords {
		t.Fatalf("an archive without words declares schema %d, which earlier builds refuse", version)
	}

	spec, _ := checkpointFixture(t, filepath.Join(temp, "worded"))
	// Uncertain steering makes schema 18 right for everything but the words.
	spec.CanonicalSession.UncertainSteering = &core.CanonicalUncertainSteering{
		CommandID:      "steer-first",
		ActivePromptID: "prompt-first",
		QueuedPromptID: spec.CanonicalSession.QueuedPrompts[0].CommandID,
	}
	words := l10n.Msg("warning: %s", l10n.Msg("Settings"))
	spec.CanonicalSession.Transcript = append(spec.CanonicalSession.Transcript, core.CanonicalTranscriptItem{
		StableID: "system:words",
		Position: 1,
		Body:     core.CanonicalTranscriptBodySystem{Text: words.English(), Words: &words},
	})
	checkpointMust(ExportCheckpoint(&spec))(t)
	archive := checkpointMust(ReadArchiveVerified(spec.OutputPath))(t)
	if archive.Manifest.SchemaVersion != core.ArchiveSchemaVersionNoticeWords {
		t.Fatalf("schema version = %d, want %d", archive.Manifest.SchemaVersion, core.ArchiveSchemaVersionNoticeWords)
	}
	var read *l10n.Message
	for index := range archive.Manifest.Payloads {
		descriptor := &archive.Manifest.Payloads[index]
		if descriptor.Role.Kind != core.PayloadRoleCanonicalSession {
			continue
		}
		var snapshot core.CanonicalSessionSnapshot
		checkpointNoError(t, json.Unmarshal(checkpointMust(archive.Payload(descriptor))(t), &snapshot))
		for _, item := range snapshot.Transcript {
			if system, ok := item.Body.(core.CanonicalTranscriptBodySystem); ok && system.Words != nil {
				read = system.Words
			}
		}
	}
	if read == nil || read.In(l10n.For("fr")) != "avertissement : Paramètres" {
		t.Fatalf("the archived line's words read back as %v", read)
	}
	older := filepath.Join(temp, "words-schema-18.zip")
	copyArchiveWithSchema(t, spec.OutputPath, older, core.ArchiveSchemaVersionUncertainSteering)
	if _, err := ReadArchiveVerified(older); err == nil || !strings.Contains(err.Error(), "words require archive schema") {
		t.Fatalf("a schema 18 archive with a system line's words read as %v", err)
	}
}

// The words of the user's reply to a question travel under a schema of their
// own, because the builds that read a system line's words refuse them. It covers
// an archive that holds both.
func TestAnArchiveCarriesAReplysWordsUnderItsOwnSchema(t *testing.T) {
	t.Parallel()
	temp := t.TempDir()
	spec, _ := checkpointFixture(t, temp)
	line, reply := l10n.Msg("Settings"), l10n.MsgC("question reply", "Skipped")
	spec.CanonicalSession.Transcript = append(spec.CanonicalSession.Transcript, core.CanonicalTranscriptItem{
		StableID: "system:words",
		Position: 1,
		Body:     core.CanonicalTranscriptBodySystem{Text: line.English(), Words: &line},
	}, core.CanonicalTranscriptItem{
		StableID: core.ElicitationReplyItemID(1, "decline"),
		Position: 1,
		Body: core.CanonicalTranscriptBodyUser{
			Content: []json.RawMessage{json.RawMessage(`{"type":"text","text":"Skipped"}`)}, Words: &reply,
		},
	})
	checkpointMust(ExportCheckpoint(&spec))(t)
	archive := checkpointMust(ReadArchiveVerified(spec.OutputPath))(t)
	if archive.Manifest.SchemaVersion != core.ArchiveSchemaVersionReplyWords {
		t.Fatalf("schema version = %d, want %d", archive.Manifest.SchemaVersion, core.ArchiveSchemaVersionReplyWords)
	}
	var read []string
	for index := range archive.Manifest.Payloads {
		descriptor := &archive.Manifest.Payloads[index]
		if descriptor.Role.Kind != core.PayloadRoleCanonicalSession {
			continue
		}
		var snapshot core.CanonicalSessionSnapshot
		checkpointNoError(t, json.Unmarshal(checkpointMust(archive.Payload(descriptor))(t), &snapshot))
		for _, item := range snapshot.Transcript {
			if user, ok := item.Body.(core.CanonicalTranscriptBodyUser); ok && user.Words != nil {
				read = append(read, user.Words.In(l10n.For("fr")))
			}
		}
	}
	if !slices.Equal(read, []string{"Ignoré"}) {
		t.Fatalf("the archived replies' words read back as %q", read)
	}
	older := filepath.Join(temp, "reply-words-schema-19.zip")
	copyArchiveWithSchema(t, spec.OutputPath, older, core.ArchiveSchemaVersionNoticeWords)
	if _, err := ReadArchiveVerified(older); err == nil || !strings.Contains(err.Error(), "a reply's words require archive schema") {
		t.Fatalf("a schema 19 archive with a reply's words read as %v", err)
	}
}

func TestDestinationMemorySpecExcludesLaunchSecrets(t *testing.T) {
	settings := []byte(`{"environment":{"TOKEN":"secret-env"},"mcp_servers":{"server":{"token":"secret-mcp"}},"project_memory":{"root":"/home/user/memory","baseline_root":"/home/user/base","history_socket":"secret-socket"}}`)
	memory, err := DestinationMemoryFromSettings(settings)
	if err != nil {
		t.Fatal(err)
	}
	spec := CheckpointRestoreSpec{DestinationMemory: memory, QueuePolicy: QueueRestorePolicyRestore}
	for _, value := range []any{spec, CheckoutRecoverySpec{Restore: spec}} {
		body, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		for _, forbidden := range []string{"environment", "mcp_servers", "secret-env", "secret-mcp", "secret-socket"} {
			if bytes.Contains(body, []byte(forbidden)) {
				t.Fatalf("spec contains %q: %s", forbidden, body)
			}
		}
		if !bytes.Contains(body, []byte("/home/user/memory")) {
			t.Fatalf("missing destination memory: %s", body)
		}
	}
}

func TestWindowsAttachedMirrorArchiveRestoresWithoutChangingCheckout(t *testing.T) {
	temp := t.TempDir()
	spec, _ := checkpointFixture(t, temp)
	checkpointMust(ExportCheckpoint(&spec))(t)
	manifest := checkpointMust(ReadCheckpointManifest(spec.OutputPath))(t)
	repository := manifest.Repositories[0].Metadata
	repository.ID = "host-checkout"
	repository.RelativeDestination = "checkout"
	repositoryCheckout := filepath.Join(spec.WorkspaceRoot, "app")
	mirrorDir := filepath.Join(temp, "mirror")
	checkpointMkdirAll(t, mirrorDir)
	origin := "https://example.test/repository.git"
	snapshot := checkpointMust(CaptureLiveWorkspaceSnapshot(SystemGit{}, repositoryCheckout, filepath.Join(mirrorDir, "pack"), &origin, nil))(t)
	if snapshot.Pack != nil {
		checkpointWriteFile(t, filepath.Join(mirrorDir, "pack"), checkpointReadFile(t, *snapshot.Pack))
	}
	checkpointWriteFile(t, filepath.Join(mirrorDir, "metadata"), checkpointMust(core.SerdeJSON(snapshot.Metadata))(t))
	checkpointWriteFile(t, filepath.Join(mirrorDir, "checkout"), []byte(`{"checkout_subdirectory":null}`))
	files := []ManifestFile{}
	add := func(name, storage string) {
		contents := checkpointReadFile(t, filepath.Join(mirrorDir, storage))
		sum := sha256.Sum256(contents)
		hash := core.LowerHex(sum[:])
		files = append(files, ManifestFile{Path: name, SyncType: core.SyncTypeWholeFile, Storage: storage, Len: uint64(len(contents)), Sha256: &hash, ChunkHashes: []string{}, PageHashes: []string{}, Patches: []SqlitePatch{}})
	}
	add("git/metadata.json", "metadata")
	add("git/checkout.json", "checkout")
	if snapshot.Pack != nil {
		add("git/pack", "pack")
	}
	primary := "host-checkout"
	mirror := Manifest{PrimaryRepository: &primary, Files: files, Git: core.GitCaptureCaptured{}}
	archive := checkpointMust(SynthesizeMirrorArchive(mirrorDir, &mirror, spec.CanonicalSession, spec.Session,
		spec.Target, spec.Bundle, []core.RepositoryMetadata{repository}, nil, temp))(t)
	defer archive.Close() //nolint:errcheck // test cleanup
	workspace := filepath.Join(temp, "workspace")
	checkpointMkdirAll(t, workspace)
	checkout := repositoryCheckout
	headBefore := gitLine(checkout, "rev-parse", "HEAD")
	statusBefore := gitLine(checkout, "status", "--porcelain")
	checkpointNoError(t, RestoreCheckpoint(&CheckpointRestoreSpec{
		ArchivePath:           archive.Path,
		WorkspaceRoot:         workspace,
		ReportRoot:            nil,
		RelayRoot:             filepath.Join(temp, "relay"),
		HarnessHome:           filepath.Join(temp, "home"),
		RestoreRepositories:   false,
		RestoreNative:         false,
		QueuePolicy:           QueueRestorePolicyRestore,
		PrimaryRepositoryRoot: &checkout,
	}, SystemGit{}))
	if got := gitLine(checkout, "rev-parse", "HEAD"); got != headBefore {
		t.Fatalf("checkout HEAD changed from %s to %s", headBefore, got)
	}
	if got := gitLine(checkout, "status", "--porcelain"); got != statusBefore {
		t.Fatalf("checkout status changed from %q to %q", statusBefore, got)
	}
}

func TestALinkedWorktreeRestoresDetachedWhenItsBranchIsBeingRebasedElsewhere(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		// atTarget puts the rebase in the registration of the worktree being
		// restored, whose directory is then gone; the restore replaces that
		// registration.
		atTarget bool
	}{
		{name: "another worktree", atTarget: false},
		{name: "the registration being replaced", atTarget: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			spec, _ := checkpointFixture(t, t.TempDir())
			repo := filepath.Join(spec.WorkspaceRoot, "app")
			branch := "mj/session"
			lane := LinkedWorktreeSnapshot{Metadata: core.LinkedWorktreeMetadata{Path: ".mj/lanes/a", Branch: &branch}}
			restored := filepath.Join(repo, lane.Metadata.Path)
			holder := filepath.Join(t.TempDir(), "other")
			if test.atTarget {
				holder = restored
			}
			gitLine(repo, "worktree", "add", "-b", branch, holder)
			checkpointWriteFile(t, filepath.Join(holder, "README.md"), []byte("session"))
			gitLine(holder, "-c", "user.name=T", "-c", "user.email=t@example.invalid", "commit", "-am", "session")
			head := gitLine(holder, "rev-parse", "HEAD")
			lane.Metadata.HeadCommit = head
			stopSessionRebaseOnConflict(t, holder)
			headName := filepath.Join(gitLine(holder, "rev-parse", "--path-format=absolute", "--git-dir"), "rebase-merge/head-name")
			if test.atTarget {
				checkpointNoError(t, os.RemoveAll(holder))
			}
			if got, err := os.ReadFile(headName); err != nil || strings.TrimSpace(string(got)) != "refs/heads/"+branch {
				t.Fatalf("rebase-merge/head-name = %q, %v", got, err)
			}
			checkpointNoError(t, forgetMissingLinkedWorktrees(SystemGit{}, repo, nil, []LinkedWorktreeSnapshot{lane}))
			notices := checkpointMust(restoreLinkedWorktrees(SystemGit{}, repo, []LinkedWorktreeSnapshot{lane}))(t)
			if gitLine(restored, "rev-parse", "HEAD") != head {
				t.Fatal("expected the saved commit")
			}
			if test.atTarget {
				if len(notices) != 0 || gitLine(restored, "branch", "--show-current") != branch {
					t.Fatalf("notices = %q, branch = %q", notices, gitLine(restored, "branch", "--show-current"))
				}
				return
			}
			if len(notices) != 1 || !strings.Contains(notices[0], "the branch is checked out in another worktree") || !strings.Contains(notices[0], "detached") {
				t.Fatalf("notices = %q", notices)
			}
			if gitLine(restored, "branch", "--show-current") != "" {
				t.Fatal("expected a detached HEAD")
			}
		})
	}
}

// A branch can be held under another name: through a symbolic ref among the
// branches, by the main checkout as well as by a linked worktree, and by a
// rebase or bisect. Git 2.43's `worktree add` follows a symbolic ref and
// adds a worktree on the branch it names without checking that branch, so
// the restore must see the holder itself (#3433).
func TestALinkedWorktreeRestoresDetachedWhenItsBranchIsHeldUnderAnotherName(t *testing.T) {
	t.Parallel()
	commit := func(repository string) {
		checkpointWriteFile(t, filepath.Join(repository, "README.md"), []byte("session"))
		gitLine(repository, "-c", "user.name=T", "-c", "user.email=t@example.invalid", "commit", "-am", "session")
	}
	for _, test := range []struct {
		name string
		// setup holds a branch in repo, whose main checkout is on base, and
		// returns the saved worktree's branches: a second one is restored
		// after the first in the same pass.
		setup func(t *testing.T, repo, base string) []string
		// attached is the branch each restored worktree is on, "" when it is
		// detached.
		attached []string
	}{
		{name: "main checkout through a symbolic ref", setup: func(t *testing.T, repo, base string) []string {
			gitLine(repo, "symbolic-ref", "refs/heads/lane", "refs/heads/"+base)
			return []string{"lane"}
		}, attached: []string{""}},
		{name: "another worktree through a symbolic ref", setup: func(t *testing.T, repo, base string) []string {
			gitLine(repo, "worktree", "add", "-b", "held", filepath.Join(t.TempDir(), "holder"))
			gitLine(repo, "symbolic-ref", "refs/heads/lane", "refs/heads/held")
			return []string{"lane"}
		}, attached: []string{""}},
		{name: "another worktree on a symbolic ref", setup: func(t *testing.T, repo, base string) []string {
			holder := filepath.Join(t.TempDir(), "holder")
			gitLine(repo, "worktree", "add", "-b", "lane", holder)
			gitLine(repo, "symbolic-ref", "refs/heads/alias", "refs/heads/lane")
			gitLine(holder, "symbolic-ref", "HEAD", "refs/heads/alias")
			return []string{"lane"}
		}, attached: []string{""}},
		{name: "chained symbolic refs", setup: func(t *testing.T, repo, base string) []string {
			gitLine(repo, "symbolic-ref", "refs/heads/middle", "refs/heads/"+base)
			gitLine(repo, "symbolic-ref", "refs/heads/lane", "refs/heads/middle")
			return []string{"lane"}
		}, attached: []string{""}},
		{name: "another worktree rebasing through a symbolic ref", setup: func(t *testing.T, repo, base string) []string {
			holder := filepath.Join(t.TempDir(), "holder")
			gitLine(repo, "worktree", "add", "-b", "held", holder)
			commit(holder)
			stopSessionRebaseOnConflict(t, holder)
			gitLine(repo, "symbolic-ref", "refs/heads/lane", "refs/heads/held")
			return []string{"lane"}
		}, attached: []string{""}},
		{name: "main checkout rebasing through a symbolic ref", setup: func(t *testing.T, repo, base string) []string {
			commit(repo)
			stopSessionRebaseOnConflict(t, repo)
			gitLine(repo, "symbolic-ref", "refs/heads/lane", "refs/heads/"+base)
			return []string{"lane"}
		}, attached: []string{""}},
		{name: "main checkout bisecting through a symbolic ref", setup: func(t *testing.T, repo, base string) []string {
			gitLine(repo, "bisect", "start")
			gitLine(repo, "checkout", "--detach")
			gitLine(repo, "symbolic-ref", "refs/heads/lane", "refs/heads/"+base)
			return []string{"lane"}
		}, attached: []string{""}},
		{name: "a worktree restored earlier in the pass", setup: func(t *testing.T, repo, base string) []string {
			gitLine(repo, "branch", "one")
			gitLine(repo, "symbolic-ref", "refs/heads/lane", "refs/heads/one")
			return []string{"one", "lane"}
		}, attached: []string{"one", ""}},
		// Git adds the worktree on the branch the symbolic ref names.
		{name: "a symbolic ref to a branch no worktree holds", setup: func(t *testing.T, repo, base string) []string {
			gitLine(repo, "branch", "other")
			gitLine(repo, "symbolic-ref", "refs/heads/lane", "refs/heads/other")
			return []string{"lane"}
		}, attached: []string{"other"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			spec, _ := checkpointFixture(t, t.TempDir())
			repo := filepath.Join(spec.WorkspaceRoot, "app")
			base := gitLine(repo, "branch", "--show-current")
			branches := test.setup(t, repo, base)
			var lanes []LinkedWorktreeSnapshot
			for index, branch := range branches {
				lanes = append(lanes, LinkedWorktreeSnapshot{Metadata: core.LinkedWorktreeMetadata{
					Path:       fmt.Sprintf(".mj/lanes/%c", 'a'+index),
					Branch:     &branch,
					HeadCommit: gitLine(repo, "rev-parse", "refs/heads/"+branch),
				}})
			}
			notices := checkpointMust(restoreLinkedWorktrees(SystemGit{}, repo, lanes))(t)
			detached := 0
			for index, lane := range lanes {
				restored := filepath.Join(repo, lane.Metadata.Path)
				if gitLine(restored, "rev-parse", "HEAD") != lane.Metadata.HeadCommit {
					t.Fatalf("%s: expected the saved commit", lane.Metadata.Path)
				}
				if got := gitLine(restored, "branch", "--show-current"); got != test.attached[index] {
					t.Fatalf("%s is on %q, want %q", lane.Metadata.Path, got, test.attached[index])
				}
				if test.attached[index] == "" {
					detached++
				}
			}
			if len(notices) != detached || slices.ContainsFunc(notices, func(notice string) bool {
				return strings.Contains(notice, "the branch is checked out in another worktree")
			}) != (detached > 0) {
				t.Fatalf("notices = %q", notices)
			}
			// No branch is checked out twice.
			seen := map[string]bool{}
			for line := range strings.SplitSeq(gitLine(repo, "worktree", "list", "--porcelain"), "\n") {
				if branch, ok := strings.CutPrefix(line, "branch "); ok {
					if seen[branch] {
						t.Fatalf("%s is checked out in two worktrees", branch)
					}
					seen[branch] = true
				}
			}
		})
	}
}

// registrationsAt lists the registrations in repository's common Git
// directory whose worktree is at path, which may be gone.
func registrationsAt(t *testing.T, repository string, path string) []string {
	t.Helper()
	common := gitLine(repository, "rev-parse", "--path-format=absolute", "--git-common-dir")
	want := checkpointMust(physicalPath(path))(t)
	var found []string
	for _, admin := range checkpointMust(filepath.Glob(filepath.Join(common, "worktrees", "*")))(t) {
		named := strings.TrimSpace(string(checkpointReadFile(t, filepath.Join(admin, "gitdir"))))
		if !filepath.IsAbs(named) {
			named = filepath.Join(admin, named)
		}
		if got := checkpointMust(physicalPath(filepath.Dir(named)))(t); core.HostPathEqual(got, want) {
			found = append(found, admin)
		}
	}
	return found
}

// A restore in place adds linked worktrees at paths whose old registrations
// are still there. When the folder above one is gone too, Git 2.43's
// `worktree add -f` does not find that registration and adds a second one,
// and `git worktree prune` then removes the live one as a duplicate (#3264).
// All are removed before the first is added, so none holds a branch another
// takes, and a refusal for one leaves them all.
func TestAnInPlaceLinkedWorktreeRestoreReplacesTheStaleRegistrationsAtItsPaths(t *testing.T) {
	t.Parallel()
	session := "session-3264"
	for _, name := range []string{"parent present", "missing parent", "locked", "swapped branches", "live worktree", "submodules"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			// The refusal names paths as Git resolves them.
			temp := checkpointMust(filepath.EvalSymlinks(t.TempDir()))(t)
			spec, _ := checkpointFixture(t, temp)
			repo := filepath.Join(spec.WorkspaceRoot, "app")
			head := gitLine(repo, "rev-parse", "HEAD")
			paths, branches := []string{".mj/lanes/a", ".mj/lanes/b"}, []string{"one", "two"}
			var lanes []LinkedWorktreeSnapshot
			var restored, admins []string
			for index, path := range paths {
				directory := filepath.Join(repo, path)
				gitLine(repo, "worktree", "add", "-b", branches[index], directory)
				restored = append(restored, directory)
				admins = append(admins, registrationsAt(t, repo, directory)[0])
				branch := branches[index]
				if name == "swapped branches" {
					branch = branches[1-index]
				}
				lanes = append(lanes, LinkedWorktreeSnapshot{Metadata: core.LinkedWorktreeMetadata{Path: path, Branch: &branch, HeadCommit: head}})
			}
			// A registration at a path the snapshot does not restore stays.
			other := filepath.Join(repo, ".mj/lanes/other")
			gitLine(repo, "worktree", "add", "--detach", other)
			otherAdmin := registrationsAt(t, repo, other)[0]
			switch name {
			case "locked":
				gitLine(repo, "worktree", "lock", "--reason", "kept", restored[0])
			case "submodules":
				checkpointMkdirAll(t, filepath.Join(admins[1], "modules"))
			}
			switch name {
			case "parent present":
				for _, directory := range restored {
					checkpointNoError(t, os.RemoveAll(directory))
				}
			case "live worktree":
			default:
				checkpointNoError(t, os.RemoveAll(filepath.Join(repo, ".mj")))
			}

			err := forgetMissingLinkedWorktrees(SystemGit{}, repo, &session, lanes)
			if err == nil {
				_, err = restoreLinkedWorktrees(SystemGit{}, repo, lanes)
			}
			if name == "submodules" {
				modules := filepath.Join(admins[1], "modules")
				if err == nil || !strings.Contains(err.Error(), modules) {
					t.Fatalf("expected an error naming %s, got %v", modules, err)
				}
				for index, directory := range restored {
					if got := registrationsAt(t, repo, directory); !slices.Equal(got, []string{admins[index]}) {
						t.Fatalf("registrations at %s = %q after the refusal", directory, got)
					}
				}
				if !checkpointExists(modules) || checkpointExists(restored[0]) {
					t.Fatal("the refusal changed a worktree")
				}
				return
			}
			checkpointNoError(t, err)
			for index, directory := range restored {
				if got := registrationsAt(t, repo, directory); len(got) != 1 {
					t.Fatalf("registrations at %s = %q", directory, got)
				} else if name == "live worktree" && got[0] != admins[index] {
					t.Fatalf("the live registration %s was replaced by %s", admins[index], got[0])
				}
			}
			if got := registrationsAt(t, repo, other); !slices.Equal(got, []string{otherAdmin}) {
				t.Fatalf("registrations at %s = %q", other, got)
			}
			if name != "live worktree" {
				ref := "refs/mj/recovery/" + session + "/" + head
				if got := gitLine(repo, "for-each-ref", "--format=%(objectname)", ref); got != head {
					t.Fatalf("%s = %q, want %s", ref, got, head)
				}
			}
			gitLine(repo, "worktree", "prune")
			for index, directory := range restored {
				if got := gitLine(directory, "branch", "--show-current"); got != *lanes[index].Metadata.Branch {
					t.Fatalf("%s branch = %q, want %s", directory, got, *lanes[index].Metadata.Branch)
				}
				if got := gitLine(directory, "rev-parse", "--path-format=absolute", "--git-common-dir"); !checkpointMust(sameDirectory(got, filepath.Join(repo, ".git")))(t) {
					t.Fatalf("%s repository = %s", directory, got)
				}
			}
		})
	}
}

func TestRelaySeedPreservesPendingPlanDecision(t *testing.T) {
	harness := core.HarnessKindCodex
	var snapshot core.CanonicalSessionSnapshot
	snapshot.EventFrontierDigest = core.RelayEventGenesisDigest
	for _, pending := range []core.PlanRequirement{core.AskPlan, core.AskPlanUnavailable} {
		snapshot.Session.Configuration.Values = map[string]any{
			core.PlanRecoveryID:       string(pending),
			harness.PlanSelectorKey(): harness.PlanModeID(),
			"model":                   "saved",
		}
		for _, continuity := range []bool{true, false} {
			seed := checkpointMust(RelaySeedForRestore(&snapshot, harness, continuity, QueueRestorePolicyRestore))(t)
			want := map[string]string{core.PlanRecoveryID: string(core.AskPlan)}
			if continuity {
				want[core.PlanRecoveryID] = string(pending)
				want["model"] = "saved"
			}
			if !reflect.DeepEqual(seed.AcceptedConfig, want) {
				t.Fatalf("pending=%s continuity=%t: accepted config = %v, want %v", pending, continuity, seed.AcceptedConfig, want)
			}
		}
	}
}

func TestScheduledWakesSurviveCheckpointWithoutQueuedPrompts(t *testing.T) {
	t.Parallel()
	temp := t.TempDir()
	spec, _ := checkpointFixture(t, temp)
	expires := int64(7000)
	wakes := []core.ScheduledWake{
		{ID: "once", Cron: "0 0 29 2 *", Prompt: "check", NextFireAtMs: 5000, ExpiresAtMs: &expires},
		{ID: "timer", Reason: "pending", Prompt: "review", NextFireAtMs: 6000},
	}
	spec.CanonicalSession.Mailbox = &core.CanonicalMailbox{ScheduledWakes: wakes}
	checkpointMust(ExportCheckpoint(&spec))(t)
	archive := checkpointMust(ReadArchiveVerified(spec.OutputPath))(t)
	if archive.Manifest.SchemaVersion != core.ArchiveSchemaVersionScheduledWakes {
		t.Fatalf("scheduled wakes exported under schema %d", archive.Manifest.SchemaVersion)
	}
	seed := restoredSeed(t, restoreInto(t, temp, &spec, true))
	if seed.Mailbox == nil || !reflect.DeepEqual(seed.Mailbox.ScheduledWakes, wakes) {
		t.Fatalf("restored mailbox = %+v, want scheduled wakes %+v", seed.Mailbox, wakes)
	}
	older := filepath.Join(temp, "older.zip")
	copyArchiveWithSchema(t, spec.OutputPath, older, core.ArchiveSchemaVersionMailbox)
	if _, err := ReadArchiveVerified(older); err == nil || !strings.Contains(err.Error(), "scheduled wakes require archive schema") {
		t.Fatalf("archive with schedules under older schema read as %v", err)
	}
	invalid := filepath.Join(temp, "duplicate.zip")
	spec.CanonicalSession.Mailbox.ScheduledWakes = append(wakes, wakes[0])
	copyArchiveWithCanonicalSession(t, spec.OutputPath, invalid, &spec.CanonicalSession)
	if _, err := ReadArchiveVerified(invalid); err == nil || !strings.Contains(err.Error(), "duplicate archived scheduled wake") {
		t.Fatalf("archive with duplicate scheduled wake read as %v", err)
	}
}
