package workerstaging

import (
	"errors"
	"os"
	"slices"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func TestLocalCustomImagePreflight(t *testing.T) {
	const child = "MJ_TEST_LOCAL_CUSTOM_IMAGE"
	if os.Getenv(child) == "" {
		targets.NewIsolatedTest(targets.TestName(testsModule, t.Name())).
			Env(child, "1").IsolatedStore(t.TempDir()).
			EnvRemove("MJ_WORKER_BINARY").EnvRemove("MJ_WORKER_URL").Run(t)
		return
	}
	native, other := rustArch(), "aarch64"
	if native == other {
		other = "x86_64"
	}
	dir := t.TempDir()
	t.Setenv("MJ_WORKER_DIR", dir)
	source := PackagedWorkerBinaryPath(dir, WorkerBinaryRequirementPortableLinux.Triple(other))
	writeFixture(t, source, StampedWorker([]byte("worker")))
	image := core.ContainerTemplate{Image: "custom:latest"}
	for _, template := range []core.TargetTemplate{
		core.TargetTemplateLocalDocker{ContainerTemplate: image},
		core.TargetTemplateLocalPodman{ContainerTemplate: image},
	} {
		if err := CheckWorkerSourceReadOnly(template); err != nil {
			t.Errorf("%T with only %s worker: %v", template, other, err)
		}
		if got, err := PreflightArchitectures(template); err != nil || !slices.Equal(got, []string{native, other}) {
			t.Errorf("%T architectures = %v, %v", template, got, err)
		}
		check := func(known, engine string, wantProbes int, wantMissing bool) {
			t.Helper()
			target := WorkerTarget{Template: template, Architecture: known}
			for name, run := range map[string]func(core.CommandExecutor) error{
				"Preflight":   target.Preflight,
				"CheckSource": target.CheckSource,
			} {
				probes := 0
				err := run(&workerTestExecutor{execute: func(*core.CommandSpec) (core.CommandOutput, error) {
					probes++
					return core.CommandOutput{Stdout: []byte(engine + "\n")}, nil
				}})
				_, missing := errors.AsType[*WorkerSourceError](err)
				if probes != wantProbes || missing != wantMissing || (err != nil && !missing) {
					t.Errorf("%T %s known=%q engine=%q: got %d probes, %v; want %d probes, missing=%t", template, name, known, engine, probes, err, wantProbes, wantMissing)
				}
			}
		}
		check("", native, 1, true)
		check("", other, 1, false)
		check(native, other, 0, true)
		check(other, native, 0, false)

		// A single explicit override serves either architecture.
		t.Setenv("MJ_WORKER_BINARY", source)
		check("", native, 0, false)
		if err := os.Unsetenv("MJ_WORKER_BINARY"); err != nil {
			t.Fatal(err)
		}
	}
	image.Platform = &native
	if err := CheckWorkerSourceReadOnly(core.TargetTemplateLocalDocker{ContainerTemplate: image}); err == nil {
		t.Fatal("explicit native platform accepted an incompatible worker")
	}
}

func TestFixedPreflightArchitectures(t *testing.T) {
	for _, tc := range []struct {
		template core.TargetTemplate
		want     string
	}{
		{core.TargetTemplateLocalBare{}, rustArch()},
		{core.TargetTemplateAppleContainer{}, "aarch64"},
		{core.TargetTemplateSshAppleContainer{}, "aarch64"},
	} {
		if got, err := PreflightArchitectures(tc.template); err != nil || !slices.Equal(got, []string{tc.want}) {
			t.Errorf("%T architectures = %v, %v, want only %s", tc.template, got, err, tc.want)
		}
	}
}
