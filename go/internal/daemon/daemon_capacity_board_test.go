package daemon

import (
	"context"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// The storage board keeps what the published probe plan measures. Capacity
// entries that share a board host (two logins written as `user@build`, this
// machine and an SSH host called `local`) are not each other's to prune.

// boardSample is the reading of host through connection: a root filesystem
// with free bytes left, under /tmp.
func boardSample(host, connection string, free uint64) core.HostStorageSample {
	home := "/home/" + host
	return core.HostStorageSample{Host: host, Connection: connection, Home: &home, Filesystems: []core.FilesystemSpace{
		{Mount: "/", AvailableBytes: free, TotalBytes: 100 << 30, Paths: []string{"/tmp"}},
	}}
}

// entryOf is the published capacity entry id.
func (f *capacityConfigFixture) entryOf(id string) core.DeploymentCapacityTarget {
	f.t.Helper()
	for _, target := range f.probes.Borrow().targets {
		if target.ID == id {
			return target
		}
	}
	f.t.Fatalf("no capacity entry %s", id)
	return core.DeploymentCapacityTarget{}
}

// report is what the poller hands the service when entry id measured samples.
func (f *capacityConfigFixture) report(id string, at uint64, samples ...core.HostStorageSample) {
	f.t.Helper()
	recordCapacityUpdate(f.readings, &capacityPollUpdate{target: f.entryOf(id), Storage: samples, StorageSampledAtEpochSeconds: at})
}

// connectionOf is the connection of the entry's one storage probe.
func (f *capacityConfigFixture) connectionOf(id string) string {
	f.t.Helper()
	probes := f.entryOf(id).StorageProbes
	if len(probes) != 1 {
		f.t.Fatalf("%s has %d storage probes, want one", id, len(probes))
	}
	return probes[0].StorageConnection()
}

func requireHeld(t *testing.T, host, connection string, held bool) {
	t.Helper()
	view, known := targets.View(host, connection)
	if !known || (view.UnattributedNoSpace != nil) != held {
		t.Errorf("board entry (%s, %.8s...): known=%t held=%t, want known held=%t", host, connection, known, view.UnattributedNoSpace != nil, held)
	}
}

// Two capacity entries whose hosts are written `alice@build` and `bob@build`
// share the board host `build`. Whichever reports, each keeps its reading and
// its full-disk hold.
func TestCapacityEntriesThatShareABoardHostKeepEachOthersReadingsAndHolds(t *testing.T) {
	const alice, bob = "ssh:alice@build", "ssh:bob@build"
	for _, order := range [][]string{{alice, bob}, {bob, alice}} {
		t.Run(order[0], func(t *testing.T) {
			isolateTestStore(t)
			f := newCapacityConfigFixture(t, capacityConfig(map[string]core.TargetTemplate{
				"alice": core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "alice@build"}},
				"bob":   core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "bob@build"}},
			}), nil)
			connections := map[string]string{alice: f.connectionOf(alice), bob: f.connectionOf(bob)}
			for _, id := range order {
				f.report(id, 100, boardSample("build", connections[id], 40<<30))
			}
			for _, id := range []string{alice, bob} {
				targets.ObserveNoSpaceAt("build", connections[id], nil, "No space left on device", 110)
			}
			// Each entry reports again, before a measurement could clear a hold.
			for _, id := range order {
				f.report(id, 112, boardSample("build", connections[id], 40<<30))
				for _, other := range []string{alice, bob} {
					requireHeld(t, "build", connections[other], true)
				}
			}
		})
	}
}

