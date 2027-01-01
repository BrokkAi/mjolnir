package controller

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

type cleanupLogBuffer struct {
	mu   sync.Mutex
	text bytes.Buffer
}

func (b *cleanupLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.text.Write(p)
}

func (b *cleanupLogBuffer) count(parts ...string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	count := 0
	for line := range strings.Lines(b.text.String()) {
		if !slices.ContainsFunc(parts, func(part string) bool { return !strings.Contains(line, part) }) {
			count++
		}
	}
	return count
}

func cleanupLogs(t *testing.T) *cleanupLogBuffer {
	t.Helper()
	logs := &cleanupLogBuffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return logs
}

// cleanupHosts is the commands each host was sent. A host answers when up.
type cleanupHosts struct {
	mu       sync.Mutex
	calls    map[string]int
	commands []string
	up       map[string]bool
}

func (h *cleanupHosts) executor() *transportTestExecutor {
	return &transportTestExecutor{run: func(command *core.CommandSpec) (core.CommandOutput, error) {
		h.mu.Lock()
		defer h.mu.Unlock()
		line := strings.Join(command.Args, " ")
		for host, up := range h.up {
			if strings.Contains(line, "u@"+host) {
				h.calls[host]++
				h.commands = append(h.commands, line)
				if up {
					return core.CommandOutput{}, nil
				}
				return core.CommandOutput{}, errors.New("no route to " + host)
			}
		}
		return core.CommandOutput{}, fmt.Errorf("unexpected host: %s", line)
	}}
}

func (h *cleanupHosts) count(host string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.calls[host]
}

// ec2CleanupArgs is how a machine whose own key is an EC2 operation's connects.
func ec2CleanupArgs(operation string, extraArgs ...string) []string {
	key := ec2CleanupKey(operation)
	return core.SSHArgsWithIdentity(extraArgs, &key)
}

// ec2CleanupKey is the key of an EC2 operation, which names its instance.
func ec2CleanupKey(operation string) string {
	return filepath.Join(core.Ec2RecordsDir(), operation, "id_ed25519")
}

func terminateEc2Operation(t *testing.T, operation string) {
	t.Helper()
	requireNoError(t, store.RecordEc2Termination(store.Ec2TerminatedOperationRecord{Operation: operation, InstanceID: "i-" + operation}))
}

func saveGrants(t *testing.T, grants map[string][]string) string {
	t.Helper()
	session := boxSession(t)
	saveSessionGrants(t, session, grants)
	return session.ID
}

func saveSessionGrants(t *testing.T, session core.SessionRecord, grants map[string][]string) {
	t.Helper()
	requireNoError(t, store.SaveSession(&session))
	operation := sampleCurrentOp(core.MovePhaseCompleted)
	operation.Selection.SessionID = session.ID
	operation.QueueAdmissionFinished = true
	for host, sshArgs := range grants {
		operation.GrantedKeys = append(operation.GrantedKeys, core.GrantedMoveKey{
			Host: "10.0.0.1", Comment: "mj-move-" + host, PrivateKeyPath: ctlStr("/home/u/key"),
			AuthorizedKeysPath: ctlStr("/home/u/.ssh/authorized_keys"), WorkerBin: ctlStr("/home/u/hel"),
			SSHTarget: &core.SshTarget{Destination: "u@" + host, SSHArgs: sshArgs},
		})
	}
	requireNoError(t, store.SaveMoveOperation(&operation))
}

// refuseWrites makes the store fail one kind of write until allow is called.
func refuseWrites(t *testing.T, write string) (allow func()) {
	t.Helper()
	exec := func(statement string) {
		t.Helper()
		connection, err := openTestStoreDB()
		requireNoError(t, err)
		defer connection.Close()
		_, err = connection.Exec(statement)
		requireNoError(t, err)
	}
	exec("CREATE TRIGGER refuse_writes BEFORE " + write + " BEGIN SELECT RAISE(ABORT, 'refused'); END")
	return func() { exec("DROP TRIGGER refuse_writes") }
}

