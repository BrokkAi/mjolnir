// Port of the tests in mj-core/src/targets/storage.rs.

package core

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// Hard-won: 540c9202: A full target filesystem stopped all workers and recovery repeatedly wrote to the same disk.
// Hard-won: #1620: an errno name inside a path, such as /work/enospc-repro, read as a full disk.
func TestRecognisesAFullDiskInEveryToolSWords(t *testing.T) {
	for _, text := range []string{
		// scp to a full home directory, as on precision-3260.
		"scp: write remote \".local/share/hel/workers/abc/hel.prepared-upgrade-stage-1.next\": No space left on device",
		// A worker's own exit reason.
		"relay coordinator failed: append journal: No space left on device (os error 28)",
		// podman cp and docker cp.
		"Error: copying to container: write /var/lib/hel/workers/x/hel: no space left on device",
		"Error response from daemon: ENOSPC: no space left on device, write",
		"cp: error writing '/home/u/.cache/mjolnir/uploads/x': Disk quota exceeded",
		"write failed (os error 28)",
		"write: EDQUOT",
		// GNU tar 1.35 on a full tmpfs (#2623).
		"tar: ./a dir/we:ird: Wrote only 512 of 10240 bytes\ntar: Exiting with failure status due to previous errors",
		"cannot unpack: /usr/bin/tar: ./-: Wrote only 512 of 10240 bytes",
	} {
		if !ReportsNoSpace(text) {
			t.Fatal(text)
		}
	}
	for _, text := range []string{
		"Permission denied (publickey)",
		"ssh: connect to host precision-3260 port 22: Connection timed out",
		"No such file or directory",
		"error 280 while writing",
		"cat: /work/enospc-repro/log: Permission denied",
		"open /srv/edquot_tests: No such file or directory",
		// GNU tar 1.35 into a pipe whose reader went away (#2623).
		"tar: -: Wrote only 2048 of 10240 bytes\ntar: Child returned status 141",
		"tar: /dev/stdout: Wrote only 2048 of 10240 bytes",
		"tar: /proc/self/fd/1: Wrote only 2048 of 10240 bytes",
		"tar: ./agent.sock: socket ignored tar: -: Wrote only 2048 of 10240 bytes",
		"Wrote only 3 of 10 bytes of the tar: retry",
	} {
		if ReportsNoSpace(text) {
			t.Fatal(text)
		}
	}
}

// Hard-won: 540c9202: A full target filesystem made repeated recovery writes fail without identifying the affected path.
func TestANoSpaceFailureNamesThePathItCouldNotWrite(t *testing.T) {
	cases := []struct {
		text string
		path string
		ok   bool
	}{
		{"scp: write remote \".local/share/hel/workers/abc/hel.prepared-upgrade-stage-1.next\": No space left on device",
			".local/share/hel/workers/abc/hel.prepared-upgrade-stage-1.next", true},
		{"scp: write local \"/home/u/my transfers/a.zip\": No space left on device", "/home/u/my transfers/a.zip", true},
		{"cp: error writing '/home/u/Projects/x/y': No space left on device", "/home/u/Projects/x/y", true},
		{"Error: write /var/lib/hel/workers/x/hel: no space left on device", "/var/lib/hel/workers/x/hel", true},
		{"head: error writing 'standard output': No space left on device", "", false},
		{"head: error writing \"standard output\": No space left on device", "", false},
		{"Error response from daemon: ENOSPC: no space left on device, write", "", false},
		{"tar: /stage/a dir/state.tar.1: Wrote only 6144 of 10240 bytes", "/stage/a dir/state.tar.1", true},
		// Relative to tar's -C directory, not to the home directory.
		{"/usr/bin/tar: ./sub /big.bin: Wrote only 512 of 10240 bytes", "", false},
	}
	for _, c := range cases {
		path, ok := NoSpacePath(c.text)
		if path != c.path || ok != c.ok {
			t.Fatalf("%q: got %q, %v", c.text, path, ok)
		}
	}
}

