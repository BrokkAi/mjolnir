package checkpoint

import (
	"bytes"
	"context"
	"errors"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestTrackedEditsApply(t *testing.T) {
	r := newSnapRepo(t)
	src := r.checkout
	write := func(name, value string) { snapMustDo(os.WriteFile(filepath.Join(src, name), []byte(value), 0644)) }
	for _, name := range []string{"both", "cached", "gone", "staged"} {
		write(name, "base")
	}
	snapGit(src, "add", ".")
	snapGit(src, "commit", "-m", "more")
	snapGit(src, "push", "origin", "main")
	dst := filepath.Join(r.temp, "dst")
	// Git for Windows converts line endings by default; compare exact bytes.
	snapGit(r.temp, "clone", "-c", "core.autocrlf=false", r.origin, dst)
	write("staged", "stage")
	write("both", "stage")
	write("new file", "new")
	binary := make([]byte, 100000)
	rng := rand.New(rand.NewPCG(1, 2))
	for i := range binary {
		binary[i] = byte(rng.Uint32())
	}
	write("binary", string(binary))
	snapGit(src, "add", ".")
	write("both", "final")
	write("file", "unstaged")
	snapGit(src, "rm", "--cached", "cached")
	snapMustDo(os.Remove(filepath.Join(src, "gone")))
	write("script", "#!/bin/sh\n")
	snapMustDo(os.Chmod(filepath.Join(src, "script"), 0755))
	snapGit(src, "add", "script")
	// Windows files have no executable bit, so Git's index records it.
	snapGit(src, "update-index", "--chmod=+x", "script")
	snapshot := snapMust(CaptureLiveWorkspaceSnapshot(fileGit{}, src, filepath.Join(r.temp, "live"), nil, nil))
	scratch := t.TempDir()
	for _, key := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(key, scratch)
	}
	checkCleanup := func() {
		if files := snapMust(os.ReadDir(scratch)); len(files) != 0 {
			t.Fatalf("scratch leaked %v", files)
		}
	}
	fetched := snapMust(DeriveTrackedEdits(fileGit{}, snapshot, src, nil, nil))
	checkCleanup()
	snapMustDo(os.Rename(r.origin, r.origin+".offline"))
	if _, err := DeriveTrackedEdits(fileGit{}, snapshot, src, nil, nil); !errors.Is(err, ErrTrackedEditsPrerequisites) {
		t.Fatalf("missing prerequisites: %v", err)
	}
	checkCleanup()
	edits := snapMust(DeriveTrackedEdits(fileGit{}, snapshot, src, []string{filepath.Join(dst, ".git", "objects")}, nil))
	checkCleanup()
	// A caller's fetch runs only for what the alternates lack.
	calls := 0
	noFetch := func(string, []string) error { calls++; return nil }
	snapMust(DeriveTrackedEdits(fileGit{}, snapshot, src, []string{filepath.Join(dst, ".git", "objects")}, noFetch))
	if calls != 0 {
		t.Fatalf("fetch ran %d times with every prerequisite present", calls)
	}
	var missing []string
	boom := errors.New("fetch refused")
	for _, tc := range []struct {
		fetch         func(string, []string) error
		prerequisites bool
		want          error
	}{
		{func(_ string, m []string) error { missing = m; return boom }, true, boom},
		{func(string, []string) error { return nil }, true, nil},
		{func(string, []string) error { return context.Canceled }, false, context.Canceled},
	} {
		_, err := DeriveTrackedEdits(fileGit{}, snapshot, src, nil, tc.fetch)
		if err == nil || errors.Is(err, ErrTrackedEditsPrerequisites) != tc.prerequisites || (tc.want != nil && !errors.Is(err, tc.want)) {
			t.Fatalf("fetch outcome %v: %v", tc.want, err)
		}
		checkCleanup()
	}
	if len(missing) == 0 {
		t.Fatal("fetch was not given the missing prerequisites")
	}
	want := []TrackedEditPath{{Path: "binary", Added: true}, {Path: "both"}, {Path: "file"}, {Path: "gone", Deleted: true}, {Path: "new file", Added: true}, {Path: "script", Added: true}, {Path: "staged"}}
	if !reflect.DeepEqual(edits, fetched) || !edits.StagingDiffers || !reflect.DeepEqual(edits.Paths, want) || !bytes.Contains(edits.Patch, []byte("new file mode 100755")) || len(edits.Patch) <= 65536 {
		t.Fatalf("paths=%+v staging differs=%v patch bytes=%d", edits.Paths, edits.StagingDiffers, len(edits.Patch))
	}
	snapMust(gitBytes(fileGit{}, dst, []string{"apply"}, edits.Patch, "apply tracked edits"))
	added := []string{"add", "-N", "--"}
	for _, path := range edits.Paths {
		if path.Added {
			added = append(added, path.Path)
		}
	}
	snapGit(dst, added...)
	for _, name := range []string{"binary", "both", "cached", "file", "new file", "script", "staged"} {
		if !bytes.Equal(snapMust(os.ReadFile(filepath.Join(src, name))), snapMust(os.ReadFile(filepath.Join(dst, name)))) {
			t.Errorf("%s differs", name)
		}
	}
	if _, err := os.Stat(filepath.Join(dst, "gone")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("deleted file: %v", err)
	}
	if got := snapGit(dst, "diff", "--diff-filter=A", "--name-only"); got != "binary\nnew file\nscript" {
		t.Errorf("intent to add: %q", got)
	}
	if got := snapGit(dst, "diff", "--cached", "--name-only"); got != "" {
		t.Errorf("staged: %q", got)
	}
}

