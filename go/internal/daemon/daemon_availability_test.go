package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/setup"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func TestAvailabilityRequestsCoalesceIntoOneRerun(t *testing.T) {
	var state availability
	if state.start() {
		t.Fatal("a new daemon leaves the check idle")
	}
	if !state.request() {
		t.Fatal("the first request wakes the runner")
	}
	if state.request() {
		t.Fatal("requests before the runner wakes share one check")
	}
	if !state.start() {
		t.Fatal("the runner starts the queued check")
	}
	if state.request() {
		t.Fatal("a request during the check does not wake the runner")
	}
	if state.request() {
		t.Fatal("a second request during the check does not wake the runner")
	}
	if state.start() {
		t.Fatal("no second check may run in parallel")
	}
	state.complete()
	if !state.start() {
		t.Fatal("requests during a check leave one rerun")
	}
	if state.start() {
		t.Fatal("the rerun is one check")
	}
	state.complete()
	if state.start() {
		t.Fatal("the rerun leaves the runner idle")
	}
	if !state.request() {
		t.Fatal("a new request can wake the runner again")
	}
}

func TestAvailabilityOffersStoppedAppleContainerTargetsAndExcludesBrokenOnes(t *testing.T) {
	ssh := core.SshConnection{Host: "mac.example.test", ExtraArgs: []string{}}
	machine := core.MachineSsh{SSH: ssh, WorkspacePrefix: core.DefaultWorkspacePrefix}
	container := core.ContainerTemplate{Image: "example.invalid/agent:latest"}
	macID, err := core.NewMachineID("mac")
	if err != nil {
		t.Fatal(err)
	}
	config := core.DefaultConfig()
	config.Machines = map[core.MachineID]core.Machine{macID: machine}
	config.Targets = map[string]core.TargetTemplate{
		"apple":        core.TargetTemplateAppleContainer{ContainerTemplate: container},
		"remote-apple": core.TargetTemplateSshAppleContainer{SSH: ssh, ContainerTemplate: container},
	}
	path, pathSet := os.LookupEnv("PATH")
	if !pathSet {
		t.Fatal("PATH is not set")
	}
	checkedAt := time.Now()
	engines := installedEngines{checkedAt: &checkedAt, path: &path, missing: map[string]bool{"container": false}}
	for _, status := range []setup.CheckStatus{setup.CheckStatusWarning, setup.CheckStatusFixable} {
		detail := "Apple container check exited with status 64."
		if status == setup.CheckStatusWarning {
			detail = "Apple container service is stopped."
		}
		runtimeProbe := setup.RuntimeProbe{Kind: setup.RuntimeKindAppleContainer, Status: status, Detail: detail}
		report := setup.AvailabilityReport{
			Profiles: map[string]setup.ProfileCheck{},
			Targets:  config.Targets,
			Local:    []setup.RuntimeProbe{runtimeProbe},
			Machines: []setup.MachineProbe{{
				MachineID: macID,
				Machine:   machine,
				Outcome:   setup.MachineProbeOutcomeAnswered{Value: []setup.RuntimeProbe{runtimeProbe}},
			}},
			AddedProfiles: []string{},
			AddedRuntimes: map[core.MachineID][]string{},
		}
		verdicts := project(&report, &config, &engines)
		for _, id := range []string{"apple", "remote-apple"} {
			verdict := verdicts.Targets[id]
			if status == setup.CheckStatusWarning {
				if verdict.Kind != wiretypes.AvailabilityVerdictAvailable {
					t.Fatalf("%s with a stopped service is %+v, not available", id, verdict)
				}
				continue
			}
			reason, missing := verdict.MissingReason()
			if !missing || !strings.Contains(reason, "status 64") {
				t.Fatalf("%s with a broken check is %+v, not missing with its status", id, verdict)
			}
		}
	}
}

