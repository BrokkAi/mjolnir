package daemon

import (
	"context"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/BrokkAi/mjolnir/go/internal/core"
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

// An AWS fleet whose last instance terminated plans no probes, and that is a
// complete answer: the terminated instance's reading and hold leave the board.
// A fleet whose plan failed (ProbeError) keeps them.
func TestAnAWSFleetWithNoInstancesLeftRetiresItsBoardEntries(t *testing.T) {
	const host, connection = "ip-10-0-0-7", "instance"
	failed := "a live instance has no address yet"
	for _, tc := range []struct {
		name       string
		probeError *string
		kept       bool
	}{{"no instances left", nil, false}, {"plan failed", &failed, true}} {
		t.Run(tc.name, func(t *testing.T) {
			isolateTestStore(t)
			fleet := core.DeploymentCapacityTarget{ID: "aws:fleet", Kind: core.DeploymentCapacityKindAwsFleet}
			targets.RecordSamples([]core.HostStorageSample{boardSample(host, connection, 40<<30)}, 100)
			targets.ObserveNoSpaceAt(host, connection, nil, "No space left on device", 110)
			targets.PublishStoragePlan([]targets.StoragePlanEntry{{ID: fleet.ID, Keys: []targets.StorageKey{{Host: host, Connection: connection}}, Known: true}})
			fleet.ProbeError = tc.probeError
			plan := storagePlanOf([]core.DeploymentCapacityTarget{fleet})
			if len(plan) != 1 || len(plan[0].Keys) != 0 || plan[0].Known != (tc.probeError == nil) {
				t.Fatalf("plan of the fleet = %+v", plan)
			}
			targets.PublishStoragePlan(plan)
			if _, known := targets.View(host, connection); known != tc.kept {
				t.Errorf("terminated instance's board entry known=%t, want %t", known, tc.kept)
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
	home := func(connection string, quota bool) core.HostStorageSample {
		return core.HostStorageSample{Host: "build", Connection: connection, Filesystems: []core.FilesystemSpace{
			{Mount: "/home", AvailableBytes: 0, TotalBytes: 100 << 30, Paths: []string{"/home"}, QuotaLimited: quota},
		}}
	}
	announced := map[string]struct{}{}
	notices := func() []string {
		t.Helper()
		guard := f.state.notices.Lock()
		defer f.state.notices.Unlock()
		texts := []string{}
		for _, entry := range *guard {
			if strings.HasPrefix(entry.notice.Text, "Disk full") {
				texts = append(texts, entry.notice.Text)
			}
		}
		return texts
	}
	targets.RecordSamples([]core.HostStorageSample{home(connections[a], true)}, 100)
	announceFullHosts(f.state, announced)
	targets.RecordSamples([]core.HostStorageSample{home(connections[b], true)}, 200)
	announceFullHosts(f.state, announced)
	got := notices()
	if len(got) != 2 || !strings.Contains(got[0], "target-a: ") || !strings.Contains(got[1], "target-b: ") {
		t.Fatalf("quota notices = %q, want one naming target-a, then one naming target-b", got)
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
}
