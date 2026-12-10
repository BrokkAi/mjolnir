package worker

import (
	"os"
	"reflect"
	"testing"
)

func TestWorkerRuntimePathComponentsPreserveExplicitRelativeCommand(t *testing.T) {
	got := workerRuntimePathComponents("." + string(os.PathSeparator) + "Bridge")
	if !reflect.DeepEqual(got, []string{".", "Bridge"}) {
		t.Fatalf("components = %q", got)
	}
}

func TestWorkerRuntimePathDoesNotTreatCleanedParentAsContained(t *testing.T) {
	if gitSandboxStartsWith("/repo/../etc", "/repo") {
		t.Fatal("parent escapes repo")
	}
}