// Removing a capacity entry retires its board entry and holds when the plan is
// published, without a poll; an answer that was in flight for it cannot bring
// it back.
func TestRemovingACapacityEntryRetiresItsBoardEntryWithoutAPoll(t *testing.T) {
	const alice, bob = "ssh:alice@build", "ssh:bob@build"
	both := capacityConfig(map[string]core.TargetTemplate{
		"alice": core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "alice@build"}},
		"bob":   core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "bob@build"}},
	})
	t.Run("the plan drops it", func(t *testing.T) {
		isolateTestStore(t)
		f := newCapacityConfigFixture(t, both, nil)
		connections := map[string]string{alice: f.connectionOf(alice), bob: f.connectionOf(bob)}
		for _, id := range []string{alice, bob} {
			f.report(id, 100, boardSample("build", connections[id], 40<<30))
			targets.ObserveNoSpaceAt("build", connections[id], nil, "No space left on device", 110)
		}
		f.serve(capacityConfig(map[string]core.TargetTemplate{
			"alice": core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "alice@build"}},
		}))
		refreshProbeTargets(f.state, f.probes, f.readings, nil)
		requireHeld(t, "build", connections[alice], true)
		if view, known := targets.View("build", connections[bob]); known {
			t.Errorf("the removed entry's reading and hold stayed: %+v", view)
		}
	})
	t.Run("a late answer does not bring it back", func(t *testing.T) {
		isolateTestStore(t)
		synctest.Test(t, func(t *testing.T) {
			f := newSSHStorageFixture(t)
			release := make(chan struct{})
			answer := f.run
			f.run = func(ctx context.Context, command *core.CommandSpec) (core.CommandOutput, error) {
				if strings.Contains(strings.Join(command.Args, " "), "df -Pk") {
					select {
					case <-release:
					case <-ctx.Done():
						return core.CommandOutput{}, ctx.Err()
					}
				}
				return answer(ctx, command)
			}
			f.publish(0, sshStorageTarget(true, ".cache/mjolnir"))
			f.at(5)
			// The plan no longer has the host while its probe is still out.
			generation := uint64(1)
			publishProbePlan(f.targets, nil, &generation)
			synctest.Wait()
			close(release)
			synctest.Wait()
			f.at(300)
			if view, known := targets.View(sshStorageHost, sshStorageConnection); known {
				t.Errorf("an answer for a retired entry was recorded: %+v", view)
			}
		})
	})
}

// This machine and an SSH host named `local` share the board host `local`,
// told apart by connection. Neither's poll deletes the other's reading or
// hold, and a write through the SSH host before it has been measured does not
// read or attach to this machine's entry.
func TestThisMachineAndAnSSHHostNamedLocalKeepSeparateBoardEntries(t *testing.T) {
	const local, remote = core.LocalCapacityHostID, "ssh:build@local"
	config := func() core.Config {
		return capacityConfig(map[string]core.TargetTemplate{
			"here":  core.TargetTemplateLocalBare{},
			"build": core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "build@local"}},
		})
	}
	for _, order := range [][]string{{local, remote}, {remote, local}} {
		t.Run(order[0], func(t *testing.T) {
			isolateTestStore(t)
			f := newCapacityConfigFixture(t, config(), nil)
			connections := map[string]string{local: "", remote: f.connectionOf(remote)}
			for _, id := range order {
				f.report(id, 100, boardSample(core.LocalStorageHost, connections[id], 40<<30))
			}
			for _, id := range []string{local, remote} {
				targets.ObserveNoSpaceAt(core.LocalStorageHost, connections[id], nil, "No space left on device", 110)
			}
			for _, id := range order {
				f.report(id, 112, boardSample(core.LocalStorageHost, connections[id], 40<<30))
				for _, other := range []string{local, remote} {
					requireHeld(t, core.LocalStorageHost, connections[other], true)
				}
			}
		})
	}
	t.Run("a write before the SSH host is measured", func(t *testing.T) {
		isolateTestStore(t)
		f := newCapacityConfigFixture(t, config(), nil)
		f.report(local, 100, boardSample(core.LocalStorageHost, "", 0))
		connection := f.connectionOf(remote)
		locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &f.entryOf(remote).StorageProbes[0].SSHSession.Target}
		if err := targets.EnsureRoom(locator, "/tmp/x", 0, "write"); err != nil {
			t.Errorf("the SSH host was judged by this machine's full disk: %v", err)
		}
		targets.ObserveNoSpaceAt(core.LocalStorageHost, connection, nil, "No space left on device", 110)
		requireHeld(t, core.LocalStorageHost, connection, true)
		requireHeld(t, core.LocalStorageHost, "", false)
		if !slices.Contains(storageKeys(), targets.StorageKey{Host: core.LocalStorageHost, Connection: connection}) {
			t.Error("the failed write did not create the SSH host's own entry")
		}
	})
}