// precision-3260: `~/Projects` is its own filesystem beside `/`. Paths on
// one filesystem make one record, and a write is judged by the filesystem it
// lands on.
// Hard-won: 540c9202: Root and Projects were separate filesystems, but workers stopped when only one filled.
func TestStorageLinesKeepOneRecordPerFilesystemAndPlaceEachPath(t *testing.T) {
	output := []byte("home=/home/jonathan\n" +
		"storage=0\t491134172\t467026656\t/\t.local/share/hel/workers\n" +
		"storage=0\t491134172\t467026656\t/\t/tmp\n" +
		"storage=41943040\t976762584\t900000000\t/home/jonathan/Projects\t~/Projects\n" +
		"garbage\n")
	home, filesystems := ParseStorageLines(output)
	if home == nil || *home != "/home/jonathan" {
		t.Fatalf("home %v", home)
	}
	if len(filesystems) != 2 || filesystems[0].Mount != "/" {
		t.Fatalf("%+v", filesystems)
	}
	if !slices.Equal(filesystems[0].Paths, []string{"/home/jonathan/.local/share/hel/workers", "/tmp"}) {
		t.Fatalf("%v", filesystems[0].Paths)
	}
	if filesystems[0].ReservedBytes != (491134172-467026656)*1024 {
		t.Fatalf("reserved %d", filesystems[0].ReservedBytes)
	}
	sampled := uint64(1)
	view := TargetStorageViewEvaluate("precision-3260", home, filesystems, &sampled,
		func(*FilesystemSpace) *string { return nil }, nil)
	worker := ".local/share/hel/workers/abc/hel.next"
	clone := "/home/jonathan/Projects/app/.mj/clones/abc"
	if got := view.FilesystemFor(worker); got == nil || got.Mount != "/" {
		t.Fatalf("%+v", got)
	}
	if got := view.FilesystemFor(clone); got == nil || got.Mount != "/home/jonathan/Projects" {
		t.Fatalf("%+v", got)
	}
	if _, refused := view.RefuseWrite(worker, 100<<20, "stage"); !refused {
		t.Fatal("a write to the full filesystem was not refused")
	}
	if _, refused := view.RefuseWrite(clone, 100<<20, "restore"); refused {
		t.Fatal("a write to the healthy filesystem was refused")
	}
	// A path under nothing measured is not judged.
	if view.FilesystemFor("/srv/elsewhere") != nil {
		t.Fatal("an unmeasured path was placed")
	}
	if _, refused := view.RefuseWrite("/srv/elsewhere", 1, "write"); refused {
		t.Fatal("an unmeasured path was refused")
	}
	problem, ok := view.ProblemFor([]string{clone, worker})
	if !ok || !strings.HasPrefix(problem,
		"disk full: precision-3260 has 0 B free on / (the filesystem reserves 24.69 GB more for root)") {
		t.Fatal(problem)
	}
	if got := view.FilesystemLines(); !slices.Equal(got, []string{
		"/: 0 B free, 24.69 GB reserved for root (full)",
		"/home/jonathan/Projects: 42.95 GB free, 35.66 GB reserved for root",
	}) {
		t.Fatalf("%q", got)
	}
}

func TestAnUnattributedFailureCountsEveryFilesystemFullUntilMeasured(t *testing.T) {
	home, filesystems := ParseStorageLines([]byte("home=/h\nstorage=41943040\t99999999\t1\t/\t/tmp\n"))
	sampled := uint64(1)
	failure := "write failed: No space left on device"
	view := TargetStorageViewEvaluate("host", home, filesystems, &sampled,
		func(*FilesystemSpace) *string { return nil }, &failure)
	if _, ok := view.ProblemFor([]string{"/tmp/x"}); !ok {
		t.Fatal("no problem reported")
	}
}

func TestStorageProbeScriptMeasuresMissingPathsAtAnExistingAncestor(t *testing.T) {
	directory := t.TempDir()
	missing := filepath.Join(directory, "not/yet/created")
	// The probe runs on a POSIX target; a POSIX shell here plays it.
	output, err := exec.Command(storageProbeShell(t), "-c", StorageProbeScript, "mj-storage",
		storageShellPath(t, missing), storageShellPath(t, directory)).Output()
	if err != nil {
		t.Fatal(err)
	}
	home, filesystems := ParseStorageLines(output)
	if home == nil {
		t.Fatal("no home")
	}
	if len(filesystems) != 1 {
		t.Fatalf("%q", output)
	}
	if filesystems[0].TotalBytes == 0 || len(filesystems[0].Paths) != 2 {
		t.Fatalf("%+v", filesystems[0])
	}
}

