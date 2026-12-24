package controller

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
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
	mu    sync.Mutex
	calls map[string]int
	up    map[string]bool
}

func (h *cleanupHosts) executor() *transportTestExecutor {
	return &transportTestExecutor{run: func(command *core.CommandSpec) (core.CommandOutput, error) {
		h.mu.Lock()
		defer h.mu.Unlock()
		line := strings.Join(command.Args, " ")
		for host, up := range h.up {
			if strings.Contains(line, "u@"+host) {
				h.calls[host]++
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

func writeCleanupConfig(t *testing.T, hosts ...string) {
	t.Helper()
	text := "version = 1\n"
	for index, host := range hosts {
		text += fmt.Sprintf("[machines.m%d]\nkind = \"ssh\"\nhost = %q\n", index, host)
	}
	requireNoError(t, os.MkdirAll(filepath.Dir(core.ConfigPath()), 0o755))
	requireNoError(t, os.WriteFile(core.ConfigPath(), []byte(text), 0o600))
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
	return session.ID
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
	writeCleanupConfig(t, "offline.test", "live-ec2.test")
	hosts := &cleanupHosts{calls: map[string]int{}, up: map[string]bool{
		"offline.test": false, "live-ec2.test": false, "removed.test": false, "removed-up.test": true, "destroyed.test": false, "gone.test": false,
	}}
	session := saveGrants(t, map[string][]string{
		"offline.test": nil, "removed.test": nil, "removed-up.test": nil,
		"live-ec2.test":  ec2CleanupArgs("live"),
		"gone.test":      ec2CleanupArgs("gone"),
		"destroyed.test": ec2CleanupArgs("destroyed"),
	})
	terminateEc2Operation(t, "gone")
	var cleanup moveKeyCleanup
	pass := func(want int) {
		t.Helper()
		retry, err := cleanup.pass(hosts.executor())
		requireNoError(t, err)
		if retry != want {
			t.Fatalf("grants to retry = %d, want %d", retry, want)
		}
	}
	for range 3 {
		pass(2)
	}
	if got, want := remainingGrants(t, session), []string{"destroyed.test", "live-ec2.test", "offline.test", "removed.test"}; !slices.Equal(got, want) {
		t.Fatalf("grants = %v, want %v", got, want)
	}
	// Two commands for each attempt: the key entry, then the staged files.
	for host, want := range map[string]int{"offline.test": 6, "live-ec2.test": 6, "removed.test": 2, "destroyed.test": 2, "removed-up.test": 2, "gone.test": 0} {
		if got := hosts.count(host); got != want {
			t.Errorf("commands sent to %s = %d, want %d", host, got, want)
		}
	}
	for _, host := range []string{"offline.test", "live-ec2.test"} {
		if got := logs.count("level=WARN", "no route to "+host); got != 2 {
			t.Errorf("%d warnings for %s, want one for each command", got, host)
		}
	}
	if got := logs.count("level=WARN", "left the configuration", "authorized_keys=/home/u/.ssh/authorized_keys", "key_comment=mj-move-removed.test", "no route to removed.test"); got != 1 {
		t.Errorf("%d notices about the grant on a removed host, want 1", got)
	}
	if got := logs.count("level=WARN", "removed.test"); got != 1 {
		t.Errorf("%d warnings in all about a removed host, want 1", got)
	}

	// Removing the last hosts ends the loop, and the next daemon tries again.
	writeCleanupConfig(t)
	pass(0)
	pass(0)
	if got := hosts.count("offline.test"); got != 8 {
		t.Errorf("commands sent to a host after it was removed = %d, want 8", got)
	}
	hosts.up["removed.test"] = true
	cleanup = moveKeyCleanup{}
	pass(0)
	if got, want := remainingGrants(t, session), []string{"destroyed.test", "live-ec2.test", "offline.test"}; !slices.Equal(got, want) {
		t.Fatalf("grants after the next start = %v, want %v", got, want)
	}

	// So does a host that is configured again, in the same daemon.
	hosts.up["offline.test"] = true
	pass(0)
	if got := hosts.count("offline.test"); got != 10 {
		t.Errorf("commands sent to a removed host already tried = %d, want 10", got)
	}
	writeCleanupConfig(t, "offline.test")
	pass(0)
	if got, want := remainingGrants(t, session), []string{"destroyed.test", "live-ec2.test"}; !slices.Equal(got, want) {
		t.Fatalf("grants after the host returned = %v, want %v", got, want)
	}

	// A grant already tried is forgotten once its instance is terminated.
	contacts := hosts.count("destroyed.test")
	terminateEc2Operation(t, "destroyed")
	pass(0)
	if got, want := remainingGrants(t, session), []string{"live-ec2.test"}; !slices.Equal(got, want) {
		t.Fatalf("grants after a later termination = %v, want %v", got, want)
	}
	if got := hosts.count("destroyed.test"); got != contacts {
		t.Errorf("a terminated instance was sent %d more commands", got-contacts)
	}

	// A failed check is not evidence. It neither forgets a grant nor contacts
	// a host that was already tried.
	contacts = hosts.count("live-ec2.test")
	connection, err := sql.Open("sqlite", store.DatabasePath())
	requireNoError(t, err)
	defer connection.Close()
	_, err = connection.Exec("DROP TABLE ec2_terminated_operations")
	requireNoError(t, err)
	if _, err := sshTargetEc2Terminated(&core.SshTarget{SSHArgs: ec2CleanupArgs("live")}); err == nil {
		t.Fatal("the check still answers")
	}
	pass(0)
	if got := hosts.count("live-ec2.test"); got != contacts || !slices.Equal(remainingGrants(t, session), []string{"live-ec2.test"}) {
		t.Errorf("an unanswered check: %d more commands, grants %v", got-contacts, remainingGrants(t, session))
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
		kept := len(cleanupInterruptedMoveCredentials("op", []core.GrantedMoveKey{key}, nil, hosts.executor(), nil)) == 1
		if contacted := hosts.count("box.test") != 0; kept == test.want || contacted == test.want {
			t.Errorf("%s: grant kept = %t, host contacted = %t", test.name, kept, contacted)
		}

		_, err := store.RecordHostSnapshotCacheEntry(test.name, HostCacheKey(hostCacheSSHBare(target, "/work", nil)), "sha", "/cache/archive.hel.zip", hostCacheNow())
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
	if kept := cleanupInterruptedMoveCredentials("op", []core.GrantedMoveKey{legacy}, []*core.TargetsTargetLocator{&namesake}, hosts.executor(), nil); len(kept) != 1 || hosts.count("box.test") == 0 {
		t.Errorf("a grant without a target: %d kept, %d commands sent", len(kept), hosts.count("box.test"))
	}
}

func TestOnlyTheConfiguredConnectionKeepsAHostConfigured(t *testing.T) {
	launchKey, staticKey := "/keys/launch", "/keys/static"
	options := []string{"-p", "2222"}
	config := core.Config{Machines: map[core.MachineID]core.Machine{
		"alias":  core.MachineSsh{SSH: core.SshConnection{Host: "dev@with-user.test"}},
		"plain":  core.MachineSsh{SSH: core.SshConnection{Host: "plain.test", User: ctlStr("dev")}},
		"launch": core.MachineAwsEc2{SSHUser: "ubuntu", SSHArgs: options, IdentityFile: &launchKey},
	}}
	for _, test := range []struct {
		name        string
		destination string
		args        []string
		want        bool
	}{
		{"host configured with its user", "dev@with-user.test", nil, true},
		{"host configured with a separate user", "dev@plain.test", nil, true},
		{"host that left the configuration", "dev@removed.test", nil, false},
		{"launch template instance", "ubuntu@10.0.0.9", core.SSHArgsWithIdentity(options, &launchKey), true},
		{"template user with another key", "ubuntu@removed.test", core.SSHArgsWithIdentity(options, &staticKey), false},
		{"template user with other options", "ubuntu@removed.test", core.SSHArgsWithIdentity(nil, &launchKey), false},
		{"template key with another user", "dev@removed.test", core.SSHArgsWithIdentity(options, &launchKey), false},
		{"no user", "removed.test", core.SSHArgsWithIdentity(options, &launchKey), false},
	} {
		ssh := core.SshTarget{Destination: test.destination, SSHArgs: test.args}
		if got := sshTargetConfigured(&ssh, &config); got != test.want {
			t.Errorf("%s: configured = %t, want %t", test.name, got, test.want)
		}
	}
}

func TestMoveKeyCleanupLoopKeepsARequestThatArrivesAsItEnds(t *testing.T) {
	var loop moveKeyCleanupLoop
	if !loop.request() || loop.request() {
		t.Fatal("two requests must start one loop")
	}
	if loop.settle() {
		t.Fatal("the loop ended with a request outstanding")
	}
	if !loop.settle() || !loop.request() {
		t.Fatal("an ended loop must start again")
	}
}

func TestSnapshotCacheSweepEndsForHostsThatAreGone(t *testing.T) {
	if !hostCacheInIsolatedStore(t, "MJ_HOST_SWEEP_GONE_CHILD") {
		return
	}
	installIsolatedWriter(t)
	clearHostSweepBackoffForTest()
	start := time.Now()
	writeCleanupConfig(t, "offline.test")
	hosts := &cleanupHosts{calls: map[string]int{}, up: map[string]bool{"offline.test": false, "removed.test": false, "gone.test": false}}
	for host, sshArgs := range map[string][]string{
		"offline.test": nil, "removed.test": nil, "gone.test": ec2CleanupArgs("gone"),
	} {
		_, err := store.RecordHostSnapshotCacheEntry(host, HostCacheKey(hostCacheSSHBare(core.SshTarget{Destination: "u@" + host, SSHArgs: sshArgs}, "/work", nil)), "sha", "/cache/archive.hel.zip", core.FormatChronoRFC3339(start.Add(-49*time.Hour)))
		requireNoError(t, err)
	}
	terminateEc2Operation(t, "gone")
	sweep := func(after time.Duration) {
		SweepExpiredHostSnapshotCache(hosts.executor(), start.Add(after), func() bool { return false })
	}
	for hour := range 3 {
		sweep(time.Duration(hour) * time.Hour)
	}
	for host, want := range map[string][2]int{"offline.test": {3, 1}, "removed.test": {1, 1}, "gone.test": {0, 0}} {
		if got := [2]int{hosts.count(host), leftoverRows(t, host)}; got != want {
			t.Errorf("%s: calls and rows = %v, want %v", host, got, want)
		}
	}
	// The configuration can name the host again.
	hosts.up["removed.test"] = true
	writeCleanupConfig(t, "offline.test", "removed.test")
	sweep(4 * time.Hour)
	if rows := leftoverRows(t, "removed.test"); rows != 0 {
		t.Errorf("a host that returned kept %d rows", rows)
	}
}