func storageKeys() []targets.StorageKey {
	var keys []targets.StorageKey
	for _, view := range targets.Views() {
		keys = append(keys, targets.StorageKey{Host: view.Host, Connection: view.Connection})
	}
	return keys
}

// An AWS fleet whose last instance terminated plans no probes, so the
// terminated instance's reading and hold leave the board. A fleet whose plan
// failed (ProbeError) cannot measure the instance either, so they leave too:
// the capacity entry reports the failure.
func TestAnAWSFleetWithNoInstancesLeftRetiresItsBoardEntries(t *testing.T) {
	const host, connection = "ip-10-0-0-7", "instance"
	failed := "a live instance has no address yet"
	for _, tc := range []struct {
		name       string
		probeError *string
	}{{"no instances left", nil}, {"plan failed", &failed}} {
		t.Run(tc.name, func(t *testing.T) {
			isolateTestStore(t)
			fleet := core.DeploymentCapacityTarget{ID: "aws:fleet", Kind: core.DeploymentCapacityKindAwsFleet}
			targets.PublishStoragePlan([]targets.StorageKey{{Host: host, Connection: connection}})
			targets.RecordSamples([]core.HostStorageSample{boardSample(host, connection, 40<<30)}, 100)
			targets.ObserveNoSpaceAt(host, connection, nil, "No space left on device", 110)
			fleet.ProbeError = tc.probeError
			plan := storagePlanOf([]core.DeploymentCapacityTarget{fleet})
			if len(plan) != 0 {
				t.Fatalf("plan of the fleet = %+v", plan)
			}
			targets.PublishStoragePlan(plan)
			if view, known := targets.View(host, connection); known {
				t.Errorf("terminated instance's board entry stayed: %+v", view)
			}
		})
	}
}

// A full quota is one login's: each login that runs out on a shared mount is
// announced, naming its targets. A disk with no room left is every login's,
// announced once for the host.
func TestAFullQuotaIsAnnouncedForEachLoginAndAFullDiskOnceForTheHost(t *testing.T) {
	isolateTestStore(t)
	const a, b = "ssh:alice@build", "ssh:bob@build"
	f := newCapacityConfigFixture(t, capacityConfig(map[string]core.TargetTemplate{
		"target-a": core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "alice@build"}},
		"target-b": core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "bob@build"}},
	}), nil)
	connections := map[string]string{a: f.connectionOf(a), b: f.connectionOf(b)}
	readings := capacityReadings{}
	for _, id := range []string{a, b} {
		readings[id] = capacityReadingWith(f.entryOf(id), core.DeploymentCapacityUsage{MachineFingerprint: strings.Repeat("a", 64)})
	}
	f.readings.SendReplace(readings)
	home := func(connection string, quota bool) core.HostStorageSample {
		return core.HostStorageSample{Host: "build", Connection: connection, Filesystems: []core.FilesystemSpace{
			{Mount: "/home", AvailableBytes: 0, TotalBytes: 100 << 30, Paths: []string{"/home"}, QuotaLimited: quota},
		}}
	}
	announced := map[string]struct{}{}
	notices := func() []string {
		return slices.DeleteFunc(noticeTextsIn(f.state, l10n.For("en")), func(text string) bool {
			return !strings.HasPrefix(text, "Disk full")
		})
	}
	targets.RecordSamples([]core.HostStorageSample{home(connections[a], true)}, 100)
	announceFullHosts(f.state, announced)
	targets.RecordSamples([]core.HostStorageSample{home(connections[b], true)}, 200)
	announceFullHosts(f.state, announced)
	got := notices()
	if len(got) != 2 || !strings.Contains(got[0], "target-a: ") || !strings.Contains(got[1], "target-b: ") {
		t.Fatalf("quota notices = %q, want one naming target-a, then one naming target-b", got)
	}
	french := strings.Join(noticeTextsIn(f.state, l10n.For("fr")), "\n")
	for _, target := range []string{"target-a", "target-b"} {
		if !strings.Contains(french, "Disque plein : "+target+" : build dispose de 0 B d'espace libre sur /home dans la limite de son quota de disque") {
			t.Errorf("missing localized quota notice for %s in %q", target, french)
		}
	}
	for _, text := range got {
		for _, connection := range connections {
			if strings.Contains(text, connection) {
				t.Errorf("notice %q shows the connection digest", text)
			}
		}
	}

	targets.RecordSamples([]core.HostStorageSample{home(connections[a], false), home(connections[b], false)}, 300)
	announceFullHosts(f.state, announced)
	if got := notices()[2:]; len(got) != 1 || strings.Contains(got[0], "target-") {
		t.Errorf("full shared disk notices = %q, want one for the host", got)
	}

	f.readings.SendReplace(capacityReadings{a: readings[a], b: capacityReadingWith(f.entryOf(b), core.DeploymentCapacityUsage{MachineFingerprint: strings.Repeat("b", 64)})})
	announceFullHosts(f.state, announced)
	if got := notices()[2:]; len(got) != 2 {
		t.Errorf("full disk notices = %q, want one per machine", got)
	}
}