func remainingGrants(t *testing.T, sessionID string) []string {
	t.Helper()
	granted, err := store.LoadMoveGrantedKeys(sessionID)
	requireNoError(t, err)
	hosts := []string{}
	for _, key := range granted.Keys {
		hosts = append(hosts, strings.TrimPrefix(key.Comment, "mj-move-"))
	}
	slices.Sort(hosts)
	return hosts
}

func TestMoveGrantCleanupForgetsOnlyRevokedAndTerminatedHosts(t *testing.T) {
	if !isolatedEnvironmentChild(t, "MJ_TEST_MOVE_GRANT_CLEANUP") {
		return
	}
	installIsolatedWriter(t)
	logs := cleanupLogs(t)
	// The configuration names none of these hosts, which proves nothing.
	hosts := &cleanupHosts{calls: map[string]int{}, up: map[string]bool{
		"up.test": true, "offline.test": false, "live-ec2.test": false, "gone.test": false,
	}}
	session := saveGrants(t, map[string][]string{
		"up.test": nil, "offline.test": nil,
		"live-ec2.test": ec2CleanupArgs("live"),
		"gone.test":     ec2CleanupArgs("gone"),
	})
	terminateEc2Operation(t, "gone")
	var failures core.FailureLog
	pass := func(want ...string) {
		t.Helper()
		remaining, err := cleanupPendingMoveKeys(hosts.executor(), &failures)
		requireNoError(t, err)
		if got := remainingGrants(t, session); remaining != len(want) || !slices.Equal(got, want) {
			t.Fatalf("%d grants to retry, stored %v, want %v", remaining, got, want)
		}
	}
	for range 3 {
		pass("live-ec2.test", "offline.test")
	}
	// Two commands for each attempt: the key entry, then the staged files.
	for host, want := range map[string]int{"up.test": 2, "offline.test": 6, "live-ec2.test": 6, "gone.test": 0} {
		if got := hosts.count(host); got != want {
			t.Errorf("commands sent to %s = %d, want %d", host, got, want)
		}
	}
	for _, host := range []string{"offline.test", "live-ec2.test"} {
		if got := logs.count("level=WARN", "no route to "+host); got != 2 {
			t.Errorf("%d warnings for %s, want one for each command", got, host)
		}
	}

	// A host that returns is cleaned, and one terminated since then is
	// forgotten without another command.
	hosts.up["offline.test"] = true
	pass("live-ec2.test")
	terminateEc2Operation(t, "live")
	contacts := hosts.count("live-ec2.test")
	// Until the store records that, the grant still counts as remaining.
	allowWrites := refuseWrites(t, "UPDATE ON session_moves")
	pass("live-ec2.test")
	allowWrites()
	pass()
	if got := hosts.count("live-ec2.test"); got != contacts {
		t.Errorf("a terminated instance was sent %d more commands", got-contacts)
	}
}

func TestMoveGrantCleanupKeepsAGrantWhenTerminationCannotBeChecked(t *testing.T) {
	if !isolatedEnvironmentChild(t, "MJ_TEST_MOVE_GRANT_UNCHECKED") {
		return
	}
	installIsolatedWriter(t)
	hosts := &cleanupHosts{calls: map[string]int{}, up: map[string]bool{"gone.test": false}}
	session := saveGrants(t, map[string][]string{"gone.test": ec2CleanupArgs("gone")})
	terminateEc2Operation(t, "gone")
	connection, err := openTestStoreDB()
	requireNoError(t, err)
	defer connection.Close()
	_, err = connection.Exec("DROP TABLE ec2_terminated_operations")
	requireNoError(t, err)
	if _, err := cleanupPendingMoveKeys(hosts.executor(), nil); err != nil {
		t.Fatal(err)
	}
	if got := remainingGrants(t, session); !slices.Equal(got, []string{"gone.test"}) {
		t.Fatalf("grants = %v, want the unchecked one kept", got)
	}
}

