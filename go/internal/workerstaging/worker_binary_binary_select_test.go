package workerstaging

import (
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
	writeFixture(t, PackagedWorkerBinaryPath(dir, WorkerBinaryRequirementPortableLinux.Triple(other)), StampedWorker([]byte("worker")))
	image := core.ContainerTemplate{Image: "custom:latest"}
	for _, template := range []core.TargetTemplate{
		core.TargetTemplateLocalDocker{ContainerTemplate: image},
		core.TargetTemplateLocalPodman{ContainerTemplate: image},
	} {
		if err := CheckWorkerSourceReadOnly(template); err != nil {
			t.Errorf("%T with only %s worker: %v", template, other, err)
		}
		if got := PreflightArchitectures(template); !slices.Equal(got, []string{native, other}) {
			t.Errorf("%T architectures = %v", template, got)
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
		if got := PreflightArchitectures(tc.template); !slices.Equal(got, []string{tc.want}) {
			t.Errorf("%T architectures = %v, want only %s", tc.template, got, tc.want)
		}
	}
}