// setLiveSessions replaces the live sessions the fixture's runtime has, as
// sessions starting and ending do. Their IDs start with "live-".
func (f *capacityConfigFixture) setLiveSessions(sessions ...core.SessionRecord) {
	f.t.Helper()
	withOwner(f.state, func(owner *runtimeStateOwner) struct{} {
		state := &owner.controller().State
		for _, id := range slices.Collect(state.Sessions.Keys()) {
			if strings.HasPrefix(id, "live-") {
				state.Sessions.Remove(id)
				state.EnvironmentOwners.Remove(id)
			}
		}
		for _, session := range sessions {
			state.Sessions.Insert(session.ID, session)
			state.EnvironmentOwners.Insert(session.ID, session.ID)
		}
		owner.indexes = recordIndexesBootstrap(state)
		return struct{}{}
	})
}

// replan is the capacity service publishing the plan its configuration and
// live sessions now give.
func (f *capacityConfigFixture) replan() {
	f.t.Helper()
	refreshProbeTargets(f.state, f.probes, f.readings, nil)
}

// locatorOf is the locator of a write through the connection of probe.
func locatorOf(kind core.TargetsTargetLocatorKind, probe *core.CommandSpec) *core.TargetsTargetLocator {
	return &core.TargetsTargetLocator{Kind: kind, SSH: &probe.SSHSession.Target}
}

// writeBlock is what keeps a write through locator from starting: a refused
// write, a full filesystem a worker restart would wait on, or a full
// filesystem the session's published views show. Empty when none does.
func writeBlock(host, connection string, locator *core.TargetsTargetLocator) []string {
	const path = "/tmp/x"
	var blocks []string
	if err := targets.EnsureRoom(locator, path, 0, "write"); err != nil {
		blocks = append(blocks, "EnsureRoom refuses: "+err.Error())
	}
	if problem, full := targets.FullProblem(host, connection, []string{path}); full {
		blocks = append(blocks, "FullProblem: "+problem)
	}
	paths := core.SessionStoragePaths{Host: host, Connection: connection, WorkerRoot: "/tmp/worker"}
	if _, _, waits := targets.WorkerRestartProblem(&paths); waits {
		blocks = append(blocks, "WorkerRestartProblem waits")
	}
	if problem, full := paths.ProblemIn(targets.Views()); full {
		blocks = append(blocks, "ProblemIn: "+problem)
	}
	return blocks
}