func TestTrackedEditsRefusals(t *testing.T) {
	r := newSnapRepo(t)
	snapGit(r.checkout, "update-index", "--add", "--cacheinfo", "160000,"+snapGit(r.checkout, "rev-parse", "HEAD")+",sub")
	snapMustDo(os.Mkdir(filepath.Join(r.checkout, "sub"), 0755))
	snapMustDo(os.WriteFile(filepath.Join(r.checkout, "file"), []byte("changed"), 0644))
	snapshot := snapMust(CaptureLiveWorkspaceSnapshot(fileGit{}, r.checkout, filepath.Join(r.temp, "live"), nil, nil))
	if _, err := DeriveTrackedEdits(fileGit{}, snapshot, r.checkout, nil, nil); !errors.Is(err, ErrTrackedEditsGitlink) {
		t.Fatalf("gitlink: %v", err)
	}
	// An existing file's mode change is refused; added files keep theirs.
	modeRepo := newSnapRepo(t)
	snapGit(modeRepo.checkout, "update-index", "--chmod=+x", "file")
	snapMustDo(os.Chmod(filepath.Join(modeRepo.checkout, "file"), 0755))
	modeSnapshot := snapMust(CaptureLiveWorkspaceSnapshot(fileGit{}, modeRepo.checkout, filepath.Join(modeRepo.temp, "live"), nil, nil))
	if _, err := DeriveTrackedEdits(fileGit{}, modeSnapshot, modeRepo.checkout, nil, nil); !errors.Is(err, ErrTrackedEditsModeChange) {
		t.Fatalf("mode change: %v", err)
	}
	for _, reason := range []TrackedEditsAbsence{TrackedEditsSkipped, TrackedEditsUnbornHead, TrackedEditsNoneSaved, TrackedEditsHistoryCutoff, TrackedEditsNoOrigin} {
		s := snapshot
		switch reason {
		case TrackedEditsSkipped:
			s.Metadata.WorkingStateSkipped = true
		case TrackedEditsUnbornHead:
			s.Metadata.Head.Commit = ""
		case TrackedEditsNoneSaved:
			s.Metadata.WorkingState = nil
		case TrackedEditsHistoryCutoff:
			s.Metadata.HistoryCutoff = true
			s.Metadata.OriginURL = nil
		case TrackedEditsNoOrigin:
			s.Metadata.OriginURL = nil
		}
		if got, ok := SavedTrackedEdits(&s.Metadata); ok || got != reason {
			t.Errorf("inspection %v: %v %v", reason, got, ok)
		}
		if _, err := DeriveTrackedEdits(fileGit{}, s, r.checkout, nil, nil); !errors.Is(err, reason) {
			t.Errorf("derive %v: %v", reason, err)
		}
	}
}