// Another machine's termination must never drop the record of a key that is
// still installed.
func TestOnlyTheGrantsOwnMachineKeyProvesItsHostIsGone(t *testing.T) {
	if !hostCacheInIsolatedStore(t, "MJ_GRANT_TERMINATION_PROOF_CHILD") {
		return
	}
	installIsolatedWriter(t)
	terminateEc2Operation(t, "gone")
	goneKey, ordinaryKey := ec2CleanupKey("gone"), "/home/u/.ssh/id_ed25519"
	for _, test := range []struct {
		name string
		args []string
		want bool
	}{
		{"own key", ec2CleanupArgs("gone"), true},
		{"own key after other options", ec2CleanupArgs("gone", "-p", "2222", "-i", ordinaryKey), true},
		{"extra_args name it beside a live host's key", ec2CleanupArgs("live", "-i", goneKey), false},
		{"extra_args name it beside an ordinary key", core.SSHArgsWithIdentity([]string{"-i", goneKey}, &ordinaryKey), false},
		{"extra_args name it and the machine has no key", core.SSHArgsWithIdentity([]string{"-i", goneKey}, nil), false},
	} {
		hosts := &cleanupHosts{calls: map[string]int{}, up: map[string]bool{"box.test": false}}
		target := core.SshTarget{Destination: "u@box.test", SSHArgs: test.args}
		key := core.GrantedMoveKey{Host: "box.test", Comment: "mj-move-op", WorkerBin: ctlStr("/home/u/hel"), AuthorizedKeysPath: ctlStr("/home/u/.ssh/authorized_keys"), SSHTarget: &target}
		kept := len(cleanupInterruptedMoveCredentials("op", []core.GrantedMoveKey{key}, nil, hosts.executor(), nil, nil)) == 1
		if contacted := hosts.count("box.test") != 0; kept == test.want || contacted == test.want {
			t.Errorf("%s: grant kept = %t, host contacted = %t", test.name, kept, contacted)
		}

		_, err := store.RecordHostSnapshotCacheEntry(test.name, HostCacheKey(hostCacheSSHBare(target, "/work", nil)), "sha", "/cache/archive.hel.zip", hostCacheNow(), nil)
		requireNoError(t, err)
	}
	// Destroying the host uses the same rule for its snapshot cache rows.
	retired, err := RetireHostSnapshotCacheForSSHIdentity(goneKey)
	requireNoError(t, err)
	if retired != 2 {
		t.Errorf("destroying the host forgot %d rows, want its own 2", retired)
	}

	// A grant without its own target is matched to a machine by name only.
	hosts := &cleanupHosts{calls: map[string]int{}, up: map[string]bool{"box.test": false}}
	namesake := transportSSHBare("u@box.test")
	namesake.SSH.SSHArgs = ec2CleanupArgs("gone")
	legacy := core.GrantedMoveKey{Host: "box.test", Comment: "mj-move-op", WorkerBin: ctlStr("/home/u/hel"), AuthorizedKeysPath: ctlStr("/home/u/.ssh/authorized_keys")}
	if kept := cleanupInterruptedMoveCredentials("op", []core.GrantedMoveKey{legacy}, []*core.TargetsTargetLocator{&namesake}, hosts.executor(), nil, nil); len(kept) != 1 || hosts.count("box.test") == 0 {
		t.Errorf("a grant without a target: %d kept, %d commands sent", len(kept), hosts.count("box.test"))
	}
}