func requireBlocked(t *testing.T, host, connection string, locator *core.TargetsTargetLocator, when string) {
	t.Helper()
	if len(writeBlock(host, connection, locator)) == 0 {
		t.Fatalf("%s: writes through (%s, %.8s...) are not blocked", when, host, connection)
	}
}

func requireNotBlocked(t *testing.T, host, connection string, locator *core.TargetsTargetLocator, when string) {
	t.Helper()
	if blocks := writeBlock(host, connection, locator); len(blocks) != 0 {
		t.Errorf("%s: writes through (%s, %.8s...) are still blocked: %s", when, host, connection, strings.Join(blocks, "; "))
	}
}

// fullThenHeld is the two ways a connection's disk is known to be unusable: a
// reading with no room left, and a failed write the board has held since.
var fullThenHeld = []struct {
	name   string
	record func(host, connection string)
}{
	{"a full reading", func(host, connection string) {
		targets.RecordSamples([]core.HostStorageSample{boardSample(host, connection, 0)}, 100)
	}},
	{"an unattributed hold", func(host, connection string) {
		targets.RecordSamples([]core.HostStorageSample{boardSample(host, connection, 40<<30)}, 100)
		targets.ObserveNoSpaceAt(host, connection, nil, "No space left on device", 110)
	}},
}

func liveOnSSH(id, targetID, host string) core.SessionRecord {
	return liveSessionOn(id, targetID, core.TargetLocatorSshBare{Host: host, Workspace: "/srv/ws/" + id}, "")
}

func TestChangedSSHPortDoesNotInheritAFullDiskBeforeReplan(t *testing.T) {
	isolateTestStore(t)
	config := func(port string) core.Config {
		return capacityConfig(map[string]core.TargetTemplate{
			"build": core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "gateway", ExtraArgs: []string{"-p", port}}},
		})
	}
	f := newCapacityConfigFixture(t, config("2222"), nil)
	const entry = "ssh:gateway"
	old := f.connectionOf(entry)
	f.report(entry, 100, boardSample("gateway", old, 0))

	// This session resolves its connection from the current template.
	session := liveOnSSH("live-build", "build", "gateway")
	f.setLiveSessions(session)
	f.serve(config("2223"))
	current := f.state.activeControllerProjection()
	paths, err := current.State.SessionStorage(&session, &current.Config)
	if err != nil {
		t.Fatal(err)
	}
	locator, err := targets.BackendLocator(session.Target, &session, &current.Config)
	if err != nil {
		t.Fatal(err)
	}
	probe := &f.entryOf(entry).StorageProbes[0]
	requireBlocked(t, "gateway", old, locatorOf(core.TargetsTargetLocatorSshBare, probe), "old port before replan")
	if problem, full := paths.ProblemIn(targets.Views()); full {
		t.Errorf("session on new port: %s", problem)
	}
	requireNotBlocked(t, paths.Host, paths.Connection, &locator, "new port before replan")
}

// A host whose configured target was removed while a live session still
// writes to it, and whose session's connection no longer resolves, has no
// probe in the plan (a ProbeError). Its last reading and holds describe a
// disk nothing measures now and must not keep refusing its writes.
func TestAFullReadingOfAHostWhoseProbePlanFailedDoesNotBlockWrites(t *testing.T) {
	const entry = "ssh:build"
	for _, tc := range fullThenHeld {
		t.Run(tc.name, func(t *testing.T) {
			isolateTestStore(t)
			f := newCapacityConfigFixture(t, capacityConfig(map[string]core.TargetTemplate{
				"build": core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "build"}},
			}), nil)
			f.setLiveSessions(liveOnSSH("live-a", "build", "build"))
			f.replan()
			probe := &f.entryOf(entry).StorageProbes[0]
			connection := f.connectionOf(entry)
			locator := locatorOf(core.TargetsTargetLocatorSshBare, probe)
			tc.record("build", connection)
			requireBlocked(t, "build", connection, locator, "measured")

			f.serve(capacityConfig(map[string]core.TargetTemplate{
				"other": core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "other"}},
			}))
			f.replan()
			if f.entryOf(entry).ProbeError == nil {
				t.Fatalf("the removed target's host has no ProbeError: %s", summary(f.probes.Borrow().targets))
			}
			requireNotBlocked(t, "build", connection, locator, "after its connection stopped resolving")
		})
	}
}

