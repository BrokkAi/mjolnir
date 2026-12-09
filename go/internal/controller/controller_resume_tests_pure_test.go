// Port of the pure-function tests of
// mj-controller/src/controller/resume/tests.rs: a command's environment, which
// archive a restore reads, and when a stored projection is reused.

package controller

import (
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestSelfContainedBundleValidationCannotLazyFetchOrPrompt(t *testing.T) {
	command := checkpointBundleImportCommand("/tmp/repository.git", "/tmp/checkpoint.bundle")
	if got, ok := command.Env["GIT_NO_LAZY_FETCH"]; !ok || got != "1" {
		t.Fatalf("GIT_NO_LAZY_FETCH = %q (set %v), want 1", got, ok)
	}
	if got, ok := command.Env["GIT_TERMINAL_PROMPT"]; !ok || got != "0" {
		t.Fatalf("GIT_TERMINAL_PROMPT = %q (set %v), want 0", got, ok)
	}
}

func TestLocalBareRestoreReusesVerifiedAbsoluteArchiveWithoutUpload(t *testing.T) {
	archive := "/var/lib/hel/archives/session.hel.zip"
	remote := "/var/lib/hel/workers/session/restore.hel.zip"
	local := core.TargetsTargetLocator{
		Kind:       core.TargetsTargetLocatorLocalBare,
		WorkerRoot: "/var/lib/hel/workers/session",
	}
	container := core.TargetsTargetLocator{
		Kind:        core.TargetsTargetLocatorLocalPodman,
		ContainerID: "container",
	}

	if got := restoreArchivePath(&local, archive, remote); got != archive {
		t.Fatalf("local bare restore path = %q, want %q", got, archive)
	}
	if shouldUploadRestoreArchive(&local) {
		t.Fatal("a local bare restore uploads its archive")
	}
	if got := restoreArchivePath(&container, archive, remote); got != remote {
		t.Fatalf("container restore path = %q, want %q", got, remote)
	}
	if !shouldUploadRestoreArchive(&container) {
		t.Fatal("a container restore does not upload its archive")
	}
}

func TestAProjectionStandingAtTheArchivedFrontierIsReused(t *testing.T) {
	type stored = struct {
		V0 uint64
		V1 string
	}
	digest := strings.Repeat("a", 64)
	other := strings.Repeat("b", 64)

	if projectionRebuildRequired(&stored{V0: 82_000, V1: digest}, 82_000, digest) {
		t.Fatal("a projection at the archived frontier is rebuilt")
	}

	for _, candidate := range []*stored{
		// Same ordinal, different event chain.
		{V0: 82_000, V1: other},
		// Behind the archive, and ahead of it.
		{V0: 81_999, V1: digest},
		{V0: 82_001, V1: digest},
		// No projection stored, or none that could be read.
		nil,
	} {
		if !projectionRebuildRequired(candidate, 82_000, digest) {
			t.Fatalf("%v must not be mistaken for the archived projection", candidate)
		}
	}
}
