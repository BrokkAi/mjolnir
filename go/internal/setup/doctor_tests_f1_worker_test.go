// Port of mj-setup/src/doctor/tests.rs: the worker binary and freshness,
// session environment and Apple container tests.

package setup

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// The ready engine is Docker, whose built-in target every platform has; macOS
// has no built-in `podman` target (core.Config.WithLocalTargets), so a ready
// Podman would prove nothing there. The unavailable Podman is the built-in
// target that needs no worker on Linux and Windows; on macOS that is
// `apple-container`, which has no engine check here.
func TestWorkerChecksCoverABuiltInTargetWhoseEngineIsReady(t *testing.T) {
	docker := doctorCheckReady("runtime.docker", "Docker", "Docker 28.1.1 is connected to a Linux daemon.")
	podman := doctorCheckUnsupported("runtime.podman", "Rootless Podman", "Podman is not installed.")
	engines := []*DoctorCheck{&docker, &podman}

	defaults := core.DefaultConfig()
	offered := offeredTargets(&defaults, engines)

	ids := []string{}
	for _, check := range workerBinaryChecks(configStatus{Value: &offered}) {
		ids = append(ids, check.ID)
	}
	if !slices.Equal(ids, []string{"worker.docker"}) {
		t.Fatalf("ids = %q", ids)
	}
	architectures := containerWorkerArchitectures(configStatus{Value: &offered})
	if !slices.Equal(architectures, []string{normalizedWorkerArchitecture(rustConstsArch())}) {
		t.Fatalf("architectures = %q", architectures)
	}

	configured := configWith(targetEntry{"pd", core.TargetTemplateLocalPodman{ContainerTemplate: container("example.test/own:latest")}})
	unavailable := doctorCheckUnsupported("runtime.podman", "Rootless Podman", "Podman is not installed.")
	offered = offeredTargets(&configured, []*DoctorCheck{&unavailable})
	ids = []string{}
	for _, check := range workerBinaryChecks(configStatus{Value: &offered}) {
		ids = append(ids, check.ID)
	}
	if !slices.Equal(ids, []string{"worker.pd"}) {
		t.Fatalf("ids = %q", ids)
	}
}

// An installed user has no repository checkout, so the Podman fix links the
// published guide, and the human report prints the fix once, not also inside
// the detail.
//
// Hard-won: 527f018a: installed users were sent to a repository docs path and the Podman fix was printed twice.
func TestSessionEnvironmentReportsNodePathsAndInstallsMissingWithCurl(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Rust: #[cfg(unix)]")
	}
	bin := filepath.Join(t.TempDir(), "tools")
	if err := os.MkdirAll(bin, 0o777); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"node", "npm", "npx"} {
		f1WriteFile(t, filepath.Join(bin, name), "")
	}
	environment := map[string]string{"PATH": bin}

	ready := sessionEnvironmentCheckFrom("/bin/zsh", environment, 1200*time.Millisecond)
	if ready.Status != CheckStatusReady {
		t.Fatalf("%+v", ready)
	}
	if !strings.Contains(ready.Detail, "zsh as an interactive login shell (1200 ms)") {
		t.Fatal(ready.Detail)
	}
	if !strings.Contains(ready.Detail, filepath.Join(bin, "node")) {
		t.Fatal(ready.Detail)
	}

	if err := os.Remove(filepath.Join(bin, "npm")); err != nil {
		t.Fatal(err)
	}
	warning := sessionEnvironmentCheckFrom("/bin/zsh", environment, 1200*time.Millisecond)
	if warning.Status != CheckStatusWarning {
		t.Fatalf("%+v", warning)
	}
	if !strings.Contains(warning.Detail, "has no npm,") {
		t.Fatal(warning.Detail)
	}
	if !strings.Contains(warning.Detail, "it has no curl") {
		t.Fatal(warning.Detail)
	}
	if !strings.Contains(f1Remediation(warning), "Node.js 22") {
		t.Fatalf("%+v", warning)
	}

	f1WriteFile(t, filepath.Join(bin, "curl"), "")
	managed := sessionEnvironmentCheckFrom("/bin/zsh", environment, 1200*time.Millisecond)
	if managed.Status != CheckStatusReady {
		t.Fatalf("%+v", managed)
	}
	if !strings.Contains(managed.Detail, "will install its pinned Node.js") {
		t.Fatal(managed.Detail)
	}

	if err := os.Remove(filepath.Join(bin, "npx")); err != nil {
		t.Fatal(err)
	}
	two := sessionEnvironmentCheckFrom("/bin/zsh", environment, 1200*time.Millisecond)
	if !strings.Contains(two.Detail, "has no npm and npx.") {
		t.Fatal(two.Detail)
	}
}