// One instance of an EC2 fleet terminates and another one's locator fails, so
// the fleet's plan fails. The terminated instance's reading and holds must not
// keep refusing writes through its key, while the instance that is still
// measured keeps its own.
func TestATerminatedInstanceOfAFleetWhosePlanFailedDoesNotBlockWrites(t *testing.T) {
	const entry = "aws:fleet"
	recorded := core.TargetRuntimeSettingsFromTemplate(ec2Template)
	onInstance := func(id, instance string, address *string) core.SessionRecord {
		session := liveSessionOn(id, "fleet", core.TargetLocatorAwsEc2{InstanceID: instance, Address: address}, "")
		session.TargetRuntime = &recorded
		return session
	}
	addressA, addressB := "10.0.0.5", "10.0.0.6"
	for _, tc := range fullThenHeld {
		t.Run(tc.name, func(t *testing.T) {
			isolateTestStore(t)
			f := newCapacityConfigFixture(t, capacityConfig(map[string]core.TargetTemplate{"fleet": ec2Template}), nil)
			f.setLiveSessions(onInstance("live-session-a", "i-0123456789abcdef0", &addressA), onInstance("live-session-b", "i-0123456789abcdef1", &addressB))
			f.replan()
			probes := f.entryOf(entry).StorageProbes
			if len(probes) != 2 {
				t.Fatalf("the fleet has %d probes, want one for each instance: %s (error %s)", len(probes), summary(f.probes.Borrow().targets), ptrText(f.entryOf(entry).ProbeError))
			}
			a, b := &probes[0], &probes[1]
			hostA, hostB := probeStorageHost(a), probeStorageHost(b)
			locatorA, locatorB := locatorOf(core.TargetsTargetLocatorAwsEc2, a), locatorOf(core.TargetsTargetLocatorAwsEc2, b)
			tc.record(hostA, a.StorageConnection())
			tc.record(hostB, b.StorageConnection())
			requireBlocked(t, hostB, b.StorageConnection(), locatorB, "instance B measured")

			// B terminated; the session on a third instance has no address
			// yet, so the fleet cannot say what it measures.
			f.setLiveSessions(onInstance("live-session-a", "i-0123456789abcdef0", &addressA), onInstance("live-session-c", "i-0123456789abcdef2", nil))
			f.replan()
			fleet := f.entryOf(entry)
			if fleet.ProbeError == nil || len(fleet.Probes) != 1 || len(fleet.StorageProbes) != 1 {
				t.Fatalf("the fleet's plan did not fail with only instance A probed: %s", summary(f.probes.Borrow().targets))
			}
			requireNotBlocked(t, hostB, b.StorageConnection(), locatorB, "after instance B terminated")
			requireBlocked(t, hostA, a.StorageConnection(), locatorA, "instance A, still measured")
		})
	}
}

