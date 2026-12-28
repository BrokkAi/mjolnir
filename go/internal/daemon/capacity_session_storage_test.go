package daemon

import (
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// The capacity poller measures the directories its live sessions write to
// (#2977).

func noLocalMbxPaths() ([]string, error) { return nil, nil }

func liveSessionOn(id, targetID string, locator core.TargetLocator, project string) core.SessionRecord {
	session := runtimeTestSession(id, "workspace-"+id, core.SessionStateRunning)
	session.TargetTemplateID, session.Target = targetID, locator
	if project != "" {
		session.ProjectDirectory = &project
	}
	return session
}

func hostNamed(t *testing.T, hosts []core.DeploymentCapacityTarget, id string) core.DeploymentCapacityTarget {
	t.Helper()
	for _, host := range hosts {
		if host.ID == id {
			return host
		}
	}
	t.Fatalf("no capacity host %q in:\n\t%s", id, summary(hosts))
	return core.DeploymentCapacityTarget{}
}

// summary lists what each host measures, without the probe scripts.
func summary(hosts []core.DeploymentCapacityTarget) string {
	var lines []string
	for _, host := range hosts {
		line := host.ID + " targets=" + strings.Join(host.TargetIDs, ",") + " local=" + strings.Join(host.LocalStoragePaths, " ")
		for _, probe := range host.StorageProbes {
			for _, argument := range probe.Args {
				if _, paths, found := strings.Cut(argument, "'mj-storage'"); found {
					line += " probe=" + strings.TrimSpace(paths)
				}
			}
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n\t")
}

// measures is whether the host's storage probes or local paths name path.
func measures(host core.DeploymentCapacityTarget, path string) bool {
	if slices.Contains(host.LocalStoragePaths, path) {
		return true
	}
	for _, probe := range host.StorageProbes {
		for _, argument := range probe.Args {
			if strings.Contains(argument, path) {
				return true
			}
		}
	}
	return false
}

func measuredAnywhere(hosts []core.DeploymentCapacityTarget, path string) bool {
	return slices.ContainsFunc(hosts, func(host core.DeploymentCapacityTarget) bool { return measures(host, path) })
}

// The daemon feeds the poller from RuntimeState.activeControllerProjection.
// A live session's paths reach the probes only when that projection keeps the
// session's environment-owner binding, which core.StateState.SessionStorage
// needs to read the checkout.
func TestCapacityPollerMeasuresLiveSessionDirectories(t *testing.T) {
	isolateTestStore(t)
	const project = "/mnt/projects/app"
	address := "10.0.0.5"
	hostPath := core.PodmanWorkspaceLocatorHostPath{Path: "/srv/pod-workspaces/live-workspace", Helper: []string{"workspace-helper"}, Resource: "live-workspace"}
	cases := []struct {
		name     string
		kind     core.HarnessKind
		config   core.Config
		locator  core.TargetLocator
		hostID   string
		wantPath []string
		// mounts are the session's attached directories; unwritten are
		// paths the session does not write to, which must not be measured.
		mounts    []core.AdditionalMount
		unwritten []string
	}{
		{
			name:    "local bare",
			kind:    core.HarnessKindOpenCode,
			config:  capacityConfig(map[string]core.TargetTemplate{"here": core.TargetTemplateLocalBare{}}),
			locator: core.TargetLocatorLocalBare{WorkerRoot: "/srv/workers/live"},
			hostID:  core.LocalCapacityHostID,
			// A harness with an XDG-nested home keeps it outside the worker
			// root.
			wantPath: []string{project, "/srv/workers/live", filepath.Join(core.CurrentDataLayout().ProfilesDir(), "live-session")},
		},
		{
			name:     "local podman, host-path workspace",
			config:   capacityConfig(map[string]core.TargetTemplate{"here": core.TargetTemplateLocalPodman{}}),
			locator:  core.TargetLocatorLocalPodman{ContainerID: "live", WorkspaceStorage: hostPath},
			hostID:   core.LocalCapacityHostID,
			wantPath: []string{hostPath.Path},
		},
		{
			name: "ssh podman, host-path workspace",
			config: capacityConfig(map[string]core.TargetTemplate{
				"here": core.TargetTemplateSshPodman{SSH: core.SshConnection{Host: "box.test"}},
			}),
			locator:  core.TargetLocatorSshPodman{Host: "box.test", ContainerID: "live", WorkspaceStorage: hostPath},
			hostID:   "ssh:box.test",
			wantPath: []string{hostPath.Path},
		},
		{
			// A read-write attachment writes to its host directory; a
			// read-only one is not written, and a copy-on-write one writes
			// to an overlay in the engine's storage (#3210).
			name:      "local podman, attached directories",
			config:    capacityConfig(map[string]core.TargetTemplate{"here": core.TargetTemplateLocalPodman{}}),
			locator:   core.TargetLocatorLocalPodman{ContainerID: "live"},
			hostID:    core.LocalCapacityHostID,
			mounts:    attachments(),
			wantPath:  []string{"/srv/attached/rw"},
			unwritten: []string{"/srv/attached/ro", "/srv/attached/cow"},
		},
		{
			name: "ssh docker, attached directories",
			config: capacityConfig(map[string]core.TargetTemplate{
				"here": core.TargetTemplateSshDocker{SSH: core.SshConnection{Host: "box.test"}},
			}),
			locator:   core.TargetLocatorSshDocker{Host: "box.test", ContainerID: "live"},
			hostID:    "ssh:box.test",
			mounts:    attachments(),
			wantPath:  []string{"/srv/attached/rw"},
			unwritten: []string{"/srv/attached/ro", "/srv/attached/cow"},
		},
		{
			// A Nitro sandbox attaches no directory, though its record keeps
			// the saved ones for a later Move.
			name: "ssh nitro, saved directories",
			config: capacityConfig(map[string]core.TargetTemplate{
				"here": core.TargetTemplateSshNitro{SSH: core.SshConnection{Host: "box.test"}},
			}),
			locator:   core.TargetLocatorSshNitro{Host: "box.test", ContainerID: "live"},
			hostID:    "ssh:box.test",
			mounts:    attachments(),
			unwritten: []string{"/srv/attached/rw", "/srv/attached/ro", "/srv/attached/cow"},
		},
		{
			name: "aws ec2",
			config: capacityConfig(map[string]core.TargetTemplate{
				"here": ec2Template,
			}),
			locator: core.TargetLocatorAwsEc2{InstanceID: "i-0123456789abcdef0", Address: &address},
			hostID:  "aws:here",
			// The instance's probe measures the session's workspace and the
			// directories that hold its worker root and profile.
			wantPath: []string{core.AWSWorkspace("live-session"), core.RemoteWorkersDirectory, core.RemoteProfilesDirectory},
		},
		{
			// An EC2 instance gets a copy of each attached directory at its
			// destination, whatever its access; the source on this machine
			// is never written.
			name: "aws ec2, attached directories",
			config: capacityConfig(map[string]core.TargetTemplate{
				"here": ec2Template,
			}),
			locator:   core.TargetLocatorAwsEc2{InstanceID: "i-0123456789abcdef0", Address: &address},
			hostID:    "aws:here",
			mounts:    attachments(),
			wantPath:  []string{"/data/rw", "/data/ro", "/data/cow"},
			unwritten: []string{"/srv/attached/rw", "/srv/attached/ro", "/srv/attached/cow"},
		},
		{
			name: "ssh bare",
			config: capacityConfig(map[string]core.TargetTemplate{
				"here": core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "box.test"}},
			}),
			locator:  core.TargetLocatorSshBare{Host: "box.test", Workspace: "/srv/workspace/live"},
			hostID:   "ssh:box.test",
			wantPath: []string{"/srv/workspace/live"},
		},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			records := core.NewStateState()
			// An EC2 probe needs a session ID it can name on the instance.
			session := liveSessionOn("live-session", "here", test.locator, project)
			if test.kind != "" {
				session.HarnessKind = test.kind
			}
			session.AdditionalMounts = test.mounts
			records.Sessions.Insert(session.ID, session)
			records.EnvironmentOwners.Insert(session.ID, session.ID)

			// Control: the same records, handed to the targets package with
			// their bindings, name the session's paths.
			hosts := targets.DeploymentCapacityTargets(&test.config, &records, noLocalMbxPaths)
			for _, path := range test.wantPath {
				if !measures(hostNamed(t, hosts, test.hostID), path) {
					t.Fatalf("control: %s is not measured even with the binding:\n\t%s", path, summary(hosts))
				}
			}

			state := testRuntimeStateWith(t, controller.Controller{Config: test.config, State: records})
			projection := state.activeControllerProjection()
			projected := projection.DeploymentCapacityTargets()
			host := hostNamed(t, projected, test.hostID)
			for _, path := range test.wantPath {
				if !measures(host, path) {
					t.Errorf("the daemon's capacity projection does not measure live session path %s:\n\t%s",
						path, summary(projected))
				}
			}
			for _, path := range test.unwritten {
				if measuredAnywhere(projected, path) {
					t.Errorf("the daemon's capacity projection measures %s, which the session does not write to:\n\t%s",
						path, summary(projected))
				}
			}
		})
	}
}

