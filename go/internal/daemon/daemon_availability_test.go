package daemon

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/setup"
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

func TestACompletedAvailabilityCheckRefreshesTheEngineInstallationFact(t *testing.T) {
	bin := t.TempDir()
	config := core.DefaultConfig().WithLocalTargets()
	docker := config.Targets["docker"]
	engines := installedEngines{}
	if !engines.runtimeMissing(docker, &bin) {
		t.Fatal("docker is missing from an empty directory")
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
					Missing: &setup.ProfilePresenceFailure{Detail: "daemon credential missing", BrowserReason: "Verify the profile."},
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