// The engine installation fact also decides whether this computer has no
// container engine at all, which every surface that lists runtimes says
// (RuntimeAvailability.NoContainerEngine): it follows the same refresh.
func TestACompletedAvailabilityCheckRefreshesTheEngineInstallationFact(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	config := core.DefaultConfig().WithLocalTargets()
	docker := config.Targets["docker"]
	engines := installedEngines{}
	if !engines.runtimeMissing(docker, &bin) {
		t.Fatal("docker is missing from an empty directory")
	}
	if !project(nil, &config, &engines).NoContainerEngine {
		t.Fatal("a computer with no engine installed is not said to have none")
	}

	// The engine is looked up under the host's executable extensions.
	name := "docker"
	if runtime.GOOS == "windows" {
		name = "docker.exe"
	}
	executable := filepath.Join(bin, name)
	if err := os.WriteFile(executable, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(executable, 0o755); err != nil {
		t.Fatal(err)
	}
	if !engines.runtimeMissing(docker, &bin) {
		t.Fatal("the cache still has the earlier answer")
	}
	completed := &setup.AvailabilityReport{
		Profiles:      map[string]setup.ProfileCheck{},
		Targets:       config.Targets,
		Local:         []setup.RuntimeProbe{},
		Machines:      []setup.MachineProbe{},
		AddedProfiles: []string{},
		AddedRuntimes: map[core.MachineID][]string{},
	}
	engines.observeCheck(completed)
	if engines.runtimeMissing(docker, &bin) {
		t.Fatal("a completed check did not refresh the installation fact")
	}
	if project(nil, &config, &engines).NoContainerEngine {
		t.Fatal("a computer with Docker installed is still said to have no container engine")
	}
}

// Hard-won: 471c11891: transmitting the checked profile lost readiness
// when the client had resolved environments.
func TestAvailabilityCaptureKeepsMissingUntilTheConfiguredEntryIsEdited(t *testing.T) {
	config := core.DefaultConfig()
	profile := core.NewHarnessProfile(core.HarnessKindCodex, "/check-before-edit")
	profile.Environment = core.EnvironmentFromMap(map[string]string{"CONFIGURED_KEY": "value"})
	config.Profiles["agent"] = profile
	config.Targets["raw"] = core.TargetTemplateLocalBare{}
	isolateTestStore(t)
	state := testRuntimeStateWith(t, controller.Controller{Config: config, State: core.NewStateState()})
	skipWhenUnported(t, func() {
		capture := func() wiretypes.RuntimeAvailability {
			snapshot, err := state.runtimePublication()
			if err != nil {
				t.Fatal(err)
			}
			// The verdict survives the same source-only feed transport a terminal uses.
			wire, err := json.Marshal(snapshot.Metadata)
			if err != nil {
				t.Fatal(err)
			}
			var metadata wiretypes.RuntimeMetadata
			if err := json.Unmarshal(wire, &metadata); err != nil {
				t.Fatal(err)
			}
			return *metadata.Availability.Get()
		}
		before := capture()
		if before.Profiles["agent"].Kind != wiretypes.AvailabilityVerdictUnknown {
			t.Fatalf("an unchecked profile is %+v", before.Profiles["agent"])
		}
		if before.Targets["raw"].Kind != wiretypes.AvailabilityVerdictUnknown {
			t.Fatalf("an unchecked target is %+v", before.Targets["raw"])
		}

		state.availabilityField.With(func(held *availability) {
			held.report = &setup.AvailabilityReport{
				Profiles: map[string]setup.ProfileCheck{"agent": {
					Profile: profile,
					Sites: []setup.SiteCheck{
						{Site: core.ProfileOnlySite(core.SshHostOsPosix), Failure: &setup.ProfilePresenceFailure{Detail: "daemon credential missing", BrowserReason: "Verify the profile."}},
						{Site: core.ProfileOnlySite(core.SshHostOsWindows), Failure: &setup.ProfilePresenceFailure{Detail: "daemon credential missing", BrowserReason: "Verify the profile."}},
					},
				}},
				Targets:       config.Targets,
				Local:         []setup.RuntimeProbe{},
				Machines:      []setup.MachineProbe{},
				AddedProfiles: []string{},
				AddedRuntimes: map[core.MachineID][]string{},
			}
		})
		checked := capture()
		if reason, missing := checked.Profiles["agent"].MissingReason(); !missing || reason != "daemon credential missing" {
			t.Fatalf("the checked profile is %+v", checked.Profiles["agent"])
		}
		if checked.Targets["raw"].Kind != wiretypes.AvailabilityVerdictAvailable {
			t.Fatalf("the checked target is %+v", checked.Targets["raw"])
		}

		// An unrelated publication must not retain another copy of the
		// verdicts and diagnostic text in runtime history.
		beforeNotice, err := state.runtimePublication()
		if err != nil {
			t.Fatal(err)
		}
		state.pushNotice("", "unrelated notice")
		afterNotice, err := state.runtimePublication()
		if err != nil {
			t.Fatal(err)
		}
		if beforeNotice.Revision == afterNotice.Revision {
			t.Fatal("a notice did not move the revision")
		}
		if !beforeNotice.Metadata.Availability.PtrEq(afterNotice.Metadata.Availability) {
			t.Fatal("an unrelated notice republished the availability verdicts")
		}

		edited := config
		edited.Profiles = map[string]core.HarnessProfile{}
		for id, held := range config.Profiles {
			edited.Profiles[id] = held
		}
		changed := edited.Profiles["agent"]
		changed.Environment = core.EnvironmentFromMap(map[string]string{"CONFIGURED_KEY": "changed"})
		edited.Profiles["agent"] = changed
		withOwner(state, func(owner *runtimeStateOwner) struct{} {
			owner.installConfig(edited)
			return struct{}{}
		})
		after := capture()
		if after.Profiles["agent"].Kind != wiretypes.AvailabilityVerdictUnknown {
			t.Fatalf("an edited profile kept its verdict: %+v", after.Profiles["agent"])
		}
		if after.Targets["raw"].Kind != wiretypes.AvailabilityVerdictAvailable {
			t.Fatalf("an unedited target lost its verdict: %+v", after.Targets["raw"])
		}
	})
}

// A profile can be ready by one launch site alone, and which sites count
// changes as runtimes are switched on and off, an engine is installed, or a
// runtime's environment is edited, without the profile being checked again
// (#2532, #2649). A site the check did not cover leaves the answer unknown
// unless a covered site passed.
func TestACheckedProfileIsJudgedByTheRuntimesAsTheyAreNow(t *testing.T) {
	failure := &setup.ProfilePresenceFailure{Detail: "no key", BrowserReason: "Verify the profile."}
	profile := core.NewHarnessProfile(core.HarnessKindMcode, t.TempDir())
	path := os.Getenv("PATH")
	boxEnvironment := map[string]string{"MINIMAX_API_KEY": "key"}
	// A system no site has, for the cases where none passes by its system.
	const nowhere = core.SshHostOs("nowhere")
	for _, tc := range []struct {
		name    string
		readyOn core.SshHostOs
		off     []string
		engine  bool
		// box adds a runtime with its own environment; boxChecked says the
		// check covered it, and boxReady that the profile passed there.
		box, boxChecked, boxReady bool
		want                      wiretypes.AvailabilityVerdictKind
	}{
		{name: "Windows runtime on", readyOn: core.SshHostOsWindows, engine: true, want: wiretypes.AvailabilityVerdictAvailable},
		{name: "Windows runtime off", readyOn: core.SshHostOsWindows, off: []string{"winbox"}, engine: true, want: wiretypes.AvailabilityVerdictMissing},
		{name: "engine installed", readyOn: core.SshHostOsPosix, engine: true, want: wiretypes.AvailabilityVerdictAvailable},
		{name: "engine not installed", readyOn: core.SshHostOsPosix, want: wiretypes.AvailabilityVerdictMissing},
		{name: "a runtime whose environment supplies the key", readyOn: nowhere, box: true, boxChecked: true, boxReady: true, engine: true, want: wiretypes.AvailabilityVerdictAvailable},
		{name: "a runtime whose environment does not", readyOn: nowhere, box: true, boxChecked: true, engine: true, want: wiretypes.AvailabilityVerdictMissing},
		{name: "a runtime added after the check", readyOn: nowhere, box: true, engine: true, want: wiretypes.AvailabilityVerdictUnknown},
		{name: "a runtime added after the check, beside a passing one", readyOn: core.SshHostOsPosix, box: true, engine: true, want: wiretypes.AvailabilityVerdictAvailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := core.DefaultConfig()
			config.Profiles = map[string]core.HarnessProfile{"agent": profile}
			config.Targets = map[string]core.TargetTemplate{
				"winbox": core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "winbox.test", Os: core.SshHostOsWindows}},
			}
			boxTemplate := core.TargetTemplateLocalPodman{ContainerTemplate: core.ContainerTemplate{
				Image: "example.test/dev:1", Environment: core.EnvironmentFromMap(boxEnvironment)}}
			if tc.box {
				config.Targets["box"] = boxTemplate
			}
			config = config.WithLocalTargets()
			config.DisabledTargets = map[string]struct{}{"localhost": {}}
			for _, id := range tc.off {
				config.DisabledTargets[id] = struct{}{}
			}
			sites := []setup.SiteCheck{
				{Site: core.ProfileOnlySite(core.SshHostOsPosix), Failure: failure},
				{Site: core.ProfileOnlySite(core.SshHostOsWindows), Failure: failure},
			}
			for index := range sites {
				if sites[index].Site.OS == tc.readyOn {
					sites[index].Failure = nil
				}
			}
			if tc.boxChecked {
				boxSite := core.LaunchSite{OS: core.SshHostOsPosix, Environment: boxEnvironment}
				sites = append(sites, setup.SiteCheck{Site: boxSite, Failure: failure})
				if tc.boxReady {
					sites[len(sites)-1].Failure = nil
				}
			}
			report := setup.AvailabilityReport{Profiles: map[string]setup.ProfileCheck{"agent": {Profile: profile, Sites: sites}}}
			now := time.Now()
			engines := installedEngines{checkedAt: &now, path: &path, checkedReport: &report, missing: map[string]bool{
				"podman": !tc.engine, "docker": !tc.engine, "container": !tc.engine,
			}}
			if verdict := project(&report, &config, &engines).Profiles["agent"]; verdict.Kind != tc.want {
				t.Fatalf("the profile is %+v, want kind %v", verdict, tc.want)
			}
		})
	}
}

