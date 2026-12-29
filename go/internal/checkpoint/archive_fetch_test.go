// Port of the tests in mj-checkpoint/src/archive/fetch.rs.

package checkpoint

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// fetchTestFile is tempfile::tempfile(): an anonymous file, closed when the
// test ends.
func fetchTestFile(t testing.TB) *os.File {
	t.Helper()
	file, err := os.CreateTemp(t.TempDir(), ".tmp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { file.Close() })
	return file
}

func TestAFetchedPathLandsUnderItsSessionAndCannotLeaveIt(t *testing.T) {
	t.Parallel()
	temp := "/scratch"
	fetched := func(kind FetchedKind, path string) *FetchedPath {
		fetched, err := FetchedPathFromReader(kind, path, bytes.NewReader(nil), fetchTestFile(t))
		if err != nil {
			t.Fatal(err)
		}
		return fetched
	}
	// Rust compares the PathBufs by component, so the result is compared in
	// its /-separated form on every platform.
	location := func(session string, fetched *FetchedPath) string {
		path, err := fetched.LocalPath(temp, session)
		if err != nil {
			t.Fatal(err)
		}
		return filepath.ToSlash(path)
	}
	// Two children's reports share a name; the target path keeps them apart.
	if got := location("d8443f17", fetched(FetchedKindFile, "/workspace/d8443f17/.mj-agents/c1/report.md")); got !=
		"/scratch/mjolnir/d8443f17/workspace/d8443f17/.mj-agents/c1/report.md" {
		t.Fatalf("report lands at %s", got)
	}
	if got := location("d8443f17", fetched(FetchedKindDirectory, "/tmp/rust-veto-cf")); got !=
		"/scratch/mjolnir/d8443f17/tmp/rust-veto-cf.zip" {
		t.Fatalf("directory lands at %s", got)
	}
	// Whatever the target answers, the file stays in the session's directory.
	if got := location("s", fetched(FetchedKindFile, "/a/../../etc/passwd")); got != "/scratch/mjolnir/s/a/etc/passwd" {
		t.Fatalf("traversal lands at %s", got)
	}
	for _, session := range []string{"../s", "a/b", "/s", ".."} {
		if _, err := fetched(FetchedKindFile, "/x").LocalPath(temp, session); err == nil {
			t.Fatalf("%q must not name a directory", session)
		}
	}
}

func fetchRefusal(t testing.TB, fetched *FetchedPath, err error) string {
	t.Helper()
	var refused SessionExportErrorRefused
	if !errors.As(err, &refused) {
		t.Fatalf("expected a refusal, got %v, %v", fetched, err)
	}
	return refused.Error()
}

func openFetchedZip(t testing.TB, fetched *FetchedPath) *zip.Reader {
	t.Helper()
	archive, err := zip.NewReader(fetched.Reader(), int64(fetched.Len()))
	if err != nil {
		t.Fatal(err)
	}
	return archive
}

func readFetchedZipEntry(t testing.TB, archive *zip.Reader, name string) []byte {
	t.Helper()
	for _, file := range archive.File {
		if file.Name == name {
			reader, err := file.Open()
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			contents, err := io.ReadAll(reader)
			if err != nil {
				t.Fatal(err)
			}
			return contents
		}
	}
	t.Fatalf("archive has no entry %s", name)
	return nil
}

func TestAFetchStaysInsideTheSharedRootsAndArchivesLinksWithoutFollowingThem(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("needs Unix symlinks")
	}
	workspace := t.TempDir()
	outside := t.TempDir()
	archiveWriteFile(t, filepath.Join(outside, "secret.txt"), []byte("private\n"))
	evidence := filepath.Join(workspace, "evidence")
	if err := os.MkdirAll(filepath.Join(evidence, "nested", "empty"), 0o777); err != nil {
		t.Fatal(err)
	}
	// More than one pipe buffer, so the archive is not a toy.
	log := make([]byte, 0, 800_000)
	for n := range uint32(200_000) {
		log = binary.LittleEndian.AppendUint32(log, n)
	}
	archiveWriteFile(t, filepath.Join(evidence, "nested", "probe.log"), log)
	archiveWriteFile(t, filepath.Join(evidence, "report.md"), []byte("# Report\n"))
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(evidence, "leak")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(workspace, "escape")); err != nil {
		t.Fatal(err)
	}
	roots := []string{workspace}

	// A link that resolves outside every root is refused, whether it names
	// the file or a directory above it.
	for _, path := range []string{
		filepath.Join(evidence, "leak"),
		filepath.Join(workspace, "escape", "secret.txt"),
		workspace + "/../" + filepath.Base(outside),
	} {
		fetched, err := FetchSessionPath(path, "", roots, nil, FetchMode{}, fetchTestFile(t))
		if reason := fetchRefusal(t, fetched, err); !strings.Contains(reason, "outside the directories a session shares") {
			t.Fatalf("%s: %s", path, reason)
		}
	}

	fetched, err := FetchSessionPath(evidence, "", roots, nil, FetchMode{}, fetchTestFile(t))
	if err != nil {
		t.Fatal(err)
	}
	if fetched.Kind != FetchedKindDirectory {
		t.Fatalf("kind %s", fetched.Kind)
	}
	wire := fetchTestFile(t)
	if _, err := fetched.WriteTo(wire); err != nil {
		t.Fatal(err)
	}
	if _, err := wire.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	decoded, err := FetchedPathReadFrom(wire)
	if err != nil {
		t.Fatal(err)
	}
	if decoded.Kind != fetched.Kind || decoded.Path != fetched.Path {
		t.Fatalf("decoded %s %s, want %s %s", decoded.Kind, decoded.Path, fetched.Kind, fetched.Path)
	}
	archive := openFetchedZip(t, decoded)
	var names []string
	for _, file := range archive.File {
		names = append(names, file.Name)
	}
	slices.Sort(names)
	if want := []string{
		"evidence/",
		"evidence/leak",
		"evidence/nested/",
		"evidence/nested/empty/",
		"evidence/nested/probe.log",
		"evidence/report.md",
	}; !slices.Equal(names, want) {
		t.Fatalf("entries %q", names)
	}
	if content := readFetchedZipEntry(t, archive, "evidence/nested/probe.log"); !bytes.Equal(content, log) {
		t.Fatal("probe.log differs")
	}
	// The link is stored as a link: its entry holds the target's name, never
	// the secret it points at.
	for _, file := range archive.File {
		if file.Name == "evidence/leak" && file.Mode()&fs.ModeSymlink == 0 {
			t.Fatalf("leak is stored as %v", file.Mode())
		}
	}
	if link := readFetchedZipEntry(t, archive, "evidence/leak"); string(link) != filepath.Join(outside, "secret.txt") {
		t.Fatalf("link target %q", link)
	}
}