func TestSnapshotCacheSweepForgetsOnlyTerminatedHosts(t *testing.T) {
	if !hostCacheInIsolatedStore(t, "MJ_HOST_SWEEP_GONE_CHILD") {
		return
	}
	installIsolatedWriter(t)
	clearHostSweepBackoffForTest()
	logs := cleanupLogs(t)
	start := time.Now()
	hosts := &cleanupHosts{calls: map[string]int{}, up: map[string]bool{"live-ec2.test": false, "gone.test": false}}
	for host, sshArgs := range map[string][]string{"live-ec2.test": ec2CleanupArgs("live", "-i", ec2CleanupKey("gone")), "gone.test": ec2CleanupArgs("gone")} {
		for _, archive := range []string{"/cache/a.hel.zip", "/cache/b.hel.zip"} {
			_, err := store.RecordHostSnapshotCacheEntry(host, HostCacheKey(hostCacheSSHBare(core.SshTarget{Destination: "u@" + host, SSHArgs: sshArgs}, "/work", nil)), archive, archive, core.FormatChronoRFC3339(start.Add(-49*time.Hour)), nil)
			requireNoError(t, err)
		}
	}
	terminateEc2Operation(t, "gone")

	never := func() bool { return false }
	minute := func(minutes int) time.Time { return start.Add(time.Duration(minutes) * time.Minute) }
	// A refused deletion keeps its row, backs off and is reported once.
	allowWrites := refuseWrites(t, "DELETE ON host_snapshot_cache")
	for minutes := range 4 {
		if swept := SweepExpiredHostSnapshotCache(hosts.executor(), minute(minutes), never); swept.Count != 0 {
			t.Fatalf("a refused deletion counted %d copies", swept.Count)
		}
	}
	allowWrites()
	if rows, warnings := leftoverRows(t, "gone.test"), logs.count("level=WARN", "gone.test"); rows != 2 || warnings != 2 {
		t.Fatalf("refused deletions left %d rows and %d warnings, want 2 and one for each row", rows, warnings)
	}
	// A stop between rows leaves the rest for the next sweep.
	swept := SweepExpiredHostSnapshotCache(hosts.executor(), minute(60), func() bool { return leftoverRows(t, "gone.test") == 1 })
	if rows := leftoverRows(t, "gone.test"); rows != 1 || swept.Count != 1 {
		t.Fatalf("a stopped sweep left %d rows and counted %d, want 1 and 1", rows, swept.Count)
	}
	SweepExpiredHostSnapshotCache(hosts.executor(), minute(120), never)
	if calls, rows := hosts.count("gone.test"), leftoverRows(t, "gone.test"); calls != 0 || rows != 0 {
		t.Errorf("the terminated host was sent %d commands and has %d rows, want none", calls, rows)
	}
	if calls, rows := hosts.count("live-ec2.test"), leftoverRows(t, "live-ec2.test"); calls == 0 || rows != 2 {
		t.Errorf("the live host was sent %d commands and has %d rows, want some and 2", calls, rows)
	}
}

func destroyGrantFixture(t *testing.T, status core.SessionState, target core.TargetLocator) (*Controller, string, *cleanupHosts) {
	t.Helper()
	installIsolatedWriter(t)
	session := boxSession(t)
	session.State = status
	session.Target = target
	session.Checkpoint = nil
	saveSessionGrants(t, session, map[string][]string{"up.test": nil, "offline.test": nil, "gone.test": ec2CleanupArgs("gone")})
	terminateEc2Operation(t, "gone")
	state, err := store.LoadState()
	requireNoError(t, err)
	c := &Controller{Config: core.DefaultConfig(), State: state}
	return c, session.ID, &cleanupHosts{calls: map[string]int{}, up: map[string]bool{"up.test": true, "offline.test": false, "gone.test": false}}
}

func TestForceDestroyRevokesMoveGrants(t *testing.T) {
	if !isolatedEnvironmentChild(t, "MJ_TEST_DESTROY_GRANTS") {
		return
	}
	c, id, hosts := destroyGrantFixture(t, core.SessionStateProvisioning, nil)
	err := store.WorkerTestScope(t.Context(), id, func(ctx context.Context) error {
		outcome, err := c.ForceDestroySession(ctx, id, hosts.executor(), BranchDispositionKeep)
		if err == nil {
			checkGrantWarning(t, outcome)
		}
		return err
	})
	requireNoError(t, err)
	if c.State.Sessions.ContainsKey(id) {
		t.Error("destroy left the session in memory")
	}
	grants, err := store.LoadMoveGrantedKeys(id)
	requireNoError(t, err)
	if grants != nil {
		t.Errorf("destroy left stored Move grants: %v", grants)
	}
	if hosts.count("gone.test") != 0 {
		t.Error("contacted terminated instance")
	}
	for _, host := range []string{"up.test", "offline.test"} {
		hosts.checkRemoval(t, host)
	}
}

func checkGrantWarning(t *testing.T, outcome DestroyOutcome) {
	t.Helper()
	if !slices.ContainsFunc(outcome.Warnings, func(w string) bool {
		return strings.Contains(w, "mj-move-offline.test") && strings.Contains(w, "10.0.0.1") &&
			strings.Contains(w, "/home/u/.ssh/authorized_keys")
	}) {
		t.Errorf("missing warning naming unreachable host, key comment and authorized_keys path, got %q", outcome.Warnings)
	}
}

