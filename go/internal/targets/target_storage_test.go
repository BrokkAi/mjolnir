// Port of the tests in mj-targets/src/target_storage.rs.

package targets

import (
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func storageSshBare(host string) *core.TargetsTargetLocator {
	return &core.TargetsTargetLocator{
		Kind:      core.TargetsTargetLocatorSshBare,
		SSH:       &core.SshTarget{Destination: "jonathan@" + host},
		Workspace: "/home/jonathan/Projects/app/.mj/clones/abc",
	}
}

const (
	storageWorker = ".local/share/hel/workers/abc/hel.prepared-x.next"
	storageClone  = "/home/jonathan/Projects/app/.mj/clones/abc/restore.hel.zip"
)

// storageSample is the reading of the connection storageSshBare(host) writes
// through.
func storageSample(host string, rootFree, projectsFree uint64) []core.HostStorageSample {
	sample := TestStorageSample(host, rootFree, projectsFree)
	sample.Connection = storageConnection(host)
	return []core.HostStorageSample{sample}
}

func storageConnection(host string) string {
	return core.StorageConnectionOf(storageSshBare(host).SSH)
}

func storageMustHaveRoom(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// The board is shared by every test in this process, so each test names
// its own host.
func TestEachWriteIsJudgedByTheFilesystemItLandsOn(t *testing.T) {
	host := "precision-3260"
	target := storageSshBare(host)
	// Not measured yet: unknown is not a reason to refuse.
	storageMustHaveRoom(t, EnsureRoom(target, storageWorker, 100<<20, "stage the worker"))

	// A full ~/Projects refuses a restore into a clone there, but does not
	// block worker staging on a healthy /.
	RecordSamples(storageSample(host, 40<<30, 0), nowEpochSeconds())
	storageMustHaveRoom(t, EnsureRoom(target, storageWorker, 100<<20, "stage the worker"))
	err := EnsureRoom(target, storageClone, 100<<20, "restore the checkpoint")
	if err == nil {
		t.Fatal("a restore into a full filesystem was allowed")
	}
	if !IsStorageFull(err) {
		t.Fatalf("not a storage-full error: %v", err)
	}
	if text := err.Error(); !strings.Contains(text, "precision-3260 has 0 B free") || !strings.Contains(text, "there to continue") {
		t.Fatal(text)
	}
	if cause := strings.Join(core.ErrorChain(err), ": "); !strings.Contains(cause, "precision-3260 has 0 B free on /home/jonathan/Projects") {
		t.Fatal(cause)
	}

	// And the other way round: a full / blocks staging, not the restore.
	RecordSamples(storageSample(host, 0, 40<<30), nowEpochSeconds())
	err = EnsureRoom(target, storageWorker, 100<<20, "stage the worker")
	if err == nil {
		t.Fatal("staging onto a full filesystem was allowed")
	}
	if cause := strings.Join(core.ErrorChain(err), ": "); !strings.Contains(cause, "precision-3260 has 0 B free on / (the filesystem reserves 26.84 GB more for root)") {
		t.Fatal(cause)
	}
	storageMustHaveRoom(t, EnsureRoom(target, storageClone, 100<<20, "restore the checkpoint"))

	// Room for the write, but not for the reserve beside it.
	RecordSamples(storageSample(host, core.WriteReserveBytes+(50<<20), 40<<30), nowEpochSeconds())
	if EnsureRoom(target, storageWorker, 100<<20, "stage the worker") == nil {
		t.Fatal("a write into the reserve was allowed")
	}
	storageMustHaveRoom(t, EnsureRoom(target, storageWorker, 10<<20, "write a config"))
}

func TestAFailedWriteMarksTheFilesystemItNamesUntilALaterMeasurement(t *testing.T) {
	host := "observed-3260"
	target := storageSshBare(host)
	now := nowEpochSeconds()
	RecordSamples(storageSample(host, 20<<30, 20<<30), now)
	changes := Subscribe().Changed()

	ObserveNoSpace(host, storageConnection(host), `scp: write remote "/home/jonathan/Projects/app/.mj/clones/abc/x": No space left on device`)
	select {
	case <-changes:
	default:
		t.Fatal("the failure did not change the board")
	}
	if EnsureRoom(target, storageClone, 0, "restore") == nil {
		t.Fatal("a restore onto the failed filesystem was allowed")
	}
	storageMustHaveRoom(t, EnsureRoom(target, storageWorker, 0, "stage the worker"))

	// A probe that may have started before the failure does not clear it.
	RecordSamples(storageSample(host, 20<<30, 20<<30), nowEpochSeconds())
	if EnsureRoom(target, storageClone, 0, "restore") == nil {
		t.Fatal("an early probe cleared the failure")
	}
	RecordSamples(storageSample(host, 20<<30, 20<<30), nowEpochSeconds()+noSpaceHoldSeconds)
	storageMustHaveRoom(t, EnsureRoom(target, storageClone, 0, "restore"))
}

// A storage-full refusal ends a wake, a Move or a staging step, and the
// lifecycle failure notice publishes its words to every reader. The failed
// write's error and the mount are host paths, so only the wrapped cause, which
// the daemon log and `mj trace` read, carries them.
func TestAStorageFullRefusalNamesNoPathAndKeepsTheFailedWriteInItsCause(t *testing.T) {
	host := "leaky-3260"
	target := storageSshBare(host)
	RecordSamples(storageSample(host, 20<<30, 20<<30), nowEpochSeconds())
	failed := `scp: write remote "/home/jonathan/Projects/app/.mj/clones/abc/x": No space left on device`
	ObserveNoSpace(host, storageConnection(host), failed)

	err := EnsureRoom(target, storageClone, 0, "restore the checkpoint")
	refusal, ok := core.RefusalOf(err)
	if !ok {
		t.Fatalf("not a refusal: %v", err)
	}
	if code, _ := refusal.Code(); code != StorageFullCode {
		t.Errorf("code %q, want %q", code, StorageFullCode)
	}
	if refusal.Words().IsZero() {
		t.Errorf("the refusal is English only: %q", refusal.Message())
	}
	public := refusal.Sentence().English()
	for _, leak := range []string{"/home/jonathan", "scp:", "No space left on device"} {
		if strings.Contains(public, leak) {
			t.Errorf("the public words name %q: %s", leak, public)
		}
	}
	if !strings.Contains(public, host) {
		t.Errorf("the public words do not name the host: %s", public)
	}
	if chain := strings.Join(core.ErrorChain(err), "\n"); !strings.Contains(chain, failed) {
		t.Errorf("the cause lost the failed write:\n%s", chain)
	}
}

// The path a command declares is exact. The one in its error can be missing, or
// cut short at a space, so it is read only when the command declared none.
func TestAFailedWriteIsPlacedByItsCommandAndThenByItsError(t *testing.T) {
	InstallNoSpaceObserver()
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	const mount = "/mnt/Build Data"
	for _, c := range []struct{ host, declared, detail, full string }{
		{"error-names-no-path", mount + "/x", "cat: write error: No space left on device", mount},
		{"error-path-has-a-space", mount + "/x", "sh: 1: cannot create " + mount + "/x: No space left on device", mount},
		{"nothing-declared", "", "sh: 1: cannot create /tmp/x: No space left on device", "/"},
	} {
		t.Run(c.host, func(t *testing.T) {
			sample := TestStorageSample(c.host, 20<<30, 20<<30)
			sample.Filesystems[1].Mount = mount
			sample.Filesystems[1].Paths = []string{mount}
			RecordSamples([]core.HostStorageSample{sample}, nowEpochSeconds())
			if !core.ReportIfNoSpace(c.host, "", c.declared, c.detail, false) {
				t.Fatalf("%q is not a full disk", c.detail)
			}
			view, _ := View(c.host, "")
			if view.UnattributedNoSpace != nil {
				t.Fatal("the whole host is held")
			}
			for _, filesystem := range view.Filesystems {
				if full := filesystem.Condition == core.StorageConditionFull; full != (filesystem.Mount == c.full) {
					t.Errorf("%s is %s, want only %s full", filesystem.Mount, filesystem.Condition, c.full)
				}
			}
		})
	}
}

func TestAFailureNamingNoPathHoldsTheHostUntilMeasured(t *testing.T) {
	host := "unattributed-3260"
	target := storageSshBare(host)
	RecordSamples(storageSample(host, 20<<30, 20<<30), nowEpochSeconds())
	ObserveNoSpace(host, storageConnection(host), "Error response from daemon: ENOSPC: no space left on device")
	if EnsureRoom(target, storageWorker, 0, "stage the worker") == nil {
		t.Fatal("staging was allowed while the host is held")
	}
	if EnsureRoom(target, storageClone, 0, "restore") == nil {
		t.Fatal("a restore was allowed while the host is held")
	}
	// The measurement it asked for decides: here, both have room.
	RecordSamples(storageSample(host, 20<<30, 20<<30), nowEpochSeconds()+noSpaceHoldSeconds)
	storageMustHaveRoom(t, EnsureRoom(target, storageWorker, 0, "stage the worker"))
}

func TestASessionIsDiskFullOnlyWhenOneOfItsOwnFilesystemsIs(t *testing.T) {
	host := "session-3260"
	session := core.TargetLocatorSshBare{Host: host, Workspace: "/home/jonathan/Projects/app/.mj/clones/abc"}
	elsewhere := core.TargetLocatorSshBare{Host: host, Workspace: "/srv/work/abc"}
	RecordSamples(storageSample(host, 40<<30, 0), nowEpochSeconds())
	sessionPaths := core.SessionStoragePathsOf(session, "abc", "", nil)
	sessionPaths.Connection = storageConnection(host)
	_, problem, ok := WorkerRestartProblem(&sessionPaths)
	if !ok {
		t.Fatal("the session's full filesystem was not reported")
	}
	if !strings.HasPrefix(problem, "disk full: session-3260 has 0 B free on /home/jonathan/Projects") {
		t.Fatal(problem)
	}
	elsewherePaths := core.SessionStoragePathsOf(elsewhere, "abc", "", nil)
	elsewherePaths.Connection = storageConnection(host)
	if _, problem, ok := WorkerRestartProblem(&elsewherePaths); ok {
		t.Fatalf("a session elsewhere is reported full: %s", problem)
	}
}

// A bare session's storage paths name the directory its harness keeps its
// staged home in, which TargetProfileHome decides from the harness: a harness
// with an XDG-nested home (Muse, OpenCode) keeps it in the data layout's
// profiles directory, any other in the worker root. So a full filesystem that
// holds only the profiles directory stops a nested harness's session and no
// other.
func TestABareSessionWritesToTheProfileDirectoryItsHarnessUses(t *testing.T) {
	const id = "session-profile"
	host := "profiles-3155"
	dataRoot := "/srv/hel"
	layout := core.DataLayoutAt(dataRoot)
	ssh := &core.SshTarget{Destination: "jonathan@" + host}
	cases := []struct {
		name  string
		state core.TargetLocator
		wire  core.TargetsTargetLocator
	}{
		{"local bare", core.TargetLocatorLocalBare{WorkerRoot: "/srv/workers/" + id},
			core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: "/srv/workers/" + id}},
		{"ssh host bare", core.TargetLocatorSshHostBare{Host: "jonathan@" + host, DataRoot: dataRoot},
			core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshHostBare, SSH: ssh, DataRoot: dataRoot}},
		{"ssh bare", core.TargetLocatorSshBare{Host: "jonathan@" + host, Workspace: "/srv/ws/" + id},
			core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: ssh, Workspace: "/srv/ws/" + id}},
		{"aws ec2", core.TargetLocatorAwsEc2{InstanceID: "i-0123456789abcdef0"},
			core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorAwsEc2, SSH: ssh, Workspace: core.AWSWorkspace(id)}},
	}
	kinds := []core.HarnessKind{core.HarnessKindCodex, core.HarnessKindClaude, core.HarnessKindMuse, core.HarnessKindOpenCode}
	for _, test := range cases {
		for _, kind := range kinds {
			paths := core.SessionStoragePathsOf(test.state, id, kind, nil)
			home := TargetProfileHomeForKind(&test.wire, id, kind)
			// A local path keeps this controller's spelling; a remote host's
			// is POSIX on every controller.
			spelled := func(path string) string { return path }
			if test.name == "local bare" {
				spelled = filepath.ToSlash
			} else {
				for _, path := range append(paths.All(), home) {
					if strings.Contains(path, `\`) {
						t.Errorf("%s, %s: the remote path %s is not POSIX", test.name, kind, path)
					}
				}
			}
			within := func(base string) bool {
				home, base := spelled(home), spelled(base)
				return home == base || strings.HasPrefix(home, strings.TrimRight(base, "/")+"/")
			}
			if !slices.ContainsFunc(paths.All(), within) {
				t.Errorf("%s, %s: the profile home %s lies under none of %v", test.name, kind, home, paths.All())
			}
		}
	}

	// The profiles directory on a full filesystem of its own.
	full := core.HostStorageSample{Host: host, Filesystems: []core.FilesystemSpace{
		{Mount: "/srv/hel/profiles", AvailableBytes: 0, TotalBytes: 10 << 30, Paths: []string{core.Text(layout.ProfilesDir())}},
		{Mount: "/", AvailableBytes: 40 << 30, TotalBytes: 500 << 30, Paths: []string{core.Text(layout.WorkersDir()), "/tmp"}},
	}}
	RecordSamples([]core.HostStorageSample{full}, nowEpochSeconds())
	for _, kind := range kinds {
		paths := core.SessionStoragePathsOf(core.TargetLocatorSshHostBare{Host: "jonathan@" + host, DataRoot: dataRoot}, id, kind, nil)
		_, _, stopped := WorkerRestartProblem(&paths)
		if stopped != kind.NestedHome() {
			t.Errorf("%s: a full profiles filesystem stops the session: %v, want %v", kind, stopped, kind.NestedHome())
		}
	}
}

// A host two connections reach keeps what each measured. A connection that does not
// answer keeps its earlier reading, a failed write on its filesystem holds
// until that connection measures it again, and a connection that leaves the host takes
// its filesystems with it.
func TestEachLoginToAHostKeepsItsOwnReading(t *testing.T) {
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	const host = "two-connections"
	alice, bob := core.StorageConnectionOf(&core.SshTarget{Destination: "alice@" + host}), core.StorageConnectionOf(&core.SshTarget{Destination: "bob@" + host})
	sample := func(connection, home string, filesystems ...core.FilesystemSpace) core.HostStorageSample {
		return core.HostStorageSample{Host: host, Connection: connection, Home: &home, Filesystems: filesystems}
	}
	space := func(mount string, free uint64, paths ...string) core.FilesystemSpace {
		return core.FilesystemSpace{Mount: mount, AvailableBytes: free, TotalBytes: 100 << 30, Paths: paths}
	}
	aliceReading := func(free uint64) core.HostStorageSample {
		return sample(alice, "/home/alice", space("/", free, "/home/alice/.cache/mjolnir", "/tmp"))
	}
	bobReading := func(free uint64) core.HostStorageSample {
		return sample(bob, "/home/bob", space("/", 30<<30, "/tmp"), space("/data", free, "/data/bob"))
	}
	board := func(connection string) string {
		view, ok := View(host, connection)
		if !ok {
			return "not measured"
		}
		lines := []string{"home=" + *view.Home}
		for _, filesystem := range view.Filesystems {
			lines = append(lines, filesystem.Mount+" "+strconv.FormatUint(filesystem.AvailableBytes>>30, 10)+"G "+string(filesystem.Condition)+" "+strings.Join(filesystem.Paths, ","))
		}
		return strings.Join(lines, "\n")
	}
	expect := func(when, connection, want string) {
		t.Helper()
		if got := board(connection); got != want {
			t.Fatalf("%s: the board holds for %s\n%s\nwant\n%s", when, connection, got, want)
		}
	}

	RecordSamples([]core.HostStorageSample{bobReading(20 << 30), aliceReading(40 << 30)}, 100)
	expect("both answered", alice, "home=/home/alice\n/ 40G ok /home/alice/.cache/mjolnir,/tmp")
	expect("both answered", bob, "home=/home/bob\n/ 30G ok /tmp\n/data 20G ok /data/bob")

	// bob stops answering; a write to its filesystem fails, and alice's
	// newer readings do not clear it.
	ObserveNoSpaceAt(host, bob, new("/data/bob/x"), "No space left on device", 110)
	RecordSamples([]core.HostStorageSample{aliceReading(39 << 30)}, 130)
	expect("alice answered alone", alice, "home=/home/alice\n/ 39G ok /home/alice/.cache/mjolnir,/tmp")
	expect("alice answered alone", bob, "home=/home/bob\n/ 30G ok /tmp\n/data 20G full /data/bob")
	// A report of that failure that arrives late is still news to bob's
	// /data, which bob has not measured since, but not to alice, whose
	// newer reading already says what her disk holds.
	ObserveNoSpaceAt(host, bob, new("/data/bob/y"), "No space left on device", 112)
	ObserveNoSpaceAt(host, alice, new("/tmp/z"), "No space left on device", 112)
	expect("late reports", alice, "home=/home/alice\n/ 39G ok /home/alice/.cache/mjolnir,/tmp")
	expect("late reports", bob, "home=/home/bob\n/ 30G ok /tmp\n/data 20G full /data/bob")

	RecordSamples([]core.HostStorageSample{bobReading(20 << 30)}, 150)
	expect("bob answered again", bob, "home=/home/bob\n/ 30G ok /tmp\n/data 20G ok /data/bob")

	RecordSamples([]core.HostStorageSample{aliceReading(38 << 30)}, 180)
	PublishStoragePlan([]StorageKey{{host, alice}})
	expect("bob left the host", alice, "home=/home/alice\n/ 38G ok /home/alice/.cache/mjolnir,/tmp")
	expect("bob left the host", bob, "not measured")
}

// A connection that leaves the host takes its readings with it even when no
// remaining connection answers: its old full disk must not keep refusing writes
// until another connection measures the host.
func TestARemovedLoginsFullDiskLeavesWhenNoOtherLoginAnswers(t *testing.T) {
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	const host = "removed-login"
	home := "/home/alice"
	alice, bob := core.StorageConnectionOf(&core.SshTarget{Destination: "alice@" + host}), core.StorageConnectionOf(&core.SshTarget{Destination: "bob@" + host})
	RecordSamples([]core.HostStorageSample{{
		Host: host, Connection: alice, Home: &home,
		Filesystems: []core.FilesystemSpace{{Mount: "/data", AvailableBytes: 1 << 20, TotalBytes: 100 << 30, Paths: []string{"/data/alice"}}},
	}}, 100)
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "alice@" + host}}
	if EnsureRoom(locator, "/data/alice/x", 0, "write") == nil {
		t.Fatal("a write onto the full filesystem was allowed")
	}
	changes := Subscribe().Changed()

	PublishStoragePlan([]StorageKey{{host, bob}})
	select {
	case <-changes:
	default:
		t.Fatal("dropping the removed connection's reading did not change the board")
	}
	if view, ok := View(host, alice); ok {
		t.Fatalf("the removed connection's filesystems stayed: %+v", view.Filesystems)
	}
	storageMustHaveRoom(t, EnsureRoom(locator, "/data/alice/x", 0, "write"))
}

// sharedHostConnection is one connection to a host that another connection also reaches:
// its locator and the storage connection its probes and commands carry.
type sharedHostConnection struct {
	locator    *core.TargetsTargetLocator
	connection string
}

func newSharedHostConnection(user, host string, extraArgs ...string) sharedHostConnection {
	// As a configured connection resolves, defaults included: a session's
	// recorded connection is the same connection.
	ssh := core.SshTargetFromSshConnection(&core.SshConnection{Host: host, User: &user, ExtraArgs: extraArgs})
	probe := core.NewCommandSpec("ssh", nil).WithSSHSession(&ssh, core.SshTrafficClassControl)
	return sharedHostConnection{
		locator:    &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &ssh, Workspace: "/srv/" + user + "/ws"},
		connection: probe.StorageConnection(),
	}
}

func sharedHostSample(host string, connection sharedHostConnection, home string, filesystems ...core.FilesystemSpace) core.HostStorageSample {
	return core.HostStorageSample{Host: host, Connection: connection.connection, Home: &home, Filesystems: filesystems}
}

// Two connections reach one host with different homes. Each connection's home-relative
// paths are read against its own home, for a write and for a session's disk
// verdict alike.
func TestALoginsRelativePathsAreReadAgainstItsOwnHome(t *testing.T) {
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	const host = "two-homes"
	alice, bob := newSharedHostConnection("alice", host), newSharedHostConnection("bob", host)
	RecordSamples([]core.HostStorageSample{
		sharedHostSample(host, alice, "/home/alice",
			core.FilesystemSpace{Mount: "/", AvailableBytes: 40 << 30, TotalBytes: 100 << 30, Paths: []string{"/home/alice/.local/share/hel/workers/a1", "/tmp"}}),
		sharedHostSample(host, bob, "/srv/bob",
			core.FilesystemSpace{Mount: "/", AvailableBytes: 40 << 30, TotalBytes: 100 << 30, Paths: []string{"/tmp"}},
			core.FilesystemSpace{Mount: "/srv", AvailableBytes: 0, TotalBytes: 100 << 30, Paths: []string{"/srv/bob/.local/share/hel/workers/b1"}}),
	}, nowEpochSeconds())

	if EnsureRoom(bob.locator, ".local/share/hel/workers/b1/journal", 0, "write the journal") == nil {
		t.Error("bob's write under his full home was allowed: his relative path was read against another home")
	}
	storageMustHaveRoom(t, EnsureRoom(alice.locator, ".local/share/hel/workers/a1/journal", 0, "write the journal"))

	user := "bob"
	runtime := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateSshBare{SSH: core.SshConnection{Host: host, User: &user}})
	record := core.SessionRecord{
		ID: "b1", TargetTemplateID: "bob-target", State: core.SessionStateRunning,
		Target:        core.TargetLocatorSshBare{Host: host, Workspace: "/srv/bob/ws"},
		TargetRuntime: &runtime,
	}
	state := core.NewStateState()
	state.Sessions.Insert(record.ID, record)
	state.EnvironmentOwners.Insert(record.ID, record.ID)
	config := core.DefaultConfig()
	paths, err := state.SessionStorage(&record, &config)
	if err != nil {
		t.Fatal(err)
	}
	if _, full := paths.ProblemIn(Views()); !full {
		t.Error("bob's session is not disk full although his worker root's filesystem is")
	}
}

// Two connections share a filesystem, and one of them has used up its disk quota.
// That connection's writes are refused; the other's are not, and the other's later
// readings do not lift the quota.
func TestALoginsDiskQuotaBindsOnlyThatLogin(t *testing.T) {
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	const host = "two-quotas"
	alice, bob := newSharedHostConnection("alice", host), newSharedHostConnection("bob", host)
	aliceSample := sharedHostSample(host, alice, "/home/alice",
		core.FilesystemSpace{Mount: "/", AvailableBytes: 40 << 30, TotalBytes: 100 << 30, Paths: []string{"/home/alice/.cache/mjolnir", "/tmp"}})
	bobSample := sharedHostSample(host, bob, "/home/bob",
		core.FilesystemSpace{Mount: "/", AvailableBytes: 0, TotalBytes: 100 << 30, Paths: []string{"/home/bob/.cache/mjolnir", "/tmp"}, QuotaLimited: true})
	now := nowEpochSeconds()
	RecordSamples([]core.HostStorageSample{aliceSample, bobSample}, now)

	check := func(when string) {
		t.Helper()
		if err := EnsureRoom(alice.locator, "/tmp/upload", 0, "upload"); err != nil {
			t.Errorf("%s: bob's quota refused alice's write: %v", when, err)
		}
		err := EnsureRoom(bob.locator, "/tmp/upload", 0, "upload")
		if err == nil {
			t.Errorf("%s: bob's write was allowed beyond his quota", when)
		} else if !strings.Contains(err.Error(), "The disk quota on two-quotas") {
			t.Errorf("%s: bob's refusal does not name his quota: %v", when, err)
		}
	}
	check("both answered")
	RecordSamples([]core.HostStorageSample{aliceSample}, now+60)
	check("alice answered alone")
}

// A write over one connection fails without naming a path. That connection is held full
// until its own connection measures the host again; another connection is neither
// held nor able to clear the hold.
func TestAnUnplacedFailedWriteHoldsOnlyItsLoginUntilThatLoginIsMeasured(t *testing.T) {
	InstallNoSpaceObserver()
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	const host = "two-holds"
	alice, bob := newSharedHostConnection("alice", host), newSharedHostConnection("bob", host)
	sample := func(connection sharedHostConnection, user string) core.HostStorageSample {
		return sharedHostSample(host, connection, "/home/"+user,
			core.FilesystemSpace{Mount: "/", AvailableBytes: 40 << 30, TotalBytes: 100 << 30, Paths: []string{"/home/" + user, "/tmp"}})
	}
	now := nowEpochSeconds()
	RecordSamples([]core.HostStorageSample{sample(alice, "alice"), sample(bob, "bob")}, now)

	pull := core.NewCommandSpec("ssh", []string{"podman", "pull", "image"}).WithSSHSession(bob.locator.SSH, core.SshTrafficClassControl)
	core.FinishedCommand(&pull, time.Now(), 125, nil, []byte("Error response from daemon: ENOSPC: no space left on device"))
	if EnsureRoom(bob.locator, "/tmp/upload", 0, "upload") == nil {
		t.Fatal("bob's write was allowed after his write failed for lack of space")
	}
	if err := EnsureRoom(alice.locator, "/tmp/upload", 0, "upload"); err != nil {
		t.Errorf("bob's failed write held alice: %v", err)
	}

	later := now + noSpaceHoldSeconds + 5
	RecordSamples([]core.HostStorageSample{sample(alice, "alice")}, later)
	if EnsureRoom(bob.locator, "/tmp/upload", 0, "upload") == nil {
		t.Error("alice's reading cleared bob's hold before bob's connection measured the host")
	}
	RecordSamples([]core.HostStorageSample{sample(bob, "bob")}, later)
	storageMustHaveRoom(t, EnsureRoom(bob.locator, "/tmp/upload", 0, "upload"))
}

// Two targets with one destination and one user that differ only in the
// address `-o HostName` sends them to are two machines, whatever they are
// called: each keeps its own reading, its own disk quota and its own holds.
func TestTargetsThatDifferOnlyInTheirHostNameAreSeparateConnections(t *testing.T) {
	InstallNoSpaceObserver()
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	const host = "same-name"
	first := newSharedHostConnection("alice", host, "-o", "HostName=10.0.0.1")
	second := newSharedHostConnection("alice", host, "-o", "HostName=10.0.0.2")
	if first.connection == second.connection {
		t.Fatalf("two routes to %s share the connection %q", host, first.connection)
	}
	sample := func(connection sharedHostConnection, free uint64, quota bool) core.HostStorageSample {
		return sharedHostSample(host, connection, "/home/alice",
			core.FilesystemSpace{Mount: "/", AvailableBytes: free, TotalBytes: 100 << 30, Paths: []string{"/home/alice", "/tmp"}, QuotaLimited: quota})
	}
	now := nowEpochSeconds()
	RecordSamples([]core.HostStorageSample{sample(first, 40<<30, false), sample(second, 0, true)}, now)
	if err := EnsureRoom(first.locator, "/tmp/upload", 0, "upload"); err != nil {
		t.Errorf("the second route's quota refused a write through the first: %v", err)
	}
	if err := EnsureRoom(second.locator, "/tmp/upload", 0, "upload"); err == nil || !strings.Contains(err.Error(), "The disk quota on") {
		t.Errorf("the second route's quota did not bind it: %v", err)
	}

	// A failure through the first route holds it alone, until it is measured.
	pull := core.NewCommandSpec("ssh", []string{"podman", "pull", "image"}).WithSSHSession(first.locator.SSH, core.SshTrafficClassControl)
	core.FinishedCommand(&pull, time.Now(), 125, nil, []byte("Error response from daemon: ENOSPC: no space left on device"))
	if EnsureRoom(first.locator, "/tmp/upload", 0, "upload") == nil {
		t.Fatal("the first route was not held after its write failed for lack of space")
	}
	later := now + noSpaceHoldSeconds + 5
	RecordSamples([]core.HostStorageSample{sample(second, 0, true)}, later)
	if EnsureRoom(first.locator, "/tmp/upload", 0, "upload") == nil {
		t.Error("the second route's reading cleared the first route's hold")
	}
	RecordSamples([]core.HostStorageSample{sample(first, 40<<30, false), sample(second, 0, true)}, later)
	storageMustHaveRoom(t, EnsureRoom(first.locator, "/tmp/upload", 0, "upload"))
}

// Once there is a plan, the board answers only for the keys its probes
// measure. A key the plan no longer lists (its capacity entry failed to plan,
// or was removed) loses its reading and holds, and a write that fails through
// an unlisted key holds nothing, since no measurement would ever clear it. A
// listed key with no reading yet is held until a measurement after the failure.
func TestTheBoardAnswersOnlyForKeysThePlanMeasures(t *testing.T) {
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	const host = "plan-membership"
	listed, unlisted := StorageKey{host, "c1"}, StorageKey{host, "c2"}
	full := func(connection string) core.HostStorageSample {
		return core.HostStorageSample{Host: host, Connection: connection, Filesystems: []core.FilesystemSpace{{Mount: "/", AvailableBytes: 0, TotalBytes: 100 << 30, Paths: []string{"/tmp"}}}}
	}
	RecordSamples([]core.HostStorageSample{full("c1"), full("c2")}, 100)
	PublishStoragePlan([]StorageKey{listed})
	if _, known := View(host, "c1"); !known {
		t.Fatal("the listed key lost its reading")
	}
	if view, known := View(host, "c2"); known {
		t.Fatalf("the unlisted key kept its full reading: %+v", view)
	}
	RecordSamples([]core.HostStorageSample{full("c2")}, 120)
	ObserveNoSpaceAt(host, "c2", nil, "No space left on device", 130)
	if view, known := View(host, "c2"); known {
		t.Fatalf("a sample or failed write through an unlisted key made an entry: %+v", view)
	}

	PublishStoragePlan(nil)
	if view, known := View(host, "c1"); known {
		t.Fatalf("a plan without the key kept its reading: %+v", view)
	}
	PublishStoragePlan([]StorageKey{unlisted})
	ObserveNoSpaceAt(host, "c2", nil, "No space left on device", 140)
	if view, known := View(host, "c2"); !known || view.UnattributedNoSpace == nil {
		t.Fatalf("a listed key with no reading yet was not held: known=%t %+v", known, view)
	}
	RecordSamples([]core.HostStorageSample{{Host: host, Connection: "c2", Filesystems: []core.FilesystemSpace{{Mount: "/", AvailableBytes: 40 << 30, TotalBytes: 100 << 30, Paths: []string{"/tmp"}}}}}, 140+noSpaceHoldSeconds)
	if view, _ := View(host, "c2"); view.UnattributedNoSpace != nil {
		t.Errorf("a measurement after the failure did not clear the hold: %+v", view)
	}
}

// A Podman session whose workspace storage is a host directory bind-mounts
// that directory at its container workspace, so a write there lands on the
// host directory's filesystem and every other write lands in the engine's
// storage. The board's two owners must agree: the paths the capacity poller
// measures (core.SessionStoragePathsOf) and the place each write is judged
// (EnsureRoomFor), as a checkpoint restore checks its worker root, workspace
// and harness home before it unpacks.
func TestAPodmanHostDirectoryWorkspaceIsJudgedByThatDirectorysFilesystem(t *testing.T) {
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	const sessionID = "podman-3348"
	const hostDirectory = "/srv/mj-workspaces/podman-3348"
	hostPath := core.TargetsPodmanWorkspaceLocator{
		Kind:     core.TargetsPodmanWorkspaceLocatorHostPath,
		Path:     hostDirectory,
		Helper:   []string{"mj-workspace-helper"},
		Resource: sessionID,
	}
	volume := core.TargetsPodmanWorkspaceLocator{Kind: core.TargetsPodmanWorkspaceLocatorVolume, Name: "mj-" + sessionID}
	ssh := core.SshTarget{Destination: "jonathan@podman-host-3348"}
	localHome, ok := core.UserHome()
	if !ok {
		t.Fatal("this machine has no home")
	}
	container, err := core.ResourceName(sessionID)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name    string
		locator func(core.TargetsPodmanWorkspaceLocator) core.TargetsTargetLocator
		session core.TargetLocator
		home    string
	}{
		{
			name: "local",
			locator: func(storage core.TargetsPodmanWorkspaceLocator) core.TargetsTargetLocator {
				return core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalPodman, ContainerID: container, WorkspaceStorage: storage}
			},
			session: core.TargetLocatorLocalPodman{
				ContainerID:      container,
				WorkspaceStorage: core.PodmanWorkspaceLocatorFromTargetsPodmanWorkspaceLocator(hostPath),
			},
			home: localHome,
		},
		{
			name: "ssh",
			locator: func(storage core.TargetsPodmanWorkspaceLocator) core.TargetsTargetLocator {
				return core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshPodman, SSH: &ssh, ContainerID: container, WorkspaceStorage: storage}
			},
			session: core.TargetLocatorSshPodman{
				Host:             "podman-host-3348",
				ContainerID:      container,
				WorkspaceStorage: core.PodmanWorkspaceLocatorFromTargetsPodmanWorkspaceLocator(hostPath),
			},
			home: "/home/jonathan",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			locator := c.locator(hostPath)
			host, connection := StorageHost(&locator), StorageConnection(&locator)
			measured := core.SessionStoragePathsOf(c.session, sessionID, core.HarnessKindClaude, nil)
			if measured.Host != host {
				t.Fatalf("the session is measured on %q but writes to %q", measured.Host, host)
			}
			if !slices.Equal(measured.Others, []string{hostDirectory}) {
				t.Fatalf("the capacity poller measures %q, not the host directory", measured.Others)
			}
			sample := func(engineFree, workspaceFree uint64) []core.HostStorageSample {
				return []core.HostStorageSample{{
					Host:       host,
					Connection: connection,
					Home:       &c.home,
					Filesystems: []core.FilesystemSpace{
						{
							Mount: "/", AvailableBytes: engineFree, TotalBytes: 500 << 30,
							Paths: []string{core.NormalizeTargetPath(measured.WorkerRoot, &c.home), "/tmp"},
						},
						{
							Mount: "/srv", AvailableBytes: workspaceFree, TotalBytes: 500 << 30,
							Paths: []string{hostDirectory},
						},
					},
				}}
			}
			recorded := core.ContainerWorkspace + "/" + sessionID
			workspace := WorkspaceRoot(&locator, &recorded, sessionID)
			workerRoot, err := core.WorkerRoot(&locator, sessionID)
			if err != nil {
				t.Fatal(err)
			}
			restore := []string{workerRoot, workspace, TargetProfileHomeForKind(&locator, sessionID, core.HarnessKindClaude)}
			ensure := func(paths ...string) error {
				return EnsureRoomFor(&locator, paths, func() (uint64, error) { return 100 << 20, nil }, "restore the checkpoint")
			}

			// The engine's filesystem has room; the host directory's is full.
			RecordSamples(sample(40<<30, 0), nowEpochSeconds())
			if ensure(restore...) == nil {
				t.Error("a restore into a full host-directory workspace was allowed")
			}
			for _, path := range []string{workspace, workspace + "/", workspace + "/app/.git/objects/pack", WorkspaceRoot(&locator, nil, sessionID)} {
				if ensure(path) == nil {
					t.Errorf("a write to %s on a full host directory was allowed", path)
				}
			}
			for _, path := range []string{workerRoot, "/workspace2/x", workspace + "/../../var/lib/hel/x", ".cache/mjolnir/harnesses", "/tmp/x"} {
				storageMustHaveRoom(t, ensure(path))
			}
			// A volume holds the workspace in the engine's storage.
			volumeLocator := c.locator(volume)
			storageMustHaveRoom(t, EnsureRoomFor(&volumeLocator, []string{workspace}, func() (uint64, error) { return 100 << 20, nil }, "restore the checkpoint"))

			// The engine's filesystem is full; the host directory's has room.
			RecordSamples(sample(0, 40<<30), nowEpochSeconds())
			storageMustHaveRoom(t, ensure(workspace))
			storageMustHaveRoom(t, ensure(workspace+"/app"))
			if ensure(workerRoot) == nil {
				t.Error("a write to the worker root on the engine's full filesystem was allowed")
			}
			if ensure("/workspace2/x") == nil {
				t.Error("a write beside the workspace, in the engine's full storage, was allowed")
			}
			if ensure(restore...) == nil {
				t.Error("a restore whose worker root is on a full filesystem was allowed")
			}
			if EnsureRoomFor(&volumeLocator, []string{workspace}, func() (uint64, error) { return 100 << 20, nil }, "restore the checkpoint") == nil {
				t.Error("a write to a volume workspace in the engine's full storage was allowed")
			}
		})
	}
}

func TestPartialStorageCoverage(t *testing.T) {
	const host = core.LocalStorageHost
	const c = `C:\worker`
	const d = `D:\projects`
	const alias = `D:\other`
	const shared = `C:\logical`
	home := `C:\user`
	full := core.HostStorageSample{Host: host, Home: &home, Filesystems: []core.FilesystemSpace{
		{Mount: "C:", Paths: []string{c}, AvailableBytes: 40 << 30},
		{Mount: "D:", Paths: []string{d, alias, shared}, AvailableBytes: 40 << 30},
	}}
	partial := full
	partial.Filesystems = slices.Clone(full.Filesystems[:1])
	partial.Filesystems[0].Paths = []string{c, shared}
	partial.UnmeasuredPaths = []string{d, alias}
	record := func(sample core.HostStorageSample, at uint64) { RecordSamples([]core.HostStorageSample{sample}, at) }
	check := func(t *testing.T, cFull, dFull bool) {
		t.Helper()
		view, _ := View(host, "")
		for path, want := range map[string]bool{c: cFull, d: dFull, alias: dFull} {
			if _, got := view.ProblemFor([]string{path}); got != want {
				t.Fatalf("%s full = %v, want %v: %+v", path, got, want, view)
			}
		}
	}
	t.Run("missed mount retains only its own failure", func(t *testing.T) {
		t.Setenv("MJ_DATA_DIR", t.TempDir())
		record(full, 100)
		ObserveNoSpaceOn(host, "", []string{c, d}, "full", 110)
		record(partial, 124)
		check(t, true, true)
		record(partial, 125)
		check(t, false, true)
		view, _ := View(host, "")
		if fs := view.FilesystemFor(shared); fs == nil || fs.Mount != "C:" {
			t.Fatalf("retained D: route shadowed the fresh C: alias: %+v", fs)
		}
		record(full, 124)
		check(t, false, true)
		ObserveNoSpaceAt(host, "", new(d), "again", 130)
		ObserveNoSpaceAt(host, "", new(d), "older", 110)
		record(full, 144)
		check(t, false, true)
		record(full, 145)
		check(t, false, false)
	})
	t.Run("late failure and retired route", func(t *testing.T) {
		t.Setenv("MJ_DATA_DIR", t.TempDir())
		record(full, 100)
		record(partial, 130)
		record(partial, 140)
		view, _ := View(host, "")
		if view.FilesystemFor(d) != nil {
			t.Fatal("stale measurement published")
		}
		ObserveNoSpaceOn(host, "", []string{c, d}, "old", 85)
		check(t, false, false)
		ObserveNoSpaceOn(host, "", []string{c, d}, "late", 110)
		check(t, false, true)
		removed := partial
		removed.UnmeasuredPaths = []string{`E:\missing`}
		record(removed, 150)
		record(partial, 149)
		record(partial, 160)
		check(t, false, false)
	})
	t.Run("cold connection with optional path", func(t *testing.T) {
		t.Setenv("MJ_DATA_DIR", t.TempDir())
		ObserveNoSpaceAt(host, "", nil, "unknown", 100)
		record(partial, 114)
		check(t, true, true)
		record(partial, 115)
		check(t, false, false)
		view, _ := View(host, "")
		if view.FilesystemFor(d) != nil {
			t.Fatal("optional path gained a measurement")
		}
	})
	checkPaths := func(t *testing.T, want bool, paths ...string) {
		t.Helper()
		target := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare}
		session := core.SessionStoragePaths{Host: host, WorkerRoot: paths[0], Others: paths[1:]}
		if _, problem, blocked := WorkerRestartProblem(&session); blocked != want {
			t.Fatalf("restart for %v blocked = %v, want %v: %s", paths, blocked, want, problem)
		}
		err := EnsureRoomFor(target, paths, func() (uint64, error) { return 1, nil }, "stage worker")
		if (err != nil) != want || (err != nil && !IsStorageFull(err)) {
			t.Fatalf("write to %v: %v, want storage refusal = %v", paths, err, want)
		}
	}

	checkWork := func(t *testing.T, held bool) {
		t.Helper()
		checkPaths(t, false, c)
		checkPaths(t, held, d)
		checkPaths(t, held, c, d)
	}
	t.Run("retired alias cannot hold its missed sibling", func(t *testing.T) {
		t.Setenv("MJ_DATA_DIR", t.TempDir())
		record(full, 100)
		retired := partial
		retired.UnmeasuredPaths = []string{d}
		record(retired, 130)
		ObserveNoSpaceAt(host, "", new(alias), "retired", 110)
		checkWork(t, false)
		ObserveNoSpaceAt(host, "", new(d), "missed", 110)
		checkWork(t, true)
		checkPaths(t, false, alias)
	})
	t.Run("only visible retained mounts age the display", func(t *testing.T) {
		t.Setenv("MJ_DATA_DIR", t.TempDir())
		plan := []StorageKey{{Host: host}}
		PublishStoragePlan(plan)
		record(full, 100)
		record(partial, 200)
		view, _ := View(host, "")
		if view.SampledAtEpochSeconds == nil || *view.SampledAtEpochSeconds != 200 || view.FilesystemFor(d) != nil {
			t.Fatalf("hidden mount changed the latest reading: %+v", view)
		}
		ObserveNoSpaceAt(host, "", new(d), "late failure", 110)
		PublishStoragePlan(plan)
		view, _ = View(host, "")
		if view.SampledAtEpochSeconds == nil || *view.SampledAtEpochSeconds != 100 || view.FilesystemFor(d) == nil {
			t.Fatalf("display lost the held mount's reading date: %+v", view)
		}
		checkWork(t, true)
		// Dating the display at 100 must not rewind the last accepted poll.
		record(full, 150)
		checkWork(t, true)
		record(full, 201)
		checkWork(t, false)
	})
	t.Run("late mixed failure holds only the missing path", func(t *testing.T) {
		t.Setenv("MJ_DATA_DIR", t.TempDir())
		plan := []StorageKey{{Host: host}}
		PublishStoragePlan(plan)
		record(partial, 130)
		checkWork(t, false)
		ObserveNoSpaceOn(host, "", []string{c, d}, "raw write failure", 110)
		checkWork(t, true)
		PublishStoragePlan(plan)
		record(partial, 131)
		checkWork(t, true)
		view, _ := View(host, "")
		if len(view.Filesystems) != 1 || view.FilesystemFor(d) != nil || len(view.HeldPaths) != 1 ||
			core.NormalizeTargetPath(view.HeldPaths[0], view.Home) != core.NormalizeTargetPath(d, view.Home) {
			t.Fatalf("expected only a C: reading and the unresolved D: path: %+v", view)
		}
		record(full, 132)
		checkWork(t, false)
	})
	t.Run("named failure before first reading", func(t *testing.T) {
		t.Setenv("MJ_DATA_DIR", t.TempDir())
		ObserveNoSpaceAt(host, "", new(d), "write failed", 110)
		record(partial, 120)
		checkWork(t, true)
		record(full, 124)
		checkWork(t, true)
		record(full, 125)
		checkWork(t, false)
	})
	t.Run("unresolved route retired while another is missing", func(t *testing.T) {
		t.Setenv("MJ_DATA_DIR", t.TempDir())
		record(partial, 130)
		ObserveNoSpaceAt(host, "", new(d), "write failed", 110)
		record(partial, 131)
		checkWork(t, true)
		removed := partial
		removed.UnmeasuredPaths = []string{`E:\missing`}
		record(removed, 132)
		checkWork(t, false)
	})
	const a, b = "/worker", "/projects"
	root := core.FilesystemSpace{Mount: "/", Paths: []string{a}, AvailableBytes: 40 << 30}
	projects := core.FilesystemSpace{Mount: b, Paths: []string{b}, AvailableBytes: 40 << 30}
	linux := core.HostStorageSample{Host: host, Filesystems: []core.FilesystemSpace{root, projects}}
	for _, tc := range []struct {
		name string
		free uint64
	}{
		{"shared mount recovers", 40 << 30},
		{"shared mount remains full", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("MJ_DATA_DIR", t.TempDir())
			mount := root
			mount.Paths = []string{a, b}
			record(core.HostStorageSample{Host: host, Filesystems: []core.FilesystemSpace{mount}}, 100)
			ObserveNoSpaceAt(host, "", new(b), "write failed", 110)
			mount.Paths = []string{a}
			mount.AvailableBytes = tc.free
			one := core.HostStorageSample{Host: host, Filesystems: []core.FilesystemSpace{mount}, UnmeasuredPaths: []string{b}}
			for _, at := range []uint64{124, 125, 126} {
				record(one, at)
				blocked := at < 125 || tc.free == 0
				checkPaths(t, blocked, a)
				checkPaths(t, blocked, b)
				view, _ := View(host, "")
				if fs := view.FilesystemFor(b); fs == nil || fs.Mount != mount.Mount || fs.AvailableBytes != tc.free {
					t.Fatalf("at %d, missing alias did not follow the fresh reading: %+v", at, fs)
				}
			}
			record(core.HostStorageSample{Host: host, Filesystems: []core.FilesystemSpace{mount, projects}}, 127)
			checkPaths(t, tc.free == 0, a)
			checkPaths(t, false, b)
			view, _ := View(host, "")
			if fs := view.FilesystemFor(b); fs == nil || fs.Mount != projects.Mount {
				t.Fatalf("new mount did not take over the alias: %+v", fs)
			}
		})
	}
	t.Run("new missed child has no prior mount", func(t *testing.T) {
		t.Setenv("MJ_DATA_DIR", t.TempDir())
		record(linux, 100)
		child := a + "/cache"
		missing := linux
		missing.UnmeasuredPaths = []string{child}
		record(missing, 130)
		ObserveNoSpaceAt(host, "", new(child), "late failure", 110)
		record(missing, 131)
		checkPaths(t, false, a)
		checkPaths(t, true, child)
		ObserveNoSpaceAt(host, "", new(child), "another failure", 132)
		record(linux, 133)
		checkPaths(t, false, a, child)
	})
	for _, tc := range []struct {
		name  string
		paths []string
	}{
		{"unplaced", []string{"/outside/file"}},
		{"mixed", []string{"/outside/file", b}},
	} {
		for _, order := range []string{"before", "after"} {
			t.Run(tc.name+" "+order+" first reading", func(t *testing.T) {
				t.Setenv("MJ_DATA_DIR", t.TempDir())
				if order == "after" {
					record(linux, 120)
				}
				ObserveNoSpaceOn(host, "", tc.paths, "write failed", 110)
				if order == "before" {
					record(linux, 120)
				}
				checkPaths(t, len(tc.paths) == 1, a)
				checkPaths(t, true, b)
				record(linux, 124)
				checkPaths(t, len(tc.paths) == 1, a)
				checkPaths(t, true, b)
				record(linux, 125)
				checkPaths(t, false, a, b)
			})
		}
	}
	t.Run("plan removal releases unplaced failure", func(t *testing.T) {
		t.Setenv("MJ_DATA_DIR", t.TempDir())
		ObserveNoSpaceAt(host, "", new("/outside/file"), "write failed", 110)
		record(linux, 124)
		checkPaths(t, true, a)
		PublishStoragePlan(nil)
		checkPaths(t, false, a, b)
	})
}
