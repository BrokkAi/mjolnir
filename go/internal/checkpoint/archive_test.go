// Port of mj-checkpoint/src/archive/tests.rs, with the archive.rs helpers
// that Rust compiles only for tests.

package checkpoint

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/zlib"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"github.com/klauspost/compress/zstd"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func prepareArchive(input *ArchiveInput) (core.ArchiveManifest, []pendingPayload, error) {
	return prepareArchiveWithPartSize(input, payloadPartBytes)
}

func prepareArchiveWithPartSize(input *ArchiveInput, partBytes int) (core.ArchiveManifest, []pendingPayload, error) {
	return prepareArchiveViewWithPartSize(context.Background(), input.view(), partBytes)
}

func writeArchiveInstalledWithPartSize(path string, input *ArchiveInput, partBytes int) error {
	_, err := writeArchiveInstalledView(context.Background(), path, input.view(), partBytes)
	return err
}

// collectionGit answers the Git commands snapshot collection runs, without
// a repository.
type collectionGit struct {
	deltaCount     uint64
	payloadStarted func(string)
}

func (g *collectionGit) Run(repository string, command *GitCommand) (GitOutput, error) {
	arguments := gitSubcommand(command)
	has := func(value string) bool { return slices.Contains(arguments, value) }
	first := ""
	if len(arguments) > 0 {
		first = arguments[0]
	}
	status, stdout := 0, []byte{}
	switch {
	// The collected directory is its checkout's top level.
	case first == "rev-parse" && has("--show-toplevel"):
		stdout = []byte(repository + "\n")
	case first == "rev-parse" && has("--show-prefix"):
		stdout = []byte("\n")
	// The Git directory and the common one are the checkout.
	case first == "rev-parse" && (has("--absolute-git-dir") || has("--git-common-dir")):
		stdout = []byte(repository + "\n")
	// The Git directory is the checkout, as --absolute-git-dir says.
	case first == "rev-parse" && has("--git-path"):
		for index, argument := range arguments {
			if argument == "--git-path" && index+1 < len(arguments) {
				stdout = append(stdout, filepath.Join(repository, arguments[index+1])+"\n"...)
			}
		}
	case first == "show-ref" && has("refs/heads/feature/hel"):
		if has("--hash") {
			stdout = []byte(strings.Repeat("b", 40) + "\n")
		}
	case first == "show-ref":
		status = 1
	// Only the checkout itself: no linked worktrees.
	case first == "worktree":
		stdout = []byte("worktree " + repository + "\n")
	case first == "rev-parse" && slices.ContainsFunc(arguments, func(argument string) bool {
		return strings.HasPrefix(argument, "refs/hel/")
	}):
		status = 1
	case first == "for-each-ref" && has("refs/mj/"):
	case first == "remote":
		stdout = []byte("https://token@github.com/example/repo.git\n")
	case first == "rev-parse":
		stdout = []byte(strings.Repeat("b", 40) + "\n")
	case first == "merge-base":
		stdout = []byte(strings.Repeat("b", 40) + "\n")
	case first == "for-each-ref":
		stdout = []byte(strings.Repeat("c", 40) + "\n")
	case first == "symbolic-ref":
		stdout = []byte("refs/heads/feature/hel\n")
	case first == "rev-list":
		stdout = []byte(fmt.Sprintf("%d\n", g.deltaCount))
	case first == "update-ref" && has("--no-deref") && has("--stdin"):
		// Pin the checkout refs in the private bundle directory.
	case first == "bundle":
		g.payloadStarted(first)
		stdout = []byte("bundle")
	case first == "write-tree":
		stdout = []byte(strings.Repeat("d", 40) + "\n")
	// No tracked file changed, so the index is the working tree.
	case has("diff") && (has("--raw") || has("--name-only")):
	case first == "diff-index":
		g.payloadStarted(first)
		stdout = []byte("staged")
	case first == "diff-tree":
		g.payloadStarted(first)
		stdout = []byte("unstaged")
	case first == "ls-files" && has("-v"):
		// The index holds no gitlink or hidden tracked file.
		stdout = []byte{}
	case first == "ls-files":
		g.payloadStarted(first)
		stdout = []byte("note.txt\x00.env\x00")
	case first == "config":
		status = 1
	default:
		other := "None"
		if len(arguments) > 0 {
			other = "Some(" + archiveDebugString(first) + ")"
		}
		return GitOutput{}, fmt.Errorf("unexpected Git command: %s", other)
	}
	return GitOutput{Status: status, Stdout: stdout, Stderr: []byte{}}, nil
}

// initializeRepository creates a Git repository at path with branch main
// and a test identity.
func initializeRepository(t testing.TB, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o777); err != nil {
		t.Fatal(err)
	}
	git(path, "init", "-q", "-b", "main")
	git(path, "config", "user.name", "Hel Test")
	git(path, "config", "user.email", "hel@example.test")
	// Git runs auto maintenance detached after commits; its writes (for
	// example objects/maintenance.lock) race tests that snapshot objects.
	git(path, "config", "maintenance.auto", "false")
	git(path, "config", "gc.auto", "0")
}

// cloneRepository clones origin as parent/name with a test identity and
// returns the clone's path.
func cloneRepository(t testing.TB, parent, origin, name string, options ...string) string {
	t.Helper()
	destination := filepath.Join(parent, name)
	git(parent, slices.Concat([]string{"clone", "-q"}, options, []string{origin, destination})...)
	git(destination, "config", "user.name", "Hel Test")
	git(destination, "config", "user.email", "hel@example.test")
	return destination
}

// cloneWithoutConversion is cloneRepository for a test that needs the files
// as they are committed, whatever the host's configuration: Git for Windows
// sets core.autocrlf=true, and a person's own attributes file can set
// eol=crlf, which applies even with core.autocrlf=false.
func cloneWithoutConversion(t testing.TB, parent, origin, name string) string {
	t.Helper()
	attributes := filepath.Join(parent, "no-attributes")
	archiveWriteFile(t, attributes, nil)
	return cloneRepository(t, parent, origin, name,
		"-c", "core.autocrlf=false", "-c", "core.attributesFile="+filepath.ToSlash(attributes))
}

func commitFile(t testing.TB, repository, name string, contents []byte, message string) {
	t.Helper()
	archiveWriteFile(t, filepath.Join(repository, name), contents)
	git(repository, "add", ".")
	git(repository, "commit", "-qm", message)
}

func archiveWriteFile(t testing.TB, path string, contents []byte) {
	t.Helper()
	if err := os.WriteFile(path, contents, 0o666); err != nil {
		t.Fatal(err)
	}
}

func archiveReadFile(t testing.TB, path string) []byte {
	t.Helper()
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return contents
}

// tarWithFile is a tar holding one regular file, byte for byte as the Rust
// tar crate writes a `Header::new_gnu` entry: magic "ustar " and version
// " \0", octal fields ending in NUL, a zero mtime, and no owner fields.
func tarWithFile(path string, contents []byte, mode uint32) []byte {
	header := make([]byte, 512)
	copy(header[0:100], path)
	tarOctalInto(header[100:108], uint64(mode))
	tarOctalInto(header[124:136], uint64(len(contents)))
	tarOctalInto(header[136:148], 0)
	copy(header[257:263], "ustar ")
	copy(header[263:265], " \x00")
	checksum := 0
	for index, b := range header {
		if index >= 148 && index < 156 {
			checksum += ' '
		} else {
			checksum += int(b)
		}
	}
	tarOctalInto(header[148:156], uint64(checksum))
	output := append(header, contents...)
	if remainder := len(contents) % 512; remainder != 0 {
		output = append(output, make([]byte, 512-remainder)...)
	}
	return append(output, make([]byte, 1024)...)
}

// tarOctalInto writes value as the tar crate's octal_into does: a final NUL,
// the digits right-aligned before it, and '0' padding on the left.
func tarOctalInto(field []byte, value uint64) {
	digits := strconv.FormatUint(value, 8)
	for index := range field {
		field[index] = '0'
	}
	field[len(field)-1] = 0
	copy(field[len(field)-1-len(digits):], digits)
}

// emptyTar is `tar::Builder::new(Vec::new()).into_inner()`: the two zero
// blocks that end an archive.
func emptyTar() []byte {
	return make([]byte, 1024)
}

func archiveRef[T any](value T) *T {
	return &value
}

func repositoryFixture(id string) RepositorySnapshot {
	return RepositorySnapshot{
		Metadata: core.RepositoryMetadata{
			ID:                  id,
			RelativeDestination: id,
			Origin:              fmt.Sprintf("https://github.com/example/%s.git", id),
			BaseCommit:          strings.Repeat("a", 40),
			HeadCommit:          strings.Repeat("b", 40),
			Branch:              archiveRef("feature/hel"),
		},
		CommittedBundle: []byte("bundle-" + id),
		StagedPatch:     []byte("staged-" + id),
		UnstagedPatch:   []byte("unstaged-" + id),
		UntrackedTar:    tarWithFile("scripts/tool.sh", []byte("#!/bin/sh\n"), 0o755),
	}
}

func checkpointBundle(head string, contents []byte) *CheckpointRepositoryBundle {
	return &CheckpointRepositoryBundle{
		Metadata: core.RepositoryMetadata{
			ID:                  "project",
			RelativeDestination: "project",
			Origin:              "https://github.com/example/project.git",
			HeadCommit:          head,
			Branch:              archiveRef("main"),
		},
		CommittedBundle: contents,
	}
}

func archiveAssertErrorContains(t testing.TB, err error, text string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected an error containing %q, got none", text)
	}
	if !strings.Contains(err.Error(), text) {
		t.Fatalf("expected an error containing %q, got: %v", text, err)
	}
}

func archiveMust[T any](t testing.TB) func(value T, err error) T {
	return func(value T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
}

// archiveAssertSameJSON compares two values as Rust compares them with ==, by
// what they serialize to.
func archiveAssertSameJSON(t testing.TB, want, got any) {
	t.Helper()
	wantJSON, err := archiveSerdeJSON(want)
	if err != nil {
		t.Fatal(err)
	}
	gotJSON, err := archiveSerdeJSON(got)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(wantJSON, gotJSON) {
		t.Fatalf("values differ:\nwant %s\ngot  %s", wantJSON, gotJSON)
	}
}

// archiveJSONValue decodes data as serde_json::Value, keeping numbers exact.
func archiveJSONValue(t testing.TB, data []byte) any {
	t.Helper()
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		t.Fatal(err)
	}
	return value
}

func archiveJSONObject(t testing.TB, value any) map[string]any {
	t.Helper()
	encoded, err := archiveSerdeJSON(value)
	if err != nil {
		t.Fatal(err)
	}
	return archiveJSONValue(t, encoded).(map[string]any)
}

func archiveMarshal(t testing.TB, value any) []byte {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func TestCheckpointBundleHeaderReportsDeclaredPrerequisitesWithoutImportingPack(t *testing.T) {
	t.Parallel()
	first := strings.Repeat("a", 40)
	second := strings.Repeat("B", 40)
	head := strings.Repeat("c", 40)
	contents := fmt.Sprintf("# v2 git bundle\n-%s first base\n-%s second base\n%s HEAD\n\nPACKnot-read", first, second, head)

	prerequisites, err := CheckpointBundlePrerequisites(checkpointBundle(head, []byte(contents)))
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{first, strings.ToLower(second)}; !slices.Equal(prerequisites, want) {
		t.Fatalf("prerequisites = %q, want %q", prerequisites, want)
	}
}

func TestCheckpointBundleHeaderAcceptsV3Sha256AndSelfContainedBundles(t *testing.T) {
	t.Parallel()
	prerequisite := strings.Repeat("a", 64)
	head := strings.Repeat("b", 64)
	contents := fmt.Sprintf("# v3 git bundle\n@object-format=sha256\n-%s base\n%s HEAD\n\nPACKnot-read", prerequisite, head)
	prerequisites, err := CheckpointBundlePrerequisites(checkpointBundle(head, []byte(contents)))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(prerequisites, []string{prerequisite}) {
		t.Fatalf("prerequisites = %q", prerequisites)
	}

	selfContained := fmt.Sprintf("# v2 git bundle\n%s HEAD\n\nPACKnot-read", head)
	prerequisites, err = CheckpointBundlePrerequisites(checkpointBundle(head, []byte(selfContained)))
	if err != nil {
		t.Fatal(err)
	}
	if len(prerequisites) != 0 {
		t.Fatalf("prerequisites = %q", prerequisites)
	}
}

func TestCheckpointBundleHeaderRejectsMetadataMismatchAndMalformedPayloads(t *testing.T) {
	t.Parallel()
	head := strings.Repeat("b", 40)
	other := strings.Repeat("c", 40)
	mismatch := fmt.Sprintf("# v2 git bundle\n%s HEAD\n\nPACKnot-read", other)
	_, err := CheckpointBundlePrerequisites(checkpointBundle(head, []byte(mismatch)))
	archiveAssertErrorContains(t, err, "HEAD does not match")

	malformed := fmt.Sprintf("# v2 git bundle\n%s HEAD\n\nnot-a-pack", head)
	_, err = CheckpointBundlePrerequisites(checkpointBundle(head, []byte(malformed)))
	archiveAssertErrorContains(t, err, "no pack payload")
	_, err = CheckpointBundlePrerequisites(checkpointBundle("", []byte(mismatch)))
	archiveAssertErrorContains(t, err, "HEAD does not match")
}

func TestCheckpointBundleOfABranchWithNoCommitNeedsItsOwnPrerequisitesAndTheBase(t *testing.T) {
	t.Parallel()
	base := strings.Repeat("a", 40)
	other := strings.Repeat("b", 40)
	ref := strings.Repeat("c", 40) + " refs/mj/reviewed/test\n\nPACKnot-read"
	for _, test := range []struct {
		bundle string
		want   []string
	}{
		{"", []string{base}},
		{"# v2 git bundle\n" + ref, []string{base}},
		{"# v2 git bundle\n-" + base + " base\n" + ref, []string{base}},
		{"# v2 git bundle\n-" + other + " other\n" + ref, []string{other, base}},
	} {
		repository := checkpointBundle("", []byte(test.bundle))
		repository.Metadata.BaseCommit = base
		got, err := CheckpointBundlePrerequisites(repository)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, test.want) {
			t.Fatalf("prerequisites of %q = %q, want %q", test.bundle, got, test.want)
		}
	}
}

func TestCheckpointWithoutABundleUsesItsHeadAsTheSourceBoundary(t *testing.T) {
	t.Parallel()
	head := strings.Repeat("b", 40)
	prerequisites, err := CheckpointBundlePrerequisites(checkpointBundle(head, nil))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(prerequisites, []string{head}) {
		t.Fatalf("prerequisites = %q", prerequisites)
	}
}

// input is the archive input the archive tests start from: a Codex session
// with a transcript, a queued prompt, one native artifact and the
// repositories "hel" and "worker".
func input() ArchiveInput {
	return ArchiveInput{
		Session: core.SessionManifest{
			ID:              "session-1",
			Title:           "Forge Hel",
			HarnessKind:     core.HarnessKindCodex,
			ProfileID:       "codex-1",
			NativeSessionID: "native-1",
			CreatedAt:       "2026-08-09T10:00:00Z",
			CheckpointedAt:  "2026-08-09T10:05:00Z",
			HelVersion:      "0.1.0",
			RelayVersion:    "0.1.0",
			AdapterVersion:  "0.1.0",
		},
		Target: core.TargetManifest{
			TemplateID: "podman-rust",
			TargetKind: "local_podman",
			Details:    map[string]string{"image": "fedora:latest"},
		},
		Bundle: core.BundleManifest{ID: "hel", PrimaryRepository: "hel"},
		CanonicalSession: core.CanonicalSessionSnapshot{
			EventFrontier:       4,
			EventFrontierDigest: strings.Repeat("a", 64),
			Session: core.CanonicalSessionState{
				Execution:        core.CanonicalExecutionState{State: core.CanonicalExecutionStateIdle},
				LastActivityAtMs: archiveRef(int64(104)),
				SessionTitle:     archiveRef("Forge Hel"),
				Configuration: core.SessionConfiguration{
					Values: map[string]any{"reasoning_effort": "high"},
				},
			},
			// The workspace builds serde_json with preserve_order (through
			// agent-client-protocol), so json! objects keep the key order they
			// are written in.
			Transcript: []core.CanonicalTranscriptItem{
				{
					StableID:        "user-1",
					Position:        1,
					CreatedAtMs:     100,
					LastChangedAtMs: 100,
					Body: core.CanonicalTranscriptBodyUser{
						Content: []json.RawMessage{json.RawMessage(`{"type":"text","text":"hello"}`)},
					},
				},
				{
					StableID:                  "agent-2",
					Position:                  2,
					LatestContentEventOrdinal: archiveRef(uint64(2)),
					CreatedAtMs:               101,
					LastChangedAtMs:           103,
					Body: core.CanonicalTranscriptBodyAgent{
						Chunks: []json.RawMessage{json.RawMessage(`{"content":{"type":"text","text":"hi"}}`)},
					},
				},
			},
			QueuedPrompts: []core.CanonicalQueuedPrompt{{
				CommandID:  "prompt-4",
				Kind:       core.CanonicalQueuedCommandKind{Kind: core.CanonicalQueuedCommandKindPrompt},
				Content:    []json.RawMessage{json.RawMessage(`{"type":"text","text":"next"}`)},
				QueuedAtMs: 104,
			}},
		},
		NativeArtifacts: []core.NativeArtifact{{
			RelativePath: "sessions/native-1/rollout.jsonl",
			Data:         core.NativeArtifactDataBytes("native transcript"),
			Mode:         0o600,
		}},
		Repositories: []RepositorySnapshot{repositoryFixture("hel"), repositoryFixture("worker")},
	}
}

func TestArchiveRoundTripVerifiesMultiRepoPayloadsAndMode(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "session.hel.zip")
	archiveInput := input()
	verified := archiveMust[VerifiedArchiveMetadata](t)(WriteArchiveAtomic(path, &archiveInput))
	if len(verified.Manifest.Repositories) != 2 {
		t.Fatalf("repositories = %d", len(verified.Manifest.Repositories))
	}
	archiveAssertSameJSON(t, input().CanonicalSession, verified.CanonicalSession)
	if verified.Manifest.SchemaVersion != core.ArchiveSchemaVersion {
		t.Fatalf("schema = %d", verified.Manifest.SchemaVersion)
	}
	if len(verified.ArchiveSha256) != 64 {
		t.Fatalf("archive digest %q", verified.ArchiveSha256)
	}
	want := [][2]string{{"hel", "bundle-hel"}, {"worker", "bundle-worker"}}
	var read [][2]string
	for _, repository := range archiveMust[[]CheckpointRepositoryBundle](t)(ReadCheckpointRepositoryBundles(path)) {
		read = append(read, [2]string{repository.Metadata.ID, string(repository.CommittedBundle)})
	}
	if !slices.Equal(read, want) {
		t.Fatalf("checkpoint bundles = %q", read)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("archive mode %o", info.Mode().Perm())
		}
	}
}

func TestStreamingVerificationDoesNotRetainLargeNoncanonicalPayloads(t *testing.T) {
	t.Parallel()
	const largePayloadBytes = 16 * 1024 * 1024
	path := filepath.Join(t.TempDir(), "large.hel.zip")
	archiveInput := input()
	archiveInput.Repositories = nil
	archiveInput.NativeArtifacts = []core.NativeArtifact{{
		RelativePath: "sessions/native-1/large-rollout.jsonl",
		Data:         core.NativeArtifactDataBytes(bytes.Repeat([]byte("x"), largePayloadBytes)),
		Mode:         0o600,
	}}

	verified := archiveMust[VerifiedArchiveMetadata](t)(WriteArchiveAtomic(path, &archiveInput))

	index := slices.IndexFunc(verified.Manifest.Payloads, func(payload core.PayloadDescriptor) bool {
		return payload.Role.Kind == core.PayloadRoleNativeArtifact
	})
	if verified.Manifest.Payloads[index].Size != largePayloadBytes {
		t.Fatalf("native size %d", verified.Manifest.Payloads[index].Size)
	}
	archiveAssertSameJSON(t, input().CanonicalSession, verified.CanonicalSession)
	retainedMetadataBytes := len(archiveMarshal(t, verified.Manifest)) +
		len(archiveMarshal(t, verified.CanonicalSession)) + len(verified.ArchiveSha256)
	if retainedMetadataBytes >= largePayloadBytes/100 {
		t.Fatalf("retained %d bytes of metadata", retainedMetadataBytes)
	}
	// A preparation cancellation reaches readers sharing the archive for
	// parallel verification.
	cancelled := new(atomic.Bool)
	archive, err := openArchiveCancellable(path, cancelled, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = archive.close() }()
	cancelled.Store(true)
	reader, err := archive.files[0].Open()
	if err == nil {
		_, err = io.ReadAll(reader)
		reader.Close()
	}
	if err == nil {
		t.Fatal("a cancelled archive was still readable")
	}
	if _, err := VerifyArchiveStreamingCancellable(path, cancelled); err == nil {
		t.Fatal("a cancelled verification succeeded")
	}
}

const testPartBytes = 4096

func archiveZipEntryNames(t testing.TB, path string) []string {
	t.Helper()
	reader, err := zip.OpenReader(path)
	if err != nil && !errors.Is(err, zip.ErrInsecurePath) {
		t.Fatal(err)
	}
	defer reader.Close()
	var names []string
	for _, file := range reader.File {
		names = append(names, file.Name)
	}
	return names
}

func archiveZipEntry(t testing.TB, path, name string) (*zip.ReadCloser, *zip.File) {
	t.Helper()
	reader, err := zip.OpenReader(path)
	if err != nil && !errors.Is(err, zip.ErrInsecurePath) {
		t.Fatal(err)
	}
	reader.RegisterDecompressor(zipMethodZstd, zstdDecompressor)
	for _, file := range reader.File {
		if file.Name == name {
			return reader, file
		}
	}
	reader.Close()
	t.Fatalf("archive %s has no entry %s", path, name)
	return nil, nil
}

func archiveZipEntryMethod(t testing.TB, path, name string) uint16 {
	t.Helper()
	reader, file := archiveZipEntry(t, path, name)
	defer reader.Close()
	return file.Method
}

func archiveZipEntryText(t testing.TB, path, name string) string {
	t.Helper()
	reader, file := archiveZipEntry(t, path, name)
	defer reader.Close()
	contents, err := readZipEntry(file, file.UncompressedSize64)
	if err != nil {
		t.Fatal(err)
	}
	return string(contents)
}

// archiveOverwriteEntryData writes data over the start of an entry's stored body.
func archiveOverwriteEntryData(t testing.TB, path, name string, data []byte) {
	t.Helper()
	reader, file := archiveZipEntry(t, path, name)
	offset, err := file.DataOffset()
	reader.Close()
	if err != nil {
		t.Fatal(err)
	}
	archive, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer archive.Close()
	if _, err := archive.WriteAt(data, offset); err != nil {
		t.Fatal(err)
	}
}

// shardedInput writes an archive whose native artifact and first untracked
// tar are both larger than testPartBytes, so the sharded paths are exercised
// without allocating the production 16 MiB threshold.
func shardedInput() (ArchiveInput, []byte, []byte) {
	archiveInput := input()
	native := bytes.Repeat([]byte("native rollout line\n"), 2_000)
	untracked := tarWithFile("notes/large.txt", bytes.Repeat([]byte("untracked payload line\n"), 1_000), 0o644)
	archiveInput.NativeArtifacts[0].Data = core.NativeArtifactDataBytes(slices.Clone(native))
	archiveInput.Repositories[0].UntrackedTar = slices.Clone(untracked)
	return archiveInput, native, untracked
}

func archiveWriteZip(t testing.TB, path, spoolParent string, manifest *core.ArchiveManifest, payloads []pendingPayload) {
	t.Helper()
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err := writeZip(context.Background(), file, spoolParent, manifest, payloads); err != nil {
		t.Fatal(err)
	}
}

// Hard-won: 4cc32efd0: last-part EOF checking preceded completion of earlier compression.
func TestOversizedPayloadsShardIntoPartsAndReadBackWhole(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	path := filepath.Join(directory, "sharded.hel.zip")
	archiveInput, native, untracked := shardedInput()
	if err := writeArchiveInstalledWithPartSize(path, &archiveInput, testPartBytes); err != nil {
		t.Fatal(err)
	}

	nativePath := "native/sessions/native-1/rollout.jsonl"
	names := archiveZipEntryNames(t, path)
	if slices.Contains(names, nativePath) {
		t.Fatalf("a sharded payload owns no entry of its own: %q", names)
	}
	partNames := 0
	for _, name := range names {
		if strings.HasPrefix(name, nativePath+payloadPartSuffix) {
			partNames++
		}
	}
	if want := (len(native) + testPartBytes - 1) / testPartBytes; partNames != want {
		t.Fatalf("%d part entries, want %d", partNames, want)
	}
	if partNames <= 1 {
		t.Fatalf("%d part entries", partNames)
	}

	metadata := archiveMust[VerifiedArchiveMetadata](t)(VerifyArchiveStreaming(path))
	if metadata.Manifest.SchemaVersion != core.ArchiveSchemaVersionSharded {
		t.Fatalf("schema = %d", metadata.Manifest.SchemaVersion)
	}
	archiveAssertSameJSON(t, archiveInput.CanonicalSession, metadata.CanonicalSession)

	verified := archiveMust[VerifiedArchive](t)(ReadArchiveVerified(path))
	if verified.ArchiveSha256 != metadata.ArchiveSha256 {
		t.Fatalf("digest %q, want %q", verified.ArchiveSha256, metadata.ArchiveSha256)
	}
	payload := archiveMust[[]byte](t)(verified.PayloadByRole(&core.PayloadRole{
		Kind: core.PayloadRoleNativeArtifact, RelativePath: "sessions/native-1/rollout.jsonl",
	}))
	if !bytes.Equal(payload, native) {
		t.Fatal("native payload differs")
	}
	payload = archiveMust[[]byte](t)(verified.PayloadByRole(&core.PayloadRole{
		Kind: core.PayloadRoleGitUntrackedTar, RepositoryID: "hel",
	}))
	if !bytes.Equal(payload, untracked) {
		t.Fatal("untracked payload differs")
	}
	archiveAssertSameJSON(t, archiveInput.CanonicalSession, archiveMust[core.CanonicalSessionSnapshot](t)(verified.CanonicalSession()))
	for path := range verified.Payloads {
		if strings.Contains(path, payloadPartSuffix) {
			t.Fatalf("restore consumers only ever see whole payload paths: %s", path)
		}
	}
	if _, ok := verified.Payloads[nativePath]; !ok {
		t.Fatalf("no payload %s", nativePath)
	}

	// Force the schedule where the last part finishes before the source grows
	// and the earlier parts finish. Completion belongs to ordered assembly.
	sourcePath := filepath.Join(directory, "growing-native.jsonl")
	archiveWriteFile(t, sourcePath, bytes.Repeat(native, 4))
	fileInput := archiveInput
	fileInput.NativeArtifacts = slices.Clone(archiveInput.NativeArtifacts)
	fileInput.NativeArtifacts[0].Data = core.NativeArtifactDataFile(sourcePath)
	_, payloads, err := prepareArchiveWithPartSize(&fileInput, testPartBytes)
	if err != nil {
		t.Fatal(err)
	}
	pending := &payloads[slices.IndexFunc(payloads, func(payload pendingPayload) bool {
		return payload.descriptor.Path == nativePath
	})]
	var entries []streamEntry
	var offset uint64
	for _, part := range pending.descriptor.Parts {
		entries = append(entries, streamEntry{payload: pending, name: part.Path, size: part.Size, digest: part.Sha256, offset: offset})
		offset += part.Size
	}
	var compressed []*os.File
	for index := len(entries) - 1; index >= 0; index-- {
		file, err := compressStreamEntry(context.Background(), &entries[index], directory)
		if err != nil {
			t.Fatal(err)
		}
		compressed = append(compressed, file)
		if len(compressed) == 1 {
			source, err := os.OpenFile(sourcePath, os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := source.WriteString("late source append\n"); err != nil {
				t.Fatal(err)
			}
			source.Close()
		}
	}
	slices.Reverse(compressed)
	output, err := os.Create(filepath.Join(directory, "growing.hel.zip"))
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()
	writer := zip.NewWriter(output)
	err = appendStreamEntries(context.Background(), writer, entries, compressed)
	archiveAssertErrorContains(t, err, "payload source grew during export")
}

func TestPayloadPartsFollowTheThresholdAndNeverSplitStoredPayloads(t *testing.T) {
	t.Parallel()
	bundle := core.PayloadRole{Kind: core.PayloadRoleGitBundle, RepositoryID: "hel"}
	artifact := core.PayloadRole{Kind: core.PayloadRoleNativeArtifact, RelativePath: "rollout.jsonl"}
	if payloadCompression(&bundle) != zip.Store {
		t.Fatal("bundles are not stored")
	}
	if payloadCompression(&artifact) != zipMethodZstd {
		t.Fatal("artifacts are not Zstandard")
	}

	body := bytes.Repeat([]byte("x"), 10)
	if parts := planPayloadParts("repositories/hel/committed.bundle", body, zip.Store, 4); len(parts) != 0 {
		t.Fatalf("stored payload split into %d parts", len(parts))
	}
	if parts := planPayloadParts("native/rollout.jsonl", body, zipMethodZstd, 10); len(parts) != 0 {
		t.Fatal("a payload at the threshold stays whole")
	}
	parts := planPayloadParts("native/rollout.jsonl", body, zipMethodZstd, 4)
	var paths []string
	var sizes []uint64
	for _, part := range parts {
		paths = append(paths, part.Path)
		sizes = append(sizes, part.Size)
	}
	if want := []string{
		"native/rollout.jsonl.helpart.00000",
		"native/rollout.jsonl.helpart.00001",
		"native/rollout.jsonl.helpart.00002",
	}; !slices.Equal(paths, want) {
		t.Fatalf("part paths = %q", paths)
	}
	if !slices.Equal(sizes, []uint64{4, 4, 2}) {
		t.Fatalf("part sizes = %v", sizes)
	}
	if parts[2].Sha256 != digestBytes(body[8:]) {
		t.Fatal("last part digest differs")
	}
}

func TestGitBundlesAreStoredAndOtherPayloadsUseZstandard(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "stored-bundle.hel.zip")
	archiveInput := input()
	archiveMust[VerifiedArchiveMetadata](t)(WriteArchiveAtomic(path, &archiveInput))

	if method := archiveZipEntryMethod(t, path, "repositories/hel/committed.bundle"); method != zip.Store {
		t.Fatalf("bundle method %d", method)
	}
	if method := archiveZipEntryMethod(t, path, canonicalSessionPath); method != zipMethodZstd {
		t.Fatalf("canonical session method %d", method)
	}
	if method := archiveZipEntryMethod(t, path, "repositories/hel/untracked.tar"); method != zipMethodZstd {
		t.Fatalf("untracked tar method %d", method)
	}

	verified := archiveMust[VerifiedArchive](t)(ReadArchiveVerified(path))
	payload := archiveMust[[]byte](t)(verified.PayloadByRole(&core.PayloadRole{Kind: core.PayloadRoleGitBundle, RepositoryID: "hel"}))
	if string(payload) != "bundle-hel" {
		t.Fatalf("bundle %q", payload)
	}
}

