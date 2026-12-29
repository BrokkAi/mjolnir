// Port of the tests in mj-core/src/targets/storage.rs.

package core

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/l10n"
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
		`write D:\staging: There is not enough space on the disk.`,
		`write C:\worker: The disk is full.`,
		`error: "The disk is full."`,
		`write failed (There is not enough space on the disk.)`,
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
		`open C:\enospc\log: Access is denied.`,
		`open C:\the disk is full.txt: Access is denied.`,
		"The disk is fully encrypted.",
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

// A refusal names no amount to free: the check is an estimate, and an amount
// computed from it can be too small (a write of unknown size counts as none).
// It says why: the free space is not enough for this write and the reserve.
func TestAStorageRefusalSaysWhyWithoutAnAmountToFree(t *testing.T) {
	sampled := uint64(1)
	for _, c := range []struct {
		name  string
		space FilesystemSpace
		bytes uint64
		want  string
	}{
		{"unknown size into the reserve", FilesystemSpace{Mount: "/", AvailableBytes: WriteReserveBytes - 100_000_000, Paths: []string{"/tmp"}}, 0,
			"A disk on box has 973.7 MB free, which is not enough for this write and the 1.07 GB Mjolnir keeps free for running sessions. Free space there to continue."},
		{"write larger than the free space", FilesystemSpace{Mount: "/", AvailableBytes: 20_000_000_000, Paths: []string{"/tmp"}}, 30_000_000_000,
			"A disk on box has 20.00 GB free, which is not enough for this write and the 1.07 GB Mjolnir keeps free for running sessions. Free space there to continue."},
		{"quota", FilesystemSpace{Mount: "/", AvailableBytes: 20_000_000_000, Paths: []string{"/tmp"}, QuotaLimited: true}, 30_000_000_000,
			"The disk quota on box has 20.00 GB left, which is not enough for this write and the 1.07 GB Mjolnir keeps free for running sessions. Free space within the quota, or raise it, to continue."},
	} {
		view := TargetStorageViewEvaluate("box", nil, []FilesystemSpace{c.space}, &sampled,
			func(*FilesystemSpace) *string { return nil }, nil)
		refusal, refused := view.RefuseWrite("/tmp/archive", c.bytes, "restore")
		if !refused {
			t.Fatalf("%s: the write was allowed", c.name)
		}
		if words := refusal.Sentence().English(); words != c.want {
			t.Errorf("%s:\ngot  %s\nwant %s", c.name, words, c.want)
		}
	}
}