// Doctor and the daemon judge a profile by the same runtimes
// (core.Config.OfferedTargets): a standard runtime whose engine is installed
// but stopped does not count, and neither does a block that repeats the
// standard one word for word, as Settings' runtime detection builds it; a
// runtime the user changed counts while its engine is down (#2837). Only for
// that one does the daemon post a note when its engine is not installed
// (#2865). When no
// runtime can take a session, the profile is judged where sessions start once
// one can, as `mj login` judges it (#2796); that case tells the two rules
// apart only on Windows, whose own system is not the containers'. The profile
// passes only where Docker would run it, so its verdict says whether Docker
// counted. Doctor's side is
// TestDoctorJudgesAProfileByTheRuntimesTheDaemonDoes in internal/setup.
func TestAvailabilityJudgesAProfileByTheRuntimesDoctorDoes(t *testing.T) {
	failure := &setup.ProfilePresenceFailure{Detail: "no key", BrowserReason: "Verify the profile."}
	profile := core.NewHarnessProfile(core.HarnessKindMcode, t.TempDir())
	path := os.Getenv("PATH")
	_, detected := setup.LocalRuntimeTarget(setup.RuntimeKindDocker, core.DefaultSessionImage)
	changed := core.TargetTemplateLocalDocker{ContainerTemplate: core.ContainerTemplate{Image: "example.test/own:1"}}
	ready := setup.RuntimeProbe{Kind: setup.RuntimeKindDocker, Status: setup.CheckStatusReady, Detail: "Docker 28.1.1 is connected to a Linux daemon."}
	stopped := setup.RuntimeProbe{Kind: setup.RuntimeKindDocker, Status: setup.CheckStatusFixable, Detail: "Cannot connect to the Docker daemon."}
	for _, tc := range []struct {
		name         string
		entry        core.TargetTemplate
		probe        setup.RuntimeProbe
		notInstalled bool
		// alone leaves Docker the only runtime, with no other to judge by.
		alone   bool
		counted bool
		// noted is whether the daemon posts a note about Docker. A missing
		// engine is noted only for a runtime the user configured (#2865).
		noted bool
	}{
		{name: "standard, engine ready", probe: ready, counted: true},
		{name: "standard, engine stopped", probe: stopped, noted: true},
		{name: "standard, engine not installed", probe: stopped, notInstalled: true},
		{name: "detected by Settings, engine ready", entry: detected, probe: ready, counted: true},
		{name: "detected by Settings, engine stopped", entry: detected, probe: stopped, noted: true},
		{name: "detected by Settings, engine not installed", entry: detected, probe: stopped, notInstalled: true},
		{name: "changed by the user, engine ready", entry: changed, probe: ready, counted: true},
		{name: "changed by the user, engine stopped", entry: changed, probe: stopped, counted: true, noted: true},
		{name: "changed by the user, engine not installed", entry: changed, probe: stopped, notInstalled: true, counted: true, noted: true},
		{name: "standard, engine stopped, no other runtime", probe: stopped, alone: true, counted: true, noted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := core.DefaultConfig()
			config.Profiles = map[string]core.HarnessProfile{"agent": profile}
			config.Targets = map[string]core.TargetTemplate{}
			if !tc.alone {
				config.Targets["winbox"] = core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "winbox.test", Os: core.SshHostOsWindows}}
			}
			if tc.entry != nil {
				config.Targets["docker"] = tc.entry
			}
			config = config.WithLocalTargets()
			// Docker and winbox are the only runtimes left on.
			config.DisabledTargets = map[string]struct{}{"localhost": {}, "podman": {}, "apple-container": {}}
			report := setup.AvailabilityReport{
				Profiles: map[string]setup.ProfileCheck{"agent": {Profile: profile, Sites: []setup.SiteCheck{
					{Site: core.ProfileOnlySite(core.SshHostOsPosix)},
					{Site: core.ProfileOnlySite(core.SshHostOsWindows), Failure: failure},
				}}},
				Targets: config.Targets,
				Local:   []setup.RuntimeProbe{tc.probe},
			}
			now := time.Now()
			engines := installedEngines{checkedAt: &now, path: &path, checkedReport: &report, missing: map[string]bool{
				"podman": true, "docker": tc.notInstalled, "container": true,
			}}
			want := wiretypes.AvailabilityVerdictMissing
			if tc.counted {
				want = wiretypes.AvailabilityVerdictAvailable
			}
			projection := project(&report, &config, &engines)
			if verdict := projection.Profiles["agent"]; verdict.Kind != want {
				t.Fatalf("the profile is %+v, want kind %v", verdict, want)
			}
			noted := slices.ContainsFunc(projection.TargetNotes, func(note wiretypes.AvailabilityNote) bool {
				return strings.HasPrefix(note.Text, "docker: ")
			})
			if noted != tc.noted {
				t.Fatalf("Docker noted = %v, want %v; notes %+v", noted, tc.noted, projection.TargetNotes)
			}
		})
	}
}

