package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// capacityConfigFixture is a runtime whose capacity feed the test publishes by
// hand, so it can hold the moment when the feed has not caught up with a new
// configuration.
type capacityConfigFixture struct {
	t        *testing.T
	state    *RuntimeState
	probes   *async.WatchSender[capacityProbeSet]
	readings *async.WatchSender[capacityReadings]
	refresh  *async.WatchReceiver[uint64]
}

func sshPodman(connection core.SshConnection) core.TargetTemplate {
	return core.TargetTemplateSshPodman{SSH: connection, ContainerTemplate: core.ContainerTemplate{Image: "unused-test-image"}}
}

func capacityConfig(templates map[string]core.TargetTemplate) core.Config {
	config := core.DefaultConfig()
	config.Targets = templates
	return config
}

// newCapacityConfigFixture is a runtime that serves config, with a feed that
// has caught up with it and a reading of cores[id] cores and GiB per host.
func newCapacityConfigFixture(t *testing.T, config core.Config, cores map[string]uint64) *capacityConfigFixture {
	t.Helper()
	parent := apiParentRecord("parent", "codex")
	policy := *parent.Subagents
	policy.Orchestrators = true
	parent.Subagents = &policy
	records := core.NewStateState()
	records.Sessions.Insert(parent.ID, parent)
	records.EnvironmentOwners.Insert(parent.ID, parent.ID)
	state := testRuntimeStateWith(t, controller.Controller{Config: config, State: records})
	probes, _ := async.NewWatch(capacityProbeSet{})
	readings, states := async.NewWatch(capacityReadings{})
	refresh, requests := async.NewWatch(uint64(0))
	if !state.capacity.Set(capacityFeed{targets: probes.Subscribe(), states: states, refresh: refresh}) {
		t.Fatal("the capacity feed was already set")
	}
	fixture := &capacityConfigFixture{t: t, state: state, probes: probes, readings: readings, refresh: requests}
	refreshProbeTargets(state, probes, readings, nil)
	taken := capacityReadings{}
	for _, target := range probes.Borrow().targets {
		if count, sampled := cores[target.ID]; sampled {
			taken[target.ID] = capacityReadingOf(target, count)
		}
	}
	readings.SendReplace(taken)
	return fixture
}

// capacityReadingOf is a sample of target with count cores and GiB of memory.
func capacityReadingOf(target core.DeploymentCapacityTarget, count uint64) capacityReading {
	return capacityReadingWith(target, core.DeploymentCapacityUsage{CPUPercent: ptrTo(uint8(1)), LogicalCores: count, MemoryTotalBytes: count << 30})
}

// capacityReadingWith is a sample of target that measured usage.
func capacityReadingWith(target core.DeploymentCapacityTarget, usage core.DeploymentCapacityUsage) capacityReading {
	reading := defaultCapacityReading()
	reading.source = target.StableIdentity
	reading.apply(target.Kind, async.Result[*core.DeploymentCapacityUsage]{Value: &usage}, 1_000, 0)
	return reading
}

// serve installs config the way a reload does. The feed still has the
// definitions of the configuration before it.
func (f *capacityConfigFixture) serve(config core.Config) {
	withOwner(f.state, func(owner *runtimeStateOwner) struct{} {
		owner.installConfig(config)
		return struct{}{}
	})
	f.state.publishRevision()
}

// published is every surface's answer for targetID: the host row that lists it
// with the row's cores, then the cores the web snapshot, Move preparation and
// list_targets show, "-" for unknown and "missing" for a target not offered.
func (f *capacityConfigFixture) published(targetID string) string {
	f.t.Helper()
	projection, err := f.state.runtimePublication()
	if err != nil {
		f.t.Fatal(err)
	}
	host := "none"
	if row := hostCapacityForTarget(&projection.Metadata, targetID); row != nil {
		host = row.Reading.ID + "[" + strings.Join(row.Reading.TargetIDs, " ") + "]"
		if row.Reading.HasReading {
			host += fmt.Sprintf(" row=%d", row.Reading.LogicalCores)
		}
	}
	served, err := f.state.HostCapacity(f.t.Context())
	if err != nil {
		f.t.Fatal(err)
	}
	var hosts []core.HostCapacityRow
	for _, row := range *projection.Metadata.HostCapacities.Get() {
		hosts = append(hosts, row.Reading)
	}
	if !reflect.DeepEqual(served, hosts) {
		f.t.Errorf("mj hosts shows %+v, the publication %+v", served, hosts)
	}
	limit := func(size *core.HostContainerSize) string {
		if size == nil {
			return "-"
		}
		return fmt.Sprint(size.Cpus)
	}

	// The web snapshot. Request validation reads these same two fields.
	views, err := f.state.browserViews(nil)
	if err != nil {
		f.t.Fatal(err)
	}
	web := "missing"
	for _, target := range views.Current.Targets {
		if target.ID == targetID {
			web = limit(target.ContainerHostLimits)
			if (target.ContainerCapacity == nil) != (target.ContainerHostLimits == nil) {
				f.t.Errorf("%s: the web limits and headroom disagree", targetID)
			}
		}
	}

	config := *projection.Metadata.Config.Get()
	move := "-"
	if machine, _ := f.state.containerHost(&config, targetID, nil); machine.reading.latest.Usage != nil {
		move = fmt.Sprint(machine.reading.latest.Usage.LogicalCores)
	}

	listing, err := listTargets(&projection, "parent", 1_000)
	if err != nil {
		f.t.Fatal(err)
	}
	encoded, err := json.Marshal(listing)
	if err != nil {
		f.t.Fatal(err)
	}
	var listed struct {
		Targets []struct {
			ID   string `json:"target_id"`
			Host struct {
				Cpus *uint64 `json:"total_cpus"`
			} `json:"host"`
		} `json:"targets"`
	}
	if err := json.Unmarshal(encoded, &listed); err != nil {
		f.t.Fatal(err)
	}
	tool := "missing"
	for _, target := range listed.Targets {
		if target.ID == targetID {
			tool = "-"
			if target.Host.Cpus != nil {
				tool = fmt.Sprint(*target.Host.Cpus)
			}
		}
	}
	return fmt.Sprintf("%s web=%s move=%s list=%s", host, web, move, tool)
}

// showsFilesystems is whether targetID's host row lists any filesystem.
func (f *capacityConfigFixture) showsFilesystems(targetID string) bool {
	f.t.Helper()
	projection, err := f.state.runtimePublication()
	if err != nil {
		f.t.Fatal(err)
	}
	row := hostCapacityForTarget(&projection.Metadata, targetID)
	return row != nil && len(row.Reading.Filesystems) > 0
}

func (f *capacityConfigFixture) expect(when string, want map[string]string) {
	f.t.Helper()
	for _, targetID := range sortedKeysOf(want) {
		if got := f.published(targetID); got != want[targetID] {
			f.t.Errorf("%s: %s\n got %s\nwant %s", when, targetID, got, want[targetID])
		}
	}
}