// recordedQuotaOutput is Linux quota-tools 4.11 on a tmpfs mounted with
// `usrquota,grpquota`, for a user over a 2000 KiB soft limit, under a 4000
// KiB hard one.
const recordedQuotaOutput = "Disk quotas for user u1 (uid 1000): \n" +
	"     Filesystem  blocks   quota   limit   grace   files   quota   limit   grace\n" +
	"         MOUNT    3000*   2000    4000 GRACE       2       0       0       0\n" +
	"Disk quotas for group u1 (gid 1000): \n" +
	"     Filesystem  blocks   quota   limit   grace   files   quota   limit   grace\n" +
	"         MOUNT    3000       0       0       0       1       0       0       0\n"

// Hard-won: #1620: `df` cannot see a disk quota, so a worker stopped by one was restarted into it.
func TestStorageProbeScriptMeasuresTheUserSDiskQuota(t *testing.T) {
	directory := t.TempDir()
	tools := filepath.Join(directory, "tools")
	if err := os.Mkdir(tools, 0o755); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(directory, "quota-output")
	// Answers for whichever mount `-f` names, as the real tool does.
	fake := "#!/bin/sh\nfor last; do :; done\nsed \"s|MOUNT|$last|\" '" + output + "'\n"
	if err := os.WriteFile(filepath.Join(tools, "quota"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	probe := func(grace string) FilesystemSpace {
		t.Helper()
		if err := os.WriteFile(output, []byte(strings.ReplaceAll(recordedQuotaOutput, "GRACE", grace)), 0o644); err != nil {
			t.Fatal(err)
		}
		command := exec.Command(storageProbeShell(t), "-c", StorageProbeScript, "mj-storage", storageShellPath(t, directory))
		command.Env = append(os.Environ(), "PATH="+tools+string(os.PathListSeparator)+os.Getenv("PATH"))
		stdout, err := command.Output()
		if err != nil {
			t.Fatalf("%v: %q", err, stdout)
		}
		_, filesystems := ParseStorageLines(stdout)
		if len(filesystems) != 1 {
			t.Fatalf("%q", stdout)
		}
		return filesystems[0]
	}

	// Within the grace period the hard limit leaves 1000 KiB.
	withinGrace := probe("4102444800")
	if !withinGrace.QuotaLimited || withinGrace.AvailableBytes != 1000*1024 {
		t.Fatalf("within grace %+v", withinGrace)
	}

	// Once the grace period has run out the soft limit stops writes.
	expired := probe("1000000000")
	if !expired.QuotaLimited || expired.AvailableBytes != 0 {
		t.Fatalf("expired %+v", expired)
	}
}

// Hard-won: a6ecbe614: without `dirname` on PATH, the probe of a missing path spun forever and outlived its daemon.
func TestStorageProbeScriptEndsWhenTheHostLacksDirname(t *testing.T) {
	directory := t.TempDir()
	shell := ""
	if runtime.GOOS == "windows" {
		// A host without dirname: a shell that keeps the PATH it is given.
		keeping, err := POSIXShellKeepingPATH()
		if err != nil {
			t.Fatal(err)
		}
		shell = keeping
	} else {
		for _, candidate := range []string{"/bin/sh", "/usr/bin/sh"} {
			if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() {
				shell = candidate
				break
			}
		}
	}
	if shell == "" {
		t.Fatal("find a POSIX sh")
	}
	tools := filepath.Join(directory, "tools")
	if err := os.Mkdir(tools, 0o755); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Symlink(shell, filepath.Join(tools, "sh")); err != nil {
			t.Fatal(err)
		}
	}
	child := exec.Command(shell, "-c", StorageProbeScript, "mj-storage", storageShellPath(t, filepath.Join(directory, "not/yet/created")))
	child.Env = []string{"PATH=" + tools}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- child.Wait() }()
	select {
	case <-done: //nolint:errcheck // only that the probe ends matters; without its tools it fails
	case <-time.After(10 * time.Second):
		_ = child.Process.Kill()
		<-done //nolint:errcheck // reaps the probe this killed
		t.Fatal("the storage probe kept walking a path it could not shorten")
	}
}