// A failed write or reading through a connection the published plan does not
// list, or for this machine when no capacity entry measures it, must not block
// writes: no measurement would ever clear it, and the plan may not change.
func TestAHoldThroughAConnectionNoProbeListsDoesNotBlockWrites(t *testing.T) {
	t.Run("an SSH host's other connection", func(t *testing.T) {
		isolateTestStore(t)
		f := newCapacityConfigFixture(t, capacityConfig(map[string]core.TargetTemplate{
			"build": core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "build"}},
		}), nil)
		listed := f.connectionOf("ssh:build")
		other := core.SshTarget{Destination: "build", SSHArgs: []string{"-i", "/keys/other"}}
		connection := core.StorageConnectionOf(&other)
		if connection == listed {
			t.Fatal("the other connection is the listed one")
		}
		locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &other}
		f.report("ssh:build", 100, boardSample("build", listed, 40<<30))
		targets.ObserveNoSpaceAt("build", connection, nil, "No space left on device", 110)
		f.replan()
		requireNotBlocked(t, "build", connection, locator, "after the same plan was published again")
	})
	t.Run("this machine with no local entry in the plan", func(t *testing.T) {
		for _, tc := range fullThenHeld {
			t.Run(tc.name, func(t *testing.T) {
				isolateTestStore(t)
				f := newCapacityConfigFixture(t, capacityConfig(map[string]core.TargetTemplate{
					"build": core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "build"}},
				}), nil)
				for _, target := range f.probes.Borrow().targets {
					if target.Local {
						t.Fatalf("the plan has a local entry: %s", summary(f.probes.Borrow().targets))
					}
				}
				locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare}
				tc.record(core.LocalStorageHost, "")
				f.replan()
				requireNotBlocked(t, core.LocalStorageHost, "", locator, "no probe measures this machine")
			})
		}
	})
}

// Control: an SSH host called `local` and this machine share the board host
// `local`. One leaving the plan, or its probe plan failing, must not stop the
// other's measured full disk from refusing writes.
func TestAnSSHHostNamedLocalLeavingThePlanDoesNotFreeThisMachinesFullDisk(t *testing.T) {
	const local, remote = core.LocalCapacityHostID, "ssh:build@local"
	config := func(templates ...string) core.Config {
		all := map[string]core.TargetTemplate{
			"here":  core.TargetTemplateLocalBare{},
			"build": core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "build@local"}},
		}
		kept := map[string]core.TargetTemplate{}
		for _, name := range templates {
			kept[name] = all[name]
		}
		return capacityConfig(kept)
	}
	setup := func(t *testing.T) (f *capacityConfigFixture, remoteLocator, localLocator *core.TargetsTargetLocator, connection string) {
		isolateTestStore(t)
		f = newCapacityConfigFixture(t, config("here", "build"), nil)
		f.setLiveSessions(liveOnSSH("live-a", "build", "build@local"))
		f.replan()
		connection = f.connectionOf(remote)
		remoteLocator = locatorOf(core.TargetsTargetLocatorSshBare, &f.entryOf(remote).StorageProbes[0])
		localLocator = &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare}
		f.report(local, 100, boardSample(core.LocalStorageHost, "", 0))
		f.report(remote, 100, boardSample(core.LocalStorageHost, connection, 0))
		requireBlocked(t, core.LocalStorageHost, "", localLocator, "this machine measured")
		requireBlocked(t, core.LocalStorageHost, connection, remoteLocator, "the SSH host measured")
		return f, remoteLocator, localLocator, connection
	}
	t.Run("the SSH host's plan fails", func(t *testing.T) {
		f, _, localLocator, _ := setup(t)
		// The target is gone and the live session's connection does not resolve.
		f.serve(config("here"))
		f.replan()
		if f.entryOf("ssh:local").ProbeError == nil {
			t.Fatalf("the SSH host's plan did not fail: %s", summary(f.probes.Borrow().targets))
		}
		requireBlocked(t, core.LocalStorageHost, "", localLocator, "after the SSH host's plan failed")
	})
	t.Run("the SSH host is removed", func(t *testing.T) {
		f, _, localLocator, _ := setup(t)
		f.setLiveSessions()
		f.serve(config("here"))
		f.replan()
		requireBlocked(t, core.LocalStorageHost, "", localLocator, "after the SSH host left the plan")
	})
	t.Run("this machine leaves the plan", func(t *testing.T) {
		f, remoteLocator, _, connection := setup(t)
		f.serve(config("build"))
		f.replan()
		for _, target := range f.probes.Borrow().targets {
			if target.Local {
				t.Fatalf("this machine is still in the plan: %s", summary(f.probes.Borrow().targets))
			}
		}
		requireBlocked(t, core.LocalStorageHost, connection, remoteLocator, "after this machine left the plan")
	})
}