func sortedKeysOf(entries map[string]string) []string {
	keys := make([]string, 0, len(entries))
	for key := range entries {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

// Every surface reads capacity by target ID, so the published rows must group
// targets as the configuration published beside them does, before the feed has
// caught up with it.
func TestPublishedCapacityFollowsTheConfigurationPublishedWithIt(t *testing.T) {
	isolateTestStore(t)
	windows := core.SshConnection{Host: "win", Os: core.SshHostOsWindows}
	templates := func(mover core.TargetTemplate) map[string]core.TargetTemplate {
		return map[string]core.TargetTemplate{
			"mover":   mover,
			"sibling": sshPodman(core.SshConnection{Host: "old"}),
			"native":  sshPodman(core.SshConnection{Host: "new"}),
			"fleet":   core.TargetTemplateAwsEc2{},
			"windows": core.TargetTemplateSshBare{SSH: windows},
		}
	}
	fixture := newCapacityConfigFixture(t,
		capacityConfig(templates(sshPodman(core.SshConnection{Host: "old"}))),
		map[string]uint64{"ssh:old": 64, "ssh:new": 8, "aws:fleet": 5})
	unmoved := map[string]string{
		"fleet":   "aws:fleet[fleet] row=5 web=missing move=- list=missing",
		"windows": "ssh:win[windows] web=- move=- list=-",
	}
	fixture.expect("before the move", map[string]string{
		"mover":   "ssh:old[mover sibling] row=64 web=64 move=64 list=64",
		"sibling": "ssh:old[mover sibling] row=64 web=64 move=64 list=64",
		"native":  "ssh:new[native] row=8 web=8 move=8 list=8",
	})
	fixture.expect("before the move", unmoved)

	fixture.serve(capacityConfig(templates(sshPodman(core.SshConnection{Host: "new"}))))
	fixture.expect("moved to a known host", map[string]string{
		"mover":   "ssh:new[mover native] row=8 web=8 move=8 list=8",
		"sibling": "ssh:old[sibling] row=64 web=64 move=64 list=64",
		"native":  "ssh:new[mover native] row=8 web=8 move=8 list=8",
	})
	fixture.expect("moved to a known host", unmoved)

	fixture.serve(capacityConfig(templates(sshPodman(core.SshConnection{Host: "unread"}))))
	fixture.expect("moved to a host with no reading", map[string]string{
		"mover":   "ssh:unread[mover] web=- move=- list=-",
		"sibling": "ssh:old[sibling] row=64 web=64 move=64 list=64",
	})
	refreshProbeTargets(fixture.state, fixture.probes, fixture.readings, nil)
	fixture.expect("after the feed caught up", map[string]string{
		"mover":   "ssh:unread[mover] web=- move=- list=-",
		"sibling": "ssh:old[sibling] row=64 web=64 move=64 list=64",
	})
	fixture.expect("after the feed caught up", unmoved)
}

// The Move's source and its destination admission must name one host group, or
// a same-host Move loses the source's commitment while both containers exist.
func TestSameHostMoveChargesItsSourceBeforeTheFeedKnowsTheDestination(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	before := capacityConfig(map[string]core.TargetTemplate{"podman": sshPodman(core.SshConnection{Host: "shared"})})
	fixture := newCapacityConfigFixture(t, before, map[string]uint64{"ssh:shared": 64})
	followActiveTestStore(t, fixture.state)

	after := capacityConfig(map[string]core.TargetTemplate{
		"podman":      sshPodman(core.SshConnection{Host: "shared"}),
		"destination": sshPodman(core.SshConnection{Host: "shared"}),
	})
	if err := after.Save(); err != nil {
		t.Fatal(err)
	}
	fixture.serve(after)
	source := podmanSource("moving")
	source.Target = core.TargetLocatorSshPodman{Host: "shared", ContainerID: "container", WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
	withOwner(fixture.state, func(owner *runtimeStateOwner) struct{} {
		owner.editSessions(func(sessions *core.SnapshotMap[string, core.SessionRecord]) any {
			sessions.Insert(source.ID, source)
			return nil
		})
		return struct{}{}
	})
	capacity, admitted, err := fixture.state.reserveContainerCapacityForMove(t.Context(), &core.MoveSessionRequest{
		Preparation: core.MovePreparation{Selection: core.MoveSelection{SessionID: source.ID, TargetTemplateID: ptrTo("destination"), ResourceAllocation: container(2, 4<<30)}},
	})
	if err != nil || !admitted {
		t.Fatalf("admitted = %v, err = %v", admitted, err)
	}
	defer capacity.Drop()
	reservation := fixture.state.containerCapacityReservations()[source.ID]
	if reservation.placement.HostID != "ssh:shared" {
		t.Fatalf("reservation = %+v", reservation)
	}
	projection, err := fixture.state.runtimePublication()
	if err != nil {
		t.Fatal(err)
	}
	if got := (*projection.Metadata.ContainerCapacities.Get())["ssh:shared"].Capacity.Committed.Cpus; got != 8 {
		t.Fatalf("committed cpus = %d, want the source's 8", got)
	}
}

// A reservation counts on the host it was admitted to until it ends, whichever
// targets join, leave or move meanwhile (#2367).
func TestReservationsStayOnTheirHostWhileItsTargetsChange(t *testing.T) {
	isolateTestStore(t)
	on := func(hosts map[string]string) core.Config {
		templates := map[string]core.TargetTemplate{}
		for id, host := range hosts {
			templates[id] = sshPodman(core.SshConnection{Host: host})
		}
		return capacityConfig(templates)
	}
	initial := on(map[string]string{"launch": "a", "leaver": "a", "source": "b"})
	fixture := newCapacityConfigFixture(t, initial, map[string]uint64{"ssh:a": 64, "ssh:b": 32})
	source := podmanSource("moving")
	source.TargetTemplateID = "source"
	source.Target = core.TargetLocatorSshPodman{Host: "b", ContainerID: "container", WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
	source.ResourceAllocation = container(5, 5<<30)
	withOwner(fixture.state, func(owner *runtimeStateOwner) struct{} {
		owner.editSessions(func(sessions *core.SnapshotMap[string, core.SessionRecord]) any {
			sessions.Insert(source.ID, source)
			return nil
		})
		return struct{}{}
	})
	inputFor := func(config core.Config, targetID string) containerCapacityInput {
		t.Helper()
		input, ready, err := fixture.state.containerCapacityInput(t.Context(), &config, targetID)
		if err != nil || !ready {
			t.Fatalf("input for %s: ready = %v, err = %v", targetID, ready, err)
		}
		return input
	}
	allocation := container(9, 18<<30)
	input := inputFor(initial, "launch")
	lease := fixture.state.reserveContainerCapacity(t, source.ID, &input, allocation)
	committed := func() string {
		t.Helper()
		projection, err := fixture.state.runtimePublication()
		if err != nil {
			t.Fatal(err)
		}
		published := *projection.Metadata.ContainerCapacities.Get()
		return fmt.Sprintf("a=%d b=%d", published["ssh:a"].Capacity.Committed.Cpus, published["ssh:b"].Capacity.Committed.Cpus)
	}
	if got := committed(); got != "a=9 b=5" {
		t.Fatalf("before any change: %s", got)
	}
	for _, change := range []struct {
		name  string
		hosts map[string]string
		// holder is a target that a second holder of the launch may name.
		holder string
	}{
		{"a target joins each host", map[string]string{"launch": "a", "leaver": "a", "joiner": "a", "source": "b", "other": "b"}, "launch"},
		{"a target leaves its host", map[string]string{"launch": "a", "source": "b"}, "launch"},
		{"a target moves between the hosts", map[string]string{"launch": "a", "leaver": "b", "source": "b"}, "launch"},
		{"the launch's own target moves away", map[string]string{"launch": "b", "leaver": "a", "source": "b"}, "leaver"},
	} {
		config := on(change.hosts)
		fixture.serve(config)
		if got := committed(); got != "a=9 b=5" {
			t.Errorf("%s, before the feed caught up: %s", change.name, got)
		}
		refreshProbeTargets(fixture.state, fixture.probes, fixture.readings, nil)
		if got := committed(); got != "a=9 b=5" {
			t.Errorf("%s: %s", change.name, got)
		}
		input := inputFor(config, change.holder)
		joined, found, err := fixture.state.joinedContainerCapacityLease(source.ID, containerCapacityReservation{placement: core.ContainerPlacement{HostID: input.hostID}, allocation: allocation})
		if err != nil || !found {
			t.Fatalf("%s: joined = %v, err = %v", change.name, found, err)
		}
		joined.Drop()
		if change.holder != "launch" {
			moved := inputFor(config, "launch")
			if _, found, err := fixture.state.joinedContainerCapacityLease(source.ID, containerCapacityReservation{placement: core.ContainerPlacement{HostID: moved.hostID}, allocation: allocation}); err == nil {
				t.Errorf("%s: a launch on the new host joined the old host's reservation (%v)", change.name, found)
			}
		}
	}
	lease.Drop()
	if got := committed(); got != "a=0 b=5" {
		t.Errorf("after the reservation ended: %s", got)
	}
}

// A host keeps its capacity ID when its SSH routing or runtime changes. Its
// reading then describes another machine or another kind of memory (a Nitro
// host also reads the sandbox pool), so no
// surface may show it, before the feed catches up or after. A change that
// leaves both alone keeps the reading and its history.
func TestCapacityReadingsEndWithTheConnectionAndMemoryTheyMeasured(t *testing.T) {
	image := core.ContainerTemplate{Image: "unused-test-image"}
	cache := image
	cache.BuildCache = &core.TargetBuildCache{Directory: ptrTo("/mnt/cache")}
	at := func(user string, arguments ...string) core.SshConnection {
		connection := core.SshConnection{Host: "host", ExtraArgs: arguments}
		if user != "" {
			connection.User = &user
		}
		return connection
	}
	bare := core.TargetTemplateSshBare{SSH: at("")}
	podman := core.TargetTemplateSshPodman{SSH: at(""), ContainerTemplate: image}
	nitro := core.TargetTemplateSshNitro{SSH: at(""), ContainerTemplate: image}
	type layout struct {
		targets  map[string]core.TargetTemplate
		disabled []string
	}
	only := func(template core.TargetTemplate) layout {
		return layout{targets: map[string]core.TargetTemplate{"changed": template}}
	}
	beside := func(template, sibling core.TargetTemplate, disabled ...string) layout {
		return layout{targets: map[string]core.TargetTemplate{"changed": template, "sibling": sibling}, disabled: disabled}
	}
	for _, change := range []struct {
		name          string
		before, after layout
		kept          bool
	}{
		{"port", only(podman), only(sshPodman(at("", "-p", "2222"))), false},
		{"user", only(podman), only(sshPodman(at("other"))), false},
		{"port beside an unchanged sibling", beside(podman, podman), beside(sshPodman(at("", "-p", "2222")), podman), false},
		{"podman to nitro", only(podman), only(nitro), false},
		{"nitro to podman", only(nitro), only(podman), false},
		{"podman to nitro beside a bare sibling", beside(podman, bare), beside(nitro, bare), false},
		// The probe is the same: only how its reading is charged changes.
		{"bare sibling of nitro enabled", beside(nitro, bare, "sibling"), beside(nitro, bare), true},
		{"podman to docker", only(podman), only(core.TargetTemplateSshDocker{SSH: at(""), ContainerTemplate: image}), true},
		{"build cache path", only(podman), only(core.TargetTemplateSshPodman{SSH: at(""), ContainerTemplate: cache}), true},
	} {
		t.Run(change.name, func(t *testing.T) {
			isolateTestStore(t)
			configured := func(layout layout) core.Config {
				config := capacityConfig(layout.targets)
				config.DisabledTargets = map[string]struct{}{}
				for _, id := range layout.disabled {
					config.DisabledTargets[id] = struct{}{}
				}
				return config
			}
			fixture := newCapacityConfigFixture(t, configured(change.before), map[string]uint64{"ssh:host": 7})
			sample := targets.TestStorageSample("host", 20<<30, 30<<30)
			ssh := core.SshTargetFromSshConnection(&core.SshConnection{Host: "host"})
			sample.Connection = core.StorageConnectionOf(&ssh)
			targets.RecordSamples([]core.HostStorageSample{sample}, 1_000)
			if shown := fixture.published("changed"); !strings.HasSuffix(shown, "row=7 web=7 move=7 list=7") {
				t.Fatalf("before the change: %s", shown)
			}
			if !fixture.showsFilesystems("changed") {
				t.Fatal("the host row shows no filesystems before the change")
			}
			want := "web=- move=- list=-"
			if change.kept {
				want = "row=7 web=7 move=7 list=7"
			}
			fixture.serve(configured(change.after))
			if shown := fixture.published("changed"); !strings.HasSuffix(shown, "] "+want) {
				t.Errorf("before the feed caught up: %s, want %s", shown, want)
			}
			if fixture.showsFilesystems("changed") != change.kept {
				t.Errorf("before the feed caught up: filesystems shown = %v, want %v", !change.kept, change.kept)
			}
			refreshProbeTargets(fixture.state, fixture.probes, fixture.readings, nil)
			held, known := fixture.readings.Borrow()["ssh:host"]
			if _, sampled := held.summary(); known != change.kept || sampled != change.kept {
				t.Errorf("the feed keeps the reading: %v, its history: %v, want %v", known, sampled, change.kept)
			}
			if shown := fixture.published("changed"); !strings.HasSuffix(shown, "] "+want) {
				t.Errorf("after the feed caught up: %s, want %s", shown, want)
			}
			if fixture.showsFilesystems("changed") != change.kept {
				t.Errorf("after the feed caught up: filesystems shown = %v, want %v", !change.kept, change.kept)
			}
		})
	}
}

// A host that runs Nitro sandboxes and other containers has two budgets: the
// pool for its sandboxes and physical memory less the reserve for the rest,
// and a sandbox must fit both because the pool is carved out of RAM. Each
// budget is published beside the targets that draw on it, and every surface
// finds a target's budget by its ID. A Nitro host whose only other target is
// disabled has the pool alone. Whichever login and target names the host has,
// admission, resize, Move limits and the web snapshot must agree.
func TestAHostOfNitroSandboxesAndOtherContainersAdmitsAndPublishesEachBudgetBesideItsTargets(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	const gib = 1 << 30
	for _, layout := range []struct {
		name                          string
		nitroID, podmanID, podmanUser string
		poolOnly                      bool
	}{
		{name: "one login", nitroID: "a-nitro", podmanID: "b-podman", podmanUser: "alice"},
		{name: "two logins", nitroID: "a-nitro", podmanID: "b-podman", podmanUser: "bob"},
		{name: "two logins named the other way round", nitroID: "b-nitro", podmanID: "a-podman", podmanUser: "bob"},
		{name: "a disabled sibling takes no memory", nitroID: "a-nitro", podmanID: "b-podman", podmanUser: "bob", poolOnly: true},
	} {
		t.Run(layout.name, func(t *testing.T) {
			connection := func(user string) core.SshConnection {
				return core.SshConnection{Host: "shared", User: &user}
			}
			enforced := true
			template := core.ContainerTemplate{Image: "unused-test-image", MemoryHardLimit: &enforced}
			config := capacityConfig(map[string]core.TargetTemplate{
				layout.nitroID:  core.TargetTemplateSshNitro{SSH: connection("alice"), ContainerTemplate: template},
				layout.podmanID: core.TargetTemplateSshPodman{SSH: connection(layout.podmanUser), ContainerTemplate: template},
			})
			if layout.poolOnly {
				config.DisabledTargets = map[string]struct{}{layout.podmanID: {}}
			}
			if err := config.Save(); err != nil {
				t.Fatal(err)
			}
			fixture := newCapacityConfigFixture(t, config, nil)
			followActiveTestStore(t, fixture.state)
			host, found := capacityHostOf(fixture.probes.Borrow().targets, layout.nitroID)
			if !found {
				t.Fatal("the host is not probed")
			}
			states := capacityReadings{}
			for _, route := range fixture.probes.Borrow().targets {
				usage := core.DeploymentCapacityUsage{MachineFingerprint: strings.Repeat("a", 64), CPUPercent: ptrTo(uint8(1)), LogicalCores: 16, MemoryTotalBytes: 64 * gib}
				if route.ID == host.ID {
					usage.MemoryTotalBytes, usage.MemoryPool = 8*gib, true
					usage.PhysicalMemory = &core.HostMemoryUsage{UsedBytes: 10 * gib, TotalBytes: 64 * gib}
				}
				states[route.ID] = capacityReadingWith(route, usage)
			}
			fixture.readings.SendReplace(states)
			physicalLess := core.ReservedContainerCapacity(core.HostContainerSize{MemoryBytes: 64 * gib}).MemoryBytes

			type budget struct {
				total, reserved, committed uint64
				targetIDs                  []string
			}
			published := func() map[string]budget {
				t.Helper()
				projection, err := fixture.state.runtimePublication()
				if err != nil {
					t.Fatal(err)
				}
				budgets := map[string]budget{}
				for key, entry := range *projection.Metadata.ContainerCapacities.Get() {
					budgets[key] = budget{entry.Capacity.Total.MemoryBytes, entry.Capacity.Reserved.MemoryBytes, entry.Capacity.Committed.MemoryBytes, entry.TargetIDs}
				}
				return budgets
			}
			wantTotals := func(nitro, other uint64) string {
				return fmt.Sprintf("nitro %d GiB, other %d GiB", nitro/gib, other/gib)
			}
			// What every surface says is the memory limit of each target.
			surfaces := func(targetID string) string {
				t.Helper()
				projection, err := fixture.state.runtimePublication()
				if err != nil {
					t.Fatal(err)
				}
				row := hostCapacityForTarget(&projection.Metadata, targetID)
				if row == nil {
					t.Fatalf("%s has no host row", targetID)
				}
				views, err := fixture.state.browserViews(nil)
				if err != nil {
					t.Fatal(err)
				}
				web := "missing"
				for _, target := range views.Current.Targets {
					if target.ID == targetID && target.ContainerHostLimits != nil {
						web = fmt.Sprint(target.ContainerHostLimits.MemoryBytes / gib)
					}
				}
				limits := fixture.state.moveHostLimits(t.Context(), projection.Metadata.Config.Get())
				move, err := limits(targetID)
				if err != nil {
					t.Fatal(err)
				}
				return fmt.Sprintf("row=%d web=%s move=%d", row.Reading.MemoryTotalBytes/gib, web, move.MemoryBytes/gib)
			}

			wantNitro, wantOther := "row=64 web=8 move=8", "row=64 web=64 move=64"
			if layout.poolOnly {
				wantNitro, wantOther = "row=8 web=8 move=8", "row=8 web=missing move=8"
			}
			for targetID, want := range map[string]string{layout.nitroID: wantNitro, layout.podmanID: wantOther} {
				if got := surfaces(targetID); got != want {
					t.Errorf("%s: %s, want %s", targetID, got, want)
				}
			}
			budgets := published()
			if layout.poolOnly {
				if len(budgets) != 1 || budgets["ssh:shared"].total != 8*gib || budgets["ssh:shared"].reserved != 0 {
					t.Fatalf("a pool alone is published as one budget with no reserve: %+v", budgets)
				}
			} else {
				nitro, other := budgets[nitroCapacityKey("ssh:shared")], budgets["ssh:shared"]
				if len(budgets) != 2 || nitro.total != 8*gib || nitro.reserved != 0 || other.total != 64*gib || other.reserved != physicalLess ||
					!slices.Equal(nitro.targetIDs, []string{layout.nitroID}) || !slices.Equal(other.targetIDs, []string{layout.podmanID}) {
					t.Fatalf("budgets = %+v, want %s with disjoint targets", budgets, wantTotals(8*gib, 64*gib))
				}
			}

			// A sandbox is refused against the pool, and says so.
			admit := func(targetID string, memoryGiB uint64) error {
				t.Helper()
				admission, err := fixture.state.admitContainerLaunch(t.Context(), containerLaunch{targetID: targetID, allocation: container(4, memoryGiB*gib)})
				if err == nil {
					admission.Drop()
				}
				return err
			}
			expectRefused := func(targetID string, memoryGiB uint64, reason string) {
				t.Helper()
				err := admit(targetID, memoryGiB)
				refusal, refused := core.RefusalOf(err)
				if !refused {
					t.Errorf("%s: a %d GiB container was not refused: %v", targetID, memoryGiB, err)
					return
				}
				if code, _ := refusal.Code(); code != "container-capacity-exceeded" || !strings.Contains(refusal.Message(), reason) {
					t.Errorf("%s: %d GiB refused with %q (%q), want a capacity refusal naming %q", targetID, memoryGiB, refusal.Message(), code, reason)
				}
			}
			expectAdmitted := func(targetID string, memoryGiB uint64) {
				t.Helper()
				if err := admit(targetID, memoryGiB); err != nil {
					t.Errorf("%s: a %d GiB container was refused: %v", targetID, memoryGiB, err)
				}
			}
			const poolReason, enforcedReason = "memory pool the host reserved at boot", "enforce RAM limits"
			expectRefused(layout.nitroID, 12, poolReason)
			expectAdmitted(layout.nitroID, 6)
			if !layout.poolOnly {
				expectAdmitted(layout.podmanID, 50)
				expectRefused(layout.podmanID, 52, enforcedReason)
			}

			// A running sandbox takes from the pool and, unless the pool is
			// the host's only budget, from physical memory too.
			sandbox := store.CheckpointTestSession("sandbox")
			sandbox.State = core.SessionStateRunning
			sandbox.TargetTemplateID = layout.nitroID
			sandbox.Target = core.TargetLocatorSshNitro{Host: "shared", ContainerID: "sandbox"}
			sandbox.ResourceAllocation = container(4, 6*gib)
			withOwner(fixture.state, func(owner *runtimeStateOwner) struct{} {
				owner.editSessions(func(sessions *core.SnapshotMap[string, core.SessionRecord]) any {
					sessions.Insert(sandbox.ID, sandbox)
					return nil
				})
				return struct{}{}
			})
			expectRefused(layout.nitroID, 6, poolReason)
			expectAdmitted(layout.nitroID, 2)
			if !layout.poolOnly {
				expectRefused(layout.podmanID, 46, enforcedReason)
				expectAdmitted(layout.podmanID, 45)
			}
			budgets = published()
			for key, entry := range budgets {
				if entry.committed != 6*gib {
					t.Errorf("%s: the 6 GiB sandbox commits %d GiB of it", key, entry.committed/gib)
				}
			}

			// Once the other containers leave less physical memory than the pool
			// has, the sandbox is held to that.
			if !layout.poolOnly {
				regular := store.CheckpointTestSession("regular")
				regular.State = core.SessionStateRunning
				regular.TargetTemplateID = layout.podmanID
				regular.Target = core.TargetLocatorSshPodman{Host: "shared", ContainerID: "regular", WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
				regular.ResourceAllocation = container(4, 44*gib)
				withOwner(fixture.state, func(owner *runtimeStateOwner) struct{} {
					owner.editSessions(func(sessions *core.SnapshotMap[string, core.SessionRecord]) any {
						sessions.Insert(regular.ID, regular)
						return nil
					})
					return struct{}{}
				})
				expectRefused(layout.nitroID, 2, poolReason)
				expectAdmitted(layout.nitroID, 1)
			}

			// A resize is held to the same budget.
			if err := fixture.state.validateContainerSettingsSize(t.Context(), sandbox.ID, container(4, 12*gib)); err == nil {
				t.Error("a resize above the pool was accepted")
			}
			if err := fixture.state.validateContainerSettingsSize(t.Context(), sandbox.ID, container(4, 8*gib)); err != nil {
				t.Errorf("a resize to the whole pool was refused: %v", err)
			}
		})
	}
}

// Reloads, captures, feed refreshes and samples run on different goroutines.
// Whatever their order, one publication's rows group targets as its
// configuration does and hold only samples of the connection it names.
func TestConcurrentReloadsNeverPublishAnotherConfigurationsCapacity(t *testing.T) {
	isolateTestStore(t)
	configs := []core.Config{}
	for _, connection := range []core.SshConnection{
		{Host: "a", ExtraArgs: []string{"-p", "1"}},
		{Host: "b", ExtraArgs: []string{"-p", "2"}},
		{Host: "a", ExtraArgs: []string{"-p", "3"}},
	} {
		configs = append(configs, capacityConfig(map[string]core.TargetTemplate{"mover": sshPodman(connection)}))
	}
	// Each connection reaches a machine with as many cores as its port.
	coresAt := func(arguments []string) uint64 { return uint64(arguments[1][0] - '0') }
	fixture := newCapacityConfigFixture(t, configs[0], nil)
	readings := 0
	check := func(projection wiretypes.RuntimeProjection) error {
		connection := projection.Metadata.Config.Get().Targets["mover"].SSHConnection()
		row := hostCapacityForTarget(&projection.Metadata, "mover")
		if row == nil || row.Reading.ID != "ssh:"+connection.Host {
			return fmt.Errorf("mover is on %s, published row %+v", connection.Host, row)
		}
		want := coresAt(connection.ExtraArgs)
		if row.Reading.HasReading {
			readings++
			if row.Reading.LogicalCores != want {
				return fmt.Errorf("the host has %d cores, published %d", want, row.Reading.LogicalCores)
			}
		}
		for id, capacity := range *projection.Metadata.ContainerCapacities.Get() {
			if id != row.Reading.ID || !slices.Contains(capacity.TargetIDs, "mover") || capacity.Capacity.Total.Cpus != want {
				return fmt.Errorf("mover is on %s with %d cores, published headroom %s %+v", connection.Host, want, id, capacity)
			}
		}
		return nil
	}
	// The feed samples what it lists after each refresh, on one goroutine as
	// the capacity service does.
	feedOnce := func() {
		refreshProbeTargets(fixture.state, fixture.probes, fixture.readings, nil)
		taken := capacityReadings{}
		for _, target := range fixture.probes.Borrow().targets {
			taken[target.ID] = capacityReadingOf(target, coresAt(target.StableIdentity.Connections[0].SSH.SSHArgs))
		}
		fixture.readings.SendReplace(taken)
	}
	const rounds = 300
	var running sync.WaitGroup
	running.Go(func() {
		for round := range rounds {
			fixture.serve(configs[round%len(configs)])
		}
	})
	running.Go(func() {
		for range rounds {
			feedOnce()
		}
	})
	running.Go(func() {
		for range rounds {
			projection, err := fixture.state.runtimePublication()
			if err == nil {
				err = check(projection)
			}
			if err != nil {
				t.Error(err)
				return
			}
		}
	})
	running.Wait()
	feedOnce()
	projection, err := fixture.state.runtimePublication()
	if err == nil {
		err = check(projection)
	}
	if err != nil {
		t.Fatal(err)
	}
	if readings == 0 {
		t.Fatal("no publication held a reading")
	}
}

// The poller measures a switched-off runtime's own storage only while a
// session still runs there (#2949): the session brings its engine's storage
// itself. It must see that session through the daemon's own projection.
func TestASwitchedOffRuntimesStorageIsMeasuredOnlyWhileASessionRunsThere(t *testing.T) {
	isolateTestStore(t)
	config := capacityConfig(map[string]core.TargetTemplate{
		"box": core.TargetTemplateLocalDocker{ContainerTemplate: core.ContainerTemplate{Image: "example.invalid/box"}},
	})
	config.DisabledTargets = map[string]struct{}{"box": {}}
	fixture := newCapacityConfigFixture(t, config, nil)
	storage := core.ContainerStorageDocker.Path()
	measured := func(when string, want bool) {
		t.Helper()
		refreshProbeTargets(fixture.state, fixture.probes, fixture.readings, nil)
		for _, target := range fixture.probes.Borrow().targets {
			if target.Local {
				if got := slices.Contains(target.LocalStoragePaths, storage); got != want {
					t.Fatalf("%s: %s measured = %v, want %v: %v", when, storage, got, want, target.LocalStoragePaths)
				}
				return
			}
		}
		t.Fatalf("%s: no local host", when)
	}
	setSession := func(state core.SessionState) {
		session := podmanSource("running")
		session.TargetTemplateID = "box"
		session.Target = core.TargetLocatorLocalDocker{ContainerID: "container"}
		session.State = state
		withOwner(fixture.state, func(owner *runtimeStateOwner) struct{} {
			owner.controller().State.EnvironmentOwners.Insert(session.ID, session.ID)
			owner.editSessions(func(sessions *core.SnapshotMap[string, core.SessionRecord]) any {
				sessions.Insert(session.ID, session)
				return nil
			})
			return struct{}{}
		})
	}
	measured("idle", false)
	setSession(core.SessionStateRunning)
	measured("a session running", true)
	setSession(core.SessionStateStopped)
	measured("the session stopped", false)
}

// The first SSH connection to answer supplied every machine behind a gateway.
func TestSSHCapacityFollowsTheMachineBehindEachConnection(t *testing.T) {
	isolateTestStore(t)
	connection := func(user, port string) core.SshConnection {
		return core.SshConnection{Host: "gateway", User: &user, ExtraArgs: []string{"-p", port}}
	}
	templates := map[string]core.TargetTemplate{}
	output := map[string]string{}
	var sessions []*core.SessionRecord
	var disks []core.HostStorageSample
	for _, route := range []struct {
		name, user, port, machine string
		cores, committed          uint64
	}{
		{"small", "alice", "2222", "a", 8, 1},
		{"alias", "bob", "2223", "a", 8, 2},
		{"large", "alice", "2224", "b", 32, 4},
	} {
		conn := connection(route.user, route.port)
		templates[route.name] = sshPodman(conn)
		ssh := core.SshTargetFromSshConnection(&conn)
		key := core.StorageConnectionOf(&ssh)
		fingerprint := strings.Repeat(route.machine, 64)
		output[key] = fmt.Sprintf("machine.fingerprint=%s\ncpu.percent=5\nmemory.current=0\nmemory.max=%d\nlogical.cores=%d\n", fingerprint, route.cores<<30, route.cores)
		disks = append(disks, boardSample("gateway", key, route.cores<<30))
		session := podmanSource(route.name)
		session.TargetTemplateID = route.name
		session.Target = core.TargetLocatorSshPodman{Host: "gateway", ContainerID: route.name, WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
		session.TargetRuntime = &core.TargetRuntimeSettings{Kind: templates[route.name].KindName(), Connection: core.TargetConnectionSsh{SSH: conn}, MachineFingerprint: fingerprint}
		session.ResourceAllocation = container(route.committed, route.committed<<30)
		sessions = append(sessions, &session)
	}
	config := capacityConfig(templates)
	f := newCapacityConfigFixture(t, config, nil)
	targets.RecordSamples(disks, 1000)
	states := capacityReadings{}
	for _, probe := range f.probes.Borrow().targets {
		if probe.Local {
			continue
		}
		usage, ok, err := collectCapacityWith(t.Context(), &probe, func(_ context.Context, command *core.CommandSpec) (core.CommandOutput, error) {
			return core.CommandOutput{Stdout: []byte(output[command.StorageConnection()])}, nil
		})
		if !ok || err != nil {
			t.Fatalf("probe %s: %v", probe.ID, err)
		}
		states[probe.ID] = capacityReadingWith(probe, usage)
	}
	f.readings.SendReplace(states)
	rows, err := f.state.HostCapacity(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Errorf("got %d host rows, want one per machine", len(rows))
	}
	for _, row := range rows {
		cores, committed, ids := uint64(8), uint64(3), []string{"alias", "small"}
		if slices.Contains(row.TargetIDs, "large") {
			cores, committed, ids = 32, 4, []string{"large"}
		}
		if !slices.Equal(row.TargetIDs, ids) || row.LogicalCores != cores || len(row.Filesystems) != 1 || row.Filesystems[0].AvailableBytes != cores<<30 {
			t.Errorf("targets %v have %d cores and disks %+v, want %v with %d cores and GiB free", row.TargetIDs, row.LogicalCores, row.Filesystems, ids, cores)
		}
		for _, id := range ids {
			input, ready, err := f.state.containerCapacityInput(t.Context(), &config, id)
			if err != nil || !ready {
				t.Fatalf("%s: ready=%v, err=%v", id, ready, err)
			}
			capacity := capacityWithReservationsAfter(&input, false, sessions, nil, nil, store.RetiredContainerAllocations{})
			if capacity.Total.Cpus != cores || capacity.Committed.Cpus != committed {
				t.Errorf("%s: %d cores, %d committed, want %d and %d", id, capacity.Total.Cpus, capacity.Committed.Cpus, cores, committed)
			}
		}
	}
}

// The first launch can precede the poller. The second must count the
// reservation even when neither route's reading has been published yet.
func TestColdSSHAdmissionCountsOnlyProvenDistinctMachinesSeparately(t *testing.T) {
	isolateTestStore(t)
	config := capacityConfig(map[string]core.TargetTemplate{
		"a": sshPodman(core.SshConnection{Host: "gateway", User: new("alice")}),
		"b": sshPodman(core.SshConnection{Host: "gateway", User: new("bob")}),
	})
	f := newCapacityConfigFixture(t, config, nil)
	for _, test := range []struct {
		name, first, second string
		want                uint64
	}{
		{"same machine", "x", "x", 8},
		{"distinct machines", "x", "y", 0},
		{"first unknown", "", "y", 8},
		{"second unknown", "x", "", 8},
		{"both unknown", "", "", 8},
	} {
		t.Run(test.name, func(t *testing.T) {
			sample := func(id, fingerprint string) containerCapacityInput {
				host, ok := f.state.containerHost(&config, id, &core.DeploymentCapacityUsage{LogicalCores: 8, MemoryTotalBytes: 16 << 30, MachineFingerprint: fingerprint})
				if !ok || !slices.Equal(host.TargetIDs, []string{id}) {
					t.Fatalf("the private sample for %s also supplied %v", id, host.TargetIDs)
				}
				return newContainerCapacityInput(&host)
			}
			first := sample("a", test.first)
			second := sample("b", test.second)
			reservation := containerCapacityReservation{placement: core.ContainerPlacement{HostID: "ssh:gateway", MachineFingerprint: first.fingerprint}, allocation: container(2, 8<<30)}
			capacity := capacityWithReservations(&second, nil, map[string]containerCapacityReservation{"pending": reservation})
			if got := capacity.Committed.MemoryBytes >> 30; got != test.want {
				t.Errorf("reserved %d GiB, want %d", got, test.want)
			}
		})
	}
}

func TestRetainedSSHLoginPreservesNitroPoolUntilItRunsAnotherContainerKind(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	const gib = 1 << 30
	current := core.SshConnection{Host: "shared", User: ptrTo("alice")}
	retained := core.SshConnection{Host: "shared", User: ptrTo("bob")}
	nitro := core.TargetTemplateSshNitro{SSH: current, ContainerTemplate: core.ContainerTemplate{Image: "unused-test-image", MemoryHardLimit: ptrTo(true)}}
	config := capacityConfig(map[string]core.TargetTemplate{"pool": nitro})
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	machineA, machineB := strings.Repeat("a", 64), strings.Repeat("b", 64)
	for _, tc := range []struct {
		name                 string
		mixed                bool
		pin, retainedMachine string
	}{
		{"mixed=false", false, "", machineA},
		{"mixed=true", true, "", machineA},
		{"mixed-pinned-before-redirect", true, machineA, machineB},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCapacityConfigFixture(t, config, nil)
			followActiveTestStore(t, f.state)
			add := func(id string, template core.TargetTemplate, target core.TargetLocator) {
				session := store.CheckpointTestSession(id)
				session.State = core.SessionStateRunning
				session.TargetTemplateID = id
				session.Target = target
				session.TargetRuntime = &core.TargetRuntimeSettings{Kind: template.KindName(), Connection: core.TargetConnectionSsh{SSH: retained}, MachineFingerprint: tc.pin}
				session.ResourceAllocation = container(2, 2*gib)
				withOwner(f.state, func(owner *runtimeStateOwner) struct{} {
					owner.controller().State.EnvironmentOwners.Insert(id, id)
					owner.editSessions(func(sessions *core.SnapshotMap[string, core.SessionRecord]) any {
						sessions.Insert(id, session)
						return nil
					})
					return struct{}{}
				})
			}
			add("old-nitro", nitro, core.TargetLocatorSshNitro{Host: "shared", ContainerID: "sandbox"})
			if tc.mixed {
				add("old-podman", sshPodman(retained), core.TargetLocatorSshPodman{Host: "shared", ContainerID: "regular", WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}})
			}
			refreshProbeTargets(f.state, f.probes, f.readings, nil)
			states := capacityReadings{}
			for _, route := range f.probes.Borrow().targets {
				if route.Host != "shared" {
					continue
				}
				usage := core.DeploymentCapacityUsage{MachineFingerprint: tc.retainedMachine, CPUPercent: ptrTo(uint8(1)), LogicalCores: 16, MemoryTotalBytes: 9 * gib}
				if slices.Contains(route.TargetIDs, "pool") {
					usage.MachineFingerprint = machineA
					usage.PhysicalMemory = &core.HostMemoryUsage{TotalBytes: usage.MemoryTotalBytes}
					usage.MemoryTotalBytes, usage.MemoryPool = 8*gib, true
				}
				states[route.ID] = capacityReadingWith(route, usage)
			}
			if len(states) != 2 {
				t.Fatalf("expected configured and retained probes, got %v", f.probes.Borrow().targets)
			}
			f.readings.SendReplace(states)

			// The remaining 6 GiB fits the pool exactly, but would exceed
			// physical RAM after reserving the host's share.
			admission, err := f.state.admitContainerLaunch(t.Context(), containerLaunch{targetID: "pool", allocation: container(2, 6*gib)})
			if err == nil {
				admission.Drop()
				if tc.mixed {
					t.Error("admitted a sandbox exceeding the mixed host's physical budget")
				}
			} else if refusal, ok := core.RefusalOf(err); !tc.mixed || !ok || !strings.Contains(refusal.Message(), "memory pool the host reserved at boot") {
				t.Errorf("unexpected admission error: %v", err)
			}

			projection, err := f.state.runtimePublication()
			if err != nil {
				t.Fatal(err)
			}
			budgets := *projection.Metadata.ContainerCapacities.Get()
			row := hostCapacityForTarget(&projection.Metadata, "pool")
			if row == nil || row.Reading.MemoryTotalBytes != budgets["ssh:shared"].Capacity.Total.MemoryBytes {
				t.Errorf("host row disagrees with the primary budget: %+v", row)
			}
			key := "ssh:shared"
			want := 1
			remaining := uint64(6 * gib)
			if tc.mixed {
				physical := budgets[key].Capacity
				if physical.Total.MemoryBytes != 9*gib || physical.Reserved.MemoryBytes != core.ReservedContainerCapacity(physical.Total).MemoryBytes || physical.Committed.MemoryBytes != 4*gib {
					t.Errorf("wrong physical budget: %+v", physical)
				}
				key = nitroCapacityKey(key)
				want = 2
				remaining = 9*gib - core.ReservedContainerCapacity(physical.Total).MemoryBytes - 4*gib
				if physical.Remaining.MemoryBytes != remaining {
					t.Errorf("physical headroom = %d bytes, want %d", physical.Remaining.MemoryBytes, remaining)
				}
			}
			pool := budgets[key].Capacity
			if len(budgets) != want || pool.Total.MemoryBytes != 8*gib || pool.Reserved.MemoryBytes != 0 || pool.Committed.MemoryBytes != 2*gib || pool.Remaining.MemoryBytes != remaining {
				t.Errorf("want %d budgets with %d bytes available for Nitro, got %+v", want, remaining, budgets)
			}
		})
	}
}

// The availability projection looks up engine executables on PATH.
func supplyOrchestratorTestEngines(t *testing.T) {
	t.Helper()
	bin := t.TempDir()
	for _, name := range []string{"docker", "docker.exe", "podman", "podman.exe"} {
		resumeMust(t, os.WriteFile(filepath.Join(bin, name), nil, 0o755))
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// #1911: Suggest a container that can admit the orchestrator at its requested size.
func TestBareOrchestratorSuggestsLocalContainerWithCapacity(t *testing.T) {
	isolateTestStore(t)
	supplyOrchestratorTestEngines(t)
	const local = `use container target "docker"`
	const remote = `use container target "a-remote"`
	configFor := func(hard bool) core.Config {
		template := core.ContainerTemplate{Image: "unused-test-image", MemoryHardLimit: &hard}
		ssh := core.TargetTemplateSshPodman{SSH: core.SshConnection{Host: "remote"}, ContainerTemplate: template}
		config := capacityConfig(map[string]core.TargetTemplate{
			"bare":     core.TargetTemplateLocalBare{},
			"a-remote": ssh,
			"b-remote": ssh,
			"docker":   core.TargetTemplateLocalDocker{ContainerTemplate: template},
			"podman":   core.TargetTemplateLocalPodman{ContainerTemplate: template},
		})
		config.Bundles = map[string]core.ProjectBundle{"hel": {
			PrimaryRepo: "hel", CPUs: ptrTo("4"), Memory: ptrTo("16g"),
			Repositories: []core.ProjectRepository{{ID: "hel", Github: ptrTo("example/hel"), Destination: "hel"}},
		}}
		return config
	}
	repos := &[]string{"https://github.com/example/project.git"}
	check := func(state *RuntimeState, repos *[]string, when string, wants ...string) {
		t.Helper()
		request := core.SubagentToolRequest{
			RequestID: "bare-spawn",
			Action: core.SubagentToolActionSpawnOrchestrator{
				TaskName: "orchestrate", Instructions: "coordinate", Target: ptrTo("bare"), Repos: repos,
			},
		}
		_, err := state.startOrchestratorSession(t.Context(), "parent", request, nil)
		if err != nil && strings.Contains(err.Error(), "retry when capacity is available") {
			t.Errorf("%s: got %v, want no retry advice", when, err)
		}
		for _, want := range wants {
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s: got %v, want %q", when, err, want)
			}
		}
	}
	setParentProject := func(state *RuntimeState, project *core.ProjectBundleSnapshot) {
		feedEditSessions(state, func(sessions *core.SnapshotMap[string, core.SessionRecord]) {
			sessions.GetMut("parent").Project = project
		})
	}
	// The host reserves 20% of 40 GiB, leaving 32 GiB for containers.
	hosts := map[string]uint64{core.LocalCapacityHostID: 40, "ssh:remote": 40}
	soft, hard := configFor(false), configFor(true)
	fill := func(state *RuntimeState, config core.Config, id string, size core.SessionResourceAllocation) {
		t.Helper()
		input, ready, err := state.containerCapacityInput(t.Context(), &config, id)
		if err != nil || !ready {
			t.Fatalf("input for %s: ready = %v, err = %v", id, ready, err)
		}
		lease := state.reserveContainerCapacity(t, id, &input, size)
		t.Cleanup(lease.Drop)
	}
	check(newCapacityConfigFixture(t, soft, nil).state, repos, "unknown capacity", local)
	check(newCapacityConfigFixture(t, hard, nil).state, repos, "both hard limits unmeasured", local)
	remoteMeasured := map[string]uint64{"ssh:remote": 40}
	check(newCapacityConfigFixture(t, hard, remoteMeasured).state, repos, "only remote hard limit measured", remote)
	mixed := configFor(true)
	mixed.Targets["a-remote"] = soft.Targets["a-remote"]
	mixedState := newCapacityConfigFixture(t, mixed, remoteMeasured).state
	fill(mixedState, mixed, "a-remote", container(2, 32<<30))
	check(mixedState, repos, "remote soft warning before unmeasured local hard limit", remote)
	tiny := map[string]uint64{core.LocalCapacityHostID: 1, "ssh:remote": 32}
	check(newCapacityConfigFixture(t, soft, tiny).state, repos, "local below minimum size", remote)
	state := newCapacityConfigFixture(t, soft, hosts).state
	check(state, repos, "both hosts available", local)
	fill(state, soft, "docker", container(40, 4<<30))
	check(state, repos, "no local CPUs left", local)
	fill(state, soft, "podman", container(2, 26<<30))
	check(state, repos, "only local would overcommit memory", remote)
	fill(state, soft, "a-remote", container(2, 32<<30))
	check(state, repos, "both would overcommit memory", local)

	state = newCapacityConfigFixture(t, hard, hosts).state
	fill(state, hard, "docker", container(2, 20<<30))
	check(state, repos, "12 GiB available fits separate repos", local)
	check(state, &[]string{"https://github.com/example/hel.git"}, "12 GiB available cannot fit existing URL project", remote)
	setParentProject(state, &core.ProjectBundleSnapshot{Bundle: hard.Bundles["hel"]})
	check(state, nil, "12 GiB available cannot fit parent bundle", remote)
	setParentProject(state, &core.ProjectBundleSnapshot{Bundle: core.ProjectBundle{
		PrimaryRepo: "hel", Repositories: []core.ProjectRepository{{ID: "hel", Destination: "hel"}},
	}})
	check(state, nil, "12 GiB available fits default allocation for unknown replacement", `use container target "docker" and supply repos with repository URLs`)
	fill(state, hard, "podman", container(2, 10<<30))
	check(state, repos, "2 GiB available cannot fit default size", remote)
	fill(state, hard, "a-remote", container(2, 32<<30))
	check(state, repos, "both hard limits refuse", "No enabled container target can launch this project (a-remote:",
		"; b-remote:", "; docker:", "; podman:", "). Check list_targets or configure a container target")

	state = newCapacityConfigFixture(t, hard, hosts).state
	fill(state, hard, "podman", nil)
	check(state, repos, "incomplete local budget with hard limit", remote)

	bare := capacityConfig(map[string]core.TargetTemplate{"bare": core.TargetTemplateLocalBare{}})
	bareOnly := newCapacityConfigFixture(t, bare, nil).state
	check(bareOnly, repos, "no containers", "configure and choose a container target")
	check(bareOnly, nil, "no containers and repos must be supplied", "configure and choose a container target and supply repos with repository URLs")

	const op = "11111111111111111111111111111111"
	ec2 := configFor(false)
	delete(ec2.Targets, "b-remote")
	target := ec2.Targets["a-remote"].(core.TargetTemplateSshPodman)
	target.SSH.IdentityFile = ptrTo(filepath.Join(core.Ec2RecordsDir(), op, "id_ed25519"))
	ec2.Targets["a-remote"] = target
	state = newCapacityConfigFixture(t, ec2, hosts).state
	fill(state, ec2, "docker", container(2, 30<<30))
	check(state, repos, "available EC2 host", remote)
	resumeMust(t, store.RecordEc2Termination(store.Ec2TerminatedOperationRecord{Operation: op, TargetName: "a-remote", Region: "region"}))
	check(state, repos, "terminated EC2 host", local)
	ec2Only := capacityConfig(map[string]core.TargetTemplate{
		"bare":     core.TargetTemplateLocalBare{},
		"a-remote": ec2.Targets["a-remote"],
	})
	check(newCapacityConfigFixture(t, ec2Only, hosts).state, repos, "only a terminated EC2 host", "a-remote: "+core.Ec2TerminatedRefusal("a-remote").Error())

	dockerOnly := capacityConfig(map[string]core.TargetTemplate{
		"bare":   core.TargetTemplateLocalBare{},
		"docker": hard.Targets["docker"],
	})
	check(newCapacityConfigFixture(t, dockerOnly, tiny).state, repos, "only a container below the useful minimum", "docker: container sessions need at least")
	dockerState := newCapacityConfigFixture(t, dockerOnly, hosts).state
	fill(dockerState, dockerOnly, "docker", container(2, 28<<30))
	check(dockerState, repos, "only container refuses hard RAM", "docker: this session asks for")

	t.Setenv("PATH", t.TempDir())
	check(newCapacityConfigFixture(t, soft, hosts).state, repos, "missing local engines", remote)
	check(newCapacityConfigFixture(t, dockerOnly, hosts).state, nil, "only a missing local engine and repos must be supplied",
		"docker: "+targets.EngineNotInstalled("Docker"), ", and supply repos with repository URLs")
}