func attachments() []core.AdditionalMount {
	return []core.AdditionalMount{
		{Source: "/srv/attached/rw", Destination: "/data/rw", Access: core.MountAccessRw},
		{Source: "/srv/attached/ro", Destination: "/data/ro", Access: core.MountAccessRo},
		{Source: "/srv/attached/cow", Destination: "/data/cow", Access: core.MountAccessCow},
	}
}

// A target ID that the configuration now places on another host must not move
// a live session's paths there: the session's locator says where it runs.
func TestCapacityPollerMeasuresASessionOnTheHostItRunsOnNotWhereItsTargetIsNow(t *testing.T) {
	config := capacityConfig(map[string]core.TargetTemplate{
		"a":     core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "a.test"}},
		"moved": core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "b.test"}},
		"here":  core.TargetTemplateLocalBare{},
	})
	cases := []struct {
		name    string
		locator core.TargetLocator
		path    string
		hostID  string
	}{
		{"ssh host a", core.TargetLocatorSshBare{Host: "a.test", Workspace: "/srv/ws/on-a"}, "/srv/ws/on-a", "ssh:a.test"},
		{"local", core.TargetLocatorLocalBare{WorkerRoot: "/srv/workers/on-local"}, "/srv/workers/on-local", core.LocalCapacityHostID},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			records := core.NewStateState()
			session := liveSessionOn("live", "moved", test.locator, "")
			records.Sessions.Insert(session.ID, session)
			records.EnvironmentOwners.Insert(session.ID, session.ID)
			hosts := targets.DeploymentCapacityTargets(&config, &records, noLocalMbxPaths)
			if !measures(hostNamed(t, hosts, test.hostID), test.path) {
				t.Errorf("%s is not measured on %s", test.path, test.hostID)
			}
			if measures(hostNamed(t, hosts, "ssh:b.test"), test.path) {
				t.Errorf("%s is measured on ssh:b.test, where the target is configured now", test.path)
			}
		})
	}
}

