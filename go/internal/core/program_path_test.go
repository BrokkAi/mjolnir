package core

import (
	"slices"
	"testing"
)

// Hard-won: 3bf8fb93: Windows could not find docker.exe or podman.exe because PATH lookup ignored PATHEXT.
func TestPathextExtensionsAreAppendedInOrder(t *testing.T) {
	got := namesWithExtensions("docker", ".COM;.EXE; .cmd ;;")
	want := []string{"docker.COM", "docker.EXE", "docker.cmd"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
	defaults := namesWithExtensions("podman", defaultPathext)
	if !slices.Contains(defaults, "podman.EXE") || !slices.Contains(defaults, "podman.CMD") {
		t.Fatalf("defaults %q", defaults)
	}
}