// storageShellPath is path as the probe's shell spells it.
func storageShellPath(t *testing.T, path string) string {
	t.Helper()
	spelled, err := POSIXShellPath(path)
	if err != nil {
		t.Fatal(err)
	}
	return spelled
}

// storageProbeShell is the POSIX shell that plays the target the storage
// probe runs on.
func storageProbeShell(t *testing.T) string {
	t.Helper()
	shell, err := POSIXShell()
	if err != nil {
		t.Fatal(err)
	}
	return shell
}

// A login that cannot enter the directory holding a mounted workspace
// measures the workspace at an ancestor's filesystem. Merged with the
// login that measured it on its own mount, the workspace belongs to that
// mount, whichever has more room and in whichever order they merge.
func TestAPathMeasuredAtAnAncestorBelongsToItsOwnMountOnceMerged(t *testing.T) {
	const workspace = "/srv/ws/a"
	for _, tc := range []struct {
		name                    string
		workspaceFree, rootFree uint64
	}{
		{"the workspace is full", 0, 400 << 30},
		{"the root is full", 400 << 30, 0},
	} {
		own := []FilesystemSpace{{Mount: "/srv/ws", AvailableBytes: tc.workspaceFree, TotalBytes: 500 << 30, Paths: []string{workspace}}}
		fallback := []FilesystemSpace{
			{Mount: "/", AvailableBytes: tc.rootFree, TotalBytes: 500 << 30, Paths: []string{"/tmp", workspace}},
			// Only the workspace's fallback: it leaves once the workspace does.
			{Mount: "/srv", AvailableBytes: 9 << 30, TotalBytes: 500 << 30, Paths: []string{workspace}},
		}
		for order, samples := range [][][]FilesystemSpace{{own, fallback}, {fallback, own}} {
			merged := MergeFilesystems(samples)
			view := TargetStorageViewEvaluate("box", nil, merged, nil, func(*FilesystemSpace) *string { return nil }, nil)
			if filesystem := view.FilesystemFor(workspace + "/x"); filesystem == nil || filesystem.Mount != "/srv/ws" {
				t.Fatalf("%s, order %d: the workspace lands on %+v in %+v", tc.name, order, filesystem, merged)
			}
			var lines []string
			for _, filesystem := range merged {
				lines = append(lines, filesystem.Mount+" "+strings.Join(filesystem.Paths, ","))
			}
			slices.Sort(lines)
			if got, want := strings.Join(lines, "\n"), "/ /tmp\n/srv/ws "+workspace; got != want {
				t.Fatalf("%s, order %d: merged\n%s\nwant\n%s", tc.name, order, got, want)
			}
		}
	}
}

// A path two logins place on two filesystems neither of which holds the
// other (a symlink each sees differently) belongs to the one with less room,
// so a write is never admitted onto a full one.
func TestAPathOnTwoUnrelatedMountsBelongsToTheFullerOne(t *testing.T) {
	left := []FilesystemSpace{{Mount: "/mnt/a", AvailableBytes: 400 << 30, Paths: []string{"/home/x/ws", "/home/x/a"}}}
	right := []FilesystemSpace{{Mount: "/mnt/b", AvailableBytes: 0, Paths: []string{"/home/x/ws"}}}
	for order, samples := range [][][]FilesystemSpace{{left, right}, {right, left}} {
		merged := MergeFilesystems(samples)
		view := TargetStorageViewEvaluate("box", nil, merged, nil, func(*FilesystemSpace) *string { return nil }, nil)
		if filesystem := view.FilesystemFor("/home/x/ws/f"); filesystem == nil || filesystem.Mount != "/mnt/b" {
			t.Fatalf("order %d: /home/x/ws lands on %+v in %+v", order, filesystem, merged)
		}
		if filesystem := view.FilesystemFor("/home/x/a"); filesystem == nil || filesystem.Mount != "/mnt/a" {
			t.Fatalf("order %d: /home/x/a lands on %+v", order, filesystem)
		}
	}
}