func archiveNativeDescriptor(t testing.TB, manifest *core.ArchiveManifest) core.PayloadDescriptor {
	t.Helper()
	index := slices.IndexFunc(manifest.Payloads, func(payload core.PayloadDescriptor) bool {
		return payload.Role.Kind == core.PayloadRoleNativeArtifact
	})
	if index < 0 {
		t.Fatal("no native artifact payload")
	}
	return manifest.Payloads[index]
}

func TestWindowsAttachmentManifest(t *testing.T) {
	t.Parallel()
	data := []byte("attached file")
	digest := digestBytes(data)
	portable := core.ArchiveAttachmentDir + "/" + digest
	archiveInput := input()
	archiveInput.Repositories = nil
	archiveInput.NativeArtifacts[0].RelativePath = portable
	archiveInput.NativeArtifacts[0].Data = core.NativeArtifactDataBytes(data)
	manifest, payloads, err := prepareArchive(&archiveInput)
	if err != nil {
		t.Fatal(err)
	}
	write := func(roleDigest string) string {
		// Windows wrote a native separator in the role but a slash in the ZIP entry.
		for i := range manifest.Payloads {
			if manifest.Payloads[i].Path == "native/"+portable {
				manifest.Payloads[i].Role.RelativePath = core.ArchiveAttachmentDir + `\` + roleDigest
			}
		}
		dir := t.TempDir()
		path := filepath.Join(dir, "windows.hel.zip")
		archiveWriteZip(t, path, dir, &manifest, payloads)
		return path
	}
	verified := archiveMust[VerifiedArchiveMetadata](t)(VerifyArchiveStreaming(write(digest)))
	if got := archiveNativeDescriptor(t, &verified.Manifest).Role.RelativePath; got != portable {
		t.Fatalf("attachment role = %q, want %q", got, portable)
	}
	if _, err := VerifyArchiveStreaming(write(digestBytes([]byte("other file")))); err == nil {
		t.Fatal("accepted an attachment role naming a different digest than its ZIP entry")
	}
}

func TestVerifiedPayloadReaderRefusesDescriptorOverLimit(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "bounded.hel.zip")
	archiveInput := input()
	verified := archiveMust[VerifiedArchiveMetadata](t)(WriteArchiveAtomic(path, &archiveInput))
	descriptor := archiveNativeDescriptor(t, &verified.Manifest)

	_, err := ReadVerifiedCheckpointPayload(path, &descriptor, descriptor.Size-1)
	archiveAssertErrorContains(t, err, "exceeds read limit")
}

func TestVerifiedPayloadReaderRejectsTamperedNonShardedDigest(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "digest.hel.zip")
	archiveInput := input()
	verified := archiveMust[VerifiedArchiveMetadata](t)(WriteArchiveAtomic(path, &archiveInput))
	descriptor := archiveNativeDescriptor(t, &verified.Manifest)
	if len(descriptor.Parts) != 0 {
		t.Fatal("native payload is sharded")
	}
	descriptor.Sha256 = strings.Repeat("0", 64)

	_, err := ReadVerifiedCheckpointPayload(path, &descriptor, descriptor.Size)
	archiveAssertErrorContains(t, err, "SHA-256 mismatch")
}

func TestVerifiedPayloadReaderReassemblesShardedPayload(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "sharded-reader.hel.zip")
	archiveInput, native, _ := shardedInput()
	if err := writeArchiveInstalledWithPartSize(path, &archiveInput, testPartBytes); err != nil {
		t.Fatal(err)
	}
	manifest := archiveMust[core.ArchiveManifest](t)(ReadCheckpointManifest(path))
	descriptor := archiveNativeDescriptor(t, &manifest)
	if len(descriptor.Parts) == 0 {
		t.Fatal("native payload is not sharded")
	}

	payload := archiveMust[[]byte](t)(ReadVerifiedCheckpointPayload(path, &descriptor, uint64(len(native))))
	if !bytes.Equal(payload, native) {
		t.Fatal("reassembled payload differs")
	}
}

func TestVerifiedPayloadReaderRefusesIncompleteShardCoverage(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "sharded-coverage.hel.zip")
	archiveInput, _, _ := shardedInput()
	if err := writeArchiveInstalledWithPartSize(path, &archiveInput, testPartBytes); err != nil {
		t.Fatal(err)
	}
	manifest := archiveMust[core.ArchiveManifest](t)(ReadCheckpointManifest(path))
	descriptor := archiveNativeDescriptor(t, &manifest)
	if len(descriptor.Parts) == 0 {
		t.Fatal("native payload is not sharded")
	}
	descriptor.Parts = descriptor.Parts[:len(descriptor.Parts)-1]

	_, err := ReadVerifiedCheckpointPayload(path, &descriptor, descriptor.Size)
	archiveAssertErrorContains(t, err, "payload parts do not cover declared size")
}

// replaceTarPayload replaces a tar payload in an already prepared archive,
// resharding it so the manifest and the payload body stay consistent.
func replaceTarPayload(t testing.TB, manifest *core.ArchiveManifest, payloads []pendingPayload, role core.PayloadRole, tarBytes []byte, partBytes int) {
	t.Helper()
	index := slices.IndexFunc(manifest.Payloads, func(payload core.PayloadDescriptor) bool { return payload.Role == role })
	if index < 0 {
		t.Fatalf("no payload with role %s", payloadRoleDebug(&role))
	}
	descriptor := &manifest.Payloads[index]
	descriptor.Size = uint64(len(tarBytes))
	descriptor.Sha256 = digestBytes(tarBytes)
	descriptor.Parts = planPayloadParts(descriptor.Path, tarBytes, zipMethodZstd, partBytes)
	replacement := *descriptor
	replacement.Parts = slices.Clone(descriptor.Parts)
	payload := &payloads[slices.IndexFunc(payloads, func(payload pendingPayload) bool {
		return payload.descriptor.Path == replacement.Path
	})]
	payload.descriptor = replacement
	payload.data = tarBytes
}

func TestStreamingVerificationParsesAShardedUntrackedTarForSafety(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	path := filepath.Join(directory, "unsafe-sharded-untracked.hel.zip")
	archiveInput, _, _ := shardedInput()
	manifest, payloads, err := prepareArchiveWithPartSize(&archiveInput, testPartBytes)
	if err != nil {
		t.Fatal(err)
	}
	malicious := tarWithFile(".git/config", bytes.Repeat([]byte("unsafe\n"), 2_000), 0o600)
	if len(malicious) <= testPartBytes {
		t.Fatalf("malicious tar is only %d bytes", len(malicious))
	}
	replaceTarPayload(t, &manifest, payloads,
		core.PayloadRole{Kind: core.PayloadRoleGitUntrackedTar, RepositoryID: "hel"}, malicious, testPartBytes)
	archiveWriteZip(t, path, directory, &manifest, payloads)

	_, err = VerifyArchiveStreaming(path)
	archiveAssertErrorContains(t, err, "inside a Git directory")
}

// A restore writes the operation state tar into the Git directory, so the
// verifier must refuse anything in it that is not Git operation state: a
// hook written there would run on the restored clone's next Git command.
func TestStreamingVerificationRefusesOperationStateThatIsNotGitOperationState(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	path := filepath.Join(directory, "unsafe-operation-state.hel.zip")
	archiveInput := input()
	repository := &archiveInput.Repositories[0]
	repository.Metadata.SavedRefs = map[string]string{"refs/heads/feature/hel": strings.Repeat("b", 40)}
	repository.Metadata.GitOperation = &core.SavedGitOperation{Objects: []string{strings.Repeat("c", 40)}}
	repository.OperationPayloads = &GitOperationPayloads{
		ConflictedWorktreeTar: emptyTar(),
		StateTar:              tarWithFile("MERGE_HEAD", []byte(strings.Repeat("c", 40)+"\n"), 0o644),
	}
	manifest, payloads, err := prepareArchive(&archiveInput)
	if err != nil {
		t.Fatal(err)
	}
	replaceTarPayload(t, &manifest, payloads,
		core.PayloadRole{Kind: core.PayloadRoleGitOperationStateTar, RepositoryID: "hel"},
		tarWithFile("hooks/post-checkout", []byte("#!/bin/sh\n"), 0o755), payloadPartBytes)
	archiveWriteZip(t, path, directory, &manifest, payloads)

	_, err = VerifyArchiveStreaming(path)
	archiveAssertErrorContains(t, err, "not Git operation state")
}

// A restore writes the untracked and conflicted tars into the working tree
// and removes the missing unmerged paths there, so none of them may reach
// into the Git directory: a planted hook would run on the restored clone's
// next Git command, and a removed `.git/index` would wreck the clone.
//
// Hard-won: 5a3457a30: restored working-tree paths could write into or remove from `.git`
func TestStreamingVerificationRefusesWorkingTreePathsInsideTheGitDirectory(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	for _, tampered := range []string{"untracked", "conflicted", "missing"} {
		archiveInput := input()
		repository := &archiveInput.Repositories[0]
		repository.Metadata.GitOperation = &core.SavedGitOperation{Objects: []string{strings.Repeat("c", 40)}}
		repository.OperationPayloads = &GitOperationPayloads{
			ConflictedWorktreeTar: emptyTar(),
			StateTar:              tarWithFile("MERGE_HEAD", []byte(strings.Repeat("c", 40)+"\n"), 0o644),
		}
		manifest, payloads, err := prepareArchive(&archiveInput)
		if err != nil {
			t.Fatal(err)
		}
		switch tampered {
		case "untracked":
			replaceTarPayload(t, &manifest, payloads,
				core.PayloadRole{Kind: core.PayloadRoleGitUntrackedTar, RepositoryID: "hel"},
				tarWithFile(".git/hooks/post-checkout", []byte("#!/bin/sh\n"), 0o755), payloadPartBytes)
		case "conflicted":
			replaceTarPayload(t, &manifest, payloads,
				core.PayloadRole{Kind: core.PayloadRoleGitConflictedWorktreeTar, RepositoryID: "hel"},
				tarWithFile(".GIT/hooks/post-checkout", []byte("#!/bin/sh\n"), 0o755), payloadPartBytes)
		default:
			index := filepath.Join(".git", "index")
			manifest.Repositories[0].Metadata.GitOperation = &core.SavedGitOperation{
				Unmerged: []core.SavedUnmergedEntry{{
					Path:   index,
					Stage:  2,
					Mode:   "100644",
					Object: strings.Repeat("c", 40),
				}},
				MissingWorktreePaths: []string{index},
				Objects:              []string{strings.Repeat("c", 40)},
			}
		}
		path := filepath.Join(directory, tampered+".hel.zip")
		archiveWriteZip(t, path, directory, &manifest, payloads)

		_, err = VerifyArchiveStreaming(path)
		if err == nil || !strings.Contains(err.Error(), "inside a Git directory") {
			t.Fatalf("%s: %v", tampered, err)
		}
	}
}

func TestShardedManifestsRejectReorderedOrMissingParts(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	archiveInput, _, _ := shardedInput()

	manifest, payloads, err := prepareArchiveWithPartSize(&archiveInput, testPartBytes)
	if err != nil {
		t.Fatal(err)
	}
	descriptor := &manifest.Payloads[slices.IndexFunc(manifest.Payloads, func(payload core.PayloadDescriptor) bool {
		return len(payload.Parts) > 0
	})]
	descriptor.Parts[0], descriptor.Parts[1] = descriptor.Parts[1], descriptor.Parts[0]
	reordered := filepath.Join(directory, "reordered.hel.zip")
	archiveWriteZip(t, reordered, directory, &manifest, payloads)
	_, err = VerifyArchiveStreaming(reordered)
	archiveAssertErrorContains(t, err, "part 0 has unexpected path")

	manifest, payloads, err = prepareArchiveWithPartSize(&archiveInput, testPartBytes)
	if err != nil {
		t.Fatal(err)
	}
	descriptor = &manifest.Payloads[slices.IndexFunc(manifest.Payloads, func(payload core.PayloadDescriptor) bool {
		return len(payload.Parts) > 0
	})]
	descriptor.Parts = descriptor.Parts[:len(descriptor.Parts)-1]
	truncated := filepath.Join(directory, "truncated.hel.zip")
	archiveWriteZip(t, truncated, directory, &manifest, payloads)
	_, err = VerifyArchiveStreaming(truncated)
	archiveAssertErrorContains(t, err, "parts cover")
}

// legacyPayloadDescriptor is the schema-2 payload type as a build that
// predates sharding sees it: unknown fields are refused.
type legacyPayloadDescriptor struct {
	Path   string           `json:"path"`
	Sha256 string           `json:"sha256"`
	Size   uint64           `json:"size"`
	Mode   uint32           `json:"mode"`
	Role   core.PayloadRole `json:"role"`
}

func decodeLegacyManifest(data []byte) (uint32, []legacyPayloadDescriptor, error) {
	var manifest struct {
		SchemaVersion uint32            `json:"schema_version"`
		Payloads      []json.RawMessage `json:"payloads"`
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		return 0, nil, err
	}
	var payloads []legacyPayloadDescriptor
	for _, raw := range manifest.Payloads {
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.DisallowUnknownFields()
		var payload legacyPayloadDescriptor
		if err := decoder.Decode(&payload); err != nil {
			return 0, nil, err
		}
		payloads = append(payloads, payload)
	}
	return manifest.SchemaVersion, payloads, nil
}

func TestReadersWithoutPartSupportRejectShardedArchives(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	path := filepath.Join(directory, "sharded.hel.zip")
	archiveInput, _, _ := shardedInput()
	if err := writeArchiveInstalledWithPartSize(path, &archiveInput, testPartBytes); err != nil {
		t.Fatal(err)
	}
	manifestBytes := []byte(archiveZipEntryText(t, path, manifestPath))

	// Gate 1: the version an old build compares for equality against 2.
	header := archiveJSONValue(t, manifestBytes).(map[string]any)
	if header["schema_version"] != json.Number(strconv.Itoa(int(core.ArchiveSchemaVersionSharded))) {
		t.Fatalf("schema_version = %v", header["schema_version"])
	}

	// Gate 2: even ignoring the version, the old payload type cannot parse a
	// descriptor that carries parts.
	_, _, err := decodeLegacyManifest(manifestBytes)
	archiveAssertErrorContains(t, err, `unknown field "parts"`)

	// Gate 3: an archive that claims schema 2 while carrying parts, or schema
	// 3 while carrying none, is rejected by this build too.
	manifest, payloads, err := prepareArchiveWithPartSize(&archiveInput, testPartBytes)
	if err != nil {
		t.Fatal(err)
	}
	manifest.SchemaVersion = core.ArchiveSchemaVersion
	downgraded := filepath.Join(directory, "downgraded.hel.zip")
	archiveWriteZip(t, downgraded, directory, &manifest, payloads)
	_, err = ReadArchiveVerified(downgraded)
	archiveAssertErrorContains(t, err, "incompatible Mjolnir archive schema 2; this build requires schema 3")

	// An archive with no sharded payload stays schema 2 and still parses with
	// the old wire types, so small sessions keep full compatibility.
	whole := filepath.Join(directory, "whole.hel.zip")
	wholeInput := input()
	archiveMust[VerifiedArchiveMetadata](t)(WriteArchiveAtomic(whole, &wholeInput))
	schema, legacyPayloads, err := decodeLegacyManifest([]byte(archiveZipEntryText(t, whole, manifestPath)))
	if err != nil {
		t.Fatal(err)
	}
	if schema != core.ArchiveSchemaVersion {
		t.Fatalf("schema = %d", schema)
	}
	if len(legacyPayloads) == 0 {
		t.Fatal("no payloads")
	}
}

func TestACorruptPartFailsTheParallelReadWithThePartName(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "corrupt-part.hel.zip")
	archiveInput, _, _ := shardedInput()
	if err := writeArchiveInstalledWithPartSize(path, &archiveInput, testPartBytes); err != nil {
		t.Fatal(err)
	}

	corrupt := "native/sessions/native-1/rollout.jsonl.helpart.00001"
	archiveOverwriteEntryData(t, path, corrupt, []byte{0xff, 0xff, 0xff, 0xff})

	_, verifyErr := VerifyArchiveStreaming(path)
	_, readErr := ReadArchiveVerified(path)
	for _, err := range []error{verifyErr, readErr} {
		archiveAssertErrorContains(t, err, corrupt)
	}
}

func TestWritingTheSameInputTwiceProducesIdenticalArchives(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	archiveInput, _, _ := shardedInput()
	first := filepath.Join(directory, "first.hel.zip")
	second := filepath.Join(directory, "second.hel.zip")
	if err := writeArchiveInstalledWithPartSize(first, &archiveInput, testPartBytes); err != nil {
		t.Fatal(err)
	}
	if err := writeArchiveInstalledWithPartSize(second, &archiveInput, testPartBytes); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(archiveReadFile(t, first), archiveReadFile(t, second)) {
		t.Fatal("archives differ")
	}
	if !slices.Equal(archiveZipEntryNames(t, first), archiveZipEntryNames(t, second)) {
		t.Fatal("entry names differ")
	}
}

// The manifest an independent clone with saved refs and a stash, and no
// unfinished Git operation, is written with. Archives that carry no operation
// must stay readable by every build that reads clone refs, so this layout may
// not change when operation capture does.
func TestCloneManifestWithoutAGitOperationMatchesGolden(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "clone.hel.zip")
	archiveInput := input()
	metadata := &archiveInput.Repositories[0].Metadata
	metadata.SavedRefs = map[string]string{
		"refs/heads/feature/hel": strings.Repeat("b", 40),
		"refs/tags/v1":           strings.Repeat("c", 40),
	}
	metadata.StashStack = []core.SavedStashEntry{{
		Commit:  strings.Repeat("d", 40),
		Message: "On feature/hel: draft",
	}}
	archiveMust[VerifiedArchiveMetadata](t)(WriteArchiveAtomic(path, &archiveInput))
	core.AssertGolden(t, "testdata", "clone-archive-manifest", archiveZipEntryText(t, path, manifestPath))
}

func TestStreamingVerificationRejectsNoncanonicalCorruption(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "corrupt-native.hel.zip")
	archiveInput := input()
	archiveInput.Repositories = nil
	archiveInput.NativeArtifacts[0].Data = core.NativeArtifactDataBytes("native payload")
	archiveMust[VerifiedArchiveMetadata](t)(WriteArchiveAtomic(path, &archiveInput))

	archiveOverwriteEntryData(t, path, "native/sessions/native-1/rollout.jsonl", []byte("X"))

	if _, err := VerifyArchiveStreaming(path); err == nil {
		t.Fatal("a corrupted native payload verified")
	}
}

func TestStreamingVerificationRejectsUnsafeExtraZipEntry(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "unsafe-extra.hel.zip")
	archiveInput := input()
	manifest, payloads, err := prepareArchive(&archiveInput)
	if err != nil {
		t.Fatal(err)
	}
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	writer := zip.NewWriter(file)
	write := func(name string, mode fs.FileMode, data []byte) {
		header := &zip.FileHeader{Name: name, Method: zip.Deflate}
		if mode != 0 {
			header.SetMode(mode)
		}
		entry, err := writer.CreateHeader(header)
		if err == nil {
			_, err = entry.Write(data)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	write(manifestPath, 0o600, archiveMust[[]byte](t)(archiveSerdeJSONPretty(&manifest)))
	for _, payload := range payloads {
		write(payload.descriptor.Path, fs.FileMode(payload.descriptor.Mode), payload.data)
	}
	write("../escape", 0, []byte("unsafe"))
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	file.Close()

	_, err = VerifyArchiveStreaming(path)
	archiveAssertErrorContains(t, err, "unsafe ZIP entry path")
}

func TestStreamingVerificationParsesUntrackedTarForSafety(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	path := filepath.Join(directory, "unsafe-untracked.hel.zip")
	archiveInput := input()
	manifest, payloads, err := prepareArchive(&archiveInput)
	if err != nil {
		t.Fatal(err)
	}
	malicious := tarWithFile(".git/config", []byte("unsafe"), 0o600)
	descriptor := &manifest.Payloads[slices.IndexFunc(manifest.Payloads, func(payload core.PayloadDescriptor) bool {
		return payload.Role.Kind == core.PayloadRoleGitUntrackedTar && payload.Role.RepositoryID == "hel"
	})]
	descriptor.Size = uint64(len(malicious))
	descriptor.Sha256 = digestBytes(malicious)
	payload := &payloads[slices.IndexFunc(payloads, func(payload pendingPayload) bool {
		return payload.descriptor.Path == descriptor.Path
	})]
	payload.descriptor = *descriptor
	payload.data = malicious
	archiveWriteZip(t, path, directory, &manifest, payloads)

	_, err = VerifyArchiveStreaming(path)
	archiveAssertErrorContains(t, err, "inside a Git directory")
}

// Hard-won: 0d7aa0f1e: streaming restore skipped the whole native digest before mutating targets.
func TestCorruptionIsDetectedByPayloadDigest(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	path := filepath.Join(directory, "session.hel.zip")
	archiveInput := input()
	archiveMust[VerifiedArchiveMetadata](t)(WriteArchiveAtomic(path, &archiveInput))

	archiveOverwriteEntryData(t, path, canonicalSessionPath, []byte("X"))

	if _, err := ReadArchiveVerified(path); err == nil {
		t.Fatal("a corrupted canonical session verified")
	}

	// Keep every part intact but corrupt the whole native digest. Every
	// selective reader must reject it before the caller can mutate a target.
	shardedArchiveInput, _, _ := shardedInput()
	manifest, payloads, err := prepareArchiveWithPartSize(&shardedArchiveInput, testPartBytes)
	if err != nil {
		t.Fatal(err)
	}
	native := &manifest.Payloads[slices.IndexFunc(manifest.Payloads, func(payload core.PayloadDescriptor) bool {
		return payload.Role.Kind == core.PayloadRoleNativeArtifact
	})]
	if len(native.Parts) == 0 {
		t.Fatal("native payload is not sharded")
	}
	native.Sha256 = strings.Repeat("0", 64)
	relative := native.Role.RelativePath
	archiveWriteZip(t, path, directory, &manifest, payloads)
	_, verifyErr := VerifyArchiveStreaming(path)
	_, repositoriesErr := readArchiveRepositories(path)
	for _, err := range []error{verifyErr, repositoriesErr} {
		archiveAssertErrorContains(t, err, "SHA-256 mismatch")
	}
	workspace := filepath.Join(directory, "workspace")
	home := filepath.Join(directory, "harness")
	relay := filepath.Join(directory, "relay")
	nativeFile := filepath.Join(home, filepath.FromSlash(relative))
	if err := os.MkdirAll(workspace, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(nativeFile), 0o777); err != nil {
		t.Fatal(err)
	}
	archiveWriteFile(t, nativeFile, []byte("existing native state"))
	archiveWriteFile(t, filepath.Join(workspace, "keep"), []byte("existing work"))
	for _, restoreNative := range []bool{false, true} {
		err := RestoreCheckpoint(&CheckpointRestoreSpec{
			ArchivePath:         path,
			WorkspaceRoot:       workspace,
			RelayRoot:           relay,
			HarnessHome:         home,
			RestoreRepositories: true,
			RestoreNative:       restoreNative,
			QueuePolicy:         QueueRestorePolicyDiscard,
		}, SystemGit{})
		archiveAssertErrorContains(t, err, "SHA-256 mismatch")
		if got := archiveReadFile(t, nativeFile); string(got) != "existing native state" {
			t.Fatalf("native state changed: %q", got)
		}
		if got := archiveReadFile(t, filepath.Join(workspace, "keep")); string(got) != "existing work" {
			t.Fatalf("workspace changed: %q", got)
		}
		if _, err := os.Stat(relay); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("relay root exists: %v", err)
		}
		if _, err := os.Stat(filepath.Join(workspace, "hel")); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("repository was restored: %v", err)
		}
	}
}

func TestOldAndFutureSchemasAreRejectedExplicitly(t *testing.T) {
	t.Parallel()
	for _, schemaVersion := range []uint32{1, core.ArchiveSchemaVersion + 1} {
		directory := t.TempDir()
		path := filepath.Join(directory, "session.hel.zip")
		archiveInput := input()
		manifest, payloads, err := prepareArchive(&archiveInput)
		if err != nil {
			t.Fatal(err)
		}
		manifest.SchemaVersion = schemaVersion
		archiveWriteZip(t, path, directory, &manifest, payloads)

		_, err = ReadArchiveVerified(path)
		archiveAssertErrorContains(t, err, fmt.Sprintf(
			"incompatible Mjolnir archive schema %d; this build requires schema %d", schemaVersion, core.ArchiveSchemaVersion))
	}
}

func TestSchemaTwoWireRejectsUnknownAndOmittedRequiredFields(t *testing.T) {
	t.Parallel()
	canonical := archiveJSONObject(t, input().CanonicalSession)
	canonical["revision"] = 4
	var snapshot core.CanonicalSessionSnapshot
	if err := json.Unmarshal(archiveMarshal(t, canonical), &snapshot); err == nil {
		t.Fatal("an unknown canonical session field was accepted")
	}

	canonical = archiveJSONObject(t, input().CanonicalSession)
	delete(canonical["session"].(map[string]any), "configuration")
	if err := json.Unmarshal(archiveMarshal(t, canonical), &snapshot); err == nil {
		t.Fatal("a canonical session without its configuration was accepted")
	}

	target := archiveJSONObject(t, input().Target)
	delete(target, "details")
	var targetManifest core.TargetManifest
	if err := json.Unmarshal(archiveMarshal(t, target), &targetManifest); err == nil {
		t.Fatal("a target without details was accepted")
	}

	metadata := archiveJSONObject(t, repositoryFixture("repo").Metadata)
	delete(metadata, "base_commit")
	var repositoryMetadata core.RepositoryMetadata
	if err := json.Unmarshal(archiveMarshal(t, metadata), &repositoryMetadata); err == nil {
		t.Fatal("repository metadata without a base commit was accepted")
	}
}

func TestRepositoryMetadataDefaultsNetworkFieldsForOlderArchives(t *testing.T) {
	t.Parallel()
	metadata := fmt.Sprintf(`{
		"id": "repo",
		"relative_destination": "repo",
		"origin": "https://github.com/example/repo.git",
		"base_commit": "",
		"head_commit": %q,
		"branch": null
	}`, strings.Repeat("b", 40))
	var parsed core.RepositoryMetadata
	if err := json.Unmarshal([]byte(metadata), &parsed); err != nil {
		t.Fatal(err)
	}
	if len(parsed.PushURLs) != 0 {
		t.Fatalf("push URLs %q", parsed.PushURLs)
	}
	if parsed.RemoteWorkspace {
		t.Fatal("remote workspace defaulted to true")
	}
}

func TestContentMatchingIgnoresTheFrontierAndTheActivityWatermark(t *testing.T) {
	t.Parallel()
	archived := input().CanonicalSession
	latched := archived
	// Checkpoint bookkeeping alone moves the frontier and the watermark.
	latched.EventFrontier += 6
	latched.EventFrontierDigest = strings.Repeat("b", 64)
	latched.Session.LastActivityAtMs = archiveRef(int64(9_999))

	if !archived.ContentMatches(&latched) {
		t.Fatal("archived does not match latched")
	}
	if !latched.ContentMatches(&archived) {
		t.Fatal("latched does not match archived")
	}
}

func TestContentMatchingRejectsNewTranscriptQueueOrTitleContent(t *testing.T) {
	t.Parallel()
	archived := input().CanonicalSession

	extraTranscript := archived
	extraTranscript.Transcript = append(slices.Clone(archived.Transcript), core.CanonicalTranscriptItem{
		StableID:        "user-3",
		Position:        3,
		CreatedAtMs:     105,
		LastChangedAtMs: 105,
		Body: core.CanonicalTranscriptBodyUser{
			Content: []json.RawMessage{json.RawMessage(`{"type":"text","text":"again"}`)},
		},
	})
	if archived.ContentMatches(&extraTranscript) {
		t.Fatal("an extra transcript item matched")
	}

	extraPrompt := archived
	extraPrompt.QueuedPrompts = append(slices.Clone(archived.QueuedPrompts), core.CanonicalQueuedPrompt{
		CommandID:  "prompt-5",
		Kind:       core.CanonicalQueuedCommandKind{Kind: core.CanonicalQueuedCommandKindPrompt},
		Content:    []json.RawMessage{json.RawMessage(`{"type":"text","text":"later"}`)},
		QueuedAtMs: 105,
	})
	if archived.ContentMatches(&extraPrompt) {
		t.Fatal("an extra queued prompt matched")
	}

	retitled := archived
	retitled.Session.SessionTitle = archiveRef("Reforge Hel")
	if archived.ContentMatches(&retitled) {
		t.Fatal("a new title matched")
	}

	reconfigured := archived
	reconfigured.Session.Configuration.Values = maps.Clone(archived.Session.Configuration.Values)
	reconfigured.Session.Configuration.Values["reasoning_effort"] = "low"
	if archived.ContentMatches(&reconfigured) {
		t.Fatal("a new configuration matched")
	}

	// A context install can change content without advancing the event frontier.
	withPendingContext := archived
	withPendingContext.PendingPromptContext = archiveRef("hidden notes")
	if archived.ContentMatches(&withPendingContext) {
		t.Fatal("new pending prompt context matched")
	}
}

func archiveAssertNotExists(t testing.TB, path string) {
	t.Helper()
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("%s exists: %v", path, err)
	}
}

func TestCanonicalSessionRejectsDuplicateOrOutOfFrontierItems(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "session.hel.zip")
	invalid := input()
	invalid.CanonicalSession.Transcript[1].StableID = "user-1"
	_, err := WriteArchiveAtomic(path, &invalid)
	archiveAssertErrorContains(t, err, "duplicate canonical transcript item id")

	invalid = input()
	invalid.CanonicalSession.Transcript[1].Position = 5
	_, err = WriteArchiveAtomic(path, &invalid)
	archiveAssertErrorContains(t, err, "beyond event frontier")
	archiveAssertNotExists(t, path)
}

func TestCanonicalSessionRequiresAValidLatestAgentContentOrdinal(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "session.hel.zip")
	invalid := input()
	invalid.CanonicalSession.Transcript[1].LatestContentEventOrdinal = nil
	_, err := WriteArchiveAtomic(path, &invalid)
	archiveAssertErrorContains(t, err, "has no latest content ordinal")

	invalid = input()
	invalid.CanonicalSession.Transcript[1].LatestContentEventOrdinal = archiveRef(uint64(5))
	_, err = WriteArchiveAtomic(path, &invalid)
	archiveAssertErrorContains(t, err, "invalid latest content ordinal")

	invalid = input()
	invalid.CanonicalSession.Transcript[0].LatestContentEventOrdinal = archiveRef(uint64(1))
	_, err = WriteArchiveAtomic(path, &invalid)
	archiveAssertErrorContains(t, err, "non-agent transcript item")
}

func TestCanonicalSessionRejectsAStreamStillOpenAtTheBarrier(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "session.hel.zip")
	invalid := input()
	invalid.CanonicalSession.Transcript[1].Body = core.CanonicalTranscriptBodyAgent{
		Chunks:    []json.RawMessage{json.RawMessage(`{"content":{"type":"text","text":"partial"}}`)},
		Streaming: true,
	}

	_, err := WriteArchiveAtomic(path, &invalid)

	archiveAssertErrorContains(t, err, "still streaming at the checkpoint barrier")
	archiveAssertNotExists(t, path)
}

func TestCanonicalSessionRejectsNonIdleExecutionAtTheBarrier(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "session.hel.zip")
	invalid := input()
	invalid.CanonicalSession.Session.Execution = core.CanonicalExecutionState{
		State: core.CanonicalExecutionStateRunning, StartedAtMs: 105,
	}

	_, err := WriteArchiveAtomic(path, &invalid)

	archiveAssertErrorContains(t, err, "not idle at the checkpoint barrier")
	archiveAssertNotExists(t, path)
}

func TestCanonicalSessionRejectsAnInvalidEventFrontierDigest(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "session.hel.zip")
	invalid := input()
	invalid.CanonicalSession.EventFrontierDigest = strings.Repeat("A", 64)

	_, err := WriteArchiveAtomic(path, &invalid)

	archiveAssertErrorContains(t, err, "64 lowercase hexadecimal characters")
	archiveAssertNotExists(t, path)

	invalid = input()
	invalid.CanonicalSession.EventFrontierDigest = core.EventFrontierGenesisDigest
	_, err = WriteArchiveAtomic(path, &invalid)
	archiveAssertErrorContains(t, err, "frontier and digest are inconsistent")
	archiveAssertNotExists(t, path)
}

func TestCanonicalSessionRejectsUnrestorableQueuedPrompts(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "session.hel.zip")
	invalid := input()
	invalid.CanonicalSession.QueuedPrompts[0].Content = []json.RawMessage{}

	_, err := WriteArchiveAtomic(path, &invalid)
	archiveAssertErrorContains(t, err, "has no content")
	archiveAssertNotExists(t, path)

	invalid.CanonicalSession.QueuedPrompts[0].Content = []json.RawMessage{json.RawMessage(`{"type":"not_an_acp_content_block"}`)}
	_, err = WriteArchiveAtomic(path, &invalid)
	archiveAssertErrorContains(t, err, "has invalid ACP content block 0")
	archiveAssertNotExists(t, path)

	invalid = input()
	invalid.CanonicalSession.QueuedPrompts[0].Kind = core.CanonicalQueuedCommandKind{
		Kind: core.CanonicalQueuedCommandKindSetConfig, Key: "model", Value: "  ",
	}
	_, err = WriteArchiveAtomic(path, &invalid)
	archiveAssertErrorContains(t, err, "is incomplete")
	archiveAssertNotExists(t, path)
}

func TestQueuedEntriesWrittenBeforeConfigChangesLoadAsPrompts(t *testing.T) {
	t.Parallel()
	stored := []byte(`{
		"command_id": "queued-1",
		"content": [{"type": "text", "text": "hello"}],
		"queued_at_ms": 5
	}`)
	var prompt core.CanonicalQueuedPrompt
	if err := json.Unmarshal(stored, &prompt); err != nil {
		t.Fatal(err)
	}
	// Core keeps "prompt" as the kind's zero value, so equality with
	// Rust's Prompt is equality of what the two serialize to.
	archiveAssertSameJSON(t, core.CanonicalQueuedCommandKind{Kind: core.CanonicalQueuedCommandKindPrompt}, prompt.Kind)
	// A prompt entry still serializes exactly as it did before.
	if encoded := archiveMarshal(t, prompt); !reflect.DeepEqual(archiveJSONValue(t, encoded), archiveJSONValue(t, stored)) {
		t.Fatalf("prompt serializes as %s", encoded)
	}

	config := core.CanonicalQueuedPrompt{
		CommandID: "queued-2",
		Kind: core.CanonicalQueuedCommandKind{
			Kind: core.CanonicalQueuedCommandKindSetConfig, Key: "model", Value: "sonnet",
		},
		Content:    []json.RawMessage{json.RawMessage(`{"type":"text","text":"/model sonnet"}`)},
		QueuedAtMs: 6,
	}
	for _, kind := range []core.CanonicalQueuedCommandKind{config.Kind, {Kind: core.CanonicalQueuedCommandKindSetSessionMode, ModeID: "plan"}, {Kind: core.CanonicalQueuedCommandKindRestoreExecutionMode}} {
		config.Kind = kind
		var decoded core.CanonicalQueuedPrompt
		if err := json.Unmarshal(archiveMarshal(t, config), &decoded); err != nil {
			t.Fatal(err)
		}
		archiveAssertSameJSON(t, config, decoded)
		if decoded.Kind != config.Kind {
			t.Fatalf("kind = %+v", decoded.Kind)
		}
	}
}

func TestTraversalIsRejectedBeforeDestinationChanges(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "session.hel.zip")
	archiveWriteFile(t, path, []byte("existing archive"))
	unsafeInput := input()
	unsafeInput.NativeArtifacts[0].RelativePath = "../auth.json"
	if _, err := WriteArchiveAtomic(path, &unsafeInput); err == nil {
		t.Fatal("a traversing native artifact was archived")
	}
	if got := archiveReadFile(t, path); string(got) != "existing archive" {
		t.Fatalf("destination changed: %q", got)
	}
}

func TestCloseVerificationBlocksTeardownOnArchiveFailure(t *testing.T) {
	t.Parallel()
	unsafeInput := input()
	unsafeInput.Repositories[0].Metadata.Origin = "https://secret@github.com/example/hel.git"
	result := CheckpointForClose(filepath.Join(t.TempDir(), "x.hel.zip"), &unsafeInput)
	if result.TeardownAllowed() {
		t.Fatal("teardown allowed after a failed archive")
	}
	if _, ok := result.(CloseVerificationBlocked); !ok {
		t.Fatalf("result = %#v", result)
	}
}

func TestUntrackedTarPreservesExecutableModeAndSafeSymlink(t *testing.T) {
	t.Parallel()
	source := t.TempDir()
	if err := os.MkdirAll(filepath.Join(source, "scripts"), 0o777); err != nil {
		t.Fatal(err)
	}
	tool := filepath.Join(source, "scripts", "tool")
	archiveWriteFile(t, tool, []byte("tool"))
	paths := []byte("scripts/tool\x00")
	if runtime.GOOS != "windows" {
		if err := os.Chmod(tool, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("tool", filepath.Join(source, "scripts", "current")); err != nil {
			t.Fatal(err)
		}
		paths = []byte("scripts/tool\x00scripts/current\x00")
	}
	tarBytes, err := buildUntrackedTar(source, paths, UntrackedFilesInclude, map[string]struct{}{},
		func(GitSnapshotProgress) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if err := validateUntrackedTar(tarBytes); err != nil {
		t.Fatal(err)
	}

	destination := t.TempDir()
	if err := restoreUntrackedTar(destination, tarBytes); err != nil {
		t.Fatal(err)
	}
	if got := archiveReadFile(t, filepath.Join(destination, "scripts", "tool")); string(got) != "tool" {
		t.Fatalf("tool = %q", got)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(filepath.Join(destination, "scripts", "tool"))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o755 {
			t.Fatalf("tool mode %o", info.Mode().Perm())
		}
		target, err := os.Readlink(filepath.Join(destination, "scripts", "current"))
		if err != nil {
			t.Fatal(err)
		}
		if target != "tool" {
			t.Fatalf("link target %q", target)
		}
	}
}

func TestUntrackedTarProgressCanCancelBeforeOpeningTheNextFile(t *testing.T) {
	t.Parallel()
	source := t.TempDir()
	archiveWriteFile(t, filepath.Join(source, "first.txt"), []byte("first"))
	paths := []byte("first.txt\x00missing.txt\x00")
	var mutex sync.Mutex
	var seen [][2]int

	_, err := buildUntrackedTar(source, paths, UntrackedFilesInclude, map[string]struct{}{},
		func(progress GitSnapshotProgress) error {
			file := progress.(GitSnapshotProgressUntrackedFile)
			mutex.Lock()
			seen = append(seen, [2]int{file.Current, file.Total})
			mutex.Unlock()
			if file.Current >= 2 {
				return errors.New("cancelled by test")
			}
			return nil
		})

	archiveAssertErrorContains(t, err, "cancelled by test")
	if want := [][2]int{{1, 2}, {2, 2}}; !slices.Equal(seen, want) {
		t.Fatalf("progress = %v", seen)
	}
}

func archiveTarEntryPaths(t testing.TB, data []byte) []string {
	t.Helper()
	reader := tar.NewReader(bytes.NewReader(data))
	var paths []string
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return paths
		}
		if err != nil {
			t.Fatal(err)
		}
		paths = append(paths, header.Name)
	}
}

func TestGitCollectionIsAbstractedAndRedactsOrigin(t *testing.T) {
	t.Parallel()
	repository := t.TempDir()
	archiveWriteFile(t, filepath.Join(repository, "note.txt"), []byte("keep"))
	archiveWriteFile(t, filepath.Join(repository, ".env"), []byte("SECRET=nope"))
	runner := &collectionGit{payloadStarted: func(string) {}}
	snapshot, err := CollectGitSnapshot(runner, repository, &GitCollectionSpec{
		ID:                  "repo",
		RelativeDestination: "repo",
		History:             GitHistoryModeDeltaFrom(strings.Repeat("a", 40)),
	})
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Metadata.Origin != "https://github.com/example/repo.git" {
		t.Fatalf("origin = %q", snapshot.Metadata.Origin)
	}
	if paths := archiveTarEntryPaths(t, snapshot.UntrackedTar); !slices.Equal(paths, []string{"note.txt", ".env"}) {
		t.Fatalf("untracked paths = %q", paths)
	}
}

func TestGitCollectionBuildsIndependentPayloadsConcurrently(t *testing.T) {
	t.Parallel()
	repository := t.TempDir()
	archiveWriteFile(t, filepath.Join(repository, "note.txt"), []byte("keep"))
	archiveWriteFile(t, filepath.Join(repository, ".env"), []byte("SECRET=nope"))
	var snapshot RepositorySnapshot
	var err error
	var concurrent []string
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		var mu sync.Mutex
		var names []string
		runner := &collectionGit{deltaCount: 1, payloadStarted: func(name string) {
			mu.Lock()
			names = append(names, name)
			mu.Unlock()
			<-release
		}}
		go func() {
			snapshot, err = CollectGitSnapshot(runner, repository, &GitCollectionSpec{
				ID:                  "repo",
				RelativeDestination: "repo",
				History:             GitHistoryModeDeltaFrom(strings.Repeat("a", 40)),
			})
		}()
		// Inspect the blocked commands together, then release every caller
		// even if a payload failed before reaching Git.
		synctest.Wait()
		concurrent = slices.Clone(names)
		close(release)
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(concurrent)
	if !slices.Equal(concurrent, []string{"bundle", "diff-index", "diff-tree", "ls-files"}) {
		t.Errorf("concurrent payloads = %v", concurrent)
	}

	if string(snapshot.CommittedBundle) != "bundle" {
		t.Fatalf("bundle = %q", snapshot.CommittedBundle)
	}
	if string(snapshot.StagedPatch) != "staged" {
		t.Fatalf("staged = %q", snapshot.StagedPatch)
	}
	if string(snapshot.UnstagedPatch) != "unstaged" {
		t.Fatalf("unstaged = %q", snapshot.UnstagedPatch)
	}
}

// Checkpoint work runs with nobody watching the terminal it inherits, so a
// Git child that would ask for a password or a host key has to fail instead
// of holding the checkpoint open until its deadline.
//
// Hard-won: 4e68009d: unattended checkpoint Git could wedge on a credential or host-key prompt.
func TestSystemGitChildrenCannotStopOnAPrompt(t *testing.T) {
	t.Setenv("SSH_ASKPASS_REQUIRE", "")
	if err := os.Unsetenv("SSH_ASKPASS_REQUIRE"); err != nil {
		t.Fatal(err)
	}
	repository := t.TempDir()
	initializeRepository(t, repository)

	// A `!` alias runs through the shell with the environment Git handed its
	// children, so this reports what a real fetch would inherit.
	output, err := SystemGit{}.Run(repository, &GitCommand{
		Arguments: []string{"-c", "alias.helenv=!printenv", "helenv"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if output.Status != 0 {
		t.Fatalf("status %d: %s", output.Status, output.Stderr)
	}

	environment := string(output.Stdout)
	value := func(name string) (string, bool) {
		for _, line := range strings.Split(environment, "\n") {
			if rest, ok := strings.CutPrefix(line, name+"="); ok {
				return rest, true
			}
		}
		return "", false
	}
	if got, _ := value("GIT_TERMINAL_PROMPT"); got != "0" {
		t.Fatalf("GIT_TERMINAL_PROMPT = %q", got)
	}
	if got, _ := value("GIT_NO_LAZY_FETCH"); got != "1" {
		t.Fatalf("GIT_NO_LAZY_FETCH = %q", got)
	}
	for key, want := range map[string]string{"SSH_ASKPASS_REQUIRE": "force", "SSH_ASKPASS": "false", "GCM_INTERACTIVE": "never"} {
		if got, _ := value(key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
}

// Callers read a nonzero status as an answer about the repository, so a
// repository Git cannot enter must not look like one that has, say, no origin.
// Git reports both with status 128.
func TestSystemGitReportsOnlyARepositoryItCannotEnterAsAnError(t *testing.T) {
	t.Parallel()
	temp := t.TempDir()
	plain, file := filepath.Join(temp, "plain"), filepath.Join(temp, "file")
	if err := os.Mkdir(plain, 0o777); err != nil {
		t.Fatal(err)
	}
	archiveWriteFile(t, file, nil)
	command := &GitCommand{
		Arguments: []string{"rev-parse", "--git-dir"},
		Env:       [][2]string{{"LC_ALL", "C"}, {"GIT_CEILING_DIRECTORIES", temp}},
	}
	for _, runner := range []SystemGit{{}, {Context: t.Context()}} {
		for _, path := range []string{filepath.Join(temp, "missing"), file} {
			if output, err := runner.Run(path, command); err == nil || !strings.Contains(err.Error(), "cannot change to") {
				t.Errorf("%s: status %d, error %v", path, output.Status, err)
			}
		}
		output, err := runner.Run(plain, command)
		if err != nil || output.Status != 128 || !strings.Contains(string(output.Stderr), "not a git repository") {
			t.Errorf("a directory without a repository: status %d, stderr %q, error %v", output.Status, output.Stderr, err)
		}
	}
}

func TestMetadataSnapshotRequiresGitHeadButOmitsRepositoryContents(t *testing.T) {
	t.Parallel()
	repository := t.TempDir()
	git(repository, "init", "-q", "-b", "main")
	git(repository, "config", "user.name", "Hel Test")
	git(repository, "config", "user.email", "hel@example.test")
	archiveWriteFile(t, filepath.Join(repository, "tracked.txt"), []byte("base\n"))
	git(repository, "add", ".")
	git(repository, "commit", "-qm", "base")
	archiveWriteFile(t, filepath.Join(repository, "tracked.txt"), []byte("dirty\n"))
	archiveWriteFile(t, filepath.Join(repository, "untracked.txt"), []byte("untracked\n"))
	spec := &GitCollectionSpec{ID: "project", RelativeDestination: "project", History: GitHistoryModeNoBundle{}}

	snapshot, err := CollectGitMetadataSnapshot(SystemGit{}, repository, spec)
	if err != nil {
		t.Fatal(err)
	}

	if snapshot.Metadata.BaseCommit != snapshot.Metadata.HeadCommit {
		t.Fatalf("base %q, head %q", snapshot.Metadata.BaseCommit, snapshot.Metadata.HeadCommit)
	}
	if len(snapshot.CommittedBundle)+len(snapshot.StagedPatch)+len(snapshot.UnstagedPatch)+len(snapshot.UntrackedTar) != 0 {
		t.Fatal("a metadata snapshot carried repository contents")
	}

	if err := os.RemoveAll(filepath.Join(repository, ".git")); err != nil {
		t.Fatal(err)
	}
	_, err = CollectGitMetadataSnapshot(SystemGit{}, repository, spec)
	archiveAssertErrorContains(t, err, "repository has no valid Git HEAD")
}

func TestSessionDeltaBundlesCommitsMissingFromEveryOriginRef(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	origin := filepath.Join(directory, "origin")
	initializeRepository(t, origin)
	commitFile(t, origin, "base.txt", []byte("base\n"), "base")
	git(origin, "checkout", "-q", "-b", "release")
	commitFile(t, origin, "release.txt", []byte("release\n"), "release")
	git(origin, "checkout", "-q", "main")
	source := cloneRepository(t, directory, origin, "source")
	commitFile(t, source, "first.txt", []byte("first\n"), "first")
	commitFile(t, source, "second.txt", []byte("second\n"), "second")
	head := gitLine(source, "rev-parse", "HEAD")

	snapshot, err := CollectGitSnapshot(SystemGit{}, source, &GitCollectionSpec{
		ID: "repo", RelativeDestination: "repo", History: GitHistoryModeSessionDelta{},
	})
	if err != nil {
		t.Fatal(err)
	}

	if len(snapshot.CommittedBundle) == 0 {
		t.Fatal("no committed bundle")
	}
	if snapshot.Metadata.BaseCommit != "" {
		t.Fatalf("base %q", snapshot.Metadata.BaseCommit)
	}
	if snapshot.Metadata.HeadCommit != head {
		t.Fatalf("head %q", snapshot.Metadata.HeadCommit)
	}

	destination := cloneRepository(t, directory, origin, "restored")
	if err := RestoreGitSnapshot(SystemGit{}, destination, &snapshot); err != nil {
		t.Fatal(err)
	}

	if got := gitLine(destination, "rev-parse", "HEAD"); got != head {
		t.Fatalf("HEAD %q", got)
	}
	if got := gitLine(destination, "rev-list", "--count", "HEAD", "--not", "--remotes=origin"); got != "2" {
		t.Fatalf("commits beyond origin: %s", got)
	}
	archiveAssertNotExists(t, filepath.Join(destination, "release.txt"))
}

// Origin's fetch refspecs, not the path refs/remotes/origin/, tell which
// remote-tracking refs hold what origin has: a checkout can fetch origin
// elsewhere, leaving stale refs at the path (#3013).
func TestSessionDeltaExcludesWhatOriginsFetchRefspecsTrack(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	origin := filepath.Join(directory, "origin")
	initializeRepository(t, origin)
	commitFile(t, origin, "base.txt", []byte("base\n"), "base")
	source := cloneRepository(t, directory, origin, "source")
	// refs/remotes/origin/main stays behind at base.
	git(source, "config", "--replace-all", "remote.origin.fetch", "+refs/heads/*:refs/remotes/custom/*")
	commitFile(t, origin, "upstream.txt", []byte("upstream\n"), "upstream")
	git(source, "fetch", "-q", "origin")
	git(source, "reset", "-q", "--hard", "refs/remotes/custom/main")
	// Origin has everything below the session's commit, and nothing
	// more is needed to restore it.
	want := []string{gitLine(source, "rev-parse", "HEAD")}
	commitFile(t, source, "session.txt", []byte("session\n"), "session work")
	head := gitLine(source, "rev-parse", "HEAD")

	snapshot, err := CollectGitSnapshot(SystemGit{}, source, &GitCollectionSpec{
		ID: "repo", RelativeDestination: "repo", History: GitHistoryModeSessionDelta{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := bundlePrerequisites(t, snapshot.CommittedBundle); !slices.Equal(got, want) {
		t.Fatalf("snapshot bundle requires %q, want %q", got, want)
	}
	exported, exportErr := SessionBundleBytes(SystemGit{}, source, nil, nil, true, nil)
	if exportErr != nil {
		t.Fatal(exportErr)
	}
	if got := bundlePrerequisites(t, exported); !slices.Equal(got, want) {
		t.Fatalf("exported bundle requires %q, want %q", got, want)
	}
	destination := cloneRepository(t, directory, origin, "restored")
	if err := RestoreGitSnapshot(SystemGit{}, destination, &snapshot); err != nil {
		t.Fatal(err)
	}
	if got := gitLine(destination, "rev-parse", "HEAD"); got != head {
		t.Fatalf("HEAD %q, want %q", got, head)
	}
}

// A session whose HEAD origin already has still saves its review refs, which
// can point at origin's commits too, and its linked worktrees' commits beyond
// what origin's fetch refspecs track.
func TestSessionDeltaWithNothingBeyondOriginSavesReviewRefsAndWorktrees(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	origin := filepath.Join(directory, "origin")
	initializeRepository(t, origin)
	commitFile(t, origin, "base.txt", []byte("base\n"), "base")
	source := cloneRepository(t, directory, origin, "source")
	git(source, "config", "--replace-all", "remote.origin.fetch", "+refs/heads/*:refs/remotes/custom/*")
	commitFile(t, origin, "upstream.txt", []byte("upstream\n"), "upstream")
	git(source, "fetch", "-q", "origin")
	git(source, "reset", "-q", "--hard", "refs/remotes/custom/main")
	upstream := gitLine(source, "rev-parse", "HEAD")
	spec := &GitCollectionSpec{ID: "repo", RelativeDestination: "repo", History: GitHistoryModeSessionDelta{}}

	reviewed := "refs/mj/reviewed/" + gitLine(source, "rev-parse", "HEAD^{tree}")
	git(source, "update-ref", reviewed, upstream)
	snapshot, err := CollectGitSnapshot(SystemGit{}, source, spec)
	if err != nil {
		t.Fatal(err)
	}
	fresh := cloneRepository(t, directory, origin, "fresh")
	if _, listed := bundledRefs(t, fresh, snapshot.CommittedBundle); listed[reviewed] != upstream {
		t.Fatalf("the bundle holds %v, not the review ref", listed)
	}
	git(source, "update-ref", "-d", reviewed)

	// Only the linked worktrees inside the checkout are its own.
	linked := filepath.Join(source, "linked")
	git(source, "worktree", "add", "-q", "--detach", linked)
	commitFile(t, linked, "linked.txt", []byte("linked work\n"), "linked work")
	linkedHead := gitLine(linked, "rev-parse", "HEAD")
	snapshot, err = CollectGitSnapshot(SystemGit{}, source, spec)
	if err != nil {
		t.Fatal(err)
	}
	if got := bundlePrerequisites(t, snapshot.CommittedBundle); !slices.Equal(got, []string{upstream}) {
		t.Fatalf("the bundle requires %q, want %q", got, upstream)
	}
	bundle, listed := bundledRefs(t, fresh, snapshot.CommittedBundle)
	if !slices.Contains(slices.Collect(maps.Values(listed)), linkedHead) {
		t.Fatalf("the bundle holds %v, not the linked worktree's commit", listed)
	}
	git(fresh, "bundle", "verify", bundle)
}

// bundlePrerequisites are the commits a Git bundle requires, from its
// header, sorted.
func bundlePrerequisites(t *testing.T, bundle []byte) []string {
	t.Helper()
	header, _, found := bytes.Cut(bundle, []byte("\n\n"))
	if !found {
		t.Fatal("the bundle has no header")
	}
	var prerequisites []string
	for _, line := range strings.Split(string(header), "\n") {
		if rest, ok := strings.CutPrefix(line, "-"); ok {
			oid, _, _ := strings.Cut(rest, " ")
			prerequisites = append(prerequisites, oid)
		}
	}
	slices.Sort(prerequisites)
	return prerequisites
}

// archiveXorshiftBytes is count bytes of the xorshift sequence the Rust fixtures
// draw incompressible content from.
func archiveXorshiftBytes(state uint64, count int) []byte {
	output := make([]byte, count)
	for index := range output {
		state ^= state << 13
		state ^= state >> 7
		state ^= state << 17
		output[index] = byte(state)
	}
	return output
}

func TestManagedCloneSnapshotRestoresSecondaryBranchAndFullStashStack(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	origin := filepath.Join(directory, "origin")
	initializeRepository(t, origin)
	commitFile(t, origin, "tracked.txt", []byte("base\n"), "base")
	base := gitLine(origin, "rev-parse", "HEAD")
	source := cloneRepository(t, directory, origin, "source")
	git(source, "switch", "-q", "-c", "side")
	commitFile(t, source, "side.bin", archiveXorshiftBytes(1, 100_000), "side work")
	sideTip := gitLine(source, "rev-parse", "HEAD")
	git(source, "tag", "-a", "side-tag", "-m", "side tag")
	git(source, "switch", "-q", "main")
	commitFile(t, source, "main.txt", []byte("main work\n"), "main work")
	// Two adjacent entries for an ordinary root commit under the stashes, as
	// a manual update-ref and a removed entry between them leave it. The
	// oldest has an empty message, so the reflog ends in a tab.
	git(source, "update-ref", "--create-reflog", "refs/stash", base)
	git(source, "update-ref", "-m", "side", "refs/stash", sideTip)
	git(source, "update-ref", "-m", "ordinary again", "refs/stash", base)
	git(source, "reflog", "delete", "--rewrite", "refs/stash@{1}")
	archiveWriteFile(t, filepath.Join(source, "tracked.txt"), []byte("first stash\n"))
	git(source, "stash", "push", "-q", "-m", "first")
	archiveWriteFile(t, filepath.Join(source, "tracked.txt"), []byte("second stash\n"))
	git(source, "stash", "push", "-q", "-m", "second")
	stashLatest := gitLine(source, "rev-parse", "stash@{0}")
	stashOlder := gitLine(source, "rev-parse", "stash@{1}")
	// An entry with an empty message, and two adjacent entries that name the
	// same commit, as `git stash drop` can leave them.
	git(source, "update-ref", "refs/stash", stashOlder)
	git(source, "update-ref", "--create-reflog", "-m", "third", "refs/stash", stashLatest)
	git(source, "stash", "drop", "-q", "stash@{2}")
	sourceStash := gitLine(source, "stash", "list", "--format=%H %gs")
	archiveWriteFile(t, filepath.Join(source, "tracked.txt"), []byte("working change\n"))

	snapshot, err := CollectGitSnapshot(SystemGit{}, source, &GitCollectionSpec{
		ID: "repo", RelativeDestination: "repo", History: GitHistoryModeCloneFrom(base),
	})
	if err != nil {
		t.Fatal(err)
	}
	var stashCommits []string
	for _, entry := range snapshot.Metadata.StashStack {
		stashCommits = append(stashCommits, entry.Commit)
	}
	if !slices.Equal(stashCommits, []string{stashLatest, stashOlder, stashOlder, base, base}) {
		t.Fatalf("stash stack %q", stashCommits)
	}
	if snapshot.Metadata.SavedRefs["refs/heads/side"] != sideTip {
		t.Fatalf("saved side %q", snapshot.Metadata.SavedRefs["refs/heads/side"])
	}
	if len(snapshot.CommittedBundle) == 0 {
		t.Fatal("no committed bundle")
	}

	destination := cloneRepository(t, directory, origin, "restored")
	if err := RestoreGitSnapshot(SystemGit{}, destination, &snapshot); err != nil {
		t.Fatal(err)
	}
	for _, arguments := range [][]string{
		{"status", "--porcelain=v1", "-z"},
		{"rev-parse", "HEAD"},
		{"ls-files", "--stage", "-z"},
	} {
		if !bytes.Equal(git(destination, arguments...), git(source, arguments...)) {
			t.Fatalf("%q differs", arguments)
		}
	}
	if got := archiveReadFile(t, filepath.Join(destination, "main.txt")); string(got) != checkedOut(t, destination, "main.txt", []byte("main work\n")) {
		t.Fatalf("main.txt = %q", got)
	}
	if got := gitLine(destination, "rev-parse", "refs/heads/side"); got != sideTip {
		t.Fatalf("side = %q", got)
	}
	archiveAssertNotExists(t, filepath.Join(destination, "side.bin"))
	if got := gitLine(destination, "stash", "list", "--format=%H %gs"); got != sourceStash {
		t.Fatalf("stash list %q, want %q", got, sourceStash)
	}
	// `git stash list` skips a reflog entry that names no commit; reading each
	// entry by position does not.
	for index, commit := range stashCommits {
		if got := gitLine(destination, "rev-parse", fmt.Sprintf("refs/stash@{%d}", index)); got != commit {
			t.Fatalf("refs/stash@{%d} = %q, want %q", index, got, commit)
		}
	}
	if got := archiveReadFile(t, filepath.Join(destination, "tracked.txt")); string(got) != "working change\n" {
		t.Fatalf("tracked.txt = %q", got)
	}
	if gitLine(destination, "rev-parse", "refs/tags/side-tag") != gitLine(source, "rev-parse", "refs/tags/side-tag") {
		t.Fatal("side-tag differs")
	}
}

// An interrupted storeStash can leave refs/stash on a tree. Git then lists
// none of the stashes under it, so capture fails, naming the ref and the
// command that repairs it, rather than saving a stash stack without them.
func TestManagedCloneSnapshotRefusesAStashRefOnATree(t *testing.T) {
	t.Parallel()
	const restore = "git reflog delete --updateref --rewrite refs/stash@{0}"
	const remove = "git update-ref -d refs/stash"
	for _, reflog := range []string{"none", "tree only", "over stashes"} {
		directory := t.TempDir()
		origin := filepath.Join(directory, "origin")
		initializeRepository(t, origin)
		commitFile(t, origin, "tracked.txt", []byte("base\n"), "base")
		base := gitLine(origin, "rev-parse", "HEAD")
		source := cloneRepository(t, directory, origin, "source")
		tree := gitLine(source, "rev-parse", "HEAD^{tree}")
		repair := remove
		var previous string
		switch reflog {
		case "none":
			git(source, "update-ref", "refs/stash", tree)
		case "tree only":
			git(source, "update-ref", "--create-reflog", "refs/stash", tree)
		case "over stashes":
			for _, content := range []string{"first stash\n", "second stash\n"} {
				archiveWriteFile(t, filepath.Join(source, "tracked.txt"), []byte(content))
				git(source, "stash", "push", "-q", "-m", content)
			}
			previous = gitLine(source, "rev-parse", "refs/stash")
			// A manual update-ref of a tree over the stashes.
			tree = gitLine(source, "rev-parse", "refs/stash^{tree}")
			git(source, "update-ref", "refs/stash", tree)
			repair = restore
		}

		_, err := CollectGitSnapshot(SystemGit{}, source, &GitCollectionSpec{
			ID: "repo", RelativeDestination: "repo", History: GitHistoryModeCloneFrom(base),
		})
		if err == nil || !strings.Contains(err.Error(), "refs/stash names "+tree) || !strings.Contains(err.Error(), repair) {
			t.Fatalf("reflog %s: capture error %v, want the repair %q", reflog, err, repair)
		}
		if previous != "" {
			if got := gitLine(source, "rev-parse", "refs/stash@{1}"); got != previous {
				t.Fatalf("refs/stash@{1} = %q, want %s", got, previous)
			}
		}
	}
}

// A stash ref whose reflog has expired is still the stash `git stash apply`
// uses, so a clone snapshot keeps it, as a workspace snapshot does.
func TestManagedCloneSnapshotKeepsAStashRefWithoutReflogEntries(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	origin := filepath.Join(directory, "origin")
	initializeRepository(t, origin)
	commitFile(t, origin, "tracked.txt", []byte("base\n"), "base")
	base := gitLine(origin, "rev-parse", "HEAD")
	source := cloneRepository(t, directory, origin, "source")
	archiveWriteFile(t, filepath.Join(source, "tracked.txt"), []byte("stash retained by ref\n"))
	git(source, "stash", "push", "-q", "-m", "retained stash")
	stash := gitLine(source, "rev-parse", "refs/stash")
	git(source, "reflog", "expire", "--expire=all", "refs/stash")
	if got := gitLine(source, "stash", "list"); got != "" {
		t.Fatalf("stash list %q", got)
	}

	snapshot, err := CollectGitSnapshot(SystemGit{}, source, &GitCollectionSpec{
		ID: "repo", RelativeDestination: "repo", History: GitHistoryModeCloneFrom(base),
	})
	if err != nil {
		t.Fatal(err)
	}
	destination := cloneRepository(t, directory, origin, "restored")
	if err := RestoreGitSnapshot(SystemGit{}, destination, &snapshot); err != nil {
		t.Fatal(err)
	}
	if got := gitLine(destination, "rev-parse", "refs/stash"); got != stash {
		t.Fatalf("restored stash %q, want %s", got, stash)
	}
	git(destination, "stash", "apply", "-q")
	if got := archiveReadFile(t, filepath.Join(destination, "tracked.txt")); string(got) != checkedOut(t, destination, "tracked.txt", []byte("stash retained by ref\n")) {
		t.Fatalf("tracked.txt = %q", got)
	}
}

// mainScope is the scope name of a main worktree's session-start refs, and
// nonCommitTip a private ref that names a bare tree or a tag rather than a
// commit.
const (
	mainScope    = "refs/mj/review-baseline"
	nonCommitTip = "refs/mj/non-commit-tip"
)

// Hard-won: 0fefbee48: review refs disappeared when a checkpoint moved its checkout.
func TestReviewRefsRoundTripWithNonCommitTipsAndRestoreConflicts(t *testing.T) {
	t.Parallel()
	for _, metadataOnly := range []bool{false, true} {
		for _, tagged := range []bool{false, true} {
			directory := t.TempDir()
			origin := filepath.Join(directory, "origin")
			initializeRepository(t, origin)
			commitFile(t, origin, "tracked", []byte("base\n"), "base")
			head := gitLine(origin, "rev-parse", "HEAD")
			source := cloneRepository(t, directory, origin, "source")
			archiveWriteFile(t, filepath.Join(source, "tracked"), []byte("baseline only\n"))
			tree := fixtureTreeWithEdit(source, "tracked")
			git(source, "checkout", "--", "tracked")
			point := tree
			var err error
			if tagged {
				point, err = RecordReviewPoint(SystemGit{}, source, &ReviewPoint{
					Tree: tree, Head: archiveRef(head), Session: archiveRef("moving"),
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			reviewed := "refs/mj/reviewed/" + gitLine(source, "rev-parse", "HEAD^{tree}")
			overridden := strings.Replace(reviewed, "refs/mj/reviewed/", "refs/mj/overridden/", 1)
			stackedReviewed := strings.Replace(reviewed, "refs/mj/reviewed/", "refs/mj/reviewed-stacked/abc/", 1)
			stackedOverridden := strings.Replace(reviewed, "refs/mj/reviewed/", "refs/mj/overridden-stacked/abc/", 1)
			start := fmt.Sprintf("refs/mj/session-start/%s/%s",
				digestBytes([]byte("moving")), digestBytes([]byte(mainScope)))
			refs := [][2]string{
				{reviewed, head}, {overridden, head}, {stackedReviewed, head}, {stackedOverridden, head},
				{start, head}, {nonCommitTip, point},
			}
			for _, ref := range refs {
				git(source, "update-ref", ref[0], ref[1])
			}
			spec := &GitCollectionSpec{ID: "repo", RelativeDestination: "repo", History: GitHistoryModeCloneFrom(head)}
			var snapshot RepositorySnapshot
			if metadataOnly {
				snapshot, err = CollectGitMetadataSnapshot(SystemGit{}, source, spec)
			} else {
				snapshot, err = CollectGitSnapshot(SystemGit{}, source, spec)
			}
			if err != nil {
				t.Fatal(err)
			}
			if (len(snapshot.CommittedBundle) == 0) != metadataOnly {
				t.Fatalf("bundle of %d bytes, metadata only %v", len(snapshot.CommittedBundle), metadataOnly)
			}
			destination := source
			if metadataOnly {
				for name := range snapshot.Metadata.SavedRefs {
					git(source, "update-ref", "-d", name)
				}
			} else {
				destination = cloneRepository(t, directory, origin, "restored")
			}
			if err := RestoreGitSnapshot(SystemGit{}, destination, &snapshot); err != nil {
				t.Fatal(err)
			}
			for _, ref := range refs {
				if got := gitLine(destination, "rev-parse", ref[0]); got != ref[1] {
					t.Fatalf("%s = %q, want %q", ref[0], got, ref[1])
				}
			}
			if got := git(destination, "show", tree+":tracked"); string(got) != "baseline only\n" {
				t.Fatalf("tree content %q", got)
			}
			// A reviewed tree may be recorded at a different equivalent commit;
			// another session's start must remain untouched during restore.
			git(destination, "commit", "--allow-empty", "-qm", "equivalent reviewed tree")
			later := gitLine(destination, "rev-parse", "HEAD")
			git(destination, "update-ref", reviewed, later)
			git(destination, "update-ref", overridden, later)
			git(destination, "update-ref", stackedReviewed, later)
			git(destination, "update-ref", stackedOverridden, later)
			git(destination, "update-ref", start, later)
			otherStart := fmt.Sprintf("refs/mj/session-start/%s/other", digestBytes([]byte("other")))
			git(destination, "update-ref", otherStart, later)
			if tagged {
				newer, err := RecordReviewPoint(SystemGit{}, destination, &ReviewPoint{
					Tree: tree, Head: archiveRef(later), Session: archiveRef("moving"),
				})
				if err != nil {
					t.Fatal(err)
				}
				git(destination, "update-ref", nonCommitTip, newer)
			}
			conflicting := snapshot
			conflicting.Metadata.SavedRefs = maps.Clone(snapshot.Metadata.SavedRefs)
			conflicting.Metadata.SavedRefs[otherStart] = head
			if _, err := restoreGitSnapshotForSession(SystemGit{}, destination, &conflicting, archiveRef("moving"), true); err != nil {
				t.Fatal(err)
			}
			for _, ref := range [][2]string{
				{reviewed, later}, {overridden, later}, {stackedReviewed, later}, {stackedOverridden, later},
				{start, head}, {otherStart, later},
			} {
				if got := gitLine(destination, "rev-parse", ref[0]); got != ref[1] {
					t.Fatalf("%s = %q, want %q", ref[0], got, ref[1])
				}
			}
			// A tip the destination already holds is not replaced.
			tip := gitLine(destination, "rev-parse", nonCommitTip)
			if (tip == point) != !tagged {
				t.Fatalf("tip %s, point %s, tagged %v", tip, point, tagged)
			}
		}
	}
}

func TestSessionStartsAndExplicitReviewBasesFollowWorktreeNames(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	origin := filepath.Join(directory, "origin")
	initializeRepository(t, origin)
	commitFile(t, origin, "tracked", []byte("base\n"), "base")
	base := gitLine(origin, "rev-parse", "HEAD")
	linked := filepath.Join(directory, "linked")
	git(origin, "worktree", "add", "-q", "-b", "session", linked)
	scope, err := SessionStartScope(SystemGit{}, linked)
	if err != nil {
		t.Fatal(err)
	}
	if scope != "refs/mj/worktrees/linked/review-baseline" {
		t.Fatalf("scope %q", scope)
	}
	start := fmt.Sprintf("refs/mj/session-start/%s/%s", digestBytes([]byte("moving")), digestBytes([]byte(scope)))
	git(linked, "update-ref", start, base)
	commitFile(t, linked, "reviewed.txt", []byte("reviewed\n"), "reviewed")
	reviewed := gitLine(linked, "rev-parse", "HEAD")
	git(linked, "update-ref", PushReviewBaseRef(scope), reviewed)
	stackedBase, err := PushReviewBaseStackedRef(scope, "abc")
	if err != nil {
		t.Fatal(err)
	}
	git(linked, "update-ref", stackedBase, reviewed)
	snapshot, err := CollectGitSnapshot(SystemGit{}, linked, &GitCollectionSpec{
		ID:                  "repo",
		RelativeDestination: "repo",
		History:             GitHistoryModeCloneFrom(base),
		OriginOverride:      archiveRef(origin),
	})
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Metadata.ReviewBaselineRef == nil || *snapshot.Metadata.ReviewBaselineRef != scope {
		t.Fatalf("review baseline ref %v", snapshot.Metadata.ReviewBaselineRef)
	}
	destination := cloneRepository(t, directory, origin, "destination")
	if _, err := restoreGitSnapshotForSession(SystemGit{}, destination, &snapshot, archiveRef("moving"), false); err != nil {
		t.Fatal(err)
	}
	relocatedStart := fmt.Sprintf("refs/mj/session-start/%s/%s", digestBytes([]byte("moving")), digestBytes([]byte(mainScope)))
	if got := gitLine(destination, "rev-parse", relocatedStart); got != base {
		t.Fatalf("relocated start %q", got)
	}
	relocatedBase := PushReviewBaseRef(mainScope)
	if got := gitLine(destination, "rev-parse", relocatedBase); got != reviewed {
		t.Fatalf("relocated base %q", got)
	}
	relocatedStacked, err := PushReviewBaseStackedRef(mainScope, "abc")
	if err != nil {
		t.Fatal(err)
	}
	if got := gitLine(destination, "rev-parse", relocatedStacked); got != reviewed {
		t.Fatalf("relocated stacked base %q", got)
	}
	git(destination, "update-ref", relocatedStacked, base)
	// A selection already made in the destination belongs to that worktree.
	git(destination, "update-ref", relocatedBase, base)
	if err := RestoreGitSnapshot(SystemGit{}, destination, &snapshot); err != nil {
		t.Fatal(err)
	}
	if got := gitLine(destination, "rev-parse", relocatedBase); got != base {
		t.Fatalf("relocated base %q after restore", got)
	}
	if got := gitLine(destination, "rev-parse", relocatedStacked); got != base {
		t.Fatalf("relocated stacked base %q after restore", got)
	}
}

// Hard-won: 38f041c03: a metadata-only capture whose only refs/mj ref was a dropped pin restored as a full snapshot.
func TestAMetadataOnlyCaptureWithoutReviewRefsNeverRestoresContents(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	origin := filepath.Join(directory, "origin")
	initializeRepository(t, origin)
	commitFile(t, origin, "tracked", []byte("base\n"), "base")
	source := cloneRepository(t, directory, origin, "source")
	captured := gitLine(source, "rev-parse", "HEAD")
	tree := gitLine(source, "rev-parse", "HEAD^{tree}")
	git(source, "update-ref", mainScope, tree)
	snapshot, err := CollectGitMetadataSnapshot(SystemGit{}, source, &GitCollectionSpec{
		ID: "repo", RelativeDestination: "repo", History: GitHistoryModeNoBundle{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Metadata.SavedRefs) != 0 {
		t.Fatalf("saved refs %v", snapshot.Metadata.SavedRefs)
	}
	if !snapshot.Metadata.ReviewRefsMetadataOnly {
		t.Fatal("not metadata only")
	}

	// The user keeps working; a restore with contents must not move them back.
	commitFile(t, source, "tracked", []byte("later\n"), "later")
	later := gitLine(source, "rev-parse", "HEAD")
	if later == captured {
		t.Fatal("HEAD did not move")
	}
	if err := RestoreGitSnapshot(SystemGit{}, source, &snapshot); err != nil {
		t.Fatal(err)
	}
	if got := gitLine(source, "rev-parse", "HEAD"); got != later {
		t.Fatalf("HEAD %q", got)
	}
	if got := archiveReadFile(t, filepath.Join(source, "tracked")); string(got) != "later\n" {
		t.Fatalf("tracked = %q", got)
	}
}

// Hard-won: 0c78ec89f: capture and restore migrated, copied or wrote review baseline pins in the user's repository.
func TestCaptureAndRestoreLeaveARepositorysOldReviewPinsAlone(t *testing.T) {
	t.Parallel()
	for _, metadataOnly := range []bool{false, true} {
		directory := t.TempDir()
		origin := filepath.Join(directory, "origin")
		initializeRepository(t, origin)
		commitFile(t, origin, "tracked", []byte("base\n"), "base")
		head := gitLine(origin, "rev-parse", "HEAD")
		source := cloneRepository(t, directory, origin, "source")
		linked := filepath.Join(directory, "linked")
		git(source, "worktree", "add", "-q", "-b", "session", linked)
		point := func(session string) string {
			id, err := RecordReviewPoint(SystemGit{}, source, &ReviewPoint{
				Tree:    gitLine(source, "rev-parse", "HEAD^{tree}"),
				Head:    archiveRef(head),
				Session: archiveRef(session),
			})
			if err != nil {
				t.Fatal(err)
			}
			return id
		}
		current := point("moving")
		legacy := point("legacy")
		start := fmt.Sprintf("refs/mj/session-start/%s/%s", digestBytes([]byte("moving")), digestBytes([]byte(mainScope)))
		// The pins an older release left, under both names, and a start that
		// is live state.
		for _, ref := range [][2]string{
			{mainScope, current},
			{"refs/mj/worktrees/linked/review-baseline", current},
			{"refs/hel/review-baseline", legacy},
			{"refs/hel/worktrees/linked/review-baseline", legacy},
			{start, head},
		} {
			git(source, "update-ref", ref[0], ref[1])
		}
		refs := func(repository string) string {
			return gitLine(repository, "for-each-ref", "--format=%(refname) %(objectname)")
		}
		beforeCapture := refs(source)
		spec := &GitCollectionSpec{ID: "repo", RelativeDestination: "repo", History: GitHistoryModeCloneFrom(head)}

		var snapshot RepositorySnapshot
		var err error
		if metadataOnly {
			snapshot, err = CollectGitMetadataSnapshot(SystemGit{}, source, spec)
		} else {
			snapshot, err = CollectGitSnapshot(SystemGit{}, source, spec)
		}
		if err != nil {
			t.Fatal(err)
		}

		if refs(source) != beforeCapture {
			t.Fatal("capture wrote to the repository")
		}
		if _, ok := snapshot.Metadata.SavedRefs[start]; !ok {
			t.Fatalf("start not saved: %v", snapshot.Metadata.SavedRefs)
		}
		for name := range snapshot.Metadata.SavedRefs {
			if strings.Contains(name, "review-baseline") {
				t.Fatalf("a pin was carried: %v", snapshot.Metadata.SavedRefs)
			}
		}
		destination := source
		if !metadataOnly {
			destination = cloneRepository(t, directory, origin, "restored")
		}
		beforeRestore := refs(destination)
		if _, err := restoreGitSnapshotForSession(SystemGit{}, destination, &snapshot, archiveRef("moving"), true); err != nil {
			t.Fatal(err)
		}
		afterRestore := refs(destination)
		if metadataOnly {
			if afterRestore != beforeRestore {
				t.Fatal("restore wrote to the repository")
			}
		} else {
			for _, line := range strings.Split(afterRestore, "\n") {
				if strings.Contains(line, "review-baseline") {
					t.Fatalf("restore wrote a pin into the destination: %s", line)
				}
			}
			if got := gitLine(destination, "rev-parse", start); got != head {
				t.Fatalf("start %q", got)
			}
		}
	}
}

// Hard-won: 0c78ec89f: an old checkpoint that carried a review baseline pin must still restore without writing it.
func TestAnOldCheckpointCarryingAReviewBaselinePinRestoresWithoutIt(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	origin := filepath.Join(directory, "origin")
	initializeRepository(t, origin)
	commitFile(t, origin, "tracked", []byte("base\n"), "base")
	head := gitLine(origin, "rev-parse", "HEAD")
	source := cloneRepository(t, directory, origin, "source")
	start := fmt.Sprintf("refs/mj/session-start/%s/%s", digestBytes([]byte("moving")), digestBytes([]byte(mainScope)))
	git(source, "update-ref", start, head)
	snapshot, err := CollectGitSnapshot(SystemGit{}, source, &GitCollectionSpec{
		ID: "repo", RelativeDestination: "repo", History: GitHistoryModeCloneFrom(head),
	})
	if err != nil {
		t.Fatal(err)
	}
	// What an older release wrote: the pin among the saved refs, whose object
	// may have been garbage-collected since.
	missing := strings.Repeat("0", 40)
	if snapshot.Metadata.SavedRefs == nil {
		snapshot.Metadata.SavedRefs = map[string]string{}
	}
	snapshot.Metadata.SavedRefs[mainScope] = missing
	snapshot.Metadata.SavedRefs["refs/mj/worktrees/linked/review-baseline"] = missing
	snapshot.Metadata.ReviewBaselineRef = archiveRef(mainScope)

	destination := cloneRepository(t, directory, origin, "restored")
	if _, err := restoreGitSnapshotForSession(SystemGit{}, destination, &snapshot, archiveRef("moving"), true); err != nil {
		t.Fatal(err)
	}

	if got := gitLine(destination, "rev-parse", start); got != head {
		t.Fatalf("start %q", got)
	}
	if got := gitLine(destination, "for-each-ref", "refs/mj/review-baseline", "refs/mj/worktrees"); got != "" {
		t.Fatalf("pins written: %q", got)
	}
}

// Hard-won: 7414cc74: updating the checked-out branch first staged added files as deletions.
func TestManagedCloneRestoreMatchesHeadIndexAndWorktree(t *testing.T) {
	t.Parallel()
	for _, detached := range []bool{false, true} {
		for _, dirty := range []bool{false, true} {
			directory := t.TempDir()
			origin := filepath.Join(directory, "origin")
			initializeRepository(t, origin)
			commitFile(t, origin, "tracked", []byte("base\n"), "base")
			commitFile(t, origin, "deleted", []byte("remove me\n"), "old file")
			base := gitLine(origin, "rev-parse", "HEAD")
			source := cloneRepository(t, directory, origin, "source")
			commitFile(t, source, "added", []byte("new committed file\n"), "add file")
			git(source, "rm", "deleted")
			git(source, "commit", "-qm", "delete file")
			if detached {
				git(source, "checkout", "--detach")
			}
			if dirty {
				archiveWriteFile(t, filepath.Join(source, "tracked"), []byte("staged\n"))
				git(source, "add", "tracked")
				archiveWriteFile(t, filepath.Join(source, "tracked"), []byte("unstaged\n"))
				archiveWriteFile(t, filepath.Join(source, "untracked"), []byte("untracked\n"))
			}
			snapshot, err := CollectGitSnapshot(SystemGit{}, source, &GitCollectionSpec{
				ID: "repo", RelativeDestination: "repo", History: GitHistoryModeCloneFrom(base),
			})
			if err != nil {
				t.Fatal(err)
			}
			destination := cloneRepository(t, directory, origin, "destination")
			if err := RestoreGitSnapshot(SystemGit{}, destination, &snapshot); err != nil {
				t.Fatal(err)
			}
			for _, arguments := range [][]string{
				{"rev-parse", "HEAD"},
				{"status", "--porcelain=v1", "-z"},
				{"ls-files", "--stage", "-z"},
				{"diff", "--binary"},
				{"diff", "--cached", "--binary"},
				{"rev-parse", "--abbrev-ref", "HEAD"},
			} {
				if !bytes.Equal(git(destination, arguments...), git(source, arguments...)) {
					t.Fatalf("%q, detached=%v, dirty=%v", arguments, detached, dirty)
				}
			}
			if !bytes.Equal(archiveReadFile(t, filepath.Join(destination, "tracked")), archiveReadFile(t, filepath.Join(source, "tracked"))) {
				t.Fatal("tracked differs")
			}
			// Committed and unchanged since: Git checks it out.
			if got := archiveReadFile(t, filepath.Join(destination, "added")); string(got) != checkedOut(t, destination, "added", []byte("new committed file\n")) {
				t.Fatalf("added = %q", got)
			}
			archiveAssertNotExists(t, filepath.Join(destination, "deleted"))
			if dirty {
				if got := archiveReadFile(t, filepath.Join(destination, "untracked")); string(got) != "untracked\n" {
					t.Fatalf("untracked = %q", got)
				}
			}
		}
	}
}

// Provisioning must fetch a local repository's history before restoring into
// it: the delta bundle carries only the commits origin lacks.
func TestSessionDeltaRestoreRequiresTheFetchedOriginHistory(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	origin := filepath.Join(directory, "origin")
	initializeRepository(t, origin)
	commitFile(t, origin, "base.txt", []byte("base\n"), "base")
	source := cloneRepository(t, directory, origin, "source")
	commitFile(t, source, "session.txt", []byte("session\n"), "session work")
	head := gitLine(source, "rev-parse", "HEAD")
	snapshot, err := CollectGitSnapshot(SystemGit{}, source, &GitCollectionSpec{
		ID: "repo", RelativeDestination: "repo", History: GitHistoryModeSessionDelta{},
	})
	if err != nil {
		t.Fatal(err)
	}

	destination := filepath.Join(directory, "target")
	initializeRepository(t, destination)
	err = RestoreGitSnapshot(SystemGit{}, destination, &snapshot)
	archiveAssertErrorContains(t, err, "import committed delta bundle")

	git(destination, "remote", "add", "origin", origin)
	git(destination, "fetch", "-q", "origin")
	if err := RestoreGitSnapshot(SystemGit{}, destination, &snapshot); err != nil {
		t.Fatal(err)
	}

	if got := gitLine(destination, "rev-parse", "HEAD"); got != head {
		t.Fatalf("HEAD %q", got)
	}
	if got := archiveReadFile(t, filepath.Join(destination, "session.txt")); string(got) != checkedOut(t, destination, "session.txt", []byte("session\n")) {
		t.Fatalf("session.txt = %q", got)
	}
}

func TestSessionDeltaErrorsWithoutOriginRefs(t *testing.T) {
	t.Parallel()
	source := t.TempDir()
	initializeRepository(t, source)
	commitFile(t, source, "base.txt", []byte("base\n"), "base")

	_, err := CollectGitSnapshot(SystemGit{}, source, &GitCollectionSpec{
		ID: "repo", RelativeDestination: "repo", History: GitHistoryModeSessionDelta{},
	})

	archiveAssertErrorContains(t, err, "repository has no origin refs to delta against")
}

func TestDeltaFromErrorsWhenTheBaseIsUnresolvable(t *testing.T) {
	t.Parallel()
	source := t.TempDir()
	initializeRepository(t, source)
	commitFile(t, source, "old.txt", []byte("old\n"), "old root")

	_, err := CollectGitSnapshot(SystemGit{}, source, &GitCollectionSpec{
		ID: "repo", RelativeDestination: "repo", History: GitHistoryModeDeltaFrom("refs/hel/missing"),
	})
	archiveAssertErrorContains(t, err, "delta base refs/hel/missing is unresolvable")

	oldHead := gitLine(source, "rev-parse", "HEAD")
	git(source, "checkout", "-q", "--orphan", "rewritten")
	git(source, "rm", "-q", "-rf", ".")
	commitFile(t, source, "new.txt", []byte("new root\n"), "new root")
	_, err = CollectGitSnapshot(SystemGit{}, source, &GitCollectionSpec{
		ID: "repo", RelativeDestination: "repo", History: GitHistoryModeDeltaFrom(oldHead),
	})
	archiveAssertErrorContains(t, err, fmt.Sprintf("delta base %s is unresolvable", oldHead))
}

func TestNoBundleSnapshotCarriesDirtyStateWithoutCommittedHistory(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	origin := filepath.Join(directory, "origin")
	initializeRepository(t, origin)
	commitFile(t, origin, "tracked.txt", []byte("base\n"), "base")
	commitFile(t, origin, "dirty.txt", []byte("clean\n"), "clean")
	source := cloneRepository(t, directory, origin, "source")
	archiveWriteFile(t, filepath.Join(source, "staged.txt"), []byte("staged\n"))
	git(source, "add", "staged.txt")
	archiveWriteFile(t, filepath.Join(source, "dirty.txt"), []byte("dirty\n"))
	archiveWriteFile(t, filepath.Join(source, "new.txt"), []byte("untracked\n"))
	head := gitLine(source, "rev-parse", "HEAD")

	snapshot, err := CollectGitSnapshot(SystemGit{}, source, &GitCollectionSpec{
		ID:                  "repo",
		RelativeDestination: "repo",
		History:             GitHistoryModeNoBundle{},
		OriginOverride:      archiveRef("mj-local:repo"),
	})
	if err != nil {
		t.Fatal(err)
	}

	if len(snapshot.CommittedBundle) != 0 {
		t.Fatal("a committed bundle was captured")
	}
	if snapshot.Metadata.Origin != "mj-local:repo" {
		t.Fatalf("origin %q", snapshot.Metadata.Origin)
	}
	if snapshot.Metadata.BaseCommit != head {
		t.Fatalf("base %q", snapshot.Metadata.BaseCommit)
	}
	if len(snapshot.StagedPatch) == 0 || len(snapshot.UnstagedPatch) == 0 || len(snapshot.UntrackedTar) == 0 {
		t.Fatal("dirty state is missing")
	}

	destination := cloneRepository(t, directory, origin, "restored")
	git(destination, "checkout", "-q", "--detach", "HEAD")
	if err := RestoreGitSnapshot(SystemGit{}, destination, &snapshot); err != nil {
		t.Fatal(err)
	}

	if got := gitLine(destination, "rev-parse", "HEAD"); got != head {
		t.Fatalf("HEAD %q", got)
	}
	if got := gitLine(destination, "symbolic-ref", "--short", "HEAD"); got != "main" {
		t.Fatalf("branch %q", got)
	}
	if got := archiveReadFile(t, filepath.Join(destination, "dirty.txt")); string(got) != "dirty\n" {
		t.Fatalf("dirty.txt = %q", got)
	}
	if got := archiveReadFile(t, filepath.Join(destination, "new.txt")); string(got) != "untracked\n" {
		t.Fatalf("new.txt = %q", got)
	}
	status := string(git(destination, "status", "--short"))
	for _, line := range []string{"A  staged.txt", " M dirty.txt", "?? new.txt"} {
		if !strings.Contains(status, line) {
			t.Fatalf("%q missing from %s", line, status)
		}
	}
}

func TestRestoreWithoutABundleReportsAnUnreachableCommitActionably(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	origin := filepath.Join(directory, "origin")
	initializeRepository(t, origin)
	commitFile(t, origin, "base.txt", []byte("base\n"), "base")
	source := cloneRepository(t, directory, origin, "source")
	commitFile(t, source, "local.txt", []byte("local\n"), "local only")
	snapshot, err := CollectGitSnapshot(SystemGit{}, source, &GitCollectionSpec{
		ID: "repo", RelativeDestination: "repo", History: GitHistoryModeNoBundle{},
	})
	if err != nil {
		t.Fatal(err)
	}

	destination := cloneRepository(t, directory, origin, "restored")
	err = RestoreGitSnapshot(SystemGit{}, destination, &snapshot)

	archiveAssertErrorContains(t, err, "must be reachable from the repository's origin")
}

// Hard-won: #1384: a registered nested worktree failed with an unidentified untracked file type.
func TestNestedWorktreeCheckpointNamesTheDirectoryAndExplicitScratchExclusion(t *testing.T) {
	t.Parallel()
	source := t.TempDir()
	initializeRepository(t, source)
	commitFile(t, source, "tracked.txt", []byte("base\n"), "base")
	base := gitLine(source, "rev-parse", "HEAD")
	// An independent clone is a different repository: its work cannot travel
	// in this one's snapshot. (A linked worktree of this repository can.)
	nested := ".mj/csharp-parity/bin-src"
	git(source, "clone", "--no-hardlinks", ".", nested)
	archiveWriteFile(t, filepath.Join(source, filepath.FromSlash(nested), "valuable.txt"), []byte("nested work\n"))
	spec := &GitCollectionSpec{ID: "repo", RelativeDestination: "repo", History: GitHistoryModeDeltaFrom(base)}
	_, err := CollectGitSnapshot(SystemGit{}, source, spec)
	if err == nil {
		t.Fatal("a nested repository was checkpointed")
	}
	message := err.Error()
	for _, text := range []string{
		"nested Git repository directory",
		filepath.Join(source, filepath.FromSlash(nested)),
		".git/info/exclude",
		"preserve its work separately",
	} {
		if !strings.Contains(message, text) {
			t.Fatalf("%q missing from %s", text, message)
		}
	}
	archiveWriteFile(t, filepath.Join(source, ".git", "info", "exclude"), []byte("/"+nested+"/\n"))
	snapshot, err := CollectGitSnapshot(SystemGit{}, source, spec)
	if err != nil {
		t.Fatal(err)
	}
	if paths := archiveTarEntryPaths(t, snapshot.UntrackedTar); len(paths) != 0 {
		t.Fatalf("untracked paths %q", paths)
	}
	if got := archiveReadFile(t, filepath.Join(source, filepath.FromSlash(nested), "valuable.txt")); string(got) != "nested work\n" {
		t.Fatalf("nested work = %q", got)
	}
}

// Hard-won: b63fedbf31: checkpoint filename filtering silently discarded untracked files.
func TestSystemGitRoundTripRestoresCommitsIndexWorktreeAndUntracked(t *testing.T) {
	t.Parallel()
	source := t.TempDir()
	git(source, "init", "-q", "-b", "main")
	git(source, "config", "user.name", "Hel Test")
	git(source, "config", "user.email", "hel@example.test")
	// Exercise every fixture file regardless of the host's global ignore list.
	git(source, "config", "core.excludesFile", "")
	git(source, "remote", "add", "origin", "https://github.com/example/repo.git")
	archiveWriteFile(t, filepath.Join(source, "tracked.txt"), []byte("base\n"))
	archiveWriteFile(t, filepath.Join(source, "dirty.txt"), []byte("clean\n"))
	git(source, "add", ".")
	git(source, "commit", "-qm", "base")
	base := strings.TrimSpace(string(git(source, "rev-parse", "HEAD")))
	archiveWriteFile(t, filepath.Join(source, "tracked.txt"), []byte("committed\n"))
	git(source, "commit", "-qam", "delta")
	archiveWriteFile(t, filepath.Join(source, "staged.txt"), []byte("staged\n"))
	git(source, "add", "staged.txt")
	archiveWriteFile(t, filepath.Join(source, "dirty.txt"), []byte("dirty\n"))
	archiveWriteFile(t, filepath.Join(source, "new.txt"), []byte("untracked\n"))
	configurationFiles := []string{"config.json", ".env", "auth.toml", "credentials/notes.txt"}
	if err := os.MkdirAll(filepath.Join(source, "credentials"), 0o777); err != nil {
		t.Fatal(err)
	}
	for _, relative := range configurationFiles {
		archiveWriteFile(t, filepath.Join(source, filepath.FromSlash(relative)), []byte(relative))
	}

	snapshot, err := CollectGitSnapshot(SystemGit{}, source, &GitCollectionSpec{
		ID: "repo", RelativeDestination: "repo", History: GitHistoryModeDeltaFrom(base),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.CommittedBundle) == 0 {
		t.Fatal("no committed bundle")
	}
	if snapshot.Metadata.BaseCommit != base {
		t.Fatalf("base %q", snapshot.Metadata.BaseCommit)
	}

	destinationParent := t.TempDir()
	destination := filepath.Join(destinationParent, "restore")
	git(destinationParent, "clone", "-q", source, destination)
	git(destination, "reset", "--hard", base)
	if err := RestoreGitSnapshot(SystemGit{}, destination, &snapshot); err != nil {
		t.Fatal(err)
	}

	for path, want := range map[string]string{
		"tracked.txt": checkedOut(t, destination, "tracked.txt", []byte("committed\n")),
		"dirty.txt":   "dirty\n",
		"new.txt":     "untracked\n",
	} {
		if got := archiveReadFile(t, filepath.Join(destination, path)); string(got) != want {
			t.Fatalf("%s = %q", path, got)
		}
	}
	status := string(git(destination, "status", "--short"))
	for _, line := range []string{"A  staged.txt", " M dirty.txt", "?? new.txt"} {
		if !strings.Contains(status, line) {
			t.Fatalf("%q missing from %s", line, status)
		}
	}
	for _, relative := range configurationFiles {
		if got := archiveReadFile(t, filepath.Join(destination, filepath.FromSlash(relative))); string(got) != relative {
			t.Fatalf("untracked file %s was not preserved", relative)
		}
	}
}

// Hard-won: #1542: adding base retention must preserve pinless legacy archive restores.
func TestRemoteWorkspaceRestoreKeepsPublishedHistoryPushURLsAndDirtyState(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	origin := filepath.Join(directory, "origin")
	initializeRepository(t, origin)
	commitFile(t, origin, "base.txt", []byte("base\n"), "base")
	commitFile(t, origin, "dirty.txt", []byte("initial\n"), "track dirty fixture")
	base := gitLine(origin, "rev-parse", "HEAD")
	upstream := filepath.Join(directory, "upstream.git")
	git(directory, "init", "--bare", "-q", upstream)
	source := cloneRepository(t, directory, origin, "source")
	git(source, "remote", "set-url", "--add", "--push", "origin", upstream)
	git(source, "switch", "-q", "-c", "mj/remote-session")
	git(source, "config", "--local", "mj.remoteWorkspace", "true")
	git(source, "config", "--local", "mj.baseCommit", base)
	commitFile(t, source, "session.txt", []byte("published session\n"), "session work")
	head := gitLine(source, "rev-parse", "HEAD")
	git(source, "push", "-q", "origin", "HEAD:refs/heads/mj/remote-session")
	// A fetch or push may advance an origin-tracking ref after publication.
	// The managed checkpoint still measures from its immutable launch base.
	git(source, "update-ref", "refs/remotes/origin/main", head)

	// The transport fixtures above are local; archived managed provenance
	// uses the network destinations a real provisioned workspace carries.
	git(source, "remote", "set-url", "origin", "https://fetch.example.test/repo.git")
	git(source, "config", "--replace-all", "remote.origin.pushurl", "https://push.example.test/repo.git")
	large := bytes.Repeat([]byte("x"), 128*1024)
	archiveWriteFile(t, filepath.Join(source, "staged.txt"), large)
	git(source, "add", "staged.txt")
	archiveWriteFile(t, filepath.Join(source, "dirty.txt"), large)
	archiveWriteFile(t, filepath.Join(source, "untracked.txt"), large)

	snapshot, err := CollectGitSnapshot(SystemGit{}, source, &GitCollectionSpec{
		ID: "repo", RelativeDestination: "repo", History: GitHistoryModeDeltaFrom(base),
	})
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Metadata.RemoteWorkspace = true
	if snapshot.Metadata.BaseCommit != base {
		t.Fatalf("base %q", snapshot.Metadata.BaseCommit)
	}
	if !slices.Equal(snapshot.Metadata.PushURLs, []string{"https://push.example.test/repo.git"}) {
		t.Fatalf("push URLs %q", snapshot.Metadata.PushURLs)
	}
	if len(snapshot.CommittedBundle) == 0 {
		t.Fatal("no committed bundle")
	}
	for name, payload := range map[string][]byte{
		"staged": snapshot.StagedPatch, "unstaged": snapshot.UnstagedPatch, "untracked": snapshot.UntrackedTar,
	} {
		if len(payload) <= 64*1024 {
			t.Fatalf("%s payload is only %d bytes", name, len(payload))
		}
	}

	destination := cloneRepository(t, directory, origin, "restored")
	if err := RestoreGitSnapshot(SystemGit{}, destination, &snapshot); err != nil {
		t.Fatal(err)
	}
	for _, check := range [][]string{
		{head, "rev-parse", "HEAD"},
		{"https://fetch.example.test/repo.git", "config", "remote.origin.url"},
		{"https://push.example.test/repo.git", "config", "--get-all", "remote.origin.pushurl"},
		{"true", "config", "mj.remoteWorkspace"},
		{base, "config", "mj.baseCommit"},
		{base, "rev-parse", core.HistoryCutoffBaseRef},
		{"current", "config", "push.default"},
		{"true", "config", "push.autoSetupRemote"},
	} {
		if got := gitLine(destination, check[1:]...); got != check[0] {
			t.Fatalf("git %q = %q, want %q", check[1:], got, check[0])
		}
	}
	for _, path := range []string{"staged.txt", "dirty.txt", "untracked.txt"} {
		if !bytes.Equal(archiveReadFile(t, filepath.Join(destination, path)), large) {
			t.Fatalf("%s differs", path)
		}
	}
	remoteBase, err := RemoteWorkspaceBase(SystemGit{}, destination)
	if err != nil {
		t.Fatal(err)
	}
	if remoteBase == nil || *remoteBase != base {
		t.Fatalf("remote workspace base %v", remoteBase)
	}
	repeated, err := CollectGitSnapshot(SystemGit{}, destination, &GitCollectionSpec{
		ID: "repo", RelativeDestination: "repo", History: GitHistoryModeDeltaFrom(base),
	})
	if err != nil {
		t.Fatal(err)
	}
	if repeated.Metadata.HeadCommit != head {
		t.Fatalf("repeated head %q", repeated.Metadata.HeadCommit)
	}
	if len(repeated.CommittedBundle) == 0 {
		t.Fatal("no repeated bundle")
	}
	if !bytes.Equal(repeated.StagedPatch, snapshot.StagedPatch) || !bytes.Equal(repeated.UnstagedPatch, snapshot.UnstagedPatch) {
		t.Fatal("repeated patches differ")
	}
	// A pre-retention archive can restore HEAD while its unrelated launch
	// commit is no longer available at origin or in the archived delta.
	abandoned := cloneRepository(t, directory, origin, "old-launch")
	commitFile(t, abandoned, "abandoned.txt", []byte("old launch\n"), "abandoned launch base")
	missingBase := gitLine(abandoned, "rev-parse", "HEAD")
	legacySnapshot := snapshot
	legacySnapshot.Metadata.BaseCommit = missingBase
	if len(legacySnapshot.Metadata.SavedRefs) != 0 {
		t.Fatalf("saved refs %v", legacySnapshot.Metadata.SavedRefs)
	}
	legacyInput := input()
	legacyInput.Bundle.PrimaryRepository = "repo"
	legacyInput.Repositories = []RepositorySnapshot{legacySnapshot}
	legacyArchive := filepath.Join(directory, "old-workspace.hel.zip")
	archiveMust[VerifiedArchiveMetadata](t)(WriteArchiveAtomic(legacyArchive, &legacyInput))
	legacyWorkspace := filepath.Join(directory, "legacy-restored")
	if err := os.MkdirAll(legacyWorkspace, 0o777); err != nil {
		t.Fatal(err)
	}
	legacyDestination := cloneRepository(t, legacyWorkspace, origin, "repo")
	missing, err := SystemGit{}.Run(legacyDestination, &GitCommand{
		Arguments: []string{"rev-parse", "--verify", "--quiet", missingBase + "^{commit}"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if missing.Status != 1 {
		t.Fatalf("missing base status %d", missing.Status)
	}
	if err := RestoreRepositories(legacyArchive, legacyWorkspace, SystemGit{}); err != nil {
		t.Fatal(err)
	}
	for _, check := range [][]string{
		{head, "rev-parse", "HEAD"},
		{missingBase, "config", "mj.baseCommit"},
		{"true", "config", "mj.remoteWorkspace"},
	} {
		if got := gitLine(legacyDestination, check[1:]...); got != check[0] {
			t.Fatalf("git %q = %q, want %q", check[1:], got, check[0])
		}
	}
	if !bytes.Equal(archiveReadFile(t, filepath.Join(legacyDestination, "dirty.txt")), large) {
		t.Fatal("dirty.txt differs")
	}
	absentRef, err := SystemGit{}.Run(legacyDestination, &GitCommand{
		Arguments: []string{"show-ref", "--verify", "--quiet", core.HistoryCutoffBaseRef},
	})
	if err != nil {
		t.Fatal(err)
	}
	if absentRef.Status != 1 {
		t.Fatalf("base ref status %d", absentRef.Status)
	}
}

func objectFiles(t *testing.T, root string) []string {
	t.Helper()
	var files []string
	var collect func(directory string)
	collect = func(directory string) {
		entries, err := os.ReadDir(directory)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			path := filepath.Join(directory, entry.Name())
			if entry.IsDir() {
				collect(path)
			} else {
				files = append(files, path)
			}
		}
	}
	collect(filepath.Join(root, ".git", "objects"))
	slices.Sort(files)
	return files
}

func TestEmptyTreeIDDiffsWithoutWritingAnObjectInEitherGitObjectFormat(t *testing.T) {
	t.Parallel()
	for _, format := range []string{"sha1", "sha256"} {
		root := t.TempDir()
		git(root, "init", "-q", "--object-format="+format)
		git(root, "config", "user.name", "Mjolnir Test")
		git(root, "config", "user.email", "test@example.com")
		// As in initializeRepository: the commit's detached maintenance
		// would add and remove objects/maintenance.lock under the listing.
		git(root, "config", "maintenance.auto", "false")
		git(root, "config", "gc.auto", "0")
		commitFile(t, root, "tracked.txt", []byte("base\n"), "base")

		current := gitLine(root, "rev-parse", "HEAD^{tree}")
		before := objectFiles(t, root)
		empty, err := EmptyTreeID(SystemGit{}, root)
		if err != nil {
			t.Fatal(err)
		}
		patch, err := DiffBetweenTrees(SystemGit{}, root, nil, current)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(patch, "new file mode") || !strings.Contains(patch, "+base") {
			t.Fatalf("%s", patch)
		}
		numstat, err := NumstatBetweenTrees(SystemGit{}, root, empty, current)
		if err != nil {
			t.Fatal(err)
		}
		if string(numstat) != "1\t0\ttracked.txt\x00" {
			t.Fatalf("numstat = %q", numstat)
		}
		if after := objectFiles(t, root); !slices.Equal(after, before) {
			t.Fatalf("%s: objects %q, before %q", format, after, before)
		}
	}
}

func TestASessionDiffShowsTrackedAndUntrackedWorkAgainstTheRecordedBase(t *testing.T) {
	t.Parallel()
	repository := t.TempDir()
	initializeRepository(t, repository)
	commitFile(t, repository, "tracked.txt", []byte("base\n"), "base")
	base := gitLine(repository, "rev-parse", "HEAD")
	git(repository, "config", "mj.remoteWorkspace", "true")
	git(repository, "config", "mj.baseCommit", base)

	// Work the agent committed, work it left staged, and a new file it never
	// told Git about all belong in what the session produced.
	commitFile(t, repository, "tracked.txt", []byte("changed\n"), "work")
	archiveWriteFile(t, filepath.Join(repository, "untracked.txt"), []byte("new\n"))

	details, err := SessionDiffDetails(SystemGit{}, repository, nil, nil, []string{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(details.Diff, "tracked.txt |") || !strings.Contains(details.Diff, "untracked.txt (untracked)") {
		t.Fatalf("the diff covers committed and untracked work: %s", details.Diff)
	}
	if details.HeadDescendsFromBase == nil || !*details.HeadDescendsFromBase {
		t.Fatalf("head descends from base: %v", details.HeadDescendsFromBase)
	}

	// Amending the base commit itself leaves HEAD on history the base is not
	// part of, so the diff carries changes the session did not write.
	git(repository, "reset", "--hard", base)
	git(repository, "commit", "--amend", "-m", "rewritten")
	if gitLine(repository, "rev-parse", "HEAD") == base {
		t.Fatal("HEAD did not move")
	}
	rewritten, err := SessionDiffDetails(SystemGit{}, repository, nil, nil, []string{})
	if err != nil {
		t.Fatal(err)
	}
	if rewritten.HeadDescendsFromBase == nil || *rewritten.HeadDescendsFromBase {
		t.Fatalf("head descends from base: %v", rewritten.HeadDescendsFromBase)
	}
}

// Hard-won: #1083: mj diff hashed untracked files into the user's .git/objects
func TestASessionDiffFromASubdirectoryCoversTheCheckoutWithoutWritingObjects(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	initializeRepository(t, root)
	text := "-tracked.txt"
	special := "literal[1].txt"
	if runtime.GOOS != "windows" {
		special = ":(glob)literal[1].txt"
	}
	commitFile(t, root, text, []byte("base\n"), "base")
	commitFile(t, root, special, []byte("second\n"), "second")
	commitFile(t, root, "blob.dat", []byte("\x00before"), "binary")
	commitFile(t, root, ".gitignore", []byte("ignored.txt\n"), "ignore")
	// Allow a textconv cache in the repository; diff must not run the driver.
	commitFile(t, root, ".gitattributes", []byte("-tracked.txt diff=example\n"), "attributes")
	git(root, "config", "diff.example.textconv", "echo converted")
	git(root, "config", "diff.example.cachetextconv", "true")
	git(root, "config", "diff.autoRefreshIndex", "true")
	if err := os.Chtimes(filepath.Join(root, ".gitignore"), time.Time{}, time.Unix(1, 0)); err != nil {
		t.Fatal(err)
	}
	docs := filepath.Join(root, "docs")
	if err := os.Mkdir(docs, 0o777); err != nil {
		t.Fatal(err)
	}
	archiveWriteFile(t, filepath.Join(docs, "draft.md"), []byte("untracked in docs\n"))
	archiveWriteFile(t, filepath.Join(root, "ignored.txt"), []byte("ignored\n"))
	for number := 500; number >= 0; number-- {
		archiveWriteFile(t, filepath.Join(root, fmt.Sprintf("note-%03d.txt", number)), []byte("untracked\n"))
	}
	var edited strings.Builder
	for i := range 2500 {
		fmt.Fprintf(&edited, "edited line %04d from the root even when invoked in docs\n", i)
	}
	archiveWriteFile(t, filepath.Join(root, text), []byte(edited.String()))
	archiveWriteFile(t, filepath.Join(root, special), []byte("changes to a literal special path\n"))
	archiveWriteFile(t, filepath.Join(root, "blob.dat"), []byte("\x00after"))
	before := objectFiles(t, root)
	index := archiveReadFile(t, filepath.Join(root, ".git", "index"))

	summary, err := SessionDiffDetails(SystemGit{}, docs, archiveRef("HEAD"), nil, []string{})
	if err != nil {
		t.Fatal(err)
	}
	if summary.UntrackedTotal == nil || *summary.UntrackedTotal != 502 {
		t.Fatalf("untracked total %v", summary.UntrackedTotal)
	}
	if len(summary.UntrackedFiles) != 500 {
		t.Fatalf("%d untracked files listed", len(summary.UntrackedFiles))
	}
	if first := summary.UntrackedFiles[0]; first != "docs/draft.md" {
		t.Fatalf("first untracked %q", first)
	}
	if last := summary.UntrackedFiles[len(summary.UntrackedFiles)-1]; last != "note-498.txt" {
		t.Fatalf("last untracked %q", last)
	}
	for _, line := range []string{"docs/draft.md (untracked)", "... and 2 more untracked files", "3 files changed"} {
		if !strings.Contains(summary.Diff, line) {
			t.Fatalf("%s missing: %s", line, summary.Diff)
		}
	}
	if strings.Contains(summary.Diff, "ignored.txt") {
		t.Fatalf("ignored file listed: %s", summary.Diff)
	}
	files := slices.Clone(summary.TrackedFiles)
	byPath := func(a, b DiffStatFile) int { return strings.Compare(a.Path, b.Path) }
	slices.SortFunc(files, byPath)
	expectedFiles := []DiffStatFile{
		{Path: text, Insertions: archiveRef[uint64](2500), Deletions: archiveRef[uint64](1), Binary: false},
		{Path: special, Insertions: archiveRef[uint64](1), Deletions: archiveRef[uint64](1), Binary: false},
		{Path: "blob.dat", Insertions: nil, Deletions: nil, Binary: true},
	}
	slices.SortFunc(expectedFiles, byPath)
	if !reflect.DeepEqual(files, expectedFiles) {
		t.Fatalf("tracked files %+v", files)
	}

	patch, err := SessionDiffDetails(SystemGit{}, docs, archiveRef("HEAD"), nil, []string{text, special, "blob.dat"})
	if err != nil {
		t.Fatal(err)
	}
	expected := git(root, "-c", "diff.autoRefreshIndex=false", "--literal-pathspecs", "diff", "--binary",
		"--no-ext-diff", "--no-textconv", "HEAD", "--", text, special, "blob.dat")
	if len(expected) <= 64*1024 {
		t.Fatalf("the patch must exceed one pipe buffer, got %d bytes", len(expected))
	}
	if !bytes.Equal([]byte(patch.Diff), expected) {
		t.Fatalf("patch differs from git diff:\n%s", patch.Diff)
	}
	if !strings.Contains(patch.Diff, "GIT binary patch") {
		t.Fatalf("no binary patch: %s", patch.Diff)
	}
	if patch.UntrackedTotal != nil {
		t.Fatalf("untracked total %v", *patch.UntrackedTotal)
	}
	if len(patch.TrackedFiles) != 0 || len(patch.UntrackedFiles) != 0 {
		t.Fatalf("patch carries a summary: %+v %+v", patch.TrackedFiles, patch.UntrackedFiles)
	}

	exported, err := SessionDiffPatch(SystemGit{}, docs, archiveRef("HEAD"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if exported != patch.Diff {
		t.Fatal("the exported patch differs from the selected-path patch")
	}

	for _, requested := range [][]string{{"docs/draft.md", text}, {""}} {
		_, err := SessionDiffDetails(SystemGit{}, docs, archiveRef("HEAD"), nil, requested)
		if _, ok := err.(SessionExportErrorRefused); !ok {
			t.Fatalf("%q: %#v", requested, err)
		}
		if requested[0] != "" {
			archiveAssertErrorContains(t, err, "docs/draft.md")
			archiveAssertErrorContains(t, err, core.MjCommand("fetch"))
		}
	}
	if after := objectFiles(t, root); !slices.Equal(after, before) {
		t.Fatal("the diff wrote objects into the repository")
	}
	if got := archiveReadFile(t, filepath.Join(root, ".git", "index")); !bytes.Equal(got, index) {
		t.Fatal("the diff rewrote the real index")
	}
}

func TestASessionPatchKeepsEveryByteAndAppliesToTheBase(t *testing.T) {
	t.Parallel()
	temp := t.TempDir()
	root := filepath.Join(temp, "work")
	initializeRepository(t, root)
	// Bytes that are not UTF-8, in text Git diffs line by line.
	commitFile(t, root, "latin.txt", []byte("caf\xe9\nkeep\n"), "text")
	commitFile(t, root, "both.txt", []byte("one\ntwo\nthree\n"), "both")
	commitFile(t, root, "blob.bin", []byte{0, 1, 2, 3, 255}, "binary")
	base := gitLine(root, "rev-parse", "HEAD")

	archiveWriteFile(t, filepath.Join(root, "latin.txt"), []byte("caf\xe9 \xff au lait\nkeep\n"))
	archiveWriteFile(t, filepath.Join(root, "blob.bin"), []byte{0, 9, 8, 7, 254, 253})
	// One path edited twice: the first edit is staged, the second is not.
	archiveWriteFile(t, filepath.Join(root, "both.txt"), []byte("ONE\ntwo\nthree\n"))
	git(root, "add", "both.txt")
	archiveWriteFile(t, filepath.Join(root, "both.txt"), []byte("ONE\ntwo\nTHREE\n"))

	patch, exportErr := SessionDiffPatchBytes(SystemGit{}, root, &base, nil)
	if exportErr != nil {
		t.Fatal(exportErr)
	}
	if utf8.Valid(patch) {
		t.Fatal("the patch is valid UTF-8; its non-UTF-8 bytes were lost")
	}
	if !bytes.Contains(patch, []byte("caf\xe9 \xff au lait")) {
		t.Fatalf("the patch lost the raw bytes:\n%q", patch)
	}
	if !strings.Contains(core.LossyUTF8(patch), "GIT binary patch") {
		t.Fatalf("no binary patch: %q", patch)
	}

	fresh := filepath.Join(temp, "fresh")
	git(temp, "clone", "-q", root, fresh)
	git(fresh, "checkout", "-q", base)
	patchFile := filepath.Join(temp, "work.patch")
	archiveWriteFile(t, patchFile, patch)
	git(fresh, "apply", "--binary", patchFile)
	for _, name := range []string{"latin.txt", "both.txt", "blob.bin"} {
		// git apply writes the result as Git checks it out.
		got, want := archiveReadFile(t, filepath.Join(fresh, name)), checkedOut(t, fresh, name, archiveReadFile(t, filepath.Join(root, name)))
		if string(got) != want {
			t.Fatalf("%s: got %q, want %q", name, got, want)
		}
	}
}

// payloadWriteCounter counts its writes and keeps nothing.
type payloadWriteCounter struct{ writes *int }

func (w payloadWriteCounter) Write(data []byte) (int, error) {
	*w.writes++
	return len(data), nil
}

func TestCopyingALargePayloadStopsWhenCancelled(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "session.hel.zip")
	archiveInput := input()
	// More than one 64KB buffer, so cancellation lands mid-copy.
	archiveInput.Repositories[0].CommittedBundle = bytes.Repeat([]byte{7}, 300_000)
	verified := archiveMust[VerifiedArchiveMetadata](t)(WriteArchiveAtomic(path, &archiveInput))
	index := slices.IndexFunc(verified.Manifest.Payloads, func(payload core.PayloadDescriptor) bool {
		return payload.Size == 300_000
	})
	if index < 0 {
		t.Fatal("the large payload")
	}
	descriptor := verified.Manifest.Payloads[index]

	writes := 0
	reader := archiveMust[*CheckpointPayloadReader](t)(CheckpointPayloadReaderOpen(path))
	err := reader.CopyPayloadUnless(&descriptor, payloadWriteCounter{writes: &writes}, func() bool { return writes >= 2 })
	reader.Close()
	if err == nil {
		t.Fatal("the copy finished despite the cancellation")
	}
	if !ArchiveVerificationCancelled(err) {
		t.Fatalf("%v", err)
	}
	if writes != 2 {
		t.Fatalf("the copy stopped at the first probe that said so: %d writes", writes)
	}

	reader = archiveMust[*CheckpointPayloadReader](t)(CheckpointPayloadReaderOpen(path))
	defer reader.Close()
	if err := reader.CopyPayloadUnless(&descriptor, io.Discard, func() bool { return false }); err != nil {
		t.Fatal(err)
	}
}

func TestASessionBundleHoldsCommittedHistoryBeyondItsBaseAndNothingElse(t *testing.T) {
	t.Parallel()
	temp := t.TempDir()
	origin := filepath.Join(temp, "origin.git")
	git(temp, "init", "-q", "--bare", "-b", "main", origin)
	work := cloneRepository(t, temp, origin, "work")
	commitFile(t, work, "tracked.txt", []byte("base\n"), "base")
	git(work, "push", "-q", "-u", "origin", "main")
	base := gitLine(work, "rev-parse", "HEAD")

	// One commit already pushed to origin, one that is not, a stash and a
	// dirty file: only the commits belong in a bundle.
	commitFile(t, work, "pushed.txt", []byte("pushed\n"), "pushed")
	git(work, "push", "-q", "origin", "main")
	pushed := gitLine(work, "rev-parse", "HEAD")
	git(work, "checkout", "-q", "-b", "feature")
	commitFile(t, work, "local.txt", []byte("local\n"), "local")
	head := gitLine(work, "rev-parse", "HEAD")
	git(work, "tag", "session-tag")
	archiveWriteFile(t, filepath.Join(work, "tracked.txt"), []byte("stashed edit\n"))
	git(work, "stash", "push", "-q")
	stash := gitLine(work, "rev-parse", "refs/stash")
	archiveWriteFile(t, filepath.Join(work, "tracked.txt"), []byte("dirty edit\n"))

	fresh := filepath.Join(temp, "fresh")
	assertBundleFetches := func(bundleBytes []byte, prerequisite string, expectedNew []string) {
		t.Helper()
		bundle := filepath.Join(temp, "session.bundle")
		archiveWriteFile(t, bundle, bundleBytes)
		if !bytes.HasPrefix(bundleBytes, []byte("# v")) {
			t.Fatal("a native Git bundle header")
		}
		// The bundle assumes the base and nothing newer, so what the base
		// already holds is not carried.
		header := core.LossyUTF8(bundleBytes[:min(len(bundleBytes), 2048)])
		if !strings.Contains(header, "\n-"+prerequisite) {
			t.Fatalf("%s", header)
		}
		_ = os.RemoveAll(fresh)
		git(temp, "clone", "-q", origin, fresh)
		git(fresh, "bundle", "verify", bundle)
		git(fresh, "fetch", "-q", bundle,
			"refs/heads/feature:refs/heads/imported",
			"refs/tags/session-tag:refs/tags/session-tag")
		if got := gitLine(fresh, "rev-parse", "imported"); got != head {
			t.Fatalf("imported = %s, want %s", got, head)
		}
		for _, commit := range expectedNew {
			git(fresh, "cat-file", "-e", commit+"^{commit}")
		}
		heads := gitLine(fresh, "bundle", "list-heads", bundle)
		if strings.Contains(heads, "refs/stash") {
			t.Fatalf("%s", heads)
		}
		missingStash := archiveMust[GitOutput](t)(SystemGit{}.Run(fresh, &GitCommand{Arguments: []string{"cat-file", "-e", stash}}))
		if missingStash.Status == 0 {
			t.Fatal("the stash commit is not bundled")
		}
	}

	// A launch base bundles everything beyond it, including what was pushed.
	bundle, exportErr := SessionBundleBytes(SystemGit{}, work, &base, nil, false, nil)
	if exportErr != nil {
		t.Fatal(exportErr)
	}
	assertBundleFetches(bundle, base, []string{pushed, head})

	// With no base, origin's own commits are left out.
	bundle, exportErr = SessionBundleBytes(SystemGit{}, work, nil, nil, true, nil)
	if exportErr != nil {
		t.Fatal(exportErr)
	}
	assertBundleFetches(bundle, pushed, []string{head})
	if got := gitLine(fresh, "rev-list", "--count", "imported", "^origin/main"); got != "1" {
		t.Fatalf("commits beyond origin = %s", got)
	}

	// Selected refs bundle exactly those, and not the tag the seed gained.
	bundle, exportErr = SessionBundleBytes(SystemGit{}, work, &base, nil, false, []string{"refs/heads/feature"})
	if exportErr != nil {
		t.Fatal(exportErr)
	}
	listing := core.LossyUTF8(bundle[:min(len(bundle), 2048)])
	if !strings.Contains(listing, "refs/heads/feature") ||
		strings.Contains(listing, "refs/tags/session-tag") ||
		strings.Contains(listing, "refs/heads/main") {
		t.Fatalf("%s", listing)
	}
	if _, exportErr := SessionBundleBytes(SystemGit{}, work, &base, nil, false, []string{"--all"}); exportErr == nil {
		t.Fatal("a selected ref that is not a full ref name was bundled")
	}

	// No base and no fallback is not a guess.
	_, exportErr = SessionBundleBytes(SystemGit{}, work, nil, nil, false, nil)
	if _, ok := exportErr.(SessionExportErrorRefused); !ok {
		t.Fatalf("%#v", exportErr)
	}

	// Nothing beyond the base: a refusal that names the patch export.
	git(work, "checkout", "-q", "main")
	git(work, "reset", "-q", "--hard", base)
	git(work, "branch", "-q", "-D", "feature")
	git(work, "tag", "-d", "session-tag")
	git(work, "update-ref", "-d", "refs/remotes/origin/main")
	_, exportErr = SessionBundleBytes(SystemGit{}, work, &base, nil, false, nil)
	reason, ok := exportErr.(SessionExportErrorRefused)
	if !ok {
		t.Fatalf("expected a refusal: %#v", exportErr)
	}
	if !strings.Contains(reason.Error(), "no commits beyond the session base") || !strings.Contains(reason.Error(), core.MjCommand("export --kind patch")) {
		t.Fatalf("%s", reason)
	}
	git(work, "fetch", "-q", "origin")
	_, exportErr = SessionBundleBytes(SystemGit{}, work, nil, nil, true, nil)
	reason, ok = exportErr.(SessionExportErrorRefused)
	if !ok {
		t.Fatalf("expected a refusal: %#v", exportErr)
	}
	if !strings.Contains(reason.Error(), "no commits beyond origin") || !strings.Contains(reason.Error(), core.MjCommand("export --kind patch")) {
		t.Fatalf("%s", reason)
	}
}

func TestALinkedWorktreesBundleHoldsOnlyItsOwnHeadNotItsSiblingsRefs(t *testing.T) {
	t.Parallel()
	temp := t.TempDir()
	main := filepath.Join(temp, "main")
	initializeRepository(t, main)
	commitFile(t, main, "tracked.txt", []byte("base\n"), "base")
	base := gitLine(main, "rev-parse", "HEAD")
	// A sibling's branch and tag, with a commit of their own.
	git(main, "checkout", "-q", "-b", "other")
	commitFile(t, main, "other.txt", []byte("other\n"), "other")
	other := gitLine(main, "rev-parse", "HEAD")
	git(main, "tag", "sibling-tag")
	git(main, "checkout", "-q", "main")
	worktree := filepath.Join(temp, "worktree")
	// Trimming the branch's nonbreaking space would bundle a sibling's commit.
	const branch = "session\u00a0"
	git(main, "branch", "session", other)
	git(main, "worktree", "add", "-q", "-b", branch, worktree, base)

	// Nothing of the worktree's own beyond the base: the sibling's commits
	// are not its work.
	_, exportErr := SessionBundleBytes(SystemGit{}, worktree, &base, nil, false, nil)
	reason, ok := exportErr.(SessionExportErrorRefused)
	if !ok {
		t.Fatalf("expected a refusal: %#v", exportErr)
	}
	if !strings.Contains(reason.Error(), "no commits beyond the session base") {
		t.Fatalf("%s", reason)
	}

	git(worktree, "config", "user.name", "Hel Test")
	git(worktree, "config", "user.email", "hel@example.test")
	commitFile(t, worktree, "session.txt", []byte("session\n"), "session")
	head := gitLine(worktree, "rev-parse", "HEAD")
	bundleBytes, exportErr := SessionBundleBytes(SystemGit{}, worktree, &base, nil, false, nil)
	if exportErr != nil {
		t.Fatal(exportErr)
	}
	bundle := filepath.Join(temp, "session.bundle")
	archiveWriteFile(t, bundle, bundleBytes)
	heads := string(git(main, "bundle", "list-heads", bundle))
	if !strings.Contains(heads, head+" refs/heads/"+branch) {
		t.Fatalf("%s", heads)
	}
	for _, foreign := range []string{"refs/heads/other", "refs/heads/main", "sibling-tag", other} {
		if strings.Contains(heads, foreign) {
			t.Fatalf("%s carries %s", heads, foreign)
		}
	}
	// Applied to a repository that holds only the base, the bundle brings
	// the worktree's commit and nothing of the sibling's.
	git(main, "bundle", "verify", bundle)
	unbundled := filepath.Join(temp, "unbundled")
	initializeRepository(t, unbundled)
	git(unbundled, "fetch", "-q", main, "refs/heads/main:refs/heads/seed")
	git(unbundled, "fetch", "-q", bundle, "HEAD:refs/heads/imported")
	if got := gitLine(unbundled, "rev-parse", "imported"); got != head {
		t.Fatalf("imported %s, want %s", got, head)
	}
	missing := archiveMust[GitOutput](t)(SystemGit{}.Run(unbundled, &GitCommand{Arguments: []string{"cat-file", "-e", other}}))
	if missing.Status == 0 {
		t.Fatal("the sibling's commit travelled in the bundle")
	}

	t.Run("symbolic tag HEAD", func(t *testing.T) {
		t.Parallel()
		const tag = "refs/tags/session-tip"
		git(worktree, "update-ref", tag, head)
		git(worktree, "symbolic-ref", "HEAD", tag)
		data, err := SessionBundleBytes(SystemGit{}, worktree, &base, nil, false, nil)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(temp, "tagged.bundle")
		archiveWriteFile(t, path, data)
		if got := gitLine(main, "bundle", "list-heads", path, tag); got != head+" "+tag {
			t.Fatalf("bundle entry for %s = %q, want %s %s", tag, got, head, tag)
		}
	})
}

func TestASessionDiffIncludesSubmodulePointerChangesDespiteGitIgnoreSettings(t *testing.T) {
	t.Parallel()
	temp := t.TempDir()
	origin := filepath.Join(temp, "upstream")
	initializeRepository(t, origin)
	commitFile(t, origin, "source.txt", []byte("first\n"), "first")
	first := gitLine(origin, "rev-parse", "HEAD")
	commitFile(t, origin, "source.txt", []byte("second\n"), "second")
	second := gitLine(origin, "rev-parse", "HEAD")

	root := filepath.Join(temp, "parent")
	initializeRepository(t, root)
	git(root, "-c", "protocol.file.allow=always", "submodule", "add", "--", origin, "vendor")
	vendor := filepath.Join(root, "vendor")
	git(vendor, "checkout", "--detach", first)
	git(root, "add", "--", "vendor")
	git(root, "commit", "-qm", "record initial submodule")
	base := gitLine(root, "rev-parse", "HEAD")
	before := objectFiles(t, root)
	paths := []string{"vendor"}

	for _, setting := range []string{"diff.ignoreSubmodules", "submodule.vendor.ignore"} {
		git(root, "config", setting, "all")
		git(vendor, "checkout", "--detach", "--force", first)
		archiveWriteFile(t, filepath.Join(vendor, "source.txt"), []byte("modified\n"))
		archiveWriteFile(t, filepath.Join(vendor, "untracked.txt"), []byte("untracked\n"))

		unchanged, err := SessionDiffDetails(SystemGit{}, root, &base, nil, []string{})
		if err != nil {
			t.Fatal(err)
		}
		if unchanged.Diff != "" {
			t.Fatalf("%s: %+v", setting, unchanged)
		}
		if len(unchanged.TrackedFiles) != 0 {
			t.Fatalf("%s: %+v", setting, unchanged)
		}
		unchanged, err = SessionDiffDetails(SystemGit{}, root, &base, nil, paths)
		if err != nil {
			t.Fatal(err)
		}
		if unchanged.Diff != "" {
			t.Fatalf("%s: %+v", setting, unchanged)
		}
		unchangedPatch, err := SessionDiffPatch(SystemGit{}, root, &base, nil)
		if err != nil {
			t.Fatal(err)
		}
		if unchangedPatch != "" {
			t.Fatalf("%s: %s", setting, unchangedPatch)
		}

		git(vendor, "checkout", "--detach", "--force", second)
		archiveWriteFile(t, filepath.Join(vendor, "source.txt"), []byte("modified\n"))
		summary, err := SessionDiffDetails(SystemGit{}, root, &base, nil, []string{})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(summary.Diff, "vendor |") {
			t.Fatalf("%s: %+v", setting, summary)
		}
		want := []DiffStatFile{{Path: "vendor", Insertions: archiveRef[uint64](1), Deletions: archiveRef[uint64](1), Binary: false}}
		if !reflect.DeepEqual(summary.TrackedFiles, want) {
			t.Fatalf("%s: tracked files %+v", setting, summary.TrackedFiles)
		}
		selectedDetails, err := SessionDiffDetails(SystemGit{}, root, &base, nil, paths)
		if err != nil {
			t.Fatal(err)
		}
		selected := selectedDetails.Diff
		if strings.Contains(selected, "-dirty") {
			t.Fatalf("%s: %s", setting, selected)
		}
		if !strings.Contains(selected, "-Subproject commit "+first) {
			t.Fatalf("%s", selected)
		}
		if !strings.Contains(selected, "+Subproject commit "+second) {
			t.Fatalf("%s", selected)
		}
		exported, err := SessionDiffPatch(SystemGit{}, root, &base, nil)
		if err != nil {
			t.Fatal(err)
		}
		if exported != selected {
			t.Fatalf("%s: exported %q, selected %q", setting, exported, selected)
		}
		if after := objectFiles(t, root); !slices.Equal(after, before) {
			t.Fatalf("%s: the diff wrote objects", setting)
		}

		git(root, "config", "--unset", setting)
	}
}

func TestASessionDiffCanSelectAnOlderDetachedBaseWithoutChangingTheLaunchBase(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	initializeRepository(t, root)
	commitFile(t, root, "task.txt", []byte("original\n"), "A")
	taskBase := gitLine(root, "rev-parse", "HEAD")
	commitFile(t, root, "unrelated.txt", []byte("unrelated history\n"), "B")
	launchBase := gitLine(root, "rev-parse", "HEAD")
	git(root, "config", "mj.remoteWorkspace", "true")
	git(root, "config", "mj.baseCommit", launchBase)
	git(root, "checkout", "--detach", taskBase)
	commitFile(t, root, "task.txt", []byte("committed task\n"), "C")
	head := gitLine(root, "rev-parse", "HEAD")
	archiveWriteFile(t, filepath.Join(root, "staged.txt"), []byte("staged work\n"))
	git(root, "add", "staged.txt")
	archiveWriteFile(t, filepath.Join(root, "task.txt"), []byte("committed task\nunstaged work\n"))
	archiveWriteFile(t, filepath.Join(root, "untracked.txt"), []byte("untracked work\n"))

	// A symbolic revision is resolved, not merely echoed into metadata.
	chosen, err := SessionDiffDetails(SystemGit{}, root, archiveRef("HEAD^"), nil, []string{"task.txt", "staged.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if chosen.Base != taskBase || chosen.Head != head {
		t.Fatalf("base %q head %q", chosen.Base, chosen.Head)
	}
	if chosen.HeadDescendsFromBase == nil || !*chosen.HeadDescendsFromBase {
		t.Fatalf("head descends from base: %v", chosen.HeadDescendsFromBase)
	}
	for _, line := range []string{"+committed task", "+unstaged work", "+staged work"} {
		if !strings.Contains(chosen.Diff, line) {
			t.Fatalf("%s missing: %s", line, chosen.Diff)
		}
	}
	if strings.Contains(chosen.Diff, "unrelated.txt") {
		t.Fatalf("unrelated history in the diff: %s", chosen.Diff)
	}
	defaultDiff, err := SessionDiffDetails(SystemGit{}, root, nil, nil, []string{"unrelated.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if defaultDiff.Base != launchBase || defaultDiff.Head != head {
		t.Fatalf("base %q head %q", defaultDiff.Base, defaultDiff.Head)
	}
	// The session left the launch base behind, so its diff reverts the
	// unrelated commit the base carried.
	if defaultDiff.HeadDescendsFromBase == nil || *defaultDiff.HeadDescendsFromBase {
		t.Fatalf("head descends from base: %v", defaultDiff.HeadDescendsFromBase)
	}
	if !strings.Contains(defaultDiff.Diff, "-unrelated history") {
		t.Fatalf("diff %s", defaultDiff.Diff)
	}
	if got := gitLine(root, "config", "mj.baseCommit"); got != launchBase {
		t.Fatalf("launch base %q", got)
	}
	if got := gitLine(root, "diff", "--cached", "--name-only"); got != "staged.txt" {
		t.Fatalf("staged %q", got)
	}

	for _, invalid := range []string{"missing-base", "--all", "", "HEAD^{tree}"} {
		_, err := SessionDiffDetails(SystemGit{}, root, &invalid, nil, []string{})
		if _, ok := err.(SessionExportErrorRefused); !ok {
			t.Fatalf("%q: %#v", invalid, err)
		}
	}
}

// A branch with no commit has no HEAD to compare. Its session's changes still
// run from the recorded base, or from nothing when none is recorded.
func TestASessionDiffOfABranchWithNoCommitShowsItsTrackedAndUntrackedWork(t *testing.T) {
	t.Parallel()
	for _, format := range []string{"sha1", "sha256"} {
		for _, hasBase := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/recorded base %t", format, hasBase), func(t *testing.T) {
				t.Parallel()
				root := filepath.Join(t.TempDir(), "work")
				git(t.TempDir(), "init", "-q", "-b", "main", "--object-format="+format, root)
				initializeRepository(t, root)
				var base string
				if hasBase {
					commitFile(t, root, "kept.txt", []byte("same\n"), "base")
					for _, name := range []string{"only-in-base.txt", "recreated 日本.txt", "to-dir"} {
						archiveWriteFile(t, filepath.Join(root, name), []byte("one\n"))
					}
					left := filepath.Join(root, "left")
					git(root, "init", "-q", "--object-format="+format, left)
					initializeRepository(t, left)
					commitFile(t, left, "source.txt", []byte("module\n"), "module")
					git(root, "add", ".")
					git(root, "commit", "-qm", "more")
					base = gitLine(root, "rev-parse", "HEAD")
					git(root, "config", "mj.remoteWorkspace", "true")
					git(root, "config", "mj.baseCommit", base)
					git(root, "switch", "-q", "--orphan", "pages")
					archiveWriteFile(t, filepath.Join(root, "kept.txt"), []byte("same\n"))
					git(root, "add", "kept.txt")
				}
				for _, name := range []string{"edited.txt", "gone.txt", "unstaged.txt"} {
					archiveWriteFile(t, filepath.Join(root, name), []byte("staged\n"))
				}
				git(root, "add", "edited.txt", "gone.txt", "unstaged.txt")
				archiveWriteFile(t, filepath.Join(root, "edited.txt"), []byte("staged\non disk\n"))
				if err := os.Remove(filepath.Join(root, "gone.txt")); err != nil {
					t.Fatal(err)
				}
				git(root, "rm", "-q", "--cached", "unstaged.txt")
				archiveWriteFile(t, filepath.Join(root, "untracked.txt"), []byte("new\n"))
				module := strings.Repeat("a", len(gitWithInput(t, root, "", "hash-object", "--stdin")))
				git(root, "update-index", "--add", "--cacheinfo", "160000,"+module+",module")
				if err := os.Mkdir(filepath.Join(root, "module"), 0o777); err != nil {
					t.Fatal(err)
				}
				if hasBase {
					// Untracked work now takes the place of two files of the
					// base. Git left the submodule's directory behind.
					archiveWriteFile(t, filepath.Join(root, "recreated 日本.txt"), []byte("new\n"))
					if err := os.Mkdir(filepath.Join(root, "to-dir"), 0o777); err != nil {
						t.Fatal(err)
					}
					archiveWriteFile(t, filepath.Join(root, "to-dir", "new.txt"), []byte("new\n"))
				}
				before := objectFiles(t, root)

				summary, err := SessionDiffDetails(SystemGit{}, root, nil, nil, []string{})
				if err != nil {
					t.Fatal(err)
				}
				want := SessionDiff{
					Diff: summary.Diff,
					Base: base,
					TrackedFiles: []DiffStatFile{
						{Path: "edited.txt", Insertions: archiveRef[uint64](2), Deletions: archiveRef[uint64](0)},
						{Path: "module", Insertions: archiveRef[uint64](1), Deletions: archiveRef[uint64](0)},
					},
					UntrackedFiles: []string{"unstaged.txt", "untracked.txt"},
					UntrackedTotal: archiveRef[uint64](2),
				}
				if hasBase {
					want.HeadDescendsFromBase = archiveRef(false)
					deleted := func(name string) DiffStatFile {
						return DiffStatFile{Path: name, Insertions: archiveRef[uint64](0), Deletions: archiveRef[uint64](1)}
					}
					want.TrackedFiles = []DiffStatFile{want.TrackedFiles[0], deleted("left"), want.TrackedFiles[1],
						deleted("only-in-base.txt"), deleted("recreated 日本.txt"), deleted("to-dir")}
					want.UntrackedFiles = []string{"left/", "recreated 日本.txt", "to-dir/new.txt", "unstaged.txt", "untracked.txt"}
					want.UntrackedTotal = archiveRef[uint64](5)
				}
				if !reflect.DeepEqual(summary, want) {
					t.Fatalf("summary = %+v, want %+v", summary, want)
				}

				var paths []string
				for _, file := range summary.TrackedFiles {
					paths = append(paths, file.Path)
				}
				selected, err := SessionDiffDetails(SystemGit{}, root, nil, nil, paths)
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(selected.Diff, "+on disk\n") || !strings.Contains(selected.Diff, "+Subproject commit "+module) ||
					strings.Contains(selected.Diff, "+new\n") || strings.Contains(selected.Diff, "-one\n") != hasBase {
					t.Fatalf("patch = %s", selected.Diff)
				}
				exported, err := SessionDiffPatchBytes(SystemGit{}, root, nil, nil)
				if err != nil {
					t.Fatal(err)
				}
				if string(exported) != selected.Diff {
					t.Fatalf("exported %q, selected %q", exported, selected.Diff)
				}
				if hasBase {
					respelled, err := SessionDiffDetails(SystemGit{}, root, nil, nil, []string{filepath.FromSlash("./to-dir")})
					if err != nil || !strings.Contains(respelled.Diff, "-one\n") {
						t.Fatalf("patch = %q, %v", respelled.Diff, err)
					}
				}
				// A trailing slash names the directory, not the file it replaced.
				for _, extra := range []string{"untracked.txt", "to-dir/new.txt", "to-dir/"} {
					if extra != "untracked.txt" && !hasBase {
						continue
					}
					_, err := SessionDiffDetails(SystemGit{}, root, nil, nil, append(slices.Clone(paths), extra))
					if _, refused := err.(SessionExportErrorRefused); !refused {
						t.Fatalf("with %s: %#v", extra, err)
					}
				}
				if after := objectFiles(t, root); !slices.Equal(after, before) {
					t.Fatal("the diff wrote objects")
				}
			})
		}
	}
}

// Sessions that share the user's checkout each compare with what HEAD named when
// they launched.
func TestASessionDiffInASharedCheckoutStartsWhereEachSessionLaunched(t *testing.T) {
	t.Parallel()
	for _, format := range []string{"sha1", "sha256"} {
		t.Run(format, func(t *testing.T) {
			t.Parallel()
			root := filepath.Join(t.TempDir(), "work")
			git(t.TempDir(), "init", "-q", "-b", "main", "--object-format="+format, root)
			initializeRepository(t, root)
			launch := func(session string) {
				t.Helper()
				if err := RecordLaunchIfAbsent(SystemGit{}, root, session); err != nil {
					t.Fatal(err)
				}
			}
			launch("unborn")
			commitFile(t, root, "first.txt", []byte("one\n"), "first")
			first := gitLine(root, "rev-parse", "HEAD")
			launch("first")
			// A relaunch keeps the start, and another session's base in the
			// shared configuration is not this one's.
			commitFile(t, root, "second.txt", []byte("two\n"), "second")
			launch("unborn")
			launch("first")
			git(root, "config", "mj.remoteWorkspace", "true")
			git(root, "config", "mj.baseCommit", gitLine(root, "rev-parse", "HEAD"))
			head := gitLine(root, "rev-parse", "HEAD")

			one := DiffStatFile{Path: "first.txt", Insertions: archiveRef[uint64](1), Deletions: archiveRef[uint64](0)}
			two := DiffStatFile{Path: "second.txt", Insertions: archiveRef[uint64](1), Deletions: archiveRef[uint64](0)}
			for session, want := range map[string]SessionDiff{
				"unborn": {Head: head, TrackedFiles: []DiffStatFile{one, two}},
				"first":  {Base: first, Head: head, HeadDescendsFromBase: archiveRef(true), TrackedFiles: []DiffStatFile{two}},
			} {
				base, failure := SessionLaunchBase(SystemGit{}, root, session)
				if failure != nil {
					t.Fatalf("%s: %v", session, failure)
				}
				summary, failure := SessionDiffDetails(SystemGit{}, root, &base, nil, []string{})
				if failure != nil {
					t.Fatal(failure)
				}
				want.Diff, want.UntrackedTotal = summary.Diff, archiveRef[uint64](0)
				want.UntrackedFiles = summary.UntrackedFiles
				if !reflect.DeepEqual(summary, want) || len(summary.UntrackedFiles) != 0 {
					t.Fatalf("%s: summary = %+v, want %+v", session, summary, want)
				}
				patch, failure := SessionDiffPatchBytes(SystemGit{}, root, &base, nil)
				if failure != nil {
					t.Fatal(failure)
				}
				if strings.Contains(string(patch), "+one\n") != (session == "unborn") || !strings.Contains(string(patch), "+two\n") {
					t.Fatalf("%s: patch = %s", session, patch)
				}
			}

			// A record from before the base was kept names none, and the base in
			// the shared configuration does not stand in for it.
			path, err := launchPath(SystemGit{}, root, "first")
			if err != nil {
				t.Fatal(err)
			}
			archiveWriteFile(t, path, []byte(`{"version":1,"refs":{},"stash":[],"worktrees":[]}`+"\n"))
			for _, session := range []string{"first", "never-recorded"} {
				base, failure := SessionLaunchBase(SystemGit{}, root, session)
				if _, refused := failure.(SessionExportErrorRefused); !refused {
					t.Fatalf("%s: base %q, %v", session, base, failure)
				}
			}
		})
	}
}

// Git prunes a session's launch commit once a rewrite leaves no ref or reflog
// reaching it (#2712). A diff can compare with another commit instead, so its
// refusal says how to choose one; `mj export` takes no base, so a bundle's
// refusal does not offer that.
func TestAPrunedSessionBaseIsRefusedWithAWayToProceed(t *testing.T) {
	root := t.TempDir()
	initializeRepository(t, root)
	commitFile(t, root, "tracked.txt", []byte("base\n"), "base")
	base := gitLine(root, "rev-parse", "HEAD")
	git(root, "commit", "-q", "--amend", "-m", "rewritten")
	git(root, "reflog", "expire", "--expire=now", "--expire-unreachable=now", "--all")
	git(root, "gc", "-q", "--prune=now")

	for instance, command := range map[string]string{"": "mj", "-work": "mj --instance=-work"} {
		t.Setenv(core.InstanceEnv, instance)
		_, diffFailure := SessionDiffDetails(SystemGit{}, root, &base, nil, []string{})
		if refusal, refused := diffFailure.(SessionExportErrorRefused); !refused || !strings.Contains(refusal.Error(), "`"+command+" diff --base <commit>`") {
			t.Fatalf("diff failure = %#v", diffFailure)
		}
	}
	_, bundleFailure := SessionBundleBytes(SystemGit{}, root, &base, nil, true, nil)
	if refusal, refused := bundleFailure.(SessionExportErrorRefused); !refused || strings.Contains(refusal.Error(), "diff --base") {
		t.Fatalf("bundle failure = %#v", bundleFailure)
	}
}

// A zero-length ref, as a crash leaves, also has no commit to read. Taking it
// for a branch without commits would show every file as new.
func TestASessionDiffRefusesADamagedBranch(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	initializeRepository(t, root)
	commitFile(t, root, "tracked.txt", []byte("base\n"), "base")
	base := gitLine(root, "rev-parse", "HEAD")
	archiveWriteFile(t, filepath.Join(root, ".git", "refs", "heads", "main"), nil)
	for _, recorded := range []*string{&base, nil} {
		if details, err := SessionDiffDetails(SystemGit{}, root, recorded, nil, []string{}); err == nil {
			t.Fatalf("details = %+v", details)
		}
	}
}

func TestASessionDiffFallsBackToTheCommitItsBranchWasCreatedAt(t *testing.T) {
	t.Parallel()
	repository := t.TempDir()
	initializeRepository(t, repository)
	commitFile(t, repository, "tracked.txt", []byte("base\n"), "base")
	base := gitLine(repository, "rev-parse", "HEAD")
	git(repository, "checkout", "-q", "-b", "mj/session-1")
	commitFile(t, repository, "tracked.txt", []byte("changed\n"), "work")

	patch, err := SessionDiffText(SystemGit{}, repository, nil, archiveRef("mj/session-1"), []string{"tracked.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(patch, "-base") || !strings.Contains(patch, "+changed") {
		t.Fatalf("with no recorded base the branch reflog names the session's start: %s", patch)
	}

	// The same repository with no base and no branch cannot answer at all.
	_, failure := SessionDiffText(SystemGit{}, repository, nil, nil, []string{})
	if failure == nil {
		t.Fatal("a diff without a base succeeded")
	}
	archiveAssertErrorContains(t, failure, "no session base recorded")
	if got := gitLine(repository, "rev-parse", "HEAD~1"); got != base {
		t.Fatalf("the diff reads the repository without moving it: %s", got)
	}
}

func TestPushRemoteRejectsRemoteWhitespace(t *testing.T) {
	t.Parallel()
	repository := t.TempDir()
	initializeRepository(t, repository)
	const name = "origin\u00a0"
	git(repository, "remote", "add", name, "other.git")
	check := func(source string) {
		t.Helper()
		if remote, failure := pushRemote(SystemGit{}, repository); failure == nil || remote != "" {
			t.Errorf("%s: expected refusal for %q, got remote %q, failure %v", source, name, remote, failure)
		}
	}
	check("remote list")
	git(repository, "remote", "add", "origin", "origin.git")
	git(repository, "config", "remote.pushDefault", name)
	check("remote.pushDefault")
}

func TestPushingASessionBranchReachesOriginAndReportsAMissingRemote(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	repository := filepath.Join(parent, "work")
	initializeRepository(t, repository)
	commitFile(t, repository, "tracked.txt", []byte("base\n"), "base")

	_, err := PushBranch(SystemGit{}, repository, "review/one")
	if _, ok := err.(PushBranchErrorNoRemote); !ok {
		t.Fatalf("a repository with no remote refuses before running a push: %v", err)
	}

	remote := filepath.Join(parent, "origin.git")
	git(parent, "init", "-q", "--bare", remote)
	git(repository, "remote", "add", "origin", remote)

	pushed, failure := PushBranch(SystemGit{}, repository, "review/one")
	if failure != nil {
		t.Fatal(failure)
	}
	if pushed.Remote != "origin" || pushed.Branch != "review/one" {
		t.Fatalf("pushed %+v", pushed)
	}
	if gitLine(remote, "rev-parse", "refs/heads/review/one") != gitLine(repository, "rev-parse", "HEAD") {
		t.Fatal("the pushed branch names the session's current commit")
	}

	// The remote branch moves on from elsewhere. The push is refused as one
	// the caller can act on, naming no path and none of Git's output, both
	// before this repository has the remote's commits (fetch first) and
	// after (non-fast-forward).
	other := cloneRepository(t, parent, remote, "other", "-b", "review/one")
	commitFile(t, other, "tracked.txt", []byte("elsewhere\n"), "elsewhere")
	git(other, "push", "-q", "origin", "HEAD:refs/heads/review/one")
	commitFile(t, repository, "tracked.txt", []byte("session\n"), "session")
	behind := func(when string) {
		t.Helper()
		_, failure := PushBranch(SystemGit{}, repository, "review/one")
		refused, ok := failure.(PushBranchErrorNonFastForward)
		if !ok {
			t.Fatalf("%s: a push behind the remote branch = %#v", when, failure)
		}
		if want := `branch "review/one" on remote "origin" already has commits that are not in this session; choose a different branch name or reconcile the remote branch`; refused.Error() != want {
			t.Fatalf("%s: the refusal reads %q", when, refused.Error())
		}
		if refused.Err == nil || !strings.Contains(refused.Err.Error(), filepath.Base(remote)) {
			t.Fatalf("%s: Git's output is not kept for the log: %v", when, refused.Err)
		}
	}
	behind("fetch first")
	git(repository, "fetch", "-q", "origin")
	behind("non-fast-forward")

	// A push the remote itself rejects, here into a branch checked out in a
	// repository with a work tree, stays a failure.
	checkedOut := cloneRepository(t, parent, repository, "checked-out")
	git(checkedOut, "checkout", "-q", "-b", "review/two", "HEAD~1")
	git(repository, "remote", "add", "checked-out", checkedOut)
	git(repository, "config", "remote.pushDefault", "checked-out")
	_, failure = PushBranch(SystemGit{}, repository, "review/two")
	if _, ok := failure.(PushBranchErrorFailed); !ok {
		t.Fatalf("a push the remote rejected = %#v", failure)
	}
	archiveAssertErrorContains(t, failure, "remote rejected")
}

func TestASessionFileReadStaysInsideTheWorkspace(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	outside := t.TempDir()
	archiveWriteFile(t, filepath.Join(root, "inside.txt"), []byte("visible\n"))
	archiveWriteFile(t, filepath.Join(outside, "secret.txt"), []byte("private\n"))

	contents, err := ReadSessionFile(root, "inside.txt")
	if err != nil {
		t.Fatal(err)
	}
	if string(contents) != "visible\n" {
		t.Fatalf("contents %q", contents)
	}

	_, err = ReadSessionFile(root, filepath.Join("..", "secret.txt"))
	archiveAssertErrorContains(t, err, "..")

	if runtime.GOOS != "windows" {
		if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(root, "link")); err != nil {
			t.Fatal(err)
		}
		_, err := ReadSessionFile(root, "link")
		archiveAssertErrorContains(t, err, "leaves the session workspace")
	}
}

func TestAMissingSessionFileRefusalOmitsTheWorkspaceRoot(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	_, err := ReadSessionFile(root, "secret.txt")
	archiveAssertErrorContains(t, err, "secret.txt is not in the session workspace")
	if strings.Contains(err.Error(), root) {
		t.Errorf("refusal reveals the workspace root: %s", err)
	}
}

// Hard-won: c61f0d6fe: Git 2.25 echoed --path-format=absolute, so the capture started from HEAD instead of the real index.
func TestArchiveRoundTripPreservesClearBoundaryAndRequiresContextSchema(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	path := filepath.Join(directory, "cleared.hel.zip")
	archiveInput := input()
	archiveInput.CanonicalSession.Transcript[1].StableID = "context-cleared:reset"
	verified := archiveMust[VerifiedArchiveMetadata](t)(WriteArchiveAtomic(path, &archiveInput))
	if verified.Manifest.SchemaVersion != core.ArchiveSchemaVersionContext {
		t.Fatalf("schema = %d", verified.Manifest.SchemaVersion)
	}
	archiveAssertSameJSON(t, archiveInput.CanonicalSession, verified.CanonicalSession)
	if start := verified.CanonicalSession.CurrentContextStart(); start != 2 {
		t.Fatalf("context start %d", start)
	}
	archiveInput.CanonicalSession.Transcript = append(archiveInput.CanonicalSession.Transcript, core.CanonicalTranscriptItem{
		StableID:        "message:received-one",
		Position:        3,
		CreatedAtMs:     300,
		LastChangedAtMs: 300,
		Body: core.CanonicalTranscriptBodyMessage{
			Event: &core.MailboxEvent{
				Key:         "received-one",
				Source:      "session_message",
				Wake:        true,
				CreatedAtMs: 200,
				Body: core.MailboxEventBodySessionMessage{
					From: core.Sender{Type: core.SenderSession, ID: "sender-session", Title: "Reviewer"},
					Text: "All of the message.\nIncluding 支持 Unicode and the second line.",
				},
			},
		},
	})
	verified = archiveMust[VerifiedArchiveMetadata](t)(WriteArchiveAtomic(path, &archiveInput))
	if verified.Manifest.SchemaVersion != core.ArchiveSchemaVersionMessages {
		t.Fatalf("schema = %d", verified.Manifest.SchemaVersion)
	}
	archiveAssertSameJSON(t, archiveInput.CanonicalSession, verified.CanonicalSession)
	if start := verified.CanonicalSession.CurrentContextStart(); start != 2 {
		t.Fatalf("context start %d", start)
	}
	manifest, payloads, err := prepareArchive(&archiveInput)
	if err != nil {
		t.Fatal(err)
	}
	manifest.SchemaVersion = core.ArchiveSchemaVersionContext
	downgraded := filepath.Join(directory, "message-downgraded.hel.zip")
	archiveWriteZip(t, downgraded, directory, &manifest, payloads)
	_, err = ReadArchiveVerified(downgraded)
	archiveAssertErrorContains(t, err, "message transcript entries require archive schema 9")
}

// Hard-won: suspending before the first prompt lost the pending harness handoff.
func TestNativeUseEvidenceUsesSchema15WithAndWithoutOriginDeltaAndRejectsDowngrade(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	evidence := core.NativeSessionUseEvidence{
		Version:         1,
		NativeSessionID: "native-1",
		OpenedOrdinal:   archiveRef(uint64(2)),
		Usage:           core.NativeSessionUseUnknown,
	}

	// Without origin_delta: writes schema 15, reads back accurately, rejects
	// downgrade to 13.
	archiveInput := input()
	archiveInput.CanonicalSession.NativeUseEvidence = archiveRef(evidence)
	path := filepath.Join(directory, "native-use.hel.zip")
	verified := archiveMust[VerifiedArchiveMetadata](t)(WriteArchiveAtomic(path, &archiveInput))
	if verified.Manifest.SchemaVersion != core.ArchiveSchemaVersionNativeUse {
		t.Fatalf("schema = %d", verified.Manifest.SchemaVersion)
	}
	if !reflect.DeepEqual(verified.CanonicalSession.NativeUseEvidence, &evidence) {
		t.Fatalf("evidence = %+v", verified.CanonicalSession.NativeUseEvidence)
	}

	manifest, payloads, err := prepareArchive(&archiveInput)
	if err != nil {
		t.Fatal(err)
	}
	manifest.SchemaVersion = core.ArchiveSchemaVersionMailbox
	downgraded := filepath.Join(directory, "native-use-downgraded.hel.zip")
	archiveWriteZip(t, downgraded, directory, &manifest, payloads)
	_, err = ReadArchiveVerified(downgraded)
	archiveAssertErrorContains(t, err, "native-session-use evidence requires archive schema 15")

	// An older schema 15 archive remains readable; adding context selects 16.
	text := strings.Repeat("hidden context: 支持\n", 5_000)
	archiveInput.CanonicalSession.PendingPromptContext = archiveRef(text)
	withContext := filepath.Join(directory, "pending-context.hel.zip")
	contextVerified := archiveMust[VerifiedArchiveMetadata](t)(WriteArchiveAtomic(withContext, &archiveInput))
	if contextVerified.Manifest.SchemaVersion != core.ArchiveSchemaVersionPromptContext {
		t.Fatalf("schema = %d", contextVerified.Manifest.SchemaVersion)
	}
	if got := contextVerified.CanonicalSession.PendingPromptContext; got == nil || *got != text {
		t.Fatal("the pending prompt context did not round-trip")
	}
	older := archiveMust[VerifiedArchive](t)(ReadArchiveVerified(path))
	olderSession := archiveMust[core.CanonicalSessionSnapshot](t)(older.CanonicalSession())
	if olderSession.PendingPromptContext != nil {
		t.Fatalf("schema 15 archive context = %q", *olderSession.PendingPromptContext)
	}

	manifest, payloads, err = prepareArchive(&archiveInput)
	if err != nil {
		t.Fatal(err)
	}
	manifest.SchemaVersion = core.ArchiveSchemaVersionNativeUse
	badVersion := filepath.Join(directory, "pending-context-downgraded.hel.zip")
	archiveWriteZip(t, badVersion, directory, &manifest, payloads)
	_, err = ReadArchiveVerified(badVersion)
	archiveAssertErrorContains(t, err, "pending prompt context requires archive schema 16")

	archiveInput.CanonicalSession.PendingPromptContext = nil
	manifest, payloads, err = prepareArchive(&archiveInput)
	if err != nil {
		t.Fatal(err)
	}
	manifest.SchemaVersion = core.ArchiveSchemaVersionPromptContext
	missingContext := filepath.Join(directory, "pending-context-missing.hel.zip")
	archiveWriteZip(t, missingContext, directory, &manifest, payloads)
	_, err = ReadArchiveVerified(missingContext)
	archiveAssertErrorContains(t, err, "archive schema 16 requires pending prompt context")

	// With origin_delta: also writes schema 15 and verifies cleanly.
	deltaInput := input()
	deltaInput.CanonicalSession.NativeUseEvidence = archiveRef(evidence)
	repository := &deltaInput.Repositories[0]
	repository.CommittedBundle = nil
	repository.StagedPatch = nil
	repository.UnstagedPatch = nil
	repository.UntrackedTar = nil
	repository.Metadata.SavedRefs = nil
	repository.Metadata.StashStack = nil
	originURL := repository.Metadata.Origin
	headCommit := repository.Metadata.HeadCommit
	repository.Metadata.OriginDelta = &core.WorkspaceSnapshotMetadata{
		OriginURL:             &originURL,
		ObjectFormat:          "sha1",
		Notices:               []string{},
		Head:                  core.SnapshotHead{Kind: core.SnapshotHeadBranch, Name: "main", Commit: headCommit},
		Refs:                  map[string]string{"refs/heads/main": headCommit},
		BranchTracking:        map[string]core.BranchTracking{},
		Stash:                 []core.SnapshotStashEntry{},
		Worktrees:             []core.SnapshotWorktree{},
		InitializedSubmodules: []core.SnapshotSubmodule{},
		IndexGitlinks:         []core.SnapshotGitlink{},
		Prerequisites:         []string{},
	}
	deltaPath := filepath.Join(directory, "native-use-origin-delta.hel.zip")
	deltaVerified := archiveMust[VerifiedArchiveMetadata](t)(WriteArchiveAtomic(deltaPath, &deltaInput))
	if deltaVerified.Manifest.SchemaVersion != core.ArchiveSchemaVersionNativeUse {
		t.Fatalf("schema = %d", deltaVerified.Manifest.SchemaVersion)
	}
	if !reflect.DeepEqual(deltaVerified.CanonicalSession.NativeUseEvidence, &evidence) {
		t.Fatalf("evidence = %+v", deltaVerified.CanonicalSession.NativeUseEvidence)
	}
	deltaInput.CanonicalSession.PendingPromptContext = archiveRef(text)
	deltaContext := archiveMust[VerifiedArchiveMetadata](t)(WriteArchiveAtomic(deltaPath, &deltaInput))
	if deltaContext.Manifest.SchemaVersion != core.ArchiveSchemaVersionPromptContext {
		t.Fatalf("schema = %d", deltaContext.Manifest.SchemaVersion)
	}
	if got := deltaContext.CanonicalSession.PendingPromptContext; got == nil || *got != text {
		t.Fatal("the pending prompt context did not round-trip with origin_delta")
	}
}

func uncompressedUntrackedExcess(manifest *core.ArchiveManifest) uint64 {
	var total uint64
	for index := range manifest.Payloads {
		payload := &manifest.Payloads[index]
		if (payload.Role.Kind == core.PayloadRoleGitUntrackedTar || payload.Role.Kind == core.PayloadRoleGitLinkedWorktreeUntrackedTar) &&
			payload.Size > 1024 {
			total += payload.Size - 1024
		}
	}
	return total
}

func compressedUntrackedEntries(t testing.TB, path string) uint64 {
	t.Helper()
	archive, err := zip.OpenReader(path)
	if err != nil {
		t.Fatal(err)
	}
	defer archive.Close()
	var total uint64
	for _, entry := range archive.File {
		if strings.Contains(entry.Name, "untracked.tar") {
			total += entry.CompressedSize64
		}
	}
	return total
}

func originDeltaRepository(repository *RepositorySnapshot) {
	repository.CommittedBundle = nil
	repository.StagedPatch = nil
	repository.UnstagedPatch = nil
	repository.UntrackedTar = nil
	repository.OperationPayloads = nil
	repository.LinkedWorktrees = nil
	repository.Metadata.SavedRefs = nil
	repository.Metadata.StashStack = nil
	repository.Metadata.GitOperation = nil
	origin := repository.Metadata.Origin
	head := repository.Metadata.HeadCommit
	branch := "main"
	if repository.Metadata.Branch != nil {
		branch = *repository.Metadata.Branch
	}
	repository.Metadata.OriginDelta = &core.WorkspaceSnapshotMetadata{
		OriginURL:             &origin,
		ObjectFormat:          "sha1",
		Notices:               []string{},
		Head:                  core.SnapshotHead{Kind: core.SnapshotHeadBranch, Name: branch, Commit: head},
		Refs:                  map[string]string{"refs/heads/main": head},
		BranchTracking:        map[string]core.BranchTracking{},
		Stash:                 []core.SnapshotStashEntry{},
		Worktrees:             []core.SnapshotWorktree{},
		InitializedSubmodules: []core.SnapshotSubmodule{},
		IndexGitlinks:         []core.SnapshotGitlink{},
		Prerequisites:         []string{},
	}
}

func snapshotFromVerified(t testing.TB, archive *VerifiedArchive, repository *core.RepositoryManifest) RepositorySnapshot {
	t.Helper()
	id := repository.Metadata.ID
	payload := func(role core.PayloadRole) []byte {
		t.Helper()
		data, err := archive.PayloadByRole(&role)
		if err != nil {
			t.Fatal(err)
		}
		return slices.Clone(data)
	}
	repositoryRole := func(kind core.PayloadRoleKind) core.PayloadRole {
		return core.PayloadRole{Kind: kind, RepositoryID: id}
	}
	snapshot := RepositorySnapshot{
		Metadata:        repository.Metadata,
		CommittedBundle: payload(repositoryRole(core.PayloadRoleGitBundle)),
		StagedPatch:     payload(repositoryRole(core.PayloadRoleGitStagedPatch)),
		UnstagedPatch:   payload(repositoryRole(core.PayloadRoleGitUnstagedPatch)),
		UntrackedTar:    payload(repositoryRole(core.PayloadRoleGitUntrackedTar)),
	}
	if repository.Metadata.GitOperation != nil {
		snapshot.OperationPayloads = &GitOperationPayloads{
			ConflictedWorktreeTar: payload(repositoryRole(core.PayloadRoleGitConflictedWorktreeTar)),
			StateTar:              payload(repositoryRole(core.PayloadRoleGitOperationStateTar)),
		}
	}
	for index := range repository.LinkedWorktrees {
		worktree := &repository.LinkedWorktrees[index]
		worktreeRole := func(kind core.PayloadRoleKind) core.PayloadRole {
			return core.PayloadRole{Kind: kind, RepositoryID: id, Worktree: uint32(index)}
		}
		snapshot.LinkedWorktrees = append(snapshot.LinkedWorktrees, LinkedWorktreeSnapshot{
			Metadata:      worktree.Metadata,
			StagedPatch:   payload(worktreeRole(core.PayloadRoleGitLinkedWorktreeStagedPatch)),
			UnstagedPatch: payload(worktreeRole(core.PayloadRoleGitLinkedWorktreeUnstagedPatch)),
			UntrackedTar:  payload(worktreeRole(core.PayloadRoleGitLinkedWorktreeUntrackedTar)),
		})
	}
	return snapshot
}

func archiveFileSize(t testing.TB, path string) uint64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return uint64(info.Size())
}

func archiveAssertSamePayload(t testing.TB, before, after *VerifiedArchive, role core.PayloadRole) {
	t.Helper()
	left, err := before.PayloadByRole(&role)
	if err != nil {
		t.Fatal(err)
	}
	right, err := after.PayloadByRole(&role)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(left, right) {
		t.Fatalf("%s changed", payloadRoleDebug(&role))
	}
}

func archiveAssertEmptyUntracked(t testing.TB, archive *VerifiedArchive, role core.PayloadRole) {
	t.Helper()
	body, err := archive.PayloadByRole(&role)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(body, emptyTar()) {
		t.Fatalf("%s was not emptied", payloadRoleDebug(&role))
	}
}

func TestPurgeReplacesPrimaryAndLinkedUntrackedFilesAndRestoresWithoutThem(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	origin := filepath.Join(directory, "origin")
	initializeRepository(t, origin)
	commitFile(t, origin, "base.txt", []byte("base\n"), "base")
	base := gitLine(origin, "rev-parse", "HEAD")
	source := cloneRepository(t, directory, origin, "source")
	commitFile(t, source, "first.txt", []byte("first\n"), "first")
	archiveWriteFile(t, filepath.Join(source, "base.txt"), []byte("stashed tracked\n"))
	archiveWriteFile(t, filepath.Join(source, "stash-only.txt"), []byte("stashed untracked\n"))
	git(source, "stash", "push", "-u", "-q", "-m", "holds untracked")
	archiveWriteFile(t, filepath.Join(source, "staged.txt"), []byte("staged\n"))
	git(source, "add", "staged.txt")
	archiveWriteFile(t, filepath.Join(source, "base.txt"), []byte("unstaged edit\n"))
	archiveWriteFile(t, filepath.Join(source, "scratch.txt"), []byte("scratch\n"))
	git(source, "worktree", "add", "-q", "-b", "lane", "lane")
	archiveWriteFile(t, filepath.Join(source, "lane", "lane-note.txt"), []byte("lane\n"))
	head := gitLine(source, "rev-parse", "HEAD")

	snapshot, err := CollectGitSnapshot(SystemGit{}, source, &GitCollectionSpec{
		ID:                  "repo",
		RelativeDestination: "repo",
		History:             GitHistoryModeCloneFrom(base),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.UntrackedTar) == 0 {
		t.Fatal("no untracked tar")
	}
	if len(snapshot.LinkedWorktrees) != 1 || len(snapshot.LinkedWorktrees[0].UntrackedTar) == 0 {
		t.Fatalf("linked worktrees = %d", len(snapshot.LinkedWorktrees))
	}
	if !slices.ContainsFunc(snapshot.Metadata.StashStack, func(entry core.SavedStashEntry) bool {
		return strings.Contains(entry.Message, "holds untracked")
	}) {
		t.Fatalf("stash stack = %+v", snapshot.Metadata.StashStack)
	}

	archiveInput := input()
	archiveInput.Bundle.ID = "repo"
	archiveInput.Bundle.PrimaryRepository = "repo"
	archiveInput.Repositories = []RepositorySnapshot{snapshot}
	sourceArchive := filepath.Join(directory, "legacy.hel.zip")
	written := archiveMust[VerifiedArchiveMetadata](t)(WriteArchiveAtomic(sourceArchive, &archiveInput))
	schema := written.Manifest.SchemaVersion
	if schema == core.ArchiveSchemaVersionOriginDelta {
		t.Fatalf("schema = %d", schema)
	}
	before := archiveMust[VerifiedArchive](t)(ReadArchiveVerified(sourceArchive))
	sourceLen := archiveFileSize(t, sourceArchive)

	destination := filepath.Join(directory, "purged.hel.zip")
	dryMissing := filepath.Join(directory, "no-such-dir", "dry.hel.zip")
	dry := archiveMust[ArchiveUntrackedPurgeReport](t)(PurgeUntrackedFromArchive(sourceArchive, dryMissing, true))
	if _, ok := dry.Kind.(ArchiveUntrackedPurgeKindDryRun); !ok {
		t.Fatalf("kind = %#v", dry.Kind)
	}
	if dry.BytesReclaimed == 0 {
		t.Fatal("a dry run reclaimed nothing")
	}
	archiveAssertNotExists(t, filepath.Join(directory, "no-such-dir"))
	if !slices.ContainsFunc(dry.StashUntrackedNotes, func(note StashUntrackedNote) bool {
		return note.RepositoryID == "repo" && strings.Contains(note.Message, "holds untracked")
	}) {
		t.Fatalf("notes = %+v", dry.StashUntrackedNotes)
	}

	report := archiveMust[ArchiveUntrackedPurgeReport](t)(PurgeUntrackedFromArchive(sourceArchive, destination, false))
	rewritten, ok := report.Kind.(ArchiveUntrackedPurgeKindRewritten)
	if !ok {
		t.Fatalf("expected a rewritten archive, got %#v", report.Kind)
	}
	if report.SchemaVersion != schema {
		t.Fatalf("schema = %d, want %d", report.SchemaVersion, schema)
	}
	uncompressed := uncompressedUntrackedExcess(&before.Manifest)
	if uncompressed <= dry.BytesReclaimed || uncompressed <= report.BytesReclaimed {
		t.Fatalf("uncompressed %d, dry %d, live %d", uncompressed, dry.BytesReclaimed, report.BytesReclaimed)
	}
	if want := saturatingSub(sourceLen, archiveFileSize(t, destination)); report.BytesReclaimed != want {
		t.Fatalf("reclaimed %d, want %d", report.BytesReclaimed, want)
	}
	if !reflect.DeepEqual(report.StashUntrackedNotes, dry.StashUntrackedNotes) {
		t.Fatalf("notes %+v, dry %+v", report.StashUntrackedNotes, dry.StashUntrackedNotes)
	}
	streamed := archiveMust[VerifiedArchiveMetadata](t)(VerifyArchiveStreaming(destination))
	if streamed.ArchiveSha256 != rewritten.ArchiveSha256 || streamed.Manifest.SchemaVersion != schema {
		t.Fatalf("streamed %s schema %d", streamed.ArchiveSha256, streamed.Manifest.SchemaVersion)
	}
	after := archiveMust[VerifiedArchive](t)(ReadArchiveVerified(destination))
	if after.ArchiveSha256 != rewritten.ArchiveSha256 {
		t.Fatalf("digest %s, want %s", after.ArchiveSha256, rewritten.ArchiveSha256)
	}
	if archiveFileSize(t, destination) >= sourceLen {
		t.Fatal("the purged archive is not smaller")
	}
	for _, role := range []core.PayloadRole{
		{Kind: core.PayloadRoleGitBundle, RepositoryID: "repo"},
		{Kind: core.PayloadRoleGitStagedPatch, RepositoryID: "repo"},
		{Kind: core.PayloadRoleGitUnstagedPatch, RepositoryID: "repo"},
		{Kind: core.PayloadRoleGitLinkedWorktreeStagedPatch, RepositoryID: "repo", Worktree: 0},
		{Kind: core.PayloadRoleGitLinkedWorktreeUnstagedPatch, RepositoryID: "repo", Worktree: 0},
		{Kind: core.PayloadRoleCanonicalSession},
	} {
		archiveAssertSamePayload(t, &before, &after, role)
	}
	for _, role := range []core.PayloadRole{
		{Kind: core.PayloadRoleGitUntrackedTar, RepositoryID: "repo"},
		{Kind: core.PayloadRoleGitLinkedWorktreeUntrackedTar, RepositoryID: "repo", Worktree: 0},
	} {
		archiveAssertEmptyUntracked(t, &after, role)
	}

	restored := snapshotFromVerified(t, &after, &after.Manifest.Repositories[0])
	destinationRepository := cloneRepository(t, directory, origin, "restored")
	if err := RestoreGitSnapshot(SystemGit{}, destinationRepository, &restored); err != nil {
		t.Fatal(err)
	}
	if got := gitLine(destinationRepository, "rev-parse", "HEAD"); got != head {
		t.Fatalf("HEAD %s, want %s", got, head)
	}
	for name, want := range map[string]string{
		"first.txt":  checkedOut(t, destinationRepository, "first.txt", []byte("first\n")),
		"staged.txt": "staged\n",
		"base.txt":   "unstaged edit\n",
	} {
		if got := archiveReadFile(t, filepath.Join(destinationRepository, name)); string(got) != want {
			t.Fatalf("%s = %q, want %q", name, got, want)
		}
	}
	if !bytes.Equal(git(destinationRepository, "diff", "--cached"), git(source, "diff", "--cached")) {
		t.Fatal("the staged diff changed")
	}
	if !bytes.Equal(git(destinationRepository, "diff"), git(source, "diff")) {
		t.Fatal("the unstaged diff changed")
	}
	archiveAssertNotExists(t, filepath.Join(destinationRepository, "scratch.txt"))
	archiveAssertNotExists(t, filepath.Join(destinationRepository, "lane", "lane-note.txt"))
	if info, err := os.Stat(filepath.Join(destinationRepository, "lane", ".git")); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("lane/.git is not a file: %v", err)
	}
}

func TestPurgeDryRunAndAlreadyCleanArchivesDoNotWrite(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	source := filepath.Join(directory, "source.hel.zip")
	sourceInput := input()
	archiveMust[VerifiedArchiveMetadata](t)(WriteArchiveAtomic(source, &sourceInput))
	destination := filepath.Join(directory, "dest.hel.zip")
	dry := archiveMust[ArchiveUntrackedPurgeReport](t)(PurgeUntrackedFromArchive(source, destination, true))
	if _, ok := dry.Kind.(ArchiveUntrackedPurgeKindDryRun); !ok {
		t.Fatalf("kind = %#v", dry.Kind)
	}
	if dry.BytesReclaimed == 0 {
		t.Fatal("a dry run reclaimed nothing")
	}
	archiveAssertNotExists(t, destination)

	for _, untracked := range [][]byte{nil, emptyTar()} {
		clean := input()
		for index := range clean.Repositories {
			clean.Repositories[index].UntrackedTar = slices.Clone(untracked)
		}
		cleanPath := filepath.Join(directory, fmt.Sprintf("clean-%d.hel.zip", len(untracked)))
		archiveMust[VerifiedArchiveMetadata](t)(WriteArchiveAtomic(cleanPath, &clean))
		cleanDestination := filepath.Join(directory, fmt.Sprintf("clean-%d-out.hel.zip", len(untracked)))
		report := archiveMust[ArchiveUntrackedPurgeReport](t)(PurgeUntrackedFromArchive(cleanPath, cleanDestination, false))
		if _, ok := report.Kind.(ArchiveUntrackedPurgeKindAlreadyClean); !ok {
			t.Fatalf("kind = %#v", report.Kind)
		}
		if report.BytesReclaimed != 0 {
			t.Fatalf("reclaimed %d", report.BytesReclaimed)
		}
		archiveAssertNotExists(t, cleanDestination)
	}
}

func TestPurgeReportsOnDiskBytesForACompressibleUntrackedPayload(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	archiveInput := input()
	repetitive := bytes.Repeat([]byte{'a'}, 64*1024)
	archiveInput.Repositories[0].UntrackedTar = tarWithFile("pad.txt", repetitive, 0o644)
	archiveInput.Repositories[1].UntrackedTar = nil
	source := filepath.Join(directory, "compressible.hel.zip")
	archiveMust[VerifiedArchiveMetadata](t)(WriteArchiveAtomic(source, &archiveInput))
	before := archiveMust[VerifiedArchiveMetadata](t)(VerifyArchiveStreaming(source))
	uncompressed := uncompressedUntrackedExcess(&before.Manifest)
	removed := compressedUntrackedEntries(t, source)
	if uncompressed <= 60_000 || removed >= uncompressed {
		t.Fatalf("uncompressed %d, removed %d", uncompressed, removed)
	}

	dry := archiveMust[ArchiveUntrackedPurgeReport](t)(PurgeUntrackedFromArchive(source, filepath.Join(directory, "dry.hel.zip"), true))
	if _, ok := dry.Kind.(ArchiveUntrackedPurgeKindDryRun); !ok {
		t.Fatalf("kind = %#v", dry.Kind)
	}
	if dry.BytesReclaimed == 0 || dry.BytesReclaimed > removed || removed-dry.BytesReclaimed >= 2048 ||
		dry.BytesReclaimed >= uncompressed {
		t.Fatalf("dry %d, removed %d, uncompressed %d", dry.BytesReclaimed, removed, uncompressed)
	}
	archiveAssertNotExists(t, filepath.Join(directory, "dry.hel.zip"))

	oldLen := archiveFileSize(t, source)
	destination := filepath.Join(directory, "purged.hel.zip")
	report := archiveMust[ArchiveUntrackedPurgeReport](t)(PurgeUntrackedFromArchive(source, destination, false))
	newLen := archiveFileSize(t, destination)
	if _, ok := report.Kind.(ArchiveUntrackedPurgeKindRewritten); !ok {
		t.Fatalf("kind = %#v", report.Kind)
	}
	if report.BytesReclaimed != saturatingSub(oldLen, newLen) || report.BytesReclaimed == 0 ||
		report.BytesReclaimed >= uncompressed {
		t.Fatalf("reclaimed %d, old %d, new %d, uncompressed %d", report.BytesReclaimed, oldLen, newLen, uncompressed)
	}
}

func TestPurgeReportsOriginDeltaAndStillRewritesAMixedArchive(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	full := input()
	for index := range full.Repositories {
		originDeltaRepository(&full.Repositories[index])
	}
	fullPath := filepath.Join(directory, "origin.hel.zip")
	archiveMust[VerifiedArchiveMetadata](t)(WriteArchiveAtomic(fullPath, &full))
	fullDestination := filepath.Join(directory, "origin-out.hel.zip")
	report := archiveMust[ArchiveUntrackedPurgeReport](t)(PurgeUntrackedFromArchive(fullPath, fullDestination, false))
	if _, ok := report.Kind.(ArchiveUntrackedPurgeKindAlreadyNewFormat); !ok {
		t.Fatalf("kind = %#v", report.Kind)
	}
	archiveAssertNotExists(t, fullDestination)

	mixed := input()
	originDeltaRepository(&mixed.Repositories[0])
	mixedPath := filepath.Join(directory, "mixed.hel.zip")
	written := archiveMust[VerifiedArchiveMetadata](t)(WriteArchiveAtomic(mixedPath, &mixed))
	if written.Manifest.SchemaVersion < core.ArchiveSchemaVersionOriginDelta {
		t.Fatalf("schema = %d", written.Manifest.SchemaVersion)
	}
	mixedDestination := filepath.Join(directory, "mixed-out.hel.zip")
	purged := archiveMust[ArchiveUntrackedPurgeReport](t)(PurgeUntrackedFromArchive(mixedPath, mixedDestination, false))
	if _, ok := purged.Kind.(ArchiveUntrackedPurgeKindRewritten); !ok {
		t.Fatalf("kind = %#v", purged.Kind)
	}
	verified := archiveMust[VerifiedArchiveMetadata](t)(VerifyArchiveStreaming(mixedDestination))
	if verified.Manifest.SchemaVersion != written.Manifest.SchemaVersion {
		t.Fatalf("schema = %d, want %d", verified.Manifest.SchemaVersion, written.Manifest.SchemaVersion)
	}
	if verified.Manifest.Repositories[0].Metadata.OriginDelta == nil ||
		verified.Manifest.Repositories[1].Metadata.OriginDelta != nil {
		t.Fatal("origin delta metadata moved")
	}
	after := archiveMust[VerifiedArchive](t)(ReadArchiveVerified(mixedDestination))
	archiveAssertEmptyUntracked(t, &after, core.PayloadRole{Kind: core.PayloadRoleGitUntrackedTar, RepositoryID: "worker"})
}

func TestPurgeKeepsSchema3WhenOnlyTheUntrackedTarWasSharded(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	archiveInput := input()
	large := tarWithFile("big.bin", bytes.Repeat([]byte{'x'}, testPartBytes), 0o644)
	if len(large) <= testPartBytes {
		t.Fatalf("tar is %d bytes", len(large))
	}
	archiveInput.Repositories[0].UntrackedTar = large
	source := filepath.Join(directory, "sharded.hel.zip")
	if err := writeArchiveInstalledWithPartSize(source, &archiveInput, testPartBytes); err != nil {
		t.Fatal(err)
	}
	before := archiveMust[VerifiedArchiveMetadata](t)(VerifyArchiveStreaming(source))
	if before.Manifest.SchemaVersion != core.ArchiveSchemaVersionSharded {
		t.Fatalf("schema = %d", before.Manifest.SchemaVersion)
	}
	if !slices.ContainsFunc(before.Manifest.Payloads, func(payload core.PayloadDescriptor) bool {
		return payload.Role.Kind == core.PayloadRoleGitUntrackedTar && len(payload.Parts) > 1
	}) {
		t.Fatal("the untracked tar was not sharded")
	}
	destination := filepath.Join(directory, "sharded-purged.hel.zip")
	oldLen := archiveFileSize(t, source)
	uncompressed := uncompressedUntrackedExcess(&before.Manifest)
	removed := compressedUntrackedEntries(t, source)
	dry := archiveMust[ArchiveUntrackedPurgeReport](t)(PurgeUntrackedFromArchive(source, filepath.Join(directory, "sharded-dry.hel.zip"), true))
	if _, ok := dry.Kind.(ArchiveUntrackedPurgeKindDryRun); !ok {
		t.Fatalf("kind = %#v", dry.Kind)
	}
	if dry.BytesReclaimed == 0 || dry.BytesReclaimed > removed || removed-dry.BytesReclaimed >= 2048 ||
		dry.BytesReclaimed >= uncompressed {
		t.Fatalf("dry %d, removed %d, uncompressed %d", dry.BytesReclaimed, removed, uncompressed)
	}
	report := archiveMust[ArchiveUntrackedPurgeReport](t)(PurgeUntrackedFromArchive(source, destination, false))
	if _, ok := report.Kind.(ArchiveUntrackedPurgeKindRewritten); !ok {
		t.Fatalf("kind = %#v", report.Kind)
	}
	if report.BytesReclaimed != saturatingSub(oldLen, archiveFileSize(t, destination)) || report.BytesReclaimed == 0 ||
		report.BytesReclaimed >= uncompressed {
		t.Fatalf("reclaimed %d, uncompressed %d", report.BytesReclaimed, uncompressed)
	}
	after := archiveMust[VerifiedArchiveMetadata](t)(VerifyArchiveStreaming(destination))
	if after.Manifest.SchemaVersion != core.ArchiveSchemaVersionSharded {
		t.Fatalf("schema = %d", after.Manifest.SchemaVersion)
	}
	untrackedRole := core.PayloadRole{Kind: core.PayloadRoleGitUntrackedTar, RepositoryID: "hel"}
	index := slices.IndexFunc(after.Manifest.Payloads, func(payload core.PayloadDescriptor) bool {
		return payload.Role == untrackedRole
	})
	if index < 0 {
		t.Fatal("the untracked payload is missing")
	}
	untracked := after.Manifest.Payloads[index]
	if untracked.Size != 1024 || len(untracked.Parts) <= 1 {
		t.Fatalf("untracked size %d parts %d", untracked.Size, len(untracked.Parts))
	}
	read := archiveMust[VerifiedArchive](t)(ReadArchiveVerified(destination))
	archiveAssertEmptyUntracked(t, &read, untrackedRole)
}

func TestPurgePreservesOperationStateAndOtherPayloads(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	archiveInput := input()
	object := strings.Repeat("a", 40)
	archiveInput.Repositories[0].Metadata.GitOperation = &core.SavedGitOperation{
		Unmerged: []core.SavedUnmergedEntry{{
			Path:   "conflict.txt",
			Stage:  2,
			Mode:   "100644",
			Object: object,
		}},
		MissingWorktreePaths: []string{},
		Objects:              []string{object},
	}
	archiveInput.Repositories[0].OperationPayloads = &GitOperationPayloads{
		ConflictedWorktreeTar: tarWithFile("conflict.txt", []byte("<<<<<<<\n"), 0o644),
		StateTar:              tarWithFile("MERGE_HEAD", []byte("abc\n"), 0o644),
	}
	source := filepath.Join(directory, "operation.hel.zip")
	archiveMust[VerifiedArchiveMetadata](t)(WriteArchiveAtomic(source, &archiveInput))
	before := archiveMust[VerifiedArchive](t)(ReadArchiveVerified(source))
	destination := filepath.Join(directory, "operation-purged.hel.zip")
	report := archiveMust[ArchiveUntrackedPurgeReport](t)(PurgeUntrackedFromArchive(source, destination, false))
	if report.SchemaVersion != before.Manifest.SchemaVersion {
		t.Fatalf("schema = %d, want %d", report.SchemaVersion, before.Manifest.SchemaVersion)
	}
	after := archiveMust[VerifiedArchive](t)(ReadArchiveVerified(destination))
	if after.Manifest.SchemaVersion != before.Manifest.SchemaVersion {
		t.Fatalf("schema = %d, want %d", after.Manifest.SchemaVersion, before.Manifest.SchemaVersion)
	}
	for _, role := range []core.PayloadRole{
		{Kind: core.PayloadRoleGitOperationStateTar, RepositoryID: "hel"},
		{Kind: core.PayloadRoleGitConflictedWorktreeTar, RepositoryID: "hel"},
		{Kind: core.PayloadRoleGitBundle, RepositoryID: "hel"},
		{Kind: core.PayloadRoleGitStagedPatch, RepositoryID: "hel"},
		{Kind: core.PayloadRoleNativeArtifact, RelativePath: "sessions/native-1/rollout.jsonl"},
	} {
		archiveAssertSamePayload(t, &before, &after, role)
	}
	archiveAssertEmptyUntracked(t, &after, core.PayloadRole{Kind: core.PayloadRoleGitUntrackedTar, RepositoryID: "hel"})
}

func TestPurgeLeavesAnExistingDestinationArchiveUntouched(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	source := filepath.Join(directory, "source.hel.zip")
	sourceInput := input()
	archiveMust[VerifiedArchiveMetadata](t)(WriteArchiveAtomic(source, &sourceInput))
	sourceBytes := archiveReadFile(t, source)
	destination := filepath.Join(directory, "dest.hel.zip")
	archiveWriteFile(t, destination, []byte("keep-me"))
	_, err := PurgeUntrackedFromArchive(source, destination, false)
	archiveAssertErrorContains(t, err, "existing")
	if got := archiveReadFile(t, destination); string(got) != "keep-me" {
		t.Fatalf("destination = %q", got)
	}
	if !bytes.Equal(archiveReadFile(t, source), sourceBytes) {
		t.Fatal("the source archive changed")
	}
}

func TestPurgeDetectsUntrackedStashEntriesInAShardedBundleWithoutBufferingBlobs(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	// Identical bytes zlib-compress to a single shard. A counter does not, so
	// the bundle crosses several part boundaries while its blob stays large.
	blob := make([]byte, 200*1024)
	for index := range blob {
		blob[index] = byte(index * 17)
	}
	bundle, stashCommit := bundleWithUntrackedStash(t, blob)
	archiveInput := input()
	archiveInput.Repositories[0].CommittedBundle = bundle
	archiveInput.Repositories[0].Metadata.StashStack = []core.SavedStashEntry{{
		Commit:  stashCommit,
		Message: "holds untracked",
	}}
	manifest, payloads, err := prepareArchiveWithPartSize(&archiveInput, testPartBytes)
	if err != nil {
		t.Fatal(err)
	}
	bundleRole := core.PayloadRole{Kind: core.PayloadRoleGitBundle, RepositoryID: "hel"}
	bundleIndex := slices.IndexFunc(payloads, func(payload pendingPayload) bool {
		return payload.descriptor.Role == bundleRole
	})
	if bundleIndex < 0 {
		t.Fatal("the bundle payload is missing")
	}
	data := payloads[bundleIndex].data
	// Stored bundles are not split by the writer. Cut this one explicitly so
	// the reader has to walk every shard in order.
	partBytes := max(len(data)/3, 1)
	if len(data) <= partBytes {
		t.Fatalf("bundle is %d bytes", len(data))
	}
	path := payloads[bundleIndex].descriptor.Path
	var parts []core.PayloadPartDescriptor
	for index, chunk := range slices.Collect(slices.Chunk(data, partBytes)) {
		parts = append(parts, core.PayloadPartDescriptor{
			Path:   payloadPartPath(path, index),
			Sha256: digestBytes(chunk),
			Size:   uint64(len(chunk)),
		})
	}
	if len(parts) <= 1 {
		t.Fatalf("parts = %d", len(parts))
	}
	payloads[bundleIndex].descriptor.Parts = slices.Clone(parts)
	for index := range manifest.Payloads {
		if manifest.Payloads[index].Path == path {
			manifest.Payloads[index].Parts = parts
		}
	}

	source := filepath.Join(directory, "sharded-bundle.hel.zip")
	temporary, err := os.CreateTemp(directory, ".tmp")
	if err != nil {
		t.Fatal(err)
	}
	if err := restrictArchivePermissions(temporary.Name()); err != nil {
		t.Fatal(err)
	}
	if err := writeZip(context.Background(), temporary, directory, &manifest, payloads); err != nil {
		t.Fatal(err)
	}
	if err := temporary.Sync(); err != nil {
		t.Fatal(err)
	}
	if err := temporary.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(temporary.Name(), source); err != nil {
		t.Fatal(err)
	}
	if err := restrictArchivePermissions(source); err != nil {
		t.Fatal(err)
	}
	verified := archiveMust[VerifiedArchiveMetadata](t)(VerifyArchiveStreaming(source))
	if !slices.ContainsFunc(verified.Manifest.Payloads, func(payload core.PayloadDescriptor) bool {
		return payload.Role == bundleRole && len(payload.Parts) > 1
	}) {
		t.Fatal("the bundle is not sharded")
	}

	destination := filepath.Join(directory, "sharded-out.hel.zip")
	resetBundleDiscardStats()
	report := archiveMust[ArchiveUntrackedPurgeReport](t)(PurgeUntrackedFromArchive(source, destination, true))
	if _, ok := report.Kind.(ArchiveUntrackedPurgeKindDryRun); !ok {
		t.Fatalf("kind = %#v", report.Kind)
	}
	archiveAssertNotExists(t, destination)
	if !slices.ContainsFunc(report.StashUntrackedNotes, func(note StashUntrackedNote) bool {
		return note.RepositoryID == "hel" && strings.Contains(note.Message, "holds untracked")
	}) {
		t.Fatalf("notes = %+v", report.StashUntrackedNotes)
	}
	peak, total := bundleDiscardStats()
	if peak == 0 || peak > 8*1024 {
		t.Fatalf("discard peak %d", peak)
	}
	if total < uint64(len(blob)) {
		t.Fatalf("discarded %d bytes of a %d byte blob", total, len(blob))
	}
}

func bundleWithUntrackedStash(t testing.TB, blob []byte) ([]byte, string) {
	t.Helper()
	commit := []byte("tree 4b825dc642cb6eb9a060e54bf8d69288fbee4904\n" +
		"parent 0000000000000000000000000000000000000001\n" +
		"parent 0000000000000000000000000000000000000002\n" +
		"parent 0000000000000000000000000000000000000003\n" +
		"author T <t@t> 1 +0000\n" +
		"committer T <t@t> 1 +0000\n" +
		"\n" +
		"holds untracked\n")
	oid := gitObjectID("commit", commit, false)
	pack := []byte("PACK")
	pack = binary.BigEndian.AppendUint32(pack, 2)
	pack = binary.BigEndian.AppendUint32(pack, 2)
	pack = pushStoredObject(t, pack, 1, commit)
	pack = pushStoredObject(t, pack, 3, blob)
	pack = append(pack, make([]byte, 20)...)
	return append([]byte("# v2 git bundle\n\n"), pack...), oid
}

func pushStoredObject(t testing.TB, pack []byte, kind byte, body []byte) []byte {
	t.Helper()
	size := len(body)
	first := kind<<4 | byte(size&0x0f)
	size >>= 4
	if size > 0 {
		first |= 0x80
	}
	pack = append(pack, first)
	for size > 0 {
		b := byte(size & 0x7f)
		size >>= 7
		if size > 0 {
			b |= 0x80
		}
		pack = append(pack, b)
	}
	var compressed bytes.Buffer
	encoder := zlib.NewWriter(&compressed)
	if _, err := encoder.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := encoder.Close(); err != nil {
		t.Fatal(err)
	}
	return append(pack, compressed.Bytes()...)
}

func TestOlderArchivesWithoutTerminalDetailMetadataStillRestoreFullOutput(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	path := filepath.Join(directory, "legacy.hel.zip")
	legacy := input()
	output := strings.Repeat("terminal log line\n", 8*1024)
	legacy.CanonicalSession.Transcript = append(legacy.CanonicalSession.Transcript, core.CanonicalTranscriptItem{
		StableID:        "terminal:legacy",
		Position:        3,
		CreatedAtMs:     104,
		LastChangedAtMs: 104,
		Body: core.CanonicalTranscriptBodyTerminalOutput{
			Record: core.CanonicalTerminalOutput{
				TerminalID: "legacy",
				Output:     output,
				ExitCode:   archiveRef(uint32(1)),
			},
		},
	})
	archiveMust[VerifiedArchiveMetadata](t)(WriteArchiveAtomic(path, &legacy))
	reader, entry := archiveZipEntry(t, path, "canonical/session.json")
	defer reader.Close()
	opened, err := entry.Open()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(opened)
	opened.Close()
	if err != nil {
		t.Fatal(err)
	}
	var session struct {
		Transcript []struct {
			Body map[string]json.RawMessage `json:"body"`
		} `json:"transcript"`
	}
	if err := json.Unmarshal(raw, &session); err != nil {
		t.Fatal(err)
	}
	oldBody := session.Transcript[2].Body
	var record struct {
		Output string `json:"output"`
	}
	if err := json.Unmarshal(oldBody["record"], &record); err != nil {
		t.Fatal(err)
	}
	if record.Output != output {
		t.Fatal("the archived output changed")
	}
	for _, field := range []string{"output_line_count", "first_error_line", "detail_trimmed"} {
		if _, present := oldBody[field]; present {
			t.Fatalf("%s was written", field)
		}
	}

	archive := archiveMust[VerifiedArchiveMetadata](t)(VerifyArchiveStreaming(path))
	archiveAssertSameJSON(t, legacy.CanonicalSession.Transcript[2], archive.CanonicalSession.Transcript[2])
}

func TestCancelWhileWritingStoredGitPack(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	pack := filepath.Join(dir, "pack")
	checkpointNoError(t, os.WriteFile(pack, make([]byte, 1<<20), 0o600))
	source := input()
	source.Repositories = source.Repositories[:1]
	originDeltaRepository(&source.Repositories[0])
	source.Repositories[0].OriginDeltaPack = &pack
	manifest, payloads, err := prepareArchive(&source)
	checkpointNoError(t, err)

	// Stop consuming partway through the uncompressed pack. The next
	// read after cancellation must end the ZIP before the rest is written.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	reader, writer := io.Pipe()
	defer reader.Close()
	go func() {
		writer.CloseWithError(writeZip(ctx, writer, dir, &manifest, payloads))
	}()
	_, err = io.CopyN(io.Discard, reader, 128<<10)
	checkpointNoError(t, err)
	cancel()
	remaining, err := io.Copy(io.Discard, reader)
	if !errors.Is(err, context.Canceled) || remaining >= (1<<20)-(128<<10) {
		t.Fatalf("after cancellation wrote %d bytes, error %v", remaining, err)
	}
}

func TestMirrorArchiveTrimsPublishedLogsAndRemovesStaging(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	log := bytes.Repeat([]byte{'a'}, 100*1024)
	log = append(log, "\npartial"...)
	checkpointNoError(t, os.WriteFile(filepath.Join(root, "log"), log, 0o644))
	encoder := archiveMust[*zstd.Encoder](t)(zstd.NewWriter(nil))
	defer encoder.Close()
	frame := encoder.EncodeAll([]byte("first\n"), nil)
	second := encoder.EncodeAll([]byte("second\n"), nil)
	compressed := append(append([]byte{}, frame...), second[:len(second)-2]...)
	checkpointNoError(t, os.WriteFile(filepath.Join(root, "compressed"), compressed, 0o644))
	sha := func(data []byte) string {
		sum := sha256.Sum256(data)
		return core.LowerHex(sum[:])
	}
	file := func(path, storage string, syncType core.SyncType, length uint64) ManifestFile {
		return ManifestFile{
			Path:        path,
			SyncType:    syncType,
			Inode:       nil,
			Storage:     storage,
			Len:         length,
			Sha256:      nil,
			ChunkHashes: []string{},
			TailSha256:  nil,
			PageSize:    nil,
			PageHashes:  []string{},
			Patches:     []SqlitePatch{},
		}
	}
	mirror := Manifest{
		RepositoriesCovered: []string{},
		PrimaryRepository:   nil,
		Files: []ManifestFile{
			file("native/log", "log", core.SyncTypeAppendLog, uint64(len(log))),
			file("native/compressed", "compressed", core.SyncTypeCompressedAppendLog, uint64(len(compressed))),
		},
		WorkerFieldsOrdinal: 0,
		Trigger:             "test",
		Git:                 core.GitCaptureBorrowed{},
		GitOrdinal:          nil,
		GitOrdinals:         map[string]uint64{},
		GitCaptureTimes:     nil,
		GitNotices:          []string{},
	}
	mirror.Files[0].ChunkHashes = []string{sha(log)}
	mirror.Files[1].ChunkHashes = []string{sha(compressed)}
	dbPath := filepath.Join(root, "db")
	db := archiveMust[*sql.DB](t)(sql.Open("sqlite", core.SQLiteFileURI(dbPath, "")))
	defer db.Close()
	db.SetMaxOpenConns(1)
	_, err := db.Exec("CREATE TABLE data (value TEXT); INSERT INTO data VALUES ('base');")
	checkpointNoError(t, err)
	base := archiveMust[[]byte](t)(os.ReadFile(dbPath))
	checkpointNoError(t, os.WriteFile(filepath.Join(root, "base"), base, 0o644))
	pageSize := int(binary.BigEndian.Uint16(base[16:18]))
	previous := base
	patches := []SqlitePatch{}
	for _, value := range []string{"one", "two"} {
		_, err := db.Exec("INSERT INTO data VALUES (?1)", value)
		checkpointNoError(t, err)
		current := archiveMust[[]byte](t)(os.ReadFile(dbPath))
		patchBytes := []byte{}
		pages := []uint32{}
		for index := 0; (index+1)*pageSize <= len(current); index++ {
			page := current[index*pageSize : (index+1)*pageSize]
			if (index+1)*pageSize > len(previous) || !bytes.Equal(previous[index*pageSize:(index+1)*pageSize], page) {
				pages = append(pages, uint32(index))
				patchBytes = append(patchBytes, page...)
			}
		}
		name := "patch-" + value
		checkpointNoError(t, os.WriteFile(filepath.Join(root, name), patchBytes, 0o644))
		patches = append(patches, SqlitePatch{
			Storage:    name,
			Pages:      pages,
			PageCount:  uint32(len(current) / pageSize),
			DataOffset: 0,
		})
		previous = current
	}
	checkpointNoError(t, db.Close())
	sqlite := file("native/database", "base", core.SyncTypeSqlitePages, uint64(len(previous)))
	size := uint32(pageSize)
	sqlite.PageSize = &size
	sqlite.PageHashes = []string{}
	for index := 0; (index+1)*pageSize <= len(previous); index++ {
		sqlite.PageHashes = append(sqlite.PageHashes, sha(previous[index*pageSize:(index+1)*pageSize]))
	}
	sqlite.Patches = patches
	mirror.Files = append(mirror.Files, sqlite)
	checkpointNoError(t, os.WriteFile(filepath.Join(root, "whole"), []byte("whole"), 0o644))
	whole := file("native/whole", "whole", core.SyncTypeWholeFile, 5)
	wholeHash := sha([]byte("whole"))
	whole.Sha256 = &wholeHash
	mirror.Files = append(mirror.Files, whole)
	source := input()
	archive := archiveMust[*TransientArchive](t)(SynthesizeMirrorArchive(root, &mirror, source.CanonicalSession,
		source.Session, source.Target, source.Bundle, []core.RepositoryMetadata{}, nil, root))
	verified := archiveMust[VerifiedArchive](t)(ReadArchiveVerified(archive.Path))
	if got := len(verified.Payloads["native/log"]); got != 100*1024+1 {
		t.Fatalf("the log kept %d bytes", got)
	}
	if !bytes.Equal(verified.Payloads["native/compressed"], frame) {
		t.Fatal("the compressed log kept more than its whole frame")
	}
	restoredDB := filepath.Join(root, "restored-db")
	checkpointNoError(t, os.WriteFile(restoredDB, verified.Payloads["native/database"], 0o644))
	restored := archiveMust[*sql.DB](t)(sql.Open("sqlite", core.SQLiteFileURI(restoredDB, "")))
	defer restored.Close()
	var count int64
	checkpointNoError(t, restored.QueryRow("SELECT count(*) FROM data").Scan(&count))
	if count != 3 {
		t.Fatalf("%d rows were restored", count)
	}
	if string(verified.Payloads["native/whole"]) != "whole" {
		t.Fatalf("whole file %q", verified.Payloads["native/whole"])
	}
	checkpointNoError(t, os.WriteFile(filepath.Join(root, "whole"), []byte("wrong"), 0o644))
	if err := ValidatePublishedFiles(root, &mirror); err == nil {
		t.Fatal("a changed mirror file validated")
	}
	path := archive.Path
	checkpointNoError(t, archive.Close())
	archiveAssertNotExists(t, path)
}

func TestArchiveOriginRejectsAndRedactsSshPasswords(t *testing.T) {
	t.Parallel()
	origin := "ssh://git:secret@example.com/project"
	if !core.OriginContainsCredentials(origin) {
		t.Fatal("an SSH password was not recognized")
	}
	redacted := core.RedactOriginCredentials(origin)
	if redacted != "ssh://git@example.com/project" {
		t.Fatalf("redacted %q", redacted)
	}
	if core.OriginContainsCredentials("ssh://git@example.com/project") {
		t.Fatal("an SSH user name alone was taken for a credential")
	}
}

// A checkpoint made from a session mirror records neither a commit nor a
// branch, so it must not be mistaken for a branch with no commit.
func TestRestoringASnapshotWithNoCommitAndNoBranchIsRefusedBeforeItChangesTheCheckout(t *testing.T) {
	t.Parallel()
	temp := t.TempDir()
	checkout := filepath.Join(temp, "checkout")
	gitLine(temp, "init", "-q", "-b", "mj/session", checkout)
	gitLine(checkout, "-c", "user.name=T", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "start")
	before := gitLine(checkout, "rev-parse", "HEAD")
	archiveInput := input()
	archiveInput.Repositories = []RepositorySnapshot{{Metadata: core.RepositoryMetadata{ID: "hel", RelativeDestination: "checkout"}}}
	path := filepath.Join(temp, "session.hel.zip")
	archiveMust[VerifiedArchiveMetadata](t)(WriteArchiveAtomic(path, &archiveInput))

	_, ontoBranch := RestoreSingleRepositoryOntoBranch(path, checkout, "mj/session", SystemGit{})
	for _, err := range []error{ontoBranch, RestoreRepositories(path, temp, SystemGit{})} {
		archiveAssertErrorContains(t, err, "neither a commit nor a branch")
	}
	if after := gitLine(checkout, "rev-parse", "HEAD"); after != before {
		t.Fatalf("HEAD = %s, want %s", after, before)
	}
}

// A checkpoint records HEAD's branch by its name under refs/heads/. Git's
// short name for a branch that shares its name with a tag is heads/<name>,
// which a restore took for the branch refs/heads/heads/<name> (#3419).
func TestACheckpointRestoresHEADsBranchBesideATagOfTheSameName(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name    string
		prepare func(t *testing.T, source string)
	}{
		{"branch with commits", func(t *testing.T, source string) {
			git(source, "switch", "-q", "-c", "topic")
			git(source, "tag", "topic")
			commitFile(t, source, "topic.txt", []byte("topic\n"), "topic")
		}},
		{"branch with no commit", func(t *testing.T, source string) {
			git(source, "tag", "topic")
			git(source, "switch", "-q", "--orphan", "topic")
			archiveWriteFile(t, filepath.Join(source, "topic.txt"), []byte("topic\n"))
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			directory := t.TempDir()
			origin := filepath.Join(directory, "origin")
			initializeRepository(t, origin)
			commitFile(t, origin, "base.txt", []byte("base\n"), "base")
			source := cloneRepository(t, directory, origin, "source")
			base := gitLine(source, "rev-parse", "HEAD")
			test.prepare(t, source)
			snapshot, err := CollectGitSnapshot(SystemGit{}, source, &GitCollectionSpec{
				ID: "repo", RelativeDestination: "repo", History: GitHistoryModeDeltaFrom(base),
			})
			if err != nil {
				t.Fatal(err)
			}
			destination := cloneRepository(t, directory, origin, "destination")
			if err := RestoreGitSnapshot(SystemGit{}, destination, &snapshot); err != nil {
				t.Fatal(err)
			}
			if head := gitLine(destination, "symbolic-ref", "HEAD"); head != "refs/heads/topic" {
				t.Fatalf("restored HEAD is %s, want refs/heads/topic", head)
			}
		})
	}
}

func TestCheckpointNetworkGitDiagnostics(t *testing.T) {
	const url = "https://example.org/app.git?token=private"
	git := newScriptedGit(
		scriptedGitAnswer{"repo", "for-each-ref", GitOutput{}},
		scriptedGitAnswer{"repo", "config", GitOutput{Status: 1}},
		scriptedGitAnswer{"repo", "rev-parse", scriptedAnswer(".git")},
		scriptedGitAnswer{"repo", "check-ref-format", scriptedAnswer("main")},
		scriptedGitAnswer{"repo", "remote", scriptedAnswer("origin")},
		scriptedGitAnswer{"repo", "fetch", GitOutput{Status: 128, Stderr: []byte("cannot fetch " + url)}},
		scriptedGitAnswer{"repo", "push", GitOutput{Status: 1, Stdout: []byte("To " + url + "\n!\tHEAD:refs/heads/main\t[rejected] (fetch first)\n")}},
	)
	fetch := RepairOriginRefs(git, "repo", "app")
	_, push := PushBranch(git, "repo", "main")
	behind, ok := push.(PushBranchErrorNonFastForward)
	if !ok {
		t.Fatalf("push rejection = %v", push)
	}
	for _, err := range []error{fetch, behind.Err} {
		if err == nil || !strings.Contains(err.Error(), "https://example.org/app.git") || strings.Contains(err.Error(), "private") {
			t.Errorf("diagnostic = %v", err)
		}
	}
}

func TestCheckpointRestoresUnbornBranchAlongsideCommittedHistory(t *testing.T) {
	t.Parallel()
	origin := filepath.Join(t.TempDir(), "origin")
	initializeRepository(t, origin)
	commitFile(t, origin, "base", []byte("base"), "base")
	base := gitLine(origin, "rev-parse", "HEAD")

	for _, test := range []struct {
		name string
		mode GitHistoryMode
	}{
		{"clone", GitHistoryModeCloneFrom(base)},
		{"session", GitHistoryModeSessionDelta{}},
		{"delta", GitHistoryModeDeltaFrom(base)},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			source := cloneRepository(t, dir, origin, "source")
			git(source, "switch", "-qc", "other")
			commitFile(t, source, "local", []byte("local"), "local")
			git(source, "switch", "-q", "--orphan", "pages")
			archiveWriteFile(t, filepath.Join(source, "index.html"), []byte("page"))
			git(source, "add", "index.html")

			snapshot, err := CollectGitSnapshot(SystemGit{}, source, &GitCollectionSpec{
				ID: "repo", RelativeDestination: "repo", History: test.mode,
			})
			if err != nil {
				t.Fatal(err)
			}
			dest := cloneRepository(t, dir, origin, test.name)
			wantOther := base
			if _, clone := test.mode.(GitHistoryModeCloneFrom); clone {
				wantOther = gitLine(source, "rev-parse", "refs/heads/other")
			} else {
				// Deltas leave the destination's other branches alone.
				git(dest, "branch", "other", base)
			}
			if err := RestoreGitSnapshot(SystemGit{}, dest, &snapshot); err != nil {
				t.Fatal(err)
			}
			if head := gitLine(dest, "symbolic-ref", "HEAD"); head != "refs/heads/pages" || gitSucceeds(t, dest, "rev-parse", "--verify", "HEAD") {
				t.Fatalf("expected unborn pages, HEAD points to %s", head)
			}
			if got := gitLine(dest, "rev-parse", "refs/heads/other"); got != wantOther {
				t.Fatalf("other = %s, want %s", got, wantOther)
			}
			if got := gitLine(dest, "status", "--porcelain"); got != "A  index.html" {
				t.Fatalf("status = %q", got)
			}
			if got := gitLine(dest, "show", ":index.html"); got != "page" {
				t.Fatalf("staged page = %q", got)
			}
		})
	}
}

func TestSystemGitSessionEnvironment(t *testing.T) {
	t.Setenv("SSH_ASKPASS_REQUIRE", "never")
	t.Setenv("MJ_PARENT_ONLY", "yes")
	runner := SystemGit{Env: map[string]string{"GIT_CONFIG": "ignored", "GIT_INDEX_FILE": "session", "GIT_CONFIG_PARAMETERS": "'test.key=session'"}}
	cmd := &GitCommand{Env: [][2]string{{"GIT_INDEX_FILE", "command"}}}
	got := runner.prepareGitCommand("", cmd).Env
	for _, entry := range []string{"GIT_INDEX_FILE=command", "SSH_ASKPASS_REQUIRE=force", "SSH_ASKPASS=false", "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_PARAMETERS='test.key=session'"} {
		if !slices.Contains(got, entry) {
			t.Errorf("missing %s", entry)
		}
	}
	if slices.Contains(got, "GIT_CONFIG=ignored") || slices.Contains(got, "MJ_PARENT_ONLY=yes") || runner.Env["GIT_INDEX_FILE"] != "session" {
		t.Fatal("environment was inherited or mutated")
	}
	runner.Env["SSH_ASKPASS_REQUIRE"] = "prefer"
	if !slices.Contains(runner.prepareGitCommand("", cmd).Env, "SSH_ASKPASS_REQUIRE=prefer") {
		t.Fatal("lost caller askpass preference")
	}
}

func TestSystemGitSSHUsesRunnerEnvironment(t *testing.T) {
	t.Setenv("GIT_SSH_COMMAND", "host")
	for _, key := range []string{"GIT_SSH_COMMAND", "GIT_SSH", ""} {
		runner := SystemGit{Env: map[string]string{}}
		if key != "" {
			runner.Env[key] = "target"
		}
		cmd := &GitCommand{}
		err := honorSSHCommand(runner, "", cmd, func(GitCommandRunner, string, [][2]string) (*string, error) { return nil, nil })
		if err != nil {
			t.Fatal(err)
		}
		if key == "" {
			if !slices.Contains(cmd.Env, [2]string{"GIT_SSH_COMMAND", core.NonInteractiveGitSSHCommand}) {
				t.Fatalf("inherited host override: %v", cmd.Env)
			}
		} else if len(cmd.Env) != 0 {
			t.Fatalf("overrode target %s: %v", key, cmd.Env)
		}
	}
}