// A machine is only useful through its runtimes, which the availability
// check adds. Whichever surface adds one (Settings in a terminal or in a
// browser, `mj`, an edit of the file), the configuration the daemon installs
// next has it, and the daemon then asks it what it runs rather than when a
// picker next opens. The check's own additions are runtimes, and an install
// that gains only runtimes must not ask again, or each check would start the
// next. A reload and the configuration refresher (which picks up a browser's
// save or an edit of the file) install by different routes; both are asked.
func TestAnInstalledConfigurationThatGainsAMachineAsksWhatItRuns(t *testing.T) {
	const child = "MJ_TEST_RELOAD_GAINS_MACHINE"
	if _, isChild := os.LookupEnv(child); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
			Env(child, "1").
			Env("MJ_INSTANCE", "reload-gains-machine").
			IsolatedStore(t.TempDir()))
		return
	}
	write := func(text string) {
		t.Helper()
		path := core.ConfigPath()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(fmt.Sprintf("version = %d\n\n[targets.localhost]\nkind = \"bare\"\n%s", core.ConfigVersion, text)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const builder = "\n[machines.builder]\nkind = \"ssh\"\nhost = \"builder.example.test\"\n"
	write("")
	state := testRuntimeStateLoadingTheStore(t)
	// Whether the install asked: the signal the availability runner waits on
	// holds a permit until it is taken.
	asked := func() bool {
		done, cancel := context.WithCancel(t.Context())
		cancel()
		return state.machineGained.Notified(done) == nil
	}
	reload := func(text string) bool {
		t.Helper()
		write(text)
		if err := state.ReloadController(t.Context()); err != nil {
			t.Fatal(err)
		}
		return asked()
	}

	if reload("") {
		t.Fatal("an install with nothing new asked for a check")
	}
	if !reload(builder) {
		t.Fatal("an install that gains a machine did not ask what it runs")
	}
	if reload(builder + "\n[targets.builder]\nkind = \"bare\"\nmachine = \"builder\"\n") {
		t.Fatal("the runtimes a check added asked for another check")
	}
	if !reload("\n[machines.builder]\nkind = \"ssh\"\nhost = \"builder.internal.test\"\n\n[targets.builder]\nkind = \"bare\"\nmachine = \"builder\"\n") {
		t.Fatal("a machine given another host was not asked again")
	}

	// The refresher installs what it read straight into the owner.
	write(builder + "\n[machines.nas]\nkind = \"ssh\"\nhost = \"nas.example.test\"\n")
	refreshed, err := core.ConfigLoad()
	if err != nil {
		t.Fatal(err)
	}
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		owner.installConfig(refreshed)
		return struct{}{}
	})
	if !asked() {
		t.Fatal("a machine the configuration refresher installed was not asked what it runs")
	}
}