// A session records the mbx build cache directory it was provisioned with.
// The poller measures that directory, not only the one the configuration names
// now.
func TestCapacityPollerMeasuresTheBuildCacheASessionRecorded(t *testing.T) {
	configured := "/srv/mbx-new"
	cases := []struct {
		name     string
		template core.TargetTemplate
		locator  core.TargetLocator
		cache    core.SessionBuildCache
	}{
		{"local podman, none configured", core.TargetTemplateLocalPodman{}, core.TargetLocatorLocalPodman{},
			core.SessionBuildCache{Host: "local", Directory: "/srv/mbx-old"}},
		{"local podman, another configured",
			core.TargetTemplateLocalPodman{ContainerTemplate: core.ContainerTemplate{BuildCache: &core.TargetBuildCache{Directory: &configured}}},
			core.TargetLocatorLocalPodman{}, core.SessionBuildCache{Host: "local", Directory: "/srv/mbx-old"}},
		{"ssh podman, none configured",
			core.TargetTemplateSshPodman{SSH: core.SshConnection{Host: "box.test"}},
			core.TargetLocatorSshPodman{Host: "box.test"}, core.SessionBuildCache{Host: "ssh:box.test", Directory: "/srv/mbx-old"}},
		{"aws ec2", ec2Template, core.TargetLocatorAwsEc2{InstanceID: "i-0123456789abcdef0", Address: &ec2Address},
			core.SessionBuildCache{Host: ec2Address, Directory: "/srv/mbx-old"}},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			config := capacityConfig(map[string]core.TargetTemplate{"pod": test.template})
			records := core.NewStateState()
			// An EC2 probe needs a session ID it can name on the instance.
			session := liveSessionOn("live-session", "pod", test.locator, "")
			session.BuildCache = &test.cache
			records.Sessions.Insert(session.ID, session)
			records.EnvironmentOwners.Insert(session.ID, session.ID)
			hosts := targets.DeploymentCapacityTargets(&config, &records, noLocalMbxPaths)
			if !measuredAnywhere(hosts, test.cache.Directory) {
				t.Errorf("recorded build cache %s is not measured:\n\t%s", test.cache.Directory, summary(hosts))
			}
		})
	}
}