func TestAWorkerRebuiltAfterTheDaemonStartedIsReportedAsChanged(t *testing.T) {
	worker := filepath.Join(t.TempDir(), "mj-worker")
	f1WriteFile(t, worker, "worker")
	startedAt := "2026-09-17T23:48:36Z"
	started, err := time.Parse(time.RFC3339, startedAt)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.Chtimes(worker, time.Now(), started.Add(-60*time.Second)); err != nil {
		t.Fatal(err)
	}
	changed, err := workerChangedSinceDaemonStart(worker, startedAt)
	if err != nil {
		t.Fatal(err)
	}
	if changed {
		t.Fatal("a worker older than the daemon is the one that daemon pinned")
	}

	if err := os.Chtimes(worker, time.Now(), started.Add(60*time.Second)); err != nil {
		t.Fatal(err)
	}
	changed, err = workerChangedSinceDaemonStart(worker, startedAt)
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("a worker rebuilt after the daemon started is not the one it serves")
	}
}

// A remote Apple container host is Apple silicon whatever platform it names,
// and its failure names the one thing that is missing (a running daemon)
// rather than an unreachable host.
func TestRemoteAppleWithoutPlatformRequiresAnArmWorker(t *testing.T) {
	if runtime.GOARCH != "amd64" {
		t.Skip("Rust: #[cfg(target_arch = \"x86_64\")]")
	}
	config := core.DefaultConfig()
	target, err := core.UnmarshalTargetTemplateJSON([]byte(`{"kind":"ssh-apple-container","host":"mac.test","image":"example.invalid/agent:latest"}`))
	if err != nil {
		t.Fatal(err)
	}
	config.Targets = map[string]core.TargetTemplate{"mac-apple": target}
	architectures := containerWorkerArchitectures(configStatus{Value: &config})
	if !slices.Equal(architectures, []string{"aarch64"}) {
		t.Fatalf("architectures = %q", architectures)
	}
}

func TestAppleContainerDoctorSmokeStartsStoppedServicesBeforeCreatingAContainer(t *testing.T) {
	const child = "MJ_TEST_APPLE_CONTAINER_DOCTOR_SMOKE"
	if _, isChild := os.LookupEnv(child); !isChild {
		root := t.TempDir()
		targets.NewIsolatedTest(targets.TestName(
			"mj_setup::doctor::tests",
			"TestAppleContainerDoctorSmokeStartsStoppedServicesBeforeCreatingAContainer",
		)).
			Env(child, "1").
			Env("MJ_INSTANCE", "apple-container-doctor-smoke").
			IsolatedStore(root).
			Run()
		return
	}

	ssh := core.SshTarget{Destination: "dev@mac.example.test", SSHArgs: []string{}}
	platform := targets.ApplePlatform{Kind: targets.ApplePlatformMacos, Architecture: "arm64", MajorVersion: 27}
	const image = "example.invalid/apple-smoke:1"
	for _, remote := range []bool{false, true} {
		stopped := core.CommandOutput{Status: 1, Stdout: []byte(`{"status":"unregistered"}`), Stderr: []byte{}}
		responses := []fakeResponse{}
		if remote {
			responses = append(responses,
				respond(output("")),
				respond(output("Darwin arm64")),
				respond(output("27.0.1")),
			)
		}
		responses = append(responses,
			respond(output("container 1.7.0")),
			respond(stopped),
			respond(stopped),
			respond(output("")),
			respond(output(`{"status":"running"}`)),
			respond(output("")),
			respond(output("")),
			respond(output("")),
		)
		executor := newFakeExecutor(responses...)
		var check DoctorCheck
		if remote {
			check = sshAppleContainerCheck("mac", &ssh, image, executor, true)
		} else {
			check = AppleContainerCheck(&platform, executor, true, image)
		}
		if check.Status != CheckStatusReady {
			t.Fatalf("remote=%v: %+v", remote, check)
		}
		purposes := []string{}
		for _, command := range executor.seen() {
			purposes = append(purposes, command.Purpose)
		}
		offset := 0
		if remote {
			offset = 3
		}
		want := []string{"check Apple container runtime", "start Apple container runtime", "check Apple container runtime"}
		if got := purposes[offset+2 : offset+5]; !reflect.DeepEqual(got, want) {
			t.Fatalf("remote=%v: purposes = %q", remote, got)
		}
		if len(executor.responses) != 0 {
			t.Fatalf("remote=%v: %d responses unused", remote, len(executor.responses))
		}
	}
}