// The machine the board calls local is the daemon's, which a client over SSH
// does not sit at, so a refusal never calls it "this computer". It is only the
// view of (local, ""): an SSH host named `local` is another machine, named as
// it is.
func TestALocalStorageRefusalNamesTheComputerThatRunsMjolnir(t *testing.T) {
	sampled := uint64(1)
	failed := `scp: write remote "/home/alice/Projects/app/.mj/clones/abc/x": No space left on device`
	for _, c := range []struct {
		name         string
		space        FilesystemSpace
		noSpace      *string
		unattributed *string
	}{
		{"disk", FilesystemSpace{Mount: "/", AvailableBytes: 0, Paths: []string{"/tmp"}}, nil, nil},
		{"quota", FilesystemSpace{Mount: "/", AvailableBytes: 0, Paths: []string{"/tmp"}, QuotaLimited: true}, nil, nil},
		{"full despite room", FilesystemSpace{Mount: "/", AvailableBytes: 40 << 30, Paths: []string{"/tmp"}}, &failed, nil},
		{"unplaced failure", FilesystemSpace{Mount: "/srv", AvailableBytes: 40 << 30, Paths: []string{"/srv"}}, nil, &failed},
	} {
		for _, connection := range []string{"", StorageConnectionOf(&SshTarget{Destination: "build@local"})} {
			view := TargetStorageViewEvaluate(LocalStorageHost, nil, []FilesystemSpace{c.space}, &sampled,
				func(*FilesystemSpace) *string { return c.noSpace }, c.unattributed)
			view.Connection = connection
			refusal, refused := view.RefuseWrite("/tmp/upload", 0, "upload")
			if !refused {
				t.Fatalf("%s through %q: the write was allowed", c.name, connection)
			}
			if c.noSpace != nil || c.unattributed != nil {
				paths := SessionStoragePaths{Host: view.Host, Connection: connection, WorkerRoot: "/tmp/upload"}
				problem, _ := paths.ProblemIn([]TargetStorageView{view})
				for _, text := range []string{view.Explanation(&view.Filesystems[0]), problem} {
					if !strings.Contains(text, "failed for lack of space") || strings.Contains(text, "/home/alice") || strings.Contains(text, "scp:") {
						t.Errorf("%s: unsafe or missing write explanation %q", c.name, text)
					}
				}
				// Only a failure placed on the filesystem is said to be there.
				explanation := view.Explanation(&view.Filesystems[0])
				there, onHost := strings.Contains(explanation, "; a write there failed for lack of space"),
					strings.Contains(explanation, "; a write on local failed for lack of space")
				if there != (c.noSpace != nil) || onHost != (c.noSpace == nil) {
					t.Errorf("%s: explanation %q places the failed write wrongly", c.name, explanation)
				}
				if cause := refusal.Unwrap(); cause == nil || !strings.Contains(cause.Error(), failed) {
					t.Errorf("%s: missing failed write in cause %v", c.name, cause)
				}
			}
			words := strings.ToLower(refusal.Sentence().English())
			daemon := strings.Contains(words, "the computer that runs mjolnir")
			if strings.Contains(words, "this computer") || daemon != (connection == "") ||
				(connection != "" && !strings.Contains(words, "local")) {
				t.Errorf("%s through %q: %s", c.name, connection, words)
			}
		}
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

// The connection identity crosses the wire in the board's views, so it is the
// opaque hash of the connection key: every difference in the destination or
// the `ssh` arguments (an `-o HostName` that reroutes a destination, a port, a
// configuration file) is a different connection, the same target is always the
// same one, and none of the arguments' text is in it.
func TestStorageConnectionIsTheOpaqueHashOfTheConnectionKey(t *testing.T) {
	if got := StorageConnectionOf(nil); got != "" {
		t.Errorf("this machine's connection is %q, want none", got)
	}
	targets := []*SshTarget{
		{Destination: "build"},
		{Destination: "bob@build"},
		{Destination: "build", SSHArgs: []string{"-l", "bob"}},
		{Destination: "build", SSHArgs: []string{"-p", "2222"}},
		{Destination: "build", SSHArgs: []string{"-F", "/etc/secret-a.conf"}},
		{Destination: "build", SSHArgs: []string{"-F", "/etc/secret-b.conf"}},
		{Destination: "bob@build", SSHArgs: []string{"-o", "HostName=10.0.0.1"}},
		{Destination: "bob@build", SSHArgs: []string{"-o", "HostName=10.0.0.2"}},
	}
	seen := map[string]int{}
	for index, ssh := range targets {
		id := StorageConnectionOf(ssh)
		if other, ok := seen[id]; ok {
			t.Errorf("targets %d and %d share the connection %q", other, index, id)
		}
		seen[id] = index
		if again := StorageConnectionOf(&SshTarget{Destination: ssh.Destination, SSHArgs: slices.Clone(ssh.SSHArgs)}); again != id {
			t.Errorf("target %d is %q, then %q", index, id, again)
		}
		sum := sha256.Sum256([]byte(connectionKey(ssh, SshTrafficClassControl)))
		if id != hex.EncodeToString(sum[:]) {
			t.Errorf("target %d is %q, want the SHA-256 of its connection key", index, id)
		}
		for _, text := range append([]string{ssh.Destination}, ssh.SSHArgs...) {
			if len(text) > 3 && strings.Contains(id, text) {
				t.Errorf("target %d: connection %q holds %q", index, id, text)
			}
		}
	}
}

// A host's connections show as one disk: per mount the worst reading, then the one
// with less room, and a connection's unattributed hold stays the host's, never
// said to be on the mount.
func TestAHostsConnectionViewsMergeForDisplayWithTheWorstReadingPerMount(t *testing.T) {
	space := func(free uint64, quota bool, paths ...string) []FilesystemSpace {
		return []FilesystemSpace{{Mount: "/", AvailableBytes: free, TotalBytes: 100 << 30, Paths: paths, QuotaLimited: quota}}
	}
	evaluate := func(connection string, filesystems []FilesystemSpace, held *string) TargetStorageView {
		view := TargetStorageViewEvaluate("box", nil, filesystems, nil, func(*FilesystemSpace) *string { return nil }, held)
		view.Connection = connection
		return view
	}
	hold := "write error"
	views := []TargetStorageView{
		evaluate("alice@box", space(40<<30, false, "/home/alice"), nil),
		evaluate("bob@box", space(40<<30, false, "/home/bob"), &hold),
		evaluate("carol@box", space(2<<30, true, "/home/carol"), nil),
	}
	merged := HostStorageViews(views, []string{"box"})
	if len(merged) != 1 || len(merged[0].Filesystems) != 1 {
		t.Fatalf("merged views = %+v", merged)
	}
	filesystem := &merged[0].Filesystems[0]
	if filesystem.Condition != StorageConditionFull || merged[0].UnattributedNoSpace == nil || *merged[0].UnattributedNoSpace != hold {
		t.Errorf("the merged view is %+v, want its filesystem full with bob's hold kept", merged[0])
	}
	if explanation := merged[0].Explanation(filesystem); !strings.Contains(explanation, "; a write on box failed for lack of space") {
		t.Errorf("merged explanation %q, want the failed write on the host", explanation)
	}
	if got, want := strings.Join(filesystem.Paths, ","), "/home/alice,/home/bob,/home/carol"; got != want {
		t.Errorf("merged paths %s, want %s", got, want)
	}
	if view := StorageViewFor(views, "box", "dave@box"); view != nil {
		t.Errorf("a connection the host was not measured as reads %+v, want none", view)
	}
}

// This machine's view is (local, ""). An SSH host named `local` shares its
// host name, and a session there whose connection has no reading yet is not
// measured: it never reads this machine's disk or its full-disk state.
func TestASessionOnAnSSHHostNamedLocalDoesNotReadThisMachinesDisk(t *testing.T) {
	held := "No space left on device"
	full := []FilesystemSpace{{Mount: "/", AvailableBytes: 0, TotalBytes: 100 << 30, Paths: []string{"/srv/mj"}}}
	views := []TargetStorageView{TargetStorageViewEvaluate(LocalStorageHost, nil, full, nil, func(*FilesystemSpace) *string { return nil }, &held)}
	connection := StorageConnectionOf(&SshTarget{Destination: "user@local"})
	if view := StorageViewFor(views, LocalStorageHost, connection); view != nil {
		t.Fatalf("user@local with no reading reads %+v, want none", view)
	}
	paths := SessionStoragePaths{Host: LocalStorageHost, Connection: connection, WorkerRoot: "/srv/mj/worker"}
	if problem, full := paths.ProblemIn(views); full {
		t.Errorf("a session on user@local is disk-full from this machine's reading: %s", problem)
	}
}

// A sub-agent borrows its owner's container and writes to the directories the
// owner's container attaches now: not to the ones its own record copied when
// it was registered, nor to the ones the owner saved for its next container
// (#3210).
func TestABorrowedSessionWritesToItsOwnersAttachedDirectories(t *testing.T) {
	locator := TargetLocatorLocalPodman{ContainerID: "shared"}
	rw := func(source string) []AdditionalMount {
		return []AdditionalMount{{Source: source, Destination: "/data", Access: MountAccessRw}}
	}
	owner := SessionRecord{ID: "owner", State: SessionStateRunning, Target: locator,
		AdditionalMounts: rw("/srv/attached/saved"),
		TargetRuntime:    &TargetRuntimeSettings{ContainerSettings: &ContainerSettings{AdditionalMounts: rw("/srv/attached/applied")}}}
	child := SessionRecord{ID: "child", State: SessionStateRunning, Target: locator, AdditionalMounts: rw("/srv/attached/stale")}
	state := NewStateState()
	state.Sessions.Insert(owner.ID, owner)
	state.Sessions.Insert(child.ID, child)
	state.EnvironmentOwners.Insert(owner.ID, owner.ID)
	state.EnvironmentOwners.Insert(child.ID, owner.ID)
	config := DefaultConfig()

	paths, err := state.SessionStorage(&child, &config)
	if err != nil {
		t.Fatal(err)
	}
	attached := slices.DeleteFunc(paths.All(), func(path string) bool { return !strings.HasPrefix(path, "/srv/attached/") })
	if !slices.Equal(attached, []string{"/srv/attached/applied"}) {
		t.Errorf("the borrowed session writes to attached directories %v, want only its owner's applied /srv/attached/applied", attached)
	}
}

// A Windows SSH worker opens relative paths below its login, and can write
// a different drive or mounted directory through an absolute path.
func TestWindowsSSHStorageMatchesTheLongestTargetPath(t *testing.T) {
	home := `C:\Users\Zoë`
	view := TargetStorageViewEvaluate("build", &home, []FilesystemSpace{
		{Mount: `C:\`, Paths: []string{home}, AvailableBytes: 20 << 30},
		{Mount: `C:\Users\Zoë\Work\`, Paths: []string{home + `\Work`}},
		{Mount: `D:\`, Paths: []string{`D:\Local Data`}},
	}, nil, func(*FilesystemSpace) *string { return nil }, nil)
	for path, want := range map[string]string{
		`.local/share/hel/workers/1`: `C:\`,
		`~\Work\project`:             `C:\Users\Zoë\Work\`,
		`c:/Users/zoë/workbench`:     `C:\`,
		`d:/local data/mjolnir/node`: `D:\`,
		`D:\Local Database`:          "",
	} {
		var got string
		if fs := view.FilesystemFor(path); fs != nil {
			got = fs.Mount
		}
		if got != want {
			t.Errorf("%q landed on %q, want %q", path, got, want)
		}
	}
}

func TestWindowsSSHStorageHeldPathsUseTheSameLongestMatch(t *testing.T) {
	home := `C:\user`
	view := TargetStorageViewEvaluate("build", &home, []FilesystemSpace{
		{Mount: "one", Paths: []string{home}, AvailableBytes: 20 << 30},
		{Mount: "two", Paths: []string{`C:\user\work\online`}, AvailableBytes: 20 << 30},
	}, nil, func(*FilesystemSpace) *string { return nil }, nil)
	view.HeldPaths = []string{"c:/user/work", "c:/user/work/online"}
	for path, held := range map[string]bool{
		`~\Work\project`:              true,
		`c:/user/workbench`:           false,
		`C:\USER\WORK\ONLINE\project`: false,
	} {
		_, problem := view.ProblemFor([]string{path})
		_, refused := view.RefuseWrite(path, 0, "upload")
		if problem != held || refused != held {
			t.Errorf("%q: problem = %v, refusal = %v, want both %v", path, problem, refused, held)
		}
	}
}

func TestWindowsSSHStorageOnlyHostReadingAges(t *testing.T) {
	target := DeploymentCapacityTarget{
		Kind:           DeploymentCapacityKindHost,
		Host:           "win",
		StableIdentity: &HostCapacityIdentity{StorageConnections: []string{"alice", "bob"}},
		StorageProbes:  []CommandSpec{{}, {}},
	}
	const oldest uint64 = 100
	views := []TargetStorageView{
		{Host: "win", Connection: "alice", SampledAtEpochSeconds: new(oldest + 60), Filesystems: []FilesystemView{{FilesystemSpace: FilesystemSpace{Mount: "C:"}}}},
		{Host: "win", Connection: "bob", SampledAtEpochSeconds: new(oldest), Filesystems: []FilesystemView{{FilesystemSpace: FilesystemSpace{Mount: "D:"}}}},
	}
	row := NewHostCapacityRow(&target, &TargetCapacityState{}, views)
	if row.HasReading || len(row.Filesystems) != 2 || row.SampledAtEpochSeconds == nil || *row.SampledAtEpochSeconds != oldest {
		t.Fatalf("expected storage only, dated by the oldest reading: %+v", row)
	}
	empty := HostCapacityRow{Kind: DeploymentCapacityKindHost}
	unavailable, _ := empty.CPUAndMemory()
	if cpu, memory := row.CPUAndMemory(); cpu != unavailable || memory != "" {
		t.Fatalf("storage supplied CPU %q or memory %q", cpu, memory)
	}
	expiry := oldest + CapacitySampleStaleAfterSeconds
	if reason, stale := row.Staleness(expiry); stale {
		t.Fatalf("recent sample marked stale: %s", reason)
	}
	if _, stale := row.Staleness(expiry + 1); !stale {
		t.Fatal("an old retained reading still appears current")
	}
	var state TargetCapacityState
	state.Apply(nil, nil, expiry+1, 1)
	retained := NewHostCapacityRow(&target, &state, views)
	if _, stale := retained.Staleness(expiry + 1); !stale {
		t.Fatal("an empty poll refreshed a retained storage reading")
	}
	views[1].SampledAtEpochSeconds = new(expiry + 1)
	refreshed := NewHostCapacityRow(&target, &state, views)
	if reason, stale := refreshed.Staleness(expiry + 1); stale {
		t.Fatalf("refreshed storage still stale: %s", reason)
	}
	row.ProbeError = new("probe failed")
	client := row
	client.StorageViews = nil // Omitted from the client response.
	for _, reading := range []HostCapacityRow{row, client} {
		if reason, stale := reading.Staleness(expiry); stale {
			t.Fatalf("CPU probe failure marked recent storage stale: %s", reason)
		}
		if reason, stale := reading.Staleness(expiry + 1); !stale || strings.Contains(reason, *row.ProbeError) {
			t.Fatalf("expected storage to age independently, got %q", reason)
		}
	}
	row.HasReading = true
	if reason, stale := row.Staleness(oldest); !stale || !strings.Contains(reason, *row.ProbeError) {
		t.Fatalf("expected retained capacity to be stale on probe failure, got %q", reason)
	}
}

func TestSessionStorageProblemWords(t *testing.T) {
	failed := "scp: /private/file: No space left on device"
	paths := SessionStoragePaths{Host: "box", WorkerRoot: "/work/session"}
	room := FilesystemSpace{Mount: "/work", AvailableBytes: 2_000_000_000, Paths: []string{"/work"}}
	for _, c := range []struct {
		space       FilesystemSpace
		mount, host *string
		want        string
	}{
		{FilesystemSpace{Mount: "/work", Paths: room.Paths, QuotaLimited: true, ReservedBytes: 2_000_000_000}, nil, nil,
			"disk full: box has 0 B free on /work within its disk quota (the filesystem reserves 2.00 GB more for root)"},
		{room, &failed, nil, "disk full: box has 2.00 GB free on /work; a write there failed for lack of space"},
		{room, nil, &failed, "disk full: box has 2.00 GB free on /work; a write on box failed for lack of space"},
		{FilesystemSpace{Mount: "/srv", Paths: []string{"/srv"}}, nil, &failed,
			"disk full: box ran out of disk space: a write failed for lack of space"},
	} {
		view := TargetStorageViewEvaluate(paths.Host, nil, []FilesystemSpace{c.space}, nil,
			func(*FilesystemSpace) *string { return c.mount }, c.host)
		words, ok := paths.ProblemWordsIn([]TargetStorageView{view})
		if !ok || words.English() != c.want {
			t.Errorf("got %q, %v, want %q", words.English(), ok, c.want)
		}
		for _, language := range l10n.Languages() {
			if language == l10n.English {
				continue
			}
			got := words.In(l10n.For(language))
			for _, fragment := range []string{"disk full", " has ", "within its disk quota", "reserves", "failed for lack", "/private/file", "%!"} {
				if strings.Contains(got, fragment) || !strings.Contains(got, paths.Host) {
					t.Errorf("%s: %q", language, got)
					break
				}
			}
		}
	}

	view := TargetStorageView{Host: paths.Host, HeldPaths: []string{"/work"}}
	words, ok := paths.ProblemWordsIn([]TargetStorageView{view})
	if got := words.In(l10n.For("fr")); !ok || got != "disque plein : box n'a plus d'espace disque : une écriture a échoué faute de place" {
		t.Errorf("held path: got %q, %v", got, ok)
	}
}