// A live session whose target left the configuration still writes to its
// host, so some capacity host must measure its directories.
func TestCapacityPollerMeasuresASessionWhoseTargetWasRemoved(t *testing.T) {
	config := capacityConfig(map[string]core.TargetTemplate{
		"other": core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "other.test"}},
	})
	removed := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "gone.test"}}
	runtime := core.TargetRuntimeSettingsFromTemplate(removed)
	cases := []struct {
		name    string
		locator core.TargetLocator
		path    string
	}{
		{"ssh", core.TargetLocatorSshBare{Host: "gone.test", Workspace: "/srv/ws/gone"}, "/srv/ws/gone"},
		{"local", core.TargetLocatorLocalBare{WorkerRoot: "/srv/workers/gone"}, "/srv/workers/gone"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			records := core.NewStateState()
			session := liveSessionOn("live", "removed-target", test.locator, "")
			if test.name == "ssh" {
				session.TargetRuntime = &runtime
			}
			records.Sessions.Insert(session.ID, session)
			records.EnvironmentOwners.Insert(session.ID, session.ID)
			hosts := targets.DeploymentCapacityTargets(&config, &records, noLocalMbxPaths)
			if !measuredAnywhere(hosts, test.path) {
				t.Errorf("%s is measured by no capacity host:\n\t%s", test.path, summary(hosts))
			}
		})
	}
}

// An AWS fleet probes the EC2 sessions it launched, chosen by their locator:
// a live SSH session whose target ID now names the fleet is measured on its
// own host and does not fail the fleet's probe.
func TestAnAWSFleetProbesOnlyEC2Sessions(t *testing.T) {
	config := capacityConfig(map[string]core.TargetTemplate{"reused": ec2Template})
	previous := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "old.test"}})
	records := core.NewStateState()
	session := liveSessionOn("live", "reused", core.TargetLocatorSshBare{Host: "old.test", Workspace: "/srv/ws/live"}, "")
	session.TargetRuntime = &previous
	records.Sessions.Insert(session.ID, session)
	records.EnvironmentOwners.Insert(session.ID, session.ID)

	hosts := targets.DeploymentCapacityTargets(&config, &records, noLocalMbxPaths)
	fleet := hostNamed(t, hosts, "aws:reused")
	if fleet.ProbeError != nil {
		t.Errorf("the SSH session fails the fleet's probe: %s", *fleet.ProbeError)
	}
	if len(fleet.Probes) != 0 {
		t.Errorf("the fleet probes the SSH session: %d probes", len(fleet.Probes))
	}
	if !measures(hostNamed(t, hosts, "ssh:old.test"), "/srv/ws/live") {
		t.Errorf("the SSH session is not measured on its own host:\n\t%s", summary(hosts))
	}
}