func TestLegacyWorkspacePrefixAvailability(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	body := fmt.Sprintf(`version = %d
[machines.builder]
kind = "ssh"
host = "builder.example.test"
workspace_prefix = "~/."
[targets.raw]
machine = "builder"
kind = "bare"
permissions = "guardian"
[targets.box]
machine = "builder"
kind = "docker"
image = "example.invalid/agent:latest"
`, core.ConfigVersion)
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	config, err := core.ConfigLoadFrom(path)
	if err != nil {
		t.Fatal(err)
	}
	report := setup.AvailabilityReport{
		Targets: config.Targets,
		Machines: []setup.MachineProbe{{
			MachineID: "builder",
			Machine:   config.Machines["builder"],
			Outcome: setup.MachineProbeOutcomeAnswered{Value: []setup.RuntimeProbe{
				{Kind: setup.RuntimeKindBare, Status: setup.CheckStatusReady},
				{Kind: setup.RuntimeKindDocker, Status: setup.CheckStatusReady},
			}},
		}},
	}
	verdicts := project(&report, &config, &installedEngines{})
	raw := verdicts.Targets["raw"]
	if reason, missing := raw.MissingReason(); !missing || !strings.Contains(reason, "workspace_prefix") {
		t.Errorf("expected missing bare runtime with prefix diagnosis, got %+v", raw)
	}
	if box := verdicts.Targets["box"]; box.Kind != wiretypes.AvailabilityVerdictAvailable {
		t.Errorf("expected Docker to remain available, got %+v", box)
	}
	checkBrowser := func(field, text string) {
		t.Helper()
		if !strings.Contains(text, "Settings › Machines") || !strings.Contains(strings.ToLower(text), "workspace directory") || strings.Contains(text, "Runtimes") {
			t.Errorf("%s should direct workspace directory repairs to Machines, got %q", field, text)
		}
		for _, private := range []string{"~/.", filepath.Dir(path), "builder.example.test"} {
			if strings.Contains(text, private) {
				t.Errorf("%s discloses %q in %q", field, private, text)
			}
		}
	}
	checkBrowser("browser reason", verdicts.Browser.Targets["raw"])
	if notes := verdicts.Browser.TargetNotes; len(notes) != 1 {
		t.Errorf("expected one browser note for raw, got %+v", notes)
	} else {
		checkBrowser("browser note", notes[0].Text)
		checkBrowser("full browser note", notes[0].Full)
	}

	// A host that supports only Bare stays without a runtime after discovery.
	config.Targets = nil
	report.Targets = nil
	mixed := report.Machines[0].Outcome
	report.Machines[0].Outcome = setup.MachineProbeOutcomeAnswered{Value: []setup.RuntimeProbe{
		{Kind: setup.RuntimeKindBare, Status: setup.CheckStatusReady},
		{Kind: setup.RuntimeKindDocker, Status: setup.CheckStatusFixable, Detail: "private Docker failure"},
	}}
	without := project(&report, &config, &installedEngines{})
	if reason := without.MachinesWithoutRuntime["builder"]; !strings.Contains(reason, "workspace_prefix") || !strings.Contains(reason, "private Docker failure") {
		t.Errorf("missing runtime diagnoses for machine without runtimes: %q", reason)
	}
	if notes := without.Browser.TargetNotes; len(notes) != 1 {
		t.Errorf("expected one browser note for builder, got %+v", notes)
	} else {
		checkBrowser("machine note", notes[0].Text)
		checkBrowser("full machine note", notes[0].Full)
		if notes[0].Routine || !strings.Contains(notes[0].Text, "builder") || strings.Contains(notes[0].Full, "private Docker failure") {
			t.Errorf("expected a public repair note for builder, got %+v", notes[0])
		}
	}
	for _, outcome := range []setup.MachineProbeOutcome{
		mixed,
		setup.MachineProbeOutcomeAnswered{Value: []setup.RuntimeProbe{{Kind: setup.RuntimeKindBare, Status: setup.CheckStatusUnsupported}}},
		setup.MachineProbeOutcomeUnreachable{AnsweredNothing: true},
	} {
		report.Machines[0].Outcome = outcome
		notes := project(&report, &config, &installedEngines{}).Browser.TargetNotes
		if len(notes) != 1 || !strings.Contains(notes[0].Full, "Settings › Runtimes") {
			t.Errorf("workspace repair is not the next step for %+v: %+v", outcome, notes)
		}
	}
}

// A check that only recorded a machine as a Windows host changed the user's
// configuration all the same, so the discovery notice says so, and does not
// claim it added runtimes there.
func TestAvailabilityDiscoveriesReportARecordedWindowsMachine(t *testing.T) {
	report := setup.AvailabilityReport{
		AddedProfiles:   []string{"codex"},
		AddedRuntimes:   map[core.MachineID][]string{"linux": {"linux-podman"}},
		RecordedWindows: []core.MachineID{"win"},
	}
	words, found := discoveries(&report)
	text := words.English()
	if words.In(l10n.For("es")) == text {
		t.Fatal("discovery notice lost its translated sentences")
	}
	if want := "Added agent profiles: codex. Added runtimes for linux: linux-podman. Recorded that machine win runs Windows."; !found || text != want {
		t.Fatalf("%q, want %q", text, want)
	}
}