func (hosts *cleanupHosts) checkRemoval(t *testing.T, host string) {
	t.Helper()
	if !slices.ContainsFunc(hosts.commands, func(line string) bool {
		return strings.Contains(line, "u@"+host) && strings.Contains(line, "'authorized-keys' 'remove'") &&
			strings.Contains(line, "'--operation-id' '"+host+"'")
	}) {
		t.Errorf("no authorized-keys removal for %s in %q", host, hosts.commands)
	}
}

func TestForceDestroyPersistsRevokedMoveGrantsBeforeDeleteFailure(t *testing.T) {
	if !isolatedEnvironmentChild(t, "MJ_TEST_DESTROY_GRANTS_DELETE") {
		return
	}
	c, id, hosts := destroyGrantFixture(t, core.SessionStateProvisioning, nil)
	defer refuseWrites(t, "DELETE ON sessions")()
	err := store.WorkerTestScope(t.Context(), id, func(ctx context.Context) error {
		_, err := c.ForceDestroySession(ctx, id, hosts.executor(), BranchDispositionKeep)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("want refused delete, got %v", err)
	}
	if got := remainingGrants(t, id); !slices.Equal(got, []string{"offline.test"}) {
		t.Errorf("grants after failed delete = %v, want only offline.test", got)
	}
}

func TestStopSubagentRequiresRevokingMoveGrants(t *testing.T) {
	if !isolatedEnvironmentChild(t, "MJ_TEST_STOP_GRANTS") {
		return
	}
	c, id, hosts := destroyGrantFixture(t, core.SessionStateProvisioning, nil)
	err := store.WorkerTestScope(t.Context(), id, func(ctx context.Context) error {
		_, err := c.StopSubagent(ctx, id, hosts.executor())
		return err
	})
	if err == nil || !c.State.Sessions.ContainsKey(id) {
		t.Fatalf("strict cleanup should retain session and fail, got %v", err)
	}
	if got := remainingGrants(t, id); !slices.Equal(got, []string{"offline.test"}) {
		t.Errorf("grants after strict cleanup = %v, want only offline.test", got)
	}
}

func TestForceDestroyWithLossStillRevokesMoveGrantsOnContainerHost(t *testing.T) {
	if !isolatedEnvironmentChild(t, "MJ_TEST_DESTROY_GRANTS_LOSS") {
		return
	}
	target := core.TargetLocatorSshPodman{
		Host: "up.test", ContainerID: "gone-container",
		WorkspaceStorage: core.PodmanWorkspaceLocatorVolume{Name: "gone-workspace"},
	}
	c, id, hosts := destroyGrantFixture(t, core.SessionStateProvisioning, target)
	session := c.State.Sessions.GetShared(id)
	loss, removed := RemovedPlacementLoss(session, &c.Config)
	if !removed || !loss.StillMatches(session, &c.Config) {
		t.Fatal("expected confirmed loss of the container placement")
	}
	err := store.WorkerTestScope(t.Context(), id, func(ctx context.Context) error {
		outcome, err := c.ForceDestroySessionWithLoss(ctx, id, hosts.executor(), BranchDispositionKeep, &loss)
		if err == nil {
			checkGrantWarning(t, outcome)
		}
		return err
	})
	requireNoError(t, err)
	if hosts.count("gone.test") != 0 {
		t.Errorf("contacted terminated EC2 host in %q", hosts.commands)
	}
	hosts.checkRemoval(t, "up.test")
	hosts.checkRemoval(t, "offline.test")
}

func TestControlledDestroyRequiresRevokingMoveGrants(t *testing.T) {
	if !isolatedEnvironmentChild(t, "MJ_TEST_CONTROLLED_DESTROY_GRANTS") {
		return
	}
	c, id, hosts := destroyGrantFixture(t, core.SessionStateStopped, nil)
	err := store.WorkerTestScope(t.Context(), id, func(ctx context.Context) error {
		return c.DestroySessionControlled(ctx, id, hosts.executor())
	})
	if err == nil || !strings.Contains(err.Error(), "mj-move-offline.test") || !c.State.Sessions.ContainsKey(id) {
		t.Fatalf("controlled destroy should retain session and report unresolved key, got %v", err)
	}
	if got := remainingGrants(t, id); !slices.Equal(got, []string{"offline.test"}) {
		t.Errorf("grants after controlled destroy = %v, want only offline.test", got)
	}
}

func TestResumeRetiresStoppedTargetWithoutContactingMovePeer(t *testing.T) {
	if !isolatedEnvironmentChild(t, "MJ_TEST_STOPPED_GRANT") {
		return
	}
	installIsolatedWriter(t)
	const host = "box.example.test"
	session := boxSession(t)
	session.MachineID = nil
	session.State = core.SessionStateStopped
	checkpoint := WriteNetworkCheckpointArchive(t.TempDir(), session.ID, 7)
	session.Checkpoint = &checkpoint
	saveSessionGrants(t, session, map[string][]string{"offline.test": nil})
	state, err := store.LoadState()
	requireNoError(t, err)
	c := &Controller{Config: core.DefaultConfig(), State: state}
	c.Config.Targets["box"] = lifecycleDSSHBareTemplate(host, "u")
	hosts := &cleanupHosts{calls: map[string]int{}, up: map[string]bool{host: true, "offline.test": false}}
	err = store.WorkerTestScope(t.Context(), session.ID, func(ctx context.Context) error {
		return c.CleanupStoppedTarget(ctx, session.ID, hosts.executor(), nil)
	})
	if got := hosts.count("offline.test"); got != 0 {
		t.Errorf("sent %d commands to unrelated Move peer, want none", got)
	}
	if got := remainingGrants(t, session.ID); !slices.Equal(got, []string{"offline.test"}) {
		t.Errorf("grants after cleanup = %v, want only offline.test", got)
	}
	requireNoError(t, err)
	root := core.SshBareWorkerRoot(core.SshHostOsPosix, session.ID)
	if !slices.ContainsFunc(hosts.commands, func(line string) bool {
		_, paths, found := strings.Cut(line, "rm -rf -- ")
		return found && strings.Contains(paths, root)
	}) {
		t.Errorf("worker root %q was not retired in %q", root, hosts.commands)
	}
	if c.State.Sessions.GetShared(session.ID).Target != nil {
		t.Error("cleanup kept the stopped target")
	}
}

func TestStoppedTargetDestroyRevokesBeforeWorkerRetirement(t *testing.T) {
	if isolatedEnvironmentChild(t, "MJ_TEST_STOPPED_DESTROY_REVOKE") {
		checkStoppedTargetDestroy(t, false)
	}
}

func TestStoppedTargetDestroyRetainsTargetOnRevocationFailure(t *testing.T) {
	if isolatedEnvironmentChild(t, "MJ_TEST_STOPPED_DESTROY_REFUSED") {
		checkStoppedTargetDestroy(t, true)
	}
}

func checkStoppedTargetDestroy(t *testing.T, refuse bool) {
	t.Helper()
	installIsolatedWriter(t)
	const host = "box.example.test"
	session := boxSession(t)
	session.MachineID = nil
	session.State = core.SessionStateStopped
	id := session.ID
	checkpoint := WriteNetworkCheckpointArchive(t.TempDir(), id, 7)
	session.Checkpoint = &checkpoint
	saveSessionGrants(t, session, map[string][]string{host: nil})
	root := core.SshBareWorkerRoot(core.SshHostOsPosix, id)
	bin := "/home/u/" + root + "/hel"
	op, err := store.LoadMoveOperation(id)
	requireNoError(t, err)
	op.GrantedKeys[0].WorkerBin = &bin
	requireNoError(t, store.SaveMoveOperation(op))
	state, err := store.LoadState()
	requireNoError(t, err)
	c := &Controller{Config: core.DefaultConfig(), State: state}
	c.Config.Targets["box"] = lifecycleDSSHBareTemplate(host, "u")
	hosts := &cleanupHosts{calls: map[string]int{}, up: map[string]bool{host: true}}
	executor := hosts.executor()
	run := executor.run
	retired, attempts := false, 0
	executor.run = func(command *core.CommandSpec) (core.CommandOutput, error) {
		out, err := run(command)
		line := strings.Join(command.Args, " ")
		if strings.Contains(line, "'authorized-keys' 'remove'") {
			attempts++
			if !strings.Contains(line, bin) {
				t.Errorf("expected removal through %s, got %s", bin, line)
			}
			if retired {
				t.Error("authorized-keys removal attempted after worker retirement")
				return out, errors.New("worker already retired")
			}
			if refuse {
				return out, errors.New("removal refused")
			}
		}
		if _, paths, found := strings.Cut(line, "rm -rf -- "); found && strings.Contains(paths, root) {
			retired = true
		}
		return out, err
	}
	err = store.WorkerTestScope(t.Context(), id, func(ctx context.Context) error {
		if err := c.CleanupStoppedTargetBeforeDestroy(ctx, id, executor, nil); err != nil {
			return err
		}
		if refuse {
			t.Error("cleanup succeeded despite refused revocation")
		}
		return c.DestroySessionControlled(ctx, id, executor)
	})
	hosts.checkRemoval(t, host)
	if attempts != 1 {
		t.Errorf("authorized-keys removal attempts = %d, want 1", attempts)
	}
	if refuse {
		if err == nil || !strings.Contains(err.Error(), "mj-move-"+host) {
			t.Errorf("expected unresolved grant error, got %v", err)
		}
		stored, loadErr := store.LoadState()
		requireNoError(t, loadErr)
		current := stored.Sessions.GetShared(id)
		if retired || current == nil || current.Target == nil {
			t.Errorf("refused revocation must preserve worker and session target, retired = %t", retired)
		}
		if got := remainingGrants(t, id); !slices.Equal(got, []string{host}) {
			t.Errorf("expected retained grant, got %v", got)
		}
		return
	}
	requireNoError(t, err)
	if !retired || c.State.Sessions.ContainsKey(id) {
		t.Error("destroy must retire worker and remove session")
	}
}

func TestRemovedMachineCleanupReportsOnlyStoredRetirements(t *testing.T) {
	if !hostCacheInIsolatedStore(t, "MJ_REMOVED_MACHINE_CLEANUP_CHILD") {
		return
	}
	installIsolatedWriter(t)
	clearHostSweepBackoffForTest()
	cfg := core.DefaultConfig()
	cfg.Machines["renamed"] = core.MachineSsh{SSH: core.SshConnection{Host: "shared.test"}, WorkspacePrefix: "workspaces"}
	requireNoError(t, cfg.Save())
	session := boxSession(t)
	requireNoError(t, store.SaveSession(&session))
	op := sampleCurrentOp(core.MovePhaseCompleted)
	op.Selection.SessionID = session.ID
	op.QueueAdmissionFinished = true
	start := time.Now()
	expired := core.FormatChronoRFC3339(start.Add(-49 * time.Hour))
	for _, item := range []struct {
		name, host string
		args       []string
	}{
		{"retired", "removed.test", nil},
		{"original", "shared.test", nil},
		{"legacy", "shared.test", nil},
		{"terminated", "gone.test", ec2CleanupArgs("gone")},
		{"unconfirmed", "live.test", ec2CleanupArgs("live")},
	} {
		target := core.SshTarget{Destination: "u@" + item.host, SSHArgs: item.args}
		key := core.GrantedMoveKey{Host: item.host, Comment: "mj-move-" + item.name, SSHTarget: &target, PrivateKeyPath: ctlStr("/home/u/key"), AuthorizedKeysPath: ctlStr("/home/u/.ssh/authorized_keys"), WorkerBin: ctlStr("/home/u/hel")}
		var id *core.MachineID
		if item.name != "legacy" {
			machine, err := core.NewMachineID(item.name)
			requireNoError(t, err)
			id = &machine
			key.MachineID = &item.name
		}
		op.GrantedKeys = append(op.GrantedKeys, key)
		host := HostCacheKey(hostCacheSSHBare(target, "/work", nil))
		for _, archive := range []string{"a", "b"} {
			_, err := store.RecordHostSnapshotCacheEntry(item.name, host, archive, "/cache/"+item.name+archive+".hel.zip", expired, id)
			requireNoError(t, err)
		}
	}
	requireNoError(t, store.SaveMoveOperation(&op))
	terminateEc2Operation(t, "gone")
	for _, kind := range []string{"Move", "Cache"} {
		t.Run(kind, func(t *testing.T) {
			cache := kind == "Cache"
			logs := cleanupLogs(t)
			notices := &cleanupLogBuffer{}
			restore := InstallRemovedHostNotice(func(words l10n.Message) { _, _ = fmt.Fprintln(notices, words.English()) })
			defer restore()

			hosts := &cleanupHosts{calls: map[string]int{}, up: map[string]bool{"removed.test": false, "shared.test": false, "gone.test": false, "live.test": false}}
			write := "UPDATE ON session_moves"
			if cache {
				write = "DELETE ON host_snapshot_cache"
			}
			allow := refuseWrites(t, write)
			for pass := range 3 {
				if pass == 1 {
					allow()
				}
				want := []string{"legacy", "original", "unconfirmed"}
				if pass == 0 {
					want = []string{"legacy", "original", "retired", "terminated", "unconfirmed"}
				}
				if cache {
					SweepExpiredHostSnapshotCache(hosts.executor(), start.Add(time.Duration(pass)*time.Hour), func() bool { return false })
					for _, name := range []string{"retired", "original", "legacy", "terminated", "unconfirmed"} {
						expected := 0
						if slices.Contains(want, name) {
							expected = 2
						}
						if rows := leftoverRows(t, name); rows != expected {
							t.Fatalf("pass %d: %s has %d rows, want two each for %v", pass, name, rows, want)
						}
					}
				} else {
					remaining, err := cleanupPendingMoveKeys(hosts.executor(), nil)
					requireNoError(t, err)
					if got := remainingGrants(t, session.ID); remaining != len(want) || !slices.Equal(got, want) {
						t.Fatalf("pass %d: %d grants remaining, stored %v, want %v", pass, remaining, got, want)
					}
				}
				if pass == 0 && (notices.count() != 0 || logs.count("level=WARN", "removed SSH machine") != 0) {
					t.Fatal("announced retirement before the store accepted it")
				}
			}
			if hosts.count("removed.test") != 0 || hosts.count("gone.test") != 0 || hosts.count("shared.test") < 3 || hosts.count("live.test") < 3 {
				t.Errorf("cache=%t: unexpected SSH counts %v", cache, hosts.calls)
			}
			message := "SSH machine retired was removed. The Move key mj-move-retired may still be in authorized_keys."
			if cache {
				message = "SSH machine retired was removed. 2 expired snapshot copies may remain on it."
			}
			if notices.count() != 1 || notices.count(message) != 1 || logs.count("level=WARN", message) != 1 {
				t.Errorf("want one notice and warning for %q, got notices %q and %d warnings", message, notices.text.String(), logs.count("level=WARN", message))
			}
		})
	}
}

// The failed SSH call for the legacy copy backs off this host before the
// sweep reaches the tagged copy. Both were written to the very same target.
func TestRemovedMachineCacheRetiresDespiteUnreachableLegacyCopy(t *testing.T) {
	if !hostCacheInIsolatedStore(t, "MJ_REMOVED_MIXED_CACHE_CHILD") {
		return
	}
	installIsolatedWriter(t)
	clearHostSweepBackoffForTest()
	now := time.Now()
	host := HostCacheKey(hostCacheSSHBare(core.SshTarget{Destination: "u@mixed.test"}, "/work", nil))
	for _, name := range []string{"legacy", "tagged"} {
		var machine *core.MachineID
		if name == "tagged" {
			machine = new(core.MachineID("removed"))
		}
		_, err := store.RecordHostSnapshotCacheEntry(name, host, "sha", "/cache/"+name, core.FormatChronoRFC3339(now.Add(-49*time.Hour)), machine)
		requireNoError(t, err)
	}
	hosts := &cleanupHosts{calls: map[string]int{}, up: map[string]bool{"mixed.test": false}}
	SweepExpiredHostSnapshotCache(hosts.executor(), now, func() bool { return false })
	if leftoverRows(t, "legacy") != 1 || leftoverRows(t, "tagged") != 0 || len(hosts.commands) != 1 || !strings.Contains(hosts.commands[0], "/cache/legacy") {
		t.Fatalf("only the legacy copy should have been contacted and kept, commands: %v", hosts.commands)
	}
}