// A live EC2 session whose target was removed, or whose target ID now names
// another kind of runtime, still writes to its instance, so some capacity
// entry must probe it through the connection it recorded.
func TestCapacityPollerMeasuresAnEC2SessionWhoseTargetIsNoLongerItsFleet(t *testing.T) {
	address := "10.0.0.5"
	recorded := core.TargetRuntimeSettingsFromTemplate(ec2Template)
	cases := []struct {
		name   string
		config core.Config
	}{
		{"removed", capacityConfig(map[string]core.TargetTemplate{"other": core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "other.test"}}})},
		{"now ssh", capacityConfig(map[string]core.TargetTemplate{"fleet": core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "other.test"}}})},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			records := core.NewStateState()
			session := liveSessionOn("live-session", "fleet", core.TargetLocatorAwsEc2{InstanceID: "i-0123456789abcdef0", Address: &address}, "")
			session.TargetRuntime = &recorded
			records.Sessions.Insert(session.ID, session)
			records.EnvironmentOwners.Insert(session.ID, session.ID)
			hosts := targets.DeploymentCapacityTargets(&test.config, &records, noLocalMbxPaths)
			if !measuredAnywhere(hosts, core.AWSWorkspace("live-session")) {
				t.Errorf("the EC2 session is measured by no capacity entry:\n\t%s", summary(hosts))
			}
			for _, host := range hosts {
				if host.ProbeError != nil {
					t.Errorf("%s: probe error %s", host.ID, *host.ProbeError)
				}
			}
		})
	}
}

// A sub-agent on EC2 keeps its parent's locator, so both run on one instance.
// The instance gets one pair of probes for both sessions. Duplicate
// probes would count its cores, memory and disk twice in the fleet's totals,
// and each would replace the other's reading of the instance on the board.
func TestSessionsOnOneEC2InstanceShareOneProbePair(t *testing.T) {
	config := capacityConfig(map[string]core.TargetTemplate{"fleet": ec2Template})
	records := core.NewStateState()
	locator := core.TargetLocatorAwsEc2{InstanceID: "i-0123456789abcdef0", Address: &ec2Address}
	for _, id := range []string{"parent-session", "child-session"} {
		session := liveSessionOn(id, "fleet", locator, "")
		records.Sessions.Insert(session.ID, session)
		records.EnvironmentOwners.Insert(session.ID, "parent-session")
	}

	fleet := hostNamed(t, targets.DeploymentCapacityTargets(&config, &records, noLocalMbxPaths), "aws:fleet")
	if fleet.ProbeError != nil {
		t.Fatalf("probe error: %s", *fleet.ProbeError)
	}
	if len(fleet.Probes) != 1 || len(fleet.StorageProbes) != 1 {
		t.Fatalf("the shared instance has %d capacity and %d storage probes, want one of each", len(fleet.Probes), len(fleet.StorageProbes))
	}
	// The child sorts first, but its locator names a workspace it never made.
	owner := core.AWSWorkspace("parent-session")
	if !slices.Equal(fleet.FleetWorkspaces, []string{owner}) {
		t.Errorf("disk total workspaces = %v, want [%s]", fleet.FleetWorkspaces, owner)
	}
	_, paths, _ := strings.Cut(strings.Join(fleet.StorageProbes[0].Args, " "), "'mj-storage'")
	quotedOwner := "'" + owner + "'"
	if !strings.HasPrefix(paths, " "+quotedOwner+" ") || strings.Count(paths, quotedOwner) != 1 {
		t.Errorf("paths after mj-storage = %s, want %s first and exactly once", paths, quotedOwner)
	}
	if remote := strings.Join(fleet.Probes[0].Args, " "); strings.Contains(remote, owner) || strings.Contains(remote, "df ") {
		t.Errorf("capacity probe includes storage: %s", remote)
	}
	for _, id := range []string{"parent-session", "child-session"} {
		for _, path := range []string{core.AWSWorkspace(id), core.RemoteWorkersDirectory + "/" + id, core.RemoteProfilesDirectory + "/" + id} {
			if !measures(fleet, path) {
				t.Errorf("the instance's probe does not measure %s's %s", id, path)
			}
		}
	}
}