func ptrText(text *string) string {
	if text == nil {
		return "none"
	}
	return *text
}

// #3291: publishing the probe plan discarded Windows SSH full-disk holds.
func TestWindowsSSHStoragePlanKeepsFullDiskHolds(t *testing.T) {
	isolateTestStore(t)
	configured := core.SshConnection{Host: "configured.test", Os: core.SshHostOsWindows}
	retained := core.SshConnection{Host: "retained.test", Os: core.SshHostOsWindows}
	config := capacityConfig(map[string]core.TargetTemplate{"win": core.TargetTemplateSshBare{SSH: configured}})
	records := core.NewStateState()
	session := liveSessionOn("live", "removed", core.TargetLocatorSshBare{Host: retained.Host, Workspace: `C:\work\live`}, "")
	runtime := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateSshBare{SSH: retained})
	session.TargetRuntime = &runtime
	records.Sessions.Insert(session.ID, session)
	records.EnvironmentOwners.Insert(session.ID, session.ID)
	state := testRuntimeStateWith(t, controller.Controller{Config: config, State: records})
	probes, _ := async.NewWatch(capacityProbeSet{})
	readings, _ := async.NewWatch(capacityReadings{})

	for _, ssh := range []core.SshConnection{configured, retained} {
		t.Run(ssh.Host, func(t *testing.T) {
			route := core.SshTargetFromSshConnection(&ssh)
			connection := core.StorageConnectionOf(&route)
			host := core.StorageHostOfDestination(&route.Destination)
			targets.ObserveNoSpaceAt(host, connection, nil, "No space left on device", 110)
			requireHeld(t, host, connection, true)
			refreshProbeTargets(state, probes, readings, nil)
			requireHeld(t, host, connection, true)
			plan := probes.Borrow().targets
			index := slices.IndexFunc(plan, func(entry core.DeploymentCapacityTarget) bool {
				return len(entry.StorageProbes) == 1 && entry.StorageProbes[0].StorageConnection() == connection
			})
			if index < 0 {
				t.Fatalf("missing dedicated storage probe for %s in %s", host, summary(plan))
			}
			entry := plan[index]
			if len(entry.Probes) != 1 || !entry.Probes[0].IsWindowsCommand() || entry.Probes[0].StorageConnection() != connection {
				t.Fatalf("missing Windows capacity probe on %s", host)
			}
			report := func(at, free uint64, want core.StorageCondition) {
				t.Helper()
				sample := core.HostStorageSample{Host: host, Connection: connection, Filesystems: []core.FilesystemSpace{
					{Mount: `C:\`, Paths: []string{`C:\work`}, TotalBytes: 100 << 30, AvailableBytes: free},
				}}
				recordCapacityUpdate(readings, &capacityPollUpdate{target: entry, Storage: []core.HostStorageSample{sample}, StorageSampledAtEpochSeconds: at})
				view, _ := targets.View(host, connection)
				var state core.TargetCapacityState
				state.Apply(nil, nil, at, 1) // The host has no published helper yet.
				row := core.NewHostCapacityRow(&entry, &state, []core.TargetStorageView{view})
				if row.HasReading || row.OnDemand || len(row.Filesystems) != 1 || row.Filesystems[0].Condition != want {
					t.Fatalf("at %d got %+v, want storage alone with condition %s", at, row, want)
				}
			}
			report(100, 40<<30, core.StorageConditionFull)
			requireHeld(t, host, connection, true)
			report(130, core.WriteReserveBytes-1, core.StorageConditionFull)
			requireHeld(t, host, connection, false)
			report(140, 2<<30, core.StorageConditionLow)
			report(150, 40<<30, core.StorageConditionOk)
		})
	}
}
