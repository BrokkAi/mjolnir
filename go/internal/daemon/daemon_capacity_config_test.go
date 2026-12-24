package daemon

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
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
	refresh, _ := async.NewWatch(uint64(0))
	if !state.capacity.Set(capacityFeed{targets: probes.Subscribe(), states: states, refresh: refresh}) {
		t.Fatal("the capacity feed was already set")
	}
	fixture := &capacityConfigFixture{t: t, state: state, probes: probes, readings: readings}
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
	reading := defaultCapacityReading()
	reading.apply(target.Kind, async.Result[*core.DeploymentCapacityUsage]{
		Value: &core.DeploymentCapacityUsage{CPUPercent: ptrTo(uint8(1)), LogicalCores: count, MemoryTotalBytes: count << 30},
	}, 1_000, 0)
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
	move := limit(f.state.containerHostLimits(&config, targetID))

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
		"windows": "none web=- move=- list=-",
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
	withOwner(fixture.state, func(owner *runtimeStateOwner) struct{} {
		owner.editSessions(func(sessions *core.SnapshotMap[string, core.SessionRecord]) any {
			sessions.Insert(source.ID, source)
			return nil
		})
		return struct{}{}
	})
	lease, held, err := fixture.state.reserveContainerCapacityForMove(t.Context(), &core.MoveSessionRequest{
		Preparation: core.MovePreparation{Selection: core.MoveSelection{SessionID: source.ID, TargetTemplateID: ptrTo("destination")}},
	})
	if err != nil || !held {
		t.Fatalf("held = %v, err = %v", held, err)
	}
	defer lease.Drop()
	reservation := fixture.state.containerCapacityReservations()[source.ID]
	want := []string{"destination", "podman"}
	if reservation.source == nil || !slices.Equal(reservation.source.targetIDs, want) || !slices.Equal(reservation.targetIDs, want) {
		t.Fatalf("reservation = %+v, source = %+v", reservation, reservation.source)
	}
}

// Reloads, captures and feed refreshes run on different goroutines. Whatever
// their order, one publication's rows group targets as its configuration does.
func TestConcurrentReloadsNeverPublishAnotherConfigurationsCapacity(t *testing.T) {
	isolateTestStore(t)
	configs := make([]core.Config, 2)
	cores := map[string]uint64{}
	for index, host := range []string{"a", "b"} {
		configs[index] = capacityConfig(map[string]core.TargetTemplate{
			"mover": sshPodman(core.SshConnection{Host: host}),
			"a":     sshPodman(core.SshConnection{Host: "a"}),
			"b":     sshPodman(core.SshConnection{Host: "b"}),
		})
		cores["ssh:"+host] = uint64(index + 1)
	}
	fixture := newCapacityConfigFixture(t, configs[0], cores)
	const rounds = 300
	check := func(projection wiretypes.RuntimeProjection) error {
		config := projection.Metadata.Config.Get()
		host := config.Targets["mover"].SSHConnection().Host
		row := hostCapacityForTarget(&projection.Metadata, "mover")
		if row == nil || row.Reading.ID != "ssh:"+host {
			return fmt.Errorf("mover is on %s, published row %+v", host, row)
		}
		if row.Reading.LogicalCores != cores[row.Reading.ID] {
			return fmt.Errorf("%s has %d cores, published %d", host, cores[row.Reading.ID], row.Reading.LogicalCores)
		}
		capacity := (*projection.Metadata.ContainerCapacities.Get())[row.Reading.ID]
		if !slices.Contains(capacity.TargetIDs, "mover") || capacity.Capacity.Total.Cpus != cores[row.Reading.ID] {
			return fmt.Errorf("mover is on %s, published headroom %+v", host, capacity)
		}
		return nil
	}
	var running sync.WaitGroup
	running.Go(func() {
		for round := range rounds {
			fixture.serve(configs[round%2])
		}
	})
	running.Go(func() {
		for range rounds {
			refreshProbeTargets(fixture.state, fixture.probes, fixture.readings, nil)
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
}