var ec2Address = "10.0.0.5"

var ec2Template = core.TargetTemplateAwsEc2{Region: "us-east-1", LaunchTemplate: "fixture", SSHUser: "ubuntu", AddressSource: core.AwsAddressSourcePublicDNS}

// A host no configured target reaches is probed through the first session
// whose recorded connection resolves, not only the first session there: one
// that recorded none must not leave the host unmeasured.
func TestAHostNoTargetReachesIsProbedThroughAnySessionThatRecordedItsConnection(t *testing.T) {
	config := capacityConfig(map[string]core.TargetTemplate{
		"other": core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "other.test"}},
	})
	removed := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "gone.test"}}
	runtime := core.TargetRuntimeSettingsFromTemplate(removed)
	records := core.NewStateState()
	// "a" sorts first and recorded no connection, so its removed target
	// leaves it none to resolve.
	connectionless := liveSessionOn("a", "removed-target", core.TargetLocatorSshBare{Host: "gone.test", Workspace: "/srv/ws/a"}, "")
	recorded := liveSessionOn("b", "removed-target", core.TargetLocatorSshBare{Host: "gone.test", Workspace: "/srv/ws/b"}, "")
	recorded.TargetRuntime = &runtime
	for _, session := range []core.SessionRecord{connectionless, recorded} {
		records.Sessions.Insert(session.ID, session)
		records.EnvironmentOwners.Insert(session.ID, session.ID)
	}

	host := hostNamed(t, targets.DeploymentCapacityTargets(&config, &records, noLocalMbxPaths), "ssh:gone.test")
	if host.ProbeError != nil || len(host.Probes) != 0 || len(host.StorageProbes) != 1 || host.StorageProbes[0].SSHDestination == nil || *host.StorageProbes[0].SSHDestination != "gone.test" {
		t.Fatalf("the removed target's host is not probed through b's connection: %s", summary([]core.DeploymentCapacityTarget{host}))
	}
	for _, path := range []string{"/srv/ws/a", "/srv/ws/b"} {
		if !measures(host, path) {
			t.Errorf("%s is not measured: %s", path, summary([]core.DeploymentCapacityTarget{host}))
		}
	}
}

