package controller

import (
	"bytes"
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

// ec2CleanupKey is the key of an EC2 operation. An empty record writes none, as
// `mj ec2 destroy` leaves it.
func ec2CleanupKey(t *testing.T, operation, record string) string {
	t.Helper()
	directory := filepath.Join(core.Ec2RecordsDir(), operation)
	if record != "" {
		requireNoError(t, os.MkdirAll(directory, 0o755))
		requireNoError(t, os.WriteFile(filepath.Join(directory, "resources.json"), []byte(fmt.Sprintf(`{"operation":%q,"region":"us-east-1","instance_id":"i-old",%s}`, operation, record)), 0o600))
	}
	return filepath.Join(directory, "id_ed25519")
}

const (
	fencedEc2Host = `"state":"active","instance_terminated":true`
	goneEc2Host   = `"state":"cleaned_up","instance_terminated":true`
	liveEc2Host   = `"state":"active"`
)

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
		"offline.test": false, "live-ec2.test": false, "removed.test": false, "removed-up.test": true, "destroyed.test": false, "fenced.test": false, "gone.test": false,
	}}
	session := saveGrants(t, map[string][]string{
		"offline.test": nil, "removed.test": nil, "removed-up.test": nil,
		"live-ec2.test":  {"-i", ec2CleanupKey(t, "live", liveEc2Host)},
		"fenced.test":    {"-i", ec2CleanupKey(t, "fenced", fencedEc2Host)},
		"gone.test":      {"-i", ec2CleanupKey(t, "gone", goneEc2Host)},
		"destroyed.test": {"-i", ec2CleanupKey(t, "destroyed", "")},
	})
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
	for host, want := range map[string]int{"offline.test": 6, "live-ec2.test": 6, "removed.test": 2, "destroyed.test": 2, "removed-up.test": 2, "fenced.test": 0, "gone.test": 0} {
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
	ec2CleanupKey(t, "destroyed", goneEc2Host)
	pass(0)
	if got, want := remainingGrants(t, session), []string{"live-ec2.test"}; !slices.Equal(got, want) {
		t.Fatalf("grants after a later termination = %v, want %v", got, want)
	}
	if got := hosts.count("destroyed.test"); got != contacts {
		t.Errorf("a terminated instance was sent %d more commands", got-contacts)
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
		"offline.test": nil, "removed.test": nil, "gone.test": {"-i", ec2CleanupKey(t, "gone", goneEc2Host)},
	} {
		_, err := store.RecordHostSnapshotCacheEntry(host, HostCacheKey(hostCacheSSHBare(core.SshTarget{Destination: "u@" + host, SSHArgs: sshArgs}, "/work", nil)), "sha", "/cache/archive.hel.zip", core.FormatChronoRFC3339(start.Add(-49*time.Hour)))
		requireNoError(t, err)
	}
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