// Hard-won: #1543: fetch rejected real artifacts and directories at arbitrary size limits.
func TestFetchTransfersFilesAndArchivesBeyondTheFormerSizeLimits(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	directory := filepath.Join(workspace, "probes")
	if err := os.Mkdir(directory, 0o777); err != nil {
		t.Fatal(err)
	}
	noise := archiveXorshiftBytes(0x2545_f491_4f6c_dd1d, 17*1024*1024)
	file := filepath.Join(directory, "noise.bin")
	archiveWriteFile(t, file, noise)
	roots := []string{workspace}
	fetched, err := FetchSessionPath(file, "", roots, nil, FetchMode{}, fetchTestFile(t))
	if err != nil {
		t.Fatal(err)
	}
	restored, err := io.ReadAll(fetched.Reader())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(restored, noise) {
		t.Fatal("fetched file differs")
	}
	// This compresses well but exceeds the former directory input limit.
	zeros, err := os.Create(filepath.Join(directory, "zeros.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if err := zeros.Truncate(129 * 1024 * 1024); err != nil {
		t.Fatal(err)
	}
	zeros.Close()
	fetched, err = FetchSessionPath(directory, "", roots, nil, FetchMode{}, fetchTestFile(t))
	if err != nil {
		t.Fatal(err)
	}
	if fetched.Len() <= 16*1024*1024 {
		t.Fatalf("archive of %d bytes", fetched.Len())
	}
	wire := fetchTestFile(t)
	if _, err := fetched.WriteTo(wire); err != nil {
		t.Fatal(err)
	}
	if _, err := wire.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	truncated, err := os.OpenFile(wire.Name(), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer truncated.Close()
	decoded, err := FetchedPathReadFrom(wire)
	if err != nil {
		t.Fatal(err)
	}
	first, second := decoded.Reader(), decoded.Reader()
	prefix := make([]byte, 128*1024)
	otherPrefix := make([]byte, 128*1024)
	if _, err := io.ReadFull(first, prefix); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(second, otherPrefix); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(prefix, otherPrefix) {
		t.Fatal("readers must not share the spool cursor")
	}
	archive := openFetchedZip(t, decoded)
	if content := readFetchedZipEntry(t, archive, "probes/noise.bin"); !bytes.Equal(content, noise) {
		t.Fatal("archived noise differs")
	}
	for _, entry := range archive.File {
		if entry.Name != "probes/zeros.bin" {
			continue
		}
		reader, err := entry.Open()
		if err != nil {
			t.Fatal(err)
		}
		copied, err := io.Copy(io.Discard, reader)
		reader.Close()
		if err != nil {
			t.Fatal(err)
		}
		if copied != 129*1024*1024 {
			t.Fatalf("zeros.bin has %d bytes", copied)
		}
	}
	info, err := truncated.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if err := truncated.Truncate(info.Size() - 1); err != nil {
		t.Fatal(err)
	}
	_, err = FetchedPathReadFrom(truncated)
	archiveAssertErrorContains(t, err, "incomplete fetch transfer")
}

// replaceWithLinkTo makes path a link to the directory target, as a session
// process can at any time.
func replaceWithLinkTo(t testing.TB, target, path string) {
	t.Helper()
	if err := os.Rename(path, path+".moved"); err != nil {
		t.Fatal(err)
	}
	if err := core.InstallDirectoryLink(target, path); err != nil {
		t.Fatal(err)
	}
}

// Every read of a session's files opens the path that was checked. A link that
// takes the place of part of it in between is not followed.
func TestASessionReadDoesNotFollowALinkPlantedAfterItsPathWasChecked(t *testing.T) {
	core.EnableTestHooks()
	t.Setenv("MJ_CHAOS_ISOLATED", "1")
	fetch := func(t *testing.T, path string, roots []string, mode FetchMode) (string, error) {
		payload := fetchTestFile(t)
		if _, err := FetchSessionPath(path, "", roots, nil, mode, payload); err != nil {
			return "", err
		}
		content, err := os.ReadFile(payload.Name())
		if err != nil {
			t.Fatal(err)
		}
		return string(content), nil
	}
	file := filepath.Join("work", "deep", "file.txt")
	keep := filepath.Join(".mj", "keep", "s1")
	for _, test := range []struct {
		name, replaced string
		read           func(t *testing.T, root string) (string, error)
	}{
		{"file", "work", func(t *testing.T, root string) (string, error) {
			return fetch(t, filepath.Join(root, file), []string{root}, FetchMode{})
		}},
		{"file itself", file, func(t *testing.T, root string) (string, error) {
			return fetch(t, filepath.Join(root, file), []string{root}, FetchMode{})
		}},
		{"zip", "work", func(t *testing.T, root string) (string, error) {
			return fetch(t, filepath.Join(root, "work", "deep"), []string{root}, FetchMode{})
		}},
		{"listing", "work", func(t *testing.T, root string) (string, error) {
			return fetch(t, filepath.Join(root, "work", "deep"), []string{root}, FetchMode{List: true})
		}},
		{"keep listing", keep, func(t *testing.T, root string) (string, error) {
			return fetch(t, filepath.Join(root, keep, "deep"), []string{root}, FetchMode{List: true, Keep: true})
		}},
		{"lines", "work", func(t *testing.T, root string) (string, error) {
			result, err := ReadSessionLines(filepath.Join(root, file), "", []string{root}, nil, nil, nil, 0)
			return result.Content, err
		}},
		{"report", core.ReportRootDir, func(t *testing.T, root string) (string, error) {
			roots := []string{filepath.Join(root, "work"), filepath.Join(root, core.ReportRootDir)}
			result, err := ReadSessionLines(filepath.Join(roots[1], "deep", "file.txt"), "", roots, nil, nil, nil, 0)
			return result.Content, err
		}},
		{"export", "work", func(t *testing.T, root string) (string, error) {
			content, err := ReadSessionFile(root, filepath.ToSlash(file))
			return string(content), err
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			root, outside, hooks := t.TempDir(), t.TempDir(), t.TempDir()
			for _, directory := range []string{filepath.Join(root, "work"), filepath.Join(root, keep), filepath.Join(root, core.ReportRootDir), outside} {
				if err := os.MkdirAll(filepath.Join(directory, "deep"), 0o700); err != nil {
					t.Fatal(err)
				}
				archiveWriteFile(t, filepath.Join(directory, "deep", "file.txt"), []byte("shared\n"))
			}
			archiveWriteFile(t, filepath.Join(outside, "deep", "file.txt"), []byte("private\n"))
			archiveWriteFile(t, filepath.Join(outside, "deep", "private.txt"), nil)
			t.Setenv("MJ_TEST_HOOK", "fetch_path_resolved")
			t.Setenv("MJ_TEST_HOOK_DIR", hooks)
			type answer struct {
				content string
				err     error
			}
			answered := make(chan answer, 1)
			go func() {
				content, err := test.read(t, root)
				answered <- answer{content, err}
			}()
			waitForFetchHook(t, hooks, "fetch_path_resolved")
			replaceWithLinkTo(t, outside, filepath.Join(root, test.replaced))
			archiveWriteFile(t, filepath.Join(hooks, "fetch_path_resolved.continue"), nil)
			if got := <-answered; got.err == nil || !strings.Contains(got.err.Error(), "goes through a symbolic link") {
				t.Fatalf("read %q, %v", got.content, got.err)
			}
		})
	}
}

// A process in the session can replace a report root, or a directory above it in
// the project, before a read. The link is not followed. The names of the other
// shared directories may be links.
func TestASessionReadDoesNotFollowALinkPlantedForAReportRoot(t *testing.T) {
	t.Parallel()
	reports := filepath.FromSlash(core.ProjectReportRootDir)
	for _, test := range []struct {
		name string
		// roots are the workspace and the report root, and temp the temporary
		// directories.
		roots, temp []string
		// link becomes a link to a directory outside.
		link string
		// read is the directory to read from, and content what it holds.
		read, content string
	}{
		{"project reports", []string{"app", "app/" + reports}, nil, "app/" + reports, "app/" + reports, ""},
		{"directory above project reports", []string{"app", "app/" + reports}, nil, "app/.mj", "app/" + reports, ""},
		{"reports in the workspace", []string{".", core.ReportRootDir}, nil, core.ReportRootDir, core.ReportRootDir, ""},
		{"reports beside the only repository", []string{"app", core.ReportRootDir}, nil, core.ReportRootDir, core.ReportRootDir, ""},

		{"nothing linked", []string{"app", "app/" + reports}, []string{"app/tmp"}, "", "app/tmp", "shared"},
		{"project is a link", []string{"app", "app/" + reports}, nil, "app", "app/" + reports, "private"},
		{"project named like a report root is a link", []string{core.ReportRootDir}, nil, core.ReportRootDir, core.ReportRootDir, "private"},
		{"project in a temporary directory is a link", []string{"scratch/app"}, []string{"scratch"}, "scratch/app", "scratch/app", "private"},
		{"temporary directory is a link", []string{"app"}, []string{"scratch"}, "scratch", "scratch", "private"},
		{"temporary directory named like a report root is a link", []string{"app"}, []string{core.ReportRootDir}, core.ReportRootDir, core.ReportRootDir, "private"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			base, outside := t.TempDir(), t.TempDir()
			for _, directory := range slices.Concat([]string{test.read}, test.roots, test.temp) {
				if err := os.MkdirAll(filepath.Join(base, directory), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			archiveWriteFile(t, filepath.Join(base, test.read, "file.txt"), []byte("shared"))
			if test.link != "" {
				// The outside directory holds the same names as the replaced one.
				below, err := filepath.Rel(filepath.FromSlash(test.link), filepath.FromSlash(test.read))
				if err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Join(outside, below), 0o700); err != nil {
					t.Fatal(err)
				}
				archiveWriteFile(t, filepath.Join(outside, below, "file.txt"), []byte("private"))
				replaceWithLinkTo(t, outside, filepath.Join(base, test.link))
			}
			var roots, temp []string
			for _, root := range test.roots {
				roots = append(roots, filepath.Join(base, root))
			}
			for _, directory := range test.temp {
				temp = append(temp, filepath.Join(base, directory))
			}
			directory := filepath.Join(base, test.read)
			result, err := ReadSessionLines(filepath.Join(directory, "file.txt"), "", roots, temp, nil, nil, 0)
			fetched, fetchErr := FetchSessionPath(directory, "", roots, temp, FetchMode{List: true}, fetchTestFile(t))
			if test.content == "" {
				for _, err := range []error{err, fetchErr} {
					var refused SessionExportErrorRefused
					if !errors.As(err, &refused) || !strings.Contains(refused.Error(), "outside the directories a session shares") {
						t.Errorf("read %q, listed %+v: %v", result.Content, fetched, err)
					}
				}
				return
			}
			if err != nil || fetchErr != nil || result.Content != test.content {
				t.Errorf("read %q, want %q: %v, %v", result.Content, test.content, err, fetchErr)
			}
		})
	}
}

// Archiving a directory takes as long as its content does. A link that takes
// an entry's place meanwhile is archived as a link or not at all.
func TestAZipDoesNotFollowALinkPlantedWhileItIsWritten(t *testing.T) {
	t.Parallel()
	root, outside := t.TempDir(), t.TempDir()
	archiveWriteFile(t, filepath.Join(outside, "file.txt"), []byte("private\n"))
	if err := os.Mkdir(filepath.Join(root, "b"), 0o700); err != nil {
		t.Fatal(err)
	}
	archiveWriteFile(t, filepath.Join(root, "b", "file.txt"), []byte("shared\n"))
	// More than a pipe holds, so the archive waits in this file.
	archiveWriteFile(t, filepath.Join(root, "a.bin"), archiveXorshiftBytes(0x2545_f491_4f6c_dd1d, 1024*1024))
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	fetched := make(chan error, 1)
	go func() {
		result, err := FetchSessionPath(root, "", []string{root}, nil, FetchMode{}, writer)
		if err == nil {
			err = result.Close()
		}
		fetched <- err
	}()
	archived := make([]byte, 1)
	if _, err := io.ReadFull(reader, archived); err != nil {
		t.Fatal(err)
	}
	replaceWithLinkTo(t, outside, filepath.Join(root, "b"))
	rest, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-fetched; err != nil {
		t.Fatal(err)
	}
	archived = append(archived, rest...)
	archive, err := zip.NewReader(bytes.NewReader(archived), int64(len(archived)))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range archive.File {
		if strings.HasSuffix(entry.Name, "/b/file.txt") {
			t.Fatalf("%s holds %q", entry.Name, readFetchedZipEntry(t, archive, entry.Name))
		}
	}
}

// A session can append to a file between the size check and the copy.
func TestFetchMaxBytes(t *testing.T) {
	const limit = 100_000
	for _, test := range []struct {
		name       string
		size       int
		grow       bool
		wantCopied int64
	}{
		{"oversized", limit + 1, false, 0},
		{"directory", -1, false, 0},
		{"growth", limit, true, limit + 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			path := root
			if test.size >= 0 {
				path = filepath.Join(root, "image")
				archiveWriteFile(t, path, make([]byte, test.size))
			}
			payload := fetchTestFile(t)
			fetch := func() error {
				_, err := FetchSessionPath(path, "requested", []string{root}, nil, FetchMode{MaxBytes: limit}, payload)
				return err
			}
			var err error
			if test.grow {
				core.EnableTestHooks()
				hooks := t.TempDir()
				const hook = "fetch_file_size_checked"
				t.Setenv("MJ_CHAOS_ISOLATED", "1")
				t.Setenv("MJ_TEST_HOOK", hook)
				t.Setenv("MJ_TEST_HOOK_DIR", hooks)
				done := make(chan error, 1)
				go func() { done <- fetch() }()
				waitForFetchHook(t, hooks, hook)
				if err := os.Truncate(path, 2*limit); err != nil {
					t.Fatal(err)
				}
				archiveWriteFile(t, filepath.Join(hooks, hook+".continue"), nil)
				err = <-done
			} else {
				err = fetch()
			}
			var refused SessionExportErrorRefused
			if !errors.As(err, &refused) || !strings.Contains(err.Error(), "requested") {
				t.Fatalf("expected refusal naming requested path, got %v", err)
			}
			info, err := os.Stat(payload.Name())
			if err != nil {
				t.Fatal(err)
			}
			if info.Size() != test.wantCopied {
				t.Fatalf("copied %d bytes, want %d", info.Size(), test.wantCopied)
			}
		})
	}
}

func waitForFetchHook(t *testing.T, hooks, hook string) {
	t.Helper()
	reached := filepath.Join(hooks, hook+".reached")
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(time.Millisecond) {
		if _, err := os.Stat(reached); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the read never reached its hook")
		}
	}
}