// Each distinct connection the sessions on a host no configured target reaches
// recorded probes it, so one route that stops working does not leave the host
// unmeasured: alice's second route, which reaches the host with another key,
// is probed as well as the first, and the same route twice once.
func TestAHostNoTargetReachesIsProbedThroughEveryConnectionItsSessionsRecorded(t *testing.T) {
	config := capacityConfig(map[string]core.TargetTemplate{
		"other": core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "other.test"}},
	})
	records := core.NewStateState()
	for _, route := range []struct {
		session, user string
		args          []string
	}{
		{"alice", "alice", nil},
		{"bob", "bob", nil},
		// The same connection as alice's: one probe for both.
		{"carol", "alice", nil},
		// The same login as alice's through another key: a probe of its own.
		{"dave", "alice", []string{"-i", "/keys/dave"}},
	} {
		runtime := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "gone.test", User: &route.user, ExtraArgs: route.args}})
		session := liveSessionOn(route.session, "removed-target", core.TargetLocatorSshBare{Host: "gone.test", Workspace: "/srv/ws/" + route.session}, "")
		session.TargetRuntime = &runtime
		records.Sessions.Insert(session.ID, session)
		records.EnvironmentOwners.Insert(session.ID, session.ID)
	}

	host := hostNamed(t, targets.DeploymentCapacityTargets(&config, &records, noLocalMbxPaths), "ssh:gone.test")
	destinations := []string{}
	for _, probe := range host.StorageProbes {
		if probe.SSHDestination != nil {
			destinations = append(destinations, *probe.SSHDestination)
		}
	}
	if host.ProbeError != nil || !slices.Equal(destinations, []string{"alice@gone.test", "bob@gone.test", "alice@gone.test"}) {
		t.Fatalf("probes of the removed target's host go to %v, want alice@gone.test, bob@gone.test, then alice@gone.test through her other key: %s", destinations, summary([]core.DeploymentCapacityTarget{host}))
	}
	ids := []string{}
	for index := range host.StorageProbes {
		ids = append(ids, host.StorageProbes[index].StorageConnection())
	}
	if !slices.Equal(host.StableIdentity.StorageConnections, ids) || len(slices.Compact(slices.Sorted(slices.Values(ids)))) != len(ids) {
		t.Errorf("the schedule names connections %v, the probes run through distinct %v", host.StableIdentity.StorageConnections, ids)
	}
	// Each probe measures the sessions that run through its connection.
	for session, route := range map[string]int{"alice": 0, "carol": 0, "bob": 1, "dave": 2} {
		for index := range host.StorageProbes {
			if got := measures(core.DeploymentCapacityTarget{StorageProbes: host.StorageProbes[index : index+1]}, "/srv/ws/"+session); got != (index == route) {
				t.Errorf("the probe through connection %d measures /srv/ws/%s: %t", index, session, got)
			}
		}
	}
}

// A host that only a live session reaches is probed through an entry of its
// own, which is not a published capacity row: the rows follow the
// configuration alone.
func TestTheProbeOfAHostNoTargetReachesIsNotPublishedAsCapacity(t *testing.T) {
	config := capacityConfig(map[string]core.TargetTemplate{
		"other": core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "other.test"}},
	})
	removed := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "gone.test"}}
	runtime := core.TargetRuntimeSettingsFromTemplate(removed)
	records := core.NewStateState()
	session := liveSessionOn("live", "removed-target", core.TargetLocatorSshBare{Host: "gone.test", Workspace: "/srv/ws/gone"}, "")
	session.TargetRuntime = &runtime
	records.Sessions.Insert(session.ID, session)
	records.EnvironmentOwners.Insert(session.ID, session.ID)

	probed := targets.DeploymentCapacityTargets(&config, &records, noLocalMbxPaths)
	extra := hostNamed(t, probed, "ssh:gone.test")
	if len(extra.TargetIDs) != 0 || !measures(extra, "/srv/ws/gone") {
		t.Fatalf("the entry for the removed target's host: %s", summary(probed))
	}
	configured := targets.CapacityHosts(&config, records.Sessions.Values())
	rows, _ := projectHostRows(&capacityProbeSet{targets: probed}, configured, capacityReadings{}, nil)
	idle := core.NewStateState()
	idleProbes := targets.DeploymentCapacityTargets(&config, &idle, noLocalMbxPaths)
	want, _ := projectHostRows(&capacityProbeSet{targets: idleProbes}, configured, capacityReadings{}, nil)
	if len(rows) != 1 || rows[0].Reading.ID != "ssh:other.test" || !reflect.DeepEqual(rows, want) {
		t.Fatalf("published rows = %+v, want %+v", rows, want)
	}
}
